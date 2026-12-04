package tests

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestHTTP covers the gateway's user-visible HTTP contract on one boot:
// health, discovery, all four dialects, cache, failover, exhaustion,
// status/metrics/usage, 404, the UI, and its loopback guard.
func TestHTTP(t *testing.T) {
	g := start(t, opts{providers: []string{"a", "b"}})

	code, body, _ := g.get(t, "/healthz", nil)
	want(t, code, 200, body)
	if !strings.Contains(string(body), "ok") {
		t.Fatalf("healthz = %q", body)
	}

	code, body, _ = g.get(t, "/v1/models", nil)
	want(t, code, 200, body)
	var models struct {
		Data []struct{ ID string } `json:"data"`
	}
	if err := json.Unmarshal(body, &models); err != nil {
		t.Fatalf("models: %v (%s)", err, body)
	}
	seen := map[string]bool{}
	for _, m := range models.Data {
		seen[m.ID] = true
	}
	for _, id := range []string{"a/m", "b/m"} {
		if !seen[id] {
			t.Errorf("model %q missing from /v1/models, got %v", id, seen)
		}
	}

	code, body, hdr := g.post(t, "/v1/chat/completions", chat(false, "hello"), nil)
	want(t, code, 200, body)
	if !strings.Contains(string(body), "mock response from a") || hdr.Get("X-Llrouter-Provider") != "a" {
		t.Fatalf("chat did not come from a: provider=%q body=%s", hdr.Get("X-Llrouter-Provider"), body)
	}

	code, body, _ = g.post(t, "/v1/chat/completions", chat(true, "stream"), map[string]string{"Accept": "text/event-stream"})
	want(t, code, 200, body)
	if !strings.Contains(string(body), "data:") || !strings.Contains(string(body), "[DONE]") {
		t.Fatalf("stream is not terminated SSE: %s", body)
	}

	code, body, _ = g.post(t, "/v1/responses", map[string]any{"model": "m", "input": "hello"}, nil)
	want(t, code, 200, body)
	if obj, _ := decode(t, body)["object"].(string); obj != "response" {
		t.Fatalf("responses object = %q: %s", obj, body)
	}

	// Cache: identical non-streaming request misses, then hits untouched.
	_, first, h1 := g.post(t, "/v1/chat/completions", chat(false, "cache-me"), nil)
	if h1.Get("X-Llrouter-Cache") != "miss" {
		t.Fatalf("first cache header = %q, want miss", h1.Get("X-Llrouter-Cache"))
	}
	n := g.Mocks["a"].Requests()
	_, second, h2 := g.post(t, "/v1/chat/completions", chat(false, "cache-me"), nil)
	if h2.Get("X-Llrouter-Cache") != "hit" || string(first) != string(second) || g.Mocks["a"].Requests() != n {
		t.Fatalf("cache miss/hit failed: header=%q same=%v upstream %d->%d",
			h2.Get("X-Llrouter-Cache"), string(first) == string(second), n, g.Mocks["a"].Requests())
	}

	// Failover: provider a is first and down, so b serves.
	g.Mocks["a"].SetFail(500)
	code, body, hdr = g.post(t, "/v1/chat/completions", chat(false, "failover"), nil)
	want(t, code, 200, body)
	if !strings.Contains(string(body), "mock response from b") || hdr.Get("X-Llrouter-Provider") != "b" {
		t.Fatalf("failover did not reach b: provider=%q body=%s", hdr.Get("X-Llrouter-Provider"), body)
	}
	if g.Mocks["a"].Requests() == 0 {
		t.Fatal("provider a was never tried before failover")
	}

	// Exhaustion: 503 names attempts and tells the client when to retry.
	g.Mocks["b"].SetFail(500)
	code, body, hdr = g.post(t, "/v1/chat/completions", chat(false, "all-down"), nil)
	want(t, code, 503, body)
	if !strings.Contains(string(body), `"attempts"`) || hdr.Get("Retry-After") == "" {
		t.Fatalf("all-down body/header incomplete: retry=%q body=%s", hdr.Get("Retry-After"), body)
	}

	code, body, _ = g.get(t, "/v1/status", nil)
	want(t, code, 200, body)
	status := decode(t, body)
	provs, _ := status["providers"].([]any)
	if len(provs) != 2 || status["uptime_seconds"] == nil {
		t.Fatalf("status shape = %s", body)
	}
	pa, _ := provs[0].(map[string]any)
	if pa["name"] != "a" || pa["tier"] != "e2e" || pa["kind"] != "openai" {
		t.Fatalf("status provider shape = %v", pa)
	}

	code, body, _ = g.get(t, "/metrics", nil)
	want(t, code, 200, body)
	for _, key := range []string{"routre_requests_total", "routre_uptime_seconds", "routre_cache_misses_total"} {
		if !strings.Contains(string(body), key) {
			t.Errorf("/metrics missing %q", key)
		}
	}

	code, body, _ = g.get(t, "/v1/usage", nil)
	want(t, code, 200, body)
	if rows, _ := decode(t, body)["rows"].([]any); len(rows) == 0 {
		t.Fatalf("usage ledger empty: %s", body)
	}

	code, body, _ = g.get(t, "/v1/nope", nil)
	want(t, code, 404, body)
	if decode(t, body)["error"] == nil {
		t.Fatalf("404 has no error envelope: %s", body)
	}

	code, body, _ = g.get(t, "/ui", nil)
	want(t, code, 200, body)
	if !strings.Contains(string(body), "<html") {
		t.Fatalf("/ui is not HTML")
	}
	code, body, _ = g.get(t, "/ui/api/config", nil)
	want(t, code, 200, body)
	if decode(t, body)["tiers"] == nil {
		t.Fatalf("/ui/api/config missing tiers: %s", body)
	}
	code, _, _ = g.get(t, "/ui", map[string]string{"Host": "evil.example"})
	want(t, code, 403, nil)
	code, _, _ = g.get(t, "/ui/api/config", map[string]string{"Origin": "https://evil.example"})
	want(t, code, 403, nil)
}

// TestAnthropicMessages covers the Claude Code dialect against an
// Anthropic-kind upstream, including SSE framing.
func TestAnthropicMessages(t *testing.T) {
	g := start(t, opts{providers: []string{"a"}, kind: "anthropic"})
	body := map[string]any{
		"model": "m", "max_tokens": 32, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
	}
	code, out, _ := g.post(t, "/v1/messages", body, map[string]string{"Accept": "text/event-stream"})
	want(t, code, 200, out)
	for _, frame := range []string{"message_start", "content_block_delta", "message_stop"} {
		if !strings.Contains(string(out), frame) {
			t.Errorf("/v1/messages missing %q: %s", frame, out)
		}
	}
}

// TestAuth covers the optional shared secret: API calls need it, probes and
// the local UI stay open.
func TestAuth(t *testing.T) {
	g := start(t, opts{providers: []string{"a"}, auth: true})
	code, _, _ := g.post(t, "/v1/chat/completions", chat(false, "no-key"), nil)
	want(t, code, 401, nil)
	code, body, _ := g.post(t, "/v1/chat/completions", chat(false, "key"),
		map[string]string{"X-Routre-Key": "e2e-secret"})
	want(t, code, 200, body)
	for _, path := range []string{"/healthz", "/metrics", "/ui"} {
		code, body, _ = g.get(t, path, nil)
		want(t, code, 200, body)
	}
	code, body, _ = g.get(t, "/ui/api/config", nil)
	want(t, code, 200, body)
	decode(t, body)
}

// TestCLI covers the operator-facing commands against the same config.
func TestCLI(t *testing.T) {
	g := start(t, opts{providers: []string{"a", "b"}})
	if out, err := g.run(t, "version"); err != nil || !strings.Contains(out, "routre") {
		t.Fatalf("version: %v %q", err, out)
	}
	out, err := g.run(t, "check")
	if err != nil || !strings.Contains(out, "config OK") || !strings.Contains(out, "provider a") {
		t.Fatalf("check: %v\n%s", err, out)
	}
	if _, err := g.run(t, "not-a-command"); err == nil {
		t.Fatal("unknown subcommand exited 0")
	}

	g.post(t, "/v1/chat/completions", chat(false, "cli"), nil)
	out, err = g.run(t, "list", "-json", "-url", g.Base)
	if err != nil {
		t.Fatalf("list: %v\n%s", err, out)
	}
	var doc struct {
		Source    struct{ Live bool } `json:"source"`
		Providers []struct {
			Name   string
			Models []string
		} `json:"providers"`
		Ledger []any          `json:"ledger"`
		Totals map[string]any `json:"totals"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("list -json: %v\n%s", err, out)
	}
	if !doc.Source.Live || len(doc.Providers) != 2 || len(doc.Ledger) == 0 || doc.Totals == nil {
		t.Fatalf("list -json shape/state = %+v", doc)
	}
}
