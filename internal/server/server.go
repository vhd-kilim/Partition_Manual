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
	"sync/atomic"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/disktools"
	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/preos"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
	"github.com/vhd-kilim/Partition_Manual/internal/update"
	"github.com/vhd-kilim/Partition_Manual/internal/usage"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

//go:embed ui/*
var uiFS embed.FS

const (
	maxSmallBodyBytes    = 1 << 20 // 1 MiB
	maxPlanBodyBytes     = 4 << 20 // 4 MiB
	maxBufferedJobEvents = 512
	tokenByteLen         = 32
	confirmPhrase        = "CONFIRMAR"
)

// Options configures the local loopback HTTP server and initial disk mode.
type Options struct {
	Port      int
	ImagePath string
	Version   string
	// OnExit é chamado quando o servidor pede para o processo encerrar (por
	// exemplo, depois de reabrir o programa como administrador via UAC).
	OnExit func()
	// SettingsPath is where the person's choices are kept ("" for the usual place).
	SettingsPath string
}

type jobState struct {
	mu          sync.Mutex
	id          string
	events      []model.ProgressEvent
	subscribers map[chan model.ProgressEvent]struct{}
	done        bool
	cancel      context.CancelFunc
	readOnly    bool // set before the job starts
	cancelable  bool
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
	mu            sync.RWMutex
	opts          Options
	token         string
	version       string
	mode          string // "physical", "needs_admin", "unsupported" ou "image" (só via --image)
	disks         []model.Disk
	activeDiskID  string
	imagePath     string
	physicalError string
	lastPlan      *model.Plan
	plans         map[string]*model.Plan // planos gerados pelo servidor, por PlanID
	planOrder     []string
	jobs          map[string]*jobState
	activeJobID   string

	httpServer *http.Server
	listener   net.Listener
	addr       string
	port       int
	url        string

	lost      []disktools.Lost // found in the last search, on lostDisk
	lostDisk  string
	usage     *usage.Tree
	usageRoot string // replaces the drive's root in tests
	release   *update.Release
	settings  *settingsStore
	lastSeen  atomic.Int64
	english   atomic.Bool // what the interface is showing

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

	s := &Server{
		opts:    opts,
		token:   tok,
		version: version,
		jobs:    make(map[string]*jobState),
		plans:   make(map[string]*model.Plan),

		settings: loadSettings(opts.SettingsPath),
	}
	s.lastSeen.Store(time.Now().UnixNano())

	if err := s.initMode(); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	s.registerRoutes(mux)
	s.handler = s.withSecurityHeaders(s.withLoopbackAndOriginCheck(mux))

	return s, nil
}

func (s *Server) initMode() error {
	if strings.TrimSpace(s.opts.ImagePath) != "" {
		absPath, disk, err := openAndProbeImage(s.opts.ImagePath, "image-0")
		if err != nil {
			return err
		}
		s.mode = "image"
		s.imagePath = absPath
		s.disks = []model.Disk{*disk}
		s.activeDiskID = disk.ID
		return nil
	}

	if !win32.WindowsSupported() {
		s.mode = "unsupported"
		s.disks = nil
		s.activeDiskID = ""
		return nil
	}

	// Sem administrador não há discos fictícios: a interface só mostra o botão
	// para reabrir o programa como administrador.
	s.loadPhysicalLocked()
	return nil
}

// loadPhysicalLocked (re)carrega os discos físicos reais. Exige s.mu travado
// (ou uso exclusivo durante a inicialização).
func (s *Server) loadPhysicalLocked() {
	s.imagePath = ""
	s.physicalError = ""
	s.clearPlansLocked()
	if !win32.IsAdmin() {
		s.mode = "needs_admin"
		s.disks = nil
		s.activeDiskID = ""
		return
	}
	s.mode = "physical"
	disks, err := win32.EnumerateDisks()
	if err != nil {
		s.disks = nil
		s.activeDiskID = ""
		s.physicalError = fmt.Sprintf("Falha ao ler os discos físicos: %v", err)
		return
	}
	s.disks = disks
	s.activeDiskID = pickDefaultPhysicalDisk(disks)
}

// pickDefaultPhysicalDisk prefere o disco que contém o Windows em execução.
func pickDefaultPhysicalDisk(disks []model.Disk) string {
	for _, d := range disks {
		for _, p := range d.Partitions {
			if p.IsActiveOS {
				return d.ID
			}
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
// and waits for jobs to settle within ctx.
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
	mux.HandleFunc("POST /api/elevate", s.requireToken(false, s.handleElevate))
	mux.HandleFunc("POST /api/physical/reload", s.requireToken(false, s.handleReloadPhysical))
	mux.HandleFunc("POST /api/plan/transfer", s.requireToken(false, s.handlePlanTransfer))
	mux.HandleFunc("POST /api/plan/resize", s.requireToken(false, s.handlePlanResize))
	mux.HandleFunc("POST /api/plan/compact", s.requireToken(false, s.handlePlanCompact))
	mux.HandleFunc("POST /api/plan/move", s.requireToken(false, s.handlePlanMove))
	mux.HandleFunc("POST /api/plan/verify", s.requireToken(false, s.handlePlanVerify))
	mux.HandleFunc("POST /api/apply", s.requireToken(false, s.handleApply))
	mux.HandleFunc("POST /api/recover", s.requireToken(false, s.handleRecover))
	mux.HandleFunc("GET /api/preos/status", s.requireToken(false, s.handlePreOSStatus))
	mux.HandleFunc("POST /api/preos/schedule", s.requireToken(false, s.handlePreOSSchedule))
	mux.HandleFunc("POST /api/preos/cancel", s.requireToken(false, s.handlePreOSCancel))
	mux.HandleFunc("POST /api/preos/reboot", s.requireToken(false, s.handlePreOSReboot))
	mux.HandleFunc("POST /api/preos/dismiss-result", s.requireToken(false, s.handlePreOSDismissResult))
	mux.HandleFunc("GET /api/jobs/{id}/events", s.requireToken(true, s.handleJobEvents))
	mux.HandleFunc("POST /api/jobs/{id}/cancel", s.requireToken(false, s.handleJobCancel))
	mux.HandleFunc("POST /api/tools/{tool}", s.requireToken(false, s.handleTool))
	mux.HandleFunc("GET /api/letters", s.requireToken(false, s.handleLetters))
	mux.HandleFunc("POST /api/lost/scan", s.requireToken(false, s.handleLostScan))
	mux.HandleFunc("GET /api/lost", s.requireToken(false, s.handleLostList))
	mux.HandleFunc("GET /api/grow/options", s.requireToken(false, s.handleGrowOptions))
	mux.HandleFunc("POST /api/plan/grow", s.requireToken(false, s.handlePlanGrow))
	mux.HandleFunc("POST /api/clone/preview", s.requireToken(false, s.handleClonePreview))
	mux.HandleFunc("POST /api/clone", s.requireToken(false, s.handleClone))
	mux.HandleFunc("POST /api/usage/scan", s.requireToken(false, s.handleUsageScan))
	mux.HandleFunc("GET /api/usage", s.requireToken(false, s.handleUsageList))
	mux.HandleFunc("POST /api/usage/open", s.requireToken(false, s.handleUsageOpen))
	mux.HandleFunc("GET /api/settings", s.requireToken(false, s.handleSettings))
	mux.HandleFunc("POST /api/settings", s.requireToken(false, s.handleSettings))
	mux.HandleFunc("GET /api/update", s.requireToken(false, s.handleUpdateCheck))
	mux.HandleFunc("POST /api/update/install", s.requireToken(false, s.handleUpdateInstall))
	mux.HandleFunc("GET /api/ping", s.requireToken(false, func(w http.ResponseWriter, r *http.Request) {
		s.english.Store(r.URL.Query().Get("lang") == "en")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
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
		s.lastSeen.Store(time.Now().UnixNano())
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
		"image_path":        s.imagePath,
		"physical_error":    s.physicalError,
	}
	busy := s.activeJobID != ""
	s.mu.RUnlock()
	resp["recoveries"] = []recovery{}
	if !busy {
		resp["recoveries"] = findRecoveries(s.disksSnapshot())
	}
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
		"message":   "O programa foi reaberto como administrador em uma nova janela. Esta janela pode ser fechada.",
	})
	// A nova instância (elevada) abre a própria janela; esta instância sem
	// privilégios encerra para não ficarem duas versões rodando ao mesmo tempo.
	if s.opts.OnExit != nil {
		go func() {
			time.Sleep(750 * time.Millisecond)
			s.opts.OnExit()
		}()
	}
}

// handleReloadPhysical volta para os discos reais (ou os relê do zero).
func (s *Server) handleReloadPhysical(w http.ResponseWriter, r *http.Request) {
	if !win32.WindowsSupported() {
		writeJSONError(w, http.StatusNotImplemented, "Discos físicos só podem ser acessados no Windows.")
		return
	}
	s.mu.Lock()
	if s.activeJobID != "" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "Aguarde a conclusão da operação em andamento.")
		return
	}
	s.loadPhysicalLocked()
	resp := map[string]any{
		"mode":           s.mode,
		"disks":          cloneDisks(s.disks),
		"active_disk_id": s.activeDiskID,
		"physical_error": s.physicalError,
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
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
	disk, err := s.planDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	plan, err := planner.PlanTransfer(disk, req.TransferRequest)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.checkShrinks(r.Context(), disk, plan); err != nil {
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
	disk, err := s.planDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	plan, err := planner.PlanResize(disk, req.ResizeRequest)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.checkShrinks(r.Context(), disk, plan); err != nil {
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
	disk, err := s.planDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	plan, err := planner.PlanCompact(disk, req.CompactRequest)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.checkShrinks(r.Context(), disk, plan); err != nil {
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
	disk, err := s.planDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	plan, err := planner.PlanMove(disk, req.MoveRequest)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.checkShrinks(r.Context(), disk, plan); err != nil {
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
	PlanID       string      `json:"plan_id"`
	PlanHash     string      `json:"plan_hash"`
	Plan         *model.Plan `json:"plan,omitempty"` // legado: ignorado quando plan_id é informado
	ConfirmText  string      `json:"confirm_text,omitempty"`
	AllowOffline bool        `json:"allow_offline,omitempty"`
}

func (s *Server) handleApply(w http.ResponseWriter, r *http.Request) {
	var req applyRequest
	if err := decodeJSON(w, r, maxPlanBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição de aplicação inválida: %v", err))
		return
	}

	var plan model.Plan
	planID := strings.TrimSpace(req.PlanID)
	if planID == "" && req.Plan != nil {
		planID = strings.TrimSpace(req.Plan.PlanID)
	}
	s.mu.RLock()
	stored, ok := s.plans[planID]
	if ok {
		plan = *clonePlan(stored)
	}
	s.mu.RUnlock()
	if !ok {
		writeJSONError(w, http.StatusConflict, "Este plano não está mais disponível (o disco foi atualizado ou o programa foi reiniciado). Gere o plano novamente.")
		return
	}
	if err := planner.VerifyPlan(&plan); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Plano rejeitado pela verificação formal: %v", err))
		return
	}
	if req.PlanHash == "" || subtle.ConstantTimeCompare([]byte(plan.PlanHash), []byte(req.PlanHash)) != 1 {
		writeJSONError(w, http.StatusConflict, "O plano mudou desde que foi exibido. Revise o plano atualizado e aplique novamente.")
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
	if mode == "physical" && confirmed(req.ConfirmText) != nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Para modificar um disco físico, digite exatamente %s.", confirmPhrase))
		return
	}
	if mode == "physical" {
		if name := runningWindowsMovedBy(&plan); name != "" {
			s.mu.Unlock()
			writeJSONError(w, http.StatusConflict, fmt.Sprintf("Este plano move o início da partição do Windows que está rodando agora (%s). Isso não pode ser feito com o Windows ligado. Escolha outra combinação (por exemplo, usar o espaço livre que já existe) ou execute o programa a partir de um pendrive WinPE.", name))
			return
		}
	}
	if mode != "image" && mode != "physical" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "Nenhum disco está carregado para aplicar o plano.")
		return
	}
	if mode == "image" && imagePath == "" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, "Nenhuma imagem .img está aberta no modo imagem.")
		return
	}

	s.mu.Unlock()
	if len(findRecoveries([]model.Disk{disk})) > 0 {
		writeJSONError(w, http.StatusConflict, "Uma movimentação ficou pela metade neste disco. Continue-a antes de aplicar outro plano.")
		return
	}

	jobID, err := s.startDiskJob(disk, clonePlan(&plan), engine.ExecOptions{
		JournalPath:           defaultJournalPath(plan.PlanID),
		AllowOfflineExecution: req.AllowOffline,
	}, false)
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"job_id": jobID,
	})
}

// startDiskJob runs (or resumes, from opts.JournalPath) plan on disk in the background.
func (s *Server) startDiskJob(disk model.Disk, plan *model.Plan, opts engine.ExecOptions, resume bool) (string, error) {
	s.mu.Lock()
	if s.activeJobID != "" {
		s.mu.Unlock()
		return "", errors.New("Já existe uma operação em execução. Aguarde a conclusão.")
	}
	mode, imagePath := s.mode, s.imagePath
	jobID := generateJobID()
	jobCtx, jobCancel := context.WithCancel(context.Background())
	job := newJobState(jobID, jobCancel)
	s.jobs[jobID] = job
	s.activeJobID = jobID
	s.activeDiskID = disk.ID
	s.mu.Unlock()

	run := func(dev engine.BlockDevice, opts engine.ExecOptions) error {
		defer win32.KeepAwake()()
		var err error
		if resume {
			_, err = engine.ResumeFromJournal(jobCtx, dev, opts.JournalPath, opts)
		} else {
			_, err = engine.ExecutePlan(jobCtx, dev, plan, opts)
		}
		return err
	}
	opts.OnProgress = func(ev model.ProgressEvent) {
		ev.JobID = job.id
		if !ev.Done {
			job.publish(ev)
		}
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer jobCancel()
		// The final event is published only after the job is no longer active, so the
		// interface already sees the resulting state when it refreshes.
		var final model.ProgressEvent
		if mode == "image" {
			final = s.runImageJob(job, imagePath, disk, plan, opts, run)
		} else {
			final = s.runPhysicalJob(job, disk, plan, opts, run)
		}
		s.mu.Lock()
		if s.activeJobID == jobID {
			s.activeJobID = ""
		}
		s.mu.Unlock()
		job.publish(final)
	}()
	return jobID, nil
}

// runningWindowsMovedBy devolve o nome da partição do Windows em execução se o
// plano precisar movê-la (impossível com o sistema ligado), ou "".
func runningWindowsMovedBy(plan *model.Plan) string {
	active := make(map[string]string)
	for _, p := range plan.BeforeDisk.Partitions {
		if p.IsActiveOS && !plan.BeforeDisk.IsSimulated {
			active[p.ID] = p.DisplayName()
		}
	}
	for _, op := range plan.Operations {
		name, ok := active[op.PartitionID]
		if !ok {
			continue
		}
		if op.Type == model.OpMove || op.NewStartLBA != op.OldStartLBA {
			return name
		}
	}
	return ""
}

func (s *Server) runPhysicalJob(job *jobState, disk model.Disk, plan *model.Plan, opts engine.ExecOptions, run func(engine.BlockDevice, engine.ExecOptions) error) model.ProgressEvent {
	totalSteps := len(plan.Operations)
	job.publish(model.ProgressEvent{
		JobID:      job.id,
		TotalSteps: totalSteps,
		Phase:      "opening",
		Message:    fmt.Sprintf("Abrindo disco físico %d (%s)...", disk.DiskNumber, disk.Model),
	})

	dev, err := win32.OpenPhysicalDisk(disk.DiskNumber, true)
	if err != nil {
		return model.ProgressEvent{
			JobID:      job.id,
			TotalSteps: totalSteps,
			Phase:      "error",
			Message:    fmt.Sprintf("Falha ao abrir disco físico: %v", err),
			Error:      err.Error(),
			Done:       true,
		}
	}
	defer func() { _ = dev.Close() }()

	execErr := run(dev, opts)
	_ = dev.Close()
	// Relê os discos (com sucesso ou falha) para a interface mostrar o estado
	// real atual, e descarta planos gerados sobre o layout antigo.
	s.mu.Lock()
	if refreshed, enumErr := win32.EnumerateDisks(); enumErr == nil {
		s.disks = refreshed
	}
	s.clearPlansLocked()
	s.mu.Unlock()

	if execErr != nil {
		return model.ProgressEvent{
			JobID:      job.id,
			TotalSteps: totalSteps,
			Phase:      "error",
			Message:    fmt.Sprintf("Falha na execução: %v", execErr),
			Error:      execErr.Error(),
			Done:       true,
		}
	}

	return model.ProgressEvent{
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
	}
}

func (s *Server) runImageJob(job *jobState, imagePath string, prevDisk model.Disk, plan *model.Plan, opts engine.ExecOptions, run func(engine.BlockDevice, engine.ExecOptions) error) model.ProgressEvent {
	totalSteps := len(plan.Operations)
	job.publish(model.ProgressEvent{
		JobID:      job.id,
		TotalSteps: totalSteps,
		Phase:      "opening",
		Message:    fmt.Sprintf("Abrindo imagem %s...", filepath.Base(imagePath)),
	})

	dev, err := engine.OpenFileDevice(imagePath, prevDisk.LogicalSectorSize, false)
	if err != nil {
		return model.ProgressEvent{
			JobID:      job.id,
			TotalSteps: totalSteps,
			Phase:      "error",
			Message:    fmt.Sprintf("Falha ao abrir imagem: %v", err),
			Error:      err.Error(),
			Done:       true,
		}
	}

	chunkSize := uint64(512 * 1024)
	if prevDisk.LogicalSectorSize > 0 && chunkSize%prevDisk.LogicalSectorSize != 0 {
		chunkSize = prevDisk.LogicalSectorSize * 128
	}
	opts.ChunkSize = chunkSize
	opts.CheckpointEveryBytes = 1024 * 1024
	execErr := run(dev, opts)
	_ = dev.Close()
	if execErr != nil {
		// Show (and match interrupted journals against) what is really on the image now.
		if updated, err := rereadImageWithMetadata(imagePath, prevDisk); err == nil {
			s.mu.Lock()
			s.replaceDiskLocked(*updated)
			s.clearPlansLocked()
			s.mu.Unlock()
		}
		return model.ProgressEvent{
			JobID:      job.id,
			TotalSteps: totalSteps,
			Phase:      "error",
			Message:    fmt.Sprintf("Falha ao aplicar plano na imagem: %v", execErr),
			Error:      execErr.Error(),
			Done:       true,
		}
	}

	// Re-read the real GPT/MBR layout from disk and preserve logical OS metadata.
	updated, readErr := rereadImageWithMetadata(imagePath, prevDisk)
	if readErr != nil {
		return model.ProgressEvent{
			JobID:      job.id,
			TotalSteps: totalSteps,
			Phase:      "error",
			Message:    fmt.Sprintf("Plano aplicado, mas falhou ao reler a imagem: %v", readErr),
			Error:      readErr.Error(),
			Done:       true,
		}
	}

	s.mu.Lock()
	s.replaceDiskLocked(*updated)
	s.clearPlansLocked()
	s.mu.Unlock()

	return model.ProgressEvent{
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
	}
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
		"active_plan":     activePlan,
		"preos_readiness": preos.CheckReadiness(s.disksSnapshot()),
		"summary_notes":   summaryNotes,
	}

	writeJSON(w, http.StatusOK, report)
}

func (s *Server) disksSnapshot() []model.Disk {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.Disk, len(s.disks))
	for i := range s.disks {
		out[i] = s.disks[i].Clone()
	}
	return out
}

func (s *Server) handlePreOSStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, preos.CheckReadiness(s.disksSnapshot()))
}

func (s *Server) handlePreOSSchedule(w http.ResponseWriter, r *http.Request) {
	var req applyRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição Pré-OS inválida: %v", err))
		return
	}

	planID := strings.TrimSpace(req.PlanID)
	var plan model.Plan
	s.mu.RLock()
	stored, ok := s.plans[planID]
	if ok {
		plan = *clonePlan(stored)
	}
	s.mu.RUnlock()
	if !ok {
		writeJSONError(w, http.StatusConflict, "Este plano não está mais disponível (o disco foi atualizado ou o programa foi reiniciado). Gere o plano novamente.")
		return
	}
	if err := planner.VerifyPlan(&plan); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Plano rejeitado pela verificação formal: %v", err))
		return
	}
	if req.PlanHash == "" || subtle.ConstantTimeCompare([]byte(plan.PlanHash), []byte(req.PlanHash)) != 1 {
		writeJSONError(w, http.StatusConflict, "O plano mudou desde que foi exibido. Revise o plano atualizado e tente novamente.")
		return
	}

	s.mu.Lock()
	if s.activeJobID != "" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "Já existe uma operação em execução. Aguarde a conclusão.")
		return
	}
	mode := s.mode
	if mode != "physical" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "O agendamento no Modo Pré-OS (WinRE/BCD) só pode ser feito para discos físicos no Windows elevado como Administrador.")
		return
	}
	if confirmed(req.ConfirmText) != nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Para agendar no Modo Pré-OS, digite exatamente %s.", confirmPhrase))
		return
	}
	disksCopy := make([]model.Disk, len(s.disks))
	for i := range s.disks {
		disksCopy[i] = s.disks[i].Clone()
	}

	jobID := generateJobID()
	jobCtx, jobCancel := context.WithCancel(context.Background())
	job := newJobState(jobID, jobCancel)
	s.jobs[jobID] = job
	s.activeJobID = jobID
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

		job.publish(model.ProgressEvent{
			JobID:   jobID,
			Phase:   "preos_starting",
			Percent: 5,
			Message: "Iniciando preparação do Modo Pré-OS (WinRE em RAM)...",
		})

		pending, err := preos.Schedule(jobCtx, planCopy, disksCopy, preos.ScheduleOptions{
			JobID: jobID,
			OnProgress: func(ev model.ProgressEvent) {
				ev.JobID = jobID
				job.publish(ev)
			},
		})
		if err != nil {
			job.publish(model.ProgressEvent{
				JobID:   jobID,
				Phase:   "error",
				Percent: 0,
				Message: fmt.Sprintf("Falha ao agendar Modo Pré-OS: %v", err),
				Error:   err.Error(),
				Done:    true,
			})
			return
		}
		job.publish(model.ProgressEvent{
			JobID:   jobID,
			Phase:   "done",
			Percent: 100,
			Message: fmt.Sprintf("Modo Pré-OS agendado para o plano %s. Reinicie o computador para executar.", pending.PlanID),
			Done:    true,
		})
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"job_id": jobID,
	})
}

func (s *Server) handlePreOSCancel(w http.ResponseWriter, r *http.Request) {
	if s.Busy() {
		writeJSONError(w, http.StatusConflict, "Aguarde a conclusão da operação em andamento.")
		return
	}
	if err := preos.Cancel(); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, preos.CheckReadiness(s.disksSnapshot()))
}

func (s *Server) handlePreOSReboot(w http.ResponseWriter, r *http.Request) {
	readiness := preos.CheckReadiness(s.disksSnapshot())
	if readiness.Pending == nil {
		writeJSONError(w, http.StatusConflict, "Não há nenhuma operação Pré-OS agendada para reinicialização.")
		return
	}
	if err := preos.RebootNow(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "Reiniciando o computador em 3 segundos para entrar no Modo Pré-OS...",
	})
}

func (s *Server) handlePreOSDismissResult(w http.ResponseWriter, r *http.Request) {
	_ = preos.DismissResult()
	writeJSON(w, http.StatusOK, preos.CheckReadiness(s.disksSnapshot()))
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

const maxStoredPlans = 64

// storePlan guarda a cópia exata (gerada pelo servidor) de cada plano. A
// aplicação usa sempre essa cópia, nunca o JSON devolvido pelo navegador: os
// atributos GPT são uint64 e o JavaScript arredonda valores acima de 2^53
// (ex.: WinRE 0x8000000000000001), o que alterava o hash do plano.
func (s *Server) storePlan(plan *model.Plan) {
	if plan == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastPlan = clonePlan(plan)
	if plan.PlanID == "" {
		return
	}
	if _, exists := s.plans[plan.PlanID]; !exists {
		s.planOrder = append(s.planOrder, plan.PlanID)
	}
	s.plans[plan.PlanID] = clonePlan(plan)
	for len(s.planOrder) > maxStoredPlans {
		delete(s.plans, s.planOrder[0])
		s.planOrder = s.planOrder[1:]
	}
}

func (s *Server) clearPlansLocked() {
	s.lastPlan = nil
	s.plans = make(map[string]*model.Plan)
	s.planOrder = nil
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

// reprobeImage reads the image again after a change of its partitions.
func reprobeImage(path string, prev model.Disk) (model.Disk, error) {
	dev, err := engine.OpenFileDevice(path, prev.LogicalSectorSize, true)
	if err != nil {
		return prev, err
	}
	defer func() { _ = dev.Close() }()
	return disktools.ReadLayout(dev, prev)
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

func journalDir() string {
	base := os.TempDir()
	if cfg, err := os.UserConfigDir(); err == nil && cfg != "" {
		base = filepath.Join(cfg, "PartitionManual", "journals")
	}
	return base
}

func defaultJournalPath(planID string) string {
	base := journalDir()
	_ = os.MkdirAll(base, 0o700)
	return filepath.Join(base, planID+".json")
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
