package router

import (
	"encoding/json"
	"github.com/mariobgsp/routre/internal/tokenize"
	"strings"
	"time"
)

var modelAliases = map[string]string{"muse-1.2-contributor-free": "muse-spark-1.2-contributor-free", "muse-1.3-contributor-free": "muse-spark-1.3-contributor-free"}

func normalizeModelAlias(model string) string {
	if i := strings.Index(model, "/"); i > 0 {
		if canonical, ok := modelAliases[model[i+1:]]; ok {
			return model[:i+1] + canonical
		}
	}
	if canonical, ok := modelAliases[model]; ok {
		return canonical
	}
	return model
}

func stripProviderPrefix(provider, model string) string {
	if provider == "" || model == provider+"/" || !strings.HasPrefix(model, provider+"/") {
		return ""
	}
	return model[len(provider)+1:]
}
func matchModel(models []string, provider, model string) (name, free string) {
	tail := stripProviderPrefix(provider, model)
	base := model
	if i := strings.LastIndex(model, "/"); i >= 0 {
		base = model[i+1:]
	}
	for _, m := range models {
		if m == model || (tail != "" && m == tail) {
			name = m
			continue
		}
		b := strings.TrimSuffix(strings.TrimSuffix(m, ":free"), "-free")
		if b != m && free == "" && (b == model || b == base || strings.HasSuffix(b, "/"+base)) {
			free = m
		}
	}
	return name, free
}

func (r *Router) Candidates(model string) []Candidate {
	r.mu.RLock()
	defer r.mu.RUnlock()
	model = normalizeModelAlias(model)
	now := r.now()
	qualified := ""
	for _, p := range r.provs {
		if stripProviderPrefix(p.Provider.Name, model) != "" {
			qualified = p.Provider.Name
			break
		}
	}
	var out []Candidate
	listed := false
	for _, p := range r.provs {
		if qualified != "" && p.Provider.Name != qualified {
			continue
		}
		tail := stripProviderPrefix(p.Provider.Name, model)
		name, fv := matchModel(p.Provider.Models, p.Provider.Name, model)
		listed = listed || tail != "" || name != "" || fv != ""
		if now.Before(p.until) {
			continue
		}
		switch {
		case tail != "":
			out = append(out, Candidate{Provider: p, Upstream: tail, IsFree: strings.HasSuffix(tail, ":free") || strings.HasSuffix(tail, "-free")})
		case name != "" && fv != "":
			out = append(out, Candidate{Provider: p, Upstream: fv, IsFree: true})
		case name != "":
			out = append(out, Candidate{Provider: p, Upstream: name})
		case fv != "":
			out = append(out, Candidate{Provider: p, Upstream: fv, IsFree: true})
		}
	}
	if len(out) == 0 && r.forwardUnknown && !listed {
		for _, p := range r.provs {
			if !now.Before(p.until) {
				out = append(out, Candidate{Provider: p, Upstream: model, IsWildcard: true})
			}
		}
	}
	return out
}

func (r *Router) CandidatesWithFallbacks(model string, fallbacks []string) []Candidate {
	out := r.Candidates(model)
	seen := map[string]bool{}
	for _, c := range out {
		seen[c.Provider.Provider.Name] = true
	}
	for _, f := range fallbacks {
		if f == "" || f == model {
			continue
		}
		for _, c := range r.Candidates(f) {
			if name := c.Provider.Provider.Name; !seen[name] {
				seen[name] = true
				out = append(out, c)
			}
		}
	}
	return out
}

func (r *Router) MinCooldownForModel(model string, forwardUnknown bool) (time.Duration, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	model = normalizeModelAlias(model)
	now := r.now()
	var best time.Duration
	found := false
	for _, p := range r.provs {
		name, fv := matchModel(p.Provider.Models, p.Provider.Name, model)
		if !forwardUnknown && stripProviderPrefix(p.Provider.Name, model) == "" && name == "" && fv == "" {
			continue
		}
		found = true
		if rem := max(p.until.Sub(now), 0); rem > 0 && (best == 0 || rem < best) {
			best = rem
		}
	}
	return best, found
}

func (c Candidate) Payload(processed []byte, requested string) []byte {
	if c.Upstream == requested && c.Provider.Provider.MaxTokens == 0 {
		return processed
	}
	var doc map[string]any
	if json.Unmarshal(processed, &doc) != nil {
		return processed
	}
	if c.Upstream != requested {
		doc["model"] = c.Upstream
	}
	clampMaxTokens(doc, c.Provider.Provider.MaxTokens)
	out, err := json.Marshal(doc)
	if err != nil {
		return processed
	}
	return out
}
func clampMaxTokens(doc map[string]any, ceiling int64) {
	n, ok := doc["max_tokens"].(float64)
	if ceiling <= 0 || !ok {
		return
	}
	var prompt int64
	if msgs, ok := doc["messages"]; ok {
		if b, err := json.Marshal(msgs); err == nil {
			prompt = tokenize.ClampCount(string(b))
		}
	}
	maxTokens := max(ceiling-prompt-512, 1024)
	if int64(n) > maxTokens {
		doc["max_tokens"] = maxTokens
	}
}
func (c Candidate) ShouldFailoverOnClientError() bool { return c.IsWildcard }
