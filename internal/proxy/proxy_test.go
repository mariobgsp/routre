package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mariobgsp/routre/internal/cache"
	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/mock"
	"github.com/mariobgsp/routre/internal/router"
	"github.com/mariobgsp/routre/internal/rtk"
	"github.com/mariobgsp/routre/internal/usage"
)

func testEnv(t testing.TB, cfgJSON string) (base string, mocks map[string]*mock.Server) {
	t.Helper()
	t.Setenv("TEST_KEY_A", "test-key-a")
	t.Setenv("TEST_KEY_B", "test-key-b")
	t.Setenv("TEST_KEY_C", "test-key-c")
	base, _, _ = serveGateway(t, loadTestStore(t, cfgJSON))
	return base, nil
}

func loadTestStore(t testing.TB, cfgJSON string) *config.Store {
	t.Helper()
	st := config.NewStore(writeConfigFile(t, cfgJSON))
	if err := st.Load(); err != nil {
		t.Fatalf("config load: %v", err)
	}
	return st
}
func serveGateway(t testing.TB, st *config.Store, setup ...func(h *Handlers, srv *Server)) (base string, h *Handlers, srv *Server) {
	t.Helper()
	cfg := st.Get()
	rtr := router.New(TiersFromConfig(cfg), router.DefaultCooldownPolicy())
	rtr.SetForwardUnknown(cfg.ForwardUnknown)
	cch := cache.New(cache.Config{Enabled: cfg.Cache.Enabled, MaxEntries: cfg.Cache.MaxEntries, TTLSeconds: cfg.Cache.TTLSeconds})
	tk := rtk.New(rtk.Config{Enabled: cfg.RTK.Enabled, MinBytes: cfg.RTK.MinBytes, MaxBytes: cfg.RTK.MaxBytes})
	logger := log.New(io.Discard, "", 0)
	h = NewHandlers(st, rtr, cch, tk, logger, usage.New(""))
	srv = New(h, logger)
	for _, fn := range setup {
		fn(h, srv)
	}
	ln, err := srv.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown(2 * time.Second) })
	return "http://" + ln.Addr().String(), h, srv
}

func writeConfigFile(t testing.TB, content string) string {
	t.Helper()
	p := t.TempDir() + "/cfg.json"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func buildMockConfig(t testing.TB, kind string, mocks map[string]*mock.Server) string {
	t.Helper()
	var tiers []string
	for _, name := range []string{"a", "b", "c"} {
		m, ok := mocks[name]
		if !ok {
			continue
		}
		tiers = append(tiers, `{"name":"tier-`+name+`","providers":[{"name":"`+name+`","kind":"`+kind+`","base_url":"`+m.URL()+`/v1","api_key_env":"TEST_KEY_`+strings.ToUpper(name)+`","models":["m"]}]}`)
	}
	return `{"listen":"127.0.0.1:0","tiers":[` + strings.Join(tiers, ",") + `],"rtk":{"enabled":true,"min_bytes":500,"max_bytes":10485760},"cache":{"enabled":true,"max_entries":64,"ttl_seconds":3600,"prefix_order":false}}`
}

func mockServers(t testing.TB, names ...string) map[string]*mock.Server {
	t.Helper()
	out := make(map[string]*mock.Server, len(names))
	for _, name := range names {
		s, err := mock.New(name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		out[name] = s
	}
	return out
}

func chatBody(stream bool, toolContent string) []byte {
	if toolContent == "" {
		if stream {
			return []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
		}
		return []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	}
	content, _ := json.Marshal(toolContent)
	doc := `{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":` + string(content) + `}]}]}`
	if stream {
		doc = strings.Replace(doc, `"model":"m"`, `"model":"m","stream":true`, 1)
	}
	return []byte(doc)
}

func post(t testing.TB, url, path string, body []byte) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Post(url+path, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, data
}

func get(t testing.TB, url, path string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(url + path)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, data
}

func routerStatus(t *testing.T, base string) []router.Status {
	t.Helper()
	_, data := get(t, base, "/v1/status")
	var out struct {
		Providers []router.Status `json:"providers"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("status parse: %v", err)
	}
	return out.Providers
}

func TestFailoverOrder(t *testing.T) {
	m := mockServers(t, "a", "b", "c")
	base, _ := testEnv(t, buildMockConfig(t, "openai", m))
	m["a"].SetFail(500)
	m["b"].SetFail(500)
	resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 from c after failover, got %d: %s", resp.StatusCode, data)
	}
	if a, b, c := m["a"].Requests(), m["b"].Requests(), m["c"].Requests(); a != 1 || b != 1 || c != 1 {
		t.Fatalf("expected one attempt each (no same-candidate 5xx retry), got a=%d b=%d c=%d", a, b, c)
	}
	if got := resp.Header.Get("X-Llrouter-Provider"); got != "c" {
		t.Fatalf("provider = %q, want c", got)
	}
}

func TestFreeVariantFailover(t *testing.T) {
	m := mockServers(t, "paid", "free")
	cfg := `{"listen":"127.0.0.1:0","tiers":[
		{"name":"subscription","providers":[{"name":"paid","kind":"openai","base_url":"` + m["paid"].URL() + `/v1","api_key_env":"TEST_KEY_A","models":["m"]}]},
		{"name":"free","providers":[{"name":"free","kind":"openai","base_url":"` + m["free"].URL() + `/v1","api_key_env":"TEST_KEY_B","models":["m-free"]}]}]}`
	base, _ := testEnv(t, cfg)
	m["paid"].SetFail(500)
	resp, _ := post(t, base, "/v1/chat/completions", chatBody(false, ""))
	if got := resp.Header.Get("X-Llrouter-Free"); got != "m-free" {
		t.Fatalf("X-Llrouter-Free = %q, want m-free", got)
	}
	var sent struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(m["free"].Body(), &sent) != nil || sent.Model != "m-free" {
		t.Fatalf("upstream model = %q, want m-free", sent.Model)
	}
}

func TestFallbackAndClamp(t *testing.T) {
	m := mockServers(t, "pref", "free")
	cfg := `{"listen":"127.0.0.1:0","fallbacks":["free-model"],"tiers":[
		{"name":"subscription","providers":[{"name":"pref","kind":"openai","base_url":"` + m["pref"].URL() + `/v1","api_key_env":"TEST_KEY_A","models":["m"]}]},
		{"name":"free","providers":[{"name":"free","kind":"openai","base_url":"` + m["free"].URL() + `/v1","api_key_env":"TEST_KEY_B","models":["free-model"],"max_tokens":131072}]}]}`
	base, _ := testEnv(t, cfg)
	m["pref"].SetFail(500)
	var doc map[string]any
	_ = json.Unmarshal(chatBody(false, ""), &doc)
	doc["max_tokens"] = 384000
	body, _ := json.Marshal(doc)
	_, _ = post(t, base, "/v1/chat/completions", body)
	var sent struct {
		Model     string `json:"model"`
		MaxTokens int64  `json:"max_tokens"`
	}
	_ = json.Unmarshal(m["free"].Body(), &sent)
	if sent.Model != "free-model" || sent.MaxTokens >= 131072 || sent.MaxTokens < 100000 {
		t.Fatalf("sent model/max_tokens = %q/%d, want free-model/clamped", sent.Model, sent.MaxTokens)
	}
}

func TestFailureEnvelopes(t *testing.T) {
	creditsBody := `{"type":"error","error":{"type":"CreditsError","message":"Insufficient balance"}}`
	for _, tc := range []struct {
		name     string
		fail     int
		failBody string
		want     int
		sub      []string
		retry    string
	}{
		{"server", 503, "", 503, []string{`"provider":"a"`, `"provider":"b"`, `"class":"server"`, `"model":"m"`}, "5"},
		{"client", 400, "", 400, nil, ""},
		{"auth", 401, "", 502, []string{"all_providers_unauthorized"}, ""},
		{"credits", 402, "", 402, []string{"all_providers_insufficient_credits"}, ""},
		{"credits-401", 401, creditsBody, 402, []string{"all_providers_insufficient_credits"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mockServers(t, "a", "b")
			base, _ := testEnv(t, buildMockConfig(t, "openai", m))
			for _, s := range m {
				s.SetFail(tc.fail)
				if tc.failBody != "" {
					s.SetFailBody(tc.failBody)
				}
			}
			resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, tc.want, data)
			}
			for _, sub := range tc.sub {
				if !strings.Contains(string(data), sub) {
					t.Fatalf("body missing %q: %s", sub, data)
				}
			}
			if tc.retry != "" && resp.Header.Get("Retry-After") != tc.retry {
				t.Fatalf("Retry-After = %q, want %q", resp.Header.Get("Retry-After"), tc.retry)
			}
			if got := m["b"].Requests(); tc.name == "client" && got != 0 {
				t.Fatalf("client error must not fail over, b calls=%d", got)
			}
		})
	}
}

func TestCreditsFailoverNoCooldown(t *testing.T) {
	m := mockServers(t, "a", "b")
	base, _ := testEnv(t, buildMockConfig(t, "openai", m))
	m["a"].SetFail(402)
	if resp, _ := post(t, base, "/v1/chat/completions", chatBody(false, "")); resp.StatusCode != 200 {
		t.Fatalf("expected failover to b after 402, got %d", resp.StatusCode)
	}
	m["a"].SetFail(0)
	if resp, _ := post(t, base, "/v1/chat/completions", chatBody(false, "again")); resp.Header.Get("X-Llrouter-Provider") != "a" {
		t.Fatalf("credits must not cooldown, provider = %q", resp.Header.Get("X-Llrouter-Provider"))
	}
}

func TestCacheHitMiss(t *testing.T) {
	m := mockServers(t, "a")
	base, _ := testEnv(t, buildMockConfig(t, "openai", m))
	body := chatBody(false, "")
	resp1, data1 := post(t, base, "/v1/chat/completions", body)
	if resp1.Header.Get("X-Llrouter-Cache") != "miss" {
		t.Fatalf("first call must miss, got %q", resp1.Header.Get("X-Llrouter-Cache"))
	}
	resp2, data2 := post(t, base, "/v1/chat/completions", body)
	if resp2.Header.Get("X-Llrouter-Cache") != "hit" || !bytes.Equal(data1, data2) || m["a"].Requests() != 1 {
		t.Fatalf("second call must hit byte-identically with one upstream call: %q calls=%d", resp2.Header.Get("X-Llrouter-Cache"), m["a"].Requests())
	}
	sbody := chatBody(true, "")
	_, _ = post(t, base, "/v1/chat/completions", sbody)
	resp3, data3 := post(t, base, "/v1/chat/completions", sbody)
	if resp3.Header.Get("X-Llrouter-Cache") != "hit" || m["a"].Requests() != 2 || len(data3) == 0 {
		t.Fatalf("stream replay = %q after %d upstream calls", resp3.Header.Get("X-Llrouter-Cache"), m["a"].Requests())
	}
}

func TestRTKAppliedOnRelay(t *testing.T) {
	m := mockServers(t, "a")
	base, _ := testEnv(t, buildMockConfig(t, "openai", m))
	body := chatBody(false, strings.Repeat("repeated tool line\n", 400))
	_, _ = post(t, base, "/v1/chat/completions", body)
	upstream := m["a"].Body()
	if len(upstream) >= len(body) || !strings.Contains(string(upstream), "repeated") {
		t.Fatalf("RTK must compress the upstream body: %d -> %d", len(body), len(upstream))
	}
}

func TestStreaming(t *testing.T) {
	t.Run("headers and pass-through", func(t *testing.T) {
		m := mockServers(t, "a")
		base, _ := testEnv(t, buildMockConfig(t, "openai", m))
		req, _ := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", bytes.NewReader(chatBody(true, "")))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Anthropic-Beta", "prompt-caching-2024-07-31")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(data), "from-a") || !strings.Contains(string(data), "[DONE]") {
			t.Fatalf("stream = %d %s", resp.StatusCode, data)
		}
		if got := m["a"].Header().Get("Accept"); got != "text/event-stream" {
			t.Fatalf("upstream Accept = %q", got)
		}
	})
	t.Run("upstream 500 fails over", func(t *testing.T) {
		m := mockServers(t, "a", "b")
		base, _ := testEnv(t, buildMockConfig(t, "openai", m))
		m["a"].SetFail(500)
		resp, data := post(t, base, "/v1/chat/completions", chatBody(true, ""))
		if resp.StatusCode != 200 || !strings.Contains(string(data), "from-b") {
			t.Fatalf("expected stream from b, got %d: %s", resp.StatusCode, data)
		}
	})
	t.Run("all 429 surfaces 503", func(t *testing.T) {
		m := mockServers(t, "a", "b")
		base, _ := testEnv(t, buildMockConfig(t, "openai", m))
		m["a"].SetFail(429)
		m["b"].SetFail(429)
		resp, data := post(t, base, "/v1/chat/completions", chatBody(true, ""))
		if resp.StatusCode != 503 || !strings.Contains(string(data), "all_providers_failed") {
			t.Fatalf("expected 503 all_providers_failed, got %d: %s", resp.StatusCode, data)
		}
	})
	t.Run("mid-stream abort does not fail over", func(t *testing.T) {
		m := mockServers(t, "a", "b")
		base, _ := testEnv(t, buildMockConfig(t, "openai", m))
		m["a"].SetAbortMid(true)
		resp, data := post(t, base, "/v1/chat/completions", chatBody(true, ""))
		if resp.StatusCode != 200 || !strings.Contains(string(data), "from-a") || m["b"].Requests() != 0 {
			t.Fatalf("abort = %d %s, b calls=%d", resp.StatusCode, data, m["b"].Requests())
		}
	})
}

func TestRequestHeaders(t *testing.T) {
	m := mockServers(t, "a")
	base, _ := testEnv(t, buildMockConfig(t, "openai", m))
	if resp, _ := post(t, base, "/v1/chat/completions", chatBody(false, "")); resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ct := m["a"].Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("upstream Content-Type = %q", ct)
	}
	t.Setenv("KEY_ENV", "secret")
	h := &Handlers{}
	req, err := h.buildUpstreamRequest(context.Background(), "https://up.example.com/v1", "openai", "/chat/completions",
		[]byte(`{"model":"m"}`), &http.Request{Header: http.Header{"Anthropic-Beta": {"b1"}}}, "KEY_ENV", false)
	if err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("Authorization") != "Bearer secret" || req.Header.Get("Content-Type") != "application/json" ||
		req.Header.Get("Anthropic-Beta") != "b1" || req.Header.Get("Accept") != "" {
		t.Fatalf("upstream headers = %v", req.Header)
	}
}

func TestModelsEndpointIncludesDiscovered(t *testing.T) {
	t.Setenv("TEST_KEY_A", "test-key-a")
	m := mockServers(t, "a")
	m["a"].SetModels([]string{"m", "m2"})
	base, h, _ := serveGateway(t, loadTestStore(t, buildMockConfig(t, "openai", m)))
	h.Router.DiscoverModels(nil, nil)
	_, data := get(t, base, "/v1/models")
	if !strings.Contains(string(data), `"a/m"`) || !strings.Contains(string(data), `"a/m2"`) {
		t.Fatalf("models = %s", data)
	}
}

func TestUnavailableModelAndCooldown(t *testing.T) {
	m := mockServers(t, "a")
	cfg := strings.Replace(buildMockConfig(t, "openai", m), `"tiers":[`, `"forward_unknown":false,"tiers":[`, 1)
	base, _ := testEnv(t, cfg)
	body := bytes.Replace(chatBody(false, ""), []byte(`"m"`), []byte(`"no-such-model"`), 1)
	if resp, data := post(t, base, "/v1/chat/completions", body); resp.StatusCode != 503 || !strings.Contains(string(data), "model_not_found") {
		t.Fatalf("missing model = %d %s", resp.StatusCode, data)
	}
	m["a"].SetFail(500)
	for _, b := range [][]byte{chatBody(false, "unique-0"), chatBody(false, "unique-1")} {
		_, _ = post(t, base, "/v1/chat/completions", b)
	}
	resp, data := post(t, base, "/v1/chat/completions", chatBody(false, "final"))
	if resp.StatusCode != 503 || !strings.Contains(string(data), "providers_unavailable") || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("cooldown = %d %q %s", resp.StatusCode, resp.Header.Get("Retry-After"), data)
	}
}
