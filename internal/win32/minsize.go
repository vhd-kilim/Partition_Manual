package win32

import "github.com/vhd-kilim/Partition_Manual/internal/model"

// ntfsMinSize adds slack to what is in use: a full volume cannot take the relocated files, and
// a running Windows needs room to keep working.
func ntfsMinSize(total, used, fixedEnd uint64, runningWindows bool) uint64 {
	slack := min(max(used/20, 64*model.OneMiB), 256*model.OneMiB)
	if total < 1024*model.OneMiB {
		slack = min(slack, 16*model.OneMiB)
	}
	if runningWindows {
		slack = 1024 * model.OneMiB
	}
	return min(max(used+slack, fixedEnd), total)
}
