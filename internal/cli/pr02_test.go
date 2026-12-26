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
	"time"
)

func TestNativeHistoryCLIContracts(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	env := makeZeroPythonEnv(t, home)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	hist := filepath.Join(home, "history")
	if err := os.MkdirAll(filepath.Join(hist, "2026-10"), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := strings.Join([]string{
		"# curia 历史索引",
		"",
		"- 2026-10-20 · alert-atlas · badpod-a · DONE · BadPod migration P99 analysis · #badpod #p99 → 2026-10/2026-10-20-badpod-a.md",
		"- 2026-11-05 · alert-atlas · rv100 · DONE · Review BadPod MR !100 · #badpod #review → 2026-11/2026-11-05-rv100.md",
		"- 2026-11-06 · cmux · del1 · DONE · 为 boss：delegated BadPod check · #badpod #delegated → 2026-11/2026-11-06-del1.md",
		"- 2026-12-15 · cmux · hist-w · DONE · Slim history index and search CLI · #curia #history → 2026-12/2026-12-15-hist-w.md",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(hist, "INDEX.md"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "PYTHON_FORBIDDEN") {
			t.Fatalf("command %v unexpectedly invoked Python: %s", args, string(out))
		}
		return string(out), err
	}

	// 1. Legacy fallback search before reindex
	out, err := run("history", "search", "badpod")
	if err != nil {
		t.Fatalf("history search failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "命中 3 条") || strings.Index(out, "del1") >= strings.Index(out, "rv100") {
		t.Fatalf("unexpected search output:\n%s", out)
	}

	// 2. Reindex JSON + idempotency
	out, err = run("history", "reindex", "--json")
	if err != nil {
		t.Fatalf("history reindex --json failed: %v\n%s", err, out)
	}
	var re1 map[string]any
	if err := json.Unmarshal([]byte(out), &re1); err != nil {
		t.Fatalf("invalid reindex JSON: %v\n%s", err, out)
	}
	if re1["total"].(float64) != 4 || re1["hot_count"].(float64) != 3 || re1["backup"] == nil {
		t.Fatalf("unexpected reindex result: %+v", re1)
	}

	out2, err := run("history", "reindex", "--json")
	if err != nil {
		t.Fatalf("second reindex failed: %v\n%s", err, out2)
	}
	var re2 map[string]any
	_ = json.Unmarshal([]byte(out2), &re2)
	if re2["changed_files"].(float64) != 0 || re2["backup"] != nil {
		t.Fatalf("second reindex not idempotent: %+v", re2)
	}

	// 3. Repeatable --tag, --limit, --no-delegated, --no-review, --json
	out, err = run("history", "search", "--tag", "#badpod", "--tag", "review", "--json")
	if err != nil {
		t.Fatalf("repeatable --tag search failed: %v\n%s", err, out)
	}
	var sRes struct {
		Total   int              `json:"total"`
		Shown   int              `json:"shown"`
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal([]byte(out), &sRes); err != nil || sRes.Total != 1 || sRes.Entries[0]["worker"] != "rv100" {
		t.Fatalf("unexpected repeatable tag JSON: err=%v res=%+v raw=%s", err, sRes, out)
	}

	out, err = run("history", "search", "badpod", "--limit", "1")
	if err != nil || !strings.Contains(out, "命中 3 条（显示最新 1 条）") || !strings.Contains(out, "其余 2 条略") {
		t.Fatalf("unexpected limited search output: err=%v out=%s", err, out)
	}

	// 4. Tail chronological order + count=0 returns all + negative values rejected
	out, err = run("history", "tail", "2", "--no-delegated", "--json")
	if err != nil {
		t.Fatalf("history tail failed: %v\n%s", err, out)
	}
	var tRes struct {
		Total   int              `json:"total"`
		Shown   int              `json:"shown"`
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal([]byte(out), &tRes); err != nil || tRes.Shown != 2 || tRes.Entries[0]["worker"] != "rv100" || tRes.Entries[1]["worker"] != "hist-w" {
		t.Fatalf("unexpected tail JSON: err=%v res=%+v", err, tRes)
	}

	out, err = run("history", "tail", "0", "--json")
	if err != nil {
		t.Fatalf("history tail 0 failed: %v\n%s", err, out)
	}
	_ = json.Unmarshal([]byte(out), &tRes)
	if tRes.Shown != 4 {
		t.Fatalf("history tail 0 expected 4 entries, got %d", tRes.Shown)
	}

	for _, bad := range [][]string{
		{"history", "search", "--limit", "-1"},
		{"history", "tail", "-1"},
		{"history", "search", "--month", "2026-13"},
		{"history", "tail", "--month", "bad"},
	} {
		out, err := run(bad...)
		if err == nil {
			t.Fatalf("expected non-zero exit for %v, got output: %s", bad, out)
		}
	}

	// 5. English output contains zero CJK characters (excluding the Chinese-summary delegated fixture).
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, cmdArgs := range [][]string{
		{"history", "search", "badpod", "--no-delegated"},
		{"history", "tail", "2", "--no-delegated"},
		{"history", "reindex", "--no-backup"},
	} {
		out, err := run(cmdArgs...)
		if err != nil {
			t.Fatalf("en %v failed: %v\n%s", cmdArgs, err, out)
		}
		for _, r := range out {
			if r >= 0x4e00 && r <= 0x9fff {
				t.Fatalf("unexpected CJK char in English %v output:\n%s", cmdArgs, out)
			}
		}
	}
}

func TestNativeInsightsAndLessonCLIContracts(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	env := makeZeroPythonEnv(t, home)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "PYTHON_FORBIDDEN") {
			t.Fatalf("command %v unexpectedly invoked Python: %s", args, string(out))
		}
		return string(out), err
	}

	// 1. curia lesson creates lessons.md and inserts above ## 已处理
	out, err := run("lesson", "spawn", "no worktree", "并行改同仓必须开独立 worktree")
	if err != nil || strings.TrimSpace(out) != "noted" {
		t.Fatalf("curia lesson failed: err=%v out=%q", err, out)
	}
	lessonsPath := filepath.Join(home, "lessons.md")
	b, err := os.ReadFile(lessonsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "· spawn · no worktree · 「并行改同仓必须开独立 worktree」") {
		t.Fatalf("unexpected lessons.md content:\n%s", string(b))
	}

	// Add ## 已处理 section and verify new lesson is inserted ABOVE it.
	if err := os.WriteFile(lessonsPath, append(b, []byte("\n## 已处理\n\n- 2026-12-01 · old · done · 「old」\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = run("lesson", "route", "wrong worker", "不要发错给前端")
	if err != nil || strings.TrimSpace(out) != "noted" {
		t.Fatalf("second curia lesson failed: err=%v out=%q", err, out)
	}
	b2, _ := os.ReadFile(lessonsPath)
	text2 := string(b2)
	if strings.Index(text2, "不要发错给前端") >= strings.Index(text2, "## 已处理") {
		t.Fatalf("new lesson was not inserted above ## 已处理:\n%s", text2)
	}

	// English lessons.md inserts above ## Done with ASCII double quotes.
	homeEn := t.TempDir()
	_ = os.WriteFile(filepath.Join(homeEn, "config.json"), []byte(`{"language":"en"}`), 0o644)
	_ = os.WriteFile(filepath.Join(homeEn, "lessons.md"), []byte("# Lessons\n\n## Done\n\n- old\n"), 0o644)
	cmdEn := exec.Command(bin, "lesson", "push", "noisy", "Never send empty pings")
	cmdEn.Env = makeZeroPythonEnv(t, homeEn)
	if enOut, err := cmdEn.CombinedOutput(); err != nil || strings.TrimSpace(string(enOut)) != "noted" {
		t.Fatalf("english lesson failed: err=%v out=%q", err, string(enOut))
	}
	enBytes, _ := os.ReadFile(filepath.Join(homeEn, "lessons.md"))
	enText := string(enBytes)
	if !strings.Contains(enText, `· push · noisy · "Never send empty pings"`) || strings.Index(enText, "Never send empty pings") >= strings.Index(enText, "## Done") {
		t.Fatalf("unexpected english lessons.md:\n%s", enText)
	}

	// 2. curia insights --json & human output
	out, err = run("insights", "--json")
	if err != nil {
		t.Fatalf("curia insights --json failed: %v\n%s", err, out)
	}
	var ins map[string]any
	if err := json.Unmarshal([]byte(out), &ins); err != nil {
		t.Fatalf("invalid insights JSON: %v\n%s", err, out)
	}
	prof := ins["profile"].(map[string]any)
	cats := prof["top_correction_categories"].([]any)
	if len(cats) < 2 {
		t.Fatalf("expected lesson categories in insights JSON, got %+v", cats)
	}
	if _, err := os.Stat(filepath.Join(home, "profile", "communication_profile.json")); err != nil {
		t.Fatalf("communication_profile.json not persisted: %v", err)
	}

	outHuman, err := run("insights")
	if err != nil {
		t.Fatalf("curia insights failed: %v\n%s", err, outHuman)
	}
	if !strings.Contains(outHuman, "用户沟通画像与注意力洞察") || !strings.Contains(outHuman, "画像 JSON：") {
		t.Fatalf("unexpected human insights output:\n%s", outHuman)
	}
}

func TestResurrectHookRewriteAndCheck(t *testing.T) {
	tmp := t.TempDir()
	procRoot := filepath.Join(tmp, "proc")
	homeDir := filepath.Join(tmp, "home")
	logPath := filepath.Join(tmp, "resurrect.log")

	mkProc := func(pid, ppid int, comm string, cmdline []string, env map[string]string) string {
		pdir := filepath.Join(procRoot, fmt.Sprintf("%d", pid))
		if err := os.MkdirAll(filepath.Join(pdir, "fd"), 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(pdir, "stat"), []byte(fmt.Sprintf("%d (%s) S %d 1 1\n", pid, comm, ppid)), 0o644)
		_ = os.WriteFile(filepath.Join(pdir, "comm"), []byte(comm+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(pdir, "cmdline"), []byte(strings.Join(cmdline, "\x00")+"\x00"), 0o644)
		var envParts []string
		for k, v := range env {
			envParts = append(envParts, k+"="+v)
		}
		_ = os.WriteFile(filepath.Join(pdir, "environ"), []byte(strings.Join(envParts, "\x00")), 0o644)
		return pdir
	}

	claudeUUID := "11111111-2222-3333-4444-555555555555"
	cursorUUID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	codexUUID := "99999999-8888-7777-6666-555555555555"

	// Pane 100 (zsh) -> child 101 (claude with session json)
	mkProc(100, 1, "zsh", []string{"zsh"}, nil)
	mkProc(101, 100, "claude", []string{"/usr/bin/claude"}, nil)
	claudeSessDir := filepath.Join(homeDir, ".claude", "sessions")
	_ = os.MkdirAll(claudeSessDir, 0o755)
	_ = os.WriteFile(filepath.Join(claudeSessDir, "101.json"), []byte(fmt.Sprintf(`{"sessionId":%q}`, claudeUUID)), 0o644)

	// Pane 200 (zsh) -> child 201 (cursor agent with store.db fd symlink)
	mkProc(200, 1, "zsh", []string{"zsh"}, nil)
	p201 := mkProc(201, 200, "node", []string{"node", "cursor"}, map[string]string{"CURSOR_INVOKED_AS": "agent"})
	storePath := filepath.Join(tmp, ".cursor", "chats", cursorUUID, "store.db")
	_ = os.MkdirAll(filepath.Dir(storePath), 0o755)
	_ = os.WriteFile(storePath, []byte("db"), 0o644)
	_ = os.Symlink(storePath, filepath.Join(p201, "fd", "7"))

	// Pane 300 (zsh) -> child 301 (codex with fd containing UUID)
	mkProc(300, 1, "zsh", []string{"zsh"}, nil)
	p301 := mkProc(301, 300, "codex", []string{"/usr/bin/codex"}, nil)
	codexRollout := filepath.Join(tmp, ".codex", "sessions", "rollout-"+codexUUID+".jsonl")
	_ = os.MkdirAll(filepath.Dir(codexRollout), 0o755)
	_ = os.WriteFile(codexRollout, []byte("{}\n"), 0o644)
	_ = os.Symlink(codexRollout, filepath.Join(p301, "fd", "8"))

	var outBuf bytes.Buffer
	runner := &resurrectRunner{
		procRoot: procRoot,
		homeDir:  homeDir,
		logPath:  logPath,
		listPanes: func() (string, error) {
			return strings.Join([]string{
				"work\t0\t0\t100",
				"work\t1\t0\t200",
				"work\t2\t0\t300",
				"curia\t0\t0\t999",
			}, "\n") + "\n", nil
		},
		listSessions: func() (string, error) {
			return "work\t0\ncuria\t1\n", nil
		},
		stdout: &outBuf,
		now:    func() time.Time { return time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC) },
	}

	// Test --check
	if err := runner.check(); err != nil {
		t.Fatal(err)
	}
	checkOut := outBuf.String()
	for _, want := range []string{
		"curia:0.0\t(not saved: @resurrect-skip)",
		"work:0.0\tclaude --resume " + claudeUUID,
		"work:1.0\tagent --resume " + cursorUUID,
		"work:2.0\tcodex resume " + codexUUID,
	} {
		if !strings.Contains(checkOut, want) {
			t.Fatalf("check output missing %q:\n%s", want, checkOut)
		}
	}

	// Test rewrite
	saveFile := filepath.Join(tmp, "tmux_resurrect.txt")
	saveData := strings.Join([]string{
		"pane\twork\t0\t1\t:*\t0\t/tmp\t1\tclaude\t:\t:claude",
		"pane\twork\t1\t0\t:-\t0\t/tmp\t1\tagent\t:\t:agent",
		"pane\twork\t2\t0\t:\t0\t/tmp\t1\tcodex\t:\t:codex",
		"pane\tcuria\t0\t1\t:*\t0\t/tmp\t1\tcuria\t:\t:curia",
		"window\tcuria\t0\tsec\t1\t:*\tlayout",
		"state\tcuria\twork",
	}, "\n") + "\n"
	if err := os.WriteFile(saveFile, []byte(saveData), 0o644); err != nil {
		t.Fatal(err)
	}

	changes, err := runner.rewrite(saveFile)
	if err != nil {
		t.Fatal(err)
	}
	if changes != 3 {
		t.Fatalf("expected 3 rewritten panes, got %d", changes)
	}
	rewrittenBytes, _ := os.ReadFile(saveFile)
	rewritten := string(rewrittenBytes)
	if strings.Contains(rewritten, "pane\tcuria") || strings.Contains(rewritten, "window\tcuria") {
		t.Fatalf("@resurrect-skip session lines were not dropped:\n%s", rewritten)
	}
	if !strings.Contains(rewritten, "state\t\twork\n") {
		t.Fatalf("state line did not clear skipped session:\n%s", rewritten)
	}
	for _, want := range []string{
		":claude --resume " + claudeUUID,
		":agent --resume " + cursorUUID,
		":codex resume " + codexUUID,
	} {
		if !strings.Contains(rewritten, want) {
			t.Fatalf("rewritten save file missing %q:\n%s", want, rewritten)
		}
	}
}

func TestResurrectHookPipeFormatWithPipeInSessionName(t *testing.T) {
	tmp := t.TempDir()
	procRoot := filepath.Join(tmp, "proc")
	homeDir := filepath.Join(tmp, "home")
	logPath := filepath.Join(tmp, "resurrect.log")

	mkProc := func(pid, ppid int, comm string, cmdline []string) {
		pdir := filepath.Join(procRoot, fmt.Sprintf("%d", pid))
		_ = os.MkdirAll(filepath.Join(pdir, "fd"), 0o755)
		stat := fmt.Sprintf("%d (%s) S %d 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 1 0 0", pid, comm, ppid)
		_ = os.WriteFile(filepath.Join(pdir, "stat"), []byte(stat), 0o644)
		var buf bytes.Buffer
		for _, a := range cmdline {
			buf.WriteString(a)
			buf.WriteByte(0)
		}
		_ = os.WriteFile(filepath.Join(pdir, "cmdline"), buf.Bytes(), 0o644)
	}

	claudeUUID := "aaaa1111-2222-3333-4444-555566667777"
	mkProc(100, 1, "bash", []string{"bash"})
	mkProc(101, 100, "claude", []string{"claude", "--resume", claudeUUID})

	var outBuf bytes.Buffer
	runner := &resurrectRunner{
		procRoot: procRoot,
		homeDir:  homeDir,
		logPath:  logPath,
		listPanes: func() (string, error) {
			// Pipe format: window_index|pane_index|pane_pid|session_name (including '|' in session names!)
			return strings.Join([]string{
				"0|0|100|work|dev",
				"0|0|200|work",
				"0|0|999|curia|skip",
			}, "\n") + "\n", nil
		},
		listSessions: func() (string, error) {
			// Pipe format: @resurrect-skip|session_name
			return strings.Join([]string{
				"0|work|dev",
				"|work",
				"on|curia|skip",
			}, "\n") + "\n", nil
		},
		stdout: &outBuf,
		now:    func() time.Time { return time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC) },
	}

	panes, err := runner.paneIndex()
	if err != nil {
		t.Fatalf("paneIndex failed: %v", err)
	}
	if panes[paneKey{session: "work|dev", window: "0", pane: "0"}] != 100 {
		t.Fatalf("expected work|dev pane 0.0 -> pid 100, got %+v", panes)
	}
	if panes[paneKey{session: "work", window: "0", pane: "0"}] != 200 {
		t.Fatalf("expected work pane 0.0 -> pid 200, got %+v", panes)
	}

	skipped, err := runner.skippedSessions()
	if err != nil {
		t.Fatalf("skippedSessions failed: %v", err)
	}
	if !skipped["curia|skip"] {
		t.Fatalf("expected curia|skip to be skipped, got %+v", skipped)
	}
	if skipped["work"] || skipped["work|dev"] {
		t.Fatalf("must not falsely skip work or work|dev when session name contains '|', got %+v", skipped)
	}

	saveFile := filepath.Join(tmp, "tmux_resurrect_pipe.txt")
	saveData := strings.Join([]string{
		"pane\twork|dev\t0\t1\t:*\t0\t/tmp\t1\tclaude\t:\t:claude",
		"pane\twork\t0\t1\t:*\t0\t/tmp\t1\tzsh\t:\t:zsh",
		"pane\tcuria|skip\t0\t1\t:*\t0\t/tmp\t1\tcuria\t:\t:curia",
		"window\tcuria|skip\t0\tsec\t1\t:*\tlayout",
		"state\tcuria|skip\twork|dev",
	}, "\n") + "\n"
	if err := os.WriteFile(saveFile, []byte(saveData), 0o644); err != nil {
		t.Fatal(err)
	}

	changes, err := runner.rewrite(saveFile)
	if err != nil {
		t.Fatalf("rewrite failed: %v", err)
	}
	if changes != 1 {
		t.Fatalf("expected 1 rewritten pane (work|dev), got %d", changes)
	}
	rewrittenBytes, _ := os.ReadFile(saveFile)
	rewritten := string(rewrittenBytes)
	if !strings.Contains(rewritten, "pane\twork|dev\t") || !strings.Contains(rewritten, ":claude --resume "+claudeUUID) {
		t.Fatalf("work|dev pane was not rewritten properly:\n%s", rewritten)
	}
	if !strings.Contains(rewritten, "pane\twork\t") {
		t.Fatalf("unrelated session 'work' was mistakenly dropped:\n%s", rewritten)
	}
	if strings.Contains(rewritten, "pane\tcuria|skip") || strings.Contains(rewritten, "window\tcuria|skip") {
		t.Fatalf("skipped session curia|skip lines were not dropped:\n%s", rewritten)
	}
	if !strings.Contains(rewritten, "state\t\twork|dev\n") {
		t.Fatalf("state line did not preserve work|dev:\n%s", rewritten)
	}
}
