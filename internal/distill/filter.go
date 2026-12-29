package distill

import (
	"regexp"
	"strings"
)

var (
	// XML / hook / thinking wrappers stripped from text before dialog classification.
	stripSystemMsgRe      = regexp.MustCompile(`(?s)(?:The following is a <SYSTEM_MESSAGE> not actually sent by the user[^\n]*\n*\s*)?<SYSTEM_MESSAGE>.*?</SYSTEM_MESSAGE>`)
	stripContextSummaryRe = regexp.MustCompile(`(?s)<CONTEXT_SUMMARY>.*?</CONTEXT_SUMMARY>`)
	stripSystemReminderRe = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)
	stripTaskNotifRe      = regexp.MustCompile(`(?s)<task-notification>.*?</task-notification>`)
	stripThoughtTagRe     = regexp.MustCompile(`(?is)<(?:thought|thinking)>.*?</(?:thought|thinking)>`)
	stripAddMetaRe        = regexp.MustCompile(`(?s)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`)
	stripSettingsChangeRe = regexp.MustCompile(`(?s)<USER_SETTINGS_CHANGE>.*?</USER_SETTINGS_CHANGE>`)
	stripLocalCmdRe       = regexp.MustCompile(`(?s)<(?:command-name|command-message|command-args|local-command-stdout|local-command-caveat)>.*?</(?:command-name|command-message|command-args|local-command-stdout|local-command-caveat)>`)
	unclosedSystemTagRe   = regexp.MustCompile(`(?ms)^[ \t]*<(?:SYSTEM_MESSAGE|CONTEXT_SUMMARY)>[ \t]*(?:\n.*)?\z`)

	// User request wrapper (when raw agy USER_INPUT reaches purifier directly).
	userRequestTagRe = regexp.MustCompile(`(?s)<USER_REQUEST>(.*?)</USER_REQUEST>`)

	// Desktop user message prefix (keep the body!).
	desktopUserPrefixRe = regexp.MustCompile(`(?s)^\s*\[curia\]\s*(?:用户从桌面端发来的消息|User message from desktop)(?:\s*(?:（[^）]*）|\([^)]*\)))?[：:]\s*(.*)$`)

	// BatchReview / inline annotation headers (ALWAYS preserve as real user input!).
	batchReviewPreserveRe = regexp.MustCompile(`(?im)^\s*\[(?:BatchReview\s+[^\]]+|curia\s+划词批注[^\]]*)\]`)

	// Agy Streamer's formatted attachment block: `附图：\n- `/path/to/img.png``
	agyAttachmentBlockRe = regexp.MustCompile("(?m)(?:^|\\n)附图[：:]\\s*\\n((?:[ \\t]*-\\s+`[^`\\n]+`[^\\n]*(?:\\n|$))+)")
	agyUploadedImgsRe    = regexp.MustCompile(`(?im)^The user has uploaded \d+ image\(s\):[ \t]*\n((?:[ \t]*-\s+\S[^\n]*(?:\n|$))+)`)
	inlineAttachmentRe   = regexp.MustCompile(`(?i)\[(?:attachment|附件)\s*[:：][^\]\n]+\]`)

	// Silent command detector for agy/claude tool_calls.
	curiaSilentCmdRe = regexp.MustCompile(`(?:^|[\s/"'&;|(])curia['"]?\s+silent(?:\s|$|['"&;|)])`)

	// Excessive blank lines compaction.
	multiBlankLinesRe = regexp.MustCompile(`\n{3,}`)

	// Pure system wakeup / notification / hook / compact noise patterns for user-role text.
	noiseUserPrefixes = []string{
		"[curia] 秘书启动",
		"[curia] 秘书会话启动",
		"[curia] Secretary started",
		"[curia] Status report after secretary startup",
		"[curia] 告警监听到期重挂",
		"[curia] The alert watcher timed out",
		"[curia] 今天第一次见用户",
		"[curia] First time you see the user",
		"[curia] 秘书刚收到",
		"[curia 通知]",
		"[curia notice]",
		"[curia 进度]",
		"[curia progress]",
		"[curia 异常]",
		"[curia error]",
		"[curia 提醒]",
		"[curia reminder]",
		"[定时任务 ",
		"[reminder ",
		"[委托回执]",
		"[delegation receipt]",
		"[后台事件]",
		"[巡检]",
		"[闲置]",
		"[漏问]",
		"[卡死]",
		"[残留]",
		"[预算]",
		"[花费]",
		"[agentsec",
		"（通知）",
		"(a notice",
		"The following system message was injected by a ",
		"The following is a <SYSTEM_MESSAGE> not actually sent by the user",
		"This session is being continued from a previous conversation that ran out of context.",
	}

	// Bare silent / placeholder assistant responses.
	silentAssistantExact = map[string]bool{
		"·":        true,
		".":        true,
		"..":       true,
		"...":      true,
		"…":        true,
		"-":        true,
		"—":        true,
		"no_reply": true,
		"silent":   true,
		"[silent]": true,
		"(silent)": true,
		"（静默）":     true,
		"静默":       true,
		"<silent>": true,
	}
)

// PurifyUserText strips hook/system/metadata noise from a user turn, normalizes attachments
// to `[attachment]`, unwraps desktop user messages, and preserves inline BatchReview text.
// Returns (cleanText, attachmentCount, keep).
func PurifyUserText(raw string, extraAttachments int) (string, int, bool) {
	s := strings.ReplaceAll(raw, "\r\n", "\n")

	// Extract <USER_REQUEST> inner content if present (before stripping outer wrappers).
	if ms := userRequestTagRe.FindAllStringSubmatch(s, -1); len(ms) > 0 {
		var parts []string
		for _, m := range ms {
			if seg := strings.TrimSpace(m[1]); seg != "" {
				parts = append(parts, seg)
			}
		}
		// Count any uploaded images listed inside <ADDITIONAL_METADATA> before dropping it.
		for _, am := range stripAddMetaRe.FindAllString(s, -1) {
			if um := agyUploadedImgsRe.FindStringSubmatch(am); um != nil {
				extraAttachments += countBulletLines(um[1])
			}
		}
		s = strings.Join(parts, "\n\n")
	}

	// Strip XML/hook wrappers.
	s = stripXMLNoise(s)
	s = strings.TrimSpace(s)

	// Unwrap desktop user message wrapper while preserving the real user body (including BatchReview).
	if dm := desktopUserPrefixRe.FindStringSubmatch(s); dm != nil {
		s = strings.TrimSpace(dm[1])
	}

	// Normalize attachment lists into `[attachment]` markers.
	attachments := extraAttachments
	s = agyAttachmentBlockRe.ReplaceAllStringFunc(s, func(match string) string {
		n := countBulletLines(match)
		if n <= 0 {
			n = 1
		}
		attachments += n
		return "\n" + repeatAttachmentTag(n) + "\n"
	})
	s = agyUploadedImgsRe.ReplaceAllStringFunc(s, func(match string) string {
		n := countBulletLines(match)
		if n <= 0 {
			n = 1
		}
		attachments += n
		return repeatAttachmentTag(n) + "\n"
	})
	s = inlineAttachmentRe.ReplaceAllStringFunc(s, func(_ string) string {
		attachments++
		return "[attachment]"
	})

	s = collapseBlankLines(strings.TrimSpace(s))

	// Check if the text is pure system wakeup / hook noise (NEVER drop BatchReview!).
	if s != "" && !batchReviewPreserveRe.MatchString(s) && isNoiseUserMessage(s) {
		return "", 0, false
	}

	// Append `[attachment]` markers for attachments that weren't already rendered inline.
	if extraAttachments > 0 {
		marker := repeatAttachmentTag(extraAttachments)
		if s == "" {
			s = marker
		} else if !strings.Contains(s, "[attachment]") {
			s = s + "\n\n" + marker
		}
	}

	s = collapseBlankLines(strings.TrimSpace(s))
	if s == "" {
		return "", 0, false
	}
	return s, attachments, true
}

// PurifyAssistantText strips thinking tags and system wrappers from an assistant turn
// and filters out empty or silent-turn placeholder outputs.
func PurifyAssistantText(raw string) (string, bool) {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = stripXMLNoise(s)
	s = collapseBlankLines(strings.TrimSpace(s))
	if s == "" {
		return "", false
	}
	low := strings.ToLower(strings.TrimSpace(s))
	if silentAssistantExact[low] {
		return "", false
	}
	// Strip pure punctuation-only silent placeholders like "··" or "  .  ".
	if isOnlySilentPunct(s) {
		return "", false
	}
	return s, true
}

func stripXMLNoise(s string) string {
	s = stripSystemMsgRe.ReplaceAllString(s, "")
	s = stripContextSummaryRe.ReplaceAllString(s, "")
	s = stripSystemReminderRe.ReplaceAllString(s, "")
	s = stripTaskNotifRe.ReplaceAllString(s, "")
	s = stripThoughtTagRe.ReplaceAllString(s, "")
	s = stripAddMetaRe.ReplaceAllString(s, "")
	s = stripSettingsChangeRe.ReplaceAllString(s, "")
	s = stripLocalCmdRe.ReplaceAllString(s, "")
	s = unclosedSystemTagRe.ReplaceAllString(s, "")
	return s
}

func isNoiseUserMessage(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	low := strings.ToLower(trimmed)
	for _, pref := range noiseUserPrefixes {
		if strings.HasPrefix(low, strings.ToLower(pref)) {
			return true
		}
	}
	// Leading hook injection / notification lines followed only by system content.
	firstLine := trimmed
	if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 {
		firstLine = strings.TrimSpace(trimmed[:nl])
	}
	firstLow := strings.ToLower(firstLine)
	if strings.HasPrefix(firstLow, "[curia]") &&
		(strings.Contains(firstLine, "不是用户说的话") ||
			strings.Contains(firstLow, "not from the user") ||
			strings.Contains(firstLine, "秘书启动") ||
			strings.Contains(firstLow, "secretary started") ||
			strings.Contains(firstLine, "告警监听")) {
		return true
	}
	if strings.HasPrefix(firstLow, "caveat: the messages below were generated by the user while running local commands") {
		return true
	}
	return false
}

func isOnlySilentPunct(s string) bool {
	for _, r := range s {
		switch r {
		case ' ', '\t', '\n', '\r', '·', '.', '…', '-', '—', '_', '*':
			continue
		default:
			return false
		}
	}
	return true
}

func countBulletLines(block string) int {
	n := 0
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "- ") {
			n++
		}
	}
	return n
}

func repeatAttachmentTag(n int) string {
	if n <= 1 {
		return "[attachment]"
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "[attachment]"
	}
	return strings.Join(parts, " ")
}

func collapseBlankLines(s string) string {
	return multiBlankLinesRe.ReplaceAllString(s, "\n\n")
}

// IsSilentCommand reports whether a shell command invokes `curia silent`.
func IsSilentCommand(cmd string) bool {
	return curiaSilentCmdRe.MatchString(cmd)
}
