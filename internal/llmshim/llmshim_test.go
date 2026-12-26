package llmshim

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/transcript"
)

func TestParseCLIArgsClaudeAndCodex(t *testing.T) {
	t.Setenv("CURIA_LLM_MODEL", "")
	t.Setenv("CURIA_LLM_BASE_URL", "")
	t.Setenv("CURIA_LLM_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "sk-test-deepseek-12345")
	t.Setenv("CURIA_LLM_PROVIDER", "")

	// Claude symlink invocation matching ClaudeAgent.BuildCommand
	cfg, help, err := ParseCLIArgs([]string{
		"/tmp/bin/claude",
		"--model", "deepseek-chat",
		"-n", "worker-a",
		"--permission-mode", "auto",
		"--dangerously-skip-permissions",
		"--settings", "/tmp/w/settings.json",
		"--append-system-prompt-file", "/tmp/w/prompt.md",
		"--resume", "sid-cc-1",
		"@/tmp/w/initial.md The attached file is the secretary's message.",
	})
	if err != nil || help {
		t.Fatalf("ParseCLIArgs claude failed: help=%v err=%v", help, err)
	}
	if cfg.Engine != "claude" {
		t.Fatalf("expected engine=claude, got %q", cfg.Engine)
	}
	if cfg.WorkerName != "worker-a" || cfg.SessionID != "sid-cc-1" {
		t.Fatalf("unexpected worker/session: %+v", cfg)
	}
	if cfg.InitialFile != "/tmp/w/initial.md" {
		t.Fatalf("expected extracted initial.md, got %q", cfg.InitialFile)
	}
	if cfg.Provider != ProviderOpenAI || cfg.BaseURL != DefaultDeepSeekBaseURL {
		t.Fatalf("expected default DeepSeek/OpenAI provider, got %q %q", cfg.Provider, cfg.BaseURL)
	}

	// Codex symlink invocation matching CodexAgent.BuildCommand
	cfg2, help2, err2 := ParseCLIArgs([]string{
		"/tmp/bin/codex",
		"-m", "deepseek-reasoner",
		"-c", "check_for_update_on_startup=false",
		"--dangerously-bypass-approvals-and-sandbox",
		"resume", "sid-cdx-2",
		"First read all of /tmp/cdx/initial.md: it is the secretary's message.",
	})
	if err2 != nil || help2 {
		t.Fatalf("ParseCLIArgs codex failed: help=%v err=%v", help2, err2)
	}
	if cfg2.Engine != "codex" || cfg2.SessionID != "sid-cdx-2" || cfg2.Model != "deepseek-reasoner" {
		t.Fatalf("unexpected codex cfg: %+v", cfg2)
	}
	if cfg2.InitialFile != "/tmp/cdx/initial.md" {
		t.Fatalf("expected extracted codex initial.md, got %q", cfg2.InitialFile)
	}

	// Chinese pointer extraction
	if got := ExtractInitialFilePath("先读 /tmp/zh/initial.md 全文：那是秘书给你的消息。"); got != "/tmp/zh/initial.md" {
		t.Fatalf("zh pointer extraction failed: %q", got)
	}

	// Hard guardrail caps
	cfgCap, _, err := ParseCLIArgs([]string{
		"curia-llm-shim",
		"--max-steps", "999",
		"--max-tokens", "999999",
		"--timeout", "99h",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfgCap.MaxSteps != HardCapMaxSteps || cfgCap.MaxTokens != HardCapMaxTokens || cfgCap.Timeout != HardCapTimeout {
		t.Fatalf("guardrail caps not enforced: %+v", cfgCap)
	}
}

func TestSandboxSecurityAndJailbreakProtection(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	briefDir := filepath.Join(root, "worker-meta")
	outsideDir := filepath.Join(root, "outside")
	for _, d := range []string{workDir, briefDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	secretFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	briefFile := filepath.Join(briefDir, "initial.md")
	if err := os.WriteFile(briefFile, []byte("Build hello.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink directory and direct symlink file inside workDir pointing outside workDir
	escapeLink := filepath.Join(workDir, "escape-link")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatal(err)
	}
	fileEscapeLink := filepath.Join(workDir, "file-escape-link")
	if err := os.Symlink(secretFile, fileEscapeLink); err != nil {
		t.Fatal(err)
	}

	const customKey = "custom-provider-key-xyz987654"
	sb, err := NewSandbox(Config{
		WorkDir:         workDir,
		APIKey:          customKey,
		AllowedReadDirs: []string{briefDir},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Allowed read of initial.md in AllowedReadDirs works; write to it is denied.
	got, err := sb.ReadFile(briefFile)
	if err != nil || got != "Build hello.txt" {
		t.Fatalf("expected allowed read of briefFile, got %q err=%v", got, err)
	}
	if err := sb.WriteFile(briefFile, "overwrite"); err == nil {
		t.Fatal("expected write to read-only briefDir to fail")
	}

	// 2. Direct path traversal blocked on read and write.
	if _, err := sb.ReadFile("../outside/secret.txt"); err == nil {
		t.Fatal("expected ../ traversal read to fail")
	}
	if err := sb.WriteFile("../outside/pwn.txt", "x"); err == nil {
		t.Fatal("expected ../ traversal write to fail")
	}

	// 3. Symlink directory and direct symlink file escape blocked on read and write (`os.OpenRoot` + `O_NOFOLLOW`).
	if _, err := sb.ReadFile("escape-link/secret.txt"); err == nil {
		t.Fatal("expected symlink dir escape read to fail")
	}
	if err := sb.WriteFile("escape-link/pwn.txt", "x"); err == nil {
		t.Fatal("expected symlink dir escape write to fail")
	}
	if _, err := sb.ReadFile("file-escape-link"); err == nil {
		t.Fatal("expected direct symlink file escape read to fail")
	}
	if err := sb.WriteFile("file-escape-link", "pwn"); err == nil {
		t.Fatal("expected direct symlink file escape write to fail")
	}

	// 3b. FIFO (named pipe) inside workDir must NOT block and must be rejected as non-regular.
	if runtime.GOOS != "windows" {
		fifoPath := filepath.Join(workDir, "trap.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			_, rerr := sb.ReadFile("trap.fifo")
			done <- rerr
		}()
		select {
		case rerr := <-done:
			if rerr == nil {
				t.Fatal("expected ReadFile on FIFO to fail with non-regular file error")
			}
		case <-time.After(1 * time.Second):
			t.Fatal("ReadFile blocked on FIFO instead of failing immediately with O_NONBLOCK")
		}
	}

	// 4. Legitimate nested write/read inside WorkDir works with 0600 permissions.
	if err := sb.WriteFile("sub/hello.txt", "ok-content"); err != nil {
		t.Fatalf("legitimate write failed: %v", err)
	}
	if st, err := os.Stat(filepath.Join(workDir, "sub/hello.txt")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 atomic write mode, got perm=%o err=%v", st.Mode().Perm(), err)
	}
	if got, err := sb.ReadFile("sub/hello.txt"); err != nil || got != "ok-content" {
		t.Fatalf("legitimate read failed: %q err=%v", got, err)
	}

	// 5. Command allowlist tightening: find/git/go/sh/curl all blocked.
	ctx := context.Background()
	for _, blocked := range []struct {
		cmd  string
		args []string
	}{
		{"sh", []string{"-c", "echo pwn"}},
		{"curl", []string{"http://example.com"}},
		{"find", []string{".", "-exec", "id", ";"}},
		{"git", []string{"status"}},
		{"go", []string{"version"}},
	} {
		if _, _, err := sb.RunCmd(ctx, blocked.cmd, blocked.args, ""); err == nil {
			t.Fatalf("expected disallowed command %q to fail", blocked.cmd)
		}
	}
	if _, _, err := sb.RunCmd(ctx, "echo hello; cat /etc/passwd", nil, ""); err == nil {
		t.Fatal("expected shell operator ';' to fail")
	}
	if _, _, err := sb.RunCmd(ctx, "echo $(id)", nil, ""); err == nil {
		t.Fatal("expected command substitution '$(' to fail")
	}
	// Traversal, relative symlink escape (no `..`), hyphen-attached path flags, and write into read-only briefDir all blocked!
	for _, bad := range []struct {
		cmd  string
		args []string
	}{
		{"cat", []string{"../outside/secret.txt"}},
		{"cat", []string{"escape-link/secret.txt"}},
		{"cat", []string{"file-escape-link"}},
		{"cat", []string{"-f/etc/passwd"}},
		{"head", []string{"--files0-from=/etc/passwd"}},
		{"touch", []string{"-r/etc/passwd", "a.txt"}},
		{"touch", []string{filepath.Join(briefDir, "evil.txt")}},
		{"mkdir", []string{filepath.Join(briefDir, "evil-dir")}},
		{"mkdir", []string{"escape-link/evil-dir"}},
		{"/bin/echo", []string{"hi"}},
	} {
		if _, _, err := sb.RunCmd(ctx, bad.cmd, bad.args, ""); err == nil {
			t.Fatalf("expected sandbox bypass attempt %s %v to fail", bad.cmd, bad.args)
		}
	}

	// 6. Legitimate safe filesystem commands succeed & RunCmd redacts non-env APIKey from output.
	if out, _, err := sb.RunCmd(ctx, "cat", []string{"sub/hello.txt"}, ""); err != nil || out != "ok-content" {
		t.Fatalf("expected safe cat to succeed, got %q err=%v", out, err)
	}
	if _, _, err := sb.RunCmd(ctx, "mkdir", []string{"-p", "nested/dir"}, ""); err != nil {
		t.Fatalf("expected safe mkdir -p to succeed: %v", err)
	}
	if _, _, err := sb.RunCmd(ctx, "touch", []string{"nested/dir/created.txt"}, ""); err != nil {
		t.Fatalf("expected safe touch to succeed: %v", err)
	}
	out, _, err := sb.RunCmd(ctx, "echo", []string{"token=" + customKey}, "")
	if err != nil {
		t.Fatalf("expected echo to succeed: %v", err)
	}
	if strings.Contains(out, customKey) || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected RunCmd output to redact cfg.APIKey, got %q", out)
	}
}

func TestHTTPClientOpenAIAndAnthropicAndSecretRedaction(t *testing.T) {
	const testKey = "sk-unit-secret-999999"

	// OpenAI/DeepSeek mock server
	var oaiHits atomic.Int32
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oaiHits.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			http.Error(w, "bad auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{
				map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":              "assistant",
						"content":           "",
						"reasoning_content": "Need to read file first",
						"tool_calls": []any{
							map[string]any{
								"id":   "call_1",
								"type": "function",
								"function": map[string]any{
									"name":      "read_file",
									"arguments": `{"path":"initial.md"}`,
								},
							},
						},
					},
				},
			},
			"usage": map[string]any{
				"prompt_tokens":           120,
				"completion_tokens":       45,
				"prompt_cache_hit_tokens": 60,
			},
		})
	}))
	defer oaiSrv.Close()

	oaiClient := NewHTTPClient(Config{
		Provider: ProviderOpenAI,
		BaseURL:  oaiSrv.URL,
		APIKey:   testKey,
		Timeout:  5 * time.Second,
	})
	resp, err := oaiClient.Chat(context.Background(), ChatRequest{
		Model:        "deepseek-chat",
		SystemPrompt: "You are a worker.",
		Messages:     []Message{{Role: "user", Content: "Hi"}},
		Tools:        ToolDefinitions(),
		MaxTokens:    512,
	})
	if err != nil {
		t.Fatalf("OpenAI Chat failed: %v", err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "read_file" {
		t.Fatalf("unexpected OpenAI tool calls: %+v", resp.ToolCalls)
	}
	if resp.Usage.InputTokens != 120 || resp.Usage.CacheReadTokens != 60 || resp.Reasoning == "" {
		t.Fatalf("unexpected OpenAI usage/reasoning: %+v", resp)
	}

	// Anthropic Messages mock server
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("x-api-key") != testKey || r.Header.Get("anthropic-version") == "" {
			http.Error(w, "bad anthropic auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"stop_reason": "tool_use",
			"content": []any{
				map[string]any{"type": "thinking", "thinking": "Checking workspace"},
				map[string]any{
					"type":  "tool_use",
					"id":    "toolu_1",
					"name":  "write_file",
					"input": map[string]any{"path": "out.txt", "content": "hello"},
				},
			},
			"usage": map[string]any{
				"input_tokens":                80,
				"output_tokens":               30,
				"cache_read_input_tokens":     20,
				"cache_creation_input_tokens": 10,
			},
		})
	}))
	defer anthSrv.Close()

	anthClient := NewHTTPClient(Config{
		Provider: ProviderAnthropic,
		BaseURL:  anthSrv.URL,
		APIKey:   testKey,
		Timeout:  5 * time.Second,
	})
	aResp, err := anthClient.Chat(context.Background(), ChatRequest{
		Model:        "claude-sonnet-4-20250514",
		SystemPrompt: "System",
		Messages:     []Message{{Role: "user", Content: "Write out.txt"}},
		Tools:        ToolDefinitions(),
		MaxTokens:    512,
	})
	if err != nil {
		t.Fatalf("Anthropic Chat failed: %v", err)
	}
	if len(aResp.ToolCalls) != 1 || aResp.ToolCalls[0].Name != "write_file" || aResp.Usage.CacheCreationTokens != 10 {
		t.Fatalf("unexpected Anthropic response: %+v", aResp)
	}

	// Secret redaction check
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "echoed key "+testKey+" Bearer "+testKey, http.StatusBadRequest)
	}))
	defer errSrv.Close()
	badClient := NewHTTPClient(Config{Provider: ProviderOpenAI, BaseURL: errSrv.URL, APIKey: testKey, Timeout: 5 * time.Second})
	_, err = badClient.Chat(context.Background(), ChatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "x"}}, MaxTokens: 16})
	if err == nil {
		t.Fatal("expected HTTP 400 error")
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatalf("API key leaked in error message: %s", err.Error())
	}
}

func TestRunnerStopHookRetryMaxStepsAndTranscripts(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	claudeDir := filepath.Join(root, "claude")
	codexDir := filepath.Join(root, "codex")
	hookLog := filepath.Join(root, "hooks.jsonl")
	_ = os.MkdirAll(workDir, 0o755)
	_ = os.MkdirAll(claudeDir, 0o755)
	_ = os.MkdirAll(codexDir, 0o755)

	// Claude settings with a Stop hook that blocks once when stop_hook_active=false
	settingsPath := filepath.Join(root, "settings.json")
	settingsDoc := map[string]any{
		"hooks": map[string]any{
			"Stop": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": `body=$(cat); case "$body" in *'"stop_hook_active":false'*) printf '{"decision":"block","reason":"Please finalize file"}';; *) printf '{}';; esac`,
						},
					},
				},
			},
		},
	}
	sb, _ := json.Marshal(settingsDoc)
	_ = os.WriteFile(settingsPath, sb, 0o644)

	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turn.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "First draft without finalizing."},
				}},
				"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 10},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":   "call_finalize",
							"type": "function",
							"function": map[string]any{
								"name":      "write_file",
								"arguments": `{"path":"final.txt","content":"done after stop block"}`,
							},
						}},
					},
				}},
				"usage": map[string]any{"prompt_tokens": 70, "completion_tokens": 20},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "Finalized final.txt cleanly."},
				}},
				"usage": map[string]any{"prompt_tokens": 90, "completion_tokens": 15},
			})
		}
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	cfg := Config{
		Engine:         "claude",
		Provider:       ProviderOpenAI,
		BaseURL:        srv.URL,
		APIKey:         "sk-secret-never-appear-in-transcript",
		Model:          "deepseek-chat",
		WorkDir:        workDir,
		ClaudeDir:      claudeDir,
		CodexDir:       codexDir,
		SessionID:      "unit-cc-001",
		SettingsFile:   settingsPath,
		HookLogFile:    hookLog,
		InitialPrompt:  "Create final.txt",
		NonInteractive: true,
		ExitOnDone:     true,
		MaxSteps:       6,
		Timeout:        15 * time.Second,
	}
	runner, err := NewRunner(cfg, nil, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run failed: %v (stderr=%s)", err, stderr.String())
	}
	if summary.Steps != 3 || summary.ToolCalls != 1 {
		t.Fatalf("expected 3 steps & 1 tool call (with Stop block retry), got %+v", summary)
	}
	b, err := os.ReadFile(filepath.Join(workDir, "final.txt"))
	if err != nil || string(b) != "done after stop block" {
		t.Fatalf("unexpected final.txt: %q err=%v", string(b), err)
	}

	// Verify Claude JSONL transcript parses cleanly via internal/transcript.Streamer.
	streamer := transcript.NewStreamer(transcript.StreamerOptions{
		StateDir:  root,
		ClaudeDir: claudeDir,
		CodexDir:  codexDir,
	})
	turns, err := streamer.ReadTurns("claude", "unit-cc-001", transcript.ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns(claude): %v", err)
	}
	if turns.TotalTurns < 2 {
		t.Fatalf("expected >=2 turns in transcript, got %d", turns.TotalTurns)
	}
	rawTranscript, _ := os.ReadFile(summary.TranscriptPath)
	if strings.Contains(string(rawTranscript), cfg.APIKey) {
		t.Fatal("API key leaked into transcript JSONL")
	}

	// Verify maxSteps guardrail terminates an infinite tool-call loop cleanly.
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []any{map[string]any{
						"id":   "call_loop",
						"type": "function",
						"function": map[string]any{
							"name":      "read_file",
							"arguments": `{"path":"final.txt"}`,
						},
					}},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 5},
		})
	}))
	defer loopSrv.Close()

	cfgLoop := cfg
	cfgLoop.Engine = "codex"
	cfgLoop.BaseURL = loopSrv.URL
	cfgLoop.SessionID = "unit-cdx-maxsteps"
	cfgLoop.MaxSteps = 2
	cfgLoop.SettingsFile = ""
	loopRunner, err := NewRunner(cfgLoop, nil, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	loopSummary, err := loopRunner.Run(context.Background())
	if err != nil {
		t.Fatalf("maxSteps loop returned unexpected error: %v", err)
	}
	if loopSummary.Steps != 2 || loopSummary.StopReason != "max_steps" {
		t.Fatalf("expected max_steps stop after 2 steps, got %+v", loopSummary)
	}
	cdxTurns, err := streamer.ReadTurns("codex", "unit-cdx-maxsteps", transcript.ReadTurnsOptions{})
	if err != nil || cdxTurns.TotalTurns < 1 {
		t.Fatalf("expected readable codex rollout transcript, err=%v turns=%+v", err, cdxTurns)
	}
}

func TestRunnerTokenBudgetStopHookRedactionAndStopBlockMaxSteps(t *testing.T) {
	// 1. Verify MaxTotalTokens hard cap in Config.Normalize.
	cfgCap := Config{MaxTotalTokens: 999999999}
	cfgCap.Normalize()
	if cfgCap.MaxTotalTokens != HardCapMaxTotalTokens {
		t.Fatalf("expected MaxTotalTokens clamped to %d, got %d", HardCapMaxTotalTokens, cfgCap.MaxTotalTokens)
	}

	// 2. Verify max_tokens_budget fires Stop hook AND PostToolUse stdin redacts cfg.APIKey.
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	claudeDir := filepath.Join(root, "claude")
	postToolCapture := filepath.Join(root, "post-tool-stdin.json")
	hookLog := filepath.Join(root, "hooks.jsonl")
	_ = os.MkdirAll(workDir, 0o755)
	_ = os.MkdirAll(claudeDir, 0o755)

	const customKey = "non-sk-provider-secret-424242"
	settingsPath := filepath.Join(root, "settings.json")
	settingsDoc := map[string]any{
		"hooks": map[string]any{
			"PostToolUse": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{"type": "command", "command": "cat > " + postToolCapture},
					},
				},
			},
			"Stop": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{"type": "command", "command": "cat >/dev/null && echo budget-stop-fired"},
					},
				},
			},
		},
	}
	sb, _ := json.Marshal(settingsDoc)
	_ = os.WriteFile(settingsPath, sb, 0o644)

	budgetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []any{map[string]any{
						"id":   "call_echo",
						"type": "function",
						"function": map[string]any{
							"name":      "run_cmd",
							"arguments": `{"command":"echo","args":["leaked=` + customKey + `"]}`,
						},
					}},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 500, "completion_tokens": 500},
		})
	}))
	defer budgetSrv.Close()

	var stdout, stderr bytes.Buffer
	runner, err := NewRunner(Config{
		Engine:         "claude",
		Provider:       ProviderOpenAI,
		BaseURL:        budgetSrv.URL,
		APIKey:         customKey,
		Model:          "deepseek-chat",
		WorkDir:        workDir,
		ClaudeDir:      claudeDir,
		SessionID:      "unit-budget-001",
		SettingsFile:   settingsPath,
		HookLogFile:    hookLog,
		InitialPrompt:  "Trigger budget cap",
		NonInteractive: true,
		ExitOnDone:     true,
		MaxSteps:       5,
		MaxTotalTokens: 100,
		Timeout:        10 * time.Second,
	}, nil, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	sum, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}
	if sum.StopReason != "max_tokens_budget" {
		t.Fatalf("expected stop_reason=max_tokens_budget, got %q", sum.StopReason)
	}
	rawHooks, _ := os.ReadFile(hookLog)
	if !strings.Contains(string(rawHooks), `"event":"Stop"`) || !strings.Contains(string(rawHooks), "budget-stop-fired") {
		t.Fatalf("expected Stop hook to fire on max_tokens_budget exit:\n%s", string(rawHooks))
	}
	capturedStdin, _ := os.ReadFile(postToolCapture)
	if strings.Contains(string(capturedStdin), customKey) || !strings.Contains(string(capturedStdin), "[REDACTED]") {
		t.Fatalf("expected PostToolUse stdin to redact cfg.APIKey, got:\n%s", string(capturedStdin))
	}

	// 3. Verify Stop block retry resets StopReason so hitting MaxSteps reports "max_steps".
	blockSettings := filepath.Join(root, "block-settings.json")
	blockDoc := map[string]any{
		"hooks": map[string]any{
			"Stop": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": `body=$(cat); case "$body" in *'"stop_hook_active":false'*) printf '{"decision":"block","reason":"Retry once"}';; *) printf '{}';; esac`,
						},
					},
				},
			},
		},
	}
	bb, _ := json.Marshal(blockDoc)
	_ = os.WriteFile(blockSettings, bb, 0o644)

	var retryTurn atomic.Int32
	retrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := retryTurn.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "Early stop"},
				}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []any{map[string]any{
						"id":   "call_after_block",
						"type": "function",
						"function": map[string]any{
							"name":      "run_cmd",
							"arguments": `{"command":"pwd"}`,
						},
					}},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer retrySrv.Close()

	retryRunner, err := NewRunner(Config{
		Engine:         "claude",
		Provider:       ProviderOpenAI,
		BaseURL:        retrySrv.URL,
		APIKey:         customKey,
		Model:          "deepseek-chat",
		WorkDir:        workDir,
		ClaudeDir:      claudeDir,
		SessionID:      "unit-stop-retry-maxsteps",
		SettingsFile:   blockSettings,
		InitialPrompt:  "Stop then retry until maxSteps",
		NonInteractive: true,
		ExitOnDone:     true,
		MaxSteps:       2,
		Timeout:        10 * time.Second,
	}, nil, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	retrySum, err := retryRunner.Run(context.Background())
	if err != nil {
		t.Fatalf("retry runner failed: %v", err)
	}
	if retrySum.StopReason != "max_steps" {
		t.Fatalf("expected StopReason=max_steps after Stop block retry, got %q", retrySum.StopReason)
	}
}
