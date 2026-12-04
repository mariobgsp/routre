package rtk

import (
	"bytes"
	"github.com/mariobgsp/routre/internal/jsonx"
	"github.com/mariobgsp/routre/internal/tokenize"
	"time"
)

type replacement struct {
	start, end int
	val        []byte
}
type fields struct {
	typ, role              string
	ts, te, cs, ce, os, oe int
	hasText, hasContent    bool
	hasOutput              bool
}

func scan(in []byte, i int) (fields, bool) {
	var f fields
	_, ok := jsonx.Object(in, i, func(k []byte, vs, ve int) bool {
		switch string(k) {
		case "type":
			f.typ, _, _ = jsonx.Unquote(in, vs)
		case "role":
			f.role, _, _ = jsonx.Unquote(in, vs)
		case "text":
			f.ts, f.te, f.hasText = vs, ve, true
		case "content":
			f.cs, f.ce, f.hasContent = vs, ve, true
		case "output":
			f.os, f.oe, f.hasOutput = vs, ve, true
		}
		return true
	})
	return f, ok
}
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
	bad := false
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
		saved += tokenize.EstimateFast(text) - tokenize.EstimateFast(cand)
	}
	var blocks func(start, end int, toolOnly bool) bool
	blocks = func(start, end int, toolOnly bool) bool {
		_, ok := jsonx.Array(in, start, func(bs, be int) bool {
			if over() {
				partial = true
				return false
			}
			f, ok := scan(in, bs)
			if !ok {
				bad = true
				return false
			}
			switch f.typ {
			case "tool_result":
				if f.hasContent {
					if in[f.cs] == '"' {
						compress(f.cs, f.ce)
					} else if in[f.cs] == '[' {
						return blocks(f.cs, f.ce, true)
					}
				}
			case "text", "input_text", "output_text":
				if toolOnly && f.hasText && in[f.ts] == '"' {
					compress(f.ts, f.te)
				}
			}
			return true
		})
		return ok && !bad
	}
	message := func(ms int, toolish bool) bool {
		f, ok := scan(in, ms)
		if !ok {
			bad = true
			return false
		}
		if !f.hasContent {
			return true
		}
		if in[f.cs] == '"' {
			if toolish || f.role == "tool" {
				compress(f.cs, f.ce)
			}
		} else if in[f.cs] == '[' {
			return blocks(f.cs, f.ce, toolish || f.role == "tool")
		}
		return true
	}
	end, ok := jsonx.Object(in, 0, func(k []byte, vs, ve int) bool {
		switch string(k) {
		case "messages":
			if _, ok := jsonx.Array(in, vs, func(ms, me int) bool {
				return message(ms, false) && !partial && !bad
			}); !ok {
				bad = true
			}
		case "input":
			if _, ok := jsonx.Array(in, vs, func(is, ie int) bool {
				f, ok := scan(in, is)
				if !ok {
					bad = true
					return false
				}
				switch f.typ {
				case "function_call_output":
					if f.hasOutput && in[f.os] == '"' {
						compress(f.os, f.oe)
					}
				case "message":
					if f.role == "tool" || f.role == "function" || f.role == "developer" {
						return message(is, true)
					}
				}
				return true
			}); !ok {
				bad = true
			}
		}
		return !partial && !bad
	})
	if !ok || bad || (!partial && len(bytes.TrimSpace(in[end:])) != 0) || len(repl) == 0 {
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
