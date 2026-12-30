package tui

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// DialogOption represents a selectable choice in a projected modal dialog.
type DialogOption struct {
	Label       string `json:"label"`
	Keys        string `json:"keys"`
	Index       *int   `json:"index,omitempty"`
	Selected    *bool  `json:"selected,omitempty"`
	Checked     *bool  `json:"checked,omitempty"`
	Recommended *bool  `json:"recommended,omitempty"`
	IsWriteIn   *bool  `json:"is_write_in,omitempty"`
	Description string `json:"description,omitempty"`
}

// QuestionDialogMeta carries extra fields emitted only for kind == "question" dialogs.
type QuestionDialogMeta struct {
	SelectedIndex int
	IsMultiSelect bool
	HasWriteIn    bool
	WriteInIndex  *int
	WriteInActive bool
	WriteInDraft  string
	CanSkip       bool
	CanBack       bool
	CanNext       bool
	CanReview     bool
	QuestionIndex *int
	QuestionTotal *int
}

// PromptDialog represents a projected modal dialog (permission, trust, choice, or question).
type PromptDialog struct {
	Kind            string              `json:"kind"`
	Title           string              `json:"title"`
	CommandOrDetail string              `json:"command_or_detail"`
	Options         []DialogOption      `json:"options"`
	WorkspaceTrust  bool                `json:"workspace_trust,omitempty"`
	TrustPath       string              `json:"trust_path,omitempty"`
	AutoHandled     bool                `json:"auto_handled,omitempty"`
	QuestionMeta    *QuestionDialogMeta `json:"-"`
}

func (d *PromptDialog) clone() *PromptDialog {
	if d == nil {
		return nil
	}
	cp := *d
	cp.Options = append([]DialogOption(nil), d.Options...)
	if d.QuestionMeta != nil {
		qm := *d.QuestionMeta
		cp.QuestionMeta = &qm
	}
	return &cp
}

// MarshalJSON produces the exact flat JSON schema defined by the Curia golden contract.
func (d PromptDialog) MarshalJSON() ([]byte, error) {
	opts := d.Options
	if opts == nil {
		opts = []DialogOption{}
	}
	m := map[string]any{
		"kind":              d.Kind,
		"title":             d.Title,
		"command_or_detail": d.CommandOrDetail,
		"options":           opts,
	}
	if d.WorkspaceTrust {
		m["workspace_trust"] = true
	}
	if d.TrustPath != "" {
		m["trust_path"] = d.TrustPath
	}
	if d.AutoHandled {
		m["auto_handled"] = true
	}
	if d.QuestionMeta != nil {
		qm := d.QuestionMeta
		m["selected_index"] = qm.SelectedIndex
		m["is_multi_select"] = qm.IsMultiSelect
		m["has_write_in"] = qm.HasWriteIn
		m["write_in_index"] = qm.WriteInIndex
		m["write_in_active"] = qm.WriteInActive
		m["write_in_draft"] = qm.WriteInDraft
		m["can_skip"] = qm.CanSkip
		m["can_back"] = qm.CanBack
		m["can_next"] = qm.CanNext
		m["can_review"] = qm.CanReview
		if qm.QuestionIndex != nil {
			m["question_index"] = *qm.QuestionIndex
		}
		if qm.QuestionTotal != nil {
			m["question_total"] = *qm.QuestionTotal
		}
	}
	return json.Marshal(m)
}

// State is the unified projected TUI state for a terminal pane snapshot.
type State struct {
	Status        string        `json:"status"`
	SpinnerText   string        `json:"spinner_text"`
	ActiveTool    string        `json:"active_tool"`
	StreamTokens  string        `json:"stream_tokens"`
	HasUserDraft  bool          `json:"has_user_draft"`
	UserDraftText string        `json:"user_draft_text"`
	PromptDialog  *PromptDialog `json:"prompt_dialog"`
}

// StallAnalysis holds deterministic stall-detection signals extracted from a pane snapshot.
type StallAnalysis struct {
	BodyHash        string `json:"body_hash"`
	PaneTokens      []int  `json:"pane_tokens"`
	PaneTokensLabel string `json:"pane_tokens_label"`
	RetryLine       string `json:"retry_line"`
	ScreenTool      string `json:"screen_tool"`
	LLMSpinner      bool   `json:"llm_spinner"`
	PeekTail        string `json:"peek_tail"`
	HasUserDraft    bool   `json:"has_user_draft"`
}

// BodyBlock is a denoised conversation or tool block extracted from a terminal screen.
type BodyBlock struct {
	Role string `json:"role"`
	Text string `json:"text"`
	Tool string `json:"tool,omitempty"`
}

type promptBox struct {
	topIdx   int
	boxLines []string
	footer   string
}

func parseTokenCount(numStr, unit string) (int, bool) {
	cleaned := strings.ReplaceAll(numStr, ",", "")
	val, err := strconv.ParseFloat(cleaned, 64)
	if err != nil {
		return 0, false
	}
	mult := 1.0
	switch strings.ToLower(unit) {
	case "k":
		mult = 1_000
	case "m":
		mult = 1_000_000
	case "b":
		mult = 1_000_000_000
	}
	return int(math.RoundToEven(val * mult)), true
}

type tokenMatch struct {
	arrow string
	num   string
	unit  string
}

func findExplicitTokenMatches(line string) []tokenMatch {
	var out []tokenMatch
	pos := 0
	for pos < len(line) {
		loc := tokenExplicitCoreRe.FindStringSubmatchIndex(line[pos:])
		if loc == nil {
			break
		}
		start := pos + loc[0]
		end := pos + loc[1]
		if start > 0 {
			prevR, _ := utf8.DecodeLastRuneInString(line[:start])
			if isWordOrDotRune(prevR) {
				_, rLen := utf8.DecodeRuneInString(line[start:])
				pos = start + rLen
				continue
			}
		}
		arrow := ""
		if loc[2] >= 0 {
			arrow = line[pos+loc[2] : pos+loc[3]]
		}
		num := line[pos+loc[4] : pos+loc[5]]
		unit := ""
		if loc[6] >= 0 {
			unit = line[pos+loc[6] : pos+loc[7]]
		}
		out = append(out, tokenMatch{arrow: arrow, num: num, unit: unit})
		pos = end
	}
	return out
}

func hasCompactTokenMatch(line string) bool {
	locs := tokenCompactCoreRe.FindAllStringSubmatchIndex(line, -1)
	for _, loc := range locs {
		if isTokenBoundaryAfter(line, loc[1]) {
			return true
		}
	}
	return false
}

func findStatusbarTokenMatches(line string) []tokenMatch {
	locs := tokenStatusbarCoreRe.FindAllStringSubmatchIndex(line, -1)
	var out []tokenMatch
	for _, loc := range locs {
		if !isTokenBoundaryAfter(line, loc[1]) {
			continue
		}
		arrow := line[loc[2]:loc[3]]
		num := line[loc[4]:loc[5]]
		unit := ""
		if loc[6] >= 0 {
			unit = line[loc[6]:loc[7]]
		}
		out = append(out, tokenMatch{arrow: arrow, num: num, unit: unit})
	}
	return out
}

// ExtractPaneTokens extracts live token counts from status/spinner/footer lines.
func ExtractPaneTokens(activeLines, footerLines []string) ([]int, string) {
	counts := make([]int, 0)
	var explicitLabels []string
	var compactLabels []string

	allLines := make([]string, 0, len(activeLines)+len(footerLines))
	allLines = append(allLines, activeLines...)
	allLines = append(allLines, footerLines...)

	for _, line := range allLines {
		explicitHit := false
		for _, m := range findExplicitTokenMatches(line) {
			if n, ok := parseTokenCount(m.num, m.unit); ok {
				explicitHit = true
				counts = append(counts, n)
				prefix := ""
				if m.arrow != "" {
					prefix = m.arrow + " "
				}
				explicitLabels = append(explicitLabels, prefix+m.num+m.unit+" tokens")
			}
		}
		if !explicitHit && (hasCompactTokenMatch(line) || (strings.Contains(line, "⛁") && strings.Contains(line, "│"))) {
			var parts []string
			for _, m := range findStatusbarTokenMatches(line) {
				if n, ok := parseTokenCount(m.num, m.unit); ok {
					counts = append(counts, n)
					parts = append(parts, m.arrow+m.num+m.unit)
				}
			}
			if len(parts) > 0 {
				compactLabels = append(compactLabels, strings.Join(parts, " "))
			}
		}
	}

	label := ""
	if len(explicitLabels) > 0 {
		seen := make(map[string]bool, len(explicitLabels))
		uniq := make([]string, 0, len(explicitLabels))
		for _, l := range explicitLabels {
			if !seen[l] {
				seen[l] = true
				uniq = append(uniq, l)
			}
		}
		label = strings.Join(uniq, ", ")
	} else if len(compactLabels) > 0 {
		label = compactLabels[len(compactLabels)-1]
	}
	return counts, label
}

// ExtractStreamTokensCompact returns a compact stream token string such as "18.4k" or "".
func ExtractStreamTokensCompact(activeLines, footerLines []string) string {
	var explicitDown, explicitAny, compactDown, compactAny []string
	allLines := make([]string, 0, len(activeLines)+len(footerLines))
	allLines = append(allLines, activeLines...)
	allLines = append(allLines, footerLines...)

	for _, line := range allLines {
		for _, m := range findExplicitTokenMatches(line) {
			tok := m.num + m.unit
			explicitAny = append(explicitAny, tok)
			if m.arrow == "↓" {
				explicitDown = append(explicitDown, tok)
			}
		}
		if hasCompactTokenMatch(line) || (strings.Contains(line, "⛁") && strings.Contains(line, "│")) {
			for _, m := range findStatusbarTokenMatches(line) {
				tok := m.num + m.unit
				compactAny = append(compactAny, tok)
				if m.arrow == "↓" {
					compactDown = append(compactDown, tok)
				}
			}
		}
	}

	if len(explicitDown) > 0 {
		return explicitDown[len(explicitDown)-1]
	}
	if len(explicitAny) > 0 {
		return explicitAny[len(explicitAny)-1]
	}
	if len(compactDown) > 0 {
		return compactDown[len(compactDown)-1]
	}
	if len(compactAny) > 0 {
		return compactAny[len(compactAny)-1]
	}
	return ""
}

func findPromptBox(lines []string) *promptBox {
	var ruleIdxs []int
	for i, line := range lines {
		if promptRuleRe.MatchString(line) {
			ruleIdxs = append(ruleIdxs, i)
		}
	}
	if len(ruleIdxs) < 2 || len(lines)-1-ruleIdxs[len(ruleIdxs)-1] > 3 {
		return nil
	}
	footer := strings.Join(lines[ruleIdxs[len(ruleIdxs)-1]+1:], "\n")
	topI, botI := ruleIdxs[len(ruleIdxs)-2], ruleIdxs[len(ruleIdxs)-1]
	boxLines := append([]string(nil), lines[topI+1:botI]...)
	if len(boxLines) > 0 {
		allBg := true
		for _, l := range boxLines {
			if !promptBgTaskRe.MatchString(l) {
				allBg = false
				break
			}
		}
		if allBg {
			if len(ruleIdxs) >= 3 {
				topI, botI = ruleIdxs[len(ruleIdxs)-3], ruleIdxs[len(ruleIdxs)-2]
				boxLines = append([]string(nil), lines[topI+1:botI]...)
			} else {
				return nil
			}
		}
	}
	if len(boxLines) == 0 {
		return nil
	}
	return &promptBox{topIdx: topI, boxLines: boxLines, footer: footer}
}

func isIndentedStepContinuation(lines []string, idx int) bool {
	if idx <= 0 || !strings.HasPrefix(lines[idx], "    ") {
		return false
	}
	if dialogFooterRe.MatchString(lines[idx]) || numberedOptRe.MatchString(lines[idx]) || arrowOptRe.MatchString(lines[idx]) {
		return false
	}
	for back := idx - 1; back >= 0 && idx-back <= 4; back-- {
		if promptSpinnerSubRe.MatchString(lines[back]) || promptSpinnerCheckRe.MatchString(lines[back]) || promptStepItemRe.MatchString(lines[back]) {
			return true
		}
		if !strings.HasPrefix(lines[back], "    ") {
			return false
		}
	}
	return false
}

func spinnerAbove(lines []string, topI int) bool {
	k := topI - 1
	skipped := 0
	for k >= 0 && skipped < 20 && (promptSpinnerSubRe.MatchString(lines[k]) ||
		promptSpinnerCheckRe.MatchString(lines[k]) ||
		promptStepItemRe.MatchString(lines[k]) ||
		promptSpinnerMoreRe.MatchString(lines[k]) ||
		ctrlBBgRe.MatchString(lines[k]) ||
		isIndentedStepContinuation(lines, k)) {
		k--
		skipped++
	}
	return k >= 0 && promptSpinnerRe.MatchString(lines[k])
}

func busyAbove(lines []string, topI int) bool {
	if spinnerAbove(lines, topI) {
		return true
	}
	k := topI - 1
	skipped := 0
	for k >= 0 && skipped < 4 && (peekNoiseRe.MatchString(strings.TrimSpace(lines[k])) ||
		spinnerTipRe.MatchString(lines[k]) ||
		chromeLineRe.MatchString(lines[k]) ||
		promptBannerLineRe.MatchString(lines[k])) {
		k--
		skipped++
	}
	if k < 0 {
		return false
	}
	line := lines[k]
	prev := ""
	if k > 0 {
		prev = lines[k-1]
	}
	return isSpinnerLine(line) ||
		isRetryLine(line, prev) ||
		ctrlBBgRe.MatchString(line) ||
		toolSubRunningRe.MatchString(line) ||
		toolSpinnerRunningRe.MatchString(line)
}

func interruptedAbove(aboveLines []string) bool {
	k := len(aboveLines) - 1
	for k >= 0 && (peekNoiseRe.MatchString(strings.TrimSpace(aboveLines[k])) ||
		spinnerTipRe.MatchString(aboveLines[k]) ||
		chromeLineRe.MatchString(aboveLines[k]) ||
		promptBannerLineRe.MatchString(aboveLines[k])) {
		k--
	}
	return k >= 0 && interruptedRe.MatchString(aboveLines[k])
}

func detectScreenTool(above, statusTail, footerLines []string, hasLLMSpinner bool) string {
	for _, line := range footerLines {
		if m := agyBgStripRe.FindStringSubmatch(line); m != nil {
			cmd := strings.TrimSpace(m[1])
			if cmd != "" && !watchCmdRe.MatchString(cmd) {
				return truncateRunes(cmd, 80)
			}
			continue
		}
		if m := footerBgToolRe.FindString(line); m != "" {
			return m
		}
	}

	enrichWithHeader := func(matchedLine string, region []string, idx int) string {
		if toolSubRunningRe.MatchString(matchedLine) ||
			ctrlBBgRe.MatchString(matchedLine) ||
			toolRunningCmdRe.MatchString(matchedLine) {
			minBack := idx - 4
			if minBack < -1 {
				minBack = -1
			}
			for back := idx - 1; back > minBack; back-- {
				if hm := toolHeaderRe.FindStringSubmatch(region[back]); hm != nil {
					return truncateRunes(strings.TrimSpace(hm[1]), 80)
				}
				if toolBulletPrefixRe.MatchString(region[back]) {
					cleaned := leadBulletRe.ReplaceAllString(region[back], "")
					cleaned = ctrlOExpandRe.ReplaceAllString(cleaned, "")
					return truncateRunes(strings.TrimSpace(cleaned), 80)
				}
			}
		}
		return truncateRunes(strings.TrimSpace(matchedLine), 80)
	}

	baseOffset := len(above) - len(statusTail)
	for i, line := range statusTail {
		if spinnerTipRe.MatchString(line) {
			continue
		}
		if ctrlBBgRe.MatchString(line) || toolSubRunningRe.MatchString(line) || toolSpinnerRunningRe.MatchString(line) {
			return enrichWithHeader(line, above, baseOffset+i)
		}
	}

	if hasLLMSpinner {
		return ""
	}

	start := len(above) - 6
	if start < 0 {
		start = 0
	}
	for i := start; i < len(above); i++ {
		line := above[i]
		if spinnerTipRe.MatchString(line) {
			continue
		}
		if ctrlBBgRe.MatchString(line) || toolSubRunningRe.MatchString(line) || toolSpinnerRunningRe.MatchString(line) {
			return enrichWithHeader(line, above, i)
		}
	}
	return ""
}

func stripPromptGhostFromANSILine(ansiLine, glyph string) string {
	runs := promptGhostRuns(ansiLine)
	var plainBuilder strings.Builder
	for _, r := range runs {
		plainBuilder.WriteString(r.Text)
	}
	plain := plainBuilder.String()
	pos := strings.Index(plain, glyph)
	if pos < 0 {
		var out strings.Builder
		for _, r := range runs {
			if !r.IsDim {
				out.WriteString(r.Text)
			}
		}
		return out.String()
	}
	skip := pos + len(glyph)
	var out strings.Builder
	consumed := 0
	for _, r := range runs {
		text := r.Text
		if consumed+len(text) <= skip {
			consumed += len(text)
			continue
		}
		if consumed < skip {
			text = text[skip-consumed:]
			consumed = skip
		} else {
			consumed += len(text)
		}
		if !r.IsDim {
			out.WriteString(text)
		}
	}
	return out.String()
}

func nonGhostText(ansiLine string) string {
	var b strings.Builder
	for _, r := range promptGhostRuns(ansiLine) {
		if !r.IsDim {
			b.WriteString(r.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

func extractUserDraft(rawANSILines, plainLines []string, engine string, box *promptBox) (bool, string) {
	eng := strings.ToLower(engine)
	if eng == "" {
		eng = "claude"
	}

	if box != nil {
		ansiBox := rawANSILines[box.topIdx+1 : box.topIdx+1+len(box.boxLines)]
		firstPlain := box.boxLines[0]
		if strings.HasPrefix(firstPlain, "❯") {
			firstTyped := strings.TrimSpace(stripPromptGhostFromANSILine(ansiBox[0], "❯"))
			var parts []string
			if firstTyped != "" {
				parts = append(parts, firstTyped)
			}
			for _, l := range ansiBox[1:] {
				if p := nonGhostText(l); p != "" {
					parts = append(parts, p)
				}
			}
			draft := strings.TrimSpace(strings.Join(parts, "\n"))
			return draft != "", draft
		}
		if strings.HasPrefix(firstPlain, ">") {
			firstTyped := strings.TrimSpace(stripPromptGhostFromANSILine(ansiBox[0], ">"))
			var parts []string
			if firstTyped != "" {
				parts = append(parts, firstTyped)
			}
			for _, l := range ansiBox[1:] {
				if p := nonGhostText(l); p != "" {
					parts = append(parts, p)
				}
			}
			joined := strings.TrimSpace(strings.Join(parts, " "))
			if joined == "" || agyPlaceholderRe.MatchString(joined) {
				return false, ""
			}
			draft := strings.TrimSpace(strings.Join(parts, "\n"))
			return true, draft
		}
		return false, ""
	}

	if len(plainLines) == 0 {
		return false, ""
	}

	tailStart := len(plainLines) - 4
	if tailStart < 0 {
		tailStart = 0
	}
	for idx := len(plainLines) - 1; idx >= tailStart; idx-- {
		pl := plainLines[idx]
		al := rawANSILines[idx]
		stripped := lstrip(pl)

		if strings.HasPrefix(stripped, "›") && (eng == "codex" || eng == "claude" || eng == "agy" || eng == "cursor") {
			typed := strings.TrimSpace(stripPromptGhostFromANSILine(al, "›"))
			if typed == "" || codexPlaceholderRe.MatchString(typed) {
				return false, ""
			}
			return true, typed
		}
		if strings.HasPrefix(stripped, "→") {
			typed := stripPromptGhostFromANSILine(al, "→")
			typed = strings.TrimSpace(cursorInlineHintRe.ReplaceAllString(typed, ""))
			if typed == "" || cursorPlaceholderRe.MatchString(typed) {
				return false, ""
			}
			return true, typed
		}
		if idx == len(plainLines)-1 && strings.HasPrefix(stripped, "❯") {
			typed := strings.TrimSpace(stripPromptGhostFromANSILine(al, "❯"))
			return typed != "", typed
		}
		if idx == len(plainLines)-1 && strings.HasPrefix(stripped, ">") && interruptedAbove(plainLines[:len(plainLines)-1]) {
			typed := strings.TrimSpace(stripPromptGhostFromANSILine(al, ">"))
			if typed == "" || agyPlaceholderRe.MatchString(typed) {
				return false, ""
			}
			return true, typed
		}
	}
	return false, ""
}

func boxHasUserDraft(boxLines []string) bool {
	if len(boxLines) == 0 {
		return false
	}
	first := boxLines[0]
	if strings.HasPrefix(first, "❯") {
		rest := strings.TrimPrefix(first, "❯")
		return len(boxLines) > 1 || strings.TrimSpace(rest) != ""
	}
	if strings.HasPrefix(first, ">") {
		rest := strings.TrimPrefix(first, ">")
		if len(boxLines) == 1 && strings.TrimSpace(rest) == "" {
			return false
		}
		parts := make([]string, 0, len(boxLines))
		parts = append(parts, strings.TrimSpace(rest))
		for _, l := range boxLines[1:] {
			parts = append(parts, strings.TrimSpace(l))
		}
		joined := strings.TrimSpace(strings.Join(parts, " "))
		return !agyPlaceholderRe.MatchString(joined)
	}
	return false
}

// AnalyzeStallScreen performs pure stall-detection screen analysis.
func AnalyzeStallScreen(screen string) StallAnalysis {
	var rawLines []string
	for _, l := range splitLines(screen) {
		p := rstrip(StripANSI(l))
		if strings.TrimSpace(p) != "" {
			rawLines = append(rawLines, p)
		}
	}
	if len(rawLines) == 0 {
		return StallAnalysis{PaneTokens: []int{}}
	}

	box := findPromptBox(rawLines)
	var above, footerLines []string
	hasUserDraft := false
	if box != nil {
		above = append([]string(nil), rawLines[:box.topIdx]...)
		for _, l := range rawLines[box.topIdx:] {
			if !peekNoiseRe.MatchString(strings.TrimSpace(l)) {
				footerLines = append(footerLines, l)
			}
		}
		hasUserDraft = boxHasUserDraft(box.boxLines)
	} else {
		above = append([]string(nil), rawLines...)
		for len(above) > 0 && (peekNoiseRe.MatchString(strings.TrimSpace(above[len(above)-1])) || chromeLineRe.MatchString(above[len(above)-1])) {
			footerLines = append([]string{above[len(above)-1]}, footerLines...)
			above = above[:len(above)-1]
		}
	}

	tailStart := len(above)
	for tailStart > 0 {
		idx := tailStart - 1
		line := above[idx]
		prev := ""
		if idx > 0 {
			prev = above[idx-1]
		}
		if peekNoiseRe.MatchString(strings.TrimSpace(line)) ||
			spinnerTipRe.MatchString(line) ||
			ctrlBBgRe.MatchString(line) ||
			chromeLineRe.MatchString(line) ||
			isSpinnerLine(line) ||
			isRetryLine(line, prev) {
			tailStart = idx
		} else {
			break
		}
	}
	bodyLines := above[:tailStart]
	statusTail := above[tailStart:]

	retryLine := ""
	retryWindow := sliceTail(above, 6)
	for i := len(retryWindow) - 1; i >= 0; i-- {
		prev := ""
		if i > 0 {
			prev = retryWindow[i-1]
		}
		if isRetryLine(retryWindow[i], prev) {
			retryLine = truncateRunes(strings.TrimSpace(retryWindow[i]), 200)
			break
		}
	}

	llmSpinner := false
	for _, l := range statusTail {
		if isSpinnerLine(l) && !toolSpinnerRunningRe.MatchString(l) && !isRetryLine(l, "") {
			llmSpinner = true
			break
		}
	}
	screenTool := detectScreenTool(above, statusTail, footerLines, llmSpinner)
	tokenActive := statusTail
	if len(tokenActive) == 0 {
		tokenActive = sliceTail(above, 4)
	}
	paneTokens, paneTokensLabel := ExtractPaneTokens(tokenActive, footerLines)

	var substantive []string
	for i, line := range bodyLines {
		if peekNoiseRe.MatchString(strings.TrimSpace(line)) || chromeLineRe.MatchString(line) || spinnerTipRe.MatchString(line) {
			continue
		}
		prev := ""
		if i > 0 {
			prev = bodyLines[i-1]
		}
		if isRetryLine(line, prev) || apiErrorTransientRe.MatchString(line) {
			continue
		}
		substantive = append(substantive, normalizeSubstantiveLine(line))
	}
	sum := md5.Sum([]byte(strings.Join(substantive, "\n")))
	bodyHash := hex.EncodeToString(sum[:])

	var peekCandidates []string
	for _, l := range above {
		st := strings.TrimSpace(l)
		if !peekNoiseRe.MatchString(st) && !spinnerTipRe.MatchString(l) && !chromeLineRe.MatchString(l) {
			peekCandidates = append(peekCandidates, st)
		}
	}
	peekTail := strings.Join(sliceTail(peekCandidates, 5), "\n")

	return StallAnalysis{
		BodyHash:        bodyHash,
		PaneTokens:      paneTokens,
		PaneTokensLabel: paneTokensLabel,
		RetryLine:       retryLine,
		ScreenTool:      screenTool,
		LLMSpinner:      llmSpinner,
		PeekTail:        peekTail,
		HasUserDraft:    hasUserDraft,
	}
}

// ExtractCleanBodyBlocks extracts denoised conversation/tool body blocks from a capture-pane snapshot.
func ExtractCleanBodyBlocks(ansiJoinedText, engine string) []BodyBlock {
	if ansiJoinedText == "" {
		return []BodyBlock{}
	}
	splitRaw := splitLines(ansiJoinedText)
	rawPlainLines := make([]string, len(splitRaw))
	var nonEmptyIndices []int
	for i, l := range splitRaw {
		p := rstrip(StripANSI(l))
		rawPlainLines[i] = p
		if strings.TrimSpace(p) != "" {
			nonEmptyIndices = append(nonEmptyIndices, i)
		}
	}
	if len(nonEmptyIndices) == 0 {
		return []BodyBlock{}
	}

	compactLines := make([]string, len(nonEmptyIndices))
	for i, idx := range nonEmptyIndices {
		compactLines[i] = rawPlainLines[idx]
	}
	box := findPromptBox(compactLines)
	var region []string
	if box != nil {
		cutRawIdx := nonEmptyIndices[box.topIdx]
		region = append([]string(nil), rawPlainLines[:cutRawIdx]...)
	} else {
		region = append([]string(nil), rawPlainLines...)
		for len(region) > 0 {
			last := region[len(region)-1]
			if strings.TrimSpace(last) == "" ||
				peekNoiseRe.MatchString(strings.TrimSpace(last)) ||
				chromeLineRe.MatchString(last) ||
				hasAnyPrefix(lstrip(last), "→", "›") {
				region = region[:len(region)-1]
			} else {
				break
			}
		}
	}

	for len(region) > 0 {
		last := region[len(region)-1]
		if strings.TrimSpace(last) == "" {
			region = region[:len(region)-1]
			continue
		}
		prev := ""
		if len(region) >= 2 {
			prev = region[len(region)-2]
		}
		if peekNoiseRe.MatchString(strings.TrimSpace(last)) ||
			spinnerTipRe.MatchString(last) ||
			ctrlBBgRe.MatchString(last) ||
			chromeLineRe.MatchString(last) ||
			isSpinnerLine(last) ||
			isRetryLine(last, prev) {
			region = region[:len(region)-1]
		} else {
			break
		}
	}

	start := 0
	for start < len(region) {
		s := strings.TrimSpace(region[start])
		if s == "" ||
			peekNoiseRe.MatchString(s) ||
			boxBorderRe.MatchString(s) ||
			boxFramedBannerRe.MatchString(region[start]) ||
			promptBannerLineRe.MatchString(region[start]) ||
			topBannerRe.MatchString(region[start]) {
			start++
		} else {
			break
		}
	}
	region = region[start:]

	eng := strings.ToLower(engine)
	if eng == "" {
		eng = "claude"
	}
	blocks := make([]BodyBlock, 0)
	curRole := ""
	curTool := ""
	var curLines []string
	inCodeFence := false

	flush := func() {
		if curRole == "" || len(curLines) == 0 {
			curRole, curTool, curLines = "", "", nil
			return
		}
		text := strings.TrimSpace(strings.Join(curLines, "\n"))
		if text != "" {
			blk := BodyBlock{Role: curRole, Text: text}
			if curRole == "tool" && curTool != "" {
				blk.Tool = curTool
			}
			blocks = append(blocks, blk)
		}
		curRole, curTool, curLines = "", "", nil
	}

	for _, line := range region {
		stripped := strings.TrimSpace(line)
		if strings.HasPrefix(stripped, "```") {
			inCodeFence = !inCodeFence
			if curRole == "" {
				curRole = "assistant"
			}
			curLines = append(curLines, rstrip(line))
			continue
		}
		if inCodeFence {
			curLines = append(curLines, rstrip(line))
			continue
		}
		if stripped == "" {
			if curRole == "assistant" && len(curLines) > 0 {
				flush()
			}
			continue
		}
		if peekNoiseRe.MatchString(stripped) ||
			boxBorderRe.MatchString(stripped) ||
			spinnerTipRe.MatchString(line) ||
			chromeLineRe.MatchString(line) ||
			promptBannerLineRe.MatchString(line) ||
			isSpinnerLine(line) {
			continue
		}

		if um := userTurnRe.FindStringSubmatch(line); um != nil && !(strings.HasPrefix(stripped, ">") && curRole == "assistant") {
			flush()
			curRole = "user"
			curLines = []string{strings.TrimSpace(um[1])}
			flush()
			continue
		}

		toolHM := toolHeaderRe.FindStringSubmatch(line)
		cursorTM := eng == "cursor" && cursorToolRe.MatchString(line)
		if toolHM != nil || cursorTM {
			flush()
			curRole = "tool"
			if toolHM != nil {
				hdr := strings.TrimSpace(toolHM[1])
				toolName := strings.SplitN(hdr, "(", 2)[0]
				toolName = strings.SplitN(toolName, " ", 2)[0]
				curTool = toolName
				curLines = []string{hdr}
			} else {
				curTool = strings.SplitN(stripped, " ", 2)[0]
				curLines = []string{stripped}
			}
			continue
		}

		if curRole == "tool" && (promptSpinnerSubRe.MatchString(line) || strings.HasPrefix(line, "    ")) {
			sub := rstrip(subPrefixRe.ReplaceAllString(line, ""))
			if sub != "" {
				curLines = append(curLines, sub)
			}
			continue
		}

		if am := assistantBulletRe.FindStringSubmatch(line); am != nil {
			if curRole != "assistant" {
				flush()
				curRole = "assistant"
			}
			curLines = append(curLines, rstrip(am[1]))
			continue
		}

		if curRole != "assistant" {
			flush()
			curRole = "assistant"
		}
		curLines = append(curLines, stripped)
	}
	flush()
	return blocks
}

// Projector is a stateless projector mapping capture-pane -p -e -J output into State.
type Projector struct{}

// NewProjector returns a new stateless TUI Projector.
func NewProjector() *Projector {
	return &Projector{}
}

// Project maps a capture-pane -p -e -J snapshot into the unified State struct.
func (p *Projector) Project(ansiJoinedText, engine string) State {
	eng := strings.ToLower(engine)
	if eng == "" {
		eng = "claude"
	}

	rawLinesAll := splitLines(ansiJoinedText)
	ansiLines := make([]string, 0, len(rawLinesAll))
	plainLines := make([]string, 0, len(rawLinesAll))
	for _, raw := range rawLinesAll {
		plain := rstrip(StripANSI(raw))
		if strings.TrimSpace(plain) != "" {
			ansiLines = append(ansiLines, rstrip(raw))
			plainLines = append(plainLines, plain)
		}
	}

	if len(plainLines) == 0 {
		return State{Status: "idle"}
	}

	box := findPromptBox(plainLines)
	var above, footerLines []string
	footerStr := ""
	if box != nil {
		above = plainLines[:box.topIdx]
		footerStr = box.footer
		for _, l := range plainLines[box.topIdx:] {
			if !peekNoiseRe.MatchString(strings.TrimSpace(l)) {
				footerLines = append(footerLines, l)
			}
		}
	} else {
		above = append([]string(nil), plainLines...)
		for len(above) > 0 && (peekNoiseRe.MatchString(strings.TrimSpace(above[len(above)-1])) || chromeLineRe.MatchString(above[len(above)-1])) {
			footerLines = append([]string{above[len(above)-1]}, footerLines...)
			above = above[:len(above)-1]
		}
		footerStr = strings.Join(footerLines, "\n")
	}

	tailStart := len(above)
	for tailStart > 0 {
		idx := tailStart - 1
		line := above[idx]
		prev := ""
		if idx > 0 {
			prev = above[idx-1]
		}
		if peekNoiseRe.MatchString(strings.TrimSpace(line)) ||
			spinnerTipRe.MatchString(line) ||
			ctrlBBgRe.MatchString(line) ||
			chromeLineRe.MatchString(line) ||
			isSpinnerLine(line) ||
			isRetryLine(line, prev) {
			tailStart = idx
		} else {
			break
		}
	}
	statusTail := above[tailStart:]

	promptDialog := detectPromptDialog(plainLines, box)

	retryLine := ""
	retryWindow := sliceTail(above, 6)
	for i := len(retryWindow) - 1; i >= 0; i-- {
		prev := ""
		if i > 0 {
			prev = retryWindow[i-1]
		}
		if isRetryLine(retryWindow[i], prev) {
			retryLine = truncateRunes(strings.TrimSpace(retryWindow[i]), 200)
			break
		}
	}

	var spinnerCandidates []string
	llmSpinner := false
	for _, l := range statusTail {
		if isSpinnerLine(l) && !isRetryLine(l, "") {
			spinnerCandidates = append(spinnerCandidates, strings.TrimSpace(l))
			if !toolSpinnerRunningRe.MatchString(l) {
				llmSpinner = true
			}
		}
	}
	activeTool := detectScreenTool(above, statusTail, footerLines, llmSpinner)

	tokenActive := statusTail
	if len(tokenActive) == 0 {
		tokenActive = sliceTail(above, 4)
	}
	streamTokens := ExtractStreamTokensCompact(tokenActive, footerLines)

	hasUserDraft := false
	userDraftText := ""
	if promptDialog == nil {
		hasUserDraft, userDraftText = extractUserDraft(ansiLines, plainLines, eng, box)
	}

	busyFooter := promptBusyFooterRe.MatchString(footerStr)
	status := "idle"
	spinnerText := ""
	switch {
	case promptDialog != nil:
		status = "waiting_permission"
	case retryLine != "":
		status = "api_retry"
		spinnerText = retryLine
	case activeTool != "":
		status = "tool_running"
		if len(spinnerCandidates) > 0 {
			spinnerText = spinnerCandidates[len(spinnerCandidates)-1]
		} else {
			spinnerText = activeTool
		}
	case llmSpinner || busyFooter || (box != nil && busyAbove(plainLines, box.topIdx)):
		status = "thinking"
		if len(spinnerCandidates) > 0 {
			spinnerText = spinnerCandidates[len(spinnerCandidates)-1]
		}
	case interruptedAbove(above):
		status = "interrupted"
	default:
		status = "idle"
	}

	return State{
		Status:        status,
		SpinnerText:   spinnerText,
		ActiveTool:    activeTool,
		StreamTokens:  streamTokens,
		HasUserDraft:  hasUserDraft,
		UserDraftText: userDraftText,
		PromptDialog:  promptDialog,
	}
}

// AnalyzeStall delegates to AnalyzeStallScreen.
func (p *Projector) AnalyzeStall(screen string) StallAnalysis {
	return AnalyzeStallScreen(screen)
}

// ExtractCleanBodyBlocks delegates to ExtractCleanBodyBlocks.
func (p *Projector) ExtractCleanBodyBlocks(ansiJoinedText, engine string) []BodyBlock {
	return ExtractCleanBodyBlocks(ansiJoinedText, engine)
}
