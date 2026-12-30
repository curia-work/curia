package secretary

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/distill"
	"github.com/curia-work/curia/internal/hooks"
)

func newSingleBinaryController(t *testing.T, home string) *Controller {
	t.Helper()
	binDir := filepath.Join(t.TempDir(), "local", "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctrl := NewController(home)
	ctrl.SelfBin = filepath.Join(binDir, "curia")
	ctrl.GetenvFn = func(string) string { return "" }
	ctrl.LookPathFn = func(name string) (string, error) {
		switch name {
		case "tmux", "git":
			return "/usr/bin/" + name, nil
		default:
			return "", errors.New("not found")
		}
	}
	return ctrl
}

func TestSingleBinaryEmbeddedPromptsRenderFullManual(t *testing.T) {
	// Simulate pure single-binary deployment: no source repo, no cwd prompts/, no $CURIA_HOME/prompts/.
	t.Chdir(t.TempDir())
	home := t.TempDir()
	ctrl := newSingleBinaryController(t, home)

	if got := ctrl.FindPromptsDir(); got != "" {
		t.Fatalf("expected FindPromptsDir() == \"\" in single-binary mode, got %q", got)
	}

	// 1. WriteSecretaryPrompt renders full embedded ~29KB secretary.md (never hollow `# Curia Secretary`).
	for _, secAgent := range []string{"agy", "claude"} {
		dest, err := ctrl.WriteSecretaryPrompt(secAgent)
		if err != nil {
			t.Fatalf("WriteSecretaryPrompt(%s): %v", secAgent, err)
		}
		b, err := os.ReadFile(dest)
		if err != nil {
			t.Fatal(err)
		}
		text := string(b)
		if len(text) < 15_000 {
			t.Fatalf("WriteSecretaryPrompt(%s) degraded to %d bytes; expected full embedded manual:\n%s", secAgent, len(text), text)
		}
		if strings.HasPrefix(strings.TrimSpace(text), "# Curia Secretary") {
			t.Fatalf("WriteSecretaryPrompt(%s) fell back to hollow stub", secAgent)
		}
		wantMemDir := ctrl.SecretaryMemoryDir(secAgent)
		if !strings.Contains(text, "你是 Curia 秘书") || !strings.Contains(text, wantMemDir) {
			t.Fatalf("WriteSecretaryPrompt(%s) missing core manual heading or expanded {{MEMORY}} (%q)", secAgent, wantMemDir)
		}
		for _, leftover := range []string{"<!-- if ", "<!-- else -->", "<!-- end ", "<!-- endif", "{{HOME}}", "{{MEMORY}}", "{{SECRETARY_NAME}}"} {
			if strings.Contains(text, leftover) {
				t.Fatalf("WriteSecretaryPrompt(%s) left unexpanded marker %q", secAgent, leftover)
			}
		}
	}

	// 2. BuildReviewBrief loads full embedded review.md.
	date, reviewBrief, err := ctrl.BuildReviewBrief()
	if err != nil || date == "" {
		t.Fatalf("BuildReviewBrief: date=%q err=%v", date, err)
	}
	if !strings.Contains(reviewBrief, "「铁律」一节一个字都不许改") || strings.Contains(reviewBrief, "{{DATE}}") {
		t.Fatalf("BuildReviewBrief did not render embedded review.md:\n%s", reviewBrief)
	}

	// 3. BuildDistillBrief loads full embedded distill.md and points {{SECRETARY_PROMPT}} to rendered secretary-prompt.md.
	distillBrief := ctrl.BuildDistillBrief("2026-12-30", "7d", "/tmp/dialog.md", "/tmp/report.md", distill.Stats{})
	if !strings.Contains(distillBrief, "三层归属严格区分") {
		t.Fatalf("BuildDistillBrief did not render embedded distill.md:\n%s", distillBrief)
	}
	wantSecPrompt := filepath.Join(home, "secretary-prompt.md")
	if !strings.Contains(distillBrief, wantSecPrompt) {
		t.Fatalf("BuildDistillBrief expected {{SECRETARY_PROMPT}} -> %q in single-binary mode:\n%s", wantSecPrompt, distillBrief)
	}
}

func TestHomePromptsOverrideTakesPrecedenceAndHandbookStillAppends(t *testing.T) {
	t.Chdir(t.TempDir())
	home := t.TempDir()
	envPromptsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(envPromptsDir, "secretary.md"), []byte("# Env Dir Secretary\nFrom CURIA_PROMPTS_DIR.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Put user local override at $CURIA_HOME/prompts/secretary.md AND personal handbook at $CURIA_HOME/handbook.md.
	homePromptsDir := filepath.Join(home, "prompts")
	if err := os.MkdirAll(homePromptsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homePromptsDir, "secretary.md"), []byte("# Custom Local Secretary\nUSER_LOCAL_OVERRIDE_RULE\nHome={{HOME}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "handbook.md"), []byte("- PERSONAL_HANDBOOK_OVERRIDE_RULE\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctrl := newSingleBinaryController(t, home)
	ctrl.GetenvFn = func(k string) string {
		if k == "CURIA_PROMPTS_DIR" {
			return envPromptsDir
		}
		return ""
	}

	dest, err := ctrl.WriteSecretaryPrompt("agy")
	if err != nil {
		t.Fatalf("WriteSecretaryPrompt: %v", err)
	}
	b, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)

	// 1. $CURIA_HOME/prompts/secretary.md wins over CURIA_PROMPTS_DIR and embedded.
	if !strings.Contains(text, "USER_LOCAL_OVERRIDE_RULE") {
		t.Fatalf("expected $CURIA_HOME/prompts/secretary.md override, got:\n%s", text)
	}
	if strings.Contains(text, "From CURIA_PROMPTS_DIR.") {
		t.Fatalf("CURIA_PROMPTS_DIR should not override $CURIA_HOME/prompts/secretary.md")
	}

	// 2. $CURIA_HOME/handbook.md is still appended AFTER base prompt as highest-priority override layer.
	overrideIdx := strings.Index(text, "USER_LOCAL_OVERRIDE_RULE")
	hbIdx := strings.Index(text, "PERSONAL_HANDBOOK_OVERRIDE_RULE")
	if hbIdx <= overrideIdx {
		t.Fatalf("expected handbook.md appended after local override prompt, got:\n%s", text)
	}

	// 3. Pure single-binary mode (no home/prompts, no CURIA_PROMPTS_DIR) + handbook.md -> full embedded manual + handbook.md.
	homeEmbeddedHB := t.TempDir()
	if err := os.WriteFile(filepath.Join(homeEmbeddedHB, "handbook.md"), []byte("- EMBEDDED_PLUS_HANDBOOK_RULE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrlEmb := newSingleBinaryController(t, homeEmbeddedHB)
	destEmb, err := ctrlEmb.WriteSecretaryPrompt("claude")
	if err != nil {
		t.Fatalf("WriteSecretaryPrompt embedded+handbook: %v", err)
	}
	embBytes, err := os.ReadFile(destEmb)
	if err != nil {
		t.Fatal(err)
	}
	embText := string(embBytes)
	baseIdx := strings.Index(embText, "你是 Curia 秘书")
	embHBIdx := strings.Index(embText, "EMBEDDED_PLUS_HANDBOOK_RULE")
	if baseIdx < 0 || embHBIdx <= baseIdx {
		t.Fatalf("expected full embedded secretary.md followed by handbook.md, baseIdx=%d embHBIdx=%d", baseIdx, embHBIdx)
	}
}

func TestDoctorPromptSourceAndDegradedPromptWarning(t *testing.T) {
	t.Chdir(t.TempDir())
	home := t.TempDir()
	var out bytes.Buffer
	ctrl := newSingleBinaryController(t, home)
	ctrl.Out = &out
	ctrl.ErrOut = &bytes.Buffer{}

	if _, err := ctrl.Init(InitOptions{NonInteractive: true, JSON: true}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// 1. Pure single-binary mode -> doctor reports embedded source & >20KB manual.
	out.Reset()
	doc, err := ctrl.Doctor(true)
	if err != nil || !doc.OK {
		t.Fatalf("Doctor embedded JSON: doc=%+v err=%v", doc, err)
	}
	if doc.Prompts["source"] != "embedded" {
		t.Fatalf("expected prompts.source=embedded, got %+v", doc.Prompts)
	}
	if doc.Prompts["bytes"].(int) < 20_000 {
		t.Fatalf("expected prompts.bytes >= 20000, got %+v", doc.Prompts)
	}
	if doc.Prompts["rendered_degraded"].(bool) {
		t.Fatalf("expected rendered_degraded=false before render, got %+v", doc.Prompts)
	}

	// 2. Render full prompt -> doctor stays OK with rendered_exists=true, rendered_degraded=false.
	if _, err := ctrl.WriteSecretaryPrompt("agy"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	doc2, err := ctrl.Doctor(false)
	if err != nil || !doc2.OK {
		t.Fatalf("Doctor after render: doc=%+v err=%v", doc2, err)
	}
	if !doc2.Prompts["rendered_exists"].(bool) || doc2.Prompts["rendered_degraded"].(bool) || doc2.Prompts["rendered_bytes"].(int) < 15_000 {
		t.Fatalf("unexpected prompts report after WriteSecretaryPrompt: %+v", doc2.Prompts)
	}
	if !strings.Contains(out.String(), "内置内嵌") {
		t.Fatalf("expected human doctor output to mention 内置内嵌, got:\n%s", out.String())
	}

	// 3. Leftover hollow 232-byte `# Curia Secretary` shell -> doctor warns!
	hollow := "# Curia Secretary\n\n## Antigravity CLI (agy) Secretary Mode\n\n- State home: `" + home + "`\n"
	if err := os.WriteFile(filepath.Join(home, "secretary-prompt.md"), []byte(hollow), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	doc3, err := ctrl.Doctor(false)
	if err != nil || !doc3.OK {
		t.Fatalf("Doctor with hollow prompt should warn (not error): doc=%+v err=%v", doc3, err)
	}
	if !doc3.Prompts["rendered_degraded"].(bool) || doc3.Prompts["status"] != "warn" {
		t.Fatalf("expected rendered_degraded=true & status=warn, got %+v", doc3.Prompts)
	}
	if !strings.Contains(out.String(), "[warn ] secretary-prompt.md:") {
		t.Fatalf("expected degraded secretary-prompt.md warning in human output:\n%s", out.String())
	}

	// 4. Local override at $CURIA_HOME/prompts/secretary.md -> doctor reports home_override.
	overrideDir := filepath.Join(home, "prompts")
	if err := os.MkdirAll(overrideDir, 0o700); err != nil {
		t.Fatal(err)
	}
	overridePath := filepath.Join(overrideDir, "secretary.md")
	if err := os.WriteFile(overridePath, []byte("# Custom Manual\nRule 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.WriteSecretaryPrompt("agy"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	doc4, err := ctrl.Doctor(true)
	if err != nil || !doc4.OK {
		t.Fatalf("Doctor with home override: doc=%+v err=%v", doc4, err)
	}
	var parsed map[string]any
	if jerr := json.Unmarshal(out.Bytes(), &parsed); jerr != nil {
		t.Fatalf("Doctor JSON invalid: %v", jerr)
	}
	if doc4.Prompts["source"] != "home_override" || doc4.Prompts["path"] != overridePath {
		t.Fatalf("expected prompts.source=home_override & path=%s, got %+v", overridePath, doc4.Prompts)
	}
}

func TestSessionStartHintSingleBinaryVsHomeOverride(t *testing.T) {
	t.Chdir(t.TempDir())
	binDir := filepath.Join(t.TempDir(), "local", "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(binDir, "curia")

	// 1. Pure single-binary mode: no prompts/secretary.md on disk -> SessionStart must NOT point to nonexistent `prompts/secretary.md`.
	homeEmb := t.TempDir()
	engEmb := hooks.NewEngine(homeEmb)
	engEmb.SelfBin = fakeBin
	engEmb.EnvLookupFn = func(k string) (string, bool) {
		if k == "CURIA_SECRETARY" {
			return "1", true
		}
		return "", false
	}
	engEmb.InSecretaryPaneFn = func(string) bool { return true }
	engEmb.EnsureReminderCheckFn = func() string { return "" }

	resEmb := engEmb.Invoke("agy-secretary-session-start", "", func() []byte {
		return []byte(`{"conversationId":"conv-emb-1"}`)
	})
	if !resEmb.Known {
		t.Fatalf("expected known hook result")
	}
	// Fallback secretaryPromptPath() must also load full embedded 29KB secretary.md!
	if !strings.Contains(resEmb.Stdout, "你是 Curia 秘书") {
		t.Fatalf("expected agy-secretary-session-start fallback to inject embedded secretary.md, got len=%d", len(resEmb.Stdout))
	}
	if strings.Contains(resEmb.Stdout, "你的工作手册文件 prompts/secretary.md") {
		t.Fatalf("SessionStart must not point to nonexistent relative prompts/secretary.md")
	}
	wantRendered := filepath.Join(homeEmb, "secretary-prompt.md")
	wantHandbook := filepath.Join(homeEmb, "handbook.md")
	if !strings.Contains(resEmb.Stdout, "通用工作手册已内嵌于二进制") || !strings.Contains(resEmb.Stdout, wantRendered) || !strings.Contains(resEmb.Stdout, wantHandbook) {
		t.Fatalf("expected embedded manual hint with %q and %q in SessionStart output", wantRendered, wantHandbook)
	}

	// 2. When $CURIA_HOME/prompts/secretary.md exists -> SessionStart points directly to it.
	homeOvr := t.TempDir()
	ovrDir := filepath.Join(homeOvr, "prompts")
	if err := os.MkdirAll(ovrDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ovrPath := filepath.Join(ovrDir, "secretary.md")
	if err := os.WriteFile(ovrPath, []byte("# User Override Secretary\nCustom rule.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	engOvr := hooks.NewEngine(homeOvr)
	engOvr.SelfBin = fakeBin
	engOvr.EnvLookupFn = engEmb.EnvLookupFn
	engOvr.InSecretaryPaneFn = engEmb.InSecretaryPaneFn
	engOvr.EnsureReminderCheckFn = engEmb.EnsureReminderCheckFn

	resOvr := engOvr.Invoke("secretary-session-start", "", func() []byte {
		return []byte(`{"session_id":"sess-ovr-1"}`)
	})
	if !resOvr.Known || !strings.Contains(resOvr.Stdout, ovrPath) {
		t.Fatalf("expected SessionStart to reference user override %q, got:\n%s", ovrPath, resOvr.Stdout)
	}
}
