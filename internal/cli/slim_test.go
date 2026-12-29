package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runSlimCLI(t *testing.T, home, stdinText string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	t.Setenv("CURIA_HOME", home)

	origIn, origOut, origErr := os.Stdin, os.Stdout, os.Stderr
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	os.Stdin, os.Stdout, os.Stderr = inR, outW, errW
	go func() {
		_, _ = io.WriteString(inW, stdinText)
		_ = inW.Close()
	}()

	code = Run(append([]string{"curia", "slim"}, args...))

	_ = outW.Close()
	_ = errW.Close()
	os.Stdin, os.Stdout, os.Stderr = origIn, origOut, origErr
	_ = inR.Close()

	outBytes, _ := io.ReadAll(outR)
	errBytes, _ := io.ReadAll(errR)
	_ = outR.Close()
	_ = errR.Close()
	return string(outBytes), string(errBytes), code
}

func TestSlimCLIStdinAndCommandExitCodePassthrough(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Small stdin -> passthrough, exit 0.
	out, errOut, code := runSlimCLI(t, home, "hello small\n", "--max-bytes", "512", "--label", "tiny")
	if code != 0 || errOut != "" || out != "hello small\n" {
		t.Fatalf("small stdin failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// 2. Large stdin -> offloaded & slimmed, exit 0.
	var big strings.Builder
	big.WriteString("start line\n")
	for i := 0; i < 60; i++ {
		if i == 30 {
			big.WriteString("FAIL: assertion mismatch on row 30\n")
		} else {
			big.WriteString("verbose log line " + strings.Repeat("abcdefghij", 6) + "\n")
		}
	}
	big.WriteString("end line\n")
	out, errOut, code = runSlimCLI(t, home, big.String(), "--max-bytes", "512", "--head", "3", "--tail", "3", "--label", "pipe-test")
	if code != 0 || errOut != "" {
		t.Fatalf("large stdin failed: code=%d err=%q", code, errOut)
	}
	if !strings.Contains(out, "start line") || !strings.Contains(out, "FAIL: assertion mismatch on row 30") ||
		!strings.Contains(out, "end line") || !strings.Contains(out, "完整输出 (") {
		t.Fatalf("unexpected slimmed pipe output:\n%s", out)
	}

	// 3. Command wrapper mode (`-- sh -c ...`) with non-zero exit code 42 -> preserves exit code 42 & slims huge output!
	shScript := `echo "BEGIN-CMD"; i=0; while [ $i -lt 55 ]; do if [ $i -eq 25 ]; then echo "ERROR: boom at step 25" >&2; else echo "filler-output-line-$i-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"; fi; i=$((i+1)); done; echo "END-CMD"; exit 42`
	out, errOut, code = runSlimCLI(t, home, "", "--max-bytes", "512", "--head", "3", "--tail", "3", "--label", "failing-cmd", "--", "sh", "-c", shScript)
	if code != 42 {
		t.Fatalf("expected child exit code 42 to be preserved, got %d (err=%q out=%q)", code, errOut, out)
	}
	if !strings.Contains(out, "BEGIN-CMD") || !strings.Contains(out, "ERROR: boom at step 25") ||
		!strings.Contains(out, "END-CMD") || !strings.Contains(out, "完整输出 (") {
		t.Fatalf("unexpected slimmed command output:\n%s", out)
	}

	// Verify dump file exists and contains the full unfiltered output.
	matches, err := filepath.Glob(filepath.Join(home, "reports", "slim-*-failing-cmd.log"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 failing-cmd dump file, got %v (err=%v)", matches, err)
	}
	rawDump, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read dump: %v", err)
	}
	if !strings.Contains(string(rawDump), "filler-output-line-20-") || !strings.Contains(string(rawDump), "ERROR: boom at step 25") {
		t.Fatalf("dump file missing expected full content")
	}
}

func TestHistorySearchSecretaryModeDefaultLimit(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	shardDir := filepath.Join(home, "history", "2026-12")
	if err := os.MkdirAll(shardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var idx strings.Builder
	idx.WriteString("# curia history index (2026-12)\n\n")
	for i := 1; i <= 15; i++ {
		idx.WriteString("- 2026-12-10 · proj · w1 · DONE · task item summary · #feat → 2026-12/item-" + string(rune('a'+i-1)) + ".md\n")
	}
	if err := os.WriteFile(filepath.Join(shardDir, "INDEX.md"), []byte(idx.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	runHist := func(secEnv string, args ...string) string {
		t.Setenv("CURIA_HOME", home)
		t.Setenv("CURIA_SECRETARY", secEnv)
		origOut := os.Stdout
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout = w
		code := Run(append([]string{"curia", "history"}, args...))
		_ = w.Close()
		os.Stdout = origOut
		b, _ := io.ReadAll(r)
		_ = r.Close()
		if code != 0 {
			t.Fatalf("curia history %v exited %d: %s", args, code, string(b))
		}
		return string(b)
	}

	// Normal mode defaults to 20 -> all 15 shown.
	normalOut := runHist("", "search", "task")
	if !strings.Contains(normalOut, "15 matches:") {
		t.Fatalf("normal mode should show all 15 matches, got:\n%s", normalOut)
	}
	// Secretary mode defaults to 10 -> shows latest 10.
	secOut := runHist("1", "search", "task")
	if !strings.Contains(secOut, "15 matches (showing latest 10):") {
		t.Fatalf("secretary mode should default to limit 10, got:\n%s", secOut)
	}
	// Explicit --limit overrides secretary default.
	explicitOut := runHist("1", "search", "task", "--limit", "15")
	if !strings.Contains(explicitOut, "15 matches:") {
		t.Fatalf("explicit --limit 15 should override secretary default, got:\n%s", explicitOut)
	}
}
