package jsonx

import (
	"encoding/json"
	"testing"
)

func TestUnescapeDifferential(t *testing.T) {
	for _, raw := range []string{`plain ascii`, `a\n\t\"\\`, `caf\u00e9`, `\uD83D\uDE00`, `\uD800`} {
		var want string
		if err := json.Unmarshal([]byte(`"`+raw+`"`), &want); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", raw, err)
		}
		if got := string(Unescape([]byte(raw), nil)); got != want {
			t.Errorf("Unescape(%q) = %q, want %q", raw, got, want)
		}
	}
}
func TestFieldsAndSpans(t *testing.T) {
	body := []byte(`{"model":"gpt-5","stream":true,"nested":{"a":[1,2]},"s":"a\"b"}`)
	if Model(body) != "gpt-5" || !Stream(body) {
		t.Fatal("Model/Stream mismatch")
	}
	vs, ve, ok := Field(body, "nested")
	if !ok || string(body[vs:ve]) != `{"a":[1,2]}` {
		t.Fatalf("Field nested = %q", body[vs:ve])
	}
	vs, _, ok = Field(body, "s")
	if s, _, ok2 := Unquote(body, vs); !ok || !ok2 || s != `a"b` {
		t.Fatalf("Unquote = %q, %v", s, ok2)
	}
	if Stream([]byte(`{"stream": false}`)) {
		t.Fatal("Stream must be false")
	}
}
func TestRejectsMalformed(t *testing.T) {
	walk := func([]byte, int, int) bool { return true }
	arr := func(int, int) bool { return true }
	for _, s := range []string{``, `{"a":`, `{"a":1,}`, `{"a":[1,]}`, `{"a":01}`, `{"a":tru}`, `{"a":"x}`} {
		if _, ok := Object([]byte(s), 0, walk); ok {
			t.Errorf("Object accepted malformed %q", s)
		}
	}
	if _, ok := Array([]byte(`[1,]`), 0, arr); ok {
		t.Error("Array accepted a trailing comma")
	}
	if _, ok := Object([]byte(`{"a":[1,true,null,"x",{"b":-1.5e2}]}`), 0, walk); !ok {
		t.Error("Object rejected valid JSON")
	}
}
