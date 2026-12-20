//go:build windows

package win32

import (
	"fmt"
	"syscall"
	"unsafe"
)

// ctlCode builds a Windows IOCTL/FSCTL control code matching the Win32 CTL_CODE macro.
func ctlCode(deviceType, function, method, access uint32) uint32 {
	return (deviceType << 16) | (access << 14) | (function << 2) | method
}

// Win32 device type, method, and access constants for CTL_CODE construction.
const (
	fileDeviceDisk        uint32 = 0x00000007
	fileDeviceFileSystem  uint32 = 0x00000009
	fileDeviceMassStorage uint32 = 0x0000002D
	ioctlVolumeBase       uint32 = 0x00000056

	methodBuffered  uint32 = 0
	methodInDirect  uint32 = 1
	methodOutDirect uint32 = 2
	methodNeither   uint32 = 3

	fileAnyAccess   uint32 = 0
	fileReadAccess  uint32 = 1
	fileWriteAccess uint32 = 2
)

// Exact Windows IOCTL and FSCTL codes matching winioctl.h / ntddstor.h / ntdddisk.h.
const (
	IOCTL_DISK_GET_DRIVE_GEOMETRY_EX         uint32 = 0x000700A0 // CTL_CODE(0x07, 0x0028, 0, 0)
	IOCTL_DISK_UPDATE_PROPERTIES             uint32 = 0x00070140 // CTL_CODE(0x07, 0x0050, 0, 0)
	IOCTL_STORAGE_QUERY_PROPERTY             uint32 = 0x002D1400 // CTL_CODE(0x2D, 0x0500, 0, 0)
	IOCTL_STORAGE_MANAGE_DATA_SET_ATTRIBUTES uint32 = 0x002D9404 // CTL_CODE(0x2D, 0x0501, 0, 2)
	IOCTL_VOLUME_GET_VOLUME_DISK_EXTENTS     uint32 = 0x00560000 // CTL_CODE(0x56, 0x0000, 0, 0)

	FSCTL_LOCK_VOLUME            uint32 = 0x00090018 // CTL_CODE(0x09, 6, 0, 0)
	FSCTL_UNLOCK_VOLUME          uint32 = 0x0009001C // CTL_CODE(0x09, 7, 0, 0)
	FSCTL_DISMOUNT_VOLUME        uint32 = 0x00090020 // CTL_CODE(0x09, 8, 0, 0)
	FSCTL_GET_NTFS_VOLUME_DATA   uint32 = 0x00090064 // CTL_CODE(0x09, 25, 0, 0)
	FSCTL_GET_VOLUME_BITMAP      uint32 = 0x0009006F // CTL_CODE(0x09, 27, 3, 0)
	FSCTL_ALLOW_EXTENDED_DASD_IO uint32 = 0x00090083 // CTL_CODE(0x09, 32, 3, 0)
	FSCTL_EXTEND_VOLUME          uint32 = 0x000900F0 // CTL_CODE(0x09, 60, 0, 0)
	FSCTL_SHRINK_VOLUME          uint32 = 0x000901B0 // CTL_CODE(0x09, 108, 0, 0)
)

// STORAGE_PROPERTY_ID and STORAGE_QUERY_TYPE constants.
const (
	StorageDeviceProperty            uint32 = 0
	StorageAccessAlignmentProperty   uint32 = 6
	StorageDeviceSeekPenaltyProperty uint32 = 7
	StorageDeviceTrimProperty        uint32 = 8

	PropertyStandardQuery uint32 = 0
)

// STORAGE_BUS_TYPE enum values from winioctl.h.
const (
	BusTypeScsi              uint32 = 1
	BusTypeUsb               uint32 = 7
	BusTypeSas               uint32 = 10
	BusTypeSata              uint32 = 11
	BusTypeVirtual           uint32 = 14
	BusTypeFileBackedVirtual uint32 = 15
	BusTypeNvme              uint32 = 17
)

// DEVICE_DSM_ACTION constants.
const (
	DeviceDsmAction_Trim uint32 = 1
)

// SHRINK_VOLUME_REQUEST_TYPES constants.
const (
	ShrinkPrepare int32 = 1
	ShrinkCommit  int32 = 2
	ShrinkAbort   int32 = 3
)

// TOKEN_INFORMATION_CLASS elevation constant and ShellExecute show command.
const (
	TokenElevation uint32  = 20
	swShowNormal   uintptr = 1
)

// Common Win32 file I/O and error constants.
const (
	fileShareRead        uint32 = 0x00000001
	fileShareWrite       uint32 = 0x00000002
	fileShareDelete      uint32 = 0x00000004
	openExisting         uint32 = 3
	genericRead          uint32 = 0x80000000
	genericWrite         uint32 = 0x40000000
	fileFlagWriteThrough uint32 = 0x80000000
	fileBegin            uint32 = 0

	winErrFileNotFound       syscall.Errno = 2
	winErrPathNotFound       syscall.Errno = 3
	winErrAccessDenied       syscall.Errno = 5
	winErrNoMoreFiles        syscall.Errno = 18
	winErrSharingViolation   syscall.Errno = 32
	winErrLockViolation      syscall.Errno = 33
	winErrInsufficientBuffer syscall.Errno = 122
	winErrMoreData           syscall.Errno = 234
)

// StoragePropertyQuery matches Windows x64 STORAGE_PROPERTY_QUERY (12 bytes).
type StoragePropertyQuery struct {
	PropertyID           uint32
	QueryType            uint32
	AdditionalParameters [4]byte
}

// StorageDeviceDescriptor matches Windows x64 STORAGE_DEVICE_DESCRIPTOR (40 bytes).
type StorageDeviceDescriptor struct {
	Version               uint32
	Size                  uint32
	DeviceType            byte
	DeviceTypeModifier    byte
	RemovableMedia        byte
	CommandQueueing       byte
	VendorIDOffset        uint32
	ProductIDOffset       uint32
	ProductRevisionOffset uint32
	SerialNumberOffset    uint32
	BusType               uint32
	RawPropertiesLength   uint32
	RawDeviceProperties   [1]byte
}

// StorageAccessAlignmentDescriptor matches Windows x64 STORAGE_ACCESS_ALIGNMENT_DESCRIPTOR (28 bytes).
type StorageAccessAlignmentDescriptor struct {
	Version                       uint32
	Size                          uint32
	BytesPerCacheLine             uint32
	BytesOffsetForCacheAlignment  uint32
	BytesPerLogicalSector         uint32
	BytesPerPhysicalSector        uint32
	BytesOffsetForSectorAlignment uint32
}

// DeviceSeekPenaltyDescriptor matches Windows x64 DEVICE_SEEK_PENALTY_DESCRIPTOR (12 bytes).
type DeviceSeekPenaltyDescriptor struct {
	Version           uint32
	Size              uint32
	IncursSeekPenalty byte
	_                 [3]byte
}

// DeviceTrimDescriptor matches Windows x64 DEVICE_TRIM_DESCRIPTOR (12 bytes).
type DeviceTrimDescriptor struct {
	Version     uint32
	Size        uint32
	TrimEnabled byte
	_           [3]byte
}

// DeviceManageDataSetAttributes matches Windows x64 DEVICE_MANAGE_DATA_SET_ATTRIBUTES (28 bytes).
type DeviceManageDataSetAttributes struct {
	Size                 uint32
	Action               uint32
	Flags                uint32
	ParameterBlockOffset uint32
	ParameterBlockLength uint32
	DataSetRangesOffset  uint32
	DataSetRangesLength  uint32
}

// DeviceDataSetRange matches Windows x64 DEVICE_DATA_SET_RANGE (16 bytes).
type DeviceDataSetRange struct {
	StartingOffset int64
	LengthInBytes  uint64
}

// DiskGeometry matches Windows x64 DISK_GEOMETRY (24 bytes).
type DiskGeometry struct {
	Cylinders         int64
	MediaType         uint32
	TracksPerCylinder uint32
	SectorsPerTrack   uint32
	BytesPerSector    uint32
}

// DiskGeometryEx matches the fixed prefix of Windows x64 DISK_GEOMETRY_EX up through DiskSize (32 bytes).
type DiskGeometryEx struct {
	Geometry DiskGeometry
	DiskSize int64
}

// DiskExtent matches Windows x64 DISK_EXTENT (24 bytes).
type DiskExtent struct {
	DiskNumber     uint32
	_              uint32
	StartingOffset int64
	ExtentLength   int64
}

// NtfsVolumeDataBuffer matches Windows x64 NTFS_VOLUME_DATA_BUFFER (96 bytes).
type NtfsVolumeDataBuffer struct {
	VolumeSerialNumber           int64
	NumberSectors                int64
	TotalClusters                int64
	FreeClusters                 int64
	TotalReserved                int64
	BytesPerSector               uint32
	BytesPerCluster              uint32
	BytesPerFileRecordSegment    uint32
	ClustersPerFileRecordSegment uint32
	MftValidDataLength           int64
	MftStartLcn                  int64
	Mft2StartLcn                 int64
	MftZoneStart                 int64
	MftZoneEnd                   int64
}

// ShrinkVolumeInformation matches Windows x64 SHRINK_VOLUME_INFORMATION (24 bytes).
type ShrinkVolumeInformation struct {
	ShrinkRequestType  int32
	_                  uint32
	Flags              uint64
	NewNumberOfSectors int64
}

// StartingLCNInputBuffer matches Windows x64 STARTING_LCN_INPUT_BUFFER (8 bytes).
type StartingLCNInputBuffer struct {
	StartingLCN int64
}

// VolumeBitmapBufferHeader matches the fixed header of Windows x64 VOLUME_BITMAP_BUFFER (16 bytes).
type VolumeBitmapBufferHeader struct {
	StartingLCN int64
	BitmapSize  int64
}

// TokenElevationInfo matches Windows TOKEN_ELEVATION (4 bytes).
type TokenElevationInfo struct {
	TokenIsElevated uint32
}

var (
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")
	modAdvapi32 = syscall.NewLazyDLL("advapi32.dll")
	modShell32  = syscall.NewLazyDLL("shell32.dll")

	procFlushFileBuffers             = modKernel32.NewProc("FlushFileBuffers")
	procDeviceIoControl              = modKernel32.NewProc("DeviceIoControl")
	procSetFilePointerEx             = modKernel32.NewProc("SetFilePointerEx")
	procReadFile                     = modKernel32.NewProc("ReadFile")
	procWriteFile                    = modKernel32.NewProc("WriteFile")
	procFindFirstVolumeW             = modKernel32.NewProc("FindFirstVolumeW")
	procFindNextVolumeW              = modKernel32.NewProc("FindNextVolumeW")
	procFindVolumeClose              = modKernel32.NewProc("FindVolumeClose")
	procGetVolumePathNamesForVolumeW = modKernel32.NewProc("GetVolumePathNamesForVolumeNameW")
	procGetVolumeInformationW        = modKernel32.NewProc("GetVolumeInformationW")
	procGetDiskFreeSpaceExW          = modKernel32.NewProc("GetDiskFreeSpaceExW")
	procGetWindowsDirectoryW         = modKernel32.NewProc("GetWindowsDirectoryW")
	procGetFirmwareType              = modKernel32.NewProc("GetFirmwareType")
	procSetVolumeMountPointW         = modKernel32.NewProc("SetVolumeMountPointW")
	procDeleteVolumeMountPointW      = modKernel32.NewProc("DeleteVolumeMountPointW")
	procGetLogicalDrives             = modKernel32.NewProc("GetLogicalDrives")
	procOpenProcessToken             = modAdvapi32.NewProc("OpenProcessToken")
	procGetTokenInformation          = modAdvapi32.NewProc("GetTokenInformation")
	procShellExecuteW                = modShell32.NewProc("ShellExecuteW")
)

// DetectFirmwareType returns "uefi", "bios", or "unknown" using kernel32 GetFirmwareType.
func DetectFirmwareType() string {
	var ft uint32
	r1, _, _ := procGetFirmwareType.Call(uintptr(unsafe.Pointer(&ft)))
	if r1 == 0 {
		return "unknown"
	}
	switch ft {
	case 1:
		return "bios"
	case 2:
		return "uefi"
	default:
		return "unknown"
	}
}

func openWin32Handle(path string, access, shareMode, creation, flags uint32) (syscall.Handle, error) {
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return syscall.InvalidHandle, fmt.Errorf("caminho inválido %q: %w", path, err)
	}
	handle, err := syscall.CreateFile(pathPtr, access, shareMode, nil, creation, flags, 0)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	return handle, nil
}

// deviceIoControl executes DeviceIoControl without storing unsafe pointers in uintptr locals.
func deviceIoControl(handle syscall.Handle, code uint32, in, out []byte) (uint32, error) {
	var returned uint32
	var r1 uintptr
	var err error
	switch {
	case len(in) == 0 && len(out) == 0:
		r1, _, err = procDeviceIoControl.Call(
			uintptr(handle), uintptr(code),
			0, 0,
			0, 0,
			uintptr(unsafe.Pointer(&returned)), 0,
		)
	case len(in) > 0 && len(out) == 0:
		r1, _, err = procDeviceIoControl.Call(
			uintptr(handle), uintptr(code),
			uintptr(unsafe.Pointer(&in[0])), uintptr(len(in)),
			0, 0,
			uintptr(unsafe.Pointer(&returned)), 0,
		)
	case len(in) == 0 && len(out) > 0:
		r1, _, err = procDeviceIoControl.Call(
			uintptr(handle), uintptr(code),
			0, 0,
			uintptr(unsafe.Pointer(&out[0])), uintptr(len(out)),
			uintptr(unsafe.Pointer(&returned)), 0,
		)
	default:
		r1, _, err = procDeviceIoControl.Call(
			uintptr(handle), uintptr(code),
			uintptr(unsafe.Pointer(&in[0])), uintptr(len(in)),
			uintptr(unsafe.Pointer(&out[0])), uintptr(len(out)),
			uintptr(unsafe.Pointer(&returned)), 0,
		)
	}
	if r1 == 0 {
		if err == nil || err == syscall.Errno(0) {
			return returned, fmt.Errorf("DeviceIoControl(0x%08X) falhou", code)
		}
		return returned, err
	}
	return returned, nil
}

func setFilePointerEx(handle syscall.Handle, offset int64, moveMethod uint32) (int64, error) {
	var newPos int64
	var r1 uintptr
	var err error
	if unsafe.Sizeof(uintptr(0)) == 4 {
		// On 32-bit Windows (GOARCH=386), int64 liDistanceToMove spans two uintptr slots (lo, hi).
		r1, _, err = procSetFilePointerEx.Call(
			uintptr(handle),
			uintptr(uint32(offset)),
			uintptr(uint32(uint64(offset)>>32)),
			uintptr(unsafe.Pointer(&newPos)),
			uintptr(moveMethod),
		)
	} else {
		r1, _, err = procSetFilePointerEx.Call(
			uintptr(handle),
			uintptr(offset),
			uintptr(unsafe.Pointer(&newPos)),
			uintptr(moveMethod),
		)
	}
	if r1 == 0 {
		if err == nil || err == syscall.Errno(0) {
			return 0, fmt.Errorf("SetFilePointerEx(%d) falhou", offset)
		}
		return 0, err
	}
	return newPos, nil
}

func readFile(handle syscall.Handle, buf []byte) (uint32, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	var read uint32
	r1, _, err := procReadFile.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		uintptr(unsafe.Pointer(&read)),
		0,
	)
	if r1 == 0 {
		if err == nil || err == syscall.Errno(0) {
			return read, fmt.Errorf("ReadFile falhou")
		}
		return read, err
	}
	return read, nil
}

func writeFile(handle syscall.Handle, buf []byte) (uint32, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	var written uint32
	r1, _, err := procWriteFile.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		uintptr(unsafe.Pointer(&written)),
		0,
	)
	if r1 == 0 {
		if err == nil || err == syscall.Errno(0) {
			return written, fmt.Errorf("WriteFile falhou")
		}
		return written, err
	}
	return written, nil
}

func flushFileBuffers(handle syscall.Handle) error {
	r1, _, err := procFlushFileBuffers.Call(uintptr(handle))
	if r1 == 0 {
		if err == nil || err == syscall.Errno(0) {
			return fmt.Errorf("FlushFileBuffers falhou")
		}
		return err
	}
	return nil
}
