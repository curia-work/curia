package simagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/ptyhost"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/tui"
)

func TestParseAndFormatBatchReview(t *testing.T) {
	curiaFmt := "[curia 划词批注回复 · 共 3 处]\n\n" +
		"### 批注 #1 · 节「1. Control Plane」\n" +
		"> Single-connection tmux -CC bridge\n" +
		"请补充断线重连策略\n\n" +
		"### 批注 #2 · 节「2. Transcript Pipeline」\n" +
		"> Incremental byte-offset JSONL reader\n" +
		"明确半行保护机制\n\n" +
		"### 批注 #3 · 节「3. Security Model」\n" +
		"> Loopback-only HTTP/WS daemon\n" +
		"列出 Origin 校验规则\n\n" +
		"### 总体补充\n一轮内合并落实\n"

	parsed := ParseBatchReviewMessage(curiaFmt)
	if parsed == nil {
		t.Fatal("expected parsed batch review, got nil")
	}
	if len(parsed.Items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(parsed.Items))
	}
	if !strings.Contains(parsed.Items[0].Quote, "Single-connection tmux -CC bridge") {
		t.Fatalf("unexpected quote[0]: %q", parsed.Items[0].Quote)
	}
	if !strings.Contains(parsed.Items[0].Comment, "断线重连") {
		t.Fatalf("unexpected comment[0]: %q", parsed.Items[0].Comment)
	}
	if parsed.SummaryNote != "一轮内合并落实" {
		t.Fatalf("unexpected summary: %q", parsed.SummaryNote)
	}

	reply := FormatBatchReviewReply(parsed)
	for _, want := range []string{"#1", "#2", "#3", "断线重连", "半行保护", "Origin", "一轮内合并落实", "APPLIED_REVIEW_ITEMS = [1, 2, 3]"} {
		if !strings.Contains(reply, want) {
			t.Errorf("reply missing %q:\n%s", want, reply)
		}
	}

	// Spilled file pointer support
	spillPath := filepath.Join(t.TempDir(), "bundle.md")
	if err := os.WriteFile(spillPath, []byte(curiaFmt), 0o644); err != nil {
		t.Fatal(err)
	}
	spilled := ParseBatchReviewMessage("[BatchReview b1]\n已落盘至：`" + spillPath + "`")
	if spilled == nil || len(spilled.Items) != 3 {
		t.Fatalf("expected spilled batch review to parse 3 items, got %+v", spilled)
	}
}

func TestSanitizeEnvAndValidation(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"TMUX=/tmp/tmux-1001/default,123,0",
		"TMUX_PANE=%1",
		"TMUX_TMPDIR=/tmp/custom-isolated",
		"ANTIGRAVITY_CONVERSATION_ID=conv-1",
		"CURIA_HOME=/tmp/curia",
		"CLAUDE_CODE_FOO=bar",
		"AGY_DATA_DIR=/tmp/agy",
		"CODEX_HOME=/tmp/codex",
		"OPENAI_API_KEY=sk-secret",
		"ANTHROPIC_API_KEY=sk-ant-secret",
	}
	cleaned := SanitizeEnv(base, map[string]string{"CURIA_HOME": "/tmp/override"})
	m := map[string]string{}
	for _, kv := range cleaned {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	if m["TMUX_TMPDIR"] != "/tmp/custom-isolated" {
		t.Fatalf("expected TMUX_TMPDIR preserved, got %q", m["TMUX_TMPDIR"])
	}
	if m["CURIA_HOME"] != "/tmp/override" {
		t.Fatalf("expected CURIA_HOME override, got %q", m["CURIA_HOME"])
	}
	for _, scrubbed := range []string{"TMUX", "TMUX_PANE", "ANTIGRAVITY_CONVERSATION_ID", "CLAUDE_CODE_FOO", "AGY_DATA_DIR", "CODEX_HOME", "OPENAI_API_KEY", "ANTHROPIC_API_KEY"} {
		if _, ok := m[scrubbed]; ok {
			t.Errorf("expected %s to be scrubbed", scrubbed)
		}
	}

	for _, bad := range []string{"", "../escape", "foo/bar", "a..b", "-dash", ".dot", "has space", "a;b", strings.Repeat("a", 129)} {
		if err := ValidateSocketName(bad); err == nil {
			t.Errorf("expected ValidateSocketName(%q) to fail", bad)
		}
	}
	for _, good := range []string{"a", "curia-sim_1.0", strings.Repeat("a", 128)} {
		if err := ValidateSocketName(good); err != nil {
			t.Errorf("expected ValidateSocketName(%q) to pass: %v", good, err)
		}
	}
	for _, bad := range []string{"", "1BAD", "FOO;id", "A=B", "A-B", "$(id)"} {
		if err := ValidateEnvKey(bad); err == nil {
			t.Errorf("expected ValidateEnvKey(%q) to fail", bad)
		}
	}
}

func TestParseCLIArgsAllEngines(t *testing.T) {
	// 1. argv[0] == claude with --resume, --settings, --model, --rc
	cfg, help, err := ParseCLIArgs([]string{
		"/tmp/bin/claude",
		"--dangerously-skip-permissions",
		"--model", "claude-sonnet-4-6",
		"--resume", "cc-res-123",
		"--settings", "/tmp/settings.json",
		"--append-system-prompt", "worker rules",
		"--rc",
		"-p",
		"fix the bug",
	})
	if err != nil || help {
		t.Fatalf("claude parse failed: help=%v err=%v", help, err)
	}
	if cfg.Engine != "claude" || cfg.Model != "claude-sonnet-4-6" || cfg.SessionID != "cc-res-123" ||
		cfg.SettingsFile != "/tmp/settings.json" || !cfg.RCMode || !cfg.PrintMode || cfg.Task != "fix the bug" {
		t.Fatalf("unexpected claude cfg: %+v", cfg)
	}

	// 2. argv[0] == codex with `resume <sid>` + `-m` + `--cd`
	cfg, _, err = ParseCLIArgs([]string{"codex", "resume", "cdx-999", "-m", "gpt-5.4", "-c", "approval=never", "--cd", "/tmp/w"})
	if err != nil {
		t.Fatalf("codex parse failed: %v", err)
	}
	if cfg.Engine != "codex" || cfg.SessionID != "cdx-999" || cfg.Model != "gpt-5.4" || cfg.WorkDir != "/tmp/w" {
		t.Fatalf("unexpected codex cfg: %+v", cfg)
	}

	// 3. argv[0] == agy with --resume & --yolo
	cfg, _, err = ParseCLIArgs([]string{"agy", "--resume", "agy-conv-7", "--yolo", "--model", "gemini-4-neon-high"})
	if err != nil {
		t.Fatalf("agy parse failed: %v", err)
	}
	if cfg.Engine != "agy" || cfg.SessionID != "agy-conv-7" || cfg.Model != "gemini-4-neon-high" {
		t.Fatalf("unexpected agy cfg: %+v", cfg)
	}

	// 4. argv[0] == agent (cursor) with --list-models
	cfg, _, err = ParseCLIArgs([]string{"agent", "--list-models"})
	if err != nil {
		t.Fatalf("agent parse failed: %v", err)
	}
	if cfg.Engine != "cursor" || !cfg.ListModels {
		t.Fatalf("unexpected agent cfg: %+v", cfg)
	}
}

func TestSimulatorTUIProjectionAndTranscriptAlignment(t *testing.T) {
	proj := tui.NewProjector()
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	_ = os.MkdirAll(workDir, 0o755)

	for _, engine := range ValidEngines {
		t.Run("normal_"+engine, func(t *testing.T) {
			var out bytes.Buffer
			sid := "unit-" + engine + "-1"
			sim, err := NewSimulator(Config{
				Engine:         engine,
				Scenario:       "normal_lifecycle",
				SessionID:      sid,
				WorkDir:        workDir,
				StateDir:       filepath.Join(root, "state"),
				ClaudeDir:      filepath.Join(root, "claude"),
				AgyDir:         filepath.Join(root, "agy"),
				CodexDir:       filepath.Join(root, "codex"),
				StepDelay:      0,
				NonInteractive: true,
			}, strings.NewReader(""), &out)
			if err != nil {
				t.Fatalf("NewSimulator(%s): %v", engine, err)
			}
			if rc := sim.Run(context.Background()); rc != 0 {
				t.Fatalf("Run(%s) returned %d", engine, rc)
			}

			// Extract final rendered frame (split on header or check last lines)
			st := proj.Project(out.String(), engine)
			if st.Status != "idle" {
				t.Fatalf("%s final projected status=%q want idle; screen:\n%s", engine, st.Status, out.String())
			}
			if st.HasUserDraft {
				t.Fatalf("%s dim/gray ghost placeholder misclassified as user draft: %q", engine, st.UserDraftText)
			}

			// Verify transcript parsing via internal/transcript.Streamer
			if engine != "cursor" {
				streamer := transcript.NewStreamer(transcript.StreamerOptions{
					StateDir:  filepath.Join(root, "state"),
					ClaudeDir: filepath.Join(root, "claude"),
					AgyDir:    filepath.Join(root, "agy"),
					CodexDir:  filepath.Join(root, "codex"),
				})
				res, err := streamer.ReadTurns(engine, sid, transcript.ReadTurnsOptions{})
				if err != nil {
					t.Fatalf("ReadTurns(%s): %v", engine, err)
				}
				if res.TotalTurns < 2 {
					t.Fatalf("%s expected >=2 turns, got %d (path=%q)", engine, res.TotalTurns, res.Path)
				}
				lastTurn := res.Turns[len(res.Turns)-1]
				if lastTurn.Role != "assistant" {
					t.Fatalf("%s expected assistant last turn, got %q", engine, lastTurn.Role)
				}
				var sb strings.Builder
				for _, b := range lastTurn.Blocks {
					sb.WriteString(b.RawMarkdown)
					sb.WriteByte('\n')
				}
				if !strings.Contains(sb.String(), "| Module | Engine Role | Verification |") {
					t.Fatalf("%s missing GFM table in hydrated transcript:\n%s", engine, sb.String())
				}
				if engine == "agy" && len(res.LiveSteps) == 0 {
					t.Fatalf("agy expected live_steps from update_steps")
				}
			} else {
				blocks := tui.ExtractCleanBodyBlocks(out.String(), "cursor")
				found := false
				for _, b := range blocks {
					if b.Role == "assistant" && strings.Contains(b.Text, "Control Mode bridge") {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("cursor ExtractCleanBodyBlocks failed to extract assistant summary: %+v", blocks)
				}
			}
		})
	}
}

func TestSimulatorDialogsAndRetryProjection(t *testing.T) {
	proj := tui.NewProjector()
	root := t.TempDir()

	// 1. Agy trust dialog screen
	var buf bytes.Buffer
	sim, err := NewSimulator(Config{Engine: "agy", WorkDir: root}, strings.NewReader(""), &buf)
	if err != nil {
		t.Fatal(err)
	}
	sim.renderTrustDialog(0)
	st := proj.Project(buf.String(), "agy")
	if st.Status != "waiting_permission" || st.PromptDialog == nil || st.PromptDialog.Kind != "trust" {
		t.Fatalf("agy trust dialog mismatch: status=%q dlg=%+v", st.Status, st.PromptDialog)
	}

	// 2. Claude permission dialog screen
	buf.Reset()
	simCC, _ := NewSimulator(Config{Engine: "claude", WorkDir: root}, strings.NewReader(""), &buf)
	simCC.renderPermissionDialog("pytest -q", 0, false)
	stCC := proj.Project(buf.String(), "claude")
	if stCC.Status != "waiting_permission" || stCC.PromptDialog == nil || stCC.PromptDialog.Kind != "permission" {
		t.Fatalf("claude permission dialog mismatch: status=%q dlg=%+v", stCC.Status, stCC.PromptDialog)
	}

	// 3. AskUserQuestion multi-select dialog
	buf.Reset()
	simCC.renderAskQuestionDialog("Pick features", []string{"Fast mode (Recommended)", "Verbose logs"}, 0, map[int]bool{0: true}, true, true)
	stQ := proj.Project(buf.String(), "claude")
	if stQ.PromptDialog == nil || stQ.PromptDialog.Kind != "question" || stQ.PromptDialog.QuestionMeta == nil || !stQ.PromptDialog.QuestionMeta.IsMultiSelect {
		t.Fatalf("ask_question projection mismatch: dlg=%+v\nscreen:\n%s", stQ.PromptDialog, buf.String())
	}

	// 4. API 429 retry screen
	buf.Reset()
	simCC.renderRetry(1, 3)
	stR := proj.Project(buf.String(), "claude")
	if stR.Status != "api_retry" || !strings.Contains(stR.SpinnerText, "429 Too Many Requests") {
		t.Fatalf("api_retry projection mismatch: status=%q spinner=%q", stR.Status, stR.SpinnerText)
	}
}

func TestScriptedScenarioAndHookExecution(t *testing.T) {
	root := t.TempDir()
	hookLog := filepath.Join(root, "hooks.jsonl")
	settingsPath := filepath.Join(root, "settings.json")
	scenarioPath := filepath.Join(root, "scenario.json")

	settings := map[string]any{
		"hooks": map[string]any{
			"SessionStart": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{"type": "command", "command": "cat >/dev/null && echo started"},
					},
				},
			},
			"PostToolUse": []any{
				map[string]any{
					"matcher": "Bash",
					"hooks": []any{
						map[string]any{"type": "command", "command": "cat >/dev/null && echo post-bash"},
					},
				},
			},
			"Stop": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{"type": "command", "command": "cat >/dev/null && echo stopped"},
					},
				},
			},
		},
	}
	sb, _ := json.Marshal(settings)
	if err := os.WriteFile(settingsPath, sb, 0o644); err != nil {
		t.Fatal(err)
	}

	nonInter := true
	sc := ScenarioScript{
		Name:           "custom-hook-test",
		NonInteractive: &nonInter,
		Steps: []ScenarioStep{
			{Action: "user_message", Text: "Run build check"},
			{Action: "tool_use", ToolName: "Bash", ToolInput: map[string]any{"command": "go test ./..."}, Output: "PASS"},
			{Action: "assistant_markdown", Text: "## Done\n\nAll green."},
			{Action: "hook", Event: "Stop", Payload: map[string]any{"status": "completed"}},
			{Action: "render_idle"},
		},
	}
	scb, _ := json.Marshal(sc)
	if err := os.WriteFile(scenarioPath, scb, 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	sim, err := NewSimulator(Config{
		Engine:       "claude",
		ScenarioFile: scenarioPath,
		SessionID:    "sc-1",
		WorkDir:      root,
		StateDir:     filepath.Join(root, "state"),
		ClaudeDir:    filepath.Join(root, "claude"),
		SettingsFile: settingsPath,
		HookLogFile:  hookLog,
		WorkerName:   "w-script",
	}, strings.NewReader(""), &out)
	if err != nil {
		t.Fatal(err)
	}
	if rc := sim.Run(context.Background()); rc != 0 {
		t.Fatalf("scripted Run returned %d", rc)
	}

	rawLog, err := os.ReadFile(hookLog)
	if err != nil {
		t.Fatalf("read hookLog: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected >=3 hook executions, got %d:\n%s", len(lines), string(rawLog))
	}
	events := map[string]string{}
	for _, ln := range lines {
		var r HookResult
		if err := json.Unmarshal([]byte(ln), &r); err != nil {
			t.Fatalf("unmarshal hook log: %v", err)
		}
		events[r.Event] = r.Stdout
	}
	if events["SessionStart"] != "started" || events["PostToolUse"] != "post-bash" || events["Stop"] != "stopped" {
		t.Fatalf("unexpected hook results: %+v", events)
	}
}

func TestInstallShimsSecurityAndDispatch(t *testing.T) {
	root := t.TempDir()
	simBin := filepath.Join(root, "curia-sim")
	cmd := exec.Command("go", "build", "-o", simBin, "../../cmd/curia-sim")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build curia-sim: %v\n%s", err, string(out))
	}

	// 1. Symlink shims dispatch via argv[0]
	symDir := filepath.Join(root, "sym-bin")
	links, err := InstallSymlinkShims(symDir, simBin)
	if err != nil {
		t.Fatalf("InstallSymlinkShims: %v", err)
	}
	if len(links) != 4 {
		t.Fatalf("expected 4 shims, got %d", len(links))
	}

	// Cursor `agent --list-models` via symlink
	c := exec.Command(filepath.Join(symDir, "agent"), "--list-models")
	c.Env = SanitizeEnv(os.Environ(), map[string]string{"PATH": symDir + ":" + os.Getenv("PATH")})
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("agent --list-models failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "claude-4-sonnet") {
		t.Fatalf("unexpected --list-models output: %q", string(out))
	}

	// 2. Wrapper shims reject malicious env keys and safely quote malicious values
	badDir := filepath.Join(root, "bad-bin")
	if _, err := InstallWrapperShims(badDir, simBin, map[string]string{"FOO;touch /tmp/pwn": "x"}); err == nil {
		t.Fatal("expected malicious env key to be rejected")
	}

	pwn := filepath.Join(root, "pwned")
	wrapDir := filepath.Join(root, "wrap-bin")
	if _, err := InstallWrapperShims(wrapDir, simBin, map[string]string{
		"CURIA_SIM_TASK": "$(touch " + pwn + ") `touch " + pwn + "`",
	}); err != nil {
		t.Fatalf("InstallWrapperShims: %v", err)
	}
	workDir := filepath.Join(root, "work")
	_ = os.MkdirAll(workDir, 0o755)
	c2 := exec.Command(filepath.Join(wrapDir, "claude"), "--non-interactive", "--step-delay", "0", "--work-dir", workDir, "--claude-dir", filepath.Join(root, "claude"))
	c2.Env = SanitizeEnv(os.Environ(), map[string]string{"PATH": wrapDir + ":" + os.Getenv("PATH")})
	if out2, err := c2.CombinedOutput(); err != nil {
		t.Fatalf("wrapper claude failed: %v\n%s", err, string(out2))
	}
	if _, err := os.Stat(pwn); err == nil {
		t.Fatal("command substitution in defaultEnv was executed!")
	}
}

func TestTerminalInputBracketedPasteAndKeys(t *testing.T) {
	input := "\x1b[A\x1b[B\x1b[200~line1\r\nline2\x1b[201~\r"
	ti := NewTerminalInput(strings.NewReader(input), io.Discard)
	ti.Open()
	defer ti.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var got []InputEvent
	for {
		ev, ok := ti.ReadEvent(ctx, 500*time.Millisecond)
		if !ok || ev.Kind == "eof" {
			break
		}
		got = append(got, ev)
	}
	if len(got) != 4 {
		t.Fatalf("expected 4 events (Up, Down, paste, Enter), got %+v", got)
	}
	if got[0] != (InputEvent{Kind: "key", Value: "Up"}) ||
		got[1] != (InputEvent{Kind: "key", Value: "Down"}) ||
		got[2] != (InputEvent{Kind: "paste", Value: "line1\nline2"}) ||
		got[3] != (InputEvent{Kind: "key", Value: "Enter"}) {
		t.Fatalf("unexpected events: %+v", got)
	}
}

func TestLaunchWorkerScenarioFileSecurityAndPreflight(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	allowedDir := filepath.Join(home, "sim-scenarios")
	outsideDir := filepath.Join(root, "outside")
	if err := os.MkdirAll(allowedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	outsideValid := filepath.Join(outsideDir, "secret.json")
	if err := os.WriteFile(outsideValid, []byte(`{"name":"outside","steps":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	symEscape := filepath.Join(allowedDir, "escape-link.json")
	if err := os.Symlink(outsideValid, symEscape); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(allowedDir, "pipe.json")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	badJSON := filepath.Join(allowedDir, "broken.json")
	if err := os.WriteFile(badJSON, []byte(`{"steps": [not-json`), 0o644); err != nil {
		t.Fatal(err)
	}
	goodJSON := filepath.Join(allowedDir, "good.json")
	if err := os.WriteFile(goodJSON, []byte(`{"name":"good","steps":[{"action":"render_idle"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		path    string
		wantErr error
	}{
		{"relative_traversal", "../outside/secret.json", ErrForbidden},
		{"absolute_outside", outsideValid, ErrForbidden},
		{"symlink_escape", symEscape, ErrForbidden},
		{"symlink_relative", "escape-link.json", ErrForbidden},
		{"fifo_non_regular", fifoPath, ErrInvalidRequest},
		{"directory_non_regular", allowedDir, ErrForbidden},
		{"missing_file", filepath.Join(allowedDir, "nope.json"), ErrInvalidRequest},
		{"broken_json", badJSON, ErrInvalidRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LaunchWorker(context.Background(), LaunchOptions{
				Home:                   home,
				Engine:                 "claude",
				ScenarioFile:           tc.path,
				ScenarioFileAllowedDir: allowedDir,
				Name:                   "w-" + tc.name,
				PreferPTY:              true,
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("case %s: got err=%v, want %v", tc.name, err, tc.wantErr)
			}
			// Must NEVER leave a stale registry entry on preflight failure.
			reg, rErr := registry.New(home).Read()
			if rErr == nil {
				if _, exists := reg.Workers["w-"+tc.name]; exists {
					t.Fatalf("case %s leaked registry entry", tc.name)
				}
			}
		})
	}

	// Direct validateScenarioFile check on valid JSON inside allowlist succeeds.
	gotPath, err := validateScenarioFile("good.json", allowedDir)
	if err != nil {
		t.Fatalf("expected valid scenario file to pass: %v", err)
	}
	if filepath.Base(gotPath) != "good.json" {
		t.Fatalf("unexpected resolved path: %q", gotPath)
	}
}

func TestLaunchWorkerConcurrencyCap(t *testing.T) {
	home := t.TempDir()
	regSt := registry.New(home)
	if err := regSt.Update(func(r *registry.Registry) error {
		r.Workers["sim-1"] = registry.Worker{"simulated": true, "status": "working"}
		r.Workers["sim-2"] = registry.Worker{"simulated": true, "status": "PROGRESS"}
		r.Workers["sim-shelved"] = registry.Worker{"simulated": true, "status": "SHELVED"}
		r.Workers["real-worker"] = registry.Worker{"simulated": false, "status": "PROGRESS"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Cap of 2: 2 active simulated workers already exist -> ErrTooManySimulated (429).
	_, err := LaunchWorker(context.Background(), LaunchOptions{
		Home:               home,
		Engine:             "claude",
		Scenario:           "normal_lifecycle",
		Name:               "sim-3",
		MaxActiveSimulated: 2,
		PreferPTY:          true,
		Registry:           regSt,
	})
	if !errors.Is(err, ErrTooManySimulated) {
		t.Fatalf("expected ErrTooManySimulated, got %v", err)
	}
}

func TestLaunchWorkerRollbackOnRegistryFailure(t *testing.T) {
	root := t.TempDir()
	simBin := filepath.Join(root, "curia-sim")
	cmd := exec.Command("go", "build", "-o", simBin, "../../cmd/curia-sim")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build curia-sim: %v\n%s", err, string(out))
	}

	// 1. PTYHost rollback: place a directory at <home>/registry.json so regStore.Update fails.
	ptyHome := filepath.Join(root, "pty-home")
	if err := os.MkdirAll(filepath.Join(ptyHome, "registry.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	host := ptyhost.NewHost(nil)
	t.Cleanup(func() { host.ShutdownAll() })

	_, err := LaunchWorker(context.Background(), LaunchOptions{
		Home:      ptyHome,
		Engine:    "claude",
		Scenario:  "normal_lifecycle",
		Name:      "rb-pty",
		SimBin:    simBin,
		PreferPTY: true,
		PTYHost:   host,
	})
	if err == nil {
		t.Fatal("expected LaunchWorker to fail when registry.json is a directory")
	}
	if sess := host.GetSession("rb-pty"); sess != nil && sess.IsAlive() {
		t.Fatal("expected PTY session rb-pty to be rolled back and killed on registry failure")
	}

	// 2. Isolated tmux rollback: verify launched tmux window is cleaned up when registry update fails.
	if _, lookErr := exec.LookPath("tmux"); lookErr == nil {
		tmuxTmp := filepath.Join(root, "tmux-tmp")
		if err := os.MkdirAll(tmuxTmp, 0o755); err != nil {
			t.Fatal(err)
		}
		sock := "curia-rb-" + randHex(4)
		sessName := "curia-rb-sess"
		t.Cleanup(func() {
			_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sessName)
		})

		tmuxHome := filepath.Join(root, "tmux-home")
		if err := os.MkdirAll(filepath.Join(tmuxHome, "registry.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := LaunchWorker(context.Background(), LaunchOptions{
			Home:        tmuxHome,
			Engine:      "claude",
			Scenario:    "normal_lifecycle",
			Name:        "rb-tmux",
			SimBin:      simBin,
			TmuxSession: sessName,
			TmuxSocket:  sock,
			TmuxTmpDir:  tmuxTmp,
		})
		if err == nil {
			t.Fatal("expected tmux LaunchWorker to fail when registry.json is a directory")
		}
		check := exec.Command("tmux", "-L", sock, "list-windows", "-a", "-F", "#{window_name}")
		check.Env = SanitizeEnv(os.Environ(), map[string]string{"TMUX_TMPDIR": tmuxTmp})
		out, _ := check.CombinedOutput()
		if strings.Contains(string(out), "rb-tmux") {
			t.Fatalf("expected rb-tmux window to be rolled back, still present:\n%s", string(out))
		}
	}
}
