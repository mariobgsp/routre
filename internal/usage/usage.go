package usage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

type Row struct {
	Provider            string  `json:"provider"`
	Model               string  `json:"model"`
	PromptTokens        int64   `json:"prompt_tokens"`
	CompletionTokens    int64   `json:"completion_tokens"`
	RTKSavedTokens      int64   `json:"rtk_saved_tokens"`
	CacheSavedTokens    int64   `json:"cache_saved_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CacheSavingsUSD     float64 `json:"cache_savings_usd"`
	CostUSD             float64 `json:"cost_usd"`
	SavedUSD            float64 `json:"saved_usd"`
	Requests            int64   `json:"requests"`
}

func (r *Row) Add(o Row) {
	r.PromptTokens += o.PromptTokens
	r.CompletionTokens += o.CompletionTokens
	r.RTKSavedTokens += o.RTKSavedTokens
	r.CacheSavedTokens += o.CacheSavedTokens
	r.CacheReadTokens += o.CacheReadTokens
	r.CacheCreationTokens += o.CacheCreationTokens
	r.CacheSavingsUSD += o.CacheSavingsUSD
	r.CostUSD += o.CostUSD
	r.SavedUSD += o.SavedUSD
	r.Requests += o.Requests
}
func (r *Row) TotalTokens() int64      { return r.PromptTokens + r.CompletionTokens }
func (r *Row) TotalSavedTokens() int64 { return r.RTKSavedTokens + r.CacheSavedTokens }

type Prices struct {
	InputPerMillion  float64 `json:"input_per_million,omitempty"`
	OutputPerMillion float64 `json:"output_per_million,omitempty"`
}
type Store struct {
	mu       sync.Mutex
	rows     map[string]*Row
	path     string
	reserved map[string]struct{}
}

const maxRows = 512

func New(path string) *Store {
	return &Store{rows: make(map[string]*Row), path: path, reserved: map[string]struct{}{}}
}
func (s *Store) SetReservedModels(models []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved = make(map[string]struct{}, len(models))
	for _, m := range models {
		if m != "" {
			s.reserved[m] = struct{}{}
		}
	}
	if len(s.rows) > maxRows {
		s.foldLocked(maxRows)
	}
}
func Load(path string) (*Store, error) {
	s := New(path)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("usage: read %s: %w", path, err)
	}
	var rows []*Row
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("usage: parse %s: %w", path, err)
	}
	for _, r := range rows {
		if r != nil && r.Provider != "" {
			s.rows[keyOf(r.Provider, r.Model)] = r
		}
	}
	return s, nil
}
func keyOf(provider, model string) string { return provider + "\x00" + model }
func (s *Store) foldRowLocked(k string, r *Row) {
	ok := keyOf(r.Provider, "_other")
	other := s.rows[ok]
	if other == nil {
		other = &Row{Provider: r.Provider, Model: "_other"}
		s.rows[ok] = other
	}
	other.Add(*r)
	delete(s.rows, k)
}
func (s *Store) foldLocked(target int) {
	for k, r := range s.rows {
		if len(s.rows) <= target {
			return
		}
		if r.Model == "_other" {
			continue
		}
		if _, reserved := s.reserved[r.Model]; reserved {
			continue
		}
		s.foldRowLocked(k, r)
	}
}
func (s *Store) rowFor(provider, model string) *Row {
	k := keyOf(provider, model)
	if r, ok := s.rows[k]; ok {
		return r
	}
	if len(s.rows) >= maxRows {
		if _, reserved := s.reserved[model]; reserved {
			s.foldLocked(maxRows - 1)
		} else {
			model = "_other"
			k = keyOf(provider, model)
			if r, ok := s.rows[k]; ok {
				return r
			}
		}
	}
	r := &Row{Provider: provider, Model: model}
	s.rows[k] = r
	return r
}
func (s *Store) Record(provider, model string, prompt, completion int64, rtkSaved, cacheSaved int64, p Prices, providerReportedCost float64) {
	s.RecordFull(provider, model, prompt, completion, rtkSaved, cacheSaved, 0, 0, p, providerReportedCost)
}
func (s *Store) RecordFull(provider, model string, prompt, completion int64, rtkSaved, cacheSaved, cacheRead, cacheCreation int64, p Prices, providerReportedCost float64) {
	cost := float64(prompt)/1e6*p.InputPerMillion + float64(completion)/1e6*p.OutputPerMillion
	saved := float64(rtkSaved)/1e6*p.InputPerMillion + float64(cacheSaved)/1e6*p.OutputPerMillion
	if providerReportedCost > 0 {
		cost = providerReportedCost
	}
	var cacheSavings float64
	if p.InputPerMillion > 0 {
		cacheSavings = (float64(cacheRead)*0.9 - float64(cacheCreation)*0.25) * p.InputPerMillion / 1e6
	}
	s.mu.Lock()
	s.rowFor(provider, model).Add(Row{
		PromptTokens: prompt, CompletionTokens: completion,
		RTKSavedTokens: rtkSaved, CacheSavedTokens: cacheSaved,
		CacheReadTokens: cacheRead, CacheCreationTokens: cacheCreation,
		CacheSavingsUSD: cacheSavings, CostUSD: cost, SavedUSD: saved, Requests: 1,
	})
	s.mu.Unlock()
}
func (s *Store) Snapshot() []Row {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Row, 0, len(s.rows))
	for _, r := range s.rows {
		out = append(out, *r)
	}
	return out
}
func (s *Store) Save() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.Snapshot(), "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
