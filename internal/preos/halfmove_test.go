package preos

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
)

// flakyDevice cancels the run and then fails a few writes in the middle of a move.
type flakyDevice struct {
	engine.BlockDevice
	writes int
	cancel func()
}

func (d *flakyDevice) WriteAt(p []byte, off int64) (int, error) {
	if len(p) >= 1<<20 { // only data chunks, not the partition table
		d.writes++
		if d.writes == 1 {
			d.cancel()
		}
		if d.writes >= 2 && d.writes < 5 {
			return 0, errors.New("simulated I/O error")
		}
	}
	return d.BlockDevice.WriteAt(p, off)
}

func TestPreOSNeverRebootsWithHalfMovedPartition(t *testing.T) {
	tmp := t.TempDir()
	img := filepath.Join(tmp, "disk.img")
	disk, err := engine.CreateTestDiskImage(img, "win-right-of-linux")
	if err != nil {
		t.Fatal(err)
	}
	var win, linux model.Partition
	for _, p := range disk.Partitions {
		switch p.OSRole {
		case model.RoleWindowsActive:
			win = p
		case model.RoleLinux:
			linux = p
		}
	}
	plan, err := planner.PlanTransfer(*disk, model.TransferRequest{
		SourcePartitionID: win.ID, TargetPartitionID: linux.ID, AmountBytes: 2 * model.OneMiB, AllowMovingSystemPartitions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(tmp, "plan.json")
	if err := writeJSONFileAtomic(planPath, plan); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	retries := 0
	deps := RunnerDeps{
		FindAndOpenDisk: func(p model.Plan, _ string, _ func(string)) (engine.BlockDevice, model.Disk, error) {
			dev, err := engine.OpenFileDevice(img, 512, false)
			return &flakyDevice{BlockDevice: dev, cancel: cancel}, p.BeforeDisk, err
		},
		WaitRetry: func(int) bool { retries++; return retries < 10 },
	}
	var out bytes.Buffer
	res, err := Run(ctx, RunOptions{PlanPath: planPath, ImagePath: img, NoCountdown: true, NoReboot: true, Stdout: &out}, &deps)
	if err != nil || !res.Success {
		t.Fatalf("run must recover by itself: %v\n%s", err, out.String())
	}
	if retries == 0 || !strings.Contains(out.String(), "NAO DESLIGUE") {
		t.Fatalf("expected retries with a warning, got %d\n%s", retries, out.String())
	}
}

func TestStagingStartCandidates(t *testing.T) {
	plan := model.Plan{
		BeforeDisk: model.Disk{DiskGUID: "A", Partitions: []model.Partition{{ID: "l", StartLBA: 10}, {ID: "w", StartLBA: 100, IsActiveOS: true}}},
		AfterDisk:  model.Disk{DiskGUID: "A", Partitions: []model.Partition{{ID: "l", StartLBA: 10}, {ID: "w", StartLBA: 150}}},
	}
	same := &Meta{StagingDiskGUID: "A", StagingPartStartLBA: 100, StagingPartEndLBA: 200}
	other := &Meta{StagingDiskGUID: "B", StagingPartStartLBA: 10, StagingPartEndLBA: 90}
	for _, tc := range []struct {
		meta *Meta
		want []uint64
	}{{same, []uint64{150, 100}}, {nil, []uint64{150, 100}}, {other, []uint64{10}}} {
		if got := stagingStartCandidates(tc.meta, plan); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("meta %+v: got %v want %v", tc.meta, got, tc.want)
		}
	}
}
