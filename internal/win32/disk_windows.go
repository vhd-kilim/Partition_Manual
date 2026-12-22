//go:build windows

package win32

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"syscall"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

const (
	maxPhysicalDrives = 32
	ioChunkBytes      = 4 * 1024 * 1024
)

var (
	_ engine.BlockDevice      = (*PhysicalDiskDevice)(nil)
	_ engine.VolumeController = (*PhysicalDiskDevice)(nil)
)

// PhysicalDiskDevice wraps a Win32 \\.\PhysicalDriveN handle and implements both
// engine.BlockDevice and engine.VolumeController.
type PhysicalDiskDevice struct {
	mu            sync.Mutex
	handle        syscall.Handle
	diskNumber    int
	sizeBytes     uint64
	sectorSize    uint64
	trimSupported bool
	readOnly      bool
	closed        bool
}

// OpenPhysicalDiskDevice opens \\.\PhysicalDriveN for raw sector-aligned I/O.
func OpenPhysicalDiskDevice(diskNum int, readWrite bool) (*PhysicalDiskDevice, error) {
	if diskNum < 0 {
		return nil, fmt.Errorf("número de disco físico inválido: %d", diskNum)
	}
	path := fmt.Sprintf(`\\.\PhysicalDrive%d`, diskNum)
	access := genericRead
	flags := uint32(0)
	if readWrite {
		access |= genericWrite
		flags = fileFlagWriteThrough
	}

	handle, err := openWin32Handle(path, access, fileShareRead|fileShareWrite, openExisting, flags)
	if err != nil {
		return nil, fmt.Errorf("falha ao abrir %s: %w", path, err)
	}

	sizeBytes, geomSectorSize, err := queryDriveGeometryEx(handle)
	if err != nil || sizeBytes == 0 {
		_ = syscall.CloseHandle(handle)
		if err != nil {
			return nil, fmt.Errorf("falha ao consultar geometria de %s: %w", path, err)
		}
		return nil, fmt.Errorf("disco %s retornou tamanho zero", path)
	}

	sectorSize := uint64(geomSectorSize)
	if align, alignErr := queryAccessAlignment(handle); alignErr == nil && align.BytesPerLogicalSector > 0 {
		sectorSize = uint64(align.BytesPerLogicalSector)
	}
	if sectorSize == 0 {
		sectorSize = 512
	}

	trimSupported := queryTrimSupported(handle)

	return &PhysicalDiskDevice{
		handle:        handle,
		diskNumber:    diskNum,
		sizeBytes:     sizeBytes,
		sectorSize:    sectorSize,
		trimSupported: trimSupported,
		readOnly:      !readWrite,
	}, nil
}

// DiskNumber returns the Windows physical drive number.
func (d *PhysicalDiskDevice) DiskNumber() int {
	return d.diskNumber
}

// TrimSupported reports whether the underlying device advertises TRIM/unmap support.
func (d *PhysicalDiskDevice) TrimSupported() bool {
	return d.trimSupported
}

// SizeBytes returns the total byte size of the physical disk.
func (d *PhysicalDiskDevice) SizeBytes() uint64 {
	return d.sizeBytes
}

// SectorSize returns the logical sector size in bytes.
func (d *PhysicalDiskDevice) SectorSize() uint64 {
	return d.sectorSize
}

// ReadAt reads len(p) bytes at off using SetFilePointerEx + ReadFile with strict sector alignment.
func (d *PhysicalDiskDevice) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: offset negativo %d", engine.ErrUnalignedAccess, off)
	}
	uoff := uint64(off)
	ulen := uint64(len(p))
	if uoff%d.sectorSize != 0 || ulen%d.sectorSize != 0 {
		return 0, fmt.Errorf("%w: leitura off=%d len=%d não alinhada ao setor %d", engine.ErrUnalignedAccess, off, len(p), d.sectorSize)
	}
	if uoff > d.sizeBytes || ulen > d.sizeBytes-uoff {
		return 0, fmt.Errorf("%w: leitura off=%d len=%d excede disco %d", engine.ErrOutOfBounds, off, len(p), d.sizeBytes)
	}
	if ulen == 0 {
		return 0, nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, errors.New("dispositivo de disco fechado")
	}

	if _, err := setFilePointerEx(d.handle, off, fileBegin); err != nil {
		return 0, fmt.Errorf("SetFilePointerEx leitura %d: %w", off, err)
	}

	total := 0
	for total < len(p) {
		end := total + ioChunkBytes
		if end > len(p) {
			end = len(p)
		}
		n, err := readFile(d.handle, p[total:end])
		total += int(n)
		if err != nil {
			return total, fmt.Errorf("ReadFile em %d: %w", off+int64(total), err)
		}
		if n == 0 {
			return total, io.EOF
		}
	}
	return total, nil
}

// WriteAt writes len(p) bytes at off using SetFilePointerEx + WriteFile with strict sector alignment.
func (d *PhysicalDiskDevice) WriteAt(p []byte, off int64) (int, error) {
	if d.readOnly {
		return 0, engine.ErrReadOnly
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: offset negativo %d", engine.ErrUnalignedAccess, off)
	}
	uoff := uint64(off)
	ulen := uint64(len(p))
	if uoff%d.sectorSize != 0 || ulen%d.sectorSize != 0 {
		return 0, fmt.Errorf("%w: escrita off=%d len=%d não alinhada ao setor %d", engine.ErrUnalignedAccess, off, len(p), d.sectorSize)
	}
	if uoff > d.sizeBytes || ulen > d.sizeBytes-uoff {
		return 0, fmt.Errorf("%w: escrita off=%d len=%d excede disco %d", engine.ErrOutOfBounds, off, len(p), d.sizeBytes)
	}
	if ulen == 0 {
		return 0, nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, errors.New("dispositivo de disco fechado")
	}

	if _, err := setFilePointerEx(d.handle, off, fileBegin); err != nil {
		return 0, fmt.Errorf("SetFilePointerEx escrita %d: %w", off, err)
	}

	total := 0
	for total < len(p) {
		end := total + ioChunkBytes
		if end > len(p) {
			end = len(p)
		}
		n, err := writeFile(d.handle, p[total:end])
		total += int(n)
		if err != nil {
			return total, fmt.Errorf("WriteFile em %d: %w", off+int64(total), err)
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

// Sync flushes buffered writes to the physical disk via FlushFileBuffers.
func (d *PhysicalDiskDevice) Sync() error {
	if d.readOnly {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("dispositivo de disco fechado")
	}
	if err := flushFileBuffers(d.handle); err != nil {
		return fmt.Errorf("FlushFileBuffers em PhysicalDrive%d: %w", d.diskNumber, err)
	}
	return nil
}

// Close closes the underlying Win32 disk handle idempotently.
func (d *PhysicalDiskDevice) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	return syscall.CloseHandle(d.handle)
}

// RefreshOSPartitionTable makes Windows adopt the partition table written to the disk.
func (d *PhysicalDiskDevice) RefreshOSPartitionTable() error {
	if d.announceLayout() == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("dispositivo de disco fechado")
	}
	if _, err := deviceIoControl(d.handle, IOCTL_DISK_UPDATE_PROPERTIES, nil, nil); err != nil {
		return fmt.Errorf("IOCTL_DISK_UPDATE_PROPERTIES em PhysicalDrive%d: %w", d.diskNumber, err)
	}
	return nil
}

// TrimRange sends IOCTL_STORAGE_MANAGE_DATA_SET_ATTRIBUTES (DeviceDsmAction_Trim) for [startByte, startByte+lengthBytes).
func (d *PhysicalDiskDevice) TrimRange(startByte, lengthBytes uint64) error {
	if d.readOnly {
		return engine.ErrReadOnly
	}
	if lengthBytes == 0 {
		return nil
	}
	if startByte%d.sectorSize != 0 || lengthBytes%d.sectorSize != 0 {
		return fmt.Errorf("%w: trim start=%d len=%d não alinhado ao setor %d", engine.ErrUnalignedAccess, startByte, lengthBytes, d.sectorSize)
	}
	if startByte > d.sizeBytes || lengthBytes > d.sizeBytes-startByte || startByte > math.MaxInt64 {
		return fmt.Errorf("%w: trim start=%d len=%d excede disco %d", engine.ErrOutOfBounds, startByte, lengthBytes, d.sizeBytes)
	}
	if !d.trimSupported {
		return nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("dispositivo de disco fechado")
	}

	// 28-byte DEVICE_MANAGE_DATA_SET_ATTRIBUTES header + 4-byte pad for 8-byte alignment + 16-byte DEVICE_DATA_SET_RANGE.
	var inBuf [48]byte
	binary.LittleEndian.PutUint32(inBuf[0:4], 28)                   // Size
	binary.LittleEndian.PutUint32(inBuf[4:8], DeviceDsmAction_Trim) // Action
	binary.LittleEndian.PutUint32(inBuf[8:12], 0)                   // Flags
	binary.LittleEndian.PutUint32(inBuf[12:16], 0)                  // ParameterBlockOffset
	binary.LittleEndian.PutUint32(inBuf[16:20], 0)                  // ParameterBlockLength
	binary.LittleEndian.PutUint32(inBuf[20:24], 32)                 // DataSetRangesOffset (8-byte aligned)
	binary.LittleEndian.PutUint32(inBuf[24:28], 16)                 // DataSetRangesLength
	binary.LittleEndian.PutUint64(inBuf[32:40], startByte)          // StartingOffset
	binary.LittleEndian.PutUint64(inBuf[40:48], lengthBytes)        // LengthInBytes

	if _, err := deviceIoControl(d.handle, IOCTL_STORAGE_MANAGE_DATA_SET_ATTRIBUTES, inBuf[:], nil); err != nil {
		return fmt.Errorf("IOCTL_STORAGE_MANAGE_DATA_SET_ATTRIBUTES (TRIM) em PhysicalDrive%d: %w", d.diskNumber, err)
	}
	return nil
}

// LockAndDismountVolumes locks and dismounts all mounted volumes overlapping [startLBA, endLBA] on this disk.
func (d *PhysicalDiskDevice) LockAndDismountVolumes(startLBA, endLBA uint64) (func() error, error) {
	return lockAndDismountDiskVolumes(d.diskNumber, d.sectorSize, startLBA, endLBA)
}

// ShrinkFilesystem shrinks the specified partition's filesystem on this disk.
func (d *PhysicalDiskDevice) ShrinkFilesystem(ctx context.Context, part model.Partition, newSizeBytes uint64, progress func(done, total uint64)) error {
	return shrinkFilesystem(ctx, d.diskNumber, d.sectorSize, part, newSizeBytes, progress)
}

// ExtendFilesystem extends the specified partition's filesystem on this disk.
func (d *PhysicalDiskDevice) ExtendFilesystem(part model.Partition, newSizeBytes uint64) error {
	return extendFilesystem(d.diskNumber, d.sectorSize, part, newSizeBytes)
}

// EnumeratePhysicalDisks scans \\.\PhysicalDrive0..31, queries geometry and hardware descriptors,
// reads GPT/MBR layouts via table.ReadDiskLayout, and enriches partitions with mounted Windows volumes.
func EnumeratePhysicalDisks() ([]model.Disk, error) {
	vols, _ := enumerateMountedVolumes()

	var disks []model.Disk
	var accessDeniedErr error

	for i := 0; i < maxPhysicalDrives; i++ {
		dev, err := OpenPhysicalDiskDevice(i, false)
		if err != nil {
			if errors.Is(err, winErrFileNotFound) || errors.Is(err, winErrPathNotFound) {
				continue
			}
			if errors.Is(err, winErrAccessDenied) && accessDeniedErr == nil {
				accessDeniedErr = err
			}
			continue
		}

		disk := buildDiskModel(dev, vols)
		_ = dev.Close()
		disks = append(disks, disk)
	}

	if len(disks) == 0 && accessDeniedErr != nil {
		return nil, fmt.Errorf("acesso negado ao enumerar discos físicos (execute como Administrador): %w", accessDeniedErr)
	}
	return disks, nil
}

func buildDiskModel(dev *PhysicalDiskDevice, vols []mountedVolume) model.Disk {
	logicalSector := dev.sectorSize
	physicalSector := logicalSector
	if align, err := queryAccessAlignment(dev.handle); err == nil {
		if align.BytesPerLogicalSector > 0 {
			logicalSector = uint64(align.BytesPerLogicalSector)
		}
		if align.BytesPerPhysicalSector > 0 {
			physicalSector = uint64(align.BytesPerPhysicalSector)
		}
	}
	if physicalSector < logicalSector {
		physicalSector = logicalSector
	}

	modelName := fmt.Sprintf("PhysicalDrive%d", dev.diskNumber)
	serial := ""
	rawBusType := uint32(0)
	if desc, err := queryStorageDeviceDescriptor(dev.handle); err == nil {
		if desc.model != "" {
			modelName = desc.model
		}
		serial = desc.serial
		rawBusType = desc.busType
	}

	isSSD, seekKnown := queryIsSSD(dev.handle)
	busType, mediaType, finalSSD := classifyBusAndMedia(rawBusType, isSSD, seekKnown)

	disk := model.Disk{
		ID:                 fmt.Sprintf("disk-%d", dev.diskNumber),
		DiskNumber:         dev.diskNumber,
		Model:              modelName,
		Serial:             serial,
		MediaType:          mediaType,
		BusType:            busType,
		IsSSD:              finalSSD,
		TrimSupported:      dev.trimSupported,
		LogicalSectorSize:  logicalSector,
		PhysicalSectorSize: physicalSector,
		TotalSectors:       dev.sizeBytes / logicalSector,
		SizeBytes:          dev.sizeBytes,
		TableType:          model.TableUnknown,
		IsReadOnly:         false,
		IsSimulated:        false,
	}

	if err := table.ReadDiskLayout(dev, &disk); err == nil {
		enrichPartitionsWithVolumes(dev.diskNumber, disk.LogicalSectorSize, disk.Partitions, vols)
	} else {
		disk.LayoutError = err.Error()
	}
	return disk
}

func classifyBusAndMedia(rawBus uint32, isSSD, seekKnown bool) (model.BusType, model.MediaType, bool) {
	switch rawBus {
	case BusTypeNvme:
		return model.BusNVMe, model.MediaNVMESSD, true
	case BusTypeSata:
		if seekKnown && !isSSD {
			return model.BusSATA, model.MediaHDD, false
		}
		if isSSD {
			return model.BusSATA, model.MediaSATASSD, true
		}
		return model.BusSATA, model.MediaHDD, false
	case BusTypeUsb:
		return model.BusUSB, model.MediaUSB, isSSD
	case BusTypeSas:
		if isSSD {
			return model.BusSAS, model.MediaSATASSD, true
		}
		return model.BusSAS, model.MediaHDD, false
	case BusTypeScsi:
		if isSSD {
			return model.BusSCSI, model.MediaSATASSD, true
		}
		return model.BusSCSI, model.MediaHDD, false
	case BusTypeVirtual, BusTypeFileBackedVirtual:
		return model.BusVirtual, model.MediaVirtualImage, isSSD
	default:
		if isSSD {
			return model.BusUnknown, model.MediaSATASSD, true
		}
		return model.BusUnknown, model.MediaUnknown, false
	}
}

func encodeStoragePropertyQuery(propertyID uint32) [12]byte {
	var q [12]byte
	binary.LittleEndian.PutUint32(q[0:4], propertyID)
	binary.LittleEndian.PutUint32(q[4:8], PropertyStandardQuery)
	return q
}

func queryDriveGeometryEx(handle syscall.Handle) (sizeBytes uint64, bytesPerSector uint32, err error) {
	var buf [256]byte
	returned, err := deviceIoControl(handle, IOCTL_DISK_GET_DRIVE_GEOMETRY_EX, nil, buf[:])
	if err != nil {
		return 0, 0, err
	}
	if returned < 32 {
		return 0, 0, errors.New("resposta curta em IOCTL_DISK_GET_DRIVE_GEOMETRY_EX")
	}
	bytesPerSector = binary.LittleEndian.Uint32(buf[20:24])
	diskSize := int64(binary.LittleEndian.Uint64(buf[24:32]))
	if diskSize < 0 {
		return 0, bytesPerSector, errors.New("tamanho de disco negativo em IOCTL_DISK_GET_DRIVE_GEOMETRY_EX")
	}
	return uint64(diskSize), bytesPerSector, nil
}

type parsedDeviceDescriptor struct {
	model   string
	serial  string
	busType uint32
}

func queryStorageDeviceDescriptor(handle syscall.Handle) (parsedDeviceDescriptor, error) {
	q := encodeStoragePropertyQuery(StorageDeviceProperty)
	buf := make([]byte, 1024)
	returned, err := deviceIoControl(handle, IOCTL_STORAGE_QUERY_PROPERTY, q[:], buf)
	if err != nil {
		return parsedDeviceDescriptor{}, err
	}
	if returned < 36 {
		return parsedDeviceDescriptor{}, errors.New("resposta curta em StorageDeviceProperty")
	}
	needed := binary.LittleEndian.Uint32(buf[4:8])
	if needed > uint32(len(buf)) && needed <= 64*1024 {
		buf = make([]byte, needed)
		returned, err = deviceIoControl(handle, IOCTL_STORAGE_QUERY_PROPERTY, q[:], buf)
		if err != nil || returned < 36 {
			return parsedDeviceDescriptor{}, err
		}
	}

	data := buf[:returned]
	vendor := readCString(data, binary.LittleEndian.Uint32(data[12:16]))
	product := readCString(data, binary.LittleEndian.Uint32(data[16:20]))
	serial := readCString(data, binary.LittleEndian.Uint32(data[24:28]))
	busType := binary.LittleEndian.Uint32(data[28:32])

	var modelParts []string
	if vendor != "" {
		modelParts = append(modelParts, vendor)
	}
	if product != "" {
		modelParts = append(modelParts, product)
	}
	return parsedDeviceDescriptor{
		model:   strings.Join(modelParts, " "),
		serial:  serial,
		busType: busType,
	}, nil
}

func readCString(buf []byte, offset uint32) string {
	if offset == 0 || int(offset) >= len(buf) {
		return ""
	}
	sub := buf[offset:]
	if idx := bytes.IndexByte(sub, 0); idx >= 0 {
		sub = sub[:idx]
	}
	return strings.TrimSpace(string(sub))
}

func queryAccessAlignment(handle syscall.Handle) (StorageAccessAlignmentDescriptor, error) {
	q := encodeStoragePropertyQuery(StorageAccessAlignmentProperty)
	var buf [64]byte
	returned, err := deviceIoControl(handle, IOCTL_STORAGE_QUERY_PROPERTY, q[:], buf[:])
	if err != nil {
		return StorageAccessAlignmentDescriptor{}, err
	}
	if returned < 28 {
		return StorageAccessAlignmentDescriptor{}, errors.New("resposta curta em StorageAccessAlignmentProperty")
	}
	return StorageAccessAlignmentDescriptor{
		Version:                       binary.LittleEndian.Uint32(buf[0:4]),
		Size:                          binary.LittleEndian.Uint32(buf[4:8]),
		BytesPerCacheLine:             binary.LittleEndian.Uint32(buf[8:12]),
		BytesOffsetForCacheAlignment:  binary.LittleEndian.Uint32(buf[12:16]),
		BytesPerLogicalSector:         binary.LittleEndian.Uint32(buf[16:20]),
		BytesPerPhysicalSector:        binary.LittleEndian.Uint32(buf[20:24]),
		BytesOffsetForSectorAlignment: binary.LittleEndian.Uint32(buf[24:28]),
	}, nil
}

func queryIsSSD(handle syscall.Handle) (isSSD, known bool) {
	q := encodeStoragePropertyQuery(StorageDeviceSeekPenaltyProperty)
	var buf [16]byte
	returned, err := deviceIoControl(handle, IOCTL_STORAGE_QUERY_PROPERTY, q[:], buf[:])
	if err != nil || returned < 9 {
		return false, false
	}
	return buf[8] == 0, true
}

func queryTrimSupported(handle syscall.Handle) bool {
	q := encodeStoragePropertyQuery(StorageDeviceTrimProperty)
	var buf [16]byte
	returned, err := deviceIoControl(handle, IOCTL_STORAGE_QUERY_PROPERTY, q[:], buf[:])
	if err != nil || returned < 9 {
		return false
	}
	return buf[8] != 0
}
