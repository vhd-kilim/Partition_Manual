//go:build windows

package preos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

const (
	pendingFilename = "pending.json"
	resultFilename  = "result.json"
	logFilename     = "preos.log"
	stagedPlanFile  = "plan.json"
	mountDirName    = "mount"
)

var (
	modKernel32PreOS             = syscall.NewLazyDLL("kernel32.dll")
	procGetDiskFreeSpaceExWPreOS = modKernel32PreOS.NewProc("GetDiskFreeSpaceExW")
)

func systemDrive() string {
	sd := strings.TrimSpace(os.Getenv("SystemDrive"))
	if sd == "" {
		return "C:"
	}
	return strings.TrimRight(sd, `\`)
}

func windowsDir() string {
	wd := strings.TrimSpace(os.Getenv("SystemRoot"))
	if wd == "" {
		wd = strings.TrimSpace(os.Getenv("WINDIR"))
	}
	if wd == "" {
		wd = systemDrive() + `\Windows`
	}
	return strings.TrimRight(wd, `\`)
}

func stagingBaseDir() string {
	return filepath.Join(systemDrive()+`\`, DefaultStagingRelDir)
}

func queryFreeBytes(dir string) (uint64, error) {
	if !strings.HasSuffix(dir, `\`) {
		dir += `\`
	}
	p, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var freeAvail, total, freeTotal uint64
	r1, _, callErr := procGetDiskFreeSpaceExWPreOS.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&freeAvail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&freeTotal)),
	)
	if r1 == 0 {
		if callErr == nil || callErr == syscall.Errno(0) {
			return 0, fmt.Errorf("GetDiskFreeSpaceExW(%s) falhou", dir)
		}
		return 0, callErr
	}
	return freeAvail, nil
}

func runTool(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	cctx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		cctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func systemToolPath(exe string) string {
	p := filepath.Join(windowsDir(), "System32", exe)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return exe
}

func findWinREAndSDI() (winrePath, bootSDIPath string) {
	reagentc := systemToolPath("reagentc.exe")
	if out, err := runTool(context.Background(), 15*time.Second, reagentc, "/info"); err == nil {
		if loc := ParseReagentcLocation(out); loc != "" {
			candidate := loc + `\Winre.wim`
			if _, statErr := os.Stat(candidate); statErr == nil {
				winrePath = candidate
				sdi := loc + `\boot.sdi`
				if _, sErr := os.Stat(sdi); sErr == nil {
					bootSDIPath = sdi
				}
			}
		}
	}

	if winrePath == "" {
		candidates := []string{
			filepath.Join(windowsDir(), "System32", "Recovery", "Winre.wim"),
			filepath.Join(systemDrive()+`\`, "Recovery", "WindowsRE", "Winre.wim"),
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				winrePath = c
				break
			}
		}
	}

	if bootSDIPath == "" {
		sdiCandidates := []string{
			filepath.Join(windowsDir(), "System32", "Recovery", "boot.sdi"),
			filepath.Join(windowsDir(), "Boot", "DVD", "EFI", "boot.sdi"),
			filepath.Join(windowsDir(), "Boot", "DVD", "PCAT", "boot.sdi"),
			filepath.Join(systemDrive()+`\`, "Recovery", "WindowsRE", "boot.sdi"),
		}
		if winrePath != "" {
			sdiCandidates = append([]string{filepath.Join(filepath.Dir(winrePath), "boot.sdi")}, sdiCandidates...)
		}
		for _, c := range sdiCandidates {
			if _, err := os.Stat(c); err == nil {
				bootSDIPath = c
				break
			}
		}
	}
	return winrePath, bootSDIPath
}

func detectFirmware() string {
	if ft := win32.DetectFirmwareType(); ft != "unknown" {
		return ft
	}
	out, err := runTool(context.Background(), 10*time.Second, systemToolPath("bcdedit.exe"), "/enum", "{current}")
	if err != nil {
		return "unknown"
	}
	return DetectFirmwareFromBCDEnum(out)
}

// normalizeDriveLetter returns "X:" for inputs like "x", "X:", `X:\`, or "" if invalid.
func normalizeDriveLetter(drive string) string {
	d := strings.TrimRight(strings.TrimSpace(drive), `\`)
	if len(d) == 1 {
		d += ":"
	}
	if len(d) != 2 || d[1] != ':' || !((d[0] >= 'A' && d[0] <= 'Z') || (d[0] >= 'a' && d[0] <= 'z')) {
		return ""
	}
	return strings.ToUpper(d)
}

// queryBitLockerState asks Windows for the protection status of a volume. It never
// fails open: any error or unexpected output is BitLockerUnknown, which callers treat
// as protected. Win32_EncryptableVolume (numeric, language-independent) is tried
// first because it also covers "device encryption" on Windows Home; the BitLocker
// PowerShell module is the fallback.
func queryBitLockerState(drive string) BitLockerState {
	d := normalizeDriveLetter(drive)
	if d == "" {
		return BitLockerUnknown
	}
	ps := systemToolPath(filepath.Join("WindowsPowerShell", "v1.0", "powershell.exe"))
	// d is strictly "X:" (validated above); no user input reaches the script.
	script := fmt.Sprintf(`$ErrorActionPreference='Stop'; `+
		`try { $v = Get-CimInstance -Namespace 'root\cimv2\Security\MicrosoftVolumeEncryption' -ClassName Win32_EncryptableVolume -Filter 'DriveLetter=''%[1]s'''; `+
		`if ($v) { 'PMSTATUS=' + [int]$v.ProtectionStatus } else { 'PMSTATUS=NONE' } } `+
		`catch { try { $b = Get-BitLockerVolume -MountPoint '%[1]s'; 'PMSTATUS=' + $b.ProtectionStatus } catch { 'PMSTATUS=ERR' } }`, d)
	out, err := runTool(context.Background(), 20*time.Second, ps, "-NoProfile", "-NonInteractive", "-Command", script)
	if err != nil {
		return BitLockerUnknown
	}
	return ParseBitLockerStatus(out)
}

// bitLockerIssue returns a blocking message when a volume would be locked inside
// WinRE (or its status cannot be confirmed), or "" when it is safe.
func bitLockerIssue(label, drive string, encryptedOnDisk bool) string {
	d := normalizeDriveLetter(drive)
	st := BitLockerUnknown
	if d != "" {
		st = queryBitLockerState(d)
	}
	if !BitLockerBlocksPreOS(encryptedOnDisk, st) {
		return ""
	}
	var how string
	if d == "" {
		how = "A partição não tem letra de unidade, então o programa não consegue confirmar se a proteção está suspensa. Atribua uma letra e suspenda o BitLocker, ou desative a criptografia dessa partição."
	} else {
		how = "Suspenda a proteção antes de agendar: abra o PowerShell como Administrador e rode 'Suspend-BitLocker -MountPoint " + d + " -RebootCount 0' " +
			"(ou 'manage-bde -protectors -disable " + d + " -RebootCount 0'). Quando a operação terminar e o Windows voltar, reative com 'Resume-BitLocker -MountPoint " + d + "'. " +
			"Tenha a chave de recuperação do BitLocker anotada antes de continuar (aka.ms/myrecoverykey)."
	}
	if st == BitLockerOn {
		return fmt.Sprintf("BitLocker / Criptografia de dispositivo está ATIVA em %s: no Modo Pré-OS ela ficaria trancada e o Windows pediria a chave de recuperação. %s", label, how)
	}
	return fmt.Sprintf("%s está criptografada (BitLocker / Criptografia de dispositivo) e não foi possível confirmar que a proteção está suspensa (status: %s). Por segurança o Modo Pré-OS fica bloqueado. %s", label, st, how)
}

func loadPending() *PendingSchedule {
	p := filepath.Join(stagingBaseDir(), pendingFilename)
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var pending PendingSchedule
	if err := json.Unmarshal(raw, &pending); err != nil {
		return nil
	}
	return &pending
}

func loadLastResult() *RunResult {
	p := filepath.Join(stagingBaseDir(), resultFilename)
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var res RunResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil
	}
	return &res
}

// CheckReadiness inspects Windows prerequisites for scheduling a WinRE RAM-disk Pre-OS boot.
func CheckReadiness(disks []model.Disk) Readiness {
	r := Readiness{
		Supported:      true,
		FirmwareType:   detectFirmware(),
		ArchCompatible: true,
		StagingDir:     stagingBaseDir(),
		StagingDrive:   systemDrive(),
		Pending:        loadPending(),
		LastResult:     loadLastResult(),
	}

	// The PC restarted since the scheduling but the run left no result: say so
	// instead of showing "agendado" forever.
	if up := win32.Uptime(); r.Pending != nil && up > 0 && win32.IsAdmin() && time.Now().Add(-up).After(r.Pending.ScheduledAt.Add(time.Minute)) {
		missed := &RunResult{
			PlanID:      r.Pending.PlanID,
			PlanHash:    r.Pending.PlanHash,
			DiskID:      r.Pending.DiskID,
			GoalSummary: r.Pending.GoalSummary,
			StartedAt:   r.Pending.ScheduledAt,
			FinishedAt:  time.Now().UTC(),
			Error:       "O computador reiniciou, mas o Modo Pré-OS não deixou registro do resultado. Confira o mapa do disco para ver se as alterações foram feitas.",
		}
		_ = Cancel()
		_ = writeJSONFileAtomic(filepath.Join(r.StagingDir, resultFilename), missed)
		r.Pending, r.LastResult = nil, missed
	}

	// Best-effort cleanup of orphaned staging WIM if a Pre-OS run already finished.
	if r.LastResult != nil && r.Pending == nil {
		wimPath := filepath.Join(r.StagingDir, DefaultWIMFilename)
		if _, err := os.Stat(wimPath); err == nil {
			_ = os.Remove(wimPath)
		}
	}

	if !win32.IsAdmin() {
		r.BlockingIssues = append(r.BlockingIssues, "O programa precisa estar sendo executado como Administrador para preparar o Modo Pré-OS.")
	}

	// On 64-bit Windows, a 32-bit WOW64 executable cannot run inside 64-bit WinRE.
	if runtime.GOARCH == "386" && strings.TrimSpace(os.Getenv("PROCESSOR_ARCHITEW6432")) != "" {
		r.ArchCompatible = false
		r.BlockingIssues = append(r.BlockingIssues, "Você está usando a versão 32-bit em um Windows 64-bit. Baixe o pacote PartitionManual-windows-amd64.zip para usar o Modo Pré-OS.")
	}

	winrePath, sdiPath := findWinREAndSDI()
	r.WinREPath = winrePath
	r.BootSDIPath = sdiPath
	if winrePath == "" {
		r.BlockingIssues = append(r.BlockingIssues, "Imagem Winre.wim não encontrada. Verifique com 'reagentc /info' se o Ambiente de Recuperação do Windows está habilitado.")
	}
	if sdiPath == "" {
		r.BlockingIssues = append(r.BlockingIssues, "Arquivo boot.sdi não encontrado no Windows (necessário para o RAM-disk Pré-OS).")
	}

	if _, err := os.Stat(systemToolPath("dism.exe")); err != nil {
		r.BlockingIssues = append(r.BlockingIssues, "Utilitário dism.exe não encontrado em System32.")
	}
	if _, err := os.Stat(systemToolPath("bcdedit.exe")); err != nil {
		r.BlockingIssues = append(r.BlockingIssues, "Utilitário bcdedit.exe não encontrado em System32.")
	}

	if free, err := queryFreeBytes(r.StagingDrive + `\`); err == nil {
		r.StagingFreeBytes = free
		if free < DefaultMinStagingFreeBytes {
			r.BlockingIssues = append(r.BlockingIssues, fmt.Sprintf("Espaço livre insuficiente em %s (disponível: %.0f MiB; necessário: %.0f MiB para preparar o RAM-disk).",
				r.StagingDrive, float64(free)/(1024*1024), float64(DefaultMinStagingFreeBytes)/(1024*1024)))
		}
	} else {
		r.Warnings = append(r.Warnings, fmt.Sprintf("Não foi possível consultar espaço livre em %s: %v", r.StagingDrive, err))
	}

	// BitLocker: the staging drive must be readable by bootmgr/WinRE without the TPM
	// (the RAM-disk boot path changes the measured boot chain). Fail closed.
	_, stagingPart := locateStagingPartition(disks)
	if msg := bitLockerIssue(r.StagingDrive, r.StagingDrive, IsBitLockerPartition(stagingPart)); msg != "" {
		r.BitLockerActive = true
		r.BitLockerVolumes = append(r.BitLockerVolumes, r.StagingDrive)
		r.BlockingIssues = append(r.BlockingIssues, msg)
	}
	// Other encrypted partitions only block if the plan touches them (checked in Schedule).
	for _, d := range disks {
		for _, p := range d.Partitions {
			if !IsBitLockerPartition(p) || (stagingPart.ID != "" && p.ID == stagingPart.ID) {
				continue
			}
			r.Warnings = append(r.Warnings, fmt.Sprintf("%s está criptografada (BitLocker). Se o plano alterar essa partição, suspenda a proteção dela antes de agendar.", p.DisplayName()))
		}
	}

	if r.FirmwareType == "bios" {
		r.Warnings = append(r.Warnings, "Sistema em modo BIOS/MBR detectado: caso o início da partição do Windows seja movido, o bcdboot reconstruirá o boot automaticamente.")
	} else if r.FirmwareType == "unknown" {
		r.Warnings = append(r.Warnings, "Não foi possível confirmar se o firmware é UEFI ou BIOS; assumindo cuidado extra no reparo de boot.")
	}

	r.Ready = len(r.BlockingIssues) == 0
	return r
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

func locateStagingPartition(disks []model.Disk) (disk model.Disk, part model.Partition) {
	sd := strings.ToUpper(systemDrive())
	for _, d := range disks {
		for _, p := range d.Partitions {
			if p.IsActiveOS || (p.DriveLetter != "" && strings.EqualFold(strings.TrimRight(p.DriveLetter, `\`), sd)) {
				return d, p
			}
		}
	}
	return model.Disk{}, model.Partition{}
}

// Schedule stages the running executable, verified plan.json, preos-meta.json, and winpeshl.ini
// into a copy of Winre.wim, then arms a ONE-SHOT bcdedit /bootsequence entry.
func Schedule(ctx context.Context, plan *model.Plan, disks []model.Disk, opts ScheduleOptions) (*PendingSchedule, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if plan == nil {
		return nil, errors.New("plano nulo")
	}
	if err := planner.VerifyPlan(plan); err != nil {
		return nil, fmt.Errorf("plano inválido para agendamento Pré-OS: %w", err)
	}

	readiness := CheckReadiness(disks)
	if !readiness.Ready {
		return nil, fmt.Errorf("ambiente não está pronto para o Modo Pré-OS: %s", strings.Join(readiness.BlockingIssues, " "))
	}

	// Refuse if any operation modifies a partition with active BitLocker.
	touched := make(map[string]bool)
	for _, op := range plan.Operations {
		if op.Type != model.OpTrimGap {
			touched[op.PartitionID] = true
		}
	}
	for _, p := range plan.BeforeDisk.Partitions {
		if !touched[p.ID] || !IsBitLockerPartition(p) {
			continue
		}
		if msg := bitLockerIssue(p.DisplayName(), p.DriveLetter, true); msg != "" {
			return nil, errors.New(msg)
		}
	}

	// Run read-only preflight check against the real physical disk before modifying BCD or WIM.
	diskNum, _, findErr := win32.FindDiskByIdentity(plan.BeforeDisk)
	if findErr != nil {
		return nil, fmt.Errorf("disco alvo não encontrado para pré-validação: %w", findErr)
	}
	dev, openErr := win32.OpenPhysicalDisk(diskNum, false)
	if openErr != nil {
		return nil, fmt.Errorf("falha ao abrir disco físico %d para pré-validação: %w", diskNum, openErr)
	}
	preflightErr := engine.PreflightCheck(dev, plan)
	_ = dev.Close()
	if preflightErr != nil {
		return nil, fmt.Errorf("pré-validação do disco falhou antes do agendamento: %w", preflightErr)
	}

	emit := func(pct float64, phase, msg string) {
		if opts.OnProgress == nil {
			return
		}
		opts.OnProgress(model.ProgressEvent{
			JobID:       opts.JobID,
			Phase:       phase,
			Percent:     pct,
			StepPercent: pct,
			Message:     msg,
		})
	}

	// Clean any prior pending schedule cleanly first.
	if readiness.Pending != nil {
		_ = Cancel()
	}

	baseDir := stagingBaseDir()
	mountDir := filepath.Join(baseDir, mountDirName)
	wimDst := filepath.Join(baseDir, DefaultWIMFilename)
	sdiDst := filepath.Join(baseDir, DefaultSDIFilename)
	planDst := filepath.Join(baseDir, stagedPlanFile)
	pendingDst := filepath.Join(baseDir, pendingFilename)

	exePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("falha ao localizar o próprio executável: %w", err)
	}

	// Step 1: Copy boot.sdi and Winre.wim into staging directory.
	emit(10, "staging_copy", "Copiando Winre.wim e boot.sdi para a pasta de preparação...")
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("falha ao criar pasta %s: %w", baseDir, err)
	}
	_ = os.RemoveAll(mountDir)
	if err := copyFile(readiness.BootSDIPath, sdiDst); err != nil {
		return nil, fmt.Errorf("falha ao copiar boot.sdi: %w", err)
	}
	if err := copyFile(readiness.WinREPath, wimDst); err != nil {
		_ = os.Remove(sdiDst)
		return nil, fmt.Errorf("falha ao copiar Winre.wim: %w", err)
	}
	if err := writeJSONFileAtomic(planDst, plan); err != nil {
		_ = os.Remove(wimDst)
		_ = os.Remove(sdiDst)
		return nil, fmt.Errorf("falha ao gravar plan.json: %w", err)
	}

	// Step 2: Create temporary BCD RAM-disk entries (NOT added to bootsequence yet!).
	emit(25, "bcd_create", "Criando entrada temporária de inicialização (sem alterar o boot padrão)...")
	bcdedit := systemToolPath("bcdedit.exe")
	drive := systemDrive()
	sdiRel := `\` + DefaultStagingRelDir + `\` + DefaultSDIFilename
	wimRel := `\` + DefaultStagingRelDir + `\` + DefaultWIMFilename

	var ramdiskGUID, entryGUID string
	committed := false
	defer func() {
		if !committed {
			if entryGUID != "" {
				_, _ = runTool(context.Background(), 10*time.Second, bcdedit, "/delete", entryGUID, "/f")
			}
			if ramdiskGUID != "" {
				_, _ = runTool(context.Background(), 10*time.Second, bcdedit, "/delete", ramdiskGUID, "/f")
			}
			_ = os.Remove(wimDst)
			_ = os.Remove(sdiDst)
			_ = os.Remove(planDst)
		}
	}()

	sdiOut, err := runTool(ctx, 20*time.Second, bcdedit, "/create", "/d", "Partition Manual Pre-OS SDI", "/device")
	if err != nil {
		return nil, fmt.Errorf("bcdedit /create /device falhou: %w (%s)", err, strings.TrimSpace(sdiOut))
	}
	ramdiskGUID, err = ParseBCDCreatedGUID(sdiOut)
	if err != nil {
		return nil, err
	}
	for _, cmdArgs := range [][]string{
		{"/set", ramdiskGUID, "ramdisksdidevice", "partition=" + drive},
		{"/set", ramdiskGUID, "ramdisksdipath", sdiRel},
	} {
		if out, sErr := runTool(ctx, 15*time.Second, bcdedit, cmdArgs...); sErr != nil {
			return nil, fmt.Errorf("bcdedit %v falhou: %w (%s)", cmdArgs, sErr, strings.TrimSpace(out))
		}
	}

	entryOut, err := runTool(ctx, 20*time.Second, bcdedit, "/create", "/d", "Partition Manual Pre-OS", "/application", "osloader")
	if err != nil {
		return nil, fmt.Errorf("bcdedit /create osloader falhou: %w (%s)", err, strings.TrimSpace(entryOut))
	}
	entryGUID, err = ParseBCDCreatedGUID(entryOut)
	if err != nil {
		return nil, err
	}

	loaderPath := `\Windows\System32\winload.efi`
	if readiness.FirmwareType == "bios" {
		loaderPath = `\Windows\System32\winload.exe`
	}
	ramdiskSpec := fmt.Sprintf("ramdisk=[%s]%s,%s", drive, wimRel, ramdiskGUID)
	for _, cmdArgs := range [][]string{
		{"/set", entryGUID, "device", ramdiskSpec},
		{"/set", entryGUID, "osdevice", ramdiskSpec},
		{"/set", entryGUID, "path", loaderPath},
		{"/set", entryGUID, "systemroot", `\Windows`},
		{"/set", entryGUID, "winpe", "yes"},
		{"/set", entryGUID, "detecthal", "yes"},
		{"/set", entryGUID, "nx", "OptIn"},
		{"/set", entryGUID, "ems", "no"},
	} {
		if out, sErr := runTool(ctx, 15*time.Second, bcdedit, cmdArgs...); sErr != nil {
			return nil, fmt.Errorf("bcdedit %v falhou: %w (%s)", cmdArgs, sErr, strings.TrimSpace(out))
		}
	}

	// Step 3: Mount WIM via DISM.
	emit(40, "dism_mount", "Montando imagem RAM-disk com DISM...")
	dism := systemToolPath("dism.exe")
	if err := os.MkdirAll(mountDir, 0o700); err != nil {
		return nil, fmt.Errorf("falha ao criar pasta de montagem %s: %w", mountDir, err)
	}
	if out, err := runTool(ctx, 4*time.Minute, dism, "/Mount-Wim", "/WimFile:"+wimDst, "/Index:1", "/MountDir:"+mountDir); err != nil {
		return nil, fmt.Errorf("DISM /Mount-Wim falhou: %w (%s)", err, strings.TrimSpace(out))
	}
	mounted := true
	defer func() {
		if mounted {
			_, _ = runTool(context.Background(), 3*time.Minute, dism, "/Unmount-Wim", "/MountDir:"+mountDir, "/Discard")
			_ = os.RemoveAll(mountDir)
		}
	}()

	// Step 4: Inject executable, plan.json, preos-meta.json, and winpeshl.ini.
	emit(65, "wim_inject", "Injetando PartitionManual.exe, plano verificado e winpeshl.ini na imagem...")
	pmDir := filepath.Join(mountDir, "PartitionManual")
	if err := os.MkdirAll(pmDir, 0o755); err != nil {
		return nil, fmt.Errorf("falha ao criar pasta no WIM: %w", err)
	}
	if err := copyExeAsConsole(exePath, filepath.Join(pmDir, "PartitionManual.exe")); err != nil {
		return nil, fmt.Errorf("falha ao copiar executável para o WIM: %w", err)
	}
	manifestSrc := filepath.Join(filepath.Dir(exePath), "PartitionManual.exe.manifest")
	if _, mErr := os.Stat(manifestSrc); mErr == nil {
		_ = copyFile(manifestSrc, filepath.Join(pmDir, "PartitionManual.exe.manifest"))
	}
	if err := writeJSONFileAtomic(filepath.Join(pmDir, stagedPlanFile), plan); err != nil {
		return nil, fmt.Errorf("falha ao gravar plan.json no WIM: %w", err)
	}

	stDisk, stPart := locateStagingPartition(disks)
	meta := Meta{
		PlanID:              plan.PlanID,
		PlanHash:            plan.PlanHash,
		DiskID:              plan.DiskID,
		GoalSummary:         plan.GoalSummary,
		CreatedAt:           time.Now().UTC(),
		BCDEntryGUID:        entryGUID,
		RamdiskSDIGUID:      ramdiskGUID,
		FirmwareType:        readiness.FirmwareType,
		StagingDiskGUID:     stDisk.DiskGUID,
		StagingMBRSignature: stDisk.MBRSignature,
		StagingPartGUID:     stPart.UniqueGUID,
		StagingPartStartLBA: stPart.StartLBA,
		StagingPartEndLBA:   stPart.EndLBA,
		StagingDiskSize:     stDisk.SizeBytes,
		StagingSectorSize:   stDisk.LogicalSectorSize,
		StagingRelDir:       DefaultStagingRelDir,
		WIMFilename:         DefaultWIMFilename,
	}
	if err := writeJSONFileAtomic(filepath.Join(pmDir, "preos-meta.json"), meta); err != nil {
		return nil, fmt.Errorf("falha ao gravar preos-meta.json no WIM: %w", err)
	}

	iniPath := filepath.Join(mountDir, "Windows", "System32", "winpeshl.ini")
	if err := os.MkdirAll(filepath.Dir(iniPath), 0o755); err != nil {
		return nil, fmt.Errorf("falha ao criar pasta System32 no WIM: %w", err)
	}
	iniContent := BuildWinpeshlINI(
		`%SYSTEMDRIVE%\PartitionManual\PartitionManual.exe`,
		`X:\PartitionManual\plan.json`,
		`X:\PartitionManual\preos-meta.json`,
	)
	if err := os.WriteFile(iniPath, []byte(iniContent), 0o644); err != nil {
		return nil, fmt.Errorf("falha ao gravar winpeshl.ini no WIM: %w", err)
	}

	// Step 5: Commit and unmount WIM.
	emit(80, "dism_commit", "Gravando alterações na imagem RAM-disk (DISM /Commit)...")
	if out, err := runTool(ctx, 5*time.Minute, dism, "/Unmount-Wim", "/MountDir:"+mountDir, "/Commit"); err != nil {
		return nil, fmt.Errorf("DISM /Unmount-Wim /Commit falhou: %w (%s)", err, strings.TrimSpace(out))
	}
	mounted = false
	_ = os.RemoveAll(mountDir)

	// Step 6: Arm ONE-SHOT boot sequence (never modifies default Windows boot entry!).
	emit(95, "bcd_arm", "Agendando inicialização única (one-shot) via bcdedit /bootsequence...")
	if out, err := runTool(ctx, 15*time.Second, bcdedit, "/bootsequence", entryGUID); err != nil {
		return nil, fmt.Errorf("bcdedit /bootsequence falhou: %w (%s)", err, strings.TrimSpace(out))
	}

	pending := &PendingSchedule{
		PlanID:         plan.PlanID,
		PlanHash:       plan.PlanHash,
		DiskID:         plan.DiskID,
		GoalSummary:    plan.GoalSummary,
		ScheduledAt:    time.Now().UTC(),
		BCDEntryGUID:   entryGUID,
		RamdiskSDIGUID: ramdiskGUID,
		WIMPath:        wimDst,
		PlanPath:       planDst,
	}
	if err := writeJSONFileAtomic(pendingDst, pending); err != nil {
		_, _ = runTool(context.Background(), 10*time.Second, bcdedit, "/deletevalue", "{bootmgr}", "bootsequence")
		return nil, fmt.Errorf("falha ao gravar pending.json: %w", err)
	}

	committed = true
	emit(100, "done", "Modo Pré-OS agendado! Reinicie o computador para executar as alterações.")
	return pending, nil
}

// Cancel removes any armed one-shot Pre-OS boot entry and cleans up staging files.
func Cancel() error {
	baseDir := stagingBaseDir()
	bcdedit := systemToolPath("bcdedit.exe")
	dism := systemToolPath("dism.exe")
	pending := loadPending()

	// Clear bootsequence safely (ignore error if already empty).
	_, _ = runTool(context.Background(), 10*time.Second, bcdedit, "/deletevalue", "{bootmgr}", "bootsequence")

	if pending != nil {
		if pending.BCDEntryGUID != "" {
			_, _ = runTool(context.Background(), 10*time.Second, bcdedit, "/delete", pending.BCDEntryGUID, "/f")
		}
		if pending.RamdiskSDIGUID != "" {
			_, _ = runTool(context.Background(), 10*time.Second, bcdedit, "/delete", pending.RamdiskSDIGUID, "/f")
		}
	}

	mountDir := filepath.Join(baseDir, mountDirName)
	if _, err := os.Stat(mountDir); err == nil {
		_, _ = runTool(context.Background(), 2*time.Minute, dism, "/Unmount-Wim", "/MountDir:"+mountDir, "/Discard")
		_ = os.RemoveAll(mountDir)
	}

	for _, name := range []string{DefaultWIMFilename, DefaultSDIFilename, stagedPlanFile, pendingFilename} {
		_ = os.Remove(filepath.Join(baseDir, name))
	}
	return nil
}

// RebootNow schedules an immediate Windows restart into the armed one-shot Pre-OS environment.
func RebootNow() error {
	shutdown := systemToolPath("shutdown.exe")
	out, err := runTool(context.Background(), 10*time.Second, shutdown, "/r", "/t", "3", "/c", "Partition Manual: reiniciando para o Modo Pre-OS")
	if err != nil {
		return fmt.Errorf("shutdown /r falhou: %w (%s)", err, strings.TrimSpace(out))
	}
	return nil
}

// DismissResult removes the last Pre-OS execution result file and any leftover staging WIM.
func DismissResult() error {
	baseDir := stagingBaseDir()
	_ = os.Remove(filepath.Join(baseDir, resultFilename))
	_ = os.Remove(filepath.Join(baseDir, logFilename))
	if loadPending() == nil {
		_ = os.Remove(filepath.Join(baseDir, DefaultWIMFilename))
		_ = os.Remove(filepath.Join(baseDir, DefaultSDIFilename))
	}
	return nil
}
