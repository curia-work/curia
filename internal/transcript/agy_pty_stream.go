package transcript

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/curia-work/curia/internal/tui"
	"github.com/curia-work/curia/internal/util"
)

// AgyLiveStreamOptions carries optional transcript context to improve round
// anchoring and suppress already-persisted assistant text during live preview.
type AgyLiveStreamOptions struct {
	// LastUserText is the latest persisted user message (optional anchor hint).
	LastUserText string
	// LastAssistantText is the latest persisted assistant reply text in transcript.jsonl.
	LastAssistantText string
	// RoundDone indicates transcript.jsonl already recorded the final PLANNER_RESPONSE
	// for the current round, so live preview must be empty.
	RoundDone bool
}

var (
	// Only Unicode box-drawing rules represent TUI prompt box borders; ASCII
	// separators like "----------" or "==========" are valid Markdown/prose content.
	agyStreamRuleRe = regexp.MustCompile(`^\s*[─━═┄┈╌╍⎯]{10,}\s*$`)
	agyStreamBoxRe  = regexp.MustCompile(`^\s*[╭╮╰╯┌┐└┘├┤┬┴┼│─━═┃▀▄█▌▐░▒▓\s]+$`)

	agyStreamBannerLineRe = regexp.MustCompile(
		`(?i)^\s*(?:` +
			`Antigravity(?:\s+CLI)?\s+v?\d+(?:\.\d+)*` +
			`|Welcome\s+to\s+Antigravity\b` +
			`|(?:Signed|Logged)\s+in\s+as\s+\S+` +
			`|Account\s*:\s*\S+` +
			`|Workspace\s*:\s*\S+` +
			`|Directory\s*:\s*\S+` +
			`|Model\s*:\s*(?:Gemini|Claude|Orchestrator|GPT|Gemma)\b` +
			`|/help\s+for\s+(?:commands|shortcuts)` +
			`|Tip\s*:` +
			`|[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}` +
			`)`,
	)

	agyStreamFooterChromeRe = regexp.MustCompile(
		`(?i)^\s*(?:` +
			`\?\s*for\s+shortcuts` +
			`|(?:esc|ctrl\+c)\s+to\s+(?:cancel|interrupt|stop|exit)` +
			`|shift\+tab\s+to\s+cycle` +
			`|\(?ctrl\+b\s+to\s+(?:run\s+in\s+)?background\)?` +
			`|Tip\s*:` +
			`|[⎿└├]\s*Tip\s*:` +
			`|Interrupted\s*·\s*What\s+should\s+(?:Antigravity(?:\s+CLI)?|Claude|Codex|Cursor|Agent)\s+do\s+instead\?` +
			`|[⎿└├]\s*Interrupted\b` +
			`|⏵⏵\s*(?:bypass\s+permissions|auto\s+mode|accept\s+edits|plan\s+mode)` +
			`|Auto\s+mode\s*:` +
			`)`,
	)

	// Status bar line 1:
	//   "auto · Gemini 4 Neon (High) │ ctx 34% │ ⛁ 85%"
	//   "Gemini Neon · high · 1 task · /tasks"
	//   "Gemini 4 Neon (Medium) · 2 tasks · /tasks"
	agyStreamStatusL1Re = regexp.MustCompile(
		`(?i)^\s*(?:` +
			`(?:auto|plan|normal|ask|edit|yolo)\s*·\s*.+` +
			`|(?:Gemini|Claude|Orchestrator|GPT|Gemma)\b[^│\n]{0,80}(?:·\s*(?:low|medium|high|xhigh|default|\d+\s+tasks?|/tasks)\b|│\s*ctx\s+\d+(?:\.\d+)?%)` +
			`|.*│\s*ctx\s+\d+(?:\.\d+)?%` +
			`|ctx\s+\d+(?:\.\d+)?%(?:\s*│.*)?$` +
			`|⛁\s*\d+(?:\.\d+)?%(?:\s*│.*)?$` +
			`|⚠\d+(?:\.\d+)?[kM]?\s+/compact` +
			`|.*\b\d+\s+tasks?\s*·\s*/tasks\b` +
			`)`,
	)

	// Status bar line 2:
	//   "5h ▰▰▰▰▰▰▱▱ 71% ⟳3h19m │ 7d ▰▰▰▰▰▱▱▱ 58% ⟳6d12h │ ↑121.6k ↓18.4k ⛁677.3k │ $0.71"
	agyStreamStatusL2Re = regexp.MustCompile(
		`(?i)^\s*(?:` +
			`(?:5h|7d|(?:gemini|3p)-[a-z0-9_.-]+)\s+(?:[▰▱]+\s*)?\d+(?:\.\d+)?%` +
			`|(?:5h|7d)\s+[▰▱]{2,}` +
			`|↑\s*\d+(?:\.\d+)?[kKmMbB]?\s+↓\s*\d+(?:\.\d+)?[kKmMbB]?` +
			`|\$\d+\.\d{2}(?:\s*│|$)` +
			`)`,
	)

	agyStreamPromptPlaceholderRe = regexp.MustCompile(
		`(?i)^\s*[>❯›]\s*(?:$|(?:Auto|Plan|Normal|Ask|Edit|Yolo)\s+mode\s*:.*|Type\s+a\s+message.*|Send\s+a\s+message.*|Ask\s+anything.*)`,
	)

	// Braille and CLI spinner lines (e.g. ⠋ Thinking..., ⣾ Running command..., ⣯ Generating...).
	agyStreamBrailleSpinnerRe = regexp.MustCompile(`^\s*[⠀-⣿]+\s+\S`)
	agyStreamOtherSpinnerRe   = regexp.MustCompile(
		`(?i)^\s*[✻✶✳✢·✽∗✦✧✺✹✸✷◐◑◒◓]\s+` +
			`(?:Thinking|Generating|Running|Reading|Writing|Editing|Searching|Planning|Working|Waiting|Reasoning|Connecting|Analyzing|Executing|Loading|Retrying|Reconnecting)\b`,
	)

	// Thought collapse lines: "○ Thought for 3s", "● Thought for 1m 12s", "Thought for 2s"
	agyStreamThoughtRe = regexp.MustCompile(
		`(?i)^\s*(?:[○◦●⏺•◉◌]\s+)?Thought\s+for\s+(?:\d+\s*[hms]\s*)+(?:\(.*\))?\s*$`,
	)

	// Tool call summary lines:
	//   ● Ran (go test ./...)
	//   ● Ran shell command ...
	//   ● Explored 3 files
	//   ● Read(internal/daemon/daemon.go)
	//   ● Bash(git status)
	//   ● Edited internal/daemon/daemon.go
	//   ● Updated steps
	//   ● [22:56:16] curia watch running
	agyStreamToolHeaderRe = regexp.MustCompile(
		`^\s*[●⏺•◉○✓✔✗✘]\s+(?:` +
			`[A-Za-z][A-Za-z0-9_.:-]*\([^)]*\)(?:\s*(?:\(ctrl\+o to expand\)|\(.*\)|\d+(?:\.\d+)?m?s))*\s*$` +
			`|(?:Ran|Running|Executing|Reading|Editing|Writing|Searching|Listing|Checking|Fetching|Calling|Launching|Spawning|Waiting\s+for)\b` +
			`|Explored\s+(?:\d+\s+|\S+(?:/\S+|\.\w+))` +
			`|(?:Read|Edit|Edited|Write|Wrote|Created|Deleted|Removed)\s+(?:` + "`" + `?[\w.~/@-]+[/.][\w.~/@:-]*` + "`" + `?|\d+\s+files?)\b` +
			`|Updated\s+(?:steps|plan|todos?|task\s+list|` + "`" + `?[\w.~/@-]+[/.][\w.~/@:-]*` + "`" + `?)\b` +
			`|(?:Bash|Grep|Glob|WebSearch|WebFetch)\s+\S` +
			`|\[\d{2}:\d{2}:\d{2}\]\s+` +
			`)`,
	)

	// Tool sub-output & step checklist tree lines:
	//   ⎿  ● Step 1
	//   ⎿  ✓ Read file
	//   ⎿  ○ Pending
	//   └ 180 lines
	// Note: require whitespace after └/├ so Unicode box-drawing table borders
	// like "├───┼───┤" or "└───┴───┘" are not treated as tool tree lines.
	agyStreamTreeSubRe      = regexp.MustCompile(`^\s*(?:⎿|[└├]\s+)`)
	agyStreamChecklistRowRe = regexp.MustCompile(`^\s{1,8}[✓✔●○◐◯✗✘⊘▸▹]\s+\S`)
	agyStreamBgTaskLineRe   = regexp.MustCompile(`^\s*[●⏺]\s+\[\d{2}:\d{2}:\d{2}\]\s+`)

	// User turn line in transcript area: "> prompt text" or "❯ prompt text" or "› prompt text"
	agyStreamUserLineRe     = regexp.MustCompile(`^ {0,2}([>❯›])\s+(.+)$`)
	agyStreamGHAlertRe      = regexp.MustCompile(`^\s*>\s*\[!(?:NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]`)
	agyStreamCalloutQuoteRe = regexp.MustCompile(`(?i)^\s*>\s*(?:\*\*)?(?:Note|Tip|Warning|Important|Caution|注意|提示|警告)(?:\*\*)?\s*[:：]`)

	// Assistant bullet prefix for prose lines (e.g. "● 已完成分析" or "✦ Here is...")
	agyStreamAssistantGlyphRe = regexp.MustCompile(`^ {0,2}[●⏺✦]\s+`)

	// Markdown structural line starts that must never be soft-wrap joined onto previous line.
	agyStreamMarkdownStructRe = regexp.MustCompile(
		`^(?:` +
			`#{1,6}\s+` +
			`|(?:[-*+•]\s+|\d+[.)]\s+)` +
			`|>\s*` +
			`|\|` +
			`|(?:` + "```" + `|~~~)` +
			`|(?:---+|\*\*\*+|___+)\s*$` +
			`)`,
	)
	agyStreamListItemRe = regexp.MustCompile(`^(?:\s*)(?:[-*+•]\s+|\d+[.)]\s+)`)

	// Fallback permission / confirmation dialog cues in case a partial dialog lacks standard footer.
	agyStreamDialogCueRe = regexp.MustCompile(
		`(?i)(?:Do you want to proceed\?|Allow once|Allow always|Always allow|Approve tool call|Overwrite file\?|Run (?:shell )?command\?|Do you trust|Accessing workspace:|Enter to confirm|Esc to cancel.*Enter to|↑/↓\s*Navigate)`,
	)
	agyStreamDialogOptionRe = regexp.MustCompile(`(?i)^\s*(?:[>❯›▸]\s*)?(?:\d+\.\s+)?(?:Yes|No|Allow|Deny|Reject|Approve|Cancel|Once|Always)\b`)
)

// ExtractAgyLiveStreamText extracts the currently streaming assistant reply text
// from a raw tmux capture-pane snapshot of an `agy` CLI session, stripping ANSI
// sequences and filtering all TUI chrome, spinners, tool summaries, step trees,
// welcome banners, and interactive dialogs.
func ExtractAgyLiveStreamText(screen string) string {
	return ExtractAgyLiveStreamTextWithOptions(screen, AgyLiveStreamOptions{})
}

type agyScreenLine struct {
	raw   string
	plain string
}

func splitAgyScreenLines(screen string) []agyScreenLine {
	rawLines := util.SplitLines(screen)
	out := make([]agyScreenLine, len(rawLines))
	for i, l := range rawLines {
		out[i] = agyScreenLine{
			raw:   l,
			plain: strings.TrimRight(tui.StripANSI(l), " \t\r"),
		}
	}
	return out
}

// HasNewerAgyUserTurn reports whether the captured screen contains a newer user
// prompt line after the persisted lastUserText (indicating a new round whose
// USER_INPUT has not flushed to transcript.jsonl yet).
func HasNewerAgyUserTurn(screen, lastUserText string) bool {
	normLastUser := normalizeStreamCompare(lastUserText)
	if normLastUser == "" || strings.TrimSpace(screen) == "" {
		return false
	}
	region := trimAgyBottomChrome(splitAgyScreenLines(screen))
	if len(region) == 0 {
		return false
	}
	region = trimAgyTopBanner(region)
	if len(region) == 0 {
		return false
	}
	candidates := extractAgyUserCandidates(region, normLastUser)
	if len(candidates) == 0 {
		return false
	}
	matchedCandIdx := findMatchingUserCandidate(candidates, normLastUser)
	if matchedCandIdx >= 0 {
		return matchedCandIdx < len(candidates)-1
	}
	// If lastUserText scrolled off viewport, only treat an unmistakable styled or
	// non-'>' prompt as a newer user turn (never plain '>' Markdown blockquotes).
	for i := len(candidates) - 1; i >= 0; i-- {
		if candidates[i].glyph != ">" || candidates[i].styledAsUser {
			return true
		}
	}
	return false
}

// ExtractAgyLiveStreamTextWithOptions extracts the live streaming assistant reply
// text using optional transcript context for round anchoring and deduplication
// against already-persisted assistant turns.
func ExtractAgyLiveStreamTextWithOptions(screen string, opts AgyLiveStreamOptions) string {
	if opts.RoundDone || strings.TrimSpace(screen) == "" {
		return ""
	}

	// 1. Never stream interactive permission / trust / question dialog text as assistant prose.
	projState := tui.NewProjector().Project(screen, "agy")
	if projState.PromptDialog != nil || projState.Status == "waiting_permission" || projState.Status == "interrupted" {
		return ""
	}

	screenLines := splitAgyScreenLines(screen)

	// 2. Cut off bottom TUI chrome (prompt box, status bars, shortcuts, spinners, tips).
	region := trimAgyBottomChrome(screenLines)
	if len(region) == 0 {
		return ""
	}

	// Secondary dialog guard for compact/partial permission modals without a full footer.
	if looksLikeAgyPermissionModal(region) {
		return ""
	}

	// 3. Strip top welcome banner (ASCII logo, Antigravity CLI version, account email).
	region = trimAgyTopBanner(region)
	if len(region) == 0 {
		return ""
	}

	// 4. Slice to the current round AFTER the last user input line (`> ...`).
	region, newerTurnDetected := sliceAfterLastAgyUserTurn(region, opts.LastUserText)
	if len(region) == 0 {
		return ""
	}

	// 5. Filter out thought summaries, tool call headers, step trees, inline spinners, and chrome.
	bodyLines := filterAgyRoundNoise(region)
	if len(bodyLines) == 0 {
		return ""
	}

	// 6. Unwrap terminal soft-wrapped prose lines while preserving paragraphs and code blocks.
	candidate := unwrapAgySoftLines(bodyLines)
	if candidate == "" {
		return ""
	}

	// 7. Deduplicate against already-persisted assistant text so old replies or newly flushed
	//    PLANNER_RESPONSE turns never produce duplicate preview ghosts. Skip when a newer
	//    unpersisted user turn was detected so stale previous-round assistant text never
	//    swallows the new round's reply.
	if !newerTurnDetected && strings.TrimSpace(opts.LastAssistantText) != "" {
		candidate = DeduplicateAgyLiveStreamText(candidate, opts.LastAssistantText)
	}
	return candidate
}

func isAgyChromeLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	if agyStreamRuleRe.MatchString(line) ||
		agyStreamFooterChromeRe.MatchString(line) ||
		agyStreamStatusL1Re.MatchString(line) ||
		agyStreamStatusL2Re.MatchString(line) ||
		agyStreamBgTaskLineRe.MatchString(line) {
		return true
	}
	return false
}

func isAgySpinnerLine(line string) bool {
	return agyStreamBrailleSpinnerRe.MatchString(line) || agyStreamOtherSpinnerRe.MatchString(line)
}

func isAgyPromptBoxInterior(lines []agyScreenLine, nonEmptyIdx []int, topPos, botPos int) bool {
	span := botPos - topPos
	if span <= 0 || span > 6 {
		return false
	}
	if span == 1 {
		// Empty box between two Unicode rules: accept only if footer/chrome follows.
		for k := botPos + 1; k < len(nonEmptyIdx); k++ {
			l := lines[nonEmptyIdx[k]].plain
			if isAgyChromeLine(l) || agyStreamPromptPlaceholderRe.MatchString(l) || isAgySpinnerLine(l) {
				return true
			}
		}
		return false
	}
	for k := topPos + 1; k < botPos; k++ {
		l := lines[nonEmptyIdx[k]].plain
		if agyStreamPromptPlaceholderRe.MatchString(l) ||
			agyStreamUserLineRe.MatchString(l) ||
			agyStreamBgTaskLineRe.MatchString(l) {
			return true
		}
	}
	return false
}

// trimAgyBottomChrome removes the bottom prompt box, status bars, shortcut hints,
// background task strips, and trailing spinners/tips above the prompt box.
func trimAgyBottomChrome(lines []agyScreenLine) []agyScreenLine {
	// Locate Unicode horizontal rule indices among non-empty lines to detect framed prompt box.
	var nonEmptyIdx []int
	var rulePositions []int // indices into nonEmptyIdx
	for i, l := range lines {
		if strings.TrimSpace(l.plain) == "" {
			continue
		}
		if agyStreamRuleRe.MatchString(l.plain) {
			rulePositions = append(rulePositions, len(nonEmptyIdx))
		}
		nonEmptyIdx = append(nonEmptyIdx, i)
	}
	if len(nonEmptyIdx) == 0 {
		return nil
	}

	end := len(lines)

	// If there is a bottom prompt box framed by Unicode box-drawing rules (within the last
	// 5 non-empty lines) and its interior contains a prompt or background-task strip,
	// slice off everything starting at the top rule of that prompt box.
	framedCut := false
	if len(rulePositions) >= 2 {
		lastRulePos := rulePositions[len(rulePositions)-1]
		if len(nonEmptyIdx)-1-lastRulePos <= 5 {
			topPos := rulePositions[len(rulePositions)-2]
			botPos := lastRulePos
			// Handle an optional background-task strip right below the prompt box:
			//   ───────
			//   > ...
			//   ───────
			//   ● [22:56:16] curia watch running
			//   ───────
			bgMatched := false
			if len(rulePositions) >= 3 && botPos-topPos <= 3 && botPos-topPos >= 2 {
				allBg := true
				for k := topPos + 1; k < botPos; k++ {
					if !agyStreamBgTaskLineRe.MatchString(lines[nonEmptyIdx[k]].plain) {
						allBg = false
						break
					}
				}
				if allBg {
					bgMatched = true
					botPos = topPos
					topPos = rulePositions[len(rulePositions)-3]
				}
			}
			if isAgyPromptBoxInterior(lines, nonEmptyIdx, topPos, botPos) {
				end = nonEmptyIdx[topPos]
				framedCut = true
			} else if bgMatched {
				// Even if the box above wasn't a prompt box, cut the background-task strip itself.
				end = nonEmptyIdx[botPos]
				framedCut = true
			}
		}
	}
	if !framedCut && len(rulePositions) >= 1 {
		// Single divider rule near the bottom with only prompt/status/chrome below it.
		lastRulePos := rulePositions[len(rulePositions)-1]
		if len(nonEmptyIdx)-1-lastRulePos <= 5 && lastRulePos < len(nonEmptyIdx)-1 {
			belowAllChrome := true
			for k := lastRulePos + 1; k < len(nonEmptyIdx); k++ {
				l := lines[nonEmptyIdx[k]].plain
				if !isAgyChromeLine(l) && !agyStreamPromptPlaceholderRe.MatchString(l) && !isAgySpinnerLine(l) {
					belowAllChrome = false
					break
				}
			}
			if belowAllChrome {
				end = nonEmptyIdx[lastRulePos]
			}
		}
	}

	region := lines[:end]

	// Strip trailing chrome, prompt placeholders, spinners, tips, and rules from the bottom.
	for len(region) > 0 {
		last := region[len(region)-1].plain
		trimmed := strings.TrimSpace(last)
		if trimmed == "" ||
			isAgyChromeLine(last) ||
			isAgySpinnerLine(last) ||
			agyStreamPromptPlaceholderRe.MatchString(last) ||
			agyStreamThoughtRe.MatchString(last) {
			region = region[:len(region)-1]
			continue
		}
		break
	}
	return region
}

func looksLikeAgyPermissionModal(lines []agyScreenLine) bool {
	// Inspect the trailing 12 non-empty lines for a modal confirmation prompt.
	var tail []string
	for i := len(lines) - 1; i >= 0 && len(tail) < 12; i-- {
		if strings.TrimSpace(lines[i].plain) != "" {
			tail = append(tail, lines[i].plain)
		}
	}
	if len(tail) == 0 {
		return false
	}
	hasCue := false
	optCount := 0
	for _, l := range tail {
		if agyStreamDialogCueRe.MatchString(l) {
			hasCue = true
		}
		if agyStreamDialogOptionRe.MatchString(l) {
			optCount++
		}
	}
	return hasCue && optCount >= 2
}

func isAgyBannerLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	if agyStreamBoxRe.MatchString(line) || agyStreamRuleRe.MatchString(line) {
		return true
	}
	// Box-framed banner rows like "│ Antigravity CLI 0.5.0 │" or "┃ ..."
	if (strings.HasPrefix(trimmed, "│") && strings.HasSuffix(trimmed, "│")) ||
		strings.HasPrefix(trimmed, "┃") ||
		(strings.HasPrefix(trimmed, "╭") && strings.HasSuffix(trimmed, "╮")) ||
		(strings.HasPrefix(trimmed, "╰") && strings.HasSuffix(trimmed, "╯")) {
		return true
	}
	if agyStreamBannerLineRe.MatchString(line) {
		return true
	}
	// Pure ASCII-art logo lines (e.g., "  / _ \  / _` | | | |", " / ___ \| (_| | |_| |").
	if isASCIIArtLogoLine(trimmed) {
		return true
	}
	return false
}

func isASCIIArtLogoLine(trimmed string) bool {
	if len(trimmed) < 6 {
		return false
	}
	artChars := 0
	alphaNum := 0
	for _, r := range trimmed {
		switch r {
		case '/', '\\', '_', '|', '-', '`', '\'', '.', ',', '(', ')', '<', '>', '=', '+', '*', '^', '~', ' ':
			artChars++
		default:
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				alphaNum++
			}
		}
	}
	return alphaNum == 0 && artChars == utf8.RuneCountInString(trimmed)
}

func trimAgyTopBanner(lines []agyScreenLine) []agyScreenLine {
	start := 0
	for start < len(lines) {
		l := lines[start].plain
		// Stop immediately when we hit a user prompt, tool header, or thought line.
		if agyStreamUserLineRe.MatchString(l) || agyStreamToolHeaderRe.MatchString(l) || agyStreamThoughtRe.MatchString(l) {
			break
		}
		if isAgyBannerLine(l) {
			start++
			continue
		}
		break
	}
	return lines[start:]
}

type agyUserCandidate struct {
	idx           int
	glyph         string
	text          string
	styledAsUser  bool
	styledAsQuote bool
}

// classifyAgyPromptLineANSI inspects ANSI SGR escape codes preceding the prompt glyph
// (`>`, `❯`, `›`) to distinguish styled user prompt rows (background fill, bold, accent
// foreground) from muted/italic/gray Markdown blockquotes.
func classifyAgyPromptLineANSI(raw string) (styledAsUser, styledAsQuote bool) {
	if !strings.Contains(raw, "\x1b[") {
		return false, false
	}
	hasBg := false
	hasAccentFg := false
	hasBold := false
	hasDim := false
	hasItalic := false
	hasGrayFg := false

	parseNum := func(s string) int {
		v := 0
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c < '0' || c > '9' {
				return -1
			}
			v = v*10 + int(c-'0')
		}
		return v
	}

	i := 0
	for i < len(raw) {
		if raw[i] == '\x1b' && i+1 < len(raw) && raw[i+1] == '[' {
			j := i + 2
			for j < len(raw) && ((raw[j] >= '0' && raw[j] <= '9') || raw[j] == ';') {
				j++
			}
			if j < len(raw) {
				if raw[j] == 'm' {
					paramStr := raw[i+2 : j]
					if paramStr == "" {
						hasBg, hasAccentFg, hasBold, hasDim, hasItalic, hasGrayFg = false, false, false, false, false, false
					} else {
						parts := strings.Split(paramStr, ";")
						for k := 0; k < len(parts); k++ {
							code := parseNum(parts[k])
							switch {
							case code == 0:
								hasBg, hasAccentFg, hasBold, hasDim, hasItalic, hasGrayFg = false, false, false, false, false, false
							case code == 1:
								hasBold = true
							case code == 2:
								hasDim = true
							case code == 3:
								hasItalic = true
							case code == 22:
								hasBold, hasDim = false, false
							case code == 23:
								hasItalic = false
							case (code >= 40 && code <= 47) || (code >= 100 && code <= 107):
								hasBg = true
							case code == 49:
								hasBg = false
							case code == 48:
								hasBg = true
								if k+1 < len(parts) && parts[k+1] == "5" {
									k += 2
								} else if k+1 < len(parts) && parts[k+1] == "2" {
									k += 4
								}
							case code == 90:
								hasGrayFg = true
							case (code >= 31 && code <= 36) || (code >= 91 && code <= 97):
								hasAccentFg = true
							case code == 39:
								hasAccentFg, hasGrayFg = false, false
							case code == 38:
								if k+2 < len(parts) && parts[k+1] == "5" {
									n := parseNum(parts[k+2])
									if n == 8 || (n >= 238 && n <= 250) {
										hasGrayFg = true
									} else if n >= 0 {
										hasAccentFg = true
									}
									k += 2
								} else if k+4 < len(parts) && parts[k+1] == "2" {
									r := parseNum(parts[k+2])
									g := parseNum(parts[k+3])
									b := parseNum(parts[k+4])
									diffRG := r - g
									if diffRG < 0 {
										diffRG = -diffRG
									}
									diffGB := g - b
									if diffGB < 0 {
										diffGB = -diffGB
									}
									if diffRG < 12 && diffGB < 12 && r < 180 {
										hasGrayFg = true
									} else {
										hasAccentFg = true
									}
									k += 4
								}
							}
						}
					}
				}
				i = j + 1
				continue
			}
			break
		}
		if raw[i] == ' ' {
			i++
			continue
		}
		// Reached the first visible rune (the prompt glyph).
		break
	}

	styledAsUser = hasBg || (!hasDim && !hasItalic && (hasAccentFg || hasBold))
	styledAsQuote = !styledAsUser && (hasDim || hasItalic || hasGrayFg)
	return styledAsUser, styledAsQuote
}

func candidateMatchesLastUser(candText, normLastUser string) bool {
	if normLastUser == "" {
		return false
	}
	normCand := normalizeStreamCompare(candText)
	if normCand == "" {
		return false
	}
	return strings.HasPrefix(normLastUser, normCand) || strings.HasPrefix(normCand, normLastUser)
}

func findMatchingUserCandidate(candidates []agyUserCandidate, normLastUser string) int {
	if normLastUser == "" {
		return -1
	}
	for i := len(candidates) - 1; i >= 0; i-- {
		if candidateMatchesLastUser(candidates[i].text, normLastUser) {
			return i
		}
	}
	return -1
}

func prevNonEmptyLine(lines []agyScreenLine, idx int) (string, bool) {
	for i := idx - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i].plain) != "" {
			return lines[i].plain, true
		}
	}
	return "", false
}

func extractAgyUserCandidates(lines []agyScreenLine, normLastUser string) []agyUserCandidate {
	var rawCands []agyUserCandidate
	inCodeFence := false
	hasStyledUserPrompt := false

	for i, line := range lines {
		trimmed := strings.TrimSpace(line.plain)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inCodeFence = !inCodeFence
			continue
		}
		if inCodeFence {
			continue
		}
		m := agyStreamUserLineRe.FindStringSubmatch(line.plain)
		if m == nil {
			continue
		}
		glyph := m[1]
		body := strings.TrimSpace(m[2])
		if body == "" {
			continue
		}
		styledAsUser, styledAsQuote := classifyAgyPromptLineANSI(line.raw)
		if styledAsUser {
			hasStyledUserPrompt = true
		}
		rawCands = append(rawCands, agyUserCandidate{
			idx:           i,
			glyph:         glyph,
			text:          body,
			styledAsUser:  styledAsUser,
			styledAsQuote: styledAsQuote,
		})
	}

	candidates := make([]agyUserCandidate, 0, len(rawCands))
	for _, c := range rawCands {
		matchesLast := candidateMatchesLastUser(c.text, normLastUser)
		if c.glyph == ">" && !matchesLast {
			plain := lines[c.idx].plain
			if agyStreamGHAlertRe.MatchString(plain) ||
				agyStreamCalloutQuoteRe.MatchString(plain) ||
				strings.HasPrefix(c.text, ">") {
				continue
			}
			if c.styledAsQuote {
				continue
			}
			// If the terminal renders user prompts with ANSI styling, an unstyled `> ` is a blockquote.
			if hasStyledUserPrompt && !c.styledAsUser {
				continue
			}
			// Consecutive `> ` lines belong to a multi-line Markdown blockquote, not a user turn.
			if c.idx > 0 && strings.HasPrefix(strings.TrimSpace(lines[c.idx-1].plain), ">") {
				continue
			}
			if !c.styledAsUser && c.idx+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[c.idx+1].plain), ">") {
				continue
			}
			// Indented `  > ` under a list item or indented prose is a nested blockquote.
			if strings.HasPrefix(plain, "  ") {
				if prev, ok := prevNonEmptyLine(lines, c.idx); ok &&
					(agyStreamListItemRe.MatchString(prev) || strings.HasPrefix(prev, "  ")) {
					continue
				}
			}
			// Plain `> ` introduced by a colon-terminated lead-in line ("引用如下：\n\n> ...") is a blockquote.
			if !c.styledAsUser {
				if prev, ok := prevNonEmptyLine(lines, c.idx); ok {
					prevTrim := strings.TrimSpace(prev)
					if strings.HasSuffix(prevTrim, ":") || strings.HasSuffix(prevTrim, "：") {
						continue
					}
				}
			}
		}
		candidates = append(candidates, c)
	}
	return candidates
}

func isAgyUserSkipStopLine(plain string) bool {
	return agyStreamThoughtRe.MatchString(plain) ||
		agyStreamToolHeaderRe.MatchString(plain) ||
		agyStreamTreeSubRe.MatchString(plain) ||
		isAgySpinnerLine(plain) ||
		agyStreamAssistantGlyphRe.MatchString(plain)
}

func consumeSequentialUserLine(remaining, line string) (rest string, ok bool) {
	normLine := normalizeStreamCompare(line)
	if normLine == "" {
		return remaining, false
	}
	if strings.HasPrefix(remaining, normLine) {
		return strings.TrimSpace(remaining[len(normLine):]), true
	}
	// Handle Ink TUI rendering Markdown bullets (`- item`, `* item`, `+ item`) as `• item` or `- item`.
	for _, pfx := range []string{"• ", "- ", "+ "} {
		if strings.HasPrefix(normLine, pfx) {
			body := strings.TrimSpace(normLine[len(pfx):])
			if body == "" {
				continue
			}
			for _, remPfx := range []string{"- ", "+ ", "• ", ""} {
				cand := remPfx + body
				if strings.HasPrefix(remaining, cand) {
					return strings.TrimSpace(remaining[len(cand):]), true
				}
			}
		}
	}
	return remaining, false
}

func sliceAfterLastAgyUserTurn(lines []agyScreenLine, lastUserText string) ([]agyScreenLine, bool) {
	normLastUser := normalizeStreamCompare(lastUserText)
	candidates := extractAgyUserCandidates(lines, normLastUser)
	if len(candidates) == 0 {
		return lines, false
	}

	anchorCandIdx := -1
	newerTurnDetected := false

	if normLastUser != "" {
		matchedCandIdx := findMatchingUserCandidate(candidates, normLastUser)
		if matchedCandIdx >= 0 {
			if matchedCandIdx < len(candidates)-1 {
				// Never jump backwards over a newer user prompt line to match a stale lastUserText.
				anchorCandIdx = len(candidates) - 1
				newerTurnDetected = true
			} else {
				anchorCandIdx = matchedCandIdx
			}
		} else {
			// lastUserText scrolled off the viewport: NEVER fall back to a plain `> ` quote line
			// inside assistant output. Only anchor if:
			//  1. An unambiguous styled or non-'>' prompt exists on screen, OR
			//  2. The sole candidate is a plain `> ` at the very top of the transcript region
			//     with no preceding assistant lines (e.g. a fresh/unpersisted user turn).
			for i := len(candidates) - 1; i >= 0; i-- {
				if candidates[i].glyph != ">" || candidates[i].styledAsUser {
					anchorCandIdx = i
					newerTurnDetected = true
					break
				}
			}
			if anchorCandIdx < 0 && len(candidates) == 1 {
				if _, hasPrev := prevNonEmptyLine(lines, candidates[0].idx); !hasPrev {
					anchorCandIdx = 0
					newerTurnDetected = true
				}
			}
			if anchorCandIdx < 0 {
				return lines, false
			}
		}
	} else {
		anchorCandIdx = len(candidates) - 1
	}

	anchor := candidates[anchorCandIdx]
	pos := anchor.idx + 1

	// When we matched the persisted user prompt, sequentially consume all remaining lines
	// of a multi-line user input (allowing blank lines and Markdown headings/lists) until
	// the full prompt is consumed or a thought/tool/spinner/non-matching line is reached.
	if normLastUser != "" && !newerTurnDetected {
		remaining := normLastUser
		normFirst := normalizeStreamCompare(anchor.text)
		if normFirst != "" && strings.HasPrefix(remaining, normFirst) {
			remaining = strings.TrimSpace(remaining[len(normFirst):])
		} else {
			remaining = ""
		}

		for pos < len(lines) && remaining != "" {
			l := lines[pos].plain
			trimmed := strings.TrimSpace(l)
			if trimmed == "" {
				// Peek ahead across blank line(s) to see if more of the multi-line user prompt follows.
				nextIdx := pos + 1
				for nextIdx < len(lines) && strings.TrimSpace(lines[nextIdx].plain) == "" {
					nextIdx++
				}
				if nextIdx >= len(lines) {
					pos++
					break
				}
				nextPlain := lines[nextIdx].plain
				if isAgyUserSkipStopLine(nextPlain) {
					pos++
					break
				}
				if _, ok := consumeSequentialUserLine(remaining, strings.TrimSpace(nextPlain)); ok {
					pos = nextIdx
					continue
				}
				pos++
				break
			}
			if isAgyUserSkipStopLine(l) {
				break
			}
			// Pure delimiter lines (e.g. ``` or ***) normalize to "" because * and ` are stripped;
			// skip them only if a following line still matches remaining user prompt text.
			if normalizeStreamCompare(trimmed) == "" {
				nextIdx := pos + 1
				for nextIdx < len(lines) && strings.TrimSpace(lines[nextIdx].plain) == "" {
					nextIdx++
				}
				if nextIdx < len(lines) && !isAgyUserSkipStopLine(lines[nextIdx].plain) {
					if _, ok := consumeSequentialUserLine(remaining, strings.TrimSpace(lines[nextIdx].plain)); ok {
						pos++
						continue
					}
				}
				break
			}
			nextRem, ok := consumeSequentialUserLine(remaining, trimmed)
			if !ok {
				break
			}
			remaining = nextRem
			pos++
		}
		if pos < len(lines) && strings.TrimSpace(lines[pos].plain) == "" {
			pos++
		}
		return lines[pos:], false
	}

	// Without matching lastUserText: only skip indented soft-wrapped continuation lines
	// immediately following a long single-paragraph prompt line.
	userLineWidth := visibleCellWidth(lines[anchor.idx].plain)
	for pos < len(lines) {
		l := lines[pos].plain
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			pos++
			break
		}
		if isAgyUserSkipStopLine(l) ||
			agyStreamMarkdownStructRe.MatchString(trimmed) ||
			agyStreamUserLineRe.MatchString(l) {
			break
		}
		if userLineWidth >= 50 && strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "    ") {
			userLineWidth = visibleCellWidth(l)
			pos++
			continue
		}
		break
	}
	return lines[pos:], newerTurnDetected
}

func filterAgyRoundNoise(lines []agyScreenLine) []string {
	out := make([]string, 0, len(lines))
	inCodeFence := false
	inToolBlock := false

	for _, sl := range lines {
		line := sl.plain
		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inToolBlock = false
			inCodeFence = !inCodeFence
			out = append(out, line)
			continue
		}
		if inCodeFence {
			out = append(out, line)
			continue
		}

		if trimmed == "" {
			inToolBlock = false
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			continue
		}

		if isAgyChromeLine(line) || isAgySpinnerLine(line) {
			continue
		}

		if agyStreamThoughtRe.MatchString(line) {
			inToolBlock = false
			continue
		}

		if agyStreamToolHeaderRe.MatchString(line) {
			inToolBlock = true
			continue
		}

		if agyStreamTreeSubRe.MatchString(line) {
			inToolBlock = true
			continue
		}

		if agyStreamChecklistRowRe.MatchString(line) {
			inToolBlock = true
			continue
		}

		if inToolBlock {
			// Indented output/continuation lines belonging to the active tool summary block.
			if strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "\t") {
				continue
			}
			inToolBlock = false
		}

		// Strip leading assistant bullet glyph ("● ", "⏺ ", "✦ ") on prose lines.
		cleaned := line
		if agyStreamAssistantGlyphRe.MatchString(cleaned) {
			cleaned = agyStreamAssistantGlyphRe.ReplaceAllString(cleaned, "")
		}
		out = append(out, cleaned)
	}

	// Trim leading & trailing empty lines.
	for len(out) > 0 && strings.TrimSpace(out[0]) == "" {
		out = out[1:]
	}
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	return out
}

func unwrapAgySoftLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	out := make([]string, 0, len(lines))
	inCodeFence := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inCodeFence = !inCodeFence
			out = append(out, line)
			continue
		}
		if inCodeFence {
			out = append(out, line)
			continue
		}
		if trimmed == "" {
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			continue
		}

		// Normalize bare 2-space layout margin used by Ink TUI for prose while keeping list/code indents.
		normLine := line
		if strings.HasPrefix(normLine, "  ") && !strings.HasPrefix(normLine, "    ") && !agyStreamListItemRe.MatchString(normLine) {
			// Only de-indent if previous line wasn't a list item awaiting a wrapped continuation.
			if len(out) == 0 || out[len(out)-1] == "" || !agyStreamListItemRe.MatchString(out[len(out)-1]) {
				normLine = strings.TrimPrefix(normLine, "  ")
			}
		}

		if len(out) > 0 && out[len(out)-1] != "" && shouldJoinSoftWrappedLines(out[len(out)-1], normLine) {
			out[len(out)-1] = joinWrappedText(out[len(out)-1], strings.TrimSpace(normLine))
			continue
		}
		out = append(out, strings.TrimRight(normLine, " \t"))
	}

	return strings.TrimSpace(strings.Join(out, "\n"))
}

func isTableOrBoxLine(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "|") || strings.Contains(trimmed, " | ") {
		return true
	}
	if strings.ContainsAny(trimmed, "│┃║┌┐└┘├┤┬┴┼╭╮╰╯╔╗╚╝╠╣╦╩╬") {
		return true
	}
	return agyStreamRuleRe.MatchString(trimmed)
}

func shouldJoinSoftWrappedLines(prev, next string) bool {
	prevTrim := strings.TrimSpace(prev)
	nextTrim := strings.TrimSpace(next)
	if prevTrim == "" || nextTrim == "" {
		return false
	}
	// Never join 4-space or Tab indented code blocks onto preceding lines.
	if strings.HasPrefix(next, "    ") || strings.HasPrefix(next, "\t") {
		return false
	}
	// Never join headings, blockquotes, tables, box-drawing rows, code fences, or horizontal rules.
	if agyStreamMarkdownStructRe.MatchString(nextTrim) {
		return false
	}
	if strings.HasPrefix(prevTrim, "#") || strings.HasPrefix(prevTrim, ">") {
		return false
	}
	if isTableOrBoxLine(prevTrim) || isTableOrBoxLine(nextTrim) {
		return false
	}
	// Wrapped continuation of a list item: only 2-space indent (exclude 4-space / Tab code blocks).
	if agyStreamListItemRe.MatchString(prev) &&
		strings.HasPrefix(next, "  ") &&
		!strings.HasPrefix(next, "   ") {
		return true
	}
	// Join terminal soft-wrapped prose lines near typical column wrap width (>= 52 cells).
	if visibleCellWidth(prevTrim) >= 52 {
		lastR, _ := utf8.DecodeLastRuneInString(prevTrim)
		if lastR != ':' && lastR != '：' {
			return true
		}
	}
	return false
}

func joinWrappedText(prev, next string) string {
	p := strings.TrimRight(prev, " \t")
	n := strings.TrimLeft(next, " \t")
	if p == "" {
		return n
	}
	if n == "" {
		return p
	}
	lastR, _ := utf8.DecodeLastRuneInString(p)
	firstR, _ := utf8.DecodeRuneInString(n)
	if isStreamCJKRune(lastR) && isStreamCJKRune(firstR) {
		return p + n
	}
	if isStreamCJKRune(lastR) && isStreamCJKPunct(firstR) {
		return p + n
	}
	if isStreamCJKPunct(lastR) && isStreamCJKRune(firstR) {
		return p + n
	}
	return p + " " + n
}

func isStreamCJKRune(r rune) bool {
	return (r >= 0x3400 && r <= 0x9FFF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0x3000 && r <= 0x303F) ||
		(r >= 0xFF00 && r <= 0xFFEF)
}

func isStreamCJKPunct(r rune) bool {
	switch r {
	case '，', '。', '！', '？', '、', '；', '：', '（', '）', '【', '】', '《', '》', '“', '”', '‘', '’', '—', '…':
		return true
	default:
		return false
	}
}

func visibleCellWidth(s string) int {
	w := 0
	for _, r := range s {
		if isStreamCJKRune(r) || (r >= 0x1100 && r <= 0x115F) || (r >= 0x2E80 && r <= 0xA4CF) || (r >= 0xAC00 && r <= 0xD7A3) {
			w += 2
		} else {
			w++
		}
	}
	return w
}

func normalizeStreamCompare(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		// Ignore light markdown emphasis characters that agy TUI renders as ANSI bold/italic.
		if r == '*' || r == '`' {
			continue
		}
		b.WriteRune(unicode.ToLower(r))
		lastSpace = false
	}
	return strings.TrimSpace(b.String())
}

// AgyLiveStreamContextFromTurns extracts round anchoring and tail-assistant
// deduplication text from a session's persisted turns.
//
// lastUserText is always the latest user turn's text (if any).
// lastAssistantText is populated ONLY when the latest dialogue turn is an
// assistant turn (so an already-persisted reply or intermediate step text is
// never re-emitted as live preview, while a brand-new user turn whose reply
// has not landed yet can stream freely even if it repeats a short phrase).
func AgyLiveStreamContextFromTurns(turns []Turn) (lastUserText, lastAssistantText string) {
	joinTurnText := func(t Turn) string {
		var parts []string
		for _, b := range t.Blocks {
			if b.Type == "tool_group" || b.Type == "report" {
				continue
			}
			if s := strings.TrimSpace(b.RawMarkdown); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n\n"))
	}

	foundTailDialogue := false
	for i := len(turns) - 1; i >= 0; i-- {
		t := turns[i]
		if t.Role == "system" {
			continue
		}
		if !foundTailDialogue {
			foundTailDialogue = true
			if t.Role == "assistant" {
				lastAssistantText = joinTurnText(t)
			}
		}
		if t.Role == "user" {
			lastUserText = joinTurnText(t)
			break
		}
	}
	return lastUserText, lastAssistantText
}

const minAnchoredDedupRunes = 24

func isNormalizedStreamCoveredByPersisted(normCand, normPers string) bool {
	if normCand == "" || normPers == "" {
		return false
	}
	if normCand == normPers {
		return true
	}
	if utf8.RuneCountInString(normCand) >= minAnchoredDedupRunes {
		if strings.HasPrefix(normPers, normCand) || strings.HasSuffix(normPers, normCand) {
			return true
		}
	}
	return false
}

// DeduplicateAgyLiveStreamText suppresses candidate preview text that is already
// persisted in the latest assistant turn (or strips an already-persisted leading
// prefix from multi-step rounds so only newly streaming text is returned).
func DeduplicateAgyLiveStreamText(candidate, persisted string) string {
	normCand := normalizeStreamCompare(candidate)
	normPers := normalizeStreamCompare(persisted)
	if normCand == "" {
		return ""
	}
	if normPers == "" {
		return candidate
	}
	if isNormalizedStreamCoveredByPersisted(normCand, normPers) {
		return ""
	}
	// Multi-step turn: if screen still shows earlier persisted assistant prose followed by
	// newly streaming text, strip the persisted leading lines and return only the new suffix.
	if strings.HasPrefix(normCand, normPers) {
		candLines := strings.Split(candidate, "\n")
		var acc strings.Builder
		for i, line := range candLines {
			if acc.Len() > 0 {
				acc.WriteByte('\n')
			}
			acc.WriteString(line)
			normAcc := normalizeStreamCompare(acc.String())
			if normAcc == normPers {
				return strings.TrimSpace(strings.Join(candLines[i+1:], "\n"))
			}
			if len(normAcc) > len(normPers) {
				break
			}
		}
	}
	return candidate
}

var (
	agyToolLineLeadRe    = regexp.MustCompile(`^\s*([●⏺•◉○✓✔✗✘])\s+(.+?)\s*$`)
	agyToolCallParenRe   = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_.:-]*)\s*\((.*)\)(?:\s*(?:\(ctrl\+o to expand\)|\(.*\)|\d+(?:\.\d+)?m?s))*\s*$`)
	agyToolVerbSpaceRe   = regexp.MustCompile(`^(?i)(Ran|Running|Executing|Read|Reading|Write|Wrote|Writing|Created|Edit|Edited|Editing|Searching|Listing|Checking|Fetching|Explored|Updated|Bash|Grep|Glob|WebSearch|WebFetch)\s+(.+?)\s*$`)
	agyToolRunningSubRe  = regexp.MustCompile(`(?i)\b(?:Running|Executing|Reading|Writing|Editing|Searching|Fetching|Loading|Waiting)\b|\.{3}\s*$`)
	agyToolDurationSufRe = regexp.MustCompile(`\s*(?:\(ctrl\+o to expand\)|\d+(?:\.\d+)?m?s)\s*$`)
)

func parseAgyLiveToolLine(line string) (ToolCall, bool) {
	if !agyStreamToolHeaderRe.MatchString(line) || agyStreamBgTaskLineRe.MatchString(line) {
		return ToolCall{}, false
	}
	lm := agyToolLineLeadRe.FindStringSubmatch(line)
	if lm == nil {
		return ToolCall{}, false
	}
	glyph := lm[1]
	rest := strings.TrimSpace(agyToolDurationSufRe.ReplaceAllString(lm[2], ""))
	if rest == "" {
		return ToolCall{}, false
	}

	toolName := ""
	args := map[string]any{}

	if pm := agyToolCallParenRe.FindStringSubmatch(rest); pm != nil {
		head := strings.TrimSpace(pm[1])
		inner := strings.TrimSpace(pm[2])
		switch strings.ToLower(head) {
		case "ran", "running", "executing", "bash", "shell", "run_command", "exec_command":
			toolName = "run_command"
			args["CommandLine"] = inner
		case "read", "reading", "read_file", "view_file":
			toolName = "read_file"
			args["Path"] = strings.Trim(inner, "`\"'")
		case "write", "wrote", "writing", "write_file", "create_file":
			toolName = "write_file"
			args["Path"] = strings.Trim(inner, "`\"'")
		case "edit", "edited", "editing", "edit_file":
			toolName = "edit_file"
			args["Path"] = strings.Trim(inner, "`\"'")
		case "grep", "grep_search":
			toolName = "grep"
			args["pattern"] = inner
		case "glob", "find_by_name":
			toolName = "glob"
			args["pattern"] = inner
		case "websearch", "web_search", "search_web", "search":
			toolName = "search_web"
			args["query"] = inner
		case "webfetch", "web_fetch":
			toolName = "webfetch"
			args["url"] = inner
		default:
			toolName = head
			if inner != "" {
				args["detail"] = inner
			}
		}
	} else if vm := agyToolVerbSpaceRe.FindStringSubmatch(rest); vm != nil {
		verb := strings.ToLower(strings.TrimSpace(vm[1]))
		arg := strings.TrimSpace(vm[2])
		arg = strings.TrimPrefix(arg, "shell command ")
		arg = strings.TrimPrefix(arg, "command ")
		switch verb {
		case "ran", "running", "executing", "bash":
			toolName = "run_command"
			if strings.HasPrefix(arg, "(") && strings.HasSuffix(arg, ")") && len(arg) >= 2 {
				arg = strings.TrimSpace(arg[1 : len(arg)-1])
			}
			args["CommandLine"] = arg
		case "read", "reading":
			toolName = "read_file"
			args["Path"] = strings.Trim(arg, "`\"'")
		case "write", "wrote", "writing", "created":
			toolName = "write_file"
			args["Path"] = strings.Trim(arg, "`\"'")
		case "edit", "edited", "editing":
			toolName = "edit_file"
			args["Path"] = strings.Trim(arg, "`\"'")
		case "grep":
			toolName = "grep"
			args["pattern"] = arg
		case "glob", "explored", "listing":
			toolName = "glob"
			args["pattern"] = arg
		case "searching", "websearch":
			toolName = "search_web"
			args["query"] = arg
		case "fetching", "webfetch":
			toolName = "webfetch"
			args["url"] = arg
		case "updated":
			if strings.HasPrefix(strings.ToLower(arg), "step") || strings.HasPrefix(strings.ToLower(arg), "plan") || strings.HasPrefix(strings.ToLower(arg), "todo") {
				toolName = "update_steps"
				args["description"] = rest
			} else {
				toolName = "edit_file"
				args["Path"] = strings.Trim(arg, "`\"'")
			}
		default:
			toolName = verb
			args["detail"] = arg
		}
	} else {
		return ToolCall{}, false
	}

	if toolName == "" {
		return ToolCall{}, false
	}
	preview := BuildToolPreview(toolName, args)
	status := "DONE"
	isError := false
	switch glyph {
	case "✗", "✘":
		status = "ERROR"
		isError = true
	case "○":
		status = "RUNNING"
	}
	return ToolCall{
		Name:       toolName,
		Args:       nil, // Never expose raw unredacted PTY args over WS/HTTP JSON; preview fields carry sanitized metadata.
		Purpose:    preview.Purpose,
		Summary:    preview.Summary,
		Command:    preview.Command,
		Detail:     preview.Detail,
		TargetPath: preview.TargetPath,
		Status:     status,
		IsError:    isError,
	}, true
}

// ExtractAgyLiveStreamToolsWithOptions extracts active/in-progress tool calls from
// the current round of a raw agy tmux capture-pane snapshot, applying the same
// redaction, truncation, and structured preview logic as JSONL transcript parsing.
func ExtractAgyLiveStreamToolsWithOptions(screen string, opts AgyLiveStreamOptions) []ToolCall {
	if opts.RoundDone || strings.TrimSpace(screen) == "" {
		return nil
	}
	projState := tui.NewProjector().Project(screen, "agy")
	if projState.PromptDialog != nil || projState.Status == "waiting_permission" || projState.Status == "interrupted" {
		return nil
	}

	screenLines := splitAgyScreenLines(screen)
	hasActiveSpinner := false
	for i := len(screenLines) - 1; i >= 0 && i >= len(screenLines)-12; i-- {
		if isAgySpinnerLine(screenLines[i].plain) {
			hasActiveSpinner = true
			break
		}
	}

	region := trimAgyBottomChrome(screenLines)
	if len(region) == 0 || looksLikeAgyPermissionModal(region) {
		return nil
	}
	region = trimAgyTopBanner(region)
	if len(region) == 0 {
		return nil
	}
	region, _ = sliceAfterLastAgyUserTurn(region, opts.LastUserText)
	if len(region) == 0 {
		return nil
	}

	var tools []ToolCall
	inCodeFence := false
	for i := 0; i < len(region); i++ {
		line := region[i].plain
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inCodeFence = !inCodeFence
			continue
		}
		if inCodeFence || trimmed == "" || isAgyChromeLine(line) || isAgySpinnerLine(line) {
			continue
		}
		tc, ok := parseAgyLiveToolLine(line)
		if !ok {
			continue
		}
		if tc.Name == "update_steps" {
			continue
		}
		hasSubOutput := false
		subRunning := false
		for j := i + 1; j < len(region); j++ {
			nextPlain := region[j].plain
			nextTrim := strings.TrimSpace(nextPlain)
			if nextTrim == "" {
				break
			}
			if agyStreamTreeSubRe.MatchString(nextPlain) || agyStreamChecklistRowRe.MatchString(nextPlain) ||
				strings.HasPrefix(nextPlain, "  ") || strings.HasPrefix(nextPlain, "\t") {
				hasSubOutput = true
				if agyToolRunningSubRe.MatchString(nextTrim) {
					subRunning = true
				}
				continue
			}
			break
		}
		if !tc.IsError && subRunning {
			tc.Status = "RUNNING"
		}
		tc.ID = fmt.Sprintf("live-tc-%d", len(tools))
		tools = append(tools, tc)
		if !hasSubOutput && hasActiveSpinner && !tc.IsError {
			tools[len(tools)-1].Status = "RUNNING"
		}
	}

	if len(tools) > 0 && hasActiveSpinner {
		last := &tools[len(tools)-1]
		if !last.IsError && (projState.Status == "tool_running" || projState.Status == "tool") {
			last.Status = "RUNNING"
		}
	}
	return tools
}

func toolCallDedupKey(tc ToolCall) string {
	base := canonicalToolBaseName(tc.Name)
	arg := strings.ToLower(strings.TrimSpace(tc.Command))
	if arg == "" {
		arg = strings.ToLower(strings.TrimSpace(tc.Detail))
	}
	if arg == "" {
		arg = strings.ToLower(strings.TrimSpace(tc.Summary))
	}
	return base + "\x00" + arg
}

// DeduplicateAgyLiveStreamTools removes live PTY tool calls already covered by
// persisted transcript.jsonl tool calls in the current open round so handoff has zero duplicates.
func DeduplicateAgyLiveStreamTools(liveTools, persistedTools []ToolCall) []ToolCall {
	if len(liveTools) == 0 {
		return nil
	}
	if len(persistedTools) == 0 {
		out := make([]ToolCall, len(liveTools))
		copy(out, liveTools)
		return out
	}
	counts := make(map[string]int, len(persistedTools))
	for _, pt := range persistedTools {
		counts[toolCallDedupKey(pt)]++
	}
	out := make([]ToolCall, 0, len(liveTools))
	for _, lt := range liveTools {
		k := toolCallDedupKey(lt)
		if counts[k] > 0 {
			counts[k]--
			continue
		}
		out = append(out, lt)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
