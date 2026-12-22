//go:build windows

package win32

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	IOCTL_DISK_GET_DRIVE_LAYOUT_EX uint32 = 0x00070050 // CTL_CODE(0x07, 0x0014, 0, 0)
	IOCTL_DISK_GROW_PARTITION      uint32 = 0x0007C0D0 // CTL_CODE(0x07, 0x0034, 0, 3)

	// DRIVE_LAYOUT_INFORMATION_EX: 48-byte header followed by 144-byte PARTITION_INFORMATION_EX.
	layoutHeaderSize = 48
	layoutEntrySize  = 144
)

// byteRange is where a partition lies on the disk, in bytes.
type byteRange struct {
	start, length uint64
}

// layoutChange is a partition as Windows knows it and as the table on disk now describes it.
type layoutChange struct {
	number   uint32
	old, new byteRange
}

// RefreshOSPartitionTable makes Windows adopt the partition table written to the disk.
//
// A plain re-read (IOCTL_DISK_UPDATE_PROPERTIES) removes and re-adds every volume that changed,
// pulling it from under its open files and often giving it another drive letter. So partitions
// that only changed size are resized in place, and moved ones get their letter back.
func (d *PhysicalDiskDevice) RefreshOSPartitionTable() error {
	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	if closed {
		return errors.New("dispositivo de disco fechado")
	}

	changes, err := d.pendingLayoutChanges()
	if err == nil {
		moved, resizeErr := d.resizeInPlace(changes)
		if resizeErr == nil && !moved {
			return nil
		}
	}
	letters := d.takeLetters(changes)
	if _, err := deviceIoControl(d.handle, IOCTL_DISK_UPDATE_PROPERTIES, nil, nil); err != nil {
		return fmt.Errorf("IOCTL_DISK_UPDATE_PROPERTIES em PhysicalDrive%d: %w", d.diskNumber, err)
	}
	restoreLetters(d.diskNumber, letters)
	return nil
}

// resizeInPlace applies the size changes and reports whether some partition also moved.
func (d *PhysicalDiskDevice) resizeInPlace(changes []layoutChange) (moved bool, err error) {
	// Windows writes the table on its own terms; ours goes back afterwards if it differs.
	head := make([]byte, d.tableAreaSize())
	tail := make([]byte, 33*d.sectorSize)
	tailOff := int64((d.sizeBytes/d.sectorSize - 33) * d.sectorSize)
	if _, err := d.ReadAt(head, 0); err != nil {
		return false, err
	}
	if _, err := d.ReadAt(tail, tailOff); err != nil {
		return false, err
	}
	resized := false
	for _, growing := range []bool{false, true} { // make room first
		for _, c := range changes {
			if c.old.start != c.new.start {
				moved = true
				continue
			}
			if c.old.length == c.new.length || (c.new.length > c.old.length) != growing {
				continue
			}
			var in [16]byte // DISK_GROW_PARTITION; a negative amount shrinks
			binary.LittleEndian.PutUint32(in[:], c.number)
			binary.LittleEndian.PutUint64(in[8:], c.new.length-c.old.length)
			resized = true
			if _, ioErr := deviceIoControl(d.handle, IOCTL_DISK_GROW_PARTITION, in[:], nil); ioErr != nil {
				err = errors.Join(err, fmt.Errorf("IOCTL_DISK_GROW_PARTITION: %w", ioErr))
			}
		}
	}
	if resized {
		err = errors.Join(err, d.restoreTable(head, 0))
		if string(head[d.sectorSize:d.sectorSize+8]) == "EFI PART" {
			err = errors.Join(err, d.restoreTable(tail, tailOff))
		}
	}
	return moved, err
}

// tableAreaSize covers the partition table at the start of the disk: one sector on MBR, and on
// GPT also the header and its (always 16 KiB) entries.
func (d *PhysicalDiskDevice) tableAreaSize() uint64 {
	entries := (uint64(16384) + d.sectorSize - 1) / d.sectorSize
	return (2 + entries) * d.sectorSize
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

func (d *PhysicalDiskDevice) pendingLayoutChanges() ([]layoutChange, error) {
	layout := make([]byte, layoutHeaderSize+256*layoutEntrySize)
	returned, err := deviceIoControl(d.handle, IOCTL_DISK_GET_DRIVE_LAYOUT_EX, nil, layout)
	if err != nil {
		return nil, fmt.Errorf("IOCTL_DISK_GET_DRIVE_LAYOUT_EX: %w", err)
	}
	head := make([]byte, d.tableAreaSize())
	if _, err := d.ReadAt(head, 0); err != nil {
		return nil, err
	}
	return matchLayout(layout[:returned], head, d.sectorSize)
}

// matchLayout pairs the layout Windows has in memory with the table read from the disk. It fails
// unless both list exactly the same partitions.
func matchLayout(layout, head []byte, sector uint64) ([]layoutChange, error) {
	le := binary.LittleEndian
	mismatch := errors.New("a tabela em memória do Windows não corresponde à do disco")
	if len(layout) < layoutHeaderSize || uint64(len(head)) < 2*sector {
		return nil, mismatch
	}
	count := int(le.Uint32(layout[4:]))
	if count > 1024 || layoutHeaderSize+count*layoutEntrySize > len(layout) {
		return nil, mismatch
	}

	onDisk := map[string]byteRange{} // GPT: by partition GUID; MBR: by slot
	gpt := le.Uint32(layout) == 1
	if gpt {
		h := head[sector:]
		off, num, size := le.Uint64(h[72:])*sector, uint64(le.Uint32(h[80:])), uint64(le.Uint32(h[84:]))
		if string(h[:8]) != "EFI PART" || size < 128 || size > 4096 || num > 4096 || off > uint64(len(head)) || off+num*size > uint64(len(head)) {
			return nil, mismatch
		}
		for i := uint64(0); i < num; i++ {
			e := head[off+i*size:]
			if [16]byte(e[:16]) != [16]byte{} {
				first, last := le.Uint64(e[32:]), le.Uint64(e[40:])
				onDisk[string(e[16:32])] = byteRange{first * sector, (last - first + 1) * sector}
			}
		}
	} else {
		for i := range 4 {
			if e := head[446+i*16:]; e[4] != 0 {
				onDisk[fmt.Sprint(i)] = byteRange{uint64(le.Uint32(e[8:])) * sector, uint64(le.Uint32(e[12:])) * sector}
			}
		}
	}

	var out []layoutChange
	for i := range count {
		e := layout[layoutHeaderSize+i*layoutEntrySize:][:layoutEntrySize]
		key := string(e[48:64])
		if !gpt {
			if i >= 4 {
				break // logical partitions never change
			}
			key = fmt.Sprint(i)
			if e[32] == 0 {
				continue
			}
		}
		now, ok := onDisk[key]
		if !ok {
			return nil, mismatch
		}
		out = append(out, layoutChange{
			number: le.Uint32(e[24:]),
			old:    byteRange{le.Uint64(e[8:]), le.Uint64(e[16:])},
			new:    now,
		})
	}
	if len(out) != len(onDisk) {
		return nil, mismatch
	}
	return out, nil
}

// rememberLetters notes the drive letter ("" for none) of every volume on the disk, by the byte
// offset where it starts. It runs before volumes are dismounted, while Windows still knows them.
func (d *PhysicalDiskDevice) rememberLetters() {
	vols, err := enumerateMountedVolumes()
	if err != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.letters == nil {
		d.letters = map[uint64]string{}
	}
	for _, v := range vols {
		for _, ext := range v.extents {
			if start, _, ok := extentRange(ext); ok && int(ext.DiskNumber) == d.diskNumber && (v.driveLetter != "" || d.letters[start] == "") {
				d.letters[start] = v.driveLetter
			}
		}
	}
}

// takeLetters returns the former letter of each partition about to be re-added, keyed by the
// offset where it will show up.
func (d *PhysicalDiskDevice) takeLetters(changes []layoutChange) map[uint64]string {
	d.rememberLetters()
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[uint64]string{}
	for _, c := range changes {
		if c.old == c.new {
			continue
		}
		if letter, ok := d.letters[c.old.start]; ok {
			out[c.new.start] = letter
		}
	}
	d.letters = nil // offsets are about to change meaning
	return out
}

// restoreLetters waits for the volumes to come back and gives each one its former drive letter.
// Windows assigns letters on its own a moment after the volume shows up, sometimes replacing one
// that looked right, so a letter only counts once it has stayed put for a while.
func restoreLetters(diskNumber int, letters map[uint64]string) {
	const (
		interval = 200 * time.Millisecond
		stable   = 2 * time.Second
	)
	since := map[uint64]time.Time{} // when the right letter was first seen
	for deadline := time.Now().Add(20 * time.Second); len(letters) > 0 && time.Now().Before(deadline); time.Sleep(interval) {
		vols, err := enumerateMountedVolumes()
		if err != nil {
			continue
		}
		for start, want := range letters {
			v := findVolumeStartingAt(diskNumber, start, vols)
			if v != nil && strings.EqualFold(v.driveLetter, want) {
				if first, ok := since[start]; !ok {
					since[start] = time.Now()
				} else if time.Since(first) >= stable {
					delete(letters, start)
				}
				continue
			}
			delete(since, start)
			if v == nil {
				continue
			}
			if v.driveLetter != "" {
				removeDriveLetter(v.driveLetter)
			}
			if want != "" {
				setDriveLetter(want, v.volumeGUIDPath)
			}
		}
	}
}

func setDriveLetter(letter, volumeRoot string) {
	mount, err := syscall.UTF16PtrFromString(letter + `\`)
	if err != nil {
		return
	}
	vol, err := syscall.UTF16PtrFromString(ensureTrailingBackslash(volumeRoot))
	if err != nil {
		return
	}
	_, _, _ = procSetVolumeMountPointW.Call(uintptr(unsafe.Pointer(mount)), uintptr(unsafe.Pointer(vol)))
}

func removeDriveLetter(letter string) {
	if mount, err := syscall.UTF16PtrFromString(letter + `\`); err == nil {
		_, _, _ = procDeleteVolumeMountPointW.Call(uintptr(unsafe.Pointer(mount)))
	}
}
