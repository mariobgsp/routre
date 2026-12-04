package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mariobgsp/routre/internal/config"
)

const (
	systemdUnit   = "routre.service"
	systemdSocket = "routre.socket"
	launchdLabel  = "dev.routercli.daemon"
	defaultPort   = 20128
)

var launchdPlistNames = []string{"dev.routercli.daemon.plist", "dev.routrecli.daemon.plist"}

var (
	runCommand = func(cmd *exec.Cmd) (string, error) {
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	runQuiet = func(cmd *exec.Cmd) error {
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		return cmd.Run()
	}
	lookPath    = exec.LookPath
	killProcess = func(pid int) error {
		p, err := os.FindProcess(pid)
		if err != nil {
			return err
		}
		return p.Signal(syscall.SIGTERM)
	}
	spawnDaemon = func(cfgPath string, logger *log.Logger) error {
		bin, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve executable: %v", err)
		}
		logPath := daemonLogPath()
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("open daemon log %s: %v", logPath, err)
		}
		defer f.Close()
		devnull, err := os.OpenFile(os.DevNull, os.O_RDONLY, 0)
		if err != nil {
			return fmt.Errorf("open %s: %v", os.DevNull, err)
		}
		defer devnull.Close()
		proc, err := os.StartProcess(bin, []string{bin, "serve", "-config", cfgPath}, &os.ProcAttr{
			Env: os.Environ(), Files: []*os.File{devnull, f, f}, Sys: detachAttr(),
		})
		if err != nil {
			return fmt.Errorf("start daemon: %v", err)
		}
		logger.Printf("daemon spawned (pid %d, log %s)", proc.Pid, logPath)
		return nil
	}
)

func cmdStart(cfgPath string, autostart bool, logger *log.Logger) error {
	return cmdManage("start", cfgPath, autostart, logger)
}
func cmdStop(cfgPath string, autostart bool, logger *log.Logger) error {
	return cmdManage("stop", cfgPath, autostart, logger)
}
func cmdRestart(cfgPath string, logger *log.Logger) error {
	return cmdManage("restart", cfgPath, false, logger)
}

func cmdManage(action, cfgPath string, autostart bool, logger *log.Logger) error {
	handled, err := manage(runtime.GOOS, action, autostart, logger)
	if err != nil || handled {
		return err
	}
	switch action {
	case "start":
		if autostart {
			return fmt.Errorf("no systemd/launchd service found — auto-start requires an installed service (see deploy/ or `make install`)")
		}
		return startBySpawn(runtime.GOOS, cfgPath, logger)
	case "stop":
		if autostart {
			logger.Printf("no active systemd/launchd service found — nothing to disable for auto-start")
		}
		return stopByPort(runtime.GOOS, cfgPath, logger)
	}
	return restartBySpawn(runtime.GOOS, cfgPath, logger)
}

func manage(goos, action string, autostart bool, logger *log.Logger) (bool, error) {
	past := map[string]string{"start": "started", "stop": "stopped", "restart": "restarted"}[action]
	if action == "restart" {
		autostart = false
	}
	switch detectManager(goos) {
	case "systemd":
		scope := systemdKnownScope()
		if action == "stop" {
			scope = activeSystemdScope()
		}
		if scope == "" {
			if action == "stop" {
				logger.Printf("unit %s installed but not active — falling back to port scan", systemdUnit)
			}
			return false, nil
		}
		sctl := func(args ...string) *exec.Cmd { return systemctlCmd(scope, args...) }
		if err := runQuiet(sctl(action, systemdUnit)); err != nil {
			return false, fmt.Errorf("systemctl %s %s: %v", action, systemdUnit, err)
		}
		logger.Printf("%s %s (%s scope)", past, systemdUnit, scope)
		if action == "stop" {
			if out, err := runCommand(sctl("is-active", systemdSocket)); err == nil && strings.TrimSpace(out) == "active" {
				if err := runQuiet(sctl("stop", systemdSocket)); err == nil {
					logger.Printf("stopped %s", systemdSocket)
				}
			}
		}
		if autostart {
			verb, word := "enable", "enabled"
			if action == "stop" {
				verb, word = "disable", "disabled"
			}
			if err := runQuiet(sctl(verb, systemdUnit)); err != nil {
				return false, fmt.Errorf("systemctl %s %s: %v", verb, systemdUnit, err)
			}
			if err := runQuiet(sctl(verb, systemdSocket)); err != nil {
				logger.Printf("note: socket %s not %s (%v)", systemdSocket, verb+"d", err)
			}
			logger.Printf("auto-start %s (%s)", word, systemdUnit)
		}
		return true, nil

	case "launchd":
		plist := findLaunchdPlist()
		if plist == "" {
			return false, nil
		}
		if action == "restart" && launchdLoaded() {
			if err := runQuiet(exec.Command("launchctl", "kickstart", "-k", fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel))); err != nil {
				return false, fmt.Errorf("launchctl kickstart: %v", err)
			}
			logger.Printf("restarted %s", launchdLabel)
			return true, nil
		}
		if action == "restart" {
			action = "start"
			past = "started"
		}
		if action == "stop" && !launchdLoaded() {
			logger.Printf("launchd job %s installed but not loaded — falling back to port scan", launchdLabel)
			return false, nil
		}
		verb := map[string]string{"start": "load", "stop": "unload"}[action]
		args := []string{verb, plist}
		if autostart {
			args = []string{verb, "-w", plist}
		}
		if err := runQuiet(exec.Command("launchctl", args...)); err != nil {
			return false, fmt.Errorf("launchctl %s: %v", strings.Join(args, " "), err)
		}
		if autostart {
			word := "enabled"
			if action == "stop" {
				word = "disabled"
			}
			logger.Printf("%s %s, auto-start %s", past, launchdLabel, word)
		} else {
			logger.Printf("%s %s", past, launchdLabel)
		}
		return true, nil
	}
	return false, nil
}

func startBySpawn(goos, cfgPath string, logger *log.Logger) error {
	port := listenPort(cfgPath)
	pid, err := pidOnPort(goos, port)
	if err != nil {
		return err
	}
	if pid > 0 {
		logger.Printf("gateway already running (pid %d on :%d)", pid, port)
		return nil
	}
	return spawnWait(goos, cfgPath, logger, "start")
}

func restartBySpawn(goos, cfgPath string, logger *log.Logger) error {
	if err := stopByPort(goos, cfgPath, logger); err != nil {
		return err
	}
	return spawnWait(goos, cfgPath, logger, "restart")
}

func spawnWait(goos, cfgPath string, logger *log.Logger, what string) error {
	if err := spawnDaemon(cfgPath, logger); err != nil {
		return err
	}
	port := listenPort(cfgPath)
	pid, err := waitPort(goos, port, true)
	if err != nil {
		return fmt.Errorf("%s: %v", what, err)
	}
	logger.Printf("gateway up (pid %d on :%d)", pid, port)
	return nil
}

func stopByPort(goos, cfgPath string, logger *log.Logger) error {
	port := listenPort(cfgPath)
	pid, err := pidOnPort(goos, port)
	if err != nil {
		return err
	}
	if pid == 0 {
		logger.Printf("gateway is not running (nothing listening on :%d)", port)
		return nil
	}
	if err := killProcess(pid); err != nil {
		return fmt.Errorf("stop pid %d: %v", pid, err)
	}
	logger.Printf("stop signal sent to pid %d", pid)
	if _, err := waitPort(goos, port, false); err != nil {
		return err
	}
	logger.Printf("gateway stopped (port :%d released)", port)
	return nil
}

func waitPort(goos string, port int, up bool) (int, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		pid, err := pidOnPort(goos, port)
		if !up && err != nil {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if (pid > 0) == up {
			return pid, nil
		}
		if time.Now().After(deadline) {
			if up {
				return 0, fmt.Errorf("daemon did not start listening on :%d within 10s (check %s)", port, daemonLogPath())
			}
			return 0, fmt.Errorf("pid %d still listening on :%d after 10s (SIGTERM ignored?)", pid, port)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func daemonLogPath() string { return filepath.Join(dataDir(), "daemon.log") }

func haveExec(name string) bool { p, err := lookPath(name); return err == nil && p != "" }

func systemctlCmd(scope string, args ...string) *exec.Cmd {
	if scope == "user" {
		return exec.Command("systemctl", append([]string{"--user"}, args...)...)
	}
	return exec.Command("systemctl", args...)
}

func systemdScope(active bool) string {
	verb := "list-unit-files"
	if active {
		verb = "is-active"
	}
	for _, scope := range []string{"system", "user"} {
		out, err := runCommand(systemctlCmd(scope, verb, systemdUnit))
		if err != nil {
			continue
		}
		if active && strings.TrimSpace(out) == "active" || !active && strings.Contains(out, systemdUnit) {
			return scope
		}
	}
	return ""
}

func systemdKnownScope() string  { return systemdScope(false) }
func activeSystemdScope() string { return systemdScope(true) }

func detectManager(goos string) string {
	switch goos {
	case "linux":
		if haveExec("systemctl") && systemdKnownScope() != "" {
			return "systemd"
		}
	case "darwin":
		if haveExec("launchctl") && findLaunchdPlist() != "" {
			return "launchd"
		}
	}
	return ""
}

func launchdLoaded() bool { return runQuiet(exec.Command("launchctl", "list", launchdLabel)) == nil }

func findLaunchdPlist() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	for _, n := range launchdPlistNames {
		p := filepath.Join(home, "Library", "LaunchAgents", n)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

func pidOnPort(goos string, port int) (int, error) {
	var cmd *exec.Cmd
	if haveExec("lsof") {
		cmd = exec.Command("lsof", "-ti", "tcp:"+strconv.Itoa(port))
	} else {
		cmd = exec.Command("pgrep", "-f", "routre serve")
	}
	out, err := runCommand(cmd)
	if err != nil {
		return 0, nil
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return 0, nil
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, nil
	}
	return pid, nil
}

func listenPort(cfgPath string) int {
	st := config.NewStore(cfgPath)
	if err := st.Load(); err != nil {
		return defaultPort
	}
	_, p, err := net.SplitHostPort(st.Get().Listen)
	if err != nil {
		return defaultPort
	}
	port, err := strconv.Atoi(p)
	if err != nil || port <= 0 || port > 65535 {
		return defaultPort
	}
	return port
}
