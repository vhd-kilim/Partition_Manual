package preos

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// JournalDirName is the folder (on a partition the plan leaves alone) holding the journal of a Pre-OS run.
const JournalDirName = "PartitionManual-Journal"

// stagingStartCandidates lists the LBAs where the partition that scheduled the run
// may start now, whether the plan finished, stopped half-way or lives on another disk.
func stagingStartCandidates(meta *Meta, plan model.Plan) []uint64 {
	var starts []uint64
	add := func(lba uint64) {
		for _, s := range starts {
			if s == lba {
				return
			}
		}
		starts = append(starts, lba)
	}
	sameDisk := func() bool {
		if meta == nil || meta.StagingPartEndLBA == 0 {
			return true
		}
		b := plan.BeforeDisk
		return meta.StagingDiskGUID == b.DiskGUID && meta.StagingMBRSignature == b.MBRSignature
	}()
	for _, before := range plan.BeforeDisk.Partitions {
		isStaging := before.IsActiveOS
		if meta != nil && meta.StagingPartEndLBA != 0 {
			isStaging = before.StartLBA == meta.StagingPartStartLBA
		}
		if !sameDisk || !isStaging {
			continue
		}
		for _, after := range plan.AfterDisk.Partitions {
			if after.ID == before.ID {
				add(after.StartLBA)
			}
		}
		add(before.StartLBA)
	}
	if len(starts) == 0 && meta != nil && meta.StagingPartEndLBA != 0 {
		add(meta.StagingPartStartLBA)
	}
	return starts
}

// journalDirUsable checks that dir can hold the journal plus the redo records.
func journalDirUsable(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	probe := filepath.Join(dir, "probe.tmp")
	defer func() { _ = os.Remove(probe) }()
	need := 2*engine.DefaultChunkSize + 4*model.OneMiB
	f, err := os.Create(probe)
	if err != nil {
		return err
	}
	buf := make([]byte, model.OneMiB)
	for written := uint64(0); written < need; written += uint64(len(buf)) {
		if _, err := f.Write(buf); err != nil {
			_ = f.Close()
			return fmt.Errorf("espaco insuficiente para o journal: %w", err)
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
