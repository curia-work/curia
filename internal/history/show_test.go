package history

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
)

func TestStoreShowDefaultSkipsProcessAndKeepsHighSignalSections(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewStore(home, config.Load(home))

	histDir := filepath.Join(home, "history", "2026-12")
	if err := os.MkdirAll(histDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rawProcess := strings.Repeat("verbose raw log line 0123456789abcdef\n", 80)
	doc := strings.Join([]string{
		"---",
		`date: "2026-12-30"`,
		`archived: "2026-12-30T15:00:00+08:00"`,
		`project: "/home/dev/github/curia"`,
		`worker: "uds-opt"`,
		`model: "gemini-3"`,
		`session: "sess-123"`,
		`status: "DONE"`,
		`files: ["internal/cli/worker_lifecycle.go", "internal/daemon/worker_uds.go"]`,
		`tags: ["curia", "perf"]`,
		`host: "gce-dev"`,
		"---",
		"",
		"## 任务",
		"落地 curia spawn 走 daemon UDS 优化",
		"详细背景：沙箱下失败率 92.6%，需要复用 PR #39 基础设施。",
		"",
		"## 用户决策",
		"无",
		"",
		"## 结果",
		"PR #41 已提交，UDS 代理 0 失败，单测全绿。",
		"",
		"## worker 决策",
		"- 选了 90s 服务端超时而非 45s，因为远程 SSH spawn 需 20-45s。",
		"",
		"## 待办",
		"- 等待独立复审合并 PR #41",
		"",
		"## 过程",
		"```",
		"=== 2026-12-30T14:00:00 worker→secretary",
		"## Fake Heading Inside Process Fence",
		rawProcess + "```",
		"",
		"完整 transcript：`claude --resume sess-123`",
		"",
	}, "\n")

	archivePath := filepath.Join(histDir, "2026-12-30-uds-opt.md")
	if err := os.WriteFile(archivePath, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.IndexAdd("2026-12/2026-12-30-uds-opt.md", "- 2026-12-30 · curia · uds-opt · DONE · UDS spawn optimization · #curia #perf", nil); err != nil {
		t.Fatal(err)
	}

	// Default mode: skips ## 过程 (including fenced ## heading), skips 「无」 ## 用户决策,
	// summarizes ## 任务 to first line, keeps key frontmatter + ## 结果 + ## worker 决策 + ## 待办.
	res, err := store.Show("2026-12/2026-12-30-uds-opt.md", ShowOptions{})
	if err != nil {
		t.Fatalf("Show failed: %v", err)
	}
	if !res.HadProcessSection || res.OmittedProcessBytes < 2000 {
		t.Fatalf("expected omitted process bytes > 2000, got had=%v bytes=%d", res.HadProcessSection, res.OmittedProcessBytes)
	}
	for _, want := range []string{
		"date: 2026-12-30",
		"worker: uds-opt",
		"status: DONE",
		"host: gce-dev",
		"files: internal/cli/worker_lifecycle.go, internal/daemon/worker_uds.go",
		"tags: curia, perf",
		"## 任务\n落地 curia spawn 走 daemon UDS 优化 …",
		"## 结果\nPR #41 已提交",
		"## worker 决策\n- 选了 90s 服务端超时",
		"## 待办\n- 等待独立复审合并 PR #41",
		"（已省略 ## 过程 ",
		"KB；需看原文加 --full）",
	} {
		if !strings.Contains(res.Content, want) {
			t.Fatalf("default output missing %q:\n%s", want, res.Content)
		}
	}
	for _, forbid := range []string{
		"archived:",
		"session:",
		"详细背景：沙箱下失败率",
		"## 用户决策",
		"verbose raw log line",
		"Fake Heading Inside Process Fence",
		"完整 transcript",
	} {
		if strings.Contains(res.Content, forbid) {
			t.Fatalf("default output unexpectedly contained %q:\n%s", forbid, res.Content)
		}
	}

	// --with-task keeps full multi-line task while still omitting ## 过程.
	withTask, err := store.Show("uds-opt", ShowOptions{WithTask: true})
	if err != nil {
		t.Fatalf("Show --with-task failed: %v", err)
	}
	if !strings.Contains(withTask.Content, "详细背景：沙箱下失败率 92.6%") {
		t.Fatalf("--with-task should keep full task:\n%s", withTask.Content)
	}
	if strings.Contains(withTask.Content, "verbose raw log line") {
		t.Fatalf("--with-task should still omit ## 过程:\n%s", withTask.Content)
	}

	// --full and --raw return complete original document.
	for _, opts := range []ShowOptions{{Full: true}, {Raw: true}} {
		fullRes, err := store.Show(archivePath, opts)
		if err != nil {
			t.Fatalf("Show(%+v) failed: %v", opts, err)
		}
		if fullRes.Content != doc {
			t.Fatalf("Show(%+v) did not match verbatim raw text", opts)
		}
	}
}

func TestStoreShowLookupVariantsAndNoProcessFile(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewStore(home, config.Load(home))

	dirNov := filepath.Join(home, "history", "2026-11")
	dirDec := filepath.Join(home, "history", "2026-12")
	for _, d := range []string{dirNov, dirDec} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	oldDoc := "---\ndate: \"2026-11-10\"\nworker: \"alpha\"\nstatus: \"DONE\"\n---\n\n## Result\nOld November alpha result.\n"
	newDoc := "---\ndate: \"2026-12-20\"\nworker: \"alpha\"\nstatus: \"DONE\"\n---\n\n## Task\nFix latency.\n\n## User decisions\n- Approved caching.\n\n## Result\nNew December alpha result.\n\n## Worker decisions\n- Used LRU cache.\n\n## To do\nnone\n"
	unindexedDoc := "---\ndate: \"2026-12-28\"\nworker: \"beta-special\"\nstatus: \"DONE\"\n---\n\n## Result\nUnindexed file without process section.\n"

	if err := os.WriteFile(filepath.Join(dirNov, "2026-11-10-alpha.md"), []byte(oldDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirDec, "2026-12-20-alpha.md"), []byte(newDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirDec, "2026-12-28-beta-special.md"), []byte(unindexedDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.IndexAdd("2026-11/2026-11-10-alpha.md", "- 2026-11-10 · repo · alpha · DONE · old · #t", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.IndexAdd("2026-12/2026-12-20-alpha.md", "- 2026-12-20 · repo · alpha · DONE · new · #t", nil); err != nil {
		t.Fatal(err)
	}

	// 1. Short worker name resolves to latest matching record (Dec, not Nov),
	//    keeps non-empty User decisions, skips "none" To do, and has no omitted footer because no ## Process.
	res, err := store.Show("alpha", ShowOptions{})
	if err != nil {
		t.Fatalf("Show alpha failed: %v", err)
	}
	if res.HadProcessSection {
		t.Fatalf("expected HadProcessSection=false for file without ## Process")
	}
	if !strings.Contains(res.Content, "New December alpha result.") || !strings.Contains(res.Content, "## User decisions\n- Approved caching.") {
		t.Fatalf("unexpected alpha output:\n%s", res.Content)
	}
	if strings.Contains(res.Content, "## To do") || strings.Contains(res.Content, "omitted") {
		t.Fatalf("expected empty/none To do and omitted notice absent:\n%s", res.Content)
	}

	// 2. Relative path without .md extension works.
	resOld, err := store.Show("2026-11/2026-11-10-alpha", ShowOptions{})
	if err != nil || !strings.Contains(resOld.Content, "Old November alpha result.") {
		t.Fatalf("relative path without .md failed: err=%v res=%+v", err, resOld)
	}

	// 3. Unindexed disk file lookup by suffix works.
	resUnindexed, err := store.Show("beta-special", ShowOptions{})
	if err != nil || !strings.Contains(resUnindexed.Content, "Unindexed file without process section.") {
		t.Fatalf("unindexed suffix lookup failed: err=%v res=%+v", err, resUnindexed)
	}

	// 4. English omitted notice has zero CJK characters.
	enWithProc := "---\ndate: \"2026-12-30\"\nworker: \"eng\"\nstatus: \"DONE\"\n---\n\n## Result\nDone.\n\n## Process\n```\nlogs\n```\n"
	rendered, omitted, had := store.FormatShow(enWithProc, ShowOptions{})
	if !had || omitted == 0 || !strings.Contains(rendered, "(omitted ## Process ") {
		t.Fatalf("unexpected English omitted notice: had=%v omitted=%d out=%q", had, omitted, rendered)
	}
	for _, r := range rendered {
		if r >= 0x4e00 && r <= 0x9fff {
			t.Fatalf("unexpected CJK rune in English history show output: %q", rendered)
		}
	}

	// 5. Missing record returns clear error.
	if _, err := store.Show("nonexistent-worker-xyz", ShowOptions{}); err == nil {
		t.Fatalf("expected error for missing history record")
	}
}

func TestStoreShowSecurityBoundaries(t *testing.T) {
	outer := t.TempDir()
	fakeUserHome := filepath.Join(outer, "userhome")
	home := filepath.Join(fakeUserHome, ".curia")
	outsideDir := filepath.Join(outer, "outside")
	cwdDir := filepath.Join(outer, "cwd")
	for _, d := range []string{
		filepath.Join(home, "history", "2026-12"),
		outsideDir,
		filepath.Join(cwdDir, "2026-12"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	configPath := filepath.Join(home, "config.json")
	if err := os.WriteFile(configPath, []byte(`{"language":"en","secret":"top-secret-config"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideSecret := filepath.Join(outsideDir, "secret.md")
	if err := os.WriteFile(outsideSecret, []byte("OUTSIDE_SECRET_TOKEN\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	userSecret := filepath.Join(fakeUserHome, "user-secret.md")
	if err := os.WriteFile(userSecret, []byte("USER_HOME_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	store := NewStore(home, config.Load(home))
	histDir := filepath.Join(home, "history")
	histMonth := filepath.Join(histDir, "2026-12")

	realArchive := filepath.Join(histMonth, "2026-12-30-alpha.md")
	realDoc := "---\ndate: \"2026-12-30\"\nworker: \"alpha\"\nstatus: \"DONE\"\n---\n\n## Result\nREAL_HISTORY_ALPHA\n"
	if err := os.WriteFile(realArchive, []byte(realDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.IndexAdd("2026-12/2026-12-30-alpha.md", "- 2026-12-30 · curia · alpha · DONE · real alpha · #sec", nil); err != nil {
		t.Fatal(err)
	}

	// Verify ~/.../history/... inside real history dir IS allowed.
	t.Setenv("HOME", fakeUserHome)
	tildeArchive := "~/.curia/history/2026-12/2026-12-30-alpha.md"
	if res, err := store.Show(tildeArchive, ShowOptions{}); err != nil || !strings.Contains(res.Content, "REAL_HISTORY_ALPHA") {
		t.Fatalf("expected ~/.../history/... inside history dir to succeed, got err=%v res=%+v", err, res)
	}

	// 1. Absolute path outside <home>/history/ must be rejected (config.json, /etc/passwd, ~/user-secret.md, outsideSecret).
	for _, ref := range []string{
		configPath,
		"/etc/passwd",
		outsideSecret,
		"~/user-secret.md",
		"~/.curia/config.json",
		"~",
		filepath.Join(home, "history-evil", "foo.md"),
	} {
		if res, err := store.Show(ref, ShowOptions{Full: true}); err == nil {
			t.Fatalf("expected out-of-bounds absolute path %q to fail, got content=%q", ref, res.Content)
		}
	}

	// 2. Relative path traversal (../../config.json, ../config.json, 2026-12/../../config.json) must be rejected.
	for _, ref := range []string{
		"../config.json",
		"../../config.json",
		"2026-12/../../config.json",
		"2026-12/../../../etc/passwd",
		"../outside/secret.md",
	} {
		if res, err := store.Show(ref, ShowOptions{Full: true}); err == nil {
			t.Fatalf("expected traversal path %q to fail, got content=%q", ref, res.Content)
		}
	}

	// 3. INDEX.md must never be returned (relative, nested, or absolute).
	for _, ref := range []string{
		"INDEX.md",
		"index.md",
		"2026-12/INDEX.md",
		filepath.Join(histDir, "INDEX.md"),
		filepath.Join(histMonth, "INDEX.md"),
	} {
		if res, err := store.Show(ref, ShowOptions{Full: true}); err == nil {
			t.Fatalf("expected INDEX.md reference %q to be rejected, got content=%q", ref, res.Content)
		}
	}

	// 4. CWD shadowing must NOT hijack worker lookup or allow arbitrary cwd-relative file reads.
	if err := os.WriteFile(filepath.Join(cwdDir, "alpha"), []byte("FAKE_CWD_ALPHA_SHADOW\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwdDir, "2026-12", "2026-12-30-alpha.md"), []byte("FAKE_CWD_REL_SHADOW\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwdDir, "local-secret.md"), []byte("CWD_ONLY_SECRET\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwdDir)

	resAlpha, err := store.Show("alpha", ShowOptions{})
	if err != nil {
		t.Fatalf("Show(alpha) with same-name cwd file failed: %v", err)
	}
	if !strings.Contains(resAlpha.Content, "REAL_HISTORY_ALPHA") || strings.Contains(resAlpha.Content, "FAKE_CWD") {
		t.Fatalf("Show(alpha) was shadowed by cwd file:\n%s", resAlpha.Content)
	}
	resRel, err := store.Show("2026-12/2026-12-30-alpha.md", ShowOptions{})
	if err != nil {
		t.Fatalf("Show(2026-12/2026-12-30-alpha.md) with same-name cwd file failed: %v", err)
	}
	if !strings.Contains(resRel.Content, "REAL_HISTORY_ALPHA") || strings.Contains(resRel.Content, "FAKE_CWD") {
		t.Fatalf("Show(rel) was shadowed by cwd file:\n%s", resRel.Content)
	}
	if resCwd, err := store.Show("local-secret.md", ShowOptions{Full: true}); err == nil {
		t.Fatalf("expected cwd-only file local-secret.md to be rejected, got %q", resCwd.Content)
	}

	// 5. Symlink escape inside <home>/history/ (leaf symlink to outside, intermediate symlink dir,
	//    and in-root symlink) must all be rejected via os.OpenRoot + O_NOFOLLOW.
	leafEscLink := filepath.Join(histMonth, "2026-12-30-sym-escape.md")
	if err := os.Symlink(outsideSecret, leafEscLink); err != nil {
		t.Fatal(err)
	}
	inRootLink := filepath.Join(histMonth, "2026-12-30-inroot-link.md")
	if err := os.Symlink(realArchive, inRootLink); err != nil {
		t.Fatal(err)
	}
	symMonthDir := filepath.Join(histDir, "2026-11")
	if err := os.Symlink(outsideDir, symMonthDir); err != nil {
		t.Fatal(err)
	}

	for _, ref := range []string{
		"2026-12/2026-12-30-sym-escape.md",
		leafEscLink,
		"sym-escape",
		"2026-12/2026-12-30-inroot-link.md",
		inRootLink,
		"2026-11/secret.md",
		filepath.Join(symMonthDir, "secret.md"),
	} {
		if res, err := store.Show(ref, ShowOptions{Full: true}); err == nil {
			t.Fatalf("expected symlink path %q to be rejected, got content=%q", ref, res.Content)
		}
	}

	// 6. Non-regular file (FIFO) inside <home>/history/ must NOT block and must be rejected.
	fifoPath := filepath.Join(histMonth, "2026-12-30-fifo-trap.md")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	fifoDone := make(chan error, 1)
	go func() {
		_, err := store.Show("2026-12/2026-12-30-fifo-trap.md", ShowOptions{Full: true})
		fifoDone <- err
	}()
	select {
	case err := <-fifoDone:
		if err == nil {
			t.Fatalf("expected FIFO file to be rejected")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("store.Show blocked on FIFO file!")
	}

	// 7. Oversized file (> MaxShowFileBytes) must be rejected without OOM.
	bigPath := filepath.Join(histMonth, "2026-12-30-huge.md")
	bf, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := bf.Truncate(MaxShowFileBytes + 1); err != nil {
		_ = bf.Close()
		t.Fatal(err)
	}
	_ = bf.Close()

	for _, ref := range []string{
		"2026-12/2026-12-30-huge.md",
		bigPath,
		"huge",
	} {
		if res, err := store.Show(ref, ShowOptions{Full: true}); err == nil {
			t.Fatalf("expected oversized file %q to be rejected, got len=%d", ref, len(res.Content))
		}
	}
}
