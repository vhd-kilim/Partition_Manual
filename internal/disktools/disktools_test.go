package disktools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
)

const mib = model.OneMiB

func newImage(t *testing.T, size uint64) *engine.FileDevice {
	t.Helper()
	path := filepath.Join(t.TempDir(), "disk.img")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.Truncate(int64(size)), f.Close()); err != nil {
		t.Fatal(err)
	}
	dev, err := engine.OpenFileDevice(path, 512, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dev.Close() })
	return dev
}

func layout(t *testing.T, dev engine.BlockDevice) model.Disk {
	t.Helper()
	d, err := ReadLayout(dev, model.Disk{ID: "d"})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// addWith creates a partition of sizeMiB and fills it with a filesystem made by the given tool.
func addWith(t *testing.T, dev engine.BlockDevice, sizeMiB uint64, fs model.FilesystemType, tool ...string) model.Partition {
	t.Helper()
	d := layout(t, dev)
	start, _, ok := AlignedFree(d, d.Gaps[len(d.Gaps)-1])
	if !ok {
		t.Fatal("no room")
	}
	p, err := AddPartition(dev, d, model.Partition{StartLBA: start, EndLBA: start + sizeMiB*2048 - 1, Filesystem: fs})
	if err != nil {
		t.Fatal(err)
	}
	if len(tool) > 0 {
		if _, err := exec.LookPath(tool[0]); err != nil {
			t.Skipf("%s not installed", tool[0])
		}
		img := filepath.Join(t.TempDir(), "part.img")
		if err := os.WriteFile(img, make([]byte, sizeMiB*mib), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(tool[0], append(tool[1:], img)...).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		b, err := os.ReadFile(img)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dev.WriteAt(b, int64(start*512)); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func initGPT(t *testing.T, dev engine.BlockDevice) {
	t.Helper()
	if err := InitDisk(dev); err != nil {
		t.Fatal(err)
	}
}

func initMBR(t *testing.T, dev engine.BlockDevice) {
	t.Helper()
	if err := table.WriteMBR(dev, &table.MBRTable{SectorSize: 512, DiskSignature: 0x1234}); err != nil {
		t.Fatal(err)
	}
}

func scan(t *testing.T, dev engine.BlockDevice, d model.Disk) []Lost {
	t.Helper()
	var out []Lost
	if err := FindLost(context.Background(), dev, d, func(l Lost) { out = append(out, l) }, func(_, _ uint64) {}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDeletedPartitionsComeBack(t *testing.T) {
	t.Parallel()
	for _, style := range []string{"gpt", "mbr", "wiped"} {
		t.Run(style, func(t *testing.T) {
			dev := newImage(t, 400*mib)
			if style == "mbr" {
				initMBR(t, dev)
			} else {
				initGPT(t, dev)
			}
			want := []model.Partition{
				addWith(t, dev, 64, model.FSNTFS, "mkfs.ntfs", "-F", "-Q", "-q", "-L", "Fotos é"),
				addWith(t, dev, 48, model.FSFAT32, "mkfs.vfat", "-F", "32", "-s", "1", "-n", "PENDRIVE"),
				addWith(t, dev, 80, model.FSExt4, "mkfs.ext4", "-q", "-L", "linux"),
				addWith(t, dev, 64, model.FSExFAT, "mkfs.exfat"),
			}
			if style == "wiped" { // the whole table is gone
				if err := ClearRange(dev, 0, dev.SizeBytes()); err != nil {
					t.Fatal(err)
				}
			} else {
				for _, p := range want {
					if err := DeletePartition(dev, layout(t, dev), p); err != nil {
						t.Fatal(err)
					}
				}
			}
			d, err := ReadLayout(dev, model.Disk{})
			if (err != nil) != (style == "wiped") || len(d.Partitions) != 0 {
				t.Fatalf("not empty: %v %+v", err, d.Partitions)
			}
			found := scan(t, dev, d)
			if len(found) != len(want) {
				t.Fatalf("found %v", found)
			}
			if style == "wiped" {
				initGPT(t, dev)
			}
			for i, l := range found {
				if l.StartLBA != want[i].StartLBA || l.EndLBA != want[i].EndLBA && l.EndLBA != want[i].EndLBA+2048 || l.Filesystem != want[i].Filesystem {
					t.Errorf("found %+v, want %+v", l, want[i])
				}
				if l.EndLBA > want[i].EndLBA { // see finish: NTFS made for the exact partition size
					l.EndLBA = want[i].EndLBA
				}
				if _, err := AddPartition(dev, layout(t, dev), l.Partition()); err != nil {
					t.Error(err)
				}
			}
			if found[0].Label != "Fotos é" || found[1].Label != "PENDRIVE" || found[2].Label != "linux" {
				t.Errorf("labels: %+v", found)
			}
			if after := layout(t, dev); len(after.Partitions) != 4 || after.Partitions[2].Filesystem != model.FSExt4 {
				t.Errorf("after: %+v", after.Partitions)
			}
		})
	}
}

func TestEmptySpaceHasNothingToFind(t *testing.T) {
	t.Parallel()
	dev := newImage(t, 64*mib)
	initGPT(t, dev)
	noise := make([]byte, 60*mib)
	rand.New(rand.NewSource(1)).Read(noise)
	if _, err := dev.WriteAt(noise, int64(mib)); err != nil {
		t.Fatal(err)
	}
	if got := scan(t, dev, layout(t, dev)); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestAddAndDeleteRefusals(t *testing.T) {
	t.Parallel()
	dev := newImage(t, 100*mib)
	initMBR(t, dev)
	for range 4 {
		addWith(t, dev, 4, model.FSNTFS)
	}
	d := layout(t, dev)
	if _, err := AddPartition(dev, d, model.Partition{StartLBA: 40 * 2048, EndLBA: 44*2048 - 1}); err == nil {
		t.Error("fifth primary partition accepted")
	}
	if _, err := AddPartition(dev, d, model.Partition{StartLBA: d.Partitions[0].StartLBA, EndLBA: d.Partitions[0].EndLBA}); err == nil {
		t.Error("overlap accepted")
	}
	stale := d.Clone()
	if err := DeletePartition(dev, d, d.Partitions[1]); err != nil {
		t.Fatal(err)
	}
	if err := CheckUnchanged(dev, stale); !errors.Is(err, ErrLayoutChanged) {
		t.Errorf("stale layout: %v", err)
	}
	if err := DeletePartition(dev, stale, stale.Partitions[1]); !errors.Is(err, ErrLayoutChanged) {
		t.Errorf("deleted twice: %v", err)
	}
	if err := CheckUnchanged(dev, layout(t, dev)); err != nil {
		t.Error(err)
	}
}

func TestConvertToGPT(t *testing.T) {
	t.Parallel()
	dev := newImage(t, 200*mib)
	initMBR(t, dev)
	addWith(t, dev, 64, model.FSNTFS, "mkfs.ntfs", "-F", "-Q", "-q", "-L", "dados")
	addWith(t, dev, 80, model.FSExt4, "mkfs.ext4", "-q")
	before := layout(t, dev)
	if err := ConvertToGPT(dev, before); err != nil {
		t.Fatal(err)
	}
	after := layout(t, dev)
	if after.TableType != model.TableGPT || len(after.Partitions) != 2 {
		t.Fatalf("%+v", after)
	}
	for i, p := range after.Partitions {
		if q := before.Partitions[i]; p.StartLBA != q.StartLBA || p.EndLBA != q.EndLBA || p.Filesystem != q.Filesystem {
			t.Errorf("partition %d: %+v, was %+v", i, p, q)
		}
	}
	if err := ConvertToGPT(dev, after); err == nil {
		t.Error("converted a GPT disk")
	}

	full := newImage(t, 64*mib)
	initMBR(t, full)
	d := layout(t, full)
	if _, err := AddPartition(full, d, model.Partition{StartLBA: 2048, EndLBA: d.TotalSectors - 1, Filesystem: model.FSNTFS}); err != nil {
		t.Fatal(err)
	}
	if err := ConvertToGPT(full, layout(t, full)); err == nil {
		t.Error("no room for the backup table, yet converted")
	}
	if layout(t, full).TableType != model.TableMBR {
		t.Error("refused conversion changed the disk")
	}
}

func content(t *testing.T, dev engine.BlockDevice, p model.Partition) []byte {
	t.Helper()
	b := make([]byte, p.LengthSectors()*512)
	if err := readFull(dev, b, p.StartLBA*512); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCloneDisk(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		style    string
		dstMiB   uint64
		useAll   bool
		identity bool
	}{{"gpt", 200, false, true}, {"gpt", 300, true, true}, {"gpt", 170, false, false}, {"mbr", 300, true, false}, {"mbr", 200, true, true}} {
		t.Run(fmt.Sprintf("%s-%d-%v", tc.style, tc.dstMiB, tc.useAll), func(t *testing.T) {
			src, dst := newImage(t, 200*mib), newImage(t, tc.dstMiB*mib)
			if tc.style == "gpt" {
				initGPT(t, src)
			} else {
				initMBR(t, src)
			}
			addWith(t, src, 20, model.FSFAT32)
			big := addWith(t, src, 100, model.FSNTFS, "mkfs.ntfs", "-F", "-Q", "-q")
			gone := addWith(t, src, 10, model.FSNTFS)
			addWith(t, src, 30, model.FSExt4, "mkfs.ext4", "-q")
			if err := DeletePartition(src, layout(t, src), gone); err != nil {
				t.Fatal(err)
			}
			noise := make([]byte, 20*mib)
			rand.New(rand.NewSource(2)).Read(noise)
			if _, err := src.WriteAt(noise, int64(big.StartLBA*512+20*mib)); err != nil {
				t.Fatal(err)
			}
			s, d := layout(t, src), model.Disk{LogicalSectorSize: 512, TotalSectors: tc.dstMiB * 2048, SizeBytes: tc.dstMiB * mib}
			parts, err := LayoutClone(s, d, tc.useAll)
			if err != nil {
				t.Fatal(err)
			}
			var items []CopyItem
			for _, c := range parts {
				items = append(items, CopyItem{Name: c.Source.ID, Src: src, SrcOff: c.Source.StartLBA * 512, DstOff: c.Target.StartLBA * 512, Ranges: []Range{{0, c.Source.LengthSectors() * 512}}})
			}
			res, err := Copy(context.Background(), dst, items, true, func(_, _ string, _, _ uint64) {})
			if err != nil || res.Bytes != 150*mib || res.Unreadable != 0 {
				t.Fatal(res, err)
			}
			if err := WriteCloneTable(src, dst, s, parts, tc.identity); err != nil {
				t.Fatal(err)
			}
			got := layout(t, dst)
			if len(got.Partitions) != 3 {
				t.Fatalf("%+v", got.Partitions)
			}
			if same := got.DiskGUID == s.DiskGUID && got.MBRSignature == s.MBRSignature; same != tc.identity {
				t.Errorf("same identity: %v", same)
			}
			for i, p := range got.Partitions {
				q := s.Partitions[i]
				if (p.UniqueGUID == q.UniqueGUID) != (tc.identity || tc.style == "mbr") {
					t.Errorf("partition %d: identity %s, was %s", i, p.UniqueGUID, q.UniqueGUID)
				}
				b := content(t, dst, p)
				if want := content(t, src, q); !bytes.Equal(b[:len(want)], want) {
					t.Errorf("partition %d differs", i)
				}
				if i < 2 && p.StartLBA != q.StartLBA {
					t.Errorf("partition %d moved to %d", i, p.StartLBA)
				}
			}
			if end := got.Partitions[2].EndLBA; tc.useAll && end < got.LastUsableLBA-4096 {
				t.Errorf("space left over: ends at %d of %d", end, got.LastUsableLBA)
			}
		})
	}
}

func TestCloneToSmallerDisk(t *testing.T) {
	t.Parallel()
	src := newImage(t, 200*mib)
	initGPT(t, src)
	addWith(t, src, 150, model.FSNTFS)
	s := layout(t, src)
	s.Partitions[0].Filesystem, s.Partitions[0].MinSizeBytes = model.FSNTFS, 20*mib
	_, err := LayoutClone(s, model.Disk{LogicalSectorSize: 512, TotalSectors: 100 * 2048}, false)
	var small *TooSmallError
	if !errors.As(err, &small) || small.Shrink.ID == "" || small.MissingBytes < 51*mib || small.MissingBytes > 54*mib {
		t.Fatalf("%v %+v", err, small)
	}
}

// scratched fails to read some sectors.
type scratched struct {
	io.ReaderAt
	bad map[int64]bool
	all bool
}

func (s scratched) ReadAt(p []byte, off int64) (int, error) {
	for at := off; at < off+int64(len(p)); at += 512 {
		if s.all || s.bad[at/512] {
			return 0, errors.New("bad sector")
		}
	}
	return s.ReaderAt.ReadAt(p, off)
}

func TestCopyFromDamagedDisk(t *testing.T) {
	t.Parallel()
	data := make([]byte, 40*mib)
	rand.New(rand.NewSource(3)).Read(data)
	item := func(r io.ReaderAt) []CopyItem {
		return []CopyItem{{Name: "x", Src: r, Ranges: []Range{{0, uint64(len(data))}}}}
	}
	dst := newImage(t, 40*mib)
	quiet := func(_, _ string, _, _ uint64) {}
	res, err := Copy(context.Background(), dst, item(scratched{ReaderAt: bytes.NewReader(data), bad: map[int64]bool{8: true, 70000: true}}), true, quiet)
	if err != nil || res.Unreadable != 8192 {
		t.Fatal(res, err)
	}
	got := make([]byte, len(data))
	if err := readFull(dst, got, 0); err != nil {
		t.Fatal(err)
	}
	clear(data[4096:8192])
	clear(data[70000*512 : 70000*512+4096])
	if !bytes.Equal(got, data) {
		t.Error("readable data differs")
	}
	if _, err := Copy(context.Background(), dst, item(scratched{ReaderAt: bytes.NewReader(data), all: true}), true, quiet); err == nil {
		t.Error("a disk that answers nothing was cloned")
	}
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := Copy(ctx, dst, item(bytes.NewReader(data)), true, func(_, _ string, _, _ uint64) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}

func TestUsedRanges(t *testing.T) {
	t.Parallel()
	const clusters, size = 1 << 16, 4096 // 256 MiB
	r := rand.New(rand.NewSource(4))
	for range 50 {
		bitmap := make([]byte, clusters/8)
		for range r.Intn(20) {
			c := r.Intn(clusters)
			for n := r.Intn(3000); n > 0 && c < clusters; n-- {
				bitmap[c/8] |= 1 << (c % 8)
				c++
			}
		}
		length := uint64(clusters*size + 512)
		ranges := UsedRanges(bitmap, clusters, size, length)
		covered := func(off uint64) bool {
			for _, x := range ranges {
				if off >= x.Off && off < x.Off+x.Len {
					return true
				}
			}
			return false
		}
		for c := range uint64(clusters) {
			if bitmap[c/8]&(1<<(c%8)) != 0 && !(covered(c*size) && covered(c*size+size-1)) {
				t.Fatalf("cluster %d left out of %v", c, ranges)
			}
		}
		if !covered(0) || !covered(length-1) {
			t.Fatal("borders left out")
		}
		for i := 1; i < len(ranges); i++ {
			if ranges[i].Off < ranges[i-1].Off+ranges[i-1].Len || ranges[i].Off%512 != 0 {
				t.Fatal(ranges)
			}
		}
	}
}
