package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/daemon"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/uds"
)

// TestCLIStartNewAndRestartProxiesThroughDaemonUDSBypassingSandbox verifies:
// 1. When daemon is online, `curia start --new -d` and `curia start --restart -d` proxy
//    through ~/.curia/daemon.sock so a sandboxed caller without /tmp/tmux-* access still
//    reliably respawns the real secretary tmux pane.
// 2. When daemon is offline, `curia start --new -d` falls back cleanly to direct local tmux.
func TestCLIStartNewAndRestartProxiesThroughDaemonUDSBypassingSandbox(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required")
	}

	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	sandboxBin := filepath.Join(root, "sandbox-bin")
	tmuxTmp, err := os.MkdirTemp("/tmp", "curia-start-sbox-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmp) })

	for _, dir := range []string{home, sandboxBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Build real curia CLI binary.
	curiaBin := filepath.Join(root, "curia")
	if out, err := exec.Command("go", "build", "-o", curiaBin, "../../cmd/curia").CombinedOutput(); err != nil {
		t.Fatalf("build curia: %v\n%s", err, string(out))
	}

	// Poisoned tmux in sandboxBin simulates sandbox blocking /tmp/tmux-*.
	fakeTmux := filepath.Join(sandboxBin, "tmux")
	if err := os.WriteFile(fakeTmux, []byte("#!/bin/sh\necho 'error connecting to /tmp/tmux-1000/default (Permission denied)' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Put a harmless fake `agy` binary in realBin so spawned secretary pane stays alive briefly or exits cleanly.
	realBin := filepath.Join(root, "real-bin")
	if err := os.MkdirAll(realBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realBin, "agy"), []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sock := fmt.Sprintf("cst-%d", os.Getpid())
	sess := "curia"
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sess)
	})

	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    sess,
		"tmux_socket":     sock,
		"dashboard":       false,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	var tmuxEnv []string
	for _, kv := range tmuxcc.IsolatedEnv(tmuxTmp) {
		if !strings.HasPrefix(kv, "PATH=") {
			tmuxEnv = append(tmuxEnv, kv)
		}
	}
	tmuxEnv = append(tmuxEnv, "PATH="+realBin+":"+os.Getenv("PATH"))
	runRealTmux := func(args ...string) string {
		t.Helper()
		full := append([]string{"-L", sock}, args...)
		cmd := exec.Command("tmux", full...)
		cmd.Env = tmuxEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v failed: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	// Seed real tmux session with an initial secretary pane running `sleep 60` plus a keepalive window
	// and remain-on-exit so the isolated test tmux server never exits on minimal CI runners.
	secPane := runRealTmux("new-session", "-d", "-s", sess, "-n", "secretary", "-P", "-F", "#{pane_id}", "sleep", "60")
	runRealTmux("set-option", "-g", "remain-on-exit", "on")
	runRealTmux("new-window", "-d", "-t", "="+sess+":", "-n", "keepalive", "sleep", "60")
	runRealTmux("set-option", "-p", "-t", secPane, "@curia-role", "secretary")

	// Start unsandboxed daemon (real PATH + TMUX_TMPDIR) with CuriaBin pointing to built curiaBin.
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("PATH", realBin+":"+os.Getenv("PATH"))
	d, err := daemon.New(daemon.Options{
		Home:                   home,
		Host:                   "127.0.0.1",
		Port:                   0,
		CuriaBin:               curiaBin,
		DisableFSWatch:         true,
		DisableLifecycle:       true,
		DisableWorkbench:       true,
		DisableRemoteMux:       true,
		DisableAgyQuotaRefresh: true,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	if err := d.Start(t.Context()); err != nil {
		t.Fatalf("daemon.Start: %v", err)
	}
	stoppedDaemon := false
	t.Cleanup(func() {
		if !stoppedDaemon {
			_ = d.Stop()
		}
	})

	runSandboxedCLI := func(args ...string) (string, string, int) {
		cmd := exec.Command(curiaBin, args...)
		cmd.Env = []string{
			"PATH=" + sandboxBin + ":/usr/bin:/bin",
			"HOME=" + root,
			"CURIA_HOME=" + home,
			"TMUX_TMPDIR=" + filepath.Join(root, "blocked-tmux"),
		}
		var stdout, stderr strings.Builder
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

	// 1. Daemon online: sandboxed `curia start --new -d` succeeds via UDS and respawns secretary pane with --new.
	out, errOut, code := runSandboxedCLI("start", "--new", "-d")
	if code != 0 || !strings.Contains(out, "secretary is in tmux session") {
		t.Fatalf("expected sandboxed start --new -d via UDS to succeed, got code=%d out=%q err=%q", code, out, errOut)
	}
	startCmdAfterNew := runRealTmux("display-message", "-p", "-t", secPane, "#{pane_start_command}")
	if !strings.Contains(startCmdAfterNew, "run") || !strings.Contains(startCmdAfterNew, "--new") || !strings.Contains(startCmdAfterNew, "--replace") {
		t.Fatalf("expected respawned pane_start_command to run `curia run --new --replace`, got %q", startCmdAfterNew)
	}

	// 2. Daemon online: sandboxed `curia start --restart -d` succeeds via UDS and respawns pane with --replace (no --new).
	out, errOut, code = runSandboxedCLI("start", "--restart", "-d")
	if code != 0 || !strings.Contains(out, "secretary is in tmux session") {
		t.Fatalf("expected sandboxed start --restart -d via UDS to succeed, got code=%d out=%q err=%q", code, out, errOut)
	}
	startCmdAfterRestart := runRealTmux("display-message", "-p", "-t", secPane, "#{pane_start_command}")
	if !strings.Contains(startCmdAfterRestart, "run") || !strings.Contains(startCmdAfterRestart, "--replace") || strings.Contains(startCmdAfterRestart, "--new") {
		t.Fatalf("expected respawned pane_start_command to run `curia run --replace` without --new, got %q", startCmdAfterRestart)
	}

	// 3. UDS safety guards: non-detach and --host daemon must be rejected.
	respNoDetach := d.UDS.DispatchUnary(uds.Request{
		V:      uds.ProtocolVersion,
		ID:     "no-detach",
		Method: "secretary.start",
		Params: map[string]any{"new": true, "detach": false},
	})
	if respNoDetach.Error == nil || !strings.Contains(respNoDetach.Error.Message, "--detach") {
		t.Fatalf("expected detach=false to be rejected, got %+v", respNoDetach)
	}
	respDaemonHost := d.UDS.DispatchUnary(uds.Request{
		V:      uds.ProtocolVersion,
		ID:     "daemon-host",
		Method: "secretary.start",
		Params: map[string]any{"new": true, "detach": true, "host": "daemon"},
	})
	if respDaemonHost.Error == nil || !strings.Contains(respDaemonHost.Error.Message, "--host daemon") {
		t.Fatalf("expected host=daemon to be rejected, got %+v", respDaemonHost)
	}

	// 4. Stop daemon: verify fallback to direct local tmux.
	_ = d.Stop()
	stoppedDaemon = true
	time.Sleep(50 * time.Millisecond)

	// 4a. Sandboxed CLI (poisoned tmux) falls back locally and fails with Permission denied.
	_, errOut, code = runSandboxedCLI("start", "--new", "-d")
	if code == 0 || !strings.Contains(errOut, "Permission denied") {
		t.Fatalf("expected offline sandboxed fallback to hit local tmux Permission denied, got code=%d err=%q", code, errOut)
	}

	// 4b. Unsandboxed CLI (real tmux) succeeds directly via tmux fallback!
	directCmd := exec.Command(curiaBin, "start", "--new", "-d")
	directCmd.Env = append(tmuxcc.IsolatedEnv(tmuxTmp),
		"CURIA_HOME="+home,
		"HOME="+root,
		"PATH="+realBin+":"+os.Getenv("PATH"),
	)
	if directOut, derr := directCmd.CombinedOutput(); derr != nil || !strings.Contains(string(directOut), "secretary is in tmux session") {
		t.Fatalf("expected offline direct tmux fallback to succeed, got err=%v out=%q", derr, string(directOut))
	}
	startCmdAfterFallback := runRealTmux("display-message", "-p", "-t", secPane, "#{pane_start_command}")
	if !strings.Contains(startCmdAfterFallback, "--new") {
		t.Fatalf("expected direct fallback to respawn pane with --new, got %q", startCmdAfterFallback)
	}
}
