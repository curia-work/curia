package transcript

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/curia-work/curia/internal/util"
)

// ToolCall represents a single normalized tool invocation inside a tool_group block.
type ToolCall struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Args          map[string]any `json:"args"`
	Purpose       string         `json:"purpose,omitempty"`
	Summary       string         `json:"summary,omitempty"`
	Command       string         `json:"command,omitempty"`
	Detail        string         `json:"detail"`
	TargetPath    string         `json:"target_path,omitempty"`
	Status        string         `json:"status"`
	ResultPreview string         `json:"result_preview"`
	IsError       bool           `json:"is_error"`
	resolved      bool
}

// Block is a single deterministic top-level content block within a Turn.
type Block struct {
	BlockIndex     int               `json:"block_index"`
	Type           string            `json:"type"`
	SectionHeading string            `json:"section_heading"`
	RawMarkdown    string            `json:"raw_markdown"`
	ToolCalls      []ToolCall        `json:"tool_calls"`
	Direction      string            `json:"direction,omitempty"`
	ReportType     string            `json:"report_type,omitempty"`
	ReportFields   map[string]string `json:"report_fields,omitempty"`
}

// Turn is a unified conversation turn across agy, claude, codex, and curia report logs.
type Turn struct {
	TurnID    string  `json:"turn_id"`
	Role      string  `json:"role"`
	Timestamp string  `json:"timestamp"`
	Blocks    []Block `json:"blocks"`
	Silent    bool    `json:"silent,omitempty"`
}

var (
	atxHeadingRe    = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*\s*$`)
	fenceOpenRe     = regexp.MustCompile("^\\s{0,3}(`{3,}|~{3,})(.*)$")
	reportHeaderRe  = regexp.MustCompile(`^===\s+(\S+)\s+(.+?)\s*$`)
	reportFieldRe   = regexp.MustCompile(`^([A-Z_]+):\s?(.*)$`)
	reportTypeWord  = regexp.MustCompile(`^[A-Za-z_]+`)
	agySlugModelRe  = regexp.MustCompile(`(?i)^gemini-(?:\d+-)?(neon|carbon|helium|hydrogen|argon)-(xhigh|high|medium|low|minimal)$`)
	agyClaudeSlugRe = regexp.MustCompile(`(?i)^claude-(opus|sonnet|haiku)-(\d+)-(\d+)-(xhigh|high|medium|low)$`)
)

func splitLines(s string) []string { return util.SplitLines(s) }

func isFenceClose(line string, fenceChar byte, fenceLen int) bool {
	stripped := strings.TrimLeft(line, " ")
	if len(line)-len(stripped) > 3 {
		return false
	}
	if len(stripped) == 0 || stripped[0] != fenceChar {
		return false
	}
	count := 0
	for count < len(stripped) && stripped[count] == fenceChar {
		count++
	}
	if count < fenceLen {
		return false
	}
	return strings.TrimSpace(stripped[count:]) == ""
}

// SplitMarkdownBlocks splits raw Markdown into deterministic top-level blocks with stable
// block_index and nearest preceding ATX section_heading.
func SplitMarkdownBlocks(text, initialHeading string, startIndex int) ([]Block, string) {
	if strings.TrimSpace(text) == "" {
		return []Block{}, initialHeading
	}
	lines := splitLines(text)
	blocks := make([]Block, 0)
	heading := initialHeading
	idx := startIndex

	var buf []string
	inFence := false
	var fenceChar byte
	fenceLen := 0

	flushMarkdown := func() {
		if len(buf) == 0 {
			return
		}
		raw := strings.Trim(strings.Join(buf, "\n"), "\n")
		buf = buf[:0]
		if strings.TrimSpace(raw) == "" {
			return
		}
		blocks = append(blocks, Block{
			BlockIndex:     idx,
			Type:           "markdown",
			SectionHeading: heading,
			RawMarkdown:    raw,
			ToolCalls:      []ToolCall{},
		})
		idx++
	}

	flushCode := func() {
		if len(buf) == 0 {
			return
		}
		raw := strings.Join(buf, "\n")
		buf = buf[:0]
		blocks = append(blocks, Block{
			BlockIndex:     idx,
			Type:           "code",
			SectionHeading: heading,
			RawMarkdown:    raw,
			ToolCalls:      []ToolCall{},
		})
		idx++
	}

	for _, line := range lines {
		if inFence {
			buf = append(buf, line)
			if isFenceClose(line, fenceChar, fenceLen) {
				inFence = false
				fenceChar = 0
				fenceLen = 0
				flushCode()
			}
			continue
		}

		if fm := fenceOpenRe.FindStringSubmatch(line); fm != nil {
			marker := fm[1]
			info := fm[2]
			if !(marker[0] == '`' && strings.ContainsRune(info, '`')) {
				flushMarkdown()
				inFence = true
				fenceChar = marker[0]
				fenceLen = len(marker)
				buf = append(buf, line)
				continue
			}
		}

		if strings.TrimSpace(line) == "" {
			flushMarkdown()
			continue
		}

		if hm := atxHeadingRe.FindStringSubmatch(line); hm != nil {
			flushMarkdown()
			heading = strings.TrimSpace(hm[2])
			buf = append(buf, line)
			flushMarkdown()
			continue
		}

		buf = append(buf, line)
	}

	if inFence {
		flushCode()
	} else {
		flushMarkdown()
	}
	return blocks, heading
}

// FormatAgyModelDisplay converts internal agy model slugs into human-readable display names.
func FormatAgyModelDisplay(rawModel, displayHint string) string {
	raw := strings.TrimSpace(rawModel)
	hint := strings.TrimSpace(displayHint)
	if raw != "" {
		low := strings.ToLower(raw)
		if low == "gemini-pro-orchestrator-neon" {
			return "Orchestrator (Neon)"
		}
		if low == "gemini-pro-orchestrator" {
			return "Orchestrator (Carbon)"
		}
		if m := agySlugModelRe.FindStringSubmatch(raw); m != nil {
			family := capitalize(m[1])
			tier := capitalizeTier(m[2])
			return fmt.Sprintf("Gemini %s (%s)", family, tier)
		}
		if mc := agyClaudeSlugRe.FindStringSubmatch(raw); mc != nil {
			family := capitalize(mc[1])
			tier := capitalizeTier(mc[4])
			return fmt.Sprintf("Claude %s %s.%s (%s)", family, mc[2], mc[3], tier)
		}
	}
	if hint != "" {
		return hint
	}
	return raw
}

func capitalize(s string) string {
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	return strings.ToUpper(low[:1]) + low[1:]
}

func capitalizeTier(s string) string {
	low := strings.ToLower(s)
	if low == "xhigh" {
		return "XHigh"
	}
	return capitalize(low)
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string { return util.TruncateRunes(s, maxRunes) }

func makeToolGroupSummary(tcs []ToolCall) string {
	if len(tcs) == 0 {
		return "[tool calls]"
	}
	names := make([]string, len(tcs))
	for i, tc := range tcs {
		if tc.Name != "" {
			names[i] = tc.Name
		} else {
			names[i] = "tool"
		}
	}
	lim := len(names)
	if lim > 5 {
		lim = 5
	}
	preview := strings.Join(names[:lim], ", ")
	if len(names) > 5 {
		preview += fmt.Sprintf(", +%d more", len(names)-5)
	}
	plural := "s"
	if len(names) == 1 {
		plural = ""
	}
	return fmt.Sprintf("[%d tool call%s: %s]", len(names), plural, preview)
}

func unwrapAgyArg(val any) any {
	s, ok := val.(string)
	if !ok {
		return val
	}
	st := strings.TrimSpace(s)
	if len(st) >= 2 && ((st[0] == '"' && st[len(st)-1] == '"') ||
		(st[0] == '[' && st[len(st)-1] == ']') ||
		(st[0] == '{' && st[len(st)-1] == '}')) {
		var parsed any
		if json.Unmarshal([]byte(st), &parsed) == nil {
			return parsed
		}
	}
	return val
}

func summarizeToolDetail(name string, args any) string {
	return BuildToolPreview(name, args).Detail
}

func normalizeStepStatus(raw any) string {
	st := strings.ToLower(strings.TrimSpace(strVal(raw)))
	switch st {
	case "done", "completed", "complete":
		return "done"
	case "in_progress", "running", "active":
		return "in_progress"
	case "failed", "error":
		return "failed"
	case "skipped", "cancelled", "canceled":
		return "skipped"
	default:
		return "pending"
	}
}

func truncatePreview(val any, limit int) string {
	if val == nil {
		return ""
	}
	var text string
	switch v := val.(type) {
	case string:
		text = v
	default:
		if b, err := json.Marshal(v); err == nil {
			text = string(b)
		} else {
			text = fmt.Sprint(v)
		}
	}
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return strings.TrimRight(truncateRunes(text, limit), " \t\r\n") + "…"
}

func parseReportFields(text string) map[string]string {
	fields := make(map[string]string)
	var key string
	hasKey := false
	for _, line := range splitLines(text) {
		if m := reportFieldRe.FindStringSubmatch(line); m != nil {
			key = m[1]
			hasKey = true
			fields[key] = m[2]
		} else if hasKey {
			fields[key] += "\n" + line
		}
	}
	for k, v := range fields {
		fields[k] = strings.TrimSpace(v)
	}
	return fields
}

func reindexTurnBlocks(turn *Turn) {
	for i := range turn.Blocks {
		turn.Blocks[i].BlockIndex = i
	}
}

func appendToolCallToTurn(turn *Turn, call ToolCall, sectionHeading string) {
	n := len(turn.Blocks)
	if n > 0 && turn.Blocks[n-1].Type == "tool_group" {
		if call.ID != "" {
			for i := len(turn.Blocks[n-1].ToolCalls) - 1; i >= 0; i-- {
				existing := &turn.Blocks[n-1].ToolCalls[i]
				if existing.ID == call.ID {
					if call.Name != "" {
						existing.Name = call.Name
					}
					if len(call.Args) > 0 {
						existing.Args = call.Args
					}
					if call.Purpose != "" {
						existing.Purpose = call.Purpose
					}
					if call.Summary != "" {
						existing.Summary = call.Summary
					}
					if call.Command != "" {
						existing.Command = call.Command
					}
					if call.Detail != "" {
						existing.Detail = call.Detail
					}
					if call.TargetPath != "" {
						existing.TargetPath = call.TargetPath
					}
					if call.Status != "" {
						existing.Status = call.Status
					}
					if call.ResultPreview != "" {
						existing.ResultPreview = call.ResultPreview
					}
					if call.IsError {
						existing.IsError = true
					}
					turn.Blocks[n-1].RawMarkdown = makeToolGroupSummary(turn.Blocks[n-1].ToolCalls)
					return
				}
			}
		}
		turn.Blocks[n-1].ToolCalls = append(turn.Blocks[n-1].ToolCalls, call)
		turn.Blocks[n-1].RawMarkdown = makeToolGroupSummary(turn.Blocks[n-1].ToolCalls)
	} else {
		tcs := []ToolCall{call}
		turn.Blocks = append(turn.Blocks, Block{
			BlockIndex:     n,
			Type:           "tool_group",
			SectionHeading: sectionHeading,
			RawMarkdown:    makeToolGroupSummary(tcs),
			ToolCalls:      tcs,
		})
	}
}

func attachToolResultToTurn(turn *Turn, callID string, output any, status string, isError bool) bool {
	preview := truncatePreview(output, 300)
	finalStatus := status
	if isError {
		finalStatus = "ERROR"
	}
	isTerminal := !strings.EqualFold(finalStatus, "RUNNING")
	if callID != "" {
		for bi := len(turn.Blocks) - 1; bi >= 0; bi-- {
			if turn.Blocks[bi].Type != "tool_group" {
				continue
			}
			for ti := len(turn.Blocks[bi].ToolCalls) - 1; ti >= 0; ti-- {
				tc := &turn.Blocks[bi].ToolCalls[ti]
				if tc.ID != "" && tc.ID == callID {
					if isTerminal {
						tc.resolved = true
					}
					tc.Status = finalStatus
					tc.IsError = isError
					if preview != "" {
						tc.ResultPreview = preview
					}
					return true
				}
			}
		}
	}
	for bi := len(turn.Blocks) - 1; bi >= 0; bi-- {
		if turn.Blocks[bi].Type != "tool_group" {
			continue
		}
		for ti := range turn.Blocks[bi].ToolCalls {
			tc := &turn.Blocks[bi].ToolCalls[ti]
			if !tc.resolved {
				if isTerminal {
					tc.resolved = true
				}
				tc.Status = finalStatus
				tc.IsError = isError
				if preview != "" {
					tc.ResultPreview = preview
				}
				return true
			}
		}
	}
	return false
}

func cloneTurn(t *Turn) Turn {
	blocks := make([]Block, len(t.Blocks))
	for i, blk := range t.Blocks {
		tcs := make([]ToolCall, len(blk.ToolCalls))
		for j, tc := range blk.ToolCalls {
			tcCopy := tc
			tcCopy.resolved = false
			if tc.Args != nil {
				tcCopy.Args = cloneMap(tc.Args)
			}
			tcs[j] = tcCopy
		}
		var rf map[string]string
		if len(blk.ReportFields) > 0 {
			rf = make(map[string]string, len(blk.ReportFields))
			for k, v := range blk.ReportFields {
				rf[k] = v
			}
		}
		blocks[i] = Block{
			BlockIndex:     i,
			Type:           blk.Type,
			SectionHeading: blk.SectionHeading,
			RawMarkdown:    blk.RawMarkdown,
			ToolCalls:      tcs,
			Direction:      blk.Direction,
			ReportType:     blk.ReportType,
			ReportFields:   rf,
		}
	}
	return Turn{
		TurnID:    t.TurnID,
		Role:      t.Role,
		Timestamp: t.Timestamp,
		Blocks:    blocks,
		Silent:    t.Silent,
	}
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func turnFingerprint(t Turn) string {
	b, _ := json.Marshal(t)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func strVal(v any) string { return util.StrVal(v) }
