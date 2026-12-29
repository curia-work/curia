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

func TestCLISyncDryRunGuardOversizedJSONAndAutostashConflict(t *testing.T) {
	bin := buildTestBinary(t)
	homeA := t.TempDir()
	homeB := t.TempDir()
	bare := filepath.Join(t.TempDir(), "curia-memory.git")

	initBare := exec.Command("git", "init", "--bare", bare)
	if out, err := initBare.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, string(out))
	}

	// Seed Device A and push.
	if err := os.WriteFile(filepath.Join(homeA, "handbook.md"), []byte("line 1\nbase line 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runCuriaCmd(t, bin, homeA, nil, "sync", "init", bare); err != nil {
		t.Fatalf("init A: %v\n%s", err, out)
	}
	if out, err := runCuriaCmd(t, bin, homeA, nil, "sync", "push", "-m", "base"); err != nil {
		t.Fatalf("push A: %v\n%s", err, out)
	}

	// Device B joins and pushes a new version of handbook.md.
	if out, err := runCuriaCmd(t, bin, homeB, nil, "sync", "init", bare); err != nil {
		t.Fatalf("init B: %v\n%s", err, out)
	}
	if out, err := runCuriaCmd(t, bin, homeB, nil, "sync", "pull"); err != nil {
		t.Fatalf("pull B: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(homeB, "handbook.md"), []byte("line 1\nfrom B line 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runCuriaCmd(t, bin, homeB, nil, "sync", "push", "-m", "B update"); err != nil {
		t.Fatalf("push B: %v\n%s", err, out)
	}

	// 1. Bidirectional `curia sync --dry-run` MUST fail with guidance pointing to `curia sync push --dry-run`
	// and MUST NOT pull B's change into homeA!
	dryOut, err := runCuriaCmd(t, bin, homeA, nil, "sync", "--dry-run")
	if err == nil {
		t.Fatalf("expected `curia sync --dry-run` to fail, got success: %q", dryOut)
	}
	if !strings.Contains(dryOut, "curia sync push --dry-run") {
		t.Fatalf("expected guidance mentioning `curia sync push --dry-run`, got: %q", dryOut)
	}
	hbA, err := os.ReadFile(filepath.Join(homeA, "handbook.md"))
	if err != nil || string(hbA) != "line 1\nbase line 2\n" {
		t.Fatalf("`curia sync --dry-run` unexpectedly modified handbook.md: err=%v body=%q", err, string(hbA))
	}

	// 2. Autostash conflict on dirty working tree: `curia sync pull` MUST exit non-zero and show handbook.md + recovery steps.
	if err := os.WriteFile(filepath.Join(homeA, "handbook.md"), []byte("line 1\ndirty A line 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pullOut, err := runCuriaCmd(t, bin, homeA, nil, "sync", "pull")
	if err == nil {
		t.Fatalf("expected `curia sync pull` to fail on autostash conflict, got success: %q", pullOut)
	}
	if !strings.Contains(pullOut, "autostash") || !strings.Contains(pullOut, "handbook.md") || !strings.Contains(pullOut, "stash list") {
		t.Fatalf("expected autostash conflict guidance citing handbook.md and stash list, got: %q", pullOut)
	}

	// 3. `curia sync push --json` on an oversized file (> 5 MiB) returns `"code": "oversized_file"`.
	if err := os.MkdirAll(filepath.Join(homeB, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 5*1024*1024+1024)
	for i := range big {
		big[i] = 'x'
	}
	if err := os.WriteFile(filepath.Join(homeB, "memory", "big.md"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	sizeOut, err := runCuriaCmd(t, bin, homeB, nil, "sync", "push", "--json")
	if err == nil {
		t.Fatalf("expected oversized push to fail, got success: %q", sizeOut)
	}
	var errDoc map[string]any
	if jerr := json.Unmarshal([]byte(sizeOut), &errDoc); jerr != nil {
		t.Fatalf("expected valid JSON error output, got %v:\n%s", jerr, sizeOut)
	}
	if errDoc["ok"] != false || errDoc["code"] != "oversized_file" {
		t.Fatalf("expected ok=false and code=oversized_file, got %+v", errDoc)
	}
}
