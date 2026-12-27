package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
)

func TestAgentStopAgyNagRetriesAndUnreportedAlert(t *testing.T) {
	eng, home := newTestEngine(t, "zh")
	env := map[string]string{"CURIA_WORKER": "rem-worker-1"}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }

	var alerts []string
	eng.RaiseAlertFn = func(text, key string) { alerts = append(alerts, text) }

	writeReg(t, home, map[string]registry.Worker{
		"rem-worker-1": {
			"status":     "STARTING",
			"agent":      "agy",
			"host":       "user@remote-host",
			"host_alias": "remote-host",
			"session":    "conv-rem-1",
			"dir":        "/workspace/demo-project",
		},
	})
	_ = os.MkdirAll(filepath.Join(home, "workers", "rem-worker-1"), 0o755)

	// 1st stop without report -> blocked/continued (retry 1/2), no alert yet.
	_, out1 := invokeJSON(t, eng, "agent-stop", "agy", map[string]any{
		"conversationId":    "conv-rem-1",
		"terminationReason": "NO_TOOL_CALL",
		"executionNum":      0,
	})
	if out1["decision"] != "continue" {
		t.Fatalf("1st unreported stop must return decision=continue, got %+v", out1)
	}
	if len(alerts) != 0 {
		t.Fatalf("expected 0 alerts on 1st nag, got %v", alerts)
	}

	// 2nd stop without report -> blocked/continued (retry 2/2), still no alert.
	_, out2 := invokeJSON(t, eng, "agent-stop", "agy", map[string]any{
		"conversationId":     "conv-rem-1",
		"terminationReason":  "NO_TOOL_CALL",
		"executionNum":       1,
		"continuationActive": true,
	})
	if out2["decision"] != "continue" {
		t.Fatalf("2nd unreported stop must return decision=continue, got %+v", out2)
	}
	if len(alerts) != 0 {
		t.Fatalf("expected 0 alerts on 2nd nag, got %v", alerts)
	}

	// 3rd stop (hit retry limit 2) -> allows stop AND emits [curia 异常] alert with host + sanitized summary!
	_, out3 := invokeJSON(t, eng, "agent-stop", "agy", map[string]any{
		"conversationId":         "conv-rem-1",
		"terminationReason":      "NO_TOOL_CALL",
		"executionNum":           2,
		"continuationActive":     true,
		"last_assistant_message": "\x1b[32mOpened PR #42 successfully.\x1b[0m\nCURIA_BRIDGE_TOKEN=deadbeef1234567890\nAll tests pass.",
	})
	if len(out3) != 0 {
		t.Fatalf("3rd stop after max retries should allow stop ({}), got %+v", out3)
	}
	if !fileExists(filepath.Join(home, "workers", "rem-worker-1", "ended-unreported")) {
		t.Fatalf("expected ended-unreported marker")
	}
	if fileExists(filepath.Join(home, "workers", "rem-worker-1", StopNagCountFile)) {
		t.Fatalf("stop-nag-count should be cleared after reaching limit")
	}
	if len(alerts) != 1 {
		t.Fatalf("expected 1 unreported alert after hitting retry limit, got %d: %v", len(alerts), alerts)
	}
	a := alerts[0]
	if umb.AlertKind(a) != "error" {
		t.Fatalf("expected AlertKind=error, got %q for alert %q", umb.AlertKind(a), a)
	}
	for _, want := range []string{"[curia 异常]", "rem-worker-1", "[remote-host]", "STARTING", "Opened PR #42", "[REDACTED]"} {
		if !strings.Contains(a, want) {
			t.Fatalf("alert missing %q: %q", want, a)
		}
	}
	if strings.Contains(a, "\x1b[") || strings.Contains(a, "deadbeef1234567890") {
		t.Fatalf("alert leaked ANSI escape or secret token: %q", a)
	}
}

func TestAgentStopCodexTrackedRetriesAndReportReset(t *testing.T) {
	eng, home := newTestEngine(t, "en")
	env := map[string]string{"CURIA_WORKER": "codex-a"}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }

	var alerts []string
	eng.RaiseAlertFn = func(text, key string) { alerts = append(alerts, text) }

	writeReg(t, home, map[string]registry.Worker{
		"codex-a": {"status": "PROGRESS", "agent": "codex", "dir": "/tmp"},
		"codex-b": {"status": "PROGRESS", "agent": "codex", "dir": "/tmp", "host": "remote-host"},
	})

	// codex-a: blocked twice, then reports DONE -> 3rd stop passes with 0 alerts.
	_, s1 := invokeJSON(t, eng, "agent-stop", "codex", map[string]any{"stop_hook_active": false})
	if s1["decision"] != "block" {
		t.Fatalf("codex-a 1st stop expected block, got %+v", s1)
	}
	_, s2 := invokeJSON(t, eng, "agent-stop", "codex", map[string]any{"stop_hook_active": true})
	if s2["decision"] != "block" {
		t.Fatalf("codex-a 2nd stop expected block (retry 2/2), got %+v", s2)
	}
	eng.recordReport("codex-a", "TYPE: DONE\nDID: fixed bug")
	if fileExists(filepath.Join(home, "workers", "codex-a", StopNagCountFile)) {
		t.Fatalf("recordReport(DONE) must clear stop-nag-count")
	}
	_, s3 := invokeJSON(t, eng, "agent-stop", "codex", map[string]any{"stop_hook_active": true})
	if len(s3) != 0 || len(alerts) != 0 {
		t.Fatalf("codex-a reported stop should pass with 0 alerts, out=%+v alerts=%v", s3, alerts)
	}

	// codex-b: refuses both retries -> 3rd stop raises [curia error] alert.
	env["CURIA_WORKER"] = "codex-b"
	_, b1 := invokeJSON(t, eng, "agent-stop", "codex", map[string]any{"stop_hook_active": false})
	_, b2 := invokeJSON(t, eng, "agent-stop", "codex", map[string]any{"stop_hook_active": true})
	_, b3 := invokeJSON(t, eng, "agent-stop", "codex", map[string]any{"stop_hook_active": true, "last_assistant_message": "Done editing."})
	if b1["decision"] != "block" || b2["decision"] != "block" || len(b3) != 0 {
		t.Fatalf("unexpected codex-b stop sequence: b1=%+v b2=%+v b3=%+v", b1, b2, b3)
	}
	if len(alerts) != 1 || !strings.Contains(alerts[0], "[curia error]") || !strings.Contains(alerts[0], "[remote-host]") || !strings.Contains(alerts[0], "Done editing.") {
		t.Fatalf("unexpected codex-b unreported alert: %v", alerts)
	}
}

func TestWorkerStopClaudeRetriesAndErrorClearsNagCount(t *testing.T) {
	eng, home := newTestEngine(t, "zh")
	var alerts []string
	eng.RaiseAlertFn = func(text, key string) { alerts = append(alerts, text) }
	eng.PaneTextFn = func(target string) string {
		return "\x1b[36mgo test ./... PASS\x1b[0m\nPR created: #42\n❯ \n"
	}

	writeReg(t, home, map[string]registry.Worker{
		"claude-w": {"status": "PROGRESS", "agent": "claude", "window": "@9", "dir": "/tmp"},
		"agy-err":  {"status": "PROGRESS", "agent": "agy", "session": "conv-err", "dir": "/tmp"},
	})

	// 1st stop -> block, then worker-stop-failure must clear stop-nag-count.
	_, r0 := invokeJSON(t, eng, "worker-stop", "claude-w", map[string]any{"stop_hook_active": false})
	if r0["decision"] != "block" {
		t.Fatalf("expected block on 1st stop, got %+v", r0)
	}
	invokeJSON(t, eng, "worker-stop-failure", "claude-w", map[string]any{"error": "rate_limit"})
	if fileExists(filepath.Join(home, "workers", "claude-w", StopNagCountFile)) {
		t.Fatalf("worker-stop-failure must clear stop-nag-count")
	}
	alerts = nil

	// Reset to PROGRESS and run full 2-retry + alert sequence.
	_ = eng.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["claude-w"]["status"] = "PROGRESS"
		return nil
	})
	_, r1 := invokeJSON(t, eng, "worker-stop", "claude-w", map[string]any{"stop_hook_active": false})
	_, r2 := invokeJSON(t, eng, "worker-stop", "claude-w", map[string]any{"stop_hook_active": true})
	if r1["decision"] != "block" || r2["decision"] != "block" || len(alerts) != 0 {
		t.Fatalf("expected 2 blocks with 0 alerts before limit, r1=%+v r2=%+v alerts=%v", r1, r2, alerts)
	}
	_, r3 := invokeJSON(t, eng, "worker-stop", "claude-w", map[string]any{"stop_hook_active": true})
	if len(r3) != 0 || len(alerts) != 1 {
		t.Fatalf("3rd stop should allow and alert once, r3=%+v alerts=%v", r3, alerts)
	}
	if !strings.Contains(alerts[0], "[curia 异常]") || !strings.Contains(alerts[0], "claude-w") || !strings.Contains(alerts[0], "PR created: #42") || strings.Contains(alerts[0], "\x1b[") {
		t.Fatalf("unexpected claude unreported alert: %q", alerts[0])
	}

	// agy ERROR stop must also clear stop-nag-count so next turn gets full 2 retries.
	env := map[string]string{"CURIA_WORKER": "agy-err"}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	eng.writeStopNagCount("agy-err", 1)
	invokeJSON(t, eng, "agent-stop", "agy", map[string]any{
		"conversationId":    "conv-err",
		"terminationReason": "ERROR",
	})
	if fileExists(filepath.Join(home, "workers", "agy-err", StopNagCountFile)) {
		t.Fatalf("agent-stop ERROR must clear stop-nag-count")
	}
}
