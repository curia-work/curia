package distill

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/usage"
)

// Options configures pure face-to-face dialog extraction.
type Options struct {
	Home           string
	AgyDir         string
	ClaudeDir      string
	Since          time.Time
	SinceLabel     string
	Now            time.Time
	IncludeDiscuss bool
	IncludeInbox   bool
}

// DialogTurn is a single denoised face-to-face turn between the user and the secretary.
type DialogTurn struct {
	Role        string    `json:"role"` // "user" | "assistant"
	Timestamp   time.Time `json:"timestamp"`
	RawTS       string    `json:"raw_ts,omitempty"`
	Text        string    `json:"text"`
	Attachments int       `json:"attachments,omitempty"`
}

// SessionDialog holds extracted pure turns for a single session (secretary, discuss, or inbox).
type SessionDialog struct {
	SessionID  string       `json:"session_id"`
	Source     string       `json:"source"` // "agy" | "claude" | "report" | "inbox"
	Kind       string       `json:"kind"`   // "secretary" | "discuss" | "inbox"
	Label      string       `json:"label,omitempty"`
	Path       string       `json:"path,omitempty"`
	StartedAt  time.Time    `json:"started_at"`
	EndedAt    time.Time    `json:"ended_at"`
	RawBytes   int64        `json:"raw_bytes"`
	CleanBytes int64        `json:"clean_bytes"`
	Turns      []DialogTurn `json:"turns"`
}

// Stats summarizes the compression and denoising metrics of an extraction run.
type Stats struct {
	Since            time.Time `json:"since"`
	Until            time.Time `json:"until"`
	SinceLabel       string    `json:"since_label,omitempty"`
	SessionsScanned  int       `json:"sessions_scanned"`
	SessionsIncluded int       `json:"sessions_included"`
	DiscussSessions  int       `json:"discuss_sessions"`
	InboxMessages    int       `json:"inbox_messages"`
	UserTurns        int       `json:"user_turns"`
	AssistantTurns   int       `json:"assistant_turns"`
	TotalTurns       int       `json:"total_turns"`
	RawBytes         int64     `json:"raw_bytes"`
	CleanBytes       int64     `json:"clean_bytes"`
	CompressionRatio float64   `json:"compression_ratio"`
	DenoisePct       float64   `json:"denoise_pct"`
}

// Result is the output of Extract.
type Result struct {
	Stats    Stats           `json:"stats"`
	Sessions []SessionDialog `json:"sessions"`
	Markdown string          `json:"markdown"`
}

// Extract discovers secretary (and optional discuss/inbox) records within opts.Since..opts.Now,
// strips all tool calls, tool outputs, thinking, system hooks, and wakeup noise, and renders
// a clean timestamped Markdown dialog stream with compression statistics.
func Extract(opts Options) (*Result, error) {
	if opts.Home == "" {
		opts.Home = config.DefaultHome()
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.Since.IsZero() {
		opts.Since = opts.Now.Add(-7 * 24 * time.Hour)
		if opts.SinceLabel == "" {
			opts.SinceLabel = DefaultSince
		}
	}
	if opts.AgyDir == "" {
		opts.AgyDir = usage.DefaultAgyDir()
	}
	if opts.ClaudeDir == "" {
		if dirs := usage.DefaultClaudeDirs(); len(dirs) > 0 {
			opts.ClaudeDir = dirs[0]
		}
	}

	candidates, err := DiscoverSessions(opts)
	if err != nil {
		return nil, err
	}

	streamer := transcript.NewStreamer(transcript.StreamerOptions{
		StateDir:  opts.Home,
		AgyDir:    opts.AgyDir,
		ClaudeDir: opts.ClaudeDir,
	})

	var sessions []SessionDialog
	var totalRawBytes int64
	seenUserNorm := make(map[string]bool)

	for _, cand := range candidates {
		var sd *SessionDialog
		switch cand.Source {
		case "agy":
			sd = extractAgySession(streamer, cand, opts.Since, opts.Now)
		case "claude":
			sd = extractClaudeSession(cand, opts.Since, opts.Now)
		case "report":
			sd = extractReportSession(streamer, cand, opts.Since, opts.Now)
		}
		if sd == nil {
			continue
		}
		totalRawBytes += sd.RawBytes
		if len(sd.Turns) == 0 {
			continue
		}
		for _, t := range sd.Turns {
			if t.Role == "user" {
				seenUserNorm[normalizeDedupKey(t.Text)] = true
			}
		}
		sessions = append(sessions, *sd)
	}

	// Lightweight offline inbox compatibility (deduplicated against extracted transcript turns).
	inboxCount := 0
	if opts.IncludeInbox {
		inboxMsgs := DiscoverOfflineInbox(opts.Home, opts.Since)
		var inboxTurns []DialogTurn
		var inboxRaw int64
		for _, im := range inboxMsgs {
			key := normalizeDedupKey(im.Text)
			if key == "" || seenUserNorm[key] {
				continue
			}
			seenUserNorm[key] = true
			inboxRaw += int64(len(im.Text))
			inboxTurns = append(inboxTurns, DialogTurn{
				Role:      "user",
				Timestamp: im.Timestamp,
				RawTS:     im.RawTS,
				Text:      im.Text,
			})
		}
		if len(inboxTurns) > 0 {
			inboxCount = len(inboxTurns)
			totalRawBytes += inboxRaw
			sessions = append(sessions, SessionDialog{
				SessionID: "offline-inbox",
				Source:    "inbox",
				Kind:      "inbox",
				Label:     "Offline Inbox",
				StartedAt: inboxTurns[0].Timestamp,
				EndedAt:   inboxTurns[len(inboxTurns)-1].Timestamp,
				RawBytes:  inboxRaw,
				Turns:     inboxTurns,
			})
		}
	}

	// Compute stats and render Markdown.
	stats := Stats{
		Since:           opts.Since,
		Until:           opts.Now,
		SinceLabel:      opts.SinceLabel,
		SessionsScanned: len(candidates),
		InboxMessages:   inboxCount,
		RawBytes:        totalRawBytes,
	}

	for i := range sessions {
		s := &sessions[i]
		if s.Kind == "discuss" {
			stats.DiscussSessions++
		} else if s.Kind == "secretary" {
			stats.SessionsIncluded++
		}
		var sClean int64
		for _, t := range s.Turns {
			sClean += int64(len(t.Text))
			if t.Role == "user" {
				stats.UserTurns++
			} else {
				stats.AssistantTurns++
			}
		}
		s.CleanBytes = sClean
		stats.TotalTurns += len(s.Turns)
	}

	// Render body first to compute exact clean-text bytes of the dialog content.
	bodyMD := renderSessionsMarkdown(sessions, opts.Now.Location())
	if stats.TotalTurns > 0 {
		stats.CleanBytes = int64(len(bodyMD))
	} else {
		stats.CleanBytes = 0
	}
	stats.CompressionRatio = CompressionRatio(stats.RawBytes, stats.CleanBytes)
	stats.DenoisePct = DenoisePct(stats.RawBytes, stats.CleanBytes)

	headerMD := renderHeaderMarkdown(stats, opts.Now.Location())
	fullMD := headerMD
	if bodyMD != "" {
		fullMD += "\n---\n\n" + bodyMD
	}

	return &Result{
		Stats:    stats,
		Sessions: sessions,
		Markdown: fullMD,
	}, nil
}

// extractAgySession reuses internal/transcript.Streamer (including transcript_full.jsonl hydration)
// and applies strict distill purification to keep only user input and surface secretary replies.
func extractAgySession(streamer *transcript.Streamer, cand SessionCandidate, since, now time.Time) *SessionDialog {
	includeSys := false
	res, err := streamer.ReadTurns("agy", cand.Path, transcript.ReadTurnsOptions{
		IncludeSystem: &includeSys,
	})
	if err != nil {
		return nil
	}

	rawBytes := measureJSONLInWindowBytes(cand.Path, "created_at", since, cand.ModTime)

	var turns []DialogTurn
	lastTS := time.Time{}

	for _, t := range res.Turns {
		if t.Role != "user" && t.Role != "assistant" {
			continue
		}
		ts, hasTS := ParseTimestamp(t.Timestamp)
		if hasTS {
			lastTS = ts
		} else if !lastTS.IsZero() {
			ts = lastTS
			hasTS = true
		} else {
			ts = cand.ModTime
		}

		// Collect ONLY markdown/code text blocks, skipping all tool_group blocks.
		// If a tool_group calls `curia silent`, discard the text segment emitted in that silent step
		// because the PostInvocation hook suppressed it from the user surface.
		var textParts []string
		var stepText []string
		flushStep := func() {
			if len(stepText) > 0 {
				textParts = append(textParts, stepText...)
				stepText = stepText[:0]
			}
		}
		for _, blk := range t.Blocks {
			if blk.Type == "tool_group" {
				stepIsSilent := false
				for _, tc := range blk.ToolCalls {
					if agyToolCallIsSilent(tc) {
						stepIsSilent = true
						break
					}
				}
				if stepIsSilent {
					stepText = stepText[:0]
				} else {
					flushStep()
				}
				continue
			}
			if blk.Type == "markdown" || blk.Type == "code" {
				if strings.TrimSpace(blk.RawMarkdown) != "" {
					stepText = append(stepText, blk.RawMarkdown)
				}
			}
		}
		flushStep()
		if len(textParts) == 0 {
			continue
		}
		// Time window check (applied per-turn so long-lived sessions only keep in-window dialog).
		if !since.IsZero() && hasTS && ts.Before(since) {
			continue
		}

		combined := strings.Join(textParts, "\n\n")
		if t.Role == "user" {
			clean, attCount, keep := PurifyUserText(combined, 0)
			if !keep {
				continue
			}
			turns = append(turns, DialogTurn{
				Role:        "user",
				Timestamp:   ts,
				RawTS:       t.Timestamp,
				Text:        clean,
				Attachments: attCount,
			})
		} else {
			clean, keep := PurifyAssistantText(combined)
			if !keep {
				continue
			}
			appendOrMergeTurn(&turns, DialogTurn{
				Role:      "assistant",
				Timestamp: ts,
				RawTS:     t.Timestamp,
				Text:      clean,
			})
		}
	}

	sd := &SessionDialog{
		SessionID: cand.SessionID,
		Source:    "agy",
		Kind:      cand.Kind,
		Label:     cand.Label,
		Path:      cand.Path,
		RawBytes:  rawBytes,
		Turns:     turns,
	}
	if len(turns) > 0 {
		sd.StartedAt = turns[0].Timestamp
		sd.EndedAt = turns[len(turns)-1].Timestamp
	} else {
		sd.StartedAt = cand.ModTime
		sd.EndedAt = cand.ModTime
	}
	return sd
}

func agyToolCallIsSilent(tc transcript.ToolCall) bool {
	name := strings.ToLower(strings.TrimSpace(tc.Name))
	if name != "run_command" && name != "bash" && name != "shell" && name != "exec_command" {
		return false
	}
	if tc.Args == nil {
		return false
	}
	for _, k := range []string{"CommandLine", "command", "cmd"} {
		if s, ok := tc.Args[k].(string); ok && IsSilentCommand(s) {
			return true
		}
	}
	return false
}

// extractClaudeSession parses a Claude Code session JSONL line-by-line (zero line-length limit),
// dropping isMeta, isCompactSummary, isSidechain, thinking, tool_use, functionCall, tool_result,
// functionResponse, and system hook wakeups while preserving real user text, attachments, and
// surface assistant replies.
func extractClaudeSession(cand SessionCandidate, since, now time.Time) *SessionDialog {
	f, err := os.Open(cand.Path)
	if err != nil {
		return nil
	}
	defer f.Close()

	type claudeTurnItem struct {
		msgID string
		turn  DialogTurn
	}

	r := bufio.NewReaderSize(f, 64*1024)
	var items []claudeTurnItem
	var rawBytes int64
	lastTS := time.Time{}
	seenTextByMsgID := make(map[string]map[string]bool)
	silentMsgIDs := make(map[string]bool)

	for {
		rawLine, err := r.ReadBytes('\n')
		if len(rawLine) == 0 && err != nil {
			break
		}
		trimmed := strings.TrimSpace(string(rawLine))
		if trimmed == "" {
			if err != nil {
				break
			}
			continue
		}

		var entry map[string]any
		if json.Unmarshal([]byte(trimmed), &entry) != nil || entry == nil {
			if err != nil {
				break
			}
			continue
		}

		tsStr := anyStr(entry["timestamp"])
		ts, hasTS := ParseTimestamp(tsStr)
		if hasTS {
			lastTS = ts
		} else if !lastTS.IsZero() {
			ts = lastTS
			hasTS = true
		} else {
			ts = cand.ModTime
		}

		inWindow := since.IsZero() || !hasTS || !ts.Before(since)
		if inWindow {
			rawBytes += int64(len(rawLine))
		}

		if err != nil && len(rawLine) == 0 {
			break
		}

		// Skip sidechain / meta / compact summary entries.
		if boolVal(entry["isSidechain"]) || boolVal(entry["isMeta"]) || boolVal(entry["isCompactSummary"]) {
			if err != nil {
				break
			}
			continue
		}

		if !inWindow {
			if err != nil {
				break
			}
			continue
		}

		etype := strings.ToLower(strings.TrimSpace(anyStr(entry["type"])))
		msg, _ := entry["message"].(map[string]any)
		var rawContent any = entry["content"]
		if msg != nil {
			if c, exists := msg["content"]; exists {
				rawContent = c
			}
		}

		switch etype {
		case "user":
			textParts, attCount, hasOnlyTools := extractClaudeUserContent(rawContent)
			if hasOnlyTools && len(textParts) == 0 && attCount == 0 {
				break
			}
			combined := strings.Join(textParts, "\n\n")
			clean, totalAtt, keep := PurifyUserText(combined, attCount)
			if !keep {
				break
			}
			items = append(items, claudeTurnItem{
				turn: DialogTurn{
					Role:        "user",
					Timestamp:   ts,
					RawTS:       tsStr,
					Text:        clean,
					Attachments: totalAtt,
				},
			})

		case "assistant":
			msgID := ""
			if msg != nil {
				msgID = strings.TrimSpace(anyStr(msg["id"]))
			}
			textParts, calledSilent := extractClaudeAssistantContent(rawContent)
			if calledSilent {
				if msgID != "" {
					silentMsgIDs[msgID] = true
					// Retract any earlier streamed text segments belonging to the same silent msgID.
					kept := items[:0]
					for _, it := range items {
						if it.turn.Role == "assistant" && it.msgID == msgID {
							continue
						}
						kept = append(kept, it)
					}
					items = kept
				}
				break
			}
			if msgID != "" && silentMsgIDs[msgID] {
				break
			}
			if len(textParts) == 0 {
				break
			}
			var dedupParts []string
			for _, tp := range textParts {
				if msgID != "" {
					if seenTextByMsgID[msgID] == nil {
						seenTextByMsgID[msgID] = make(map[string]bool)
					}
					if seenTextByMsgID[msgID][tp] {
						continue
					}
					seenTextByMsgID[msgID][tp] = true
				}
				dedupParts = append(dedupParts, tp)
			}
			if len(dedupParts) == 0 {
				break
			}
			clean, keep := PurifyAssistantText(strings.Join(dedupParts, "\n\n"))
			if !keep {
				break
			}
			items = append(items, claudeTurnItem{
				msgID: msgID,
				turn: DialogTurn{
					Role:      "assistant",
					Timestamp: ts,
					RawTS:     tsStr,
					Text:      clean,
				},
			})
		}

		if err != nil {
			break
		}
	}

	var turns []DialogTurn
	for _, it := range items {
		if it.turn.Role == "assistant" {
			appendOrMergeTurn(&turns, it.turn)
		} else {
			turns = append(turns, it.turn)
		}
	}

	sd := &SessionDialog{
		SessionID: cand.SessionID,
		Source:    "claude",
		Kind:      cand.Kind,
		Label:     cand.Label,
		Path:      cand.Path,
		RawBytes:  rawBytes,
		Turns:     turns,
	}
	if len(turns) > 0 {
		sd.StartedAt = turns[0].Timestamp
		sd.EndedAt = turns[len(turns)-1].Timestamp
	} else {
		sd.StartedAt = cand.ModTime
		sd.EndedAt = cand.ModTime
	}
	return sd
}

func extractClaudeUserContent(raw any) (textParts []string, attachments int, hasOnlyTools bool) {
	switch rc := raw.(type) {
	case string:
		if strings.TrimSpace(rc) != "" {
			textParts = append(textParts, rc)
		}
	case []any:
		sawToolResult := false
		for _, item := range rc {
			switch p := item.(type) {
			case string:
				if strings.TrimSpace(p) != "" {
					textParts = append(textParts, p)
				}
			case map[string]any:
				// Explicitly ignore functionResponse / tool_result blocks.
				if _, hasFR := p["functionResponse"]; hasFR {
					sawToolResult = true
					continue
				}
				if _, hasFR := p["function_response"]; hasFR {
					sawToolResult = true
					continue
				}
				ptype := strings.ToLower(strings.TrimSpace(anyStr(p["type"])))
				switch ptype {
				case "tool_result", "function_response", "functionresponse":
					sawToolResult = true
				case "image", "document", "file", "attachment", "audio", "video":
					attachments++
				case "text", "input_text":
					if t := anyStr(p["text"]); strings.TrimSpace(t) != "" {
						textParts = append(textParts, t)
					}
				}
			}
		}
		hasOnlyTools = sawToolResult && len(textParts) == 0 && attachments == 0
	}
	return textParts, attachments, hasOnlyTools
}

func extractClaudeAssistantContent(raw any) (textParts []string, calledSilent bool) {
	switch rc := raw.(type) {
	case string:
		if strings.TrimSpace(rc) != "" {
			textParts = append(textParts, rc)
		}
	case []any:
		for _, item := range rc {
			switch p := item.(type) {
			case string:
				if strings.TrimSpace(p) != "" {
					textParts = append(textParts, p)
				}
			case map[string]any:
				// Ignore thought/thinking & functionCall blocks (Gemini/Claude variants).
				if boolVal(p["thought"]) {
					continue
				}
				if _, hasFC := p["functionCall"]; hasFC {
					continue
				}
				if _, hasFC := p["function_call"]; hasFC {
					continue
				}
				ptype := strings.ToLower(strings.TrimSpace(anyStr(p["type"])))
				switch ptype {
				case "thinking", "redacted_thinking", "thought", "reasoning":
					continue
				case "tool_use", "server_tool_use", "mcp_tool_use", "function_call", "functioncall":
					if inp, ok := p["input"].(map[string]any); ok {
						for _, k := range []string{"command", "CommandLine", "cmd"} {
							if cmd, ok := inp[k].(string); ok && IsSilentCommand(cmd) {
								calledSilent = true
								break
							}
						}
					}
					continue
				case "text", "output_text", "":
					if t := anyStr(p["text"]); strings.TrimSpace(t) != "" {
						textParts = append(textParts, t)
					}
				}
			}
		}
	}
	return textParts, calledSilent
}

// extractReportSession provides lightweight fallback for --discuss workers that only have reports/<name>.log.
func extractReportSession(streamer *transcript.Streamer, cand SessionCandidate, since, now time.Time) *SessionDialog {
	includeSys := false
	res, err := streamer.ReadTurns("curia", cand.Path, transcript.ReadTurnsOptions{
		IncludeSystem: &includeSys,
	})
	if err != nil {
		return nil
	}
	var rawBytes int64
	if st, err := os.Stat(cand.Path); err == nil {
		rawBytes = st.Size()
	}
	var turns []DialogTurn
	for _, t := range res.Turns {
		if t.Role != "user" && t.Role != "assistant" {
			continue
		}
		ts, hasTS := ParseTimestamp(t.Timestamp)
		if !hasTS {
			ts = cand.ModTime
		}
		if !since.IsZero() && hasTS && ts.Before(since) {
			continue
		}
		var parts []string
		for _, blk := range t.Blocks {
			if strings.TrimSpace(blk.RawMarkdown) != "" {
				parts = append(parts, blk.RawMarkdown)
			}
		}
		if len(parts) == 0 {
			continue
		}
		combined := strings.Join(parts, "\n\n")
		if t.Role == "user" {
			clean, att, keep := PurifyUserText(combined, 0)
			if keep {
				turns = append(turns, DialogTurn{Role: "user", Timestamp: ts, RawTS: t.Timestamp, Text: clean, Attachments: att})
			}
		} else {
			clean, keep := PurifyAssistantText(combined)
			if keep {
				turns = append(turns, DialogTurn{Role: "assistant", Timestamp: ts, RawTS: t.Timestamp, Text: clean})
			}
		}
	}
	sd := &SessionDialog{
		SessionID: cand.SessionID,
		Source:    "report",
		Kind:      cand.Kind,
		Label:     cand.Label,
		Path:      cand.Path,
		RawBytes:  rawBytes,
		Turns:     turns,
	}
	if len(turns) > 0 {
		sd.StartedAt = turns[0].Timestamp
		sd.EndedAt = turns[len(turns)-1].Timestamp
	} else {
		sd.StartedAt = cand.ModTime
		sd.EndedAt = cand.ModTime
	}
	return sd
}

// measureJSONLInWindowBytes sums raw JSONL line lengths whose effective timestamp is >= since.
func measureJSONLInWindowBytes(path, tsField string, since, fallbackTS time.Time) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	var total int64
	lastTS := time.Time{}

	for {
		rawLine, err := r.ReadBytes('\n')
		if len(rawLine) == 0 && err != nil {
			break
		}
		trimmed := strings.TrimSpace(string(rawLine))
		if trimmed != "" {
			var obj map[string]any
			ts := lastTS
			hasTS := !lastTS.IsZero()
			if json.Unmarshal([]byte(trimmed), &obj) == nil && obj != nil {
				s := anyStr(obj[tsField])
				if s == "" {
					s = anyStr(obj["timestamp"])
				}
				if parsed, ok := ParseTimestamp(s); ok {
					ts = parsed
					lastTS = parsed
					hasTS = true
				}
			}
			if !hasTS {
				ts = fallbackTS
			}
			if since.IsZero() || !hasTS || !ts.Before(since) {
				total += int64(len(rawLine))
			}
		}
		if err != nil {
			break
		}
	}
	return total
}

func appendOrMergeTurn(turns *[]DialogTurn, next DialogTurn) {
	n := len(*turns)
	if n > 0 && (*turns)[n-1].Role == next.Role {
		prev := &(*turns)[n-1]
		if prev.Text != next.Text {
			prev.Text = prev.Text + "\n\n" + next.Text
		}
		if !next.Timestamp.IsZero() {
			prev.Timestamp = next.Timestamp
			prev.RawTS = next.RawTS
		}
		prev.Attachments += next.Attachments
		return
	}
	*turns = append(*turns, next)
}

func normalizeDedupKey(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func boolVal(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

// FormatSummaryLine returns a compact single-line summary of extraction stats.
func (s Stats) FormatSummaryLine() string {
	sessDesc := fmt.Sprintf("%d secretary", s.SessionsIncluded)
	if s.DiscussSessions > 0 {
		sessDesc += fmt.Sprintf(" + %d discuss", s.DiscussSessions)
	}
	if s.InboxMessages > 0 {
		sessDesc += fmt.Sprintf(" + %d inbox", s.InboxMessages)
	}
	if s.TotalTurns == 0 {
		return fmt.Sprintf("0 turns (%s, scanned %d session(s), raw %s)", sessDesc, s.SessionsScanned, FormatBytes(s.RawBytes))
	}
	return fmt.Sprintf("%s session(s), %d turns (%d user / %d secretary), %s -> %s (%.1fx, %.1f%% denoised)",
		sessDesc, s.TotalTurns, s.UserTurns, s.AssistantTurns,
		FormatBytes(s.RawBytes), FormatBytes(s.CleanBytes),
		s.CompressionRatio, s.DenoisePct)
}

func renderHeaderMarkdown(stats Stats, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	winLabel := stats.SinceLabel
	if winLabel == "" {
		winLabel = DefaultSince
	}
	var b strings.Builder
	b.WriteString("# Curia Distill — Pure Face-to-Face Dialog\n\n")
	fmt.Fprintf(&b, "- Window: `%s` (`%s` ~ `%s`)\n",
		winLabel,
		stats.Since.In(loc).Format("2006-01-02 15:04"),
		stats.Until.In(loc).Format("2006-01-02 15:04"),
	)
	sessParts := []string{fmt.Sprintf("%d secretary", stats.SessionsIncluded)}
	if stats.DiscussSessions > 0 {
		sessParts = append(sessParts, fmt.Sprintf("%d discuss", stats.DiscussSessions))
	}
	if stats.InboxMessages > 0 {
		sessParts = append(sessParts, fmt.Sprintf("%d offline inbox msg(s)", stats.InboxMessages))
	}
	fmt.Fprintf(&b, "- Sessions: %s (scanned: %d)\n", strings.Join(sessParts, ", "), stats.SessionsScanned)
	fmt.Fprintf(&b, "- Turns: %d (%d user / %d secretary)\n", stats.TotalTurns, stats.UserTurns, stats.AssistantTurns)
	if stats.TotalTurns > 0 && stats.RawBytes > 0 {
		fmt.Fprintf(&b, "- Compression: %s → %s (**%.1fx**, denoised **%.1f%%**)\n",
			FormatBytes(stats.RawBytes),
			FormatBytes(stats.CleanBytes),
			stats.CompressionRatio,
			stats.DenoisePct,
		)
	} else {
		fmt.Fprintf(&b, "- Compression: %s → %s\n", FormatBytes(stats.RawBytes), FormatBytes(stats.CleanBytes))
	}
	return b.String()
}

func renderSessionsMarkdown(sessions []SessionDialog, loc *time.Location) string {
	if len(sessions) == 0 {
		return ""
	}
	if loc == nil {
		loc = time.Local
	}
	var b strings.Builder
	secNum := 0
	for i, s := range sessions {
		if i > 0 {
			b.WriteString("\n---\n\n")
		}
		startStr := formatTimeOpt(s.StartedAt, loc)
		endStr := formatTimeOpt(s.EndedAt, loc)
		timeSpan := startStr
		if endStr != "" && endStr != startStr {
			timeSpan = startStr + " ~ " + endStr
		}

		switch s.Kind {
		case "discuss":
			label := s.Label
			if label == "" {
				label = "discuss:" + s.SessionID
			}
			fmt.Fprintf(&b, "## Discuss · `%s` · `%s` · `%s`\n\n", label, s.Source, timeSpan)
		case "inbox":
			fmt.Fprintf(&b, "## Offline Inbox · `%s`\n\n", timeSpan)
		default:
			secNum++
			fmt.Fprintf(&b, "## Session %d · `%s` · `%s` (`%s`)\n\n", secNum, s.Source, timeSpan, s.SessionID)
		}

		for j, t := range s.Turns {
			if j > 0 {
				b.WriteString("\n")
			}
			roleLabel := "Secretary"
			if t.Role == "user" {
				roleLabel = "User"
			}
			tsLabel := formatTimeOpt(t.Timestamp, loc)
			if tsLabel != "" {
				fmt.Fprintf(&b, "### [%s] %s\n\n", tsLabel, roleLabel)
			} else {
				fmt.Fprintf(&b, "### %s\n\n", roleLabel)
			}
			b.WriteString(t.Text)
			b.WriteString("\n")
		}
	}
	return b.String()
}

func formatTimeOpt(t time.Time, loc *time.Location) string {
	if t.IsZero() {
		return ""
	}
	return t.In(loc).Format("2006-01-02 15:04")
}
