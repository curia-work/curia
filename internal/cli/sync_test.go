package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runCuriaCmd(t *testing.T, bin, home string, extraEnv []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	env := make([]string, 0, len(os.Environ())+len(extraEnv)+3)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CURIA_HOME=") || strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "GIT_WORK_TREE=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "CURIA_HOME="+home, "NO_COLOR=1")
	env = append(env, extraEnv...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestCLISyncEndToEndZeroPython(t *testing.T) {
	bin := buildTestBinary(t)
	homeA := t.TempDir()
	homeB := t.TempDir()
	bare := filepath.Join(t.TempDir(), "curia-memory.git")

	// Block Python to prove 100% pure-Go execution.
	pyBlockDir := t.TempDir()
	for _, py := range []string{"python", "python3"} {
		if err := os.WriteFile(filepath.Join(pyBlockDir, py), []byte("#!/bin/sh\necho 'PYTHON_FORBIDDEN' >&2\nexit 127\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	extraEnv := []string{"PATH=" + pyBlockDir + ":" + os.Getenv("PATH")}

	initBare := exec.Command("git", "init", "--bare", bare)
	if out, err := initBare.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, string(out))
	}

	// 0. `curia --help` lists `sync`.
	helpOut, err := runCuriaCmd(t, bin, homeA, extraEnv, "--help")
	if err != nil || !strings.Contains(helpOut, "curia sync") {
		t.Fatalf("expected curia sync in --help, err=%v out=%q", err, helpOut)
	}

	// 1. Uninitialized `curia sync` prints clear onboarding guide (not error).
	onboardOut, err := runCuriaCmd(t, bin, homeA, extraEnv, "sync")
	if err != nil {
		t.Fatalf("uninitialized curia sync failed: %v\n%s", err, onboardOut)
	}
	if !strings.Contains(onboardOut, "curia sync init") || strings.Contains(onboardOut, "PYTHON_FORBIDDEN") {
		t.Fatalf("unexpected onboarding output: %q", onboardOut)
	}

	// 2. Seed Device A with whitelisted + secret files and initialize sync.
	if err := os.WriteFile(filepath.Join(homeA, "handbook.md"), []byte("# Personal Rules\nUse Go.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(homeA, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeA, "secrets", "prod.key"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeA, "daemon.token"), []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}

	initOut, err := runCuriaCmd(t, bin, homeA, extraEnv, "sync", "init", bare)
	if err != nil {
		t.Fatalf("curia sync init failed: %v\n%s", err, initOut)
	}

	// 3. `curia sync status --json` reports initialized + handbook_present.
	stOut, err := runCuriaCmd(t, bin, homeA, extraEnv, "sync", "status", "--json")
	if err != nil {
		t.Fatalf("curia sync status --json failed: %v\n%s", err, stOut)
	}
	var stDoc map[string]any
	if err := json.Unmarshal([]byte(stOut), &stDoc); err != nil {
		t.Fatalf("invalid status json: %v\n%s", err, stOut)
	}
	if stDoc["initialized"] != true || stDoc["handbook_present"] != true {
		t.Fatalf("unexpected status json: %+v", stDoc)
	}

	// 4. `curia sync push --dry-run` then `curia sync push`.
	dryOut, err := runCuriaCmd(t, bin, homeA, extraEnv, "sync", "push", "--dry-run")
	if err != nil || !strings.Contains(dryOut, "handbook.md") {
		t.Fatalf("curia sync push --dry-run failed: err=%v out=%q", err, dryOut)
	}
	pushOut, err := runCuriaCmd(t, bin, homeA, extraEnv, "sync", "push", "-m", "initial sync")
	if err != nil {
		t.Fatalf("curia sync push failed: %v\n%s", err, pushOut)
	}

	// 5. Secret guard blocks push with clear file:line message.
	leaked := "sk-" + "ant-api03-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	if err := os.MkdirAll(filepath.Join(homeA, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeA, "memory", "leak.md"), []byte("line 1\nkey="+leaked+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	blockOut, err := runCuriaCmd(t, bin, homeA, extraEnv, "sync", "push")
	if err == nil {
		t.Fatalf("expected secret guard to block push, got success: %q", blockOut)
	}
	if !strings.Contains(blockOut, "memory/leak.md:2") {
		t.Fatalf("expected file:line in secret guard error, got: %q", blockOut)
	}
	if strings.Contains(blockOut, leaked) {
		t.Fatalf("secret guard leaked raw key in output: %q", blockOut)
	}
	_ = os.Remove(filepath.Join(homeA, "memory", "leak.md"))

	// 6. Device B joins with `curia sync init` + `curia sync` (bidirectional).
	initBOut, err := runCuriaCmd(t, bin, homeB, extraEnv, "sync", "init", bare)
	if err != nil || !strings.Contains(initBOut, "curia sync pull") {
		t.Fatalf("expected Device B init hint to pull first, err=%v out=%q", err, initBOut)
	}
	syncBOut, err := runCuriaCmd(t, bin, homeB, extraEnv, "sync")
	if err != nil {
		t.Fatalf("Device B curia sync failed: %v\n%s", err, syncBOut)
	}
	gotHB, err := os.ReadFile(filepath.Join(homeB, "handbook.md"))
	if err != nil || !strings.Contains(string(gotHB), "Use Go.") {
		t.Fatalf("Device B missing synced handbook.md: err=%v body=%q", err, string(gotHB))
	}
	if _, err := os.Stat(filepath.Join(homeB, "daemon.token")); err == nil {
		t.Fatalf("forbidden daemon.token leaked to Device B!")
	}
	if _, err := os.Stat(filepath.Join(homeB, "secrets", "prod.key")); err == nil {
		t.Fatalf("forbidden secrets/prod.key leaked to Device B!")
	}
}
