package secretary

import (
	"bytes"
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
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/statusline"
	"github.com/curia-work/curia/internal/tui"
	"github.com/curia-work/curia/internal/umb"
	"github.com/curia-work/curia/internal/util"
	"github.com/curia-work/curia/internal/worker"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

const (
	CheckerStateFile              = "reminders-checker.json"
	CheckerLockFile               = "reminders-checker.lock"
	CheckerSupervisorLock         = "reminders-supervisor.lock"
	DNDFile                       = "dnd"
	IdleNudgesFile                = "idle-nudges.json"
	StaleFile                     = "stale.json"
	StaleDueFile                  = "stale-due"
	ReminderCheckSecs             = 15
	StartingFastPollSecs          = 4
	CheckerStaleSecs              = 5 * ReminderCheckSecs
	StaleCheckInterval            = 5 * time.Minute
	PluginTickInterval            = 60 * time.Second
	DefaultStartingStallThreshold = 3 * time.Minute
	DefaultStallThreshold         = 20 * time.Minute
	DefaultWrapupThreshold        = 30 * time.Minute
	DefaultTrustDebounceWindow    = 15 * time.Second
	DefaultTrustMaxAutoAttempts   = 2
)

var (
	mergedMRRe   = regexp.MustCompile(`See merge request:?\s*\S*?!(\d+)\b`)
	mrInItemRe   = regexp.MustCompile(`(?:^|[^A-Za-z0-9_!])[!！](\d+)\b`)
	mrWithRepoRe = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_./-])([A-Za-z0-9][A-Za-z0-9_.-]*(?:/[A-Za-z0-9_.-]+)*)\s*(?:的\s*)?(?:(?:MR|PR)\s*)?[!！](\d+)\b`)
	notARepoWord = map[string]bool{"mr": true, "pr": true, "merge": true, "request": true, "see": true}
)

// ---------- Watchdog Health & Status ----------

// WatchdogError tracks a single failing check inside the background checker loop.
type WatchdogError struct {
	Since string `json:"since"`
	Error string `json:"error"`
}

// CheckerHeartbeat mirrors `<home>/reminders-checker.json`.
type CheckerHeartbeat struct {
	PID       int                      `json:"pid"`
	RunPID    int                      `json:"run_pid"`
	UpdatedAt string                   `json:"updated_at"`
	Errors    map[string]WatchdogError `json:"errors"`
}

// WatchdogHealth survives transient disk/ENOSPC faults in memory and flushes queued alerts on recovery.
type WatchdogHealth struct {
	Home    string
	NowFn   func() time.Time
	AlertFn func(text string) error

	Errors  map[string]WatchdogError
	Pending map[string]string
}

// NewWatchdogHealth creates a WatchdogHealth tracker rooted at home.
func NewWatchdogHealth(home string) *WatchdogHealth {
	return &WatchdogHealth{
		Home:    home,
		NowFn:   time.Now,
		Errors:  map[string]WatchdogError{},
		Pending: map[string]string{},
	}
}

func (h *WatchdogHealth) nowISO() string {
	if h.NowFn != nil {
		return h.NowFn().Format(time.RFC3339)
	}
	return time.Now().Format(time.RFC3339)
}

// Check runs a named check function, recording failures or recovery transitions in memory.
func (h *WatchdogHealth) Check(name string, fn func() error) bool {
	if err := fn(); err != nil {
		errText := util.TruncateRunes(err.Error(), 800)
		if _, exists := h.Errors[name]; !exists {
			ts := h.nowISO()
			h.Errors[name] = WatchdogError{Since: ts, Error: errText}
			h.Pending[name] = fmt.Sprintf("[curia watchdog] %s failed at %s: %s. The checker is still running and retries every %ds.",
				name, ts, errText, ReminderCheckSecs)
		} else {
			e := h.Errors[name]
			e.Error = errText
			h.Errors[name] = e
		}
		return false
	}
	if prev, failed := h.Errors[name]; failed {
		delete(h.Errors, name)
		rec := fmt.Sprintf("[curia watchdog] %s recovered at %s (failed since %s).", name, h.nowISO(), prev.Since)
		if old := h.Pending[name]; old != "" {
			h.Pending[name] = old + "\n" + rec
		} else {
			h.Pending[name] = rec
		}
	}
	return true
}

// Publish writes the heartbeat JSON and flushes any pending fault/recovery alerts.
func (h *WatchdogHealth) Publish(runPID int) {
	h.Check("heartbeat", func() error {
		hb := CheckerHeartbeat{
			PID:       os.Getpid(),
			RunPID:    runPID,
			UpdatedAt: h.nowISO(),
			Errors:    h.Errors,
		}
		b, err := json.Marshal(hb)
		if err != nil {
			return err
		}
		return util.AtomicWriteFile(filepath.Join(h.Home, CheckerStateFile), append(b, '\n'), 0o600, 0o700)
	})
	alertFn := h.AlertFn
	if alertFn == nil {
		eng := hooks.NewEngine(h.Home)
		alertFn = func(text string) error {
			eng.RaiseAlert(text, "")
			return nil
		}
	}
	for name, text := range h.Pending {
		if err := alertFn(text); err == nil {
			if h.Pending[name] == text {
				delete(h.Pending, name)
			}
		}
	}
}

// CheckerRunning reports whether `reminders-checker.lock` is currently held by a live checker process.
func (c *Controller) CheckerRunning() bool {
	p := filepath.Join(c.Home, CheckerLockFile)
	if !fileExists(p) {
		return false
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	_ = os.Chmod(p, 0o600)
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	return false
}

// EnsureReminderChecker verifies or repairs ONLY the background checker (never touching secretary or workers).
func (c *Controller) EnsureReminderChecker() string {
	runPID := c.CurrentRunPID()
	if runPID == 0 {
		return "[curia watchdog] No live curia run: background checks are stopped; inspect before restarting."
	}
	supPath := filepath.Join(c.Home, CheckerSupervisorLock)
	sf, err := os.OpenFile(supPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Sprintf("[curia watchdog] Health check / repair failed: %v", err)
	}
	defer sf.Close()
	_ = os.Chmod(supPath, 0o600)
	if err := unix.Flock(int(sf.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return ""
	}
	defer func() { _ = unix.Flock(int(sf.Fd()), unix.LOCK_UN) }()

	if !c.CheckerRunning() {
		if err := c.detachLifecycleJob("reminders", runPID); err != nil {
			return fmt.Sprintf("[curia watchdog] Failed to restart background checker: %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if c.CheckerRunning() {
				return fmt.Sprintf("[curia watchdog] Background checker was stopped; restarted only it (run %d). Secretary and workers were left running.", runPID)
			}
			time.Sleep(50 * time.Millisecond)
		}
		return "[curia watchdog] Background checker restart did not acquire its lock; inspect lifecycle.log."
	}

	b, err := os.ReadFile(filepath.Join(c.Home, CheckerStateFile))
	if err != nil {
		return "[curia watchdog] Checker is running but its heartbeat is unavailable; inspect lifecycle.log."
	}
	var hb CheckerHeartbeat
	if json.Unmarshal(b, &hb) != nil {
		return "[curia watchdog] Checker is running but its heartbeat is corrupt; inspect lifecycle.log."
	}
	if len(hb.Errors) > 0 {
		eb, _ := json.Marshal(hb.Errors)
		return "[curia watchdog] Checker is retrying failed checks: " + string(eb)
	}
	if updated, err := time.Parse(time.RFC3339, hb.UpdatedAt); err == nil {
		if c.now().Sub(updated).Seconds() > CheckerStaleSecs {
			return "[curia watchdog] Checker holds its lock but its heartbeat is stale; inspect lifecycle.log (it was not killed)."
		}
	}
	if hb.RunPID != runPID {
		return "[curia watchdog] Previous checker is handing its lock over to the current run."
	}
	return ""
}

// WatchdogStatusSummary returns formatted status lines for `curia watchdog`.
func (c *Controller) WatchdogStatusSummary() string {
	cfg := c.cfg()
	runPID := c.CurrentRunPID()
	runStr := "none"
	if runPID > 0 {
		runStr = strconv.Itoa(runPID)
	}
	running := c.CheckerRunning()
	checkerStr := "STOPPED"
	if running {
		checkerStr = "running"
	}
	armed := statusline.WatchLockHeld(c.Home, "", "")
	if !armed && !strings.EqualFold(cfg.SecretaryAgent, "agy") {
		if b, err := os.ReadFile(filepath.Join(c.Home, "watch.pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && util.PIDAlive(pid) {
				armed = true
			}
		}
	}
	watchStr := "not armed (may be between turns)"
	if armed {
		watchStr = "armed"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "run: %s; checker: %s; alert watcher: %s\n", runStr, checkerStr, watchStr)

	if strings.EqualFold(cfg.SecretaryAgent, "agy") {
		unread := 0
		if st, err := umb.Open(c.Home); err == nil {
			_, _ = st.SyncFromLegacyEvents(c.Home, "secretary")
			if evs, err := st.ListEvents("secretary", []string{"new"}, 0, 200); err == nil {
				unread = len(evs)
			}
			_ = st.Close()
		}
		holdUntil := readHoldUntil(c.Home)
		holdStrZh := "（无）"
		holdStrEn := "(none)"
		if holdUntil > float64(c.now().Unix()) {
			ts := time.Unix(int64(holdUntil), 0).Format("15:04:05")
			holdStrZh = ts
			holdStrEn = ts
		}
		if cfg.IsZh() {
			armZh := "没挂上"
			if armed {
				armZh = "已挂上"
			}
			fmt.Fprintf(&b, "agy 事件队列：%d 条未读；监听%s；退避到 %s\n", unread, armZh, holdStrZh)
		} else {
			armEn := "NOT armed"
			if armed {
				armEn = "armed"
			}
			fmt.Fprintf(&b, "agy events: %d unread; watch %s; held until %s\n", unread, armEn, holdStrEn)
		}
	}

	if raw, err := os.ReadFile(filepath.Join(c.Home, CheckerStateFile)); err == nil {
		if s := strings.TrimSpace(string(raw)); s != "" {
			b.WriteString(s + "\n")
		}
	}
	return b.String()
}

func readHoldUntil(eventHome string) float64 {
	b, err := os.ReadFile(filepath.Join(eventHome, "events-hold.json"))
	if err != nil {
		return 0
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return 0
	}
	if v, ok := m["quiet_until"].(float64); ok {
		return v
	}
	return 0
}

// ---------- Watchdog Single Pass (for --once and lifecycle reminders loop) ----------

// WatchdogTickReport summarizes one pure-Go watchdog sweep.
type WatchdogTickReport struct {
	FiredReminders []string `json:"fired_reminders,omitempty"`
	StalledWorkers []string `json:"stalled_workers,omitempty"`
	WindowAlerts   int      `json:"window_alerts,omitempty"`
	AutoMutedTrust []string `json:"auto_muted_trust,omitempty"`
	StuckDialogs   []string `json:"stuck_dialogs,omitempty"`
	StaleAlerted   int      `json:"stale_alerted,omitempty"`
	IdleNudged     bool     `json:"idle_nudged,omitempty"`
}

// RunWatchdogOnce executes one deterministic watchdog pass reusing internal/lifecycle,
// internal/tui, internal/hooks, and internal/plugins.
func (c *Controller) RunWatchdogOnce(ctx context.Context) WatchdogTickReport {
	return c.runWatchdogOnce(ctx, true)
}

func (c *Controller) runWatchdogOnce(ctx context.Context, runPlugins bool) WatchdogTickReport {
	var rep WatchdogTickReport
	cfg := c.cfg()

	var umbStore *umb.Store
	if st, err := umb.Open(c.Home); err == nil {
		umbStore = st
		defer st.Close()
	}

	regStore := registry.New(c.Home)
	remStore := lifecycle.NewReminderStore(c.Home, nil)
	eng := hooks.NewEngine(c.Home)

	sched := lifecycle.NewScheduler(lifecycle.SchedulerOptions{
		Home:                   c.Home,
		Clock:                  controllerClock{c: c},
		UMB:                    umbStore,
		Registry:               regStore,
		Reminders:              remStore,
		StartingStallThreshold: DefaultStartingStallThreshold,
		StartingCheckInterval:  StartingFastPollSecs * time.Second,
		StallThreshold:         DefaultStallThreshold,
		WrapupThreshold:        DefaultWrapupThreshold,
		BatchWindowLivenessCheck: func(probeCtx context.Context, workers map[string]registry.Worker) map[string]lifecycle.WindowCheckResult {
			return c.probeWorkersWindowLiveness(probeCtx, cfg, workers)
		},
	})
	tickSum := sched.TickContext(ctx)
	rep.FiredReminders = tickSum.FiredReminders
	rep.StalledWorkers = tickSum.StalledWorkers
	rep.WindowAlerts = len(tickSum.WindowAlerts)

	// Check BOTH local and remote (--host) worker panes for own-workspace trust dialogs
	// (strict 100% exact dir match auto-accept) & stuck permission/mismatched trust dialogs.
	muted, stuck := c.CheckStuckDialogsContext(ctx, eng)
	rep.AutoMutedTrust = muted
	rep.StuckDialogs = stuck

	// Stale sweep if stale-due marker exists.
	if fileExists(filepath.Join(c.Home, StaleDueFile)) {
		rep.StaleAlerted = c.CheckStale(eng)
		_ = os.Remove(filepath.Join(c.Home, StaleDueFile))
	}

	// Idle nudges (respecting DND).
	if c.CheckIdleNudges(cfg, eng) {
		rep.IdleNudged = true
	}

	// External plugin watchdog ticks (isolated with circuit breaker).
	if runPlugins {
		if pm := c.pluginManager(); pm != nil {
			_ = pm.HookWatchdogTick(ctx, map[string]any{"home": c.Home})
		}
	}
	return rep
}

type controllerClock struct {
	c *Controller
}

func (cc controllerClock) Now() time.Time { return cc.c.now() }

func (c *Controller) trustDebounceWindow() time.Duration {
	if c.TrustDebounceWindow > 0 {
		return c.TrustDebounceWindow
	}
	return DefaultTrustDebounceWindow
}

func (c *Controller) trustMaxAttempts() int {
	if c.TrustMaxAutoAttempts > 0 {
		return c.TrustMaxAutoAttempts
	}
	return DefaultTrustMaxAutoAttempts
}

func (c *Controller) probeWorkersWindowLiveness(ctx context.Context, cfg *config.Config, workers map[string]registry.Worker) map[string]lifecycle.WindowCheckResult {
	out := make(map[string]lifecycle.WindowCheckResult, len(workers))
	var localNames []string
	var remoteNames []string
	for name, w := range workers {
		if strings.TrimSpace(w.String("window")) == "" {
			continue
		}
		if strings.TrimSpace(w.String("host")) != "" {
			remoteNames = append(remoteNames, name)
		} else {
			localNames = append(localNames, name)
		}
	}

	if len(localNames) > 0 {
		listOut, err := c.Tmux.Run("list-windows", "-a", "-F", "#{window_id}|#{window_name}|#{pane_dead}|#{pane_dead_status}")
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		for _, name := range localNames {
			w := workers[name]
			out[name] = lifecycle.ParseTmuxWindowCheckOutput(listOut, errText, w.String("window"), "")
		}
	}

	if len(remoteNames) > 0 {
		sort.Strings(remoteNames)
		// Cache remote list-windows per (host, remote_session) within a single tick.
		type remoteKey struct {
			host string
			sess string
		}
		type remoteListRes struct {
			out string
			err string
		}
		cache := map[remoteKey]remoteListRes{}
		for _, name := range remoteNames {
			if ctx != nil && ctx.Err() != nil {
				break
			}
			w := workers[name]
			host := strings.TrimSpace(w.String("host"))
			sess := strings.TrimSpace(w.String("remote_session"))
			rk := remoteKey{host: host, sess: sess}
			res, cached := cache[rk]
			if !cached {
				res.out, res.err = c.remoteListWindows(ctx, cfg, w)
				cache[rk] = res
			}
			out[name] = lifecycle.ParseTmuxWindowCheckOutput(res.out, res.err, w.String("window"), host)
		}
	}
	return out
}

func (c *Controller) dialRemoteWorker(ctx context.Context, cfg *config.Config, w registry.Worker) (*ssh.Client, func() error, worker.RemoteHostConfig, error) {
	lookup := strings.TrimSpace(w.String("host_alias"))
	if lookup == "" {
		lookup = strings.TrimSpace(w.String("host"))
	}
	hc, err := worker.ResolveRemoteHost(lookup, cfg)
	if err != nil {
		if t := strings.TrimSpace(w.String("host")); t != "" && t != lookup {
			hc, err = worker.ResolveRemoteHost(t, cfg)
		}
		if err != nil {
			return nil, nil, hc, err
		}
	}
	if rs := strings.TrimSpace(w.String("remote_session")); rs != "" {
		hc.TmuxSession = rs
	}
	opts := remote.DialOptions{SSHConfig: remote.LoadDefaultSSHConfig()}
	if hc.IdentityFile != "" {
		exp := remote.ExpandTilde(hc.IdentityFile, "")
		if raw, rerr := os.ReadFile(exp); rerr == nil {
			if signer, perr := ssh.ParsePrivateKey(raw); perr == nil {
				opts.ExtraAuthMethods = append(opts.ExtraAuthMethods, ssh.PublicKeys(signer))
			}
		}
	}
	target := hc.Target
	if hc.Port > 0 {
		if u, h, p, perr := remote.ParseTargetSpec(hc.Target); perr == nil && p == 0 {
			var b strings.Builder
			if u != "" {
				b.WriteString(u)
				b.WriteByte('@')
			}
			if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
				fmt.Fprintf(&b, "[%s]:%d", h, hc.Port)
			} else {
				fmt.Fprintf(&b, "%s:%d", h, hc.Port)
			}
			target = b.String()
		}
	}
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	bundle, _, derr := remote.DialSSH(dialCtx, target, opts)
	if derr != nil {
		return nil, nil, hc, derr
	}
	return bundle.Client, bundle.Close, hc, nil
}

func runWatchdogSSHCommand(ctx context.Context, client *ssh.Client, cmd string) (string, string) {
	sess, err := client.NewSession()
	if err != nil {
		return "", err.Error()
	}
	defer sess.Close()
	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr
	done := make(chan error, 1)
	go func() {
		done <- sess.Run(cmd)
	}()
	select {
	case <-ctx.Done():
		_ = sess.Close()
		<-done
		return stdout.String(), ctx.Err().Error()
	case runErr := <-done:
		if runErr != nil {
			errText := strings.TrimSpace(stderr.String())
			if errText == "" {
				errText = runErr.Error()
			}
			return stdout.String(), errText
		}
		return stdout.String(), ""
	}
}

func (c *Controller) remoteListWindows(ctx context.Context, cfg *config.Config, w registry.Worker) (string, string) {
	if c.RemoteListWindowsFn != nil {
		return c.RemoteListWindowsFn(ctx, w)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, closeFn, hc, err := c.dialRemoteWorker(ctx, cfg, w)
	if err != nil {
		return "", err.Error()
	}
	defer closeFn()
	opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := fmt.Sprintf("tmux list-windows -t =%s -F '#{window_id}|#{window_name}|#{pane_dead}|#{pane_dead_status}'", agents.ShellQuote(hc.TmuxSession))
	return runWatchdogSSHCommand(opCtx, client, cmd)
}

func (c *Controller) remoteCapturePane(ctx context.Context, cfg *config.Config, w registry.Worker, lines int) (string, error) {
	if c.RemoteCapturePaneFn != nil {
		return c.RemoteCapturePaneFn(ctx, w, lines)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	win := strings.TrimSpace(w.String("window"))
	if win == "" {
		return "", errors.New("remote worker has no window")
	}
	client, closeFn, _, err := c.dialRemoteWorker(ctx, cfg, w)
	if err != nil {
		return "", err
	}
	defer closeFn()
	opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	extra := ""
	if lines > 0 {
		extra = fmt.Sprintf(" -S -%d", lines)
	}
	out, errText := runWatchdogSSHCommand(opCtx, client, fmt.Sprintf("tmux capture-pane -p -J%s -t %s", extra, agents.ShellQuote(win)))
	if errText != "" {
		return out, errors.New(errText)
	}
	return out, nil
}

func (c *Controller) remoteSendKeys(ctx context.Context, cfg *config.Config, w registry.Worker, keys ...string) error {
	if c.RemoteSendKeysFn != nil {
		return c.RemoteSendKeysFn(ctx, w, keys...)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	win := strings.TrimSpace(w.String("window"))
	if win == "" || len(keys) == 0 {
		return nil
	}
	client, closeFn, _, err := c.dialRemoteWorker(ctx, cfg, w)
	if err != nil {
		return err
	}
	defer closeFn()
	opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	quoted := make([]string, len(keys))
	for i, k := range keys {
		quoted[i] = agents.ShellQuote(k)
	}
	_, errText := runWatchdogSSHCommand(opCtx, client, fmt.Sprintf("tmux send-keys -t %s %s", agents.ShellQuote(win), strings.Join(quoted, " ")))
	if errText != "" {
		return errors.New(errText)
	}
	return nil
}

// CheckStuckDialogs inspects active local and remote (--host) workers' tmux panes
// for startup workspace-trust dialogs (auto-accepting ONLY when the extracted path
// strictly matches `dir` in registry.json 100% after normalization) or stuck
// permission/mismatched trust prompts using internal/tui.Projector.
func (c *Controller) CheckStuckDialogs(eng *hooks.Engine) (autoMuted []string, stuck []string) {
	return c.CheckStuckDialogsContext(context.Background(), eng)
}

// CheckStuckDialogsContext is the context-aware implementation of CheckStuckDialogs.
func (c *Controller) CheckStuckDialogsContext(ctx context.Context, eng *hooks.Engine) (autoMuted []string, stuck []string) {
	reg, err := registry.New(c.Home).Read()
	if err != nil || len(reg.Workers) == 0 {
		return nil, nil
	}
	alive := c.Tmux.AliveWindows()
	cfg := c.cfg()
	proj := tui.NewProjector()

	names := make([]string, 0, len(reg.Workers))
	for n := range reg.Workers {
		names = append(names, n)
	}
	sort.Strings(names)

	now := c.now()
	debounce := c.trustDebounceWindow()
	maxAttempts := c.trustMaxAttempts()

	for _, name := range names {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		w := reg.Workers[name]
		st := strings.ToUpper(strings.TrimSpace(w.String("status")))
		if st == "SHELVED" || st == "CLOSED" || st == "ARCHIVED" {
			continue
		}
		host := strings.TrimSpace(w.String("host"))
		isRemote := host != ""
		win := strings.TrimSpace(w.String("window"))
		if win == "" {
			continue
		}

		var screen string
		if isRemote {
			out, rerr := c.remoteCapturePane(ctx, cfg, w, 40)
			if rerr != nil {
				continue
			}
			screen = out
		} else {
			if !alive[win] {
				continue
			}
			target := strings.TrimSpace(w.String("pane_id"))
			if target == "" {
				target = win
			}
			screen = c.Tmux.CapturePane(target, -40)
		}
		if strings.TrimSpace(screen) == "" {
			continue
		}

		agent := w.String("agent")
		state := proj.Project(screen, agent)
		trustKey := name + "|" + host + "|" + win
		if state.PromptDialog == nil {
			// Clear trust attempt counters once dialog is gone.
			c.trustMu.Lock()
			delete(c.trustSentAt, trustKey)
			delete(c.trustAttempts, trustKey)
			c.trustMu.Unlock()
			continue
		}

		dlg := state.PromptDialog
		hostLabel := "local"
		hostTag := ""
		if isRemote {
			hostLabel = host
			hostTag = fmt.Sprintf(" (host=%s)", host)
		}

		if tui.IsWorkspaceTrustDialog(dlg) {
			trustPath := tui.ExtractDialogTrustPath(dlg)
			regDir := strings.TrimSpace(w.String("dir"))

			exactMatch := tui.ExactWorkspaceTrustPathMatch(trustPath, regDir, isRemote)
			keys, keysOK := tui.TrustConfirmKeys(agent, dlg, screen)
			if exactMatch && keysOK {
				c.trustMu.Lock()
				if c.trustSentAt == nil {
					c.trustSentAt = map[string]time.Time{}
				}
				if c.trustAttempts == nil {
					c.trustAttempts = map[string]int{}
				}
				lastSent := c.trustSentAt[trustKey]
				attempts := c.trustAttempts[trustKey]
				if !lastSent.IsZero() && now.Sub(lastSent) < debounce {
					// Debounced: already sent confirmation keys recently to this window.
					c.trustMu.Unlock()
					continue
				}
				if attempts >= maxAttempts {
					c.trustMu.Unlock()
					// Auto-confirm failed repeatedly; escalate to secretary rather than looping forever.
					detail := fmt.Sprintf("workspace trust dialog persisted after %d auto-confirm attempt(s): %s", attempts, trustPath)
					c.alertBlockedDialog(cfg, eng, name, hostTag, w, detail, "trust-stuck|"+name+"|"+trustPath)
					stuck = append(stuck, name)
					continue
				}
				c.trustSentAt[trustKey] = now
				c.trustAttempts[trustKey] = attempts + 1
				c.trustMu.Unlock()

				var sendErr error
				if isRemote {
					sendErr = c.remoteSendKeys(ctx, cfg, w, keys...)
				} else {
					target := strings.TrimSpace(w.String("pane_id"))
					if target == "" {
						target = win
					}
					sendErr = c.Tmux.SendKeys(target, keys...)
				}
				if sendErr == nil {
					c.appendLifecycleLog(fmt.Sprintf("[trust-auto] worker=%s host=%s window=%s agent=%s path=%q dir=%q keys=%v attempt=%d",
						name, hostLabel, win, agent, trustPath, regDir, keys, attempts+1))
					autoMuted = append(autoMuted, name)
					continue
				}
				c.appendLifecycleLog(fmt.Sprintf("[trust-send-error] worker=%s host=%s window=%s agent=%s path=%q err=%v",
					name, hostLabel, win, agent, trustPath, sendErr))
				detail := cfg.Tr(
					fmt.Sprintf("目录信任框自动确认发送按键失败（%v）", sendErr),
					fmt.Sprintf("workspace trust auto-confirm failed to send keys (%v)", sendErr),
				)
				alertKey := "trust-send-error|" + name + "|" + util.TruncateRunes(trustPath, 48)
				c.alertBlockedDialog(cfg, eng, name, hostTag, w, detail, alertKey)
				stuck = append(stuck, name)
				continue
			}

			// Security boundary reject: path did NOT 100% match registered dir, or "No" selected!
			reason := fmt.Sprintf("path=%q != registered dir=%q", trustPath, regDir)
			if exactMatch && !keysOK {
				reason = fmt.Sprintf("trust dialog has unsafe selection (path=%q)", trustPath)
			}
			c.appendLifecycleLog(fmt.Sprintf("[trust-reject] worker=%s host=%s window=%s agent=%s %s -> alerting secretary",
				name, hostLabel, win, agent, reason))
			detail := cfg.Tr(
				fmt.Sprintf("目录信任框未自动确认（%s）", reason),
				fmt.Sprintf("workspace trust dialog NOT auto-confirmed (%s)", reason),
			)
			alertKey := "trust-reject|" + name + "|" + util.TruncateRunes(trustPath+"|"+regDir, 64)
			c.alertBlockedDialog(cfg, eng, name, hostTag, w, detail, alertKey)
			stuck = append(stuck, name)
			continue
		}

		// Interactive confirmation/permission dialog (Bash / external write / credentials / choice):
		// NEVER auto-confirm; alert secretary immediately!
		detail := strings.TrimSpace(dlg.CommandOrDetail)
		if detail == "" {
			detail = strings.TrimSpace(dlg.Title)
		}
		if detail == "" {
			detail = dlg.Kind
		}
		alertKey := "screen|" + name + "|" + util.TruncateRunes(detail, 64)
		if c.alertBlockedDialog(cfg, eng, name, hostTag, w, detail, alertKey) {
			stuck = append(stuck, name)
		}
	}
	return autoMuted, stuck
}

func (c *Controller) alertBlockedDialog(cfg *config.Config, eng *hooks.Engine, name, hostTag string, w registry.Worker, detail, alertKey string) bool {
	if w.String("alerted_for") == alertKey {
		return false
	}
	_ = registry.New(c.Home).Update(func(r *registry.Registry) error {
		if rw := r.Workers[name]; rw != nil {
			if rw.String("status") != "WAITING_PERMISSION" {
				rw["status_before"] = rw.String("status")
			}
			rw["status"] = "WAITING_PERMISSION"
			rw["permission_source"] = "screen"
			rw["pending_ask"] = detail
			rw["alerted_for"] = alertKey
		}
		return nil
	})
	eng.RaiseAlert(cfg.Tr(
		fmt.Sprintf("[curia 异常] worker %s%s 窗口里卡在确认框上（未自动确认）：%s", name, hostTag, util.TruncateEllipsis(detail, 140)),
		fmt.Sprintf("[curia error] worker %s%s is waiting on a confirmation dialog in its window (not auto-confirmed): %s", name, hostTag, util.TruncateEllipsis(detail, 140)),
	), "")
	return true
}

// ---------- Lifecycle Jobs (`curia lifecycle shelve-all|wake-all|reminders`) ----------

// RunLifecycleJob runs one of the detached lifecycle jobs natively in Go.
func (c *Controller) RunLifecycleJob(ctx context.Context, job string, runPID int) error {
	c.appendLifecycleLog(fmt.Sprintf("=== %s (curia run %d)", job, runPID))
	defer c.appendLifecycleLog(fmt.Sprintf("=== %s done", job))

	switch job {
	case "reminders":
		return c.runRemindersLoop(ctx, runPID)
	case "shelve-all":
		return c.runShelveAll(runPID)
	case "wake-all":
		return c.runWakeAll(runPID)
	default:
		return fmt.Errorf("unknown lifecycle job %q (expected shelve-all|wake-all|reminders)", job)
	}
}

func (c *Controller) runRemindersLoop(ctx context.Context, runPID int) error {
	if runPID <= 0 {
		c.appendLifecycleLog("No run pid supplied; background checker was not started.")
		return nil
	}
	lf, err := acquireFlock(filepath.Join(c.Home, CheckerLockFile))
	if err != nil {
		return err
	}
	defer releaseFlock(lf)

	health := NewWatchdogHealth(c.Home)
	lastFull := time.Time{}
	lastStale := time.Time{}
	lastPlugin := time.Time{}
	eng := hooks.NewEngine(c.Home)

	for {
		if ctx.Err() != nil {
			return nil
		}
		if c.CurrentRunPID() != runPID {
			return nil
		}
		now := c.now()
		if lastFull.IsZero() || now.Sub(lastFull) >= ReminderCheckSecs*time.Second {
			health.Check("watchdog", func() error {
				c.runWatchdogOnce(ctx, false)
				return nil
			})
			lastFull = now
		} else {
			// Fast 4s pass for active/STARTING workers: detect trust/permission dialogs and vanished windows rapidly.
			health.Check("fast-guard", func() error {
				c.runWatchdogOnce(ctx, false)
				return nil
			})
		}
		if time.Since(lastStale) >= StaleCheckInterval || fileExists(filepath.Join(c.Home, StaleDueFile)) {
			if health.Check("stale items", func() error {
				c.CheckStale(eng)
				_ = os.Remove(filepath.Join(c.Home, StaleDueFile))
				return nil
			}) {
				lastStale = time.Now()
			}
		}
		if time.Since(lastPlugin) >= PluginTickInterval {
			if health.Check("plugins", func() error {
				if pm := c.pluginManager(); pm != nil {
					_ = pm.HookWatchdogTick(ctx, map[string]any{"home": c.Home})
				}
				return nil
			}) {
				lastPlugin = time.Now()
			}
		}
		health.Publish(runPID)

		sleepDur := c.nextRemindersSleep()
		timer := time.NewTimer(sleepDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func (c *Controller) nextRemindersSleep() time.Duration {
	if c.hasStartingWorker() {
		return StartingFastPollSecs * time.Second
	}
	return ReminderCheckSecs * time.Second
}

func (c *Controller) hasStartingWorker() bool {
	reg, err := registry.New(c.Home).Read()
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

func (c *Controller) runShelveAll(runPID int) error {
	lf, err := acquireFlock(filepath.Join(c.Home, "lifecycle.lock"))
	if err != nil {
		return err
	}
	defer releaseFlock(lf)

	if newer := c.CurrentRunPID(); newer > 0 && newer != runPID {
		c.appendLifecycleLog("secretary is back; leaving workers running")
		return nil
	}
	reg, err := registry.New(c.Home).Read()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(reg.Workers))
	for n, w := range reg.Workers {
		st := w.String("status")
		if st == "SHELVED" || st == "WAITING" {
			continue
		}
		if fileExists(filepath.Join(c.Home, "workers", n, "busy")) {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		cmd := exec.Command(c.SelfBin, "shelve", n)
		cmd.Env = mergeEnv(os.Environ(), map[string]string{"CURIA_HOME": c.Home})
		if out, err := cmd.CombinedOutput(); err != nil {
			c.appendLifecycleLog(fmt.Sprintf("shelve %s: %v (%s)", n, err, strings.TrimSpace(string(out))))
		} else {
			c.appendLifecycleLog(fmt.Sprintf("shelve %s: shelved", n))
		}
	}
	return nil
}

func (c *Controller) runWakeAll(runPID int) error {
	time.Sleep(3 * time.Second)
	lf, err := acquireFlock(filepath.Join(c.Home, "lifecycle.lock"))
	if err != nil {
		return err
	}
	defer releaseFlock(lf)

	if runPID > 0 && c.CurrentRunPID() != runPID {
		c.appendLifecycleLog("the secretary that started this is already gone; waking nothing")
		return nil
	}
	reg, err := registry.New(c.Home).Read()
	if err != nil {
		return err
	}
	var toWake []string
	for n, w := range reg.Workers {
		if w.String("status") == "SHELVED" && w.String("shelved_by") == "exit" {
			toWake = append(toWake, n)
		}
	}
	sort.Strings(toWake)
	var failed []string
	for _, n := range toWake {
		cmd := exec.Command(c.SelfBin, "wake", n)
		cmd.Env = mergeEnv(os.Environ(), map[string]string{"CURIA_HOME": c.Home})
		if out, err := cmd.CombinedOutput(); err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			failed = append(failed, fmt.Sprintf("- %s: %s", n, util.TruncateRunes(msg, 240)))
		}
	}
	if len(failed) > 0 {
		cfg := c.cfg()
		hooks.NewEngine(c.Home).RaiseAlert(
			cfg.Tr(
				"秘书启动时这些 worker 没能自动恢复（仍是搁置状态，可以再试 curia wake）：\n",
				"When the secretary started, these workers couldn't be brought back automatically (still shelved; curia wake can try again):\n",
			)+strings.Join(failed, "\n"),
			"",
		)
	}
	return nil
}

// ---------- DND & Idle Nudges ----------

// DNDStatus returns (enabled, sinceText).
func (c *Controller) DNDStatus() (bool, string) {
	b, err := os.ReadFile(filepath.Join(c.Home, DNDFile))
	if err != nil {
		return false, ""
	}
	return true, strings.TrimSpace(string(b))
}

// SetDND toggles `<home>/dnd` and returns the formatted status line.
func (c *Controller) SetDND(state string) (string, error) {
	p := filepath.Join(c.Home, DNDFile)
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "on":
		if err := util.AtomicWriteFile(p, []byte(c.nowISO()), 0o600, 0o700); err != nil {
			return "", err
		}
	case "off":
		_ = os.Remove(p)
	case "":
		// query only
	default:
		return "", fmt.Errorf("invalid dnd state %q (expected on or off)", state)
	}
	cfg := c.cfg()
	on, since := c.DNDStatus()
	if on {
		return cfg.Tr(fmt.Sprintf("别打扰：开（%s 起）", since), fmt.Sprintf("Do not disturb: on (since %s)", since)), nil
	}
	return cfg.Tr("别打扰：关", "Do not disturb: off"), nil
}

// CheckIdleNudges alerts an idle secretary when items wait on the user (respecting DND & pending alerts).
func (c *Controller) CheckIdleNudges(cfg *config.Config, eng *hooks.Engine) bool {
	if on, _ := c.DNDStatus(); on {
		return false
	}
	waits := configFloatSlice(cfg, "idle_ask_minutes")
	if len(waits) == 0 {
		return false
	}
	// Do not nudge if alerts/events are already queued.
	if strings.EqualFold(cfg.SecretaryAgent, "agy") {
		if st, err := umb.Open(c.Home); err == nil {
			evs, _ := st.ListEvents("secretary", []string{"new"}, 0, 1)
			_ = st.Close()
			if len(evs) > 0 {
				return false
			}
		}
	} else {
		if matches, _ := filepath.Glob(filepath.Join(c.Home, "alerts", "*.txt")); len(matches) > 0 {
			return false
		}
	}

	idleMins, ok := c.secretaryIdleMinutes(cfg)
	if !ok {
		return false
	}

	qStore := queue.NewStore(c.Home)
	var itemNums []int
	seenNums := map[int]bool{}
	if snap, err := qStore.LoadQueue(); err == nil {
		for _, it := range append(snap.Doing, snap.Todo...) {
			if it.Num != nil && !seenNums[*it.Num] {
				seenNums[*it.Num] = true
				itemNums = append(itemNums, *it.Num)
			}
		}
	}
	if nSnap, err := qStore.LoadNotices(); err == nil {
		for _, it := range nSnap.Open {
			if it.Num != nil && !seenNums[*it.Num] {
				seenNums[*it.Num] = true
				itemNums = append(itemNums, *it.Num)
			}
		}
	}
	sort.Ints(itemNums)
	if len(itemNums) == 0 {
		return false
	}

	var state struct {
		Items []int `json:"items"`
		Sent  int   `json:"sent"`
	}
	if b, err := os.ReadFile(filepath.Join(c.Home, IdleNudgesFile)); err == nil {
		_ = json.Unmarshal(b, &state)
	}
	oldSet := map[int]bool{}
	for _, n := range state.Items {
		oldSet[n] = true
	}
	for _, n := range itemNums {
		if !oldSet[n] {
			state.Sent = 0
			break
		}
	}
	if state.Sent >= len(waits) || idleMins < waits[state.Sent] {
		return false
	}

	nextState := map[string]any{"items": itemNums, "sent": state.Sent + 1}
	if b, err := json.Marshal(nextState); err == nil {
		_ = util.AtomicWriteFile(filepath.Join(c.Home, IdleNudgesFile), b, 0o600, 0o700)
	}
	tags := make([]string, len(itemNums))
	for i, n := range itemNums {
		tags[i] = fmt.Sprintf("#%d", n)
	}
	last := state.Sent+1 >= len(waits)
	tailZh, tailEn := "", ""
	if last {
		tailZh = "用户再不回应就不再叫你了，等用户说话。"
		tailEn = " If the user still doesn't answer, you won't be woken again until they speak."
	}
	eng.RaiseAlert(cfg.Tr(
		fmt.Sprintf("[闲置] 窗口闲置 %g 分钟，还有 %d 件要用户处理（%s）。用文字问，一条消息只问一件。%s",
			waits[state.Sent], len(itemNums), strings.Join(tags, " "), tailZh),
		fmt.Sprintf("[idle] The window has been idle %g minutes, with %d items for the user (%s). Ask in text, one per message.%s",
			waits[state.Sent], len(itemNums), strings.Join(tags, " "), tailEn),
	), "")
	return true
}

func (c *Controller) secretaryIdleMinutes(cfg *config.Config) (float64, bool) {
	if strings.EqualFold(cfg.SecretaryAgent, "agy") {
		st := c.ReadAgySecretaryState()
		if st.PID <= 0 || !util.PIDAlive(st.PID) || st.Status != "idle" || st.UpdatedAt <= 0 {
			return 0, false
		}
		return (float64(c.now().UnixNano())/1e9 - st.UpdatedAt) / 60.0, true
	}
	return 0, false
}

func configFloatSlice(cfg *config.Config, key string) []float64 {
	if cfg == nil || cfg.Raw == nil {
		return nil
	}
	arr, ok := cfg.Raw[key].([]any)
	if !ok {
		return nil
	}
	out := make([]float64, 0, len(arr))
	for _, v := range arr {
		if f, ok := v.(float64); ok && f > 0 {
			out = append(out, f)
		}
	}
	return out
}

// ---------- Stale Sweep (`curia stale`) ----------

// StaleReason describes one mechanical staleness signal.
type StaleReason struct {
	Key    string
	Reason string
}

// StaleFinding describes one open queue or notice item that may be out of date.
type StaleFinding struct {
	Where   string // "queue" or "notice"
	Num     int
	Tag     string
	Text    string
	Reasons []StaleReason
}

type workerPlace struct {
	Dir    string
	Closed string // empty if active in registry
}

// StaleItems scans open queue (todo/doing) and open notice items for stale signals:
// closed worker, merged MRs in local git checkouts, or waiting >= stale_days.
func (c *Controller) StaleItems() []StaleFinding {
	cfg := c.cfg()
	qStore := queue.NewStore(c.Home)
	places := c.workerPlaces()
	staleDays := configIntDefault(cfg, "stale_days", 0)
	gitCache := map[string]map[int]map[string]bool{}

	type candidate struct {
		where   string
		num     int
		tag     string
		text    string
		section string
		askedAt *string
	}
	var cands []candidate
	if snap, err := qStore.LoadQueue(); err == nil {
		for _, it := range snap.Todo {
			if it.Num != nil {
				tag := ""
				if it.Worker != nil {
					tag = *it.Worker
				}
				cands = append(cands, candidate{"queue", *it.Num, tag, it.Text, "todo", it.AskedAt})
			}
		}
		for _, it := range snap.Doing {
			if it.Num != nil {
				tag := ""
				if it.Worker != nil {
					tag = *it.Worker
				}
				cands = append(cands, candidate{"queue", *it.Num, tag, it.Text, "doing", it.AskedAt})
			}
		}
	}
	if nSnap, err := qStore.LoadNotices(); err == nil {
		for _, it := range nSnap.Open {
			if it.Num != nil {
				tag := ""
				if it.Worker != nil {
					tag = *it.Worker
				}
				cands = append(cands, candidate{"notice", *it.Num, tag, it.Text, "todo", nil})
			}
		}
	}

	var findings []StaleFinding
	for _, cd := range cands {
		var reasons []StaleReason
		var wp workerPlace
		if cd.tag != "" {
			wp = places[cd.tag]
		}
		if wp.Closed != "" && !c.itemAddedAfter(qStore, cd.num, wp.Closed) {
			dateStr := wp.Closed
			if len(dateStr) > 10 {
				dateStr = dateStr[:10]
			}
			reasons = append(reasons, StaleReason{
				Key: "closed",
				Reason: cfg.Tr(
					fmt.Sprintf("标的 worker %s 已关闭（%s 归档）", cd.tag, dateStr),
					fmt.Sprintf("the worker it names, %s, is closed (archived %s)", cd.tag, dateStr),
				),
			})
		}

		named := mrsInText(cd.text)
		allMRs := allMRNumbers(cd.text, named)
		if len(allMRs) > 0 && wp.Dir != "" && allNamed(allMRs, named) {
			merged := mergedMRsInDir(wp.Dir, gitCache)
			allMerged := true
			repoSet := map[string]bool{}
			for _, m := range allMRs {
				repo := named[m]
				repoSet[repo] = true
				if !merged[m][repo] {
					allMerged = false
					break
				}
			}
			if allMerged {
				mrLabels := make([]string, len(allMRs))
				mrKeys := make([]string, len(allMRs))
				for i, m := range allMRs {
					mrLabels[i] = fmt.Sprintf("!%d", m)
					mrKeys[i] = strconv.Itoa(m)
				}
				repos := make([]string, 0, len(repoSet))
				for r := range repoSet {
					repos = append(repos, r)
				}
				sort.Strings(repos)
				reasons = append(reasons, StaleReason{
					Key: "merged:" + strings.Join(mrKeys, ","),
					Reason: cfg.Tr(
						fmt.Sprintf("提到的 %s 都已合入（%s）", strings.Join(mrLabels, "、"), strings.Join(repos, "、")),
						fmt.Sprintf("%s, all it names, are merged (%s)", strings.Join(mrLabels, ", "), strings.Join(repos, ", ")),
					),
				})
			}
		}

		if staleDays > 0 {
			num := cd.num
			age := qStore.ItemAgeDays(&num, cd.section, cd.askedAt)
			if age >= staleDays {
				reasons = append(reasons, StaleReason{
					Key: fmt.Sprintf("age:%d", age/staleDays),
					Reason: cfg.Tr(
						fmt.Sprintf("放了 %d 天", age),
						fmt.Sprintf("waiting %d days", age),
					),
				})
			}
		}

		if len(reasons) > 0 {
			findings = append(findings, StaleFinding{
				Where:   cd.where,
				Num:     cd.num,
				Tag:     cd.tag,
				Text:    cd.text,
				Reasons: reasons,
			})
		}
	}
	return findings
}

// FormatStaleLines formats StaleFindings for terminal display or alert body.
func FormatStaleLines(cfg *config.Config, found []StaleFinding) []string {
	lines := make([]string, 0, len(found))
	for _, f := range found {
		whereLabel := cfg.Tr("决策队列", "queue")
		if f.Where == "notice" {
			whereLabel = cfg.Tr("待办事项", "to-do")
		}
		tag := ""
		if f.Tag != "" {
			tag = fmt.Sprintf("[%s] ", f.Tag)
		}
		whyParts := make([]string, len(f.Reasons))
		for i, r := range f.Reasons {
			whyParts[i] = r.Reason
		}
		sep := cfg.Tr("；", "; ")
		colon := cfg.Tr("：", ": ")
		body := util.TruncateEllipsis(strings.Join(strings.Fields(f.Text), " "), 70)
		lines = append(lines, fmt.Sprintf("- %s #%d %s%s%s%s", whereLabel, f.Num, tag, body, colon, strings.Join(whyParts, sep)))
	}
	return lines
}

// CheckStale records newly discovered stale reasons and read-only disk hygiene findings
// in stale.json and raises one consolidated alert (never deletes any user files).
func (c *Controller) CheckStale(eng *hooks.Engine) int {
	found := c.StaleItems()
	hygiene := c.CheckDiskHygiene()
	path := filepath.Join(c.Home, StaleFile)
	told := map[string][]string{}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &told)
	}
	var fresh []StaleFinding
	keep := map[string][]string{}
	for _, f := range found {
		k := fmt.Sprintf("%s:%d", f.Where, f.Num)
		prevSet := map[string]bool{}
		for _, r := range told[k] {
			prevSet[r] = true
		}
		var newReasons []StaleReason
		for _, r := range f.Reasons {
			if !prevSet[r.Key] {
				newReasons = append(newReasons, r)
			}
			prevSet[r.Key] = true
		}
		if len(newReasons) > 0 {
			nf := f
			nf.Reasons = newReasons
			fresh = append(fresh, nf)
		}
		merged := make([]string, 0, len(prevSet))
		for rk := range prevSet {
			merged = append(merged, rk)
		}
		sort.Strings(merged)
		keep[k] = merged
	}

	var freshDisk []DiskHygieneFinding
	if hygiene != nil {
		for _, df := range hygiene.Findings {
			k := fmt.Sprintf("disk:%s:%s", df.Category, df.Name)
			reasonKey := df.Category
			prevSet := map[string]bool{}
			for _, r := range told[k] {
				prevSet[r] = true
			}
			if !prevSet[reasonKey] {
				freshDisk = append(freshDisk, df)
				prevSet[reasonKey] = true
			}
			merged := make([]string, 0, len(prevSet))
			for rk := range prevSet {
				merged = append(merged, rk)
			}
			sort.Strings(merged)
			keep[k] = merged
		}
	}

	if b, err := json.MarshalIndent(keep, "", " "); err == nil {
		_ = util.AtomicWriteFile(path, append(b, '\n'), 0o600, 0o700)
	}
	if len(fresh) == 0 && len(freshDisk) == 0 {
		return 0
	}
	cfg := c.cfg()
	var lines []string
	if len(fresh) > 0 {
		advice := cfg.Tr(
			"逐条核实（`curia show 编号` 看全文）：确实过期的清掉，决策队列 `curia queue move 编号 done --note \"原因\"`、待办 `curia notice done 编号`；还要用户定的现在就问，没人在等的想法 `curia queue move 编号 ideas` 挪进「记录」。这是机械判断，curia 没删任何东西。",
			"Check each (`curia show N` for the whole item): clear what has expired (`curia queue move N done --note \"why\"` / `curia notice done N`); ask now about what still needs them, move ideas to Ideas with `curia queue move N ideas`. Mechanical hint only: curia removed nothing.",
		)
		lines = append(lines, cfg.Tr("[巡检] 这些条目可能已经过期：", "[sweep] These items may be out of date:"))
		lines = append(lines, FormatStaleLines(cfg, fresh)...)
		lines = append(lines, advice)
	}
	if len(freshDisk) > 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		diskRep := &DiskHygieneReport{Findings: freshDisk, ReadOnly: true}
		lines = append(lines, cfg.Tr(
			"[巡检] 磁盘卫生提示（只读扫描，curia 未自动删除任何文件）：",
			"[sweep] Disk hygiene advisory (read-only scan; curia deleted nothing):",
		))
		lines = append(lines, FormatDiskHygieneLines(cfg, diskRep)...)
	}
	eng.RaiseAlert(strings.Join(lines, "\n"), "")
	return len(fresh) + len(freshDisk)
}

func (c *Controller) workerPlaces() map[string]workerPlace {
	out := map[string]workerPlace{}
	matches, _ := filepath.Glob(filepath.Join(c.Home, "history", "*", "*.md"))
	sort.Strings(matches)
	for _, p := range matches {
		if filepath.Base(p) == "INDEX.md" {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		text := string(raw)
		if !strings.HasPrefix(text, "---\n") {
			continue
		}
		fm, _, ok := strings.Cut(text[4:], "\n---\n")
		if !ok {
			continue
		}
		meta := map[string]string{}
		for _, line := range strings.Split(fm, "\n") {
			k, v, ok := strings.Cut(line, ": ")
			if !ok {
				continue
			}
			var s string
			if json.Unmarshal([]byte(v), &s) == nil {
				meta[k] = s
			} else {
				meta[k] = strings.Trim(strings.TrimSpace(v), `"'`)
			}
		}
		worker := meta["worker"]
		if worker == "" || worker == "subagent" {
			continue
		}
		closed := meta["archived"]
		if closed == "" && len(filepath.Base(p)) >= 10 {
			closed = filepath.Base(p)[:10]
		}
		if cur, exists := out[worker]; !exists || closed >= cur.Closed {
			out[worker] = workerPlace{Dir: meta["project"], Closed: closed}
		}
	}
	if reg, err := registry.New(c.Home).Read(); err == nil {
		for name, w := range reg.Workers {
			out[name] = workerPlace{Dir: w.String("dir"), Closed: ""}
		}
	}
	return out
}

func (c *Controller) itemAddedAfter(_ *queue.Store, num int, closed string) bool {
	b, err := os.ReadFile(filepath.Join(c.Home, "queue-meta.json"))
	if err != nil {
		return false
	}
	var meta map[string]map[string]any
	if json.Unmarshal(b, &meta) != nil {
		return false
	}
	ent := meta[strconv.Itoa(num)]
	if ent == nil {
		return false
	}
	at, _ := ent["at"].(string)
	added, _ := ent["added"].(string)
	if at != "" && len(closed) > 10 {
		t1, e1 := time.Parse(time.RFC3339, at)
		t2, e2 := time.Parse(time.RFC3339, closed)
		if e1 == nil && e2 == nil {
			return t1.After(t2)
		}
	}
	when := at
	if when == "" {
		when = added
	}
	if len(when) >= 10 && len(closed) >= 10 {
		return when[:10] > closed[:10]
	}
	return false
}

func mrsInText(text string) map[int]string {
	seen := map[int]map[string]bool{}
	for _, m := range mrWithRepoRe.FindAllStringSubmatch(text, -1) {
		if len(m) < 3 {
			continue
		}
		repo := m[1]
		if idx := strings.LastIndex(repo, "/"); idx >= 0 {
			repo = repo[idx+1:]
		}
		if notARepoWord[strings.ToLower(repo)] {
			continue
		}
		n, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		if seen[n] == nil {
			seen[n] = map[string]bool{}
		}
		seen[n][repo] = true
	}
	out := map[int]string{}
	for n, repos := range seen {
		if len(repos) == 1 {
			for r := range repos {
				out[n] = r
			}
		}
	}
	return out
}

func allMRNumbers(text string, named map[int]string) []int {
	set := map[int]bool{}
	for n := range named {
		set[n] = true
	}
	for _, m := range mrInItemRe.FindAllStringSubmatch(text, -1) {
		if len(m) >= 2 {
			if n, err := strconv.Atoi(m[1]); err == nil {
				set[n] = true
			}
		}
	}
	out := make([]int, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

func allNamed(nums []int, named map[int]string) bool {
	for _, n := range nums {
		if _, ok := named[n]; !ok {
			return false
		}
	}
	return true
}

func gitStorePath(checkout string) string {
	dot := filepath.Join(checkout, ".git")
	st, err := os.Stat(dot)
	if err != nil {
		return ""
	}
	if st.IsDir() {
		if r, err := filepath.EvalSymlinks(dot); err == nil {
			return r
		}
		return dot
	}
	raw, err := os.ReadFile(dot)
	if err != nil {
		return ""
	}
	target := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(raw)), "gitdir:"))
	if target == "" {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(checkout, target)
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		resolved = filepath.Clean(target)
	}
	if strings.Contains(resolved, "/worktrees/") {
		return filepath.Dir(filepath.Dir(resolved))
	}
	return resolved
}

func mergedMRsInDir(dir string, cache map[string]map[int]map[string]bool) map[int]map[string]bool {
	if cached, ok := cache[dir]; ok {
		return cached
	}
	found := map[int]map[string]bool{}
	checkouts := []string{dir}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, en := range entries {
			if en.IsDir() {
				checkouts = append(checkouts, filepath.Join(dir, en.Name()))
			}
		}
	}
	stores := map[string]bool{}
	for _, co := range checkouts {
		if s := gitStorePath(co); s != "" {
			stores[s] = true
		}
	}
	for store := range stores {
		urlOut, err := exec.Command("git", "--git-dir="+store, "remote", "get-url", "origin").Output()
		if err != nil {
			continue
		}
		url := strings.TrimSpace(string(urlOut))
		if url == "" {
			continue
		}
		repoName := strings.TrimSuffix(url, ".git")
		repoName = strings.TrimRight(repoName, "/")
		if idx := strings.LastIndexAny(repoName, "/:"); idx >= 0 {
			repoName = repoName[idx+1:]
		}
		logOut, err := exec.Command("git", "--git-dir="+store, "log", "--merges", "--since=180.days", "--remotes=origin", "--format=%B").Output()
		if err != nil {
			continue
		}
		for _, m := range mergedMRRe.FindAllStringSubmatch(string(logOut), -1) {
			if len(m) >= 2 {
				if n, err := strconv.Atoi(m[1]); err == nil {
					if found[n] == nil {
						found[n] = map[string]bool{}
					}
					found[n][repoName] = true
				}
			}
		}
	}
	cache[dir] = found
	return found
}

// ---------- Daily Review (`curia review`) ----------

// BuildReviewBrief renders `prompts/review.md` for today's date.
func (c *Controller) BuildReviewBrief() (date string, brief string, err error) {
	date = c.now().Format("2006-01-02")
	promptsDir := c.FindPromptsDir()
	var tpl string
	if promptsDir != "" {
		if b, rerr := os.ReadFile(filepath.Join(promptsDir, "review.md")); rerr == nil {
			tpl = string(b)
		}
	}
	if tpl == "" {
		tpl = "# Curia Daily Review ({{DATE}})\n\nMemory: {{MEMORY}}\nLessons: {{LESSONS}}\nQueue: {{QUEUE}}\nHistory index: {{INDEX}}\nReviews dir: {{REVIEWS}}\n"
	}
	cfg := c.cfg()
	secAgent, _ := ResolveSecretaryAgent(cfg, "")
	memDir := c.SecretaryMemoryDir(secAgent)
	if r, rerr := filepath.EvalSymlinks(memDir); rerr == nil {
		memDir = r
	} else if abs, aerr := filepath.Abs(memDir); aerr == nil {
		memDir = abs
	}
	repoDir := ""
	if promptsDir != "" {
		repoDir = filepath.Dir(promptsDir)
	}
	repl := map[string]string{
		"{{DATE}}":    date,
		"{{MEMORY}}":  memDir,
		"{{LESSONS}}": filepath.Join(c.Home, "lessons.md"),
		"{{REPO}}":    repoDir,
		"{{QUEUE}}":   filepath.Join(c.Home, "queue.md"),
		"{{INDEX}}":   filepath.Join(c.Home, "history", "INDEX.md"),
		"{{REVIEWS}}": filepath.Join(c.Home, "reviews"),
	}
	brief = tpl
	for k, v := range repl {
		brief = strings.ReplaceAll(brief, k, v)
	}
	return date, brief, nil
}

// RunReview either prints the daily review brief (--print) or spawns today's review worker.
func (c *Controller) RunReview(printOnly bool) error {
	date, brief, err := c.BuildReviewBrief()
	if err != nil {
		return err
	}
	if printOnly {
		fmt.Fprintln(c.out(), brief)
		return nil
	}
	_ = os.MkdirAll(filepath.Join(c.Home, "reviews"), 0o700)
	_ = util.AtomicWriteFile(filepath.Join(c.Home, hooks.ReviewLastFile), []byte(date+"\n"), 0o600, 0o700)

	name := "review-" + strings.ReplaceAll(date, "-", "")
	cmd := exec.Command(c.SelfBin, "spawn", name, "--dir", c.Home)
	cmd.Env = mergeEnv(os.Environ(), map[string]string{"CURIA_HOME": c.Home})
	cmd.Stdin = strings.NewReader(brief)
	cmd.Stdout = c.out()
	cmd.Stderr = c.errOut()
	return cmd.Run()
}
