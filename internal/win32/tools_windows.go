//go:build windows

package win32

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

const (
	IOCTL_DISK_GET_DISK_ATTRIBUTES uint32 = 0x000700F0 // CTL_CODE(0x07, 0x003C, 0, 0)
	IOCTL_DISK_SET_DISK_ATTRIBUTES uint32 = 0x0007C0F4 // CTL_CODE(0x07, 0x003D, 0, 3)

	diskAttributeOffline  = 1
	diskAttributeReadOnly = 2
)

var procSetVolumeLabelW = modKernel32.NewProc("SetVolumeLabelW")

// RunHidden runs a Windows tool from System32 without flashing a console window.
func RunHidden(ctx context.Context, tool string, args ...string) (string, error) {
	path := filepath.Join(os.Getenv("SystemRoot"), "System32", tool)
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// setDiskAttributes changes whether Windows uses the disk, until the next restart.
func (d *PhysicalDiskDevice) setDiskAttributes(value, mask uint64) error {
	var in [40]byte // SET_DISK_ATTRIBUTES, not persistent
	binary.LittleEndian.PutUint32(in[0:], 40)
	binary.LittleEndian.PutUint64(in[8:], value)
	binary.LittleEndian.PutUint64(in[16:], mask)
	if _, err := deviceIoControl(d.handle, IOCTL_DISK_SET_DISK_ATTRIBUTES, in[:], nil); err != nil {
		return fmt.Errorf("IOCTL_DISK_SET_DISK_ATTRIBUTES: %w", err)
	}
	return nil
}

// BringOnline makes sure that the disk is in use by Windows and writable.
func BringOnline(dev engine.BlockDevice) error {
	d, ok := dev.(*PhysicalDiskDevice)
	if !ok {
		return nil
	}
	var out [16]byte // GET_DISK_ATTRIBUTES
	if _, err := deviceIoControl(d.handle, IOCTL_DISK_GET_DISK_ATTRIBUTES, nil, out[:]); err != nil {
		return nil // not every driver has them; the disk is then always online
	}
	if binary.LittleEndian.Uint64(out[8:])&(diskAttributeOffline|diskAttributeReadOnly) == 0 {
		return nil
	}
	return d.setDiskAttributes(0, diskAttributeOffline|diskAttributeReadOnly)
}

// TakeOffline makes Windows let go of the disk, which can then only be used raw.
func TakeOffline(dev engine.BlockDevice) error {
	if d, ok := dev.(*PhysicalDiskDevice); ok {
		return d.setDiskAttributes(diskAttributeOffline, diskAttributeOffline)
	}
	return nil
}

// VolumeLetters returns the drive letter of each volume of the disk, by the byte where it starts.
func VolumeLetters(diskNumber int) map[uint64]string {
	out := map[uint64]string{}
	vols, err := enumerateMountedVolumes()
	if err != nil {
		return out
	}
	for _, v := range vols {
		for _, ext := range v.extents {
			if start, _, ok := extentRange(ext); ok && int(ext.DiskNumber) == diskNumber {
				out[start] = v.driveLetter
			}
		}
	}
	return out
}

// RestoreLetters gives volumes that were re-added by Windows their former letters.
func RestoreLetters(diskNumber int, letters map[uint64]string) { restoreLetters(diskNumber, letters) }

// FreeDriveLetters lists the letters nothing is using.
func FreeDriveLetters() []string {
	mask, _, _ := procGetLogicalDrives.Call()
	var out []string
	for c := byte('D'); c <= 'Z'; c++ {
		if uint32(mask)&(1<<(c-'A')) == 0 {
			out = append(out, string(c)+":")
		}
	}
	return out
}

// SetDriveLetter replaces the letter of a partition; "" leaves it without one.
func SetDriveLetter(diskNumber int, sector uint64, p model.Partition, letter string) error {
	root, err := FindVolumeRootForExtent(diskNumber, sector, p.StartLBA, p.EndLBA)
	if err != nil {
		return err
	}
	old := getVolumeDriveLetter(root)
	if strings.EqualFold(old, letter) {
		return nil
	}
	if letter != "" {
		free := false
		for _, l := range FreeDriveLetters() {
			free = free || l == letter
		}
		if !free {
			return fmt.Errorf("a letra %s já está em uso", letter)
		}
	}
	if old != "" {
		removeDriveLetter(old)
	}
	if letter != "" {
		setDriveLetter(letter, root)
	}
	if got := getVolumeDriveLetter(root); !strings.EqualFold(got, letter) {
		if old != "" && got == "" {
			setDriveLetter(old, root)
		}
		return fmt.Errorf("o Windows não aceitou a letra %q para esta partição", letter)
	}
	return nil
}

// SetVolumeLabel renames the volume of a partition.
func SetVolumeLabel(diskNumber int, sector uint64, p model.Partition, label string) error {
	root, err := FindVolumeRootForExtent(diskNumber, sector, p.StartLBA, p.EndLBA)
	if err != nil {
		return err
	}
	r, err := syscall.UTF16PtrFromString(ensureTrailingBackslash(root))
	if err != nil {
		return err
	}
	l, err := syscall.UTF16PtrFromString(label)
	if err != nil {
		return err
	}
	if ok, _, err := procSetVolumeLabelW.Call(uintptr(unsafe.Pointer(r)), uintptr(unsafe.Pointer(l))); ok == 0 {
		return fmt.Errorf("o Windows não aceitou o nome %q: %w", label, err)
	}
	return nil
}

// The messages of fmifs.dll that matter here.
const (
	fmProgress     = 0x00
	fmIncompatible = 0x03
	fmDenied       = 0x06
	fmProtected    = 0x07
	fmInUse        = 0x08
	fmDone         = 0x0B
	fmBadLabel     = 0x0C
	fmTooSmall     = 0x12
	fmTooBig       = 0x13
)

var (
	formatMu       sync.Mutex
	formatProgress func(percent int)
	formatCodes    []uint32 // what was reported, except for progress
	formatDone     bool
	formatCallback = sync.OnceValue(func() uintptr {
		return syscall.NewCallback(func(command, _ uint32, data unsafe.Pointer) uintptr {
			switch {
			case command != fmProgress:
				formatCodes = append(formatCodes, command)
				if command == fmDone {
					formatDone = data != nil && *(*byte)(data) != 0
				}
			case formatProgress != nil && data != nil:
				formatProgress(int(*(*uint32)(data)))
			}
			return 1
		})
	})
)

// formatVolume runs the formatter of Windows once. The codes explain a failure.
func formatVolume(root, fs, label string, quick bool, progress func(percent int)) (bool, []uint32, error) {
	formatEx := syscall.NewLazyDLL(filepath.Join(os.Getenv("SystemRoot"), "System32", "fmifs.dll")).NewProc("FormatEx")
	if err := formatEx.Find(); err != nil {
		return false, nil, err
	}
	var args [3]*uint16
	for i, a := range []string{root, fs, label} {
		p, err := syscall.UTF16PtrFromString(a)
		if err != nil {
			return false, nil, err
		}
		args[i] = p
	}
	fast := uintptr(0)
	if quick {
		fast = 1
	}
	formatMu.Lock()
	defer formatMu.Unlock()
	formatProgress, formatCodes, formatDone = progress, nil, false
	const fixedMedia = 12
	_, _, _ = formatEx.Call(uintptr(unsafe.Pointer(args[0])), fixedMedia, uintptr(unsafe.Pointer(args[1])), uintptr(unsafe.Pointer(args[2])), fast, 0, formatCallback())
	return formatDone, formatCodes, nil
}

func formatFailure(fs string, codes []uint32) error {
	for _, c := range codes {
		switch c {
		case fmDenied, fmProtected:
			return errors.New("o disco está protegido contra gravação ou falta permissão")
		case fmInUse:
			return errors.New("a partição está em uso por outro programa")
		case fmBadLabel:
			return errors.New("o nome escolhido não é aceito nesse formato")
		case fmIncompatible, fmTooSmall, fmTooBig:
			return errors.New("este tamanho não é aceito para esse formato (o FAT32 do Windows vai só até 32 GB)")
		}
	}
	return fmt.Errorf("o Windows não conseguiu formatar em %s", fs)
}

// FormatPartition formats the volume of a partition, erasing what is on it.
func FormatPartition(diskNumber int, sector uint64, p model.Partition, fs model.FilesystemType, label string, quick bool, progress func(percent int)) error {
	name := map[model.FilesystemType]string{model.FSNTFS: "NTFS", model.FSFAT32: "FAT32", model.FSExFAT: "EXFAT"}[fs]
	if name == "" {
		return fmt.Errorf("este programa não formata em %s", fs)
	}
	root, err := FindVolumeRootForExtent(diskNumber, sector, p.StartLBA, p.EndLBA)
	if err != nil {
		return err
	}
	// Stop here, with everything intact, if some program is using the volume.
	unlock, err := lockAndDismountDiskVolumes(diskNumber, sector, p.StartLBA, p.EndLBA)
	if err != nil {
		return fmt.Errorf("feche os programas e janelas que usam %s e tente de novo: %w", p.DisplayName(), err)
	}
	if err := unlock(); err != nil {
		return err
	}

	forms := []string{strings.TrimSuffix(root, `\`), ensureTrailingBackslash(root)}
	if letter := getVolumeDriveLetter(root); letter != "" {
		forms = append([]string{letter + `\`}, forms...)
	}
	var codes []uint32
	for attempt := range 4 {
		if attempt > 0 {
			time.Sleep(time.Second) // a volume just created may still be settling
		}
		done := false
		if done, codes, err = formatVolume(forms[attempt%len(forms)], name, label, quick, progress); done || err != nil {
			return err
		}
	}
	return formatFailure(name, codes)
}

// EnableBackupPrivileges lets the program read folders that are closed even to administrators.
func EnableBackupPrivileges() { enableBackupPrivileges() }

// ShowInExplorer opens the folder that holds path with path selected.
func ShowInExplorer(path string) error {
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "explorer.exe"))
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer.exe /select,"` + strings.ReplaceAll(path, `"`, "") + `"`}
	return cmd.Start()
}

// ConvertRunningDiskToGPT runs Microsoft's own converter, the only one that also prepares the
// boot files for UEFI. With check it only validates.
func ConvertRunningDiskToGPT(ctx context.Context, diskNumber int, check bool) error {
	action := "/convert"
	if check {
		action = "/validate"
	}
	out, err := RunHidden(ctx, "mbr2gpt.exe", action, fmt.Sprintf("/disk:%d", diskNumber), "/allowFullOS")
	if err != nil {
		var lines []string
		for _, l := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				lines = append(lines, l)
			}
		}
		if len(lines) > 3 {
			lines = lines[len(lines)-3:]
		}
		return fmt.Errorf("a ferramenta de conversão do Windows (mbr2gpt) recusou este disco: %s", strings.Join(lines, " / "))
	}
	return nil
}

// ProtectedDir returns a folder only administrators can write to, so that nobody else can swap
// what is about to run from it.
func ProtectedDir(name string) (string, error) {
	dir := filepath.Join(os.Getenv("ProgramFiles"), "Partition Manual", name)
	return dir, os.MkdirAll(dir, 0o700)
}

// StartInstaller runs the downloaded installer on its own; it replaces this program.
func StartInstaller(path string) error {
	return exec.Command(path, "/SILENT", "/NORESTART").Start()
}
