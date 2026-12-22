package ntfsmove

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Owner identifies a stream of a file.
type Owner struct {
	Record uint64
	Seq    uint16
	Type   uint32
	Name   string
}

// Volume is the mounted NTFS volume being emptied. Bitmap and Open may be called concurrently.
type Volume interface {
	// RecordCount returns how many records the MFT holds.
	RecordCount() (uint64, error)
	// ReadRecord returns the in-use record with the highest number not above n.
	ReadRecord(n uint64) (number uint64, raw []byte, err error)
	// Bitmap returns one bit per cluster of the volume, set when in use.
	Bitmap() ([]byte, error)
	// Open opens a stream for relocation. path is relative to the volume root.
	Open(o Owner, path string) (File, error)
}

// File is an open stream.
type File interface {
	Extents() ([]Extent, error)
	Move(vcn, lcn, count int64) error
	Close() error
}

// Item is a stream that has clusters at or beyond the wanted limit.
type Item struct {
	Owner    Owner
	Path     string
	Clusters int64
	Err      error
}

// BlockedError reports the streams that could not be taken out of the way.
type BlockedError struct {
	Items []Item
}

func (e *BlockedError) Error() string {
	const show = 5
	var parts []string
	for i, it := range e.Items {
		if i == show {
			parts = append(parts, fmt.Sprintf("e mais %d", len(e.Items)-show))
			break
		}
		s := it.Path
		if it.Err != nil {
			s += " (" + it.Err.Error() + ")"
		}
		parts = append(parts, s)
	}
	return "arquivos que não puderam ser movidos do final da partição: " + strings.Join(parts, "; ")
}

const (
	maxPasses  = 12
	maxStuck   = 4     // passes in a row without moving anything
	moveChunk  = 16384 // clusters per driver call: 64 MiB with 4 KiB clusters
	maxRetries = 8
	workers    = 4
)

// passDelay outlasts, over maxStuck passes, the few seconds NTFS needs to really release
// clusters that were just freed (until then moving anything into them is refused).
var passDelay = 2 * time.Second

// Scan lists every stream that owns clusters at or beyond limit.
func Scan(ctx context.Context, vol Volume, limit int64) ([]Item, error) {
	count, err := vol.RecordCount()
	if err != nil {
		return nil, err
	}
	clusters := map[Owner]int64{}
	for next := int64(count) - 1; next >= 0; {
		if next%4096 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		number, raw, err := vol.ReadRecord(uint64(next))
		if err != nil {
			return nil, fmt.Errorf("falha ao ler o registro %d da MFT: %w", next, err)
		}
		if number > uint64(next) {
			return nil, fmt.Errorf("leitura inesperada da MFT (pedido %d, recebido %d)", next, number)
		}
		next = int64(number) - 1
		rec, err := ParseRecord(raw, number)
		if err != nil {
			return nil, fmt.Errorf("registro %d da MFT: %w", number, err)
		}
		if !rec.InUse {
			continue
		}
		for _, s := range rec.Streams {
			if n := clustersBeyond(s.Extents, limit); n > 0 {
				clusters[Owner{rec.Base, rec.BaseSeq, s.Type, s.Name}] += n
			}
		}
	}
	items := make([]Item, 0, len(clusters))
	for o, n := range clusters {
		items = append(items, Item{Owner: o, Path: buildPath(vol, o.Record), Clusters: n})
	}
	// Biggest first: they get the large free runs before those are split up.
	sort.Slice(items, func(i, j int) bool {
		if items[i].Clusters != items[j].Clusters {
			return items[i].Clusters > items[j].Clusters
		}
		return items[i].Path < items[j].Path
	})
	return items, nil
}

func clustersBeyond(extents []Extent, limit int64) int64 {
	var n int64
	for _, e := range extents {
		if end := e.LCN + e.Count; end > limit {
			n += end - max(e.LCN, limit)
		}
	}
	return n
}

func buildPath(vol Volume, record uint64) string {
	path := ""
	for depth := 0; record != RecordRoot && depth < 256; depth++ {
		number, raw, err := vol.ReadRecord(record)
		if err != nil || number != record {
			return "?" + path
		}
		rec, err := ParseRecord(raw, number)
		if err != nil || rec.Name == "" {
			return fmt.Sprintf(`\registro %d%s`, record, path)
		}
		path = `\` + rec.Name + path
		record = rec.Parent
	}
	if path == "" {
		return `\`
	}
	return path
}

// Relocate moves everything stored at or beyond limit to free clusters below it.
// progress receives the clusters moved so far and the estimated total.
func Relocate(ctx context.Context, vol Volume, limit int64, progress func(done, total int64)) error {
	var done int64
	stuck := 0
	for pass := 0; ; pass++ {
		items, err := Scan(ctx, vol, limit)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			return nil
		}
		bitmap, err := vol.Bitmap()
		if err != nil {
			return err
		}
		space := newFreeSpace(bitmap, limit)
		var left int64
		for _, it := range items {
			left += it.Clusters
		}
		total := done + left

		before := done
		failed := moveAll(ctx, vol, space, items, limit, func(n int64) {
			done += n
			if progress != nil {
				progress(done, max(total, done))
			}
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Files in use may change between looking and moving, so failures get other chances.
		if done == before {
			stuck++
		} else {
			stuck = 0
		}
		if len(failed) > 0 && (stuck >= maxStuck || pass+1 >= maxPasses) {
			for _, it := range failed {
				if errors.Is(it.Err, errNoSpace) {
					return errNoSpace
				}
			}
			return &BlockedError{Items: failed}
		}
		if len(failed) == 0 && pass+1 >= maxPasses {
			return &BlockedError{Items: items}
		}
		if len(failed) > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(passDelay):
			}
		}
	}
}

var errNoSpace = errors.New("não há espaço livre suficiente dentro do novo tamanho para guardar os arquivos do final da partição")

// moveAll relocates items with a few workers, which matters on volumes full of small files.
// moved is never called concurrently.
func moveAll(ctx context.Context, vol Volume, space *freeSpace, items []Item, limit int64, moved func(int64)) (failed []Item) {
	var mu sync.Mutex
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(items) {
					return
				}
				it := items[i]
				it.Err = moveItem(ctx, vol, space, it, limit, func(n int64) {
					mu.Lock()
					defer mu.Unlock()
					moved(n)
				})
				if it.Err != nil {
					mu.Lock()
					failed = append(failed, it)
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return failed
}

func moveItem(ctx context.Context, vol Volume, space *freeSpace, it Item, limit int64, moved func(int64)) error {
	f, err := vol.Open(it.Owner, it.Path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	extents, err := f.Extents()
	if err != nil {
		return err
	}
	var refused []freeRun // destinations that failed although they look free
	settle := func(err error) error {
		if err != nil {
			// The stream is what cannot move: others may still use these.
			for _, r := range refused {
				space.add(r)
			}
		}
		return err
	}
	retries := 0
	for _, e := range extents {
		if skip := limit - e.LCN; skip > 0 {
			if skip >= e.Count {
				continue
			}
			e = Extent{e.VCN + skip, limit, e.Count - skip}
		}
		for e.Count > 0 {
			run, ok := space.take(e.Count)
			if !ok {
				return settle(errNoSpace)
			}
			for run.count > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				n := min(run.count, moveChunk)
				if err := f.Move(e.VCN, run.start, n); err != nil {
					// Someone may have taken the destination first; if so, use what is left of it.
					if !returnUnused(vol, space, run, limit) {
						refused = append(refused, run)
					}
					if retries++; retries > maxRetries {
						return settle(err)
					}
					break
				}
				moved(n)
				run.start, run.count = run.start+n, run.count-n
				e.VCN, e.Count = e.VCN+n, e.Count-n
			}
		}
	}
	return nil
}

// returnUnused reports whether part of run was taken by someone else, giving back the rest.
func returnUnused(vol Volume, space *freeSpace, run freeRun, limit int64) (taken bool) {
	bitmap, err := vol.Bitmap()
	if err != nil {
		return false
	}
	start := run.start
	var free []freeRun
	for c := run.start; c < min(run.start+run.count, limit, int64(len(bitmap))*8); c++ {
		if bitmapUsed(bitmap, c) {
			taken = true
			free = append(free, freeRun{start, c - start})
			start = c + 1
		}
	}
	if !taken {
		return false
	}
	for _, r := range append(free, freeRun{start, run.start + run.count - start}) {
		space.add(r)
	}
	return true
}

// FixedEnd returns the first cluster after the metadata the driver cannot relocate.
func FixedEnd(vol Volume) (int64, error) {
	var end int64
	for _, n := range []uint64{RecordMFT, RecordMFTMirr, RecordLogFile, RecordBitmap, RecordBoot} {
		number, raw, err := vol.ReadRecord(n)
		if err != nil {
			return 0, err
		}
		if number != n {
			return 0, errBadRecord
		}
		rec, err := ParseRecord(raw, n)
		if err != nil {
			return 0, err
		}
		for _, s := range rec.Streams {
			for i, e := range s.Extents {
				if n == RecordMFT && (s.Type != AttrData || i > 0) {
					continue
				}
				count := e.Count
				if n == RecordMFT {
					count = min(count, 16) // its first 16 records; the rest moves
				}
				end = max(end, e.LCN+count)
			}
		}
	}
	return end, nil
}
