package planner

import (
	"fmt"
	"math"
	"sort"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

func diskSectorSize(d model.Disk) uint64 {
	if d.LogicalSectorSize == 0 {
		return 512
	}
	return d.LogicalSectorSize
}

func alignUpChecked(val, align uint64) (uint64, bool) {
	if align <= 1 {
		return val, true
	}
	rem := val % align
	if rem == 0 {
		return val, true
	}
	add := align - rem
	if val > math.MaxUint64-add {
		return 0, false
	}
	return val + add, true
}

func alignUp(val, align uint64) uint64 {
	out, ok := alignUpChecked(val, align)
	if !ok {
		return math.MaxUint64
	}
	return out
}

func alignDown(val, align uint64) uint64 {
	if align <= 1 {
		return val
	}
	return val - (val % align)
}

func ceilDiv(a, b uint64) uint64 {
	if b == 0 {
		return 0
	}
	q := a / b
	if a%b != 0 {
		return q + 1
	}
	return q
}

func sortedTopLevel(d model.Disk) []model.Partition {
	top := make([]model.Partition, 0, len(d.Partitions))
	for _, p := range d.Partitions {
		if p.IsLogical {
			continue
		}
		top = append(top, p)
	}
	sort.SliceStable(top, func(i, j int) bool {
		if top[i].StartLBA == top[j].StartLBA {
			return top[i].EndLBA < top[j].EndLBA
		}
		return top[i].StartLBA < top[j].StartLBA
	})
	return top
}

// effectiveMinSizeBytes returns the safe minimum size in bytes below which a partition must not shrink.
func effectiveMinSizeBytes(p model.Partition) uint64 {
	if p.MinSizeBytes > 0 {
		return p.MinSizeBytes
	}
	if !p.UsedKnown {
		return 0
	}
	sizeBytes := p.SizeBytes
	if sizeBytes == 0 && p.EndLBA >= p.StartLBA {
		// Fall back to sector count only when SizeBytes was omitted; caller typically populates SizeBytes.
		sizeBytes = p.UsedBytes
	}
	fivePct := p.UsedBytes / 20
	if fivePct > 256*model.OneMiB {
		fivePct = 256 * model.OneMiB
	}
	tenPctSize := sizeBytes / 10
	if tenPctSize > 64*model.OneMiB {
		tenPctSize = 64 * model.OneMiB
	}
	margin := fivePct
	if tenPctSize > margin {
		margin = tenPctSize
	}
	if p.UsedBytes > math.MaxUint64-margin {
		return sizeBytes
	}
	minSize := p.UsedBytes + margin
	if sizeBytes > 0 && minSize > sizeBytes {
		minSize = sizeBytes
	}
	return minSize
}

func formatBytes(b uint64) string {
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

// isHeaderAlignmentPadding reports whether g is only the standard pre-first-partition
// alignment slack (e.g., GPT LBA 34..2047 before a 1 MiB-aligned first partition).
func isHeaderAlignmentPadding(d model.Disk, g model.Gap, alignSectors uint64) bool {
	if g.BeforePartitionID != "" {
		return false
	}
	firstAligned, ok := alignUpChecked(d.FirstUsableLBA, alignSectors)
	if !ok {
		return false
	}
	return g.EndLBA < firstAligned
}

// DiagnoseDisk inspects unallocated gaps, fragmentation, and partition alignment across a disk.
func DiagnoseDisk(disk model.Disk) model.SpacingDiagnosis {
	cloned := disk.Clone()
	logSize := diskSectorSize(cloned)
	cloned.LogicalSectorSize = logSize
	alignSectors := cloned.AlignSectors()
	cloned.RecomputeGaps()

	diag := model.SpacingDiagnosis{
		BlockingReasons:        make([]string, 0),
		BlockingPartitionIDs:   make([]string, 0),
		MisalignedPartitionIDs: make([]string, 0),
	}

	significantGaps := 0
	for _, g := range cloned.Gaps {
		diag.TotalUnallocatedBytes += g.SizeBytes
		if g.SizeBytes > diag.LargestContiguousGapBytes {
			diag.LargestContiguousGapBytes = g.SizeBytes
		}
		if !isHeaderAlignmentPadding(cloned, g, alignSectors) {
			significantGaps++
		}
	}

	if significantGaps > 1 {
		diag.FragmentedGapCount = significantGaps
	}

	top := sortedTopLevel(cloned)
	for _, p := range top {
		align := p.Alignment
		if align == "" {
			align = model.ComputeAlignment(p.StartLBA, logSize)
		}
		if align != model.Align1MiB {
			diag.MisalignedPartitionIDs = append(diag.MisalignedPartitionIDs, p.ID)
		}
	}

	diag.ReorganizationRequired = diag.FragmentedGapCount > 1 || len(diag.MisalignedPartitionIDs) > 0
	return diag
}

// diagnoseBlockedAllocation builds a pt-BR explanation for why neededBytes cannot be allocated
// directly between srcIdx and dstIdx (indices into sorted top-level partitions; either may be -1).
func diagnoseBlockedAllocation(disk model.Disk, srcIdx, dstIdx int, neededBytes uint64) model.SpacingDiagnosis {
	diag := DiagnoseDisk(disk)
	cloned := disk.Clone()
	logSize := diskSectorSize(cloned)
	cloned.LogicalSectorSize = logSize
	cloned.RecomputeGaps()
	top := sortedTopLevel(cloned)

	gapBytesBetween := func(leftIdx, rightIdx int) uint64 {
		var total uint64
		leftID := ""
		if leftIdx >= 0 && leftIdx < len(top) {
			leftID = top[leftIdx].ID
		}
		rightID := ""
		if rightIdx >= 0 && rightIdx < len(top) {
			rightID = top[rightIdx].ID
		}
		for _, g := range cloned.Gaps {
			if g.BeforePartitionID == leftID && g.AfterPartitionID == rightID {
				total += g.SizeBytes
			}
		}
		return total
	}

	if srcIdx >= 0 && dstIdx >= 0 && srcIdx < len(top) && dstIdx < len(top) && srcIdx != dstIdx {
		lo, hi := srcIdx, dstIdx
		if lo > hi {
			lo, hi = hi, lo
		}
		if hi-lo > 1 {
			diag.DirectAllocationBlocked = true
			diag.ReorganizationRequired = true
			srcName := top[srcIdx].DisplayName()
			dstName := top[dstIdx].DisplayName()
			for i := lo + 1; i < hi; i++ {
				p := top[i]
				diag.BlockingPartitionIDs = append(diag.BlockingPartitionIDs, p.ID)
				diag.BlockingReasons = append(
					diag.BlockingReasons,
					fmt.Sprintf(
						"A partição %s (%s) está localizada entre %s e %s, impedindo a transferência direta sem reorganização.",
						p.DisplayName(), formatBytes(p.SizeBytes), srcName, dstName,
					),
				)
			}
		} else {
			// Adjacent partitions: relocating the right partition is still needed when growing left or shrinking right.
			diag.BlockingReasons = append(
				diag.BlockingReasons,
				fmt.Sprintf(
					"As partições %s e %s são adjacentes; será necessário deslocar a partição à direita para realocar %s com alinhamento de 1 MiB.",
					top[lo].DisplayName(), top[hi].DisplayName(), formatBytes(neededBytes),
				),
			)
		}
	} else if dstIdx >= 0 && dstIdx < len(top) {
		rightAdj := gapBytesBetween(dstIdx, dstIdx+1)
		leftAdj := gapBytesBetween(dstIdx-1, dstIdx)
		if neededBytes > rightAdj {
			diag.DirectAllocationBlocked = true
			diag.ReorganizationRequired = true
			dstName := top[dstIdx].DisplayName()
			if dstIdx+1 < len(top) {
				nb := top[dstIdx+1]
				diag.BlockingPartitionIDs = append(diag.BlockingPartitionIDs, nb.ID)
				diag.BlockingReasons = append(
					diag.BlockingReasons,
					fmt.Sprintf(
						"A partição %s (%s) bloqueia a expansão direta à direita de %s (apenas %s adjacente livre para %s necessários).",
						nb.DisplayName(), formatBytes(nb.SizeBytes), dstName, formatBytes(rightAdj), formatBytes(neededBytes),
					),
				)
			} else if neededBytes > rightAdj+leftAdj {
				diag.BlockingReasons = append(
					diag.BlockingReasons,
					fmt.Sprintf(
						"Não há espaço contíguo suficiente após %s (%s disponível para %s necessários); é preciso compactar lacunas em outras áreas do disco.",
						dstName, formatBytes(rightAdj), formatBytes(neededBytes),
					),
				)
			}
			if leftAdj > 0 && neededBytes <= leftAdj+rightAdj {
				diag.BlockingReasons = append(
					diag.BlockingReasons,
					fmt.Sprintf(
						"Há %s livre imediatamente à esquerda de %s, exigindo deslocar %s para a esquerda antes de estender.",
						formatBytes(leftAdj), dstName, dstName,
					),
				)
			}
		}
	}

	if diag.FragmentedGapCount > 1 && neededBytes > 0 && diag.LargestContiguousGapBytes < neededBytes {
		diag.DirectAllocationBlocked = true
		diag.ReorganizationRequired = true
		diag.BlockingReasons = append(
			diag.BlockingReasons,
			fmt.Sprintf(
				"O espaço livre está fragmentado em %d lacunas (total de %s, maior lacuna contígua de %s), insuficiente para alocar %s diretamente sem compactação.",
				diag.FragmentedGapCount,
				formatBytes(diag.TotalUnallocatedBytes),
				formatBytes(diag.LargestContiguousGapBytes),
				formatBytes(neededBytes),
			),
		)
	}

	if len(diag.MisalignedPartitionIDs) > 0 {
		diag.BlockingReasons = append(
			diag.BlockingReasons,
			fmt.Sprintf(
				"%d partição(ões) não está(ão) alinhada(s) em limite de 1 MiB (recomendado para SSD/NVMe e discos 4Kn).",
				len(diag.MisalignedPartitionIDs),
			),
		)
	}

	return diag
}
