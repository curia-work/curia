package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/tui"
	"github.com/curia-work/curia/internal/uds"
)

// TestSmokeClaudeSimFullLoop verifies the Claude Code simulator symlink end-to-end:
// isolated tmux + `--resume` + `--settings` real Curia Go hooks (`worker-session-start`,
// `worker-budget`, `worker-permission-done`) + permission modal approval + Claude JSONL
// transcript parsing + `curia report` + `curia watch --once` immediate wakeup.
func TestSmokeClaudeSimFullLoop(t *testing.T) {
	requireTmux(t)
	env := NewTestEnv(t)

	const workerName = "cc-smoke"
	const sessionID = "cc-resumed-001"

	// Register worker initially as STARTING so real hooks prove STARTING -> PROGRESS -> DONE.
	env.RegisterWorker(workerName, map[string]any{
		"agent":  "claude",
		"model":  "claude-opus-4-7-sim",
		"status": "STARTING",
	})

	// Write Claude Code --settings JSON invoking real native Go `curia hook` commands + Stop marker.
	hookLog := filepath.Join(env.RootDir, "cc-hooks.jsonl")
	settingsPath := filepath.Join(env.RootDir, "claude-settings.json")
	settingsDoc := map[string]any{
		"hooks": map[string]any{
			"SessionStart": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{"type": "command", "command": "curia hook worker-session-start " + workerName},
					},
				},
			},
			"PreToolUse": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{"type": "command", "command": "curia hook worker-budget " + workerName},
					},
				},
			},
			"PostToolUse": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{"type": "command", "command": "curia hook worker-permission-done " + workerName},
					},
				},
			},
			"Stop": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{"type": "command", "command": "cat >/dev/null && echo claude-stop-fired"},
					},
				},
			},
		},
	}
	sb, _ := json.Marshal(settingsDoc)
	if err := os.WriteFile(settingsPath, sb, 0o644); err != nil {
		t.Fatal(err)
	}

	// Start blocking `curia watch --once --timeout 10` BEFORE worker reports.
	waitWatch, killWatch := env.StartCuria(nil, "watch", "--once", "--timeout", "10")
	defer killWatch()
	// Wait briefly until watch lock is acquired so report sees secretary alive!
	env.WaitUntil(3*time.Second, "watch lock file created", func() bool {
		_, err := os.Stat(filepath.Join(env.CuriaHome, "events-watch.lock"))
		return err == nil
	})

	// Launch `claude` symlink via PATH in isolated tmux!
	_, paneID := env.TmuxLaunch(workerName, []string{
		"claude",
		"--dangerously-skip-permissions",
		"--resume", sessionID,
		"--settings", settingsPath,
		"--scenario", "claude_permission_gui_approve",
		"--worker-name", workerName,
		"--hook-log", hookLog,
		"--emit-reports",
		"--step-delay", "0.02",
		"--work-dir", env.WorkDir,
	}, nil)

	// 1. Wait for permission modal via internal/tui projector.
	permState := env.WaitForTUIStatus(paneID, "claude", 6*time.Second, "waiting_permission")
	if permState.PromptDialog == nil || permState.PromptDialog.Kind != "permission" {
		t.Fatalf("expected permission dialog, got %+v", permState.PromptDialog)
	}

	// Verify SessionStart hook already recorded sessionID and PostToolUse (Read) moved STARTING -> PROGRESS.
	env.WaitUntil(3*time.Second, "claude hooks updated registry", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("session") == sessionID && w.String("status") == "PROGRESS"
	})

	// 2. Approve permission prompt with key "1" -> simulator completes Bash, emits DONE report, settles idle.
	env.TmuxSendKeys(paneID, "1")
	idleState := env.WaitForTUIStatus(paneID, "claude", 6*time.Second, "idle")
	if idleState.HasUserDraft {
		t.Fatalf("Claude dim placeholder falsely treated as user draft: %q", idleState.UserDraftText)
	}

	// 3. Verify `curia watch --once` woke up immediately with the worker's DONE report!
	watchOut, watchErr, watchCode := waitWatch()
	if watchCode != 0 {
		t.Fatalf("curia watch failed (code=%d): stderr=%q stdout=%q", watchCode, watchErr, watchOut)
	}
	if !strings.Contains(watchOut, workerName) || !strings.Contains(watchOut, "TYPE: DONE") {
		t.Fatalf("curia watch output missing expected report:\n%s", watchOut)
	}

	// 4. Verify registry status transitioned to DONE and Claude JSONL transcript parses cleanly.
	if st := env.ReadRegistry().Workers[workerName].String("status"); st != "DONE" {
		t.Fatalf("expected worker status DONE, got %q", st)
	}
	streamer := env.NewTranscriptStreamer()
	turnsRes, err := streamer.ReadTurns("claude", sessionID, transcript.ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns(claude): %v", err)
	}
	if turnsRes.TotalTurns < 2 {
		t.Fatalf("expected >=2 claude turns, got %d (path=%q)", turnsRes.TotalTurns, turnsRes.Path)
	}
	var allMD strings.Builder
	for _, b := range turnsRes.Turns[len(turnsRes.Turns)-1].Blocks {
		allMD.WriteString(b.RawMarkdown)
	}
	if !strings.Contains(allMD.String(), "Approved Bash command executed cleanly") {
		t.Fatalf("missing approved markdown in claude transcript:\n%s", allMD.String())
	}

	// 5. Verify Stop hook fired in hook audit log.
	rawHooks, err := os.ReadFile(hookLog)
	if err != nil {
		t.Fatalf("read hook log: %v", err)
	}
	if !strings.Contains(string(rawHooks), `"event":"Stop"`) || !strings.Contains(string(rawHooks), "claude-stop-fired") {
		t.Fatalf("expected Stop hook in audit log:\n%s", string(rawHooks))
	}
}

// TestSmokeAgySimFullLoop verifies the Agy simulator symlink end-to-end:
// isolated tmux + agy_trust_dialog + \x1b[90m gray ghost protection + Agy hooks.json +
// UDS `agent-start`/`agent-prompt`/`agent-stop` hooks + transcript_full.jsonl hydration +
// `curia report` + `curia watch --once` wakeup.
func TestSmokeAgySimFullLoop(t *testing.T) {
	requireTmux(t)
	env := NewTestEnv(t)

	const workerName = "agy-smoke"
	const convID = "agy-conv-001"

	env.RegisterWorker(workerName, map[string]any{
		"agent":  "agy",
		"model":  "gemini-4-neon-high",
		"status": "STARTING",
	})

	// Start Go Daemon (with embedded UDS control server) so hooks & report/watch run over UDS fast path!
	dh := env.StartDaemon(false)
	_ = dh

	// Write Agy hooks.json capturing SessionStart, PreInvocation, PostToolUse, Stop.
	hookLog := filepath.Join(env.RootDir, "agy-hooks.jsonl")
	hooksJSON := map[string]any{
		"hooks": map[string]any{
			"SessionStart":  []any{map[string]any{"command": "cat >/dev/null && echo agy-start"}},
			"PreInvocation": []any{map[string]any{"command": "cat >/dev/null && echo agy-preinv"}},
			"PostToolUse":   []any{map[string]any{"command": "cat >/dev/null && echo agy-posttool"}},
			"Stop":          []any{map[string]any{"command": "cat >/dev/null && echo agy-stop"}},
		},
	}
	hb, _ := json.Marshal(hooksJSON)
	if err := os.WriteFile(filepath.Join(env.AgyConfigDir, "hooks.json"), hb, 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify UDS native Go agent-start / agent-prompt hooks transition STARTING -> PROGRESS.
	udsClient := uds.NewClient(config.ControlSocketPath(env.CuriaHome))
	if resp, err := udsClient.Call("hook.invoke", map[string]any{
		"event":      "agent-start",
		"name":       workerName,
		"stdin_json": map[string]any{"conversationId": convID, "rootConversationId": convID},
	}, uds.DefaultContext()); err != nil || resp.Error != nil {
		t.Fatalf("UDS agent-start failed: err=%v resp=%+v", err, resp)
	}
	if resp, err := udsClient.Call("hook.invoke", map[string]any{
		"event":      "agent-prompt",
		"name":       workerName,
		"stdin_json": map[string]any{"conversationId": convID, "rootConversationId": convID, "invocationNum": 0},
	}, uds.DefaultContext()); err != nil || resp.Error != nil {
		t.Fatalf("UDS agent-prompt failed: err=%v resp=%+v", err, resp)
	}
	if st := env.ReadRegistry().Workers[workerName].String("status"); st != "PROGRESS" {
		t.Fatalf("expected UDS agent-prompt to transition STARTING->PROGRESS, got %q", st)
	}

	// Start `curia watch --once` (connects over daemon.sock UDS streaming 0ms wakeup!).
	waitWatch, killWatch := env.StartCuria(nil, "watch", "--once", "--timeout", "10")
	defer killWatch()
	time.Sleep(120 * time.Millisecond)

	// Launch `agy` symlink in isolated tmux with `agy_trust_dialog`.
	_, paneID := env.TmuxLaunch(workerName, []string{
		"agy",
		"--yolo",
		"--resume", convID,
		"--scenario", "agy_trust_dialog",
		"--worker-name", workerName,
		"--hook-log", hookLog,
		"--emit-reports",
		"--step-delay", "0.02",
		"--work-dir", env.WorkDir,
	}, nil)

	// 1. Detect trust dialog modal via internal/tui projector.
	trustState := env.WaitForTUIStatus(paneID, "agy", 6*time.Second, "waiting_permission")
	if trustState.PromptDialog == nil || trustState.PromptDialog.Kind != "trust" {
		t.Fatalf("expected agy trust dialog, got %+v", trustState.PromptDialog)
	}

	// 2. Approve trust folder via Enter -> completes turn, writes transcript + transcript_full, emits report.
	env.TmuxSendKeys(paneID, "Enter")
	idleState := env.WaitForTUIStatus(paneID, "agy", 6*time.Second, "idle")
	if idleState.HasUserDraft {
		t.Fatalf("agy \\x1b[90m gray ghost placeholder misclassified as user draft: %q", idleState.UserDraftText)
	}
	rawPane := env.TmuxCapturePane(paneID, true)
	if !strings.Contains(rawPane, "\x1b[90m") {
		t.Fatalf("expected \\x1b[90m gray ANSI sequence in agy pane capture")
	}

	// 3. Verify `curia watch --once` woke up immediately with Agy worker's DONE report!
	watchOut, watchErr, watchCode := waitWatch()
	if watchCode != 0 {
		t.Fatalf("curia watch failed (code=%d): stderr=%q stdout=%q", watchCode, watchErr, watchOut)
	}
	if !strings.Contains(watchOut, workerName) || !strings.Contains(watchOut, "TYPE: DONE") {
		t.Fatalf("watch output missing agy report:\n%s", watchOut)
	}

	// 4. Verify Agy transcript_full.jsonl hydration & live_steps via internal/transcript.Streamer.
	streamer := env.NewTranscriptStreamer()
	res, err := streamer.ReadTurns("agy", convID, transcript.ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns(agy): %v", err)
	}
	if res.TotalTurns < 2 {
		t.Fatalf("expected >=2 agy turns, got %d", res.TotalTurns)
	}
	if len(res.LiveSteps) == 0 || res.LiveSteps[0].Title != "Inspect core modules" {
		t.Fatalf("expected agy live_steps, got %+v", res.LiveSteps)
	}
	var md strings.Builder
	for _, b := range res.Turns[len(res.Turns)-1].Blocks {
		md.WriteString(b.RawMarkdown)
	}
	if !strings.Contains(md.String(), "| Module | Engine Role | Verification |") {
		t.Fatalf("expected hydrated full markdown from transcript_full.jsonl, got:\n%s", md.String())
	}

	// 5. Verify hooks.json events fired and UDS agent-stop clears busy marker.
	rawHooks, err := os.ReadFile(hookLog)
	if err != nil {
		t.Fatalf("read agy hook log: %v", err)
	}
	for _, want := range []string{"agy-start", "agy-preinv", "agy-posttool", "agy-stop"} {
		if !strings.Contains(string(rawHooks), want) {
			t.Errorf("missing %q in agy hook log:\n%s", want, string(rawHooks))
		}
	}
	if resp, err := udsClient.Call("hook.invoke", map[string]any{
		"event":      "agent-stop",
		"name":       workerName,
		"stdin_json": map[string]any{"conversationId": convID, "rootConversationId": convID},
	}, uds.DefaultContext()); err != nil || resp.Error != nil {
		t.Fatalf("UDS agent-stop failed: err=%v resp=%+v", err, resp)
	}
}

// TestSmokeCodexSimFullLoop verifies the Codex simulator symlink end-to-end:
// isolated tmux + `codex resume <sid>` + scripted scenario (429 retry + rollout JSONL +
// hook + `curia report` + `curia watch --once` wakeup).
func TestSmokeCodexSimFullLoop(t *testing.T) {
	requireTmux(t)
	env := NewTestEnv(t)

	const workerName = "cdx-smoke"
	const sessionID = "cdx-rollout-001"

	env.RegisterWorker(workerName, map[string]any{
		"agent":  "codex",
		"model":  "gpt-6.1-sol",
		"status": "STARTING",
	})

	hookLog := filepath.Join(env.RootDir, "cdx-hooks.jsonl")
	nonInter := false
	scPath := env.WriteScenarioFile(workerName, simagent.ScenarioScript{
		Name:           "codex-smoke",
		NonInteractive: &nonInter,
		Hooks: map[string][]string{
			"agent-start": {"cat >/dev/null && echo codex-agent-start"},
			"agent-stop":  {"cat >/dev/null && echo codex-agent-stop"},
		},
		Steps: []simagent.ScenarioStep{
			{Action: "user_message", Text: "Verify codex rollout and 429 recovery"},
			{Action: "render_retry", Attempt: 1, Total: 3},
			{Action: "sleep", DurationMs: 450},
			{Action: "tool_use", ToolName: "shell", ToolInput: map[string]any{"cmd": "go test ./..."}, Output: "ok"},
			{Action: "assistant_markdown", Text: "## Codex Summary\n\nRecovered from 429 and completed verification.", InputTokens: 900, OutputTokens: 210, CacheReadTokens: 300},
			{Action: "report", ReportType: "DONE", DID: "Codex rollout verified", Result: "all checks green"},
			{Action: "hook", Event: "agent-stop", Payload: map[string]any{"status": "completed"}},
			{Action: "render_idle"},
		},
	})

	waitWatch, killWatch := env.StartCuria(nil, "watch", "--once", "--timeout", "10")
	defer killWatch()
	env.WaitUntil(3*time.Second, "watch lock file created", func() bool {
		_, err := os.Stat(filepath.Join(env.CuriaHome, "events-watch.lock"))
		return err == nil
	})

	// Launch `codex resume <sid>` symlink in isolated tmux!
	_, paneID := env.TmuxLaunch(workerName, []string{
		"codex",
		"resume", sessionID,
		"-m", "gpt-6.1-sol",
		"--dangerously-bypass-approvals-and-sandbox",
		"--scenario-file", scPath,
		"--worker-name", workerName,
		"--hook-log", hookLog,
		"--work-dir", env.WorkDir,
	}, nil)

	// 1. Observe transient 429 retry state via internal/tui projector.
	retryState := env.WaitForTUIStatus(paneID, "codex", 4*time.Second, "api_retry")
	if !strings.Contains(retryState.SpinnerText, "429 Too Many Requests") {
		t.Fatalf("expected 429 retry spinner text, got %q", retryState.SpinnerText)
	}

	// 2. Wait for automatic recovery to idle.
	env.WaitForTUIStatus(paneID, "codex", 6*time.Second, "idle")

	// 3. Verify `curia watch --once` woke up with Codex DONE report!
	watchOut, watchErr, watchCode := waitWatch()
	if watchCode != 0 {
		t.Fatalf("curia watch failed (code=%d): stderr=%q stdout=%q", watchCode, watchErr, watchOut)
	}
	if !strings.Contains(watchOut, workerName) || !strings.Contains(watchOut, "Codex rollout verified") {
		t.Fatalf("watch output missing codex report:\n%s", watchOut)
	}

	// 4. Verify Codex rollout-*.jsonl parsed by internal/transcript.Streamer!
	streamer := env.NewTranscriptStreamer()
	res, err := streamer.ReadTurns("codex", sessionID, transcript.ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns(codex): %v", err)
	}
	if res.TotalTurns < 2 {
		t.Fatalf("expected >=2 codex turns, got %d (path=%q)", res.TotalTurns, res.Path)
	}
	if !strings.Contains(filepath.Base(res.Path), "rollout-") {
		t.Fatalf("expected rollout-*.jsonl path, got %q", res.Path)
	}
	rawHooks, err := os.ReadFile(hookLog)
	if err != nil {
		t.Fatalf("read codex hook log: %v", err)
	}
	if !strings.Contains(string(rawHooks), "codex-agent-start") || !strings.Contains(string(rawHooks), "codex-agent-stop") {
		t.Fatalf("missing codex hooks in audit log:\n%s", string(rawHooks))
	}
}

// TestSmokeDaemonSimRunCursorAndBatchReview verifies:
// - Native Go `curia sim` CLI and Go Daemon `POST /api/sim/run`
// - `claude` `inline_batch_review_roundtrip` via Daemon `POST /api/reviews/submit` + `tmux -CC` paste
// - `cursor` (`agent` symlink) pane capture fallback via `tui.ExtractCleanBodyBlocks`
func TestSmokeDaemonSimRunCursorAndBatchReview(t *testing.T) {
	requireTmux(t)
	env := NewTestEnv(t)

	// 1. Native Go `curia sim cursor normal_lifecycle --json` (zero Python!)
	out, stderr, code := env.RunCuria("", nil,
		"sim", "cursor", "normal_lifecycle",
		"--name", "cur-cli",
		"--socket", env.TmuxSocket,
		"--tmux-session", env.TmuxSession,
		"--sim-bin", env.SimBin,
		"--step-delay", "0.02",
		"--json",
	)
	if code != 0 {
		t.Fatalf("curia sim cursor failed (code=%d): stderr=%q stdout=%q", code, stderr, out)
	}
	env.tmuxStarted = true
	var cliRes map[string]any
	if err := json.Unmarshal([]byte(out), &cliRes); err != nil {
		t.Fatalf("invalid curia sim --json output: %v\n%s", err, out)
	}
	curPane, _ := cliRes["pane_id"].(string)
	if !strings.HasPrefix(curPane, "%") {
		t.Fatalf("expected valid cursor pane_id, got %+v", cliRes)
	}
	env.WaitForTUIStatus(curPane, "cursor", 6*time.Second, "idle")
	blocks := tui.ExtractCleanBodyBlocks(env.TmuxCapturePane(curPane, true), "cursor")
	foundCursor := false
	for _, b := range blocks {
		if b.Role == "assistant" && strings.Contains(b.Text, "Control Mode bridge") {
			foundCursor = true
			break
		}
	}
	if !foundCursor {
		t.Fatalf("expected cursor capture fallback blocks, got %+v", blocks)
	}

	// 2. Go Daemon with attached `tmux -CC` bridge -> `POST /api/sim/run` for `inline_batch_review_roundtrip`
	// (uses daemon's configured tmux_socket from config.json; client-supplied tmux_socket is rejected!)
	dh := env.StartDaemon(true)

	// 2a. HTTP security hardening checks:
	// - Reject arbitrary client-supplied tmux_socket (400)
	sockStatus, _ := dh.DoJSON(t, "POST", "/api/sim/run", map[string]any{
		"engine":      "claude",
		"scenario":    "normal_lifecycle",
		"name":        "bad-sock",
		"tmux_socket": "orphan-client-sock",
	})
	if sockStatus != 400 {
		t.Fatalf("expected 400 for client-supplied tmux_socket, got %d", sockStatus)
	}
	// - Reject out-of-bounds scenario_file (403)
	escStatus, _ := dh.DoJSON(t, "POST", "/api/sim/run", map[string]any{
		"engine":        "claude",
		"scenario_file": "../escape.json",
		"name":          "bad-escape",
	})
	if escStatus != 403 {
		t.Fatalf("expected 403 for traversal scenario_file, got %d", escStatus)
	}
	// - Reject malformed JSON scenario_file inside sim-scenarios/ (400) with zero registry leak
	scDir := filepath.Join(env.CuriaHome, "sim-scenarios")
	_ = os.MkdirAll(scDir, 0o755)
	if err := os.WriteFile(filepath.Join(scDir, "malformed.json"), []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	badJSONStatus, _ := dh.DoJSON(t, "POST", "/api/sim/run", map[string]any{
		"engine":        "claude",
		"scenario_file": "malformed.json",
		"name":          "bad-json",
	})
	if badJSONStatus != 400 {
		t.Fatalf("expected 400 for invalid JSON scenario_file, got %d", badJSONStatus)
	}
	if _, leaked := env.ReadRegistry().Workers["bad-json"]; leaked {
		t.Fatal("malformed scenario_file leaked worker into registry.json")
	}

	// - Verify HTTP 429 when active simulated worker concurrency cap is reached
	for i := 0; i < simagent.DefaultMaxActiveSimulated; i++ {
		env.RegisterWorker("cap-sim-"+string(intToBytes(i)), map[string]any{
			"agent":     "claude",
			"simulated": true,
			"status":    "working",
		})
	}
	capStatus, _ := dh.DoJSON(t, "POST", "/api/sim/run", map[string]any{
		"engine":   "claude",
		"scenario": "normal_lifecycle",
		"name":     "over-cap",
	})
	if capStatus != 429 {
		t.Fatalf("expected 429 Too Many Requests when simulated cap reached, got %d", capStatus)
	}
	// Mark synthetic cap workers shelved so cc-review launch proceeds cleanly.
	for i := 0; i < simagent.DefaultMaxActiveSimulated; i++ {
		env.RegisterWorker("cap-sim-"+string(intToBytes(i)), map[string]any{
			"agent":     "claude",
			"simulated": true,
			"status":    "SHELVED",
		})
	}

	status, runRes := dh.DoJSON(t, "POST", "/api/sim/run", map[string]any{
		"engine":       "claude",
		"scenario":     "inline_batch_review_roundtrip",
		"name":         "cc-review",
		"tmux_session": env.TmuxSession,
	})
	if status != 201 {
		t.Fatalf("POST /api/sim/run returned %d: %+v", status, runRes)
	}
	if runRes["simulated"] != true {
		t.Fatalf("expected simulated=true, got %+v", runRes)
	}

	// Duplicate active session name must return 409 Conflict
	dupStatus, _ := dh.DoJSON(t, "POST", "/api/sim/run", map[string]any{
		"engine":       "claude",
		"scenario":     "normal_lifecycle",
		"name":         "cc-review",
		"tmux_session": env.TmuxSession,
	})
	if dupStatus != 409 {
		t.Fatalf("expected 409 Conflict for duplicate active sim session, got %d", dupStatus)
	}

	// Wait for initial architecture proposal turn & idle state
	var proposalTurnID string
	env.WaitUntil(8*time.Second, "cc-review initial proposal turn", func() bool {
		c, d := dh.DoJSON(t, "GET", "/api/sessions/cc-review/turns", nil)
		if c != 200 {
			return false
		}
		tuiMap, _ := d["tui_state"].(map[string]any)
		turns, _ := d["turns"].([]any)
		if tuiMap["status"] != "idle" || len(turns) < 2 {
			return false
		}
		last, _ := turns[len(turns)-1].(map[string]any)
		proposalTurnID, _ = last["turn_id"].(string)
		return proposalTurnID != ""
	})

	// Submit 2 inline annotations -> tmux -CC bracketed paste -> single assistant reply with #1 and #2!
	subCode, subRes := dh.DoJSON(t, "POST", "/api/reviews/submit", map[string]any{
		"target_session": "cc-review",
		"route_mode":     "direct",
		"summary_note":   "Apply both in one turn",
		"items": []map[string]any{
			{
				"comment": "Add reconnect backoff cap",
				"anchor": map[string]any{
					"source_type":     "turn",
					"source_id":       "cc-review",
					"turn_id":         proposalTurnID,
					"block_index":     1,
					"section_heading": "1. Control Plane",
					"quote":           map[string]any{"exact": "Single-connection `tmux -CC -u` control bridge"},
				},
			},
			{
				"comment": "Clarify partial JSONL line guard",
				"anchor": map[string]any{
					"source_type":     "turn",
					"source_id":       "cc-review",
					"turn_id":         proposalTurnID,
					"block_index":     2,
					"section_heading": "2. Transcript Pipeline",
					"quote":           map[string]any{"exact": "Incremental byte-offset JSONL reader"},
				},
			},
		},
	})
	if subCode != 200 || subRes["ok"] != true {
		t.Fatalf("POST /api/reviews/submit failed (%d): %+v", subCode, subRes)
	}
	dr, _ := subRes["delivery"].(map[string]any)
	if dr == nil {
		dr, _ = subRes["deliver_result"].(map[string]any)
	}
	if dr["via"] != "tmux_cc" {
		t.Fatalf("expected review delivery via tmux_cc, got subRes=%+v", subRes)
	}

	env.WaitUntil(8*time.Second, "cc-review single-turn batch review reply", func() bool {
		c, d := dh.DoJSON(t, "GET", "/api/sessions/cc-review/turns", nil)
		if c != 200 {
			return false
		}
		turns, _ := d["turns"].([]any)
		if len(turns) < 4 {
			return false
		}
		last, _ := turns[len(turns)-1].(map[string]any)
		if last["role"] != "assistant" {
			return false
		}
		b, _ := json.Marshal(last["blocks"])
		s := string(b)
		return strings.Contains(s, "Add reconnect backoff cap") &&
			strings.Contains(s, "Clarify partial JSONL line guard") &&
			strings.Contains(s, "APPLIED_REVIEW_ITEMS = [1, 2]")
	})
}

// TestSmokeIsolatedTmuxZeroLeftovers verifies that the E2E harness creates its socket
// strictly under its isolated TMUX_TMPDIR (never touching /tmp default socket) and cleans up cleanly.
func TestSmokeIsolatedTmuxZeroLeftovers(t *testing.T) {
	requireTmux(t)
	env := NewTestEnv(t)

	_, paneID := env.TmuxLaunch("iso-check", []string{
		"claude",
		"--scenario", "normal_lifecycle",
		"--step-delay", "0.02",
		"--work-dir", env.WorkDir,
	}, nil)
	env.WaitForTUIStatus(paneID, "claude", 6*time.Second, "idle")

	expectedSock := filepath.Join(env.TmuxTmpDir, "tmux-"+strings.TrimSpace(uidStr()), env.TmuxSocket)
	if _, err := os.Stat(expectedSock); err != nil {
		t.Fatalf("expected isolated tmux socket at %s: %v", expectedSock, err)
	}
	defaultTmpSock := filepath.Join("/tmp", "tmux-"+strings.TrimSpace(uidStr()), env.TmuxSocket)
	if _, err := os.Stat(defaultTmpSock); err == nil {
		t.Fatalf("unexpected tmux socket leaked into /tmp: %s", defaultTmpSock)
	}

	env.Cleanup()
	if _, err := env.TmuxRun("list-sessions"); err == nil {
		t.Fatalf("expected isolated tmux server to be dead after Cleanup()")
	}
}

func uidStr() string {
	return json.Number(string(intToBytes(os.Getuid()))).String()
}

func intToBytes(n int) []byte {
	if n == 0 {
		return []byte{'0'}
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return digits
}
