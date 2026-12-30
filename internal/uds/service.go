package uds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/statusline"
	"github.com/curia-work/curia/internal/umb"
	"github.com/curia-work/curia/internal/util"
	"golang.org/x/sys/unix"
)

const (
	ReportInlineMax      = config.DefaultReportSlimMaxChars
	ReportInlineMaxLines = config.DefaultReportSlimMaxLines
	StatusShelvedRecent  = 3
	StatusRemindersLimit = 3
)

var (
	reportKeyRe  = regexp.MustCompile(`^(TYPE|DID|RESULT|DECISIONS|NEXT|ASK|ISSUE|NOTIFY|TODO)\s*[:：]\s?(.*)$`)
	typeWordRe   = regexp.MustCompile(`^[A-Za-z_]+`)
	noNewDoneRe  = regexp.MustCompile(`(?i)无新增(?:变更|改动)|无新(?:增)?(?:改动|变更)|无变更|没有(?:新的?)?(?:改动|变更)|no (?:new|further) changes?|nothing new|no changes? (?:made|since)`)
	modelCmdRe   = regexp.MustCompile(`^/model\b`)
	noneFieldRe  = regexp.MustCompile(`(?i)^(none|n/a|na|无|没有|暂无|-|—)$`)
	safeFileRe   = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

	terminalTypes  = map[string]bool{"DONE": true, "FAILED": true, "BLOCKED": true, "NEED_DECISION": true}
	turnEndedTypes = map[string]bool{"DONE": true, "FAILED": true, "BLOCKED": true, "NEED_DECISION": true, "WAITING": true}
	needsUserTypes = map[string]bool{"BLOCKED": true, "NEED_DECISION": true, "WAITING_PERMISSION": true}
)

// Service encapsulates Curia's Phase 1A native hot-path business logic.
// It is shared between the UDS Control Server and offline standalone CLI fallback.
type Service struct {
	Home       string
	Queue      *queue.Store
	Registry   *registry.Store
	Statusline *statusline.Renderer

	umbMu sync.Mutex
	umbSt *umb.Store

	// Optional hook supplied by UDS Server so Report can detect an active in-process watcher.
	HasActiveWatcher func(owner string) bool

	// Optional clock override for deterministic unit tests; defaults to time.Now.
	Now func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// NewService creates a Service for home.
func NewService(home string) *Service {
	if home == "" {
		home = config.DefaultHome()
	}
	return &Service{
		Home:       home,
		Queue:      queue.NewStore(home),
		Registry:   registry.New(home),
		Statusline: statusline.NewRenderer(),
	}
}

// UMB lazily opens <home>/umb.db in SQLite WAL mode.
func (s *Service) UMB() (*umb.Store, error) {
	s.umbMu.Lock()
	defer s.umbMu.Unlock()
	if s.umbSt != nil {
		return s.umbSt, nil
	}
	st, err := umb.Open(s.Home)
	if err != nil {
		return nil, err
	}
	s.umbSt = st
	return st, nil
}

// Close releases open handles (e.g. SQLite UMB store).
func (s *Service) Close() error {
	s.umbMu.Lock()
	defer s.umbMu.Unlock()
	if s.umbSt != nil {
		err := s.umbSt.Close()
		s.umbSt = nil
		return err
	}
	return nil
}

func (s *Service) cfg() *config.Config {
	return config.Load(s.Home)
}

// ---------- Queue & Notice ----------

func (s *Service) QueueList(olderDays *int, includeAll bool) (map[string]any, error) {
	cfg := s.cfg()
	zh := cfg.IsZh()
	snap, err := s.Queue.LoadQueue()
	if err != nil {
		return nil, err
	}
	type rowItem struct {
		sec  string
		item queue.QueueItem
	}
	var allItems []rowItem
	for _, it := range snap.Ideas {
		allItems = append(allItems, rowItem{"ideas", it})
	}
	for _, it := range snap.Later {
		allItems = append(allItems, rowItem{"later", it})
	}
	for _, it := range snap.Todo {
		allItems = append(allItems, rowItem{"todo", it})
	}
	for _, it := range snap.Doing {
		allItems = append(allItems, rowItem{"doing", it})
	}

	folded := map[string]int{"later": 0, "ideas": 0}
	var rows [][]string
	unknown := 0
	for _, ri := range allItems {
		age := s.Queue.ItemAgeDays(ri.item.Num, ri.sec, ri.item.AskedAt)
		if !includeAll && (ri.sec == "later" || ri.sec == "ideas") {
			if olderDays == nil || (age >= 0 && age >= *olderDays) {
				folded[ri.sec]++
			}
			continue
		}
		if olderDays != nil && (age < 0 || age < *olderDays) {
			if age < 0 {
				unknown++
			}
			continue
		}
		numStr := "·"
		if ri.item.Num != nil {
			numStr = fmt.Sprintf("#%d", *ri.item.Num)
		}
		ageStr := "?"
		if age >= 0 {
			ageStr = fmt.Sprintf("%dd", age)
		}
		body := strings.Join(strings.Fields(ri.item.Text), " ")
		if ri.item.Worker != nil && *ri.item.Worker != "" {
			body = fmt.Sprintf("[%s] %s", *ri.item.Worker, body)
		}
		body = truncateRunes(body, 90)
		rows = append(rows, []string{numStr, queue.SectionLabel(ri.sec, zh), ageStr, body})
	}

	var out strings.Builder
	if len(rows) > 0 {
		hdr := []string{"#", "section", "waited", "text"}
		if zh {
			hdr = []string{"编号", "分区", "等了", "内容"}
		}
		out.WriteString(formatTable(append([][]string{hdr}, rows...)))
	} else if folded["later"] > 0 || folded["ideas"] > 0 {
		out.WriteString(cfg.Tr("没有待问 / 待答的条目。\n", "No To ask / Waiting items.\n"))
	} else {
		out.WriteString(cfg.Tr("没有符合的条目。\n", "No such items.\n"))
	}
	if unknown > 0 {
		out.WriteString(cfg.Tr(
			fmt.Sprintf("另有 %d 条不知道放了多久（记日期之前加的）。\n", unknown),
			fmt.Sprintf("And %d of unknown age (added before dates were kept).\n", unknown),
		))
	}
	if folded["later"] > 0 || folded["ideas"] > 0 {
		var parts []string
		if folded["later"] > 0 {
			parts = append(parts, cfg.Tr(fmt.Sprintf("搁置 %d 条", folded["later"]), fmt.Sprintf("%d backlog", folded["later"])))
		}
		if folded["ideas"] > 0 {
			parts = append(parts, cfg.Tr(fmt.Sprintf("记录 %d 条", folded["ideas"]), fmt.Sprintf("%d ideas", folded["ideas"])))
		}
		out.WriteString(cfg.Tr(
			fmt.Sprintf("另有：%s（全部用 `curia queue list --all` 查看）\n", strings.Join(parts, " · ")),
			fmt.Sprintf("Also: %s (run `curia queue list --all` for all)\n", strings.Join(parts, " · ")),
		))
	}
	return map[string]any{
		"queue":  snap,
		"stdout": out.String(),
	}, nil
}

func (s *Service) QueueAdd(text, section, worker, priority string) (map[string]any, error) {
	item, err := s.Queue.AddQueueItem(text, queue.AddQueueOptions{
		Worker:   worker,
		Section:  section,
		Priority: priority,
	})
	if err != nil {
		return nil, err
	}
	stdout := ""
	if item.Num != nil {
		stdout = fmt.Sprintf("#%d\n", *item.Num)
	}
	return map[string]any{
		"item":   item,
		"stdout": stdout,
	}, nil
}

func (s *Service) QueueMove(num int, to, note string) (map[string]any, error) {
	cfg := s.cfg()
	zh := cfg.IsZh()
	item, err := s.Queue.DecideItem(num, note, to, "")
	if err != nil {
		return nil, err
	}
	stdout := fmt.Sprintf("#%d %s → %s\n", num, queue.SectionLabel(item.PreviousSection, zh), queue.SectionLabel(item.Section, zh))
	return map[string]any{
		"item":             item,
		"previous_section": item.PreviousSection,
		"stdout":           stdout,
	}, nil
}

func (s *Service) QueueDoctor(fix bool) (map[string]any, int, error) {
	cfg := s.cfg()
	rep, err := s.Queue.Doctor(fix)
	if err != nil {
		return nil, 1, err
	}
	var out strings.Builder
	if len(rep.Problems) == 0 {
		out.WriteString(cfg.Tr("queue.md 没问题。\n", "queue.md is fine.\n"))
	} else {
		for _, p := range rep.Problems {
			out.WriteString("- " + p + "\n")
		}
		if !fix {
			out.WriteString(cfg.Tr(
				"行号和重复分区：`curia queue doctor --fix` 修（先备份）；其余的要手动看。\n",
				"Line numbers and doubled sections: `curia queue doctor --fix` repairs them (after a backup); the rest needs a look by hand.\n",
			))
		}
	}
	exitCode := 0
	if !rep.OK && !fix {
		exitCode = 1
	}
	return map[string]any{
		"ok":       rep.OK,
		"problems": rep.Problems,
		"stdout":   out.String(),
	}, exitCode, nil
}

func (s *Service) QueueNumber() (map[string]any, error) {
	cfg := s.cfg()
	assigned, err := s.Queue.NumberOpen()
	if err != nil {
		return nil, err
	}
	stdout := strings.Join(assigned, "\n")
	if stdout == "" {
		stdout = cfg.Tr("未定的条目都有编号了", "every open item has a number")
	}
	return map[string]any{
		"assigned": assigned,
		"stdout":   stdout + "\n",
	}, nil
}

func (s *Service) Show(rawNum string) (map[string]any, error) {
	text, err := s.Queue.Show(rawNum)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"stdout": text + "\n",
	}, nil
}

func (s *Service) NoticeList() (map[string]any, error) {
	cfg := s.cfg()
	snap, err := s.Queue.LoadNotices()
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, it := range snap.Open {
		numStr := "·"
		if it.Num != nil {
			numStr = fmt.Sprintf("#%d", *it.Num)
		}
		tag := ""
		if it.Worker != nil && *it.Worker != "" {
			tag = fmt.Sprintf("[%s] ", *it.Worker)
		}
		lines = append(lines, fmt.Sprintf("%s %s%s", numStr, tag, it.Text))
	}
	stdout := strings.Join(lines, "\n")
	if stdout == "" {
		stdout = cfg.Tr("没有要用户去做的事。", "Nothing for the user to do.")
	}
	return map[string]any{
		"notices": snap,
		"stdout":  stdout + "\n",
	}, nil
}

func (s *Service) NoticeAdd(text, from string) (map[string]any, error) {
	item, err := s.Queue.AddNotice(text, from)
	if err != nil {
		return nil, err
	}
	stdout := ""
	if item.Num != nil {
		stdout = fmt.Sprintf("#%d\n", *item.Num)
	}
	return map[string]any{
		"item":   item,
		"stdout": stdout,
	}, nil
}

func (s *Service) NoticeDone(num int) (map[string]any, error) {
	cfg := s.cfg()
	item, err := s.Queue.CompleteNotice(num, "")
	if err != nil {
		return nil, err
	}
	stdout := fmt.Sprintf("#%d → %s\n", num, queue.NoticeSectionLabel("done", cfg.IsZh()))
	return map[string]any{
		"item":   item,
		"stdout": stdout,
	}, nil
}

// ---------- Status ----------

// StatusQueryOptions configures Service.Status.
type StatusQueryOptions struct {
	All          bool
	Shelved      bool
	ShelvedLimit *int
	ActiveOnly   bool
	Compact      bool
	Format       string
}

func (s *Service) Status(opts StatusQueryOptions) (map[string]any, string, int) {
	if opts.ShelvedLimit != nil && *opts.ShelvedLimit < 0 {
		return nil, "status: --shelved-limit must be >= 0", 1
	}
	if opts.ActiveOnly && (opts.All || opts.Shelved || opts.ShelvedLimit != nil) {
		return nil, "status: --active cannot be combined with --all, --shelved, or --shelved-limit", 1
	}

	cfg := s.cfg()
	zh := cfg.IsZh()
	reg, err := s.Registry.Read()
	if err != nil {
		return nil, err.Error(), 1
	}

	var activeNames, shelvedNames []string
	for name, w := range reg.Workers {
		if w.String("status") == "SHELVED" {
			shelvedNames = append(shelvedNames, name)
		} else {
			activeNames = append(activeNames, name)
		}
	}
	sort.Strings(activeNames)
	sort.Slice(shelvedNames, func(i, j int) bool {
		wi := reg.Workers[shelvedNames[i]]
		wj := reg.Workers[shelvedNames[j]]
		ti := firstNonEmpty(wi.String("shelved_at"), wi.String("last_report_at"), wi.String("started_at"))
		tj := firstNonEmpty(wj.String("shelved_at"), wj.String("last_report_at"), wj.String("started_at"))
		if ti != tj {
			return ti > tj
		}
		return shelvedNames[i] > shelvedNames[j]
	})

	var out strings.Builder
	activeSnap := make([]map[string]any, 0, len(activeNames))
	shelvedSnap := make([]map[string]any, 0, len(shelvedNames))

	if len(activeNames) == 0 {
		out.WriteString(cfg.Tr("没有 worker。\n", "No workers.\n"))
	} else {
		var hdr []string
		if opts.Compact {
			hdr = []string{"", "worker", "model", "status", "ago", "latest", "you?"}
			if zh {
				hdr = []string{"", "worker", "模型", "状态", "距今", "最近", "等你？"}
			}
		} else {
			hdr = []string{"", "worker", "model", "status", "ago", "tokens", "$ today", "latest", "you?"}
			if zh {
				hdr = []string{"", "worker", "模型", "状态", "距今", "token", "$今天", "最近", "等你？"}
			}
		}
		rows := [][]string{hdr}
		for _, name := range activeNames {
			w := reg.Workers[name]
			statusStr := s.effectiveWorkerStatus(name, w)
			dispStatus := formatWorkerStatus(statusStr, w.String("mode"), zh)
			age := formatAge(w.String("last_report_at"))
			summary := firstNonEmpty(w.String("last_summary"), w.String("task"), cfg.Tr("（无摘要）", "(no summary)"))
			if statusStr == "NEED_DECISION" || statusStr == "WAITING_PERMISSION" {
				if pa := w.String("pending_ask"); pa != "" {
					summary = pa
				}
			}
			summary = strings.Join(strings.Fields(summary), " ")
			if db := w.String("delegated_by"); db != "" {
				summary = cfg.Tr(fmt.Sprintf("[为 %s] ", db), fmt.Sprintf("[for %s] ", db)) + summary
			}
			model := util.TruncateEllipsis(strings.TrimPrefix(w.String("model"), "claude-"), 24)
			hostTag := ""
			if h := w.String("host"); h != "" {
				ha := w.String("host_alias")
				if ha == "" {
					ha = h
				}
				hostTag = fmt.Sprintf(" [%s]", ha)
			}
			mark := ""
			if name == reg.Focus {
				mark = "*"
			}
			you := ""
			if needsUserTypes[statusStr] {
				you = cfg.Tr("← 是", "← yes")
			}
			if opts.Compact {
				rows = append(rows, []string{mark, name + hostTag, model, dispStatus, age, util.TruncateEllipsis(summary, 48), you})
			} else {
				rows = append(rows, []string{mark, name + hostTag, model, dispStatus, age, "-", "-", truncateRunes(summary, 48), you})
			}
			activeSnap = append(activeSnap, map[string]any{
				"name":   name,
				"status": statusStr,
				"model":  w.String("model"),
				"dir":    w.String("dir"),
				"task":   w.String("task"),
			})
		}
		out.WriteString(formatTable(rows))
	}

	spendLine := s.spendSummaryLine(zh)
	if opts.ActiveOnly {
		if spendLine != "" {
			out.WriteString("\n" + spendLine + "\n")
		}
		return map[string]any{
			"stdout": out.String(),
			"snapshot": map[string]any{
				"workers":     activeSnap,
				"shelved":     []any{},
				"reminders":   []any{},
				"notices":     []any{},
				"spend_today": map[string]any{"summary": spendLine},
			},
		}, "", 0
	}

	for _, name := range shelvedNames {
		w := reg.Workers[name]
		shelvedSnap = append(shelvedSnap, map[string]any{
			"name":       name,
			"dir":        w.String("dir"),
			"shelved_at": w.String("shelved_at"),
			"summary":    firstNonEmpty(w.String("shelf_summary"), w.String("last_summary")),
		})
	}

	if len(shelvedNames) > 0 {
		var shownNames []string
		total := len(shelvedNames)
		if opts.ShelvedLimit != nil && *opts.ShelvedLimit > 0 && !opts.All && !opts.Shelved {
			n := *opts.ShelvedLimit
			if n > total {
				n = total
			}
			shownNames = shelvedNames[:n]
			if total > len(shownNames) {
				out.WriteString(cfg.Tr(
					fmt.Sprintf("\n搁置（共 %d 个，仅列最近 %d 个；其余用 `curia status --shelved` 查，唤醒用 `curia wake`）：\n", total, len(shownNames)),
					fmt.Sprintf("\nShelved (%d total, showing %d most recent; run `curia status --shelved` for the rest, `curia wake` to resume):\n", total, len(shownNames)),
				))
			} else {
				out.WriteString(cfg.Tr("\n搁置（没有进程在跑；curia wake 唤醒）：\n", "\nShelved (no process running; curia wake brings one back):\n"))
			}
		} else if opts.All || opts.Shelved {
			shownNames = shelvedNames
			out.WriteString(cfg.Tr("\n搁置（没有进程在跑；curia wake 唤醒）：\n", "\nShelved (no process running; curia wake brings one back):\n"))
		} else {
			n := StatusShelvedRecent
			if n > total {
				n = total
			}
			recent := shelvedNames[:n]
			if total > len(recent) {
				out.WriteString(cfg.Tr(
					fmt.Sprintf("\n搁置：共 %d 个（最近：%s；完整列表 `curia status --shelved`，唤醒 `curia wake`）\n", total, strings.Join(recent, "、")),
					fmt.Sprintf("\nShelved: %d total (recent: %s; full list `curia status --shelved`, `curia wake` to resume)\n", total, strings.Join(recent, ", ")),
				))
			} else {
				out.WriteString(cfg.Tr(
					fmt.Sprintf("\n搁置：%d 个（%s；详情 `curia status --shelved`，唤醒 `curia wake`）\n", total, strings.Join(recent, "、")),
					fmt.Sprintf("\nShelved: %d (%s; details `curia status --shelved`, `curia wake` to resume)\n", total, strings.Join(recent, ", ")),
				))
			}
		}
		if len(shownNames) > 0 {
			hdr := []string{"name", "dir", "shelved", "tokens", "note / last turn"}
			if zh {
				hdr = []string{"名字", "目录", "搁置于", "token", "备注 / 最后一轮"}
			}
			rows := [][]string{hdr}
			for _, name := range shownNames {
				w := reg.Workers[name]
				shAt := strings.ReplaceAll(truncateRunes(w.String("shelved_at"), 16), "T", " ")
				note := strings.ReplaceAll(firstNonEmpty(w.String("shelf_summary"), w.String("last_summary")), "\n", " ")
				rows = append(rows, []string{name, filepath.Base(w.String("dir")), shAt, "-", truncateRunes(note, 60)})
			}
			out.WriteString(formatTable(rows))
		}
	}

	if spendLine != "" {
		out.WriteString("\n" + spendLine + "\n")
	}

	reminders := s.readOpenReminders()
	if len(reminders) > 0 {
		limit := len(reminders)
		if !opts.All && limit > StatusRemindersLimit {
			limit = StatusRemindersLimit
		}
		out.WriteString(cfg.Tr("\n定时任务：\n", "\nReminders:\n"))
		for _, rem := range reminders[:limit] {
			remText := util.TruncateEllipsis(strings.Join(strings.Fields(asStrAny(rem["text"])), " "), 90)
			out.WriteString(fmt.Sprintf("  %s  %s → %s  %s\n", rem["id"], rem["due"], rem["target"], remText))
		}
	}

	noticesSnap, _ := s.Queue.LoadNotices()
	if len(noticesSnap.Open) > 0 {
		out.WriteString(cfg.Tr("\n待办事项（要用户去做的事；curia notice done 编号）：\n", "\nTo do (for the user; curia notice done N):\n"))
		for _, it := range noticesSnap.Open {
			numStr := "·"
			if it.Num != nil {
				numStr = fmt.Sprintf("#%d", *it.Num)
			}
			tag := ""
			if it.Worker != nil && *it.Worker != "" {
				tag = fmt.Sprintf("[%s] ", *it.Worker)
			}
			noticeText := util.TruncateEllipsis(strings.Join(strings.Fields(it.Text), " "), 100)
			out.WriteString(fmt.Sprintf("  %s %s%s\n", numStr, tag, noticeText))
		}
	}

	snap := map[string]any{
		"workers":     activeSnap,
		"shelved":     shelvedSnap,
		"reminders":   reminders,
		"notices":     noticesSnap.Open,
		"spend_today": map[string]any{"summary": spendLine},
	}
	stdout := out.String()
	if opts.Format == "json" {
		if b, err := json.MarshalIndent(snap, "", "  "); err == nil {
			stdout = string(b) + "\n"
		}
	}
	return map[string]any{
		"stdout":   stdout,
		"snapshot": snap,
	}, "", 0
}

func (s *Service) spendSummaryLine(zh bool) string {
	b, err := os.ReadFile(filepath.Join(s.Home, "agy-quota.json"))
	if err != nil {
		return ""
	}
	var rec map[string]any
	if json.Unmarshal(b, &rec) != nil {
		return ""
	}
	buckets, ok := rec["buckets"].([]any)
	if !ok || len(buckets) == 0 {
		return ""
	}
	var parts []string
	for _, raw := range buckets {
		bm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		id, _ := bm["id"].(string)
		rem, ok := bm["remaining"].(float64)
		if id == "" || !ok {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %.0f%%", id, rem*100.0))
	}
	if len(parts) == 0 {
		return ""
	}
	if zh {
		return "Agy 额度：" + strings.Join(parts, " · ")
	}
	return "Agy quota: " + strings.Join(parts, " · ")
}

func (s *Service) readOpenReminders() []map[string]any {
	b, err := os.ReadFile(filepath.Join(s.Home, "reminders.json"))
	if err != nil {
		return []map[string]any{}
	}
	var items []map[string]any
	if json.Unmarshal(b, &items) != nil {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		if st, _ := it["status"].(string); st == "" || st == "pending" || st == "open" {
			out = append(out, it)
		}
	}
	return out
}

// ---------- Report ----------

// ParseReport parses KEY: value blocks from a worker report body.
func ParseReport(text string) map[string]string {
	fields := map[string]string{}
	curKey := ""
	hasValidType := false
	isValidType := func(v string) bool {
		m := typeWordRe.FindString(strings.TrimSpace(v))
		return m != "" && strings.ToUpper(m) != "UNTYPED"
	}
	for _, line := range queue.SplitLines(text) {
		if m := reportKeyRe.FindStringSubmatch(line); len(m) == 3 {
			key := m[1]
			val := m[2]
			if key == "TYPE" && hasValidType {
				if curKey != "" && curKey != "TYPE" {
					fields[curKey] += "\n" + line
				}
				continue
			}
			curKey = key
			fields[curKey] = val
			if key == "TYPE" && isValidType(val) {
				hasValidType = true
			}
		} else if curKey != "" {
			fields[curKey] += "\n" + line
			if curKey == "TYPE" && !hasValidType && isValidType(fields[curKey]) {
				hasValidType = true
			}
		}
	}
	for k, v := range fields {
		fields[k] = strings.TrimSpace(v)
	}
	return fields
}

// ReportType extracts the leading uppercase TYPE token or UNTYPED.
func ReportType(r map[string]string) string {
	if m := typeWordRe.FindString(strings.TrimSpace(r["TYPE"])); m != "" {
		return strings.ToUpper(m)
	}
	return "UNTYPED"
}

func reportNotifyText(r map[string]string) string {
	val := strings.TrimSpace(r["NOTIFY"])
	switch strings.ToLower(val) {
	case "", "no", "false", "none", "0", "n/a", "无", "否":
		return ""
	}
	return val
}

func (s *Service) appendLog(name, direction, text string) error {
	dir := filepath.Join(s.Home, "reports")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "=== %s %s\n%s\n", time.Now().Format(time.RFC3339), direction, strings.TrimRight(text, " \t\r\n"))
	return err
}

func (s *Service) readLog(name string) [][2]string {
	b, err := os.ReadFile(filepath.Join(s.Home, "reports", name+".log"))
	if err != nil {
		return nil
	}
	type entry struct {
		h string
		b []string
	}
	var entries []entry
	for _, line := range queue.SplitLines(string(b)) {
		if strings.HasPrefix(line, "=== ") {
			entries = append(entries, entry{h: line[4:]})
		} else if len(entries) > 0 {
			entries[len(entries)-1].b = append(entries[len(entries)-1].b, line)
		}
	}
	out := make([][2]string, len(entries))
	for i, e := range entries {
		out[i] = [2]string{e.h, strings.Join(e.b, "\n")}
	}
	return out
}

func (s *Service) noNewDone(name, text, typ string) bool {
	if typ != "DONE" {
		return false
	}
	r := ParseReport(text)
	if !noNewDoneRe.MatchString(r["DID"] + "\n" + r["RESULT"]) {
		return false
	}
	entries := s.readLog(name)
	for i := len(entries) - 1; i >= 0; i-- {
		h, body := entries[i][0], entries[i][1]
		dir := ""
		if idx := strings.IndexByte(h, ' '); idx >= 0 {
			dir = strings.TrimSpace(h[idx+1:])
		}
		if dir == "task" {
			return false
		}
		if strings.HasSuffix(dir, "worker→secretary") && terminalTypes[ReportType(ParseReport(body))] {
			return true
		}
	}
	return false
}

func sanitizeReportFilename(name string) string {
	s := strings.Trim(safeFileRe.ReplaceAllString(strings.TrimSpace(name), "-"), ".-")
	if s == "" {
		return "worker"
	}
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

func compactHeadTailLines(raw string, maxLines, maxLineRunes int, zh bool) string {
	var clean []string
	for _, l := range queue.SplitLines(util.StripANSI(raw)) {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		if maxLineRunes > 0 {
			t = util.TruncateEllipsis(t, maxLineRunes)
		}
		clean = append(clean, t)
	}
	if len(clean) == 0 {
		return ""
	}
	if maxLines <= 0 || len(clean) <= maxLines {
		return strings.Join(clean, "\n")
	}
	if maxLines <= 2 {
		return strings.Join(clean[:maxLines], "\n")
	}
	headCount := (maxLines + 1) / 2
	tailCount := maxLines - headCount - 1
	if tailCount < 1 {
		tailCount = 1
		headCount = maxLines - 2
	}
	omitted := len(clean) - headCount - tailCount
	var marker string
	if zh {
		marker = fmt.Sprintf("…（省略 %d 行）", omitted)
	} else {
		marker = fmt.Sprintf("... (%d lines omitted)", omitted)
	}
	out := make([]string, 0, maxLines)
	out = append(out, clean[:headCount]...)
	out = append(out, marker)
	out = append(out, clean[len(clean)-tailCount:]...)
	return strings.Join(out, "\n")
}

func formatCardField(key, val string) string {
	if strings.Contains(val, "\n") {
		return key + ":\n" + val
	}
	return key + ": " + val
}

func (s *Service) reportDigest(name, text, typ string, r map[string]string, zh bool) (string, string) {
	cfg := s.cfg()
	maxChars := cfg.EffectiveReportSlimMaxChars()
	maxLines := cfg.EffectiveReportSlimMaxLines()

	runeCount := len([]rune(text))
	lineCount := len(queue.SplitLines(text))
	exceedsChars := maxChars > 0 && runeCount > maxChars
	exceedsLines := maxLines > 0 && lineCount > maxLines
	if !exceedsChars && !exceedsLines {
		return text, ""
	}

	dir := filepath.Join(s.Home, "reports")
	now := s.now()
	prefix := fmt.Sprintf("%s-report-%s-%06d", sanitizeReportFilename(name), now.Format("20060102-150405"), now.Nanosecond()/1000)
	p, err := util.AtomicWriteUniqueFile(dir, func(randHex string) string {
		return fmt.Sprintf("%s-%s.md", prefix, randHex)
	}, []byte(text+"\n"), 0o600, 0o700)
	if err != nil {
		// Fail-open to inline text if disk write fails so no information is ever lost.
		return text, ""
	}

	didRaw := strings.Join(strings.Fields(r["DID"]), " ")
	if didRaw == "" {
		for _, l := range queue.SplitLines(text) {
			if t := strings.TrimSpace(l); t != "" {
				didRaw = t
				break
			}
		}
	}
	lines := []string{
		"TYPE: " + typ,
		"DID: " + util.TruncateEllipsis(didRaw, 220),
	}

	// RESULT: preserve head + tail key points (<= 6 lines).
	// Special protection: if NEED_DECISION omitted ASK and placed options in RESULT, keep RESULT intact.
	if res := strings.TrimSpace(r["RESULT"]); res != "" {
		if typ == "NEED_DECISION" && strings.TrimSpace(r["ASK"]) == "" {
			lines = append(lines, formatCardField("RESULT", res))
		} else if compact := compactHeadTailLines(res, 6, 220, zh); compact != "" {
			lines = append(lines, formatCardField("RESULT", compact))
		}
	}

	// DECISIONS: include when present and non-trivial.
	if dec := strings.TrimSpace(r["DECISIONS"]); dec != "" && !noneFieldRe.MatchString(dec) {
		if compact := compactHeadTailLines(dec, 4, 200, zh); compact != "" {
			lines = append(lines, formatCardField("DECISIONS", compact))
		}
	}

	// Special protection: NEED_DECISION ASK question & options block must NEVER be truncated.
	if typ == "NEED_DECISION" && strings.TrimSpace(r["ASK"]) != "" {
		lines = append(lines, formatCardField("ASK", strings.TrimSpace(r["ASK"])))
	}

	if (typ == "BLOCKED" || typ == "FAILED") && strings.TrimSpace(r["ISSUE"]) != "" {
		if compact := compactHeadTailLines(r["ISSUE"], 5, 220, zh); compact != "" {
			lines = append(lines, formatCardField("ISSUE", compact))
		}
	}
	if n := reportNotifyText(r); n != "" {
		if compact := compactHeadTailLines(n, 3, 200, zh); compact != "" {
			lines = append(lines, formatCardField("NOTIFY", compact))
		}
	}
	if td := strings.TrimSpace(r["TODO"]); td != "" && !noneFieldRe.MatchString(td) {
		if compact := compactHeadTailLines(td, 4, 200, zh); compact != "" {
			lines = append(lines, formatCardField("TODO", compact))
		}
	}

	if zh {
		lines = append(lines, fmt.Sprintf("完整原文: %s（%d 字, %d 行；按需 read_file）", p, runeCount, lineCount))
	} else {
		lines = append(lines, fmt.Sprintf("Full report: %s (%d chars, %d lines; read_file if details needed)", p, runeCount, lineCount))
	}
	return strings.Join(lines, "\n"), p
}

var (
	secretaryPIDMatcherMu sync.RWMutex
	secretaryPIDMatcher   = util.PIDMatchesProcess
)

// SetSecretaryPIDMatcherForTest overrides the process-identity matcher used by
// CheckSecretaryHomeAlive and returns a restore function. Intended for unit tests.
func SetSecretaryPIDMatcherForTest(fn func(pid int, expectedTokens ...string) bool) func() {
	secretaryPIDMatcherMu.Lock()
	prev := secretaryPIDMatcher
	if fn != nil {
		secretaryPIDMatcher = fn
	} else {
		secretaryPIDMatcher = util.PIDMatchesProcess
	}
	secretaryPIDMatcherMu.Unlock()
	return func() {
		secretaryPIDMatcherMu.Lock()
		secretaryPIDMatcher = prev
		secretaryPIDMatcherMu.Unlock()
	}
}

func pidMatchesSecretary(pid int, expectedTokens ...string) bool {
	secretaryPIDMatcherMu.RLock()
	fn := secretaryPIDMatcher
	secretaryPIDMatcherMu.RUnlock()
	return fn(pid, expectedTokens...)
}

func flockHeld(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	return false
}

// CheckSecretaryHomeAlive performs filesystem & process-level liveness detection for
// the secretary under home: active events-watch.lock / watch.lock flock, live PIDs in
// agy-secretary-state.json / secretary-agy.json, or live PIDs in watch.pid / run.pid.
// On Linux, /proc/<pid>/cmdline is verified to prevent false positives from PID reuse.
// Empty or stale state files without a live matching PID are never treated as alive.
func CheckSecretaryHomeAlive(home string) bool {
	if statusline.WatchLockHeld(home, "", "") {
		return true
	}
	if flockHeld(filepath.Join(home, "watch.lock")) {
		return true
	}
	// Check agy secretary runtime metadata (agy-secretary-state.json & secretary-agy.json).
	for _, fname := range []string{"agy-secretary-state.json", "secretary-agy.json"} {
		if b, err := os.ReadFile(filepath.Join(home, fname)); err == nil {
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				if f, ok := m["pid"].(float64); ok && int(f) > 0 && pidMatchesSecretary(int(f), "agy", "curia") {
					return true
				}
				if f, ok := m["run_pid"].(float64); ok && int(f) > 0 && pidMatchesSecretary(int(f), "curia") {
					return true
				}
			}
		}
	}
	// Check Claude Code watcher PID (watch.pid) and secretary run PID (run.pid).
	if b, err := os.ReadFile(filepath.Join(home, "watch.pid")); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 && pidMatchesSecretary(pid, "secretary-watch", "curia") {
			return true
		}
	}
	if b, err := os.ReadFile(filepath.Join(home, "run.pid")); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 && pidMatchesSecretary(pid, "curia") {
			return true
		}
	}
	return false
}

func (s *Service) secretaryAlive() bool {
	if s.HasActiveWatcher != nil && s.HasActiveWatcher("secretary") {
		return true
	}
	return CheckSecretaryHomeAlive(s.Home)
}

func isClaudeWorker(w registry.Worker) bool {
	a := strings.ToLower(w.String("agent"))
	return a == "" || a == "claude"
}

func isClaudeModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return true
	}
	return strings.HasPrefix(m, "claude") || strings.Contains(m, "opus") || strings.Contains(m, "sonnet") || strings.Contains(m, "haiku") || strings.Contains(m, "mythos") || strings.Contains(m, "fable")
}

func (s *Service) raiseAlert(text, source, subtype string) {
	cfg := s.cfg()
	zh := cfg.IsZh()
	if cfg.SecretaryAgent == "agy" {
		if st, err := s.UMB(); err == nil {
			_, _, _ = st.Publish(text, umb.PublishOptions{
				Source:          source,
				Target:          "secretary",
				Kind:            umb.AlertKind(text),
				Subtype:         subtype,
				Ring:            true,
				WriteLegacyFile: true,
				Zh:              zh,
			})
		}
		return
	}
	s.writeAlertFile(text)
}

// ReportSubmit handles `curia report <name>` and UDS `report.submit`/`report.post`.
func (s *Service) ReportSubmit(rawName, body, convID string) (map[string]any, string, string, int) {
	name := s.Registry.Resolve(rawName)
	w, err := s.Registry.Lookup(name, true)
	if err != nil {
		return nil, ErrInternalError, err.Error(), 1
	}
	if w == nil {
		return nil, ErrNotFound, fmt.Sprintf("no worker %s", name), 1
	}
	text := strings.TrimSpace(body)
	if text == "" {
		return nil, ErrInvalidRequest, "empty report: pass it on stdin", 1
	}

	cfg := s.cfg()
	r := ParseReport(text)
	typ := ReportType(r)

	// Guardrail: Claude Code secretary expects Claude Code workers to send terminal reports via SendMessage.
	if cfg.SecretaryAgent == "claude" && isClaudeWorker(w) && w.String("delegated_by") == "" && isClaudeModel(w.String("model")) && typ != "PROGRESS" && typ != "WAITING" {
		msg := fmt.Sprintf("NOT REPORTED: `report` takes only a PROGRESS or WAITING from a Claude Code worker. Send a %s with SendMessage(to: %q).", typ, cfg.SecretaryName)
		return nil, ErrInvalidRequest, msg, 1
	}

	session := w.String("session")
	if convID != "" && session != "" && convID != session {
		_ = s.appendLog(name, "subagent-report-refused", text)
		msg := fmt.Sprintf("NOT REPORTED: you are a subagent of %s (conversation %s, the worker's is %s), and only the worker itself reports. Don't report; put your findings in your final answer to the agent that started you.", name, convID, session)
		return nil, ErrUnauthorized, msg, 1
	}

	zh := cfg.IsZh()
	repeatDone := s.noNewDone(name, text, typ)

	// Record report.
	_ = s.appendLog(name, "worker→secretary", text)
	nowISO := time.Now().Format(time.RFC3339)
	firstLine := firstNonEmpty(strings.Split(r["DID"], "\n")[0], strings.Split(text, "\n")[0])
	summary := truncateRunes(firstLine, 200)

	_ = s.Registry.Update(func(reg *registry.Registry) error {
		staged := s.Registry.ReadSpawning(name)
		inRegistry := staged == nil
		targetW := staged
		if inRegistry {
			targetW = reg.Workers[name]
		}
		if targetW != nil {
			targetW["status"] = typ
			targetW["last_report_at"] = nowISO
			targetW["last_summary"] = summary
			if typ == "NEED_DECISION" {
				targetW["pending_ask"] = r["ASK"]
			} else {
				targetW["pending_ask"] = nil
			}
			delete(targetW, "permission_source")
			delete(targetW, "status_before")
			if !inRegistry {
				_ = s.Registry.WriteSpawningLocked(name, targetW)
			}
		}
		if terminalTypes[typ] && inRegistry {
			reg.Focus = name
		}
		return nil
	})

	wDir := filepath.Join(s.Home, "workers", name)
	_ = os.MkdirAll(wDir, 0o755)
	_ = os.Remove(filepath.Join(wDir, "waiting-permission"))
	_ = os.Remove(filepath.Join(wDir, "starting"))
	if turnEndedTypes[typ] {
		_ = os.WriteFile(filepath.Join(wDir, "reported"), []byte(typ), 0o644)
		_ = os.WriteFile(filepath.Join(wDir, "after-report"), []byte("reported"), 0o644)
		_ = os.Remove(filepath.Join(wDir, hooks.StopNagCountFile))
	} else {
		_ = os.Remove(filepath.Join(wDir, "after-report"))
	}
	if typ == "DONE" {
		_ = os.WriteFile(filepath.Join(s.Home, "stale-due"), nil, 0o644)
	}

	notifyMsg := reportNotifyText(r)
	secAlive := s.secretaryAlive()
	boss := w.String("delegated_by")
	if (typ == "PROGRESS" || typ == "WAITING") && boss == "" && !(notifyMsg != "" && secAlive) {
		if f, err := os.OpenFile(filepath.Join(s.Home, "progress-inbox.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			line, _ := json.Marshal(map[string]any{"at": nowISO, "name": name, "text": text})
			_, _ = f.Write(append(line, '\n'))
			_ = f.Close()
		}
	}

	var stdout, digestPath string
	notified := false
	switch {
	case boss != "":
		if (typ == "FAILED" || typ == "BLOCKED") && secAlive {
			why := truncateRunes(firstNonEmpty(strings.Split(r["ISSUE"], "\n")[0], strings.Split(r["DID"], "\n")[0], strings.Split(text, "\n")[0]), 120)
			receiptLine := cfg.Tr(
				fmt.Sprintf("[委托回执] %s（为 %s）%s：%s", name, boss, typ, why),
				fmt.Sprintf("[delegation receipt] %s (for %s) %s: %s", name, boss, typ, why),
			)
			s.raiseAlert(receiptLine, "worker:"+name, "delegation_receipt")
		}
		if typ == "DONE" {
			_ = os.WriteFile(filepath.Join(wDir, "finish"), []byte(nowISO), 0o644)
		}
		if terminalTypes[typ] {
			stdout = fmt.Sprintf("reported to %s\n", boss)
			notified = true
		} else {
			stdout = fmt.Sprintf("recorded: %s (not final for %s)\n", typ, boss)
		}
	case typ == "PROGRESS" && notifyMsg == "":
		stdout = "recorded: the secretary sees this PROGRESS on its next turn, without the user being shown it\n"
	case typ == "WAITING" && notifyMsg == "":
		stdout = "recorded: status set to WAITING; the secretary sees it in status/dashboard and on its next turn\n"
	case repeatDone:
		_ = s.appendLog(name, "duplicate", cfg.Tr("上一条最终汇报之后的「无新增」DONE，不叫醒秘书", "a 'no new changes' DONE after an earlier final report; secretary not woken"))
		stdout = fmt.Sprintf("recorded; a 'no new changes' DONE after an earlier final report, so the secretary is not woken (full text in `curia log %s`).\n", name)
	case secAlive:
		digest, dp := s.reportDigest(name, text, typ, r, zh)
		digestPath = dp
		agentLabel := agentDisplayLabel(w.String("agent"))
		alertText := cfg.Tr(
			fmt.Sprintf("（通知）%s worker 的汇报「%s」：\n%s", agentLabel, name, digest),
			fmt.Sprintf("(a notice) %s worker report %q:\n%s", agentLabel, name, digest),
		)
		s.raiseAlert(alertText, "worker:"+name, strings.ToLower(typ))
		notified = true
		stdout = fmt.Sprintf("reported to %s\n", cfg.SecretaryName)
	default:
		stdout = "recorded; the secretary is not running and will see it in `curia log`\n"
	}

	res := map[string]any{
		"worker":   name,
		"type":     typ,
		"notified": notified,
		"stdout":   stdout,
	}
	if digestPath != "" {
		res["digest_path"] = digestPath
	}
	return res, "", "", 0
}

func (s *Service) writeAlertFile(text string) {
	dir := filepath.Join(s.Home, "alerts")
	_ = os.MkdirAll(dir, 0o755)
	name := fmt.Sprintf("%d.txt", time.Now().UnixNano())
	tmp := filepath.Join(dir, "."+name+".tmp")
	if os.WriteFile(tmp, []byte(text+"\n"), 0o644) == nil {
		_ = os.Rename(tmp, filepath.Join(dir, name))
	}
}

// ---------- Send ----------

func (s *Service) agyWorkerAllowsQueuedEvents(name string) bool {
	b, err := os.ReadFile(filepath.Join(s.Home, "workers", name, "prompt.md"))
	if err != nil {
		// No prompt.md (e.g. unit test / contract fixture): allow UMB queued events per uds-control-rpc-v1.
		return true
	}
	return strings.Contains(string(b), "curia watch")
}

func tmuxBracketedPaste(sock, pane, text string) error {
	bufName := fmt.Sprintf("curia-send-%d-%d", os.Getpid(), time.Now().UnixNano())
	prefix := []string{}
	if sock != "" {
		prefix = append(prefix, "-L", sock)
	}

	loadArgs := append(append([]string(nil), prefix...), "load-buffer", "-b", bufName, "-")
	loadCmd := exec.Command("tmux", loadArgs...)
	loadCmd.Stdin = strings.NewReader(text)
	if out, err := loadCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tmux load-buffer failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	pasteArgs := append(append([]string(nil), prefix...), "paste-buffer", "-p", "-d", "-b", bufName, "-t", pane)
	if out, err := exec.Command("tmux", pasteArgs...).CombinedOutput(); err != nil {
		// Best-effort cleanup of the buffer on paste failure.
		delArgs := append(append([]string(nil), prefix...), "delete-buffer", "-b", bufName)
		_ = exec.Command("tmux", delArgs...).Run()
		return fmt.Errorf("tmux paste-buffer failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	time.Sleep(500 * time.Millisecond)
	enterArgs := append(append([]string(nil), prefix...), "send-keys", "-t", pane, "Enter")
	if out, err := exec.Command("tmux", enterArgs...).CombinedOutput(); err != nil {
		return fmt.Errorf("tmux send-keys Enter failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// SendMessage handles `curia send <name>` and UDS `send.message`/`send.post`.
func (s *Service) SendMessage(rawName, text string, force bool) (map[string]any, string, string, int) {
	name := s.Registry.Resolve(rawName)
	w, err := s.Registry.Lookup(name, false)
	if err != nil {
		return nil, ErrInternalError, err.Error(), 1
	}
	if w == nil {
		return nil, ErrNotFound, fmt.Sprintf("no worker %s", name), 1
	}
	cfg := s.cfg()
	if isClaudeWorker(w) && cfg.SecretaryAgent == "claude" {
		return nil, ErrInvalidRequest, fmt.Sprintf("%s is a Claude Code worker: use SendMessage(to: %q)", name, name), 1
	}
	if w.String("status") == "SHELVED" {
		return nil, ErrPreconditionFailed, fmt.Sprintf("%s has no running agent (status SHELVED); `curia wake %s` it first", name, name), 1
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, ErrInvalidRequest, "empty message: pass it on stdin", 1
	}
	if modelCmdRe.MatchString(trimmed) {
		return nil, ErrInvalidRequest, fmt.Sprintf("NOT SENT: a pasted /model doesn't switch a %s worker's model. Run `curia model %s <model>`: it restarts the agent on the new model, conversation kept.", agentDisplayLabel(w.String("agent")), name), 1
	}

	zh := cfg.IsZh()
	head := cfg.Tr("[curia] 秘书转来的消息（不是用户在你窗口里打的字）：", "[curia] A message passed on by the secretary (not the user typing in your window):")
	fullText := head + "\n" + trimmed

	via := "queued"
	agent := strings.ToLower(w.String("agent"))
	if agent == "agy" && cfg.AgyWorkerEventsEnabled() && !force && s.agyWorkerAllowsQueuedEvents(name) {
		st, err := s.UMB()
		if err != nil {
			return nil, ErrInternalError, err.Error(), 1
		}
		if _, _, err := st.Publish(fullText, umb.PublishOptions{
			Source:          "secretary",
			Target:          "worker:" + name,
			Kind:            umb.MessageKind,
			Ring:            true,
			WriteLegacyFile: true,
			Zh:              zh,
		}); err != nil {
			return nil, ErrInternalError, err.Error(), 1
		}
		via = "queued"
	} else {
		// Local tmux bracketed paste matching core/host.py TmuxSessionHost.send_input.
		pane := firstNonEmpty(w.String("pane_id"), w.String("window"))
		if pane == "" {
			return nil, ErrPreconditionFailed, fmt.Sprintf("%s has no tmux pane target", name), 1
		}
		if err := tmuxBracketedPaste(w.String("tmux_socket"), pane, fullText); err != nil {
			return nil, ErrInternalError, err.Error(), 1
		}
		via = "pasted"
	}

	_ = s.appendLog(name, "secretary→worker", trimmed)
	_ = os.Remove(filepath.Join(s.Home, "workers", name, hooks.StopNagCountFile))
	_ = s.Registry.Update(func(reg *registry.Registry) error {
		reg.Focus = name
		if rw := reg.Workers[name]; rw != nil {
			rw["last_sent_at"] = time.Now().Format(time.RFC3339)
			if rw.String("status") == "NEED_DECISION" || rw.String("status") == "WAITING_PERMISSION" {
				rw["status"] = "PROGRESS"
				rw["pending_ask"] = nil
			}
		}
		return nil
	})

	stdout := fmt.Sprintf("sent to %s\n", name)
	if via == "queued" {
		stdout = fmt.Sprintf("sent to %s (queued for its own `curia watch`)\n", name)
	}
	return map[string]any{
		"worker": name,
		"via":    via,
		"stdout": stdout,
	}, "", "", 0
}

// newHookEngine creates a per-call pure-Go hooks.Engine wired to this Service's
// Registry, Queue, in-process watcher liveness, and in-process UMB Pub/Sub alert bus.
func (s *Service) newHookEngine(workerName string) *hooks.Engine {
	eng := hooks.NewEngine(s.Home)
	eng.Registry = s.Registry
	eng.Queue = s.Queue
	eng.SecretaryAliveFn = s.secretaryAlive
	eng.WatcherArmedFn = func(who, conv string) bool {
		owner := "secretary"
		if who != "" {
			owner = "worker:" + s.Registry.Resolve(who)
		}
		if s.HasActiveWatcher != nil && s.HasActiveWatcher(owner) {
			return true
		}
		return statusline.WatchLockHeld(s.Home, who, conv)
	}
	eng.RaiseAlertFn = func(text, key string) {
		cfg := s.cfg()
		if strings.EqualFold(cfg.SecretaryAgent, "agy") {
			if st, err := s.UMB(); err == nil {
				_, _, _ = st.Publish(text, umb.PublishOptions{
					Source:          "hook",
					Target:          "secretary",
					Kind:            umb.AlertKind(text),
					Key:             key,
					Ring:            true,
					WriteLegacyFile: true,
					Zh:              cfg.IsZh(),
				})
				return
			}
		}
		eng.RaiseAlertFile(text, key)
	}
	eng.EnvLookupFn = func(key string) (string, bool) {
		// Strip daemon-local hook/session variables so remote or UDS hook.invoke calls
		// can never inherit the daemon's own environment state.
		switch key {
		case "ANTIGRAVITY_CONVERSATION_ID", "ANTIGRAVITY_ROOT_CONVERSATION_ID", "CURIA_TOKEN", "CURIA_DELAY":
			return "", false
		case "CURIA_WORKER":
			switch strings.ToLower(strings.TrimSpace(workerName)) {
			case "", "agy", "codex", "cursor":
				return os.LookupEnv(key)
			default:
				return workerName, true
			}
		}
		return os.LookupEnv(key)
	}
	return eng
}

// HasActiveBudget reports whether either a global budget (budget.json) or a per-worker budget
// (workers/<name>/budget_usd or budget_usd in registry/spawning) is configured.
func (s *Service) HasActiveBudget(rawName string) bool {
	return s.newHookEngine(rawName).HasActiveBudget(rawName)
}

func (s *Service) effectiveWorkerStatus(name string, w registry.Worker) string {
	statusStr := w.String("status")
	if statusStr == "" {
		statusStr = "STARTING"
	}
	if statusStr == "STARTING" {
		if fi, err := os.Stat(filepath.Join(s.Home, "workers", name, "busy")); err == nil && !fi.IsDir() {
			return "PROGRESS"
		}
	}
	return statusStr
}

func isAgyWorker(w registry.Worker) bool {
	if w == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(w.String("agent")), "agy")
}

func (s *Service) maybePromoteWorkerOnWatch(owner, convID string) {
	if convID == "" || !strings.HasPrefix(owner, "worker:") {
		return
	}
	wName := s.Registry.Resolve(strings.TrimPrefix(owner, "worker:"))
	if w, err := s.Registry.Lookup(wName, true); err == nil && w != nil && w.String("status") == "STARTING" && isAgyWorker(w) {
		recSID := w.String("session")
		if recSID == "" || convID == recSID {
			s.MarkWorkerStarted(wName, convID)
		}
	}
}

// MarkWorkerStarted transitions a worker from STARTING -> PROGRESS once real execution starts
// (active prompt/PreInvocation hook, first non-report tool call, or worker watch subscription).
// Never mutates terminal (DONE/FAILED/BLOCKED/NEED_DECISION), WAITING, WAITING_PERMISSION,
// API_ERROR, or SHELVED states.
func (s *Service) MarkWorkerStarted(wName, sessionID string) {
	s.newHookEngine(wName).MarkWorkerStarted(wName, sessionID)
}

// HookInvoke delegates all active Curia hooks cleanly to the pure-Go hooks.Engine.
// Returns handled=false only for unknown hook event names.
func (s *Service) HookInvoke(event, name string, stdinJSON map[string]any) (result map[string]any, handled bool, exitCode int) {
	eng := s.newHookEngine(name)
	res := eng.Invoke(event, name, func() []byte {
		if len(stdinJSON) == 0 {
			return nil
		}
		b, err := json.Marshal(stdinJSON)
		if err != nil {
			return nil
		}
		return b
	})
	if !res.Known {
		return nil, false, res.ExitCode
	}
	return map[string]any{
		"stdout": res.Stdout,
		"stderr": res.Stderr,
	}, true, res.ExitCode
}

// ---------- Helpers ----------

func agentDisplayLabel(agent string) string {
	switch strings.ToLower(agent) {
	case "agy":
		return "Antigravity"
	case "cursor":
		return "Cursor"
	case "codex":
		return "Codex"
	case "", "claude":
		return "Claude Code"
	default:
		return agent
	}
}

func formatWorkerStatus(status, mode string, zh bool) string {
	switch status {
	case "WAITING_PERMISSION":
		if zh {
			return "等你批权限"
		}
		return "needs permission"
	case "API_ERROR":
		if zh {
			return "API 出错"
		}
		return "API error"
	case "WAITING":
		if zh {
			return "等待中"
		}
		return "waiting"
	}
	if mode == "discuss" && status != "DONE" && status != "FAILED" {
		if zh {
			return "讨论中"
		}
		return "discussing"
	}
	return status
}

func formatAge(iso string) string {
	if iso == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return ""
	}
	secs := time.Since(t).Seconds()
	if secs < 0 {
		secs = 0
	}
	if secs < 3600 {
		return fmt.Sprintf("%dm", int(secs/60))
	}
	return fmt.Sprintf("%.1fh", secs/3600)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func asStrAny(v any) string { return util.StrVal(v) }

func truncateRunes(s string, max int) string { return util.TruncateRunes(s, max) }

func dispWidth(s string) int { return util.DispWidth(s) }

func padDisplay(s string, width int) string {
	d := width - dispWidth(s)
	if d <= 0 {
		return s
	}
	return s + strings.Repeat(" ", d)
}

func formatTable(rows [][]string) string {
	if len(rows) == 0 {
		return ""
	}
	cols := len(rows[0])
	widths := make([]int, cols)
	for _, row := range rows {
		for c := 0; c < len(row) && c < cols; c++ {
			if w := dispWidth(row[c]); w > widths[c] {
				widths[c] = w
			}
		}
	}
	var b strings.Builder
	for _, row := range rows {
		var line strings.Builder
		for c := 0; c < cols; c++ {
			val := ""
			if c < len(row) {
				val = row[c]
			}
			if c == cols-1 {
				line.WriteString(val)
			} else {
				line.WriteString(padDisplay(val, widths[c]))
				line.WriteString("  ")
			}
		}
		b.WriteString(strings.TrimRight(line.String(), " "))
		b.WriteByte('\n')
	}
	return b.String()
}

// errCodeFor maps typed queue errors to UDS protocol error codes.
func errCodeFor(err error) string {
	var ke *queue.KeyError
	var ve *queue.ValueError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ErrTimeout
	case errors.As(err, &ke):
		return ErrNotFound
	case errors.As(err, &ve):
		return ErrInvalidRequest
	default:
		return ErrInternalError
	}
}
