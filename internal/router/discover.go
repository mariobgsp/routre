package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

const DiscoveryRefreshInterval = 6 * time.Hour

type modelsResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

var discoveryClient = &http.Client{Timeout: 30 * time.Second}

func (r *Router) DiscoverModels(client *http.Client, warn func(provider string, err error)) int {
	refreshed, _ := r.DiscoverModelsWithStats(client, warn)
	return refreshed
}
func (r *Router) DiscoverModelsWithStats(client *http.Client, warn func(provider string, err error)) (refreshed, added int) {
	r.mu.RLock()
	snapshot := append([]*ProviderState(nil), r.provs...)
	r.mu.RUnlock()
	if client == nil {
		client = discoveryClient
	}
	for _, p := range snapshot {
		ids, err := fetchModels(client, p.Provider)
		if err != nil {
			if warn != nil {
				warn(p.Provider.Name, err)
			}
			continue
		}
		refreshed++
		added += r.mergeDiscovered(p, ids)
	}
	if refreshed > 0 {
		r.discTS.Store(time.Now().Unix())
	}
	return refreshed, added
}
func (r *Router) LastDiscoveryUnix() int64 { return r.discTS.Load() }
func fetchModels(client *http.Client, p ProviderInfo) ([]string, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(p.BaseURL, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	if p.APIKeyEnv != "" {
		if key := os.Getenv(p.APIKeyEnv); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("model discovery: unexpected status %d", resp.StatusCode)
	}
	var mr modelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&mr); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(mr.Data))
	ids := make([]string, 0, len(mr.Data))
	for _, d := range mr.Data {
		if d.ID != "" && !seen[d.ID] {
			seen[d.ID] = true
			ids = append(ids, d.ID)
		}
	}
	return ids, nil
}

func (r *Router) mergeDiscovered(p *ProviderState, ids []string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := make(map[string]bool, len(p.Provider.Models))
	for _, m := range p.Provider.Models {
		seen[m] = true
	}
	added := 0
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			p.Provider.Models = append(p.Provider.Models, id)
			added++
		}
	}
	return added
}
