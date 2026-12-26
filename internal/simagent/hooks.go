package simagent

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

// HookResult captures the outcome of a single executed hook command.
type HookResult struct {
	Event    string `json:"event"`
	Command  string `json:"command"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	At       string `json:"at"`
}

// HookEntry describes one hook command with an optional matcher regex.
type HookEntry struct {
	Matcher string
	Command string
}

// HookRunner loads Claude `--settings`, Agy `hooks.json`, and scenario hook definitions
// and executes them via `sh -c` with structured JSON payloads on stdin.
type HookRunner struct {
	Engine       string
	SessionID    string
	WorkerName   string
	StateDir     string
	WorkDir      string
	ClaudeDir    string
	AgyDir       string
	CodexDir     string
	CuriaBin     string
	HookLogFile  string
	ExtraEnv     map[string]string
	entries      map[string][]HookEntry
	invocationNo int
}

// NewHookRunner initializes a HookRunner and loads any configured settings / hooks.json / script hooks.
func NewHookRunner(cfg Config, script *ScenarioScript) *HookRunner {
	hr := &HookRunner{
		Engine:      cfg.Engine,
		SessionID:   cfg.SessionID,
		WorkerName:  cfg.WorkerName,
		StateDir:    cfg.StateDir,
		WorkDir:     cfg.WorkDir,
		ClaudeDir:   cfg.ClaudeDir,
		AgyDir:      cfg.AgyDir,
		CodexDir:    cfg.CodexDir,
		CuriaBin:    cfg.CuriaBin,
		HookLogFile: cfg.HookLogFile,
		entries:     make(map[string][]HookEntry),
	}
	if script != nil {
		hr.ExtraEnv = script.Env
		for ev, cmds := range script.Hooks {
			for _, cmd := range cmds {
				hr.Add(ev, "", cmd)
			}
		}
	}
	if cfg.SettingsFile != "" {
		hr.LoadClaudeSettings(cfg.SettingsFile)
	}
	if cfg.Engine == "agy" {
		if cfg.AgyHooksFile != "" {
			hr.LoadAgyHooksFile(cfg.AgyHooksFile)
		} else {
			// Check standard Agy hooks.json locations
			candidates := []string{}
			if cfg.AgyConfigDir != "" {
				candidates = append(candidates, filepath.Join(cfg.AgyConfigDir, "hooks.json"))
			}
			if envCfg := strings.TrimSpace(os.Getenv("AGY_CONFIG_DIR")); envCfg != "" {
				candidates = append(candidates, filepath.Join(envCfg, "hooks.json"))
			}
			if cfg.AgyDir != "" {
				candidates = append(candidates,
					filepath.Join(cfg.AgyDir, "hooks.json"),
					filepath.Join(filepath.Dir(cfg.AgyDir), "config", "hooks.json"),
				)
			}
			for _, p := range candidates {
				if st, err := os.Stat(p); err == nil && !st.IsDir() {
					hr.LoadAgyHooksFile(p)
					break
				}
			}
		}
	}
	if cfg.Engine == "codex" && cfg.CodexDir != "" {
		p := filepath.Join(cfg.CodexDir, "hooks.json")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			hr.LoadClaudeSettings(p)
		}
	}
	if cfg.Engine == "cursor" {
		if homeDir, err := os.UserHomeDir(); err == nil && homeDir != "" {
			p := filepath.Join(homeDir, ".cursor", "hooks.json")
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				hr.LoadClaudeSettings(p)
			}
		}
	}
	return hr
}

// Add registers a hook command for event (case-preserved + normalized alias).
func (hr *HookRunner) Add(event, matcher, command string) {
	ev := strings.TrimSpace(event)
	cmd := strings.TrimSpace(command)
	if ev == "" || cmd == "" {
		return
	}
	hr.entries[ev] = append(hr.entries[ev], HookEntry{Matcher: matcher, Command: cmd})
}

// LoadClaudeSettings parses a Claude Code `--settings` JSON file or inline JSON string.
func (hr *HookRunner) LoadClaudeSettings(pathOrJSON string) {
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
	hr.parseHookMap(hooksObj)
}

// LoadAgyHooksFile parses Antigravity CLI `hooks.json` (both top-level `hooks`,
// top-level event keys, and named groups such as `curia-worker` / `curia-secretary`).
func (hr *HookRunner) LoadAgyHooksFile(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return
	}
	if hooksObj, ok := doc["hooks"].(map[string]any); ok {
		hr.parseHookMap(hooksObj)
		return
	}
	// Support named groups or flat event maps
	for k, v := range doc {
		switch tv := v.(type) {
		case []any:
			hr.parseEventEntries(k, tv)
		case map[string]any:
			if subHooks, ok := tv["hooks"].(map[string]any); ok {
				hr.parseHookMap(subHooks)
			} else {
				hr.parseHookMap(tv)
			}
		}
	}
}

func (hr *HookRunner) parseHookMap(m map[string]any) {
	for event, rawList := range m {
		if list, ok := rawList.([]any); ok {
			hr.parseEventEntries(event, list)
		}
	}
}

func (hr *HookRunner) parseEventEntries(event string, list []any) {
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

// HasEvent reports whether any hook command is registered for event.
func (hr *HookRunner) HasEvent(event string) bool {
	return len(hr.entries[event]) > 0
}

// Fire executes all matching hook commands registered for event and returns their results.
func (hr *HookRunner) Fire(ctx context.Context, event string, payload map[string]any) []HookResult {
	entries := hr.entries[event]
	if len(entries) == 0 {
		return nil
	}
	if payload == nil {
		payload = map[string]any{}
	}
	// Enrich payload with canonical session/conversation IDs if omitted.
	merged := make(map[string]any, len(payload)+6)
	for k, v := range payload {
		merged[k] = v
	}
	if _, ok := merged["session_id"]; !ok && hr.SessionID != "" {
		merged["session_id"] = hr.SessionID
	}
	if hr.Engine == "agy" {
		if _, ok := merged["conversationId"]; !ok && hr.SessionID != "" {
			merged["conversationId"] = hr.SessionID
		}
		if _, ok := merged["rootConversationId"]; !ok && hr.SessionID != "" {
			merged["rootConversationId"] = hr.SessionID
		}
		if event == "PreInvocation" || event == "agent-prompt" {
			if _, ok := merged["invocationNum"]; !ok {
				merged["invocationNum"] = hr.invocationNo
				hr.invocationNo++
			}
		}
	}
	if hr.Engine == "cursor" {
		if _, ok := merged["conversation_id"]; !ok && hr.SessionID != "" {
			merged["conversation_id"] = hr.SessionID
		}
	}
	if _, ok := merged["cwd"]; !ok && hr.WorkDir != "" {
		merged["cwd"] = hr.WorkDir
	}
	if _, ok := merged["hook_event_name"]; !ok {
		merged["hook_event_name"] = event
	}

	toolName, _ := merged["tool_name"].(string)
	stdinBytes, _ := json.Marshal(merged)

	envOverrides := map[string]string{}
	for k, v := range hr.ExtraEnv {
		envOverrides[k] = v
	}
	if hr.StateDir != "" {
		envOverrides["CURIA_HOME"] = hr.StateDir
	}
	if hr.WorkerName != "" {
		envOverrides["CURIA_WORKER"] = hr.WorkerName
	}
	if hr.ClaudeDir != "" {
		envOverrides["CLAUDE_CONFIG_DIR"] = hr.ClaudeDir
	}
	if hr.AgyDir != "" {
		envOverrides["AGY_DATA_DIR"] = hr.AgyDir
	}
	if hr.CodexDir != "" {
		envOverrides["CODEX_HOME"] = hr.CodexDir
	}
	for _, keep := range []string{"CURIA_SECRETARY", "CURIA_SECRETARY_AGENT", "ANTIGRAVITY_ROOT_CONVERSATION_ID"} {
		if v := strings.TrimSpace(os.Getenv(keep)); v != "" {
			envOverrides[keep] = v
		}
	}
	if hr.Engine == "agy" && hr.SessionID != "" {
		envOverrides["ANTIGRAVITY_CONVERSATION_ID"] = hr.SessionID
	}
	if hr.Engine == "cursor" && hr.SessionID != "" {
		envOverrides["CURSOR_CONVERSATION_ID"] = hr.SessionID
	}
	if hr.CuriaBin != "" {
		curDir := filepath.Dir(hr.CuriaBin)
		curPath := os.Getenv("PATH")
		if !strings.HasPrefix(curPath, curDir+":") {
			envOverrides["PATH"] = curDir + ":" + curPath
		}
	}

	env := SanitizeEnv(os.Environ(), envOverrides)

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
			Command:  entry.Command,
			ExitCode: exitCode,
			Stdout:   strings.TrimSpace(outBuf.String()),
			Stderr:   strings.TrimSpace(errBuf.String()),
			At:       utcNowISO(),
		}
		results = append(results, res)
		hr.appendAuditLog(res)
	}
	return results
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
