package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
)

func writeFakeFailingTmux(t *testing.T, msg string) string {
	t.Helper()
	binDir := t.TempDir()
	fakeTmux := filepath.Join(binDir, "tmux")
	script := fmt.Sprintf("#!/bin/sh\necho %q >&2\nexit 1\n", msg)
	if err := os.WriteFile(fakeTmux, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return fakeTmux
}

func TestCloseAndShelveNeverSwallowLocalTmuxKillFailure(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	codexDir := t.TempDir()
	t.Setenv("CODEX_HOME", codexDir)

	rolloutDir := filepath.Join(codexDir, "sessions", "2026", "12", "30")
	if err := os.MkdirAll(rolloutDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sid := "codex-sandbox-sid-1"
	if err := os.WriteFile(filepath.Join(rolloutDir, "rollout-1-"+sid+".jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":     "en",
		"tmux_session": "curia",
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeTmux := writeFakeFailingTmux(t, "error connecting to /tmp/tmux-1000/default (Permission denied)")
	mgr := NewManager(Options{Home: home, Sleep: func(time.Duration) {}})
	defer mgr.Shutdown()
	mgr.Tmux.TmuxBin = fakeTmux

	seedWorker := func(name, win string) {
		if err := mgr.Registry.Update(func(r *registry.Registry) error {
			r.Workers[name] = registry.Worker{
				"name":         name,
				"agent":        "codex",
				"model":        "gpt-5.4",
				"dir":          workDir,
				"status":       "DONE",
				"session":      sid,
				"window":       win,
				"tmux_session": "curia",
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Close without --force MUST fail with clear permission error AND keep registry entry intact!
	seedWorker("sandbox-local", "@42")
	if _, err := mgr.Close(context.Background(), CloseOptions{Name: "sandbox-local"}); err == nil {
		t.Fatalf("expected Close to fail when tmux kill-window returns Permission denied")
	} else if !strings.Contains(err.Error(), "Permission denied") || !strings.Contains(err.Error(), "@42") {
		t.Fatalf("expected error to include Permission denied and window @42, got: %v", err)
	}
	if w, _ := mgr.Registry.Lookup("sandbox-local", false); w == nil {
		t.Fatalf("expected registry entry preserved when Close fails without --force")
	}

	// 2. Close WITH --force removes registry entry, but MUST mark WindowKillFailed=true + warning + cleanup cmd!
	res, err := mgr.Close(context.Background(), CloseOptions{Name: "sandbox-local", Force: true})
	if err != nil {
		t.Fatalf("Close --force returned unexpected error: %v", err)
	}
	if !res.WindowKillFailed {
		t.Fatalf("expected WindowKillFailed=true on --force when kill-window failed, got %+v", res)
	}
	if !strings.Contains(res.Warning, "@42") || !strings.Contains(res.Warning, "Permission denied") {
		t.Fatalf("expected prominent warning with @42 and Permission denied, got %q", res.Warning)
	}
	if !strings.Contains(res.ManualCleanupCmd, "kill-window") || !strings.Contains(res.ManualCleanupCmd, "@42") {
		t.Fatalf("expected ManualCleanupCmd referencing @42, got %q", res.ManualCleanupCmd)
	}
	if w, _ := mgr.Registry.Lookup("sandbox-local", false); w != nil {
		t.Fatalf("expected registry entry removed under --force")
	}

	// 3. Shelve without --force MUST fail AND NOT mark SHELVED!
	seedWorker("sandbox-shelve", "@43")
	if _, err := mgr.Shelve(context.Background(), ShelveOptions{Name: "sandbox-shelve"}); err == nil {
		t.Fatalf("expected Shelve to fail when tmux kill-window returns Permission denied")
	} else if !strings.Contains(err.Error(), "Permission denied") || !strings.Contains(err.Error(), "@43") {
		t.Fatalf("expected shelve error with Permission denied and @43, got: %v", err)
	}
	if w, _ := mgr.Registry.Lookup("sandbox-shelve", false); w == nil || w.String("status") == "SHELVED" {
		t.Fatalf("expected worker NOT marked SHELVED when kill-window failed without --force, got %+v", w)
	}

	// 4. Shelve WITH --force marks SHELVED, but MUST set WindowKillFailed=true + warning!
	sRes, err := mgr.Shelve(context.Background(), ShelveOptions{Name: "sandbox-shelve", Force: true})
	if err != nil {
		t.Fatalf("Shelve --force returned unexpected error: %v", err)
	}
	if !sRes.WindowKillFailed || !strings.Contains(sRes.Warning, "@43") {
		t.Fatalf("expected Shelve --force WindowKillFailed=true with warning for @43, got %+v", sRes)
	}
	if w, _ := mgr.Registry.Lookup("sandbox-shelve", false); w == nil || w.String("status") != "SHELVED" {
		t.Fatalf("expected worker marked SHELVED under --force, got %+v", w)
	}
}

func TestCloseDetectsSandboxHiddenTmuxSocketWhenTMUXEnvSet(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("TMUX", "/tmp/tmux-1000/default,99999,0")

	fakeTmux := writeFakeFailingTmux(t, "no server running on /tmp/tmux-1000/default")
	mgr := NewManager(Options{Home: home, Sleep: func(time.Duration) {}})
	defer mgr.Shutdown()
	mgr.Tmux.TmuxBin = fakeTmux

	_ = mgr.Registry.Update(func(r *registry.Registry) error {
		r.Workers["hidden-sock"] = registry.Worker{
			"name":         "hidden-sock",
			"agent":        "codex",
			"model":        "gpt-5.4",
			"dir":          workDir,
			"status":       "DONE",
			"window":       "@7",
			"tmux_session": "curia",
		}
		return nil
	})

	if _, err := mgr.Close(context.Background(), CloseOptions{Name: "hidden-sock"}); err == nil {
		t.Fatalf("expected Close to fail when TMUX env points to default socket but sandbox hides it")
	}
	if w, _ := mgr.Registry.Lookup("hidden-sock", false); w == nil {
		t.Fatalf("expected registry entry preserved when sandbox hides tmux socket")
	}
}

func TestCloseNeverSwallowsRemoteSSHKillFailure(t *testing.T) {
	home := t.TempDir()
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language": "en",
		"hosts": map[string]any{
			"gce-dev": map[string]any{
				"target":       "dev@10.0.0.2",
				"tmux_session": "curia-remote",
			},
		},
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	var killErr error = errors.New("ssh dial dev@10.0.0.2 failed: permission denied (publickey)")
	mgr := NewManager(Options{
		Home:  home,
		Sleep: func(time.Duration) {},
		RemoteKillWindowFn: func(_ context.Context, _ RemoteHostConfig, _ string) error {
			return killErr
		},
	})
	defer mgr.Shutdown()

	seedRemote := func(name, win string) {
		_ = mgr.Registry.Update(func(r *registry.Registry) error {
			r.Workers[name] = registry.Worker{
				"name":           name,
				"agent":          "agy",
				"model":          "gemini-3",
				"dir":            "/home/dev/repo",
				"status":         "DONE",
				"host":           "dev@10.0.0.2",
				"host_alias":     "gce-dev",
				"remote_session": "curia-remote",
				"window":         win,
			}
			return nil
		})
	}

	// 1. Without --force -> fails, preserves registry, prints SSH error and manual ssh kill command.
	seedRemote("rem-w1", "@9")
	if _, err := mgr.Close(context.Background(), CloseOptions{Name: "rem-w1"}); err == nil {
		t.Fatalf("expected remote Close to fail when SSH kill fails")
	} else if !strings.Contains(err.Error(), "permission denied (publickey)") || !strings.Contains(err.Error(), "@9") {
		t.Fatalf("expected SSH error and @9 in error, got: %v", err)
	}
	if w, _ := mgr.Registry.Lookup("rem-w1", false); w == nil {
		t.Fatalf("expected remote worker preserved in registry when SSH kill fails without --force")
	}

	// 2. With --force -> removes registry, reports WindowKillFailed + warning + ssh cleanup command.
	res, err := mgr.Close(context.Background(), CloseOptions{Name: "rem-w1", Force: true})
	if err != nil {
		t.Fatalf("remote Close --force failed unexpectedly: %v", err)
	}
	if !res.WindowKillFailed || res.OrphanWindow != "@9" || res.OrphanHost != "gce-dev" {
		t.Fatalf("unexpected remote Close --force result: %+v", res)
	}
	if !strings.Contains(res.ManualCleanupCmd, "ssh") || !strings.Contains(res.ManualCleanupCmd, "@9") {
		t.Fatalf("expected ssh cleanup cmd in ManualCleanupCmd, got %q", res.ManualCleanupCmd)
	}

	// 3. When remote tmux explicitly reports "can't find window" -> confirmed gone -> clean exit!
	killErr = errors.New("can't find window: @10")
	seedRemote("rem-w2", "@10")
	res2, err := mgr.Close(context.Background(), CloseOptions{Name: "rem-w2"})
	if err != nil {
		t.Fatalf("expected remote Close to succeed when remote window already gone, got: %v", err)
	}
	if res2.WindowKillFailed {
		t.Fatalf("expected WindowKillFailed=false when remote window confirmed gone, got %+v", res2)
	}
}

func TestLeftoversDetectsAndKillsLocalAndRemoteOrphanWindowsSafely(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required")
	}

	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	tmuxTmp, err := os.MkdirTemp("/tmp", "curia-orph-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmp) })

	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}

	sock := fmt.Sprintf("co-%d", os.Getpid())
	sess := "curia"
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sess)
	})
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	runTmux := func(args ...string) string {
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

	// Window 0: secretary (%0) with @curia-role=secretary -> MUST BE STRICTLY PROTECTED!
	secOut := runTmux("new-session", "-d", "-s", sess, "-n", "secretary", "-P", "-F", "#{window_id} #{pane_id}", "sleep", "60")
	secFields := strings.Fields(secOut)
	secWin, secPane := secFields[0], secFields[1]
	runTmux("set-option", "-p", "-t", secPane, "@curia-role", "secretary")

	// Window 1: active registered local worker -> MUST BE PROTECTED!
	activeWin := runTmux("new-window", "-d", "-t", "="+sess+":", "-n", "active-w", "-P", "-F", "#{window_id}", "sleep", "60")
	// Window 2: shelved registered worker (still in registry.json!) -> MUST BE PROTECTED!
	shelvedWin := runTmux("new-window", "-d", "-t", "="+sess+":", "-n", "shelved-w", "-P", "-F", "#{window_id}", "sleep", "60")
	// Window 3: orphan local worker window (NOT in registry.json) -> MUST BE DETECTED & KILLED!
	orphanLocalWin := runTmux("new-window", "-d", "-t", "="+sess+":", "-n", "orphan-local", "-P", "-F", "#{window_id}", "sleep", "60")
	// Window 4: orphan remote mirror tab (NOT in registry.json) -> MUST BE DETECTED & KILLED!
	orphanMirrorWin := runTmux("new-window", "-d", "-t", "="+sess+":", "-n", "orphan-rem@gce-dev", "-P", "-F", "#{window_id}", "sleep", "60")

	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":     "en",
		"tmux_socket":  sock,
		"tmux_session": sess,
		"hosts": map[string]any{
			"gce-dev": map[string]any{
				"target":       "dev@10.0.0.99",
				"tmux_session": "curia-remote",
			},
		},
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	remoteWins := []RemoteTmuxWindow{
		{ID: "@0", Name: "rem-active"},  // active in registry -> PROTECTED
		{ID: "@1", Name: "rem-shelved"}, // shelved in registry -> PROTECTED
		{ID: "@2", Name: "rem-zombie1"}, // NOT in registry -> ORPHAN
		{ID: "@3", Name: "rem-zombie2"}, // NOT in registry -> ORPHAN
	}
	killedRemote := map[string]bool{}

	mgr := NewManager(Options{
		Home:        home,
		TmuxSocket:  sock,
		TmuxSession: sess,
		TmuxTmpDir:  tmuxTmp,
		Sleep:       func(time.Duration) {},
		RemoteListWindowsFn: func(_ context.Context, _ RemoteHostConfig) ([]RemoteTmuxWindow, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]RemoteTmuxWindow, 0, len(remoteWins))
			for _, w := range remoteWins {
				if !killedRemote[w.ID] {
					out = append(out, w)
				}
			}
			return out, nil
		},
		RemoteKillWindowFn: func(_ context.Context, _ RemoteHostConfig, winID string) error {
			mu.Lock()
			defer mu.Unlock()
			killedRemote[winID] = true
			return nil
		},
	})
	defer mgr.Shutdown()

	if err := mgr.Registry.Update(func(r *registry.Registry) error {
		r.Workers["active-w"] = registry.Worker{
			"name":         "active-w",
			"status":       "PROGRESS",
			"window":       activeWin,
			"tmux_socket":  sock,
			"tmux_session": sess,
		}
		r.Workers["shelved-w"] = registry.Worker{
			"name":   "shelved-w",
			"status": "SHELVED",
		}
		r.Workers["rem-active"] = registry.Worker{
			"name":           "rem-active",
			"status":         "PROGRESS",
			"host":           "dev@10.0.0.99",
			"host_alias":     "gce-dev",
			"remote_session": "curia-remote",
			"window":         "@0",
		}
		r.Workers["rem-shelved"] = registry.Worker{
			"name":       "rem-shelved",
			"status":     "SHELVED",
			"host":       "dev@10.0.0.99",
			"host_alias": "gce-dev",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Inspect without --kill: MUST detect all 4 orphans and ZERO protected windows!
	scanRes, err := mgr.Leftovers(LeftoversOptions{})
	if err != nil {
		t.Fatalf("Leftovers scan failed: %v", err)
	}
	foundIDs := map[string]Leftover{}
	for _, g := range scanRes.Groups {
		for _, it := range g.Items {
			if it.Kind == "tmux" || it.Kind == "remote_tmux" {
				foundIDs[it.Kind+":"+it.ID] = it
			}
		}
	}
	for _, want := range []string{
		"tmux:" + orphanLocalWin,
		"tmux:" + orphanMirrorWin,
		"remote_tmux:@2",
		"remote_tmux:@3",
	} {
		if _, ok := foundIDs[want]; !ok {
			t.Fatalf("expected orphan %s detected, got %+v (msg=%s)", want, foundIDs, scanRes.Message)
		}
	}
	for _, forbidden := range []string{
		"tmux:" + secWin,
		"tmux:" + activeWin,
		"tmux:" + shelvedWin,
		"remote_tmux:@0",
		"remote_tmux:@1",
	} {
		if _, bad := foundIDs[forbidden]; bad {
			t.Fatalf("protected window %s MUST NOT be flagged as orphan! got %+v", forbidden, foundIDs)
		}
	}

	// 2. Clean with --kill: MUST kill ONLY the 4 orphan windows, keeping secretary + active + shelved alive!
	killRes, err := mgr.Leftovers(LeftoversOptions{Kill: true})
	if err != nil {
		t.Fatalf("Leftovers --kill failed: %v", err)
	}
	if len(killRes.Errors) > 0 {
		t.Fatalf("expected 0 errors from Leftovers --kill, got %v", killRes.Errors)
	}

	aliveLocal := mgr.Tmux.AliveWindows(sock, sess)
	if !aliveLocal[secWin] {
		t.Fatalf("FATAL: secretary window %s was killed!", secWin)
	}
	if !aliveLocal[activeWin] {
		t.Fatalf("FATAL: active worker window %s was killed!", activeWin)
	}
	if !aliveLocal[shelvedWin] {
		t.Fatalf("FATAL: shelved worker window %s was killed!", shelvedWin)
	}
	if aliveLocal[orphanLocalWin] {
		t.Fatalf("expected orphan local window %s to be killed", orphanLocalWin)
	}
	if aliveLocal[orphanMirrorWin] {
		t.Fatalf("expected orphan mirror window %s to be killed", orphanMirrorWin)
	}

	mu.Lock()
	if killedRemote["@0"] || killedRemote["@1"] {
		t.Fatalf("FATAL: protected remote worker window was killed: %+v", killedRemote)
	}
	if !killedRemote["@2"] || !killedRemote["@3"] {
		t.Fatalf("expected remote orphan windows @2 and @3 to be killed, got %+v", killedRemote)
	}
	mu.Unlock()

	// 3. Re-scan after --kill: zero orphan windows remain!
	afterRes, err := mgr.Leftovers(LeftoversOptions{})
	if err != nil {
		t.Fatalf("post-kill Leftovers scan failed: %v", err)
	}
	for _, g := range afterRes.Groups {
		for _, it := range g.Items {
			if it.Kind == "tmux" || it.Kind == "remote_tmux" {
				t.Fatalf("expected zero orphan tmux windows after --kill, still found: %+v", it)
			}
		}
	}
}

func TestLeftoversProtectsUserAutoRenameWindowsFromKill(t *testing.T) {
	// Part 1: Deterministic check for user windows (vim, htop, ssh, tail) with automatic-rename=1.
	t.Run("auto-rename-non-shell-names-marked-unsure", func(t *testing.T) {
		home := t.TempDir()
		cfgBytes, _ := json.MarshalIndent(map[string]any{
			"language":     "en",
			"tmux_session": "curia",
		}, "", "  ")
		if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}

		killedLog := filepath.Join(t.TempDir(), "killed.log")
		binDir := t.TempDir()
		fakeTmux := filepath.Join(binDir, "tmux")
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "list-panes" ]; then
  printf '%%s\n' \
    '@0|secretary|%%0|0|secretary||0|claude' \
    '@10|vim|%%10|0|||1|bash' \
    '@11|htop|%%11|0|||1|bash' \
    '@12|ssh|%%12|0|||1|bash' \
    '@13|tail|%%13|0|||1|bash' \
    '@14|orphan-worker|%%14|0|||0|codex'
  exit 0
fi
if [ "$1" = "kill-window" ]; then
  echo "$*" >> %q
  exit 0
fi
exit 0
`, killedLog)
		if err := os.WriteFile(fakeTmux, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		mgr := NewManager(Options{Home: home, TmuxSession: "curia", Sleep: func(time.Duration) {}})
		defer mgr.Shutdown()
		mgr.Tmux.TmuxBin = fakeTmux

		scanRes, err := mgr.Leftovers(LeftoversOptions{})
		if err != nil {
			t.Fatalf("Leftovers scan failed: %v", err)
		}
		byID := map[string]Leftover{}
		for _, g := range scanRes.Groups {
			for _, it := range g.Items {
				if it.Kind == "tmux" {
					byID[it.ID] = it
				}
			}
		}
		for _, id := range []string{"@10", "@11", "@12", "@13"} {
			it, ok := byID[id]
			if !ok {
				t.Fatalf("expected user auto-rename window %s in scan output, got %+v", id, byID)
			}
			if it.Sure {
				t.Fatalf("user auto-rename window %s (%s) MUST have Sure=false to prevent --kill, got %+v", id, it.WindowName, it)
			}
		}
		if orphan, ok := byID["@14"]; !ok || !orphan.Sure {
			t.Fatalf("expected orphan-worker @14 with automatic-rename=0 to have Sure=true, got %+v", orphan)
		}

		killRes, err := mgr.Leftovers(LeftoversOptions{Kill: true})
		if err != nil {
			t.Fatalf("Leftovers --kill failed: %v", err)
		}
		if len(killRes.Errors) > 0 {
			t.Fatalf("unexpected kill errors: %v", killRes.Errors)
		}
		killedBytes, _ := os.ReadFile(killedLog)
		killedText := string(killedBytes)
		if !strings.Contains(killedText, "@14") {
			t.Fatalf("expected orphan-worker @14 to be killed, killed log: %q", killedText)
		}
		for _, protectedID := range []string{"@10", "@11", "@12", "@13"} {
			if strings.Contains(killedText, protectedID) {
				t.Fatalf("FATAL: user auto-rename window %s was killed! log: %q", protectedID, killedText)
			}
		}
	})

	// Part 2: Real tmux session verification (Ctrl-b c style new-window without -n keeps automatic-rename on).
	t.Run("real-tmux-manual-window-untouched-by-kill", func(t *testing.T) {
		if _, err := exec.LookPath("tmux"); err != nil {
			t.Skip("tmux required")
		}
		home := t.TempDir()
		tmuxTmp, err := os.MkdirTemp("/tmp", "curia-userwin-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmuxTmp) })

		sock := fmt.Sprintf("cuw-%d", os.Getpid())
		sess := "curia"
		t.Cleanup(func() {
			_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sess)
		})
		t.Setenv("TMUX_TMPDIR", tmuxTmp)
		t.Setenv("TMUX", "")
		t.Setenv("TMUX_PANE", "")

		runTmux := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("tmux", append([]string{"-L", sock}, args...)...)
			cmd.Env = tmuxcc.IsolatedEnv(tmuxTmp)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("tmux %v failed: %v (%s)", args, err, string(out))
			}
			return strings.TrimSpace(string(out))
		}

		secOut := runTmux("new-session", "-d", "-s", sess, "-n", "secretary", "-P", "-F", "#{window_id} #{pane_id}", "sleep", "60")
		secPane := strings.Fields(secOut)[1]
		runTmux("set-option", "-p", "-t", secPane, "@curia-role", "secretary")

		// Manual user window (no -n -> automatic-rename stays on, window name becomes "sleep", not a generic shell).
		userWin := runTmux("new-window", "-d", "-t", "="+sess+":", "-P", "-F", "#{window_id}", "sleep", "60")
		// Genuine orphan worker window (named with -n -> automatic-rename off).
		orphanWin := runTmux("new-window", "-d", "-t", "="+sess+":", "-n", "orphan-real", "-P", "-F", "#{window_id}", "sleep", "60")

		cfgBytes, _ := json.MarshalIndent(map[string]any{
			"language":     "en",
			"tmux_socket":  sock,
			"tmux_session": sess,
		}, "", "  ")
		if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}

		mgr := NewManager(Options{Home: home, TmuxSocket: sock, TmuxSession: sess, TmuxTmpDir: tmuxTmp, Sleep: func(time.Duration) {}})
		defer mgr.Shutdown()

		killRes, err := mgr.Leftovers(LeftoversOptions{Kill: true})
		if err != nil || len(killRes.Errors) > 0 {
			t.Fatalf("Leftovers --kill failed: err=%v errs=%v", err, killRes.Errors)
		}
		alive := mgr.Tmux.AliveWindows(sock, sess)
		if !alive[userWin] {
			t.Fatalf("FATAL: user auto-rename window %s was killed by leftovers --kill!", userWin)
		}
		if alive[orphanWin] {
			t.Fatalf("expected orphan window %s to be killed", orphanWin)
		}
	})
}

func TestRemoteShelveLocalTabFailurePreservesRemoteConsistency(t *testing.T) {
	home := t.TempDir()
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":     "en",
		"tmux_session": "curia",
		"hosts": map[string]any{
			"gce-dev": map[string]any{
				"target":       "dev@10.0.0.2",
				"tmux_session": "curia-remote",
			},
		},
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeTmux := writeFakeFailingTmux(t, "error connecting to /tmp/tmux-1000/default (Permission denied)")
	var (
		remoteKillCalls    int
		remoteCleanupCalls int
		remoteKillErr      error
		regStatusOnCleanup string
	)

	var mgr *Manager
	mgr = NewManager(Options{
		Home:  home,
		Sleep: func(time.Duration) {},
		RemoteKillWindowFn: func(_ context.Context, _ RemoteHostConfig, _ string) error {
			remoteKillCalls++
			return remoteKillErr
		},
		RemoteCleanupFn: func(_ context.Context, _ RemoteHostConfig, name string) error {
			remoteCleanupCalls++
			if w, _ := mgr.Registry.Lookup(name, false); w != nil {
				regStatusOnCleanup = w.String("status")
			}
			return nil
		},
	})
	defer mgr.Shutdown()
	mgr.Tmux.TmuxBin = fakeTmux

	seedRemote := func(name, win, localWin string) {
		if err := mgr.Registry.Update(func(r *registry.Registry) error {
			r.Workers[name] = registry.Worker{
				"name":           name,
				"agent":          "agy",
				"model":          "gemini-3",
				"dir":            "/home/dev/repo",
				"status":         "DONE",
				"session":        "rem-sid-1",
				"host":           "dev@10.0.0.2",
				"host_alias":     "gce-dev",
				"remote_session": "curia-remote",
				"window":         win,
				"local_window":   localWin,
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Non-force remote shelve where local mirror tab kill fails (Permission denied):
	//    MUST fail without killing remote window, without deleting remote files, and without mutating registry.
	seedRemote("rem-shelve-ltab", "@12", "@5")
	if _, err := mgr.Shelve(context.Background(), ShelveOptions{Name: "rem-shelve-ltab"}); err == nil {
		t.Fatalf("expected non-force remote Shelve to fail when local mirror tab kill fails")
	} else if !strings.Contains(err.Error(), "@5") || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("expected error referencing @5 and Permission denied, got: %v", err)
	}
	if remoteKillCalls != 0 {
		t.Fatalf("expected remoteKillWindow NOT called when non-force local mirror tab close failed, got %d calls", remoteKillCalls)
	}
	if remoteCleanupCalls != 0 {
		t.Fatalf("expected remoteCleanupFiles NOT called when non-force Shelve refused registry update, got %d calls", remoteCleanupCalls)
	}
	if w, _ := mgr.Registry.Lookup("rem-shelve-ltab", false); w == nil || w.String("status") != "DONE" || w.String("window") != "@12" {
		t.Fatalf("expected registry entry completely unchanged after refusal, got %+v", w)
	}

	// 2. Force remote shelve where local mirror tab kill fails but remote window kill succeeds:
	//    MUST commit SHELVED to registry BEFORE calling remoteCleanupFiles, and warn about @5.
	res, err := mgr.Shelve(context.Background(), ShelveOptions{Name: "rem-shelve-ltab", Force: true})
	if err != nil {
		t.Fatalf("remote Shelve --force failed unexpectedly: %v", err)
	}
	if !res.WindowKillFailed || res.OrphanWindow != "@5" {
		t.Fatalf("expected WindowKillFailed=true and OrphanWindow=@5, got %+v", res)
	}
	if remoteKillCalls != 1 || remoteCleanupCalls != 1 {
		t.Fatalf("expected 1 remote kill and 1 remote cleanup under --force, got kill=%d cleanup=%d", remoteKillCalls, remoteCleanupCalls)
	}
	if regStatusOnCleanup != "SHELVED" {
		t.Fatalf("expected registry status to already be SHELVED when remoteCleanupFiles ran, got %q", regStatusOnCleanup)
	}
	if w, _ := mgr.Registry.Lookup("rem-shelve-ltab", false); w == nil || w.String("status") != "SHELVED" {
		t.Fatalf("expected worker marked SHELVED after --force, got %+v", w)
	}

	// 3. Non-force remote shelve where local_window is empty and remoteKillWindow fails:
	//    MUST fail without calling remoteCleanupFiles or modifying registry.
	remoteKillCalls = 0
	remoteCleanupCalls = 0
	remoteKillErr = errors.New("ssh dial failed: connection refused")
	seedRemote("rem-shelve-rfail", "@13", "")
	if _, err := mgr.Shelve(context.Background(), ShelveOptions{Name: "rem-shelve-rfail"}); err == nil {
		t.Fatalf("expected non-force remote Shelve to fail when remote kill fails")
	}
	if remoteCleanupCalls != 0 {
		t.Fatalf("expected remoteCleanupFiles NOT called when remote kill failed, got %d", remoteCleanupCalls)
	}
	if w, _ := mgr.Registry.Lookup("rem-shelve-rfail", false); w == nil || w.String("status") != "DONE" {
		t.Fatalf("expected registry entry preserved, got %+v", w)
	}
}

func TestLeftoversKillReturnsErrorWhenTmuxPermissionDenied(t *testing.T) {
	home := t.TempDir()
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":     "en",
		"tmux_session": "curia",
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeTmux := writeFakeFailingTmux(t, "error connecting to /tmp/tmux-1000/default (Permission denied)")
	mgr := NewManager(Options{Home: home, TmuxSession: "curia", Sleep: func(time.Duration) {}})
	defer mgr.Shutdown()
	mgr.Tmux.TmuxBin = fakeTmux

	// 1. Read-only scan (Kill: false): emits warning, Errors remains empty.
	scanRes, err := mgr.Leftovers(LeftoversOptions{Kill: false})
	if err != nil {
		t.Fatalf("Leftovers scan returned unexpected error: %v", err)
	}
	if len(scanRes.Warnings) == 0 || !strings.Contains(scanRes.Warnings[0], "Permission denied") {
		t.Fatalf("expected Permission denied warning in read-only scan, got warnings=%v", scanRes.Warnings)
	}
	if len(scanRes.Errors) != 0 {
		t.Fatalf("expected 0 errors in read-only scan, got %v", scanRes.Errors)
	}

	// 2. `leftovers --kill`: MUST report error (non-zero exit code) instead of silent 0!
	killRes, err := mgr.Leftovers(LeftoversOptions{Kill: true})
	if err != nil {
		t.Fatalf("Leftovers --kill returned unexpected error: %v", err)
	}
	if len(killRes.Errors) == 0 || !strings.Contains(killRes.Errors[0], "Permission denied") {
		t.Fatalf("expected Permission denied in Leftovers --kill Errors, got res=%+v", killRes)
	}

	// 3. `leftovers <unregistered-name> --kill`: MUST also report error when tmux scan fails!
	namedKillRes, err := mgr.Leftovers(LeftoversOptions{Name: "ghost-worker", Kill: true})
	if err != nil {
		t.Fatalf("Leftovers ghost-worker --kill returned unexpected error: %v", err)
	}
	if len(namedKillRes.Errors) == 0 || !strings.Contains(namedKillRes.Errors[0], "Permission denied") {
		t.Fatalf("expected Permission denied in named Leftovers --kill Errors, got res=%+v", namedKillRes)
	}

	// 4. Genuine missing tmux server (tmux 3.4+ "error connecting to ... (No such file or directory)")
	//    with TMUX unset MUST be treated as no server running (0 errors), while with TMUX pointing at
	//    the same socket MUST be treated as sandbox-hidden error!
	t.Setenv("TMUX", "")
	noSrvTmux := writeFakeFailingTmux(t, "error connecting to /tmp/tmux-1000/default (No such file or directory)")
	mgr.Tmux.TmuxBin = noSrvTmux
	cleanRes, err := mgr.Leftovers(LeftoversOptions{Kill: true})
	if err != nil || len(cleanRes.Errors) != 0 {
		t.Fatalf("expected 0 errors when no tmux server exists and TMUX is unset, got err=%v res=%+v", err, cleanRes)
	}
	t.Setenv("TMUX", "/tmp/tmux-1000/default,99999,0")
	hiddenRes, err := mgr.Leftovers(LeftoversOptions{Kill: true})
	if err != nil || len(hiddenRes.Errors) == 0 {
		t.Fatalf("expected error when TMUX env points to socket hidden by sandbox, got err=%v res=%+v", err, hiddenRes)
	}
}
