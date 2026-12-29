package secretary

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/hooks"
)

func TestPersonalHandbookAutoInjectedIntoSecretaryPrompt(t *testing.T) {
	promptsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(promptsDir, "secretary.md"), []byte("# Base Secretary\nGeneric rule.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Absent handbook.md -> zero impact, zero error.
	homeNoHB := t.TempDir()
	ctrlNoHB := NewController(homeNoHB)
	ctrlNoHB.GetenvFn = func(k string) string {
		if k == "CURIA_PROMPTS_DIR" {
			return promptsDir
		}
		return ""
	}
	p1, err := ctrlNoHB.WriteSecretaryPrompt("claude")
	if err != nil {
		t.Fatalf("WriteSecretaryPrompt without handbook: %v", err)
	}
	b1, err := os.ReadFile(p1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b1), "handbook.md") || strings.Contains(string(b1), "个人工作手册") || strings.Contains(string(b1), "Personal Handbook") {
		t.Fatalf("unexpected handbook section when handbook.md is absent:\n%s", string(b1))
	}

	// 2. Empty/whitespace-only handbook.md -> zero impact, zero error.
	homeEmpty := t.TempDir()
	if err := os.WriteFile(filepath.Join(homeEmpty, "handbook.md"), []byte("   \n\t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrlEmpty := NewController(homeEmpty)
	ctrlEmpty.GetenvFn = ctrlNoHB.GetenvFn
	p2, err := ctrlEmpty.WriteSecretaryPrompt("agy")
	if err != nil {
		t.Fatalf("WriteSecretaryPrompt with empty handbook: %v", err)
	}
	b2, err := os.ReadFile(p2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b2), "个人工作手册") || strings.Contains(string(b2), "Personal Handbook") {
		t.Fatalf("unexpected handbook section for whitespace-only handbook.md:\n%s", string(b2))
	}

	// 3. Non-empty handbook.md (Chinese default) -> appended AFTER generic prompt with priority header; GEMINI.md untouched.
	homeZh := t.TempDir()
	hbContent := "- Always prefer concise bullet replies.\n- Never auto-merge PRs.\n"
	if err := os.WriteFile(filepath.Join(homeZh, "handbook.md"), []byte(hbContent), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrlZh := NewController(homeZh)
	ctrlZh.GetenvFn = ctrlNoHB.GetenvFn
	p3, err := ctrlZh.WriteSecretaryPrompt("agy")
	if err != nil {
		t.Fatalf("WriteSecretaryPrompt with handbook (zh): %v", err)
	}
	b3Bytes, err := os.ReadFile(p3)
	if err != nil {
		t.Fatal(err)
	}
	b3 := string(b3Bytes)
	baseIdx := strings.Index(b3, "Generic rule.")
	hbIdx := strings.Index(b3, "Always prefer concise bullet replies.")
	if baseIdx < 0 || hbIdx <= baseIdx {
		t.Fatalf("expected handbook content appended after base prompt, got:\n%s", b3)
	}
	if !strings.Contains(b3, "用户个人工作手册") || !strings.Contains(b3, "优先级高于") {
		t.Fatalf("expected Chinese personal handbook priority header, got:\n%s", b3)
	}
	if _, err := os.Stat(filepath.Join(homeZh, "GEMINI.md")); err == nil {
		t.Fatalf("WriteSecretaryPrompt should not require or create GEMINI.md")
	}

	// 4. Non-empty handbook.md (English config) -> English priority header.
	homeEn := t.TempDir()
	if err := os.WriteFile(filepath.Join(homeEn, "config.json"), []byte(`{"language":"en"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeEn, "handbook.md"), []byte("Prefer Rust for systems code.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrlEn := NewController(homeEn)
	ctrlEn.GetenvFn = ctrlNoHB.GetenvFn
	p4, err := ctrlEn.WriteSecretaryPrompt("claude")
	if err != nil {
		t.Fatalf("WriteSecretaryPrompt with handbook (en): %v", err)
	}
	b4Bytes, err := os.ReadFile(p4)
	if err != nil {
		t.Fatal(err)
	}
	b4 := string(b4Bytes)
	if !strings.Contains(b4, "Personal Handbook") || !strings.Contains(b4, "takes precedence over the generic defaults") || !strings.Contains(b4, "Prefer Rust for systems code.") {
		t.Fatalf("expected English personal handbook header + body, got:\n%s", b4)
	}

	// 5. Hook startup briefing & agy session start hook also pick up handbook.md cleanly without duplicating it.
	eng := hooks.NewEngine(homeZh)
	eng.EnvLookupFn = func(k string) (string, bool) {
		switch k {
		case "CURIA_PROMPTS_DIR":
			return promptsDir, true
		case "CURIA_SECRETARY":
			return "1", true
		}
		return "", false
	}
	eng.InSecretaryPaneFn = func(string) bool { return true }
	eng.EnsureReminderCheckFn = func() string { return "" }
	res := eng.Invoke("agy-secretary-session-start", "", func() []byte {
		return []byte(`{"conversationId":"conv-hb-1"}`)
	})
	if !res.Known || !strings.Contains(res.Stdout, "Always prefer concise bullet replies.") {
		t.Fatalf("expected agy-secretary-session-start to inject handbook.md, got: %+v", res)
	}
	if strings.Count(res.Stdout, "Always prefer concise bullet replies.") != 1 {
		t.Fatalf("expected handbook.md injected exactly once (no duplication), got:\n%s", res.Stdout)
	}
	if !strings.Contains(res.Stdout, filepath.Join(homeZh, "handbook.md")) {
		t.Fatalf("expected handbook.md path noted in startup briefing, got:\n%s", res.Stdout)
	}

	// 6. Fallback path: if handbook.md is added AFTER secretary-prompt.md was written, agy hook still injects it.
	homeLateHB := t.TempDir()
	if err := os.WriteFile(filepath.Join(homeLateHB, "secretary-prompt.md"), []byte("# Base Rules Only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeLateHB, "handbook.md"), []byte("Late pulled personal rule.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	engLate := hooks.NewEngine(homeLateHB)
	engLate.EnvLookupFn = eng.EnvLookupFn
	engLate.InSecretaryPaneFn = eng.InSecretaryPaneFn
	engLate.EnsureReminderCheckFn = eng.EnsureReminderCheckFn
	resLate := engLate.Invoke("agy-secretary-session-start", "", func() []byte {
		return []byte(`{"conversationId":"conv-hb-2"}`)
	})
	if !resLate.Known || !strings.Contains(resLate.Stdout, "Late pulled personal rule.") {
		t.Fatalf("expected late-added handbook.md to be injected, got: %+v", resLate)
	}
}
