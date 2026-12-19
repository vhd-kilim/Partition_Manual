//go:build windows

package win32

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

var safeLinuxDevNameRe = regexp.MustCompile(`^[a-z0-9]+$`)

type lsblkOutput struct {
	BlockDevices []lsblkDevice `json:"blockdevices"`
}

type lsblkDevice struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// DetectWSLResize2FS reports whether wsl.exe, e2fsck, and resize2fs are available in WSL2.
func DetectWSLResize2FS() bool {
	if _, err := exec.LookPath("wsl.exe"); err != nil {
		return false
	}
	if err := exec.Command("wsl.exe", "--", "sh", "-c", "command -v e2fsck >/dev/null 2>&1 && command -v resize2fs >/dev/null 2>&1").Run(); err != nil {
		return false
	}
	return true
}

// ResizeExtViaWSL mounts the physical disk bare inside WSL2 and runs e2fsck + resize2fs on the target partition.
// All arguments are strictly validated integers passed directly to exec.Command without any shell invocation.
func ResizeExtViaWSL(diskNumber, partIndex int, newSizeBytes uint64) (retErr error) {
	if diskNumber < 0 {
		return fmt.Errorf("número de disco inválido para WSL: %d", diskNumber)
	}
	if partIndex < 1 {
		return fmt.Errorf("índice de partição inválido para WSL: %d", partIndex)
	}
	newSizeKiB := newSizeBytes / 1024
	if newSizeKiB < 1024 {
		return fmt.Errorf("novo tamanho ext2/3/4 muito pequeno (%d bytes; mínimo 1 MiB)", newSizeBytes)
	}
	if !DetectWSLResize2FS() {
		return errors.New("WSL2 com e2fsprogs (e2fsck e resize2fs) não está disponível neste sistema Windows; instale o WSL2 e o pacote e2fsprogs para redimensionar partições ext2/ext3/ext4")
	}

	beforeDisks, err := listWSLDisks()
	if err != nil {
		return fmt.Errorf("falha ao listar discos no WSL antes da montagem: %w", err)
	}

	physPath := `\\.\PHYSICALDRIVE` + strconv.Itoa(diskNumber)
	mountCmd := exec.Command("wsl.exe", "--mount", physPath, "--bare")
	if out, err := mountCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("falha ao montar %s no WSL2: %w (%s)", physPath, err, strings.TrimSpace(string(out)))
	}

	defer func() {
		unmountCmd := exec.Command("wsl.exe", "--unmount", physPath)
		if out, err := unmountCmd.CombinedOutput(); err != nil {
			unmountErr := fmt.Errorf("falha ao desmontar %s no WSL2: %w (%s)", physPath, err, strings.TrimSpace(string(out)))
			retErr = errors.Join(retErr, unmountErr)
		}
	}()

	return resizeMountedExt(beforeDisks, partIndex, newSizeKiB)
}

func resizeMountedExt(beforeDisks map[string]struct{}, partIndex int, newSizeKiB uint64) error {
	afterDisks, err := listWSLDisks()
	if err != nil {
		return fmt.Errorf("falha ao listar discos no WSL após montagem: %w", err)
	}

	var newDisk string
	for name := range afterDisks {
		if _, existed := beforeDisks[name]; !existed {
			if !safeLinuxDevNameRe.MatchString(name) {
				return fmt.Errorf("nome de dispositivo WSL inesperado: %q", name)
			}
			newDisk = name
			break
		}
	}
	if newDisk == "" {
		return errors.New("não foi possível identificar o novo dispositivo de bloco montado no WSL2")
	}

	partName := formatWSLPartitionName(newDisk, partIndex)
	if !safeLinuxDevNameRe.MatchString(partName) {
		return fmt.Errorf("nome de partição WSL inválido: %q", partName)
	}
	devPath := "/dev/" + partName
	sizeArg := strconv.FormatUint(newSizeKiB, 10) + "K"

	fsckCmd := exec.Command("wsl.exe", "--", "e2fsck", "-f", "-y", devPath)
	fsckOut, fsckErr := fsckCmd.CombinedOutput()
	if fsckErr != nil {
		var exitErr *exec.ExitError
		// e2fsck exit code 1 means filesystem errors were corrected and it is safe to proceed.
		if !errors.As(fsckErr, &exitErr) || exitErr.ExitCode() != 1 {
			return fmt.Errorf("e2fsck falhou em %s: %w (%s)", devPath, fsckErr, strings.TrimSpace(string(fsckOut)))
		}
	}

	resizeCmd := exec.Command("wsl.exe", "--", "resize2fs", devPath, sizeArg)
	if out, err := resizeCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("resize2fs falhou em %s para %s: %w (%s)", devPath, sizeArg, err, strings.TrimSpace(string(out)))
	}

	return nil
}

func formatWSLPartitionName(diskName string, partIndex int) string {
	idx := strconv.Itoa(partIndex)
	last := diskName[len(diskName)-1]
	if last >= '0' && last <= '9' {
		return diskName + "p" + idx
	}
	return diskName + idx
}

func listWSLDisks() (map[string]struct{}, error) {
	cmd := exec.Command("wsl.exe", "--", "lsblk", "-J", "-o", "NAME,TYPE")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	var parsed lsblkOutput
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		return nil, fmt.Errorf("saída lsblk inválida: %w", err)
	}
	disks := make(map[string]struct{}, len(parsed.BlockDevices))
	for _, dev := range parsed.BlockDevices {
		if dev.Type == "disk" && safeLinuxDevNameRe.MatchString(dev.Name) {
			disks[dev.Name] = struct{}{}
		}
	}
	return disks, nil
}
