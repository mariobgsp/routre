package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func testFile(t *testing.T, content string) string {
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const validJSON = `{"listen":"127.0.0.1:1","tiers":[{"name":"t","providers":[{"name":"p","kind":"openai","base_url":"http://x","api_key_env":"K","models":["m"]}]}]}`

type recorder struct{ c Config }

func (r *recorder) Reconfigure(c Config) { r.c = c }

func TestStoreLifecycle(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "missing.json"))
	if err := s.Load(); err != nil || s.Get().Listen != "127.0.0.1:20128" {
		t.Fatalf("missing file: %v listen=%q", err, s.Get().Listen)
	}
	p := testFile(t, validJSON)
	s, rec := NewStore(p), &recorder{}
	var got Config
	s.SetOnLoad(func(c Config) { got = c })
	s.Register(rec)
	if err := s.Load(); err != nil || got.Listen != "127.0.0.1:1" || rec.c.Listen != "127.0.0.1:1" {
		t.Fatalf("load callbacks: err=%v onLoad=%q reconfigure=%q", err, got.Listen, rec.c.Listen)
	}
	if err := os.WriteFile(p, []byte(`{"listen":"127.0.0.1:2","tiers":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Reload(); err != nil || got.Listen != "127.0.0.1:2" {
		t.Fatalf("reload: err=%v listen=%q", err, got.Listen)
	}
	if err := os.WriteFile(p, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Reload(); err == nil || s.Get().Listen != "127.0.0.1:2" {
		t.Fatalf("rollback: err=%v listen=%q", err, s.Get().Listen)
	}
}

func TestValidation(t *testing.T) {
	bad := []string{
		`{"listen":"","tiers":[]}`,
		`{"listen":":0","tiers":[{"name":"t","providers":[{"name":"p","kind":"x","base_url":"u","api_key_env":"K"}]}]}`,
		`{"listen":":0","tiers":[{"name":"t","providers":[{"name":"p","kind":"openai"}]}]}`,
		`{"listen":":0","tiers":[],"rtk":{"level":"nope"}}`,
		`{"listen":":0","tiers":[{"name":"a","providers":[{"name":"p","kind":"openai","base_url":"u","api_key_env":"K"}]},{"name":"b","providers":[{"name":"p","kind":"openai","base_url":"u","api_key_env":"K"}]}]}`,
	}
	for _, body := range bad {
		if err := NewStore(testFile(t, body)).Load(); err == nil {
			t.Errorf("expected error for %s", body)
		}
	}
}

func TestMergeModelIDs(t *testing.T) {
	merged, added := MergeModelIDs([]string{"m"}, []string{"m2", "m1"})
	if !slices.Equal(merged, []string{"m", "m1", "m2"}) || !slices.Equal(added, []string{"m1", "m2"}) {
		t.Fatalf("append: %v %v", merged, added)
	}
	merged, added = MergeModelIDs([]string{"z", "a"}, []string{"a", "b"})
	if !slices.Equal(merged, []string{"z", "a", "b"}) || !slices.Equal(added, []string{"b"}) {
		t.Fatalf("order: %v %v", merged, added)
	}
}

func TestEnvFilePrecedence(t *testing.T) {
	p := testFile(t, "# comment\nA=\"quoted\"\nexport B=plain\nWIN=file\n")
	t.Setenv("WIN", "shell")
	os.Unsetenv("A")
	os.Unsetenv("B")
	if err := LoadEnvFile(p); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("A") != "quoted" || os.Getenv("B") != "plain" || os.Getenv("WIN") != "shell" {
		t.Fatalf("env: A=%q B=%q WIN=%q", os.Getenv("A"), os.Getenv("B"), os.Getenv("WIN"))
	}
	if err := LoadEnvFile(testFile(t, "NOEQUALS\n")); err == nil {
		t.Fatal("malformed line must error")
	}
}

func TestEnvFileWriter(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "routre.env")
	for _, kv := range [][2]string{{"A", "1"}, {"B", "2"}, {"A", "3"}} {
		if err := SetEnvFileValue(p, kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	if v, ok, err := EnvFileValue(p, "A"); err != nil || !ok || v != "3" {
		t.Fatalf("A = %q %v %v", v, ok, err)
	}
	info, err := os.Stat(p)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stat = %v %v", info, err)
	}
}
