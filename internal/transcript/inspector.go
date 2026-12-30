package transcript

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// MaxInspectorGoalTitleRunes caps the extracted goal title length.
	MaxInspectorGoalTitleRunes = 120
	// MaxInspectorGoalSummaryRunes caps the extracted goal summary length.
	MaxInspectorGoalSummaryRunes = 400
	// DefaultInspectorTimelineLimit is the default max number of timeline entries returned.
	DefaultInspectorTimelineLimit = 15
	// maxSafeTimelineReadBytes bounds tail reads of reports/<worker>.log.
	maxSafeTimelineReadBytes = 256 * 1024
	// maxSafeInitialReadBytes bounds reads of initial.md / task.md for goal extraction.
	maxSafeInitialReadBytes = 64 * 1024
)

// InspectorGoal represents the parsed task title & concise summary for a worker's right inspector.
type InspectorGoal struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Source  string `json:"source,omitempty"`
}

// TimelineEntry represents a concise progress/report milestone parsed from reports/<worker>.log.
type TimelineEntry struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Direction string `json:"direction,omitempty"`
	Summary   string `json:"summary"`
}

var (
	goalPreambleRe = []*regexp.Regexp{
		regexp.MustCompile(`^秘书派给你的任务（用户原话）[：:]\s*$`),
		regexp.MustCompile(`^A task from the secretary \(the user's own words\):\s*$`),
		regexp.MustCompile(`^用户想跟你讨论，秘书转来的原话[：:]\s*$`),
		regexp.MustCompile(`^The user wants to talk this over with you; the secretary passes on their words:\s*$`),
		regexp.MustCompile(`^worker\s+\S+\s+委托给你的任务（它写的任务书原文）[：:]\s*$`),
		regexp.MustCompile(`^A task delegated to you by worker\s+\S+\s+\(its brief as written\):\s*$`),
	}
	goalDiscussFooterRe = []*regexp.Regexp{
		regexp.MustCompile(`^这是讨论模式[：:]`),
		regexp.MustCompile(`^This is discussion mode:`),
	}
	goalHeadingPrefixRe = regexp.MustCompile(`^#{1,6}\s+`)
	goalTaskPrefixRe    = regexp.MustCompile(`^(?:任务[：:]|Task:\s*)`)

	agyScreenStepsHeaderRe = regexp.MustCompile(`^\s*(?:[●⏺✦]\s+Updated\s+steps\b|[⠀-⣿]+\s+\d+/\d+\s+steps\b)`)
	agyScreenStepRowRe     = regexp.MustCompile(`^\s*(?:⎿\s*)?([✓✔●○◐◯✗✘✕⊘▸▹])\s+(.+)$`)
	agyScreenOverflowRe    = regexp.MustCompile(`(?i)^\s*(?:[⋮…]\s*\d+\s+more\b|:\s*\d+\s+more\b)`)
	agyScreenInlineMoreRe  = regexp.MustCompile(`(?i)\s+[:⋮…]\s*\d+\s+more\s*$`)
)

func isGoalPreambleLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	for _, re := range goalPreambleRe {
		if re.MatchString(trimmed) {
			return true
		}
	}
	return false
}

func isGoalFooterLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	for _, re := range goalDiscussFooterRe {
		if re.MatchString(trimmed) {
			return true
		}
	}
	return false
}

func stripMarkdownInlineDecor(s string) string {
	s = strings.TrimSpace(s)
	s = goalHeadingPrefixRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(strings.TrimRight(s, "#"))
	for _, wrap := range []string{"**", "__"} {
		if len(s) > 2*len(wrap) && strings.HasPrefix(s, wrap) && strings.HasSuffix(s, wrap) {
			s = strings.TrimSpace(s[len(wrap) : len(s)-len(wrap)])
		}
	}
	return strings.TrimSpace(s)
}

func truncateWithEllipsis(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return strings.TrimRight(string(rs[:maxRunes-1]), " \t\n\r") + "…"
}

// ParseInspectorGoal extracts a concise task title and bounded summary (<=400 runes)
// from a worker's initial.md / task.md / task metadata.
func ParseInspectorGoal(raw, source string) *InspectorGoal {
	norm := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")

	// Trim leading blanks and standard Curia preamble wrappers.
	start := 0
	for start < len(lines) {
		t := strings.TrimSpace(lines[start])
		if t == "" || isGoalPreambleLine(t) {
			start++
			continue
		}
		break
	}
	// Trim trailing blanks and discussion-mode footer.
	end := len(lines)
	for end > start {
		t := strings.TrimSpace(lines[end-1])
		if t == "" || isGoalFooterLine(t) {
			end--
			continue
		}
		break
	}
	if start >= end {
		return nil
	}

	cleaned := lines[start:end]
	firstLine := strings.TrimSpace(cleaned[0])
	isHeading := goalHeadingPrefixRe.MatchString(firstLine)
	title := stripMarkdownInlineDecor(firstLine)
	title = strings.TrimSpace(goalTaskPrefixRe.ReplaceAllString(title, ""))
	if title == "" {
		title = stripMarkdownInlineDecor(firstLine)
	}

	bodyStart := 0
	if isHeading {
		bodyStart = 1
	} else if len(cleaned) > 1 {
		// If the first line is concise and followed by more content, treat it as title.
		if len([]rune(title)) <= MaxInspectorGoalTitleRunes {
			bodyStart = 1
		}
	}

	// Build concise body summary preserving readable paragraphs without excessive blank lines.
	var summaryLines []string
	prevBlank := false
	for i := bodyStart; i < len(cleaned); i++ {
		ln := strings.TrimSpace(cleaned[i])
		if ln == "" {
			if len(summaryLines) > 0 && !prevBlank {
				summaryLines = append(summaryLines, "")
				prevBlank = true
			}
			continue
		}
		if ln == "---" || ln == "***" {
			continue
		}
		summaryLines = append(summaryLines, ln)
		prevBlank = false
	}
	summary := strings.TrimSpace(strings.Join(summaryLines, "\n"))

	title = truncateWithEllipsis(title, MaxInspectorGoalTitleRunes)
	summary = truncateWithEllipsis(summary, MaxInspectorGoalSummaryRunes)
	if summary == title {
		summary = ""
	}
	if title == "" && summary == "" {
		return nil
	}
	return &InspectorGoal{
		Title:   title,
		Summary: summary,
		Source:  source,
	}
}

// ReadInspectorGoalFile safely reads a regular non-symlink brief file (bounded to 64 KiB)
// and parses an InspectorGoal from it.
func ReadInspectorGoalFile(path, source string) *InspectorGoal {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	lfi, err := os.Lstat(path)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxSafeInitialReadBytes))
	if err != nil || len(raw) == 0 {
		return nil
	}
	return ParseInspectorGoal(string(raw), source)
}

func summarizeTimelineReport(direction, rawBody string) (entryType string, summary string, keep bool) {
	dirLow := strings.ToLower(strings.TrimSpace(direction))
	body := strings.TrimSpace(rawBody)
	if body == "" {
		return "", "", false
	}

	fields := parseReportFields(body)
	if tv, ok := fields["TYPE"]; ok {
		if m := reportTypeWord.FindString(strings.TrimSpace(tv)); m != "" {
			entryType = strings.ToUpper(m)
		}
	}

	isWorkerOut := strings.Contains(dirLow, "worker→") ||
		strings.Contains(dirLow, "worker->") ||
		strings.HasSuffix(dirLow, "→secretary") ||
		strings.HasSuffix(dirLow, "->secretary")

	if entryType != "" || isWorkerOut {
		if entryType == "" {
			entryType = "PROGRESS"
		}
		var parts []string
		pickField := func(keys ...string) {
			for _, k := range keys {
				if v := collapseSpaces(fields[k]); v != "" && !strings.EqualFold(v, "无") && !strings.EqualFold(v, "none") {
					parts = append(parts, v)
					return
				}
			}
		}
		switch entryType {
		case "DONE", "FAILED":
			pickField("RESULT", "DID")
			if len(parts) == 0 {
				pickField("REASON", "WHY", "ERROR")
			}
		case "NEED_DECISION", "BLOCKED":
			pickField("QUESTION", "BLOCKER", "REASON", "WHY", "DID")
			if len(parts) == 0 {
				pickField("NEXT")
			}
		case "WAITING":
			pickField("WAITING_FOR", "NEXT", "DID", "RESULT")
		default:
			pickField("DID", "RESULT", "NEXT")
		}
		if len(parts) == 0 {
			for _, ln := range strings.Split(body, "\n") {
				t := collapseSpaces(ln)
				if t == "" || strings.HasPrefix(strings.ToUpper(t), "TYPE:") {
					continue
				}
				parts = append(parts, t)
				if len(parts) >= 2 {
					break
				}
			}
		}
		summary = truncateWithEllipsis(strings.Join(parts, " · "), 200)
		return entryType, summary, summary != ""
	}

	switch dirLow {
	case "api-error":
		return "ERROR", truncateWithEllipsis(collapseSpaces(body), 200), true
	case "shelved":
		return "SHELVED", truncateWithEllipsis(collapseSpaces(body), 200), true
	case "delegated":
		return "DELEGATED", truncateWithEllipsis(collapseSpaces(body), 200), true
	case "task":
		// Skip full raw initial task dumps (already displayed in Goal); keep short lifecycle markers like woken/adopted/killed.
		lowBody := strings.ToLower(body)
		if strings.HasPrefix(lowBody, "woken") ||
			strings.HasPrefix(lowBody, "adopted ") ||
			strings.HasPrefix(lowBody, "killed leftovers") {
			return "TASK", truncateWithEllipsis(collapseSpaces(body), 200), true
		}
		return "", "", false
	default:
		return "", "", false
	}
}

// ParseReportTimeline safely reads reports/<worker>.log (non-symlink, bounded tail read)
// and extracts the most recent maxEntries milestones in reverse-chronological order (newest first).
func ParseReportTimeline(logPath string, maxEntries int) []TimelineEntry {
	if maxEntries <= 0 {
		maxEntries = DefaultInspectorTimelineLimit
	}
	if strings.TrimSpace(logPath) == "" {
		return []TimelineEntry{}
	}
	lfi, err := os.Lstat(logPath)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return []TimelineEntry{}
	}
	f, err := os.Open(logPath)
	if err != nil {
		return []TimelineEntry{}
	}
	defer f.Close()

	size := lfi.Size()
	truncatedHead := false
	if size > maxSafeTimelineReadBytes {
		if _, err := f.Seek(size-maxSafeTimelineReadBytes, io.SeekStart); err == nil {
			truncatedHead = true
		}
	}
	rawBytes, err := io.ReadAll(io.LimitReader(f, maxSafeTimelineReadBytes+1024))
	if err != nil || len(rawBytes) == 0 {
		return []TimelineEntry{}
	}
	text := string(rawBytes)
	if truncatedHead {
		if idx := strings.IndexByte(text, '\n'); idx >= 0 {
			text = text[idx+1:]
		}
	}
	return ParseReportTimelineText(text, maxEntries)
}

// ParseReportTimelineText parses raw Curia report log text into up to maxEntries
// timeline milestones in reverse-chronological order (newest first).
func ParseReportTimelineText(text string, maxEntries int) []TimelineEntry {
	if maxEntries <= 0 {
		maxEntries = DefaultInspectorTimelineLimit
	}
	lines := splitLines(text)
	var entries []TimelineEntry
	var curTS, curDir string
	var curBody []string

	flush := func() {
		if curTS == "" {
			return
		}
		et, sum, keep := summarizeTimelineReport(curDir, strings.Join(curBody, "\n"))
		if keep {
			entries = append(entries, TimelineEntry{
				Timestamp: curTS,
				Type:      et,
				Direction: curDir,
				Summary:   sum,
			})
		}
		curTS = ""
		curDir = ""
		curBody = nil
	}

	for _, line := range lines {
		if m := reportHeaderRe.FindStringSubmatch(line); m != nil {
			flush()
			curTS = strings.TrimSpace(m[1])
			curDir = strings.TrimSpace(m[2])
		} else if curTS != "" {
			curBody = append(curBody, line)
		}
	}
	flush()

	if len(entries) == 0 {
		return []TimelineEntry{}
	}
	if len(entries) > maxEntries {
		entries = entries[len(entries)-maxEntries:]
	}
	// Reverse to newest-first so the latest milestone is immediately visible in the inspector.
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
	return entries
}

// ExtractAgyLiveStepsFromFile safely reads an agy transcript.jsonl file and extracts
// its latest live_steps and live_subtasks.
func ExtractAgyLiveStepsFromFile(path string) ([]LiveStep, []LiveSubtask) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	lfi, err := os.Lstat(path)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, nil
	}
	st := NewStreamer(StreamerOptions{})
	res, err := st.ReadTurns("agy", path, ReadTurnsOptions{})
	if err != nil {
		return nil, nil
	}
	return res.LiveSteps, res.LiveSubtasks
}

// ExtractAgyLiveStepsBySessionID resolves an agy conversation ID within agyDir
// (or default $AGY_DATA_DIR / ~/.gemini/antigravity-cli) and extracts its latest live steps.
func ExtractAgyLiveStepsBySessionID(agyDir, sessionID string) ([]LiveStep, []LiveSubtask) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || strings.Contains(sid, "..") || strings.ContainsAny(sid, `/\`) || !safeSessionIDRe.MatchString(sid) {
		return nil, nil
	}
	st := NewStreamer(StreamerOptions{AgyDir: agyDir})
	p := filepath.Join(st.AgyDir, "brain", sid, ".system_generated", "logs", "transcript.jsonl")
	return ExtractAgyLiveStepsFromFile(p)
}

// ExtractAgyStepsFromScreen extracts checklist steps rendered by agy's `update_steps`
// widget from a captured tmux screen as a fallback when direct transcript access is unavailable.
func ExtractAgyStepsFromScreen(screen string) []LiveStep {
	if strings.TrimSpace(screen) == "" {
		return nil
	}
	norm := strings.ReplaceAll(strings.ReplaceAll(screen, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")

	// Scan from the last explicit agy steps header block (Updated steps / X/Y steps).
	lastHeader := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if agyScreenStepsHeaderRe.MatchString(lines[i]) {
			lastHeader = i
			break
		}
	}
	if lastHeader < 0 {
		return nil
	}

	var steps []LiveStep
	for i := lastHeader + 1; i < len(lines); i++ {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || agyStreamRuleRe.MatchString(raw) || agyScreenOverflowRe.MatchString(raw) {
			if len(steps) > 0 {
				break
			}
			continue
		}
		m := agyScreenStepRowRe.FindStringSubmatch(raw)
		if m == nil {
			// Soft-wrapped continuation line indented under the previous step.
			if len(steps) > 0 && strings.HasPrefix(raw, "     ") && !agyStreamFooterChromeRe.MatchString(raw) {
				cont := strings.TrimSpace(agyScreenInlineMoreRe.ReplaceAllString(trimmed, ""))
				if cont != "" {
					steps[len(steps)-1].Title = truncateWithEllipsis(steps[len(steps)-1].Title+" "+cont, 160)
					continue
				}
			}
			if len(steps) > 0 {
				break
			}
			continue
		}
		glyph := m[1]
		title := strings.TrimSpace(agyScreenInlineMoreRe.ReplaceAllString(m[2], ""))
		if title == "" {
			continue
		}
		status := "pending"
		switch glyph {
		case "✓", "✔":
			status = "done"
		case "●", "◐", "▸", "▹":
			status = "in_progress"
		case "✗", "✘", "✕":
			status = "failed"
		case "⊘":
			status = "skipped"
		}
		steps = append(steps, LiveStep{
			Status: status,
			Title:  truncateWithEllipsis(title, 160),
		})
	}
	return steps
}

// ParseLiveStepsJSON parses and normalizes a raw JSON array (or any slice) of LiveStep items.
func ParseLiveStepsJSON(raw []byte) []LiveStep {
	if len(raw) == 0 {
		return nil
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		return nil
	}
	return NormalizeLiveStepsFromAny(items)
}

// NormalizeLiveStepsFromAny validates and normalizes an untrusted step slice into bounded LiveSteps.
func NormalizeLiveStepsFromAny(raw any) []LiveStep {
	var slice []any
	switch v := raw.(type) {
	case []LiveStep:
		out := make([]LiveStep, 0, len(v))
		for _, item := range v {
			title := strings.TrimSpace(item.Title)
			if title == "" {
				continue
			}
			out = append(out, LiveStep{
				Status: normalizeStepStatus(item.Status),
				Title:  truncateWithEllipsis(title, 200),
			})
			if len(out) >= 50 {
				break
			}
		}
		return out
	case []any:
		slice = v
	case []map[string]any:
		slice = make([]any, len(v))
		for i, m := range v {
			slice[i] = m
		}
	default:
		return nil
	}

	out := make([]LiveStep, 0, len(slice))
	for _, item := range slice {
		sm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		title := strings.TrimSpace(strVal(unwrapAgyArg(sm["title"])))
		if title == "" {
			continue
		}
		out = append(out, LiveStep{
			Status: normalizeStepStatus(unwrapAgyArg(sm["status"])),
			Title:  truncateWithEllipsis(title, 200),
		})
		if len(out) >= 50 {
			break
		}
	}
	return out
}
