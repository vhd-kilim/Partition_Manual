package preos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
)

// RunnerDeps allows unit/E2E tests to inject deterministic platform hooks into Run.
type RunnerDeps struct {
	InitWinPE                func(ctx context.Context, logf func(string)) error
	FindAndOpenDisk          func(plan model.Plan, imagePath string, logf func(string)) (engine.BlockDevice, model.Disk, error)
	DeleteStagingWIM         func(meta *Meta, targetDisk model.Disk, logf func(string)) error
	FindStationaryJournalDir func(plan model.Plan, targetDisk model.Disk) (string, bool)
	RepairBoot               func(plan model.Plan, targetDisk model.Disk, logf func(string)) ([]string, error)
	CleanupBCD               func(meta *Meta, logf func(string)) error
	WriteResultToWindows     func(meta *Meta, plan model.Plan, res *RunResult, logf func(string)) error
	Reboot                   func(logf func(string)) error
	WaitForAbort             func(ctx context.Context, seconds int, in io.Reader, out io.Writer) bool
	// WaitRetry pauses before trying again to finish a half-done move; false gives up.
	WaitRetry func(attempt int) bool
}

// Run executes a verified Pre-OS plan (either inside WinPE RAM-disk or against opts.ImagePath for testing).
func Run(ctx context.Context, opts RunOptions, deps *RunnerDeps) (*RunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deps == nil {
		d := defaultRunnerDeps()
		deps = &d
	}
	out := opts.Stdout
	if out == nil {
		out = os.Stdout
	}
	in := opts.Stdin
	if in == nil {
		in = os.Stdin
	}

	res := &RunResult{
		StartedAt: time.Now().UTC(),
		LogLines:  make([]string, 0, 64),
	}
	logf := func(msg string) {
		line := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)
		res.LogLines = append(res.LogLines, line)
		_, _ = fmt.Fprintln(out, line)
	}

	finish := func(err error, meta *Meta, plan *model.Plan) (*RunResult, error) {
		res.FinishedAt = time.Now().UTC()
		if err != nil {
			res.Success = false
			res.Error = err.Error()
			logf("ERRO: " + err.Error())
		} else {
			res.Success = true
			logf("CONCLUIDO: todas as etapas foram executadas com seguranca.")
		}
		if meta == nil && opts.MetaPath != "" {
			// The run failed before validating the metadata: still remove the boot entries.
			var loaded Meta
			if raw, rErr := os.ReadFile(opts.MetaPath); rErr == nil && json.Unmarshal(raw, &loaded) == nil {
				meta = &loaded
			}
		}
		if meta != nil && deps.CleanupBCD != nil {
			if cleanErr := deps.CleanupBCD(meta, logf); cleanErr != nil {
				logf("aviso: limpeza temporaria do BCD: " + cleanErr.Error())
			}
		}
		if plan == nil {
			plan = &model.Plan{}
		}
		if deps.WriteResultToWindows != nil && opts.ImagePath == "" {
			if wErr := deps.WriteResultToWindows(meta, *plan, res, logf); wErr != nil {
				logf("aviso: falha ao gravar result.json no Windows: " + wErr.Error())
			}
		}
		if !opts.NoReboot && deps.Reboot != nil {
			waitSec := 8
			if err != nil {
				waitSec = 25
			}
			logf(fmt.Sprintf("Reiniciando em %d segundos...", waitSec))
			select {
			case <-time.After(time.Duration(waitSec) * time.Second):
			case <-ctx.Done():
			}
			_ = deps.Reboot(logf)
		}
		return res, err
	}

	if strings.TrimSpace(opts.PlanPath) == "" {
		return finish(errors.New("caminho do plano (--plan) nao informado"), nil, nil)
	}

	planRaw, err := os.ReadFile(opts.PlanPath)
	if err != nil {
		return finish(fmt.Errorf("falha ao ler plano %s: %w", opts.PlanPath, err), nil, nil)
	}
	var plan model.Plan
	if err := json.Unmarshal(planRaw, &plan); err != nil {
		return finish(fmt.Errorf("JSON de plano invalido: %w", err), nil, nil)
	}
	origHash := strings.TrimSpace(plan.PlanHash)
	if err := planner.VerifyPlan(&plan); err != nil {
		return finish(fmt.Errorf("verificacao formal do plano falhou: %w", err), nil, &plan)
	}
	if origHash != "" && !strings.EqualFold(origHash, plan.PlanHash) {
		return finish(fmt.Errorf("hash SHA-256 do plano divergente (arquivo=%s, recalculado=%s)", origHash, plan.PlanHash), nil, &plan)
	}

	res.PlanID = plan.PlanID
	res.PlanHash = plan.PlanHash
	res.DiskID = plan.DiskID
	res.GoalSummary = plan.GoalSummary

	var meta *Meta
	if strings.TrimSpace(opts.MetaPath) != "" {
		metaRaw, mErr := os.ReadFile(opts.MetaPath)
		if mErr != nil {
			return finish(fmt.Errorf("falha ao ler metadados %s: %w", opts.MetaPath, mErr), nil, &plan)
		}
		var loaded Meta
		if mErr := json.Unmarshal(metaRaw, &loaded); mErr != nil {
			return finish(fmt.Errorf("metadados Pre-OS invalidos: %w", mErr), nil, &plan)
		}
		if loaded.PlanHash != "" && !strings.EqualFold(loaded.PlanHash, plan.PlanHash) {
			return finish(fmt.Errorf("hash dos metadados Pre-OS (%s) nao corresponde ao plano (%s)", loaded.PlanHash, plan.PlanHash), &loaded, &plan)
		}
		meta = &loaded
	}

	logf("Partition Manual — Modo Pre-OS (Offline)")
	logf("Objetivo: " + plan.GoalSummary)
	logf("Plano verificado: " + plan.PlanID + " (SHA-256: " + truncateHash(plan.PlanHash) + ")")

	// 1. Initialize WinPE PnP drivers (no-op for --image).
	if opts.ImagePath == "" && deps.InitWinPE != nil {
		if err := deps.InitWinPE(ctx, logf); err != nil {
			logf("aviso: wpeinit retornou: " + err.Error())
		}
	}

	// 2. Abortable safety countdown before touching the disk.
	if !opts.NoCountdown {
		sec := opts.CountdownSec
		if sec <= 0 {
			sec = 5
		}
		waitFn := deps.WaitForAbort
		if waitFn == nil {
			waitFn = defaultWaitForAbort
		}
		if waitFn(ctx, sec, in, out) {
			return finish(errors.New("execucao cancelada pelo usuario antes de qualquer alteracao no disco"), meta, &plan)
		}
	}

	// 3. Locate and open target disk by immutable identity (DiskGUID / MBRSignature).
	if deps.FindAndOpenDisk == nil {
		return finish(errors.New("backend de abertura de disco nao configurado"), meta, &plan)
	}
	dev, targetDisk, err := deps.FindAndOpenDisk(plan, opts.ImagePath, logf)
	if err != nil {
		return finish(fmt.Errorf("nao foi possivel localizar/abrir o disco alvo: %w", err), meta, &plan)
	}
	defer func() { _ = dev.Close() }()

	// 4. Delete temporary staging WIM now that WinPE is already running from RAM (X:).
	if meta != nil && deps.DeleteStagingWIM != nil {
		if delErr := deps.DeleteStagingWIM(meta, targetDisk, logf); delErr != nil {
			logf("aviso: nao foi possivel remover o WIM temporario antes da execucao: " + delErr.Error())
		}
	}

	// 5. Choose persistent journal directory if a stationary partition is available.
	journalPath := filepath.Join(filepath.Dir(opts.PlanPath), plan.PlanID+".journal.json")
	persistent := false
	if deps.FindStationaryJournalDir != nil {
		if dir, ok := deps.FindStationaryJournalDir(plan, targetDisk); ok && dir != "" {
			if dirErr := journalDirUsable(dir); dirErr == nil {
				journalPath = filepath.Join(dir, plan.PlanID+".journal.json")
				persistent = true
				logf("Journal persistente: " + journalPath)
			} else {
				logf("aviso: " + dirErr.Error())
			}
		}
	}
	if !persistent && opts.ImagePath == "" {
		logf("ATENCAO: nenhuma particao parada disponivel para o journal; se faltar energia agora NAO sera possivel retomar. Nao desligue.")
	}

	// 6. Execute or resume plan with AllowOfflineExecution=true.
	execOpts := engine.ExecOptions{
		JournalPath:           journalPath,
		AllowOfflineExecution: true,
		OnProgress: func(ev model.ProgressEvent) {
			if ev.Done {
				return
			}
			if ev.TotalBytes > 0 {
				logf(fmt.Sprintf("[%5.1f%%] etapa %d/%d %s | %.1f MiB/s | %s",
					ev.Percent, ev.StepNumber, ev.TotalSteps, ev.OperationType, ev.SpeedMBps, ev.Message))
			} else {
				logf(fmt.Sprintf("[%5.1f%%] etapa %d/%d %s | %s",
					ev.Percent, ev.StepNumber, ev.TotalSteps, ev.OperationType, ev.Message))
			}
		},
	}

	// Past this point Ctrl+C must not interrupt anything: a half-moved partition is unusable.
	runCtx := context.WithoutCancel(ctx)
	var execRes *engine.ExecResult
	if existingJ, loadErr := engine.LoadJournal(journalPath); loadErr == nil && !existingJ.Completed &&
		strings.EqualFold(existingJ.PlanHash, plan.PlanHash) {
		logf("Retomando execucao a partir do checkpoint do journal...")
		execRes, err = engine.ResumeFromJournal(runCtx, dev, journalPath, execOpts)
	} else {
		execRes, err = engine.ExecutePlan(runCtx, dev, &plan, execOpts)
	}
	// Rebooting with a partition moved half-way would leave it (often Windows itself)
	// unusable, so keep finishing the move from the journal instead.
	waitRetry := deps.WaitRetry
	if waitRetry == nil {
		waitRetry = func(attempt int) bool {
			time.Sleep(time.Duration(min(attempt*5, 30)) * time.Second)
			return true
		}
	}
	for attempt := 1; err != nil; attempt++ {
		j, loadErr := engine.LoadJournal(journalPath)
		if loadErr != nil || !engine.NeedsRecovery(j) {
			break
		}
		logf("ERRO durante a movimentacao: " + err.Error())
		logf(fmt.Sprintf("NAO DESLIGUE O COMPUTADOR: a particao esta movida pela metade. Tentando continuar (tentativa %d)...", attempt))
		if !waitRetry(attempt) {
			break
		}
		execRes, err = engine.ResumeFromJournal(runCtx, dev, journalPath, execOpts)
	}
	_ = dev.Close()
	if err != nil {
		// Windows may already be at its new place even though a later step failed.
		if deps.RepairBoot != nil {
			notes, repairErr := deps.RepairBoot(plan, targetDisk, logf)
			res.BootRepairNotes = append(res.BootRepairNotes, notes...)
			if repairErr != nil {
				logf("aviso: reparo de boot: " + repairErr.Error())
			}
		}
		return finish(fmt.Errorf("falha na execucao do plano: %w", err), meta, &plan)
	}
	res.StepsCompleted = execRes.StepsCompleted
	res.BytesCopied = execRes.BytesCopied
	for _, w := range execRes.Warnings {
		logf("aviso: " + w)
	}

	// 7. Conditional boot repair (MBR Windows move or UEFI EFI move).
	if deps.RepairBoot != nil {
		notes, repairErr := deps.RepairBoot(plan, targetDisk, logf)
		res.BootRepairNotes = append(res.BootRepairNotes, notes...)
		if repairErr != nil {
			return finish(fmt.Errorf("particoes reorganizadas, mas reparo de boot falhou: %w", repairErr), meta, &plan)
		}
	}

	return finish(nil, meta, &plan)
}

func defaultWaitForAbort(ctx context.Context, seconds int, _ io.Reader, out io.Writer) bool {
	_, _ = fmt.Fprintf(out, "Iniciando em %d segundos (pressione Ctrl+C para cancelar)...\n", seconds)
	for i := seconds; i > 0; i-- {
		_, _ = fmt.Fprintf(out, "  %d...\n", i)
		select {
		case <-time.After(1 * time.Second):
		case <-ctx.Done():
			return true
		}
	}
	return false
}

func truncateHash(h string) string {
	if len(h) > 12 {
		return h[:12] + "..."
	}
	return h
}

func writeJSONFileAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
