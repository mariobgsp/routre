package proxy

import (
	"bytes"
	"encoding/json"
)

func sanitizeResponsesPayload(body []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc map[string]any
	if dec.Decode(&doc) != nil {
		return body
	}
	changed := false
	if _, ok := doc["previous_response_id"]; ok {
		delete(doc, "previous_response_id")
		changed = true
	}
	if items, ok := doc["input"].([]any); ok {
		kept := make([]any, 0, len(items))
		for _, it := range items {
			m, ok := it.(map[string]any)
			if !ok {
				kept = append(kept, it)
				continue
			}
			if m["type"] == "reasoning" {
				changed = true
				continue
			}
			if _, has := m["encrypted_content"]; has {
				delete(m, "encrypted_content")
				changed = true
			}
			kept = append(kept, it)
		}
		if changed {
			doc["input"] = kept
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
func responsesCacheable(body []byte) bool {
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return false
	}
	if _, ok := doc["previous_response_id"]; ok {
		return false
	}
	raw, ok := doc["input"]
	if !ok || len(raw) == 0 {
		return true
	}
	if bytes.Contains(raw, []byte(`"encrypted_content"`)) {
		return false
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return !bytes.Contains(raw, []byte("reasoning"))
	}
	for _, it := range items {
		var typ string
		if json.Unmarshal(it["type"], &typ) == nil && typ == "reasoning" {
			return false
		}
		if _, has := it["encrypted_content"]; has {
			return false
		}
	}
	return true
}
func cacheableRequest(clientFmt apiFormat, processed []byte) bool {
	return clientFmt != fmtResponses || responsesCacheable(processed)
}
func isReasoningStateError(status int, errBody []byte) bool {
	if status != 400 {
		return false
	}
	low := bytes.ToLower(errBody)
	return bytes.Contains(low, []byte("encrypted_content")) ||
		(bytes.Contains(low, []byte("reasoning")) && bytes.Contains(low, []byte("not issued")))
}
