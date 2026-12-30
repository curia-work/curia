package worker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
)

func TestComposeSpawnTaskBriefFiles(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "rv-pr31.md")
	f2 := filepath.Join(dir, "extra-notes.md")
	if err := os.WriteFile(f1, []byte("# Review Report\n\nP1: Fix steps cache.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("## Extra\n\nRun full race tests.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Language: "zh"}

	t.Run("single_brief_file_only", func(t *testing.T) {
		full, sum, err := ComposeSpawnTask(cfg, "", []string{f1})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(full, "# Review Report") || !strings.Contains(full, "P1: Fix steps cache.") {
			t.Fatalf("unexpected full task: %q", full)
		}
		if sum != full {
			t.Fatalf("expected summary to equal short full task")
		}
	})

	t.Run("multiple_brief_files_merged_with_inline_note", func(t *testing.T) {
		full, _, err := ComposeSpawnTask(cfg, "按两份报告修复所有问题并提 PR。", []string{f1, f2})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.HasPrefix(full, "按两份报告修复所有问题并提 PR。") {
			t.Fatalf("expected inline note first, got %q", full)
		}
		if !strings.Contains(full, "## 附带任务书 1：rv-pr31.md") || !strings.Contains(full, "## 附带任务书 2：extra-notes.md") {
			t.Fatalf("expected clear numbered separator headings, got %q", full)
		}
		if !strings.Contains(full, "P1: Fix steps cache.") || !strings.Contains(full, "Run full race tests.") {
			t.Fatalf("expected both file contents merged, got %q", full)
		}
	})

	t.Run("validation_errors", func(t *testing.T) {
		// Missing file
		if _, _, err := ComposeSpawnTask(cfg, "", []string{filepath.Join(dir, "nope.md")}); err == nil {
			t.Fatalf("expected error for missing brief file")
		}
		// Directory instead of regular file
		if _, _, err := ComposeSpawnTask(cfg, "", []string{dir}); err == nil {
			t.Fatalf("expected error for directory brief file")
		}
		// Empty file
		emptyFile := filepath.Join(dir, "empty.md")
		if err := os.WriteFile(emptyFile, []byte("   \n\t\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ComposeSpawnTask(cfg, "", []string{emptyFile}); err == nil {
			t.Fatalf("expected error for empty brief file")
		}
		// Oversized file (> 512 KiB)
		bigFile := filepath.Join(dir, "huge.md")
		if err := os.WriteFile(bigFile, bytes.Repeat([]byte("a"), MaxBriefFileBytes+1), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ComposeSpawnTask(cfg, "", []string{bigFile}); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("expected too large error, got %v", err)
		}
	})
}

func TestSpawnLocalWithBriefFileAndStaleStepsCleanup(t *testing.T) {
	sb := newTestSandbox(t)
	workDir := filepath.Join(sb.Home, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	reportFile := filepath.Join(sb.Home, "reports", "rv-sample.md")
	if err := os.MkdirAll(filepath.Dir(reportFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportFile, []byte("# Review Findings\n\n- Fix P1 bug in remote inspector\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pre-create stale steps.json to verify fresh spawn clears it.
	wDir := filepath.Join(sb.Home, "workers", "fix-brief")
	if err := os.MkdirAll(wDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleSteps := filepath.Join(wDir, "steps.json")
	if err := os.WriteFile(staleSteps, []byte(`[{"status":"done","title":"old"}]`), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := sb.Mgr.Spawn(context.Background(), SpawnOptions{
		Name:       "fix-brief",
		Task:       "请按附件修复并跑全量测试",
		BriefFiles: []string{reportFile},
		Dir:        workDir,
		Agent:      "codex",
		NoWait:     true,
		SkipPrefly: true,
	})
	if err != nil {
		t.Fatalf("Spawn with --brief-file failed: %v", err)
	}
	if res.Name != "fix-brief" {
		t.Fatalf("unexpected result name: %+v", res)
	}
	initialRaw, err := os.ReadFile(filepath.Join(wDir, "initial.md"))
	if err != nil {
		t.Fatalf("read initial.md: %v", err)
	}
	initial := string(initialRaw)
	if !strings.Contains(initial, "请按附件修复并跑全量测试") || !strings.Contains(initial, "Fix P1 bug in remote inspector") {
		t.Fatalf("initial.md missing composed brief content: %q", initial)
	}
	if _, err := os.Stat(staleSteps); !os.IsNotExist(err) {
		t.Fatalf("expected stale steps.json to be removed on fresh spawn")
	}
}

func TestSpawnCanceledContextReturnsWithoutCreatingWindow(t *testing.T) {
	sb := newTestSandbox(t)
	workDir := filepath.Join(sb.Home, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := sb.Mgr.Spawn(ctx, SpawnOptions{
			Name:       "ctx-canceled-w",
			Task:       "should not launch",
			Dir:        workDir,
			Agent:      "codex",
			NoWait:     true,
			SkipPrefly: true,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got res=%+v err=%v", res, err)
		}
		if w, _ := sb.Mgr.Registry.Lookup("ctx-canceled-w", false); w != nil {
			t.Fatalf("canceled spawn should not register worker: %+v", w)
		}
		if _, statErr := os.Stat(filepath.Join(sb.Home, "workers", "ctx-canceled-w", "initial.md")); !os.IsNotExist(statErr) {
			t.Fatalf("canceled spawn should not write initial.md")
		}
	})

	t.Run("deadline_exceeded", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		res, err := sb.Mgr.Spawn(ctx, SpawnOptions{
			Name:       "ctx-expired-w",
			Task:       "should not launch",
			Dir:        workDir,
			Agent:      "codex",
			NoWait:     true,
			SkipPrefly: true,
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got res=%+v err=%v", res, err)
		}
		if w, _ := sb.Mgr.Registry.Lookup("ctx-expired-w", false); w != nil {
			t.Fatalf("expired spawn should not register worker: %+v", w)
		}
	})
}
