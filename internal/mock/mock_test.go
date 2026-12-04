package mock

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func post(t *testing.T, url string) (int, []byte, http.Header) {
	t.Helper()
	resp, err := http.Post(url+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"m","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}
func TestBasicsAndFailures(t *testing.T) {
	s, _ := New("a")
	defer s.Close()
	status, body, _ := post(t, s.URL())
	if status != 200 || !strings.Contains(string(body), "mock response from a") || s.Requests() != 1 || !bytes.Contains(s.Body(), []byte(`"model":"m"`)) {
		t.Fatalf("basic response: status=%d body=%s requests=%d", status, body, s.Requests())
	}
	s.SetFail(503)
	s.SetFailBody("boom")
	s.FailRetryAfter = "30"
	status, body, h := post(t, s.URL())
	if status != 503 || string(body) != "boom" || h.Get("Retry-After") != "30" {
		t.Fatalf("failure injection: %d %q %q", status, body, h.Get("Retry-After"))
	}
	s.SetFailOnce(401)
	if status, _, _ = post(t, s.URL()); status != 401 {
		t.Fatalf("first fail status=%d", status)
	}
	if status, _, _ = post(t, s.URL()); status != 200 {
		t.Fatalf("retry status=%d", status)
	}
}
func TestStreamingAndModels(t *testing.T) {
	s, _ := New("a")
	defer s.Close()
	s.SetStream(true)
	_, body, h := post(t, s.URL())
	if !strings.Contains(h.Get("Content-Type"), "text/event-stream") || !strings.Contains(string(body), "data: [DONE]") {
		t.Fatalf("stream response: %q %s", h.Get("Content-Type"), body)
	}
	s.SetModels([]string{"m1", "m2"})
	resp, err := http.Get(s.URL() + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Data []any `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Data) != 2 {
		t.Fatalf("models: %v %d", err, len(out.Data))
	}
}
