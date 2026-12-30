package daemon

import (
	"context"
	"encoding/json"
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
	"github.com/curia-work/curia/internal/worker"
)

func runIsolatedTmuxCmd(t *testing.T, tmpDir, sock string, args ...string) string {
	t.Helper()
	full := make([]string, 0, len(args)+2)
	if sock != "" {
		full = append(full, "-L", sock)
	}
	full = append(full, args...)
	cmd := exec.Command("tmux", full...)
	cmd.Env = tmuxcc.IsolatedEnv(tmpDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tmux %v failed: %v\n%s", full, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestDaemonAutoRestoreRemoteViewTabsOnReconnect_IsolatedTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}

	// Strictly isolated short-path TMUX_TMPDIR + unique -L sockets + unset TMUX/TMUX_PANE.
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	tmuxTmp, err := os.MkdirTemp("", "ctmx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmp) })
	t.Setenv("TMUX_TMPDIR", tmuxTmp)

	localSock := fmt.Sprintf("curia-rvr-%d", time.Now().UnixNano()%1000000)
	localSess := "curia-local"
	remoteSess := fmt.Sprintf("curia-rem-%d", time.Now().UnixNano()%1000000)

	// Start isolated local tmux session with secretary window (%0) and an active user tab (`focus-tab`).
	secWin := runIsolatedTmuxCmd(t, tmuxTmp, localSock,
		"new-session", "-d", "-s", localSess, "-n", "secretary", "-P", "-F", "#{window_id}", "sleep", "60")
	t.Cleanup(func() {
		cmd := exec.Command("tmux", "-L", localSock, "kill-server")
		cmd.Env = tmuxcc.IsolatedEnv(tmuxTmp)
		_ = cmd.Run()
	})
	secPane := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-panes", "-t", secWin, "-F", "#{pane_id}")
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "set-option", "-p", "-t", secPane, "@curia-role", "secretary")
	focusWin := runIsolatedTmuxCmd(t, tmuxTmp, localSock,
		"new-window", "-t", "="+localSess+":", "-n", "focus-tab", "-P", "-F", "#{window_id}", "sleep", "60")
	focusPane := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-panes", "-t", focusWin, "-F", "#{pane_id}")

	// Start isolated "remote" tmux session (on default socket inside the isolated TMUX_TMPDIR)
	// holding one alive remote worker (`scholarpedia`).
	remWin := runIsolatedTmuxCmd(t, tmuxTmp, "",
		"new-session", "-d", "-s", remoteSess, "-n", "scholarpedia", "-P", "-F", "#{window_id}", "sleep", "60")
	t.Cleanup(func() {
		cmd := exec.Command("tmux", "kill-server")
		cmd.Env = tmuxcc.IsolatedEnv(tmuxTmp)
		_ = cmd.Run()
	})

	// Fake `curia` binary: exits 0 for `sidebar`, sleeps for `remote-view` so mirror tab stays alive.
	fakeBin := filepath.Join(t.TempDir(), "curia")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nif [ \"$1\" = \"sidebar\" ]; then exit 0; fi\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sshSrv := startMiniRemoteAgentSFTPServer(t)
	_, portStr, ok := strings.Cut(sshSrv.Addr, ":")
	if !ok {
		t.Fatalf("bad sshSrv.Addr %q", sshSrv.Addr)
	}

	home := t.TempDir()
	sshCfgPath := filepath.Join(t.TempDir(), "ssh_config")
	if err := os.WriteFile(sshCfgPath, []byte(fmt.Sprintf(`
Host syd-host
  HostName 127.0.0.1
  Port %s
  User dev
  IdentityFile %s
  StrictHostKeyChecking no
`, portStr, sshSrv.ClientKeyPath)), 0o600); err != nil {
		t.Fatal(err)
	}

	writeCfg := func(autoRestore bool) {
		cfgObj := map[string]any{
			"tmux_socket":              localSock,
			"tmux_session":             localSess,
			"worker_sidebar":           false,
			"auto_restore_remote_view": autoRestore,
			"hosts": map[string]any{
				"syd": map[string]any{
					"target":       "syd-host",
					"tmux_session": remoteSess,
				},
			},
		}
		raw, _ := json.Marshal(cfgObj)
		if err := os.WriteFile(filepath.Join(home, "config.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg(true)

	// Seed 3 remote workers on host `syd`:
	// 1. scholarpedia: PROGRESS, remote window ALIVE, local_window missing -> MUST be restored!
	// 2. dead-worker:  PROGRESS, remote window GONE (@999)                 -> MUST NOT get a tab!
	// 3. shelved-w:    SHELVED, remote window ALIVE                        -> MUST NOT get a tab!
	regStore := registry.New(home)
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["scholarpedia"] = registry.Worker{
			"name":             "scholarpedia",
			"agent":            "claude",
			"host":             "syd-host",
			"host_alias":       "syd",
			"remote_session":   remoteSess,
			"remote_curia_bin": "/usr/local/bin/curia",
			"window":           remWin,
			"local_window":     "@9999", // vanished after disconnect/sleep
			"status":           "PROGRESS",
		}
		reg.Workers["dead-worker"] = registry.Worker{
			"name":             "dead-worker",
			"agent":            "claude",
			"host":             "syd-host",
			"host_alias":       "syd",
			"remote_session":   remoteSess,
			"remote_curia_bin": "/usr/local/bin/curia",
			"window":           "@999",
			"status":           "PROGRESS",
		}
		reg.Workers["shelved-w"] = registry.Worker{
			"name":             "shelved-w",
			"agent":            "claude",
			"host":             "syd-host",
			"host_alias":       "syd",
			"remote_session":   remoteSess,
			"remote_curia_bin": "/usr/local/bin/curia",
			"window":           remWin,
			"status":           "SHELVED",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, wn := range []string{"scholarpedia", "dead-worker"} {
		wDir := filepath.Join(home, "workers", wn)
		if err := os.MkdirAll(wDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wDir, "bridge.token"), []byte("tok-"+wn), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	d, err := New(Options{
		Home:                      home,
		Host:                      "127.0.0.1",
		Port:                      0,
		DisableFSWatch:            true,
		DisableLifecycle:          true,
		DisableAgyQuotaRefresh:    true,
		SSHConfigPath:             sshCfgPath,
		CuriaBin:                  fakeBin,
		RemoteViewRestoreThrottle: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	// Connect HostMux via UDS remote.sync (triggers OnStateChange(connected=true) -> auto-restore!).
	syncRes, err := d.handleRemoteSync(context.Background(), map[string]any{
		"host":         "syd",
		"worker":       "scholarpedia",
		"token":        "tok-scholarpedia",
		"remote_bin":   "curia",
		"tmux_session": remoteSess,
	})
	if err != nil || syncRes["connected"] != true {
		t.Fatalf("remote.sync failed: res=%#v err=%v", syncRes, err)
	}

	// Wait for auto-restore to create `scholarpedia@syd` AND persist local_window in registry.json.
	wantTab := worker.RemoteViewTabName("scholarpedia", "syd", "syd-host")
	var restoredWin string
	var saved registry.Worker
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		restoredWin = ""
		out := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-windows", "-t", "="+localSess, "-F", "#{window_id}|#{window_name}")
		for _, line := range strings.Split(out, "\n") {
			if parts := strings.SplitN(strings.TrimSpace(line), "|", 2); len(parts) == 2 && parts[1] == wantTab {
				restoredWin = parts[0]
				break
			}
		}
		if restoredWin != "" {
			saved, _ = d.Registry.Lookup("scholarpedia", false)
			if saved != nil && saved.String("local_window") == restoredWin {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if restoredWin == "" {
		t.Fatalf("expected auto-restore to create %q mirror tab, windows:\n%s",
			wantTab, runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-windows", "-t", "="+localSess, "-F", "#{window_id}|#{window_name}"))
	}

	// Verify registry local_window updated, dead & shelved workers did NOT get tabs.
	if saved == nil || saved.String("local_window") != restoredWin {
		t.Fatalf("expected persisted local_window=%q, got %#v", restoredWin, saved)
	}
	allWins := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-windows", "-t", "="+localSess, "-F", "#{window_id}|#{window_name}")
	if strings.Contains(allWins, "dead-worker@") {
		t.Fatalf("dead remote worker must NOT get mirror tab:\n%s", allWins)
	}
	if strings.Contains(allWins, "shelved-w@") {
		t.Fatalf("shelved remote worker must NOT get mirror tab:\n%s", allWins)
	}

	activeWinOf := func() string {
		out := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-windows", "-t", "="+localSess, "-F", "#{window_active}|#{window_id}")
		for _, line := range strings.Split(out, "\n") {
			if p := strings.SplitN(strings.TrimSpace(line), "|", 2); len(p) == 2 && p[0] == "1" {
				return p[1]
			}
		}
		return ""
	}
	activePaneOf := func(win string) string {
		out := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-panes", "-t", win, "-F", "#{pane_active}|#{pane_id}")
		for _, line := range strings.Split(out, "\n") {
			if p := strings.SplitN(strings.TrimSpace(line), "|", 2); len(p) == 2 && p[0] == "1" {
				return p[1]
			}
		}
		return ""
	}

	// Verify focus was NEVER stolen from focus-tab and secretary pane (%0) was NEVER touched!
	curWin := activeWinOf()
	curPane := activePaneOf(focusWin)
	if curWin != focusWin || curPane != focusPane {
		t.Fatalf("auto-restore stole focus! active=(%s,%s), want=(%s,%s)", curWin, curPane, focusWin, focusPane)
	}
	secAlive := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "display-message", "-p", "-t", secPane, "#{pane_dead}")
	if secAlive != "0" {
		t.Fatalf("secretary pane %s was disrupted (pane_dead=%q)", secPane, secAlive)
	}

	// Verify concurrent idempotency: hammering restoreRemoteViewTabs concurrently never spawns duplicates.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = d.restoreRemoteViewTabs(context.Background(), "")
		}()
	}
	wg.Wait()
	allWinsAfter := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-windows", "-t", "="+localSess, "-F", "#{window_id}|#{window_name}")
	if cnt := strings.Count(allWinsAfter, "|"+wantTab); cnt != 1 {
		t.Fatalf("expected exactly 1 %q tab after concurrent restores, got %d:\n%s", wantTab, cnt, allWinsAfter)
	}

	// Verify dead local mirror pane (`remain-on-exit`, pane_dead == 1) is cleanly replaced with a fresh live tab!
	time.Sleep(250 * time.Millisecond) // past test throttle window
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "kill-window", "-t", restoredWin)
	deadWin := runIsolatedTmuxCmd(t, tmuxTmp, localSock,
		"new-window", "-d", "-t", "="+localSess+":", "-n", wantTab, "-P", "-F", "#{window_id}", "sh", "-c", "sleep 0.2; exit 1")
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "set-window-option", "-t", deadWin, "remain-on-exit", "on")
	// Wait until the short-lived command exits and leaves pane_dead=1.
	deadDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadDeadline) {
		pd := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-panes", "-t", deadWin, "-F", "#{pane_dead}")
		if pd == "1" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = d.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["scholarpedia"]["local_window"] = deadWin
		return nil
	})
	time.Sleep(250 * time.Millisecond)
	if n := d.restoreRemoteViewTabs(context.Background(), ""); n != 1 {
		t.Fatalf("expected dead mirror tab to be replaced (restored=1), got %d", n)
	}
	saved2, _ := d.Registry.Lookup("scholarpedia", false)
	if saved2 == nil || saved2.String("local_window") == "" || saved2.String("local_window") == deadWin {
		t.Fatalf("expected fresh local_window replacing deadWin %q, got %#v", deadWin, saved2)
	}
	// Focus STILL unchanged!
	if got := activeWinOf(); got != focusWin {
		t.Fatalf("dead-pane replacement stole focus: got %q, want %q", got, focusWin)
	}

	// [P1-1a] Dead main pane (`remain-on-exit`, pane_dead=1) WITH a live `@curia-role=worker-sidebar` pane
	// MUST still be treated as dead and cleanly replaced (not mistaken for a live window)!
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "kill-window", "-t", saved2.String("local_window"))
	deadWithSidebarWin := runIsolatedTmuxCmd(t, tmuxTmp, localSock,
		"new-window", "-d", "-t", "="+localSess+":", "-n", wantTab, "-P", "-F", "#{window_id}", "sh", "-c", "sleep 0.2; exit 1")
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "set-window-option", "-t", deadWithSidebarWin, "remain-on-exit", "on")
	mainPaneDeadSb := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-panes", "-t", deadWithSidebarWin, "-F", "#{pane_id}")
	sbPane := runIsolatedTmuxCmd(t, tmuxTmp, localSock,
		"split-window", "-d", "-h", "-t", mainPaneDeadSb, "-P", "-F", "#{pane_id}", "sleep", "60")
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "set-option", "-p", "-t", sbPane, "@curia-role", "worker-sidebar")
	deadSbDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadSbDeadline) {
		pd := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "display-message", "-p", "-t", mainPaneDeadSb, "#{pane_dead}")
		if pd == "1" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Also verify secretary dashboard pane role (`@curia-role=notices`) in a renamed window is guarded as SecretaryWindows!
	dashWin := runIsolatedTmuxCmd(t, tmuxTmp, localSock,
		"new-window", "-d", "-t", "="+localSess+":", "-n", "custom-dash", "-P", "-F", "#{window_id}", "sleep", "60")
	dashPane := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-panes", "-t", dashWin, "-F", "#{pane_id}")
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "set-option", "-p", "-t", dashPane, "@curia-role", "notices")

	mgrInspect := d.workerManager()
	insp1 := mgrInspect.Tmux.InspectSessionWindows(localSock, localSess)
	mgrInspect.Shutdown()
	if !insp1.SecretaryWindows[dashWin] || insp1.DeadWindows[dashWin] {
		t.Fatalf("expected dashboard role window %q in SecretaryWindows and not DeadWindows: %+v", dashWin, insp1)
	}
	if insp1.LiveWindows[deadWithSidebarWin] || !insp1.DeadWindows[deadWithSidebarWin] {
		t.Fatalf("expected dead-main + live worker-sidebar window %q in DeadWindows (not LiveWindows): %+v", deadWithSidebarWin, insp1)
	}

	_ = d.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["scholarpedia"]["local_window"] = deadWithSidebarWin
		return nil
	})
	time.Sleep(250 * time.Millisecond)
	if n := d.restoreRemoteViewTabs(context.Background(), ""); n != 1 {
		t.Fatalf("expected dead-main+worker-sidebar tab to be replaced (restored=1), got %d", n)
	}
	saved3, _ := d.Registry.Lookup("scholarpedia", false)
	if saved3 == nil || saved3.String("local_window") == "" || saved3.String("local_window") == deadWithSidebarWin {
		t.Fatalf("expected fresh local_window replacing deadWithSidebarWin %q, got %#v", deadWithSidebarWin, saved3)
	}
	winsAfterDeadSb := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-windows", "-t", "="+localSess, "-F", "#{window_id}|#{window_name}")
	if strings.Contains(winsAfterDeadSb, deadWithSidebarWin+"|") {
		t.Fatalf("expected old deadWithSidebarWin %q to be killed:\n%s", deadWithSidebarWin, winsAfterDeadSb)
	}

	// [P1-1b] Orphan `@curia-role=worker-sidebar` window (ONLY a live worker-sidebar pane left,
	// main pane already exited) MUST be marked DeadWindows and cleaned up on restore!
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "kill-window", "-t", saved3.String("local_window"))
	orphanSbWin := runIsolatedTmuxCmd(t, tmuxTmp, localSock,
		"new-window", "-d", "-t", "="+localSess+":", "-n", wantTab, "-P", "-F", "#{window_id}", "sleep", "60")
	orphanSbPane := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-panes", "-t", orphanSbWin, "-F", "#{pane_id}")
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "set-option", "-p", "-t", orphanSbPane, "@curia-role", "worker-sidebar")

	mgrInspect2 := d.workerManager()
	insp2 := mgrInspect2.Tmux.InspectSessionWindows(localSock, localSess)
	mgrInspect2.Shutdown()
	if insp2.LiveWindows[orphanSbWin] || !insp2.DeadWindows[orphanSbWin] {
		t.Fatalf("expected orphan worker-sidebar window %q in DeadWindows (not LiveWindows): %+v", orphanSbWin, insp2)
	}

	_ = d.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["scholarpedia"]["local_window"] = orphanSbWin
		return nil
	})
	time.Sleep(250 * time.Millisecond)
	if n := d.restoreRemoteViewTabs(context.Background(), ""); n != 1 {
		t.Fatalf("expected orphan worker-sidebar tab to be replaced (restored=1), got %d", n)
	}
	saved4, _ := d.Registry.Lookup("scholarpedia", false)
	if saved4 == nil || saved4.String("local_window") == "" || saved4.String("local_window") == orphanSbWin {
		t.Fatalf("expected fresh local_window replacing orphanSbWin %q, got %#v", orphanSbWin, saved4)
	}
	winsAfterOrphan := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-windows", "-t", "="+localSess, "-F", "#{window_id}|#{window_name}")
	if strings.Contains(winsAfterOrphan, orphanSbWin+"|") {
		t.Fatalf("expected orphan sidebar window %q to be killed:\n%s", orphanSbWin, winsAfterOrphan)
	}
	if got := activeWinOf(); got != focusWin {
		t.Fatalf("worker-sidebar replacement stole focus: got %q, want %q", got, focusWin)
	}

	// [P2-1] Registry re-check right before OpenRemoteViewTab: if worker becomes SHELVED, CLOSED,
	// or deleted between initial snapshot/remote check and OpenRemoteViewTab, skip without creating orphan tab!
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "kill-window", "-t", saved4.String("local_window"))
	for _, tc := range []struct {
		name   string
		mutate func(reg *registry.Registry)
	}{
		{
			name: "shelved-mid-restore",
			mutate: func(reg *registry.Registry) {
				reg.Workers["scholarpedia"]["status"] = "SHELVED"
			},
		},
		{
			name: "closed-mid-restore",
			mutate: func(reg *registry.Registry) {
				reg.Workers["scholarpedia"]["status"] = "CLOSED"
			},
		},
		{
			name: "deleted-mid-restore",
			mutate: func(reg *registry.Registry) {
				delete(reg.Workers, "scholarpedia")
			},
		},
	} {
		_ = d.Registry.Update(func(reg *registry.Registry) error {
			reg.Workers["scholarpedia"] = registry.Worker{
				"name":             "scholarpedia",
				"agent":            "claude",
				"host":             "syd-host",
				"host_alias":       "syd",
				"remote_session":   remoteSess,
				"remote_curia_bin": "/usr/local/bin/curia",
				"window":           remWin,
				"local_window":     "@9999",
				"status":           "PROGRESS",
			}
			return nil
		})
		hookCalled := false
		d.testBeforeRemoteViewOpen = func(wn string) {
			if wn == "scholarpedia" {
				hookCalled = true
				_ = d.Registry.Update(func(reg *registry.Registry) error {
					tc.mutate(reg)
					return nil
				})
			}
		}
		time.Sleep(250 * time.Millisecond)
		n := d.restoreRemoteViewTabs(context.Background(), "")
		d.testBeforeRemoteViewOpen = nil
		if !hookCalled {
			t.Fatalf("[%s] expected testBeforeRemoteViewOpen hook to fire", tc.name)
		}
		if n != 0 {
			t.Fatalf("[%s] expected 0 restored tabs when worker became inactive mid-restore, got %d", tc.name, n)
		}
		winsNow := runIsolatedTmuxCmd(t, tmuxTmp, localSock, "list-windows", "-t", "="+localSess, "-F", "#{window_id}|#{window_name}")
		if strings.Contains(winsNow, "|"+wantTab) {
			t.Fatalf("[%s] orphan mirror tab %q was created despite mid-restore state change:\n%s", tc.name, wantTab, winsNow)
		}
	}

	// Verify config toggle `auto_restore_remote_view: false` safely skips restoration.
	_ = d.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["scholarpedia"] = registry.Worker{
			"name":             "scholarpedia",
			"agent":            "claude",
			"host":             "syd-host",
			"host_alias":       "syd",
			"remote_session":   remoteSess,
			"remote_curia_bin": "/usr/local/bin/curia",
			"window":           remWin,
			"local_window":     "@9999",
			"status":           "PROGRESS",
		}
		return nil
	})
	writeCfg(false)
	time.Sleep(250 * time.Millisecond)
	if n := d.restoreRemoteViewTabs(context.Background(), ""); n != 0 {
		t.Fatalf("expected auto_restore_remote_view=false to restore 0 tabs, got %d", n)
	}
	// Verify missing local tmux session safely skips restoration.
	writeCfg(true)
	runIsolatedTmuxCmd(t, tmuxTmp, localSock, "kill-server")
	time.Sleep(250 * time.Millisecond)
	if n := d.restoreRemoteViewTabs(context.Background(), ""); n != 0 {
		t.Fatalf("expected missing local tmux session to safely restore 0 tabs, got %d", n)
	}
}
