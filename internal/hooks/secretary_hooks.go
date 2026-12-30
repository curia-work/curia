package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
	"github.com/curia-work/curia/prompts"
	"golang.org/x/sys/unix"
)

const (
	secretaryStartupReportZh = "[curia] 秘书启动 / 重启 / 恢复后的状态汇报要求（不是用户说的话）：监听挂好后，无论有无待处理事件，都要主动用极简几行向用户报告当前状态：在跑 worker 的进展、待问 / 待答队列、待办事项、最近节点；没有的写无。以本轮状态简报及 registry、queue、notices、secretary-notes.md、最近历史为准；不要只说已启动或静默待命。若有待处理事件，一并照常处理。"
	secretaryStartupReportEn = "[curia] Status report after secretary startup / restart / recovery (not from the user): once the watcher is armed, proactively report the current status to the user in just a few short lines, whether or not there are pending events: running workers' progress, To ask / Waiting decision queues, to-dos, and recent milestones; say none for empty sections. Use this turn's briefing and registry, queue, notices, secretary-notes.md, and recent history as the source of truth. Do not merely announce startup or remain silently on standby. Handle any pending events as usual too."

	watchRearmZh = "[curia] 告警监听到期重挂：没有新告警，这不是任务。什么都不用做、不用回复，直接结束这一轮（结束时会自动重新挂上监听）。"
	watchRearmEn = "[curia] The alert watcher timed out and is being re-armed: there are no new alerts, and this is not a task. Do nothing and don't reply; just end this turn (ending it re-arms the watcher)."

	progressKeep    = 20
	progressLineMax = 200
)

var (
	askNumberRe = regexp.MustCompile(`#(\d+)`)
)

// ---------- Secretary helpers ----------

func (e *Engine) recordSecretarySession(sid string) error {
	if sid == "" {
		return nil
	}
	return atomicWriteFile(filepath.Join(e.Home, "secretary.session"), []byte(sid+"\n"), 0o644)
}

func (e *Engine) agySecretaryGuard() bool {
	return e.getenv("CURIA_SECRETARY") != "" && e.inSecretaryPane(e.cfg().TmuxSession)
}

func (e *Engine) secretaryPromptPath() string {
	p := filepath.Join(e.Home, "secretary-prompt.md")
	if fileExists(p) {
		return p
	}
	// Fallback: build minimal agy secretary prompt if secretary-prompt.md hasn't been written yet.
	body := e.loadBaseSecretaryPrompt()
	if strings.EqualFold(e.cfg().SecretaryAgent, "agy") {
		body += e.agySecretaryAddendum()
	}
	if hb := config.FormatPersonalHandbookSection(e.Home, e.cfg()); hb != "" {
		body = strings.TrimRight(body, "\n") + "\n\n" + hb
	}
	_ = atomicWriteFile(p, []byte(body), 0o644)
	return p
}

// loadSecretaryPromptRules reads secretary-prompt.md and guarantees $CURIA_HOME/handbook.md
// is attached if present on disk and not already embedded in the rendered prompt file.
func (e *Engine) loadSecretaryPromptRules() string {
	rulesBytes, _ := os.ReadFile(e.secretaryPromptPath())
	rules := string(rulesBytes)
	if hb := config.FormatPersonalHandbookSection(e.Home, e.cfg()); hb != "" {
		if !strings.Contains(rules, config.PersonalHandbookPath(e.Home)) {
			if rules == "" {
				rules = hb
			} else {
				rules = strings.TrimRight(rules, "\n") + "\n\n" + hb
			}
		}
	}
	return rules
}

func (e *Engine) loadBaseSecretaryPrompt() string {
	promptsDir := prompts.FindDir(e.getenv("CURIA_PROMPTS_DIR"), e.SelfBin)
	if content, ok := prompts.Load(e.Home, promptsDir, "secretary.md"); ok {
		return content
	}
	return ""
}

func (e *Engine) agySecretaryAddendum() string {
	return fmt.Sprintf("\n\n## Antigravity CLI（agy）秘书模式说明\n\n"+
		"- 你当前运行在原生 `agy`（Antigravity CLI）上，作为 curia 秘书（工作目录 `%s`）。\n"+
		"- 没有 Claude Code 的 `SendMessage` 工具：给**所有** worker（含 Claude Code / Cursor / Codex / agy）发消息、转发决策、催进展，一律通过 shell 执行 `curia send <名字> <<'EOF' ... EOF`。\n"+
		"- 每一轮开始时（含被叫醒的那一轮）用后台命令挂上监听 `curia watch`（后台跑，不要等它）。\n"+
		"- 静默结束本轮优先使用 `curia silent`（确保 `curia watch` 已挂起），`PostInvocation` hook 会零文本输出直接结束本轮。\n", e.Home)
}

func (e *Engine) secretaryNotesSummary(path string, maxChars int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	raw := strings.TrimSpace(string(b))
	if raw == "" {
		return ""
	}
	if len([]rune(raw)) <= maxChars {
		return raw
	}
	runes := []rune(raw)
	prefix := string(runes[:maxChars])
	if cut := strings.LastIndex(prefix, "\n"); cut >= len(prefix)/2 {
		prefix = prefix[:cut]
	}
	cfg := e.cfg()
	return strings.TrimRight(prefix, " \t\r\n") + "\n" + cfg.Tr(
		fmt.Sprintf("…（已截断，全文见 %s）", path),
		fmt.Sprintf("... (truncated; full notes in %s)", path),
	)
}

func (e *Engine) briefingQueueLines(items []string, maxChars int) []string {
	var out []string
	used := 0
	for _, line := range items {
		l := strings.TrimSpace(line)
		n := len([]rune(l))
		if used+n > maxChars {
			if len(out) == 0 {
				out = append(out, strings.TrimRight(truncateRunes(l, maxChars-1), " \t")+"…")
			}
			break
		}
		out = append(out, l)
		used += n + 1
	}
	more := len(items) - len(out)
	if more > 0 {
		cfg := e.cfg()
		out = append(out, cfg.Tr(
			fmt.Sprintf("…（另有 %d 条，用 `curia queue list --all` 查看）", more),
			fmt.Sprintf("… (%d more; see `curia queue list --all` for the full list)", more),
		))
	}
	return out
}

func (e *Engine) compactStatusSummary(shelvedLimit int) string {
	cfg := e.cfg()
	reg, err := e.Registry.Read()
	if err != nil || len(reg.Workers) == 0 {
		return cfg.Tr("当前没有 worker。", "No workers.")
	}
	var active, shelved []string
	for name, w := range reg.Workers {
		st := w.String("status")
		if st == "" {
			st = "STARTING"
		}
		if st == "STARTING" && fileExists(filepath.Join(e.Home, "workers", name, "busy")) {
			st = "PROGRESS"
		}
		summary := truncateRunes(strings.Join(strings.Fields(w.String("last_summary")), " "), 80)
		line := fmt.Sprintf("- %s [%s] %s", name, st, summary)
		if st == "SHELVED" {
			shelved = append(shelved, line)
		} else {
			active = append(active, line)
		}
	}
	sort.Strings(active)
	sort.Strings(shelved)
	var lines []string
	if len(active) > 0 {
		lines = append(lines, active...)
	}
	if len(shelved) > 0 {
		if shelvedLimit > 0 && len(shelved) > shelvedLimit {
			more := len(shelved) - shelvedLimit
			shelved = append(shelved[:shelvedLimit], cfg.Tr(
				fmt.Sprintf("…（另有 %d 个已挂起）", more),
				fmt.Sprintf("… (%d more shelved)", more),
			))
		}
		lines = append(lines, shelved...)
	}
	return strings.Join(lines, "\n")
}

func (e *Engine) secretaryStartupBriefing(watchdogNote string) string {
	cfg := e.cfg()
	promptsDir := prompts.FindDir(e.getenv("CURIA_PROMPTS_DIR"), e.SelfBin)
	secManual := prompts.Resolve(e.Home, promptsDir, "secretary.md")
	renderedPromptPath := filepath.Join(e.Home, "secretary-prompt.md")
	hbPath := config.PersonalHandbookPath(e.Home)
	_, hasHB := config.ReadPersonalHandbook(e.Home)

	var manualLine string
	switch secManual.Source {
	case prompts.SourceHomeOverride:
		manualLine = cfg.Tr(
			fmt.Sprintf("[curia] 状态目录 %s；你的工作手册文件 %s（完整渲染版见 %s）", e.Home, secManual.Path, renderedPromptPath),
			fmt.Sprintf("[curia] State directory %s; your work manual override %s (rendered at %s)", e.Home, secManual.Path, renderedPromptPath),
		)
	case prompts.SourcePromptsDir:
		manualLine = cfg.Tr(
			fmt.Sprintf("[curia] 状态目录 %s；你的工作手册文件 %s（完整渲染版见 %s）", e.Home, secManual.Path, renderedPromptPath),
			fmt.Sprintf("[curia] State directory %s; your work manual %s (rendered at %s)", e.Home, secManual.Path, renderedPromptPath),
		)
	default:
		if hasHB {
			manualLine = cfg.Tr(
				fmt.Sprintf("[curia] 状态目录 %s；通用工作手册已内嵌于二进制（完整渲染版见 %s）", e.Home, renderedPromptPath),
				fmt.Sprintf("[curia] State directory %s; built-in work manual is embedded in binary (rendered at %s)", e.Home, renderedPromptPath),
			)
		} else {
			manualLine = cfg.Tr(
				fmt.Sprintf("[curia] 状态目录 %s；通用工作手册已内嵌于二进制（完整渲染版见 %s；个人覆写层见 %s）", e.Home, renderedPromptPath, hbPath),
				fmt.Sprintf("[curia] State directory %s; built-in work manual is embedded in binary (rendered at %s; personal override at %s)", e.Home, renderedPromptPath, hbPath),
			)
		}
	}
	if hasHB {
		manualLine += cfg.Tr(
			fmt.Sprintf("；已自动加载用户个人工作手册 %s（优先级高于通用默认值）", hbPath),
			fmt.Sprintf("; personal handbook loaded from %s (overrides generic defaults)", hbPath),
		)
	}
	out := []string{
		manualLine,
		cfg.Tr(secretaryStartupReportZh, secretaryStartupReportEn),
	}
	if watchdogNote != "" {
		out = append(out, watchdogNote)
	}
	out = append(out, "", cfg.Tr("当前状态（来自 registry，以此为准）：", "Current state (from the registry; it is authoritative):"),
		e.compactStatusSummary(BriefingShelvedLimit))

	notesPath := filepath.Join(e.Home, "secretary-notes.md")
	if summary := e.secretaryNotesSummary(notesPath, cfg.EffectiveBriefingNotesMax()); summary != "" {
		out = append(out, "", cfg.Tr(fmt.Sprintf("秘书备忘摘要（%s）：", notesPath), fmt.Sprintf("Secretary notes summary (%s):", notesPath)), summary)
	}

	queuePath := e.Queue.QueuePath()
	if fileExists(queuePath) {
		if snap, err := e.Queue.LoadQueue(); err == nil {
			var todo, backlog, ideas []string
			for _, it := range snap.Todo {
				todo = append(todo, formatQueueRawLine(it))
			}
			for _, it := range snap.Doing {
				todo = append(todo, formatQueueRawLine(it))
			}
			for _, it := range snap.Later {
				backlog = append(backlog, formatQueueRawLine(it))
			}
			for _, it := range snap.Ideas {
				ideas = append(ideas, formatQueueRawLine(it))
			}
			if len(todo) > 0 {
				out = append(out, "", cfg.Tr(
					fmt.Sprintf("决策队列 %s 里还有 %d 件没定（待问、待答；一次只问用户一件）：", queuePath, len(todo)),
					fmt.Sprintf("The decision queue %s has %d undecided (To ask, Waiting; ask the user one at a time):", queuePath, len(todo)),
				))
				out = append(out, todo...)
			}
			if len(backlog) > 0 {
				out = append(out, "", cfg.Tr(
					fmt.Sprintf("另有 %d 件在「搁置」，用户提起前不问：", len(backlog)),
					fmt.Sprintf("And %d in Backlog, not to be asked about until the user brings them up:", len(backlog)),
				))
				out = append(out, e.briefingQueueLines(backlog, 450)...)
			}
			if len(ideas) > 0 {
				out = append(out, "", cfg.Tr(
					fmt.Sprintf("「记录」里 %d 条是用户让记下的想法，不是要问的问题：", len(ideas)),
					fmt.Sprintf("Ideas holds %d notes the user asked to keep, not questions:", len(ideas)),
				))
				out = append(out, e.briefingQueueLines(ideas, 450)...)
			}
		}
	}

	if snap, err := e.Queue.LoadNotices(); err == nil {
		if len(snap.Open) > 0 {
			out = append(out, "", cfg.Tr(
				fmt.Sprintf("待办事项 %s 里有 %d 件要用户去做的事（不是决策；用户做完 `curia notice done 编号`）：", e.Queue.NoticesPath(), len(snap.Open)),
				fmt.Sprintf("The to-do list %s has %d things for the user to do (not decisions; when the user has done one, `curia notice done N`):", e.Queue.NoticesPath(), len(snap.Open)),
			))
			for _, it := range snap.Open {
				numStr := ""
				if it.Num != nil {
					numStr = fmt.Sprintf("#%d ", *it.Num)
				}
				tag := ""
				if it.Worker != nil && *it.Worker != "" {
					tag = fmt.Sprintf("[%s] ", *it.Worker)
				}
				out = append(out, fmt.Sprintf("- %s%s%s", numStr, tag, it.Text))
			}
		}
	}

	lessonsPath := filepath.Join(e.Home, "lessons.md")
	if b, err := os.ReadFile(lessonsPath); err == nil {
		openPart := strings.SplitN(string(b), doneHeading(string(b)), 2)[0]
		n := 0
		for _, l := range strings.Split(openPart, "\n") {
			if strings.HasPrefix(l, "- ") {
				n++
			}
		}
		if n > 0 {
			out = append(out, "", cfg.Tr(
				fmt.Sprintf("lessons.md 里有 %d 条教训待复盘。", n),
				fmt.Sprintf("lessons.md has %d lessons waiting for the review.", n),
			))
		}
	}

	indexPath := filepath.Join(e.Home, "history", "INDEX.md")
	if b, err := os.ReadFile(indexPath); err == nil {
		var hLines []string
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "- ") {
				hLines = append(hLines, l)
			}
		}
		if len(hLines) > 0 {
			if len(hLines) > BriefingHistoryLimit {
				hLines = hLines[len(hLines)-BriefingHistoryLimit:]
			}
			out = append(out, "", cfg.Tr(
				fmt.Sprintf("历史索引最近 %d 条（检索旧事用 `curia history search` / `tail`）：", len(hLines)),
				fmt.Sprintf("The last %d lines of the history index (older: `curia history search` / `tail`):", len(hLines)),
			))
			for _, l := range hLines {
				if len([]rune(l)) > BriefingHistoryLineMax {
					l = strings.TrimRight(truncateRunes(l, BriefingHistoryLineMax-1), " \t") + "…"
				}
				out = append(out, l)
			}
		}
	}

	return truncateRunes(strings.Join(out, "\n"), 7500)
}

func formatQueueRawLine(it queue.QueueItem) string {
	var b strings.Builder
	b.WriteString("- ")
	if it.Num != nil {
		fmt.Fprintf(&b, "#%d ", *it.Num)
	}
	if it.Worker != nil && *it.Worker != "" {
		fmt.Fprintf(&b, "[%s] ", *it.Worker)
	}
	b.WriteString(it.Text)
	return b.String()
}

func doneHeading(text string) string {
	if strings.Contains(text, "\n## Done") && !strings.Contains(text, "\n## 已处理") {
		return "\n## Done"
	}
	return "\n## 已处理"
}

func (e *Engine) takeProgress() []string {
	inbox := filepath.Join(e.Home, ProgressInbox)
	taking := filepath.Join(e.Home, fmt.Sprintf("%s.%d", ProgressInbox, os.Getpid()))
	if err := os.Rename(inbox, taking); err != nil {
		return nil
	}
	defer os.Remove(taking)
	raw, err := os.ReadFile(taking)
	if err != nil {
		return nil
	}
	cfg := e.cfg()

	type progressItem struct {
		name    string
		line    string
		count   int
		lastSeq int
	}
	byWorker := make(map[string]*progressItem)
	var anon []*progressItem
	seq := 0

	for _, rawLine := range strings.Split(string(raw), "\n") {
		rawLine = strings.TrimSpace(rawLine)
		if rawLine == "" {
			continue
		}
		var en map[string]any
		if json.Unmarshal([]byte(rawLine), &en) != nil {
			continue
		}
		txt := asStr(en["text"])
		r := parseReport(txt)
		typ := reportType(r)
		var parts []string
		for _, k := range []string{"DID", "NEXT"} {
			if v := strings.Join(strings.Fields(r[k]), " "); v != "" {
				parts = append(parts, v)
			}
		}
		body := strings.Join(parts, cfg.Tr("；下一步：", "; next: "))
		if body == "" {
			body = strings.Join(strings.Fields(txt), " ")
		}
		tag := ""
		if typ == "WAITING" {
			tag = cfg.Tr("（等待中）", "(waiting) ")
		}
		if len([]rune(body)) > progressLineMax {
			body = strings.TrimRight(truncateRunes(body, progressLineMax-1), " \t") + "…"
		}
		at := asStr(en["at"])
		hhmm := ""
		if len(at) >= 16 {
			hhmm = at[11:16]
		}
		name := strings.TrimSpace(asStr(en["name"]))
		formatted := fmt.Sprintf("- [%s %s] %s%s", name, hhmm, tag, body)
		seq++
		if name == "" {
			anon = append(anon, &progressItem{line: formatted, count: 1, lastSeq: seq})
			continue
		}
		if prev, ok := byWorker[name]; ok {
			prev.line = formatted
			prev.count++
			prev.lastSeq = seq
		} else {
			byWorker[name] = &progressItem{name: name, line: formatted, count: 1, lastSeq: seq}
		}
	}

	items := make([]*progressItem, 0, len(byWorker)+len(anon))
	for _, it := range byWorker {
		items = append(items, it)
	}
	items = append(items, anon...)
	sort.Slice(items, func(i, j int) bool { return items[i].lastSeq < items[j].lastSeq })

	lines := make([]string, 0, len(items))
	for _, it := range items {
		line := it.line
		if it.count > 1 {
			omitted := it.count - 1
			line += " " + cfg.Tr(
				fmt.Sprintf("(已合并省略 %d 条更早进度)", omitted),
				fmt.Sprintf("(%d earlier progress updates collapsed)", omitted),
			)
		}
		lines = append(lines, line)
	}
	if len(lines) > progressKeep {
		dropped := len(lines) - progressKeep
		lines = append([]string{cfg.Tr(
			fmt.Sprintf("- （更早的 %d 条略，见 `curia log 名字`）", dropped),
			fmt.Sprintf("- (%d earlier ones left out; see `curia log NAME`)", dropped),
		)}, lines[dropped:]...)
	}
	return lines
}

func (e *Engine) lastReviewDate() (time.Time, bool) {
	if b, err := os.ReadFile(filepath.Join(e.Home, ReviewLastFile)); err == nil {
		if t, err := time.Parse("2006-01-02", strings.TrimSpace(string(b))); err == nil {
			return t, true
		}
	}
	entries, err := os.ReadDir(filepath.Join(e.Home, "reviews"))
	if err != nil {
		return time.Time{}, false
	}
	var best time.Time
	found := false
	for _, en := range entries {
		name := en.Name()
		if len(name) >= 10 {
			if t, err := time.Parse("2006-01-02", name[:10]); err == nil {
				if !found || t.After(best) {
					best = t
					found = true
				}
			}
		}
	}
	return best, found
}

func (e *Engine) reviewDue() bool {
	cfg := e.cfg()
	every := configInt(cfg, "review_every_days", 3)
	if every <= 0 {
		return false
	}
	last, ok := e.lastReviewDate()
	if !ok {
		return true
	}
	today := time.Date(e.now().Year(), e.now().Month(), e.now().Day(), 0, 0, 0, 0, time.UTC)
	days := int(today.Sub(last).Hours() / 24)
	return days >= every
}

func (e *Engine) firstSightToday() string {
	today := e.now().Format("2006-01-02")
	seenPath := filepath.Join(e.Home, "user-seen.date")
	if b, err := os.ReadFile(seenPath); err == nil && strings.TrimSpace(string(b)) == today {
		return ""
	}
	_ = atomicWriteFile(seenPath, []byte(today+"\n"), 0o644)
	cfg := e.cfg()
	if e.reviewDue() {
		prevStr := cfg.Tr("没有记录", "no record")
		if prev, ok := e.lastReviewDate(); ok {
			prevStr = prev.Format("2006-01-02")
		}
		every := configInt(cfg, "review_every_days", 3)
		return cfg.Tr(
			fmt.Sprintf("[curia] 今天第一次见用户，距上次复盘（%s）已满 %d 天：先跑 `curia review` 开今天的复盘 worker，收据一行，再回应用户这条消息。", prevStr, every),
			fmt.Sprintf("[curia] First time you see the user today, and the last review (%s) was %d or more days ago: first run `curia review` to start today's review worker, give a one-line receipt, then answer the user's message.", prevStr, every),
		)
	}
	return ""
}

func (e *Engine) overdueAskNote() string {
	cfg := e.cfg()
	limit := configInt(cfg, "ask_overdue_minutes", 30)
	if limit <= 0 || fileExists(filepath.Join(e.Home, DNDFile)) {
		return ""
	}
	snap, err := e.Queue.LoadQueue()
	if err != nil {
		return ""
	}
	meta := e.readQueueMeta()
	nowT := e.now()
	nowSec := float64(nowT.UnixNano()) / 1e9

	type todoRec struct {
		item  queue.QueueItem
		num   int
		since time.Time
		mins  float64
	}
	var allTodos []todoRec
	var waiting []int
	for _, it := range snap.Doing {
		if it.Num != nil {
			waiting = append(waiting, *it.Num)
		}
	}
	for _, it := range snap.Todo {
		if it.Num == nil {
			continue
		}
		since := time.Time{}
		if entry := meta[strconv.Itoa(*it.Num)]; entry != nil {
			for _, k := range []string{"todo_at", "at", "added"} {
				if raw := asStr(entry[k]); raw != "" {
					if t, err := parseISOAware(raw); err == nil {
						since = t
						break
					}
					if t, err := time.ParseInLocation("2006-01-02", raw, time.Local); err == nil {
						since = t
						break
					}
				}
			}
		}
		mins := 0.0
		if !since.IsZero() {
			mins = nowT.Sub(since).Minutes()
		}
		allTodos = append(allTodos, todoRec{item: it, num: *it.Num, since: since, mins: mins})
	}
	var late []todoRec
	for _, tr := range allTodos {
		if !tr.since.IsZero() && tr.mins >= float64(limit) {
			late = append(late, tr)
		}
	}
	sort.Slice(late, func(i, j int) bool { return late[i].mins > late[j].mins })

	statePath := filepath.Join(e.Home, OverdueAsksFile)
	state := map[string]map[string]any{}
	if b, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(b, &state)
	}
	keep := map[string]bool{}
	for _, tr := range allTodos {
		keep[strconv.Itoa(tr.num)] = true
	}
	for k := range state {
		if !keep[k] {
			delete(state, k)
		}
	}

	note := ""
	if len(late) > 0 {
		first := late[0]
		numKey := strconv.Itoa(first.num)
		sinceISO := first.since.Format(time.RFC3339)
		told := state[numKey]
		if told == nil || asStr(told["since"]) != sinceISO || nowSec-floatField(told, "at") >= float64(limit*60) {
			state[numKey] = map[string]any{"since": sinceISO, "at": nowSec}
			itemLine := formatToAskLine(first.item, first.mins, cfg.IsZh())
			more := len(late) - 1
			var waitPartZh, waitPartEn string
			if len(waiting) == 0 {
				waitPartZh = "「待答」空着：现在就用文字问它，这条消息只问这一件。"
				waitPartEn = "Nothing is waiting for an answer: ask it now, in text, this one alone in the message. "
			} else {
				var nums []string
				for _, w := range waiting {
					nums = append(nums, fmt.Sprintf("#%d", w))
				}
				joined := strings.Join(nums, " ")
				waitPartZh = fmt.Sprintf("「待答」还有 %s：用户回应了那件（答了，或说一时答不了）就紧接着问这件，别再让它被汇报冲掉。", joined)
				waitPartEn = fmt.Sprintf("Still waiting for an answer: %s; as soon as the user responds to that one (answers, or says they can't yet), ask this one; don't let reports push it aside again. ", joined)
			}
			moreZh, moreEn := "", ""
			if more > 0 {
				moreZh = fmt.Sprintf("另有 %d 件也等了超过 %d 分钟，问完这件按同样办。", more, limit)
				moreEn = fmt.Sprintf(" %d more have waited over %d minutes too; same for each after this one.", more, limit)
			}
			note = cfg.Tr(
				fmt.Sprintf("[漏问] %s，还没问用户。%s不用问了的给个去处：`curia queue move %d done --note \"原因\"` 或 `backlog`。%s", itemLine, waitPartZh, first.num, moreZh),
				fmt.Sprintf("[unasked] %s: the user hasn't been asked yet. %sIf it no longer needs asking, move it: `curia queue move %d done --note \"why\"` or `backlog`.%s", itemLine, waitPartEn, first.num, moreEn),
			)
		}
	}
	if b, err := json.Marshal(state); err == nil {
		_ = atomicWriteFile(statePath, b, 0o644)
	}
	return note
}

func (e *Engine) readQueueMeta() map[string]map[string]any {
	out := map[string]map[string]any{}
	if b, err := os.ReadFile(e.Queue.MetaPath()); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func formatToAskLine(it queue.QueueItem, mins float64, zh bool) string {
	num := 0
	if it.Num != nil {
		num = *it.Num
	}
	tag := ""
	if it.Worker != nil && *it.Worker != "" {
		tag = fmt.Sprintf("[%s] ", *it.Worker)
	}
	age := ""
	if mins >= 60 {
		if zh {
			age = fmt.Sprintf("（已等 %.1fh）", mins/60)
		} else {
			age = fmt.Sprintf(" (waiting %.1fh)", mins/60)
		}
	} else if mins >= 1 {
		if zh {
			age = fmt.Sprintf("（已等 %dm）", int(mins))
		} else {
			age = fmt.Sprintf(" (waiting %dm)", int(mins))
		}
	}
	return fmt.Sprintf("#%d %s%s%s", num, tag, truncateRunes(strings.Join(strings.Fields(it.Text), " "), 70), age)
}

func (e *Engine) nextAskHint() string {
	snap, err := e.Queue.LoadQueue()
	if err != nil {
		return ""
	}
	var firstTodo *queue.QueueItem
	var waiting []string
	for i := range snap.Todo {
		if snap.Todo[i].Num != nil {
			c := snap.Todo[i]
			firstTodo = &c
			break
		}
	}
	for _, it := range snap.Doing {
		if it.Num != nil {
			waiting = append(waiting, fmt.Sprintf("#%d", *it.Num))
		}
	}
	if firstTodo == nil {
		return ""
	}
	cfg := e.cfg()
	line := formatToAskLine(*firstTodo, 0, cfg.IsZh())
	res := cfg.Tr("接着问用户："+line, "Ask the user next: "+line)
	if len(waiting) > 0 {
		joined := strings.Join(waiting, " ")
		res += cfg.Tr(
			fmt.Sprintf("（「待答」还有 %s：用户没回应它就等用户回应了再问。）", joined),
			fmt.Sprintf(" (Still waiting for an answer: %s; if the user hasn't responded to it, ask once they have.)", joined),
		)
	}
	return res
}

func isUserDecision(text string) bool {
	t := strings.TrimLeft(text, " \t\r\n")
	return strings.HasPrefix(t, "用户决策") || strings.HasPrefix(t, "User decision")
}

func (e *Engine) markAnswered(name, text string) {
	if !isUserDecision(text) {
		return
	}
	cfg := e.cfg()
	firstLine := strings.SplitN(strings.TrimLeft(text, " \t\r\n"), "\n", 2)[0]
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		w := reg.Workers[name]
		if w == nil {
			return nil
		}
		st := w.String("status")
		if st != "NEED_DECISION" && st != "BLOCKED" {
			return nil
		}
		w["status"] = "PROGRESS"
		w["pending_ask"] = nil
		w["last_summary"] = truncateRunes(cfg.Tr("已答，在处理："+firstLine, "answered, working on it: "+firstLine), 200)
		return nil
	})
}

func askedNumbers(questions []any) (order []string, byNum map[string][]map[string]any) {
	byNum = make(map[string][]map[string]any)
	for _, rawQ := range questions {
		q, ok := rawQ.(map[string]any)
		if !ok {
			continue
		}
		m := askNumberRe.FindStringSubmatch(asStr(q["header"]))
		if m == nil {
			m = askNumberRe.FindStringSubmatch(asStr(q["question"]))
		}
		if m != nil {
			num := m[1]
			if _, exists := byNum[num]; !exists {
				order = append(order, num)
			}
			byNum[num] = append(byNum[num], q)
		}
	}
	return order, byNum
}

func (e *Engine) queueItemSection(numStr string) string {
	num, err := strconv.Atoi(numStr)
	if err != nil {
		return ""
	}
	snap, err := e.Queue.LoadQueue()
	if err != nil {
		return ""
	}
	for _, it := range snap.Todo {
		if it.Num != nil && *it.Num == num {
			return "todo"
		}
	}
	for _, it := range snap.Doing {
		if it.Num != nil && *it.Num == num {
			return "doing"
		}
	}
	for _, it := range snap.Later {
		if it.Num != nil && *it.Num == num {
			return "later"
		}
	}
	for _, it := range snap.Ideas {
		if it.Num != nil && *it.Num == num {
			return "ideas"
		}
	}
	for _, it := range snap.Done {
		if it.Num != nil && *it.Num == num {
			return "done"
		}
	}
	return ""
}

func (e *Engine) queueMoveQuietly(numStr, to, note string) {
	num, err := strconv.Atoi(numStr)
	if err != nil {
		return
	}
	_, _ = e.Queue.DecideItem(num, note, to, e.now().Format("2006-01-02"))
}

func choseOptions(q map[string]any, answer string) bool {
	if answer == "" {
		return false
	}
	labels := make(map[string]bool)
	if opts, ok := q["options"].([]any); ok {
		for _, ro := range opts {
			if om, ok := ro.(map[string]any); ok {
				labels[asStr(om["label"])] = true
			}
		}
	}
	if labels[answer] {
		return true
	}
	parts := strings.Split(answer, ",")
	for _, p := range parts {
		if !labels[strings.TrimSpace(p)] {
			return false
		}
	}
	return len(parts) > 0
}

// ---------- Claude Code Secretary Hooks ----------

func (e *Engine) hookSecretarySessionStart(data map[string]any) Result {
	watchdogNote := e.ensureReminderChecker()
	sid := asStr(data["session_id"])
	if sid != "" {
		if err := e.recordSecretarySession(sid); err != nil {
			watchdogNote += fmt.Sprintf("\n[curia watchdog] Could not record secretary session: %v", err)
		}
	}
	brief := e.secretaryStartupBriefing(watchdogNote)
	runPID := e.currentRun()
	if runPID == 0 {
		runPID = os.Getppid()
	}
	_, procStart, ok := ProcessStat(runPID)
	keySuffix := sid
	if ok && procStart != "" {
		keySuffix = procStart
	}
	key := fmt.Sprintf("secretary-startup-%d-%s", runPID, keySuffix)
	cfg := e.cfg()
	e.RaiseAlertFile(cfg.Tr(secretaryStartupReportZh, secretaryStartupReportEn), key)
	return Result{Known: true, Stdout: brief + "\n"}
}

func (e *Engine) hookSecretaryPrompt(data map[string]any) Result {
	var contextParts []string
	if wn := e.ensureReminderChecker(); wn != "" {
		contextParts = append(contextParts, wn)
	}
	cfg := e.cfg()
	if progress := e.takeProgress(); len(progress) > 0 {
		head := cfg.Tr("[curia 进度] 仅同步进度（不用转告用户、不用回复 worker）：",
			"[curia progress] Status only (don't pass it on to the user or answer workers):")
		contextParts = append(contextParts, strings.Join(append([]string{head}, progress...), "\n"))
	}
	if !startsWithNotUser(asStr(data["prompt"])) {
		if err := atomicWriteFile(filepath.Join(e.Home, UserTurnFile), []byte(e.nowISO()), 0o644); err != nil {
			contextParts = append(contextParts, fmt.Sprintf("[curia watchdog] Could not record user activity: %v", err))
		} else {
			_ = os.Remove(filepath.Join(e.Home, IdleNudgesFile))
			if daily := e.firstSightToday(); daily != "" {
				contextParts = append([]string{daily}, contextParts...)
			}
		}
	} else {
		_ = os.Remove(filepath.Join(e.Home, UserTurnFile))
	}
	if overdue := e.overdueAskNote(); overdue != "" {
		contextParts = append(contextParts, overdue)
	}
	if len(contextParts) == 0 {
		return Result{Known: true}
	}
	return jsonReply(map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "UserPromptSubmit",
			"additionalContext": strings.Join(contextParts, "\n\n"),
		},
	})
}

func (e *Engine) hookSecretarySend(data map[string]any) Result {
	inp, _ := data["tool_input"].(map[string]any)
	to := strings.SplitN(asStr(inp["to"]), " [", 2)[0]
	if to == "" {
		return Result{Known: true}
	}
	found := false
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		if _, ok := reg.Workers[to]; !ok {
			return nil
		}
		found = true
		reg.Focus = to
		return nil
	})
	if !found {
		return Result{Known: true}
	}
	msg := asStr(inp["message"])
	e.appendLog(to, "secretary→worker", msg)
	e.markAnswered(to, msg)
	return Result{Known: true}
}

func (e *Engine) hookSecretaryStop() Result {
	_ = os.Remove(filepath.Join(e.Home, UserTurnFile))
	return Result{Known: true}
}

func (e *Engine) askGateReason(toolName string) string {
	cfg := e.cfg()
	if !fileExists(filepath.Join(e.Home, UserTurnFile)) {
		return cfg.Tr(
			"这一轮不是用户刚说话开的（汇报、告警、提醒叫醒的），用户可能不在键盘前，框开着时你也收不到汇报和告警。不开选择框：要定的事 `curia queue add`，等用户下次说话再问。",
			"This turn wasn't started by the user (a report, alert or reminder woke you): they may not be at the keyboard, and while a box is open you hear no reports or alerts. No choice box: `curia queue add` the question and ask when the user next speaks.",
		)
	}
	askTold := filepath.Join(e.Home, AskToldFile)
	if !fileExists(askTold) {
		_ = atomicWriteFile(askTold, []byte(e.nowISO()), 0o644)
		return cfg.Tr(
			fmt.Sprintf("第一次用选择框：先用文字告诉用户一声——框开着时打的字会被吞，数字直接选中对应选项；按 Esc 回到普通对话，这件留在待答，之后用文字答也行。说完再调用一次 %s。", toolName),
			fmt.Sprintf("First choice box: tell the user in text first — while a box is open, typed text is lost and a digit picks that option at once; Esc goes back to the normal chat and the item stays waiting, to be answered in text later. Then call %s again.", toolName),
		)
	}
	return ""
}

func (e *Engine) hookSecretaryAsk(data map[string]any) Result {
	if why := e.askGateReason("AskUserQuestion"); why != "" {
		return jsonReply(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":            "PreToolUse",
				"permissionDecision":       "deny",
				"permissionDecisionReason": why,
			},
		})
	}
	inp, _ := data["tool_input"].(map[string]any)
	qs, _ := inp["questions"].([]any)
	order, _ := askedNumbers(qs)
	for _, num := range order {
		sec := e.queueItemSection(num)
		if sec == "todo" || sec == "later" || sec == "ideas" {
			e.queueMoveQuietly(num, "doing", "")
		}
	}
	return Result{Known: true}
}

func (e *Engine) hookSecretaryAnswered(data map[string]any) Result {
	inp, _ := data["tool_input"].(map[string]any)
	resp, _ := data["tool_response"].(map[string]any)
	if inp == nil {
		inp = map[string]any{}
	}
	if resp == nil {
		resp = map[string]any{}
	}
	answers, _ := inp["answers"].(map[string]any)
	if len(answers) == 0 {
		answers, _ = resp["answers"].(map[string]any)
	}
	rawNotes, _ := inp["annotations"].(map[string]any)
	if len(rawNotes) == 0 {
		rawNotes, _ = resp["annotations"].(map[string]any)
	}
	notes := make(map[string]string)
	for k, v := range rawNotes {
		if m, ok := v.(map[string]any); ok {
			if n := strings.TrimSpace(asStr(m["notes"])); n != "" {
				notes[k] = n
			}
		}
	}
	qs, _ := inp["questions"].([]any)
	if len(qs) == 0 {
		qs, _ = resp["questions"].([]any)
	}

	cfg := e.cfg()
	order, byNum := askedNumbers(qs)
	var doneList, leftList []string
	for _, num := range order {
		sec := e.queueItemSection(num)
		if sec == "" || sec == "done" {
			continue
		}
		allOpts := true
		var parts []string
		for _, q := range byNum[num] {
			qText := asStr(q["question"])
			ans := strings.TrimSpace(asStr(answers[qText]))
			if ans != "" {
				seg := fmt.Sprintf("%s → %s", qText, ans)
				if notes[qText] != "" {
					seg += fmt.Sprintf("（%s）", notes[qText])
				}
				parts = append(parts, seg)
			}
			if !choseOptions(q, ans) || notes[qText] != "" {
				allOpts = false
			}
		}
		summary := strings.Join(parts, "；")
		if allOpts {
			e.queueMoveQuietly(num, "done", cfg.Tr("选择框，用户答："+summary, "choice box, the user answered: "+summary))
			doneList = append(doneList, fmt.Sprintf("#%s（%s）", num, summary))
		} else {
			entry := "#" + num
			if summary != "" {
				entry += fmt.Sprintf("（%s）", summary)
			}
			leftList = append(leftList, entry)
		}
	}

	var lines []string
	if len(doneList) > 0 {
		lines = append(lines, cfg.Tr(
			fmt.Sprintf("[curia] 按选择框的回答移到了已处理：%s。标了 worker 的照常以「用户决策：」转过去。", strings.Join(doneList, "，")),
			fmt.Sprintf("[curia] Moved to Done by the box's answers: %s. Pass each on to its worker as usual (\"User decision: …\").", strings.Join(doneList, ", ")),
		))
	}
	if len(leftList) > 0 {
		lines = append(lines, cfg.Tr(
			fmt.Sprintf("[curia] 还在待答：%s：用户打了字、加了备注或没答完，按文字回答的规矩办。", strings.Join(leftList, "，")),
			fmt.Sprintf("[curia] Still waiting: %s: typed text, a note or not all answered; handle it as an answer in words.", strings.Join(leftList, ", ")),
		))
	}
	if len(doneList) > 0 {
		if hint := e.nextAskHint(); hint != "" {
			lines = append(lines, "[curia] "+hint)
		}
	}
	if len(lines) == 0 {
		return Result{Known: true}
	}
	return jsonReply(map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "PostToolUse",
			"additionalContext": strings.Join(lines, "\n"),
		},
	})
}

func (e *Engine) claudeSessionOwnerPID(sessionID string) int {
	if sessionID == "" {
		return 0
	}
	cdir := strings.TrimSpace(e.getenv("CLAUDE_CONFIG_DIR"))
	if cdir == "" {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			cdir = filepath.Join(h, ".claude")
		}
	}
	if cdir == "" {
		return 0
	}
	matches, _ := filepath.Glob(filepath.Join(cdir, "sessions", "*.json"))
	for _, f := range matches {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s struct {
			PID       int    `json:"pid"`
			SessionID string `json:"sessionId"`
			ProcStart string `json:"procStart"`
		}
		if json.Unmarshal(b, &s) != nil || s.PID <= 0 || s.PID == os.Getpid() {
			continue
		}
		if s.SessionID != sessionID {
			continue
		}
		if ProcessAlive(s.PID, s.ProcStart) {
			return s.PID
		}
	}
	return 0
}

func (e *Engine) ownerAlive(pid int) bool {
	if e.OwnerAliveFn != nil {
		return e.OwnerAliveFn(pid)
	}
	return ProcessAlive(pid, "")
}

func (e *Engine) hookSecretaryWatch(data map[string]any, delaySecs int) Result {
	owner := e.claudeSessionOwnerPID(asStr(data["session_id"]))
	if owner <= 0 {
		owner = os.Getppid()
	}
	alertsDir := filepath.Join(e.Home, "alerts")
	doneDir := filepath.Join(alertsDir, "delivered")
	inflightPath := filepath.Join(alertsDir, "inflight.json")

	timeoutSecs := e.WatchTimeoutSecs - e.WatchMarginSecs
	if timeoutSecs < 1 {
		timeoutSecs = 1
	}
	pollInterval := e.WatchPollInterval
	if pollInterval <= 0 {
		pollInterval = time.Second
	}
	deadline := time.Now().Add(time.Duration(timeoutSecs) * time.Second)
	quietUntil := time.Now().Add(time.Duration(delaySecs) * time.Second)

	var lockFile *os.File
	defer func() {
		if lockFile != nil {
			_ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN)
			_ = lockFile.Close()
		}
	}()

	ready := false
	var batch []string
	fault := ""
	var lastBeat time.Time
	cfg := e.cfg()

	for {
		if !e.ownerAlive(owner) {
			return Result{Known: true}
		}
		if time.Now().After(deadline) {
			return Result{Known: true, Stderr: cfg.Tr(watchRearmZh, watchRearmEn) + "\n", ExitCode: 2}
		}

		err := func() error {
			if lockFile == nil {
				if err := os.MkdirAll(e.Home, 0o755); err != nil {
					return err
				}
				f, err := os.OpenFile(filepath.Join(e.Home, "watch.lock"), os.O_CREATE|os.O_RDWR, 0o644)
				if err != nil {
					return err
				}
				if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
					_ = f.Close()
					if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
						return errAlreadyArmed
					}
					return err
				}
				lockFile = f
			}

			if lastBeat.IsZero() || time.Since(lastBeat) >= WatchBeatSecs*time.Second {
				e.watchBeat(false)
				lastBeat = time.Now()
			}

			if !ready {
				if err := os.WriteFile(filepath.Join(e.Home, WatchPIDFile), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
					return err
				}
				if err := os.MkdirAll(doneDir, 0o755); err != nil {
					return err
				}
				evName := asStr(data["hook_event_name"])
				if evName == "Stop" {
					_ = os.Remove(inflightPath)
				} else if evName == "StopFailure" && fileExists(inflightPath) {
					raw, err := os.ReadFile(inflightPath)
					if err != nil {
						return err
					}
					var names []string
					if err := json.Unmarshal(raw, &names); err != nil {
						return err
					}
					again := e.alertsAgain(alertsDir)
					for _, n := range names {
						again[n] = true
					}
					e.saveAlertsAgain(alertsDir, again)
					for _, n := range names {
						src := filepath.Join(doneDir, n)
						if fileExists(src) {
							if err := os.Rename(src, filepath.Join(alertsDir, n)); err != nil {
								return err
							}
						}
					}
					_ = os.Remove(inflightPath)
				}
				ready = true
			}

			if time.Now().Before(quietUntil) {
				return nil
			}

			if len(batch) == 0 {
				matches, _ := filepath.Glob(filepath.Join(alertsDir, "*.txt"))
				sort.Strings(matches)
				batch = matches
			}
			if len(batch) > 0 {
				again := e.alertsAgain(alertsDir)
				var entries []alertEntry
				var shown []skippedAlert
				var batchNames []string
				for _, f := range batch {
					base := filepath.Base(f)
					batchNames = append(batchNames, base)
					readPath := f
					if !fileExists(readPath) {
						readPath = filepath.Join(doneDir, base)
					}
					raw, err := os.ReadFile(readPath)
					if err != nil {
						return err
					}
					text := strings.TrimSpace(string(raw))
					if again[base] {
						first := base
						if text != "" {
							first = strings.SplitN(text, "\n", 2)[0]
						}
						shown = append(shown, skippedAlert{Name: base, First: first})
					} else {
						entries = append(entries, alertEntry{Kind: umb.AlertKind(text), Text: text})
					}
				}

				var existingNames []string
				if raw, err := os.ReadFile(inflightPath); err == nil {
					_ = json.Unmarshal(raw, &existingNames)
				}
				merged := dedupStringsOrder(append(existingNames, batchNames...))
				b, _ := json.Marshal(merged)
				if err := atomicWriteFile(inflightPath, b, 0o644); err != nil {
					return err
				}
				for _, f := range batch {
					if fileExists(f) {
						if err := os.Rename(f, filepath.Join(doneDir, filepath.Base(f))); err != nil {
							return err
						}
					}
				}
				if len(shown) > 0 {
					entries = append(entries, e.skippedAlertEntries(shown, doneDir)...)
				}
				changedAgain := false
				for _, n := range batchNames {
					if again[n] {
						delete(again, n)
						changedAgain = true
					}
				}
				if changedAgain {
					e.saveAlertsAgain(alertsDir, again)
				}
				if fault != "" {
					entries = append([]alertEntry{{Kind: "error", Text: "[curia watchdog] Alert watcher recovered after storage failure: " + fault}}, entries...)
				}
				e.watchBeat(true)
				return &watchDeliveredErr{payload: e.alertPayload(entries)}
			}

			if fault != "" {
				e.RaiseAlert("[curia watchdog] Alert watcher recovered after storage failure: "+fault, "")
				fault = ""
			}
			return nil
		}()

		if errors.Is(err, errAlreadyArmed) {
			return Result{Known: true}
		}
		var deliv *watchDeliveredErr
		if errors.As(err, &deliv) {
			return Result{Known: true, Stderr: deliv.payload + "\n", ExitCode: 2}
		}
		if err != nil && fault == "" {
			fault = err.Error()
		}
		e.sleep(pollInterval)
	}
}

var errAlreadyArmed = errors.New("already armed")

type watchDeliveredErr struct {
	payload string
}

func (w *watchDeliveredErr) Error() string { return "delivered" }

func dedupStringsOrder(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ---------- Agy Secretary Hooks ----------

func (e *Engine) hookAgySecretarySessionStart(data map[string]any) Result {
	if !e.agySecretaryGuard() || AgyIsSubagent(data) {
		return jsonReply(map[string]any{})
	}
	watchdogNote := e.ensureReminderChecker()
	sid := firstNonEmpty(asStr(data["conversationId"]), asStr(data["session_id"]))
	if sid != "" {
		if err := e.recordSecretarySession(sid); err != nil {
			watchdogNote += fmt.Sprintf("\n[curia watchdog] Could not record secretary session: %v", err)
		}
	}
	st := e.ReadAgySecretaryState()
	runPID := intField(st, "run_pid")
	if runPID == 0 {
		runPID = e.currentRun()
	}
	cpVal := -1
	if sid != "" {
		if cp, ok := e.AgyLatestCheckpoint(sid, 0); ok {
			cpVal = cp
		}
	}
	today := e.now().Format("2006-01-02")
	nowSec := float64(e.now().UnixNano()) / 1e9
	if sid != "" {
		e.UpdateAgySecretarySession(sid, map[string]any{
			"injected_at":       nowSec,
			"checkpoint_step":   cpVal,
			"last_active_date":  today,
			"ctx_warned_tokens": 0,
		})
	}
	e.UpdateAgySecretaryState(map[string]any{
		"session_id":            firstNonEmpty(sid, asStr(st["session_id"])),
		"status":                "idle",
		"updated_at":            nowSec,
		"prompt_injected_run":   runPID,
		"prompt_injected_sid":   sid,
		"briefing_injected_run": runPID,
		"checkpoint_step":       cpVal,
	})
	rules := e.loadSecretaryPromptRules()
	brief := e.secretaryStartupBriefing(watchdogNote)
	var parts []string
	if rules != "" {
		parts = append(parts, rules)
	}
	if brief != "" {
		parts = append(parts, "---\n\n"+brief)
	}
	return jsonReply(AgyInjectSteps(parts...))
}

func (e *Engine) hookAgySecretaryPrompt(data map[string]any) Result {
	if !e.agySecretaryGuard() || AgyIsSubagent(data) {
		return jsonReply(map[string]any{})
	}
	cfg := e.cfg()
	st := e.ReadAgySecretaryState()
	sid := firstNonEmpty(asStr(data["conversationId"]), asStr(st["session_id"]))
	if sid != "" && sid != asStr(st["session_id"]) {
		_ = e.recordSecretarySession(sid)
	}
	runPID := intField(st, "run_pid")
	if runPID == 0 {
		runPID = e.currentRun()
	}
	sessions := e.ReadAgySecretarySessions()
	rec := sessions[sid]
	cpStep, hasCP := e.AgyLatestCheckpoint(sid, 0)
	prevCP := -1
	if rec != nil && rec["checkpoint_step"] != nil {
		prevCP = intField(rec, "checkpoint_step")
	} else if sid != "" && asStr(st["prompt_injected_sid"]) == sid && st["checkpoint_step"] != nil {
		prevCP = intField(st, "checkpoint_step")
	}
	newCheckpoint := hasCP && cpStep > prevCP

	var sidInjected bool
	if sid != "" {
		sidInjected = (rec != nil && floatField(rec, "injected_at") > 0) ||
			asStr(st["prompt_injected_sid"]) == sid ||
			(asStr(st["prompt_injected_sid"]) == "" && asStr(st["session_id"]) == sid && runPID > 0 && intField(st, "prompt_injected_run") == runPID)
	} else {
		sidInjected = runPID > 0 && intField(st, "prompt_injected_run") == runPID
	}
	needBriefOnly := sidInjected && !newCheckpoint && runPID > 0 && intField(st, "briefing_injected_run") != runPID

	var contextParts []string
	stateUpdates := map[string]any{}
	nowSec := float64(e.now().UnixNano()) / 1e9
	today := e.now().Format("2006-01-02")

	if newCheckpoint {
		rules := e.loadSecretaryPromptRules()
		brief := e.secretaryStartupBriefing(e.ensureReminderChecker())
		contextParts = append(contextParts, cfg.Tr(
			"[curia] 检测到会话刚触发 CHECKPOINT 上下文压缩，已重新注入完整秘书规则与当前状态简报（磁盘上的 registry / queue / notices / secretary-notes.md 为准）。",
			"[curia] Detected a new CHECKPOINT context compaction; re-injecting the full secretary rules and current status briefing (disk state in registry / queue / notices / secretary-notes.md is authoritative).",
		))
		if rules != "" {
			contextParts = append(contextParts, rules)
		}
		if brief != "" {
			contextParts = append(contextParts, "---\n\n"+brief)
		}
		if sid != "" {
			rec = e.UpdateAgySecretarySession(sid, map[string]any{
				"injected_at":       nowSec,
				"checkpoint_step":   cpStep,
				"last_active_date":  today,
				"ctx_warned_tokens": 0,
			})
		}
		stateUpdates["prompt_injected_sid"] = sid
		stateUpdates["prompt_injected_run"] = runPID
		stateUpdates["briefing_injected_run"] = runPID
		stateUpdates["checkpoint_step"] = cpStep
	} else if runPID > 0 && !sidInjected {
		rules := e.loadSecretaryPromptRules()
		brief := e.secretaryStartupBriefing(e.ensureReminderChecker())
		if rules != "" {
			contextParts = append(contextParts, rules)
		}
		if brief != "" {
			contextParts = append(contextParts, "---\n\n"+brief)
		}
		cpVal := -1
		if hasCP {
			cpVal = cpStep
		}
		if sid != "" {
			rec = e.UpdateAgySecretarySession(sid, map[string]any{
				"injected_at":       nowSec,
				"checkpoint_step":   cpVal,
				"last_active_date":  today,
				"ctx_warned_tokens": 0,
			})
		}
		stateUpdates["prompt_injected_sid"] = sid
		stateUpdates["prompt_injected_run"] = runPID
		stateUpdates["briefing_injected_run"] = runPID
		stateUpdates["checkpoint_step"] = cpVal
	} else if needBriefOnly {
		brief := e.secretaryStartupBriefing(e.ensureReminderChecker())
		if brief != "" {
			contextParts = append(contextParts, brief)
		}
		cpVal := prevCP
		if hasCP {
			cpVal = cpStep
		}
		if sid != "" && (rec == nil || floatField(rec, "injected_at") == 0) {
			rec = e.UpdateAgySecretarySession(sid, map[string]any{
				"injected_at":     nowSec,
				"checkpoint_step": cpVal,
			})
		}
		stateUpdates["prompt_injected_sid"] = sid
		stateUpdates["prompt_injected_run"] = runPID
		stateUpdates["briefing_injected_run"] = runPID
		stateUpdates["checkpoint_step"] = cpVal
	}

	turnKey := fmt.Sprintf("%s:%s", asStr(data["initialNumSteps"]), truncateRunes(asStr(data["lastUserInput"]), 120))
	var prevTurnKey *string
	if rawKey, ok := st["last_turn_key"].(string); ok {
		prevTurnKey = &rawKey
	}
	firstInTurn := AgyFirstInTurn(data, asStr(st["status"]) == "busy", prevTurnKey)

	byUser := false
	userState := map[string]any{}
	if firstInTurn {
		byUser, userState = e.AgyUserTurn(data, st)
	}
	updates := map[string]any{
		"session_id": sid,
		"status":     "busy",
		"updated_at": nowSec,
	}
	if firstInTurn {
		updates["last_turn_key"] = turnKey
	}
	for k, v := range userState {
		updates[k] = v
	}
	for k, v := range stateUpdates {
		updates[k] = v
	}
	e.UpdateAgySecretaryState(updates)

	conv := e.ConvOf(data, true)
	if firstInTurn {
		if wn := e.ensureReminderChecker(); wn != "" {
			contextParts = append(contextParts, wn)
		}
		if progress := e.takeProgress(); len(progress) > 0 {
			head := cfg.Tr("[curia 进度] 仅同步进度（不用转告用户、不用回复 worker）：",
				"[curia progress] Status only (don't pass it on to the user or answer workers):")
			contextParts = append(contextParts, strings.Join(append([]string{head}, progress...), "\n"))
		}
		leaked, armed, desktopUser := e.prepareTurnEvents("", conv, true, true, 5)
		userOpened := byUser || desktopUser
		prevUserSeenDate := ""
		if userOpened {
			if b, err := os.ReadFile(filepath.Join(e.Home, "user-seen.date")); err == nil {
				prevUserSeenDate = strings.TrimSpace(string(b))
			}
			if err := atomicWriteFile(filepath.Join(e.Home, UserTurnFile), []byte(e.nowISO()), 0o644); err != nil {
				contextParts = append(contextParts, fmt.Sprintf("[curia watchdog] Could not record user activity: %v", err))
			} else {
				_ = os.Remove(filepath.Join(e.Home, IdleNudgesFile))
				if daily := e.firstSightToday(); daily != "" {
					contextParts = append([]string{daily}, contextParts...)
				}
			}
		} else {
			_ = os.Remove(filepath.Join(e.Home, UserTurnFile))
		}
		if !newCheckpoint {
			if softTip := e.AgyCtxSoftReminder(sid, rec, prevUserSeenDate); softTip != "" {
				contextParts = append(contextParts, softTip)
			}
		}
		claimedAfter := e.TurnClaimedIDs(conv, "")
		umbClaimedAfter := e.TurnClaimedUMBIDs(conv, "")
		marker := e.ReadAgySilent(conv)
		watchHealFromStop := !userOpened && len(leaked) == 0 && len(claimedAfter) == 0 && len(umbClaimedAfter) == 0 && marker != nil && marker.Mode == "watch_heal" && marker.FromStop
		if watchHealFromStop {
			e.MarkAgySilent("watch_heal", conv, false, claimedAfter)
		} else {
			e.ClearAgySilent()
		}
		if !armed {
			if len(leaked) > 0 {
				contextParts = append(contextParts, e.formatEventsForTurn(leaked, ""))
			} else if !watchHealFromStop {
				contextParts = append(contextParts, cfg.Tr(
					"[curia] 未挂 `curia watch`，结束前后台重挂。",
					"[curia] Re-arm `curia watch` in background before ending turn.",
				))
			}
		}
		if overdue := e.overdueAskNote(); overdue != "" {
			contextParts = append(contextParts, overdue)
		}
	} else {
		prevClaimed := make(map[int]bool)
		for _, id := range e.TurnClaimedIDs(conv, "") {
			prevClaimed[id] = true
		}
		prevUMBClaimed := make(map[int64]bool)
		for _, id := range e.TurnClaimedUMBIDs(conv, "") {
			prevUMBClaimed[id] = true
		}
		leaked, _, desktopUser := e.prepareTurnEvents("", conv, false, false, 5)
		if desktopUser {
			_ = atomicWriteFile(filepath.Join(e.Home, UserTurnFile), []byte(e.nowISO()), 0o644)
			_ = os.Remove(filepath.Join(e.Home, IdleNudgesFile))
		}
		claimedAfter := e.TurnClaimedIDs(conv, "")
		umbClaimedAfter := e.TurnClaimedUMBIDs(conv, "")
		grew := false
		for _, id := range claimedAfter {
			if !prevClaimed[id] {
				grew = true
				break
			}
		}
		if !grew {
			for _, id := range umbClaimedAfter {
				if !prevUMBClaimed[id] {
					grew = true
					break
				}
			}
		}
		if len(leaked) > 0 || grew || desktopUser {
			e.ClearAgySilent()
		} else if marker := e.ReadAgySilent(conv); marker != nil && marker.Mode == "watch_heal" && marker.FromStop {
			e.MarkAgySilent("watch_heal", conv, false, claimedAfter)
		}
		e.AgySettleUserStep()
	}

	if len(contextParts) > 0 {
		return jsonReply(AgyInjectSteps(contextParts...))
	}
	return jsonReply(map[string]any{})
}

func (e *Engine) hookAgySecretaryAsk(data map[string]any) Result {
	if !e.agySecretaryGuard() || AgyIsSubagent(data) {
		return jsonReply(map[string]any{"decision": "allow"})
	}
	if why := e.askGateReason("ask_question"); why != "" {
		return jsonReply(map[string]any{"decision": "deny", "reason": why})
	}
	toolCall, _ := data["toolCall"].(map[string]any)
	args, _ := toolCall["args"].(map[string]any)
	qs, _ := args["questions"].([]any)
	if len(qs) == 0 && args != nil && asStr(args["question"]) != "" {
		qs = []any{args}
	}
	order, _ := askedNumbers(qs)
	for _, num := range order {
		sec := e.queueItemSection(num)
		if sec == "todo" || sec == "later" || sec == "ideas" {
			e.queueMoveQuietly(num, "doing", "")
		}
	}
	return jsonReply(map[string]any{"decision": "allow"})
}

func (e *Engine) silentClaimedGrew(conv string, marker *AgySilentMarker) bool {
	if marker == nil {
		return false
	}
	marked := make(map[int]bool, len(marker.ClaimedIDs))
	for _, id := range marker.ClaimedIDs {
		marked[id] = true
	}
	for _, id := range e.TurnClaimedIDs(conv, "") {
		if !marked[id] {
			return true
		}
	}
	markedUMB := make(map[int64]bool, len(marker.UMBClaimedIDs))
	for _, id := range marker.UMBClaimedIDs {
		markedUMB[id] = true
	}
	for _, id := range e.TurnClaimedUMBIDs(conv, "") {
		if !markedUMB[id] {
			return true
		}
	}
	return false
}

func (e *Engine) settleAgySecretarySilentTerminate(conv string) {
	_ = os.Remove(filepath.Join(e.Home, UserTurnFile))
	e.AckEvents("", conv, true, true)
	e.UpdateAgySecretaryState(map[string]any{
		"status":     "idle",
		"updated_at": float64(e.now().UnixNano()) / 1e9,
	})
}

func (e *Engine) hookAgySecretaryPostInvocation(data map[string]any) Result {
	if !e.agySecretaryGuard() || AgyIsSubagent(data) {
		return jsonReply(map[string]any{})
	}
	conv := e.ConvOf(data, true)
	marker := e.ReadAgySilent(conv)
	if marker == nil {
		return jsonReply(map[string]any{})
	}
	mode := marker.Mode
	if mode == "" {
		mode = "explicit"
	}
	if e.silentClaimedGrew(conv, marker) {
		e.ClearAgySilent()
		return jsonReply(map[string]any{})
	}
	if mode == "watch_heal" {
		e.ClearAgySilent()
		if e.waitWatcherArmed(conv) && !e.silentClaimedGrew(conv, marker) {
			e.settleAgySecretarySilentTerminate(conv)
			return jsonReply(map[string]any{"terminationBehavior": "terminate"})
		}
		return jsonReply(map[string]any{})
	}

	e.ClearAgySilent()
	cfg := e.cfg()
	if configBool(cfg, "watch_stop_heal", true) && !e.waitWatcherArmed(conv) {
		if e.silentClaimedGrew(conv, marker) {
			return jsonReply(map[string]any{})
		}
		e.MarkAgySilent("watch_heal", conv, false, e.TurnClaimedIDs(conv, ""))
		return jsonReply(map[string]any{
			"injectSteps": []map[string]any{
				{
					"systemMessage": map[string]any{
						"systemMessage": cfg.Tr(
							fmt.Sprintf("静默结束前请先用后台命令挂起 `%s watch`（不要等它退出），挂起后会自动零输出结束本轮。", e.SelfBin),
							fmt.Sprintf("Before ending silently, arm `%s watch` as a background command (do not wait for it); the turn will terminate silently right after.", e.SelfBin),
						),
					},
				},
			},
			"terminationBehavior": "force_continue",
		})
	}
	if e.silentClaimedGrew(conv, marker) {
		return jsonReply(map[string]any{})
	}
	e.settleAgySecretarySilentTerminate(conv)
	return jsonReply(map[string]any{"terminationBehavior": "terminate"})
}

func (e *Engine) hookAgySecretaryStop(data map[string]any) Result {
	if !e.agySecretaryGuard() || AgyIsSubagent(data) {
		return jsonReply(map[string]any{})
	}
	_ = os.Remove(filepath.Join(e.Home, UserTurnFile))
	reason := asStr(data["terminationReason"])
	conv := e.ConvOf(data, true)
	switch reason {
	case "ERROR":
		e.RequeueDeliveredEvents(AgyRetrySecs, "", conv, false, true)
	case "USER_CANCELED":
		e.RequeueDeliveredEvents(0, "", conv, false, true)
	default:
		e.AckEvents("", conv, true, false)
	}
	e.UpdateAgySecretaryState(map[string]any{
		"status":     "idle",
		"updated_at": float64(e.now().UnixNano()) / 1e9,
	})
	e.AgySettleUserStep()

	nagged := boolField(data, "continuationActive") || intField(data, "executionNum") > 0
	cfg := e.cfg()
	if reason != "ERROR" && reason != "USER_CANCELED" && !nagged &&
		configBool(cfg, "watch_stop_heal", true) && !e.WatcherArmed("", conv) {
		e.MarkAgySilent("watch_heal", conv, true, []int{})
		return jsonReply(map[string]any{
			"decision": "continue",
			"reason": cfg.Tr(
				fmt.Sprintf("结束前请先用后台命令挂起 `%s watch`（不要等它退出）；挂起后会自动零输出结束本轮，不用输出文字或标点。", e.SelfBin),
				fmt.Sprintf("Before ending this turn, arm `%s watch` as a background command (do not wait for it); the turn will terminate silently right after, no extra text needed.", e.SelfBin),
			),
		})
	}
	e.ClearAgySilent()
	return jsonReply(map[string]any{})
}
