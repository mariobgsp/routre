package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mariobgsp/routre/internal/cache"
	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/jsonx"
	"github.com/mariobgsp/routre/internal/keystore"
	"github.com/mariobgsp/routre/internal/metrics"
	"github.com/mariobgsp/routre/internal/proxy/dialect"
	"github.com/mariobgsp/routre/internal/proxy/failures"
	"github.com/mariobgsp/routre/internal/reqlog"
	"github.com/mariobgsp/routre/internal/router"
	"github.com/mariobgsp/routre/internal/rtk"
	"github.com/mariobgsp/routre/internal/tokenize"
	"github.com/mariobgsp/routre/internal/usage"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Pipeline struct {
	handlers   *Handlers
	cfg        *config.Store
	router     *router.Router
	cache      *cache.Cache
	rtk        *rtk.RTK
	d          *dialect.Dialect
	httpClient *http.Client
	usage      *usage.Store
	metrics    *metrics.Metrics
	keys       *keystore.Store
	logger     *log.Logger
}

func NewPipeline(h *Handlers) *Pipeline {
	return &Pipeline{handlers: h, cfg: h.Cfg, router: h.Router, cache: h.Cache, rtk: h.RTK, d: dialect.New(), httpClient: h.HTTPClient, usage: h.Usage, metrics: h.Metrics, keys: h.Keys, logger: h.Logger}
}

type Request struct {
	Body         []byte
	Path, Client string
	Header       http.Header
}
type Response struct {
	StatusCode            int
	Body                  []byte
	ContentType, Provider string
	Header                http.Header
	FromCache             bool
	Phases                *Phases
}

func (p *Pipeline) candidates(requested string) []router.Candidate {
	return p.router.CandidatesWithFallbacks(requested, p.cfg.Get().Fallbacks)
}
func (p *Pipeline) cacheLookup(env *envelope, client, requested string, clientFmt apiFormat, processed []byte, wantSSE bool) (*cache.Entry, bool) {
	if !cacheableRequest(clientFmt, processed) {
		return nil, false
	}
	e, got, missReason := p.cache.GetWithReason(env.key)
	if got && e.SSE == wantSSE {
		saved := e.PromptTokens
		if saved == 0 {
			saved = tokenize.CountCapped(string(processed))
		}
		if saved > 0 {
			p.usage.Record(client, requested, 0, 0, 0, saved, usage.Prices{}, 0)
		}
		p.metrics.CacheHit()
		return &e, true
	}
	reason := string(missReason)
	if got {
		reason = "shape_mismatch"
	}
	p.metrics.CacheMissReason(reason)
	p.metrics.CacheMiss()
	return nil, false
}
func (p *Pipeline) Process(ctx context.Context, req Request) (Response, error) {
	resp, _, err := p.serve(ctx, req, nil, false)
	return resp, err
}
func (p *Pipeline) Stream(ctx context.Context, req Request, w http.ResponseWriter) (*Phases, error) {
	_, phases, err := p.serve(ctx, req, w, true)
	return phases, err
}
func (p *Pipeline) serve(ctx context.Context, req Request, w http.ResponseWriter, stream bool) (Response, *Phases, error) {
	api := apiFormat(dialect.DetectFormat(req.Path, req.Body))
	sanitized := req.Body
	if api == fmtResponses {
		sanitized = sanitizeResponsesPayload(req.Body)
	}
	env := newEnvelope(sanitized)
	env.applyRTK(p.rtk)
	if p.cfg.Get().Cache.Enabled {
		env.finish(false)
	}
	if env.rtkChanged {
		p.metrics.RTKApplied()
	}
	p.metrics.RTKSaved(int64(env.rtkSaved))
	if env.rtkPartial {
		p.metrics.RTKPartial()
	}
	requested, processed := env.requested, env.body
	streaming := !stream && dialect.IsStreaming(req.Body)
	if stream {
		debugf("stream request %q client=%q api=%v", requested, req.Client, api)
	} else {
		debugf("process request %q streaming=%v client=%q api=%v", requested, streaming, req.Client, api)
	}
	if stream {
		if e, ok := p.cacheLookup(env, req.Client, requested, api, processed, true); ok {
			w.Header().Set("Content-Type", e.ContentType)
			w.Header().Set("X-Llrouter-Cache", "hit")
			w.Header().Set("X-Llrouter-Streaming", "true")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(e.Body)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			return Response{}, nil, nil
		}
	} else if !streaming {
		if e, ok := p.cacheLookup(env, req.Client, requested, api, processed, false); ok {
			body, ct := e.Body, e.ContentType
			if api == fmtResponses && !bytes.Contains(body, []byte(`"object":"response"`)) {
				if wrapped, werr := dialect.OpenAIToResponses(body, requested); werr == nil {
					body, ct = wrapped, "application/json"
				}
			}
			return Response{StatusCode: 200, Body: body, ContentType: ct, Header: http.Header{"X-Llrouter-Cache": []string{"hit"}}, FromCache: true}, nil, nil
		}
	}
	cands := p.candidates(requested)
	if len(cands) == 0 {
		body, hdr := p.noCandidatesBody(requested)
		if stream {
			if hdr == nil {
				hdr = http.Header{"Content-Type": []string{"application/json"}}
			}
			copyHeader(w.Header(), hdr)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write(body)
			return Response{}, nil, &streamWritten{Status: http.StatusServiceUnavailable}
		}
		return Response{StatusCode: http.StatusServiceUnavailable, Body: body, Header: hdr}, nil, nil
	}
	if !stream && streaming {
		return Response{}, nil, fmt.Errorf("streaming request: use Stream")
	}
	t := p.cfg.Get().Timeouts
	runner := &candidateRunner{router: p.router, maxAttempt: 1 + retryTransientAttempts, refresh: p.handlers.refreshCredentials, candidateBudget: candidateFailoverBudget, requestBudget: requestFailoverBudget}
	if d := t.Candidate(); d > 0 && candidateFailoverBudget == DefaultCandidateFailoverBudget {
		runner.candidateBudget = d
	}
	if d := t.Request(); d > 0 && requestFailoverBudget == DefaultRequestFailoverBudget {
		runner.requestBudget = d
	}
	result := runner.Run(ctx, cands, func(ctx context.Context, cand router.Candidate, attempt int, budget time.Duration) evalResult {
		return p.evalAttempt(ctx, cand, w, req.Header, api, requested, req.Body, env, req.Client, api, budget, stream)
	})
	if !stream {
		if result.OK && result.Response != nil {
			r := *result.Response
			r.Phases = result.Phases
			return r, nil, nil
		}
		return p.processFailure(req.Client, requested, result), nil, nil
	}
	if result.OK {
		return Response{}, result.Phases, nil
	}
	if result.Emitted {
		if result.Written != nil {
			return Response{}, result.Phases, result.Written
		}
		return Response{}, result.Phases, nil
	}
	allOverloaded := allClass(result.TryLog, router.ErrOverloaded)
	result.TryLog = appendBudgetOutcome(result.TryLog, result)
	if len(result.TryLog) == 0 {
		debugf("all-failed with empty tryLog for %q — no upstream attempt recorded", requested)
		writeStatus(w, http.StatusBadGateway, emptyAttemptsBody(requested), "application/json")
		return Response{}, result.Phases, &streamWritten{Status: http.StatusBadGateway}
	}
	retryAfter := 5 * time.Second
	if allOverloaded {
		retryAfter = time.Second
	}
	failures.Render(w, failures.KindAllFailed, requested, result.TryLog, retryAfter)
	return Response{}, result.Phases, &streamWritten{Status: http.StatusServiceUnavailable}
}
func (p *Pipeline) noCandidatesBody(requested string) ([]byte, http.Header) {
	retryAfter, served := p.router.MinCooldownForModel(requested, p.cfg.Get().ForwardUnknown)
	if !served {
		body, _ := failures.RenderBody(failures.KindModelNotFound, requested, nil, 0)
		return body, nil
	}
	retryAfter = max(retryAfter, time.Second)
	return failures.RenderBody(failures.KindProvidersUnavailable, requested, []failures.Outcome{{Provider: "*", Cooldown: retryAfter}}, retryAfter)
}
func appendBudgetOutcome(tryLog []failures.Outcome, result runnerResult) []failures.Outcome {
	if !result.BudgetExhausted {
		return tryLog
	}
	return append(tryLog, failures.Outcome{Provider: "*", Class: "failover_budget", Err: fmt.Sprintf("failover budget %s exhausted before trying %d candidate(s)", result.Budget, result.Untried)})
}
func allClass(tryLog []failures.Outcome, class router.ErrClass) bool {
	return len(tryLog) > 0 && !slices.ContainsFunc(tryLog, func(e failures.Outcome) bool { return e.Class != class.String() })
}
func (p *Pipeline) processFailure(client, requested string, result runnerResult) Response {
	tryLog := appendBudgetOutcome(result.TryLog, result)
	allClient, allAuth, allCredits := allClass(tryLog, router.ErrClient), allClass(tryLog, router.ErrAuth), allClass(tryLog, router.ErrCredits)
	jsonHdr := http.Header{"Content-Type": []string{"application/json"}}
	switch {
	case allClient:
		p.metrics.Request(client, "*", requested, "client")
		body, hdr := failures.RenderBody(failures.KindModelNotFound, requested, tryLog, 0)
		return Response{StatusCode: http.StatusNotFound, Body: body, Header: hdr, Provider: tryLog[0].Provider}
	case allAuth || allCredits:
		class, typ, msg, status := "auth", "all_providers_unauthorized", "all configured providers rejected the request (auth). check API keys and model access.", http.StatusBadGateway
		if allCredits {
			class, typ, msg = "credits", "all_providers_insufficient_credits", "all configured providers rejected the request (insufficient credits). top up the account or use a model the provider serves for free."
			status = http.StatusPaymentRequired
		}
		p.metrics.Request(client, "*", requested, class)
		attempts, _ := json.Marshal(tryLog)
		body := []byte(fmt.Sprintf(`{"error":{"message":%q,"type":%q,"model":%q,"attempts":%s}}`, msg, typ, requested, attempts))
		return Response{StatusCode: status, Body: body, Header: jsonHdr, Provider: tryLog[0].Provider}
	}
	if len(tryLog) == 0 {
		debugf("all-failed with empty tryLog for %q — no upstream attempt recorded", requested)
		return Response{StatusCode: http.StatusBadGateway, Body: emptyAttemptsBody(requested), ContentType: "application/json"}
	}
	overloaded := !slices.ContainsFunc(tryLog, func(e failures.Outcome) bool {
		return e.Class != router.ErrOverloaded.String() && e.Class != router.ErrTimeout.String()
	})
	retryAfter := 5 * time.Second
	if overloaded {
		retryAfter = time.Second
	}
	p.metrics.Request(client, "*", requested, "all_failed")
	body, hdr := failures.RenderBody(failures.KindAllFailed, requested, tryLog, retryAfter)
	return Response{StatusCode: http.StatusServiceUnavailable, Body: body, Header: hdr, Provider: tryLog[0].Provider}
}

type streamWritten struct {
	Status   int
	Provider string
}

func (e *streamWritten) Error() string {
	return fmt.Sprintf("stream response already written: status %d", e.Status)
}
func emptyAttemptsBody(model string) []byte {
	msg := fmt.Sprintf("routre recorded no upstream attempt for model %q (all-failed state is a routre bug, please report it)", model)
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "internal_error", "model": model}})
	return body
}
func writeUpstreamError(w http.ResponseWriter, status int, ct string, body []byte, model string, retry retryInfo) {
	if status < 400 {
		status = http.StatusBadGateway
	}
	if len(body) == 0 {
		body = []byte(fmt.Sprintf(`{"error":{"message":"upstream returned HTTP %d","type":"upstream_error","model":%q}}`, status, model))
	}
	for k, vv := range passthroughHeaders(model, retry) {
		for _, v := range vv {
			w.Header().Set(k, v)
		}
	}
	writeStatus(w, status, body, ct)
}
func isNativeResponses(baseURL string) bool { return strings.Contains(baseURL, "opencode.ai") }
func (p *Pipeline) preparePayload(api apiFormat, clientFmt apiFormat, cand router.Candidate, requested string, processed []byte) ([]byte, error) {
	kind := cand.Provider.Provider.Kind
	if clientFmt == fmtResponses && (kind == "anthropic" || kind == "gemini") {
		return nil, fmt.Errorf("provider %s (kind=%s) cannot serve a Responses API request", cand.Provider.Provider.Name, kind)
	}
	if clientFmt == fmtResponses && isNativeResponses(cand.Provider.Provider.BaseURL) {
		return cand.Payload(sanitizeResponsesPayload(processed), requested), nil
	}
	if clientFmt == fmtResponses {
		translated, terr := dialect.ResponsesToOpenAI(processed)
		if terr != nil {
			return nil, terr
		}
		payload := cand.Payload(translated, requested)
		payload = clampPayload(payload, cand.Provider.Provider.MaxTokens)
		return payload, nil
	}
	payload := cand.Payload(processed, requested)
	if api != fmtResponses && api != apiFormat(dialect.KindToFormat(kind)) {
		translated, terr := p.d.Request(dialect.Format(api), dialect.KindToFormat(kind), processed)
		if terr != nil {
			return nil, terr
		}
		payload = translated
		if cand.Upstream != requested {
			var doc map[string]any
			if json.Unmarshal(payload, &doc) == nil {
				doc["model"] = cand.Upstream
				if out, err := json.Marshal(doc); err == nil {
					payload = out
				}
			}
		}
		payload = clampPayload(payload, cand.Provider.Provider.MaxTokens)
	}
	if kind == "anthropic" && p.cfg.Get().Cache.PromptCache {
		payload = injectPromptCache(payload)
	}
	return payload, nil
}
func (p *Pipeline) evalAttempt(ctx context.Context, cand router.Candidate, w http.ResponseWriter, header http.Header, api apiFormat, requested string, body []byte, env *envelope, client string, clientFmt apiFormat, budget time.Duration, streaming bool) evalResult {
	processed := env.body
	payload, perr := p.preparePayload(api, clientFmt, cand, requested, processed)
	if perr != nil {
		p.router.ReportFailure(cand.Provider, router.ErrClient)
		return evalResult{Err: perr, Class: router.ErrClient, Retryable: false}
	}
	kind := cand.Provider.Provider.Kind
	dummyReq := &http.Request{Header: header}
	var relayCtx context.Context
	var cancel context.CancelFunc
	var out http.ResponseWriter
	if streaming {
		relayCtx, cancel = context.WithCancel(ctx)
		out = w
	} else {
		timeout := generationBackstop
		if d := p.cfg.Get().Timeouts.Generation(); d > 0 {
			timeout = d
		}
		relayCtx, cancel = context.WithTimeout(ctx, timeout)
		out = &responseRecorder{header: make(http.Header)}
	}
	defer cancel()
	relayStart := time.Now()
	attempt := attemptBudget{Soft: budget, Ceiling: budget}
	if t := p.cfg.Get().Timeouts; candidateFailoverBudget == DefaultCandidateFailoverBudget && requestFailoverBudget == DefaultRequestFailoverBudget && t.ExtensionSeconds > 0 && budget > 0 {
		attempt.Ceiling = max(t.Header(), budget)
		if extra := budget + t.Extension(); extra < attempt.Ceiling {
			attempt.Ceiling = extra
		}
		attempt.Extension = t.Extension()
	}
	status, respBody, ct, retryAfter, susage, rerr := p.handlers.relay(relayCtx, out, cand.Provider.Provider.BaseURL, dummyReq, payload, streaming, kind, cand.Provider.Provider.APIKeyEnv, api, clientFmt, attempt, cacheableRequest(clientFmt, processed))
	if rerr == nil && clientFmt == fmtResponses && isReasoningStateError(status, respBody) {
		if sanitized := sanitizeResponsesPayload(processed); string(sanitized) != string(processed) {
			if sp, serr := p.preparePayload(api, clientFmt, cand, requested, sanitized); serr == nil {
				debugf("reasoning-state retry for %q", requested)
				if !streaming {
					out = &responseRecorder{header: make(http.Header)}
				}
				status, respBody, ct, retryAfter, susage, rerr = p.handlers.relay(relayCtx, out, cand.Provider.Provider.BaseURL, dummyReq, sp, streaming, kind, cand.Provider.Provider.APIKeyEnv, api, clientFmt, attempt, cacheableRequest(clientFmt, processed))
			}
		}
	}
	phases := &Phases{TotalMS: time.Since(relayStart).Milliseconds()}
	if rerr != nil {
		if router.IsStreamAborted(rerr) {
			return evalResult{OK: true, Err: rerr, Class: router.ErrStream, Emitted: streaming, Phases: phases}
		}
		if errors.Is(rerr, router.ErrMissingProviderKey) {
			return evalResult{Err: rerr, Class: router.ErrConfig, Retryable: false}
		}
		class := router.Classify(rerr)
		if !router.IsRetryableClass(class) {
			if !streaming {
				return evalResult{OK: true, Response: &Response{StatusCode: http.StatusBadGateway, Body: []byte(fmt.Sprintf(`{"error":{"message":%q,"type":"upstream_error"}}`, rerr.Error()))}, Err: rerr, Class: class, Retryable: false, Phases: phases}
			}
			p.metrics.Failure(cand.Provider.Provider.Name, class.String())
			writeStatus(w, http.StatusBadGateway,
				[]byte(fmt.Sprintf(`{"error":{"message":%q,"type":"upstream_error","model":%q}}`, rerr.Error(), requested)),
				"application/json")
			return evalResult{OK: true, Err: rerr, Class: class, Retryable: false, Emitted: true, Phases: phases,
				Written: &streamWritten{Status: http.StatusBadGateway, Provider: cand.Provider.Provider.Name}}
		}
		p.metrics.Failure(cand.Provider.Provider.Name, class.String())
		p.router.ReportFailureWithBackoff(cand.Provider, class, retryAfter.After)
		if class == router.ErrTimeout || class == router.ErrNetwork {
			p.handlers.CloseIdleUpstream()
		}
		return evalResult{Err: rerr, Class: class, Retryable: true}
	}
	if status >= 200 && status < 300 {
		p.router.ReportSuccess(cand.Provider)
		if streaming {
			prompt := susage.prompt
			if prompt == 0 {
				prompt = tokenize.CountCapped(string(processed))
			}
			p.usage.RecordFull(client, requested, prompt, susage.completion, int64(env.rtkSaved), 0, susage.cacheRead, susage.cacheCreation, pricesOf(p.cfg.Get(), cand.Provider.Provider.Name), 0)
			p.metrics.CacheRead(cand.Provider.Provider.Name, susage.cacheRead)
			p.metrics.CacheCreation(cand.Provider.Provider.Name, susage.cacheCreation)
			p.metrics.Request(client, cand.Provider.Provider.Name, requested, "ok")
			if susage.captureTruncated {
				p.metrics.CacheCaptureSkipped("truncated")
			} else if cacheableRequest(clientFmt, processed) && len(susage.captured) > 0 {
				p.cache.Put(env.key, cache.Entry{Body: susage.captured, ContentType: "text/event-stream", PromptTokens: susage.prompt, CompletionTokens: susage.completion, SSE: true})
			}
			return evalResult{OK: true, Phases: phases}
		}
		if ct == "" {
			ct = "application/json"
		}
		sendBody := respBody
		switch {
		case kind == "gemini" && clientFmt == fmtAnthropic:
			if ab, aerr := dialect.GeminiToAnthropic(respBody, requested); aerr == nil {
				respBody, sendBody = ab, ab
			}
		case kind == "gemini" && clientFmt != fmtResponses:
			if gb, gerr := dialect.GeminiToOpenAI(respBody, requested); gerr == nil {
				respBody, sendBody = gb, gb
			}
		case kind == "anthropic" && clientFmt == fmtOpenAI:
			if ab, aerr := dialect.AnthropicToOpenAIResponse(respBody); aerr == nil {
				respBody, sendBody = ab, ab
			}
		case clientFmt == fmtResponses && !isNativeResponses(cand.Provider.Provider.BaseURL):
			if wrapped, werr := dialect.OpenAIToResponses(respBody, requested); werr == nil {
				sendBody = wrapped
			}
		}
		prompt, completion, reportedCost, cacheRead, cacheCreation := usageFromBody(respBody, body)
		p.usage.RecordFull(client, requested, prompt, completion, int64(env.rtkSaved), 0, cacheRead, cacheCreation, pricesOf(p.cfg.Get(), cand.Provider.Provider.Name), reportedCost)
		if cacheableRequest(clientFmt, processed) {
			p.cache.Put(env.key, cache.Entry{Body: respBody, ContentType: ct, PromptTokens: prompt, CompletionTokens: completion})
		}
		p.metrics.Request(client, cand.Provider.Provider.Name, requested, "ok")
		p.metrics.CacheRead(cand.Provider.Provider.Name, cacheRead)
		p.metrics.CacheCreation(cand.Provider.Provider.Name, cacheCreation)
		hdr := http.Header{"Content-Type": []string{ct}, "X-Llrouter-Cache": []string{"miss"}, "X-Llrouter-Provider": []string{cand.Provider.Provider.Name}}
		if cand.IsFree {
			hdr.Set("X-Llrouter-Free", cand.Upstream)
		}
		return evalResult{OK: true, Response: &Response{StatusCode: status, Body: sendBody, ContentType: ct, Header: hdr, Provider: cand.Provider.Provider.Name}, Phases: phases}
	}
	name := cand.Provider.Provider.Name
	class := router.ClassifyStatusBody(status, respBody)
	errStatus := fmt.Errorf("provider %s: status %d (%v)", name, status, class)
	if class == router.ErrAuth || class == router.ErrCredits {
		if class == router.ErrCredits {
			p.metrics.Failure(name, class.String())
			p.router.ReportFailureWithBackoff(cand.Provider, class, retryAfter.After)
		}
		return evalResult{Err: errStatus, Class: class}
	}
	if !router.IsRetryableClass(class) {
		if cand.ShouldFailoverOnClientError() {
			return evalResult{Err: fmt.Errorf("provider %s rejected model %q (HTTP %d)", name, cand.Upstream, status), Class: class}
		}
		if streaming {
			writeUpstreamError(w, status, ct, respBody, requested, retryAfter)
			p.metrics.Failure(name, class.String())
			return evalResult{OK: true, Err: errStatus, Class: class, Emitted: true, Phases: phases, Written: &streamWritten{Status: status, Provider: name}}
		}
		hdr := passthroughHeaders(requested, retryAfter)
		if ct != "" {
			hdr.Set("Content-Type", ct)
		}
		return evalResult{OK: true, Response: &Response{StatusCode: status, Body: respBody, ContentType: ct, Header: hdr}, Class: class}
	}
	p.metrics.Failure(name, class.String())
	p.router.ReportFailureWithBackoff(cand.Provider, class, retryAfter.After)
	return evalResult{Err: errStatus, Class: class, Retryable: true}
}
func clampPayload(payload []byte, ceiling int64) []byte {
	if ceiling <= 0 {
		return payload
	}
	var doc map[string]any
	if json.Unmarshal(payload, &doc) != nil {
		return payload
	}
	changed := false
	if n, ok := jsonInt(doc["max_tokens"]); ok {
		var promptEst int64
		if msgs, ok := doc["messages"]; ok {
			if mb, err := json.Marshal(msgs); err == nil {
				promptEst = tokenize.ClampCount(string(mb))
			}
		}
		if maxAllowed := max(ceiling-promptEst-512, 1024); n > maxAllowed {
			doc["max_tokens"], changed = maxAllowed, true
		}
	}
	gc, ok := doc["generationConfig"].(map[string]any)
	if n, ok2 := jsonInt(gc["maxOutputTokens"]); ok && ok2 && n > ceiling {
		gc["maxOutputTokens"], changed = ceiling, true
	}
	if !changed {
		return payload
	}
	if out, err := json.Marshal(doc); err == nil {
		return out
	}
	return payload
}
func jsonInt(v any) (int64, bool) { f, ok := v.(float64); return int64(f), ok }

type responseRecorder struct{ header http.Header }

func (r *responseRecorder) Header() http.Header         { return r.header }
func (r *responseRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *responseRecorder) WriteHeader(int)             {}

type evalResult struct {
	OK                 bool
	Err                error
	Class              router.ErrClass
	Response           *Response
	Retryable, Emitted bool
	Written            *streamWritten
	Phases             *Phases
}
type evalFn func(ctx context.Context, cand router.Candidate, attempt int, budget time.Duration) evalResult
type refreshFn func(apiKeyEnv string) bool
type candidateRunner struct {
	router          *router.Router
	maxAttempt      int
	refresh         refreshFn
	candidateBudget time.Duration
	requestBudget   time.Duration
}

const DefaultCandidateFailoverBudget, DefaultRequestFailoverBudget = 45 * time.Second, 180 * time.Second

var candidateFailoverBudget, requestFailoverBudget = DefaultCandidateFailoverBudget, DefaultRequestFailoverBudget

type runnerResult struct {
	Response                     *Response
	TryLog                       []failures.Outcome
	OK, Emitted, BudgetExhausted bool
	Written                      *streamWritten
	Phases                       *Phases
	Untried                      int
	Budget                       time.Duration
}

func (r *candidateRunner) Run(ctx context.Context, cands []router.Candidate, eval evalFn) runnerResult {
	requestBudget, candidateBudget := r.requestBudget, r.candidateBudget
	tryLog := make([]failures.Outcome, 0, len(cands))
	deadline := time.Now().Add(requestBudget)
	skipped := 0
	for i, cand := range cands {
		if time.Until(deadline) <= 0 {
			skipped = len(cands) - i
			break
		}
		slice := min(time.Until(deadline)/time.Duration(len(cands)-i), candidateBudget)
		candDeadline := time.Now().Add(slice)
		var lastErr error
		var lastClass router.ErrClass
		tried := false
		for attempt := 0; attempt < r.maxAttempt; attempt++ {
			budget := time.Until(candDeadline)
			if budget <= 0 {
				break
			}
			tried = true
			res := eval(ctx, cand, attempt, budget)
			if res.OK {
				return runnerResult{OK: res.Err == nil, Emitted: res.Emitted, Response: res.Response, TryLog: tryLog, Written: res.Written, Phases: res.Phases}
			}
			if res.Emitted {
				return runnerResult{OK: false, TryLog: tryLog, Written: res.Written}
			}
			if res.Err != nil {
				lastErr, lastClass = res.Err, res.Class
			}
			if res.Class == router.ErrAuth && r.refresh != nil && r.refresh(cand.Provider.Provider.APIKeyEnv) {
				continue
			}
			if attempt+1 < r.maxAttempt && res.Retryable && res.Class == router.ErrNetwork {
				continue
			}
			break
		}
		if !tried {
			skipped++
			continue
		}
		entry := failures.Outcome{Provider: cand.Provider.Provider.Name, Kind: cand.Provider.Provider.Kind, Class: lastClass.String()}
		if lastErr != nil {
			entry.Err = lastErr.Error()
		}
		if r.router != nil {
			entry.Cooldown = r.router.CooldownRemaining(cand.Provider)
		}
		tryLog = append(tryLog, entry)
	}
	return runnerResult{OK: false, TryLog: tryLog, BudgetExhausted: skipped > 0, Untried: skipped, Budget: requestBudget}
}

const retryTransientAttempts, cacheKeyVersion = 1, "v3:"

type apiFormat = dialect.Format

const fmtUnknown, fmtOpenAI, fmtAnthropic, fmtResponses, fmtGemini = dialect.FormatUnknown, dialect.FormatOpenAI, dialect.FormatAnthropic, dialect.FormatResponses, dialect.FormatGemini

func (h *Handlers) route(w http.ResponseWriter, r *http.Request, _ apiFormat) {
	start := time.Now()
	client := clientName(r)
	var (
		entry  reqlog.Entry
		phases *Phases
	)
	defer func() {
		entry.LatencyMS = time.Since(start).Milliseconds()
		if phases != nil {
			entry.DialMS, entry.HeadersMS, entry.TTFBMS, entry.TotalMS = phases.DialMS, phases.HeadersMS, phases.TTFBMS, phases.TotalMS
		}
		reqlog.Write(entry)
	}()
	body, err := readBodyN(r.Body, maxRequestBody, r.ContentLength)
	if err != nil {
		entry = h.reject(w, client, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	if len(body) == 0 {
		entry = h.reject(w, client, http.StatusBadRequest, "empty request body")
		return
	}
	if h.pipeline != nil {
		ctx := r.Context()
		req := Request{Body: body, Path: r.URL.Path, Header: r.Header, Client: client}
		if dialect.IsStreaming(body) {
			var serr error
			phases, serr = h.pipeline.Stream(ctx, req, w)
			entry = streamOutcomeEntry(client, modelFromBody(body), serr)
			return
		}
		resp, perr := h.pipeline.Process(ctx, req)
		if perr == nil {
			phases = resp.Phases
			reqModel := modelFromBody(body)
			if resp.Provider != "" {
				reqModel = resp.Provider
			}
			class := statusClass(resp.StatusCode)
			if resp.FromCache {
				class = "cache"
			}
			entry = reqlog.Entry{Client: client, Model: reqModel, Provider: resp.Provider, Status: resp.StatusCode, Class: class, PromptTokens: tokenize.CountCapped(string(body))}
			copyHeader(w.Header(), resp.Header)
			if resp.ContentType != "" {
				w.Header().Set("Content-Type", resp.ContentType)
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(resp.Body)
			return
		}
	}
	model := modelFromBody(body)
	h.Metrics.Request(client, "", model, "all_failed")
	entry = reqlog.Entry{Client: client, Model: model, Status: http.StatusServiceUnavailable, Class: "all_failed"}
	w.Header().Set("Retry-After", "5")
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": map[string]any{"message": "all providers unavailable", "type": "all_providers_failed"},
	})
}
func (h *Handlers) reject(w http.ResponseWriter, client string, status int, msg string) reqlog.Entry {
	h.Metrics.Request(client, "", "", "error")
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": "invalid_request_error"},
	})
	return reqlog.Entry{Client: client, Status: status, Class: "error"}
}
func streamOutcomeEntry(client, model string, err error) reqlog.Entry {
	var sw *streamWritten
	if err == nil || (errors.As(err, &sw) && sw == nil) {
		return reqlog.Entry{Client: client, Model: model, Status: http.StatusOK, Class: "ok", Stream: true}
	}
	e := reqlog.Entry{Client: client, Model: model, Status: http.StatusServiceUnavailable, Class: "all_failed", Stream: true}
	if sw != nil {
		e.Status, e.Provider = sw.Status, sw.Provider
		e.Class = statusClass(sw.Status)
	}
	return e
}
func statusClass(status int) string {
	switch {
	case status >= 500:
		return "all_failed"
	case status >= 400:
		return "error"
	default:
		return "ok"
	}
}
func copyHeader(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}
func writeStatus(w http.ResponseWriter, status int, body []byte, ct string) {
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

type Phases struct {
	DialMS    int64 `json:"dial_ms"`
	HeadersMS int64 `json:"headers_ms"`
	TTFBMS    int64 `json:"ttfb_ms"`
	TotalMS   int64 `json:"total_ms"`
}

var debugEnabled, debugLogger = false, (*log.Logger)(nil)

func SetDebug(enabled bool, logger *log.Logger) { debugEnabled, debugLogger = enabled, logger }
func debugf(format string, args ...any) {
	if !debugEnabled {
		return
	}
	l := debugLogger
	if l == nil {
		l = log.Default()
	}
	l.Printf("[DEBUG proxy] "+format, args...)
}

var clientNeedles = [...]struct{ needle, name string }{
	{"opencode", "opencode"}, {"claude", "claude-code"}, {"codex", "codex"},
	{"cursor", "cursor"}, {"cline", "cline"}, {"continue", "continue"},
}

func clientName(r *http.Request) string {
	ua := strings.ToLower(r.Header.Get("User-Agent"))
	for _, c := range clientNeedles {
		if strings.Contains(ua, c.needle) {
			return c.name
		}
	}
	if ua != "" {
		return ua
	}
	return "unknown"
}
func modelFromBody(body []byte) string { return jsonx.Model(body) }
func usageFromBody(respBody, reqBody []byte) (prompt, completion int64, cost float64, cacheRead, cacheCreation int64) {
	var doc struct {
		Usage struct {
			PromptTokens             int64   `json:"prompt_tokens"`
			CompletionTokens         int64   `json:"completion_tokens"`
			Cost                     float64 `json:"cost"`
			CacheReadInputTokens     int64   `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64   `json:"cache_creation_input_tokens"`
			PromptTokensDetails      struct {
				CachedTokens        int64 `json:"cached_tokens"`
				CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &doc); err == nil && doc.Usage.PromptTokens > 0 {
		cacheRead, cacheCreation = doc.Usage.CacheReadInputTokens, doc.Usage.CacheCreationInputTokens
		if cacheRead == 0 {
			cacheRead = doc.Usage.PromptTokensDetails.CachedTokens
		}
		if cacheCreation == 0 {
			cacheCreation = doc.Usage.PromptTokensDetails.CacheCreationTokens
		}
		return doc.Usage.PromptTokens, doc.Usage.CompletionTokens, doc.Usage.Cost, cacheRead, cacheCreation
	}
	return tokenize.CountCapped(string(reqBody)), 0, 0, 0, 0
}
func pricesOf(c config.Config, providerName string) usage.Prices {
	for _, t := range c.Tiers {
		for _, p := range t.Providers {
			if p.Name == providerName {
				return usage.Prices{InputPerMillion: p.PriceIn, OutputPerMillion: p.PriceOut}
			}
		}
	}
	return usage.Prices{}
}

type envelope struct {
	body       []byte
	requested  string
	key        string
	rtkSaved   int
	rtkChanged bool
	rtkPartial bool
}

func newEnvelope(raw []byte) *envelope { return &envelope{body: raw, requested: jsonx.Model(raw)} }
func (e *envelope) applyRTK(r *rtk.RTK) bool {
	out, changed, saved, partial := r.ApplyBody(e.body)
	if changed {
		e.body = out
	}
	e.rtkChanged = e.rtkChanged || changed
	e.rtkSaved += saved
	e.rtkPartial = e.rtkPartial || partial
	return changed
}
func (e *envelope) finish(_ bool) { e.key = cacheKeyVersion + cache.Key(e.body) }

var generationBackstop = 5 * time.Minute

type firstByteBody struct {
	io.ReadCloser
	state    atomic.Int32
	timedOut atomic.Bool
	timer    *time.Timer
}

func (b *firstByteBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		if b.state.CompareAndSwap(0, 1) {
			b.timer.Stop()
		} else if b.state.Load() == 2 {
			return 0, errFirstByteTimeout
		}
	}
	return n, err
}
func (b *firstByteBody) onTimeout() {
	if b.state.CompareAndSwap(0, 2) {
		b.timedOut.Store(true)
		_ = b.ReadCloser.Close()
	}
}

var errFirstByteTimeout = errors.New("no upstream body byte within budget")

type retryInfo struct {
	After time.Duration
	Raw   string
}

func retryInfoFrom(h http.Header) retryInfo {
	raw := h.Get("Retry-After")
	return retryInfo{parseRetryAfter(raw), raw}
}
func passthroughHeaders(model string, retry retryInfo) http.Header {
	h := http.Header{}
	if model != "" {
		h.Set("X-Routre-Model", model)
	}
	if retry.Raw != "" {
		h.Set("Retry-After", retry.Raw)
	}
	if retry.After > 0 {
		h.Set("cooldown_seconds", strconv.FormatInt(int64(math.Ceil(retry.After.Seconds())), 10))
	}
	return h
}

type attemptBudget struct {
	Soft, Ceiling, Extension time.Duration
}
type upstreamTrace struct{ wroteRequest, extended atomic.Bool }

type headerWait struct {
	mu            sync.Mutex
	claimed       bool
	timer, timer2 *time.Timer
	cancel        context.CancelFunc
}

func (w *headerWait) claim() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.claimed {
		return false
	}
	w.claimed = true
	w.stopTimersLocked()
	return true
}
func (w *headerWait) onTimeout() {
	w.mu.Lock()
	if w.claimed {
		w.mu.Unlock()
		return
	}
	w.claimed = true
	w.stopTimersLocked()
	w.mu.Unlock()
	w.cancel()
}
func (w *headerWait) stopTimersLocked() {
	w.timer.Stop()
	if w.timer2 != nil {
		w.timer2.Stop()
	}
}
func (h *Handlers) doWithBudgetAdaptive(req *http.Request, b attemptBudget, tr *upstreamTrace) (*http.Response, context.CancelFunc, error) {
	soft, ceiling := b.Soft, max(b.Ceiling, b.Soft)
	if soft <= 0 {
		soft, ceiling = b.Ceiling, b.Ceiling
	}
	reqCtx, cancel := context.WithCancel(req.Context())
	w := &headerWait{cancel: cancel}
	w.mu.Lock()
	w.timer = time.AfterFunc(soft, func() {
		if b.Extension > 0 && tr != nil && tr.wroteRequest.Load() && ceiling > soft {
			extra := min(b.Extension, ceiling-soft)
			debugf("slow upstream: headers after %s, extending %s (ceiling %s)", soft, extra, ceiling)
			tr.extended.Store(true)
			w.mu.Lock()
			if !w.claimed {
				w.timer2 = time.AfterFunc(extra, w.onTimeout)
			}
			w.mu.Unlock()
			return
		}
		w.onTimeout()
	})
	w.mu.Unlock()
	resp, err := h.HTTPClient.Do(req.WithContext(reqCtx))
	if err != nil {
		ok := w.claim()
		cancel()
		if !ok {
			return nil, nil, fmt.Errorf("no upstream response headers within %s: %w", ceiling, context.DeadlineExceeded)
		}
		return nil, nil, err
	}
	if !w.claim() {
		_ = resp.Body.Close()
		cancel()
		return nil, nil, fmt.Errorf("no upstream response headers within %s: %w", soft, context.DeadlineExceeded)
	}
	return resp, cancel, nil
}
func (h *Handlers) buildUpstreamRequest(ctx context.Context, baseURL, kind, path string, payload []byte, r *http.Request, apiKeyEnv string, streaming bool) (*http.Request, error) {
	base := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(base, "/v1") {
		path = strings.TrimPrefix(path, "/v1")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if streaming {
		req.Header.Set("Accept", firstNonEmpty(r.Header.Get("Accept"), "text/event-stream"))
	}
	providerKey, missing := h.providerKey(apiKeyEnv)
	if missing {
		return nil, fmt.Errorf("provider key %s is not set (use `routre setup` or export it): %w", apiKeyEnv, router.ErrMissingProviderKey)
	}
	if kind == "anthropic" {
		req.Header.Set("X-Api-Key", providerKey)
		req.Header.Set("Anthropic-Version", firstNonEmpty(r.Header.Get("Anthropic-Version"), "2023-06-01"))
	} else {
		req.Header.Set("Authorization", "Bearer "+providerKey)
	}
	for _, hdr := range []string{"Anthropic-Version", "Anthropic-Beta", "OpenAI-Beta"} {
		if v := r.Header.Get(hdr); v != "" {
			req.Header.Set(hdr, v)
		}
	}
	if v := r.Header.Get("x-opencode-session"); v != "" {
		req.Header.Set("x-opencode-session", v)
	} else if isNativeResponses(baseURL) {
		req.Header.Set("x-opencode-session", opencodeSessionID())
	}
	return req, nil
}
func (h *Handlers) relay(ctx context.Context, w http.ResponseWriter, baseURL string, r *http.Request, payload []byte, streaming bool, kind, apiKeyEnv string, _ apiFormat, clientFmt apiFormat, budgets attemptBudget, capture bool) (int, []byte, string, retryInfo, streamUsage, error) {
	path := "/v1/chat/completions"
	switch {
	case clientFmt == fmtResponses && isNativeResponses(baseURL):
		path = "/v1/responses"
	case kind == "anthropic":
		path = "/v1/messages"
	case kind == "gemini":
		path = "/v1beta/models/" + modelFromBody(payload) + ":generateContent"
		if streaming {
			path += "?alt=sse"
		}
	}
	req, err := h.buildUpstreamRequest(ctx, baseURL, kind, path, payload, r, apiKeyEnv, streaming)
	if err != nil {
		return 0, nil, "", retryInfo{}, streamUsage{}, err
	}
	tr := &upstreamTrace{}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { tr.wroteRequest.Store(true) }}))
	headerStart := time.Now()
	resp, release, err := h.doWithBudgetAdaptive(req, budgets, tr)
	if err != nil {
		return 0, nil, "", retryInfo{}, streamUsage{}, err
	}
	bodyWindow := budgets.Soft
	if tr.extended.Load() {
		bodyWindow = budgets.Ceiling
	}
	bodyBudget := bodyWindow - time.Since(headerStart)
	if bodyBudget <= 0 {
		_ = resp.Body.Close()
		release()
		return 0, nil, "", retryInfo{}, streamUsage{}, fmt.Errorf("no upstream body byte within %s: %w", bodyWindow, context.DeadlineExceeded)
	}
	fb := &firstByteBody{ReadCloser: resp.Body}
	fb.timer = time.AfterFunc(bodyBudget, fb.onTimeout)
	resp.Body = fb
	defer release()
	defer fb.timer.Stop()
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, rerr := readBody(resp.Body, maxUpstreamError)
		if rerr != nil {
			if fb.timedOut.Load() || errors.Is(rerr, errFirstByteTimeout) {
				return 0, nil, "", retryInfo{}, streamUsage{}, fmt.Errorf("no upstream body byte within %s: %w", bodyBudget, context.DeadlineExceeded)
			}
			if streaming {
				return 0, nil, "", retryInfo{}, streamUsage{}, rerr
			}
			return 0, nil, "", retryInfo{}, streamUsage{}, fmt.Errorf("read upstream response: %w", rerr)
		}
		if streaming && h.Logger != nil {
			h.Logger.Printf("[DEBUG upstream] %s%s status=%d body=%.500s payload=%.500s", baseURL, path, resp.StatusCode, string(body), string(payload))
		}
		return resp.StatusCode, body, resp.Header.Get("Content-Type"), retryInfoFrom(resp.Header), streamUsage{}, nil
	}
	if !streaming {
		body, rerr := readBody(resp.Body, maxResponseRead)
		if rerr != nil {
			if fb.timedOut.Load() || errors.Is(rerr, errFirstByteTimeout) {
				return 0, nil, "", retryInfo{}, streamUsage{}, fmt.Errorf("no upstream body byte within %s: %w", bodyBudget, context.DeadlineExceeded)
			}
			return 0, nil, "", retryInfo{}, streamUsage{}, fmt.Errorf("read upstream response: %w", rerr)
		}
		return resp.StatusCode, body, resp.Header.Get("Content-Type"), retryInfoFrom(resp.Header), streamUsage{}, nil
	}
	to := apiFormat(dialect.KindToFormat(kind))
	if clientFmt == fmtResponses && isNativeResponses(baseURL) {
		to = fmtResponses
	}
	susage, serr := h.streamRelay(w, resp, clientFmt, to, capture)
	if serr != nil {
		if fb.timedOut.Load() || errors.Is(serr, errFirstByteTimeout) {
			return 0, nil, "", retryInfo{}, streamUsage{}, fmt.Errorf("no upstream body byte within %s: %w", bodyBudget, context.DeadlineExceeded)
		}
		return 0, nil, "", retryInfo{}, streamUsage{}, serr
	}
	return http.StatusOK, nil, "", retryInfo{}, susage, nil
}
func (h *Handlers) streamRelay(w http.ResponseWriter, resp *http.Response, from, to apiFormat, capture bool) (streamUsage, error) {
	var cap *captureWriter
	if capture {
		cap = &captureWriter{ResponseWriter: w, max: cache.MaxSingleEntryBytes}
		w = cap
	}
	copyHeader(w.Header(), resp.Header)
	w.Header().Set("X-Llrouter-Streaming", "true")
	if cap != nil {
		cap.pending = resp.StatusCode
	}
	flusher, _ := w.(http.Flusher)
	sniffer := newUsageSniffer(resp.Body)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	if from != to {
		err := dialect.New().Stream(dialect.Format(from), dialect.Format(to), sniffer, w, flush)
		sniffer.drainCarry()
		if err != nil {
			if errors.Is(err, dialect.ErrAborted) {
				return streamUsage{}, router.StreamAborted()
			}
			return streamUsage{}, err
		}
		return sniffer.usage().withCaptured(cap), nil
	}
	if to == fmtOpenAI {
		if err := relayOpenAIGuaranteeFinish(w, sniffer, flush); err != nil {
			return streamUsage{}, err
		}
		return sniffer.usage().withCaptured(cap), nil
	}
	buf := make([]byte, 32*1024)
	firstByte := true
	for {
		n, rerr := sniffer.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return streamUsage{}, nil
			}
			firstByte = false
			flush()
		}
		if rerr != nil {
			if rerr == io.EOF {
				sniffer.drainCarry()
				return sniffer.usage().withCaptured(cap), nil
			}
			if firstByte {
				return streamUsage{}, fmt.Errorf("upstream stream failed before first byte: %w", rerr)
			}
			return streamUsage{}, router.StreamAborted()
		}
	}
}

var syntheticFinishChunk = []byte(`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n")

type captureWriter struct {
	http.ResponseWriter
	buf       []byte
	max       int
	failed    bool
	truncated bool
	pending   int
}

func (c *captureWriter) commit() {
	if c.pending != 0 {
		c.ResponseWriter.WriteHeader(c.pending)
		c.pending = 0
	}
}
func (c *captureWriter) Write(p []byte) (int, error) {
	c.commit()
	n, err := c.ResponseWriter.Write(p)
	if err != nil {
		c.failed = true
		return n, err
	}
	if !c.failed {
		room := c.max - len(c.buf)
		if room <= 0 || len(p) > room {
			c.truncated = true
		}
		c.buf = append(c.buf, p[:max(0, min(room, len(p)))]...)
	}
	return n, nil
}
func (c *captureWriter) Flush() {
	c.commit()
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (u streamUsage) withCaptured(c *captureWriter) streamUsage {
	if c == nil {
		return u
	}
	if c.truncated {
		u.captureTruncated = true
	} else if !c.failed && len(c.buf) > 0 {
		u.captured = c.buf
	}
	return u
}
func relayOpenAIGuaranteeFinish(w io.Writer, upstream io.Reader, flush func()) error {
	br := bufio.NewReader(upstream)
	sawFinish := false
	for {
		raw, ok, err := readRawFrame(br)
		if ok {
			sawFinish = sawFinish || bytes.Contains(raw, []byte("\"finish_reason\":\""))
			if bytes.Contains(raw, []byte("[DONE]")) && !sawFinish {
				if _, werr := w.Write(syntheticFinishChunk); werr != nil {
					return nil
				}
				sawFinish = true
			}
			if _, werr := w.Write(raw); werr != nil {
				return nil
			}
			if flush != nil {
				flush()
			}
		}
		if err != nil {
			if err != io.EOF {
				return router.StreamAborted()
			}
			break
		}
	}
	if !sawFinish {
		if _, werr := w.Write(syntheticFinishChunk); werr == nil && flush != nil {
			flush()
		}
	}
	return nil
}
func readRawFrame(br *bufio.Reader) ([]byte, bool, error) {
	var buf []byte
	for {
		line, err := br.ReadString('\n')
		buf = append(buf, line...)
		if (len(line) > 0 && strings.TrimRight(line, "\r\n") == "") || err == io.EOF && len(buf) > 0 {
			return buf, true, nil
		}
		if err != nil {
			if err == io.EOF {
				return nil, false, io.EOF
			}
			return buf, false, err
		}
	}
}
