// Package usage measures what takes up space in a volume.
package usage

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	filesPerDir = 40
	topFiles    = 100
	workers     = 8
)

// File is a file and its size.
type File struct {
	Path string `json:"path"`
	Size uint64 `json:"size"`
}

// dir is a folder with everything below it already added up.
type dir struct {
	name    string
	size    uint64
	files   uint64
	denied  bool
	parent  *dir
	subdirs []*dir
	largest []File // names only, largest first
	rest    uint64 // size of the files not in largest
}

// Tree is the result of a scan.
type Tree struct {
	Root   string
	root   *dir
	top    []File
	Denied uint64 // folders that could not be opened
}

// Item is one line of a folder listing.
type Item struct {
	Name  string `json:"name"`
	Size  uint64 `json:"size"`
	Files uint64 `json:"files"`
	IsDir bool   `json:"is_dir"`
}

// Listing is what a folder contains, largest first.
type Listing struct {
	Path  string `json:"path"`
	Size  uint64 `json:"size"`
	Files uint64 `json:"files"`
	Items []Item `json:"items"`
}

type scanner struct {
	ctx     context.Context
	mu      sync.Mutex
	cond    *sync.Cond
	queue   []*dir
	active  int
	bytes   atomic.Uint64
	files   atomic.Uint64
	denied  atomic.Uint64
	topMu   sync.Mutex
	top     []File
	topLeft atomic.Uint64 // smallest size worth keeping in top
}

// Scan walks root without following links into other places.
func Scan(ctx context.Context, root string, progress func(bytes, files uint64)) (*Tree, error) {
	if _, err := os.ReadDir(root); err != nil {
		return nil, err
	}
	s := &scanner{ctx: ctx}
	s.cond = sync.NewCond(&s.mu)
	r := &dir{name: root}
	s.queue = []*dir{r}

	stop := make(chan struct{})
	var ticker sync.WaitGroup
	ticker.Add(1)
	go func() {
		defer ticker.Done()
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				progress(s.bytes.Load(), s.files.Load())
			case <-stop:
				return
			}
		}
	}()
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() { defer wg.Done(); s.work() }()
	}
	wg.Wait()
	close(stop)
	ticker.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	addUp(r)
	sort.Slice(s.top, func(i, j int) bool { return s.top[i].Size > s.top[j].Size })
	return &Tree{Root: root, root: r, top: s.top[:min(len(s.top), topFiles)], Denied: s.denied.Load()}, nil
}

func (s *scanner) work() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		for len(s.queue) == 0 && s.active > 0 {
			s.cond.Wait()
		}
		if len(s.queue) == 0 || s.ctx.Err() != nil {
			s.cond.Broadcast()
			return
		}
		d := s.queue[len(s.queue)-1]
		s.queue = s.queue[:len(s.queue)-1]
		s.active++
		s.mu.Unlock()
		s.read(d)
		s.mu.Lock()
		s.active--
		s.queue = append(s.queue, d.subdirs...)
		s.cond.Broadcast()
	}
}

func (d *dir) path() string {
	var names []string
	for ; d.parent != nil; d = d.parent {
		names = append(names, d.name)
	}
	p := d.name
	for i := len(names) - 1; i >= 0; i-- {
		p = filepath.Join(p, names[i])
	}
	return p
}

func (s *scanner) read(d *dir) {
	path := d.path()
	entries, err := os.ReadDir(path)
	if err != nil {
		d.denied = true
		s.denied.Add(1)
	}
	for _, e := range entries {
		// Links, junctions and cloud placeholders of another place do not take space here.
		if e.Type()&(fs.ModeSymlink|fs.ModeDevice|fs.ModeNamedPipe|fs.ModeSocket) != 0 {
			continue
		}
		if e.IsDir() {
			d.subdirs = append(d.subdirs, &dir{name: e.Name(), parent: d})
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		size := uint64(max(info.Size(), 0))
		d.files++
		d.size += size
		d.largest = append(d.largest, File{e.Name(), size})
		s.bytes.Add(size)
		if size > s.topLeft.Load() {
			s.keepTop(File{filepath.Join(path, e.Name()), size})
		}
	}
	s.files.Add(d.files)
	sort.Slice(d.largest, func(i, j int) bool { return d.largest[i].Size > d.largest[j].Size })
	if len(d.largest) > filesPerDir {
		for _, f := range d.largest[filesPerDir:] {
			d.rest += f.Size
		}
		d.largest = append([]File(nil), d.largest[:filesPerDir]...)
	}
}

func (s *scanner) keepTop(f File) {
	s.topMu.Lock()
	defer s.topMu.Unlock()
	s.top = append(s.top, f)
	if len(s.top) >= 4*topFiles {
		sort.Slice(s.top, func(i, j int) bool { return s.top[i].Size > s.top[j].Size })
		s.top = s.top[:topFiles]
		s.topLeft.Store(s.top[topFiles-1].Size)
	}
}

func addUp(d *dir) {
	for _, c := range d.subdirs {
		addUp(c)
		d.size += c.size
		d.files += c.files
	}
	sort.Slice(d.subdirs, func(i, j int) bool { return d.subdirs[i].size > d.subdirs[j].size })
}

// ErrNotFound is returned for folders outside the scanned tree.
var ErrNotFound = errors.New("pasta não encontrada")

// List returns the contents of the folder at the given names below the root.
func (t *Tree) List(names []string) (Listing, error) {
	d := t.root
next:
	for _, n := range names {
		for _, c := range d.subdirs {
			if c.name == n {
				d = c
				continue next
			}
		}
		return Listing{}, ErrNotFound
	}
	l := Listing{Path: d.path(), Size: d.size, Files: d.files, Items: []Item{}}
	for _, c := range d.subdirs {
		l.Items = append(l.Items, Item{Name: c.name, Size: c.size, Files: c.files, IsDir: true})
	}
	for _, f := range d.largest {
		l.Items = append(l.Items, Item{Name: f.Path, Size: f.Size, Files: 1})
	}
	sort.SliceStable(l.Items, func(i, j int) bool { return l.Items[i].Size > l.Items[j].Size })
	return l, nil
}

// Largest returns the largest files of the whole volume.
func (t *Tree) Largest() []File { return append([]File{}, t.top...) }

// Contains reports whether path is inside the scanned root.
func (t *Tree) Contains(path string) bool {
	rel, err := filepath.Rel(t.Root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
