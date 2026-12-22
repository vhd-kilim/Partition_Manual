//go:build windows

package server

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/disktools"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

// These tests use the program as a person would, on virtual disks of their own. They need an
// elevated Windows and only run where PM_REAL_NTFS=1 is set (the Windows CI job).

type realEnv struct {
	*testing.T
	srv         *Server
	base, token string
}

func newRealEnv(t *testing.T) *realEnv {
	t.Helper()
	if os.Getenv("PM_REAL_NTFS") != "1" {
		t.Skip("PM_REAL_NTFS != 1")
	}
	return &realEnv{T: t}
}

func (e *realEnv) ps(script string) string {
	e.Helper()
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop';$ProgressPreference='SilentlyContinue';"+script).CombinedOutput()
	if err != nil {
		e.Fatalf("powershell %s: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newDisk attaches an empty virtual disk and returns its number and file.
func (e *realEnv) newDisk(sizeMB int) (int, string) {
	e.Helper()
	vhd := filepath.Join(e.TempDir(), "disk.vhdx")
	script := filepath.Join(e.TempDir(), "dp.txt")
	if err := os.WriteFile(script, []byte(fmt.Sprintf("create vdisk file=\"%s\" maximum=%d type=expandable\r\nattach vdisk\r\n", vhd, sizeMB)), 0o600); err != nil {
		e.Fatal(err)
	}
	if out, err := exec.Command("diskpart", "/s", script).CombinedOutput(); err != nil {
		e.Fatalf("diskpart: %v\n%s", err, out)
	}
	e.Cleanup(func() { e.detach(vhd) })
	n, err := strconv.Atoi(e.ps("(Get-DiskImage -ImagePath '" + vhd + "').Number"))
	if err != nil {
		e.Fatal(err)
	}
	return n, vhd
}

func (e *realEnv) detach(vhd string) {
	_, _ = exec.Command("powershell", "-Command", "Dismount-DiskImage -ImagePath '"+vhd+"'").CombinedOutput()
}

func (e *realEnv) start() {
	e.Helper()
	e.srv, e.base, e.token = startTestServer(e.T, Options{SettingsPath: filepath.Join(e.TempDir(), "s.json")})
}

func (e *realEnv) reload() {
	e.Helper()
	if resp := doAPI(e.T, http.MethodPost, e.base+"/api/physical/reload", e.token, nil, nil); resp.StatusCode != http.StatusOK {
		e.Fatal("reload:", resp.Status)
	}
}

func (e *realEnv) disk(n int) model.Disk {
	e.Helper()
	_, disks := getDisks(e.T, e.base, e.token)
	for _, d := range disks {
		if d.DiskNumber == n {
			return d
		}
	}
	e.Fatalf("disk %d is not listed", n)
	return model.Disk{}
}

func (e *realEnv) do(tool string, body map[string]any) {
	e.Helper()
	body["confirm_text"] = "CONFIRMAR"
	mustJob(e.T, e.srv, e.base, e.token, "/api/"+tool, body)
}

// part finds a partition by its label.
func (e *realEnv) part(n int, label string) model.Partition {
	e.Helper()
	d := e.disk(n)
	for _, p := range d.Partitions {
		if p.Label == label {
			return p
		}
	}
	e.Fatalf("no partition %q in %+v", label, d.Partitions)
	return model.Partition{}
}

func (e *realEnv) fill(root string, mb int) map[string][32]byte {
	e.Helper()
	r := rand.New(rand.NewSource(int64(mb)))
	out := map[string][32]byte{}
	for i := 0; i < mb; i++ {
		b := make([]byte, r.Intn(2<<20))
		r.Read(b)
		name := fmt.Sprintf(`pasta %d\arquivo é %d.bin`, i%7, i)
		p := filepath.Join(root, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, b, 0o600)); err != nil {
			e.Fatal(err)
		}
		out[name] = sha256.Sum256(b)
	}
	return out
}

func (e *realEnv) check(root string, want map[string][32]byte) {
	e.Helper()
	for name, sum := range want {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			e.Fatal(err)
		}
		if sha256.Sum256(b) != sum {
			e.Fatalf("%s changed", name)
		}
	}
	if out, err := exec.Command("chkdsk", strings.TrimSuffix(root, `\`)).CombinedOutput(); err != nil {
		e.Fatalf("chkdsk %s: %v\n%s", root, err, out)
	}
}

func TestRealToolsPartitionLife(t *testing.T) {
	e := newRealEnv(t)
	n, _ := e.newDisk(3000)
	e.start()
	id := func() string { return e.disk(n).ID }
	e.do("tools/init", map[string]any{"disk_id": id()})

	create := func(label, fs, letter string, mb uint64) {
		t.Helper()
		e.do("tools/create", map[string]any{"disk_id": id(), "start_lba": largestGap(e.disk(n)).StartLBA, "size_bytes": mb << 20, "filesystem": fs, "label": label, "letter": letter})
	}
	create("DADOS", "ntfs", "R", 800)
	create("PEN", "fat32", "S", 400)
	create("CAMERA", "exfat", "", 500)
	create("ESCONDIDA", "ntfs", "none", 200)
	if d := e.disk(n); len(d.Partitions) != 4 && d.Partitions[0].OSRole != model.RoleMSR {
		t.Fatalf("%+v", d.Partitions)
	}
	if p := e.part(n, "DADOS"); p.DriveLetter != "R:" || p.Filesystem != model.FSNTFS || p.SizeBytes != 800<<20 {
		t.Fatalf("%+v", p)
	}
	if p := e.part(n, "CAMERA"); p.DriveLetter == "" || p.Filesystem != model.FSExFAT {
		t.Fatalf("%+v", p)
	}
	if p := e.part(n, "ESCONDIDA"); p.DriveLetter != "" {
		t.Fatalf("%+v", p)
	}
	want := e.fill(`R:\`, 100)
	wantPen := e.fill(`S:\`, 30)

	e.do("tools/letter", map[string]any{"disk_id": id(), "partition_id": e.part(n, "DADOS").ID, "letter": "W"})
	e.check(`W:\`, want)
	e.do("tools/label", map[string]any{"disk_id": id(), "partition_id": e.part(n, "DADOS").ID, "label": "Fotos da família"})
	e.do("tools/format", map[string]any{"disk_id": id(), "partition_id": e.part(n, "CAMERA").ID, "filesystem": "ntfs", "label": "NOVA"})
	if p := e.part(n, "NOVA"); p.Filesystem != model.FSNTFS {
		t.Fatalf("%+v", p)
	}

	// Files in use stop a format before anything is lost.
	f, err := os.Open(`S:\pasta 0\arquivo é 0.bin`)
	if err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, e.srv, e.base, e.token, "/api/tools/format", map[string]any{"disk_id": id(), "partition_id": e.part(n, "PEN").ID, "filesystem": "ntfs", "confirm_text": "CONFIRMAR"}, "feche")
	_ = f.Close()
	e.check(`S:\`, wantPen)

	e.do("tools/delete", map[string]any{"disk_id": id(), "partition_id": e.part(n, "Fotos da família").ID})
	e.do("tools/delete", map[string]any{"disk_id": id(), "partition_id": e.part(n, "PEN").ID})
	if _, err := os.Stat(`W:\`); err == nil {
		t.Fatal("deleted partition still there")
	}
	e.do("lost/scan", map[string]any{"disk_id": id()})
	e.srv.mu.RLock()
	lost := append([]disktools.Lost(nil), e.srv.lost...)
	e.srv.mu.RUnlock()
	t.Logf("found %+v", lost)
	if len(lost) != 2 {
		t.Fatal("expected two lost partitions")
	}
	for _, l := range lost {
		e.do("tools/restore", map[string]any{"disk_id": id(), "start_lba": l.StartLBA})
	}
	e.check(e.part(n, "Fotos da família").DriveLetter+`\`, want)
	e.check(e.part(n, "PEN").DriveLetter+`\`, wantPen)
}

func TestRealToolsConvertToGPT(t *testing.T) {
	e := newRealEnv(t)
	n, _ := e.newDisk(1000)
	e.ps(fmt.Sprintf("Initialize-Disk -Number %d -PartitionStyle MBR; New-Partition -DiskNumber %d -Size 400MB -DriveLetter R | Format-Volume -FileSystem NTFS -NewFileSystemLabel DADOS | Out-Null; New-Partition -DiskNumber %d -Size 300MB -DriveLetter S | Format-Volume -FileSystem FAT32 -NewFileSystemLabel PEN | Out-Null", n, n, n))
	want, wantPen := e.fill(`R:\`, 60), e.fill(`S:\`, 20)
	e.start()
	e.do("tools/convert", map[string]any{"disk_id": e.disk(n).ID})
	if style := e.ps(fmt.Sprintf("(Get-Disk -Number %d).PartitionStyle", n)); style != "GPT" {
		t.Fatal(style)
	}
	e.check(`R:\`, want)
	e.check(`S:\`, wantPen)
}

func TestRealToolsCloneDataDisk(t *testing.T) {
	e := newRealEnv(t)
	src, _ := e.newDisk(1500)
	dst, _ := e.newDisk(2500)
	e.start()
	e.do("tools/init", map[string]any{"disk_id": e.disk(src).ID})
	for _, c := range []struct {
		label, fs, letter string
		mb                uint64
	}{{"PEN", "fat32", "S", 300}, {"DADOS", "ntfs", "R", 900}} {
		e.do("tools/create", map[string]any{"disk_id": e.disk(src).ID, "start_lba": largestGap(e.disk(src)).StartLBA, "size_bytes": c.mb << 20, "filesystem": c.fs, "label": c.label, "letter": c.letter})
	}
	want, wantPen := e.fill(`R:\`, 150), e.fill(`S:\`, 30)

	// A program keeps a file open and another writes all the time, as on a disk in use.
	f, err := os.Create(`R:\aberto.txt`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = f.Write(bytes.Repeat([]byte("x"), 4096))
				_, _ = f.Seek(0, io.SeekStart)
			}
		}
	}()
	e.do("clone", map[string]any{"source_disk_id": e.disk(src).ID, "target_disk_id": e.disk(dst).ID, "use_all": true, "verify": true})
	close(stop)
	<-stopped
	p, pen := e.part(dst, "DADOS"), e.part(dst, "PEN")
	if p.SizeBytes < 2000<<20 || p.DriveLetter == "" || p.DriveLetter == "R:" || p.FreeBytes < 1500<<20 {
		t.Errorf("not grown: %+v", p)
	}
	e.check(p.DriveLetter+`\`, want)
	e.check(pen.DriveLetter+`\`, wantPen)
	e.check(`S:\`, wantPen)

	// One partition into free space of another disk.
	third, _ := e.newDisk(1500)
	e.reload()
	e.do("tools/init", map[string]any{"disk_id": e.disk(third).ID})
	e.do("clone", map[string]any{"source_disk_id": e.disk(src).ID, "target_disk_id": e.disk(third).ID, "partition_id": e.part(src, "DADOS").ID, "start_lba": largestGap(e.disk(third)).StartLBA, "use_all": true, "verify": true})
	p = e.part(third, "DADOS")
	if p.SizeBytes < 1300<<20 {
		t.Errorf("not grown: %+v", p)
	}
	e.check(p.DriveLetter+`\`, want)
}

// TestRealToolsCloneSystemDisk clones a disk laid out like that of a Windows that starts by UEFI.
func TestRealToolsCloneSystemDisk(t *testing.T) {
	e := newRealEnv(t)
	src, srcFile := e.newDisk(1500)
	e.ps(fmt.Sprintf(`Initialize-Disk -Number %[1]d -PartitionStyle GPT
$p = New-Partition -DiskNumber %[1]d -Size 200MB -DriveLetter S
Format-Volume -Partition $p -FileSystem FAT32 -NewFileSystemLabel SYSTEM | Out-Null
New-Item S:\EFI\Microsoft\Boot -ItemType Directory | Out-Null; Set-Content S:\EFI\Microsoft\Boot\BCD teste
$p | Remove-PartitionAccessPath -AccessPath S:\
Set-Partition -DiskNumber %[1]d -PartitionNumber $p.PartitionNumber -GptType '{c12a7328-f81f-11d2-ba4b-00a0c93ec93b}'
New-Partition -DiskNumber %[1]d -Size 700MB -DriveLetter R | Format-Volume -FileSystem NTFS -NewFileSystemLabel Windows | Out-Null
New-Partition -DiskNumber %[1]d -UseMaximumSize -GptType '{de94bba4-06d1-4d40-a16a-bfd50179d6ac}' | Out-Null
New-Item R:\Windows\System32 -ItemType Directory | Out-Null; Copy-Item C:\Windows\System32\ntoskrnl.exe,C:\Windows\System32\winload.efi R:\Windows\System32`, src))
	want := e.fill(`R:\`, 100)
	dst, _ := e.newDisk(3000)
	e.start()
	before := e.disk(src)
	e.do("clone", map[string]any{"source_disk_id": before.ID, "target_disk_id": e.disk(dst).ID, "use_all": true, "verify": true})
	if s := e.ps(fmt.Sprintf("(Get-Disk -Number %d).IsOffline", dst)); s != "True" {
		t.Error("the copy is in use next to the original:", s)
	}
	e.check(`R:\`, want)

	// The original leaves, the copy takes its place.
	e.detach(srcFile)
	e.ps(fmt.Sprintf("Set-Disk -Number %d -IsOffline $false; Start-Sleep 2", dst))
	e.reload()
	after := e.disk(dst)
	if after.DiskGUID != before.DiskGUID || len(after.Partitions) != len(before.Partitions) {
		t.Fatalf("before %+v\nafter %+v", before, after)
	}
	for i, p := range after.Partitions {
		q := before.Partitions[i]
		if p.UniqueGUID != q.UniqueGUID || p.TypeGUID != q.TypeGUID || p.FSUUID != q.FSUUID || i < 3 && p.StartLBA != q.StartLBA {
			t.Errorf("%+v\nwas %+v", p, q)
		}
	}
	p := e.part(dst, "Windows")
	if p.SizeBytes < 2000<<20 {
		t.Errorf("not grown: %+v", p)
	}
	if p.DriveLetter == "" {
		e.do("tools/letter", map[string]any{"disk_id": after.ID, "partition_id": p.ID, "letter": "W"})
		p.DriveLetter = "W:"
	}
	e.check(p.DriveLetter+`\`, want)
}

// TestRealToolsRunningWindows makes sure that the disk with the running Windows can be read as at
// one instant and that nothing vital on it can be erased.
func TestRealToolsRunningWindows(t *testing.T) {
	e := newRealEnv(t)
	e.start()
	_, disks := getDisks(t, e.base, e.token)
	for _, d := range disks {
		for _, p := range d.Partitions {
			if !p.IsActiveOS {
				continue
			}
			for _, tool := range []string{"delete", "format", "letter"} {
				if ev := callJob(t, e.srv, e.base, e.token, "/api/tools/"+tool, map[string]any{"disk_id": d.ID, "partition_id": p.ID, "confirm_text": "CONFIRMAR", "letter": "X", "filesystem": "ntfs"}); ev.Error == "" {
					t.Fatal(tool, "accepted")
				}
			}
			dev, err := win32.OpenPhysicalDisk(d.DiskNumber, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dev.Close() }()
			items, release, err := win32.OpenCloneSources(dev, d, d.Partitions)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			for i, it := range items {
				var total uint64
				for _, r := range it.Ranges {
					total += r.Len
				}
				t.Logf("%s: %d MiB in %d ranges, %d MiB used", it.Name, total>>20, len(it.Ranges), d.Partitions[i].UsedBytes>>20)
				boot := make([]byte, 512)
				if _, err := it.Src.ReadAt(boot, int64(it.SrcOff)); err != nil {
					t.Error(err)
				}
				if d.Partitions[i].IsActiveOS {
					if string(boot[3:7]) != "NTFS" || it.SrcOff != 0 {
						t.Error("not reading from a snapshot")
					}
					if used := d.Partitions[i].UsedBytes; total < used*9/10 || total > used*13/10 {
						t.Error("the parts to copy do not match what is in use")
					}
				}
			}
			return
		}
	}
	t.Fatal("running Windows not found")
}

func TestRealToolsUsage(t *testing.T) {
	e := newRealEnv(t)
	n, _ := e.newDisk(600)
	e.start()
	e.do("tools/init", map[string]any{"disk_id": e.disk(n).ID})
	e.do("tools/create", map[string]any{"disk_id": e.disk(n).ID, "start_lba": largestGap(e.disk(n)).StartLBA, "filesystem": "ntfs", "label": "U", "letter": "U"})
	e.fill(`U:\`, 40)
	e.do("usage/scan", map[string]any{"disk_id": e.disk(n).ID, "partition_id": e.part(n, "U").ID})
	l, err := e.srv.usage.List(nil)
	if err != nil || l.Files < 40 || l.Size < 20<<20 {
		t.Fatalf("%+v %v", l, err)
	}
}
