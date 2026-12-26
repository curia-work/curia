package secretary

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
)

func TestTrustDialogGuardLocalAndRemoteExactMatchDebounceAndReject(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	localAgyDir := filepath.Join(home, "work", "w-agy")
	localClaudeDir := filepath.Join(home, "work", "w-claude")
	localMismatchDir := filepath.Join(home, "work", "w-mismatch")
	for _, d := range []string{localAgyDir, localClaudeDir, localMismatchDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 12, 27, 3, 0, 0, 0, time.UTC)
	if err := registry.New(home).Update(func(r *registry.Registry) error {
		r.Workers["w-agy"] = registry.Worker{
			"status":     "STARTING",
			"agent":      "agy",
			"window":     "@1",
			"dir":        localAgyDir,
			"started_at": now.Format(time.RFC3339),
		}
		r.Workers["w-claude"] = registry.Worker{
			"status":     "STARTING",
			"agent":      "claude",
			"window":     "@2",
			"dir":        localClaudeDir,
			"started_at": now.Format(time.RFC3339),
		}
		r.Workers["w-mismatch"] = registry.Worker{
			"status":     "STARTING",
			"agent":      "agy",
			"window":     "@3",
			"dir":        localMismatchDir,
			"started_at": now.Format(time.RFC3339),
		}
		r.Workers["w-bash"] = registry.Worker{
			"status":     "PROGRESS",
			"agent":      "claude",
			"window":     "@4",
			"dir":        localClaudeDir,
			"started_at": now.Format(time.RFC3339),
		}
		r.Workers["w-rem-ok"] = registry.Worker{
			"status":     "STARTING",
			"agent":      "agy",
			"host":       "gpu-box",
			"window":     "@10",
			"dir":        "/home/dev/.curia-remote/work/w-rem-ok",
			"started_at": now.Format(time.RFC3339),
		}
		r.Workers["w-rem-bad"] = registry.Worker{
			"status":     "STARTING",
			"agent":      "agy",
			"host":       "gpu-box",
			"window":     "@11",
			"dir":        "/home/dev/.curia-remote/work/w-rem-bad",
			"started_at": now.Format(time.RFC3339),
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	localScreens := map[string]string{
		"@1": "Accessing workspace:\n" + localAgyDir + "\nDo you trust the contents of this project?\n> 1. Yes, I trust this folder\n  2. No, exit\n↑/↓ Navigate · enter Confirm\n",
		"@2": "Accessing workspace: " + localClaudeDir + "\nDo you trust the files in this folder?\n❯ 1. Yes, I trust this folder\n  2. No, exit\nEnter to confirm · Esc to cancel\n",
		// Prefix attack: w-mismatch-evil != w-mismatch!
		"@3": "Accessing workspace:\n" + localMismatchDir + "-evil\nDo you trust the contents of this project?\n> 1. Yes, I trust this folder\n  2. No, exit\n↑/↓ Navigate · enter Confirm\n",
		"@4": "Do you want to proceed?\nBash(cat ~/.ssh/id_rsa)\n❯ 1. Yes\n  2. No\nEnter to confirm\n",
	}
	remoteScreens := map[string]string{
		"@10": "Accessing workspace:\n~/.curia-remote/work/w-rem-ok\nDo you trust the contents of this project?\n> 1. Yes, I trust this folder\n  2. No, exit\n↑/↓ Navigate · enter Confirm\n",
		"@11": "Accessing workspace:\n/etc/ssh\nDo you trust the contents of this project?\n> 1. Yes, I trust this folder\n  2. No, exit\n↑/↓ Navigate · enter Confirm\n",
	}

	var localSent []string
	var remoteSent []string
	ctrl := NewController(home)
	ctrl.NowFn = func() time.Time { return now }
	ctrl.TrustDebounceWindow = 15 * time.Second
	ctrl.TrustMaxAutoAttempts = 2
	ctrl.Tmux = &TmuxRunner{
		RunFn: func(args ...string) (string, error) {
			if len(args) > 0 && args[0] == "list-windows" {
				if strings.Contains(strings.Join(args, " "), "pane_dead") {
					return "@1|w-agy|0|0\n@2|w-claude|0|0\n@3|w-mismatch|0|0\n@4|w-bash|0|0\n", nil
				}
				return "@1\n@2\n@3\n@4\n", nil
			}
			if len(args) >= 3 && args[0] == "capture-pane" {
				target := args[len(args)-1]
				if args[len(args)-2] == "-S" {
					target = args[len(args)-3]
				}
				return localScreens[target], nil
			}
			if len(args) >= 4 && args[0] == "send-keys" {
				localSent = append(localSent, args[2]+":"+strings.Join(args[3:], ","))
				return "", nil
			}
			return "", nil
		},
	}
	ctrl.RemoteCapturePaneFn = func(_ context.Context, w registry.Worker, _ int) (string, error) {
		return remoteScreens[w.String("window")], nil
	}
	ctrl.RemoteSendKeysFn = func(_ context.Context, w registry.Worker, keys ...string) error {
		remoteSent = append(remoteSent, w.String("host")+":"+w.String("window")+":"+strings.Join(keys, ","))
		return nil
	}

	var alerts []string
	eng := hooks.NewEngine(home)
	eng.RaiseAlertFn = func(text, _ string) { alerts = append(alerts, text) }

	// Pass 1:
	// - w-agy (local exact) -> Enter
	// - w-claude (local exact) -> 1,Enter
	// - w-rem-ok (remote exact ~/ match) -> Enter
	// - w-mismatch (prefix bypass) -> REJECTED & [curia 异常] alert!
	// - w-rem-bad (/etc/ssh) -> REJECTED & [curia 异常] alert!
	// - w-bash (Bash command) -> REJECTED & [curia 异常] alert!
	muted, stuck := ctrl.CheckStuckDialogs(eng)
	if strings.Join(muted, ",") != "w-agy,w-claude,w-rem-ok" {
		t.Fatalf("unexpected autoMuted=%v (localSent=%v remoteSent=%v)", muted, localSent, remoteSent)
	}
	if strings.Join(stuck, ",") != "w-bash,w-mismatch,w-rem-bad" {
		t.Fatalf("unexpected stuck=%v", stuck)
	}
	if strings.Join(localSent, "|") != "@1:Enter|@2:1,Enter" {
		t.Fatalf("unexpected localSent=%v", localSent)
	}
	if strings.Join(remoteSent, "|") != "gpu-box:@10:Enter" {
		t.Fatalf("unexpected remoteSent=%v", remoteSent)
	}
	if len(alerts) != 3 {
		t.Fatalf("expected 3 immediate [curia 异常] alerts, got %d: %v", len(alerts), alerts)
	}
	for _, a := range alerts {
		if !strings.Contains(a, "[curia 异常]") {
			t.Fatalf("expected [curia 异常] prefix in alert, got %q", a)
		}
	}

	// Verify lifecycle.log captured both [trust-auto] and [trust-reject] entries.
	logBytes, err := os.ReadFile(filepath.Join(home, "lifecycle.log"))
	if err != nil {
		t.Fatalf("read lifecycle.log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "[trust-auto]") || !strings.Contains(logText, "[trust-reject]") {
		t.Fatalf("expected [trust-auto] and [trust-reject] in lifecycle.log:\n%s", logText)
	}

	// Pass 2 (5 seconds later, within 15s debounce): MUST NOT double-send keys!
	now = now.Add(5 * time.Second)
	localSent = nil
	remoteSent = nil
	muted2, _ := ctrl.CheckStuckDialogs(eng)
	if len(muted2) != 0 || len(localSent) != 0 || len(remoteSent) != 0 {
		t.Fatalf("expected debounced 2nd tick to send zero keys, got muted=%v local=%v remote=%v", muted2, localSent, remoteSent)
	}

	// Pass 3 (after debounce expires): second attempt allowed; Pass 4 (after maxAttempts=2): escalates to alert instead of looping.
	now = now.Add(20 * time.Second)
	muted3, _ := ctrl.CheckStuckDialogs(eng)
	if len(muted3) != 3 {
		t.Fatalf("expected 2nd attempt after debounce, got %v", muted3)
	}
	now = now.Add(20 * time.Second)
	localSent = nil
	remoteSent = nil
	alertsBefore := len(alerts)
	muted4, _ := ctrl.CheckStuckDialogs(eng)
	if len(muted4) != 0 || len(localSent) != 0 || len(remoteSent) != 0 {
		t.Fatalf("expected maxAttempts guard to stop auto-sending, got muted=%v local=%v remote=%v", muted4, localSent, remoteSent)
	}
	if len(alerts) <= alertsBefore {
		t.Fatalf("expected escalation alert when trust dialog persists past maxAttempts")
	}
}

func TestRunWatchdogOnceDetectsRemoteVanishedWindowAndStartingStall(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	if err := registry.New(home).Update(func(r *registry.Registry) error {
		r.Workers["rem-gone"] = registry.Worker{
			"status":     "STARTING",
			"agent":      "agy",
			"host":       "dev-remote",
			"window":     "@77",
			"dir":        "/home/dev/.curia-remote/work/rem-gone",
			"started_at": t0.Format(time.RFC3339),
		}
		r.Workers["loc-stuck"] = registry.Worker{
			"status":     "STARTING",
			"agent":      "agy",
			"window":     "@88",
			"dir":        filepath.Join(home, "work", "loc-stuck"),
			"started_at": t0.Format(time.RFC3339),
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ctrl := NewController(home)
	ctrl.NowFn = func() time.Time { return t0.Add(4 * time.Minute) }
	ctrl.Tmux = &TmuxRunner{
		RunFn: func(args ...string) (string, error) {
			if len(args) > 0 && args[0] == "list-windows" {
				return "@88|loc-stuck|0|0\n", nil
			}
			return "", nil
		},
	}
	ctrl.RemoteListWindowsFn = func(_ context.Context, _ registry.Worker) (string, string) {
		return "@1|other|0|0\n", ""
	}
	ctrl.RemoteCapturePaneFn = func(_ context.Context, _ registry.Worker, _ int) (string, error) {
		return "", errors.New("can't find window")
	}

	rep := ctrl.RunWatchdogOnce(context.Background())
	if rep.WindowAlerts != 1 {
		t.Fatalf("expected 1 remote window alert, got %+v", rep)
	}
	if len(rep.StalledWorkers) != 1 || rep.StalledWorkers[0] != "loc-stuck" {
		t.Fatalf("expected loc-stuck in StalledWorkers after 4m STARTING, got %+v", rep.StalledWorkers)
	}

	st, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	evs, _ := st.ListEvents("secretary", nil, 0, 20)
	if len(evs) < 2 {
		t.Fatalf("expected >= 2 urgent UMB alerts (remote vanished + STARTING 3m stall), got %d", len(evs))
	}
}

func TestDiskHygieneReadOnlyDoctorAndStale(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	backupsDir := filepath.Join(home, "backups")
	workDir := filepath.Join(home, "work")
	if err := os.MkdirAll(backupsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Old backup (> 7 days, small) -> flagged.
	oldBackup := filepath.Join(backupsDir, "old-snap")
	if err := os.MkdirAll(oldBackup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldBackup, "data.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(oldBackup, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 2. Oversized recent backup (> threshold) -> flagged.
	hugeBackup := filepath.Join(backupsDir, "huge-snap")
	if err := os.MkdirAll(hugeBackup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hugeBackup, "blob.bin"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(hugeBackup, now, now)

	// 3. Fresh small backup -> NOT flagged.
	freshBackup := filepath.Join(backupsDir, "fresh-small.md")
	if err := os.WriteFile(freshBackup, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(freshBackup, now, now)

	// 4. Work dirs: active (in registry), shelved (in registry), orphan small, orphan huge.
	for name, size := range map[string]int{
		"active-w":     4096,
		"shelved-w":    4096,
		"orphan-small": 100,
		"orphan-huge":  4096,
	} {
		d := filepath.Join(workDir, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "payload.bin"), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := registry.New(home).Update(func(r *registry.Registry) error {
		r.Workers["active-w"] = registry.Worker{"status": "PROGRESS", "dir": filepath.Join(workDir, "active-w")}
		r.Workers["shelved-w"] = registry.Worker{"status": "SHELVED", "dir": filepath.Join(workDir, "shelved-w")}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ctrl := NewController(home)
	ctrl.NowFn = func() time.Time { return now }
	ctrl.LookPathFn = func(name string) (string, error) { return "/usr/bin/" + name, nil }

	// Test custom thresholds (1 KB for backups, 1 KB for orphan work) to verify size triggers without writing 150 MB in test!
	rep := ctrl.CheckDiskHygieneWithOptions(DiskHygieneOptions{
		BackupMaxAgeDays:   7,
		BackupMaxBytes:     1024,
		OrphanWorkMinBytes: 1024,
	})
	if !rep.ReadOnly {
		t.Fatalf("expected ReadOnly=true")
	}
	if rep.BackupCount != 2 || rep.OrphanWorkCount != 1 || len(rep.Findings) != 3 {
		t.Fatalf("unexpected hygiene counts: backups=%d orphan=%d findings=%+v", rep.BackupCount, rep.OrphanWorkCount, rep.Findings)
	}
	foundNames := map[string]bool{}
	for _, f := range rep.Findings {
		foundNames[f.Category+":"+f.Name] = true
		if f.CleanupHint == "" || f.SizeHuman == "" {
			t.Fatalf("missing cleanup hint or human size: %+v", f)
		}
	}
	for _, want := range []string{"backup:old-snap", "backup:huge-snap", "orphan_work:orphan-huge"} {
		if !foundNames[want] {
			t.Fatalf("missing expected finding %q in %+v", want, foundNames)
		}
	}
	for _, forbid := range []string{"backup:fresh-small.md", "orphan_work:active-w", "orphan_work:shelved-w", "orphan_work:orphan-small"} {
		if foundNames[forbid] {
			t.Fatalf("unexpectedly flagged %q", forbid)
		}
	}

	// Test default thresholds (>7d backup triggers Doctor & CheckStale) + strict read-only preservation!
	var docOut bytes.Buffer
	ctrl.Out = &docOut
	doc, err := ctrl.Doctor(false)
	if err != nil || !doc.OK || !doc.Ready {
		t.Fatalf("Doctor should stay OK/Ready with advisory disk hygiene, got doc=%+v err=%v", doc, err)
	}
	if doc.DiskHygiene == nil || doc.DiskHygiene.BackupCount != 1 || doc.DiskHygiene.Findings[0].Name != "old-snap" {
		t.Fatalf("expected Doctor DiskHygiene to report old-snap (>7d), got %+v", doc.DiskHygiene)
	}
	if !strings.Contains(docOut.String(), "old-snap") || !strings.Contains(docOut.String(), "只读") {
		t.Fatalf("expected doctor output to show old-snap and read-only note:\n%s", docOut.String())
	}

	// JSON Doctor report includes disk_hygiene.
	docOut.Reset()
	if _, err := ctrl.Doctor(true); err != nil {
		t.Fatalf("Doctor JSON: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(docOut.Bytes(), &parsed); err != nil || parsed["disk_hygiene"] == nil {
		t.Fatalf("expected disk_hygiene in Doctor JSON: %v\n%s", err, docOut.String())
	}

	// CheckStale emits read-only disk hygiene alert and deduplicates on second pass!
	var staleAlerts []string
	eng := hooks.NewEngine(home)
	eng.RaiseAlertFn = func(text, _ string) { staleAlerts = append(staleAlerts, text) }
	if n := ctrl.CheckStale(eng); n != 1 || len(staleAlerts) != 1 || !strings.Contains(staleAlerts[0], "old-snap") {
		t.Fatalf("expected 1 disk hygiene stale alert, got n=%d alerts=%v", n, staleAlerts)
	}
	if n := ctrl.CheckStale(eng); n != 0 || len(staleAlerts) != 1 {
		t.Fatalf("expected deduped second CheckStale, got n=%d alerts=%v", n, staleAlerts)
	}

	// STRICT READ-ONLY VERIFICATION: every flagged directory/file MUST still exist untouched!
	for _, mustExist := range []string{
		oldBackup,
		filepath.Join(oldBackup, "data.txt"),
		hugeBackup,
		filepath.Join(hugeBackup, "blob.bin"),
		filepath.Join(workDir, "orphan-huge", "payload.bin"),
	} {
		if _, err := os.Stat(mustExist); err != nil {
			t.Fatalf("read-only disk hygiene check deleted or altered %s: %v", mustExist, err)
		}
	}
}

func TestReviewRegressionsScrollbackSleepCadenceSendErrAndDiskHygieneEdgeCases(t *testing.T) {
	// 1. P1-1: Scrollback containing registered dir must NEVER pass pathless trust modal;
	//    P2: SendKeys failure logs [trust-send-error] and NOT [trust-reject].
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	scrollDir := filepath.Join(home, "work", "w-scroll")
	sendErrDir := filepath.Join(home, "work", "w-senderr")
	_ = os.MkdirAll(scrollDir, 0o755)
	_ = os.MkdirAll(sendErrDir, 0o755)

	now := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	_ = registry.New(home).Update(func(r *registry.Registry) error {
		r.Workers["w-scroll"] = registry.Worker{"status": "STARTING", "agent": "agy", "window": "@1", "dir": scrollDir, "started_at": now.Format(time.RFC3339)}
		r.Workers["w-senderr"] = registry.Worker{"status": "STARTING", "agent": "agy", "window": "@2", "dir": sendErrDir, "started_at": now.Format(time.RFC3339)}
		return nil
	})

	screens := map[string]string{
		"@1": scrollDir + "\n" + strings.Repeat("historical line\n", 20) + "Do you trust the contents of this project?\n> 1. Yes, I trust this folder\n  2. No, exit\n↑/↓ Navigate · enter Confirm\n",
		"@2": "Accessing workspace:\n" + sendErrDir + "\nDo you trust the contents of this project?\n> 1. Yes, I trust this folder\n  2. No, exit\n↑/↓ Navigate · enter Confirm\n",
	}
	var sentTargets []string
	ctrl := NewController(home)
	ctrl.NowFn = func() time.Time { return now }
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
				return screens[target], nil
			}
			if len(args) >= 4 && args[0] == "send-keys" {
				sentTargets = append(sentTargets, args[2])
				return "", errors.New("tmux pane busy")
			}
			return "", nil
		},
	}

	var alerts []string
	eng := hooks.NewEngine(home)
	eng.RaiseAlertFn = func(text, _ string) { alerts = append(alerts, text) }
	muted, stuck := ctrl.CheckStuckDialogs(eng)
	if len(muted) != 0 {
		t.Fatalf("expected 0 autoMuted, got %v", muted)
	}
	if strings.Join(stuck, ",") != "w-scroll,w-senderr" {
		t.Fatalf("expected both w-scroll and w-senderr in stuck, got %v", stuck)
	}
	if strings.Join(sentTargets, ",") != "@2" {
		t.Fatalf("expected send-keys attempted ONLY on verified @2 (never @1 scrollback), got %v", sentTargets)
	}
	logRaw, _ := os.ReadFile(filepath.Join(home, "lifecycle.log"))
	logStr := string(logRaw)
	if !strings.Contains(logStr, "[trust-reject] worker=w-scroll") {
		t.Fatalf("expected [trust-reject] for w-scroll in lifecycle.log:\n%s", logStr)
	}
	if !strings.Contains(logStr, "[trust-send-error] worker=w-senderr") || strings.Contains(logStr, "[trust-reject] worker=w-senderr") {
		t.Fatalf("expected [trust-send-error] (and NOT [trust-reject]) for w-senderr:\n%s", logStr)
	}

	// 2. P1-3: nextRemindersSleep uses 4s ONLY when STARTING worker exists, 15s for PROGRESS.
	_ = registry.New(home).Update(func(r *registry.Registry) error {
		r.Workers["w-scroll"]["status"] = "STARTING"
		return nil
	})
	if got := ctrl.nextRemindersSleep(); got != StartingFastPollSecs*time.Second {
		t.Fatalf("expected %ds sleep with STARTING worker, got %v", StartingFastPollSecs, got)
	}
	_ = registry.New(home).Update(func(r *registry.Registry) error {
		r.Workers["w-scroll"]["status"] = "PROGRESS"
		r.Workers["w-senderr"]["status"] = "PROGRESS"
		return nil
	})
	if got := ctrl.nextRemindersSleep(); got != ReminderCheckSecs*time.Second {
		t.Fatalf("expected %ds sleep when only PROGRESS workers exist, got %v", ReminderCheckSecs, got)
	}

	// 3. P1-4a: Renamed worker's original dir under $CURIA_HOME/work/<old-name> MUST NOT be flagged as orphan!
	hyHome := t.TempDir()
	oldDir := filepath.Join(hyHome, "work", "old-worker-name")
	_ = os.MkdirAll(oldDir, 0o755)
	_ = os.WriteFile(filepath.Join(oldDir, "big.bin"), make([]byte, 4096), 0o644)
	_ = registry.New(hyHome).Update(func(r *registry.Registry) error {
		r.Workers["renamed-worker"] = registry.Worker{"status": "PROGRESS", "dir": oldDir}
		return nil
	})
	hyCtrl := NewController(hyHome)
	hyCtrl.NowFn = func() time.Time { return now }
	rep := hyCtrl.CheckDiskHygieneWithOptions(DiskHygieneOptions{OrphanWorkMinBytes: 1024})
	if rep.OrphanWorkCount != 0 {
		t.Fatalf("renamed worker's original work dir must not be flagged as orphan, got %+v", rep.Findings)
	}

	// 4. P1-4b: Corrupt registry.json MUST skip work/ orphan scan fail-safely!
	if err := os.WriteFile(filepath.Join(hyHome, "registry.json"), []byte("{corrupt-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	repCorrupt := hyCtrl.CheckDiskHygieneWithOptions(DiskHygieneOptions{OrphanWorkMinBytes: 1024})
	if repCorrupt.OrphanWorkCount != 0 {
		t.Fatalf("corrupt registry.json must skip work/ orphan scan, got %+v", repCorrupt.Findings)
	}
}
