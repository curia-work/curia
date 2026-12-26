package simagent

import "time"

// Supported simulated CLI engines and built-in deterministic scenarios.
var (
	ValidEngines = []string{"claude", "agy", "codex", "cursor"}

	ValidScenarios = []string{
		"normal_lifecycle",
		"agy_trust_dialog",
		"claude_permission_gui_approve",
		"inline_batch_review_roundtrip",
		"api_retry_recovery",
	}

	// EngineShimNames maps engine name -> executable name expected in PATH.
	EngineShimNames = map[string]string{
		"claude": "claude",
		"agy":    "agy",
		"codex":  "codex",
		"cursor": "agent",
	}

	// DefaultModels maps engine name -> deterministic default model display name.
	DefaultModels = map[string]string{
		"claude": "claude-opus-4-7-sim",
		"agy":    "gemini-4-neon-high",
		"codex":  "gpt-6.1-sol",
		"cursor": "Gemini 4 Neon 1M High",
	}
)

// Config configures a SimulatedAgentCLI runtime.
type Config struct {
	Engine         string
	Scenario       string
	ScenarioFile   string
	SessionID      string
	WorkDir        string
	StateDir       string
	ClaudeDir      string
	AgyDir         string
	AgyConfigDir   string
	CodexDir       string
	SettingsFile   string
	AgyHooksFile   string
	HookLogFile    string
	Slug           string
	Model          string
	Task           string
	WorkerName     string
	CuriaBin       string
	EmitReports    bool
	StepDelay      time.Duration
	RetryDelay     time.Duration
	NonInteractive bool
	PrintMode      bool
	ListModels     bool
	RCMode         bool
	ExtraArgs      []string
}

// ScenarioScript allows deterministic JSON-driven custom E2E scenarios.
type ScenarioScript struct {
	Name           string              `json:"name,omitempty"`
	Engine         string              `json:"engine,omitempty"`
	Model          string              `json:"model,omitempty"`
	SessionID      string              `json:"session_id,omitempty"`
	NonInteractive *bool               `json:"non_interactive,omitempty"`
	Env            map[string]string   `json:"env,omitempty"`
	Hooks          map[string][]string `json:"hooks,omitempty"`
	Steps          []ScenarioStep      `json:"steps"`
	OnFollowUp     []ScenarioStep      `json:"on_follow_up,omitempty"`
}

// ScenarioStep describes a single deterministic action executed by the simulator.
type ScenarioStep struct {
	Action string `json:"action"`

	// Text / message / rendering fields
	Text       string            `json:"text,omitempty"`
	Phase      string            `json:"phase,omitempty"`
	Tokens     string            `json:"tokens,omitempty"`
	Thinking   string            `json:"thinking,omitempty"`
	Lines      []string          `json:"lines,omitempty"`
	Draft      string            `json:"draft,omitempty"`
	Interrupted bool             `json:"interrupted,omitempty"`
	Attempt    int               `json:"attempt,omitempty"`
	Total      int               `json:"total,omitempty"`
	DurationMs int               `json:"duration_ms,omitempty"`
	ExitCode   int               `json:"exit_code,omitempty"`
	AutoKey    string            `json:"auto_key,omitempty"`

	// Dialog fields
	Title    string   `json:"title,omitempty"`
	Command  string   `json:"command,omitempty"`
	Options  []string `json:"options,omitempty"`
	Multi    bool     `json:"multi,omitempty"`
	WriteIn  bool     `json:"write_in,omitempty"`
	RCMode   bool     `json:"rc_mode,omitempty"`

	// Tool fields
	ToolName  string              `json:"tool_name,omitempty"`
	ToolInput map[string]any      `json:"tool_input,omitempty"`
	Output    string              `json:"output,omitempty"`
	IsError   bool                `json:"is_error,omitempty"`
	Summary   string              `json:"summary,omitempty"`
	Steps     []map[string]string `json:"steps,omitempty"`

	// Usage metrics
	InputTokens         int `json:"input_tokens,omitempty"`
	OutputTokens        int `json:"output_tokens,omitempty"`
	CacheReadTokens     int `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`

	// Hook fields
	Event   string         `json:"event,omitempty"`
	Payload map[string]any `json:"payload,omitempty"`

	// Report fields
	ReportType string `json:"report_type,omitempty"`
	DID        string `json:"did,omitempty"`
	Next       string `json:"next,omitempty"`
	Result     string `json:"result,omitempty"`
	Ask        string `json:"ask,omitempty"`
	Issue      string `json:"issue,omitempty"`
	Notify     string `json:"notify,omitempty"`

	// Watch / exec fields
	WatchOnce    bool     `json:"watch_once,omitempty"`
	WatchTimeout int      `json:"watch_timeout,omitempty"`
	Args         []string `json:"args,omitempty"`

	// Truncation control for agy transcript_full hydration
	TruncateCompact *bool `json:"truncate_compact,omitempty"`
}

// IsValidEngine reports whether engine (or alias "agent") is supported.
func IsValidEngine(engine string) (string, bool) {
	switch engine {
	case "claude", "agy", "codex", "cursor":
		return engine, true
	case "agent":
		return "cursor", true
	default:
		return "", false
	}
}

// IsValidScenario reports whether scenario is one of the 5 built-in scenarios.
func IsValidScenario(scenario string) bool {
	for _, s := range ValidScenarios {
		if s == scenario {
			return true
		}
	}
	return false
}
