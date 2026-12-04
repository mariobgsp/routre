package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"sort"

	"github.com/mariobgsp/routre/internal/config"
)

func cmdModels(args []string, logger *log.Logger) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(os.Stderr, "usage: routre models sync [-dry-run] [-prune] [-json] [-config config.json]")
		fmt.Fprintln(os.Stderr, "       routre models diff  [-prune] [-json] [-config config.json]  (dry-run alias)")
		return nil
	}
	if args[0] != "sync" && args[0] != "diff" {
		return fmt.Errorf("unknown models verb %q (want sync, diff)", args[0])
	}
	return cmdModelsSync(args[1:], logger, args[0] == "diff")
}

func cmdModelsSync(args []string, logger *log.Logger, dryRunForced bool) error {
	fs := flag.NewFlagSet("models sync", flag.ContinueOnError)
	cfgPath := fs.String("config", "config.json", "path to config file")
	dryRun := fs.Bool("dry-run", false, "show what would change without writing")
	prune := fs.Bool("prune", false, "remove models no longer advertised")
	asJSON := fs.Bool("json", false, "emit machine-readable diff as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if dryRunForced {
		*dryRun = true
	}
	st := config.NewStore(*cfgPath)
	if err := st.Load(); err != nil {
		return err
	}
	cfg := st.Get()
	if len(cfg.Tiers) == 0 {
		return fmt.Errorf("no tiers configured (run `routre setup`)")
	}

	rtr := buildRouter(cfg)
	failed := map[string]bool{}
	rtr.DiscoverModels(nil, func(name string, err error) {
		failed[name] = true
		logger.Printf("model discovery failed for %q: %v", name, err)
	})
	live := map[string][]string{}
	for _, s := range rtr.Status() {
		live[s.Provider] = append([]string(nil), s.Models...)
	}

	type diffEntry struct {
		Provider string   `json:"provider"`
		Added    []string `json:"added"`
		Removed  []string `json:"removed,omitempty"`
		Before   int      `json:"before"`
		After    int      `json:"after"`
		Skipped  bool     `json:"skipped,omitempty"`
		Reason   string   `json:"reason,omitempty"`
	}
	var diffs []diffEntry
	newCfg := cfg
	totalAdded, totalRemoved := 0, 0
	for ti := range newCfg.Tiers {
		for pi := range newCfg.Tiers[ti].Providers {
			p := &newCfg.Tiers[ti].Providers[pi]
			models, ok := live[p.Name]
			entry := diffEntry{Provider: p.Name, Before: len(p.Models), After: len(p.Models)}
			switch {
			case !ok:
				entry.Skipped, entry.Reason = true, "not in router"
			case failed[p.Name]:
				entry.Skipped, entry.Reason = true, "discovery failed — keeping config"
			default:
				after := append([]string(nil), models...)
				if *prune {
					sort.Strings(after)
				} else {
					after, _ = config.MergeModelIDs(p.Models, models)
				}
				entry.Added, entry.Removed = diffIDs(after, p.Models)
				entry.After = len(after)
				totalAdded += len(entry.Added)
				totalRemoved += len(entry.Removed)
				p.Models = after
			}
			diffs = append(diffs, entry)
		}
	}

	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{
			"dry_run": *dryRun, "prune": *prune,
			"total_added": totalAdded, "total_removed": totalRemoved, "providers": diffs,
		}, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	if totalAdded+totalRemoved == 0 {
		fmt.Println("models: no changes")
		return nil
	}
	if *dryRun {
		fmt.Printf("dry-run: %d added, %d removed (use without -dry-run to write %s)\n", totalAdded, totalRemoved, *cfgPath)
		return nil
	}
	if err := st.Save(newCfg); err != nil {
		return fmt.Errorf("save %s: %w", *cfgPath, err)
	}
	fmt.Printf("wrote %s — %d added, %d removed\n", *cfgPath, totalAdded, totalRemoved)
	return nil
}

func diffIDs(after, before []string) (added, removed []string) {
	oldSet := make(map[string]bool, len(before))
	for _, m := range before {
		oldSet[m] = true
	}
	newSet := make(map[string]bool, len(after))
	for _, m := range after {
		newSet[m] = true
		if !oldSet[m] {
			added = append(added, m)
		}
	}
	for _, m := range before {
		if !newSet[m] {
			removed = append(removed, m)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

func persistDiscoveredModels(st *config.Store, live map[string][]string, logger *log.Logger) int {
	cfg := st.Get()
	tiers := make([]config.Tier, len(cfg.Tiers))
	for i := range cfg.Tiers {
		tiers[i] = cfg.Tiers[i]
		tiers[i].Providers = append([]config.Provider(nil), cfg.Tiers[i].Providers...)
	}
	cfg.Tiers = tiers
	added := 0
	for ti := range cfg.Tiers {
		for pi := range cfg.Tiers[ti].Providers {
			p := &cfg.Tiers[ti].Providers[pi]
			merged, newIDs := config.MergeModelIDs(p.Models, live[p.Name])
			if len(newIDs) > 0 {
				p.Models = merged
				added += len(newIDs)
			}
		}
	}
	if added == 0 {
		return 0
	}
	if err := st.Save(cfg); err != nil {
		logger.Printf("model discovery: persist to %s failed: %v", st.Path(), err)
		return 0
	}
	logger.Printf("model discovery: persisted %d new model(s) to %s", added, st.Path())
	return added
}
