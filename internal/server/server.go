package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

//go:embed ui/*
var uiFS embed.FS

const (
	defaultScenario      = "dualboot-win11-ubuntu"
	maxSmallBodyBytes    = 1 << 20 // 1 MiB
	maxPlanBodyBytes     = 4 << 20 // 4 MiB
	maxBufferedJobEvents = 512
	tokenByteLen         = 32
	confirmPhrase        = "CONFIRMAR"
)

// Options configures the local loopback HTTP server and initial disk mode.
type Options struct {
	Port      int
	Demo      bool
	Scenario  string
	ImagePath string
	Version   string
}

type jobState struct {
	mu          sync.Mutex
	id          string
	events      []model.ProgressEvent
	subscribers map[chan model.ProgressEvent]struct{}
	done        bool
	cancel      context.CancelFunc
}

func newJobState(id string, cancel context.CancelFunc) *jobState {
	return &jobState{
		id:          id,
		events:      make([]model.ProgressEvent, 0, 32),
		subscribers: make(map[chan model.ProgressEvent]struct{}),
		cancel:      cancel,
	}
}

func (j *jobState) publish(ev model.ProgressEvent) {
	j.mu.Lock()
	if j.done {
		j.mu.Unlock()
		return
	}
	if len(j.events) < maxBufferedJobEvents || ev.Done {
		j.events = append(j.events, ev)
	} else {
		// Preserve the earliest and latest events when capped.
		copy(j.events[1:], j.events[2:])
		j.events[len(j.events)-1] = ev
	}
	if ev.Done {
		j.done = true
	}
	subs := make([]chan model.ProgressEvent, 0, len(j.subscribers))
	for ch := range j.subscribers {
		subs = append(subs, ch)
	}
	j.mu.Unlock()

	for _, ch := range subs {
		if ev.Done {
			select {
			case ch <- ev:
			case <-time.After(2 * time.Second):
			}
			continue
		}
		select {
		case ch <- ev:
		default:
		}
	}

	if ev.Done {
		j.mu.Lock()
		for ch := range j.subscribers {
			close(ch)
			delete(j.subscribers, ch)
		}
		j.mu.Unlock()
	}
}

func (j *jobState) subscribe() ([]model.ProgressEvent, <-chan model.ProgressEvent, func()) {
	j.mu.Lock()
	backlog := make([]model.ProgressEvent, len(j.events))
	copy(backlog, j.events)
	if j.done {
		j.mu.Unlock()
		return backlog, nil, func() {}
	}
	ch := make(chan model.ProgressEvent, 64)
	j.subscribers[ch] = struct{}{}
	j.mu.Unlock()

	unsubscribe := func() {
		j.mu.Lock()
		if _, ok := j.subscribers[ch]; ok {
			delete(j.subscribers, ch)
			close(ch)
		}
		j.mu.Unlock()
	}
	return backlog, ch, unsubscribe
}

// Server serves the embedded Portuguese web GUI and authenticated loopback REST/SSE API.
type Server struct {
	mu              sync.RWMutex
	opts            Options
	token           string
	version         string
	mode            string // "simulation", "image", "physical"
	disks           []model.Disk
	activeDiskID    string
	activeScenario  string
	imagePath       string
	lastPlan        *model.Plan
	jobs            map[string]*jobState
	activeJobID     string
	createdTempDirs []string

	httpServer *http.Server
	listener   net.Listener
	addr       string
	port       int
	url        string

	handler http.Handler
	wg      sync.WaitGroup
}

// New initializes a Server, selects the initial operating mode, and generates a
// 32-byte cryptographically random session token.
func New(opts Options) (*Server, error) {
	tok, err := generateToken()
	if err != nil {
		return nil, fmt.Errorf("server: falha ao gerar token de sessão: %w", err)
	}

	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = "dev"
	}
	scenario := strings.TrimSpace(opts.Scenario)
	if scenario == "" {
		scenario = defaultScenario
	}

	s := &Server{
		opts:    opts,
		token:   tok,
		version: version,
		jobs:    make(map[string]*jobState),
	}

	if err := s.initMode(scenario); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	s.registerRoutes(mux)
	s.handler = s.withSecurityHeaders(s.withLoopbackAndOriginCheck(mux))

	return s, nil
}

func (s *Server) initMode(scenario string) error {
	if strings.TrimSpace(s.opts.ImagePath) != "" {
		absPath, disk, err := openAndProbeImage(s.opts.ImagePath, "image-0")
		if err != nil {
			return err
		}
		s.mode = "image"
		s.imagePath = absPath
		s.activeScenario = ""
		s.disks = []model.Disk{*disk}
		s.activeDiskID = disk.ID
		return nil
	}

	if s.opts.Demo || !win32.WindowsSupported() || !win32.IsAdmin() {
		demoDisks := engine.GetDemoDisks()
		activeID := selectScenarioDiskID(demoDisks, scenario)
		s.mode = "simulation"
		s.disks = demoDisks
		s.activeDiskID = activeID
		s.activeScenario = activeID
		return nil
	}

	disks, err := win32.EnumerateDisks()
	if err != nil {
		return fmt.Errorf("server: falha ao enumerar discos físicos: %w", err)
	}
	s.mode = "physical"
	s.disks = disks
	if len(disks) > 0 {
		s.activeDiskID = disks[0].ID
	}
	return nil
}

func selectScenarioDiskID(disks []model.Disk, scenario string) string {
	for _, d := range disks {
		if d.ID == scenario {
			return d.ID
		}
	}
	if len(disks) > 0 {
		return disks[0].ID
	}
	return ""
}

func generateToken() (string, error) {
	buf := make([]byte, tokenByteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func generateJobID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("job-%d", time.Now().UnixNano())
	}
	return "job-" + hex.EncodeToString(buf)
}

// Start binds strictly to 127.0.0.1:<Port> (ephemeral when 0), launches the HTTP server
// in a background goroutine, and returns the authenticated local URL.
func (s *Server) Start() (string, error) {
	s.mu.Lock()
	if s.httpServer != nil {
		url := s.url
		s.mu.Unlock()
		return url, nil
	}
	listenAddr := fmt.Sprintf("127.0.0.1:%d", s.opts.Port)
	ln, err := net.Listen("tcp4", listenAddr)
	if err != nil {
		s.mu.Unlock()
		return "", fmt.Errorf("server: falha ao escutar em %s: %w", listenAddr, err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		s.mu.Unlock()
		return "", errors.New("server: endereço de escuta inesperado")
	}
	s.listener = ln
	s.port = tcpAddr.Port
	s.addr = ln.Addr().String()
	s.url = fmt.Sprintf("http://127.0.0.1:%d/?token=%s", s.port, s.token)
	s.httpServer = &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	srv := s.httpServer
	url := s.url
	s.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()

	return url, nil
}

// URL returns the authenticated loopback URL of the running server.
func (s *Server) URL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.url
}

// Token returns the session authentication token.
func (s *Server) Token() string {
	return s.token
}

// Addr returns the bound TCP address (host:port) of the server.
func (s *Server) Addr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.addr
}

// Shutdown gracefully stops the HTTP server, cancels active background jobs,
// waits for jobs to settle within ctx, and removes temporary image directories
// created by POST /api/scenarios/load.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	srv := s.httpServer
	s.httpServer = nil
	cancels := make([]context.CancelFunc, 0, len(s.jobs))
	for _, j := range s.jobs {
		j.mu.Lock()
		if !j.done && j.cancel != nil {
			cancels = append(cancels, j.cancel)
		}
		j.mu.Unlock()
	}
	tempDirs := append([]string(nil), s.createdTempDirs...)
	s.createdTempDirs = nil
	s.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	var srvErr error
	if srv != nil {
		srvErr = srv.Shutdown(ctx)
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		for _, dir := range tempDirs {
			_ = os.RemoveAll(dir)
		}
	case <-ctx.Done():
		if srvErr == nil {
			srvErr = ctx.Err()
		}
	}

	return srvErr
}

func (s *Server) registerRoutes(mux *http.ServeMux) {
	// Authenticated REST API routes
	mux.HandleFunc("GET /api/status", s.requireToken(false, s.handleStatus))
	mux.HandleFunc("GET /api/disks", s.requireToken(false, s.handleDisks))
	mux.HandleFunc("POST /api/scenarios/load", s.requireToken(false, s.handleLoadScenario))
	mux.HandleFunc("POST /api/image/open", s.requireToken(false, s.handleOpenImage))
	mux.HandleFunc("POST /api/elevate", s.requireToken(false, s.handleElevate))
	mux.HandleFunc("POST /api/plan/transfer", s.requireToken(false, s.handlePlanTransfer))
	mux.HandleFunc("POST /api/plan/resize", s.requireToken(false, s.handlePlanResize))
	mux.HandleFunc("POST /api/plan/compact", s.requireToken(false, s.handlePlanCompact))
	mux.HandleFunc("POST /api/plan/move", s.requireToken(false, s.handlePlanMove))
	mux.HandleFunc("POST /api/plan/verify", s.requireToken(false, s.handlePlanVerify))
	mux.HandleFunc("POST /api/apply", s.requireToken(false, s.handleApply))
	mux.HandleFunc("GET /api/jobs/{id}/events", s.requireToken(true, s.handleJobEvents))
	mux.HandleFunc("GET /api/audit", s.requireToken(false, s.handleAudit))

	// Reject any unknown /api/* route with JSON 404 (still token-checked).
	mux.HandleFunc("/api/", s.requireToken(false, func(w http.ResponseWriter, r *http.Request) {
		writeJSONError(w, http.StatusNotFound, "Endpoint da API não encontrado.")
	}))

	// Embedded UI static assets
	sub, err := fs.Sub(uiFS, "ui")
	if err != nil {
		panic(fmt.Sprintf("server: embedded ui missing: %v", err))
	}
	fileServer := http.FileServer(http.FS(sub))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			data, readErr := fs.ReadFile(sub, "index.html")
			if readErr != nil {
				http.Error(w, "interface indisponível", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(data)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		fileServer.ServeHTTP(w, r)
	})
}

func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set(
			"Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'",
		)
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withLoopbackAndOriginCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			writeJSONError(w, http.StatusForbidden, "Acesso negado: cabeçalho Host fora de loopback.")
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			s.mu.RLock()
			port := s.port
			s.mu.RUnlock()
			if !isSameLoopbackOrigin(origin, r.Host, port) {
				writeJSONError(w, http.StatusForbidden, "Acesso negado: origem cruzada não permitida.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHost(hostPort string) bool {
	if hostPort == "" {
		return false
	}
	host := hostPort
	if h, p, err := net.SplitHostPort(hostPort); err == nil {
		host = h
		if p != "" {
			pn, convErr := strconv.Atoi(p)
			if convErr != nil || pn < 1 || pn > 65535 {
				return false
			}
		}
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func isSameLoopbackOrigin(origin, reqHost string, boundPort int) bool {
	const httpPrefix = "http://"
	if !strings.HasPrefix(strings.ToLower(origin), httpPrefix) {
		return false
	}
	rest := origin[len(httpPrefix):]
	if strings.ContainsAny(rest, "/?#") {
		return false
	}
	if !isLoopbackHost(rest) {
		return false
	}
	if !strings.EqualFold(rest, reqHost) {
		return false
	}
	if boundPort > 0 {
		_, p, err := net.SplitHostPort(rest)
		if err != nil {
			return boundPort == 80
		}
		return p == strconv.Itoa(boundPort)
	}
	return true
}

func (s *Server) requireToken(allowQuery bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		provided := extractToken(r, allowQuery)
		if provided == "" || !tokensEqual(provided, s.token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="partition-manual"`)
			writeJSONError(w, http.StatusUnauthorized, "Token de sessão ausente ou inválido. Abra a URL impressa pelo Partition Manual.")
			return
		}
		next(w, r)
	}
}

func extractToken(r *http.Request, allowQuery bool) string {
	if tok := strings.TrimSpace(r.Header.Get("X-Session-Token")); tok != "" {
		return tok
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		if tok := strings.TrimSpace(auth[7:]); tok != "" {
			return tok
		}
	}
	if allowQuery {
		if tok := strings.TrimSpace(r.URL.Query().Get("token")); tok != "" {
			return tok
		}
	}
	return ""
}

func tokensEqual(a, b string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// --- API handlers ---

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	resp := map[string]any{
		"os":                runtime.GOOS,
		"is_admin":          win32.IsAdmin(),
		"mode":              s.mode,
		"windows_supported": win32.WindowsSupported(),
		"version":           s.version,
		"active_disk_id":    s.activeDiskID,
		"active_scenario":   s.activeScenario,
		"image_path":        s.imagePath,
		"demo_available":    true,
	}
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDisks(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	disks := cloneDisks(s.disks)
	mode := s.mode
	activeID := s.activeDiskID
	s.mu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"mode":           mode,
		"disks":          disks,
		"active_disk_id": activeID,
	})
}

type loadScenarioRequest struct {
	Scenario  string `json:"scenario"`
	RealImage bool   `json:"real_image"`
}

func (s *Server) handleLoadScenario(w http.ResponseWriter, r *http.Request) {
	var req loadScenarioRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	scenario := strings.TrimSpace(req.Scenario)
	if scenario == "" {
		scenario = defaultScenario
	}
	if !isValidScenarioName(scenario) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Cenário desconhecido: %q.", scenario))
		return
	}

	s.mu.RLock()
	if s.activeJobID != "" {
		s.mu.RUnlock()
		writeJSONError(w, http.StatusConflict, "Aguarde a conclusão da operação em andamento antes de trocar o cenário.")
		return
	}
	s.mu.RUnlock()

	if req.RealImage {
		tmpDir, err := os.MkdirTemp("", "partition-manual-*")
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Falha ao criar diretório temporário: %v", err))
			return
		}
		imgPath := filepath.Join(tmpDir, scenario+".img")
		disk, err := engine.CreateTestDiskImage(imgPath, scenario)
		if err != nil {
			_ = os.RemoveAll(tmpDir)
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Falha ao criar imagem real: %v", err))
			return
		}

		s.mu.Lock()
		s.createdTempDirs = append(s.createdTempDirs, tmpDir)
		s.mode = "image"
		s.imagePath = imgPath
		s.activeScenario = scenario
		s.disks = []model.Disk{disk.Clone()}
		s.activeDiskID = disk.ID
		s.lastPlan = nil
		disksCopy := cloneDisks(s.disks)
		s.mu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"mode":       "image",
			"disk":       disk,
			"disks":      disksCopy,
			"image_path": imgPath,
		})
		return
	}

	demoDisks := engine.GetDemoDisks()
	var selected *model.Disk
	for i := range demoDisks {
		if demoDisks[i].ID == scenario {
			d := demoDisks[i].Clone()
			selected = &d
			break
		}
	}
	if selected == nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Cenário de simulação não encontrado: %q.", scenario))
		return
	}

	s.mu.Lock()
	s.mode = "simulation"
	s.imagePath = ""
	s.activeScenario = scenario
	s.disks = cloneDisks(demoDisks)
	s.activeDiskID = selected.ID
	s.lastPlan = nil
	disksCopy := cloneDisks(s.disks)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"mode":  "simulation",
		"disk":  selected,
		"disks": disksCopy,
	})
}

func isValidScenarioName(name string) bool {
	switch name {
	case "dualboot-win11-ubuntu", "dual-windows-10-11", "fragmented-nvme-4kn", "win-right-of-linux":
		return true
	default:
		return false
	}
}

type openImageRequest struct {
	Path string `json:"path"`
}

func (s *Server) handleOpenImage(w http.ResponseWriter, r *http.Request) {
	var req openImageRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	path := strings.TrimSpace(req.Path)
	if path == "" {
		writeJSONError(w, http.StatusBadRequest, "Informe o caminho de uma imagem .img ou .raw.")
		return
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext != ".img" && ext != ".raw" {
		writeJSONError(w, http.StatusBadRequest, "Apenas arquivos de imagem com extensão .img ou .raw são aceitos.")
		return
	}

	s.mu.RLock()
	if s.activeJobID != "" {
		s.mu.RUnlock()
		writeJSONError(w, http.StatusConflict, "Aguarde a conclusão da operação em andamento antes de abrir outra imagem.")
		return
	}
	s.mu.RUnlock()

	absPath, disk, err := openAndProbeImage(path, "image-0")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	s.mode = "image"
	s.imagePath = absPath
	s.activeScenario = ""
	s.disks = []model.Disk{disk.Clone()}
	s.activeDiskID = disk.ID
	s.lastPlan = nil
	disksCopy := cloneDisks(s.disks)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"mode":       "image",
		"disk":       disk,
		"disks":      disksCopy,
		"image_path": absPath,
	})
}

func (s *Server) handleElevate(w http.ResponseWriter, r *http.Request) {
	if err := win32.RelaunchElevated(); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, win32.ErrNotWindows) {
			status = http.StatusNotImplemented
		}
		writeJSON(w, status, map[string]any{
			"ok":        false,
			"elevating": false,
			"error":     err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"elevating": true,
		"message":   "Solicitação de elevação UAC enviada.",
	})
}

type transferAPIRequest struct {
	DiskID string `json:"disk_id"`
	model.TransferRequest
}

func (s *Server) handlePlanTransfer(w http.ResponseWriter, r *http.Request) {
	var req transferAPIRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	disk, err := s.findDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	plan, err := planner.PlanTransfer(disk, req.TransferRequest)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.storePlan(plan)
	writeJSON(w, http.StatusOK, plan)
}

type resizeAPIRequest struct {
	DiskID string `json:"disk_id"`
	model.ResizeRequest
}

func (s *Server) handlePlanResize(w http.ResponseWriter, r *http.Request) {
	var req resizeAPIRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	disk, err := s.findDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	plan, err := planner.PlanResize(disk, req.ResizeRequest)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.storePlan(plan)
	writeJSON(w, http.StatusOK, plan)
}

type compactAPIRequest struct {
	DiskID string `json:"disk_id"`
	model.CompactRequest
}

func (s *Server) handlePlanCompact(w http.ResponseWriter, r *http.Request) {
	var req compactAPIRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	disk, err := s.findDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	plan, err := planner.PlanCompact(disk, req.CompactRequest)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.storePlan(plan)
	writeJSON(w, http.StatusOK, plan)
}

type moveAPIRequest struct {
	DiskID string `json:"disk_id"`
	model.MoveRequest
}

func (s *Server) handlePlanMove(w http.ResponseWriter, r *http.Request) {
	var req moveAPIRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	disk, err := s.findDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	plan, err := planner.PlanMove(disk, req.MoveRequest)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.storePlan(plan)
	writeJSON(w, http.StatusOK, plan)
}

func (s *Server) handlePlanVerify(w http.ResponseWriter, r *http.Request) {
	var plan model.Plan
	if err := decodeJSON(w, r, maxPlanBodyBytes, &plan); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Plano inválido: %v", err))
		return
	}
	err := planner.VerifyPlan(&plan)
	resp := map[string]any{
		"verified":      plan.Verified,
		"plan_hash":     plan.PlanHash,
		"safety_checks": plan.SafetyChecks,
	}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

type applyRequest struct {
	Plan         model.Plan `json:"plan"`
	PlanHash     string     `json:"plan_hash"`
	ConfirmText  string     `json:"confirm_text,omitempty"`
	AllowOffline bool       `json:"allow_offline,omitempty"`
}

func (s *Server) handleApply(w http.ResponseWriter, r *http.Request) {
	var req applyRequest
	if err := decodeJSON(w, r, maxPlanBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição de aplicação inválida: %v", err))
		return
	}

	plan := req.Plan
	if err := planner.VerifyPlan(&plan); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Plano rejeitado pela verificação formal: %v", err))
		return
	}
	if req.PlanHash == "" || subtle.ConstantTimeCompare([]byte(plan.PlanHash), []byte(req.PlanHash)) != 1 {
		writeJSONError(w, http.StatusBadRequest, "Hash do plano divergente. Gere e revise o plano novamente antes de aplicar.")
		return
	}
	if plan.ExecutionMode == model.ExecOfflinePreOSRequired && !req.AllowOffline {
		writeJSONError(w, http.StatusBadRequest, "Este plano exige execução offline Pré-OS (WinPE). Marque a confirmação de modo offline para prosseguir.")
		return
	}

	s.mu.Lock()
	if s.activeJobID != "" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "Já existe uma operação em execução. Aguarde a conclusão.")
		return
	}
	mode := s.mode
	imagePath := s.imagePath
	disk, diskErr := s.findDiskLocked(plan.DiskID)
	if diskErr != nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, diskErr.Error())
		return
	}
	if mode == "physical" && !strings.EqualFold(strings.TrimSpace(req.ConfirmText), confirmPhrase) {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Para modificar um disco físico, digite exatamente %s.", confirmPhrase))
		return
	}
	if mode == "image" && imagePath == "" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, "Nenhuma imagem .img está aberta no modo imagem.")
		return
	}

	jobID := generateJobID()
	jobCtx, jobCancel := context.WithCancel(context.Background())
	job := newJobState(jobID, jobCancel)
	s.jobs[jobID] = job
	s.activeJobID = jobID
	s.activeDiskID = disk.ID
	planCopy := clonePlan(&plan)
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer jobCancel()
		defer func() {
			s.mu.Lock()
			if s.activeJobID == jobID {
				s.activeJobID = ""
			}
			s.mu.Unlock()
		}()

		switch mode {
		case "physical":
			s.runPhysicalJob(jobCtx, job, disk, planCopy, req.AllowOffline)
		case "image":
			s.runImageJob(jobCtx, job, imagePath, disk, planCopy, req.AllowOffline)
		default:
			s.runSimulatedJob(jobCtx, job, disk, planCopy)
		}
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"job_id": jobID,
	})
}

func (s *Server) runPhysicalJob(ctx context.Context, job *jobState, disk model.Disk, plan *model.Plan, allowOffline bool) {
	totalSteps := len(plan.Operations)
	job.publish(model.ProgressEvent{
		JobID:      job.id,
		TotalSteps: totalSteps,
		Phase:      "opening",
		Message:    fmt.Sprintf("Abrindo disco físico %d (%s)...", disk.DiskNumber, disk.Model),
	})

	dev, err := win32.OpenPhysicalDisk(disk.DiskNumber, true)
	if err != nil {
		job.publish(model.ProgressEvent{
			JobID:      job.id,
			TotalSteps: totalSteps,
			Phase:      "error",
			Message:    fmt.Sprintf("Falha ao abrir disco físico: %v", err),
			Error:      err.Error(),
			Done:       true,
		})
		return
	}
	defer func() { _ = dev.Close() }()

	journalPath := defaultJournalPath(plan.PlanID, job.id)
	_, execErr := engine.ExecutePlan(ctx, dev, plan, engine.ExecOptions{
		JournalPath:           journalPath,
		AllowOfflineExecution: allowOffline,
		OnProgress: func(ev model.ProgressEvent) {
			ev.JobID = job.id
			if !ev.Done {
				job.publish(ev)
			}
		},
	})
	if execErr != nil {
		job.publish(model.ProgressEvent{
			JobID:      job.id,
			TotalSteps: totalSteps,
			Phase:      "error",
			Message:    fmt.Sprintf("Falha na execução: %v", execErr),
			Error:      execErr.Error(),
			Done:       true,
		})
		return
	}

	if refreshed, enumErr := win32.EnumerateDisks(); enumErr == nil {
		s.mu.Lock()
		s.disks = refreshed
		s.lastPlan = nil
		s.mu.Unlock()
	}

	job.publish(model.ProgressEvent{
		JobID:       job.id,
		StepNumber:  totalSteps,
		TotalSteps:  totalSteps,
		Phase:       "done",
		Percent:     100,
		StepPercent: 100,
		BytesCopied: plan.TotalBytesToCopy,
		TotalBytes:  plan.TotalBytesToCopy,
		Message:     "Operação concluída com sucesso no disco físico.",
		Done:        true,
	})
}

func (s *Server) runImageJob(ctx context.Context, job *jobState, imagePath string, prevDisk model.Disk, plan *model.Plan, allowOffline bool) {
	totalSteps := len(plan.Operations)
	job.publish(model.ProgressEvent{
		JobID:      job.id,
		TotalSteps: totalSteps,
		Phase:      "opening",
		Message:    fmt.Sprintf("Abrindo imagem %s...", filepath.Base(imagePath)),
	})

	dev, err := engine.OpenFileDevice(imagePath, prevDisk.LogicalSectorSize, false)
	if err != nil {
		job.publish(model.ProgressEvent{
			JobID:      job.id,
			TotalSteps: totalSteps,
			Phase:      "error",
			Message:    fmt.Sprintf("Falha ao abrir imagem: %v", err),
			Error:      err.Error(),
			Done:       true,
		})
		return
	}

	chunkSize := uint64(512 * 1024)
	if prevDisk.LogicalSectorSize > 0 && chunkSize%prevDisk.LogicalSectorSize != 0 {
		chunkSize = prevDisk.LogicalSectorSize * 128
	}
	journalPath := filepath.Join(filepath.Dir(imagePath), fmt.Sprintf(".journal-%s.json", job.id))
	if !s.isCreatedTempDir(filepath.Dir(imagePath)) {
		journalPath = defaultJournalPath(plan.PlanID, job.id)
	}

	_, execErr := engine.ExecutePlan(ctx, dev, plan, engine.ExecOptions{
		JournalPath:           journalPath,
		ChunkSize:             chunkSize,
		CheckpointEveryBytes:  1024 * 1024,
		AllowOfflineExecution: allowOffline,
		OnProgress: func(ev model.ProgressEvent) {
			ev.JobID = job.id
			if !ev.Done {
				job.publish(ev)
			}
		},
	})
	_ = dev.Close()
	if execErr != nil {
		job.publish(model.ProgressEvent{
			JobID:      job.id,
			TotalSteps: totalSteps,
			Phase:      "error",
			Message:    fmt.Sprintf("Falha ao aplicar plano na imagem: %v", execErr),
			Error:      execErr.Error(),
			Done:       true,
		})
		return
	}

	// Re-read the real GPT/MBR layout from disk and preserve logical OS metadata.
	updated, readErr := rereadImageWithMetadata(imagePath, prevDisk)
	if readErr != nil {
		job.publish(model.ProgressEvent{
			JobID:      job.id,
			TotalSteps: totalSteps,
			Phase:      "error",
			Message:    fmt.Sprintf("Plano aplicado, mas falhou ao reler a imagem: %v", readErr),
			Error:      readErr.Error(),
			Done:       true,
		})
		return
	}

	s.mu.Lock()
	s.replaceDiskLocked(*updated)
	s.lastPlan = nil
	s.mu.Unlock()

	job.publish(model.ProgressEvent{
		JobID:       job.id,
		StepNumber:  totalSteps,
		TotalSteps:  totalSteps,
		Phase:       "done",
		Percent:     100,
		StepPercent: 100,
		BytesCopied: plan.TotalBytesToCopy,
		TotalBytes:  plan.TotalBytesToCopy,
		Message:     "Plano aplicado e tabela de partições relida da imagem .img.",
		Done:        true,
	})
}

func (s *Server) runSimulatedJob(ctx context.Context, job *jobState, disk model.Disk, plan *model.Plan) {
	ops := plan.Operations
	totalSteps := len(ops)
	totalBytes := plan.TotalBytesToCopy

	if totalSteps == 0 {
		s.mu.Lock()
		after := finalizeDiskState(plan.AfterDisk)
		s.replaceDiskLocked(after)
		s.lastPlan = nil
		s.mu.Unlock()

		job.publish(model.ProgressEvent{
			JobID:       job.id,
			StepNumber:  0,
			TotalSteps:  0,
			Phase:       "done",
			Percent:     100,
			StepPercent: 100,
			Message:     "Nenhuma alteração necessária no layout.",
			Done:        true,
		})
		return
	}

	var copiedBefore uint64
	for i, op := range ops {
		select {
		case <-ctx.Done():
			job.publish(model.ProgressEvent{
				JobID:      job.id,
				StepNumber: op.StepNumber,
				TotalSteps: totalSteps,
				Phase:      "canceled",
				Message:    "Operação cancelada.",
				Error:      ctx.Err().Error(),
				Done:       true,
			})
			return
		default:
		}

		subSteps := 1
		if op.Type == model.OpMove {
			subSteps = 4
		}
		for sIdx := 1; sIdx <= subSteps; sIdx++ {
			stepPct := float64(sIdx) / float64(subSteps) * 100.0
			curCopied := copiedBefore
			if op.Type == model.OpMove {
				curCopied += op.BytesToCopy * uint64(sIdx) / uint64(subSteps)
			}
			var pct float64
			if totalBytes > 0 {
				pct = float64(curCopied) / float64(totalBytes) * 100.0
			} else {
				pct = (float64(i) + stepPct/100.0) / float64(totalSteps) * 100.0
			}
			if pct > 99.5 {
				pct = 99.5
			}

			phase := "applying"
			msg := describeSimulatedOp(op)
			if op.Type == model.OpMove {
				phase = "copying"
				msg = fmt.Sprintf("Movendo %s (%s) — %.0f%%", op.PartitionLabel, copyDirLabel(op.CopyDirection), stepPct)
			}
			job.publish(model.ProgressEvent{
				JobID:          job.id,
				StepNumber:     op.StepNumber,
				TotalSteps:     totalSteps,
				OperationType:  op.Type,
				PartitionLabel: op.PartitionLabel,
				Phase:          phase,
				Percent:        pct,
				StepPercent:    stepPct,
				BytesCopied:    curCopied,
				TotalBytes:     totalBytes,
				SpeedMBps:      simulatedSpeedMBps(disk),
				Message:        msg,
			})
			select {
			case <-ctx.Done():
				job.publish(model.ProgressEvent{
					JobID:      job.id,
					StepNumber: op.StepNumber,
					TotalSteps: totalSteps,
					Phase:      "canceled",
					Message:    "Operação cancelada.",
					Error:      ctx.Err().Error(),
					Done:       true,
				})
				return
			case <-time.After(45 * time.Millisecond):
			}
		}
		if op.Type == model.OpMove {
			copiedBefore += op.BytesToCopy
		}
	}

	if len(plan.TrimRangesAfterCommit) > 0 && disk.IsSSD && disk.TrimSupported {
		job.publish(model.ProgressEvent{
			JobID:       job.id,
			StepNumber:  totalSteps,
			TotalSteps:  totalSteps,
			Phase:       "trim",
			Percent:     99.8,
			StepPercent: 100,
			BytesCopied: totalBytes,
			TotalBytes:  totalBytes,
			Message:     fmt.Sprintf("Emitindo TRIM/UNMAP em %d faixa(s) livre(s)...", len(plan.TrimRangesAfterCommit)),
		})
		time.Sleep(40 * time.Millisecond)
	}

	updated := finalizeDiskState(plan.AfterDisk)
	s.mu.Lock()
	s.replaceDiskLocked(updated)
	s.lastPlan = nil
	s.mu.Unlock()

	job.publish(model.ProgressEvent{
		JobID:       job.id,
		StepNumber:  totalSteps,
		TotalSteps:  totalSteps,
		Phase:       "done",
		Percent:     100,
		StepPercent: 100,
		BytesCopied: totalBytes,
		TotalBytes:  totalBytes,
		Message:     "Simulação concluída com sucesso. Layout atualizado na prévia.",
		Done:        true,
	})
}

func (s *Server) handleJobEvents(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	if jobID == "" {
		writeJSONError(w, http.StatusBadRequest, "Identificador de tarefa ausente.")
		return
	}

	s.mu.RLock()
	job, ok := s.jobs[jobID]
	s.mu.RUnlock()
	if !ok {
		writeJSONError(w, http.StatusNotFound, "Tarefa não encontrada.")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "Streaming SSE não suportado por este escritor.")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	backlog, ch, unsubscribe := job.subscribe()
	defer unsubscribe()

	writeEvent := func(ev model.ProgressEvent) bool {
		raw, err := json.Marshal(ev)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	for _, ev := range backlog {
		if !writeEvent(ev) {
			return
		}
		if ev.Done {
			return
		}
	}

	if ch == nil {
		return
	}

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			if !writeEvent(ev) {
				return
			}
			if ev.Done {
				return
			}
		}
	}
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	requestedDiskID := strings.TrimSpace(r.URL.Query().Get("disk_id"))
	s.mu.RLock()
	mode := s.mode
	activeScenario := s.activeScenario
	imagePath := s.imagePath
	version := s.version
	disk, err := s.findDiskLocked(requestedDiskID)
	var activePlan *model.Plan
	if s.lastPlan != nil && (err != nil || s.lastPlan.DiskID == disk.ID) {
		activePlan = clonePlan(s.lastPlan)
	}
	s.mu.RUnlock()

	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}

	diag := planner.DiagnoseDisk(disk)
	logSize := disk.LogicalSectorSize
	if logSize == 0 {
		logSize = 512
	}
	alignTargetBytes := disk.AlignSectors() * logSize
	misaligned := diag.MisalignedPartitionIDs
	if misaligned == nil {
		misaligned = []string{}
	}

	summaryNotes := buildAuditSummaryNotes(mode, disk, diag, activePlan)

	report := map[string]any{
		"schema_version": "1.0",
		"generated_at":   time.Now().UTC().Format(time.RFC3339),
		"mode":           mode,
		"environment": map[string]any{
			"os":                runtime.GOOS,
			"arch":              runtime.GOARCH,
			"is_admin":          win32.IsAdmin(),
			"windows_supported": win32.WindowsSupported(),
			"version":           version,
			"active_scenario":   activeScenario,
			"image_path":        imagePath,
		},
		"disk":              disk,
		"spacing_diagnosis": diag,
		"ssd_health": map[string]any{
			"is_ssd":                disk.IsSSD,
			"media_type":            disk.MediaType,
			"bus_type":              disk.BusType,
			"trim_supported":        disk.TrimSupported,
			"logical_sector_size":   logSize,
			"physical_sector_size":  disk.PhysicalSectorSize,
			"align_target_bytes":    alignTargetBytes,
			"misaligned_partitions": misaligned,
		},
		"active_plan":   activePlan,
		"summary_notes": summaryNotes,
	}

	writeJSON(w, http.StatusOK, report)
}

// --- Helpers ---

func (s *Server) findDisk(id string) (model.Disk, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.findDiskLocked(id)
}

func (s *Server) findDiskLocked(id string) (model.Disk, error) {
	target := strings.TrimSpace(id)
	if target == "" {
		target = s.activeDiskID
	}
	for _, d := range s.disks {
		if d.ID == target {
			return d.Clone(), nil
		}
	}
	if target == "" && len(s.disks) > 0 {
		return s.disks[0].Clone(), nil
	}
	return model.Disk{}, fmt.Errorf("disco %q não encontrado.", target)
}

func (s *Server) replaceDiskLocked(updated model.Disk) {
	for i := range s.disks {
		if s.disks[i].ID == updated.ID {
			s.disks[i] = updated.Clone()
			s.activeDiskID = updated.ID
			return
		}
	}
	s.disks = append(s.disks, updated.Clone())
	s.activeDiskID = updated.ID
}

func (s *Server) storePlan(plan *model.Plan) {
	s.mu.Lock()
	s.lastPlan = clonePlan(plan)
	s.mu.Unlock()
}

func (s *Server) isCreatedTempDir(dir string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	clean := filepath.Clean(dir)
	for _, d := range s.createdTempDirs {
		if filepath.Clean(d) == clean {
			return true
		}
	}
	return false
}

func openAndProbeImage(rawPath, defaultID string) (string, *model.Disk, error) {
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return "", nil, fmt.Errorf("caminho de imagem inválido: %v", err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return "", nil, fmt.Errorf("não foi possível acessar a imagem %q: %v", absPath, err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("o caminho %q não é um arquivo regular.", absPath)
	}
	if info.Size() == 0 {
		return "", nil, errors.New("o arquivo de imagem está vazio.")
	}

	f, err := os.Open(absPath)
	if err != nil {
		return "", nil, fmt.Errorf("falha ao abrir imagem para leitura: %v", err)
	}
	defer func() { _ = f.Close() }()

	sizeBytes := uint64(info.Size())
	sectorSize := detectImageSectorSize(f, sizeBytes)
	disk := model.Disk{
		ID:                 defaultID,
		DiskNumber:         0,
		Model:              filepath.Base(absPath),
		Serial:             "IMG-LOCAL",
		MediaType:          model.MediaVirtualImage,
		BusType:            model.BusVirtual,
		IsSSD:              false,
		TrimSupported:      false,
		LogicalSectorSize:  sectorSize,
		PhysicalSectorSize: sectorSize,
		TotalSectors:       sizeBytes / sectorSize,
		SizeBytes:          sizeBytes,
		IsSimulated:        true,
	}
	if err := table.ReadDiskLayout(f, &disk); err != nil {
		return "", nil, fmt.Errorf("falha ao ler tabela de partições da imagem: %v", err)
	}
	disk.RecomputeGaps()
	return absPath, &disk, nil
}

func detectImageSectorSize(r io.ReaderAt, sizeBytes uint64) uint64 {
	if sizeBytes%512 == 0 {
		if tt := table.DetectTableType(r, sizeBytes/512, 512); tt == model.TableGPT || tt == model.TableMBR {
			return 512
		}
	}
	if sizeBytes%4096 == 0 {
		if tt := table.DetectTableType(r, sizeBytes/4096, 4096); tt == model.TableGPT || tt == model.TableMBR {
			return 4096
		}
	}
	return 512
}

func rereadImageWithMetadata(path string, prev model.Disk) (*model.Disk, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	sectorSize := prev.LogicalSectorSize
	if sectorSize == 0 {
		sectorSize = detectImageSectorSize(f, uint64(info.Size()))
	}
	out := model.Disk{
		ID:                 prev.ID,
		DiskNumber:         prev.DiskNumber,
		Model:              prev.Model,
		Serial:             prev.Serial,
		MediaType:          prev.MediaType,
		BusType:            prev.BusType,
		IsSSD:              prev.IsSSD,
		TrimSupported:      prev.TrimSupported,
		LogicalSectorSize:  sectorSize,
		PhysicalSectorSize: prev.PhysicalSectorSize,
		TotalSectors:       uint64(info.Size()) / sectorSize,
		SizeBytes:          uint64(info.Size()),
		IsReadOnly:         prev.IsReadOnly,
		IsSimulated:        prev.IsSimulated,
	}
	if err := table.ReadDiskLayout(f, &out); err != nil {
		return nil, err
	}

	byGUID := make(map[string]model.Partition, len(prev.Partitions))
	byIdx := make(map[int]model.Partition, len(prev.Partitions))
	for _, p := range prev.Partitions {
		if p.UniqueGUID != "" {
			byGUID[strings.ToUpper(p.UniqueGUID)] = p
		}
		byIdx[p.Index] = p
	}
	for i := range out.Partitions {
		p := &out.Partitions[i]
		tmpl, ok := byGUID[strings.ToUpper(p.UniqueGUID)]
		if !ok {
			tmpl, ok = byIdx[p.Index]
		}
		if !ok {
			continue
		}
		p.ID = tmpl.ID
		p.Label = tmpl.Label
		p.DriveLetter = tmpl.DriveLetter
		p.OSRole = tmpl.OSRole
		p.OSName = tmpl.OSName
		p.UsedBytes = tmpl.UsedBytes
		p.MinSizeBytes = tmpl.MinSizeBytes
		p.UsedKnown = tmpl.UsedKnown
		p.IsActiveOS = tmpl.IsActiveOS
		p.IsSystemCritical = tmpl.IsSystemCritical
		if p.Filesystem == model.FSUnknown && tmpl.Filesystem != model.FSUnknown {
			p.Filesystem = tmpl.Filesystem
		}
		if p.UsedKnown && p.SizeBytes >= p.UsedBytes {
			p.FreeBytes = p.SizeBytes - p.UsedBytes
		} else if p.UsedKnown {
			p.FreeBytes = 0
		}
		p.Alignment = model.ComputeAlignment(p.StartLBA, sectorSize)
	}
	out.RecomputeGaps()
	return &out, nil
}

func finalizeDiskState(d model.Disk) model.Disk {
	out := d.Clone()
	logSize := out.LogicalSectorSize
	if logSize == 0 {
		logSize = 512
	}
	for i := range out.Partitions {
		p := &out.Partitions[i]
		if p.EndLBA >= p.StartLBA {
			p.SizeBytes = (p.EndLBA - p.StartLBA + 1) * logSize
		}
		if p.UsedKnown {
			if p.SizeBytes >= p.UsedBytes {
				p.FreeBytes = p.SizeBytes - p.UsedBytes
			} else {
				p.FreeBytes = 0
			}
		}
		p.Alignment = model.ComputeAlignment(p.StartLBA, logSize)
	}
	out.RecomputeGaps()
	return out
}

func buildAuditSummaryNotes(mode string, disk model.Disk, diag model.SpacingDiagnosis, plan *model.Plan) []string {
	notes := make([]string, 0, 6)
	notes = append(notes, fmt.Sprintf("Modo ativo: %s. Disco analisado: %s (%s, %s).", mode, disk.Model, strings.ToUpper(string(disk.TableType)), formatBytesPT(disk.SizeBytes)))
	if disk.IsSSD {
		if disk.TrimSupported {
			notes = append(notes, fmt.Sprintf("Mídia SSD (%s) com TRIM/UNMAP habilitado e setores %d/%d B.", disk.BusType, disk.LogicalSectorSize, disk.PhysicalSectorSize))
		} else {
			notes = append(notes, fmt.Sprintf("Mídia SSD (%s) sem suporte a TRIM reportado.", disk.BusType))
		}
	} else {
		notes = append(notes, fmt.Sprintf("Mídia %s com setores %d/%d B.", disk.MediaType, disk.LogicalSectorSize, disk.PhysicalSectorSize))
	}
	if len(diag.MisalignedPartitionIDs) > 0 {
		notes = append(notes, fmt.Sprintf("Atenção: %d partição(ões) desalinhada(s) em relação a 1 MiB (%s).", len(diag.MisalignedPartitionIDs), strings.Join(diag.MisalignedPartitionIDs, ", ")))
	} else {
		notes = append(notes, "Todas as partições de topo estão alinhadas em limites de 1 MiB.")
	}
	if diag.FragmentedGapCount > 1 {
		notes = append(notes, fmt.Sprintf("Espaço livre fragmentado em %d lacunas (total %s; maior lacuna %s).", diag.FragmentedGapCount, formatBytesPT(diag.TotalUnallocatedBytes), formatBytesPT(diag.LargestContiguousGapBytes)))
	}
	if plan != nil {
		notes = append(notes, fmt.Sprintf("Plano ativo verificado=%v (%d etapas, cópia total %s, modo=%s).", plan.Verified, len(plan.Operations), formatBytesPT(plan.TotalBytesToCopy), plan.ExecutionMode))
	}
	return notes
}

func formatBytesPT(b uint64) string {
	const (
		kiB = 1024.0
		miB = 1024.0 * kiB
		giB = 1024.0 * miB
		tiB = 1024.0 * giB
	)
	fb := float64(b)
	switch {
	case fb >= tiB:
		return fmt.Sprintf("%.2f TiB", fb/tiB)
	case fb >= giB:
		return fmt.Sprintf("%.2f GiB", fb/giB)
	case fb >= miB:
		return fmt.Sprintf("%.1f MiB", fb/miB)
	case fb >= kiB:
		return fmt.Sprintf("%.1f KiB", fb/kiB)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func describeSimulatedOp(op model.Operation) string {
	switch op.Type {
	case model.OpShrink:
		return fmt.Sprintf("Reduzindo %s...", op.PartitionLabel)
	case model.OpExtend:
		return fmt.Sprintf("Expandindo %s...", op.PartitionLabel)
	case model.OpMove:
		return fmt.Sprintf("Movendo %s...", op.PartitionLabel)
	case model.OpTrimGap:
		return fmt.Sprintf("Agendando TRIM em %s...", op.PartitionLabel)
	default:
		return fmt.Sprintf("Executando etapa %d...", op.StepNumber)
	}
}

func copyDirLabel(dir model.CopyDirection) string {
	if dir == model.CopyBackward {
		return "trás — seguro p/ sobreposição"
	}
	return "frente"
}

func simulatedSpeedMBps(d model.Disk) float64 {
	if d.MediaType == model.MediaNVMESSD || d.BusType == model.BusNVMe {
		return 1500
	}
	if d.MediaType == model.MediaSATASSD || d.IsSSD {
		return 420
	}
	return 115
}

func defaultJournalPath(planID, jobID string) string {
	base := os.TempDir()
	if cfg, err := os.UserConfigDir(); err == nil && cfg != "" {
		base = filepath.Join(cfg, "PartitionManual", "journals")
	}
	_ = os.MkdirAll(base, 0o700)
	name := planID
	if name == "" {
		name = jobID
	}
	return filepath.Join(base, name+".json")
}

func cloneDisks(src []model.Disk) []model.Disk {
	if src == nil {
		return []model.Disk{}
	}
	out := make([]model.Disk, len(src))
	for i := range src {
		out[i] = src[i].Clone()
	}
	return out
}

func clonePlan(src *model.Plan) *model.Plan {
	if src == nil {
		return nil
	}
	cp := *src
	cp.BeforeDisk = src.BeforeDisk.Clone()
	cp.AfterDisk = src.AfterDisk.Clone()
	if src.Operations != nil {
		cp.Operations = make([]model.Operation, len(src.Operations))
		copy(cp.Operations, src.Operations)
	}
	if src.TrimRangesAfterCommit != nil {
		cp.TrimRangesAfterCommit = make([]model.Gap, len(src.TrimRangesAfterCommit))
		copy(cp.TrimRangesAfterCommit, src.TrimRangesAfterCommit)
	}
	if src.SafetyChecks != nil {
		cp.SafetyChecks = make([]model.SafetyCheck, len(src.SafetyChecks))
		copy(cp.SafetyChecks, src.SafetyChecks)
	}
	if src.Warnings != nil {
		cp.Warnings = make([]string, len(src.Warnings))
		copy(cp.Warnings, src.Warnings)
	}
	if src.BootloaderNotes != nil {
		cp.BootloaderNotes = make([]string, len(src.BootloaderNotes))
		copy(cp.BootloaderNotes, src.BootloaderNotes)
	}
	if src.Diagnosis.BlockingReasons != nil {
		cp.Diagnosis.BlockingReasons = append([]string(nil), src.Diagnosis.BlockingReasons...)
	}
	if src.Diagnosis.BlockingPartitionIDs != nil {
		cp.Diagnosis.BlockingPartitionIDs = append([]string(nil), src.Diagnosis.BlockingPartitionIDs...)
	}
	if src.Diagnosis.MisalignedPartitionIDs != nil {
		cp.Diagnosis.MisalignedPartitionIDs = append([]string(nil), src.Diagnosis.MisalignedPartitionIDs...)
	}
	return &cp
}

func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"error": msg,
	})
}
