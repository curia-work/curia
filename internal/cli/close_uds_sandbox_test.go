package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/daemon"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/worker"
)

// TestCLICloseProxiesThroughDaemonUDSBypassingCallerSandbox proves that when the CLI
// process itself cannot execute local tmux (simulating a sandbox blocking /tmp/tmux-1000),
// `curia close` routes through ~/.curia/daemon.sock so the unsandboxed daemon kills the
// real tmux window cleanly and exits 0.
func TestCLICloseProxiesThroughDaemonUDSBypassingCallerSandbox(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required")
	}

	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	workDir := filepath.Join(root, "work")
	sandboxBin := filepath.Join(root, "sandbox-bin")
	tmuxTmp, err := os.MkdirTemp("/tmp", "curia-sbox-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmp) })

	for _, dir := range []string{home, workDir, sandboxBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Build real curia CLI binary for isolated subprocess execution.
	curiaBin := filepath.Join(root, "curia")
	if out, err := exec.Command("go", "build", "-o", curiaBin, "../../cmd/curia").CombinedOutput(); err != nil {
		t.Fatalf("build curia: %v\n%s", err, string(out))
	}

	// Put a poisoned fake tmux in sandboxBin that always fails with Permission denied.
	fakeTmux := filepath.Join(sandboxBin, "tmux")
	if err := os.WriteFile(fakeTmux, []byte("#!/bin/sh\necho 'error connecting to /tmp/tmux-1000/default (Permission denied)' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sock := fmt.Sprintf("csb-%d", os.Getpid())
	sess := "curia"
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sess)
	})

	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    sess,
		"tmux_socket":     sock,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	runRealTmux := func(args ...string) string {
		t.Helper()
		full := append([]string{"-L", sock}, args...)
		cmd := exec.Command("tmux", full...)
		cmd.Env = tmuxcc.IsolatedEnv(tmuxTmp)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v failed: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	// Create secretary (%0) + two real worker windows.
	secOut := runRealTmux("new-session", "-d", "-s", sess, "-n", "secretary", "-P", "-F", "#{window_id} #{pane_id}", "sleep", "60")
	secFields := strings.Fields(secOut)
	secWin, secPane := secFields[0], secFields[1]
	runRealTmux("set-option", "-p", "-t", secPane, "@curia-role", "secretary")
	w1Win := runRealTmux("new-window", "-d", "-t", "="+sess+":", "-n", "w-via-daemon", "-P", "-F", "#{window_id}", "sleep", "60")
	w2Win := runRealTmux("new-window", "-d", "-t", "="+sess+":", "-n", "w-no-daemon", "-P", "-F", "#{window_id}", "sleep", "60")

	// Start unsandboxed daemon (real PATH + TMUX_TMPDIR) listening on <home>/daemon.sock.
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	d, err := daemon.New(daemon.Options{
		Home:                   home,
		Host:                   "127.0.0.1",
		Port:                   0,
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

	_ = d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["w-via-daemon"] = registry.Worker{
			"name":         "w-via-daemon",
			"agent":        "codex",
			"model":        "gpt-5.4",
			"dir":          workDir,
			"status":       "DONE",
			"window":       w1Win,
			"tmux_socket":  sock,
			"tmux_session": sess,
		}
		r.Workers["w-no-daemon"] = registry.Worker{
			"name":         "w-no-daemon",
			"agent":        "codex",
			"model":        "gpt-5.4",
			"dir":          workDir,
			"status":       "DONE",
			"window":       w2Win,
			"tmux_socket":  sock,
			"tmux_session": sess,
		}
		return nil
	})

	runSandboxedCLI := func(args ...string) (string, string, int) {
		cmd := exec.Command(curiaBin, args...)
		// Sandboxed CLI sees ONLY sandboxBin in PATH (poisoned tmux returning Permission denied)
		// and a bogus TMUX_TMPDIR, yet CAN connect to <home>/daemon.sock!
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

	// 1. With daemon running: sandboxed CLI `curia close w-via-daemon` succeeds via UDS and kills real window!
	out, errOut, code := runSandboxedCLI("close", "w-via-daemon")
	if code != 0 || !strings.Contains(out, "closed w-via-daemon") {
		t.Fatalf("expected sandboxed close via daemon UDS to succeed, got code=%d out=%q err=%q", code, out, errOut)
	}
	tr := &worker.TmuxRunner{Socket: sock, Session: sess, TmpDir: tmuxTmp}
	alive := tr.AliveWindows(sock, sess)
	if alive[w1Win] {
		t.Fatalf("expected window %s to be killed by daemon UDS proxy", w1Win)
	}
	if !alive[secWin] {
		t.Fatalf("secretary window %s must remain alive", secWin)
	}

	// 2. Stop daemon -> fallback direct execution hits poisoned sandbox tmux:
	//    MUST fail non-zero without --force and preserve registry; WITH --force MUST exit non-zero + warn!
	_ = d.Stop()
	stoppedDaemon = true

	_, errOut, code = runSandboxedCLI("close", "w-no-daemon")
	if code == 0 {
		t.Fatalf("expected sandboxed fallback close without --force to exit non-zero, got 0")
	}
	if !strings.Contains(errOut, "Permission denied") || !strings.Contains(errOut, w2Win) {
		t.Fatalf("expected clear Permission denied + window %s on stderr, got %q", w2Win, errOut)
	}
	if w, _ := registry.New(home).Lookup("w-no-daemon", false); w == nil {
		t.Fatalf("expected w-no-daemon preserved in registry after non-force close failure")
	}

	out, errOut, code = runSandboxedCLI("close", "w-no-daemon", "--force")
	if code == 0 {
		t.Fatalf("expected sandboxed fallback close --force to exit non-zero when kill-window fails! out=%q err=%q", out, errOut)
	}
	if !strings.Contains(errOut, "WARNING") || !strings.Contains(errOut, w2Win) {
		t.Fatalf("expected prominent WARNING with window %s on stderr under --force, got %q", w2Win, errOut)
	}
	if w, _ := registry.New(home).Lookup("w-no-daemon", false); w != nil {
		t.Fatalf("expected w-no-daemon removed from registry under --force")
	}
}
