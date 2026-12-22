package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

// onlineShrinkObstacles is replaced in tests.
var onlineShrinkObstacles = win32.OnlineShrinkObstacles

// checkShrinks looks for files that would stop the plan's shrinks with Windows running. When
// there are some, the plan is switched to Pre-OS mode, where nothing keeps them in place.
func (s *Server) checkShrinks(ctx context.Context, disk model.Disk, plan *model.Plan) error {
	s.mu.RLock()
	physical := s.mode == "physical"
	s.mu.RUnlock()
	if !physical {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	changed := false
	for _, op := range plan.Operations {
		if op.Type != model.OpShrink {
			continue
		}
		for _, p := range disk.Partitions {
			if p.ID != op.PartitionID || p.Filesystem != model.FSNTFS {
				continue
			}
			newSize := (op.NewEndLBA - op.NewStartLBA + 1) * disk.LogicalSectorSize
			obs, err := onlineShrinkObstacles(ctx, disk.DiskNumber, disk.LogicalSectorSize, p, newSize)
			if err != nil {
				continue // only a forecast: the shrink itself checks again before cutting anything
			}
			if obs.BytesToRelocate > 0 {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s de arquivos estão na parte de %s que vai ser cortada. Eles serão levados para o espaço livre do começo antes do corte; isso pode demorar.", formatBytesPT(obs.BytesToRelocate), p.DisplayName()))
				changed = true
			}
			if len(obs.LockedFiles) > 0 {
				plan.ExecutionMode = model.ExecOfflinePreOSRequired
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("O Windows ligado não deixa tirar do lugar: %s. Por isso este plano roda no Modo Pré-OS, com uma reinicialização.", strings.Join(obs.LockedFiles, ", ")))
			}
			if obs.RestorePoints {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("Há pontos de restauração guardados no final de %s, e eles podem impedir o corte. Se isso acontecer, nada é perdido: apague-os em Proteção do Sistema > Configurar > Excluir e gere o plano de novo.", p.DisplayName()))
				changed = true
			}
		}
	}
	if !changed {
		return nil
	}
	return planner.VerifyPlan(plan)
}
