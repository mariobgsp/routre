package main

import (
	"fmt"
	"github.com/mariobgsp/routre/internal/cache"
	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/metrics"
	"github.com/mariobgsp/routre/internal/proxy"
	"github.com/mariobgsp/routre/internal/reqlog"
	"github.com/mariobgsp/routre/internal/rtk"
	"github.com/mariobgsp/routre/internal/usage"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func cmdServe(cfgPath, port string, logger *log.Logger, debug bool) error {
	if debug {
		logger.Printf("debug: verbose trace enabled (--debug / ROUTRE_DEBUG=1)")
		proxy.SetDebug(true, logger)
	}
	st := config.NewStore(cfgPath)
	if err := st.Load(); err != nil {
		return err
	}
	cfg := st.Get()
	listen := cfg.Listen
	if port != "" {
		listen = port
	}
	logger.Printf("config %s loaded (%d tiers)", cfgPath, len(cfg.Tiers))
	use, err := usage.Load(usageFilePath())
	if err != nil {
		logger.Printf("usage: %v (starting empty)", err)
		use = usage.New(usageFilePath())
	}
	rtr := buildRouter(cfg)
	cch := cache.New(cache.FromConfig(cfg.Cache))
	tk := rtk.New(rtk.Config{Enabled: cfg.RTK.Enabled, MinBytes: cfg.RTK.MinBytes, MaxBytes: cfg.RTK.MaxBytes, Level: cfg.RTK.Level, ScanBytes: cfg.RTK.ScanBytes, BudgetMS: cfg.RTK.BudgetMS})
	persistDir := cfg.Persist.Dir
	if persistDir == "" {
		persistDir = dataDir()
	}
	cachePath := filepath.Join(persistDir, "cache.gob.gz")
	countersPath := filepath.Join(persistDir, "counters.json")
	var savePersist func(string)
	var h *proxy.Handlers
	discover := func() {
		refreshed, added := rtr.DiscoverModelsWithStats(nil, func(name string, err error) {
			logger.Printf("model discovery failed for %q: %v", name, err)
		})
		logger.Printf("model discovery: refreshed %d providers, +%d models", refreshed, added)
		if refreshed > 0 && h != nil {
			h.Metrics.SetDiscoveryTimestamp(time.Now())
		}
		live := make(map[string][]string, len(rtr.Status()))
		for _, s := range rtr.Status() {
			live[s.Provider] = s.Models
		}
		persistDiscoveredModels(st, live, logger)
	}
	discover()
	h = proxy.NewHandlers(st, rtr, cch, tk, logger, use)
	h.Listen = listen
	if cfg.Persist.Enabled {
		go func() {
			n, skipped, err := cache.LoadFile(cch, cachePath)
			if err == nil {
				logger.Printf("cache warm: restored %d answers (%d skipped) from %s", n, skipped, cachePath)
			} else if !os.IsNotExist(err) {
				logger.Printf("cache warm: %v (starting cold)", err)
			}
			if cs, cerr := metrics.LoadCounters(countersPath); cerr == nil {
				h.Metrics.RestoreCounters(cs)
			}
			h.SetCacheWarm(n, time.Now())
		}()
		savePersist = func(why string) {
			if err := use.Save(); err != nil {
				logger.Printf("usage save (%s) failed: %v", why, err)
			}
			if err := cache.SaveFile(cch, cachePath); err != nil {
				logger.Printf("cache save (%s) failed: %v", why, err)
			}
			if err := metrics.SaveCounters(h.Metrics, countersPath); err != nil {
				logger.Printf("counters save (%s) failed: %v", why, err)
			}
			h.TouchCachePersisted(time.Now())
		}
	}
	reqlog.SetPath(cfg.RequestLog)
	srv := proxy.New(h, logger)
	stopPersist := make(chan struct{})
	if savePersist != nil {
		interval := time.Duration(cfg.Persist.IntervalSeconds) * time.Second
		if interval <= 0 {
			interval = 60 * time.Second
		}
		go func() {
			t := time.NewTicker(interval)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					savePersist("autosave")
				case <-stopPersist:
					return
				}
			}
		}()
	}
	if cfg.Auth.SecretEnv != "" {
		if v, ok := os.LookupEnv(cfg.Auth.SecretEnv); ok && v != "" {
			h.Keys.Set(cfg.Auth.SecretEnv, v)
		}
		tok, err := mintProcessToken()
		if err != nil {
			return err
		}
		srv.SetProcessToken(tok)
		logger.Printf("gateway auth enabled; CLI token written to %s", authTokenPath())
	}
	ln, err := srv.Listen(listen)
	if err != nil {
		return err
	}
	logger.Printf("listening on %s (rtk=%v cache=%v)", ln.Addr(), tk.Enabled(), cch.Len() == 0)
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil {
			logger.Printf("server error: %v", err)
		}
	}()
	for {
		select {
		case s := <-sig:
			switch s {
			case syscall.SIGHUP:
				if err := st.Reload(); err != nil {
					logger.Printf("reload failed (keeping previous config): %v", err)
				}
				discover()
				if err := use.Save(); err != nil {
					logger.Printf("usage save on reload failed: %v", err)
				}
				if savePersist != nil {
					savePersist("reload")
				}
			case syscall.SIGINT, syscall.SIGTERM:
				logger.Printf("shutting down")
				close(stopPersist)
				if err := use.Save(); err != nil {
					logger.Printf("usage save failed: %v", err)
				}
				if savePersist != nil {
					savePersist("shutdown")
				}
				_ = srv.Shutdown(5 * time.Second)
				<-done
				return nil
			}
		case <-done:
			return nil
		}
	}
}
func cmdCheck(cfgPath string, logger *log.Logger) error {
	st := config.NewStore(cfgPath)
	if err := st.Load(); err != nil {
		return err
	}
	cfg := st.Get()
	if len(cfg.Tiers) == 0 {
		logger.Printf("warning: no tiers configured")
	}
	ok, providers := true, 0
	for _, t := range cfg.Tiers {
		for _, p := range t.Providers {
			providers++
			_, present := os.LookupEnv(p.APIKeyEnv)
			ok = ok && present
			status := map[bool]string{true: "OK", false: "MISSING KEY (" + p.APIKeyEnv + ")"}[present]
			logger.Printf("tier %-12s provider %-14s kind=%-9s %s", t.Name, p.Name, p.Kind, status)
		}
	}
	if !ok {
		return fmt.Errorf("one or more providers are missing API keys")
	}
	logger.Printf("config OK: %d tiers, %d providers", len(cfg.Tiers), providers)
	return nil
}
func cmdDoctor(cfgPath string, logger *log.Logger) error {
	st := config.NewStore(cfgPath)
	if err := st.Load(); err != nil {
		return err
	}
	if err := cmdCheck(cfgPath, logger); err != nil {
		return err
	}
	client := &http.Client{Timeout: 8 * time.Second}
	bad := 0
	for _, t := range st.Get().Tiers {
		for _, p := range t.Providers {
			key := os.Getenv(p.APIKeyEnv)
			req, err := http.NewRequest(http.MethodGet, strings.TrimRight(p.BaseURL, "/")+"/models", nil)
			if err != nil {
				continue
			}
			switch p.Kind {
			case "anthropic":
				req.Header.Set("x-api-key", key)
				req.Header.Set("anthropic-version", "2023-06-01")
			case "gemini":
				req.Header.Set("x-goog-api-key", key)
			default:
				req.Header.Set("Authorization", "Bearer "+key)
			}
			resp, err := client.Do(req)
			if err != nil {
				logger.Printf("doctor %-14s ERROR %v", p.Name, err)
				bad++
				continue
			}
			_ = resp.Body.Close()
			status := "ok"
			if resp.StatusCode >= 400 {
				status = "HTTP " + resp.Status
				bad++
			}
			logger.Printf("doctor %-14s %s", p.Name, status)
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d provider(s) need attention", bad)
	}
	return nil
}
