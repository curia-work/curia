package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeHistoryShowCLIContracts(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	env := makeZeroPythonEnv(t, home)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	histMonth := filepath.Join(home, "history", "2026-12")
	if err := os.MkdirAll(histMonth, 0o755); err != nil {
		t.Fatal(err)
	}
	idx := "# curia 历史索引（2026-12）\n\n- 2026-12-30 · curia · spawn-opt · DONE · UDS spawn optimization · #curia #uds → 2026-12/2026-12-30-spawn-opt.md\n"
	if err := os.WriteFile(filepath.Join(histMonth, "INDEX.md"), []byte(idx), 0o644); err != nil {
		t.Fatal(err)
	}

	doc := strings.Join([]string{
		"---",
		`date: "2026-12-30"`,
		`worker: "spawn-opt"`,
		`status: "DONE"`,
		`files: ["internal/daemon/worker_uds.go"]`,
		`tags: ["curia", "uds"]`,
		"---",
		"",
		"## 任务",
		"实现 spawn UDS 代理",
		"补充第二行背景说明。",
		"",
		"## 用户决策",
		"无",
		"",
		"## 结果",
		"已落地并通过 4/4 CI。",
		"",
		"## worker 决策",
		"选了 90s 超时而非 45s，因为远程 SSH spawn 需 20-45s。",
		"",
		"## 待办",
		"无",
		"",
		"## 过程",
		"```",
		strings.Repeat("raw process log line\n", 60) + "```",
		"",
	}, "\n")
	archivePath := filepath.Join(histMonth, "2026-12-30-spawn-opt.md")
	if err := os.WriteFile(archivePath, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. Default `curia history show` by worker name skips ## 过程 and empty sections.
	out, err := run("history", "show", "spawn-opt")
	if err != nil {
		t.Fatalf("history show failed: %v\n%s", err, out)
	}
	for _, want := range []string{
		"worker: spawn-opt",
		"## 任务\n实现 spawn UDS 代理 …",
		"## 结果\n已落地并通过 4/4 CI。",
		"## worker 决策\n选了 90s 超时",
		"（已省略 ## 过程 ",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("history show output missing %q:\n%s", want, out)
		}
	}
	for _, forbid := range []string{"raw process log line", "补充第二行背景说明", "## 用户决策", "## 待办"} {
		if strings.Contains(out, forbid) {
			t.Fatalf("history show output should not contain %q:\n%s", forbid, out)
		}
	}

	// 2. `--with-task` includes full task.
	outTask, err := run("history", "show", "2026-12/2026-12-30-spawn-opt.md", "--with-task")
	if err != nil || !strings.Contains(outTask, "补充第二行背景说明") || strings.Contains(outTask, "raw process log line") {
		t.Fatalf("history show --with-task unexpected: err=%v out=%s", err, outTask)
	}

	// 3. `--full` and `--raw` include full process log.
	for _, flag := range []string{"--full", "--raw"} {
		outFull, err := run("history", "show", archivePath, flag)
		if err != nil || !strings.Contains(outFull, "raw process log line") || !strings.Contains(outFull, "## 过程") {
			t.Fatalf("history show %s unexpected: err=%v out=%s", flag, err, outFull)
		}
	}

	// 4. `history search` and `history tail` include `curia history show` tip.
	outSearch, err := run("history", "search", "spawn-opt")
	if err != nil || !strings.Contains(outSearch, "curia history show") {
		t.Fatalf("expected history search tip mentioning curia history show: err=%v out=%s", err, outSearch)
	}
	outTail, err := run("history", "tail", "5")
	if err != nil || !strings.Contains(outTail, "curia history show") {
		t.Fatalf("expected history tail tip mentioning curia history show: err=%v out=%s", err, outTail)
	}

	// 5. Missing target exits non-zero.
	if outMissing, err := run("history", "show", "does-not-exist"); err == nil {
		t.Fatalf("expected non-zero exit for missing record, got: %s", outMissing)
	}
}
