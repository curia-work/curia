package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/umb"
)

// TestSuite6WatchdogPopupsAndRemind verifies:
// - Workspace trust dialog auto-accept (own workspace) vs stuck permission modal alerting
// - Dead tmux window detection
// - API_ERROR / HTTP 429 retry stall recognition (TUI projector + peek + stop error alert)
// - `curia remind` creation, listing, cancellation, and due firing via `curia watchdog --once`
func TestSuite6WatchdogPopupsAndRemind(t *testing.T) {
	t.Parallel()
	requireTmux(t)
	env := NewTestEnv(t)

	// 1. Own-workspace trust dialog auto-mute/accept:
	// Worker directory is strictly inside `$CURIA_HOME/work/w-trust` -> `watchdog --once` MUST auto-accept it!
	trustDir := filepath.Join(env.CuriaHome, "work", "w-trust")
	if err := os.MkdirAll(trustDir, 0o755); err != nil {
		t.Fatal(err)
	}
	trustWin, trustPane := env.TmuxLaunch("w-trust", []string{
		"agy", "--yolo",
		"--scenario", "agy_trust_dialog",
		"--worker-name", "w-trust",
		"--step-delay", "0.02",
		"--work-dir", trustDir,
	}, nil)
	env.RegisterWorker("w-trust", map[string]any{
		"agent":      "agy",
		"window":     trustWin,
		"pane_id":    trustPane,
		"dir":        trustDir,
		"status":     "STARTING",
		"started_at": time.Now().UTC().Format(time.RFC3339),
	})
	env.WaitForTUIStatus(trustPane, "agy", 6*time.Second, "waiting_permission")

	// 2. Stuck permission modal alert:
	// Worker running `claude_permission_gui_approve` pauses on a Bash permission prompt.
	permWin, permPane := env.TmuxLaunch("w-perm", []string{
		"claude",
		"--scenario", "claude_permission_gui_approve",
		"--worker-name", "w-perm",
		"--step-delay", "0.02",
		"--work-dir", env.WorkDir,
	}, nil)
	env.RegisterWorker("w-perm", map[string]any{
		"agent":      "claude",
		"window":     permWin,
		"pane_id":    permPane,
		"dir":        env.WorkDir,
		"status":     "PROGRESS",
		"started_at": time.Now().UTC().Format(time.RFC3339),
	})
	env.WaitForTUIStatus(permPane, "claude", 6*time.Second, "waiting_permission")

	// 3. Dead window detection: register a worker pointing to a nonexistent tmux window `@99999`.
	env.RegisterWorker("w-dead", map[string]any{
		"agent":      "claude",
		"window":     "@99999",
		"dir":        env.WorkDir,
		"status":     "PROGRESS",
		"started_at": time.Now().UTC().Format(time.RFC3339),
	})

	// 4. HTTP 429 retry stall detection: launch Codex simulator holding on `render_retry` (429 Too Many Requests).
	nonInter := false
	retryScPath := env.WriteScenarioFile("w-429", simagent.ScenarioScript{
		Name:           "suite6-429-stall",
		NonInteractive: &nonInter,
		Steps: []simagent.ScenarioStep{
			{Action: "user_message", Text: "Query upstream API"},
			{Action: "render_retry", Attempt: 2, Total: 5},
			{Action: "sleep", DurationMs: 4000},
			{Action: "render_idle"},
		},
	})
	retryWin, retryPane := env.TmuxLaunch("w-429", []string{
		"codex",
		"--scenario-file", retryScPath,
		"--worker-name", "w-429",
		"--work-dir", env.WorkDir,
	}, nil)
	env.RegisterWorker("w-429", map[string]any{
		"agent":      "codex",
		"window":     retryWin,
		"pane_id":    retryPane,
		"dir":        env.WorkDir,
		"status":     "PROGRESS",
		"started_at": time.Now().UTC().Format(time.RFC3339),
	})
	retryState := env.WaitForTUIStatus(retryPane, "codex", 6*time.Second, "api_retry")
	if !strings.Contains(retryState.SpinnerText, "429") {
		t.Fatalf("expected 429 retry state from TUI projector, got %+v", retryState)
	}
	peekOut := env.RunCuriaExpectOK("", nil, "peek", "w-429")
	if !strings.Contains(peekOut, "429") {
		t.Fatalf("expected `curia peek w-429` to show 429 retry screen, got:\n%s", peekOut)
	}

	// Also verify API_ERROR transition & alert via `agent-stop` error hook.
	env.RegisterWorker("w-apierr", map[string]any{
		"agent":   "agy",
		"model":   "gemini-4-neon-high",
		"status":  "PROGRESS",
		"session": "apierr-conv-1",
	})
	errStopPayload, _ := json.Marshal(map[string]any{
		"conversationId":     "apierr-conv-1",
		"rootConversationId": "apierr-conv-1",
		"terminationReason":  "ERROR",
	})
	env.RunCuriaExpectOK(string(errStopPayload), map[string]string{"CURIA_WORKER": "w-apierr"}, "hook", "agent-stop", "agy")
	if st := env.ReadRegistry().Workers["w-apierr"].String("status"); st != "API_ERROR" {
		t.Fatalf("expected w-apierr status=API_ERROR, got %q", st)
	}

	// 5. `curia remind`: create a due reminder (+1s) AND a future reminder (+1h) to cancel.
	remDueOut := env.RunCuriaExpectOK("", nil, "remind", "+1s", "secretary", "Check production latency dashboard")
	if !strings.Contains(remDueOut, "r1") {
		t.Fatalf("expected reminder r1, got: %q", remDueOut)
	}
	remFutureOut := env.RunCuriaExpectOK("", nil, "remind", "+1h", "secretary", "Future reminder to cancel")
	if !strings.Contains(remFutureOut, "r2") {
		t.Fatalf("expected reminder r2, got: %q", remFutureOut)
	}
	listOut := env.RunCuriaExpectOK("", nil, "remind", "--list")
	if !strings.Contains(listOut, "Check production latency dashboard") || !strings.Contains(listOut, "Future reminder to cancel") {
		t.Fatalf("expected both reminders in --list, got:\n%s", listOut)
	}
	env.RunCuriaExpectOK("", nil, "remind", "--cancel", "r2")

	// Wait slightly over 1s so `r1` becomes due, then run REAL `curia watchdog --once --json`!
	time.Sleep(1150 * time.Millisecond)

	wdOut := env.RunCuriaExpectOK("", nil, "watchdog", "--once", "--json")
	var wdReport struct {
		FiredReminders []string `json:"fired_reminders"`
		WindowAlerts   int      `json:"window_alerts"`
		AutoMutedTrust []string `json:"auto_muted_trust"`
		StuckDialogs   []string `json:"stuck_dialogs"`
	}
	if err := json.Unmarshal([]byte(wdOut), &wdReport); err != nil {
		t.Fatalf("parse watchdog --once --json failed: %v\nraw:\n%s", err, wdOut)
	}

	// Assert all 4 watchdog detections fired cleanly in one sweep!
	containsStr := func(ss []string, want string) bool {
		for _, s := range ss {
			if s == want {
				return true
			}
		}
		return false
	}
	if !containsStr(wdReport.AutoMutedTrust, "w-trust") {
		t.Errorf("expected w-trust in auto_muted_trust, got %+v", wdReport)
	}
	if !containsStr(wdReport.StuckDialogs, "w-perm") {
		t.Errorf("expected w-perm in stuck_dialogs, got %+v", wdReport)
	}
	if wdReport.WindowAlerts < 1 {
		t.Errorf("expected window_alerts >= 1 for w-dead, got %+v", wdReport)
	}
	if !containsStr(wdReport.FiredReminders, "r1") {
		t.Errorf("expected r1 in fired_reminders, got %+v", wdReport)
	}

	// Verify `w-trust` progressed past trust dialog to idle automatically!
	env.WaitForTUIStatus(trustPane, "agy", 6*time.Second, "idle")

	// Verify `w-perm` registry updated to WAITING_PERMISSION (permission_source=screen).
	wPerm := env.ReadRegistry().Workers["w-perm"]
	if wPerm.String("status") != "WAITING_PERMISSION" || wPerm.String("permission_source") != "screen" {
		t.Fatalf("expected w-perm WAITING_PERMISSION from screen, got %+v", wPerm)
	}

	// Verify UMB received reminder, permission alert, dead-window alert, and API_ERROR alert!
	st, err := umb.Open(env.CuriaHome)
	if err != nil {
		t.Fatalf("umb.Open: %v", err)
	}
	defer st.Close()
	_, _ = st.SyncFromLegacyEvents(env.CuriaHome, "secretary")
	evs, err := st.ListEvents("secretary", []string{"new"}, 0, 50)
	if err != nil {
		t.Fatalf("ListEvents(secretary): %v", err)
	}
	var allAlerts strings.Builder
	for _, ev := range evs {
		allAlerts.WriteString(ev.Text)
		allAlerts.WriteByte('\n')
	}
	joined := allAlerts.String()
	for _, want := range []string{"Check production latency dashboard", "w-perm", "w-dead", "w-apierr"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected secretary UMB alerts to mention %q; got:\n%s", want, joined)
		}
	}
}
