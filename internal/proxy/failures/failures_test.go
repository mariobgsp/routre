package failures

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRenderAllFailed(t *testing.T) {
	w := httptest.NewRecorder()
	Render(w, KindAllFailed, "gpt-4", []Outcome{
		{Provider: "a", Kind: "openai", Class: "server", Err: "first 500", Cooldown: 1700 * time.Millisecond},
		{Provider: "a", Kind: "openai", Class: "server", Err: "retry 500", Cooldown: 1700 * time.Millisecond},
		{Provider: "b", Kind: "anthropic", Class: "auth", Err: "key rotated", Cooldown: 30 * time.Second},
		{Provider: "c", Kind: "gemini", Class: "rateLimit"},
	}, 300*time.Millisecond)
	body := w.Body.String()
	if w.Code != 503 || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("status/headers = %d %q %q", w.Code, w.Header().Get("Content-Type"), w.Header().Get("Retry-After"))
	}
	for _, want := range []string{
		`"type":"all_providers_failed"`, `"model":"gpt-4"`, `"provider":"a"`, `"class":"server"`,
		`"error":"retry 500"`, `"cooldown_remaining_seconds":2`, `"cooldown_remaining_seconds":30`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in %s", want, body)
		}
	}
	if strings.Count(body, `"provider":`) != 3 || strings.Contains(body, "first 500") || strings.Contains(body, `"cooldown_remaining_seconds":0`) ||
		strings.Index(body, `"provider":"a"`) > strings.Index(body, `"provider":"b"`) || strings.Index(body, `"provider":"b"`) > strings.Index(body, `"provider":"c"`) {
		t.Fatalf("dedup/order/omission wrong: %s", body)
	}
}

func TestRenderKindsAndRetryFloor(t *testing.T) {
	w := httptest.NewRecorder()
	Render(w, KindProvidersUnavailable, "claude-3", []Outcome{{Provider: "*", Cooldown: 17 * time.Second}}, 300*time.Millisecond)
	body := w.Body.String()
	if !strings.Contains(body, `"type":"providers_unavailable"`) || !strings.Contains(body, `"cooldown_seconds":17`) || strings.Contains(body, `"attempts"`) || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("providers_unavailable body/floor: %s %q", body, w.Header().Get("Retry-After"))
	}
	w = httptest.NewRecorder()
	Render(w, KindModelNotFound, "unknown-model", nil, 0)
	body = w.Body.String()
	if !strings.Contains(body, `"type":"model_not_found"`) || !strings.Contains(body, `"model":"unknown-model"`) ||
		strings.Contains(body, `"attempts"`) || strings.Contains(body, `"cooldown_seconds"`) {
		t.Fatalf("model_not_found body: %s", body)
	}
	raw, h := RenderBody(KindAllFailed, "m", []Outcome{{Provider: "a", Class: "server", Err: "x"}}, 7*time.Second)
	if h.Get("Content-Type") != "application/json" || h.Get("Retry-After") != "7" || !strings.Contains(string(raw), `"type":"all_providers_failed"`) {
		t.Fatalf("RenderBody = %q %v %s", h.Get("Content-Type"), h, raw)
	}
}

func TestRenderHuman(t *testing.T) {
	var buf bytes.Buffer
	RenderHuman(&buf, []Outcome{
		{Provider: "alpha", Kind: "openai"},
		{Provider: "beta", Kind: "anthropic", Class: "auth", Err: "401 bad key"},
		{Provider: "gamma", Kind: "gemini", Class: "rateLimit", Err: "429", Cooldown: 30 * time.Second},
	})
	out := buf.String()
	for _, want := range []string{"alpha", "OK", "beta", "auth", "401 bad key", "gamma", "rateLimit", "429", "cooldown=30s"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
	if strings.Count(out, "\n") != 3 {
		t.Fatalf("want 3 lines: %q", out)
	}
	for _, c := range []struct{ provider, want string }{{"m-free", "free-tier capacity"}, {"paid", "upstream capacity"}} {
		buf.Reset()
		RenderHuman(&buf, []Outcome{{Provider: c.provider, Class: "overloaded"}})
		if !strings.Contains(buf.String(), c.want) || strings.Count(buf.String(), "\n") != 1 {
			t.Fatalf("overloaded summary: %q", buf.String())
		}
	}
	buf.Reset()
	RenderHuman(&buf, nil)
	if buf.Len() != 0 {
		t.Fatalf("empty human render = %q", buf.String())
	}
}
