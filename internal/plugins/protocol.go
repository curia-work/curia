package plugins

import (
	"encoding/json"
	"strings"
	"time"
)

const (
	// ProtocolVersion is the wire envelope version for curia.plugin.stdio.v1.
	ProtocolVersion = 1
	// ProtocolID is the frozen contract identifier.
	ProtocolID = "curia.plugin.stdio.v1"
	// StdioFlag is passed to external plugin executables in stdio RPC mode.
	StdioFlag = "--curia-plugin-stdio=v1"
	// CLIFlag is passed to external plugin executables in CLI passthrough mode.
	CLIFlag = "--curia-cli"

	// MaxFrameBytes is the maximum single NDJSON frame size (4 MiB).
	MaxFrameBytes = 4 * 1024 * 1024
	// MaxStderrBytes caps captured diagnostic stderr per plugin invocation.
	MaxStderrBytes = 64 * 1024

	// CircuitBreakerThreshold is the consecutive watchdog_tick failure count
	// that trips a plugin's circuit breaker.
	CircuitBreakerThreshold = 5
	// CircuitBreakerCooldown is how long an open circuit breaker stays open.
	CircuitBreakerCooldown = 5 * time.Minute
)

// Wire protocol method names (docs/contracts/plugin-stdio-v1.md §3.2 & §4).
const (
	MethodDescribe         = "plugin.describe"
	MethodHookAgentArgs    = "hook.agent_args"
	MethodHookClaudeArgs   = "hook.claude_args" // alias for hook.agent_args
	MethodHookPrompt       = "hook.prompt"
	MethodHookAnswerDialog = "hook.answer_dialog"
	MethodHookReported     = "hook.reported"
	MethodHookRemindCheck  = "hook.remind_check"
	MethodHookDailyContext = "hook.daily_context"
	MethodHookWatchdogTick = "hook.watchdog_tick"
	MethodCommandExec      = "command.exec"
)

// Error codes defined by curia.plugin.stdio.v1 §3.2.
const (
	ErrCodeConfigMissing    = "CONFIG_MISSING"
	ErrCodePermissionDenied = "PERMISSION_DENIED"
	ErrCodeInvalidArgs      = "INVALID_ARGS"
	ErrCodeRateLimited      = "RATE_LIMITED"
	ErrCodeUpstreamError    = "UPSTREAM_ERROR"
	ErrCodeInternalError    = "INTERNAL_ERROR"
)

// Permission tokens defined by curia.plugin.stdio.v1 §5.2.
const (
	PermRemindersRead          = "reminders:read"
	PermRemindersMoveSecretary = "reminders:move_secretary"
	PermAlertsRaise            = "alerts:raise"
	PermLogLifecycle           = "log:lifecycle"
	PermMuxAnswerDialog        = "mux:answer_dialog"
	PermNetwork                = "network"
	PermFSConfig               = "fs:config"
)

// Effect types defined by curia.plugin.stdio.v1 §4.3.
const (
	EffectAlertsRaise            = "alerts.raise"
	EffectRemindersMoveSecretary = "reminders.move_secretary"
	EffectLogLifecycle           = "log.lifecycle"
	EffectMuxSendKeys            = "mux.send_keys"
)

// Callback method names defined by curia.plugin.stdio.v1 §3.3.
const (
	CallbackRemindersList = "host.reminders.list"
)

// RequestEnvelope is the Host -> Plugin NDJSON frame.
type RequestEnvelope struct {
	V      int    `json:"v"`
	ID     string `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params"`
}

// ProtocolError is a structured error returned inside a ResponseEnvelope or CallbackReply.
type ProtocolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Effect is a declarative host-audited action returned alongside a plugin response.
type Effect struct {
	Type    string   `json:"type"`
	Message string   `json:"message,omitempty"`
	Key     string   `json:"key,omitempty"`
	ID      string   `json:"id,omitempty"`
	NewDue  string   `json:"new_due,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Line    string   `json:"line,omitempty"`
	Target  string   `json:"target,omitempty"`
	Keys    []string `json:"keys,omitempty"`
}

// ResponseEnvelope is the Plugin -> Host terminal NDJSON frame.
type ResponseEnvelope struct {
	V       int             `json:"v"`
	ID      string          `json:"id"`
	OK      bool            `json:"ok"`
	Result  json.RawMessage `json:"result,omitempty"`
	Effects []Effect        `json:"effects,omitempty"`
	Error   *ProtocolError  `json:"error,omitempty"`
}

// CallbackRequest is a Plugin -> Host mid-flight callback frame.
type CallbackRequest struct {
	V      int             `json:"v"`
	CBID   string          `json:"cb_id"`
	Call   string          `json:"call"`
	Params json.RawMessage `json:"params,omitempty"`
}

// CallbackReply is a Host -> Plugin reply to a CallbackRequest.
type CallbackReply struct {
	V      int            `json:"v"`
	CBID   string         `json:"cb_id"`
	OK     bool           `json:"ok"`
	Result any            `json:"result,omitempty"`
	Error  *ProtocolError `json:"error,omitempty"`
}

// CommandSpec describes a CLI subcommand exposed by an external plugin.
type CommandSpec struct {
	Name    string `json:"name"`
	Summary string `json:"summary,omitempty"`
	CLIMode string `json:"cli_mode,omitempty"` // "rpc" or "passthrough"
}

// ExternalAgentSpec allows an external plugin under <home>/plugins/ to
// declaratively advertise a custom agent/engine adapter (e.g., proxy or
// gateway-backed agents from curia-work/curia-plugins) without hardcoding
// private logic in core Curia.
type ExternalAgentSpec struct {
	ID             string   `json:"id,omitempty"`
	Label          string   `json:"label,omitempty"`
	Runtime        string   `json:"runtime,omitempty"` // e.g. "claude", "codex", "agy", "codex|claude"
	Commands       []string `json:"commands,omitempty"`
	ModelKey       string   `json:"model_key,omitempty"`
	DefaultModel   string   `json:"default_model,omitempty"`
	ResumeCmd      string   `json:"resume_cmd,omitempty"`
	SupportsRemote bool     `json:"supports_remote,omitempty"`
}

// Manifest is the plugin.describe response schema (§4.1).
type Manifest struct {
	Name             string             `json:"name"`
	Version          string             `json:"version"`
	Protocol         string             `json:"protocol"`
	Description      string             `json:"description,omitempty"`
	Hooks            []string           `json:"hooks,omitempty"`
	Commands         []CommandSpec      `json:"commands,omitempty"`
	Permissions      []string           `json:"permissions,omitempty"`
	HostCallbacks    bool               `json:"host_callbacks,omitempty"`
	TimeoutOverrides map[string]int     `json:"timeout_overrides,omitempty"`
	Agent            *ExternalAgentSpec `json:"agent,omitempty"`
}

// SupportsHook reports whether the manifest subscribes to hookName
// (accepting either "prompt" or "hook.prompt", and aliasing "claude_args" <-> "agent_args").
func (m *Manifest) SupportsHook(hookName string) bool {
	if m == nil {
		return false
	}
	want := canonicalHookName(hookName)
	for _, h := range m.Hooks {
		if canonicalHookName(h) == want {
			return true
		}
	}
	return false
}

// HasDeclaredPermission reports whether the manifest declared perm.
func (m *Manifest) HasDeclaredPermission(perm string) bool {
	if m == nil {
		return false
	}
	for _, p := range m.Permissions {
		if p == perm {
			return true
		}
	}
	return false
}

// LookupCommand finds a CommandSpec by subcommand name.
func (m *Manifest) LookupCommand(subcmd string) (CommandSpec, bool) {
	if m == nil {
		return CommandSpec{}, false
	}
	for _, c := range m.Commands {
		if c.Name == subcmd {
			return c, true
		}
	}
	return CommandSpec{}, false
}

func canonicalHookName(name string) string {
	n := strings.TrimSpace(strings.ToLower(name))
	n = strings.TrimPrefix(n, "hook.")
	if n == "claude_args" {
		return "agent_args"
	}
	return n
}

func canonicalMethodName(method string) string {
	m := strings.TrimSpace(method)
	if m == MethodHookClaudeArgs {
		return MethodHookAgentArgs
	}
	return m
}

type timeoutSpec struct {
	defaultMs int
	maxMs     int
	override  string // key in manifest.timeout_overrides
}

var methodTimeouts = map[string]timeoutSpec{
	MethodDescribe:         {defaultMs: 2000, maxMs: 5000, override: "describe_ms"},
	MethodHookAgentArgs:    {defaultMs: 1000, maxMs: 2000, override: "agent_args_ms"},
	MethodHookPrompt:       {defaultMs: 2000, maxMs: 5000, override: "prompt_ms"},
	MethodHookAnswerDialog: {defaultMs: 2000, maxMs: 5000, override: "answer_dialog_ms"},
	MethodHookReported:     {defaultMs: 3000, maxMs: 10000, override: "reported_ms"},
	MethodHookRemindCheck:  {defaultMs: 3000, maxMs: 10000, override: "remind_check_ms"},
	MethodHookDailyContext: {defaultMs: 5000, maxMs: 15000, override: "daily_context_ms"},
	MethodHookWatchdogTick: {defaultMs: 15000, maxMs: 30000, override: "watchdog_tick_ms"},
	MethodCommandExec:      {defaultMs: 60000, maxMs: 300000, override: "command_exec_ms"},
}

// TimeoutBudget returns the host-enforced timeout for method, applying any
// manifest timeout_overrides clamped to the contract's max allowed override (§5.1).
func TimeoutBudget(method string, overrides map[string]int) time.Duration {
	cm := canonicalMethodName(method)
	spec, ok := methodTimeouts[cm]
	if !ok {
		return 5 * time.Second
	}
	ms := spec.defaultMs
	if overrides != nil {
		// Accept both "<hook>_ms" (per §4.1 example "watchdog_tick_ms") and full method + "_ms".
		for _, k := range []string{spec.override, cm + "_ms", cm} {
			if v, found := overrides[k]; found && v > 0 {
				ms = v
				break
			}
		}
	}
	if ms > spec.maxMs {
		ms = spec.maxMs
	}
	return time.Duration(ms) * time.Millisecond
}

// effectAllowedForMethod checks the allowed effects matrix from §4.2.
func effectAllowedForMethod(method, effectType string) bool {
	switch canonicalMethodName(method) {
	case MethodHookAgentArgs, MethodHookPrompt, MethodHookRemindCheck, MethodHookDailyContext, MethodDescribe:
		return false
	case MethodHookAnswerDialog:
		return effectType == EffectMuxSendKeys
	case MethodHookReported:
		return effectType == EffectAlertsRaise || effectType == EffectLogLifecycle
	case MethodHookWatchdogTick:
		return effectType == EffectRemindersMoveSecretary || effectType == EffectAlertsRaise || effectType == EffectLogLifecycle
	case MethodCommandExec:
		return effectType == EffectAlertsRaise || effectType == EffectRemindersMoveSecretary || effectType == EffectLogLifecycle
	default:
		return false
	}
}

// requiredPermissionForEffect maps each effect type to its required permission token (§4.3 & §5.2).
func requiredPermissionForEffect(effectType string) (string, bool) {
	switch effectType {
	case EffectAlertsRaise:
		return PermAlertsRaise, true
	case EffectRemindersMoveSecretary:
		return PermRemindersMoveSecretary, true
	case EffectLogLifecycle:
		return PermLogLifecycle, true
	case EffectMuxSendKeys:
		return PermMuxAnswerDialog, true
	default:
		return "", false
	}
}

// requiredPermissionForCallback maps each host callback to its required permission token (§3.3 & §5.2).
func requiredPermissionForCallback(call string) (string, bool) {
	switch call {
	case CallbackRemindersList:
		return PermRemindersRead, true
	default:
		return "", false
	}
}
