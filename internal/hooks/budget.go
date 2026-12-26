package hooks

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/usage"
)

// BudgetWindow models HOME/budget.json, preserving all fields used by curia budget & worker-budget.
type BudgetWindow struct {
	Start     string   `json:"start"`
	Until     string   `json:"until"`
	USD       *float64 `json:"usd,omitempty"`
	Frozen    bool     `json:"frozen"`
	FrozenWhy string   `json:"frozen_why,omitempty"`
	FrozenAt  string   `json:"frozen_at,omitempty"`
	SetAt     string   `json:"set_at,omitempty"`
	Stopped   []string `json:"stopped,omitempty"`
}

// WithBudgetLock executes fn while holding an exclusive flock on HOME/budget.lock.
func (e *Engine) WithBudgetLock(fn func() error) error {
	lf, err := acquireFileLock(filepath.Join(e.Home, "budget.lock"))
	if err != nil {
		return err
	}
	defer releaseFileLock(lf)
	return fn()
}

// ReadBudgetUnlocked reads HOME/budget.json without acquiring budget.lock.
func (e *Engine) ReadBudgetUnlocked() *BudgetWindow {
	b, err := os.ReadFile(filepath.Join(e.Home, "budget.json"))
	if err != nil {
		return nil
	}
	var bw BudgetWindow
	if json.Unmarshal(b, &bw) != nil {
		return nil
	}
	return &bw
}

// WriteBudgetUnlocked atomically writes or deletes HOME/budget.json (caller holds budget.lock).
func (e *Engine) WriteBudgetUnlocked(b *BudgetWindow) error {
	p := filepath.Join(e.Home, "budget.json")
	if b == nil {
		err := os.Remove(p)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(p, append(raw, '\n'), 0o644)
}

// ReadBudget reads HOME/budget.json, returning nil if absent or invalid.
// Because writes use atomic rename, lock-free reads always see a consistent snapshot.
func (e *Engine) ReadBudget() *BudgetWindow {
	return e.ReadBudgetUnlocked()
}

// WriteBudget acquires budget.lock and atomically writes (or removes when b == nil) HOME/budget.json.
func (e *Engine) WriteBudget(b *BudgetWindow) error {
	return e.WithBudgetLock(func() error {
		return e.WriteBudgetUnlocked(b)
	})
}

// UpdateBudget performs an atomic flock-synchronized read-modify-write of HOME/budget.json.
// If fn returns write=true, next is written (or removed when next == nil) before unlocking.
func (e *Engine) UpdateBudget(fn func(cur *BudgetWindow) (next *BudgetWindow, write bool, err error)) error {
	return e.WithBudgetLock(func() error {
		cur := e.ReadBudgetUnlocked()
		next, write, err := fn(cur)
		if err != nil {
			return err
		}
		if !write {
			return nil
		}
		return e.WriteBudgetUnlocked(next)
	})
}

// HasActiveBudget reports whether global budget.json OR per-worker budget is configured.
func (e *Engine) HasActiveBudget(rawName string) bool {
	if fileExists(filepath.Join(e.Home, "budget.json")) {
		return true
	}
	if rawName == "" {
		return false
	}
	name := e.Registry.Resolve(rawName)
	if _, ok := usage.LoadWorkerBudgetUSD(e.Home, name); ok {
		return true
	}
	if w, err := e.Registry.Lookup(name, true); err == nil && w != nil {
		if floatField(w, "budget_usd") > 0 {
			return true
		}
	}
	return false
}

// WindowSpentUSD calculates total priced spend across all curia-managed sessions since b.Start,
// directly reusing internal/usage.
func (e *Engine) WindowSpentUSD(b *BudgetWindow) float64 {
	if b == nil {
		return 0
	}
	if e.WindowSpentFn != nil {
		return e.WindowSpentFn(b)
	}
	start, err := parseISOAware(b.Start)
	if err != nil {
		return 0
	}
	cfg := e.cfg()
	custom := usage.CustomPricesFromRaw(cfg.Raw)
	sessions := usage.ManagedOwnerSessions(e.Home, cfg.SecretaryName, cfg.SecretaryAgent)
	byOwner := e.Usage.CollectUsageByOwner(usage.OwnerUsageOptions{
		Home:         e.Home,
		Sessions:     sessions,
		Since:        &start,
		CustomPrices: custom,
	})
	return usage.TotalSpendUSD(byOwner, custom)
}

// WorkerSpentUSD calculates total priced spend for one worker, directly reusing internal/usage.
func (e *Engine) WorkerSpentUSD(name string, w registry.Worker) float64 {
	if w == nil {
		return 0
	}
	if e.WorkerSpentFn != nil {
		return e.WorkerSpentFn(name, w)
	}
	sid := w.String("session")
	if sid == "" {
		return 0
	}
	cfg := e.cfg()
	custom := usage.CustomPricesFromRaw(cfg.Raw)
	usd, _ := e.Usage.SessionSpendUSD(w.String("agent"), sid, usage.OwnerUsageOptions{
		Home:         e.Home,
		CustomPrices: custom,
	})
	return usd
}

// BudgetState evaluates the global spending window: returns (state, why, spent).
// state is one of "off", "ok", "soft", "over".
func (e *Engine) BudgetState(b *BudgetWindow, now time.Time) (state, why string, spent float64) {
	if now.IsZero() {
		now = e.now()
	}
	if b == nil {
		return "off", "", 0
	}
	start, errS := parseISOAware(b.Start)
	if errS != nil {
		return "off", "", 0
	}
	if !now.Before(start) {
		spent = e.WindowSpentUSD(b)
	}
	state, why = e.evalBudgetWindowWithSpent(b, spent, now)
	return state, why, spent
}

// WorkerBudgetState evaluates a worker's own USD budget cap: "ok", "soft" (>=85%), "over" (>=100%).
func (e *Engine) WorkerBudgetState(name string, w registry.Worker) (state, why string, spent float64) {
	cfg := e.cfg()
	capUSD := floatField(w, "budget_usd")
	if capUSD <= 0 {
		if v, ok := usage.LoadWorkerBudgetUSD(e.Home, name); ok {
			capUSD = v
		}
	}
	if capUSD <= 0 {
		return "ok", "", 0
	}
	spent = e.WorkerSpentUSD(name, w)
	if spent >= capUSD {
		return "over", cfg.Tr(
			fmt.Sprintf("你的额度 %s 用完了（已花 %s）", Money(capUSD), Money(spent)),
			fmt.Sprintf("your %s budget is used up (%s)", Money(capUSD), Money(spent)),
		), spent
	}
	if spent >= capUSD*(1.0-usage.BudgetSoftShare) {
		return "soft", cfg.Tr(
			fmt.Sprintf("你的额度 %s 已用到 %s", Money(capUSD), Money(spent)),
			fmt.Sprintf("you have used %s of %s", Money(spent), Money(capUSD)),
		), spent
	}
	return "ok", "", spent
}

// SetWorkerBudgetMarker writes or removes workers/<name>/budget_usd.
func (e *Engine) SetWorkerBudgetMarker(name string, usd *float64) {
	p := filepath.Join(e.workerDir(name), "budget_usd")
	if usd != nil && *usd > 0 {
		_ = atomicWriteFile(p, []byte(fmt.Sprintf("%v\n", *usd)), 0o644)
	} else {
		_ = os.Remove(p)
	}
}

// ResumeFrozen notifies all workers frozen by the global window that the budget is open again.
func (e *Engine) ResumeFrozen(why string) []string {
	cfg := e.cfg()
	reg, err := e.Registry.Read()
	if err != nil {
		return nil
	}
	alive := e.aliveWindows()
	text := cfg.Tr(
		fmt.Sprintf("[curia] 预算已恢复（%s）。接着做你被冻结前的活，按规则汇报。", why),
		fmt.Sprintf("[curia] The budget is open again (%s). Carry on with the work you were stopped in, and report as usual.", why),
	)
	var told []string
	for name, w := range reg.Workers {
		fw := filepath.Join(e.Home, "workers", name, "frozen-window")
		if !fileExists(fw) {
			continue
		}
		_ = os.Remove(fw)
		_ = os.Remove(filepath.Join(e.Home, "workers", name, "warned-window"))
		if alive[w.String("window")] {
			if _, err := e.sendText(name, w, text, "curia"); err == nil {
				told = append(told, name)
			}
		}
	}
	if e.secretaryAlive() {
		var msg string
		if len(told) > 0 {
			msg = cfg.Tr(
				fmt.Sprintf("[预算] 已恢复（%s）。已通知被冻结的 worker 继续：%s。", why, strings.Join(told, "、")),
				fmt.Sprintf("[budget] open again (%s). Told the stopped workers to carry on: %s.", why, strings.Join(told, ", ")),
			)
		} else {
			msg = cfg.Tr(
				fmt.Sprintf("[预算] 已恢复（%s）。没有被冻结的 worker。", why),
				fmt.Sprintf("[budget] open again (%s). No worker had been stopped.", why),
			)
		}
		e.RaiseAlert(msg, "")
	}
	return told
}

// NotifyWorkerBudgetResumed clears frozen-own/warned-worker and tells the worker to carry on.
func (e *Engine) NotifyWorkerBudgetResumed(name string, w registry.Worker, newCap *float64) bool {
	stopped := filepath.Join(e.Home, "workers", name, "frozen-own")
	if !fileExists(stopped) {
		return false
	}
	_ = os.Remove(stopped)
	_ = os.Remove(filepath.Join(e.Home, "workers", name, "warned-worker"))
	if !e.aliveWindows()[w.String("window")] {
		return false
	}
	cfg := e.cfg()
	capZh, capEn := "不限", "none"
	if newCap != nil && *newCap > 0 {
		capZh, capEn = Money(*newCap), Money(*newCap)
	}
	msg := cfg.Tr(
		fmt.Sprintf("[curia] 用户把你的额度调到了 %s。接着做被停下前的活，按规则汇报。", capZh),
		fmt.Sprintf("[curia] The user set your budget to %s. Carry on with what you were stopped in, and report as usual.", capEn),
	)
	_, err := e.sendText(name, w, msg, "curia")
	return err == nil
}

// BookBudgetReminder appends a pending "budget-open" reminder to HOME/reminders.json.
func (e *Engine) BookBudgetReminder(startISO string) (string, error) {
	cfg := e.cfg()
	if err := os.MkdirAll(e.Home, 0o755); err != nil {
		return "", err
	}
	lf, err := acquireFileLock(filepath.Join(e.Home, "reminders.lock"))
	if err != nil {
		return "", err
	}
	defer releaseFileLock(lf)

	p := filepath.Join(e.Home, "reminders.json")
	data := map[string]any{"next_id": 1, "items": []any{}}
	if raw, err := os.ReadFile(p); err == nil {
		var parsed map[string]any
		if json.Unmarshal(raw, &parsed) == nil && parsed != nil {
			data = parsed
		}
	}
	nextID := intField(data, "next_id")
	if nextID <= 0 {
		nextID = 1
	}
	rid := fmt.Sprintf("r%d", nextID)
	data["next_id"] = nextID + 1
	items, _ := data["items"].([]any)
	items = append(items, map[string]any{
		"id":         rid,
		"due":        startISO,
		"target":     "secretary",
		"action":     "budget-open",
		"text":       cfg.Tr("预约的预算窗口开始", "the booked budget window opens"),
		"every":      nil,
		"status":     "pending",
		"created_at": e.nowISO(),
	})
	data["items"] = items
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return "", err
	}
	if err := atomicWriteFile(p, append(raw, '\n'), 0o644); err != nil {
		return "", err
	}
	return rid, nil
}

// evalBudgetWindowWithSpent evaluates a BudgetWindow given a precomputed spent amount (no disk scan).
func (e *Engine) evalBudgetWindowWithSpent(b *BudgetWindow, spent float64, now time.Time) (state, why string) {
	cfg := e.cfg()
	if b == nil {
		return "off", ""
	}
	start, errS := parseISOAware(b.Start)
	until, errU := parseISOAware(b.Until)
	if errS != nil || errU != nil {
		return "off", ""
	}
	if now.Before(start) {
		if b.Frozen {
			return "over", cfg.Tr("等预约的窗口开始", "waiting for the booked window")
		}
		return "off", cfg.Tr("等预约的窗口开始", "waiting for the booked window")
	}
	if b.Frozen {
		return "over", b.FrozenWhy
	}
	if !now.Before(until) {
		hhmm := until.In(now.Location()).Format("15:04")
		return "over", cfg.Tr(fmt.Sprintf("预算窗口 %s 到了", hhmm), fmt.Sprintf("the budget window ended at %s", hhmm))
	}
	if b.USD != nil && *b.USD > 0 && spent >= *b.USD {
		return "over", cfg.Tr(
			fmt.Sprintf("预算 %s 花完了（已花 %s）", Money(*b.USD), Money(spent)),
			fmt.Sprintf("the %s budget is spent (%s)", Money(*b.USD), Money(spent)),
		)
	}
	totalSecs := math.Max(1.0, until.Sub(start).Seconds())
	leftTime := until.Sub(now).Seconds() / totalSecs
	leftMoney := 1.0
	if b.USD != nil && *b.USD > 0 {
		leftMoney = 1.0 - spent / *b.USD
	}
	if math.Min(leftTime, leftMoney) <= usage.BudgetSoftShare {
		if leftTime <= leftMoney {
			hhmm := until.In(now.Location()).Format("15:04")
			return "soft", cfg.Tr(fmt.Sprintf("预算窗口 %s 结束", hhmm), fmt.Sprintf("the budget window ends at %s", hhmm))
		}
		rem := *b.USD - spent
		return "soft", cfg.Tr(
			fmt.Sprintf("预算剩 %s（共 %s）", Money(rem), Money(*b.USD)),
			fmt.Sprintf("%s of %s left", Money(rem), Money(*b.USD)),
		)
	}
	return "ok", ""
}

func (e *Engine) effectiveWorkerBudgetUSD(name string, w registry.Worker) float64 {
	capUSD := floatField(w, "budget_usd")
	if capUSD <= 0 {
		if v, ok := usage.LoadWorkerBudgetUSD(e.Home, name); ok {
			capUSD = v
		}
	}
	return capUSD
}

// hookWorkerBudget implements `curia hook worker-budget <name>`.
func (e *Engine) hookWorkerBudget(name string, readJSON func() map[string]any) Result {
	// Zero-overhead fast path when neither global budget.json nor worker budget is configured.
	if !e.HasActiveBudget(name) {
		return Result{Known: true}
	}
	data := readJSON()
	w, err := e.Registry.Lookup(name, true)
	if err != nil || w == nil {
		return Result{Known: true}
	}
	cfg := e.cfg()
	nowT := e.now()

	// Phase 1 (lock-free): read snapshot & perform potentially slow usage scans outside budget.lock.
	b := e.ReadBudget()
	winSt, winWhy, winSpent := e.BudgetState(b, nowT)
	wrkSt, wrkWhy, _ := e.WorkerBudgetState(name, w)

	// Phase 2: if global window appears "over", re-acquire budget.lock, reload fresh budget.json,
	// and re-verify before freezing so concurrent workers never duplicate alerts and stale scans
	// never clobber/resurrect a concurrent `curia budget --off / --add / --until`.
	if winSt == "over" {
		didFreeze := false
		frozenAlertWhy := ""
		_ = e.UpdateBudget(func(cur *BudgetWindow) (*BudgetWindow, bool, error) {
			if cur == nil {
				// User concurrently turned budget off (--off).
				winSt, winWhy = "off", ""
				b = nil
				return nil, false, nil
			}
			// If start changed (e.g. a brand-new window was created concurrently), treat stale spend as 0.
			checkSpent := winSpent
			if b != nil && cur.Start != b.Start {
				checkSpent = 0
			}
			curSt, curWhy := e.evalBudgetWindowWithSpent(cur, checkSpent, nowT)
			winSt, winWhy = curSt, curWhy
			b = cur
			if curSt != "over" {
				// User concurrently extended --until or --add: do NOT freeze or deny!
				return cur, false, nil
			}
			if cur.Frozen {
				// Another worker already froze it: deny this call, do NOT re-alert.
				return cur, false, nil
			}
			if start, err := parseISOAware(cur.Start); err == nil && !nowT.Before(start) {
				cur.Frozen = true
				cur.FrozenWhy = curWhy
				cur.FrozenAt = e.nowISO()
				didFreeze = true
				frozenAlertWhy = curWhy
				return cur, true, nil
			}
			return cur, false, nil
		})
		if didFreeze && e.secretaryAlive() {
			e.RaiseAlert(cfg.Tr(
				fmt.Sprintf("[预算] %s：已冻结，worker 的工具调用都会被拒，秘书不要再派活。要继续：curia budget --add <美元> 或 --until <时间>（要用户定）。", frozenAlertWhy),
				fmt.Sprintf("[budget] %s: frozen; workers' tool calls are refused, don't hand out work. To go on: curia budget --add <USD> or --until <time> (the user decides).", frozenAlertWhy),
			), "")
		}
	}

	type evalItem struct {
		state string
		why   string
		kind  string
	}
	items := []evalItem{
		{winSt, winWhy, "window"},
		{wrkSt, wrkWhy, "worker"},
	}

	for _, it := range items {
		if it.state != "over" {
			continue
		}
		markName := "frozen-own"
		if it.kind == "window" {
			markName = "frozen-window"
		}
		markPath := filepath.Join(e.workerDir(name), markName)
		first := !fileExists(markPath)
		_ = os.WriteFile(markPath, []byte(it.why), 0o644)

		tool := asStr(data["tool_name"])
		if tool == "SendMessage" || tool == "ToolSearch" {
			return Result{Known: true}
		}
		var reason string
		if it.kind == "window" {
			reason = cfg.Tr(
				fmt.Sprintf("%s。这次调用没有执行，别的工具也都会被拒；只剩汇报可以做：现在用 SendMessage （还没加载的话先用 ToolSearch 加载它）给秘书发一条 BLOCKED：ISSUE 写预算到点、做到了哪、还差什么、改了哪些没提交的文件，然后结束本轮。", it.why),
				fmt.Sprintf("%s. This call did not run, and every other tool will be refused; only the report is left. Send the secretary a BLOCKED report with SendMessage now (load it with ToolSearch first if it isn't loaded): ISSUE says the budget ran out, how far you got, what's left, any uncommitted changes; then end your turn.", it.why),
			)
		} else {
			reason = cfg.Tr(
				fmt.Sprintf("%s。这次调用没有执行，别的工具也都会被拒；只剩汇报可以做：现在用 SendMessage （还没加载的话先用 ToolSearch 加载它）给秘书发一条 BLOCKED：ISSUE 写额度用完、做到了哪、还差什么、改了哪些没提交的文件，问用户要不要追加额度，然后结束本轮。", it.why),
				fmt.Sprintf("%s. This call did not run, and every other tool will be refused; only the report is left. Send the secretary a BLOCKED report with SendMessage now (load it with ToolSearch first if it isn't loaded): ISSUE says the budget is used up, how far you got, what's left, any uncommitted changes, and asks whether the user adds to it; then end your turn.", it.why),
			)
		}
		if first {
			e.appendLog(name, "budget", "stopped: "+it.why)
		}
		return jsonReply(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":            "PreToolUse",
				"permissionDecision":       "deny",
				"permissionDecisionReason": reason,
			},
		})
	}

	for _, it := range items {
		if it.state != "soft" {
			continue
		}
		markPath := filepath.Join(e.workerDir(name), "warned-"+it.kind)
		tag := ""
		if it.kind == "window" && b != nil {
			tag = b.Start
		} else {
			capUSD := e.effectiveWorkerBudgetUSD(name, w)
			tag = strconv.FormatFloat(capUSD, 'f', -1, 64)
		}
		if prev, err := os.ReadFile(markPath); err == nil && string(prev) == tag {
			continue
		}
		_ = os.WriteFile(markPath, []byte(tag), 0o644)
		var text string
		if it.kind == "window" {
			text = cfg.Tr(
				fmt.Sprintf("[curia 预算] %s。现在开始收尾：把手上的改动提交，整理已有结论，给秘书发汇报（DONE，或者 BLOCKED 说明还差什么）。预计做不完的不要再开新的大块工作。", it.why),
				fmt.Sprintf("[curia budget] %s. Wrap up now: commit what you changed, sum up what you have and report to the secretary (DONE, or BLOCKED saying what is left). Don't start large new pieces of work you can't finish.", it.why),
			)
		} else {
			text = cfg.Tr(
				fmt.Sprintf("[curia 预算] %s。现在开始收尾：把手上的改动提交，整理已有结论，给秘书发汇报（DONE 交差；做不完就 BLOCKED，问用户要不要追加额度）。预计做不完的不要再开新的大块工作。", it.why),
				fmt.Sprintf("[curia budget] %s. Wrap up now: commit what you changed, sum up what you have and report to the secretary (DONE; if it cannot be finished, BLOCKED asking whether the user adds to the budget). Don't start large new pieces of work you can't finish.", it.why),
			)
		}
		e.appendLog(name, "budget", "told to wrap up: "+it.why)
		return jsonReply(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "PreToolUse",
				"additionalContext": text,
			},
		})
	}

	return Result{Known: true}
}

// ---------- Formatting & Time parsing shared with CLI budget / cost ----------

// Money formats USD compactly: $0.42, $6.2, $123.
func Money(usd float64) string {
	if usd < 1 {
		return fmt.Sprintf("$%.2f", usd)
	}
	if usd < 100 {
		return fmt.Sprintf("$%.1f", usd)
	}
	return fmt.Sprintf("$%.0f", usd)
}

// ShortCount formats a token count compactly (e.g. 1.2K, 3.5M).
func ShortCount(n int64) string {
	units := []struct {
		sym  string
		size float64
	}{
		{"B", 1e9},
		{"M", 1e6},
		{"K", 1e3},
	}
	for _, u := range units {
		if float64(n) >= u.size {
			v := float64(n) / u.size
			if v < 10 {
				return fmt.Sprintf("%.1f%s", v, u.sym)
			}
			return fmt.Sprintf("%.0f%s", v, u.sym)
		}
	}
	return strconv.FormatInt(n, 10)
}

// CacheHitWord formats prompt cache hit percentage using usage.CalcCacheHitPct.
func CacheHitWord(inp, write, read int64) string {
	pct := usage.CalcCacheHitPct(inp, write, read)
	if pct == nil {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", math.Round(*pct))
}

var shortModelDateRe = regexp.MustCompile(`-\d{8}$`)

// ShortModel strips date suffixes and redundant claude- prefixes for display.
func ShortModel(model string) string {
	m := shortModelDateRe.ReplaceAllString(strings.TrimSpace(model), "")
	return strings.TrimPrefix(m, "claude-")
}

// ShowTime formats an ISO timestamp as "MM-DD HH:MM (HH:MMZ)" matching Python show_time.
func ShowTime(iso string, zh bool) string {
	t, err := parseISOAware(iso)
	if err != nil {
		return iso
	}
	local := t.In(time.Local).Format("01-02 15:04")
	utc := t.UTC().Format("15:04Z")
	if zh {
		return fmt.Sprintf("%s（%s）", local, utc)
	}
	return fmt.Sprintf("%s (%s)", local, utc)
}

var (
	relWhenRe     = regexp.MustCompile(`^\+(\d+)([smhd])$`)
	hhmmRe        = regexp.MustCompile(`^(\d{1,2}):(\d{2})$`)
	mmddHHMMRe    = regexp.MustCompile(`^(?:(\d{4})-)?(\d{1,2})-(\d{1,2})[ T](\d{1,2}):(\d{2})$`)
	pastRelRe     = regexp.MustCompile(`^-?(\d+)([mhd])$`)
	isoDateOnlyRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	hhmmOptZRe    = regexp.MustCompile(`^\d{1,2}:\d{2}[Zz]?$`)
)

func parseISOAware(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999-07:00",
		"2006-01-02T15:04:05-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q", s)
}

// ParseWhen parses +30m / +2h / +1d / +90s / HH:MM (next occurrence) / MM-DD HH:MM / YYYY-MM-DD HH:MM / ISO8601.
func ParseWhen(when string, at time.Time) (time.Time, error) {
	if at.IsZero() {
		at = time.Now()
	}
	w := strings.TrimSpace(when)
	if m := relWhenRe.FindStringSubmatch(w); m != nil {
		n, _ := strconv.Atoi(m[1])
		switch m[2] {
		case "s":
			return at.Add(time.Duration(n) * time.Second), nil
		case "m":
			return at.Add(time.Duration(n) * time.Minute), nil
		case "h":
			return at.Add(time.Duration(n) * time.Hour), nil
		case "d":
			return at.Add(time.Duration(n) * 24 * time.Hour), nil
		}
	}
	loc := at.Location()
	if strings.HasSuffix(w, "Z") || strings.HasSuffix(w, "z") {
		loc = time.UTC
		w = strings.TrimRight(w, "Zz")
	}
	if m := hhmmRe.FindStringSubmatch(w); m != nil {
		hr, _ := strconv.Atoi(m[1])
		mn, _ := strconv.Atoi(m[2])
		if hr < 0 || hr > 23 || mn < 0 || mn > 59 {
			return time.Time{}, fmt.Errorf("can't read %q as a time: use +30m, 09:05Z, 17:05, '10-21 09:05Z' or ISO 8601", when)
		}
		base := at.In(loc)
		t := time.Date(base.Year(), base.Month(), base.Day(), hr, mn, 0, 0, loc)
		if !t.After(base) {
			t = t.AddDate(0, 0, 1)
		}
		return t, nil
	}
	if m := mmddHHMMRe.FindStringSubmatch(w); m != nil {
		yr := at.In(loc).Year()
		if m[1] != "" {
			yr, _ = strconv.Atoi(m[1])
		}
		mo, _ := strconv.Atoi(m[2])
		dy, _ := strconv.Atoi(m[3])
		hr, _ := strconv.Atoi(m[4])
		mn, _ := strconv.Atoi(m[5])
		if mo < 1 || mo > 12 || dy < 1 || dy > 31 || hr < 0 || hr > 23 || mn < 0 || mn > 59 {
			return time.Time{}, fmt.Errorf("can't read %q as a time: use +30m, 09:05Z, 17:05, '10-21 09:05Z' or ISO 8601", when)
		}
		return time.Date(yr, time.Month(mo), dy, hr, mn, 0, 0, loc), nil
	}
	if t, err := parseISOAware(when); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("can't read %q as a time: use +30m, 09:05Z, 17:05, '10-21 09:05Z' or ISO 8601", when)
}

// ParseMoment parses a past moment for `curia cost --since / --until`:
// 2h / 3d / -2h count backward; YYYY-MM-DD is day start; HH:MM is today's past time.
func ParseMoment(when string, at time.Time) (time.Time, error) {
	if at.IsZero() {
		at = time.Now()
	}
	w := strings.TrimSpace(when)
	if m := pastRelRe.FindStringSubmatch(w); m != nil {
		n, _ := strconv.Atoi(m[1])
		switch m[2] {
		case "m":
			return at.Add(-time.Duration(n) * time.Minute), nil
		case "h":
			return at.Add(-time.Duration(n) * time.Hour), nil
		case "d":
			return at.Add(-time.Duration(n) * 24 * time.Hour), nil
		}
	}
	if isoDateOnlyRe.MatchString(w) {
		t, err := time.ParseInLocation("2006-01-02", w, at.Location())
		if err != nil {
			return time.Time{}, err
		}
		return t, nil
	}
	t, err := ParseWhen(w, at)
	if err != nil {
		return time.Time{}, err
	}
	if hhmmOptZRe.MatchString(w) && t.After(at) {
		t = t.AddDate(0, 0, -1)
	}
	return t, nil
}
