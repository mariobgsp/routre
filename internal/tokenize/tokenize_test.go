package tokenize

import (
	"strings"
	"testing"
)

func TestCountKnown(t *testing.T) {
	cases := map[string]int{"": 0, "a": 1, "hello": 1, "world": 1, "hello world": 2, "the quick brown fox jumps over the lazy dog": 9}
	for text, want := range cases {
		if got := Count(text, KindOpenAI); got != want {
			t.Errorf("Count(%q) = %d, want %d", text, got, want)
		}
	}
}
func TestEstimate(t *testing.T) {
	cases := map[string]int{"": 0, "a": 1, "abcdefgh": 2, "ab\ncd": 2, "你好世界": 4}
	for text, want := range cases {
		if got := Estimate(text); got != want {
			t.Errorf("Estimate(%q) = %d, want %d", text, got, want)
		}
	}
}
func TestCappedSwitch(t *testing.T) {
	at := strings.Repeat("a", ExactLimit)
	over := strings.Repeat("a", ExactLimit+1)
	if CountCapped(at) != int64(Count(at, KindOpenAI)) {
		t.Fatal("CountCapped must be exact at the cap")
	}
	if CountCapped(over) != int64(EstimateFast(over)) || ClampCount(over) != int64(len(over)+2)/3+1 {
		t.Fatal("capped helpers used exact BPE above the cap")
	}
	var seen []int
	SetCountObserver(func(n int) { seen = append(seen, n) })
	defer SetCountObserver(nil)
	CountCapped(over)
	ClampCount(over)
	if len(seen) != 0 {
		t.Fatalf("exact Count ran above the cap: %v", seen)
	}
	CountCapped("abcd")
	if len(seen) != 1 || seen[0] != 4 {
		t.Fatalf("observer below cap = %v, want [4]", seen)
	}
}
