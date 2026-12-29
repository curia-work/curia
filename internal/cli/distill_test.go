package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/secretary"
)

func seedDistillCLIFixture(t *testing.T, home, agyDir string, now time.Time) {
	t.Helper()
	secSessions, _ := json.Marshal(map[string]any{
		"sessions": map[string]any{
			"sec-cli-1": map[string]any{"injected_at": float64(now.Add(-2 * time.Hour).Unix())},
		},
	})
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-sessions.json"), secSessions, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logsDir := filepath.Join(agyDir, "brain", "sec-cli-1", ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	writeLine := func(v any) {
		b, _ := json.Marshal(v)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	ts := now.Add(-2 * time.Hour)
	writeLine(map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": ts.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n[curia] 秘书启动：先挂监听\n</USER_REQUEST>",
	})
	writeLine(map[string]any{
		"step_index": 1, "type": "USER_INPUT", "created_at": ts.Add(time.Minute).Format(time.RFC3339),
		"content": "<USER_REQUEST>\n以后开 PR 前先跑完 go test -race\n</USER_REQUEST>\n<SYSTEM_MESSAGE>\nHook noise\n</SYSTEM_MESSAGE>",
	})
	writeLine(map[string]any{
		"step_index": 2, "type": "PLANNER_RESPONSE", "created_at": ts.Add(2 * time.Minute).Format(time.RFC3339),
		"thinking": strings.Repeat("THINKING_NOISE_", 60),
		"tool_calls": []any{
			map[string]any{"id": "t1", "name": "run_command", "args": map[string]any{"CommandLine": "curia status"}},
		},
	})
	writeLine(map[string]any{
		"step_index": 3, "type": "GENERIC", "status": "DONE", "tool_call_id": "t1", "created_at": ts.Add(2*time.Minute + time.Second).Format(time.RFC3339),
		"content": strings.Repeat("TOOL_OUTPUT_NOISE_", 80),
	})
	writeLine(map[string]any{
		"step_index": 4, "type": "PLANNER_RESPONSE", "created_at": ts.Add(2*time.Minute + 3*time.Second).Format(time.RFC3339),
		"content": "好的，记下了：开 PR 前必跑 go test -race。",
	})
	if err := os.WriteFile(filepath.Join(logsDir, "transcript.jsonl"), []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDistillCLIDumpOnlyDryRunAndValidation(t *testing.T) {
	bin := buildTestBinary(t)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	agyDir := filepath.Join(root, "agy")
	claudeDir := filepath.Join(root, "claude")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	seedDistillCLIFixture(t, home, agyDir, now)

	promptsDir, err := filepath.Abs(filepath.Join("..", "..", "prompts"))
	if err != nil {
		t.Fatal(err)
	}
	env := append(makeZeroPythonEnv(t, home),
		"AGY_DATA_DIR="+agyDir,
		"CLAUDE_CONFIG_DIR="+claudeDir,
		"CURIA_PROMPTS_DIR="+promptsDir,
	)

	// 1. --help
	out, err := runCuriaZeroPy(t, bin, env, "distill", "--help")
	if err != nil || !strings.Contains(out, "--dump-only") || !strings.Contains(out, "--since") || !strings.Contains(out, "--dry-run") {
		t.Fatalf("distill --help failed: err=%v out=%q", err, out)
	}

	// 2. --dump-only to stdout
	out, err = runCuriaZeroPy(t, bin, env, "distill", "--since", "7d", "--dump-only")
	if err != nil {
		t.Fatalf("distill --dump-only failed: err=%v\n%s", err, out)
	}
	if !strings.Contains(out, "以后开 PR 前先跑完 go test -race") || !strings.Contains(out, "好的，记下了：开 PR 前必跑 go test -race。") {
		t.Fatalf("dump-only missing expected dialog:\n%s", out)
	}
	if !strings.Contains(out, "Compression:") || !strings.Contains(out, "denoised") {
		t.Fatalf("dump-only missing compression stats:\n%s", out)
	}
	for _, leak := range []string{"THINKING_NOISE_", "TOOL_OUTPUT_NOISE_", "Hook noise", "秘书启动"} {
		if strings.Contains(out, leak) {
			t.Fatalf("dump-only leaked noise %q:\n%s", leak, out)
		}
	}

	// 3. --dump-only --output <path>
	outPath := filepath.Join(root, "dumped.md")
	out, err = runCuriaZeroPy(t, bin, env, "distill", "--since", "24h", "--dump-only", "--output", outPath)
	if err != nil || !strings.Contains(out, outPath) {
		t.Fatalf("distill --dump-only --output failed: err=%v out=%q", err, out)
	}
	b, err := os.ReadFile(outPath)
	if err != nil || !strings.Contains(string(b), "以后开 PR 前先跑完 go test -race") {
		t.Fatalf("dumped file invalid: err=%v content=%q", err, string(b))
	}

	// 4. --dry-run (no files created under work/, prints rendered prompts/distill.md brief)
	out, err = runCuriaZeroPy(t, bin, env, "distill", "--since", "14d", "--dry-run")
	if err != nil {
		t.Fatalf("distill --dry-run failed: err=%v\n%s", err, out)
	}
	for _, want := range []string{
		"[dry-run] worker=distill-",
		"clean-dialog.md",
		"handbook.md",
		"INDEX.md",
		"NEED_DECISION",
		"严禁未经用户确认擅自修改",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry-run output missing %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "work")); !os.IsNotExist(err) {
		t.Fatalf("--dry-run must not write work/ files")
	}

	// 5. Invalid --since returns non-zero
	if out, err = runCuriaZeroPy(t, bin, env, "distill", "--since", "invalid-window", "--dump-only"); err == nil {
		t.Fatalf("expected invalid --since to fail, got exit 0: %s", out)
	}

	// 6. Empty home skips worker spawn gracefully
	emptyHome := t.TempDir()
	emptyEnv := append(makeZeroPythonEnv(t, emptyHome),
		"AGY_DATA_DIR="+filepath.Join(emptyHome, "no-agy"),
		"CLAUDE_CONFIG_DIR="+filepath.Join(emptyHome, "no-claude"),
	)
	if out, err = runCuriaZeroPy(t, bin, emptyEnv, "distill", "--since", "7d"); err != nil || !strings.Contains(out, "distill:") {
		t.Fatalf("expected graceful empty distill, got err=%v out=%q", err, out)
	}
}

func TestRunDistillDefaultSpawnsWorkerAndProtectsHandbook(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	agyDir := filepath.Join(root, "agy")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	fixedNow := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	seedDistillCLIFixture(t, home, agyDir, fixedNow)

	handbookOrig := "# My Handbook\n\n- Keep replies concise.\n"
	handbookPath := filepath.Join(home, "handbook.md")
	if err := os.WriteFile(handbookPath, []byte(handbookOrig), 0o600); err != nil {
		t.Fatal(err)
	}
	geminiOrig := "# Static GEMINI.md\n"
	geminiPath := filepath.Join(home, "GEMINI.md")
	if err := os.WriteFile(geminiPath, []byte(geminiOrig), 0o600); err != nil {
		t.Fatal(err)
	}

	// Spy SelfBin records argv + stdin passed to `curia spawn distill-20261229 ...`.
	argsLog := filepath.Join(root, "spawn-args.txt")
	stdinLog := filepath.Join(root, "spawn-stdin.txt")
	spyBin := filepath.Join(root, "fake-curia")
	spyScript := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsLog + "'\ncat > '" + stdinLog + "'\necho 'spawned ok'\n"
	if err := os.WriteFile(spyBin, []byte(spyScript), 0o755); err != nil {
		t.Fatal(err)
	}

	promptsDir, err := filepath.Abs(filepath.Join("..", "..", "prompts"))
	if err != nil {
		t.Fatal(err)
	}

	var outBuf, errBuf bytes.Buffer
	ctrl := secretary.NewController(home)
	ctrl.SelfBin = spyBin
	ctrl.Out = &outBuf
	ctrl.ErrOut = &errBuf
	ctrl.NowFn = func() time.Time { return fixedNow }
	ctrl.GetenvFn = func(k string) string {
		if k == "CURIA_PROMPTS_DIR" {
			return promptsDir
		}
		return os.Getenv(k)
	}

	res, err := ctrl.RunDistill(secretary.DistillOptions{
		Since:          "7d",
		IncludeDiscuss: true,
		IncludeInbox:   true,
		AgyDir:         agyDir,
		ClaudeDir:      filepath.Join(root, "no-claude"),
	})
	if err != nil {
		t.Fatalf("RunDistill failed: %v (stderr=%s)", err, errBuf.String())
	}
	if !res.Spawned || res.WorkerName != "distill-20261229" {
		t.Fatalf("unexpected distill result: %+v", res)
	}

	// Verify clean-dialog.md was written to $CURIA_HOME/work/distill-20261229/clean-dialog.md.
	wantDialog := filepath.Join(home, "work", "distill-20261229", "clean-dialog.md")
	if res.DialogPath != wantDialog {
		t.Fatalf("DialogPath = %q, want %q", res.DialogPath, wantDialog)
	}
	dialogBytes, err := os.ReadFile(wantDialog)
	if err != nil || !strings.Contains(string(dialogBytes), "以后开 PR 前先跑完 go test -race") {
		t.Fatalf("clean-dialog.md missing or incomplete: err=%v content=%q", err, string(dialogBytes))
	}

	// Verify spawn invocation args & brief stdin.
	argsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("spy args missing: %v", err)
	}
	gotArgs := strings.Fields(string(argsBytes))
	wantPrefix := []string{"spawn", "distill-20261229", "--dir", filepath.Join(home, "work", "distill-20261229")}
	if strings.Join(gotArgs, " ") != strings.Join(wantPrefix, " ") {
		t.Fatalf("spawn args = %v, want %v", gotArgs, wantPrefix)
	}
	stdinBytes, err := os.ReadFile(stdinLog)
	if err != nil {
		t.Fatalf("spy stdin missing: %v", err)
	}
	brief := string(stdinBytes)
	for _, want := range []string{wantDialog, handbookPath, filepath.Join(home, "reports", "distill-20261229.md"), "NEED_DECISION"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("rendered brief missing %q:\n%s", want, brief)
		}
	}

	// Verify handbook.md and GEMINI.md were NOT touched!
	if b, _ := os.ReadFile(handbookPath); string(b) != handbookOrig {
		t.Fatalf("handbook.md was modified unexpectedly")
	}
	if b, _ := os.ReadFile(geminiPath); string(b) != geminiOrig {
		t.Fatalf("GEMINI.md was modified unexpectedly")
	}
}
