package hooks

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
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
	"github.com/curia-work/curia/internal/usage"
)

const (
	AfterReportFile  = "after-report"
	StartingMarker   = "starting"
	StopNagCountFile = "stop-nag-count"
	ProgressInbox    = "progress-inbox.jsonl"
	UserTurnFile    = "user-turn"
	AskToldFile     = "ask-told"
	IdleNudgesFile  = "idle-nudges.json"
	DNDFile         = "dnd"
	OverdueAsksFile = "overdue-asks.json"
	ReviewLastFile  = "review-last.date"
	WatchPIDFile    = "watch.pid"
	WatchBeatFile   = "watch-beat.json"
	WatchAgainFile  = "again.json"

	AgySecStateFile    = "agy-secretary-state.json"
	AgySecSessionsFile = "agy-secretary-sessions.json"
	AgySecSessionsMax  = 32
	AgySilentFile      = "agy-silent-turn.json"
	AgySilentTTL       = 120 * time.Second

	AgySystemMessageMaxBytes   = 40_000
	AgyCtxWarnDefault          = 300_000
	AgyOvernightCtxWarnDefault = 100_000

	BriefingShelvedLimit   = 5
	BriefingNotesMax       = config.DefaultBriefingNotesMax
	BriefingHistoryLimit   = 8
	BriefingHistoryLineMax = 140

	WatchTimeoutDefault = 24 * 3600
	WatchMarginDefault  = 300
	WatchRetryDefault   = 15 * 60
	WatchBeatSecs          = 15
	AgyRetrySecs           = 60
	WatchClaimWindowSec    = 10
	UMBWatchClaimWindowSec = 60
)

var (
	terminalTypes  = map[string]bool{"DONE": true, "FAILED": true, "BLOCKED": true, "NEED_DECISION": true}
	turnEndedTypes = map[string]bool{"DONE": true, "FAILED": true, "BLOCKED": true, "NEED_DECISION": true, "WAITING": true}
	knownReportTyp = map[string]bool{"PROGRESS": true, "WAITING": true, "DONE": true, "FAILED": true, "BLOCKED": true, "NEED_DECISION": true}
	reportFieldRe  = regexp.MustCompile(`(?i)^\s*(TYPE|DID|RESULT|DECISIONS|NEXT|ASK|ISSUE|NOTIFY|TODO)\s*[:：]\s*(.*)$`)
	noneNotifyRe   = regexp.MustCompile(`(?i)^(none|n/a|na|无|没有|暂无|-|—)$`)
)

// Result holds the outcome of running a Curia hook.
type Result struct {
	Known    bool
	Stdout   string
	Stderr   string
	ExitCode int
}

// Engine executes all active Curia hooks natively in pure Go without Python.
type Engine struct {
	Home     string
	Registry *registry.Store
	Queue    *queue.Store
	Usage    *usage.Collector
	SelfBin  string

	// Injectable dependencies for deterministic testing (default to real OS/tmux calls when nil).
	NowFn                 func() time.Time
	SleepFn               func(time.Duration)
	EnvLookupFn           func(string) (string, bool)
	InSecretaryPaneFn     func(sess string) bool
	SecretaryAliveFn      func() bool
	WatcherArmedFn        func(who, conv string) bool
	WaitWatcherArmedFn    func(conv string, timeout time.Duration) bool
	UserWatchingFn        func(window string) bool
	AliveWindowsFn        func() map[string]bool
	PaneTextFn            func(target string) string
	SendTextFn            func(name string, w registry.Worker, text, by string) (string, error)
	RaiseAlertFn          func(text, key string)
	WindowSpentFn         func(b *BudgetWindow) float64
	WorkerSpentFn         func(name string, w registry.Worker) float64
	EnsureReminderCheckFn func() string
	RunCommandFn          func(name string, args []string, env []string) int
	SpawnDetachedHookFn   func(args []string, extraEnv map[string]string) error
	AgyUserTurnFn         func(data, st map[string]any) (bool, map[string]any)
	OwnerAliveFn          func(pid int) bool

	WatchTimeoutSecs  int
	WatchMarginSecs   int
	WatchRetrySecs    int
	WatchPollInterval time.Duration
	WatchWaitTimeout  time.Duration
}

// NewEngine creates a pure-Go hook engine rooted at home ($CURIA_HOME).
func NewEngine(home string) *Engine {
	if home == "" {
		home = config.DefaultHome()
	}
	self, err := os.Executable()
	if err != nil || self == "" {
		self = "curia"
	}
	return &Engine{
		Home:              home,
		Registry:          registry.New(home),
		Queue:             queue.NewStore(home),
		Usage:             usage.NewCollector(),
		SelfBin:           self,
		WatchTimeoutSecs:  WatchTimeoutDefault,
		WatchMarginSecs:   WatchMarginDefault,
		WatchRetrySecs:    WatchRetryDefault,
		WatchPollInterval: time.Second,
		WatchWaitTimeout:  300 * time.Millisecond,
	}
}

func (e *Engine) cfg() *config.Config {
	return config.Load(e.Home)
}

func (e *Engine) now() time.Time {
	if e.NowFn != nil {
		return e.NowFn()
	}
	return time.Now()
}

func (e *Engine) nowISO() string {
	return e.now().Format(time.RFC3339)
}

func (e *Engine) sleep(d time.Duration) {
	if d <= 0 {
		return
	}
	if e.SleepFn != nil {
		e.SleepFn(d)
		return
	}
	time.Sleep(d)
}

func (e *Engine) getenv(key string) string {
	if e.EnvLookupFn != nil {
		v, _ := e.EnvLookupFn(key)
		return v
	}
	return os.Getenv(key)
}

func (e *Engine) workerDir(name string) string {
	d := filepath.Join(e.Home, "workers", name)
	_ = os.MkdirAll(d, 0o755)
	return d
}

// ActiveHooks returns the sorted list of all active hook event names supported by pure Go.
func ActiveHooks() []string {
	list := []string{
		"agent-exit",
		"agent-finish",
		"agent-prompt",
		"agent-start",
		"agent-stop",
		"agy-secretary-ask",
		"agy-secretary-post-invocation",
		"agy-secretary-prompt",
		"agy-secretary-session-start",
		"agy-secretary-stop",
		"cursor-exit",
		"cursor-finish",
		"cursor-launch",
		"cursor-prompt",
		"cursor-session-start",
		"cursor-stop",
		"secretary-answered",
		"secretary-ask",
		"secretary-prompt",
		"secretary-send",
		"secretary-session-start",
		"secretary-stop",
		"secretary-watch",
		"secretary-watch-failed",
		"worker-budget",
		"worker-permission",
		"worker-permission-alert",
		"worker-permission-done",
		"worker-report",
		"worker-send",
		"worker-session-start",
		"worker-stop",
		"worker-stop-failure",
	}
	sort.Strings(list)
	return list
}

// Invoke dispatches any active Curia hook natively in Go.
// For secretary hooks, foreign panes are ignored BEFORE reading stdin or touching state.
func (e *Engine) Invoke(event, name string, readStdin func() []byte) Result {
	resolved := ""
	if name != "" {
		resolved = e.Registry.Resolve(name)
	}

	readJSON := func() map[string]any {
		if readStdin == nil {
			return map[string]any{}
		}
		raw := readStdin()
		if len(strings.TrimSpace(string(raw))) == 0 {
			return map[string]any{}
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil && m != nil {
			return m
		}
		return map[string]any{}
	}

	switch event {
	// ---- Worker lifecycle hooks ----
	case "worker-session-start":
		return e.hookWorkerSessionStart(resolved, readJSON())
	case "worker-permission":
		return e.hookWorkerPermission(resolved, readJSON())
	case "worker-permission-alert":
		return e.hookWorkerPermissionAlert(resolved)
	case "worker-permission-done":
		return e.hookWorkerPermissionDone(resolved, readJSON())
	case "worker-send":
		return e.hookWorkerSend(resolved, readJSON())
	case "worker-report":
		return e.hookWorkerReport(resolved, readJSON())
	case "worker-stop":
		return e.hookWorkerStop(resolved, readJSON())
	case "worker-stop-failure":
		return e.hookWorkerStopFailure(resolved, readJSON())
	case "worker-budget":
		return e.hookWorkerBudget(resolved, readJSON)

	// ---- External agent protocol hooks (agy, codex, cursor) ----
	case "agent-start":
		return e.hookAgentStart(name, readJSON())
	case "agent-prompt":
		return e.hookAgentPrompt(name, readJSON())
	case "agent-stop":
		return e.hookAgentStop(name, readJSON())
	case "agent-exit", "cursor-exit":
		return e.hookAgentExit(resolved, readJSON())
	case "agent-finish", "cursor-finish":
		return e.hookAgentFinish(resolved)
	case "cursor-session-start":
		return e.hookAgentStart("cursor", readJSON())
	case "cursor-prompt":
		return e.hookAgentPrompt("cursor", readJSON())
	case "cursor-stop":
		return e.hookAgentStop("cursor", readJSON())
	case "cursor-launch":
		return e.hookCursorLaunch(resolved)

	// ---- Claude Code secretary hooks (guarded BEFORE reading stdin!) ----
	case "secretary-session-start":
		if !e.inSecretaryPane(e.cfg().TmuxSession) {
			return Result{Known: true}
		}
		return e.hookSecretarySessionStart(readJSON())
	case "secretary-prompt":
		if !e.inSecretaryPane(e.cfg().TmuxSession) {
			return Result{Known: true}
		}
		return e.hookSecretaryPrompt(readJSON())
	case "secretary-send":
		if !e.inSecretaryPane(e.cfg().TmuxSession) {
			return Result{Known: true}
		}
		return e.hookSecretarySend(readJSON())
	case "secretary-stop":
		if !e.inSecretaryPane(e.cfg().TmuxSession) {
			return Result{Known: true}
		}
		return e.hookSecretaryStop()
	case "secretary-ask":
		if !e.inSecretaryPane(e.cfg().TmuxSession) {
			return Result{Known: true}
		}
		return e.hookSecretaryAsk(readJSON())
	case "secretary-answered":
		if !e.inSecretaryPane(e.cfg().TmuxSession) {
			return Result{Known: true}
		}
		return e.hookSecretaryAnswered(readJSON())
	case "secretary-watch":
		if !e.inSecretaryPane(e.cfg().TmuxSession) {
			return Result{Known: true}
		}
		return e.hookSecretaryWatch(readJSON(), 0)
	case "secretary-watch-failed":
		if !e.inSecretaryPane(e.cfg().TmuxSession) {
			return Result{Known: true}
		}
		return e.hookSecretaryWatch(readJSON(), e.WatchRetrySecs)

	// ---- Agy secretary hooks ----
	case "agy-secretary-session-start":
		return e.hookAgySecretarySessionStart(readJSON())
	case "agy-secretary-prompt":
		return e.hookAgySecretaryPrompt(readJSON())
	case "agy-secretary-ask":
		return e.hookAgySecretaryAsk(readJSON())
	case "agy-secretary-post-invocation":
		return e.hookAgySecretaryPostInvocation(readJSON())
	case "agy-secretary-stop":
		return e.hookAgySecretaryStop(readJSON())

	default:
		return Result{Known: false, Stderr: fmt.Sprintf("unknown hook event: %s\n", event), ExitCode: 2}
	}
}

// ---------- Common helpers ----------

func (e *Engine) hookCmd() string {
	return shellQuote(e.SelfBin)
}

func (e *Engine) workerCuriaCmd(name string, w registry.Worker, includeHome bool) string {
	if isRemoteWorker(w) {
		if rc := strings.TrimSpace(w.String("remote_curia_bin")); rc != "" {
			return shellQuote(rc)
		}
		return "curia"
	}
	if includeHome {
		return fmt.Sprintf("CURIA_HOME=%s %s", shellQuote(e.Home), shellQuote(e.SelfBin))
	}
	return shellQuote(e.SelfBin)
}

func isRemoteWorker(w registry.Worker) bool {
	return w != nil && strings.TrimSpace(w.String("host")) != ""
}

func isExternalWorker(w registry.Worker) bool {
	if w == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(w.String("agent"))) {
	case "", "claude":
		return false
	default:
		return true
	}
}

func isAgyWorker(w registry.Worker) bool {
	return w != nil && strings.EqualFold(strings.TrimSpace(w.String("agent")), "agy")
}

func agentLabel(agent string) string {
	switch strings.ToLower(strings.TrimSpace(agent)) {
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

func settledStatus(status string) string {
	switch status {
	case "", "WAITING_PERMISSION", "API_ERROR", "WAITING", "SHELVED":
		return "PROGRESS"
	default:
		return status
	}
}

func (e *Engine) appendLog(name, kind, body string) {
	if name == "" {
		return
	}
	p := filepath.Join(e.workerDir(name), "log.md")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "\n=== %s %s\n%s\n", e.nowISO(), kind, strings.TrimSpace(body))
}

type logEntry struct {
	Header string
	Body   string
}

func (e *Engine) readLog(name string) []logEntry {
	b, err := os.ReadFile(filepath.Join(e.Home, "workers", name, "log.md"))
	if err != nil {
		return nil
	}
	text := string(b)
	parts := strings.Split(text, "\n=== ")
	var out []logEntry
	for i, part := range parts {
		if i == 0 {
			if strings.HasPrefix(part, "=== ") {
				part = strings.TrimPrefix(part, "=== ")
			} else {
				continue
			}
		}
		head, body, _ := strings.Cut(part, "\n")
		out = append(out, logEntry{Header: strings.TrimSpace(head), Body: body})
	}
	return out
}

func parseReport(text string) map[string]string {
	fields := make(map[string]string)
	curKey := ""
	for _, line := range strings.Split(text, "\n") {
		if m := reportFieldRe.FindStringSubmatch(line); m != nil {
			curKey = strings.ToUpper(m[1])
			fields[curKey] = strings.TrimSpace(m[2])
		} else if curKey != "" {
			if fields[curKey] != "" {
				fields[curKey] += "\n" + line
			} else {
				fields[curKey] = line
			}
		}
	}
	return fields
}

func reportType(r map[string]string) string {
	t := strings.ToUpper(strings.TrimSpace(r["TYPE"]))
	if tok := strings.Fields(t); len(tok) > 0 {
		t = tok[0]
	}
	if knownReportTyp[t] {
		return t
	}
	return ""
}

func reportNotifyText(r map[string]string) string {
	v := strings.TrimSpace(r["NOTIFY"])
	if v == "" || noneNotifyRe.MatchString(v) {
		return ""
	}
	return v
}

func (e *Engine) recordReport(name, text string) {
	e.appendLog(name, "worker→secretary", text)
	r := parseReport(text)
	typ := reportType(r)
	if typ == "" {
		typ = "PROGRESS"
	}
	did := strings.TrimSpace(r["DID"])
	if did == "" {
		did = strings.TrimSpace(text)
	}
	firstLine := strings.SplitN(did, "\n", 2)[0]

	var delegatedBy string
	var discussionOver bool
	var found bool
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		staged := e.Registry.ReadSpawning(name)
		inReg := staged == nil
		w := staged
		if w == nil {
			w = reg.Workers[name]
		}
		if w != nil {
			found = true
			w["status"] = typ
			w["last_report_at"] = e.nowISO()
			w["last_summary"] = truncateRunes(firstLine, 200)
			if typ == "NEED_DECISION" {
				w["pending_ask"] = strings.TrimSpace(r["ASK"])
			} else {
				w["pending_ask"] = nil
			}
			delete(w, "permission_source")
			delete(w, "status_before")
			delegatedBy = w.String("delegated_by")
			discussionOver = w.String("mode") == "discuss" && (typ == "DONE" || typ == "FAILED")
			if !inReg {
				_ = e.Registry.WriteSpawningLocked(name, w)
			}
		}
		if terminalTypes[typ] && inReg {
			reg.Focus = name
		}
		return nil
	})

	wDir := e.workerDir(name)
	_ = os.Remove(filepath.Join(wDir, "waiting-permission"))
	_ = os.Remove(filepath.Join(wDir, StartingMarker))
	if turnEndedTypes[typ] {
		_ = os.WriteFile(filepath.Join(wDir, "reported"), []byte(typ), 0o644)
		e.clearStopNagCount(name)
	}
	if typ == "DONE" {
		_ = os.WriteFile(filepath.Join(e.Home, "stale-due"), []byte{}, 0o644)
	}
	notifyNow := reportNotifyText(r) != "" && e.secretaryAlive()
	if (typ == "PROGRESS" || typ == "WAITING") && found && delegatedBy == "" && !notifyNow {
		entry := map[string]any{"at": e.nowISO(), "name": name, "text": text}
		if b, err := json.Marshal(entry); err == nil {
			f, err := os.OpenFile(filepath.Join(e.Home, ProgressInbox), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err == nil {
				_, _ = f.Write(append(b, '\n'))
				_ = f.Close()
			}
		}
	}
	afterPath := filepath.Join(wDir, AfterReportFile)
	if turnEndedTypes[typ] {
		_ = os.WriteFile(afterPath, []byte("reported"), 0o644)
	} else {
		_ = os.Remove(afterPath)
	}
	if discussionOver {
		_ = e.tmuxCmd("select-window", "-t", "="+e.cfg().TmuxSession+":secretary")
	}
}

// MarkWorkerStarted transitions a freshly spawned/woken worker from STARTING -> PROGRESS once
// real execution begins. Never mutates terminal, WAITING, WAITING_PERMISSION, API_ERROR, or SHELVED.
func (e *Engine) MarkWorkerStarted(name, sessionID string) bool {
	if name == "" {
		return false
	}
	cur, _ := e.Registry.Lookup(name, true)
	if cur == nil {
		return false
	}
	needsStatus := cur.String("status") == "STARTING"
	needsSession := sessionID != "" && cur.String("session") == ""
	if !needsStatus && !needsSession {
		return false
	}
	changed := false
	transitioned := false
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		staged := e.Registry.ReadSpawning(name)
		w := staged
		if w == nil {
			w = reg.Workers[name]
		}
		if w == nil {
			return nil
		}
		if sessionID != "" && w.String("session") == "" {
			w["session"] = sessionID
			changed = true
		}
		if w.String("status") == "STARTING" {
			w["status"] = "PROGRESS"
			changed = true
			transitioned = true
		}
		if changed && staged != nil {
			_ = e.Registry.WriteSpawningLocked(name, w)
		}
		return nil
	})
	if transitioned {
		_ = os.Remove(filepath.Join(e.Home, "workers", name, StartingMarker))
	}
	return changed
}

// BackAtWork transitions a worker back to PROGRESS when a new turn or post-idle tool call begins
// after a previous turn-ended report (DONE/FAILED/BLOCKED/NEED_DECISION/WAITING).
func (e *Engine) BackAtWork(name string, newTurn bool) {
	marker := filepath.Join(e.Home, "workers", name, AfterReportFile)
	b, err := os.ReadFile(marker)
	if err != nil {
		return
	}
	if strings.TrimSpace(string(b)) != "idle" && !newTurn {
		return
	}
	_ = os.Remove(marker)
	cfg := e.cfg()
	was := ""
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		staged := e.Registry.ReadSpawning(name)
		w := staged
		if w == nil {
			w = reg.Workers[name]
		}
		if w == nil || !turnEndedTypes[w.String("status")] {
			return nil
		}
		was = w.String("status")
		old := strings.Join(strings.Fields(w.String("last_summary")), " ")
		var summary string
		switch was {
		case "NEED_DECISION", "BLOCKED":
			if strings.HasPrefix(old, "已答，在处理") || strings.HasPrefix(old, "answered, working") ||
				strings.HasPrefix(old, "收到回复，在处理") || strings.HasPrefix(old, "got an answer, working on it") {
				summary = old
			} else {
				summary = cfg.Tr(fmt.Sprintf("收到回复，在处理：%s", old), fmt.Sprintf("got an answer, working on it: %s", old))
			}
		case "WAITING":
			summary = formatWaitingResumedSummary(old, cfg.IsZh())
		default:
			summary = cfg.Tr(fmt.Sprintf("在做新的一轮（上次 %s：%s）", was, old), fmt.Sprintf("on a new turn (last %s: %s)", was, old))
		}
		w["status"] = "PROGRESS"
		w["resumed_at"] = e.nowISO()
		w["pending_ask"] = nil
		w["last_summary"] = truncateRunes(summary, 200)
		if staged != nil {
			_ = e.Registry.WriteSpawningLocked(name, w)
		}
		return nil
	})
	if was != "" {
		e.appendLog(name, "resumed", fmt.Sprintf("working again after its %s report", was))
	}
}

func formatWaitingResumedSummary(old string, zh bool) string {
	clean := strings.TrimSpace(old)
	for {
		trimmed := clean
		for _, pfx := range []string{
			"等待结束，继续处理：",
			"等待结束，继续处理:",
			"resumed after waiting:",
		} {
			if strings.HasPrefix(trimmed, pfx) {
				trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, pfx))
			}
		}
		if trimmed == "等待结束，继续处理" || trimmed == "resumed after waiting" {
			trimmed = ""
		}
		if trimmed == clean {
			break
		}
		clean = trimmed
	}
	if clean == "" {
		if zh {
			return "等待结束，继续处理"
		}
		return "resumed after waiting"
	}
	if zh {
		return fmt.Sprintf("等待结束，继续处理：%s", clean)
	}
	return fmt.Sprintf("resumed after waiting: %s", clean)
}

// PermissionAnswered clears waiting-permission and restores settled status_before.
func (e *Engine) PermissionAnswered(name string) {
	marker := filepath.Join(e.Home, "workers", name, "waiting-permission")
	if _, err := os.Stat(marker); err != nil {
		return
	}
	_ = os.Remove(marker)
	answered := false
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		staged := e.Registry.ReadSpawning(name)
		w := staged
		if w == nil {
			w = reg.Workers[name]
		}
		if w != nil && w.String("status") == "WAITING_PERMISSION" {
			prev := w.String("status_before")
			delete(w, "status_before")
			delete(w, "permission_source")
			w["status"] = settledStatus(prev)
			w["pending_ask"] = nil
			if staged != nil {
				_ = e.Registry.WriteSpawningLocked(name, w)
			}
			answered = true
		}
		return nil
	})
	if answered {
		e.appendLog(name, "permission", "answered")
	}
}

func (e *Engine) clearScreenPermission(name string) {
	_ = e.Registry.Update(func(reg *registry.Registry) error {
		staged := e.Registry.ReadSpawning(name)
		w := staged
		if w == nil {
			w = reg.Workers[name]
		}
		if w != nil && w.String("status") == "WAITING_PERMISSION" && w.String("permission_source") == "screen" {
			prev := w.String("status_before")
			delete(w, "status_before")
			delete(w, "permission_source")
			w["status"] = settledStatus(prev)
			w["pending_ask"] = nil
			if strings.HasPrefix(w.String("alerted_for"), "screen|") {
				delete(w, "alerted_for")
			}
			if staged != nil {
				_ = e.Registry.WriteSpawningLocked(name, w)
			}
		}
		return nil
	})
}

// RaiseAlert delivers an alert to the active secretary (UMB event queue for agy, alerts/ file for Claude).
func (e *Engine) RaiseAlert(text, key string) {
	if e.RaiseAlertFn != nil {
		e.RaiseAlertFn(text, key)
		return
	}
	if strings.EqualFold(e.cfg().SecretaryAgent, "agy") {
		e.RecordEvent(text, umb.AlertKind(text), key, "", "system")
		return
	}
	e.RaiseAlertFile(text, key)
}

// RaiseAlertFile writes an alert file into HOME/alerts/ with optional key deduplication.
func (e *Engine) RaiseAlertFile(text, key string) {
	dir := filepath.Join(e.Home, "alerts")
	_ = os.MkdirAll(dir, 0o755)
	filename := fmt.Sprintf("%d.txt", e.now().UnixNano())
	if key != "" {
		filename = key + ".txt"
		lf, err := acquireFileLock(filepath.Join(dir, "delivery.lock"))
		if err == nil {
			defer releaseFileLock(lf)
		}
		if fileExists(filepath.Join(dir, filename)) || fileExists(filepath.Join(dir, "delivered", filename)) {
			return
		}
	}
	_ = atomicWriteFile(filepath.Join(dir, filename), []byte(text+"\n"), 0o644)
}

func (e *Engine) receipt(line string) {
	if !e.secretaryAlive() {
		return
	}
	cfg := e.cfg()
	e.RaiseAlert(cfg.Tr(fmt.Sprintf("[委托回执] %s", line), fmt.Sprintf("[delegation receipt] %s", line)), "")
}

// ---------- Delegations & compact recovery ----------

type delegationMark struct {
	Name        string  `json:"-"`
	By          string  `json:"by"`
	Since       float64 `json:"since"`
	LogStart    int     `json:"log_start"`
	Agent       string  `json:"agent"`
	Label       string  `json:"label"`
	DeliveredAt float64 `json:"delivered_at"`
}

func (e *Engine) delegationsBy(boss string) []delegationMark {
	matches, _ := filepath.Glob(filepath.Join(e.Home, "workers", "*", "delegation.json"))
	var out []delegationMark
	for _, f := range matches {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var m delegationMark
		if json.Unmarshal(b, &m) == nil && m.By == boss {
			m.Name = filepath.Base(filepath.Dir(f))
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since > out[j].Since })
	return out
}

func (e *Engine) finalReport(name string, start int) (ts, typ, body string, ok bool) {
	entries := e.readLog(name)
	if start < 0 {
		start = 0
	}
	if start > len(entries) {
		return "", "", "", false
	}
	for i := len(entries) - 1; i >= start; i-- {
		en := entries[i]
		if strings.HasSuffix(en.Header, " worker→secretary") {
			rt := reportType(parseReport(en.Body))
			if terminalTypes[rt] {
				h := en.Header
				if len(h) > 25 {
					h = h[:25]
				}
				return h, rt, en.Body, true
			}
		}
	}
	return "", "", "", false
}

func (e *Engine) deliveredUnread(boss string) []string {
	var since float64
	if st, err := os.Stat(filepath.Join(e.Home, "workers", boss, "last-stop.json")); err == nil {
		since = float64(st.ModTime().UnixNano()) / 1e9
	}
	var out []string
	for _, m := range e.delegationsBy(boss) {
		if m.DeliveredAt > since {
			if ts, typ, _, ok := e.finalReport(m.Name, m.LogStart); ok {
				hhmm := ts
				if len(ts) >= 16 {
					hhmm = ts[11:16]
				}
				out = append(out, fmt.Sprintf("%s %s %s", m.Name, typ, hhmm))
			} else {
				out = append(out, m.Name)
			}
		}
	}
	return out
}

// AfterCompact builds recovery context for a worker whose context was just compacted.
func (e *Engine) AfterCompact(name string) string {
	cfg := e.cfg()
	d := filepath.Join(e.Home, "workers", name)
	cur, _ := e.Registry.Lookup(name, true)
	isRemote := isRemoteWorker(cur)

	out := []string{cfg.Tr(
		fmt.Sprintf("[curia] 你（worker %s）的上下文刚被压缩。摘要可能不全甚至是空的；下面是磁盘上的记录，以它为准。", name),
		fmt.Sprintf("[curia] Your context (worker %s) was just compacted. The summary may be incomplete or even empty; below is what is on disk, and it is authoritative.", name),
	)}

	if isRemote {
		rhome := strings.TrimSpace(cur.String("remote_home"))
		if rhome == "" {
			rec := strings.TrimSpace(cur.String("remote_curia_bin"))
			const suffix = "/.curia-remote/bin/curia"
			if strings.HasSuffix(rec, suffix) {
				rhome = strings.TrimSuffix(rec, suffix)
				if rhome == "" {
					rhome = "/"
				}
			}
		}
		if rhome == "" {
			rhome = "~"
		}
		rinit := filepath.Join(rhome, ".curia-remote", "workers", name, "initial.md")
		out = append(out, cfg.Tr(
			fmt.Sprintf("- 你的初始任务文件：%s；汇报命令：`%s report %s`", rinit, e.workerCuriaCmd(name, cur, false), name),
			fmt.Sprintf("- Your initial task file: %s; report command: `%s report %s`", rinit, e.workerCuriaCmd(name, cur, false), name),
		))
	} else {
		out = append(out, cfg.Tr(
			fmt.Sprintf("- 你的任务书：%s；规则：%s；完整往来：`%s log %s`",
				filepath.Join(d, "task.md"), filepath.Join(d, "prompt.md"), e.hookCmd(), name),
			fmt.Sprintf("- Your task: %s; your rules: %s; all the messages: `%s log %s`",
				filepath.Join(d, "task.md"), filepath.Join(d, "prompt.md"), e.hookCmd(), name),
		))
	}

	reg, _ := e.Registry.Read()
	nowSec := float64(e.now().Unix())
	var mine []delegationMark
	for _, m := range e.delegationsBy(name) {
		_, active := reg.Workers[m.Name]
		if active || nowSec-m.Since < 86400 {
			mine = append(mine, m)
			if len(mine) >= 6 {
				break
			}
		}
	}
	if len(mine) > 0 {
		out = append(out, "", cfg.Tr("你委托出去的（最新在前）：", "What you delegated (newest first):"))
	}
	for _, m := range mine {
		w := reg.Workers[m.Name]
		state := cfg.Tr("已结束并关闭", "finished and closed")
		if w != nil {
			state = w.String("status")
		}
		line := cfg.Tr(fmt.Sprintf("- %s（%s，%s）", m.Name, m.Label, state), fmt.Sprintf("- %s (%s, %s)", m.Name, m.Label, state))
		if ts, _, body, ok := e.finalReport(m.Name, m.LogStart); ok {
			when := ts
			if len(ts) >= 16 {
				when = ts[5:16]
			}
			trimmed := truncateRunes(strings.TrimSpace(body), 1000)
			out = append(out,
				line+cfg.Tr(fmt.Sprintf("，%s 的最终汇报：", when), fmt.Sprintf("; its final report of %s:", when)),
				"  "+strings.ReplaceAll(trimmed, "\n", "\n  "),
			)
		} else if w != nil {
			if isRemote {
				out = append(out, line+cfg.Tr("，还没交最终汇报", "; no final report yet"))
			} else {
				out = append(out, line+cfg.Tr(
					fmt.Sprintf("，还没交最终汇报；结果到了用 `%s wait %s` 取（后台跑）", e.hookCmd(), m.Name),
					fmt.Sprintf("; no final report yet; get it with `%s wait %s` (in the background)", e.hookCmd(), m.Name),
				))
			}
		} else {
			if isRemote {
				out = append(out, line+cfg.Tr("，没有最终汇报", "; no final report"))
			} else {
				out = append(out, line+cfg.Tr(
					fmt.Sprintf("，没有最终汇报；它说过的见 `%s log %s`", e.hookCmd(), m.Name),
					fmt.Sprintf("; no final report; what it said is in `%s log %s`", e.hookCmd(), m.Name),
				))
			}
		}
	}

	var talk []logEntry
	for _, en := range e.readLog(name) {
		if strings.HasSuffix(en.Header, "worker→secretary") || strings.HasSuffix(en.Header, "secretary→worker") {
			talk = append(talk, en)
		}
	}
	if len(talk) > 4 {
		talk = talk[len(talk)-4:]
	}
	if len(talk) > 0 {
		out = append(out, "", cfg.Tr("最近的往来（最新在后）：", "The latest messages (newest last):"))
		for _, en := range talk {
			out = append(out, fmt.Sprintf("=== %s\n%s", en.Header, truncateRunes(strings.TrimSpace(en.Body), 500)))
		}
	}
	return truncateRunes(strings.Join(out, "\n"), 9500)
}

func (e *Engine) finishLater(name string) {
	_ = e.spawnDetachedHook([]string{"hook", "agent-finish", name}, nil)
}

func (e *Engine) spawnDetachedHook(args []string, extraEnv map[string]string) error {
	if e.SpawnDetachedHookFn != nil {
		return e.SpawnDetachedHookFn(args, extraEnv)
	}
	cmd := exec.Command(e.SelfBin, args...)
	env := append(os.Environ(), "CURIA_HOME="+e.Home)
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

// ---------- tmux & process inspection helpers ----------

func (e *Engine) tmuxArgs(args ...string) []string {
	cfg := e.cfg()
	if cfg.TmuxSocket != "" {
		return append([]string{"-L", cfg.TmuxSocket}, args...)
	}
	return args
}

func (e *Engine) tmuxOut(args ...string) (string, error) {
	cmd := exec.Command("tmux", e.tmuxArgs(args...)...)
	out, err := cmd.Output()
	return string(out), err
}

func (e *Engine) tmuxCmd(args ...string) error {
	return exec.Command("tmux", e.tmuxArgs(args...)...).Run()
}

func (e *Engine) hasSession(sess string) bool {
	if sess == "" {
		return false
	}
	return e.tmuxCmd("has-session", "-t", "="+sess) == nil
}

func (e *Engine) secretaryPane(sess string) string {
	// Use printable '|' delimiter (tmux 3.7+ sanitizes literal '\t' in -F format output to '_').
	out, err := e.tmuxOut("list-panes", "-t", "="+sess+":secretary", "-F", "#{pane_id}|#{@curia-role}|#{@curia_role}|#{pane_index}")
	if err != nil {
		return ""
	}
	type plainPane struct {
		idx int
		id  string
	}
	var plain []plainPane
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 4 {
			continue
		}
		id, idxStr := parts[0], parts[3]
		role := parts[1]
		if role == "" {
			role = parts[2]
		}
		if role == "secretary" {
			return id
		}
		if role == "" {
			if n, err := strconv.Atoi(idxStr); err == nil {
				plain = append(plain, plainPane{idx: n, id: id})
			}
		}
	}
	sort.Slice(plain, func(i, j int) bool { return plain[i].idx < plain[j].idx })
	if len(plain) > 0 {
		return plain[0].id
	}
	return ""
}

func (e *Engine) inSecretaryPane(sess string) bool {
	if e.InSecretaryPaneFn != nil {
		return e.InSecretaryPaneFn(sess)
	}
	pane := e.getenv("TMUX_PANE")
	if pane == "" || !e.hasSession(sess) {
		return false
	}
	return e.secretaryPane(sess) == pane
}

func (e *Engine) userWatching(window string) bool {
	if e.UserWatchingFn != nil {
		return e.UserWatchingFn(window)
	}
	if window == "" {
		return false
	}
	out, err := e.tmuxOut("list-clients", "-t", "="+e.cfg().TmuxSession, "-F", "#{window_id}")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == window {
			return true
		}
	}
	return false
}

func (e *Engine) aliveWindows() map[string]bool {
	if e.AliveWindowsFn != nil {
		return e.AliveWindowsFn()
	}
	out, err := e.tmuxOut("list-windows", "-t", "="+e.cfg().TmuxSession, "-F", "#{window_id}")
	res := make(map[string]bool)
	if err != nil {
		return res
	}
	for _, line := range strings.Split(out, "\n") {
		if w := strings.TrimSpace(line); w != "" {
			res[w] = true
		}
	}
	return res
}

func (e *Engine) paneText(target string) string {
	if e.PaneTextFn != nil {
		return e.PaneTextFn(target)
	}
	if target == "" {
		return ""
	}
	out, err := e.tmuxOut("capture-pane", "-p", "-J", "-t", target)
	if err != nil {
		return ""
	}
	return out
}

func (e *Engine) sendText(name string, w registry.Worker, text, by string) (string, error) {
	if e.SendTextFn != nil {
		return e.SendTextFn(name, w, text, by)
	}
	cfg := e.cfg()
	var head string
	switch by {
	case "secretary":
		head = cfg.Tr("[curia] 秘书转来的消息（不是用户在你窗口里打的字）：",
			"[curia] A message passed on by the secretary (not the user typing in your window):")
	case "curia":
		head = cfg.Tr("[curia] curia 发来的系统消息（不是用户在你窗口里打的字）：",
			"[curia] A notice from curia itself (not the user typing in your window):")
	default:
		head = cfg.Tr(fmt.Sprintf("[curia] 委托你的 worker %s 发来的消息（不是用户在你窗口里打的字）：", by),
			fmt.Sprintf("[curia] A message from %s, the worker that delegated to you (not the user typing in your window):", by))
	}
	full := head + "\n" + text
	if isAgyWorker(w) && cfg.AgyWorkerEventsEnabled() && e.agyWorkerWatchRules(name) {
		src := "system"
		if by == "secretary" {
			src = "secretary"
		} else if by != "curia" {
			src = "worker:" + by
		}
		e.RecordEvent(full, umb.MessageKind, "", name, src)
		e.appendLog(name, by+"→worker", text)
		return "queued", nil
	}
	pane := firstNonEmpty(w.String("pane_id"), w.String("window"))
	if pane == "" {
		return "", fmt.Errorf("worker %s has no tmux pane target", name)
	}
	bufName := fmt.Sprintf("curia-hook-%d-%d", os.Getpid(), time.Now().UnixNano())
	sock := w.String("tmux_socket")
	prefix := []string{}
	if sock != "" {
		prefix = []string{"-L", sock}
	} else if cfg.TmuxSocket != "" {
		prefix = []string{"-L", cfg.TmuxSocket}
	}
	loadCmd := exec.Command("tmux", append(append([]string(nil), prefix...), "load-buffer", "-b", bufName, "-")...)
	loadCmd.Stdin = strings.NewReader(full)
	if out, err := loadCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("tmux load-buffer: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	pasteCmd := exec.Command("tmux", append(append([]string(nil), prefix...), "paste-buffer", "-p", "-d", "-b", bufName, "-t", pane)...)
	if out, err := pasteCmd.CombinedOutput(); err != nil {
		_ = exec.Command("tmux", append(append([]string(nil), prefix...), "delete-buffer", "-b", bufName)...).Run()
		return "", fmt.Errorf("tmux paste-buffer: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	e.sleep(500 * time.Millisecond)
	enterCmd := exec.Command("tmux", append(append([]string(nil), prefix...), "send-keys", "-t", pane, "Enter")...)
	if out, err := enterCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("tmux send-keys: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	e.appendLog(name, by+"→worker", text)
	return "pasted", nil
}

func (e *Engine) secretaryAlive() bool {
	if e.SecretaryAliveFn != nil {
		return e.SecretaryAliveFn()
	}
	if e.currentRun() > 0 {
		return true
	}
	if strings.EqualFold(e.cfg().SecretaryAgent, "agy") {
		st := e.ReadAgySecretaryState()
		if pid := intField(st, "run_pid"); pid > 0 && ProcessAlive(pid, "") {
			return true
		}
		if e.WatcherArmed("", "") {
			return true
		}
	}
	// Claude secretary: check watch.pid or secretary pane existence.
	if b, err := os.ReadFile(filepath.Join(e.Home, WatchPIDFile)); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 && ProcessAlive(pid, "") {
			return true
		}
	}
	return false
}

func (e *Engine) currentRun() int {
	b, err := os.ReadFile(filepath.Join(e.Home, "run.pid"))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 || !ProcessAlive(pid, "") {
		return 0
	}
	return pid
}

func (e *Engine) ensureReminderChecker() string {
	if e.EnsureReminderCheckFn != nil {
		return e.EnsureReminderCheckFn()
	}
	// Reminder checking is handled natively by Go Daemon / lifecycle; hooks never fail if absent.
	return ""
}

// ProcessStat reads (state, startTicks) from /proc/<pid>/stat on Linux.
func ProcessStat(pid int) (state string, startTicks string, ok bool) {
	if pid <= 0 {
		return "", "", false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", "", false
	}
	raw := string(b)
	idx := strings.LastIndex(raw, ")")
	if idx < 0 || idx+2 >= len(raw) {
		return "", "", false
	}
	fields := strings.Fields(raw[idx+2:])
	if len(fields) < 20 {
		return "", "", false
	}
	return fields[0], fields[19], true
}

// ProcessAlive checks whether pid is alive (non-zombie) and optionally matches procStart ticks.
func ProcessAlive(pid int, procStart string) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && err != syscall.EPERM {
		return false
	}
	if st, start, ok := ProcessStat(pid); ok {
		if st == "Z" {
			return false
		}
		if procStart != "" && start != procStart {
			return false
		}
	}
	return true
}

func jsonReply(v any) Result {
	if v == nil {
		return Result{Known: true}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return Result{Known: true}
	}
	return Result{Known: true, Stdout: string(b) + "\n"}
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.%d.%s.tmp", filepath.Base(path), os.Getpid(), hex.EncodeToString(rnd[:])))
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func asStr(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func intField(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case string:
		i, _ := strconv.Atoi(strings.TrimSpace(n))
		return i
	default:
		return 0
	}
}

func floatField(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f
	default:
		return 0
	}
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	if b, ok := m[key].(bool); ok {
		return b
	}
	return false
}

func configBool(cfg *config.Config, key string, def bool) bool {
	if cfg == nil || cfg.Raw == nil {
		return def
	}
	v, ok := cfg.Raw[key]
	if !ok || v == nil {
		return def
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		low := strings.ToLower(strings.TrimSpace(b))
		if low == "false" || low == "0" || low == "off" || low == "no" {
			return false
		}
		if low == "true" || low == "1" || low == "on" || low == "yes" {
			return true
		}
	case float64:
		return b != 0
	}
	return def
}

func configInt(cfg *config.Config, key string, def int) int {
	if cfg == nil || cfg.Raw == nil {
		return def
	}
	v, ok := cfg.Raw[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case float64:
		if n < 0 {
			return 0
		}
		return int(n)
	case int:
		if n < 0 {
			return 0
		}
		return n
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			if i < 0 {
				return 0
			}
			return i
		}
	}
	return def
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '/' || r == '.' || r == '_' || r == '-' || r == '+' || r == ':' || r == '=') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func readAllLimit(r io.Reader, limit int64) []byte {
	if r == nil {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(r, limit))
	return b
}
