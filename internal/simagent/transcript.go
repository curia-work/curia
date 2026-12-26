package simagent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// UsageCounts holds token accounting written into Claude/Agy/Codex transcripts.
type UsageCounts struct {
	InputTokens         int
	OutputTokens        int
	CacheReadTokens     int
	CacheCreationTokens int
}

// TranscriptWriter writes real-time incremental JSONL transcripts compatible with
// internal/transcript.Streamer and internal/usage.Collector.
type TranscriptWriter struct {
	Engine    string
	SessionID string
	WorkDir   string
	Model     string
	Path      string
	FullPath  string

	stepIndex int
	msgSeq    int
	toolSeq   int

	// Cumulative counters for Codex token_count events.
	cumInput  int
	cumCached int
	cumOutput int
}

// NewTranscriptWriter creates an engine-specific transcript writer.
func NewTranscriptWriter(engine, sessionID, workDir, claudeDir, agyDir, codexDir, slug, model string) *TranscriptWriter {
	if model == "" {
		model = DefaultModels[engine]
		if model == "" {
			model = "sim-model"
		}
	}
	tw := &TranscriptWriter{
		Engine:    engine,
		SessionID: sessionID,
		WorkDir:   workDir,
		Model:     model,
	}

	switch engine {
	case "claude":
		projSlug := slug
		if projSlug == "" {
			projSlug = SlugifyPath(workDir)
		}
		tw.Path = filepath.Join(claudeDir, "projects", projSlug, sessionID+".jsonl")
	case "agy":
		logsDir := filepath.Join(agyDir, "brain", sessionID, ".system_generated", "logs")
		tw.Path = filepath.Join(logsDir, "transcript.jsonl")
		tw.FullPath = filepath.Join(logsDir, "transcript_full.jsonl")
		convDB := filepath.Join(agyDir, "conversations", sessionID+".db")
		if _, err := os.Stat(convDB); os.IsNotExist(err) {
			_ = os.MkdirAll(filepath.Dir(convDB), 0o755)
			_ = os.WriteFile(convDB, []byte("sim-agy-conv\n"), 0o644)
		}
	case "codex":
		now := time.Now().UTC()
		tsTag := now.Format("20060102T150405Z")
		tw.Path = filepath.Join(
			codexDir,
			"sessions",
			fmt.Sprintf("%04d", now.Year()),
			fmt.Sprintf("%02d", int(now.Month())),
			fmt.Sprintf("%02d", now.Day()),
			fmt.Sprintf("rollout-%s-%s.jsonl", tsTag, sessionID),
		)
		_ = tw.appendJSONL(tw.Path, map[string]any{
			"timestamp": utcNowISO(),
			"type":      "session_meta",
			"payload": map[string]any{
				"id":    sessionID,
				"cwd":   workDir,
				"model": model,
			},
		})
	case "cursor":
		// Cursor has no open JSONL transcript; relies on capture-pane fallback.
		tw.Path = ""
		if homeDir, err := os.UserHomeDir(); err == nil && homeDir != "" && sessionID != "" {
			_ = os.MkdirAll(filepath.Join(homeDir, ".cursor", "chats", "sim", sessionID), 0o755)
		}
	}
	return tw
}

func (tw *TranscriptWriter) appendJSONL(path string, entry map[string]any) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}

// NextToolID allocates a monotonically increasing engine-appropriate tool call ID.
func (tw *TranscriptWriter) NextToolID() string {
	tw.toolSeq++
	prefix := "tc"
	switch tw.Engine {
	case "claude":
		prefix = "tu"
	case "agy":
		prefix = "agy-tc"
	case "codex":
		prefix = "call"
	}
	return fmt.Sprintf("%s_%d", prefix, tw.toolSeq)
}

// WriteUserMessage appends a user turn entry.
func (tw *TranscriptWriter) WriteUserMessage(text string) {
	if tw.Path == "" {
		return
	}
	ts := utcNowISO()
	switch tw.Engine {
	case "claude":
		tw.msgSeq++
		_ = tw.appendJSONL(tw.Path, map[string]any{
			"type":      "user",
			"uuid":      fmt.Sprintf("u-%d-%s", tw.msgSeq, randHex(3)),
			"timestamp": ts,
			"message": map[string]any{
				"role":    "user",
				"content": text,
			},
		})
	case "agy":
		idx := tw.stepIndex
		tw.stepIndex++
		entry := map[string]any{
			"step_index": idx,
			"type":       "USER_INPUT",
			"created_at": ts,
			"content":    fmt.Sprintf("<USER_REQUEST>\n%s\n</USER_REQUEST>", text),
		}
		_ = tw.appendJSONL(tw.Path, entry)
		if tw.FullPath != "" {
			_ = tw.appendJSONL(tw.FullPath, entry)
		}
	case "codex":
		_ = tw.appendJSONL(tw.Path, map[string]any{
			"timestamp": ts,
			"type":      "response_item",
			"payload": map[string]any{
				"type":    "message",
				"role":    "user",
				"content": []map[string]any{{"type": "input_text", "text": text}},
			},
		})
	}
}

// WriteToolUse appends an assistant tool invocation and returns the tool ID.
func (tw *TranscriptWriter) WriteToolUse(toolName string, toolInput map[string]any, toolID, thinking string, steps []map[string]string) string {
	tid := toolID
	if tid == "" {
		tid = tw.NextToolID()
	}
	if tw.Path == "" {
		return tid
	}
	if toolInput == nil {
		toolInput = map[string]any{}
	}
	ts := utcNowISO()
	switch tw.Engine {
	case "claude":
		tw.msgSeq++
		var content []map[string]any
		if thinking != "" {
			content = append(content, map[string]any{"type": "thinking", "thinking": thinking})
		}
		content = append(content, map[string]any{
			"type":  "tool_use",
			"id":    tid,
			"name":  toolName,
			"input": toolInput,
		})
		_ = tw.appendJSONL(tw.Path, map[string]any{
			"type":      "assistant",
			"uuid":      fmt.Sprintf("a-%d-%s", tw.msgSeq, randHex(3)),
			"timestamp": ts,
			"message": map[string]any{
				"id":      fmt.Sprintf("msg_%d", tw.msgSeq),
				"model":   tw.Model,
				"content": content,
			},
		})
	case "agy":
		idx := tw.stepIndex
		tw.stepIndex++
		var toolCalls []map[string]any
		var stepsTID string
		if len(steps) > 0 {
			stepsTID = fmt.Sprintf("agy-steps-%d", idx)
			sb, _ := json.Marshal(steps)
			toolCalls = append(toolCalls, map[string]any{
				"id":   stepsTID,
				"name": "update_steps",
				"args": map[string]any{"steps": string(sb)},
			})
		}
		// Match agy's JSON-stringified arg convention for faithful parsing.
		wrappedArgs := make(map[string]any, len(toolInput))
		for k, v := range toolInput {
			switch v.(type) {
			case string, []any, []string, map[string]any, map[string]string:
				if vb, err := json.Marshal(v); err == nil {
					wrappedArgs[k] = string(vb)
				} else {
					wrappedArgs[k] = v
				}
			default:
				wrappedArgs[k] = v
			}
		}
		toolCalls = append(toolCalls, map[string]any{
			"id":   tid,
			"name": toolName,
			"args": wrappedArgs,
		})
		th := thinking
		if th == "" {
			th = "Running " + toolName
		}
		entry := map[string]any{
			"step_index": idx,
			"type":       "PLANNER_RESPONSE",
			"created_at": ts,
			"model":      tw.Model,
			"thinking":   th,
			"status":     "RUNNING",
			"tool_calls": toolCalls,
		}
		_ = tw.appendJSONL(tw.Path, entry)
		if tw.FullPath != "" {
			_ = tw.appendJSONL(tw.FullPath, entry)
		}
		if stepsTID != "" {
			tw.WriteToolResult(stepsTID, "Steps updated", false)
		}
	case "codex":
		ab, _ := json.Marshal(toolInput)
		_ = tw.appendJSONL(tw.Path, map[string]any{
			"timestamp": ts,
			"type":      "response_item",
			"payload": map[string]any{
				"type":      "function_call",
				"call_id":   tid,
				"name":      toolName,
				"arguments": string(ab),
			},
		})
	}
	return tid
}

// WriteToolResult appends a tool execution result matching toolID.
func (tw *TranscriptWriter) WriteToolResult(toolID, output string, isError bool) {
	if tw.Path == "" {
		return
	}
	ts := utcNowISO()
	switch tw.Engine {
	case "claude":
		tw.msgSeq++
		_ = tw.appendJSONL(tw.Path, map[string]any{
			"type":      "user",
			"uuid":      fmt.Sprintf("u-tr-%d-%s", tw.msgSeq, randHex(3)),
			"timestamp": ts,
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{
						"type":        "tool_result",
						"tool_use_id": toolID,
						"content":     output,
						"is_error":    isError,
					},
				},
			},
		})
	case "agy":
		idx := tw.stepIndex
		tw.stepIndex++
		status := "DONE"
		exitCode := 0
		if isError {
			status = "ERROR"
			exitCode = 1
		}
		entry := map[string]any{
			"step_index":   idx,
			"type":         "GENERIC",
			"tool_call_id": toolID,
			"status":       status,
			"exit_code":    exitCode,
			"created_at":   ts,
			"content":      output,
		}
		_ = tw.appendJSONL(tw.Path, entry)
		if tw.FullPath != "" {
			_ = tw.appendJSONL(tw.FullPath, entry)
		}
	case "codex":
		_ = tw.appendJSONL(tw.Path, map[string]any{
			"timestamp": ts,
			"type":      "response_item",
			"payload": map[string]any{
				"type":     "function_call_output",
				"call_id":  toolID,
				"output":   output,
				"is_error": isError,
			},
		})
	}
}

// WriteAssistantMarkdown appends an assistant Markdown response with optional thinking,
// token usage, and Agy compact truncation + transcript_full hydration.
func (tw *TranscriptWriter) WriteAssistantMarkdown(markdown, thinking string, truncateCompact bool, usage *UsageCounts) {
	if tw.Path == "" {
		return
	}
	ts := utcNowISO()
	u := UsageCounts{
		InputTokens:         1200,
		OutputTokens:        320,
		CacheReadTokens:     4800,
		CacheCreationTokens: 200,
	}
	if usage != nil && (usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.CacheReadTokens > 0 || usage.CacheCreationTokens > 0) {
		u = *usage
	}

	switch tw.Engine {
	case "claude":
		tw.msgSeq++
		var content []map[string]any
		if thinking != "" {
			content = append(content, map[string]any{"type": "thinking", "thinking": thinking})
		}
		content = append(content, map[string]any{"type": "text", "text": markdown})
		_ = tw.appendJSONL(tw.Path, map[string]any{
			"type":      "assistant",
			"uuid":      fmt.Sprintf("a-%d-%s", tw.msgSeq, randHex(3)),
			"timestamp": ts,
			"message": map[string]any{
				"id":      fmt.Sprintf("msg_%d", tw.msgSeq),
				"model":   tw.Model,
				"content": content,
				"usage": map[string]any{
					"input_tokens":                u.InputTokens,
					"output_tokens":               u.OutputTokens,
					"cache_read_input_tokens":     u.CacheReadTokens,
					"cache_creation_input_tokens": u.CacheCreationTokens,
				},
			},
		})
	case "agy":
		idx := tw.stepIndex
		tw.stepIndex++
		fullEntry := map[string]any{
			"step_index":            idx,
			"type":                  "PLANNER_RESPONSE",
			"created_at":            ts,
			"model":                 tw.Model,
			"thinking":              thinking,
			"status":                "DONE",
			"content":               markdown,
			"input_tokens":          u.InputTokens,
			"output_tokens":         u.OutputTokens,
			"cache_read_tokens":     u.CacheReadTokens,
			"cache_creation_tokens": u.CacheCreationTokens,
		}
		if tw.FullPath != "" {
			_ = tw.appendJSONL(tw.FullPath, fullEntry)
		}
		runes := []rune(markdown)
		if truncateCompact && len(runes) > 120 {
			preview := strings.TrimRight(string(runes[:80]), " \t\n\r") + "… [truncated]"
			compactEntry := map[string]any{
				"step_index":            idx,
				"type":                  "PLANNER_RESPONSE",
				"created_at":            ts,
				"model":                 tw.Model,
				"thinking":              thinking,
				"status":                "DONE",
				"content":               preview,
				"truncated_fields":      []string{"content"},
				"input_tokens":          u.InputTokens,
				"output_tokens":         u.OutputTokens,
				"cache_read_tokens":     u.CacheReadTokens,
				"cache_creation_tokens": u.CacheCreationTokens,
			}
			_ = tw.appendJSONL(tw.Path, compactEntry)
		} else {
			_ = tw.appendJSONL(tw.Path, fullEntry)
		}
	case "codex":
		_ = tw.appendJSONL(tw.Path, map[string]any{
			"timestamp": ts,
			"type":      "response_item",
			"payload": map[string]any{
				"type":    "message",
				"role":    "assistant",
				"content": []map[string]any{{"type": "output_text", "text": markdown}},
			},
		})
		// Also emit Codex token_count event_msg for usage & context tracking parity.
		tw.cumInput += u.InputTokens + u.CacheReadTokens
		tw.cumCached += u.CacheReadTokens
		tw.cumOutput += u.OutputTokens
		_ = tw.appendJSONL(tw.Path, map[string]any{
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
						"input_tokens":        u.InputTokens + u.CacheReadTokens,
						"cached_input_tokens": u.CacheReadTokens,
						"output_tokens":       u.OutputTokens,
					},
				},
			},
		})
	}
}
