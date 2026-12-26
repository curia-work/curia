package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBudgetAndCostPureGoCLI(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	claudeDir := t.TempDir()
	agyDir := t.TempDir()
	codexDir := t.TempDir()

	// Block python/python3 in PATH to prove zero Python dependency!
	blockBin := t.TempDir()
	for _, py := range []string{"python", "python3"} {
		_ = os.WriteFile(filepath.Join(blockBin, py), []byte("#!/bin/sh\necho PYTHON_BLOCKED >&2\nexit 99\n"), 0o755)
	}
	baseEnv := []string{
		"PATH=" + blockBin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CURIA_HOME=" + home,
		"CLAUDE_CONFIG_DIR=" + claudeDir,
		"AGY_DATA_DIR=" + agyDir,
		"CODEX_HOME=" + codexDir,
		"NO_COLOR=1",
	}

	_ = os.WriteFile(filepath.Join(home, "config.json"), []byte(`{
  "language": "en",
  "secretary_name": "secretary",
  "secretary_agent": "agy",
  "prices": {
    "custom-model-v1": [2.0, 2.5, 4.0, 0.2, 10.0]
  }
}`), 0o644)

	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = baseEnv
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "PYTHON_BLOCKED") {
			t.Fatalf("command %v unexpectedly invoked python!", args)
		}
		return string(out), err
	}

	// ---- 1. curia budget ----
	out, err := run("budget")
	if err != nil || !strings.Contains(out, "No budget window.") {
		t.Fatalf("budget empty: out=%q err=%v", out, err)
	}

	out, err = run("budget", "--until", "+2h", "--usd", "50")
	if err != nil || !strings.Contains(out, "cap $50.0") {
		t.Fatalf("budget set: out=%q err=%v", out, err)
	}

	out, err = run("budget", "--add", "25")
	if err != nil || !strings.Contains(out, "cap $75.0") {
		t.Fatalf("budget add: out=%q err=%v", out, err)
	}

	out, err = run("budget")
	if err != nil || !strings.Contains(out, "state ok") || !strings.Contains(out, "$75.0") {
		t.Fatalf("budget show: out=%q err=%v", out, err)
	}

	// Book a future window -> creates reminders.json entry with action="budget-open"
	out, err = run("budget", "--from", "+1h", "--until", "+3h", "--usd", "40")
	if err != nil || !strings.Contains(out, "Booked a budget window") {
		t.Fatalf("budget book: out=%q err=%v", out, err)
	}
	remBytes, err := os.ReadFile(filepath.Join(home, "reminders.json"))
	if err != nil || !strings.Contains(string(remBytes), `"budget-open"`) {
		t.Fatalf("expected budget-open reminder, got %q err=%v", string(remBytes), err)
	}

	out, err = run("budget", "--off")
	if err != nil || !strings.Contains(out, "Budget window off.") {
		t.Fatalf("budget off: out=%q err=%v", out, err)
	}

	// Per-worker budget: Claude allowed, Cursor rejected
	_ = os.WriteFile(filepath.Join(home, "registry.json"), []byte(`{
  "focus": null,
  "workers": {
    "cw1": {"status": "PROGRESS", "agent": "claude", "session": "sid-claude-1", "dir": "/tmp"},
    "cur1": {"status": "PROGRESS", "agent": "cursor", "dir": "/tmp"},
    "agy1": {"status": "PROGRESS", "agent": "agy", "session": "sid-agy-1", "dir": "/tmp"}
  }
}`), 0o644)

	out, err = run("budget", "--worker", "cw1", "--usd", "10")
	if err != nil || !strings.Contains(out, "budget $10.0") {
		t.Fatalf("worker budget set: out=%q err=%v", out, err)
	}
	out, err = run("budget", "--worker", "cw1", "--add", "5")
	if err != nil || !strings.Contains(out, "budget $15.0") {
		t.Fatalf("worker budget add: out=%q err=%v", out, err)
	}
	if _, err := os.Stat(filepath.Join(home, "workers", "cw1", "budget_usd")); err != nil {
		t.Fatalf("expected workers/cw1/budget_usd marker: %v", err)
	}
	out, err = run("budget", "--worker", "cw1", "--off")
	if err != nil || !strings.Contains(out, "no budget any more") {
		t.Fatalf("worker budget off: out=%q err=%v", out, err)
	}
	if _, err := os.Stat(filepath.Join(home, "workers", "cw1", "budget_usd")); err == nil {
		t.Fatalf("expected budget_usd marker removed on --off")
	}
	if out, err = run("budget", "--worker", "cur1", "--usd", "5"); err == nil || !strings.Contains(out, "can't have a budget") {
		t.Fatalf("expected cursor worker budget rejection, got out=%q err=%v", out, err)
	}

	// ---- 2. curia cost (reusing internal/usage single source of truth) ----
	nowISO := time.Now().UTC().Format(time.RFC3339)

	// Claude session JSONL (using claude-sonnet-4-6 priced in usage.Prices + unpriced model)
	claudeProj := filepath.Join(claudeDir, "projects", "demo")
	_ = os.MkdirAll(claudeProj, 0o755)
	claudeLines := []map[string]any{
		{
			"type":      "assistant",
			"timestamp": nowISO,
			"message": map[string]any{
				"id":    "msg_1",
				"model": "claude-sonnet-4-6",
				"usage": map[string]any{
					"input_tokens":                100000,
					"cache_creation_input_tokens": 20000,
					"cache_read_input_tokens":     80000,
					"output_tokens":               10000,
				},
			},
		},
		{
			"type":      "assistant",
			"timestamp": nowISO,
			"message": map[string]any{
				"id":    "msg_2",
				"model": "mystery-unpriced-99",
				"usage": map[string]any{
					"input_tokens":  5000,
					"output_tokens": 1000,
				},
			},
		},
	}
	var claudeRaw []string
	for _, m := range claudeLines {
		b, _ := json.Marshal(m)
		claudeRaw = append(claudeRaw, string(b))
	}
	_ = os.WriteFile(filepath.Join(claudeProj, "sid-claude-1.jsonl"), []byte(strings.Join(claudeRaw, "\n")+"\n"), 0o644)

	// Agy transcript.jsonl (using custom-model-v1 from config.json prices)
	agyLog := filepath.Join(agyDir, "brain", "sid-agy-1", ".system_generated", "logs", "transcript.jsonl")
	_ = os.MkdirAll(filepath.Dir(agyLog), 0o755)
	agyEntry, _ := json.Marshal(map[string]any{
		"type":              "PLANNER_RESPONSE",
		"created_at":        nowISO,
		"model":             "custom-model-v1",
		"input_tokens":      500000,
		"cache_read_tokens": 500000,
		"output_tokens":     100000,
	})
	_ = os.WriteFile(agyLog, append(agyEntry, '\n'), 0o644)

	// Agy quota file
	_ = os.WriteFile(filepath.Join(home, "agy-quota.json"), []byte(`{
  "updated_at": "`+nowISO+`",
  "buckets": [
    {"id": "gemini-5h", "remaining": 0.92, "reset_in_seconds": 7200},
    {"id": "gemini-weekly", "remaining": 0.85, "reset_in_seconds": 86400}
  ]
}`), 0o644)

	out, err = run("cost", "--today")
	if err != nil {
		t.Fatalf("cost --today failed: out=%q err=%v", out, err)
	}
	for _, want := range []string{"cw1", "sonnet-4-6", "agy1", "custom-model-v1", "mystery-unpriced-99", "Unpriced", "agy weekly quota remaining", "total"} {
		if !strings.Contains(out, want) {
			t.Fatalf("cost --today missing %q in:\n%s", want, out)
		}
	}

	// Single worker filter
	outSingle, err := run("cost", "cw1", "--since", "2h")
	if err != nil {
		t.Fatalf("cost cw1 --since 2h failed: out=%q err=%v", outSingle, err)
	}
	if !strings.Contains(outSingle, "cw1") || strings.Contains(outSingle, "agy1") {
		t.Fatalf("expected only cw1 in filtered cost output:\n%s", outSingle)
	}
}
