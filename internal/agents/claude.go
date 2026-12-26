package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/config"
)

const (
	DefaultClaudeWorkerModel    = "claude-sonnet-5-5"
	DefaultClaudePermissionMode = "auto"
	ClaudeLongContextWindow     = 1_000_000
)

var (
	// DefaultClaudeArgs are applied to Claude Code workers and secretary unless
	// config.json explicitly sets `"claude_args": []`.
	DefaultClaudeArgs = []string{
		"--dangerously-skip-permissions",
		"--allow-dangerously-skip-permissions",
	}

	// ClaudeModelAliases maps shorthand aliases to default Claude model IDs when
	// ANTHROPIC_DEFAULT_<ALIAS>_MODEL is unset.
	ClaudeModelAliases = map[string]string{
		"opus":   "claude-opus-5-5",
		"sonnet": "claude-sonnet-5-5",
		"haiku":  "claude-haiku-5-5",
		"fable":  "claude-fable-5-1",
	}

	claudeOneMSuffixRE = regexp.MustCompile(`(?i)\[1m\]$`)
	claudeCreditsRE    = regexp.MustCompile(`(?i)(?:usage\s+credits|Continue\s+with\b.*Switch\s+to\b|Switch\s+to\b.*\band\s+continue)`)
	claudeUpRE         = regexp.MustCompile(`(?m)(?:^|\s)[>❯]\s|bypass permissions|accept edits|for shortcuts`)
)

// ClaudeAgent implements the built-in Claude Code core engine.
type ClaudeAgent struct {
	freshMu    sync.Mutex
	freshCache map[string][]string
}

// NewClaudeAgent constructs the built-in Claude Code engine adapter.
func NewClaudeAgent() *ClaudeAgent {
	return &ClaudeAgent{
		freshCache: map[string][]string{},
	}
}

func (c *ClaudeAgent) Spec() Spec {
	return Spec{
		ID:             "claude",
		Label:          "Claude Code",
		Describe:       "Claude Code",
		External:       false,
		HasUsage:       true,
		SupportsRemote: false,
		Commands:       []string{"claude"},
		ModelKey:       "worker_model",
		ResumeCmd:      "claude --resume",
		InterruptKey:   "Escape",
		SendBusy:       "delivered via SendMessage or queued until idle",
		Protocol:       "claude",
		HookEvents: map[string]string{
			"SessionStart":      "start",
			"PreToolUse":        "pre-tool",
			"PostToolUse":       "post-tool",
			"PermissionRequest": "permission",
			"Notification":      "notification",
			"Stop":              "stop",
			"StopFailure":       "stop-failure",
		},
		Nags:         1,
		UpAfterSec:   2,
		StartWaitSec: 8,
		Source:       "builtin",
	}
}

func (c *ClaudeAgent) DefaultModel(cfg *config.Config) string {
	return configString(cfg, "worker_model", DefaultClaudeWorkerModel)
}

func (c *ClaudeAgent) Available(ctx *RuntimeContext, cfg *config.Config) Availability {
	return checkBaseAvailability(ctx, cfg, c.Spec(), nil)
}

func (c *ClaudeAgent) Preflight(_ *RuntimeContext, _ *config.Config, model string) PreflightResult {
	return PreflightResult{OK: true, ResolvedModel: model}
}

func (c *ClaudeAgent) CheckRoom(_ *RuntimeContext, _ *config.Config, _, _ string) error {
	return nil
}

// ClaudeExtraArgs returns configured `claude_args` (defaults to DefaultClaudeArgs;
// explicit `[]` in config.json omits default flags).
func ClaudeExtraArgs(cfg *config.Config) []string {
	if _, ok := configSetting(cfg, "claude_args"); !ok {
		return append([]string(nil), DefaultClaudeArgs...)
	}
	return configStringSlice(cfg, "claude_args", nil)
}

// FreshPromptArgs checks `claude --help` for `--system-prompt-snapshot` and
// returns `["--system-prompt-snapshot", "off"]` when supported (cached per binary).
func (c *ClaudeAgent) FreshPromptArgs(ctx *RuntimeContext) []string {
	nctx := normalizeCtx(ctx)
	bin, err := nctx.LookPath("claude")
	if err != nil || bin == "" {
		return nil
	}
	c.freshMu.Lock()
	if cached, ok := c.freshCache[bin]; ok {
		c.freshMu.Unlock()
		return append([]string(nil), cached...)
	}
	c.freshMu.Unlock()

	rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := nctx.RunCmd(rctx, "", nil, bin, "--help")
	var result []string
	if err == nil && strings.Contains(string(out), "--system-prompt-snapshot") {
		result = []string{"--system-prompt-snapshot", "off"}
	}
	c.freshMu.Lock()
	c.freshCache[bin] = result
	c.freshMu.Unlock()
	return append([]string(nil), result...)
}

// ApplyContextWindow updates `<settingsPath>` with `modelSettings.<id>.autoCompactWindow = 1000000`
// when model ends in `[1m]` (resolving aliases via `ANTHROPIC_DEFAULT_<ALIAS>_MODEL` or
// ClaudeModelAliases). Leaves settings untouched for non-[1m] models or missing files.
func ApplyContextWindow(ctx *RuntimeContext, settingsPath, model string) error {
	if settingsPath == "" || !claudeOneMSuffixRE.MatchString(strings.TrimSpace(model)) {
		return nil
	}
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	nctx := normalizeCtx(ctx)
	base := claudeOneMSuffixRE.ReplaceAllString(strings.TrimSpace(model), "")
	aliasEnv := nctx.Getenv("ANTHROPIC_DEFAULT_" + strings.ToUpper(base) + "_MODEL")
	resolved := aliasEnv
	if resolved == "" {
		if mapped, ok := ClaudeModelAliases[strings.ToLower(base)]; ok {
			resolved = mapped
		} else {
			resolved = base
		}
	}
	resolved = claudeOneMSuffixRE.ReplaceAllString(strings.TrimSpace(resolved), "")

	idSet := map[string]bool{base: true}
	if resolved != "" {
		idSet[resolved] = true
	}
	ids := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var conf map[string]any
	if err := json.Unmarshal(raw, &conf); err != nil {
		return fmt.Errorf("parse claude settings %s: %w", settingsPath, err)
	}
	if conf == nil {
		conf = map[string]any{}
	}
	ms, _ := conf["modelSettings"].(map[string]any)
	if ms == nil {
		ms = map[string]any{}
	}
	for _, id := range ids {
		ms[id] = map[string]any{"autoCompactWindow": ClaudeLongContextWindow}
	}
	conf["modelSettings"] = ms

	out, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	tmp := fmt.Sprintf("%s.curia-tmp.%d", settingsPath, os.Getpid())
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, settingsPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ClaudeWorkerSettingsOptions configures per-worker Claude Code settings.json generation.
type ClaudeWorkerSettingsOptions struct {
	WorkerName          string
	WorkerDir           string
	CuriaHome           string
	CuriaBin            string
	AutoMemoryDirectory string
}

// BuildWorkerSettings returns the JSON-serializable map for a Claude Code worker's
// per-session `settings.json` with all 8 Curia hook events configured.
func (c *ClaudeAgent) BuildWorkerSettings(opts ClaudeWorkerSettingsOptions) map[string]any {
	curiaHome := resolveCuriaHome(opts.CuriaHome, nil)
	curiaBin := ShellQuote(resolveCuriaBin(opts.CuriaBin))
	qName := ShellQuote(opts.WorkerName)

	waitPerm := ShellQuote(filepath.Join(opts.WorkerDir, "waiting-permission"))
	afterRep := ShellQuote(filepath.Join(opts.WorkerDir, "after-report"))
	starting := ShellQuote(filepath.Join(opts.WorkerDir, "starting"))
	budgetGlobal := ShellQuote(filepath.Join(curiaHome, "budget.json"))
	budgetWorker := ShellQuote(filepath.Join(opts.WorkerDir, "budget_usd"))

	asking := map[string]any{
		"type":    "command",
		"command": fmt.Sprintf("%s hook worker-permission %s", curiaBin, qName),
	}
	answered := map[string]any{
		"matcher": "*",
		"hooks": []any{
			map[string]any{
				"type": "command",
				"command": fmt.Sprintf(
					"[ ! -e %s ] && [ ! -e %s ] && [ ! -e %s ] || %s hook worker-permission-done %s",
					waitPerm, afterRep, starting, curiaBin, qName,
				),
			},
		},
	}
	budget := map[string]any{
		"matcher": "*",
		"hooks": []any{
			map[string]any{
				"type": "command",
				"command": fmt.Sprintf(
					"[ ! -e %s ] && [ ! -e %s ] || %s hook worker-budget %s",
					budgetGlobal, budgetWorker, curiaBin, qName,
				),
			},
		},
	}

	conf := map[string]any{
		"hooks": map[string]any{
			"SessionStart": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": fmt.Sprintf("%s hook worker-session-start %s", curiaBin, qName),
						},
					},
				},
			},
			"PreToolUse": []any{
				budget,
				map[string]any{
					"matcher": "SendMessage",
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": fmt.Sprintf("%s hook worker-send %s", curiaBin, qName),
						},
					},
				},
			},
			"PermissionRequest": []any{
				map[string]any{"matcher": "*", "hooks": []any{asking}},
			},
			"Notification": []any{
				map[string]any{
					"matcher": "permission_prompt|elicitation_dialog|elicitation_url_dialog",
					"hooks":   []any{asking},
				},
			},
			"PostToolUse": []any{
				map[string]any{
					"matcher": "SendMessage",
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": fmt.Sprintf("%s hook worker-report %s", curiaBin, qName),
						},
					},
				},
				answered,
			},
			"PostToolUseFailure": []any{
				map[string]any{
					"matcher": "SendMessage",
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": fmt.Sprintf("%s hook worker-report %s", curiaBin, qName),
						},
					},
				},
				answered,
			},
			"PermissionDenied": []any{answered},
			"Stop": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": fmt.Sprintf("%s hook worker-stop %s", curiaBin, qName),
						},
					},
				},
			},
			"StopFailure": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"type":    "command",
							"command": fmt.Sprintf("%s hook worker-stop-failure %s", curiaBin, qName),
						},
					},
				},
			},
		},
	}
	if strings.TrimSpace(opts.AutoMemoryDirectory) != "" {
		conf["autoMemoryDirectory"] = strings.TrimSpace(opts.AutoMemoryDirectory)
	}
	return conf
}

func (c *ClaudeAgent) BuildCommand(ctx *RuntimeContext, req LaunchRequest) (CommandSpec, error) {
	nctx := normalizeCtx(ctx)
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = c.DefaultModel(req.Config)
	}
	permMode := configString(req.Config, "worker_permission_mode", DefaultClaudePermissionMode)
	settingsPath := ""
	promptPath := ""
	if req.WorkerDir != "" {
		settingsPath = filepath.Join(req.WorkerDir, "settings.json")
		promptPath = filepath.Join(req.WorkerDir, "prompt.md")
		if err := ApplyContextWindow(nctx, settingsPath, model); err != nil {
			return CommandSpec{}, err
		}
	}

	argv := []string{"claude"}
	if model != "" && !strings.EqualFold(model, "default") {
		argv = append(argv, "--model", model)
	}
	if req.WorkerName != "" {
		argv = append(argv, "-n", req.WorkerName)
	}
	argv = append(argv, "--permission-mode", permMode)
	argv = append(argv, ClaudeExtraArgs(req.Config)...)
	if settingsPath != "" {
		argv = append(argv, "--settings", settingsPath)
	}
	if promptPath != "" {
		argv = append(argv, "--append-system-prompt-file", promptPath)
	}
	argv = append(argv, c.FreshPromptArgs(nctx)...)
	argv = append(argv, req.ExtraArgs...)

	effort := strings.TrimSpace(req.Effort)
	if effort == "" && req.WorkerDir != "" {
		if b, err := os.ReadFile(filepath.Join(req.WorkerDir, "effort")); err == nil {
			effort = strings.TrimSpace(string(b))
		}
	}
	if effort != "" {
		argv = append(argv, "--effort", effort)
	}
	if req.ResumeID != "" {
		argv = append(argv, c.ResumeArgs(req.ResumeID)...)
	}
	if req.IncludePrompt && req.WorkerDir != "" {
		argv = append(argv, MentionMessage(filepath.Join(req.WorkerDir, "initial.md"), langOf(req.Config)))
	}

	shellCmd := FormatShellCommand(nil, argv)
	return CommandSpec{
		Argv:         argv,
		ShellCommand: shellCmd,
		SpawnCommand: shellCmd,
	}, nil
}

// BuildSecretaryCommand constructs the launch command for a Claude Code secretary.
func (c *ClaudeAgent) BuildSecretaryCommand(ctx *RuntimeContext, req SecretaryLaunchRequest) (CommandSpec, error) {
	nctx := normalizeCtx(ctx)
	curiaHome := resolveCuriaHome(req.CuriaHome, req.Config)
	argv := []string{"claude"}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = configString(req.Config, "secretary_model", "")
	}
	if model != "" && !strings.EqualFold(model, "default") {
		argv = append(argv, "--model", model)
	}
	if req.Config != nil && req.Config.SecretaryName != "" {
		argv = append(argv, "-n", req.Config.SecretaryName)
	}
	argv = append(argv, ClaudeExtraArgs(req.Config)...)
	if req.SettingsPath != "" {
		argv = append(argv, "--settings", req.SettingsPath)
	}
	if req.PromptFile != "" {
		argv = append(argv, "--append-system-prompt-file", req.PromptFile)
	}
	argv = append(argv, c.FreshPromptArgs(nctx)...)
	if req.ResumeID != "" {
		argv = append(argv, c.ResumeArgs(req.ResumeID)...)
	}
	argv = append(argv, req.ExtraArgs...)

	env := map[string]string{
		"CURIA_HOME": curiaHome,
	}
	shellCmd := FormatShellCommand(env, argv)
	return CommandSpec{
		Env:          env,
		Argv:         argv,
		ShellCommand: shellCmd,
		SpawnCommand: shellCmd,
	}, nil
}

func (c *ClaudeAgent) ResumeArgs(resumeID string) []string {
	if strings.TrimSpace(resumeID) == "" {
		return nil
	}
	return []string{"--resume", strings.TrimSpace(resumeID)}
}

func (c *ClaudeAgent) ResumeHint(resumeID string) string {
	if strings.TrimSpace(resumeID) == "" {
		return "claude --resume"
	}
	return "claude --resume " + strings.TrimSpace(resumeID)
}

func claudeConfigDir(ctx *RuntimeContext) string {
	nctx := normalizeCtx(ctx)
	if d := strings.TrimSpace(nctx.Getenv("CLAUDE_CONFIG_DIR")); d != "" {
		return d
	}
	if h := nctx.home(); h != "" {
		return filepath.Join(h, ".claude")
	}
	return ".claude"
}

func (c *ClaudeAgent) ConversationExists(ctx *RuntimeContext, sessionID string) bool {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || strings.ContainsAny(sid, `/\`) || strings.Contains(sid, "..") {
		return false
	}
	pattern := filepath.Join(claudeConfigDir(ctx), "projects", "*", sid+".jsonl")
	matches, err := filepath.Glob(pattern)
	return err == nil && len(matches) > 0
}

func (c *ClaudeAgent) HooksFile(_ *RuntimeContext) string {
	// Claude Code uses per-worker settings.json, not a global hooks.json.
	return ""
}

func (c *ClaudeAgent) InstallHooks(_ *RuntimeContext, _ HookInstallOptions) (HookInstallResult, error) {
	return HookInstallResult{}, nil
}

func (c *ClaudeAgent) SessionIDFromPayload(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	if s, ok := payload["session_id"].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func (c *ClaudeAgent) StartReply(rules string) map[string]any {
	if rules == "" {
		return map[string]any{}
	}
	return map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "SessionStart",
			"additionalContext": rules,
		},
	}
}

func (c *ClaudeAgent) StopEvent(payload map[string]any) (string, int) {
	active := 0
	if b, ok := payload["stop_hook_active"].(bool); ok && b {
		active = 1
	}
	return "completed", active
}

func (c *ClaudeAgent) StopReply(reminder string) map[string]any {
	if reminder == "" {
		return map[string]any{}
	}
	return map[string]any{
		"decision": "block",
		"reason":   reminder,
	}
}

func (c *ClaudeAgent) EvaluateDialog(screen string) DialogAction {
	if claudeCreditsRE.MatchString(screen) {
		return DialogAction{
			Kind:       "credits",
			AutoAnswer: false,
			Hint:       `Its model runs on usage credits, paid apart from the plan: "Continue with" pays for it, "Switch to" runs the plan's model instead.`,
		}
	}
	return DialogAction{Kind: "none"}
}

func (c *ClaudeAgent) ScreenUp(screen string) bool {
	return claudeUpRE.MatchString(strings.TrimRight(screen, "\r\n \t"))
}

func (c *ClaudeAgent) ModelMatches(_ *RuntimeContext, _ *config.Config, requested, shown string) bool {
	if requested == "" || shown == "" {
		return true
	}
	reqBase := claudeOneMSuffixRE.ReplaceAllString(strings.ToLower(strings.TrimSpace(requested)), "")
	normShown := strings.ToLower(strings.TrimSpace(shown))
	return reqBase == normShown || strings.Contains(normShown, reqBase) || strings.Contains(reqBase, normShown)
}
