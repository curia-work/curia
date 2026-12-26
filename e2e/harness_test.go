package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/daemon"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/tui"
)

var (
	buildOnce     sync.Once
	builtCuriaBin string
	builtSimBin   string
	buildBinDir   string
	buildErr      error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if buildBinDir != "" {
		_ = os.RemoveAll(buildBinDir)
	}
	os.Exit(code)
}

func ensureBuiltBinaries(t *testing.T) (curiaBin, simBin string) {
	t.Helper()
	buildOnce.Do(func() {
		if envCuria := strings.TrimSpace(os.Getenv("CURIA_BIN")); envCuria != "" {
			if st, err := os.Stat(envCuria); err == nil && !st.IsDir() {
				builtCuriaBin = envCuria
			}
		}
		if envSim := strings.TrimSpace(os.Getenv("CURIA_SIM_BIN")); envSim != "" {
			if st, err := os.Stat(envSim); err == nil && !st.IsDir() {
				builtSimBin = envSim
			}
		}
		if builtCuriaBin != "" && builtSimBin != "" {
			return
		}
		dir, err := os.MkdirTemp("", "curia-e2e-bins-*")
		if err != nil {
			buildErr = fmt.Errorf("mktemp for e2e binaries: %w", err)
			return
		}
		buildBinDir = dir

		if builtCuriaBin == "" {
			outBin := filepath.Join(dir, "curia")
			cmd := exec.Command("go", "build", "-o", outBin, "../cmd/curia")
			if out, err := cmd.CombinedOutput(); err != nil {
				buildErr = fmt.Errorf("build curia: %v\n%s", err, string(out))
				return
			}
			builtCuriaBin = outBin
		}
		if builtSimBin == "" {
			outBin := filepath.Join(dir, "curia-sim")
			cmd := exec.Command("go", "build", "-o", outBin, "../cmd/curia-sim")
			if out, err := cmd.CombinedOutput(); err != nil {
				buildErr = fmt.Errorf("build curia-sim: %v\n%s", err, string(out))
				return
			}
			builtSimBin = outBin
		}
	})
	if buildErr != nil {
		t.Fatalf("prepare E2E binaries: %v", buildErr)
	}
	return builtCuriaBin, builtSimBin
}

func requireTmux(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux binary is required for Layer-1 E2E tests")
	}
}

func e2eRandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// TestEnv provides a fully isolated Layer-1 blackbox E2E sandbox:
// - Isolated CURIA_HOME, HOME, CLAUDE_CONFIG_DIR, AGY_DATA_DIR, AGY_CONFIG_DIR, CODEX_HOME
// - Isolated TMUX_TMPDIR (strict subdir of t.TempDir()) + unique `-L <TmuxSocket>` + unset TMUX/TMUX_PANE
// - PATH prefixed with BinDir containing static `curia`, `curia-agy-statusline`, `curia-sim`,
//   and argv[0] symlinks `claude`, `codex`, `agy`, `agent`
// - Automatic t.Cleanup teardown that ONLY kills this test's isolated `-L` socket.
type TestEnv struct {
	T            *testing.T
	RootDir      string
	CuriaHome    string
	HomeDir      string
	TmuxTmpDir   string
	TmuxSocket   string
	TmuxSession  string
	ClaudeDir    string
	AgyDir       string
	AgyConfigDir string
	CodexDir     string
	WorkDir      string
	BinDir       string
	CuriaBin     string
	SimBin       string

	tmuxStarted bool
	projector   *tui.Projector
	daemons     []*DaemonHandle
	bridges     []*tmuxcc.Client
}

// DaemonHandle wraps an in-process Go Daemon attached to a TestEnv.
type DaemonHandle struct {
	Daemon  *daemon.Daemon
	BaseURL string
	Token   string
	Client  *http.Client
	cancel  context.CancelFunc
}

// NewTestEnv constructs an isolated blackbox E2E environment with automatic safe cleanup.
func NewTestEnv(t *testing.T) *TestEnv {
	t.Helper()
	curiaSrc, simSrc := ensureBuiltBinaries(t)

	root := t.TempDir()
	// Short isolated TMUX_TMPDIR well below the 108-byte AF_UNIX sun_path limit,
	// strictly separate from /tmp/tmux-<uid>/default.
	tmuxTmp, err := os.MkdirTemp("/tmp", "c-t-*")
	if err != nil {
		t.Fatalf("mktemp short TMUX_TMPDIR: %v", err)
	}
	env := &TestEnv{
		T:            t,
		RootDir:      root,
		CuriaHome:    filepath.Join(root, "curia-home"),
		HomeDir:      filepath.Join(root, "home"),
		TmuxTmpDir:   tmuxTmp,
		TmuxSocket:   fmt.Sprintf("ce-%d-%s", os.Getpid(), e2eRandHex(3)),
		TmuxSession:  "curia-e2e",
		ClaudeDir:    filepath.Join(root, "claude"),
		AgyDir:       filepath.Join(root, "agy"),
		AgyConfigDir: filepath.Join(root, "agy-config"),
		CodexDir:     filepath.Join(root, "codex"),
		WorkDir:      filepath.Join(root, "workspace"),
		BinDir:       filepath.Join(root, "bin"),
		projector:    tui.NewProjector(),
	}

	for _, d := range []string{
		env.CuriaHome, env.HomeDir, env.TmuxTmpDir,
		env.ClaudeDir, env.AgyDir, env.AgyConfigDir, env.CodexDir,
		env.WorkDir, env.BinDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Block python & python3 in PATH so EVERY Layer-1 E2E test proves 100% zero Python!
	pyBlocker := "#!/bin/sh\necho \"ERROR: python is forbidden in zero-Python E2E suite\" >&2\nexit 127\n"
	for _, pyName := range []string{"python", "python3"} {
		p := filepath.Join(env.BinDir, pyName)
		if err := os.WriteFile(p, []byte(pyBlocker), 0o755); err != nil {
			t.Fatalf("write %s blocker: %v", pyName, err)
		}
	}

	// Install curia, curia-agy-statusline, curia-sim, and agent symlinks into BinDir.
	env.CuriaBin = filepath.Join(env.BinDir, "curia")
	env.SimBin = filepath.Join(env.BinDir, "curia-sim")
	if err := os.Symlink(curiaSrc, env.CuriaBin); err != nil {
		t.Fatalf("symlink curia: %v", err)
	}
	if err := os.Symlink(curiaSrc, filepath.Join(env.BinDir, "curia-agy-statusline")); err != nil {
		t.Fatalf("symlink curia-agy-statusline: %v", err)
	}
	if err := os.Symlink(simSrc, env.SimBin); err != nil {
		t.Fatalf("symlink curia-sim: %v", err)
	}
	if _, err := simagent.InstallSymlinkShims(env.BinDir, env.SimBin); err != nil {
		t.Fatalf("InstallSymlinkShims: %v", err)
	}

	// Default config points at isolated tmux session & socket with agy secretary so `curia watch` works natively.
	env.WriteConfig(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    env.TmuxSession,
		"tmux_socket":     env.TmuxSocket,
	})

	t.Cleanup(env.Cleanup)
	return env
}

// Cleanup stops daemons/bridges and kills ONLY this test's isolated tmux socket.
func (e *TestEnv) Cleanup() {
	for _, dh := range e.daemons {
		if dh != nil {
			_ = dh.Daemon.Stop()
			if dh.cancel != nil {
				dh.cancel()
			}
		}
	}
	e.daemons = nil

	for _, br := range e.bridges {
		if br != nil {
			_ = br.Close()
		}
	}
	e.bridges = nil

	// Strictly kill ONLY our own isolated TMUX_TMPDIR + -L socket server; never touch host default socket!
	if e.TmuxTmpDir != "" && e.TmuxSocket != "" && e.TmuxSocket != "default" {
		_ = tmuxcc.KillIsolatedServer(e.TmuxTmpDir, e.TmuxSocket, e.TmuxSession)
		_ = os.RemoveAll(e.TmuxTmpDir)
	}
}

// Env returns a scrubbed environment bound strictly to this TestEnv sandbox.
func (e *TestEnv) Env(extra map[string]string) []string {
	overrides := map[string]string{
		"PATH":              e.BinDir + ":" + os.Getenv("PATH"),
		"HOME":              e.HomeDir,
		"CURIA_HOME":        e.CuriaHome,
		"TMUX_TMPDIR":       e.TmuxTmpDir,
		"CLAUDE_CONFIG_DIR": e.ClaudeDir,
		"AGY_DATA_DIR":      e.AgyDir,
		"AGY_CONFIG_DIR":    e.AgyConfigDir,
		"CODEX_HOME":        e.CodexDir,
		"NO_COLOR":          "1",
		"TERM":              "xterm-256color",
	}
	for k, v := range extra {
		overrides[k] = v
	}
	return simagent.SanitizeEnv(os.Environ(), overrides)
}

// WriteConfig writes `$CURIA_HOME/config.json`.
func (e *TestEnv) WriteConfig(cfg map[string]any) {
	e.T.Helper()
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		e.T.Fatalf("marshal config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(e.CuriaHome, "config.json"), append(b, '\n'), 0o644); err != nil {
		e.T.Fatalf("write config.json: %v", err)
	}
}

// RegisterWorker adds or updates a worker entry in `$CURIA_HOME/registry.json`.
func (e *TestEnv) RegisterWorker(name string, meta map[string]any) {
	e.T.Helper()
	st := registry.New(e.CuriaHome)
	if err := st.Update(func(r *registry.Registry) error {
		w := registry.Worker{}
		for k, v := range meta {
			w[k] = v
		}
		if _, ok := w["name"]; !ok {
			w["name"] = name
		}
		if _, ok := w["dir"]; !ok {
			w["dir"] = e.WorkDir
		}
		if _, ok := w["tmux_socket"]; !ok {
			w["tmux_socket"] = e.TmuxSocket
		}
		r.Workers[name] = w
		return nil
	}); err != nil {
		e.T.Fatalf("register worker %s: %v", name, err)
	}
}

// ReadRegistry reads `$CURIA_HOME/registry.json`.
func (e *TestEnv) ReadRegistry() *registry.Registry {
	e.T.Helper()
	reg, err := registry.New(e.CuriaHome).Read()
	if err != nil {
		e.T.Fatalf("read registry: %v", err)
	}
	return reg
}

// WriteScenarioFile writes a JSON ScenarioScript inside `$CURIA_HOME/sim-scenarios/<name>.json`
// and returns its absolute path.
func (e *TestEnv) WriteScenarioFile(name string, sc simagent.ScenarioScript) string {
	e.T.Helper()
	dir := filepath.Join(e.CuriaHome, "sim-scenarios")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.T.Fatalf("mkdir sim-scenarios: %v", err)
	}
	b, err := json.MarshalIndent(sc, "", "  ")
	if err != nil {
		e.T.Fatalf("marshal scenario: %v", err)
	}
	p := filepath.Join(dir, name+".json")
	if err := os.WriteFile(p, append(b, '\n'), 0o644); err != nil {
		e.T.Fatalf("write scenario %s: %v", p, err)
	}
	return p
}

// EnableAgyAuth writes stub login markers so `AgyAgent.Available` succeeds in sandbox.
func (e *TestEnv) EnableAgyAuth() {
	e.T.Helper()
	if err := os.WriteFile(filepath.Join(e.AgyDir, "antigravity-oauth-token"), []byte("sim-oauth-token\n"), 0o600); err != nil {
		e.T.Fatalf("write agy auth marker: %v", err)
	}
}

// EnableCodexAuth writes stub login markers so `CodexAgent.Available` succeeds in sandbox.
func (e *TestEnv) EnableCodexAuth() {
	e.T.Helper()
	if err := os.WriteFile(filepath.Join(e.CodexDir, "auth.json"), []byte(`{"token":"sim-codex-token"}`+"\n"), 0o600); err != nil {
		e.T.Fatalf("write codex auth marker: %v", err)
	}
}

// RunCuriaExpectOK executes `curia` and fails the test if exit code != 0.
func (e *TestEnv) RunCuriaExpectOK(stdin string, extraEnv map[string]string, args ...string) string {
	e.T.Helper()
	stdout, stderr, code := e.RunCuria(stdin, extraEnv, args...)
	if code != 0 {
		e.T.Fatalf("curia %v failed (code=%d)\nstdout:\n%s\nstderr:\n%s", args, code, stdout, stderr)
	}
	return stdout
}

// StartDaemonProcess launches the real compiled `curia daemon run --port 0` subprocess
// (with embedded Workbench + UDS + fsnotify) and waits until /api/health is 200 OK.
func (e *TestEnv) StartDaemonProcess(extraArgs ...string) (baseURL, token string, stop func()) {
	e.T.Helper()
	args := append([]string{"daemon", "run", "--home", e.CuriaHome, "--host", "127.0.0.1", "--port", "0"}, extraArgs...)
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, e.CuriaBin, args...)
	cmd.Dir = e.WorkDir
	cmd.Env = e.Env(nil)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		cancel()
		e.T.Fatalf("start curia daemon subprocess: %v", err)
	}

	var stopOnce sync.Once
	stopFn := func() {
		stopOnce.Do(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Signal(os.Interrupt)
			}
			done := make(chan struct{})
			go func() {
				_ = cmd.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				cancel()
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-done
			}
			cancel()
		})
	}
	e.T.Cleanup(stopFn)

	var info *daemon.DaemonInfo
	e.WaitUntil(6*time.Second, "curia daemon subprocess ready", func() bool {
		di, err := daemon.ReadDaemonInfo(e.CuriaHome)
		if err != nil || di == nil || di.URL == "" {
			return false
		}
		resp, err := http.Get(di.URL + "/api/health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			info = di
			return true
		}
		return false
	})

	tok := daemon.ReadDaemonToken(e.CuriaHome)
	if tok == "" {
		e.T.Fatalf("curia daemon started at %s without daemon.token (stdout=%q stderr=%q)", info.URL, outBuf.String(), errBuf.String())
	}
	return info.URL, tok, stopFn
}

// RunCuria executes the compiled static `curia` binary inside the isolated sandbox.
func (e *TestEnv) RunCuria(stdin string, extraEnv map[string]string, args ...string) (string, string, int) {
	e.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.CuriaBin, args...)
	cmd.Dir = e.WorkDir
	cmd.Env = e.Env(extraEnv)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = 1
		}
	}
	return stdout.String(), stderr.String(), code
}

// StartCuria launches `curia` asynchronously (e.g. for `curia watch --once`) and returns a wait handle.
func (e *TestEnv) StartCuria(extraEnv map[string]string, args ...string) (wait func() (stdout, stderr string, exitCode int), kill func()) {
	e.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	cmd := exec.CommandContext(ctx, e.CuriaBin, args...)
	cmd.Dir = e.WorkDir
	cmd.Env = e.Env(extraEnv)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		e.T.Fatalf("start curia %v: %v", args, err)
	}
	e.T.Cleanup(func() {
		cancel()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	waitFn := func() (string, string, int) {
		defer cancel()
		err := cmd.Wait()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = 1
			}
		}
		return stdout.String(), stderr.String(), code
	}
	killFn := func() {
		cancel()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	return waitFn, killFn
}

// TmuxRun executes an isolated `tmux -L <TmuxSocket>` command under `TMUX_TMPDIR`.
func (e *TestEnv) TmuxRun(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	full := append([]string{"-L", e.TmuxSocket}, args...)
	cmd := exec.CommandContext(ctx, "tmux", full...)
	cmd.Env = e.Env(nil)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// TmuxLaunch launches a command (e.g., `claude`, `agy`, `codex`, `agent`) in a dedicated window
// inside the isolated tmux server and returns (windowID, paneID).
func (e *TestEnv) TmuxLaunch(winName string, cmdArgv []string, extraEnv map[string]string) (string, string) {
	e.T.Helper()
	requireTmux(e.T)

	envPrefix := []string{
		"env",
		"-u", "TMUX",
		"-u", "TMUX_PANE",
		"PATH=" + e.BinDir + ":" + os.Getenv("PATH"),
		"HOME=" + e.HomeDir,
		"CURIA_HOME=" + e.CuriaHome,
		"TMUX_TMPDIR=" + e.TmuxTmpDir,
		"CLAUDE_CONFIG_DIR=" + e.ClaudeDir,
		"AGY_DATA_DIR=" + e.AgyDir,
		"AGY_CONFIG_DIR=" + e.AgyConfigDir,
		"CODEX_HOME=" + e.CodexDir,
		"TERM=xterm-256color",
	}
	for k, v := range extraEnv {
		envPrefix = append(envPrefix, k+"="+v)
	}
	full := append(envPrefix, cmdArgv...)
	quoted := make([]string, len(full))
	for i, a := range full {
		quoted[i] = shellQuoteArg(a)
	}
	shellCmd := strings.Join(quoted, " ")

	var out string
	var err error
	if !e.tmuxStarted {
		if _, hasErr := e.TmuxRun("has-session", "-t", "="+e.TmuxSession); hasErr == nil {
			e.tmuxStarted = true
		}
	}
	if !e.tmuxStarted {
		out, err = e.TmuxRun(
			"new-session", "-d",
			"-s", e.TmuxSession,
			"-n", winName,
			"-x", "120",
			"-y", "40",
			"-P", "-F", "#{window_id} #{pane_id}",
			shellCmd,
		)
		if err != nil {
			e.T.Fatalf("tmux new-session for %s failed: %v\n%s", winName, err, out)
		}
		e.tmuxStarted = true
	} else {
		out, err = e.TmuxRun(
			"new-window", "-d",
			"-t", "="+e.TmuxSession+":",
			"-n", winName,
			"-P", "-F", "#{window_id} #{pane_id}",
			shellCmd,
		)
		if err != nil {
			e.T.Fatalf("tmux new-window for %s failed: %v\n%s", winName, err, out)
		}
	}
	parts := strings.Fields(strings.TrimSpace(out))
	if len(parts) < 2 {
		e.T.Fatalf("unexpected tmux window/pane output for %s: %q", winName, out)
	}
	return parts[0], parts[1]
}

// TmuxCapturePane captures a pane's contents from the isolated tmux server.
func (e *TestEnv) TmuxCapturePane(target string, keepANSI bool) string {
	args := []string{"capture-pane", "-p", "-J"}
	if keepANSI {
		args = append(args, "-e")
	}
	args = append(args, "-t", target)
	out, err := e.TmuxRun(args...)
	if err != nil {
		return ""
	}
	return out
}

// TmuxSendKeys sends keys to target pane on the isolated tmux server.
func (e *TestEnv) TmuxSendKeys(target string, keys ...string) {
	e.T.Helper()
	args := append([]string{"send-keys", "-t", target}, keys...)
	if out, err := e.TmuxRun(args...); err != nil {
		e.T.Fatalf("tmux send-keys %v to %s failed: %v\n%s", keys, target, err, out)
	}
}

// ConnectTmuxBridge opens a Go `tmuxcc.Client` connected to this TestEnv's isolated tmux server.
func (e *TestEnv) ConnectTmuxBridge() *tmuxcc.Client {
	e.T.Helper()
	requireTmux(e.T)
	br, err := tmuxcc.StartLocal(tmuxcc.LocalOptions{
		Session:         e.TmuxSession,
		SocketName:      e.TmuxSocket,
		TmuxTmpDir:      e.TmuxTmpDir,
		CreateIfMissing: !e.tmuxStarted,
	})
	if err != nil {
		e.T.Fatalf("tmuxcc.StartLocal: %v", err)
	}
	e.tmuxStarted = true
	e.bridges = append(e.bridges, br)
	return br
}

// StartDaemon starts a native Go Daemon bound to 127.0.0.1:0 with isolated UDS control socket
// and optional tmux -CC bridge attached.
func (e *TestEnv) StartDaemon(withTmuxBridge bool) *DaemonHandle {
	e.T.Helper()
	var br *tmuxcc.Client
	if withTmuxBridge {
		br = e.ConnectTmuxBridge()
	}

	// Ensure TranscriptStreamer & sim launcher inside the in-process daemon use our isolated dirs & binaries.
	origClaude := os.Getenv("CLAUDE_CONFIG_DIR")
	origAgy := os.Getenv("AGY_DATA_DIR")
	origCodex := os.Getenv("CODEX_HOME")
	origTmuxTmp := os.Getenv("TMUX_TMPDIR")
	origSimBin := os.Getenv("CURIA_SIM_BIN")
	origCuriaBin := os.Getenv("CURIA_BIN")
	_ = os.Setenv("CLAUDE_CONFIG_DIR", e.ClaudeDir)
	_ = os.Setenv("AGY_DATA_DIR", e.AgyDir)
	_ = os.Setenv("CODEX_HOME", e.CodexDir)
	_ = os.Setenv("TMUX_TMPDIR", e.TmuxTmpDir)
	_ = os.Setenv("CURIA_SIM_BIN", e.SimBin)
	_ = os.Setenv("CURIA_BIN", e.CuriaBin)
	e.T.Cleanup(func() {
		_ = os.Setenv("CLAUDE_CONFIG_DIR", origClaude)
		_ = os.Setenv("AGY_DATA_DIR", origAgy)
		_ = os.Setenv("CODEX_HOME", origCodex)
		_ = os.Setenv("TMUX_TMPDIR", origTmuxTmp)
		_ = os.Setenv("CURIA_SIM_BIN", origSimBin)
		_ = os.Setenv("CURIA_BIN", origCuriaBin)
	})

	d, err := daemon.New(daemon.Options{
		Home:             e.CuriaHome,
		Host:             "127.0.0.1",
		Port:             0,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableWorkbench: true,
		TmuxBridge:       br,
	})
	if err != nil {
		e.T.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := d.Start(ctx); err != nil {
		cancel()
		e.T.Fatalf("daemon.Start: %v", err)
	}
	dh := &DaemonHandle{
		Daemon:  d,
		BaseURL: d.URL(),
		Token:   d.Token,
		Client:  &http.Client{Timeout: 8 * time.Second},
		cancel:  cancel,
	}
	e.daemons = append(e.daemons, dh)
	return dh
}

// DoJSON performs an authenticated HTTP JSON request against the DaemonHandle.
func (dh *DaemonHandle) DoJSON(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, dh.BaseURL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+dh.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := dh.Client.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s failed: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out
}

// NewTranscriptStreamer returns a Streamer wired to this TestEnv's isolated directories.
func (e *TestEnv) NewTranscriptStreamer() *transcript.Streamer {
	return transcript.NewStreamer(transcript.StreamerOptions{
		StateDir:  e.CuriaHome,
		ClaudeDir: e.ClaudeDir,
		AgyDir:    e.AgyDir,
		CodexDir:  e.CodexDir,
	})
}

// WaitUntil polls fn until it returns true or timeout expires.
func (e *TestEnv) WaitUntil(timeout time.Duration, desc string, fn func() bool) {
	e.T.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	e.T.Fatalf("timed out after %s waiting for %s", timeout, desc)
}

// WaitForTUIStatus polls capture-pane + internal/tui.Projector until status matches one of wanted.
func (e *TestEnv) WaitForTUIStatus(target, engine string, timeout time.Duration, wanted ...string) tui.State {
	e.T.Helper()
	wantSet := map[string]bool{}
	for _, w := range wanted {
		wantSet[w] = true
	}
	deadline := time.Now().Add(timeout)
	var lastState tui.State
	var lastScreen string
	for time.Now().Before(deadline) {
		lastScreen = e.TmuxCapturePane(target, true)
		lastState = e.projector.Project(lastScreen, engine)
		if wantSet[lastState.Status] {
			return lastState
		}
		time.Sleep(40 * time.Millisecond)
	}
	e.T.Fatalf("timed out after %s waiting for %s (%s) status in %v; last=%+v\nscreen:\n%s",
		timeout, target, engine, wanted, lastState, lastScreen)
	return lastState
}
