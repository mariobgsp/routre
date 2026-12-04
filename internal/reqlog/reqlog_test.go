package reqlog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteSetPathAndJSONShape(t *testing.T) {
	path := filepath.Join(t.TempDir(), "req.jsonl")
	SetPath(path)
	t.Cleanup(func() { SetPath("") })
	Write(Entry{Client: "opencode", Model: "m", UpstreamModel: "up", Status: 200, Class: "ok", PromptTokens: 10})
	Write(Entry{Client: "codex", Status: 503, Class: "all_failed"})
	SetPath("")
	Write(Entry{Class: "ignored"})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2: %q", len(lines), data)
	}
	var e Entry
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil {
		t.Fatal(err)
	}
	if e.Client != "opencode" || e.Class != "ok" || e.PromptTokens != 10 || e.Time == "" {
		t.Fatalf("entry = %+v", e)
	}
}
