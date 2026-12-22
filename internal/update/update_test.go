package update

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestCompare(t *testing.T) {
	order := []string{"1.2.2", "1.3.0-beta.1", "1.3.0-beta.2", "1.3.0-beta.10", "1.3.0", "1.3.1", "1.10.0"}
	for i, a := range order {
		for j, b := range order {
			if got := Compare(a, b); (got < 0) != (i < j) || (got == 0) != (i == j) {
				t.Errorf("Compare(%s, %s) = %d", a, b, got)
			}
		}
	}
}

func TestCheckAndDownload(t *testing.T) {
	setup := []byte("installer")
	sum := fmt.Sprintf("%x", sha256.Sum256(setup))
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asset := func(tag string) string {
			return fmt.Sprintf(`[{"name":"PartitionManual-Setup-%s.exe","browser_download_url":"%s/PartitionManual-Setup-%s.exe"},{"name":"SHA256SUMS.txt","browser_download_url":"%s/sums"}]`, tag, srv.URL, tag, srv.URL)
		}
		switch r.URL.Path {
		case "/api":
			fmt.Fprintf(w, `[{"tag_name":"v2.0.0-beta.1","prerelease":true,"assets":%s},{"tag_name":"v1.9.0","assets":%s},{"tag_name":"v3.0.0","assets":[]}]`, asset("v2.0.0-beta.1"), asset("v1.9.0"))
		case "/sums":
			fmt.Fprintf(w, "%s  PartitionManual-Setup-v1.9.0.exe\n%064d  PartitionManual-Setup-v2.0.0-beta.1.exe\n", sum, 0)
		default:
			_, _ = w.Write(setup)
		}
	}))
	defer srv.Close()
	s := Source{API: srv.URL + "/api", Client: srv.Client()}
	ctx := context.Background()
	quiet := func(_, _ uint64) {}

	r, err := s.Check(ctx, "1.4.0")
	if err != nil || r == nil || r.Version != "1.9.0" {
		t.Fatal(r, err)
	}
	path, err := s.Download(ctx, r, t.TempDir(), quiet)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != string(setup) {
		t.Error("wrong file")
	}
	if r, err = s.Check(ctx, "1.4.0-beta.1"); err != nil || r == nil || r.Version != "2.0.0-beta.1" {
		t.Fatal(r, err)
	}
	dir := t.TempDir()
	if _, err := s.Download(ctx, r, dir, quiet); err == nil {
		t.Error("wrong checksum accepted")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Error("corrupted installer left behind")
	}
	if r, err := s.Check(ctx, "3.0.0"); err != nil || r != nil {
		t.Error(r, err)
	}
}
