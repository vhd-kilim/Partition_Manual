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
	"os"
	"path/filepath"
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

func TestAuthAndSecurityHeaders(t *testing.T) {
	_, baseURL, token := startTestServer(t, Options{Demo: true})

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

func TestStatusDisksAndAuditEndpoints(t *testing.T) {
	_, baseURL, token := startTestServer(t, Options{Demo: true, Scenario: "dualboot-win11-ubuntu"})

	// GET /api/status
	var status map[string]any
	resp := doAPI(t, http.MethodGet, baseURL+"/api/status", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/status got %d", resp.StatusCode)
	}
	decodeBody(t, resp, &status)
	if status["mode"] != "simulation" {
		t.Errorf("mode = %v, want simulation", status["mode"])
	}
	if status["active_disk_id"] != "dualboot-win11-ubuntu" {
		t.Errorf("active_disk_id = %v, want dualboot-win11-ubuntu", status["active_disk_id"])
	}
	if status["demo_available"] != true {
		t.Errorf("demo_available = %v, want true", status["demo_available"])
	}
	if status["version"] != "test-1.0" {
		t.Errorf("version = %v, want test-1.0", status["version"])
	}

	// GET /api/disks
	var disksResp struct {
		Mode         string       `json:"mode"`
		Disks        []model.Disk `json:"disks"`
		ActiveDiskID string       `json:"active_disk_id"`
	}
	resp = doAPI(t, http.MethodGet, baseURL+"/api/disks", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/disks got %d", resp.StatusCode)
	}
	decodeBody(t, resp, &disksResp)
	if disksResp.Mode != "simulation" || len(disksResp.Disks) != 4 {
		t.Fatalf("unexpected /api/disks response: mode=%q len=%d", disksResp.Mode, len(disksResp.Disks))
	}

	// GET /api/audit
	var audit map[string]any
	resp = doAPI(t, http.MethodGet, baseURL+"/api/audit?disk_id=fragmented-nvme-4kn", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/audit got %d", resp.StatusCode)
	}
	decodeBody(t, resp, &audit)
	if audit["schema_version"] != "1.0" {
		t.Errorf("schema_version = %v, want 1.0", audit["schema_version"])
	}
	ssdHealth, ok := audit["ssd_health"].(map[string]any)
	if !ok {
		t.Fatalf("missing ssd_health object in audit report")
	}
	if ssdHealth["is_ssd"] != true {
		t.Errorf("ssd_health.is_ssd = %v, want true", ssdHealth["is_ssd"])
	}
	if mis, _ := ssdHealth["misaligned_partitions"].([]any); len(mis) == 0 {
		t.Errorf("expected misaligned_partitions for fragmented-nvme-4kn, got %v", ssdHealth["misaligned_partitions"])
	}
}

func TestScenariosLoadAndTransferReorgPlan(t *testing.T) {
	_, baseURL, token := startTestServer(t, Options{Demo: true})

	// 1. Load simulation scenario
	var simResp struct {
		Mode  string       `json:"mode"`
		Disk  model.Disk   `json:"disk"`
		Disks []model.Disk `json:"disks"`
	}
	resp := doAPI(t, http.MethodPost, baseURL+"/api/scenarios/load", token, map[string]any{
		"scenario":   "dualboot-win11-ubuntu",
		"real_image": false,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("load simulation scenario got %d", resp.StatusCode)
	}
	decodeBody(t, resp, &simResp)
	if simResp.Mode != "simulation" || simResp.Disk.ID != "dualboot-win11-ubuntu" {
		t.Fatalf("unexpected simulation load response: mode=%q disk=%q", simResp.Mode, simResp.Disk.ID)
	}

	// 2. Plan transfer Win11 -> Ubuntu across WinRE
	var plan model.Plan
	resp = doAPI(t, http.MethodPost, baseURL+"/api/plan/transfer", token, map[string]any{
		"disk_id":                        "dualboot-win11-ubuntu",
		"source_partition_id":            "p-win11",
		"target_partition_id":            "p-ubuntu",
		"amount_bytes":                   uint64(40) * 1024 * 1024 * 1024,
		"use_existing_free_first":        true,
		"allow_moving_system_partitions": true,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("plan transfer got %d: %s", resp.StatusCode, string(raw))
	}
	decodeBody(t, resp, &plan)
	if !plan.Verified {
		t.Fatalf("expected verified plan, got false")
	}
	if !plan.Diagnosis.ReorganizationRequired {
		t.Fatalf("expected reorganization_required=true across WinRE, got false")
	}
	if plan.PlanHash == "" || len(plan.Operations) == 0 {
		t.Fatalf("expected non-empty plan hash and operations")
	}

	// 3. Verify plan endpoint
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

	// 4. Reject tampered plan_hash on apply
	resp = doAPI(t, http.MethodPost, baseURL+"/api/apply", token, map[string]any{
		"plan":      plan,
		"plan_hash": "tampered-hash",
	}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("tampered apply hash got %d, want 400", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 5. Load real 64 MiB .img scenario
	var imgResp struct {
		Mode      string     `json:"mode"`
		Disk      model.Disk `json:"disk"`
		ImagePath string     `json:"image_path"`
	}
	resp = doAPI(t, http.MethodPost, baseURL+"/api/scenarios/load", token, map[string]any{
		"scenario":   "dualboot-win11-ubuntu",
		"real_image": true,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("load real_image got %d: %s", resp.StatusCode, string(raw))
	}
	decodeBody(t, resp, &imgResp)
	if imgResp.Mode != "image" {
		t.Fatalf("expected mode=image, got %q", imgResp.Mode)
	}
	fi, err := os.Stat(imgResp.ImagePath)
	if err != nil {
		t.Fatalf("expected real image file at %q: %v", imgResp.ImagePath, err)
	}
	if fi.Size() != 64*1024*1024 {
		t.Fatalf("expected 64 MiB image, got %d bytes", fi.Size())
	}
}

func TestApplyRealImageAndSSEStream(t *testing.T) {
	_, baseURL, token := startTestServer(t, Options{Demo: true})

	// Create real 64 MiB dualboot image via API.
	var imgResp struct {
		Mode      string     `json:"mode"`
		Disk      model.Disk `json:"disk"`
		ImagePath string     `json:"image_path"`
	}
	resp := doAPI(t, http.MethodPost, baseURL+"/api/scenarios/load", token, map[string]any{
		"scenario":   "dualboot-win11-ubuntu",
		"real_image": true,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("load real_image got %d: %s", resp.StatusCode, string(raw))
	}
	decodeBody(t, resp, &imgResp)

	partByID := func(d model.Disk, id string) model.Partition {
		for _, p := range d.Partitions {
			if p.ID == id {
				return p
			}
		}
		t.Fatalf("partition %q not found in disk %q", id, d.ID)
		return model.Partition{}
	}

	origWin11 := partByID(imgResp.Disk, "p-win11")
	origWinRE := partByID(imgResp.Disk, "p-winre")
	origUbuntu := partByID(imgResp.Disk, "p-ubuntu")

	const transferBytes uint64 = 8 * 1024 * 1024 // 8 MiB (exceeds ~5 MiB trailing gap, forcing WinRE relocation)

	// Generate transfer plan from Win11 -> Ubuntu (without using existing free first, so Win11 definitely shrinks by 8 MiB).
	var plan model.Plan
	resp = doAPI(t, http.MethodPost, baseURL+"/api/plan/transfer", token, map[string]any{
		"disk_id":                        imgResp.Disk.ID,
		"source_partition_id":            "p-win11",
		"target_partition_id":            "p-ubuntu",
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

	// Apply plan.
	var applyResp struct {
		JobID string `json:"job_id"`
	}
	resp = doAPI(t, http.MethodPost, baseURL+"/api/apply", token, map[string]any{
		"plan":      plan,
		"plan_hash": plan.PlanHash,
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
	newWin11 := partByID(updated, "p-win11")
	newWinRE := partByID(updated, "p-winre")
	newUbuntu := partByID(updated, "p-ubuntu")
	plannedWinRE := partByID(plan.AfterDisk, "p-winre")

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
	if newWinRE.Alignment != model.Align1MiB || newUbuntu.Alignment != model.Align1MiB {
		t.Errorf("expected 1 MiB alignment after apply, got winre=%s ubuntu=%s", newWinRE.Alignment, newUbuntu.Alignment)
	}
}

func TestOpenImageEndpoint(t *testing.T) {
	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "custom.img")
	if _, err := engine.CreateTestDiskImage(imgPath, "fragmented-nvme-4kn"); err != nil {
		t.Fatalf("CreateTestDiskImage failed: %v", err)
	}

	_, baseURL, token := startTestServer(t, Options{Demo: true})

	// Reject non-.img/.raw extension
	badPath := filepath.Join(tmpDir, "notes.txt")
	if err := os.WriteFile(badPath, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write bad file: %v", err)
	}
	resp := doAPI(t, http.MethodPost, baseURL+"/api/image/open", token, map[string]any{"path": badPath}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for .txt file, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Open real 4Kn image
	var openResp struct {
		Mode      string     `json:"mode"`
		Disk      model.Disk `json:"disk"`
		ImagePath string     `json:"image_path"`
	}
	resp = doAPI(t, http.MethodPost, baseURL+"/api/image/open", token, map[string]any{"path": imgPath}, nil)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("/api/image/open got %d: %s", resp.StatusCode, string(raw))
	}
	decodeBody(t, resp, &openResp)
	if openResp.Mode != "image" {
		t.Errorf("mode = %q, want image", openResp.Mode)
	}
	if openResp.Disk.LogicalSectorSize != 4096 {
		t.Errorf("logical sector size = %d, want 4096", openResp.Disk.LogicalSectorSize)
	}
	if len(openResp.Disk.Partitions) != 5 {
		t.Errorf("expected 5 partitions in 4Kn image, got %d", len(openResp.Disk.Partitions))
	}
}
