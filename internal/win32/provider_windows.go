//go:build windows

package win32

import (
	"errors"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// ErrNotWindows is returned by Win32 physical-disk operations on non-Windows platforms.
var ErrNotWindows = errors.New("operações de disco físico Win32 estão disponíveis apenas no Windows")

// WindowsSupported reports whether native Win32 physical-disk APIs are available.
func WindowsSupported() bool {
	return true
}

// EnumerateDisks enumerates physical drives accessible via Win32.
func EnumerateDisks() ([]model.Disk, error) {
	return EnumeratePhysicalDisks()
}

// OpenPhysicalDisk opens \\.\PhysicalDriveN as an engine.BlockDevice.
func OpenPhysicalDisk(diskNum int, readWrite bool) (engine.BlockDevice, error) {
	return OpenPhysicalDiskDevice(diskNum, readWrite)
}
