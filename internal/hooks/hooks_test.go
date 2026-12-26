package hooks

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
	_ "modernc.org/sqlite"
)

func newTestEngine(t *testing.T, lang string) (*Engine, string) {
	t.Helper()
	home := t.TempDir()
	cfg := map[string]any{"language": lang, "secretary_agent": "claude"}
	b, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(home, "config.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(home)
	eng.SleepFn = func(time.Duration) {}
	eng.InSecretaryPaneFn = func(string) bool { return true }
	eng.SecretaryAliveFn = func() bool { return true }
	eng.WatcherArmedFn = func(string, string) bool { return true }
	eng.UserWatchingFn = func(string) bool { return false }
	eng.AliveWindowsFn = func() map[string]bool { return map[string]bool{} }
	eng.EnsureReminderCheckFn = func() string { return "" }
	eng.WatchPollInterval = 5 * time.Millisecond
	eng.WatchWaitTimeout = 0
	return eng, home
}

func invokeJSON(t *testing.T, eng *Engine, event, name string, payload any) (Result, map[string]any) {
	t.Helper()
	var raw []byte
	if payload != nil {
		var err error
		raw, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	res := eng.Invoke(event, name, func() []byte { return raw })
	if !res.Known {
		t.Fatalf("event %q reported unknown", event)
	}
	var parsed map[string]any
	if strings.TrimSpace(res.Stdout) != "" {
		_ = json.Unmarshal([]byte(res.Stdout), &parsed)
	}
	return res, parsed
}

func writeReg(t *testing.T, home string, workers map[string]registry.Worker) {
	t.Helper()
	st := registry.New(home)
	if err := st.Update(func(reg *registry.Registry) error {
		reg.Workers = workers
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func writeAgyTranscript(t *testing.T, agyDir, sid string, entries []map[string]any) string {
	t.Helper()
	p := filepath.Join(agyDir, "brain", sid, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, e := range entries {
		b, _ := json.Marshal(e)
		lines = append(lines, string(b))
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// ---------- 1. PR #7 STARTING -> PROGRESS, wasBusy/isFirstTurnPrompt, subagent filtering ----------

func TestPR7StartingTransitionWasBusyAndSubagentFilter(t *testing.T) {
	eng, home := newTestEngine(t, "en")
	env := map[string]string{"CURIA_WORKER": "agy-w"}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }

	writeReg(t, home, map[string]registry.Worker{
		"agy-w":    {"status": "STARTING", "agent": "agy", "dir": "/tmp", "task": "t"},
		"done-w":   {"status": "DONE", "agent": "agy", "session": "s-done", "dir": "/tmp"},
		"wait-w":   {"status": "WAITING", "agent": "agy", "session": "s-wait", "dir": "/tmp"},
		"claude-w": {"status": "STARTING", "agent": "claude", "dir": "/tmp"},
	})
	_ = os.MkdirAll(filepath.Join(home, "workers", "agy-w"), 0o755)
	_ = os.WriteFile(filepath.Join(home, "workers", "agy-w", "prompt.md"), []byte("rules curia watch"), 0o644)

	// 1) Subagent agent-start must be ignored completely (must not overwrite session or start).
	invokeJSON(t, eng, "agent-start", "agy", map[string]any{
		"conversationId":     "sub-conv",
		"rootConversationId": "root-conv",
	})
	w, _ := eng.Registry.Lookup("agy-w", true)
	if w.String("session") != "" || w.String("status") != "STARTING" {
		t.Fatalf("subagent polluted root worker: %+v", w)
	}

	// 2) Root agent-start records session and returns agy injectSteps; keeps STARTING until prompt.
	_, startOut := invokeJSON(t, eng, "agent-start", "agy", map[string]any{
		"conversationId":     "root-conv",
		"rootConversationId": "root-conv",
	})
	if startOut["injectSteps"] == nil {
		t.Fatalf("expected injectSteps on root agent-start, got %+v", startOut)
	}
	w, _ = eng.Registry.Lookup("agy-w", true)
	if w.String("session") != "root-conv" || w.String("status") != "STARTING" {
		t.Fatalf("unexpected state after agent-start: %+v", w)
	}

	// 3) Foreign conversationId on agent-prompt must be ignored (no busy, no transition).
	invokeJSON(t, eng, "agent-prompt", "agy", map[string]any{
		"conversationId": "foreign-conv",
		"invocationNum":  0,
	})
	w, _ = eng.Registry.Lookup("agy-w", true)
	if w.String("status") != "STARTING" || fileExists(filepath.Join(home, "workers", "agy-w", "busy")) {
		t.Fatalf("foreign conversation mutated root worker: %+v", w)
	}

	// 4) Root agent-prompt with invocationNum=1 when !wasBusy opens first turn & transitions STARTING -> PROGRESS!
	invokeJSON(t, eng, "agent-prompt", "agy", map[string]any{
		"conversationId": "root-conv",
		"invocationNum":  1,
	})
	w, _ = eng.Registry.Lookup("agy-w", true)
	if w.String("status") != "PROGRESS" {
		t.Fatalf("expected STARTING -> PROGRESS on first prompt, got %q", w.String("status"))
	}

	// 5) With busy present and after-report="idle", invocationNum=1 must NOT count as new turn (wasBusy=true)!
	_ = eng.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["agy-w"]["status"] = "NEED_DECISION"
		return nil
	})
	_ = os.WriteFile(filepath.Join(home, "workers", "agy-w", AfterReportFile), []byte("idle"), 0o644)
	invokeJSON(t, eng, "agent-prompt", "agy", map[string]any{
		"conversationId": "root-conv",
		"invocationNum":  1, // 2nd step of 0-based turn while busy -> NOT first turn!
	})
	w, _ = eng.Registry.Lookup("agy-w", true)
	if w.String("status") != "NEED_DECISION" {
		t.Fatalf("invocationNum=1 while wasBusy=true should NOT flip NEED_DECISION, got %q", w.String("status"))
	}

	// 6) invocationNum=0 DOES open a new turn and flips NEED_DECISION -> PROGRESS via BackAtWork!
	invokeJSON(t, eng, "agent-prompt", "agy", map[string]any{
		"conversationId": "root-conv",
		"invocationNum":  0,
	})
	w, _ = eng.Registry.Lookup("agy-w", true)
	if w.String("status") != "PROGRESS" {
		t.Fatalf("invocationNum=0 should flip NEED_DECISION -> PROGRESS, got %q", w.String("status"))
	}

	// 7) Terminal DONE and WAITING must NOT be clobbered by MarkWorkerStarted alone.
	env["CURIA_WORKER"] = "done-w"
	invokeJSON(t, eng, "agent-prompt", "agy", map[string]any{"conversationId": "s-done", "invocationNum": 0})
	dw, _ := eng.Registry.Lookup("done-w", true)
	if dw.String("status") != "DONE" {
		t.Fatalf("DONE clobbered without after-report marker: %q", dw.String("status"))
	}
	env["CURIA_WORKER"] = "wait-w"
	invokeJSON(t, eng, "agent-prompt", "agy", map[string]any{"conversationId": "s-wait", "invocationNum": 0})
	ww, _ := eng.Registry.Lookup("wait-w", true)
	if ww.String("status") != "WAITING" {
		t.Fatalf("WAITING clobbered without after-report marker: %q", ww.String("status"))
	}

	// 8) Claude worker-permission-done: SendMessage does NOT promote STARTING; Bash DOES promote STARTING -> PROGRESS.
	invokeJSON(t, eng, "worker-permission-done", "claude-w", map[string]any{"tool_name": "SendMessage"})
	cw, _ := eng.Registry.Lookup("claude-w", true)
	if cw.String("status") != "STARTING" {
		t.Fatalf("SendMessage should not promote STARTING, got %q", cw.String("status"))
	}
	invokeJSON(t, eng, "worker-permission-done", "claude-w", map[string]any{"tool_name": "Bash"})
	cw, _ = eng.Registry.Lookup("claude-w", true)
	if cw.String("status") != "PROGRESS" {
		t.Fatalf("Bash should promote STARTING -> PROGRESS, got %q", cw.String("status"))
	}
}

// ---------- 2. Agy silent zero-output + watch_stop_heal (guard-watch) invariants ----------

func TestAgySilentTurnAndWatchStopHealChain(t *testing.T) {
	eng, home := newTestEngine(t, "zh")
	_ = os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh","secretary_agent":"agy"}`), 0o644)
	env := map[string]string{"CURIA_SECRETARY": "1"}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	eng.AgyUserTurnFn = func(data, st map[string]any) (bool, map[string]any) { return false, map[string]any{} }

	armed := true
	eng.WatcherArmedFn = func(who, conv string) bool { return armed }

	// Case 1: Explicit silent with armed watcher -> terminate + one-shot clear
	eng.MarkAgySilent("explicit", "conv-s1", false, nil)
	_, out1 := invokeJSON(t, eng, "agy-secretary-post-invocation", "", map[string]any{
		"conversationId":     "conv-s1",
		"rootConversationId": "conv-s1",
	})
	if out1["terminationBehavior"] != "terminate" {
		t.Fatalf("expected terminate, got %+v", out1)
	}
	if fileExists(filepath.Join(home, AgySilentFile)) {
		t.Fatalf("silent marker should be cleared after termination")
	}
	_, out1Next := invokeJSON(t, eng, "agy-secretary-post-invocation", "", map[string]any{
		"conversationId":     "conv-s1",
		"rootConversationId": "conv-s1",
	})
	if len(out1Next) != 0 {
		t.Fatalf("expected empty reply on second invocation, got %+v", out1Next)
	}

	// Case 2: Explicit silent WITHOUT armed watcher -> force_continue + watch_heal -> armed -> terminate
	armed = false
	eng.MarkAgySilent("explicit", "conv-s2", false, nil)
	_, out2 := invokeJSON(t, eng, "agy-secretary-post-invocation", "", map[string]any{
		"conversationId":     "conv-s2",
		"rootConversationId": "conv-s2",
	})
	if out2["terminationBehavior"] != "force_continue" {
		t.Fatalf("expected force_continue without watch, got %+v", out2)
	}
	if m := eng.ReadAgySilent("conv-s2"); m == nil || m.Mode != "watch_heal" {
		t.Fatalf("expected watch_heal marker, got %+v", m)
	}
	armed = true
	_, out2Done := invokeJSON(t, eng, "agy-secretary-post-invocation", "", map[string]any{
		"conversationId":     "conv-s2",
		"rootConversationId": "conv-s2",
	})
	if out2Done["terminationBehavior"] != "terminate" {
		t.Fatalf("expected terminate once watch armed, got %+v", out2Done)
	}

	// Case 3: Full watch_stop_heal chain: Stop -> PreInvocation -> PostInvocation (one-shot, never sticky)
	armed = false
	_, stopOut := invokeJSON(t, eng, "agy-secretary-stop", "", map[string]any{
		"conversationId":     "conv-h1",
		"rootConversationId": "conv-h1",
		"terminationReason":  "NO_TOOL_CALL",
		"executionNum":       0,
		"continuationActive": false,
	})
	if stopOut["decision"] != "continue" {
		t.Fatalf("expected stop watch_stop_heal continue, got %+v", stopOut)
	}
	if m := eng.ReadAgySilent("conv-h1"); m == nil || !m.FromStop || m.Mode != "watch_heal" {
		t.Fatalf("expected from_stop watch_heal marker, got %+v", m)
	}

	// Continuation PreInvocation preserves watch_heal ONCE, consuming from_stop=false
	invokeJSON(t, eng, "agy-secretary-prompt", "", map[string]any{
		"conversationId":     "conv-h1",
		"rootConversationId": "conv-h1",
		"invocationNum":      0,
		"initialNumSteps":    10,
		"lastUserInput":      "",
	})
	if m := eng.ReadAgySilent("conv-h1"); m == nil || m.FromStop || m.Mode != "watch_heal" {
		t.Fatalf("expected consumed from_stop=false watch_heal, got %+v", m)
	}

	// A second first_in_turn PreInvocation clears consumed watch_heal (no double stickiness)
	invokeJSON(t, eng, "agy-secretary-prompt", "", map[string]any{
		"conversationId":     "conv-h1",
		"rootConversationId": "conv-h1",
		"invocationNum":      0,
		"initialNumSteps":    20,
		"lastUserInput":      "",
	})
	if m := eng.ReadAgySilent("conv-h1"); m != nil {
		t.Fatalf("expected watch_heal cleared on second turn, got %+v", m)
	}

	// Case 4: Subagent PostInvocation never consumes or triggers root silent marker
	armed = true
	eng.MarkAgySilent("explicit", "conv-root", false, nil)
	_, subOut := invokeJSON(t, eng, "agy-secretary-post-invocation", "", map[string]any{
		"conversationId":     "conv-sub",
		"rootConversationId": "conv-root",
	})
	if len(subOut) != 0 {
		t.Fatalf("subagent should get empty reply, got %+v", subOut)
	}
	if eng.ReadAgySilent("conv-root") == nil {
		t.Fatalf("subagent must not clear root silent marker")
	}
}

// ---------- 3. Agy cache dedup, CHECKPOINT self-heal, soft ctx reminder & bg WAITING ----------

func TestAgyCacheDedupCheckpointAndBackgroundWaiting(t *testing.T) {
	eng, home := newTestEngine(t, "zh")
	agyDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh","secretary_agent":"agy"}`), 0o644)
	_ = os.WriteFile(filepath.Join(home, "user-seen.date"), []byte(time.Now().Format("2006-01-02")+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(home, "secretary-prompt.md"), []byte("# RULES\nAntigravity CLI（agy）秘书模式说明"), 0o644)

	env := map[string]string{
		"CURIA_SECRETARY": "1",
		"AGY_DATA_DIR":    agyDir,
	}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	eng.WatcherArmedFn = func(string, string) bool { return true }
	var alerts []string
	eng.RaiseAlertFn = func(text, key string) { alerts = append(alerts, text) }

	// 1) Initial SessionStart injects full rules + briefing and persists sid
	eng.UpdateAgySecretaryState(map[string]any{"run_pid": 1001, "session_id": "sec-r1", "status": "idle", "briefing_injected_run": 0})
	_, sOut := invokeJSON(t, eng, "agy-secretary-session-start", "", map[string]any{"conversationId": "sec-r1"})
	sSteps := extractInjectText(sOut)
	if !strings.Contains(sSteps, "Antigravity CLI（agy）秘书模式说明") || !strings.Contains(sSteps, "当前状态") {
		t.Fatalf("expected rules + briefing on session start, got %q", sSteps)
	}

	// 2) Restart --resume same sid with new run_pid -> briefing ONLY, no rules duplication
	_ = os.Remove(filepath.Join(home, AgySecStateFile))
	eng.UpdateAgySecretaryState(map[string]any{"run_pid": 2002, "session_id": "sec-r1", "status": "idle", "briefing_injected_run": 0})
	_, p1Out := invokeJSON(t, eng, "agy-secretary-prompt", "", map[string]any{
		"conversationId":  "sec-r1",
		"invocationNum":   0,
		"initialNumSteps": 10,
		"lastUserInput":   "继续",
	})
	p1Text := extractInjectText(p1Out)
	if strings.Contains(p1Text, "Antigravity CLI（agy）秘书模式说明") {
		t.Fatalf("resumed run unexpectedly duplicated full rules!")
	}
	if !strings.Contains(p1Text, "当前状态") {
		t.Fatalf("resumed run missing lightweight briefing: %q", p1Text)
	}

	// 3) Next turn on same run_pid -> empty {}
	eng.UpdateAgySecretaryState(map[string]any{"status": "idle"})
	_, p2Out := invokeJSON(t, eng, "agy-secretary-prompt", "", map[string]any{
		"conversationId":  "sec-r1",
		"invocationNum":   0,
		"initialNumSteps": 14,
		"lastUserInput":   "好",
	})
	if len(p2Out) != 0 {
		t.Fatalf("expected empty {} on normal turn, got %+v", p2Out)
	}

	// 4) New CHECKPOINT in transcript triggers full rules + briefing re-injection!
	writeAgyTranscript(t, agyDir, "sec-r1", []map[string]any{
		{"step_index": 1, "type": "USER_INPUT", "content": "hi"},
		{"step_index": 42, "type": "CHECKPOINT", "content": "summary"},
		{"step_index": 43, "type": "PLANNER_RESPONSE", "input_tokens": 50000, "cache_read_tokens": 300000},
	})
	eng.UpdateAgySecretaryState(map[string]any{"status": "idle"})
	_, cpOut := invokeJSON(t, eng, "agy-secretary-prompt", "", map[string]any{
		"conversationId":  "sec-r1",
		"invocationNum":   0,
		"initialNumSteps": 44,
		"lastUserInput":   "继续",
	})
	cpText := extractInjectText(cpOut)
	if !strings.Contains(cpText, "CHECKPOINT") || !strings.Contains(cpText, "Antigravity CLI（agy）秘书模式说明") {
		t.Fatalf("expected CHECKPOINT self-heal re-injection, got %q", cpText)
	}

	// 5) Soft context reminder triggers when ctx >= 300k (and not duplicated on next turn)
	eng.UpdateAgySecretaryState(map[string]any{"status": "idle"})
	_, tipOut := invokeJSON(t, eng, "agy-secretary-prompt", "", map[string]any{
		"conversationId":  "sec-r1",
		"invocationNum":   0,
		"initialNumSteps": 48,
		"lastUserInput":   "下一步",
	})
	if !strings.Contains(extractInjectText(tipOut), "350k") {
		t.Fatalf("expected 350k soft ctx reminder, got %+v", tipOut)
	}

	// 6) SQLite fallback for AgyLatestCheckpoint when transcript.jsonl is absent
	dbPath := filepath.Join(agyDir, "conversations", "db-only.db")
	_ = os.MkdirAll(filepath.Dir(dbPath), 0o755)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type TEXT); INSERT INTO steps VALUES (5, 'USER_INPUT'), (33, 'CHECKPOINT');`)
	_ = db.Close()
	if cp, ok := eng.AgyLatestCheckpoint("db-only", 0); !ok || cp != 33 {
		t.Fatalf("SQLite checkpoint fallback got (%d, %v), want (33, true)", cp, ok)
	}

	// 7) Agy worker background task detection -> sets WAITING instead of nagging on agent-stop
	writeReg(t, home, map[string]registry.Worker{
		"ci-w": {"status": "PROGRESS", "agent": "agy", "session": "conv-ci", "dir": "/tmp"},
	})
	_ = os.MkdirAll(filepath.Join(home, "workers", "ci-w"), 0o755)
	_ = os.WriteFile(filepath.Join(home, "workers", "ci-w", "prompt.md"), []byte("rules"), 0o644)
	writeAgyTranscript(t, agyDir, "conv-ci", []map[string]any{
		{"type": "PLANNER_RESPONSE", "tool_calls": []map[string]any{
			{"name": "run_command", "args": map[string]any{"CommandLine": "gh run watch 123"}},
		}},
		{"type": "GENERIC", "status": "RUNNING", "content": "Background task started. Task id: t-ci\nTask Description: gh run watch 123"},
	})
	env["CURIA_WORKER"] = "ci-w"
	_, stopCI := invokeJSON(t, eng, "agent-stop", "agy", map[string]any{
		"conversationId":    "conv-ci",
		"terminationReason": "NO_TOOL_CALL",
	})
	if stopCI["decision"] == "continue" {
		t.Fatalf("should NOT nag when non-watch background task is running: %+v", stopCI)
	}
	ciw, _ := eng.Registry.Lookup("ci-w", true)
	if ciw.String("status") != "WAITING" {
		t.Fatalf("expected WAITING on active background task, got %q", ciw.String("status"))
	}
}

func extractInjectText(m map[string]any) string {
	steps, _ := m["injectSteps"].([]any)
	var out []string
	for _, s := range steps {
		sm, _ := s.(map[string]any)
		inner, _ := sm["systemMessage"].(map[string]any)
		if txt := asStr(inner["systemMessage"]); txt != "" {
			out = append(out, txt)
		}
	}
	return strings.Join(out, "\n\n")
}

// ---------- 4. Claude Secretary Hook Guard & AskUserQuestion Queue Sync ----------

func TestSecretaryHookGuardForeignPaneUntouched(t *testing.T) {
	eng, home := newTestEngine(t, "en")
	eng.InSecretaryPaneFn = func(string) bool { return false }

	_ = os.WriteFile(filepath.Join(home, ProgressInbox), []byte(`{"name":"w","text":"TYPE: PROGRESS"}`+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(home, UserTurnFile), []byte("orig"), 0o644)
	_ = os.MkdirAll(filepath.Join(home, "alerts", "delivered"), 0o755)
	_ = os.WriteFile(filepath.Join(home, "alerts", "pending.txt"), []byte("keep\n"), 0o644)

	stdinCalled := false
	for _, ev := range []string{
		"secretary-session-start", "secretary-prompt", "secretary-send",
		"secretary-stop", "secretary-ask", "secretary-answered",
		"secretary-watch", "secretary-watch-failed",
	} {
		res := eng.Invoke(ev, "", func() []byte {
			stdinCalled = true
			return []byte(`{}`)
		})
		if !res.Known || res.Stdout != "" || res.Stderr != "" || res.ExitCode != 0 {
			t.Fatalf("foreign pane hook %s produced output: %+v", ev, res)
		}
	}
	if stdinCalled {
		t.Fatalf("foreign pane secretary hook should NOT read stdin")
	}
	if !fileExists(filepath.Join(home, ProgressInbox)) || !fileExists(filepath.Join(home, UserTurnFile)) || !fileExists(filepath.Join(home, "alerts", "pending.txt")) {
		t.Fatalf("foreign pane mutated secretary state files!")
	}
}

func TestSecretaryAskAndAnsweredQueueSync(t *testing.T) {
	eng, home := newTestEngine(t, "zh")
	q := queue.NewStore(home)
	it1, err := q.AddQueueItem("[w] 现在开 PR 吗？", queue.AddQueueOptions{Section: "todo"})
	if err != nil {
		t.Fatal(err)
	}
	it2, err := q.AddQueueItem("[w] 两件事", queue.AddQueueOptions{Section: "todo"})
	if err != nil {
		t.Fatal(err)
	}
	_ = it1
	_ = it2

	qObj := func(hdr, text string, labels []string) map[string]any {
		opts := make([]map[string]any, 0, len(labels))
		for _, l := range labels {
			opts = append(opts, map[string]any{"label": l, "description": ""})
		}
		return map[string]any{"header": hdr, "question": text, "options": opts}
	}

	// 1) Non-user turn (cross-session-message) denies AskUserQuestion
	invokeJSON(t, eng, "secretary-prompt", "", map[string]any{"prompt": `<cross-session-message from="w">TYPE: DONE`})
	_, askDenied := invokeJSON(t, eng, "secretary-ask", "", map[string]any{
		"tool_input": map[string]any{"questions": []any{qObj("#1", "现在开 PR 吗？", []string{"开", "不开"})}},
	})
	hso, _ := askDenied["hookSpecificOutput"].(map[string]any)
	if hso["permissionDecision"] != "deny" {
		t.Fatalf("expected deny outside user turn, got %+v", askDenied)
	}

	// 2) User turn: first AskUserQuestion is held back once (creates ask-told), second succeeds & moves #1 to doing
	invokeJSON(t, eng, "secretary-prompt", "", map[string]any{"prompt": "hi"})
	_, firstBox := invokeJSON(t, eng, "secretary-ask", "", map[string]any{
		"tool_input": map[string]any{"questions": []any{qObj("#1", "现在开 PR 吗？", []string{"开", "不开"})}},
	})
	if firstBox["hookSpecificOutput"].(map[string]any)["permissionDecision"] != "deny" {
		t.Fatalf("expected first-box heads-up deny, got %+v", firstBox)
	}
	_, secondBox := invokeJSON(t, eng, "secretary-ask", "", map[string]any{
		"tool_input": map[string]any{"questions": []any{qObj("#1", "现在开 PR 吗？", []string{"开", "不开"})}},
	})
	if len(secondBox) != 0 {
		t.Fatalf("expected allow on second ask, got %+v", secondBox)
	}
	if sec := eng.queueItemSection("1"); sec != "doing" {
		t.Fatalf("expected #1 moved to doing, got %q", sec)
	}

	// 3) secretary-answered: all options chosen moves #2 to done; typed text leaves #1 in doing
	_, ansOut := invokeJSON(t, eng, "secretary-answered", "", map[string]any{
		"tool_input": map[string]any{
			"questions": []any{
				qObj("#2-1", "第一件？", []string{"A", "B"}),
				qObj("#2-2", "第二件？", []string{"X", "Y", "Z"}),
				qObj("#1", "现在开 PR 吗？", []string{"开", "不开"}),
			},
			"answers": map[string]any{
				"第一件？":      "B",
				"第二件？":      "X, Z",
				"现在开 PR 吗？": "等我看看 diff",
			},
		},
	})
	if sec := eng.queueItemSection("2"); sec != "done" {
		t.Fatalf("expected #2 moved to done, got %q", sec)
	}
	if sec := eng.queueItemSection("1"); sec != "doing" {
		t.Fatalf("expected #1 left in doing for typed answer, got %q", sec)
	}
	ctx := asStr(ansOut["hookSpecificOutput"].(map[string]any)["additionalContext"])
	if !strings.Contains(ctx, "#2") || !strings.Contains(ctx, "还在待答") {
		t.Fatalf("unexpected secretary-answered context: %q", ctx)
	}
}

// ---------- 5. Claude Secretary Watch & StopFailure Requeue ----------

func TestSecretaryWatchAndStopFailureRequeue(t *testing.T) {
	eng, home := newTestEngine(t, "en")
	eng.WatchRetrySecs = 0
	eng.OwnerAliveFn = func(int) bool { return true }
	alertsDir := filepath.Join(home, "alerts")
	_ = os.MkdirAll(filepath.Join(alertsDir, "delivered"), 0o755)

	// 1) Pending alert delivered with exit 2 and recorded in inflight.json
	_ = os.WriteFile(filepath.Join(alertsDir, "1.txt"), []byte("r14 -> latency\n"), 0o644)
	res1, _ := invokeJSON(t, eng, "secretary-watch", "", map[string]any{"hook_event_name": "Stop", "session_id": "s"})
	if res1.ExitCode != 2 || !strings.Contains(res1.Stderr, "r14 -> latency") {
		t.Fatalf("expected exit 2 with alert text, got %+v", res1)
	}
	if fileExists(filepath.Join(alertsDir, "1.txt")) || !fileExists(filepath.Join(alertsDir, "delivered", "1.txt")) {
		t.Fatalf("alert not moved to delivered/")
	}

	// 2) StopFailure requeues inflight alert, marks again.json, and redelivers compactly (not full body repeat)
	res2, _ := invokeJSON(t, eng, "secretary-watch-failed", "", map[string]any{"hook_event_name": "StopFailure", "session_id": "s"})
	if res2.ExitCode != 2 || !strings.Contains(res2.Stderr, "1.txt") || !strings.Contains(res2.Stderr, "already shown") {
		t.Fatalf("expected compact redelivery on StopFailure, got %+v", res2)
	}

	// 3) Normal Stop clears inflight and delivers only new alerts
	_ = os.WriteFile(filepath.Join(alertsDir, "2.txt"), []byte("fresh alert\n"), 0o644)
	res3, _ := invokeJSON(t, eng, "secretary-watch", "", map[string]any{"hook_event_name": "Stop", "session_id": "s"})
	if res3.ExitCode != 2 || !strings.Contains(res3.Stderr, "fresh alert") || strings.Contains(res3.Stderr, "r14") {
		t.Fatalf("expected only fresh alert after normal Stop, got %+v", res3)
	}
}

// ---------- 6. Worker Budget Gate (Global Window + Per-Worker USD) ----------

func TestWorkerBudgetSoftWarnFreezeAndWorkerCap(t *testing.T) {
	eng, home := newTestEngine(t, "en")
	now := time.Now()
	eng.NowFn = func() time.Time { return now }
	spent := 0.0
	eng.WindowSpentFn = func(*BudgetWindow) float64 { return spent }
	eng.WorkerSpentFn = func(string, registry.Worker) float64 { return spent }
	eng.SecretaryAliveFn = func() bool { return false }

	writeReg(t, home, map[string]registry.Worker{
		"w": {"status": "PROGRESS", "dir": "/tmp", "task": "t", "session": "s", "window": "@1"},
	})

	// 1) Global window at 90% time elapsed -> soft wrap-up ONCE
	usd100 := 100.0
	_ = eng.WriteBudget(&BudgetWindow{
		Start:  now.Add(-90 * time.Minute).Format(time.RFC3339),
		Until:  now.Add(10 * time.Minute).Format(time.RFC3339),
		USD:    &usd100,
		Frozen: false,
	})
	_, soft1 := invokeJSON(t, eng, "worker-budget", "w", map[string]any{"tool_name": "Bash"})
	if !strings.Contains(asStr(soft1["hookSpecificOutput"].(map[string]any)["additionalContext"]), "Wrap up now") {
		t.Fatalf("expected wrap-up notice, got %+v", soft1)
	}
	_, soft2 := invokeJSON(t, eng, "worker-budget", "w", map[string]any{"tool_name": "Bash"})
	if len(soft2) != 0 {
		t.Fatalf("expected wrap-up notice once per window, got %+v", soft2)
	}

	// 2) Past window end -> deny Bash, freeze budget.json, allow SendMessage & ToolSearch
	b := eng.ReadBudget()
	b.Until = now.Add(-1 * time.Minute).Format(time.RFC3339)
	_ = eng.WriteBudget(b)
	_, denied := invokeJSON(t, eng, "worker-budget", "w", map[string]any{"tool_name": "Bash"})
	if denied["hookSpecificOutput"].(map[string]any)["permissionDecision"] != "deny" {
		t.Fatalf("expected deny when budget expired, got %+v", denied)
	}
	if !eng.ReadBudget().Frozen {
		t.Fatalf("expected budget.json frozen=true")
	}
	for _, exempt := range []string{"SendMessage", "ToolSearch"} {
		_, exOut := invokeJSON(t, eng, "worker-budget", "w", map[string]any{"tool_name": exempt})
		if len(exOut) != 0 {
			t.Fatalf("%s must remain exempt when frozen, got %+v", exempt, exOut)
		}
	}

	// 3) Per-worker budget_usd never freezes global window
	_ = eng.WriteBudget(nil)
	_ = eng.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["w"]["budget_usd"] = 10.0
		return nil
	})
	spent = 8.6
	_, wSoft := invokeJSON(t, eng, "worker-budget", "w", map[string]any{"tool_name": "Bash"})
	if !strings.Contains(asStr(wSoft["hookSpecificOutput"].(map[string]any)["additionalContext"]), "adds to the budget") {
		t.Fatalf("expected per-worker soft warning, got %+v", wSoft)
	}
	spent = 10.5
	_, wDeny := invokeJSON(t, eng, "worker-budget", "w", map[string]any{"tool_name": "Bash"})
	if !strings.Contains(asStr(wDeny["hookSpecificOutput"].(map[string]any)["permissionDecisionReason"]), "used up") {
		t.Fatalf("expected per-worker deny, got %+v", wDeny)
	}
	if eng.ReadBudget() != nil {
		t.Fatalf("per-worker cap must never create/freeze global budget.json")
	}
}

// ---------- 7. Worker Lifecycle (compact, send, stop, stop-failure, permission, codex/cursor, exit, cursor-launch) ----------

func TestWorkerLifecycleAndExternalAgentHooks(t *testing.T) {
	eng, home := newTestEngine(t, "en")
	var alerts []string
	eng.RaiseAlertFn = func(text, key string) { alerts = append(alerts, text) }

	writeReg(t, home, map[string]registry.Worker{
		"w1":   {"status": "PROGRESS", "agent": "claude", "dir": "/tmp", "task": "build", "window": "@1"},
		"sub1": {"status": "PROGRESS", "agent": "claude", "dir": "/tmp", "delegated_by": "w1"},
		"cod1": {"status": "PROGRESS", "agent": "codex", "dir": "/tmp"},
		"cur1": {"status": "PROGRESS", "agent": "cursor", "dir": "/tmp", "window": "@9", "model": "bad-model"},
	})

	// 1) worker-session-start compact outputs AfterCompact recovery & alerts secretary
	resCompact, _ := invokeJSON(t, eng, "worker-session-start", "w1", map[string]any{"session_id": "s-c1", "source": "compact"})
	if !strings.Contains(resCompact.Stdout, "compacted") || len(alerts) == 0 {
		t.Fatalf("expected compact context and alert, stdout=%q alerts=%v", resCompact.Stdout, alerts)
	}

	// 2) worker-send intercepts secretary PROGRESS without NOTIFY and delegated reports
	_, denyProg := invokeJSON(t, eng, "worker-send", "w1", map[string]any{
		"tool_input": map[string]any{"to": "secretary", "message": "TYPE: PROGRESS\nDID: half done"},
	})
	if denyProg["hookSpecificOutput"].(map[string]any)["permissionDecision"] != "deny" {
		t.Fatalf("expected PROGRESS via SendMessage to be denied & recorded, got %+v", denyProg)
	}
	_, allowNotify := invokeJSON(t, eng, "worker-send", "w1", map[string]any{
		"tool_input": map[string]any{"to": "secretary", "message": "TYPE: PROGRESS\nDID: PR up\nNOTIFY: please review"},
	})
	if len(allowNotify) != 0 {
		t.Fatalf("PROGRESS with NOTIFY must be allowed through SendMessage, got %+v", allowNotify)
	}

	// 3) worker-stop blocks unreported, allows after worker-report DONE
	_, blk := invokeJSON(t, eng, "worker-stop", "w1", map[string]any{})
	if blk["decision"] != "block" {
		t.Fatalf("expected unreported worker-stop to block, got %+v", blk)
	}
	invokeJSON(t, eng, "worker-report", "w1", map[string]any{
		"tool_input": map[string]any{"to": "secretary", "message": "TYPE: DONE\nDID: finished"},
	})
	_, okStop := invokeJSON(t, eng, "worker-stop", "w1", map[string]any{})
	if len(okStop) != 0 {
		t.Fatalf("expected reported worker-stop to pass, got %+v", okStop)
	}

	// 4) worker-stop-failure marks API_ERROR & alerts
	alerts = nil
	invokeJSON(t, eng, "worker-stop-failure", "w1", map[string]any{
		"error":         "rate_limit",
		"error_details": "429 overloaded",
	})
	w1, _ := eng.Registry.Lookup("w1", true)
	if w1.String("status") != "API_ERROR" || len(alerts) == 0 {
		t.Fatalf("expected API_ERROR and alert, w1=%+v alerts=%v", w1, alerts)
	}

	// 5) worker-permission + worker-permission-alert -> WAITING_PERMISSION -> worker-permission-done restores status
	var spawnedEnv map[string]string
	eng.SpawnDetachedHookFn = func(args []string, extra map[string]string) error {
		spawnedEnv = extra
		return nil
	}
	_ = eng.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["w1"]["status"] = "PROGRESS"
		return nil
	})
	invokeJSON(t, eng, "worker-permission", "w1", map[string]any{
		"tool_name":  "Bash",
		"tool_input": map[string]any{"command": "rm -rf /tmp/x"},
	})
	eng.EnvLookupFn = func(k string) (string, bool) {
		if k == "CURIA_TOKEN" {
			return spawnedEnv["CURIA_TOKEN"], true
		}
		if k == "CURIA_DELAY" {
			return "0", true
		}
		return "", false
	}
	invokeJSON(t, eng, "worker-permission-alert", "w1", nil)
	w1, _ = eng.Registry.Lookup("w1", true)
	if w1.String("status") != "WAITING_PERMISSION" {
		t.Fatalf("expected WAITING_PERMISSION, got %q", w1.String("status"))
	}
	invokeJSON(t, eng, "worker-permission-done", "w1", map[string]any{"tool_name": "Bash"})
	w1, _ = eng.Registry.Lookup("w1", true)
	if w1.String("status") != "PROGRESS" {
		t.Fatalf("expected restored PROGRESS after permission-done, got %q", w1.String("status"))
	}

	// 6) Codex & Cursor stop hooks + cursor-launch model fallback
	env := map[string]string{"CURIA_WORKER": "cod1"}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	_, codStop := invokeJSON(t, eng, "agent-stop", "codex", map[string]any{"stop_hook_active": false})
	if codStop["decision"] != "block" {
		t.Fatalf("expected codex stop block on nag 0, got %+v", codStop)
	}
	env["CURIA_WORKER"] = "cur1"
	_, curStop := invokeJSON(t, eng, "agent-stop", "cursor", map[string]any{"status": "completed", "loop_count": 2})
	if curStop["followup_message"] == nil {
		t.Fatalf("expected cursor followup_message at loop_count=2 (<3), got %+v", curStop)
	}

	// cursor-launch retries once then falls back to CursorFallbackModel
	env["CURIA_MODEL"] = "bad-model"
	env["TMUX_PANE"] = "%9"
	eng.PaneTextFn = func(string) string {
		return cursorAgentStart + "bad-model\nCannot use this model. Available models: ..."
	}
	var launchedModels []string
	eng.RunCommandFn = func(bin string, args []string, _ []string) int {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--model" {
				launchedModels = append(launchedModels, args[i+1])
			}
		}
		if len(launchedModels) <= 2 {
			return 1
		}
		return 0
	}
	invokeJSON(t, eng, "cursor-launch", "cur1", nil)
	if len(launchedModels) != 3 || launchedModels[2] != CursorFallbackModel {
		t.Fatalf("expected 2 tries + fallback %q, got %v", CursorFallbackModel, launchedModels)
	}
	cur1, _ := eng.Registry.Lookup("cur1", true)
	if cur1.String("model") != CursorFallbackModel {
		t.Fatalf("expected registry model updated to fallback, got %q", cur1.String("model"))
	}
}

// ---------- 8. B1 Regression: Real umb.db zero-deadlock + 3-state sync + delivered_via="turn" ----------

func TestB1RealUmbDBNoDeadlockAndThreeStateSync(t *testing.T) {
	eng, home := newTestEngine(t, "zh")
	_ = os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh","secretary_agent":"agy"}`), 0o644)
	_ = os.WriteFile(filepath.Join(home, "user-seen.date"), []byte(time.Now().Format("2006-01-02")+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(home, "secretary-prompt.md"), []byte("# RULES"), 0o644)

	env := map[string]string{"CURIA_SECRETARY": "1"}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	eng.WatcherArmedFn = func(string, string) bool { return false }
	eng.AgyUserTurnFn = func(data, st map[string]any) (bool, map[string]any) { return false, map[string]any{} }

	// Seed a real SQLite umb.db + legacy events/000001.json via RecordEvent.
	evIDStr := eng.RecordEvent("worker foo DONE", "notice", "", "", "system")
	if evIDStr == "" || !fileExists(filepath.Join(home, "umb.db")) {
		t.Fatalf("expected real umb.db and legacy event file, got id=%q", evIDStr)
	}

	checkUMBStatus := func(wantStatus string, wantMinRetry int) {
		t.Helper()
		st, err := umb.Open(home)
		if err != nil {
			t.Fatalf("open umb.db: %v", err)
		}
		defer st.Close()
		evs, err := st.ListEvents("secretary", nil, 0, 10)
		if err != nil || len(evs) != 1 {
			t.Fatalf("expected 1 event in umb.db, got %d err=%v", len(evs), err)
		}
		if evs[0].Status != wantStatus {
			t.Fatalf("umb.db status = %q, want %q", evs[0].Status, wantStatus)
		}
		if evs[0].RetryCount < wantMinRetry {
			t.Fatalf("umb.db retry_count = %d, want >= %d", evs[0].RetryCount, wantMinRetry)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		// 1) agy-secretary-prompt triggers PrepareTurnEvents(takeNew=true) -> must NOT deadlock!
		_, pOut := invokeJSON(t, eng, "agy-secretary-prompt", "", map[string]any{
			"conversationId":     "conv-b1",
			"rootConversationId": "conv-b1",
			"invocationNum":      0,
			"initialNumSteps":    1,
			"lastUserInput":      "",
		})
		if !strings.Contains(extractInjectText(pOut), "worker foo DONE") {
			t.Errorf("expected injected event in agy-secretary-prompt, got %+v", pOut)
		}

		// Legacy file MUST retain delivered_via:"turn" (never clobbered to "watch")!
		evs := eng.AllEvents("")
		if len(evs) != 1 || evs[0].Status() != "delivered" || asStr(evs[0]["delivered_via"]) != "turn" {
			t.Errorf("legacy event mismatch after PrepareTurnEvents: %+v", evs)
		}
		checkUMBStatus("delivered", 0)

		// 2) Stop with ERROR requeues delivered event back to "new" in BOTH legacy file and umb.db!
		invokeJSON(t, eng, "agy-secretary-stop", "", map[string]any{
			"conversationId":     "conv-b1",
			"rootConversationId": "conv-b1",
			"terminationReason":  "ERROR",
		})
		evs = eng.AllEvents("")
		if len(evs) != 1 || evs[0].Status() != "new" {
			t.Errorf("expected legacy event requeued to new, got %+v", evs)
		}
		checkUMBStatus("new", 1)

		// 3) PrepareTurnEvents delivers again -> AckEvents marks "acked" in BOTH legacy file and umb.db!
		leaked, _ := eng.PrepareTurnEvents("", "conv-b1", true, true, 5)
		if len(leaked) != 1 || asStr(leaked[0]["delivered_via"]) != "turn" {
			t.Errorf("expected redelivered turn event, got %+v", leaked)
		}
		checkUMBStatus("delivered", 1)

		eng.AckEvents("", "conv-b1", true, false)
		evs = eng.AllEvents("")
		if len(evs) != 1 || evs[0].Status() != "acked" {
			t.Errorf("expected legacy event acked, got %+v", evs)
		}
		checkUMBStatus("acked", 1)

		done <- nil
	}()

	select {
	case <-ctx.Done():
		t.Fatal("DEADLOCK detected: real umb.db PrepareTurnEvents/AckEvents/agy-secretary-prompt timed out after 2s")
	case <-done:
	}
}

// ---------- 9. B2 Regression: budget.lock concurrent freeze dedup, TOCTOU protection, warned-worker tag ----------

func TestB2BudgetConcurrentFreezeAndTOCTOU(t *testing.T) {
	// Subtest 1: Concurrent hookWorkerBudget workers on an expired window produce EXACTLY ONE freeze alert.
	t.Run("ConcurrentFreezeSingleAlert", func(t *testing.T) {
		eng, home := newTestEngine(t, "en")
		now := time.Now()
		eng.NowFn = func() time.Time { return now }
		eng.WindowSpentFn = func(*BudgetWindow) float64 { return 0 }
		eng.WorkerSpentFn = func(string, registry.Worker) float64 { return 0 }
		eng.SecretaryAliveFn = func() bool { return true }

		var alertCount atomic.Int32
		eng.RaiseAlertFn = func(text, key string) {
			if strings.Contains(text, "[budget]") {
				alertCount.Add(1)
			}
		}

		workers := map[string]registry.Worker{}
		for i := 0; i < 8; i++ {
			name := "w" + string(rune('0'+i))
			workers[name] = registry.Worker{"status": "PROGRESS", "dir": "/tmp", "session": "s" + name}
		}
		writeReg(t, home, workers)

		_ = eng.WriteBudget(&BudgetWindow{
			Start:  now.Add(-60 * time.Minute).Format(time.RFC3339),
			Until:  now.Add(-1 * time.Minute).Format(time.RFC3339),
			Frozen: false,
		})

		var wg sync.WaitGroup
		var deniedCount atomic.Int32
		for name := range workers {
			wg.Add(1)
			go func(wName string) {
				defer wg.Done()
				eCopy := NewEngine(home)
				eCopy.NowFn = eng.NowFn
				eCopy.WindowSpentFn = eng.WindowSpentFn
				eCopy.WorkerSpentFn = eng.WorkerSpentFn
				eCopy.SecretaryAliveFn = eng.SecretaryAliveFn
				eCopy.RaiseAlertFn = eng.RaiseAlertFn
				_, out := invokeJSON(t, eCopy, "worker-budget", wName, map[string]any{"tool_name": "Bash"})
				if hso, ok := out["hookSpecificOutput"].(map[string]any); ok && hso["permissionDecision"] == "deny" {
					deniedCount.Add(1)
				}
			}(name)
		}
		wg.Wait()

		if deniedCount.Load() != 8 {
			t.Fatalf("expected all 8 concurrent workers denied, got %d", deniedCount.Load())
		}
		if alertCount.Load() != 1 {
			t.Fatalf("expected exactly 1 freeze alert across 8 concurrent workers, got %d", alertCount.Load())
		}
		if b := eng.ReadBudget(); b == nil || !b.Frozen {
			t.Fatalf("expected frozen budget.json, got %+v", b)
		}
	})

	// Subtest 2: Concurrent `budget --off` during slow spend scan must NOT be resurrected by hookWorkerBudget.
	t.Run("ConcurrentOffNotResurrected", func(t *testing.T) {
		eng, home := newTestEngine(t, "en")
		now := time.Now()
		eng.NowFn = func() time.Time { return now }
		eng.SecretaryAliveFn = func() bool { return true }
		writeReg(t, home, map[string]registry.Worker{"w1": {"status": "PROGRESS", "dir": "/tmp", "session": "s1"}})

		usd10 := 10.0
		_ = eng.WriteBudget(&BudgetWindow{
			Start:  now.Add(-30 * time.Minute).Format(time.RFC3339),
			Until:  now.Add(30 * time.Minute).Format(time.RFC3339),
			USD:    &usd10,
			Frozen: false,
		})

		scanStarted := make(chan struct{})
		releaseScan := make(chan struct{})
		eng.WindowSpentFn = func(*BudgetWindow) float64 {
			close(scanStarted)
			<-releaseScan
			return 15.0 // exceeded $10
		}

		var resOut map[string]any
		done := make(chan struct{})
		go func() {
			_, resOut = invokeJSON(t, eng, "worker-budget", "w1", map[string]any{"tool_name": "Bash"})
			close(done)
		}()

		<-scanStarted
		// User runs `curia budget --off` while hookWorkerBudget is mid-scan.
		_ = eng.UpdateBudget(func(*BudgetWindow) (*BudgetWindow, bool, error) {
			return nil, true, nil
		})
		close(releaseScan)
		<-done

		if eng.ReadBudget() != nil {
			t.Fatalf("stale scan resurrected budget.json after concurrent --off!")
		}
		if len(resOut) != 0 {
			t.Fatalf("expected allow after concurrent --off, got %+v", resOut)
		}
	})

	// Subtest 3: Concurrent `budget --add` during slow scan must NOT be overwritten/frozen.
	t.Run("ConcurrentAddNotClobbered", func(t *testing.T) {
		eng, home := newTestEngine(t, "en")
		now := time.Now()
		eng.NowFn = func() time.Time { return now }
		writeReg(t, home, map[string]registry.Worker{"w1": {"status": "PROGRESS", "dir": "/tmp", "session": "s1"}})

		usd10 := 10.0
		_ = eng.WriteBudget(&BudgetWindow{
			Start:  now.Add(-30 * time.Minute).Format(time.RFC3339),
			Until:  now.Add(30 * time.Minute).Format(time.RFC3339),
			USD:    &usd10,
			Frozen: false,
		})

		scanStarted := make(chan struct{})
		releaseScan := make(chan struct{})
		eng.WindowSpentFn = func(*BudgetWindow) float64 {
			close(scanStarted)
			<-releaseScan
			return 15.0 // exceeded old $10, but well under new $100!
		}

		var resOut map[string]any
		done := make(chan struct{})
		go func() {
			_, resOut = invokeJSON(t, eng, "worker-budget", "w1", map[string]any{"tool_name": "Bash"})
			close(done)
		}()

		<-scanStarted
		_ = eng.UpdateBudget(func(cur *BudgetWindow) (*BudgetWindow, bool, error) {
			v := 100.0
			cur.USD = &v
			return cur, true, nil
		})
		close(releaseScan)
		<-done

		got := eng.ReadBudget()
		if got == nil || got.Frozen || got.USD == nil || *got.USD != 100.0 {
			t.Fatalf("concurrent --add was clobbered or frozen: %+v", got)
		}
		if len(resOut) != 0 {
			t.Fatalf("expected allow after concurrent --add to $100, got %+v", resOut)
		}
	})

	// Subtest 4 (Minor #1): warned-worker tag uses workers/<name>/budget_usd file value, never "<nil>".
	t.Run("WarnedWorkerTagNoNilString", func(t *testing.T) {
		eng, home := newTestEngine(t, "en")
		writeReg(t, home, map[string]registry.Worker{"wfile": {"status": "PROGRESS", "dir": "/tmp", "session": "sf"}})
		cap10 := 10.0
		eng.SetWorkerBudgetMarker("wfile", &cap10)
		eng.WorkerSpentFn = func(string, registry.Worker) float64 { return 8.8 }

		_, out := invokeJSON(t, eng, "worker-budget", "wfile", map[string]any{"tool_name": "Bash"})
		if out["hookSpecificOutput"] == nil {
			t.Fatalf("expected soft wrap-up warning from budget_usd file, got %+v", out)
		}
		tagBytes, err := os.ReadFile(filepath.Join(home, "workers", "wfile", "warned-worker"))
		if err != nil {
			t.Fatalf("expected warned-worker marker: %v", err)
		}
		if strings.TrimSpace(string(tagBytes)) != "10" {
			t.Fatalf("warned-worker tag = %q, want \"10\" (never \"<nil>\")", string(tagBytes))
		}
	})
}

// ---------- 10. B3 Regression: hookAgentStop ignores foreign conversationId before any mutation ----------

func TestB3AgentStopForeignConversationNoMutation(t *testing.T) {
	eng, home := newTestEngine(t, "en")
	env := map[string]string{"CURIA_WORKER": "agy-root"}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	var alerts []string
	eng.RaiseAlertFn = func(text, key string) { alerts = append(alerts, text) }

	writeReg(t, home, map[string]registry.Worker{
		"agy-root": {"status": "PROGRESS", "agent": "agy", "session": "root-conv", "dir": "/tmp"},
	})
	wDir := filepath.Join(home, "workers", "agy-root")
	_ = os.MkdirAll(wDir, 0o755)
	_ = os.WriteFile(filepath.Join(wDir, "busy"), []byte("2026-01-01T00:00:00Z"), 0o644)
	_ = os.WriteFile(filepath.Join(wDir, "last-stop.json"), []byte(`{"sentinel":true}`), 0o644)

	// Foreign conversationId (no rootConversationId, with ERROR status) must return {} early and mutate NOTHING.
	_, out := invokeJSON(t, eng, "agent-stop", "agy", map[string]any{
		"conversationId":    "foreign-conv-999",
		"terminationReason": "ERROR",
	})
	if len(out) != 0 {
		t.Fatalf("expected empty {} for foreign conv, got %+v", out)
	}
	if !fileExists(filepath.Join(wDir, "busy")) {
		t.Fatalf("foreign conv agent-stop deleted root busy marker!")
	}
	if fileExists(filepath.Join(wDir, "ended-error")) || fileExists(filepath.Join(wDir, "ended-unreported")) {
		t.Fatalf("foreign conv agent-stop created ended-error/ended-unreported!")
	}
	lastStop, _ := os.ReadFile(filepath.Join(wDir, "last-stop.json"))
	if string(lastStop) != `{"sentinel":true}` {
		t.Fatalf("foreign conv agent-stop overwrote last-stop.json: %q", string(lastStop))
	}
	w, _ := eng.Registry.Lookup("agy-root", true)
	if w.String("status") != "PROGRESS" {
		t.Fatalf("foreign conv agent-stop mutated status to %q", w.String("status"))
	}
	if len(alerts) != 0 {
		t.Fatalf("foreign conv agent-stop raised alerts: %v", alerts)
	}
}

// ---------- 11. Minor #2: claudeSessionOwnerPID matches live Claude session before ppid fallback ----------

func TestSecretaryWatchClaudeSessionOwnerLookup(t *testing.T) {
	eng, _ := newTestEngine(t, "en")
	cdir := t.TempDir()
	sessDir := filepath.Join(cdir, "sessions")
	_ = os.MkdirAll(sessDir, 0o755)

	ppid := os.Getppid()
	_, startTicks, _ := ProcessStat(ppid)
	liveRec, _ := json.Marshal(map[string]any{
		"pid":       ppid,
		"sessionId": "sess-live-1",
		"procStart": startTicks,
	})
	deadRec, _ := json.Marshal(map[string]any{
		"pid":       999999999,
		"sessionId": "sess-dead-1",
	})
	_ = os.WriteFile(filepath.Join(sessDir, "live.json"), liveRec, 0o644)
	_ = os.WriteFile(filepath.Join(sessDir, "dead.json"), deadRec, 0o644)

	eng.EnvLookupFn = func(k string) (string, bool) {
		if k == "CLAUDE_CONFIG_DIR" {
			return cdir, true
		}
		return "", false
	}

	if got := eng.claudeSessionOwnerPID("sess-live-1"); got != ppid {
		t.Fatalf("claudeSessionOwnerPID(sess-live-1) = %d, want %d", got, ppid)
	}
	if got := eng.claudeSessionOwnerPID("sess-dead-1"); got != 0 {
		t.Fatalf("claudeSessionOwnerPID(sess-dead-1) = %d, want 0", got)
	}
	if got := eng.claudeSessionOwnerPID("unknown"); got != 0 {
		t.Fatalf("claudeSessionOwnerPID(unknown) = %d, want 0", got)
	}
}

func TestSecretaryPanePipeDelimiterParsing(t *testing.T) {
	fakeBin := t.TempDir()
	outFile := filepath.Join(t.TempDir(), "tmux-out.txt")
	tmuxShim := "#!/bin/sh\ncat " + outFile + "\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "tmux"), []byte(tmuxShim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))

	eng, _ := newTestEngine(t, "en")

	// Case 1: Explicit @curia-role=secretary (second pane) wins over plain pane.
	_ = os.WriteFile(outFile, []byte("%10|dashboard||0\n%11|secretary||1\n"), 0o644)
	if got := eng.secretaryPane("curia"); got != "%11" {
		t.Fatalf("secretaryPane(@curia-role=secretary) = %q, want %%11", got)
	}

	// Case 2: Legacy @curia_role=secretary also recognized.
	_ = os.WriteFile(outFile, []byte("%20|sidebar||0\n%21||secretary|2\n"), 0o644)
	if got := eng.secretaryPane("curia"); got != "%21" {
		t.Fatalf("secretaryPane(@curia_role=secretary) = %q, want %%21", got)
	}

	// Case 3: No explicit role -> lowest pane_index among unlabelled panes (skipping dashboard/sidebar).
	_ = os.WriteFile(outFile, []byte("%30|dashboard||0\n%32|||2\n%31|||1\n"), 0o644)
	if got := eng.secretaryPane("curia"); got != "%31" {
		t.Fatalf("secretaryPane(plain lowest index) = %q, want %%31", got)
	}
}
