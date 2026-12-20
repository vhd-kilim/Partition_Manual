package planner

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

const (
	giB = 1024 * model.OneMiB
)

func makePart(id string, idx int, startMiB, sizeMiB uint64, logSize uint64, label string, fs model.FilesystemType, role model.OSRole, usedMiB uint64) model.Partition {
	sectorsPerMiB := model.OneMiB / logSize
	start := startMiB * sectorsPerMiB
	length := sizeMiB * sectorsPerMiB
	end := start + length - 1
	sizeBytes := sizeMiB * model.OneMiB
	usedBytes := usedMiB * model.OneMiB
	return model.Partition{
		ID:               id,
		Index:            idx,
		StartLBA:         start,
		EndLBA:           end,
		SizeBytes:        sizeBytes,
		Label:            label,
		Filesystem:       fs,
		OSRole:           role,
		UsedBytes:        usedBytes,
		FreeBytes:        sizeBytes - usedBytes,
		UsedKnown:        true,
		IsActiveOS:       role == model.RoleWindowsActive,
		IsSystemCritical: role == model.RoleEFI || role == model.RoleMSR || role == model.RoleWinRE || role == model.RoleWindowsActive,
		Alignment:        model.ComputeAlignment(start, logSize),
	}
}

func makeDualBootWinLinuxDisk(simulated bool) model.Disk {
	const logSize = uint64(512)
	const totalMiB = uint64(117 + 250*1024 + 1024 + 200*1024 + 1) // tightly packed (~451 GiB)
	totalSectors := totalMiB * (model.OneMiB / logSize)

	efi := makePart("efi", 1, 1, 100, logSize, "EFI", model.FSFAT32, model.RoleEFI, 30)
	msr := makePart("msr", 2, 101, 16, logSize, "MSR", model.FSUnknown, model.RoleMSR, 16)
	msr.UsedKnown = false
	msr.MinSizeBytes = 16 * model.OneMiB

	win := makePart("win11", 3, 117, 250*1024, logSize, "Windows 11", model.FSNTFS, model.RoleWindowsActive, 120*1024)
	win.DriveLetter = "C:"
	winre := makePart("winre", 4, 117+250*1024, 1024, logSize, "WinRE", model.FSNTFS, model.RoleWinRE, 600)
	ubuntu := makePart("ubuntu", 5, 117+250*1024+1024, 200*1024, logSize, "Ubuntu", model.FSExt4, model.RoleLinux, 80*1024)

	d := model.Disk{
		ID:                 "disk-nvme-0",
		DiskNumber:         0,
		Model:              "NVMe SSD Test",
		MediaType:          model.MediaNVMESSD,
		BusType:            model.BusNVMe,
		IsSSD:              true,
		TrimSupported:      true,
		LogicalSectorSize:  logSize,
		PhysicalSectorSize: 4096,
		TotalSectors:       totalSectors,
		SizeBytes:          totalMiB * model.OneMiB,
		TableType:          model.TableGPT,
		FirstUsableLBA:     34,
		LastUsableLBA:      totalSectors - 34,
		Partitions:         []model.Partition{efi, msr, win, winre, ubuntu},
		IsSimulated:        simulated,
	}
	d.RecomputeGaps()
	return d
}

func findPart(t *testing.T, d model.Disk, id string) model.Partition {
	t.Helper()
	for _, p := range d.Partitions {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("partition %q not found in disk", id)
	return model.Partition{}
}

func TestDualBoot_WinToUbuntu_OnlinePinned(t *testing.T) {
	disk := makeDualBootWinLinuxDisk(true)
	winBefore := findPart(t, disk, "win11")
	ubuntuBefore := findPart(t, disk, "ubuntu")

	plan, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "win11",
		TargetPartitionID:           "ubuntu",
		AmountBytes:                 40 * giB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("PlanTransfer failed: %v", err)
	}
	if !plan.Verified {
		t.Fatalf("expected verified plan")
	}
	if plan.ExecutionMode != model.ExecOnline {
		t.Fatalf("expected ExecOnline, got %s (warnings: %v)", plan.ExecutionMode, plan.Warnings)
	}
	if !plan.Diagnosis.DirectAllocationBlocked {
		t.Fatalf("expected DirectAllocationBlocked=true due to WinRE")
	}
	if len(plan.Diagnosis.BlockingPartitionIDs) != 1 || plan.Diagnosis.BlockingPartitionIDs[0] != "winre" {
		t.Fatalf("expected blocking partition winre, got %v", plan.Diagnosis.BlockingPartitionIDs)
	}

	winAfter := findPart(t, plan.AfterDisk, "win11")
	ubuntuAfter := findPart(t, plan.AfterDisk, "ubuntu")
	if winAfter.StartLBA != winBefore.StartLBA {
		t.Fatalf("expected active C: StartLBA pinned (%d), got %d", winBefore.StartLBA, winAfter.StartLBA)
	}
	if winAfter.SizeBytes != winBefore.SizeBytes-40*giB {
		t.Fatalf("expected win11 shrunk by 40 GiB, got %d -> %d", winBefore.SizeBytes, winAfter.SizeBytes)
	}
	if ubuntuAfter.SizeBytes != ubuntuBefore.SizeBytes+40*giB {
		t.Fatalf("expected ubuntu grown by 40 GiB, got %d -> %d", ubuntuBefore.SizeBytes, ubuntuAfter.SizeBytes)
	}

	// Verify FSResizeMethod reflects realistic methods even in simulated mode.
	var sawNTFS, sawExt4 bool
	for _, op := range plan.Operations {
		if op.PartitionID == "win11" && op.Type == model.OpShrink {
			sawNTFS = op.FSResizeMethod == "win32-ntfs"
		}
		if op.PartitionID == "ubuntu" && op.Type == model.OpExtend {
			sawExt4 = op.FSResizeMethod == "image-metadata"
		}
	}
	if !sawNTFS || !sawExt4 {
		t.Fatalf("expected win32-ntfs and image-metadata methods, got ops: %+v", plan.Operations)
	}

	// Verify WinRE bootloader note.
	joinedNotes := strings.Join(plan.BootloaderNotes, " ")
	if !strings.Contains(joinedNotes, "reagentc") {
		t.Fatalf("expected reagentc note in BootloaderNotes, got %v", plan.BootloaderNotes)
	}

	// Verify idempotent PlanHash.
	hash1 := plan.PlanHash
	if err := VerifyPlan(plan); err != nil {
		t.Fatalf("second VerifyPlan failed: %v", err)
	}
	if plan.PlanHash != hash1 {
		t.Fatalf("PlanHash not idempotent: %s vs %s", hash1, plan.PlanHash)
	}
}

func TestDualBoot_UbuntuToWin_OnlinePinned(t *testing.T) {
	disk := makeDualBootWinLinuxDisk(true)
	winBefore := findPart(t, disk, "win11")
	ubuntuBefore := findPart(t, disk, "ubuntu")

	plan, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "ubuntu",
		TargetPartitionID:           "win11",
		AmountBytes:                 30 * giB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("PlanTransfer Ubuntu->Win11 failed: %v", err)
	}
	if !plan.Verified {
		t.Fatalf("expected verified plan")
	}
	if plan.ExecutionMode != model.ExecOnline {
		t.Fatalf("expected ExecOnline because active Win11 stays pinned on left, got %s", plan.ExecutionMode)
	}
	winAfter := findPart(t, plan.AfterDisk, "win11")
	ubuntuAfter := findPart(t, plan.AfterDisk, "ubuntu")
	if winAfter.StartLBA != winBefore.StartLBA {
		t.Fatalf("expected active C: start pinned, got %d -> %d", winBefore.StartLBA, winAfter.StartLBA)
	}
	if winAfter.SizeBytes != winBefore.SizeBytes+30*giB {
		t.Fatalf("expected win11 grown by 30 GiB, got %d -> %d", winBefore.SizeBytes, winAfter.SizeBytes)
	}
	if ubuntuAfter.SizeBytes != ubuntuBefore.SizeBytes-30*giB {
		t.Fatalf("expected ubuntu shrunk by 30 GiB, got %d -> %d", ubuntuBefore.SizeBytes, ubuntuAfter.SizeBytes)
	}
	// Right-moving WinRE should use CopyBackward with SelfOverlaps=true (1 GiB shifted by 30 GiB -> non-overlapping!).
	// Check Ubuntu (200 GiB -> 170 GiB, shifted right by 30 GiB -> self-overlapping CopyBackward!).
	var foundUbuntuMove bool
	for _, op := range plan.Operations {
		if op.PartitionID == "ubuntu" && op.Type == model.OpMove {
			foundUbuntuMove = true
			if op.CopyDirection != model.CopyBackward || !op.SelfOverlaps {
				t.Fatalf("expected ubuntu right-move to use CopyBackward+SelfOverlaps, got %+v", op)
			}
		}
	}
	if !foundUbuntuMove {
		t.Fatalf("expected ubuntu OpMove")
	}
	// Space freed past end of original Ubuntu overlaps old Ubuntu, so TRIM range should be emitted on SSD.
	// Wait: WinRE moved right by 30 GiB and Ubuntu shrunk by 30 GiB so its end stays in the exact same place;
	// verify TRIM safety check passes regardless.
	for _, c := range plan.SafetyChecks {
		if !c.Passed {
			t.Fatalf("safety check %s failed: %s", c.Code, c.Detail)
		}
	}
}

func TestDualBoot_ActiveWindowsOnRightOfLinux_OfflineRequired(t *testing.T) {
	const logSize = uint64(512)
	const totalMiB = uint64(101 + 150*1024 + 200*1024 + 1) // tightly packed (~350 GiB)
	totalSectors := totalMiB * (model.OneMiB / logSize)

	efi := makePart("efi", 1, 1, 100, logSize, "EFI", model.FSFAT32, model.RoleEFI, 30)
	ubuntu := makePart("ubuntu", 2, 101, 150*1024, logSize, "Ubuntu", model.FSExt4, model.RoleLinux, 50*1024)
	win := makePart("win11", 3, 101+150*1024, 200*1024, logSize, "Windows 11", model.FSNTFS, model.RoleWindowsActive, 80*1024)
	win.DriveLetter = "C:"

	disk := model.Disk{
		ID:                 "disk-reversed",
		MediaType:          model.MediaSATASSD,
		IsSSD:              true,
		TrimSupported:      true,
		LogicalSectorSize:  logSize,
		PhysicalSectorSize: 4096,
		TotalSectors:       totalSectors,
		SizeBytes:          totalMiB * model.OneMiB,
		TableType:          model.TableGPT,
		FirstUsableLBA:     34,
		LastUsableLBA:      totalSectors - 34,
		Partitions:         []model.Partition{efi, ubuntu, win},
		IsSimulated:        true,
	}
	disk.RecomputeGaps()

	// Direction 1: Ubuntu -> Win11 (active C: must move left).
	p1, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "ubuntu",
		TargetPartitionID:           "win11",
		AmountBytes:                 25 * giB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("Ubuntu->Win11 failed: %v", err)
	}
	if p1.ExecutionMode != model.ExecOfflinePreOSRequired {
		t.Fatalf("expected ExecOfflinePreOSRequired, got %s", p1.ExecutionMode)
	}
	if !strings.Contains(strings.Join(p1.Warnings, " "), "WinPE") {
		t.Fatalf("expected WinPE warning, got %v", p1.Warnings)
	}

	// Direction 2: Win11 -> Ubuntu (active C: must move right).
	p2, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "win11",
		TargetPartitionID:           "ubuntu",
		AmountBytes:                 25 * giB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("Win11->Ubuntu failed: %v", err)
	}
	if p2.ExecutionMode != model.ExecOfflinePreOSRequired {
		t.Fatalf("expected ExecOfflinePreOSRequired, got %s", p2.ExecutionMode)
	}
	// Shrinking right-most Win11 directly leaves 25 GiB unallocated overlapping old Win11 -> TRIM range emitted!
	shrinkPlan, err := PlanResize(disk, model.ResizeRequest{
		PartitionID:                 "win11",
		NewSizeBytes:                175 * giB,
		AllowMovingSystemPartitions: true,
	})
	if err != nil {
		t.Fatalf("Win11 shrink failed: %v", err)
	}
	if len(shrinkPlan.TrimRangesAfterCommit) == 0 {
		t.Fatalf("expected non-empty TrimRangesAfterCommit on SSD after shrinking right-most Windows")
	}
}

func TestDualWindows_BothDirections(t *testing.T) {
	const logSize = uint64(512)
	const totalMiB = uint64(101 + 330*1024 + 220*1024 + 1) // tightly packed (~550 GiB)
	totalSectors := totalMiB * (model.OneMiB / logSize)

	efi := makePart("efi", 1, 1, 100, logSize, "EFI", model.FSFAT32, model.RoleEFI, 30)
	win10 := makePart("win10", 2, 101, 180*1024, logSize, "Windows 10", model.FSNTFS, model.RoleWindowsOther, 70*1024)
	win10.DriveLetter = "D:"
	data := makePart("data", 3, 101+180*1024, 150*1024, logSize, "Dados", model.FSNTFS, model.RoleData, 50*1024)
	data.DriveLetter = "E:"
	win11 := makePart("win11", 4, 101+330*1024, 220*1024, logSize, "Windows 11", model.FSNTFS, model.RoleWindowsActive, 90*1024)
	win11.DriveLetter = "C:"

	disk := model.Disk{
		ID:                 "disk-dualwin",
		MediaType:          model.MediaNVMESSD,
		BusType:            model.BusNVMe,
		IsSSD:              true,
		TrimSupported:      true,
		LogicalSectorSize:  logSize,
		PhysicalSectorSize: 4096,
		TotalSectors:       totalSectors,
		SizeBytes:          totalMiB * model.OneMiB,
		TableType:          model.TableGPT,
		FirstUsableLBA:     34,
		LastUsableLBA:      totalSectors - 34,
		Partitions:         []model.Partition{efi, win10, data, win11},
		IsSimulated:        true,
	}
	disk.RecomputeGaps()

	// Win10 -> Win11 (active Win11 is on right -> offline).
	p1, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "win10",
		TargetPartitionID:           "win11",
		AmountBytes:                 20 * giB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("Win10->Win11 failed: %v", err)
	}
	if p1.ExecutionMode != model.ExecOfflinePreOSRequired {
		t.Fatalf("expected ExecOfflinePreOSRequired, got %s", p1.ExecutionMode)
	}
	if !p1.Diagnosis.DirectAllocationBlocked || p1.Diagnosis.BlockingPartitionIDs[0] != "data" {
		t.Fatalf("expected data to be reported as blocking partition, got %+v", p1.Diagnosis)
	}

	// Flip active OS to Win10 on left; Win10 -> Win11 should now be online!
	disk.Partitions[1].IsActiveOS = true
	disk.Partitions[1].OSRole = model.RoleWindowsActive
	disk.Partitions[3].IsActiveOS = false
	disk.Partitions[3].OSRole = model.RoleWindowsOther

	p2, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "win10",
		TargetPartitionID:           "win11",
		AmountBytes:                 20 * giB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("Win10(active)->Win11 failed: %v", err)
	}
	if p2.ExecutionMode != model.ExecOnline {
		t.Fatalf("expected ExecOnline, got %s", p2.ExecutionMode)
	}
}

func TestFragmentedNVMe_4Kn_CompactAndRealign(t *testing.T) {
	const logSize = uint64(4096)            // 4Kn
	sectorsPerMiB := model.OneMiB / logSize // 256
	const totalMiB = uint64(1024)
	totalSectors := totalMiB * sectorsPerMiB

	p1 := makePart("p1", 1, 1, 100, logSize, "EFI", model.FSFAT32, model.RoleEFI, 20)
	// Gap 1: 101..150 (50 MiB)
	p2 := makePart("p2", 2, 150, 200, logSize, "Dados A", model.FSNTFS, model.RoleData, 80)
	// Shift p2 start by 3 sectors (misaligned 4Kn, not 1 MiB).
	p2.StartLBA += 3
	p2.EndLBA += 3
	p2.Alignment = model.ComputeAlignment(p2.StartLBA, logSize)

	// Gap 2: ~350..420 (70 MiB)
	p3 := makePart("p3", 3, 420, 200, logSize, "Dados B", model.FSNTFS, model.RoleData, 50)
	// Gap 3: 620..end (~404 MiB)

	disk := model.Disk{
		ID:                 "disk-4kn",
		MediaType:          model.MediaNVMESSD,
		BusType:            model.BusNVMe,
		IsSSD:              true,
		TrimSupported:      true,
		LogicalSectorSize:  logSize,
		PhysicalSectorSize: 4096,
		TotalSectors:       totalSectors,
		SizeBytes:          totalMiB * model.OneMiB,
		TableType:          model.TableGPT,
		FirstUsableLBA:     6,
		LastUsableLBA:      totalSectors - 6,
		Partitions:         []model.Partition{p1, p2, p3},
		IsSimulated:        true,
	}
	// Intentionally leave disk.Gaps empty to test recomputation.

	diag := DiagnoseDisk(disk)
	if diag.FragmentedGapCount != 3 {
		t.Fatalf("expected 3 fragmented gaps, got %d", diag.FragmentedGapCount)
	}
	if len(diag.MisalignedPartitionIDs) != 1 || diag.MisalignedPartitionIDs[0] != "p2" {
		t.Fatalf("expected misaligned p2, got %v", diag.MisalignedPartitionIDs)
	}

	plan, err := PlanCompact(disk, model.CompactRequest{
		RealignTo1MiB:               true,
		AllowMovingSystemPartitions: true,
	})
	if err != nil {
		t.Fatalf("PlanCompact failed: %v", err)
	}
	if !plan.Verified {
		t.Fatalf("expected verified compact plan")
	}

	afterDiag := DiagnoseDisk(plan.AfterDisk)
	if len(afterDiag.MisalignedPartitionIDs) != 0 {
		t.Fatalf("expected all partitions 1 MiB aligned after compact, got %v", afterDiag.MisalignedPartitionIDs)
	}
	if afterDiag.FragmentedGapCount > 1 {
		t.Fatalf("expected gaps coalesced into <=1 significant gap, got %d (%+v)", afterDiag.FragmentedGapCount, plan.AfterDisk.Gaps)
	}
	if len(plan.TrimRangesAfterCommit) == 0 {
		t.Fatalf("expected TRIM ranges on NVMe SSD after compaction moved partitions")
	}

	// Test KeepFreeAfterPartitionID="p1".
	planAfterP1, err := PlanCompact(disk, model.CompactRequest{
		KeepFreeAfterPartitionID:    "p1",
		RealignTo1MiB:               true,
		AllowMovingSystemPartitions: true,
	})
	if err != nil {
		t.Fatalf("PlanCompact KeepFreeAfter failed: %v", err)
	}
	var largestGap model.Gap
	for _, g := range planAfterP1.AfterDisk.Gaps {
		if g.SizeBytes > largestGap.SizeBytes {
			largestGap = g
		}
	}
	if largestGap.BeforePartitionID != "p1" || largestGap.AfterPartitionID != "p2" {
		t.Fatalf("expected largest gap between p1 and p2, got %+v", largestGap)
	}
}

func TestSafetyRejectionsAndEdgeCases(t *testing.T) {
	disk := makeDualBootWinLinuxDisk(true)

	// 1. Disallow moving WinRE when AllowMovingSystemPartitions is false.
	if _, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "win11",
		TargetPartitionID:           "ubuntu",
		AmountBytes:                 10 * giB,
		AllowMovingSystemPartitions: false,
	}); err == nil {
		t.Fatalf("expected error when moving WinRE is disallowed")
	}

	// 2. Reject shrinking below UsedBytes + safety margin when MinSizeBytes == 0.
	if _, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "win11",
		TargetPartitionID:           "ubuntu",
		AmountBytes:                 130 * giB, // win11 has 120 GiB used + 256 MiB margin
		AllowMovingSystemPartitions: true,
	}); err == nil {
		t.Fatalf("expected error when shrinking below UsedBytes + safety margin")
	}

	// 3. Reject insufficient space in PlanResize.
	if _, err := PlanResize(disk, model.ResizeRequest{
		PartitionID:                 "ubuntu",
		NewSizeBytes:                400 * giB,
		AllowMovingSystemPartitions: true,
	}); err == nil {
		t.Fatalf("expected error for insufficient disk space")
	}

	// 4. Reject LUKS resize/transfer, allow raw move.
	luksDisk := model.Disk{
		ID:                 "disk-luks",
		MediaType:          model.MediaHDD,
		IsSSD:              false,
		TrimSupported:      false,
		LogicalSectorSize:  512,
		PhysicalSectorSize: 512,
		TotalSectors:       2000 * 2048,
		SizeBytes:          2000 * model.OneMiB,
		TableType:          model.TableGPT,
		FirstUsableLBA:     34,
		LastUsableLBA:      2000*2048 - 34,
		Partitions: []model.Partition{
			makePart("luks1", 1, 10, 500, 512, "LUKS", model.FSLUKS, model.RoleLinux, 200),
		},
		IsSimulated: true,
	}
	luksDisk.Partitions[0].IsEncrypted = true
	luksDisk.RecomputeGaps()
	if _, err := PlanResize(luksDisk, model.ResizeRequest{PartitionID: "luks1", NewSizeBytes: 700 * model.OneMiB}); err == nil {
		t.Fatalf("expected LUKS resize to be rejected")
	}
	movePlan, err := PlanMove(luksDisk, model.MoveRequest{PartitionID: "luks1", TargetStartLBA: 100 * 2048})
	if err != nil {
		t.Fatalf("expected raw move of LUKS to succeed, got %v", err)
	}
	if len(movePlan.TrimRangesAfterCommit) != 0 {
		t.Fatalf("expected zero TRIM ranges on HDD")
	}

	// 5. Refuse MBR extended/logical modification.
	mbrDisk := model.Disk{
		ID:                 "disk-mbr",
		MediaType:          model.MediaHDD,
		LogicalSectorSize:  512,
		PhysicalSectorSize: 512,
		TotalSectors:       2000 * 2048,
		SizeBytes:          2000 * model.OneMiB,
		TableType:          model.TableMBR,
		FirstUsableLBA:     2048,
		LastUsableLBA:      2000*2048 - 1,
		Partitions: []model.Partition{
			makePart("p1", 1, 1, 500, 512, "Primária", model.FSNTFS, model.RoleData, 100),
			{
				ID:         "ext",
				Index:      2,
				StartLBA:   501 * 2048,
				EndLBA:     1501*2048 - 1,
				SizeBytes:  1000 * model.OneMiB,
				IsExtended: true,
				Label:      "Extended",
				Filesystem: model.FSUnknown,
				Alignment:  model.Align1MiB,
			},
			{
				ID:         "log1",
				Index:      5,
				StartLBA:   502 * 2048,
				EndLBA:     900*2048 - 1,
				SizeBytes:  398 * model.OneMiB,
				IsLogical:  true,
				Label:      "Logical",
				Filesystem: model.FSExt4,
				Alignment:  model.Align1MiB,
			},
		},
		IsSimulated: true,
	}
	mbrDisk.RecomputeGaps()
	if _, err := PlanMove(mbrDisk, model.MoveRequest{PartitionID: "ext", TargetStartLBA: 600 * 2048}); err == nil {
		t.Fatalf("expected MBR extended move to be refused")
	}
	if _, err := PlanResize(mbrDisk, model.ResizeRequest{PartitionID: "log1", NewSizeBytes: 300 * model.OneMiB}); err == nil {
		t.Fatalf("expected MBR logical resize to be refused")
	}

	// 6. Small 16 MiB partition with 4 MiB used stays shrinkable.
	tinyDisk := model.Disk{
		ID:                 "disk-tiny",
		MediaType:          model.MediaSATASSD,
		IsSSD:              true,
		TrimSupported:      true,
		LogicalSectorSize:  512,
		PhysicalSectorSize: 512,
		TotalSectors:       64 * 2048,
		SizeBytes:          64 * model.OneMiB,
		TableType:          model.TableGPT,
		FirstUsableLBA:     34,
		LastUsableLBA:      64*2048 - 34,
		Partitions: []model.Partition{
			makePart("small", 1, 1, 16, 512, "Small", model.FSNTFS, model.RoleData, 4),
		},
		IsSimulated: true,
	}
	tinyDisk.RecomputeGaps()
	tinyPlan, err := PlanResize(tinyDisk, model.ResizeRequest{PartitionID: "small", NewSizeBytes: 8 * model.OneMiB})
	if err != nil {
		t.Fatalf("expected small 16 MiB partition to shrink to 8 MiB, got %v", err)
	}
	if !tinyPlan.Verified {
		t.Fatalf("expected verified tiny plan")
	}

	// 7. Non-simulated ext4 growth is partition-only (no WSL2) and stays online,
	// with a note telling the user to run resize2fs from Linux afterwards.
	realDisk := makeDualBootWinLinuxDisk(false)
	realDisk.TotalSectors += 40 * 1024 * 2048
	realDisk.SizeBytes += 40 * giB
	realDisk.LastUsableLBA = realDisk.TotalSectors - 34
	realDisk.RecomputeGaps()
	extPlan, err := PlanResize(realDisk, model.ResizeRequest{
		PartitionID:                 "ubuntu",
		NewSizeBytes:                220 * giB,
		AllowMovingSystemPartitions: true,
	})
	if err != nil {
		t.Fatalf("real ext4 resize failed: %v", err)
	}
	if extPlan.ExecutionMode == model.ExecExternalFSResizeNeeded {
		t.Fatalf("ext4 growth must not require external tools (WSL2), got %s", extPlan.ExecutionMode)
	}
	if !strings.Contains(strings.Join(extPlan.BootloaderNotes, " "), "resize2fs") {
		t.Fatalf("expected resize2fs-in-Linux note, got %v", extPlan.BootloaderNotes)
	}
	for _, w := range append(append([]string{}, extPlan.Warnings...), extPlan.BootloaderNotes...) {
		if strings.Contains(w, "WSL2/e2fsprogs") {
			t.Fatalf("plan still mentions WSL2 requirement: %q", w)
		}
	}

	// 8. Non-simulated ext4 shrink is refused with an actionable message.
	_, err = PlanResize(realDisk, model.ResizeRequest{
		PartitionID:                 "ubuntu",
		NewSizeBytes:                100 * giB,
		AllowMovingSystemPartitions: true,
	})
	if err == nil || !strings.Contains(err.Error(), "Linux") {
		t.Fatalf("expected real ext4 shrink to be refused, got %v", err)
	}
}

func TestUseExistingFreeFirst(t *testing.T) {
	const logSize = uint64(512)
	const totalMiB = uint64(400)
	totalSectors := totalMiB * 2048

	src := makePart("src", 1, 1, 100, logSize, "Origem", model.FSNTFS, model.RoleData, 50)
	dst := makePart("dst", 2, 101, 100, logSize, "Destino", model.FSNTFS, model.RoleData, 50)
	// Existing free space after dst: 199 MiB.

	disk := model.Disk{
		ID:                 "disk-free",
		MediaType:          model.MediaNVMESSD,
		IsSSD:              true,
		TrimSupported:      true,
		LogicalSectorSize:  logSize,
		PhysicalSectorSize: 4096,
		TotalSectors:       totalSectors,
		SizeBytes:          totalMiB * model.OneMiB,
		TableType:          model.TableGPT,
		FirstUsableLBA:     34,
		LastUsableLBA:      totalSectors - 34,
		Partitions:         []model.Partition{src, dst},
		IsSimulated:        true,
	}
	disk.RecomputeGaps()

	// Case A: Transfer 30 MiB with UseExistingFreeFirst=true -> src should NOT shrink at all!
	p1, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "src",
		TargetPartitionID:           "dst",
		AmountBytes:                 30 * model.OneMiB,
		UseExistingFreeFirst:        true,
		AllowMovingSystemPartitions: true,
	})
	if err != nil {
		t.Fatalf("UseExistingFreeFirst full cover failed: %v", err)
	}
	if findPart(t, p1.AfterDisk, "src").SizeBytes != 100*model.OneMiB {
		t.Fatalf("expected src unchanged, got %d", findPart(t, p1.AfterDisk, "src").SizeBytes)
	}
	if findPart(t, p1.AfterDisk, "dst").SizeBytes != 130*model.OneMiB {
		t.Fatalf("expected dst grown to 130 MiB, got %d", findPart(t, p1.AfterDisk, "dst").SizeBytes)
	}

	// Case B: Shrink total disk so only 10 MiB free exists; transfer 30 MiB -> src shrinks only by 20 MiB!
	tight := disk.Clone()
	tight.TotalSectors = 211 * 2048
	tight.SizeBytes = 211 * model.OneMiB
	tight.LastUsableLBA = 211*2048 - 1
	tight.RecomputeGaps()
	p2, err := PlanTransfer(tight, model.TransferRequest{
		SourcePartitionID:           "src",
		TargetPartitionID:           "dst",
		AmountBytes:                 30 * model.OneMiB,
		UseExistingFreeFirst:        true,
		AllowMovingSystemPartitions: true,
	})
	if err != nil {
		t.Fatalf("UseExistingFreeFirst partial cover failed: %v", err)
	}
	if findPart(t, p2.AfterDisk, "src").SizeBytes != 80*model.OneMiB {
		t.Fatalf("expected src shrunk by only 20 MiB shortfall (to 80 MiB), got %d", findPart(t, p2.AfterDisk, "src").SizeBytes)
	}
	if findPart(t, p2.AfterDisk, "dst").SizeBytes != 130*model.OneMiB {
		t.Fatalf("expected dst grown to 130 MiB, got %d", findPart(t, p2.AfterDisk, "dst").SizeBytes)
	}
}

func TestPlanMove_AutoShiftNeighbors(t *testing.T) {
	const logSize = uint64(512)
	disk := model.Disk{
		ID:                 "disk-move",
		MediaType:          model.MediaNVMESSD,
		IsSSD:              true,
		TrimSupported:      true,
		LogicalSectorSize:  logSize,
		PhysicalSectorSize: 4096,
		TotalSectors:       500 * 2048,
		SizeBytes:          500 * model.OneMiB,
		TableType:          model.TableGPT,
		FirstUsableLBA:     34,
		LastUsableLBA:      500*2048 - 34,
		Partitions: []model.Partition{
			makePart("p1", 1, 1, 100, logSize, "P1", model.FSNTFS, model.RoleData, 10),
			makePart("p2", 2, 101, 100, logSize, "P2", model.FSNTFS, model.RoleData, 10),
			makePart("p3", 3, 201, 100, logSize, "P3", model.FSNTFS, model.RoleData, 10),
		},
		IsSimulated: true,
	}
	disk.RecomputeGaps()

	// Moving p2 right into p3 without auto-shift should fail.
	if _, err := PlanMove(disk, model.MoveRequest{
		PartitionID:             "p2",
		TargetStartLBA:          150 * 2048,
		AllowAutoShiftNeighbors: false,
	}); err == nil {
		t.Fatalf("expected PlanMove without AllowAutoShiftNeighbors to reject overlap")
	}

	// With auto-shift, p3 shifts right cleanly and p1 stays stationary.
	plan, err := PlanMove(disk, model.MoveRequest{
		PartitionID:             "p2",
		TargetStartLBA:          150 * 2048,
		AllowAutoShiftNeighbors: true,
	})
	if err != nil {
		t.Fatalf("PlanMove with auto-shift failed: %v", err)
	}
	if findPart(t, plan.AfterDisk, "p1").StartLBA != 1*2048 {
		t.Fatalf("expected p1 stationary")
	}
	if findPart(t, plan.AfterDisk, "p2").StartLBA != 150*2048 {
		t.Fatalf("expected p2 at 150 MiB")
	}
	if findPart(t, plan.AfterDisk, "p3").StartLBA < 250*2048 {
		t.Fatalf("expected p3 shifted to >=250 MiB")
	}
}

func TestVerifyPlan_DetectsTampering(t *testing.T) {
	disk := makeDualBootWinLinuxDisk(true)
	plan, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "win11",
		TargetPartitionID:           "ubuntu",
		AmountBytes:                 10 * giB,
		AllowMovingSystemPartitions: true,
	})
	if err != nil {
		t.Fatalf("PlanTransfer failed: %v", err)
	}

	// Tamper copy direction on an OpMove.
	tampered := *plan
	tampered.Operations = append([]model.Operation(nil), plan.Operations...)
	foundMove := false
	for i := range tampered.Operations {
		if tampered.Operations[i].Type == model.OpMove {
			tampered.Operations[i].CopyDirection = model.CopyBackward // left move requires CopyForward!
			foundMove = true
			break
		}
	}
	if !foundMove {
		t.Fatalf("expected at least one OpMove to tamper with")
	}
	if err := VerifyPlan(&tampered); err == nil {
		t.Fatalf("expected VerifyPlan to fail on wrong copy direction")
	}

	// Tamper TRIM range to overlap final partition.
	tamperedTrim := *plan
	ap := plan.AfterDisk.Partitions[0]
	tamperedTrim.TrimRangesAfterCommit = []model.Gap{{StartLBA: ap.StartLBA, EndLBA: ap.StartLBA + 10, SizeBytes: 11 * 512}}
	if err := VerifyPlan(&tamperedTrim); err == nil {
		t.Fatalf("expected VerifyPlan to fail on unsafe TRIM range")
	}

	// Verify zero-move DP optimality when ample trailing free space already exists behind Ubuntu.
	roomy := disk.Clone()
	roomy.TotalSectors += 60 * 1024 * 2048
	roomy.SizeBytes += 60 * giB
	roomy.LastUsableLBA = roomy.TotalSectors - 34
	roomy.RecomputeGaps()
	roomyPlan, err := PlanTransfer(roomy, model.TransferRequest{
		SourcePartitionID:           "win11",
		TargetPartitionID:           "ubuntu",
		AmountBytes:                 10 * giB,
		UseExistingFreeFirst:        false,
		AllowMovingSystemPartitions: false,
	})
	if err != nil {
		t.Fatalf("expected roomy DP plan to avoid moving WinRE, got %v", err)
	}
	if roomyPlan.TotalBytesToCopy != 0 {
		t.Fatalf("expected 0 bytes copied when trailing space exists, got %d", roomyPlan.TotalBytesToCopy)
	}
}

func TestRandomizedPropertyVerification(t *testing.T) {
	rng := rand.New(rand.NewSource(20261219))
	sectorSizes := []uint64{512, 4096}
	roles := []model.OSRole{model.RoleData, model.RoleLinux, model.RoleWindowsOther, model.RoleWinRE}

	verifiedCount := 0
	for iter := 0; iter < 300; iter++ {
		logSize := sectorSizes[rng.Intn(len(sectorSizes))]
		sectorsPerMiB := model.OneMiB / logSize
		numParts := 2 + rng.Intn(5)

		cursorMiB := uint64(1 + rng.Intn(8))
		parts := make([]model.Partition, 0, numParts)
		activeIdx := rng.Intn(numParts)

		for i := 0; i < numParts; i++ {
			sizeMiB := uint64(8 + rng.Intn(120))
			usedMiB := uint64(rng.Intn(int(sizeMiB - 2)))
			role := roles[rng.Intn(len(roles))]
			fs := model.FSNTFS
			if role == model.RoleLinux {
				fs = model.FSExt4
			}
			if i == activeIdx {
				role = model.RoleWindowsActive
				fs = model.FSNTFS
			}
			start := cursorMiB * sectorsPerMiB
			// Occasionally misalign non-active partitions.
			if rng.Intn(5) == 0 && i != activeIdx {
				offset := uint64(1 + rng.Intn(int(sectorsPerMiB-1)))
				start += offset
			}
			end := start + sizeMiB*sectorsPerMiB - 1
			p := model.Partition{
				ID:               fmt.Sprintf("p%d", i+1),
				Index:            i + 1,
				StartLBA:         start,
				EndLBA:           end,
				SizeBytes:        sizeMiB * model.OneMiB,
				Label:            fmt.Sprintf("Part%d", i+1),
				Filesystem:       fs,
				OSRole:           role,
				UsedBytes:        usedMiB * model.OneMiB,
				FreeBytes:        (sizeMiB - usedMiB) * model.OneMiB,
				UsedKnown:        true,
				IsActiveOS:       i == activeIdx,
				IsSystemCritical: i == activeIdx || role == model.RoleWinRE,
				Alignment:        model.ComputeAlignment(start, logSize),
			}
			parts = append(parts, p)
			gapMiB := uint64(0)
			if rng.Intn(2) == 0 {
				gapMiB = uint64(rng.Intn(40))
			}
			cursorMiB = (end+1+sectorsPerMiB-1)/sectorsPerMiB + gapMiB
		}

		// Occasionally inject a tiny sub-1MiB MSR partition if space before p0 exists.
		if rng.Intn(4) == 0 && parts[0].StartLBA >= 2*sectorsPerMiB {
			tinyStart := sectorsPerMiB
			tinyEnd := tinyStart + 16 - 1
			if tinyEnd < parts[0].StartLBA {
				msr := model.Partition{
					ID:               "msr-tiny",
					Index:            0,
					StartLBA:         tinyStart,
					EndLBA:           tinyEnd,
					SizeBytes:        16 * logSize,
					Label:            "MSR-Tiny",
					Filesystem:       model.FSUnknown,
					OSRole:           model.RoleMSR,
					MinSizeBytes:     16 * logSize,
					IsSystemCritical: true,
					Alignment:        model.ComputeAlignment(tinyStart, logSize),
				}
				parts = append([]model.Partition{msr}, parts...)
			}
		}

		trailingMiB := uint64(rng.Intn(120))
		totalMiB := cursorMiB + trailingMiB
		totalSectors := totalMiB * sectorsPerMiB
		isSSD := rng.Intn(3) != 0
		disk := model.Disk{
			ID:                 fmt.Sprintf("rand-%d", iter),
			MediaType:          model.MediaNVMESSD,
			IsSSD:              isSSD,
			TrimSupported:      isSSD && rng.Intn(2) == 0,
			LogicalSectorSize:  logSize,
			PhysicalSectorSize: 4096,
			TotalSectors:       totalSectors,
			SizeBytes:          totalMiB * model.OneMiB,
			TableType:          model.TableGPT,
			FirstUsableLBA:     34 / (logSize / 512),
			LastUsableLBA:      totalSectors - 34/(logSize/512),
			Partitions:         parts,
			IsSimulated:        true,
		}
		disk.RecomputeGaps()

		var plan *model.Plan
		var err error
		switch iter % 4 {
		case 0:
			src := parts[rng.Intn(len(parts))]
			dst := parts[rng.Intn(len(parts))]
			if src.ID == dst.ID {
				continue
			}
			amt := uint64(1+rng.Intn(50)) * model.OneMiB
			plan, err = PlanTransfer(disk, model.TransferRequest{
				SourcePartitionID:           src.ID,
				TargetPartitionID:           dst.ID,
				AmountBytes:                 amt,
				UseExistingFreeFirst:        rng.Intn(2) == 0,
				AllowMovingSystemPartitions: true,
				PreferOnlineMode:            true,
			})
		case 1:
			p := parts[rng.Intn(len(parts))]
			newMiB := uint64(4 + rng.Intn(160))
			plan, err = PlanResize(disk, model.ResizeRequest{
				PartitionID:                 p.ID,
				NewSizeBytes:                newMiB * model.OneMiB,
				AllowMovingSystemPartitions: true,
				PreferOnlineMode:            true,
			})
		case 2:
			keepAfter := ""
			if rng.Intn(2) == 0 {
				keepAfter = parts[rng.Intn(len(parts))].ID
			}
			plan, err = PlanCompact(disk, model.CompactRequest{
				KeepFreeAfterPartitionID:    keepAfter,
				RealignTo1MiB:               rng.Intn(2) == 0,
				AllowMovingSystemPartitions: true,
			})
		case 3:
			p := parts[rng.Intn(len(parts))]
			targetMiB := uint64(1 + rng.Intn(int(totalMiB-1)))
			plan, err = PlanMove(disk, model.MoveRequest{
				PartitionID:             p.ID,
				TargetStartLBA:          targetMiB * sectorsPerMiB,
				AllowAutoShiftNeighbors: rng.Intn(2) == 0,
			})
		}

		if err != nil {
			// VerifyPlan should not have passed on an errored plan; just ensure errors are graceful.
			continue
		}
		if !plan.Verified {
			t.Fatalf("iter %d returned unverified plan without error", iter)
		}
		if err := VerifyPlan(plan); err != nil {
			t.Fatalf("iter %d VerifyPlan failed on accepted plan: %v\nops: %+v", iter, err, plan.Operations)
		}
		verifiedCount++
	}
	if verifiedCount < 150 {
		t.Fatalf("expected at least 150 verified random plans, got %d", verifiedCount)
	}
	t.Logf("verified %d/300 randomized plans cleanly", verifiedCount)
}

func TestAlignSectorsMalformedPhysicalSectorNoPanic(t *testing.T) {
	cases := []struct {
		name string
		disk model.Disk
		want uint64
	}{
		{
			name: "physical_smaller_than_logical_non_divisor",
			disk: model.Disk{LogicalSectorSize: 4096, PhysicalSectorSize: 3000},
			want: 256,
		},
		{
			name: "physical_one_byte",
			disk: model.Disk{LogicalSectorSize: 512, PhysicalSectorSize: 1},
			want: 2048,
		},
		{
			name: "zero_logical_zero_physical",
			disk: model.Disk{LogicalSectorSize: 0, PhysicalSectorSize: 0},
			want: 2048,
		},
		{
			name: "logical_4kn_physical_4kn",
			disk: model.Disk{LogicalSectorSize: 4096, PhysicalSectorSize: 4096},
			want: 256,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.disk.AlignSectors()
			if got != tc.want {
				t.Fatalf("AlignSectors() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestVerifyPlanRejectsTamperedMoveBytesToCopy(t *testing.T) {
	disk := makeDualBootWinLinuxDisk(true)
	plan, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "win11",
		TargetPartitionID:           "ubuntu",
		AmountBytes:                 30 * giB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("PlanTransfer failed: %v", err)
	}
	moveIdx := -1
	for i, op := range plan.Operations {
		if op.Type == model.OpMove {
			moveIdx = i
			break
		}
	}
	if moveIdx < 0 {
		t.Fatal("expected at least one OpMove in plan")
	}

	orig := plan.Operations[moveIdx].BytesToCopy
	plan.Operations[moveIdx].BytesToCopy = orig - 512
	if err := VerifyPlan(plan); err == nil {
		t.Fatal("expected VerifyPlan to reject truncated OpMove.BytesToCopy")
	}
	if plan.Verified {
		t.Fatal("plan.Verified must be false after truncated BytesToCopy")
	}

	plan.Operations[moveIdx].BytesToCopy = orig + 512
	if err := VerifyPlan(plan); err == nil {
		t.Fatal("expected VerifyPlan to reject inflated OpMove.BytesToCopy")
	}
}

func TestVerifyPlanRejectsInvertedOldBoundsNoUnderflow(t *testing.T) {
	disk := makeDualBootWinLinuxDisk(true)
	plan, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "win11",
		TargetPartitionID:           "ubuntu",
		AmountBytes:                 20 * giB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("PlanTransfer failed: %v", err)
	}
	if len(plan.Operations) == 0 {
		t.Fatal("expected operations")
	}
	plan.Operations[0].OldStartLBA = 5000
	plan.Operations[0].OldEndLBA = 4000
	if err := VerifyPlan(plan); err == nil {
		t.Fatal("expected VerifyPlan to reject inverted OldEndLBA < OldStartLBA")
	}
	if plan.Verified {
		t.Fatal("plan.Verified must be false on inverted OldBounds")
	}
}

func TestVerifyPlanRejectsGeometryMismatchAndExtendedMutation(t *testing.T) {
	disk := makeDualBootWinLinuxDisk(true)
	basePlan, err := PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           "win11",
		TargetPartitionID:           "ubuntu",
		AmountBytes:                 20 * giB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("PlanTransfer failed: %v", err)
	}

	// Geometry mismatch: AfterDisk.TableType altered.
	p1 := *basePlan
	p1.BeforeDisk = basePlan.BeforeDisk.Clone()
	p1.AfterDisk = basePlan.AfterDisk.Clone()
	p1.AfterDisk.TableType = model.TableMBR
	if err := VerifyPlan(&p1); err == nil {
		t.Fatal("expected VerifyPlan to reject TableType mismatch")
	}

	// Geometry mismatch: AfterDisk.LastUsableLBA altered.
	p2 := *basePlan
	p2.BeforeDisk = basePlan.BeforeDisk.Clone()
	p2.AfterDisk = basePlan.AfterDisk.Clone()
	p2.AfterDisk.LastUsableLBA -= 2048
	if err := VerifyPlan(&p2); err == nil {
		t.Fatal("expected VerifyPlan to reject LastUsableLBA mismatch")
	}

	// Geometry mismatch: invalid LogicalSectorSize (non-power-of-two).
	p3 := *basePlan
	p3.BeforeDisk = basePlan.BeforeDisk.Clone()
	p3.AfterDisk = basePlan.AfterDisk.Clone()
	p3.BeforeDisk.LogicalSectorSize = 600
	p3.AfterDisk.LogicalSectorSize = 600
	if err := VerifyPlan(&p3); err == nil {
		t.Fatal("expected VerifyPlan to reject invalid LogicalSectorSize")
	}

	// Extended MBR container mutation check.
	extDisk := model.Disk{
		ID:                 "mbr-ext",
		LogicalSectorSize:  512,
		PhysicalSectorSize: 512,
		TotalSectors:       200 * 2048,
		SizeBytes:          200 * model.OneMiB,
		TableType:          model.TableMBR,
		MBRSignature:       0x12345678,
		FirstUsableLBA:     2048,
		LastUsableLBA:      200*2048 - 1,
		Partitions: []model.Partition{
			{ID: "p1", Index: 1, StartLBA: 2048, EndLBA: 50*2048 - 1, SizeBytes: 49 * model.OneMiB, Filesystem: model.FSNTFS},
			{ID: "p2", Index: 2, StartLBA: 50 * 2048, EndLBA: 150*2048 - 1, SizeBytes: 100 * model.OneMiB, IsExtended: true, MBRType: 0x0F},
			{ID: "p5", Index: 5, StartLBA: 51 * 2048, EndLBA: 100*2048 - 1, SizeBytes: 49 * model.OneMiB, IsLogical: true, Filesystem: model.FSExt4},
		},
	}
	extAfter := extDisk.Clone()
	extAfter.Partitions[1].EndLBA = 160*2048 - 1
	extAfter.Partitions[1].SizeBytes = 110 * model.OneMiB
	extPlan := &model.Plan{
		DiskID:        extDisk.ID,
		GoalSummary:   "tampered extended",
		ExecutionMode: model.ExecOnline,
		BeforeDisk:    extDisk,
		AfterDisk:     extAfter,
		Operations: []model.Operation{
			{
				StepNumber:  1,
				Type:        model.OpExtend,
				PartitionID: "p2",
				OldStartLBA: extDisk.Partitions[1].StartLBA,
				OldEndLBA:   extDisk.Partitions[1].EndLBA,
				NewStartLBA: extAfter.Partitions[1].StartLBA,
				NewEndLBA:   extAfter.Partitions[1].EndLBA,
			},
		},
	}
	if err := VerifyPlan(extPlan); err == nil {
		t.Fatal("expected VerifyPlan to reject mutation of MBR IsExtended container")
	}
}
