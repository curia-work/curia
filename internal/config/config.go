package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultReportSlimMaxChars = 900
	DefaultReportSlimMaxLines = 14
	DefaultBriefingNotesMax   = 800
)

// Config holds the Curia configuration loaded from $CURIA_HOME/config.json.
type Config struct {
	Home               string         `json:"-"`
	Raw                map[string]any `json:"-"`
	Language           string         `json:"language"`
	Host               string         `json:"host"`
	DaemonHost         string         `json:"daemon_host"`
	DaemonPort         int            `json:"daemon_port"`
	SecretaryName      string         `json:"secretary_name"`
	SecretaryAgent     string         `json:"secretary_agent"`
	TmuxSession        string         `json:"tmux_session"`
	TmuxSocket         string         `json:"tmux_socket"`
	QueueMaxNumber     *int           `json:"queue_max_number"`
	AgyWorkerEvents    *bool          `json:"agy_worker_events"`
	UmbClaudeUDS       bool           `json:"umb_claude_uds"`
	UmbBlobOffload     *int           `json:"umb_blob_offload_bytes"`
	WatchCoalesceMs    int            `json:"watch_coalesce_ms"`
	AgyCtxWarnTokens   *int           `json:"agy_ctx_warn_tokens"`
	ReportSlimMaxChars *int           `json:"report_slim_max_chars"`
	ReportSlimMaxLines *int           `json:"report_slim_max_lines"`
	BriefingNotesMax   *int           `json:"briefing_notes_max"`
}

// DefaultHome returns $CURIA_HOME if set, else ~/.curia.
func DefaultHome() string {
	if h := strings.TrimSpace(os.Getenv("CURIA_HOME")); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".curia"
	}
	return filepath.Join(home, ".curia")
}

// Load reads config.json from home, merging sensible defaults without mutating disk.
func Load(home string) *Config {
	if home == "" {
		home = DefaultHome()
	}
	cfg := &Config{
		Home:           home,
		Raw:            map[string]any{},
		Host:           "tmux",
		DaemonHost:     "127.0.0.1",
		DaemonPort:     17830,
		SecretaryName:  "secretary",
		SecretaryAgent: "claude",
		TmuxSession:    "curia",
	}
	data, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		return cfg
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err == nil && raw != nil {
		cfg.Raw = raw
	}
	_ = json.Unmarshal(data, cfg)
	if cfg.SecretaryName == "" {
		cfg.SecretaryName = "secretary"
	}
	if cfg.SecretaryAgent == "" {
		cfg.SecretaryAgent = "claude"
	}
	if cfg.DaemonHost == "" {
		cfg.DaemonHost = "127.0.0.1"
	}
	if cfg.DaemonPort == 0 {
		cfg.DaemonPort = 17830
	}
	if cfg.TmuxSession == "" {
		cfg.TmuxSession = "curia"
	}
	return cfg
}

// Lang returns "en" or "zh" matching bin/curia lang().
func (c *Config) Lang() string {
	want := strings.ToLower(strings.TrimSpace(c.Language))
	if want == "" {
		// Fall back to Claude Code settings.json when config omits language.
		claudeDir := os.Getenv("CLAUDE_CONFIG_DIR")
		if claudeDir == "" {
			if home, err := os.UserHomeDir(); err == nil {
				claudeDir = filepath.Join(home, ".claude")
			}
		}
		if claudeDir != "" {
			if b, err := os.ReadFile(filepath.Join(claudeDir, "settings.json")); err == nil {
				var m map[string]any
				if json.Unmarshal(b, &m) == nil {
					if v, ok := m["language"].(string); ok {
						want = strings.ToLower(strings.TrimSpace(v))
					}
				}
			}
		}
	}
	if strings.HasPrefix(want, "en") {
		return "en"
	}
	return "zh"
}

// IsZh returns true when UI/CLI output should be Chinese.
func (c *Config) IsZh() bool {
	return c.Lang() != "en"
}

// Tr picks zh or en based on configured language.
func (c *Config) Tr(zh, en string) string {
	if c.Lang() == "en" {
		return en
	}
	return zh
}

// EffectiveQueueMaxNumber returns queue_max_number (default 999; <=0 means unbounded).
func (c *Config) EffectiveQueueMaxNumber() int {
	if c.QueueMaxNumber == nil {
		return 999
	}
	if *c.QueueMaxNumber <= 0 {
		return 0
	}
	return *c.QueueMaxNumber
}

// AgyWorkerEventsEnabled returns true unless explicitly disabled in config.json.
func (c *Config) AgyWorkerEventsEnabled() bool {
	if c.AgyWorkerEvents == nil {
		return true
	}
	return *c.AgyWorkerEvents
}

func envIntOverride(keys ...string) (int, bool) {
	for _, k := range keys {
		if raw, ok := os.LookupEnv(k); ok {
			if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
				return v, true
			}
		}
	}
	return 0, false
}

// EffectiveReportSlimMaxChars returns the rune threshold above which worker reports are
// offloaded to disk and delivered as a compact structured card (<=0 disables char threshold).
func (c *Config) EffectiveReportSlimMaxChars() int {
	if v, ok := envIntOverride("CURIA_REPORT_SLIM_MAX_CHARS", "CURIA_REPORT_SLIM_CHARS"); ok {
		if v <= 0 {
			return 0
		}
		return v
	}
	if c != nil && c.ReportSlimMaxChars != nil {
		if *c.ReportSlimMaxChars <= 0 {
			return 0
		}
		return *c.ReportSlimMaxChars
	}
	return DefaultReportSlimMaxChars
}

// EffectiveReportSlimMaxLines returns the line threshold above which worker reports are
// offloaded to disk and delivered as a compact structured card (<=0 disables line threshold).
func (c *Config) EffectiveReportSlimMaxLines() int {
	if v, ok := envIntOverride("CURIA_REPORT_SLIM_MAX_LINES", "CURIA_REPORT_SLIM_LINES"); ok {
		if v <= 0 {
			return 0
		}
		return v
	}
	if c != nil && c.ReportSlimMaxLines != nil {
		if *c.ReportSlimMaxLines <= 0 {
			return 0
		}
		return *c.ReportSlimMaxLines
	}
	return DefaultReportSlimMaxLines
}

// EffectiveBriefingNotesMax returns the max rune budget for secretary-notes.md in startup briefings.
func (c *Config) EffectiveBriefingNotesMax() int {
	if v, ok := envIntOverride("CURIA_BRIEFING_NOTES_MAX"); ok && v > 0 {
		return v
	}
	if c != nil && c.BriefingNotesMax != nil && *c.BriefingNotesMax > 0 {
		return *c.BriefingNotesMax
	}
	return DefaultBriefingNotesMax
}

// ControlSocketPath returns the UDS Control Server socket path (<home>/daemon.sock),
// falling back to /tmp/curia-ctl-<uid>-<sha256(real_home)[:16]>.sock if >= 100 bytes.
func ControlSocketPath(home string) string {
	if home == "" {
		home = DefaultHome()
	}
	// Check if daemon.json recorded an explicit control_sock.
	if b, err := os.ReadFile(filepath.Join(home, "daemon.json")); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if cs, ok := m["control_sock"].(string); ok && strings.TrimSpace(cs) != "" {
				return strings.TrimSpace(cs)
			}
		}
	}
	return ResolveControlSocketPath(home)
}

// ResolveControlSocketPath computes the deterministic UDS path for home without reading daemon.json.
func ResolveControlSocketPath(home string) string {
	if home == "" {
		home = DefaultHome()
	}
	abs, err := filepath.Abs(home)
	if err == nil {
		if realHome, err2 := filepath.EvalSymlinks(abs); err2 == nil {
			abs = realHome
		}
	} else {
		abs = home
	}
	candidate := filepath.Join(abs, "daemon.sock")
	if len(candidate) < 100 {
		return candidate
	}
	sum := sha256.Sum256([]byte(abs))
	short := hex.EncodeToString(sum[:])[:16]
	return filepath.Join(os.TempDir(), fmt.Sprintf("curia-ctl-%d-%s.sock", os.Getuid(), short))
}
