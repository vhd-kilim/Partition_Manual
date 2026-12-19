package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

func TestDualbootWin11UbuntuTransferBothDirections(t *testing.T) {
	t.Run("WinToUbuntuAcrossWinRE", func(t *testing.T) {
		tmp := t.TempDir()
		imgPath := filepath.Join(tmp, "dualboot.img")
		journalPath := filepath.Join(tmp, "transfer.journal.json")

		disk, err := CreateTestDiskImage(imgPath, "dualboot-win11-ubuntu")
		if err != nil {
			t.Fatalf("CreateTestDiskImage: %v", err)
		}
		assertDemoDisksSanity(t)

		fd, err := OpenFileDevice(imgPath, disk.LogicalSectorSize, false)
		if err != nil {
			t.Fatalf("OpenFileDevice: %v", err)
		}
		defer func() { _ = fd.Close() }()

		beforeParts := clonePartitions(disk.Partitions)
		beforeHashes := snapshotPartitionHashes(t, fd, beforeParts, disk.LogicalSectorSize, true)

		winPart := mustFindPart(t, *disk, "p-win11")
		ubuntuPart := mustFindPart(t, *disk, "p-ubuntu")
		transferBytes := 4 * oneMiB

		plan, err := planner.PlanTransfer(*disk, model.TransferRequest{
			SourcePartitionID:           winPart.ID,
			TargetPartitionID:           ubuntuPart.ID,
			AmountBytes:                 transferBytes,
			UseExistingFreeFirst:        false,
			AllowMovingSystemPartitions: true,
			PreferOnlineMode:            false,
		})
		if err != nil {
			t.Fatalf("PlanTransfer Win->Ubuntu: %v", err)
		}

		// Record surviving prefix hash of Win11 and original prefix hash of Ubuntu.
		winSurvivingHash := hashPartitionMasked(t, fd, winPart.StartLBA, winPart.SizeBytes-transferBytes, disk.LogicalSectorSize, model.FSNTFS)
		ubuntuOrigHash := hashPartitionMasked(t, fd, ubuntuPart.StartLBA, ubuntuPart.SizeBytes, disk.LogicalSectorSize, model.FSExt4)

		var progressEvents int
		res, err := ExecutePlan(t.Context(), fd, plan, ExecOptions{
			JournalPath:           journalPath,
			ChunkSize:             512 * 1024,
			CheckpointEveryBytes:  1024 * 1024,
			AllowOfflineExecution: true,
			OnProgress: func(ev model.ProgressEvent) {
				progressEvents++
			},
		})
		if err != nil {
			t.Fatalf("ExecutePlan Win->Ubuntu: %v", err)
		}
		if !res.Completed {
			t.Fatalf("expected Completed=true")
		}
		if progressEvents == 0 {
			t.Fatalf("expected progress events")
		}
		if fd.IsLocked() {
			t.Fatalf("expected volume lock to be released")
		}

		assertBothGPTCRCsValid(t, fd)
		afterDisk := readBackDisk(t, fd, disk.LogicalSectorSize)

		for _, before := range beforeParts {
			after := mustFindPartByGUID(t, afterDisk, before.UniqueGUID)
			if after.Filesystem == model.FSNTFS {
				assertNTFSHiddenSectors(t, fd, after.StartLBA, disk.LogicalSectorSize, after.StartLBA)
			}
			switch before.ID {
			case "p-win11":
				got := hashPartitionMasked(t, fd, after.StartLBA, after.SizeBytes, disk.LogicalSectorSize, model.FSNTFS)
				if got != winSurvivingHash {
					t.Errorf("Win11 surviving payload mismatch: got %s want %s", got, winSurvivingHash)
				}
			case "p-ubuntu":
				got := hashPartitionMasked(t, fd, after.StartLBA, ubuntuPart.SizeBytes, disk.LogicalSectorSize, model.FSExt4)
				if got != ubuntuOrigHash {
					t.Errorf("Ubuntu original payload mismatch: got %s want %s", got, ubuntuOrigHash)
				}
				if after.SizeBytes != ubuntuPart.SizeBytes+transferBytes {
					t.Errorf("Ubuntu size got %d want %d", after.SizeBytes, ubuntuPart.SizeBytes+transferBytes)
				}
			default:
				got := hashPartitionMasked(t, fd, after.StartLBA, before.SizeBytes, disk.LogicalSectorSize, after.Filesystem)
				if got != beforeHashes[before.ID] {
					t.Errorf("partition %s payload mismatch: got %s want %s", before.ID, got, beforeHashes[before.ID])
				}
			}
		}

		assertTrimRangesSafe(t, fd.TrimmedRanges, afterDisk)
	})

	t.Run("UbuntuToWinAcrossWinRE", func(t *testing.T) {
		tmp := t.TempDir()
		imgPath := filepath.Join(tmp, "dualboot.img")
		journalPath := filepath.Join(tmp, "transfer.journal.json")

		disk, err := CreateTestDiskImage(imgPath, "dualboot-win11-ubuntu")
		if err != nil {
			t.Fatalf("CreateTestDiskImage: %v", err)
		}

		fd, err := OpenFileDevice(imgPath, disk.LogicalSectorSize, false)
		if err != nil {
			t.Fatalf("OpenFileDevice: %v", err)
		}
		defer func() { _ = fd.Close() }()

		beforeParts := clonePartitions(disk.Partitions)
		beforeHashes := snapshotPartitionHashes(t, fd, beforeParts, disk.LogicalSectorSize, true)

		winPart := mustFindPart(t, *disk, "p-win11")
		ubuntuPart := mustFindPart(t, *disk, "p-ubuntu")
		transferBytes := 4 * oneMiB

		plan, err := planner.PlanTransfer(*disk, model.TransferRequest{
			SourcePartitionID:           ubuntuPart.ID,
			TargetPartitionID:           winPart.ID,
			AmountBytes:                 transferBytes,
			UseExistingFreeFirst:        false,
			AllowMovingSystemPartitions: true,
			PreferOnlineMode:            false,
		})
		if err != nil {
			t.Fatalf("PlanTransfer Ubuntu->Win: %v", err)
		}

		winOrigHash := hashPartitionMasked(t, fd, winPart.StartLBA, winPart.SizeBytes, disk.LogicalSectorSize, model.FSNTFS)
		ubuntuSurvivingHash := hashPartitionMasked(t, fd, ubuntuPart.StartLBA, ubuntuPart.SizeBytes-transferBytes, disk.LogicalSectorSize, model.FSExt4)

		res, err := ExecutePlan(t.Context(), fd, plan, ExecOptions{
			JournalPath:           journalPath,
			ChunkSize:             512 * 1024,
			CheckpointEveryBytes:  1024 * 1024,
			AllowOfflineExecution: true,
		})
		if err != nil {
			t.Fatalf("ExecutePlan Ubuntu->Win: %v", err)
		}
		if !res.Completed {
			t.Fatalf("expected Completed=true")
		}

		assertBothGPTCRCsValid(t, fd)
		afterDisk := readBackDisk(t, fd, disk.LogicalSectorSize)

		for _, before := range beforeParts {
			after := mustFindPartByGUID(t, afterDisk, before.UniqueGUID)
			if after.Filesystem == model.FSNTFS {
				assertNTFSHiddenSectors(t, fd, after.StartLBA, disk.LogicalSectorSize, after.StartLBA)
			}
			switch before.ID {
			case "p-win11":
				got := hashPartitionMasked(t, fd, after.StartLBA, winPart.SizeBytes, disk.LogicalSectorSize, model.FSNTFS)
				if got != winOrigHash {
					t.Errorf("Win11 original payload mismatch: got %s want %s", got, winOrigHash)
				}
				if after.SizeBytes != winPart.SizeBytes+transferBytes {
					t.Errorf("Win11 size got %d want %d", after.SizeBytes, winPart.SizeBytes+transferBytes)
				}
			case "p-ubuntu":
				got := hashPartitionMasked(t, fd, after.StartLBA, after.SizeBytes, disk.LogicalSectorSize, model.FSExt4)
				if got != ubuntuSurvivingHash {
					t.Errorf("Ubuntu surviving payload mismatch: got %s want %s", got, ubuntuSurvivingHash)
				}
			default:
				got := hashPartitionMasked(t, fd, after.StartLBA, before.SizeBytes, disk.LogicalSectorSize, after.Filesystem)
				if got != beforeHashes[before.ID] {
					t.Errorf("partition %s payload mismatch: got %s want %s", before.ID, got, beforeHashes[before.ID])
				}
			}
		}

		assertTrimRangesSafe(t, fd.TrimmedRanges, afterDisk)
	})
}

func TestFragmentedNVMe4KnCompactAndRealign(t *testing.T) {
	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "frag4kn.img")
	journalPath := filepath.Join(tmp, "compact.journal.json")

	disk, err := CreateTestDiskImage(imgPath, "fragmented-nvme-4kn")
	if err != nil {
		t.Fatalf("CreateTestDiskImage: %v", err)
	}
	if disk.LogicalSectorSize != 4096 {
		t.Fatalf("expected 4Kn sector size 4096, got %d", disk.LogicalSectorSize)
	}

	dataPart := mustFindPart(t, *disk, "p-data")
	if dataPart.Alignment != model.Align4K {
		t.Fatalf("expected initial Data partition alignment Align4K, got %s", dataPart.Alignment)
	}

	fd, err := OpenFileDevice(imgPath, disk.LogicalSectorSize, false)
	if err != nil {
		t.Fatalf("OpenFileDevice: %v", err)
	}
	defer func() { _ = fd.Close() }()

	beforeParts := clonePartitions(disk.Partitions)
	beforeHashes := snapshotPartitionHashes(t, fd, beforeParts, disk.LogicalSectorSize, true)

	plan, err := planner.PlanCompact(*disk, model.CompactRequest{
		RealignTo1MiB:               true,
		AllowMovingSystemPartitions: true,
	})
	if err != nil {
		t.Fatalf("PlanCompact: %v", err)
	}

	res, err := ExecutePlan(t.Context(), fd, plan, ExecOptions{
		JournalPath:           journalPath,
		ChunkSize:             256 * 1024,
		CheckpointEveryBytes:  1024 * 1024,
		AllowOfflineExecution: true,
	})
	if err != nil {
		t.Fatalf("ExecutePlan compact: %v", err)
	}
	if !res.Completed {
		t.Fatalf("expected Completed=true")
	}

	assertBothGPTCRCsValid(t, fd)
	afterDisk := readBackDisk(t, fd, disk.LogicalSectorSize)

	for _, before := range beforeParts {
		after := mustFindPartByGUID(t, afterDisk, before.UniqueGUID)
		if after.Alignment != model.Align1MiB {
			t.Errorf("partition %s not 1 MiB aligned after compact: startLBA=%d alignment=%s", before.ID, after.StartLBA, after.Alignment)
		}
		if before.Filesystem == model.FSNTFS {
			assertNTFSHiddenSectors(t, fd, after.StartLBA, disk.LogicalSectorSize, after.StartLBA)
		}
		got := hashPartitionMasked(t, fd, after.StartLBA, before.SizeBytes, disk.LogicalSectorSize, before.Filesystem)
		if got != beforeHashes[before.ID] {
			t.Errorf("partition %s payload mismatch after 4Kn compact: got %s want %s", before.ID, got, beforeHashes[before.ID])
		}
	}

	assertTrimRangesSafe(t, fd.TrimmedRanges, afterDisk)
}

func TestOverlapSafeCopy(t *testing.T) {
	const sectorSize uint64 = 512

	cases := []struct {
		name      string
		srcSec    uint64
		dstSec    uint64
		lenSec    uint64
		chunkSec  uint64
		stopAfter int // checkpoint count to interrupt at (0 = no interrupt)
		wantDir   model.CopyDirection
	}{
		{name: "left_overlap_1_sector", srcSec: 4, dstSec: 3, lenSec: 16, chunkSec: 4, wantDir: model.CopyForward},
		{name: "left_overlap_non_multiple_chunk", srcSec: 10, dstSec: 7, lenSec: 17, chunkSec: 5, wantDir: model.CopyForward},
		{name: "left_overlap_large_overlap", srcSec: 2, dstSec: 1, lenSec: 12, chunkSec: 3, wantDir: model.CopyForward},
		{name: "right_overlap_1_sector", srcSec: 4, dstSec: 5, lenSec: 16, chunkSec: 4, wantDir: model.CopyBackward},
		{name: "right_overlap_non_multiple_chunk", srcSec: 4, dstSec: 7, lenSec: 17, chunkSec: 5, wantDir: model.CopyBackward},
		{name: "right_overlap_extreme_1sec_tail", srcSec: 2, dstSec: 13, lenSec: 12, chunkSec: 5, wantDir: model.CopyBackward},
		{name: "left_overlap_extreme_1sec_head", srcSec: 13, dstSec: 2, lenSec: 12, chunkSec: 5, wantDir: model.CopyForward},
		{name: "right_overlap_resume_mid_copy", srcSec: 4, dstSec: 7, lenSec: 23, chunkSec: 5, stopAfter: 2, wantDir: model.CopyBackward},
		{name: "left_overlap_resume_mid_copy", srcSec: 10, dstSec: 5, lenSec: 23, chunkSec: 5, stopAfter: 2, wantDir: model.CopyForward},
		{name: "disjoint_copy", srcSec: 2, dstSec: 40, lenSec: 11, chunkSec: 4, wantDir: model.CopyForward},
		{name: "same_offset_noop", srcSec: 8, dstSec: 8, lenSec: 10, chunkSec: 4, wantDir: model.CopyForward},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			totalBytes := uint64(64) * sectorSize
			imgPath := filepath.Join(t.TempDir(), "copy.img")
			buf := make([]byte, totalBytes)
			for i := range buf {
				buf[i] = byte((i*37 + i/512*13 + 7) & 0xFF)
			}
			srcOff := tc.srcSec * sectorSize
			dstOff := tc.dstSec * sectorSize
			length := tc.lenSec * sectorSize
			wantHash := sha256Hex(buf[srcOff : srcOff+length])

			writeTempFile(t, imgPath, buf)
			fd, err := OpenFileDevice(imgPath, sectorSize, false)
			if err != nil {
				t.Fatalf("OpenFileDevice: %v", err)
			}
			defer func() { _ = fd.Close() }()

			if gotDir := SelectCopyDirection(srcOff, dstOff, length); gotDir != tc.wantDir {
				t.Fatalf("SelectCopyDirection got %s want %s", gotDir, tc.wantDir)
			}

			var saved uint64
			if tc.stopAfter > 0 {
				count := 0
				err = OverlapSafeCopy(fd, srcOff, dstOff, length, tc.chunkSec*sectorSize, 0, func(copied uint64) error {
					saved = copied
					count++
					if count == tc.stopAfter {
						return ErrInjectedCrash
					}
					return nil
				}, nil)
				if !errors.Is(err, ErrInjectedCrash) {
					t.Fatalf("expected ErrInjectedCrash, got %v", err)
				}
				if saved == 0 || saved >= length {
					t.Fatalf("expected mid-copy checkpoint, got saved=%d len=%d", saved, length)
				}
			}

			if err := OverlapSafeCopy(fd, srcOff, dstOff, length, tc.chunkSec*sectorSize, saved, nil, nil); err != nil {
				t.Fatalf("OverlapSafeCopy: %v", err)
			}

			gotHash, err := HashRange(fd, dstOff, length)
			if err != nil {
				t.Fatalf("HashRange: %v", err)
			}
			if gotHash != wantHash {
				t.Fatalf("SHA-256 mismatch: got %s want %s", gotHash, wantHash)
			}
		})
	}

	t.Run("rejects_unaligned", func(t *testing.T) {
		imgPath := filepath.Join(t.TempDir(), "align.img")
		writeTempFile(t, imgPath, make([]byte, 8*sectorSize))
		fd, err := OpenFileDevice(imgPath, sectorSize, false)
		if err != nil {
			t.Fatalf("OpenFileDevice: %v", err)
		}
		defer func() { _ = fd.Close() }()

		if err := OverlapSafeCopy(fd, 1, 0, 512, 512, 0, nil, nil); !errors.Is(err, ErrUnalignedAccess) {
			t.Errorf("expected ErrUnalignedAccess for srcOffset, got %v", err)
		}
		if err := OverlapSafeCopy(fd, 0, 1, 512, 512, 0, nil, nil); !errors.Is(err, ErrUnalignedAccess) {
			t.Errorf("expected ErrUnalignedAccess for dstOffset, got %v", err)
		}
		if err := OverlapSafeCopy(fd, 0, 512, 512, 300, 0, nil, nil); !errors.Is(err, ErrUnalignedAccess) {
			t.Errorf("expected ErrUnalignedAccess for chunkSize, got %v", err)
		}
	})
}

func TestCrashAndResumeFromJournal(t *testing.T) {
	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "crash.img")
	journalPath := filepath.Join(tmp, "crash.journal.json")

	disk, err := CreateTestDiskImage(imgPath, "dualboot-win11-ubuntu")
	if err != nil {
		t.Fatalf("CreateTestDiskImage: %v", err)
	}

	fd, err := OpenFileDevice(imgPath, disk.LogicalSectorSize, false)
	if err != nil {
		t.Fatalf("OpenFileDevice: %v", err)
	}
	defer func() { _ = fd.Close() }()

	beforeParts := clonePartitions(disk.Partitions)
	beforeHashes := snapshotPartitionHashes(t, fd, beforeParts, disk.LogicalSectorSize, true)

	// Ubuntu -> Win11 shrinks Ubuntu and shifts WinRE right (overlapping backward copy).
	winPart := mustFindPart(t, *disk, "p-win11")
	ubuntuPart := mustFindPart(t, *disk, "p-ubuntu")
	transferBytes := 2 * oneMiB

	plan, err := planner.PlanTransfer(*disk, model.TransferRequest{
		SourcePartitionID:           ubuntuPart.ID,
		TargetPartitionID:           winPart.ID,
		AmountBytes:                 transferBytes,
		UseExistingFreeFirst:        false,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            false,
	})
	if err != nil {
		t.Fatalf("PlanTransfer: %v", err)
	}

	winOrigHash := hashPartitionMasked(t, fd, winPart.StartLBA, winPart.SizeBytes, disk.LogicalSectorSize, model.FSNTFS)
	ubuntuSurvivingHash := hashPartitionMasked(t, fd, ubuntuPart.StartLBA, ubuntuPart.SizeBytes-transferBytes, disk.LogicalSectorSize, model.FSExt4)

	// Fault partway through WinRE's 4 MiB overlapping right-move (1.5 MiB copied).
	_, err = ExecutePlan(t.Context(), fd, plan, ExecOptions{
		JournalPath:           journalPath,
		ChunkSize:             512 * 1024,
		CheckpointEveryBytes:  512 * 1024,
		AllowOfflineExecution: true,
		TestFaultAfterBytes:   1536 * 1024,
	})
	if !errors.Is(err, ErrInjectedCrash) {
		t.Fatalf("expected ErrInjectedCrash, got %v", err)
	}

	j, err := LoadJournal(journalPath)
	if err != nil {
		t.Fatalf("LoadJournal: %v", err)
	}
	if j.Completed {
		t.Fatalf("journal should not be completed after injected crash")
	}
	if j.StepPhase != PhaseCopying {
		t.Fatalf("expected journal phase %q, got %q", PhaseCopying, j.StepPhase)
	}
	if j.CopiedBytes != 1536*1024 {
		t.Fatalf("expected CopiedBytes=%d, got %d", 1536*1024, j.CopiedBytes)
	}
	if len(j.PrimaryBackup) == 0 || len(j.BackupData) == 0 {
		t.Fatalf("expected non-empty GPT backups in journal")
	}

	// Resume cleanly from journal without fault injection.
	res, err := ResumeFromJournal(t.Context(), fd, journalPath, ExecOptions{
		JournalPath:           journalPath,
		ChunkSize:             512 * 1024,
		CheckpointEveryBytes:  512 * 1024,
		AllowOfflineExecution: true,
	})
	if err != nil {
		t.Fatalf("ResumeFromJournal: %v", err)
	}
	if !res.Completed {
		t.Fatalf("expected Completed=true after resume")
	}

	jDone, err := LoadJournal(journalPath)
	if err != nil {
		t.Fatalf("LoadJournal after resume: %v", err)
	}
	if !jDone.Completed || jDone.StepPhase != PhaseDone {
		t.Fatalf("expected completed/done journal, got completed=%v phase=%q", jDone.Completed, jDone.StepPhase)
	}

	assertBothGPTCRCsValid(t, fd)
	afterDisk := readBackDisk(t, fd, disk.LogicalSectorSize)

	for _, before := range beforeParts {
		after := mustFindPartByGUID(t, afterDisk, before.UniqueGUID)
		if after.Filesystem == model.FSNTFS {
			assertNTFSHiddenSectors(t, fd, after.StartLBA, disk.LogicalSectorSize, after.StartLBA)
		}
		switch before.ID {
		case "p-win11":
			got := hashPartitionMasked(t, fd, after.StartLBA, winPart.SizeBytes, disk.LogicalSectorSize, model.FSNTFS)
			if got != winOrigHash {
				t.Errorf("Win11 payload mismatch after resume: got %s want %s", got, winOrigHash)
			}
		case "p-ubuntu":
			got := hashPartitionMasked(t, fd, after.StartLBA, after.SizeBytes, disk.LogicalSectorSize, model.FSExt4)
			if got != ubuntuSurvivingHash {
				t.Errorf("Ubuntu surviving payload mismatch after resume: got %s want %s", got, ubuntuSurvivingHash)
			}
		default:
			got := hashPartitionMasked(t, fd, after.StartLBA, before.SizeBytes, disk.LogicalSectorSize, after.Filesystem)
			if got != beforeHashes[before.ID] {
				t.Errorf("partition %s payload mismatch after resume: got %s want %s", before.ID, got, beforeHashes[before.ID])
			}
		}
	}

	assertTrimRangesSafe(t, fd.TrimmedRanges, afterDisk)
}

func TestSSDTrimSafetyAndOfflineGuard(t *testing.T) {
	t.Run("TrimRangesNonEmptyAndDisjoint", func(t *testing.T) {
		tmp := t.TempDir()
		imgPath := filepath.Join(tmp, "trim.img")
		disk, err := CreateTestDiskImage(imgPath, "fragmented-nvme-4kn")
		if err != nil {
			t.Fatalf("CreateTestDiskImage: %v", err)
		}
		fd, err := OpenFileDevice(imgPath, disk.LogicalSectorSize, false)
		if err != nil {
			t.Fatalf("OpenFileDevice: %v", err)
		}
		defer func() { _ = fd.Close() }()

		plan, err := planner.PlanCompact(*disk, model.CompactRequest{
			RealignTo1MiB:               true,
			AllowMovingSystemPartitions: true,
		})
		if err != nil {
			t.Fatalf("PlanCompact: %v", err)
		}
		res, err := ExecutePlan(t.Context(), fd, plan, ExecOptions{
			AllowOfflineExecution: true,
		})
		if err != nil {
			t.Fatalf("ExecutePlan: %v", err)
		}
		if len(fd.TrimmedRanges) == 0 {
			t.Fatalf("expected non-empty fd.TrimmedRanges on SSD compact")
		}
		if len(res.TrimmedRanges) != len(fd.TrimmedRanges) {
			t.Fatalf("result TrimmedRanges len %d != device %d", len(res.TrimmedRanges), len(fd.TrimmedRanges))
		}
		afterDisk := readBackDisk(t, fd, disk.LogicalSectorSize)
		assertTrimRangesSafe(t, fd.TrimmedRanges, afterDisk)
	})

	t.Run("ValidateTrimGapRejectsUnsafeRanges", func(t *testing.T) {
		parts := []model.Partition{
			{ID: "p1", StartLBA: 2048, EndLBA: 10239},
		}
		if err := validateTrimGap(model.Gap{StartLBA: 0, EndLBA: 33}, 34, 131038, parts); !errors.Is(err, ErrUnsafeTrimRange) {
			t.Errorf("expected ErrUnsafeTrimRange for primary GPT sectors, got %v", err)
		}
		if err := validateTrimGap(model.Gap{StartLBA: 131039, EndLBA: 131071}, 34, 131038, parts); !errors.Is(err, ErrUnsafeTrimRange) {
			t.Errorf("expected ErrUnsafeTrimRange for backup GPT sectors, got %v", err)
		}
		if err := validateTrimGap(model.Gap{StartLBA: 4096, EndLBA: 4096}, 34, 131038, parts); !errors.Is(err, ErrUnsafeTrimRange) {
			t.Errorf("expected ErrUnsafeTrimRange for partition overlap, got %v", err)
		}
		if err := validateTrimGap(model.Gap{StartLBA: 10240, EndLBA: 12287}, 34, 131038, parts); err != nil {
			t.Errorf("expected valid gap to pass, got %v", err)
		}
	})

	t.Run("RefusesOfflinePreOSWithoutFlag", func(t *testing.T) {
		tmp := t.TempDir()
		imgPath := filepath.Join(tmp, "winright.img")
		disk, err := CreateTestDiskImage(imgPath, "win-right-of-linux")
		if err != nil {
			t.Fatalf("CreateTestDiskImage: %v", err)
		}
		fd, err := OpenFileDevice(imgPath, disk.LogicalSectorSize, false)
		if err != nil {
			t.Fatalf("OpenFileDevice: %v", err)
		}
		defer func() { _ = fd.Close() }()

		ubuntu := mustFindPart(t, *disk, "p-ubuntu")
		win := mustFindPart(t, *disk, "p-win11")
		plan, err := planner.PlanTransfer(*disk, model.TransferRequest{
			SourcePartitionID:           win.ID,
			TargetPartitionID:           ubuntu.ID,
			AmountBytes:                 2 * oneMiB,
			AllowMovingSystemPartitions: true,
			PreferOnlineMode:            true,
		})
		if err != nil {
			t.Fatalf("PlanTransfer: %v", err)
		}
		if plan.ExecutionMode != model.ExecOfflinePreOSRequired {
			t.Fatalf("expected ExecOfflinePreOSRequired, got %s", plan.ExecutionMode)
		}
		if _, err := ExecutePlan(t.Context(), fd, plan, ExecOptions{AllowOfflineExecution: false}); !errors.Is(err, ErrOfflineModeRequired) {
			t.Fatalf("expected ErrOfflineModeRequired, got %v", err)
		}
	})
}

func TestJournalCaptureRestoreAndFileDeviceAlignment(t *testing.T) {
	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "backup.img")
	journalPath := filepath.Join(tmp, "backup.journal.json")

	disk, err := CreateTestDiskImage(imgPath, "dual-windows-10-11")
	if err != nil {
		t.Fatalf("CreateTestDiskImage: %v", err)
	}
	fd, err := OpenFileDevice(imgPath, disk.LogicalSectorSize, false)
	if err != nil {
		t.Fatalf("OpenFileDevice: %v", err)
	}
	defer func() { _ = fd.Close() }()

	// Verify strict alignment enforcement.
	buf := make([]byte, 100)
	if _, err := fd.ReadAt(buf, 0); !errors.Is(err, ErrUnalignedAccess) {
		t.Errorf("expected ErrUnalignedAccess for unaligned ReadAt length, got %v", err)
	}
	sec := make([]byte, 512)
	if _, err := fd.WriteAt(sec, 1); !errors.Is(err, ErrUnalignedAccess) {
		t.Errorf("expected ErrUnalignedAccess for unaligned WriteAt offset, got %v", err)
	}

	j := &Journal{PlanID: "test-backup", StepPhase: PhasePending}
	if err := CaptureTableBackup(fd, j); err != nil {
		t.Fatalf("CaptureTableBackup: %v", err)
	}
	if err := SaveJournalAtomic(journalPath, j); err != nil {
		t.Fatalf("SaveJournalAtomic: %v", err)
	}

	// Corrupt primary GPT header and restore from journal.
	zeros := make([]byte, 512)
	if _, err := fd.WriteAt(zeros, 512); err != nil {
		t.Fatalf("corrupt primary header: %v", err)
	}
	loaded, err := LoadJournal(journalPath)
	if err != nil {
		t.Fatalf("LoadJournal: %v", err)
	}
	if err := RestoreTableBackup(fd, loaded); err != nil {
		t.Fatalf("RestoreTableBackup: %v", err)
	}
	assertBothGPTCRCsValid(t, fd)
}

func assertDemoDisksSanity(t *testing.T) {
	t.Helper()
	demos := GetDemoDisks()
	if len(demos) != 4 {
		t.Fatalf("expected 4 demo disks, got %d", len(demos))
	}
	var found4Kn bool
	for _, d := range demos {
		if d.ID == "fragmented-nvme-4kn" {
			found4Kn = true
			if d.LogicalSectorSize != 4096 {
				t.Errorf("expected 4096 logical sector size on %s", d.ID)
			}
			var largeGaps int
			for _, g := range d.Gaps {
				if g.SizeBytes >= oneMiB {
					largeGaps++
				}
			}
			if largeGaps != 3 {
				t.Errorf("expected 3 scattered gaps (>= 1 MiB) on %s, got %d (total gaps=%d)", d.ID, largeGaps, len(d.Gaps))
			}
		}
	}
	if !found4Kn {
		t.Errorf("missing fragmented-nvme-4kn demo disk")
	}
}

func assertBothGPTCRCsValid(t *testing.T, fd *FileDevice) {
	t.Helper()
	sec := fd.SectorSize()
	totalSectors := fd.SizeBytes() / sec

	if _, err := table.ParseGPT(fd, totalSectors, sec); err != nil {
		t.Fatalf("table.ParseGPT failed: %v", err)
	}

	verifyHeader := func(label string, lba uint64) {
		hdr := make([]byte, sec)
		if err := readFullAt(fd, hdr, int64(lba*sec)); err != nil {
			t.Fatalf("%s: read header LBA %d: %v", label, lba, err)
		}
		if string(hdr[0:8]) != "EFI PART" {
			t.Fatalf("%s: invalid signature %q at LBA %d", label, string(hdr[0:8]), lba)
		}
		hdrSize := binary.LittleEndian.Uint32(hdr[12:16])
		if hdrSize < 92 || uint64(hdrSize) > sec {
			t.Fatalf("%s: invalid header size %d", label, hdrSize)
		}
		wantHdrCRC := binary.LittleEndian.Uint32(hdr[16:20])
		hdrCopy := make([]byte, hdrSize)
		copy(hdrCopy, hdr[:hdrSize])
		clear(hdrCopy[16:20])
		if gotHdrCRC := crc32.ChecksumIEEE(hdrCopy); gotHdrCRC != wantHdrCRC {
			t.Fatalf("%s: header CRC32 mismatch at LBA %d: got 0x%08x want 0x%08x", label, lba, gotHdrCRC, wantHdrCRC)
		}

		entriesLBA := binary.LittleEndian.Uint64(hdr[72:80])
		numEntries := binary.LittleEndian.Uint32(hdr[80:84])
		entrySize := binary.LittleEndian.Uint32(hdr[84:88])
		wantEntriesCRC := binary.LittleEndian.Uint32(hdr[88:92])

		rawLen := uint64(numEntries) * uint64(entrySize)
		alignedLen := rawLen
		if rem := alignedLen % sec; rem != 0 {
			alignedLen += sec - rem
		}
		entriesBuf := make([]byte, alignedLen)
		if err := readFullAt(fd, entriesBuf, int64(entriesLBA*sec)); err != nil {
			t.Fatalf("%s: read entries at LBA %d: %v", label, entriesLBA, err)
		}
		if gotEntriesCRC := crc32.ChecksumIEEE(entriesBuf[:rawLen]); gotEntriesCRC != wantEntriesCRC {
			t.Fatalf("%s: entries CRC32 mismatch: got 0x%08x want 0x%08x", label, gotEntriesCRC, wantEntriesCRC)
		}
	}

	verifyHeader("primary", 1)
	verifyHeader("backup", totalSectors-1)
}

func assertNTFSHiddenSectors(t *testing.T, fd *FileDevice, startLBA, sectorSize, wantLBA uint64) {
	t.Helper()
	buf := make([]byte, sectorSize)
	if err := readFullAt(fd, buf, int64(startLBA*sectorSize)); err != nil {
		t.Fatalf("read NTFS boot sector at LBA %d: %v", startLBA, err)
	}
	if string(buf[3:11]) != "NTFS    " {
		t.Fatalf("expected NTFS signature at LBA %d, got %q", startLBA, string(buf[3:11]))
	}
	got := binary.LittleEndian.Uint32(buf[0x1C:0x20])
	if wantLBA > math.MaxUint32 || uint64(got) != wantLBA {
		t.Fatalf("NTFS HiddenSectors mismatch at LBA %d: got %d want %d", startLBA, got, wantLBA)
	}
}

func assertTrimRangesSafe(t *testing.T, trimmed []model.Gap, disk model.Disk) {
	t.Helper()
	sec := disk.LogicalSectorSize
	for _, g := range trimmed {
		if g.EndLBA < g.StartLBA {
			t.Fatalf("inverted trim range [%d..%d]", g.StartLBA, g.EndLBA)
		}
		if g.SizeBytes != (g.EndLBA-g.StartLBA+1)*sec {
			t.Fatalf("trim range size mismatch for [%d..%d]: got %d", g.StartLBA, g.EndLBA, g.SizeBytes)
		}
		if g.StartLBA < disk.FirstUsableLBA || g.EndLBA > disk.LastUsableLBA {
			t.Fatalf("trim range [%d..%d] touches GPT metadata outside [%d..%d]", g.StartLBA, g.EndLBA, disk.FirstUsableLBA, disk.LastUsableLBA)
		}
		for _, p := range disk.Partitions {
			if g.StartLBA <= p.EndLBA && g.EndLBA >= p.StartLBA {
				t.Fatalf("trim range [%d..%d] overlaps partition %q [%d..%d]", g.StartLBA, g.EndLBA, p.ID, p.StartLBA, p.EndLBA)
			}
		}
	}
}

func readBackDisk(t *testing.T, fd *FileDevice, sectorSize uint64) model.Disk {
	t.Helper()
	d := model.Disk{
		LogicalSectorSize:  sectorSize,
		PhysicalSectorSize: sectorSize,
		TotalSectors:       fd.SizeBytes() / sectorSize,
		SizeBytes:          fd.SizeBytes(),
	}
	if err := table.ReadDiskLayout(fd, &d); err != nil {
		t.Fatalf("table.ReadDiskLayout: %v", err)
	}
	return d
}

func mustFindPart(t *testing.T, disk model.Disk, id string) model.Partition {
	t.Helper()
	for _, p := range disk.Partitions {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("partition %q not found on disk %q", id, disk.ID)
	return model.Partition{}
}

func mustFindPartByGUID(t *testing.T, disk model.Disk, guid string) model.Partition {
	t.Helper()
	for _, p := range disk.Partitions {
		if bytes.EqualFold([]byte(p.UniqueGUID), []byte(guid)) {
			return p
		}
	}
	t.Fatalf("partition with GUID %q not found", guid)
	return model.Partition{}
}

func snapshotPartitionHashes(t *testing.T, r io.ReaderAt, parts []model.Partition, sectorSize uint64, maskNTFS bool) map[string]string {
	t.Helper()
	out := make(map[string]string, len(parts))
	for _, p := range parts {
		if maskNTFS {
			out[p.ID] = hashPartitionMasked(t, r, p.StartLBA, p.SizeBytes, sectorSize, p.Filesystem)
		} else {
			h, err := HashRange(r, p.StartLBA*sectorSize, p.SizeBytes)
			if err != nil {
				t.Fatalf("HashRange %s: %v", p.ID, err)
			}
			out[p.ID] = h
		}
	}
	return out
}

func hashPartitionMasked(t *testing.T, r io.ReaderAt, startLBA, lengthBytes, sectorSize uint64, fs model.FilesystemType) string {
	t.Helper()
	offset := startLBA * sectorSize
	if fs != model.FSNTFS || lengthBytes < sectorSize {
		h, err := HashRange(r, offset, lengthBytes)
		if err != nil {
			t.Fatalf("HashRange: %v", err)
		}
		return h
	}
	h := sha256.New()
	first := make([]byte, sectorSize)
	if err := readFullAt(r, first, int64(offset)); err != nil {
		t.Fatalf("read first sector: %v", err)
	}
	clear(first[0x1C:0x20])
	_, _ = h.Write(first)

	rem := lengthBytes - sectorSize
	buf := make([]byte, min(uint64(1024*1024), rem))
	var done uint64
	for done < rem {
		step := min(uint64(len(buf)), rem-done)
		if err := readFullAt(r, buf[:step], int64(offset+sectorSize+done)); err != nil {
			t.Fatalf("read remaining sectors: %v", err)
		}
		_, _ = h.Write(buf[:step])
		done += step
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeTempFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("writeTempFile: %v", err)
	}
}

func TestExecutePlanPreflightRejectsReapplyAndWrongDevice(t *testing.T) {
	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "disk_a.img")
	otherImgPath := filepath.Join(tmp, "disk_b.img")
	journalPath := filepath.Join(tmp, "disk_a.journal.json")

	disk, err := CreateTestDiskImage(imgPath, "dualboot-win11-ubuntu")
	if err != nil {
		t.Fatalf("CreateTestDiskImage A: %v", err)
	}
	if _, err := CreateTestDiskImage(otherImgPath, "dual-windows-10-11"); err != nil {
		t.Fatalf("CreateTestDiskImage B: %v", err)
	}

	var winID, ubuntuID string
	for _, p := range disk.Partitions {
		switch p.OSRole {
		case model.RoleWindowsActive:
			winID = p.ID
		case model.RoleLinux:
			ubuntuID = p.ID
		}
	}
	if winID == "" || ubuntuID == "" {
		t.Fatalf("expected win11 and ubuntu partitions, got %+v", disk.Partitions)
	}

	plan, err := planner.PlanTransfer(*disk, model.TransferRequest{
		SourcePartitionID:           winID,
		TargetPartitionID:           ubuntuID,
		AmountBytes:                 8 * model.OneMiB,
		AllowMovingSystemPartitions: true,
		PreferOnlineMode:            true,
	})
	if err != nil {
		t.Fatalf("PlanTransfer: %v", err)
	}

	// First application must succeed.
	devA, err := OpenFileDevice(imgPath, disk.LogicalSectorSize, false)
	if err != nil {
		t.Fatalf("OpenFileDevice A: %v", err)
	}
	if _, err := ExecutePlan(nil, devA, plan, ExecOptions{
		JournalPath: journalPath,
		ChunkSize:   512 * 1024,
	}); err != nil {
		_ = devA.Close()
		t.Fatalf("first ExecutePlan failed: %v", err)
	}
	if err := devA.Close(); err != nil {
		t.Fatalf("close devA: %v", err)
	}

	afterFirstBytes, err := os.ReadFile(imgPath)
	if err != nil {
		t.Fatalf("ReadFile A after first apply: %v", err)
	}
	afterFirstHash := sha256Hex(afterFirstBytes)

	// 1. Re-applying the exact same plan to disk A must be rejected without modifying a byte.
	devA2, err := OpenFileDevice(imgPath, disk.LogicalSectorSize, false)
	if err != nil {
		t.Fatalf("reopen devA: %v", err)
	}
	_, err = ExecutePlan(nil, devA2, plan, ExecOptions{
		JournalPath: filepath.Join(tmp, "reapply.journal.json"),
		ChunkSize:   512 * 1024,
	})
	_ = devA2.Close()
	if !errors.Is(err, ErrDeviceLayoutMismatch) {
		t.Fatalf("expected ErrDeviceLayoutMismatch on reapply, got %v", err)
	}
	afterReapplyBytes, err := os.ReadFile(imgPath)
	if err != nil {
		t.Fatalf("ReadFile A after rejected reapply: %v", err)
	}
	if got := sha256Hex(afterReapplyBytes); got != afterFirstHash {
		t.Fatalf("reapply modified disk despite preflight error: got %s, want %s", got, afterFirstHash)
	}

	// 2. Applying disk A's plan to disk B (different DiskGUID) must be rejected.
	devB, err := OpenFileDevice(otherImgPath, disk.LogicalSectorSize, false)
	if err != nil {
		t.Fatalf("OpenFileDevice B: %v", err)
	}
	_, err = ExecutePlan(nil, devB, plan, ExecOptions{
		JournalPath: filepath.Join(tmp, "wrong_disk.journal.json"),
		ChunkSize:   512 * 1024,
	})
	_ = devB.Close()
	if !errors.Is(err, ErrDeviceLayoutMismatch) {
		t.Fatalf("expected ErrDeviceLayoutMismatch on wrong disk, got %v", err)
	}

	// 3. Resuming an incomplete journal from disk A against disk B must also be rejected.
	incompleteJournalPath := filepath.Join(tmp, "incomplete.journal.json")
	j, err := LoadJournal(journalPath)
	if err != nil {
		t.Fatalf("LoadJournal: %v", err)
	}
	j.Completed = false
	j.CurrentStepIndex = 1
	j.StepPhase = PhasePending
	if err := SaveJournalAtomic(incompleteJournalPath, j); err != nil {
		t.Fatalf("SaveJournalAtomic: %v", err)
	}
	devB2, err := OpenFileDevice(otherImgPath, disk.LogicalSectorSize, false)
	if err != nil {
		t.Fatalf("reopen devB: %v", err)
	}
	_, err = ResumeFromJournal(nil, devB2, incompleteJournalPath, ExecOptions{
		ChunkSize: 512 * 1024,
	})
	_ = devB2.Close()
	if !errors.Is(err, ErrDeviceLayoutMismatch) {
		t.Fatalf("expected ErrDeviceLayoutMismatch on ResumeFromJournal with wrong disk, got %v", err)
	}
}
