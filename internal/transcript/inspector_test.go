package transcript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseInspectorGoal(t *testing.T) {
	t.Run("strips_preamble_and_heading_and_bounds_summary", func(t *testing.T) {
		longBody := strings.Repeat("检查并补齐远端和本地步骤提取。", 40)
		raw := "秘书派给你的任务（用户原话）：\n\n# 任务：Curia PR #32 — 工作区概览优化\n\n" + longBody + "\n"
		g := ParseInspectorGoal(raw, "initial.md")
		if g == nil {
			t.Fatalf("expected non-nil goal")
		}
		if g.Title != "Curia PR #32 — 工作区概览优化" {
			t.Fatalf("unexpected title: %q", g.Title)
		}
		if g.Source != "initial.md" {
			t.Fatalf("unexpected source: %q", g.Source)
		}
		if rs := []rune(g.Summary); len(rs) > MaxInspectorGoalSummaryRunes {
			t.Fatalf("summary exceeded %d runes: got %d", MaxInspectorGoalSummaryRunes, len(rs))
		}
		if !strings.HasSuffix(g.Summary, "…") {
			t.Fatalf("expected truncated summary to end with ellipsis, got %q", g.Summary)
		}
	})

	t.Run("strips_discuss_wrapper_and_avoids_single_line_duplication", func(t *testing.T) {
		raw := "用户想跟你讨论，秘书转来的原话：\n\n对齐下阶段架构方案\n\n这是讨论模式：用户现在就在看你这个窗口，直接跟用户对话。\n"
		g := ParseInspectorGoal(raw, "initial.md")
		if g == nil {
			t.Fatalf("expected non-nil goal")
		}
		if g.Title != "对齐下阶段架构方案" {
			t.Fatalf("unexpected title: %q", g.Title)
		}
		if g.Summary != "" {
			t.Fatalf("expected empty summary when identical to title, got %q", g.Summary)
		}
	})

	t.Run("rejects_symlink_in_ReadInspectorGoalFile", func(t *testing.T) {
		dir := t.TempDir()
		realFile := filepath.Join(dir, "real.md")
		if err := os.WriteFile(realFile, []byte("# Secret\nbody\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "initial.md")
		if err := os.Symlink(realFile, link); err != nil {
			t.Skip("symlink unsupported")
		}
		if g := ReadInspectorGoalFile(link, "initial.md"); g != nil {
			t.Fatalf("expected nil goal for symlink, got %+v", g)
		}
	})
}

func TestParseReportTimeline(t *testing.T) {
	logText := strings.Join([]string{
		"=== 2026-12-30T10:00:00Z task",
		"Full initial task brief that should not clutter timeline.",
		"=== 2026-12-30T10:05:00Z worker→secretary",
		"TYPE: PROGRESS",
		"DID: 完成后端 inspector 字段设计",
		"NEXT: 实现前端组件",
		"=== 2026-12-30T10:15:00Z worker→secretary",
		"TYPE: WAITING",
		"WAITING_FOR: 等待 CI 4/4 通过",
		"=== 2026-12-30T10:20:00Z worker→secretary",
		"TYPE: NEED_DECISION",
		"QUESTION: 是否合并旧缓存文件？",
		"=== 2026-12-30T10:30:00Z worker→secretary",
		"TYPE: DONE",
		"DID: 补齐测试并通过全量检查",
		"RESULT: PR #32 已开启且 4/4 CI 全绿",
		"DECISIONS: 无",
	}, "\n")

	entries := ParseReportTimelineText(logText, 15)
	if len(entries) != 4 {
		t.Fatalf("expected 4 timeline entries (skipping raw task dump), got %d: %+v", len(entries), entries)
	}
	// Newest first
	if entries[0].Type != "DONE" || !strings.Contains(entries[0].Summary, "PR #32") {
		t.Fatalf("unexpected newest entry: %+v", entries[0])
	}
	if entries[1].Type != "NEED_DECISION" || !strings.Contains(entries[1].Summary, "旧缓存文件") {
		t.Fatalf("unexpected second entry: %+v", entries[1])
	}
	if entries[2].Type != "WAITING" || !strings.Contains(entries[2].Summary, "CI") {
		t.Fatalf("unexpected third entry: %+v", entries[2])
	}
	if entries[3].Type != "PROGRESS" || !strings.Contains(entries[3].Summary, "inspector") {
		t.Fatalf("unexpected oldest entry: %+v", entries[3])
	}

	// Limit truncation keeps only the most recent N entries
	limited := ParseReportTimelineText(logText, 2)
	if len(limited) != 2 || limited[0].Type != "DONE" || limited[1].Type != "NEED_DECISION" {
		t.Fatalf("expected top-2 newest entries, got %+v", limited)
	}
}

func TestExtractAgyLiveStepsFromFileAndScreen(t *testing.T) {
	dir := t.TempDir()
	sid := "conv-agy-steps-1"
	logDir := filepath.Join(dir, "brain", sid, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	jsonlPath := filepath.Join(logDir, "transcript.jsonl")
	lines := []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-30T06:00:00Z","content":"Do task"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-30T06:00:02Z","tool_calls":[{"name":"default_api:update_steps","args":{"steps":"[{\"status\":\"done\",\"title\":\"Inspect repo\"},{\"status\":\"in_progress\",\"title\":\"Implement backend\"},{\"status\":\"pending\",\"title\":\"Run tests\"}]"}}]}`,
	}
	if err := os.WriteFile(jsonlPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	steps, _ := ExtractAgyLiveStepsBySessionID(dir, sid)
	if len(steps) != 3 {
		t.Fatalf("expected 3 agy steps, got %d: %+v", len(steps), steps)
	}
	if steps[0].Status != "done" || steps[0].Title != "Inspect repo" ||
		steps[1].Status != "in_progress" || steps[1].Title != "Implement backend" ||
		steps[2].Status != "pending" || steps[2].Title != "Run tests" {
		t.Fatalf("unexpected parsed agy steps: %+v", steps)
	}

	screen := strings.Join([]string{
		"● Updated steps",
		"  ⎿  ✓ Fix inspector goal parser",
		"     ● Sync remote agy steps",
		"     ✕ Old flaky case",
		"     ○ Push PR",
		"     ⋮ 2 more",
		"────────────────────────────────────────",
		">",
	}, "\n")
	screenSteps := ExtractAgyStepsFromScreen(screen)
	if len(screenSteps) != 4 {
		t.Fatalf("expected 4 screen fallback steps, got %d: %+v", len(screenSteps), screenSteps)
	}
	if screenSteps[0].Status != "done" || screenSteps[1].Status != "in_progress" ||
		screenSteps[2].Status != "failed" || screenSteps[3].Status != "pending" {
		t.Fatalf("unexpected screen steps: %+v", screenSteps)
	}
}
