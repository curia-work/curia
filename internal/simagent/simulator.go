package simagent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Simulator is the full-fidelity Go multi-agent interactive CLI runtime for
// claude, agy, codex, and cursor (agent).
type Simulator struct {
	cfg        Config
	script     *ScenarioScript
	transcript *TranscriptWriter
	hooks      *HookRunner
	reporter   *ReportEmitter

	in    io.Reader
	out   io.Writer
	isTTY bool

	bodyLines  []string
	draftText  string
	spinnerIdx int
	lastWatch  string
}

// NewSimulator constructs a validated Simulator from cfg.
func NewSimulator(cfg Config, in io.Reader, out io.Writer) (*Simulator, error) {
	eng, ok := IsValidEngine(strings.ToLower(strings.TrimSpace(cfg.Engine)))
	if !ok {
		if strings.TrimSpace(cfg.Engine) == "" {
			eng = "claude"
		} else {
			return nil, fmt.Errorf("unsupported engine: %q (expected one of %v)", cfg.Engine, ValidEngines)
		}
	}
	cfg.Engine = eng

	// Load JSON scenario script if specified or auto-discovered from $CURIA_HOME/sim-scenarios/<worker>.json.
	var script *ScenarioScript
	if cfg.ScenarioFile == "" && cfg.StateDir != "" && cfg.WorkerName != "" {
		autoPath := filepath.Join(cfg.StateDir, "sim-scenarios", cfg.WorkerName+".json")
		if st, err := os.Stat(autoPath); err == nil && !st.IsDir() {
			cfg.ScenarioFile = autoPath
		}
	}
	if cfg.ScenarioFile != "" {
		b, err := os.ReadFile(cfg.ScenarioFile)
		if err != nil {
			return nil, fmt.Errorf("read scenario file %q: %w", cfg.ScenarioFile, err)
		}
		var sc ScenarioScript
		if err := json.Unmarshal(b, &sc); err != nil {
			return nil, fmt.Errorf("parse scenario file %q: %w", cfg.ScenarioFile, err)
		}
		script = &sc
		if cfg.Model == "" && sc.Model != "" {
			cfg.Model = sc.Model
		}
		if sc.SessionID != "" {
			cfg.SessionID = sc.SessionID
		}
		if sc.NonInteractive != nil {
			cfg.NonInteractive = *sc.NonInteractive
		}
	} else {
		scen := strings.ToLower(strings.TrimSpace(cfg.Scenario))
		if scen == "" {
			scen = "normal_lifecycle"
		}
		if !IsValidScenario(scen) {
			return nil, fmt.Errorf("unsupported scenario: %q (expected one of %v)", cfg.Scenario, ValidScenarios)
		}
		cfg.Scenario = scen
	}

	if cfg.SessionID == "" {
		cfg.SessionID = fmt.Sprintf("sim-%s-%s", cfg.Engine, randHex(4))
	}
	if cfg.WorkDir == "" {
		if wd, err := os.Getwd(); err == nil {
			cfg.WorkDir = wd
		} else {
			cfg.WorkDir = "."
		}
	}
	if cfg.ClaudeDir == "" {
		cfg.ClaudeDir = defaultHomeSubdir("CLAUDE_CONFIG_DIR", ".claude")
	}
	if cfg.AgyDir == "" {
		cfg.AgyDir = defaultHomeSubdir("AGY_DATA_DIR", ".gemini", "antigravity-cli")
	}
	if cfg.CodexDir == "" {
		cfg.CodexDir = defaultHomeSubdir("CODEX_HOME", ".codex")
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModels[cfg.Engine]
	}
	if cfg.RetryDelay <= 0 {
		cfg.RetryDelay = 600 * time.Millisecond
	}
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	isTTY := false
	if f, ok := out.(*os.File); ok && isTTYFile(f) {
		isTTY = true
	}

	tw := NewTranscriptWriter(
		cfg.Engine,
		cfg.SessionID,
		cfg.WorkDir,
		cfg.ClaudeDir,
		cfg.AgyDir,
		cfg.CodexDir,
		cfg.Slug,
		cfg.Model,
	)
	hr := NewHookRunner(cfg, script)
	rep := &ReportEmitter{
		Engine:     cfg.Engine,
		StateDir:   cfg.StateDir,
		WorkerName: cfg.WorkerName,
		SessionID:  cfg.SessionID,
		CuriaBin:   cfg.CuriaBin,
		Enabled:    cfg.EmitReports && cfg.StateDir != "" && cfg.WorkerName != "",
	}

	return &Simulator{
		cfg:        cfg,
		script:     script,
		transcript: tw,
		hooks:      hr,
		reporter:   rep,
		in:         in,
		out:        out,
		isTTY:      isTTY,
	}, nil
}

// TranscriptPath returns the resolved JSONL transcript path (empty for cursor).
func (s *Simulator) TranscriptPath() string {
	return s.transcript.Path
}

// SessionID returns the active session/conversation ID.
func (s *Simulator) SessionID() string {
	return s.cfg.SessionID
}

func (s *Simulator) sleepStep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *Simulator) fireLifecycleHook(ctx context.Context, event string, payload map[string]any) {
	s.hooks.Fire(ctx, event, payload)
}

func (s *Simulator) fireStartHooks(ctx context.Context) {
	s.fireLifecycleHook(ctx, "SessionStart", map[string]any{"source": "startup"})
	if s.cfg.Engine == "cursor" {
		s.fireLifecycleHook(ctx, "sessionStart", map[string]any{"source": "startup"})
	}
	s.fireLifecycleHook(ctx, "agent-start", map[string]any{"source": "startup"})
}

func (s *Simulator) firePromptHooks(ctx context.Context, prompt string) {
	p := map[string]any{"prompt": prompt}
	s.fireLifecycleHook(ctx, "UserPromptSubmit", p)
	if s.cfg.Engine == "cursor" {
		s.fireLifecycleHook(ctx, "beforeSubmitPrompt", p)
	}
	s.fireLifecycleHook(ctx, "PreInvocation", p)
	s.fireLifecycleHook(ctx, "agent-prompt", p)
}

func (s *Simulator) fireStopHooks(ctx context.Context) {
	p := map[string]any{"status": "completed"}
	s.fireLifecycleHook(ctx, "PostInvocation", p)
	s.fireLifecycleHook(ctx, "Stop", p)
	if s.cfg.Engine == "cursor" {
		s.fireLifecycleHook(ctx, "stop", p)
	}
	s.fireLifecycleHook(ctx, "agent-stop", p)
}

func (s *Simulator) runStandardWorkTurn(ctx context.Context, taskText string, emitDone bool) {
	s.appendBodyUser(taskText)
	s.transcript.WriteUserMessage(taskText)
	s.firePromptHooks(ctx, taskText)

	s.renderThinking("Reading workspace…", "6.4k")
	if !s.sleepStep(ctx, s.cfg.StepDelay) {
		return
	}

	readTool := "Read"
	readArgs := map[string]any{"file_path": filepath.Join(s.cfg.WorkDir, "core", "daemon.py")}
	switch s.cfg.Engine {
	case "agy":
		readTool = "read_file"
		readArgs = map[string]any{"Path": filepath.Join(s.cfg.WorkDir, "core", "daemon.py")}
	case "codex":
		readTool = "shell"
		readArgs = map[string]any{"cmd": "sed -n '1,40p' core/daemon.py"}
	}
	var steps []map[string]string
	if s.cfg.Engine == "agy" {
		steps = []map[string]string{
			{"title": "Inspect core modules", "status": "in_progress"},
			{"title": "Run verification suite", "status": "pending"},
			{"title": "Emit Markdown report", "status": "pending"},
		}
	}

	s.fireLifecycleHook(ctx, "PreToolUse", map[string]any{"tool_name": readTool, "tool_input": readArgs})
	tid1 := s.transcript.WriteToolUse(readTool, readArgs, "", "Inspecting core modules before generating report", steps)
	s.renderThinking("Cerebrating…", "14.2k")
	if !s.sleepStep(ctx, s.cfg.StepDelay) {
		return
	}
	s.transcript.WriteToolResult(tid1, "Read 120 lines from core/daemon.py", false)
	s.fireLifecycleHook(ctx, "PostToolUse", map[string]any{"tool_name": readTool, "tool_input": readArgs, "tool_response": "Read 120 lines"})
	if s.cfg.Engine == "codex" {
		s.appendBodyTool("Explored", "2 files", "Read 120 lines")
	} else {
		s.appendBodyTool("Read", "core/daemon.py", "Read 120 lines")
	}

	runTool := "Bash"
	runArgs := map[string]any{"command": "pytest -q tests/test_core.py"}
	switch s.cfg.Engine {
	case "agy":
		runTool = "run_command"
		runArgs = map[string]any{"CommandLine": "pytest -q tests/test_core.py", "toolSummary": "Run unit tests"}
	case "codex":
		runTool = "shell"
		runArgs = map[string]any{"cmd": "pytest -q tests/test_core.py"}
	case "cursor":
		runTool = "Edit"
		runArgs = map[string]any{"file": "core/sim_agents.py"}
	}
	var stepsDone []map[string]string
	if s.cfg.Engine == "agy" {
		stepsDone = []map[string]string{
			{"title": "Inspect core modules", "status": "done"},
			{"title": "Run verification suite", "status": "done"},
			{"title": "Emit Markdown report", "status": "done"},
		}
	}

	s.fireLifecycleHook(ctx, "PreToolUse", map[string]any{"tool_name": runTool, "tool_input": runArgs})
	tid2 := s.transcript.WriteToolUse(runTool, runArgs, "", "Executing verification checks", stepsDone)
	if !s.sleepStep(ctx, s.cfg.StepDelay) {
		return
	}
	s.transcript.WriteToolResult(tid2, "12 passed in 0.14s", false)
	s.fireLifecycleHook(ctx, "PostToolUse", map[string]any{"tool_name": runTool, "tool_input": runArgs, "tool_response": "12 passed in 0.14s"})

	switch s.cfg.Engine {
	case "cursor":
		s.appendBodyTool("Edit", "core/sim_agents.py", "12 passed in 0.14s")
	case "codex":
		s.appendBodyTool("Ran", "pytest -q tests/test_core.py", "12 passed in 0.14s")
	default:
		s.appendBodyTool("Bash", "pytest -q tests/test_core.py", "12 passed in 0.14s")
	}

	s.transcript.WriteAssistantMarkdown(
		normalReportMarkdown,
		"All checks green; emitting structured Markdown report.",
		s.cfg.Engine == "agy",
		nil,
	)
	if s.cfg.Engine == "cursor" {
		s.appendBodyAssistant([]string{
			"Completed inspection of core/daemon.py and updated core/sim_agents.py.\nAll 12 verification checks passed without errors.",
			"Summary: Control Mode bridge, ANSI projector, and fallback capture extraction are aligned and ready for follow-up.",
		})
	} else {
		s.appendBodyAssistant([]string{
			"Completed simulated analysis and verification (12 passed). Full Markdown report with GFM table and code snippet written to transcript.",
		})
	}
	if emitDone {
		_ = s.reporter.Emit(ctx, ReportFields{
			Type:   "DONE",
			DID:    "Completed simulated lifecycle and emitted Markdown report",
			Result: "12 passed in 0.14s",
		}, false)
	}
	s.fireStopHooks(ctx)
	s.renderIdle(false)
}

func (s *Simulator) runTrustDialogInteractive(ctx context.Context, termIn *TerminalInput, autoKey string) bool {
	selected := 0
	s.renderTrustDialog(selected)
	if autoKey != "" {
		return autoKey == "Enter" || autoKey == "1" || autoKey == "y" || autoKey == "Y"
	}
	for ctx.Err() == nil {
		ev, ok := termIn.ReadEvent(ctx, 100*time.Millisecond)
		if !ok {
			continue
		}
		switch ev.Kind {
		case "eof":
			return false
		case "key":
			switch ev.Value {
			case "Escape", "C-c", "C-d":
				s.clearAndWrite("Exited: workspace trust cancelled.")
				return false
			case "Down":
				selected = 1
				s.renderTrustDialog(selected)
			case "Up":
				selected = 0
				s.renderTrustDialog(selected)
			case "Enter":
				if selected == 0 {
					return true
				}
				s.clearAndWrite("Exited: workspace not trusted.")
				return false
			}
		case "char":
			switch ev.Value {
			case "1", "y", "Y":
				return true
			case "2", "n", "N":
				s.clearAndWrite("Exited: workspace not trusted.")
				return false
			}
		}
	}
	return false
}

func (s *Simulator) runPermissionDialogInteractive(ctx context.Context, termIn *TerminalInput, command string, rcMode bool, autoKey string) (approved bool, completed bool) {
	selected := 0
	maxIdx := 2
	if rcMode {
		maxIdx = 1
	}
	s.fireLifecycleHook(ctx, "PermissionRequest", map[string]any{"tool_name": "Bash", "command": command})
	s.renderPermissionDialog(command, selected, rcMode)
	if autoKey != "" {
		return autoKey == "1" || autoKey == "2" || autoKey == "y" || autoKey == "Y" || autoKey == "Enter", true
	}
	for ctx.Err() == nil {
		ev, ok := termIn.ReadEvent(ctx, 100*time.Millisecond)
		if !ok {
			continue
		}
		switch ev.Kind {
		case "eof":
			return false, false
		case "key":
			switch ev.Value {
			case "Escape", "C-c":
				return false, true
			case "Down":
				if selected < maxIdx {
					selected++
					s.renderPermissionDialog(command, selected, rcMode)
				}
			case "Up":
				if selected > 0 {
					selected--
					s.renderPermissionDialog(command, selected, rcMode)
				}
			case "Enter":
				if rcMode {
					return selected == 0, true
				}
				return selected == 0 || selected == 1, true
			}
		case "char":
			switch ev.Value {
			case "1", "y", "Y":
				return true, true
			case "2":
				if rcMode {
					return false, true
				}
				return true, true
			case "3", "n", "N":
				return false, true
			}
		}
	}
	return false, false
}

func (s *Simulator) runAskQuestionInteractive(ctx context.Context, termIn *TerminalInput, step ScenarioStep) {
	opts := step.Options
	if len(opts) == 0 {
		opts = []string{"Option A (Recommended)", "Option B"}
	}
	total := len(opts)
	if step.WriteIn {
		total++
	}
	selected := 0
	checked := map[int]bool{}
	s.renderAskQuestionDialog(step.Title, opts, selected, checked, step.Multi, step.WriteIn)
	if step.AutoKey != "" {
		s.renderIdle(false)
		return
	}
	for ctx.Err() == nil {
		ev, ok := termIn.ReadEvent(ctx, 100*time.Millisecond)
		if !ok {
			continue
		}
		switch ev.Kind {
		case "eof":
			return
		case "key":
			switch ev.Value {
			case "Escape", "C-c", "Tab":
				s.renderIdle(false)
				return
			case "Down":
				if selected < total-1 {
					selected++
					s.renderAskQuestionDialog(step.Title, opts, selected, checked, step.Multi, step.WriteIn)
				}
			case "Up":
				if selected > 0 {
					selected--
					s.renderAskQuestionDialog(step.Title, opts, selected, checked, step.Multi, step.WriteIn)
				}
			case "Enter":
				s.renderIdle(false)
				return
			}
		case "char":
			if ev.Value == " " && step.Multi {
				checked[selected] = !checked[selected]
				s.renderAskQuestionDialog(step.Title, opts, selected, checked, step.Multi, step.WriteIn)
			}
		}
	}
}

// ----- Five Built-in Scenarios -----

func (s *Simulator) runNormalLifecycle(ctx context.Context) int {
	initial := s.cfg.Task
	if initial == "" {
		initial = "Audit core modules and summarize verification results."
	}
	s.runStandardWorkTurn(ctx, initial, true)
	return 0
}

func (s *Simulator) runAgyTrustDialog(ctx context.Context, termIn *TerminalInput) int {
	if !s.runTrustDialogInteractive(ctx, termIn, "") {
		return 0
	}
	if ctx.Err() != nil {
		return 0
	}
	initial := s.cfg.Task
	if initial == "" {
		initial = "Workspace trusted. Inspect project status."
	}
	s.runStandardWorkTurn(ctx, initial, true)
	return 0
}

func (s *Simulator) runClaudePermissionGUIApprove(ctx context.Context, termIn *TerminalInput) int {
	initial := s.cfg.Task
	if initial == "" {
		initial = "Inspect core module and run pytest verification."
	}
	s.appendBodyUser(initial)
	s.transcript.WriteUserMessage(initial)
	s.firePromptHooks(ctx, initial)

	s.renderThinking("Reading core/daemon.py…", "5.1k")
	if !s.sleepStep(ctx, s.cfg.StepDelay) {
		return 0
	}
	readArgs := map[string]any{"file_path": filepath.Join(s.cfg.WorkDir, "core", "daemon.py")}
	s.fireLifecycleHook(ctx, "PreToolUse", map[string]any{"tool_name": "Read", "tool_input": readArgs})
	tidRead := s.transcript.WriteToolUse("Read", readArgs, "", "Reading daemon implementation before running tests", nil)
	s.transcript.WriteToolResult(tidRead, "Read 210 lines from core/daemon.py", false)
	s.fireLifecycleHook(ctx, "PostToolUse", map[string]any{"tool_name": "Read", "tool_input": readArgs})
	s.appendBodyTool("Read", "core/daemon.py", "Read 210 lines")

	cmd := "pytest -q tests/test_core.py"
	bashArgs := map[string]any{"command": cmd}
	s.fireLifecycleHook(ctx, "PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": bashArgs})
	tidBash := s.transcript.WriteToolUse("Bash", bashArgs, "", "Requesting user permission to run pytest", nil)

	approved, completed := s.runPermissionDialogInteractive(ctx, termIn, cmd, s.cfg.RCMode, "")
	if !completed || ctx.Err() != nil {
		return 0
	}
	if !approved {
		s.transcript.WriteToolResult(tidBash, "Permission denied by user", true)
		s.appendBodyTool("Bash", cmd, "Cancelled by user")
		s.fireStopHooks(ctx)
		s.renderIdle(true)
		return 0
	}

	s.renderThinking("Running approved command…", "14.2k")
	if !s.sleepStep(ctx, s.cfg.StepDelay) {
		return 0
	}
	s.transcript.WriteToolResult(tidBash, "12 passed in 0.14s", false)
	s.fireLifecycleHook(ctx, "PostToolUse", map[string]any{"tool_name": "Bash", "tool_input": bashArgs, "tool_response": "12 passed in 0.14s"})
	s.appendBodyTool("Bash", cmd, "12 passed in 0.14s")
	s.transcript.WriteAssistantMarkdown(permissionApprovedMarkdown, "Permission granted and tests succeeded.", s.cfg.Engine == "agy", nil)
	s.appendBodyAssistant([]string{"Approved command succeeded (12 passed)."})
	_ = s.reporter.Emit(ctx, ReportFields{
		Type:   "DONE",
		DID:    "Permission approved and pytest passed",
		Result: "12 passed",
	}, false)
	s.fireStopHooks(ctx)
	s.renderIdle(false)
	return 0
}

func (s *Simulator) runInlineBatchReviewRoundtrip(ctx context.Context) int {
	initial := s.cfg.Task
	if initial == "" {
		initial = "Draft the Curia Workbench architecture proposal for inline review."
	}
	s.appendBodyUser(initial)
	s.transcript.WriteUserMessage(initial)
	s.firePromptHooks(ctx, initial)
	s.renderThinking("Drafting architecture proposal…", "11.8k")
	if !s.sleepStep(ctx, s.cfg.StepDelay) {
		return 0
	}
	s.transcript.WriteAssistantMarkdown(proposalMarkdown, "Presenting multi-section architecture proposal for inline review.", s.cfg.Engine == "agy", nil)
	s.appendBodyAssistant([]string{"Published Curia Workbench Architecture Proposal (3 sections). Ready for inline review annotations."})
	s.fireStopHooks(ctx)
	s.renderIdle(false)
	return 0
}

func (s *Simulator) runAPIRetryRecovery(ctx context.Context) int {
	initial := s.cfg.Task
	if initial == "" {
		initial = "Run diagnostics with simulated API 429 retry recovery."
	}
	s.appendBodyUser(initial)
	s.transcript.WriteUserMessage(initial)
	s.firePromptHooks(ctx, initial)

	s.renderThinking("Connecting to model…", "2.4k")
	if !s.sleepStep(ctx, s.cfg.StepDelay) {
		return 0
	}

	s.renderRetry(1, 3)
	if !s.sleepStep(ctx, s.cfg.RetryDelay) {
		return 0
	}

	toolName := "shell"
	toolArgs := map[string]any{"cmd": "echo recovered"}
	if s.cfg.Engine == "claude" {
		toolName = "Bash"
		toolArgs = map[string]any{"command": "echo recovered"}
	} else if s.cfg.Engine == "agy" {
		toolName = "run_command"
		toolArgs = map[string]any{"CommandLine": "echo recovered"}
	}
	s.fireLifecycleHook(ctx, "PreToolUse", map[string]any{"tool_name": toolName, "tool_input": toolArgs})
	tid := s.transcript.WriteToolUse(toolName, toolArgs, "", "Recovered from transient HTTP 429 rate limit", nil)
	s.renderThinking("Recovering after 429…", "14.2k")
	if !s.sleepStep(ctx, s.cfg.StepDelay) {
		return 0
	}
	s.transcript.WriteToolResult(tid, "recovered", false)
	s.fireLifecycleHook(ctx, "PostToolUse", map[string]any{"tool_name": toolName, "tool_input": toolArgs, "tool_response": "recovered"})
	if s.cfg.Engine == "cursor" {
		s.appendBodyTool("Run", "echo recovered", "recovered")
	} else {
		s.appendBodyTool("Bash", "echo recovered", "recovered")
	}

	recoveryMD := "## Retry Recovery Report\n\nTransient `429 Too Many Requests` was automatically retried and recovered.\n\n```text\nstatus: recovered\nattempts: 2\n```\n"
	s.transcript.WriteAssistantMarkdown(recoveryMD, "Completed after automatic retry recovery.", s.cfg.Engine == "agy", nil)
	s.appendBodyAssistant([]string{"Recovered cleanly after HTTP 429 retry and completed task."})
	_ = s.reporter.Emit(ctx, ReportFields{
		Type: "DONE",
		DID:  "Recovered automatically from 429 retry",
	}, false)
	s.fireStopHooks(ctx)
	s.renderIdle(false)
	return 0
}

// ----- Scriptable JSON Scenario Runner -----

func (s *Simulator) executeSteps(ctx context.Context, termIn *TerminalInput, steps []ScenarioStep) (int, bool) {
	for _, step := range steps {
		if ctx.Err() != nil {
			return 0, true
		}
		switch strings.ToLower(strings.TrimSpace(step.Action)) {
		case "hook":
			s.fireLifecycleHook(ctx, step.Event, step.Payload)
		case "render_banner":
			s.clearAndWrite(strings.Join(s.headerLines(), "\n"))
		case "render_idle":
			if step.Draft != "" {
				s.draftText = step.Draft
			}
			s.renderIdle(step.Interrupted)
		case "set_draft":
			s.draftText = step.Draft
			s.renderIdle(false)
		case "render_thinking":
			s.renderThinking(step.Phase, step.Tokens)
		case "render_retry":
			s.renderRetry(step.Attempt, step.Total)
		case "render_error":
			s.renderErrorScreen(step.Text)
		case "trust_dialog":
			if !s.runTrustDialogInteractive(ctx, termIn, step.AutoKey) {
				return step.ExitCode, true
			}
		case "permission_dialog":
			approved, completed := s.runPermissionDialogInteractive(ctx, termIn, step.Command, step.RCMode || s.cfg.RCMode, step.AutoKey)
			if !completed {
				return 0, true
			}
			if !approved {
				s.renderIdle(true)
			}
		case "ask_question":
			s.runAskQuestionInteractive(ctx, termIn, step)
		case "user_message":
			txt := step.Text
			if txt == "" {
				txt = s.cfg.Task
			}
			s.appendBodyUser(txt)
			s.transcript.WriteUserMessage(txt)
		case "tool_use":
			tname := step.ToolName
			if tname == "" {
				tname = "Bash"
			}
			s.fireLifecycleHook(ctx, "PreToolUse", map[string]any{"tool_name": tname, "tool_input": step.ToolInput})
			tid := s.transcript.WriteToolUse(tname, step.ToolInput, "", step.Thinking, step.Steps)
			if step.DurationMs > 0 {
				s.sleepStep(ctx, time.Duration(step.DurationMs)*time.Millisecond)
			}
			out := step.Output
			if out == "" {
				out = "ok"
			}
			s.transcript.WriteToolResult(tid, out, step.IsError)
			s.fireLifecycleHook(ctx, "PostToolUse", map[string]any{"tool_name": tname, "tool_input": step.ToolInput, "tool_response": out})
			sum := step.Summary
			if sum == "" {
				sum = tname
			}
			s.appendBodyTool(tname, sum, out)
		case "assistant_markdown":
			trunc := s.cfg.Engine == "agy"
			if step.TruncateCompact != nil {
				trunc = *step.TruncateCompact
			}
			var u *UsageCounts
			if step.InputTokens > 0 || step.OutputTokens > 0 || step.CacheReadTokens > 0 || step.CacheCreationTokens > 0 {
				u = &UsageCounts{
					InputTokens:         step.InputTokens,
					OutputTokens:        step.OutputTokens,
					CacheReadTokens:     step.CacheReadTokens,
					CacheCreationTokens: step.CacheCreationTokens,
				}
			}
			s.transcript.WriteAssistantMarkdown(step.Text, step.Thinking, trunc, u)
			if len(step.Lines) > 0 {
				s.appendBodyAssistant(step.Lines)
			} else if strings.TrimSpace(step.Text) != "" {
				firstLine := strings.Split(strings.TrimSpace(step.Text), "\n")[0]
				s.appendBodyAssistant([]string{firstLine})
			}
		case "report":
			_ = s.reporter.Emit(ctx, ReportFields{
				Type:   step.ReportType,
				DID:    step.DID,
				Next:   step.Next,
				Result: step.Result,
				Ask:    step.Ask,
				Issue:  step.Issue,
				Notify: step.Notify,
			}, true)
		case "watch":
			out, _, _ := s.reporter.RunWatch(ctx, step.WatchOnce, step.WatchTimeout)
			s.lastWatch = strings.TrimSpace(out)
			if s.lastWatch != "" {
				s.appendBodyAssistant([]string{"Watch woke: " + strings.Split(s.lastWatch, "\n")[0]})
			}
		case "exec":
			if len(step.Args) > 0 {
				_, _, _ = s.reporter.RunCuriaCommand(ctx, step.Args, step.Text)
			}
		case "sleep", "stall":
			ms := step.DurationMs
			if ms <= 0 {
				ms = 100
			}
			s.sleepStep(ctx, time.Duration(ms)*time.Millisecond)
		case "exit":
			return step.ExitCode, true
		}
	}
	return 0, false
}

// ----- Interactive Follow-Up & BatchReview Loop -----

func (s *Simulator) handleUserSubmission(ctx context.Context, termIn *TerminalInput, text string) {
	clean := strings.TrimSpace(text)
	if clean == "" {
		return
	}
	s.appendBodyUser(clean)
	s.transcript.WriteUserMessage(clean)
	s.firePromptHooks(ctx, clean)

	if s.script != nil && len(s.script.OnFollowUp) > 0 {
		s.executeSteps(ctx, termIn, s.script.OnFollowUp)
		s.fireStopHooks(ctx)
		s.renderIdle(false)
		return
	}

	if parsed := ParseBatchReviewMessage(clean); parsed != nil {
		s.renderThinking(fmt.Sprintf("Processing %d inline review annotations…", len(parsed.Items)), "16.8k")
		s.sleepStep(ctx, s.cfg.StepDelay)
		replyMD := FormatBatchReviewReply(parsed)
		s.transcript.WriteAssistantMarkdown(
			replyMD,
			fmt.Sprintf("Addressed %d review annotations in a single turn.", len(parsed.Items)),
			s.cfg.Engine == "agy",
			nil,
		)
		nums := make([]string, len(parsed.Items))
		for i, it := range parsed.Items {
			nums[i] = fmt.Sprintf("#%d", it.Index)
		}
		joined := strings.Join(nums, ", ")
		s.appendBodyAssistant([]string{fmt.Sprintf("Processed batch review (%d items: %s) in a single turn.", len(parsed.Items), joined)})
		_ = s.reporter.Emit(ctx, ReportFields{
			Type: "PROGRESS",
			DID:  "Addressed inline review items " + joined,
		}, false)
		s.fireStopHooks(ctx)
		s.renderIdle(false)
		return
	}

	s.renderThinking("Processing follow-up…", "15.4k")
	s.sleepStep(ctx, s.cfg.StepDelay)
	firstLine := strings.Split(clean, "\n")[0]
	if r := []rune(firstLine); len(r) > 200 {
		firstLine = string(r[:200])
	}
	replyMD := fmt.Sprintf("## Follow-Up Response\n\nReceived follow-up instruction:\n\n> %s\n\nSimulated verification complete; standing by for further instructions.\n", firstLine)
	s.transcript.WriteAssistantMarkdown(replyMD, "Handled follow-up request.", s.cfg.Engine == "agy", nil)
	shortLine := firstLine
	if r := []rune(shortLine); len(r) > 120 {
		shortLine = string(r[:120])
	}
	s.appendBodyAssistant([]string{"Handled follow-up: " + shortLine})
	s.fireStopHooks(ctx)
	s.renderIdle(false)
}

func (s *Simulator) interactiveIdleLoop(ctx context.Context, termIn *TerminalInput) int {
	if s.cfg.NonInteractive || s.cfg.PrintMode {
		return 0
	}
	for ctx.Err() == nil {
		ev, ok := termIn.ReadEvent(ctx, 100*time.Millisecond)
		if !ok {
			continue
		}
		switch ev.Kind {
		case "eof":
			if strings.TrimSpace(s.draftText) != "" {
				pending := s.draftText
				s.draftText = ""
				s.handleUserSubmission(ctx, termIn, pending)
			}
			return 0
		case "key":
			switch ev.Value {
			case "C-c", "C-d":
				return 0
			case "Escape":
				if s.draftText != "" {
					s.draftText = ""
					s.renderIdle(false)
				}
			case "Backspace":
				if s.draftText != "" {
					r := []rune(s.draftText)
					s.draftText = string(r[:len(r)-1])
					s.renderIdle(false)
				}
			case "Enter":
				if strings.TrimSpace(s.draftText) != "" {
					submitted := s.draftText
					s.draftText = ""
					s.handleUserSubmission(ctx, termIn, submitted)
				}
			}
		case "paste":
			s.draftText += ev.Value
			if nextEv, ok := termIn.ReadEvent(ctx, 150*time.Millisecond); ok {
				if nextEv.Kind == "key" && nextEv.Value == "Enter" {
					submitted := s.draftText
					s.draftText = ""
					s.handleUserSubmission(ctx, termIn, submitted)
				} else {
					s.renderIdle(false)
					termIn.PushFront(nextEv)
				}
			} else {
				s.renderIdle(false)
			}
		case "char":
			s.draftText += ev.Value
			s.renderIdle(false)
		}
	}
	return 0
}

// Run executes the configured scenario and interactive follow-up loop, returning process exit code.
func (s *Simulator) Run(parentCtx context.Context) int {
	// Fast path: Cursor `agent --list-models`
	if s.cfg.ListModels {
		models := strings.TrimSpace(os.Getenv("CURIA_SIM_CURSOR_MODELS"))
		if models == "" {
			models = strings.Join([]string{
				"auto - Auto",
				"claude-4-sonnet - Claude 4 Sonnet",
				"gemini-2.5-pro - Gemini 2.5 Pro",
				"gemini-4-neon[context=1m,reasoning_effort=high] - Gemini 4 Neon 1M High",
				"gpt-5.6-sol-high - GPT-5.6 Sol High",
				"gpt-5 - GPT-5",
			}, "\n")
		}
		_, _ = io.WriteString(s.out, models+"\n")
		return 0
	}
	// Fast path: Cursor model probe `agent -p --output-format stream-json --model <M> ...`
	if s.cfg.Engine == "cursor" && s.cfg.PrintMode {
		for _, refused := range strings.Split(os.Getenv("CURIA_SIM_REFUSE_MODELS"), ",") {
			if r := strings.TrimSpace(refused); r != "" && r == s.cfg.Model {
				_, _ = fmt.Fprintf(s.out, "Cannot use this model: %s. Available models: auto, gpt-5.6-sol-high\n", s.cfg.Model)
				return 1
			}
		}
		b, _ := json.Marshal(map[string]any{"type": "system", "model": s.cfg.Model})
		_, _ = io.WriteString(s.out, string(b)+"\n")
		return 0
	}

	ctx, stop := signal.NotifyContext(parentCtx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	termIn := NewTerminalInput(s.in, s.out)
	termIn.Open()
	defer termIn.Close()

	s.fireStartHooks(ctx)

	var rc int
	if s.script != nil {
		var exited bool
		rc, exited = s.executeSteps(ctx, termIn, s.script.Steps)
		if exited {
			s.fireLifecycleHook(ctx, "agent-exit", map[string]any{"rc": fmt.Sprintf("%d", rc)})
			return rc
		}
	} else {
		switch s.cfg.Scenario {
		case "normal_lifecycle":
			rc = s.runNormalLifecycle(ctx)
		case "agy_trust_dialog":
			rc = s.runAgyTrustDialog(ctx, termIn)
			if len(s.bodyLines) == 0 {
				s.fireLifecycleHook(ctx, "agent-exit", map[string]any{"rc": fmt.Sprintf("%d", rc)})
				return rc
			}
		case "claude_permission_gui_approve":
			rc = s.runClaudePermissionGUIApprove(ctx, termIn)
		case "inline_batch_review_roundtrip":
			rc = s.runInlineBatchReviewRoundtrip(ctx)
		case "api_retry_recovery":
			rc = s.runAPIRetryRecovery(ctx)
		default:
			return 2
		}
	}

	if rc != 0 || ctx.Err() != nil {
		s.fireLifecycleHook(ctx, "agent-exit", map[string]any{"rc": fmt.Sprintf("%d", rc)})
		return rc
	}
	rc = s.interactiveIdleLoop(ctx, termIn)
	s.fireLifecycleHook(ctx, "agent-exit", map[string]any{"rc": fmt.Sprintf("%d", rc)})
	return rc
}
