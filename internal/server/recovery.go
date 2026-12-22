package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/preos"
)

// recovery is a move that stopped half-way and still has to be finished.
type recovery struct {
	PlanID    string  `json:"plan_id"`
	DiskID    string  `json:"disk_id"`
	Goal      string  `json:"goal_summary"`
	Partition string  `json:"partition"`
	Percent   float64 `json:"percent"`

	journalPath string
	journal     *engine.Journal
}

func journalDirs(disks []model.Disk) []string {
	dirs := []string{journalDir()}
	for _, d := range disks {
		for _, p := range d.Partitions {
			// Journals of interrupted Pre-OS runs live on a partition the plan did not touch.
			if p.VolumeGUID != "" {
				dirs = append(dirs, filepath.Join(p.VolumeGUID, preos.JournalDirName))
			}
		}
	}
	return dirs
}

// findRecoveries lists interrupted moves whose disk is present and unchanged since.
func findRecoveries(disks []model.Disk) []recovery {
	out := []recovery{}
	seen := make(map[string]bool)
	for _, dir := range journalDirs(disks) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			path := filepath.Join(dir, e.Name())
			j, err := engine.LoadJournal(path)
			if err != nil || !engine.NeedsRecovery(j) || seen[j.PlanID] {
				continue
			}
			for _, d := range disks {
				if !engine.JournalMatchesDisk(j, d) {
					continue
				}
				if planner.VerifyPlan(clonePlan(&j.Plan)) != nil {
					break
				}
				op := j.Plan.Operations[j.CurrentStepIndex]
				r := recovery{PlanID: j.PlanID, DiskID: d.ID, Goal: j.Plan.GoalSummary, Partition: op.PartitionLabel, journalPath: path, journal: j}
				if op.BytesToCopy > 0 {
					r.Percent = min(100, float64(j.CopiedBytes)*100/float64(op.BytesToCopy))
				}
				seen[j.PlanID] = true
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// planDisk returns the disk to plan on, refusing it while a move is half-done there.
func (s *Server) planDisk(id string) (model.Disk, error) {
	disk, err := s.findDisk(id)
	if err != nil {
		return disk, err
	}
	if len(findRecoveries([]model.Disk{disk})) > 0 {
		return disk, fmt.Errorf("uma movimentação ficou pela metade neste disco. Clique em \"Continuar movimentação\" para terminá-la antes de fazer qualquer outra alteração")
	}
	return disk, nil
}

func (s *Server) handleRecover(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PlanID string `json:"plan_id"`
	}
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	var rec *recovery
	for _, c := range findRecoveries(s.disksSnapshot()) {
		if c.PlanID == req.PlanID {
			rec = &c
			break
		}
	}
	if rec == nil {
		writeJSONError(w, http.StatusNotFound, "Não há movimentação interrompida com esse identificador.")
		return
	}
	disk, err := s.findDisk(rec.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Steps still pending may need to move the running Windows; in that case only
	// the half-done move is finished and the user plans the rest again.
	plan := clonePlan(&rec.journal.Plan)
	pending := *plan
	pending.Operations = plan.Operations[rec.journal.CurrentStepIndex:]
	currentOnly := s.modeSnapshot() == "physical" && runningWindowsMovedBy(&pending) != ""

	jobID, err := s.startDiskJob(disk, plan, engine.ExecOptions{
		JournalPath:           rec.journalPath,
		AllowOfflineExecution: true,
		StopAfterCurrentStep:  currentOnly,
	}, true)
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job_id": jobID})
}

func (s *Server) modeSnapshot() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mode
}

// Busy reports whether a job is running.
func (s *Server) Busy() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeJobID != ""
}
