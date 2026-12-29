package slim

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProcessSmallOutputPassthrough(t *testing.T) {
	home := t.TempDir()
	raw := []byte("ok  github.com/curia-work/curia/internal/slim  0.012s\n")
	res, err := Process(raw, Options{Home: home, MaxBytes: 3072, Label: "go-test", Zh: true})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if res.Slimmed {
		t.Fatalf("small output should not be slimmed")
	}
	if res.DumpPath != "" {
		t.Fatalf("small output should not create dump file, got %q", res.DumpPath)
	}
	if res.Output != string(raw) {
		t.Fatalf("output mismatch: got %q want %q", res.Output, string(raw))
	}
	if entries, err := os.ReadDir(filepath.Join(home, "reports")); err == nil && len(entries) > 0 {
		t.Fatalf("expected no report files for passthrough, found %d", len(entries))
	}
}

func TestProcessLargeOutputDumpsAndExtractsSignals(t *testing.T) {
	home := t.TempDir()
	fixedNow := time.Date(2026, 12, 29, 17, 30, 0, 123456000, time.UTC)

	var lines []string
	for i := 1; i <= 10; i++ {
		lines = append(lines, fmt.Sprintf("HEAD-LINE-%02d: compiling crate alpha", i))
	}
	for i := 11; i <= 80; i++ {
		switch i {
		case 25:
			lines = append(lines, "\x1b[31mERROR: connection refused to upstream\x1b[0m")
		case 42:
			lines = append(lines, "--- FAIL: TestPaymentFlow (0.04s)")
		case 55:
			lines = append(lines, "WARNING: deprecated config key legacy_mode")
		case 68:
			lines = append(lines, "Summary: 118 PASS, 1 FAIL — report https://ci.example.com/runs/42")
		default:
			lines = append(lines, fmt.Sprintf("noise line %03d: %s", i, strings.Repeat("build-artifact-hash-", 4)))
		}
	}
	for i := 81; i <= 95; i++ {
		lines = append(lines, fmt.Sprintf("TAIL-LINE-%02d: finished step", i))
	}
	raw := []byte(strings.Join(lines, "\n") + "\n")

	res, err := Process(raw, Options{
		Home:      home,
		MaxBytes:  1024,
		HeadLines: 5,
		TailLines: 5,
		Label:     "cargo test",
		Zh:        true,
		Now:       func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !res.Slimmed {
		t.Fatalf("expected large output to be slimmed")
	}
	if !filepath.IsAbs(res.DumpPath) {
		t.Fatalf("expected absolute dump path, got %q", res.DumpPath)
	}
	if !strings.HasSuffix(filepath.Base(res.DumpPath), "-cargo-test.log") {
		t.Fatalf("unexpected sanitized dump filename: %q", res.DumpPath)
	}

	// Verify 100% raw original bytes (including ANSI escape codes) are preserved on disk.
	saved, err := os.ReadFile(res.DumpPath)
	if err != nil {
		t.Fatalf("read dump file: %v", err)
	}
	if string(saved) != string(raw) {
		t.Fatalf("dump file does not match raw bytes exactly")
	}

	// Verify head, extracted middle signal lines (with 1-based line numbers), tail, and footer.
	for _, must := range []string{
		"HEAD-LINE-01:",
		"HEAD-LINE-05:",
		"[L25] ERROR: connection refused to upstream",
		"[L42] --- FAIL: TestPaymentFlow (0.04s)",
		"[L55] WARNING: deprecated config key legacy_mode",
		"[L68] Summary: 118 PASS, 1 FAIL — report https://ci.example.com/runs/42",
		"TAIL-LINE-91:",
		"TAIL-LINE-95:",
		"完整输出 (",
		res.DumpPath,
	} {
		if !strings.Contains(res.Output, must) {
			t.Fatalf("slimmed output missing %q:\n%s", must, res.Output)
		}
	}
	// ANSI should be stripped from stdout summary and middle noise omitted.
	if strings.Contains(res.Output, "\x1b[") {
		t.Fatalf("slimmed stdout should strip ANSI sequences:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "noise line 030") {
		t.Fatalf("middle noise line should be omitted:\n%s", res.Output)
	}
}

func TestProcessSingleHugeLineOffloadsAndTruncates(t *testing.T) {
	home := t.TempDir()
	raw := []byte(`{"items":[` + strings.Repeat(`{"id":1,"name":"blob"},`, 300) + `{"id":999}]}` + "\n")
	res, err := Process(raw, Options{
		Home:     home,
		MaxBytes: 512,
		Label:    "gh-api",
		Zh:       false,
	})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !res.Slimmed || res.DumpPath == "" {
		t.Fatalf("expected huge single line to be slimmed and dumped")
	}
	if len(res.Output) >= len(raw)/2 {
		t.Fatalf("expected huge single line output to shrink dramatically: out=%d raw=%d", len(res.Output), len(raw))
	}
	if !strings.Contains(res.Output, "Full output (") || !strings.Contains(res.Output, res.DumpPath) {
		t.Fatalf("missing English footer pointer:\n%s", res.Output)
	}
	saved, err := os.ReadFile(res.DumpPath)
	if err != nil || string(saved) != string(raw) {
		t.Fatalf("saved dump mismatch for single-line payload")
	}
}
