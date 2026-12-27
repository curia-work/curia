package secretary

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
)

func TestValidateSecretaryAgentSlimming141A(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "claude", false},
		{"claude", "claude", false},
		{"CLAUDE", "claude", false},
		{"agy", "agy", false},
		{"direct", "", true},
		{"ttadk", "", true},
		{"ferry", "", true},
		{"unknown", "", true},
	} {
		got, err := ValidateSecretaryAgent(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ValidateSecretaryAgent(%q) expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("ValidateSecretaryAgent(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
}

func TestSilentGuardsAndTTL(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	// 1. Non-secretary env -> ignored.
	armed, err := MarkSilentFromEnv(SilentOptions{
		Home:   home,
		Getenv: func(string) string { return "" },
		Now:    func() time.Time { return now },
	})
	if err != nil || armed {
		t.Fatalf("expected non-secretary silent ignored, got armed=%v err=%v", armed, err)
	}

	// 2. Worker env -> ignored even if CURIA_SECRETARY is set.
	armed, err = MarkSilentFromEnv(SilentOptions{
		Home: home,
		Getenv: func(k string) string {
			if k == "CURIA_SECRETARY" {
				return "1"
			}
			if k == "CURIA_WORKER" {
				return "w1"
			}
			return ""
		},
		Now: func() time.Time { return now },
	})
	if err != nil || armed {
		t.Fatalf("expected worker silent ignored, got armed=%v err=%v", armed, err)
	}

	// 3. Subagent (conv != rootConv) -> ignored.
	armed, err = MarkSilentFromEnv(SilentOptions{
		Home: home,
		Getenv: func(k string) string {
			switch k {
			case "CURIA_SECRETARY":
				return "1"
			case "ANTIGRAVITY_CONVERSATION_ID":
				return "conv-sub"
			case "ANTIGRAVITY_ROOT_CONVERSATION_ID":
				return "conv-root"
			}
			return ""
		},
		Now: func() time.Time { return now },
	})
	if err != nil || armed {
		t.Fatalf("expected subagent silent ignored, got armed=%v err=%v", armed, err)
	}

	// 4. Valid root agy secretary with claimed turn event IDs.
	if err := os.WriteFile(filepath.Join(home, "events-turn.json"), []byte(`{"conv-root":[7,3,7]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	armed, err = MarkSilentFromEnv(SilentOptions{
		Home: home,
		Getenv: func(k string) string {
			switch k {
			case "CURIA_SECRETARY":
				return "1"
			case "ANTIGRAVITY_CONVERSATION_ID", "ANTIGRAVITY_ROOT_CONVERSATION_ID":
				return "conv-root"
			}
			return ""
		},
		Now: func() time.Time { return now },
	})
	if err != nil || !armed {
		t.Fatalf("expected root secretary silent armed, got armed=%v err=%v", armed, err)
	}

	// Wrong conv returns nil without deleting.
	if m := ReadSilent(home, "conv-other", now.Add(5*time.Second)); m != nil {
		t.Fatalf("expected nil for mismatched conv, got %+v", m)
	}
	// Matching conv within TTL returns deduplicated sorted claimed IDs.
	m := ReadSilent(home, "conv-root", now.Add(30*time.Second))
	if m == nil || m.Mode != "explicit" || len(m.ClaimedIDs) != 2 || m.ClaimedIDs[0] != 3 || m.ClaimedIDs[1] != 7 {
		t.Fatalf("unexpected silent marker: %+v", m)
	}
	// Past 120s TTL expires and clears marker.
	if m := ReadSilent(home, "conv-root", now.Add(125*time.Second)); m != nil {
		t.Fatalf("expected expired silent marker to return nil, got %+v", m)
	}
	if _, err := os.Stat(filepath.Join(home, AgySilentFile)); !os.IsNotExist(err) {
		t.Fatalf("expected expired silent marker file to be removed")
	}
}

func TestParseRemindWhen(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, loc)

	cases := []struct {
		in   string
		want time.Time
	}{
		{"15m", now.Add(15 * time.Minute).UTC()},
		{"2h", now.Add(2 * time.Hour).UTC()},
		{"1d", now.Add(24 * time.Hour).UTC()},
		{"30分钟后", now.Add(30 * time.Minute).UTC()},
		{"半小时后", now.Add(30 * time.Minute).UTC()},
		{"2小时后", now.Add(2 * time.Hour).UTC()},
		{"3天后", now.Add(72 * time.Hour).UTC()},
		{"in 45 minutes", now.Add(45 * time.Minute).UTC()},
		{"tomorrow 09:00", time.Date(2026, 12, 27, 9, 0, 0, 0, loc).UTC()},
		{"明天 09:30", time.Date(2026, 12, 27, 9, 30, 0, 0, loc).UTC()},
		{"后天 14:00", time.Date(2026, 12, 28, 14, 0, 0, 0, loc).UTC()},
		{"15:30", time.Date(2026, 12, 26, 15, 30, 0, 0, loc).UTC()},
	}
	for _, tc := range cases {
		got, err := ParseRemindWhen(tc.in, now)
		if err != nil {
			t.Fatalf("ParseRemindWhen(%q) unexpected error: %v", tc.in, err)
		}
		if !got.Equal(tc.want) {
			t.Fatalf("ParseRemindWhen(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
	if _, err := ParseRemindWhen("not-a-time", now); err == nil {
		t.Fatalf("expected error for invalid reminder time")
	}
}

func TestDashHeightsAndFocusToggle(t *testing.T) {
	eq := DashHeights(43, DashPanes, "")
	if len(eq) != 4 || eq[0] != 10 || eq[1] != 10 || eq[2] != 10 || eq[3] != 10 {
		t.Fatalf("unexpected equal heights: %v", eq)
	}
	foc := DashHeights(43, DashPanes, "queue")
	if len(foc) != 4 || foc[0] != 1 || foc[1] != 37 || foc[2] != 1 || foc[3] != 1 {
		t.Fatalf("unexpected focused heights: %v", foc)
	}
	if small := DashHeights(5, DashPanes, ""); small != nil {
		t.Fatalf("expected nil for too-small height, got %v", small)
	}
}

func TestRunClaudeAndAgySecretaryLifecycle(t *testing.T) {
	// Test A: Claude secretary run -> writes settings, prompt, queue, detaches wake-all & reminders,
	// detaches shelve-all on normal exit, skips shelve-all on deliberate restart.
	home := t.TempDir()
	fakeBin := t.TempDir()
	fakeClaude := filepath.Join(fakeBin, "claude")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","secretary_agent":"claude","tmux_session":"curia-test"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	var detached []string
	var spawnedArgv []string
	ctrl := NewController(home)
	ctrl.Out = &bytes.Buffer{}
	ctrl.ErrOut = &bytes.Buffer{}
	ctrl.LookPathFn = func(name string) (string, error) {
		if name == "claude" {
			return fakeClaude, nil
		}
		return "", errors.New("not found")
	}
	ctrl.DetachJobFn = func(job string, runPID int) error {
		detached = append(detached, job)
		return nil
	}
	ctrl.SpawnChildFn = func(argv []string, env []string, dir string) (int, error) {
		spawnedArgv = append([]string(nil), argv...)
		return 0, nil
	}

	// Without SkipPaneGuard and outside tmux, Run must refuse!
	if err := ctrl.Run(RunOptions{}); err == nil || !strings.Contains(err.Error(), "secretary's pane") {
		t.Fatalf("expected foreign-pane guard error, got %v", err)
	}

	// Normal run with SkipPaneGuard succeeds, detaches wake-all/reminders/shelve-all, and cleans up run.pid on exit.
	if err := ctrl.Run(RunOptions{SkipPaneGuard: true, New: true, ExtraArgs: []string{"--verbose"}}); err != nil {
		t.Fatalf("Run claude failed: %v", err)
	}
	if fileExists(filepath.Join(home, "run.pid")) {
		t.Fatalf("expected run.pid cleaned up on normal Run exit")
	}
	if !fileExists(filepath.Join(home, "secretary-settings.json")) {
		t.Fatalf("expected secretary-settings.json written")
	}
	if !fileExists(filepath.Join(home, "secretary-prompt.md")) {
		t.Fatalf("expected secretary-prompt.md written")
	}
	if !fileExists(filepath.Join(home, "queue.md")) {
		t.Fatalf("expected queue.md seeded")
	}
	if strings.Join(detached, ",") != "wake-all,reminders,shelve-all" {
		t.Fatalf("unexpected detached jobs: %v", detached)
	}
	joinedArgv := strings.Join(spawnedArgv, " ")
	if !strings.Contains(joinedArgv, "--settings") || !strings.Contains(joinedArgv, "--verbose") {
		t.Fatalf("unexpected spawned claude argv: %v", spawnedArgv)
	}

	// Deliberate restart must skip shelve-all!
	detached = nil
	if err := os.WriteFile(filepath.Join(home, "restarting"), []byte("9999999999.0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Run(RunOptions{SkipPaneGuard: true, New: true}); err != nil {
		t.Fatalf("Run claude restart failed: %v", err)
	}
	if strings.Join(detached, ",") != "wake-all,reminders" {
		t.Fatalf("deliberate restart should skip shelve-all, got: %v", detached)
	}

	// Test B: Agy secretary run -> installs hooks.json, seeds GEMINI.md, migrates alerts -> events,
	// writes and cleans up agy-secretary-state.json.
	agyHome := t.TempDir()
	agyData := t.TempDir()
	agyCfg := t.TempDir()
	if err := os.WriteFile(filepath.Join(agyData, "antigravity-oauth-token"), []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyHome, "config.json"), []byte(`{"language":"en","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(agyHome, "alerts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyHome, "alerts", "1.txt"), []byte("migrated alert payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeAgy := filepath.Join(fakeBin, "agy")
	if err := os.WriteFile(fakeAgy, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var sawStateDuringRun bool
	agyCtrl := NewController(agyHome)
	agyCtrl.Out = &bytes.Buffer{}
	agyCtrl.ErrOut = &bytes.Buffer{}
	agyCtrl.GetenvFn = func(k string) string {
		switch k {
		case "AGY_DATA_DIR":
			return agyData
		case "AGY_CONFIG_DIR":
			return agyCfg
		}
		return ""
	}
	agyCtrl.LookPathFn = func(name string) (string, error) {
		if name == "agy" {
			return fakeAgy, nil
		}
		return "", errors.New("not found")
	}
	agyCtrl.DetachJobFn = func(job string, runPID int) error { return nil }
	agyCtrl.SpawnChildFn = func(argv []string, env []string, dir string) (int, error) {
		sawStateDuringRun = fileExists(filepath.Join(agyHome, AgySecStateFile))
		return 0, nil
	}

	if err := agyCtrl.Run(RunOptions{SkipPaneGuard: true, New: true}); err != nil {
		t.Fatalf("Run agy failed: %v", err)
	}
	if !sawStateDuringRun {
		t.Fatalf("expected agy-secretary-state.json while agy child ran")
	}
	if fileExists(filepath.Join(agyHome, AgySecStateFile)) {
		t.Fatalf("expected agy-secretary-state.json removed on exit")
	}
	if !fileExists(filepath.Join(agyHome, "GEMINI.md")) {
		t.Fatalf("expected GEMINI.md seeded")
	}
	if !fileExists(filepath.Join(agyCfg, "hooks.json")) {
		t.Fatalf("expected agy hooks.json installed")
	}
	// Verify migrated alert landed in UMB!
	st, err := umb.Open(agyHome)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := st.ListEvents("secretary", []string{"new"}, 0, 10)
	_ = st.Close()
	if err != nil || len(evs) != 1 || !strings.Contains(evs[0].Text, "migrated alert payload") {
		t.Fatalf("expected alert migrated to UMB event, got evs=%+v err=%v", evs, err)
	}
	// Migrate back to Claude alerts.
	if moved := agyCtrl.EventsToAlerts(); moved != 1 {
		t.Fatalf("EventsToAlerts moved=%d, want 1", moved)
	}
}

func TestIsolatedTmuxStartDashboardAndWindowOrder(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tmuxTmp := t.TempDir()
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	home := t.TempDir()
	sock := "curia-sec-test"
	sess := "curia-sec"
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","tmux_session":"`+sess+`","tmux_socket":"`+sock+`","dashboard":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Use a harmless stub binary for SelfBin so tmux panes stay alive briefly without starting claude.
	stubBin := filepath.Join(t.TempDir(), "curia")
	if err := os.WriteFile(stubBin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctrl := NewController(home)
	ctrl.SelfBin = stubBin
	ctrl.Out = &bytes.Buffer{}
	ctrl.ErrOut = &bytes.Buffer{}
	t.Cleanup(func() {
		_, _ = ctrl.Tmux.Run("kill-server")
	})

	if err := ctrl.Start(StartOptions{Detach: true}); err != nil {
		t.Fatalf("Start -d failed: %v", err)
	}
	if !ctrl.Tmux.HasSession(sess) {
		t.Fatalf("expected tmux session %q to exist", sess)
	}
	secPane := ctrl.Tmux.SecretaryPane(sess)
	if secPane == "" {
		t.Fatalf("expected non-empty secretary pane")
	}
	if got := strings.TrimSpace(ctrl.Tmux.RunQuiet("show-options", "-t", "="+sess+":", "-qv", "@resurrect-skip")); got != "on" {
		t.Fatalf("expected @resurrect-skip=on, got %q", got)
	}
	hooksOut := ctrl.Tmux.RunQuiet("show-hooks", "-t", "="+sess+":")
	if !strings.Contains(hooksOut, "client-resized") || !strings.Contains(hooksOut, "client-attached") || !strings.Contains(hooksOut, "CURIA_HOME=") {
		t.Fatalf("expected client-resized/client-attached hooks with CURIA_HOME, got %q", hooksOut)
	}

	// Resize window wide enough (>=110 cols, 48 rows) and arrange dashboard -> 1 secretary + 4 dashboard panes!
	_, _ = ctrl.Tmux.Run("resize-window", "-t", "="+sess+":secretary", "-x", "160", "-y", "48")
	if err := ctrl.ArrangeDashboard(sess); err != nil {
		t.Fatalf("ArrangeDashboard failed: %v", err)
	}
	panes := ctrl.Tmux.WindowPanes("=" + sess + ":secretary")
	if len(panes) != 5 {
		t.Fatalf("expected 5 panes (secretary + 4 dashboard), got %d: %+v", len(panes), panes)
	}

	// Focus toggle on "queue", then toggle back to equal.
	if nxt := ctrl.ToggleDashboardFocus("queue", secPane); nxt != "queue" {
		t.Fatalf("expected focus=queue, got %q", nxt)
	}
	if nxt := ctrl.ToggleDashboardFocus("queue", secPane); nxt != "" {
		t.Fatalf("expected second toggle to restore equal focus, got %q", nxt)
	}
}

func TestWatchdogHealthStaleDNDAndDialogs(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","stale_days":7,"idle_ask_minutes":[5,15]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. WatchdogHealth survives fault and emits recovery alert.
	var alerts []string
	h := NewWatchdogHealth(home)
	h.AlertFn = func(text string) error {
		alerts = append(alerts, text)
		return nil
	}
	if ok := h.Check("reminders", func() error { return errors.New("ENOSPC") }); ok {
		t.Fatalf("expected Check to report failure")
	}
	h.Publish(1234)
	if len(alerts) != 1 || !strings.Contains(alerts[0], "ENOSPC") {
		t.Fatalf("expected failure alert, got %v", alerts)
	}
	if ok := h.Check("reminders", func() error { return nil }); !ok {
		t.Fatalf("expected Check recovery")
	}
	h.Publish(1234)
	if len(alerts) != 2 || !strings.Contains(alerts[1], "recovered") {
		t.Fatalf("expected recovery alert, got %v", alerts)
	}

	// 2. DND toggle.
	ctrl := NewController(home)
	line, err := ctrl.SetDND("on")
	if err != nil || !strings.Contains(line, "on") {
		t.Fatalf("SetDND on: %q %v", line, err)
	}
	if on, _ := ctrl.DNDStatus(); !on {
		t.Fatalf("expected DND on")
	}
	line, err = ctrl.SetDND("off")
	if err != nil || !strings.Contains(line, "off") {
		t.Fatalf("SetDND off: %q %v", line, err)
	}

	// 3. Stale detection for closed archived worker + dedup via stale.json.
	qStore := queue.NewStore(home)
	if _, err := qStore.AddQueueItem("Should we drop old flag?", queue.AddQueueOptions{Worker: "oldw"}); err != nil {
		t.Fatal(err)
	}
	histDir := filepath.Join(home, "history", "2026-12")
	if err := os.MkdirAll(histDir, 0o755); err != nil {
		t.Fatal(err)
	}
	histFile := "---\nworker: \"oldw\"\narchived: \"2026-12-30T10:00:00+00:00\"\nproject: \"/tmp\"\n---\nDone.\n"
	if err := os.WriteFile(filepath.Join(histDir, "2026-12-30-oldw.md"), []byte(histFile), 0o644); err != nil {
		t.Fatal(err)
	}
	found := ctrl.StaleItems()
	if len(found) != 1 || found[0].Tag != "oldw" || found[0].Reasons[0].Key != "closed" {
		t.Fatalf("expected stale closed-worker finding, got %+v", found)
	}
	var staleAlerts []string
	eng := hooks.NewEngine(home)
	eng.RaiseAlertFn = func(text, _ string) { staleAlerts = append(staleAlerts, text) }
	if n := ctrl.CheckStale(eng); n != 1 || len(staleAlerts) != 1 {
		t.Fatalf("expected 1 fresh stale alert, got n=%d alerts=%d", n, len(staleAlerts))
	}
	// Second CheckStale deduplicates already-alerted reason!
	if n := ctrl.CheckStale(eng); n != 0 || len(staleAlerts) != 1 {
		t.Fatalf("expected 0 duplicate stale alerts, got n=%d alerts=%d", n, len(staleAlerts))
	}

	// 4. CheckStuckDialogs auto-mutes own-workspace trust dialog and alerts on permission dialog.
	workDir := filepath.Join(home, "work", "w-trust")
	_ = os.MkdirAll(workDir, 0o755)
	_ = registry.New(home).Update(func(r *registry.Registry) error {
		r.Workers["w-trust"] = registry.Worker{"status": "STARTING", "agent": "agy", "window": "@1", "dir": workDir}
		r.Workers["w-perm"] = registry.Worker{"status": "PROGRESS", "agent": "claude", "window": "@2", "dir": "/other/repo"}
		return nil
	})
	var sentKeys []string
	ctrl.Tmux = &TmuxRunner{
		RunFn: func(args ...string) (string, error) {
			if len(args) > 0 && args[0] == "list-windows" {
				return "@1\n@2\n", nil
			}
			if len(args) >= 3 && args[0] == "capture-pane" {
				target := args[len(args)-1]
				if args[len(args)-2] == "-S" {
					target = args[len(args)-3]
				}
				if target == "@1" {
					return "Accessing workspace: " + workDir + "\nDo you trust the files in this folder?\n❯ 1. Yes, I trust this folder\n  2. No, exit\nEnter to confirm\n", nil
				}
				return "Do you want to proceed?\nBash(rm -rf build)\n❯ 1. Yes\n  2. No\n", nil
			}
			if len(args) >= 4 && args[0] == "send-keys" {
				sentKeys = append(sentKeys, args[2]+":"+args[3])
				return "", nil
			}
			return "", nil
		},
	}
	var diagAlerts []string
	eng.RaiseAlertFn = func(text, _ string) { diagAlerts = append(diagAlerts, text) }
	muted, stuck := ctrl.CheckStuckDialogs(eng)
	if len(muted) != 1 || muted[0] != "w-trust" {
		t.Fatalf("expected w-trust auto-muted, got muted=%v sentKeys=%v", muted, sentKeys)
	}
	if len(stuck) != 1 || stuck[0] != "w-perm" || len(diagAlerts) != 1 {
		t.Fatalf("expected w-perm stuck alert, got stuck=%v alerts=%v", stuck, diagAlerts)
	}
}

func TestInitDoctorConfigAndReview(t *testing.T) {
	home := t.TempDir()
	var out bytes.Buffer
	ctrl := NewController(home)
	ctrl.Out = &out
	ctrl.ErrOut = &bytes.Buffer{}
	ctrl.LookPathFn = func(name string) (string, error) {
		switch name {
		case "tmux", "git", "agy":
			return "/usr/bin/" + name, nil
		default:
			return "", errors.New("not found")
		}
	}

	res, err := ctrl.Init(InitOptions{NonInteractive: true, JSON: true})
	if err != nil || !res.OK || !res.ConfigCreated || !res.WorkDirCreated {
		t.Fatalf("Init failed: res=%+v err=%v", res, err)
	}

	// Doctor succeeds with zero python3!
	out.Reset()
	doc, err := ctrl.Doctor(true)
	if err != nil || !doc.OK || !doc.Ready {
		t.Fatalf("Doctor failed: doc=%+v err=%v", doc, err)
	}
	if _, hasPy := doc.Tools["python3"]; hasPy {
		t.Fatalf("Doctor must not require python3 in tools")
	}

	// Config set/get/unset/validate + #141 A validation.
	if err := ctrl.SetConfigKey("secretary_agent", "direct"); err == nil {
		t.Fatalf("expected SetConfigKey to reject deprecated secretary_agent=direct")
	}
	if err := ctrl.SetConfigKey("secretary_agent", "agy"); err != nil {
		t.Fatalf("SetConfigKey agy: %v", err)
	}
	if err := ctrl.SetConfigKey("nested.flag", ParseTypedValue("true")); err != nil {
		t.Fatalf("SetConfigKey nested.flag: %v", err)
	}
	v, ok, err := ctrl.GetConfigKey("nested.flag")
	if err != nil || !ok || v != true {
		t.Fatalf("GetConfigKey nested.flag = (%v, %v, %v)", v, ok, err)
	}
	if removed, err := ctrl.UnsetConfigKey("nested.flag"); err != nil || !removed {
		t.Fatalf("UnsetConfigKey nested.flag = (%v, %v)", removed, err)
	}
	if probs := ctrl.ValidateConfig(); len(probs) != 0 {
		t.Fatalf("expected valid config, got %v", probs)
	}

	// Review brief substitution.
	date, brief, err := ctrl.BuildReviewBrief()
	if err != nil || date == "" || !strings.Contains(brief, date) || strings.Contains(brief, "{{DATE}}") {
		t.Fatalf("BuildReviewBrief unexpected: date=%q err=%v brief=%q", date, err, brief)
	}

	// Ensure config.Load reads updated secretary_agent.
	if cfg := config.Load(home); cfg.SecretaryAgent != "agy" {
		t.Fatalf("expected SecretaryAgent=agy, got %q", cfg.SecretaryAgent)
	}

	// Verify RunWatchdogOnce runs cleanly with zero errors.
	rep := ctrl.RunWatchdogOnce(context.Background())
	_ = json.NewEncoder(&bytes.Buffer{}).Encode(rep)
}

func TestRenderPromptRealSecretaryMDNestedConditionals(t *testing.T) {
	realPromptBytes, err := os.ReadFile(filepath.Join("..", "..", "prompts", "secretary.md"))
	if err != nil {
		t.Fatalf("read real prompts/secretary.md: %v", err)
	}
	rawPrompt := string(realPromptBytes)

	// Case 1: Only agy available (delegate=true, agy=true, codex=false, cursor=false, ttadk=false, ferry=false).
	home1 := t.TempDir()
	agyData := t.TempDir()
	if err := os.WriteFile(filepath.Join(agyData, "antigravity-oauth-token"), []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrl1 := NewController(home1)
	ctrl1.GetenvFn = func(k string) string {
		if k == "AGY_DATA_DIR" {
			return agyData
		}
		return ""
	}
	ctrl1.LookPathFn = func(bin string) (string, error) {
		if bin == "agy" {
			return "/usr/bin/agy", nil
		}
		return "", errors.New("not found")
	}
	rendered1 := ctrl1.RenderPrompt(rawPrompt, "agy")
	for _, leftover := range []string{"<!-- if ", "<!-- else -->", "<!-- end ", "<!-- endif"} {
		if strings.Contains(rendered1, leftover) {
			t.Fatalf("case 1 left unexpanded conditional tag %q in rendered secretary.md", leftover)
		}
	}
	if !strings.Contains(rendered1, "--agent agy") {
		t.Fatalf("case 1 missing enabled --agent agy block")
	}
	for _, forbidden := range []string{"--agent ttadk", "--agent codex", "--agent cursor", "Ferry 上的 Claude worker", "这台机器上没有可用的外部 agent worker", "Cursor HTTP/1 WARNING"} {
		if strings.Contains(rendered1, forbidden) {
			t.Fatalf("case 1 leaked disabled section %q", forbidden)
		}
	}

	// Case 2: No external delegate engines available (delegate=false -> must take <!-- else --> branch and never leak inner cursor/agy).
	ctrl2 := NewController(t.TempDir())
	ctrl2.LookPathFn = func(string) (string, error) { return "", errors.New("not found") }
	rendered2 := ctrl2.RenderPrompt(rawPrompt, "claude")
	for _, leftover := range []string{"<!-- if ", "<!-- else -->", "<!-- end ", "<!-- endif"} {
		if strings.Contains(rendered2, leftover) {
			t.Fatalf("case 2 left unexpanded conditional tag %q in rendered secretary.md", leftover)
		}
	}
	if !strings.Contains(rendered2, "这台机器上没有可用的外部 agent worker") {
		t.Fatalf("case 2 missing <!-- else --> branch when delegate=false")
	}
	for _, forbidden := range []string{"--agent agy", "--agent cursor", "--agent codex", "Cursor HTTP/1 WARNING", "汇报走通知通道"} {
		if strings.Contains(rendered2, forbidden) {
			t.Fatalf("case 2 leaked disabled delegate section %q", forbidden)
		}
	}

	// Case 3: Generic <!-- endif --> and nested inactive parent with active child.
	nested := "top\n<!-- if outer -->\nOUTER\n<!-- if inner -->\nINNER\n<!-- endif -->\n<!-- else -->\nELSE_OUTER\n<!-- end outer -->\nbottom\n"
	gotA := evalPromptConditionals(nested, map[string]bool{"outer": false, "inner": true})
	if gotA != "top\nELSE_OUTER\nbottom\n" {
		t.Fatalf("nested outer=false,inner=true got %q", gotA)
	}
	gotB := evalPromptConditionals(nested, map[string]bool{"outer": true, "inner": true})
	if gotB != "top\nOUTER\nINNER\nbottom\n" {
		t.Fatalf("nested outer=true,inner=true got %q", gotB)
	}
}

func TestPermissions0700DirsAnd0600FilesBaseline(t *testing.T) {
	home := filepath.Join(t.TempDir(), "curia-home")
	ctrl := NewController(home)
	ctrl.Out = &bytes.Buffer{}
	ctrl.ErrOut = &bytes.Buffer{}
	ctrl.LookPathFn = func(string) (string, error) { return "", errors.New("not found") }

	if _, err := ctrl.Init(InitOptions{NonInteractive: true, JSON: true}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := ctrl.SetConfigKey("language", "en"); err != nil {
		t.Fatalf("SetConfigKey: %v", err)
	}
	if _, err := ctrl.SetDND("on"); err != nil {
		t.Fatalf("SetDND: %v", err)
	}
	if err := MarkSilent(home, SilentMarker{Mode: "explicit", Conv: "c1"}); err != nil {
		t.Fatalf("MarkSilent: %v", err)
	}
	if err := ctrl.RecordSecretarySession("sess-1"); err != nil {
		t.Fatalf("RecordSecretarySession: %v", err)
	}
	if _, err := ctrl.WriteSecretaryPrompt("agy"); err != nil {
		t.Fatalf("WriteSecretaryPrompt: %v", err)
	}
	ctrl.EnsureAgyGeminiMD()
	if err := ctrl.UpdateAgySecretaryState(AgySecretaryState{PID: 1, Status: "idle"}); err != nil {
		t.Fatalf("UpdateAgySecretaryState: %v", err)
	}
	wh := NewWatchdogHealth(home)
	wh.Publish(1)

	checkMode := func(p string, want os.FileMode) {
		t.Helper()
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if got := st.Mode().Perm(); got != want {
			t.Fatalf("%s perm = %#o, want %#o", p, got, want)
		}
	}

	checkMode(home, 0o700)
	checkMode(filepath.Join(home, "work"), 0o700)
	for _, fname := range []string{
		"config.json",
		"init-state.json",
		"dnd",
		AgySilentFile,
		"secretary.session",
		"secretary-prompt.md",
		"GEMINI.md",
		AgySecStateFile,
		CheckerStateFile,
	} {
		checkMode(filepath.Join(home, fname), 0o600)
	}
}

func TestStartRespawnsDeadSecretaryPane(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","tmux_session":"curia-dead-test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrl := NewController(home)
	var respawnCalled bool
	ctrl.Tmux.RunFn = func(args ...string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "has-session"):
			return "", nil
		case strings.Contains(joined, "list-panes"):
			return "%0|secretary|0|curia run\n", nil
		case strings.Contains(joined, "#{pane_dead}"):
			return "1\n", nil
		case strings.Contains(joined, "respawn-pane"):
			respawnCalled = true
			return "", nil
		default:
			return "", nil
		}
	}
	if err := ctrl.Start(StartOptions{Detach: true, Host: "tmux"}); err != nil {
		t.Fatalf("Start with dead pane failed: %v", err)
	}
	if !respawnCalled {
		t.Fatalf("expected Controller.Start to respawn dead secretary pane (pane_dead=1)")
	}
}

func TestRunClaudeSecretaryUnconditionallyFlushesUMBEventsToAlerts(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"claude"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed an unread UMB event directly (without any agy state file).
	st, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := st.Publish("offline user prompt for claude", umb.PublishOptions{
		Source:     "user:workbench",
		Target:     "secretary",
		Kind:       "user_message",
		WakePolicy: "immediate",
	})
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}

	ctrl := NewController(home)
	ctrl.LookPathFn = func(bin string) (string, error) { return "/usr/bin/" + bin, nil }
	ctrl.DetachJobFn = func(string, int) error { return nil }
	var alertsAtChildStart []string
	ctrl.SpawnChildFn = func(argv, env []string, dir string) (int, error) {
		entries, _ := os.ReadDir(filepath.Join(home, "alerts"))
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".txt") {
				b, _ := os.ReadFile(filepath.Join(home, "alerts", e.Name()))
				alertsAtChildStart = append(alertsAtChildStart, string(b))
			}
		}
		return 0, nil
	}

	if err := ctrl.Run(RunOptions{SkipPaneGuard: true, SecretaryAgent: "claude"}); err != nil {
		t.Fatalf("Run claude secretary failed: %v", err)
	}
	if len(alertsAtChildStart) != 1 || !strings.Contains(alertsAtChildStart[0], "offline user prompt for claude") {
		t.Fatalf("expected runClaudeSecretary to flush unread UMB event into alerts/*.txt, got %+v", alertsAtChildStart)
	}

	// Verify event was marked acked so a second EventsToAlerts() does NOT duplicate it.
	if dup := ctrl.EventsToAlerts(); dup != 0 {
		t.Fatalf("expected 0 duplicated alerts on second EventsToAlerts, got %d (ev=%d)", dup, ev.ID)
	}
}
