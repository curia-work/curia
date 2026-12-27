package hooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/util"
)

func (e *Engine) hookWorkerSessionStart(name string, data map[string]any) Result {
	if name == "" {
		return Result{Known: true}
	}
	e.clearStopNagCount(name)
	sid := firstNonEmpty(asStr(data["session_id"]), asStr(data["conversation_id"]), asStr(data["conversationId"]))
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		if staged := e.Registry.ReadSpawning(name); staged != nil {
			if sid != "" {
				staged["session"] = sid
			}
			_ = e.Registry.WriteSpawningLocked(name, staged)
			return nil
		}
		if w := reg.Workers[name]; w != nil && sid != "" {
			w["session"] = sid
		}
		return nil
	})

	if asStr(data["source"]) == "compact" {
		reg, _ := e.Registry.Read()
		if w, ok := reg.Workers[name]; ok && w != nil {
			ctxText := e.AfterCompact(name)
			if w.String("delegated_by") == "" && w.String("mode") != "discuss" && e.secretaryAlive() {
				cfg := e.cfg()
				e.RaiseAlert(cfg.Tr(
					fmt.Sprintf("worker %s 刚压缩了上下文。curia 已把任务书、最近的往来和它委托出去的活补给它；压缩摘要可能是空的（11-28 hosted2 就是），它下一轮若答非所问或不知道在做什么，先 peek，再给它接上。", name),
					fmt.Sprintf("worker %s just had its context compacted. curia gave it its task, the latest messages and what it delegated; the summary may be empty (hosted2's was, 11-28). If its next turn seems lost, peek and fill it in.", name),
				), "")
			}
			return Result{Known: true, Stdout: ctxText + "\n"}
		}
	}
	return Result{Known: true}
}

func describeRequest(tool string, inp map[string]any) string {
	what := firstNonEmpty(
		asStr(inp["command"]),
		asStr(inp["file_path"]),
		asStr(inp["notebook_path"]),
		asStr(inp["url"]),
		asStr(inp["path"]),
	)
	if what == "" {
		if b, err := json.Marshal(inp); err == nil {
			what = string(b)
		}
	}
	return truncateRunes(strings.ReplaceAll(fmt.Sprintf("%s: %s", tool, what), "\n", " "), 300)
}

func (e *Engine) hookWorkerPermission(name string, data map[string]any) Result {
	if name == "" {
		return Result{Known: true}
	}
	cfg := e.cfg()
	marker := filepath.Join(e.workerDir(name), "waiting-permission")
	var detail string
	delay := 4
	if asStr(data["hook_event_name"]) == "Notification" {
		if fileExists(marker) {
			return Result{Known: true}
		}
		detail = firstNonEmpty(asStr(data["message"]), asStr(data["title"]), cfg.Tr("需要用户确认", "needs the user's confirmation"))
		delay = 0
	} else {
		tool := firstNonEmpty(asStr(data["tool_name"]), "?")
		inp, _ := data["tool_input"].(map[string]any)
		if inp == nil {
			inp = map[string]any{}
		}
		detail = describeRequest(tool, inp)
	}
	token := strconv.FormatInt(e.now().UnixNano(), 10)
	b, _ := json.Marshal(map[string]string{"token": token, "detail": detail})
	_ = atomicWriteFile(marker, b, 0o644)
	_ = e.spawnDetachedHook([]string{"hook", "worker-permission-alert", name}, map[string]string{
		"CURIA_TOKEN": token,
		"CURIA_DELAY": strconv.Itoa(delay),
	})
	return Result{Known: true}
}

func (e *Engine) hookWorkerPermissionAlert(name string) Result {
	if name == "" {
		return Result{Known: true}
	}
	if delayStr := strings.TrimSpace(e.getenv("CURIA_DELAY")); delayStr != "" {
		if secs, err := strconv.ParseFloat(delayStr, 64); err == nil && secs > 0 {
			e.sleep(time.Duration(secs * float64(time.Second)))
		}
	}
	marker := filepath.Join(e.workerDir(name), "waiting-permission")
	raw, err := os.ReadFile(marker)
	if err != nil {
		return Result{Known: true}
	}
	var m struct {
		Token  string `json:"token"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(raw, &m) != nil || m.Token != e.getenv("CURIA_TOKEN") {
		return Result{Known: true}
	}
	alreadyScreenAlerted := false
	watching := false
	found := false
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		w := reg.Workers[name]
		if w == nil {
			return nil
		}
		found = true
		if w.String("status") != "WAITING_PERMISSION" {
			w["status_before"] = w.String("status")
		} else if w.String("permission_source") == "screen" && strings.HasPrefix(w.String("alerted_for"), "screen|") {
			alreadyScreenAlerted = true
		}
		ts := e.nowISO()
		w["status"] = "WAITING_PERMISSION"
		w["pending_ask"] = m.Detail
		w["last_report_at"] = ts
		delete(w, "permission_source")
		watching = e.userWatching(w.String("window"))
		if !watching || alreadyScreenAlerted {
			w["alerted_for"] = "WAITING_PERMISSION|" + ts
		}
		return nil
	})
	if !found {
		return Result{Known: true}
	}
	e.appendLog(name, "permission", m.Detail)
	if !watching && !alreadyScreenAlerted {
		cfg := e.cfg()
		e.RaiseAlert(cfg.Tr(
			fmt.Sprintf("worker %s 卡在一个确认对话框上，等用户在窗口 %s 里处理：%s", name, name, m.Detail),
			fmt.Sprintf("worker %s is stuck on a confirmation dialog, waiting for the user in window %s: %s", name, name, m.Detail),
		), "")
	}
	return Result{Known: true}
}

func (e *Engine) hookWorkerPermissionDone(name string, data map[string]any) Result {
	if name == "" {
		return Result{Known: true}
	}
	e.PermissionAnswered(name)
	if asStr(data["tool_name"]) != "SendMessage" {
		e.MarkWorkerStarted(name, "")
		e.BackAtWork(name, false)
	}
	return Result{Known: true}
}

func (e *Engine) hookWorkerSend(name string, data map[string]any) Result {
	if name == "" {
		return Result{Known: true}
	}
	inp, _ := data["tool_input"].(map[string]any)
	text := asStr(inp["message"])
	r := parseReport(text)
	typ := reportType(r)
	w, _ := e.Registry.Lookup(name, true)
	boss := ""
	if w != nil {
		boss = w.String("delegated_by")
	}
	cfg := e.cfg()
	how := fmt.Sprintf("%s report %s <<'EOF'", e.workerCuriaCmd(name, w, true), shellQuote(name))

	if boss != "" && typ != "" {
		e.recordReport(name, text)
		if typ == "FAILED" || typ == "BLOCKED" {
			why := truncateRunes(strings.SplitN(firstNonEmpty(r["ISSUE"], r["DID"], text), "\n", 2)[0], 120)
			e.receipt(cfg.Tr(
				fmt.Sprintf("%s（为 %s）%s：%s", name, boss, typ, why),
				fmt.Sprintf("%s (for %s) %s: %s", name, boss, typ, why),
			))
		}
		if typ == "DONE" {
			_ = os.WriteFile(filepath.Join(e.workerDir(name), "finish"), []byte(e.nowISO()), 0o644)
		}
		return jsonReply(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":      "PreToolUse",
				"permissionDecision": "deny",
				"permissionDecisionReason": cfg.Tr(
					fmt.Sprintf("[curia] 这条 %s 汇报已经替你记下并交给委托你的 worker %s，不要重发。以后汇报别用 SendMessage，在 Bash 里跑 `%s` + 汇报原文 + `EOF`。", typ, boss, how),
					fmt.Sprintf("[curia] This %s report is recorded for you and handed to %s: don't resend it. From now on send reports in Bash: `%s`, the report, `EOF`.", typ, boss, how),
				),
			},
		})
	}

	if !strings.HasPrefix(asStr(inp["to"]), cfg.SecretaryName) || (typ != "PROGRESS" && typ != "WAITING") {
		return Result{Known: true}
	}
	if reportNotifyText(r) != "" {
		return Result{Known: true}
	}
	e.recordReport(name, text)
	return jsonReply(map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":      "PreToolUse",
			"permissionDecision": "deny",
			"permissionDecisionReason": cfg.Tr(
				fmt.Sprintf("[curia] 这条 %s 已经替你记下，秘书下一轮会看到，不要重发，接着干活。以后 %s 别用 SendMessage，在 Bash 里跑 `%s` + 汇报原文 + `EOF`。", typ, typ, how),
				fmt.Sprintf("[curia] This %s is recorded for you and the secretary sees it on its next turn: don't resend it, carry on. From now on send %s not with SendMessage but in Bash: `%s`, the report, `EOF`.", typ, typ, how),
			),
		},
	})
}

func (e *Engine) hookWorkerReport(name string, data map[string]any) Result {
	if name == "" {
		return Result{Known: true}
	}
	inp, _ := data["tool_input"].(map[string]any)
	if !strings.HasPrefix(asStr(inp["to"]), e.cfg().SecretaryName) {
		return Result{Known: true}
	}
	e.recordReport(name, asStr(inp["message"]))
	return Result{Known: true}
}

const defaultClaudeStopNags = 2

func (e *Engine) readStopNagCount(name string) int {
	if name == "" {
		return 0
	}
	b, err := os.ReadFile(filepath.Join(e.workerDir(name), StopNagCountFile))
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func (e *Engine) writeStopNagCount(name string, count int) {
	if name == "" {
		return
	}
	if count <= 0 {
		e.clearStopNagCount(name)
		return
	}
	_ = atomicWriteFile(filepath.Join(e.workerDir(name), StopNagCountFile), []byte(strconv.Itoa(count)), 0o644)
}

func (e *Engine) clearStopNagCount(name string) {
	if name == "" {
		return
	}
	_ = os.Remove(filepath.Join(e.workerDir(name), StopNagCountFile))
}

var sensitiveTokenRE = regexp.MustCompile(`(?i)\b(?:CURIA_BRIDGE_TOKEN|ANTHROPIC_API_KEY|OPENAI_API_KEY|GEMINI_API_KEY|Authorization)\s*[:=]\s*\S+|\bBearer\s+[A-Za-z0-9._\-+/=]{12,}|\b(?:sk-[A-Za-z0-9_\-]{16,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,})`)

func redactSummarySecrets(s string) string {
	return sensitiveTokenRE.ReplaceAllString(s, "[REDACTED]")
}

func extractTailSummary(raw string, maxLines, maxRunes int) string {
	clean := util.StripANSI(raw)
	if strings.TrimSpace(clean) == "" {
		return ""
	}
	if maxLines <= 0 {
		maxLines = 8
	}
	if maxRunes <= 0 {
		maxRunes = 600
	}
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(clean, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(redactSummarySecrets(l))
		if t == "" {
			continue
		}
		// Skip pure horizontal separator rules.
		if len([]rune(t)) >= 4 && strings.Trim(t, "─━═┄┈╌╍⎯-_=·• ") == "" {
			continue
		}
		lines = append(lines, truncateRunes(t, 160))
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return truncateRunes(strings.Join(lines, "\n"), maxRunes)
}

func (e *Engine) unreportedStopSummary(w registry.Worker, data map[string]any) string {
	for _, key := range []string{"last_assistant_message", "finalResponse", "response", "message", "summary", "output"} {
		if s := strings.TrimSpace(asStr(data[key])); s != "" {
			if summary := extractTailSummary(s, 8, 600); summary != "" {
				return summary
			}
		}
	}
	if w != nil && !isRemoteWorker(w) && strings.TrimSpace(w.String("window")) != "" {
		if screen := e.paneText(w.String("window")); strings.TrimSpace(screen) != "" {
			if summary := extractTailSummary(screen, 8, 600); summary != "" {
				return summary
			}
		}
	}
	return ""
}

func workerHostTag(w registry.Worker) string {
	if w == nil {
		return ""
	}
	host := strings.TrimSpace(w.String("host_alias"))
	if host == "" {
		host = strings.TrimSpace(w.String("host"))
	}
	if host == "" {
		return ""
	}
	return fmt.Sprintf(" [%s]", host)
}

func (e *Engine) raiseUnreportedStopAlert(name, label string, w registry.Worker, nags int, data map[string]any) {
	cfg := e.cfg()
	hostTag := workerHostTag(w)
	status := "STARTING"
	boss := ""
	if w != nil {
		if st := strings.TrimSpace(w.String("status")); st != "" {
			status = st
		}
		boss = strings.TrimSpace(w.String("delegated_by"))
	}
	summary := e.unreportedStopSummary(w, data)
	summaryBlockZh := ""
	summaryBlockEn := ""
	if summary != "" {
		summaryBlockZh = "\n最近输出摘要：\n" + summary
		summaryBlockEn = "\nRecent output summary:\n" + summary
	}
	if boss != "" {
		e.receipt(cfg.Tr(
			fmt.Sprintf("[curia 异常] %s worker %s%s（为 %s）结束本轮且催促 %d 次后仍未调用 curia report（当前状态 %s）；请 `curia peek %s` 确认。%s", label, name, hostTag, boss, nags, status, name, summaryBlockZh),
			fmt.Sprintf("[curia error] %s worker %s%s (for %s) ended its turn without calling curia report after %d reminder(s) (status %s); check with `curia peek %s`.%s", label, name, hostTag, boss, nags, status, name, summaryBlockEn),
		))
		return
	}
	e.RaiseAlert(cfg.Tr(
		fmt.Sprintf("[curia 异常] %s worker %s%s 结束本轮且催促 %d 次后仍未调用 curia report（当前状态 %s），已停在空闲提示符；请立即 `curia peek %s` 确认是否已完成或卡住。%s", label, name, hostTag, nags, status, name, summaryBlockZh),
		fmt.Sprintf("[curia error] %s worker %s%s ended its turn without calling curia report after %d reminder(s) (status %s) and is now idle; check immediately with `curia peek %s`.%s", label, name, hostTag, nags, status, name, summaryBlockEn),
	), "")
}

func (e *Engine) hookWorkerStop(name string, data map[string]any) Result {
	if name == "" {
		return Result{Known: true}
	}
	d := e.workerDir(name)
	if b, err := json.MarshalIndent(data, "", "  "); err == nil {
		_ = atomicWriteFile(filepath.Join(d, "last-stop.json"), b, 0o644)
	}
	afterPath := filepath.Join(d, AfterReportFile)
	if fileExists(afterPath) {
		_ = os.WriteFile(afterPath, []byte("idle"), 0o644)
	}
	e.PermissionAnswered(name)
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		staged := e.Registry.ReadSpawning(name)
		w := staged
		if w == nil {
			w = reg.Workers[name]
		}
		if w != nil && w.String("status") == "API_ERROR" {
			prev := w.String("status_before")
			delete(w, "status_before")
			w["status"] = settledStatus(prev)
			w["pending_ask"] = nil
			if staged != nil {
				_ = e.Registry.WriteSpawningLocked(name, w)
			}
		}
		return nil
	})

	if bg, ok := data["background_tasks"].([]any); ok && len(bg) > 0 {
		e.clearStopNagCount(name)
		return Result{Known: true}
	}
	w, _ := e.Registry.Lookup(name, true)
	if w != nil && w.String("mode") == "discuss" {
		e.clearStopNagCount(name)
		return Result{Known: true}
	}
	boss := ""
	if w != nil {
		boss = w.String("delegated_by")
	}
	if boss == "" && !e.secretaryAlive() {
		e.clearStopNagCount(name)
		return Result{Known: true}
	}
	marker := filepath.Join(d, "reported")
	if fileExists(marker) {
		e.clearStopNagCount(name)
		_ = os.Remove(marker)
		if fileExists(filepath.Join(d, "finish")) {
			e.finishLater(name)
		}
		return Result{Known: true}
	}

	nagged := e.readStopNagCount(name)
	if boolField(data, "stop_hook_active") && nagged == 0 {
		// Backward compatibility for callers that invoke Stop once with stop_hook_active=true
		// without a prior tracked nag count file.
		nagged = defaultClaudeStopNags
	}
	if nagged >= defaultClaudeStopNags {
		e.clearStopNagCount(name)
		_ = os.WriteFile(filepath.Join(d, "ended-unreported"), []byte(e.nowISO()), 0o644)
		e.raiseUnreportedStopAlert(name, "Claude Code", w, nagged, data)
		if fileExists(filepath.Join(d, "finish")) {
			e.finishLater(name)
		}
		return Result{Known: true}
	}

	e.writeStopNagCount(name, nagged+1)
	cfg := e.cfg()
	cli := e.workerCuriaCmd(name, w, false)
	var reason string
	if boss != "" {
		reason = cfg.Tr(
			fmt.Sprintf("结束本轮前必须用 shell 执行 `%s report %s`（stdin 传入汇报正文）发一条汇报，TYPE 为 DONE / FAILED / BLOCKED / NEED_DECISION 之一（PROGRESS 不算）；若在等后台命令或外部 CI 等异步节点且无需秘书介入，发 TYPE: WAITING（不要发假的 BLOCKED），格式见规则里的「汇报」。", cli, name),
			fmt.Sprintf("Before ending this turn, run `%s report %s` in a shell (the report on stdin) to send a report whose TYPE is DONE / FAILED / BLOCKED / NEED_DECISION (PROGRESS doesn't count); if you are waiting on a background command or external async step (like CI) with no intervention needed, send TYPE: WAITING instead of a fake BLOCKED; the format is under \"Reporting\" in your rules.", cli, name),
		)
	} else {
		sec := cfg.SecretaryName
		reason = cfg.Tr(
			fmt.Sprintf("结束本轮前必须用 SendMessage(to: %q) 发一条汇报，TYPE 为 DONE / FAILED / BLOCKED / NEED_DECISION 之一（PROGRESS 不算）；若在等外部 CI 等异步节点且无需秘书介入，在 Bash 里跑 `%s report %s` 发 TYPE: WAITING（不要发假的 BLOCKED）。若用户刚在你的窗口直接跟你说过话，汇报里注明。", sec, cli, name),
			fmt.Sprintf("Before ending this turn, send a report with SendMessage(to: %q) whose TYPE is DONE / FAILED / BLOCKED / NEED_DECISION (PROGRESS doesn't count); if you are waiting on an external async step (like CI) with no intervention needed, run `%s report %s` with TYPE: WAITING instead of a fake BLOCKED. If the user just talked to you in your window, say so in the report.", sec, cli, name),
		)
	}
	return jsonReply(map[string]any{"decision": "block", "reason": reason})
}

func apiErrorText(data map[string]any) string {
	kind := strings.TrimSpace(asStr(data["error"]))
	detail := strings.TrimSpace(firstNonEmpty(asStr(data["error_details"]), asStr(data["last_assistant_message"])))
	var errStr string
	if kind != "" && detail != "" && !strings.Contains(detail, kind) {
		errStr = kind + ": " + detail
	} else {
		errStr = firstNonEmpty(detail, kind, "unknown error")
	}
	return truncateRunes(strings.ReplaceAll(errStr, "\n", " "), 300)
}

func (e *Engine) hookWorkerStopFailure(name string, data map[string]any) Result {
	if name == "" {
		return Result{Known: true}
	}
	errText := apiErrorText(data)
	watching := false
	delegatedBy := ""
	found := false
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		staged := e.Registry.ReadSpawning(name)
		w := staged
		if w == nil {
			w = reg.Workers[name]
		}
		if w == nil {
			return nil
		}
		found = true
		st := w.String("status")
		if st != "API_ERROR" && st != "WAITING_PERMISSION" {
			w["status_before"] = st
		}
		ts := e.nowISO()
		w["status"] = "API_ERROR"
		w["pending_ask"] = errText
		w["last_report_at"] = ts
		delegatedBy = w.String("delegated_by")
		watching = e.userWatching(w.String("window"))
		if !watching {
			w["alerted_for"] = "API_ERROR|" + ts
		}
		if staged != nil {
			_ = e.Registry.WriteSpawningLocked(name, w)
		}
		return nil
	})
	if !found {
		return Result{Known: true}
	}
	e.clearStopNagCount(name)
	_ = os.WriteFile(filepath.Join(e.workerDir(name), "ended-error"), []byte(e.nowISO()), 0o644)
	e.appendLog(name, "api-error", errText)
	unread := e.deliveredUnread(name)
	cfg := e.cfg()
	if len(unread) > 0 {
		e.appendLog(name, "api-error", cfg.Tr(
			"这一轮里刚交回、它可能没读到的委托结果：",
			"delegation results handed over in that turn, maybe unread: ",
		)+strings.Join(unread, ", "))
	}
	if !watching && delegatedBy == "" {
		more := ""
		if len(unread) > 0 {
			more = cfg.Tr(
				fmt.Sprintf("\n这一轮里刚交回给它的委托结果它多半没读到：%s。叫它接着做时告诉它先看 `curia log <名字>` 里的最终汇报。", strings.Join(unread, "；")),
				fmt.Sprintf("\nDelegation results handed to it in that turn, most likely unread: %s. When you tell it to carry on, have it read the final report in `curia log <name>` first.", strings.Join(unread, "; ")),
			)
		}
		e.RaiseAlert(cfg.Tr(
			fmt.Sprintf("worker %s 这一轮因 API 错误中断，停在提示符上，不会自己汇报：%s", name, errText),
			fmt.Sprintf("worker %s's turn broke off on an API error; it sits at its prompt and won't report on its own: %s", name, errText),
		)+more, "")
	}
	return Result{Known: true}
}
