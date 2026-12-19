//go:build !windows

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
	return false
}

// IsAdmin reports whether the process holds administrator elevation (always false off Windows).
func IsAdmin() bool {
	return false
}

// RelaunchElevated requests UAC elevation (unsupported off Windows).
func RelaunchElevated() error {
	return ErrNotWindows
}

// EnumerateDisks enumerates physical drives (unsupported off Windows).
func EnumerateDisks() ([]model.Disk, error) {
	return nil, ErrNotWindows
}

// OpenPhysicalDisk opens a physical drive (unsupported off Windows).
func OpenPhysicalDisk(diskNum int, readWrite bool) (engine.BlockDevice, error) {
	return nil, ErrNotWindows
}
