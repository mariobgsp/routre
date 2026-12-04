// Package update implements self-update from GitHub releases.
package update

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	Owner    = "mariobgsp"
	Repo     = "routre"
	baseHost = "https://github.com"
)

func newClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: tr, Timeout: 10 * time.Minute}
}
func newNoRedirectClient() *http.Client {
	c := newClient()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

type Release struct{ Tag, AssetURL, ChecksumURL string }

func assetName() string {
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("routre_%s_%s%s", runtime.GOOS, runtime.GOARCH, ext)
}

func Latest() (*Release, error) {
	asset := assetName()
	url := fmt.Sprintf("%s/%s/%s/releases/latest/download/%s", baseHost, Owner, Repo, asset)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "routre-update")
	resp, err := newNoRedirectClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("resolve latest release: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		return nil, fmt.Errorf("resolve latest release: unexpected status %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	tag := tagFromLocation(loc)
	if tag == "" {
		return nil, fmt.Errorf("could not determine latest tag from redirect %q", loc)
	}
	download := fmt.Sprintf("%s/%s/%s/releases/download/%s", baseHost, Owner, Repo, tag)
	return &Release{Tag: tag, AssetURL: download + "/" + asset, ChecksumURL: download + "/checksums.txt"}, nil
}

func tagFromLocation(loc string) string {
	for _, marker := range []string{"/releases/tag/", "/releases/download/"} {
		if i := strings.LastIndex(loc, marker); i >= 0 {
			tail := loc[i+len(marker):]
			if j := strings.IndexByte(tail, '/'); j >= 0 {
				tail = tail[:j]
			}
			return tail
		}
	}
	return ""
}
func (r *Release) checksumFor(asset string) (string, error) {
	resp, err := newClient().Get(r.ChecksumURL)
	if err != nil {
		return "", fmt.Errorf("fetch %s: %w", r.ChecksumURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch checksums: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(body), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == asset {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("no checksum for %s in checksums.txt", asset)
}

func (r *Release) Apply(currentPath string) error {
	if runtime.GOOS == "windows" {
		return fmt.Errorf("self-update on Windows is not supported yet — download the .zip from https://github.com/%s/%s/releases/latest", Owner, Repo)
	}
	want, err := r.checksumFor(assetName())
	if err != nil {
		return err
	}
	resp, err := newClient().Get(r.AssetURL)
	if err != nil {
		return fmt.Errorf("download %s: %w", r.AssetURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download: status %d", resp.StatusCode)
	}
	hash := sha256.New()
	src := io.TeeReader(io.LimitReader(resp.Body, 1<<30), hash)
	bin, err := extractBinary(src)
	if err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, src); err != nil {
		return fmt.Errorf("read download: %w", err)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != want {
		return fmt.Errorf("checksum mismatch: want %s got %s (binary left untouched)", want, got)
	}
	newBin := filepath.Join(filepath.Dir(currentPath), ".routre-new")
	if err := os.WriteFile(newBin, bin, 0o755); err != nil {
		return err
	}
	if err := os.Rename(newBin, currentPath); err != nil {
		os.Remove(newBin)
		return fmt.Errorf("install new binary: %w", err)
	}
	return nil
}
func extractBinary(r io.Reader) ([]byte, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("no routre entry in archive")
		}
		if err != nil {
			return nil, err
		}
		if name := filepath.Base(hdr.Name); name == "routre" || name == "routre.exe" {
			return io.ReadAll(io.LimitReader(tr, 1<<30))
		}
	}
}

func CompareVersions(cur, next string) int {
	c, n := parseVersion(cur), parseVersion(next)
	for i := 0; i < 3; i++ {
		if c[i] != n[i] {
			return cmp.Compare(c[i], n[i])
		}
	}
	return 0
}
func parseVersion(v string) (out [3]int) {
	for i, part := range strings.SplitN(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".", 3) {
		for _, r := range part {
			if r < '0' || r > '9' {
				break
			}
			out[i] = out[i]*10 + int(r-'0')
		}
	}
	return
}
