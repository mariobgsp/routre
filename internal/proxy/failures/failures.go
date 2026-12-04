package failures

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

type Kind int

const (
	KindAllFailed Kind = iota
	KindProvidersUnavailable
	KindModelNotFound
)

var wireTypes = map[Kind]string{
	KindAllFailed: "all_providers_failed", KindProvidersUnavailable: "providers_unavailable", KindModelNotFound: "model_not_found",
}

func (k Kind) wireType() string {
	if t, ok := wireTypes[k]; ok {
		return t
	}
	return "unknown"
}

type Outcome struct {
	Provider string
	Kind     string
	Class    string
	Err      string
	Cooldown time.Duration
}
type wireEntry struct {
	Provider        string `json:"provider"`
	Kind            string `json:"kind,omitempty"`
	Class           string `json:"class,omitempty"`
	Error           string `json:"error,omitempty"`
	CooldownSeconds int64  `json:"cooldown_remaining_seconds,omitempty"`
}
type body struct {
	Error struct {
		Message         string      `json:"message"`
		Type            string      `json:"type"`
		Model           string      `json:"model"`
		CooldownSeconds int64       `json:"cooldown_seconds,omitempty"`
		Attempts        []wireEntry `json:"attempts,omitempty"`
	} `json:"error"`
}

func Render(w http.ResponseWriter, kind Kind, model string, outcomes []Outcome, retryAfter time.Duration) {
	body, header := RenderBody(kind, model, outcomes, retryAfter)
	for k, v := range header {
		w.Header()[k] = v
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write(body)
}

func RenderBody(kind Kind, model string, outcomes []Outcome, retryAfter time.Duration) ([]byte, http.Header) {
	b := buildBody(kind, model, outcomes)
	out, err := json.Marshal(b)
	if err != nil {
		out = []byte(fmt.Sprintf(`{"error":{"message":%q,"type":%q,"model":%q}}`,
			fmt.Sprintf("all providers for model %q failed", model), kind.wireType(), model))
	}
	h := http.Header{"Content-Type": []string{"application/json"}}
	if retryAfter > 0 {
		retryAfter = max(retryAfter, time.Second)
		h["Retry-After"] = []string{fmt.Sprintf("%d", int(retryAfter.Seconds()))}
	}
	return out, h
}

func RenderHuman(w io.Writer, outcomes []Outcome) {
	if len(outcomes) > 0 && allClass(outcomes, "overloaded") {
		free := slices.ContainsFunc(outcomes, func(o Outcome) bool {
			return strings.Contains(o.Provider, "-free") || strings.Contains(o.Err, "-free")
		})
		if free {
			fmt.Fprintln(w, "overloaded — free-tier capacity (not routre), retrying in 1s")
		} else {
			fmt.Fprintln(w, "overloaded — upstream capacity (not routre), retrying in 1s")
		}
		return
	}
	for _, o := range outcomes {
		if o.Class == "" || o.Class == "ok" {
			fmt.Fprintf(w, "  %-18s %-9s OK", o.Provider, o.Kind)
		} else {
			fmt.Fprintf(w, "  %-18s %-9s %s", o.Provider, o.Kind, o.Class)
			if o.Err != "" {
				fmt.Fprintf(w, " %s", o.Err)
			}
		}
		if o.Cooldown > 0 {
			fmt.Fprintf(w, "  cooldown=%s", o.Cooldown.Round(time.Second))
		}
		fmt.Fprintln(w)
	}
}
func buildBody(kind Kind, model string, outcomes []Outcome) body {
	var b body
	b.Error.Type = kind.wireType()
	b.Error.Model = model
	switch kind {
	case KindAllFailed:
		if strings.HasSuffix(model, "-free") && len(outcomes) > 0 && allClass(outcomes, "overloaded") {
			b.Error.Message = fmt.Sprintf("model %q overloaded — free-tier capacity (not routre), retry in 1s", model)
		} else {
			b.Error.Message = fmt.Sprintf("all providers for model %q failed", model)
		}
		b.Error.Attempts = dedup(outcomes)
	case KindProvidersUnavailable:
		b.Error.Message = fmt.Sprintf("all providers that serve model %q are cooling down", model)
		if min := minCooldown(outcomes); min > 0 {
			b.Error.CooldownSeconds = int64(min.Round(time.Second).Seconds())
		}
	case KindModelNotFound:
		b.Error.Message = fmt.Sprintf("no configured provider serves model %q (check config tiers/models)", model)
	}
	return b
}
func allClass(outcomes []Outcome, class string) bool {
	return !slices.ContainsFunc(outcomes, func(o Outcome) bool { return o.Class != class })
}

func dedup(outcomes []Outcome) []wireEntry {
	out := make([]wireEntry, 0, len(outcomes))
	idx := make(map[string]int, len(outcomes))
	for _, o := range outcomes {
		we := wireEntry{Provider: o.Provider, Kind: o.Kind, Error: o.Err}
		if o.Class != "" && o.Class != "ok" {
			we.Class = o.Class
		}
		if o.Cooldown > 0 {
			we.CooldownSeconds = int64(o.Cooldown.Round(time.Second).Seconds())
		}
		if i, ok := idx[o.Provider]; ok {
			out[i] = we
			continue
		}
		idx[o.Provider] = len(out)
		out = append(out, we)
	}
	return out
}
func minCooldown(outcomes []Outcome) time.Duration {
	var min time.Duration
	for _, o := range outcomes {
		if o.Cooldown > 0 && (min == 0 || o.Cooldown < min) {
			min = o.Cooldown
		}
	}
	return min
}
