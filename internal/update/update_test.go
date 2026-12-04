package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func must(t *testing.T, err error) {
	if err != nil {
		t.Fatal(err)
	}
}

func makeTar(t *testing.T, name string, payload []byte) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	must(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(payload))}))
	_, err := tw.Write(payload)
	must(t, err)
	must(t, tw.Close())
	must(t, gz.Close())
	return buf.Bytes()
}

func serveRelease(t *testing.T, payload []byte, badChecksum bool) *Release {
	asset := assetName()
	mux := http.NewServeMux()
	mux.HandleFunc("/"+asset, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(payload) })
	sum := sha256.Sum256(payload)
	checksum := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset)
	if badChecksum {
		checksum = strings.Repeat("0", 64) + "  " + asset + "\n"
	}
	mux.HandleFunc("/checksums.txt", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(checksum)) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &Release{Tag: "v9.9.9", AssetURL: srv.URL + "/" + asset, ChecksumURL: srv.URL + "/checksums.txt"}
}

func TestApplyReplacesBinaryAtomically(t *testing.T) {
	payload := []byte("#!/bin/sh\necho new-binary\n")
	rel := serveRelease(t, makeTar(t, "routre", payload), false)
	dir := t.TempDir()
	current := filepath.Join(dir, "routre")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := rel.Apply(current); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(current)
	info, serr := os.Stat(current)
	if err != nil || serr != nil || !bytes.Equal(got, payload) || info.Mode().Perm() != 0o755 {
		t.Fatalf("binary = %q mode=%v err=%v/%v", got, info.Mode().Perm(), err, serr)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 || entries[0].Name() != "routre" {
		t.Fatalf("leftover artifacts: %v", entries)
	}
}

func TestApplyAbortsOnChecksumMismatch(t *testing.T) {
	rel := serveRelease(t, makeTar(t, "routre", []byte("new")), true)
	dir := t.TempDir()
	current := filepath.Join(dir, "routre")
	old := []byte("old-binary-content")
	if err := os.WriteFile(current, old, 0o755); err != nil {
		t.Fatal(err)
	}
	err := rel.Apply(current)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("error = %v", err)
	}
	if got, _ := os.ReadFile(current); !bytes.Equal(got, old) {
		t.Fatalf("old binary disturbed: %q", got)
	}
}

func TestExtractBinaryMissingEntry(t *testing.T) {
	if _, err := extractBinary(bytes.NewReader(makeTar(t, "other-file", []byte("hi")))); err == nil {
		t.Fatal("expected missing-entry error")
	}
}

func TestVersionAndTag(t *testing.T) {
	for loc, want := range map[string]string{
		"https://github.com/o/r/releases/tag/v1.2.3":                          "v1.2.3",
		"https://github.com/o/r/releases/download/v1.2.3/routre_linux.tar.gz": "v1.2.3",
	} {
		if got := tagFromLocation(loc); got != want {
			t.Errorf("tagFromLocation(%q) = %q, want %q", loc, got, want)
		}
	}
	for _, c := range []struct {
		cur, next string
		want      int
	}{
		{"0.3.1", "v0.3.2", -1}, {"v0.3.2", "0.3.2", 0}, {"0.4.0", "v0.3.2", 1},
		{"dev", "v0.3.2", -1}, {"0.10.0", "v0.9.9", 1},
	} {
		if got := CompareVersions(c.cur, c.next); got != c.want {
			t.Errorf("CompareVersions(%q,%q) = %d, want %d", c.cur, c.next, got, c.want)
		}
	}
}
