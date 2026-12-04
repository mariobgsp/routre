// Package router selects providers by tier with failover and cooldowns.
package router

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ProviderInput struct {
	Name, Kind, BaseURL, APIKeyEnv string
	Models                         []string
	MaxTokens                      int64
}
type TierInput struct {
	Name      string
	Providers []ProviderInput
}
type ProviderInfo struct {
	ProviderInput
	Tier      string
	TierIndex int
}
type ProviderState struct {
	Provider ProviderInfo
	failures int
	until    time.Time
}
type Candidate struct {
	Provider   *ProviderState
	Upstream   string
	IsFree     bool
	IsWildcard bool
}
type Router struct {
	mu             sync.RWMutex
	discTS         atomic.Int64
	provs          []*ProviderState
	policy         CooldownPolicy
	now            func() time.Time
	forwardUnknown bool
}

func New(tiers []TierInput, policy CooldownPolicy) *Router {
	r := &Router{policy: policy, now: time.Now}
	for ti, t := range tiers {
		for _, p := range t.Providers {
			r.provs = append(r.provs, &ProviderState{Provider: ProviderInfo{ProviderInput: p, Tier: t.Name, TierIndex: ti}})
		}
	}
	return r
}
func (r *Router) ReportSuccess(p *ProviderState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p.failures, p.until = 0, time.Time{}
}
func (r *Router) ReportFailure(p *ProviderState, class ErrClass) { r.reportFailure(p, class, 0) }
func (r *Router) ReportFailureWithBackoff(p *ProviderState, class ErrClass, retryAfter time.Duration) {
	r.reportFailure(p, class, retryAfter)
}

func (r *Router) reportFailure(p *ProviderState, class ErrClass, retryAfter time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if class == ErrStream || class == ErrCredits {
		return
	}
	if class == ErrOverloaded || class == ErrTimeout {
		retryAfter = min(retryAfter, 30*time.Second)
		retryAfter = max(retryAfter, r.policy.Base)
		p.until, p.failures = r.now().Add(retryAfter), 0
		return
	}
	if p.failures < r.policy.MaxHits {
		p.failures++
	}
	d := r.policy.Base
	for i := 1; i < p.failures && d < r.policy.Max; i++ {
		d *= 2
	}
	d = min(max(d, retryAfter), r.policy.Max)
	p.until = r.now().Add(d)
}
func (r *Router) CooldownRemaining(p *ProviderState) time.Duration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return max(p.until.Sub(r.now()), 0)
}

type Status struct {
	Provider, Tier, Kind string
	TierIndex            int
	Models               []string
	Failures             int
	CooldownRemaining    time.Duration
}

func (r *Router) Status() []Status {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := r.now()
	out := make([]Status, len(r.provs))
	for i, p := range r.provs {
		out[i] = Status{
			Provider: p.Provider.Name, Tier: p.Provider.Tier, Kind: p.Provider.Kind,
			TierIndex: p.Provider.TierIndex, Models: append([]string(nil), p.Provider.Models...),
			Failures: p.failures, CooldownRemaining: max(p.until.Sub(now), 0),
		}
	}
	return out
}
func providerInstanceKey(name, kind, baseURL string) string {
	return name + "\x00" + kind + "\x00" + baseURL
}

func (r *Router) Reset(tiers []TierInput, policy CooldownPolicy) {
	r.mu.Lock()
	defer r.mu.Unlock()
	old := make(map[string]*ProviderState, len(r.provs))
	for _, p := range r.provs {
		old[providerInstanceKey(p.Provider.Name, p.Provider.Kind, p.Provider.BaseURL)] = p
	}
	r.provs = r.provs[:0]
	for ti, t := range tiers {
		for _, in := range t.Providers {
			key := providerInstanceKey(in.Name, in.Kind, in.BaseURL)
			st := old[key]
			if st == nil {
				st = &ProviderState{}
			}
			st.Provider = ProviderInfo{ProviderInput: in, Tier: t.Name, TierIndex: ti}
			r.provs = append(r.provs, st)
			delete(old, key)
		}
	}
	r.policy = policy
}
func (r *Router) Policy() CooldownPolicy {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.policy
}
func (r *Router) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.provs)
}
func (r *Router) SetForwardUnknown(v bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forwardUnknown = v
}

func SetDebug(bool, any) {}

var errMidStream = errors.New("stream aborted after first byte")

func StreamAborted() error           { return errMidStream }
func IsStreamAborted(err error) bool { return errors.Is(err, errMidStream) }

type ErrClass string

const (
	ErrNetwork    ErrClass = "network"
	ErrTimeout    ErrClass = "timeout"
	ErrRateLimit  ErrClass = "rate-limit"
	ErrAuth       ErrClass = "auth"
	ErrServer     ErrClass = "server"
	ErrClient     ErrClass = "client"
	ErrCredits    ErrClass = "credits"
	ErrStream     ErrClass = "stream"
	ErrOverloaded ErrClass = "overloaded"
	ErrConfig     ErrClass = "config"
)

var ErrMissingProviderKey = errors.New("provider key is not set")

func (c ErrClass) String() string { return string(c) }

type CooldownPolicy struct {
	Base    time.Duration
	Max     time.Duration
	MaxHits int
}

func DefaultCooldownPolicy() CooldownPolicy {
	return CooldownPolicy{Base: 2 * time.Second, Max: 5 * time.Minute, MaxHits: 30}
}

func Classify(err error) ErrClass {
	if err == nil {
		return ErrClient
	}
	if errors.Is(err, errMidStream) {
		return ErrStream
	}
	if errors.Is(err, ErrMissingProviderKey) {
		return ErrConfig
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrTimeout
	}
	var nerr interface{ Timeout() bool }
	if errors.As(err, &nerr) && nerr.Timeout() {
		return ErrTimeout
	}
	if strings.Contains(strings.ToLower(err.Error()), "timeout awaiting response headers") {
		return ErrTimeout
	}
	return ErrNetwork
}

func ClassifyStatusBody(status int, body []byte) ErrClass {
	c := ErrClient
	switch {
	case status == 401 || status == 403:
		c = ErrAuth
	case status == 402:
		c = ErrCredits
	case status == 429:
		c = ErrRateLimit
	case status >= 500:
		c = ErrServer
	}
	if (c == ErrAuth || c == ErrCredits) && containsAny(body, modelUnknownPhrases) {
		return ErrClient
	}
	if c == ErrAuth && containsAny(body, []string{"credit", "insufficient balance", "balance"}) {
		return ErrCredits
	}
	if status == 529 || ((c == ErrServer || c == ErrRateLimit) && containsAny(body, overloadPhrases)) {
		return ErrOverloaded
	}
	return c
}
func containsAny(body []byte, phrases []string) bool {
	if len(body) > 4096 {
		body = body[:4096]
	}
	low := strings.ToLower(string(body))
	for _, p := range phrases {
		if strings.Contains(low, p) {
			return true
		}
	}
	return false
}

var modelUnknownPhrases = []string{
	"not exist", "model not found", "model not_found", "model_not_found",
	"not a valid model", "invalid model", "unknown model", "is not supported",
	"model not supported", "model not available", "does not support model",
	"no endpoints found for the model",
}
var overloadPhrases = []string{
	"overloaded", "temporarily unavailable", "capacity", "try again later",
	"rate limit reached", "rate_limit", "too many requests", "upstream timeout",
	"timed out", "deadline exceeded", "request timeout",
}

func IsRetryableClass(c ErrClass) bool {
	switch c {
	case ErrNetwork, ErrTimeout, ErrRateLimit, ErrAuth, ErrServer, ErrCredits, ErrOverloaded:
		return true
	}
	return false
}
