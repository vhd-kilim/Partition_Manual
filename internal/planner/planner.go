package planner

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

type solveOptions struct {
	alignSectors    uint64
	firstAligned    uint64
	pinActiveOS     bool
	allowMoveSystem bool
	realign         bool
	forcedPos       map[int]uint64
}

type dpScore struct {
	reachable      bool
	bytesSaved     uint64
	roleBonus      uint64
	movedCount     int
	totalShiftLBAs uint64
}

func (a dpScore) betterThan(b dpScore) bool {
	if !a.reachable {
		return false
	}
	if !b.reachable {
		return true
	}
	aWeighted := a.bytesSaved
	if aWeighted <= math.MaxUint64-a.roleBonus {
		aWeighted += a.roleBonus
	} else {
		aWeighted = math.MaxUint64
	}
	bWeighted := b.bytesSaved
	if bWeighted <= math.MaxUint64-b.roleBonus {
		bWeighted += b.roleBonus
	} else {
		bWeighted = math.MaxUint64
	}
	if aWeighted != bWeighted {
		return aWeighted > bWeighted
	}
	if a.movedCount != b.movedCount {
		return a.movedCount < b.movedCount
	}
	return a.totalShiftLBAs < b.totalShiftLBAs
}

func isSystemProtected(p model.Partition) bool {
	return p.IsSystemCritical ||
		p.IsActiveOS ||
		p.OSRole == model.RoleEFI ||
		p.OSRole == model.RoleMSR ||
		p.OSRole == model.RoleWinRE
}

func roleStationaryBonus(p model.Partition) uint64 {
	switch p.OSRole {
	case model.RoleEFI:
		return 16 * 1024 * model.OneMiB // 16 GiB preference to keep EFI stationary
	case model.RoleMSR:
		return 1024 * model.OneMiB // 1 GiB preference to keep MSR stationary
	default:
		return 0
	}
}

func isExtFS(fs model.FilesystemType) bool {
	return fs == model.FSExt2 || fs == model.FSExt3 || fs == model.FSExt4
}

func needsFSResize(p model.Partition) bool {
	return p.Filesystem != model.FSUnallocated && p.Filesystem != model.FSUnknown
}

// checkResizeSupported refuses, before anything is moved, resizes the engine cannot do.
func checkResizeSupported(p model.Partition, op model.OperationType) error {
	switch p.Filesystem {
	case model.FSBitLocker:
		return fmt.Errorf("a partição %s está bloqueada pelo BitLocker e não pode mudar de tamanho; desbloqueie-a no Windows e tente de novo", p.DisplayName())
	case model.FSFAT32, model.FSExFAT, model.FSReFS:
		return fmt.Errorf("a partição %s usa %s, e este programa não sabe mudar o tamanho desse formato (só NTFS e, para aumentar, Linux)", p.DisplayName(), strings.ToUpper(string(p.Filesystem)))
	case model.FSBtrfs, model.FSXFS:
		if op == model.OpShrink {
			return fmt.Errorf("a partição Linux %s (%s) não pode ser reduzida a partir do Windows; reduza-a pelo próprio Linux e depois use o espaço livre aqui", p.DisplayName(), p.Filesystem)
		}
	}
	return nil
}

func fsResizeMethod(p model.Partition, disk model.Disk) string {
	switch p.Filesystem {
	case model.FSNTFS:
		return "win32-ntfs"
	case model.FSExt2, model.FSExt3, model.FSExt4:
		if disk.IsSimulated {
			return "image-metadata"
		}
		return "partition-only-resize2fs-in-linux"
	case model.FSUnallocated:
		return "raw"
	default:
		if disk.IsSimulated {
			return "image-metadata"
		}
		switch p.Filesystem {
		case model.FSFAT32, model.FSExFAT, model.FSReFS:
			return "win32-fs"
		case model.FSLinuxSwap:
			return "mkswap"
		case model.FSBtrfs:
			return "partition-only"
		case model.FSXFS:
			return "partition-only"
		default:
			return "raw"
		}
	}
}

func validateBasicDisk(disk model.Disk) (model.Disk, []model.Partition, error) {
	cloned := disk.Clone()
	if kind := table.ManagedDiskKind(cloned); kind != "" {
		return cloned, nil, fmt.Errorf("este disco é gerenciado por %s e não pode ser alterado por este programa sem risco de perder os volumes", kind)
	}
	logSize := diskSectorSize(cloned)
	cloned.LogicalSectorSize = logSize
	if cloned.LastUsableLBA < cloned.FirstUsableLBA {
		return cloned, nil, errors.New("intervalo utilizável do disco inválido (LastUsableLBA < FirstUsableLBA)")
	}
	cloned.RecomputeGaps()
	top := sortedTopLevel(cloned)
	return cloned, top, nil
}

func findTopIndex(top []model.Partition, id string) int {
	for i, p := range top {
		if p.ID == id {
			return i
		}
	}
	return -1
}

// alignedNewLenForPartition computes an aligned new length in sectors when resizing a partition.
// If the partition stays unaligned at start (stationary misaligned partition), it aligns NewEndLBA+1.
func alignedResizeLen(startLBA, targetLenSectors, alignSectors uint64, roundUp bool) uint64 {
	if alignSectors <= 1 {
		return targetLenSectors
	}
	if startLBA%alignSectors == 0 {
		if roundUp {
			return alignUp(targetLenSectors, alignSectors)
		}
		return alignDown(targetLenSectors, alignSectors)
	}
	endExcl := startLBA + targetLenSectors
	var alignedEnd uint64
	if roundUp {
		alignedEnd = alignUp(endExcl, alignSectors)
	} else {
		alignedEnd = alignDown(endExcl, alignSectors)
	}
	if alignedEnd <= startLBA {
		return targetLenSectors
	}
	return alignedEnd - startLBA
}

// solveMinBytesMoved runs an O(n^2) DP solver choosing stationary partitions to minimize
// bytes moved while preserving relative partition order and 1 MiB alignment on moved partitions.
func solveMinBytesMoved(disk model.Disk, top []model.Partition, newLen []uint64, opts solveOptions) ([]uint64, bool) {
	n := len(top)
	if n == 0 {
		return []uint64{}, true
	}
	logSize := diskSectorSize(disk)
	align := opts.alignSectors
	if align == 0 {
		align = 1
	}

	anchorStart := make([]uint64, n)
	canAnchor := make([]bool, n)
	mandatory := make([]bool, n)

	for i, p := range top {
		if newLen[i] == 0 {
			return nil, false
		}
		if pos, forced := opts.forcedPos[i]; forced {
			anchorStart[i] = pos
			mandatory[i] = true
			inRange := pos >= disk.FirstUsableLBA && pos <= disk.LastUsableLBA &&
				newLen[i]-1 <= disk.LastUsableLBA-pos &&
				pos%align == 0
			canAnchor[i] = inRange
			if !inRange {
				return nil, false
			}
			continue
		}

		anchorStart[i] = p.StartLBA
		inRange := p.StartLBA >= disk.FirstUsableLBA &&
			p.StartLBA <= disk.LastUsableLBA &&
			newLen[i]-1 <= disk.LastUsableLBA-p.StartLBA

		isAligned := p.StartLBA%align == 0

		// Determine mandatory pinning.
		if disk.TableType == model.TableMBR && p.IsExtended {
			mandatory[i] = true
		}
		if opts.pinActiveOS && p.IsActiveOS {
			if !(opts.realign && !isAligned) {
				mandatory[i] = true
			}
		}
		if !opts.allowMoveSystem && isSystemProtected(p) {
			if !(opts.realign && !isAligned && !opts.pinActiveOS) {
				mandatory[i] = true
			}
		}

		canAnchor[i] = inRange
		if opts.realign && !isAligned && !mandatory[i] {
			canAnchor[i] = false
		}
		if mandatory[i] && !canAnchor[i] {
			return nil, false
		}
	}

	// Prefix sum of mandatory nodes so hasMandatoryBetween(j, i) is O(1).
	mandPrefix := make([]int, n+1)
	for i := 0; i < n; i++ {
		mandPrefix[i+1] = mandPrefix[i]
		if mandatory[i] {
			mandPrefix[i+1]++
		}
	}
	hasMandatoryBetween := func(j, i int) bool {
		lo := j + 1
		if lo < 0 {
			lo = 0
		}
		if lo >= i {
			return false
		}
		return mandPrefix[i]-mandPrefix[lo] > 0
	}

	// Helper: check if nodes j+1 .. i-1 can be placed cleanly between anchor j and anchor i.
	// Note: nodes indexed -1 (sentinel before first) and n (sentinel after last).
	placeBetween := func(j, i int, out []uint64) bool {
		if hasMandatoryBetween(j, i) {
			return false
		}
		var rawEnd uint64
		if j == -1 {
			rawEnd = disk.FirstUsableLBA
		} else {
			if anchorStart[j] > disk.LastUsableLBA || newLen[j]-1 > disk.LastUsableLBA-anchorStart[j] {
				return false
			}
			rawEnd = anchorStart[j] + newLen[j]
		}

		if j+1 == i {
			// Adjacent anchored nodes with nothing moved between them.
			if i == n {
				// Anchor j was already validated to end at or before LastUsableLBA.
				return true
			}
			return rawEnd <= anchorStart[i]
		}

		cursor := rawEnd
		for k := j + 1; k < i; k++ {
			pos, ok := alignUpChecked(cursor, align)
			if !ok {
				return false
			}
			if pos > disk.LastUsableLBA || newLen[k]-1 > disk.LastUsableLBA-pos {
				return false
			}
			end := pos + newLen[k] - 1
			if i < n && end >= anchorStart[i] {
				return false
			}
			if out != nil {
				out[k] = pos
			}
			cursor = end + 1
		}
		return true
	}

	// dp[idx] corresponds to node idx-1 (so index 0 = sentinel -1, index n+1 = sentinel n).
	dp := make([]dpScore, n+2)
	prev := make([]int, n+2)
	for i := range prev {
		prev[i] = -2
	}
	dp[0] = dpScore{reachable: true}

	for i := 0; i <= n; i++ {
		if i < n && !canAnchor[i] {
			continue
		}
		di := i + 1
		for j := -1; j < i; j++ {
			dj := j + 1
			if !dp[dj].reachable {
				continue
			}
			if !placeBetween(j, i, nil) {
				continue
			}
			cand := dp[dj]
			// Count moved partitions in (j, i) using greedy cursor estimate for tie-breaking.
			if j+1 < i {
				var rawEnd uint64
				if j == -1 {
					rawEnd = disk.FirstUsableLBA
				} else {
					rawEnd = anchorStart[j] + newLen[j]
				}
				cursor := rawEnd
				for k := j + 1; k < i; k++ {
					pos := alignUp(cursor, align)
					if pos != top[k].StartLBA {
						cand.movedCount++
						if pos > top[k].StartLBA {
							cand.totalShiftLBAs += pos - top[k].StartLBA
						} else {
							cand.totalShiftLBAs += top[k].StartLBA - pos
						}
					}
					cursor = pos + newLen[k]
				}
			}
			if i < n {
				if anchorStart[i] == top[i].StartLBA {
					savedLen := top[i].LengthSectors()
					if newLen[i] < savedLen {
						savedLen = newLen[i]
					}
					cand.bytesSaved += savedLen * logSize
					cand.roleBonus += roleStationaryBonus(top[i])
				} else {
					cand.movedCount++
					if anchorStart[i] > top[i].StartLBA {
						cand.totalShiftLBAs += anchorStart[i] - top[i].StartLBA
					} else {
						cand.totalShiftLBAs += top[i].StartLBA - anchorStart[i]
					}
				}
			}
			if cand.betterThan(dp[di]) {
				dp[di] = cand
				prev[di] = j
			}
		}
	}

	if !dp[n+1].reachable {
		return nil, false
	}

	targets := make([]uint64, n)
	cur := n
	for cur > -1 {
		p := prev[cur+1]
		if cur < n {
			targets[cur] = anchorStart[cur]
		}
		placeBetween(p, cur, targets)
		cur = p
	}
	return targets, true
}

// solveCompactSplit packs top[0..splitIdx-1] tightly from firstAligned upward and
// top[splitIdx..n-1] tightly from LastUsableLBA downward so all usable free space
// sits immediately after splitIdx-1 (before splitIdx).
func solveCompactSplit(disk model.Disk, top []model.Partition, newLen []uint64, splitIdx int, align uint64, pinActiveOS, allowMoveSystem bool) ([]uint64, bool) {
	n := len(top)
	if splitIdx < 0 || splitIdx > n {
		return nil, false
	}
	targets := make([]uint64, n)

	cursor, ok := alignUpChecked(disk.FirstUsableLBA, align)
	if !ok {
		return nil, false
	}
	for i := 0; i < splitIdx; i++ {
		pos, ok := alignUpChecked(cursor, align)
		if !ok || pos > disk.LastUsableLBA || newLen[i]-1 > disk.LastUsableLBA-pos {
			return nil, false
		}
		targets[i] = pos
		cursor = pos + newLen[i]
	}
	prefixEnd := cursor

	// Pack suffix from the end of usable space downward.
	// Use tailLimitInclusive to avoid uint64 overflow on LastUsableLBA+1.
	tailLimit := disk.LastUsableLBA
	hasTail := true
	for i := n - 1; i >= splitIdx; i-- {
		if !hasTail || newLen[i]-1 > tailLimit {
			return nil, false
		}
		maxStart := tailLimit - (newLen[i] - 1)
		pos := alignDown(maxStart, align)
		if pos < disk.FirstUsableLBA || pos > disk.LastUsableLBA || newLen[i]-1 > disk.LastUsableLBA-pos {
			return nil, false
		}
		targets[i] = pos
		if pos == 0 {
			hasTail = false
		} else {
			tailLimit = pos - 1
		}
	}

	if splitIdx < n && prefixEnd > targets[splitIdx] {
		return nil, false
	}

	// Enforce pinning and MBR extended-container immutability.
	for i, p := range top {
		if targets[i] != p.StartLBA {
			if disk.TableType == model.TableMBR && p.IsExtended {
				return nil, false
			}
			if pinActiveOS && p.IsActiveOS {
				return nil, false
			}
			if !allowMoveSystem && isSystemProtected(p) {
				return nil, false
			}
		}
	}

	return targets, true
}

func buildSchedule(disk model.Disk, top []model.Partition, targets, newLen []uint64) []model.Operation {
	n := len(top)
	logSize := diskSectorSize(disk)
	curStart := make([]uint64, n)
	curLen := make([]uint64, n)
	for i, p := range top {
		curStart[i] = p.StartLBA
		curLen[i] = p.LengthSectors()
	}

	ops := make([]model.Operation, 0)
	step := 1

	// Pass 1: All OpShrink operations in place.
	for i, p := range top {
		if newLen[i] < curLen[i] {
			oldEnd := curStart[i] + curLen[i] - 1
			newEnd := curStart[i] + newLen[i] - 1
			shrunkBytes := (curLen[i] - newLen[i]) * logSize
			ops = append(ops, model.Operation{
				StepNumber:         step,
				Type:               model.OpShrink,
				PartitionID:        p.ID,
				PartitionLabel:     p.DisplayName(),
				OldStartLBA:        curStart[i],
				OldEndLBA:          oldEnd,
				NewStartLBA:        curStart[i],
				NewEndLBA:          newEnd,
				BytesToCopy:        0,
				SelfOverlaps:       false,
				RequiresVolumeLock: p.DriveLetter != "" || needsFSResize(p),
				RequiresFSResize:   needsFSResize(p),
				FSResizeMethod:     fsResizeMethod(p, disk),
				Reason:             fmt.Sprintf("Reduzir %s em %s para liberar espaço.", p.DisplayName(), formatBytes(shrunkBytes)),
			})
			curLen[i] = newLen[i]
			step++
		}
	}

	// Pass 2: All left-moving OpMove operations in ascending order (CopyForward).
	for i := 0; i < n; i++ {
		if targets[i] < curStart[i] {
			p := top[i]
			oldEnd := curStart[i] + curLen[i] - 1
			newEnd := targets[i] + curLen[i] - 1
			selfOverlap := targets[i]+curLen[i] > curStart[i]
			ops = append(ops, model.Operation{
				StepNumber:         step,
				Type:               model.OpMove,
				PartitionID:        p.ID,
				PartitionLabel:     p.DisplayName(),
				OldStartLBA:        curStart[i],
				OldEndLBA:          oldEnd,
				NewStartLBA:        targets[i],
				NewEndLBA:          newEnd,
				BytesToCopy:        curLen[i] * logSize,
				CopyDirection:      model.CopyForward,
				SelfOverlaps:       selfOverlap,
				RequiresVolumeLock: p.Filesystem != model.FSUnallocated,
				RequiresFSResize:   false,
				Reason:             fmt.Sprintf("Deslocar %s para a esquerda (%s) com alinhamento de 1 MiB.", p.DisplayName(), formatBytes((curStart[i]-targets[i])*logSize)),
			})
			curStart[i] = targets[i]
			step++
		}
	}

	// Pass 3: All right-moving OpMove operations in descending order (CopyBackward when self-overlapping).
	for i := n - 1; i >= 0; i-- {
		if targets[i] > curStart[i] {
			p := top[i]
			oldEnd := curStart[i] + curLen[i] - 1
			newEnd := targets[i] + curLen[i] - 1
			selfOverlap := targets[i] <= oldEnd
			dir := model.CopyForward
			if selfOverlap {
				dir = model.CopyBackward
			}
			ops = append(ops, model.Operation{
				StepNumber:         step,
				Type:               model.OpMove,
				PartitionID:        p.ID,
				PartitionLabel:     p.DisplayName(),
				OldStartLBA:        curStart[i],
				OldEndLBA:          oldEnd,
				NewStartLBA:        targets[i],
				NewEndLBA:          newEnd,
				BytesToCopy:        curLen[i] * logSize,
				CopyDirection:      dir,
				SelfOverlaps:       selfOverlap,
				RequiresVolumeLock: p.Filesystem != model.FSUnallocated,
				RequiresFSResize:   false,
				Reason:             fmt.Sprintf("Deslocar %s para a direita (%s) com cópia segura (%s).", p.DisplayName(), formatBytes((targets[i]-curStart[i])*logSize), dir),
			})
			curStart[i] = targets[i]
			step++
		}
	}

	// Pass 4: All OpExtend operations in place.
	for i, p := range top {
		if newLen[i] > curLen[i] {
			oldEnd := curStart[i] + curLen[i] - 1
			newEnd := curStart[i] + newLen[i] - 1
			grownBytes := (newLen[i] - curLen[i]) * logSize
			ops = append(ops, model.Operation{
				StepNumber:         step,
				Type:               model.OpExtend,
				PartitionID:        p.ID,
				PartitionLabel:     p.DisplayName(),
				OldStartLBA:        curStart[i],
				OldEndLBA:          oldEnd,
				NewStartLBA:        curStart[i],
				NewEndLBA:          newEnd,
				BytesToCopy:        0,
				SelfOverlaps:       false,
				RequiresVolumeLock: p.DriveLetter != "" || needsFSResize(p),
				RequiresFSResize:   needsFSResize(p),
				FSResizeMethod:     fsResizeMethod(p, disk),
				Reason:             fmt.Sprintf("Expandir %s em %s.", p.DisplayName(), formatBytes(grownBytes)),
			})
			curLen[i] = newLen[i]
			step++
		}
	}

	return ops
}

func computeTrimRanges(before, after model.Disk) []model.Gap {
	if !before.IsSSD || !before.TrimSupported {
		return nil
	}
	logSize := diskSectorSize(before)
	first := before.FirstUsableLBA
	last := before.LastUsableLBA
	beforeTop := sortedTopLevel(before)

	type lbaRange struct {
		start uint64
		end   uint64
	}

	ranges := make([]model.Gap, 0)
	for _, g := range after.Gaps {
		gs := g.StartLBA
		ge := g.EndLBA
		if gs < first {
			gs = first
		}
		if ge > last {
			ge = last
		}
		if gs > ge {
			continue
		}

		// Intersect gap with previously occupied top-level partitions.
		var overlaps []lbaRange
		for _, p := range beforeTop {
			if p.StartLBA <= ge && p.EndLBA >= gs {
				os := p.StartLBA
				if os < gs {
					os = gs
				}
				oe := p.EndLBA
				if oe > ge {
					oe = ge
				}
				if os <= oe {
					overlaps = append(overlaps, lbaRange{start: os, end: oe})
				}
			}
		}
		if len(overlaps) == 0 {
			continue
		}
		sort.Slice(overlaps, func(i, j int) bool {
			if overlaps[i].start == overlaps[j].start {
				return overlaps[i].end < overlaps[j].end
			}
			return overlaps[i].start < overlaps[j].start
		})
		merged := []lbaRange{overlaps[0]}
		for _, r := range overlaps[1:] {
			lastM := &merged[len(merged)-1]
			if r.start <= lastM.end+1 {
				if r.end > lastM.end {
					lastM.end = r.end
				}
			} else {
				merged = append(merged, r)
			}
		}
		for _, m := range merged {
			ranges = append(ranges, model.Gap{
				StartLBA:          m.start,
				EndLBA:            m.end,
				SizeBytes:         (m.end - m.start + 1) * logSize,
				BeforePartitionID: g.BeforePartitionID,
				AfterPartitionID:  g.AfterPartitionID,
			})
		}
	}
	if len(ranges) == 0 {
		return nil
	}
	return ranges
}

func finalizePlan(
	before model.Disk,
	top []model.Partition,
	targets, newLen []uint64,
	goalSummary string,
	diag model.SpacingDiagnosis,
	execMode model.ExecutionMode,
	extraWarnings []string,
) (*model.Plan, error) {
	logSize := diskSectorSize(before)
	ops := buildSchedule(before, top, targets, newLen)

	after := before.Clone()
	after.LogicalSectorSize = logSize
	targetByID := make(map[string]struct {
		start uint64
		len   uint64
	}, len(top))
	for i, p := range top {
		targetByID[p.ID] = struct {
			start uint64
			len   uint64
		}{start: targets[i], len: newLen[i]}
	}

	for i := range after.Partitions {
		p := &after.Partitions[i]
		if p.IsLogical {
			continue
		}
		if t, ok := targetByID[p.ID]; ok {
			p.StartLBA = t.start
			p.EndLBA = t.start + t.len - 1
			p.SizeBytes = t.len * logSize
			if p.UsedKnown {
				if p.SizeBytes >= p.UsedBytes {
					p.FreeBytes = p.SizeBytes - p.UsedBytes
				} else {
					p.FreeBytes = 0
				}
			}
			p.Alignment = model.ComputeAlignment(p.StartLBA, logSize)
		}
	}
	after.RecomputeGaps()

	// Collect metrics, warnings, and bootloader notes.
	var totalBytesToCopy uint64
	movedIDs := make(map[string]bool)
	resizedIDs := make(map[string]bool)
	var winREMoved, efiMoved, activeOSMoved, linuxMoved, unknownUsedShrunk, bitlockerTouched bool
	var extShrunk, extGrown []string
	bootloaderNotes := make([]string, 0)

	beforeByID := make(map[string]model.Partition, len(top))
	for _, p := range top {
		beforeByID[p.ID] = p
	}

	for _, op := range ops {
		totalBytesToCopy += op.BytesToCopy
		p := beforeByID[op.PartitionID]
		switch op.Type {
		case model.OpMove:
			movedIDs[p.ID] = true
			if p.OSRole == model.RoleWinRE {
				winREMoved = true
			}
			if p.OSRole == model.RoleEFI {
				efiMoved = true
			}
			if p.IsActiveOS {
				activeOSMoved = true
			}
			if p.OSRole == model.RoleLinux {
				linuxMoved = true
			}
			if p.IsEncrypted && p.Filesystem != model.FSLUKS {
				bitlockerTouched = true
			}
		case model.OpShrink, model.OpExtend:
			if err := checkResizeSupported(p, op.Type); err != nil {
				return nil, err
			}
			resizedIDs[p.ID] = true
			if op.Type == model.OpExtend && (p.Filesystem == model.FSBtrfs || p.Filesystem == model.FSXFS) {
				bootloaderNotes = append(bootloaderNotes, fmt.Sprintf("A partição Linux %s cresce só na tabela de partições. Depois de aplicar, use no Linux \"btrfs filesystem resize max\" (Btrfs) ou \"xfs_growfs\" (XFS) no ponto de montagem para ocupar o espaço novo.", p.DisplayName()))
			}
			if isExtFS(p.Filesystem) {
				if op.Type == model.OpShrink {
					extShrunk = append(extShrunk, p.DisplayName())
				} else {
					extGrown = append(extGrown, p.DisplayName())
				}
			}
			if op.Type == model.OpShrink && !p.UsedKnown && p.MinSizeBytes == 0 && needsFSResize(p) {
				unknownUsedShrunk = true
			}
			if p.IsEncrypted && p.Filesystem != model.FSLUKS {
				bitlockerTouched = true
			}
		}
	}

	warnings := append([]string(nil), extraWarnings...)
	if before.IsReadOnly {
		warnings = append(warnings, "O disco está marcado como somente leitura; este plano serve apenas para pré-visualização e não poderá ser aplicado.")
	}
	if activeOSMoved {
		execMode = model.ExecOfflinePreOSRequired
		warnings = append(warnings, "A partição do sistema operacional ativo (OS) precisa ser movida; a execução requer ambiente offline Pré-OS (WinPE ou mídia de recuperação).")
	}
	if len(extShrunk) > 0 && !before.IsSimulated {
		return nil, fmt.Errorf("a partição Linux %s (ext2/3/4) precisaria ser reduzida, e isso não pode ser feito com segurança a partir do Windows. Reduza-a pelo próprio Linux (ex.: GParted Live), deixando o espaço livre, e depois use esse espaço aqui", strings.Join(extShrunk, ", "))
	}
	if len(extShrunk) > 0 {
		warnings = append(warnings, "Arquivo de imagem: num disco real, reduzir uma partição Linux (ext2/3/4) não é feito pelo Windows; seria preciso reduzi-la antes pelo próprio Linux (ex.: GParted Live).")
	}
	if len(extGrown) > 0 {
		bootloaderNotes = append(bootloaderNotes, fmt.Sprintf("A partição Linux %s cresce só na tabela de partições. Depois de aplicar, inicie o Linux e rode \"sudo resize2fs /dev/<partição>\" para o ext4 ocupar o espaço novo (é seguro e funciona com o sistema ligado). Até lá o Linux funciona normalmente.", strings.Join(extGrown, ", ")))
	}
	if unknownUsedShrunk {
		warnings = append(warnings, "Uma ou mais partições foram reduzidas sem informação prévia de espaço usado; confirme a integridade dos dados antes de executar.")
	}
	if bitlockerTouched {
		warnings = append(warnings, "Partição protegida por BitLocker será alterada; suspenda a proteção ou tenha a chave de recuperação em mãos antes de aplicar.")
	}

	if len(movedIDs) > 0 {
		if before.TableType == model.TableGPT {
			bootloaderNotes = append(bootloaderNotes, "Os identificadores GPT PARTUUID (UniqueGUID) e TypeGUID são preservados ao mover partições.")
		} else if before.TableType == model.TableMBR {
			bootloaderNotes = append(bootloaderNotes, "Em tabelas MBR, verifique se entradas de boot e o setor inicial ativo continuam válidos após o movimento.")
		}
	}
	if winREMoved {
		bootloaderNotes = append(bootloaderNotes, "A partição WinRE foi movida: após concluir, valide seu estado com 'reagentc /info' e reative com 'reagentc /enable' se necessário.")
	}
	if efiMoved {
		bootloaderNotes = append(bootloaderNotes, "A partição EFI foi movida: verifique a ordem de boot UEFI e os arquivos BCD/GRUB (ex.: 'bcdboot' se necessário).")
	}
	if linuxMoved {
		bootloaderNotes = append(bootloaderNotes, "Partições Linux preservam UUID/PARTUUID, mantendo compatibilidade usual com fstab e GRUB.")
	}

	trimRanges := computeTrimRanges(before, after)

	var estSSDWrite uint64 = totalBytesToCopy
	if before.IsSSD && len(ops) > 0 {
		estSSDWrite += uint64(len(ops)) * 2 * model.OneMiB
	}

	speedBps := 110.0 * 1_000_000.0
	if before.MediaType == model.MediaNVMESSD || before.BusType == model.BusNVMe {
		speedBps = 1500.0 * 1_000_000.0
	} else if before.MediaType == model.MediaSATASSD || before.IsSSD {
		speedBps = 400.0 * 1_000_000.0
	}
	var estDur float64
	for _, op := range ops {
		d := float64(op.BytesToCopy) / speedBps
		if d < 0.1 {
			d = 0.1
		}
		estDur += d
	}

	if len(ops) > 0 && !diag.ReorganizationRequired {
		for _, op := range ops {
			if op.Type == model.OpMove {
				diag.ReorganizationRequired = true
				break
			}
		}
	}

	if len(resizedIDs) == 0 && len(movedIDs) == 0 && len(ops) == 0 {
		estDur = 0
		estSSDWrite = 0
	}

	plan := &model.Plan{
		DiskID:                 before.ID,
		GoalSummary:            goalSummary,
		ExecutionMode:          execMode,
		Diagnosis:              diag,
		Operations:             ops,
		BeforeDisk:             before,
		AfterDisk:              after,
		TotalBytesToCopy:       totalBytesToCopy,
		EstimatedSSDWriteBytes: estSSDWrite,
		EstimatedDurationSec:   estDur,
		TrimRangesAfterCommit:  trimRanges,
		Warnings:               warnings,
		BootloaderNotes:        bootloaderNotes,
	}

	if err := VerifyPlan(plan); err != nil {
		return plan, err
	}
	return plan, nil
}

func checkMBRProtected(disk model.Disk, p model.Partition, action string) error {
	if disk.TableType == model.TableMBR && (p.IsExtended || p.IsLogical) {
		return fmt.Errorf(
			"operação '%s' recusada em %s: não é permitido alterar ou mover limites de partição estendida/lógica MBR automaticamente",
			action, p.DisplayName(),
		)
	}
	return nil
}

func trySolveWithOnlineFallback(disk model.Disk, top []model.Partition, newLen []uint64, opts solveOptions) ([]uint64, model.ExecutionMode, bool) {
	onlineOpts := opts
	onlineOpts.pinActiveOS = true
	if targets, ok := solveMinBytesMoved(disk, top, newLen, onlineOpts); ok {
		return targets, model.ExecOnline, true
	}
	offlineOpts := opts
	offlineOpts.pinActiveOS = false
	if targets, ok := solveMinBytesMoved(disk, top, newLen, offlineOpts); ok {
		return targets, model.ExecOfflinePreOSRequired, true
	}
	return nil, model.ExecOnline, false
}

func blockedSystemError(top []model.Partition, reqAllow bool, action string) error {
	if !reqAllow {
		for _, p := range top {
			if isSystemProtected(p) {
				return fmt.Errorf(
					"não foi possível concluir '%s' sem mover partições protegidas do sistema (ex.: %s); habilite AllowMovingSystemPartitions para permitir realocação automática",
					action, p.DisplayName(),
				)
			}
		}
	}
	return fmt.Errorf("não há espaço suficiente ou layout viável no disco para concluir '%s' mantendo a ordem das partições e o alinhamento de 1 MiB", action)
}

// PlanTransfer creates a formally verified plan that transfers AmountBytes from SourcePartitionID to TargetPartitionID.
func PlanTransfer(disk model.Disk, req model.TransferRequest) (*model.Plan, error) {
	if req.AmountBytes == 0 {
		return nil, errors.New("a quantidade a transferir deve ser maior que zero")
	}
	if req.SourcePartitionID == req.TargetPartitionID {
		return nil, errors.New("a partição de origem e a de destino não podem ser iguais")
	}

	before, top, err := validateBasicDisk(disk)
	if err != nil {
		return nil, err
	}
	logSize := diskSectorSize(before)
	alignSectors := before.AlignSectors()
	firstAligned := alignUp(before.FirstUsableLBA, alignSectors)

	srcIdx := findTopIndex(top, req.SourcePartitionID)
	if srcIdx < 0 {
		return nil, fmt.Errorf("partição de origem %q não encontrada (ou é partição lógica MBR não suportada)", req.SourcePartitionID)
	}
	dstIdx := findTopIndex(top, req.TargetPartitionID)
	if dstIdx < 0 {
		return nil, fmt.Errorf("partição de destino %q não encontrada (ou é partição lógica MBR não suportada)", req.TargetPartitionID)
	}

	src := top[srcIdx]
	dst := top[dstIdx]

	if err := checkMBRProtected(before, src, "transferir origem"); err != nil {
		return nil, err
	}
	if err := checkMBRProtected(before, dst, "transferir destino"); err != nil {
		return nil, err
	}

	if dst.IsEncrypted && dst.Filesystem == model.FSLUKS {
		return nil, fmt.Errorf("não é possível expandir automaticamente o volume criptografado LUKS %s", dst.DisplayName())
	}

	oldSrcLen := src.LengthSectors()
	oldDstLen := dst.LengthSectors()

	growSectors := ceilDiv(req.AmountBytes, logSize)
	newDstLen := alignedResizeLen(dst.StartLBA, oldDstLen+growSectors, alignSectors, true)
	actualGrowSectors := newDstLen - oldDstLen

	// Compute minimum allowed length for source (only enforced if source actually shrinks).
	srcMinBytes := effectiveMinSizeBytes(src)
	srcMinSectors := ceilDiv(srcMinBytes, logSize)

	baseNewLen := make([]uint64, len(top))
	for i, p := range top {
		baseNewLen[i] = p.LengthSectors()
	}
	baseNewLen[dstIdx] = newDstLen

	opts := solveOptions{
		alignSectors:    alignSectors,
		firstAligned:    firstAligned,
		allowMoveSystem: req.AllowMovingSystemPartitions,
	}

	diag := diagnoseBlockedAllocation(before, srcIdx, dstIdx, req.AmountBytes)

	var bestTargets []uint64
	var bestNewLen []uint64
	var execMode model.ExecutionMode

	if req.UseExistingFreeFirst {
		// Step 1: check if existing free space suffices without shrinking source at all.
		trySolvePin := func(shrinkLen uint64, pinActiveOS bool) ([]uint64, bool) {
			candLen := make([]uint64, len(baseNewLen))
			copy(candLen, baseNewLen)
			candLen[srcIdx] = shrinkLen
			o := opts
			o.pinActiveOS = pinActiveOS
			return solveMinBytesMoved(before, top, candLen, o)
		}

		// Build monotonically decreasing candidate lengths for source:
		// index 0 = oldSrcLen (no shrink);
		// indices 1..K = aligned lengths strictly less than oldSrcLen down to >= srcMinSectors (and removing at most ~actualGrowSectors).
		buildSrcCandidates := func() []uint64 {
			cands := []uint64{oldSrcLen}
			if src.IsEncrypted && src.Filesystem == model.FSLUKS {
				return cands
			}
			minAllowed := srcMinSectors
			if minAllowed == 0 {
				minAllowed = alignSectors
			}
			// Floor bound: don't shrink source more than aligned grow amount (plus 1 align step if src unaligned).
			var floorLen uint64
			maxRemove := actualGrowSectors
			if src.StartLBA%alignSectors != 0 || oldSrcLen%alignSectors != 0 {
				maxRemove += alignSectors
			}
			if oldSrcLen > maxRemove {
				floorLen = oldSrcLen - maxRemove
			}
			if floorLen < minAllowed {
				floorLen = minAllowed
			}
			if floorLen >= oldSrcLen {
				return cands
			}

			// First aligned candidate strictly below oldSrcLen.
			firstShrink := alignedResizeLen(src.StartLBA, oldSrcLen-1, alignSectors, false)
			if src.StartLBA%alignSectors == 0 {
				firstShrink = alignDown(oldSrcLen-1, alignSectors)
			}
			if firstShrink >= oldSrcLen || firstShrink < floorLen {
				return cands
			}
			// Generate evenly spaced candidates in steps of alignSectors from firstShrink down to >= floorLen.
			step := alignSectors
			if step == 0 {
				step = 1
			}
			count := (firstShrink-floorLen)/step + 1
			for k := uint64(0); k < count; k++ {
				val := firstShrink - k*step
				if val < srcMinSectors {
					break
				}
				cands = append(cands, val)
			}
			return cands
		}

		cands := buildSrcCandidates()
		searchForPin := func(pinActive bool) (int, []uint64, bool) {
			// Check index 0 first (zero shrink!).
			if t, ok := trySolvePin(cands[0], pinActive); ok {
				return 0, t, true
			}
			if len(cands) == 1 {
				return -1, nil, false
			}
			// Check max shrink feasibility first.
			last := len(cands) - 1
			tLast, ok := trySolvePin(cands[last], pinActive)
			if !ok {
				return -1, nil, false
			}
			// Binary search smallest index i in [1..last] that is feasible (minimizing shrink).
			lo, hi := 1, last
			bestI := last
			bestT := tLast
			for lo <= hi {
				mid := lo + (hi-lo)/2
				if t, ok := trySolvePin(cands[mid], pinActive); ok {
					bestI = mid
					bestT = t
					hi = mid - 1
				} else {
					lo = mid + 1
				}
			}
			return bestI, bestT, true
		}

		if idx, t, ok := searchForPin(true); ok {
			bestTargets = t
			bestNewLen = make([]uint64, len(baseNewLen))
			copy(bestNewLen, baseNewLen)
			bestNewLen[srcIdx] = cands[idx]
			execMode = model.ExecOnline
		} else if idx, t, ok := searchForPin(false); ok {
			bestTargets = t
			bestNewLen = make([]uint64, len(baseNewLen))
			copy(bestNewLen, baseNewLen)
			bestNewLen[srcIdx] = cands[idx]
			execMode = model.ExecOfflinePreOSRequired
		} else {
			if src.IsEncrypted && src.Filesystem == model.FSLUKS {
				return nil, fmt.Errorf("espaço livre insuficiente para expandir %s em %s e não é possível reduzir automaticamente o volume LUKS %s", dst.DisplayName(), formatBytes(req.AmountBytes), src.DisplayName())
			}
			availFromSrc := uint64(0)
			if oldSrcLen > srcMinSectors {
				availFromSrc = (oldSrcLen - srcMinSectors) * logSize
			}
			if availFromSrc+diag.TotalUnallocatedBytes < req.AmountBytes {
				return nil, fmt.Errorf(
					"espaço insuficiente para transferir %s de %s para %s (disponível em %s acima do mínimo seguro: %s; espaço livre existente: %s)",
					formatBytes(req.AmountBytes), src.DisplayName(), dst.DisplayName(),
					src.DisplayName(), formatBytes(availFromSrc), formatBytes(diag.TotalUnallocatedBytes),
				)
			}
			return nil, blockedSystemError(top, req.AllowMovingSystemPartitions, "transferir espaço")
		}
	} else {
		if src.IsEncrypted && src.Filesystem == model.FSLUKS {
			return nil, fmt.Errorf("não é possível reduzir automaticamente o volume criptografado LUKS %s", src.DisplayName())
		}
		if actualGrowSectors >= oldSrcLen {
			return nil, fmt.Errorf("a partição de origem %s (%s) é menor do que os %s solicitados", src.DisplayName(), formatBytes(oldSrcLen*logSize), formatBytes(req.AmountBytes))
		}
		newSrcLen := alignedResizeLen(src.StartLBA, oldSrcLen-actualGrowSectors, alignSectors, false)
		if newSrcLen == 0 || newSrcLen*logSize < srcMinBytes {
			return nil, fmt.Errorf(
				"não é possível reduzir %s abaixo do tamanho mínimo seguro %s (solicitado: %s)",
				src.DisplayName(), formatBytes(srcMinBytes), formatBytes(newSrcLen*logSize),
			)
		}
		baseNewLen[srcIdx] = newSrcLen
		t, mode, ok := trySolveWithOnlineFallback(before, top, baseNewLen, opts)
		if !ok {
			// Check if 1 extra alignment step slack helps when unaligned partitions shift.
			if src.StartLBA%alignSectors != 0 || oldSrcLen%alignSectors != 0 {
				if newSrcLen > alignSectors && (newSrcLen-alignSectors)*logSize >= srcMinBytes {
					baseNewLen[srcIdx] = newSrcLen - alignSectors
					t, mode, ok = trySolveWithOnlineFallback(before, top, baseNewLen, opts)
				}
			}
		}
		if !ok {
			return nil, blockedSystemError(top, req.AllowMovingSystemPartitions, "transferir espaço")
		}
		bestTargets = t
		bestNewLen = baseNewLen
		execMode = mode
	}

	// If a resized partition originally had a misaligned start and the solver moved it to an aligned start,
	// ensure its new length is also a multiple of alignSectors when feasible.
	if alignSectors > 1 {
		realignCand := make([]uint64, len(bestNewLen))
		copy(realignCand, bestNewLen)
		changed := false
		if bestTargets[dstIdx] != dst.StartLBA && realignCand[dstIdx]%alignSectors != 0 {
			realignCand[dstIdx] = alignUp(oldDstLen+growSectors, alignSectors)
			changed = true
		}
		if bestTargets[srcIdx] != src.StartLBA && realignCand[srcIdx] != oldSrcLen && realignCand[srcIdx]%alignSectors != 0 {
			down := alignDown(realignCand[srcIdx], alignSectors)
			if down > 0 && down*logSize >= srcMinBytes {
				realignCand[srcIdx] = down
				changed = true
			} else {
				up := alignUp(realignCand[srcIdx], alignSectors)
				if up < oldSrcLen {
					realignCand[srcIdx] = up
					changed = true
				}
			}
		}
		if changed {
			if t2, m2, ok2 := trySolveWithOnlineFallback(before, top, realignCand, opts); ok2 {
				bestTargets, execMode, bestNewLen = t2, m2, realignCand
			}
		}
	}

	goal := fmt.Sprintf("Transferir %s de %s para %s", formatBytes(req.AmountBytes), src.DisplayName(), dst.DisplayName())
	if bestNewLen[srcIdx] == oldSrcLen {
		goal = fmt.Sprintf("Expandir %s em %s usando espaço livre existente (sem reduzir %s)", dst.DisplayName(), formatBytes(req.AmountBytes), src.DisplayName())
	}
	return finalizePlan(before, top, bestTargets, bestNewLen, goal, diag, execMode, nil)
}

// PlanResize creates a formally verified plan to resize PartitionID to NewSizeBytes,
// reorganizing neighboring partitions if necessary while minimizing bytes moved.
func PlanResize(disk model.Disk, req model.ResizeRequest) (*model.Plan, error) {
	if req.NewSizeBytes == 0 {
		return nil, errors.New("o novo tamanho da partição deve ser maior que zero")
	}
	before, top, err := validateBasicDisk(disk)
	if err != nil {
		return nil, err
	}
	logSize := diskSectorSize(before)
	alignSectors := before.AlignSectors()
	firstAligned := alignUp(before.FirstUsableLBA, alignSectors)

	idx := findTopIndex(top, req.PartitionID)
	if idx < 0 {
		return nil, fmt.Errorf("partição %q não encontrada (ou é partição lógica MBR não suportada)", req.PartitionID)
	}
	p := top[idx]
	if err := checkMBRProtected(before, p, "redimensionar"); err != nil {
		return nil, err
	}

	oldLen := p.LengthSectors()
	oldBytes := oldLen * logSize
	if req.NewSizeBytes == oldBytes {
		targets := make([]uint64, len(top))
		newLen := make([]uint64, len(top))
		for i, tp := range top {
			targets[i] = tp.StartLBA
			newLen[i] = tp.LengthSectors()
		}
		diag := DiagnoseDisk(before)
		return finalizePlan(before, top, targets, newLen, fmt.Sprintf("Manter %s em %s (sem alterações)", p.DisplayName(), formatBytes(oldBytes)), diag, model.ExecOnline, nil)
	}

	if p.IsEncrypted && p.Filesystem == model.FSLUKS {
		return nil, fmt.Errorf("não é possível redimensionar automaticamente o volume criptografado LUKS %s", p.DisplayName())
	}

	minBytes := effectiveMinSizeBytes(p)
	var newLenSectors uint64
	var neededBytes uint64

	if req.NewSizeBytes < oldBytes {
		// Shrinking.
		if req.NewSizeBytes < minBytes {
			return nil, fmt.Errorf(
				"não é possível reduzir %s para %s: abaixo do tamanho mínimo seguro de %s",
				p.DisplayName(), formatBytes(req.NewSizeBytes), formatBytes(minBytes),
			)
		}
		targetSectors := ceilDiv(req.NewSizeBytes, logSize)
		newLenSectors = alignedResizeLen(p.StartLBA, targetSectors, alignSectors, true)
		if newLenSectors >= oldLen {
			down := alignedResizeLen(p.StartLBA, targetSectors, alignSectors, false)
			if down > 0 && down*logSize >= minBytes {
				newLenSectors = down
			} else {
				newLenSectors = oldLen
			}
		}
		if newLenSectors*logSize < minBytes {
			return nil, fmt.Errorf(
				"não é possível reduzir %s para %s (alinhado em 1 MiB): abaixo do tamanho mínimo seguro de %s",
				p.DisplayName(), formatBytes(newLenSectors*logSize), formatBytes(minBytes),
			)
		}
	} else {
		// Growing.
		neededBytes = req.NewSizeBytes - oldBytes
		targetSectors := ceilDiv(req.NewSizeBytes, logSize)
		newLenSectors = alignedResizeLen(p.StartLBA, targetSectors, alignSectors, true)
	}

	newLen := make([]uint64, len(top))
	for i, tp := range top {
		newLen[i] = tp.LengthSectors()
	}
	newLen[idx] = newLenSectors

	diag := diagnoseBlockedAllocation(before, -1, idx, neededBytes)
	opts := solveOptions{
		alignSectors:    alignSectors,
		firstAligned:    firstAligned,
		allowMoveSystem: req.AllowMovingSystemPartitions,
	}

	targets, execMode, ok := trySolveWithOnlineFallback(before, top, newLen, opts)
	if !ok {
		if req.NewSizeBytes > oldBytes && diag.TotalUnallocatedBytes < neededBytes {
			return nil, fmt.Errorf(
				"espaço livre insuficiente no disco para expandir %s em %s (espaço não alocado total: %s)",
				p.DisplayName(), formatBytes(neededBytes), formatBytes(diag.TotalUnallocatedBytes),
			)
		}
		return nil, blockedSystemError(top, req.AllowMovingSystemPartitions, "redimensionar partição")
	}

	// If the resized partition originally had a misaligned start and the solver moved it
	// to an aligned start, ensure its new length is also a multiple of alignSectors.
	if targets[idx] != p.StartLBA && alignSectors > 1 && newLen[idx]%alignSectors != 0 {
		alignedLen := make([]uint64, len(newLen))
		copy(alignedLen, newLen)
		alignedLen[idx] = alignUp(ceilDiv(req.NewSizeBytes, logSize), alignSectors)
		if req.NewSizeBytes < oldBytes && alignedLen[idx] >= oldLen {
			down := alignDown(ceilDiv(req.NewSizeBytes, logSize), alignSectors)
			if down > 0 && down*logSize >= minBytes {
				alignedLen[idx] = down
			}
		}
		if t2, m2, ok2 := trySolveWithOnlineFallback(before, top, alignedLen, opts); ok2 {
			targets, execMode, newLen = t2, m2, alignedLen
			newLenSectors = alignedLen[idx]
		}
	}

	action := "Expandir"
	if newLenSectors < oldLen {
		action = "Reduzir"
	} else if newLenSectors == oldLen {
		action = "Manter"
	}
	goal := fmt.Sprintf("%s %s de %s para %s", action, p.DisplayName(), formatBytes(oldBytes), formatBytes(newLenSectors*logSize))
	return finalizePlan(before, top, targets, newLen, goal, diag, execMode, nil)
}

// PlanCompact coalesces fragmented unallocated gaps (optionally placing all free space right after
// KeepFreeAfterPartitionID) and optionally realigns misaligned partitions to 1 MiB.
func PlanCompact(disk model.Disk, req model.CompactRequest) (*model.Plan, error) {
	before, top, err := validateBasicDisk(disk)
	if err != nil {
		return nil, err
	}
	alignSectors := before.AlignSectors()
	firstAligned := alignUp(before.FirstUsableLBA, alignSectors)
	diag := DiagnoseDisk(before)

	newLen := make([]uint64, len(top))
	for i, p := range top {
		newLen[i] = p.LengthSectors()
	}

	if len(top) == 0 {
		return finalizePlan(before, top, []uint64{}, newLen, "Disco sem partições para compactar", diag, model.ExecOnline, nil)
	}

	scoreTargets := func(targets []uint64) dpScore {
		s := dpScore{reachable: true}
		logSize := diskSectorSize(before)
		for i, p := range top {
			if targets[i] == p.StartLBA {
				s.bytesSaved += p.LengthSectors() * logSize
				s.roleBonus += roleStationaryBonus(p)
			} else {
				s.movedCount++
				if targets[i] > p.StartLBA {
					s.totalShiftLBAs += targets[i] - p.StartLBA
				} else {
					s.totalShiftLBAs += p.StartLBA - targets[i]
				}
			}
		}
		return s
	}

	if req.KeepFreeAfterPartitionID != "" {
		idx := findTopIndex(top, req.KeepFreeAfterPartitionID)
		if idx < 0 {
			return nil, fmt.Errorf("partição %q não encontrada para posicionar espaço livre", req.KeepFreeAfterPartitionID)
		}
		splitIdx := idx + 1
		if targets, ok := solveCompactSplit(before, top, newLen, splitIdx, alignSectors, true, req.AllowMovingSystemPartitions); ok {
			goal := fmt.Sprintf("Compactar lacunas e consolidar espaço livre após %s", top[idx].DisplayName())
			return finalizePlan(before, top, targets, newLen, goal, diag, model.ExecOnline, nil)
		}
		if targets, ok := solveCompactSplit(before, top, newLen, splitIdx, alignSectors, false, req.AllowMovingSystemPartitions); ok {
			goal := fmt.Sprintf("Compactar lacunas e consolidar espaço livre após %s", top[idx].DisplayName())
			return finalizePlan(before, top, targets, newLen, goal, diag, model.ExecOfflinePreOSRequired, nil)
		}
		return nil, blockedSystemError(top, req.AllowMovingSystemPartitions, "compactar espaço livre")
	}

	// No KeepFreeAfterPartitionID specified.
	// If there is no fragmentation, only realign via minimum-bytes-moved DP when requested.
	if diag.FragmentedGapCount <= 1 {
		if !req.RealignTo1MiB || len(diag.MisalignedPartitionIDs) == 0 {
			targets := make([]uint64, len(top))
			for i, p := range top {
				targets[i] = p.StartLBA
			}
			return finalizePlan(before, top, targets, newLen, "Disco já está compacto e alinhado", diag, model.ExecOnline, nil)
		}
		opts := solveOptions{
			alignSectors:    alignSectors,
			firstAligned:    firstAligned,
			allowMoveSystem: req.AllowMovingSystemPartitions,
			realign:         true,
		}
		targets, execMode, ok := trySolveWithOnlineFallback(before, top, newLen, opts)
		if !ok {
			return nil, blockedSystemError(top, req.AllowMovingSystemPartitions, "realinhar partições para 1 MiB")
		}
		return finalizePlan(before, top, targets, newLen, "Realinhar partições em limites de 1 MiB para SSD/4Kn", diag, execMode, nil)
	}

	// Multiple fragmented gaps: evaluate all split points 0..n to coalesce into a single gap with minimal bytes moved.
	findBestSplit := func(pinActive bool) ([]uint64, bool) {
		var bestTargets []uint64
		var bestScore dpScore
		for s := 0; s <= len(top); s++ {
			t, ok := solveCompactSplit(before, top, newLen, s, alignSectors, pinActive, req.AllowMovingSystemPartitions)
			if !ok {
				continue
			}
			sc := scoreTargets(t)
			if sc.betterThan(bestScore) {
				bestScore = sc
				bestTargets = t
			}
		}
		return bestTargets, bestTargets != nil
	}

	if targets, ok := findBestSplit(true); ok {
		goal := fmt.Sprintf("Compactar %d lacunas fragmentadas em um único espaço livre contíguo", diag.FragmentedGapCount)
		if req.RealignTo1MiB {
			goal += " com alinhamento de 1 MiB"
		}
		return finalizePlan(before, top, targets, newLen, goal, diag, model.ExecOnline, nil)
	}
	if targets, ok := findBestSplit(false); ok {
		goal := fmt.Sprintf("Compactar %d lacunas fragmentadas em um único espaço livre contíguo", diag.FragmentedGapCount)
		if req.RealignTo1MiB {
			goal += " com alinhamento de 1 MiB"
		}
		return finalizePlan(before, top, targets, newLen, goal, diag, model.ExecOfflinePreOSRequired, nil)
	}
	return nil, blockedSystemError(top, req.AllowMovingSystemPartitions, "compactar lacunas fragmentadas")
}

// PlanMove creates a formally verified plan to relocate PartitionID to TargetStartLBA (aligned to 1 MiB),
// optionally shifting neighboring partitions via the minimum-bytes-moved DP solver.
func PlanMove(disk model.Disk, req model.MoveRequest) (*model.Plan, error) {
	before, top, err := validateBasicDisk(disk)
	if err != nil {
		return nil, err
	}
	alignSectors := before.AlignSectors()
	firstAligned := alignUp(before.FirstUsableLBA, alignSectors)

	idx := findTopIndex(top, req.PartitionID)
	if idx < 0 {
		return nil, fmt.Errorf("partição %q não encontrada (ou é partição lógica MBR não suportada)", req.PartitionID)
	}
	p := top[idx]
	if err := checkMBRProtected(before, p, "mover"); err != nil {
		return nil, err
	}

	pLen := p.LengthSectors()
	if req.TargetStartLBA < before.FirstUsableLBA || req.TargetStartLBA > before.LastUsableLBA {
		return nil, fmt.Errorf("LBA de destino %d fora dos limites utilizáveis [%d, %d]", req.TargetStartLBA, before.FirstUsableLBA, before.LastUsableLBA)
	}
	if pLen == 0 || pLen-1 > before.LastUsableLBA-firstAligned {
		return nil, fmt.Errorf("partição %s não cabe alinhada nos limites utilizáveis do disco", p.DisplayName())
	}

	maxAlignedStart := alignDown(before.LastUsableLBA-(pLen-1), alignSectors)
	targetLBA := alignDown(req.TargetStartLBA, alignSectors)
	upCand, upOK := alignUpChecked(req.TargetStartLBA, alignSectors)
	if upOK && upCand <= maxAlignedStart && upCand >= firstAligned {
		if targetLBA < firstAligned || (upCand-req.TargetStartLBA) < (req.TargetStartLBA-targetLBA) {
			targetLBA = upCand
		}
	}
	if targetLBA < firstAligned {
		targetLBA = firstAligned
	}
	if targetLBA > maxAlignedStart {
		targetLBA = maxAlignedStart
	}

	var extraWarnings []string
	if targetLBA != req.TargetStartLBA {
		extraWarnings = append(extraWarnings, fmt.Sprintf("O LBA inicial solicitado (%d) foi ajustado para %d para respeitar o alinhamento de 1 MiB e os limites do disco.", req.TargetStartLBA, targetLBA))
	}

	newLen := make([]uint64, len(top))
	for i, tp := range top {
		newLen[i] = tp.LengthSectors()
	}

	diag := DiagnoseDisk(before)

	// No-op if already at target.
	if targetLBA == p.StartLBA {
		targets := make([]uint64, len(top))
		for i, tp := range top {
			targets[i] = tp.StartLBA
		}
		return finalizePlan(before, top, targets, newLen, fmt.Sprintf("Partição %s já está em LBA %d", p.DisplayName(), targetLBA), diag, model.ExecOnline, extraWarnings)
	}

	if !req.AllowAutoShiftNeighbors {
		targets := make([]uint64, len(top))
		for i, tp := range top {
			targets[i] = tp.StartLBA
		}
		targets[idx] = targetLBA
		newEnd := targetLBA + pLen - 1
		for i, tp := range top {
			if i == idx {
				continue
			}
			if targetLBA <= tp.EndLBA && newEnd >= tp.StartLBA {
				return nil, fmt.Errorf(
					"não é possível mover %s para LBA %d sem sobrepor %s; habilite AllowAutoShiftNeighbors para realocar vizinhos automaticamente",
					p.DisplayName(), targetLBA, tp.DisplayName(),
				)
			}
			if (i < idx && tp.EndLBA >= targetLBA) || (i > idx && tp.StartLBA <= newEnd) {
				return nil, fmt.Errorf(
					"mover %s para LBA %d inverteria a ordem relativa em relação a %s; habilite AllowAutoShiftNeighbors",
					p.DisplayName(), targetLBA, tp.DisplayName(),
				)
			}
		}
		execMode := model.ExecOnline
		if p.IsActiveOS {
			execMode = model.ExecOfflinePreOSRequired
		}
		goal := fmt.Sprintf("Mover %s para LBA %d", p.DisplayName(), targetLBA)
		return finalizePlan(before, top, targets, newLen, goal, diag, execMode, extraWarnings)
	}

	opts := solveOptions{
		alignSectors:    alignSectors,
		firstAligned:    firstAligned,
		allowMoveSystem: true,
		forcedPos:       map[int]uint64{idx: targetLBA},
	}

	targets, execMode, ok := trySolveWithOnlineFallback(before, top, newLen, opts)
	if !ok {
		return nil, fmt.Errorf("não é possível mover %s para LBA %d preservando a ordem relativa e os limites utilizáveis do disco", p.DisplayName(), targetLBA)
	}
	if p.IsActiveOS {
		execMode = model.ExecOfflinePreOSRequired
	}
	goal := fmt.Sprintf("Mover %s para LBA %d (com ajuste automático de vizinhos)", p.DisplayName(), targetLBA)
	return finalizePlan(before, top, targets, newLen, goal, diag, execMode, extraWarnings)
}
