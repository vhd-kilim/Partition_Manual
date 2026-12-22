package ntfsmove

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"
)

func init() { passDelay = 0 }

type fakeFile struct {
	name    string
	parent  uint64
	stream  string
	typ     uint32
	extents []Extent
	pinned  bool
	split   bool // keep the second half of the runs in an extension record
}

// fakeVolume keeps a volume in memory and produces real MFT records for it.
type fakeVolume struct {
	mu      sync.Mutex
	files   map[uint64]*fakeFile
	bitmap  []byte
	data    []uint32 // content of each cluster
	records uint64
	passes  int
	refuse  map[int64]int // cluster -> passes until it is accepted as destination
	onMove  func(v *fakeVolume, lcn, count int64)
}

func newFakeVolume(clusters int) *fakeVolume {
	v := &fakeVolume{files: map[uint64]*fakeFile{}, bitmap: make([]byte, (clusters+7)/8), data: make([]uint32, clusters), records: 2000}
	v.files[RecordRoot] = &fakeFile{name: ".", parent: RecordRoot, typ: AttrIndexAllocation, stream: "$I30"}
	v.files[RecordMFT] = &fakeFile{name: "$MFT", parent: RecordRoot, typ: AttrData}
	return v
}

func (v *fakeVolume) set(c int64, used bool) {
	if used {
		v.bitmap[c/8] |= 1 << (c % 8)
	} else {
		v.bitmap[c/8] &^= 1 << (c % 8)
	}
}

func (v *fakeVolume) add(rec uint64, f *fakeFile) {
	for _, e := range f.extents {
		for i := int64(0); i < e.Count; i++ {
			if bitmapUsed(v.bitmap, e.LCN+i) {
				panic("cluster used twice")
			}
			v.set(e.LCN+i, true)
			v.data[e.LCN+i] = uint32(rec)<<16 | uint32(e.VCN+i)
		}
	}
	v.files[rec] = f
}

func (v *fakeVolume) check(t *testing.T, limit int64) {
	t.Helper()
	used := 0
	for rec, f := range v.files {
		for _, e := range f.extents {
			for i := int64(0); i < e.Count; i++ {
				used++
				if e.LCN+i >= limit && !f.pinned {
					t.Fatalf("%s still at cluster %d (limit %d)", f.name, e.LCN+i, limit)
				}
				if got, want := v.data[e.LCN+i], uint32(rec)<<16|uint32(e.VCN+i); got != want {
					t.Fatalf("%s vcn %d has the wrong content", f.name, e.VCN+i)
				}
			}
		}
	}
	marked := 0
	for c := range v.data {
		if bitmapUsed(v.bitmap, int64(c)) {
			marked++
		}
	}
	if marked != used {
		t.Fatalf("bitmap has %d clusters in use, files own %d", marked, used)
	}
}

func encodeRuns(extents []Extent, vcn int64) []byte {
	var b []byte
	put := func(n int64, size int) {
		for i := 0; i < size; i++ {
			b = append(b, byte(n>>(8*i)))
		}
	}
	prev := int64(0)
	for _, e := range extents {
		if hole := e.VCN - vcn; hole > 0 {
			b = append(b, 0x04)
			put(hole, 4)
		}
		b = append(b, 0x44)
		put(e.Count, 4)
		put(e.LCN-prev, 4)
		prev, vcn = e.LCN, e.VCN+e.Count
	}
	return append(b, 0)
}

func u16s(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

func buildRecord(num, base uint64, f *fakeFile, extents []Extent, withName bool) []byte {
	le := binary.LittleEndian
	buf := make([]byte, 65536)
	copy(buf, "FILE")
	le.PutUint16(buf[4:], 48)
	le.PutUint16(buf[6:], 3)
	le.PutUint16(buf[16:], 7)
	le.PutUint16(buf[20:], 56)
	le.PutUint16(buf[22:], 1)
	if base != num {
		le.PutUint64(buf[32:], base|7<<48)
	}
	off := 56
	if withName {
		name := u16s(f.name)
		val := make([]byte, 66+len(name))
		le.PutUint64(val, f.parent|7<<48)
		val[64], val[65] = byte(len(name)/2), 1
		copy(val[66:], name)
		size := (24 + len(val) + 7) &^ 7
		le.PutUint32(buf[off:], attrFileName)
		le.PutUint32(buf[off+4:], uint32(size))
		le.PutUint32(buf[off+16:], uint32(len(val)))
		le.PutUint16(buf[off+20:], 24)
		copy(buf[off+24:], val)
		off += size
	}
	if len(extents) > 0 {
		vcn := int64(0)
		if !withName {
			vcn = extents[0].VCN
		}
		runs, name := encodeRuns(extents, vcn), u16s(f.stream)
		size := (64 + len(name) + len(runs) + 7) &^ 7
		le.PutUint32(buf[off:], f.typ)
		le.PutUint32(buf[off+4:], uint32(size))
		buf[off+8], buf[off+9] = 1, byte(len(name)/2)
		le.PutUint16(buf[off+10:], 64)
		le.PutUint64(buf[off+16:], uint64(vcn))
		le.PutUint16(buf[off+32:], uint16(64+len(name)))
		copy(buf[off+64:], name)
		copy(buf[off+64+len(name):], runs)
		off += size
	}
	le.PutUint32(buf[off:], attrEnd)
	le.PutUint32(buf[24:], uint32(off+8))
	// On-disk form: the end of each sector holds the check value.
	le.PutUint16(buf[48:], 0xBEEF)
	for i := 1; i <= 2; i++ {
		copy(buf[48+i*2:50+i*2], buf[i*512-2:i*512])
		le.PutUint16(buf[i*512-2:], 0xBEEF)
	}
	return buf
}

func (v *fakeVolume) RecordCount() (uint64, error) {
	v.passes++
	return v.records, nil
}
func (v *fakeVolume) Bitmap() ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]byte(nil), v.bitmap...), nil
}

func (v *fakeVolume) ReadRecord(n uint64) (uint64, []byte, error) {
	for ; ; n-- {
		if f := v.files[n]; f != nil {
			if f.split {
				return n, buildRecord(n, n, f, f.extents[:len(f.extents)/2], true), nil
			}
			return n, buildRecord(n, n, f, f.extents, true), nil
		}
		if f := v.files[n-1000]; n > 1000 && f != nil && f.split {
			return n, buildRecord(n, n-1000, f, f.extents[len(f.extents)/2:], false), nil
		}
		if n == 0 {
			return 0, make([]byte, 0), errors.New("no records")
		}
	}
}

type fakeHandle struct {
	v   *fakeVolume
	f   *fakeFile
	rec uint64
}

func (v *fakeVolume) Open(o Owner, path string) (File, error) {
	f := v.files[o.Record]
	if f == nil || o.Seq != 7 || f.typ != o.Type || f.stream != o.Name {
		return nil, fmt.Errorf("bad owner %+v", o)
	}
	if !strings.HasSuffix(path, f.name) {
		return nil, fmt.Errorf("bad path %q for %q", path, f.name)
	}
	return &fakeHandle{v, f, o.Record}, nil
}

func (h *fakeHandle) Close() error               { return nil }
func (h *fakeHandle) Extents() ([]Extent, error) { return append([]Extent(nil), h.f.extents...), nil }

func (h *fakeHandle) Move(vcn, lcn, count int64) error {
	h.v.mu.Lock()
	defer h.v.mu.Unlock()
	if h.f.pinned {
		return errors.New("pinned")
	}
	if h.v.onMove != nil {
		h.v.onMove(h.v, lcn, count)
	}
	for c := lcn; c < lcn+count; c++ {
		if bitmapUsed(h.v.bitmap, c) {
			return errors.New("destination in use")
		}
	}
	for c := lcn; c < lcn+count; c++ {
		if h.v.passes <= h.v.refuse[c] {
			return errors.New("access denied")
		}
	}
	var out []Extent
	left := count
	for _, e := range h.f.extents {
		for i := int64(0); i < e.Count; i++ {
			from, at := e.VCN+i, e.LCN+i
			if from >= vcn && from < vcn+count {
				to := lcn + from - vcn
				h.v.data[to] = h.v.data[at]
				h.v.data[at] = 0
				h.v.set(at, false)
				h.v.set(to, true)
				at = to
				left--
			}
			if k := len(out) - 1; k >= 0 && out[k].VCN+out[k].Count == from && out[k].LCN+out[k].Count == at {
				out[k].Count++
			} else {
				out = append(out, Extent{from, at, 1})
			}
		}
	}
	if left != 0 {
		return errors.New("range not allocated")
	}
	h.f.extents = out
	return nil
}

func randomVolume(r *rand.Rand, clusters, files int) *fakeVolume {
	v := newFakeVolume(clusters)
	v.add(30, &fakeFile{name: "dir", parent: RecordRoot, typ: AttrIndexAllocation, stream: "$I30",
		extents: []Extent{{0, int64(clusters) - 3, 2}}})
	for i := 0; i < files; i++ {
		f := &fakeFile{name: fmt.Sprintf("file%d.bin", i), parent: 30, typ: AttrData, split: i%5 == 0}
		if i%7 == 0 {
			f.stream = "extra"
		}
		var vcn int64
		for n := 1 + r.Intn(6); n > 0; n-- {
			count := int64(1 + r.Intn(40))
			lcn := int64(r.Intn(clusters - int(count)))
			free := true
			for c := lcn; c < lcn+count; c++ {
				free = free && !bitmapUsed(v.bitmap, c)
			}
			for _, e := range f.extents {
				free = free && (lcn+count <= e.LCN || lcn >= e.LCN+e.Count)
			}
			if free {
				f.extents = append(f.extents, Extent{vcn, lcn, count})
				vcn += count
			}
			vcn += int64(r.Intn(2) * 16) // sometimes a hole
		}
		f.split = f.split && len(f.extents) > 1
		v.add(uint64(100+i), f)
	}
	return v
}

func (v *fakeVolume) used() int64 {
	var n int64
	for _, f := range v.files {
		for _, e := range f.extents {
			n += e.Count
		}
	}
	return n
}

func TestRelocateRandomVolumes(t *testing.T) {
	for seed := int64(0); seed < 60; seed++ {
		r := rand.New(rand.NewSource(seed))
		v := randomVolume(r, 8000, 80)
		// Down to the exact number of used clusters: no slack at all.
		limit := v.used() + int64(r.Intn(3))*200
		var last int64
		err := Relocate(context.Background(), v, limit, func(done, total int64) {
			if done < last || done > total {
				t.Fatalf("progress went from %d to %d of %d", last, done, total)
			}
			last = done
		})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		v.check(t, limit)
	}
}

func TestRelocateSurvivesOthersTakingSpace(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	v := randomVolume(r, 8000, 60)
	limit := v.used() + 800
	thief := &fakeFile{name: "log", parent: RecordRoot, typ: AttrData}
	v.files[900] = thief
	moves := 0
	v.onMove = func(v *fakeVolume, lcn, count int64) {
		if moves++; moves%10 == 0 && len(thief.extents) < 40 {
			vcn := int64(len(thief.extents))
			thief.extents = append(thief.extents, Extent{vcn, lcn, 1})
			v.set(lcn, true)
			v.data[lcn] = 900<<16 | uint32(vcn)
		}
	}
	if err := Relocate(context.Background(), v, limit, nil); err != nil {
		t.Fatal(err)
	}
	v.check(t, limit)
}

func TestRelocateReportsWhatIsStuck(t *testing.T) {
	v := randomVolume(rand.New(rand.NewSource(2)), 8000, 40)
	limit := v.used() + 500
	v.files[901] = &fakeFile{name: "pagefile.sys", parent: RecordRoot, typ: AttrData, pinned: true}
	for c := int64(7000); ; c++ {
		if !bitmapUsed(v.bitmap, c) {
			f := v.files[901]
			f.extents = []Extent{{0, c, 1}}
			v.add(901, f)
			break
		}
	}
	err := Relocate(context.Background(), v, limit, nil)
	var blocked *BlockedError
	if !errors.As(err, &blocked) || len(blocked.Items) != 1 || blocked.Items[0].Path != `\pagefile.sys` {
		t.Fatalf("got %v", err)
	}
	v.check(t, limit) // everything else left the area anyway
}

func TestRelocateNoSpaceAndCancel(t *testing.T) {
	v := randomVolume(rand.New(rand.NewSource(3)), 8000, 80)
	if err := Relocate(context.Background(), v, v.used()-1, nil); !errors.Is(err, errNoSpace) {
		t.Fatalf("got %v", err)
	}
	v.check(t, 8000)

	v = randomVolume(rand.New(rand.NewSource(4)), 8000, 80)
	ctx, cancel := context.WithCancel(context.Background())
	v.onMove = func(*fakeVolume, int64, int64) { cancel() }
	if err := Relocate(ctx, v, v.used(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	v.check(t, 8000)
}

func TestParseRecordRejectsGarbage(t *testing.T) {
	good := buildRecord(100, 100, &fakeFile{name: "a", parent: 5, typ: AttrData}, []Extent{{0, 10, 5}}, true)[:4096]
	if _, err := ParseRecord(good, 100); err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(5))
	for i := 0; i < 50000; i++ {
		b := append([]byte(nil), good...)
		for n := 1 + r.Intn(4); n > 0; n-- {
			b[4+r.Intn(200)] = byte(r.Intn(256))
		}
		_, _ = ParseRecord(b[:r.Intn(len(b))], 100) // must not panic
		_, _ = ParseRecord(b, 100)
	}
}

// NTFS refuses destinations freed moments ago even though the bitmap shows them as free.
func TestRelocateRecentlyFreedDestinations(t *testing.T) {
	v := randomVolume(rand.New(rand.NewSource(6)), 8000, 80)
	limit := v.used() + 100
	v.refuse = map[int64]int{}
	for c := int64(0); c < limit; c += 3 {
		v.refuse[c] = 3
	}
	if err := Relocate(context.Background(), v, limit, nil); err != nil {
		t.Fatal(err)
	}
	v.check(t, limit)
}
