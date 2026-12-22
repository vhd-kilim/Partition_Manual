//go:build windows

package win32

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	IOCTL_DISK_GET_DRIVE_LAYOUT_EX uint32 = 0x00070050 // CTL_CODE(0x07, 0x0014, 0, 0)
	IOCTL_DISK_SET_DRIVE_LAYOUT_EX uint32 = 0x0007C054 // CTL_CODE(0x07, 0x0015, 0, 3)

	// DRIVE_LAYOUT_INFORMATION_EX: 48-byte header followed by 144-byte PARTITION_INFORMATION_EX.
	layoutHeaderSize = 48
	layoutEntrySize  = 144
)

type rawEntry struct {
	start, length uint64 // sectors
}

// announceLayout tells Windows about the partition table already written to the disk. Unlike a
// plain re-read (IOCTL_DISK_UPDATE_PROPERTIES), which removes and re-adds every volume that
// changed, this resizes mounted volumes in place: they keep their letter and stay usable.
func (d *PhysicalDiskDevice) announceLayout() error {
	layout := make([]byte, layoutHeaderSize+256*layoutEntrySize)
	returned, err := deviceIoControl(d.handle, IOCTL_DISK_GET_DRIVE_LAYOUT_EX, nil, layout)
	if err != nil {
		return fmt.Errorf("IOCTL_DISK_GET_DRIVE_LAYOUT_EX: %w", err)
	}
	layout = layout[:returned]

	// Windows writes the table again on its own terms (it may reorder entries, for one), so
	// keep ours to put back afterwards.
	headLen := max(uint64(1<<20), 64*d.sectorSize)
	if headLen*2 > d.sizeBytes {
		return errors.New("disco pequeno demais")
	}
	head, tail := make([]byte, headLen), make([]byte, 33*max(d.sectorSize, 512))
	tailOff := int64(d.sizeBytes/d.sectorSize*d.sectorSize) - int64(len(tail))
	if _, err := d.ReadAt(head, 0); err != nil {
		return err
	}
	if _, err := d.ReadAt(tail, tailOff); err != nil {
		return err
	}

	if err := patchLayout(layout, head, d.sectorSize); err != nil {
		return err
	}
	if _, err := deviceIoControl(d.handle, IOCTL_DISK_SET_DRIVE_LAYOUT_EX, layout, nil); err != nil {
		return fmt.Errorf("IOCTL_DISK_SET_DRIVE_LAYOUT_EX: %w", err)
	}

	return errors.Join(d.restoreTable(head[:tableHeadSize(head, d.sectorSize)], 0), d.restoreTable(tail, tailOff))
}

// tableHeadSize is how much of the start of the disk holds partition table data.
func tableHeadSize(head []byte, sector uint64) uint64 {
	if string(head[sector:sector+8]) != "EFI PART" {
		return sector
	}
	h := head[sector:]
	end := binary.LittleEndian.Uint64(h[72:])*sector + uint64(binary.LittleEndian.Uint32(h[80:]))*uint64(binary.LittleEndian.Uint32(h[84:]))
	return min((end+sector-1)/sector*sector, uint64(len(head)))
}

func (d *PhysicalDiskDevice) restoreTable(want []byte, off int64) error {
	got := make([]byte, len(want))
	if _, err := d.ReadAt(got, off); err != nil {
		return err
	}
	if bytes.Equal(got, want) {
		return nil
	}
	_, err := d.WriteAt(want, off)
	return err
}

// patchLayout updates the layout Windows has in memory with the geometry found in the table on
// disk. It fails unless both list exactly the same partitions.
func patchLayout(layout, head []byte, sector uint64) error {
	le := binary.LittleEndian
	mismatch := errors.New("a tabela em memória do Windows não corresponde à do disco")
	if len(layout) < layoutHeaderSize || uint64(len(head)) < 2*sector {
		return mismatch
	}
	count := int(le.Uint32(layout[4:]))
	if layoutHeaderSize+count*layoutEntrySize > len(layout) {
		return mismatch
	}

	entries := map[string]rawEntry{} // GPT: by partition GUID; MBR: by slot
	gpt := le.Uint32(layout) == 1
	if gpt {
		h := head[sector:]
		off, num, size := le.Uint64(h[72:])*sector, uint64(le.Uint32(h[80:])), uint64(le.Uint32(h[84:]))
		if string(h[:8]) != "EFI PART" || size < 128 || size > 4096 || num > 4096 || off > uint64(len(head)) || off+num*size > uint64(len(head)) {
			return mismatch
		}
		for i := uint64(0); i < num; i++ {
			e := head[off+i*size:]
			if [16]byte(e[:16]) != [16]byte{} {
				first, last := le.Uint64(e[32:]), le.Uint64(e[40:])
				entries[string(e[16:32])] = rawEntry{first, last - first + 1}
			}
		}
	} else {
		for i := 0; i < 4; i++ {
			e := head[446+i*16:]
			if e[4] != 0 {
				entries[string(rune('0'+i))] = rawEntry{uint64(le.Uint32(e[8:])), uint64(le.Uint32(e[12:]))}
			}
		}
	}

	seen := 0
	for i := 0; i < count; i++ {
		e := layout[layoutHeaderSize+i*layoutEntrySize:][:layoutEntrySize]
		key := string(e[48:64])
		if !gpt {
			if i >= 4 {
				break // logical partitions never change
			}
			key = string(rune('0' + i))
			if e[32] == 0 {
				continue
			}
		}
		raw, ok := entries[key]
		if !ok {
			return mismatch
		}
		seen++
		le.PutUint64(e[8:], raw.start*sector)
		le.PutUint64(e[16:], raw.length*sector)
		e[28] = 1 // RewritePartition
	}
	if seen != len(entries) {
		return mismatch
	}
	return nil
}
