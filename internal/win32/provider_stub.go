//go:build !windows

package win32

import (
	"context"
	"errors"

	"github.com/vhd-kilim/Partition_Manual/internal/disktools"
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

// FindVolumeRootForExtent locates a mounted volume root path by exact disk extent (unsupported off Windows).
func FindVolumeRootForExtent(diskNumber int, sectorSize, startLBA, endLBA uint64) (string, error) {
	return "", ErrNotWindows
}

// FindDiskByIdentity locates a physical disk matching immutable identity fields (unsupported off Windows).
func FindDiskByIdentity(expected model.Disk) (int, model.Disk, error) {
	return -1, model.Disk{}, ErrNotWindows
}

// DetectFirmwareType returns "unknown" off Windows.
func DetectFirmwareType() string {
	return "unknown"
}

// EnsureVolumeDriveLetter assigns or returns a drive letter for a volume GUID (unsupported off Windows).
func EnsureVolumeDriveLetter(_ string) (string, func(), error) {
	return "", func() {}, ErrNotWindows
}

// OnlineShrinkObstacles inspects a mounted NTFS volume before shrinking it (unsupported off Windows).
func OnlineShrinkObstacles(_ context.Context, _ int, _ uint64, _ model.Partition, _ uint64) (model.ShrinkObstacles, error) {
	return model.ShrinkObstacles{}, ErrNotWindows
}

// The remaining functions do nothing off Windows; disk images need none of them.

func BringOnline(engine.BlockDevice) error { return nil }

func TakeOffline(engine.BlockDevice) error { return nil }

func VolumeLetters(int) map[uint64]string { return nil }

func RestoreLetters(int, map[uint64]string) {}

func FreeDriveLetters() []string { return []string{} }

func SetDriveLetter(int, uint64, model.Partition, string) error { return ErrNotWindows }

func SetVolumeLabel(int, uint64, model.Partition, string) error { return ErrNotWindows }

func FormatPartition(int, uint64, model.Partition, model.FilesystemType, string, bool, func(int)) error {
	return ErrNotWindows
}

func EnableBackupPrivileges() {}

func ShowInExplorer(string) error { return ErrNotWindows }

func ConvertRunningDiskToGPT(context.Context, int, bool) error { return ErrNotWindows }

func OpenCloneSources(engine.BlockDevice, model.Disk, []model.Partition) ([]disktools.CopyItem, func(), error) {
	return nil, func() {}, ErrNotWindows
}

func ProtectedDir(string) (string, error) { return "", ErrNotWindows }

func StartInstaller(string) error { return ErrNotWindows }
