package engine

import (
	"context"
	"errors"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// Sentinel errors returned by the execution engine and device implementations.
var (
	ErrInjectedCrash        = errors.New("engine: injected crash fault")
	ErrOfflineModeRequired  = errors.New("engine: plan requires offline pre-OS execution")
	ErrUnalignedAccess      = errors.New("engine: unaligned device access")
	ErrOutOfBounds          = errors.New("engine: offset or length exceeds device bounds")
	ErrReadOnly             = errors.New("engine: device is read-only")
	ErrUnsafeTrimRange      = errors.New("engine: trim range intersects partition or table metadata")
	ErrDeviceLayoutMismatch = errors.New("executor: device layout does not match plan BeforeDisk")
)

// BlockDevice abstracts a sector-addressable disk or binary disk image.
type BlockDevice interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
	Sync() error
	SizeBytes() uint64
	SectorSize() uint64
	Close() error
}

// VolumeController is optionally implemented by devices or OS adapters that
// manage mounted volumes, filesystem resizing, partition table reloads, and TRIM.
type VolumeController interface {
	LockAndDismountVolumes(startLBA, endLBA uint64) (func() error, error)
	// ShrinkFilesystem may first relocate files, reporting the bytes relocated so far.
	ShrinkFilesystem(ctx context.Context, part model.Partition, newSizeBytes uint64, progress func(done, total uint64)) error
	ExtendFilesystem(part model.Partition, newSizeBytes uint64) error
	RefreshOSPartitionTable() error
	TrimRange(startByte, lengthBytes uint64) error
}
