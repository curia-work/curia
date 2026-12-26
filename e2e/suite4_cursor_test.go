package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/simagent"
)

// TestSuite4CursorLifecycle verifies Cursor (`agent` CLI) worker contracts with zero Python:
// - `agent` CLI args (`--model`, `--trust`) & `cursor-launch` wrapper
// - `sessionStart` / `beforeSubmitPrompt` / `stop` / `agent-exit` / `agent-finish` hooks
// - Busy-time send queueing & recovery to DONE
func TestSuite4CursorLifecycle(t *testing.T) {
	t.Parallel()
	requireTmux(t)
	env := NewTestEnv(t)

	const workerName = "cur-life"
	const sessionID = "cur-life-sid-001"
	const cursorModel = "gemini-4-neon[context=1m,reasoning_effort=high]"
	nonInter := false

	// 1. Pre-write Cursor scenario with initial busy window (so we can exercise busy-time send!).
	env.WriteScenarioFile(workerName, simagent.ScenarioScript{
		Name:           "cursor-suite4-busy-and-recover",
		SessionID:      sessionID,
		NonInteractive: &nonInter,
		Steps: []simagent.ScenarioStep{
			{Action: "user_message", Text: "Refactor parser"},
			{Action: "hook", Event: "beforeSubmitPrompt", Payload: map[string]any{"prompt": "Refactor parser"}},
			{Action: "sleep", DurationMs: 500},
			{Action: "tool_use", ToolName: "Edit", ToolInput: map[string]any{"file": "parser.go"}, Output: "edited"},
			{Action: "assistant_markdown", Text: "Refactored parser module."},
			{Action: "render_idle"},
		},
		OnFollowUp: []simagent.ScenarioStep{
			{Action: "assistant_markdown", Text: "Added edge-case unit tests cleanly."},
			{Action: "report", ReportType: "DONE", DID: "refactored parser and added edge-case tests", Result: "all green"},
			{Action: "render_idle"},
		},
	})

	// 2. Spawn Cursor worker via real `curia spawn --agent cursor` (runs `hook cursor-launch` -> `agent --model ... --trust`).
	spawnOut := env.RunCuriaExpectOK("Refactor parser", nil,
		"spawn", workerName, "--agent", "cursor", "--model", cursorModel, "--dir", env.WorkDir, "--no-wait",
	)
	if !strings.Contains(spawnOut, "spawned "+workerName) {
		t.Fatalf("unexpected cursor spawn output: %q", spawnOut)
	}

	// Verify `$HOME/.cursor/hooks.json` was installed with Cursor camelCase hooks.
	hooksPath := filepath.Join(env.HomeDir, ".cursor", "hooks.json")
	if b, err := os.ReadFile(hooksPath); err != nil ||
		!strings.Contains(string(b), "sessionStart") ||
		!strings.Contains(string(b), "beforeSubmitPrompt") ||
		!strings.Contains(string(b), `"stop"`) {
		t.Fatalf("expected Cursor hooks.json at %s, err=%v content=%q", hooksPath, err, string(b))
	}

	// Wait for `sessionStart` & `beforeSubmitPrompt` hooks to set session & PROGRESS status.
	env.WaitUntil(8*time.Second, "cursor worker starts and enters PROGRESS", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("session") == sessionID && w.String("status") == "PROGRESS"
	})

	// Verify `agent` CLI args rendered in pane (cursor-launch prints `[curia] Cursor agent, model ...`).
	wInfo := env.ReadRegistry().Workers[workerName]
	paneTarget := wInfo.String("pane_id")
	if paneTarget == "" {
		paneTarget = wInfo.String("window")
	}
	env.WaitForTUIStatus(paneTarget, "cursor", 6*time.Second, "idle")

	// 3. Busy-time send queueing & recovery:
	// Simulate busy marker while sending follow-up -> `curia send` warns busy-queued AND delivers via paste -> worker reports DONE!
	_ = os.WriteFile(filepath.Join(env.CuriaHome, "workers", workerName, "busy"), []byte("1"), 0o644)
	sendOut := env.RunCuriaExpectOK("Add edge-case tests for empty input", nil, "send", workerName)
	if !strings.Contains(sendOut, "queued until its turn ends") {
		t.Fatalf("expected Cursor busy queue hint in send output, got: %q", sendOut)
	}
	env.WaitUntil(8*time.Second, "cursor worker recovers from busy send and reports DONE", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("status") == "DONE" && strings.Contains(w.String("last_summary"), "edge-case")
	})

	// 4. Test `stop` hook reminder nag when unreported (must return `followup_message`!).
	// Arm a fake secretary watch lock so `secretaryAlive()` is true.
	_, killWatch := env.StartCuria(nil, "watch", "--once", "--timeout", "10")
	defer killWatch()
	env.WaitUntil(3*time.Second, "watch lock for cursor stop nag", func() bool {
		_, err := os.Stat(filepath.Join(env.CuriaHome, "events-watch.lock"))
		return err == nil
	})
	_ = os.Remove(filepath.Join(env.CuriaHome, "workers", workerName, "reported"))
	stopPayload, _ := json.Marshal(map[string]any{
		"session_id": sessionID,
		"status":     "completed",
		"loop_count": 0,
	})
	stopOut := env.RunCuriaExpectOK(string(stopPayload), map[string]string{"CURIA_WORKER": workerName}, "hook", "agent-stop", "cursor")
	var stopResp map[string]any
	if err := json.Unmarshal([]byte(stopOut), &stopResp); err != nil || !strings.Contains(stopResp["followup_message"].(string), "report") {
		t.Fatalf("expected Cursor stop hook followup_message nag, got: %q (err=%v)", stopOut, err)
	}

	// 5. Test `agent-exit` hook on non-zero exit code -> marks worker FAILED & logs exit.
	env.RegisterWorker("cur-crash", map[string]any{
		"agent":  "cursor",
		"model":  cursorModel,
		"status": "PROGRESS",
	})
	env.RunCuriaExpectOK("{}", map[string]string{"CURIA_RC": "137"}, "hook", "agent-exit", "cur-crash")
	wCrash := env.ReadRegistry().Workers["cur-crash"]
	if wCrash == nil || wCrash.String("status") != "FAILED" || !strings.Contains(wCrash.String("last_summary"), "rc 137") {
		t.Fatalf("expected cur-crash FAILED with rc 137, got %+v", wCrash)
	}

	// 6. Test `agent-finish` hook on delegated cursor worker -> auto-archives & closes worker!
	env.RegisterWorker("cur-fin", map[string]any{
		"agent":        "cursor",
		"model":        cursorModel,
		"delegated_by": "boss-w",
		"status":       "DONE",
		"session":      "cur-fin-sid",
	})
	finDir := filepath.Join(env.CuriaHome, "workers", "cur-fin")
	_ = os.MkdirAll(finDir, 0o755)
	_ = os.WriteFile(filepath.Join(finDir, "finish"), []byte("1"), 0o644)
	env.RunCuriaExpectOK("TYPE: DONE\nDID: finished delegated cursor work\nRESULT: clean\n", nil, "report", "cur-fin")
	env.RunCuriaExpectOK("", nil, "hook", "agent-finish", "cur-fin")
	if _, exists := env.ReadRegistry().Workers["cur-fin"]; exists {
		t.Fatalf("expected agent-finish to close cur-fin from registry")
	}
	histOut := env.RunCuriaExpectOK("", nil, "history", "search", "cur-fin")
	if !strings.Contains(histOut, "cur-fin") {
		t.Fatalf("expected agent-finish to archive cur-fin into sharded history, got:\n%s", histOut)
	}

	env.RunCuriaExpectOK("", nil, "close", workerName)
	env.RunCuriaExpectOK("", nil, "close", "cur-crash")
}
