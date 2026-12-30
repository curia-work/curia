package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/worker"
)

func TestDaemonWorkerLifecycleEndpointsRealWorker(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required")
	}

	simBin := filepath.Join(t.TempDir(), "curia-sim")
	if out, err := exec.Command("go", "build", "-o", simBin, "../../cmd/curia-sim").CombinedOutput(); err != nil {
		t.Fatalf("build curia-sim: %v\n%s", err, string(out))
	}

	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	workDir := filepath.Join(root, "work")
	codexDir := filepath.Join(root, "codex")
	binDir := filepath.Join(root, "bin")
	tmuxTmp := filepath.Join(root, "tmux-tmp")
	sock := fmt.Sprintf("curia-dw2-%d", os.Getpid())
	sess := "curia-dw2"

	for _, dir := range []string{home, workDir, codexDir, binDir, tmuxTmp} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sess)
	})

	if _, err := simagent.InstallWrapperShims(binDir, simBin, map[string]string{
		"CURIA_HOME":      home,
		"CODEX_HOME":      codexDir,
		"TMUX_TMPDIR":     tmuxTmp,
		"CURIA_SIM_SPEED": "fast",
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"token":"tok"}`+"\n"), 0o600)

	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    sess,
		"tmux_socket":     sock,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CODEX_HOME", codexDir)

	fakeCuria := filepath.Join(binDir, "curia")
	if err := os.WriteFile(fakeCuria, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := startTestDaemon(t, Options{
		Home:             home,
		CuriaBin:         fakeCuria,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableWorkbench: true,
	})

	// 1. POST /api/sessions/spawn launches real tmux worker via internal/worker!
	resp, raw := doHTTP(t, "POST", d.URL()+"/api/sessions/spawn", d.Token, map[string]any{
		"name":    "dw1",
		"task":    "Run daemon-spawned worker task",
		"engine":  "codex",
		"dir":     workDir,
		"no_wait": true,
	}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("POST /api/sessions/spawn failed: %d %s", resp.StatusCode, string(raw))
	}
	var spawnOut map[string]any
	_ = json.Unmarshal(raw, &spawnOut)
	if spawnOut["ok"] != true || spawnOut["session"] != "dw1" || spawnOut["window"] == "" {
		t.Fatalf("unexpected spawn response: %+v", spawnOut)
	}

	// Duplicate spawn while alive returns 409 Conflict!
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/spawn", d.Token, map[string]any{
		"name":    "dw1",
		"task":    "duplicate",
		"engine":  "codex",
		"dir":     workDir,
		"no_wait": true,
	}, nil)
	if resp.StatusCode != 409 {
		t.Fatalf("expected 409 on duplicate spawn, got %d %s", resp.StatusCode, string(raw))
	}

	// 2. POST /api/sessions/dw1/control discuss_on & discuss_off
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/dw1/control", d.Token, map[string]any{
		"action": "discuss_on",
	}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"mode":"discuss"`) {
		t.Fatalf("discuss_on failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/dw1/control", d.Token, map[string]any{
		"action": "discuss_off",
	}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"mode":"task"`) {
		t.Fatalf("discuss_off failed: %d %s", resp.StatusCode, string(raw))
	}

	// 3. POST /api/sessions/dw1/control interrupt
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/dw1/control", d.Token, map[string]any{
		"action": "interrupt",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("interrupt failed: %d %s", resp.StatusCode, string(raw))
	}

	// 4. Seed codex session file, shelve -> wake (writes woken_at!) -> close
	codexSID := "daemon-codex-1"
	rDir := filepath.Join(codexDir, "sessions", "2026", "12", "26")
	_ = os.MkdirAll(rDir, 0o755)
	_ = os.WriteFile(filepath.Join(rDir, "rollout-1-"+codexSID+".jsonl"), []byte("{}\n"), 0o644)
	_ = d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["dw1"]["session"] = codexSID
		r.Workers["dw1"]["status"] = "DONE"
		return nil
	})

	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/dw1/control", d.Token, map[string]any{
		"action":  "shelve",
		"note":    "daemon shelve",
		"handoff": true,
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("shelve failed: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/dw1/control", d.Token, map[string]any{
		"action":  "wake",
		"no_wait": true,
	}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"woken_at":`) {
		t.Fatalf("wake failed: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/dw1/control", d.Token, map[string]any{
		"action": "close",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("close failed: %d %s", resp.StatusCode, string(raw))
	}
	reg, _ := d.Registry.Read()
	if _, exists := reg.Workers["dw1"]; exists {
		t.Fatalf("expected dw1 removed after close")
	}

	// 5. Unknown worker control returns 404.
	resp, _ = doHTTP(t, "POST", d.URL()+"/api/sessions/no-such-worker/control", d.Token, map[string]any{
		"action": "close",
	}, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("expected 404 for unknown worker close, got %d", resp.StatusCode)
	}
}

func TestDaemonWakeBriefPathSecurityBoundaries(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required")
	}
	simBin := filepath.Join(t.TempDir(), "curia-sim")
	if out, err := exec.Command("go", "build", "-o", simBin, "../../cmd/curia-sim").CombinedOutput(); err != nil {
		t.Fatalf("build curia-sim: %v\n%s", err, string(out))
	}

	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	workDir := filepath.Join(root, "work")
	claudeDir := filepath.Join(root, "claude")
	binDir := filepath.Join(root, "bin")
	tmuxTmp := filepath.Join(root, "tmux-tmp")
	briefsDir := filepath.Join(home, "briefs")
	sock := fmt.Sprintf("curia-dwsec-%d", os.Getpid())
	sess := "curia-dwsec"

	for _, dir := range []string{home, workDir, claudeDir, binDir, tmuxTmp, briefsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sess)
	})
	if _, err := simagent.InstallWrapperShims(binDir, simBin, map[string]string{
		"CURIA_HOME":        home,
		"CLAUDE_CONFIG_DIR": claudeDir,
		"TMUX_TMPDIR":       tmuxTmp,
		"CURIA_SIM_SPEED":   "fast",
	}); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    sess,
		"tmux_socket":     sock,
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644)

	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)

	fakeCuria := filepath.Join(binDir, "curia")
	if err := os.WriteFile(fakeCuria, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := startTestDaemon(t, Options{
		Home:             home,
		CuriaBin:         fakeCuria,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableWorkbench: true,
	})

	_ = d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["sec-w"] = registry.Worker{
			"name":         "sec-w",
			"agent":        "claude",
			"model":        "claude-sonnet-5-5",
			"dir":          workDir,
			"status":       "SHELVED",
			"session":      "prev-sid-1",
			"tmux_socket":  sock,
			"tmux_session": sess,
		}
		return nil
	})

	// 1. Out-of-root path -> 403 Forbidden
	outsideFile := filepath.Join(root, "outside-secret.md")
	_ = os.WriteFile(outsideFile, []byte("SECRET"), 0o600)
	resp, raw := doHTTP(t, "POST", d.URL()+"/api/sessions/sec-w/control", d.Token, map[string]any{
		"action":     "wake",
		"brief":      true,
		"brief_path": outsideFile,
		"no_wait":    true,
	}, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 for outside brief_path, got %d %s", resp.StatusCode, string(raw))
	}

	// 2. Symlink inside allowed root escaping outside -> 403 Forbidden
	symBrief := filepath.Join(briefsDir, "escape.md")
	if err := os.Symlink(outsideFile, symBrief); err != nil {
		t.Fatal(err)
	}
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/sec-w/control", d.Token, map[string]any{
		"action":     "wake",
		"brief":      true,
		"brief_path": symBrief,
		"no_wait":    true,
	}, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 for symlink brief_path, got %d %s", resp.StatusCode, string(raw))
	}

	// 3. FIFO inside allowed root -> 403 Forbidden immediately without blocking!
	fifoBrief := filepath.Join(briefsDir, "pipe.fifo")
	if err := syscall.Mkfifo(fifoBrief, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		r, _ := doHTTP(t, "POST", d.URL()+"/api/sessions/sec-w/control", d.Token, map[string]any{
			"action":     "wake",
			"brief":      true,
			"brief_path": fifoBrief,
			"no_wait":    true,
		}, nil)
		done <- r.StatusCode
	}()
	select {
	case code := <-done:
		if code != 403 {
			t.Fatalf("expected 403 for FIFO brief_path, got %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("HTTP wake blocked on FIFO brief_path!")
	}

	// 4. Oversized file (> 1 MiB) -> 400 Bad Request
	bigBrief := filepath.Join(briefsDir, "too-big.md")
	_ = os.WriteFile(bigBrief, make([]byte, worker.MaxBriefBytes+128), 0o600)
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/sec-w/control", d.Token, map[string]any{
		"action":     "wake",
		"brief":      true,
		"brief_path": bigBrief,
		"no_wait":    true,
	}, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("expected 400 for oversized brief_path, got %d %s", resp.StatusCode, string(raw))
	}

	// 5. Valid regular brief inside <home>/briefs -> 200 OK + initial.md mode 0600!
	validBrief := filepath.Join(briefsDir, "valid.md")
	_ = os.WriteFile(validBrief, []byte("# Handoff\nContinue work cleanly.\n"), 0o600)
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/sec-w/control", d.Token, map[string]any{
		"action":     "wake",
		"brief":      true,
		"brief_path": validBrief,
		"no_wait":    true,
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 for valid brief_path, got %d %s", resp.StatusCode, string(raw))
	}
	fi, err := os.Stat(filepath.Join(home, "workers", "sec-w", "initial.md"))
	if err != nil {
		t.Fatalf("stat initial.md: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected initial.md mode 0600, got %04o", fi.Mode().Perm())
	}
}
