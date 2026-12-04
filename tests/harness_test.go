// Package tests drives the real routre binary end to end: it builds the
// binary once, writes an isolated config, starts `routre serve`, and talks
// to it over HTTP and the CLI like a user.
package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mariobgsp/routre/internal/mock"
)

var (
	binOnce sync.Once
	binPath string
	binErr  error
)

// binary builds ./ into a temp dir once per test run.
func binary(t testing.TB) string {
	t.Helper()
	binOnce.Do(func() {
		dir, err := os.MkdirTemp("", "routre-e2e-")
		if err != nil {
			binErr = err
			return
		}
		binPath = filepath.Join(dir, "routre")
		cmd := exec.Command("go", "build", "-o", binPath, ".")
		cmd.Dir = ".."
		if out, err := cmd.CombinedOutput(); err != nil {
			binErr = fmt.Errorf("build routre: %v\n%s", err, out)
		}
	})
	if binErr != nil {
		t.Fatal(binErr)
	}
	return binPath
}

// syncBuffer is a concurrency-safe child-process log sink.
type syncBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

// Gateway is a running `routre serve` child plus its mock upstreams.
type Gateway struct {
	Base  string
	Mocks map[string]*mock.Server

	cfg string
	env []string
	cmd *exec.Cmd
	log *syncBuffer
}

type opts struct {
	providers []string
	kind      string
	models    []string
	auth      bool
}

// start boots a gateway with one mock provider per name, in failover order.
func start(t testing.TB, o opts) *Gateway {
	t.Helper()
	if o.kind == "" {
		o.kind = "openai"
	}
	if len(o.models) == 0 {
		o.models = []string{"m"}
	}
	dir := t.TempDir()
	g := &Gateway{Mocks: map[string]*mock.Server{}, cfg: filepath.Join(dir, "config.json")}
	g.env = append(os.Environ(), "ROUTRE_CLI_DATA_DIR="+dir)

	provs := make([]map[string]any, 0, len(o.providers))
	for _, name := range o.providers {
		m, err := mock.New(name)
		if err != nil {
			t.Fatalf("mock %s: %v", name, err)
		}
		m.SetModels(o.models)
		switch o.kind {
		case "anthropic":
			m.SetAnthropic(true)
		case "gemini":
			m.SetGemini(true)
		}
		g.Mocks[name] = m
		key := "TEST_KEY_" + strings.ToUpper(name)
		g.env = append(g.env, key+"=test-key-"+name)
		provs = append(provs, map[string]any{
			"name": name, "kind": o.kind, "base_url": m.URL() + "/v1",
			"api_key_env": key, "models": o.models,
		})
	}

	root := map[string]any{
		"listen":          "127.0.0.1:0",
		"forward_unknown": true,
		"tiers":           []any{map[string]any{"name": "e2e", "providers": provs}},
		"rtk":             map[string]any{"enabled": true, "min_bytes": 0, "max_bytes": 1 << 24},
		"cache":           map[string]any{"enabled": true, "max_entries": 64, "ttl_seconds": 3600},
	}
	if o.auth {
		root["auth"] = map[string]any{"secret_env": "ROUTRE_E2E_SECRET"}
		g.env = append(g.env, "ROUTRE_E2E_SECRET=e2e-secret")
	}
	if err := os.WriteFile(g.cfg, []byte(mustJSON(root)), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	g.Base = "http://" + addr
	g.log = &syncBuffer{}
	cmd := exec.Command(binary(t), "serve", "-config", g.cfg, "-port", addr)
	cmd.Env, cmd.Stdout, cmd.Stderr = g.env, g.log, g.log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start serve: %v", err)
	}
	g.cmd = cmd
	t.Cleanup(g.stop)

	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get(g.Base + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return g
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway did not become healthy:\n%s", g.log)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (g *Gateway) stop() {
	if g.cmd != nil && g.cmd.Process != nil {
		_ = g.cmd.Process.Kill()
		_ = g.cmd.Wait()
	}
	for _, m := range g.Mocks {
		m.Close()
	}
}

// do issues one HTTP request. A "Host" key in hdrs overrides the Host header.
func (g *Gateway) do(t testing.TB, method, path string, body any, hdrs map[string]string) (int, []byte, http.Header) {
	t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		r = bytes.NewReader(b)
	default:
		r = strings.NewReader(mustJSON(b))
	}
	req, err := http.NewRequest(method, g.Base+path, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdrs {
		if strings.EqualFold(k, "Host") {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp.StatusCode, data, resp.Header
}

func (g *Gateway) get(t testing.TB, path string, hdrs map[string]string) (int, []byte, http.Header) {
	t.Helper()
	return g.do(t, http.MethodGet, path, nil, hdrs)
}

func (g *Gateway) post(t testing.TB, path string, body any, hdrs map[string]string) (int, []byte, http.Header) {
	t.Helper()
	return g.do(t, http.MethodPost, path, body, hdrs)
}

// run executes a CLI subcommand against this gateway's config and env.
func (g *Gateway) run(t testing.TB, args ...string) (string, error) {
	t.Helper()
	full := append([]string{args[0], "-config", g.cfg}, args[1:]...)
	cmd := exec.Command(binary(t), full...)
	cmd.Env = g.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func decode(t testing.TB, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return m
}

func chat(stream bool, content string) map[string]any {
	b := map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": content}},
	}
	if stream {
		b["stream"] = true
	}
	return b
}

func want(t testing.TB, code, want int, body []byte) {
	t.Helper()
	if code != want {
		t.Fatalf("status = %d, want %d: %s", code, want, body)
	}
}
