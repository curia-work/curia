package simagent

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

var (
	brailleFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	ruleLine      = strings.Repeat("─", 56)
)

const (
	normalReportMarkdown = `# Architecture & Verification Summary

All simulated analysis steps completed without external API calls.

## Component Matrix

| Module | Engine Role | Verification |
| --- | --- | --- |
| ` + "`internal/tmuxcc`" + ` | Control Mode ` + "`-CC`" + ` bridge | Passed |
| ` + "`internal/tui`" + ` | ANSI SGR & dialog state projector | Passed |
| ` + "`internal/transcript`" + ` | Lossless JSONL incremental reader | Passed |

## Sample Integration Snippet

` + "```go" + `
projector := tui.NewProjector()
state := projector.Project(paneSnapshot, "claude")
// state.Status == "idle"
` + "```" + `
`

	proposalMarkdown = `# Curia Workbench Architecture Proposal

## 1. Control Plane

Single-connection ` + "`tmux -CC -u`" + ` control bridge manages all pane captures, key forwarding, and atomic bracketed paste delivery.

## 2. Transcript Pipeline

Incremental byte-offset JSONL reader streams ` + "`claude`" + `, ` + "`agy`" + `, and ` + "`codex`" + ` logs into lossless ` + "`TurnCard`" + ` structures while keeping Cursor pane capture fallback denoised.

## 3. Security Model

Loopback-only HTTP/WS daemon (` + "`127.0.0.1`" + `) enforces per-user Bearer token authentication, strict ` + "`realpath`" + ` file allowlists, and credential denylist filtering.

` + "```json" + `
{"bind": "127.0.0.1", "auth": "bearer", "origin": "loopback-only"}
` + "```" + `
`

	permissionApprovedMarkdown = `## Test Execution Summary

Approved Bash command executed cleanly after GUI confirmation.

| Suite | Passed | Failed |
| --- | --- | --- |
| ` + "`tests/test_core.py`" + ` | 12 | 0 |

` + "```bash" + `
pytest -q tests/test_core.py
# 12 passed in 0.14s
` + "```" + `
`
)

func (s *Simulator) clearAndWrite(frame string) {
	if s.isTTY {
		_, _ = io.WriteString(s.out, "\x1b[2J\x1b[H")
	}
	_, _ = io.WriteString(s.out, frame)
	if !strings.HasSuffix(frame, "\n") {
		_, _ = io.WriteString(s.out, "\n")
	}
}

func (s *Simulator) headerLines() []string {
	switch s.cfg.Engine {
	case "claude":
		return []string{fmt.Sprintf("Claude Code v2.1.0 (%s)", s.cfg.Model)}
	case "agy":
		return []string{fmt.Sprintf("Antigravity CLI v1.5.0 · %s · %s", s.cfg.Model, filepath.Base(s.cfg.WorkDir))}
	case "codex":
		return []string{fmt.Sprintf("OpenAI Codex (v0.10.0 · %s)", s.cfg.Model)}
	default: // cursor
		return []string{
			"╭────────────────────────────────────────╮",
			"│ Cursor Agent v1.2 (sim)                │",
			"╰────────────────────────────────────────╯",
		}
	}
}

func (s *Simulator) promptBoxLines(busy bool, draft string) []string {
	switch s.cfg.Engine {
	case "claude":
		var inputLines []string
		if draft != "" {
			for i, line := range strings.Split(draft, "\n") {
				if i == 0 {
					inputLines = append(inputLines, "❯ "+line)
				} else {
					inputLines = append(inputLines, line)
				}
			}
		} else {
			inputLines = []string{"❯ \x1b[2mTry \"run the unit tests\"\x1b[0m"}
		}
		footer := "  ⏵⏵ auto mode on (shift+tab to cycle)"
		if busy {
			footer = "  esc to interrupt"
		}
		out := []string{ruleLine}
		out = append(out, inputLines...)
		out = append(out, ruleLine, footer)
		return out

	case "agy":
		var inputLines []string
		if draft != "" {
			for i, line := range strings.Split(draft, "\n") {
				if i == 0 {
					inputLines = append(inputLines, "> "+line)
				} else {
					inputLines = append(inputLines, line)
				}
			}
		} else {
			// ANSI \x1b[90m gray ghost placeholder to exercise ANSI gray stripping in TUI projector.
			inputLines = []string{"> \x1b[90mAsk Antigravity anything... (shift+tab to cycle)\x1b[0m"}
		}
		out := []string{ruleLine}
		out = append(out, inputLines...)
		out = append(out,
			ruleLine,
			fmt.Sprintf("auto · %s │ ctx 8%% │ ⛁ 92%%", s.cfg.Model),
			"5h ▰▰▰▰▰▰▱▱ 71% ⟳3h19m │ 7d ▰▰▰▰▰▱▱▱ 58% ⟳6d12h │ ↑14.2k ↓4.8k ⛁92.0k │ $0.00",
		)
		return out

	case "codex":
		promptLine := "› \x1b[2mAsk Codex to do anything\x1b[0m"
		if draft != "" {
			promptLine = "› " + strings.Split(draft, "\n")[0]
		}
		return []string{promptLine, fmt.Sprintf("  %s default · %s", s.cfg.Model, s.cfg.WorkDir)}

	default: // cursor
		var promptLine string
		if draft != "" {
			hint := ""
			if busy {
				hint = "   ctrl+c to stop"
			}
			promptLine = fmt.Sprintf("  → %s%s", strings.Split(draft, "\n")[0], hint)
		} else {
			suffix := ""
			if busy {
				suffix = "                                  ctrl+c to stop"
			}
			promptLine = fmt.Sprintf("  → \x1b[2mAdd a follow-up\x1b[0m%s", suffix)
		}
		return []string{promptLine, fmt.Sprintf("  %s · MAX · 42.0%%", s.cfg.Model)}
	}
}

func (s *Simulator) tailBody(n int) []string {
	if len(s.bodyLines) <= n {
		return s.bodyLines
	}
	return s.bodyLines[len(s.bodyLines)-n:]
}

func (s *Simulator) renderIdle(interrupted bool) {
	lines := append([]string{}, s.headerLines()...)
	lines = append(lines, s.tailBody(26)...)
	if interrupted {
		who := "Claude"
		switch s.cfg.Engine {
		case "agy":
			who = "Antigravity CLI"
		case "codex":
			who = "Codex"
		case "cursor":
			who = "Cursor"
		}
		lines = append(lines, fmt.Sprintf("Interrupted · What should %s do instead?", who))
	}
	lines = append(lines, s.promptBoxLines(false, s.draftText)...)
	s.clearAndWrite(strings.Join(lines, "\n"))
}

func (s *Simulator) renderThinking(phase, tokens string) {
	if phase == "" {
		phase = "Cerebrating…"
	}
	if tokens == "" {
		tokens = "14.2k"
	}
	spin := brailleFrames[s.spinnerIdx%len(brailleFrames)]
	s.spinnerIdx++
	lines := append([]string{}, s.headerLines()...)
	lines = append(lines, s.tailBody(24)...)
	switch s.cfg.Engine {
	case "claude":
		lines = append(lines,
			fmt.Sprintf("%s %s (0m 03s · ↑%s tokens)", spin, phase, tokens),
			"  └ Tip: Use /compact to free context",
		)
	case "agy":
		lines = append(lines,
			fmt.Sprintf("%s Generating... (0m 02s · ↑%s tokens)", spin, tokens),
			"└ Tip: You can switch conversations with /resume.",
		)
	case "codex":
		lines = append(lines, "• Working (0m 02s • esc to interrupt)")
	default:
		lines = append(lines, fmt.Sprintf(" %s Waiting  %s tokens", spin, tokens))
	}
	lines = append(lines, s.promptBoxLines(true, "")...)
	s.clearAndWrite(strings.Join(lines, "\n"))
}

func (s *Simulator) renderRetry(attempt, total int) {
	if attempt <= 0 {
		attempt = 1
	}
	if total <= 0 {
		total = 3
	}
	lines := append([]string{}, s.headerLines()...)
	lines = append(lines, s.tailBody(24)...)
	switch s.cfg.Engine {
	case "claude":
		lines = append(lines, fmt.Sprintf("✻ API Error: 429 Too Many Requests - retrying in 2s... (attempt %d/%d)", attempt, total))
	case "agy":
		lines = append(lines, fmt.Sprintf("⣯ API Error: 429 Too Many Requests - retrying in 2s... (attempt %d/%d)", attempt, total))
	case "codex":
		lines = append(lines, fmt.Sprintf("• Reconnecting... 429 Too Many Requests - retrying in 2s... (attempt %d/%d)", attempt, total))
	default:
		lines = append(lines, fmt.Sprintf("  API Error: 429 Too Many Requests - retrying in 2s... (attempt %d/%d)", attempt, total))
	}
	lines = append(lines, s.promptBoxLines(true, "")...)
	s.clearAndWrite(strings.Join(lines, "\n"))
}

func (s *Simulator) renderErrorScreen(errText string) {
	if errText == "" {
		errText = "Error: Model Blocked"
	}
	lines := append([]string{}, s.headerLines()...)
	lines = append(lines, s.tailBody(20)...)
	lines = append(lines, "", errText)
	lines = append(lines, s.promptBoxLines(false, "")...)
	s.clearAndWrite(strings.Join(lines, "\n"))
}

func (s *Simulator) renderTrustDialog(selectedIndex int) {
	yesLine := "> Yes, I trust this folder"
	noLine := "  No, exit"
	if selectedIndex == 1 {
		yesLine = "  Yes, I trust this folder"
		noLine = "> No, exit"
	}
	var lines []string
	switch s.cfg.Engine {
	case "claude":
		opt1 := " ❯ 1. Yes, proceed"
		opt2 := "   2. No, exit"
		if selectedIndex == 1 {
			opt1 = "   1. Yes, proceed"
			opt2 = " ❯ 2. No, exit"
		}
		lines = append(lines, s.headerLines()...)
		lines = append(lines,
			"",
			"Accessing workspace:",
			s.cfg.WorkDir,
			"Is this a project you trust?",
			opt1,
			opt2,
			"Enter to confirm · Esc to cancel",
		)
	default:
		// Agy / Codex trust folder modal
		lines = append(lines, s.headerLines()...)
		lines = append(lines,
			"",
			"Accessing workspace:",
			s.cfg.WorkDir,
			"Do you trust the contents of this project?",
			yesLine,
			noLine,
			"↑/↓ Navigate · enter Confirm",
		)
	}
	s.clearAndWrite(strings.Join(lines, "\n"))
}

func (s *Simulator) renderPermissionDialog(command string, selectedIndex int, rcMode bool) {
	if rcMode {
		opts := []string{"1. I am using this for local development", "2. Exit"}
		lines := append([]string{}, s.headerLines()...)
		lines = append(lines,
			"",
			"WARNING: Loading development channels",
			"Channels: server:remote",
			"Do you want to proceed?",
		)
		for i, opt := range opts {
			if i == selectedIndex {
				lines = append(lines, " ❯ "+opt)
			} else {
				lines = append(lines, "   "+opt)
			}
		}
		lines = append(lines, "", " Enter to confirm · Esc to cancel")
		s.clearAndWrite(strings.Join(lines, "\n"))
		return
	}
	if command == "" {
		command = "pytest -q tests/test_core.py"
	}
	opts := []string{
		"1. Yes",
		"2. Yes, and don't ask again",
		"3. No",
	}
	lines := append([]string{}, s.headerLines()...)
	lines = append(lines, s.tailBody(14)...)
	lines = append(lines,
		fmt.Sprintf("● Bash(%s)", command),
		"",
		" Bash command",
		"   "+command,
		" Do you want to proceed?",
	)
	for i, opt := range opts {
		if i == selectedIndex {
			lines = append(lines, " ❯ "+opt)
		} else {
			lines = append(lines, "   "+opt)
		}
	}
	lines = append(lines, "", " Esc to cancel · Tab to amend")
	s.clearAndWrite(strings.Join(lines, "\n"))
}

func (s *Simulator) renderAskQuestionDialog(title string, options []string, selectedIdx int, checked map[int]bool, multi bool, writeIn bool) {
	if title == "" {
		title = "Which approach should we use?"
	}
	if len(options) == 0 {
		options = []string{"Option A (Recommended)", "Option B"}
	}
	lines := append([]string{}, s.headerLines()...)
	lines = append(lines, s.tailBody(10)...)
	lines = append(lines, "", fmt.Sprintf("Question 1/1: %s", title))
	allOpts := append([]string{}, options...)
	if writeIn {
		allOpts = append(allOpts, "Write-in...")
	}
	for i, opt := range allOpts {
		prefix := "   "
		if i == selectedIdx {
			prefix = " ❯ "
		}
		label := opt
		if multi && !(writeIn && i == len(allOpts)-1) {
			mark := " "
			if checked[i] {
				mark = "x"
			}
			label = fmt.Sprintf("[%s] %s", mark, opt)
		}
		lines = append(lines, fmt.Sprintf("%s%d. %s", prefix, i+1, label))
	}
	if multi {
		lines = append(lines, "", "↑/↓ Navigate · space Toggle · enter Submit · esc Skip")
	} else {
		lines = append(lines, "", "↑/↓ Navigate · enter Select · esc Skip")
	}
	s.clearAndWrite(strings.Join(lines, "\n"))
}

func (s *Simulator) appendBodyUser(text string) {
	first := ""
	if parts := strings.Split(strings.TrimSpace(text), "\n"); len(parts) > 0 {
		r := []rune(parts[0])
		if len(r) > 100 {
			first = string(r[:100])
		} else {
			first = parts[0]
		}
	}
	switch s.cfg.Engine {
	case "claude":
		s.bodyLines = append(s.bodyLines, "❯ "+first)
	case "agy":
		s.bodyLines = append(s.bodyLines, "> "+first)
	case "codex":
		s.bodyLines = append(s.bodyLines, "› "+first)
	default:
		s.bodyLines = append(s.bodyLines, "  → "+first)
	}
}

func (s *Simulator) appendBodyTool(toolName, summary, resultLine string) {
	switch s.cfg.Engine {
	case "cursor":
		s.bodyLines = append(s.bodyLines, fmt.Sprintf("  %s %s", toolName, summary))
	case "codex":
		s.bodyLines = append(s.bodyLines, fmt.Sprintf("• %s %s", toolName, summary))
		if resultLine != "" {
			s.bodyLines = append(s.bodyLines, "  └ "+resultLine)
		}
	default:
		s.bodyLines = append(s.bodyLines, fmt.Sprintf("● %s(%s)", toolName, summary))
		if resultLine != "" {
			s.bodyLines = append(s.bodyLines, "  ⎿  "+resultLine)
		}
	}
}

func (s *Simulator) appendBodyAssistant(paragraphs []string) {
	for idx, para := range paragraphs {
		clean := strings.TrimSpace(para)
		if clean == "" {
			continue
		}
		switch s.cfg.Engine {
		case "cursor":
			if idx > 0 {
				s.bodyLines = append(s.bodyLines, "")
			}
			for li, line := range strings.Split(clean, "\n") {
				if li == 0 {
					s.bodyLines = append(s.bodyLines, "  ● "+line)
				} else {
					s.bodyLines = append(s.bodyLines, "  "+line)
				}
			}
		case "codex":
			s.bodyLines = append(s.bodyLines, "• "+clean)
		default:
			s.bodyLines = append(s.bodyLines, "● "+clean)
		}
	}
}
