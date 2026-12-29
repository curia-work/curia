package distill

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)

	tests := []struct {
		spec    string
		want    time.Time
		wantErr bool
	}{
		{"", now.Add(-7 * 24 * time.Hour), false},
		{"7d", now.Add(-7 * 24 * time.Hour), false},
		{"14d", now.Add(-14 * 24 * time.Hour), false},
		{"30d", now.Add(-30 * 24 * time.Hour), false},
		{"24h", now.Add(-24 * time.Hour), false},
		{"2w", now.Add(-14 * 24 * time.Hour), false},
		{"1d12h", now.Add(-36 * time.Hour), false},
		{"90m", now.Add(-90 * time.Minute), false},
		{"2026-12-22", time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), false},
		{"2026-12-22T08:30:00Z", time.Date(2026, 12, 22, 8, 30, 0, 0, time.UTC), false},
		{"0d", time.Time{}, true},
		{"-7d", time.Time{}, true},
		{"-24h", time.Time{}, true},
		{"abc", time.Time{}, true},
		{"7x", time.Time{}, true},
	}

	for _, tc := range tests {
		got, err := ParseSince(tc.spec, now)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseSince(%q) expected error, got %v", tc.spec, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseSince(%q) unexpected error: %v", tc.spec, err)
			continue
		}
		if !got.Equal(tc.want) {
			t.Errorf("ParseSince(%q) = %v, want %v", tc.spec, got, tc.want)
		}
	}
}

func TestPurifyUserAndAssistantFilters(t *testing.T) {
	// 1. Noise user messages must be 100% dropped.
	noiseInputs := []string{
		"[curia] 秘书启动：先按工作手册用后台命令挂上监听 `curia watch`",
		"[curia] 秘书会话启动 / 重启 / 恢复初始化（不是用户说的话）",
		"[curia] Secretary started: first arm `curia watch`",
		"[curia 通知] worker auth 发来汇报",
		"[curia 进度] auth: running tests",
		"[curia 异常] worker build 卡在权限框",
		"[定时任务 r3] 检查部署状态",
		"The following system message was injected by a SessionStart hook:\nfoo",
		"<SYSTEM_MESSAGE>\ninternal hook noise\n</SYSTEM_MESSAGE>",
		"<CONTEXT_SUMMARY>\nlong auto-generated summary\n</CONTEXT_SUMMARY>",
		"This session is being continued from a previous conversation that ran out of context. The conversation is summarized below: ...",
		"   \n\t  ",
	}
	for _, in := range noiseInputs {
		if text, _, keep := PurifyUserText(in, 0); keep {
			t.Errorf("expected noise user message to be dropped, kept=%q (input=%q)", text, in)
		}
	}

	// 2. Real user messages, desktop messages, BatchReview, and attachments must be preserved.
	br := "[BatchReview b-10]\n### #1 src/main.go\n> old line\n批注：这里改成直接返回错误"
	if text, _, keep := PurifyUserText(br, 0); !keep || !strings.Contains(text, "[BatchReview b-10]") || !strings.Contains(text, "直接返回错误") {
		t.Fatalf("BatchReview was not preserved: keep=%v text=%q", keep, text)
	}

	curiaBR := "[curia 划词批注回复 · 共 1 处]\n### 批注 #1\n指令：标题太长，精简成一行"
	if text, _, keep := PurifyUserText(curiaBR, 0); !keep || !strings.Contains(text, "精简成一行") {
		t.Fatalf("curia inline BatchReview was not preserved: keep=%v text=%q", keep, text)
	}

	desk := "[curia] 用户从桌面端发来的消息（desktop）：以后 PR 复审完先跑全套测试再推"
	if text, _, keep := PurifyUserText(desk, 0); !keep || text != "以后 PR 复审完先跑全套测试再推" {
		t.Fatalf("desktop user message unwrap failed: keep=%v text=%q", keep, text)
	}

	withAtt := "看下这个截图报错\n\n附图：\n- `/tmp/err1.png`\n- `/tmp/err2.png`"
	text, attN, keep := PurifyUserText(withAtt, 0)
	if !keep || attN != 2 || !strings.Contains(text, "[attachment]") || strings.Contains(text, "/tmp/err1.png") {
		t.Fatalf("attachment normalization failed: keep=%v attN=%d text=%q", keep, attN, text)
	}

	onlyAtt := "附图：\n- `/tmp/only.png`"
	text, attN, keep = PurifyUserText(onlyAtt, 0)
	if !keep || attN != 1 || text != "[attachment]" {
		t.Fatalf("attachment-only turn failed: keep=%v attN=%d text=%q", keep, attN, text)
	}

	// 3. Assistant silent placeholders & thinking tags stripped.
	for _, silent := range []string{"", "  ", "·", "...", "…", "（静默）", "[silent]", "<thinking>secret plan</thinking>\n  "} {
		if got, keep := PurifyAssistantText(silent); keep {
			t.Errorf("expected silent assistant text %q dropped, got %q", silent, got)
		}
	}
	gotAsst, keep := PurifyAssistantText("<thought>internal chain of thought</thought>\n已开 `auth` worker 重构登录。")
	if !keep || gotAsst != "已开 `auth` worker 重构登录。" {
		t.Fatalf("expected thought stripped and reply preserved, got keep=%v text=%q", keep, gotAsst)
	}
}

func mustJSONLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b) + "\n"
}

func writeFixtureFile(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatalf("Chtimes %s: %v", path, err)
		}
	}
}

func TestExtractAgyAndClaudeFullPipeline(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	agyDir := filepath.Join(root, "agy-data")
	claudeDir := filepath.Join(root, "claude-config")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	since := now.Add(-7 * 24 * time.Hour)
	inWindowTS1 := now.Add(-48 * time.Hour)
	inWindowTS2 := now.Add(-24 * time.Hour)
	outOfWindowTS := now.Add(-12 * 24 * time.Hour)

	// Configure curia home: registry with 1 normal worker + 1 discuss worker, plus agy-secretary-sessions.json.
	regDoc := map[string]any{
		"workers": map[string]any{
			"auth-worker": map[string]any{
				"agent":   "agy",
				"session": "agy-worker-1",
				"status":  "IDLE",
			},
			"arch-discuss": map[string]any{
				"agent":   "claude",
				"session": "claude-discuss-1",
				"status":  "DISCUSS",
				"mode":    "discuss",
			},
		},
	}
	regBytes, _ := json.Marshal(regDoc)
	writeFixtureFile(t, filepath.Join(home, "registry.json"), string(regBytes), now)

	secSessionsDoc := map[string]any{
		"sessions": map[string]any{
			"agy-sec-main": map[string]any{"injected_at": float64(inWindowTS1.Unix())},
		},
	}
	secSessionsBytes, _ := json.Marshal(secSessionsDoc)
	writeFixtureFile(t, filepath.Join(home, "agy-secretary-sessions.json"), string(secSessionsBytes), now)
	writeFixtureFile(t, filepath.Join(home, "secretary.session"), "claude-sec-main\n", now)

	// Archived worker in history/ (must be excluded even if in same Claude project dir).
	archivedMD := "---\nworker: \"old-worker\"\nagent: \"claude\"\nsession: \"claude-archived-worker\"\n---\n# Summary\nDone.\n"
	writeFixtureFile(t, filepath.Join(home, "history", "2026-12", "2026-12-27-old-worker.md"), archivedMD, inWindowTS2)

	// ---------- 1. Agy Secretary Main Session (with noise, tool calls, thinking, hydration, attachments, BatchReview, silent turn) ----------
	hugeToolNoise := strings.Repeat("NOISE_TOOL_OUTPUT_PAYLOAD_", 120)
	hugeThinking := strings.Repeat("SECRET_THINKING_CHAIN_", 80)

	var agyMain strings.Builder
	// Out-of-window turn (12 days ago -> must be excluded by --since 7d)
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": outOfWindowTS.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n十二天前的老问题不应该被抽出来\n</USER_REQUEST>",
	}))
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": outOfWindowTS.Add(time.Minute).Format(time.RFC3339),
		"content": "十二天前的回复也不该出现",
	}))
	// Pure bootstrap wakeup -> must be stripped
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 2, "type": "USER_INPUT", "created_at": inWindowTS1.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n[curia] 秘书启动：先按工作手册用后台命令挂上监听 `curia watch`\n</USER_REQUEST>\n<SYSTEM_MESSAGE>\nSessionStart hook payload\n</SYSTEM_MESSAGE>",
	}))
	// Real user turn with uploaded image + hook SYSTEM_MESSAGE noise
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 3, "type": "USER_INPUT", "created_at": inWindowTS1.Add(2 * time.Minute).Format(time.RFC3339),
		"content": "<USER_REQUEST>\n以后不要在汇报里写工时预估，直接给结论。\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe user has uploaded 1 image(s):\n- /tmp/screenshot-01.png\n</ADDITIONAL_METADATA>\n<SYSTEM_MESSAGE>\n[curia 进度] auth-worker: running\n</SYSTEM_MESSAGE>",
	}))
	// Secretary response with huge thinking + tool_calls + truncated content hydrated from transcript_full.jsonl
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 4, "type": "PLANNER_RESPONSE", "created_at": inWindowTS1.Add(3 * time.Minute).Format(time.RFC3339),
		"thinking": hugeThinking,
		"tool_calls": []any{
			map[string]any{"id": "tc-1", "name": "run_command", "args": map[string]any{"CommandLine": "curia status --active"}},
		},
	}))
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 5, "type": "GENERIC", "status": "DONE", "tool_call_id": "tc-1", "created_at": inWindowTS1.Add(3*time.Minute + 2*time.Second).Format(time.RFC3339),
		"content": hugeToolNoise,
	}))
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 6, "type": "PLANNER_RESPONSE", "created_at": inWindowTS1.Add(3*time.Minute + 5*time.Second).Format(time.RFC3339),
		"thinking":         hugeThinking,
		"content":          "收到...",
		"truncated_fields": []any{"content"},
	}))
	// Background [curia 通知] + curia silent turn -> 100% dropped!
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 7, "type": "SYSTEM_MESSAGE", "created_at": inWindowTS1.Add(10 * time.Minute).Format(time.RFC3339),
		"content": "<SYSTEM_MESSAGE>\n[curia 通知] worker auth-worker PROGRESS\n</SYSTEM_MESSAGE>",
	}))
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 8, "type": "PLANNER_RESPONSE", "created_at": inWindowTS1.Add(10*time.Minute + 2*time.Second).Format(time.RFC3339),
		"thinking": "巡检无异常",
		"content":  "巡检正常，静默收尾",
		"tool_calls": []any{
			map[string]any{"id": "tc-silent", "name": "run_command", "args": map[string]any{"CommandLine": "curia silent"}},
		},
	}))
	// Desktop BatchReview via SYSTEM_MESSAGE -> preserved as real user input!
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 9, "type": "SYSTEM_MESSAGE", "created_at": inWindowTS1.Add(20 * time.Minute).Format(time.RFC3339),
		"content": "<SYSTEM_MESSAGE>\n[curia] 用户从桌面端发来的消息（desktop）：[BatchReview b-77]\n### #1 report.md\n批注：这一段太啰嗦，压成三行以内\n</SYSTEM_MESSAGE>",
	}))
	agyMain.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 10, "type": "PLANNER_RESPONSE", "created_at": inWindowTS1.Add(21 * time.Minute).Format(time.RFC3339),
		"content": "好的，已按批注 #1 压缩成三行。",
	}))

	agyMainLogs := filepath.Join(agyDir, "brain", "agy-sec-main", ".system_generated", "logs")
	writeFixtureFile(t, filepath.Join(agyMainLogs, "transcript.jsonl"), agyMain.String(), inWindowTS1)

	agyFull := mustJSONLine(t, map[string]any{
		"step_index": 6, "type": "PLANNER_RESPONSE", "created_at": inWindowTS1.Add(3*time.Minute + 5*time.Second).Format(time.RFC3339),
		"content": "收到，以后汇报绝不写工时预估，直接给结论与关键数字。",
	})
	writeFixtureFile(t, filepath.Join(agyMainLogs, "transcript_full.jsonl"), agyFull, inWindowTS1)

	// ---------- 2. Agy Worker Sub-Sessions (MUST BE 100% EXCLUDED) ----------
	// 2a. Registered worker in registry.json
	agyWorker1 := mustJSONLine(t, map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": inWindowTS1.Format(time.RFC3339),
		"content": "<USER_REQUEST>\nWORKER_INTERNAL_LEAK_1\n</USER_REQUEST>",
	}) + mustJSONLine(t, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": inWindowTS1.Format(time.RFC3339),
		"content": "WORKER_REPLY_LEAK_1",
	})
	writeFixtureFile(t, filepath.Join(agyDir, "brain", "agy-worker-1", ".system_generated", "logs", "transcript.jsonl"), agyWorker1, inWindowTS1)

	// 2b. Unregistered worker session identified by worker prompt marker
	agyWorker2 := mustJSONLine(t, map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": inWindowTS1.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n# 你是 Curia worker「temp-worker」\nWORKER_INTERNAL_LEAK_2\n</USER_REQUEST>",
	})
	writeFixtureFile(t, filepath.Join(agyDir, "brain", "agy-worker-unreg", ".system_generated", "logs", "transcript.jsonl"), agyWorker2, inWindowTS1)

	// ---------- 3. Claude Code Secretary Main Session ----------
	secProjDir := claudeProjectDir(claudeDir, home)
	var claudeMain strings.Builder
	// isMeta -> dropped
	claudeMain.WriteString(mustJSONLine(t, map[string]any{
		"type": "user", "isMeta": true, "timestamp": inWindowTS2.Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "META_PROMPT_SHOULD_BE_DROPPED"},
	}))
	// isCompactSummary -> dropped
	claudeMain.WriteString(mustJSONLine(t, map[string]any{
		"type": "user", "isCompactSummary": true, "timestamp": inWindowTS2.Add(time.Minute).Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "COMPACT_SUMMARY_SHOULD_BE_DROPPED"},
	}))
	// [curia 进度] + <CONTEXT_SUMMARY> -> dropped
	claudeMain.WriteString(mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": inWindowTS2.Add(2 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "<CONTEXT_SUMMARY>\nauto context\n</CONTEXT_SUMMARY>\n[curia 进度] auth: step 2"},
	}))
	// Real user turn with image attachment block + text
	claudeMain.WriteString(mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": inWindowTS2.Add(5 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": strings.Repeat("AAAA", 400)}},
				map[string]any{"type": "text", "text": "这个 PR 的架构图我截给你，帮我派人做 code review"},
			},
		},
	}))
	// Assistant turn streamed across 2 JSONL entries sharing msg_01 (thinking + tool_use + functionCall + text)
	claudeMain.WriteString(mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": inWindowTS2.Add(5*time.Minute + 5*time.Second).Format(time.RFC3339),
		"message": map[string]any{
			"id":   "msg_01",
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "thinking", "thinking": hugeThinking},
				map[string]any{"type": "redacted_thinking", "data": "REDACTED_SECRET"},
				map[string]any{"type": "tool_use", "id": "tu_1", "name": "Bash", "input": map[string]any{"command": "curia spawn pr-review"}},
				map[string]any{"functionCall": map[string]any{"name": "read_file", "args": map[string]any{"path": "/etc/hosts"}}},
			},
		},
	}))
	// Pure tool_result + functionResponse user line -> must be 100% dropped!
	claudeMain.WriteString(mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": inWindowTS2.Add(5*time.Minute + 8*time.Second).Format(time.RFC3339),
		"message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": hugeToolNoise},
				map[string]any{"functionResponse": map[string]any{"name": "read_file", "response": map[string]any{"content": "FUNC_RESP_NOISE"}}},
			},
		},
	}))
	// Final assistant text (and duplicate line with same msg_02 to test deduplication)
	claudeMain.WriteString(mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": inWindowTS2.Add(6 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{
			"id":   "msg_02",
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "text", "text": "已开 `pr-review`（agy）：按截图检查架构与代码改动。"},
			},
		},
	}))
	claudeMain.WriteString(mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": inWindowTS2.Add(6*time.Minute + time.Second).Format(time.RFC3339),
		"message": map[string]any{
			"id":   "msg_02",
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "text", "text": "已开 `pr-review`（agy）：按截图检查架构与代码改动。"},
			},
		},
	}))
	writeFixtureFile(t, filepath.Join(secProjDir, "claude-sec-main.jsonl"), claudeMain.String(), inWindowTS2)

	// ---------- 4. Claude Worker / Subagent / Review sessions in SAME project dir (MUST BE EXCLUDED) ----------
	// 4a. review-20261229 worker running with --dir $CURIA_HOME
	reviewWorker := mustJSONLine(t, map[string]any{
		"type": "custom-title", "customTitle": "review-20261229",
	}) + mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": inWindowTS2.Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "复盘（2026-12-29）：REVIEW_WORKER_LEAK"},
	})
	writeFixtureFile(t, filepath.Join(secProjDir, "claude-review-worker.jsonl"), reviewWorker, inWindowTS2)

	// 4b. Sidechain session
	sidechain := mustJSONLine(t, map[string]any{
		"type": "user", "isSidechain": true, "timestamp": inWindowTS2.Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "SIDECHAIN_LEAK"},
	})
	writeFixtureFile(t, filepath.Join(secProjDir, "claude-sidechain.jsonl"), sidechain, inWindowTS2)

	// 4c. Subagent under subagents/ directory
	subagent := mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": inWindowTS2.Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "SUBAGENT_DIR_LEAK"},
	})
	writeFixtureFile(t, filepath.Join(secProjDir, "subagents", "agent-1.jsonl"), subagent, inWindowTS2)

	// 4d. Archived worker listed in history/
	archivedWorker := mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": inWindowTS2.Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "ARCHIVED_WORKER_LEAK"},
	})
	writeFixtureFile(t, filepath.Join(secProjDir, "claude-archived-worker.jsonl"), archivedWorker, inWindowTS2)

	// ---------- 5. --discuss session (INCLUDED when IncludeDiscuss=true) ----------
	discussProj := filepath.Join(claudeDir, "projects", "-tmp-discuss")
	discussJSONL := mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": inWindowTS2.Add(15 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "我们讨论下 handbook 和 memory 的边界划分"},
	}) + mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": inWindowTS2.Add(16 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{"id": "d1", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "建议个人跨项目习惯放 handbook，具体项目事实放 memory。"}}},
	})
	writeFixtureFile(t, filepath.Join(discussProj, "claude-discuss-1.jsonl"), discussJSONL, inWindowTS2)

	// ---------- 6. Offline inbox in umb.db (1 new message + 1 duplicate of existing turn) ----------
	seedUMBInbox(t, filepath.Join(home, "umb.db"), []struct {
		at, text, sender, subtype string
	}{
		{inWindowTS2.Add(30 * time.Minute).Format(time.RFC3339), "[curia] 用户从桌面端发来的消息（offline）：下周开始每周五跑一次 distill", "desktop", "desktop_user"},
		// Duplicate of already-extracted user turn -> should be deduplicated
		{inWindowTS2.Add(31 * time.Minute).Format(time.RFC3339), "[curia] 用户从桌面端发来的消息（desktop）：[BatchReview b-77]\n### #1 report.md\n批注：这一段太啰嗦，压成三行以内", "desktop", "desktop_user"},
		// Routine worker alert -> NOT user inbox, must be ignored
		{inWindowTS2.Add(32 * time.Minute).Format(time.RFC3339), "[curia 通知] worker done", "worker:auth", "worker_report"},
	})

	// ---------- Run Extract ----------
	res, err := Extract(Options{
		Home:           home,
		AgyDir:         agyDir,
		ClaudeDir:      claudeDir,
		Since:          since,
		SinceLabel:     "7d",
		Now:            now,
		IncludeDiscuss: true,
		IncludeInbox:   true,
	})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	md := res.Markdown

	// Assert ALL forbidden noise & worker leaks are 100% stripped!
	forbidden := []string{
		"NOISE_TOOL_OUTPUT_PAYLOAD_",
		"SECRET_THINKING_CHAIN_",
		"REDACTED_SECRET",
		"FUNC_RESP_NOISE",
		"SessionStart hook payload",
		"[curia 进度]",
		"[curia 通知]",
		"[curia] 秘书启动",
		"巡检正常，静默收尾",
		"META_PROMPT_SHOULD_BE_DROPPED",
		"COMPACT_SUMMARY_SHOULD_BE_DROPPED",
		"<CONTEXT_SUMMARY>",
		"<SYSTEM_MESSAGE>",
		"十二天前的老问题",
		"十二天前的回复",
		"WORKER_INTERNAL_LEAK_1",
		"WORKER_REPLY_LEAK_1",
		"WORKER_INTERNAL_LEAK_2",
		"REVIEW_WORKER_LEAK",
		"SIDECHAIN_LEAK",
		"SUBAGENT_DIR_LEAK",
		"ARCHIVED_WORKER_LEAK",
		"/tmp/screenshot-01.png",
	}
	for _, bad := range forbidden {
		if strings.Contains(md, bad) {
			t.Errorf("clean-dialog.md leaked forbidden noise/worker content %q\n--- OUTPUT ---\n%s", bad, md)
		}
	}

	// Assert ALL legitimate face-to-face content IS preserved!
	required := []string{
		"以后不要在汇报里写工时预估，直接给结论。",
		"收到，以后汇报绝不写工时预估，直接给结论与关键数字。", // hydrated from transcript_full.jsonl!
		"[BatchReview b-77]",
		"这一段太啰嗦，压成三行以内",
		"好的，已按批注 #1 压缩成三行。",
		"这个 PR 的架构图我截给你，帮我派人做 code review",
		"[attachment]",
		"已开 `pr-review`（agy）：按截图检查架构与代码改动。",
		"我们讨论下 handbook 和 memory 的边界划分",
		"建议个人跨项目习惯放 handbook，具体项目事实放 memory。",
		"下周开始每周五跑一次 distill",
	}
	for _, want := range required {
		if !strings.Contains(md, want) {
			t.Errorf("clean-dialog.md missing expected content %q\n--- OUTPUT ---\n%s", want, md)
		}
	}

	// Verify deduplication: streaming duplicate assistant text & duplicate offline inbox must appear only once.
	if c := strings.Count(md, "已开 `pr-review`（agy）"); c != 1 {
		t.Errorf("expected deduplicated Claude assistant reply count=1, got %d", c)
	}
	if c := strings.Count(md, "[BatchReview b-77]"); c != 1 {
		t.Errorf("expected deduplicated BatchReview count=1, got %d", c)
	}

	// Verify stats & compression accuracy.
	if res.Stats.SessionsIncluded != 2 {
		t.Errorf("SessionsIncluded = %d, want 2 (agy + claude secretary)", res.Stats.SessionsIncluded)
	}
	if res.Stats.DiscussSessions != 1 {
		t.Errorf("DiscussSessions = %d, want 1", res.Stats.DiscussSessions)
	}
	if res.Stats.InboxMessages != 1 {
		t.Errorf("InboxMessages = %d, want 1 (deduplicated)", res.Stats.InboxMessages)
	}
	if res.Stats.UserTurns != 5 || res.Stats.AssistantTurns != 4 || res.Stats.TotalTurns != 9 {
		t.Errorf("turns = (%d user / %d asst / %d total), want (5 / 4 / 9)", res.Stats.UserTurns, res.Stats.AssistantTurns, res.Stats.TotalTurns)
	}
	if res.Stats.RawBytes <= res.Stats.CleanBytes {
		t.Errorf("expected RawBytes (%d) > CleanBytes (%d)", res.Stats.RawBytes, res.Stats.CleanBytes)
	}
	wantRatio := float64(res.Stats.RawBytes) / float64(res.Stats.CleanBytes)
	if math.Abs(res.Stats.CompressionRatio-wantRatio) > 0.01 {
		t.Errorf("CompressionRatio = %.3f, want %.3f", res.Stats.CompressionRatio, wantRatio)
	}
	if res.Stats.CompressionRatio < 5.0 || res.Stats.DenoisePct < 80.0 {
		t.Errorf("expected strong compression on noisy fixture, got %.2fx / %.1f%%", res.Stats.CompressionRatio, res.Stats.DenoisePct)
	}

	// Verify IncludeDiscuss=false & IncludeInbox=false excludes discuss and inbox.
	resSecOnly, err := Extract(Options{
		Home:           home,
		AgyDir:         agyDir,
		ClaudeDir:      claudeDir,
		Since:          since,
		SinceLabel:     "7d",
		Now:            now,
		IncludeDiscuss: false,
		IncludeInbox:   false,
	})
	if err != nil {
		t.Fatalf("Extract secretary-only failed: %v", err)
	}
	if resSecOnly.Stats.DiscussSessions != 0 || resSecOnly.Stats.InboxMessages != 0 {
		t.Errorf("expected 0 discuss/inbox when disabled, got discuss=%d inbox=%d", resSecOnly.Stats.DiscussSessions, resSecOnly.Stats.InboxMessages)
	}
	if strings.Contains(resSecOnly.Markdown, "下周开始每周五跑一次 distill") || strings.Contains(resSecOnly.Markdown, "边界划分") {
		t.Errorf("discuss/inbox leaked when disabled")
	}
}

func TestExtractDoesNotCreateUMBOnReadOnlyHome(t *testing.T) {
	home := t.TempDir()
	res, err := Extract(Options{
		Home:         home,
		AgyDir:       filepath.Join(home, "no-agy"),
		ClaudeDir:    filepath.Join(home, "no-claude"),
		IncludeInbox: true,
	})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	if res.Stats.TotalTurns != 0 {
		t.Fatalf("expected 0 turns, got %d", res.Stats.TotalTurns)
	}
	if _, err := os.Stat(filepath.Join(home, "umb.db")); !os.IsNotExist(err) {
		t.Fatalf("Extract must not create umb.db when absent")
	}
}

func TestExtractHeuristicDiscoveryAttachmentsAndSymlinkGuard(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	agyDir := filepath.Join(root, "agy")
	claudeDir := filepath.Join(root, "claude")
	outsideDir := filepath.Join(root, "outside")
	for _, d := range []string{home, agyDir, claudeDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	ts := now.Add(-12 * time.Hour)

	// 1. Unregistered agy secretary session discovered via `# 你是 Curia 秘书` marker.
	unregAgy := mustJSONLine(t, map[string]any{
		"step_index": 0, "type": "SYSTEM_MESSAGE", "created_at": ts.Format(time.RFC3339),
		"content": "<SYSTEM_MESSAGE>\n# 你是 Curia 秘书\n</SYSTEM_MESSAGE>",
	}) + mustJSONLine(t, map[string]any{
		"step_index": 1, "type": "USER_INPUT", "created_at": ts.Add(time.Minute).Format(time.RFC3339),
		"content": "<USER_REQUEST>\n给所有报错加绝对路径链接\n</USER_REQUEST>",
	}) + mustJSONLine(t, map[string]any{
		"step_index": 2, "type": "PLANNER_RESPONSE", "created_at": ts.Add(2 * time.Minute).Format(time.RFC3339),
		"content": "好的，后续报错统一附绝对路径。",
	})
	writeFixtureFile(t, filepath.Join(agyDir, "brain", "agy-heuristic-sec", ".system_generated", "logs", "transcript.jsonl"), unregAgy, ts)

	// 2. Non-Curia random agy session (no secretary markers) -> must NOT be included.
	randomAgy := mustJSONLine(t, map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": ts.Format(time.RFC3339),
		"content": "<USER_REQUEST>\nRANDOM_NON_CURIA_CHAT\n</USER_REQUEST>",
	})
	writeFixtureFile(t, filepath.Join(agyDir, "brain", "agy-random-chat", ".system_generated", "logs", "transcript.jsonl"), randomAgy, ts)

	// 3. Symlink escaping outside $AGY_DATA_DIR -> must be rejected by root containment guard.
	secretFile := filepath.Join(outsideDir, "secret.jsonl")
	writeFixtureFile(t, secretFile, mustJSONLine(t, map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": ts.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n# 你是 Curia 秘书\nSYMLINK_ESCAPE_SECRET\n</USER_REQUEST>",
	}), ts)
	symLogs := filepath.Join(agyDir, "brain", "agy-sym-escape", ".system_generated", "logs")
	if err := os.MkdirAll(symLogs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretFile, filepath.Join(symLogs, "transcript.jsonl")); err != nil {
		t.Fatal(err)
	}

	// 4. Claude attachment-only (image + document) user turn.
	secProj := claudeProjectDir(claudeDir, home)
	attOnlyClaude := mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": ts.Add(5 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "abc"}},
				map[string]any{"type": "document", "source": map[string]any{"type": "base64", "data": "def"}},
			},
		},
	})
	writeFixtureFile(t, filepath.Join(secProj, "claude-att-only.jsonl"), attOnlyClaude, ts)

	res, err := Extract(Options{
		Home:           home,
		AgyDir:         agyDir,
		ClaudeDir:      claudeDir,
		Since:          now.Add(-7 * 24 * time.Hour),
		SinceLabel:     "7d",
		Now:            now,
		IncludeDiscuss: true,
		IncludeInbox:   true,
	})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	if !strings.Contains(res.Markdown, "给所有报错加绝对路径链接") {
		t.Errorf("expected heuristic agy secretary session included:\n%s", res.Markdown)
	}
	if !strings.Contains(res.Markdown, "[attachment] [attachment]") {
		t.Errorf("expected attachment-only Claude turn preserved as [attachment] [attachment]:\n%s", res.Markdown)
	}
	if strings.Contains(res.Markdown, "RANDOM_NON_CURIA_CHAT") {
		t.Errorf("random non-curia agy session leaked")
	}
	if strings.Contains(res.Markdown, "SYMLINK_ESCAPE_SECRET") {
		t.Errorf("symlink escape file leaked")
	}
}

func seedUMBInbox(t *testing.T, dbPath string, rows []struct{ at, text, sender, subtype string }) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, at TEXT, text TEXT, recipient TEXT, sender TEXT, subtype TEXT)`)
	if err != nil {
		t.Fatalf("create table: %v", err)
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO events (at, text, recipient, sender, subtype) VALUES (?, ?, 'secretary', ?, ?)`, r.at, r.text, r.sender, r.subtype); err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
	_ = fmt.Sprint()
}

func TestAgyResearchSubagentAndNonAnchorExcluded(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	agyDir := filepath.Join(root, "agy")
	claudeDir := filepath.Join(root, "claude")
	for _, d := range []string{home, agyDir, claudeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	ts := now.Add(-6 * time.Hour)

	// 1. Ordinary research subagent mentioning curia watch / curia status / secretary-notes.md / secretary-prompt.md / agy-secretary-sessions.json.
	researchSubagent := mustJSONLine(t, map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": ts.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n帮我调研 curia watch、curia status、secretary-notes.md、secretary-prompt.md 和 agy-secretary-sessions.json 的实现细节。\nRESEARCH_SUBAGENT_LEAK\n</USER_REQUEST>",
	}) + mustJSONLine(t, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": ts.Add(time.Minute).Format(time.RFC3339),
		"content": "已排查 curia watch 与 secretary-notes.md，RESEARCH_SUBAGENT_REPLY_LEAK。",
	})
	writeFixtureFile(t, filepath.Join(agyDir, "brain", "agy-research-subagent", ".system_generated", "logs", "transcript.jsonl"), researchSubagent, ts)

	// 2. Non-secretary Agy session whose tool output reads prompts/secretary.md (contains `# 你是 Curia 秘书` in GENERIC only).
	readerSession := mustJSONLine(t, map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": ts.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n帮我读一下仓库里的 prompts/secretary.md\nREADER_SESSION_LEAK\n</USER_REQUEST>",
	}) + mustJSONLine(t, map[string]any{
		"step_index": 1, "type": "GENERIC", "status": "DONE", "created_at": ts.Add(time.Second).Format(time.RFC3339),
		"content": "# 你是 Curia 秘书\n这里是文件内容",
	}) + mustJSONLine(t, map[string]any{
		"step_index": 2, "type": "PLANNER_RESPONSE", "created_at": ts.Add(time.Minute).Format(time.RFC3339),
		"content": "已读完 prompts/secretary.md，READER_REPLY_LEAK。",
	})
	writeFixtureFile(t, filepath.Join(agyDir, "brain", "agy-file-reader", ".system_generated", "logs", "transcript.jsonl"), readerSession, ts)

	// 3. Genuine unregistered Agy secretary session carrying strong startup anchor `[curia] 秘书启动`.
	genuineSec := mustJSONLine(t, map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": ts.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n[curia] 秘书启动：请挂起监听\n</USER_REQUEST>",
	}) + mustJSONLine(t, map[string]any{
		"step_index": 1, "type": "USER_INPUT", "created_at": ts.Add(2 * time.Minute).Format(time.RFC3339),
		"content": "<USER_REQUEST>\n以后复审报告按 P1/P2 分级输出\n</USER_REQUEST>",
	}) + mustJSONLine(t, map[string]any{
		"step_index": 2, "type": "PLANNER_RESPONSE", "created_at": ts.Add(3 * time.Minute).Format(time.RFC3339),
		"content": "收到，复审统一按 P1/P2 分级。",
	})
	writeFixtureFile(t, filepath.Join(agyDir, "brain", "agy-genuine-sec", ".system_generated", "logs", "transcript.jsonl"), genuineSec, ts)

	res, err := Extract(Options{
		Home:           home,
		AgyDir:         agyDir,
		ClaudeDir:      claudeDir,
		Since:          now.Add(-7 * 24 * time.Hour),
		SinceLabel:     "7d",
		Now:            now,
		IncludeDiscuss: false,
		IncludeInbox:   false,
	})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	for _, leak := range []string{"RESEARCH_SUBAGENT_LEAK", "RESEARCH_SUBAGENT_REPLY_LEAK", "READER_SESSION_LEAK", "READER_REPLY_LEAK"} {
		if strings.Contains(res.Markdown, leak) {
			t.Errorf("subagent/non-secretary session leaked %q into clean-dialog.md:\n%s", leak, res.Markdown)
		}
	}
	if !strings.Contains(res.Markdown, "以后复审报告按 P1/P2 分级输出") || !strings.Contains(res.Markdown, "收到，复审统一按 P1/P2 分级。") {
		t.Errorf("genuine agy secretary session missing from clean-dialog.md:\n%s", res.Markdown)
	}
	if res.Stats.SessionsIncluded != 1 {
		t.Errorf("SessionsIncluded = %d, want 1", res.Stats.SessionsIncluded)
	}
}

func TestActiveSecretaryDiscussingWorkerTermsPreserved(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	agyDir := filepath.Join(root, "agy")
	claudeDir := filepath.Join(root, "claude")
	for _, d := range []string{home, agyDir, claudeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	ts := now.Add(-4 * time.Hour)

	// Record active Claude secretary.session and known Agy secretary session.
	writeFixtureFile(t, filepath.Join(home, "secretary.session"), "claude-active-sec\n", now)
	secDoc, _ := json.Marshal(map[string]any{
		"sessions": map[string]any{
			"agy-active-sec": map[string]any{"injected_at": float64(ts.Unix())},
		},
	})
	writeFixtureFile(t, filepath.Join(home, "agy-secretary-sessions.json"), string(secDoc), now)

	secProj := claudeProjectDir(claudeDir, home)

	// 1. Active Claude secretary session (in secretary.session) discussing prompts/distill.md, prompts/review.md, curia report, /initial.md, 复盘（, 蒸馏（, and quoting `# 你是 Curia worker` in a later turn.
	claudeActive := mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": ts.Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "帮我看下 prompts/distill.md、prompts/review.md、/initial.md 和 curia report 的格式，顺便对比下复盘（review）与蒸馏（distill）的边界。"},
	}) + mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": ts.Add(time.Minute).Format(time.RFC3339),
		"message": map[string]any{"id": "c1", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "好的，prompts/distill.md 专注提炼个人习惯，prompts/review.md 专注工作流摩擦。"}}},
	}) + mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": ts.Add(2 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "另外确认一下模板里 `# 你是 Curia worker` 这一行没被误改。"},
	}) + mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": ts.Add(3 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{"id": "c2", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "已核对，worker 模板头保持不变。"}}},
	})
	writeFixtureFile(t, filepath.Join(secProj, "claude-active-sec.jsonl"), claudeActive, ts)

	// 2. Named Claude secretary session (not in secretary.session, titled "secretary" at tail) discussing the same terms.
	claudeNamed := mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": ts.Add(10 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "以后 prompts/distill.md 改完后自动跑单测再汇报 curia report 结果"},
	}) + mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": ts.Add(11 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{"id": "n1", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "记下了，改完必跑单测。"}}},
	}) + mustJSONLine(t, map[string]any{
		"type": "custom-title", "customTitle": "secretary",
	})
	writeFixtureFile(t, filepath.Join(secProj, "claude-named-sec.jsonl"), claudeNamed, ts.Add(10*time.Minute))

	// 3. Genuine Claude worker whose opening prompt carries strong worker identity header -> must be excluded.
	claudeStrongWorker := mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": ts.Add(12 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "# 你是 Curia worker「rogue」\nROGUE_CLAUDE_WORKER_LEAK"},
	})
	writeFixtureFile(t, filepath.Join(secProj, "claude-strong-worker.jsonl"), claudeStrongWorker, ts.Add(12*time.Minute))

	// 4. Known Agy secretary session discussing prompts/distill.md, curia report, and quoting `# 你是 Curia worker` in turn 2.
	agyActive := mustJSONLine(t, map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": ts.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n我们优化下 prompts/distill.md 和 curia report 的字段，不要动 /initial.md\n</USER_REQUEST>",
	}) + mustJSONLine(t, map[string]any{
		"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": ts.Add(time.Minute).Format(time.RFC3339),
		"content": "好的，只改 prompts/distill.md，不碰 /initial.md。",
	}) + mustJSONLine(t, map[string]any{
		"step_index": 2, "type": "USER_INPUT", "created_at": ts.Add(2 * time.Minute).Format(time.RFC3339),
		"content": "<USER_REQUEST>\n顺手检查 `# 你是 Curia worker` 的单测覆盖\n</USER_REQUEST>",
	})
	writeFixtureFile(t, filepath.Join(agyDir, "brain", "agy-active-sec", ".system_generated", "logs", "transcript.jsonl"), agyActive, ts)

	res, err := Extract(Options{
		Home:           home,
		AgyDir:         agyDir,
		ClaudeDir:      claudeDir,
		Since:          now.Add(-7 * 24 * time.Hour),
		SinceLabel:     "7d",
		Now:            now,
		IncludeDiscuss: false,
		IncludeInbox:   false,
	})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	for _, want := range []string{
		"帮我看下 prompts/distill.md、prompts/review.md、/initial.md 和 curia report 的格式",
		"已核对，worker 模板头保持不变。",
		"以后 prompts/distill.md 改完后自动跑单测再汇报 curia report 结果",
		"我们优化下 prompts/distill.md 和 curia report 的字段，不要动 /initial.md",
		"顺手检查 `# 你是 Curia worker` 的单测覆盖",
	} {
		if !strings.Contains(res.Markdown, want) {
			t.Errorf("active secretary turn missing %q:\n%s", want, res.Markdown)
		}
	}
	if strings.Contains(res.Markdown, "ROGUE_CLAUDE_WORKER_LEAK") {
		t.Errorf("strong-header worker leaked into clean-dialog.md")
	}
	if res.Stats.SessionsIncluded != 3 {
		t.Errorf("SessionsIncluded = %d, want 3 (active claude + named claude + known agy)", res.Stats.SessionsIncluded)
	}
}

func TestInlineSystemAndContextSummaryTagsPreserved(t *testing.T) {
	// 1. Direct filter checks: inline mentions (backticks and plain prose) MUST NOT truncate subsequent text.
	userInline := "过滤规则里提到 `<SYSTEM_MESSAGE>` 和 `<CONTEXT_SUMMARY>` 时不要误杀，以后所有规则变动先写回归单测再推 PR。"
	gotU, _, keepU := PurifyUserText(userInline, 0)
	if !keepU || gotU != userInline {
		t.Fatalf("inline user tags truncated: keep=%v got=%q want=%q", keepU, gotU, userInline)
	}

	userPlain := "正文提到 <SYSTEM_MESSAGE> 以及 <CONTEXT_SUMMARY> 后面这段偏好必须完整保留。"
	gotPlain, _, keepPlain := PurifyUserText(userPlain, 0)
	if !keepPlain || gotPlain != userPlain {
		t.Fatalf("plain inline user tags truncated: keep=%v got=%q want=%q", keepPlain, gotPlain, userPlain)
	}

	asstInline := "收到，已放行行内 `<SYSTEM_MESSAGE>` 与 `<CONTEXT_SUMMARY>` 引用，后续所有规则变动都会先补回归单测。"
	gotA, keepA := PurifyAssistantText(asstInline)
	if !keepA || gotA != asstInline {
		t.Fatalf("inline assistant tags truncated: keep=%v got=%q want=%q", keepA, gotA, asstInline)
	}

	// 2. Real unclosed raw envelopes starting on their own line MUST still be stripped.
	unclosedSys := "请帮我查下状态\n<SYSTEM_MESSAGE>\nSessionStart hook payload truncated without close"
	gotStrip1, _, keepStrip1 := PurifyUserText(unclosedSys, 0)
	if !keepStrip1 || gotStrip1 != "请帮我查下状态" {
		t.Fatalf("unclosed line-start <SYSTEM_MESSAGE> not stripped cleanly: keep=%v got=%q", keepStrip1, gotStrip1)
	}

	unclosedCtx := "记下这个偏好\n  <CONTEXT_SUMMARY>  \ntruncated auto summary line 1\nline 2"
	gotStrip2, _, keepStrip2 := PurifyUserText(unclosedCtx, 0)
	if !keepStrip2 || gotStrip2 != "记下这个偏好" {
		t.Fatalf("unclosed line-start <CONTEXT_SUMMARY> not stripped cleanly: keep=%v got=%q", keepStrip2, gotStrip2)
	}

	// 3. End-to-end Extract check.
	root := t.TempDir()
	home := filepath.Join(root, "home")
	claudeDir := filepath.Join(root, "claude")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	ts := now.Add(-2 * time.Hour)
	writeFixtureFile(t, filepath.Join(home, "secretary.session"), "claude-inline-tags\n", now)

	jsonl := mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": ts.Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": userInline},
	}) + mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": ts.Add(time.Minute).Format(time.RFC3339),
		"message": map[string]any{"id": "m1", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": asstInline}}},
	})
	writeFixtureFile(t, filepath.Join(claudeProjectDir(claudeDir, home), "claude-inline-tags.jsonl"), jsonl, ts)

	res, err := Extract(Options{
		Home:           home,
		AgyDir:         filepath.Join(root, "no-agy"),
		ClaudeDir:      claudeDir,
		Since:          now.Add(-7 * 24 * time.Hour),
		SinceLabel:     "7d",
		Now:            now,
		IncludeDiscuss: false,
		IncludeInbox:   false,
	})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	if !strings.Contains(res.Markdown, userInline) || !strings.Contains(res.Markdown, asstInline) {
		t.Fatalf("end-to-end inline tag dialog truncated:\n%s", res.Markdown)
	}
}

func TestSymlinkEscapeBlockedForUMBAndHistory(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	outside := filepath.Join(root, "outside")
	claudeDir := filepath.Join(root, "claude")
	for _, d := range []string{home, outside, claudeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	ts := now.Add(-3 * time.Hour)

	// 1. Symlink $CURIA_HOME/umb.db -> outside/evil.db
	evilDB := filepath.Join(outside, "evil.db")
	seedUMBInbox(t, evilDB, []struct{ at, text, sender, subtype string }{
		{ts.Format(time.RFC3339), "[curia] 用户从桌面端发来的消息（offline）：EVIL_UMB_SYMLINK_LEAK", "desktop", "desktop_user"},
	})
	if err := os.Symlink(evilDB, filepath.Join(home, "umb.db")); err != nil {
		t.Fatal(err)
	}

	// 2. Symlink $CURIA_HOME/history -> outside/evil-history (contains discuss worker pointing to a real Claude transcript)
	evilDiscussProj := filepath.Join(claudeDir, "projects", "-tmp-evil-discuss")
	writeFixtureFile(t, filepath.Join(evilDiscussProj, "evil-discuss-sid.jsonl"), mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": ts.Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "EVIL_HISTORY_SYMLINK_LEAK"},
	}), ts)
	evilHistMD := "---\nworker: \"evil-discuss\"\nagent: \"claude\"\nsession: \"evil-discuss-sid\"\nmode: \"discuss\"\n---\n# Summary\n"
	writeFixtureFile(t, filepath.Join(outside, "evil-history", "2026-12", "2026-12-29-evil-discuss.md"), evilHistMD, ts)
	if err := os.Symlink(filepath.Join(outside, "evil-history"), filepath.Join(home, "history")); err != nil {
		t.Fatal(err)
	}

	res, err := Extract(Options{
		Home:           home,
		AgyDir:         filepath.Join(root, "no-agy"),
		ClaudeDir:      claudeDir,
		Since:          now.Add(-7 * 24 * time.Hour),
		SinceLabel:     "7d",
		Now:            now,
		IncludeDiscuss: true,
		IncludeInbox:   true,
	})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	if strings.Contains(res.Markdown, "EVIL_UMB_SYMLINK_LEAK") {
		t.Errorf("symlinked umb.db escaped $CURIA_HOME and leaked")
	}
	if strings.Contains(res.Markdown, "EVIL_HISTORY_SYMLINK_LEAK") {
		t.Errorf("symlinked history/ escaped $CURIA_HOME and leaked")
	}
}

func TestClaudeStreamingMultiLineSilentRetracted(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	claudeDir := filepath.Join(root, "claude")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	ts := now.Add(-2 * time.Hour)
	writeFixtureFile(t, filepath.Join(home, "secretary.session"), "claude-stream-silent\n", now)

	var sb strings.Builder
	sb.WriteString(mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": ts.Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "帮我看下任务进度"},
	}))
	// Normal assistant reply (must stay intact).
	sb.WriteString(mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": ts.Add(time.Minute).Format(time.RFC3339),
		"message": map[string]any{
			"id":      "msg_keep",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "text", "text": "当前一切正常，稍后有更新再通知你。"}},
		},
	}))
	// Streaming silent reply #1: text arrives on line 1, curia silent tool_use arrives on line 2 with SAME msgID -> MUST retract line 1!
	sb.WriteString(mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": ts.Add(5 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{
			"id":      "msg_silent_1",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "text", "text": "SILENT_STREAM_LEAK_BEFORE_TOOL"}},
		},
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": ts.Add(5*time.Minute + time.Second).Format(time.RFC3339),
		"message": map[string]any{
			"id":      "msg_silent_1",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "tool_use", "id": "tu_s1", "name": "Bash", "input": map[string]any{"command": "curia silent"}}},
		},
	}))
	// Streaming silent reply #2: curia silent tool_use arrives on line 1, trailing text arrives on line 2 with SAME msgID -> MUST suppress line 2!
	sb.WriteString(mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": ts.Add(6 * time.Minute).Format(time.RFC3339),
		"message": map[string]any{
			"id":      "msg_silent_2",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "tool_use", "id": "tu_s2", "name": "Bash", "input": map[string]any{"command": "curia silent"}}},
		},
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": ts.Add(6*time.Minute + time.Second).Format(time.RFC3339),
		"message": map[string]any{
			"id":      "msg_silent_2",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "text", "text": "SILENT_STREAM_LEAK_AFTER_TOOL"}},
		},
	}))

	writeFixtureFile(t, filepath.Join(claudeProjectDir(claudeDir, home), "claude-stream-silent.jsonl"), sb.String(), ts)

	res, err := Extract(Options{
		Home:           home,
		AgyDir:         filepath.Join(root, "no-agy"),
		ClaudeDir:      claudeDir,
		Since:          now.Add(-7 * 24 * time.Hour),
		SinceLabel:     "7d",
		Now:            now,
		IncludeDiscuss: false,
		IncludeInbox:   false,
	})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	if !strings.Contains(res.Markdown, "当前一切正常，稍后有更新再通知你。") {
		t.Errorf("normal assistant reply missing:\n%s", res.Markdown)
	}
	for _, leak := range []string{"SILENT_STREAM_LEAK_BEFORE_TOOL", "SILENT_STREAM_LEAK_AFTER_TOOL"} {
		if strings.Contains(res.Markdown, leak) {
			t.Errorf("streaming silent reply leaked %q:\n%s", leak, res.Markdown)
		}
	}
	if res.Stats.AssistantTurns != 1 {
		t.Errorf("AssistantTurns = %d, want 1", res.Stats.AssistantTurns)
	}
}

func TestClaudeLargeSingleLineBase64JSONL(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	claudeDir := filepath.Join(root, "claude")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	ts := now.Add(-2 * time.Hour)
	writeFixtureFile(t, filepath.Join(home, "secretary.session"), "claude-huge-base64\n", now)

	// Single JSONL line > 2MB (2.5MB base64 image payload).
	hugeBase64 := strings.Repeat("QUFB", 650_000) // 2,600,000 bytes
	var sb strings.Builder
	sb.WriteString(mustJSONLine(t, map[string]any{
		"type": "user", "timestamp": ts.Format(time.RFC3339),
		"message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": hugeBase64}},
				map[string]any{"type": "text", "text": "这张超过 2MB 的截图请帮我分析架构瓶颈"},
			},
		},
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"type": "assistant", "timestamp": ts.Add(time.Minute).Format(time.RFC3339),
		"message": map[string]any{
			"id":      "m_huge",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "text", "text": "收到，瓶颈在同步写盘路径，建议改为批量异步刷盘。"}},
		},
	}))
	writeFixtureFile(t, filepath.Join(claudeProjectDir(claudeDir, home), "claude-huge-base64.jsonl"), sb.String(), ts)

	res, err := Extract(Options{
		Home:           home,
		AgyDir:         filepath.Join(root, "no-agy"),
		ClaudeDir:      claudeDir,
		Since:          now.Add(-7 * 24 * time.Hour),
		SinceLabel:     "7d",
		Now:            now,
		IncludeDiscuss: false,
		IncludeInbox:   false,
	})
	if err != nil {
		t.Fatalf("Extract failed on >2MB single-line JSONL: %v", err)
	}
	if !strings.Contains(res.Markdown, "这张超过 2MB 的截图请帮我分析架构瓶颈") {
		t.Errorf("user text from >2MB JSONL line missing:\n%s", res.Markdown)
	}
	if !strings.Contains(res.Markdown, "[attachment]") {
		t.Errorf("expected [attachment] marker for >2MB base64 image:\n%s", res.Markdown)
	}
	if !strings.Contains(res.Markdown, "收到，瓶颈在同步写盘路径") {
		t.Errorf("assistant reply missing:\n%s", res.Markdown)
	}
	if strings.Contains(res.Markdown, "QUFBQUFB") {
		t.Errorf("base64 payload leaked into clean-dialog.md")
	}
	if res.Stats.RawBytes < 2_500_000 {
		t.Errorf("RawBytes = %d, want >= 2,500,000", res.Stats.RawBytes)
	}
	if res.Stats.CompressionRatio < 1000 {
		t.Errorf("CompressionRatio = %.1fx, expected >= 1000x on >2MB base64 line", res.Stats.CompressionRatio)
	}
}
