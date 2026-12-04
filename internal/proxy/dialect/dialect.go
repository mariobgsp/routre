package dialect

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mariobgsp/routre/internal/jsonx"
	"io"
	"strconv"
	"strings"
	"time"
)

var ErrUnsupported = errors.New("unsupported dialect pair")

type Format int

const (
	FormatUnknown Format = iota
	FormatOpenAI
	FormatAnthropic
	FormatResponses
	FormatGemini
)

var formatNames = [...]string{"unknown", "openai", "anthropic", "responses", "gemini"}

func (f Format) String() string {
	if f < 0 || int(f) >= len(formatNames) {
		return "unknown"
	}
	return formatNames[f]
}

type Pair struct {
	From, To Format
}

var supportedPairs = []Pair{
	{FormatOpenAI, FormatAnthropic},
	{FormatAnthropic, FormatOpenAI},
	{FormatOpenAI, FormatGemini},
	{FormatAnthropic, FormatGemini},
	{FormatResponses, FormatOpenAI},
}

type Dialect struct{}

func New() *Dialect { return &Dialect{} }
func (d *Dialect) Request(from, to Format, body []byte) ([]byte, error) {
	switch {
	case from == FormatOpenAI && to == FormatAnthropic:
		return openAItoAnthropic(body)
	case from == FormatAnthropic && to == FormatOpenAI:
		return anthropicToOpenAI(body)
	case from == FormatOpenAI && to == FormatGemini:
		return OpenAIToGemini(body)
	case from == FormatAnthropic && to == FormatGemini:
		return anthropicToGemini(body)
	case from == FormatResponses && to == FormatOpenAI:
		return ResponsesToOpenAI(body)
	}
	return nil, fmt.Errorf("%w: %s -> %s", ErrUnsupported, from, to)
}
func (d *Dialect) Stream(from, to Format, upstream io.Reader, w io.Writer, flush func()) error {
	if !pairSupported(from, to) {
		return fmt.Errorf("%w: %s -> %s", ErrUnsupported, from, to)
	}
	return translateStream(w, upstream, from, to, flush)
}
func (d *Dialect) Supported() []Pair { return append([]Pair(nil), supportedPairs...) }
func pairSupported(from, to Format) bool {
	for _, p := range supportedPairs {
		if p.From == from && p.To == to {
			return true
		}
	}
	return false
}
func DetectFormat(path string, body []byte) Format {
	switch {
	case strings.HasSuffix(path, "/messages"):
		return FormatAnthropic
	case strings.HasSuffix(path, "/responses"):
		return FormatResponses
	case strings.HasSuffix(path, "/chat/completions"):
		return FormatOpenAI
	}
	if bytes.Contains(body, []byte(`"max_tokens"`)) && !bytes.Contains(body, []byte(`"stream_options"`)) {
		return FormatAnthropic
	}
	return FormatOpenAI
}
func IsStreaming(body []byte) bool { return jsonx.Stream(body) }

var kindFormats = map[string]Format{"anthropic": FormatAnthropic, "gemini": FormatGemini, "responses": FormatResponses}

func KindToFormat(kind string) Format {
	if f, ok := kindFormats[kind]; ok {
		return f
	}
	return FormatOpenAI
}

var ErrAborted = errors.New("dialect: upstream stream aborted")

type sseEvent struct {
	event string
	data  []string
}

func (e *sseEvent) read(br *bufio.Reader) (bool, error) {
	e.event, e.data = "", nil
	saw := false
	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return false, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if saw {
				return true, nil
			}
			if err == io.EOF {
				return false, err
			}
			continue
		}
		saw = true
		switch {
		case strings.HasPrefix(line, "event:"):
			e.event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			e.data = append(e.data, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
		if err == io.EOF {
			return true, err
		}
	}
}
func (e *sseEvent) dataJSON() string { return strings.Join(e.data, "\n") }
func sseFrame(event, data string) string {
	var b strings.Builder
	if event != "" {
		b.WriteString("event: ")
		b.WriteString(event)
		b.WriteString("\n")
	}
	b.WriteString("data: ")
	b.WriteString(data)
	b.WriteString("\n\n")
	return b.String()
}
func mustMarshal(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
func strPtr(s string) *string { return &s }
func translateStream(w io.Writer, upstream io.Reader, from, to Format, flush func()) error {
	st := newStreamTranslator(from, to)
	br := bufio.NewReader(upstream)
	for {
		evt := sseEvent{}
		ok, ferr := evt.read(br)
		if !ok && ferr == nil {
			continue
		}
		if ferr != nil {
			if ferr == io.EOF {
				if tail := st.finishTail(); tail != "" {
					if _, werr := io.WriteString(w, tail); werr == nil && flush != nil {
						flush()
					}
				}
				return nil
			}
			if st.emitted {
				return ErrAborted
			}
			return ferr
		}
		out, perr := st.translate(evt)
		if perr != nil {
			if !st.emitted {
				return perr
			}
			return ErrAborted
		}
		if len(out) > 0 {
			if _, werr := io.WriteString(w, out); werr != nil {
				return nil
			}
			st.emitted = true
			if flush != nil {
				flush()
			}
		}
	}
}

type streamTranslator struct {
	from, to Format
	emitted  bool
	a2o      a2oState
	o2a      o2aState
	r2o      r2oState
	g2o      g2oState
	g2a      g2aState
}

func newStreamTranslator(from, to Format) *streamTranslator {
	st := &streamTranslator{from: from, to: to}
	st.o2a.curToolIdx = -1
	return st
}
func (st *streamTranslator) translate(evt sseEvent) (string, error) {
	switch {
	case st.from == FormatOpenAI && st.to == FormatAnthropic:
		return st.a2o.translate(evt)
	case st.from == FormatAnthropic && st.to == FormatOpenAI:
		return st.o2a.translate(evt)
	case st.from == FormatResponses && st.to == FormatOpenAI:
		return st.r2o.translate(evt)
	case st.from == FormatOpenAI && st.to == FormatGemini:
		return st.g2o.translate(evt)
	case st.from == FormatAnthropic && st.to == FormatGemini:
		return st.g2a.translate(evt)
	}
	return "", fmt.Errorf("unsupported stream translation %v -> %v", st.from, st.to)
}
func (st *streamTranslator) finishTail() string {
	switch {
	case st.from == FormatAnthropic && st.to == FormatOpenAI:
		return st.o2a.finish(false)
	case st.from == FormatAnthropic && st.to == FormatGemini:
		return st.g2a.finish(true)
	}
	return ""
}

type (
	chatChunk struct {
		ID      string       `json:"id,omitempty"`
		Object  string       `json:"object,omitempty"`
		Model   string       `json:"model,omitempty"`
		Created int64        `json:"created,omitempty"`
		Usage   *chatUsage   `json:"usage,omitempty"`
		Choices []chatChoice `json:"choices,omitempty"`
	}
	chatChoice struct {
		Index        int       `json:"index"`
		Delta        chatDelta `json:"delta"`
		FinishReason *string   `json:"finish_reason"`
	}
	chatDelta struct {
		Role      string         `json:"role,omitempty"`
		Content   *string        `json:"content,omitempty"`
		ToolCalls []chatToolCall `json:"tool_calls,omitempty"`
	}
	chatUsage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	}
	aUsage struct {
		InputTokens  int `json:"input_tokens,omitempty"`
		OutputTokens int `json:"output_tokens,omitempty"`
	}
	aMessage struct {
		ID    string `json:"id,omitempty"`
		Model string `json:"model,omitempty"`
		Usage aUsage `json:"usage"`
	}
	aBlock struct {
		Type string `json:"type"`
		Text string `json:"text"`
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	aDelta struct {
		Type        *string `json:"type"`
		Text        *string `json:"text"`
		PartialJSON *string `json:"partial_json"`
		StopReason  *string `json:"stop_reason,omitempty"`
	}
	aEvent struct {
		Type         string    `json:"type"`
		Message      *aMessage `json:"message,omitempty"`
		Index        int       `json:"index"`
		ContentBlock *aBlock   `json:"content_block,omitempty"`
		Delta        *aDelta   `json:"delta,omitempty"`
		Usage        aUsage    `json:"usage"`
	}
)

func renderAnthropic(e aEvent) string { return sseFrame(e.Type, mustMarshal(e)) }
func chatFrame(id string, d chatDelta, fr *string) string {
	return sseFrame("", mustMarshal(chatChunk{ID: id, Object: "chat.completion.chunk", Choices: []chatChoice{{Delta: d, FinishReason: fr}}}))
}

type aStream struct {
	model        string
	started      bool
	blocks       int
	open         bool
	openTool     bool
	sawTool      bool
	finishReason string
	outputTokens int
	done         bool
}

func (s *aStream) start() string {
	if s.started {
		return ""
	}
	s.started = true
	return renderAnthropic(aEvent{Type: "message_start", Message: &aMessage{ID: "msg_stream", Model: s.model}})
}
func (s *aStream) closeBlock() string {
	if !s.open {
		return ""
	}
	s.open = false
	return renderAnthropic(aEvent{Type: "content_block_stop", Index: s.blocks - 1})
}
func (s *aStream) openBlock(b aBlock) string {
	out := s.closeBlock()
	s.open, s.openTool = true, b.Type == "tool_use"
	b.Text = ""
	out += renderAnthropic(aEvent{Type: "content_block_start", Index: s.blocks, ContentBlock: &b})
	s.blocks++
	return out
}
func (s *aStream) ensureText() string {
	if s.open && !s.openTool {
		return ""
	}
	return s.openBlock(aBlock{Type: "text"})
}
func (s *aStream) textDelta(text string) string {
	if text == "" || !s.open {
		return ""
	}
	return renderAnthropic(aEvent{Type: "content_block_delta", Index: s.blocks - 1, Delta: &aDelta{Type: strPtr("text_delta"), Text: &text}})
}
func (s *aStream) jsonDelta(partial string) string {
	if partial == "" || !s.open {
		return ""
	}
	return renderAnthropic(aEvent{Type: "content_block_delta", Index: s.blocks - 1, Delta: &aDelta{Type: strPtr("input_json_delta"), PartialJSON: &partial}})
}
func (s *aStream) finish(withUsage bool) string {
	if s.done {
		return ""
	}
	s.done = true
	fr := s.finishReason
	if fr == "" {
		fr = "end_turn"
	}
	usage := aUsage{}
	if withUsage {
		usage.OutputTokens = s.outputTokens
	}
	return s.closeBlock() +
		renderAnthropic(aEvent{Type: "message_delta", Delta: &aDelta{StopReason: &fr}, Usage: usage}) +
		renderAnthropic(aEvent{Type: "message_stop"})
}

type a2oState struct {
	chatID       string
	model        string
	emittedRole  bool
	nextToolIdx  int
	curToolIdx   int
	finishReason string
	promptTokens int
	outputTokens int
	sawToolUse   bool
}

var openAIFinishMap = map[string]string{
	"tool_use": "tool_calls", "max_tokens": "length", "end_turn": "stop", "stop_sequence": "stop",
}

func openAIFinishReason(stop string) string { return openAIFinishMap[stop] }
func (s *a2oState) translate(evt sseEvent) (string, error) {
	data := evt.dataJSON()
	if data == "" {
		return "", nil
	}
	var m aEvent
	if err := json.Unmarshal([]byte(data), &m); err != nil {
		return "", fmt.Errorf("parse anthropic event %q: %w", data, err)
	}
	var out string
	switch evt.event {
	case "message_start":
		if m.Message == nil {
			break
		}
		s.chatID, s.model = m.Message.ID, m.Message.Model
		s.promptTokens = m.Message.Usage.InputTokens
		if !s.emittedRole {
			s.emittedRole = true
			out += sseFrame("", mustMarshal(chatChunk{
				ID: s.chatID, Object: "chat.completion.chunk", Model: s.model,
				Choices: []chatChoice{{Delta: chatDelta{Role: "assistant"}}},
			}))
		}
	case "content_block_start":
		if m.ContentBlock != nil && m.ContentBlock.Type == "tool_use" {
			s.sawToolUse = true
			s.curToolIdx = s.nextToolIdx
			out += chatFrame(s.chatID, chatDelta{ToolCalls: []chatToolCall{{
				Index: s.nextToolIdx, ID: m.ContentBlock.ID, Type: "function",
				Function: chatFunction{Name: m.ContentBlock.Name},
			}}}, nil)
			s.nextToolIdx++
		}
	case "content_block_delta":
		if m.Delta != nil && m.Delta.Type != nil {
			switch *m.Delta.Type {
			case "text_delta":
				out += chatFrame(s.chatID, chatDelta{Content: m.Delta.Text}, nil)
			case "input_json_delta":
				if m.Delta.PartialJSON != nil {
					out += chatFrame(s.chatID, chatDelta{ToolCalls: []chatToolCall{{
						Index: s.curToolIdx, Function: chatFunction{Arguments: *m.Delta.PartialJSON},
					}}}, nil)
				}
			}
		}
	case "message_delta":
		if m.Delta != nil && m.Delta.StopReason != nil {
			s.finishReason = openAIFinishReason(*m.Delta.StopReason)
		}
		s.outputTokens = m.Usage.OutputTokens
	case "message_stop":
		fr := s.finishReason
		if fr == "" {
			fr = "stop"
			if s.sawToolUse {
				fr = "tool_calls"
			}
		}
		out += chatFrame(s.chatID, chatDelta{}, &fr)
		out += sseFrame("", mustMarshal(chatChunk{
			ID: s.chatID, Object: "chat.completion.chunk",
			Usage: &chatUsage{PromptTokens: s.promptTokens, CompletionTokens: s.outputTokens, TotalTokens: s.promptTokens + s.outputTokens},
		}))
		out += "data: [DONE]\n\n"
	case "error":
		fr := "content_filter"
		out += chatFrame(s.chatID, chatDelta{}, &fr) + "data: [DONE]\n\n"
	}
	return out, nil
}

type o2aState struct {
	aStream
	curToolIdx int
}

var anthropicFinishMap = map[string]string{
	"stop": "end_turn", "length": "max_tokens", "tool_calls": "tool_use", "content_filter": "end_turn",
}

func anthropicFinishReason(fr string) string { return anthropicFinishMap[fr] }
func (s *o2aState) translate(evt sseEvent) (string, error) {
	data := evt.dataJSON()
	if data == "" {
		return "", nil
	}
	if data == "[DONE]" {
		return s.finish(false), nil
	}
	var m chatChunk
	if err := json.Unmarshal([]byte(data), &m); err != nil {
		return "", fmt.Errorf("parse openai chunk %q: %w", data, err)
	}
	var out string
	if !s.started {
		s.model = m.Model
		out += s.start()
	}
	if m.Usage != nil {
		s.outputTokens = m.Usage.CompletionTokens
	}
	if len(m.Choices) == 0 {
		return out, nil
	}
	c := m.Choices[0]
	for _, tc := range c.Delta.ToolCalls {
		if tc.Index != s.curToolIdx {
			s.curToolIdx = tc.Index
			id := tc.ID
			if id == "" {
				id = "toolu_stream_" + strconv.Itoa(tc.Index)
			}
			out += s.openBlock(aBlock{Type: "tool_use", ID: id, Name: tc.Function.Name})
		}
		out += s.jsonDelta(tc.Function.Arguments)
	}
	if c.Delta.Content != nil && *c.Delta.Content != "" {
		out += s.ensureText()
		out += s.textDelta(*c.Delta.Content)
	}
	if c.FinishReason != nil {
		if fr := anthropicFinishReason(*c.FinishReason); fr != "" {
			s.finishReason = fr
		}
	}
	return out, nil
}

type g2oState struct{}

func (s *g2oState) translate(evt sseEvent) (string, error) {
	data := evt.dataJSON()
	if data == "" || data == "{}" {
		return "", nil
	}
	var in geminiResponse
	if json.Unmarshal([]byte(data), &in) != nil || len(in.Candidates) == 0 {
		return "", nil
	}
	cand := in.Candidates[0]
	var delta strings.Builder
	var toolCalls []map[string]any
	for _, p := range cand.Content.Parts {
		delta.WriteString(p.Text)
		if p.FunctionCall.Name != "" {
			toolCalls = append(toolCalls, geminiOpenAITool(p))
		}
	}
	var out string
	if delta.Len() > 0 || len(toolCalls) > 0 {
		d := map[string]any{"tool_calls": toolCalls}
		if len(toolCalls) == 0 {
			d = map[string]any{"content": delta.String()}
		}
		out += sseFrame("", mustMarshal(map[string]any{
			"id": "chatcmpl-gemini", "object": "chat.completion.chunk",
			"choices": []any{map[string]any{"index": 0, "delta": d}},
		}))
	}
	if cand.FinishReason != "" {
		fr := GeminiFinishToOpenAI(cand.FinishReason)
		out += sseFrame("", mustMarshal(map[string]any{
			"id": "chatcmpl-gemini", "object": "chat.completion.chunk",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": fr}},
		}))
		out += "data: [DONE]\n\n"
	}
	return out, nil
}

type g2aState struct{ aStream }

func (s *g2aState) translate(evt sseEvent) (string, error) {
	data := evt.dataJSON()
	if data == "" || data == "{}" || s.done {
		return "", nil
	}
	var in geminiResponse
	if json.Unmarshal([]byte(data), &in) != nil {
		return "", nil
	}
	if in.ModelVersion != "" && s.model == "" {
		s.model = in.ModelVersion
	}
	if len(in.Candidates) == 0 {
		return "", nil
	}
	if in.UsageMetadata.CandidatesTokenCount > 0 {
		s.outputTokens = in.UsageMetadata.CandidatesTokenCount
	}
	cand := in.Candidates[0]
	var out string
	hasParts := len(cand.Content.Parts) > 0
	if hasParts || cand.FinishReason != "" {
		out += s.start()
	}
	for _, p := range cand.Content.Parts {
		if p.FunctionCall.Name != "" {
			s.sawTool = true
			out += s.openBlock(aBlock{Type: "tool_use", ID: "toolu_" + p.FunctionCall.Name, Name: p.FunctionCall.Name})
			out += s.jsonDelta(mustMarshal(p.FunctionCall.Args))
			continue
		}
		if p.Text == "" {
			continue
		}
		out += s.ensureText()
		out += s.textDelta(p.Text)
	}
	if cand.FinishReason != "" {
		s.finishReason = geminiStopToAnthropic(cand.FinishReason, s.sawTool)
		out += s.finish(true)
	}
	return out, nil
}

type r2oItem struct {
	typ    string
	id     string
	callID string
	name   string
	index  int
	text   strings.Builder
	args   strings.Builder
}

func (it *r2oItem) item(status string) map[string]any {
	if it.typ == "function_call" {
		return map[string]any{
			"type": "function_call", "id": it.id, "call_id": it.callID,
			"name": it.name, "arguments": it.args.String(), "status": status,
		}
	}
	content := []any{}
	if status == "completed" {
		content = []any{it.textPart()}
	}
	return map[string]any{"type": "message", "id": it.id, "status": status, "role": "assistant", "content": content}
}
func (it *r2oItem) textPart() map[string]any {
	return map[string]any{"type": "output_text", "text": it.text.String(), "annotations": []any{}}
}
func itemEvent(name string, it *r2oItem, contentIndex int, fields map[string]any) string {
	fields["item_id"], fields["output_index"] = it.id, it.index
	if contentIndex >= 0 {
		fields["content_index"] = contentIndex
	}
	return respEvent(name, fields)
}

type r2oState struct {
	respID     string
	model      string
	createdAt  int64
	started    bool
	items      []*r2oItem
	openText   bool
	done       bool
	prompt     int64
	completion int64
}

func respEvent(name string, fields map[string]any) string {
	fields["type"] = name
	return sseFrame(name, mustMarshal(fields))
}
func (s *r2oState) created() string {
	return respEvent("response.created", map[string]any{"response": map[string]any{
		"id": s.respID, "object": "response", "created_at": s.createdAt,
		"status": "in_progress", "model": s.model, "output": []any{},
	}})
}
func (s *r2oState) toolAt(chatIdx int) *r2oItem {
	n := 0
	for _, it := range s.items {
		if it.typ == "function_call" {
			if n == chatIdx {
				return it
			}
			n++
		}
	}
	return nil
}
func (s *r2oState) translate(evt sseEvent) (string, error) {
	data := evt.dataJSON()
	if data == "" {
		return "", nil
	}
	if data == "[DONE]" {
		return s.finalize(nil), nil
	}
	var m chatChunk
	if err := json.Unmarshal([]byte(data), &m); err != nil {
		return "", fmt.Errorf("parse chat chunk %q: %w", data, err)
	}
	if m.Usage != nil {
		s.prompt, s.completion = int64(m.Usage.PromptTokens), int64(m.Usage.CompletionTokens)
	}
	var out string
	if !s.started {
		s.started = true
		s.respID = "resp_" + strconv.FormatInt(time.Now().Unix(), 10)
		if m.ID != "" {
			s.respID = "resp_" + m.ID
		}
		s.model = m.Model
		s.createdAt = time.Now().Unix()
		if m.Created != 0 {
			s.createdAt = m.Created
		}
		out += s.created() + respEvent("response.in_progress", map[string]any{})
	}
	if len(m.Choices) == 0 {
		return out, nil
	}
	c := m.Choices[0]
	for _, tc := range c.Delta.ToolCalls {
		it := s.toolAt(tc.Index)
		if it == nil {
			id := tc.ID
			if id == "" {
				id = "call_" + strconv.Itoa(tc.Index)
			}
			it = &r2oItem{typ: "function_call", id: "fc_" + id, callID: id, name: tc.Function.Name, index: len(s.items)}
			s.items = append(s.items, it)
			s.openText = false
			out += respEvent("response.output_item.added", map[string]any{"output_index": it.index, "item": it.item("in_progress")})
		}
		if tc.Function.Arguments != "" {
			it.args.WriteString(tc.Function.Arguments)
			out += itemEvent("response.function_call_arguments.delta", it, -1, map[string]any{"delta": it.args.String()})
		}
	}
	if c.Delta.Content != nil && *c.Delta.Content != "" {
		if !s.openText {
			s.openText = true
			it := &r2oItem{typ: "message", id: "msg_" + strconv.Itoa(len(s.items)), index: len(s.items)}
			s.items = append(s.items, it)
			out += respEvent("response.output_item.added", map[string]any{"output_index": it.index, "item": it.item("in_progress")})
			out += itemEvent("response.content_part.added", it, 0, map[string]any{"part": it.textPart()})
		}
		it := s.items[len(s.items)-1]
		it.text.WriteString(*c.Delta.Content)
		out += itemEvent("response.output_text.delta", it, 0, map[string]any{"delta": *c.Delta.Content})
	}
	if c.FinishReason != nil && *c.FinishReason != "" {
		out += s.finalize(c.FinishReason)
	}
	return out, nil
}
func (s *r2oState) finalize(finishReason *string) string {
	if s.done {
		return ""
	}
	s.done = true
	status := "completed"
	if finishReason != nil && *finishReason == "length" {
		status = "incomplete"
	}
	var out string
	var output []any
	for _, it := range s.items {
		output = append(output, it.item("completed"))
		if it.typ == "message" {
			out += itemEvent("response.output_text.done", it, 0, map[string]any{"text": it.text.String()})
			out += itemEvent("response.content_part.done", it, 0, map[string]any{"part": it.textPart()})
		} else {
			out += itemEvent("response.function_call_arguments.done", it, -1, map[string]any{"arguments": it.args.String()})
		}
		out += respEvent("response.output_item.done", map[string]any{"output_index": it.index, "item": it.item("completed")})
	}
	out += respEvent("response.completed", map[string]any{"response": map[string]any{
		"id": s.respID, "object": "response", "created_at": s.createdAt, "status": status, "model": s.model,
		"output": output,
		"usage":  map[string]any{"input_tokens": s.prompt, "output_tokens": s.completion, "total_tokens": s.prompt + s.completion},
	}})
	out += "data: [DONE]\n\n"
	return out
}

type (
	anthropicBlock struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
	}
	chatFunction struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	}
	chatToolCall struct {
		Index    int          `json:"index"`
		ID       string       `json:"id,omitempty"`
		Type     string       `json:"type,omitempty"`
		Function chatFunction `json:"function"`
	}
)

func contentAsString(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	return "", false
}
func anthropicBlocks(raw json.RawMessage) []anthropicBlock {
	if len(raw) == 0 {
		return nil
	}
	if s, ok := contentAsString(raw); ok {
		return []anthropicBlock{{Type: "text", Text: s}}
	}
	var blocks []anthropicBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	return blocks
}
func blocksText(blocks []anthropicBlock) string {
	var b strings.Builder
	for _, blk := range blocks {
		if blk.Type == "text" {
			b.WriteString(blk.Text)
		}
	}
	return b.String()
}

func flattenContent(raw json.RawMessage, placeholder bool) string {
	if s, ok := contentAsString(raw); ok {
		return s
	}
	var blocks []anthropicBlock
	if json.Unmarshal(raw, &blocks) != nil {
		if placeholder {
			return "[content omitted by routre]"
		}
		return ""
	}
	var b bytes.Buffer
	for _, blk := range blocks {
		switch blk.Type {
		case "text", "input_text", "output_text":
			b.WriteString(blk.Text)
		case "image_url":
			if placeholder {
				b.WriteString("[image omitted by routre]")
			}
		default:
			if placeholder {
				b.WriteString("[content block omitted by routre]")
			}
		}
	}
	return b.String()
}
func contentToText(raw json.RawMessage) string          { return flattenContent(raw, true) }
func responsesContentToText(raw json.RawMessage) string { return flattenContent(raw, false) }

func openAItoAnthropic(body []byte) ([]byte, error) {
	var in struct {
		Model       string          `json:"model"`
		MaxTokens   int             `json:"max_tokens"`
		Temperature *float64        `json:"temperature"`
		Stream      bool            `json:"stream"`
		System      json.RawMessage `json:"system"`
		Messages    []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	var sys []string
	if len(in.System) > 0 {
		if s, ok := contentAsString(in.System); ok {
			sys = append(sys, s)
		}
	}
	type msg struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	var out []msg
	for _, m := range in.Messages {
		switch m.Role {
		case "system":
			if s, ok := contentAsString(m.Content); ok {
				sys = append(sys, s)
			}
			continue
		case "tool":
			s, ok := contentAsString(m.Content)
			if !ok {
				s = string(m.Content)
			}
			out = append(out, msg{"user", []map[string]any{{"type": "tool_result", "content": s}}})
			continue
		}
		out = append(out, msg{m.Role, contentToText(m.Content)})
	}
	cc := map[string]any{"type": "ephemeral"}
	for i := range out {
		if i < len(out)-2 {
			continue
		}
		switch c := out[i].Content.(type) {
		case string:
			out[i].Content = []map[string]any{{"type": "text", "text": c, "cache_control": cc}}
		case []map[string]any:
			if len(c) > 0 {
				c[len(c)-1]["cache_control"] = cc
			}
		}
	}
	doc := map[string]any{"model": in.Model, "max_tokens": max(in.MaxTokens, 4096), "messages": out}
	if len(sys) > 0 {
		doc["system"] = []map[string]any{{"type": "text", "text": strings.Join(sys, "\n"), "cache_control": cc}}
	}
	if in.Stream {
		doc["stream"] = true
	}
	if in.Temperature != nil {
		doc["temperature"] = *in.Temperature
	}
	return json.Marshal(doc)
}

func anthropicToOpenAI(body []byte) ([]byte, error) {
	var in struct {
		Model       string   `json:"model"`
		MaxTokens   int      `json:"max_tokens"`
		Temperature *float64 `json:"temperature"`
		Stream      bool     `json:"stream"`
		System      string   `json:"system"`
		Messages    []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	type msg struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	var out []msg
	if in.System != "" {
		out = append(out, msg{"system", in.System})
	}
	for _, m := range in.Messages {
		content, isString := any(nil), false
		var s string
		if s, isString = contentAsString(m.Content); isString {
			content = s
		} else {
			parts := []map[string]any{}
			for _, b := range anthropicBlocks(m.Content) {
				switch b.Type {
				case "text":
					parts = append(parts, map[string]any{"type": "text", "text": b.Text})
				case "tool_result":
					parts = append(parts, map[string]any{"type": "text", "text": "[tool_result] " + blocksText(anthropicBlocks(b.Content))})
				case "tool_use":
					if b.ID != "" && b.Name != "" {
						var input any
						if len(b.Input) > 0 {
							_ = json.Unmarshal(b.Input, &input)
						}
						parts = append(parts, map[string]any{"type": "text", "text": fmt.Sprintf("[tool_use id=%s name=%s input=%s]", b.ID, b.Name, mustMarshal(input))})
					}
				}
			}
			content = parts
		}
		out = append(out, msg{m.Role, content})
	}
	doc := map[string]any{"model": in.Model, "max_tokens": max(in.MaxTokens, 4096), "messages": out}
	if in.Stream {
		doc["stream"] = true
	}
	if in.Temperature != nil {
		doc["temperature"] = *in.Temperature
	}
	return json.Marshal(doc)
}

func AnthropicToOpenAIResponse(body []byte) ([]byte, error) {
	var in struct {
		ID         string           `json:"id"`
		Model      string           `json:"model"`
		Content    []anthropicBlock `json:"content"`
		StopReason string           `json:"stop_reason"`
		Usage      struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	var text string
	var toolCalls []map[string]any
	for _, c := range in.Content {
		switch c.Type {
		case "text":
			text += c.Text
		case "tool_use":
			toolCalls = append(toolCalls, map[string]any{
				"id": c.ID, "type": "function",
				"function": map[string]any{"name": c.Name, "arguments": string(c.Input)},
			})
		}
	}
	fr := "stop"
	switch in.StopReason {
	case "max_tokens":
		fr = "length"
	case "tool_use":
		fr = "tool_calls"
	case "content_filter":
		fr = "content_filter"
	}
	msg := map[string]any{"role": "assistant", "content": text}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	return json.Marshal(map[string]any{
		"id": in.ID, "object": "chat.completion", "model": in.Model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": fr}},
		"usage": map[string]any{
			"prompt_tokens": in.Usage.InputTokens, "completion_tokens": in.Usage.OutputTokens,
			"total_tokens": in.Usage.InputTokens + in.Usage.OutputTokens,
		},
	})
}

type (
	geminiPart struct {
		Text         string `json:"text"`
		FunctionCall struct {
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		} `json:"functionCall"`
	}
	geminiCandidate struct {
		Content struct {
			Parts []geminiPart `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	}
	geminiUsage struct {
		PromptTokenCount     int `json:"promptTokenCount"`
		CandidatesTokenCount int `json:"candidatesTokenCount"`
	}
	geminiResponse struct {
		Candidates    []geminiCandidate `json:"candidates"`
		ModelVersion  string            `json:"modelVersion"`
		UsageMetadata geminiUsage       `json:"usageMetadata"`
	}
)

func geminiTool(name, desc string, params map[string]any) map[string]any {
	d := map[string]any{"name": name}
	if desc != "" {
		d["description"] = desc
	}
	if len(params) > 0 {
		d["parameters"] = params
	}
	return d
}

func geminiDoc(model string, maxTokens int, temp *float64, sys []string, contents, decls []map[string]any) ([]byte, error) {
	gc := map[string]any{}
	if maxTokens > 0 {
		gc["maxOutputTokens"] = maxTokens
	}
	if temp != nil {
		gc["temperature"] = *temp
	}
	doc := map[string]any{"model": model, "generationConfig": gc}
	if len(contents) > 0 {
		doc["contents"] = contents
	}
	if len(sys) > 0 {
		doc["systemInstruction"] = map[string]any{"parts": []map[string]any{{"text": strings.Join(sys, "\n")}}}
	}
	if len(decls) > 0 {
		doc["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}
	return json.Marshal(doc)
}
func geminiOpenAITool(p geminiPart) map[string]any {
	return map[string]any{
		"id": "call_" + p.FunctionCall.Name, "type": "function",
		"function": map[string]any{"name": p.FunctionCall.Name, "arguments": mustMarshal(p.FunctionCall.Args)},
	}
}
func geminiAnthropicBlock(p geminiPart) map[string]any {
	return map[string]any{
		"type": "tool_use", "id": "toolu_" + p.FunctionCall.Name,
		"name": p.FunctionCall.Name, "input": p.FunctionCall.Args,
	}
}
func OpenAIToGemini(body []byte) ([]byte, error) {
	var in struct {
		Model       string   `json:"model"`
		MaxTokens   int      `json:"max_tokens"`
		Temperature *float64 `json:"temperature"`
		Messages    []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			ToolCalls []chatToolCall  `json:"tool_calls"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				Parameters  map[string]any `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	var contents []map[string]any
	var sys []string
	for _, m := range in.Messages {
		switch m.Role {
		case "system":
			sys = append(sys, contentToText(m.Content))
			continue
		case "tool":
			contents = append(contents, map[string]any{"role": "user", "parts": []map[string]any{{
				"functionResponse": map[string]any{
					"name": "tool", "response": map[string]any{"output": contentToText(m.Content)},
				},
			}}})
			continue
		}
		role := m.Role
		if role == "assistant" {
			role = "model"
		}
		parts := []map[string]any{}
		for _, tc := range m.ToolCalls {
			var args any
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			parts = append(parts, map[string]any{"functionCall": map[string]any{"name": tc.Function.Name, "args": args}})
		}
		parts = append(parts, map[string]any{"text": contentToText(m.Content)})
		contents = append(contents, map[string]any{"role": role, "parts": parts})
	}
	var decls []map[string]any
	for _, t := range in.Tools {
		decls = append(decls, geminiTool(t.Function.Name, t.Function.Description, t.Function.Parameters))
	}
	return geminiDoc(in.Model, in.MaxTokens, in.Temperature, sys, contents, decls)
}
func anthropicToGemini(body []byte) ([]byte, error) {
	var in struct {
		Model       string          `json:"model"`
		MaxTokens   int             `json:"max_tokens"`
		Temperature *float64        `json:"temperature"`
		System      json.RawMessage `json:"system"`
		Messages    []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"input_schema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	var contents []map[string]any
	toolNames := map[string]string{}
	for _, m := range in.Messages {
		blocks := anthropicBlocks(m.Content)
		parts := []map[string]any{}
		if m.Role == "assistant" {
			for _, b := range blocks {
				if b.Type == "text" && b.Text != "" {
					parts = append(parts, map[string]any{"text": b.Text})
				}
				if b.Type == "tool_use" {
					toolNames[b.ID] = b.Name
					var args any
					_ = json.Unmarshal(b.Input, &args)
					parts = append(parts, map[string]any{"functionCall": map[string]any{"name": b.Name, "args": args}})
				}
			}
		} else {
			for _, b := range blocks {
				switch b.Type {
				case "text":
					if b.Text != "" {
						parts = append(parts, map[string]any{"text": b.Text})
					}
				case "tool_result":
					name := toolNames[b.ToolUseID]
					if name == "" {
						name = "tool"
					}
					parts = append(parts, map[string]any{"functionResponse": map[string]any{
						"name": name, "response": map[string]any{"output": blocksText(anthropicBlocks(b.Content))},
					}})
				default:
					parts = append(parts, map[string]any{"text": "[content omitted by routre]"})
				}
			}
		}
		if len(parts) > 0 {
			contents = append(contents, map[string]any{"role": "user", "parts": parts})
		}
	}
	var sys []string
	if text := strings.TrimSpace(blocksText(anthropicBlocks(in.System))); text != "" {
		sys = []string{text}
	}
	var decls []map[string]any
	for _, t := range in.Tools {
		decls = append(decls, geminiTool(t.Name, t.Description, t.InputSchema))
	}
	return geminiDoc(in.Model, in.MaxTokens, in.Temperature, sys, contents, decls)
}
func GeminiToOpenAI(body []byte, model string) ([]byte, error) {
	var in geminiResponse
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	if len(in.Candidates) == 0 {
		return nil, fmt.Errorf("gemini: empty candidates in response")
	}
	cand := in.Candidates[0]
	var text strings.Builder
	var toolCalls []map[string]any
	for _, p := range cand.Content.Parts {
		text.WriteString(p.Text)
		if p.FunctionCall.Name != "" {
			toolCalls = append(toolCalls, geminiOpenAITool(p))
		}
	}
	msg := map[string]any{"role": "assistant", "content": text.String()}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	out := map[string]any{
		"id": "chatcmpl-gemini", "object": "chat.completion", "model": model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": GeminiFinishToOpenAI(cand.FinishReason)}},
	}
	if in.UsageMetadata.PromptTokenCount > 0 {
		out["usage"] = map[string]any{
			"prompt_tokens": in.UsageMetadata.PromptTokenCount, "completion_tokens": in.UsageMetadata.CandidatesTokenCount,
			"total_tokens": in.UsageMetadata.PromptTokenCount + in.UsageMetadata.CandidatesTokenCount,
		}
	}
	return json.Marshal(out)
}

var geminiFinishMap = map[string]string{
	"STOP": "stop", "MAX_TOKENS": "length", "SAFETY": "content_filter", "RECITATION": "content_filter",
	"BLOCKLIST": "content_filter", "PROHIBITED_CONTENT": "content_filter", "SPII": "content_filter",
}

func GeminiFinishToOpenAI(fr string) string {
	if v, ok := geminiFinishMap[fr]; ok {
		return v
	}
	return "stop"
}
func geminiStopToAnthropic(fr string, sawTool bool) string {
	if fr == "MAX_TOKENS" {
		return "max_tokens"
	}
	if fr == "STOP" && sawTool {
		return "tool_use"
	}
	return "end_turn"
}
func GeminiToAnthropic(body []byte, model string) ([]byte, error) {
	var in geminiResponse
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	if len(in.Candidates) == 0 {
		return nil, fmt.Errorf("gemini: empty candidates in response")
	}
	cand := in.Candidates[0]
	content := []map[string]any{}
	sawTool := false
	for _, p := range cand.Content.Parts {
		if p.FunctionCall.Name != "" {
			sawTool = true
			content = append(content, geminiAnthropicBlock(p))
		} else if p.Text != "" {
			content = append(content, map[string]any{"type": "text", "text": p.Text})
		}
	}
	return json.Marshal(map[string]any{
		"id": "msg_gemini", "type": "message", "role": "assistant", "model": model,
		"content": content, "stop_reason": geminiStopToAnthropic(cand.FinishReason, sawTool), "stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens": in.UsageMetadata.PromptTokenCount, "output_tokens": in.UsageMetadata.CandidatesTokenCount,
		},
	})
}

type responsesItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Name      string          `json:"name"`
	CallID    string          `json:"call_id"`
	Arguments string          `json:"arguments"`
	Output    string          `json:"output"`
}

func rawMessageValue(raw json.RawMessage) any {
	var v any
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}
func ResponsesToOpenAI(body []byte) ([]byte, error) {
	var in struct {
		Model             string            `json:"model"`
		Instructions      string            `json:"instructions"`
		Input             json.RawMessage   `json:"input"`
		MaxOutputTokens   int               `json:"max_output_tokens"`
		Temperature       *float64          `json:"temperature"`
		Stream            bool              `json:"stream"`
		Tools             []json.RawMessage `json:"tools"`
		ToolChoice        json.RawMessage   `json:"tool_choice"`
		ParallelToolCalls *bool             `json:"parallel_tool_calls"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	var msgs []map[string]any
	add := func(m map[string]any) { msgs = append(msgs, m) }
	if in.Instructions != "" {
		add(map[string]any{"role": "system", "content": in.Instructions})
	}
	if len(in.Input) > 0 {
		if in.Input[0] == '"' {
			if s, ok := contentAsString(in.Input); ok {
				add(map[string]any{"role": "user", "content": s})
			}
		} else {
			var items []responsesItem
			if err := json.Unmarshal(in.Input, &items); err != nil {
				return nil, fmt.Errorf("responses: parse input: %w", err)
			}
			for _, it := range items {
				switch it.Type {
				case "message":
					role := it.Role
					if role == "" {
						role = "user"
					}
					add(map[string]any{"role": role, "content": responsesContentToText(it.Content)})
				case "function_call":
					add(map[string]any{
						"role": "assistant", "content": "",
						"tool_calls": []map[string]any{{
							"id": it.CallID, "type": "function",
							"function": map[string]any{"name": it.Name, "arguments": it.Arguments},
						}},
					})
				case "function_call_output":
					add(map[string]any{"role": "tool", "content": it.Output, "tool_call_id": it.CallID})
				}
			}
		}
	}
	if len(msgs) == 0 {
		add(map[string]any{"role": "user", "content": ""})
	}
	doc := map[string]any{"model": in.Model, "messages": msgs, "max_tokens": max(in.MaxOutputTokens, 4096)}
	if len(in.Tools) > 0 {
		var tools []map[string]any
		for _, raw := range in.Tools {
			var t struct {
				Type        string          `json:"type"`
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
				Strict      bool            `json:"strict"`
			}
			if json.Unmarshal(raw, &t) != nil || (t.Type != "" && t.Type != "function") {
				continue
			}
			fn := map[string]any{"name": t.Name, "description": t.Description}
			if len(t.Parameters) > 0 {
				fn["parameters"] = rawMessageValue(t.Parameters)
			}
			if t.Strict {
				fn["strict"] = true
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
		if len(tools) > 0 {
			doc["tools"] = tools
		}
	}
	if v := rawMessageValue(in.ToolChoice); v != nil {
		doc["tool_choice"] = v
	}
	if in.Stream {
		doc["stream"] = true
	}
	if in.Temperature != nil {
		doc["temperature"] = *in.Temperature
	}
	if in.ParallelToolCalls != nil {
		doc["parallel_tool_calls"] = *in.ParallelToolCalls
	}
	return json.Marshal(doc)
}
func OpenAIToResponses(chatBody []byte, model string) ([]byte, error) {
	now := time.Now().Unix()
	var in struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Index   int `json:"index"`
			Message struct {
				Role      string         `json:"role"`
				Content   string         `json:"content"`
				ToolCalls []chatToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage chatUsage `json:"usage"`
	}
	if err := json.Unmarshal(chatBody, &in); err != nil {
		return nil, err
	}
	if in.Model == "" {
		in.Model = model
	}
	var output []map[string]any
	for _, c := range in.Choices {
		var toolCalls []map[string]any
		for _, tc := range c.Message.ToolCalls {
			toolCalls = append(toolCalls, map[string]any{
				"type": "function_call", "id": "fc_" + tc.ID, "call_id": tc.ID,
				"name": tc.Function.Name, "arguments": tc.Function.Arguments, "status": "completed",
			})
		}
		var content []map[string]any
		if c.Message.Content != "" {
			content = append(content, map[string]any{"type": "output_text", "text": c.Message.Content, "annotations": []any{}})
		}
		if len(content) > 0 || len(toolCalls) == 0 {
			output = append(output, map[string]any{
				"type": "message", "id": "msg_" + strconv.FormatInt(now, 10) + "_" + strconv.Itoa(c.Index),
				"status": "completed", "role": c.Message.Role, "content": content,
			})
		}
		output = append(output, toolCalls...)
	}
	status := "completed"
	if len(in.Choices) > 0 && in.Choices[0].FinishReason == "length" {
		status = "incomplete"
	}
	return json.Marshal(map[string]any{
		"id": "resp_" + strconv.FormatInt(now, 10), "object": "response", "created_at": now,
		"status": status, "model": in.Model, "output": output,
		"usage": map[string]any{
			"input_tokens": in.Usage.PromptTokens, "output_tokens": in.Usage.CompletionTokens,
			"total_tokens": in.Usage.TotalTokens,
		},
	})
}
