package transcript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractAgyLiveStreamText_ChineseProseCodeAndFullTUIChromeFilter(t *testing.T) {
	screen := strings.Join([]string{
		"  ╭──────────────────────────────────────────╮",
		"  │ \x1b[1mAntigravity CLI 0.9.1\x1b[0m                    │",
		"  │ dev@example.com                          │",
		"  ╰──────────────────────────────────────────╯",
		"",
		"\x1b[36m> 帮我分析一下后端实时流式输出方案并给出核心函数原型\x1b[0m",
		"",
		"\x1b[90m○ Thought for 4s\x1b[0m",
		"● Read(internal/daemon/daemon.go)",
		"  ⎿  Read 180 lines",
		"● Explored 3 files",
		"● Ran (go test ./internal/transcript/...)",
		"  ⎿  ok github.com/curia-work/curia/internal/transcript 0.3s",
		"● Edited internal/transcript/agy_pty_stream.go",
		"  ⎿  Updated 24 lines",
		"● Bash(git status -sb)",
		"  ⎿  ## feat/agy-live-stream-preview",
		"● Updated steps",
		"  ⎿  ✓ Read daemon code",
		"     ● Implement PTY extractor",
		"     ○ Run verification tests",
		"",
		"\x1b[1m我已经完成代码分析，核心方案如下：\x1b[0m",
		"",
		"1. 仅在活跃运行态按节流周期提取可见正文，空闲零采样；",
		"2. 过滤所有状态栏与工具调用噪音，落盘后自动原子切换。",
		"",
		"```go",
		"func ExtractAgyLiveStreamText(screen string) string {",
		"    // Keep code block intact even if it contains > or 5h",
		"    return \"ok\"",
		"}",
		"```",
		"",
		"⠋ Generating...",
		"  └ Tip: Use /compact to free context",
		"────────────────────────────────────────────────────────────",
		"> \x1b[90mAuto mode: edits & safe commands auto-approved (shift+tab to cycle)\x1b[0m",
		"────────────────────────────────────────────────────────────",
		"Gemini Neon · high · 2 tasks · /tasks",
		"auto · Gemini 4 Neon (High) │ ctx 34% │ ⛁ 85%",
		"5h ▰▰▰▰▰▰▱▱ 71% ⟳3h19m │ 7d ▰▰▰▰▰▱▱▱ 58% ⟳6d12h │ ↑121.6k ↓18.4k ⛁677.3k │ $0.71",
		"esc to cancel · ? for shortcuts",
	}, "\n")

	got := ExtractAgyLiveStreamText(screen)

	wantParts := []string{
		"我已经完成代码分析，核心方案如下：",
		"1. 仅在活跃运行态按节流周期提取可见正文，空闲零采样；",
		"2. 过滤所有状态栏与工具调用噪音，落盘后自动原子切换。",
		"```go\nfunc ExtractAgyLiveStreamText(screen string) string {\n    // Keep code block intact even if it contains > or 5h\n    return \"ok\"\n}\n```",
	}
	for _, part := range wantParts {
		if !strings.Contains(got, part) {
			t.Fatalf("expected extracted text to contain %q\ngot:\n%s", part, got)
		}
	}

	forbidden := []string{
		"Antigravity CLI",
		"dev@example.com",
		"帮我分析一下后端实时流式输出方案",
		"Thought for",
		"Read(internal/daemon/daemon.go)",
		"Read 180 lines",
		"Explored 3 files",
		"Ran (go test",
		"Edited internal/transcript",
		"Bash(git status",
		"Updated steps",
		"Read daemon code",
		"Implement PTY extractor",
		"Generating...",
		"Tip:",
		"Auto mode:",
		"Gemini Neon",
		"ctx 34%",
		"5h ▰",
		"7d ▰",
		"$0.71",
		"esc to cancel",
		"? for shortcuts",
		"\x1b[",
	}
	for _, bad := range forbidden {
		if strings.Contains(got, bad) {
			t.Fatalf("extracted text leaked TUI noise %q\ngot:\n%s", bad, got)
		}
	}
}

func TestExtractAgyLiveStreamText_PureThinkingAndToolsReturnsEmpty(t *testing.T) {
	cases := []struct {
		name   string
		screen string
	}{
		{
			name: "braille_thinking_spinner_only",
			screen: strings.Join([]string{
				"Antigravity CLI 0.9.1",
				"dev@example.com",
				"",
				"> 请帮我检查构建状态",
				"",
				"⠋ Thinking...",
				"  └ Tip: You can switch conversations with /resume.",
				"────────────────────────────────────────",
				"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)",
				"────────────────────────────────────────",
				"auto · Gemini 4 Neon (High) │ ctx 12%",
				"5h ▰▰▰▰▰▰▱▱ 71% ⟳3h19m │ 7d ▰▰▰▰▰▱▱▱ 58% ⟳6d12h",
				"esc to cancel",
			}, "\n"),
		},
		{
			name: "running_tools_and_steps_only",
			screen: strings.Join([]string{
				"> 检查单测失败原因",
				"○ Thought for 6s",
				"● Read(internal/daemon/handlers.go)",
				"  ⎿  Read 210 lines",
				"● Updated steps",
				"  ⎿  ✓ Inspect handlers",
				"     ● Run go test",
				"     ○ Fix failure",
				"● Ran (go test ./internal/daemon/...)",
				"  ⎿  Running...",
				"⣾ Running command...",
				"────────────────────────────────────────",
				">",
				"────────────────────────────────────────",
				"Gemini Neon · high · 1 task · /tasks",
				"esc to cancel · ? for shortcuts",
			}, "\n"),
		},
		{
			name: "previous_round_finished_new_round_still_thinking",
			screen: strings.Join([]string{
				"> 第一轮问题",
				"第一轮的正式回复内容，不应在新一轮纯思考时漏出。",
				"",
				"> 第二轮新问题",
				"○ Thought for 2s",
				"⠙ Reading file...",
				"────────────────────────────────────────",
				">",
				"────────────────────────────────────────",
				"esc to cancel",
			}, "\n"),
		},
		{
			name: "interrupted_round",
			screen: strings.Join([]string{
				"> 帮我跑全套测试",
				"正在准备测试环境",
				"Interrupted · What should Antigravity CLI do instead?",
				"────────────────────────────────────────",
				"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)",
				"────────────────────────────────────────",
				"? for shortcuts",
			}, "\n"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractAgyLiveStreamText(tc.screen); got != "" {
				t.Fatalf("expected empty preview for %s, got %q", tc.name, got)
			}
		})
	}
}

func TestExtractAgyLiveStreamText_SuppressesDialogs(t *testing.T) {
	dialogs := []struct {
		name   string
		screen string
	}{
		{
			name: "permission_confirmation_dialog",
			screen: strings.Join([]string{
				"> 帮我清理临时目录",
				"Do you want to proceed?",
				"Bash command: rm -rf /tmp/demo-build",
				"> 1. Allow once",
				"  2. Allow always",
				"  3. Deny",
				"Enter to confirm · Esc to cancel",
				"auto · Gemini 4 Neon (High) │ ctx 18%",
			}, "\n"),
		},
		{
			name: "workspace_trust_dialog",
			screen: strings.Join([]string{
				"Accessing workspace: /home/dev/github/curia-wt-live-stream",
				"Do you trust the contents of this folder?",
				"> 1. Yes, I trust this folder",
				"  2. No, exit",
				"Enter to confirm · ↑/↓ to navigate",
			}, "\n"),
		},
		{
			name: "ask_question_dialog",
			screen: strings.Join([]string{
				"Question",
				"────────────────────────────────────────────────────────────",
				"Question 1/1: 请选择实现方案",
				"",
				"> 1. (Recommended) 方案 ①：真·实时流式预览",
				"  2. 方案 ②：状态提示增强",
				"",
				"  ↑/↓ Navigate · enter Select · esc Skip",
				"auto · Gemini 4 Neon (High) │ ctx 34%",
				"5h ▰▰▰▰▰▰▱▱ 71% ⟳3h19m │ 7d ▰▰▰▰▰▱▱▱ 58% ⟳6d12h",
			}, "\n"),
		},
	}

	for _, tc := range dialogs {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractAgyLiveStreamText(tc.screen); got != "" {
				t.Fatalf("expected dialog %s to never emit preview text, got %q", tc.name, got)
			}
		})
	}
}

func TestExtractAgyLiveStreamText_SoftWrapAndUnclosedCodeFence(t *testing.T) {
	screen := strings.Join([]string{
		"> 请解释终端软折行处理策略",
		"",
		"当终端宽度有限时，长中文段落会在行尾发生软折行我们需要在提取预览时把被",
		"截断的中文句子无缝拼接回同一自然段，而不是插入多余空格。",
		"",
		"Meanwhile long English prose lines wrapped near the terminal column boundary",
		"should be joined back together with a single space.",
		"",
		"```typescript",
		"export function streamPreview(text: string) {",
		"  return text.trim()",
		"⠹ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	got := ExtractAgyLiveStreamText(screen)

	wantCJK := "当终端宽度有限时，长中文段落会在行尾发生软折行我们需要在提取预览时把被截断的中文句子无缝拼接回同一自然段，而不是插入多余空格。"
	if !strings.Contains(got, wantCJK) {
		t.Fatalf("expected CJK soft-wrapped line to join without extra space:\nwant substring: %q\ngot:\n%s", wantCJK, got)
	}
	wantEN := "Meanwhile long English prose lines wrapped near the terminal column boundary should be joined back together with a single space."
	if !strings.Contains(got, wantEN) {
		t.Fatalf("expected English soft-wrapped line to join with single space:\nwant substring: %q\ngot:\n%s", wantEN, got)
	}
	wantCode := "```typescript\nexport function streamPreview(text: string) {\n  return text.trim()"
	if !strings.Contains(got, wantCode) {
		t.Fatalf("expected unclosed mid-stream code fence to stay intact:\ngot:\n%s", got)
	}
}

func TestExtractAgyLiveStreamText_PreservesMarkdownAlertBlockquote(t *testing.T) {
	screen := strings.Join([]string{
		"> 请给出迁移注意事项",
		"",
		"迁移步骤如下：",
		"",
		"> [!IMPORTANT]",
		"> 务必先备份配置文件再执行升级。",
		"",
		"完成后重启守护进程即可。",
		"⠸ Generating...",
		"esc to cancel",
	}, "\n")

	got := ExtractAgyLiveStreamText(screen)
	if !strings.Contains(got, "迁移步骤如下：") || !strings.Contains(got, "> [!IMPORTANT]") || !strings.Contains(got, "完成后重启守护进程即可。") {
		t.Fatalf("markdown alert blockquote should not be misidentified as user turn; got:\n%s", got)
	}
}

func TestExtractAgyLiveStreamTextWithOptions_DeduplicatesPersistedReply(t *testing.T) {
	screen := strings.Join([]string{
		"> 汇报一下结果",
		"",
		"第一阶段已检查完成。",
		"● Read(internal/daemon/live_stream.go)",
		"  ⎿  Read 90 lines",
		"第二阶段正在输出最新结论：所有测试均通过。",
		"⠼ Generating...",
		"esc to cancel",
	}, "\n")

	// 1. RoundDone == true -> immediately returns empty (anti-ghost on persist).
	if got := ExtractAgyLiveStreamTextWithOptions(screen, AgyLiveStreamOptions{RoundDone: true}); got != "" {
		t.Fatalf("expected empty when RoundDone=true, got %q", got)
	}

	// 2. Multi-step turn: step 1 text is already persisted -> only newly streaming step 2 suffix is emitted.
	gotStep2 := ExtractAgyLiveStreamTextWithOptions(screen, AgyLiveStreamOptions{
		LastUserText:      "汇报一下结果",
		LastAssistantText: "第一阶段已检查完成。",
	})
	if gotStep2 != "第二阶段正在输出最新结论：所有测试均通过。" {
		t.Fatalf("expected only newly streaming suffix, got %q", gotStep2)
	}

	// 3. Once full text is persisted in LastAssistantText -> immediately returns empty!
	gotAfterPersist := ExtractAgyLiveStreamTextWithOptions(screen, AgyLiveStreamOptions{
		LastUserText:      "汇报一下结果",
		LastAssistantText: "第一阶段已检查完成。\n\n第二阶段正在输出最新结论：所有测试均通过。",
	})
	if gotAfterPersist != "" {
		t.Fatalf("expected empty once persisted assistant text matches screen, got %q", gotAfterPersist)
	}
}

func TestStreamerPeekAgyLiveStreamContext_TracksRoundLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	appendLine := func(line string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(line + "\n"); err != nil {
			f.Close()
			t.Fatal(err)
		}
		_ = f.Close()
	}

	st := NewStreamer(StreamerOptions{StateDir: dir})

	// 1. New USER_INPUT: round is open, no tail assistant text yet.
	appendLine(`{"type":"USER_INPUT","step_index":1,"created_at":"2026-12-29T09:00:00Z","content":"帮我看下状态"}`)
	u, a, done := st.PeekAgyLiveStreamContext(path)
	if u != "帮我看下状态" || a != "" || done {
		t.Fatalf("after USER_INPUT: got user=%q assistant=%q done=%v", u, a, done)
	}

	// 2. Intermediate tool-calling PLANNER_RESPONSE: round still open, tail assistant has step-1 prose.
	appendLine(`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-12-29T09:00:01Z","status":"DONE","content":"先检查仓库状态。","tool_calls":[{"id":"tc1","name":"run_command","args":{"CommandLine":"git status"}}]}`)
	u, a, done = st.PeekAgyLiveStreamContext(path)
	if u != "帮我看下状态" || a != "先检查仓库状态。" || done {
		t.Fatalf("after tool PLANNER_RESPONSE: got user=%q assistant=%q done=%v", u, a, done)
	}

	// 3. Final PLANNER_RESPONSE DONE (no tool_calls): round is done and tail assistant has full reply.
	appendLine(`{"type":"PLANNER_RESPONSE","step_index":3,"created_at":"2026-12-29T09:00:04Z","status":"DONE","content":"仓库干净，一切正常。"}`)
	u, a, done = st.PeekAgyLiveStreamContext(path)
	if u != "帮我看下状态" || !strings.Contains(a, "仓库干净，一切正常。") || !done {
		t.Fatalf("after final PLANNER_RESPONSE: got user=%q assistant=%q done=%v", u, a, done)
	}
}
