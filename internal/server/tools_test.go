package server

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/disktools"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/usage"
)

// callJob calls an endpoint that starts a job, waits for it and returns its last event. A refusal
// is returned as the error of the event.
func callJob(t *testing.T, srv *Server, base, token, path string, body any) model.ProgressEvent {
	t.Helper()
	resp := doAPI(t, http.MethodPost, base+path, token, body, nil)
	var out struct {
		JobID string `json:"job_id"`
		Error string `json:"error"`
	}
	decodeBody(t, resp, &out)
	if out.Error != "" {
		return model.ProgressEvent{Error: out.Error}
	}
	if out.JobID == "" {
		t.Fatalf("%s: no job (%d)", path, resp.StatusCode)
	}
	srv.mu.RLock()
	job := srv.jobs[out.JobID]
	srv.mu.RUnlock()
	last := ""
	for deadline := time.Now().Add(15 * time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		job.mu.Lock()
		ev, done := model.ProgressEvent{}, job.done
		if len(job.events) > 0 {
			ev = job.events[len(job.events)-1]
		}
		job.mu.Unlock()
		if ev.Message != last {
			last = ev.Message
			t.Logf("%s: %s", path, last)
		}
		if done {
			return ev
		}
	}
	t.Fatalf("%s: never finished", path)
	return model.ProgressEvent{}
}

func mustJob(t *testing.T, srv *Server, base, token, path string, body any) {
	t.Helper()
	if ev := callJob(t, srv, base, token, path, body); ev.Error != "" {
		t.Fatalf("%s: %s", path, ev.Error)
	}
}

func wantRefusal(t *testing.T, srv *Server, base, token, path string, body any, part string) {
	t.Helper()
	if ev := callJob(t, srv, base, token, path, body); !strings.Contains(ev.Error, part) {
		t.Errorf("%s: %q does not mention %q", path, ev.Error, part)
	}
}

func largestGap(d model.Disk) model.Gap {
	var g model.Gap
	for _, x := range d.Gaps {
		if x.SizeBytes > g.SizeBytes {
			g = x
		}
	}
	return g
}

func TestToolsOnImage(t *testing.T) {
	img := newTestImage(t, "dualboot-win11-ubuntu")
	// The image only has part of an ext4 header; without blocks per group it is not credible.
	f, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0, 0x80}, 71680*512+1024+0x20); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	srv, base, token := startTestServer(t, Options{ImagePath: img, SettingsPath: filepath.Join(t.TempDir(), "s.json")})
	_, disks := getDisks(t, base, token)
	d := disks[0]
	ubuntu := d.Partitions[4]
	n := len(d.Partitions)

	del := map[string]any{"disk_id": d.ID, "partition_id": ubuntu.ID}
	wantRefusal(t, srv, base, token, "/api/tools/delete", del, "CONFIRMAR")
	del["confirm_text"] = "confirm" // the English interface
	mustJob(t, srv, base, token, "/api/tools/delete", del)
	_, disks = getDisks(t, base, token)
	if len(disks[0].Partitions) != n-1 {
		t.Fatalf("still %d partitions", len(disks[0].Partitions))
	}

	mustJob(t, srv, base, token, "/api/lost/scan", map[string]any{"disk_id": d.ID})
	var found struct{ Found []disktools.Lost }
	decodeBody(t, doAPI(t, http.MethodGet, base+"/api/lost?disk_id="+d.ID, token, nil, nil), &found)
	if len(found.Found) == 1 { // the image has an ext4 superblock
		mustJob(t, srv, base, token, "/api/tools/restore", map[string]any{"disk_id": d.ID, "start_lba": found.Found[0].StartLBA})
		if _, disks = getDisks(t, base, token); len(disks[0].Partitions) != n {
			t.Error("partition did not come back")
		}
	} else {
		t.Errorf("found %+v", found.Found)
	}

	if g := largestGap(disks[0]); g.SizeBytes > 9*model.OneMiB {
		mustJob(t, srv, base, token, "/api/tools/create", map[string]any{"disk_id": d.ID, "start_lba": g.StartLBA, "filesystem": "ntfs"})
	}
	wantRefusal(t, srv, base, token, "/api/tools/create", map[string]any{"disk_id": d.ID, "start_lba": 7, "filesystem": "ntfs"}, "não alocado")
	wantRefusal(t, srv, base, token, "/api/tools/convert", map[string]any{"disk_id": d.ID}, "já é GPT")
	wantRefusal(t, srv, base, token, "/api/tools/init", map[string]any{"disk_id": d.ID}, "já tem")
	wantRefusal(t, srv, base, token, "/api/tools/nothing", map[string]any{}, "desconhecida")
	wantRefusal(t, srv, base, token, "/api/clone", map[string]any{"source_disk_id": d.ID, "target_disk_id": d.ID}, "mesmo disco")

	// More space for Windows comes from what is free or from a neighbor.
	win := d.Partitions[2]
	resp := doAPI(t, http.MethodPost, base+"/api/plan/grow", token, map[string]any{"disk_id": d.ID, "partition_id": win.ID, "amount_bytes": uint64(1) << 40}, nil)
	var e struct{ Error string }
	decodeBody(t, resp, &e)
	if !strings.Contains(e.Error, "clone para um disco maior") {
		t.Errorf("grow: %q", e.Error)
	}
}

func TestVitalPartitions(t *testing.T) {
	efi := model.Partition{ID: "efi", OSRole: model.RoleEFI}
	c := model.Partition{ID: "c", IsActiveOS: true}
	data := model.Partition{ID: "d"}
	sys := model.Disk{ID: "1", Partitions: []model.Partition{efi, c, data}}
	other := model.Disk{ID: "2", Partitions: []model.Partition{efi, data}}
	both := []model.Disk{sys, other}
	if vital(both, sys, c) == "" || vital(both, sys, efi) == "" {
		t.Error("the running Windows can be erased")
	}
	if vital(both, sys, data) != "" || vital(both, other, efi) != "" || vital(both, other, data) != "" {
		t.Error("harmless partitions are protected")
	}
	// Windows on one disk started by the loader on another.
	if noEFI := (model.Disk{ID: "1", Partitions: []model.Partition{c}}); vital([]model.Disk{noEFI, other}, other, efi) == "" {
		t.Error("the only loader can be erased")
	}
}

func TestUsageAndSettings(t *testing.T) {
	img := newTestImage(t, "dualboot-win11-ubuntu")
	path := filepath.Join(t.TempDir(), "x", "s.json")
	srv, base, token := startTestServer(t, Options{ImagePath: img, SettingsPath: path})
	srv.usageRoot = t.TempDir()
	if err := os.MkdirAll(filepath.Join(srv.usageRoot, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srv.usageRoot, "sub", "f"), make([]byte, 1234), 0o600); err != nil {
		t.Fatal(err)
	}
	_, disks := getDisks(t, base, token)
	mustJob(t, srv, base, token, "/api/usage/scan", map[string]any{"disk_id": disks[0].ID, "partition_id": disks[0].Partitions[0].ID})
	var list struct{ Listing usage.Listing }
	decodeBody(t, doAPI(t, http.MethodGet, base+"/api/usage?"+url.Values{"in": {"sub"}}.Encode(), token, nil, nil), &list)
	if list.Listing.Size != 1234 || len(list.Listing.Items) != 1 {
		t.Errorf("%+v", list)
	}
	if resp := doAPI(t, http.MethodPost, base+"/api/usage/open", token, map[string]any{"path": filepath.Dir(srv.usageRoot)}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Error("opened a folder outside the scan")
	}

	var got settings
	decodeBody(t, doAPI(t, http.MethodPost, base+"/api/settings", token, map[string]any{"language": "en"}, nil), &got)
	if got.Language != "en" || !got.CheckUpdates || loadSettings(path).get() != got {
		t.Errorf("%+v", got)
	}
	doAPI(t, http.MethodGet, base+"/api/ping?lang=en", token, nil, nil)
	if !strings.Contains(srv.BusyReason(), "Wait") {
		t.Error(srv.BusyReason())
	}
}
