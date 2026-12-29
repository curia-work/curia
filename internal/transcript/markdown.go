package transcript

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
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
	Detail        string         `json:"detail"`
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
	if s, ok := args.(string); ok {
		var parsed map[string]any
		if json.Unmarshal([]byte(s), &parsed) == nil && parsed != nil {
			args = parsed
		}
	}
	m, ok := args.(map[string]any)
	if !ok {
		if args == nil {
			return ""
		}
		return truncateRunes(collapseSpaces(fmt.Sprint(args)), 64)
	}
	unwrapped := make(map[string]any, len(m))
	for k, v := range m {
		unwrapped[k] = unwrapAgyArg(v)
	}
	lname := strings.ToLower(name)
	firstNonEmpty := func(keys ...string) any {
		for _, k := range keys {
			if v, exists := unwrapped[k]; exists && v != nil {
				if s, ok := v.(string); ok && s == "" {
					continue
				}
				return v
			}
		}
		return nil
	}

	switch lname {
	case "read_file", "edit_file", "write_file", "read", "edit", "write", "view_file":
		if p := firstNonEmpty("Path", "path", "file_path"); p != nil {
			ps := fmt.Sprint(p)
			if ps != "" {
				return filepath.Base(ps)
			}
		}
		return ""
	case "run_command", "bash", "shell", "exec_command", "local_shell_call":
		cmd := firstNonEmpty("toolSummary", "CommandLine", "command", "cmd")
		if cmd == nil {
			return ""
		}
		if sl, ok := cmd.([]any); ok {
			parts := make([]string, len(sl))
			for i, x := range sl {
				parts[i] = fmt.Sprint(x)
			}
			return truncateRunes(collapseSpaces(strings.Join(parts, " ")), 64)
		}
		return truncateRunes(collapseSpaces(fmt.Sprint(cmd)), 64)
	case "search_web", "grep", "grep_search", "glob", "find_by_name":
		if q := firstNonEmpty("query", "pattern", "Pattern"); q != nil {
			return truncateRunes(collapseSpaces(fmt.Sprint(q)), 64)
		}
		return ""
	case "invoke_subagent":
		role := strings.TrimSpace(strVal(unwrapped["Role"]))
		tname := strings.TrimSpace(strVal(unwrapped["TypeName"]))
		label := role
		if role != "" && tname != "" && !strings.EqualFold(role, tname) {
			label = fmt.Sprintf("%s (%s)", role, tname)
		} else if label == "" {
			label = tname
		}
		return truncateRunes(collapseSpaces(label), 64)
	case "agent", "task", "spawn_agent", "subagent":
		desc := strings.TrimSpace(strVal(firstNonEmpty("description", "role")))
		stype := strings.TrimSpace(strVal(firstNonEmpty("subagent_type", "type")))
		label := desc
		if label == "" {
			label = stype
		}
		if label == "" {
			label = strVal(unwrapped["prompt"])
		}
		return truncateRunes(collapseSpaces(label), 64)
	case "swarm":
		act := strings.TrimSpace(strVal(unwrapped["action"]))
		nm := strings.TrimSpace(strVal(unwrapped["name"]))
		return truncateRunes(collapseSpaces(act+" "+nm), 64)
	case "todowrite", "update_steps", "update_plan":
		if items := firstNonEmpty("todos", "steps", "plan"); items != nil {
			if sl, ok := items.([]any); ok {
				return fmt.Sprintf("%d steps", len(sl))
			}
		}
	case "taskcreate", "taskupdate":
		if subj := firstNonEmpty("subject", "description", "status"); subj != nil {
			return truncateRunes(collapseSpaces(fmt.Sprint(subj)), 64)
		}
		return ""
	}

	for _, v := range unwrapped {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return truncateRunes(collapseSpaces(s), 64)
		}
	}
	return ""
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
	if callID != "" {
		for bi := len(turn.Blocks) - 1; bi >= 0; bi-- {
			if turn.Blocks[bi].Type != "tool_group" {
				continue
			}
			for ti := len(turn.Blocks[bi].ToolCalls) - 1; ti >= 0; ti-- {
				tc := &turn.Blocks[bi].ToolCalls[ti]
				if tc.ID != "" && tc.ID == callID {
					tc.resolved = true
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
				tc.resolved = true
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
