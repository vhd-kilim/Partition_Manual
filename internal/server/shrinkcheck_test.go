package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
)

func TestShrinkBlockedByRunningWindowsGoesToPreOS(t *testing.T) {
	_, disk, err := openAndProbeImage(newTestImage(t, "dualboot-win11-ubuntu"), "image-0")
	if err != nil {
		t.Fatal(err)
	}
	win := partByName(t, *disk, "Windows 11 Pro")
	newPlan := func() *model.Plan {
		plan, err := planner.PlanResize(*disk, model.ResizeRequest{PartitionID: win.ID, NewSizeBytes: win.SizeBytes - 2*model.OneMiB})
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	defer func(old func(context.Context, int, uint64, model.Partition, uint64) (model.ShrinkObstacles, error)) {
		onlineShrinkObstacles = old
	}(onlineShrinkObstacles)

	var found model.ShrinkObstacles
	var scanErr error
	onlineShrinkObstacles = func(_ context.Context, _ int, _ uint64, p model.Partition, newSize uint64) (model.ShrinkObstacles, error) {
		if p.ID != win.ID || newSize != win.SizeBytes-2*model.OneMiB {
			t.Errorf("asked about %s at %d bytes", p.ID, newSize)
		}
		return found, scanErr
	}
	srv := &Server{mode: "physical"}

	plain := newPlan()
	hash := plain.PlanHash
	if err := srv.checkShrinks(t.Context(), *disk, plain); err != nil || plain.PlanHash != hash || plain.ExecutionMode != model.ExecOnline {
		t.Fatalf("plan with nothing in the way was changed: %v", err)
	}

	found = model.ShrinkObstacles{BytesToRelocate: 5 << 30}
	online := newPlan()
	if err := srv.checkShrinks(t.Context(), *disk, online); err != nil || online.ExecutionMode != model.ExecOnline {
		t.Fatalf("movable files must not require a reboot: %v %s", err, online.ExecutionMode)
	}

	found.LockedFiles = []string{"pagefile.sys"}
	offline := newPlan()
	if err := srv.checkShrinks(t.Context(), *disk, offline); err != nil {
		t.Fatal(err)
	}
	if offline.ExecutionMode != model.ExecOfflinePreOSRequired || !offline.Verified || offline.PlanHash == hash {
		t.Fatalf("mode=%s verified=%v", offline.ExecutionMode, offline.Verified)
	}
	if !strings.Contains(strings.Join(offline.Warnings, "\n"), "pagefile.sys") {
		t.Fatalf("warnings do not name the file: %q", offline.Warnings)
	}

	scanErr = errors.New("volume busy")
	if err := srv.checkShrinks(t.Context(), *disk, newPlan()); err != nil {
		t.Fatalf("a failed forecast must not block the plan: %v", err)
	}
}
