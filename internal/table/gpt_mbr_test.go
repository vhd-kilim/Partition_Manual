package table

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"strings"
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// memDisk is a simple fixed-size byte slice implementing io.ReaderAt and io.WriterAt.
type memDisk struct {
	data []byte
}

func newMemDisk(totalSectors, sectorSize uint64) *memDisk {
	return &memDisk{data: make([]byte, totalSectors*sectorSize)}
}

func (m *memDisk) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || int(off) >= len(m.data) {
		return 0, errors.New("offset out of range")
	}
	n := copy(p, m.data[off:])
	if n < len(p) {
		return n, errors.New("short read")
	}
	return n, nil
}

func (m *memDisk) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || int(off)+len(p) > len(m.data) {
		return 0, errors.New("write out of range")
	}
	return copy(m.data[off:], p), nil
}

func TestMixedEndianGUIDRoundTrip(t *testing.T) {
	// Canonical UEFI Spec Appendix A encoding for EFI System Partition GUID:
	// C12A7328-F81F-11D2-BA4B-00A0C93EC93B
	wantBytes := [16]byte{
		0x28, 0x73, 0x2A, 0xC1, // Data1 LE
		0x1F, 0xF8, // Data2 LE
		0xD2, 0x11, // Data3 LE
		0xBA, 0x4B, // Data4[0:2] BE
		0x00, 0xA0, 0xC9, 0x3E, 0xC9, 0x3B, // Data4[2:8] BE
	}

	gotBytes, err := ParseGUID(GUIDEFI)
	if err != nil {
		t.Fatalf("ParseGUID(GUIDEFI) failed: %v", err)
	}
	if gotBytes != wantBytes {
		t.Fatalf("ParseGUID bytes mismatch:\n got: % X\nwant: % X", gotBytes, wantBytes)
	}
	if gotStr := FormatGUID(gotBytes); gotStr != GUIDEFI {
		t.Fatalf("FormatGUID mismatch: got %q, want %q", gotStr, GUIDEFI)
	}

	allGUIDs := []string{
		GUIDEFI,
		GUIDMSR,
		GUIDBasicData,
		GUIDWinRE,
		GUIDLinuxFS,
		GUIDLinuxSwap,
	}
	for _, g := range allGUIDs {
		b, err := ParseGUID("{" + strings.ToLower(g) + "}")
		if err != nil {
			t.Fatalf("ParseGUID(%q) failed: %v", g, err)
		}
		if rt := FormatGUID(b); rt != g {
			t.Fatalf("round-trip mismatch for %q: got %q", g, rt)
		}
	}

	if _, err := ParseGUID("not-a-guid"); err == nil {
		t.Fatal("expected error for invalid GUID string")
	}
	if _, err := ParseGUID("C12A7328-F81F-11D2-BA4B-00A0C93EC93Z"); err == nil {
		t.Fatal("expected error for non-hex GUID character")
	}
}

func TestGPTRoundTrip512And4096(t *testing.T) {
	cases := []struct {
		name            string
		sectorSize      uint64
		totalSectors    uint64
		wantFirstUsable uint64
		wantLastUsable  uint64
		wantBackEntry   uint64
	}{
		{
			name:            "512B sectors",
			sectorSize:      512,
			totalSectors:    65536, // 32 MiB
			wantFirstUsable: 34,
			wantLastUsable:  65536 - 34,
			wantBackEntry:   65536 - 33,
		},
		{
			name:            "4096B 4Kn sectors",
			sectorSize:      4096,
			totalSectors:    8192, // 32 MiB
			wantFirstUsable: 6,
			wantLastUsable:  8192 - 6,
			wantBackEntry:   8192 - 5,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diskGUID := "11112222-3333-4444-5555-666677778888"
			tbl := CreateEmptyGPT(tc.totalSectors, tc.sectorSize, diskGUID)
			if tbl.PrimaryHeader.FirstUsableLBA != tc.wantFirstUsable {
				t.Fatalf("FirstUsableLBA = %d, want %d", tbl.PrimaryHeader.FirstUsableLBA, tc.wantFirstUsable)
			}
			if tbl.PrimaryHeader.LastUsableLBA != tc.wantLastUsable {
				t.Fatalf("LastUsableLBA = %d, want %d", tbl.PrimaryHeader.LastUsableLBA, tc.wantLastUsable)
			}
			if tbl.BackupHeader.PartitionEntryLBA != tc.wantBackEntry {
				t.Fatalf("Backup PartitionEntryLBA = %d, want %d", tbl.BackupHeader.PartitionEntryLBA, tc.wantBackEntry)
			}

			efiType, _ := ParseGUID(GUIDEFI)
			efiUnique, _ := ParseGUID("AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE")
			winType, _ := ParseGUID(GUIDBasicData)
			winUnique, _ := ParseGUID("12345678-9ABC-4DEF-8012-3456789ABCDE")

			start1 := model.OneMiB / tc.sectorSize
			end1 := start1 + (2*model.OneMiB)/tc.sectorSize - 1
			start2 := end1 + 1
			end2 := start2 + (8*model.OneMiB)/tc.sectorSize - 1

			tbl.Entries[0] = GPTEntry{
				TypeGUID:   efiType,
				UniqueGUID: efiUnique,
				FirstLBA:   start1,
				LastLBA:    end1,
				Attributes: 0x0000000000000001,
				Name:       "EFI System Partition",
			}
			tbl.Entries[1] = GPTEntry{
				TypeGUID:   winType,
				UniqueGUID: winUnique,
				FirstLBA:   start2,
				LastLBA:    end2,
				Attributes: 0x8000000000000000,
				Name:       "Basic data — Windows",
			}

			img := newMemDisk(tc.totalSectors, tc.sectorSize)
			if err := WriteGPT(img, tbl); err != nil {
				t.Fatalf("WriteGPT failed: %v", err)
			}

			// Verify protective MBR entry covers disk up to 0xFFFFFFFF.
			if img.data[450] != 0xEE || img.data[510] != 0x55 || img.data[511] != 0xAA {
				t.Fatal("missing valid 0xEE protective MBR")
			}

			// Independently verify Primary and Backup header CRC32s differ on disk.
			primRaw := img.data[tc.sectorSize : 2*tc.sectorSize]
			backOff := (tc.totalSectors - 1) * tc.sectorSize
			backRaw := img.data[backOff : backOff+tc.sectorSize]
			primCRC := binary.LittleEndian.Uint32(primRaw[16:20])
			backCRC := binary.LittleEndian.Uint32(backRaw[16:20])
			if primCRC == 0 || backCRC == 0 {
				t.Fatalf("unexpected zero CRC32 (prim=0x%08X, back=0x%08X)", primCRC, backCRC)
			}
			if primCRC == backCRC {
				t.Fatalf("Primary and Backup header CRC32 must differ, both were 0x%08X", primCRC)
			}

			// Re-parse and verify metadata.
			parsed, err := ParseGPT(img, tc.totalSectors, tc.sectorSize)
			if err != nil {
				t.Fatalf("ParseGPT failed: %v", err)
			}
			if parsed.UsedBackupFallback {
				t.Fatal("expected primary GPT to be used, not backup fallback")
			}
			if len(parsed.Warnings) != 0 {
				t.Fatalf("unexpected warnings: %v", parsed.Warnings)
			}
			if got := FormatGUID(parsed.PrimaryHeader.DiskGUID); got != diskGUID {
				t.Fatalf("DiskGUID = %s, want %s", got, diskGUID)
			}
			if parsed.PrimaryHeader.HeaderCRC32 == parsed.BackupHeader.HeaderCRC32 {
				t.Fatal("parsed primary and backup CRCs should differ")
			}
			if parsed.PrimaryHeader.PartitionEntryArrayCRC32 != parsed.BackupHeader.PartitionEntryArrayCRC32 {
				t.Fatal("primary and backup entry array CRCs should match")
			}
			if parsed.Entries[0].Name != "EFI System Partition" || parsed.Entries[1].Name != "Basic data — Windows" {
				t.Fatalf("UTF-16LE names mismatch: %q, %q", parsed.Entries[0].Name, parsed.Entries[1].Name)
			}
			if parsed.Entries[1].Attributes != 0x8000000000000000 {
				t.Fatalf("Attributes mismatch: 0x%X", parsed.Entries[1].Attributes)
			}
			if DetectTableType(img, tc.totalSectors, tc.sectorSize) != model.TableGPT {
				t.Fatal("DetectTableType should detect TableGPT")
			}
		})
	}
}

func TestGPTCorruptedPrimaryFallsBackToBackup(t *testing.T) {
	const sectorSize = 512
	const totalSectors = 16384
	diskGUID := "99998888-7777-4666-8555-444433332222"

	tbl := CreateEmptyGPT(totalSectors, sectorSize, diskGUID)
	linuxType, _ := ParseGUID(GUIDLinuxFS)
	linuxUnique, _ := ParseGUID("01020304-0506-4708-890A-0B0C0D0E0F10")
	tbl.Entries[0] = GPTEntry{
		TypeGUID:   linuxType,
		UniqueGUID: linuxUnique,
		FirstLBA:   2048,
		LastLBA:    10239,
		Attributes: 0x42,
		Name:       "Ubuntu Root",
	}

	// Subcase 1: corrupt primary header bytes.
	img1 := newMemDisk(totalSectors, sectorSize)
	if err := WriteGPT(img1, tbl); err != nil {
		t.Fatalf("WriteGPT failed: %v", err)
	}
	img1.data[sectorSize+40] ^= 0xFF // corrupt FirstUsableLBA in primary header

	parsed1, err := ParseGPT(img1, totalSectors, sectorSize)
	if err != nil {
		t.Fatalf("ParseGPT backup fallback (header corrupt) failed: %v", err)
	}
	if !parsed1.UsedBackupFallback {
		t.Fatal("expected UsedBackupFallback=true when primary header is corrupt")
	}
	if len(parsed1.Warnings) == 0 {
		t.Fatal("expected warning when falling back to backup GPT")
	}
	if parsed1.Entries[0].Name != "Ubuntu Root" {
		t.Fatalf("recovered entry name = %q, want %q", parsed1.Entries[0].Name, "Ubuntu Root")
	}
	if FormatGUID(parsed1.PrimaryHeader.DiskGUID) != diskGUID {
		t.Fatalf("recovered DiskGUID = %s, want %s", FormatGUID(parsed1.PrimaryHeader.DiskGUID), diskGUID)
	}

	// Subcase 2: corrupt primary entry array while primary header itself remains valid.
	img2 := newMemDisk(totalSectors, sectorSize)
	if err := WriteGPT(img2, tbl); err != nil {
		t.Fatalf("WriteGPT failed: %v", err)
	}
	img2.data[2*sectorSize+60] ^= 0x55 // flip byte inside primary entry 0

	parsed2, err := ParseGPT(img2, totalSectors, sectorSize)
	if err != nil {
		t.Fatalf("ParseGPT backup fallback (entries corrupt) failed: %v", err)
	}
	if !parsed2.UsedBackupFallback {
		t.Fatal("expected UsedBackupFallback=true when primary entries are corrupt")
	}
	if parsed2.Entries[0].Name != "Ubuntu Root" {
		t.Fatalf("recovered entry name = %q, want %q", parsed2.Entries[0].Name, "Ubuntu Root")
	}

	// Verify both corrupt -> error.
	backOff := (totalSectors - 1) * sectorSize
	img2.data[backOff+24] ^= 0xFF
	if _, err := ParseGPT(img2, totalSectors, sectorSize); err == nil {
		t.Fatal("expected error when both primary and backup GPT are corrupt")
	}
}

func TestGPTProtectiveMBRWarning(t *testing.T) {
	const sectorSize = 512
	const totalSectors = 4096
	tbl := CreateEmptyGPT(totalSectors, sectorSize, "")
	img := newMemDisk(totalSectors, sectorSize)
	if err := WriteGPT(img, tbl); err != nil {
		t.Fatalf("WriteGPT failed: %v", err)
	}
	// Replace protective 0xEE entry type with 0x07.
	img.data[450] = 0x07
	parsed, err := ParseGPT(img, totalSectors, sectorSize)
	if err != nil {
		t.Fatalf("ParseGPT failed: %v", err)
	}
	if len(parsed.Warnings) == 0 {
		t.Fatal("expected warning for non-protective MBR")
	}
}

func TestUpdateGPTFromPartitionsPreservesMetadata(t *testing.T) {
	const sectorSize = 512
	const totalSectors = 65536
	diskGUID := "AAAAAAAA-1111-4222-8333-BBBBBBBBBBBB"

	u1 := "11111111-AAAA-4BBB-8CCC-000000000001"
	u2 := "22222222-AAAA-4BBB-8CCC-000000000002"
	u3 := "33333333-AAAA-4BBB-8CCC-000000000003"

	disk := model.Disk{
		ID:                "disk0",
		LogicalSectorSize: sectorSize,
		TotalSectors:      totalSectors,
		DiskGUID:          diskGUID,
		Partitions: []model.Partition{
			{Index: 1, StartLBA: 2048, EndLBA: 4095, TypeGUID: GUIDEFI, UniqueGUID: u1, Attributes: 0x101, GPTName: "ESP"},
			{Index: 2, StartLBA: 4096, EndLBA: 20479, TypeGUID: GUIDBasicData, UniqueGUID: u2, Attributes: 0x202, GPTName: "Windows"},
			{Index: 3, StartLBA: 20480, EndLBA: 24575, TypeGUID: GUIDWinRE, UniqueGUID: u3, Attributes: 0x8000000000000001, GPTName: "Recovery"},
		},
	}

	tbl, err := BuildGPTFromDisk(disk)
	if err != nil {
		t.Fatalf("BuildGPTFromDisk failed: %v", err)
	}
	// Put custom signature bytes inside protective MBR to verify preservation.
	copy(tbl.ProtectiveMBR[0:4], []byte{0xFA, 0x33, 0xC0, 0x8E})

	img := newMemDisk(totalSectors, sectorSize)
	if err := WriteGPT(img, tbl); err != nil {
		t.Fatalf("WriteGPT failed: %v", err)
	}

	// Update partition 2 by UniqueGUID (even with wrong Index!) and partition 3 by Index-1 fallback (empty UniqueGUID).
	updated := []model.Partition{
		{Index: 9, UniqueGUID: u2, StartLBA: 4096, EndLBA: 30719},
		{Index: 3, StartLBA: 30720, EndLBA: 34815},
	}
	if err := UpdateGPTFromPartitions(tbl, updated); err != nil {
		t.Fatalf("UpdateGPTFromPartitions failed: %v", err)
	}
	if err := WriteGPT(img, tbl); err != nil {
		t.Fatalf("WriteGPT after update failed: %v", err)
	}

	parsed, err := ParseGPT(img, totalSectors, sectorSize)
	if err != nil {
		t.Fatalf("ParseGPT after update failed: %v", err)
	}
	if !bytes.Equal(parsed.ProtectiveMBR[0:4], []byte{0xFA, 0x33, 0xC0, 0x8E}) {
		t.Fatal("protective MBR bootstrap bytes were not preserved")
	}
	if FormatGUID(parsed.PrimaryHeader.DiskGUID) != diskGUID {
		t.Fatalf("DiskGUID changed: %s", FormatGUID(parsed.PrimaryHeader.DiskGUID))
	}

	e1, e2, e3 := parsed.Entries[0], parsed.Entries[1], parsed.Entries[2]
	if e1.FirstLBA != 2048 || e1.LastLBA != 4095 || e1.Attributes != 0x101 || e1.Name != "ESP" {
		t.Fatalf("entry 1 unexpectedly changed: %+v", e1)
	}
	if e2.FirstLBA != 4096 || e2.LastLBA != 30719 || FormatGUID(e2.TypeGUID) != GUIDBasicData ||
		FormatGUID(e2.UniqueGUID) != u2 || e2.Attributes != 0x202 || e2.Name != "Windows" {
		t.Fatalf("entry 2 metadata not preserved or bounds not updated: %+v", e2)
	}
	if e3.FirstLBA != 30720 || e3.LastLBA != 34815 || FormatGUID(e3.TypeGUID) != GUIDWinRE ||
		FormatGUID(e3.UniqueGUID) != u3 || e3.Attributes != 0x8000000000000001 || e3.Name != "Recovery" {
		t.Fatalf("entry 3 metadata not preserved or bounds not updated: %+v", e3)
	}

	// Verify out-of-bounds update fails.
	if err := UpdateGPTFromPartitions(tbl, []model.Partition{{Index: 1, StartLBA: 10, EndLBA: 2048}}); err == nil {
		t.Fatal("expected error for partition starting before FirstUsableLBA")
	}
}

func TestReadDiskLayoutGPT(t *testing.T) {
	const sectorSize = 512
	const totalSectors = 65536
	disk := model.Disk{
		ID:                "nvme0",
		LogicalSectorSize: sectorSize,
		TotalSectors:      totalSectors,
		DiskGUID:          "00112233-4455-4667-8899-AABBCCDDEEFF",
		Partitions: []model.Partition{
			{Index: 1, StartLBA: 2048, EndLBA: 4095, OSRole: model.RoleEFI, GPTName: "EFI system partition"},
			{Index: 2, StartLBA: 4096, EndLBA: 6143, OSRole: model.RoleMSR, GPTName: "Microsoft reserved"},
			{Index: 3, StartLBA: 6144, EndLBA: 26623, OSRole: model.RoleData, GPTName: "Windows 11"},
			{Index: 4, StartLBA: 28672, EndLBA: 32767, OSRole: model.RoleWinRE, GPTName: "Recovery"},
			{Index: 5, StartLBA: 32768, EndLBA: 49151, OSRole: model.RoleLinux, GPTName: "Linux Root"},
			{Index: 6, StartLBA: 49152, EndLBA: 53247, OSRole: model.RoleSwap, GPTName: "Swap"},
		},
	}

	tbl, err := BuildGPTFromDisk(disk)
	if err != nil {
		t.Fatalf("BuildGPTFromDisk failed: %v", err)
	}
	img := newMemDisk(totalSectors, sectorSize)
	if err := WriteGPT(img, tbl); err != nil {
		t.Fatalf("WriteGPT failed: %v", err)
	}

	// Write minimal FAT32, NTFS, ext4, and Swap signatures inside the partitions.
	copy(img.data[2048*sectorSize+82:], "FAT32   ")
	copy(img.data[2048*sectorSize+0x47:], "EFI        ")
	copy(img.data[6144*sectorSize+3:], "NTFS    ")
	binary.LittleEndian.PutUint32(img.data[6144*sectorSize+0x1C:], 6144)
	extOff := 32768*sectorSize + 1024
	binary.LittleEndian.PutUint16(img.data[extOff+0x38:], 0xEF53)
	binary.LittleEndian.PutUint32(img.data[extOff+0x04:], 2048) // 8 MiB
	binary.LittleEndian.PutUint32(img.data[extOff+0x0C:], 512)  // 2 MiB free
	binary.LittleEndian.PutUint32(img.data[extOff+0x18:], 2)    // 4096B blocks
	binary.LittleEndian.PutUint32(img.data[extOff+0x60:], 0x0040)
	copy(img.data[extOff+0x78:], "rootfs")
	copy(img.data[49152*sectorSize+4096-10:], "SWAPSPACE2")

	var out model.Disk
	out.ID = "nvme0"
	out.LogicalSectorSize = sectorSize
	out.TotalSectors = totalSectors
	if err := ReadDiskLayout(img, &out); err != nil {
		t.Fatalf("ReadDiskLayout failed: %v", err)
	}
	if out.TableType != model.TableGPT {
		t.Fatalf("TableType = %s, want gpt", out.TableType)
	}
	if len(out.Partitions) != 6 {
		t.Fatalf("got %d partitions, want 6", len(out.Partitions))
	}
	if out.Partitions[0].OSRole != model.RoleEFI || !out.Partitions[0].IsSystemCritical || out.Partitions[0].Filesystem != model.FSFAT32 {
		t.Fatalf("p1 mismatch: %+v", out.Partitions[0])
	}
	if out.Partitions[1].OSRole != model.RoleMSR || !out.Partitions[1].IsSystemCritical {
		t.Fatalf("p2 mismatch: %+v", out.Partitions[1])
	}
	if out.Partitions[2].OSRole != model.RoleWindowsActive || !out.Partitions[2].IsActiveOS || !out.Partitions[2].IsSystemCritical || out.Partitions[2].Filesystem != model.FSNTFS {
		t.Fatalf("p3 mismatch: %+v", out.Partitions[2])
	}
	if out.Partitions[3].OSRole != model.RoleWinRE || !out.Partitions[3].IsSystemCritical {
		t.Fatalf("p4 mismatch: %+v", out.Partitions[3])
	}
	if out.Partitions[4].OSRole != model.RoleLinux || out.Partitions[4].Filesystem != model.FSExt4 || !out.Partitions[4].UsedKnown || out.Partitions[4].UsedBytes != 1536*4096 {
		t.Fatalf("p5 mismatch: %+v", out.Partitions[4])
	}
	if out.Partitions[5].OSRole != model.RoleSwap || out.Partitions[5].Filesystem != model.FSLinuxSwap {
		t.Fatalf("p6 mismatch: %+v", out.Partitions[5])
	}
	if out.Partitions[0].Alignment != model.Align1MiB {
		t.Fatalf("p1 Alignment = %s, want aligned_1mib", out.Partitions[0].Alignment)
	}
	// Expect gaps: [34..2047], [26624..28671], [53248..65502]
	if len(out.Gaps) != 3 {
		t.Fatalf("got %d gaps, want 3: %+v", len(out.Gaps), out.Gaps)
	}
}

func writeEBR(img *memDisk, ebrLBA, sectorSize uint64, logRelStart, logLen uint32, logType uint8, nextRelStart, nextLen uint32, nextType uint8) {
	off := ebrLBA * sectorSize
	buf := img.data[off : off+sectorSize]
	if logType != 0 {
		buf[446+4] = logType
		binary.LittleEndian.PutUint32(buf[446+8:446+12], logRelStart)
		binary.LittleEndian.PutUint32(buf[446+12:446+16], logLen)
	}
	if nextType != 0 {
		buf[462+4] = nextType
		binary.LittleEndian.PutUint32(buf[462+8:462+12], nextRelStart)
		binary.LittleEndian.PutUint32(buf[462+12:462+16], nextLen)
	}
	buf[510] = 0x55
	buf[511] = 0xAA
}

func TestMBRAndExtendedEBRChain(t *testing.T) {
	const sectorSize = 512
	const totalSectors = 100000
	img := newMemDisk(totalSectors, sectorSize)

	// Bootstrap code, signature, copy-protected flag.
	copy(img.data[0:6], []byte{0xEB, 0x63, 0x90, 0xDE, 0xAD, 0xBE})
	binary.LittleEndian.PutUint32(img.data[440:444], 0x1234ABCD)
	binary.LittleEndian.PutUint16(img.data[444:446], 0x5A5A)

	// Slot 1: bootable NTFS [2048, 22527] (len 20480)
	img.data[446] = 0x80
	img.data[446+4] = 0x07
	binary.LittleEndian.PutUint32(img.data[446+8:446+12], 2048)
	binary.LittleEndian.PutUint32(img.data[446+12:446+16], 20480)

	// Slot 2: extended 0x0F [24576, 84575] (len 60000)
	img.data[462+4] = 0x0F
	binary.LittleEndian.PutUint32(img.data[462+8:462+12], 24576)
	binary.LittleEndian.PutUint32(img.data[462+12:462+16], 60000)

	img.data[510] = 0x55
	img.data[511] = 0xAA

	// EBR 1 at 24576: logical #5 ext4 at +63 (abs 24639), len 10000; next EBR at extBase+12000 (abs 36576)
	writeEBR(img, 24576, sectorSize, 63, 10000, 0x83, 12000, 10000, 0x05)
	// EBR 2 at 36576: logical #6 swap at +63 (abs 36639), len 4096; end of chain
	writeEBR(img, 36576, sectorSize, 63, 4096, 0x82, 0, 0, 0)

	if DetectTableType(img, totalSectors, sectorSize) != model.TableMBR {
		t.Fatal("DetectTableType should detect TableMBR")
	}

	tbl, err := ParseMBR(img, totalSectors, sectorSize)
	if err != nil {
		t.Fatalf("ParseMBR failed: %v", err)
	}
	if tbl.DiskSignature != 0x1234ABCD {
		t.Fatalf("DiskSignature = 0x%08X, want 0x1234ABCD", tbl.DiskSignature)
	}
	if tbl.CopyProtected != 0x5A5A {
		t.Fatalf("CopyProtected = 0x%04X, want 0x5A5A", tbl.CopyProtected)
	}
	if !tbl.Primary[0].Bootable || tbl.Primary[0].StartLBA != 2048 || tbl.Primary[0].SectorCount != 20480 {
		t.Fatalf("Primary[0] mismatch: %+v", tbl.Primary[0])
	}
	if !tbl.Primary[1].IsExtended || tbl.Primary[1].Type != 0x0F {
		t.Fatalf("Primary[1] mismatch: %+v", tbl.Primary[1])
	}
	if len(tbl.Logical) != 2 {
		t.Fatalf("got %d logical entries, want 2: %+v", len(tbl.Logical), tbl.Logical)
	}
	if tbl.Logical[0].Slot != 5 || tbl.Logical[0].StartLBA != 24639 || tbl.Logical[0].Type != 0x83 {
		t.Fatalf("Logical[0] mismatch: %+v", tbl.Logical[0])
	}
	if tbl.Logical[1].Slot != 6 || tbl.Logical[1].StartLBA != 36639 || tbl.Logical[1].Type != 0x82 {
		t.Fatalf("Logical[1] mismatch: %+v", tbl.Logical[1])
	}

	// Update primary #1, skip logical #5, reject resizing extended #2.
	if err := UpdateMBRFromPartitions(tbl, []model.Partition{
		{Index: 1, StartLBA: 2048, EndLBA: 24575},
		{Index: 5, IsLogical: true, StartLBA: 24639, EndLBA: 30000},
	}); err != nil {
		t.Fatalf("UpdateMBRFromPartitions failed: %v", err)
	}
	if err := UpdateMBRFromPartitions(tbl, []model.Partition{
		{Index: 2, IsExtended: true, StartLBA: 24576, EndLBA: 90000},
	}); err == nil {
		t.Fatal("expected error when resizing extended container")
	}

	if err := WriteMBR(img, tbl); err != nil {
		t.Fatalf("WriteMBR failed: %v", err)
	}
	reparsed, err := ParseMBR(img, totalSectors, sectorSize)
	if err != nil {
		t.Fatalf("ParseMBR after WriteMBR failed: %v", err)
	}
	if !bytes.Equal(reparsed.BootCode[0:6], []byte{0xEB, 0x63, 0x90, 0xDE, 0xAD, 0xBE}) {
		t.Fatal("bootstrap code was not preserved")
	}
	if reparsed.DiskSignature != 0x1234ABCD || reparsed.CopyProtected != 0x5A5A {
		t.Fatal("disk signature or copy-protected bytes not preserved")
	}
	if reparsed.Primary[0].SectorCount != 22528 {
		t.Fatalf("updated SectorCount = %d, want 22528", reparsed.Primary[0].SectorCount)
	}

	// ReadDiskLayout skips extended containers from gap calculation and logical partitions from top-level gaps.
	var d model.Disk
	d.ID = "sda"
	d.LogicalSectorSize = sectorSize
	d.TotalSectors = totalSectors
	if err := ReadDiskLayout(img, &d); err != nil {
		t.Fatalf("ReadDiskLayout MBR failed: %v", err)
	}
	if d.TableType != model.TableMBR || d.MBRSignature != 0x1234ABCD {
		t.Fatalf("MBR disk header mismatch: %+v", d)
	}
	if len(d.Partitions) != 4 {
		t.Fatalf("expected 4 partitions (2 primary + 2 logical), got %d", len(d.Partitions))
	}
	if d.Partitions[0].OSRole != model.RoleWindowsActive || !d.Partitions[0].IsSystemCritical {
		t.Fatalf("expected bootable NTFS primary to be RoleWindowsActive: %+v", d.Partitions[0])
	}
}

func TestMBREBRCycleGuardAndMaxDepth(t *testing.T) {
	const sectorSize = 512
	const totalSectors = 100000

	// Self-referential cycle: EBR 1 -> EBR 2 -> EBR 1.
	img := newMemDisk(totalSectors, sectorSize)
	img.data[462+4] = 0x05
	binary.LittleEndian.PutUint32(img.data[462+8:462+12], 2048)
	binary.LittleEndian.PutUint32(img.data[462+12:462+16], 50000)
	img.data[510] = 0x55
	img.data[511] = 0xAA

	writeEBR(img, 2048, sectorSize, 63, 1000, 0x83, 2000, 2000, 0x05)
	writeEBR(img, 4048, sectorSize, 63, 1000, 0x83, 0, 2000, 0x05) // loops back to extBase (2048)

	tbl, err := ParseMBR(img, totalSectors, sectorSize)
	if err != nil {
		t.Fatalf("ParseMBR failed on cyclic EBR: %v", err)
	}
	if len(tbl.Logical) != 2 {
		t.Fatalf("expected 2 logical entries before cycle break, got %d", len(tbl.Logical))
	}
	if len(tbl.Warnings) == 0 || !strings.Contains(tbl.Warnings[0], "cycle") {
		t.Fatalf("expected cycle warning, got %v", tbl.Warnings)
	}

	// Chain exceeding maxEBR (64).
	img2 := newMemDisk(totalSectors, sectorSize)
	img2.data[462+4] = 0x05
	binary.LittleEndian.PutUint32(img2.data[462+8:462+12], 2048)
	binary.LittleEndian.PutUint32(img2.data[462+12:462+16], 80000)
	img2.data[510] = 0x55
	img2.data[511] = 0xAA

	for i := uint32(0); i < 70; i++ {
		ebrLBA := uint64(2048 + i*1000)
		nextType := uint8(0x05)
		nextRel := (i + 1) * 1000
		if i == 69 {
			nextType = 0
			nextRel = 0
		}
		writeEBR(img2, ebrLBA, sectorSize, 63, 500, 0x83, nextRel, 1000, nextType)
	}
	tbl2, err := ParseMBR(img2, totalSectors, sectorSize)
	if err != nil {
		t.Fatalf("ParseMBR failed on long EBR chain: %v", err)
	}
	if len(tbl2.Logical) != 64 {
		t.Fatalf("expected max 64 logical entries, got %d", len(tbl2.Logical))
	}
	if len(tbl2.Warnings) == 0 || !strings.Contains(tbl2.Warnings[0], "maximum depth") {
		t.Fatalf("expected max depth warning, got %v", tbl2.Warnings)
	}
}

func TestGPTHeaderExtraAndCRC32Independence(t *testing.T) {
	const sectorSize = 512
	const totalSectors = 2048
	tbl := CreateEmptyGPT(totalSectors, sectorSize, "ABCDEF01-2345-4678-89AB-CDEF01234567")
	img := newMemDisk(totalSectors, sectorSize)
	if err := WriteGPT(img, tbl); err != nil {
		t.Fatalf("WriteGPT failed: %v", err)
	}

	// Manually recompute Primary and Backup CRCs from raw bytes to verify UEFI compliance.
	prim := make([]byte, 92)
	copy(prim, img.data[sectorSize:sectorSize+92])
	primCRC := binary.LittleEndian.Uint32(prim[16:20])
	clear(prim[16:20])
	if got := crc32.ChecksumIEEE(prim); got != primCRC {
		t.Fatalf("manual primary CRC mismatch: got 0x%08X, want 0x%08X", got, primCRC)
	}

	backOff := (totalSectors - 1) * sectorSize
	back := make([]byte, 92)
	copy(back, img.data[backOff:backOff+92])
	backCRC := binary.LittleEndian.Uint32(back[16:20])
	clear(back[16:20])
	if got := crc32.ChecksumIEEE(back); got != backCRC {
		t.Fatalf("manual backup CRC mismatch: got 0x%08X, want 0x%08X", got, backCRC)
	}
}

type faultGPTWriter struct {
	*memDisk
	writes    int
	failAfter int
	syncs     int
}

func (f *faultGPTWriter) WriteAt(p []byte, off int64) (int, error) {
	if f.writes >= f.failAfter {
		return 0, errors.New("injected write failure")
	}
	f.writes++
	return f.memDisk.WriteAt(p, off)
}

func (f *faultGPTWriter) Sync() error {
	f.syncs++
	return nil
}

func TestWriteGPTCrashAtomicEveryStep(t *testing.T) {
	const sectorSize = 512
	const totalSectors = 4096

	// Baseline committed GPT image with one partition [2048..3071].
	baseTbl := CreateEmptyGPT(totalSectors, sectorSize, "11223344-5566-4788-99AA-BBCCDDEEFF00")
	typeGUID, err := ParseGUID(GUIDBasicData)
	if err != nil {
		t.Fatalf("ParseGUID type: %v", err)
	}
	uniqGUID, err := ParseGUID("AABBCCDD-1122-4333-8444-556677889900")
	if err != nil {
		t.Fatalf("ParseGUID unique: %v", err)
	}
	baseTbl.Entries[0] = GPTEntry{
		TypeGUID:   typeGUID,
		UniqueGUID: uniqGUID,
		FirstLBA:   2048,
		LastLBA:    3071,
		Name:       "Data",
	}

	baseImg := newMemDisk(totalSectors, sectorSize)
	if err := WriteGPT(baseImg, baseTbl); err != nil {
		t.Fatalf("baseline WriteGPT failed: %v", err)
	}

	// Count total WriteAt calls in a clean update (protective MBR + backup entries + backup hdr + primary entries + primary hdr = 5).
	probeImg := newMemDisk(totalSectors, sectorSize)
	copy(probeImg.data, baseImg.data)
	updatedTbl, err := ParseGPT(probeImg, totalSectors, sectorSize)
	if err != nil {
		t.Fatalf("ParseGPT baseline: %v", err)
	}
	updatedTbl.Entries[0].LastLBA = 3583
	probeWriter := &faultGPTWriter{memDisk: probeImg, failAfter: 100}
	if err := WriteGPT(probeWriter, updatedTbl); err != nil {
		t.Fatalf("probe WriteGPT failed: %v", err)
	}
	if probeWriter.writes != 5 {
		t.Fatalf("expected 5 WriteAt calls in WriteGPT, got %d", probeWriter.writes)
	}
	if probeWriter.syncs != 2 {
		t.Fatalf("expected 2 Sync calls (backup + primary), got %d", probeWriter.syncs)
	}

	// Crash after every single WriteAt call (1..4) and verify ParseGPT still returns
	// either the intact old layout (LastLBA=3071) or the intact new layout (LastLBA=3583).
	for failAfter := 0; failAfter < probeWriter.writes; failAfter++ {
		crashImg := newMemDisk(totalSectors, sectorSize)
		copy(crashImg.data, baseImg.data)
		tbl, err := ParseGPT(crashImg, totalSectors, sectorSize)
		if err != nil {
			t.Fatalf("failAfter=%d ParseGPT before write: %v", failAfter, err)
		}
		tbl.Entries[0].LastLBA = 3583

		fw := &faultGPTWriter{memDisk: crashImg, failAfter: failAfter}
		if err := WriteGPT(fw, tbl); err == nil {
			t.Fatalf("failAfter=%d expected WriteGPT error, got nil", failAfter)
		}

		recovered, err := ParseGPT(crashImg, totalSectors, sectorSize)
		if err != nil {
			t.Fatalf("failAfter=%d ParseGPT failed after partial write: %v", failAfter, err)
		}
		gotEnd := recovered.Entries[0].LastLBA
		if gotEnd != 3071 && gotEnd != 3583 {
			t.Fatalf("failAfter=%d unexpected recovered LastLBA=%d (want 3071 or 3583)", failAfter, gotEnd)
		}
		// Writes 0..2: MBR, backup entries, backup header. Primary is still completely intact (3071).
		// Write 3 fails before touching primary entries, so primary remains intact (3071).
		// Write 4 fails after writing new primary entries but before new primary header, so
		// ParseGPT detects primary CRC mismatch and falls back to the intact new backup (3583).
		if failAfter <= 3 && gotEnd != 3071 {
			t.Fatalf("failAfter=%d expected intact old primary layout 3071, got %d", failAfter, gotEnd)
		}
		if failAfter == 4 {
			if gotEnd != 3583 {
				t.Fatalf("failAfter=%d expected new backup layout 3583, got %d", failAfter, gotEnd)
			}
			if !recovered.UsedBackupFallback {
				t.Fatalf("failAfter=%d expected UsedBackupFallback=true when primary is stale/partial", failAfter)
			}
		}
	}
}
