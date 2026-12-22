package table

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/bits"
	"strings"
	"unicode/utf16"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// Standard UEFI/Windows/Linux GPT partition type GUIDs.
const (
	GUIDEFI       = "C12A7328-F81F-11D2-BA4B-00A0C93EC93B"
	GUIDMSR       = "E3C9E316-0B5C-4DB8-817D-F92DF00215AE"
	GUIDBasicData = "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7"
	GUIDWinRE     = "DE94BBA4-06D1-4D40-A16A-BFD50179D6AC"
	GUIDLinuxFS   = "0FC63DAF-8483-4772-8E79-3D69D8477DE4"
	GUIDLinuxSwap = "0657FD6D-A4AB-43C4-84E5-0933C84B4F4F"
)

const (
	gptSignature         = "EFI PART"
	gptRevision          = 0x00010000
	gptHeaderMinSize     = 92
	gptDefaultEntryCount = 128
	gptMinEntrySize      = 128
	gptMaxEntryArraySize = 16 * 1024 * 1024 // 16 MiB safety cap against corrupt headers
	gptNameMaxUnits      = 36               // 72 bytes of UTF-16LE
)

// GPTHeader represents a primary or backup GUID Partition Table header.
type GPTHeader struct {
	Signature                [8]byte
	Revision                 uint32
	HeaderSize               uint32
	HeaderCRC32              uint32
	Reserved                 uint32
	MyLBA                    uint64
	AlternateLBA             uint64
	FirstUsableLBA           uint64
	LastUsableLBA            uint64
	DiskGUID                 [16]byte
	PartitionEntryLBA        uint64
	NumPartitionEntries      uint32
	SizeOfPartitionEntry     uint32
	PartitionEntryArrayCRC32 uint32
	Extra                    []byte
}

// GPTEntry represents a single partition entry inside the GPT entry array.
type GPTEntry struct {
	TypeGUID   [16]byte
	UniqueGUID [16]byte
	FirstLBA   uint64
	LastLBA    uint64
	Attributes uint64
	Name       string
	Extra      []byte
}

// IsUnused reports whether the entry has an all-zero TypeGUID.
func (e GPTEntry) IsUnused() bool {
	return isZeroGUID(e.TypeGUID)
}

// GPTTable holds the full parsed or constructed GPT layout for a disk.
type GPTTable struct {
	ProtectiveMBR      []byte
	SectorSize         uint64
	TotalSectors       uint64
	PrimaryHeader      GPTHeader
	BackupHeader       GPTHeader
	Entries            []GPTEntry
	Warnings           []string
	UsedBackupFallback bool
}

func mulOverflow(a, b uint64) (uint64, bool) {
	hi, lo := bits.Mul64(a, b)
	return lo, hi != 0
}

func isZeroGUID(b [16]byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func isValidSectorSize(sectorSize uint64) bool {
	return sectorSize >= 512 && (sectorSize&(sectorSize-1)) == 0
}

// FormatGUID formats a 16-byte GUID stored in UEFI/Microsoft mixed-endian byte order
// (bytes 0-3 LE, 4-5 LE, 6-7 LE, 8-9 BE, 10-15 BE) as an uppercase hyphenated string.
func FormatGUID(b [16]byte) string {
	d1 := binary.LittleEndian.Uint32(b[0:4])
	d2 := binary.LittleEndian.Uint16(b[4:6])
	d3 := binary.LittleEndian.Uint16(b[6:8])
	return fmt.Sprintf("%08X-%04X-%04X-%02X%02X-%02X%02X%02X%02X%02X%02X",
		d1, d2, d3,
		b[8], b[9],
		b[10], b[11], b[12], b[13], b[14], b[15])
}

// ParseGUID parses a canonical hyphenated GUID string into UEFI/Microsoft mixed-endian byte order
// (bytes 0-3 LE, 4-5 LE, 6-7 LE, 8-9 BE, 10-15 BE).
func ParseGUID(s string) ([16]byte, error) {
	var out [16]byte
	trimmed := strings.TrimSpace(s)
	if len(trimmed) == 38 && trimmed[0] == '{' && trimmed[37] == '}' {
		trimmed = trimmed[1:37]
	}
	if len(trimmed) != 36 ||
		trimmed[8] != '-' || trimmed[13] != '-' ||
		trimmed[18] != '-' || trimmed[23] != '-' {
		return out, fmt.Errorf("invalid GUID format: %q", s)
	}

	hexStr := trimmed[0:8] + trimmed[9:13] + trimmed[14:18] + trimmed[19:23] + trimmed[24:36]
	raw, err := hex.DecodeString(hexStr)
	if err != nil || len(raw) != 16 {
		return out, fmt.Errorf("invalid GUID hex digits: %q", s)
	}

	binary.LittleEndian.PutUint32(out[0:4], binary.BigEndian.Uint32(raw[0:4]))
	binary.LittleEndian.PutUint16(out[4:6], binary.BigEndian.Uint16(raw[4:6]))
	binary.LittleEndian.PutUint16(out[6:8], binary.BigEndian.Uint16(raw[6:8]))
	copy(out[8:16], raw[8:16])
	return out, nil
}

func generateRandomGUID() [16]byte {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		// Deterministic fallback only if OS CSPRNG fails unexpectedly.
		raw = [16]byte{0x41, 0x42, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x89, 0x4A, 0x4B, 0x4C, 0x4D, 0x4E, 0x4F, 0x50}
	}
	// RFC 4122 version 4, variant 1 (encoded in mixed-endian bytes 7 and 8).
	raw[7] = (raw[7] & 0x0F) | 0x40
	raw[8] = (raw[8] & 0x3F) | 0x80
	return raw
}

func decodeUTF16LEName(b []byte) string {
	n := len(b) / 2
	units := make([]uint16, 0, n)
	for i := 0; i < n; i++ {
		u := binary.LittleEndian.Uint16(b[i*2 : i*2+2])
		if u == 0 {
			break
		}
		units = append(units, u)
	}
	if len(units) == 0 {
		return ""
	}
	return string(utf16.Decode(units))
}

func encodeUTF16LEName(name string, dst []byte) {
	clear(dst)
	maxUnits := len(dst) / 2
	var units []uint16
	for _, r := range name {
		encoded := utf16.Encode([]rune{r})
		if len(units)+len(encoded) > maxUnits {
			break
		}
		units = append(units, encoded...)
	}
	for i, u := range units {
		binary.LittleEndian.PutUint16(dst[i*2:i*2+2], u)
	}
}

func buildProtectiveMBR(totalSectors, sectorSize uint64) []byte {
	if sectorSize < 512 {
		sectorSize = 512
	}
	buf := make([]byte, sectorSize)
	span := uint64(0)
	if totalSectors > 1 {
		span = totalSectors - 1
	}
	if span > math.MaxUint32 {
		span = math.MaxUint32
	}
	// Protective MBR partition entry 0 covering LBAs [1, min(totalSectors-1, 0xFFFFFFFF)].
	buf[446] = 0x00 // non-bootable
	buf[447] = 0x00 // start CHS
	buf[448] = 0x02
	buf[449] = 0x00
	buf[450] = 0xEE // EFI GPT protective type
	buf[451] = 0xFF // end CHS (saturated)
	buf[452] = 0xFF
	buf[453] = 0xFF
	binary.LittleEndian.PutUint32(buf[454:458], 1)
	binary.LittleEndian.PutUint32(buf[458:462], uint32(span))
	buf[510] = 0x55
	buf[511] = 0xAA
	return buf
}

func validateProtectiveMBR(buf []byte) []string {
	var warnings []string
	if len(buf) < 512 {
		return []string{"protective MBR sector is shorter than 512 bytes"}
	}
	if buf[510] != 0x55 || buf[511] != 0xAA {
		return []string{"protective MBR is missing 0x55AA boot signature"}
	}
	foundEE := false
	extraEntries := 0
	for i := 0; i < 4; i++ {
		off := 446 + i*16
		ptype := buf[off+4]
		if ptype == 0xEE {
			foundEE = true
			startLBA := binary.LittleEndian.Uint32(buf[off+8 : off+12])
			if startLBA != 1 {
				warnings = append(warnings, fmt.Sprintf("protective MBR 0xEE entry starts at LBA %d instead of 1", startLBA))
			}
		} else if ptype != 0x00 {
			extraEntries++
		}
	}
	if !foundEE {
		warnings = append(warnings, "LBA 0 does not contain a 0xEE protective MBR partition entry")
	} else if extraEntries > 0 {
		warnings = append(warnings, fmt.Sprintf("hybrid MBR detected: %d non-protective partition entries present alongside 0xEE", extraEntries))
	}
	return warnings
}

func parseGPTHeaderBytes(buf []byte) (GPTHeader, error) {
	var h GPTHeader
	if len(buf) < gptHeaderMinSize {
		return h, fmt.Errorf("GPT header buffer too small: %d bytes", len(buf))
	}
	copy(h.Signature[:], buf[0:8])
	if string(h.Signature[:]) != gptSignature {
		return h, fmt.Errorf("invalid GPT signature: %q", string(h.Signature[:]))
	}
	h.Revision = binary.LittleEndian.Uint32(buf[8:12])
	h.HeaderSize = binary.LittleEndian.Uint32(buf[12:16])
	h.HeaderCRC32 = binary.LittleEndian.Uint32(buf[16:20])
	h.Reserved = binary.LittleEndian.Uint32(buf[20:24])
	if h.HeaderSize < gptHeaderMinSize || int(h.HeaderSize) > len(buf) {
		return h, fmt.Errorf("invalid GPT HeaderSize: %d (sector size %d)", h.HeaderSize, len(buf))
	}

	crcBuf := make([]byte, h.HeaderSize)
	copy(crcBuf, buf[:h.HeaderSize])
	crcBuf[16], crcBuf[17], crcBuf[18], crcBuf[19] = 0, 0, 0, 0
	actualCRC := crc32.ChecksumIEEE(crcBuf)
	if actualCRC != h.HeaderCRC32 {
		return h, fmt.Errorf("GPT header CRC32 mismatch: got 0x%08X, header says 0x%08X", actualCRC, h.HeaderCRC32)
	}

	h.MyLBA = binary.LittleEndian.Uint64(buf[24:32])
	h.AlternateLBA = binary.LittleEndian.Uint64(buf[32:40])
	h.FirstUsableLBA = binary.LittleEndian.Uint64(buf[40:48])
	h.LastUsableLBA = binary.LittleEndian.Uint64(buf[48:56])
	copy(h.DiskGUID[:], buf[56:72])
	h.PartitionEntryLBA = binary.LittleEndian.Uint64(buf[72:80])
	h.NumPartitionEntries = binary.LittleEndian.Uint32(buf[80:84])
	h.SizeOfPartitionEntry = binary.LittleEndian.Uint32(buf[84:88])
	h.PartitionEntryArrayCRC32 = binary.LittleEndian.Uint32(buf[88:92])
	if h.HeaderSize > gptHeaderMinSize {
		h.Extra = make([]byte, h.HeaderSize-gptHeaderMinSize)
		copy(h.Extra, buf[gptHeaderMinSize:h.HeaderSize])
	}
	return h, nil
}

func serializeGPTHeader(h *GPTHeader, sectorSize uint64) []byte {
	hdrSize := h.HeaderSize
	if hdrSize < gptHeaderMinSize {
		hdrSize = gptHeaderMinSize
	}
	if uint64(hdrSize) > sectorSize {
		hdrSize = uint32(sectorSize)
	}
	rev := h.Revision
	if rev == 0 {
		rev = gptRevision
	}
	buf := make([]byte, sectorSize)
	copy(buf[0:8], gptSignature)
	binary.LittleEndian.PutUint32(buf[8:12], rev)
	binary.LittleEndian.PutUint32(buf[12:16], hdrSize)
	// [16:20] CRC32 left zeroed during CRC computation.
	binary.LittleEndian.PutUint32(buf[20:24], 0)
	binary.LittleEndian.PutUint64(buf[24:32], h.MyLBA)
	binary.LittleEndian.PutUint64(buf[32:40], h.AlternateLBA)
	binary.LittleEndian.PutUint64(buf[40:48], h.FirstUsableLBA)
	binary.LittleEndian.PutUint64(buf[48:56], h.LastUsableLBA)
	copy(buf[56:72], h.DiskGUID[:])
	binary.LittleEndian.PutUint64(buf[72:80], h.PartitionEntryLBA)
	binary.LittleEndian.PutUint32(buf[80:84], h.NumPartitionEntries)
	binary.LittleEndian.PutUint32(buf[84:88], h.SizeOfPartitionEntry)
	binary.LittleEndian.PutUint32(buf[88:92], h.PartitionEntryArrayCRC32)
	if hdrSize > gptHeaderMinSize && len(h.Extra) > 0 {
		n := int(hdrSize) - gptHeaderMinSize
		if n > len(h.Extra) {
			n = len(h.Extra)
		}
		copy(buf[gptHeaderMinSize:gptHeaderMinSize+n], h.Extra[:n])
	}

	crc := crc32.ChecksumIEEE(buf[:hdrSize])
	binary.LittleEndian.PutUint32(buf[16:20], crc)

	copy(h.Signature[:], gptSignature)
	h.Revision = rev
	h.HeaderSize = hdrSize
	h.HeaderCRC32 = crc
	h.Reserved = 0
	return buf
}

func parseGPTEntriesBytes(data []byte, numEntries, entrySize uint32) []GPTEntry {
	entries := make([]GPTEntry, numEntries)
	for i := uint32(0); i < numEntries; i++ {
		off := uint64(i) * uint64(entrySize)
		raw := data[off : off+uint64(entrySize)]
		var e GPTEntry
		copy(e.TypeGUID[:], raw[0:16])
		copy(e.UniqueGUID[:], raw[16:32])
		e.FirstLBA = binary.LittleEndian.Uint64(raw[32:40])
		e.LastLBA = binary.LittleEndian.Uint64(raw[40:48])
		e.Attributes = binary.LittleEndian.Uint64(raw[48:56])
		e.Name = decodeUTF16LEName(raw[56:128])
		if entrySize > gptMinEntrySize {
			e.Extra = make([]byte, entrySize-gptMinEntrySize)
			copy(e.Extra, raw[gptMinEntrySize:entrySize])
		}
		entries[i] = e
	}
	return entries
}

func serializeGPTEntries(entries []GPTEntry, numEntries, entrySize uint32) []byte {
	total := uint64(numEntries) * uint64(entrySize)
	buf := make([]byte, total)
	limit := len(entries)
	if uint64(limit) > uint64(numEntries) {
		limit = int(numEntries)
	}
	for i := 0; i < limit; i++ {
		e := entries[i]
		off := uint64(i) * uint64(entrySize)
		raw := buf[off : off+uint64(entrySize)]
		copy(raw[0:16], e.TypeGUID[:])
		copy(raw[16:32], e.UniqueGUID[:])
		binary.LittleEndian.PutUint64(raw[32:40], e.FirstLBA)
		binary.LittleEndian.PutUint64(raw[40:48], e.LastLBA)
		binary.LittleEndian.PutUint64(raw[48:56], e.Attributes)
		encodeUTF16LEName(e.Name, raw[56:128])
		if entrySize > gptMinEntrySize && len(e.Extra) > 0 {
			n := int(entrySize) - gptMinEntrySize
			if n > len(e.Extra) {
				n = len(e.Extra)
			}
			copy(raw[gptMinEntrySize:gptMinEntrySize+n], e.Extra[:n])
		}
	}
	return buf
}

func parseAndValidateGPTAt(r io.ReaderAt, headerLBA, totalSectors, sectorSize uint64) (GPTHeader, []GPTEntry, error) {
	var h GPTHeader
	off, ov := mulOverflow(headerLBA, sectorSize)
	if ov || off > math.MaxInt64 {
		return h, nil, fmt.Errorf("GPT header LBA %d overflows offset", headerLBA)
	}
	hdrBuf := make([]byte, sectorSize)
	if !readAtExact(r, off, hdrBuf) {
		return h, nil, fmt.Errorf("failed to read GPT header at LBA %d", headerLBA)
	}
	h, err := parseGPTHeaderBytes(hdrBuf)
	if err != nil {
		return h, nil, fmt.Errorf("LBA %d: %w", headerLBA, err)
	}
	if h.MyLBA != headerLBA {
		return h, nil, fmt.Errorf("LBA %d: header MyLBA mismatch (got %d)", headerLBA, h.MyLBA)
	}
	if h.NumPartitionEntries == 0 || h.SizeOfPartitionEntry < gptMinEntrySize || h.SizeOfPartitionEntry%8 != 0 {
		return h, nil, fmt.Errorf("LBA %d: invalid partition entry geometry (%d x %d)", headerLBA, h.NumPartitionEntries, h.SizeOfPartitionEntry)
	}
	if h.FirstUsableLBA > h.LastUsableLBA || h.LastUsableLBA >= totalSectors {
		return h, nil, fmt.Errorf("LBA %d: usable LBA range [%d, %d] invalid for %d sectors", headerLBA, h.FirstUsableLBA, h.LastUsableLBA, totalSectors)
	}

	arrayBytes, ov := mulOverflow(uint64(h.NumPartitionEntries), uint64(h.SizeOfPartitionEntry))
	if ov || arrayBytes > gptMaxEntryArraySize {
		return h, nil, fmt.Errorf("LBA %d: partition entry array size %d exceeds limit", headerLBA, arrayBytes)
	}
	entryOff, ov := mulOverflow(h.PartitionEntryLBA, sectorSize)
	if ov || entryOff > math.MaxInt64 {
		return h, nil, fmt.Errorf("LBA %d: partition entry array offset overflows", headerLBA)
	}
	totalBytes, ov := mulOverflow(totalSectors, sectorSize)
	if ov || entryOff > totalBytes || arrayBytes > totalBytes-entryOff {
		return h, nil, fmt.Errorf("LBA %d: partition entry array extends past end of disk", headerLBA)
	}

	entryBuf := make([]byte, arrayBytes)
	if !readAtExact(r, entryOff, entryBuf) {
		return h, nil, fmt.Errorf("LBA %d: failed to read partition entry array at LBA %d", headerLBA, h.PartitionEntryLBA)
	}
	actualEntriesCRC := crc32.ChecksumIEEE(entryBuf)
	if actualEntriesCRC != h.PartitionEntryArrayCRC32 {
		return h, nil, fmt.Errorf("LBA %d: partition entry array CRC32 mismatch: got 0x%08X, header says 0x%08X",
			headerLBA, actualEntriesCRC, h.PartitionEntryArrayCRC32)
	}

	return h, parseGPTEntriesBytes(entryBuf, h.NumPartitionEntries, h.SizeOfPartitionEntry), nil
}

// ParseGPT reads and validates a GPT table from r, supporting both 512B and 4096B sectors
// and falling back cleanly to the backup header if the primary header or entries are corrupt.
func ParseGPT(r io.ReaderAt, totalSectors, sectorSize uint64) (*GPTTable, error) {
	if r == nil {
		return nil, errors.New("reader is nil")
	}
	if !isValidSectorSize(sectorSize) {
		return nil, fmt.Errorf("unsupported sector size: %d", sectorSize)
	}
	if totalSectors < 6 {
		return nil, fmt.Errorf("disk too small for GPT: %d sectors", totalSectors)
	}

	tbl := &GPTTable{
		SectorSize:   sectorSize,
		TotalSectors: totalSectors,
	}

	mbrBuf := make([]byte, sectorSize)
	if readAtExact(r, 0, mbrBuf) {
		tbl.ProtectiveMBR = mbrBuf
		tbl.Warnings = append(tbl.Warnings, validateProtectiveMBR(mbrBuf)...)
	} else {
		tbl.Warnings = append(tbl.Warnings, "failed to read protective MBR at LBA 0")
	}

	primHdr, primEntries, primErr := parseAndValidateGPTAt(r, 1, totalSectors, sectorSize)

	// Candidate backup LBAs: AlternateLBA reported by primary (if plausible), then totalSectors-1.
	var backupCandidates []uint64
	if primHdr.AlternateLBA > 1 && primHdr.AlternateLBA < totalSectors {
		backupCandidates = append(backupCandidates, primHdr.AlternateLBA)
	}
	lastLBA := totalSectors - 1
	if len(backupCandidates) == 0 || backupCandidates[0] != lastLBA {
		backupCandidates = append(backupCandidates, lastLBA)
	}

	var backHdr GPTHeader
	var backEntries []GPTEntry
	backErr := errors.New("backup GPT header not found")
	for _, cand := range backupCandidates {
		h, entries, err := parseAndValidateGPTAt(r, cand, totalSectors, sectorSize)
		if err == nil {
			backHdr, backEntries, backErr = h, entries, nil
			break
		}
		backErr = err
	}

	switch {
	case primErr == nil:
		tbl.PrimaryHeader = primHdr
		tbl.Entries = primEntries
		if backErr == nil {
			tbl.BackupHeader = backHdr
		} else {
			tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("backup GPT validation failed: %v", backErr))
		}
		return tbl, nil

	case backErr == nil:
		tbl.UsedBackupFallback = true
		tbl.BackupHeader = backHdr
		tbl.Entries = backEntries
		// Synthesize a usable primary header mirror so callers inspecting PrimaryHeader or
		// repairing the table with WriteGPT retain DiskGUID, bounds, and entry geometry.
		tbl.PrimaryHeader = backHdr
		tbl.PrimaryHeader.MyLBA = 1
		tbl.PrimaryHeader.AlternateLBA = backHdr.MyLBA
		tbl.PrimaryHeader.PartitionEntryLBA = 2
		tbl.PrimaryHeader.HeaderCRC32 = 0
		tbl.Warnings = append(tbl.Warnings, fmt.Sprintf("primary GPT corrupt (%v); fell back to valid backup GPT at LBA %d", primErr, backHdr.MyLBA))
		return tbl, nil

	default:
		return nil, fmt.Errorf("both primary (%v) and backup (%v) GPT headers are invalid", primErr, backErr)
	}
}

func gptLayoutGeometry(totalSectors, sectorSize uint64, numEntries, entrySize uint32) (entryArrayBytes, entryArraySectors, firstUsable, lastUsable, backupEntryLBA, backupHeaderLBA uint64, err error) {
	if !isValidSectorSize(sectorSize) {
		return 0, 0, 0, 0, 0, 0, fmt.Errorf("unsupported sector size: %d", sectorSize)
	}
	if entrySize < gptMinEntrySize || entrySize%8 != 0 {
		return 0, 0, 0, 0, 0, 0, fmt.Errorf("invalid GPT entry size: %d", entrySize)
	}
	arrayBytes, ov := mulOverflow(uint64(numEntries), uint64(entrySize))
	if ov || arrayBytes == 0 || arrayBytes > gptMaxEntryArraySize {
		return 0, 0, 0, 0, 0, 0, fmt.Errorf("invalid GPT entry array size: %d", arrayBytes)
	}
	arraySectors := (arrayBytes + sectorSize - 1) / sectorSize
	// Need MBR (1) + PrimaryHdr (1) + PrimaryEntries + >=1 usable + BackupEntries + BackupHdr (1).
	minSectors := 2*arraySectors + 4
	if totalSectors < minSectors {
		return 0, 0, 0, 0, 0, 0, fmt.Errorf("disk too small (%d sectors) for GPT requiring at least %d sectors", totalSectors, minSectors)
	}
	backupHdr := totalSectors - 1
	backupEntry := backupHdr - arraySectors
	return arrayBytes, arraySectors, 2 + arraySectors, backupEntry - 1, backupEntry, backupHdr, nil
}

func refreshGPTHeaders(tbl *GPTTable) (entryArray []byte, entryArrayBytes uint64, primarySector, backupSector []byte, backupEntryLBA uint64, err error) {
	sectorSize := tbl.SectorSize
	if sectorSize == 0 {
		sectorSize = 512
	}
	entrySize := tbl.PrimaryHeader.SizeOfPartitionEntry
	if entrySize == 0 {
		entrySize = tbl.BackupHeader.SizeOfPartitionEntry
	}
	if entrySize == 0 {
		entrySize = gptMinEntrySize
	}
	numEntries := tbl.PrimaryHeader.NumPartitionEntries
	if numEntries == 0 {
		numEntries = tbl.BackupHeader.NumPartitionEntries
	}
	if numEntries == 0 {
		numEntries = gptDefaultEntryCount
	}
	if uint64(len(tbl.Entries)) > uint64(numEntries) {
		if uint64(len(tbl.Entries)) > math.MaxUint32 {
			return nil, 0, nil, nil, 0, errors.New("too many GPT entries")
		}
		numEntries = uint32(len(tbl.Entries))
	}

	arrayBytes, arraySectors, minFirst, maxLast, backEntryLBA, backHdrLBA, err :=
		gptLayoutGeometry(tbl.TotalSectors, sectorSize, numEntries, entrySize)
	if err != nil {
		return nil, 0, nil, nil, 0, err
	}

	diskGUID := tbl.PrimaryHeader.DiskGUID
	if isZeroGUID(diskGUID) {
		diskGUID = tbl.BackupHeader.DiskGUID
	}
	firstUsable := tbl.PrimaryHeader.FirstUsableLBA
	if firstUsable < minFirst || firstUsable > maxLast {
		firstUsable = minFirst
	}
	lastUsable := tbl.PrimaryHeader.LastUsableLBA
	if lastUsable < firstUsable || lastUsable > maxLast {
		lastUsable = maxLast
	}

	hdrSize := tbl.PrimaryHeader.HeaderSize
	if hdrSize < gptHeaderMinSize || uint64(hdrSize) > sectorSize {
		hdrSize = gptHeaderMinSize
	}
	rev := tbl.PrimaryHeader.Revision
	if rev == 0 {
		rev = gptRevision
	}

	rawEntries := serializeGPTEntries(tbl.Entries, numEntries, entrySize)
	entriesCRC := crc32.ChecksumIEEE(rawEntries[:arrayBytes])

	paddedEntries := rawEntries
	paddedLen := arraySectors * sectorSize
	if uint64(len(paddedEntries)) < paddedLen {
		paddedEntries = make([]byte, paddedLen)
		copy(paddedEntries, rawEntries)
	}

	prim := GPTHeader{
		Revision:                 rev,
		HeaderSize:               hdrSize,
		MyLBA:                    1,
		AlternateLBA:             backHdrLBA,
		FirstUsableLBA:           firstUsable,
		LastUsableLBA:            lastUsable,
		DiskGUID:                 diskGUID,
		PartitionEntryLBA:        2,
		NumPartitionEntries:      numEntries,
		SizeOfPartitionEntry:     entrySize,
		PartitionEntryArrayCRC32: entriesCRC,
		Extra:                    tbl.PrimaryHeader.Extra,
	}
	back := GPTHeader{
		Revision:                 rev,
		HeaderSize:               hdrSize,
		MyLBA:                    backHdrLBA,
		AlternateLBA:             1,
		FirstUsableLBA:           firstUsable,
		LastUsableLBA:            lastUsable,
		DiskGUID:                 diskGUID,
		PartitionEntryLBA:        backEntryLBA,
		NumPartitionEntries:      numEntries,
		SizeOfPartitionEntry:     entrySize,
		PartitionEntryArrayCRC32: entriesCRC,
		Extra:                    tbl.PrimaryHeader.Extra,
	}

	primBuf := serializeGPTHeader(&prim, sectorSize)
	backBuf := serializeGPTHeader(&back, sectorSize)
	tbl.PrimaryHeader = prim
	tbl.BackupHeader = back
	return paddedEntries, arrayBytes, primBuf, backBuf, backEntryLBA, nil
}

// CreateEmptyGPT creates a valid empty GPTTable with proper FirstUsableLBA and LastUsableLBA
// for the given totalSectors and logical sectorSize (e.g. 512 or 4096 bytes).
func CreateEmptyGPT(totalSectors, sectorSize uint64, diskGUID string) *GPTTable {
	if sectorSize == 0 {
		sectorSize = 512
	}
	guidBytes, err := ParseGUID(diskGUID)
	if diskGUID == "" || err != nil {
		guidBytes = generateRandomGUID()
	}

	entryArraySectors := (uint64(gptDefaultEntryCount*gptMinEntrySize) + sectorSize - 1) / sectorSize
	firstUsable := 2 + entryArraySectors
	var backHdrLBA, backEntryLBA, lastUsable uint64
	if totalSectors > entryArraySectors+1 {
		backHdrLBA = totalSectors - 1
		backEntryLBA = backHdrLBA - entryArraySectors
		if backEntryLBA > 0 {
			lastUsable = backEntryLBA - 1
		}
	}

	tbl := &GPTTable{
		ProtectiveMBR: buildProtectiveMBR(totalSectors, sectorSize),
		SectorSize:    sectorSize,
		TotalSectors:  totalSectors,
		PrimaryHeader: GPTHeader{
			Revision:             gptRevision,
			HeaderSize:           gptHeaderMinSize,
			MyLBA:                1,
			AlternateLBA:         backHdrLBA,
			FirstUsableLBA:       firstUsable,
			LastUsableLBA:        lastUsable,
			DiskGUID:             guidBytes,
			PartitionEntryLBA:    2,
			NumPartitionEntries:  gptDefaultEntryCount,
			SizeOfPartitionEntry: gptMinEntrySize,
		},
		BackupHeader: GPTHeader{
			Revision:             gptRevision,
			HeaderSize:           gptHeaderMinSize,
			MyLBA:                backHdrLBA,
			AlternateLBA:         1,
			FirstUsableLBA:       firstUsable,
			LastUsableLBA:        lastUsable,
			DiskGUID:             guidBytes,
			PartitionEntryLBA:    backEntryLBA,
			NumPartitionEntries:  gptDefaultEntryCount,
			SizeOfPartitionEntry: gptMinEntrySize,
		},
		Entries: make([]GPTEntry, gptDefaultEntryCount),
	}

	_, _, _, _, _, _ = refreshGPTHeaders(tbl)
	return tbl
}

// WriteGPT writes the protective MBR, entry arrays, and independently CRC'd primary and backup
// GPT headers to w, preserving existing protective MBR bytes, DiskGUID, usable bounds, and
// every entry's TypeGUID, UniqueGUID, Attributes, and UTF-16LE Name.
func WriteGPT(w io.WriterAt, tbl *GPTTable) error {
	if w == nil {
		return errors.New("writer is nil")
	}
	if tbl == nil {
		return errors.New("GPT table is nil")
	}
	sectorSize := tbl.SectorSize
	if sectorSize == 0 {
		sectorSize = 512
	}

	paddedEntries, _, primBuf, backBuf, backEntryLBA, err := refreshGPTHeaders(tbl)
	if err != nil {
		return err
	}

	var mbrBuf []byte
	if len(tbl.ProtectiveMBR) >= 512 {
		mbrBuf = make([]byte, sectorSize)
		copy(mbrBuf, tbl.ProtectiveMBR)
	} else {
		mbrBuf = buildProtectiveMBR(tbl.TotalSectors, sectorSize)
	}

	primEntryOff, ov := mulOverflow(2, sectorSize)
	if ov || primEntryOff > math.MaxInt64 {
		return errors.New("primary entry array offset overflow")
	}
	backEntryOff, ov := mulOverflow(backEntryLBA, sectorSize)
	if ov || backEntryOff > math.MaxInt64 {
		return errors.New("backup entry array offset overflow")
	}
	backHdrOff, ov := mulOverflow(tbl.BackupHeader.MyLBA, sectorSize)
	if ov || backHdrOff > math.MaxInt64 {
		return errors.New("backup header offset overflow")
	}

	type syncer interface {
		Sync() error
	}

	if _, err := w.WriteAt(mbrBuf, 0); err != nil {
		return fmt.Errorf("write protective MBR: %w", err)
	}
	// Crash-atomic order: commit backup GPT first (entries then header + sync)
	// before touching primary GPT, ensuring at least one valid CRC32 GPT copy
	// exists after any power loss or partial write.
	if _, err := w.WriteAt(paddedEntries, int64(backEntryOff)); err != nil {
		return fmt.Errorf("write backup GPT entry array: %w", err)
	}
	if _, err := w.WriteAt(backBuf, int64(backHdrOff)); err != nil {
		return fmt.Errorf("write backup GPT header: %w", err)
	}
	if s, ok := w.(syncer); ok {
		if err := s.Sync(); err != nil {
			return fmt.Errorf("sync backup GPT: %w", err)
		}
	}
	if _, err := w.WriteAt(paddedEntries, int64(primEntryOff)); err != nil {
		return fmt.Errorf("write primary GPT entry array: %w", err)
	}
	if _, err := w.WriteAt(primBuf, int64(sectorSize)); err != nil {
		return fmt.Errorf("write primary GPT header: %w", err)
	}
	if s, ok := w.(syncer); ok {
		if err := s.Sync(); err != nil {
			return fmt.Errorf("sync primary GPT: %w", err)
		}
	}

	tbl.ProtectiveMBR = mbrBuf
	tbl.UsedBackupFallback = false
	return nil
}

// UpdateGPTFromPartitions updates FirstLBA and LastLBA for each partition in parts while
// preserving each GPT entry's TypeGUID, UniqueGUID, Attributes, and Name. Entries are matched
// by UniqueGUID first, falling back to Index-1.
func UpdateGPTFromPartitions(tbl *GPTTable, parts []model.Partition) error {
	if tbl == nil {
		return errors.New("GPT table is nil")
	}
	guidIndex := make(map[string]int, len(tbl.Entries))
	for i, e := range tbl.Entries {
		if !isZeroGUID(e.UniqueGUID) {
			guidIndex[FormatGUID(e.UniqueGUID)] = i
		}
	}

	firstUsable := tbl.PrimaryHeader.FirstUsableLBA
	lastUsable := tbl.PrimaryHeader.LastUsableLBA
	checkBounds := firstUsable > 0 && lastUsable >= firstUsable
	touched := make(map[int]bool, len(parts))

	for _, p := range parts {
		if p.StartLBA > p.EndLBA {
			return fmt.Errorf("partition %q has invalid LBA range [%d, %d]", p.DisplayName(), p.StartLBA, p.EndLBA)
		}
		if checkBounds && (p.StartLBA < firstUsable || p.EndLBA > lastUsable) {
			return fmt.Errorf("partition %q LBA range [%d, %d] outside usable range [%d, %d]",
				p.DisplayName(), p.StartLBA, p.EndLBA, firstUsable, lastUsable)
		}

		slot := -1
		if p.UniqueGUID != "" {
			if parsed, err := ParseGUID(p.UniqueGUID); err == nil {
				if idx, ok := guidIndex[FormatGUID(parsed)]; ok {
					slot = idx
				}
			}
		}
		if slot == -1 {
			cand := p.Index - 1
			if cand >= 0 && cand < len(tbl.Entries) {
				slot = cand
			}
		}
		if slot < 0 || slot >= len(tbl.Entries) {
			return fmt.Errorf("could not match partition %q (index %d, guid %q) to a GPT entry", p.DisplayName(), p.Index, p.UniqueGUID)
		}
		if touched[slot] {
			return fmt.Errorf("multiple partitions map to GPT entry slot %d", slot+1)
		}
		touched[slot] = true

		tbl.Entries[slot].FirstLBA = p.StartLBA
		tbl.Entries[slot].LastLBA = p.EndLBA
	}
	return nil
}

func defaultTypeGUIDForPartition(p model.Partition) string {
	switch p.OSRole {
	case model.RoleEFI:
		return GUIDEFI
	case model.RoleMSR:
		return GUIDMSR
	case model.RoleWinRE:
		return GUIDWinRE
	case model.RoleSwap:
		return GUIDLinuxSwap
	case model.RoleLinux:
		return GUIDLinuxFS
	}
	switch p.Filesystem {
	case model.FSLinuxSwap:
		return GUIDLinuxSwap
	case model.FSExt2, model.FSExt3, model.FSExt4, model.FSBtrfs, model.FSXFS, model.FSLUKS:
		return GUIDLinuxFS
	}
	return GUIDBasicData
}

// BuildGPTFromDisk constructs a valid GPTTable from a model.Disk definition.
func BuildGPTFromDisk(disk model.Disk) (*GPTTable, error) {
	sectorSize := disk.LogicalSectorSize
	if sectorSize == 0 {
		sectorSize = 512
	}
	if !isValidSectorSize(sectorSize) {
		return nil, fmt.Errorf("unsupported logical sector size: %d", sectorSize)
	}
	totalSectors := disk.TotalSectors
	if totalSectors == 0 && disk.SizeBytes > 0 {
		totalSectors = disk.SizeBytes / sectorSize
	}

	tbl := CreateEmptyGPT(totalSectors, sectorSize, disk.DiskGUID)
	numEntries := uint32(gptDefaultEntryCount)
	if len(disk.Partitions) > int(numEntries) {
		numEntries = uint32(len(disk.Partitions))
		tbl.Entries = make([]GPTEntry, numEntries)
		tbl.PrimaryHeader.NumPartitionEntries = numEntries
		tbl.BackupHeader.NumPartitionEntries = numEntries
	}

	_, _, minFirst, maxLast, _, _, err := gptLayoutGeometry(totalSectors, sectorSize, numEntries, gptMinEntrySize)
	if err != nil {
		return nil, err
	}
	firstUsable, lastUsable := minFirst, maxLast
	if disk.FirstUsableLBA >= minFirst && disk.LastUsableLBA <= maxLast && disk.FirstUsableLBA <= disk.LastUsableLBA {
		firstUsable = disk.FirstUsableLBA
		lastUsable = disk.LastUsableLBA
	}
	tbl.PrimaryHeader.FirstUsableLBA = firstUsable
	tbl.PrimaryHeader.LastUsableLBA = lastUsable
	tbl.BackupHeader.FirstUsableLBA = firstUsable
	tbl.BackupHeader.LastUsableLBA = lastUsable

	used := make([]bool, len(tbl.Entries))
	for _, p := range disk.Partitions {
		if p.StartLBA > p.EndLBA {
			return nil, fmt.Errorf("partition %q has invalid LBA range [%d, %d]", p.DisplayName(), p.StartLBA, p.EndLBA)
		}
		if p.StartLBA < firstUsable || p.EndLBA > lastUsable {
			return nil, fmt.Errorf("partition %q LBA range [%d, %d] outside usable range [%d, %d]",
				p.DisplayName(), p.StartLBA, p.EndLBA, firstUsable, lastUsable)
		}

		slot := -1
		if p.Index >= 1 && p.Index <= len(tbl.Entries) && !used[p.Index-1] {
			slot = p.Index - 1
		} else {
			for i := range tbl.Entries {
				if !used[i] {
					slot = i
					break
				}
			}
		}
		if slot < 0 {
			return nil, errors.New("no free GPT entry slots remaining")
		}
		used[slot] = true

		typeGUIDStr := p.TypeGUID
		if typeGUIDStr == "" {
			typeGUIDStr = defaultTypeGUIDForPartition(p)
		}
		typeGUID, err := ParseGUID(typeGUIDStr)
		if err != nil {
			return nil, fmt.Errorf("partition %q invalid TypeGUID %q: %w", p.DisplayName(), typeGUIDStr, err)
		}

		var uniqueGUID [16]byte
		if p.UniqueGUID != "" {
			uniqueGUID, err = ParseGUID(p.UniqueGUID)
			if err != nil {
				return nil, fmt.Errorf("partition %q invalid UniqueGUID %q: %w", p.DisplayName(), p.UniqueGUID, err)
			}
		} else {
			uniqueGUID = generateRandomGUID()
		}

		name := p.GPTName
		if name == "" {
			name = p.Label
		}
		tbl.Entries[slot] = GPTEntry{
			TypeGUID:   typeGUID,
			UniqueGUID: uniqueGUID,
			FirstLBA:   p.StartLBA,
			LastLBA:    p.EndLBA,
			Attributes: p.Attributes,
			Name:       name,
		}
	}

	if _, _, _, _, _, err := refreshGPTHeaders(tbl); err != nil {
		return nil, err
	}
	return tbl, nil
}

// DetectTableType inspects r to determine whether it holds a valid GPT or MBR partition table.
func DetectTableType(r io.ReaderAt, totalSectors, sectorSize uint64) model.PartitionTableType {
	if r == nil {
		return model.TableUnknown
	}
	if sectorSize == 0 {
		sectorSize = 512
	}
	if totalSectors >= 6 {
		if _, err := ParseGPT(r, totalSectors, sectorSize); err == nil {
			return model.TableGPT
		}
	} else {
		var sig [8]byte
		if readAtExact(r, sectorSize, sig[:]) && bytes.Equal(sig[:], []byte(gptSignature)) {
			return model.TableGPT
		}
	}

	if mbr, err := ParseMBR(r, totalSectors, sectorSize); err == nil {
		hasOnlyProtective := false
		hasOther := false
		for _, e := range mbr.Primary {
			if e.Type == 0xEE {
				hasOnlyProtective = true
			} else if e.Type != 0x00 {
				hasOther = true
			}
		}
		if hasOnlyProtective && !hasOther {
			return model.TableUnknown
		}
		return model.TableMBR
	}
	return model.TableUnknown
}

func classifyPartitionRole(typeGUID string, mbrType uint8, bootable bool, fs model.FilesystemType, label, gptName string, activeWindowsSeen *bool) (model.OSRole, bool, bool) {
	combined := strings.ToLower(strings.TrimSpace(label) + " " + strings.TrimSpace(gptName))
	labelLower := strings.ToLower(strings.TrimSpace(label))
	gptLower := strings.ToLower(strings.TrimSpace(gptName))

	isRecoveryName := strings.Contains(combined, "winre") || strings.Contains(combined, "recovery")
	isWindowsName := strings.Contains(combined, "windows") ||
		strings.Contains(combined, "win10") ||
		strings.Contains(combined, "win11") ||
		labelLower == "win" || labelLower == "os" ||
		gptLower == "win" || gptLower == "os"

	switch typeGUID {
	case GUIDEFI:
		return model.RoleEFI, false, true
	case GUIDMSR:
		return model.RoleMSR, false, true
	case GUIDWinRE:
		return model.RoleWinRE, false, true
	case GUIDLinuxSwap:
		return model.RoleSwap, false, false
	case GUIDLinuxFS:
		return model.RoleLinux, false, false
	}

	if typeGUID == "" {
		switch mbrType {
		case 0xEF:
			return model.RoleEFI, false, true
		case 0x27:
			return model.RoleWinRE, false, true
		case 0x82:
			return model.RoleSwap, false, false
		case 0x83:
			return model.RoleLinux, false, false
		}
	}

	if isRecoveryName {
		return model.RoleWinRE, false, true
	}
	switch fs {
	case model.FSLinuxSwap:
		return model.RoleSwap, false, false
	case model.FSExt2, model.FSExt3, model.FSExt4, model.FSBtrfs, model.FSXFS, model.FSLUKS:
		return model.RoleLinux, false, false
	}
	if isWindowsName {
		if !*activeWindowsSeen {
			*activeWindowsSeen = true
			return model.RoleWindowsActive, true, true
		}
		return model.RoleWindowsOther, false, false
	}
	if typeGUID == "" && bootable && mbrType == 0x07 && !*activeWindowsSeen && !strings.Contains(combined, "data") && !strings.Contains(combined, "games") {
		*activeWindowsSeen = true
		return model.RoleWindowsActive, true, true
	}
	return model.RoleData, false, false
}

func makePartitionID(diskID string, index int) string {
	if diskID != "" {
		return fmt.Sprintf("%s-p%d", diskID, index)
	}
	return fmt.Sprintf("p%d", index)
}

// ReadDiskLayout detects the partition table on r, populates disk metadata, partitions,
// probed filesystem info, OS roles, critical flags, alignment, and unallocated gaps.
func ReadDiskLayout(r io.ReaderAt, disk *model.Disk) error {
	if r == nil {
		return errors.New("reader is nil")
	}
	if disk == nil {
		return errors.New("disk is nil")
	}
	if disk.LogicalSectorSize == 0 {
		disk.LogicalSectorSize = 512
	}
	if disk.PhysicalSectorSize == 0 {
		disk.PhysicalSectorSize = disk.LogicalSectorSize
	}
	if disk.TotalSectors == 0 && disk.SizeBytes > 0 {
		disk.TotalSectors = disk.SizeBytes / disk.LogicalSectorSize
	}
	if disk.SizeBytes == 0 && disk.TotalSectors > 0 {
		if sz, ov := mulOverflow(disk.TotalSectors, disk.LogicalSectorSize); !ov {
			disk.SizeBytes = sz
		}
	}

	sectorSize := disk.LogicalSectorSize
	tableType := DetectTableType(r, disk.TotalSectors, sectorSize)
	activeWindowsSeen := false

	switch tableType {
	case model.TableGPT:
		tbl, err := ParseGPT(r, disk.TotalSectors, sectorSize)
		if err != nil {
			return err
		}
		disk.TableType = model.TableGPT
		disk.DiskGUID = FormatGUID(tbl.PrimaryHeader.DiskGUID)
		disk.MBRSignature = 0
		disk.FirstUsableLBA = tbl.PrimaryHeader.FirstUsableLBA
		disk.LastUsableLBA = tbl.PrimaryHeader.LastUsableLBA
		disk.Partitions = make([]model.Partition, 0)

		for i, e := range tbl.Entries {
			if e.IsUnused() || e.LastLBA < e.FirstLBA {
				continue
			}
			idx := i + 1
			typeGUID := FormatGUID(e.TypeGUID)
			uniqueGUID := FormatGUID(e.UniqueGUID)
			lengthSectors := e.LastLBA - e.FirstLBA + 1
			sizeBytes, _ := mulOverflow(lengthSectors, sectorSize)
			offsetBytes, _ := mulOverflow(e.FirstLBA, sectorSize)

			var pr ProbeResult
			if typeGUID != GUIDMSR {
				pr = ProbeFilesystem(r, offsetBytes, sizeBytes)
			}
			role, isActive, isCritical := classifyPartitionRole(typeGUID, 0, false, pr.Filesystem, pr.Label, e.Name, &activeWindowsSeen)

			disk.Partitions = append(disk.Partitions, model.Partition{
				ID:               makePartitionID(disk.ID, idx),
				Index:            idx,
				StartLBA:         e.FirstLBA,
				EndLBA:           e.LastLBA,
				SizeBytes:        sizeBytes,
				TypeGUID:         typeGUID,
				UniqueGUID:       uniqueGUID,
				Attributes:       e.Attributes,
				GPTName:          e.Name,
				Label:            pr.Label,
				Filesystem:       pr.Filesystem,
				FSUUID:           pr.UUID,
				OSRole:           role,
				UsedBytes:        pr.UsedBytes,
				FreeBytes:        pr.FreeBytes,
				UsedKnown:        pr.UsedKnown,
				IsActiveOS:       isActive,
				IsSystemCritical: isCritical,
				IsEncrypted:      pr.IsEncrypted,
				Alignment:        model.ComputeAlignment(e.FirstLBA, sectorSize),
			})
		}

	case model.TableMBR:
		tbl, err := ParseMBR(r, disk.TotalSectors, sectorSize)
		if err != nil {
			return err
		}
		disk.TableType = model.TableMBR
		disk.MBRSignature = tbl.DiskSignature
		disk.DiskGUID = ""
		disk.FirstUsableLBA = 1
		if disk.TotalSectors > 1 {
			last := disk.TotalSectors - 1
			if last > math.MaxUint32 {
				last = math.MaxUint32
			}
			disk.LastUsableLBA = last
		} else {
			disk.LastUsableLBA = 0
		}
		disk.Partitions = make([]model.Partition, 0)

		appendMBREntry := func(e MBREntry) {
			if e.Type == 0 || e.SectorCount == 0 {
				return
			}
			endLBA := e.StartLBA + e.SectorCount - 1
			sizeBytes, _ := mulOverflow(e.SectorCount, sectorSize)
			offsetBytes, _ := mulOverflow(e.StartLBA, sectorSize)

			var pr ProbeResult
			if !e.IsExtended {
				pr = ProbeFilesystem(r, offsetBytes, sizeBytes)
			}
			role := model.RoleNone
			isActive := false
			isCritical := false
			if !e.IsExtended {
				role, isActive, isCritical = classifyPartitionRole("", e.Type, e.Bootable, pr.Filesystem, pr.Label, "", &activeWindowsSeen)
			}
			disk.Partitions = append(disk.Partitions, model.Partition{
				ID:               makePartitionID(disk.ID, e.Slot),
				Index:            e.Slot,
				StartLBA:         e.StartLBA,
				EndLBA:           endLBA,
				SizeBytes:        sizeBytes,
				MBRType:          e.Type,
				MBRBootable:      e.Bootable,
				IsLogical:        e.IsLogical,
				IsExtended:       e.IsExtended,
				Label:            pr.Label,
				Filesystem:       pr.Filesystem,
				FSUUID:           pr.UUID,
				OSRole:           role,
				UsedBytes:        pr.UsedBytes,
				FreeBytes:        pr.FreeBytes,
				UsedKnown:        pr.UsedKnown,
				IsActiveOS:       isActive,
				IsSystemCritical: isCritical,
				IsEncrypted:      pr.IsEncrypted,
				Alignment:        model.ComputeAlignment(e.StartLBA, sectorSize),
			})
		}

		for _, e := range tbl.Primary {
			appendMBREntry(e)
		}
		for _, e := range tbl.Logical {
			appendMBREntry(e)
		}

	default:
		disk.TableType = model.TableUnknown
		return errors.New("unknown or invalid partition table")
	}

	disk.RecomputeGaps()
	return nil
}

// NewGUID returns a random partition or disk GUID.
func NewGUID() string { return FormatGUID(generateRandomGUID()) }
