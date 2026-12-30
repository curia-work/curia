package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/tmuxcc"
)

func TestWorkerLifecycleCLIZeroPythonEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required for worker CLI E2E test")
	}
	curiaBin := buildTestBinary(t)
	simBin := filepath.Join(t.TempDir(), "curia-sim")
	if out, err := exec.Command("go", "build", "-o", simBin, "../../cmd/curia-sim").CombinedOutput(); err != nil {
		t.Fatalf("build curia-sim: %v\n%s", err, string(out))
	}

	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	workDir := filepath.Join(root, "work")
	claudeDir := filepath.Join(root, "claude")
	agyDir := filepath.Join(root, "agy")
	codexDir := filepath.Join(root, "codex")
	binDir := filepath.Join(root, "bin")
	tmuxTmp := filepath.Join(root, "tmux-tmp")
	sock := fmt.Sprintf("curia-cli-w2-%d", os.Getpid())
	sess := "curia-cli-w2"

	for _, d := range []string{home, workDir, claudeDir, agyDir, codexDir, binDir, tmuxTmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sess)
	})

	// Poison python & python3 in PATH so any accidental Python fallback fails immediately with exit 127!
	for _, py := range []string{"python", "python3"} {
		if err := os.WriteFile(filepath.Join(binDir, py), []byte("#!/bin/sh\necho 'PYTHON_FORBIDDEN' >&2\nexit 127\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(curiaBin, filepath.Join(binDir, "curia")); err != nil {
		t.Fatal(err)
	}
	if _, err := simagent.InstallWrapperShims(binDir, simBin, map[string]string{
		"CURIA_HOME":        home,
		"CLAUDE_CONFIG_DIR": claudeDir,
		"AGY_DATA_DIR":      agyDir,
		"CODEX_HOME":        codexDir,
		"TMUX_TMPDIR":       tmuxTmp,
		"CURIA_SIM_SPEED":   "fast",
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(agyDir, "antigravity-oauth-token"), []byte("tok\n"), 0o600)
	_ = os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"token":"tok"}`+"\n"), 0o600)

	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    sess,
		"tmux_socket":     sock,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a clean environment with blocked python/python3, isolated tmux, and no host agent/curia env vars.
	cleanEnv := simagent.SanitizeEnv(os.Environ(), map[string]string{
		"PATH":              binDir + ":" + os.Getenv("PATH"),
		"CURIA_HOME":        home,
		"TMUX_TMPDIR":       tmuxTmp,
		"CLAUDE_CONFIG_DIR": claudeDir,
		"AGY_DATA_DIR":      agyDir,
		"CODEX_HOME":        codexDir,
		"CURIA_BIN":         filepath.Join(binDir, "curia"),
		"NO_COLOR":          "1",
	})

	runCLI := func(stdin string, args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(curiaBin, args...)
		cmd.Env = cleanEnv
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = 1
			}
		}
		if strings.Contains(stderr.String(), "PYTHON_FORBIDDEN") {
			t.Fatalf("command %v attempted to invoke Python! stderr=%s", args, stderr.String())
		}
		return stdout.String(), stderr.String(), code
	}

	// 1. spawn -> STARTING
	out, errOut, code := runCLI("Implement feature X", "spawn", "w-cli", "--dir", workDir, "--agent", "codex", "--no-wait")
	if code != 0 || !strings.Contains(out, "spawned w-cli") {
		t.Fatalf("spawn failed: code=%d out=%q err=%q", code, out, errOut)
	}
	// status shows STARTING (or already PROGRESS if curia-sim's fast startup hook fired before status ran)
	out, errOut, code = runCLI("", "status")
	if code != 0 || !strings.Contains(out, "w-cli") || (!strings.Contains(out, "STARTING") && !strings.Contains(out, "PROGRESS")) {
		t.Fatalf("status after spawn failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// 2. STARTING -> PROGRESS via `curia report`
	out, errOut, code = runCLI("TYPE: PROGRESS\nDID: started coding\nNEXT: run tests\n", "report", "w-cli")
	if code != 0 {
		t.Fatalf("report PROGRESS failed: code=%d out=%q err=%q", code, out, errOut)
	}
	reg, _ := registry.New(home).Read()
	if reg.Workers["w-cli"].String("status") != "PROGRESS" {
		t.Fatalf("expected PROGRESS status, got %q", reg.Workers["w-cli"].String("status"))
	}

	// 3. send (zero Python fallback!)
	out, errOut, code = runCLI("Add edge case test", "send", "w-cli")
	if code != 0 || !strings.Contains(out, "sent to w-cli") {
		t.Fatalf("send failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// 4. peek, log, discuss, interrupt
	out, errOut, code = runCLI("", "peek", "w-cli", "-n", "10")
	if code != 0 || !strings.Contains(out, "w-cli:") {
		t.Fatalf("peek failed: code=%d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = runCLI("", "log", "w-cli", "-n", "5")
	if code != 0 || !strings.Contains(out, "Add edge case test") {
		t.Fatalf("log failed: code=%d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = runCLI("", "discuss", "w-cli", "on")
	if code != 0 || !strings.Contains(out, "discussion mode") {
		t.Fatalf("discuss on failed: code=%d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = runCLI("", "discuss", "w-cli", "off")
	if code != 0 || !strings.Contains(out, "task mode") {
		t.Fatalf("discuss off failed: code=%d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = runCLI("", "interrupt", "w-cli")
	if code != 0 || !strings.Contains(out, "sent Escape to w-cli") {
		t.Fatalf("interrupt failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// 5. Seed Codex session file & report DONE -> shelve -> wake (checks woken_at!)
	codexSID := "cli-codex-sid-1"
	rolloutDir := filepath.Join(codexDir, "sessions", "2026", "12", "26")
	_ = os.MkdirAll(rolloutDir, 0o755)
	_ = os.WriteFile(filepath.Join(rolloutDir, "rollout-1-"+codexSID+".jsonl"), []byte("{}\n"), 0o644)
	_ = registry.New(home).Update(func(r *registry.Registry) error {
		r.Workers["w-cli"]["session"] = codexSID
		return nil
	})
	_, errOut, code = runCLI("TYPE: DONE\nDID: completed feature X\nRESULT: all tests pass\nDECISIONS: none\n", "report", "w-cli")
	if code != 0 {
		t.Fatalf("report DONE failed: code=%d err=%q", code, errOut)
	}

	out, errOut, code = runCLI("", "shelve", "w-cli", "--handoff", "--note", "ready to resume")
	if code != 0 || !strings.Contains(out, "shelved w-cli") {
		t.Fatalf("shelve failed: code=%d out=%q err=%q", code, out, errOut)
	}

	out, errOut, code = runCLI("Final check", "wake", "w-cli", "--no-wait")
	if code != 0 || !strings.Contains(out, "woke w-cli") {
		t.Fatalf("wake failed: code=%d out=%q err=%q", code, out, errOut)
	}
	reg, _ = registry.New(home).Read()
	if reg.Workers["w-cli"].String("woken_at") == "" {
		t.Fatalf("expected woken_at after wake, got %+v", reg.Workers["w-cli"])
	}

	// 6. archive + history search + close + leftovers + sessions
	out, errOut, code = runCLI("", "archive", "w-cli", "--summary", "Shipped feature X", "--tags", "cli,e2e")
	if code != 0 || !strings.Contains(out, "archived →") {
		t.Fatalf("archive failed: code=%d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = runCLI("", "history", "search", "feature")
	if code != 0 || !strings.Contains(out, "Shipped feature X") {
		t.Fatalf("history search failed: code=%d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = runCLI("", "close", "w-cli")
	if code != 0 || !strings.Contains(out, "closed w-cli") {
		t.Fatalf("close failed: code=%d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = runCLI("", "leftovers")
	if code != 0 {
		t.Fatalf("leftovers failed: code=%d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = runCLI("", "sessions")
	if code != 0 {
		t.Fatalf("sessions failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// 7. spawn --help documents --brief-file, and spawn --brief-file combines files + positional note
	out, errOut, code = runCLI("", "spawn", "--help")
	if code != 0 || !strings.Contains(out, "--brief-file") {
		t.Fatalf("spawn --help should document --brief-file: code=%d out=%q err=%q", code, out, errOut)
	}
	b1 := filepath.Join(home, "reports", "rv-1.md")
	b2 := filepath.Join(home, "reports", "rv-2.md")
	_ = os.MkdirAll(filepath.Dir(b1), 0o755)
	_ = os.WriteFile(b1, []byte("# Review 1\nFix A\n"), 0o644)
	_ = os.WriteFile(b2, []byte("# Review 2\nFix B\n"), 0o644)

	out, errOut, code = runCLI("", "spawn", "w-brief", "--dir", workDir, "--agent", "codex", "--no-wait",
		"--brief-file", b1, "--brief-file", b2, "请按两份报告一起修")
	if code != 0 || !strings.Contains(out, "spawned w-brief") {
		t.Fatalf("spawn --brief-file failed: code=%d out=%q err=%q", code, out, errOut)
	}
	initBytes, rerr := os.ReadFile(filepath.Join(home, "workers", "w-brief", "initial.md"))
	if rerr != nil {
		t.Fatalf("read w-brief initial.md: %v", rerr)
	}
	initStr := string(initBytes)
	if !strings.Contains(initStr, "请按两份报告一起修") || !strings.Contains(initStr, "Fix A") || !strings.Contains(initStr, "Fix B") {
		t.Fatalf("w-brief initial.md missing merged brief content: %q", initStr)
	}
	_, _, _ = runCLI("", "close", "w-brief")

	// Missing --brief-file returns non-zero error
	_, errOut, code = runCLI("", "spawn", "w-brief-bad", "--dir", workDir, "--agent", "codex", "--no-wait",
		"--brief-file", filepath.Join(home, "reports", "missing.md"))
	if code == 0 || !strings.Contains(errOut, "not found") {
		t.Fatalf("expected error for missing --brief-file: code=%d err=%q", code, errOut)
	}
}
