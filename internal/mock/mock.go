package mock

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type Server struct {
	mu             sync.Mutex
	ln             net.Listener
	http           *http.Server
	Name           string
	FailWith       int
	FailBody       string
	FailRetryAfter string
	FailOnce       bool
	ResetConn      bool
	AbortMid       bool
	Stream         bool
	Anthropic      bool
	Gemini         bool
	Count          atomic.Int64
	LastBody       atomic.Value
	LastHeader     atomic.Value
	Delay          time.Duration
	models         []string
}

func New(name string) (*Server, error) { return NewAt(name, "127.0.0.1:0") }
func NewAt(name, addr string) (*Server, error) {
	m := &Server{Name: name}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	m.ln = ln
	mux := http.NewServeMux()
	mux.HandleFunc("/", m.handle)
	m.http = &http.Server{Handler: mux}
	go func() { _ = m.http.Serve(ln) }()
	return m, nil
}
func (m *Server) URL() string { return "http://" + m.ln.Addr().String() }
func (m *Server) Close()      { _ = m.http.Close() }
func (m *Server) set(fn func(*Server)) {
	m.mu.Lock()
	fn(m)
	m.mu.Unlock()
}
func (m *Server) SetFail(status int)      { m.set(func(s *Server) { s.FailWith = status }) }
func (m *Server) SetFailBody(body string) { m.set(func(s *Server) { s.FailBody = body }) }
func (m *Server) SetResetConn(on bool)    { m.set(func(s *Server) { s.ResetConn = on }) }
func (m *Server) SetStream(on bool)       { m.set(func(s *Server) { s.Stream = on }) }
func (m *Server) SetAbortMid(on bool)     { m.set(func(s *Server) { s.AbortMid = on }) }
func (m *Server) SetAnthropic(on bool)    { m.set(func(s *Server) { s.Anthropic = on }) }
func (m *Server) SetGemini(on bool)       { m.set(func(s *Server) { s.Gemini = on }) }
func (m *Server) SetModels(models []string) {
	m.set(func(s *Server) { s.models = append([]string(nil), models...) })
}
func (m *Server) SetFailOnce(status int) {
	m.set(func(s *Server) {
		s.FailWith = status
		s.FailOnce = true
	})
}
func (m *Server) Requests() int64 { return m.Count.Load() }
func (m *Server) Body() []byte {
	v, _ := m.LastBody.Load().([]byte)
	return v
}
func (m *Server) Header() http.Header {
	v := m.LastHeader.Load()
	if v == nil {
		return http.Header{}
	}
	return v.(http.Header).Clone()
}
func (m *Server) handle(w http.ResponseWriter, r *http.Request) {
	m.Count.Add(1)
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		body = nil
	}
	m.LastBody.Store(append([]byte(nil), body...))
	m.LastHeader.Store(r.Header.Clone())
	m.mu.Lock()
	fail, failBody, failOnce := m.FailWith, m.FailBody, m.FailOnce
	reset, abort, stream := m.ResetConn, m.AbortMid, m.Stream
	anthropic, gemini, delay := m.Anthropic, m.Gemini, m.Delay
	models := append([]string(nil), m.models...)
	m.mu.Unlock()
	if r.URL.Path == "/v1/models" {
		data := make([]map[string]any, 0, len(models))
		for _, id := range models {
			data = append(data, map[string]any{"id": id, "object": "model"})
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
		return
	}
	abortNow := func() {
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
		}
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	if reset {
		abortNow()
		return
	}
	if fail != 0 {
		w.Header().Set("Content-Type", "application/json")
		if m.FailRetryAfter != "" {
			w.Header().Set("Retry-After", m.FailRetryAfter)
		}
		w.WriteHeader(fail)
		if failBody != "" {
			_, _ = w.Write([]byte(failBody))
		} else {
			_, _ = fmt.Fprintf(w, `{"error":{"message":"mock %s failure %d","type":"mock"}}`, m.Name, fail)
		}
		if failOnce {
			m.mu.Lock()
			m.FailWith, m.FailOnce = 0, false
			m.mu.Unlock()
		}
		return
	}
	streaming := stream || bytes.Contains(body, []byte(`"stream":true`)) || bytes.Contains(body, []byte(`"stream": true`))
	if gemini && r.URL.Query().Get("alt") == "sse" {
		streaming = true
	}
	if gemini {
		m.geminiResponse(w, streaming, m.Name)
		return
	}
	if !streaming {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"id":"mock-%s","object":"chat.completion","model":"mock-model","choices":[{"index":0,"message":{"role":"assistant","content":"mock response from %s"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4}}}`, m.Name, m.Name)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	write := func(ev string) bool {
		if _, err := w.Write([]byte(ev)); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	if anthropic {
		msgs := []string{
			fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_mock_%s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"mock-model\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"from-%s\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello-%s\"}}\n\n", m.Name, m.Name, m.Name),
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"world\"}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_mock_1\",\"name\":\"bash\",\"input\":{}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"ls\\\"}\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":7}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for i, ev := range msgs {
			if !write(ev) {
				return
			}
			if abort && i == 0 {
				abortNow()
				return
			}
		}
		return
	}
	if !write("data: " + fmt.Sprintf(`{"id":"mock-%s","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"from-%s"},"finish_reason":null}]}`, m.Name, m.Name) + "\n\n") {
		return
	}
	if abort {
		abortNow()
		return
	}
	_ = write("data: " + fmt.Sprintf(`{"id":"mock-%s","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20,"prompt_tokens_details":{"cached_tokens":6}}}`, m.Name) + "\n\n")
	_ = write("data: [DONE]\n\n")
}
func (m *Server) geminiResponse(w http.ResponseWriter, streaming bool, name string) {
	if !streaming {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"gemini response from %s"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`, name)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	_, _ = w.Write([]byte("data: " + `{"candidates":[{"content":{"parts":[{"text":"from-` + name + `"}]}}]}` + "\n\n"))
	_, _ = w.Write([]byte("data: " + `{"candidates":[{"content":{"parts":[]},"finishReason":"STOP"}]}` + "\n\n"))
	if flusher != nil {
		flusher.Flush()
	}
}
