package transcript

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustJSONLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func appendFile(t *testing.T, p, s string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func TestAgyConsecutiveDesktopMessagesWithScreenshotsAndSyncWatch(t *testing.T) {
	dir := t.TempDir()
	tp := filepath.Join(dir, "transcript.jsonl")
	st := NewStreamer(StreamerOptions{StateDir: dir, AgyDir: dir})

	// 1. First desktop message (caption + screenshot 1) arrives via background `curia watch` SYSTEM_MESSAGE.
	l1 := mustJSONLine(t, map[string]any{
		"step_index": 10,
		"type":       "SYSTEM_MESSAGE",
		"created_at": "2026-12-29T10:00:00Z",
		"content": "<SYSTEM_MESSAGE>Task id \"t-1\" finished with result:\nCommand exited with code 0.\n\nCommand output:\n" +
			"[curia] 用户从桌面端发来的消息（另有 1 条未读；处理完这条后重挂监听，它会接着给）：\n" +
			"第一张报错截图\n\n[Attachments]\n- /home/dev/.curia/attachments/shot-1.png\n\n" +
			"Log: file:///tmp/task-1.log</SYSTEM_MESSAGE>",
	})
	// 2. Secretary immediately re-arms `curia watch`, which returns SYNCHRONOUSLY with message #2
	//    (pure screenshot #2) inside a GENERIC tool result (no SYSTEM_MESSAGE!).
	l2 := mustJSONLine(t, map[string]any{
		"step_index": 11,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T10:00:01Z",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-watch-1",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "/home/dev/.curia-remote/bin/curia watch"},
			},
		},
	})
	l3 := mustJSONLine(t, map[string]any{
		"step_index":   12,
		"type":         "GENERIC",
		"status":       "DONE",
		"tool_call_id": "tc-watch-1",
		"created_at":   "2026-12-29T10:00:02Z",
		"content": "Command exited with code 0.\n\nCommand output:\n" +
			"[curia] 用户从桌面端发来的消息：\n" +
			"[Attachments]\n- /home/dev/.curia/attachments/shot-2.png\n",
	})
	// 3. Secretary replies covering both messages.
	l4 := mustJSONLine(t, map[string]any{
		"step_index": 13,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T10:00:05Z",
		"content":    "两条截图都已收到，正在排查。",
	})

	appendFile(t, tp, l1+l2+l3+l4)

	res, err := st.ReadTurns("agy", tp, ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns: %v", err)
	}

	var userTurns []Turn
	var asstTexts []string
	for _, turn := range res.Turns {
		switch turn.Role {
		case "user":
			userTurns = append(userTurns, turn)
		case "assistant":
			for _, b := range turn.Blocks {
				if strings.TrimSpace(b.RawMarkdown) != "" {
					asstTexts = append(asstTexts, b.RawMarkdown)
				}
			}
		}
	}
	if len(userTurns) != 2 {
		t.Fatalf("expected 2 distinct user turns (M1 via SYSTEM_MESSAGE + M2 via sync GENERIC curia watch), got %d: %#v", len(userTurns), res.Turns)
	}
	if userTurns[0].TurnID == userTurns[1].TurnID {
		t.Fatalf("expected unique turn IDs for consecutive messages, both got %q", userTurns[0].TurnID)
	}
	joined0 := joinTurnMarkdown(userTurns[0])
	joined1 := joinTurnMarkdown(userTurns[1])
	if !strings.Contains(joined0, "第一张报错截图") || !strings.Contains(joined0, "shot-1.png") {
		t.Fatalf("turn 0 mismatch: %q", joined0)
	}
	if !strings.Contains(joined1, "shot-2.png") || strings.Contains(joined1, "shot-1.png") {
		t.Fatalf("turn 1 mismatch: %q", joined1)
	}
	if len(asstTexts) == 0 || !strings.Contains(asstTexts[len(asstTexts)-1], "两条截图都已收到") {
		t.Fatalf("expected assistant reply preserved after both user turns, got %#v", asstTexts)
	}

	// 4. Coalesced FormatEventBatch delivering 2 desktop messages + a trailing [curia 通知] in ONE SYSTEM_MESSAGE,
	//    tested via incremental SinceOffset delta fetch.
	prevOffset := res.Offset
	l5 := mustJSONLine(t, map[string]any{
		"step_index": 20,
		"type":       "SYSTEM_MESSAGE",
		"created_at": "2026-12-29T10:01:00Z",
		"content": "<SYSTEM_MESSAGE>[curia] 用户从桌面端发来的消息：\n批量消息A\n\n[Attachments]\n- /tmp/a.png\n\n" +
			"[curia] User message from desktop:\nBatch message B\n\n[Attachments]\n- /tmp/b.png\n\n" +
			"[curia 通知] worker w1 reported DONE</SYSTEM_MESSAGE>",
	})
	// 5. Non-watch GENERIC tool output (read_file) containing literal desktop prefix MUST NOT become a user turn.
	l6 := mustJSONLine(t, map[string]any{
		"step_index": 21,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T10:01:01Z",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-read-1",
				"name": "read_file",
				"args": map[string]any{"Path": "/repo/test.txt"},
			},
		},
	})
	l7 := mustJSONLine(t, map[string]any{
		"step_index":   22,
		"type":         "GENERIC",
		"status":       "DONE",
		"tool_call_id": "tc-read-1",
		"created_at":   "2026-12-29T10:01:02Z",
		"content":      "[curia] 用户从桌面端发来的消息：\n这是源代码里的测试字符串",
	})
	appendFile(t, tp, l5+l6+l7)

	delta, err := st.ReadTurns("agy", tp, ReadTurnsOptions{SinceOffset: &prevOffset})
	if err != nil {
		t.Fatalf("incremental ReadTurns: %v", err)
	}
	var deltaUsers []Turn
	for _, turn := range delta.Turns {
		if turn.Role == "user" {
			deltaUsers = append(deltaUsers, turn)
		}
	}
	if len(deltaUsers) != 2 {
		t.Fatalf("expected 2 split user turns from coalesced batch (and 0 from read_file), got %d: %#v", len(deltaUsers), deltaUsers)
	}
	bodyA := joinTurnMarkdown(deltaUsers[0])
	bodyB := joinTurnMarkdown(deltaUsers[1])
	if !strings.Contains(bodyA, "批量消息A") || !strings.Contains(bodyA, "/tmp/a.png") || strings.Contains(bodyA, "Batch message B") {
		t.Fatalf("coalesced message A malformed: %q", bodyA)
	}
	if !strings.Contains(bodyB, "Batch message B") || !strings.Contains(bodyB, "/tmp/b.png") || strings.Contains(bodyB, "[curia 通知]") {
		t.Fatalf("coalesced message B malformed or leaked notice: %q", bodyB)
	}
}

func TestAgySilentBackgroundTurnsHiddenWhileUserRepliesPreserved(t *testing.T) {
	dir := t.TempDir()
	tp := filepath.Join(dir, "transcript.jsonl")
	st := NewStreamer(StreamerOptions{StateDir: dir, AgyDir: dir})

	// 1. Normal user prompt + assistant reply -> MUST be preserved.
	var sb strings.Builder
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 1,
		"type":       "USER_INPUT",
		"created_at": "2026-12-29T11:00:00Z",
		"content":    "<USER_REQUEST>帮我确认发布状态</USER_REQUEST>",
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 2,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T11:00:02Z",
		"content":    "发布已全部完成，状态正常。",
	}))

	// 2. Background worker dispatch round that emits brief parenthetical text AND calls `curia silent` -> MUST be hidden.
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 3,
		"type":       "SYSTEM_MESSAGE",
		"created_at": "2026-12-29T11:01:00Z",
		"content":    "<SYSTEM_MESSAGE>worker 的汇报「w-build」\nTYPE: PROGRESS\nDID: compiling</SYSTEM_MESSAGE>",
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 4,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T11:01:02Z",
		"content":    "（已后台派单，静默结束）",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-silent-1",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "/home/dev/.curia-remote/bin/curia silent"},
			},
		},
	}))
	// PostInvocation hook continuation (watch_heal) with trailing parenthetical text -> ALSO hidden.
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 5,
		"type":       "SYSTEM_MESSAGE",
		"created_at": "2026-12-29T11:01:03Z",
		"content":    "<SYSTEM_MESSAGE>The following system message was injected by a PostInvocation hook:\nBefore ending silently, arm curia watch.</SYSTEM_MESSAGE>",
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 6,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T11:01:04Z",
		"content":    "（静默）",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-watch-heal",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "curia watch"},
			},
		},
	}))

	// 3. Subsequent background notification WITHOUT `curia silent` (secretary intentionally reports to user) -> MUST be shown.
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 7,
		"type":       "SYSTEM_MESSAGE",
		"created_at": "2026-12-29T11:02:00Z",
		"content":    "<SYSTEM_MESSAGE>worker 的汇报「w-build」\nTYPE: DONE\nRESULT: PR #42 ready</SYSTEM_MESSAGE>",
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 8,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T11:02:02Z",
		"content":    "构建任务 w-build 已完成，PR #42 可以合并了。",
	}))

	appendFile(t, tp, sb.String())

	res, err := st.ReadTurns("agy", tp, ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns: %v", err)
	}
	var visibleAssts []string
	for _, turn := range res.Turns {
		if turn.Role == "assistant" && !turn.Silent {
			visibleAssts = append(visibleAssts, joinTurnMarkdown(turn))
		}
	}
	if len(visibleAssts) != 2 {
		t.Fatalf("expected exactly 2 visible assistant turns (normal user reply + non-silent bg report), got %d: %#v", len(visibleAssts), visibleAssts)
	}
	if !strings.Contains(visibleAssts[0], "发布已全部完成") {
		t.Fatalf("missing user reply: %q", visibleAssts[0])
	}
	if !strings.Contains(visibleAssts[1], "PR #42 可以合并了") {
		t.Fatalf("missing non-silent background report: %q", visibleAssts[1])
	}
	for _, txt := range visibleAssts {
		if strings.Contains(txt, "静默") {
			t.Fatalf("silent parenthetical text leaked into visible assistant turns: %q", txt)
		}
	}

	// 4. Incremental retroactive silent marking: Step A emits text (streamed to UI),
	//    then Step B in the same background round calls `curia silent` -> delta marks Step A `Silent: true`!
	offBefore := res.Offset
	appendFile(t, tp, mustJSONLine(t, map[string]any{
		"step_index": 9,
		"type":       "SYSTEM_MESSAGE",
		"created_at": "2026-12-29T11:03:00Z",
		"content":    "<SYSTEM_MESSAGE>worker 的汇报「w-lint」\nTYPE: PROGRESS\nDID: linting</SYSTEM_MESSAGE>",
	})+mustJSONLine(t, map[string]any{
		"step_index": 10,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T11:03:01Z",
		"content":    "（先记一笔后台进度）",
	}))
	midRes, err := st.ReadTurns("agy", tp, ReadTurnsOptions{SinceOffset: &offBefore})
	if err != nil {
		t.Fatalf("mid ReadTurns: %v", err)
	}
	if len(midRes.Turns) != 1 || midRes.Turns[0].Silent {
		t.Fatalf("expected 1 non-silent turn before curia silent step, got %#v", midRes.Turns)
	}
	promotedID := midRes.Turns[0].TurnID
	offMid := midRes.Offset

	appendFile(t, tp, mustJSONLine(t, map[string]any{
		"step_index": 11,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T11:03:02Z",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-silent-2",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "curia silent"},
			},
		},
	}))
	finalDelta, err := st.ReadTurns("agy", tp, ReadTurnsOptions{SinceOffset: &offMid})
	if err != nil {
		t.Fatalf("finalDelta ReadTurns: %v", err)
	}
	foundRetroSilent := false
	for _, turn := range finalDelta.Turns {
		if turn.TurnID == promotedID && turn.Silent {
			foundRetroSilent = true
		}
	}
	if !foundRetroSilent {
		t.Fatalf("expected incremental delta to retroactively mark %q as Silent=true, got %#v", promotedID, finalDelta.Turns)
	}
}

func TestAgySyncWatchNewUMBEventResetsSilentAndNarrowsHookContinuation(t *testing.T) {
	dir := t.TempDir()
	tp := filepath.Join(dir, "transcript.jsonl")
	st := NewStreamer(StreamerOptions{StateDir: dir, AgyDir: dir})

	var sb strings.Builder
	// 1. Background PROGRESS event silenced via `curia silent`.
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 1,
		"type":       "SYSTEM_MESSAGE",
		"created_at": "2026-12-29T12:00:00Z",
		"content":    "<SYSTEM_MESSAGE>worker 的汇报「w-sync」\nTYPE: PROGRESS\nDID: building</SYSTEM_MESSAGE>",
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 2,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T12:00:01Z",
		"content":    "（后台进度静默）",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-silent-sync",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "/home/dev/.curia-remote/bin/curia silent"},
			},
			map[string]any{
				"id":   "tc-watch-dup",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "/home/dev/.curia-remote/bin/curia watch"},
			},
		},
	}))
	// 2. Duplicate watch output MUST NOT reset agyBgSilent.
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index":   3,
		"type":         "GENERIC",
		"status":       "DONE",
		"tool_call_id": "tc-watch-dup",
		"created_at":   "2026-12-29T12:00:02Z",
		"content":      "Command exited with code 0.\n\nCommand output:\nanother watch is already running\n",
	}))
	// 3. PostInvocation hook continuation keeps agyBgSilent armed while re-arming `curia watch`.
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 4,
		"type":       "SYSTEM_MESSAGE",
		"created_at": "2026-12-29T12:00:03Z",
		"content":    "<SYSTEM_MESSAGE>The following system message was injected by a PostInvocation hook:\nArm curia watch before ending.</SYSTEM_MESSAGE>",
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 5,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T12:00:04Z",
		"content":    "（hook 补挂静默）",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-watch-done",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "/home/dev/.curia-remote/bin/curia watch"},
			},
		},
	}))
	// 4. Synchronous `curia watch` returns a NEW worker DONE report (no SYSTEM_MESSAGE!).
	//    MUST reset state.agyBgSilent so the secretary's user-facing report is NOT swallowed!
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index":   6,
		"type":         "GENERIC",
		"status":       "DONE",
		"tool_call_id": "tc-watch-done",
		"created_at":   "2026-12-29T12:00:05Z",
		"content": "Command exited with code 0.\n\nCommand output:\n" +
			"[curia 通知] （通知）worker 的汇报「w-sync」：\nTYPE: DONE\nRESULT: PR #30 fixed and CI green\n",
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 7,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T12:00:06Z",
		"content":    "worker w-sync 已完成 PR #30 修复，CI 全部通过。",
	}))

	// 5. Another silent round followed by background-handoff GENERIC result (`Tool is running as a background task`)
	//    that contains a desktop prefix in task text MUST NOT double-extract or reset silent;
	//    then a non-PostInvocation hook (`SessionStart hook:`) MUST reset agyBgSilent!
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 8,
		"type":       "SYSTEM_MESSAGE",
		"created_at": "2026-12-29T12:01:00Z",
		"content":    "<SYSTEM_MESSAGE>worker 的汇报「w-bg」\nTYPE: PROGRESS\nDID: testing</SYSTEM_MESSAGE>",
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 9,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T12:01:01Z",
		"content":    "（静默2）",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-silent-2",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "curia silent"},
			},
			map[string]any{
				"id":   "tc-watch-bg",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "curia watch"},
			},
		},
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index":   10,
		"type":         "GENERIC",
		"status":       "RUNNING",
		"tool_call_id": "tc-watch-bg",
		"created_at":   "2026-12-29T12:01:02Z",
		"content":      "Tool is running as a background task with task id: conv/task-99\nTask logs are available at: file:///tmp/task-99.log",
	}))
	// Non-PostInvocation hook (SessionStart hook) MUST NOT keep agyBgSilent armed!
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 11,
		"type":       "SYSTEM_MESSAGE",
		"created_at": "2026-12-29T12:02:00Z",
		"content":    "<SYSTEM_MESSAGE>The following system message was injected by a SessionStart hook:\nSession restarted.</SYSTEM_MESSAGE>",
	}))
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index": 12,
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-29T12:02:01Z",
		"content":    "会话已重启，继续汇报当前进展。",
		"tool_calls": []any{
			map[string]any{
				"id":   "tc-watch-fwd",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "curia watch"},
			},
		},
	}))
	// 6. Sync `curia watch` returning a forwarded message MUST create a system turn (`[秘书转达] ...`).
	sb.WriteString(mustJSONLine(t, map[string]any{
		"step_index":   13,
		"type":         "GENERIC",
		"status":       "DONE",
		"tool_call_id": "tc-watch-fwd",
		"created_at":   "2026-12-29T12:02:02Z",
		"content":      "Command exited with code 0.\n\nCommand output:\n[curia] 秘书转来的消息：请优先合并热修复\n",
	}))

	appendFile(t, tp, sb.String())

	res, err := st.ReadTurns("agy", tp, ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns: %v", err)
	}

	var visibleAssts []string
	var sysTexts []string
	for _, turn := range res.Turns {
		switch turn.Role {
		case "assistant":
			if !turn.Silent {
				visibleAssts = append(visibleAssts, joinTurnMarkdown(turn))
			}
		case "system":
			sysTexts = append(sysTexts, joinTurnMarkdown(turn))
		}
	}
	if len(visibleAssts) != 2 {
		t.Fatalf("expected 2 visible assistant turns (post-sync-watch DONE report + post-SessionStart report), got %d: %#v", len(visibleAssts), visibleAssts)
	}
	if !strings.Contains(visibleAssts[0], "worker w-sync 已完成 PR #30 修复") {
		t.Fatalf("expected sync-watch DONE report to be visible, got %q", visibleAssts[0])
	}
	if !strings.Contains(visibleAssts[1], "会话已重启，继续汇报当前进展") {
		t.Fatalf("expected post-SessionStart hook turn to be visible, got %q", visibleAssts[1])
	}
	for _, txt := range visibleAssts {
		if strings.Contains(txt, "静默") {
			t.Fatalf("silenced text leaked into visible assistant turns: %q", txt)
		}
	}
	foundForwarded := false
	for _, stxt := range sysTexts {
		if strings.Contains(stxt, "[秘书转达] 请优先合并热修复") {
			foundForwarded = true
		}
	}
	if !foundForwarded {
		t.Fatalf("expected sync-watch forwarded message to create a system turn, got system turns: %#v", sysTexts)
	}
}

func joinTurnMarkdown(turn Turn) string {
	var parts []string
	for _, b := range turn.Blocks {
		if s := strings.TrimSpace(b.RawMarkdown); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}
