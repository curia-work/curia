package hooks

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/transcript"
)

const (
	CursorFallbackModel = "gpt-5.6-sol-high"
	cursorAgentStart    = "[curia] Cursor agent, model "
)

var (
	modelBlockedRe  = regexp.MustCompile(`(?i)model.{0,20}(blocked|not available|cannot use)|(blocked|cannot use).{0,20}model`)
	cursorErrLineRe = regexp.MustCompile(`\b(Error|error|ERROR)\b|Blocked|blocked`)
)

// agentProtocol describes hook protocol semantics for the 3 active external engines: agy, codex, cursor.
type agentProtocol struct {
	name string
	nags int
}

func resolveProtocol(proto string) (*agentProtocol, bool) {
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "agy":
		return &agentProtocol{name: "agy", nags: 2}, true
	case "codex":
		return &agentProtocol{name: "codex", nags: 2}, true
	case "cursor":
		return &agentProtocol{name: "cursor", nags: 3}, true
	default:
		return nil, false
	}
}

func (p *agentProtocol) sessionID(data map[string]any) string {
	switch p.name {
	case "agy":
		return firstNonEmpty(asStr(data["conversationId"]), asStr(data["session_id"]), asStr(data["conversation_id"]))
	case "cursor":
		return firstNonEmpty(asStr(data["session_id"]), asStr(data["conversation_id"]))
	default:
		return firstNonEmpty(asStr(data["session_id"]), asStr(data["conversation_id"]), asStr(data["conversationId"]))
	}
}

func (p *agentProtocol) startReply(rules string) any {
	switch p.name {
	case "agy":
		return AgyInjectSteps(rules)
	case "codex":
		return map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "SessionStart",
				"additionalContext": rules,
			},
		}
	case "cursor":
		return map[string]any{"additional_context": rules}
	default:
		return map[string]any{}
	}
}

func (p *agentProtocol) stopEvent(data map[string]any) (status string, nagged int) {
	switch p.name {
	case "agy":
		reason := asStr(data["terminationReason"])
		status = "completed"
		if reason == "ERROR" {
			status = "error"
		} else if reason == "USER_CANCELED" {
			status = "aborted"
		}
		execNum := intField(data, "executionNum")
		if boolField(data, "continuationActive") && execNum < 1 {
			execNum = 1
		}
		return status, execNum
	case "codex":
		if boolField(data, "stop_hook_active") {
			return "completed", 1
		}
		return "completed", 0
	case "cursor":
		st := asStr(data["status"])
		if st == "" {
			st = "completed"
		}
		return st, intField(data, "loop_count")
	default:
		return "completed", 0
	}
}

func (p *agentProtocol) stopReply(reminder string) any {
	switch p.name {
	case "agy":
		if reminder != "" {
			return map[string]any{"decision": "continue", "reason": reminder}
		}
		return map[string]any{}
	case "codex":
		if reminder != "" {
			return map[string]any{"decision": "block", "reason": reminder}
		}
		return map[string]any{}
	case "cursor":
		if reminder != "" {
			return map[string]any{"followup_message": reminder}
		}
		return nil
	default:
		return nil
	}
}

// hookedWorker resolves the worker named by CURIA_WORKER (or fallbackArg if protocol was omitted in remote calls).
func (e *Engine) hookedWorker(fallbackName string) string {
	raw := strings.TrimSpace(e.getenv("CURIA_WORKER"))
	if raw == "" {
		raw = strings.TrimSpace(fallbackName)
	}
	if raw == "" {
		return ""
	}
	name := e.Registry.Resolve(raw)
	if w, err := e.Registry.Lookup(name, true); err == nil && w != nil {
		return name
	}
	return ""
}

// resolveProtocolAndWorker handles both `curia hook agent-start agy` (with CURIA_WORKER env)
// AND remote-style `curia hook agent-start <workerName>` where the worker's agent supplies the protocol.
func (e *Engine) resolveProtocolAndWorker(arg string) (*agentProtocol, string, bool) {
	if proto, ok := resolveProtocol(arg); ok {
		return proto, e.hookedWorker(""), true
	}
	// Fallback: arg might be a worker name (e.g. remote-agent or UDS compat).
	name := e.hookedWorker(arg)
	if name == "" {
		return nil, "", false
	}
	w, _ := e.Registry.Lookup(name, true)
	if w != nil {
		if proto, ok := resolveProtocol(w.String("agent")); ok {
			return proto, name, true
		}
	}
	return &agentProtocol{name: "agy", nags: 2}, name, true
}

func (e *Engine) agyWorkerWatchRules(name string) bool {
	b, err := os.ReadFile(filepath.Join(e.Home, "workers", name, "prompt.md"))
	if err != nil {
		return false
	}
	return strings.Contains(string(b), "curia watch")
}

func (e *Engine) hookAgentStart(arg string, data map[string]any) Result {
	proto, name, ok := e.resolveProtocolAndWorker(arg)
	if !ok {
		return Result{Known: true, Stderr: fmt.Sprintf("no agent speaks %s\n", arg), ExitCode: 1}
	}
	if name == "" {
		return Result{Known: true}
	}
	if proto.name == "agy" && AgyIsSubagent(data) {
		return jsonReply(map[string]any{})
	}
	sid := proto.sessionID(data)
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		staged := e.Registry.ReadSpawning(name)
		if staged != nil {
			if sid != "" {
				staged["session"] = sid
			}
			_ = e.Registry.WriteSpawningLocked(name, staged)
			return nil
		}
		rw := reg.Workers[name]
		if rw != nil {
			if sid != "" {
				rw["session"] = sid
			}
			if rw.String("status") == "WAITING_PERMISSION" && rw.String("permission_source") == "screen" {
				prev := rw.String("status_before")
				delete(rw, "status_before")
				delete(rw, "permission_source")
				rw["status"] = settledStatus(prev)
				rw["pending_ask"] = nil
				if strings.HasPrefix(rw.String("alerted_for"), "screen|") {
					delete(rw, "alerted_for")
				}
			}
		}
		return nil
	})
	if proto.name == "agy" {
		cpVal := -1
		if cp, ok := e.AgyLatestCheckpoint(sid, 0); ok {
			cpVal = cp
		}
		_ = os.WriteFile(filepath.Join(e.workerDir(name), "checkpoint-step"), []byte(strconv.Itoa(cpVal)), 0o644)
	}
	promptBytes, _ := os.ReadFile(filepath.Join(e.Home, "workers", name, "prompt.md"))
	if len(promptBytes) == 0 {
		return Result{Known: true}
	}
	return jsonReply(proto.startReply(string(promptBytes)))
}

func (e *Engine) hookAgentPrompt(arg string, data map[string]any) Result {
	proto, name, ok := e.resolveProtocolAndWorker(arg)
	if !ok {
		return Result{Known: true, Stderr: fmt.Sprintf("no agent speaks %s\n", arg), ExitCode: 1}
	}
	if name == "" {
		return Result{Known: true}
	}
	if proto.name == "agy" && AgyIsSubagent(data) {
		return jsonReply(map[string]any{})
	}
	conv := ""
	if proto.name == "agy" {
		conv = e.ConvOf(data, false)
	}
	wCur, _ := e.Registry.Lookup(name, true)
	if proto.name == "agy" && wCur != nil && wCur.String("session") != "" && conv != wCur.String("session") {
		return jsonReply(map[string]any{})
	}

	d := e.workerDir(name)
	busyFile := filepath.Join(d, "busy")
	wasBusy := fileExists(busyFile)
	_ = os.WriteFile(busyFile, []byte(e.nowISO()), 0o644)
	e.persistSyncedSteps(name, data)

	e.MarkWorkerStarted(name, proto.sessionID(data))

	var firstTurn bool
	if proto.name == "agy" {
		firstTurn = AgyFirstInTurn(data, wasBusy, nil)
	} else {
		inv, hasInv := parseInvocationNum(data)
		firstTurn = !hasInv || inv <= 1
	}

	if firstTurn {
		if !wasBusy {
			e.clearStopNagCount(name)
		}
		e.clearScreenPermission(name)
		e.BackAtWork(name, true)
	}

	if proto.name == "agy" {
		var parts []string
		if cpParts := e.agyWorkerCheckpointContext(name, conv); len(cpParts) > 0 {
			parts = append(parts, cpParts...)
		}
		if wParts := e.agyWorkerWatchParts(name, firstTurn, conv); len(wParts) > 0 {
			parts = append(parts, wParts...)
		}
		if len(parts) > 0 {
			return jsonReply(AgyInjectSteps(parts...))
		}
	}
	return Result{Known: true}
}

func (e *Engine) agyWorkerCheckpointContext(name, conv string) []string {
	w, _ := e.Registry.Lookup(name, true)
	if w != nil && w.String("session") != "" && conv != w.String("session") {
		return nil
	}
	sid := firstNonEmpty(conv, w.String("session"))
	if sid == "" {
		return nil
	}
	cp, ok := e.AgyLatestCheckpoint(sid, 0)
	if !ok {
		return nil
	}
	marker := filepath.Join(e.workerDir(name), "checkpoint-step")
	prev := -1
	if b, err := os.ReadFile(marker); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			prev = n
		}
	}
	if cp <= prev {
		return nil
	}
	_ = os.WriteFile(marker, []byte(strconv.Itoa(cp)), 0o644)

	var parts []string
	if pb, err := os.ReadFile(filepath.Join(e.Home, "workers", name, "prompt.md")); err == nil && len(pb) > 0 {
		parts = append(parts, string(pb))
	}
	parts = append(parts, e.AfterCompact(name))
	if w != nil && w.String("delegated_by") == "" && w.String("mode") != "discuss" && e.secretaryAlive() {
		cfg := e.cfg()
		e.RaiseAlert(cfg.Tr(
			fmt.Sprintf("worker %s 刚触发 CHECKPOINT 压缩了上下文。curia 已把规则、任务书、最近的往来和委托状态补给它；若下一轮答非所问，先 peek 再给它接上。", name),
			fmt.Sprintf("worker %s just hit a CHECKPOINT context compaction. curia re-injected its rules, task, latest messages and delegations; if its next turn seems lost, peek and fill it in.", name),
		), "")
	}
	return parts
}

func (e *Engine) agyWorkerWatchParts(name string, firstTurn bool, conv string) []string {
	w, _ := e.Registry.Lookup(name, true)
	if w != nil && w.String("session") != "" && conv != w.String("session") {
		return nil
	}
	leaked, armed := e.PrepareTurnEvents(name, conv, firstTurn, true, 5)
	if armed {
		return nil
	}
	cfg := e.cfg()
	watchCmd := "curia watch"
	if isRemoteWorker(w) {
		watchCmd = e.workerCuriaCmd(name, w, false) + " watch"
	}
	if len(leaked) > 0 {
		armHint := cfg.Tr(
			fmt.Sprintf("处理完这一轮结束前用后台命令挂上 `%s`（不要等它），否则下一条消息没人送：", watchCmd),
			fmt.Sprintf("Arm `%s` in the background before this turn ends (don't wait on it), or the next message reaches nobody:", watchCmd),
		)
		return []string{e.formatEventsForTurn(leaked, armHint)}
	}
	if firstTurn {
		return []string{cfg.Tr(
			fmt.Sprintf("[curia] 没有 `%s` 在等；本轮结束前用后台命令重挂 `%s`。", watchCmd, watchCmd),
			fmt.Sprintf("[curia] No `%s` waiting; re-arm `%s` in background before ending this turn.", watchCmd, watchCmd),
		)}
	}
	return nil
}

func (e *Engine) cursorErrorText(window string) string {
	if window == "" {
		return ""
	}
	for i := 0; i < 3; i++ {
		screen := e.paneText(window)
		var lines []string
		for _, l := range strings.Split(screen, "\n") {
			if t := strings.TrimSpace(l); t != "" {
				lines = append(lines, t)
			}
		}
		if len(lines) > 40 {
			lines = lines[len(lines)-40:]
		}
		var hits []string
		for _, l := range lines {
			if cursorErrLineRe.MatchString(l) {
				hits = append(hits, l)
			}
		}
		if len(hits) > 0 {
			return truncateRunes(strings.Join(strings.Fields(hits[len(hits)-1]), " "), 200)
		}
		if i < 2 {
			e.sleep(time.Second)
		}
	}
	return ""
}

func (e *Engine) hookAgentStop(arg string, data map[string]any) Result {
	proto, name, ok := e.resolveProtocolAndWorker(arg)
	if !ok {
		return Result{Known: true, Stderr: fmt.Sprintf("no agent speaks %s\n", arg), ExitCode: 1}
	}
	if name == "" {
		return jsonReply(proto.stopReply(""))
	}
	if proto.name == "agy" && AgyIsSubagent(data) {
		return jsonReply(map[string]any{})
	}
	w, _ := e.Registry.Lookup(name, true)
	if w == nil {
		return jsonReply(proto.stopReply(""))
	}
	conv := ""
	if proto.name == "agy" {
		conv = e.ConvOf(data, false)
		// Align with PR #7: foreign conversationId payload (subagent or unrelated session)
		// must return early BEFORE touching last-stop.json, busy, events, or API_ERROR/ended-unreported.
		if w.String("session") != "" && conv != "" && conv != w.String("session") {
			return jsonReply(map[string]any{})
		}
	}
	d := e.workerDir(name)
	e.persistSyncedSteps(name, data)
	if b, err := json.MarshalIndent(data, "", "  "); err == nil {
		_ = atomicWriteFile(filepath.Join(d, "last-stop.json"), b, 0o644)
	}
	cfg := e.cfg()
	label := agentLabel(w.String("agent"))
	status, payloadNagged := proto.stopEvent(data)
	nagged := payloadNagged
	if fileNagged := e.readStopNagCount(name); fileNagged > nagged {
		nagged = fileNagged
	}
	if proto.name == "agy" {
		isSub := w.String("session") != "" && conv != w.String("session")
		switch status {
		case "error":
			e.RequeueDeliveredEvents(AgyRetrySecs, name, conv, false, !isSub)
		case "aborted":
			e.RequeueDeliveredEvents(0, name, conv, false, !isSub)
		default:
			e.AckEvents(name, conv, !isSub, false)
		}
	}

	idle := func() {
		_ = os.Remove(filepath.Join(d, "busy"))
	}

	interrupted := filepath.Join(d, "interrupted")
	if fi, err := os.Stat(interrupted); err == nil {
		if status != "completed" && e.now().Sub(fi.ModTime()).Seconds() < 30 {
			idle()
			e.clearStopNagCount(name)
			_ = os.WriteFile(filepath.Join(d, "ended-unreported"), []byte(e.nowISO()), 0o644)
			return jsonReply(proto.stopReply(""))
		}
		_ = os.Remove(interrupted)
	}

	marker := filepath.Join(d, "reported")
	if status == "error" && fileExists(marker) {
		_ = os.Remove(marker)
		e.clearStopNagCount(name)
		idle()
		e.appendLog(name, "api-error", fmt.Sprintf("%s: turn ended with status error after its final report; taken as the end", label))
		if fileExists(filepath.Join(d, "finish")) {
			e.finishLater(name)
		}
		return jsonReply(proto.stopReply(""))
	}

	if status == "error" {
		idle()
		e.clearStopNagCount(name)
		_ = os.WriteFile(filepath.Join(d, "ended-error"), []byte(e.nowISO()), 0o644)
		said := ""
		if proto.name == "cursor" {
			said = e.cursorErrorText(w.String("window"))
		}
		model := firstNonEmpty(asStr(data["model"]), w.String("model"), "?")
		errDesc := firstNonEmpty(said, "turn ended with status error")
		why := fmt.Sprintf("%s (%s): %s", label, model, errDesc)
		_ = e.Registry.Update(func(reg *registry.Registry) error {
			staged := e.Registry.ReadSpawning(name)
			rw := staged
			if rw == nil {
				rw = reg.Workers[name]
			}
			if rw != nil {
				st := rw.String("status")
				if st != "API_ERROR" && st != "WAITING_PERMISSION" {
					rw["status_before"] = st
				}
				rw["status"] = "API_ERROR"
				rw["pending_ask"] = why
				rw["last_report_at"] = e.nowISO()
				if staged != nil {
					_ = e.Registry.WriteSpawningLocked(name, rw)
				}
				w = rw
			}
			return nil
		})
		e.appendLog(name, "api-error", why)
		blocked := modelBlockedRe.MatchString(said)
		if w.String("delegated_by") == "" && w.String("mode") != "discuss" {
			var actionZh, actionEn string
			if blocked {
				actionZh = fmt.Sprintf("是模型用不了：`curia model %s <模型>` 换一个（会重开 agent，对话保留）。", name)
				actionEn = fmt.Sprintf("The model can't be used: switch with `curia model %s <model>` (restarts the agent, keeps the conversation).", name)
			} else {
				actionZh = fmt.Sprintf("用 `curia send %s` 让它从中断处继续。", name)
				actionEn = fmt.Sprintf("Tell it to carry on from where it stopped with `curia send %s`.", name)
			}
			e.RaiseAlert(cfg.Tr(
				fmt.Sprintf("%s worker %s 这一轮以错误结束，停在提示符上，不会自己汇报：%s。%s", label, name, why, actionZh),
				fmt.Sprintf("%s worker %s's turn ended in an error; it sits at its prompt and won't report on its own: %s. %s", label, name, why, actionEn),
			), "")
		}
		return jsonReply(proto.stopReply(""))
	}

	if w.String("status") == "API_ERROR" {
		_ = e.Registry.Update(func(reg *registry.Registry) error {
			staged := e.Registry.ReadSpawning(name)
			rw := staged
			if rw == nil {
				rw = reg.Workers[name]
			}
			if rw != nil {
				prev := rw.String("status_before")
				delete(rw, "status_before")
				rw["status"] = settledStatus(prev)
				rw["pending_ask"] = nil
				if staged != nil {
					_ = e.Registry.WriteSpawningLocked(name, rw)
				}
				w = rw
			}
			return nil
		})
	}

	nobody := w.String("delegated_by") == "" && !e.secretaryAlive()
	var bgTasks []string
	if proto.name == "agy" && status == "completed" && !fileExists(marker) {
		bgTasks = e.AgyPayloadBackgroundTasks(data)
		if len(bgTasks) == 0 && !isRemoteWorker(w) {
			bgTasks = e.AgyBackgroundTasks(firstNonEmpty(conv, w.String("session")), w.String("started_at"))
		}
	}
	bgWaiting := len(bgTasks) > 0
	if bgWaiting && w.String("mode") != "discuss" {
		_ = e.Registry.Update(func(reg *registry.Registry) error {
			staged := e.Registry.ReadSpawning(name)
			rw := staged
			if rw == nil {
				rw = reg.Workers[name]
			}
			if rw != nil && (rw.String("status") == "STARTING" || rw.String("status") == "PROGRESS") {
				rw["status"] = "WAITING"
				rw["last_report_at"] = e.nowISO()
				if rw.String("last_summary") == "" {
					rw["last_summary"] = cfg.Tr(
						fmt.Sprintf("等待后台任务：%s", truncateRunes(bgTasks[0], 120)),
						fmt.Sprintf("waiting on background task: %s", truncateRunes(bgTasks[0], 120)),
					)
				}
				if staged != nil {
					_ = e.Registry.WriteSpawningLocked(name, rw)
				}
				w = rw
			}
			return nil
		})
		_ = os.WriteFile(filepath.Join(d, AfterReportFile), []byte("idle"), 0o644)
	}

	cli := e.workerCuriaCmd(name, w, false)
	if status == "completed" && w.String("mode") != "discuss" && !nobody && !fileExists(marker) && !bgWaiting && nagged < proto.nags {
		e.writeStopNagCount(name, nagged+1)
		userNoteZh, userNoteEn := "", ""
		if w.String("delegated_by") == "" {
			userNoteZh = "若用户刚在你的窗口直接打字跟你说过话，汇报里注明。"
			userNoteEn = " If the user just typed to you in your window, say so in the report."
		}
		return jsonReply(proto.stopReply(cfg.Tr(
			fmt.Sprintf("结束本轮前必须用 shell 执行 `%s report %s`（stdin 传入汇报正文）给秘书发一条汇报，TYPE 为 DONE / FAILED / BLOCKED / NEED_DECISION 之一（PROGRESS 不算）；若只是挂了后台命令/在等外部 CI 等异步节点且无需秘书介入，发 TYPE: WAITING（不要发假的 BLOCKED），格式见规则里的「汇报」。%s", cli, name, userNoteZh),
			fmt.Sprintf("Before ending this turn, run `%s report %s` in a shell (the report on stdin) to send the secretary a report whose TYPE is DONE / FAILED / BLOCKED / NEED_DECISION (PROGRESS doesn't count); if you are waiting on a background command or external async step (like CI) with no intervention needed, send TYPE: WAITING instead of a fake BLOCKED; the format is under \"Reporting\" in your rules.%s", cli, name, userNoteEn),
		)))
	}

	if !fileExists(marker) && !bgWaiting {
		_ = os.WriteFile(filepath.Join(d, "ended-unreported"), []byte(e.nowISO()), 0o644)
		e.clearStopNagCount(name)
		if status == "completed" && nagged >= proto.nags && !nobody && w.String("mode") != "discuss" {
			e.raiseUnreportedStopAlert(name, label, w, nagged, data)
		}
	}

	// Stop Hook missed-watch self-heal for agy workers.
	if proto.name == "agy" && status == "completed" && w.String("mode") != "discuss" &&
		(fileExists(marker) || bgWaiting) && !fileExists(filepath.Join(d, "finish")) && nagged == 0 &&
		cfg.AgyWorkerEventsEnabled() && e.agyWorkerWatchRules(name) &&
		configBool(cfg, "watch_stop_heal", true) && !e.WatcherArmed(name, conv) {
		return jsonReply(proto.stopReply(cfg.Tr(
			fmt.Sprintf("结束前请先用后台命令挂起 `%s watch`（不要等它退出），不用输出多余文字。", cli),
			fmt.Sprintf("Before ending this turn, arm `%s watch` as a background command (do not wait for it); no extra text needed.", cli),
		)))
	}

	afterPath := filepath.Join(d, AfterReportFile)
	if fileExists(afterPath) {
		_ = os.WriteFile(afterPath, []byte("idle"), 0o644)
	}
	e.clearStopNagCount(name)
	_ = os.Remove(marker)
	idle()
	if fileExists(filepath.Join(d, "finish")) && status == "completed" {
		e.finishLater(name)
	}
	return jsonReply(proto.stopReply(""))
}

func (e *Engine) hookAgentExit(name string, data map[string]any) Result {
	if name == "" {
		return Result{Known: true}
	}
	rc := strings.TrimSpace(firstNonEmpty(e.getenv("CURIA_RC"), asStr(data["rc"])))
	if rc == "" || rc == "0" {
		return Result{Known: true}
	}
	pane := e.getenv("TMUX_PANE")
	screen := ""
	if pane != "" {
		screen = e.paneText(pane)
	}
	var lines []string
	for _, l := range strings.Split(screen, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			lines = append(lines, t)
		}
	}
	why := ""
	for _, l := range lines {
		if strings.Contains(l, "Cannot use this model") {
			why = strings.SplitN(l, ". Available models", 2)[0]
			break
		}
	}
	if why == "" {
		if len(lines) > 0 {
			why = lines[len(lines)-1]
		} else {
			why = "exit " + rc
		}
	}
	why = truncateRunes(why, 200)

	cfg := e.cfg()
	var kind, boss string
	var updated bool
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		if e.Registry.ReadSpawning(name) != nil {
			return nil
		}
		w := reg.Workers[name]
		if w == nil {
			return nil
		}
		updated = true
		kind = agentLabel(w.String("agent"))
		boss = w.String("delegated_by")
		w["status"] = "FAILED"
		w["last_report_at"] = e.nowISO()
		w["pending_ask"] = nil
		w["last_summary"] = truncateRunes(cfg.Tr(
			fmt.Sprintf("%s agent 退出（rc %s）：%s", kind, rc, why),
			fmt.Sprintf("%s agent exited (rc %s): %s", kind, rc, why),
		), 200)
		return nil
	})
	if !updated {
		return Result{Known: true}
	}
	tail := lines
	if len(tail) > 15 {
		tail = tail[len(tail)-15:]
	}
	e.appendLog(name, "agent-exit", fmt.Sprintf("rc %s\n%s", rc, strings.Join(tail, "\n")))
	if boss != "" {
		e.receipt(cfg.Tr(
			fmt.Sprintf("%s（为 %s）的 %s agent 退出了（rc %s）：%s", name, boss, kind, rc, why),
			fmt.Sprintf("%s's (for %s) %s agent exited (rc %s): %s", name, boss, kind, rc, why),
		))
	} else if e.secretaryAlive() {
		e.RaiseAlert(cfg.Tr(
			fmt.Sprintf("[curia 异常] %s worker %s 的 agent 非零退出（rc %s）：%s。`curia close %s` 后检查或换个模型重开。", kind, name, rc, why, name),
			fmt.Sprintf("[curia error] %s worker %s's agent exited (rc %s): %s. `curia close %s` and start it again with another model.", kind, name, rc, why, name),
		), "")
	}
	return Result{Known: true}
}

func (e *Engine) hookAgentFinish(name string) Result {
	if name == "" {
		return Result{Known: true}
	}
	e.sleep(2 * time.Second)
	reg, err := e.Registry.Read()
	if err != nil {
		return Result{Known: true}
	}
	w := reg.Workers[name]
	if w == nil || !fileExists(filepath.Join(e.Home, "workers", name, "finish")) {
		return Result{Known: true}
	}
	did := ""
	entries := e.readLog(name)
	for i := len(entries) - 1; i >= 0; i-- {
		if strings.HasSuffix(entries[i].Header, "worker→secretary") {
			did = strings.SplitN(parseReport(entries[i].Body)["DID"], "\n", 2)[0]
			break
		}
	}
	cfg := e.cfg()
	summary := cfg.Tr(
		fmt.Sprintf("为 %s：", w.String("delegated_by")),
		fmt.Sprintf("for %s: ", w.String("delegated_by")),
	) + truncateRunes(did, 100)
	tags := "delegated," + firstNonEmpty(w.String("agent"), "cursor")

	runSelf := func(args ...string) {
		if e.RunCommandFn != nil {
			_ = e.RunCommandFn(e.SelfBin, args, append(os.Environ(), "CURIA_HOME="+e.Home))
			return
		}
		cmd := exec.Command(e.SelfBin, args...)
		cmd.Env = append(os.Environ(), "CURIA_HOME="+e.Home)
		_ = cmd.Run()
	}
	runSelf("archive", name, "--summary", summary, "--tags", tags)
	runSelf("close", name)
	return Result{Known: true}
}

func (e *Engine) hookCursorLaunch(name string) Result {
	if name == "" {
		return Result{Known: true}
	}
	cfg := e.cfg()
	model := strings.TrimSpace(e.getenv("CURIA_MODEL"))
	if model == "" && cfg.Raw != nil {
		model = strings.TrimSpace(asStr(cfg.Raw["cursor_worker_model"]))
	}
	if model == "" {
		model = CursorFallbackModel
	}
	initPath := filepath.Join(e.workerDir(name), "initial.md")
	first := cfg.Tr(
		fmt.Sprintf("先读 %s 全文：那是秘书给你的消息原文（任务书或唤醒说明），放在文件里只为不让它出现在命令行上。照它做。", initPath),
		fmt.Sprintf("First read all of %s: it is the secretary's message to you (your task, or why you were woken), kept in a file only so it stays off the command line. Act on it.", initPath),
	)
	pane := e.getenv("TMUX_PANE")

	baseEnv := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CURIA_MODEL=") {
			baseEnv = append(baseEnv, kv)
		}
	}
	baseEnv = append(baseEnv, "CURIA_WORKER="+name, "CURIA_HOME="+e.Home)

	// Ignore SIGINT in the launcher wrapper (Ctrl+C belongs to the child agent).
	signal.Ignore(syscall.SIGINT)
	defer signal.Reset(syscall.SIGINT)

	runAgent := func(m string) int {
		args := []string{"--model", m, "--trust", first}
		if e.RunCommandFn != nil {
			return e.RunCommandFn("agent", args, baseEnv)
		}
		fmt.Fprintf(os.Stdout, "%s%s\n", cursorAgentStart, m)
		cmd := exec.Command("agent", args...)
		cmd.Env = baseEnv
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			return 1
		}
		return 0
	}

	refused := func() bool {
		if pane == "" {
			return false
		}
		screen := e.paneText(pane)
		if idx := strings.LastIndex(screen, cursorAgentStart); idx >= 0 {
			screen = screen[idx+len(cursorAgentStart):]
		}
		return strings.Contains(screen, "Cannot use this model")
	}

	rc := runAgent(model)
	if rc != 0 && refused() {
		e.sleep(5 * time.Second)
		rc = runAgent(model)
		if rc != 0 && refused() && model != CursorFallbackModel {
			note := cfg.Tr(
				fmt.Sprintf("模型兜底：%s 被拒两次，改用 %s", model, CursorFallbackModel),
				fmt.Sprintf("model fallback: %s refused twice, using %s", model, CursorFallbackModel),
			)
			_ = e.Registry.Update(func(reg *registry.Registry) error {
				if w := reg.Workers[name]; w != nil {
					w["model"] = CursorFallbackModel
					w["last_summary"] = note
				}
				return nil
			})
			e.appendLog(name, "model-fallback", note)
			e.RaiseAlert(cfg.Tr(
				fmt.Sprintf("[模型兜底] %s：%s 被 Cursor 拒了两次，现在跑的是 %s，不是要的模型。确认模型 ID 后 `curia model %s <模型>` 换回去。", name, model, CursorFallbackModel, name),
				fmt.Sprintf("[model fallback] %s: Cursor refused %s twice; it now runs %s, not the model asked for. Check the model ID, then `curia model %s <model>` switches it back.", name, model, CursorFallbackModel, name),
			), "")
			rc = runAgent(CursorFallbackModel)
		}
	}
	return e.hookAgentExit(name, map[string]any{"rc": strconv.Itoa(rc)})
}

func (e *Engine) persistSyncedSteps(name string, data map[string]any) {
	if name == "" || data == nil {
		return
	}
	raw, ok := data["curia_live_steps"]
	if !ok || raw == nil {
		return
	}
	steps := transcript.NormalizeLiveStepsFromAny(raw)
	if len(steps) == 0 {
		return
	}
	b, err := json.Marshal(steps)
	if err != nil {
		return
	}
	_ = atomicWriteFile(filepath.Join(e.workerDir(name), "steps.json"), append(b, '\n'), 0o600)
}
