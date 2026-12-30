package tui

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

func isDialogStatuslineLine1(line string, hasLine2 bool, prevLine string) bool {
	s := strings.TrimSpace(line)
	if s == "" || utf8.RuneCountInString(s) > 120 {
		return false
	}
	if hasAnyPrefix(s, ">", "❯", "›", "→") ||
		shortcutsOrCycleRe.MatchString(s) ||
		codexFooterPathRe.MatchString(line) ||
		cursorDialogStatuslineRe.MatchString(s) ||
		promptBusyFooterRe.MatchString(s) ||
		isSpinnerLine(line) ||
		promptRuleRe.MatchString(line) ||
		numberedOptRe.MatchString(line) ||
		arrowOptRe.MatchString(line) ||
		dialogFooterRe.MatchString(line) ||
		trustDialogRe.MatchString(line) ||
		strings.HasSuffix(s, "?") {
		return false
	}
	rawParts := strings.Split(s, "│")
	parts := make([]string, len(rawParts))
	for i, p := range rawParts {
		parts[i] = strings.TrimSpace(p)
		if parts[i] == "" {
			return false
		}
	}
	if len(parts) > 1 {
		allMetric := true
		for _, p := range parts {
			if !agyDialogStatuslineMetric1Re.MatchString(p) {
				allMetric = false
				break
			}
		}
		if allMetric {
			return true
		}
		restMetric := true
		for _, p := range parts[1:] {
			if !agyDialogStatuslineMetric1Re.MatchString(p) {
				restMetric = false
				break
			}
		}
		return utf8.RuneCountInString(parts[0]) <= 80 && restMetric
	}
	if agyDialogStatuslineMetric1Re.MatchString(s) || agyDialogStatuslineHeadRe.MatchString(s) {
		return true
	}
	if hasLine2 && prevLine != "" && utf8.RuneCountInString(s) <= 80 && !strings.HasSuffix(s, ".") {
		if dialogFooterRe.MatchString(prevLine) ||
			numberedOptRe.MatchString(prevLine) ||
			arrowOptRe.MatchString(prevLine) ||
			strings.HasPrefix(prevLine, "  ") ||
			promptRuleRe.MatchString(prevLine) {
			return true
		}
	}
	return false
}

func bgTaskStripLen(lines []string) int {
	if len(lines) < 3 || !promptRuleRe.MatchString(lines[len(lines)-1]) {
		return 0
	}
	k := len(lines) - 2
	bgCount := 0
	for k >= 0 && bgCount < 6 && promptBgTaskRe.MatchString(lines[k]) {
		bgCount++
		k--
	}
	if bgCount > 0 && k >= 0 && promptRuleRe.MatchString(lines[k]) {
		return len(lines) - k
	}
	return 0
}

func stripDialogStatusline(lines []string) []string {
	out := append([]string(nil), lines...)
	if len(out) == 0 {
		return out
	}
	hasLine2 := false
	if agyDialogStatuslineLine2Re.MatchString(strings.TrimSpace(out[len(out)-1])) {
		out = out[:len(out)-1]
		hasLine2 = true
	}
	if len(out) > 0 {
		prev := ""
		if len(out) >= 2 {
			prev = out[len(out)-2]
		}
		if isDialogStatuslineLine1(out[len(out)-1], hasLine2, prev) {
			out = out[:len(out)-1]
		}
	}
	if len(out) >= 2 &&
		promptBusyFooterRe.MatchString(out[len(out)-1]) &&
		!dialogStrongFooterRe.MatchString(out[len(out)-1]) {
		aboveBusy := out[:len(out)-1]
		bgLen := bgTaskStripLen(aboveBusy)
		anchorRegion := aboveBusy
		if bgLen > 0 {
			anchorRegion = aboveBusy[:len(aboveBusy)-bgLen]
		}
		start := len(anchorRegion) - 2
		if start < 0 {
			start = 0
		}
		for _, l := range anchorRegion[start:] {
			if dialogStrongFooterRe.MatchString(l) || askQuestionFooterRe.MatchString(l) {
				out = out[:len(out)-1]
				break
			}
		}
	}
	bgLen := bgTaskStripLen(out)
	if bgLen > 0 && len(out) > bgLen {
		anchorRegion := out[:len(out)-bgLen]
		start := len(anchorRegion) - 2
		if start < 0 {
			start = 0
		}
		for _, l := range anchorRegion[start:] {
			if dialogStrongFooterRe.MatchString(l) || askQuestionFooterRe.MatchString(l) {
				out = out[:len(out)-bgLen]
				break
			}
		}
	}
	return out
}

func joinWrappedLines(parts []string) string {
	out := ""
	for _, raw := range parts {
		seg := strings.TrimSpace(raw)
		if seg == "" {
			continue
		}
		if out == "" {
			out = seg
			continue
		}
		lastR, _ := utf8.DecodeLastRuneInString(out)
		firstR, _ := utf8.DecodeRuneInString(seg)
		if isCJKRune(lastR) && isCJKRune(firstR) {
			out += seg
		} else {
			out += " " + seg
		}
	}
	return out
}

func cursorRelativeKeys(targetIdx, selectedIdx int) string {
	delta := targetIdx - selectedIdx
	if delta == 0 {
		return "Enter"
	}
	if delta < 0 {
		parts := make([]string, -delta+1)
		for i := 0; i < -delta; i++ {
			parts[i] = "Up"
		}
		parts[-delta] = "Enter"
		return strings.Join(parts, " ")
	}
	parts := make([]string, delta+1)
	for i := 0; i < delta; i++ {
		parts[i] = "Down"
	}
	parts[delta] = "Enter"
	return strings.Join(parts, " ")
}

type rawAskOpt struct {
	selected      bool
	num           int
	lines         []string
	indentedLines []string
}

func parseAskQuestionDialog(workLines []string) *PromptDialog {
	if len(workLines) == 0 {
		return nil
	}
	tailStart := len(workLines) - 2
	if tailStart < 0 {
		tailStart = 0
	}
	footerIdx := -1
	for i := len(workLines) - 1; i >= tailStart; i-- {
		if askQuestionFooterRe.MatchString(workLines[i]) {
			footerIdx = i
			break
		}
	}
	if footerIdx < 0 {
		return nil
	}

	startBound := footerIdx - 39
	if startBound < 0 {
		startBound = 0
	}
	region := append([]string(nil), workLines[startBound:footerIdx]...)
	footerText := strings.TrimSpace(workLines[footerIdx])

	writeInActive := false
	writeInDraft := ""
	bodyEnd := len(region)
	minIdx := len(region) - 6
	if minIdx < 0 {
		minIdx = 0
	}
	for idx := len(region) - 1; idx >= minIdx; idx-- {
		if wm := askQuestionWriteInPrRe.FindStringSubmatch(region[idx]); wm != nil {
			writeInActive = true
			draftParts := []string{strings.TrimSpace(wm[1])}
			for _, cont := range region[idx+1:] {
				cs := strings.TrimSpace(cont)
				if cs != "" && !peekNoiseRe.MatchString(cs) && !boxBorderRe.MatchString(cs) {
					draftParts = append(draftParts, cs)
				}
			}
			writeInDraft = joinWrappedLines(draftParts)
			bodyEnd = idx
			break
		}
	}
	body := region[:bodyEnd]
	for len(body) > 0 && peekNoiseRe.MatchString(strings.TrimSpace(body[len(body)-1])) {
		body = body[:len(body)-1]
	}

	qHeaderIdx := -1
	var qNum, qTotal *int
	qFirstLine := ""
	for idx := len(body) - 1; idx >= 0; idx-- {
		if qm := askQuestionHeaderRe.FindStringSubmatch(body[idx]); qm != nil {
			qHeaderIdx = idx
			n1, _ := strconv.Atoi(qm[1])
			n2, _ := strconv.Atoi(qm[2])
			qNum = &n1
			qTotal = &n2
			qFirstLine = strings.TrimSpace(qm[3])
			break
		}
	}

	var block []string
	if qHeaderIdx >= 0 {
		block = body[qHeaderIdx:]
	} else {
		cut := len(body) - 20
		if cut < 0 {
			cut = 0
		}
		for idx := len(body) - 1; idx >= cut; idx-- {
			if promptRuleRe.MatchString(body[idx]) || boxBorderRe.MatchString(body[idx]) {
				cut = idx + 1
				break
			}
		}
		block = body[cut:]
	}

	var rawOpts []rawAskOpt
	firstOptIdx := -1
	for idx, line := range block {
		if qHeaderIdx >= 0 && idx == 0 {
			continue
		}
		if m := numberedOptRe.FindStringSubmatch(line); m != nil {
			if firstOptIdx < 0 {
				firstOptIdx = idx
			}
			n, _ := strconv.Atoi(m[2])
			rawOpts = append(rawOpts, rawAskOpt{
				selected: m[1] != "",
				num:      n,
				lines:    []string{strings.TrimSpace(m[3])},
			})
		} else if firstOptIdx >= 0 && len(rawOpts) > 0 {
			stripped := strings.TrimSpace(line)
			if stripped == "" ||
				peekNoiseRe.MatchString(stripped) ||
				boxBorderRe.MatchString(stripped) ||
				askQuestionSectionRe.MatchString(line) {
				continue
			}
			leadingSpaces := len(line) - len(strings.TrimLeft(line, " "))
			if qHeaderIdx < 0 && leadingSpaces >= 4 {
				rawOpts[len(rawOpts)-1].indentedLines = append(rawOpts[len(rawOpts)-1].indentedLines, stripped)
			} else {
				rawOpts[len(rawOpts)-1].lines = append(rawOpts[len(rawOpts)-1].lines, stripped)
			}
		}
	}

	if len(rawOpts) == 0 {
		return nil
	}

	hasWriteInOpt := false
	hasCheckboxOpt := false
	for _, o := range rawOpts {
		joined := joinWrappedLines(o.lines)
		if askQuestionWriteInOptRe.MatchString(joined) {
			hasWriteInOpt = true
		}
		if askQuestionCheckboxRe.MatchString(joined) {
			hasCheckboxOpt = true
		}
	}

	if qHeaderIdx < 0 && !writeInActive && !hasCheckboxOpt && !hasWriteInOpt {
		bStart := len(block) - 16
		if bStart < 0 {
			bStart = 0
		}
		joinedBlock := strings.Join(block[bStart:], "\n")
		if trustDialogRe.MatchString(joinedBlock) || permissionDialogRe.MatchString(joinedBlock) {
			return nil
		}
	}
	if qHeaderIdx < 0 && !(hasWriteInOpt || hasCheckboxOpt || writeInActive || askStrongEvidenceRe.MatchString(footerText)) {
		return nil
	}

	title := ""
	if qHeaderIdx >= 0 {
		titleParts := []string{qFirstLine}
		for _, line := range block[1:firstOptIdx] {
			s := strings.TrimSpace(line)
			if s != "" && !peekNoiseRe.MatchString(s) && !boxBorderRe.MatchString(s) {
				titleParts = append(titleParts, s)
			}
		}
		title = joinWrappedLines(titleParts)
	} else {
		var hdrLines []string
		for _, l := range block[:firstOptIdx] {
			s := strings.TrimSpace(l)
			if s != "" && !peekNoiseRe.MatchString(s) && !boxBorderRe.MatchString(l) && !askQuestionSectionRe.MatchString(l) {
				hdrLines = append(hdrLines, s)
			}
		}
		var qLines []string
		for _, l := range hdrLines {
			if !strings.HasPrefix(l, "? ") {
				qLines = append(qLines, l)
			}
		}
		if len(qLines) == 0 {
			qLines = hdrLines
		}
		if len(qLines) > 0 {
			s := len(qLines) - 3
			if s < 0 {
				s = 0
			}
			title = joinWrappedLines(qLines[s:])
		} else {
			title = "Question"
		}
	}

	selectedIdx := 0
	for i, o := range rawOpts {
		if o.selected {
			selectedIdx = i
			break
		}
	}
	isMultiSelect := hasCheckboxOpt || askSpaceToggleRe.MatchString(footerText)

	options := make([]DialogOption, 0, len(rawOpts))
	var writeInIdx *int
	for idx, o := range rawOpts {
		label := joinWrappedLines(o.lines)
		desc := ""
		if len(o.indentedLines) > 0 {
			desc = joinWrappedLines(o.indentedLines)
		}
		checked := false
		if cb := askQuestionCheckboxRe.FindStringSubmatch(label); cb != nil {
			isMultiSelect = true
			checked = strings.TrimSpace(cb[1]) != ""
			label = strings.TrimSpace(cb[2])
		} else if sc := askQuestionSingleCheckRe.FindStringSubmatch(label); sc != nil {
			checked = true
			label = strings.TrimSpace(sc[1])
		}
		isWriteIn := askQuestionWriteInOptRe.MatchString(label)
		if isWriteIn && writeInIdx == nil {
			v := idx
			writeInIdx = &v
		}
		recommended := !isWriteIn && askQuestionRecommendedRe.MatchString(label)
		idxVal := idx
		selVal := idx == selectedIdx
		chkVal := checked
		recVal := recommended
		wiVal := isWriteIn
		options = append(options, DialogOption{
			Label:       label,
			Keys:        cursorRelativeKeys(idx, selectedIdx),
			Index:       &idxVal,
			Selected:    &selVal,
			Checked:     &chkVal,
			Recommended: &recVal,
			IsWriteIn:   &wiVal,
			Description: desc,
		})
	}

	canSkip := askCanSkipRe.MatchString(footerText) || writeInActive
	canBack := askCanBackRe.MatchString(footerText)
	canNext := askCanNextRe.MatchString(footerText)
	canReview := askCanReviewRe.MatchString(footerText)
	hasWriteIn := writeInIdx != nil || writeInActive

	return &PromptDialog{
		Kind:            "question",
		Title:           title,
		CommandOrDetail: "",
		Options:         options,
		QuestionMeta: &QuestionDialogMeta{
			SelectedIndex: selectedIdx,
			IsMultiSelect: isMultiSelect,
			HasWriteIn:    hasWriteIn,
			WriteInIndex:  writeInIdx,
			WriteInActive: writeInActive,
			WriteInDraft:  writeInDraft,
			CanSkip:       canSkip,
			CanBack:       canBack,
			CanNext:       canNext,
			CanReview:     canReview,
			QuestionIndex: qNum,
			QuestionTotal: qTotal,
		},
	}
}

func sliceTail(lines []string, n int) []string {
	if len(lines) <= n {
		return lines
	}
	return lines[len(lines)-n:]
}

func isEmptyOrPlaceholderInputBox(boxLines []string) bool {
	if len(boxLines) == 0 {
		return true
	}
	first := lstrip(boxLines[0])
	switch {
	case strings.HasPrefix(first, "❯"):
		first = strings.TrimSpace(strings.TrimPrefix(first, "❯"))
	case strings.HasPrefix(first, ">"):
		first = strings.TrimSpace(strings.TrimPrefix(first, ">"))
	default:
		return false
	}
	parts := make([]string, 0, len(boxLines))
	if first != "" {
		parts = append(parts, first)
	}
	for _, l := range boxLines[1:] {
		if s := strings.TrimSpace(l); s != "" {
			parts = append(parts, s)
		}
	}
	joined := strings.TrimSpace(strings.Join(parts, " "))
	return joined == "" || agyPlaceholderRe.MatchString(joined)
}

func looksLikeStepChecklistOrToolActivity(lines []string) bool {
	end := len(lines)
	for end > 0 {
		trimmed := strings.TrimSpace(lines[end-1])
		if trimmed == "" || peekNoiseRe.MatchString(trimmed) || boxBorderRe.MatchString(lines[end-1]) || promptRuleRe.MatchString(lines[end-1]) {
			end--
			continue
		}
		break
	}
	if end == 0 {
		return false
	}
	start := end
	for start > 0 {
		trimmed := strings.TrimSpace(lines[start-1])
		if trimmed == "" || peekNoiseRe.MatchString(trimmed) || boxBorderRe.MatchString(lines[start-1]) || promptRuleRe.MatchString(lines[start-1]) {
			break
		}
		start--
	}

	stepLines := 0
	toolSummaries := 0
	for i := start; i < end; i++ {
		l := lines[i]
		if agyStepSummaryRe.MatchString(l) {
			toolSummaries++
			continue
		}
		if promptStepItemRe.MatchString(l) || promptSpinnerMoreRe.MatchString(l) {
			stepLines++
			continue
		}
		if isSpinnerLine(l) || promptSpinnerSubRe.MatchString(l) || isIndentedStepContinuation(lines, i) {
			continue
		}
		return false
	}
	return stepLines >= 2 || (toolSummaries >= 1 && stepLines >= 1)
}

func detectPromptDialog(plainLines []string, box *promptBox) *PromptDialog {
	if len(plainLines) == 0 {
		return nil
	}

	workLines := append([]string(nil), plainLines...)
	if box == nil {
		stripped := stripDialogStatusline(workLines)
		if len(stripped) == 0 {
			return nil
		}
		if promptRuleRe.MatchString(stripped[len(stripped)-1]) {
			return nil
		}
		workLines = stripped
	}

	tail4 := sliceTail(workLines, 4)
	tail12 := sliceTail(workLines, 12)
	hasFooter := false
	for _, l := range tail4 {
		if dialogFooterRe.MatchString(l) {
			hasFooter = true
			break
		}
	}
	hasTrust := false
	for _, l := range tail12 {
		if trustDialogRe.MatchString(l) {
			hasTrust = true
			break
		}
	}
	if !hasFooter && !hasTrust {
		return nil
	}

	if box != nil {
		isInputBox := len(box.boxLines) > 0 &&
			hasAnyPrefix(lstrip(box.boxLines[0]), ">", "❯") &&
			!numberedOptRe.MatchString(box.boxLines[0])
		if isInputBox {
			if !dialogFooterRe.MatchString(box.footer) {
				return nil
			}
			if !dialogStrongFooterRe.MatchString(box.footer) {
				if promptBusyFooterRe.MatchString(box.footer) ||
					isEmptyOrPlaceholderInputBox(box.boxLines) ||
					(hasAnyPrefix(lstrip(box.boxLines[0]), ">", "❯") && busyAbove(plainLines, box.topIdx)) {
					return nil
				}
			}
		} else {
			var footerNonEmpty []string
			for _, l := range splitLines(box.footer) {
				if strings.TrimSpace(l) != "" {
					footerNonEmpty = append(footerNonEmpty, l)
				}
			}
			combined := make([]string, 0, len(box.boxLines)+len(footerNonEmpty))
			combined = append(combined, box.boxLines...)
			combined = append(combined, footerNonEmpty...)
			strippedCombined := stripDialogStatusline(combined)
			var cleanBoxTail []string
			if len(strippedCombined) > len(box.boxLines) {
				cleanBoxTail = strippedCombined[len(box.boxLines):]
			}
			candInput := make([]string, 0, len(box.boxLines)+len(cleanBoxTail))
			candInput = append(candInput, box.boxLines...)
			candInput = append(candInput, cleanBoxTail...)
			candidateLines := stripDialogStatusline(candInput)
			hasAskQ := len(candidateLines) > 0 && askQuestionFooterRe.MatchString(candidateLines[len(candidateLines)-1])
			hasStrongOrTrust := false
			anyPureBusyTail := false
			anyStrongTail := false
			for _, l := range cleanBoxTail {
				if dialogStrongFooterRe.MatchString(l) {
					anyStrongTail = true
					hasStrongOrTrust = true
				} else if promptBusyFooterRe.MatchString(l) {
					anyPureBusyTail = true
				}
				if trustDialogRe.MatchString(l) {
					hasStrongOrTrust = true
				}
			}
			hasPureBusyTail := anyPureBusyTail && !anyStrongTail
			if !hasStrongOrTrust {
				for _, l := range candidateLines {
					if promptStepItemRe.MatchString(l) || agyStepSummaryRe.MatchString(l) || promptSpinnerMoreRe.MatchString(l) {
						continue
					}
					if trustDialogRe.MatchString(l) {
						hasStrongOrTrust = true
						break
					}
					if !hasPureBusyTail && dialogStrongFooterRe.MatchString(l) {
						hasStrongOrTrust = true
						break
					}
				}
			}
			if !hasAskQ && !hasStrongOrTrust && busyAbove(plainLines, box.topIdx) {
				return nil
			}
			if len(cleanBoxTail) > 0 {
				tailHasFooter := false
				for _, l := range cleanBoxTail {
					if dialogFooterRe.MatchString(l) {
						tailHasFooter = true
						break
					}
				}
				if !tailHasFooter {
					return nil
				}
			}
			anyMatch := false
			for _, l := range box.boxLines {
				if dialogFooterRe.MatchString(l) || trustDialogRe.MatchString(l) {
					anyMatch = true
					break
				}
			}
			if !anyMatch {
				for _, l := range cleanBoxTail {
					if dialogFooterRe.MatchString(l) || trustDialogRe.MatchString(l) {
						anyMatch = true
						break
					}
				}
			}
			if !anyMatch {
				return nil
			}
			workLines = candidateLines
		}
	} else if strings.HasPrefix(workLines[len(workLines)-1], ">") && interruptedAbove(workLines[:len(workLines)-1]) {
		return nil
	} else {
		anyTail4Spinner := false
		for _, l := range tail4 {
			if isSpinnerLine(l) {
				anyTail4Spinner = true
				break
			}
		}
		tail2 := sliceTail(workLines, 2)
		anyStrongNonBusy := false
		anyBusyNonStrong := false
		for _, l := range tail2 {
			if dialogStrongFooterRe.MatchString(l) && !promptBusyFooterRe.MatchString(l) {
				anyStrongNonBusy = true
			}
			if promptBusyFooterRe.MatchString(l) && !dialogStrongFooterRe.MatchString(l) {
				anyBusyNonStrong = true
			}
		}
		anyStrongInTail4 := false
		anyBusyNonStrongInTail4 := false
		for _, l := range tail4 {
			if dialogStrongFooterRe.MatchString(l) {
				anyStrongInTail4 = true
			}
			if promptBusyFooterRe.MatchString(l) && !dialogStrongFooterRe.MatchString(l) {
				anyBusyNonStrongInTail4 = true
			}
		}
		if (busyAbove(workLines, len(workLines)) || anyTail4Spinner) && !anyStrongNonBusy {
			return nil
		}
		if anyBusyNonStrong || (anyBusyNonStrongInTail4 && !anyStrongInTail4 && !hasTrust) {
			return nil
		}
		if hasTrust && !hasFooter {
			for _, l := range tail4 {
				if hasAnyPrefix(lstrip(l), "›", "→") {
					return nil
				}
			}
		}
	}

	if askDlg := parseAskQuestionDialog(workLines); askDlg != nil {
		return askDlg
	}

	window := append([]string(nil), sliceTail(workLines, 16)...)
	var footerLines []string
	body := append([]string(nil), window...)
	for len(body) > 0 {
		last := body[len(body)-1]
		if dialogFooterRe.MatchString(last) &&
			!numberedOptRe.MatchString(last) &&
			!arrowOptRe.MatchString(last) &&
			!promptStepItemRe.MatchString(last) &&
			!agyStepSummaryRe.MatchString(last) &&
			!promptSpinnerMoreRe.MatchString(last) &&
			!strings.HasSuffix(strings.TrimSpace(last), "?") &&
			!trustDialogRe.MatchString(last) {
			footerLines = append([]string{last}, footerLines...)
			body = body[:len(body)-1]
		} else {
			break
		}
	}
	for len(body) > 0 && peekNoiseRe.MatchString(strings.TrimSpace(body[len(body)-1])) {
		body = body[:len(body)-1]
	}

	options := make([]DialogOption, 0)
	var optionIndices []int

	type numEntry struct {
		idx      int
		selected bool
		numStr   string
		label    string
	}
	var numbered []numEntry
	for idx, line := range body {
		if m := numberedOptRe.FindStringSubmatch(line); m != nil {
			numbered = append(numbered, numEntry{
				idx:      idx,
				selected: m[1] != "",
				numStr:   m[2],
				label:    strings.TrimSpace(m[3]),
			})
		}
	}

	if len(numbered) > 0 {
		for _, ne := range numbered {
			optionIndices = append(optionIndices, ne.idx)
			options = append(options, DialogOption{Label: ne.label, Keys: ne.numStr})
		}
	} else {
		var arrowIdxs []int
		for i, l := range body {
			if arrowOptRe.MatchString(l) {
				arrowIdxs = append(arrowIdxs, i)
			}
		}
		if len(arrowIdxs) > 0 {
			selectedIdx := arrowIdxs[len(arrowIdxs)-1]
			blockIdxs := []int{selectedIdx}
			for k := selectedIdx - 1; k >= 0; k-- {
				st := strings.TrimSpace(body[k])
				if strings.HasPrefix(body[k], "  ") && !strings.HasSuffix(st, "?") && !peekNoiseRe.MatchString(st) &&
					utf8.RuneCountInString(st) <= 80 && !strings.HasSuffix(st, ".") {
					blockIdxs = append([]int{k}, blockIdxs...)
				} else {
					break
				}
			}
			for k := selectedIdx + 1; k < len(body); k++ {
				st := strings.TrimSpace(body[k])
				if strings.HasPrefix(body[k], "  ") && !peekNoiseRe.MatchString(st) &&
					utf8.RuneCountInString(st) <= 80 && !strings.HasSuffix(st, ".") {
					blockIdxs = append(blockIdxs, k)
				} else {
					break
				}
			}
			selPos := 0
			for pos, bi := range blockIdxs {
				if bi == selectedIdx {
					selPos = pos
					break
				}
			}
			for pos, bi := range blockIdxs {
				optionIndices = append(optionIndices, bi)
				label := strings.TrimSpace(body[bi])
				if am := arrowOptRe.FindStringSubmatch(body[bi]); am != nil {
					label = strings.TrimSpace(am[2])
				}
				options = append(options, DialogOption{
					Label: label,
					Keys:  cursorRelativeKeys(pos, selPos),
				})
			}
		}
	}

	joinedWindow := strings.Join(window, "\n")
	kind := "choice"
	if permissionDialogRe.MatchString(joinedWindow) && !hooksReviewRe.MatchString(joinedWindow) {
		kind = "permission"
	} else if trustDialogRe.MatchString(joinedWindow) {
		kind = "trust"
	}

	if len(options) == 0 {
		if kind == "choice" {
			hasStrongFooter := false
			for _, fl := range footerLines {
				if dialogStrongFooterRe.MatchString(fl) {
					hasStrongFooter = true
					break
				}
			}
			if !hasStrongFooter || looksLikeStepChecklistOrToolActivity(body) {
				return nil
			}
		}
		hasEsc := false
		for _, fl := range footerLines {
			if escCancelOrExitRe.MatchString(fl) {
				hasEsc = true
				break
			}
		}
		if !hasEsc {
			for _, fl := range tail4 {
				if escCancelOrExitRe.MatchString(fl) {
					hasEsc = true
					break
				}
			}
		}
		if hasEsc {
			options = []DialogOption{
				{Label: "Confirm (Enter)", Keys: "Enter"},
				{Label: "Cancel (Esc)", Keys: "Escape"},
			}
		} else {
			options = []DialogOption{
				{Label: "Confirm (Enter)", Keys: "Enter"},
			}
		}
	}

	firstOptIdx := len(body)
	if len(optionIndices) > 0 {
		firstOptIdx = optionIndices[0]
		for _, idx := range optionIndices[1:] {
			if idx < firstOptIdx {
				firstOptIdx = idx
			}
		}
	}
	var headerLines []string
	for _, l := range body[:firstOptIdx] {
		s := strings.TrimSpace(l)
		if s != "" && !peekNoiseRe.MatchString(s) && !boxBorderRe.MatchString(l) {
			headerLines = append(headerLines, s)
		}
	}

	title := ""
	var detailLines []string
	qIdx := -1
	for i := len(headerLines) - 1; i >= 0; i-- {
		if strings.HasSuffix(headerLines[i], "?") ||
			trustDialogRe.MatchString(headerLines[i]) ||
			permissionDialogRe.MatchString(headerLines[i]) {
			qIdx = i
			break
		}
	}
	if qIdx >= 0 {
		title = headerLines[qIdx]
		for i, l := range headerLines {
			if i != qIdx {
				detailLines = append(detailLines, l)
			}
		}
	} else if len(headerLines) > 0 {
		title = headerLines[0]
		detailLines = headerLines[1:]
	} else if len(footerLines) > 0 {
		title = strings.TrimSpace(footerLines[0])
	} else {
		title = kind
	}

	if len(detailLines) > 6 {
		detailLines = detailLines[len(detailLines)-6:]
	}
	commandOrDetail := strings.TrimSpace(strings.Join(detailLines, "\n"))

	dlg := &PromptDialog{
		Kind:            kind,
		Title:           title,
		CommandOrDetail: commandOrDetail,
		Options:         options,
	}
	if kind == "trust" && IsWorkspaceTrustDialog(dlg) {
		dlg.WorkspaceTrust = true
		if tp := ExtractWorkspaceTrustPath(headerLines); tp != "" {
			dlg.TrustPath = tp
		}
	}
	return dlg
}
