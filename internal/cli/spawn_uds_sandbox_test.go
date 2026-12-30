package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/daemon"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/uds"
	"github.com/curia-work/curia/internal/worker"
)

// TestCLISpawnAndWakeProxyThroughDaemonUDSBypassingCallerSandbox verifies that when a
// sandboxed CLI process cannot access local tmux (poisoned tmux returning Permission denied),
// `curia spawn` and `curia wake` route through daemon.sock so the unsandboxed daemon spawns
// and wakes real tmux windows cleanly, while dial failure falls back locally and post-connect
// timeout does NOT duplicate-spawn locally.
func TestCLISpawnAndWakeProxyThroughDaemonUDSBypassingCallerSandbox(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required")
	}

	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	workDir := filepath.Join(root, "work")
	codexDir := filepath.Join(root, "codex")
	daemonBin := filepath.Join(root, "daemon-bin")
	sandboxBin := filepath.Join(root, "sandbox-bin")
	tmuxTmp, err := os.MkdirTemp("/tmp", "curia-sp-sbox-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmp) })

	for _, dir := range []string{home, workDir, codexDir, daemonBin, sandboxBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	curiaBin := filepath.Join(root, "curia")
	if out, err := exec.Command("go", "build", "-o", curiaBin, "../../cmd/curia").CombinedOutput(); err != nil {
		t.Fatalf("build curia: %v\n%s", err, string(out))
	}

	// Daemon sees stub codex + real tmux; sandboxed CLI sees poisoned tmux returning Permission denied.
	if err := os.WriteFile(filepath.Join(daemonBin, "codex"), []byte("#!/bin/sh\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sandboxBin, "tmux"), []byte("#!/bin/sh\necho 'error connecting to /tmp/tmux-1000/default (Permission denied)' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sandboxBin, "codex"), []byte("#!/bin/sh\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sock := fmt.Sprintf("spb-%d", os.Getpid())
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

	cmd := exec.Command("tmux", "-L", sock, "new-session", "-d", "-s", sess, "-n", "secretary", "sleep", "60")
	cmd.Env = tmuxcc.IsolatedEnv(tmuxTmp)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session failed: %v (%s)", err, string(out))
	}

	origPath := os.Getenv("PATH")
	t.Setenv("PATH", daemonBin+":"+origPath)
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CODEX_HOME", codexDir)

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
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = d.Stop()
		}
	})

	briefPath := filepath.Join(root, "task-brief.md")
	if err := os.WriteFile(briefPath, []byte("Brief content passed through UDS.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runSandboxedCLI := func(cwd string, args ...string) (string, string, int) {
		c := exec.Command(curiaBin, args...)
		c.Dir = cwd
		c.Env = []string{
			"PATH=" + sandboxBin + ":/usr/bin:/bin",
			"HOME=" + root,
			"CURIA_HOME=" + home,
			"CODEX_HOME=" + codexDir,
			"TMUX_TMPDIR=" + filepath.Join(root, "blocked-tmux"),
		}
		var stdout, stderr strings.Builder
		c.Stdout = &stdout
		c.Stderr = &stderr
		err := c.Run()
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

	// 1. Sandboxed `curia spawn` succeeds via daemon UDS with relative --dir and --brief-file!
	out, errOut, code := runSandboxedCLI(root, "spawn", "sbox-sp", "--agent", "codex", "--model", "gpt-5.4", "--dir", "work", "--brief-file", "task-brief.md", "--no-wait", "inline note")
	if code != 0 || !strings.Contains(out, "spawned sbox-sp") {
		t.Fatalf("expected sandboxed spawn via daemon UDS to succeed, got code=%d out=%q err=%q", code, out, errOut)
	}
	w, _ := d.Registry.Lookup("sbox-sp", false)
	if w == nil || w.String("dir") != workDir {
		t.Fatalf("expected sbox-sp registered with dir=%s, got %+v", workDir, w)
	}
	tr := &worker.TmuxRunner{Socket: sock, Session: sess, TmpDir: tmuxTmp}
	if !tr.AliveWindows(sock, sess)[w.String("window")] {
		t.Fatalf("expected spawned window %s to be alive", w.String("window"))
	}

	// 2. Seed session, shelve via UDS, then sandboxed `curia wake` succeeds via daemon UDS!
	sid := "sbox-wake-sid-1"
	rDir := filepath.Join(codexDir, "sessions", "2026", "12", "30")
	_ = os.MkdirAll(rDir, 0o755)
	_ = os.WriteFile(filepath.Join(rDir, "rollout-1-"+sid+".jsonl"), []byte("{}\n"), 0o644)
	_ = d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["sbox-sp"]["session"] = sid
		r.Workers["sbox-sp"]["status"] = "DONE"
		return nil
	})
	out, errOut, code = runSandboxedCLI(root, "shelve", "sbox-sp")
	if code != 0 {
		t.Fatalf("sandboxed shelve failed: code=%d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = runSandboxedCLI(root, "wake", "sbox-sp", "--no-wait")
	if code != 0 || !strings.Contains(out, "woke sbox-sp") {
		t.Fatalf("expected sandboxed wake via daemon UDS to succeed, got code=%d out=%q err=%q", code, out, errOut)
	}

	// 3. Stop daemon -> dial failure falls back locally and hits poisoned sandbox tmux!
	_ = d.Stop()
	stopped = true
	_, errOut, code = runSandboxedCLI(root, "spawn", "sbox-fallback", "--agent", "codex", "--model", "gpt-5.4", "--dir", "work", "--no-wait", "fallback task")
	if code == 0 || !strings.Contains(errOut, "Permission denied") {
		t.Fatalf("expected local fallback to fail against poisoned sandbox tmux, got code=%d err=%q", code, errOut)
	}
}

func TestWorkerSpawnUDSTimeoutDoesNotFallBackLocally(t *testing.T) {
	// Live UDS listener accepts worker.spawn and stalls past timeout -> MUST return (resp, true)
	// with TIMEOUT error and MUST NOT fall back to duplicate local spawn.
	liveHome, err := os.MkdirTemp("/tmp", "curia-uds-sp-to-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(liveHome) })
	liveSock := config.ControlSocketPath(liveHome)
	ln, err := net.Listen("unix", liveSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()

	resp, ok := tryUDSWithTimeout(liveHome, "worker.spawn", map[string]any{"name": "dup-guard", "task": "hello"}, 150*time.Millisecond)
	if !ok || resp == nil {
		t.Fatalf("expected post-connect worker.spawn timeout to return (resp, true) without local fallback, got ok=%v resp=%+v", ok, resp)
	}
	if resp.Error == nil || resp.Error.Code != uds.ErrTimeout {
		t.Fatalf("expected TIMEOUT error on worker.spawn post-connect deadline, got %+v", resp)
	}
	if resp.ExitCode == 0 {
		t.Fatalf("expected non-zero exit code on worker.spawn timeout")
	}
}
