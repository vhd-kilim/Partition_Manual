package usage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestScan(t *testing.T) {
	root := t.TempDir()
	mk := func(name string, size int) {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, make([]byte, size), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	mk("a/big.bin", 50000)
	mk("a/deep/er/x", 700)
	for i := range 600 {
		mk(fmt.Sprintf("many/%d", i), 10+i)
	}
	mk("small", 5)
	_ = os.Symlink(filepath.Join(root, "a"), filepath.Join(root, "link"))

	tree, err := Scan(context.Background(), root, func(_, _ uint64) {})
	if err != nil {
		t.Fatal(err)
	}
	many := uint64(600*10 + 599*600/2)
	l, err := tree.List(nil)
	if err != nil || l.Size != 50700+many+5 || l.Files != 603 || len(l.Items) != 3 {
		t.Fatalf("%+v %v", l, err)
	}
	if l.Items[0].Name != "many" || l.Items[0].Size != many || l.Items[1].Name != "a" || l.Items[2].Name != "small" {
		t.Errorf("%+v", l.Items)
	}
	if l, err := tree.List([]string{"a", "deep"}); err != nil || l.Size != 700 || l.Items[0].Name != "er" {
		t.Errorf("%+v %v", l, err)
	}
	if _, err := tree.List([]string{".."}); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	if top := tree.Largest(); len(top) != 100 || top[0].Path != filepath.Join(root, "a", "big.bin") || top[1].Size != 700 || top[99].Size != 609-97 {
		t.Errorf("%d %+v", len(top), top[:3])
	}
	if !tree.Contains(filepath.Join(root, "a")) || tree.Contains(filepath.Dir(root)) {
		t.Error("Contains")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Scan(ctx, root, func(_, _ uint64) {}); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}
