package proxy

import (
	"bytes"
	"encoding/json"
)

func injectPromptCache(body []byte) []byte {
	if !json.Valid(body) {
		return body
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc map[string]any
	if dec.Decode(&doc) != nil {
		return body
	}
	changed := false
	if sys, ok := doc["system"]; ok {
		switch s := sys.(type) {
		case []any:
			changed = markTextBlock(s, true) || changed
		case string:
			if s != "" {
				doc["system"] = []any{map[string]any{
					"type": "text", "text": s,
					"cache_control": map[string]any{"type": "ephemeral"},
				}}
				changed = true
			}
		}
	}
	if msgs, ok := doc["messages"].([]any); ok && len(msgs) > 0 {
		if last, ok := msgs[len(msgs)-1].(map[string]any); ok {
			if content, ok := last["content"].([]any); ok {
				changed = markTextBlock(content, false) || changed
			}
		}
	}
	if !changed {
		return body
	}
	if out, err := json.Marshal(doc); err == nil {
		return out
	}
	return body
}
func markTextBlock(blocks []any, first bool) bool {
	for i := 0; i < len(blocks); i++ {
		idx := i
		if !first {
			idx = len(blocks) - 1 - i
		}
		bm, ok := blocks[idx].(map[string]any)
		if !ok {
			continue
		}
		if t, _ := bm["type"].(string); t != "text" {
			continue
		}
		if _, already := bm["cache_control"]; already {
			return false
		}
		bm["cache_control"] = map[string]any{"type": "ephemeral"}
		return true
	}
	return false
}
