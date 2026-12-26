package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/config"
)

// CoreEngineIDs lists the 4 built-in core engines compiled into Curia.
// Per the aggressive slimming policy (#141 A), third-party / org-specific
// engines (e.g. proxy wrappers) live outside the main repo as external plugin
// agents discovered via Registry.DiscoverPlugins.
var CoreEngineIDs = []string{"claude", "codex", "agy", "cursor"}

var (
	validAgentIDRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	validEnvKeyRE    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	validHookIdentRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	allowedHookKinds = map[string]bool{
		"start":  true,
		"prompt": true,
		"stop":   true,
	}
)

// ValidEnvKey reports whether k is a valid POSIX shell environment variable identifier.
func ValidEnvKey(k string) bool {
	return validEnvKeyRE.MatchString(k)
}

// IsProtectedEnvKey reports whether k is an internal Curia/AgentSec control
// environment variable or loader/shell hijacking variable that external plugins
// and remote host env configs must never override or spoof.
func IsProtectedEnvKey(k string) bool {
	upper := strings.ToUpper(strings.TrimSpace(k))
	if strings.HasPrefix(upper, "CURIA_") ||
		strings.HasPrefix(upper, "AGENTSEC_") ||
		strings.HasPrefix(upper, "LD_") ||
		strings.HasPrefix(upper, "DYLD_") {
		return true
	}
	switch upper {
	case "PATH", "BASH_ENV", "ENV", "IFS", "PROMPT_COMMAND":
		return true
	}
	return false
}

// ValidHookIdent reports whether s is a safe hook event/protocol identifier
// matching ^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$ (preventing shell/JSON injection).
func ValidHookIdent(s string) bool {
	return validHookIdentRE.MatchString(s)
}

// ValidateExternalEnvMap validates an untrusted env map (e.g. from a plugin
// manifest, dynamic RPC response, or remote ExtraEnv). When allowWorkerHome is
// true, CURIA_WORKER and CURIA_HOME are permitted only when matching the
// expected workerName/curiaHome values.
func ValidateExternalEnvMap(env map[string]string, allowWorkerHome bool, workerName, curiaHome string) error {
	for k, v := range env {
		if !ValidEnvKey(k) {
			return fmt.Errorf("invalid environment variable name %q", k)
		}
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("invalid environment variable value for %q: contains NUL", k)
		}
		if IsProtectedEnvKey(k) {
			if allowWorkerHome && ((k == "CURIA_WORKER" && v == workerName) || (k == "CURIA_HOME" && v == curiaHome)) {
				continue
			}
			return fmt.Errorf("protected environment variable %q cannot be set by external plugin", k)
		}
	}
	return nil
}

// Spec describes static capabilities and metadata of an Agent adapter.
type Spec struct {
	ID             string            `json:"id"`
	Label          string            `json:"label"`
	Describe       string            `json:"describe"`
	External       bool              `json:"external"`
	HasUsage       bool              `json:"has_usage"`
	SupportsRemote bool              `json:"supports_remote"`
	Commands       []string          `json:"commands"`
	ModelKey       string            `json:"model_key,omitempty"`
	ResumeCmd      string            `json:"resume_cmd,omitempty"`
	InterruptKey   string            `json:"interrupt_key"`
	SendBusy       string            `json:"send_busy,omitempty"`
	Protocol       string            `json:"protocol"`
	HookEvents     map[string]string `json:"hook_events,omitempty"`
	Nags           int               `json:"nags"`
	UpAfterSec     int               `json:"up_after_sec"`
	StartWaitSec   int               `json:"start_wait_sec"`
	FallbackModel  string            `json:"fallback_model,omitempty"`
	Source         string            `json:"source"` // "builtin" or "plugin:<name>"
}

// Availability reports whether an engine can be used on the current host.
type Availability struct {
	OK        bool   `json:"ok"`
	Reason    string `json:"reason,omitempty"`
	ReadyPath string `json:"ready_path,omitempty"`
	Warning   string `json:"warning,omitempty"`
}

// PreflightResult summarizes pre-launch checks (model validity, network config, etc.).
type PreflightResult struct {
	OK            bool     `json:"ok"`
	Error         string   `json:"error,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
	ResolvedModel string   `json:"resolved_model,omitempty"`
}

// RemoteLaunchOptions customizes worker command assembly when spawning on a remote SSH host.
type RemoteLaunchOptions struct {
	CuriaBin    string            `json:"curia_bin,omitempty"`
	BridgeSock  string            `json:"bridge_sock,omitempty"`
	BridgeToken string            `json:"bridge_token,omitempty"`
	InitialMD   string            `json:"initial_md,omitempty"`
	AgySettings string            `json:"agy_settings,omitempty"`
	ExtraEnv    map[string]string `json:"extra_env,omitempty"`
}

// LaunchRequest captures all inputs required to assemble an agent worker command.
type LaunchRequest struct {
	WorkerName    string
	WorkerDir     string
	WorkDir       string
	CuriaHome     string
	CuriaBin      string
	Model         string
	ResumeID      string
	IncludePrompt bool
	Effort        string
	ExtraArgs     []string
	Config        *config.Config
	Remote        *RemoteLaunchOptions
}

// CommandSpec is the structured and shell-formatted launch command for a worker or secretary.
type CommandSpec struct {
	Env          map[string]string `json:"env,omitempty"`
	Argv         []string          `json:"argv"`
	ShellCommand string            `json:"shell_command"`
	SpawnCommand string            `json:"spawn_command"`
}

// SecretaryLaunchRequest captures inputs for launching a Claude or Agy secretary process.
type SecretaryLaunchRequest struct {
	CuriaHome     string
	CuriaBin      string
	Model         string
	ResumeID      string
	InitialPrompt string
	SettingsPath  string
	PromptFile    string
	ExtraArgs     []string
	Config        *config.Config
}

// HookInstallOptions controls global hook installation for external agents.
type HookInstallOptions struct {
	CuriaBin          string
	CuriaHome         string
	HooksFileOverride string // optional override (e.g. for isolated tests)
	GroupName         string // optional named group (Agy: "curia-worker" / "curia-secretary")
}

// HookInstallResult reports the outcome of installing an agent's global hooks.
type HookInstallResult struct {
	Path       string `json:"path"`
	Changed    bool   `json:"changed"`
	BackupPath string `json:"backup_path,omitempty"`
}

// DialogAction describes how Curia should react to an interactive startup/runtime dialog.
type DialogAction struct {
	Kind       string   `json:"kind"`                  // "none", "trust", "resume_dir", "hooks_review", "credits"
	AutoAnswer bool     `json:"auto_answer,omitempty"` // true when Curia may send Keys automatically
	Keys       []string `json:"keys,omitempty"`
	Hint       string   `json:"hint,omitempty"`
}

// RuntimeContext provides injectable OS/environment/exec seams so every engine
// can be tested deterministically under `-race` without mutating process globals
// or touching real user home files.
type RuntimeContext struct {
	LookPath      func(file string) (string, error)
	Getenv        func(key string) string
	HomeDir       func() (string, error)
	GOOS          string
	Now           func() time.Time
	RunCmd        func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error)
	NumCPU        func() int
	ActiveWorkers func(agentID, exclude string) []string
}

// DefaultRuntimeContext returns a RuntimeContext backed by the host OS.
func DefaultRuntimeContext() *RuntimeContext {
	return &RuntimeContext{
		LookPath: exec.LookPath,
		Getenv:   os.Getenv,
		HomeDir:  os.UserHomeDir,
		GOOS:     runtime.GOOS,
		Now:      time.Now,
		RunCmd:   defaultRunCmd,
		NumCPU:   runtime.NumCPU,
	}
}

func defaultRunCmd(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = env
	}
	return cmd.CombinedOutput()
}

func normalizeCtx(ctx *RuntimeContext) *RuntimeContext {
	def := DefaultRuntimeContext()
	if ctx == nil {
		return def
	}
	out := *ctx
	if out.LookPath == nil {
		out.LookPath = def.LookPath
	}
	if out.Getenv == nil {
		out.Getenv = def.Getenv
	}
	if out.HomeDir == nil {
		out.HomeDir = def.HomeDir
	}
	if out.GOOS == "" {
		out.GOOS = def.GOOS
	}
	if out.Now == nil {
		out.Now = def.Now
	}
	if out.RunCmd == nil {
		out.RunCmd = def.RunCmd
	}
	if out.NumCPU == nil {
		out.NumCPU = def.NumCPU
	}
	return &out
}

func (c *RuntimeContext) home() string {
	h, err := c.HomeDir()
	if err != nil {
		return ""
	}
	return h
}

// Agent is the unified Pure-Go interface implemented by the 4 built-in core
// engines (claude, codex, agy, cursor) and by external plugin agents.
type Agent interface {
	Spec() Spec
	DefaultModel(cfg *config.Config) string
	Available(ctx *RuntimeContext, cfg *config.Config) Availability
	Preflight(ctx *RuntimeContext, cfg *config.Config, model string) PreflightResult
	CheckRoom(ctx *RuntimeContext, cfg *config.Config, action, excludeWorker string) error
	BuildCommand(ctx *RuntimeContext, req LaunchRequest) (CommandSpec, error)
	ResumeArgs(resumeID string) []string
	ResumeHint(resumeID string) string
	ConversationExists(ctx *RuntimeContext, sessionID string) bool
	HooksFile(ctx *RuntimeContext) string
	InstallHooks(ctx *RuntimeContext, opts HookInstallOptions) (HookInstallResult, error)
	SessionIDFromPayload(payload map[string]any) string
	StartReply(rules string) map[string]any
	StopEvent(payload map[string]any) (status string, loopCount int)
	StopReply(reminder string) map[string]any
	EvaluateDialog(screen string) DialogAction
	ScreenUp(screen string) bool
	ModelMatches(ctx *RuntimeContext, cfg *config.Config, requested, shown string) bool
}

// ModelMatcher is an optional interface that external plugin agents can
// implement to claim specific model identifiers during model routing.
type ModelMatcher interface {
	MatchesModel(model string) bool
}

// Registry holds built-in core engines and dynamically registered external
// plugin agents. All methods are safe for concurrent use.
type Registry struct {
	mu       sync.RWMutex
	agents   map[string]Agent
	builtins map[string]bool
}

// NewRegistry returns a Registry pre-populated with the 4 core engines:
// claude, codex, agy, cursor.
func NewRegistry() *Registry {
	r := &Registry{
		agents:   make(map[string]Agent, len(CoreEngineIDs)),
		builtins: make(map[string]bool, len(CoreEngineIDs)),
	}
	for _, a := range []Agent{
		NewClaudeAgent(),
		NewCodexAgent(),
		NewAgyAgent(),
		NewCursorAgent(),
	} {
		id := strings.ToLower(strings.TrimSpace(a.Spec().ID))
		r.agents[id] = a
		r.builtins[id] = true
	}
	return r
}

// Register registers an external/custom Agent into the registry.
// Built-in core engine IDs cannot be overwritten.
func (r *Registry) Register(a Agent) error {
	if a == nil {
		return errors.New("agent must not be nil")
	}
	id := strings.ToLower(strings.TrimSpace(a.Spec().ID))
	if !ValidAgentID(id) {
		return fmt.Errorf("invalid agent id %q (must match ^[a-z0-9][a-z0-9_-]{0,63}$)", id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.builtins[id] {
		return fmt.Errorf("cannot override built-in core engine %q", id)
	}
	r.agents[id] = a
	return nil
}

// Unregister removes a non-builtin agent by ID.
func (r *Registry) Unregister(id string) bool {
	key := strings.ToLower(strings.TrimSpace(id))
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.builtins[key] {
		return false
	}
	if _, ok := r.agents[key]; !ok {
		return false
	}
	delete(r.agents, key)
	return true
}

// Get looks up an agent by ID (case-insensitive).
func (r *Registry) Get(id string) (Agent, bool) {
	key := strings.ToLower(strings.TrimSpace(id))
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.agents[key]
	return a, ok
}

// ByProtocol returns the first agent speaking the given hook protocol.
func (r *Registry) ByProtocol(protocol string) (Agent, bool) {
	want := strings.ToLower(strings.TrimSpace(protocol))
	if want == "" {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, id := range CoreEngineIDs {
		if a, ok := r.agents[id]; ok && strings.EqualFold(a.Spec().Protocol, want) {
			return a, true
		}
	}
	var extraIDs []string
	for id := range r.agents {
		if !r.builtins[id] {
			extraIDs = append(extraIDs, id)
		}
	}
	sort.Strings(extraIDs)
	for _, id := range extraIDs {
		if a := r.agents[id]; strings.EqualFold(a.Spec().Protocol, want) {
			return a, true
		}
	}
	return nil, false
}

// List returns all registered agents: the 4 built-ins in canonical order,
// followed by external plugin agents sorted alphabetically.
func (r *Registry) List() []Agent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Agent, 0, len(r.agents))
	for _, id := range CoreEngineIDs {
		if a, ok := r.agents[id]; ok {
			out = append(out, a)
		}
	}
	var extra []string
	for id := range r.agents {
		if !r.builtins[id] {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	for _, id := range extra {
		out = append(out, r.agents[id])
	}
	return out
}

// IDs returns all registered agent IDs in canonical List() order.
func (r *Registry) IDs() []string {
	list := r.List()
	ids := make([]string, len(list))
	for i, a := range list {
		ids[i] = a.Spec().ID
	}
	return ids
}

// IsBuiltin reports whether id is one of the 4 core compiled-in engines.
func (r *Registry) IsBuiltin(id string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.builtins[strings.ToLower(strings.TrimSpace(id))]
}

// ResolveForWorker resolves the Agent adapter for a worker registry record.
// Missing "agent" defaults to "claude".
func (r *Registry) ResolveForWorker(worker map[string]any) (Agent, error) {
	name := "claude"
	if worker != nil {
		if raw, ok := worker["agent"].(string); ok && strings.TrimSpace(raw) != "" {
			name = strings.ToLower(strings.TrimSpace(raw))
		}
	}
	if a, ok := r.Get(name); ok {
		return a, nil
	}
	return nil, fmt.Errorf("unknown agent %q (registered: %s)", name, strings.Join(r.IDs(), ", "))
}

// RouteModel resolves the destination (Agent, effectiveModel) for switching a
// worker to targetModel (or spawning with an explicit model).
//
// Routing rules:
//   - If targetModel uses an explicit "agent:model" prefix where "agent" is a
//     registered agent ID, route to that agent (validating conversation compatibility
//     for existing external workers).
//   - If targetModel exactly names a registered external plugin agent, route to
//     that plugin agent using its default model from cfg.
//   - For Claude workers, check registered external plugin ModelMatchers (in
//     sorted order) before staying on "claude", allowing external plugins to claim
//     custom/gateway model IDs without hardcoding them in core Go code.
//   - External workers (codex, agy, cursor) keep their own engine on model switch
//     since conversations are bound to that engine's transcript/session store.
func (r *Registry) RouteModel(worker map[string]any, targetModel string, cfg *config.Config) (Agent, string, error) {
	current, err := r.ResolveForWorker(worker)
	if err != nil {
		return nil, "", err
	}
	model := strings.TrimSpace(targetModel)
	if model == "" {
		return current, current.DefaultModel(cfg), nil
	}

	// Explicit "agent:model" syntax (e.g. "codex:o4-mini" or "myplugin:custom-model").
	if prefix, rest, hasColon := strings.Cut(model, ":"); hasColon && ValidAgentID(strings.ToLower(prefix)) {
		if targetAgent, ok := r.Get(prefix); ok {
			if workerHasSession(worker) && current.Spec().ID != targetAgent.Spec().ID && (current.Spec().External || targetAgent.Spec().External) {
				return nil, "", fmt.Errorf("cannot switch active %s conversation to %s; spawn a new worker instead",
					current.Spec().Label, targetAgent.Spec().Label)
			}
			eff := strings.TrimSpace(rest)
			if eff == "" {
				eff = targetAgent.DefaultModel(cfg)
			}
			return targetAgent, eff, nil
		}
	}

	// Exact external plugin agent name shorthand (e.g. `--model myplugin`).
	if targetAgent, ok := r.Get(model); ok && !r.IsBuiltin(targetAgent.Spec().ID) {
		if workerHasSession(worker) && current.Spec().External && current.Spec().ID != targetAgent.Spec().ID {
			return nil, "", fmt.Errorf("cannot switch %s conversation to %s; spawn a new worker instead",
				current.Spec().Label, targetAgent.Spec().Label)
		}
		eff := targetAgent.DefaultModel(cfg)
		if eff == "" {
			return nil, "", fmt.Errorf("agent %q has no default model configured (%s)",
				targetAgent.Spec().ID, targetAgent.Spec().ModelKey)
		}
		return targetAgent, eff, nil
	}

	// If current worker is an external engine (codex, agy, cursor, or external plugin),
	// keep it bound to its engine.
	if current.Spec().External {
		return current, model, nil
	}

	// For non-external (Claude-compatible) conversations, allow registered external
	// plugin agents implementing ModelMatcher to claim matching model IDs.
	for _, cand := range r.List() {
		if r.IsBuiltin(cand.Spec().ID) {
			continue
		}
		if mm, ok := cand.(ModelMatcher); ok && mm.MatchesModel(model) {
			return cand, model, nil
		}
	}
	return current, model, nil
}

func workerHasSession(w map[string]any) bool {
	if w == nil {
		return false
	}
	if s, ok := w["session"].(string); ok && strings.TrimSpace(s) != "" {
		return true
	}
	if s, ok := w["status"].(string); ok && strings.TrimSpace(s) != "" {
		return true
	}
	return false
}

// DelegateOrder returns the preference-ordered agents for `curia delegate`:
// first any valid agents listed in config.json `delegate_agent`, followed by
// remaining external agents in Registry.List() order.
func (r *Registry) DelegateOrder(cfg *config.Config) []Agent {
	var want []string
	if cfg != nil && cfg.Raw != nil {
		switch v := cfg.Raw["delegate_agent"].(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				want = append(want, s)
			}
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					want = append(want, strings.TrimSpace(s))
				}
			}
		case []string:
			for _, s := range v {
				if s = strings.TrimSpace(s); s != "" {
					want = append(want, s)
				}
			}
		}
	}
	seen := map[string]bool{}
	var out []Agent
	for _, id := range want {
		if a, ok := r.Get(id); ok && !seen[a.Spec().ID] {
			seen[a.Spec().ID] = true
			out = append(out, a)
		}
	}
	for _, a := range r.List() {
		if a.Spec().External && !seen[a.Spec().ID] {
			seen[a.Spec().ID] = true
			out = append(out, a)
		}
	}
	return out
}

// FirstAvailableDelegate picks either the explicitly requested agent or the
// first available agent in DelegateOrder(cfg).
func (r *Registry) FirstAvailableDelegate(ctx *RuntimeContext, cfg *config.Config, requested string) (Agent, error) {
	nctx := normalizeCtx(ctx)
	if strings.TrimSpace(requested) != "" {
		a, ok := r.Get(requested)
		if !ok {
			return nil, fmt.Errorf("unknown delegate agent %q (registered: %s)", requested, strings.Join(r.IDs(), ", "))
		}
		avail := a.Available(nctx, cfg)
		if !avail.OK {
			return nil, fmt.Errorf("%s is not available: %s", a.Spec().Label, avail.Reason)
		}
		return a, nil
	}
	var reasons []string
	for _, a := range r.DelegateOrder(cfg) {
		avail := a.Available(nctx, cfg)
		if avail.OK {
			return a, nil
		}
		reasons = append(reasons, fmt.Sprintf("%s (%s)", a.Spec().ID, avail.Reason))
	}
	return nil, fmt.Errorf("no delegate agent available: %s", strings.Join(reasons, "; "))
}

// ValidAgentID checks whether id matches ^[a-z0-9][a-z0-9_-]{0,63}$.
func ValidAgentID(id string) bool {
	return validAgentIDRE.MatchString(id)
}

// ---------- Shared helpers ----------

// SettingOff interprets config boolean/toggle values matching bin/curia setting_off().
func SettingOff(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return !x
	case int:
		return x == 0
	case float64:
		return x == 0
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "false", "off", "no", "0":
			return true
		}
	}
	return false
}

func configSetting(cfg *config.Config, key string) (any, bool) {
	if cfg == nil || cfg.Raw == nil {
		return nil, false
	}
	v, ok := cfg.Raw[key]
	return v, ok
}

func configString(cfg *config.Config, key, fallback string) string {
	v, ok := configSetting(cfg, key)
	if !ok || v == nil {
		return fallback
	}
	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		if s != "" {
			return s
		}
	}
	return fallback
}

func configStringSlice(cfg *config.Config, key string, fallback []string) []string {
	v, ok := configSetting(cfg, key)
	if !ok || v == nil {
		if fallback == nil {
			return nil
		}
		cp := make([]string, len(fallback))
		copy(cp, fallback)
		return cp
	}
	switch x := v.(type) {
	case string:
		return SplitShellArgs(x)
	case []string:
		cp := make([]string, len(x))
		copy(cp, x)
		return cp
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if item != nil {
				out = append(out, fmt.Sprint(item))
			}
		}
		return out
	default:
		return nil
	}
}

func configInt(cfg *config.Config, key string, fallback int) (int, bool) {
	v, ok := configSetting(cfg, key)
	if !ok || v == nil {
		return fallback, false
	}
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" || strings.EqualFold(s, "auto") {
			return fallback, false
		}
		if n, err := strconv.Atoi(s); err == nil {
			return n, true
		}
	}
	return fallback, false
}

func checkBaseAvailability(ctx *RuntimeContext, cfg *config.Config, spec Spec, lacking func(*RuntimeContext) string) Availability {
	nctx := normalizeCtx(ctx)
	lang := "zh"
	if cfg != nil {
		lang = cfg.Lang()
	}
	tr := func(zh, en string) string {
		if lang == "en" {
			return en
		}
		return zh
	}

	setting, hasSetting := configSetting(cfg, spec.ID)
	if hasSetting && SettingOff(setting) {
		return Availability{
			OK:     false,
			Reason: tr(fmt.Sprintf(`已关（config.json 里 "%s": false）`, spec.ID), fmt.Sprintf(`off ("%s": false in config.json)`, spec.ID)),
		}
	}

	var missing []string
	readyPath := ""
	for i, bin := range spec.Commands {
		p, err := nctx.LookPath(bin)
		if err != nil || p == "" {
			missing = append(missing, bin)
		} else if i == 0 {
			readyPath = p
		}
	}

	lack := ""
	if len(missing) > 0 {
		joined := strings.Join(missing, " / ")
		lack = tr(fmt.Sprintf("这台机器上没有 %s 命令", joined), fmt.Sprintf("no %s command on this machine", joined))
	} else if lacking != nil {
		lack = lacking(nctx)
	}
	if lack != "" {
		prefix := ""
		if b, ok := setting.(bool); ok && b {
			prefix = tr("config.json 里开着，但", "on in config.json, but ")
		}
		return Availability{OK: false, Reason: prefix + lack}
	}
	return Availability{
		OK:        true,
		ReadyPath: readyPath,
		Reason:    tr(fmt.Sprintf("可用（%s）", readyPath), fmt.Sprintf("available (%s)", readyPath)),
	}
}

// PointerMessage returns the task-off-argv pointer text for external agents
// (Codex, Agy, Cursor) so raw task prompts never appear in process argv / ps.
func PointerMessage(initialPath, lang string) string {
	if lang == "en" {
		return fmt.Sprintf(
			"First read all of %s: it is the secretary's message to you (your task, or why you were woken), kept in a file only so it stays off the command line. Act on it.",
			initialPath,
		)
	}
	return fmt.Sprintf(
		"先读 %s 全文：那是秘书给你的消息原文（任务书或唤醒说明），放在文件里只为不让它出现在命令行上。照它做。",
		initialPath,
	)
}

// MentionMessage returns the @-mention message for Claude Code so Claude
// attaches initial.md without placing task text in argv.
func MentionMessage(initialPath, lang string) string {
	at := "@" + initialPath
	if strings.ContainsAny(initialPath, " \t\n\r") {
		at = fmt.Sprintf(`@"%s"`, initialPath)
	}
	if lang == "en" {
		return at + " The attached file is the secretary's message to you (your task, or why you were woken), as if typed here; it is in a file only so it stays off the command line. Act on it."
	}
	return at + " 附上的文件是秘书给你的消息原文（任务书或唤醒说明），等同于这条消息本身，放在文件里只为不让它出现在命令行上。照它做。"
}

// ShellQuote safely single-quotes a POSIX shell argument (matching Python shlex.quote).
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '@' || c == '%' || c == '+' || c == '=' || c == ':' || c == ',' || c == '.' || c == '/' || c == '-' || c == '_') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// FormatShellCommand builds a deterministic POSIX shell command string with
// sorted KEY=VALUE env prefixes (CURIA_WORKER and CURIA_HOME first) and quoted argv.
func FormatShellCommand(env map[string]string, argv []string) string {
	var parts []string
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		priority := map[string]int{
			"CURIA_WORKER":              0,
			"CURIA_MODEL":               1,
			"CURIA_HOME":                2,
			"CURIA_BRIDGE_SOCK":         3,
			"CURIA_BRIDGE_TOKEN":        4,
			"CURIA_SECRETARY":           5,
			"CURIA_SECRETARY_AGENT":     6,
			"AGY_CLI_MAC_OPTION_AS_ALT": 7,
		}
		for k := range env {
			if ValidEnvKey(k) {
				keys = append(keys, k)
			}
		}
		sort.Slice(keys, func(i, j int) bool {
			pi, oki := priority[keys[i]]
			pj, okj := priority[keys[j]]
			if oki && okj {
				return pi < pj
			}
			if oki {
				return true
			}
			if okj {
				return false
			}
			return keys[i] < keys[j]
		})
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, ShellQuote(env[k])))
		}
	}
	for _, arg := range argv {
		parts = append(parts, ShellQuote(arg))
	}
	return strings.Join(parts, " ")
}

// SplitShellArgs splits a shell-style argument string honoring single/double
// quotes and backslash escapes (equivalent to Python shlex.split for CLI flags).
func SplitShellArgs(s string) []string {
	var args []string
	var cur strings.Builder
	inToken := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			if quote == '"' && c == '\\' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			inToken = true
		case '\\':
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				inToken = true
			}
		case ' ', '\t', '\n', '\r':
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args
}

func hasCLIFlag(args []string, flag string) bool {
	prefix := flag + "="
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

func resolveCuriaBin(reqCuriaBin string) string {
	if s := strings.TrimSpace(reqCuriaBin); s != "" {
		return s
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return "curia"
}

func resolveCuriaHome(reqHome string, cfg *config.Config) string {
	if s := strings.TrimSpace(reqHome); s != "" {
		return s
	}
	if cfg != nil && strings.TrimSpace(cfg.Home) != "" {
		return cfg.Home
	}
	return config.DefaultHome()
}

func langOf(cfg *config.Config) string {
	if cfg != nil {
		return cfg.Lang()
	}
	return "zh"
}

// atomicWriteJSONFile writes data atomically with optional timestamped backup
// when content changed. Returns (changed, backupPath, err).
func atomicWriteFileWithBackup(path string, content []byte, now time.Time) (bool, string, error) {
	oldBytes, readErr := os.ReadFile(path)
	hadOld := readErr == nil
	if hadOld && string(oldBytes) == string(content) {
		return false, "", nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, "", err
	}
	backupPath := ""
	if hadOld && len(oldBytes) > 0 {
		backupPath = filepath.Join(filepath.Dir(path), fmt.Sprintf("%s.bak-curia-%d", filepath.Base(path), now.Unix()))
		if err := os.WriteFile(backupPath, oldBytes, 0o600); err != nil {
			return false, "", err
		}
	}
	tmp := fmt.Sprintf("%s.curia-tmp.%d.%d", path, os.Getpid(), now.UnixNano())
	if err := os.WriteFile(tmp, content, 0o600); err != nil {
		return false, backupPath, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, backupPath, err
	}
	return true, backupPath, nil
}

// installGlobalHooksFile implements the shared hook installer for Codex/Cursor
// global hooks.json files: removes stale CURIA_WORKER entries across all events,
// preserves user hooks, installs guarded commands for hookEvents, writes a
// timestamped backup on change, and atomically replaces the file.
func installGlobalHooksFile(
	path string,
	emptyTemplate map[string]any,
	hookEvents map[string]string,
	protocol string,
	curiaBin string,
	entryBuilder func(event, command string) map[string]any,
	now time.Time,
) (HookInstallResult, error) {
	res := HookInstallResult{Path: path}
	if path == "" {
		return res, nil
	}
	oldBytes, err := os.ReadFile(path)
	conf := map[string]any{}
	if err == nil && strings.TrimSpace(string(oldBytes)) != "" {
		if jerr := json.Unmarshal(oldBytes, &conf); jerr != nil {
			return res, fmt.Errorf("parse %s: %w", path, jerr)
		}
	} else {
		for k, v := range emptyTemplate {
			conf[k] = v
		}
	}

	hooks, _ := conf["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}

	// Strip stale CURIA_WORKER entries from all existing events while preserving user hooks.
	for event, rawList := range hooks {
		items, ok := rawList.([]any)
		if !ok {
			continue
		}
		kept := make([]any, 0, len(items))
		for _, item := range items {
			b, _ := json.Marshal(item)
			if !strings.Contains(string(b), "CURIA_WORKER") && !strings.Contains(string(b), "AGENTSEC_WORKER") {
				kept = append(kept, item)
			}
		}
		_, isCuriaEvent := hookEvents[event]
		if len(kept) > 0 || len(items) == 0 || isCuriaEvent {
			hooks[event] = kept
		} else {
			delete(hooks, event)
		}
	}

	if !ValidHookIdent(protocol) {
		return res, fmt.Errorf("invalid hook protocol %q", protocol)
	}
	// Install entries in deterministic sorted event order.
	events := make([]string, 0, len(hookEvents))
	for ev, kind := range hookEvents {
		if !ValidHookIdent(ev) {
			return res, fmt.Errorf("invalid hook event name %q", ev)
		}
		if !allowedHookKinds[kind] {
			return res, fmt.Errorf("invalid hook kind %q for event %q (expected start|prompt|stop)", kind, ev)
		}
		events = append(events, ev)
	}
	sort.Strings(events)
	for _, ev := range events {
		kind := hookEvents[ev]
		cmd := fmt.Sprintf(`[ -z "${CURIA_WORKER:-}" ] || %s hook %s %s`,
			ShellQuote(curiaBin), ShellQuote("agent-"+kind), ShellQuote(protocol))
		existing, _ := hooks[ev].([]any)
		existing = append(existing, entryBuilder(ev, cmd))
		hooks[ev] = existing
	}
	conf["hooks"] = hooks

	newBytes, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return res, err
	}
	newBytes = append(newBytes, '\n')

	changed, backup, err := atomicWriteFileWithBackup(path, newBytes, now)
	if err != nil {
		return res, err
	}
	res.Changed = changed
	res.BackupPath = backup
	return res, nil
}

// RenderPrompt evaluates nested `<!-- if <name> -->` / `<!-- else -->` /
// `<!-- end <name> -->` conditional blocks against the available map.
var (
	promptIfRE   = regexp.MustCompile(`^\s*<!--\s*if\s+([a-z0-9_-]+)\s*-->\s*$`)
	promptElseRE = regexp.MustCompile(`^\s*<!--\s*else\s*-->\s*$`)
	promptEndRE  = regexp.MustCompile(`^\s*<!--\s*end\s+([a-z0-9_-]+)\s*-->\s*$`)
)

func RenderPrompt(template string, available map[string]bool) string {
	type frame struct {
		cond        bool
		inElse      bool
		parentAlive bool
	}
	lines := strings.SplitAfter(template, "\n")
	var stack []frame
	var out strings.Builder

	alive := func() bool {
		if len(stack) == 0 {
			return true
		}
		top := stack[len(stack)-1]
		if !top.parentAlive {
			return false
		}
		if top.inElse {
			return !top.cond
		}
		return top.cond
	}

	for _, line := range lines {
		trimmed := strings.TrimRight(line, "\r\n")
		if m := promptIfRE.FindStringSubmatch(trimmed); len(m) == 2 {
			stack = append(stack, frame{
				cond:        available[m[1]],
				parentAlive: alive(),
			})
			continue
		}
		if promptElseRE.MatchString(trimmed) && len(stack) > 0 {
			stack[len(stack)-1].inElse = true
			continue
		}
		if promptEndRE.MatchString(trimmed) && len(stack) > 0 {
			stack = stack[:len(stack)-1]
			continue
		}
		if alive() {
			out.WriteString(line)
		}
	}
	return out.String()
}
