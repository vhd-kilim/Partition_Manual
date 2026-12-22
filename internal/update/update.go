// Package update finds and downloads newer releases of the program.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Release is a version that can be installed.
type Release struct {
	Version string `json:"version"`
	Page    string `json:"page"`
	Notes   string `json:"notes"`
	setup   string
	sums    string
}

// Source is where releases come from.
type Source struct {
	API    string
	Client *http.Client
}

// Default asks GitHub. Nothing about the computer or the person is sent.
var Default = Source{
	API:    "https://api.github.com/repos/vhd-kilim/Partition_Manual/releases?per_page=15",
	Client: &http.Client{Timeout: 30 * time.Minute},
}

func (s Source) get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "PartitionManual")
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("resposta %d de %s", resp.StatusCode, req.URL.Host)
	}
	return resp, nil
}

// Check returns the newest release above current, or nil. Test versions are only offered to
// people already using one.
func (s Source) Check(ctx context.Context, current string) (*Release, error) {
	resp, err := s.get(ctx, s.API)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var list []struct {
		Tag        string `json:"tag_name"`
		Page       string `json:"html_url"`
		Body       string `json:"body"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&list); err != nil {
		return nil, err
	}
	var best *Release
	for _, r := range list {
		v := strings.TrimPrefix(r.Tag, "v")
		if r.Draft || (r.Prerelease && !strings.Contains(current, "-")) || Compare(v, current) <= 0 || (best != nil && Compare(v, best.Version) <= 0) {
			continue
		}
		rel := &Release{Version: v, Page: r.Page, Notes: r.Body}
		for _, a := range r.Assets {
			switch {
			case strings.HasPrefix(a.Name, "PartitionManual-Setup-") && strings.HasSuffix(a.Name, ".exe"):
				rel.setup = a.URL
			case a.Name == "SHA256SUMS.txt":
				rel.sums = a.URL
			}
		}
		if rel.setup != "" && rel.sums != "" {
			best = rel
		}
	}
	return best, nil
}

// Download saves the installer of r in dir and returns its path once its checksum matches.
func (s Source) Download(ctx context.Context, r *Release, dir string, progress func(done, total uint64)) (string, error) {
	resp, err := s.get(ctx, r.sums)
	if err != nil {
		return "", err
	}
	sums, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if err != nil {
		return "", err
	}
	name := r.setup[strings.LastIndex(r.setup, "/")+1:]
	want := ""
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			want = strings.ToLower(f[0])
		}
	}
	if len(want) != 64 {
		return "", errors.New("a versão nova não traz o código de verificação do instalador")
	}

	resp, err = s.get(ctx, r.setup)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	path := filepath.Join(dir, "PartitionManual-Setup.exe")
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	total := uint64(max(resp.ContentLength, 0))
	var done uint64
	buf := make([]byte, 256<<10)
	for err == nil {
		var n int
		n, err = resp.Body.Read(buf)
		if n > 0 {
			hash.Write(buf[:n])
			if _, werr := out.Write(buf[:n]); werr != nil {
				err = werr
				break
			}
			done += uint64(n)
			progress(done, total)
		}
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	err = errors.Join(err, out.Close())
	if err == nil && hex.EncodeToString(hash.Sum(nil)) != want {
		err = errors.New("o instalador baixado veio corrompido e foi descartado; tente de novo")
	}
	if err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// Compare orders versions such as 1.4.0-beta.2: a test version comes before its final one.
func Compare(a, b string) int {
	an, ap, aPre := strings.Cut(a, "-")
	bn, bp, bPre := strings.Cut(b, "-")
	if c := compareDotted(an, bn); c != 0 {
		return c
	}
	switch {
	case aPre && !bPre:
		return -1
	case !aPre && bPre:
		return 1
	}
	return compareDotted(ap, bp)
}

func compareDotted(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(as), len(bs)) {
		var x, y string
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		xn, xe := strconv.Atoi(x)
		yn, ye := strconv.Atoi(y)
		if xe == nil && ye == nil {
			if xn != yn {
				return map[bool]int{true: -1, false: 1}[xn < yn]
			}
		} else if c := strings.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}
