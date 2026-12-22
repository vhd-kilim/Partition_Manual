package ntfsmove

import (
	"math/bits"
	"sync"
)

type freeRun struct {
	start, count int64
}

// freeSpace hands out free cluster runs. Runs are grouped by size (powers of two) so that
// finding one stays cheap even on badly fragmented volumes.
type freeSpace struct {
	mu      sync.Mutex
	buckets [64][]freeRun
}

// newFreeSpace lists the free runs of bitmap (bit set = in use) below limit.
func newFreeSpace(bitmap []byte, limit int64) *freeSpace {
	if n := int64(len(bitmap)) * 8; limit > n {
		limit = n
	}
	f := &freeSpace{}
	start := int64(-1)
	for c := int64(0); c < limit; {
		if c%8 == 0 && limit-c >= 8 {
			switch b := bitmap[c/8]; {
			case b == 0xFF && start < 0, b == 0 && start >= 0:
				c += 8
				continue
			}
		}
		used := bitmapUsed(bitmap, c)
		if used && start >= 0 {
			f.add(freeRun{start, c - start})
			start = -1
		} else if !used && start < 0 {
			start = c
		}
		c++
	}
	if start >= 0 {
		f.add(freeRun{start, limit - start})
	}
	return f
}

func bitmapUsed(bitmap []byte, c int64) bool {
	return bitmap[c/8]&(1<<(c%8)) != 0
}

func (f *freeSpace) add(r freeRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.put(r)
}

func (f *freeSpace) put(r freeRun) {
	if r.count > 0 {
		b := bits.Len64(uint64(r.count)) - 1
		f.buckets[b] = append(f.buckets[b], r)
	}
}

// take returns up to want contiguous free clusters, whole whenever some run is big enough.
func (f *freeSpace) take(want int64) (freeRun, bool) {
	if want <= 0 {
		return freeRun{}, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fits := bits.Len64(uint64(want - 1)) // every run in this bucket or above holds want clusters
	pick := -1
	for b := fits; b < len(f.buckets); b++ {
		if len(f.buckets[b]) > 0 {
			pick = b
			break
		}
	}
	for b := min(fits, len(f.buckets)) - 1; pick < 0 && b >= 0; b-- {
		if len(f.buckets[b]) > 0 {
			pick = b
		}
	}
	if pick < 0 {
		return freeRun{}, false
	}
	list := f.buckets[pick]
	r := list[len(list)-1]
	f.buckets[pick] = list[:len(list)-1]
	if r.count > want {
		f.put(freeRun{r.start + want, r.count - want})
		r.count = want
	}
	return r, true
}
