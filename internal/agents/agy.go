package agents

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/curia-work/curia/internal/config"
)

const (
	DefaultAgyMaxRunning     = 4
	AgySystemMessageMaxBytes = 40_000
	AgyMacOptionEnv          = "AGY_CLI_MAC_OPTION_AS_ALT"
)

var (
	DefaultAgyArgs = []string{"--mode", "auto"}

	agyUpRE             = regexp.MustCompile(`(?i)\? for shortcuts|(?:ctrl\+c|esc) to (?:interrupt|cancel)`)
	agyTrustHeaderRE    = regexp.MustCompile(`(?i)^\s*Accessing workspace:(?:\s+\S.*)?$|Do you trust(?:\s+the\s+contents\s+of\s+this\s+(?:project|folder|workspace|directory)|\s+this\s+(?:folder|workspace|directory|project)|\s+the\s+files\s+in\s+this\s+(?:folder|workspace|directory|project))|Trust this (?:folder|workspace|directory|project)`)
	agyTrustOptYesRE    = regexp.MustCompile(`(?i)^\s*(?:[>❯›]\s*)?(?:1\.\s*)?Yes(?:,\s*(?:I\s+)?trust\b.*|\s*)$`)
	agyTrustOptNoRE     = regexp.MustCompile(`(?i)^\s*(?:[>❯›]\s*)?(?:2\.\s*)?No(?:,\s*(?:exit|quit)\b.*|\s*)$`)
	agyTrustSelectedRE  = regexp.MustCompile(`(?i)^\s*[>❯›]\s*(?:[1-3]\.\s*)?(?:Yes(?:,\s*(?:I\s+)?trust\b.*|\s*$)|No(?:,\s*(?:exit|quit)\b.*|\s*$))`)
	agyTrustNoSelRE     = regexp.MustCompile(`(?im)^\s*[>❯›]\s*(?:[1-3]\.\s*)?No\b`)
	agyTrustNavFooterRE = regexp.MustCompile(`(?i)Enter to (?:confirm|select)|Press enter to continue|(?:Use\s+)?(?:↑/↓|↑|↓|arrows?)\s*(?:to\s+)?navigate|\bNavigate\b.*\b(?:Confirm|Select)\b|\b(?:Confirm|Select)\b.*\bNavigate\b`)
	agyTrustFooterRE    = regexp.MustCompile(`(?i)Enter to (?:confirm|select)|Press enter to continue|Esc to (?:cancel|exit)|(?:Use\s+)?(?:↑/↓|↑|↓|arrows?)\s*(?:to\s+)?navigate|\bNavigate\b|\bConfirm\b`)
	agyNonTrustChromeRE = regexp.MustCompile(`(?i)\? for shortcuts|shift\+tab to cycle`)
	agyLiveTUIChromeRE  = regexp.MustCompile(`(?i)\? for shortcuts|shift\+tab to cycle|│\s*ctx\s+\d+%|\bauto\s*·\s*\S|[57][hd]\s+[▰▱]+`)
	agyQuotedPrefixRE   = regexp.MustCompile(`^\s*[●⏺⎿└├•]`)
	agySpinnerRE        = regexp.MustCompile(`^\s*[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏✻✶✳✢·]\s+\S`)
	agyRuleRE           = regexp.MustCompile(`^\s*[─━═┄┈\-]{12,}\s*$`)
	agyANSIRE           = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	agyStatuslineL2RE   = regexp.MustCompile(`(?i)^\s*(?:(?:5h|7d|(?:gemini|3p)-[a-z0-9_.-]+)\s+(?:[▰▱]+\s+)?\d+(?:\.\d+)?%(?:\s+⟳\d+[dhm](?:\d+[hm])*)?|↑\d+(?:\.\d+)?[kM]?\s+↓\d+(?:\.\d+)?[kM]?\s+⛁\d+(?:\.\d+)?[kM]?|\$\d+\.\d{2})(?:\s*│\s*(?:(?:5h|7d|(?:gemini|3p)-[a-z0-9_.-]+)\s+(?:[▰▱]+\s+)?\d+(?:\.\d+)?%(?:\s+⟳\d+[dhm](?:\d+[hm])*)?|↑\d+(?:\.\d+)?[kM]?\s+↓\d+(?:\.\d+)?[kM]?\s+⛁\d+(?:\.\d+)?[kM]?|\$\d+\.\d{2}))*\s*$`)
	agyStatuslineM1RE   = regexp.MustCompile(`(?i)^(?:ctx\s+\d+(?:\.\d+)?%|⛁\s+\d+(?:\.\d+)?%|⚠\d+(?:\.\d+)?[kM]?\s+/compact(?:·--new)?)$`)
	agyStatuslineHeadRE = regexp.MustCompile(`(?i)^(?:(?:(?:auto|plan|normal|ask|edit|yolo)\s*·\s*)?(?:(?:Gemini|Claude|Orchestrator|GPT|Gemma)\b[^│\n]{0,60}|(?:gemini|claude|gpt|gemma|orchestrator)-[a-z0-9._-]+)(?:\s*·\s*\d+\s+(?:sub|tasks?))*|(?:auto|plan|normal|ask|edit|yolo)(?:\s*·\s*[^│\n]{1,60})+)$`)
	agyCodexFooterRE    = regexp.MustCompile(`^\s+\S.* · [~/]\S*\s*$`)
)

// AgyAgent implements the built-in Antigravity CLI (`agy`) core engine.
type AgyAgent struct{}

// NewAgyAgent constructs the built-in Agy engine adapter.
func NewAgyAgent() *AgyAgent {
	return &AgyAgent{}
}

func (a *AgyAgent) Spec() Spec {
	return Spec{
		ID:             "agy",
		Label:          "Antigravity",
		Describe:       "Antigravity CLI（agy）",
		External:       true,
		HasUsage:       true,
		SupportsRemote: true,
		Commands:       []string{"agy"},
		ModelKey:       "agy_worker_model",
		ResumeCmd:      "agy --resume",
		InterruptKey:   "C-c",
		SendBusy:       "queued until its turn ends",
		Protocol:       "agy",
		HookEvents: map[string]string{
			"SessionStart":  "start",
			"PreInvocation": "prompt",
			"Stop":          "stop",
		},
		Nags:         1,
		UpAfterSec:   2,
		StartWaitSec: 8,
		Source:       "builtin",
	}
}

func (a *AgyAgent) DefaultModel(cfg *config.Config) string {
	return configString(cfg, "agy_worker_model", "")
}

// AgyDataDir resolves $AGY_DATA_DIR or ~/.gemini/antigravity-cli.
func AgyDataDir(ctx *RuntimeContext) string {
	nctx := normalizeCtx(ctx)
	if d := strings.TrimSpace(nctx.Getenv("AGY_DATA_DIR")); d != "" {
		return d
	}
	if h := nctx.home(); h != "" {
		return filepath.Join(h, ".gemini", "antigravity-cli")
	}
	return filepath.Join(".gemini", "antigravity-cli")
}

// AgyConfigDir resolves $AGY_CONFIG_DIR or ~/.gemini/config.
func AgyConfigDir(ctx *RuntimeContext) string {
	nctx := normalizeCtx(ctx)
	if d := strings.TrimSpace(nctx.Getenv("AGY_CONFIG_DIR")); d != "" {
		return d
	}
	if h := nctx.home(); h != "" {
		return filepath.Join(h, ".gemini", "config")
	}
	return filepath.Join(".gemini", "config")
}

// AgyMacOptionEnvValue returns the AGY_CLI_MAC_OPTION_AS_ALT value on non-macOS
// hosts (preventing agy from intercepting UTF-8 Chinese left quotes as Alt shortcuts),
// or "" on darwin where no override is needed.
func AgyMacOptionEnvValue(ctx *RuntimeContext) string {
	nctx := normalizeCtx(ctx)
	if nctx.GOOS == "darwin" {
		return ""
	}
	if val := nctx.Getenv(AgyMacOptionEnv); val != "" {
		return val
	}
	return "0"
}

// AgyMaxRunning returns the configured concurrency limit for agy workers
// (default 4; 0 disables the limit).
func AgyMaxRunning(cfg *config.Config) int {
	n, ok := configInt(cfg, "agy_max_running", DefaultAgyMaxRunning)
	if !ok {
		return DefaultAgyMaxRunning
	}
	if n < 0 {
		return 0
	}
	return n
}

func (a *AgyAgent) Available(ctx *RuntimeContext, cfg *config.Config) Availability {
	return checkBaseAvailability(ctx, cfg, a.Spec(), func(nctx *RuntimeContext) string {
		d := AgyDataDir(nctx)
		for _, f := range []string{"antigravity-oauth-token", "settings.json", "conversation_summaries.db"} {
			if _, err := os.Stat(filepath.Join(d, f)); err == nil {
				return ""
			}
		}
		if strings.TrimSpace(nctx.Getenv("GEMINI_API_KEY")) != "" {
			return ""
		}
		if langOf(cfg) == "en" {
			return fmt.Sprintf("agy isn't logged in (no %s/antigravity-oauth-token)", d)
		}
		return fmt.Sprintf("agy 未登录（没有 %s/antigravity-oauth-token）", d)
	})
}

func (a *AgyAgent) Preflight(_ *RuntimeContext, _ *config.Config, model string) PreflightResult {
	return PreflightResult{OK: true, ResolvedModel: model}
}

func (a *AgyAgent) CheckRoom(ctx *RuntimeContext, cfg *config.Config, action, excludeWorker string) error {
	nctx := normalizeCtx(ctx)
	limit := AgyMaxRunning(cfg)
	if limit <= 0 || nctx.ActiveWorkers == nil {
		return nil
	}
	busy := nctx.ActiveWorkers("agy", excludeWorker)
	if len(busy) >= limit {
		return fmt.Errorf("%s: %d Antigravity workers are already at work (%s), the limit (agy_max_running in config.json) is %d. Wait for one to finish",
			action, len(busy), strings.Join(busy, ", "), limit)
	}
	return nil
}

// BuildAgySettings builds the session-scoped `--settings` JSON object for agy
// (statusLine + hideActiveItems + altScreenMode + copyOnSelect) without mutating
// ~/.gemini/antigravity-cli/settings.json.
func BuildAgySettings(cfg *config.Config, statuslineCmd string) map[string]any {
	settings := map[string]any{}

	hideActive, hasHide := configSetting(cfg, "agy_hide_active_items")
	if !hasHide || !SettingOff(hideActive) {
		settings["hideActiveItems"] = true
	}

	copySel, hasCopy := configSetting(cfg, "agy_copy_on_select")
	if !hasCopy || !SettingOff(copySel) {
		settings["copyOnSelect"] = true
	}

	altRaw, hasAlt := configSetting(cfg, "agy_alt_screen_mode")
	altVal := "always"
	if hasAlt {
		switch x := altRaw.(type) {
		case bool:
			if x {
				altVal = "always"
			} else {
				altVal = ""
			}
		case string:
			s := strings.TrimSpace(x)
			if SettingOff(s) {
				altVal = ""
			} else {
				altVal = s
			}
		default:
			altVal = ""
		}
	}
	if altVal != "" {
		settings["altScreenMode"] = altVal
	}

	slEnabled, hasSL := configSetting(cfg, "agy_secretary_statusline")
	if (!hasSL || !SettingOff(slEnabled)) && strings.TrimSpace(statuslineCmd) != "" {
		settings["statusLine"] = map[string]any{
			"type":               "command",
			"command":            ShellQuote(strings.TrimSpace(statuslineCmd)),
			"enabled":            true,
			"stack_with_default": false,
		}
	}
	return settings
}

// WriteAgySettingsFile atomically writes `<curiaHome>/agy-secretary-settings.json`
// when settings are non-empty, returning its path (or "" if empty).
func WriteAgySettingsFile(curiaHome string, cfg *config.Config, statuslineCmd string) (string, error) {
	settings := BuildAgySettings(cfg, statuslineCmd)
	if len(settings) == 0 {
		return "", nil
	}
	if err := os.MkdirAll(curiaHome, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(curiaHome, "agy-secretary-settings.json")
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return path, nil
	}
	tmp := fmt.Sprintf("%s.curia-tmp.%d", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return path, nil
}

func resolveAgyArgs(cfg *config.Config) []string {
	if _, ok := configSetting(cfg, "agy_args"); ok {
		return configStringSlice(cfg, "agy_args", nil)
	}
	return append([]string(nil), DefaultAgyArgs...)
}

func (a *AgyAgent) BuildCommand(ctx *RuntimeContext, req LaunchRequest) (CommandSpec, error) {
	nctx := normalizeCtx(ctx)
	curiaHome := resolveCuriaHome(req.CuriaHome, req.Config)
	curiaBin := resolveCuriaBin(req.CuriaBin)

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = a.DefaultModel(req.Config)
	}

	agyArgs := resolveAgyArgs(req.Config)
	argv := []string{"agy"}
	if model != "" && !strings.EqualFold(model, "default") {
		argv = append(argv, "--model", model)
	}
	argv = append(argv, agyArgs...)

	if !hasCLIFlag(agyArgs, "--settings") && !hasCLIFlag(req.ExtraArgs, "--settings") {
		settingsPath := ""
		if req.Remote != nil {
			settingsPath = strings.TrimSpace(req.Remote.AgySettings)
		} else {
			slCmd := ""
			if curiaBin != "" {
				cand := filepath.Join(filepath.Dir(curiaBin), "curia-agy-statusline")
				if _, err := os.Stat(cand); err == nil {
					slCmd = cand
				}
			}
			if p, err := WriteAgySettingsFile(curiaHome, req.Config, slCmd); err == nil {
				settingsPath = p
			}
		}
		if settingsPath != "" {
			argv = append(argv, "--settings", settingsPath)
		}
	}

	if req.ResumeID != "" {
		argv = append(argv, a.ResumeArgs(req.ResumeID)...)
	}
	argv = append(argv, req.ExtraArgs...)

	if req.IncludePrompt {
		initialPath := ""
		if req.Remote != nil && req.Remote.InitialMD != "" {
			initialPath = req.Remote.InitialMD
		} else if req.WorkerDir != "" {
			initialPath = filepath.Join(req.WorkerDir, "initial.md")
		}
		if initialPath != "" {
			argv = append(argv, "-i", PointerMessage(initialPath, langOf(req.Config)))
		}
	}

	env := map[string]string{
		"CURIA_WORKER": req.WorkerName,
	}
	if req.Remote != nil {
		if req.Remote.BridgeSock != "" {
			env["CURIA_BRIDGE_SOCK"] = req.Remote.BridgeSock
		}
		if req.Remote.BridgeToken != "" {
			env["CURIA_BRIDGE_TOKEN"] = req.Remote.BridgeToken
		}
		for k, v := range req.Remote.ExtraEnv {
			if !ValidEnvKey(k) {
				return CommandSpec{}, fmt.Errorf("invalid remote environment variable name %q", k)
			}
			if strings.ContainsRune(v, 0) {
				return CommandSpec{}, fmt.Errorf("invalid remote environment variable value for %q: contains NUL", k)
			}
			if IsProtectedEnvKey(k) {
				continue
			}
			env[k] = v
		}
	} else {
		env["CURIA_HOME"] = curiaHome
		if opt := AgyMacOptionEnvValue(nctx); opt != "" {
			env[AgyMacOptionEnv] = opt
		}
	}

	shellCmd := FormatShellCommand(env, argv)
	var spawnCmd string
	if req.Remote != nil {
		remoteBin := req.Remote.CuriaBin
		if remoteBin == "" {
			remoteBin = "~/.curia-remote/bin/curia"
		}
		exitEnv := []string{
			fmt.Sprintf("CURIA_WORKER=%s", ShellQuote(req.WorkerName)),
			"CURIA_RC=$?",
		}
		if req.Remote.BridgeSock != "" {
			exitEnv = append(exitEnv, fmt.Sprintf("CURIA_BRIDGE_SOCK=%s", ShellQuote(req.Remote.BridgeSock)))
		}
		if req.Remote.BridgeToken != "" {
			exitEnv = append(exitEnv, fmt.Sprintf("CURIA_BRIDGE_TOKEN=%s", ShellQuote(req.Remote.BridgeToken)))
		}
		spawnCmd = fmt.Sprintf("%s; %s %s hook agent-exit %s",
			shellCmd, strings.Join(exitEnv, " "), ShellQuote(remoteBin), ShellQuote(req.WorkerName))
	} else {
		spawnCmd = fmt.Sprintf("%s; CURIA_RC=$? %s hook agent-exit %s",
			shellCmd, ShellQuote(curiaBin), ShellQuote(req.WorkerName))
	}

	return CommandSpec{
		Env:          env,
		Argv:         argv,
		ShellCommand: shellCmd,
		SpawnCommand: spawnCmd,
	}, nil
}

// BuildSecretaryCommand constructs the launch command for an Antigravity (`agy`) secretary.
func (a *AgyAgent) BuildSecretaryCommand(ctx *RuntimeContext, req SecretaryLaunchRequest) (CommandSpec, error) {
	nctx := normalizeCtx(ctx)
	curiaHome := resolveCuriaHome(req.CuriaHome, req.Config)
	agyArgs := resolveAgyArgs(req.Config)

	argv := append([]string{"agy"}, agyArgs...)
	if !hasCLIFlag(agyArgs, "--settings") && !hasCLIFlag(req.ExtraArgs, "--settings") {
		settingsPath := req.SettingsPath
		if settingsPath == "" {
			slCmd := ""
			if req.CuriaBin != "" {
				cand := filepath.Join(filepath.Dir(req.CuriaBin), "curia-agy-statusline")
				if _, err := os.Stat(cand); err == nil {
					slCmd = cand
				}
			}
			if p, err := WriteAgySettingsFile(curiaHome, req.Config, slCmd); err == nil {
				settingsPath = p
			}
		}
		if settingsPath != "" {
			argv = append(argv, "--settings", settingsPath)
		}
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = configString(req.Config, "agy_secretary_model", "")
	}
	if model == "" {
		model = configString(req.Config, "secretary_model", "")
	}
	if model != "" && !strings.EqualFold(model, "default") {
		argv = append(argv, "--model", model)
	}
	if req.ResumeID != "" {
		argv = append(argv, a.ResumeArgs(req.ResumeID)...)
	}
	if req.InitialPrompt != "" {
		hasPromptFlag := false
		for _, f := range []string{"-i", "--prompt-interactive", "-p", "--print", "--prompt"} {
			if hasCLIFlag(agyArgs, f) || hasCLIFlag(req.ExtraArgs, f) {
				hasPromptFlag = true
				break
			}
		}
		if !hasPromptFlag {
			argv = append(argv, "-i", req.InitialPrompt)
		}
	}
	argv = append(argv, req.ExtraArgs...)

	env := map[string]string{
		"CURIA_SECRETARY":       "1",
		"CURIA_SECRETARY_AGENT": "agy",
		"CURIA_HOME":            curiaHome,
	}
	if opt := AgyMacOptionEnvValue(nctx); opt != "" {
		env[AgyMacOptionEnv] = opt
	}
	shellCmd := FormatShellCommand(env, argv)
	return CommandSpec{
		Env:          env,
		Argv:         argv,
		ShellCommand: shellCmd,
		SpawnCommand: shellCmd,
	}, nil
}

func (a *AgyAgent) ResumeArgs(resumeID string) []string {
	sid := strings.TrimSpace(resumeID)
	if sid == "" {
		return nil
	}
	return []string{"--resume", sid}
}

func (a *AgyAgent) ResumeHint(resumeID string) string {
	sid := strings.TrimSpace(resumeID)
	if sid == "" {
		return "agy --resume"
	}
	return "agy --resume " + sid
}

// AgyConversationDB returns the path to `$AGY_DATA_DIR/conversations/<sid>.db` if it exists.
func AgyConversationDB(ctx *RuntimeContext, sessionID string) string {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || strings.ContainsAny(sid, `/\`) || strings.Contains(sid, "..") {
		return ""
	}
	p := filepath.Join(AgyDataDir(ctx), "conversations", sid+".db")
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p
	}
	return ""
}

// AgyTranscriptPath returns `$AGY_DATA_DIR/brain/<sid>/.system_generated/logs/transcript.jsonl` if present.
func AgyTranscriptPath(ctx *RuntimeContext, sessionID string) string {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || strings.ContainsAny(sid, `/\`) || strings.Contains(sid, "..") {
		return ""
	}
	p := filepath.Join(AgyDataDir(ctx), "brain", sid, ".system_generated", "logs", "transcript.jsonl")
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p
	}
	return ""
}

func (a *AgyAgent) ConversationExists(ctx *RuntimeContext, sessionID string) bool {
	return AgyConversationDB(ctx, sessionID) != ""
}

func (a *AgyAgent) HooksFile(ctx *RuntimeContext) string {
	return filepath.Join(AgyConfigDir(ctx), "hooks.json")
}

// InstallHooks installs the named "curia-worker" (or opts.GroupName) group in
// `~/.gemini/config/hooks.json` under an exclusive flock without touching other
// hook groups, writing a timestamped backup on change.
func (a *AgyAgent) InstallHooks(ctx *RuntimeContext, opts HookInstallOptions) (HookInstallResult, error) {
	nctx := normalizeCtx(ctx)
	path := opts.HooksFileOverride
	if path == "" {
		path = a.HooksFile(nctx)
	}
	group := opts.GroupName
	if group == "" {
		group = "curia-worker"
	}
	curiaBin := ShellQuote(resolveCuriaBin(opts.CuriaBin))
	spec := map[string]any{}
	for event, kind := range a.Spec().HookEvents {
		cmd := fmt.Sprintf(`[ -z "${CURIA_WORKER:-}" ] || %s hook agent-%s agy`, curiaBin, kind)
		spec[event] = []any{map[string]any{"type": "command", "command": cmd}}
	}
	return InstallAgyHookGroup(nctx, path, group, spec)
}

// InstallSecretaryHooks installs the named "curia-secretary" group into
// `~/.gemini/config/hooks.json` under an exclusive flock.
func (a *AgyAgent) InstallSecretaryHooks(ctx *RuntimeContext, opts HookInstallOptions) (HookInstallResult, error) {
	nctx := normalizeCtx(ctx)
	path := opts.HooksFileOverride
	if path == "" {
		path = a.HooksFile(nctx)
	}
	curiaBin := ShellQuote(resolveCuriaBin(opts.CuriaBin))
	guard := `[ -z "${CURIA_SECRETARY:-}" ] || `
	spec := map[string]any{
		"SessionStart":   []any{map[string]any{"type": "command", "command": guard + curiaBin + " hook agy-secretary-session-start"}},
		"PreInvocation":  []any{map[string]any{"type": "command", "command": guard + curiaBin + " hook agy-secretary-prompt"}},
		"PostInvocation": []any{map[string]any{"type": "command", "command": guard + curiaBin + " hook agy-secretary-post-invocation"}},
		"Stop":           []any{map[string]any{"type": "command", "command": guard + curiaBin + " hook agy-secretary-stop"}},
		"PreToolUse": []any{
			map[string]any{
				"matcher": "ask_question",
				"hooks": []any{
					map[string]any{"type": "command", "command": guard + curiaBin + " hook agy-secretary-ask"},
				},
			},
		},
	}
	return InstallAgyHookGroup(nctx, path, "curia-secretary", spec)
}

// InstallAgyHookGroup atomically updates one named hook group in agy's hooks.json
// protected by LOCK_EX on `.hooks.json.curia.lock`.
func InstallAgyHookGroup(ctx *RuntimeContext, path, groupName string, groupSpec map[string]any) (HookInstallResult, error) {
	nctx := normalizeCtx(ctx)
	res := HookInstallResult{Path: path}
	if path == "" {
		return res, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return res, err
	}
	lockPath := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".curia.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return res, fmt.Errorf("open agy hooks lock %s: %w", lockPath, err)
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return res, fmt.Errorf("flock %s: %w", lockPath, err)
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()

	conf := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(raw)) != "" {
		if jerr := json.Unmarshal(raw, &conf); jerr != nil {
			return res, fmt.Errorf("parse %s: %w", path, jerr)
		}
	}
	if groupName == "curia-worker" {
		delete(conf, "agentsec-worker")
	}
	conf[groupName] = groupSpec
	out, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return res, err
	}
	out = append(out, '\n')
	changed, backup, err := atomicWriteFileWithBackup(path, out, nctx.Now())
	if err != nil {
		return res, err
	}
	res.Changed = changed
	res.BackupPath = backup
	return res, nil
}

// AgyIsSubagent returns true when an agy hook payload comes from a spawned
// subagent rather than the root conversation.
func AgyIsSubagent(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	cid, _ := payload["conversationId"].(string)
	root, _ := payload["rootConversationId"].(string)
	return cid != "" && root != "" && cid != root
}

// SplitAgyText splits text into UTF-8 chunks each <= maxBytes, preferring
// markdown headings / blank lines / newlines.
func SplitAgyText(text string, maxBytes int) []string {
	if text == "" {
		return nil
	}
	if maxBytes < 1 {
		maxBytes = 1
	}
	raw := []byte(text)
	if len(raw) <= maxBytes {
		return []string{text}
	}
	type splitRule struct {
		marker  []byte
		minFrac float64
		drop    int
	}
	rules := []splitRule{
		{[]byte("\n## "), 0.4, 1},
		{[]byte("\n# "), 0.4, 1},
		{[]byte("\n\n"), 0.25, 2},
		{[]byte("\n"), 0.1, 1},
	}

	var chunks []string
	pos, n := 0, len(raw)
	for pos < n {
		if n-pos <= maxBytes {
			if c := string(raw[pos:]); c != "" {
				chunks = append(chunks, c)
			}
			break
		}
		end := pos + maxBytes
		for end > pos && !utf8.RuneStart(raw[end]) {
			end--
		}
		if end == pos {
			end = pos + 1
			for end < n && !utf8.RuneStart(raw[end]) {
				end++
			}
		}
		cut := -1
		for _, rule := range rules {
			minPos := pos + int(float64(maxBytes)*rule.minFrac)
			if minPos >= end {
				continue
			}
			if idx := bytes.LastIndex(raw[minPos:end], rule.marker); idx != -1 {
				absIdx := minPos + idx
				if c := string(raw[pos:absIdx]); c != "" {
					chunks = append(chunks, c)
				}
				pos = absIdx + rule.drop
				cut = absIdx
				break
			}
		}
		if cut == -1 {
			chunks = append(chunks, string(raw[pos:end]))
			pos = end
		}
	}
	return chunks
}

// AgyInjectSteps packs parts into `{"injectSteps": [{"systemMessage": {"systemMessage": ...}}]}`
// ensuring every step stays within maxBytes UTF-8 bytes.
func AgyInjectSteps(maxBytes int, parts ...string) map[string]any {
	if maxBytes <= 0 {
		maxBytes = AgySystemMessageMaxBytes
	}
	const sep = "\n\n"
	var chunks []string
	for _, part := range parts {
		if part == "" {
			continue
		}
		for _, piece := range SplitAgyText(part, maxBytes) {
			if len(chunks) > 0 && len(chunks[len(chunks)-1])+len(sep)+len(piece) <= maxBytes {
				chunks[len(chunks)-1] = chunks[len(chunks)-1] + sep + piece
			} else {
				chunks = append(chunks, piece)
			}
		}
	}
	if len(chunks) == 0 {
		return map[string]any{}
	}
	steps := make([]any, 0, len(chunks))
	for _, c := range chunks {
		steps = append(steps, map[string]any{
			"systemMessage": map[string]any{"systemMessage": c},
		})
	}
	return map[string]any{"injectSteps": steps}
}

func (a *AgyAgent) SessionIDFromPayload(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	for _, k := range []string{"conversationId", "session_id"} {
		if s, ok := payload[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func (a *AgyAgent) StartReply(rules string) map[string]any {
	return AgyInjectSteps(AgySystemMessageMaxBytes, rules)
}

func (a *AgyAgent) StopEvent(payload map[string]any) (string, int) {
	reason, _ := payload["terminationReason"].(string)
	status := "completed"
	switch reason {
	case "ERROR":
		status = "error"
	case "USER_CANCELED":
		status = "aborted"
	}
	execNum := 0
	switch v := payload["executionNum"].(type) {
	case float64:
		execNum = int(v)
	case int:
		execNum = v
	}
	if cont, ok := payload["continuationActive"].(bool); ok && cont && execNum < 1 {
		execNum = 1
	}
	return status, execNum
}

func (a *AgyAgent) StopReply(reminder string) map[string]any {
	if reminder == "" {
		return map[string]any{}
	}
	return map[string]any{
		"decision": "continue",
		"reason":   reminder,
	}
}

func cleanAgyLine(line string) string {
	return strings.TrimRight(agyANSIRE.ReplaceAllString(line, ""), " \t\r")
}

func stripAgyStatusline(lines []string) []string {
	out := append([]string(nil), lines...)
	if len(out) == 0 {
		return out
	}
	hasL2 := false
	if agyStatuslineL2RE.MatchString(strings.TrimSpace(cleanAgyLine(out[len(out)-1]))) {
		out = out[:len(out)-1]
		hasL2 = true
	}
	if len(out) > 0 {
		s := strings.TrimSpace(cleanAgyLine(out[len(out)-1]))
		if isAgyStatuslineL1(s, hasL2) {
			out = out[:len(out)-1]
		}
	}
	return out
}

func isAgyStatuslineL1(s string, hasL2 bool) bool {
	if s == "" || len(s) > 120 || strings.HasSuffix(s, "?") {
		return false
	}
	if strings.HasPrefix(s, ">") || strings.HasPrefix(s, "❯") || strings.HasPrefix(s, "›") || strings.HasPrefix(s, "→") {
		return false
	}
	if agyNonTrustChromeRE.MatchString(s) || agyTrustHeaderRE.MatchString(s) || agyTrustOptYesRE.MatchString(s) || agyTrustOptNoRE.MatchString(s) || agyTrustFooterRE.MatchString(s) {
		return false
	}
	parts := strings.Split(s, "│")
	if len(parts) > 1 {
		allMetric := true
		for _, p := range parts[1:] {
			if !agyStatuslineM1RE.MatchString(strings.TrimSpace(p)) {
				allMetric = false
				break
			}
		}
		if allMetric && len(strings.TrimSpace(parts[0])) <= 80 {
			return true
		}
	}
	if agyStatuslineM1RE.MatchString(s) || agyStatuslineHeadRE.MatchString(s) {
		return true
	}
	return hasL2 && len(s) <= 80 && !strings.HasSuffix(s, ".")
}

// AgyTrustNoSelected reports whether the workspace-trust dialog currently highlights "No".
func AgyTrustNoSelected(screen string) bool {
	var lines []string
	for _, l := range strings.Split(screen, "\n") {
		if c := cleanAgyLine(l); strings.TrimSpace(c) != "" {
			lines = append(lines, c)
		}
	}
	dialogLines := stripAgyStatusline(lines)
	if len(dialogLines) == 0 {
		dialogLines = lines
	}
	if len(dialogLines) > 12 {
		dialogLines = dialogLines[len(dialogLines)-12:]
	}
	return agyTrustNoSelRE.MatchString(strings.Join(dialogLines, "\n"))
}

// AgyTrustDialog detects agy's interactive workspace-trust modal dialog while
// rejecting scrollback, spinners, user drafts, or live TUI chrome.
func AgyTrustDialog(screen string) bool {
	if strings.TrimSpace(screen) == "" {
		return false
	}
	var lines []string
	for _, l := range strings.Split(screen, "\n") {
		if c := cleanAgyLine(l); strings.TrimSpace(c) != "" {
			lines = append(lines, c)
		}
	}
	if len(lines) == 0 {
		return false
	}
	tail4 := lines
	if len(tail4) > 4 {
		tail4 = tail4[len(tail4)-4:]
	}
	for _, l := range tail4 {
		if agyNonTrustChromeRE.MatchString(l) {
			return false
		}
	}
	if agyCodexFooterRE.MatchString(lines[len(lines)-1]) {
		return false
	}

	dialogLines := stripAgyStatusline(lines)
	if len(dialogLines) == 0 {
		return false
	}
	if agyRuleRE.MatchString(dialogLines[len(dialogLines)-1]) {
		return false
	}
	dtail4 := dialogLines
	if len(dtail4) > 4 {
		dtail4 = dtail4[len(dtail4)-4:]
	}
	for _, l := range dtail4 {
		if agyLiveTUIChromeRE.MatchString(l) || agySpinnerRE.MatchString(l) {
			return false
		}
	}
	last := strings.TrimLeft(dialogLines[len(dialogLines)-1], " \t")
	if (strings.HasPrefix(last, ">") || strings.HasPrefix(last, "❯") || strings.HasPrefix(last, "›")) &&
		!agyTrustSelectedRE.MatchString(dialogLines[len(dialogLines)-1]) {
		return false
	}

	start := len(dialogLines) - 14
	if start < 0 {
		start = 0
	}
	var cand []string
	for _, l := range dialogLines[start:] {
		if !agyRuleRE.MatchString(l) {
			cand = append(cand, l)
		}
	}
	return agyHasTrustStructure(cand)
}

func agyHasTrustStructure(cand []string) bool {
	if len(cand) == 0 {
		return false
	}
	for _, l := range cand {
		if agyQuotedPrefixRE.MatchString(l) {
			return false
		}
	}
	hIdx := -1
	for i, l := range cand {
		if agyTrustOptYesRE.MatchString(l) || agyTrustOptNoRE.MatchString(l) {
			continue
		}
		if agyTrustHeaderRE.MatchString(l) {
			hIdx = i
		}
	}
	if hIdx < 0 {
		return false
	}
	for _, l := range cand[hIdx:] {
		if agySpinnerRE.MatchString(l) {
			return false
		}
	}
	after := cand[hIdx+1:]
	if len(after) == 0 || len(after) > 12 {
		return false
	}
	var yesIdxs, noIdxs, optIdxs []int
	for i, l := range after {
		isYes := agyTrustOptYesRE.MatchString(l)
		isNo := agyTrustOptNoRE.MatchString(l)
		if isYes {
			yesIdxs = append(yesIdxs, i)
		}
		if isNo {
			noIdxs = append(noIdxs, i)
		}
		if isYes || isNo {
			optIdxs = append(optIdxs, i)
		}
	}
	if len(optIdxs) == 0 || optIdxs[0] > 6 {
		return false
	}
	trailing := after[optIdxs[len(optIdxs)-1]+1:]
	if len(trailing) > 3 {
		return false
	}
	hasNavFooter := false
	for _, l := range trailing {
		if !agyTrustFooterRE.MatchString(l) {
			return false
		}
		if agyTrustNavFooterRE.MatchString(l) {
			hasNavFooter = true
		}
	}
	hasSelected := false
	for _, i := range optIdxs {
		if agyTrustSelectedRE.MatchString(after[i]) {
			hasSelected = true
			break
		}
	}
	hasPair := len(yesIdxs) > 0 && len(noIdxs) > 0
	return (hasPair && hasSelected) || (len(optIdxs) > 0 && hasNavFooter)
}

func (a *AgyAgent) EvaluateDialog(screen string) DialogAction {
	if AgyTrustDialog(screen) {
		if AgyTrustNoSelected(screen) {
			return DialogAction{
				Kind:       "trust",
				AutoAnswer: false,
				Hint:       "Antigravity workspace trust dialog has 'No' selected; select 'Yes, I trust this folder' and press Enter.",
			}
		}
		return DialogAction{
			Kind:       "trust",
			AutoAnswer: true,
			Keys:       []string{"Enter"},
		}
	}
	return DialogAction{Kind: "none"}
}

func (a *AgyAgent) ScreenUp(screen string) bool {
	if strings.TrimSpace(screen) == "" || AgyTrustDialog(screen) {
		return false
	}
	if agyUpRE.MatchString(strings.TrimRight(screen, "\r\n \t")) {
		return true
	}
	// Recognize rule-framed `>` input box when custom statusLine replaces default footer.
	var lines []string
	for _, l := range strings.Split(screen, "\n") {
		if c := cleanAgyLine(l); strings.TrimSpace(c) != "" {
			lines = append(lines, c)
		}
	}
	for i := len(lines) - 1; i >= 2; i-- {
		if agyRuleRE.MatchString(lines[i]) {
			for j := i - 1; j >= 0 && j >= i-6; j-- {
				if agyRuleRE.MatchString(lines[j]) && j+1 < i {
					first := strings.TrimLeft(lines[j+1], " \t")
					return strings.HasPrefix(first, ">")
				}
			}
		}
	}
	return false
}

func (a *AgyAgent) ModelMatches(_ *RuntimeContext, _ *config.Config, _, _ string) bool {
	return true
}

// AgyLatestCheckpoint performs a backward chunked scan of an agy conversation's
// transcript.jsonl to find the highest CHECKPOINT step_index (or (-1, false)).
func AgyLatestCheckpoint(ctx *RuntimeContext, sessionID string) (int, bool) {
	path := AgyTranscriptPath(ctx, sessionID)
	if path == "" {
		return -1, false
	}
	f, err := os.Open(path)
	if err != nil {
		return -1, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return -1, false
	}
	const chunkSize int64 = 1 << 18
	pos := st.Size()
	var carry []byte
	for pos > 0 {
		readStart := pos - chunkSize
		if readStart < 0 {
			readStart = 0
		}
		buf := make([]byte, pos-readStart)
		if _, err := f.ReadAt(buf, readStart); err != nil && err != io.EOF {
			return -1, false
		}
		block := append(buf, carry...)
		pos = readStart
		var complete []byte
		if pos > 0 {
			nl := bytes.IndexByte(block, '\n')
			if nl == -1 {
				carry = block
				continue
			}
			carry = block[:nl]
			complete = block[nl+1:]
		} else {
			carry = nil
			complete = block
		}
		if !bytes.Contains(complete, []byte(`"CHECKPOINT"`)) {
			continue
		}
		found := false
		best := -1
		for _, line := range bytes.Split(complete, []byte{'\n'}) {
			if !bytes.Contains(line, []byte(`"CHECKPOINT"`)) {
				continue
			}
			var entry struct {
				Type      string `json:"type"`
				StepIndex *int   `json:"step_index"`
			}
			if json.Unmarshal(line, &entry) == nil && entry.Type == "CHECKPOINT" && entry.StepIndex != nil {
				if !found || *entry.StepIndex > best {
					best = *entry.StepIndex
					found = true
				}
			}
		}
		if found {
			return best, true
		}
	}
	return -1, false
}

// AgyQuotaBucket represents one quota window returned by `agy usage --json`.
type AgyQuotaBucket struct {
	Group     string  `json:"group"`
	ID        string  `json:"id"`
	Window    string  `json:"window"`
	Remaining float64 `json:"remaining"`
	ResetTime string  `json:"reset_time"`
}

// ParseAgyUsageJSON parses `agy usage --json` stdout into compact quota buckets.
func ParseAgyUsageJSON(raw []byte) ([]AgyQuotaBucket, error) {
	var payload struct {
		Command struct {
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						ID                string   `json:"id"`
						Window            string   `json:"window"`
						RemainingFraction *float64 `json:"remaining_fraction"`
						ResetTime         string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	var out []AgyQuotaBucket
	for _, g := range payload.Command.Data.Groups {
		for _, b := range g.Buckets {
			if b.RemainingFraction == nil {
				continue
			}
			out = append(out, AgyQuotaBucket{
				Group:     g.Name,
				ID:        b.ID,
				Window:    b.Window,
				Remaining: *b.RemainingFraction,
				ResetTime: b.ResetTime,
			})
		}
	}
	return out, nil
}
