package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/config"
)

func TestWorkerPromptsEmbeddedAndHomeOverride(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("CURIA_PROMPTS_DIR", "")

	binDir := filepath.Join(t.TempDir(), "local", "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(binDir, "curia")

	home := t.TempDir()
	mgr := NewManager(Options{
		Home:     home,
		CuriaBin: fakeBin,
	})
	reg := mgr.Agents
	cfg := config.Load(home)
	cfg.SecretaryAgent = "claude"

	// 1. Pure single-binary mode: worker.md loaded from go:embed (full manual, not short stub).
	claudeAgent, ok := reg.Get("claude")
	if !ok {
		t.Fatalf("claude agent missing from registry")
	}
	gotClaude := mgr.renderWorkerPrompt("w-claude", cfg, claudeAgent, false, "/usr/local/bin/curia")
	if len(gotClaude) < 8_000 || !strings.Contains(gotClaude, "长输出别进对话") || !strings.Contains(gotClaude, "w-claude") {
		t.Fatalf("expected full embedded worker.md, got len=%d", len(gotClaude))
	}

	// 2. Pure single-binary mode: worker-external.md loaded from go:embed.
	agyAgent, ok := reg.Get("agy")
	if !ok {
		t.Fatalf("agy agent missing from registry")
	}
	gotExt := mgr.renderWorkerPrompt("w-agy", cfg, agyAgent, false, "/usr/local/bin/curia")
	if len(gotExt) < 6_000 || !strings.Contains(gotExt, "长输出别进对话") || !strings.Contains(gotExt, "w-agy") || !strings.Contains(gotExt, "curia watch") {
		t.Fatalf("expected full embedded worker-external.md + agy addendum, got len=%d", len(gotExt))
	}

	// 3. $CURIA_HOME/prompts/worker.md and worker-external.md override both CURIA_PROMPTS_DIR and embedded.
	envDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(envDir, "worker.md"), []byte("FROM_ENV_WORKER {{NAME}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envDir, "worker-external.md"), []byte("FROM_ENV_EXT {{NAME}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CURIA_PROMPTS_DIR", envDir)

	// Without home override -> CURIA_PROMPTS_DIR wins over embedded.
	if got := mgr.renderWorkerPrompt("w1", cfg, claudeAgent, false, "curia"); !strings.Contains(got, "FROM_ENV_WORKER w1") {
		t.Fatalf("expected CURIA_PROMPTS_DIR worker.md, got %q", got)
	}

	// With home override -> $CURIA_HOME/prompts/ wins over CURIA_PROMPTS_DIR and embedded.
	homePrompts := filepath.Join(home, "prompts")
	if err := os.MkdirAll(homePrompts, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homePrompts, "worker.md"), []byte("HOME_OVERRIDE_WORKER {{NAME}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homePrompts, "worker-external.md"), []byte("HOME_OVERRIDE_EXT {{NAME}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := mgr.renderWorkerPrompt("w2", cfg, claudeAgent, false, "curia"); !strings.Contains(got, "HOME_OVERRIDE_WORKER w2") {
		t.Fatalf("expected home override worker.md, got %q", got)
	}
	if got := mgr.renderWorkerPrompt("w3", cfg, agyAgent, false, "curia"); !strings.Contains(got, "HOME_OVERRIDE_EXT w3") {
		t.Fatalf("expected home override worker-external.md, got %q", got)
	}
}
