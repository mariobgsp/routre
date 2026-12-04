package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/mariobgsp/routre/internal/config"
)

func cmdSetup(cfgPath string, detect bool, logger *log.Logger) error {
	in := bufio.NewReader(os.Stdin)
	ask := func(prompt, def string) string {
		if def == "" {
			fmt.Printf("%s: ", prompt)
		} else {
			fmt.Printf("%s [%s]: ", prompt, def)
		}
		line, err := in.ReadString('\n')
		if err != nil && line == "" {
			return def
		}
		if line = strings.TrimSpace(line); line == "" {
			return def
		}
		return line
	}
	yes := func(prompt string, def bool) bool {
		d := "n"
		if def {
			d = "y"
		}
		return strings.HasPrefix(strings.ToLower(ask(prompt, d)), "y")
	}
	fmt.Println("routre setup — interactive configuration")
	fmt.Print("(API keys are written to routre.env, never into the config)\n\n")

	cfg := config.Default()
	cfg.Listen = ask("listen address", cfg.Listen)
	for yes("add a provider?", false) {
		p := config.Provider{Name: ask("provider name (e.g. openrouter)", "")}
		if p.Name == "" {
			logger.Printf("skipped: provider name required")
			continue
		}
		p.Kind = config.Kind(ask("kind (openai/anthropic)", "openai"))
		if p.Kind != config.KindOpenAI && p.Kind != config.KindAnthropic {
			logger.Printf("skipped: kind must be openai or anthropic")
			continue
		}
		defURL := "https://api.openai.com/v1"
		if p.Kind == config.KindAnthropic {
			defURL = "https://api.anthropic.com"
		}
		p.BaseURL = ask("base URL (OpenAI-compatible endpoint)", defURL)
		if m := ask("models (comma-separated; empty = auto-discover)", ""); m != "" {
			p.Models = strings.Split(m, ",")
		}
		p.APIKeyEnv = suggestEnvName(p.Name)
		if key := ask("API key (empty = use an existing env var)", ""); key != "" {
			appendEnvLine(p.APIKeyEnv, key)
		}
		if len(cfg.Tiers) == 0 {
			cfg.Tiers = []config.Tier{{Name: "subscription"}}
		}
		cfg.Tiers[0].Providers = append(cfg.Tiers[0].Providers, p)
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := marshalConfig(cfg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(cfgPath, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", cfgPath, err)
	}
	envPath := config.EnvFilePath(cfgPath)
	if err := flushEnvFile(envPath); err != nil {
		return err
	}
	fmt.Printf("\nwrote %s and %s\nnext: `routre serve -config %s` then point your coding agent at http://127.0.0.1:20128\n", cfgPath, envPath, cfgPath)
	if detect {
		logger.Printf("detect: point agents at http://127.0.0.1:20128")
		fmt.Printf("[detect] export OPENAI_BASE_URL=http://127.0.0.1:20128 ANTHROPIC_BASE_URL=http://127.0.0.1:20128\n")
	}
	return nil
}

func suggestEnvName(providerName string) string {
	name := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, providerName)
	if name = strings.ToUpper(name); name == "" {
		name = "PROVIDER"
	}
	return name + "_API_KEY"
}

func marshalConfig(cfg config.Config) ([]byte, error) { return json.MarshalIndent(cfg, "", "  ") }

var envLines []string

func appendEnvLine(key, value string) {
	line := key + "=" + value
	for i, l := range envLines {
		if strings.HasPrefix(l, key+"=") {
			envLines[i] = line
			return
		}
	}
	envLines = append(envLines, line)
}

func flushEnvFile(path string) error {
	if len(envLines) == 0 {
		_ = os.Remove(path)
		return nil
	}
	if err := os.WriteFile(path, []byte(strings.Join(envLines, "\n")+"\n"), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)
	return nil
}
