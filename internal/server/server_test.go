package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

func startTestServer(t *testing.T, opts Options) (*Server, string, string) {
	t.Helper()
	if opts.Version == "" {
		opts.Version = "test-1.0"
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	rawURL, err := srv.Start()
	if err != nil {
		t.Fatalf("Start() failed: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	baseURL := "http://" + srv.Addr()
	if !strings.HasPrefix(rawURL, baseURL+"/?token=") {
		t.Fatalf("unexpected Start() URL %q (expected prefix %q)", rawURL, baseURL+"/?token=")
	}
	return srv, baseURL, srv.Token()
}

func doAPI(t *testing.T, method, fullURL, token string, body any, extraHeaders map[string]string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, fullURL, reader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Session-Token", token)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, fullURL, err)
	}
	return resp
}

func decodeBody(t *testing.T, resp *http.Response, dst any) {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode JSON %q: %v", string(raw), err)
	}
}

// newTestImage writes a real 64 MiB GPT test image (never a physical disk).
func newTestImage(t *testing.T, scenario string) string {
	t.Helper()
	imgPath := filepath.Join(t.TempDir(), scenario+".img")
	if _, err := engine.CreateTestDiskImage(imgPath, scenario); err != nil {
		t.Fatalf("CreateTestDiskImage(%q): %v", scenario, err)
	}
	return imgPath
}

func getDisks(t *testing.T, baseURL, token string) (string, []model.Disk) {
	t.Helper()
	var disksResp struct {
		Mode  string       `json:"mode"`
		Disks []model.Disk `json:"disks"`
	}
	resp := doAPI(t, http.MethodGet, baseURL+"/api/disks", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/disks got %d", resp.StatusCode)
	}
	decodeBody(t, resp, &disksResp)
	return disksResp.Mode, disksResp.Disks
}

func partByName(t *testing.T, d model.Disk, gptName string) model.Partition {
	t.Helper()
	for _, p := range d.Partitions {
		if p.GPTName == gptName {
			return p
		}
	}
	t.Fatalf("partition %q not found in disk %q", gptName, d.ID)
	return model.Partition{}
}

func TestAuthAndSecurityHeaders(t *testing.T) {
	_, baseURL, token := startTestServer(t, Options{ImagePath: newTestImage(t, "dualboot-win11-ubuntu")})

	// 1. Missing token -> 401
	for _, ep := range []string{"/api/status", "/api/disks"} {
		resp := doAPI(t, http.MethodGet, baseURL+ep, "", nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without token: got %d, want 401", ep, resp.StatusCode)
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s X-Content-Type-Options = %q, want nosniff", ep, got)
		}
		if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
			t.Errorf("%s Referrer-Policy = %q, want no-referrer", ep, got)
		}
		if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
			t.Errorf("%s X-Frame-Options = %q, want DENY", ep, got)
		}
		_ = resp.Body.Close()
	}

	// 2. Wrong token -> 401
	for _, ep := range []string{"/api/status", "/api/disks"} {
		resp := doAPI(t, http.MethodGet, baseURL+ep, "deadbeef-wrong-token", nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s wrong token: got %d, want 401", ep, resp.StatusCode)
		}
		_ = resp.Body.Close()
	}

	// 3. Query param token rejected on non-SSE endpoints -> 401
	resp := doAPI(t, http.MethodGet, baseURL+"/api/status?token="+url.QueryEscape(token), "", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("/api/status?token=... got %d, want 401", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 4. Cross-origin Origin -> 403
	resp = doAPI(t, http.MethodGet, baseURL+"/api/status", token, nil, map[string]string{
		"Origin": "https://evil.example",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-origin request: got %d, want 403", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 5. Same-origin Origin -> 200
	resp = doAPI(t, http.MethodGet, baseURL+"/api/status", token, nil, map[string]string{
		"Origin": baseURL,
	})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("same-origin request: got %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 6. Bearer token -> 200
	resp = doAPI(t, http.MethodGet, baseURL+"/api/disks", "", nil, map[string]string{
		"Authorization": "Bearer " + token,
	})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("bearer auth /api/disks: got %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 7. Embedded UI served at /, /styles.css, /app.js
	for _, asset := range []string{"/", "/styles.css", "/app.js"} {
		resp = doAPI(t, http.MethodGet, baseURL+asset, "", nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: got %d, want 200", asset, resp.StatusCode)
		}
		_ = resp.Body.Close()
	}
}

// Without --image the server only ever shows the computer's real disks: off
// Windows there are none ("unsupported"); on Windows it is "physical" (admin)
// or "needs_admin". It never falls back to fake demo disks.
func TestNoSimulationMode(t *testing.T) {
	_, baseURL, token := startTestServer(t, Options{})

	var status map[string]any
	resp := doAPI(t, http.MethodGet, baseURL+"/api/status", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/status got %d", resp.StatusCode)
	}
	decodeBody(t, resp, &status)
	if _, ok := status["active_scenario"]; ok {
		t.Errorf("status must not expose simulation scenarios: %v", status)
	}

	mode, disks := getDisks(t, baseURL, token)
	if mode != status["mode"] {
		t.Errorf("/api/disks mode %q differs from /api/status mode %v", mode, status["mode"])
	}
	if runtime.GOOS == "windows" {
		switch mode {
		case "physical":
			for _, d := range disks {
				if d.IsSimulated {
					t.Errorf("disk %s is simulated; physical mode must list real disks only", d.ID)
				}
			}
		case "needs_admin":
			if len(disks) != 0 {
				t.Errorf("needs_admin must list no disks, got %d", len(disks))
			}
		default:
			t.Fatalf("mode = %q on Windows, want physical or needs_admin", mode)
		}
	} else if mode != "unsupported" || len(disks) != 0 {
		t.Fatalf("expected no disks off Windows, got mode=%q disks=%d", mode, len(disks))
	}

	for _, ep := range []string{"/api/scenarios/load", "/api/image/open"} {
		resp = doAPI(t, http.MethodPost, baseURL+ep, token, map[string]any{"scenario": "dualboot-win11-ubuntu"}, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s got %d, want 404 (simulation removed)", ep, resp.StatusCode)
		}
		_ = resp.Body.Close()
	}
}

func TestStatusDisksAndAuditEndpoints(t *testing.T) {
	_, baseURL, token := startTestServer(t, Options{ImagePath: newTestImage(t, "fragmented-nvme-4kn")})

	var status map[string]any
	resp := doAPI(t, http.MethodGet, baseURL+"/api/status", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/status got %d", resp.StatusCode)
	}
	decodeBody(t, resp, &status)
	if status["mode"] != "image" {
		t.Errorf("mode = %v, want image", status["mode"])
	}
	if status["version"] != "test-1.0" {
		t.Errorf("version = %v, want test-1.0", status["version"])
	}

	mode, disks := getDisks(t, baseURL, token)
	if mode != "image" || len(disks) != 1 {
		t.Fatalf("unexpected /api/disks response: mode=%q len=%d", mode, len(disks))
	}
	if disks[0].LogicalSectorSize != 4096 {
		t.Errorf("logical sector size = %d, want 4096", disks[0].LogicalSectorSize)
	}

	var audit map[string]any
	resp = doAPI(t, http.MethodGet, baseURL+"/api/audit?disk_id="+url.QueryEscape(disks[0].ID), token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/audit got %d", resp.StatusCode)
	}
	decodeBody(t, resp, &audit)
	if audit["schema_version"] != "1.0" {
		t.Errorf("schema_version = %v, want 1.0", audit["schema_version"])
	}
	if _, ok := audit["ssd_health"].(map[string]any); !ok {
		t.Fatalf("missing ssd_health object in audit report")
	}
}

func TestTransferPlanVerifyAndApplyGuards(t *testing.T) {
	_, baseURL, token := startTestServer(t, Options{ImagePath: newTestImage(t, "dualboot-win11-ubuntu")})
	_, disks := getDisks(t, baseURL, token)
	disk := disks[0]
	win := partByName(t, disk, "Windows 11 Pro")
	ubuntu := partByName(t, disk, "Ubuntu 24.04")

	var plan model.Plan
	resp := doAPI(t, http.MethodPost, baseURL+"/api/plan/transfer", token, map[string]any{
		"disk_id":                        disk.ID,
		"source_partition_id":            win.ID,
		"target_partition_id":            ubuntu.ID,
		"amount_bytes":                   uint64(8) * 1024 * 1024,
		"use_existing_free_first":        false,
		"allow_moving_system_partitions": true,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("plan transfer got %d: %s", resp.StatusCode, string(raw))
	}
	decodeBody(t, resp, &plan)
	if !plan.Verified || plan.PlanHash == "" || plan.PlanID == "" || len(plan.Operations) == 0 {
		t.Fatalf("expected verified plan with id/hash/operations, got %+v", plan)
	}
	if !plan.Diagnosis.ReorganizationRequired {
		t.Fatalf("expected reorganization across WinRE")
	}

	var verifyResp struct {
		Verified bool   `json:"verified"`
		PlanHash string `json:"plan_hash"`
	}
	resp = doAPI(t, http.MethodPost, baseURL+"/api/plan/verify", token, plan, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/plan/verify got %d", resp.StatusCode)
	}
	decodeBody(t, resp, &verifyResp)
	if !verifyResp.Verified || verifyResp.PlanHash != plan.PlanHash {
		t.Fatalf("unexpected verify response: %+v", verifyResp)
	}

	// Tampered hash -> 409, unknown plan -> 409 (UI regenerates the plan).
	for _, body := range []map[string]any{
		{"plan_id": plan.PlanID, "plan_hash": "tampered-hash"},
		{"plan_id": "plan-desconhecido", "plan_hash": plan.PlanHash},
	} {
		resp = doAPI(t, http.MethodPost, baseURL+"/api/apply", token, body, nil)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("apply %v got %d, want 409", body, resp.StatusCode)
		}
		_ = resp.Body.Close()
	}
}

func TestRunningWindowsMoveIsDetected(t *testing.T) {
	plan := &model.Plan{
		BeforeDisk: model.Disk{Partitions: []model.Partition{{ID: "c", GPTName: "Windows", IsActiveOS: true}}},
		Operations: []model.Operation{{Type: model.OpMove, PartitionID: "c", OldStartLBA: 2048, NewStartLBA: 4096}},
	}
	if runningWindowsMovedBy(plan) == "" {
		t.Fatalf("expected moving the running Windows partition to be detected")
	}
	plan.Operations = []model.Operation{{Type: model.OpShrink, PartitionID: "c", OldStartLBA: 2048, NewStartLBA: 2048}}
	if got := runningWindowsMovedBy(plan); got != "" {
		t.Fatalf("shrinking in place must be allowed, got %q", got)
	}
}

func TestApplyRealImageAndSSEStream(t *testing.T) {
	_, baseURL, token := startTestServer(t, Options{ImagePath: newTestImage(t, "dualboot-win11-ubuntu")})
	_, startDisks := getDisks(t, baseURL, token)
	imgDisk := startDisks[0]

	origWin11 := partByName(t, imgDisk, "Windows 11 Pro")
	origWinRE := partByName(t, imgDisk, "Windows RE tools")
	origUbuntu := partByName(t, imgDisk, "Ubuntu 24.04")

	const transferBytes uint64 = 8 * 1024 * 1024 // 8 MiB (exceeds ~5 MiB trailing gap, forcing WinRE relocation)

	// Generate transfer plan from Win11 -> Ubuntu (without using existing free first, so Win11 definitely shrinks by 8 MiB).
	var plan model.Plan
	resp := doAPI(t, http.MethodPost, baseURL+"/api/plan/transfer", token, map[string]any{
		"disk_id":                        imgDisk.ID,
		"source_partition_id":            origWin11.ID,
		"target_partition_id":            origUbuntu.ID,
		"amount_bytes":                   transferBytes,
		"use_existing_free_first":        false,
		"allow_moving_system_partitions": true,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("plan transfer on image got %d: %s", resp.StatusCode, string(raw))
	}
	decodeBody(t, resp, &plan)
	if !plan.Verified || !plan.Diagnosis.ReorganizationRequired {
		t.Fatalf("expected verified plan with reorganization_required=true, got verified=%v reorg=%v", plan.Verified, plan.Diagnosis.ReorganizationRequired)
	}

	// Real Windows WinRE partitions carry GPT attributes above 2^53. Make sure
	// the image exercises that and that the browser-side rounding can no longer
	// break apply (regression: "Hash do plano divergente").
	if origWinRE.Attributes != 0x8000000000000001 {
		t.Fatalf("expected WinRE attributes 0x8000000000000001 in test image, got %#x", origWinRE.Attributes)
	}
	rawPlan, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	var browserPlan any // decoded like JavaScript does: every number is a float64
	if err := json.Unmarshal(rawPlan, &browserPlan); err != nil {
		t.Fatalf("unmarshal browser plan: %v", err)
	}
	var rounded model.Plan
	reencoded, _ := json.Marshal(browserPlan)
	if err := json.Unmarshal(reencoded, &rounded); err != nil {
		t.Fatalf("decode rounded plan: %v", err)
	}
	if partByName(t, rounded.BeforeDisk, "Windows RE tools").Attributes == origWinRE.Attributes {
		t.Fatalf("test setup: expected float64 round trip to alter the WinRE attributes")
	}

	// Apply plan exactly as the UI does: by plan_id + plan_hash.
	var applyResp struct {
		JobID string `json:"job_id"`
	}
	resp = doAPI(t, http.MethodPost, baseURL+"/api/apply", token, map[string]any{
		"plan_id":   plan.PlanID,
		"plan_hash": plan.PlanHash,
		"plan":      browserPlan,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("/api/apply got %d: %s", resp.StatusCode, string(raw))
	}
	decodeBody(t, resp, &applyResp)
	if applyResp.JobID == "" {
		t.Fatalf("expected non-empty job_id")
	}

	// Stream SSE events using ?token= query parameter.
	sseURL := fmt.Sprintf("%s/api/jobs/%s/events?token=%s", baseURL, url.PathEscape(applyResp.JobID), url.QueryEscape(token))
	client := &http.Client{Timeout: 20 * time.Second}
	sseResp, err := client.Get(sseURL)
	if err != nil {
		t.Fatalf("GET SSE failed: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("SSE Content-Type = %q, want text/event-stream", ct)
	}

	scanner := bufio.NewScanner(sseResp.Body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	var events []model.ProgressEvent
	var finalEvent model.ProgressEvent
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev model.ProgressEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			t.Fatalf("unmarshal SSE event %q: %v", line, err)
		}
		events = append(events, ev)
		if ev.Done {
			finalEvent = ev
			break
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("SSE read error: %v", err)
	}
	if !finalEvent.Done {
		t.Fatalf("SSE stream ended without done=true event (received %d events)", len(events))
	}
	if finalEvent.Error != "" {
		t.Fatalf("SSE job failed: %s", finalEvent.Error)
	}

	// Verify /api/disks reflects updated on-disk GPT layout.
	var disksResp struct {
		Mode  string       `json:"mode"`
		Disks []model.Disk `json:"disks"`
	}
	resp = doAPI(t, http.MethodGet, baseURL+"/api/disks", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/disks after apply got %d", resp.StatusCode)
	}
	decodeBody(t, resp, &disksResp)
	if len(disksResp.Disks) != 1 {
		t.Fatalf("expected 1 image disk, got %d", len(disksResp.Disks))
	}
	updated := disksResp.Disks[0]
	newWin11 := partByName(t, updated, "Windows 11 Pro")
	newWinRE := partByName(t, updated, "Windows RE tools")
	newUbuntu := partByName(t, updated, "Ubuntu 24.04")
	plannedWinRE := partByName(t, plan.AfterDisk, "Windows RE tools")

	if newWin11.SizeBytes != origWin11.SizeBytes-transferBytes {
		t.Errorf("p-win11 size = %d, want %d (shrunk by 8 MiB)", newWin11.SizeBytes, origWin11.SizeBytes-transferBytes)
	}
	if newUbuntu.SizeBytes != origUbuntu.SizeBytes+transferBytes {
		t.Errorf("p-ubuntu size = %d, want %d (expanded by 8 MiB)", newUbuntu.SizeBytes, origUbuntu.SizeBytes+transferBytes)
	}
	if newWinRE.StartLBA >= origWinRE.StartLBA {
		t.Errorf("expected p-winre StartLBA to shift left (< %d), got %d", origWinRE.StartLBA, newWinRE.StartLBA)
	}
	if newWinRE.StartLBA != plannedWinRE.StartLBA {
		t.Errorf("p-winre StartLBA = %d, want planned %d", newWinRE.StartLBA, plannedWinRE.StartLBA)
	}
	if newWinRE.Attributes != origWinRE.Attributes {
		t.Errorf("p-winre attributes = %#x, want preserved %#x", newWinRE.Attributes, origWinRE.Attributes)
	}
	if newWinRE.Alignment != model.Align1MiB || newUbuntu.Alignment != model.Align1MiB {
		t.Errorf("expected 1 MiB alignment after apply, got winre=%s ubuntu=%s", newWinRE.Alignment, newUbuntu.Alignment)
	}
}

func TestPreOSAPIEndpointsAndMovePlan(t *testing.T) {
	imgPath := filepath.Join(t.TempDir(), "win-right.img")
	disk, err := engine.CreateTestDiskImage(imgPath, "win-right-of-linux")
	if err != nil {
		t.Fatalf("CreateTestDiskImage: %v", err)
	}

	_, baseURL, token := startTestServer(t, Options{ImagePath: imgPath, Version: "test"})

	// 1. /api/preos/status requires auth token.
	resp := doAPI(t, http.MethodGet, baseURL+"/api/preos/status", "", nil, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/preos/status got %d, want 401", resp.StatusCode)
	}

	// 2. /api/preos/status returns valid JSON payload with auth.
	resp = doAPI(t, http.MethodGet, baseURL+"/api/preos/status", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /api/preos/status got %d, want 200", resp.StatusCode)
	}
	var st map[string]any
	decodeBody(t, resp, &st)
	if _, ok := st["supported"]; !ok {
		t.Fatalf("expected 'supported' field in /api/preos/status, got %v", st)
	}

	// 3. /api/plan/move generates a verified plan moving active Windows right into free space.
	winPart := partByName(t, *disk, "Windows 11 Pro")
	var disksResp struct {
		Disks []model.Disk `json:"disks"`
	}
	resp = doAPI(t, http.MethodGet, baseURL+"/api/disks", token, nil, nil)
	decodeBody(t, resp, &disksResp)
	srvWin := partByName(t, disksResp.Disks[0], "Windows 11 Pro")

	targetStartLBA := srvWin.StartLBA + 2048 // +1 MiB right
	var movePlan model.Plan
	resp = doAPI(t, http.MethodPost, baseURL+"/api/plan/move", token, map[string]any{
		"disk_id":                    disksResp.Disks[0].ID,
		"partition_id":               srvWin.ID,
		"target_start_lba":           targetStartLBA,
		"allow_auto_shift_neighbors": true,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("/api/plan/move got %d: %s", resp.StatusCode, string(raw))
	}
	decodeBody(t, resp, &movePlan)
	if !movePlan.Verified || movePlan.PlanHash == "" {
		t.Fatalf("expected verified move plan with hash, got verified=%v hash=%q", movePlan.Verified, movePlan.PlanHash)
	}
	if winPart.ID == "" {
		t.Fatal("expected winPart")
	}

	// 4. /api/preos/schedule rejects unknown plan_id (409).
	resp = doAPI(t, http.MethodPost, baseURL+"/api/preos/schedule", token, map[string]any{
		"plan_id":      "plan-inexistente",
		"plan_hash":    movePlan.PlanHash,
		"confirm_text": "CONFIRMAR",
	}, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale plan_id /api/preos/schedule got %d, want 409", resp.StatusCode)
	}

	// 5. /api/preos/schedule rejects tampered plan_hash (409).
	resp = doAPI(t, http.MethodPost, baseURL+"/api/preos/schedule", token, map[string]any{
		"plan_id":      movePlan.PlanID,
		"plan_hash":    "0000000000000000000000000000000000000000000000000000000000000000",
		"confirm_text": "CONFIRMAR",
	}, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("tampered hash /api/preos/schedule got %d, want 409", resp.StatusCode)
	}

	// 6. /api/preos/schedule refuses non-physical mode (409).
	resp = doAPI(t, http.MethodPost, baseURL+"/api/preos/schedule", token, map[string]any{
		"plan_id":      movePlan.PlanID,
		"plan_hash":    movePlan.PlanHash,
		"confirm_text": "CONFIRMAR",
	}, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("image mode /api/preos/schedule got %d, want 409", resp.StatusCode)
	}

	// 7. /api/audit includes preos_readiness field.
	resp = doAPI(t, http.MethodGet, baseURL+"/api/audit", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/audit got %d", resp.StatusCode)
	}
	var audit map[string]any
	decodeBody(t, resp, &audit)
	if _, ok := audit["preos_readiness"]; !ok {
		t.Fatalf("expected preos_readiness in /api/audit")
	}
}
