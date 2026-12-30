package transcript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBuildToolPreview_ShellAndRedactionAndTruncation(t *testing.T) {
	t.Run("run_command extracts toolSummary purpose and redacted CommandLine", func(t *testing.T) {
		p := BuildToolPreview("run_command", map[string]any{
			"toolSummary": "检查远端部署状态",
			"CommandLine": "curl -sS -H 'Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.secretpayload' \\\n  -u admin:s3cr3tpass https://user:pw99@api.example.com/v1?api_key=abc123456 && GITHUB_TOKEN=ghp_1234567890abcdefghij echo ok",
		})
		if p.Purpose != "检查远端部署状态" {
			t.Fatalf("expected purpose=%q, got %q", "检查远端部署状态", p.Purpose)
		}
		if p.Summary != "检查远端部署状态" {
			t.Fatalf("expected summary=%q, got %q", "检查远端部署状态", p.Summary)
		}
		for _, leaked := range []string{"secretpayload", "s3cr3tpass", "pw99", "abc123456", "ghp_1234567890abcdefghij"} {
			if strings.Contains(p.Command, leaked) || strings.Contains(p.Detail, leaked) {
				t.Fatalf("secret %q leaked into command=%q detail=%q", leaked, p.Command, p.Detail)
			}
		}
		if !strings.Contains(p.Command, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] marker in command, got %q", p.Command)
		}
		if strings.Contains(p.Command, "\n") {
			t.Fatalf("expected single-line collapsed command, got %q", p.Command)
		}
		if got := utf8.RuneCountInString(p.Command); got > MaxToolCommandRunes {
			t.Fatalf("expected command runes <= %d, got %d (%q)", MaxToolCommandRunes, got, p.Command)
		}
	})

	t.Run("truncates overlong multiline CJK and ASCII commands safely to <= 120 runes", func(t *testing.T) {
		longCmd := "go test -v ./internal/... && echo \"" + strings.Repeat("测试输出日志数据", 25) + "\""
		p := BuildToolPreview("Bash", map[string]any{
			"description": "运行完整回归测试",
			"command":     longCmd,
		})
		if p.Purpose != "运行完整回归测试" {
			t.Fatalf("unexpected purpose: %q", p.Purpose)
		}
		runes := utf8.RuneCountInString(p.Command)
		if runes > MaxToolCommandRunes {
			t.Fatalf("expected <= %d runes, got %d: %q", MaxToolCommandRunes, runes, p.Command)
		}
		if !strings.HasSuffix(p.Command, "…") {
			t.Fatalf("expected trailing ellipsis on truncated command, got %q", p.Command)
		}
		if !utf8.ValidString(p.Command) {
			t.Fatalf("truncated command is not valid UTF-8: %q", p.Command)
		}
	})

	t.Run("redacts standalone sk- and flag tokens", func(t *testing.T) {
		clean := RedactSensitiveCommand("OPENAI_API_KEY='sk-proj-1234567890abcdef' cli --token mySecretVal999 --password=topsecret")
		for _, leaked := range []string{"sk-proj-1234567890abcdef", "mySecretVal999", "topsecret"} {
			if strings.Contains(clean, leaked) {
				t.Fatalf("secret %q leaked into %q", leaked, clean)
			}
		}
		if strings.Count(clean, "[REDACTED]") < 3 {
			t.Fatalf("expected all 3 secrets redacted, got %q", clean)
		}
	})
}

func TestBuildToolPreview_FilesSearchAndSubagents(t *testing.T) {
	readP := BuildToolPreview("read_file", map[string]any{
		"Path": "/home/dev/github/curia/desktop/src/components/StreamView.tsx",
	})
	if readP.Purpose != "Read file" || readP.Command != "components/StreamView.tsx" || readP.TargetPath != "/home/dev/github/curia/desktop/src/components/StreamView.tsx" {
		t.Fatalf("unexpected read_file preview: %+v", readP)
	}

	writeP := BuildToolPreview("write_file", map[string]any{
		"Path": "/home/dev/github/curia/internal/transcript/tool_preview.go",
	})
	if writeP.Purpose != "Write file" || writeP.Command != "transcript/tool_preview.go" || writeP.TargetPath != "/home/dev/github/curia/internal/transcript/tool_preview.go" {
		t.Fatalf("unexpected write_file preview: %+v", writeP)
	}

	editP := BuildToolPreview("Edit", map[string]any{
		"file_path": "/repo/desktop/src/styles/theme.css",
	})
	if editP.Purpose != "Edit file" || editP.Command != "styles/theme.css" || editP.TargetPath != "/repo/desktop/src/styles/theme.css" {
		t.Fatalf("unexpected Edit preview: %+v", editP)
	}

	webP := BuildToolPreview("search_web", map[string]any{
		"query":  "vitest react testing library",
		"domain": "vitest.dev",
	})
	if webP.Purpose != "Search web" || !strings.Contains(webP.Command, "vitest react testing library") || !strings.Contains(webP.Command, "vitest.dev") {
		t.Fatalf("unexpected search_web preview: %+v", webP)
	}

	grepP := BuildToolPreview("Grep", map[string]any{
		"pattern": "ToolGroupBlock",
		"path":    "/home/dev/github/curia/desktop/src/components",
	})
	if grepP.Purpose != "Search content" || grepP.Command != "ToolGroupBlock · src/components" {
		t.Fatalf("unexpected Grep preview: %+v", grepP)
	}

	subP := BuildToolPreview("invoke_subagent", map[string]any{
		"Role":     "Codebase Researcher",
		"TypeName": "research",
		"Prompt":   "Inspect all transcript streaming hooks",
	})
	if subP.Purpose != "Codebase Researcher (research)" || subP.Command != "Inspect all transcript streaming hooks" {
		t.Fatalf("unexpected invoke_subagent preview: %+v", subP)
	}
}

func TestAgyTranscript_RunningAndCompletedToolCallsPreservePurposeAndDetail(t *testing.T) {
	dir := t.TempDir()
	tp := filepath.Join(dir, "transcript.jsonl")
	st := NewStreamer(StreamerOptions{StateDir: dir, AgyDir: dir})

	// Step 1: User request + RUNNING PLANNER_RESPONSE with run_command (toolSummary + CommandLine) & write_file (Path)
	l1 := mustJSONLine(t, map[string]any{
		"step_index": 0,
		"type":       "USER_INPUT",
		"created_at": "2026-12-30T10:00:00Z",
		"content":    "<USER_REQUEST>升级工具卡片</USER_REQUEST>",
	})
	l2 := mustJSONLine(t, map[string]any{
		"step_index": 1,
		"type":       "PLANNER_RESPONSE",
		"status":     "RUNNING",
		"created_at": "2026-12-30T10:00:01Z",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-run-1",
				"name": "run_command",
				"args": map[string]any{
					"toolSummary": "检查后端单测",
					"CommandLine": "TOKEN=supersecret123 go test -race ./internal/transcript/...",
				},
			},
			map[string]any{
				"id":   "tc-write-1",
				"name": "write_file",
				"args": map[string]any{
					"Path": "/home/dev/github/curia/desktop/src/utils/toolCallPreview.ts",
				},
			},
		},
	})
	if err := os.WriteFile(tp, []byte(l1+l2), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify RUNNING tools immediately expose purpose, command, redaction, and short path BEFORE GENERIC arrives.
	res1, err := st.ReadTurns("agy", tp, ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns step1: %v", err)
	}
	if len(res1.Turns) != 2 || len(res1.Turns[1].Blocks) != 1 {
		t.Fatalf("unexpected turns on step1: %+v", res1.Turns)
	}
	tcs1 := res1.Turns[1].Blocks[0].ToolCalls
	if len(tcs1) != 2 {
		t.Fatalf("expected 2 running tool calls, got %d", len(tcs1))
	}
	if tcs1[0].Status != "RUNNING" || tcs1[0].Purpose != "检查后端单测" {
		t.Fatalf("expected RUNNING run_command with purpose, got %+v", tcs1[0])
	}
	if strings.Contains(tcs1[0].Command, "supersecret123") || !strings.Contains(tcs1[0].Command, "TOKEN=[REDACTED]") {
		t.Fatalf("expected redacted command on running tool call, got %q", tcs1[0].Command)
	}
	if tcs1[1].Status != "RUNNING" || tcs1[1].Purpose != "Write file" || tcs1[1].Command != "utils/toolCallPreview.ts" || tcs1[1].TargetPath != "/home/dev/github/curia/desktop/src/utils/toolCallPreview.ts" {
		t.Fatalf("unexpected running write_file tool call: %+v", tcs1[1])
	}

	// Step 2: Same PLANNER_RESPONSE updates to DONE (must upsert by ID without duplicating) + GENERIC results arrive.
	l3 := mustJSONLine(t, map[string]any{
		"step_index": 1,
		"type":       "PLANNER_RESPONSE",
		"status":     "DONE",
		"created_at": "2026-12-30T10:00:02Z",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-run-1",
				"name": "run_command",
				"args": map[string]any{
					"toolSummary": "检查后端单测",
					"CommandLine": "TOKEN=supersecret123 go test -race ./internal/transcript/...",
				},
			},
		},
	})
	l4 := mustJSONLine(t, map[string]any{
		"step_index":   2,
		"type":         "GENERIC",
		"status":       "RUNNING",
		"tool_call_id": "tc-run-1",
		"created_at":   "2026-12-30T10:00:03Z",
		"content":      "Running tests...",
	})
	l5 := mustJSONLine(t, map[string]any{
		"step_index":   3,
		"type":         "GENERIC",
		"status":       "DONE",
		"tool_call_id": "tc-run-1",
		"created_at":   "2026-12-30T10:00:05Z",
		"content":      "PASS ok github.com/curia-work/curia/internal/transcript",
	})
	appendFile(t, tp, l3+l4+l5)

	res2, err := st.ReadTurns("agy", tp, ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns step2: %v", err)
	}
	tcs2 := res2.Turns[1].Blocks[0].ToolCalls
	if len(tcs2) != 2 {
		t.Fatalf("expected upsert to keep exactly 2 tool calls (no duplicate), got %d: %+v", len(tcs2), tcs2)
	}
	if tcs2[0].Status != "DONE" || !strings.Contains(tcs2[0].ResultPreview, "PASS") {
		t.Fatalf("expected final GENERIC result attached after intermediate RUNNING generic, got %+v", tcs2[0])
	}
}

func TestExtractAgyLiveStreamTools_RunningPreviewRedactionAndDedup(t *testing.T) {
	screen := strings.Join([]string{
		"> 排查 CI 失败原因",
		"○ Thought for 4s",
		"● Read(/home/dev/github/curia/internal/daemon/live_stream.go)",
		"  ⎿  Read 120 lines",
		"● Ran (curl -H 'Authorization: Bearer topsecret999' https://api.example.com/status && " + strings.Repeat("a", 130) + ")",
		"  ⎿  Running...",
		"⣾ Running command...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	tools := ExtractAgyLiveStreamToolsWithOptions(screen, AgyLiveStreamOptions{
		LastUserText: "排查 CI 失败原因",
	})
	if len(tools) != 2 {
		t.Fatalf("expected 2 extracted live tools, got %d: %+v", len(tools), tools)
	}
	if tools[0].Name != "read_file" || tools[0].Command != "daemon/live_stream.go" || tools[0].Status != "DONE" {
		t.Fatalf("unexpected first live tool: %+v", tools[0])
	}
	if tools[1].Name != "run_command" || tools[1].Status != "RUNNING" {
		t.Fatalf("expected second live tool to be RUNNING run_command, got %+v", tools[1])
	}
	if strings.Contains(tools[1].Command, "topsecret999") || !strings.Contains(tools[1].Command, "[REDACTED]") {
		t.Fatalf("expected bearer token redacted in live stream tool, got %q", tools[1].Command)
	}
	if utf8.RuneCountInString(tools[1].Command) > MaxToolCommandRunes {
		t.Fatalf("expected live stream command truncated <= %d runes, got %d", MaxToolCommandRunes, utf8.RuneCountInString(tools[1].Command))
	}

	// Deduplicating against persisted transcript tool drops the persisted read_file while keeping the still-running command.
	deduped := DeduplicateAgyLiveStreamTools(tools, []ToolCall{
		{Name: "read_file", Command: "daemon/live_stream.go", Detail: "daemon/live_stream.go"},
	})
	if len(deduped) != 1 || deduped[0].Name != "run_command" {
		t.Fatalf("expected only unpersisted running tool after dedup, got %+v", deduped)
	}
}
