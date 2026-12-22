//go:build windows

package win32

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/ntfsmove"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
)

// These tests create, attach and repartition a virtual disk of their own, which needs an
// elevated Windows, so they only run where PM_REAL_NTFS=1 is set (the Windows CI job).

func ps(t *testing.T, script string) string {
	t.Helper()
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop';"+script).CombinedOutput()
	if err != nil {
		t.Fatalf("powershell %s: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newVirtualDisk attaches a fresh virtual disk with a single NTFS partition mounted at T:.
func newVirtualDisk(t *testing.T, style string, sizeMB, partMB int) (disk int) {
	t.Helper()
	if os.Getenv("PM_REAL_NTFS") != "1" {
		t.Skip("PM_REAL_NTFS != 1")
	}
	vhd := filepath.Join(t.TempDir(), "disk.vhdx")
	script := filepath.Join(t.TempDir(), "dp.txt")
	if err := os.WriteFile(script, []byte(fmt.Sprintf("create vdisk file=\"%s\" maximum=%d type=expandable\r\nattach vdisk\r\nconvert %s\r\n", vhd, sizeMB, style)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("diskpart", "/s", script).CombinedOutput(); err != nil {
		t.Fatalf("diskpart: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		_, _ = exec.Command("powershell", "-Command", "Dismount-DiskImage -ImagePath '"+vhd+"'").CombinedOutput()
	})
	n, err := strconv.Atoi(ps(t, "(Get-DiskImage -ImagePath '"+vhd+"').Number"))
	if err != nil {
		t.Fatal(err)
	}
	ps(t, fmt.Sprintf("New-Partition -DiskNumber %d -Size %dMB -DriveLetter T | Format-Volume -FileSystem NTFS -Confirm:$false | Out-Null", n, partMB))
	return n
}

func hashTree(t *testing.T, root string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[p] = sha256.Sum256(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// fillScattered fills the volume and then deletes most of it, leaving files of every kind
// spread up to the very end.
func fillScattered(t *testing.T, r *rand.Rand) {
	t.Helper()
	root := `T:\data`
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	blob := make([]byte, 24<<20)
	r.Read(blob)
	text := []byte(strings.Repeat("partition manual ", 200000))
	run := func(name string, args ...string) {
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Logf("%s %v: %v\n%s", name, args, err, out)
		}
	}
	var doomed []string
	for i := 0; ; i++ {
		dir := filepath.Join(root, fmt.Sprintf("d%d", i))
		if err := os.Mkdir(dir, 0o700); err != nil {
			break
		}
		full := false
		for k := 0; k < 150; k++ {
			if os.WriteFile(filepath.Join(dir, fmt.Sprintf("a fairly long file name so the directory needs its own clusters %d.bin", k)), blob[:r.Intn(20000)], 0o600) != nil {
				full = true
			}
		}
		if i%6 == 0 {
			c := filepath.Join(dir, "compressed")
			_ = os.Mkdir(c, 0o700)
			run("compact", "/c", c)
			_ = os.WriteFile(filepath.Join(c, "text.txt"), text, 0o600)
			_ = os.WriteFile(filepath.Join(dir, "ads.txt:stream"), blob[:3<<20], 0o600)
			sp := filepath.Join(dir, "sparse.bin")
			write := os.WriteFile(sp, nil, 0o600)
			run("fsutil", "sparse", "setflag", sp)
			if f, err := os.OpenFile(sp, os.O_RDWR, 0o600); err == nil && write == nil {
				for o := int64(0); o < 40<<20; o += 8 << 20 {
					_, _ = f.WriteAt(blob[:1<<20], o)
				}
				_ = f.Close()
			}
			exe := filepath.Join(dir, "wof.exe")
			_ = os.WriteFile(exe, text, 0o600)
			run("compact", "/c", "/exe:lzx", exe)
			run("cipher", "/e", "/a", filepath.Join(dir, "a fairly long file name so the directory needs its own clusters 1.bin"))
		}
		big := filepath.Join(dir, "big.bin")
		if os.WriteFile(big, blob, 0o600) != nil {
			full = true
		}
		if i%4 != 0 {
			doomed = append(doomed, big)
		}
		if full {
			break
		}
	}
	for _, p := range doomed {
		_ = os.Remove(p)
	}
}

func findDisk(t *testing.T, n int) model.Disk {
	t.Helper()
	began := time.Now()
	disks, err := EnumerateDisks()
	if took := time.Since(began); took > 3*time.Second {
		began = time.Now()
		vols, _ := enumerateMountedVolumes()
		t.Logf("listing the disks took %v (volumes alone: %v)", took, time.Since(began))
		for _, v := range vols {
			began = time.Now()
			min, err := QueryNTFSMinSizeBytes(v.volumeDevicePath, false)
			t.Logf("  minimum of %s %s: %d %v in %v", v.driveLetter, v.filesystem, min, err, time.Since(began))
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range disks {
		if d.DiskNumber == n {
			return d
		}
	}
	t.Fatalf("disk %d not found", n)
	return model.Disk{}
}

func ntfsPartition(t *testing.T, d model.Disk) model.Partition {
	t.Helper()
	for _, p := range d.Partitions {
		if p.Filesystem == model.FSNTFS {
			return p
		}
	}
	t.Fatal("no NTFS partition")
	return model.Partition{}
}

func movePartition(t *testing.T, n int, d model.Disk, p model.Partition, start uint64) error {
	t.Helper()
	plan, err := planner.PlanMove(d, model.MoveRequest{PartitionID: p.ID, TargetStartLBA: start})
	if err != nil {
		return err
	}
	return execute(t, n, plan)
}

func shrinkWithPlan(t *testing.T, n int, newSize uint64) error {
	t.Helper()
	d := findDisk(t, n)
	plan, err := planner.PlanResize(d, model.ResizeRequest{PartitionID: ntfsPartition(t, d).ID, NewSizeBytes: newSize})
	if err != nil {
		return err
	}
	return execute(t, n, plan)
}

func execute(t *testing.T, n int, plan *model.Plan) error {
	t.Helper()
	dev, err := OpenPhysicalDisk(n, true)
	if err != nil {
		return err
	}
	defer func() { _ = dev.Close() }()
	last, began := "", time.Now()
	logged := began
	_, err = engine.ExecutePlan(context.Background(), dev, plan, engine.ExecOptions{
		JournalPath: filepath.Join(t.TempDir(), "journal.json"),
		OnProgress: func(ev model.ProgressEvent) {
			if last = ev.Message; time.Since(logged) > 10*time.Second {
				logged = time.Now()
				t.Logf("%v %s", time.Since(began), last)
			}
		},
	})
	t.Logf("last progress: %s", last)
	return err
}

func checkVolume(t *testing.T, want map[string][32]byte) {
	t.Helper()
	began := time.Now()
	for {
		_, err := os.Stat(`T:\data`)
		if err == nil {
			break
		}
		if time.Since(began) > 30*time.Second {
			t.Fatalf("T: did not come back: %v\n%s", err, ps(t, "Get-Partition | Format-Table; Get-Volume | Format-Table UniqueId,DriveLetter,FileSystem,HealthStatus,Size"))
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("T: available after %v", time.Since(began))
	got := hashTree(t, `T:\data`)
	if len(got) != len(want) {
		t.Fatalf("%d files, want %d", len(got), len(want))
	}
	for p, h := range want {
		if got[p] != h {
			t.Fatalf("%s changed", p)
		}
	}
	if out, err := exec.Command("chkdsk", "T:").CombinedOutput(); err != nil {
		t.Fatalf("chkdsk: %v\n%s", err, out)
	}
}

func TestRealShrinkScatteredVolume(t *testing.T) {
	n := newVirtualDisk(t, "gpt", 2000, 1900)
	fillScattered(t, rand.New(rand.NewSource(1)))
	want := hashTree(t, `T:\data`)
	p := ntfsPartition(t, findDisk(t, n))
	held, err := os.Create(`T:\held-open.txt`) // must stay usable while the volume shrinks under it
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	t.Logf("files=%d size=%d MiB used=%d MiB minimum here=%d MiB, minimum in Disk Management=%s",
		len(want), p.SizeBytes>>20, p.UsedBytes>>20, p.MinSizeBytes>>20,
		ps(t, "[math]::Round((Get-PartitionSupportedSize -DriveLetter T).SizeMin/1MB)"))
	describeEnd(t)

	target := p.MinSizeBytes + 2<<20
	if err := shrinkWithPlan(t, n, target); err != nil {
		t.Fatal(err)
	}
	if _, err := held.WriteString("still here"); err != nil {
		t.Errorf("open file broke: %v", err)
	}
	after := ntfsPartition(t, findDisk(t, n))
	if after.DriveLetter != "T:" || after.VolumeGUID != p.VolumeGUID || after.UniqueGUID != p.UniqueGUID {
		t.Errorf("volume identity changed: %s %s %s -> %s %s %s", p.DriveLetter, p.VolumeGUID, p.UniqueGUID, after.DriveLetter, after.VolumeGUID, after.UniqueGUID)
	}
	if after.SizeBytes > target+2<<20 {
		t.Fatalf("size %d, want about %d", after.SizeBytes, target)
	}
	checkVolume(t, want)

	// And it still grows back and accepts files.
	d := findDisk(t, n)
	if err := shrinkWithPlan(t, n, d.SizeBytes-200<<20); err != nil {
		t.Fatalf("grow: %v", err)
	}
	write(t, `T:\after.bin`, make([]byte, 100<<20))
	checkVolume(t, want)

	// Moving it to another place keeps the letter as well.
	_ = held.Close()
	d = findDisk(t, n)
	p = ntfsPartition(t, d)
	if err := movePartition(t, n, d, p, p.StartLBA+(100<<20)/d.LogicalSectorSize); err != nil {
		t.Fatalf("move: %v", err)
	}
	checkVolume(t, want)
	if moved := ntfsPartition(t, findDisk(t, n)); moved.StartLBA == p.StartLBA || moved.DriveLetter != "T:" {
		t.Errorf("after the move: start %d -> %d, letter %s", p.StartLBA, moved.StartLBA, moved.DriveLetter)
	}
}

// A file held open without sharing is still relocated: the driver moves it underneath.
func TestRealShrinkInUse(t *testing.T) {
	n := newVirtualDisk(t, "mbr", 1500, 1400)
	fillScattered(t, rand.New(rand.NewSource(2)))
	want := hashTree(t, `T:\data`)
	for p := range want {
		if strings.HasSuffix(p, "big.bin") {
			name, _ := syscall.UTF16PtrFromString(p)
			h, err := syscall.CreateFile(name, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = syscall.CloseHandle(h) }()
		}
	}
	p := ntfsPartition(t, findDisk(t, n))
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() { // something keeps writing meanwhile
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				_ = os.WriteFile(fmt.Sprintf(`T:\busy%d.tmp`, i%5), make([]byte, (i%40)*10000), 0o600)
				time.Sleep(20 * time.Millisecond)
			}
		}
	}()
	began := time.Now()
	err := shrinkWithPlan(t, n, p.MinSizeBytes+32<<20)
	t.Logf("shrink took %v: %v", time.Since(began), err)
	close(stop)
	<-stopped
	if err != nil {
		t.Fatal(err)
	}
	if after := ntfsPartition(t, findDisk(t, n)); after.DriveLetter != "T:" || after.SizeBytes >= p.SizeBytes {
		t.Errorf("letter %s, size %d", after.DriveLetter, after.SizeBytes)
	}
}

// The volume Windows itself is running from, on a throwaway machine.
func TestRealShrinkRunningWindows(t *testing.T) {
	if os.Getenv("PM_REAL_NTFS_SYSTEM") != "1" {
		t.Skip("PM_REAL_NTFS_SYSTEM != 1")
	}
	disks, err := EnumerateDisks()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range disks {
		for _, p := range d.Partitions {
			t.Logf("disk %d %s %s %s size=%d used=%d min=%d active=%v", d.DiskNumber, d.TableType, p.DriveLetter, p.Filesystem, p.SizeBytes>>20, p.UsedBytes>>20, p.MinSizeBytes>>20, p.IsActiveOS)
		}
	}
	for _, d := range disks {
		for _, p := range d.Partitions {
			if !p.IsActiveOS {
				continue
			}
			theirs, _ := strconv.ParseUint(ps(t, "[math]::Round((Get-PartitionSupportedSize -DriveLetter C).SizeMin/1MB)"), 10, 64)
			t.Logf("Disk Management minimum: %d MiB", theirs)
			target := max(p.MinSizeBytes+4<<30, theirs<<20-6<<30) // clearly below what Windows offers
			began := time.Now()
			obs, err := OnlineShrinkObstacles(context.Background(), d.DiskNumber, d.LogicalSectorSize, p, p.MinSizeBytes)
			t.Logf("obstacles at minimum: %+v err=%v in %v", obs, err, time.Since(began))
			for obs.LockedFiles = []string{"?"}; len(obs.LockedFiles) > 0; target += 1 << 30 {
				if target >= p.SizeBytes {
					t.Skip("the page file sits at the very end: only Pre-OS mode can shrink this one")
				}
				if obs, err = OnlineShrinkObstacles(context.Background(), d.DiskNumber, d.LogicalSectorSize, p, target); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("target %d MiB: %+v", target>>20, obs)
			plan, err := planner.PlanResize(d, model.ResizeRequest{PartitionID: p.ID, NewSizeBytes: target})
			if err != nil {
				t.Fatal(err)
			}
			dev, err := OpenPhysicalDisk(d.DiskNumber, true)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dev.Close() }()
			began = time.Now()
			logged := began
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
			defer cancel()
			last := ""
			_, err = engine.ExecutePlan(ctx, dev, plan, engine.ExecOptions{
				JournalPath: filepath.Join(t.TempDir(), "journal.json"),
				OnProgress: func(ev model.ProgressEvent) {
					if last = ev.Message; time.Since(logged) > 20*time.Second {
						logged = time.Now()
						t.Logf("%v %s", time.Since(began), last)
					}
				},
			})
			t.Logf("shrink of C: took %v, last: %s", time.Since(began), last)
			if err != nil {
				t.Fatal(err)
			}
			t.Log(ps(t, "Get-Partition | Format-Table; Get-Volume -DriveLetter C | Format-List Size,SizeRemaining,HealthStatus"))
			out, err := exec.Command("chkdsk", "C:").CombinedOutput()
			t.Logf("chkdsk C: %v\n%s", err, out)
			return
		}
	}
	t.Fatal("running Windows not found")
}

// Windows races with us for the letter of a volume that moved, so one success proves little.
func TestRealMoveKeepsLetter(t *testing.T) {
	for _, style := range []string{"gpt", "mbr"} {
		t.Run(style, func(t *testing.T) {
			n := newVirtualDisk(t, style, 400, 200)
			write(t, `T:\file.txt`, []byte("content"))
			for i := range 10 {
				d := findDisk(t, n)
				p := ntfsPartition(t, d)
				delta := (100 << 20) / d.LogicalSectorSize
				start := p.StartLBA + delta
				if i%2 == 1 {
					start = max(p.StartLBA-delta, 2048)
				}
				began := time.Now()
				if err := movePartition(t, n, d, p, start); err != nil {
					t.Fatalf("move %d: %v", i, err)
				}
				t.Logf("move %d took %v", i, time.Since(began))
				time.Sleep(time.Second)
				b, err := os.ReadFile(`T:\file.txt`)
				if q := ntfsPartition(t, findDisk(t, n)); q.DriveLetter != "T:" || q.StartLBA == p.StartLBA || string(b) != "content" {
					t.Fatalf("move %d: letter %q, start %d (asked for %d), content %q %v", i, q.DriveLetter, q.StartLBA, start, b, err)
				}
			}
		})
	}
}

// describeEnd logs which metadata can be moved, to keep FixedEnd honest.
func describeEnd(t *testing.T) {
	t.Helper()
	enableBackupPrivileges()
	h, err := openWin32Handle(`\\.\T:`, genericRead|genericWrite, fileShareRead|fileShareWrite, openExisting, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.CloseHandle(h) }()
	vol, err := newNtfsVolume(h, `\\.\T:`)
	if err != nil {
		t.Fatal(err)
	}
	fixed, err := ntfsmove.FixedEnd(vol)
	t.Logf("clusters=%d fixedEnd=%d err=%v", vol.data.TotalClusters, fixed, err)
	if f, err := vol.Open(ntfsmove.Owner{Record: 0, Seq: 1, Type: 0x80}, `\$MFT`); err == nil {
		bm, _ := vol.Bitmap()
		for c := vol.data.TotalClusters / 2; c < vol.data.TotalClusters; c++ {
			if bm[c/8]&(1<<(c%8)) == 0 {
				t.Logf("moving the start of the MFT: vcn0=%v vcn4=%v vcn16=%v", f.Move(0, c, 1), f.Move(4, c, 1), f.Move(16, c, 1))
				break
			}
		}
		_ = f.Close()
	}
	for rec := uint64(0); rec < 40; rec++ {
		number, raw, err := vol.ReadRecord(rec)
		if err != nil || number != rec {
			continue
		}
		r, err := ntfsmove.ParseRecord(raw, rec)
		if err != nil {
			t.Fatalf("record %d: %v", rec, err)
		}
		for _, s := range r.Streams {
			owner := ntfsmove.Owner{Record: r.Base, Seq: r.BaseSeq, Type: s.Type, Name: s.Name}
			f, err := vol.Open(owner, `\`+r.Name)
			if err != nil {
				t.Logf("record %d %s type 0x%X %q %v: open: %v", rec, r.Name, s.Type, s.Name, s.Extents[:1], err)
				continue
			}
			live, xerr := f.Extents()
			var errs []error
			if len(live) > 0 {
				// Move the last cluster somewhere free.
				bm, _ := vol.Bitmap()
				last := live[len(live)-1]
				for c := vol.data.TotalClusters / 2; c < vol.data.TotalClusters; c++ {
					if bm[c/8]&(1<<(c%8)) == 0 {
						errs = append(errs, f.Move(last.VCN+last.Count-1, c, 1))
						break
					}
				}
			}
			t.Logf("record %d %s type 0x%X %q parsed=%d live=%d(%v): move=%v", rec, r.Name, s.Type, s.Name, len(s.Extents), len(live), xerr, errors.Join(errs...))
			_ = f.Close()
		}
	}
}

// TestRealFormatEx shows which ways of naming a volume the formatter of Windows takes.
func TestRealFormatEx(t *testing.T) {
	n := newVirtualDisk(t, "gpt", 1000, 300)
	d := findDisk(t, n)
	p := ntfsPartition(t, d)
	root, err := FindVolumeRootForExtent(n, d.LogicalSectorSize, p.StartLBA, p.EndLBA)
	if err != nil {
		t.Fatal(err)
	}
	works := false
	for _, form := range []string{"T:", `T:\`, strings.TrimSuffix(root, `\`), ensureTrailingBackslash(root)} {
		for _, fs := range []string{"NTFS", "FAT32", "exFAT"} {
			ok, codes, err := formatVolume(form, fs, "X", true, nil)
			t.Logf("%q %s: %v %x %v", form, fs, ok, codes, err)
			works = works || ok
		}
	}
	if !works {
		t.Fatal("nothing works")
	}
}
