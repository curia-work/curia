package llmshim

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// HookResult captures the outcome of a single hook execution.
type HookResult struct {
	Event    string `json:"event"`
	Command  string `json:"command"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	At       string `json:"at"`
}

// HookEntry holds a hook command and optional matcher regex.
type HookEntry struct {
	Matcher string
	Command string
}

// HookRunner loads Claude `--settings` JSON and Codex `$CODEX_HOME/hooks.json`
// and executes matching hooks with authentic Curia JSON stdin payloads.
type HookRunner struct {
	Engine      string
	SessionID   string
	WorkerName  string
	StateDir    string
	WorkDir     string
	ClaudeDir   string
	CodexDir    string
	CuriaBin    string
	HookLogFile string
	APIKey      string
	entries     map[string][]HookEntry
}

// NewHookRunner initializes a HookRunner from Config and loads engine hook definitions.
func NewHookRunner(cfg Config) *HookRunner {
	hr := &HookRunner{
		Engine:      cfg.Engine,
		SessionID:   cfg.SessionID,
		WorkerName:  cfg.WorkerName,
		StateDir:    cfg.StateDir,
		WorkDir:     cfg.WorkDir,
		ClaudeDir:   cfg.ClaudeDir,
		CodexDir:    cfg.CodexDir,
		CuriaBin:    cfg.CuriaBin,
		HookLogFile: cfg.HookLogFile,
		APIKey:      cfg.APIKey,
		entries:     make(map[string][]HookEntry),
	}
	if cfg.SettingsFile != "" {
		hr.LoadSettingsJSON(cfg.SettingsFile)
	}
	if cfg.Engine == "codex" {
		hooksPath := cfg.CodexHooksFile
		if hooksPath == "" && cfg.CodexDir != "" {
			hooksPath = filepath.Join(cfg.CodexDir, "hooks.json")
		}
		if hooksPath != "" {
			hr.LoadSettingsJSON(hooksPath)
		}
	}
	return hr
}

// Add registers a hook command for an event.
func (hr *HookRunner) Add(event, matcher, command string) {
	ev := strings.TrimSpace(event)
	cmd := strings.TrimSpace(command)
	if ev == "" || cmd == "" {
		return
	}
	hr.entries[ev] = append(hr.entries[ev], HookEntry{Matcher: matcher, Command: cmd})
}

// LoadSettingsJSON parses a Claude `--settings` or Codex `hooks.json` file (or inline JSON).
func (hr *HookRunner) LoadSettingsJSON(pathOrJSON string) {
	raw := strings.TrimSpace(pathOrJSON)
	if raw == "" {
		return
	}
	var data []byte
	if strings.HasPrefix(raw, "{") {
		data = []byte(raw)
	} else {
		b, err := os.ReadFile(raw)
		if err != nil {
			return
		}
		data = b
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return
	}
	hooksObj, ok := doc["hooks"].(map[string]any)
	if !ok {
		return
	}
	for event, rawList := range hooksObj {
		list, ok := rawList.([]any)
		if !ok {
			continue
		}
		for _, item := range list {
			switch entry := item.(type) {
			case string:
				hr.Add(event, "", entry)
			case map[string]any:
				matcher, _ := entry["matcher"].(string)
				if cmd, ok := entry["command"].(string); ok && strings.TrimSpace(cmd) != "" {
					hr.Add(event, matcher, cmd)
				}
				if nested, ok := entry["hooks"].([]any); ok {
					for _, sub := range nested {
						if sm, ok := sub.(map[string]any); ok {
							if cmd, ok := sm["command"].(string); ok && strings.TrimSpace(cmd) != "" {
								hr.Add(event, matcher, cmd)
							}
						} else if s, ok := sub.(string); ok {
							hr.Add(event, matcher, s)
						}
					}
				}
			}
		}
	}
}

// Fire executes all matching hook commands registered for event.
func (hr *HookRunner) Fire(ctx context.Context, event string, payload map[string]any) []HookResult {
	entries := hr.entries[event]
	if len(entries) == 0 {
		return nil
	}
	merged := make(map[string]any, len(payload)+4)
	for k, v := range payload {
		merged[k] = v
	}
	if _, ok := merged["session_id"]; !ok && hr.SessionID != "" {
		merged["session_id"] = hr.SessionID
	}
	if _, ok := merged["cwd"]; !ok && hr.WorkDir != "" {
		merged["cwd"] = hr.WorkDir
	}
	if _, ok := merged["hook_event_name"]; !ok {
		merged["hook_event_name"] = event
	}

	toolName, _ := merged["tool_name"].(string)
	stdinBytes, _ := json.Marshal(merged)
	stdinBytes = []byte(RedactSecrets(string(stdinBytes), hr.APIKey))

	overrides := map[string]string{}
	if hr.StateDir != "" {
		overrides["CURIA_HOME"] = hr.StateDir
	}
	if hr.WorkerName != "" {
		overrides["CURIA_WORKER"] = hr.WorkerName
	}
	if hr.ClaudeDir != "" {
		overrides["CLAUDE_CONFIG_DIR"] = hr.ClaudeDir
	}
	if hr.CodexDir != "" {
		overrides["CODEX_HOME"] = hr.CodexDir
	}
	if hr.CuriaBin != "" {
		curDir := filepath.Dir(hr.CuriaBin)
		curPath := os.Getenv("PATH")
		if !strings.HasPrefix(curPath, curDir+":") {
			overrides["PATH"] = curDir + ":" + curPath
		}
	}
	env := SanitizeSubprocessEnv(os.Environ(), overrides)

	var results []HookResult
	for _, entry := range entries {
		if entry.Matcher != "" && entry.Matcher != "*" && toolName != "" {
			if re, err := regexp.Compile(entry.Matcher); err == nil {
				if !re.MatchString(toolName) {
					continue
				}
			}
		}
		hctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		cmd := exec.CommandContext(hctx, "sh", "-c", entry.Command)
		cmd.Dir = hr.WorkDir
		cmd.Env = env
		cmd.Stdin = bytes.NewReader(stdinBytes)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		cancel()

		exitCode := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				exitCode = ee.ExitCode()
			} else {
				exitCode = 1
			}
		}
		res := HookResult{
			Event:    event,
			Command:  RedactSecrets(entry.Command, hr.APIKey),
			ExitCode: exitCode,
			Stdout:   RedactSecrets(strings.TrimSpace(outBuf.String()), hr.APIKey),
			Stderr:   RedactSecrets(strings.TrimSpace(errBuf.String()), hr.APIKey),
			At:       utcNowISO(),
		}
		results = append(results, res)
		hr.appendAuditLog(res)
	}
	return results
}

// ExtractAdditionalContext parses SessionStart hook JSON stdout for additionalContext.
func ExtractAdditionalContext(results []HookResult) string {
	var parts []string
	for _, r := range results {
		if r.ExitCode != 0 || !strings.HasPrefix(r.Stdout, "{") {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(r.Stdout), &doc); err != nil {
			continue
		}
		if hso, ok := doc["hookSpecificOutput"].(map[string]any); ok {
			if s, ok := hso["additionalContext"].(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		if s, ok := doc["additional_context"].(string); ok && strings.TrimSpace(s) != "" {
			parts = append(parts, strings.TrimSpace(s))
		}
	}
	return strings.Join(parts, "\n\n")
}

// ExtractStopBlock checks Stop hook JSON stdout for `{"decision":"block","reason":"..."}`.
func ExtractStopBlock(results []HookResult) (blocked bool, reason string) {
	for _, r := range results {
		if !strings.HasPrefix(r.Stdout, "{") {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(r.Stdout), &doc); err != nil {
			continue
		}
		dec, _ := doc["decision"].(string)
		if strings.EqualFold(dec, "block") || strings.EqualFold(dec, "continue") {
			if rs, ok := doc["reason"].(string); ok && strings.TrimSpace(rs) != "" {
				return true, strings.TrimSpace(rs)
			}
		}
	}
	return false, ""
}

func (hr *HookRunner) appendAuditLog(res HookResult) {
	if hr.HookLogFile == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(hr.HookLogFile), 0o755)
	b, err := json.Marshal(res)
	if err != nil {
		return
	}
	f, err := os.OpenFile(hr.HookLogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}
