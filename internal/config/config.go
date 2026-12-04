package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Kind string

const (
	KindOpenAI    Kind = "openai"
	KindAnthropic Kind = "anthropic"
	KindGemini    Kind = "gemini"
)

type Provider struct {
	Name      string   `json:"name"`
	Kind      Kind     `json:"kind"`
	BaseURL   string   `json:"base_url"`
	APIKeyEnv string   `json:"api_key_env"`
	Models    []string `json:"models"`
	PriceIn   float64  `json:"price_in,omitempty"`
	PriceOut  float64  `json:"price_out,omitempty"`
	MaxTokens int64    `json:"max_tokens,omitempty"`
}

type Tier struct {
	Name      string     `json:"name"`
	Providers []Provider `json:"providers"`
}

type RTKConfig struct {
	Enabled   bool   `json:"enabled"`
	MinBytes  int    `json:"min_bytes"`
	MaxBytes  int    `json:"max_bytes"`
	Level     string `json:"level,omitempty"`
	ScanBytes int    `json:"scan_bytes,omitempty"`
	BudgetMS  int    `json:"budget_ms,omitempty"`
}

type CacheConfig struct {
	Enabled     bool  `json:"enabled"`
	MaxEntries  int   `json:"max_entries"`
	TTLSeconds  int64 `json:"ttl_seconds"`
	MaxBytes    int64 `json:"max_bytes"`
	SlidingTTL  bool  `json:"sliding_ttl,omitempty"`
	PromptCache bool  `json:"prompt_cache,omitempty"`
}

type TimeoutsConfig struct {
	CandidateSeconds  int `json:"candidate_seconds,omitempty"`
	RequestSeconds    int `json:"request_seconds,omitempty"`
	HeaderSeconds     int `json:"header_seconds,omitempty"`
	ExtensionSeconds  int `json:"extension_seconds,omitempty"`
	GenerationSeconds int `json:"generation_seconds,omitempty"`
}

func (t TimeoutsConfig) Candidate() time.Duration {
	return time.Duration(t.CandidateSeconds) * time.Second
}
func (t TimeoutsConfig) Request() time.Duration { return time.Duration(t.RequestSeconds) * time.Second }
func (t TimeoutsConfig) Header() time.Duration  { return time.Duration(t.HeaderSeconds) * time.Second }
func (t TimeoutsConfig) Extension() time.Duration {
	return time.Duration(t.ExtensionSeconds) * time.Second
}
func (t TimeoutsConfig) Generation() time.Duration {
	return time.Duration(t.GenerationSeconds) * time.Second
}

type PersistConfig struct {
	Enabled         bool   `json:"enabled"`
	Dir             string `json:"dir,omitempty"`
	IntervalSeconds int    `json:"interval_seconds,omitempty"`
}

type AuthConfig struct {
	SecretEnv string `json:"secret_env,omitempty"`
	Header    string `json:"header,omitempty"`
}

type Config struct {
	Listen         string             `json:"listen"`
	LogLevel       string             `json:"log_level"`
	Tiers          []Tier             `json:"tiers"`
	RTK            RTKConfig          `json:"rtk"`
	Cache          CacheConfig        `json:"cache"`
	Auth           AuthConfig         `json:"auth"`
	RequestLog     string             `json:"request_log"`
	HealthCheck    HealthCheckConfig  `json:"health_check"`
	Timeouts       TimeoutsConfig     `json:"timeouts"`
	Persist        PersistConfig      `json:"persist"`
	PreferredModel string             `json:"preferred_model"`
	Fallbacks      []string           `json:"fallbacks"`
	ForwardUnknown bool               `json:"forward_unknown"`
	Budgets        map[string]float64 `json:"budgets,omitempty"`
}

type HealthCheckConfig struct {
	Enabled         bool   `json:"enabled"`
	IntervalSeconds int    `json:"interval_seconds"`
	ProbeModel      string `json:"probe_model,omitempty"`
}

func Default() Config {
	return Config{Listen: "127.0.0.1:20128", LogLevel: "info", Tiers: []Tier{}, RTK: RTKConfig{Enabled: true, MaxBytes: 10 << 20, Level: "routre", ScanBytes: 512 << 10, BudgetMS: 150},
		Cache:          CacheConfig{Enabled: true, MaxEntries: 16384, TTLSeconds: 604800, MaxBytes: 128 << 20, SlidingTTL: true},
		ForwardUnknown: true, HealthCheck: HealthCheckConfig{IntervalSeconds: 30},
		Timeouts: TimeoutsConfig{CandidateSeconds: 45, RequestSeconds: 180, HeaderSeconds: 120, ExtensionSeconds: 45, GenerationSeconds: 300},
		Persist:  PersistConfig{Enabled: true, IntervalSeconds: 60}}
}

func def(p *int, v int) {
	if *p == 0 {
		*p = v
	}
}

func (c *Config) Validate() error {
	if c.Listen == "" {
		return fmt.Errorf("config: listen address is empty")
	}
	seen := map[string]bool{}
	for i, tier := range c.Tiers {
		if tier.Name == "" {
			return fmt.Errorf("config: tier %d has no name", i)
		}
		for j, p := range tier.Providers {
			switch {
			case p.Name == "":
				return fmt.Errorf("config: tier %q provider %d has no name", tier.Name, j)
			case seen[p.Name]:
				return fmt.Errorf("config: duplicate provider name %q", p.Name)
			case p.Kind != KindOpenAI && p.Kind != KindAnthropic && p.Kind != KindGemini:
				return fmt.Errorf("config: provider %q kind %q must be %q, %q, or %q", p.Name, p.Kind, KindOpenAI, KindAnthropic, KindGemini)
			case p.BaseURL == "":
				return fmt.Errorf("config: provider %q has no base_url", p.Name)
			case p.APIKeyEnv == "":
				return fmt.Errorf("config: provider %q has no api_key_env", p.Name)
			}
			seen[p.Name] = true
		}
	}
	r := &c.RTK
	def(&r.ScanBytes, 512<<10)
	def(&r.BudgetMS, 150)
	switch r.Level {
	case "", "standard", "routre", "caveman":
	default:
		return fmt.Errorf("config: rtk.level must be \"standard\" or \"routre\", got %q", r.Level)
	}
	t := &c.Timeouts
	def(&t.CandidateSeconds, 45)
	def(&t.RequestSeconds, 180)
	def(&t.HeaderSeconds, 120)
	def(&t.GenerationSeconds, 300)
	def(&c.Persist.IntervalSeconds, 60)
	return nil
}

type Reconfigurable interface{ Reconfigure(Config) }

type Store struct {
	mu              sync.RWMutex
	path            string
	cfg             Config
	onLoad          func(Config)
	reconfigurables []Reconfigurable
}

func NewStore(path string) *Store { return &Store{path: path, cfg: Default()} }

func (s *Store) SetOnLoad(fn func(Config)) { s.mu.Lock(); s.onLoad = fn; s.mu.Unlock() }

func (s *Store) Register(r Reconfigurable) {
	s.mu.Lock()
	s.reconfigurables = append(s.reconfigurables, r)
	s.mu.Unlock()
}

func (s *Store) Load() error   { return s.load("load") }
func (s *Store) Reload() error { return s.load("reload") }

func (s *Store) load(what string) error {
	if err := LoadEnvFile(EnvFilePath(s.path)); err != nil {
		return err
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if what == "load" && os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("config: %s read %s: %w", what, s.path, err)
	}
	cfg := Default()
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("config: %s parse %s: %w", what, s.path, err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config: %s: %w", what, err)
	}
	s.mu.Lock()
	s.cfg = cfg
	fn := s.onLoad
	reconfigs := append([]Reconfigurable(nil), s.reconfigurables...)
	s.mu.Unlock()
	for _, r := range reconfigs {
		r.Reconfigure(cfg)
	}
	if fn != nil {
		fn(cfg)
	}
	return nil
}

func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func (s *Store) Path() string { return s.path }

func (s *Store) Save(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	return s.Load()
}

func MergeModelIDs(existing, discovered []string) (merged, added []string) {
	seen := make(map[string]bool, len(existing)+len(discovered))
	merged = append([]string(nil), existing...)
	for _, m := range merged {
		seen[m] = true
	}
	for _, m := range discovered {
		if !seen[m] {
			seen[m] = true
			added = append(added, m)
		}
	}
	sort.Strings(added)
	return append(merged, added...), added
}

const envFileName = "routre.env"

func envKV(raw string) (k, v string, ok bool) {
	raw = strings.TrimPrefix(strings.TrimSpace(raw), "export ")
	i := strings.IndexByte(raw, '=')
	if i <= 0 {
		return "", "", false
	}
	k, v = strings.TrimSpace(raw[:i]), strings.TrimSpace(raw[i+1:])
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		v = v[1 : len(v)-1]
	}
	return k, v, true
}

func LoadEnvFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("env: read %s: %w", path, err)
	}
	for i, raw := range strings.Split(string(data), "\n") {
		trim := strings.TrimSpace(raw)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		k, v, ok := envKV(trim)
		if !ok {
			return fmt.Errorf("env: %s:%d: expected KEY=VALUE", path, i+1)
		}
		if _, present := os.LookupEnv(k); !present {
			if err := os.Setenv(k, v); err != nil {
				return fmt.Errorf("env: %s:%d: %w", path, i+1, err)
			}
		}
	}
	return nil
}

func EnvFilePath(cfgPath string) string { return filepath.Join(filepath.Dir(cfgPath), envFileName) }

func SetEnvFileValue(path, key, value string) error {
	if key == "" || strings.ContainsAny(key, "\n=") {
		return fmt.Errorf("env: invalid key %q", key)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("env: read %s: %w", path, err)
	}
	var lines []string
	if len(data) > 0 {
		lines = strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	}
	found := false
	for i, raw := range lines {
		if k, _, ok := envKV(raw); ok && k == key {
			lines[i] = key + "=" + value
			found = true
		}
	}
	if !found {
		lines = append(lines, key+"="+value)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func EnvFileValue(path, key string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("env: read %s: %w", path, err)
	}
	for _, raw := range strings.Split(string(data), "\n") {
		if k, v, ok := envKV(raw); ok && k == key {
			return v, true, nil
		}
	}
	return "", false, nil
}
