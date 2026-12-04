package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func pin(name, base string, models ...string) ProviderInput {
	return ProviderInput{Name: name, Kind: "openai", BaseURL: base, APIKeyEnv: "K", Models: models}
}
func mkTiers() []TierInput {
	return []TierInput{
		{Name: "subscription", Providers: []ProviderInput{pin("a", "https://a", "m1")}},
		{Name: "cheap", Providers: []ProviderInput{pin("b", "https://b", "m2"), pin("c", "https://c", "m3")}},
		{Name: "free", Providers: []ProviderInput{pin("d", "https://d", "m4")}},
	}
}
func mkModelTiers() []TierInput {
	return []TierInput{
		{Name: "subscription", Providers: []ProviderInput{
			pin("opencode-go", "https://go", "deepseek-v4-flash", "hy3"),
			pin("opencode-zen", "https://zen", "deepseek-v4-flash", "deepseek-v4-flash-free", "hy3", "hy3-free"),
		}},
		{Name: "openrouter", Providers: []ProviderInput{pin("openrouter", "https://or", "deepseek/deepseek-v4-flash:free")}},
	}
}
func checkCands(t *testing.T, cs []Candidate, want ...string) {
	var got []string
	for _, c := range cs {
		got = append(got, c.Provider.Provider.Name+"/"+c.Upstream)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}
func TestTierOrder(t *testing.T) {
	checkCands(t, New(mkTiers(), DefaultCooldownPolicy()).Candidates("m2"), "b/m2")
}
func TestCooldownAndBackoff(t *testing.T) {
	now := time.Unix(1700000000, 0)
	r := New(mkTiers(), DefaultCooldownPolicy())
	r.now = func() time.Time { return now }
	a := r.Candidates("m1")[0].Provider
	r.ReportFailure(a, ErrServer)
	if len(r.Candidates("m1")) != 0 || r.CooldownRemaining(a) != 2*time.Second {
		t.Fatal("first failure must bench the provider for 2s")
	}
	now = now.Add(2 * time.Second)
	if len(r.Candidates("m1")) != 1 {
		t.Fatal("provider must recover after cooldown")
	}
	r.ReportFailure(a, ErrServer)
	if cd := r.CooldownRemaining(a); cd != 4*time.Second {
		t.Fatalf("backoff must double, got %v", cd)
	}
	r.ReportSuccess(a)
	if r.CooldownRemaining(a) != 0 {
		t.Fatal("success must clear cooldown")
	}
	for i := 0; i < 12; i++ {
		r.ReportFailure(a, ErrServer)
	}
	if cd := r.CooldownRemaining(a); cd != 5*time.Minute {
		t.Fatalf("backoff cap = %v", cd)
	}
}
func TestPolicyExceptions(t *testing.T) {
	for _, tc := range []struct {
		class ErrClass
		after time.Duration
		want  time.Duration
	}{
		{ErrStream, 0, 0}, {ErrCredits, 0, 0},
		{ErrOverloaded, 60 * time.Second, 30 * time.Second}, {ErrOverloaded, time.Second, 2 * time.Second},
		{ErrTimeout, 0, 2 * time.Second}, {ErrRateLimit, 30 * time.Second, 30 * time.Second},
		{ErrRateLimit, time.Second, 2 * time.Second},
	} {
		now := time.Unix(1700000000, 0)
		r := New(mkModelTiers(), DefaultCooldownPolicy())
		r.now = func() time.Time { return now }
		p := r.Candidates("hy3")[0].Provider
		r.ReportFailureWithBackoff(p, tc.class, tc.after)
		if got := r.CooldownRemaining(p); got != tc.want {
			t.Fatalf("%v after=%v: got %v want %v", tc.class, tc.after, got, tc.want)
		}
	}
	now := time.Unix(1700000000, 0)
	r := New(mkModelTiers(), DefaultCooldownPolicy())
	r.now = func() time.Time { return now }
	p := r.Candidates("hy3")[0].Provider
	for i := 0; i < 3; i++ {
		r.ReportFailureWithBackoff(p, ErrOverloaded, time.Second)
		if cd := r.CooldownRemaining(p); cd > 2*time.Second {
			t.Fatalf("overload escalated to %v", cd)
		}
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string { return "i/o timeout" }
func (timeoutErr) Timeout() bool { return true }
func TestClasses(t *testing.T) {
	for _, c := range []struct {
		err  error
		want ErrClass
	}{
		{StreamAborted(), ErrStream},
		{fmt.Errorf("x: %w", ErrMissingProviderKey), ErrConfig},
		{fmt.Errorf("x: %w", context.DeadlineExceeded), ErrTimeout},
		{timeoutErr{}, ErrTimeout},
		{errors.New("timeout awaiting response headers"), ErrTimeout},
		{errors.New("connection refused"), ErrNetwork},
	} {
		if got := Classify(c.err); got != c.want {
			t.Errorf("Classify(%v) = %v, want %v", c.err, got, c.want)
		}
	}
	for _, c := range []struct {
		status int
		body   string
		want   ErrClass
	}{
		{401, `{"error":"bad key"}`, ErrAuth},
		{401, `{"error":"Insufficient balance"}`, ErrCredits},
		{400, `{"error":"Model x is not supported"}`, ErrClient},
		{529, "", ErrOverloaded},
		{503, `{"error":"model is currently overloaded"}`, ErrOverloaded},
		{429, `{"error":"rate limit reached"}`, ErrOverloaded},
		{400, `{"error":"overloaded"}`, ErrClient},
	} {
		if got := ClassifyStatusBody(c.status, []byte(c.body)); got != c.want {
			t.Errorf("ClassifyStatusBody(%d, %q) = %v, want %v", c.status, c.body, got, c.want)
		}
	}
	for _, c := range []struct {
		class ErrClass
		want  bool
	}{
		{ErrNetwork, true}, {ErrTimeout, true}, {ErrRateLimit, true}, {ErrAuth, true},
		{ErrServer, true}, {ErrCredits, true}, {ErrOverloaded, true},
		{ErrClient, false}, {ErrStream, false}, {ErrConfig, false},
	} {
		if IsRetryableClass(c.class) != c.want {
			t.Errorf("IsRetryableClass(%v) != %v", c.class, c.want)
		}
	}
	if ErrConfig.String() != "config" {
		t.Fatalf("class name = %q", ErrConfig)
	}
}
func TestCandidates(t *testing.T) {
	r := New(mkModelTiers(), DefaultCooldownPolicy())
	cs := r.Candidates("deepseek-v4-flash")
	checkCands(t, cs, "opencode-go/deepseek-v4-flash", "opencode-zen/deepseek-v4-flash-free", "openrouter/deepseek/deepseek-v4-flash:free")
	if cs[0].IsFree || !cs[1].IsFree || !cs[2].IsFree {
		t.Fatalf("free flags = %+v", cs)
	}
	checkCands(t, r.Candidates("hy3"), "opencode-go/hy3", "opencode-zen/hy3-free")
	checkCands(t, r.Candidates("opencode-go/deepseek-v4-flash"), "opencode-go/deepseek-v4-flash")
	checkCands(t, r.Candidates("opencode-go/made-up"), "opencode-go/made-up")
	or := New([]TierInput{{Name: "t", Providers: []ProviderInput{pin("openrouter", "https://or", "openai/gpt-5.6-luna", "openai/gpt-oss-20b:free")}}}, DefaultCooldownPolicy())
	for _, tc := range []struct{ model, upstream string }{
		{"openrouter/openai/gpt-5.6-luna", "openai/gpt-5.6-luna"},
		{"gpt-oss-20b", "openai/gpt-oss-20b:free"},
	} {
		checkCands(t, or.Candidates(tc.model), "openrouter/"+tc.upstream)
	}
	r.SetForwardUnknown(false)
	checkCands(t, r.Candidates("future-model-x"))
	r.SetForwardUnknown(true)
	cs = r.Candidates("future-model-x")
	checkCands(t, cs, "opencode-go/future-model-x", "opencode-zen/future-model-x", "openrouter/future-model-x")
	for _, c := range cs {
		if !c.IsWildcard || !c.ShouldFailoverOnClientError() {
			t.Fatalf("wildcard candidate = %+v", c)
		}
	}
	if r.Candidates("hy3")[0].ShouldFailoverOnClientError() {
		t.Fatal("listed candidate must not fail over on client error")
	}
	listed := r.Candidates("deepseek-v4-flash")[0].Provider
	r.ReportFailure(listed, ErrRateLimit)
	checkCands(t, r.Candidates("future-model-x"), "opencode-zen/future-model-x", "openrouter/future-model-x")
	strict := New([]TierInput{
		{Name: "primary", Providers: []ProviderInput{pin("commandcode", "https://cc", "deepseek/deepseek-v4.1-flash")}},
		{Name: "spare", Providers: []ProviderInput{pin("openrouter", "https://or", "openai/gpt-4o-mini")}},
	}, DefaultCooldownPolicy())
	strict.SetForwardUnknown(true)
	cc := strict.Candidates("deepseek/deepseek-v4.1-flash")[0].Provider
	strict.ReportFailure(cc, ErrRateLimit)
	for _, model := range []string{"deepseek/deepseek-v4.1-flash", "commandcode/deepseek/deepseek-v4.1-flash"} {
		checkCands(t, strict.Candidates(model))
		if rem, found := strict.MinCooldownForModel(model, true); !found || rem <= 0 {
			t.Fatalf("MinCooldown(%q) = %v, %v", model, rem, found)
		}
	}
	if _, found := strict.MinCooldownForModel("nobody-lists-this", false); found {
		t.Fatal("unknown model must not be found in strict mode")
	}
	if cs := strict.Candidates("future-model-x"); len(cs) != 1 || cs[0].Provider.Provider.Name != "openrouter" || !cs[0].IsWildcard {
		t.Fatalf("unknown model fan-out = %+v", cs)
	}
	fb := New(mkTiers(), DefaultCooldownPolicy())
	checkCands(t, fb.CandidatesWithFallbacks("m1", []string{"m2", "m1", "m3", ""}), "a/m1", "b/m2", "c/m3")
}
func TestDiscovery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer K" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"model-a"},{"id":"model-a"},{"id":"model-b"}]}`)
	}))
	defer srv.Close()
	t.Setenv("DISCOVERY_KEY", "K")
	newR := func(base string, models []string) *Router {
		return New([]TierInput{{Name: "t", Providers: []ProviderInput{{Name: "disc", Kind: "openai", BaseURL: base, APIKeyEnv: "DISCOVERY_KEY", Models: models}}}}, DefaultCooldownPolicy())
	}
	r := newR(srv.URL+"/v1", []string{"explicit"})
	if refreshed, added := r.DiscoverModelsWithStats(nil, nil); refreshed != 1 || added != 2 {
		t.Fatalf("discovery = %d refreshed, %d added", refreshed, added)
	}
	if r.LastDiscoveryUnix() == 0 {
		t.Fatal("discovery timestamp not stamped")
	}
	checkCands(t, r.Candidates("explicit"), "disc/explicit")
	checkCands(t, r.Candidates("model-a"), "disc/model-a")
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	warned := false
	bad := newR(deadURL, []string{"explicit"})
	if n := bad.DiscoverModels(nil, func(string, error) { warned = true }); n != 0 || !warned {
		t.Fatalf("failed discovery = %d, warned=%v", n, warned)
	}
	checkCands(t, bad.Candidates("explicit"), "disc/explicit")
}
func TestReset(t *testing.T) {
	tiers := mkModelTiers()
	r := New(tiers, DefaultCooldownPolicy())
	p := r.Candidates("hy3")[0].Provider
	r.ReportFailure(p, ErrServer)
	r.Reset(tiers, DefaultCooldownPolicy())
	if r.CooldownRemaining(p) <= 0 {
		t.Fatal("unchanged endpoint lost its cooldown")
	}
	changed := []TierInput{{Name: "subscription", Providers: []ProviderInput{pin("opencode-go", "https://elsewhere", "hy3")}}}
	policy := CooldownPolicy{Base: time.Second, Max: time.Minute, MaxHits: 3}
	r.Reset(changed, policy)
	if r.Policy() != policy || len(r.Status()) != 1 || r.Status()[0].CooldownRemaining != 0 || r.Status()[0].Failures != 0 {
		t.Fatalf("repaired endpoint kept state: %+v", r.Status())
	}
	r.Reset([]TierInput{{Name: "t", Providers: []ProviderInput{pin("opencode-zen", "https://zen", "hy3")}}}, DefaultCooldownPolicy())
	if r.Len() != 1 || r.Status()[0].Provider != "opencode-zen" {
		t.Fatalf("removed providers survived: %+v", r.Status())
	}
}
