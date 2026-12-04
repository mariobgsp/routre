package metrics

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type Metrics struct {
	mu             sync.Mutex
	start          time.Time
	req            map[string]int64
	fail           map[string]int64
	cacheH         int64
	cacheM         int64
	cacheMBy       map[string]int64
	rtkSave        int64
	rtkApplied     int64
	rtkPartial     int64
	cacheCapSkip   map[string]int64
	cacheRd        int64
	cacheCr        int64
	cacheCrBy      map[string]int64
	cacheSv        int64
	cacheSvBy      map[string]int64
	discTS         int64
	models         map[string]struct{}
	reservedModels map[string]struct{}
}

const maxModelLabels = 512

func New() *Metrics {
	return &Metrics{start: time.Now(), req: map[string]int64{}, fail: map[string]int64{}, cacheMBy: map[string]int64{},
		cacheCapSkip: map[string]int64{}, cacheCrBy: map[string]int64{}, cacheSvBy: map[string]int64{},
		models: map[string]struct{}{}, reservedModels: map[string]struct{}{}}
}

func (m *Metrics) SetReservedModels(models []string) {
	m.mu.Lock()
	m.reservedModels = make(map[string]struct{}, len(models))
	for _, s := range models {
		if s != "" {
			m.reservedModels[s] = struct{}{}
		}
	}
	m.mu.Unlock()
}

func (m *Metrics) Request(client, provider, model, class string) {
	m.mu.Lock()
	m.req[strings.Join([]string{client, provider, m.modelLabelLocked(model), class}, "|")]++
	m.mu.Unlock()
}

func (m *Metrics) modelLabelLocked(model string) string {
	if model == "" {
		return model
	}
	if _, ok := m.models[model]; ok {
		return model
	}
	if _, reserved := m.reservedModels[model]; reserved {
		m.models[model] = struct{}{}
		return model
	}
	if len(m.models) >= maxModelLabels {
		return "_other"
	}
	m.models[model] = struct{}{}
	return model
}

func (m *Metrics) Failure(provider, class string) {
	m.mu.Lock()
	m.fail[provider+"|"+class]++
	m.mu.Unlock()
}

func (m *Metrics) CacheHit() { m.mu.Lock(); m.cacheH++; m.mu.Unlock() }

func (m *Metrics) CacheMiss() { m.CacheMissReason("") }

func (m *Metrics) CacheMissReason(reason string) {
	m.mu.Lock()
	m.cacheM++
	if reason != "" {
		m.cacheMBy[reason]++
	}
	m.mu.Unlock()
}

func (m *Metrics) RTKPartial() { m.mu.Lock(); m.rtkPartial++; m.mu.Unlock() }

func (m *Metrics) RTKPartialCount() int64 { m.mu.Lock(); defer m.mu.Unlock(); return m.rtkPartial }

func (m *Metrics) CacheCaptureSkipped(reason string) {
	if reason == "" {
		reason = "unknown"
	}
	m.mu.Lock()
	m.cacheCapSkip[reason]++
	m.mu.Unlock()
}

func (m *Metrics) CacheCaptureSkippedByReason() map[string]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copyMap(m.cacheCapSkip)
}
func (m *Metrics) RTKSaved(n int64) { m.mu.Lock(); m.rtkSave += n; m.mu.Unlock() }

func (m *Metrics) RTKApplied() { m.mu.Lock(); m.rtkApplied++; m.mu.Unlock() }

func (m *Metrics) CacheRead(provider string, n int64) {
	m.mu.Lock()
	m.cacheRd += n
	savings := n * 9 / 10
	m.cacheSv += savings
	m.cacheSvBy[provider] += savings
	m.mu.Unlock()
}

func (m *Metrics) CacheCreation(provider string, n int64) {
	m.mu.Lock()
	m.cacheCr += n
	m.cacheCrBy[provider] += n
	if n > 0 {
		m.cacheSvBy[provider] -= n / 4
	}
	m.mu.Unlock()
}

func labeled(w io.Writer, name, label string, m map[string]int64) {
	for _, k := range sortedKeys(m) {
		fmt.Fprintf(w, "%s{%s=%q} %d\n", name, label, k, m[k])
	}
}

func (m *Metrics) WriteProm(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fmt.Fprintf(w, "routre_uptime_seconds %d\n", int64(time.Since(m.start).Seconds()))
	for _, k := range sortedKeys(m.req) {
		p := strings.Split(k, "|")
		fmt.Fprintf(w, "routre_requests_total{client=%q,provider=%q,model=%q,class=%q} %d\n", p[0], p[1], p[2], p[3], m.req[k])
	}
	for _, k := range sortedKeys(m.fail) {
		p := strings.Split(k, "|")
		fmt.Fprintf(w, "routre_upstream_failures_total{provider=%q,class=%q} %d\n", p[0], p[1], m.fail[k])
	}
	fmt.Fprintf(w, "routre_cache_hits_total %d\nroutre_cache_misses_total %d\n", m.cacheH, m.cacheM)
	labeled(w, "routre_cache_misses_by_reason_total", "reason", m.cacheMBy)
	if total := m.cacheH + m.cacheM; total > 0 {
		fmt.Fprintf(w, "routre_cache_hit_ratio %.4f\n", float64(m.cacheH)/float64(total))
	} else {
		fmt.Fprintf(w, "routre_cache_hit_ratio 0\n")
	}
	fmt.Fprintf(w, "routre_rtk_applied_total %d\nroutre_rtk_saved_tokens_total %d\nroutre_rtk_partial_total %d\n", m.rtkApplied, m.rtkSave, m.rtkPartial)
	labeled(w, "routre_cache_capture_skipped_total", "reason", m.cacheCapSkip)
	fmt.Fprintf(w, "routre_cache_read_tokens_total %d\nroutre_cache_creation_tokens_total %d\n", m.cacheRd, m.cacheCr)
	labeled(w, "routre_cache_creation_tokens_total", "provider", m.cacheCrBy)
	fmt.Fprintf(w, "routre_cache_savings_tokens_total %d\n", m.cacheRd*9/10-m.cacheCr/4)
	labeled(w, "routre_cache_savings_tokens_total", "provider", m.cacheSvBy)
	fmt.Fprintf(w, "routre_discovery_last_success_timestamp_seconds %d\n", m.discTS)
}

func (m *Metrics) SetDiscoveryTimestamp(t time.Time) { m.mu.Lock(); m.discTS = t.Unix(); m.mu.Unlock() }

func (m *Metrics) CacheMissByReason() map[string]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copyMap(m.cacheMBy)
}

func (m *Metrics) CacheHitRatio() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if total := m.cacheH + m.cacheM; total > 0 {
		return float64(m.cacheH) / float64(total)
	}
	return 0
}

func (m *Metrics) RTKSavedTotal() int64 { m.mu.Lock(); defer m.mu.Unlock(); return m.rtkSave }

func (m *Metrics) RTKAppliedCount() int64 { m.mu.Lock(); defer m.mu.Unlock(); return m.rtkApplied }

func sortedKeys(m map[string]int64) []string { return slices.Sorted(maps.Keys(m)) }

type Counters struct {
	CacheHits           int64            `json:"cache_hits"`
	CacheMisses         int64            `json:"cache_misses"`
	CacheMissByReason   map[string]int64 `json:"cache_misses_by_reason,omitempty"`
	CacheCaptureSkipped map[string]int64 `json:"cache_capture_skipped,omitempty"`
	RTKSavedTokens      int64            `json:"rtk_saved_tokens"`
	RTKApplied          int64            `json:"rtk_applied"`
	RTKPartial          int64            `json:"rtk_partial"`
	CacheReadTokens     int64            `json:"cache_read_tokens"`
	CacheCreateTokens   int64            `json:"cache_creation_tokens"`
	CacheSavingsTokens  int64            `json:"cache_savings_tokens"`
}

func (m *Metrics) SnapshotCounters() Counters {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Counters{m.cacheH, m.cacheM, copyMap(m.cacheMBy), copyMap(m.cacheCapSkip),
		m.rtkSave, m.rtkApplied, m.rtkPartial, m.cacheRd, m.cacheCr, m.cacheSv}
}

func (m *Metrics) RestoreCounters(c Counters) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheH += c.CacheHits
	m.cacheM += c.CacheMisses
	for k, v := range c.CacheMissByReason {
		m.cacheMBy[k] += v
	}
	for k, v := range c.CacheCaptureSkipped {
		m.cacheCapSkip[k] += v
	}
	m.rtkSave += c.RTKSavedTokens
	m.rtkApplied += c.RTKApplied
	m.rtkPartial += c.RTKPartial
	m.cacheRd += c.CacheReadTokens
	m.cacheCr += c.CacheCreateTokens
	m.cacheSv += c.CacheSavingsTokens
}

func SaveCounters(m *Metrics, path string) error {
	data, err := json.Marshal(m.SnapshotCounters())
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func LoadCounters(path string) (Counters, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Counters{}, err
	}
	var c Counters
	if err := json.Unmarshal(data, &c); err != nil {
		return Counters{}, err
	}
	return c, nil
}

func copyMap(in map[string]int64) map[string]int64 {
	if len(in) == 0 {
		return nil
	}
	return maps.Clone(in)
}
