//go:build !windows

package preos

import (
	"context"
	"errors"
	"fmt"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

// ErrNotWindows is returned by Windows-only Pre-OS staging operations on other operating systems.
var ErrNotWindows = errors.New("agendamento do Modo Pré-OS (WinRE/BCD) está disponível apenas no Windows")

// CheckReadiness reports unsupported status on non-Windows platforms.
func CheckReadiness(_ []model.Disk) Readiness {
	return Readiness{
		Supported:      false,
		Ready:          false,
		FirmwareType:   "unknown",
		ArchCompatible: false,
		BlockingIssues: []string{"O Modo Pré-OS (WinRE em RAM) está disponível apenas no Windows 10/11."},
	}
}

// Schedule is unsupported off Windows.
func Schedule(_ context.Context, _ *model.Plan, _ []model.Disk, _ ScheduleOptions) (*PendingSchedule, error) {
	return nil, ErrNotWindows
}

// Cancel is unsupported off Windows.
func Cancel() error {
	return ErrNotWindows
}

// RebootNow is unsupported off Windows.
func RebootNow() error {
	return ErrNotWindows
}

// DismissResult is unsupported off Windows.
func DismissResult() error {
	return ErrNotWindows
}

func defaultRunnerDeps() RunnerDeps {
	return RunnerDeps{
		FindAndOpenDisk: func(plan model.Plan, imagePath string, logf func(string)) (engine.BlockDevice, model.Disk, error) {
			if imagePath == "" {
				return nil, model.Disk{}, ErrNotWindows
			}
			sec := plan.BeforeDisk.LogicalSectorSize
			if sec == 0 {
				sec = 512
			}
			dev, err := engine.OpenFileDevice(imagePath, sec, false)
			if err != nil {
				return nil, model.Disk{}, err
			}
			logf(fmt.Sprintf("Imagem aberta: %s (setor %d B)", imagePath, sec))
			return dev, plan.BeforeDisk, nil
		},
	}
}
