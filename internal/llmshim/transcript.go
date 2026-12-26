package llmshim

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// TranscriptWriter writes real-time JSONL transcripts in canonical Claude Code
// (`$CLAUDE_CONFIG_DIR/projects/<slug>/<sessionID>.jsonl`) or Codex
// (`$CODEX_HOME/sessions/YYYY/MM/DD/rollout-<ts>-<sessionID>.jsonl`) format,
// directly consumable by internal/transcript.Streamer and internal/usage.Collector.
type TranscriptWriter struct {
	Engine    string
	SessionID string
	WorkDir   string
	Model     string
	Path      string
	APIKey    string

	msgSeq    int
	cumInput  int
	cumCached int
	cumOutput int
}

// NewTranscriptWriter creates a TranscriptWriter for the configured engine.
func NewTranscriptWriter(cfg Config) *TranscriptWriter {
	tw := &TranscriptWriter{
		Engine:    cfg.Engine,
		SessionID: cfg.SessionID,
		WorkDir:   cfg.WorkDir,
		Model:     cfg.Model,
		APIKey:    cfg.APIKey,
	}

	switch cfg.Engine {
	case "claude":
		slug := SlugifyPath(cfg.WorkDir)
		tw.Path = filepath.Join(cfg.ClaudeDir, "projects", slug, cfg.SessionID+".jsonl")
	case "codex":
		now := time.Now().UTC()
		tsTag := now.Format("20060102T150405Z")
		tw.Path = filepath.Join(
			cfg.CodexDir,
			"sessions",
			fmt.Sprintf("%04d", now.Year()),
			fmt.Sprintf("%02d", int(now.Month())),
			fmt.Sprintf("%02d", now.Day()),
			fmt.Sprintf("rollout-%s-%s.jsonl", tsTag, cfg.SessionID),
		)
		_ = tw.appendJSONL(map[string]any{
			"timestamp": utcNowISO(),
			"type":      "session_meta",
			"payload": map[string]any{
				"id":    cfg.SessionID,
				"cwd":   cfg.WorkDir,
				"model": cfg.Model,
			},
		})
	}
	return tw
}

func (tw *TranscriptWriter) appendJSONL(entry map[string]any) error {
	if tw.Path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(tw.Path), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	redacted := RedactSecrets(string(b), tw.APIKey)
	f, err := os.OpenFile(tw.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(redacted + "\n")
	return err
}

// WriteUserMessage appends a user turn entry.
func (tw *TranscriptWriter) WriteUserMessage(text string) {
	if tw.Path == "" {
		return
	}
	ts := utcNowISO()
	clean := RedactSecrets(text, tw.APIKey)
	switch tw.Engine {
	case "claude":
		tw.msgSeq++
		_ = tw.appendJSONL(map[string]any{
			"type":      "user",
			"uuid":      fmt.Sprintf("u-%d-%s", tw.msgSeq, randHex(3)),
			"timestamp": ts,
			"message": map[string]any{
				"role":    "user",
				"content": clean,
			},
		})
	case "codex":
		_ = tw.appendJSONL(map[string]any{
			"timestamp": ts,
			"type":      "response_item",
			"payload": map[string]any{
				"type":    "message",
				"role":    "user",
				"content": []map[string]any{{"type": "input_text", "text": clean}},
			},
		})
	}
}

// WriteToolUse appends an assistant tool invocation.
func (tw *TranscriptWriter) WriteToolUse(tc ToolCall, thinking string) {
	if tw.Path == "" {
		return
	}
	ts := utcNowISO()
	var inputObj map[string]any
	if err := json.Unmarshal([]byte(tc.Arguments), &inputObj); err != nil || inputObj == nil {
		inputObj = map[string]any{"raw": tc.Arguments}
	}
	switch tw.Engine {
	case "claude":
		tw.msgSeq++
		var content []map[string]any
		if thinking != "" {
			content = append(content, map[string]any{
				"type":     "thinking",
				"thinking": RedactSecrets(thinking, tw.APIKey),
			})
		}
		content = append(content, map[string]any{
			"type":  "tool_use",
			"id":    tc.ID,
			"name":  tc.Name,
			"input": inputObj,
		})
		_ = tw.appendJSONL(map[string]any{
			"type":      "assistant",
			"uuid":      fmt.Sprintf("a-%d-%s", tw.msgSeq, randHex(3)),
			"timestamp": ts,
			"message": map[string]any{
				"id":      fmt.Sprintf("msg_%d", tw.msgSeq),
				"model":   tw.Model,
				"content": content,
			},
		})
	case "codex":
		_ = tw.appendJSONL(map[string]any{
			"timestamp": ts,
			"type":      "response_item",
			"payload": map[string]any{
				"type":      "function_call",
				"call_id":   tc.ID,
				"name":      tc.Name,
				"arguments": RedactSecrets(tc.Arguments, tw.APIKey),
			},
		})
	}
}

// WriteToolResult appends a tool execution output matching tc.ID.
func (tw *TranscriptWriter) WriteToolResult(toolID, output string, isError bool) {
	if tw.Path == "" {
		return
	}
	ts := utcNowISO()
	clean := RedactSecrets(output, tw.APIKey)
	switch tw.Engine {
	case "claude":
		tw.msgSeq++
		_ = tw.appendJSONL(map[string]any{
			"type":      "user",
			"uuid":      fmt.Sprintf("u-tr-%d-%s", tw.msgSeq, randHex(3)),
			"timestamp": ts,
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{
						"type":        "tool_result",
						"tool_use_id": toolID,
						"content":     clean,
						"is_error":    isError,
					},
				},
			},
		})
	case "codex":
		_ = tw.appendJSONL(map[string]any{
			"timestamp": ts,
			"type":      "response_item",
			"payload": map[string]any{
				"type":     "function_call_output",
				"call_id":  toolID,
				"output":   clean,
				"is_error": isError,
			},
		})
	}
}

// WriteAssistantResponse appends the assistant Markdown response and token usage metrics.
func (tw *TranscriptWriter) WriteAssistantResponse(markdown, thinking string, usage TokenUsage) {
	if tw.Path == "" {
		return
	}
	ts := utcNowISO()
	cleanMD := RedactSecrets(markdown, tw.APIKey)
	cleanThink := RedactSecrets(thinking, tw.APIKey)

	switch tw.Engine {
	case "claude":
		tw.msgSeq++
		var content []map[string]any
		if cleanThink != "" {
			content = append(content, map[string]any{"type": "thinking", "thinking": cleanThink})
		}
		content = append(content, map[string]any{"type": "text", "text": cleanMD})
		_ = tw.appendJSONL(map[string]any{
			"type":      "assistant",
			"uuid":      fmt.Sprintf("a-%d-%s", tw.msgSeq, randHex(3)),
			"timestamp": ts,
			"message": map[string]any{
				"id":      fmt.Sprintf("msg_%d", tw.msgSeq),
				"model":   tw.Model,
				"content": content,
				"usage": map[string]any{
					"input_tokens":                usage.InputTokens,
					"output_tokens":               usage.OutputTokens,
					"cache_read_input_tokens":     usage.CacheReadTokens,
					"cache_creation_input_tokens": usage.CacheCreationTokens,
				},
			},
		})
	case "codex":
		_ = tw.appendJSONL(map[string]any{
			"timestamp": ts,
			"type":      "response_item",
			"payload": map[string]any{
				"type":    "message",
				"role":    "assistant",
				"content": []map[string]any{{"type": "output_text", "text": cleanMD}},
			},
		})
		tw.cumInput += usage.InputTokens
		tw.cumCached += usage.CacheReadTokens
		tw.cumOutput += usage.OutputTokens
		_ = tw.appendJSONL(map[string]any{
			"timestamp": ts,
			"type":      "event_msg",
			"payload": map[string]any{
				"type": "token_count",
				"info": map[string]any{
					"total_token_usage": map[string]any{
						"input_tokens":        tw.cumInput,
						"cached_input_tokens": tw.cumCached,
						"output_tokens":       tw.cumOutput,
					},
					"last_token_usage": map[string]any{
						"input_tokens":        usage.InputTokens,
						"cached_input_tokens": usage.CacheReadTokens,
						"output_tokens":       usage.OutputTokens,
					},
				},
			},
		})
	}
}
