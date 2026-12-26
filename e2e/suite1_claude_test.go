package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/worker"
)

// TestSuite1ClaudeCodeFullLifecycle exercises the full Claude Code worker lifecycle
// using the real compiled pure-Go `curia` binary and `claude` symlink (zero Python):
// spawn -> STARTING -> PROGRESS -> permission modal & approve -> send -> WAITING ->
// BLOCKED / NEED_DECISION -> queue / notice -> shelve -> wake (mismatch rollback +
// real SessionStart confirmation) -> DONE -> archive -> close + leftovers protection.
func TestSuite1ClaudeCodeFullLifecycle(t *testing.T) {
	t.Parallel()
	requireTmux(t)
	env := NewTestEnv(t)

	const workerName = "cc-life"
	const sessionID = "cc-life-sid-001"
	nonInter := false

	// 1. Pre-seed deterministic Claude Code scenario (auto-discovered via `-n cc-life`).
	env.WriteScenarioFile(workerName, simagent.ScenarioScript{
		Name:           "claude-suite1-initial",
		SessionID:      sessionID,
		NonInteractive: &nonInter,
		Steps: []simagent.ScenarioStep{
			{Action: "user_message", Text: "Implement feature X with verification"},
			// First non-report tool triggers PostToolUse -> worker-permission-done -> STARTING -> PROGRESS.
			{Action: "tool_use", ToolName: "Read", ToolInput: map[string]any{"file_path": "main.go"}, Output: "package main"},
			// Permission modal triggers PermissionRequest -> worker-permission -> WAITING_PERMISSION.
			{Action: "permission_dialog", Command: "go test ./...", Title: "Run unit tests"},
			// Post-approval Bash tool triggers PostToolUse -> worker-permission-done -> PROGRESS.
			{Action: "tool_use", ToolName: "Bash", ToolInput: map[string]any{"command": "go test ./..."}, Output: "ok"},
			{Action: "assistant_markdown", Text: "## Initial Implementation\n\nFeature X scaffolded cleanly.", InputTokens: 800, OutputTokens: 180},
			{Action: "render_idle"},
		},
		OnFollowUp: []simagent.ScenarioStep{
			{Action: "assistant_markdown", Text: "Waiting on CI verification job."},
			{Action: "report", ReportType: "WAITING", DID: "triggered CI pipeline", Next: "collect CI results"},
			{Action: "render_idle"},
		},
	})

	// 2. Spawn worker via real `curia spawn` CLI (zero Python!).
	spawnOut := env.RunCuriaExpectOK("Implement feature X", nil,
		"spawn", workerName, "--agent", "claude", "--dir", env.WorkDir, "--no-wait",
	)
	if !strings.Contains(spawnOut, "spawned "+workerName) {
		t.Fatalf("unexpected spawn output: %q", spawnOut)
	}

	// Verify STARTING -> SessionStart recorded session -> PermissionRequest -> WAITING_PERMISSION.
	var paneID string
	env.WaitUntil(8*time.Second, "claude worker enters WAITING_PERMISSION with session recorded", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		if w == nil {
			return false
		}
		paneID = w.String("pane_id")
		if paneID == "" {
			paneID = w.String("window")
		}
		return w.String("session") == sessionID && w.String("status") == "WAITING_PERMISSION"
	})

	// Confirm TUI projector sees the live permission dialog.
	permState := env.WaitForTUIStatus(paneID, "claude", 6*time.Second, "waiting_permission")
	if permState.PromptDialog == nil || permState.PromptDialog.Kind != "permission" {
		t.Fatalf("expected permission dialog, got %+v", permState.PromptDialog)
	}

	// 3. Approve permission modal with key "1" -> PostToolUse transitions back to PROGRESS & settles idle.
	env.TmuxSendKeys(paneID, "1")
	env.WaitUntil(6*time.Second, "claude worker returns to PROGRESS after permission approval", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("status") == "PROGRESS"
	})
	env.WaitForTUIStatus(paneID, "claude", 6*time.Second, "idle")

	// 4. Send follow-up via real `curia send` -> worker reports WAITING.
	sendOut := env.RunCuriaExpectOK("Run CI check and wait for it", nil, "send", workerName)
	if !strings.Contains(sendOut, "sent to "+workerName) {
		t.Fatalf("unexpected send output: %q", sendOut)
	}
	env.WaitUntil(6*time.Second, "claude worker reports WAITING", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("status") == "WAITING"
	})

	// 5. Exercise BLOCKED & NEED_DECISION transitions via real `curia report`.
	env.RunCuriaExpectOK("TYPE: BLOCKED\nISSUE: staging registry unreachable\nNEED: verify VPN\n", nil, "report", workerName)
	if st := env.ReadRegistry().Workers[workerName].String("status"); st != "BLOCKED" {
		t.Fatalf("expected BLOCKED status, got %q", st)
	}

	env.RunCuriaExpectOK("TYPE: NEED_DECISION\nASK: Canary 10% or blue-green rollout?\n", nil, "report", workerName)
	wND := env.ReadRegistry().Workers[workerName]
	if wND.String("status") != "NEED_DECISION" || !strings.Contains(wND.String("pending_ask"), "Canary") {
		t.Fatalf("expected NEED_DECISION with pending_ask, got status=%q ask=%q", wND.String("status"), wND.String("pending_ask"))
	}

	// 6. Exercise `curia queue` & `curia notice` end-to-end.
	qAddOut := env.RunCuriaExpectOK("", nil, "queue", "add", "--worker", workerName, "Canary 10% or blue-green rollout?")
	if !strings.Contains(qAddOut, "#1") {
		t.Fatalf("expected queue item #1, got: %q", qAddOut)
	}
	env.RunCuriaExpectOK("", nil, "queue", "move", "1", "doing")
	qOpenList := env.RunCuriaExpectOK("", nil, "queue", "list", "--all")
	if !strings.Contains(qOpenList, "Canary 10%") {
		t.Fatalf("expected open item #1 in queue list, got:\n%s", qOpenList)
	}
	env.RunCuriaExpectOK("", nil, "queue", "move", "1", "done", "--note", "Canary 10%")
	qShown := env.RunCuriaExpectOK("", nil, "show", "1")
	if !strings.Contains(qShown, "Canary 10%") {
		t.Fatalf("expected decided item #1 in `curia show 1`, got:\n%s", qShown)
	}

	nAddOut := env.RunCuriaExpectOK("", nil, "notice", "add", "--from", workerName, "Rotate staging API key")
	if !strings.Contains(nAddOut, "#") {
		t.Fatalf("unexpected notice add output: %q", nAddOut)
	}
	nList := env.RunCuriaExpectOK("", nil, "notice", "list")
	if !strings.Contains(nList, "Rotate staging API key") {
		t.Fatalf("expected notice in list, got:\n%s", nList)
	}
	env.RunCuriaExpectOK("", nil, "notice", "done", "2")

	// 7. Report DONE, then shelve with handoff brief.
	env.RunCuriaExpectOK("TYPE: DONE\nDID: Feature X ready for staging\nRESULT: all tests green\n", nil, "report", workerName)
	shelveOut := env.RunCuriaExpectOK("", nil, "shelve", workerName, "--note", "paused before deploy", "--handoff")
	if !strings.Contains(shelveOut, "shelved "+workerName) {
		t.Fatalf("unexpected shelve output: %q", shelveOut)
	}
	wShelved := env.ReadRegistry().Workers[workerName]
	if wShelved.String("status") != "SHELVED" || wShelved.String("session") != sessionID {
		t.Fatalf("expected SHELVED with session %s, got %+v", sessionID, wShelved)
	}
	if _, err := os.Stat(wShelved.String("handoff")); err != nil {
		t.Fatalf("expected handoff brief file %q to exist: %v", wShelved.String("handoff"), err)
	}

	// 8a. Wake mismatch rollback: simulator emits a DIFFERENT session_id in SessionStart ->
	// `curia wake` MUST detect mismatch, fail non-zero, kill window, and roll back to SHELVED!
	env.WriteScenarioFile(workerName, simagent.ScenarioScript{
		Name:           "claude-suite1-wake-mismatch",
		SessionID:      "cc-mismatched-sid-999",
		NonInteractive: &nonInter,
		Steps: []simagent.ScenarioStep{
			{Action: "render_idle"},
		},
	})
	wakeBadOut, wakeBadErr, wakeBadCode := env.RunCuria("Continue deployment", nil, "wake", workerName)
	if wakeBadCode == 0 {
		t.Fatalf("expected wake to fail on SessionStart mismatch, got exit 0 (stdout=%q stderr=%q)", wakeBadOut, wakeBadErr)
	}
	if !strings.Contains(wakeBadErr, "resumed as a different session") {
		t.Fatalf("expected mismatch error message, got stderr=%q", wakeBadErr)
	}
	wRolled := env.ReadRegistry().Workers[workerName]
	if wRolled.String("status") != "SHELVED" || wRolled.String("session") != sessionID || wRolled.String("window") != "" {
		t.Fatalf("expected clean rollback to SHELVED with original session %s, got %+v", sessionID, wRolled)
	}

	// 8b. Real SessionStart confirmation wake: clear SessionID override so `--resume <sessionID>` matches!
	env.WriteScenarioFile(workerName, simagent.ScenarioScript{
		Name:           "claude-suite1-wake-ok",
		NonInteractive: &nonInter,
		Steps: []simagent.ScenarioStep{
			{Action: "user_message", Text: "Finalize release"},
			{Action: "assistant_markdown", Text: "Release finalized cleanly."},
			{Action: "report", ReportType: "DONE", DID: "finalized release after wake", Result: "v1.0 shipped"},
			{Action: "render_idle"},
		},
	})
	wakeOut := env.RunCuriaExpectOK("Finalize release", nil, "wake", workerName)
	if !strings.Contains(wakeOut, "woke "+workerName) {
		t.Fatalf("unexpected wake output: %q", wakeOut)
	}
	env.WaitUntil(6*time.Second, "woken claude worker reports DONE with woken_at recorded", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("status") == "DONE" && w.String("woken_at") != "" && w.String("session") == sessionID
	})

	// 9. Archive worker -> verify history markdown & INDEX.md.
	archOut := env.RunCuriaExpectOK("", nil, "archive", workerName, "--summary", "Feature X shipped", "--tags", "e2e,claude")
	if !strings.Contains(archOut, "archived →") {
		t.Fatalf("unexpected archive output: %q", archOut)
	}
	wArch := env.ReadRegistry().Workers[workerName]
	if wArch.String("archived") == "" {
		t.Fatalf("expected registry archived field to be populated")
	}
	idxBytes, err := os.ReadFile(filepath.Join(env.CuriaHome, "history", "INDEX.md"))
	if err != nil || !strings.Contains(string(idxBytes), "Feature X shipped") {
		t.Fatalf("expected Feature X shipped in history/INDEX.md, err=%v content=%q", err, string(idxBytes))
	}

	// 10. Leftovers detection + ancestor-chain & SSH ControlMaster protection + close!
	// Launch a detached sleep process tagged with CURIA_WORKER=cc-life & CURIA_HOME=<env.CuriaHome>.
	orphanCmd := exec.Command("sleep", "60")
	orphanCmd.Env = env.Env(map[string]string{
		"CURIA_WORKER": workerName,
		"CURIA_HOME":   env.CuriaHome,
	})
	orphanCmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := orphanCmd.Start(); err != nil {
		t.Fatalf("start orphan leftover proc: %v", err)
	}
	orphanPID := orphanCmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(orphanPID, syscall.SIGKILL)
		_, _ = orphanCmd.Process.Wait()
	})
	go func() { _, _ = orphanCmd.Process.Wait() }()

	// `curia leftovers cc-life` must spot the orphan process.
	leftOut := env.RunCuriaExpectOK("", nil, "leftovers", workerName)
	if !strings.Contains(leftOut, "sleep") {
		t.Fatalf("expected leftover sleep process in `curia leftovers`, got:\n%s", leftOut)
	}

	// `curia close cc-life` WITHOUT --kill-leftovers must REFUSE to close!
	_, closeRefuseErr, closeRefuseCode := env.RunCuria("", nil, "close", workerName)
	if closeRefuseCode == 0 {
		t.Fatalf("expected `curia close` without --kill-leftovers to refuse while leftover runs")
	}
	if !strings.Contains(closeRefuseErr, "left processes") && !strings.Contains(closeRefuseErr, "Not closed") {
		t.Fatalf("expected leftover refusal message, got: %q", closeRefuseErr)
	}

	// Verify SSH ControlMaster (`shared=true`, `sure=false`) and ancestor chain protection directly:
	sshMuxItem := worker.Leftover{
		Kind:   "proc",
		ID:     "999999",
		PID:    999999,
		What:   "ssh: prod-box [mux]",
		Why:    "shared mux",
		Sure:   false,
		Shared: true,
		Count:  1,
	}
	if shown := worker.ShowLeftovers([]worker.Leftover{sshMuxItem}, false); !strings.Contains(shown, "ControlMaster") {
		t.Fatalf("expected ControlMaster label in ShowLeftovers, got %q", shown)
	}
	// Passing our own PID or parent PID as Sure leftover must NEVER be signaled by KillLeftovers.
	mgr := worker.NewManager(worker.Options{Home: env.CuriaHome, TmuxSocket: env.TmuxSocket, TmuxTmpDir: env.TmuxTmpDir})
	defer mgr.Shutdown()
	if killed := mgr.KillLeftovers([]worker.Leftover{
		{Kind: "proc", ID: "self", PID: os.Getpid(), What: "test-self", Sure: true},
		{Kind: "proc", ID: "parent", PID: os.Getppid(), What: "test-parent", Sure: true},
		sshMuxItem,
	}); len(killed) != 0 {
		t.Fatalf("KillLeftovers must protect self/parent/ControlMaster, yet reported killed=%v", killed)
	}

	// `curia close cc-life --kill-leftovers` kills ONLY the tagged orphan and removes cc-life from registry!
	closeOut := env.RunCuriaExpectOK("", nil, "close", workerName, "--kill-leftovers")
	if !strings.Contains(closeOut, "closed "+workerName) {
		t.Fatalf("unexpected close output: %q", closeOut)
	}
	if _, exists := env.ReadRegistry().Workers[workerName]; exists {
		t.Fatalf("worker %s still in registry after close", workerName)
	}
	env.WaitUntil(3*time.Second, "orphan leftover process terminated by close --kill-leftovers", func() bool {
		return syscall.Kill(orphanPID, 0) != nil
	})
}
