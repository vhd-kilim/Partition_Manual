//go:build windows

package win32

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

type mountedVolume struct {
	volumeGUIDPath   string // e.g. \\?\Volume{...}\
	volumeDevicePath string // e.g. \\?\Volume{...}
	driveLetter      string // e.g. C:
	label            string
	filesystem       string
	totalBytes       uint64
	freeBytes        uint64
	usedBytes        uint64
	usedKnown        bool
	isActiveOS       bool
	extents          []DiskExtent
}

type lockedVolumeHandle struct {
	path   string
	handle syscall.Handle
}

func normalizeVolumeDevicePath(path string) string {
	trimmed := strings.TrimSpace(path)
	trimmed = strings.TrimRight(trimmed, `\`)
	return trimmed
}

func ensureTrailingBackslash(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || strings.HasSuffix(trimmed, `\`) {
		return trimmed
	}
	return trimmed + `\`
}

func getSystemDrive() string {
	var buf [260]uint16
	r1, _, _ := procGetWindowsDirectoryW.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if r1 == 0 || r1 > uintptr(len(buf)) {
		return ""
	}
	winDir := syscall.UTF16ToString(buf[:r1])
	if len(winDir) >= 2 && winDir[1] == ':' {
		return strings.ToUpper(winDir[:2])
	}
	return ""
}

func enumerateMountedVolumes() ([]mountedVolume, error) {
	sysDrive := getSystemDrive()
	var nameBuf [1024]uint16
	r1, _, err := procFindFirstVolumeW.Call(
		uintptr(unsafe.Pointer(&nameBuf[0])),
		uintptr(len(nameBuf)),
	)
	handle := syscall.Handle(r1)
	if handle == syscall.InvalidHandle || r1 == 0 {
		if err != nil && err != syscall.Errno(0) {
			return nil, fmt.Errorf("FindFirstVolumeW falhou: %w", err)
		}
		return nil, errors.New("FindFirstVolumeW retornou handle inválido")
	}
	defer func() {
		_, _, _ = procFindVolumeClose.Call(uintptr(handle))
	}()

	var vols []mountedVolume
	for {
		guidPath := syscall.UTF16ToString(nameBuf[:])
		if guidPath != "" {
			vol := mountedVolume{
				volumeGUIDPath:   guidPath,
				volumeDevicePath: normalizeVolumeDevicePath(guidPath),
			}
			vol.driveLetter = getVolumeDriveLetter(guidPath)
			if sysDrive != "" && strings.EqualFold(vol.driveLetter, sysDrive) {
				vol.isActiveOS = true
			}
			vol.label, vol.filesystem = getVolumeInfo(guidPath)
			if total, free, ok := getVolumeFreeSpace(guidPath); ok {
				vol.totalBytes = total
				vol.freeBytes = free
				if total >= free {
					vol.usedBytes = total - free
				}
				vol.usedKnown = true
			}
			if exts, extErr := queryVolumeDiskExtents(vol.volumeDevicePath); extErr == nil {
				vol.extents = exts
			}
			vols = append(vols, vol)
		}

		next, _, nextErr := procFindNextVolumeW.Call(
			uintptr(handle),
			uintptr(unsafe.Pointer(&nameBuf[0])),
			uintptr(len(nameBuf)),
		)
		if next == 0 {
			if nextErr == winErrNoMoreFiles || nextErr == nil || nextErr == syscall.Errno(0) {
				break
			}
			return vols, fmt.Errorf("FindNextVolumeW falhou: %w", nextErr)
		}
	}

	return vols, nil
}

func getVolumeDriveLetter(volumeGUIDPath string) string {
	volPtr, err := syscall.UTF16PtrFromString(ensureTrailingBackslash(volumeGUIDPath))
	if err != nil {
		return ""
	}
	buf := make([]uint16, 256)
	for attempt := 0; attempt < 3; attempt++ {
		var retLen uint32
		r1, _, callErr := procGetVolumePathNamesForVolumeW.Call(
			uintptr(unsafe.Pointer(volPtr)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			uintptr(unsafe.Pointer(&retLen)),
		)
		if r1 != 0 {
			return extractDriveLetterFromMultiSZ(buf[:retLen])
		}
		if callErr == winErrMoreData && int(retLen) > len(buf) {
			buf = make([]uint16, retLen)
			continue
		}
		return ""
	}
	return ""
}

func extractDriveLetterFromMultiSZ(buf []uint16) string {
	start := 0
	for i := 0; i < len(buf); i++ {
		if buf[i] != 0 {
			continue
		}
		if i == start {
			break
		}
		entry := syscall.UTF16ToString(buf[start:i])
		if len(entry) >= 2 && entry[1] == ':' {
			return strings.ToUpper(entry[:2])
		}
		start = i + 1
	}
	return ""
}

func getVolumeInfo(volumeGUIDPath string) (label, fsName string) {
	volPtr, err := syscall.UTF16PtrFromString(ensureTrailingBackslash(volumeGUIDPath))
	if err != nil {
		return "", ""
	}
	var labelBuf [261]uint16
	var fsBuf [261]uint16
	var serial, maxComp, flags uint32
	r1, _, _ := procGetVolumeInformationW.Call(
		uintptr(unsafe.Pointer(volPtr)),
		uintptr(unsafe.Pointer(&labelBuf[0])),
		uintptr(len(labelBuf)),
		uintptr(unsafe.Pointer(&serial)),
		uintptr(unsafe.Pointer(&maxComp)),
		uintptr(unsafe.Pointer(&flags)),
		uintptr(unsafe.Pointer(&fsBuf[0])),
		uintptr(len(fsBuf)),
	)
	if r1 == 0 {
		return "", ""
	}
	return syscall.UTF16ToString(labelBuf[:]), syscall.UTF16ToString(fsBuf[:])
}

func getVolumeFreeSpace(volumeGUIDPath string) (total, free uint64, ok bool) {
	volPtr, err := syscall.UTF16PtrFromString(ensureTrailingBackslash(volumeGUIDPath))
	if err != nil {
		return 0, 0, false
	}
	var avail, totalBytes, totalFree uint64
	r1, _, _ := procGetDiskFreeSpaceExW.Call(
		uintptr(unsafe.Pointer(volPtr)),
		uintptr(unsafe.Pointer(&avail)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r1 == 0 {
		return 0, 0, false
	}
	return totalBytes, totalFree, true
}

func queryVolumeDiskExtents(volumeDevicePath string) ([]DiskExtent, error) {
	handle, err := openWin32Handle(
		normalizeVolumeDevicePath(volumeDevicePath),
		0,
		fileShareRead|fileShareWrite|fileShareDelete,
		openExisting,
		0,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = syscall.CloseHandle(handle) }()

	// VOLUME_DISK_EXTENTS starts with DWORD NumberOfDiskExtents + 4B pad + DISK_EXTENT[...].
	buf := make([]byte, 8+4*24)
	for attempt := 0; attempt < 4; attempt++ {
		returned, callErr := deviceIoControl(handle, IOCTL_VOLUME_GET_VOLUME_DISK_EXTENTS, nil, buf)
		if callErr == nil {
			return parseVolumeDiskExtents(buf[:returned])
		}
		if callErr == winErrMoreData || callErr == winErrInsufficientBuffer {
			if len(buf) >= 4 {
				count := binary.LittleEndian.Uint32(buf[0:4])
				needed := 8 + int(count)*24
				if needed > len(buf) && needed <= 8+1024*24 {
					buf = make([]byte, needed)
					continue
				}
			}
			buf = make([]byte, len(buf)*2)
			continue
		}
		return nil, callErr
	}
	return nil, errors.New("buffer insuficiente para IOCTL_VOLUME_GET_VOLUME_DISK_EXTENTS")
}

func parseVolumeDiskExtents(buf []byte) ([]DiskExtent, error) {
	if len(buf) < 8 {
		return nil, errors.New("resposta curta em IOCTL_VOLUME_GET_VOLUME_DISK_EXTENTS")
	}
	count := int(binary.LittleEndian.Uint32(buf[0:4]))
	maxCount := (len(buf) - 8) / 24
	if count > maxCount {
		count = maxCount
	}
	extents := make([]DiskExtent, 0, count)
	for i := 0; i < count; i++ {
		off := 8 + i*24
		extents = append(extents, DiskExtent{
			DiskNumber:     binary.LittleEndian.Uint32(buf[off : off+4]),
			StartingOffset: int64(binary.LittleEndian.Uint64(buf[off+8 : off+16])),
			ExtentLength:   int64(binary.LittleEndian.Uint64(buf[off+16 : off+24])),
		})
	}
	return extents, nil
}

func mapOSFilesystemName(name string) model.FilesystemType {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "ntfs":
		return model.FSNTFS
	case "fat32", "fat", "fat16", "fat12":
		return model.FSFAT32
	case "exfat":
		return model.FSExFAT
	case "refs":
		return model.FSReFS
	case "ext2":
		return model.FSExt2
	case "ext3":
		return model.FSExt3
	case "ext4":
		return model.FSExt4
	case "btrfs":
		return model.FSBtrfs
	case "xfs":
		return model.FSXFS
	default:
		return model.FSUnknown
	}
}

func rangesOverlap(aStart, aEnd, bStart, bEnd uint64) bool {
	return aStart <= bEnd && bStart <= aEnd
}

func extentRange(ext DiskExtent) (start, end uint64, ok bool) {
	if ext.StartingOffset < 0 || ext.ExtentLength <= 0 {
		return 0, 0, false
	}
	s := uint64(ext.StartingOffset)
	l := uint64(ext.ExtentLength)
	if math.MaxUint64-s < l-1 {
		return s, math.MaxUint64, true
	}
	return s, s + l - 1, true
}

func enrichPartitionsWithVolumes(diskNumber int, sectorSize uint64, parts []model.Partition, vols []mountedVolume) {
	if sectorSize == 0 {
		sectorSize = 512
	}
	runningKnown := false
	for _, v := range vols {
		runningKnown = runningKnown || v.isActiveOS
	}
	activeIDs := make(map[string]bool)
	if runningKnown {
		defer func() { table.ConfirmActiveOS(parts, activeIDs) }()
	}
	for i := range parts {
		p := &parts[i]
		pLen := p.LengthSectors()
		if pLen == 0 {
			continue
		}
		pStart := p.StartLBA * sectorSize
		pBytes := pLen * sectorSize
		pEnd := pStart + pBytes - 1
		if math.MaxUint64-pStart < pBytes-1 {
			pEnd = math.MaxUint64
		}

		matched := findMatchingVolume(diskNumber, pStart, pEnd, vols)
		if matched == nil {
			continue
		}

		p.DriveLetter = matched.driveLetter
		p.VolumeGUID = matched.volumeGUIDPath
		if matched.label != "" {
			p.Label = matched.label
		}
		if fs := mapOSFilesystemName(matched.filesystem); fs != model.FSUnknown {
			p.Filesystem = fs
		}
		if matched.usedKnown {
			p.UsedBytes = matched.usedBytes
			p.FreeBytes = matched.freeBytes
			p.UsedKnown = true
		}
		if matched.isActiveOS {
			activeIDs[p.ID] = true
		}
		if p.Filesystem == model.FSNTFS && matched.volumeDevicePath != "" {
			if minSize, err := QueryNTFSMinSizeBytes(matched.volumeDevicePath); err == nil && minSize > 0 {
				p.MinSizeBytes = minSize
			} else if p.MinSizeBytes == 0 && p.UsedKnown {
				p.MinSizeBytes = p.UsedBytes
			}
		}
	}
}

func findVolumeStartingAt(diskNumber int, pStart uint64, vols []mountedVolume) *mountedVolume {
	for i := range vols {
		for _, ext := range vols[i].extents {
			if start, _, ok := extentRange(ext); ok && int(ext.DiskNumber) == diskNumber && start == pStart {
				return &vols[i]
			}
		}
	}
	return nil
}

func findMatchingVolume(diskNumber int, pStart, pEnd uint64, vols []mountedVolume) *mountedVolume {
	var overlapCandidate *mountedVolume
	for i := range vols {
		v := &vols[i]
		for _, ext := range v.extents {
			if int(ext.DiskNumber) != diskNumber {
				continue
			}
			eStart, eEnd, ok := extentRange(ext)
			if !ok {
				continue
			}
			if eStart == pStart {
				return v
			}
			if overlapCandidate == nil && rangesOverlap(pStart, pEnd, eStart, eEnd) {
				overlapCandidate = v
			}
		}
	}
	return overlapCandidate
}

func lockAndDismountDiskVolumes(diskNumber int, sectorSize, startLBA, endLBA uint64) (func() error, error) {
	if endLBA < startLBA {
		return nil, fmt.Errorf("intervalo LBA inválido para bloqueio de volume: [%d, %d]", startLBA, endLBA)
	}
	if sectorSize == 0 {
		sectorSize = 512
	}
	rangeStart := startLBA * sectorSize
	rangeSectors := endLBA - startLBA + 1
	rangeBytes := rangeSectors * sectorSize
	rangeEnd := rangeStart + rangeBytes - 1
	if math.MaxUint64-rangeStart < rangeBytes-1 {
		rangeEnd = math.MaxUint64
	}

	vols, err := enumerateMountedVolumes()
	if err != nil {
		return nil, fmt.Errorf("falha ao enumerar volumes para bloqueio: %w", err)
	}

	var locked []lockedVolumeHandle
	cleanup := func(items []lockedVolumeHandle) error {
		var errs []error
		for _, item := range items {
			if _, err := deviceIoControl(item.handle, FSCTL_UNLOCK_VOLUME, nil, nil); err != nil {
				errs = append(errs, fmt.Errorf("unlock %s: %w", item.path, err))
			}
			if err := syscall.CloseHandle(item.handle); err != nil {
				errs = append(errs, fmt.Errorf("close %s: %w", item.path, err))
			}
		}
		return errors.Join(errs...)
	}

	for _, vol := range vols {
		if !volumeOverlapsDiskRange(vol, diskNumber, rangeStart, rangeEnd) {
			continue
		}
		handle, err := openWin32Handle(
			vol.volumeDevicePath,
			genericRead|genericWrite,
			fileShareRead|fileShareWrite,
			openExisting,
			0,
		)
		if err != nil {
			_ = cleanup(locked)
			return nil, fmt.Errorf("falha ao abrir volume %s (%s) para bloqueio: %w", vol.driveLetter, vol.volumeDevicePath, err)
		}

		if err := lockVolumeWithRetry(handle, 10, 100*time.Millisecond); err != nil {
			_ = syscall.CloseHandle(handle)
			_ = cleanup(locked)
			return nil, fmt.Errorf("falha ao bloquear volume %s (%s): %w", vol.driveLetter, vol.volumeDevicePath, err)
		}

		if _, err := deviceIoControl(handle, FSCTL_DISMOUNT_VOLUME, nil, nil); err != nil {
			_, _ = deviceIoControl(handle, FSCTL_UNLOCK_VOLUME, nil, nil)
			_ = syscall.CloseHandle(handle)
			_ = cleanup(locked)
			return nil, fmt.Errorf("falha ao desmontar volume %s (%s): %w", vol.driveLetter, vol.volumeDevicePath, err)
		}

		if _, err := deviceIoControl(handle, FSCTL_ALLOW_EXTENDED_DASD_IO, nil, nil); err != nil {
			_, _ = deviceIoControl(handle, FSCTL_UNLOCK_VOLUME, nil, nil)
			_ = syscall.CloseHandle(handle)
			_ = cleanup(locked)
			return nil, fmt.Errorf("falha ao habilitar DASD estendido no volume %s (%s): %w", vol.driveLetter, vol.volumeDevicePath, err)
		}

		locked = append(locked, lockedVolumeHandle{
			path:   vol.volumeDevicePath,
			handle: handle,
		})
	}

	var once sync.Once
	var unlockErr error
	return func() error {
		once.Do(func() {
			unlockErr = cleanup(locked)
		})
		return unlockErr
	}, nil
}

func volumeOverlapsDiskRange(vol mountedVolume, diskNumber int, rangeStart, rangeEnd uint64) bool {
	for _, ext := range vol.extents {
		if int(ext.DiskNumber) != diskNumber {
			continue
		}
		eStart, eEnd, ok := extentRange(ext)
		if !ok {
			continue
		}
		if rangesOverlap(rangeStart, rangeEnd, eStart, eEnd) {
			return true
		}
	}
	return false
}

func lockVolumeWithRetry(handle syscall.Handle, maxAttempts int, delay time.Duration) error {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		_, err := deviceIoControl(handle, FSCTL_LOCK_VOLUME, nil, nil)
		if err == nil {
			return nil
		}
		lastErr = err
		if err != winErrAccessDenied && err != winErrSharingViolation && err != winErrLockViolation {
			return err
		}
		if attempt+1 < maxAttempts {
			time.Sleep(delay)
		}
	}
	return lastErr
}

func parseNtfsVolumeData(buf []byte) (NtfsVolumeDataBuffer, error) {
	if len(buf) < 96 {
		return NtfsVolumeDataBuffer{}, errors.New("resposta curta em FSCTL_GET_NTFS_VOLUME_DATA")
	}
	return NtfsVolumeDataBuffer{
		VolumeSerialNumber:           int64(binary.LittleEndian.Uint64(buf[0:8])),
		NumberSectors:                int64(binary.LittleEndian.Uint64(buf[8:16])),
		TotalClusters:                int64(binary.LittleEndian.Uint64(buf[16:24])),
		FreeClusters:                 int64(binary.LittleEndian.Uint64(buf[24:32])),
		TotalReserved:                int64(binary.LittleEndian.Uint64(buf[32:40])),
		BytesPerSector:               binary.LittleEndian.Uint32(buf[40:44]),
		BytesPerCluster:              binary.LittleEndian.Uint32(buf[44:48]),
		BytesPerFileRecordSegment:    binary.LittleEndian.Uint32(buf[48:52]),
		ClustersPerFileRecordSegment: binary.LittleEndian.Uint32(buf[52:56]),
		MftValidDataLength:           int64(binary.LittleEndian.Uint64(buf[56:64])),
		MftStartLcn:                  int64(binary.LittleEndian.Uint64(buf[64:72])),
		Mft2StartLcn:                 int64(binary.LittleEndian.Uint64(buf[72:80])),
		MftZoneStart:                 int64(binary.LittleEndian.Uint64(buf[80:88])),
		MftZoneEnd:                   int64(binary.LittleEndian.Uint64(buf[88:96])),
	}, nil
}

func queryNtfsVolumeDataHandle(handle syscall.Handle) (NtfsVolumeDataBuffer, error) {
	var buf [96]byte
	returned, err := deviceIoControl(handle, FSCTL_GET_NTFS_VOLUME_DATA, nil, buf[:])
	if err != nil {
		return NtfsVolumeDataBuffer{}, fmt.Errorf("FSCTL_GET_NTFS_VOLUME_DATA falhou: %w", err)
	}
	return parseNtfsVolumeData(buf[:returned])
}

// QueryNTFSMinSizeBytes computes the lowest NTFS shrink floor in bytes by inspecting
// FSCTL_GET_NTFS_VOLUME_DATA and scanning FSCTL_GET_VOLUME_BITMAP in chunks for the
// highest allocated cluster.
func QueryNTFSMinSizeBytes(volumePath string) (uint64, error) {
	devPath := normalizeVolumeDevicePath(volumePath)
	handle, err := openWin32Handle(devPath, genericRead, fileShareRead|fileShareWrite, openExisting, 0)
	if err != nil {
		return 0, fmt.Errorf("falha ao abrir volume NTFS %s: %w", devPath, err)
	}
	defer func() { _ = syscall.CloseHandle(handle) }()

	data, err := queryNtfsVolumeDataHandle(handle)
	if err != nil {
		return 0, err
	}
	if data.BytesPerCluster == 0 || data.TotalClusters <= 0 {
		return 0, fmt.Errorf("metadados NTFS inválidos em %s (bytesPerCluster=%d, totalClusters=%d)", devPath, data.BytesPerCluster, data.TotalClusters)
	}

	clusterSize := uint64(data.BytesPerCluster)
	totalBytes := uint64(data.TotalClusters) * clusterSize
	var usedFallback uint64
	hasFallback := data.FreeClusters >= 0 && data.FreeClusters <= data.TotalClusters
	if hasFallback {
		usedFallback = uint64(data.TotalClusters-data.FreeClusters) * clusterSize
	}

	const chunkBytes = 1024 * 1024 // 1 MiB bitmap => 8,388,608 clusters per ioctl
	outBuf := make([]byte, 16+chunkBytes)
	var inBuf [8]byte

	var startingLCN int64
	var highestAllocated int64 = -1

	for chunk := 0; startingLCN < data.TotalClusters; chunk++ {
		binary.LittleEndian.PutUint64(inBuf[:], uint64(startingLCN))
		returned, callErr := deviceIoControl(handle, FSCTL_GET_VOLUME_BITMAP, inBuf[:], outBuf)
		if callErr != nil && callErr != winErrMoreData {
			if chunk == 0 && hasFallback {
				return usedFallback, nil
			}
			return 0, fmt.Errorf("FSCTL_GET_VOLUME_BITMAP falhou no LCN %d: %w", startingLCN, callErr)
		}
		if returned < 16 {
			if chunk == 0 && hasFallback {
				return usedFallback, nil
			}
			return 0, fmt.Errorf("resposta curta em FSCTL_GET_VOLUME_BITMAP (%d bytes)", returned)
		}

		actualStart := int64(binary.LittleEndian.Uint64(outBuf[0:8]))
		bitmapSize := int64(binary.LittleEndian.Uint64(outBuf[8:16]))
		bitmap := outBuf[16:returned]

		if highest := findHighestAllocatedCluster(actualStart, bitmapSize, data.TotalClusters, bitmap); highest > highestAllocated {
			highestAllocated = highest
		}

		if callErr == nil || len(bitmap) == 0 {
			break
		}
		nextLCN := actualStart + int64(len(bitmap))*8
		if nextLCN <= startingLCN {
			break
		}
		startingLCN = nextLCN
	}

	if highestAllocated < 0 {
		if hasFallback {
			return usedFallback, nil
		}
		return 0, nil
	}

	minBytes := (uint64(highestAllocated) + 1) * clusterSize
	if minBytes > totalBytes {
		return totalBytes, nil
	}
	return minBytes, nil
}

func findHighestAllocatedCluster(actualStart, bitmapSize, totalClusters int64, bitmap []byte) int64 {
	if len(bitmap) == 0 || bitmapSize <= 0 {
		return -1
	}
	for i := len(bitmap) - 1; i >= 0; i-- {
		b := bitmap[i]
		if b == 0 {
			continue
		}
		bitPos := bits.Len8(b) - 1
		offset := int64(i)*8 + int64(bitPos)
		if offset >= bitmapSize {
			// Mask off trailing padding bits past BitmapSize in the final byte.
			validBits := bitmapSize - int64(i)*8
			if validBits <= 0 {
				continue
			}
			mask := byte((1 << uint(validBits)) - 1)
			masked := b & mask
			if masked == 0 {
				continue
			}
			bitPos = bits.Len8(masked) - 1
			offset = int64(i)*8 + int64(bitPos)
		}
		lcn := actualStart + offset
		if lcn < totalClusters {
			return lcn
		}
	}
	return -1
}

func encodeShrinkInfo(reqType int32, flags uint64, newSectors int64) [24]byte {
	var buf [24]byte
	binary.LittleEndian.PutUint32(buf[0:4], uint32(reqType))
	binary.LittleEndian.PutUint64(buf[8:16], flags)
	binary.LittleEndian.PutUint64(buf[16:24], uint64(newSectors))
	return buf
}

func resolvePartitionVolumeAndDisk(diskNumber int, sectorSize uint64, part model.Partition) (volDevPath string, resolvedDisk int, err error) {
	resolvedDisk = diskNumber
	if sectorSize == 0 {
		sectorSize = 512
	}
	if diskNumber >= 0 {
		// Always resolve by exact (diskNumber, StartLBA, EndLBA) FIRST with bounded retries
		// so WinPE drive-letter shifts and post-move PnP re-enumeration never open the wrong volume.
		if volRoot, extErr := FindVolumeRootForExtent(diskNumber, sectorSize, part.StartLBA, part.EndLBA); extErr == nil && volRoot != "" {
			volDevPath = normalizeVolumeDevicePath(volRoot)
		}
	} else {
		if part.VolumeGUID != "" {
			volDevPath = normalizeVolumeDevicePath(part.VolumeGUID)
		} else if part.DriveLetter != "" {
			letter := strings.TrimRight(strings.TrimSpace(part.DriveLetter), `\`)
			if len(letter) == 1 {
				letter += ":"
			}
			volDevPath = `\\.\` + strings.ToUpper(letter)
		}
	}

	if resolvedDisk < 0 && volDevPath != "" {
		if exts, extErr := queryVolumeDiskExtents(volDevPath); extErr == nil && len(exts) > 0 {
			resolvedDisk = int(exts[0].DiskNumber)
		}
	}

	if volDevPath == "" {
		return "", resolvedDisk, fmt.Errorf("volume Windows não encontrado para partição %s (disco %d, LBA %d..%d)", part.DisplayName(), diskNumber, part.StartLBA, part.EndLBA)
	}
	return volDevPath, resolvedDisk, nil
}

// FindVolumeRootForExtent returns the mounted volume GUID root path (with trailing backslash,
// e.g. \\?\Volume{...}\) matching the given physical disk and LBA range, retrying briefly to let
// Windows PnP / volmgr finish re-enumerating volumes after partition table updates.
func FindVolumeRootForExtent(diskNumber int, sectorSize, startLBA, endLBA uint64) (string, error) {
	if diskNumber < 0 {
		return "", fmt.Errorf("número de disco inválido: %d", diskNumber)
	}
	if endLBA < startLBA {
		return "", fmt.Errorf("intervalo LBA inválido: [%d..%d]", startLBA, endLBA)
	}
	if sectorSize == 0 {
		sectorSize = 512
	}
	pStart := startLBA * sectorSize

	const maxAttempts = 40
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if vols, err := enumerateMountedVolumes(); err == nil {
			// Only an exact start counts: right after a move, a stale neighbour may still overlap.
			if v := findVolumeStartingAt(diskNumber, pStart, vols); v != nil && v.volumeGUIDPath != "" {
				return v.volumeGUIDPath, nil
			}
		}
		if attempt < maxAttempts-1 {
			time.Sleep(250 * time.Millisecond)
		}
	}
	return "", fmt.Errorf("nenhum volume montado encontrado no disco %d em LBA %d..%d", diskNumber, startLBA, endLBA)
}

// FindDiskByIdentity locates a physical disk matching immutable identity fields
// (TableType, SizeBytes, LogicalSectorSize, and DiskGUID or MBRSignature), ignoring DiskNumber.
func FindDiskByIdentity(expected model.Disk) (int, model.Disk, error) {
	const maxAttempts = 10
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		disks, err := EnumerateDisks()
		if err != nil {
			lastErr = err
		} else {
			for _, d := range disks {
				if expected.TableType != "" && expected.TableType != model.TableUnknown && d.TableType != expected.TableType {
					continue
				}
				if expected.SizeBytes > 0 && d.SizeBytes != expected.SizeBytes {
					continue
				}
				if expected.LogicalSectorSize > 0 && d.LogicalSectorSize != expected.LogicalSectorSize {
					continue
				}
				switch expected.TableType {
				case model.TableGPT:
					if expected.DiskGUID != "" && !strings.EqualFold(d.DiskGUID, expected.DiskGUID) {
						continue
					}
				case model.TableMBR:
					if expected.MBRSignature != 0 && d.MBRSignature != expected.MBRSignature {
						continue
					}
				}
				return d.DiskNumber, d, nil
			}
			lastErr = fmt.Errorf("nenhum disco físico corresponde à identidade esperada (tabela=%s, tamanho=%d, guid=%s, mbr=0x%08X)",
				expected.TableType, expected.SizeBytes, expected.DiskGUID, expected.MBRSignature)
		}
		if attempt < maxAttempts-1 {
			time.Sleep(1 * time.Second)
		}
	}
	return -1, model.Disk{}, lastErr
}

// EnsureVolumeDriveLetter returns an existing drive letter (e.g. "E:") for volGUIDRoot
// (formatted with trailing backslash, e.g. \\?\Volume{...}\), or temporarily mounts it on
// an unused drive letter (W..M) and returns a cleanup function that removes the temporary mount point.
func EnsureVolumeDriveLetter(volGUIDRoot string) (string, func(), error) {
	noop := func() {}
	root := strings.TrimSpace(volGUIDRoot)
	if root == "" {
		return "", noop, errors.New("VolumeGUID vazio")
	}
	if !strings.HasSuffix(root, `\`) {
		root += `\`
	}
	if existing := getVolumeDriveLetter(root); existing != "" {
		return strings.ToUpper(strings.TrimRight(existing, `\`)), noop, nil
	}

	mask, _, _ := procGetLogicalDrives.Call()
	used := uint32(mask)
	for ch := byte('W'); ch >= 'M'; ch-- {
		bit := uint32(1) << uint(ch-'A')
		if used&bit != 0 {
			continue
		}
		mountPoint := fmt.Sprintf(`%c:\`, ch)
		mpPtr, err := syscall.UTF16PtrFromString(mountPoint)
		if err != nil {
			continue
		}
		volPtr, err := syscall.UTF16PtrFromString(root)
		if err != nil {
			return "", noop, err
		}
		r1, _, _ := procSetVolumeMountPointW.Call(uintptr(unsafe.Pointer(mpPtr)), uintptr(unsafe.Pointer(volPtr)))
		if r1 != 0 {
			letter := fmt.Sprintf("%c:", ch)
			cleanup := func() {
				if delPtr, dErr := syscall.UTF16PtrFromString(mountPoint); dErr == nil {
					_, _, _ = procDeleteVolumeMountPointW.Call(uintptr(unsafe.Pointer(delPtr)))
				}
			}
			return letter, cleanup, nil
		}
	}
	return "", noop, fmt.Errorf("não foi possível atribuir letra temporária ao volume %s", root)
}

// ShrinkFilesystem shrinks NTFS volumes via 2-phase FSCTL_SHRINK_VOLUME (ext2/3/4 is refused).
func ShrinkFilesystem(part model.Partition, newSizeBytes uint64) error {
	return shrinkFilesystem(-1, 512, part, newSizeBytes)
}

func shrinkFilesystem(diskNumber int, sectorSize uint64, part model.Partition, newSizeBytes uint64) error {
	switch part.Filesystem {
	case model.FSNTFS:
		volPath, _, err := resolvePartitionVolumeAndDisk(diskNumber, sectorSize, part)
		if err != nil {
			return err
		}
		handle, err := openWin32Handle(volPath, genericRead|genericWrite, fileShareRead|fileShareWrite, openExisting, 0)
		if err != nil {
			return fmt.Errorf("falha ao abrir volume NTFS %s para redução: %w", volPath, err)
		}
		defer func() { _ = syscall.CloseHandle(handle) }()

		data, err := queryNtfsVolumeDataHandle(handle)
		if err != nil {
			return err
		}
		bytesPerSector := uint64(data.BytesPerSector)
		if bytesPerSector == 0 {
			bytesPerSector = 512
		}
		newSectors := newSizeBytes / bytesPerSector
		if newSectors == 0 || newSectors > math.MaxInt64 {
			return fmt.Errorf("novo tamanho NTFS inválido (%d bytes)", newSizeBytes)
		}

		// Phase 1: reserve everything past the target (fails if clusters are in use there; files are not relocated).
		prepareIn := encodeShrinkInfo(ShrinkPrepare, 0, int64(newSectors))
		if _, err := deviceIoControl(handle, FSCTL_SHRINK_VOLUME, prepareIn[:], nil); err != nil {
			return fmt.Errorf("FSCTL_SHRINK_VOLUME (Prepare) falhou em %s: %w", volPath, err)
		}

		// Phase 2: commit shrink (NewNumberOfSectors must be 0); abort on failure.
		commitIn := encodeShrinkInfo(ShrinkCommit, 0, 0)
		if _, err := deviceIoControl(handle, FSCTL_SHRINK_VOLUME, commitIn[:], nil); err != nil {
			abortIn := encodeShrinkInfo(ShrinkAbort, 0, 0)
			if _, abortErr := deviceIoControl(handle, FSCTL_SHRINK_VOLUME, abortIn[:], nil); abortErr != nil {
				return errors.Join(
					fmt.Errorf("FSCTL_SHRINK_VOLUME (Commit) falhou em %s: %w", volPath, err),
					fmt.Errorf("FSCTL_SHRINK_VOLUME (Abort) também falhou em %s: %w", volPath, abortErr),
				)
			}
			return fmt.Errorf("FSCTL_SHRINK_VOLUME (Commit) falhou em %s (redução abortada): %w", volPath, err)
		}
		return nil

	case model.FSExt2, model.FSExt3, model.FSExt4:
		// O Windows não consegue reduzir ext2/3/4 com segurança (o antigo
		// caminho via WSL2 não funciona no disco onde o próprio Windows roda).
		return fmt.Errorf("a partição Linux %s (%s) não pode ser reduzida a partir do Windows; reduza-a pelo próprio Linux (ex.: GParted Live) e depois use o espaço livre aqui", part.DisplayName(), part.Filesystem)

	default:
		return fmt.Errorf("redução de sistema de arquivos %q não suportada online", part.Filesystem)
	}
}

// ExtendFilesystem extends NTFS volumes via FSCTL_EXTEND_VOLUME; ext2/3/4 grows the partition only.
func ExtendFilesystem(part model.Partition, newSizeBytes uint64) error {
	return extendFilesystem(-1, 512, part, newSizeBytes)
}

func extendFilesystem(diskNumber int, sectorSize uint64, part model.Partition, newSizeBytes uint64) error {
	switch part.Filesystem {
	case model.FSNTFS:
		volPath, _, err := resolvePartitionVolumeAndDisk(diskNumber, sectorSize, part)
		if err != nil {
			return err
		}
		handle, err := openWin32Handle(volPath, genericRead|genericWrite, fileShareRead|fileShareWrite, openExisting, 0)
		if err != nil {
			return fmt.Errorf("falha ao abrir volume NTFS %s para expansão: %w", volPath, err)
		}
		defer func() { _ = syscall.CloseHandle(handle) }()

		data, err := queryNtfsVolumeDataHandle(handle)
		if err != nil {
			return err
		}
		bytesPerSector := uint64(data.BytesPerSector)
		if bytesPerSector == 0 {
			bytesPerSector = 512
		}
		newSectors := newSizeBytes / bytesPerSector
		if newSectors == 0 || newSectors > math.MaxInt64 {
			return fmt.Errorf("novo tamanho NTFS inválido (%d bytes)", newSizeBytes)
		}

		var inBuf [8]byte
		binary.LittleEndian.PutUint64(inBuf[:], newSectors)
		if _, err := deviceIoControl(handle, FSCTL_EXTEND_VOLUME, inBuf[:], nil); err != nil {
			return fmt.Errorf("FSCTL_EXTEND_VOLUME falhou em %s: %w", volPath, err)
		}
		return nil

	case model.FSExt2, model.FSExt3, model.FSExt4, model.FSBtrfs, model.FSXFS, model.FSLinuxSwap, model.FSUnknown, model.FSUnallocated:
		// Só a entrada da tabela cresce. Um ext4 menor que a partição é
		// perfeitamente válido; o Linux ocupa o espaço novo depois com
		// "sudo resize2fs /dev/<partição>" (crescimento online, sem WSL2).
		return nil

	default:
		return fmt.Errorf("expansão de sistema de arquivos %q não suportada online", part.Filesystem)
	}
}
