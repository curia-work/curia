package transcript

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/curia-work/curia/internal/usage"
)

var (
	agyUserRequestRe        = regexp.MustCompile(`(?s)<USER_REQUEST>(.*?)</USER_REQUEST>`)
	agyAdditionalMetaRe     = regexp.MustCompile(`(?s)<ADDITIONAL_METADATA>(.*?)</ADDITIONAL_METADATA>`)
	agyUserSettingsChangeRe = regexp.MustCompile(`(?s)<USER_SETTINGS_CHANGE>(.*?)</USER_SETTINGS_CHANGE>`)
	agySystemPreambleRe     = regexp.MustCompile(`(?s)(?:The following is a <SYSTEM_MESSAGE> not actually sent by the user[^\n]*\n*\s*)?<SYSTEM_MESSAGE>.*?</SYSTEM_MESSAGE>`)
	agyModelSelectionRe     = regexp.MustCompile(`(?i)changed setting ` + "`" + `Model Selection` + "`" + ` from .*? to ([^.\n]+)\.`)
	agyUploadedImagesRe     = regexp.MustCompile(`(?i)The user has uploaded \d+ image\(s\):\s*((?:[ \t]*-\s+\S[^\n]*\n?)+)`)
	agySilentCmdRe          = regexp.MustCompile(`(?:^|[\s/"'&;|(])curia['"]?\s+silent(?:\s|$|['"&;|)])`)
	agyWorkerReportRe       = regexp.MustCompile(`(?:worker\s+的汇报|汇报)「([^」]+)」`)
	agyForwardedMsgRe       = regexp.MustCompile(`(?s)\[curia\]\s*(?:秘书转来的消息|(?:worker\s+\S+|\S+)\s*(?:的消息|委托给你的任务))(?:（不是用户在你窗口里打的字）)?[：:]?\s*(.*)`)
	agyDesktopUserMsgRe     = regexp.MustCompile(`(?s)\[curia\]\s*(?:用户从桌面端发来的消息|User message from desktop)(?:\s*(?:（[^）]*）|\([^)]*\)))?[：:]\s*(.*)`)
	agyDesktopUserHeaderRe  = regexp.MustCompile(`(?m)^[ \t]*\[curia\]\s*(?:用户从桌面端发来的消息|User message from desktop)(?:\s*(?:（[^）]*）|\([^)]*\)))?[：:]`)
	agyNonDesktopBoundaryRe = regexp.MustCompile(`(?m)\n[ \t]*\n[ \t]*(?:\[(?:curia|agentsec)(?:\s+(?:通知|进度|提醒|错误|watchdog|notice|error))\]|Task logs are available at:|Log:\s*file://)`)
	agyRedeliveredNoteRe    = regexp.MustCompile(`^(?:（这一条可能上一轮已贴过一次，那时那一轮因 API 错误中断了）|\(this one may have been shown once already, in a turn that broke off on an API error\))\s*\n?`)
	agySysTagBoundaryRe     = regexp.MustCompile(`(?i)</?SYSTEM_MESSAGE>`)
	agyBgTaskIDRe           = regexp.MustCompile(`(?i)^\s*(?:Created At:[^\n]*\n)?Tool is running as a background task with task id:\s*([^\s"'<>]+)`)
	agyTaskDescStartRe      = regexp.MustCompile(`(?m)^Task Description:\s*`)
	agyTaskFinishedRe       = regexp.MustCompile(`(?i)Task id "([^"]+)" (finished|was cancel(?:l)?ed) with result:`)
	agySenderRe             = regexp.MustCompile(`\bsender=([^\s\]]+)`)
	agyConvIDRe             = regexp.MustCompile(`["']?(?:conversationId|conversation_id)["']?\s*[:=]\s*["']?([A-Za-z0-9_.:/-]+)["']?`)
	agyInternalWatchRe      = regexp.MustCompile(`^\s*(?:cd\s+(?:'[^']+'|"[^"]+"|[^\s&;|()<>` + "`" + `]+)\s*&&\s*)?(?:(?:nohup|env|exec)\s+)*(?:(?:-u\s+[A-Za-z_][A-Za-z0-9_]*|[A-Za-z_][A-Za-z0-9_]*=\S+)\s+)*(?:['"]?(?:[^\s'"&;|()]*/)?python3?(?:\.\d+)?['"]?\s+)?['"]?(?:[^\s'"&;|()]*/)?(?:curia|agentsec|claudesec)['"]?\s+watch(?:\s+[^\s&;|()<>` + "`" + `]+)*\s*(?:(?:[0-9]*>>?|&>>?|<)\s*(?:&[0-9]+|[^\s&;|()<>` + "`" + `]+)\s*)*&?\s*$`)
	agyWatchOutputRe        = regexp.MustCompile(`(?i)(?:\[(?:curia|agentsec)(?:\s+通知|\s+提醒)?\]|(?:curia|agentsec)-shim:\s*empty response|已有一个\s*watch\s*在运行|another\s+watch\s+is\s+already)`)
	agyWatchDuplicateRe     = regexp.MustCompile(`(?i)(?:已有一个\s*watch\s*在运行|another\s+watch\s+is\s+already)`)
	agySyncWatchUMBRe       = regexp.MustCompile(`(?i)(?:\[(?:curia|agentsec)\s+(?:通知|错误|异常|提醒|notice|error|watchdog)\]|定时提醒|worker\s+report\s+"[^"]+")`)
	internalBgSysTextRe     = regexp.MustCompile(`(?i)^\s*(?:\[后台事件\]|\[(?:curia|agentsec)(?:\s+通知|\s+进度|\s+提醒)\]|The following system message was injected by a \w+ hook:)`)
	agySysLeadRe            = regexp.MustCompile(`^The following is a <SYSTEM_MESSAGE> not actually sent by the user[^\n]*\n*`)
	agySysInnerRe           = regexp.MustCompile(`(?s)<SYSTEM_MESSAGE>(.*)</SYSTEM_MESSAGE>`)
	agyTrailingLogRe        = regexp.MustCompile(`\n+Log:\s*file://\S+\s*$`)
	agyTypeFieldRe          = regexp.MustCompile(`(?m)^TYPE:\s*([A-Z_]+)\b`)
	agyHookInjectRe         = regexp.MustCompile(`^The following system message was injected by a \w+ hook:`)
	agyExitZeroRe           = regexp.MustCompile(`Command exited with code 0\b`)
	agyExitNonZeroRe        = regexp.MustCompile(`Command exited with code [1-9]\d*\b`)
	agyFailedErrRe          = regexp.MustCompile(`(?i)(?:^|\n)\s*(?:Status:\s*FAILED|Error:|Task failed\b)`)
	codexBgSessionRe        = regexp.MustCompile(`(?i)(?:Process|Background terminal)\s+running\s+with\s+session\s+ID\s+([A-Za-z0-9_.:-]+)`)
	codexBgExitRe           = regexp.MustCompile(`(?i)Process\s+exited\s+with\s+code\s+(-?\d+)`)
	claudeTaskNotifIDRe     = regexp.MustCompile(`<task-id>([^<]+)</task-id>`)
	claudeTaskNotifStatusRe = regexp.MustCompile(`<status>([^<]+)</status>`)
	claudeTaskNotifSumRe    = regexp.MustCompile(`(?s)<summary>(.*?)</summary>`)
)

var agyBgCapableTools = map[string]bool{
	"":             true,
	"run_command":  true,
	"schedule":     true,
	"run_workflow": true,
}

func extractTaskDescription(text string) string {
	loc := agyTaskDescStartRe.FindStringIndex(text)
	if loc == nil {
		return ""
	}
	rest := text[loc[1]:]
	if idx := strings.Index(rest, "\nTask logs are available at:"); idx >= 0 {
		rest = rest[:idx]
	}
	return strings.TrimSpace(rest)
}

func isInternalWatchCommand(cmdLine, taskDesc string) bool {
	for _, cand := range []string{cmdLine, taskDesc} {
		s := strings.TrimSpace(cand)
		if s != "" && agyInternalWatchRe.MatchString(s) {
			return true
		}
	}
	return false
}

func formatBgCmdTitle(summary, cmdLine, taskDesc string) (string, string, bool) {
	const limit = 76
	cleanSummary := collapseSpaces(summary)
	cleanCmd := collapseSpaces(cmdLine)
	cleanDesc := collapseSpaces(taskDesc)
	rawCmd := cleanCmd
	if rawCmd == "" {
		rawCmd = cleanDesc
	}
	if cleanSummary != "" {
		title := cleanSummary
		if len([]rune(title)) > limit {
			title = strings.TrimRight(truncateRunes(title, limit-1), " ") + "…"
		}
		detail := ""
		if rawCmd != "" && rawCmd != cleanSummary {
			detail = truncateRunes(rawCmd, 140)
		}
		return title, detail, false
	}
	if rawCmd != "" {
		title := rawCmd
		detail := ""
		if len([]rune(rawCmd)) > limit {
			title = strings.TrimRight(truncateRunes(rawCmd, limit-1), " ") + "…"
			detail = truncateRunes(rawCmd, 140)
		}
		return title, detail, false
	}
	return "Background command", "", true
}

func upsertSubtask(state *streamState, st LiveSubtask, callID string) {
	sid := strings.TrimSpace(st.ID)
	if sid == "" {
		sid = strings.TrimSpace(callID)
	}
	if sid == "" {
		return
	}
	existingIdx := -1
	if idx, ok := state.subtaskIndexByID[sid]; ok {
		existingIdx = idx
	} else if callID != "" {
		if mapped, ok := state.subtaskIDByCallID[callID]; ok {
			if idx, ok2 := state.subtaskIndexByID[mapped]; ok2 {
				existingIdx = idx
			}
		}
	}

	cleanTitle := truncateRunes(collapseSpaces(st.Title), 100)
	if cleanTitle == "" {
		cleanTitle = sid
	}
	cleanDetail := truncateRunes(collapseSpaces(st.Detail), 180)

	if existingIdx >= 0 && existingIdx < len(state.liveSubtasks) {
		cur := &state.liveSubtasks[existingIdx]
		if cleanTitle != "" && (cur.Title == "" || cur.Title == cur.ID || (cur.unknownCmd && !st.unknownCmd)) {
			cur.Title = cleanTitle
			if !st.unknownCmd {
				cur.unknownCmd = false
			}
		}
		if st.Status != "" {
			cur.Status = st.Status
		}
		if st.AgentType != "" && cur.AgentType == "" {
			cur.AgentType = st.AgentType
		}
		if cleanDetail != "" {
			cur.Detail = cleanDetail
		}
		if st.Timestamp != "" {
			cur.Timestamp = st.Timestamp
		}
		state.subtaskIndexByID[sid] = existingIdx
		if callID != "" {
			state.subtaskIDByCallID[callID] = cur.ID
		}
		return
	}

	entry := LiveSubtask{
		ID:         sid,
		Title:      cleanTitle,
		Kind:       st.Kind,
		Status:     st.Status,
		Engine:     st.Engine,
		AgentType:  st.AgentType,
		Detail:     cleanDetail,
		Timestamp:  st.Timestamp,
		unknownCmd: st.unknownCmd,
	}
	if entry.Kind == "" {
		entry.Kind = "subagent"
	}
	if entry.Status == "" {
		entry.Status = "running"
	}
	state.liveSubtasks = append(state.liveSubtasks, entry)
	if len(state.liveSubtasks) > 60 {
		drop := len(state.liveSubtasks) - 50
		state.liveSubtasks = state.liveSubtasks[drop:]
		shifted := make(map[string]int)
		for k, oldIdx := range state.subtaskIndexByID {
			ni := oldIdx - drop
			if ni >= 0 && ni < len(state.liveSubtasks) {
				shifted[k] = ni
			}
		}
		for i, item := range state.liveSubtasks {
			shifted[item.ID] = i
		}
		state.subtaskIndexByID = shifted
		for cid, target := range state.subtaskIDByCallID {
			if _, ok := state.subtaskIndexByID[target]; !ok {
				delete(state.subtaskIDByCallID, cid)
			}
		}
	} else {
		state.subtaskIndexByID[sid] = len(state.liveSubtasks) - 1
	}
	if callID != "" {
		state.subtaskIDByCallID[callID] = sid
	}
}

func getSubtaskEntry(state *streamState, key string) *LiveSubtask {
	k := strings.TrimSpace(key)
	if k == "" {
		return nil
	}
	if mapped, ok := state.subtaskIDByCallID[k]; ok {
		k = mapped
	}
	idx, ok := state.subtaskIndexByID[k]
	if !ok || idx < 0 || idx >= len(state.liveSubtasks) {
		return nil
	}
	return &state.liveSubtasks[idx]
}

func removeSubtask(state *streamState, key string) bool {
	k := strings.TrimSpace(key)
	if k == "" {
		return false
	}
	if mapped, ok := state.subtaskIDByCallID[k]; ok {
		k = mapped
	}
	idx, ok := state.subtaskIndexByID[k]
	if !ok || idx < 0 || idx >= len(state.liveSubtasks) {
		return false
	}
	removedID := state.liveSubtasks[idx].ID
	state.liveSubtasks = append(state.liveSubtasks[:idx], state.liveSubtasks[idx+1:]...)
	rebuilt := make(map[string]int)
	for ak, oldIdx := range state.subtaskIndexByID {
		if oldIdx == idx {
			continue
		}
		if oldIdx > idx {
			rebuilt[ak] = oldIdx - 1
		} else {
			rebuilt[ak] = oldIdx
		}
	}
	for i, item := range state.liveSubtasks {
		rebuilt[item.ID] = i
	}
	state.subtaskIndexByID = rebuilt
	for cid, target := range state.subtaskIDByCallID {
		if target == removedID {
			delete(state.subtaskIDByCallID, cid)
		} else if _, ok := state.subtaskIndexByID[target]; !ok {
			delete(state.subtaskIDByCallID, cid)
		}
	}
	return true
}

func aliasSubtaskID(state *streamState, oldKey, newID string) bool {
	nk := strings.TrimSpace(newID)
	ok := strings.TrimSpace(oldKey)
	if nk == "" || ok == "" {
		return false
	}
	if mapped, exists := state.subtaskIDByCallID[ok]; exists {
		ok = mapped
	}
	idx, exists := state.subtaskIndexByID[ok]
	if !exists || idx < 0 || idx >= len(state.liveSubtasks) {
		return false
	}
	state.subtaskIndexByID[nk] = idx
	return true
}

func updateSubtaskStatus(state *streamState, key, status, detail, ts string) bool {
	cur := getSubtaskEntry(state, key)
	if cur == nil {
		return false
	}
	cur.Status = status
	if cd := truncateRunes(collapseSpaces(detail), 180); cd != "" {
		cur.Detail = cd
	}
	if ts != "" {
		cur.Timestamp = ts
	}
	return true
}

func extractTextFromContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			switch it := item.(type) {
			case string:
				parts = append(parts, it)
			case map[string]any:
				if t, ok := it["text"].(string); ok {
					parts = append(parts, t)
				} else if c, ok := it["content"].(string); ok {
					parts = append(parts, c)
				}
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		if t, ok := v["text"]; ok && t != nil {
			return fmt.Sprint(t)
		}
		if c, ok := v["content"]; ok && c != nil {
			return fmt.Sprint(c)
		}
	}
	return ""
}

// ----- Source 1: agy -----

func purifyAgyUserInput(raw string, media any) (string, []string, string, bool) {
	modelDisplay := ""
	for _, m := range agyUserSettingsChangeRe.FindAllStringSubmatch(raw, -1) {
		if mm := agyModelSelectionRe.FindStringSubmatch(m[1]); mm != nil {
			modelDisplay = strings.TrimSpace(mm[1])
		}
	}

	var imgPaths []string
	seenImg := make(map[string]bool)
	for _, am := range agyAdditionalMetaRe.FindAllStringSubmatch(raw, -1) {
		if im := agyUploadedImagesRe.FindStringSubmatch(am[1]); im != nil {
			for _, ln := range splitLines(im[1]) {
				s := strings.TrimSpace(ln)
				if strings.HasPrefix(s, "- ") {
					p := strings.TrimSpace(s[2:])
					if p != "" && !seenImg[p] {
						seenImg[p] = true
						imgPaths = append(imgPaths, p)
					}
				}
			}
		}
	}
	if ml, ok := media.([]any); ok {
		for _, item := range ml {
			if mm, ok := item.(map[string]any); ok {
				uri := strings.TrimSpace(strVal(mm["uri"]))
				if uri == "" {
					uri = strings.TrimSpace(strVal(mm["path"]))
				}
				if uri != "" && !seenImg[uri] {
					seenImg[uri] = true
					imgPaths = append(imgPaths, uri)
				}
			}
		}
	}

	var cleanText string
	urMatches := agyUserRequestRe.FindAllStringSubmatch(raw, -1)
	if len(urMatches) > 0 {
		var parts []string
		for _, m := range urMatches {
			if seg := strings.TrimSpace(m[1]); seg != "" {
				parts = append(parts, seg)
			}
		}
		cleanText = strings.Join(parts, "\n\n")
	} else {
		stripped := agySystemPreambleRe.ReplaceAllString(raw, "")
		stripped = agyUserSettingsChangeRe.ReplaceAllString(stripped, "")
		stripped = agyAdditionalMetaRe.ReplaceAllString(stripped, "")
		cleanText = strings.TrimSpace(stripped)
	}

	isBootstrap := strings.HasPrefix(cleanText, "[curia] 秘书会话启动 / 重启 / 恢复初始化（不是用户说的话）")
	if len(imgPaths) > 0 && !isBootstrap {
		attLines := make([]string, len(imgPaths))
		for i, p := range imgPaths {
			attLines[i] = "- `" + p + "`"
		}
		attMD := strings.Join(attLines, "\n")
		if cleanText != "" {
			cleanText = cleanText + "\n\n附图：\n" + attMD
		} else {
			cleanText = "附图：\n" + attMD
		}
	}
	return cleanText, imgPaths, modelDisplay, isBootstrap
}

func extractAgySystemInner(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSpace(agySysLeadRe.ReplaceAllString(s, ""))
	if m := agySysInnerRe.FindStringSubmatch(s); m != nil {
		return strings.TrimSpace(m[1])
	}
	return s
}

// extractAgyDesktopUserMessages extracts all desktop user messages from an agy
// SYSTEM_MESSAGE or synchronous `curia watch` tool output. Supports both single
// messages and coalesced multi-message batches (`FormatEventBatch`) so consecutive
// desktop messages (including image-only or caption+image) are each preserved as
// distinct user turns in exact order.
func extractAgyDesktopUserMessages(raw string) []string {
	inner := extractAgySystemInner(raw)
	if inner == "" {
		return nil
	}
	cleaned := strings.ReplaceAll(inner, "\r\n", "\n")
	cleaned = agySysTagBoundaryRe.ReplaceAllString(cleaned, "\n")
	cleaned = strings.TrimSpace(agyTrailingLogRe.ReplaceAllString(cleaned, ""))
	if cleaned == "" {
		return nil
	}
	locs := agyDesktopUserHeaderRe.FindAllStringIndex(cleaned, -1)
	if len(locs) == 0 {
		return nil
	}
	out := make([]string, 0, len(locs))
	for i, loc := range locs {
		start := loc[1]
		end := len(cleaned)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		seg := cleaned[start:end]
		if b := agyNonDesktopBoundaryRe.FindStringIndex(seg); b != nil {
			seg = seg[:b[0]]
		}
		seg = strings.TrimSpace(agyTrailingLogRe.ReplaceAllString(seg, ""))
		seg = strings.TrimSpace(agyRedeliveredNoteRe.ReplaceAllString(seg, ""))
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func nextUniqueAgyTurnID(state *streamState, base string, seq int) string {
	cand := base
	if seq > 0 {
		cand = fmt.Sprintf("%s-%d", base, seq+1)
	}
	if _, exists := state.headingByTurn[cand]; !exists {
		return cand
	}
	for n := seq + 2; ; n++ {
		next := fmt.Sprintf("%s-%d", base, n)
		if _, exists := state.headingByTurn[next]; !exists {
			return next
		}
	}
}

func appendAgyDesktopUserTurns(state *streamState, stepKey int, ts string, msgs []string) {
	if len(msgs) == 0 {
		return
	}
	state.agyBgPendingTurn = nil
	state.agyBgPromoted = false
	state.agyBgSilent = false
	state.agyBgTurnIdx = -1
	state.agyRoundKind = "user"
	state.agyUserRoundDone = false
	state.liveThinking = ""
	base := fmt.Sprintf("agy-step-%d", stepKey)
	for i, body := range msgs {
		blocks, heading := SplitMarkdownBlocks(body, "", 0)
		turnID := nextUniqueAgyTurnID(state, base, i)
		state.turns = append(state.turns, &Turn{
			TurnID:    turnID,
			Role:      "user",
			Timestamp: ts,
			Blocks:    blocks,
		})
		state.headingByTurn[turnID] = heading
	}
}

func classifyAgySystemMessage(raw string) (string, string) {
	inner := extractAgySystemInner(raw)
	if inner == "" {
		return "hook", ""
	}
	if msgs := extractAgyDesktopUserMessages(raw); len(msgs) > 0 {
		return "desktop_user", msgs[0]
	}
	cleaned := strings.TrimSpace(agyTrailingLogRe.ReplaceAllString(strings.ReplaceAll(inner, "\r\n", "\n"), ""))
	if fm := agyForwardedMsgRe.FindStringSubmatch(cleaned); fm != nil {
		if body := strings.TrimSpace(fm[1]); body != "" {
			return "forwarded", "[秘书转达] " + body
		}
	}
	if wm := agyWorkerReportRe.FindStringSubmatch(cleaned); wm != nil {
		wname := strings.TrimSpace(wm[1])
		rtype := ""
		if tm := agyTypeFieldRe.FindStringSubmatch(cleaned); tm != nil {
			rtype = strings.ToUpper(tm[1])
		}
		suffix := "（" + wname + "）"
		if rtype != "" {
			suffix = fmt.Sprintf("（%s · %s）", wname, rtype)
		}
		return "bg_event", "[后台事件] 收到 worker 汇报" + suffix
	}
	if strings.Contains(cleaned, "[curia 提醒]") || strings.Contains(cleaned, "定时提醒") {
		return "bg_event", "[后台事件] 定时提醒触发"
	}
	if agyHookInjectRe.MatchString(cleaned) {
		return "hook", ""
	}
	if strings.Contains(cleaned, "Task id ") &&
		(strings.Contains(cleaned, "finished with result:") ||
			strings.Contains(cleaned, "was canceled with result:") ||
			strings.Contains(cleaned, "was cancelled with result:")) {
		return "bg_event", "[后台事件] 后台任务完成"
	}
	return "bg_event", "[后台事件] 系统后台唤醒"
}

func isSyncWatchUMBEvent(text string) bool {
	if agySyncWatchUMBRe.MatchString(text) {
		return true
	}
	return agyWorkerReportRe.MatchString(text) || agyForwardedMsgRe.MatchString(text)
}

func agyToolCallsHaveSilent(rawTCs []any) bool {
	for _, item := range rawTCs {
		tc, ok := item.(map[string]any)
		if !ok {
			continue
		}
		tname := strings.ToLower(strVal(tc["name"]))
		if tname != "run_command" && tname != "bash" && tname != "shell" && tname != "exec_command" {
			continue
		}
		if args, ok := tc["args"].(map[string]any); ok {
			cmd := strVal(unwrapAgyArg(args["CommandLine"]))
			if cmd == "" {
				cmd = strVal(unwrapAgyArg(args["command"]))
			}
			if agySilentCmdRe.MatchString(cmd) {
				return true
			}
		}
	}
	return false
}

func (s *Streamer) hydrateAgyEntry(state *streamState, entry map[string]any, lineNo int) map[string]any {
	truncRaw, ok := entry["truncated_fields"].([]any)
	if !ok || len(truncRaw) == 0 || state.agyFullIndex == nil {
		return entry
	}
	var stepPtr *int
	if sf, ok := entry["step_index"].(float64); ok {
		v := int(sf)
		stepPtr = &v
	}
	ln := lineNo
	full := state.agyFullIndex.fetch(stepPtr, &ln)
	if full == nil {
		return entry
	}
	merged := cloneMap(entry)
	for _, item := range truncRaw {
		if fname, ok := item.(string); ok {
			if val, exists := full[fname]; exists {
				merged[fname] = val
			}
		}
	}
	delete(merged, "truncated_fields")
	return merged
}

func (s *Streamer) consumeAgyEntry(state *streamState, entry map[string]any, lineNo int) {
	entry = s.hydrateAgyEntry(state, entry, lineNo)
	etype := strings.ToUpper(strVal(entry["type"]))
	ts := strVal(entry["created_at"])
	if ts == "" {
		ts = strVal(entry["timestamp"])
	}
	stepKey := lineNo
	if sf, ok := entry["step_index"].(float64); ok {
		stepKey = int(sf)
	}

	switch etype {
	case "USER_INPUT":
		rawContent := strVal(entry["content"])
		text, _, modelDisp, isBootstrap := purifyAgyUserInput(rawContent, entry["media"])
		if modelDisp != "" {
			state.liveModelDisplay = modelDisp
		}
		state.agyBgPendingTurn = nil
		state.agyBgPromoted = false
		state.agyBgSilent = false
		state.agyBgTurnIdx = -1
		state.agyRoundKind = "user"
		state.agyUserRoundDone = false
		state.agyPendingTCs = nil
		state.liveThinking = ""

		if text == "" || isBootstrap {
			return
		}
		turnID := nextUniqueAgyTurnID(state, fmt.Sprintf("agy-step-%d", stepKey), 0)
		blocks, heading := SplitMarkdownBlocks(text, "", 0)
		state.turns = append(state.turns, &Turn{
			TurnID:    turnID,
			Role:      "user",
			Timestamp: ts,
			Blocks:    blocks,
		})
		state.headingByTurn[turnID] = heading

	case "SYSTEM_MESSAGE":
		rawContent := strings.TrimSpace(strVal(entry["content"]))
		if rawContent == "" {
			return
		}
		innerSys := extractAgySystemInner(rawContent)
		finTID := ""
		if tm := agyTaskFinishedRe.FindStringSubmatch(innerSys); tm != nil {
			finTID = strings.TrimSpace(tm[1])
			finAction := strings.ToLower(strings.TrimSpace(tm[2]))
			isCanceled := strings.HasPrefix(finAction, "was cancel")
			if finTID != "" && !state.ignoredSubtaskIDs[finTID] {
				curEntry := getSubtaskEntry(state, finTID)
				if curEntry != nil && curEntry.unknownCmd && (isCanceled || agyWatchOutputRe.MatchString(innerSys)) {
					removeSubtask(state, finTID)
					state.ignoredSubtaskIDs[finTID] = true
				} else if isCanceled {
					updateSubtaskStatus(state, finTID, "done", "", ts)
				} else {
					exitedZero := agyExitZeroRe.MatchString(innerSys)
					exitedNonZero := agyExitNonZeroRe.MatchString(innerSys)
					isErr := exitedNonZero || (!exitedZero && agyFailedErrRe.MatchString(innerSys))
					stStr := "done"
					if isErr {
						stStr = "error"
					}
					updateSubtaskStatus(state, finTID, stStr, "", ts)
				}
			}
		}
		if sm := agySenderRe.FindStringSubmatch(innerSys); sm != nil {
			senderID := strings.TrimSpace(sm[1])
			if senderID != "" && senderID != finTID && !state.ignoredSubtaskIDs[senderID] {
				curEntry := getSubtaskEntry(state, senderID)
				if curEntry != nil && curEntry.unknownCmd && agyWatchOutputRe.MatchString(innerSys) {
					removeSubtask(state, senderID)
					state.ignoredSubtaskIDs[senderID] = true
				} else {
					stStr := "done"
					if agyExitNonZeroRe.MatchString(innerSys) {
						stStr = "error"
					}
					updateSubtaskStatus(state, senderID, stStr, "", ts)
				}
			}
		}

		if desktopMsgs := extractAgyDesktopUserMessages(rawContent); len(desktopMsgs) > 0 {
			appendAgyDesktopUserTurns(state, stepKey, ts, desktopMsgs)
			return
		}
		smKind, smLabel := classifyAgySystemMessage(rawContent)
		if smKind == "desktop_user" && smLabel != "" {
			appendAgyDesktopUserTurns(state, stepKey, ts, []string{smLabel})
			return
		}
		if state.agyRoundKind == "user" && !state.agyUserRoundDone {
			return
		}
		if smKind == "hook" && strings.Contains(innerSys, "PostInvocation hook:") && state.agyRoundKind == "background" && state.agyBgSilent {
			// PostInvocation hook (e.g. watch_heal) continuing an already-silenced background round:
			// keep agyBgSilent armed so any trailing acknowledgement text is also suppressed.
			state.agyBgRoundDone = false
			return
		}
		if state.agyRoundKind != "background" || state.agyBgRoundDone {
			state.agyRoundKind = "background"
			state.agyBgRoundDone = false
			state.agyBgPromoted = false
			state.agyBgSilent = false
			state.agyBgTurnIdx = -1
			state.agyBgPendingTurn = nil
			state.agyBgPendingHead = ""
			state.agyBgTriggerLabel = smLabel
			state.agyBgTriggerTS = ts
			state.agyBgStepKey = stepKey
		} else if smLabel != "" && (state.agyBgTriggerLabel == "" ||
			state.agyBgTriggerLabel == "[后台事件] 系统后台唤醒" ||
			state.agyBgTriggerLabel == "[后台事件] 后台任务完成") {
			state.agyBgTriggerLabel = smLabel
			if ts != "" {
				state.agyBgTriggerTS = ts
			}
		}
		if smKind == "forwarded" && smLabel != "" {
			blocks, _ := SplitMarkdownBlocks(smLabel, "", 0)
			for i := range blocks {
				blocks[i].SectionHeading = ""
			}
			turnID := fmt.Sprintf("agy-step-%d", stepKey)
			state.turns = append(state.turns, &Turn{
				TurnID:    turnID,
				Role:      "system",
				Timestamp: ts,
				Blocks:    blocks,
			})
			state.headingByTurn[turnID] = ""
			state.agyBgPromoted = true
			state.agyBgTriggerLabel = ""
		}

	case "PLANNER_RESPONSE":
		if rawM := strVal(entry["model"]); rawM != "" {
			prevM := state.liveModel
			state.liveModel = rawM
			disp := FormatAgyModelDisplay(rawM, "")
			if disp != rawM || prevM != rawM {
				state.liveModelDisplay = disp
			}
		}
		pIn := usage.SafeInt(entry["input_tokens"])
		pCC := usage.SafeInt(entry["cache_creation_tokens"])
		if pCC == 0 {
			pCC = usage.SafeInt(entry["cache_creation_input_tokens"])
		}
		pCR := usage.SafeInt(entry["cache_read_tokens"])
		if pCR == 0 {
			pCR = usage.SafeInt(entry["cache_read_input_tokens"])
		}
		pOut := usage.SafeInt(entry["output_tokens"])
		if pIn != 0 || pCC != 0 || pCR != 0 || pOut != 0 {
			state.metricsInput += pIn
			state.metricsCacheCreation += pCC
			state.metricsCacheRead += pCR
			state.metricsOutput += pOut
			if pIn != 0 || pCC != 0 || pCR != 0 {
				state.metricsLastCtx = pIn + pCC + pCR
			}
		}
		if th := collapseSpaces(strVal(entry["thinking"])); th != "" {
			state.liveThinking = truncateRunes(th, 240)
		}

		text := strVal(entry["content"])
		if text == "" {
			text = strVal(entry["response"])
		}
		if text == "" {
			text = strVal(entry["text"])
		}
		rawTCs, _ := entry["tool_calls"].([]any)
		hasText := strings.TrimSpace(text) != ""
		hasSilent := agyToolCallsHaveSilent(rawTCs)
		isRunningStep := strings.EqualFold(strings.TrimSpace(strVal(entry["status"])), "RUNNING")

		state.agyPendingTCs = nil
		var parsedCalls []ToolCall
		for tcI, rawItem := range rawTCs {
			tc, ok := rawItem.(map[string]any)
			if !ok {
				continue
			}
			tname := strVal(tc["name"])
			rawArgVal := tc["args"]
			if rawArgVal == nil {
				rawArgVal = tc["input"]
			}
			if rawArgVal == nil {
				rawArgVal = tc["arguments"]
			}
			targs, _ := rawArgVal.(map[string]any)
			if targs == nil {
				if unwrapped, ok := unwrapAgyArg(rawArgVal).(map[string]any); ok {
					targs = unwrapped
				}
			}
			unwrappedArgs := make(map[string]any, len(targs))
			for k, v := range targs {
				unwrappedArgs[k] = unwrapAgyArg(v)
			}

			if tname == "update_steps" || strings.HasSuffix(tname, ":update_steps") {
				rawStepsVal := unwrappedArgs["steps"]
				if s, ok := rawStepsVal.(string); ok {
					rawStepsVal = unwrapAgyArg(s)
				}
				if parsedSteps := NormalizeLiveStepsFromAny(rawStepsVal); len(parsedSteps) > 0 {
					state.liveSteps = parsedSteps
				}
			}

			tcID := strVal(tc["id"])
			if tcID == "" {
				tcID = fmt.Sprintf("agy-tc-%d-%d", stepKey, tcI)
			}
			preview := BuildToolPreview(tname, unwrappedArgs)
			detail := preview.Detail
			status := strings.ToUpper(strVal(entry["status"]))
			if status == "" {
				status = "DONE"
			}
			pendingCmdSummary := ""
			pendingCmdLine := ""

			switch tname {
			case "invoke_subagent":
				role := strings.TrimSpace(strVal(unwrappedArgs["Role"]))
				agentType := strings.TrimSpace(strVal(unwrappedArgs["TypeName"]))
				title := role
				if title == "" {
					title = agentType
				}
				if title == "" {
					title = "Subagent"
				}
				upsertSubtask(state, LiveSubtask{
					ID:        tcID,
					Title:     title,
					Kind:      "subagent",
					Status:    "running",
					Engine:    "agy",
					AgentType: agentType,
					Detail:    truncateRunes(collapseSpaces(strVal(unwrappedArgs["Prompt"])), 140),
					Timestamp: ts,
				}, tcID)
			case "swarm":
				swAction := strings.ToLower(strings.TrimSpace(strVal(unwrappedArgs["action"])))
				swName := strings.TrimSpace(strVal(unwrappedArgs["name"]))
				swBrief := truncateRunes(collapseSpaces(strVal(unwrappedArgs["brief"])), 140)
				if swAction == "add" && swName != "" {
					if swTasks, ok := unwrappedArgs["tasks"].([]any); ok && len(swTasks) > 0 {
						for idxSW, taskSlice := range swTasks {
							wLabel := fmt.Sprintf("%s-%d", swName, idxSW+1)
							det := fmt.Sprint(taskSlice)
							if swBrief != "" {
								det = fmt.Sprintf("%s — %s", det, swBrief)
							}
							cid := ""
							if idxSW == 0 {
								cid = tcID
							}
							upsertSubtask(state, LiveSubtask{
								ID:        "swarm:" + wLabel,
								Title:     wLabel,
								Kind:      "swarm",
								Status:    "running",
								Engine:    "agy",
								AgentType: "swarm",
								Detail:    truncateRunes(det, 140),
								Timestamp: ts,
							}, cid)
						}
					} else if swN := int(usage.SafeInt(unwrappedArgs["n"])); swN > 1 {
						if swN > 20 {
							swN = 20
						}
						for idxSW := 1; idxSW <= swN; idxSW++ {
							wLabel := fmt.Sprintf("%s-%d", swName, idxSW)
							cid := ""
							if idxSW == 1 {
								cid = tcID
							}
							upsertSubtask(state, LiveSubtask{
								ID:        "swarm:" + wLabel,
								Title:     wLabel,
								Kind:      "swarm",
								Status:    "running",
								Engine:    "agy",
								AgentType: "swarm",
								Detail:    swBrief,
								Timestamp: ts,
							}, cid)
						}
					} else {
						upsertSubtask(state, LiveSubtask{
							ID:        "swarm:" + swName,
							Title:     swName,
							Kind:      "swarm",
							Status:    "running",
							Engine:    "agy",
							AgentType: "swarm",
							Detail:    swBrief,
							Timestamp: ts,
						}, tcID)
					}
				} else if swAction == "kill" && swName != "" {
					updateSubtaskStatus(state, "swarm:"+swName, "done", "", ts)
				}
			case "manage_subagents":
				msAct := strings.ToLower(strings.TrimSpace(strVal(unwrappedArgs["Action"])))
				if msAct == "kill" {
					if cids, ok := unwrappedArgs["ConversationIds"].([]any); ok {
						for _, cid := range cids {
							updateSubtaskStatus(state, fmt.Sprint(cid), "done", "", ts)
						}
					}
				} else if msAct == "kill_all" {
					for i := range state.liveSubtasks {
						if state.liveSubtasks[i].Kind == "subagent" && state.liveSubtasks[i].Status == "running" {
							state.liveSubtasks[i].Status = "done"
						}
					}
				}
			case "manage_task":
				mtAct := strings.ToLower(strings.TrimSpace(strVal(unwrappedArgs["Action"])))
				mtID := strings.TrimSpace(strVal(unwrappedArgs["TaskId"]))
				if mtAct == "kill" && mtID != "" {
					updateSubtaskStatus(state, mtID, "done", "", ts)
				}
			case "run_command":
				pendingCmdLine = strings.TrimSpace(strVal(unwrappedArgs["CommandLine"]))
				pendingCmdSummary = strings.TrimSpace(strVal(unwrappedArgs["toolSummary"]))
				state.agyPendingCmds[tcID] = [2]string{pendingCmdSummary, pendingCmdLine}
			case "schedule":
				schedPrompt := collapseSpaces(strVal(unwrappedArgs["Prompt"]))
				if dur := usage.SafeInt(unwrappedArgs["DurationSeconds"]); dur > 0 {
					if schedPrompt != "" {
						pendingCmdSummary = fmt.Sprintf("Timer %ds: %s", dur, schedPrompt)
					} else {
						pendingCmdSummary = fmt.Sprintf("Timer %ds", dur)
					}
				} else if cron := strVal(unwrappedArgs["CronExpression"]); cron != "" {
					if schedPrompt != "" {
						pendingCmdSummary = fmt.Sprintf("Cron %s: %s", cron, schedPrompt)
					} else {
						pendingCmdSummary = fmt.Sprintf("Cron %s", cron)
					}
				} else if schedPrompt != "" {
					pendingCmdSummary = schedPrompt
				} else {
					pendingCmdSummary = "Scheduled task"
				}
				pendingCmdLine = schedPrompt
				state.agyPendingCmds[tcID] = [2]string{pendingCmdSummary, pendingCmdLine}
			case "run_workflow":
				wfDesc := collapseSpaces(strVal(unwrappedArgs["Description"]))
				wfPath := strings.TrimSpace(strVal(unwrappedArgs["ScriptPath"]))
				pendingCmdSummary = wfDesc
				if pendingCmdSummary == "" {
					if wfPath != "" {
						pendingCmdSummary = filepath.Base(wfPath)
					} else {
						pendingCmdSummary = "Workflow"
					}
				}
				pendingCmdLine = wfPath
				if pendingCmdLine == "" {
					pendingCmdLine = wfDesc
				}
				state.agyPendingCmds[tcID] = [2]string{pendingCmdSummary, pendingCmdLine}
			}

			state.agyPendingTCs = append(state.agyPendingTCs, agyPendingTC{
				id:         tcID,
				name:       tname,
				cmdSummary: pendingCmdSummary,
				cmdLine:    pendingCmdLine,
			})
			parsedCalls = append(parsedCalls, ToolCall{
				ID:         tcID,
				Name:       tname,
				Args:       unwrappedArgs,
				Purpose:    preview.Purpose,
				Summary:    preview.Summary,
				Command:    preview.Command,
				Detail:     detail,
				TargetPath: preview.TargetPath,
				Status:     status,
			})
			if tname != "" && tname != "update_steps" {
				state.liveActions = append(state.liveActions, LiveAction{
					Tool:   tname,
					Detail: detail,
					Status: status,
				})
			}
		}

		var turn *Turn
		var turnID string
		if (state.agyRoundKind == "background" || state.agyRoundKind == "") && (hasSilent || state.agyBgSilent) {
			// Background/non-user round invoked `curia silent`: suppress even when the model
			// also emitted brief parenthetical text (e.g. "（已静默处理）"), and retroactively
			// mark any earlier promoted turn from this same background round as silent.
			state.agyRoundKind = "background"
			state.agyBgSilent = true
			state.agyBgRoundDone = true
			state.agyBgPendingTurn = nil
			if state.agyBgPromoted && state.agyBgTurnIdx >= 0 && state.agyBgTurnIdx < len(state.turns) {
				state.turns[state.agyBgTurnIdx].Silent = true
			}
			if !isRunningStep {
				state.liveThinking = ""
			}
			return
		}
		if state.agyRoundKind == "background" && !state.agyBgPromoted {
			if !hasText {
				if state.agyBgPendingTurn == nil {
					state.agyBgPendingTurn = &Turn{
						TurnID:    fmt.Sprintf("agy-step-%d", stepKey),
						Role:      "assistant",
						Timestamp: ts,
						Blocks:    []Block{},
					}
					state.agyBgPendingHead = ""
				}
				pending := state.agyBgPendingTurn
				if ts != "" {
					pending.Timestamp = ts
				}
				for _, callObj := range parsedCalls {
					appendToolCallToTurn(pending, callObj, state.agyBgPendingHead)
				}
				reindexTurnBlocks(pending)
				if len(rawTCs) == 0 || hasSilent {
					state.agyBgRoundDone = true
					state.agyBgPendingTurn = nil
					if !isRunningStep {
						state.liveThinking = ""
					}
				}
				return
			}
			state.agyBgTriggerLabel = ""
			if state.agyBgPendingTurn != nil {
				turn = state.agyBgPendingTurn
				turnID = turn.TurnID
				if ts != "" {
					turn.Timestamp = ts
				}
				state.turns = append(state.turns, turn)
				state.headingByTurn[turnID] = state.agyBgPendingHead
				state.agyBgPendingTurn = nil
			} else {
				turnID = fmt.Sprintf("agy-step-%d", stepKey)
				turn = &Turn{TurnID: turnID, Role: "assistant", Timestamp: ts, Blocks: []Block{}}
				state.turns = append(state.turns, turn)
				state.headingByTurn[turnID] = ""
			}
			state.agyBgTurnIdx = len(state.turns) - 1
			state.agyBgPromoted = true
		} else {
			if len(state.turns) > 0 && state.turns[len(state.turns)-1].Role == "assistant" {
				turn = state.turns[len(state.turns)-1]
				turnID = turn.TurnID
				if ts != "" {
					turn.Timestamp = ts
				}
			} else {
				turnID = fmt.Sprintf("agy-step-%d", stepKey)
				turn = &Turn{TurnID: turnID, Role: "assistant", Timestamp: ts, Blocks: []Block{}}
				state.turns = append(state.turns, turn)
				state.headingByTurn[turnID] = ""
			}
		}

		curHeading := state.headingByTurn[turnID]
		if hasText {
			var newBlocks []Block
			newBlocks, curHeading = SplitMarkdownBlocks(text, curHeading, len(turn.Blocks))
			turn.Blocks = append(turn.Blocks, newBlocks...)
			state.headingByTurn[turnID] = curHeading
		}
		for _, callObj := range parsedCalls {
			appendToolCallToTurn(turn, callObj, curHeading)
		}
		reindexTurnBlocks(turn)

		if state.agyRoundKind == "background" {
			if len(rawTCs) == 0 || hasSilent {
				state.agyBgRoundDone = true
				if !isRunningStep {
					state.liveThinking = ""
				}
			}
		} else {
			if len(rawTCs) == 0 || hasSilent {
				state.agyUserRoundDone = true
				if !isRunningStep {
					state.liveThinking = ""
				}
			}
		}

	case "GENERIC":
		status := strings.ToUpper(strVal(entry["status"]))
		if status == "" {
			status = "DONE"
		}
		isError := status == "ERROR" || status == "FAILED"
		if ec, ok := entry["exit_code"].(float64); ok && int(ec) != 0 {
			isError = true
		}
		callID := strings.TrimSpace(strVal(entry["tool_call_id"]))
		outRaw := entry["content"]
		outText := extractTextFromContent(outRaw)

		var matchedTC *agyPendingTC
		if callID != "" {
			for i, ptc := range state.agyPendingTCs {
				if ptc.id == callID {
					cp := ptc
					matchedTC = &cp
					state.agyPendingTCs = append(state.agyPendingTCs[:i], state.agyPendingTCs[i+1:]...)
					break
				}
			}
		} else if len(state.agyPendingTCs) > 0 {
			probeDesc := ""
			if agyBgTaskIDRe.MatchString(outText) {
				probeDesc = extractTaskDescription(outText)
			}
			if probeDesc != "" {
				head := state.agyPendingTCs[0]
				if !agyBgCapableTools[head.name] || head.cmdLine != probeDesc {
					for i, ptc := range state.agyPendingTCs {
						if agyBgCapableTools[ptc.name] && ptc.cmdLine == probeDesc {
							cp := ptc
							matchedTC = &cp
							state.agyPendingTCs = append(state.agyPendingTCs[:i], state.agyPendingTCs[i+1:]...)
							break
						}
					}
				}
			}
			if matchedTC == nil {
				cp := state.agyPendingTCs[0]
				matchedTC = &cp
				state.agyPendingTCs = state.agyPendingTCs[1:]
			}
		}
		effCallID := callID
		matchedToolName := ""
		if matchedTC != nil {
			if effCallID == "" {
				effCallID = matchedTC.id
			}
			matchedToolName = matchedTC.name
		}

		if effCallID != "" {
			if mappedID, ok := state.subtaskIDByCallID[effCallID]; ok {
				mappedKind := ""
				if idx, ok2 := state.subtaskIndexByID[mappedID]; ok2 && idx >= 0 && idx < len(state.liveSubtasks) {
					mappedKind = state.liveSubtasks[idx].Kind
				}
				if cm := agyConvIDRe.FindStringSubmatch(outText); cm != nil {
					aliasSubtaskID(state, effCallID, strings.TrimSpace(cm[1]))
					if isError {
						updateSubtaskStatus(state, effCallID, "error", truncatePreview(outText, 160), ts)
					}
				} else if isError {
					updateSubtaskStatus(state, effCallID, "error", truncatePreview(outText, 160), ts)
				} else if mappedKind != "swarm" && (status == "DONE" || status == "COMPLETED") && !strings.Contains(strings.ToLower(outText), "background") {
					updateSubtaskStatus(state, effCallID, "done", truncatePreview(outText, 160), ts)
				}
			}
		}

		if agyBgCapableTools[matchedToolName] {
			if bgm := agyBgTaskIDRe.FindStringSubmatch(outText); bgm != nil {
				bgTID := strings.TrimSpace(bgm[1])
				taskDesc := extractTaskDescription(outText)
				var cmdSummary, cmdLine string
				if matchedTC != nil && (matchedToolName == "run_command" || matchedToolName == "schedule" || matchedToolName == "run_workflow") {
					cmdSummary = matchedTC.cmdSummary
					cmdLine = matchedTC.cmdLine
				} else if pair, ok := state.agyPendingCmds[effCallID]; ok {
					cmdSummary, cmdLine = pair[0], pair[1]
				}
				if isInternalWatchCommand(cmdLine, taskDesc) {
					state.ignoredSubtaskIDs[bgTID] = true
					if effCallID != "" {
						state.ignoredSubtaskIDs[effCallID] = true
					}
				} else {
					bgTitle, bgDetail, isUnknown := formatBgCmdTitle(cmdSummary, cmdLine, taskDesc)
					bgKind := "background_task"
					if matchedToolName == "schedule" {
						bgKind = "monitor"
					}
					upsertSubtask(state, LiveSubtask{
						ID:         bgTID,
						Title:      bgTitle,
						Kind:       bgKind,
						Status:     "running",
						Engine:     "agy",
						Detail:     bgDetail,
						Timestamp:  ts,
						unknownCmd: isUnknown,
					}, effCallID)
				}
			}
		}

		var watchCmdLine string
		if matchedTC != nil && (matchedToolName == "run_command" || matchedToolName == "schedule" || matchedToolName == "run_workflow") {
			watchCmdLine = matchedTC.cmdLine
		} else if pair, ok := state.agyPendingCmds[effCallID]; ok {
			watchCmdLine = pair[1]
		}
		watchTaskDesc := extractTaskDescription(outText)
		isWatchResult := isInternalWatchCommand(watchCmdLine, watchTaskDesc)

		var targetTurn *Turn
		if state.agyRoundKind == "background" && !state.agyBgPromoted && state.agyBgPendingTurn != nil {
			targetTurn = state.agyBgPendingTurn
		} else if len(state.turns) > 0 && state.turns[len(state.turns)-1].Role == "assistant" {
			targetTurn = state.turns[len(state.turns)-1]
		}
		if targetTurn != nil {
			attachToolResultToTurn(targetTurn, callID, outRaw, status, isError)
			if status == "RUNNING" && len(state.liveActions) > 0 {
				state.liveActions[len(state.liveActions)-1].Status = "RUNNING"
			}
		}
		// When `curia watch` returns synchronously (a queued desktop message or UMB event was
		// already waiting when the secretary re-armed `curia watch`), agy records the watch stdout
		// in a GENERIC tool result rather than a SYSTEM_MESSAGE. Guard against background-task
		// handoff outputs (`agyBgTaskIDRe`) so we never double-extract or prematurely reset state.
		if isWatchResult && !agyBgTaskIDRe.MatchString(outText) {
			if desktopMsgs := extractAgyDesktopUserMessages(outText); len(desktopMsgs) > 0 {
				appendAgyDesktopUserTurns(state, stepKey, ts, desktopMsgs)
			} else if trimmedOut := strings.TrimSpace(outText); trimmedOut != "" && !agyWatchDuplicateRe.MatchString(trimmedOut) && isSyncWatchUMBEvent(trimmedOut) {
				smKind, smLabel := classifyAgySystemMessage(trimmedOut)
				if state.agyRoundKind != "user" || state.agyUserRoundDone {
					state.agyRoundKind = "background"
				}
				state.agyBgSilent = false
				state.agyBgRoundDone = false
				state.agyBgPromoted = false
				state.agyBgTurnIdx = -1
				state.agyBgPendingTurn = nil
				state.agyBgPendingHead = ""
				state.agyBgTriggerLabel = smLabel
				state.agyBgTriggerTS = ts
				state.agyBgStepKey = stepKey
				if smKind == "forwarded" && smLabel != "" {
					blocks, _ := SplitMarkdownBlocks(smLabel, "", 0)
					for i := range blocks {
						blocks[i].SectionHeading = ""
					}
					turnID := nextUniqueAgyTurnID(state, fmt.Sprintf("agy-step-%d", stepKey), 0)
					state.turns = append(state.turns, &Turn{
						TurnID:    turnID,
						Role:      "system",
						Timestamp: ts,
						Blocks:    blocks,
					})
					state.headingByTurn[turnID] = ""
					state.agyBgPromoted = true
					state.agyBgTriggerLabel = ""
				}
			}
		}
	}
}

// ----- Source 2: claude -----

func (s *Streamer) consumeClaudeTaskNotification(state *streamState, text, ts string) {
	if !strings.Contains(text, "<task-notification>") {
		return
	}
	tm := claudeTaskNotifIDRe.FindStringSubmatch(text)
	if tm == nil {
		return
	}
	tid := strings.TrimSpace(tm[1])
	if state.ignoredSubtaskIDs[tid] {
		return
	}
	rawSt := "completed"
	if sm := claudeTaskNotifStatusRe.FindStringSubmatch(text); sm != nil {
		rawSt = strings.ToLower(strings.TrimSpace(sm[1]))
	}
	if rawSt == "running" {
		return
	}
	if cur := getSubtaskEntry(state, tid); cur != nil && cur.unknownCmd && agyWatchOutputRe.MatchString(text) {
		removeSubtask(state, tid)
		state.ignoredSubtaskIDs[tid] = true
		return
	}
	summary := ""
	if sm := claudeTaskNotifSumRe.FindStringSubmatch(text); sm != nil {
		summary = strings.TrimSpace(sm[1])
	}
	normSt := "done"
	if rawSt == "failed" || rawSt == "error" {
		normSt = "error"
	}
	updateSubtaskStatus(state, tid, normSt, truncateRunes(summary, 160), ts)
}

func (s *Streamer) consumeClaudeEntry(state *streamState, entry map[string]any, lineNo int) {
	etype := strings.ToLower(strVal(entry["type"]))
	ts := strVal(entry["timestamp"])
	msg, _ := entry["message"].(map[string]any)

	if etype == "queue-operation" {
		if rawQ, ok := entry["content"].(string); ok && strings.Contains(rawQ, "<task-notification>") {
			s.consumeClaudeTaskNotification(state, rawQ, ts)
		}
		return
	}
	if etype != "user" && etype != "assistant" && etype != "system" {
		return
	}

	switch etype {
	case "system":
		var raw any = entry["content"]
		if msg != nil {
			raw = msg["content"]
		}
		text := extractTextFromContent(raw)
		if strings.TrimSpace(text) == "" || internalBgSysTextRe.MatchString(text) {
			return
		}
		blocks, heading := SplitMarkdownBlocks(text, "", 0)
		tid := strVal(entry["uuid"])
		if tid == "" {
			tid = fmt.Sprintf("claude-sys-%d", lineNo)
		}
		state.turns = append(state.turns, &Turn{TurnID: tid, Role: "system", Timestamp: ts, Blocks: blocks})
		state.headingByTurn[tid] = heading
		state.lastClaudeMsgID = ""

	case "user":
		var rawContent any = entry["content"]
		if msg != nil {
			rawContent = msg["content"]
		}
		var toolResults []map[string]any
		var textParts []string
		switch rc := rawContent.(type) {
		case string:
			if strings.TrimSpace(rc) != "" {
				textParts = append(textParts, rc)
			}
		case []any:
			for _, part := range rc {
				switch p := part.(type) {
				case string:
					if strings.TrimSpace(p) != "" {
						textParts = append(textParts, p)
					}
				case map[string]any:
					ptype := strings.ToLower(strVal(p["type"]))
					if ptype == "tool_result" {
						toolResults = append(toolResults, p)
					} else if ptype == "text" || ptype == "input_text" {
						if t := strVal(p["text"]); strings.TrimSpace(t) != "" {
							textParts = append(textParts, t)
						}
					}
				}
			}
		}

		asyncResolved := make(map[string]bool)
		firstTUID := ""
		if len(toolResults) > 0 {
			for _, tr := range toolResults {
				cand := strVal(tr["tool_use_id"])
				if cand != "" {
					_, inSub := state.subtaskIDByCallID[cand]
					_, inCmd := state.claudePendingCmds[cand]
					if inSub || state.ignoredSubtaskIDs[cand] || inCmd {
						firstTUID = cand
						break
					}
				}
			}
			if firstTUID == "" {
				firstTUID = strVal(toolResults[0]["tool_use_id"])
			}
		}

		if tuResult, ok := entry["toolUseResult"].(map[string]any); ok {
			if isAsync, _ := tuResult["isAsync"].(bool); isAsync && strVal(tuResult["agentId"]) != "" {
				aid := strings.TrimSpace(strVal(tuResult["agentId"]))
				if firstTUID != "" && aliasSubtaskID(state, firstTUID, aid) {
					asyncResolved[firstTUID] = true
					updateSubtaskStatus(state, aid, "running", truncateRunes(strVal(tuResult["description"]), 160), ts)
				} else {
					title := strVal(tuResult["description"])
					if title == "" {
						title = "Subagent"
					}
					upsertSubtask(state, LiveSubtask{
						ID:        aid,
						Title:     title,
						Kind:      "subagent",
						Status:    "running",
						Engine:    "claude",
						Timestamp: ts,
					}, firstTUID)
					if firstTUID != "" {
						asyncResolved[firstTUID] = true
					}
				}
			} else if rid := strings.TrimSpace(strVal(tuResult["resumedAgentId"])); rid != "" {
				if !updateSubtaskStatus(state, rid, "running", "", ts) {
					title := strVal(tuResult["description"])
					if title == "" {
						title = "Subagent"
					}
					upsertSubtask(state, LiveSubtask{
						ID:        rid,
						Title:     title,
						Kind:      "subagent",
						Status:    "running",
						Engine:    "claude",
						Timestamp: ts,
					}, firstTUID)
				}
				if firstTUID != "" {
					asyncResolved[firstTUID] = true
				}
			} else if btid := strings.TrimSpace(strVal(tuResult["backgroundTaskId"])); btid != "" {
				pend := state.claudePendingCmds[firstTUID]
				resCmd := strings.TrimSpace(strVal(tuResult["command"]))
				resDesc := strings.TrimSpace(strVal(tuResult["description"]))
				effCmd := pend[1]
				if effCmd == "" {
					effCmd = resCmd
				}
				if state.ignoredSubtaskIDs[firstTUID] || isInternalWatchCommand(effCmd, "") {
					state.ignoredSubtaskIDs[btid] = true
					if firstTUID != "" {
						state.ignoredSubtaskIDs[firstTUID] = true
						asyncResolved[firstTUID] = true
					}
				} else if firstTUID != "" && aliasSubtaskID(state, firstTUID, btid) {
					asyncResolved[firstTUID] = true
				} else {
					effDesc := resDesc
					if effDesc == "" {
						effDesc = pend[0]
					}
					bgTitle, bgDetail, isUnknown := formatBgCmdTitle(effDesc, effCmd, "")
					upsertSubtask(state, LiveSubtask{
						ID:         btid,
						Title:      bgTitle,
						Kind:       "background_task",
						Status:     "running",
						Engine:     "claude",
						Detail:     bgDetail,
						Timestamp:  ts,
						unknownCmd: isUnknown,
					}, firstTUID)
					if firstTUID != "" {
						asyncResolved[firstTUID] = true
					}
				}
			} else if mtid := strings.TrimSpace(strVal(tuResult["taskId"])); mtid != "" && tuResult["timeoutMs"] != nil {
				pend := state.claudePendingCmds[firstTUID]
				resCmd := strings.TrimSpace(strVal(tuResult["command"]))
				resDesc := strings.TrimSpace(strVal(tuResult["description"]))
				effCmd := pend[1]
				if effCmd == "" {
					effCmd = resCmd
				}
				if state.ignoredSubtaskIDs[firstTUID] || isInternalWatchCommand(effCmd, "") {
					state.ignoredSubtaskIDs[mtid] = true
					if firstTUID != "" {
						state.ignoredSubtaskIDs[firstTUID] = true
						asyncResolved[firstTUID] = true
					}
				} else {
					effDesc := resDesc
					if effDesc == "" {
						effDesc = pend[0]
					}
					mTitle, mDetail, isUnknown := formatBgCmdTitle(effDesc, effCmd, "")
					if isUnknown {
						mTitle = "Monitor"
					}
					upsertSubtask(state, LiveSubtask{
						ID:         mtid,
						Title:      mTitle,
						Kind:       "monitor",
						Status:     "running",
						Engine:     "claude",
						Detail:     mDetail,
						Timestamp:  ts,
						unknownCmd: isUnknown,
					}, firstTUID)
					if firstTUID != "" {
						asyncResolved[firstTUID] = true
					}
				}
			}
		}

		if len(toolResults) > 0 {
			var asstTurn *Turn
			if len(state.turns) > 0 && state.turns[len(state.turns)-1].Role == "assistant" {
				asstTurn = state.turns[len(state.turns)-1]
			}
			for _, tr := range toolResults {
				outText := extractTextFromContent(tr["content"])
				tuID := strVal(tr["tool_use_id"])
				isErr, _ := tr["is_error"].(bool)
				if asstTurn != nil {
					attachToolResultToTurn(asstTurn, tuID, outText, "DONE", isErr)
				}
				if tuID != "" && !asyncResolved[tuID] {
					if _, exists := state.subtaskIDByCallID[tuID]; exists {
						stStr := "done"
						if isErr {
							stStr = "error"
						}
						updateSubtaskStatus(state, tuID, stStr, truncatePreview(outText, 160), ts)
					}
				}
			}
		}

		for _, tp := range textParts {
			if strings.Contains(tp, "<task-notification>") {
				s.consumeClaudeTaskNotification(state, tp, ts)
			}
		}

		if len(textParts) > 0 {
			state.liveThinking = ""
			combined := strings.Join(textParts, "\n\n")
			blocks, heading := SplitMarkdownBlocks(combined, "", 0)
			tid := strVal(entry["uuid"])
			if tid == "" {
				tid = fmt.Sprintf("claude-user-%d", lineNo)
			}
			state.turns = append(state.turns, &Turn{
				TurnID:    tid,
				Role:      "user",
				Timestamp: ts,
				Blocks:    blocks,
			})
			state.headingByTurn[tid] = heading
			state.lastClaudeMsgID = ""
		}

	case "assistant":
		msgID := ""
		if msg != nil {
			msgID = strVal(msg["id"])
			if m := strVal(msg["model"]); m != "" {
				state.liveModel = m
			}
			if u, ok := msg["usage"].(map[string]any); ok {
				cIn := usage.SafeInt(u["input_tokens"])
				cCC := usage.SafeInt(u["cache_creation_input_tokens"])
				if splitCC, ok := u["cache_creation"].(map[string]any); ok && len(splitCC) > 0 {
					sCC := usage.SafeInt(splitCC["ephemeral_5m_input_tokens"]) + usage.SafeInt(splitCC["ephemeral_1h_input_tokens"])
					if sCC > 0 || cCC == 0 {
						cCC = sCC
					}
				}
				cCR := usage.SafeInt(u["cache_read_input_tokens"])
				cOut := usage.SafeInt(u["output_tokens"])
				if msgID != "" && msgID == state.metricsClaudeLastID {
					state.metricsInput = max64(0, state.metricsInput-state.metricsClaudeLastPart[0])
					state.metricsCacheCreation = max64(0, state.metricsCacheCreation-state.metricsClaudeLastPart[1])
					state.metricsCacheRead = max64(0, state.metricsCacheRead-state.metricsClaudeLastPart[2])
					state.metricsOutput = max64(0, state.metricsOutput-state.metricsClaudeLastPart[3])
				}
				state.metricsInput += cIn
				state.metricsCacheCreation += cCC
				state.metricsCacheRead += cCR
				state.metricsOutput += cOut
				state.metricsClaudeLastID = msgID
				state.metricsClaudeLastPart = [4]int64{cIn, cCC, cCR, cOut}
				if cIn != 0 || cCC != 0 || cCR != 0 {
					state.metricsLastCtx = cIn + cCC + cCR
				}
			}
		}

		var rawContent any = entry["content"]
		if msg != nil {
			if c, exists := msg["content"]; exists {
				rawContent = c
			}
		}

		var turn *Turn
		var turnID string
		if len(state.turns) > 0 && state.turns[len(state.turns)-1].Role == "assistant" {
			turn = state.turns[len(state.turns)-1]
			turnID = turn.TurnID
			if ts != "" {
				turn.Timestamp = ts
			}
		} else {
			turnID = strVal(entry["uuid"])
			if turnID == "" {
				turnID = msgID
			}
			if turnID == "" {
				turnID = fmt.Sprintf("claude-asst-%d", lineNo)
			}
			turn = &Turn{TurnID: turnID, Role: "assistant", Timestamp: ts, Blocks: []Block{}}
			state.turns = append(state.turns, turn)
			state.headingByTurn[turnID] = ""
		}

		if msgID != "" {
			state.lastClaudeMsgID = msgID
		}
		curHeading := state.headingByTurn[turnID]

		var items []any
		switch rc := rawContent.(type) {
		case string:
			items = []any{map[string]any{"type": "text", "text": rc}}
		case []any:
			items = rc
		}

		hasToolUse := false
		for partI, rawPart := range items {
			if ps, ok := rawPart.(string); ok {
				if strings.TrimSpace(ps) != "" {
					var nb []Block
					nb, curHeading = SplitMarkdownBlocks(ps, curHeading, len(turn.Blocks))
					turn.Blocks = append(turn.Blocks, nb...)
				}
				continue
			}
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			ptype := strings.ToLower(strVal(part["type"]))
			switch ptype {
			case "text":
				if t := strVal(part["text"]); strings.TrimSpace(t) != "" {
					var nb []Block
					nb, curHeading = SplitMarkdownBlocks(t, curHeading, len(turn.Blocks))
					turn.Blocks = append(turn.Blocks, nb...)
				}
			case "thinking":
				if th := collapseSpaces(strVal(part["thinking"])); th != "" {
					state.liveThinking = truncateRunes(th, 240)
				}
			case "tool_use":
				hasToolUse = true
				tname := strVal(part["name"])
				tinput, _ := part["input"].(map[string]any)
				if tinput == nil {
					tinput = map[string]any{}
				}
				tuID := strVal(part["id"])
				if tuID == "" {
					tuID = fmt.Sprintf("claude-tu-%d-%d", lineNo, partI)
				}
				preview := BuildToolPreview(tname, tinput)
				detail := preview.Detail

				switch tname {
				case "TodoWrite":
					if todos, ok := tinput["todos"].([]any); ok {
						var parsedTodos []LiveStep
						for _, item := range todos {
							if tm, ok := item.(map[string]any); ok {
								title := strings.TrimSpace(strVal(tm["content"]))
								if title == "" {
									title = strings.TrimSpace(strVal(tm["activeForm"]))
								}
								if title != "" {
									parsedTodos = append(parsedTodos, LiveStep{
										Status: normalizeStepStatus(tm["status"]),
										Title:  title,
									})
								}
							}
						}
						if len(parsedTodos) > 0 {
							state.liveSteps = parsedTodos
							state.claudeHasTodoWrite = true
						}
					}
				case "TaskCreate":
					tid := strVal(tinput["id"])
					if tid == "" {
						tid = strconv.Itoa(state.claudeNextTaskID)
					}
					state.claudeNextTaskID++
					title := strings.TrimSpace(strVal(tinput["subject"]))
					if title == "" {
						title = strings.TrimSpace(strVal(tinput["description"]))
					}
					if title != "" {
						state.claudeTasks[tid] = LiveStep{Status: "pending", Title: title}
						found := false
						for _, existing := range state.claudeTaskOrder {
							if existing == tid {
								found = true
								break
							}
						}
						if !found {
							state.claudeTaskOrder = append(state.claudeTaskOrder, tid)
						}
						if !state.claudeHasTodoWrite {
							rebuildClaudeSteps(state)
						}
					}
				case "TaskUpdate":
					tid := strVal(tinput["taskId"])
					if tid == "" {
						tid = strVal(tinput["id"])
					}
					if task, exists := state.claudeTasks[tid]; exists {
						rawSt := strings.ToLower(strings.TrimSpace(strVal(tinput["status"])))
						if rawSt == "deleted" {
							delete(state.claudeTasks, tid)
						} else {
							if rawSt != "" {
								task.Status = normalizeStepStatus(rawSt)
							}
							if subj := strings.TrimSpace(strVal(tinput["subject"])); subj != "" {
								task.Title = subj
							}
							state.claudeTasks[tid] = task
						}
						if !state.claudeHasTodoWrite {
							rebuildClaudeSteps(state)
						}
					}
				case "Agent", "Task":
					desc := strings.TrimSpace(strVal(tinput["description"]))
					stype := strings.TrimSpace(strVal(tinput["subagent_type"]))
					title := desc
					if title == "" {
						title = stype
					}
					if title == "" {
						title = "Subagent"
					}
					upsertSubtask(state, LiveSubtask{
						ID:        tuID,
						Title:     title,
						Kind:      "subagent",
						Status:    "running",
						Engine:    "claude",
						AgentType: stype,
						Detail:    truncateRunes(collapseSpaces(strVal(tinput["prompt"])), 140),
						Timestamp: ts,
					}, tuID)
				case "Bash":
					cmdStr := strings.TrimSpace(strVal(tinput["command"]))
					cmdDesc := strings.TrimSpace(strVal(tinput["description"]))
					state.claudePendingCmds[tuID] = [2]string{cmdDesc, cmdStr}
					if isInternalWatchCommand(cmdStr, "") {
						state.ignoredSubtaskIDs[tuID] = true
					} else if bg, _ := tinput["run_in_background"].(bool); bg {
						bgTitle, bgDetail, isUnknown := formatBgCmdTitle(cmdDesc, cmdStr, "")
						upsertSubtask(state, LiveSubtask{
							ID:         tuID,
							Title:      bgTitle,
							Kind:       "background_task",
							Status:     "running",
							Engine:     "claude",
							Detail:     bgDetail,
							Timestamp:  ts,
							unknownCmd: isUnknown,
						}, tuID)
					}
				case "Monitor":
					cmdStr := strings.TrimSpace(strVal(tinput["command"]))
					cmdDesc := strings.TrimSpace(strVal(tinput["description"]))
					state.claudePendingCmds[tuID] = [2]string{cmdDesc, cmdStr}
					if isInternalWatchCommand(cmdStr, "") {
						state.ignoredSubtaskIDs[tuID] = true
					}
				case "TaskStop", "KillShell":
					stopID := strings.TrimSpace(strVal(tinput["task_id"]))
					if stopID == "" {
						stopID = strings.TrimSpace(strVal(tinput["shell_id"]))
					}
					if stopID != "" {
						updateSubtaskStatus(state, stopID, "done", "", ts)
					}
				}

				appendToolCallToTurn(turn, ToolCall{
					ID:         tuID,
					Name:       tname,
					Args:       tinput,
					Purpose:    preview.Purpose,
					Summary:    preview.Summary,
					Command:    preview.Command,
					Detail:     detail,
					TargetPath: preview.TargetPath,
					Status:     "DONE",
				}, curHeading)
				if tname != "" {
					state.liveActions = append(state.liveActions, LiveAction{
						Tool:   tname,
						Detail: detail,
						Status: "DONE",
					})
				}
			}
		}
		state.headingByTurn[turnID] = curHeading
		reindexTurnBlocks(turn)
		if msg != nil && strings.EqualFold(strVal(msg["stop_reason"]), "end_turn") && !hasToolUse {
			state.liveThinking = ""
		}
	}
}

func rebuildClaudeSteps(state *streamState) {
	steps := make([]LiveStep, 0, len(state.claudeTaskOrder))
	for _, k := range state.claudeTaskOrder {
		if st, ok := state.claudeTasks[k]; ok {
			steps = append(steps, st)
		}
	}
	state.liveSteps = steps
}

// ----- Source 3: codex -----

func (s *Streamer) consumeCodexEntry(state *streamState, entry map[string]any, lineNo int) {
	ts := strVal(entry["timestamp"])
	etype := strings.ToLower(strVal(entry["type"]))

	switch etype {
	case "response_item":
		if payload, ok := entry["payload"].(map[string]any); ok {
			s.consumeCodexPayload(state, payload, ts, lineNo)
		}
	case "event_msg":
		if payload, ok := entry["payload"].(map[string]any); ok {
			s.consumeCodexEvent(state, payload, ts, lineNo)
		}
	case "session_meta", "turn_context":
		if payload, ok := entry["payload"].(map[string]any); ok {
			if m := strVal(payload["model"]); m != "" {
				state.liveModel = m
			}
		}
	default:
		s.consumeCodexPayload(state, entry, ts, lineNo)
	}
}

func (s *Streamer) consumeCodexPayload(state *streamState, payload map[string]any, ts string, lineNo int) {
	ptype := strings.ToLower(strVal(payload["type"]))

	switch ptype {
	case "message":
		rawRole := strings.ToLower(strVal(payload["role"]))
		role := "system"
		if rawRole == "user" {
			role = "user"
		} else if rawRole == "assistant" {
			role = "assistant"
		}
		text := extractTextFromContent(payload["content"])
		if strings.TrimSpace(text) == "" {
			return
		}
		if role == "system" && internalBgSysTextRe.MatchString(text) {
			return
		}
		state.lastCodexRole = role
		state.lastCodexText = strings.TrimSpace(text)
		isCommentary := strings.EqualFold(strings.TrimSpace(strVal(payload["phase"])), "commentary")
		if role == "user" || (role == "assistant" && !isCommentary) {
			state.liveThinking = ""
		}
		if role == "assistant" && len(state.turns) > 0 && state.turns[len(state.turns)-1].Role == "assistant" {
			turn := state.turns[len(state.turns)-1]
			turnID := turn.TurnID
			if ts != "" {
				turn.Timestamp = ts
			}
			curHeading := state.headingByTurn[turnID]
			nb, nextH := SplitMarkdownBlocks(text, curHeading, len(turn.Blocks))
			turn.Blocks = append(turn.Blocks, nb...)
			state.headingByTurn[turnID] = nextH
			reindexTurnBlocks(turn)
		} else {
			blocks, heading := SplitMarkdownBlocks(text, "", 0)
			tid := strVal(payload["id"])
			if tid == "" {
				tid = fmt.Sprintf("codex-%s-%d", role, lineNo)
			}
			state.turns = append(state.turns, &Turn{
				TurnID:    tid,
				Role:      role,
				Timestamp: ts,
				Blocks:    blocks,
			})
			state.headingByTurn[tid] = heading
		}

	case "function_call", "custom_tool_call", "local_shell_call":
		var turn *Turn
		var turnID string
		if len(state.turns) > 0 && state.turns[len(state.turns)-1].Role == "assistant" {
			turn = state.turns[len(state.turns)-1]
			turnID = turn.TurnID
			if ts != "" {
				turn.Timestamp = ts
			}
		} else {
			turnID = strVal(payload["id"])
			if turnID == "" {
				turnID = fmt.Sprintf("codex-asst-%d", lineNo)
			}
			turn = &Turn{TurnID: turnID, Role: "assistant", Timestamp: ts, Blocks: []Block{}}
			state.turns = append(state.turns, turn)
			state.headingByTurn[turnID] = ""
		}

		tname := strVal(payload["name"])
		if tname == "" {
			tname = ptype
		}
		rawArgs := payload["arguments"]
		if rawArgs == nil {
			rawArgs = payload["input"]
		}
		if rawArgs == nil {
			rawArgs = payload["action"]
		}
		if rawArgs == nil {
			rawArgs = map[string]any{}
		}
		parsedArgs := rawArgs
		if sArgs, ok := rawArgs.(string); ok {
			var decoded any
			if json.Unmarshal([]byte(sArgs), &decoded) == nil {
				parsedArgs = decoded
			}
		}
		callID := strVal(payload["call_id"])
		if callID == "" {
			callID = strVal(payload["id"])
		}
		if callID == "" {
			callID = fmt.Sprintf("codex-tc-%d", lineNo)
		}

		argsMap, isMap := parsedArgs.(map[string]any)
		if isMap {
			switch strings.ToLower(tname) {
			case "update_plan":
				if planList, ok := argsMap["plan"].([]any); ok {
					var steps []LiveStep
					for _, item := range planList {
						if pm, ok := item.(map[string]any); ok {
							title := strings.TrimSpace(strVal(pm["step"]))
							if title == "" {
								title = strings.TrimSpace(strVal(pm["title"]))
							}
							if title != "" {
								steps = append(steps, LiveStep{
									Status: normalizeStepStatus(pm["status"]),
									Title:  title,
								})
							}
						}
					}
					if len(steps) > 0 {
						state.liveSteps = steps
					}
				}
			case "spawn_agent", "subagent", "invoke_subagent", "agent", "task":
				title := ""
				for _, k := range []string{"role", "description", "name", "agent_type"} {
					if v := strings.TrimSpace(strVal(argsMap[k])); v != "" {
						title = v
						break
					}
				}
				if title == "" {
					title = "Subagent"
				}
				det := strVal(argsMap["prompt"])
				if det == "" {
					det = strVal(argsMap["message"])
				}
				upsertSubtask(state, LiveSubtask{
					ID:        callID,
					Title:     title,
					Kind:      "subagent",
					Status:    "running",
					Engine:    "codex",
					AgentType: strVal(argsMap["agent_type"]),
					Detail:    truncateRunes(collapseSpaces(det), 140),
					Timestamp: ts,
				}, callID)
			case "exec_command", "shell", "shell_command", "local_shell_call":
				rawCmd := argsMap["cmd"]
				if rawCmd == nil {
					rawCmd = argsMap["command"]
				}
				cmdStr := ""
				if sl, ok := rawCmd.([]any); ok {
					parts := make([]string, len(sl))
					for i, x := range sl {
						parts[i] = fmt.Sprint(x)
					}
					cmdStr = strings.TrimSpace(strings.Join(parts, " "))
				} else if rawCmd != nil {
					cmdStr = strings.TrimSpace(fmt.Sprint(rawCmd))
				}
				cmdDesc := strings.TrimSpace(strVal(argsMap["description"]))
				if cmdDesc == "" {
					cmdDesc = strings.TrimSpace(strVal(argsMap["justification"]))
				}
				state.codexPendingCmds[callID] = [2]string{cmdDesc, cmdStr}
			case "write_stdin":
				if rawSID := argsMap["session_id"]; rawSID != nil {
					if sidVal := strings.TrimSpace(fmt.Sprint(rawSID)); sidVal != "" {
						state.codexPendingCmds[callID] = [2]string{"__write_stdin__", sidVal}
					}
				}
			}
		} else {
			argsMap = map[string]any{"raw": parsedArgs}
		}

		preview := BuildToolPreview(tname, parsedArgs)
		detail := preview.Detail
		appendToolCallToTurn(turn, ToolCall{
			ID:         callID,
			Name:       tname,
			Args:       argsMap,
			Purpose:    preview.Purpose,
			Summary:    preview.Summary,
			Command:    preview.Command,
			Detail:     detail,
			TargetPath: preview.TargetPath,
			Status:     "DONE",
		}, state.headingByTurn[turnID])
		reindexTurnBlocks(turn)
		state.liveActions = append(state.liveActions, LiveAction{
			Tool:   tname,
			Detail: detail,
			Status: "DONE",
		})

	case "function_call_output", "custom_tool_call_output":
		if len(state.turns) == 0 || state.turns[len(state.turns)-1].Role != "assistant" {
			return
		}
		output := payload["output"]
		rawStatus := strings.ToUpper(strVal(payload["status"]))
		if rawStatus == "" {
			rawStatus = "DONE"
		}
		var exitCode *int
		if ec, ok := payload["exit_code"].(float64); ok {
			v := int(ec)
			exitCode = &v
		}
		if exitCode == nil {
			if sOut, ok := output.(string); ok {
				tr := strings.TrimSpace(sOut)
				if strings.HasPrefix(tr, "{") && strings.HasSuffix(tr, "}") {
					var parsed map[string]any
					if json.Unmarshal([]byte(tr), &parsed) == nil {
						if meta, ok := parsed["metadata"].(map[string]any); ok {
							if ec, ok := meta["exit_code"].(float64); ok {
								v := int(ec)
								exitCode = &v
							}
						} else if ec, ok := parsed["exit_code"].(float64); ok {
							v := int(ec)
							exitCode = &v
						}
					}
				}
			} else if mOut, ok := output.(map[string]any); ok {
				if meta, ok := mOut["metadata"].(map[string]any); ok {
					if ec, ok := meta["exit_code"].(float64); ok {
						v := int(ec)
						exitCode = &v
					}
				} else if ec, ok := mOut["exit_code"].(float64); ok {
					v := int(ec)
					exitCode = &v
				}
			}
		}
		isErrFlag, _ := payload["is_error"].(bool)
		isError := isErrFlag || rawStatus == "ERROR" || rawStatus == "FAILED" || (exitCode != nil && *exitCode != 0)
		codexCID := strVal(payload["call_id"])
		attachToolResultToTurn(state.turns[len(state.turns)-1], codexCID, output, rawStatus, isError)

		if codexCID != "" {
			if _, ok := state.subtaskIDByCallID[codexCID]; ok {
				stStr := "done"
				if isError {
					stStr = "error"
				}
				updateSubtaskStatus(state, codexCID, stStr, truncatePreview(output, 160), ts)
			} else if pair, ok := state.codexPendingCmds[codexCID]; ok {
				delete(state.codexPendingCmds, codexCID)
				outStr := extractTextFromContent(output)
				if pair[0] == "__write_stdin__" && pair[1] != "" {
					bgSID := "codex-session:" + pair[1]
					if !state.ignoredSubtaskIDs[bgSID] {
						if em := codexBgExitRe.FindStringSubmatch(outStr); em != nil {
							ec, _ := strconv.Atoi(em[1])
							stStr := "done"
							if ec != 0 {
								stStr = "error"
							}
							updateSubtaskStatus(state, bgSID, stStr, "", ts)
						}
					}
				} else if bm := codexBgSessionRe.FindStringSubmatch(outStr); bm != nil {
					bgSID := "codex-session:" + strings.TrimSpace(bm[1])
					if isInternalWatchCommand(pair[1], pair[0]) {
						state.ignoredSubtaskIDs[bgSID] = true
						state.ignoredSubtaskIDs[codexCID] = true
					} else {
						bgTitle, bgDetail, isUnknown := formatBgCmdTitle(pair[0], pair[1], "")
						upsertSubtask(state, LiveSubtask{
							ID:         bgSID,
							Title:      bgTitle,
							Kind:       "background_task",
							Status:     "running",
							Engine:     "codex",
							Detail:     bgDetail,
							Timestamp:  ts,
							unknownCmd: isUnknown,
						}, codexCID)
					}
				}
			}
		}

	case "reasoning":
		if summary, ok := payload["summary"].([]any); ok {
			var parts []string
			for _, item := range summary {
				if sm, ok := item.(map[string]any); ok {
					if t := strVal(sm["text"]); t != "" {
						parts = append(parts, t)
					}
				}
			}
			if len(parts) > 0 {
				state.liveThinking = truncateRunes(collapseSpaces(strings.Join(parts, " ")), 240)
			}
		}
	}
}

func (s *Streamer) consumeCodexEvent(state *streamState, payload map[string]any, ts string, lineNo int) {
	ptype := strings.ToLower(strVal(payload["type"]))
	switch ptype {
	case "token_count":
		info, ok := payload["info"].(map[string]any)
		if !ok {
			return
		}
		if cw := usage.SafeInt(info["model_context_window"]); cw > 0 {
			v := cw
			state.metricsReportedWindow = &v
		}
		lastU, _ := info["last_token_usage"].(map[string]any)
		if lastU != nil {
			li := usage.SafeInt(lastU["input_tokens"])
			lc := usage.SafeInt(lastU["cached_input_tokens"])
			if li != 0 || lc != 0 {
				state.metricsLastCtx = max64(li, lc)
			}
		}
		if totU, ok := info["total_token_usage"].(map[string]any); ok {
			ti := usage.SafeInt(totU["input_tokens"])
			tc := usage.SafeInt(totU["cached_input_tokens"])
			to := usage.SafeInt(totU["output_tokens"])
			uncached := max64(0, ti-tc)
			if uncached != 0 || tc != 0 || to != 0 {
				state.metricsCodexHasTot = true
				state.metricsInput = max64(state.metricsInput, uncached)
				state.metricsCacheRead = max64(state.metricsCacheRead, tc)
				state.metricsOutput = max64(state.metricsOutput, to)
			}
		} else if !state.metricsCodexHasTot && lastU != nil {
			li := usage.SafeInt(lastU["input_tokens"])
			lc := usage.SafeInt(lastU["cached_input_tokens"])
			lo := usage.SafeInt(lastU["output_tokens"])
			state.metricsInput += max64(0, li-lc)
			state.metricsCacheRead += lc
			state.metricsOutput += lo
		}
	case "agent_reasoning":
		th := strVal(payload["text"])
		if th == "" {
			th = strVal(payload["message"])
		}
		if c := collapseSpaces(th); c != "" {
			state.liveThinking = truncateRunes(c, 240)
		}
	case "user_message", "agent_message":
		role := "assistant"
		if ptype == "user_message" {
			role = "user"
		}
		text := strings.TrimSpace(strVal(payload["message"]))
		if text == "" {
			text = strings.TrimSpace(strVal(payload["text"]))
		}
		if text == "" {
			return
		}
		if state.lastCodexRole == role && state.lastCodexText == text {
			return
		}
		state.lastCodexRole = role
		state.lastCodexText = text
		isCommentary := strings.EqualFold(strings.TrimSpace(strVal(payload["phase"])), "commentary")
		if role == "user" || (role == "assistant" && !isCommentary) {
			state.liveThinking = ""
		}
		if role == "assistant" && len(state.turns) > 0 && state.turns[len(state.turns)-1].Role == "assistant" {
			turn := state.turns[len(state.turns)-1]
			turnID := turn.TurnID
			if ts != "" {
				turn.Timestamp = ts
			}
			curHeading := state.headingByTurn[turnID]
			nb, nextH := SplitMarkdownBlocks(text, curHeading, len(turn.Blocks))
			turn.Blocks = append(turn.Blocks, nb...)
			state.headingByTurn[turnID] = nextH
			reindexTurnBlocks(turn)
		} else {
			blocks, heading := SplitMarkdownBlocks(text, "", 0)
			tid := fmt.Sprintf("codex-ev-%s-%d", role, lineNo)
			state.turns = append(state.turns, &Turn{
				TurnID:    tid,
				Role:      role,
				Timestamp: ts,
				Blocks:    blocks,
			})
			state.headingByTurn[tid] = heading
		}
	}
}

// ----- Source 4: curia reports/<worker>.log -----

func reportDirectionRole(direction string) string {
	low := strings.ToLower(strings.TrimSpace(direction))
	if low == "task" || strings.HasPrefix(low, "secretary→") || strings.HasPrefix(low, "secretary->") {
		return "user"
	}
	if strings.HasSuffix(low, "→secretary") || strings.HasSuffix(low, "->secretary") ||
		strings.Contains(low, "worker→") || strings.Contains(low, "worker->") {
		return "assistant"
	}
	return "system"
}

func (s *Streamer) finalizeOpenReport(state *streamState) {
	if state.reportOpen == nil {
		return
	}
	rawBody := strings.TrimRight(strings.Join(state.reportBodyLines, "\n"), " \t\r\n")
	direction := state.reportDirection
	fields := parseReportFields(rawBody)
	rtype := ""
	if tv, ok := fields["TYPE"]; ok {
		if m := reportTypeWord.FindString(tv); m != "" {
			rtype = strings.ToUpper(m)
		} else {
			rtype = "UNTYPED"
		}
	}
	heading := direction
	if rtype != "" {
		heading = fmt.Sprintf("%s (%s)", direction, rtype)
	}
	blk := Block{
		BlockIndex:     0,
		Type:           "report",
		SectionHeading: heading,
		RawMarkdown:    rawBody,
		ToolCalls:      []ToolCall{},
		Direction:      direction,
		ReportType:     rtype,
	}
	if len(fields) > 0 {
		blk.ReportFields = fields
	}
	state.reportOpen.Blocks = []Block{blk}
}

func (s *Streamer) consumeReportLines(state *streamState, lines []string) {
	for _, line := range lines {
		if m := reportHeaderRe.FindStringSubmatch(line); m != nil {
			ts := strings.TrimSpace(m[1])
			direction := strings.TrimSpace(m[2])
			role := reportDirectionRole(direction)
			turnIdx := len(state.turns)
			turn := &Turn{
				TurnID:    fmt.Sprintf("report-%d", turnIdx),
				Role:      role,
				Timestamp: ts,
				Blocks:    []Block{},
			}
			state.turns = append(state.turns, turn)
			state.reportOpen = turn
			state.reportDirection = direction
			state.reportBodyLines = nil
			s.finalizeOpenReport(state)
		} else if state.reportOpen != nil {
			state.reportBodyLines = append(state.reportBodyLines, line)
			s.finalizeOpenReport(state)
		}
	}
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
