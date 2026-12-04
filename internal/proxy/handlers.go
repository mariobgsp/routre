package proxy

import (
	"encoding/json"
	"github.com/mariobgsp/routre/internal/cache"
	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/keystore"
	"github.com/mariobgsp/routre/internal/metrics"
	"github.com/mariobgsp/routre/internal/reqlog"
	"github.com/mariobgsp/routre/internal/router"
	"github.com/mariobgsp/routre/internal/rtk"
	"github.com/mariobgsp/routre/internal/usage"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

type Handlers struct {
	Cfg            *config.Store
	Router         *router.Router
	Cache          *cache.Cache
	RTK            *rtk.RTK
	Logger         *log.Logger
	Start          time.Time
	HTTPClient     *http.Client
	Usage          *usage.Store
	Metrics        *metrics.Metrics
	Keys           *keystore.Store
	Listen         string
	pipeline       *Pipeline
	cacheWarmMu    sync.Mutex
	cacheRestored  int
	cachePersistAt time.Time
}

func (h *Handlers) SetCacheWarm(restored int, at time.Time) {
	h.cacheWarmMu.Lock()
	defer h.cacheWarmMu.Unlock()
	h.cacheRestored = restored
	if !at.IsZero() {
		h.cachePersistAt = at
	}
}
func (h *Handlers) TouchCachePersisted(at time.Time) {
	h.cacheWarmMu.Lock()
	h.cachePersistAt = at
	h.cacheWarmMu.Unlock()
}
func (h *Handlers) CacheWarm() (int, time.Time) {
	h.cacheWarmMu.Lock()
	defer h.cacheWarmMu.Unlock()
	return h.cacheRestored, h.cachePersistAt
}
func newHTTPClient(headerTimeout time.Duration) *http.Client {
	if headerTimeout <= 0 {
		headerTimeout = 45 * time.Second
	}
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   8,
		MaxConnsPerHost:       64,
		IdleConnTimeout:       30 * time.Second,
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
	}}
}
func headerTimeoutOf(st *config.Store) time.Duration {
	if st == nil {
		return 0
	}
	return st.Get().Timeouts.Header()
}
func (h *Handlers) CloseIdleUpstream() {
	if h == nil || h.HTTPClient == nil {
		return
	}
	h.HTTPClient.CloseIdleConnections()
}
func NewHandlers(st *config.Store, rtr *router.Router, cch *cache.Cache, tk *rtk.RTK, logger *log.Logger, use *usage.Store) *Handlers {
	h := &Handlers{
		Cfg: st, Router: rtr, Cache: cch, RTK: tk, Logger: logger, Start: time.Now(),
		HTTPClient: newHTTPClient(headerTimeoutOf(st)), Usage: use, Metrics: metrics.New(), Keys: keystore.New(),
	}
	h.pipeline = NewPipeline(h)
	models := configuredModels(st.Get())
	h.Metrics.SetReservedModels(models)
	if use != nil {
		use.SetReservedModels(models)
	}
	for _, r := range []config.Reconfigurable{cch, tk, reqLogAdapter{}} {
		st.Register(r)
	}
	for _, t := range st.Get().Tiers {
		for _, p := range t.Providers {
			if v, ok := os.LookupEnv(p.APIKeyEnv); ok {
				h.Keys.Set(p.APIKeyEnv, v)
			}
		}
	}
	st.SetOnLoad(func(c config.Config) {
		rtr.Reset(TiersFromConfig(c), rtr.Policy())
		rtr.SetForwardUnknown(c.ForwardUnknown)
		models := configuredModels(c)
		h.Metrics.SetReservedModels(models)
		if h.Usage != nil {
			h.Usage.SetReservedModels(models)
		}
		logger.Printf("config reloaded: %d tiers, %d providers", len(c.Tiers), rtr.Len())
	})
	return h
}
func configuredModels(c config.Config) []string {
	var out []string
	for _, t := range c.Tiers {
		for _, p := range t.Providers {
			out = append(out, p.Models...)
		}
	}
	return out
}
func TiersFromConfig(c config.Config) []router.TierInput {
	tiers := make([]router.TierInput, 0, len(c.Tiers))
	for _, t := range c.Tiers {
		provs := make([]router.ProviderInput, 0, len(t.Providers))
		for _, p := range t.Providers {
			provs = append(provs, router.ProviderInput{
				Name: p.Name, Kind: string(p.Kind), BaseURL: p.BaseURL,
				APIKeyEnv: p.APIKeyEnv, Models: p.Models, MaxTokens: p.MaxTokens,
			})
		}
		tiers = append(tiers, router.TierInput{Name: t.Name, Providers: provs})
	}
	return tiers
}
func (h *Handlers) ChatCompletions(w http.ResponseWriter, r *http.Request) { h.route(w, r, fmtOpenAI) }
func (h *Handlers) Messages(w http.ResponseWriter, r *http.Request)        { h.route(w, r, fmtAnthropic) }
func (h *Handlers) Responses(w http.ResponseWriter, r *http.Request)       { h.route(w, r, fmtResponses) }
func (h *Handlers) MetricsHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	h.Metrics.WriteProm(w)
}
func (h *Handlers) Health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}
func (h *Handlers) NotFound(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"error": map[string]any{"message": "not found: only /v1/chat/completions, /v1/responses, /v1/messages, /v1/models, /v1/status, /healthz", "type": "not_found"},
	})
}
func (h *Handlers) Models(w http.ResponseWriter, _ *http.Request) {
	data := make([]map[string]string, 0)
	for _, s := range h.Router.Status() {
		models := s.Models
		if len(models) == 0 {
			for _, t := range h.Cfg.Get().Tiers {
				for _, p := range t.Providers {
					if p.Name == s.Provider {
						models = p.Models
					}
				}
			}
		}
		for _, m := range models {
			data = append(data, map[string]string{"id": s.Provider + "/" + m})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}
func (h *Handlers) Status(w http.ResponseWriter, _ *http.Request) {
	provs := make([]map[string]any, 0)
	for _, s := range h.Router.Status() {
		provs = append(provs, map[string]any{
			"name": s.Provider, "tier": s.Tier, "kind": s.Kind, "models": s.Models,
			"failures": s.Failures, "cooldown_remaining": s.CooldownRemaining.Round(time.Second).String(),
		})
	}
	restored, persisted := h.CacheWarm()
	persistedAt := ""
	if !persisted.IsZero() {
		persistedAt = persisted.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"uptime_seconds": int(time.Since(h.Start).Seconds()), "cache_entries": h.Cache.Len(),
		"cache_bytes": h.Cache.SizeBytes(), "cache_warm_entries": h.Cache.Len(),
		"cache_restored_total": restored, "cache_persisted_at": persistedAt,
		"cache_capture_skipped": h.Metrics.CacheCaptureSkippedByReason(), "rtk_partial": h.Metrics.RTKPartialCount(),
		"cache_miss_reasons": h.Metrics.CacheMissByReason(), "rtk_enabled": h.RTK.Enabled(),
		"providers": provs, "cache_hit_ratio": h.Metrics.CacheHitRatio(),
		"rtk_applied": h.Metrics.RTKAppliedCount(), "rtk_saved_total": h.Metrics.RTKSavedTotal(),
		"discovery_last_success": h.Router.LastDiscoveryUnix(),
	})
}
func (h *Handlers) UsageReport(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"rows": h.Usage.Snapshot()})
}

type reqLogAdapter struct{}

func (reqLogAdapter) Reconfigure(cfg config.Config) { reqlog.SetPath(cfg.RequestLog) }
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
