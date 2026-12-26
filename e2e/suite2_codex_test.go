package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/transcript"
)

// TestSuite2CodexFullLifecycle verifies the complete Codex CLI worker lifecycle:
// simulated `codex` CLI via real `curia spawn`, `rollout-*.jsonl` + `token_count`
// accounting (`curia cost`), `send`, `interrupt`, `shelve`/`wake` resume, and
// `DONE`/`FAILED` report transitions with zero Python.
func TestSuite2CodexFullLifecycle(t *testing.T) {
	t.Parallel()
	requireTmux(t)
	env := NewTestEnv(t)
	env.EnableCodexAuth()

	const workerName = "cdx-life"
	const sessionID = "cdx-life-sid-001"
	nonInter := false

	env.WriteScenarioFile(workerName, simagent.ScenarioScript{
		Name:           "codex-suite2-initial",
		SessionID:      sessionID,
		NonInteractive: &nonInter,
		Steps: []simagent.ScenarioStep{
			{Action: "user_message", Text: "Profile service latency"},
			{Action: "tool_use", ToolName: "shell", ToolInput: map[string]any{"cmd": "go test ./..."}, Output: "PASS"},
			{
				Action:          "assistant_markdown",
				Text:            "## Codex Latency Analysis\n\nIdentified bottleneck in buffer pool.",
				InputTokens:     2400,
				OutputTokens:    600,
				CacheReadTokens: 1200,
			},
			{Action: "report", ReportType: "PROGRESS", DID: "profiled latency bottleneck", Next: "ready for patch instruction"},
			{Action: "render_idle"},
		},
		OnFollowUp: []simagent.ScenarioStep{
			{
				Action:          "assistant_markdown",
				Text:            "## Patch Applied\n\nReduced p99 latency by 35%.",
				InputTokens:     1100,
				OutputTokens:    320,
				CacheReadTokens: 800,
			},
			{Action: "report", ReportType: "DONE", DID: "applied buffer pool patch", Result: "p99 reduced 35%"},
			{Action: "render_idle"},
		},
	})

	// 1. Spawn Codex worker via real `curia spawn --agent codex`.
	spawnOut := env.RunCuriaExpectOK("Profile service latency", nil,
		"spawn", workerName, "--agent", "codex", "--model", "gpt-5.4", "--dir", env.WorkDir, "--no-wait",
	)
	if !strings.Contains(spawnOut, "spawned "+workerName) {
		t.Fatalf("unexpected codex spawn output: %q", spawnOut)
	}

	// Verify Codex hooks.json was installed into isolated $CODEX_HOME.
	hooksPath := filepath.Join(env.CodexDir, "hooks.json")
	if b, err := os.ReadFile(hooksPath); err != nil || !strings.Contains(string(b), "agent-start") {
		t.Fatalf("expected Codex hooks.json at %s with agent-start, err=%v body=%q", hooksPath, err, string(b))
	}

	// Wait for SessionStart + UserPromptSubmit + PROGRESS report.
	env.WaitUntil(8*time.Second, "codex worker records session and PROGRESS report", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("session") == sessionID && w.String("status") == "PROGRESS" &&
			strings.Contains(w.String("last_summary"), "profiled latency")
	})

	// 2. Verify rollout JSONL + `token_count` event + `curia cost` accounting!
	streamer := env.NewTranscriptStreamer()
	turnsRes, err := streamer.ReadTurns("codex", sessionID, transcript.ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns(codex): %v", err)
	}
	if !strings.Contains(filepath.Base(turnsRes.Path), "rollout-") || turnsRes.TotalTurns < 2 {
		t.Fatalf("unexpected codex rollout transcript: path=%q turns=%d", turnsRes.Path, turnsRes.TotalTurns)
	}
	rawRollout, err := os.ReadFile(turnsRes.Path)
	if err != nil || !strings.Contains(string(rawRollout), `"token_count"`) {
		t.Fatalf("expected token_count event in rollout JSONL: err=%v", err)
	}

	costOut := env.RunCuriaExpectOK("", nil, "cost", workerName)
	if !strings.Contains(costOut, workerName) && !strings.Contains(costOut, "gpt-5.4") {
		t.Fatalf("expected codex worker/model in `curia cost` output, got:\n%s", costOut)
	}

	// 3. Send follow-up via real `curia send` -> worker reports DONE.
	env.RunCuriaExpectOK("Apply buffer pool optimization", nil, "send", workerName)
	env.WaitUntil(8*time.Second, "codex worker reports DONE after follow-up", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("status") == "DONE" && strings.Contains(w.String("last_summary"), "buffer pool")
	})

	// 4. Exercise `curia interrupt` (sends Escape, clears busy & writes ended-unreported for Codex).
	_ = os.WriteFile(filepath.Join(env.CuriaHome, "workers", workerName, "busy"), []byte("1"), 0o644)
	intOut := env.RunCuriaExpectOK("", nil, "interrupt", workerName)
	if !strings.Contains(strings.ToLower(intOut), "interrupt") && !strings.Contains(intOut, workerName) {
		t.Fatalf("unexpected interrupt output: %q", intOut)
	}
	if _, err := os.Stat(filepath.Join(env.CuriaHome, "workers", workerName, "busy")); err == nil {
		t.Fatalf("expected codex interrupt to remove busy marker")
	}
	if _, err := os.Stat(filepath.Join(env.CuriaHome, "workers", workerName, "ended-unreported")); err != nil {
		t.Fatalf("expected ended-unreported marker after codex `curia interrupt`: %v", err)
	}

	// 5. Shelve codex worker (now that it reported DONE).
	shelveOut := env.RunCuriaExpectOK("", nil, "shelve", workerName, "--note", "ready for stress check")
	if !strings.Contains(shelveOut, "shelved "+workerName) {
		t.Fatalf("unexpected codex shelve output: %q", shelveOut)
	}
	if w := env.ReadRegistry().Workers[workerName]; w.String("status") != "SHELVED" || w.String("session") != sessionID {
		t.Fatalf("expected SHELVED codex worker with session %s, got %+v", sessionID, w)
	}

	// 6. Wake codex worker via `codex resume <sessionID>` -> emits FAILED report!
	env.WriteScenarioFile(workerName, simagent.ScenarioScript{
		Name:           "codex-suite2-wake-fail",
		NonInteractive: &nonInter,
		Steps: []simagent.ScenarioStep{
			{Action: "user_message", Text: "Run stress test"},
			{Action: "assistant_markdown", Text: "Stress test hit OOM at 10k connections."},
			{Action: "report", ReportType: "FAILED", DID: "ran 10k connection stress test", Issue: "OOM in worker pool"},
			{Action: "render_idle"},
		},
	})
	wakeOut := env.RunCuriaExpectOK("Run stress test", nil, "wake", workerName, "--no-wait")
	if !strings.Contains(wakeOut, "woke "+workerName) {
		t.Fatalf("unexpected codex wake output: %q", wakeOut)
	}
	env.WaitUntil(8*time.Second, "resumed codex worker reports FAILED", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("status") == "FAILED" && w.String("session") == sessionID
	})

	// Verify `curia log` captured both DONE and FAILED turns.
	logOut := env.RunCuriaExpectOK("", nil, "log", workerName, "-n", "10")
	if !strings.Contains(logOut, "TYPE: DONE") || !strings.Contains(logOut, "TYPE: FAILED") {
		t.Fatalf("expected both DONE and FAILED in `curia log`, got:\n%s", logOut)
	}

	// 7. Close codex worker cleanly.
	env.RunCuriaExpectOK("", nil, "close", workerName)
	if _, exists := env.ReadRegistry().Workers[workerName]; exists {
		t.Fatalf("codex worker %s still present after close", workerName)
	}
}
