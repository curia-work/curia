package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "curia")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/curia")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}
	return bin
}

func TestCLINativeRoutingAndZeroPythonHotPath(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()

	// Block python and python3 in PATH to prove 100% zero-Python execution.
	pyBlockDir := t.TempDir()
	for _, py := range []string{"python", "python3"} {
		if err := os.WriteFile(filepath.Join(pyBlockDir, py), []byte("#!/bin/sh\necho 'PYTHON_FORBIDDEN' >&2\nexit 127\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	env := append(os.Environ(),
		"PATH="+pyBlockDir+":"+os.Getenv("PATH"),
		"CURIA_HOME="+home,
		"NO_COLOR=1",
	)

	// 1. Native --help and --version never invoke Python.
	for _, flag := range []string{"--help", "-h", "--version"} {
		cmd := exec.Command(bin, flag)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s failed: %v\n%s", flag, err, string(out))
		}
		if strings.Contains(string(out), "PYTHON_FORBIDDEN") {
			t.Fatalf("%s unexpectedly invoked Python: %s", flag, string(out))
		}
	}

	// 2. Unknown / retired legacy commands fail cleanly with non-zero exit (no Python fallback).
	for _, args := range [][]string{
		{"remote-bridge", "w1"},
		{"nonexistent-subcmd"},
	} {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected unknown command %v to fail, got exit 0: %s", args, string(out))
		}
		if strings.Contains(string(out), "PYTHON_FORBIDDEN") || !strings.Contains(string(out), "unknown command") {
			t.Fatalf("unexpected error for %v: %q", args, string(out))
		}
	}

	// 2a. `curia daemon` runs native Go; retired `--python` and `--direct` flags return explicit errors.
	cmdDaemon := exec.Command(bin, "daemon", "status", "--json")
	cmdDaemon.Env = env
	outDaemon, _ := cmdDaemon.CombinedOutput()
	if strings.Contains(string(outDaemon), "PYTHON_FORBIDDEN") || !strings.Contains(string(outDaemon), `"running":false`) {
		t.Fatalf("expected native Go daemon status JSON, got: %q", string(outDaemon))
	}

	cmdDaemonFlag := exec.Command(bin, "daemon", "status", "--python")
	cmdDaemonFlag.Env = env
	outDaemonFlag, err := cmdDaemonFlag.CombinedOutput()
	if err == nil || !strings.Contains(string(outDaemonFlag), "removed") {
		t.Fatalf("expected --python to fail with retirement message, got out=%q err=%v", string(outDaemonFlag), err)
	}

	cmdDaemonDirect := exec.Command(bin, "daemon", "start", "--direct")
	cmdDaemonDirect.Env = env
	outDaemonDirect, err := cmdDaemonDirect.CombinedOutput()
	if err == nil || !strings.Contains(string(outDaemonDirect), "retired") {
		t.Fatalf("expected --direct to fail with retirement message, got out=%q err=%v", string(outDaemonDirect), err)
	}

	// 2b. Native Go `memory doctor` runs purely in Go.
	cmdMem := exec.Command(bin, "memory", "doctor", "--json")
	cmdMem.Env = env
	outMem, errMem := cmdMem.CombinedOutput()
	if errMem != nil {
		t.Fatalf("native memory doctor failed: %v\n%s", errMem, string(outMem))
	}
	if strings.Contains(string(outMem), "PYTHON_FORBIDDEN") || !strings.Contains(string(outMem), `"total": 0`) {
		t.Fatalf("expected native memory doctor json, got: %q", string(outMem))
	}

	// 3. Symlink argv[0] == curia-agy-statusline automatically renders statusline!
	slLink := filepath.Join(filepath.Dir(bin), "curia-agy-statusline")
	if err := os.Symlink(bin, slLink); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(slLink)
	cmd.Env = append(env, "CURIA_STATUSLINE_TTL=0")
	cmd.Stdin = strings.NewReader(`{"cycle_mode":"auto","model":{"id":"gemini-4-neon-high","display_name":"Gemini 4 Neon"},"task_count":1,"terminal_width":120,"context_window":{"used_percentage":15},"cost":{"total_usd":0.25}}`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("statusline symlink failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "ctx 15%") || !strings.Contains(string(out), "$0.25") {
		t.Fatalf("unexpected statusline symlink output: %q", string(out))
	}

	// 4. Native fast-path hook (worker-budget with no budget.json) does NOT invoke Python.
	cmd = exec.Command(bin, "hook", "worker-budget", "w1")
	cmd.Env = env
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hook worker-budget failed: %v\n%s", err, string(out))
	}
	if strings.Contains(string(out), "PYTHON_FORBIDDEN") {
		t.Fatalf("hook worker-budget unexpectedly invoked Python")
	}

	// 5. Native queue + show works end-to-end without Python.
	cmd = exec.Command(bin, "queue", "add", "Test native queue item")
	cmd.Env = env
	out, err = cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "#1" {
		t.Fatalf("queue add: out=%q err=%v", string(out), err)
	}
	cmd = exec.Command(bin, "queue", "show", "1")
	cmd.Env = env
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Test native queue item") {
		t.Fatalf("queue show 1: out=%q err=%v", string(out), err)
	}

	// 6. All active hooks (including secretary-prompt, secretary-answered, worker-session-start compact,
	// and worker-budget with active per-worker budget) run natively in pure Go with ZERO Python!
	for _, ev := range []string{"secretary-prompt", "secretary-answered"} {
		cmd = exec.Command(bin, "hook", ev)
		cmd.Env = env
		cmd.Stdin = strings.NewReader(`{"tool_input":{"question":"approve?"}}`)
		out, err = cmd.CombinedOutput()
		if err != nil || strings.Contains(string(out), "PYTHON_FORBIDDEN") {
			t.Fatalf("hook %s unexpectedly failed: out=%q err=%v", ev, string(out), err)
		}
	}

	// worker-session-start compact runs natively in Go and prints recovery context.
	if err := os.WriteFile(filepath.Join(home, "registry.json"), []byte(`{"focus":null,"workers":{"w1":{"status":"PROGRESS","dir":"/tmp","task":"t"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(bin, "hook", "worker-session-start", "w1")
	cmd.Env = env
	cmd.Stdin = strings.NewReader(`{"session_id":"s99","source":"compact"}`)
	out, err = cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), "PYTHON_FORBIDDEN") || !strings.Contains(string(out), "w1") {
		t.Fatalf("worker-session-start compact native run failed: out=%q err=%v", string(out), err)
	}

	// worker-budget with per-worker budget_usd runs natively in Go with zero Python.
	if err := os.WriteFile(filepath.Join(home, "registry.json"), []byte(`{"focus":null,"workers":{"w-bud":{"status":"PROGRESS","budget_usd":5.0}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(bin, "hook", "worker-budget", "w-bud")
	cmd.Env = env
	cmd.Stdin = strings.NewReader(`{"tool_name":"Bash"}`)
	out, err = cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), "PYTHON_FORBIDDEN") {
		t.Fatalf("worker-budget native run failed: out=%q err=%v", string(out), err)
	}
}

func TestDaemonRestartJSONProducesCleanJSON(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	env := append(os.Environ(), "CURIA_HOME="+home, "NO_COLOR=1")

	t.Cleanup(func() {
		cmd := exec.Command(bin, "daemon", "stop", "--home", home)
		cmd.Env = env
		_ = cmd.Run()
	})

	cmd := exec.Command(bin, "daemon", "restart", "--home", home, "--port", "0", "--json")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("daemon restart --json failed: %v\n%s", err, string(out))
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("daemon restart --json emitted invalid/polluted JSON: %v\nraw=%q", err, string(out))
	}
	if parsed["ok"] != true {
		t.Fatalf("expected ok=true in restart JSON, got %+v", parsed)
	}
}

func TestResolveSecretaryWatchConvIDPriority(t *testing.T) {
	home := t.TempDir()
	if got := resolveSecretaryWatchConvID(home); got != "" {
		t.Fatalf("expected empty convID on empty home, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(home, "secretary.session"), []byte("conv-session\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveSecretaryWatchConvID(home); got != "conv-session" {
		t.Fatalf("expected secretary.session fallback, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(home, "secretary-agy.json"), []byte(`{"session_id":"conv-legacy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveSecretaryWatchConvID(home); got != "conv-legacy" {
		t.Fatalf("expected secretary-agy.json over secretary.session, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), []byte(`{"session_id":"conv-primary"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveSecretaryWatchConvID(home); got != "conv-primary" {
		t.Fatalf("expected agy-secretary-state.json primary priority, got %q", got)
	}
}
