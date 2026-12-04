// routre: a low-RAM OpenAI-compatible gateway for local LLM coding agents.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/mariobgsp/routre/internal/config"
	"github.com/mariobgsp/routre/internal/proxy"
	"github.com/mariobgsp/routre/internal/router"
)

var version = "dev"

func main() {
	logger := log.New(os.Stderr, "[routre] ", log.LstdFlags)
	if err := run(os.Args[1:], logger); err != nil {
		logger.Printf("fatal: %v", err)
		os.Exit(1)
	}
}

func run(args []string, logger *log.Logger) error {
	sub := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}

	fs := flag.NewFlagSet(sub, flag.ExitOnError)
	cfgPath := fs.String("config", "config.json", "path to config file")
	port := fs.String("port", "", "override listen address (e.g. :20128)")
	target := fs.Float64("target", 90, "bench: required token-reduction %% (0 disables the gate)")
	url := fs.String("url", "http://127.0.0.1:20128", "list: gateway base URL to query")
	asJSON := fs.Bool("json", false, "list: emit JSON instead of the table")
	autostart := fs.Bool("autostart", false, "start: enable auto-start; stop: disable auto-start")
	debug := fs.Bool("debug", false, "serve: enable verbose trace logging (env ROUTRE_DEBUG=1 also enables)")
	detect := fs.Bool("detect", false, "setup: print agent hook hints")

	if sub != "logs" && sub != "update" && sub != "models" {
		if err := fs.Parse(args); err != nil {
			return err
		}
	}

	switch sub {
	case "version":
		fmt.Printf("routre %s\n", version)
		return nil
	case "setup":
		return cmdSetup(*cfgPath, *detect, logger)
	case "serve":
		return cmdServe(*cfgPath, *port, logger, *debug || os.Getenv("ROUTRE_DEBUG") == "1")
	case "check":
		return cmdCheck(*cfgPath, logger)
	case "doctor":
		return cmdDoctor(*cfgPath, logger)
	case "start":
		return cmdStart(*cfgPath, *autostart, logger)
	case "stop":
		return cmdStop(*cfgPath, *autostart, logger)
	case "restart":
		return cmdRestart(*cfgPath, logger)
	case "list":
		return cmdList(*cfgPath, *url, *asJSON, logger)
	case "logs":
		return cmdLogs("", args, logger)
	case "models":
		return cmdModels(args, logger)
	case "update":
		return cmdUpdate(args, logger)
	case "bench":
		return cmdBench(*cfgPath, *target, logger)
	default:
		return fmt.Errorf("unknown subcommand %q (want setup, serve, check, doctor, start, stop, restart, list, logs, models, bench, version)", sub)
	}
}

func buildRouter(cfg config.Config) *router.Router {
	r := router.New(proxy.TiersFromConfig(cfg), router.DefaultCooldownPolicy())
	r.SetForwardUnknown(cfg.ForwardUnknown)
	return r
}

func dataDir() string {
	if dir := os.Getenv("ROUTRE_CLI_DATA_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".routre")
}

func usageFilePath() string { return filepath.Join(dataDir(), "usage.json") }
func authTokenPath() string { return filepath.Join(dataDir(), "auth.tok") }

func mintProcessToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	path := authTokenPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(tok), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

func readProcessToken() string {
	b, err := os.ReadFile(authTokenPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
