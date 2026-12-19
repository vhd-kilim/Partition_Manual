package win32

import (
	"testing"
	"unsafe"
)

func testCtlCode(deviceType, function, method, access uint32) uint32 {
	return (deviceType << 16) | (access << 14) | (function << 2) | method
}

func TestIOCTLControlCodes(t *testing.T) {
	const (
		fileDeviceDisk        uint32 = 0x07
		fileDeviceFileSystem  uint32 = 0x09
		fileDeviceMassStorage uint32 = 0x2D
		ioctlVolumeBase       uint32 = 0x56

		methodBuffered uint32 = 0
		methodNeither  uint32 = 3

		fileAnyAccess   uint32 = 0
		fileWriteAccess uint32 = 2
	)

	cases := []struct {
		name       string
		deviceType uint32
		function   uint32
		method     uint32
		access     uint32
		want       uint32
	}{
		{"IOCTL_DISK_GET_DRIVE_GEOMETRY_EX", fileDeviceDisk, 0x0028, methodBuffered, fileAnyAccess, 0x000700A0},
		{"IOCTL_DISK_UPDATE_PROPERTIES", fileDeviceDisk, 0x0050, methodBuffered, fileAnyAccess, 0x00070140},
		{"IOCTL_STORAGE_QUERY_PROPERTY", fileDeviceMassStorage, 0x0500, methodBuffered, fileAnyAccess, 0x002D1400},
		{"IOCTL_STORAGE_MANAGE_DATA_SET_ATTRIBUTES", fileDeviceMassStorage, 0x0501, methodBuffered, fileWriteAccess, 0x002D9404},
		{"IOCTL_VOLUME_GET_VOLUME_DISK_EXTENTS", ioctlVolumeBase, 0x0000, methodBuffered, fileAnyAccess, 0x00560000},
		{"FSCTL_LOCK_VOLUME", fileDeviceFileSystem, 6, methodBuffered, fileAnyAccess, 0x00090018},
		{"FSCTL_UNLOCK_VOLUME", fileDeviceFileSystem, 7, methodBuffered, fileAnyAccess, 0x0009001C},
		{"FSCTL_DISMOUNT_VOLUME", fileDeviceFileSystem, 8, methodBuffered, fileAnyAccess, 0x00090020},
		{"FSCTL_GET_NTFS_VOLUME_DATA", fileDeviceFileSystem, 25, methodBuffered, fileAnyAccess, 0x00090064},
		{"FSCTL_GET_VOLUME_BITMAP", fileDeviceFileSystem, 27, methodNeither, fileAnyAccess, 0x0009006F},
		{"FSCTL_ALLOW_EXTENDED_DASD_IO", fileDeviceFileSystem, 32, methodNeither, fileAnyAccess, 0x00090083},
		{"FSCTL_EXTEND_VOLUME", fileDeviceFileSystem, 60, methodBuffered, fileAnyAccess, 0x000900F0},
		{"FSCTL_SHRINK_VOLUME", fileDeviceFileSystem, 108, methodBuffered, fileAnyAccess, 0x000901B0},
	}

	for _, tc := range cases {
		got := testCtlCode(tc.deviceType, tc.function, tc.method, tc.access)
		if got != tc.want {
			t.Errorf("%s: ctlCode(0x%X, 0x%X, %d, %d) = 0x%08X, want 0x%08X",
				tc.name, tc.deviceType, tc.function, tc.method, tc.access, got, tc.want)
		}
	}
}

func TestWindowsX64ABIStructLayouts(t *testing.T) {
	// Cross-platform mirrors matching the exact struct definitions in ioctl_windows.go.
	type abiStoragePropertyQuery struct {
		PropertyID           uint32
		QueryType            uint32
		AdditionalParameters [4]byte
	}
	type abiStorageDeviceDescriptor struct {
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
	type abiStorageAccessAlignmentDescriptor struct {
		Version                       uint32
		Size                          uint32
		BytesPerCacheLine             uint32
		BytesOffsetForCacheAlignment  uint32
		BytesPerLogicalSector         uint32
		BytesPerPhysicalSector        uint32
		BytesOffsetForSectorAlignment uint32
	}
	type abiDeviceSeekPenaltyDescriptor struct {
		Version           uint32
		Size              uint32
		IncursSeekPenalty byte
		_                 [3]byte
	}
	type abiDeviceTrimDescriptor struct {
		Version     uint32
		Size        uint32
		TrimEnabled byte
		_           [3]byte
	}
	type abiDeviceManageDataSetAttributes struct {
		Size                 uint32
		Action               uint32
		Flags                uint32
		ParameterBlockOffset uint32
		ParameterBlockLength uint32
		DataSetRangesOffset  uint32
		DataSetRangesLength  uint32
	}
	type abiDeviceDataSetRange struct {
		StartingOffset int64
		LengthInBytes  uint64
	}
	type abiDiskGeometry struct {
		Cylinders         int64
		MediaType         uint32
		TracksPerCylinder uint32
		SectorsPerTrack   uint32
		BytesPerSector    uint32
	}
	type abiDiskGeometryEx struct {
		Geometry abiDiskGeometry
		DiskSize int64
	}
	type abiDiskExtent struct {
		DiskNumber     uint32
		_              uint32
		StartingOffset int64
		ExtentLength   int64
	}
	type abiNtfsVolumeDataBuffer struct {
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
	type abiShrinkVolumeInformation struct {
		ShrinkRequestType  int32
		_                  uint32
		Flags              uint64
		NewNumberOfSectors int64
	}
	type abiStartingLCNInputBuffer struct {
		StartingLCN int64
	}
	type abiVolumeBitmapBufferHeader struct {
		StartingLCN int64
		BitmapSize  int64
	}
	type abiTokenElevationInfo struct {
		TokenIsElevated uint32
	}

	assertSize := func(name string, got, want uintptr) {
		t.Helper()
		if got != want {
			t.Errorf("sizeof(%s) = %d, want %d", name, got, want)
		}
	}
	assertOffset := func(name string, got, want uintptr) {
		t.Helper()
		if got != want {
			t.Errorf("offsetof(%s) = %d, want %d", name, got, want)
		}
	}

	assertSize("StoragePropertyQuery", unsafe.Sizeof(abiStoragePropertyQuery{}), 12)
	assertSize("StorageDeviceDescriptor", unsafe.Sizeof(abiStorageDeviceDescriptor{}), 40)
	assertOffset("StorageDeviceDescriptor.BusType", unsafe.Offsetof(abiStorageDeviceDescriptor{}.BusType), 28)
	assertOffset("StorageDeviceDescriptor.RawDeviceProperties", unsafe.Offsetof(abiStorageDeviceDescriptor{}.RawDeviceProperties), 36)

	assertSize("StorageAccessAlignmentDescriptor", unsafe.Sizeof(abiStorageAccessAlignmentDescriptor{}), 28)
	assertOffset("StorageAccessAlignmentDescriptor.BytesPerLogicalSector", unsafe.Offsetof(abiStorageAccessAlignmentDescriptor{}.BytesPerLogicalSector), 16)
	assertOffset("StorageAccessAlignmentDescriptor.BytesPerPhysicalSector", unsafe.Offsetof(abiStorageAccessAlignmentDescriptor{}.BytesPerPhysicalSector), 20)
	assertOffset("StorageAccessAlignmentDescriptor.BytesOffsetForSectorAlignment", unsafe.Offsetof(abiStorageAccessAlignmentDescriptor{}.BytesOffsetForSectorAlignment), 24)

	assertSize("DeviceSeekPenaltyDescriptor", unsafe.Sizeof(abiDeviceSeekPenaltyDescriptor{}), 12)
	assertOffset("DeviceSeekPenaltyDescriptor.IncursSeekPenalty", unsafe.Offsetof(abiDeviceSeekPenaltyDescriptor{}.IncursSeekPenalty), 8)

	assertSize("DeviceTrimDescriptor", unsafe.Sizeof(abiDeviceTrimDescriptor{}), 12)
	assertOffset("DeviceTrimDescriptor.TrimEnabled", unsafe.Offsetof(abiDeviceTrimDescriptor{}.TrimEnabled), 8)

	assertSize("DeviceManageDataSetAttributes", unsafe.Sizeof(abiDeviceManageDataSetAttributes{}), 28)
	assertSize("DeviceDataSetRange", unsafe.Sizeof(abiDeviceDataSetRange{}), 16)
	assertOffset("DeviceDataSetRange.LengthInBytes", unsafe.Offsetof(abiDeviceDataSetRange{}.LengthInBytes), 8)

	assertSize("DiskGeometry", unsafe.Sizeof(abiDiskGeometry{}), 24)
	assertOffset("DiskGeometry.BytesPerSector", unsafe.Offsetof(abiDiskGeometry{}.BytesPerSector), 20)
	assertSize("DiskGeometryEx", unsafe.Sizeof(abiDiskGeometryEx{}), 32)
	assertOffset("DiskGeometryEx.DiskSize", unsafe.Offsetof(abiDiskGeometryEx{}.DiskSize), 24)

	assertSize("DiskExtent", unsafe.Sizeof(abiDiskExtent{}), 24)
	assertOffset("DiskExtent.StartingOffset", unsafe.Offsetof(abiDiskExtent{}.StartingOffset), 8)
	assertOffset("DiskExtent.ExtentLength", unsafe.Offsetof(abiDiskExtent{}.ExtentLength), 16)

	assertSize("NtfsVolumeDataBuffer", unsafe.Sizeof(abiNtfsVolumeDataBuffer{}), 96)
	assertOffset("NtfsVolumeDataBuffer.BytesPerSector", unsafe.Offsetof(abiNtfsVolumeDataBuffer{}.BytesPerSector), 40)
	assertOffset("NtfsVolumeDataBuffer.BytesPerCluster", unsafe.Offsetof(abiNtfsVolumeDataBuffer{}.BytesPerCluster), 44)
	assertOffset("NtfsVolumeDataBuffer.MftValidDataLength", unsafe.Offsetof(abiNtfsVolumeDataBuffer{}.MftValidDataLength), 56)
	assertOffset("NtfsVolumeDataBuffer.MftZoneEnd", unsafe.Offsetof(abiNtfsVolumeDataBuffer{}.MftZoneEnd), 88)

	assertSize("ShrinkVolumeInformation", unsafe.Sizeof(abiShrinkVolumeInformation{}), 24)
	assertOffset("ShrinkVolumeInformation.Flags", unsafe.Offsetof(abiShrinkVolumeInformation{}.Flags), 8)
	assertOffset("ShrinkVolumeInformation.NewNumberOfSectors", unsafe.Offsetof(abiShrinkVolumeInformation{}.NewNumberOfSectors), 16)

	assertSize("StartingLCNInputBuffer", unsafe.Sizeof(abiStartingLCNInputBuffer{}), 8)
	assertSize("VolumeBitmapBufferHeader", unsafe.Sizeof(abiVolumeBitmapBufferHeader{}), 16)
	assertSize("TokenElevationInfo", unsafe.Sizeof(abiTokenElevationInfo{}), 4)
}
