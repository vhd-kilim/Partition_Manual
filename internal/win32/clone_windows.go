//go:build windows

package win32

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/vhd-kilim/Partition_Manual/internal/disktools"
	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// volumeReader reads a volume or a snapshot of one.
type volumeReader struct {
	mu     sync.Mutex
	handle syscall.Handle
}

func openVolumeReader(path string) (*volumeReader, error) {
	h, err := openWin32Handle(path, genericRead, fileShareRead|fileShareWrite|fileShareDelete, openExisting, 0)
	if err != nil {
		return nil, fmt.Errorf("abrir %s: %w", path, err)
	}
	_, _ = deviceIoControl(h, FSCTL_ALLOW_EXTENDED_DASD_IO, nil, nil)
	return &volumeReader{handle: h}, nil
}

func (v *volumeReader) ReadAt(p []byte, off int64) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, err := setFilePointerEx(v.handle, off, fileBegin); err != nil {
		return 0, err
	}
	total := 0
	for total < len(p) {
		n, err := readFile(v.handle, p[total:])
		total += int(n)
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.EOF
		}
	}
	return total, nil
}

// usedRanges asks the filesystem which parts of the volume hold data.
func (v *volumeReader) usedRanges(length uint64) ([]disktools.Range, error) {
	data, err := queryNtfsVolumeDataHandle(v.handle)
	if err != nil {
		return nil, err
	}
	clusters := uint64(data.TotalClusters)
	out := make([]byte, 16+(clusters+7)/8)
	n, err := deviceIoControl(v.handle, FSCTL_GET_VOLUME_BITMAP, make([]byte, 8), out)
	if err != nil {
		return nil, fmt.Errorf("FSCTL_GET_VOLUME_BITMAP: %w", err)
	}
	if uint64(n) < 16+(clusters+7)/8 || binary.LittleEndian.Uint64(out[8:]) < clusters {
		return nil, errors.New("mapa de uso incompleto")
	}
	return disktools.UsedRanges(out[16:], clusters, uint64(data.BytesPerCluster), length), nil
}

// OpenCloneSources prepares a consistent view of the given partitions, even with Windows running
// from one of them, and returns what has to be copied. DstOff is left for the caller.
func OpenCloneSources(dev engine.BlockDevice, disk model.Disk, parts []model.Partition) (items []disktools.CopyItem, release func(), err error) {
	var closers []func()
	release = func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
		closers = nil
	}
	defer func() {
		if err != nil {
			release()
		}
	}()

	sector := disk.LogicalSectorSize
	vols, err := enumerateMountedVolumes()
	if err != nil {
		return nil, release, err
	}
	roots := map[string]string{} // partition ID → volume to be snapshotted
	var list []string
	for _, p := range parts {
		v := findVolumeStartingAt(disk.DiskNumber, p.StartLBA*sector, vols)
		if v == nil {
			continue
		}
		switch strings.ToUpper(v.filesystem) {
		case "NTFS", "REFS":
			roots[p.ID] = ensureTrailingBackslash(v.volumeGUIDPath)
			list = append(list, roots[p.ID])
		case "": // unknown to Windows, which therefore does not write to it
		default:
			unlock, lockErr := lockAndDismountDiskVolumes(disk.DiskNumber, sector, p.StartLBA, p.EndLBA)
			if lockErr == nil {
				closers = append(closers, func() { _ = unlock() })
			} else if p.OSRole != model.RoleEFI { // that one is only written by system updates
				return nil, release, fmt.Errorf("feche os programas e janelas que usam %s e tente de novo: %w", p.DisplayName(), lockErr)
			}
		}
	}
	devices := map[string]string{}
	if len(list) > 0 {
		snaps, free, snapErr := takeSnapshots(list)
		if snapErr != nil {
			return nil, release, fmt.Errorf("o Windows não conseguiu tirar uma foto do disco para copiar com ele em uso: %w", snapErr)
		}
		closers = append(closers, free)
		devices = snaps
	}

	for _, p := range parts {
		length := p.LengthSectors() * sector
		it := disktools.CopyItem{Name: p.DisplayName(), Src: dev, SrcOff: p.StartLBA * sector, Ranges: []disktools.Range{{Off: 0, Len: length}}}
		if p.IsExtended {
			continue // only its chain of tables matters; see the caller
		}
		if root, ok := roots[p.ID]; ok {
			r, openErr := openVolumeReader(devices[root])
			if openErr != nil {
				return nil, release, openErr
			}
			closers = append(closers, func() { _ = syscall.CloseHandle(r.handle) })
			it.Src, it.SrcOff = r, 0
			if ranges, rangeErr := r.usedRanges(length); rangeErr == nil {
				it.Ranges = ranges
			}
		}
		items = append(items, it)
	}
	return items, release, nil
}

// IVssBackupComponents, by position in its table of methods (vsbackup.h).
const (
	vssInitializeForBackup   = 5
	vssSetContext            = 35
	vssStartSnapshotSet      = 36
	vssAddToSnapshotSet      = 37
	vssDoSnapshotSet         = 38
	vssGetSnapshotProperties = 42

	// Without application writers, and gone by itself when the object is released.
	vssContextFileShareBackup = 0x10
)

func comInvoke(obj unsafe.Pointer, method int, args ...uintptr) error {
	vtbl := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(method)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(obj)}, args...)...)
	if int32(r) < 0 {
		return vssError(uint32(r))
	}
	return nil
}

func vssError(code uint32) error {
	switch code {
	case 0x80042316:
		return errors.New("já há outra cópia de segurança em andamento no Windows; espere ela terminar")
	case 0x8004231F:
		return errors.New("falta espaço livre na partição para a foto (deixe pelo menos 1 GB livre)")
	case 0x80042302, 0x8000FFFF:
		return fmt.Errorf("o serviço Cópias de Sombra de Volume não respondeu (0x%08X)", code)
	}
	return fmt.Errorf("erro 0x%08X do serviço Cópias de Sombra de Volume", code)
}

// guidArg passes a GUID by value the way each architecture wants it.
func guidArg(g *[16]byte) []uintptr {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		c := *g
		return []uintptr{uintptr(unsafe.Pointer(&c))}
	}
	w := (*[4]uint32)(unsafe.Pointer(g))
	return []uintptr{uintptr(w[0]), uintptr(w[1]), uintptr(w[2]), uintptr(w[3])}
}

// takeSnapshots freezes the volumes at the same instant and returns the device of each snapshot.
// They vanish when release is called or the program ends.
func takeSnapshots(volumes []string) (devices map[string]string, release func(), err error) {
	ready, done, finished := make(chan error, 1), make(chan struct{}), make(chan struct{})
	devices = map[string]string{}
	go func() {
		defer close(finished)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		ole := syscall.NewLazyDLL("ole32.dll")
		_, _, _ = ole.NewProc("CoInitializeEx").Call(0, 0)
		defer func() { _, _, _ = ole.NewProc("CoUninitialize").Call() }()

		create := syscall.NewLazyDLL("vssapi.dll").NewProc("CreateVssBackupComponentsInternal")
		if err := create.Find(); err != nil {
			ready <- err
			return
		}
		var backup unsafe.Pointer
		if r, _, _ := create.Call(uintptr(unsafe.Pointer(&backup))); int32(r) < 0 || backup == nil {
			ready <- vssError(uint32(r))
			return
		}
		defer func() { _ = comInvoke(backup, 2) }() // Release

		if err := snapshotSet(backup, volumes, devices); err != nil {
			ready <- err
			return
		}
		ready <- nil
		<-done
	}()
	if err := <-ready; err != nil {
		<-finished
		return nil, nil, err
	}
	var once sync.Once
	return devices, func() { once.Do(func() { close(done); <-finished }) }, nil
}

func snapshotSet(backup unsafe.Pointer, volumes []string, devices map[string]string) error {
	if err := comInvoke(backup, vssInitializeForBackup, 0); err != nil {
		return err
	}
	if err := comInvoke(backup, vssSetContext, vssContextFileShareBackup); err != nil {
		return err
	}
	var set [16]byte
	if err := comInvoke(backup, vssStartSnapshotSet, uintptr(unsafe.Pointer(&set))); err != nil {
		return err
	}
	ids := make([][16]byte, len(volumes))
	var anyProvider [16]byte
	for i, v := range volumes {
		name, err := syscall.UTF16PtrFromString(v)
		if err != nil {
			return err
		}
		args := append([]uintptr{uintptr(unsafe.Pointer(name))}, guidArg(&anyProvider)...)
		if err := comInvoke(backup, vssAddToSnapshotSet, append(args, uintptr(unsafe.Pointer(&ids[i])))...); err != nil {
			return err
		}
	}

	var async unsafe.Pointer // IVssAsync: Cancel, Wait, QueryStatus
	if err := comInvoke(backup, vssDoSnapshotSet, uintptr(unsafe.Pointer(&async))); err != nil {
		return err
	}
	defer func() { _ = comInvoke(async, 2) }()
	if err := comInvoke(async, 4, 0xFFFFFFFF); err != nil {
		return err
	}
	var status int32
	if err := comInvoke(async, 5, uintptr(unsafe.Pointer(&status)), 0); err != nil {
		return err
	}
	if status < 0 {
		return vssError(uint32(status))
	}

	for i, v := range volumes {
		var prop [24]uintptr // VSS_SNAPSHOT_PROP, with room to spare
		if err := comInvoke(backup, vssGetSnapshotProperties, append(guidArg(&ids[i]), uintptr(unsafe.Pointer(&prop)))...); err != nil {
			return err
		}
		// Two GUIDs and a LONG come before the name of the device.
		at := (36 + unsafe.Sizeof(uintptr(0)) - 1) / unsafe.Sizeof(uintptr(0))
		name := *(**uint16)(unsafe.Pointer(&prop[at]))
		if name == nil {
			return errors.New("o Windows não informou onde está a foto do disco")
		}
		devices[v] = syscall.UTF16ToString(unsafe.Slice(name, 260)[:strlen16(name)])
		_, _, _ = syscall.NewLazyDLL("vssapi.dll").NewProc("VssFreeSnapshotPropertiesInternal").Call(uintptr(unsafe.Pointer(&prop)))
	}
	return nil
}

func strlen16(p *uint16) int {
	n := 0
	for *(*uint16)(unsafe.Add(unsafe.Pointer(p), 2*n)) != 0 && n < 259 {
		n++
	}
	return n
}
