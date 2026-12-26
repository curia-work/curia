package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/umb"
)

// TestSuite3AgyDeepIntegration verifies Agy's high-risk contracts end-to-end with zero Python:
// - Agy worker mode + Agy secretary mode
// - PreInvocation / PostInvocation / Stop hooks
// - Blocking `curia watch` delivery + real `umb.db` 3-state sync (new -> delivered -> acked, zero deadlock)
// - `curia silent` zero-output turn termination (+ subagent guardrail)
// - Subagent & foreign conversationId isolation (never mutates root worker state/events)
// - ERROR / USER_CANCELED event requeue + hold backoff
// - `transcript_full.jsonl` hydration over compact truncated `transcript.jsonl`
func TestSuite3AgyDeepIntegration(t *testing.T) {
	t.Parallel()
	requireTmux(t)
	env := NewTestEnv(t)
	env.EnableAgyAuth()

	const workerName = "agy-deep"
	const workerConv = "agy-deep-conv-001"
	const secConv = "agy-sec-conv-001"
	nonInter := false

	longMarkdown := "## Agy Full Architecture Matrix\n\n" +
		"This report exceeds the compact truncation threshold so `transcript.jsonl` stores a shortened preview " +
		"with `truncated_fields: [\"content\"]` while `transcript_full.jsonl` preserves every row cleanly.\n\n" +
		"| Subsystem | Storage | Contract |\n" +
		"| :--- | :--- | :--- |\n" +
		"| UMB | umb.db (SQLite WAL) | new -> delivered -> acked |\n" +
		"| Silent | agy-silent-turn.json | zero stdout + terminate |\n"

	truncTrue := true
	env.WriteScenarioFile(workerName, simagent.ScenarioScript{
		Name:           "agy-suite3-worker",
		SessionID:      workerConv,
		NonInteractive: &nonInter,
		Steps: []simagent.ScenarioStep{
			{Action: "user_message", Text: "Verify UMB and transcript_full"},
			{Action: "tool_use", ToolName: "read_file", ToolInput: map[string]any{"Path": "umb.go"}, Output: "read ok"},
			{Action: "assistant_markdown", Text: longMarkdown, TruncateCompact: &truncTrue},
			{Action: "report", ReportType: "DONE", DID: "verified transcript_full", Result: "hydrated cleanly"},
			{Action: "render_idle"},
		},
	})

	// 1. Spawn Agy worker via real `curia spawn --agent agy`.
	env.RunCuriaExpectOK("Verify UMB and transcript_full", nil,
		"spawn", workerName, "--agent", "agy", "--model", "gemini-4-neon-high", "--dir", env.WorkDir, "--no-wait",
	)
	env.WaitUntil(8*time.Second, "agy worker records session and completes DONE report", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("session") == workerConv && w.String("status") == "DONE"
	})

	// Verify `$AGY_CONFIG_DIR/hooks.json` has `curia-worker` hook group installed.
	hooksRaw, err := os.ReadFile(filepath.Join(env.AgyConfigDir, "hooks.json"))
	if err != nil || !strings.Contains(string(hooksRaw), "curia-worker") {
		t.Fatalf("expected curia-worker in agy hooks.json, err=%v raw=%q", err, string(hooksRaw))
	}

	// 2. Verify compact `transcript.jsonl` truncation AND `transcript_full.jsonl` hydration!
	compactPath := filepath.Join(env.AgyDir, "brain", workerConv, ".system_generated", "logs", "transcript.jsonl")
	compactBytes, err := os.ReadFile(compactPath)
	if err != nil || !strings.Contains(string(compactBytes), `"truncated_fields"`) {
		t.Fatalf("expected compact transcript.jsonl with truncated_fields, err=%v", err)
	}
	streamer := env.NewTranscriptStreamer()
	res, err := streamer.ReadTurns("agy", workerConv, transcript.ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns(agy): %v", err)
	}
	var hydrated strings.Builder
	for _, b := range res.Turns[len(res.Turns)-1].Blocks {
		hydrated.WriteString(b.RawMarkdown)
	}
	if !strings.Contains(hydrated.String(), "| Silent | agy-silent-turn.json | zero stdout + terminate |") {
		t.Fatalf("expected hydrated transcript_full table, got:\n%s", hydrated.String())
	}

	// 3. Blocking `curia watch` + real `umb.db` 3-state sync (new -> delivered -> acked, zero deadlock).
	workerEnv := map[string]string{
		"CURIA_WORKER":                workerName,
		"ANTIGRAVITY_CONVERSATION_ID": workerConv,
	}
	waitW1, killW1 := env.StartCuria(workerEnv, "watch", "--once", "--timeout", "8")
	defer killW1()
	workerLock := filepath.Join(env.CuriaHome, "workers", workerName, "events-watch.lock")
	env.WaitUntil(3*time.Second, "agy worker watch lock armed", func() bool {
		_, err := os.Stat(workerLock)
		return err == nil
	})

	// `curia send agy-deep` publishes to UMB (target=worker:agy-deep) and rings doorbell -> 0ms wakeup!
	sendOut := env.RunCuriaExpectOK("UMB 3-state check payload", nil, "send", workerName)
	if !strings.Contains(sendOut, "queued") {
		t.Fatalf("expected agy send via queued UMB watch, got: %q", sendOut)
	}
	w1Out, w1Err, w1Code := waitW1()
	if w1Code != 0 || !strings.Contains(w1Out, "UMB 3-state check payload") {
		t.Fatalf("worker watch failed (code=%d): out=%q err=%q", w1Code, w1Out, w1Err)
	}

	// Check umb.db: event MUST now be in `delivered` state!
	checkUMBStatus := func(owner, wantSubstr, wantStatus string) {
		t.Helper()
		st, err := umb.Open(env.CuriaHome)
		if err != nil {
			t.Fatalf("umb.Open: %v", err)
		}
		defer st.Close()
		evs, err := st.ListEvents(owner, []string{"new", "delivered", "acked"}, 0, 50)
		if err != nil {
			t.Fatalf("ListEvents(%s): %v", owner, err)
		}
		for _, ev := range evs {
			if strings.Contains(ev.Text, wantSubstr) {
				if ev.Status != wantStatus {
					t.Fatalf("umb.db event (%s) status=%q, want %q", wantSubstr, ev.Status, wantStatus)
				}
				return
			}
		}
		t.Fatalf("umb.db event containing %q not found for owner %q (total=%d)", wantSubstr, owner, len(evs))
	}
	checkUMBStatus("worker:"+workerName, "UMB 3-state check payload", "delivered")

	// Mark reported & fire Stop (COMPLETED) -> transitions delivered -> acked!
	_ = os.WriteFile(filepath.Join(env.CuriaHome, "workers", workerName, "reported"), []byte("1"), 0o644)
	stopCompleted, _ := json.Marshal(map[string]any{
		"conversationId":     workerConv,
		"rootConversationId": workerConv,
		"terminationReason":  "COMPLETED",
		"executionNum":       1,
	})
	env.RunCuriaExpectOK(string(stopCompleted), workerEnv, "hook", "agent-stop", "agy")
	checkUMBStatus("worker:"+workerName, "UMB 3-state check payload", "acked")

	// 4. Subagent & foreign conversationId isolation:
	// Neither subagent nor foreign session ERROR stop may mutate root worker's status or last-stop.json!
	_ = os.WriteFile(filepath.Join(env.CuriaHome, "workers", workerName, "busy"), []byte("1"), 0o644)
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "subagent",
			payload: map[string]any{
				"conversationId":     "sub-conv-999",
				"rootConversationId": workerConv,
				"terminationReason":  "ERROR",
			},
		},
		{
			name: "foreign_session",
			payload: map[string]any{
				"conversationId":     "foreign-conv-777",
				"rootConversationId": "foreign-conv-777",
				"terminationReason":  "ERROR",
			},
		},
	} {
		pb, _ := json.Marshal(tc.payload)
		env.RunCuriaExpectOK(string(pb), workerEnv, "hook", "agent-stop", "agy")
		if st := env.ReadRegistry().Workers[workerName].String("status"); st != "DONE" {
			t.Fatalf("%s stop polluted root worker status to %q", tc.name, st)
		}
		if _, err := os.Stat(filepath.Join(env.CuriaHome, "workers", workerName, "busy")); err != nil {
			t.Fatalf("%s stop unexpectedly cleared root worker busy marker", tc.name)
		}
		if rawLast, err := os.ReadFile(filepath.Join(env.CuriaHome, "workers", workerName, "last-stop.json")); err == nil {
			if strings.Contains(string(rawLast), tc.payload["conversationId"].(string)) {
				t.Fatalf("%s stop overwrote root worker last-stop.json!", tc.name)
			}
		}
	}

	// 5. USER_CANCELED & ERROR requeue contract in umb.db!
	env.RunCuriaExpectOK("Requeue contract payload", nil, "send", workerName)
	wCancelOut := env.RunCuriaExpectOK("", workerEnv, "watch", "--once", "--timeout", "5")
	if !strings.Contains(wCancelOut, "Requeue contract payload") {
		t.Fatalf("expected watch to deliver requeue payload, got %q", wCancelOut)
	}
	checkUMBStatus("worker:"+workerName, "Requeue contract payload", "delivered")

	// USER_CANCELED -> immediately requeued back to `new` (retry_secs=0)!
	stopCanceled, _ := json.Marshal(map[string]any{
		"conversationId":     workerConv,
		"rootConversationId": workerConv,
		"terminationReason":  "USER_CANCELED",
	})
	env.RunCuriaExpectOK(string(stopCanceled), workerEnv, "hook", "agent-stop", "agy")
	checkUMBStatus("worker:"+workerName, "Requeue contract payload", "new")

	// Re-deliver, then fire ERROR -> requeued back to `new`, writes events-hold.json backoff, sets API_ERROR!
	wErrOut := env.RunCuriaExpectOK("", workerEnv, "watch", "--once", "--timeout", "5")
	if !strings.Contains(wErrOut, "Requeue contract payload") {
		t.Fatalf("expected redelivery after USER_CANCELED, got %q", wErrOut)
	}
	checkUMBStatus("worker:"+workerName, "Requeue contract payload", "delivered")
	stopError, _ := json.Marshal(map[string]any{
		"conversationId":     workerConv,
		"rootConversationId": workerConv,
		"terminationReason":  "ERROR",
	})
	env.RunCuriaExpectOK(string(stopError), workerEnv, "hook", "agent-stop", "agy")
	checkUMBStatus("worker:"+workerName, "Requeue contract payload", "new")
	if _, err := os.Stat(filepath.Join(env.CuriaHome, "workers", workerName, "events-hold.json")); err != nil {
		t.Fatalf("expected events-hold.json backoff after ERROR stop: %v", err)
	}
	if st := env.ReadRegistry().Workers[workerName].String("status"); st != "API_ERROR" {
		t.Fatalf("expected API_ERROR status after ERROR stop, got %q", st)
	}

	// 6. Agy Secretary dual-mode: SessionStart -> PreInvocation -> `curia silent` -> PostInvocation (zero-output terminate)!
	// Create a real `secretary` window in the isolated tmux session so `agySecretaryGuard()` passes genuinely.
	_, secPane := env.TmuxLaunch("secretary", []string{"sleep", "60"}, nil)
	secEnv := map[string]string{
		"CURIA_SECRETARY":                  "1",
		"CURIA_SECRETARY_AGENT":            "agy",
		"TMUX_PANE":                        secPane,
		"ANTIGRAVITY_CONVERSATION_ID":      secConv,
		"ANTIGRAVITY_ROOT_CONVERSATION_ID": secConv,
	}

	// 6a. SessionStart injects secretary rules & records secretary.session.
	ssIn, _ := json.Marshal(map[string]any{"conversationId": secConv, "rootConversationId": secConv})
	ssOut := env.RunCuriaExpectOK(string(ssIn), secEnv, "hook", "agy-secretary-session-start")
	if !strings.Contains(ssOut, `"injectSteps"`) {
		t.Fatalf("expected injectSteps from agy-secretary-session-start, got:\n%s", ssOut)
	}
	if b, err := os.ReadFile(filepath.Join(env.CuriaHome, "secretary.session")); err != nil || strings.TrimSpace(string(b)) != secConv {
		t.Fatalf("expected secretary.session=%s, err=%v got=%q", secConv, err, string(b))
	}

	// Drain any pending secretary alert from step 5 (ERROR RaiseAlert) so the armed watcher stays live.
	_, _, _ = env.RunCuria("", map[string]string{
		"ANTIGRAVITY_CONVERSATION_ID": secConv,
	}, "watch", "--once", "--timeout", "1")

	// 6b. Arm secretary `curia watch` in background (so PostInvocation sees watcher armed and terminates cleanly!).
	waitSecWatch, killSecWatch := env.StartCuria(map[string]string{
		"ANTIGRAVITY_CONVERSATION_ID": secConv,
	}, "watch", "--once", "--timeout", "10")
	defer killSecWatch()
	env.WaitUntil(3*time.Second, "secretary watch lock armed", func() bool {
		_, err := os.Stat(filepath.Join(env.CuriaHome, "events-watch.lock"))
		return err == nil
	})

	// 6c. PreInvocation moves secretary state to busy.
	preIn, _ := json.Marshal(map[string]any{
		"conversationId":     secConv,
		"rootConversationId": secConv,
		"invocationNum":      0,
		"initialNumSteps":    1,
		"lastUserInput":      "status update",
	})
	env.RunCuriaExpectOK(string(preIn), secEnv, "hook", "agy-secretary-prompt")

	// 6d. Subagent calling `curia silent` must be ignored (no marker written)!
	subSilentEnv := map[string]string{
		"CURIA_SECRETARY":                  "1",
		"ANTIGRAVITY_CONVERSATION_ID":      "sub-sec-99",
		"ANTIGRAVITY_ROOT_CONVERSATION_ID": secConv,
	}
	subSilOut := env.RunCuriaExpectOK("", subSilentEnv, "silent")
	if subSilOut != "" {
		t.Fatalf("expected empty stdout from subagent curia silent, got %q", subSilOut)
	}
	if _, err := os.Stat(filepath.Join(env.CuriaHome, "agy-silent-turn.json")); err == nil {
		t.Fatalf("subagent curia silent must NOT write agy-silent-turn.json")
	}

	// 6e. Root secretary calling `curia silent` writes marker with ZERO stdout!
	silOut := env.RunCuriaExpectOK("", secEnv, "silent")
	if silOut != "" {
		t.Fatalf("expected zero stdout from curia silent, got %q", silOut)
	}
	if _, err := os.Stat(filepath.Join(env.CuriaHome, "agy-silent-turn.json")); err != nil {
		t.Fatalf("expected agy-silent-turn.json after curia silent: %v", err)
	}

	// 6f. PostInvocation consumes silent marker -> returns `{"terminationBehavior":"terminate"}` & settles idle!
	postIn, _ := json.Marshal(map[string]any{
		"conversationId":     secConv,
		"rootConversationId": secConv,
	})
	postOut := env.RunCuriaExpectOK(string(postIn), secEnv, "hook", "agy-secretary-post-invocation")
	var postResp map[string]any
	if err := json.Unmarshal([]byte(postOut), &postResp); err != nil || postResp["terminationBehavior"] != "terminate" {
		t.Fatalf("expected terminationBehavior=terminate from PostInvocation, got: %q (err=%v)", postOut, err)
	}
	stateRaw, err := os.ReadFile(filepath.Join(env.CuriaHome, "agy-secretary-state.json"))
	if err != nil || !strings.Contains(string(stateRaw), `"idle"`) {
		t.Fatalf("expected secretary state settled to idle after silent terminate, err=%v raw=%q", err, string(stateRaw))
	}

	killSecWatch()
	_, _, _ = waitSecWatch()
	env.RunCuriaExpectOK("", nil, "close", workerName, "--force")
}
