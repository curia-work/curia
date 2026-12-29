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

func TestExtractAgyLiveStreamText_P1_2_NoBackwardsAnchorToStaleLastUserText(t *testing.T) {
	round1OnlyScreen := strings.Join([]string{
		"> 第一轮问题",
		"好的",
		"⠋ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	if HasNewerAgyUserTurn(round1OnlyScreen, "第一轮问题") {
		t.Fatalf("expected HasNewerAgyUserTurn=false when screen only contains persisted round 1")
	}

	round2UnpersistedScreen := strings.Join([]string{
		"> 第一轮问题",
		"第一轮的完整旧回复。",
		"",
		"> 第二轮新问题",
		"好的",
		"⠙ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	if !HasNewerAgyUserTurn(round2UnpersistedScreen, "第一轮问题") {
		t.Fatalf("expected HasNewerAgyUserTurn=true when a newer user prompt appears after lastUserText")
	}

	// Even if stale LastUserText & LastAssistantText ("好的") are still passed, we must
	// anchor at the newer user turn and never jump backwards or swallow the new reply.
	got := ExtractAgyLiveStreamTextWithOptions(round2UnpersistedScreen, AgyLiveStreamOptions{
		LastUserText:      "第一轮问题",
		LastAssistantText: "好的",
	})
	if got != "好的" {
		t.Fatalf("expected new round reply %q without backwards anchoring or stale dedup, got %q", "好的", got)
	}
}

func TestExtractAgyLiveStreamText_P1_3_DistinguishesBlockquoteFromUserPrompt(t *testing.T) {
	t.Run("scrolled_off_last_user_never_falls_back_to_plain_blockquote", func(t *testing.T) {
		screen := strings.Join([]string{
			"前文分析结果已经把用户输入滚出视口上方。",
			"",
			"> 架构设计应该优先考虑长期可维护性。",
			"",
			"综上所述，建议直接采用方案 A。",
			"⠋ Generating...",
			"────────────────────────────────────────",
			">",
			"────────────────────────────────────────",
			"esc to cancel",
		}, "\n")

		got := ExtractAgyLiveStreamTextWithOptions(screen, AgyLiveStreamOptions{
			LastUserText: "请帮我详细总结这篇文章的核心观点",
		})
		for _, want := range []string{
			"前文分析结果已经把用户输入滚出视口上方。",
			"> 架构设计应该优先考虑长期可维护性。",
			"综上所述，建议直接采用方案 A。",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("expected scrolled-off reply to preserve %q, got:\n%s", want, got)
			}
		}
	})

	t.Run("ansi_styled_user_prompt_vs_plain_and_dim_blockquotes", func(t *testing.T) {
		screen := strings.Join([]string{
			"\x1b[48;5;236m\x1b[36m> 请引用关键条款并说明原因\x1b[0m",
			"",
			"关键条款如下：",
			"",
			"> 第一条普通引用条款",
			"",
			"\x1b[90m> 第二条灰色样式引用条款\x1b[0m",
			"",
			"说明结束。",
			"⠙ Generating...",
			"esc to cancel",
		}, "\n")

		got := ExtractAgyLiveStreamTextWithOptions(screen, AgyLiveStreamOptions{
			LastUserText: "请引用关键条款并说明原因",
		})
		for _, want := range []string{
			"关键条款如下：",
			"> 第一条普通引用条款",
			"> 第二条灰色样式引用条款",
			"说明结束。",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("expected ANSI-distinguished blockquotes to preserve %q, got:\n%s", want, got)
			}
		}
		if strings.Contains(got, "请引用关键条款并说明原因") {
			t.Fatalf("user prompt leaked into preview:\n%s", got)
		}
	})

	t.Run("multiline_and_colon_leadin_blockquotes_without_ansi", func(t *testing.T) {
		screen := strings.Join([]string{
			"> 帮我整理会议纪要",
			"",
			"核心引用如下：",
			"",
			"> 第一行引用内容",
			"> 第二行引用内容",
			"",
			"以上为纪要全文。",
			"⠹ Generating...",
			"esc to cancel",
		}, "\n")

		got := ExtractAgyLiveStreamText(screen)
		for _, want := range []string{
			"核心引用如下：",
			"> 第一行引用内容",
			"> 第二行引用内容",
			"以上为纪要全文。",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("expected multi-line blockquote to preserve %q, got:\n%s", want, got)
			}
		}
	})
}

func TestExtractAgyLiveStreamText_P1_3_SkipsMultiLineMarkdownUserInput(t *testing.T) {
	lastUser := strings.Join([]string{
		"请按以下清单修复：",
		"",
		"# 背景",
		"- 修复采样退避",
		"- 修复引用块识别",
		"",
		"完成后给出验证结论",
	}, "\n")

	screen := strings.Join([]string{
		"> 请按以下清单修复：",
		"",
		"  # 背景",
		"  - 修复采样退避",
		"  - 修复引用块识别",
		"",
		"  完成后给出验证结论",
		"",
		"○ Thought for 3s",
		"已完成两项修复，所有单测均已通过。",
		"⠸ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	got := ExtractAgyLiveStreamTextWithOptions(screen, AgyLiveStreamOptions{
		LastUserText: lastUser,
	})
	if got != "已完成两项修复，所有单测均已通过。" {
		t.Fatalf("expected multi-line Markdown user input to be completely skipped, got:\n%s", got)
	}
}

func TestDeduplicateAgyLiveStreamText_P1_4_ExactAndMinLengthAnchored(t *testing.T) {
	persisted := "好的，我已经完成了 internal/daemon/live_stream.go 的代码检查，接下来准备运行全套单元测试验证修复效果。"

	// Short substring ("好的" / "单元测试") must NOT be swallowed.
	if got := DeduplicateAgyLiveStreamText("好的", persisted); got != "好的" {
		t.Fatalf("short substring must not be swallowed, got %q", got)
	}
	if got := DeduplicateAgyLiveStreamText("单元测试", persisted); got != "单元测试" {
		t.Fatalf("short middle substring must not be swallowed, got %q", got)
	}
	// Short prefix (< 24 runes) must NOT be swallowed.
	if got := DeduplicateAgyLiveStreamText("好的，我已经完成了", persisted); got != "好的，我已经完成了" {
		t.Fatalf("short prefix (<24 runes) must not be swallowed, got %q", got)
	}
	// Exact short match IS deduplicated.
	if got := DeduplicateAgyLiveStreamText("好的", "好的"); got != "" {
		t.Fatalf("exact short match should deduplicate, got %q", got)
	}
	// Long anchored prefix (>= 24 runes) IS deduplicated.
	longPrefix := "好的，我已经完成了 internal/daemon/live_stream.go 的代码检查"
	if got := DeduplicateAgyLiveStreamText(longPrefix, persisted); got != "" {
		t.Fatalf("long anchored prefix should deduplicate, got %q", got)
	}
	// Long anchored suffix (>= 24 runes, e.g. scrolled viewport) IS deduplicated.
	longSuffix := "internal/daemon/live_stream.go 的代码检查，接下来准备运行全套单元测试验证修复效果。"
	if got := DeduplicateAgyLiveStreamText(longSuffix, persisted); got != "" {
		t.Fatalf("long anchored suffix should deduplicate, got %q", got)
	}
	// Long middle substring (>= 24 runes, neither prefix nor suffix) must NOT be swallowed.
	longMiddle := "我已经完成了 internal/daemon/live_stream.go 的代码检查，接下来准备"
	if got := DeduplicateAgyLiveStreamText(longMiddle, persisted); got != longMiddle {
		t.Fatalf("long non-anchored middle substring must not be swallowed, got %q", got)
	}
}

func TestExtractAgyLiveStreamText_P2_1_TablesCodeBlocksAndASCIIRules(t *testing.T) {
	screen := strings.Join([]string{
		"> 请输出表格、代码示例和分隔线",
		"",
		"┌──────────────────────────────┬──────────────────────────────┐",
		"│ Column A Wide Header Cell    │ Column B Wide Header Cell    │",
		"├──────────────────────────────┼──────────────────────────────┤",
		"│ Row 1 Value Alpha            │ Row 1 Value Beta             │",
		"└──────────────────────────────┴──────────────────────────────┘",
		"",
		"Service Name Column            | Status Description Column Long Enough",
		"daemon-live-stream-service     | healthy and running smoothly on host",
		"",
		"- 列表项第一行",
		"  两空格续行应当合并",
		"- 带四空格代码块的列表项",
		"    const fourSpaces = true;",
		"- 带 Tab 代码块的列表项",
		"\tconst tabIndent = true;",
		"",
		"第一部分内容",
		"------------------------------",
		"第二部分内容",
		"==============================",
		"第三部分内容",
		"⠼ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	got := ExtractAgyLiveStreamText(screen)

	// Unicode box-drawing table lines must stay on separate lines.
	if !strings.Contains(got, "│ Column A Wide Header Cell    │ Column B Wide Header Cell    │\n├──────────────────────────────┼──────────────────────────────┤") {
		t.Fatalf("Unicode box-drawing table rows were erroneously joined:\n%s", got)
	}
	// Pipe table rows with " | " must stay on separate lines even when >= 52 cells.
	if !strings.Contains(got, "Service Name Column            | Status Description Column Long Enough\ndaemon-live-stream-service     | healthy and running smoothly on host") {
		t.Fatalf("pipe table rows were erroneously joined:\n%s", got)
	}
	// 2-space list continuation joins; 4-space and Tab code blocks stay separate.
	if !strings.Contains(got, "- 列表项第一行两空格续行应当合并") {
		t.Fatalf("expected 2-space list continuation to join:\n%s", got)
	}
	if !strings.Contains(got, "- 带四空格代码块的列表项\n    const fourSpaces = true;") {
		t.Fatalf("4-space code block was erroneously joined onto list item:\n%s", got)
	}
	if !strings.Contains(got, "- 带 Tab 代码块的列表项\n\tconst tabIndent = true;") {
		t.Fatalf("Tab code block was erroneously joined onto list item:\n%s", got)
	}
	// ASCII horizontal rules must NOT be trimmed as bottom prompt box chrome.
	for _, want := range []string{
		"第一部分内容",
		"------------------------------",
		"第二部分内容",
		"==============================",
		"第三部分内容",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected ASCII separator prose %q to be preserved, got:\n%s", want, got)
		}
	}
}

func TestTrimAgyBottomChrome_P2_1_PreservesNonPromptUnicodeRulesInProse(t *testing.T) {
	// Direct trimAgyBottomChrome check: two Unicode rules framing normal prose
	// (no prompt or background-task strip inside) must NOT be cut as a prompt box.
	directLines := splitAgyScreenLines(strings.Join([]string{
		"> 请对比一下",
		"",
		"────────────────────",
		"这是正文块内容而不是输入框",
		"────────────────────",
		"结尾说明",
	}, "\n"))
	trimmed := trimAgyBottomChrome(directLines)
	var joined []string
	for _, l := range trimmed {
		joined = append(joined, l.plain)
	}
	gotTrimmed := strings.Join(joined, "\n")
	if !strings.Contains(gotTrimmed, "这是正文块内容而不是输入框") || !strings.Contains(gotTrimmed, "结尾说明") {
		t.Fatalf("trimAgyBottomChrome truncated non-prompt Unicode-framed prose:\n%s", gotTrimmed)
	}

	// End-to-end check with a real bottom prompt box below the prose.
	screen := strings.Join([]string{
		"> 请对比一下",
		"",
		"────────────────────",
		"这是正文块内容而不是输入框",
		"────────────────────",
		"结尾说明",
		"⠋ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	got := ExtractAgyLiveStreamText(screen)
	if !strings.Contains(got, "这是正文块内容而不是输入框") || !strings.Contains(got, "结尾说明") {
		t.Fatalf("Unicode rules framing prose (without prompt/bg-task interior) should not truncate prose, got:\n%s", got)
	}
}
