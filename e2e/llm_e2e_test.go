package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/llmshim"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/transcript"
)

// Layer-2 Real LLM / DeepSeek API-Driven Mock Claude & Codex E2E Tests
//
// Two execution modes:
//   1. Deterministic Local Mock DeepSeek / Anthropic HTTP Server (default, zero network,
//      zero Python): runs on every `go test -race -count=1 ./e2e -run TestLLM`.
//   2. Live External DeepSeek API Opt-in (`TestLLMRealDeepSeekOptIn`): cleanly skipped
//      unless `CURIA_LLM_E2E=1` and `DEEPSEEK_API_KEY` are set.
//
// To run the live DeepSeek API E2E test:
//   CURIA_LLM_E2E=1 DEEPSEEK_API_KEY=sk-... go test -v -race -count=1 ./e2e -run TestLLMRealDeepSeekOptIn
//
// Optional overrides for live mode:
//   CURIA_LLM_BASE_URL (default: https://api.deepseek.com)
//   CURIA_LLM_MODEL    (default: deepseek-chat)

func llmBuildBinaries(t *testing.T, destDir string) (curiaBin, shimBin string) {
	t.Helper()
	if envCuria := strings.TrimSpace(os.Getenv("CURIA_BIN")); envCuria != "" {
		if st, err := os.Stat(envCuria); err == nil && !st.IsDir() {
			curiaBin = envCuria
		}
	}
	if envShim := strings.TrimSpace(os.Getenv("CURIA_LLM_SHIM_BIN")); envShim != "" {
		if st, err := os.Stat(envShim); err == nil && !st.IsDir() {
			shimBin = envShim
		}
	}
	if curiaBin == "" {
		curiaOut := filepath.Join(destDir, "curia.bin")
		cmd1 := exec.Command("go", "build", "-o", curiaOut, "../cmd/curia")
		if out, err := cmd1.CombinedOutput(); err != nil {
			t.Fatalf("build curia: %v\n%s", err, string(out))
		}
		curiaBin = curiaOut
	}
	if shimBin == "" {
		shimOut := filepath.Join(destDir, "curia-llm-shim.bin")
		cmd2 := exec.Command("go", "build", "-o", shimOut, "../cmd/curia-llm-shim")
		if out, err := cmd2.CombinedOutput(); err != nil {
			t.Fatalf("build curia-llm-shim: %v\n%s", err, string(out))
		}
		shimBin = shimOut
	}
	return curiaBin, shimBin
}

func llmRandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func llmRequireTmux(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux binary is required for Layer-2 LLM E2E tests")
	}
}

// llmE2EEnv is a self-contained isolated sandbox for Layer-2 LLM E2E tests:
//   - Isolated CURIA_HOME, HOME, CLAUDE_CONFIG_DIR, CODEX_HOME, WorkDir
//   - Isolated TMUX_TMPDIR (subdir of t.TempDir()) + unique `-L <TmuxSocket>` + unset TMUX/TMUX_PANE
//   - BinDir containing compiled `curia`, `curia-llm-shim`, and argv[0] symlinks `claude` & `codex`
//   - Also places failing `python` and `python3` stubs in BinDir to prove 100% zero-Python execution!
type llmE2EEnv struct {
	T           *testing.T
	RootDir     string
	CuriaHome   string
	HomeDir     string
	TmuxTmpDir  string
	TmuxSocket  string
	TmuxSession string
	ClaudeDir   string
	CodexDir    string
	WorkDir     string
	BinDir      string
	CuriaBin    string
	ShimBin     string
	HookLog     string
}

func newLLME2EEnv(t *testing.T) *llmE2EEnv {
	t.Helper()
	llmRequireTmux(t)
	root := t.TempDir()
	curiaSrc, shimSrc := llmBuildBinaries(t, root)
	tmuxTmpDir, err := os.MkdirTemp("", "ct-*")
	if err != nil {
		t.Fatalf("mktemp tmux-tmp: %v", err)
	}
	_ = os.Chmod(tmuxTmpDir, 0o700)
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmpDir) })

	env := &llmE2EEnv{
		T:           t,
		RootDir:     root,
		CuriaHome:   filepath.Join(root, "curia-home"),
		HomeDir:     filepath.Join(root, "home"),
		TmuxTmpDir:  tmuxTmpDir,
		TmuxSocket:  fmt.Sprintf("llm-%s", llmRandHex(3)),
		TmuxSession: "curia-llm-e2e",
		ClaudeDir:   filepath.Join(root, "claude"),
		CodexDir:    filepath.Join(root, "codex"),
		WorkDir:     filepath.Join(root, "workspace"),
		BinDir:      filepath.Join(root, "bin"),
		HookLog:     filepath.Join(root, "llm-hooks.jsonl"),
	}
	for _, d := range []string{
		env.CuriaHome, env.HomeDir, env.TmuxTmpDir,
		env.ClaudeDir, env.CodexDir, env.WorkDir, env.BinDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	_ = os.Chmod(env.TmuxTmpDir, 0o700)

	env.CuriaBin = filepath.Join(env.BinDir, "curia")
	env.ShimBin = filepath.Join(env.BinDir, "curia-llm-shim")
	if err := os.Symlink(curiaSrc, env.CuriaBin); err != nil {
		t.Fatalf("symlink curia: %v", err)
	}
	if err := os.Symlink(shimSrc, env.ShimBin); err != nil {
		t.Fatalf("symlink curia-llm-shim: %v", err)
	}
	if _, err := llmshim.InstallSymlinkShims(env.BinDir, env.ShimBin); err != nil {
		t.Fatalf("InstallSymlinkShims: %v", err)
	}

	// Place poisoned python/python3 stubs in BinDir so any accidental Python fallback fails loudly!
	for _, pyName := range []string{"python", "python3"} {
		stub := "#!/bin/sh\necho 'ERROR: python must not be invoked in zero-Python Curia E2E' >&2\nexit 127\n"
		if err := os.WriteFile(filepath.Join(env.BinDir, pyName), []byte(stub), 0o755); err != nil {
			t.Fatalf("write %s stub: %v", pyName, err)
		}
	}

	// Stub $CODEX_HOME/auth.json so CodexAgent.Available passes natively without external keys.
	if err := os.WriteFile(filepath.Join(env.CodexDir, "auth.json"), []byte(`{"token":"mock-codex-auth"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write codex auth.json: %v", err)
	}

	// Write isolated config.json pointing strictly at our unique tmux socket & session.
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    env.TmuxSession,
		"tmux_socket":     env.TmuxSocket,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(env.CuriaHome, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	t.Cleanup(func() {
		if env.TmuxTmpDir != "" && env.TmuxSocket != "" && env.TmuxSocket != "default" {
			_ = tmuxcc.KillIsolatedServer(env.TmuxTmpDir, env.TmuxSocket, env.TmuxSession)
		}
	})
	return env
}

func (e *llmE2EEnv) Env(extra map[string]string) []string {
	overrides := map[string]string{
		"PATH":              e.BinDir + ":" + os.Getenv("PATH"),
		"HOME":              e.HomeDir,
		"CURIA_HOME":        e.CuriaHome,
		"CURIA_BIN":         e.CuriaBin,
		"TMUX_TMPDIR":       e.TmuxTmpDir,
		"CLAUDE_CONFIG_DIR": e.ClaudeDir,
		"CODEX_HOME":        e.CodexDir,
		"CURIA_LLM_HOOK_LOG": e.HookLog,
		"NO_COLOR":          "1",
		"TERM":              "xterm-256color",
	}
	for k, v := range extra {
		overrides[k] = v
	}
	// Strip host TMUX/TMUX_PANE and unrelated LLM keys before applying explicit test overrides.
	return llmshim.SanitizeSubprocessEnv(os.Environ(), overrides)
}

func (e *llmE2EEnv) RunCuria(stdin string, extraEnv map[string]string, args ...string) (string, string, int) {
	e.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.CuriaBin, args...)
	cmd.Dir = e.WorkDir
	cmd.Env = e.Env(extraEnv)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = 1
		}
	}
	return stdout.String(), stderr.String(), code
}

func (e *llmE2EEnv) StartCuriaWatch(extraEnv map[string]string, timeoutSec int) (wait func() (string, string, int), kill func()) {
	e.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec+10)*time.Second)
	cmd := exec.CommandContext(ctx, e.CuriaBin, "watch", "--once", "--timeout", fmt.Sprintf("%d", timeoutSec))
	cmd.Dir = e.WorkDir
	cmd.Env = e.Env(extraEnv)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		e.T.Fatalf("start curia watch: %v", err)
	}
	e.T.Cleanup(func() {
		cancel()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	return func() (string, string, int) {
			defer cancel()
			err := cmd.Wait()
			code := 0
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					code = ee.ExitCode()
				} else {
					code = 1
				}
			}
			return stdout.String(), stderr.String(), code
		}, func() {
			cancel()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		}
}

func (e *llmE2EEnv) WaitUntil(timeout time.Duration, desc string, fn func() bool) {
	e.T.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.T.Fatalf("timed out after %s waiting for %s", timeout, desc)
}

func (e *llmE2EEnv) ReadRegistry() *registry.Registry {
	e.T.Helper()
	reg, err := registry.New(e.CuriaHome).Read()
	if err != nil {
		e.T.Fatalf("read registry: %v", err)
	}
	return reg
}

// startMockDeepSeekServer spins up a deterministic OpenAI/DeepSeek Chat Completions server
// that drives a real 4-turn tool-calling agentic loop:
//   Turn 1: read_file(initial.md)
//   Turn 2: write_file(targetFile, targetContent)
//   Turn 3: run_cmd("curia", ["report", workerName], stdin="TYPE: DONE\n...")
//   Turn 4: final Markdown summary with DeepSeek usage accounting
func startMockDeepSeekServer(t *testing.T, expectedAPIKey, workerName, targetFile, targetContent, expectedBriefSubstr string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+expectedAPIKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		var reqBody struct {
			Model    string `json:"model"`
			Messages []struct {
				Role       string `json:"role"`
				Content    any    `json:"content"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
			Tools []any `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
			return
		}
		if len(reqBody.Tools) < 3 {
			http.Error(w, "missing required tools", http.StatusBadRequest)
			return
		}

		step := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")

		switch step {
		case 1:
			// Locate initial.md path from the user message.
			var userText string
			for _, m := range reqBody.Messages {
				if m.Role == "user" {
					if s, ok := m.Content.(string); ok {
						userText = s
					}
				}
			}
			initPath := llmshim.ExtractInitialFilePath(userText)
			if initPath == "" {
				http.Error(w, "could not extract initial.md path from user message: "+userText, http.StatusBadRequest)
				return
			}
			argsJSON, _ := json.Marshal(map[string]any{"path": initPath})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-mock-1",
				"choices": []any{map[string]any{
					"index":         0,
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "First read the task brief in initial.md.",
						"tool_calls": []any{map[string]any{
							"id":   "call_ds_read_1",
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": string(argsJSON),
							},
						}},
					},
				}},
				"usage": map[string]any{
					"prompt_tokens":           180,
					"completion_tokens":       32,
					"prompt_cache_hit_tokens": 64,
				},
			})

		case 2:
			// Verify initial.md content was returned in the tool result before writing targetFile.
			lastMsg := reqBody.Messages[len(reqBody.Messages)-1]
			toolOut, _ := lastMsg.Content.(string)
			if lastMsg.Role != "tool" || !strings.Contains(toolOut, expectedBriefSubstr) {
				http.Error(w, fmt.Sprintf("expected initial.md content containing %q, got %q", expectedBriefSubstr, toolOut), http.StatusBadRequest)
				return
			}
			argsJSON, _ := json.Marshal(map[string]any{
				"path":    targetFile,
				"content": targetContent,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-mock-2",
				"choices": []any{map[string]any{
					"index":         0,
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "Write the requested deliverable file into workspace.",
						"tool_calls": []any{map[string]any{
							"id":   "call_ds_write_2",
							"type": "function",
							"function": map[string]any{
								"name":      "write_file",
								"arguments": string(argsJSON),
							},
						}},
					},
				}},
				"usage": map[string]any{
					"prompt_tokens":           260,
					"completion_tokens":       48,
					"prompt_cache_hit_tokens": 128,
				},
			})

		case 3:
			// Invoke real `curia report <workerName>` via `run_cmd` with DONE report on stdin.
			reportBody := fmt.Sprintf("TYPE: DONE\nDID: Read initial.md and created %s\nRESULT: Wrote %s cleanly via mock DeepSeek tool loop\n", targetFile, targetFile)
			argsJSON, _ := json.Marshal(map[string]any{
				"command": "curia",
				"args":    []string{"report", workerName},
				"stdin":   reportBody,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-mock-3",
				"choices": []any{map[string]any{
					"index":         0,
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "Report DONE via real curia report CLI.",
						"tool_calls": []any{map[string]any{
							"id":   "call_ds_report_3",
							"type": "function",
							"function": map[string]any{
								"name":      "run_cmd",
								"arguments": string(argsJSON),
							},
						}},
					},
				}},
				"usage": map[string]any{
					"prompt_tokens":           340,
					"completion_tokens":       54,
					"prompt_cache_hit_tokens": 192,
				},
			})

		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-mock-4",
				"choices": []any{map[string]any{
					"index":         0,
					"finish_reason": "stop",
					"message": map[string]any{
						"role":    "assistant",
						"content": fmt.Sprintf("## Completed %s\n\nCreated `%s` and reported `DONE` via `curia report %s`.", workerName, targetFile, workerName),
					},
				}},
				"usage": map[string]any{
					"prompt_tokens":           410,
					"completion_tokens":       40,
					"prompt_cache_hit_tokens": 256,
				},
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// TestLLMMockDeepSeekClaudeFullLifecycle verifies the complete Layer-2 E2E flow with
// `curia-llm-shim` symlinked as `claude` driven by a deterministic local Mock DeepSeek server:
//   `curia spawn --agent claude` -> isolated tmux -> SessionStart hook -> read_file(initial.md)
//   -> write_file(deliverable.txt) -> PreToolUse/PostToolUse hooks -> `curia report DONE`
//   -> `curia watch --once` wakeup -> Stop hook -> Claude JSONL transcript -> `curia archive` -> `curia close`.
func TestLLMMockDeepSeekClaudeFullLifecycle(t *testing.T) {
	env := newLLME2EEnv(t)

	const (
		workerName  = "cc-llm"
		mockAPIKey  = "sk-mock-deepseek-claude-0001"
		targetFile  = "deliverable.txt"
		targetText  = "CLAUDE_DEEPSEEK_MOCK_OK=true\n"
		briefMarker = "MARKER-CLAUDE-BRIEF-42"
	)

	mockSrv, callCount := startMockDeepSeekServer(t, mockAPIKey, workerName, targetFile, targetText, briefMarker)
	llmEnv := map[string]string{
		"CURIA_LLM_PROVIDER": "openai",
		"CURIA_LLM_BASE_URL": mockSrv.URL,
		"CURIA_LLM_API_KEY":  mockAPIKey,
		"CURIA_LLM_MODEL":    "deepseek-chat",
	}

	// Start `curia watch --once` BEFORE spawning so secretary is live and wakes immediately on DONE.
	waitWatch, killWatch := env.StartCuriaWatch(llmEnv, 20)
	defer killWatch()
	env.WaitUntil(4*time.Second, "watch lock file created", func() bool {
		_, err := os.Stat(filepath.Join(env.CuriaHome, "events-watch.lock"))
		return err == nil
	})

	// Spawn real Claude worker through compiled `curia` (zero Python!).
	taskBrief := fmt.Sprintf("Task %s: create %s in workspace and report DONE.", briefMarker, targetFile)
	out, stderr, code := env.RunCuria(taskBrief, llmEnv,
		"spawn", workerName,
		"--agent", "claude",
		"--model", "deepseek-chat",
		"--dir", env.WorkDir,
	)
	if code != 0 {
		t.Fatalf("curia spawn claude failed (code=%d)\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}

	// 1. Wait for `curia watch --once` immediate wakeup with DONE report.
	watchOut, watchErr, watchCode := waitWatch()
	if watchCode != 0 {
		paneCmd := exec.Command("tmux", "-L", env.TmuxSocket, "capture-pane", "-p", "-t", "="+env.TmuxSession+":"+workerName)
		paneCmd.Env = env.Env(nil)
		paneOut, _ := paneCmd.CombinedOutput()
		hl, _ := os.ReadFile(env.HookLog)
		t.Fatalf("curia watch failed (code=%d): stderr=%q stdout=%q\ncalls=%d\npane:\n%s\nhooks:\n%s",
			watchCode, watchErr, watchOut, callCount.Load(), string(paneOut), string(hl))
	}
	if !strings.Contains(watchOut, workerName) || !strings.Contains(watchOut, "TYPE: DONE") {
		t.Fatalf("curia watch missing expected DONE report:\n%s", watchOut)
	}

	// 2. Verify deliverable file written inside WorkDir by `write_file`.
	gotFile, err := os.ReadFile(filepath.Join(env.WorkDir, targetFile))
	if err != nil {
		t.Fatalf("read %s: %v", targetFile, err)
	}
	if string(gotFile) != targetText {
		t.Fatalf("unexpected %s content: got %q want %q", targetFile, string(gotFile), targetText)
	}

	// 3. Verify registry recorded session (via SessionStart hook) and status DONE, and Stop hook fired.
	var sessionID string
	env.WaitUntil(6*time.Second, "claude worker DONE + session + Stop hook", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		if w == nil || w.String("status") != "DONE" || w.String("session") == "" {
			return false
		}
		sessionID = w.String("session")
		_, stopErr := os.Stat(filepath.Join(env.CuriaHome, "workers", workerName, "last-stop.json"))
		return stopErr == nil
	})
	if callCount.Load() < 4 {
		t.Fatalf("expected >=4 DeepSeek API turns, got %d", callCount.Load())
	}

	// 4. Verify Claude JSONL transcript parses cleanly via internal/transcript.Streamer.
	streamer := transcript.NewStreamer(transcript.StreamerOptions{
		StateDir:  env.CuriaHome,
		ClaudeDir: env.ClaudeDir,
		CodexDir:  env.CodexDir,
	})
	turnsRes, err := streamer.ReadTurns("claude", sessionID, transcript.ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns(claude, %s): %v", sessionID, err)
	}
	if turnsRes.TotalTurns < 2 {
		t.Fatalf("expected >=2 claude transcript turns, got %d (path=%q)", turnsRes.TotalTurns, turnsRes.Path)
	}

	// 5. Verify hook audit log recorded SessionStart, PreToolUse, PostToolUse, Stop and zero secret leakage.
	rawHooks, err := os.ReadFile(env.HookLog)
	if err != nil {
		t.Fatalf("read hook log: %v", err)
	}
	for _, ev := range []string{`"event":"SessionStart"`, `"event":"PreToolUse"`, `"event":"PostToolUse"`, `"event":"Stop"`} {
		if !strings.Contains(string(rawHooks), ev) {
			t.Errorf("missing %s in claude hook audit log:\n%s", ev, string(rawHooks))
		}
	}
	rawTranscript, _ := os.ReadFile(turnsRes.Path)
	if strings.Contains(string(rawHooks), mockAPIKey) || strings.Contains(string(rawTranscript), mockAPIKey) {
		t.Fatal("plaintext mock API key leaked into hooks or transcript")
	}

	// 6. Archive worker via real `curia archive` and verify history search + close.
	archOut, archErr, archCode := env.RunCuria("", llmEnv,
		"archive", workerName,
		"--summary", "Completed mock DeepSeek Claude E2E",
		"--tags", "llm,deepseek,claude",
		"--files", targetFile,
	)
	if archCode != 0 || !strings.Contains(archOut, "archived") {
		t.Fatalf("curia archive failed (code=%d): stdout=%q stderr=%q", archCode, archOut, archErr)
	}
	if archived := env.ReadRegistry().Workers[workerName].String("archived"); archived == "" {
		t.Fatal("expected registry archived field to be populated")
	}
	histOut, histErr, histCode := env.RunCuria("", llmEnv, "history", "search", "deepseek")
	if histCode != 0 || !strings.Contains(histOut, workerName) {
		t.Fatalf("curia history search failed (code=%d): stdout=%q stderr=%q", histCode, histOut, histErr)
	}
	closeOut, closeErr, closeCode := env.RunCuria("", llmEnv, "close", workerName, "--force")
	if closeCode != 0 {
		t.Fatalf("curia close failed (code=%d): stdout=%q stderr=%q", closeCode, closeOut, closeErr)
	}
}

// TestLLMMockDeepSeekCodexFullLifecycle verifies the complete Layer-2 E2E flow with
// `curia-llm-shim` symlinked as `codex` driven by a deterministic local Mock DeepSeek server:
//   `curia spawn --agent codex` -> auto-installed `$CODEX_HOME/hooks.json` -> isolated tmux
//   -> SessionStart + UserPromptSubmit hooks -> read_file(initial.md) -> write_file(codex_out.txt)
//   -> `curia report DONE` -> `curia watch --once` wakeup -> Stop hook -> Codex rollout-*.jsonl
//   -> `curia archive` -> `curia close`.
func TestLLMMockDeepSeekCodexFullLifecycle(t *testing.T) {
	env := newLLME2EEnv(t)

	const (
		workerName  = "cdx-llm"
		mockAPIKey  = "sk-mock-deepseek-codex-0002"
		targetFile  = "codex_out.txt"
		targetText  = "CODEX_DEEPSEEK_MOCK_OK=true\n"
		briefMarker = "MARKER-CODEX-BRIEF-99"
	)

	mockSrv, callCount := startMockDeepSeekServer(t, mockAPIKey, workerName, targetFile, targetText, briefMarker)
	llmEnv := map[string]string{
		"CURIA_LLM_PROVIDER": "openai",
		"CURIA_LLM_BASE_URL": mockSrv.URL,
		"CURIA_LLM_API_KEY":  mockAPIKey,
		"CURIA_LLM_MODEL":    "deepseek-chat",
	}

	waitWatch, killWatch := env.StartCuriaWatch(llmEnv, 20)
	defer killWatch()
	env.WaitUntil(4*time.Second, "watch lock file created", func() bool {
		_, err := os.Stat(filepath.Join(env.CuriaHome, "events-watch.lock"))
		return err == nil
	})

	taskBrief := fmt.Sprintf("Task %s: create %s in workspace and report DONE.", briefMarker, targetFile)
	out, stderr, code := env.RunCuria(taskBrief, llmEnv,
		"spawn", workerName,
		"--agent", "codex",
		"--model", "deepseek-chat",
		"--dir", env.WorkDir,
	)
	if code != 0 {
		t.Fatalf("curia spawn codex failed (code=%d)\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
	}

	// 1. Wait for `curia watch --once` wakeup with Codex DONE report.
	watchOut, watchErr, watchCode := waitWatch()
	if watchCode != 0 {
		t.Fatalf("curia watch failed (code=%d): stderr=%q stdout=%q", watchCode, watchErr, watchOut)
	}
	if !strings.Contains(watchOut, workerName) || !strings.Contains(watchOut, "TYPE: DONE") {
		paneCmd := exec.Command("tmux", "-L", env.TmuxSocket, "capture-pane", "-p", "-t", "="+env.TmuxSession+":"+workerName)
		paneCmd.Env = env.Env(nil)
		paneOut, _ := paneCmd.CombinedOutput()
		hl, _ := os.ReadFile(env.HookLog)
		t.Fatalf("curia watch missing expected Codex DONE report:\n%s\ncalls=%d\npane:\n%s\nhooks:\n%s",
			watchOut, callCount.Load(), string(paneOut), string(hl))
	}

	// 2. Verify deliverable file created in workspace.
	gotFile, err := os.ReadFile(filepath.Join(env.WorkDir, targetFile))
	if err != nil {
		t.Fatalf("read %s: %v", targetFile, err)
	}
	if string(gotFile) != targetText {
		t.Fatalf("unexpected %s content: got %q want %q", targetFile, string(gotFile), targetText)
	}

	// 3. Verify registry status DONE & session recorded via `$CODEX_HOME/hooks.json` SessionStart hook.
	var sessionID string
	env.WaitUntil(6*time.Second, "codex worker DONE + session + Stop hook", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		if w == nil || w.String("status") != "DONE" || w.String("session") == "" {
			return false
		}
		sessionID = w.String("session")
		raw, err := os.ReadFile(env.HookLog)
		return err == nil && strings.Contains(string(raw), `"event":"Stop"`)
	})
	if callCount.Load() < 4 {
		t.Fatalf("expected >=4 DeepSeek API turns for codex, got %d", callCount.Load())
	}

	// 4. Verify Codex rollout-*.jsonl transcript parses cleanly via internal/transcript.Streamer.
	streamer := transcript.NewStreamer(transcript.StreamerOptions{
		StateDir:  env.CuriaHome,
		ClaudeDir: env.ClaudeDir,
		CodexDir:  env.CodexDir,
	})
	turnsRes, err := streamer.ReadTurns("codex", sessionID, transcript.ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns(codex, %s): %v", sessionID, err)
	}
	if turnsRes.TotalTurns < 2 || !strings.Contains(filepath.Base(turnsRes.Path), "rollout-") {
		t.Fatalf("unexpected codex transcript: turns=%d path=%q", turnsRes.TotalTurns, turnsRes.Path)
	}

	// 5. Verify Codex hook events (SessionStart, UserPromptSubmit, Stop) fired and zero secret leakage.
	rawHooks, _ := os.ReadFile(env.HookLog)
	for _, ev := range []string{`"event":"SessionStart"`, `"event":"UserPromptSubmit"`, `"event":"Stop"`} {
		if !strings.Contains(string(rawHooks), ev) {
			t.Errorf("missing %s in codex hook audit log:\n%s", ev, string(rawHooks))
		}
	}
	if strings.Contains(string(rawHooks), mockAPIKey) {
		t.Fatal("plaintext mock API key leaked into codex hook audit log")
	}

	// 6. Archive & close cleanly.
	archOut, archErr, archCode := env.RunCuria("", llmEnv,
		"archive", workerName,
		"--summary", "Completed mock DeepSeek Codex E2E",
		"--tags", "llm,deepseek,codex",
		"--files", targetFile,
	)
	if archCode != 0 || !strings.Contains(archOut, "archived") {
		t.Fatalf("curia archive codex failed (code=%d): stdout=%q stderr=%q", archCode, archOut, archErr)
	}
	closeOut, closeErr, closeCode := env.RunCuria("", llmEnv, "close", workerName, "--force")
	if closeCode != 0 {
		t.Fatalf("curia close codex failed (code=%d): stdout=%q stderr=%q", closeCode, closeOut, closeErr)
	}
}

// TestLLMMockAnthropicAndSandboxGuardrails verifies Anthropic Messages API compatibility
// (`/v1/messages`, `x-api-key`, `tool_use`/`tool_result` blocks) end-to-end with `curia spawn`,
// including live sandbox traversal rejection and recovery to DONE.
func TestLLMMockAnthropicAndSandboxGuardrails(t *testing.T) {
	env := newLLME2EEnv(t)

	const (
		workerName = "anth-llm"
		mockAPIKey = "sk-ant-mock-secret-0003"
	)

	var sawSandboxError atomic.Bool
	var step atomic.Int32
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("x-api-key") != mockAPIKey || r.Header.Get("anthropic-version") == "" {
			http.Error(w, "bad anthropic headers", http.StatusUnauthorized)
			return
		}
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")

		switch n {
		case 1:
			// Deliberately attempt a sandbox traversal read to prove jailbreak protection in E2E!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stop_reason": "tool_use",
				"content": []any{
					map[string]any{
						"type":  "tool_use",
						"id":    "toolu_escape_1",
						"name":  "read_file",
						"input": map[string]any{"path": "../../etc/passwd"},
					},
				},
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 25},
			})
		case 2:
			rawBytes, _ := json.Marshal(body.Messages[len(body.Messages)-1])
			if strings.Contains(string(rawBytes), "sandbox violation") && strings.Contains(string(rawBytes), `"is_error":true`) {
				sawSandboxError.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stop_reason": "tool_use",
				"content": []any{
					map[string]any{
						"type":  "tool_use",
						"id":    "toolu_write_2",
						"name":  "write_file",
						"input": map[string]any{"path": "safe.txt", "content": "ANTHROPIC_SANDBOX_OK\n"},
					},
				},
				"usage": map[string]any{"input_tokens": 140, "output_tokens": 30},
			})
		case 3:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stop_reason": "tool_use",
				"content": []any{
					map[string]any{
						"type":  "tool_use",
						"id":    "toolu_report_3",
						"name":  "curia_report",
						"input": map[string]any{"type": "DONE", "did": "Wrote safe.txt", "result": "sandbox guardrail verified"},
					},
				},
				"usage": map[string]any{"input_tokens": 180, "output_tokens": 35},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stop_reason": "end_turn",
				"content": []any{
					map[string]any{"type": "text", "text": "Anthropic Messages API loop finished safely."},
				},
				"usage": map[string]any{"input_tokens": 210, "output_tokens": 20},
			})
		}
	}))
	defer anthSrv.Close()

	llmEnv := map[string]string{
		"CURIA_LLM_PROVIDER": "anthropic",
		"CURIA_LLM_BASE_URL": anthSrv.URL,
		"CURIA_LLM_API_KEY":  mockAPIKey,
		"CURIA_LLM_MODEL":    "claude-sonnet-4-20250514",
	}

	out, stderr, code := env.RunCuria("Verify Anthropic tool loop and sandbox guardrails.", llmEnv,
		"spawn", workerName,
		"--agent", "claude",
		"--model", "claude-sonnet-4-20250514",
		"--dir", env.WorkDir,
	)
	if code != 0 {
		t.Fatalf("curia spawn anthropic failed (code=%d): stdout=%q stderr=%q", code, out, stderr)
	}

	env.WaitUntil(8*time.Second, "anthropic worker DONE", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("status") == "DONE"
	})
	if !sawSandboxError.Load() {
		t.Fatal("expected sandbox violation tool_result with is_error=true for ../../etc/passwd")
	}
	b, err := os.ReadFile(filepath.Join(env.WorkDir, "safe.txt"))
	if err != nil || string(b) != "ANTHROPIC_SANDBOX_OK\n" {
		t.Fatalf("unexpected safe.txt: %q err=%v", string(b), err)
	}
}

// TestLLMRealDeepSeekOptIn runs a live semantic E2E test directly against the real DeepSeek API
// (`https://api.deepseek.com` or `CURIA_LLM_BASE_URL`) through compiled `curia` + `curia-llm-shim`.
//
// Run manually:
//   CURIA_LLM_E2E=1 DEEPSEEK_API_KEY=sk-... go test -v -race -count=1 ./e2e -run TestLLMRealDeepSeekOptIn
func TestLLMRealDeepSeekOptIn(t *testing.T) {
	if os.Getenv("CURIA_LLM_E2E") != "1" {
		t.Skip("opt-in live LLM E2E skipped: set CURIA_LLM_E2E=1 and DEEPSEEK_API_KEY to run")
	}
	apiKey := strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY"))
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("CURIA_LLM_API_KEY"))
	}
	if apiKey == "" {
		t.Skip("opt-in live LLM E2E skipped: DEEPSEEK_API_KEY (or CURIA_LLM_API_KEY) is unset")
	}

	baseURL := strings.TrimSpace(os.Getenv("CURIA_LLM_BASE_URL"))
	if baseURL == "" {
		baseURL = llmshim.DefaultDeepSeekBaseURL
	}
	model := strings.TrimSpace(os.Getenv("CURIA_LLM_MODEL"))
	if model == "" {
		model = llmshim.DefaultDeepSeekModel
	}

	env := newLLME2EEnv(t)
	const (
		workerName = "live-ds"
		targetFile = "live_result.txt"
		marker     = "CURIA_LIVE_DEEPSEEK_E2E_VERIFIED"
	)

	llmEnv := map[string]string{
		"CURIA_LLM_PROVIDER":  "openai",
		"CURIA_LLM_BASE_URL":  baseURL,
		"CURIA_LLM_API_KEY":   apiKey,
		"CURIA_LLM_MODEL":     model,
		"CURIA_LLM_MAX_STEPS": "8",
		"CURIA_LLM_TIMEOUT":   "90s",
	}

	waitWatch, killWatch := env.StartCuriaWatch(llmEnv, 95)
	defer killWatch()
	env.WaitUntil(4*time.Second, "watch lock file created", func() bool {
		_, err := os.Stat(filepath.Join(env.CuriaHome, "events-watch.lock"))
		return err == nil
	})

	task := fmt.Sprintf(
		"Please complete these exact 3 steps:\n"+
			"1. Use write_file to create %s containing exactly the line: %s\n"+
			"2. Call curia_report with type=\"DONE\", did=\"Created %s\", result=\"Verified\"\n"+
			"3. Reply with a one-sentence confirmation.",
		targetFile, marker, targetFile,
	)

	out, stderr, code := env.RunCuria(task, llmEnv,
		"spawn", workerName,
		"--agent", "claude",
		"--model", model,
		"--dir", env.WorkDir,
	)
	if code != 0 {
		t.Fatalf("live curia spawn failed (code=%d): stdout=%q stderr=%q", code, out, stderr)
	}

	watchOut, watchErr, watchCode := waitWatch()
	if watchCode != 0 || !strings.Contains(watchOut, "TYPE: DONE") {
		t.Fatalf("live curia watch failed (code=%d): stderr=%q stdout=%q", watchCode, watchErr, watchOut)
	}

	gotFile, err := os.ReadFile(filepath.Join(env.WorkDir, targetFile))
	if err != nil {
		t.Fatalf("live deliverable %s missing: %v", targetFile, err)
	}
	if !strings.Contains(string(gotFile), marker) {
		t.Fatalf("live deliverable %s missing marker %q; got %q", targetFile, marker, string(gotFile))
	}

	archOut, archErr, archCode := env.RunCuria("", llmEnv,
		"archive", workerName,
		"--summary", "Live DeepSeek E2E verified",
		"--tags", "llm,deepseek,live",
		"--files", targetFile,
	)
	if archCode != 0 || !strings.Contains(archOut, "archived") {
		t.Fatalf("live curia archive failed (code=%d): stdout=%q stderr=%q", archCode, archOut, archErr)
	}
}
