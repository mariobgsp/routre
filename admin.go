package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/rtk"
	"github.com/mariobgsp/routre/internal/tokenize"
	"github.com/mariobgsp/routre/internal/update"
)

func cmdBench(cfgPath string, targetPct float64, logger *log.Logger) error {
	st := config.NewStore(cfgPath)
	if err := st.Load(); err != nil {
		return err
	}
	cfg := st.Get()
	tk := rtk.New(rtk.Config{Enabled: cfg.RTK.Enabled, MinBytes: cfg.RTK.MinBytes, MaxBytes: cfg.RTK.MaxBytes, Level: cfg.RTK.Level})
	pattern := filepath.Join("benchdata", "*.json")
	files, err := filepath.Glob(pattern)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		if exe, exeErr := os.Executable(); exeErr == nil {
			files, _ = filepath.Glob(filepath.Join(filepath.Dir(exe), "benchdata", "*.json"))
		}
	}
	if len(files) == 0 {
		return fmt.Errorf("no benchdata found at %s (or next to the binary); run from the repo root", pattern)
	}

	var toolSum float64
	var totalToolBefore, totalToolAfter int
	worst, worstFile := 100.0, ""
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		out, _ := tk.Apply(data)
		tb := toolTokens(data)
		ta := toolTokens(out)
		toolSum += reduction(tb, ta)
		totalToolBefore += tb
		totalToolAfter += ta
		if tb > 0 {
			if tr := reduction(tb, ta); tr < worst {
				worst, worstFile = tr, filepath.Base(f)
			}
		}
	}
	n := float64(len(files))
	toolAvg := toolSum / n
	fmt.Println("routre bench — RTK token reduction")
	fmt.Print("metric: BPE token count (cl100k_base, embedded); see internal/tokenize\n")
	fmt.Printf("aggregate TOOL reduction   : %5.1f%%  (%d → %d est. tokens)  [RTK guarantee]\n", toolAvg, totalToolBefore, totalToolAfter)
	fmt.Printf("per-payload worst           : %5.1f%% (%s)\n", worst, worstFile)
	fmt.Printf("target gate                : %5.1f%% on tool reduction (aggregate AND per-payload)\n", targetPct)

	if targetPct <= 0 {
		fmt.Println("result: gate disabled (-target 0); reporting only")
		return nil
	}
	if toolAvg+0.01 < targetPct {
		return fmt.Errorf("BENCH FAIL: aggregate tool reduction %.1f%% < target %.1f%%", toolAvg, targetPct)
	}
	if worst+0.01 < targetPct {
		return fmt.Errorf("BENCH FAIL: per-payload tool reduction %.1f%% (%s) < target %.1f%%", worst, worstFile, targetPct)
	}
	fmt.Println("result: PASS")
	return nil
}

func reduction(before, after int) float64 {
	if before == 0 {
		return 0
	}
	return 100 * (1 - float64(after)/float64(before))
}

func toolTokens(body []byte) int {
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return 0
	}
	total := 0
	count := func(s string) { total += tokenize.Count(s, tokenize.KindOpenAI) }
	msgs, _ := doc["messages"].([]any)
	for _, m := range msgs {
		msg, _ := m.(map[string]any)
		role, _ := msg["role"].(string)
		if s, ok := msg["content"].(string); ok {
			if role == "tool" {
				count(s)
			}
			continue
		}
		blocks, _ := msg["content"].([]any)
		for _, blk := range blocks {
			b, _ := blk.(map[string]any)
			switch b["type"] {
			case "tool_result":
				switch c := b["content"].(type) {
				case string:
					count(c)
				case []any:
					for _, tb := range c {
						if tbm, ok := tb.(map[string]any); ok {
							if s, ok := tbm["text"].(string); ok {
								count(s)
							}
						}
					}
				}
			case "text":
				if role == "tool" {
					if s, ok := b["text"].(string); ok {
						count(s)
					}
				}
			}
		}
	}
	return total
}

func cmdUpdate(args []string, logger *log.Logger) error {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	checkOnly := fs.Bool("check", false, "only report whether an update is available")
	if err := fs.Parse(args); err != nil {
		return err
	}
	current := strings.TrimSpace(version)
	rel, err := update.Latest()
	if err != nil {
		return fmt.Errorf("checking for updates: %w", err)
	}
	logger.Printf("current=%s latest=%s", current, rel.Tag)
	switch cmp := update.CompareVersions(current, rel.Tag); {
	case cmp > 0:
		fmt.Printf("routre %s is newer than %s — nothing to do\n", current, rel.Tag)
		return nil
	case cmp == 0:
		fmt.Println("already up to date:", current)
		return nil
	}
	if *checkOnly {
		fmt.Printf("update available: %s -> %s\n", current, rel.Tag)
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate own binary: %w", err)
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return fmt.Errorf("resolve own binary: %w", err)
	}
	fmt.Printf("updating %s -> %s ...\n", current, rel.Tag)
	if err := rel.Apply(exe); err != nil {
		return err
	}
	fmt.Println("updated to", rel.Tag, "— run 'routre version' to confirm")
	return nil
}
