package simagent

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	scrubEnvPrefixes = []string{
		"ANTIGRAVITY_",
		"CURIA_",
		"CLAUDE_CODE_",
		"CLAUDE_CONFIG_",
		"CURSOR_",
		"OPENAI_API_",
		"ANTHROPIC_API_",
		"GEMINI_API_",
	}
	scrubExactKeys = map[string]bool{
		"TMUX":         true,
		"TMUX_PANE":    true,
		"AGY_DATA_DIR": true,
		"CODEX_HOME":   true,
	}

	envKeyRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	socketNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	slugRe       = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// ValidateEnvKey checks that k is a valid POSIX shell environment variable identifier.
func ValidateEnvKey(k string) error {
	if !envKeyRe.MatchString(k) {
		return fmt.Errorf("invalid environment variable key: %q", k)
	}
	return nil
}

// ValidateSocketName validates a tmux -L socket name (no path traversal or shell metacharacters).
func ValidateSocketName(name string) error {
	if !socketNameRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("invalid socket name %q: must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$ without '..'", name)
	}
	return nil
}

// SanitizeEnv returns a clean environment slice with inherited TMUX/TMUX_PANE and
// Curia/Agent/API variables removed while preserving TMUX_TMPDIR (unless overridden).
func SanitizeEnv(base []string, overrides map[string]string) []string {
	if base == nil {
		base = os.Environ()
	}
	cleaned := make(map[string]string, len(base)+len(overrides))
	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if scrubExactKeys[k] {
			continue
		}
		skip := false
		for _, pref := range scrubEnvPrefixes {
			if strings.HasPrefix(k, pref) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		cleaned[k] = v
	}
	for k, v := range overrides {
		if k == "" {
			continue
		}
		cleaned[k] = v
	}
	out := make([]string, 0, len(cleaned))
	for k, v := range cleaned {
		out = append(out, k+"="+v)
	}
	return out
}

// SlugifyPath converts a workspace path into a safe Claude project directory slug.
func SlugifyPath(p string) string {
	raw := strings.TrimSpace(p)
	if raw == "" {
		return "sim-project"
	}
	slug := strings.Trim(slugRe.ReplaceAllString(raw, "-"), "-")
	if slug == "" {
		return "sim-project"
	}
	return slug
}

func utcNowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func defaultHomeSubdir(envKey string, parts ...string) string {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "."
	}
	elems := append([]string{home}, parts...)
	return filepath.Join(elems...)
}
