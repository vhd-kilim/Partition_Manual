package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

var errBusy = errors.New("Já existe uma operação em execução. Aguarde a conclusão.")

// emitFunc reports progress; with total 0 only the message is shown.
type emitFunc func(message string, done, total uint64)

type taskOptions struct {
	readOnly   bool // changes no disk: the program may be closed meanwhile
	cancelable bool
}

// startTask runs one of the tools in the background. Only one job runs at a time.
func (s *Server) startTask(o taskOptions, run func(ctx context.Context, emit emitFunc) (string, error)) (string, error) {
	s.mu.Lock()
	if s.activeJobID != "" {
		s.mu.Unlock()
		return "", errBusy
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := newJobState(generateJobID(), cancel)
	job.readOnly, job.cancelable = o.readOnly, o.readOnly || o.cancelable
	s.jobs[job.id] = job
	s.activeJobID = job.id
	s.mu.Unlock()

	start := time.Now()
	emit := func(message string, done, total uint64) {
		ev := model.ProgressEvent{JobID: job.id, Phase: "running", Message: message, BytesCopied: done, TotalBytes: total}
		if total > 0 {
			ev.Percent = float64(done) * 100 / float64(total)
			if sec := time.Since(start).Seconds(); sec > 1 {
				ev.SpeedMBps = float64(done) / 1e6 / sec
			}
		}
		job.publish(ev)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		defer win32.KeepAwake()()
		message, err := run(ctx, emit)
		final := model.ProgressEvent{JobID: job.id, Phase: "done", Percent: 100, Message: message, Done: true}
		if err != nil {
			final.Phase, final.Error, final.Message = "error", err.Error(), err.Error()
			if errors.Is(err, context.Canceled) {
				final.Phase, final.Error = "canceled", "Cancelado."
			}
		}
		if !o.readOnly {
			s.rereadDisks()
		}
		s.mu.Lock()
		s.activeJobID = ""
		s.mu.Unlock()
		job.publish(final)
	}()
	return job.id, nil
}

// rereadDisks refreshes the disks after a change; plans made for the old layout are dropped.
func (s *Server) rereadDisks() {
	s.mu.RLock()
	mode, image, disks := s.mode, s.imagePath, s.disks
	s.mu.RUnlock()
	var fresh []model.Disk
	switch {
	case mode == "image" && len(disks) > 0:
		if d, err := reprobeImage(image, disks[0]); err == nil {
			fresh = []model.Disk{d}
		}
	case mode == "physical":
		if ds, err := win32.EnumerateDisks(); err == nil {
			fresh = ds
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if fresh != nil {
		s.disks = fresh
	}
	s.clearPlansLocked()
}

func (s *Server) openDisk(disk model.Disk, write bool) (engine.BlockDevice, error) {
	s.mu.RLock()
	mode, image := s.mode, s.imagePath
	s.mu.RUnlock()
	if mode == "image" {
		return engine.OpenFileDevice(image, disk.LogicalSectorSize, !write)
	}
	return win32.OpenPhysicalDisk(disk.DiskNumber, write)
}

func (s *Server) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	job := s.jobs[r.PathValue("id")]
	s.mu.RUnlock()
	if job == nil || !job.cancelable {
		writeJSONError(w, http.StatusConflict, "Esta operação não pode ser cancelada.")
		return
	}
	job.cancel()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// Busy reports whether a disk is being changed.
func (s *Server) Busy() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	job := s.jobs[s.activeJobID]
	return s.activeJobID != "" && (job == nil || !job.readOnly)
}

// BusyReason explains to the person why the window cannot be closed now.
func (s *Server) BusyReason() string {
	if s.settings.get().Language == "en" {
		return "Partition Manual is still working on your disk. Wait for it to finish before closing, and do not turn the computer off."
	}
	return "O Partition Manual ainda está mexendo no disco. Espere terminar antes de fechar e não desligue o computador."
}

// LastSeen is when the interface last talked to the program.
func (s *Server) LastSeen() time.Time { return time.Unix(0, s.lastSeen.Load()) }

func confirmed(text string) error {
	if t := strings.TrimSpace(text); !strings.EqualFold(t, confirmPhrase) && !strings.EqualFold(t, "CONFIRM") {
		return fmt.Errorf("Para continuar, digite exatamente %s.", confirmPhrase)
	}
	return nil
}
