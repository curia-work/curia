package llmshim

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// ProviderOpenAI uses the OpenAI-compatible Chat Completions API (natively supports DeepSeek).
	ProviderOpenAI = "openai"
	// ProviderAnthropic uses the Anthropic Messages API.
	ProviderAnthropic = "anthropic"

	DefaultDeepSeekBaseURL  = "https://api.deepseek.com"
	DefaultDeepSeekModel    = "deepseek-chat"
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	DefaultAnthropicModel   = "claude-sonnet-4-20250514"

	DefaultMaxSteps       = 12
	HardCapMaxSteps       = 50
	DefaultMaxTokens      = 2048
	HardCapMaxTokens      = 16384
	DefaultMaxTotalTokens = 100000
	HardCapMaxTotalTokens = 1000000
	DefaultTimeout        = 120 * time.Second
	HardCapTimeout        = 10 * time.Minute
)

var (
	mentionFileRE     = regexp.MustCompile(`@"([^"]+)"|@([^\s]+)`)
	pointerENRE       = regexp.MustCompile(`First read all of ([^\s:]+):`)
	pointerZHRE       = regexp.MustCompile(`先读\s+([^\s]+)\s+全文`)
	nonSlugRE         = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
	bearerSecretRE    = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._\-+/=]{8,}`)
	skSecretRE        = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{8,}\b`)
	xAPIKeySecretRE   = regexp.MustCompile(`(?i)(x-api-key["']?\s*[:=]\s*["']?)[A-Za-z0-9._\-+/=]{8,}`)
	sensitiveEnvNames = []string{
		"DEEPSEEK_API_KEY",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"CURIA_LLM_API_KEY",
	}
)

// Config holds all configuration for the LLM-backed CLI shim.
type Config struct {
	Engine           string
	Provider         string
	BaseURL          string
	APIKey           string
	Model            string
	MaxSteps         int
	MaxTokens        int
	MaxTotalTokens   int
	Timeout          time.Duration
	WorkDir          string
	StateDir         string
	ClaudeDir        string
	CodexDir         string
	WorkerName       string
	SessionID        string
	CuriaBin         string
	SettingsFile     string
	CodexHooksFile   string
	HookLogFile      string
	SystemPromptFile string
	SystemPrompt     string
	InitialFile      string
	InitialPrompt    string
	AllowedReadDirs  []string
	AllowedCommands  []string
	NonInteractive   bool
	ExitOnDone       bool
	ExtraArgs        []string
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second))
	}
	return def
}

// IsValidEngine reports whether name maps to a supported shim engine ("claude" or "codex").
func IsValidEngine(name string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude", "claude-code":
		return "claude", true
	case "codex":
		return "codex", true
	default:
		return "", false
	}
}

// ParseCLIArgs parses argv (including argv[0] symlink dispatch as `claude` or `codex`)
// into a normalized Config with guardrails applied.
func ParseCLIArgs(argv []string) (Config, bool, error) {
	cfg := Config{
		Engine:           firstEnv("CURIA_LLM_ENGINE"),
		Provider:         strings.ToLower(firstEnv("CURIA_LLM_PROVIDER")),
		BaseURL:          firstEnv("CURIA_LLM_BASE_URL", "DEEPSEEK_BASE_URL"),
		APIKey:           firstEnv("CURIA_LLM_API_KEY", "DEEPSEEK_API_KEY"),
		Model:            firstEnv("CURIA_LLM_MODEL"),
		MaxSteps:         envInt("CURIA_LLM_MAX_STEPS", DefaultMaxSteps),
		MaxTokens:        envInt("CURIA_LLM_MAX_TOKENS", DefaultMaxTokens),
		MaxTotalTokens:   envInt("CURIA_LLM_MAX_TOTAL_TOKENS", DefaultMaxTotalTokens),
		Timeout:          envDuration("CURIA_LLM_TIMEOUT", DefaultTimeout),
		WorkDir:          firstEnv("CURIA_LLM_WORK_DIR"),
		StateDir:         firstEnv("CURIA_LLM_STATE_DIR", "CURIA_HOME"),
		ClaudeDir:        firstEnv("CURIA_LLM_CLAUDE_DIR", "CLAUDE_CONFIG_DIR"),
		CodexDir:         firstEnv("CURIA_LLM_CODEX_DIR", "CODEX_HOME"),
		WorkerName:       firstEnv("CURIA_LLM_WORKER_NAME", "CURIA_WORKER"),
		SessionID:        firstEnv("CURIA_LLM_SESSION_ID"),
		CuriaBin:         firstEnv("CURIA_LLM_CURIA_BIN", "CURIA_BIN"),
		HookLogFile:      firstEnv("CURIA_LLM_HOOK_LOG"),
		CodexHooksFile:   firstEnv("CURIA_LLM_CODEX_HOOKS_FILE"),
		NonInteractive:   envBool("CURIA_LLM_NON_INTERACTIVE"),
		ExitOnDone:       envBool("CURIA_LLM_EXIT_ON_DONE"),
	}

	// Detect engine from argv[0] symlink basename (`claude` or `codex`).
	if len(argv) > 0 {
		base := strings.ToLower(filepath.Base(argv[0]))
		if eng, ok := IsValidEngine(base); ok {
			cfg.Engine = eng
		}
	}
	if cfg.Engine == "" {
		cfg.Engine = "claude"
	}

	var args []string
	if len(argv) > 1 {
		args = argv[1:]
	}

	var positional []string
	var cliModel string
	var resumeID string
	hasExplicitSessionID := cfg.SessionID != ""

	takeVal := func(idx *int, flagBody string) (string, bool) {
		if _, val, ok := strings.Cut(flagBody, "="); ok {
			return val, true
		}
		if *idx+1 < len(args) {
			*idx++
			return args[*idx], true
		}
		return "", false
	}

	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if a == "-h" || a == "--help" {
			return cfg, true, nil
		}
		if a == "-p" || a == "--print" {
			cfg.NonInteractive = true
			cfg.ExitOnDone = true
			continue
		}
		if a == "--non-interactive" {
			cfg.NonInteractive = true
			continue
		}
		if a == "--exit-on-done" {
			cfg.ExitOnDone = true
			continue
		}
		if a == "-m" {
			if i+1 < len(args) {
				i++
				cliModel = args[i]
			}
			continue
		}
		if a == "-n" {
			if i+1 < len(args) {
				i++
				if cfg.WorkerName == "" {
					cfg.WorkerName = args[i]
				}
			}
			continue
		}
		if a == "-c" {
			if i+1 < len(args) {
				i++
				cfg.ExtraArgs = append(cfg.ExtraArgs, "-c", args[i])
			}
			continue
		}
		if strings.HasPrefix(a, "--") {
			name, _, _ := strings.Cut(a[2:], "=")
			switch name {
			case "engine":
				if v, ok := takeVal(&i, a[2:]); ok {
					if eng, valid := IsValidEngine(v); valid {
						cfg.Engine = eng
					} else {
						return cfg, false, fmt.Errorf("unsupported engine %q (expected claude or codex)", v)
					}
				}
			case "provider":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.Provider = strings.ToLower(strings.TrimSpace(v))
				}
			case "base-url":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.BaseURL = strings.TrimSpace(v)
				}
			case "api-key":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.APIKey = strings.TrimSpace(v)
				}
			case "model":
				if v, ok := takeVal(&i, a[2:]); ok {
					cliModel = strings.TrimSpace(v)
				}
			case "max-steps":
				if v, ok := takeVal(&i, a[2:]); ok {
					if n, err := strconv.Atoi(v); err == nil && n > 0 {
						cfg.MaxSteps = n
					}
				}
			case "max-tokens":
				if v, ok := takeVal(&i, a[2:]); ok {
					if n, err := strconv.Atoi(v); err == nil && n > 0 {
						cfg.MaxTokens = n
					}
				}
			case "timeout":
				if v, ok := takeVal(&i, a[2:]); ok {
					if d, err := time.ParseDuration(v); err == nil && d > 0 {
						cfg.Timeout = d
					} else if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 {
						cfg.Timeout = time.Duration(secs * float64(time.Second))
					}
				}
			case "work-dir", "cwd", "cd":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.WorkDir = v
				}
			case "state-dir":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.StateDir = v
				}
			case "claude-dir":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.ClaudeDir = v
				}
			case "codex-dir":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.CodexDir = v
				}
			case "worker-name":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.WorkerName = v
				}
			case "session-id":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.SessionID = v
					hasExplicitSessionID = true
				}
			case "resume":
				if v, ok := takeVal(&i, a[2:]); ok {
					resumeID = v
				}
			case "curia-bin":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.CuriaBin = v
				}
			case "settings":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.SettingsFile = v
				}
			case "hook-log":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.HookLogFile = v
				}
			case "append-system-prompt-file":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.SystemPromptFile = v
				}
			case "append-system-prompt":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.SystemPrompt = v
				}
			case "permission-mode", "effort", "system-prompt-snapshot", "output-format":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.ExtraArgs = append(cfg.ExtraArgs, "--"+name, v)
				}
			case "dangerously-skip-permissions", "allow-dangerously-skip-permissions",
				"dangerously-bypass-approvals-and-sandbox", "full-auto":
				cfg.ExtraArgs = append(cfg.ExtraArgs, a)
			default:
				cfg.ExtraArgs = append(cfg.ExtraArgs, a)
			}
			continue
		}
		positional = append(positional, a)
	}

	// Codex subcommands: `codex resume <sid> [prompt...]` or `codex exec [prompt...]`
	if cfg.Engine == "codex" && len(positional) > 0 {
		switch positional[0] {
		case "resume":
			if len(positional) >= 2 && resumeID == "" {
				resumeID = positional[1]
				positional = positional[2:]
			} else {
				positional = positional[1:]
			}
		case "exec":
			cfg.NonInteractive = true
			cfg.ExitOnDone = true
			positional = positional[1:]
		}
	}

	if !hasExplicitSessionID && resumeID != "" {
		cfg.SessionID = resumeID
	}
	if cfg.InitialPrompt == "" && len(positional) > 0 {
		cfg.InitialPrompt = strings.Join(positional, " ")
	}
	if cfg.Model == "" {
		cfg.Model = cliModel
	}

	cfg.Normalize()
	return cfg, false, nil
}

// Normalize fills defaults, resolves provider/baseURL/APIKey/model, extracts initial.md path,
// and enforces hard safety caps on steps, tokens, and timeout.
func (c *Config) Normalize() {
	if eng, ok := IsValidEngine(c.Engine); ok {
		c.Engine = eng
	} else {
		c.Engine = "claude"
	}

	// Infer provider when unspecified.
	if c.Provider == "" {
		baseLower := strings.ToLower(c.BaseURL)
		switch {
		case strings.Contains(baseLower, "anthropic"):
			c.Provider = ProviderAnthropic
		case c.APIKey == "" && strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) == "" && strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")) != "":
			c.Provider = ProviderAnthropic
		default:
			c.Provider = ProviderOpenAI
		}
	}
	if c.Provider != ProviderOpenAI && c.Provider != ProviderAnthropic {
		c.Provider = ProviderOpenAI
	}

	// Resolve provider-specific BaseURL, APIKey, and default Model.
	if c.Provider == ProviderAnthropic {
		if c.BaseURL == "" {
			c.BaseURL = firstEnv("ANTHROPIC_BASE_URL")
		}
		if c.BaseURL == "" {
			c.BaseURL = DefaultAnthropicBaseURL
		}
		if c.APIKey == "" {
			c.APIKey = firstEnv("ANTHROPIC_API_KEY")
		}
		if c.Model == "" || strings.EqualFold(c.Model, "default") {
			c.Model = DefaultAnthropicModel
		}
	} else {
		if c.BaseURL == "" {
			c.BaseURL = firstEnv("OPENAI_BASE_URL")
		}
		if c.BaseURL == "" {
			c.BaseURL = DefaultDeepSeekBaseURL
		}
		if c.APIKey == "" {
			c.APIKey = firstEnv("OPENAI_API_KEY")
		}
		if c.Model == "" || strings.EqualFold(c.Model, "default") {
			c.Model = DefaultDeepSeekModel
		}
	}
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")

	// Enforce hard guardrails.
	if c.MaxSteps <= 0 {
		c.MaxSteps = DefaultMaxSteps
	}
	if c.MaxSteps > HardCapMaxSteps {
		c.MaxSteps = HardCapMaxSteps
	}
	if c.MaxTokens <= 0 {
		c.MaxTokens = DefaultMaxTokens
	}
	if c.MaxTokens > HardCapMaxTokens {
		c.MaxTokens = HardCapMaxTokens
	}
	if c.MaxTotalTokens <= 0 {
		c.MaxTotalTokens = DefaultMaxTotalTokens
	}
	if c.MaxTotalTokens > HardCapMaxTotalTokens {
		c.MaxTotalTokens = HardCapMaxTotalTokens
	}
	if c.Timeout <= 0 {
		c.Timeout = DefaultTimeout
	}
	if c.Timeout > HardCapTimeout {
		c.Timeout = HardCapTimeout
	}

	if c.WorkDir == "" {
		if wd, err := os.Getwd(); err == nil {
			c.WorkDir = wd
		} else {
			c.WorkDir = "."
		}
	}
	if abs, err := filepath.Abs(c.WorkDir); err == nil {
		c.WorkDir = abs
	}

	homeDir, _ := os.UserHomeDir()
	if c.StateDir == "" && homeDir != "" {
		c.StateDir = filepath.Join(homeDir, ".curia")
	}
	if c.ClaudeDir == "" && homeDir != "" {
		c.ClaudeDir = filepath.Join(homeDir, ".claude")
	}
	if c.CodexDir == "" && homeDir != "" {
		c.CodexDir = filepath.Join(homeDir, ".codex")
	}

	if c.SessionID == "" {
		c.SessionID = fmt.Sprintf("llm-%s-%s", c.Engine, randHex(6))
	}

	// Extract referenced initial.md path from Claude @mention or Codex pointer message.
	if c.InitialFile == "" && c.InitialPrompt != "" {
		c.InitialFile = ExtractInitialFilePath(c.InitialPrompt)
	}

	// Allow sandboxed read_file access to the worker's own directory (for initial.md / prompt.md)
	// while write_file remains strictly confined to WorkDir.
	addReadDir := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		for _, existing := range c.AllowedReadDirs {
			if existing == dir {
				return
			}
		}
		c.AllowedReadDirs = append(c.AllowedReadDirs, dir)
	}
	if c.InitialFile != "" {
		addReadDir(filepath.Dir(c.InitialFile))
	}
	if c.StateDir != "" && c.WorkerName != "" {
		addReadDir(filepath.Join(c.StateDir, "workers", c.WorkerName))
	}
}

// ExtractInitialFilePath extracts the referenced initial.md file path from Curia's
// MentionMessage (`@/path/to/initial.md ...`) or PointerMessage (`First read all of /path/to/initial.md:`).
func ExtractInitialFilePath(prompt string) string {
	if m := mentionFileRE.FindStringSubmatch(prompt); len(m) >= 3 {
		cand := m[1]
		if cand == "" {
			cand = m[2]
		}
		if strings.HasPrefix(cand, "/") || strings.HasSuffix(cand, ".md") {
			return cand
		}
	}
	if m := pointerENRE.FindStringSubmatch(prompt); len(m) >= 2 {
		return m[1]
	}
	if m := pointerZHRE.FindStringSubmatch(prompt); len(m) >= 2 {
		return m[1]
	}
	return ""
}

// RedactSecrets replaces any plaintext API key or Bearer token patterns with "[REDACTED]".
func RedactSecrets(s string, extraSecrets ...string) string {
	out := s
	for _, sec := range extraSecrets {
		sec = strings.TrimSpace(sec)
		if len(sec) >= 4 {
			out = strings.ReplaceAll(out, sec, "[REDACTED]")
		}
	}
	for _, envKey := range sensitiveEnvNames {
		if v := strings.TrimSpace(os.Getenv(envKey)); len(v) >= 4 {
			out = strings.ReplaceAll(out, v, "[REDACTED]")
		}
	}
	out = bearerSecretRE.ReplaceAllString(out, "${1}[REDACTED]")
	out = xAPIKeySecretRE.ReplaceAllString(out, "${1}[REDACTED]")
	out = skSecretRE.ReplaceAllString(out, "[REDACTED]")
	return out
}

// SanitizeSubprocessEnv strips TMUX/TMUX_PANE, ambient host agent/bridge identity variables,
// and sensitive LLM API keys before launching hooks or sandboxed child commands, then applies explicit overrides.
func SanitizeSubprocessEnv(base []string, overrides map[string]string) []string {
	strip := map[string]bool{
		"TMUX":                             true,
		"TMUX_PANE":                        true,
		"DEEPSEEK_API_KEY":                 true,
		"OPENAI_API_KEY":                   true,
		"ANTHROPIC_API_KEY":                true,
		"CURIA_LLM_API_KEY":                true,
		"ANTIGRAVITY_CONVERSATION_ID":      true,
		"ANTIGRAVITY_ROOT_CONVERSATION_ID": true,
		"CURSOR_CONVERSATION_ID":           true,
		"CURIA_SECRETARY":                  true,
		"CURIA_BRIDGE_SOCK":                true,
		"CURIA_BRIDGE_TOKEN":               true,
		"CURIA_REMOTE_BRIDGE":              true,
		"AGENTSEC_BRIDGE_SOCK":             true,
		"AGENTSEC_BRIDGE_TOKEN":            true,
		"AGENTSEC_WORKER":                  true,
		"AGENTSEC_SECRETARY":               true,
	}
	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]bool, len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || strip[k] {
			continue
		}
		if v, hasOverride := overrides[k]; hasOverride {
			out = append(out, k+"="+v)
			seen[k] = true
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		if !seen[k] {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// SlugifyPath converts a workspace path into a Claude Code project directory slug.
func SlugifyPath(p string) string {
	s := nonSlugRE.ReplaceAllString(strings.TrimSpace(p), "-")
	if s == "" {
		return "-workspace"
	}
	return s
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func utcNowISO() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
