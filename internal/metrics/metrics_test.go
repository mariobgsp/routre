package metrics

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func prom(m *Metrics) string {
	var b bytes.Buffer
	m.WriteProm(&b)
	return b.String()
}

func TestPrometheus(t *testing.T) {
	m := New()
	m.Request("codex", "p", "m", "ok")
	m.Request("codex", "p", "m", "ok")
	m.Failure("p", "server")
	m.CacheHit()
	m.CacheMissReason("absent")
	m.CacheCaptureSkipped("truncated")
	m.RTKSaved(150)
	m.RTKApplied()
	m.RTKPartial()
	m.CacheRead("anthropic", 20)
	m.CacheRead("openai", 30)
	m.CacheCreation("anthropic", 10)
	out := prom(m)
	for _, want := range []string{
		`routre_requests_total{client="codex",provider="p",model="m",class="ok"} 2`,
		`routre_upstream_failures_total{provider="p",class="server"} 1`,
		`routre_cache_misses_by_reason_total{reason="absent"} 1`,
		"routre_rtk_saved_tokens_total 150",
		`routre_cache_capture_skipped_total{reason="truncated"} 1`,
		`routre_cache_creation_tokens_total{provider="anthropic"} 10`,
		`routre_cache_savings_tokens_total{provider="anthropic"} 16`,
		`routre_cache_savings_tokens_total{provider="openai"} 27`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q\n%s", want, out)
		}
	}
	if out := prom(New()); !strings.Contains(out, "routre_cache_hit_ratio 0") || strings.Contains(out, "routre_requests_total{") {
		t.Fatalf("idle output:\n%s", out)
	}
}

func TestModelLabelCap(t *testing.T) {
	m := New()
	m.SetReservedModels([]string{"real-model"})
	for i := 0; i < 600; i++ {
		m.Request("c", "p", fmt.Sprintf("model-%d", i), "ok")
	}
	m.Request("c", "p", "real-model", "ok")
	m.mu.Lock()
	defer m.mu.Unlock()
	models := map[string]bool{}
	for k := range m.req {
		models[strings.Split(k, "|")[2]] = true
	}
	if !models["_other"] || !models["real-model"] || len(models) > maxModelLabels+2 {
		t.Fatalf("cap: other=%v real=%v labels=%d", models["_other"], models["real-model"], len(models))
	}
}

func TestCountersPersistence(t *testing.T) {
	m := New()
	m.CacheHit()
	m.CacheMissReason("absent")
	m.RTKSaved(120)
	m.CacheRead("p", 80)
	m.CacheCaptureSkipped("truncated")
	path := filepath.Join(t.TempDir(), "counters.json")
	if err := SaveCounters(m, path); err != nil {
		t.Fatal(err)
	}
	c, err := LoadCounters(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.CacheHits != 1 || c.CacheMisses != 1 || c.RTKSavedTokens != 120 || c.CacheReadTokens != 80 {
		t.Fatalf("counters = %+v", c)
	}
	dst := New()
	dst.RestoreCounters(c)
	if dst.CacheHitRatio() != 0.5 || dst.RTKSavedTotal() != 120 {
		t.Fatalf("restored: %+v", dst.SnapshotCounters())
	}
}
