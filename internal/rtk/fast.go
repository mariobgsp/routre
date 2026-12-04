package rtk

import (
	"strings"
	"time"

	"github.com/mariobgsp/routre/internal/jsonx"
)

type replacement struct {
	start, end int
	val        []byte
}

// ApplyBody compresses a request body by splicing only the rewritten tool
// strings, instead of decoding the whole body into maps and re-marshalling it.
// It reports whether anything changed, the estimated tokens saved, and whether
// the time budget cut the walk short.
func (r *RTK) ApplyBody(in []byte) (out []byte, changed bool, saved int, partial bool) {
	r.mu.RLock()
	cfg := r.cfg
	r.mu.RUnlock()
	if !cfg.Enabled || len(in) < cfg.MinBytes {
		return in, false, 0, false
	}
	var repl []replacement
	deadline := r.deadline(cfg)
	over := func() bool { return !deadline.IsZero() && time.Now().After(deadline) }
	scratch := make([]byte, 0, 1<<16)
	compress := func(vs, ve int) {
		if ve-vs < 2 || in[vs] != '"' || over() {
			partial = partial || over()
			return
		}
		raw := in[vs+1 : ve-1]
		if len(raw) < cfg.MinBytes || len(raw) > cfg.MaxBytes*2 {
			return
		}
		scratch = jsonx.Unescape(raw, scratch[:0])
		text := string(scratch)
		cand, ok := compressText(cfg, text)
		if !ok {
			return
		}
		val := jsonx.AppendString(nil, cand)
		if len(val) >= ve-vs {
			return
		}
		repl = append(repl, replacement{start: vs, end: ve, val: val})
		saved += tokenizeEstimate(text) - tokenizeEstimate(cand)
	}
	var blocks func(start, end int, toolOnly bool)
	blocks = func(start, end int, toolOnly bool) {
		jsonx.Array(in, start, func(bs, be int) bool {
			if over() {
				partial = true
				return false
			}
			var typ string
			var ts, te, cs, ce int
			hasText, hasContent := false, false
			jsonx.Object(in, bs, func(k []byte, vs, ve int) bool {
				switch string(k) {
				case "type":
					typ, _, _ = jsonx.Unquote(in, vs)
				case "text":
					ts, te, hasText = vs, ve, true
				case "content":
					cs, ce, hasContent = vs, ve, true
				}
				return true
			})
			switch typ {
			case "tool_result":
				if hasContent {
					if in[cs] == '"' {
						compress(cs, ce)
					} else if in[cs] == '[' {
						blocks(cs, ce, true)
					}
				}
			case "text", "input_text", "output_text":
				if toolOnly && hasText && in[ts] == '"' {
					compress(ts, te)
				}
			}
			return true
		})
	}
	message := func(ms, me int) {
		var role string
		var cs, ce int
		hasContent := false
		jsonx.Object(in, ms, func(k []byte, vs, ve int) bool {
			switch string(k) {
			case "role":
				role, _, _ = jsonx.Unquote(in, vs)
			case "content":
				cs, ce, hasContent = vs, ve, true
			}
			return true
		})
		if !hasContent {
			return
		}
		if in[cs] == '"' {
			if role == "tool" {
				compress(cs, ce)
			}
		} else if in[cs] == '[' {
			blocks(cs, ce, role == "tool")
		}
	}
	item := func(is, ie int) {
		var typ, role string
		var cs, ce, os, oe int
		hasContent, hasOutput := false, false
		jsonx.Object(in, is, func(k []byte, vs, ve int) bool {
			switch string(k) {
			case "type":
				typ, _, _ = jsonx.Unquote(in, vs)
			case "role":
				role, _, _ = jsonx.Unquote(in, vs)
			case "content":
				cs, ce, hasContent = vs, ve, true
			case "output":
				os, oe, hasOutput = vs, ve, true
			}
			return true
		})
		switch typ {
		case "function_call_output":
			if hasOutput && in[os] == '"' {
				compress(os, oe)
			}
		case "message":
			if role != "tool" && role != "function" && role != "developer" {
				return
			}
			if !hasContent {
				return
			}
			if in[cs] == '"' {
				compress(cs, ce)
			} else if in[cs] == '[' {
				blocks(cs, ce, true)
			}
		}
	}
	_, ok := jsonx.Object(in, 0, func(k []byte, vs, ve int) bool {
		switch string(k) {
		case "messages":
			jsonx.Array(in, vs, func(ms, me int) bool {
				message(ms, me)
				return !partial
			})
		case "input":
			jsonx.Array(in, vs, func(is, ie int) bool {
				item(is, ie)
				return !partial
			})
		}
		return !partial
	})
	if !ok || len(repl) == 0 {
		return in, false, 0, partial
	}
	out = make([]byte, 0, len(in))
	last := 0
	for _, p := range repl {
		if p.start < last {
			return in, false, 0, partial
		}
		out = append(out, in[last:p.start]...)
		out = append(out, p.val...)
		last = p.end
	}
	out = append(out, in[last:]...)
	if len(out) >= len(in) {
		return in, false, 0, partial
	}
	return out, true, saved, partial
}

func tokenizeEstimate(s string) int {
	if s == "" {
		return 0
	}
	n := len(s)/4 + strings.Count(s, "\n")/2
	if n < 1 {
		n = 1
	}
	return n
}
