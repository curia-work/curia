package agents

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/curia-work/curia/internal/config"
)

var (
	// CodexFixedArgs suppress interactive startup update prompts and full-access warnings.
	CodexFixedArgs = []string{
		"-c", "check_for_update_on_startup=false",
		"-c", "notice.hide_full_access_warning=true",
	}
	// DefaultCodexArgs are used when config.json does not specify `codex_args`.
	DefaultCodexArgs = []string{"--dangerously-bypass-approvals-and-sandbox"}

	codexProviderRE  = regexp.MustCompile(`(?m)^model_provider\s*=`)
	codexTrustRE     = regexp.MustCompile(`Do you trust the contents of this directory`)
	codexResumeDirRE = regexp.MustCompile(`Choose working directory to resume this session`)
	codexUpRE        = regexp.MustCompile(`(?m)OpenAI Codex \(v|^\s+\S.* · [~/]\S*\s*\z`)
)

// CodexAgent implements the built-in OpenAI Codex CLI core engine.
type CodexAgent struct{}

// NewCodexAgent constructs the built-in Codex engine adapter.
func NewCodexAgent() *CodexAgent {
	return &CodexAgent{}
}

func (c *CodexAgent) Spec() Spec {
	return Spec{
		ID:             "codex",
		Label:          "Codex",
		Describe:       "Codex（OpenAI 的 codex CLI）",
		External:       true,
		HasUsage:       true,
		SupportsRemote: false,
		Commands:       []string{"codex"},
		ModelKey:       "codex_worker_model",
		ResumeCmd:      "codex resume",
		InterruptKey:   "Escape",
		SendBusy:       "Codex takes it into the turn under way",
		Protocol:       "codex",
		HookEvents: map[string]string{
			"SessionStart":     "start",
			"UserPromptSubmit": "prompt",
			"Stop":             "stop",
		},
		Nags:         1,
		UpAfterSec:   2,
		StartWaitSec: 8,
		Source:       "builtin",
	}
}

func (c *CodexAgent) DefaultModel(cfg *config.Config) string {
	return configString(cfg, "codex_worker_model", "")
}

// CodexHome resolves $CODEX_HOME or ~/.codex.
func CodexHome(ctx *RuntimeContext) string {
	nctx := normalizeCtx(ctx)
	if d := strings.TrimSpace(nctx.Getenv("CODEX_HOME")); d != "" {
		return d
	}
	if h := nctx.home(); h != "" {
		return filepath.Join(h, ".codex")
	}
	return ".codex"
}

func (c *CodexAgent) Available(ctx *RuntimeContext, cfg *config.Config) Availability {
	return checkBaseAvailability(ctx, cfg, c.Spec(), func(nctx *RuntimeContext) string {
		home := CodexHome(nctx)
		if _, err := os.Stat(filepath.Join(home, "auth.json")); err == nil {
			return ""
		}
		if strings.TrimSpace(nctx.Getenv("OPENAI_API_KEY")) != "" {
			return ""
		}
		if b, err := os.ReadFile(filepath.Join(home, "config.toml")); err == nil {
			if codexProviderRE.Match(b) {
				return ""
			}
		}
		if langOf(cfg) == "en" {
			return fmt.Sprintf("codex isn't logged in (no %s/auth.json)", home)
		}
		return fmt.Sprintf("codex 没登录（没有 %s/auth.json）", home)
	})
}

func (c *CodexAgent) Preflight(_ *RuntimeContext, _ *config.Config, model string) PreflightResult {
	return PreflightResult{OK: true, ResolvedModel: model}
}

func (c *CodexAgent) CheckRoom(_ *RuntimeContext, _ *config.Config, _, _ string) error {
	return nil
}

func (c *CodexAgent) BuildCommand(ctx *RuntimeContext, req LaunchRequest) (CommandSpec, error) {
	_ = normalizeCtx(ctx)
	curiaHome := resolveCuriaHome(req.CuriaHome, req.Config)
	curiaBin := resolveCuriaBin(req.CuriaBin)

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = c.DefaultModel(req.Config)
	}

	argv := []string{"codex"}
	if model != "" && !strings.EqualFold(model, "default") {
		argv = append(argv, "-m", model)
	}
	argv = append(argv, CodexFixedArgs...)
	if _, ok := configSetting(req.Config, "codex_args"); ok {
		argv = append(argv, configStringSlice(req.Config, "codex_args", nil)...)
	} else {
		argv = append(argv, DefaultCodexArgs...)
	}
	argv = append(argv, req.ExtraArgs...)

	// `resume <id>` must come after all options (Codex CLI rejects flags after `resume`).
	if req.ResumeID != "" {
		argv = append(argv, c.ResumeArgs(req.ResumeID)...)
	}
	if req.IncludePrompt && req.WorkerDir != "" {
		initialPath := filepath.Join(req.WorkerDir, "initial.md")
		if req.Remote != nil && req.Remote.InitialMD != "" {
			initialPath = req.Remote.InitialMD
		}
		argv = append(argv, PointerMessage(initialPath, langOf(req.Config)))
	}

	env := map[string]string{
		"CURIA_WORKER": req.WorkerName,
		"CURIA_HOME":   curiaHome,
	}
	shellCmd := FormatShellCommand(env, argv)
	spawnCmd := fmt.Sprintf("%s; CURIA_RC=$? %s hook agent-exit %s",
		shellCmd, ShellQuote(curiaBin), ShellQuote(req.WorkerName))

	return CommandSpec{
		Env:          env,
		Argv:         argv,
		ShellCommand: shellCmd,
		SpawnCommand: spawnCmd,
	}, nil
}

func (c *CodexAgent) ResumeArgs(resumeID string) []string {
	sid := strings.TrimSpace(resumeID)
	if sid == "" {
		return nil
	}
	return []string{"resume", sid}
}

func (c *CodexAgent) ResumeHint(resumeID string) string {
	sid := strings.TrimSpace(resumeID)
	if sid == "" {
		return "codex resume"
	}
	return "codex resume " + sid
}

// CodexSessionFile locates the rollout JSONL for sid under `$CODEX_HOME/sessions/*/*/*/rollout-*-<sid>.jsonl`.
func CodexSessionFile(ctx *RuntimeContext, sessionID string) string {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || strings.ContainsAny(sid, `/\`) || strings.Contains(sid, "..") {
		return ""
	}
	pattern := filepath.Join(CodexHome(ctx), "sessions", "*", "*", "*", "rollout-*-"+sid+".jsonl")
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return ""
	}
	return matches[0]
}

func (c *CodexAgent) ConversationExists(ctx *RuntimeContext, sessionID string) bool {
	return CodexSessionFile(ctx, sessionID) != ""
}

func (c *CodexAgent) HooksFile(ctx *RuntimeContext) string {
	return filepath.Join(CodexHome(ctx), "hooks.json")
}

func (c *CodexAgent) InstallHooks(ctx *RuntimeContext, opts HookInstallOptions) (HookInstallResult, error) {
	nctx := normalizeCtx(ctx)
	path := opts.HooksFileOverride
	if path == "" {
		path = c.HooksFile(nctx)
	}
	return installGlobalHooksFile(
		path,
		map[string]any{"hooks": map[string]any{}},
		c.Spec().HookEvents,
		"codex",
		resolveCuriaBin(opts.CuriaBin),
		func(event, command string) map[string]any {
			entry := map[string]any{
				"type":    "command",
				"command": command,
			}
			if event == "SessionStart" {
				// Prevent Codex from truncating the full worker rules prompt at ~2500 tokens.
				entry["additionalContextLimit"] = 0
			}
			return map[string]any{"hooks": []any{entry}}
		},
		nctx.Now(),
	)
}

func (c *CodexAgent) SessionIDFromPayload(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	if s, ok := payload["session_id"].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func (c *CodexAgent) StartReply(rules string) map[string]any {
	return map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "SessionStart",
			"additionalContext": rules,
		},
	}
}

func (c *CodexAgent) StopEvent(payload map[string]any) (string, int) {
	active := 0
	if b, ok := payload["stop_hook_active"].(bool); ok && b {
		active = 1
	}
	return "completed", active
}

func (c *CodexAgent) StopReply(reminder string) map[string]any {
	if reminder == "" {
		return map[string]any{}
	}
	return map[string]any{
		"decision": "block",
		"reason":   reminder,
	}
}

func (c *CodexAgent) EvaluateDialog(screen string) DialogAction {
	if codexTrustRE.MatchString(screen) && strings.Contains(screen, "Yes, continue") {
		return DialogAction{
			Kind:       "trust",
			AutoAnswer: true,
			Keys:       []string{"1"},
		}
	}
	if codexResumeDirRE.MatchString(screen) && strings.Contains(screen, "Use current directory") {
		return DialogAction{
			Kind:       "resume_dir",
			AutoAnswer: true,
			Keys:       []string{"2"},
		}
	}
	if strings.Contains(screen, "Hooks need review") {
		return DialogAction{
			Kind:       "hooks_review",
			AutoAnswer: false,
			Hint:       `This is Codex asking, once, to trust curia's hooks (worker rules and reports run through them): the user picks "2. Trust all and continue" in that window.`,
		}
	}
	return DialogAction{Kind: "none"}
}

func (c *CodexAgent) ScreenUp(screen string) bool {
	return codexUpRE.MatchString(strings.TrimRight(screen, "\r\n \t"))
}

func (c *CodexAgent) ModelMatches(_ *RuntimeContext, _ *config.Config, _, _ string) bool {
	return true
}
