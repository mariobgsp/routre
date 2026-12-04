package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/mock"
)

// setTestBudgets shrinks the package failover budgets. Tests run sequentially,
// so swapping the package vars is safe; cleanup restores the shipped values.
func setTestBudgets(t *testing.T, candidate, request time.Duration) {
	t.Helper()
	oldC, oldR := candidateFailoverBudget, requestFailoverBudget
	candidateFailoverBudget, requestFailoverBudget = candidate, request
	t.Cleanup(func() { candidateFailoverBudget, requestFailoverBudget = oldC, oldR })
}

// extraCfg builds a one-tier OpenAI-style config for raw upstream URLs.
// The suffix is appended verbatim, e.g. `,"timeouts":{"candidate_seconds":1}`.
func extraCfg(t *testing.T, kind, suffix string, urls ...string) string {
	t.Helper()
	keys := []string{"TEST_KEY_A", "TEST_KEY_B", "TEST_KEY_C"}
	providers := make([]string, 0, len(urls))
	for i, u := range urls {
		base := u
		if kind != "gemini" {
			base += "/v1"
		}
		providers = append(providers, fmt.Sprintf(
			`{"name":"p%d","kind":%q,"base_url":%q,"api_key_env":%q,"models":["m"]}`,
			i, kind, base, keys[i]))
	}
	return `{"listen":"127.0.0.1:0","tiers":[{"name":"t","providers":[` + strings.Join(providers, ",") +
		`]}],"rtk":{"enabled":false},"cache":{"enabled":false}` + suffix + `}`
}

// fixedUpstream answers every request with the same status, headers and body.
func fixedUpstream(t *testing.T, status int, ct, retryAfter, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func hangHeaders(_ http.ResponseWriter, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(2 * time.Second):
	}
}

func bodyFor(model string, stream bool) []byte {
	doc := map[string]any{
		"model":    model,
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
	}
	if stream {
		doc["stream"] = true
	}
	b, _ := json.Marshal(doc)
	return b
}

func mustContain(t *testing.T, data []byte, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !strings.Contains(string(data), sub) {
			t.Fatalf("body missing %q: %s", sub, data)
		}
	}
}

func attemptProviders(t *testing.T, data []byte) []string {
	t.Helper()
	var doc struct {
		Error struct {
			Attempts []struct {
				Provider string `json:"provider"`
				Class    string `json:"class"`
			} `json:"attempts"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("attempts body is not JSON: %v (%s)", err, data)
	}
	out := make([]string, 0, len(doc.Error.Attempts))
	for _, a := range doc.Error.Attempts {
		if a.Provider == "" || a.Class == "" {
			t.Fatalf("attempt entry must name provider and class: %s", data)
		}
		out = append(out, a.Provider)
	}
	return out
}

func TestExtraFailoverBudget(t *testing.T) {
	t.Run("stalled candidate abandoned", func(t *testing.T) {
		setTestBudgets(t, 25*time.Millisecond, 300*time.Millisecond)
		stalled := httptest.NewServer(http.HandlerFunc(hangHeaders))
		t.Cleanup(stalled.Close)
		good := fixedUpstream(t, 200, "application/json", "", `{"id":"ok","object":"chat.completion","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		base, _ := testEnv(t, extraCfg(t, "openai", "", stalled.URL, good))

		start := time.Now()
		resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
		if resp.StatusCode != 200 || resp.Header.Get("X-Llrouter-Provider") != "p1" {
			t.Fatalf("expected 200 from p1 after a header stall, got %d provider=%q: %s",
				resp.StatusCode, resp.Header.Get("X-Llrouter-Provider"), data)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("header stall waited %v; the candidate slice must bound it", elapsed)
		}
	})

	t.Run("all stalled", func(t *testing.T) {
		setTestBudgets(t, 20*time.Millisecond, 100*time.Millisecond)
		a := httptest.NewServer(http.HandlerFunc(hangHeaders))
		t.Cleanup(a.Close)
		b := httptest.NewServer(http.HandlerFunc(hangHeaders))
		t.Cleanup(b.Close)
		base, _ := testEnv(t, extraCfg(t, "openai", "", a.URL, b.URL))

		start := time.Now()
		resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
		if resp.StatusCode != 503 {
			t.Fatalf("two hung providers = %d, want 503: %s", resp.StatusCode, data)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("two hung providers took %v; failover budgets must bound them", elapsed)
		}
	})

	t.Run("all overloaded single round", func(t *testing.T) {
		setTestBudgets(t, 50*time.Millisecond, 300*time.Millisecond)
		var mu sync.Mutex
		calls := map[string]int{}
		overloaded := func(name string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				calls[name]++
				mu.Unlock()
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"message":"model is currently overloaded, try again later"}}`)
			}
		}
		a := httptest.NewServer(overloaded("a"))
		t.Cleanup(a.Close)
		b := httptest.NewServer(overloaded("b"))
		t.Cleanup(b.Close)
		base, _ := testEnv(t, extraCfg(t, "openai", "", a.URL, b.URL))

		start := time.Now()
		resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
		if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" {
			t.Fatalf("all overloaded = %d Retry-After=%q, want 503/1: %s",
				resp.StatusCode, resp.Header.Get("Retry-After"), data)
		}
		if got := attemptProviders(t, data); len(got) != 2 {
			t.Fatalf("attempts = %v, want one per provider: %s", got, data)
		}
		mu.Lock()
		aCalls, bCalls := calls["a"], calls["b"]
		mu.Unlock()
		if aCalls != 1 || bCalls != 1 {
			t.Fatalf("same-candidate retry happened: a=%d b=%d", aCalls, bCalls)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("all-overloaded round slept: %v", elapsed)
		}
	})

	t.Run("budget exhausted", func(t *testing.T) {
		setTestBudgets(t, time.Nanosecond, time.Nanosecond)
		a := fixedUpstream(t, 200, "application/json", "", `{}`)
		b := fixedUpstream(t, 200, "application/json", "", `{}`)
		base, _ := testEnv(t, extraCfg(t, "openai", "", a, b))
		resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
		if resp.StatusCode != 503 {
			t.Fatalf("exhausted budget = %d, want 503: %s", resp.StatusCode, data)
		}
		mustContain(t, data, "failover_budget")
	})
}

func TestExtraAdaptiveExtensionKeepsSlowUpstream(t *testing.T) {
	if candidateFailoverBudget != DefaultCandidateFailoverBudget || requestFailoverBudget != DefaultRequestFailoverBudget {
		t.Fatal("package budgets not at defaults; the adaptive path requires them")
	}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(1200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"slow","object":"chat.completion","choices":[]}`)
	}))
	t.Cleanup(slow.Close)
	base, _ := testEnv(t, extraCfg(t, "openai",
		`,"timeouts":{"candidate_seconds":1,"extension_seconds":1,"header_seconds":2}`, slow.URL))

	start := time.Now()
	resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
	if resp.StatusCode != 200 {
		t.Fatalf("slow-but-alive provider = %d, want 200: %s", resp.StatusCode, data)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("slow provider answered after %v; the extension should have waited past the 1s slice", elapsed)
	}
}

func missingKeyCfg(p0, p1 string) string {
	return `{"listen":"127.0.0.1:0","tiers":[{"name":"t","providers":[` +
		`{"name":"p0","kind":"openai","base_url":"` + p0 + `/v1","api_key_env":"TEST_KEY_MISSING","models":["m"]},` +
		`{"name":"p1","kind":"openai","base_url":"` + p1 + `/v1","api_key_env":"TEST_KEY_B","models":["m"]}` +
		`]}],"rtk":{"enabled":false},"cache":{"enabled":false}}`
}

func TestExtraMissingProviderKey(t *testing.T) {
	t.Run("failover without cooldown", func(t *testing.T) {
		m := mockServers(t, "p0", "p1")
		base, _ := testEnv(t, missingKeyCfg(m["p0"].URL(), m["p1"].URL()))
		resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
		if resp.StatusCode != 200 || resp.Header.Get("X-Llrouter-Provider") != "p1" {
			t.Fatalf("missing key failover = %d provider=%q: %s",
				resp.StatusCode, resp.Header.Get("X-Llrouter-Provider"), data)
		}
		if n := m["p0"].Requests(); n != 0 {
			t.Fatalf("keyless provider was contacted %d times", n)
		}
		for _, s := range routerStatus(t, base) {
			if s.Provider == "p0" && (s.Failures != 0 || s.CooldownRemaining != 0) {
				t.Fatalf("missing key must not cool down p0: %+v", s)
			}
		}
	})

	t.Run("streaming failover", func(t *testing.T) {
		m := mockServers(t, "p0", "p1")
		base, _ := testEnv(t, missingKeyCfg(m["p0"].URL(), m["p1"].URL()))
		resp, data := post(t, base, "/v1/chat/completions", chatBody(true, ""))
		if resp.StatusCode != 200 {
			t.Fatalf("streaming missing key failover = %d: %s", resp.StatusCode, data)
		}
		mustContain(t, data, "from-p1")
		if m["p0"].Requests() != 0 || m["p1"].Requests() != 1 {
			t.Fatalf("upstream calls p0=%d p1=%d, want 0/1", m["p0"].Requests(), m["p1"].Requests())
		}
	})

	t.Run("all missing", func(t *testing.T) {
		m := mockServers(t, "p0", "p1")
		cfg := `{"listen":"127.0.0.1:0","tiers":[{"name":"t","providers":[` +
			`{"name":"p0","kind":"openai","base_url":"` + m["p0"].URL() + `/v1","api_key_env":"TEST_KEY_MISSING","models":["m"]},` +
			`{"name":"p1","kind":"openai","base_url":"` + m["p1"].URL() + `/v1","api_key_env":"TEST_KEY_MISSING","models":["m"]}` +
			`]}],"rtk":{"enabled":false},"cache":{"enabled":false}}`
		base, _ := testEnv(t, cfg)
		for _, stream := range []bool{false, true} {
			resp, data := post(t, base, "/v1/chat/completions", chatBody(stream, ""))
			if resp.StatusCode != 503 {
				t.Fatalf("all keys missing stream=%v = %d, want 503: %s", stream, resp.StatusCode, data)
			}
			mustContain(t, data, `"class":"config"`, "TEST_KEY_MISSING")
			if strings.Contains(string(data), "model_not_found") {
				t.Fatalf("key typo rendered as model_not_found: %s", data)
			}
		}
		if m["p0"].Requests() != 0 || m["p1"].Requests() != 0 {
			t.Fatalf("providers contacted without keys: p0=%d p1=%d", m["p0"].Requests(), m["p1"].Requests())
		}
	})
}

func unknownCfg(t *testing.T, forward bool, ms ...*mock.Server) string {
	t.Helper()
	keys := []string{"TEST_KEY_A", "TEST_KEY_B", "TEST_KEY_C"}
	providers := make([]string, 0, len(ms))
	for i, m := range ms {
		providers = append(providers, `{"name":"`+m.Name+`","kind":"openai","base_url":"`+m.URL()+
			`/v1","api_key_env":"`+keys[i]+`","models":["m"]}`)
	}
	return `{"listen":"127.0.0.1:0","tiers":[{"name":"t","providers":[` + strings.Join(providers, ",") +
		`]}],"rtk":{"enabled":false},"cache":{"enabled":false},"forward_unknown":` + fmt.Sprint(forward) + `}`
}

func TestExtraForwardUnknown(t *testing.T) {
	t.Run("strict rejects unlisted", func(t *testing.T) {
		m := mockServers(t, "a")
		base, _ := testEnv(t, unknownCfg(t, false, m["a"]))
		resp, data := post(t, base, "/v1/chat/completions", bodyFor("future-x", false))
		if resp.StatusCode != 503 || !strings.Contains(string(data), "model_not_found") {
			t.Fatalf("strict unknown model = %d: %s", resp.StatusCode, data)
		}
		if n := m["a"].Requests(); n != 0 {
			t.Fatalf("strict mode contacted upstream %d times", n)
		}
	})

	t.Run("wildcard forwards unlisted", func(t *testing.T) {
		m := mockServers(t, "a")
		base, _ := testEnv(t, unknownCfg(t, true, m["a"]))
		resp, data := post(t, base, "/v1/chat/completions", bodyFor("future-x", false))
		if resp.StatusCode != 200 {
			t.Fatalf("wildcard unknown model = %d: %s", resp.StatusCode, data)
		}
		mustContain(t, data, "mock-a")
		if n := m["a"].Requests(); n != 1 {
			t.Fatalf("wildcard upstream calls = %d, want 1", n)
		}
	})

	t.Run("listed cooling model is not wildcarded", func(t *testing.T) {
		m := mockServers(t, "a", "b")
		providers := `{"name":"a","kind":"openai","base_url":"` + m["a"].URL() + `/v1","api_key_env":"TEST_KEY_A","models":["m"]},` +
			`{"name":"b","kind":"openai","base_url":"` + m["b"].URL() + `/v1","api_key_env":"TEST_KEY_B","models":["other"]}`
		cfg := `{"listen":"127.0.0.1:0","tiers":[{"name":"t","providers":[` + providers +
			`]}],"rtk":{"enabled":false},"cache":{"enabled":false},"forward_unknown":true}`
		base, _ := testEnv(t, cfg)
		m["a"].SetFail(500)
		for i := 0; i < 2; i++ {
			_, _ = post(t, base, "/v1/chat/completions", bodyFor("m", false))
		}
		resp, data := post(t, base, "/v1/chat/completions", bodyFor("m", false))
		if resp.StatusCode != 503 || !strings.Contains(string(data), "providers_unavailable") {
			t.Fatalf("cooling listed model = %d: %s", resp.StatusCode, data)
		}
		if resp.Header.Get("Retry-After") == "" {
			t.Fatal("providers_unavailable must carry Retry-After")
		}
		if n := m["b"].Requests(); n != 0 {
			t.Fatalf("non-advertising provider got %d wildcard requests", n)
		}
	})
}

func TestExtraPassthrough(t *testing.T) {
	const passBody = `{"error":{"message":"maximum context length is 1048576 tokens","type":"invalid_request_error"}}`

	t.Run("client error verbatim", func(t *testing.T) {
		up := fixedUpstream(t, http.StatusBadRequest, "application/json", "7", passBody)
		base, _ := testEnv(t, extraCfg(t, "openai", "", up))
		for _, stream := range []bool{false, true} {
			resp, data := post(t, base, "/v1/chat/completions", chatBody(stream, ""))
			if resp.StatusCode != http.StatusBadRequest || string(data) != passBody {
				t.Fatalf("stream=%v passthrough = %d %q", stream, resp.StatusCode, data)
			}
			if resp.Header.Get("X-Routre-Model") != "m" || resp.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("stream=%v headers = %v", stream, resp.Header)
			}
			if resp.Header.Get("Retry-After") != "7" || resp.Header.Get("cooldown_seconds") != "7" {
				t.Fatalf("stream=%v retry headers = %v", stream, resp.Header)
			}
		}
	})

	t.Run("empty success body", func(t *testing.T) {
		up := fixedUpstream(t, http.StatusOK, "application/json", "", "")
		base, _ := testEnv(t, extraCfg(t, "openai", "", up))
		resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
		if resp.StatusCode != http.StatusOK || len(data) != 0 {
			t.Fatalf("empty upstream body = %d %q, want 200 with empty body", resp.StatusCode, data)
		}
	})
}

func responsesCfg(t *testing.T, kind string, m *mock.Server) string {
	t.Helper()
	return `{"listen":"127.0.0.1:0","tiers":[{"name":"t","providers":[{"name":"a","kind":"` + kind +
		`","base_url":"` + m.URL() + `/v1","api_key_env":"TEST_KEY_A","models":["m"]}]}],` +
		`"rtk":{"enabled":false},"cache":{"enabled":false}}`
}

func TestExtraResponses(t *testing.T) {
	t.Run("non-streaming translated and wrapped", func(t *testing.T) {
		m := mockServers(t, "a")
		base, _ := testEnv(t, responsesCfg(t, "openai", m["a"]))
		body := `{"model":"m","instructions":"Be terse","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}],"max_output_tokens":200}`
		resp, data := post(t, base, "/v1/responses", []byte(body))
		if resp.StatusCode != 200 {
			t.Fatalf("responses status = %d: %s", resp.StatusCode, data)
		}
		var chat struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
			Messages  []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(m["a"].Body(), &chat); err != nil {
			t.Fatalf("upstream is not chat JSON: %v (%s)", err, m["a"].Body())
		}
		if chat.Model != "m" || chat.MaxTokens == 0 || len(chat.Messages) != 2 ||
			chat.Messages[0].Role != "system" || chat.Messages[1].Role != "user" {
			t.Fatalf("translated upstream = %+v (%s)", chat, m["a"].Body())
		}
		var env struct {
			Object string `json:"object"`
			Status string `json:"status"`
			Output []struct {
				Type    string `json:"type"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		}
		if err := json.Unmarshal(data, &env); err != nil {
			t.Fatalf("response is not a Responses envelope: %v (%s)", err, data)
		}
		if env.Object != "response" || env.Status != "completed" || len(env.Output) != 1 ||
			env.Output[0].Type != "message" || len(env.Output[0].Content) == 0 ||
			!strings.Contains(env.Output[0].Content[0].Text, "mock response") {
			t.Fatalf("wrapped response = %+v (%s)", env, data)
		}
	})

	t.Run("streaming event sequence", func(t *testing.T) {
		m := mockServers(t, "a")
		m["a"].SetStream(true)
		base, _ := testEnv(t, responsesCfg(t, "openai", m["a"]))
		resp, data := post(t, base, "/v1/responses",
			[]byte(`{"model":"m","input":"hello","stream":true}`))
		if resp.StatusCode != 200 {
			t.Fatalf("responses stream status = %d: %s", resp.StatusCode, data)
		}
		mustContain(t, data, "response.created", "response.in_progress",
			"response.output_text.delta", "response.completed", "[DONE]",
			`"output_tokens":8`, `"status":"completed"`)
	})

	t.Run("anthropic and gemini rejected without relay", func(t *testing.T) {
		for _, kind := range []string{"anthropic", "gemini"} {
			m := mockServers(t, kind)
			base, _ := testEnv(t, responsesCfg(t, kind, m[kind]))
			resp, data := post(t, base, "/v1/responses", []byte(`{"model":"m","input":"hi"}`))
			if resp.StatusCode < 400 || resp.StatusCode >= 500 {
				t.Fatalf("%s Responses = %d, want a 4xx rejection: %s", kind, resp.StatusCode, data)
			}
			if n := m[kind].Requests(); n != 0 {
				t.Fatalf("%s upstream received %d Responses relays", kind, n)
			}
		}
	})
}

func TestExtraGeminiNonStreaming(t *testing.T) {
	m := mockServers(t, "g")
	m["g"].SetGemini(true)
	cfg := `{"listen":"127.0.0.1:0","tiers":[{"name":"t","providers":[{"name":"g","kind":"gemini","base_url":"` +
		m["g"].URL() + `","api_key_env":"TEST_KEY_A","models":["m"]}]}],"rtk":{"enabled":false},"cache":{"enabled":false}}`
	base, _ := testEnv(t, cfg)
	resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
	if resp.StatusCode != 200 {
		t.Fatalf("gemini relay = %d: %s", resp.StatusCode, data)
	}
	var doc struct {
		Object  string `json:"object"`
		Choices []struct {
			Message      struct{ Content string } `json:"message"`
			FinishReason string                   `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("gemini response not JSON: %v (%s)", err, data)
	}
	if doc.Object != "chat.completion" || len(doc.Choices) != 1 ||
		!strings.Contains(doc.Choices[0].Message.Content, "gemini response") ||
		doc.Choices[0].FinishReason != "stop" || doc.Usage.PromptTokens != 10 {
		t.Fatalf("translated gemini response = %+v (%s)", doc, data)
	}
}

func TestExtraStreamClientErrors(t *testing.T) {
	const contextBody = `{"error":{"message":"This model's maximum context length is 1048576 tokens","type":"invalid_request_error"}}`

	t.Run("upstream 4xx surfaces", func(t *testing.T) {
		m := mockServers(t, "a")
		m["a"].SetFail(http.StatusBadRequest)
		m["a"].SetFailBody(contextBody)
		base, _ := testEnv(t, buildMockConfig(t, "openai", m))
		resp, data := post(t, base, "/v1/chat/completions", chatBody(true, ""))
		if resp.StatusCode != http.StatusBadRequest || string(data) != contextBody {
			t.Fatalf("streaming 400 = %d %q", resp.StatusCode, data)
		}
		if resp.Header.Get("Retry-After") != "" {
			t.Fatalf("client error advertised Retry-After: %v", resp.Header)
		}
	})

	t.Run("all failed carries attempts", func(t *testing.T) {
		m := mockServers(t, "a", "b")
		m["a"].SetFail(http.StatusServiceUnavailable)
		m["a"].SetFailBody(`{"error":{"message":"overloaded"}}`)
		m["b"].SetFail(http.StatusServiceUnavailable)
		m["b"].SetFailBody(`{"error":{"message":"overloaded"}}`)
		base, _ := testEnv(t, buildMockConfig(t, "openai", m))
		resp, data := post(t, base, "/v1/chat/completions", chatBody(true, ""))
		if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" {
			t.Fatalf("all-failed stream = %d Retry-After=%q: %s",
				resp.StatusCode, resp.Header.Get("Retry-After"), data)
		}
		if got := attemptProviders(t, data); len(got) != 2 {
			t.Fatalf("attempts = %v, want 2: %s", got, data)
		}
	})

	t.Run("client disconnect does not panic or cache", func(t *testing.T) {
		m := mockServers(t, "a")
		t.Setenv("TEST_KEY_A", "test-key-a")
		base, h, _ := serveGateway(t, loadTestStore(t, buildMockConfig(t, "openai", m)))
		req := Request{Body: chatBody(true, ""), Path: "/v1/chat/completions", Header: http.Header{}}
		// Writing to a gone client must not panic. The returned error may carry
		// the already-written outcome; only the absence of a panic matters here.
		_, _ = h.pipeline.Stream(context.Background(), req, &failWriter{header: make(http.Header)})
		resp, data := post(t, base, "/v1/chat/completions", chatBody(true, ""))
		if resp.StatusCode != 200 || !strings.Contains(string(data), "from-a") {
			t.Fatalf("post-disconnect stream = %d: %s", resp.StatusCode, data)
		}
		if resp.Header.Get("X-Llrouter-Cache") == "hit" {
			t.Fatal("an aborted stream must never populate the replay cache")
		}
		if n := m["a"].Requests(); n != 2 {
			t.Fatalf("upstream calls = %d, want 2 (aborted stream not replayed)", n)
		}
	})
}

type failWriter struct{ header http.Header }

func (f *failWriter) Header() http.Header       { return f.header }
func (f *failWriter) WriteHeader(int)           {}
func (f *failWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }
func (f *failWriter) Flush()                    {}

func TestExtraAuthRefresh(t *testing.T) {
	m := mockServers(t, "a")
	t.Setenv("ROT_KEY", "old-secret")
	cfgPath := writeConfigFile(t, `{"listen":"127.0.0.1:0","tiers":[{"name":"t","providers":[{"name":"a","kind":"openai","base_url":"`+
		m["a"].URL()+`/v1","api_key_env":"ROT_KEY","models":["m"]}]}],"rtk":{"enabled":false},"cache":{"enabled":false}}`)
	if err := os.WriteFile(config.EnvFilePath(cfgPath), []byte("ROT_KEY=new-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := config.NewStore(cfgPath)
	if err := st.Load(); err != nil {
		t.Fatalf("config load: %v", err)
	}
	base, _, _ := serveGateway(t, st)
	m["a"].SetFailOnce(http.StatusUnauthorized)

	resp, data := post(t, base, "/v1/chat/completions", chatBody(false, ""))
	if resp.StatusCode != 200 {
		t.Fatalf("refresh retry = %d: %s", resp.StatusCode, data)
	}
	if resp.Header.Get("X-Llrouter-Provider") != "a" || m["a"].Requests() != 2 {
		t.Fatalf("refresh retry provider=%q calls=%d, want a/2",
			resp.Header.Get("X-Llrouter-Provider"), m["a"].Requests())
	}
	if got := m["a"].Header().Get("Authorization"); got != "Bearer new-secret" {
		t.Fatalf("retry did not use the refreshed key: %q", got)
	}
	for _, s := range routerStatus(t, base) {
		if s.Provider == "a" && s.CooldownRemaining != 0 {
			t.Fatalf("recovered key must not cool down: %+v", s)
		}
	}
}

func TestExtraStreamingCache(t *testing.T) {
	t.Run("replay is byte-identical", func(t *testing.T) {
		m := mockServers(t, "a")
		base, _ := testEnv(t, buildMockConfig(t, "openai", m))
		body := chatBody(true, "")
		resp1, data1 := post(t, base, "/v1/chat/completions", body)
		resp2, data2 := post(t, base, "/v1/chat/completions", body)
		if resp1.StatusCode != 200 || resp2.StatusCode != 200 {
			t.Fatalf("stream statuses = %d/%d", resp1.StatusCode, resp2.StatusCode)
		}
		if resp2.Header.Get("X-Llrouter-Cache") != "hit" || string(data1) != string(data2) {
			t.Fatalf("replay cache = %q byte-equal=%v", resp2.Header.Get("X-Llrouter-Cache"), string(data1) == string(data2))
		}
		if n := m["a"].Requests(); n != 1 {
			t.Fatalf("upstream calls = %d, want 1", n)
		}
	})

	t.Run("aborted stream is not cached", func(t *testing.T) {
		m := mockServers(t, "a")
		m["a"].SetAbortMid(true)
		base, _ := testEnv(t, buildMockConfig(t, "openai", m))
		body := chatBody(true, "")
		resp1, data1 := post(t, base, "/v1/chat/completions", body)
		if resp1.StatusCode != 200 || !strings.Contains(string(data1), "from-a") {
			t.Fatalf("aborted stream = %d: %s", resp1.StatusCode, data1)
		}
		resp2, _ := post(t, base, "/v1/chat/completions", body)
		if resp2.Header.Get("X-Llrouter-Cache") == "hit" {
			t.Fatal("aborted stream was cached")
		}
		if n := m["a"].Requests(); n != 2 {
			t.Fatalf("upstream calls = %d, want 2", n)
		}
	})
}

func TestExtraPromptCacheInjection(t *testing.T) {
	body := []byte(`{"model":"m","system":"You are helpful.","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled=%v", enabled), func(t *testing.T) {
			m := mockServers(t, "a")
			cfg := `{"listen":"127.0.0.1:0","tiers":[{"name":"t","providers":[{"name":"a","kind":"anthropic","base_url":"` +
				m["a"].URL() + `/v1","api_key_env":"TEST_KEY_A","models":["m"]}]}],"rtk":{"enabled":false},` +
				`"cache":{"enabled":true,"prefix_order":false,"prompt_cache":` + fmt.Sprint(enabled) + `}}`
			base, _ := testEnv(t, cfg)
			resp, data := post(t, base, "/v1/messages", body)
			if resp.StatusCode != 200 {
				t.Fatalf("messages status = %d: %s", resp.StatusCode, data)
			}
			var up map[string]any
			if err := json.Unmarshal(m["a"].Body(), &up); err != nil {
				t.Fatalf("upstream body: %v", err)
			}
			if !enabled {
				if strings.Contains(string(m["a"].Body()), "cache_control") {
					t.Fatalf("prompt_cache off injected cache_control: %s", m["a"].Body())
				}
				return
			}
			sys, _ := up["system"].([]any)
			if len(sys) == 0 {
				t.Fatalf("system was not converted to blocks: %s", m["a"].Body())
			}
			first := sys[0].(map[string]any)
			if cc, ok := first["cache_control"].(map[string]any); !ok || cc["type"] != "ephemeral" {
				t.Fatalf("system block lacks cache_control: %+v", first)
			}
			msgs := up["messages"].([]any)
			content := msgs[len(msgs)-1].(map[string]any)["content"].([]any)
			last := content[len(content)-1].(map[string]any)
			if cc, ok := last["cache_control"].(map[string]any); !ok || cc["type"] != "ephemeral" {
				t.Fatalf("last message block lacks cache_control: %+v", last)
			}
		})
	}
}
