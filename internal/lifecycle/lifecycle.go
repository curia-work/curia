package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
)

var (
	EveryRe      = regexp.MustCompile(`^([1-9]\d*)([mhd])$`)
	ReminderIDRe = regexp.MustCompile(`^r\d+$`)
)

// Clock provides injectable time for deterministic unit tests.
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// RealClock returns a Clock backed by time.Now.
func RealClock() Clock { return realClock{} }

// Reminder matches the schema in $CURIA_HOME/reminders.json.
type Reminder struct {
	ID        string `json:"id"`
	Due       string `json:"due"`
	Target    string `json:"target"`
	Text      string `json:"text"`
	Every     string `json:"every,omitempty"`
	Cron      string `json:"cron,omitempty"`
	Status    string `json:"status,omitempty"` // "", "pending", "open", "done", "cancelled"
	CreatedAt string `json:"created_at,omitempty"`
	LastFired string `json:"last_fired,omitempty"`
}

// ParseDurationSpec parses relative reminder specs like "5m", "2h", "1d" (and "30s").
func ParseDurationSpec(s string) (time.Duration, bool) {
	s = strings.TrimSpace(strings.ToLower(s))
	if m := EveryRe.FindStringSubmatch(s); len(m) == 3 {
		n, _ := strconv.Atoi(m[1])
		switch m[2] {
		case "m":
			return time.Duration(n) * time.Minute, true
		case "h":
			return time.Duration(n) * time.Hour, true
		case "d":
			return time.Duration(n) * 24 * time.Hour, true
		}
	}
	if strings.HasPrefix(s, "+") {
		if d, err := time.ParseDuration(strings.TrimPrefix(s, "+")); err == nil && d > 0 {
			return d, true
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d, true
	}
	return 0, false
}

// ParseWhen resolves a `when` string (relative like "10m", "2h", "1d", ISO8601, "YYYY-MM-DD HH:MM", or "HH:MM")
// relative to `now`.
func ParseWhen(when string, now time.Time) (time.Time, error) {
	raw := strings.TrimSpace(when)
	if raw == "" {
		return time.Time{}, errors.New("when is required")
	}
	if d, ok := ParseDurationSpec(raw); ok {
		return now.Add(d).UTC(), nil
	}
	layouts := []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, raw, now.Location()); err == nil {
			return t.UTC(), nil
		}
	}
	if t, err := time.ParseInLocation("15:04", raw, now.Location()); err == nil {
		cand := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
		if !cand.After(now) {
			cand = cand.Add(24 * time.Hour)
		}
		return cand.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid reminder time %q", when)
}

// ReminderStore manages $CURIA_HOME/reminders.json atomically.
type ReminderStore struct {
	Home  string
	Clock Clock
	mu    sync.Mutex
}

// NewReminderStore creates a ReminderStore for home.
func NewReminderStore(home string, clk Clock) *ReminderStore {
	if clk == nil {
		clk = RealClock()
	}
	return &ReminderStore{Home: home, Clock: clk}
}

func (s *ReminderStore) path() string {
	return filepath.Join(s.Home, "reminders.json")
}

// ListAll returns all reminders (including non-open).
func (s *ReminderStore) ListAll() ([]Reminder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

// ListOpen returns all active/pending reminders.
func (s *ReminderStore) ListOpen() ([]Reminder, error) {
	all, err := s.ListAll()
	if err != nil {
		return nil, err
	}
	out := make([]Reminder, 0, len(all))
	for _, r := range all {
		if isOpenReminder(r) {
			out = append(out, r)
		}
	}
	return out, nil
}

func isOpenReminder(r Reminder) bool {
	return r.Status == "" || r.Status == "pending" || r.Status == "open"
}

func (s *ReminderStore) loadLocked() ([]Reminder, error) {
	data, err := os.ReadFile(s.path())
	if err != nil {
		if os.IsNotExist(err) {
			return []Reminder{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return []Reminder{}, nil
	}
	var items []Reminder
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, err
	}
	if items == nil {
		items = []Reminder{}
	}
	return items, nil
}

func (s *ReminderStore) saveLocked(items []Reminder) error {
	if err := os.MkdirAll(s.Home, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := filepath.Join(s.Home, fmt.Sprintf(".reminders.%d.tmp", time.Now().UnixNano()))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Add creates and persists a new reminder.
func (s *ReminderStore) Add(when, target, text, every, cronExpr string) (Reminder, []Reminder, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Reminder{}, nil, errors.New("reminder text is required")
	}
	target = strings.TrimSpace(target)
	if target == "" {
		target = "secretary"
	}
	every = strings.TrimSpace(every)
	cronExpr = strings.TrimSpace(cronExpr)
	if every != "" && cronExpr != "" {
		return Reminder{}, nil, errors.New("every and cron are mutually exclusive")
	}
	if every != "" && !EveryRe.MatchString(every) {
		return Reminder{}, nil, fmt.Errorf("invalid every interval %q (expected ^[1-9]\\d*[mhd]$)", every)
	}
	now := s.Clock.Now()
	var dueTime time.Time
	var err error
	if cronExpr != "" {
		spec, cerr := ParseCron(cronExpr)
		if cerr != nil {
			return Reminder{}, nil, cerr
		}
		cronExpr = spec.Expr
		if strings.TrimSpace(when) != "" {
			dueTime, err = ParseWhen(when, now)
			if err != nil {
				return Reminder{}, nil, err
			}
		} else {
			dueTime, err = spec.NextAfter(now)
			if err != nil {
				return Reminder{}, nil, err
			}
		}
	} else {
		dueTime, err = ParseWhen(when, now)
		if err != nil {
			return Reminder{}, nil, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	items, err := s.loadLocked()
	if err != nil {
		return Reminder{}, nil, err
	}
	maxID := 0
	for _, it := range items {
		if strings.HasPrefix(it.ID, "r") {
			if n, err := strconv.Atoi(it.ID[1:]); err == nil && n > maxID {
				maxID = n
			}
		}
	}
	rem := Reminder{
		ID:        fmt.Sprintf("r%d", maxID+1),
		Due:       dueTime.UTC().Format(time.RFC3339),
		Target:    target,
		Text:      text,
		Every:     every,
		Cron:      cronExpr,
		Status:    "pending",
		CreatedAt: now.UTC().Format(time.RFC3339),
	}
	items = append(items, rem)
	if err := s.saveLocked(items); err != nil {
		return Reminder{}, nil, err
	}
	open := make([]Reminder, 0, len(items))
	for _, it := range items {
		if isOpenReminder(it) {
			open = append(open, it)
		}
	}
	return rem, open, nil
}

// Cancel removes or marks a reminder cancelled.
func (s *ReminderStore) Cancel(id string, allowLegacy bool) ([]Reminder, error) {
	id = strings.TrimSpace(id)
	if !allowLegacy && !ReminderIDRe.MatchString(id) {
		return nil, fmt.Errorf("invalid reminder id: %q", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	items, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	found := false
	next := make([]Reminder, 0, len(items))
	for _, it := range items {
		if it.ID == id && isOpenReminder(it) {
			found = true
			continue
		}
		next = append(next, it)
	}
	if !found {
		return nil, os.ErrNotExist
	}
	if err := s.saveLocked(next); err != nil {
		return nil, err
	}
	open := make([]Reminder, 0, len(next))
	for _, it := range next {
		if isOpenReminder(it) {
			open = append(open, it)
		}
	}
	return open, nil
}

// Move updates the due time of an open reminder atomically.
func (s *ReminderStore) Move(id, newDue string) (Reminder, error) {
	id = strings.TrimSpace(id)
	if !ReminderIDRe.MatchString(id) {
		return Reminder{}, fmt.Errorf("invalid reminder id: %q", id)
	}
	dueTime, err := ParseWhen(newDue, s.Clock.Now())
	if err != nil {
		return Reminder{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	items, err := s.loadLocked()
	if err != nil {
		return Reminder{}, err
	}
	for i := range items {
		if items[i].ID == id && isOpenReminder(items[i]) {
			items[i].Due = dueTime.UTC().Format(time.RFC3339)
			if err := s.saveLocked(items); err != nil {
				return Reminder{}, err
			}
			return items[i], nil
		}
	}
	return Reminder{}, os.ErrNotExist
}

// ---------- In-Process Lifecycle Scheduler ----------

// LivenessChecker optionally checks whether a worker's underlying session/window is still alive.
type LivenessChecker func(name string, worker registry.Worker) bool

// WindowStatus describes the liveness state of a worker's local or remote tmux window/server.
type WindowStatus string

const (
	WindowStatusAlive      WindowStatus = "alive"
	WindowStatusGone       WindowStatus = "window_gone"
	WindowStatusServerDown WindowStatus = "tmux_server_down"
	WindowStatusPaneDead   WindowStatus = "pane_dead"
	WindowStatusUnknown    WindowStatus = "unknown"

	DefaultStartingStallThreshold = 3 * time.Minute
	DefaultStartingCheckInterval  = 4 * time.Second
	DefaultStallThreshold         = 20 * time.Minute
	DefaultWrapupThreshold        = 30 * time.Minute
)

// WindowCheckResult captures the detailed result of probing a local or remote worker's tmux window.
type WindowCheckResult struct {
	Status WindowStatus
	Host   string // empty for local worker, remote host alias otherwise
	Window string // tmux window or pane target that was checked
	Detail string // optional diagnostic detail (e.g. "no server running")
}

// WindowLivenessChecker probes whether a local or remote worker's tmux window (and its tmux server)
// is still alive. Returning WindowStatusGone or WindowStatusServerDown for an active worker
// (STARTING / PROGRESS / WORKING / RUNNING) immediately emits a high-priority secretary alert.
type WindowLivenessChecker func(name string, worker registry.Worker) WindowCheckResult

// BatchWindowLivenessChecker probes all active workers in a single tick with ctx so implementations
// can share one `tmux list-windows -a` query across N workers and cancel immediately on Stop().
type BatchWindowLivenessChecker func(ctx context.Context, workers map[string]registry.Worker) map[string]WindowCheckResult

// WindowAlert records an emitted window-vanished or tmux-server-down alert from a Tick.
type WindowAlert struct {
	Worker string
	Status string
	Host   string
	Window string
	Reason WindowStatus
	Detail string
}

// IsActiveWorkerStatus reports whether a worker status represents an active execution state
// whose tmux window disappearing is an abnormal failure (including STARTING and PROGRESS).
func IsActiveWorkerStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "STARTING", "PROGRESS", "WORKING", "RUNNING":
		return true
	default:
		return false
	}
}

// ParseTmuxWindowCheckOutput classifies the result of a local or remote `tmux list-windows` /
// `list-panes` probe against targetWindow, distinguishing a disappeared window from a crashed
// or unreachable tmux server.
func ParseTmuxWindowCheckOutput(listOutput, errText, targetWindow, host string) WindowCheckResult {
	res := WindowCheckResult{
		Status: WindowStatusUnknown,
		Host:   strings.TrimSpace(host),
		Window: strings.TrimSpace(targetWindow),
	}
	errLow := strings.ToLower(strings.TrimSpace(errText))
	if errLow != "" {
		res.Detail = strings.TrimSpace(errText)
		if strings.Contains(errLow, "no server running") ||
			strings.Contains(errLow, "lost server") ||
			strings.Contains(errLow, "failed to connect to server") ||
			strings.Contains(errLow, "connection refused") ||
			strings.Contains(errLow, "no such file or directory") ||
			strings.Contains(errLow, "tmux control stream disconnected") ||
			strings.Contains(errLow, "server exited") {
			res.Status = WindowStatusServerDown
			return res
		}
		if strings.Contains(errLow, "can't find window") ||
			strings.Contains(errLow, "can't find pane") ||
			strings.Contains(errLow, "can't find session") {
			res.Status = WindowStatusGone
			return res
		}
		return res
	}
	target := res.Window
	if target == "" {
		res.Status = WindowStatusUnknown
		return res
	}
	for _, line := range strings.Split(listOutput, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line == target {
			res.Status = WindowStatusAlive
			return res
		}
		pipeParts := strings.Split(line, "|")
		if len(pipeParts) >= 2 && strings.TrimSpace(pipeParts[0]) == target {
			// Optional extended format: #{window_id}|#{window_name}|#{pane_dead}|#{pane_dead_status}
			if len(pipeParts) >= 3 && strings.TrimSpace(pipeParts[2]) == "1" {
				res.Status = WindowStatusPaneDead
				exitCode := ""
				if len(pipeParts) >= 4 {
					exitCode = strings.TrimSpace(pipeParts[3])
				}
				if exitCode != "" {
					res.Detail = fmt.Sprintf("pane exited with status %s", exitCode)
				} else {
					res.Detail = "pane exited"
				}
				return res
			}
			res.Status = WindowStatusAlive
			return res
		}
		for _, tok := range strings.FieldsFunc(line, func(r rune) bool { return r == '|' || r == ' ' || r == '\t' }) {
			if tok == target {
				res.Status = WindowStatusAlive
				return res
			}
		}
	}
	res.Status = WindowStatusGone
	res.Detail = fmt.Sprintf("window %s not found in tmux server", target)
	return res
}

// EventCallback is invoked whenever the scheduler emits a lifecycle event or mutates reminders.
type EventCallback func(eventType string, payload map[string]any)

// SchedulerOptions configures the embedded lifecycle scheduler goroutine.
type SchedulerOptions struct {
	Home                     string
	Clock                    Clock
	UMB                      *umb.Store
	Registry                 *registry.Store
	Reminders                *ReminderStore
	LivenessCheck            LivenessChecker
	WindowLivenessCheck      WindowLivenessChecker
	BatchWindowLivenessCheck BatchWindowLivenessChecker
	DialogCheck              func(ctx context.Context)
	OnEvent                  EventCallback
	CheckInterval            time.Duration // default 15s (or next due reminder if sooner)
	StartingCheckInterval    time.Duration // default 4s when any STARTING worker exists
	StartingStallThreshold   time.Duration // default 3m for STARTING workers (when StallThreshold > 0 or explicitly set)
	StallThreshold           time.Duration // default 20m for PROGRESS/WORKING/RUNNING (0 disables stall alerts)
	WrapupThreshold          time.Duration // default 30m (0 disables auto-wrapup alerts)
}

// TickSummary reports what happened during one deterministic scheduler tick.
type TickSummary struct {
	FiredReminders []string
	StalledWorkers []string
	DeadWorkers    []string
	WrapupWorkers  []string
	WindowAlerts   []WindowAlert
}

// Scheduler replaces the standalone Python `curia lifecycle` process with a single
// lightweight goroutine inside Go `curia daemon`.
type Scheduler struct {
	home                     string
	clock                    Clock
	umb                      *umb.Store
	reg                      *registry.Store
	reminders                *ReminderStore
	livenessCheck            LivenessChecker
	windowLivenessCheck      WindowLivenessChecker
	batchWindowLivenessCheck BatchWindowLivenessChecker
	dialogCheck              func(ctx context.Context)
	onEvent                  EventCallback
	checkInterval            time.Duration
	startingCheckInterval    time.Duration
	startingStallThreshold   time.Duration
	stallThreshold           time.Duration
	wrapupThreshold          time.Duration

	mu            sync.Mutex
	started       bool
	stopped       bool
	alertedStall  map[string]string // worker -> last_report_at/started_at key
	alertedDead   map[string]string // worker -> window/started_at key
	alertedWrapup map[string]string // worker -> last_report_at key
	wakeCh        chan struct{}
	cancel        context.CancelFunc
	wg            sync.WaitGroup
}

// NewScheduler creates a new embedded lifecycle Scheduler.
func NewScheduler(opts SchedulerOptions) *Scheduler {
	clk := opts.Clock
	if clk == nil {
		clk = RealClock()
	}
	rem := opts.Reminders
	if rem == nil {
		rem = NewReminderStore(opts.Home, clk)
	}
	reg := opts.Registry
	if reg == nil {
		reg = registry.New(opts.Home)
	}
	checkIv := opts.CheckInterval
	if checkIv <= 0 {
		checkIv = 15 * time.Second
	}
	startingCheckIv := opts.StartingCheckInterval
	if startingCheckIv <= 0 {
		startingCheckIv = DefaultStartingCheckInterval
	}
	startingStall := opts.StartingStallThreshold
	if startingStall <= 0 && opts.StallThreshold > 0 {
		startingStall = DefaultStartingStallThreshold
		if opts.StallThreshold < startingStall {
			startingStall = opts.StallThreshold
		}
	}
	return &Scheduler{
		home:                     opts.Home,
		clock:                    clk,
		umb:                      opts.UMB,
		reg:                      reg,
		reminders:                rem,
		livenessCheck:            opts.LivenessCheck,
		windowLivenessCheck:      opts.WindowLivenessCheck,
		batchWindowLivenessCheck: opts.BatchWindowLivenessCheck,
		dialogCheck:              opts.DialogCheck,
		onEvent:                  opts.OnEvent,
		checkInterval:            checkIv,
		startingCheckInterval:    startingCheckIv,
		startingStallThreshold:   startingStall,
		stallThreshold:           opts.StallThreshold,
		wrapupThreshold:          opts.WrapupThreshold,
		alertedStall:             map[string]string{},
		alertedDead:              map[string]string{},
		alertedWrapup:            map[string]string{},
		wakeCh:                   make(chan struct{}, 1),
	}
}

// Reminders returns the underlying ReminderStore.
func (s *Scheduler) Reminders() *ReminderStore {
	return s.reminders
}

// Wake notifies the running scheduler goroutine to recompute its next sleep duration
// immediately (e.g. after a new reminder is added).
func (s *Scheduler) Wake() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// Start launches the lifecycle goroutine. Calling Start more than once is a no-op.
func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	if s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	s.started = true
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go s.loop(runCtx)
}

// Stop halts the lifecycle goroutine and waits for it to exit cleanly.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	cancel := s.cancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

func (s *Scheduler) loop(ctx context.Context) {
	defer s.wg.Done()
	for {
		s.TickContext(ctx)
		if ctx.Err() != nil {
			return
		}
		wait := s.nextWaitDuration()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (s *Scheduler) nextWaitDuration() time.Duration {
	now := s.clock.Now()
	wait := s.checkInterval
	if s.startingCheckInterval > 0 && s.startingCheckInterval < wait && s.hasStartingWorker() {
		wait = s.startingCheckInterval
	}
	open, err := s.reminders.ListOpen()
	if err == nil {
		for _, r := range open {
			due, perr := time.Parse(time.RFC3339, r.Due)
			if perr != nil {
				continue
			}
			d := due.Sub(now)
			if d <= 0 {
				return 50 * time.Millisecond
			}
			if d < wait {
				wait = d
			}
		}
	}
	if wait < 50*time.Millisecond {
		wait = 50 * time.Millisecond
	}
	return wait
}

func (s *Scheduler) hasStartingWorker() bool {
	if s.reg == nil {
		return false
	}
	reg, err := s.reg.Read()
	if err != nil || reg == nil {
		return false
	}
	for _, w := range reg.Workers {
		if strings.EqualFold(strings.TrimSpace(w.String("status")), "STARTING") {
			return true
		}
	}
	return false
}

// Tick runs one deterministic evaluation pass (reminders + stall/dead/wrapup checks)
// using the injected Clock. Safe to call directly in unit tests.
func (s *Scheduler) Tick() TickSummary {
	return s.TickContext(context.Background())
}

// TickContext runs one evaluation pass using ctx for cancellable liveness probes.
func (s *Scheduler) TickContext(ctx context.Context) TickSummary {
	if ctx == nil {
		ctx = context.Background()
	}
	now := s.clock.Now().UTC()
	var sum TickSummary
	sum.FiredReminders = s.checkReminders(now)
	stalled, dead, wrapup, winAlerts := s.checkWorkers(ctx, now)
	sum.StalledWorkers = stalled
	sum.DeadWorkers = dead
	sum.WrapupWorkers = wrapup
	sum.WindowAlerts = winAlerts
	if s.dialogCheck != nil && ctx.Err() == nil {
		s.dialogCheck(ctx)
	}
	return sum
}

func (s *Scheduler) checkReminders(now time.Time) []string {
	s.reminders.mu.Lock()
	items, err := s.reminders.loadLocked()
	if err != nil || len(items) == 0 {
		s.reminders.mu.Unlock()
		return nil
	}

	var fired []Reminder
	changed := false
	for i := range items {
		r := &items[i]
		if !isOpenReminder(*r) {
			continue
		}
		due, perr := time.Parse(time.RFC3339, r.Due)
		if perr != nil {
			continue
		}
		if due.After(now) {
			continue
		}

		// Reminder is due!
		fired = append(fired, *r)
		r.LastFired = now.Format(time.RFC3339)
		changed = true

		if r.Every != "" {
			if d, ok := ParseDurationSpec(r.Every); ok && d > 0 {
				nextDue := due.Add(d)
				for !nextDue.After(now) {
					nextDue = nextDue.Add(d)
				}
				r.Due = nextDue.UTC().Format(time.RFC3339)
			} else {
				r.Status = "done"
			}
		} else if r.Cron != "" {
			if spec, cerr := ParseCron(r.Cron); cerr == nil {
				if nextDue, nerr := spec.NextAfter(now); nerr == nil {
					r.Due = nextDue.UTC().Format(time.RFC3339)
				} else {
					r.Status = "done"
				}
			} else {
				r.Status = "done"
			}
		} else {
			r.Status = "done"
		}
	}
	if changed {
		_ = s.reminders.saveLocked(items)
	}
	s.reminders.mu.Unlock()

	if len(fired) == 0 {
		return nil
	}

	cfg := config.Load(s.home)
	firedIDs := make([]string, 0, len(fired))
	for _, r := range fired {
		firedIDs = append(firedIDs, r.ID)
		target := r.Target
		if target == "" {
			target = "secretary"
		}
		umbTarget := target
		if target != "secretary" && !strings.HasPrefix(target, "worker:") {
			umbTarget = "worker:" + target
		}
		var body string
		if cfg.IsZh() {
			body = fmt.Sprintf("[定时任务 %s] %s", r.ID, r.Text)
		} else {
			body = fmt.Sprintf("[reminder %s] %s", r.ID, r.Text)
		}
		if s.umb != nil {
			_, _, _ = s.umb.Publish(body, umb.PublishOptions{
				Source:     "system:lifecycle",
				Target:     umbTarget,
				Kind:       "notice",
				Subtype:    "reminder",
				Priority:   "normal",
				WakePolicy: "immediate",
				Key:        fmt.Sprintf("reminder:%s:%s", r.ID, r.LastFired),
				Ring:       true,
			})
		}
		if s.onEvent != nil {
			s.onEvent("reminder.fired", map[string]any{
				"id":     r.ID,
				"target": target,
				"text":   r.Text,
				"at":     now.Format(time.RFC3339),
			})
		}
	}
	return firedIDs
}

func (s *Scheduler) checkWorkers(ctx context.Context, now time.Time) (stalled, dead, wrapup []string, winAlerts []WindowAlert) {
	if s.reg == nil {
		return nil, nil, nil, nil
	}
	if s.stallThreshold <= 0 && s.startingStallThreshold <= 0 && s.wrapupThreshold <= 0 && s.livenessCheck == nil && s.windowLivenessCheck == nil && s.batchWindowLivenessCheck == nil {
		return nil, nil, nil, nil
	}
	reg, err := s.reg.Read()
	if err != nil || len(reg.Workers) == 0 {
		return nil, nil, nil, nil
	}

	cfg := config.Load(s.home)
	names := make([]string, 0, len(reg.Workers))
	activeWorkers := make(map[string]registry.Worker)
	for n, w := range reg.Workers {
		names = append(names, n)
		if IsActiveWorkerStatus(w.String("status")) {
			activeWorkers[n] = w
		}
	}
	sort.Strings(names)

	// Run all external liveness probes OUTSIDE s.mu so Scheduler.Stop() is never blocked
	// and so a single tick reuses one batch tmux query across all active workers!
	var windowResults map[string]WindowCheckResult
	if len(activeWorkers) > 0 {
		if s.batchWindowLivenessCheck != nil {
			windowResults = s.batchWindowLivenessCheck(ctx, activeWorkers)
		} else if s.windowLivenessCheck != nil {
			windowResults = make(map[string]WindowCheckResult, len(activeWorkers))
			for _, n := range names {
				if w, ok := activeWorkers[n]; ok {
					if ctx.Err() != nil {
						return nil, nil, nil, nil
					}
					windowResults[n] = s.windowLivenessCheck(n, w)
				}
			}
		}
	}
	var legacyAlive map[string]bool
	if s.livenessCheck != nil {
		legacyAlive = make(map[string]bool, len(names))
		for _, n := range names {
			w := reg.Workers[n]
			st := strings.ToUpper(w.String("status"))
			if st == "SHELVED" || st == "CLOSED" || st == "ARCHIVED" {
				continue
			}
			if ctx.Err() != nil {
				return nil, nil, nil, nil
			}
			legacyAlive[n] = s.livenessCheck(n, w)
		}
	}

	type pendingAlert struct {
		subtype  string
		key      string
		text     string
		kind     string
		priority string
		extra    map[string]any
	}
	var toEmit []pendingAlert

	s.mu.Lock()
	for _, name := range names {
		w := reg.Workers[name]
		status := strings.ToUpper(w.String("status"))
		if status == "SHELVED" || status == "CLOSED" || status == "ARCHIVED" {
			delete(s.alertedStall, name)
			delete(s.alertedDead, name)
			delete(s.alertedWrapup, name)
			continue
		}

		refTS, refTime, okTS := latestWorkerActivityTime(w)

		// 1a. Active worker (STARTING / PROGRESS / WORKING / RUNNING) local & remote tmux window/server check.
		if res, hasRes := windowResults[name]; hasRes {
			host := strings.TrimSpace(res.Host)
			if host == "" {
				host = strings.TrimSpace(w.String("host"))
			}
			win := strings.TrimSpace(res.Window)
			if win == "" {
				win = strings.TrimSpace(w.String("window"))
			}
			switch res.Status {
			case WindowStatusGone, WindowStatusServerDown, WindowStatusPaneDead:
				key := fmt.Sprintf("%s|%s|%s|%s|%s", host, win, w.String("started_at"), res.Status, res.Detail)
				if s.alertedDead[name] != key {
					s.alertedDead[name] = key
					dead = append(dead, name)
					alert := WindowAlert{
						Worker: name,
						Status: status,
						Host:   host,
						Window: win,
						Reason: res.Status,
						Detail: res.Detail,
					}
					winAlerts = append(winAlerts, alert)
					subtype, msg := formatWindowAlertMessage(cfg, alert)
					toEmit = append(toEmit, pendingAlert{
						subtype:  subtype,
						key:      "win:" + name + ":" + key,
						text:     msg,
						kind:     "error",
						priority: "urgent",
						extra: map[string]any{
							"worker": name,
							"status": status,
							"host":   host,
							"remote": host != "",
							"window": win,
							"reason": string(res.Status),
							"detail": res.Detail,
						},
					})
				}
				continue
			case WindowStatusAlive:
				delete(s.alertedDead, name)
			}
		}

		// 1b. Legacy boolean LivenessCheck fallback
		if alive, hasLegacy := legacyAlive[name]; hasLegacy {
			if !alive {
				key := w.String("window") + "|" + w.String("started_at")
				if s.alertedDead[name] != key {
					s.alertedDead[name] = key
					dead = append(dead, name)
					msg := cfg.Tr(
						fmt.Sprintf("[curia watchdog] worker %s 进程或窗口已断开/退出，请检查或唤醒。", name),
						fmt.Sprintf("[curia watchdog] worker %s process/window exited unexpectedly; check or wake.", name),
					)
					toEmit = append(toEmit, pendingAlert{
						subtype:  "watchdog",
						key:      "dead:" + name + ":" + key,
						text:     msg,
						priority: "normal",
					})
				}
				continue
			}
			delete(s.alertedDead, name)
		}

		// 2. Stall detection: STARTING uses shorter startingStallThreshold (default 3m),
		// while PROGRESS / WORKING / RUNNING use stallThreshold (default 20m).
		effectiveStall := s.stallThreshold
		if status == "STARTING" && s.startingStallThreshold > 0 {
			effectiveStall = s.startingStallThreshold
		}
		if effectiveStall > 0 && okTS && IsActiveWorkerStatus(status) {
			if now.Sub(refTime) >= effectiveStall {
				key := status + "|" + refTS
				if s.alertedStall[name] != key {
					s.alertedStall[name] = key
					stalled = append(stalled, name)
					mins := int(now.Sub(refTime).Minutes())
					var msg string
					kind := "error"
					priority := "normal"
					subtype := "stall"
					host := strings.TrimSpace(w.String("host"))
					hostTag := ""
					if host != "" {
						hostTag = fmt.Sprintf(" (host=%s)", host)
					}
					if status == "STARTING" {
						subtype = "starting_stall"
						priority = "urgent"
						msg = cfg.Tr(
							fmt.Sprintf("[curia 异常] worker %s%s 处于 STARTING 状态已 %d 分钟无任何进展，可能卡在启动/确认框或远端失联，请立即检查（curia peek %s）。", name, hostTag, mins, name),
							fmt.Sprintf("[curia error] worker %s%s has been stuck in STARTING for %d min with no progress; check startup/dialog or remote connection (`curia peek %s`).", name, hostTag, mins, name),
						)
					} else {
						msg = cfg.Tr(
							fmt.Sprintf("[卡死] worker %s%s 已 %d 分钟无进展汇报（状态 %s），可能已停滞或卡在确认框。", name, hostTag, mins, status),
							fmt.Sprintf("[stall] worker %s%s has been stuck for %d min without report (status %s).", name, hostTag, mins, status),
						)
					}
					toEmit = append(toEmit, pendingAlert{
						subtype:  subtype,
						key:      "stall:" + name + ":" + key,
						text:     msg,
						kind:     kind,
						priority: priority,
						extra: map[string]any{
							"worker": name,
							"status": status,
							"host":   host,
							"remote": host != "",
							"mins":   mins,
						},
					})
				}
			}
		} else {
			delete(s.alertedStall, name)
		}

		// 3. Auto-wrapup reminder for DONE / WAITING workers sitting idle too long
		if s.wrapupThreshold > 0 && okTS && (status == "DONE" || status == "WAITING") {
			if now.Sub(refTime) >= s.wrapupThreshold {
				key := status + "|" + refTS
				if s.alertedWrapup[name] != key {
					s.alertedWrapup[name] = key
					wrapup = append(wrapup, name)
					mins := int(now.Sub(refTime).Minutes())
					msg := cfg.Tr(
						fmt.Sprintf("[闲置] worker %s 已处于 %s 状态 %d 分钟，如需收尾可 shelve 或 close。", name, status, mins),
						fmt.Sprintf("[idle] worker %s has been %s for %d min; consider shelving or closing.", name, status, mins),
					)
					toEmit = append(toEmit, pendingAlert{
						subtype:  "wrapup",
						key:      "wrapup:" + name + ":" + key,
						text:     msg,
						priority: "normal",
					})
				}
			}
		} else {
			delete(s.alertedWrapup, name)
		}
	}
	s.mu.Unlock()

	for _, a := range toEmit {
		s.emitAlertWithPayload(a.subtype, a.key, a.text, a.kind, a.priority, a.extra)
	}
	return stalled, dead, wrapup, winAlerts
}

func formatWindowAlertMessage(cfg *config.Config, a WindowAlert) (subtype, msg string) {
	winLabel := a.Window
	if winLabel == "" {
		winLabel = "-"
	}
	detailSuffix := ""
	if a.Detail != "" {
		detailSuffix = " (" + a.Detail + ")"
	}
	if a.Reason == WindowStatusServerDown {
		subtype = "tmux_server_down"
		if a.Host != "" {
			msg = cfg.Tr(
				fmt.Sprintf("[curia 异常] 远端主机 %s 的 tmux server 已宕掉/断开，worker %s（状态 %s，窗口 %s）已失联%s，请立即检查或重新派发。", a.Host, a.Worker, a.Status, winLabel, detailSuffix),
				fmt.Sprintf("[curia error] remote tmux server on host %s is down/unreachable; worker %s (status %s, window %s) lost%s.", a.Host, a.Worker, a.Status, winLabel, detailSuffix),
			)
		} else {
			msg = cfg.Tr(
				fmt.Sprintf("[curia 异常] 本地 tmux server 已宕掉/断开，worker %s（状态 %s，窗口 %s）已失联%s，请立即检查。", a.Worker, a.Status, winLabel, detailSuffix),
				fmt.Sprintf("[curia error] local tmux server is down/unreachable; worker %s (status %s, window %s) lost%s.", a.Worker, a.Status, winLabel, detailSuffix),
			)
		}
		return subtype, msg
	}
	if a.Reason == WindowStatusPaneDead {
		subtype = "pane_dead"
		if a.Host != "" {
			msg = cfg.Tr(
				fmt.Sprintf("[curia 异常] 远端 worker %s（host=%s，状态 %s）窗格 %s 进程已异常退出%s，请立即检查或重新派发。", a.Worker, a.Host, a.Status, winLabel, detailSuffix),
				fmt.Sprintf("[curia error] remote worker %s (host=%s, status %s) pane %s process exited abnormally%s.", a.Worker, a.Host, a.Status, winLabel, detailSuffix),
			)
		} else {
			msg = cfg.Tr(
				fmt.Sprintf("[curia 异常] 本地 worker %s（状态 %s）窗格 %s 进程已异常退出%s，请立即检查或重新派发。", a.Worker, a.Status, winLabel, detailSuffix),
				fmt.Sprintf("[curia error] local worker %s (status %s) pane %s process exited abnormally%s.", a.Worker, a.Status, winLabel, detailSuffix),
			)
		}
		return subtype, msg
	}
	subtype = "window_vanished"
	if a.Host != "" {
		msg = cfg.Tr(
			fmt.Sprintf("[curia 异常] 远端 worker %s（host=%s，状态 %s）对应 tmux 窗口 %s 已消失%s，请检查或重新派发。", a.Worker, a.Host, a.Status, winLabel, detailSuffix),
			fmt.Sprintf("[curia error] remote worker %s (host=%s, status %s) tmux window %s vanished%s.", a.Worker, a.Host, a.Status, winLabel, detailSuffix),
		)
	} else {
		msg = cfg.Tr(
			fmt.Sprintf("[curia 异常] 本地 worker %s（状态 %s）对应 tmux 窗口 %s 已消失%s，请检查或重新派发。", a.Worker, a.Status, winLabel, detailSuffix),
			fmt.Sprintf("[curia error] local worker %s (status %s) tmux window %s vanished%s.", a.Worker, a.Status, winLabel, detailSuffix),
		)
	}
	return subtype, msg
}

func (s *Scheduler) emitAlertWithPayload(subtype, key, text, kind, priority string, extra map[string]any) {
	if priority == "" {
		priority = "normal"
	}
	if kind == "" {
		kind = umb.AlertKind(text)
	}
	if s.umb != nil {
		_, _, _ = s.umb.Publish(text, umb.PublishOptions{
			Source:     "system:lifecycle",
			Target:     "secretary",
			Kind:       kind,
			Subtype:    subtype,
			Priority:   priority,
			WakePolicy: "immediate",
			Key:        key,
			Ring:       true,
		})
	}
	if s.onEvent != nil {
		payload := map[string]any{
			"subtype": subtype,
			"text":    text,
			"at":      s.clock.Now().UTC().Format(time.RFC3339),
		}
		for k, v := range extra {
			payload[k] = v
		}
		s.onEvent("lifecycle."+subtype, payload)
	}
}

func latestWorkerActivityTime(w registry.Worker) (string, time.Time, bool) {
	var bestRaw string
	var bestTime time.Time
	var ok bool
	for _, field := range []string{"last_report_at", "woken_at", "started_at"} {
		raw := strings.TrimSpace(w.String(field))
		if raw == "" {
			continue
		}
		t, parsed := parseFlexibleTime(raw)
		if !parsed {
			continue
		}
		if !ok || t.After(bestTime) {
			bestRaw = raw
			bestTime = t
			ok = true
		}
	}
	return bestRaw, bestTime, ok
}

func parseFlexibleTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
