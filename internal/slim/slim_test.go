package slim

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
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
	// Zero-value HeadLines/TailLines must backfill defaults so n=1 takes the single-line capped preview branch.
	if res.OmittedLines != 0 {
		t.Fatalf("expected OmittedLines=0 on single-line preview path, got %d:\n%s", res.OmittedLines, res.Output)
	}
	if strings.Contains(res.Output, "middle lines omitted") {
		t.Fatalf("single huge line should render truncated preview instead of middle omission:\n%s", res.Output)
	}
	outLines := strings.Split(strings.TrimRight(res.Output, "\n"), "\n")
	if len(outLines) != 2 {
		t.Fatalf("expected 2 output lines (truncated preview + footer), got %d:\n%s", len(outLines), res.Output)
	}
	preview := outLines[0]
	if !strings.HasPrefix(preview, `{"items":[{"id":1,"name":"blob"},`) || !strings.HasSuffix(preview, "…") {
		t.Fatalf("expected truncated JSON preview ending with ellipsis, got %q", preview)
	}
	if gotRunes := len([]rune(preview)); gotRunes > DefaultMaxLineRunes {
		t.Fatalf("preview rune length %d exceeds DefaultMaxLineRunes %d", gotRunes, DefaultMaxLineRunes)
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

func TestProcessZeroValueDefaultsAndExplicitZeroWindow(t *testing.T) {
	home := t.TempDir()
	var lines []string
	for i := 1; i <= 80; i++ {
		lines = append(lines, fmt.Sprintf("LINE-%03d: %s", i, strings.Repeat("payload-", 8)))
	}
	raw := []byte(strings.Join(lines, "\n") + "\n")

	// Omitted HeadLines/TailLines -> backfill DefaultHeadLines (20) and DefaultTailLines (25).
	resDefault, err := Process(raw, Options{
		Home:     home,
		MaxBytes: 512,
		Label:    "defaults",
	})
	if err != nil {
		t.Fatalf("Process default: %v", err)
	}
	for _, must := range []string{"LINE-001:", "LINE-020:", "LINE-056:", "LINE-080:"} {
		if !strings.Contains(resDefault.Output, must) {
			t.Fatalf("default window missing %q:\n%s", must, resDefault.Output)
		}
	}
	if strings.Contains(resDefault.Output, "LINE-021:") || strings.Contains(resDefault.Output, "LINE-055:") {
		t.Fatalf("default window should omit middle lines 21..55:\n%s", resDefault.Output)
	}

	// Explicit HeadLines=0 with HeadLinesSet=true keeps 0 head lines while TailLines backfills default.
	resNoHead, err := Process(raw, Options{
		Home:         home,
		MaxBytes:     512,
		HeadLines:    0,
		HeadLinesSet: true,
		TailLines:    3,
		TailLinesSet: true,
		Label:        "no-head",
	})
	if err != nil {
		t.Fatalf("Process explicit zero head: %v", err)
	}
	if strings.Contains(resNoHead.Output, "LINE-001:") {
		t.Fatalf("explicit HeadLines=0 should omit head lines:\n%s", resNoHead.Output)
	}
	if !strings.Contains(resNoHead.Output, "LINE-078:") || !strings.Contains(resNoHead.Output, "LINE-080:") {
		t.Fatalf("explicit TailLines=3 missing tail lines:\n%s", resNoHead.Output)
	}
}

func TestProcessPermissionsAndFixedTimestampCollisionFree(t *testing.T) {
	home := t.TempDir()
	// 123456789 ns -> real 6-digit microseconds must be 123456 (NOT 456789).
	fixedNow := time.Date(2026, 12, 29, 17, 30, 0, 123456789, time.UTC)

	raw1 := []byte("PAYLOAD-ONE\n" + strings.Repeat("alpha-line-content\n", 40))
	raw2 := []byte("PAYLOAD-TWO\n" + strings.Repeat("beta-line-content\n", 40))

	res1, err := Process(raw1, Options{
		Home:     home,
		MaxBytes: 128,
		Label:    "burst",
		Now:      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("first Process: %v", err)
	}
	res2, err := Process(raw2, Options{
		Home:     home,
		MaxBytes: 128,
		Label:    "burst",
		Now:      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("second Process: %v", err)
	}
	if res1.DumpPath == res2.DumpPath {
		t.Fatalf("same fixed timestamp produced colliding dump paths: %q", res1.DumpPath)
	}

	nameRe := regexp.MustCompile(`^slim-20261229-173000-123456-[0-9a-f]{8}-burst\.log$`)
	for _, p := range []string{res1.DumpPath, res2.DumpPath} {
		if !nameRe.MatchString(filepath.Base(p)) {
			t.Fatalf("unexpected dump filename %q (want %s)", filepath.Base(p), nameRe.String())
		}
	}

	got1, err := os.ReadFile(res1.DumpPath)
	if err != nil || string(got1) != string(raw1) {
		t.Fatalf("first dump overwritten or corrupted: err=%v", err)
	}
	got2, err := os.ReadFile(res2.DumpPath)
	if err != nil || string(got2) != string(raw2) {
		t.Fatalf("second dump corrupted: err=%v", err)
	}

	if runtime.GOOS != "windows" {
		di, err := os.Stat(filepath.Join(home, "reports"))
		if err != nil {
			t.Fatalf("stat reports dir: %v", err)
		}
		if perm := di.Mode().Perm(); perm != 0o700 || perm&0o077 != 0 {
			t.Fatalf("reports dir perm = %04o, want 0700 (no group/other bits)", perm)
		}
		for _, p := range []string{res1.DumpPath, res2.DumpPath} {
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 || perm&0o077 != 0 {
				t.Fatalf("dump file %s perm = %04o, want 0600 (no group/other bits)", p, perm)
			}
		}
	}
}
