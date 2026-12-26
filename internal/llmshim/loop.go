package llmshim

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

// RunSummary captures metrics and final status from a Runner execution.
type RunSummary struct {
	Engine         string     `json:"engine"`
	Provider       string     `json:"provider"`
	Model          string     `json:"model"`
	SessionID      string     `json:"session_id"`
	TranscriptPath string     `json:"transcript_path"`
	Steps          int        `json:"steps"`
	ToolCalls      int        `json:"tool_calls"`
	Reported       bool       `json:"reported"`
	TotalUsage     TokenUsage `json:"total_usage"`
	FinalText      string     `json:"final_text"`
	StopReason     string     `json:"stop_reason"`
}

// Runner executes the sandboxed LLM agentic loop while emulating Claude Code or Codex CLI.
type Runner struct {
	Config     Config
	Client     Client
	Sandbox    *Sandbox
	Hooks      *HookRunner
	Transcript *TranscriptWriter
	In         io.Reader
	Out        io.Writer
	ErrOut     io.Writer
}

// NewRunner constructs a Runner from Config.
func NewRunner(cfg Config, client Client, in io.Reader, out, errOut io.Writer) (*Runner, error) {
	cfg.Normalize()
	sb, err := NewSandbox(cfg)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = NewHTTPClient(cfg)
	}
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}
	return &Runner{
		Config:     cfg,
		Client:     client,
		Sandbox:    sb,
		Hooks:      NewHookRunner(cfg),
		Transcript: NewTranscriptWriter(cfg),
		In:         in,
		Out:        out,
		ErrOut:     errOut,
	}, nil
}

// Run executes the agentic loop under strict step, token, and timeout guardrails.
func (r *Runner) Run(parentCtx context.Context) (*RunSummary, error) {
	ctx, cancel := context.WithTimeout(parentCtx, r.Config.Timeout)
	defer cancel()

	// 1. Emit authentic engine startup header so Curia's `ScreenUp` check succeeds immediately.
	r.renderBanner()

	// 2. Fire SessionStart hook and fold any injected worker rules into the system prompt.
	startResults := r.Hooks.Fire(ctx, "SessionStart", map[string]any{
		"source": "startup",
	})
	systemPrompt := r.buildSystemPrompt(ExtractAdditionalContext(startResults))

	// 3. Determine initial user prompt (CLI positional prompt / initial.md / stdin).
	userPrompt := strings.TrimSpace(r.Config.InitialPrompt)
	if userPrompt == "" && r.Config.InitialFile != "" {
		userPrompt = fmt.Sprintf("Read %s and complete the task described there.", r.Config.InitialFile)
	}
	if userPrompt == "" && r.Config.NonInteractive && r.In != nil {
		if b, err := io.ReadAll(io.LimitReader(r.In, 256*1024)); err == nil {
			userPrompt = strings.TrimSpace(string(b))
		}
	}
	if userPrompt == "" {
		return nil, errors.New("no initial prompt provided")
	}

	// 4. Fire Codex UserPromptSubmit hook (transitions STARTING -> PROGRESS in Curia).
	if r.Config.Engine == "codex" {
		r.Hooks.Fire(ctx, "UserPromptSubmit", map[string]any{
			"prompt": userPrompt,
		})
	}

	r.Transcript.WriteUserMessage(userPrompt)

	messages := []Message{
		{Role: "user", Content: userPrompt},
	}
	tools := ToolDefinitions()

	summary := &RunSummary{
		Engine:         r.Config.Engine,
		Provider:       r.Config.Provider,
		Model:          r.Config.Model,
		SessionID:      r.Config.SessionID,
		TranscriptPath: r.Transcript.Path,
	}

	stopRetries := 0
	for step := 1; step <= r.Config.MaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			summary.StopReason = "timeout"
			return summary, fmt.Errorf("agentic loop cancelled: %w", err)
		}

		resp, err := r.Client.Chat(ctx, ChatRequest{
			Model:        r.Config.Model,
			SystemPrompt: systemPrompt,
			Messages:     messages,
			Tools:        tools,
			MaxTokens:    r.Config.MaxTokens,
		})
		if err != nil {
			safeErr := RedactSecrets(err.Error(), r.Config.APIKey)
			fmt.Fprintf(r.ErrOut, "[curia-llm-shim] LLM error at step %d: %s\n", step, safeErr)
			return summary, errors.New(safeErr)
		}

		summary.Steps = step
		summary.TotalUsage.InputTokens += resp.Usage.InputTokens
		summary.TotalUsage.OutputTokens += resp.Usage.OutputTokens
		summary.TotalUsage.CacheReadTokens += resp.Usage.CacheReadTokens
		summary.TotalUsage.CacheCreationTokens += resp.Usage.CacheCreationTokens

		// Handle tool calls if any.
		if len(resp.ToolCalls) > 0 {
			messages = append(messages, Message{
				Role:      "assistant",
				Content:   resp.Content,
				Reasoning: resp.Reasoning,
				ToolCalls: resp.ToolCalls,
			})

			for _, tc := range resp.ToolCalls {
				summary.ToolCalls++
				r.Transcript.WriteToolUse(tc, resp.Reasoning)

				var inputMap map[string]any
				_ = json.Unmarshal([]byte(tc.Arguments), &inputMap)
				if inputMap == nil {
					inputMap = map[string]any{}
				}
				r.Hooks.Fire(ctx, "PreToolUse", map[string]any{
					"tool_name":  tc.Name,
					"tool_input": inputMap,
				})

				execRes := r.Sandbox.Execute(ctx, tc)
				execRes.Output = RedactSecrets(execRes.Output, r.Config.APIKey)
				if execRes.Reported {
					summary.Reported = true
				}
				r.Transcript.WriteToolResult(tc.ID, execRes.Output, execRes.IsError)

				r.Hooks.Fire(ctx, "PostToolUse", map[string]any{
					"tool_name":     tc.Name,
					"tool_input":    inputMap,
					"tool_response": execRes.Output,
				})

				messages = append(messages, Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					ToolName:   tc.Name,
					Content:    execRes.Output,
					IsError:    execRes.IsError,
				})
			}

			if summary.TotalUsage.Total() >= r.Config.MaxTotalTokens {
				summary.StopReason = "max_tokens_budget"
				r.Hooks.Fire(ctx, "Stop", map[string]any{
					"stop_hook_active": true,
				})
				break
			}
			continue
		}

		// Final assistant text turn.
		finalText := strings.TrimSpace(resp.Content)
		if finalText == "" {
			finalText = "Task completed."
		}
		summary.FinalText = RedactSecrets(finalText, r.Config.APIKey)
		summary.StopReason = resp.StopReason
		if summary.StopReason == "" {
			summary.StopReason = "end_turn"
		}

		r.Transcript.WriteAssistantResponse(summary.FinalText, resp.Reasoning, resp.Usage)
		fmt.Fprintf(r.Out, "\n%s\n", summary.FinalText)

		messages = append(messages, Message{
			Role:    "assistant",
			Content: summary.FinalText,
		})

		stopResults := r.Hooks.Fire(ctx, "Stop", map[string]any{
			"stop_hook_active": stopRetries > 0,
		})
		if blocked, reason := ExtractStopBlock(stopResults); blocked && stopRetries < 1 && step < r.Config.MaxSteps {
			stopRetries++
			summary.StopReason = ""
			r.Transcript.WriteUserMessage(reason)
			messages = append(messages, Message{Role: "user", Content: reason})
			continue
		}
		break
	}

	if summary.Steps >= r.Config.MaxSteps && summary.StopReason == "" {
		summary.StopReason = "max_steps"
		r.Hooks.Fire(ctx, "Stop", map[string]any{
			"stop_hook_active": true,
		})
	}

	r.renderIdlePrompt()

	// When running interactively inside tmux (unless ExitOnDone/NonInteractive), stay alive
	// quietly at the idle prompt until SIGTERM/SIGINT/EOF so `curia status`/`archive`/`close`
	// observe a realistic live worker pane.
	if !r.Config.NonInteractive && !r.Config.ExitOnDone {
		r.waitInteractive(parentCtx)
	}
	return summary, nil
}

func (r *Runner) buildSystemPrompt(hookContext string) string {
	var parts []string
	parts = append(parts, fmt.Sprintf(
		"You are an autonomous Curia worker running via %s in workspace %s (worker name: %s). "+
			"Use read_file to read the task file (initial.md), write_file to create or update files inside the workspace, "+
			"and run_cmd or curia_report to submit your final DONE report via `curia report %s`. "+
			"Always complete the task concisely and call `curia report` with TYPE: DONE before your final text reply.",
		r.Config.Engine, r.Config.WorkDir, r.Config.WorkerName, r.Config.WorkerName,
	))
	if r.Config.SystemPromptFile != "" {
		if b, err := os.ReadFile(r.Config.SystemPromptFile); err == nil {
			if s := strings.TrimSpace(string(b)); s != "" {
				parts = append(parts, s)
			}
		}
	}
	if strings.TrimSpace(r.Config.SystemPrompt) != "" {
		parts = append(parts, strings.TrimSpace(r.Config.SystemPrompt))
	}
	if strings.TrimSpace(hookContext) != "" {
		parts = append(parts, strings.TrimSpace(hookContext))
	}
	return strings.Join(parts, "\n\n")
}

func (r *Runner) renderBanner() {
	switch r.Config.Engine {
	case "codex":
		fmt.Fprintf(r.Out, "OpenAI Codex (v0.1.0-llmshim)\nmodel: %s  dir: %s\n", r.Config.Model, r.Config.WorkDir)
	default:
		fmt.Fprintf(r.Out, "Claude Code (llmshim) · %s\n> Ready in %s\n", r.Config.Model, r.Config.WorkDir)
	}
}

func (r *Runner) renderIdlePrompt() {
	switch r.Config.Engine {
	case "codex":
		fmt.Fprintf(r.Out, "\n› \n  %s · %s\n", r.Config.Model, r.Config.WorkDir)
	default:
		fmt.Fprintf(r.Out, "\n❯ \n  bypass permissions on (shift+tab to cycle) · %s\n", r.Config.Model)
	}
}

func (r *Runner) waitInteractive(ctx context.Context) {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	eofCh := make(chan struct{})
	if r.In != nil {
		go func() {
			sc := bufio.NewScanner(r.In)
			for sc.Scan() {
				// Stay alive on idle prompt until EOF or termination signal.
			}
			close(eofCh)
		}()
	}

	select {
	case <-ctx.Done():
	case <-sigCh:
	case <-eofCh:
	}
}

// InstallSymlinkShims creates `claude` and `codex` symlinks in binDir pointing to shimBin.
func InstallSymlinkShims(binDir, shimBin string) (map[string]string, error) {
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return nil, err
	}
	absShim, err := filepath.Abs(shimBin)
	if err != nil {
		return nil, err
	}
	created := map[string]string{}
	for _, name := range []string{"claude", "codex"} {
		link := filepath.Join(binDir, name)
		_ = os.Remove(link)
		if err := os.Symlink(absShim, link); err != nil {
			return nil, fmt.Errorf("symlink %s -> %s: %w", link, absShim, err)
		}
		created[name] = link
	}
	return created, nil
}

const helpText = `usage: curia-llm-shim [options] [prompt...]

Pure-Go LLM-backed Mock Claude / Codex CLI shim for Curia Layer-2 E2E testing.
Supports argv[0] symlink dispatch as 'claude' or 'codex'.

Providers:
  openai     OpenAI-compatible Chat Completions (default; natively supports DeepSeek API)
  anthropic  Anthropic Messages API (/v1/messages)

Environment variables:
  CURIA_LLM_PROVIDER     openai | anthropic
  CURIA_LLM_BASE_URL     API base URL (default: https://api.deepseek.com)
  CURIA_LLM_API_KEY      API key (also reads DEEPSEEK_API_KEY / OPENAI_API_KEY / ANTHROPIC_API_KEY)
  CURIA_LLM_MODEL        Model override (default: deepseek-chat)
  CURIA_LLM_MAX_STEPS    Maximum agentic steps (default: 12, cap: 50)
  CURIA_LLM_MAX_TOKENS   Max completion tokens per step (default: 2048, cap: 16384)
  CURIA_LLM_TIMEOUT      Overall execution timeout (default: 120s, cap: 10m)
  CURIA_LLM_HOOK_LOG     Optional JSONL path for hook audit logs
  CURIA_LLM_EXIT_ON_DONE Exit immediately after final turn & Stop hook
`

// RunCLI parses argv, runs the LLM shim, and returns the process exit code.
func RunCLI(argv []string) int {
	return RunCLIWithIO(argv, os.Stdin, os.Stdout, os.Stderr)
}

// RunCLIWithIO runs the LLM shim with explicit I/O streams.
func RunCLIWithIO(argv []string, in io.Reader, out, errOut io.Writer) int {
	cfg, showHelp, err := ParseCLIArgs(argv)
	if err != nil {
		fmt.Fprintf(errOut, "curia-llm-shim: %v\n", err)
		return 2
	}
	if showHelp {
		_, _ = io.WriteString(out, helpText)
		return 0
	}
	runner, err := NewRunner(cfg, nil, in, out, errOut)
	if err != nil {
		fmt.Fprintf(errOut, "curia-llm-shim: %v\n", err)
		return 2
	}
	if _, err := runner.Run(context.Background()); err != nil {
		return 1
	}
	return 0
}
