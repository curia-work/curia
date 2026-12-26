package agents

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/plugins"
)

const (
	// AgentPluginProtocolID identifies the stdio JSON protocol for external
	// agent plugins (e.g. third-party wrappers split into curia-plugins).
	AgentPluginProtocolID = "curia.agent.stdio.v1"
	agentPluginStdioFlag  = "--curia-agent-stdio=v1"
	agentPluginDefaultTO  = 5 * time.Second
	agentPluginMaxFrame   = 2 * 1024 * 1024
	agentPluginMaxStderr  = 64 * 1024
	maxAgentManifestBytes = 1024 * 1024
)

// ExternalAgentManifest is the declarative schema for an external plugin agent.
// External plugins (such as org-specific gateways/wrappers split out of core)
// provide either:
//   - `$CURIA_HOME/plugins/<name>/agent.json` (static manifest, optionally paired
//     with an executable `plugin` / `run` for dynamic stdio RPC hooks), or
//   - an executable discovered by `internal/plugins.Discover` whose `plugin.json`
//     contains an `"agent"` object.
type ExternalAgentManifest struct {
	ID             string            `json:"id"`
	Label          string            `json:"label"`
	Describe       string            `json:"describe,omitempty"`
	External       *bool             `json:"external,omitempty"`
	HasUsage       bool              `json:"has_usage,omitempty"`
	SupportsRemote bool              `json:"supports_remote,omitempty"`
	Commands       []string          `json:"commands,omitempty"`
	ModelKey       string            `json:"model_key,omitempty"`
	DefaultModel   string            `json:"default_model,omitempty"`
	ModelPatterns  []string          `json:"model_patterns,omitempty"` // regexes claimed during RouteModel
	ModelFlag      string            `json:"model_flag,omitempty"`     // default "--model"
	ResumeCmd      string            `json:"resume_cmd,omitempty"`
	ResumeArgs     []string          `json:"resume_args,omitempty"` // e.g. ["--resume"] or ["resume"]
	PromptFlag     string            `json:"prompt_flag,omitempty"` // e.g. "-i"; empty => positional arg
	ExtraArgs      []string          `json:"extra_args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	InterruptKey   string            `json:"interrupt_key,omitempty"` // default "Escape"
	SendBusy       string            `json:"send_busy,omitempty"`
	Protocol       string            `json:"protocol,omitempty"`    // default ID
	HooksFile      string            `json:"hooks_file,omitempty"`  // optional path (supports ~/)
	HookEvents     map[string]string `json:"hook_events,omitempty"` // event -> start|prompt|stop
	Nags           int               `json:"nags,omitempty"`
	UpPattern      string            `json:"up_pattern,omitempty"`
	UpAfterSec     int               `json:"up_after_sec,omitempty"`
	StartWaitSec   int               `json:"start_wait_sec,omitempty"`
	FallbackModel  string            `json:"fallback_model,omitempty"`
	DynamicRPC     bool              `json:"dynamic_rpc,omitempty"` // delegate command/preflight/available to ExecPath via stdio RPC
}

// PluginDiscoveryWarning records non-fatal problems encountered while scanning
// external plugin agents under `$CURIA_HOME/plugins/`.
type PluginDiscoveryWarning struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// PluginAgent wraps an ExternalAgentManifest (and optional stdio executable) as
// a first-class Agent implementation registered in Registry.
type PluginAgent struct {
	manifest      ExternalAgentManifest
	spec          Spec
	execPath      string
	pluginDir     string
	modelMatchers []*regexp.Regexp
	upRE          *regexp.Regexp
	rpcTimeout    time.Duration
}

// NewPluginAgent constructs a validated PluginAgent from a manifest and optional
// executable path.
func NewPluginAgent(manifest ExternalAgentManifest, execPath, pluginDir string) (*PluginAgent, error) {
	id := strings.ToLower(strings.TrimSpace(manifest.ID))
	if !ValidAgentID(id) {
		return nil, fmt.Errorf("invalid plugin agent id %q", manifest.ID)
	}
	label := strings.TrimSpace(manifest.Label)
	if label == "" {
		label = id
	}
	desc := strings.TrimSpace(manifest.Describe)
	if desc == "" {
		desc = label
	}
	external := true
	if manifest.External != nil {
		external = *manifest.External
	}
	interruptKey := strings.TrimSpace(manifest.InterruptKey)
	if interruptKey == "" {
		interruptKey = "Escape"
	}
	protocol := strings.TrimSpace(manifest.Protocol)
	if protocol == "" {
		protocol = id
	}
	if !ValidHookIdent(protocol) {
		return nil, fmt.Errorf("plugin agent %q invalid protocol %q (must match ^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$)", id, protocol)
	}
	nags := manifest.Nags
	if nags <= 0 {
		nags = 1
	}
	upAfter := manifest.UpAfterSec
	if upAfter <= 0 {
		upAfter = 2
	}
	startWait := manifest.StartWaitSec
	if startWait <= 0 {
		startWait = 8
	}

	var matchers []*regexp.Regexp
	for _, pat := range manifest.ModelPatterns {
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("plugin agent %q invalid model_pattern %q: %w", id, pat, err)
		}
		matchers = append(matchers, re)
	}
	var upRE *regexp.Regexp
	if strings.TrimSpace(manifest.UpPattern) != "" {
		re, err := regexp.Compile(manifest.UpPattern)
		if err != nil {
			return nil, fmt.Errorf("plugin agent %q invalid up_pattern %q: %w", id, manifest.UpPattern, err)
		}
		upRE = re
	}

	hookEvents := make(map[string]string, len(manifest.HookEvents))
	for ev, kind := range manifest.HookEvents {
		if !ValidHookIdent(ev) {
			return nil, fmt.Errorf("plugin agent %q invalid hook event %q", id, ev)
		}
		if !allowedHookKinds[kind] {
			return nil, fmt.Errorf("plugin agent %q invalid hook kind %q for event %q (expected start|prompt|stop)", id, kind, ev)
		}
		hookEvents[ev] = kind
	}

	if err := ValidateExternalEnvMap(manifest.Env, false, "", ""); err != nil {
		return nil, fmt.Errorf("plugin agent %q invalid manifest env: %w", id, err)
	}

	cmds := append([]string(nil), manifest.Commands...)
	manifestCopy := manifest
	manifestCopy.Commands = append([]string(nil), manifest.Commands...)
	if manifest.Env != nil {
		manifestCopy.Env = make(map[string]string, len(manifest.Env))
		for k, v := range manifest.Env {
			manifestCopy.Env[k] = v
		}
	}

	pa := &PluginAgent{
		manifest:  manifestCopy,
		execPath:  execPath,
		pluginDir: pluginDir,
		spec: Spec{
			ID:             id,
			Label:          label,
			Describe:       desc,
			External:       external,
			HasUsage:       manifest.HasUsage,
			SupportsRemote: manifest.SupportsRemote,
			Commands:       cmds,
			ModelKey:       strings.TrimSpace(manifest.ModelKey),
			ResumeCmd:      strings.TrimSpace(manifest.ResumeCmd),
			InterruptKey:   interruptKey,
			SendBusy:       strings.TrimSpace(manifest.SendBusy),
			Protocol:       protocol,
			HookEvents:     hookEvents,
			Nags:           nags,
			UpAfterSec:     upAfter,
			StartWaitSec:   startWait,
			FallbackModel:  strings.TrimSpace(manifest.FallbackModel),
			Source:         "plugin:" + id,
		},
		modelMatchers: matchers,
		upRE:          upRE,
		rpcTimeout:    agentPluginDefaultTO,
	}
	return pa, nil
}

func (p *PluginAgent) Spec() Spec {
	cp := p.spec
	cp.Commands = append([]string(nil), p.spec.Commands...)
	if p.spec.HookEvents != nil {
		cp.HookEvents = make(map[string]string, len(p.spec.HookEvents))
		for k, v := range p.spec.HookEvents {
			cp.HookEvents[k] = v
		}
	}
	return cp
}

// MatchesModel implements ModelMatcher so external plugin agents can seamlessly
// claim custom model patterns during Registry.RouteModel.
func (p *PluginAgent) MatchesModel(model string) bool {
	m := strings.TrimSpace(model)
	if m == "" {
		return false
	}
	for _, re := range p.modelMatchers {
		if re.MatchString(m) {
			return true
		}
	}
	return false
}

func (p *PluginAgent) DefaultModel(cfg *config.Config) string {
	if p.spec.ModelKey != "" {
		if m := configString(cfg, p.spec.ModelKey, ""); m != "" {
			return m
		}
	}
	return p.manifest.DefaultModel
}

func (p *PluginAgent) Available(ctx *RuntimeContext, cfg *config.Config) Availability {
	base := checkBaseAvailability(ctx, cfg, p.spec, nil)
	if !base.OK || !p.manifest.DynamicRPC || p.execPath == "" {
		return base
	}
	var resp struct {
		OK     bool   `json:"ok"`
		Reason string `json:"reason"`
	}
	if err := p.callRPC(ctx, "agent.available", map[string]any{"id": p.spec.ID}, &resp); err != nil {
		// Fail closed: an errored or timed-out availability RPC must never report available.
		return Availability{
			OK:     false,
			Reason: fmt.Sprintf("plugin agent %q availability RPC failed: %v", p.spec.ID, err),
		}
	}
	return Availability{OK: resp.OK, Reason: resp.Reason, ReadyPath: base.ReadyPath}
}

func (p *PluginAgent) Preflight(ctx *RuntimeContext, cfg *config.Config, model string) PreflightResult {
	if p.manifest.DynamicRPC && p.execPath != "" {
		var resp PreflightResult
		if err := p.callRPC(ctx, "agent.preflight", map[string]any{
			"id":    p.spec.ID,
			"model": model,
		}, &resp); err != nil {
			// Fail closed: a failed preflight RPC must never silently succeed.
			return PreflightResult{
				OK:    false,
				Error: fmt.Sprintf("plugin agent %q preflight RPC failed: %v", p.spec.ID, err),
			}
		}
		return resp
	}
	return PreflightResult{OK: true, ResolvedModel: model}
}

func (p *PluginAgent) CheckRoom(_ *RuntimeContext, _ *config.Config, _, _ string) error {
	return nil
}

func (p *PluginAgent) BuildCommand(ctx *RuntimeContext, req LaunchRequest) (CommandSpec, error) {
	nctx := normalizeCtx(ctx)
	curiaHome := resolveCuriaHome(req.CuriaHome, req.Config)
	curiaBin := resolveCuriaBin(req.CuriaBin)
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.DefaultModel(req.Config)
	}

	if p.manifest.DynamicRPC && p.execPath != "" {
		var rpcResp CommandSpec
		err := p.callRPC(nctx, "agent.command", map[string]any{
			"worker_name":    req.WorkerName,
			"worker_dir":     req.WorkerDir,
			"work_dir":       req.WorkDir,
			"curia_home":     curiaHome,
			"curia_bin":      curiaBin,
			"model":          model,
			"resume_id":      req.ResumeID,
			"include_prompt": req.IncludePrompt,
			"effort":         req.Effort,
			"extra_args":     req.ExtraArgs,
		}, &rpcResp)
		if err != nil {
			return CommandSpec{}, fmt.Errorf("plugin agent %q command RPC: %w", p.spec.ID, err)
		}
		if err := ValidateExternalEnvMap(rpcResp.Env, true, req.WorkerName, curiaHome); err != nil {
			return CommandSpec{}, fmt.Errorf("plugin agent %q returned unsafe env: %w", p.spec.ID, err)
		}
		if len(rpcResp.Argv) == 0 && strings.TrimSpace(rpcResp.ShellCommand) == "" {
			return CommandSpec{}, fmt.Errorf("plugin agent %q returned empty command", p.spec.ID)
		}
		if len(rpcResp.Argv) > 0 && strings.TrimSpace(rpcResp.Argv[0]) == "" {
			return CommandSpec{}, fmt.Errorf("plugin agent %q returned empty argv[0]", p.spec.ID)
		}
		if strings.TrimSpace(rpcResp.ShellCommand) == "" {
			rpcResp.ShellCommand = FormatShellCommand(rpcResp.Env, rpcResp.Argv)
		}
		if strings.TrimSpace(rpcResp.SpawnCommand) == "" {
			rpcResp.SpawnCommand = rpcResp.ShellCommand
		}
		return rpcResp, nil
	}

	if len(p.spec.Commands) == 0 || strings.TrimSpace(p.spec.Commands[0]) == "" {
		return CommandSpec{}, fmt.Errorf("plugin agent %q declares no command", p.spec.ID)
	}
	argv := []string{p.spec.Commands[0]}
	modelFlag := p.manifest.ModelFlag
	if modelFlag == "" {
		modelFlag = "--model"
	}
	if model != "" && !strings.EqualFold(model, "default") {
		argv = append(argv, modelFlag, model)
	}
	argv = append(argv, p.manifest.ExtraArgs...)
	argv = append(argv, req.ExtraArgs...)
	if req.ResumeID != "" {
		argv = append(argv, p.ResumeArgs(req.ResumeID)...)
	}
	if req.IncludePrompt && req.WorkerDir != "" {
		initialPath := filepath.Join(req.WorkerDir, "initial.md")
		if req.Remote != nil && req.Remote.InitialMD != "" {
			initialPath = req.Remote.InitialMD
		}
		msg := PointerMessage(initialPath, langOf(req.Config))
		if p.manifest.PromptFlag != "" {
			argv = append(argv, p.manifest.PromptFlag, msg)
		} else {
			argv = append(argv, msg)
		}
	}

	env := map[string]string{
		"CURIA_WORKER": req.WorkerName,
		"CURIA_HOME":   curiaHome,
	}
	if err := ValidateExternalEnvMap(p.manifest.Env, false, "", ""); err != nil {
		return CommandSpec{}, fmt.Errorf("plugin agent %q unsafe env: %w", p.spec.ID, err)
	}
	for k, v := range p.manifest.Env {
		env[k] = v
	}
	shellCmd := FormatShellCommand(env, argv)
	spawnCmd := shellCmd
	if p.spec.External {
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

func (p *PluginAgent) ResumeArgs(resumeID string) []string {
	if strings.TrimSpace(resumeID) == "" {
		return nil
	}
	if len(p.manifest.ResumeArgs) > 0 {
		out := append([]string(nil), p.manifest.ResumeArgs...)
		return append(out, resumeID)
	}
	return []string{"--resume", resumeID}
}

func (p *PluginAgent) ResumeHint(resumeID string) string {
	if p.spec.ResumeCmd == "" {
		return ""
	}
	if resumeID == "" {
		return p.spec.ResumeCmd
	}
	return p.spec.ResumeCmd + " " + resumeID
}

func (p *PluginAgent) ConversationExists(_ *RuntimeContext, _ string) bool {
	return false
}

func (p *PluginAgent) HooksFile(ctx *RuntimeContext) string {
	raw := strings.TrimSpace(p.manifest.HooksFile)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "~/") {
		nctx := normalizeCtx(ctx)
		if h := nctx.home(); h != "" {
			return filepath.Join(h, raw[2:])
		}
	}
	return raw
}

func (p *PluginAgent) InstallHooks(ctx *RuntimeContext, opts HookInstallOptions) (HookInstallResult, error) {
	nctx := normalizeCtx(ctx)
	path := opts.HooksFileOverride
	if path == "" {
		path = p.HooksFile(nctx)
	}
	if path == "" || len(p.spec.HookEvents) == 0 {
		return HookInstallResult{Path: path}, nil
	}
	return installGlobalHooksFile(
		path,
		map[string]any{"hooks": map[string]any{}},
		p.spec.HookEvents,
		p.spec.Protocol,
		resolveCuriaBin(opts.CuriaBin),
		func(_ string, command string) map[string]any {
			return map[string]any{"type": "command", "command": command}
		},
		nctx.Now(),
	)
}

func (p *PluginAgent) SessionIDFromPayload(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	for _, k := range []string{"session_id", "conversation_id", "conversationId"} {
		if s, ok := payload[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func (p *PluginAgent) StartReply(rules string) map[string]any {
	if rules == "" {
		return map[string]any{}
	}
	return map[string]any{"additional_context": rules}
}

func (p *PluginAgent) StopEvent(payload map[string]any) (string, int) {
	status := "completed"
	if s, ok := payload["status"].(string); ok && s != "" {
		status = s
	}
	count := 0
	if n, ok := payload["loop_count"].(float64); ok {
		count = int(n)
	}
	return status, count
}

func (p *PluginAgent) StopReply(reminder string) map[string]any {
	if reminder == "" {
		return nil
	}
	return map[string]any{"decision": "block", "reason": reminder}
}

func (p *PluginAgent) EvaluateDialog(_ string) DialogAction {
	return DialogAction{Kind: "none"}
}

func (p *PluginAgent) ScreenUp(screen string) bool {
	return p.upRE != nil && p.upRE.MatchString(strings.TrimRight(screen, "\r\n \t"))
}

func (p *PluginAgent) ModelMatches(_ *RuntimeContext, _ *config.Config, requested, shown string) bool {
	if requested == "" || shown == "" {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(requested), strings.TrimSpace(shown))
}

// limitedBuffer caps memory accumulated from a child process's stdout/stderr
// while the process is running, preventing OOM from noisy or malicious plugins.
type limitedBuffer struct {
	limit    int
	buf      bytes.Buffer
	overflow bool
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if w.buf.Len() >= w.limit {
		w.overflow = true
		return origLen, nil
	}
	rem := w.limit - w.buf.Len()
	if len(p) > rem {
		_, _ = w.buf.Write(p[:rem])
		w.overflow = true
		return origLen, nil
	}
	_, _ = w.buf.Write(p)
	return origLen, nil
}

// callRPC executes one sandboxed NDJSON request against p.execPath using the
// `curia.agent.stdio.v1` protocol without leaking daemon/bridge secrets.
func (p *PluginAgent) callRPC(ctx *RuntimeContext, method string, params map[string]any, out any) error {
	if p.execPath == "" {
		return errors.New("no plugin executable configured")
	}
	timeout := p.rpcTimeout
	if timeout <= 0 {
		timeout = agentPluginDefaultTO
	}
	rctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(rctx, p.execPath, agentPluginStdioFlag)
	cmd.Dir = p.pluginDir
	cmd.Env = sanitizedPluginEnv(ctx, p.spec.ID)

	reqLine, err := json.Marshal(map[string]any{
		"v":      1,
		"id":     "1",
		"method": method,
		"params": params,
	})
	if err != nil {
		return err
	}
	reqLine = append(reqLine, '\n')
	cmd.Stdin = bytes.NewReader(reqLine)

	stdout := &limitedBuffer{limit: agentPluginMaxFrame}
	stderr := &limitedBuffer{limit: agentPluginMaxStderr}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s failed: %w (stderr: %s)", method, err, strings.TrimSpace(stderr.buf.String()))
	}
	if stdout.overflow {
		return fmt.Errorf("%s response exceeded max frame size (%d bytes)", method, agentPluginMaxFrame)
	}

	scanner := bufio.NewScanner(bytes.NewReader(stdout.buf.Bytes()))
	scanner.Buffer(make([]byte, 0, 64*1024), agentPluginMaxFrame)
	if !scanner.Scan() {
		return fmt.Errorf("%s returned empty response", method)
	}
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(scanner.Bytes(), &env); err != nil {
		return fmt.Errorf("decode %s response: %w", method, err)
	}
	if !env.OK {
		msg := "plugin returned error"
		if env.Error != nil && env.Error.Message != "" {
			msg = env.Error.Message
		}
		return errors.New(msg)
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("decode %s result: %w", method, err)
		}
	}
	return nil
}

func sanitizedPluginEnv(ctx *RuntimeContext, pluginName string) []string {
	nctx := normalizeCtx(ctx)
	keep := []string{"HOME", "PATH", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "CURIA_HOME"}
	env := make([]string, 0, len(keep)+2)
	for _, k := range keep {
		if v := nctx.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	env = append(env,
		"CURIA_AGENT_PLUGIN_PROTOCOL="+AgentPluginProtocolID,
		"CURIA_AGENT_PLUGIN_NAME="+pluginName,
	)
	return env
}

// DiscoverPlugins scans `$CURIA_HOME/plugins/` for external plugin agents and
// registers them into the Registry.
//
// Supported plugin layouts:
//  1. Directory plugin containing `agent.json` (static ExternalAgentManifest,
//     optionally paired with a security-validated `plugin` or `run` executable).
//  2. Security-validated executable plugin discovered by `internal/plugins.Discover`
//     whose sibling `plugin.json` contains an `"agent"` object.
//
// Security invariants:
//   - Reuses `internal/plugins.Discover` ownership/permission/symlink-containment
//     checks; any plugin directory rejected by `plugins.Discover` for a security
//     violation is NEVER read for `agent.json` (no fallthrough).
//   - Applies identical containment, owner UID, and non-group/other-writable
//     checks to `pluginsDir`, plugin subdirectories, and manifest files opened
//     via `os.OpenRoot` with `O_NOFOLLOW|O_NONBLOCK`.
//   - Built-in core engine IDs (`claude`, `codex`, `agy`, `cursor`) can never
//     be shadowed by external plugins.
func (r *Registry) DiscoverPlugins(curiaHome string) ([]PluginAgent, []PluginDiscoveryWarning) {
	if strings.TrimSpace(curiaHome) == "" {
		curiaHome = config.DefaultHome()
	}
	myUID := uint32(os.Getuid())
	pluginsDir := filepath.Join(curiaHome, "plugins")

	dirLinfo, err := os.Lstat(pluginsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, []PluginDiscoveryWarning{{
			Path:   pluginsDir,
			Reason: fmt.Sprintf("lstat plugins dir: %v", err),
		}}
	}
	if dirLinfo.Mode()&os.ModeSymlink != 0 {
		if err := verifyFileOwnerUID(dirLinfo, myUID); err != nil {
			return nil, []PluginDiscoveryWarning{{
				Path:   pluginsDir,
				Reason: fmt.Sprintf("plugins dir symlink rejected: %v", err),
			}}
		}
	}
	realPluginsDir, err := filepath.EvalSymlinks(pluginsDir)
	if err != nil {
		return nil, []PluginDiscoveryWarning{{
			Path:   pluginsDir,
			Reason: fmt.Sprintf("resolve plugins dir: %v", err),
		}}
	}
	dirInfo, err := os.Stat(realPluginsDir)
	if err != nil || !dirInfo.IsDir() {
		return nil, nil
	}
	if err := verifyDirSecurity(dirInfo, myUID); err != nil {
		return nil, []PluginDiscoveryWarning{{
			Path:   pluginsDir,
			Reason: fmt.Sprintf("insecure plugins directory: %v", err),
		}}
	}

	discoveredExecs, rawWarnings := plugins.Discover(curiaHome)
	execByName := make(map[string]plugins.DiscoveredPlugin, len(discoveredExecs))
	for _, dp := range discoveredExecs {
		execByName[dp.Name] = dp
	}
	rejectedByDiscover := map[string]bool{}
	missingExecWarnings := map[string]PluginDiscoveryWarning{}
	var warnings []PluginDiscoveryWarning
	for _, w := range rawWarnings {
		if strings.Contains(w.Reason, "missing executable entrypoint") {
			// Hold back until we verify whether a secure declarative agent.json exists.
			missingExecWarnings[w.Name] = PluginDiscoveryWarning{
				Name:   w.Name,
				Path:   w.Path,
				Reason: w.Reason,
			}
			continue
		}
		if w.Name != "" {
			rejectedByDiscover[w.Name] = true
		}
		warnings = append(warnings, PluginDiscoveryWarning{
			Name:   w.Name,
			Path:   w.Path,
			Reason: w.Reason,
		})
	}

	entries, err := os.ReadDir(realPluginsDir)
	if err != nil {
		return nil, warnings
	}

	var loaded []PluginAgent
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		if !plugins.ValidPluginName(name) {
			continue
		}
		// Never fall through to read agent.json for a directory rejected by plugins.Discover!
		if rejectedByDiscover[name] {
			continue
		}

		fullPath := filepath.Join(realPluginsDir, name)
		resolvedDir, info, rerr := resolveContainedPath(fullPath, realPluginsDir, myUID)
		if rerr != nil {
			warnings = append(warnings, PluginDiscoveryWarning{Name: name, Path: fullPath, Reason: rerr.Error()})
			continue
		}
		if !info.IsDir() {
			continue
		}
		if derr := verifyDirSecurity(info, myUID); derr != nil {
			warnings = append(warnings, PluginDiscoveryWarning{Name: name, Path: fullPath, Reason: derr.Error()})
			continue
		}

		dp, hasExec := execByName[name]
		manifest, ok, warn := loadExternalAgentManifest(name, resolvedDir, dp, hasExec, myUID)
		if warn != nil {
			warnings = append(warnings, *warn)
			continue
		}
		if !ok {
			if mw, hadMW := missingExecWarnings[name]; hadMW {
				warnings = append(warnings, mw)
			}
			continue
		}
		if manifest.ID == "" {
			manifest.ID = name
		}
		execPath := ""
		if hasExec {
			execPath = dp.ExecPath
		}
		pa, err := NewPluginAgent(manifest, execPath, resolvedDir)
		if err != nil {
			warnings = append(warnings, PluginDiscoveryWarning{Name: name, Path: resolvedDir, Reason: err.Error()})
			continue
		}
		if err := r.Register(pa); err != nil {
			warnings = append(warnings, PluginDiscoveryWarning{Name: name, Path: resolvedDir, Reason: err.Error()})
			continue
		}
		loaded = append(loaded, *pa)
	}
	return loaded, warnings
}

func loadExternalAgentManifest(name, resolvedPluginDir string, dp plugins.DiscoveredPlugin, hasExec bool, myUID uint32) (ExternalAgentManifest, bool, *PluginDiscoveryWarning) {
	// 1. Check `$CURIA_HOME/plugins/<name>/agent.json` using os.OpenRoot + O_NOFOLLOW|O_NONBLOCK.
	raw, exists, err := readSecureRootFile(resolvedPluginDir, "agent.json", myUID)
	if err != nil {
		return ExternalAgentManifest{}, false, &PluginDiscoveryWarning{
			Name:   name,
			Path:   filepath.Join(resolvedPluginDir, "agent.json"),
			Reason: err.Error(),
		}
	}
	if exists {
		var m ExternalAgentManifest
		if jerr := json.Unmarshal(raw, &m); jerr != nil {
			return ExternalAgentManifest{}, false, &PluginDiscoveryWarning{
				Name:   name,
				Path:   filepath.Join(resolvedPluginDir, "agent.json"),
				Reason: fmt.Sprintf("invalid agent.json: %v", jerr),
			}
		}
		return m, true, nil
	}

	// 2. Check optional `"agent"` block inside `plugin.json` for executable plugins.
	if hasExec && dp.StaticManifestPath != "" {
		rawPJ, existsPJ, errPJ := readSecureRootFile(resolvedPluginDir, "plugin.json", myUID)
		if errPJ != nil {
			return ExternalAgentManifest{}, false, &PluginDiscoveryWarning{
				Name:   name,
				Path:   filepath.Join(resolvedPluginDir, "plugin.json"),
				Reason: errPJ.Error(),
			}
		}
		if existsPJ {
			var wrapper struct {
				Agent *ExternalAgentManifest `json:"agent"`
			}
			if json.Unmarshal(rawPJ, &wrapper) == nil && wrapper.Agent != nil {
				return *wrapper.Agent, true, nil
			}
		}
	}

	return ExternalAgentManifest{}, false, nil
}

// readSecureRootFile opens fileName inside rootDir using os.OpenRoot with
// O_NOFOLLOW|O_NONBLOCK, verifies regular file + owner UID + non-group/other
// writable permissions on the open fd, and reads up to maxAgentManifestBytes.
func readSecureRootFile(rootDir, fileName string, myUID uint32) ([]byte, bool, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, false, fmt.Errorf("open root %s: %w", rootDir, err)
	}
	defer root.Close()

	f, err := root.OpenFile(fileName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, false, fmt.Errorf("symlink %s rejected (O_NOFOLLOW)", fileName)
		}
		return nil, false, fmt.Errorf("open %s: %w", fileName, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat %s: %w", fileName, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", fileName)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, false, fmt.Errorf("insecure %s permissions %#o: writable by group or others", fileName, info.Mode().Perm())
	}
	if err := verifyFileOwnerUID(info, myUID); err != nil {
		return nil, false, fmt.Errorf("%s owner rejected: %w", fileName, err)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxAgentManifestBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", fileName, err)
	}
	if len(raw) > maxAgentManifestBytes {
		return nil, false, fmt.Errorf("%s exceeds max size (%d bytes)", fileName, maxAgentManifestBytes)
	}
	return raw, true, nil
}

func resolveContainedPath(entryPath, rootDir string, currentUID uint32) (string, os.FileInfo, error) {
	linfo, err := os.Lstat(entryPath)
	if err != nil {
		return "", nil, fmt.Errorf("lstat failed: %w", err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		if err := verifyFileOwnerUID(linfo, currentUID); err != nil {
			return "", nil, fmt.Errorf("symlink rejected: %w", err)
		}
	}
	resolved, err := filepath.EvalSymlinks(entryPath)
	if err != nil {
		return "", nil, fmt.Errorf("resolve path failed: %w", err)
	}
	if !isPathWithinDir(rootDir, resolved) {
		return "", nil, fmt.Errorf("symlink target %q escapes allowed directory %q", resolved, rootDir)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("stat failed: %w", err)
	}
	return resolved, info, nil
}

func isPathWithinDir(root, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func verifyFileOwnerUID(info os.FileInfo, currentUID uint32) error {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if st.Uid != currentUID && st.Uid != 0 {
			return fmt.Errorf("untrusted owner uid %d (expected %d or 0)", st.Uid, currentUID)
		}
	}
	return nil
}

func verifyDirSecurity(info os.FileInfo, currentUID uint32) error {
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("insecure directory permissions %#o: writable by group or others", info.Mode().Perm())
	}
	return verifyFileOwnerUID(info, currentUID)
}
