package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/daemon"
	"github.com/curia-work/curia/internal/tuiui"
	"golang.org/x/sys/unix"
)

const daemonUsageText = `usage: curia daemon {start|stop|status|run|restart} [options]

Manage the unified Go Curia Daemon (HTTP/WS v1, embedded UDS, fsnotify, PTY host,
embedded lifecycle scheduler, Phase 2A engines, and embedded Workbench Web/PWA UI).

Options:
  --host HOST         bind host (loopback only, default 127.0.0.1)
  --port PORT         bind port (default 17830; 0 for ephemeral free port)
  --home DIR          override CURIA_HOME state directory
  --sock PATH         override UDS control socket path
  --dist-dir DIR      serve Workbench UI assets from DIR instead of go:embed bundle
  --foreground        run daemon in foreground (equivalent to 'run')
  --no-uds            disable embedded UDS control server
  --tmux-cc           attach persistent local tmux -CC control stream on startup
  --json              print machine-readable JSON output
  -h, --help          show this help message and exit
`

// runDaemon implements `curia daemon {start|stop|status|run|restart}` backed by the unified Go Daemon.
func runDaemon(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Print(daemonUsageText)
		return 0
	}
	for _, a := range args {
		switch a {
		case "--python", "--legacy-python":
			fmt.Fprintln(os.Stderr, "curia daemon: legacy Python daemon has been removed; use the native Go daemon")
			return 2
		case "--direct":
			fmt.Fprintln(os.Stderr, "curia daemon: --direct (Path B Direct Secretary) has been retired; use the native Go daemon")
			return 2
		}
	}
	return runGoDaemonWithLabel("daemon", args)
}

// runGoDaemon implements `curia go-daemon {start|stop|status|run|restart}` (always Go).
func runGoDaemon(args []string) int {
	return runGoDaemonWithLabel("go-daemon", args)
}

func runGoDaemonWithLabel(cmdName string, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, daemonUsageText)
		return 1
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Print(daemonUsageText)
		return 0
	}
	sub := args[0]
	rest := args[1:]

	home := config.DefaultHome()
	host := ""
	port := -1
	sock := ""
	distDir := ""
	noUDS := false
	tmuxCC := false
	foreground := false
	jsonOut := false

	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "-h", "--help":
			fmt.Print(daemonUsageText)
			return 0
		case "--home":
			if i+1 >= len(rest) {
				fmt.Fprintln(os.Stderr, "--home requires a directory")
				return 1
			}
			i++
			home = rest[i]
		case "--host":
			if i+1 >= len(rest) {
				fmt.Fprintln(os.Stderr, "--host requires a value")
				return 1
			}
			i++
			host = rest[i]
		case "--port":
			if i+1 >= len(rest) {
				fmt.Fprintln(os.Stderr, "--port requires an integer")
				return 1
			}
			i++
			p, err := strconv.Atoi(rest[i])
			if err != nil || p < 0 || p > 65535 {
				fmt.Fprintf(os.Stderr, "invalid --port: %q\n", rest[i])
				return 1
			}
			port = p
		case "--sock":
			if i+1 >= len(rest) {
				fmt.Fprintln(os.Stderr, "--sock requires a path")
				return 1
			}
			i++
			sock = rest[i]
		case "--dist-dir":
			if i+1 >= len(rest) {
				fmt.Fprintln(os.Stderr, "--dist-dir requires a directory")
				return 1
			}
			i++
			distDir = rest[i]
		case "--foreground", "-f":
			foreground = true
		case "--no-uds":
			noUDS = true
		case "--tmux-cc":
			tmuxCC = true
		case "--json":
			jsonOut = true
		default:
			fmt.Fprintf(os.Stderr, "unknown flag: %s\n", rest[i])
			return 1
		}
	}

	if sub == "start" && foreground {
		sub = "run"
	}

	switch sub {
	case "run":
		d, err := daemon.New(daemon.Options{
			Home:         home,
			Host:         host,
			Port:         port,
			ControlSock:  sock,
			DisableUDS:   noUDS,
			EnableTmuxCC: tmuxCC,
			UIDistDir:    distDir,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s init error: %v\n", cmdName, err)
			return 1
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		defer signal.Stop(sigCh)
		if err := d.Start(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "%s start error: %v\n", cmdName, err)
			return 1
		}
		if jsonOut {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
				"ok":           true,
				"runtime":      "go",
				"pid":          os.Getpid(),
				"url":          d.URL(),
				"workbench":    d.URL() + "/",
				"control_sock": d.ControlSock(),
			})
		} else {
			fmt.Fprintf(os.Stdout, "curia %s listening on %s (pid=%d, uds=%s, runtime=go)\n", cmdName, d.URL(), os.Getpid(), d.ControlSock())
		}
		sig := <-sigCh
		logDaemonSignalExit(home, cmdName, sig)
		cancel()
		_ = d.Stop()
		return 0

	case "start":
		return startGoDaemonDetached(cmdName, home, host, port, sock, distDir, noUDS, tmuxCC, jsonOut)

	case "stop":
		return stopGoDaemon(cmdName, home, jsonOut, false)

	case "restart":
		_ = stopGoDaemon(cmdName, home, false, jsonOut)
		return startGoDaemonDetached(cmdName, home, host, port, sock, distDir, noUDS, tmuxCC, jsonOut)

	case "status":
		info, err := daemon.ReadDaemonInfo(home)
		if err != nil {
			if jsonOut {
				_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"running": false, "home": home})
			} else {
				fmt.Printf("curia %s: not running\n", cmdName)
			}
			return 1
		}
		healthy := checkDaemonHealth(info.URL)
		rt := info.Runtime
		if rt == "" {
			rt = "unknown"
		}
		if jsonOut {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
				"running":      true,
				"healthy":      healthy,
				"pid":          info.PID,
				"host":         info.Host,
				"port":         info.Port,
				"url":          info.URL,
				"workbench":    info.URL + "/",
				"control_sock": info.ControlSock,
				"started_at":   info.StartedAt,
				"version":      info.Version,
				"runtime":      rt,
			})
		} else {
			fmt.Printf("curia %s: running (pid=%d, url=%s, healthy=%v, runtime=%s, uds=%s)\n", cmdName, info.PID, info.URL, healthy, rt, info.ControlSock)
		}
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown %s subcommand %q (expected start|stop|status|run|restart)\n", cmdName, sub)
		return 1
	}
}

var daemonStrippedEnvExact = map[string]bool{
	"CURIA_HOME":                       true, // re-injected explicitly with resolved home
	"CURIA_WORKER":                     true,
	"CURIA_TASK_ID":                    true,
	"CURIA_SUBAGENT":                   true,
	"CURIA_BRIDGE_SOCK":                true,
	"CURIA_BRIDGE_TOKEN":               true,
	"CURIA_RC":                         true,
	"CURIA_MODEL":                      true,
	"CURIA_SECRETARY":                  true,
	"CURIA_SECRETARY_AGENT":            true,
	"AGENTSEC_WORKER":                  true,
	"AGENTSEC_TASK_ID":                 true,
	"AGENTSEC_SUBAGENT":                true,
	"AGENTSEC_BRIDGE_SOCK":             true,
	"AGENTSEC_BRIDGE_TOKEN":            true,
	"CLAUDE_CODE_SESSION_ID":           true,
	"ANTIGRAVITY_CONVERSATION_ID":      true,
	"ANTIGRAVITY_ROOT_CONVERSATION_ID": true,
}

var daemonStrippedEnvPrefixes = []string{
	"CURIA_WORKER_",
	"AGENTSEC_WORKER_",
}

// sanitizeDaemonEnv strips worker-scoped and session-scoped environment variables
// before spawning `curia daemon run`, ensuring that a daemon started or restarted
// from inside a worker shell is never misclassified by `archive`/`close`/`leftovers`
// as a leftover process of that worker.
func sanitizeDaemonEnv(environ []string, home string) []string {
	out := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if daemonStrippedEnvExact[k] {
			continue
		}
		skip := false
		for _, pfx := range daemonStrippedEnvPrefixes {
			if strings.HasPrefix(k, pfx) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		out = append(out, kv)
	}
	if strings.TrimSpace(home) != "" {
		out = append(out, "CURIA_HOME="+home)
	}
	return out
}

func startGoDaemonDetached(cmdName, home, host string, port int, sock, distDir string, noUDS, tmuxCC, jsonOut bool) int {
	if err := os.MkdirAll(home, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir %s: %v\n", home, err)
		return 1
	}
	lockPath := filepath.Join(home, ".daemon-start.lock")
	if fd, lerr := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600); lerr == nil {
		_ = unix.Flock(fd, unix.LOCK_EX)
		defer func() {
			_ = unix.Flock(fd, unix.LOCK_UN)
			_ = syscall.Close(fd)
		}()
	}
	if info, err := daemon.ReadDaemonInfo(home); err == nil {
		if checkDaemonHealth(info.URL) {
			if jsonOut {
				_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": true, "already_running": true, "info": info})
			} else {
				fmt.Printf("curia %s already running on %s (pid=%d)\n", cmdName, info.URL, info.PID)
			}
			return 0
		}
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve executable: %v\n", err)
		return 1
	}
	childArgs := []string{cmdName, "run", "--home", home}
	if host != "" {
		childArgs = append(childArgs, "--host", host)
	}
	if port >= 0 {
		childArgs = append(childArgs, "--port", strconv.Itoa(port))
	}
	if sock != "" {
		childArgs = append(childArgs, "--sock", sock)
	}
	if distDir != "" {
		childArgs = append(childArgs, "--dist-dir", distDir)
	}
	if noUDS {
		childArgs = append(childArgs, "--no-uds")
	}
	if tmuxCC {
		childArgs = append(childArgs, "--tmux-cc")
	}

	logPath := filepath.Join(home, "daemon.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open %s: %v\n", logPath, err)
		return 1
	}
	cmd := exec.Command(exe, childArgs...)
	cmd.Dir = home
	cmd.Env = sanitizeDaemonEnv(os.Environ(), home)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		fmt.Fprintf(os.Stderr, "spawn %s: %v\n", cmdName, err)
		return 1
	}
	_ = logFile.Close()

	// Wait up to 5s for daemon.json + /api/health
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := daemon.ReadDaemonInfo(home); err == nil && info.PID > 0 && checkDaemonHealth(info.URL) {
			if info.PID == cmd.Process.Pid || !daemon.PIDAlive(cmd.Process.Pid) {
				if jsonOut {
					_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": true, "info": info})
				} else {
					fmt.Printf("started curia %s on %s (pid=%d, uds=%s, runtime=go)\n", cmdName, info.URL, info.PID, info.ControlSock)
				}
				return 0
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "timed out waiting for curia %s (check %s)\n", cmdName, logPath)
	return 1
}

func stopGoDaemon(cmdName, home string, jsonOut, quiet bool) int {
	info, err := daemon.ReadDaemonInfo(home)
	if err != nil {
		if !quiet {
			if jsonOut {
				_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": true, "stopped": false, "running": false})
			} else {
				fmt.Printf("curia %s is not running\n", cmdName)
			}
		}
		return 0
	}
	_ = syscall.Kill(info.PID, syscall.SIGTERM)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !daemon.PIDAlive(info.PID) {
			_ = os.Remove(filepath.Join(home, "daemon.json"))
			if !quiet {
				if jsonOut {
					_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": true, "stopped": true, "pid": info.PID})
				} else {
					fmt.Printf("stopped curia %s (pid=%d)\n", cmdName, info.PID)
				}
			}
			return 0
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(info.PID, syscall.SIGKILL)
	_ = os.Remove(filepath.Join(home, "daemon.json"))
	if !quiet {
		if jsonOut {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": true, "stopped": true, "killed": true, "pid": info.PID})
		} else {
			fmt.Printf("killed curia %s (pid=%d)\n", cmdName, info.PID)
		}
	}
	return 0
}

func formatSignalName(sig os.Signal) string {
	switch sig {
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGHUP:
		return "SIGHUP"
	default:
		if sig == nil {
			return "UNKNOWN"
		}
		return sig.String()
	}
}

func logDaemonSignalExit(home, cmdName string, sig os.Signal) {
	sigName := formatSignalName(sig)
	line := fmt.Sprintf("%s curia %s exiting on signal %s (pid=%d)\n",
		time.Now().UTC().Format(time.RFC3339), cmdName, sigName, os.Getpid())
	logPath := filepath.Join(home, "daemon.log")
	if err := os.MkdirAll(home, 0o700); err == nil {
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.WriteString(line)
			logStat, lErr := f.Stat()
			_ = f.Close()
			if errStat, eErr := os.Stderr.Stat(); eErr == nil && lErr == nil && os.SameFile(errStat, logStat) {
				return
			}
		}
	}
	fmt.Fprint(os.Stderr, line)
}

func checkDaemonHealth(baseURL string) bool {
	cli := &http.Client{Timeout: 1 * time.Second}
	resp, err := cli.Get(strings.TrimRight(baseURL, "/") + "/api/health")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// runTUIDashboard implements `curia tui-dashboard` (pure-push thin TUI).
func runTUIDashboard(args []string) int {
	opts, err := parseTUIArgs(args, false)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := tuiui.RunDashboard(ctx, opts); err != nil {
		fmt.Fprintf(os.Stderr, "tui-dashboard: %v\n", err)
		return 1
	}
	return 0
}

// runTUISidebar implements `curia tui-sidebar [WORKER]` (pure-push thin TUI).
func runTUISidebar(args []string) int {
	opts, err := parseTUIArgs(args, true)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := tuiui.RunSidebar(ctx, opts); err != nil {
		fmt.Fprintf(os.Stderr, "tui-sidebar: %v\n", err)
		return 1
	}
	return 0
}

func parseTUIArgs(args []string, allowWorker bool) (tuiui.ClientOptions, error) {
	opts := tuiui.ClientOptions{
		Home:    config.DefaultHome(),
		NoColor: os.Getenv("NO_COLOR") != "",
		Out:     os.Stdout,
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--home":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("--home requires a path")
			}
			i++
			opts.Home = args[i]
		case "--url":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("--url requires a value")
			}
			i++
			opts.URL = args[i]
		case "--token":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("--token requires a value")
			}
			i++
			opts.Token = args[i]
		case "--width":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("--width requires an integer")
			}
			i++
			w, err := strconv.Atoi(args[i])
			if err != nil {
				return opts, fmt.Errorf("invalid --width: %q", args[i])
			}
			opts.Width = w
		case "--no-color":
			opts.NoColor = true
		case "--once":
			opts.Once = true
		default:
			if allowWorker && !strings.HasPrefix(args[i], "-") && opts.Worker == "" {
				opts.Worker = args[i]
			} else {
				return opts, fmt.Errorf("unknown argument: %s", args[i])
			}
		}
	}
	return opts, nil
}
