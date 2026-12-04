package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/usage"
)

type stub struct {
	calls []string
	outs  map[string]string
	errs  map[string]error
	old   [5]any
}

func newStub(t *testing.T) *stub {
	t.Helper()
	s := &stub{
		outs: map[string]string{},
		errs: map[string]error{},
		old:  [5]any{runCommand, runQuiet, lookPath, killProcess, spawnDaemon},
	}
	runCommand = func(cmd *exec.Cmd) (string, error) {
		key := strings.Join(cmd.Args, " ")
		s.calls = append(s.calls, key)
		return s.outs[key], s.errs[key]
	}
	runQuiet = func(cmd *exec.Cmd) error {
		key := strings.Join(cmd.Args, " ")
		s.calls = append(s.calls, key)
		return s.errs[key]
	}
	lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	killProcess = func(int) error { return nil }
	t.Cleanup(func() {
		runCommand, runQuiet = s.old[0].(func(*exec.Cmd) (string, error)), s.old[1].(func(*exec.Cmd) error)
		lookPath, killProcess = s.old[2].(func(string) (string, error)), s.old[3].(func(int) error)
		spawnDaemon = s.old[4].(func(string, *log.Logger) error)
	})
	return s
}

func (s *stub) called(key string) bool {
	for _, c := range s.calls {
		if c == key {
			return true
		}
	}
	return false
}

func testLogger() *log.Logger { return log.New(io.Discard, "", 0) }

func plist(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	p := filepath.Join(home, "Library", "LaunchAgents", "dev.routercli.daemon.plist")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestManageArgv(t *testing.T) {
	p := plist(t)
	sysKnown := map[string]string{
		"systemctl list-unit-files routre.service":        "",
		"systemctl --user list-unit-files routre.service": "routre.service enabled",
	}
	sysStop := map[string]string{
		"systemctl list-unit-files routre.service":        "routre.service enabled",
		"systemctl --user list-unit-files routre.service": "",
		"systemctl is-active routre.service":              "",
		"systemctl --user is-active routre.service":       "active",
		"systemctl --user is-active routre.socket":        "inactive",
	}
	cases := []struct {
		name, goos, action string
		auto               bool
		outs               map[string]string
		errs               map[string]error
		want               []string
	}{
		{"systemd start", "linux", "start", false, sysKnown, nil, []string{"systemctl --user start routre.service"}},
		{"systemd start auto", "linux", "start", true, sysKnown, nil, []string{"systemctl --user start routre.service", "systemctl --user enable routre.service", "systemctl --user enable routre.socket"}},
		{"systemd stop auto", "linux", "stop", true, sysStop, nil, []string{"systemctl --user stop routre.service", "systemctl --user disable routre.service", "systemctl --user disable routre.socket"}},
		{"systemd restart", "linux", "restart", false, sysKnown, nil, []string{"systemctl --user restart routre.service"}},
		{"launchd start", "darwin", "start", false, nil, nil, []string{"launchctl load " + p}},
		{"launchd start auto", "darwin", "start", true, nil, nil, []string{"launchctl load -w " + p}},
		{"launchd stop", "darwin", "stop", false, nil, nil, []string{"launchctl unload " + p}},
		{"launchd stop auto", "darwin", "stop", true, nil, nil, []string{"launchctl unload -w " + p}},
		{"launchd restart loaded", "darwin", "restart", false, nil, nil, []string{"launchctl kickstart -k gui/" + strconv.Itoa(os.Getuid()) + "/dev.routercli.daemon"}},
		{"launchd restart unloaded", "darwin", "restart", false, nil, map[string]error{"launchctl list dev.routercli.daemon": errors.New("not loaded")}, []string{"launchctl load " + p}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStub(t)
			for k, v := range tc.outs {
				s.outs[k] = v
			}
			for k, v := range tc.errs {
				s.errs[k] = v
			}
			handled, err := manage(tc.goos, tc.action, tc.auto, testLogger())
			if err != nil || !handled {
				t.Fatalf("manage = %v, %v", handled, err)
			}
			for _, want := range tc.want {
				if !s.called(want) {
					t.Errorf("missing %q in %v", want, s.calls)
				}
			}
		})
	}
}

func TestFallbackSpawnStopRestart(t *testing.T) {
	t.Run("start", func(t *testing.T) {
		s := newStub(t)
		pidSeq(s, "", "9999")
		var spawned string
		spawnDaemon = func(cfg string, _ *log.Logger) error { spawned = cfg; return nil }
		if err := startBySpawn("linux", "cfg.json", testLogger()); err != nil {
			t.Fatal(err)
		}
		if spawned != "cfg.json" || !s.called("lsof -ti tcp:20128") {
			t.Fatalf("spawned=%q calls=%v", spawned, s.calls)
		}
	})
	t.Run("stop", func(t *testing.T) {
		s := newStub(t)
		pidSeq(s, "4242", "")
		var killed int
		killProcess = func(pid int) error { killed = pid; return nil }
		if err := stopByPort("linux", "cfg.json", testLogger()); err != nil {
			t.Fatal(err)
		}
		if killed != 4242 {
			t.Fatalf("killed = %d", killed)
		}
	})
	t.Run("restart", func(t *testing.T) {
		s := newStub(t)
		pidSeq(s, "4242", "", "7777")
		var killed int
		killProcess = func(pid int) error { killed = pid; return nil }
		var spawned string
		spawnDaemon = func(cfg string, _ *log.Logger) error { spawned = cfg; return nil }
		if err := restartBySpawn("linux", "cfg.json", testLogger()); err != nil {
			t.Fatal(err)
		}
		if killed != 4242 || spawned != "cfg.json" {
			t.Fatalf("killed=%d spawned=%q", killed, spawned)
		}
	})
}

func pidSeq(s *stub, pids ...string) {
	runCommand = func(cmd *exec.Cmd) (string, error) {
		key := strings.Join(cmd.Args, " ")
		s.calls = append(s.calls, key)
		if key == "lsof -ti tcp:20128" && len(pids) > 0 {
			p := pids[0]
			pids = pids[1:]
			if p == "" {
				return "", errors.New("no listener")
			}
			return p, nil
		}
		return s.outs[key], s.errs[key]
	}
}

func TestListJSONAndUsage(t *testing.T) {
	row := parseRow(map[string]any{
		"provider": "p", "model": "m", "prompt_tokens": float64(10), "completion_tokens": float64(5),
		"rtk_saved_tokens": float64(2), "cache_saved_tokens": float64(1), "requests": float64(3), "cost_usd": 0.001,
	})
	if row.Provider != "p" || row.PromptTokens != 10 || row.CompletionTokens != 5 || row.Requests != 3 || row.CostUSD != 0.001 {
		t.Fatalf("parseRow = %+v", row)
	}
	doc, err := buildListJSON([]usage.Row{row}, []map[string]any{{"name": "openrouter", "key_set": true}}, true)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(doc, &parsed); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	for _, k := range []string{"providers", "ledger", "totals", "source"} {
		if _, ok := parsed[k]; !ok {
			t.Fatalf("missing %q: %s", k, doc)
		}
	}
	var buf bytes.Buffer
	printUsageTo(&buf, []usage.Row{{
		Provider: "codex", Model: "m", PromptTokens: 10, CompletionTokens: 5,
		RTKSavedTokens: 3, CacheSavedTokens: 1, CostUSD: 0.0001, Requests: 2,
	}}, true)
	out := buf.String()
	for _, want := range []string{"source: live", "codex", "requests: 2", "consumed: 15 tokens (10 in + 5 out)", "TOTAL"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q\n%s", want, out)
		}
	}
}

func TestPersistDiscoveredModels(t *testing.T) {
	write := func(t *testing.T, models map[string][]string) (*config.Store, string) {
		t.Helper()
		var providers []map[string]any
		for name, ids := range models {
			providers = append(providers, map[string]any{"name": name, "kind": "openai", "base_url": "http://127.0.0.1:1/v1", "api_key_env": "KEY", "models": ids})
		}
		raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:1", "tiers": []any{map[string]any{"name": "t1", "providers": providers}}})
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		st := config.NewStore(path)
		if err := st.Load(); err != nil {
			t.Fatal(err)
		}
		return st, path
	}
	read := func(t *testing.T, path string) map[string][]string {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var cfg config.Config
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		out := map[string][]string{}
		for _, tier := range cfg.Tiers {
			for _, p := range tier.Providers {
				out[p.Name] = p.Models
			}
		}
		return out
	}
	cases := []struct {
		name   string
		config map[string][]string
		live   map[string][]string
		want   map[string][]string
		n      int
	}{
		{"adds sorted ids", map[string][]string{"a": {"m"}}, map[string][]string{"a": {"m", "m2", "m1"}}, map[string][]string{"a": {"m", "m1", "m2"}}, 2},
		{"never prunes", map[string][]string{"a": {"m1", "m2"}}, map[string][]string{"a": {"m1"}}, map[string][]string{"a": {"m1", "m2"}}, 0},
		{"ignores unknown provider", map[string][]string{"a": {"m"}}, map[string][]string{"ghost": {"g"}}, map[string][]string{"a": {"m"}}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, path := write(t, tc.config)
			before, _ := os.ReadFile(path)
			if n := persistDiscoveredModels(st, tc.live, testLogger()); n != tc.n {
				t.Fatalf("persisted %d, want %d", n, tc.n)
			}
			if tc.n == 0 {
				after, _ := os.ReadFile(path)
				if !bytes.Equal(before, after) {
					t.Fatal("file changed on no-op")
				}
			}
			if got := read(t, path); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("models = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSetupConfigAndEnv(t *testing.T) {
	cfg := config.Default()
	cfg.Tiers = []config.Tier{{
		Name: "subscription",
		Providers: []config.Provider{{
			Name: "openrouter", Kind: config.KindOpenAI, BaseURL: "https://openrouter.ai/api/v1",
			APIKeyEnv: "OPENROUTER_API_KEY", Models: []string{"tencent/hy3"},
		}},
	}}
	data, err := marshalConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got config.Config
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("config does not validate: %v", err)
	}
	path := filepath.Join(t.TempDir(), "routre.env")
	envLines = nil
	appendEnvLine("A_KEY", "secret")
	if err := flushEnvFile(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 || !strings.Contains(string(raw), "A_KEY=secret") {
		t.Fatalf("env = %q mode=%v err=%v", raw, fi.Mode().Perm(), err)
	}
	envLines = nil
}

func TestListenPort(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"listen":"127.0.0.1:20333"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := listenPort(cfg); got != 20333 {
		t.Fatalf("listenPort = %d", got)
	}
	if got := listenPort(filepath.Join(dir, "missing.json")); got != defaultPort {
		t.Fatalf("missing listenPort = %d", got)
	}
}
