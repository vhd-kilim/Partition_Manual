package table

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// ProbeResult captures detected filesystem signatures and superblock metadata for a partition.
type ProbeResult struct {
	Filesystem        model.FilesystemType
	Label             string
	UUID              string
	UsedBytes         uint64
	FreeBytes         uint64
	UsedKnown         bool
	IsEncrypted       bool
	NTFSHiddenSectors uint32
	HasNTFSHidden     bool
}

const (
	extSuperblockOffset    = 1024
	extSuperblockSize      = 1024
	extMagic               = 0xEF53
	extMaxLogBlockSize     = 6 // 1024 << 6 == 64 KiB max valid block size
	extCompatHasJournal    = 0x0004
	extIncompatExtents     = 0x0040
	extIncompat64Bit       = 0x0080
	extIncompatFlexBG      = 0x0200
	swapMagicOffset        = 4096 - 10
	btrfsSuperblockOffset  = 0x10000
	btrfsMagicRelOffset    = 0x40
	btrfsSuperblockMinRead = 0x1000
)

func readAtExact(r io.ReaderAt, off uint64, buf []byte) bool {
	if off > math.MaxInt64 {
		return false
	}
	n, err := r.ReadAt(buf, int64(off))
	if n != len(buf) {
		return false
	}
	return err == nil || err == io.EOF
}

func readRegion(r io.ReaderAt, baseOffset, sizeBytes, relOffset uint64, buf []byte) bool {
	if sizeBytes > 0 {
		if relOffset > sizeBytes || uint64(len(buf)) > sizeBytes-relOffset {
			return false
		}
	}
	if relOffset > math.MaxUint64-baseOffset {
		return false
	}
	absOff := baseOffset + relOffset
	// Attempt a 4 KiB-aligned window read first so strict 4Kn block devices (e.g. NVMe 4Kn / FileDevice) succeed.
	const align4K uint64 = 4096
	if uint64(len(buf)) > 0 {
		alignedStart := (absOff / align4K) * align4K
		if absOff-alignedStart <= math.MaxUint64-uint64(len(buf)) {
			span := (absOff - alignedStart) + uint64(len(buf))
			alignedSpan := ((span + align4K - 1) / align4K) * align4K
			if alignedSpan <= 64*1024 && alignedStart <= math.MaxUint64-alignedSpan {
				tmp := make([]byte, alignedSpan)
				if readAtExact(r, alignedStart, tmp) {
					copy(buf, tmp[absOff-alignedStart:absOff-alignedStart+uint64(len(buf))])
					return true
				}
			}
		}
	}
	return readAtExact(r, absOff, buf)
}

func formatUUIDBE(b []byte) string {
	if len(b) < 16 {
		return ""
	}
	allZero := true
	for _, v := range b[:16] {
		if v != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return ""
	}
	return fmt.Sprintf("%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		b[0], b[1], b[2], b[3],
		b[4], b[5],
		b[6], b[7],
		b[8], b[9],
		b[10], b[11], b[12], b[13], b[14], b[15])
}

func trimCString(b []byte) string {
	if idx := bytes.IndexByte(b, 0); idx >= 0 {
		b = b[:idx]
	}
	return strings.TrimSpace(string(b))
}

func isPrintableASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7E {
			return false
		}
	}
	return true
}

// ProbeFilesystem inspects the region [offsetBytes, offsetBytes+sizeBytes) on r for known
// filesystem and encryption container signatures without modifying data.
func ProbeFilesystem(r io.ReaderAt, offsetBytes, sizeBytes uint64) ProbeResult {
	res := ProbeResult{Filesystem: model.FSUnknown}
	if r == nil {
		return res
	}

	// 1. First 512-byte boot sector / header checks (LUKS, BitLocker, NTFS, ReFS, exFAT, FAT32, XFS).
	var boot [512]byte
	if readRegion(r, offsetBytes, sizeBytes, 0, boot[:]) {
		// LUKS ("LUKS\xba\xbe" at offset 0)
		if bytes.Equal(boot[0:6], []byte("LUKS\xba\xbe")) {
			res.Filesystem = model.FSLUKS
			res.IsEncrypted = true
			if uuid := trimCString(boot[0xA8 : 0xA8+40]); isPrintableASCII(uuid) {
				res.UUID = uuid
			}
			version := binary.BigEndian.Uint16(boot[6:8])
			if version == 2 {
				if lbl := trimCString(boot[0x18 : 0x18+48]); isPrintableASCII(lbl) {
					res.Label = lbl
				}
			}
			return res
		}

		// BitLocker ("-FVE-FS-" at offset 3) — check before FAT/NTFS.
		if bytes.Equal(boot[3:11], []byte("-FVE-FS-")) {
			res.Filesystem = model.FSBitLocker
			res.IsEncrypted = true
			return res
		}

		// NTFS ("NTFS    " at offset 3)
		if bytes.Equal(boot[3:11], []byte("NTFS    ")) {
			res.Filesystem = model.FSNTFS
			res.NTFSHiddenSectors = binary.LittleEndian.Uint32(boot[0x1C : 0x1C+4])
			res.HasNTFSHidden = true
			serial := binary.LittleEndian.Uint64(boot[0x48 : 0x48+8])
			if serial != 0 {
				res.UUID = fmt.Sprintf("%016X", serial)
			}
			return res
		}

		// ReFS ("ReFS" at offset 3)
		if bytes.Equal(boot[3:7], []byte("ReFS")) {
			res.Filesystem = model.FSReFS
			return res
		}

		// exFAT ("EXFAT   " at offset 3)
		if bytes.Equal(boot[3:11], []byte("EXFAT   ")) {
			res.Filesystem = model.FSExFAT
			serial := binary.LittleEndian.Uint32(boot[0x64 : 0x64+4])
			if serial != 0 {
				res.UUID = fmt.Sprintf("%04X-%04X", serial>>16, serial&0xFFFF)
			}
			return res
		}

		// FAT32 ("FAT32   " at offset 82)
		if bytes.Equal(boot[82:90], []byte("FAT32   ")) {
			res.Filesystem = model.FSFAT32
			serial := binary.LittleEndian.Uint32(boot[0x43 : 0x43+4])
			if serial != 0 {
				res.UUID = fmt.Sprintf("%04X-%04X", serial>>16, serial&0xFFFF)
			}
			lbl := trimCString(boot[0x47 : 0x47+11])
			if !strings.EqualFold(lbl, "NO NAME") {
				res.Label = lbl
			}
			return res
		}

		// XFS ("XFSB" at offset 0)
		if bytes.Equal(boot[0:4], []byte("XFSB")) {
			res.Filesystem = model.FSXFS
			res.UUID = formatUUIDBE(boot[0x20:0x30])
			res.Label = trimCString(boot[0x6C : 0x6C+12])
			return res
		}
	}

	// 2. ext2 / ext3 / ext4 superblock at offset 1024 (magic 0xEF53 LE at 1024+56).
	var extSB [extSuperblockSize]byte
	if readRegion(r, offsetBytes, sizeBytes, extSuperblockOffset, extSB[:]) {
		magic := binary.LittleEndian.Uint16(extSB[0x38:0x3A])
		if magic == extMagic {
			compat := binary.LittleEndian.Uint32(extSB[0x5C:0x60])
			incompat := binary.LittleEndian.Uint32(extSB[0x60:0x64])

			switch {
			case incompat&(extIncompatExtents|extIncompat64Bit|extIncompatFlexBG) != 0:
				res.Filesystem = model.FSExt4
			case compat&extCompatHasJournal != 0:
				res.Filesystem = model.FSExt3
			default:
				res.Filesystem = model.FSExt2
			}

			res.UUID = formatUUIDBE(extSB[0x68:0x78])
			res.Label = trimCString(extSB[0x78:0x88])

			logBlockSize := binary.LittleEndian.Uint32(extSB[0x18:0x1C])
			if logBlockSize <= extMaxLogBlockSize {
				blockSize := uint64(1024) << logBlockSize
				totalBlocks := uint64(binary.LittleEndian.Uint32(extSB[0x04:0x08]))
				freeBlocks := uint64(binary.LittleEndian.Uint32(extSB[0x0C:0x10]))
				if incompat&extIncompat64Bit != 0 {
					totalBlocks |= uint64(binary.LittleEndian.Uint32(extSB[0x150:0x154])) << 32
					freeBlocks |= uint64(binary.LittleEndian.Uint32(extSB[0x154:0x158])) << 32
				}
				if totalBlocks > 0 && freeBlocks <= totalBlocks {
					if _, ov := mulOverflow(totalBlocks, blockSize); !ov {
						usedBlocks := totalBlocks - freeBlocks
						res.UsedBytes = usedBlocks * blockSize
						res.FreeBytes = freeBlocks * blockSize
						res.UsedKnown = true
					}
				}
			}
			return res
		}
	}

	// 3. Linux swap ("SWAPSPACE2" at offset 4096-10).
	var swapSig [10]byte
	if readRegion(r, offsetBytes, sizeBytes, swapMagicOffset, swapSig[:]) && bytes.Equal(swapSig[:], []byte("SWAPSPACE2")) {
		res.Filesystem = model.FSLinuxSwap
		var swapHdr [32]byte
		if readRegion(r, offsetBytes, sizeBytes, 1036, swapHdr[:]) {
			res.UUID = formatUUIDBE(swapHdr[0:16])
			if lbl := trimCString(swapHdr[16:32]); isPrintableASCII(lbl) {
				res.Label = lbl
			}
		}
		return res
	}

	// 4. Btrfs ("_BHRfS_M" at offset 0x10040).
	var btrfsSB [btrfsSuperblockMinRead]byte
	if readRegion(r, offsetBytes, sizeBytes, btrfsSuperblockOffset, btrfsSB[:]) {
		if bytes.Equal(btrfsSB[btrfsMagicRelOffset:btrfsMagicRelOffset+8], []byte("_BHRfS_M")) {
			res.Filesystem = model.FSBtrfs
			res.UUID = formatUUIDBE(btrfsSB[0x20:0x30])
			if lbl := trimCString(btrfsSB[0x12B : 0x12B+256]); isPrintableASCII(lbl) {
				res.Label = lbl
			}
			return res
		}
	} else {
		// Fall back to checking the 8-byte magic directly when region ends before 0x11000.
		var btrfsMagic [8]byte
		if readRegion(r, offsetBytes, sizeBytes, btrfsSuperblockOffset+btrfsMagicRelOffset, btrfsMagic[:]) &&
			bytes.Equal(btrfsMagic[:], []byte("_BHRfS_M")) {
			res.Filesystem = model.FSBtrfs
			return res
		}
	}

	return res
}
