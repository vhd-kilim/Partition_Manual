package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

const (
	// DefaultChunkSize is the default copy buffer size (4 MiB).
	DefaultChunkSize uint64 = 4 * 1024 * 1024
	// DefaultCheckpointEveryBytes is the default interval between journal syncs (16 MiB).
	DefaultCheckpointEveryBytes uint64 = 16 * 1024 * 1024
)

// ExecOptions configures plan execution, journaling, progress callbacks, and fault injection.
type ExecOptions struct {
	JournalPath           string
	ChunkSize             uint64
	CheckpointEveryBytes  uint64
	AllowOfflineExecution bool
	SkipTrim              bool
	// StopAfterCurrentStep ends the run once the step in progress is committed.
	StopAfterCurrentStep bool
	OnProgress           func(model.ProgressEvent)
	// TestFaultAfterBytes, when > 0, forces an ErrInjectedCrash checkpoint
	// once cumulative copied bytes in an OpMove step reach this threshold.
	TestFaultAfterBytes uint64
}

// ExecResult summarizes the outcome of executing or resuming a plan.
type ExecResult struct {
	JobID          string      `json:"job_id"`
	PlanHash       string      `json:"plan_hash"`
	StepsCompleted int         `json:"steps_completed"`
	BytesCopied    uint64      `json:"bytes_copied"`
	TrimmedRanges  []model.Gap `json:"trimmed_ranges,omitempty"`
	JournalPath    string      `json:"journal_path,omitempty"`
	Completed      bool        `json:"completed"`
	Warnings       []string    `json:"warnings,omitempty"`
}

type tableState struct {
	tableType model.PartitionTableType
	gpt       *table.GPTTable
	mbr       *table.MBRTable
}

func loadTableState(dev BlockDevice, tableType model.PartitionTableType) (*tableState, error) {
	sectorSize := dev.SectorSize()
	totalSectors := dev.SizeBytes() / sectorSize
	switch tableType {
	case model.TableGPT:
		tbl, err := table.ParseGPT(dev, totalSectors, sectorSize)
		if err != nil {
			return nil, fmt.Errorf("executor: parse GPT: %w", err)
		}
		return &tableState{tableType: model.TableGPT, gpt: tbl}, nil
	case model.TableMBR:
		tbl, err := table.ParseMBR(dev, totalSectors, sectorSize)
		if err != nil {
			return nil, fmt.Errorf("executor: parse MBR: %w", err)
		}
		return &tableState{tableType: model.TableMBR, mbr: tbl}, nil
	default:
		return nil, fmt.Errorf("executor: unsupported partition table type %q", tableType)
	}
}

func (ts *tableState) commit(dev BlockDevice, parts []model.Partition) error {
	switch ts.tableType {
	case model.TableGPT:
		if err := table.UpdateGPTFromPartitions(ts.gpt, parts); err != nil {
			return fmt.Errorf("executor: update GPT entries: %w", err)
		}
		if err := table.WriteGPT(dev, ts.gpt); err != nil {
			return fmt.Errorf("executor: write GPT: %w", err)
		}
		return nil
	case model.TableMBR:
		if err := table.UpdateMBRFromPartitions(ts.mbr, parts); err != nil {
			return fmt.Errorf("executor: update MBR entries: %w", err)
		}
		if err := table.WriteMBR(dev, ts.mbr); err != nil {
			return fmt.Errorf("executor: write MBR: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("executor: unsupported partition table type %q", ts.tableType)
	}
}

// ExecutePlan re-verifies plan, snapshots table metadata into the journal, and
// executes every operation in strict crash-safe order followed by post-commit TRIM.
func ExecutePlan(ctx context.Context, dev BlockDevice, plan *model.Plan, opts ExecOptions) (*ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if dev == nil {
		return nil, errors.New("executor: nil block device")
	}
	if plan == nil {
		return nil, errors.New("executor: nil plan")
	}
	if err := planner.VerifyPlan(plan); err != nil {
		return nil, fmt.Errorf("executor: plan verification failed: %w", err)
	}
	if plan.ExecutionMode == model.ExecOfflinePreOSRequired && !opts.AllowOfflineExecution {
		return nil, ErrOfflineModeRequired
	}

	opts, err := normalizeOptions(dev, opts)
	if err != nil {
		return nil, err
	}
	if plan.BeforeDisk.LogicalSectorSize != 0 && plan.BeforeDisk.LogicalSectorSize != dev.SectorSize() {
		return nil, fmt.Errorf("executor: sector size mismatch (plan=%d, device=%d)", plan.BeforeDisk.LogicalSectorSize, dev.SectorSize())
	}

	ts, err := loadTableState(dev, plan.BeforeDisk.TableType)
	if err != nil {
		return nil, err
	}
	if err := verifyDeviceMatchesBeforeDisk(dev, ts, plan.BeforeDisk); err != nil {
		return nil, err
	}

	j := &Journal{
		PlanID:           plan.PlanID,
		PlanHash:         plan.PlanHash,
		StartedAt:        time.Now().UTC(),
		UpdatedAt:        time.Now().UTC(),
		Plan:             clonePlan(plan),
		CurrentStepIndex: 0,
		StepPhase:        PhasePending,
	}

	if err := CaptureTableBackup(dev, j); err != nil {
		return nil, err
	}
	removeRedoFiles(opts.JournalPath)
	if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
		return nil, err
	}

	return runPlan(ctx, dev, ts, j, opts)
}

// PreflightCheck verifies plan integrity and confirms dev matches plan.BeforeDisk
// (sector size, disk size, DiskGUID/MBRSignature, and partition layout) without writing any bytes.
func PreflightCheck(dev BlockDevice, plan *model.Plan) error {
	if dev == nil {
		return errors.New("executor: nil block device")
	}
	if plan == nil {
		return errors.New("executor: nil plan")
	}
	if err := planner.VerifyPlan(plan); err != nil {
		return fmt.Errorf("executor: plan verification failed: %w", err)
	}
	if plan.BeforeDisk.LogicalSectorSize != 0 && plan.BeforeDisk.LogicalSectorSize != dev.SectorSize() {
		return fmt.Errorf("executor: sector size mismatch (plan=%d, device=%d)", plan.BeforeDisk.LogicalSectorSize, dev.SectorSize())
	}
	ts, err := loadTableState(dev, plan.BeforeDisk.TableType)
	if err != nil {
		return err
	}
	return verifyDeviceMatchesBeforeDisk(dev, ts, plan.BeforeDisk)
}

func verifyDeviceIdentity(dev BlockDevice, ts *tableState, expected model.Disk) error {
	sectorSize := dev.SectorSize()
	if sectorSize == 0 {
		return fmt.Errorf("%w: device sector size is zero", ErrDeviceLayoutMismatch)
	}
	if expected.SizeBytes > 0 && dev.SizeBytes() != expected.SizeBytes {
		return fmt.Errorf("%w: device size %d bytes != expected %d bytes", ErrDeviceLayoutMismatch, dev.SizeBytes(), expected.SizeBytes)
	}
	totalSectors := dev.SizeBytes() / sectorSize
	if expected.TotalSectors > 0 && totalSectors != expected.TotalSectors {
		return fmt.Errorf("%w: device total sectors %d != expected %d", ErrDeviceLayoutMismatch, totalSectors, expected.TotalSectors)
	}
	switch ts.tableType {
	case model.TableGPT:
		if ts.gpt == nil {
			return fmt.Errorf("%w: missing parsed GPT table", ErrDeviceLayoutMismatch)
		}
		actualGUID := table.FormatGUID(ts.gpt.PrimaryHeader.DiskGUID)
		if expected.DiskGUID != "" && !strings.EqualFold(actualGUID, expected.DiskGUID) {
			return fmt.Errorf("%w: GPT DiskGUID mismatch (device=%s, plan=%s)", ErrDeviceLayoutMismatch, actualGUID, expected.DiskGUID)
		}
		if expected.FirstUsableLBA != 0 && ts.gpt.PrimaryHeader.FirstUsableLBA != expected.FirstUsableLBA {
			return fmt.Errorf("%w: GPT FirstUsableLBA mismatch (device=%d, plan=%d)", ErrDeviceLayoutMismatch, ts.gpt.PrimaryHeader.FirstUsableLBA, expected.FirstUsableLBA)
		}
		if expected.LastUsableLBA != 0 && ts.gpt.PrimaryHeader.LastUsableLBA != expected.LastUsableLBA {
			return fmt.Errorf("%w: GPT LastUsableLBA mismatch (device=%d, plan=%d)", ErrDeviceLayoutMismatch, ts.gpt.PrimaryHeader.LastUsableLBA, expected.LastUsableLBA)
		}
	case model.TableMBR:
		if ts.mbr == nil {
			return fmt.Errorf("%w: missing parsed MBR table", ErrDeviceLayoutMismatch)
		}
		if expected.MBRSignature != 0 && ts.mbr.DiskSignature != expected.MBRSignature {
			return fmt.Errorf("%w: MBR signature mismatch (device=0x%08X, plan=0x%08X)", ErrDeviceLayoutMismatch, ts.mbr.DiskSignature, expected.MBRSignature)
		}
	}
	return nil
}

func verifyDeviceMatchesBeforeDisk(dev BlockDevice, ts *tableState, before model.Disk) error {
	if err := verifyDeviceIdentity(dev, ts, before); err != nil {
		return err
	}

	var expectedTop []model.Partition
	for _, p := range before.Partitions {
		if p.IsLogical {
			continue
		}
		expectedTop = append(expectedTop, p)
	}
	sort.Slice(expectedTop, func(i, j int) bool {
		if expectedTop[i].StartLBA == expectedTop[j].StartLBA {
			return expectedTop[i].EndLBA < expectedTop[j].EndLBA
		}
		return expectedTop[i].StartLBA < expectedTop[j].StartLBA
	})

	switch ts.tableType {
	case model.TableGPT:
		var actual []table.GPTEntry
		for _, e := range ts.gpt.Entries {
			if e.IsUnused() {
				continue
			}
			actual = append(actual, e)
		}
		sort.Slice(actual, func(i, j int) bool {
			if actual[i].FirstLBA == actual[j].FirstLBA {
				return actual[i].LastLBA < actual[j].LastLBA
			}
			return actual[i].FirstLBA < actual[j].FirstLBA
		})
		if len(actual) != len(expectedTop) {
			return fmt.Errorf("%w: GPT partition count mismatch (device=%d, plan=%d)", ErrDeviceLayoutMismatch, len(actual), len(expectedTop))
		}
		for i, exp := range expectedTop {
			act := actual[i]
			if act.FirstLBA != exp.StartLBA || act.LastLBA != exp.EndLBA {
				return fmt.Errorf("%w: GPT partition %q bounds mismatch (device=[%d..%d], plan=[%d..%d])", ErrDeviceLayoutMismatch, exp.ID, act.FirstLBA, act.LastLBA, exp.StartLBA, exp.EndLBA)
			}
			actGUID := table.FormatGUID(act.UniqueGUID)
			if exp.UniqueGUID != "" && !strings.EqualFold(actGUID, exp.UniqueGUID) {
				return fmt.Errorf("%w: GPT partition %q UniqueGUID mismatch (device=%s, plan=%s)", ErrDeviceLayoutMismatch, exp.ID, actGUID, exp.UniqueGUID)
			}
		}
	case model.TableMBR:
		var actual []table.MBREntry
		for _, e := range ts.mbr.Primary {
			if e.SectorCount == 0 {
				continue
			}
			actual = append(actual, e)
		}
		sort.Slice(actual, func(i, j int) bool {
			return actual[i].StartLBA < actual[j].StartLBA
		})
		if len(actual) != len(expectedTop) {
			return fmt.Errorf("%w: MBR primary partition count mismatch (device=%d, plan=%d)", ErrDeviceLayoutMismatch, len(actual), len(expectedTop))
		}
		for i, exp := range expectedTop {
			act := actual[i]
			actStart := act.StartLBA
			actEnd := actStart + act.SectorCount - 1
			if actStart != exp.StartLBA || actEnd != exp.EndLBA {
				return fmt.Errorf("%w: MBR partition %q bounds mismatch (device=[%d..%d], plan=[%d..%d])", ErrDeviceLayoutMismatch, exp.ID, actStart, actEnd, exp.StartLBA, exp.EndLBA)
			}
			if exp.MBRType != 0 && act.Type != exp.MBRType {
				return fmt.Errorf("%w: MBR partition %q type mismatch (device=0x%02X, plan=0x%02X)", ErrDeviceLayoutMismatch, exp.ID, act.Type, exp.MBRType)
			}
		}
	}
	return nil
}

// ResumeFromJournal loads a persisted Journal, re-verifies its plan, reconstructs
// partition geometry for completed steps, and finishes remaining operations.
func ResumeFromJournal(ctx context.Context, dev BlockDevice, journalPath string, opts ExecOptions) (*ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if dev == nil {
		return nil, errors.New("executor: nil block device")
	}
	j, err := LoadJournal(journalPath)
	if err != nil {
		return nil, err
	}
	if err := planner.VerifyPlan(&j.Plan); err != nil {
		return nil, fmt.Errorf("executor: journal plan verification failed: %w", err)
	}
	if j.Plan.ExecutionMode == model.ExecOfflinePreOSRequired && !opts.AllowOfflineExecution {
		return nil, ErrOfflineModeRequired
	}
	if opts.JournalPath == "" {
		opts.JournalPath = journalPath
	}

	if j.Completed {
		return &ExecResult{
			JobID:          j.PlanID,
			PlanHash:       j.PlanHash,
			StepsCompleted: len(j.Plan.Operations),
			BytesCopied:    computeTotalMoveBytes(j.Plan.Operations),
			JournalPath:    opts.JournalPath,
			Completed:      true,
		}, nil
	}

	opts, err = normalizeOptions(dev, opts)
	if err != nil {
		return nil, err
	}
	if j.Plan.BeforeDisk.LogicalSectorSize != 0 && j.Plan.BeforeDisk.LogicalSectorSize != dev.SectorSize() {
		return nil, fmt.Errorf("executor: sector size mismatch (plan=%d, device=%d)", j.Plan.BeforeDisk.LogicalSectorSize, dev.SectorSize())
	}

	ts, err := loadTableState(dev, j.Plan.BeforeDisk.TableType)
	if err != nil {
		return nil, err
	}
	if err := syncJournalWithTable(dev, ts, j); err != nil {
		return nil, err
	}

	return runPlan(ctx, dev, ts, j, opts)
}

func runPlan(ctx context.Context, dev BlockDevice, ts *tableState, j *Journal, opts ExecOptions) (*ExecResult, error) {
	sectorSize := dev.SectorSize()
	vc, _ := dev.(VolumeController)
	startTime := time.Now()
	var sessionBytesCopied uint64

	currentParts := clonePartitions(j.Plan.BeforeDisk.Partitions)
	ops := j.Plan.Operations
	totalSteps := len(ops)

	// Reconstruct exact in-memory partition geometry at the start of j.CurrentStepIndex.
	if j.CurrentStepIndex < 0 || j.CurrentStepIndex > totalSteps {
		return nil, fmt.Errorf("executor: invalid journal step index %d (total %d)", j.CurrentStepIndex, totalSteps)
	}
	var priorCopied uint64
	var deferredTrims []model.Gap
	for i := 0; i < j.CurrentStepIndex; i++ {
		applyOperationGeometry(currentParts, ops[i], sectorSize)
		if ops[i].Type == model.OpMove {
			priorCopied += operationCopyBytes(ops[i], sectorSize)
		}
		if ops[i].Type == model.OpTrimGap {
			if g, ok := gapFromTrimOp(ops[i], sectorSize); ok {
				deferredTrims = append(deferredTrims, g)
			}
		}
	}

	totalPlanBytes := j.Plan.TotalBytesToCopy
	if totalPlanBytes == 0 {
		totalPlanBytes = computeTotalMoveBytes(ops)
	}

	emitProgress := func(stepIdx int, op model.Operation, phase string, stepPct float64, copiedSoFar uint64, msg string, done bool, errMsg string) {
		if opts.OnProgress == nil {
			return
		}
		var pct float64
		if done {
			pct = 100
		} else if totalPlanBytes > 0 {
			pct = float64(copiedSoFar) / float64(totalPlanBytes) * 100
		} else if totalSteps > 0 {
			pct = (float64(stepIdx) + stepPct/100.0) / float64(totalSteps) * 100
		}
		if pct > 100 {
			pct = 100
		}
		if pct < 0 {
			pct = 0
		}

		elapsed := time.Since(startTime).Seconds()
		var speedMBps float64
		if elapsed > 0 && sessionBytesCopied > 0 {
			speedMBps = (float64(sessionBytesCopied) / (1024 * 1024)) / elapsed
		}

		opts.OnProgress(model.ProgressEvent{
			JobID:          j.PlanID,
			StepNumber:     op.StepNumber,
			TotalSteps:     totalSteps,
			OperationType:  op.Type,
			PartitionLabel: op.PartitionLabel,
			Phase:          phase,
			Percent:        pct,
			StepPercent:    stepPct,
			BytesCopied:    copiedSoFar,
			TotalBytes:     totalPlanBytes,
			SpeedMBps:      speedMBps,
			Message:        msg,
			Done:           done,
			Error:          errMsg,
		})
	}

	failAndSave := func(stepIdx int, op model.Operation, err error) (*ExecResult, error) {
		j.LastError = err.Error()
		_ = maybeSaveJournal(opts.JournalPath, j)
		emitProgress(stepIdx, op, j.StepPhase, 0, priorCopied+j.CopiedBytes, err.Error(), false, err.Error())
		return nil, err
	}

	for i := j.CurrentStepIndex; i < totalSteps; i++ {
		if err := ctx.Err(); err != nil {
			return failAndSave(i, ops[i], err)
		}

		op := ops[i]
		j.CurrentStepIndex = i
		if j.StepPhase == "" {
			j.StepPhase = PhasePending
		}

		switch op.Type {
		case model.OpShrink:
			idx := findPartitionIndex(currentParts, op.PartitionID)
			if idx < 0 {
				return failAndSave(i, op, fmt.Errorf("executor: shrink partition %q not found", op.PartitionID))
			}
			newSizeBytes, err := rangeSizeBytes(op.NewStartLBA, op.NewEndLBA, sectorSize)
			if err != nil {
				return failAndSave(i, op, fmt.Errorf("executor: invalid shrink bounds on %q: %w", op.PartitionID, err))
			}

			if j.StepPhase == PhasePending {
				emitProgress(i, op, PhasePending, 0, priorCopied, fmt.Sprintf("Shrinking filesystem on %s", op.PartitionLabel), false, "")
				if vc != nil {
					onRelocate := func(done, total uint64) {
						if total == 0 {
							return
						}
						emitProgress(i, op, PhasePending, float64(done)/float64(total)*100, priorCopied,
							fmt.Sprintf("Mudando arquivos de lugar em %s: %d de %d MiB", op.PartitionLabel, done>>20, total>>20), false, "")
					}
					if err := vc.ShrinkFilesystem(ctx, currentParts[idx], newSizeBytes, onRelocate); err != nil {
						return failAndSave(i, op, fmt.Errorf("executor: shrink filesystem %q: %w", op.PartitionID, err))
					}
				}
				j.StepPhase = PhaseFSShrunk
				if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
					return nil, err
				}
			}

			if j.StepPhase == PhaseFSShrunk {
				applyOperationGeometry(currentParts, op, sectorSize)
				if err := ts.commit(dev, currentParts); err != nil {
					return failAndSave(i, op, err)
				}
				if err := dev.Sync(); err != nil {
					return failAndSave(i, op, fmt.Errorf("executor: sync after shrink table commit: %w", err))
				}
				j.StepPhase = PhaseTableCommitted
				if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
					return nil, err
				}
			} else if j.StepPhase == PhaseTableCommitted || j.StepPhase == PhaseDone {
				applyOperationGeometry(currentParts, op, sectorSize)
			}

			if vc != nil {
				if err := vc.RefreshOSPartitionTable(); err != nil {
					return failAndSave(i, op, fmt.Errorf("executor: refresh OS table after shrink: %w", err))
				}
			}
			emitProgress(i, op, PhaseDone, 100, priorCopied, fmt.Sprintf("Shrunk %s", op.PartitionLabel), false, "")

		case model.OpMove:
			idx := findPartitionIndex(currentParts, op.PartitionID)
			if idx < 0 {
				return failAndSave(i, op, fmt.Errorf("executor: move partition %q not found", op.PartitionID))
			}
			oldSizeBytes, err := rangeSizeBytes(op.OldStartLBA, op.OldEndLBA, sectorSize)
			if err != nil {
				return failAndSave(i, op, fmt.Errorf("executor: invalid move source bounds on %q: %w", op.PartitionID, err))
			}
			newSizeBytes, err := rangeSizeBytes(op.NewStartLBA, op.NewEndLBA, sectorSize)
			if err != nil {
				return failAndSave(i, op, fmt.Errorf("executor: invalid move destination bounds on %q: %w", op.PartitionID, err))
			}
			if oldSizeBytes != newSizeBytes {
				return failAndSave(i, op, fmt.Errorf("executor: move size mismatch on %q (old=%d, new=%d)", op.PartitionID, oldSizeBytes, newSizeBytes))
			}
			copyLen := op.BytesToCopy
			if copyLen == 0 {
				copyLen = oldSizeBytes
			} else if copyLen != oldSizeBytes {
				return failAndSave(i, op, fmt.Errorf("executor: move copy length %d does not match partition size %d on %q", copyLen, oldSizeBytes, op.PartitionID))
			}

			srcOff := op.OldStartLBA * sectorSize
			dstOff := op.NewStartLBA * sectorSize

			var unlock func() error
			releaseLock := func() error {
				if unlock != nil {
					fn := unlock
					unlock = nil
					return fn()
				}
				return nil
			}

			if j.StepPhase == PhasePending || j.StepPhase == PhaseCopying || j.StepPhase == PhaseCopied {
				if vc != nil {
					lockStart := min(op.OldStartLBA, op.NewStartLBA)
					lockEnd := max(op.OldEndLBA, op.NewEndLBA)
					unlock, err = vc.LockAndDismountVolumes(lockStart, lockEnd)
					if err != nil {
						return failAndSave(i, op, fmt.Errorf("executor: lock/dismount volumes [%d..%d]: %w", lockStart, lockEnd, err))
					}
				}
			}

			// A journaled self-overlapping move is a point of no return: once it starts
			// it runs to the end (cancellation is honored between steps) and any
			// failure leaves enough on disk to resume it exactly.
			selfOverlaps := moveSelfOverlaps(op)
			protected := selfOverlaps && opts.JournalPath != ""
			recID := redoID(j, i)

			if j.StepPhase == PhasePending || j.StepPhase == PhaseCopying {
				resumeAt := j.CopiedBytes
				redoSlot := 0
				blankSource := false
				if protected {
					if _, sec, ok := readRedoRecord(bootRecordPath(opts.JournalPath), recID); ok {
						j.BootSector = sec
					} else if j.StepPhase == PhasePending {
						sec := make([]byte, sectorSize)
						err := readFullAt(dev, sec, int64(srcOff))
						if err == nil {
							err = writeRedoRecord(bootRecordPath(opts.JournalPath), recID, 0, sec)
						}
						if err != nil {
							_ = releaseLock()
							return failAndSave(i, op, fmt.Errorf("executor: save boot sector of %q: %w", op.PartitionID, err))
						}
						j.BootSector = sec
						blankSource = true
					}
					resumeAt, redoSlot, err = replayRedo(dev, opts.JournalPath, recID, srcOff, dstOff, copyLen, resumeAt)
					if err != nil {
						_ = releaseLock()
						return failAndSave(i, op, err)
					}
					j.CopiedBytes = resumeAt
				}
				j.StepPhase = PhaseCopying
				j.LastError = ""
				if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
					_ = releaseLock()
					return nil, err
				}

				if blankSource {
					if err := writeFullAt(dev, make([]byte, sectorSize), int64(srcOff)); err != nil {
						// Nothing was moved yet: put the sector back and stay in the old state.
						_ = writeFullAt(dev, j.BootSector, int64(srcOff))
						removeRedoFiles(opts.JournalPath)
						j.BootSector = nil
						j.StepPhase = PhasePending
						_ = releaseLock()
						return failAndSave(i, op, fmt.Errorf("executor: write to source of %q: %w", op.PartitionID, err))
					}
					if err := dev.Sync(); err != nil {
						_ = releaseLock()
						return failAndSave(i, op, fmt.Errorf("executor: sync before move: %w", err))
					}
				}

				shift := max(srcOff, dstOff) - min(srcOff, dstOff)
				useRedo := protected && shift < redoWindowFactor*(opts.CheckpointEveryBytes+opts.ChunkSize)
				var beforeWrite func(uint64, []byte) error
				if useRedo {
					beforeWrite = func(done uint64, chunk []byte) error {
						if err := writeRedoRecord(redoSlotPath(opts.JournalPath, redoSlot), recID, done, chunk); err != nil {
							return err
						}
						redoSlot = (redoSlot + 1) % redoSlots
						return nil
					}
				}

				lastCheckpointed := resumeAt
				lastReported := resumeAt
				copyErr := overlapSafeCopy(
					dev,
					srcOff,
					dstOff,
					copyLen,
					opts.ChunkSize,
					resumeAt,
					beforeWrite,
					func(copied uint64) error {
						sessionBytesCopied += copied - lastReported
						lastReported = copied

						shouldFault := opts.TestFaultAfterBytes > 0 && copied >= opts.TestFaultAfterBytes
						ctxErr := ctx.Err()
						if selfOverlaps {
							ctxErr = nil
						}
						shouldCheckpoint := useRedo || shouldFault || ctxErr != nil || copied == copyLen || (copied-lastCheckpointed) >= opts.CheckpointEveryBytes
						if shouldCheckpoint {
							if err := dev.Sync(); err != nil {
								return fmt.Errorf("executor: sync at copy checkpoint %d: %w", copied, err)
							}
							j.StepPhase = PhaseCopying
							j.CopiedBytes = copied
							if shouldFault {
								j.LastError = ErrInjectedCrash.Error()
							} else if ctxErr != nil {
								j.LastError = ctxErr.Error()
							} else {
								j.LastError = ""
							}
							if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
								return err
							}
							lastCheckpointed = copied
						}
						if ctxErr != nil {
							return ctxErr
						}
						if shouldFault {
							return ErrInjectedCrash
						}
						return nil
					},
					func(copied, total uint64) {
						stepPct := 100.0
						if total > 0 {
							stepPct = float64(copied) / float64(total) * 100.0
						}
						emitProgress(i, op, PhaseCopying, stepPct, priorCopied+copied, fmt.Sprintf("Moving %s", op.PartitionLabel), false, "")
					},
				)
				if copyErr != nil {
					_ = releaseLock()
					return failAndSave(i, op, copyErr)
				}

				if err := dev.Sync(); err != nil {
					_ = releaseLock()
					return failAndSave(i, op, fmt.Errorf("executor: sync after move copy: %w", err))
				}
				j.StepPhase = PhaseCopied
				j.CopiedBytes = copyLen
				j.LastError = ""
				if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
					_ = releaseLock()
					return nil, err
				}
			}

			if j.StepPhase == PhaseCopied {
				if protected && len(j.BootSector) == 0 {
					if _, sec, ok := readRedoRecord(bootRecordPath(opts.JournalPath), recID); ok {
						j.BootSector = sec
					}
				}
				if len(j.BootSector) > 0 {
					if err := writeFullAt(dev, j.BootSector, int64(dstOff)); err != nil {
						_ = releaseLock()
						return failAndSave(i, op, fmt.Errorf("executor: restore boot sector of %q: %w", op.PartitionID, err))
					}
				}
				if _, err := UpdateNTFSHiddenSectors(dev, dstOff, sectorSize, op.NewStartLBA); err != nil {
					_ = releaseLock()
					return failAndSave(i, op, fmt.Errorf("executor: update NTFS HiddenSectors for %q: %w", op.PartitionID, err))
				}
				if err := dev.Sync(); err != nil {
					_ = releaseLock()
					return failAndSave(i, op, fmt.Errorf("executor: sync after NTFS BPB update: %w", err))
				}

				applyOperationGeometry(currentParts, op, sectorSize)
				if err := ts.commit(dev, currentParts); err != nil {
					_ = releaseLock()
					return failAndSave(i, op, err)
				}
				if err := dev.Sync(); err != nil {
					_ = releaseLock()
					return failAndSave(i, op, fmt.Errorf("executor: sync after move table commit: %w", err))
				}

				j.StepPhase = PhaseTableCommitted
				if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
					_ = releaseLock()
					return nil, err
				}
				if err := releaseLock(); err != nil {
					return failAndSave(i, op, fmt.Errorf("executor: unlock volumes: %w", err))
				}
			} else if j.StepPhase == PhaseTableCommitted || j.StepPhase == PhaseDone {
				applyOperationGeometry(currentParts, op, sectorSize)
			}

			if vc != nil {
				if err := vc.RefreshOSPartitionTable(); err != nil {
					return failAndSave(i, op, fmt.Errorf("executor: refresh OS table after move: %w", err))
				}
			}
			priorCopied += copyLen
			emitProgress(i, op, PhaseDone, 100, priorCopied, fmt.Sprintf("Moved %s", op.PartitionLabel), false, "")

		case model.OpExtend:
			idx := findPartitionIndex(currentParts, op.PartitionID)
			if idx < 0 {
				return failAndSave(i, op, fmt.Errorf("executor: extend partition %q not found", op.PartitionID))
			}
			newSizeBytes, err := rangeSizeBytes(op.NewStartLBA, op.NewEndLBA, sectorSize)
			if err != nil {
				return failAndSave(i, op, fmt.Errorf("executor: invalid extend bounds on %q: %w", op.PartitionID, err))
			}

			if j.StepPhase == PhasePending {
				applyOperationGeometry(currentParts, op, sectorSize)
				if err := ts.commit(dev, currentParts); err != nil {
					return failAndSave(i, op, err)
				}
				if err := dev.Sync(); err != nil {
					return failAndSave(i, op, fmt.Errorf("executor: sync after extend table commit: %w", err))
				}
				j.StepPhase = PhaseTableCommitted
				if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
					return nil, err
				}
			} else {
				applyOperationGeometry(currentParts, op, sectorSize)
			}

			if j.StepPhase == PhaseTableCommitted {
				if vc != nil {
					if err := vc.RefreshOSPartitionTable(); err != nil {
						return failAndSave(i, op, fmt.Errorf("executor: refresh OS table before extend: %w", err))
					}
					if err := vc.ExtendFilesystem(currentParts[idx], newSizeBytes); err != nil {
						return failAndSave(i, op, fmt.Errorf("executor: extend filesystem %q: %w", op.PartitionID, err))
					}
				}
				j.StepPhase = PhaseFSExtended
				if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
					return nil, err
				}
			}
			emitProgress(i, op, PhaseDone, 100, priorCopied, fmt.Sprintf("Extended %s", op.PartitionLabel), false, "")

		case model.OpTrimGap:
			// Always defer TRIM until after all steps complete and the final table is synced.
			if g, ok := gapFromTrimOp(op, sectorSize); ok {
				deferredTrims = append(deferredTrims, g)
			}
			emitProgress(i, op, PhaseDone, 100, priorCopied, fmt.Sprintf("Queued post-commit TRIM for %s", op.PartitionLabel), false, "")

		default:
			return failAndSave(i, op, fmt.Errorf("executor: unknown operation type %q", op.Type))
		}

		j.CurrentStepIndex = i + 1
		j.StepPhase = PhasePending
		j.CopiedBytes = 0
		j.LastError = ""
		j.BootSector = nil
		if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
			return nil, err
		}
		if opts.StopAfterCurrentStep && i+1 < totalSteps {
			return &ExecResult{
				JobID:          j.PlanID,
				PlanHash:       j.PlanHash,
				StepsCompleted: i + 1,
				BytesCopied:    sessionBytesCopied,
				JournalPath:    opts.JournalPath,
			}, nil
		}
	}

	// Post-commit SSD TRIM: verify every gap strictly avoids all final partitions
	// and GPT/MBR header/backup metadata before issuing TrimRange.
	trimCandidates := j.Plan.TrimRangesAfterCommit
	if len(trimCandidates) == 0 && len(deferredTrims) > 0 {
		trimCandidates = deferredTrims
	}

	// TRIM is only an optimization: every partition is already in place, so a drive
	// that rejects it must not turn a finished plan into a failure.
	var trimmed []model.Gap
	var trimWarnings []string
	if vc != nil && !opts.SkipTrim && len(trimCandidates) > 0 {
		totalSectors := dev.SizeBytes() / sectorSize
		firstUsable, lastUsable := usableBounds(j.Plan, totalSectors)
		for _, g := range trimCandidates {
			if err := validateTrimGap(g, firstUsable, lastUsable, currentParts); err != nil {
				trimWarnings = append(trimWarnings, err.Error())
				continue
			}
			startByte := g.StartLBA * sectorSize
			lengthBytes := (g.EndLBA - g.StartLBA + 1) * sectorSize
			if err := vc.TrimRange(startByte, lengthBytes); err != nil {
				trimWarnings = append(trimWarnings, fmt.Sprintf("TRIM [%d..%d]: %v", g.StartLBA, g.EndLBA, err))
				continue
			}
			trimmed = append(trimmed, model.Gap{
				StartLBA:  g.StartLBA,
				EndLBA:    g.EndLBA,
				SizeBytes: lengthBytes,
			})
		}
	}

	j.Completed = true
	j.StepPhase = PhaseDone
	j.CopiedBytes = 0
	j.LastError = ""
	if err := maybeSaveJournal(opts.JournalPath, j); err != nil {
		return nil, err
	}
	removeRedoFiles(opts.JournalPath)

	if opts.OnProgress != nil {
		opts.OnProgress(model.ProgressEvent{
			JobID:       j.PlanID,
			StepNumber:  totalSteps,
			TotalSteps:  totalSteps,
			Phase:       PhaseDone,
			Percent:     100,
			StepPercent: 100,
			BytesCopied: priorCopied,
			TotalBytes:  totalPlanBytes,
			Message:     "Plan execution completed",
			Done:        true,
		})
	}

	return &ExecResult{
		JobID:          j.PlanID,
		PlanHash:       j.PlanHash,
		StepsCompleted: totalSteps,
		BytesCopied:    priorCopied,
		TrimmedRanges:  trimmed,
		JournalPath:    opts.JournalPath,
		Completed:      true,
		Warnings:       trimWarnings,
	}, nil
}

func normalizeOptions(dev BlockDevice, opts ExecOptions) (ExecOptions, error) {
	sectorSize := dev.SectorSize()
	if sectorSize == 0 {
		return opts, errors.New("executor: device sector size is zero")
	}
	if opts.ChunkSize == 0 {
		opts.ChunkSize = DefaultChunkSize
		if opts.ChunkSize < sectorSize {
			opts.ChunkSize = sectorSize
		} else {
			opts.ChunkSize -= opts.ChunkSize % sectorSize
		}
	}
	if opts.ChunkSize%sectorSize != 0 {
		return opts, fmt.Errorf("%w: chunk size %d not aligned to sector size %d", ErrUnalignedAccess, opts.ChunkSize, sectorSize)
	}
	if opts.CheckpointEveryBytes == 0 {
		opts.CheckpointEveryBytes = DefaultCheckpointEveryBytes
	}
	return opts, nil
}

func maybeSaveJournal(path string, j *Journal) error {
	if path == "" {
		return nil
	}
	return SaveJournalAtomic(path, j)
}

func usableBounds(plan model.Plan, totalSectors uint64) (uint64, uint64) {
	first := plan.AfterDisk.FirstUsableLBA
	if first == 0 {
		first = plan.BeforeDisk.FirstUsableLBA
	}
	last := plan.AfterDisk.LastUsableLBA
	if last == 0 {
		last = plan.BeforeDisk.LastUsableLBA
	}

	if plan.BeforeDisk.TableType == model.TableGPT {
		if first < 34 && totalSectors > 34 {
			// Respect exact FirstUsableLBA if disk is 4Kn (e.g., 6), otherwise guard 0..33.
			if plan.AfterDisk.LogicalSectorSize == 4096 || plan.BeforeDisk.LogicalSectorSize == 4096 {
				if first < 6 {
					first = 6
				}
			} else {
				first = 34
			}
		}
		if last == 0 || last >= totalSectors {
			if totalSectors > 34 {
				if plan.AfterDisk.LogicalSectorSize == 4096 || plan.BeforeDisk.LogicalSectorSize == 4096 {
					last = totalSectors - 6
				} else {
					last = totalSectors - 34
				}
			}
		}
	} else {
		if first == 0 {
			first = 1
		}
		if (last == 0 || last >= totalSectors) && totalSectors > 0 {
			last = totalSectors - 1
		}
	}
	return first, last
}

func validateTrimGap(g model.Gap, firstUsable, lastUsable uint64, finalParts []model.Partition) error {
	if g.EndLBA < g.StartLBA {
		return fmt.Errorf("%w: inverted trim gap [%d..%d]", ErrUnsafeTrimRange, g.StartLBA, g.EndLBA)
	}
	if g.StartLBA < firstUsable || g.EndLBA > lastUsable {
		return fmt.Errorf("%w: trim gap [%d..%d] lies outside usable LBAs [%d..%d]", ErrUnsafeTrimRange, g.StartLBA, g.EndLBA, firstUsable, lastUsable)
	}
	for _, p := range finalParts {
		if p.IsExtended || p.EndLBA < p.StartLBA {
			continue
		}
		if g.StartLBA <= p.EndLBA && g.EndLBA >= p.StartLBA {
			return fmt.Errorf("%w: trim gap [%d..%d] intersects partition %q [%d..%d]", ErrUnsafeTrimRange, g.StartLBA, g.EndLBA, p.ID, p.StartLBA, p.EndLBA)
		}
	}
	return nil
}

func findPartitionIndex(parts []model.Partition, id string) int {
	for i := range parts {
		if parts[i].ID == id {
			return i
		}
	}
	return -1
}

func rangeSizeBytes(startLBA, endLBA, sectorSize uint64) (uint64, error) {
	if endLBA < startLBA {
		return 0, fmt.Errorf("endLBA %d < startLBA %d", endLBA, startLBA)
	}
	return (endLBA - startLBA + 1) * sectorSize, nil
}

func applyOperationGeometry(parts []model.Partition, op model.Operation, sectorSize uint64) {
	idx := findPartitionIndex(parts, op.PartitionID)
	if idx < 0 {
		return
	}
	switch op.Type {
	case model.OpShrink, model.OpExtend:
		parts[idx].StartLBA = op.NewStartLBA
		parts[idx].EndLBA = op.NewEndLBA
		if op.NewEndLBA >= op.NewStartLBA {
			parts[idx].SizeBytes = (op.NewEndLBA - op.NewStartLBA + 1) * sectorSize
		}
		parts[idx].Alignment = model.ComputeAlignment(op.NewStartLBA, sectorSize)
	case model.OpMove:
		parts[idx].StartLBA = op.NewStartLBA
		parts[idx].EndLBA = op.NewEndLBA
		if op.NewEndLBA >= op.NewStartLBA {
			parts[idx].SizeBytes = (op.NewEndLBA - op.NewStartLBA + 1) * sectorSize
		}
		parts[idx].Alignment = model.ComputeAlignment(op.NewStartLBA, sectorSize)
	}
}

func operationCopyBytes(op model.Operation, sectorSize uint64) uint64 {
	if op.BytesToCopy > 0 {
		return op.BytesToCopy
	}
	if op.OldEndLBA >= op.OldStartLBA && op.NewEndLBA >= op.NewStartLBA {
		oldLen := (op.OldEndLBA - op.OldStartLBA + 1) * sectorSize
		newLen := (op.NewEndLBA - op.NewStartLBA + 1) * sectorSize
		return min(oldLen, newLen)
	}
	return 0
}

func computeTotalMoveBytes(ops []model.Operation) uint64 {
	var total uint64
	for _, op := range ops {
		if op.Type == model.OpMove {
			total += op.BytesToCopy
		}
	}
	return total
}

func gapFromTrimOp(op model.Operation, sectorSize uint64) (model.Gap, bool) {
	start, end := op.NewStartLBA, op.NewEndLBA
	if end < start {
		start, end = op.OldStartLBA, op.OldEndLBA
	}
	if end < start {
		return model.Gap{}, false
	}
	return model.Gap{
		StartLBA:  start,
		EndLBA:    end,
		SizeBytes: (end - start + 1) * sectorSize,
	}, true
}

func clonePartitions(src []model.Partition) []model.Partition {
	if src == nil {
		return nil
	}
	out := make([]model.Partition, len(src))
	copy(out, src)
	return out
}

func clonePlan(p *model.Plan) model.Plan {
	out := *p
	out.BeforeDisk = p.BeforeDisk.Clone()
	out.AfterDisk = p.AfterDisk.Clone()
	if p.Operations != nil {
		out.Operations = make([]model.Operation, len(p.Operations))
		copy(out.Operations, p.Operations)
	}
	if p.TrimRangesAfterCommit != nil {
		out.TrimRangesAfterCommit = make([]model.Gap, len(p.TrimRangesAfterCommit))
		copy(out.TrimRangesAfterCommit, p.TrimRangesAfterCommit)
	}
	if p.SafetyChecks != nil {
		out.SafetyChecks = make([]model.SafetyCheck, len(p.SafetyChecks))
		copy(out.SafetyChecks, p.SafetyChecks)
	}
	if p.Warnings != nil {
		out.Warnings = make([]string, len(p.Warnings))
		copy(out.Warnings, p.Warnings)
	}
	if p.BootloaderNotes != nil {
		out.BootloaderNotes = make([]string, len(p.BootloaderNotes))
		copy(out.BootloaderNotes, p.BootloaderNotes)
	}
	out.Diagnosis = model.SpacingDiagnosis{
		DirectAllocationBlocked:   p.Diagnosis.DirectAllocationBlocked,
		FragmentedGapCount:        p.Diagnosis.FragmentedGapCount,
		TotalUnallocatedBytes:     p.Diagnosis.TotalUnallocatedBytes,
		LargestContiguousGapBytes: p.Diagnosis.LargestContiguousGapBytes,
		ReorganizationRequired:    p.Diagnosis.ReorganizationRequired,
	}
	if p.Diagnosis.BlockingReasons != nil {
		out.Diagnosis.BlockingReasons = append([]string(nil), p.Diagnosis.BlockingReasons...)
	}
	if p.Diagnosis.BlockingPartitionIDs != nil {
		out.Diagnosis.BlockingPartitionIDs = append([]string(nil), p.Diagnosis.BlockingPartitionIDs...)
	}
	if p.Diagnosis.MisalignedPartitionIDs != nil {
		out.Diagnosis.MisalignedPartitionIDs = append([]string(nil), p.Diagnosis.MisalignedPartitionIDs...)
	}
	return out
}
