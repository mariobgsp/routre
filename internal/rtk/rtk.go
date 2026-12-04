// Package rtk implements Real-Time Kompression: heuristic, rule-based
// compression of tool_result content in LLM request bodies. It is a port of
// the approach used by 9router's open-sse/rtk (MIT), reimplemented for a
// low-RAM static binary: no local LM, no network calls, pure rules.
//
// Safety contract (fail-open):
//   - never grows a payload: a compression is only applied when it strictly
//     reduces size;
//   - never panics: malformed JSON is returned unchanged;
//   - bounded work: filters run on raw text, not on parsed structures.
package rtk

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/tokenize"
)

// Config controls compression behavior. The zero value is not usable;
// use DefaultConfig.
type Config struct {
	// Enabled turns the whole pipeline on/off.
	Enabled bool `json:"enabled"`
	// MinBytes: content smaller than this is never touched (avoids overhead
	// and churn on tiny tool results).
	MinBytes int `json:"min_bytes"`
	// MaxBytes: content larger than this is skipped (bounded work; very
	// large blobs are usually images/logs where heuristics do more harm).
	MaxBytes int `json:"max_bytes"`
	// Level: "" or "standard" (default pipeline) or "routre"
	// (routre level — ultra-aggressive: after the matched filter,
	// additionally strips blank lines, dedups runs of >=2 identical lines,
	// and keeps only head+tail of the result — head+tail bias per the
	// "lost in the middle" finding). Still obeys the fail-open contract:
	// output is used only when strictly smaller.
	Level string `json:"level,omitempty"`
	// ScanBytes bounds the bytes any single tool result may put through the
	// filter pipeline. A larger result is first reduced to its head+tail
	// (line-snapped, with an omission marker) so a 10 MiB blob cannot make
	// one request do multi-MiB line-splitting work. 0 = no bound. The
	// default (512 KiB) is far above real tool output, so filters still see
	// whole payloads in practice.
	ScanBytes int `json:"scan_bytes,omitempty"`
	// BudgetMS is the wall-clock budget for compressing one request body.
	// Once exceeded, the remaining segments are left verbatim; what was
	// already compressed is returned (never-grow contract preserved).
	// 0 = no budget.
	BudgetMS int `json:"budget_ms,omitempty"`
}

// DefaultConfig matches 9router RTK's operating window (500B..10MiB), on by
// default.
func DefaultConfig() Config {
	return Config{Enabled: true, MinBytes: 500, MaxBytes: 10 << 20, Level: "routre", ScanBytes: 512 << 10, BudgetMS: 150}
}

// RTK is a concurrency-safe compressor with a reloadable config.
type RTK struct {
	mu  sync.RWMutex
	cfg Config
}

// New creates an RTK with the given config.
func New(cfg Config) *RTK { return &RTK{cfg: cfg} }

// Update swaps the config (called on SIGHUP reload).
func (r *RTK) Reconfigure(cfg config.Config) {
	r.Update(Config{
		Enabled:   cfg.RTK.Enabled,
		MinBytes:  cfg.RTK.MinBytes,
		MaxBytes:  cfg.RTK.MaxBytes,
		Level:     cfg.RTK.Level,
		ScanBytes: cfg.RTK.ScanBytes,
		BudgetMS:  cfg.RTK.BudgetMS,
	})
}

func (r *RTK) Update(cfg Config) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg = cfg
}

// Enabled reports whether compression is currently on.
func (r *RTK) Enabled() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Enabled
}

// Apply runs the full pipeline over a JSON request body:
//  1. decode with UseNumber (preserves numeric fidelity);
//  2. walk messages and compress every tool/tool_result content;
//  3. re-marshal ONLY if something changed (otherwise original bytes are
//     returned unchanged, keeping cache keys stable).
//
// Returns the processed body (possibly identical to in) and a bool reporting
// whether compression happened. Never returns an error for malformed input;
// malformed input is returned unchanged with changed=false.
func (r *RTK) Apply(in []byte) (out []byte, changed bool) {
	out, changed, _, _ = r.ApplyBody(in)
	return out, changed
}

// applyWithDelta is Apply plus the capped-token delta (before - after) summed
// over the segments it actually rewrote. The delta is measured per changed
// segment, not over the whole body, so it costs O(changed bytes) and never a
// whole-body BPE pass.
func (r *RTK) applyWithDelta(in []byte) (out []byte, changed bool, savedTokens int) {
	r.mu.RLock()
	cfg := r.cfg
	r.mu.RUnlock()

	if !cfg.Enabled {
		return in, false, 0
	}
	if !json.Valid(in) {
		return in, false, 0
	}
	dec := json.NewDecoder(bytes.NewReader(in))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return in, false, 0
	}
	mutated, saved, _ := applyDocBudget(cfg, doc, r.deadline(cfg))
	if !mutated {
		return in, false, 0
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return in, false, 0
	}
	// Never grow: if re-marshaling somehow produced a larger payload
	// (whitespace normalization), keep the original.
	if len(out) >= len(in) {
		return in, false, 0
	}
	return out, true, saved
}

// ApplyDoc compresses tool content in doc in place. It reports whether
// anything changed and the capped-token delta (before - after) summed over the
// segments rewritten. The caller owns the document and the marshal, so the
// whole body is decoded exactly once.
func (r *RTK) ApplyDoc(doc map[string]any) (changed bool, savedTokens int) {
	changed, savedTokens, _ = r.ApplyDocBudget(doc)
	return changed, savedTokens
}

// ApplyDocBudget is ApplyDoc plus the over-budget flag: partial is true when
// cfg.BudgetMS elapsed before every segment was visited. The document is still
// valid — the segments that were compressed stay compressed, the rest are left
// verbatim, and the never-grow contract is unchanged.
func (r *RTK) ApplyDocBudget(doc map[string]any) (changed bool, savedTokens int, partial bool) {
	r.mu.RLock()
	cfg := r.cfg
	r.mu.RUnlock()
	if !cfg.Enabled {
		return false, 0, false
	}
	return applyDocBudget(cfg, doc, r.deadline(cfg))
}

// deadline returns the instant compression must stop by, or the zero time when
// no budget is configured.
func (r *RTK) deadline(cfg Config) time.Time {
	if cfg.BudgetMS <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(cfg.BudgetMS) * time.Millisecond)
}

// applyDocBudget is the mutation half shared by Apply and ApplyDocBudget. It
// stops visiting segments once deadline passes, so a body with hundreds of
// tool results can never hold the request path for the whole budget multiplied
// by the segment count.
func applyDocBudget(cfg Config, doc map[string]any, deadline time.Time) (changed bool, savedTokens int, partial bool) {
	mutated := false
	saved := 0
	over := func() bool { return !deadline.IsZero() && time.Now().After(deadline) }
	if messages, ok := doc["messages"].([]any); ok {
		for _, m := range messages {
			if over() {
				return mutated, saved, true
			}
			msg, ok := m.(map[string]any)
			if !ok {
				continue
			}
			if compressMessage(cfg, msg, &saved) {
				mutated = true
			}
		}
	}
	// Responses API: compress function_call_output + message text blocks.
	// Bench-gated safe: same compressText, fail-open, never-grow.
	if input, ok := doc["input"].([]any); ok {
		for _, it := range input {
			if over() {
				return mutated, saved, true
			}
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			if compressResponsesItem(cfg, m, &saved) {
				mutated = true
			}
		}
	}
	return mutated, saved, false
}

// recordSaved accumulates the estimated token delta of one rewritten segment.
// It deliberately uses Estimate, not CountCapped: CountCapped is exact below
// the 64 KiB cap, and a tool-heavy body has many sub-cap segments, so a
// per-segment exact BPE count would put whole-body-scale work (hundreds of ms)
// back on the request path. Estimate is O(segment bytes) with a tiny constant.
func recordSaved(saved *int, before, after string) {
	*saved += tokenize.Estimate(before) - tokenize.Estimate(after)
}

// compressResponsesItem compresses one Responses input item in place.
// function_call_output output + message text blocks only; reasoning items
// are left to the sanitizer. Same fail-open compressText contract.
func compressResponsesItem(cfg Config, m map[string]any, saved *int) bool {
	typ, _ := m["type"].(string)
	switch typ {
	case "function_call_output":
		s, ok := m["output"].(string)
		if !ok {
			return false
		}
		nc, ok := compressText(cfg, s)
		if !ok {
			return false
		}
		m["output"] = nc
		recordSaved(saved, s, nc)
		return true
	case "message":
		// Chat path only compresses tool output; user/developer prompts
		// stay verbatim. Match that here: role must be tool-ish.
		if role, _ := m["role"].(string); role != "tool" && role != "function" && role != "developer" {
			return false
		}
		c, ok := m["content"]
		if !ok {
			return false
		}
		if s, ok := c.(string); ok {
			nc, ok := compressText(cfg, s)
			if !ok {
				return false
			}
			m["content"] = nc
			recordSaved(saved, s, nc)
			return true
		}
		arr, ok := c.([]any)
		if !ok {
			return false
		}
		changed := false
		for _, b := range arr {
			bm, ok := b.(map[string]any)
			if !ok {
				continue
			}
			tt, _ := bm["type"].(string)
			if tt != "input_text" && tt != "output_text" && tt != "text" {
				continue
			}
			if ts, ok := bm["text"].(string); ok {
				if nc, ok := compressText(cfg, ts); ok {
					bm["text"] = nc
					recordSaved(saved, ts, nc)
					changed = true
				}
			}
		}
		return changed
	default:
		return false
	}
}

// compressMessage compresses one message's content in place. Reports whether
// anything changed. saved accumulates the capped-token delta of each rewrite.
func compressMessage(cfg Config, msg map[string]any, saved *int) bool {
	role, _ := msg["role"].(string)
	content, ok := msg["content"]
	if !ok {
		return false
	}
	switch c := content.(type) {
	case string:
		if role == "tool" {
			nc, ok := compressText(cfg, c)
			if !ok {
				return false
			}
			msg["content"] = nc
			recordSaved(saved, c, nc)
			return true
		}
		return false
	case []any:
		changed := false
		for _, blk := range c {
			b, ok := blk.(map[string]any)
			if !ok {
				continue
			}
			switch b["type"] {
			case "tool_result":
				// Claude tool_result: content is a string or an array of
				// {type:"text", text:"..."} blocks.
				if tc, ok := b["content"].(string); ok {
					if nc, ok2 := compressText(cfg, tc); ok2 {
						b["content"] = nc
						recordSaved(saved, tc, nc)
						changed = true
					}
				} else if arr, ok := b["content"].([]any); ok {
					for _, tb := range arr {
						tbm, ok := tb.(map[string]any)
						if !ok || tbm["type"] != "text" {
							continue
						}
						if ts, ok := tbm["text"].(string); ok {
							if nc, ok2 := compressText(cfg, ts); ok2 {
								tbm["text"] = nc
								recordSaved(saved, ts, nc)
								changed = true
							}
						}
					}
				}
			case "text":
				// OpenAI tool messages carry {type:"text", text:"..."}.
				if role == "tool" {
					if ts, ok := b["text"].(string); ok {
						if nc, ok2 := compressText(cfg, ts); ok2 {
							b["text"] = nc
							recordSaved(saved, ts, nc)
							changed = true
						}
					}
				}
			}
		}
		return changed
	}
	return false
}

// compressText applies the filter pipeline to one tool_result string.
// Returns the compressed text and whether it shrank.
//
// Work is bounded by cfg.ScanBytes: a result larger than the window is first
// reduced to its head+tail with an omission marker, so every downstream filter
// (line splitting, regex scoring, dedup) runs over a bounded string. The
// result is compared against the ORIGINAL length, so a bounded input still
// satisfies the never-grow contract.
func compressText(cfg Config, text string) (string, bool) {
	if len(text) < cfg.MinBytes || len(text) > cfg.MaxBytes {
		return text, false
	}
	work := text
	if cfg.ScanBytes > 0 && len(work) > cfg.ScanBytes {
		work = headTailBytes(work, cfg.ScanBytes/2, cfg.ScanBytes/2)
	}
	cand := filterByAutodetect(work)
	if cand == "" || len(cand) >= len(text) {
		return text, false
	}
	if cfg.Level == "routre" || cfg.Level == "caveman" { // caveman kept as alias
		cand = routrePass(cand)
	}
	if cand == "" || len(cand) >= len(text) {
		return text, false
	}
	return cand, true
}

// headTailBytes returns a bounded view of text: the first headBytes and the
// last tailBytes, snapped to line boundaries, with an omission marker between
// them. Unlike truncateAt it never splits the input into lines, so a multi-MiB
// blob costs O(headBytes+tailBytes) instead of one string per line.
func headTailBytes(text string, headBytes, tailBytes int) string {
	if headBytes < 0 || tailBytes < 0 || len(text) <= headBytes+tailBytes {
		return text
	}
	head := text[:headBytes]
	if i := strings.LastIndexByte(head, '\n'); i > 0 {
		head = head[:i]
	}
	tailStart := len(text) - tailBytes
	if i := strings.IndexByte(text[tailStart:], '\n'); i >= 0 {
		tailStart += i + 1
	}
	if tailStart <= len(head) {
		return head
	}
	return head + fmt.Sprintf("\n… [%d bytes omitted]\n", tailStart-len(head)) + text[tailStart:]
}

// routrePass is the routre-level post-filter: drop blank lines, dedup
// runs of >=2 identical lines, then cap at head+tail lines.
func routrePass(text string) string { return dedupTruncateOpt(text, 2, 40, 15, true) }

// ---------------------------------------------------------------------------
// Filters. Each filter is a pure function on raw text. The general contract:
// the output must be strictly smaller than the input for it to be used
// (enforced in compressText), and must preserve the head of the content.

// dedupConsecutive collapses runs of >=3 identical lines into one line plus a
// marker. Used by several filters.
func dedupConsecutive(text string, minRun int) string {
	lines := splitLines(text)
	if len(lines) < minRun {
		return text
	}
	var out []string
	for i := 0; i < len(lines); {
		j := i
		for j < len(lines) && lines[j] == lines[i] {
			j++
		}
		run := j - i
		if run >= minRun {
			out = append(out, lines[i], fmt.Sprintf("… [%d repeated lines]", run-1))
		} else {
			out = append(out, lines[i])
		}
		i = j
	}
	return joinLines(out)
}

// truncateAt caps text at head+tail lines around an omission marker.
func truncateAt(text string, head, tail int) string {
	lines := splitLines(text)
	if len(lines) <= head+tail {
		return text
	}
	var out []string
	out = append(out, lines[:head]...)
	out = append(out, fmt.Sprintf("… [%d lines omitted]", len(lines)-head-tail))
	out = append(out, lines[len(lines)-tail:]...)
	return joinLines(out)
}

func smartTruncate(text string) string { return truncateAt(text, 120, 60) }

// span is one retained output line: either a slice of text or a synthetic
// marker.
type span struct {
	s, e   int
	marker string
}

// spanBuf keeps the first head lines and a ring of the last tail lines while
// scanning, so dedup+truncate is one pass over the input instead of split,
// join, split again.
type spanBuf struct {
	head, tail int
	first      []span
	ring       []span
	total      int
}

func newSpanBuf(head, tail int) *spanBuf {
	if head < 0 {
		head = 0
	}
	if tail < 0 {
		tail = 0
	}
	return &spanBuf{head: head, tail: tail, first: make([]span, 0, head), ring: make([]span, tail)}
}

func (b *spanBuf) emit(s, e int, marker string) {
	if b.total < b.head {
		b.first = append(b.first, span{s: s, e: e, marker: marker})
	} else if b.tail > 0 {
		b.ring[(b.total-b.head)%b.tail] = span{s: s, e: e, marker: marker}
	}
	b.total++
}

func (b *spanBuf) render(text string, truncated bool) string {
	var sb strings.Builder
	write := func(sp span) {
		if sp.marker != "" {
			sb.WriteString(sp.marker)
		} else {
			sb.WriteString(text[sp.s:sp.e])
		}
	}
	first := b.first
	if len(first) > b.total {
		first = first[:b.total]
	}
	writeAll := func(spans []span, n int) {
		for i := 0; i < n; i++ {
			if i > 0 || sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			write(spans[i])
		}
	}
	writeAll(first, len(first))
	rest := b.total - len(first)
	if !truncated {
		writeAll(b.ring, rest)
		return sb.String()
	}
	if b.tail > 0 {
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		fmt.Fprintf(&sb, "… [%d lines omitted]", rest-b.tail)
		start := (b.total - b.head - b.tail) % b.tail
		for k := 0; k < b.tail; k++ {
			sb.WriteByte('\n')
			write(b.ring[(start+k)%b.tail])
		}
	}
	return sb.String()
}

// dedupTruncate is dedupConsecutive + truncateAt in one line pass.
func dedupTruncate(text string, minRun, head, tail int) string {
	return dedupTruncateOpt(text, minRun, head, tail, false)
}

// dedupTruncateOpt collapses runs of identical lines (optionally after
// dropping blank lines) and keeps head+tail lines, in one pass.
func dedupTruncateOpt(text string, minRun, head, tail int, skipEmpty bool) string {
	b := newSpanBuf(head, tail)
	i := 0
	prevS, prevE, run := 0, 0, 0
	flush := func() {
		if run == 0 {
			return
		}
		b.emit(prevS, prevE, "")
		if run >= minRun {
			b.emit(0, 0, "… ["+strconv.Itoa(run-1)+" repeated lines]")
		}
		run = 0
	}
	for {
		end := strings.IndexByte(text[i:], '\n')
		next := len(text) + 1
		if end < 0 {
			end = len(text)
		} else {
			end += i
			next = end + 1
		}
		if skipEmpty && end == i {
			if next > len(text) {
				break
			}
			i = next
			continue
		}
		if run > 0 && text[i:end] == text[prevS:prevE] {
			run++
		} else {
			flush()
			prevS, prevE, run = i, end, 1
		}
		if next > len(text) {
			break
		}
		i = next
	}
	flush()
	return b.render(text, b.total > head+tail)
}

type filter struct {
	name     string
	compress func(text string) string
}

// filterByAutodetect scores the first 1KiB of text against the known command
// shapes and applies the best-matching filter; falls back to smart-truncate.
// Scoring is one pass of byte checks: the old eleven regex scans cost ~23 ms
// per MiB of tool output, which was the largest request-path tax after JSON.
func filterByAutodetect(text string) string {
	peek := text
	if len(peek) > 1024 {
		peek = peek[:1024]
	}
	scores := scoreFilters(peek)
	best, bestScore := -1, 0
	for i, s := range scores {
		if s > bestScore {
			best, bestScore = i, s
		}
	}
	if bestScore < 1 || best < 0 {
		return smartTruncate(text)
	}
	return filters[best].compress(text)
}

var filters = []filter{
	{"git-diff", func(text string) string {
		lines := splitLines(text)
		var out []string
		changed := 0
		marker := false
		for _, l := range lines {
			if strings.HasPrefix(l, "diff --git ") {
				changed = 0
				marker = false
			}
			isContent := l != "" && (l[0] == ' ' || l[0] == '+' || l[0] == '-')
			if changed >= 10 && isContent {
				if !marker {
					out = append(out, "… [diff lines omitted]")
					marker = true
				}
				continue
			}
			out = append(out, l)
			if isContent && (l[0] == '+' || l[0] == '-') {
				changed++
			}
		}
		return truncateAt(joinLines(out), 80, 30)
	}},
	{"git-status", func(text string) string { return dedupConsecutive(text, 3) }},
	{"git-log", func(text string) string { return dedupTruncate(text, 3, 50, 15) }},
	{"grep", func(text string) string { return dedupTruncate(text, 3, 80, 40) }},
	{"find", func(text string) string { return dedupConsecutive(text, 3) }},
	{"ls", func(text string) string { return dedupConsecutive(text, 3) }},
	{"tree", func(text string) string { return dedupTruncate(text, 3, 80, 40) }},
	{"read-numbered", func(text string) string { return dedupConsecutive(text, 3) }},
	{"search-list", func(text string) string { return dedupConsecutive(text, 3) }},
	{"dedup-log", func(text string) string { return dedupConsecutive(text, 3) }},
	{"build-output", func(text string) string { return dedupTruncate(text, 3, 50, 25) }},
}

// scoreFilters computes every filter's evidence in a single line scan.
// Indexes match the filters slice.
func scoreFilters(peek string) [11]int {
	var sc [11]int
	for start := 0; start < len(peek); {
		end := strings.IndexByte(peek[start:], '\n')
		if end < 0 {
			end = len(peek)
		} else {
			end += start
		}
		line := peek[start:end]
		start = end + 1
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "diff --git ") {
			sc[0] += 3
		}
		if isGitStatus(line) {
			sc[1]++
		}
		if strings.HasPrefix(line, "commit ") && hexPrefix(line[7:], 7, 40) {
			sc[2] += 2
		} else if hexPrefix(line, 7, 40) && len(line) > 7 && isSpace(line[7]) {
			sc[2]++
		}
		sc[3] += grepScore(line)
		if isPathLine(line) {
			sc[4]++
		}
		if isLSLine(line) {
			sc[5]++
		}
		if isTreeLine(line) {
			sc[6] += 2
		}
		if isReadNumbered(line) {
			sc[7]++
		}
		if isSearchList(line) {
			sc[8]++
		}
		if isBuildLine(line) {
			sc[10]++
		}
	}
	sc[9] = repeatedRunScore(peek)
	return sc
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func hexPrefix(s string, min, max int) bool {
	n := 0
	for n < len(s) && n < max {
		c := s[n]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			break
		}
		n++
	}
	return n >= min
}

func isGitStatus(l string) bool {
	if len(l) < 2 || l[1] != ' ' {
		return false
	}
	switch l[0] {
	case 'M', 'A', 'D', 'R', 'C', 'U', 'T', 'X', '?':
		return true
	}
	return false
}

// grepScore counts `:digits:` occurrences, the shape of grep -n / rg -n.
func grepScore(l string) int {
	n := 0
	for i := 0; i < len(l); i++ {
		if l[i] != ':' {
			continue
		}
		j := i + 1
		for j < len(l) && l[j] >= '0' && l[j] <= '9' {
			j++
		}
		if j > i+1 && j < len(l) && l[j] == ':' {
			n++
			i = j
		}
	}
	return n
}

// isPathLine approximates ^(\./|/)?[^\s/]+(/[^\s/]+)*$: no whitespace, a
// slash, and every segment non-empty.
func isPathLine(l string) bool {
	slash := false
	seg := false
	for i := 0; i < len(l); i++ {
		c := l[i]
		if isSpace(c) {
			return false
		}
		if c == '/' {
			if !seg {
				return false
			}
			slash, seg = true, false
			continue
		}
		seg = true
	}
	return slash && seg
}

// isLSLine approximates ^\S+\s+\d+\s+\S+\s+\S+\s+\d+\s+.
func isLSLine(l string) bool {
	i := 0
	for field := 0; field < 5; field++ {
		for i < len(l) && isSpace(l[i]) {
			i++
		}
		if i >= len(l) {
			return false
		}
		s := i
		for i < len(l) && !isSpace(l[i]) {
			i++
		}
		digits := field == 1 || field == 4
		if digits {
			for j := s; j < i; j++ {
				if l[j] < '0' || l[j] > '9' {
					return false
				}
			}
		}
	}
	return true
}

func isTreeLine(l string) bool {
	s := strings.TrimLeft(l, " │")
	return strings.HasPrefix(s, "├── ") || strings.HasPrefix(s, "└── ")
}

func isReadNumbered(l string) bool {
	i := 0
	for i < len(l) && isSpace(l[i]) {
		i++
	}
	s := i
	for i < len(l) && l[i] >= '0' && l[i] <= '9' {
		i++
	}
	if i == s {
		return false
	}
	for i < len(l) && (l[i] == ' ' || l[i] == '\t') {
		i++
	}
	return i < len(l) && (l[i] == '|' || l[i] == ':')
}

func isSearchList(l string) bool {
	i := 0
	for i < len(l) && isSpace(l[i]) {
		i++
	}
	s := i
	for i < len(l) && l[i] >= '0' && l[i] <= '9' {
		i++
	}
	if i == s || i >= len(l) || (l[i] != '.' && l[i] != ')') {
		return false
	}
	i++
	return i < len(l) && isSpace(l[i])
}

func isBuildLine(l string) bool {
	for _, p := range [...]string{"error", "warning", "fatal", "undefined reference", "FAIL", "ok"} {
		if strings.HasPrefix(l, p) && len(l) > len(p) && isSpace(l[len(p)]) {
			return true
		}
	}
	return false
}

// repeatedRunScore returns how many repeated runs of >=3 identical lines
// appear in the peek (0 = none).
func repeatedRunScore(peek string) int {
	lines := splitLines(peek)
	score := 0
	for i := 0; i < len(lines); {
		j := i
		for j < len(lines) && lines[j] == lines[i] {
			j++
		}
		if j-i >= 3 {
			score += j - i
		}
		i = j
	}
	return score
}

// splitLines splits on \n, keeping trailing empty handling simple.
func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

func joinLines(lines []string) string {
	var b bytes.Buffer
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l)
	}
	return b.String()
}
