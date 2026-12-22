//go:build windows

package win32

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/ntfsmove"
)

const (
	FSCTL_GET_NTFS_FILE_RECORD   uint32 = 0x00090068 // CTL_CODE(0x09, 26, 0, 0)
	FSCTL_GET_RETRIEVAL_POINTERS uint32 = 0x00090073 // CTL_CODE(0x09, 28, 3, 0)
	FSCTL_MOVE_FILE              uint32 = 0x00090074 // CTL_CODE(0x09, 29, 0, 0)

	fileReadAttributes       uint32 = 0x00000080
	synchronizeAccess        uint32 = 0x00100000
	fileFlagBackupSemantics  uint32 = 0x02000000
	fileFlagOpenReparsePoint uint32 = 0x00200000
	volumeNameNone           uint32 = 4

	winErrHandleEOF syscall.Errno = 38
)

var (
	procOpenFileById              = modKernel32.NewProc("OpenFileById")
	procGetFinalPathNameByHandleW = modKernel32.NewProc("GetFinalPathNameByHandleW")
	procLookupPrivilegeValueW     = modAdvapi32.NewProc("LookupPrivilegeValueW")
	procAdjustTokenPrivileges     = modAdvapi32.NewProc("AdjustTokenPrivileges")
)

// ntfsStreamTypes are the stream suffixes accepted when opening an attribute by name.
var ntfsStreamTypes = map[uint32]string{
	0x20:  "$ATTRIBUTE_LIST",
	0x50:  "$SECURITY_DESCRIPTOR",
	0x80:  "$DATA",
	0xA0:  "$INDEX_ALLOCATION",
	0xB0:  "$BITMAP",
	0xC0:  "$REPARSE_POINT",
	0xE0:  "$EA",
	0x100: "$LOGGED_UTILITY_STREAM",
}

// ntfsVolume implements ntfsmove.Volume on an open volume handle.
type ntfsVolume struct {
	handle  syscall.Handle
	devPath string // \\?\Volume{...} without trailing backslash
	data    NtfsVolumeDataBuffer
	record  []byte
}

func newNtfsVolume(handle syscall.Handle, devPath string) (*ntfsVolume, error) {
	data, err := queryNtfsVolumeDataHandle(handle)
	if err != nil {
		return nil, err
	}
	if data.BytesPerCluster == 0 || data.BytesPerFileRecordSegment == 0 || data.TotalClusters <= 0 {
		return nil, fmt.Errorf("metadados NTFS inválidos em %s", devPath)
	}
	return &ntfsVolume{
		handle:  handle,
		devPath: normalizeVolumeDevicePath(devPath),
		data:    data,
		record:  make([]byte, 12+int(data.BytesPerFileRecordSegment)+4),
	}, nil
}

func (v *ntfsVolume) RecordCount() (uint64, error) {
	data, err := queryNtfsVolumeDataHandle(v.handle)
	if err != nil {
		return 0, err
	}
	return uint64(data.MftValidDataLength) / uint64(data.BytesPerFileRecordSegment), nil
}

func (v *ntfsVolume) ReadRecord(n uint64) (uint64, []byte, error) {
	var in [8]byte
	binary.LittleEndian.PutUint64(in[:], n)
	returned, err := deviceIoControl(v.handle, FSCTL_GET_NTFS_FILE_RECORD, in[:], v.record)
	if err != nil {
		return 0, nil, err
	}
	if returned < 12 {
		return 0, nil, errors.New("resposta curta em FSCTL_GET_NTFS_FILE_RECORD")
	}
	number := binary.LittleEndian.Uint64(v.record) & (1<<48 - 1)
	size := int(binary.LittleEndian.Uint32(v.record[8:]))
	return number, v.record[12:min(12+size, len(v.record))], nil
}

func (v *ntfsVolume) Bitmap() ([]byte, error) {
	out := make([]byte, 16+(v.data.TotalClusters+7)/8+8)
	var in [8]byte
	returned, err := deviceIoControl(v.handle, FSCTL_GET_VOLUME_BITMAP, in[:], out)
	if err != nil {
		return nil, fmt.Errorf("FSCTL_GET_VOLUME_BITMAP falhou: %w", err)
	}
	if returned < 16 {
		return nil, errors.New("resposta curta em FSCTL_GET_VOLUME_BITMAP")
	}
	return out[16:returned], nil
}

func (v *ntfsVolume) Open(o ntfsmove.Owner, path string) (ntfsmove.File, error) {
	const access = fileReadAttributes | synchronizeAccess
	const flags = fileFlagBackupSemantics | fileFlagOpenReparsePoint
	isDefault := (o.Type == ntfsmove.AttrData && o.Name == "") || (o.Type == ntfsmove.AttrIndexAllocation && o.Name == "$I30")

	byID, idErr := openFileByID(v.handle, o.Record|uint64(o.Seq)<<48, access, flags)
	if idErr == nil {
		if isDefault {
			return &ntfsFile{vol: v.handle, handle: byID}, nil
		}
		if p := finalPath(byID); p != "" {
			path = p
		}
		_ = syscall.CloseHandle(byID)
	}
	typeName := ntfsStreamTypes[o.Type]
	if typeName == "" || !strings.HasPrefix(path, `\`) {
		if idErr != nil {
			return nil, idErr
		}
		return nil, fmt.Errorf("tipo de atributo NTFS 0x%X não suportado", o.Type)
	}
	full := v.devPath + path
	if !isDefault {
		full += ":" + o.Name + ":" + typeName
	}
	h, err := openWin32Handle(full, access, fileShareRead|fileShareWrite|fileShareDelete, openExisting, flags)
	if err != nil {
		return nil, err
	}
	return &ntfsFile{vol: v.handle, handle: h}, nil
}

type ntfsFile struct {
	vol, handle syscall.Handle
}

func (f *ntfsFile) Close() error { return syscall.CloseHandle(f.handle) }

func (f *ntfsFile) Extents() ([]ntfsmove.Extent, error) {
	var out []ntfsmove.Extent
	buf := make([]byte, 64*1024)
	var in [8]byte
	var vcn int64
	for {
		binary.LittleEndian.PutUint64(in[:], uint64(vcn))
		returned, err := deviceIoControl(f.handle, FSCTL_GET_RETRIEVAL_POINTERS, in[:], buf)
		if err == winErrHandleEOF {
			return out, nil // fits in the MFT, or shrank meanwhile
		}
		if err != nil && err != winErrMoreData {
			return nil, err
		}
		if returned < 16 {
			return out, nil
		}
		count := int(binary.LittleEndian.Uint32(buf))
		cur := int64(binary.LittleEndian.Uint64(buf[8:]))
		for i := 0; i < count && 16+(i+1)*16 <= int(returned); i++ {
			next := int64(binary.LittleEndian.Uint64(buf[16+i*16:]))
			lcn := int64(binary.LittleEndian.Uint64(buf[24+i*16:]))
			if lcn >= 0 && next > cur {
				out = append(out, ntfsmove.Extent{VCN: cur, LCN: lcn, Count: next - cur})
			}
			cur = next
		}
		if err == nil || cur <= vcn {
			return out, nil
		}
		vcn = cur
	}
}

func (f *ntfsFile) Move(vcn, lcn, count int64) error {
	// MOVE_FILE_DATA: handle, starting VCN, target LCN, cluster count (same offsets on 386 and amd64).
	var in [32]byte
	binary.LittleEndian.PutUint64(in[0:], uint64(f.handle))
	binary.LittleEndian.PutUint64(in[8:], uint64(vcn))
	binary.LittleEndian.PutUint64(in[16:], uint64(lcn))
	binary.LittleEndian.PutUint32(in[24:], uint32(count))
	_, err := deviceIoControl(f.vol, FSCTL_MOVE_FILE, in[:], nil)
	return err
}

func openFileByID(volume syscall.Handle, id uint64, access, flags uint32) (syscall.Handle, error) {
	var desc struct {
		size uint32
		kind uint32
		id   uint64
		_    uint64
	}
	desc.size = uint32(unsafe.Sizeof(desc))
	desc.id = id
	r1, _, err := procOpenFileById.Call(
		uintptr(volume),
		uintptr(unsafe.Pointer(&desc)),
		uintptr(access),
		uintptr(fileShareRead|fileShareWrite|fileShareDelete),
		0,
		uintptr(flags),
	)
	if h := syscall.Handle(r1); h != syscall.InvalidHandle && h != 0 {
		return h, nil
	}
	return syscall.InvalidHandle, err
}

// finalPath returns the path of an open file relative to its volume root.
func finalPath(h syscall.Handle) string {
	buf := make([]uint16, 33000)
	r1, _, _ := procGetFinalPathNameByHandleW.Call(
		uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(volumeNameNone))
	if r1 == 0 || int(r1) >= len(buf) {
		return ""
	}
	return syscall.UTF16ToString(buf[:r1])
}

// enableBackupPrivileges lets the process open protected system files for relocation.
func enableBackupPrivileges() {
	var token syscall.Token
	proc, err := syscall.GetCurrentProcess()
	if err != nil {
		return
	}
	if syscall.OpenProcessToken(proc, 0x20|0x08, &token) != nil { // TOKEN_ADJUST_PRIVILEGES | TOKEN_QUERY
		return
	}
	defer func() { _ = token.Close() }()
	for _, name := range []string{"SeBackupPrivilege", "SeRestorePrivilege", "SeManageVolumePrivilege"} {
		p, err := syscall.UTF16PtrFromString(name)
		if err != nil {
			continue
		}
		var priv struct {
			count uint32
			luid  [2]uint32
			attrs uint32
		}
		if r1, _, _ := procLookupPrivilegeValueW.Call(0, uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&priv.luid))); r1 == 0 {
			continue
		}
		priv.count, priv.attrs = 1, 2 // SE_PRIVILEGE_ENABLED
		_, _, _ = procAdjustTokenPrivileges.Call(uintptr(token), 0, uintptr(unsafe.Pointer(&priv)), 0, 0, 0)
	}
}

// shrinkLimitCluster returns the first cluster that must be empty for the volume to be cut to
// newSizeBytes. One cluster is left out because the last sector holds the backup boot sector.
func shrinkLimitCluster(data NtfsVolumeDataBuffer, newSizeBytes uint64) int64 {
	return int64(newSizeBytes/uint64(data.BytesPerCluster)) - 1
}

// lockedByWindows reports whether path is one of the files a running Windows never lets go of.
func lockedByWindows(path string) bool {
	switch strings.ToLower(path) {
	case `\pagefile.sys`, `\swapfile.sys`, `\hiberfil.sys`:
		return true
	}
	return false
}

// isShadowCopy reports whether path is the storage of a restore point (volume shadow copy).
func isShadowCopy(path string) bool {
	return strings.Contains(strings.ToLower(path), "{3808876b-c176-4e48-b7ae-04046e6cc752}")
}

// explainBlocked turns a relocation failure into something the person can act on.
func explainBlocked(err error) error {
	var blocked *ntfsmove.BlockedError
	if !errors.As(err, &blocked) {
		return err
	}
	var hints []string
	locked, shadows := false, false
	for _, it := range blocked.Items {
		locked = locked || lockedByWindows(it.Path)
		shadows = shadows || isShadowCopy(it.Path)
	}
	if locked {
		hints = append(hints, "o arquivo de paginação ou de hibernação só sai do lugar com o Windows desligado: use o Modo Pré-OS")
	}
	if shadows {
		hints = append(hints, "há pontos de restauração no caminho: apague-os em Proteção do Sistema > Configurar > Excluir e tente de novo")
	}
	if len(hints) == 0 {
		hints = append(hints, "feche os programas abertos e tente de novo, ou use o Modo Pré-OS")
	}
	return fmt.Errorf("%w. %s. Nada foi cortado e nenhum arquivo foi perdido", err, strings.Join(hints, "; "))
}

// OnlineShrinkObstacles looks at the volume of part and reports what would stop it from being
// shrunk to newSizeBytes with Windows running.
func OnlineShrinkObstacles(ctx context.Context, diskNumber int, sectorSize uint64, part model.Partition, newSizeBytes uint64) (model.ShrinkObstacles, error) {
	var out model.ShrinkObstacles
	if part.Filesystem != model.FSNTFS {
		return out, nil
	}
	volPath, _, err := resolvePartitionVolumeAndDisk(diskNumber, sectorSize, part)
	if err != nil {
		return out, err
	}
	handle, err := openWin32Handle(volPath, genericRead|genericWrite, fileShareRead|fileShareWrite, openExisting, 0)
	if err != nil {
		return out, err
	}
	defer func() { _ = syscall.CloseHandle(handle) }()
	vol, err := newNtfsVolume(handle, volPath)
	if err != nil {
		return out, err
	}
	enableBackupPrivileges()
	items, err := ntfsmove.Scan(ctx, vol, shrinkLimitCluster(vol.data, newSizeBytes))
	if err != nil {
		return out, err
	}
	for _, it := range items {
		out.BytesToRelocate += uint64(it.Clusters) * uint64(vol.data.BytesPerCluster)
		switch {
		case isShadowCopy(it.Path):
			out.RestorePoints = true
		case lockedByWindows(it.Path):
			// A leftover from another installation opens normally; one in use does not.
			if f, err := vol.Open(it.Owner, it.Path); err == nil {
				_ = f.Close()
				if !strings.EqualFold(it.Path, `\hiberfil.sys`) {
					continue
				}
			}
			out.LockedFiles = append(out.LockedFiles, strings.TrimPrefix(it.Path, `\`))
		}
	}
	return out, nil
}

// shrinkNTFS cuts the filesystem to newSectors after moving whatever lives past that point.
func shrinkNTFS(ctx context.Context, handle syscall.Handle, volPath string, newSizeBytes, newSectors uint64, progress func(done, total uint64)) error {
	vol, err := newNtfsVolume(handle, volPath)
	if err != nil {
		return err
	}
	enableBackupPrivileges()
	limit := shrinkLimitCluster(vol.data, newSizeBytes)
	if limit <= 0 {
		return fmt.Errorf("novo tamanho NTFS inválido (%d bytes)", newSizeBytes)
	}

	// Phase 1: from here on NTFS allocates nothing past the new end.
	prepareIn := encodeShrinkInfo(ShrinkPrepare, 0, int64(newSectors))
	if _, err := deviceIoControl(handle, FSCTL_SHRINK_VOLUME, prepareIn[:], nil); err != nil {
		return fmt.Errorf("FSCTL_SHRINK_VOLUME (Prepare) falhou em %s: %w", volPath, err)
	}
	abort := func(cause error) error {
		abortIn := encodeShrinkInfo(ShrinkAbort, 0, 0)
		if _, err := deviceIoControl(handle, FSCTL_SHRINK_VOLUME, abortIn[:], nil); err != nil {
			return errors.Join(cause, fmt.Errorf("FSCTL_SHRINK_VOLUME (Abort) também falhou em %s: %w", volPath, err))
		}
		return cause
	}

	// Phase 2: bring the files over.
	cluster := uint64(vol.data.BytesPerCluster)
	if err := ntfsmove.Relocate(ctx, vol, limit, func(done, total int64) {
		if progress != nil {
			progress(uint64(done)*cluster, uint64(total)*cluster)
		}
	}); err != nil {
		return abort(explainBlocked(err))
	}

	// Phase 3: commit (NewNumberOfSectors must be 0).
	commitIn := encodeShrinkInfo(ShrinkCommit, 0, 0)
	if _, err := deviceIoControl(handle, FSCTL_SHRINK_VOLUME, commitIn[:], nil); err != nil {
		return abort(fmt.Errorf("FSCTL_SHRINK_VOLUME (Commit) falhou em %s (redução abortada): %w", volPath, err))
	}
	return nil
}
