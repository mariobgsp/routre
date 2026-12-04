package rtk

import (
	"github.com/mariobgsp/routre/internal/config"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Enabled   bool   `json:"enabled"`
	MinBytes  int    `json:"min_bytes"`
	MaxBytes  int    `json:"max_bytes"`
	Level     string `json:"level,omitempty"`
	ScanBytes int    `json:"scan_bytes,omitempty"`
	BudgetMS  int    `json:"budget_ms,omitempty"`
}

func DefaultConfig() Config {
	return Config{Enabled: true, MinBytes: 500, MaxBytes: 10 << 20, Level: "routre", ScanBytes: 512 << 10, BudgetMS: 150}
}

type RTK struct {
	mu  sync.RWMutex
	cfg Config
}

func New(cfg Config) *RTK { return &RTK{cfg: cfg} }
func (r *RTK) Reconfigure(cfg config.Config) {
	r.Update(Config{Enabled: cfg.RTK.Enabled, MinBytes: cfg.RTK.MinBytes, MaxBytes: cfg.RTK.MaxBytes, Level: cfg.RTK.Level, ScanBytes: cfg.RTK.ScanBytes, BudgetMS: cfg.RTK.BudgetMS})
}
func (r *RTK) Update(cfg Config) {
	r.mu.Lock()
	r.cfg = cfg
	r.mu.Unlock()
}
func (r *RTK) Enabled() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Enabled
}
func (r *RTK) Apply(in []byte) ([]byte, bool) {
	out, changed, _, _ := r.ApplyBody(in)
	return out, changed
}
func (r *RTK) deadline(cfg Config) time.Time {
	if cfg.BudgetMS <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(cfg.BudgetMS) * time.Millisecond)
}
func compressText(cfg Config, text string) (string, bool) {
	if len(text) < cfg.MinBytes || len(text) > cfg.MaxBytes {
		return text, false
	}
	work := text
	if cfg.ScanBytes > 0 && len(work) > cfg.ScanBytes {
		work = headTail(work, cfg.ScanBytes/2, cfg.ScanBytes/2)
	}
	aggressive := cfg.Level == "routre" || cfg.Level == "caveman"
	if hasGitDiff(work) {
		work = gitDiff(work)
	}
	var cand string
	if aggressive {
		cand = clip(work, 2, 40, 15, true)
	} else {
		cand = clip(work, 3, 120, 60, false)
	}
	if cand == "" || len(cand) >= len(text) {
		return text, false
	}
	return cand, true
}
func headTail(text string, head, tail int) string {
	if head < 0 || tail < 0 || len(text) <= head+tail {
		return text
	}
	h := text[:head]
	if i := strings.LastIndexByte(h, '\n'); i > 0 {
		h = h[:i]
	}
	ts := len(text) - tail
	if i := strings.IndexByte(text[ts:], '\n'); i >= 0 {
		ts += i + 1
	}
	if ts <= len(h) {
		return h
	}
	return h + "\n… [" + strconv.Itoa(ts-len(h)) + " bytes omitted]\n" + text[ts:]
}
func hasGitDiff(text string) bool {
	if len(text) > 1024 {
		text = text[:1024]
	}
	return strings.HasPrefix(text, "diff --git ") || strings.Contains(text, "\ndiff --git ")
}
func gitDiff(text string) string {
	var out []string
	changed := 0
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "diff --git ") {
			changed = 0
		}
		content := l != "" && (l[0] == ' ' || l[0] == '+' || l[0] == '-')
		if changed >= 10 && content {
			if changed == 10 {
				out = append(out, "… [diff lines omitted]")
			}
			continue
		}
		out = append(out, l)
		if content && (l[0] == '+' || l[0] == '-') {
			changed++
		}
	}
	return clip(strings.Join(out, "\n"), 1<<30, 80, 30, false)
}
func clip(text string, minRun, head, tail int, skipEmpty bool) string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		if skipEmpty && lines[i] == "" {
			i++
			continue
		}
		j := i + 1
		for j < len(lines) && lines[j] == lines[i] {
			j++
		}
		out = append(out, lines[i])
		if j-i >= minRun {
			out = append(out, "… ["+strconv.Itoa(j-i-1)+" repeated lines]")
		}
		i = j
	}
	if len(out) <= head+tail {
		return strings.Join(out, "\n")
	}
	res := append([]string{}, out[:head]...)
	res = append(res, "… ["+strconv.Itoa(len(out)-head-tail)+" lines omitted]")
	res = append(res, out[len(out)-tail:]...)
	return strings.Join(res, "\n")
}
