package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeProgressInbox(t *testing.T, home string, entries []map[string]any) {
	t.Helper()
	var lines []string
	for _, en := range entries {
		b, err := json.Marshal(en)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(b))
	}
	if err := os.WriteFile(filepath.Join(home, ProgressInbox), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTakeProgressDeduplicatesPerWorkerAndCapsLength(t *testing.T) {
	eng, home := newTestEngine(t, "zh")

	longEssay := "TYPE: PROGRESS\nDID: " + strings.Repeat("长文本分析细节", 50) + "\nNEXT: 继续收尾验证"
	writeProgressInbox(t, home, []map[string]any{
		{"at": "2026-12-29T10:01:00Z", "name": "alpha", "text": "TYPE: PROGRESS\nDID: step 1\nNEXT: step 2"},
		{"at": "2026-12-29T10:02:00Z", "name": "beta", "text": "TYPE: WAITING\nDID: waiting for CI\nNEXT: check run"},
		{"at": "2026-12-29T10:03:00Z", "name": "alpha", "text": "TYPE: PROGRESS\nDID: step 2\nNEXT: step 3"},
		{"at": "2026-12-29T10:04:00Z", "name": "alpha", "text": "TYPE: PROGRESS\nDID: step 3\nNEXT: step 4"},
		{"at": "2026-12-29T10:05:00Z", "name": "alpha", "text": longEssay},
	})

	lines := eng.takeProgress()
	if len(lines) != 2 {
		t.Fatalf("expected 2 collapsed lines (beta, alpha), got %d: %#v", len(lines), lines)
	}

	// Chronological order by latest arrival: beta (10:02) first, alpha (10:05) second.
	if !strings.HasPrefix(lines[0], "- [beta 10:02] （等待中）waiting for CI") {
		t.Fatalf("unexpected beta line: %q", lines[0])
	}
	if strings.Contains(lines[0], "已合并省略") {
		t.Fatalf("single progress entry should not have collapsed annotation: %q", lines[0])
	}

	// Alpha had 4 entries -> only latest kept, annotated with 3 omitted earlier entries.
	alphaLine := lines[1]
	if !strings.HasPrefix(alphaLine, "- [alpha 10:05] ") {
		t.Fatalf("expected latest alpha timestamp 10:05, got: %q", alphaLine)
	}
	if strings.Contains(alphaLine, "step 1") || strings.Contains(alphaLine, "step 2") || strings.Contains(alphaLine, "step 3") {
		t.Fatalf("earlier alpha progress leaked into collapsed line: %q", alphaLine)
	}
	if !strings.HasSuffix(alphaLine, " (已合并省略 3 条更早进度)") {
		t.Fatalf("missing collapsed suffix in alpha line: %q", alphaLine)
	}
	bodyPart := strings.TrimPrefix(alphaLine, "- [alpha 10:05] ")
	bodyPart = strings.TrimSuffix(bodyPart, " (已合并省略 3 条更早进度)")
	if n := len([]rune(bodyPart)); n > 240 {
		t.Fatalf("progress summary exceeded 240 runes: got %d (%q)", n, bodyPart)
	}
	if !strings.HasSuffix(bodyPart, "…") {
		t.Fatalf("expected truncated body to end with ellipsis, got %q", bodyPart)
	}
}

func TestTakeProgressEnglishPreInvocationHookIntegration(t *testing.T) {
	eng, home := newTestEngine(t, "en")
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CURIA_SECRETARY": "1"}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	eng.AgyUserTurnFn = func(data, st map[string]any) (bool, map[string]any) { return true, map[string]any{} }

	writeProgressInbox(t, home, []map[string]any{
		{"at": "2026-12-29T11:00:00Z", "name": "worker-x", "text": "TYPE: PROGRESS\nDID: old update 1"},
		{"at": "2026-12-29T11:01:00Z", "name": "worker-x", "text": "TYPE: PROGRESS\nDID: old update 2"},
		{"at": "2026-12-29T11:02:00Z", "name": "worker-x", "text": "TYPE: PROGRESS\nDID: latest update 3\nNEXT: run tests"},
	})

	_, out := invokeJSON(t, eng, "agy-secretary-prompt", "", map[string]any{
		"conversationId":     "conv-p1",
		"rootConversationId": "conv-p1",
		"invocationNum":      0,
		"initialNumSteps":    4,
		"lastUserInput":      "status?",
	})
	rawOut, _ := json.Marshal(out)
	joined := string(rawOut)
	if !strings.Contains(joined, "latest update 3") {
		t.Fatalf("expected latest update 3 in PreInvocation injectSteps, got: %s", joined)
	}
	if strings.Contains(joined, "old update 1") || strings.Contains(joined, "old update 2") {
		t.Fatalf("expected earlier progress updates to be collapsed out, got: %s", joined)
	}
	if !strings.Contains(joined, "(2 earlier progress updates collapsed)") {
		t.Fatalf("expected English collapse annotation, got: %s", joined)
	}
}

func TestStartupBriefingNotesTruncationDefaultAndOverride(t *testing.T) {
	eng, home := newTestEngine(t, "zh")
	notesPath := filepath.Join(home, "secretary-notes.md")
	longNotes := strings.Repeat("这是备忘录正文的一行内容。\n", 120) // > 1500 runes
	if err := os.WriteFile(notesPath, []byte(longNotes), 0o644); err != nil {
		t.Fatal(err)
	}

	briefDefault := eng.secretaryStartupBriefing("")
	if !strings.Contains(briefDefault, "全文见 "+notesPath) {
		t.Fatalf("expected default briefing to truncate long secretary-notes.md with full path pointer:\n%s", briefDefault)
	}

	// Override via env to tighter cap (200 runes).
	t.Setenv("CURIA_BRIEFING_NOTES_MAX", "200")
	briefTight := eng.secretaryStartupBriefing("")
	if len([]rune(briefTight)) >= len([]rune(briefDefault)) {
		t.Fatalf("expected CURIA_BRIEFING_NOTES_MAX=200 to produce shorter briefing (tight=%d default=%d)", len([]rune(briefTight)), len([]rune(briefDefault)))
	}
}

func TestPreInvocationWatchReminderSlimAndSuppressedOnWatchHeal(t *testing.T) {
	// 1. Zh mode: concise single-mention reminder when watcher is unarmed.
	engZh, homeZh := newTestEngine(t, "zh")
	_ = os.WriteFile(filepath.Join(homeZh, "config.json"), []byte(`{"language":"zh","secretary_agent":"agy"}`), 0o644)
	env := map[string]string{"CURIA_SECRETARY": "1"}
	engZh.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	engZh.AgyUserTurnFn = func(data, st map[string]any) (bool, map[string]any) { return true, map[string]any{} }
	engZh.WatcherArmedFn = func(string, string) bool { return false }

	_, outZh := invokeJSON(t, engZh, "agy-secretary-prompt", "", map[string]any{
		"conversationId":     "conv-w1",
		"rootConversationId": "conv-w1",
		"invocationNum":      0,
		"initialNumSteps":    2,
		"lastUserInput":      "hi",
	})
	rawZh, _ := json.Marshal(outZh)
	zhStr := string(rawZh)
	if !strings.Contains(zhStr, "[curia] 未挂 `curia watch`，结束前后台重挂。") {
		t.Fatalf("expected concise zh watch reminder, got: %s", zhStr)
	}
	if strings.Count(zhStr, "curia watch") != 1 {
		t.Fatalf("expected curia watch mentioned once in zh reminder, got: %s", zhStr)
	}

	// 2. When watch_heal from Stop is active on continuation turn, PreInvocation skips duplicate reminder.
	engHeal, homeHeal := newTestEngine(t, "zh")
	_ = os.WriteFile(filepath.Join(homeHeal, "config.json"), []byte(`{"language":"zh","secretary_agent":"agy"}`), 0o644)
	engHeal.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	engHeal.AgyUserTurnFn = func(data, st map[string]any) (bool, map[string]any) { return false, map[string]any{} }
	engHeal.WatcherArmedFn = func(string, string) bool { return false }
	engHeal.MarkAgySilent("watch_heal", "conv-heal", true, nil)

	_, outHeal := invokeJSON(t, engHeal, "agy-secretary-prompt", "", map[string]any{
		"conversationId":     "conv-heal",
		"rootConversationId": "conv-heal",
		"invocationNum":      0,
		"initialNumSteps":    6,
	})
	rawHeal, _ := json.Marshal(outHeal)
	if strings.Contains(string(rawHeal), "未挂 `curia watch`") {
		t.Fatalf("expected duplicate PreInvocation watch reminder suppressed during watch_heal continuation, got: %s", string(rawHeal))
	}
	if m := engHeal.ReadAgySilent("conv-heal"); m == nil || m.Mode != "watch_heal" || m.FromStop {
		t.Fatalf("expected watch_heal marker preserved with FromStop=false, got: %+v", m)
	}

	// 3. En mode: concise reminder without redundant phrasing.
	engEn, homeEn := newTestEngine(t, "en")
	_ = os.WriteFile(filepath.Join(homeEn, "config.json"), []byte(`{"language":"en","secretary_agent":"agy"}`), 0o644)
	engEn.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	engEn.AgyUserTurnFn = func(data, st map[string]any) (bool, map[string]any) { return true, map[string]any{} }
	engEn.WatcherArmedFn = func(string, string) bool { return false }

	_, outEn := invokeJSON(t, engEn, "agy-secretary-prompt", "", map[string]any{
		"conversationId":     "conv-en1",
		"rootConversationId": "conv-en1",
		"invocationNum":      0,
		"initialNumSteps":    2,
		"lastUserInput":      "hi",
	})
	rawEn, _ := json.Marshal(outEn)
	if !strings.Contains(string(rawEn), "[curia] Re-arm `curia watch` in background before ending turn.") {
		t.Fatalf("expected concise en watch reminder, got: %s", string(rawEn))
	}
}
