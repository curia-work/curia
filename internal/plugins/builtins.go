package plugins

import (
	"os/exec"
	"strings"
)

// BuiltinAgent describes one of the core public coding agents compiled directly
// into the Go curia binary. External integrations and private/gateway agents
// (e.g., ttadk, telegram, calendar from curia-work/curia-plugins) are discovered
// and executed dynamically from <home>/plugins/ via curia.plugin.stdio.v1.
type BuiltinAgent struct {
	ID               string   `json:"id"`
	Label            string   `json:"label"`
	Family           string   `json:"family"`
	Runtime          string   `json:"runtime"`
	Commands         []string `json:"commands"`
	ModelKey         string   `json:"model_key"`
	ResumeCmd        string   `json:"resume_cmd"`
	HookProtocol     string   `json:"hook_protocol"`
	HookEvents       []string `json:"hook_events"`
	TranscriptSource string   `json:"transcript_source"`
	Statusline       string   `json:"statusline"`
	InterruptKey     string   `json:"interrupt_key"`
	StartWaitSeconds int      `json:"start_wait_seconds,omitempty"`
	SupportsRemote   bool     `json:"supports_remote"`
	Inherits         string   `json:"inherits,omitempty"`
	FallbackModel    string   `json:"fallback_model,omitempty"`
	PreflightGuards  string   `json:"preflight_guards"`
}

var builtinAgentsCatalog = []BuiltinAgent{
	{
		ID:               "claude",
		Label:            "Claude Code",
		Family:           "Native Claude Code",
		Runtime:          "claude",
		Commands:         []string{"claude"},
		ModelKey:         "worker_model",
		ResumeCmd:        "claude --resume",
		HookProtocol:     "Per-worker settings.json",
		HookEvents:       []string{"SessionStart", "PreToolUse", "PostToolUse", "PermissionRequest", "Notification", "Stop", "StopFailure"},
		TranscriptSource: "$CLAUDE_CONFIG_DIR/projects/<enc>/<sid>.jsonl",
		Statusline:       "native",
		InterruptKey:     "Escape",
		SupportsRemote:   false,
		PreflightGuards:  "Native modelSettings [1m] auto-compact window",
	},
	{
		ID:               "agy",
		Label:            "Antigravity CLI",
		Family:           "Antigravity CLI",
		Runtime:          "agy",
		Commands:         []string{"agy"},
		ModelKey:         "agy_worker_model",
		ResumeCmd:        "agy --resume",
		HookProtocol:     `Global $AGY_CONFIG_DIR/hooks.json group "curia-worker"`,
		HookEvents:       []string{"SessionStart", "PreInvocation", "Stop"},
		TranscriptSource: "$AGY_DATA_DIR/brain/<sid>/.system_generated/logs/transcript.jsonl (+ transcript_full.jsonl) & conversations/<sid>.db",
		Statusline:       "custom-curia-statusline",
		InterruptKey:     "C-c",
		SupportsRemote:   true,
		PreflightGuards:  "agy_max_running (default 4); OAuth/settings/API key check; agy usage --json 120s cache",
	},
	{
		ID:               "codex",
		Label:            "OpenAI Codex CLI",
		Family:           "OpenAI Codex CLI",
		Runtime:          "codex",
		Commands:         []string{"codex"},
		ModelKey:         "codex_worker_model",
		ResumeCmd:        "codex resume",
		HookProtocol:     "Global $CODEX_HOME/hooks.json",
		HookEvents:       []string{"SessionStart", "UserPromptSubmit", "Stop"},
		TranscriptSource: "$CODEX_HOME/sessions/*/*/*/rollout-*-<sid>.jsonl",
		Statusline:       "native-footer",
		InterruptKey:     "Escape",
		SupportsRemote:   false,
		PreflightGuards:  "Checks auth.json / OPENAI_API_KEY / model_provider; auto-answers trust & resume-dir dialogs",
	},
	{
		ID:               "cursor",
		Label:            "Cursor Agent",
		Family:           "Cursor Agent (agent)",
		Runtime:          "cursor",
		Commands:         []string{"agent"},
		ModelKey:         "cursor_worker_model",
		ResumeCmd:        "agent --resume",
		HookProtocol:     "Global ~/.cursor/hooks.json",
		HookEvents:       []string{"sessionStart", "beforeSubmitPrompt", "stop"},
		TranscriptSource: "~/.cursor/chats/<md5(cwd)>/<sid> (+ reports/<w>.log)",
		Statusline:       "native-bottom-bar",
		InterruptKey:     "C-c",
		SupportsRemote:   false,
		FallbackModel:    "gpt-5.6-sol-high",
		PreflightGuards:  "cursor_max_running (half cores); nice -n 10; agent --list-models + probe cache; fallback model gpt-5.6-sol-high",
	},
}

// BuiltinAgents returns a deep copy of all built-in public agent descriptors.
func BuiltinAgents() []BuiltinAgent {
	out := make([]BuiltinAgent, len(builtinAgentsCatalog))
	for i, a := range builtinAgentsCatalog {
		out[i] = cloneBuiltinAgent(a)
	}
	return out
}

// LookupBuiltinAgent returns the built-in agent descriptor for id (case-insensitive).
func LookupBuiltinAgent(id string) (BuiltinAgent, bool) {
	key := strings.ToLower(strings.TrimSpace(id))
	for _, a := range builtinAgentsCatalog {
		if a.ID == key {
			return cloneBuiltinAgent(a), true
		}
	}
	return BuiltinAgent{}, false
}

// IsBuiltinAgent reports whether id names one of the compiled-in public agents.
func IsBuiltinAgent(id string) bool {
	_, ok := LookupBuiltinAgent(id)
	return ok
}

// BuiltinAgentAvailable checks whether all required CLI commands for the built-in
// agent are present on PATH.
func BuiltinAgentAvailable(id string) bool {
	a, ok := LookupBuiltinAgent(id)
	if !ok || len(a.Commands) == 0 {
		return false
	}
	for _, bin := range a.Commands {
		if _, err := exec.LookPath(bin); err != nil {
			return false
		}
	}
	return true
}

func cloneBuiltinAgent(a BuiltinAgent) BuiltinAgent {
	if a.Commands != nil {
		cp := make([]string, len(a.Commands))
		copy(cp, a.Commands)
		a.Commands = cp
	}
	if a.HookEvents != nil {
		cp := make([]string, len(a.HookEvents))
		copy(cp, a.HookEvents)
		a.HookEvents = cp
	}
	return a
}
