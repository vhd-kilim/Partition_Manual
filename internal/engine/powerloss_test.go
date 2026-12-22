package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

var errPowerLoss = errors.New("simulated power loss")

// sparseDisk is an in-memory disk that can lose power on the Nth write, tearing it in half.
type sparseDisk struct {
	size      uint64
	pages     map[int64][]byte
	writes    int
	failAt    int // 0 = never
	onWrite   func()
	trimErr   error
	refreshed int
}

const sparsePage = 64 << 10

func (d *sparseDisk) ReadAt(p []byte, off int64) (int, error) {
	for i := 0; i < len(p); {
		pos := off + int64(i)
		in := int(pos % sparsePage)
		n := min(sparsePage-in, len(p)-i)
		if pg, ok := d.pages[pos/sparsePage]; ok {
			copy(p[i:i+n], pg[in:])
		} else {
			clear(p[i : i+n])
		}
		i += n
	}
	return len(p), nil
}

func (d *sparseDisk) put(p []byte, off int64) {
	for i := 0; i < len(p); {
		pos := off + int64(i)
		in := int(pos % sparsePage)
		n := min(sparsePage-in, len(p)-i)
		pg, ok := d.pages[pos/sparsePage]
		if !ok {
			pg = make([]byte, sparsePage)
			d.pages[pos/sparsePage] = pg
		}
		copy(pg[in:in+n], p[i:])
		i += n
	}
}

func (d *sparseDisk) WriteAt(p []byte, off int64) (int, error) {
	d.writes++
	if d.failAt > 0 && d.writes >= d.failAt {
		if d.writes == d.failAt {
			d.put(p[:len(p)/1024*512], off)
		}
		return 0, errPowerLoss
	}
	if d.onWrite != nil {
		d.onWrite()
	}
	d.put(p, off)
	return len(p), nil
}

func (d *sparseDisk) Sync() error        { return nil }
func (d *sparseDisk) SizeBytes() uint64  { return d.size }
func (d *sparseDisk) SectorSize() uint64 { return 512 }
func (d *sparseDisk) Close() error       { return nil }
func (d *sparseDisk) LockAndDismountVolumes(_, _ uint64) (func() error, error) {
	return func() error { return nil }, nil
}
func (d *sparseDisk) ShrinkFilesystem(context.Context, model.Partition, uint64, func(uint64, uint64)) error {
	return nil
}
func (d *sparseDisk) ExtendFilesystem(model.Partition, uint64) error { return nil }
func (d *sparseDisk) RefreshOSPartitionTable() error                 { d.refreshed++; return nil }
func (d *sparseDisk) TrimRange(_, _ uint64) error                    { return d.trimErr }

var randomPayload = sync.OnceValue(func() []byte {
	b := make([]byte, 16<<20)
	_, _ = rand.New(rand.NewSource(1)).Read(b)
	return b
})

func newSparseDisk(t *testing.T, size, startLBA, sectors uint64) (*sparseDisk, model.Disk, []byte) {
	t.Helper()
	d := &sparseDisk{size: size, pages: map[int64][]byte{}}
	tbl := table.CreateEmptyGPT(size/512, 512, "")
	typ, _ := table.ParseGUID(table.GUIDBasicData)
	uniq, _ := table.ParseGUID("11111111-2222-3333-4444-555555555555")
	tbl.Entries[0] = table.GPTEntry{TypeGUID: typ, UniqueGUID: uniq, FirstLBA: startLBA, LastLBA: startLBA + sectors - 1}
	if err := table.WriteGPT(d, tbl); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, sectors*512)
	copy(data, randomPayload())
	copy(data[3:], "NTFS    ")
	d.put(data, int64(startLBA*512))
	md := model.Disk{ID: "d", LogicalSectorSize: 512, PhysicalSectorSize: 512, TotalSectors: size / 512, SizeBytes: size, IsSSD: true, TrimSupported: true}
	if err := table.ReadDiskLayout(d, &md); err != nil {
		t.Fatal(err)
	}
	d.writes = 0
	return d, md, data
}

func planMoveTo(t *testing.T, md model.Disk, target uint64) *model.Plan {
	t.Helper()
	pl, err := planner.PlanMove(md, model.MoveRequest{PartitionID: md.Partitions[0].ID, TargetStartLBA: target})
	if err != nil {
		t.Fatal(err)
	}
	return pl
}

func assertMoved(t *testing.T, d *sparseDisk, data []byte, target uint64) {
	t.Helper()
	got := make([]byte, len(data))
	_, _ = d.ReadAt(got, int64(target*512))
	want := bytes.Clone(data)
	copy(want[0x1C:0x20], got[0x1C:0x20]) // HiddenSectors changes on purpose
	if !bytes.Equal(got, want) {
		t.Fatal("partition data corrupted after move")
	}
	md := model.Disk{ID: "d", LogicalSectorSize: 512, SizeBytes: d.size}
	if err := table.ReadDiskLayout(d, &md); err != nil {
		t.Fatal(err)
	}
	if tbl, err := table.ParseGPT(d, d.size/512, 512); err != nil || tbl.UsedBackupFallback {
		t.Fatalf("primary GPT left damaged (err=%v)", err)
	}
	if md.Partitions[0].StartLBA != target {
		t.Fatalf("table start %d, want %d", md.Partitions[0].StartLBA, target)
	}
}

// Loses power on every single write of the plan and requires a byte-exact resume,
// also when the last journal rename did not reach the disk.
func TestPowerLossAtEveryWriteResumesExactly(t *testing.T) {
	// With these sizes redo records protect shifts below 2 MiB: 1 MiB uses them,
	// 2 MiB overlaps without needing them and 3 MiB does not overlap.
	const mib = 2048
	const sectors = 2*mib + mib/2
	opts := func(j string) ExecOptions {
		return ExecOptions{JournalPath: j, ChunkSize: 256 << 10, CheckpointEveryBytes: 256 << 10}
	}
	for _, shift := range []uint64{1, 2, 3} {
		for _, right := range []bool{true, false} {
			for _, stale := range []bool{false, true} {
				t.Run(fmt.Sprintf("shift=%d/right=%v/stale=%v", shift, right, stale), func(t *testing.T) {
					t.Parallel()
					start := uint64(30 * mib)
					target := start + shift*mib
					if !right {
						target = start - shift*mib
					}
					for failAt := 1; ; failAt++ {
						d, md, data := newSparseDisk(t, 80<<20, start, sectors)
						pl := planMoveTo(t, md, target)
						jp := filepath.Join(t.TempDir(), "j.json")
						var last, previous []byte
						d.onWrite = func() {
							if raw, err := os.ReadFile(jp); err == nil && !bytes.Equal(raw, last) {
								previous, last = last, raw
							}
						}
						d.failAt = failAt
						if _, err := ExecutePlan(context.Background(), d, pl, opts(jp)); err == nil {
							break
						}
						d.failAt, d.onWrite = 0, nil
						if stale && previous != nil {
							if err := os.WriteFile(jp, previous, 0o600); err != nil {
								t.Fatal(err)
							}
						}
						if _, err := ResumeFromJournal(context.Background(), d, jp, opts(jp)); err != nil {
							t.Fatalf("failAt=%d: resume: %v", failAt, err)
						}
						assertMoved(t, d, data, target)
					}
				})
			}
		}
	}
}

func TestInterruptedOverlapMoveIsNotMountableAndNeedsRecovery(t *testing.T) {
	start := uint64(30 * 2048)
	d, md, _ := newSparseDisk(t, 80<<20, start, 14*2048)
	pl := planMoveTo(t, md, start+2048)
	jp := filepath.Join(t.TempDir(), "j.json")
	d.failAt = 5
	if _, err := ExecutePlan(context.Background(), d, pl, ExecOptions{JournalPath: jp, ChunkSize: 1 << 20}); err == nil {
		t.Fatal("expected failure")
	}
	j, err := LoadJournal(jp)
	if err != nil {
		t.Fatal(err)
	}
	if !NeedsRecovery(j) || !JournalMatchesDisk(j, md) {
		t.Fatal("interrupted overlapping move must be reported for recovery")
	}
	sec := make([]byte, 512)
	_, _ = d.ReadAt(sec, int64(start*512))
	if !bytes.Equal(sec, make([]byte, 512)) {
		t.Fatal("old boot sector must be blanked so Windows cannot mount a half-moved volume")
	}

	// A table changed by someone else in the meantime must stop the resume.
	d.failAt = 0
	tbl, _ := table.ParseGPT(d, d.size/512, 512)
	tbl.Entries[0].LastLBA -= 2048
	if err := table.WriteGPT(d, tbl); err != nil {
		t.Fatal(err)
	}
	if _, err := ResumeFromJournal(context.Background(), d, jp, ExecOptions{}); !errors.Is(err, ErrDeviceLayoutMismatch) {
		t.Fatalf("expected layout mismatch, got %v", err)
	}
}

func TestCancelDoesNotStopInsideOverlappingMove(t *testing.T) {
	start := uint64(30 * 2048)
	d, md, data := newSparseDisk(t, 80<<20, start, 14*2048)
	pl := planMoveTo(t, md, start+2048)
	ctx, cancel := context.WithCancel(context.Background())
	d.onWrite = func() {
		if d.writes == 4 {
			cancel()
		}
	}
	_, err := ExecutePlan(ctx, d, pl, ExecOptions{JournalPath: filepath.Join(t.TempDir(), "j.json"), ChunkSize: 1 << 20})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	assertMoved(t, d, data, start+2048)
}

func TestMoveNTFSBeyond2TiB(t *testing.T) {
	start := uint64(1<<32) - 10*2048
	target := start + 12*2048
	d, md, data := newSparseDisk(t, 3<<40, start, 14*2048)
	if _, err := ExecutePlan(context.Background(), d, planMoveTo(t, md, target), ExecOptions{JournalPath: filepath.Join(t.TempDir(), "j.json")}); err != nil {
		t.Fatal(err)
	}
	assertMoved(t, d, data, target)
}

func TestTrimFailureDoesNotFailPlan(t *testing.T) {
	start := uint64(10 * 2048)
	d, md, data := newSparseDisk(t, 80<<20, start, 14*2048)
	d.trimErr = errors.New("ERROR_NOT_SUPPORTED")
	res, err := ExecutePlan(context.Background(), d, planMoveTo(t, md, 40*2048), ExecOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Completed || len(res.Warnings) == 0 {
		t.Fatalf("expected completed result with TRIM warning, got %+v", res)
	}
	assertMoved(t, d, data, 40*2048)
}
