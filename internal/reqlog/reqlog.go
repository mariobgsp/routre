package reqlog

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

type Entry struct {
	Time             string  `json:"ts"`
	Client           string  `json:"client,omitempty"`
	Model            string  `json:"model,omitempty"`
	Provider         string  `json:"provider,omitempty"`
	UpstreamModel    string  `json:"upstream_model,omitempty"`
	Stream           bool    `json:"stream,omitempty"`
	Status           int     `json:"status,omitempty"`
	Class            string  `json:"class,omitempty"`
	PromptTokens     int64   `json:"prompt_tokens,omitempty"`
	CompletionTokens int64   `json:"completion_tokens,omitempty"`
	RTKSavedTokens   int64   `json:"rtk_saved_tokens,omitempty"`
	CacheReadTokens  int64   `json:"cache_read_tokens,omitempty"`
	CostUSD          float64 `json:"cost_usd,omitempty"`
	LatencyMS        int64   `json:"latency_ms,omitempty"`
	DialMS           int64   `json:"dial_ms,omitempty"`
	HeadersMS        int64   `json:"headers_ms,omitempty"`
	TTFBMS           int64   `json:"ttfb_ms,omitempty"`
	TotalMS          int64   `json:"total_ms,omitempty"`
}

var global struct {
	sync.Mutex
	path string
}

func SetPath(path string) { global.Lock(); global.path = path; global.Unlock() }

func Write(e Entry) {
	global.Lock()
	path := global.path
	global.Unlock()
	if e.Time == "" {
		e.Time = time.Now().Format(time.RFC3339)
	}
	data, err := json.Marshal(e)
	if err != nil {
		return
	}
	if path == "" {
		_, _ = os.Stderr.Write(append(data, '\n'))
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(data, '\n'))
}
