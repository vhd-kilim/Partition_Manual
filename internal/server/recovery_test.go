package server

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
)

func TestInterruptedMoveIsReportedBlocksPlansAndResumes(t *testing.T) {
	cfg := t.TempDir()
	for _, k := range []string{"XDG_CONFIG_HOME", "AppData", "HOME"} {
		t.Setenv(k, cfg)
	}
	img := newTestImage(t, "dualboot-win11-ubuntu")
	path, disk, err := openAndProbeImage(img, "image-0")
	if err != nil {
		t.Fatal(err)
	}
	win := partByName(t, *disk, "Windows 11 Pro")
	ubuntu := partByName(t, *disk, "Ubuntu 24.04")
	transfer := model.TransferRequest{
		SourcePartitionID: ubuntu.ID, TargetPartitionID: win.ID, AmountBytes: 2 * model.OneMiB, AllowMovingSystemPartitions: true,
	}
	plan, err := planner.PlanTransfer(*disk, transfer)
	if err != nil {
		t.Fatal(err)
	}
	dev, err := engine.OpenFileDevice(path, 512, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = engine.ExecutePlan(t.Context(), dev, plan, engine.ExecOptions{
		JournalPath: defaultJournalPath(plan.PlanID), ChunkSize: 512 * 1024, AllowOfflineExecution: true, TestFaultAfterBytes: 1024 * 1024,
	})
	_ = dev.Close()
	if !errors.Is(err, engine.ErrInjectedCrash) {
		t.Fatalf("expected injected crash, got %v", err)
	}

	srv, base, token := startTestServer(t, Options{ImagePath: img})
	status := func() []recovery {
		var st struct {
			Recoveries []recovery `json:"recoveries"`
		}
		decodeBody(t, doAPI(t, http.MethodGet, base+"/api/status", token, nil, nil), &st)
		return st.Recoveries
	}
	recs := status()
	if len(recs) != 1 || recs[0].PlanID != plan.PlanID || recs[0].Percent <= 0 {
		t.Fatalf("interrupted move not reported: %+v", recs)
	}

	resp := doAPI(t, http.MethodPost, base+"/api/plan/transfer", token, map[string]any{
		"disk_id": "image-0", "source_partition_id": ubuntu.ID, "target_partition_id": win.ID, "amount_bytes": model.OneMiB,
	}, nil)
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "pela metade") {
		t.Fatalf("planning must be blocked, got %d %s", resp.StatusCode, raw)
	}

	resp = doAPI(t, http.MethodPost, base+"/api/recover", token, map[string]any{"plan_id": plan.PlanID}, nil)
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("recover got %d %s", resp.StatusCode, raw)
	}
	for deadline := time.Now().Add(20 * time.Second); srv.Busy(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("recover job did not finish")
		}
	}
	if recs := status(); len(recs) != 0 {
		t.Fatalf("recovery still reported: %+v", recs)
	}
	_, disks := getDisks(t, base, token)
	for _, want := range plan.AfterDisk.Partitions {
		got := partByName(t, disks[0], want.GPTName)
		if got.StartLBA != want.StartLBA || got.EndLBA != want.EndLBA {
			t.Errorf("%s at %d..%d, want %d..%d", want.GPTName, got.StartLBA, got.EndLBA, want.StartLBA, want.EndLBA)
		}
	}
}
