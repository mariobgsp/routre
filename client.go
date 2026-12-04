package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/reqlog"
	"github.com/mariobgsp/routre/internal/usage"
)

func cmdList(cfgPath, url string, asJSON bool, _ *log.Logger) error {
	st := config.NewStore(cfgPath)
	if err := st.Load(); err != nil {
		return err
	}
	cfg := st.Get()
	if asJSON {
		return cmdListJSON(cfg, url)
	}
	fmt.Println("== configured providers ==")
	if len(cfg.Tiers) == 0 {
		fmt.Println("  (none — run `routre setup`)")
	}
	for _, t := range cfg.Tiers {
		for _, p := range t.Providers {
			_, keySet := os.LookupEnv(p.APIKeyEnv)
			price := "cost n/a"
			if p.PriceIn > 0 || p.PriceOut > 0 {
				price = fmt.Sprintf("$%.4f/M in, $%.4f/M out", p.PriceIn, p.PriceOut)
			}
			keyState := "key MISSING"
			if keySet {
				keyState = "key ok"
			}
			fmt.Printf("  [%s] %-14s %-9s %-8s models=%s %s\n", t.Name, p.Name, p.Kind, keyState, strings.Join(p.Models, ","), price)
		}
	}
	rows, live := loadRows(url)
	printUsageTo(os.Stdout, rows, live)
	return nil
}

func cmdListJSON(cfg config.Config, url string) error {
	providers := make([]map[string]any, 0, len(cfg.Tiers))
	for _, t := range cfg.Tiers {
		for _, p := range t.Providers {
			_, keySet := os.LookupEnv(p.APIKeyEnv)
			providers = append(providers, map[string]any{
				"name": p.Name, "tier": t.Name, "kind": string(p.Kind),
				"base_url": p.BaseURL, "api_key_env": p.APIKeyEnv,
				"models": p.Models, "key_set": keySet,
			})
		}
	}
	rows, live := loadRows(url)
	doc, err := buildListJSON(rows, providers, live)
	if err != nil {
		return err
	}
	fmt.Println(string(doc))
	return nil
}

func loadRows(url string) ([]usage.Row, bool) {
	var rows []usage.Row
	live := false
	if u, err := fetchJSON(url + "/v1/usage"); err == nil {
		live = true
		if ra, ok := u["rows"].([]any); ok {
			for _, r := range ra {
				rows = append(rows, parseRow(r))
			}
		}
	}
	if len(rows) == 0 && !live {
		if use, err := usage.Load(usageFilePath()); err == nil {
			rows = use.Snapshot()
		}
	}
	return rows, live
}

func buildListJSON(rows []usage.Row, providers []map[string]any, live bool) ([]byte, error) {
	var prompt, completion, saved, requests int64
	var cost, savedUSD float64
	for _, r := range rows {
		prompt += r.PromptTokens
		completion += r.CompletionTokens
		saved += r.TotalSavedTokens()
		requests += r.Requests
		cost += r.CostUSD
		savedUSD += r.SavedUSD
	}
	return json.MarshalIndent(map[string]any{
		"source": map[string]any{"live": live}, "providers": providers, "ledger": rows,
		"totals": map[string]any{
			"requests": requests, "prompt_tokens": prompt, "completion_tokens": completion,
			"saved_tokens": saved, "cost_usd": cost, "saved_usd": savedUSD,
		},
	}, "", "  ")
}

func printUsageTo(w io.Writer, rows []usage.Row, live bool) {
	source := "persisted"
	if live {
		source = "live"
	}
	fmt.Fprintf(w, "\n== token & cost ledger ==\n  source: %s\n", source)
	if len(rows) == 0 {
		fmt.Fprintln(w, "  no traffic yet — make a request through the gateway")
		return
	}
	by := map[string]*usage.Row{}
	var names []string
	for _, r := range rows {
		c := r.Provider
		if c == "" {
			c = "unknown"
		}
		if by[c] == nil {
			by[c] = &usage.Row{Provider: c}
			names = append(names, c)
		}
		by[c].Add(r)
	}
	sort.Strings(names)

	var reqs, prompt, completion, saved int64
	var cost, savedUSD float64
	for _, c := range names {
		r := by[c]
		reqs += r.Requests
		prompt += r.PromptTokens
		completion += r.CompletionTokens
		saved += r.TotalSavedTokens()
		cost += r.CostUSD
		savedUSD += r.SavedUSD
		fmt.Fprintf(w, "\n  %s\n    requests: %d\n    consumed: %d tokens (%d in + %d out)\n    saved:    %d tokens (rtk %d + cache %d)\n",
			c, r.Requests, r.TotalTokens(), r.PromptTokens, r.CompletionTokens, r.TotalSavedTokens(), r.RTKSavedTokens, r.CacheSavedTokens)
	}
	totalCost, totalSaved := "n/a", "n/a"
	if cost > 0 || savedUSD > 0 {
		totalCost, totalSaved = fmt.Sprintf("$%.4f", cost), fmt.Sprintf("$%.4f", savedUSD)
	}
	pctVal := 0.0
	if base := prompt + completion + saved; base > 0 {
		pctVal = 100 * float64(saved) / float64(base)
	}
	fmt.Fprintf(w, "\n  TOTAL\n    requests: %d\n    consumed: %d tokens (%d in + %d out)\n    saved:    %d tokens (%.1f%% of consumed)\n    cost:     %s   saved: %s\n",
		reqs, prompt+completion, prompt, completion, saved, pctVal, totalCost, totalSaved)
	if saved > 0 {
		fmt.Fprintf(w, "\n  9-MB gateway • bench-gated 90%% RTK • saved %d tokens (%s) you would have paid\n", saved, totalSaved)
	}
}

func fetchJSON(url string) (map[string]any, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if tok := readProcessToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func parseRow(v any) usage.Row {
	var r usage.Row
	b, _ := json.Marshal(v)
	_ = json.Unmarshal(b, &r)
	return r
}

func cmdLogs(cfgPath string, args []string, logger *log.Logger) error {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	n := fs.Int("n", 50, "number of most recent entries to print (0 = all)")
	follow := fs.Bool("f", false, "follow the log as it grows")
	errorsOnly := fs.Bool("errors", false, "only show failures")
	providerFilter := fs.String("provider", "", "only show entries served by this provider name")
	fs.StringVar(&cfgPath, "config", cfgPath, "path to config file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := filepath.Join(dataDir(), "requests.jsonl")
	if st := config.NewStore(cfgPath); st.Load() == nil && st.Get().RequestLog != "" {
		path = st.Get().RequestLog
	}
	var keep func(reqlog.Entry) bool
	if *errorsOnly || *providerFilter != "" {
		keep = func(e reqlog.Entry) bool {
			if *errorsOnly && e.Status < 400 && e.Class != "all_failed" && e.Class != "failover" && e.Class != "error" {
				return false
			}
			return *providerFilter == "" || e.Provider == *providerFilter
		}
	}
	if *follow {
		return followLog(path, logger, keep)
	}
	return printTail(path, *n, keep)
}

func printTail(path string, n int, keep func(reqlog.Entry) bool) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %v", path, err)
	}
	lines := strings.Split(string(data), "\n")
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	printLines(lines, keep)
	return nil
}

func printLines(lines []string, keep func(reqlog.Entry) bool) {
	for _, l := range lines {
		if l == "" {
			continue
		}
		if keep == nil {
			fmt.Println(l)
		} else if e, ok := parseEntry(l); ok && keep(e) {
			fmt.Println(l)
		}
	}
}

func followLog(path string, logger *log.Logger, keep func(reqlog.Entry) bool) error {
	if err := printTail(path, 50, keep); err != nil {
		logger.Printf("warning: %v (waiting for the log to appear)", err)
	}
	logger.Printf("following %s (ctrl-C to stop)", path)
	offset := 0
	if fi, err := os.Stat(path); err == nil {
		offset = int(fi.Size())
	}
	for {
		time.Sleep(500 * time.Millisecond)
		data, err := os.ReadFile(path)
		if err == nil && len(data) > offset {
			printLines(strings.Split(string(data[offset:]), "\n"), keep)
			offset = len(data)
		}
	}
}

func parseEntry(line string) (reqlog.Entry, bool) {
	var e reqlog.Entry
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return reqlog.Entry{}, false
	}
	return e, true
}
