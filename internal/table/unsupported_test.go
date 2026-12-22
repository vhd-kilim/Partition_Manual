package table

import (
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

func TestConfirmActiveOSReplacesNameGuess(t *testing.T) {
	parts := []model.Partition{
		{ID: "backup", IsActiveOS: true, OSRole: model.RoleWindowsActive},
		{ID: "real", OSRole: model.RoleData},
	}
	ConfirmActiveOS(parts, map[string]bool{"real": true})
	if parts[0].IsActiveOS || parts[0].OSRole != model.RoleWindowsOther {
		t.Errorf("guessed partition still active: %+v", parts[0])
	}
	if !parts[1].IsActiveOS || parts[1].OSRole != model.RoleWindowsActive || !parts[1].IsSystemCritical {
		t.Errorf("running Windows not marked: %+v", parts[1])
	}
}
