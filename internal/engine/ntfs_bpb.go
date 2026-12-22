package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	ntfsOEMOffset           = 3
	ntfsOEMEnd              = 11
	ntfsOEMSignature        = "NTFS    "
	ntfsHiddenSectorsOffset = 0x1C
)

// UpdateNTFSHiddenSectors checks the boot sector at partStartByte for the NTFS
// OEM signature ("NTFS    ") and, when present, updates the 32-bit LE
// HiddenSectors field at offset 0x1C to newStartLBA. It returns (true, nil) if
// the field was modified and written back.
func UpdateNTFSHiddenSectors(dev BlockDevice, partStartByte, sectorSize, newStartLBA uint64) (bool, error) {
	if dev == nil {
		return false, errors.New("ntfs_bpb: nil block device")
	}
	if sectorSize < 512 {
		return false, fmt.Errorf("ntfs_bpb: invalid sector size %d", sectorSize)
	}
	if partStartByte%sectorSize != 0 {
		return false, fmt.Errorf("%w: partition start %d not aligned to sector size %d", ErrUnalignedAccess, partStartByte, sectorSize)
	}
	devSize := dev.SizeBytes()
	if partStartByte > devSize || sectorSize > devSize-partStartByte {
		return false, fmt.Errorf("%w: partition start %d + sector %d exceeds device size %d", ErrOutOfBounds, partStartByte, sectorSize, devSize)
	}

	buf := make([]byte, sectorSize)
	if err := readFullAt(dev, buf, int64(partStartByte)); err != nil {
		return false, fmt.Errorf("ntfs_bpb: read boot sector at %d: %w", partStartByte, err)
	}

	if string(buf[ntfsOEMOffset:ntfsOEMEnd]) != ntfsOEMSignature {
		return false, nil
	}

	oldVal := binary.LittleEndian.Uint32(buf[ntfsHiddenSectorsOffset : ntfsHiddenSectorsOffset+4])
	// The field is 32-bit and only used by BIOS boot code (never beyond 2^32 sectors);
	// for partitions past that point (GPT > 2 TiB) keep the low 32 bits.
	newVal := uint32(newStartLBA & math.MaxUint32)
	if oldVal == newVal {
		return false, nil
	}

	binary.LittleEndian.PutUint32(buf[ntfsHiddenSectorsOffset:ntfsHiddenSectorsOffset+4], newVal)
	if err := writeFullAt(dev, buf, int64(partStartByte)); err != nil {
		return false, fmt.Errorf("ntfs_bpb: write boot sector at %d: %w", partStartByte, err)
	}
	return true, nil
}
