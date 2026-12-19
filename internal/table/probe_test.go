package table

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

func TestProbeFilesystemAllTypes(t *testing.T) {
	t.Run("NTFS", func(t *testing.T) {
		buf := make([]byte, 4096)
		copy(buf[3:], "NTFS    ")
		binary.LittleEndian.PutUint16(buf[0x0B:], 512)
		buf[0x0D] = 8
		binary.LittleEndian.PutUint32(buf[0x1C:], 2048)
		binary.LittleEndian.PutUint64(buf[0x28:], 1048576)
		binary.LittleEndian.PutUint64(buf[0x48:], 0x1A2B3C4D5E6F7788)

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSNTFS {
			t.Fatalf("got %s, want ntfs", res.Filesystem)
		}
		if !res.HasNTFSHidden || res.NTFSHiddenSectors != 2048 {
			t.Fatalf("hidden sectors mismatch: has=%v val=%d", res.HasNTFSHidden, res.NTFSHiddenSectors)
		}
		if res.UUID != "1A2B3C4D5E6F7788" {
			t.Fatalf("UUID = %q, want 1A2B3C4D5E6F7788", res.UUID)
		}
	})

	t.Run("FAT32", func(t *testing.T) {
		buf := make([]byte, 4096)
		binary.LittleEndian.PutUint16(buf[0x0B:], 512)
		buf[0x0D] = 8
		binary.LittleEndian.PutUint32(buf[0x43:], 0xCAFEBABE)
		copy(buf[0x47:], "EFI SYSTEM ")
		copy(buf[82:], "FAT32   ")

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSFAT32 || res.Label != "EFI SYSTEM" || res.UUID != "CAFE-BABE" {
			t.Fatalf("unexpected FAT32 probe result: %+v", res)
		}
	})

	t.Run("exFAT", func(t *testing.T) {
		buf := make([]byte, 4096)
		copy(buf[3:], "EXFAT   ")
		binary.LittleEndian.PutUint32(buf[0x64:], 0x01020304)

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSExFAT || res.UUID != "0102-0304" {
			t.Fatalf("unexpected exFAT probe result: %+v", res)
		}
	})

	t.Run("ext2", func(t *testing.T) {
		buf := make([]byte, 4096)
		sb := buf[1024:]
		binary.LittleEndian.PutUint32(sb[0x04:], 1000) // total blocks
		binary.LittleEndian.PutUint32(sb[0x0C:], 400)  // free blocks
		binary.LittleEndian.PutUint32(sb[0x18:], 0)    // 1024B block size
		binary.LittleEndian.PutUint16(sb[0x38:], 0xEF53)
		binary.LittleEndian.PutUint32(sb[0x5C:], 0x0000) // no journal
		binary.LittleEndian.PutUint32(sb[0x60:], 0x0000) // no ext4 incompat
		copy(sb[0x68:], []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xA0, 0xB0, 0xC0, 0xD0, 0xE0, 0xF0, 0x01})
		copy(sb[0x78:], "old_ext2")

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSExt2 || !res.UsedKnown || res.UsedBytes != 600*1024 || res.FreeBytes != 400*1024 {
			t.Fatalf("unexpected ext2 probe result: %+v", res)
		}
		if res.Label != "old_ext2" || res.UUID != "10203040-5060-7080-90a0-b0c0d0e0f001" {
			t.Fatalf("ext2 metadata mismatch: label=%q uuid=%q", res.Label, res.UUID)
		}
	})

	t.Run("ext3", func(t *testing.T) {
		buf := make([]byte, 4096)
		sb := buf[1024:]
		binary.LittleEndian.PutUint32(sb[0x04:], 5000)
		binary.LittleEndian.PutUint32(sb[0x0C:], 1234)
		binary.LittleEndian.PutUint32(sb[0x18:], 2) // 4096B
		binary.LittleEndian.PutUint16(sb[0x38:], 0xEF53)
		binary.LittleEndian.PutUint32(sb[0x5C:], 0x0004) // HAS_JOURNAL
		binary.LittleEndian.PutUint32(sb[0x60:], 0x0000)
		copy(sb[0x78:], "ext3vol")

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSExt3 || !res.UsedKnown || res.UsedBytes != (5000-1234)*4096 || res.FreeBytes != 1234*4096 {
			t.Fatalf("unexpected ext3 probe result: %+v", res)
		}
	})

	t.Run("ext4_64bit", func(t *testing.T) {
		buf := make([]byte, 4096)
		sb := buf[1024:]
		binary.LittleEndian.PutUint32(sb[0x04:], 100)  // blocks_lo
		binary.LittleEndian.PutUint32(sb[0x0C:], 40)   // free_lo
		binary.LittleEndian.PutUint32(sb[0x150:], 2)   // blocks_hi
		binary.LittleEndian.PutUint32(sb[0x154:], 1)   // free_hi
		binary.LittleEndian.PutUint32(sb[0x18:], 2)    // 4096B block size
		binary.LittleEndian.PutUint16(sb[0x38:], 0xEF53)
		binary.LittleEndian.PutUint32(sb[0x5C:], 0x0004)
		binary.LittleEndian.PutUint32(sb[0x60:], 0x0040|0x0080|0x0200) // EXTENTS|64BIT|FLEX_BG
		copy(sb[0x78:], "ubuntu_root")

		wantTotal := (uint64(2) << 32) | 100
		wantFree := (uint64(1) << 32) | 40
		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSExt4 || !res.UsedKnown {
			t.Fatalf("unexpected ext4 probe result: %+v", res)
		}
		if res.UsedBytes != (wantTotal-wantFree)*4096 || res.FreeBytes != wantFree*4096 {
			t.Fatalf("ext4 64-bit bytes mismatch: used=%d free=%d", res.UsedBytes, res.FreeBytes)
		}
		if res.Label != "ubuntu_root" {
			t.Fatalf("ext4 label = %q, want ubuntu_root", res.Label)
		}
	})

	t.Run("ext4_invalid_log_block_size_guarded", func(t *testing.T) {
		buf := make([]byte, 4096)
		sb := buf[1024:]
		binary.LittleEndian.PutUint32(sb[0x04:], 1000)
		binary.LittleEndian.PutUint32(sb[0x0C:], 500)
		binary.LittleEndian.PutUint32(sb[0x18:], 60) // invalid huge shift
		binary.LittleEndian.PutUint16(sb[0x38:], 0xEF53)
		binary.LittleEndian.PutUint32(sb[0x60:], 0x0040)

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSExt4 || res.UsedKnown {
			t.Fatalf("expected UsedKnown=false for invalid s_log_block_size, got %+v", res)
		}
	})

	t.Run("Btrfs", func(t *testing.T) {
		buf := make([]byte, 0x11000)
		copy(buf[0x10040:], "_BHRfS_M")
		copy(buf[0x10020:], []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
		copy(buf[0x1012B:], "fedora_btrfs")

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSBtrfs || res.Label != "fedora_btrfs" || res.UUID != "01020304-0506-0708-090a-0b0c0d0e0f10" {
			t.Fatalf("unexpected Btrfs probe result: %+v", res)
		}
	})

	t.Run("XFS", func(t *testing.T) {
		buf := make([]byte, 4096)
		copy(buf[0:], "XFSB")
		copy(buf[0x20:], []byte{0xAA, 0xBB, 0xCC, 0xDD, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0x00, 0xAB, 0xCD})
		copy(buf[0x6C:], "xfs_data")

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSXFS || res.Label != "xfs_data" || res.UUID != "aabbccdd-1122-3344-5566-77889900abcd" {
			t.Fatalf("unexpected XFS probe result: %+v", res)
		}
	})

	t.Run("LinuxSwap", func(t *testing.T) {
		buf := make([]byte, 4096)
		copy(buf[4096-10:], "SWAPSPACE2")

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSLinuxSwap {
			t.Fatalf("got %s, want linux_swap", res.Filesystem)
		}
	})

	t.Run("BitLocker", func(t *testing.T) {
		buf := make([]byte, 4096)
		copy(buf[3:], "-FVE-FS-")

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSBitLocker || !res.IsEncrypted {
			t.Fatalf("unexpected BitLocker probe result: %+v", res)
		}
	})

	t.Run("LUKS", func(t *testing.T) {
		buf := make([]byte, 4096)
		copy(buf[0:], "LUKS\xba\xbe")
		binary.BigEndian.PutUint16(buf[6:8], 1)
		copy(buf[0xA8:], "12345678-1234-4321-8765-abcdefabcdef")

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSLUKS || !res.IsEncrypted || res.UUID != "12345678-1234-4321-8765-abcdefabcdef" {
			t.Fatalf("unexpected LUKS probe result: %+v", res)
		}
	})

	t.Run("ReFS", func(t *testing.T) {
		buf := make([]byte, 4096)
		copy(buf[3:], "ReFS")

		res := ProbeFilesystem(bytes.NewReader(buf), 0, uint64(len(buf)))
		if res.Filesystem != model.FSReFS {
			t.Fatalf("got %s, want refs", res.Filesystem)
		}
	})

	t.Run("NonZeroOffsetAndUnknown", func(t *testing.T) {
		buf := make([]byte, 8192)
		copy(buf[4096+3:], "NTFS    ")

		res := ProbeFilesystem(bytes.NewReader(buf), 4096, 4096)
		if res.Filesystem != model.FSNTFS {
			t.Fatalf("got %s at offset 4096, want ntfs", res.Filesystem)
		}
		unknown := ProbeFilesystem(bytes.NewReader(buf), 0, 4096)
		if unknown.Filesystem != model.FSUnknown {
			t.Fatalf("got %s for empty region, want unknown", unknown.Filesystem)
		}
	})
}
