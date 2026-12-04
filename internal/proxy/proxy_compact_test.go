package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/keystore"
	"github.com/mariobgsp/routre/internal/mock"
	"github.com/mariobgsp/routre/internal/reqlog"
	"github.com/mariobgsp/routre/internal/tokenize"
)

func mustStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("status = %d, want %d", resp.StatusCode, want)
	}
}

func uiReq(t *testing.T, method, url string, body []byte, host, origin string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if host != "" {
		req.Host = host
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestAuth(t *testing.T) {
	t.Setenv("AUTH_KEY", "super-secret")
	h := &Handlers{Cfg: loadTestStore(t, `{"listen":"127.0.0.1:0","auth":{"secret_env":"AUTH_KEY","header":"X-Routre-Key"}}`), Keys: keystore.New()}
	h.Keys.Set("AUTH_KEY", "super-secret")
	mw := h.authMiddleware("cli-token-123", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	do := func(path, header, value string) int {
		req := httptest.NewRequest("POST", path, nil)
		if header != "" {
			req.Header.Set(header, value)
		}
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, tc := range []struct {
		name, header, value string
		want                int
	}{
		{"missing", "", "", 401},
		{"header", "X-Routre-Key", "super-secret", 200},
		{"bearer", "Authorization", "Bearer super-secret", 200},
		{"wrong", "X-Routre-Key", "wrong", 401},
		{"process-token", "X-Routre-Key", "cli-token-123", 200},
	} {
		if got := do("/v1/chat/completions", tc.header, tc.value); got != tc.want {
			t.Fatalf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
	for _, p := range []string{"/healthz", "/metrics", "/ui", "/ui/api/config"} {
		if got := do(p, "", ""); got != 200 {
			t.Fatalf("%s exempt = %d", p, got)
		}
	}
	open := &Handlers{Cfg: loadTestStore(t, `{"listen":"127.0.0.1:0"}`)}
	rec := httptest.NewRecorder()
	open.authMiddleware("", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })).
		ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", nil))
	if rec.Code != 200 {
		t.Fatalf("auth disabled = %d", rec.Code)
	}
	if !secureEqual("abc", "abc") || secureEqual("abc", "abd") || secureEqual("abc", "abcd") {
		t.Fatal("constant-time equality mismatch")
	}
}

func TestUI(t *testing.T) {
	st := loadTestStore(t, `{"listen":"127.0.0.1:0","tiers":[]}`)
	base, _, _ := serveGateway(t, st)
	resp, body := get(t, base, "/ui")
	mustStatus(t, resp, 200)
	if !bytes.Contains(body, []byte("Local Settings")) {
		t.Fatalf("dashboard body %q", body[:min(len(body), 200)])
	}
	mustStatus(t, uiReq(t, "GET", base+"/ui", nil, "attacker.com", ""), 403)
	mustStatus(t, uiReq(t, "GET", base+"/ui/api/config", nil, "attacker.com", ""), 403)
	resp, body = get(t, base, "/ui/api/config")
	var cfg config.Config
	if json.Unmarshal(body, &cfg) != nil || cfg.Listen != "127.0.0.1:0" {
		t.Fatalf("config body %s", body)
	}
	mustStatus(t, uiReq(t, "POST", base+"/ui/api/save", []byte(`{bad`), "", ""), 400)
	bad := config.Config{Listen: "127.0.0.1:0", Tiers: []config.Tier{{Name: "t", Providers: []config.Provider{{Name: "p", Kind: "invalid", BaseURL: "https://x", APIKeyEnv: "K", Models: []string{"m"}}}}}}
	b, _ := json.Marshal(bad)
	mustStatus(t, uiReq(t, "POST", base+"/ui/api/save", b, "", ""), 400)
	if len(st.Get().Tiers) != 0 {
		t.Fatal("invalid save updated the store")
	}
	mustStatus(t, uiReq(t, "POST", base+"/ui/api/save", b, "", "https://attacker.com"), 403)
	mustStatus(t, uiReq(t, "POST", base+"/ui/api/save", bytes.Repeat([]byte("a"), 1<<20+1), "", ""), 400)
	good := config.Config{Listen: "127.0.0.1:0", Tiers: []config.Tier{{Name: "t1", Providers: []config.Provider{{Name: "p1", Kind: config.KindOpenAI, BaseURL: "https://example.com", APIKeyEnv: "K1", Models: []string{"m1"}}}}}}
	b, _ = json.Marshal(good)
	mustStatus(t, uiReq(t, "POST", base+"/ui/api/save", b, "", ""), 200)
	if got := st.Get().Tiers; len(got) != 1 || got[0].Name != "t1" {
		t.Fatalf("store tiers %+v", got)
	}
	envPath := config.EnvFilePath(st.Path())
	os.Remove(envPath)
	for _, p := range []string{`{"key":"","value":"v"}`, `{"key":"   ","value":"v"}`, `{"value":"v"}`, `{bad`} {
		mustStatus(t, uiReq(t, "POST", base+"/ui/api/env", []byte(p), "", ""), 400)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Fatal("invalid env request created the file")
	}
	mustStatus(t, uiReq(t, "POST", base+"/ui/api/env", bytes.Repeat([]byte("a"), 64<<10+1), "", ""), 400)
	mustStatus(t, uiReq(t, "POST", base+"/ui/api/env", []byte(`{"key":"TEST_UI_KEY","value":"secret123"}`), "", ""), 200)
	data, err := os.ReadFile(envPath)
	if err != nil || !bytes.Contains(data, []byte("TEST_UI_KEY=secret123")) {
		t.Fatalf("env file %q err %v", data, err)
	}
	if fi, _ := os.Stat(envPath); fi.Mode().Perm() != 0o600 {
		t.Fatalf("env perms %o", fi.Mode().Perm())
	}
}

func TestUsageSniffer(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want [4]int64
	}{
		{"openai", `data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n" + `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":8}}` + "\n\n" + `data: [DONE]` + "\n\n", [4]int64{12, 8, 0, 0}},
		{"anthropic", `event: message_start` + "\n" + `data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":0}}}` + "\n\n" + `event: message_delta` + "\n" + `data: {"type":"message_delta","usage":{"output_tokens":28}}` + "\n\n", [4]int64{10, 28, 0, 0}},
		{"drain-no-newline", `data: {"usage":{"prompt_tokens":15,"completion_tokens":9}}`, [4]int64{15, 9, 0, 0}},
		{"openai-cache", `data: {"usage":{"prompt_tokens":120,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":95,"cache_creation_input_tokens":40}}}` + "\n\n", [4]int64{120, 10, 95, 40}},
		{"anthropic-cache", `data: {"type":"message_delta","usage":{"output_tokens":20,"cache_read_input_tokens":80,"cache_creation_input_tokens":60}}` + "\n\n", [4]int64{0, 20, 80, 60}},
	} {
		s := newUsageSniffer(strings.NewReader(tc.body))
		if _, err := io.Copy(io.Discard, s); err != nil {
			t.Fatal(err)
		}
		s.drainCarry()
		u := s.usage()
		if got := [4]int64{u.prompt, u.completion, u.cacheRead, u.cacheCreation}; got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestResponsesSanitizeAndCacheability(t *testing.T) {
	for _, in := range []string{
		`{"model":"m","previous_response_id":"r1","input":[{"type":"reasoning","encrypted_content":"x"},{"type":"message","role":"user","content":"hi"}]}`,
		`{"model":"m","previous_response_id":"r1","input":null}`,
	} {
		out := string(sanitizeResponsesPayload([]byte(in)))
		if strings.Contains(out, "reasoning") || strings.Contains(out, "encrypted_content") || strings.Contains(out, "previous_response_id") {
			t.Fatalf("caller-bound state survived: %s", out)
		}
	}
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"input":[{"type":"reasoning"}]}`, false},
		{`{"input":[{"type" : "reasoning"}]}`, false},
		{`{"input":[{"encrypted_content":"x"}]}`, false},
		{`{"previous_response_id":"r1","input":"hi"}`, false},
		{`{"model":"m","input":"hi"}`, true},
	} {
		if got := responsesCacheable([]byte(tc.body)); got != tc.want {
			t.Fatalf("responsesCacheable(%s) = %v, want %v", tc.body, got, tc.want)
		}
	}
	if !isReasoningStateError(400, []byte(`reasoning encrypted_content was not issued`)) || isReasoningStateError(500, []byte(`reasoning encrypted_content was not issued`)) {
		t.Fatal("reasoning-state error classification wrong")
	}
}

func TestNoExactWholeBodyCountOnRequestPath(t *testing.T) {
	up, err := mock.New("a")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	base, _ := testEnv(t, buildMockConfig(t, "openai", map[string]*mock.Server{"a": up}))
	var mu sync.Mutex
	calls, maxLen := 0, 0
	tokenize.SetCountObserver(func(n int) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if n > maxLen {
			maxLen = n
		}
	})
	defer tokenize.SetCountObserver(nil)
	resp, _ := post(t, base, "/v1/chat/completions", fixtureToolHeavyBody(t, 8<<10, nextFixtureNonce()))
	mustStatus(t, resp, 200)
	mu.Lock()
	smallCalls := calls
	mu.Unlock()
	if smallCalls == 0 {
		t.Fatal("guard is vacuous: no count ran on a small body")
	}
	resp, _ = post(t, base, "/v1/chat/completions", fixtureToolHeavyBody(t, 1<<20, nextFixtureNonce()))
	mustStatus(t, resp, 200)
	mu.Lock()
	defer mu.Unlock()
	if maxLen > tokenize.ExactLimit {
		t.Fatalf("exact count of %d bytes ran on the request path (cap %d)", maxLen, tokenize.ExactLimit)
	}
}

func routeOnce(t *testing.T, h *Handlers, body []byte) (*httptest.ResponseRecorder, reqlog.Entry) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "req.jsonl")
	reqlog.SetPath(logPath)
	t.Cleanup(func() { reqlog.SetPath("") })
	rec := httptest.NewRecorder()
	h.route(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)), fmtOpenAI)
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("request log missing: %v", err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1", len(lines))
	}
	var e reqlog.Entry
	if json.Unmarshal(lines[0], &e) != nil {
		t.Fatalf("log line %q", data)
	}
	return rec, e
}

func TestRouteLogsAfterResponseOnEveryPath(t *testing.T) {
	h := delayedGateway(t, 10*time.Millisecond)
	rec, e := routeOnce(t, h, chatBody(false, grepShapedContent(0, 1)))
	if rec.Code != 200 || e.Status != 200 || e.Class != "ok" {
		t.Fatalf("success path: status=%d entry=%+v", rec.Code, e)
	}
	rec, e = routeOnce(t, h, nil)
	if rec.Code != 400 || e.Status != 400 || e.Class != "error" {
		t.Fatalf("empty-body path: status=%d entry=%+v", rec.Code, e)
	}
	resp, err := h.pipeline.Process(context.Background(), Request{Body: chatBody(false, ""), Path: "/v1/chat/completions", Header: http.Header{}, Client: "test"})
	if err != nil || resp.Phases == nil || resp.Phases.TotalMS < 10 {
		t.Fatalf("Process phases = %+v err %v", resp.Phases, err)
	}
	phases, err := h.pipeline.Stream(context.Background(), Request{Body: chatBody(true, ""), Path: "/v1/chat/completions", Header: http.Header{}, Client: "test"}, httptest.NewRecorder())
	if err != nil || phases == nil {
		t.Fatalf("Stream phases = %+v err %v", phases, err)
	}
}

func delayedGateway(t *testing.T, delay time.Duration) *Handlers {
	t.Helper()
	up, err := mock.New("a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(up.Close)
	up.Delay = delay
	t.Setenv("TEST_KEY_A", "test-key-a")
	t.Setenv("TEST_KEY_B", "test-key-b")
	t.Setenv("TEST_KEY_C", "test-key-c")
	_, h, _ := serveGateway(t, loadTestStore(t, buildMockConfig(t, "openai", map[string]*mock.Server{"a": up})))
	return h
}

func TestConcurrentRequestsPhaseIsolation(t *testing.T) {
	const workers, perWorker, delayMS = 16, 4, 10
	h := delayedGateway(t, delayMS*time.Millisecond)
	logPath := filepath.Join(t.TempDir(), "req.jsonl")
	reqlog.SetPath(logPath)
	defer reqlog.SetPath("")
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				rec := httptest.NewRecorder()
				body := chatBody(false, fmt.Sprintf("unique-%d-%d", w, i))
				h.route(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)), fmtOpenAI)
				if rec.Code != 200 {
					t.Errorf("non-200 from a concurrent request")
					return
				}
			}
		}(w)
	}
	wg.Wait()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != workers*perWorker {
		t.Fatalf("log lines = %d, want %d", len(lines), workers*perWorker)
	}
	for i, line := range lines {
		var e reqlog.Entry
		if json.Unmarshal(line, &e) != nil || e.TotalMS < delayMS {
			t.Fatalf("line %d: %+v err %v", i, e, err)
		}
	}
}
