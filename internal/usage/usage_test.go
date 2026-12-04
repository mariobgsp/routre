package usage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecordAggregationAndCost(t *testing.T) {
	s := New("")
	p := Prices{InputPerMillion: 0.6, OutputPerMillion: 2.0}
	s.Record("openrouter", "tencent/hy3", 100, 50, 40, 0, p, 0)
	s.Record("openrouter", "tencent/hy3", 100, 50, 40, 0, p, 0)
	rows := s.Snapshot()
	if len(rows) != 1 {
		t.Fatalf("rows = %d", len(rows))
	}
	r := rows[0]
	if r.PromptTokens != 200 || r.CompletionTokens != 100 || r.Requests != 2 || r.RTKSavedTokens != 80 ||
		r.TotalTokens() != 300 || r.TotalSavedTokens() != 80 {
		t.Fatalf("aggregation: %+v", r)
	}
	if r.CostUSD < 0.00031 || r.CostUSD > 0.00033 || r.SavedUSD < 0.000047 || r.SavedUSD > 0.000049 {
		t.Fatalf("cost=%v saved=%v", r.CostUSD, r.SavedUSD)
	}
}

func TestRecordFullCacheSavings(t *testing.T) {
	s := New("")
	p := Prices{InputPerMillion: 1, OutputPerMillion: 4}
	s.RecordFull("openai", "gpt-4o", 1_000_000, 1000, 0, 0, 1_000_000, 0, p, 0)
	if got := s.Snapshot()[0].CacheSavingsUSD; got < 0.899 || got > 0.901 {
		t.Fatalf("read savings = %v", got)
	}
	s.RecordFull("openai", "gpt-4o", 1_000_000, 1000, 0, 0, 0, 1_000_000, p, 0)
	if got := s.Snapshot()[0].CacheSavingsUSD; got < 0.649 || got > 0.651 {
		t.Fatalf("net savings = %v", got)
	}
}

func TestPersistenceAndJSONShape(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.json")
	s := New(p)
	s.Record("a", "m1", 10, 20, 5, 3, Prices{}, 0)
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"cache_saved_tokens"`) {
		t.Fatalf("json shape: %s", data)
	}
	dst, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	rows := dst.Snapshot()
	if len(rows) != 1 || rows[0].Model != "m1" || rows[0].PromptTokens != 10 || rows[0].Requests != 1 {
		t.Fatalf("round trip = %+v", rows)
	}
}

func TestRowCap(t *testing.T) {
	s := New("")
	s.SetReservedModels([]string{"real-model"})
	for i := 0; i < 600; i++ {
		s.RecordFull("p", fmt.Sprintf("model-%d", i), 2, 1, 0, 0, 0, 0, Prices{}, 0)
	}
	s.RecordFull("p", "real-model", 5, 1, 0, 0, 0, 0, Prices{}, 0)
	rows := s.Snapshot()
	var prompt, requests int64
	sawOther, sawReal := false, false
	for _, r := range rows {
		prompt += r.PromptTokens
		requests += r.Requests
		sawOther = sawOther || r.Model == "_other"
		sawReal = sawReal || r.Model == "real-model"
	}
	if len(rows) > maxRows+1 || !sawOther || !sawReal || prompt != 1205 || requests != 601 {
		t.Fatalf("cap: rows=%d other=%v real=%v prompt=%d requests=%d", len(rows), sawOther, sawReal, prompt, requests)
	}
}
