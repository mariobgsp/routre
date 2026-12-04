package rtk

import (
	"encoding/json"
	"strings"
	"testing"
)

func enc(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
func TestApplyShapes(t *testing.T) {
	big := strings.Repeat("same line of tool output\n", 300)
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"openai-tool", `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"tool","content":` + enc(big) + `}]}`, true},
		{"claude-string", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":` + enc(big) + `}]}]}`, true},
		{"claude-blocks", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":` + enc(big) + `}]}]}]}`, true},
		{"openai-text-block", `{"messages":[{"role":"tool","content":[{"type":"text","text":` + enc(big) + `}]}]}`, true},
		{"responses-output", `{"input":[{"type":"function_call_output","output":` + enc(big) + `}]}`, true},
		{"responses-message", `{"input":[{"type":"message","role":"tool","content":[{"type":"input_text","text":` + enc(big) + `}]}]}`, true},
		{"user-untouched", `{"messages":[{"role":"user","content":` + enc(big) + `}]}`, false},
		{"assistant-untouched", `{"messages":[{"role":"assistant","content":[{"type":"text","text":` + enc(big) + `}]}]}`, false},
	}
	r := New(DefaultConfig())
	for _, c := range cases {
		out, changed := r.Apply([]byte(c.body))
		if changed != c.want || len(out) > len(c.body) || (!changed && string(out) != c.body) {
			t.Fatalf("%s: changed=%v len %d -> %d", c.name, changed, len(c.body), len(out))
		}
		if changed {
			var v any
			if json.Unmarshal(out, &v) != nil {
				t.Fatalf("%s: invalid JSON", c.name)
			}
		}
	}
}
func TestApplyFailOpen(t *testing.T) {
	big := enc(strings.Repeat("tool output line\n", 300))
	bad := []string{
		``, `{`, `{"a":`, `{"messages":[`,
		`{"messages":[{"role":"tool","content":` + big + `},]}`,
		`{"messages":[{"role":"tool","content":` + big + `,}]}`,
		`{"messages":[{"role":"tool","content":` + big + `}],}`,
		`{"messages":[{"role":"tool","content":[{"type":"text","text":` + big + `,}]}]}`,
		`{"messages":[{"role":"tool","content":"` + strings.Repeat("x", 1000),
		`{"model":01,"messages":[{"role":"tool","content":` + big + `}]}`,
		`{"messages":[{"role":"tool","content":` + big + `}]}x`,
	}
	r := New(Config{Enabled: true, MinBytes: 0, MaxBytes: 1 << 20, Level: "routre", ScanBytes: 1 << 20})
	for _, in := range bad {
		if out, changed := r.Apply([]byte(in)); changed || string(out) != in {
			t.Fatalf("malformed input changed: %q", in)
		}
	}
}
func TestDisabledAndReload(t *testing.T) {
	body := []byte(`{"messages":[{"role":"tool","content":` + enc(strings.Repeat("line\n", 500)) + `}]}`)
	r := New(Config{Enabled: false})
	if out, changed := r.Apply(body); changed || string(out) != string(body) {
		t.Fatal("disabled RTK modified the body")
	}
	r.Update(DefaultConfig())
	if out, changed := r.Apply(body); !changed || len(out) >= len(body) {
		t.Fatal("Update did not enable compression")
	}
	r.Update(Config{Enabled: false})
	if r.Enabled() {
		t.Fatal("Update did not disable compression")
	}
}
func TestBoundsAndFilters(t *testing.T) {
	short := strings.Repeat("line\n", 1000)
	if got := headTail(short, 100, 100); len(got) > 264 || !strings.Contains(got, "bytes omitted") {
		t.Fatalf("headTail not bounded: %d bytes", len(got))
	}
	text := strings.Repeat("some log line of output\n", 400)
	std := Config{Enabled: true, MinBytes: 500, MaxBytes: 1 << 20}
	routre := std
	routre.Level = "routre"
	sOut, sOK := compressText(std, text)
	rOut, rOK := compressText(routre, text)
	if !sOK || !rOK || len(sOut) >= len(text) || len(rOut) >= len(text) || len(rOut) > len(sOut) {
		t.Fatal("filter/routre reduction mismatch")
	}
	diff := "diff --git a/x.go b/x.go\n" + strings.Repeat("+changed line\n", 1000)
	got := clip(gitDiff(diff), 2, 40, 15, true)
	if len(got) >= len(diff) || !strings.HasPrefix(got, "diff --git") {
		t.Fatal("git-diff filter must shrink and preserve the header")
	}
}
func TestBudget(t *testing.T) {
	seg := enc(strings.Repeat("some tool output line\n", 50))
	parts := make([]string, 3000)
	for i := range parts {
		parts[i] = `{"role":"tool","content":` + seg + `}`
	}
	body := []byte(`{"messages":[` + strings.Join(parts, ",") + `]}`)
	cfg := DefaultConfig()
	cfg.BudgetMS = 1
	out, _, _, partial := New(cfg).ApplyBody(body)
	if len(out) > len(body) {
		t.Fatalf("payload grew: %d -> %d", len(body), len(out))
	}
	if !partial {
		t.Skip("machine too fast to exceed a 1 ms budget")
	}
}
func bigToolBody(n int) []byte {
	var b strings.Builder
	b.WriteString("src/internal/pkg/file.go\n")
	for b.Len() < n {
		b.WriteString("internal/proxy/very/long/path/component/file_")
		b.WriteString(strings.Repeat("x", 24))
		b.WriteString(".go\n")
	}
	body, _ := json.Marshal(map[string]any{"model": "m", "messages": []any{map[string]any{"role": "tool", "content": b.String()}}})
	return body
}
func BenchmarkApplyLargeTool(b *testing.B) {
	in := bigToolBody(8 << 20)
	r := New(DefaultConfig())
	b.SetBytes(int64(len(in)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = r.Apply(in)
	}
}
func FuzzApply(f *testing.F) {
	r := New(DefaultConfig())
	f.Fuzz(func(t *testing.T, in []byte) {
		if out, _ := r.Apply(in); len(out) > len(in) {
			t.Fatal("payload grew")
		}
	})
}
