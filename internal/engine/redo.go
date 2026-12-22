package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// Self-overlapping moves destroy their own source as they go, so a plain
// "copied N bytes" checkpoint is not enough to resume after a power loss: the
// bytes written after the checkpoint may have overwritten source data that the
// resumed copy would read again. For short shifts each window is therefore saved
// to a side file (redo record) before being written; resuming replays the last one.
//
// The boot sector of the partition being moved is also saved and blanked at the
// old location, so Windows cannot mount (and write to) a half-moved filesystem.

const (
	redoMagic      = "PMREDO02"
	redoHeaderSize = 8 + 32 + 8 + 8 + 32 + 32 // magic, id, offset, length, data hash, header hash
	redoMaxData    = 256 * 1024 * 1024
	redoSlots      = 2
	// redoWindowFactor is how many full checkpoint windows a shift must span
	// before the redo records can be skipped safely.
	redoWindowFactor = 4
)

func redoSlotPath(journalPath string, slot int) string {
	return fmt.Sprintf("%s.redo%d", journalPath, slot)
}

func bootRecordPath(journalPath string) string { return journalPath + ".boot" }

// redoID ties a record to one execution of one step of one plan.
func redoID(j *Journal, step int) [32]byte {
	return sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d", j.PlanHash, j.StartedAt.UnixNano(), step)))
}

// writeRedoRecord durably stores data. The file is overwritten in place (no rename),
// so durability depends only on the file flush.
func writeRedoRecord(path string, id [32]byte, offset uint64, data []byte) error {
	hdr := make([]byte, 0, redoHeaderSize)
	hdr = append(hdr, redoMagic...)
	hdr = append(hdr, id[:]...)
	hdr = binary.LittleEndian.AppendUint64(hdr, offset)
	hdr = binary.LittleEndian.AppendUint64(hdr, uint64(len(data)))
	sum := sha256.Sum256(data)
	hdr = append(hdr, sum[:]...)
	hsum := sha256.Sum256(hdr)
	hdr = append(hdr, hsum[:]...)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("redo: open %q: %w", path, err)
	}
	_, err = f.WriteAt(hdr, 0)
	if err == nil {
		_, err = f.WriteAt(data, redoHeaderSize)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("redo: write %q: %w", path, err)
	}
	return nil
}

// readRedoRecord returns the record only if it is complete, intact and belongs to id.
func readRedoRecord(path string, id [32]byte) (offset uint64, data []byte, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, nil, false
	}
	defer func() { _ = f.Close() }()
	hdr := make([]byte, redoHeaderSize)
	if _, err := io.ReadFull(f, hdr); err != nil {
		return 0, nil, false
	}
	hsum := sha256.Sum256(hdr[:redoHeaderSize-32])
	if string(hdr[:8]) != redoMagic || !bytes.Equal(hsum[:], hdr[redoHeaderSize-32:]) || !bytes.Equal(id[:], hdr[8:40]) {
		return 0, nil, false
	}
	offset = binary.LittleEndian.Uint64(hdr[40:48])
	length := binary.LittleEndian.Uint64(hdr[48:56])
	if length == 0 || length > redoMaxData {
		return 0, nil, false
	}
	data = make([]byte, length)
	if _, err := io.ReadFull(f, data); err != nil {
		return 0, nil, false
	}
	sum := sha256.Sum256(data)
	if !bytes.Equal(sum[:], hdr[56:88]) {
		return 0, nil, false
	}
	return offset, data, true
}

func removeRedoFiles(journalPath string) {
	if journalPath == "" {
		return
	}
	for i := 0; i < redoSlots; i++ {
		_ = os.Remove(redoSlotPath(journalPath, i))
	}
	_ = os.Remove(bootRecordPath(journalPath))
}

// replayRedo rewrites the newest saved window and returns how many bytes of the
// move are then known to be in place, plus the slot to use next.
func replayRedo(dev BlockDevice, journalPath string, id [32]byte, srcOff, dstOff, length, resumeAt uint64) (uint64, int, error) {
	best := -1
	var bestOff uint64
	var bestData []byte
	for i := 0; i < redoSlots; i++ {
		off, data, ok := readRedoRecord(redoSlotPath(journalPath, i), id)
		if !ok || off > length || uint64(len(data)) > length-off {
			continue
		}
		if best < 0 || off > bestOff {
			best, bestOff, bestData = i, off, data
		}
	}
	if best < 0 || bestOff+uint64(len(bestData)) < resumeAt {
		return resumeAt, 0, nil
	}
	n := uint64(len(bestData))
	pos := dstOff + bestOff
	if SelectCopyDirection(srcOff, dstOff, length) == model.CopyBackward {
		pos = dstOff + length - bestOff - n
	}
	if err := writeFullAt(dev, bestData, int64(pos)); err != nil {
		return 0, 0, fmt.Errorf("redo: replay window at %d: %w", pos, err)
	}
	if err := dev.Sync(); err != nil {
		return 0, 0, fmt.Errorf("redo: sync replay: %w", err)
	}
	return bestOff + n, (best + 1) % redoSlots, nil
}

func moveSelfOverlaps(op model.Operation) bool {
	return op.Type == model.OpMove && op.OldStartLBA != op.NewStartLBA &&
		op.OldStartLBA <= op.NewEndLBA && op.NewStartLBA <= op.OldEndLBA
}

// NeedsRecovery reports whether j stopped inside a self-overlapping move: the old
// partition is already partly overwritten and only resuming the journal repairs it.
func NeedsRecovery(j *Journal) bool {
	if j == nil || j.Completed || j.CurrentStepIndex < 0 || j.CurrentStepIndex >= len(j.Plan.Operations) {
		return false
	}
	return moveSelfOverlaps(j.Plan.Operations[j.CurrentStepIndex]) &&
		(j.StepPhase == PhaseCopying || j.StepPhase == PhaseCopied)
}

// partitionsAtStep returns the expected layout right before j's current step.
func partitionsAtStep(j *Journal, sectorSize uint64) []model.Partition {
	parts := clonePartitions(j.Plan.BeforeDisk.Partitions)
	for i := 0; i < j.CurrentStepIndex && i < len(j.Plan.Operations); i++ {
		applyOperationGeometry(parts, j.Plan.Operations[i], sectorSize)
	}
	return parts
}

// JournalMatchesDisk reports whether disk is the journal's disk and still has the
// partition table j expects while its interrupted step is pending.
func JournalMatchesDisk(j *Journal, disk model.Disk) bool {
	before := j.Plan.BeforeDisk
	if before.TableType != disk.TableType || before.SizeBytes != disk.SizeBytes ||
		before.DiskGUID != disk.DiskGUID || before.MBRSignature != disk.MBRSignature {
		return false
	}
	type extent struct{ start, end uint64 }
	want := make(map[extent]int)
	n := 0
	for _, p := range partitionsAtStep(j, disk.LogicalSectorSize) {
		if !p.IsLogical {
			want[extent{p.StartLBA, p.EndLBA}]++
			n++
		}
	}
	for _, p := range disk.Partitions {
		if p.IsLogical {
			continue
		}
		e := extent{p.StartLBA, p.EndLBA}
		if want[e] == 0 {
			return false
		}
		want[e]--
		n--
	}
	return n == 0
}

// syncJournalWithTable checks that the partition table on dev is the one the journal
// expects. If the current step's table change already reached the disk (the journal
// was one save behind), it advances the phase so the step is not executed twice.
func syncJournalWithTable(dev BlockDevice, ts *tableState, j *Journal) error {
	if j.CurrentStepIndex < 0 || j.CurrentStepIndex > len(j.Plan.Operations) {
		return fmt.Errorf("executor: invalid journal step index %d (total %d)", j.CurrentStepIndex, len(j.Plan.Operations))
	}
	expected := j.Plan.BeforeDisk
	expected.Partitions = partitionsAtStep(j, dev.SectorSize())
	preErr := verifyDeviceMatchesBeforeDisk(dev, ts, expected)
	if j.CurrentStepIndex == len(j.Plan.Operations) {
		return preErr
	}
	op := j.Plan.Operations[j.CurrentStepIndex]
	committed := j.StepPhase == PhaseTableCommitted || j.StepPhase == PhaseFSExtended || j.StepPhase == PhaseDone
	if preErr == nil && (!committed || op.Type == model.OpTrimGap) {
		return nil
	}
	applyOperationGeometry(expected.Partitions, op, dev.SectorSize())
	if err := verifyDeviceMatchesBeforeDisk(dev, ts, expected); err != nil {
		if preErr == nil {
			preErr = errors.New("journal says the step was committed, but the table is unchanged")
		}
		return fmt.Errorf("executor: refusing to resume, the partition table changed since the interruption: %w", preErr)
	}
	if !committed {
		j.StepPhase = PhaseTableCommitted
	}
	// The interruption may have hit between the two GPT copies: write both again.
	if ts.gpt != nil && ts.gpt.UsedBackupFallback {
		return ts.commit(dev, expected.Partitions)
	}
	return nil
}
