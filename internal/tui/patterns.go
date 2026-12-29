package tui

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/curia-work/curia/internal/util"
)

var (
	peekNoiseRe           = regexp.MustCompile(`^(?:[─━═┄┈╌╍⎯\-_=·•\s]{4,}|[▀▄█▌▐░▒▓\s]+)$`)
	promptRuleRe          = regexp.MustCompile(`^\s*─{4,}\s*$`)
	promptBusyFooterRe    = regexp.MustCompile(`(?i)(?:ctrl\+c|esc)\s+to\s+(?:interrupt|cancel|stop)`)
	promptSpinnerRe       = regexp.MustCompile(`^\s*[⠁-⣿]+\s+\S`)
	promptSpinnerSubRe    = regexp.MustCompile(`^\s*[└├⎿]\s+`)
	promptSpinnerCheckRe  = regexp.MustCompile(`^\s{2,}[✓✔●○◐◯✗✘✕⊘×▸▹•]\s+`)
	promptStepItemRe      = regexp.MustCompile(`^\s*(?:[└├⎿]\s+)?[✓✔●○◐◯✗✘✕⊘×]\s+\S`)
	promptSpinnerMoreRe   = regexp.MustCompile(`(?i)^\s*(?:[⋮…·•:]|\.{2,3}|\+)?\s*\d+\s+more\b`)
	agyStepSummaryRe      = regexp.MustCompile(`^\s*[●⏺•]\s+(?:Ran\b|Running\b|Explored\b|Updated\s+steps\b|Edited\b|Wrote\b|Searched\b|Read\(|Write\(|Edit\(|Bash\(|Grep\(|Glob\(|Shell\(|WebFetch\()`)
	promptBgTaskRe        = regexp.MustCompile(`^\s*[●⏺]\s+\[\d{2}:\d{2}:\d{2}\]\s+`)
	promptBannerLineRe    = regexp.MustCompile(`^\s*┃`)
	agyPlaceholderRe      = regexp.MustCompile(`(?i)^[A-Za-z][A-Za-z -]* mode:\s+.+\(shift\+tab to cycle\)\s*$`)
	codexPlaceholderRe    = regexp.MustCompile(`(?i)^(?:Ask Codex(?:\s+to\s+do\s+anything)?|Send a message)\s*$`)
	cursorPlaceholderRe   = regexp.MustCompile(`(?i)^(?:Add a follow-up|Plan,\s*search,\s*build(?:\s+anything)?|Ask anything)\s*$`)
	cursorInlineHintRe    = regexp.MustCompile(`(?i)\s{2,}(?:ctrl\+c|esc)\s+to\s+(?:stop|cancel|interrupt)\s*$`)
	interruptedRe         = regexp.MustCompile(`(?i)Interrupted\s*·\s*What should (?:Antigravity CLI|Claude|Codex|Cursor|Agent) do instead\?|^\s*[⎿└├]\s*Interrupted\b`)

	dialogFooterRe = regexp.MustCompile(
		`(?i)Enter to confirm|Enter to select|Esc to cancel|Esc to exit` +
			`|trust this (?:folder|workspace|directory|project)|Do you trust|Do you want to` +
			`|Press enter to continue|Press enter to confirm|Tab to amend` +
			`|(?:Use\s+)?(?:↑/↓|↑|↓|arrows?)\s*(?:to\s+)?navigate` +
			`|\bNavigate\b.*\b(?:Confirm|Select|Submit(?:\s+All)?|Write-in|Toggle|Skip)\b` +
			`|\b(?:Confirm|Select|Submit(?:\s+All)?|Write-in)\b.*\bNavigate\b` +
			`|\benter\s+Submit(?:\s+All)?\s*·\s*esc\s+Back\b` +
			`|\bspace\s+(?:to\s+)?Toggle\b`,
	)
	dialogStrongFooterRe = regexp.MustCompile(
		`(?i)Enter to confirm|Enter to select|Esc to exit` +
			`|trust this (?:folder|workspace|directory|project)|Do you trust|Do you want to` +
			`|Press enter to continue|Press enter to confirm|Tab to amend` +
			`|\bNavigate\b.*\b(?:Confirm|Select|Submit(?:\s+All)?|Write-in|Toggle|Skip)\b` +
			`|\b(?:Confirm|Select|Submit(?:\s+All)?|Write-in)\b.*\bNavigate\b` +
			`|\benter\s+Submit(?:\s+All)?\s*·\s*esc\s+Back\b` +
			`|\bspace\s+(?:to\s+)?Toggle\b`,
	)
	askQuestionFooterRe = regexp.MustCompile(
		`(?i)(?:(?:↑/↓|↑|↓)\s*Navigate\b.*(?:\benter\s+(?:Select|Submit(?:\s+All)?|Write-in)\b|\bspace\s+Toggle\b|\besc\s+Skip\b)` +
			`|\benter\s+Submit(?:\s+All)?\s*·\s*esc\s+Back\b` +
			`|\bEnter to select\b.*\b(?:navigate|Esc to cancel)\b` +
			`|\bSpace to toggle\b.*\bEnter\b)`,
	)
	askQuestionHeaderRe      = regexp.MustCompile(`^\s*Question\s+(\d+)\s*/\s*(\d+)\s*:\s*(.+?)\s*$`)
	askQuestionSectionRe     = regexp.MustCompile(`^\s*Question\s*$`)
	askQuestionWriteInPrRe   = regexp.MustCompile(`(?i)^\s*Your answer:\s*(.*)$`)
	askQuestionWriteInOptRe  = regexp.MustCompile(`(?i)^(?:Write-in(?:\.\.\.|…)?|Type something\.?|Other(?:\.\.\.|…)?)\s*$`)
	askQuestionCheckboxRe    = regexp.MustCompile(`^\[([ xX✓✔])\]\s+(.*)$`)
	askQuestionSingleCheckRe = regexp.MustCompile(`^[✓✔]\s+(.*)$`)
	askQuestionRecommendedRe = regexp.MustCompile(`(?i)(?:\(\s*Recommended\s*\)|（\s*推荐\s*）|\(\s*推荐\s*\))`)

	trustDialogRe = regexp.MustCompile(
		`(?i)^\s*Accessing workspace:(?:\s+\S.*)?$` +
			`|Do you trust|Trust this (?:folder|workspace|directory|project)|Hooks need review`,
	)
	hooksReviewRe = regexp.MustCompile(`(?i)Hooks\s+need\s+review`)
	workspaceTrustRe = regexp.MustCompile(
		`(?i)^\s*Accessing workspace:(?:\s+\S.*)?$` +
			`|Trust\s+this\s+(?:folder|workspace|directory|project)` +
			`|Do\s+you\s+trust\s+(?:the\s+(?:contents|files)\s+(?:of|in)\s+this\s+(?:project|folder|workspace|directory)|this\s+(?:folder|workspace|directory|project))` +
			`|Is\s+this\s+a\s+project\s+you\s+(?:created\s+or\s+one\s+you\s+)?trust`,
	)
	workspaceTrustOptRe = regexp.MustCompile(
		`(?i)Yes,\s*I\s+trust\s+this\s+(?:folder|workspace|directory|project)` +
			`|Trust\s+this\s+(?:folder|workspace|directory|project)` +
			`|Yes,\s*proceed`,
	)
	accessingWorkspaceLineRe = regexp.MustCompile(`(?i)^\s*Accessing\s+workspace:\s*(.*)$`)
	inlineTrustPathRe        = regexp.MustCompile(`(?i)\bTrust\s+(?:this\s+)?(?:folder|workspace|directory|project)[:\s]+((?:~/|/|~|[A-Za-z]:\\)[^\n"']*)`)
	shellMetaRe              = regexp.MustCompile(`(?:&&|\|\||[;|` + "`" + `$<>])`)
	userHomePrefixRe         = regexp.MustCompile(`^(?:/home/[^/]+|/Users/[^/]+|/root)(?:/|$)`)
	curiaWorkDirRe           = regexp.MustCompile(`^(?:~|/home/[^/]+|/Users/[^/]+|/root)/\.(?:curia|agentsec|claudesec)/work/([^/]+)(?:/(.*))?$`)
	winPathRe                = regexp.MustCompile(`^[A-Za-z]:\\`)
	bareHomeRe               = regexp.MustCompile(`^/(?:home|Users)/[^/]+$`)
	proseEndingSentenceRe    = regexp.MustCompile(`\s+[A-Za-z]+\.$`)

	permissionDialogRe = regexp.MustCompile(
		`(?i)Do you want to|Overwrite file|Allow\s+(?:once|all|this)|Always allow|` +
			`Would you like to run|Run (?:shell )?command\?|Execute command|Approve|` +
			`allow all edits|don't ask again|Bash command|tool call`,
	)

	// Linear-time RE2 equivalents for token matchers (lookaround checks done in Go).
	tokenExplicitCoreRe  = regexp.MustCompile(`(?:([↑↓])\s*)?(\d[\d,]*(?:\.\d+)?)\s*([kKmMbB])?\s*tokens\b`)
	tokenCompactCoreRe   = regexp.MustCompile(`([↑↓⛁])\s*(\d[\d,]*(?:\.\d+)?)\s*([kKmMbB])`)
	tokenStatusbarCoreRe = regexp.MustCompile(`([↑↓⛁])\s*(\d[\d,]*(?:\.\d+)?)\s*([kKmMbB])?`)

	retryActiveRe = regexp.MustCompile(
		`(?i)\bretrying(?:\s*…|\s*\.\.\.|\s+in\s+\d+|\s*\(|\s*·|\s+attempt\b|\s+request\b)` +
			`|[·•|:/\-]\s*retrying\b` +
			`|\bretrying\s*$` +
			`|\breconnecting(?:\s*…|\s*\.\.\.|\s*\()[^\n]*?(?:\d+/\d+|\battempt\s+\d+|\bin\s+\d+)`,
	)
	retryCtxRe = regexp.MustCompile(
		`(?i)\b(?:429|500|502|503|504|524|529)\b|api\s+error|rate[_\s-]*limit|too\s+many\s+requests|` +
			`overloaded|resource[_\s-]*exhausted|connection\s+(?:error|stalled|reset|timed\s*out)|` +
			`request\s+timed\s*out|server\s+error|service\s+unavailable|\battempt\s+\d+(?:/\d+)?|` +
			`\bin\s+\d+\s*(?:s|sec|seconds?|m|min)\b|\(\d+/\d+\)|\breconnecting\b`,
	)
	retryLeadRe = regexp.MustCompile(
		`(?i)^\s*(?:[⠀-⣿·✢✳✶✻✽∗✦✧✺✹✸✷*⬢⬡◐◑◒◓⎿└├⚠✖✗●•⏺]+\s*)?` +
			`(?:retrying|reconnecting|api\s+error|error\b|429\b|50[0234]\b|52[49]\b|rate[_\s-]*limit|connection\s+stalled)`,
	)
	apiErrorTransientRe = regexp.MustCompile(
		`(?i)^\s*(?:[⠀-⣿·✢✳✶✻✽∗✦✧✺✹✸✷*⬢⬡◐◑◒◓⎿└├⚠✖✗●•⏺]+\s*)?` +
			`(?:api\s+error\b|(?:429|500|502|503|504|524|529)\b[^\n]*(?:rate[_\s-]*limit|too\s+many\s+requests|` +
			`overloaded|resource[_\s-]*exhausted|server\s+error|bad\s+gateway|service\s+unavailable|timeout|retrying)|` +
			`rate[_\s-]*limit(?:ed|\s+exceeded|\s+reached)\b|reconnecting(?:\s*…|\s*\.\.\.)|retrying\s+in\s+\d+)`,
	)

	brailleSpinnerRe = regexp.MustCompile(`^\s*[⠀-⣿]+\s+\S`)
	claudeSpinnerRe  = regexp.MustCompile(
		`(?i)^\s*[·✢✳✶✻✽∗✦✧✺✹✸✷*⬢⬡◐◑◒◓]\s+\S.*` +
			`(?:…|\.\.\.|\(\s*\d+\s*[dhms]\b|\btokens\b|` +
			`\b(?:Thinking|Waiting|Generating|Working|Reasoning|Planning|Connecting|Running|Executing)\b)`,
	)
	codexSpinnerRe = regexp.MustCompile(
		`(?i)^\s*[•●]\s+(?:Working|Thinking|Reasoning|Planning|Running|Executing|Reconnecting)\b` +
			`.*(?:\(\s*\d+\s*[dhms]\b|esc\s+to\s+interrupt|…|\.\.\.)`,
	)
	spinnerTipRe = regexp.MustCompile(`(?i)^\s*[└├⎿]\s*Tip:`)
	ctrlBBgRe    = regexp.MustCompile(`(?i)^\s*\(?ctrl\+b\s+to\s+(?:run\s+in\s+)?background\)?\s*$`)
	chromeLineRe = regexp.MustCompile(
		`(?i)^\s*(?:→\s*(?:Add a follow-up|Plan,\s*search,\s*build)|›\s*(?:Ask Codex|$)|` +
			`\?\s*for shortcuts|(?:ctrl\+c|esc)\s+to\s+(?:interrupt|cancel|stop)|` +
			`⏵⏵\s*(?:bypass permissions|auto mode|accept edits|plan mode)|` +
			`5h\s+[▰▱]+.*7d\s+[▰▱]+|.*·\s*(?:MAX|\d+(?:\.\d+)?%)\s*$|\S.* · [~/]\S*\s*$|` +
			`(?:auto|plan|normal)\s*·\s*.+│\s*ctx\s+\d+%)`,
	)

	toolSubRunningRe = regexp.MustCompile(
		`(?i)^\s*[⎿└├]\s*(?:\()?\s*Running(?:\s*…|\s*\.\.\.|\s+for\s+\d|\s+in\s+the\s+background|\s*\)|\s*$)`,
	)
	toolSpinnerRunningRe = regexp.MustCompile(
		`(?i)^\s*(?:` +
			`[⠀-⣿·✢✳✶✻✽∗✦✧✺✹✸✷*⬢⬡◐◑◒◓•●⏺]+\s+(?:` +
			`Running(?:\s*…|\s*\.\.\.|\s*\(\s*\d|\s+(?:command|bash|shell|tool|hook|local\s+agent|` +
			`\d+\s+(?:bash|local\s+agent|background|command)|` + "`" + `|` +
			`\S+.*(?:\(\s*\d+\s*[dhms]\b|esc\s+to\s+interrupt|…|\.\.\.)))` +
			`|Executing\s+(?:command|bash|shell|tool|\S+.*(?:\(\s*\d+\s*[dhms]\b|…|\.\.\.)))` +
			`|(?:Running\s+(?:shell\s+command|command|bash|\d+\s+(?:bash|local\s+agent|background))|` +
			`Waiting\s+for\s+(?:background\s+terminal|shell)|Background\s+terminal\s+running)\b` +
			`)`,
	)
	footerBgToolRe = regexp.MustCompile(
		`(?i)\b(?:\d+\s+bash\s+command(?:s)?\s+running|` +
			`running\s+\d+\s+(?:bash|local\s+agent|background\s+task)|` +
			`\d+\s+background\s+task(?:s)?|\d+\s+local\s+agent(?:s)?)\b`,
	)
	agyBgStripRe = regexp.MustCompile(`(?i)^\s*[●⏺]\s+\[\d{2}:\d{2}:\d{2}\]\s+(.+?)\s+running\s*$`)
	watchCmdRe   = regexp.MustCompile(`(?:^|[/\s'"])curia['"]?\s+watch(?:\s|$)`)

	toolHeaderRe = regexp.MustCompile(
		`^\s*[●⏺•]\s+(` +
			`[A-Za-z][A-Za-z0-9_.:-]*\([^)]*\)(?:\s*\(ctrl\+o to expand\))?` +
			`|Explored\s+\d+\s+files?` +
			`|(?:Ran|Running|Executing)\s+(?:shell\s+command|command|bash|\S+.*)` +
			`)\s*$`,
	)
	toolRunningCmdRe      = regexp.MustCompile(`(?i)^\s*[⠀-⣿·✢✳✶✻✽∗✦✧✺✹✸✷*⬢⬡◐◑◒◓•●⏺]+\s+Running\s+command`)
	toolBulletPrefixRe    = regexp.MustCompile(`^\s*[●⏺•]\s+(?:Bash|Read|Write|Edit|Grep|Glob|WebFetch|Shell)\(`)
	leadBulletRe          = regexp.MustCompile(`^\s*[●⏺•]\s+`)
	ctrlOExpandRe         = regexp.MustCompile(`(?i)\s*\(ctrl\+o to expand\)\s*$`)
	cursorToolRe          = regexp.MustCompile(`^\s{1,4}(?:Read|Edit|Write|Search|Grep|Glob|Bash|Shell|List|Delete|Run)\s+\S+`)
	durationParenRe       = regexp.MustCompile(`\(\s*(?:\d+\s*h\s*)?(?:\d+\s*m\s*)?\d+\s*s\s*\)`)
	durationPairRe        = regexp.MustCompile(`\b(?:\d+h\s*\d+m(?:\s*\d+s)?|\d+m\s*\d+s)\b`)
	thoughtForRe          = regexp.MustCompile(`(?i)\bthought\s+for\s+(?:\d+[hms]\s*)+`)
	quotaCountdownRe      = regexp.MustCompile(`⟳\s*\d+[dhms](?:\d+[dhms])*`)
	clockBracketRe        = regexp.MustCompile(`\[\d{2}:\d{2}:\d{2}\]`)
	leadSpinnerRe         = regexp.MustCompile(`^(\s*)[⠀-⣿·✢✳✶✻✽∗✦✧✺✹✸✷⬢⬡◐◑◒◓]+\s+`)
	numberedOptRe         = regexp.MustCompile(`^\s*([❯›>▸*])?\s*(\d+)\.\s+(.+?)\s*$`)
	arrowOptRe            = regexp.MustCompile(`^\s*([❯›>▸])\s+(.+?)\s*$`)
	boxBorderRe           = regexp.MustCompile(`^\s*[╭╮╰╯┌┐└┘├┤┬┴┼│─━═]+\s*$`)
	boxFramedBannerRe     = regexp.MustCompile(`^\s*[╭╰│].*[╮╯│]\s*$`)
	topBannerRe           = regexp.MustCompile(`(?i)^\s*(?:Claude Code v\d|OpenAI Codex \(v|Antigravity CLI\b|Cursor Agent\b|Welcome to (?:Claude|Antigravity|Codex|Cursor))`)
	userTurnRe            = regexp.MustCompile(`^\s*(?:❯|›|→|>)\s+(.+)$`)
	assistantBulletRe     = regexp.MustCompile(`^\s*[●⏺•]\s+(.+)$`)
	subPrefixRe           = regexp.MustCompile(`^\s*[⎿└├]\s*`)
	agyStatuslineSeg2Expr = `(?:(?:5h|7d|(?:gemini|3p)-[a-z0-9_.-]+)\s+(?:[▰▱]+\s+)?\d+(?:\.\d+)?%(?:\s+⟳\d+[dhm](?:\d+[hm])*)?` +
		`|↑\d+(?:\.\d+)?[kM]?\s+↓\d+(?:\.\d+)?[kM]?\s+⛁\d+(?:\.\d+)?[kM]?` +
		`|\$\d+\.\d{2})`
	agyDialogStatuslineLine2Re   = regexp.MustCompile(`(?i)^\s*` + agyStatuslineSeg2Expr + `(?:\s*│\s*` + agyStatuslineSeg2Expr + `)*\s*$`)
	agyDialogStatuslineMetric1Re = regexp.MustCompile(`(?i)^(?:ctx\s+\d+(?:\.\d+)?%|⛁\s+\d+(?:\.\d+)?%|⚠\d+(?:\.\d+)?[kM]?\s+/compact(?:·--new)?)$`)
	agyDialogStatuslineHeadRe    = regexp.MustCompile(
		`(?i)^(?:` +
			`(?:(?:auto|plan|normal|ask|edit|yolo)\s*·\s*)?` +
			`(?:(?:Gemini|Claude|Orchestrator|GPT|Gemma)\b[^│\n]{0,60}` +
			`|(?:gemini|claude|gpt|gemma|orchestrator)-[a-z0-9._-]+)` +
			`(?:\s*·\s*\d+\s+(?:sub|tasks?))*` +
			`|(?:auto|plan|normal|ask|edit|yolo)(?:\s*·\s*[^│\n]{1,60})+` +
			`)$`,
	)
	cursorDialogStatuslineRe = regexp.MustCompile(`(?i)·\s*(?:MAX|\d+(?:\.\d+)?%)\s*$`)
	shortcutsOrCycleRe       = regexp.MustCompile(`(?i)\? for shortcuts|shift\+tab to cycle`)
	codexFooterPathRe        = regexp.MustCompile(`^\s+\S.* · [~/]\S*\s*$`)
	escCancelOrExitRe        = regexp.MustCompile(`(?i)Esc to (?:cancel|exit|go back)`)
	askSpaceToggleRe         = regexp.MustCompile(`(?i)\bspace\s+(?:to\s+)?Toggle\b`)
	askStrongEvidenceRe      = regexp.MustCompile(`(?i)\bspace\s+(?:to\s+)?Toggle\b|\besc\s+Skip\b|\bEnter to select\b`)
	askCanSkipRe             = regexp.MustCompile(`(?i)\besc\s+(?:Skip|Cancel)\b`)
	askCanBackRe             = regexp.MustCompile(`(?i)←\s*Back|\besc\s+Back\b`)
	askCanNextRe             = regexp.MustCompile(`(?i)→\s*Next\b`)
	askCanReviewRe           = regexp.MustCompile(`(?i)\bctrl\+r\s+Review\b`)
	doYouTrustRe             = regexp.MustCompile(`(?i)Do\s+you\s+trust`)
)

func isCJKRune(r rune) bool {
	return (r >= 0x3400 && r <= 0x9FFF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0x3000 && r <= 0x303F) ||
		(r >= 0xFF00 && r <= 0xFFEF)
}

func isWordOrDotRune(r rune) bool {
	return r == '.' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isTokenBoundaryAfter(s string, endIdx int) bool {
	if endIdx >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[endIdx:])
	return unicode.IsSpace(r) || r == '│' || r == '·' || r == ')' || r == ','
}

// splitLines matches Python str.splitlines() semantics.
func splitLines(s string) []string { return util.SplitLines(s) }

func rstrip(s string) string {
	return strings.TrimRightFunc(s, unicode.IsSpace)
}

func lstrip(s string) string {
	return strings.TrimLeftFunc(s, unicode.IsSpace)
}

func truncateRunes(s string, maxRunes int) string { return util.TruncateRunes(s, maxRunes) }

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func hasAnySuffix(s string, suffixes ...string) bool {
	for _, p := range suffixes {
		if strings.HasSuffix(s, p) {
			return true
		}
	}
	return false
}

func isRetryLine(line, prevLine string) bool {
	if !retryActiveRe.MatchString(line) {
		return false
	}
	return retryCtxRe.MatchString(line) ||
		(prevLine != "" && retryCtxRe.MatchString(prevLine)) ||
		retryLeadRe.MatchString(line)
}

func isSpinnerLine(line string) bool {
	return brailleSpinnerRe.MatchString(line) ||
		claudeSpinnerRe.MatchString(line) ||
		codexSpinnerRe.MatchString(line)
}

func normalizeSubstantiveLine(line string) string {
	s := leadSpinnerRe.ReplaceAllString(line, "$1")
	s = quotaCountdownRe.ReplaceAllString(s, "⟳<T>")
	s = clockBracketRe.ReplaceAllString(s, "[<T>]")
	s = thoughtForRe.ReplaceAllString(s, "thought for <T>")
	s = durationParenRe.ReplaceAllString(s, "(<T>)")
	s = durationPairRe.ReplaceAllString(s, "<T>")
	return rstrip(s)
}
