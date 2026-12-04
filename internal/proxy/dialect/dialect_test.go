package dialect

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func dec(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode: %v (%s)", err, b)
	}
	return m
}

func run(t *testing.T, from, to Format, src string) string {
	t.Helper()
	var b strings.Builder
	if err := New().Stream(from, to, strings.NewReader(src), &b, nil); err != nil {
		t.Fatalf("stream %s->%s: %v", from, to, err)
	}
	return b.String()
}

func has(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in:\n%s", w, got)
		}
	}
}

func frames(f ...string) string { return strings.Join(f, "\n\n") + "\n\n" }

func TestFormats(t *testing.T) {
	for _, c := range []struct {
		path, body string
		want       Format
	}{
		{"/v1/messages", `{}`, FormatAnthropic},
		{"/v1/responses", `{}`, FormatResponses},
		{"/v1/chat/completions", `{}`, FormatOpenAI},
		{"/x", `{"max_tokens":1}`, FormatAnthropic},
		{"/x", `{"max_tokens":1,"stream_options":{}}`, FormatOpenAI},
	} {
		if got := DetectFormat(c.path, []byte(c.body)); got != c.want {
			t.Fatalf("DetectFormat(%s,%s) = %v want %v", c.path, c.body, got, c.want)
		}
	}
	for _, c := range []struct {
		body string
		want bool
	}{{`{"stream":true}`, true}, {`{"stream":false}`, false}, {`{"messages":[{"content":"\"stream\":true"}]}`, false}} {
		if got := IsStreaming([]byte(c.body)); got != c.want {
			t.Fatalf("IsStreaming(%s) = %v", c.body, got)
		}
	}
	if KindToFormat("gemini") != FormatGemini || KindToFormat("openai") != FormatOpenAI || FormatResponses.String() != "responses" {
		t.Fatal("format mapping")
	}
	if _, err := New().Request(FormatOpenAI, FormatResponses, []byte(`{}`)); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("request unsupported: %v", err)
	}
	if err := New().Stream(FormatOpenAI, FormatResponses, strings.NewReader(""), io.Discard, nil); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("stream unsupported: %v", err)
	}
}

func TestOpenAIToAnthropicCacheControl(t *testing.T) {
	out, err := openAItoAnthropic([]byte(`{"model":"m","max_tokens":1,"system":"sys","messages":[{"role":"user","content":"first"},{"role":"tool","content":"sunny"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"},{"role":"assistant","content":"third"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	has(t, s, `"cache_control":{"type":"ephemeral"},"text":"sys"`, `"cache_control":{"type":"ephemeral"},"text":"second"`, `"cache_control":{"type":"ephemeral"},"text":"third"`, `"content":"sunny","type":"tool_result"`, `"max_tokens":4096`)
	if strings.Count(s, `"cache_control"`) != 3 {
		t.Fatalf("cache breakpoints = %d:\n%s", strings.Count(s, `"cache_control"`), s)
	}
}
func TestOpenAIToGemini(t *testing.T) {
	out, err := OpenAIToGemini([]byte(`{"model":"gemini","max_tokens":128,"temperature":0.5,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"},{"role":"assistant","content":"","tool_calls":[{"id":"c1","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}]},{"role":"tool","content":"ok"}],"tools":[{"function":{"name":"bash","description":"run","parameters":{"type":"object"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(out), `"model":"gemini"`, `"maxOutputTokens":128`, `"temperature":0.5`, `"systemInstruction"`, `"be brief"`, `"role":"model"`, `"functionCall"`, `"functionResponse"`, `"functionDeclarations"`, `"name":"bash"`)
}

func TestAnthropicRequests(t *testing.T) {
	body := []byte(`{"model":"m","max_tokens":10,"system":"sys","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"lookup","input":{"q":"x"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"sunny"}]}],"tools":[{"name":"lookup","description":"d","input_schema":{"type":"object"}}]}`)
	out, err := anthropicToOpenAI(body)
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(out), `"role":"system"`, `[tool_use id=t1 name=lookup input={\"q\":\"x\"}]`, `[tool_result] sunny`)
	out, err = anthropicToGemini(body)
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(out), `"systemInstruction"`, `"functionCall"`, `"functionDeclarations"`, `"name":"lookup"`, `"response":{"output":"sunny"}`)
}

func TestResponsesToOpenAI(t *testing.T) {
	out, err := ResponsesToOpenAI([]byte(`{"model":"m","instructions":"sys","max_output_tokens":12,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"function_call","call_id":"c1","name":"bash","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"ok"}],"tools":[{"type":"function","name":"bash","description":"run","parameters":{"type":"object"}}],"tool_choice":"auto","parallel_tool_calls":false}`))
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(out), `"role":"system"`, `"content":"hi"`, `"tool_calls"`, `"tool_call_id":"c1"`, `"max_tokens":4096`, `"type":"function"`, `"tool_choice":"auto"`, `"parallel_tool_calls":false`)
}

func TestAnthropicResponse(t *testing.T) {
	out, err := AnthropicToOpenAIResponse([]byte(`{"id":"msg","model":"claude","content":[{"type":"text","text":"hi"},{"type":"tool_use","id":"t1","name":"bash","input":{"cmd":"ls"}}],"stop_reason":"max_tokens","usage":{"input_tokens":10,"output_tokens":5}}`))
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(out), `"object":"chat.completion"`, `"finish_reason":"length"`, `"tool_calls"`, `"arguments":"{\"cmd\":\"ls\"}"`, `"prompt_tokens":10`, `"completion_tokens":5`)
}

func TestGeminiResponses(t *testing.T) {
	body := []byte(`{"candidates":[{"content":{"parts":[{"text":"hi"},{"functionCall":{"name":"lookup","args":{"q":"x"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":7}}`)
	out, err := GeminiToOpenAI(body, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(out), `"object":"chat.completion"`, `"finish_reason":"stop"`, `"tool_calls"`, `"id":"call_lookup"`, `"prompt_tokens":10`)
	out, err = GeminiToAnthropic(body, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(out), `"type":"message"`, `"stop_reason":"tool_use"`, `"id":"toolu_lookup"`, `"input":{"q":"x"}`, `"output_tokens":7`)
	for in, want := range map[string]string{"STOP": "stop", "MAX_TOKENS": "length", "SAFETY": "content_filter", "": "stop"} {
		if got := GeminiFinishToOpenAI(in); got != want {
			t.Fatalf("finish %q = %q want %q", in, got, want)
		}
	}
}

func TestOpenAIToResponses(t *testing.T) {
	out, err := OpenAIToResponses([]byte(`{"id":"c1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi","tool_calls":[{"id":"t1","function":{"name":"bash","arguments":"{}"}}]},"finish_reason":"length"}],"usage":{"prompt_tokens":9,"completion_tokens":6,"total_tokens":15}}`), "fallback")
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(out), `"object":"response"`, `"status":"incomplete"`, `"type":"output_text"`, `"type":"function_call"`, `"call_id":"t1"`, `"input_tokens":9`, `"output_tokens":6`)
}

func TestA2OStream(t *testing.T) {
	got := run(t, FormatOpenAI, FormatAnthropic, frames(
		`event: message_start`+"\n"+`data: {"type":"message_start","message":{"id":"msg_1","model":"claude","usage":{"input_tokens":3}}}`,
		`event: content_block_delta`+"\n"+`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Hi"}}`,
		`event: content_block_start`+"\n"+`data: {"type":"content_block_start","content_block":{"type":"tool_use","id":"toolu_x","name":"bash"}}`,
		`event: content_block_delta`+"\n"+`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"c\":"}}`,
		`event: content_block_delta`+"\n"+`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"\"ls\"}"}}`,
		`event: message_delta`+"\n"+`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
		`event: message_stop`+"\n"+`data: {"type":"message_stop"}`,
	))
	has(t, got, `"role":"assistant"`, `"content":"Hi"`, `"id":"toolu_x"`, `"name":"bash"`, `"arguments":"{\"c\":"`, `"finish_reason":"tool_calls"`, `"completion_tokens":5`, `data: [DONE]`)
	if strings.Contains(got, "content_block") || strings.Contains(got, "message_start") {
		t.Fatalf("anthropic events leaked:\n%s", got)
	}
}

func TestA2OFinishAndError(t *testing.T) {
	for stop, want := range map[string]string{"max_tokens": "length", "end_turn": "stop", "tool_use": "tool_calls"} {
		got := run(t, FormatOpenAI, FormatAnthropic, frames(
			`event: message_start`+"\n"+`data: {"type":"message_start","message":{"id":"m","model":"x"}}`,
			`event: message_delta`+"\n"+`data: {"type":"message_delta","delta":{"stop_reason":"`+stop+`"}}`,
			`event: message_stop`+"\n"+`data: {"type":"message_stop"}`,
		))
		has(t, got, `"finish_reason":"`+want+`"`, `data: [DONE]`)
	}
	got := run(t, FormatOpenAI, FormatAnthropic, frames(
		`event: message_start`+"\n"+`data: {"type":"message_start","message":{"id":"m","model":"x"}}`,
		`event: error`+"\n"+`data: {"type":"error"}`,
	))
	has(t, got, `"finish_reason":"content_filter"`, `data: [DONE]`)
}

func TestO2AStream(t *testing.T) {
	got := run(t, FormatAnthropic, FormatOpenAI, frames(
		`data: {"id":"c","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}]}`,
		`data: {"id":"c","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"bash","arguments":"{\"c\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"c","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	))
	has(t, got, "event: message_start", `"type":"text_delta"`, `"type":"tool_use"`, `"id":"call_9"`, `"type":"input_json_delta"`, `"partial_json":"{\"c\":"`, `"stop_reason":"tool_use"`, "event: message_stop")
}

func TestO2AFinishAndFallbackID(t *testing.T) {
	for in, want := range map[string]string{"length": "max_tokens", "content_filter": "end_turn", "stop": "end_turn"} {
		got := run(t, FormatAnthropic, FormatOpenAI, o2aFinish(in))
		has(t, got, `"stop_reason":"`+want+`"`, "event: message_stop")
	}
	got := run(t, FormatAnthropic, FormatOpenAI, frames(
		`data: {"id":"c","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"bash","arguments":"{}"}}]},"finish_reason":null}]}`,
		`data: [DONE]`,
	))
	has(t, got, `"id":"toolu_stream_0"`)
}

func o2aFinish(fr string) string {
	return frames(
		`data: {"id":"c","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}`,
		`data: {"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"`+fr+`"}]}`,
		`data: [DONE]`,
	)
}

func TestG2OStream(t *testing.T) {
	got := run(t, FormatOpenAI, FormatGemini, frames(
		`data: {"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"bash","args":{"cmd":"ls"}}}]}}]}`,
		`data: {"candidates":[{"finishReason":"STOP"}]}`,
		`data: {}`,
	))
	has(t, got, `"content":"hi"`, `"tool_calls"`, `"name":"bash"`, `"finish_reason":"stop"`, `data: [DONE]`)
}

func TestG2AStream(t *testing.T) {
	got := run(t, FormatAnthropic, FormatGemini, frames(
		`data: {"modelVersion":"gemini","candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"q":"x"}}}]}}]}`,
		`data: {"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":9}}`,
	))
	has(t, got, `"type":"message_start"`, `"model":"gemini"`, `"text_delta"`, `"text":"hi"`, `"type":"tool_use"`, `"id":"toolu_lookup"`, `"type":"input_json_delta"`, `"stop_reason":"tool_use"`, `"output_tokens":9`, `"type":"message_stop"`)
	got = run(t, FormatAnthropic, FormatGemini, frames(`data: {"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`))
	has(t, got, "event: message_stop")
}

func TestR2OStream(t *testing.T) {
	got := run(t, FormatResponses, FormatOpenAI, frames(
		`data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"bash","arguments":"{\"c\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":6}}`,
		`data: [DONE]`,
	))
	has(t, got, "response.created", "response.in_progress", "response.output_text.delta", "response.output_text.done", "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.completed", `"text":"Hello"`, `"arguments":"{\"c\":\"ls\"}"`, `"status":"completed"`, `"input_tokens":9`, `data: [DONE]`)
}

type errReader struct {
	src string
	n   int
	err error
}

func (r *errReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, r.err
	}
	n := copy(p, r.src[:min(r.n, len(p))])
	r.src, r.n = r.src[n:], r.n-n
	return n, nil
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }

func TestStreamAbort(t *testing.T) {
	role := `event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"m","model":"x"}}` + "\n\n"
	bad := "data: not-json\n\n"
	readErr := errors.New("upstream")
	cases := []struct {
		name string
		r    io.Reader
		w    io.Writer
		want error
	}{
		{"read-before", &errReader{err: readErr}, io.Discard, readErr},
		{"read-after", &errReader{src: role, n: len(role), err: readErr}, io.Discard, ErrAborted},
		{"parse-before", strings.NewReader(bad), io.Discard, errors.New("")},
		{"parse-after", strings.NewReader(role + bad), io.Discard, ErrAborted},
		{"client-gone", strings.NewReader(role), failWriter{}, nil},
		{"clean-end", strings.NewReader(role), io.Discard, nil},
	}
	for _, c := range cases {
		err := translateStream(c.w, c.r, FormatAnthropic, FormatOpenAI, nil)
		if c.want == nil {
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		} else if c.name == "parse-before" {
			if err == nil || errors.Is(err, ErrAborted) {
				t.Fatalf("%s: want parse error, got %v", c.name, err)
			}
		} else if !errors.Is(err, c.want) {
			t.Fatalf("%s: got %v want %v", c.name, err, c.want)
		}
	}
}
