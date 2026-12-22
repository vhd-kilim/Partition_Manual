package engine

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// FileDevice adapts a regular binary disk image file to BlockDevice and
// VolumeController, enforcing strict sector alignment on all I/O.
type FileDevice struct {
	mu            sync.Mutex
	file          *os.File
	sizeBytes     uint64
	sectorSize    uint64
	readOnly      bool
	lockCount     int
	TrimmedRanges []model.Gap
}

var (
	_ BlockDevice      = (*FileDevice)(nil)
	_ VolumeController = (*FileDevice)(nil)
)

// OpenFileDevice opens a binary disk image at path. If sectorSize is 0, it defaults to 512.
func OpenFileDevice(path string, sectorSize uint64, readOnly bool) (*FileDevice, error) {
	if sectorSize == 0 {
		sectorSize = 512
	}
	if sectorSize < 512 || sectorSize%512 != 0 || (sectorSize&(sectorSize-1)) != 0 {
		return nil, fmt.Errorf("file_device: invalid sector size %d (must be power of 2 >= 512)", sectorSize)
	}

	flags := os.O_RDWR
	if readOnly {
		flags = os.O_RDONLY
	}
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, fmt.Errorf("file_device: open %q: %w", path, err)
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("file_device: stat %q: %w", path, err)
	}
	sizeBytes := uint64(info.Size())
	if sizeBytes%sectorSize != 0 {
		_ = f.Close()
		return nil, fmt.Errorf("%w: image size %d is not a multiple of sector size %d", ErrUnalignedAccess, sizeBytes, sectorSize)
	}

	return &FileDevice{
		file:       f,
		sizeBytes:  sizeBytes,
		sectorSize: sectorSize,
		readOnly:   readOnly,
	}, nil
}

// ReadAt reads len(p) bytes at off, requiring both off and len(p) to be sector-aligned.
func (d *FileDevice) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrUnalignedAccess, off)
	}
	uoff := uint64(off)
	ulen := uint64(len(p))
	if uoff%d.sectorSize != 0 || ulen%d.sectorSize != 0 {
		return 0, fmt.Errorf("%w: read off=%d len=%d not aligned to sector size %d", ErrUnalignedAccess, off, len(p), d.sectorSize)
	}
	if uoff > d.sizeBytes || ulen > d.sizeBytes-uoff {
		return 0, fmt.Errorf("%w: read off=%d len=%d exceeds size %d", ErrOutOfBounds, off, len(p), d.sizeBytes)
	}
	if ulen == 0 {
		return 0, nil
	}
	return d.file.ReadAt(p, off)
}

// WriteAt writes len(p) bytes at off, requiring both off and len(p) to be sector-aligned.
func (d *FileDevice) WriteAt(p []byte, off int64) (int, error) {
	if d.readOnly {
		return 0, ErrReadOnly
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrUnalignedAccess, off)
	}
	uoff := uint64(off)
	ulen := uint64(len(p))
	if uoff%d.sectorSize != 0 || ulen%d.sectorSize != 0 {
		return 0, fmt.Errorf("%w: write off=%d len=%d not aligned to sector size %d", ErrUnalignedAccess, off, len(p), d.sectorSize)
	}
	if uoff > d.sizeBytes || ulen > d.sizeBytes-uoff {
		return 0, fmt.Errorf("%w: write off=%d len=%d exceeds size %d", ErrOutOfBounds, off, len(p), d.sizeBytes)
	}
	if ulen == 0 {
		return 0, nil
	}
	return d.file.WriteAt(p, off)
}

// Sync flushes buffered writes to stable storage.
func (d *FileDevice) Sync() error {
	if d.readOnly {
		return nil
	}
	return d.file.Sync()
}

// SizeBytes returns the total byte size of the backing image file.
func (d *FileDevice) SizeBytes() uint64 {
	return d.sizeBytes
}

// SectorSize returns the configured logical sector size in bytes.
func (d *FileDevice) SectorSize() uint64 {
	return d.sectorSize
}

// Close closes the underlying image file.
func (d *FileDevice) Close() error {
	return d.file.Close()
}

// IsLocked reports whether at least one simulated volume lock is currently held.
func (d *FileDevice) IsLocked() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lockCount > 0
}

// LockAndDismountVolumes tracks a simulated volume lock over [startLBA, endLBA].
func (d *FileDevice) LockAndDismountVolumes(startLBA, endLBA uint64) (func() error, error) {
	if d.readOnly {
		return nil, ErrReadOnly
	}
	d.mu.Lock()
	d.lockCount++
	d.mu.Unlock()

	var once sync.Once
	unlock := func() error {
		once.Do(func() {
			d.mu.Lock()
			if d.lockCount > 0 {
				d.lockCount--
			}
			d.mu.Unlock()
		})
		return nil
	}
	return unlock, nil
}

// ShrinkFilesystem is a safe no-op for raw binary image simulation so partition
// payloads remain intact for SHA-256 verification.
func (d *FileDevice) ShrinkFilesystem(_ context.Context, part model.Partition, newSizeBytes uint64, _ func(done, total uint64)) error {
	return nil
}

// ExtendFilesystem is a safe no-op for raw binary image simulation so partition
// payloads remain intact for SHA-256 verification.
func (d *FileDevice) ExtendFilesystem(part model.Partition, newSizeBytes uint64) error {
	return nil
}

// RefreshOSPartitionTable is a no-op for image files.
func (d *FileDevice) RefreshOSPartitionTable() error {
	return nil
}

// TrimRange validates alignment and bounds and records the trimmed gap in TrimmedRanges
// without modifying image bytes.
func (d *FileDevice) TrimRange(startByte, lengthBytes uint64) error {
	if d.readOnly {
		return ErrReadOnly
	}
	if startByte%d.sectorSize != 0 || lengthBytes%d.sectorSize != 0 {
		return fmt.Errorf("%w: trim start=%d len=%d not aligned to sector size %d", ErrUnalignedAccess, startByte, lengthBytes, d.sectorSize)
	}
	if lengthBytes == 0 {
		return nil
	}
	if startByte > d.sizeBytes || lengthBytes > d.sizeBytes-startByte {
		return fmt.Errorf("%w: trim start=%d len=%d exceeds size %d", ErrOutOfBounds, startByte, lengthBytes, d.sizeBytes)
	}

	startLBA := startByte / d.sectorSize
	endLBA := startLBA + (lengthBytes / d.sectorSize) - 1

	d.mu.Lock()
	d.TrimmedRanges = append(d.TrimmedRanges, model.Gap{
		StartLBA:  startLBA,
		EndLBA:    endLBA,
		SizeBytes: lengthBytes,
	})
	d.mu.Unlock()
	return nil
}
