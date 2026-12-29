package secretary

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/plugins"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
	"github.com/curia-work/curia/internal/usage"
	"github.com/curia-work/curia/internal/util"
	"golang.org/x/sys/unix"
)

const (
	QuickExitSeconds     = 30
	AgySecStateFile      = "agy-secretary-state.json"
	AgySecSessionsFile   = "agy-secretary-sessions.json"
	AgySecSessionsMax    = 32
	WatchTimeoutSeconds  = 24 * 3600
	AgyNewWatchBootZh    = "[curia] 秘书启动：先按工作手册用后台命令挂上监听 `curia watch`（不要等它），再按启动汇报要求向用户简短报告当前状态并处理待处理事件。"
	AgyNewWatchBootEn    = "[curia] Secretary started: first arm `curia watch` as a background command per your manual (do not wait for it), then briefly report current status to the user and handle any pending events."
	DefaultPromptsSubdir = "prompts"
)

var (
	// ActiveSecretaryAgents lists the only supported secretary engines per #141 A slimming.
	ActiveSecretaryAgents = map[string]bool{
		"claude": true,
		"agy":    true,
	}

	condIfRe         = regexp.MustCompile(`^<!--\s*if\s+([\w-]+)\s*-->$`)
	condElseRe       = regexp.MustCompile(`^<!--\s*else\s*-->$`)
	condEndRe        = regexp.MustCompile(`^<!--\s*(?:end\s+([\w-]+)|endif)\s*-->$`)
	claudeProjectRe  = regexp.MustCompile(`[^A-Za-z0-9]`)
	tmuxPaneTargetRe = regexp.MustCompile(`^[^:]*:@\d+\.(%\d+)$`)
)

// ValidateSecretaryAgent enforces #141 A slimming: only `claude` and `agy` are supported.
func ValidateSecretaryAgent(agent string) (string, error) {
	a := strings.ToLower(strings.TrimSpace(agent))
	if a == "" {
		return "claude", nil
	}
	if ActiveSecretaryAgents[a] {
		return a, nil
	}
	switch a {
	case "direct":
		return "", errors.New("secretary_agent \"direct\" (Path B Direct Secretary) has been retired; use \"claude\" or \"agy\"")
	case "ttadk":
		return "", errors.New("secretary_agent \"ttadk\" has been retired from core; use \"claude\" or \"agy\"")
	default:
		return "", fmt.Errorf("unsupported secretary_agent %q (supported: claude, agy)", agent)
	}
}

// ResolveSecretaryAgent returns the validated secretary agent from override or config.
func ResolveSecretaryAgent(cfg *config.Config, override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return ValidateSecretaryAgent(override)
	}
	if cfg != nil && strings.TrimSpace(cfg.SecretaryAgent) != "" {
		return ValidateSecretaryAgent(cfg.SecretaryAgent)
	}
	return "claude", nil
}

// Controller orchestrates secretary start/run/dashboard/watchdog/lifecycle operations.
type Controller struct {
	Home    string
	SelfBin string
	Tmux    *TmuxRunner
	Out     io.Writer
	ErrOut  io.Writer

	// Test seams.
	NowFn               func() time.Time
	GetenvFn            func(string) string
	LookPathFn          func(string) (string, error)
	HomeDirFn           func() (string, error)
	ProcRoot            string
	StartDaemonFn       func(host string, port int) error
	AttachTmuxFn        func(sess string) error
	SpawnChildFn        func(argv []string, env []string, dir string) (int, error)
	DetachJobFn         func(job string, runPID int) error
	RemoteListWindowsFn func(ctx context.Context, w registry.Worker) (output string, errText string)
	RemoteCapturePaneFn func(ctx context.Context, w registry.Worker, lines int) (string, error)
	RemoteSendKeysFn    func(ctx context.Context, w registry.Worker, keys ...string) error
	TrustDebounceWindow time.Duration
	TrustMaxAutoAttempts int
	PluginMgr           *plugins.Manager
	AgentRegistry       *agents.Registry
	AgyRuntimeCtx       *agents.RuntimeContext

	trustMu       sync.Mutex
	trustSentAt   map[string]time.Time
	trustAttempts map[string]int

	usageMu  sync.Mutex
	usageCol *usage.Collector
}

// UsageCollector returns the Controller's persistent incremental usage.Collector,
// lazily initialized so repeated spend queries reuse parsed file caches across ticks.
func (c *Controller) UsageCollector() *usage.Collector {
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	if c.usageCol == nil {
		c.usageCol = usage.NewCollector()
	}
	return c.usageCol
}

// NewController constructs a Controller rooted at home.
func NewController(home string) *Controller {
	if home == "" {
		home = config.DefaultHome()
	}
	cfg := config.Load(home)
	self, err := util.ResolveCuriaBin("", false)
	if err != nil || self == "" {
		self = "curia"
	}
	return &Controller{
		Home:          home,
		SelfBin:       self,
		Tmux:          NewTmuxRunner(cfg.TmuxSocket),
		Out:           os.Stdout,
		ErrOut:        os.Stderr,
		NowFn:         time.Now,
		GetenvFn:      os.Getenv,
		LookPathFn:    exec.LookPath,
		HomeDirFn:     os.UserHomeDir,
		ProcRoot:      "/proc",
		AgentRegistry: agents.NewRegistry(),
	}
}

func (c *Controller) cfg() *config.Config {
	return config.Load(c.Home)
}

func (c *Controller) now() time.Time {
	if c.NowFn != nil {
		return c.NowFn()
	}
	return time.Now()
}

func (c *Controller) nowISO() string {
	return c.now().Format(time.RFC3339)
}

func (c *Controller) getenv(k string) string {
	if c.GetenvFn != nil {
		return c.GetenvFn(k)
	}
	return os.Getenv(k)
}

func (c *Controller) lookPath(file string) (string, error) {
	if c.LookPathFn != nil {
		return c.LookPathFn(file)
	}
	return exec.LookPath(file)
}

func (c *Controller) userHomeDir() string {
	if c.HomeDirFn != nil {
		h, _ := c.HomeDirFn()
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func (c *Controller) procRoot() string {
	if c.ProcRoot != "" {
		return c.ProcRoot
	}
	return "/proc"
}

func (c *Controller) out() io.Writer {
	if c.Out != nil {
		return c.Out
	}
	return os.Stdout
}

func (c *Controller) errOut() io.Writer {
	if c.ErrOut != nil {
		return c.ErrOut
	}
	return os.Stderr
}

func (c *Controller) runtimeCtx() *agents.RuntimeContext {
	if c.AgyRuntimeCtx != nil {
		return c.AgyRuntimeCtx
	}
	return &agents.RuntimeContext{
		LookPath: c.lookPath,
		Getenv:   c.getenv,
		HomeDir: func() (string, error) {
			return c.userHomeDir(), nil
		},
		Now: c.now,
	}
}

func (c *Controller) appendLifecycleLog(line string) {
	_ = os.MkdirAll(c.Home, 0o700)
	p := filepath.Join(c.Home, "lifecycle.log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_ = os.Chmod(p, 0o600)
	_, _ = fmt.Fprintf(f, "%s %s\n", c.nowISO(), line)
}

// StartOptions configures `curia start`.
type StartOptions struct {
	New            bool
	Restart        bool
	Detach         bool
	SecretaryAgent string
	Host           string
	ExtraArgs      []string
}

// Start launches or reloads the secretary in its tmux session (or starts the Go daemon when --host daemon).
func (c *Controller) Start(opts StartOptions) error {
	cfg := c.cfg()
	secAgent, err := ResolveSecretaryAgent(cfg, opts.SecretaryAgent)
	if err != nil {
		return err
	}

	hostMode := strings.ToLower(strings.TrimSpace(opts.Host))
	if hostMode == "" {
		hostMode = strings.ToLower(strings.TrimSpace(cfg.Host))
	}
	if hostMode == "" {
		hostMode = "tmux"
	}
	if hostMode == "daemon" {
		if c.StartDaemonFn != nil {
			return c.StartDaemonFn(cfg.DaemonHost, cfg.DaemonPort)
		}
		if util.IsGoTestBinary(c.SelfBin) {
			return fmt.Errorf("refusing to invoke go test binary %q as curia daemon", c.SelfBin)
		}
		cmd := exec.Command(c.SelfBin, "daemon", "start", "--home", c.Home,
			"--host", cfg.DaemonHost, "--port", strconv.Itoa(cfg.DaemonPort))
		cmd.Stdout = c.out()
		cmd.Stderr = c.errOut()
		return cmd.Run()
	}

	if err := os.MkdirAll(c.Home, 0o700); err != nil {
		return err
	}
	sess := cfg.TmuxSession
	autoWatch := opts.New && opts.Detach && secAgent == "agy"
	runCmd := c.buildSecretaryRunCmd(RunCmdOptions{
		New:            opts.New,
		Replace:        opts.Restart,
		AutoWatch:      autoWatch,
		SecretaryAgent: opts.SecretaryAgent,
		ExtraArgs:      opts.ExtraArgs,
	})

	hasSess := c.Tmux.HasSession(sess)
	pane := ""
	if hasSess {
		pane = c.Tmux.SecretaryPane(sess)
	}
	if opts.New {
		c.StopStaleEventWatches(0)
	}

	// Clean up orphaned secretary window containing only dashboard panes.
	if pane == "" && hasSess {
		for _, w := range c.Tmux.SessionWindows(sess) {
			if w.Name == "secretary" {
				_, _ = c.Tmux.Run("kill-window", "-t", "="+sess+":secretary")
				break
			}
		}
	}

	switch {
	case !hasSess:
		out, err := c.Tmux.Run("new-session", "-d", "-s", sess, "-n", "secretary",
			"-c", c.Home, "-P", "-F", "#{pane_id}", runCmd)
		if err != nil {
			return fmt.Errorf("create tmux session %q: %w", sess, err)
		}
		pane = strings.TrimSpace(out)

	case pane == "":
		out, err := c.Tmux.Run("new-window", "-t", "="+sess+":", "-n", "secretary",
			"-c", c.Home, "-P", "-F", "#{pane_id}", runCmd)
		if err != nil {
			return fmt.Errorf("create secretary window in %q: %w", sess, err)
		}
		pane = strings.TrimSpace(out)

	default:
		paneDead := c.Tmux.PaneDead(pane)
		wrapped := !paneDead && c.Tmux.SecretaryRunsCuria(sess, pane)
		if opts.New || opts.Restart || paneDead || !wrapped {
			var waitFor []string
			if oldRun := c.CurrentRunPID(); wrapped && oldRun > 0 && oldRun != os.Getpid() {
				if st := c.processStartTicks(oldRun); st != "" {
					waitFor = append(waitFor, fmt.Sprintf("%d:%s", oldRun, st))
				} else {
					waitFor = append(waitFor, strconv.Itoa(oldRun))
				}
			}
			if secAgent == "agy" {
				if st := c.ReadAgySecretaryState(); st.PID > 0 && util.PIDAlive(st.PID) && (st.Pane == "" || st.Pane == pane) {
					if ticks := c.processStartTicks(st.PID); ticks != "" {
						waitFor = append(waitFor, fmt.Sprintf("%d:%s", st.PID, ticks))
					} else {
						waitFor = append(waitFor, strconv.Itoa(st.PID))
					}
				}
			}
			restartCmd := c.buildSecretaryRunCmd(RunCmdOptions{
				New:            opts.New,
				Replace:        true,
				AutoWatch:      autoWatch,
				SecretaryAgent: opts.SecretaryAgent,
				WaitPIDs:       waitFor,
				ExtraArgs:      opts.ExtraArgs,
			})
			if wrapped {
				_ = util.AtomicWriteFile(filepath.Join(c.Home, "restarting"),
					[]byte(strconv.FormatFloat(float64(c.now().UnixNano())/1e9, 'f', 3, 64)), 0o600, 0o700)
			}
			_, _ = c.Tmux.Run("set-option", "-p", "-t", pane, "@curia-role", "secretary")
			_ = c.ArrangeDashboard(sess)
			c.Tmux.ClipboardForwarding()
			if _, err := c.Tmux.Run("respawn-pane", "-k", "-t", pane, "-c", c.Home, restartCmd); err != nil {
				return fmt.Errorf("respawn secretary pane %s: %w", pane, err)
			}
		}
	}

	if pane != "" {
		_, _ = c.Tmux.Run("set-option", "-p", "-t", pane, "@curia-role", "secretary")
	}
	c.Tmux.ExtendedKeys()
	c.Tmux.ClipboardForwarding()
	_ = c.ArrangeDashboard(sess)
	_, _ = c.Tmux.Run("set-option", "-t", "="+sess+":", "@resurrect-skip", "on")
	hookCmd := fmt.Sprintf("CURIA_HOME=%s %s dashboard layout", agents.ShellQuote(c.Home), agents.ShellQuote(c.SelfBin))
	for _, h := range []string{"client-resized", "client-attached"} {
		_, _ = c.Tmux.Run("set-hook", "-t", "="+sess+":", h, "run-shell -b "+agents.ShellQuote(hookCmd))
	}

	if opts.Detach {
		fmt.Fprintf(c.out(), "secretary is in tmux session '%s'\n", sess)
		return nil
	}

	if pane != "" {
		_, _ = c.Tmux.Run("select-window", "-t", pane)
		_, _ = c.Tmux.Run("select-pane", "-t", pane)
	}
	if c.AttachTmuxFn != nil {
		return c.AttachTmuxFn(sess)
	}
	if c.getenv("TMUX") != "" {
		_, err := c.Tmux.Run("switch-client", "-t", "="+sess)
		return err
	}
	tmuxBin, err := c.lookPath("tmux")
	if err != nil {
		return fmt.Errorf("tmux not found on PATH: %w", err)
	}
	argv := []string{"tmux"}
	if c.Tmux.Socket != "" {
		argv = append(argv, "-L", c.Tmux.Socket)
	}
	argv = append(argv, "attach-session", "-t", "="+sess)
	return syscall.Exec(tmuxBin, argv, os.Environ())
}

// RunCmdOptions describes flags encoded into the `curia run` shell command for tmux.
type RunCmdOptions struct {
	New            bool
	Replace        bool
	AutoWatch      bool
	SecretaryAgent string
	WaitPIDs       []string
	ExtraArgs      []string
}

func (c *Controller) buildSecretaryRunCmd(opts RunCmdOptions) string {
	argv := []string{c.SelfBin, "run"}
	if opts.New {
		argv = append(argv, "--new")
	}
	if opts.Replace {
		argv = append(argv, "--replace")
	}
	if opts.AutoWatch {
		argv = append(argv, "--auto-watch")
	}
	if opts.SecretaryAgent != "" {
		argv = append(argv, "--secretary-agent", opts.SecretaryAgent)
	}
	for _, wp := range opts.WaitPIDs {
		argv = append(argv, "--wait-pid", wp)
	}
	if len(opts.ExtraArgs) > 0 {
		argv = append(argv, "--")
		argv = append(argv, opts.ExtraArgs...)
	}
	env := map[string]string{
		"CURIA_HOME": c.Home,
	}
	return agents.FormatShellCommand(env, argv)
}

// RunOptions configures `curia run`.
type RunOptions struct {
	New            bool
	Replace        bool
	AutoWatch      bool
	SecretaryAgent string
	WaitPIDs       []string
	ExtraArgs      []string
	// SkipPaneGuard is intended strictly for unit tests outside tmux.
	SkipPaneGuard bool
}

// Run executes the secretary process loop inside the secretary tmux pane.
func (c *Controller) Run(opts RunOptions) error {
	cfg := c.cfg()
	secAgent, err := ResolveSecretaryAgent(cfg, opts.SecretaryAgent)
	if err != nil {
		return err
	}
	if !opts.SkipPaneGuard && !c.Tmux.InSecretaryPane(cfg.TmuxSession, c.getenv("TMUX_PANE")) {
		return fmt.Errorf(
			"curia run is the secretary's own process and runs only in the secretary's pane "+
				"(tmux session '%s', window 'secretary'), where `curia` starts it. "+
				"Start the secretary with `curia`, reload it with `curia --restart`. Nothing was started.",
			cfg.TmuxSession,
		)
	}

	if err := os.MkdirAll(c.Home, 0o700); err != nil {
		return err
	}

	// Single-instance guard across the same CURIA_HOME.
	others := c.OtherRunPIDs()
	if len(others) > 0 && !opts.Replace {
		pids := make([]string, len(others))
		for i, o := range others {
			pids[i] = strconv.Itoa(o.PID)
		}
		return fmt.Errorf(
			"curia: another `curia run` (pid %s) is already the secretary for %s; "+
				"use `curia --restart` to replace it, or stop pid %d first",
			strings.Join(pids, ", "), c.Home, others[0].PID,
		)
	}

	myPID := os.Getpid()
	_ = util.AtomicWriteFile(filepath.Join(c.Home, "run.pid"), []byte(strconv.Itoa(myPID)), 0o600, 0o700)
	cleanupRunPID := func() {
		if b, err := os.ReadFile(filepath.Join(c.Home, "run.pid")); err == nil && strings.TrimSpace(string(b)) == strconv.Itoa(myPID) {
			_ = os.Remove(filepath.Join(c.Home, "run.pid"))
		}
	}
	defer cleanupRunPID()

	if opts.Replace {
		if stuck := c.StopOtherRuns(20 * time.Second); len(stuck) > 0 {
			cleanupRunPID()
			s := make([]string, len(stuck))
			for i, p := range stuck {
				s[i] = strconv.Itoa(p)
			}
			return fmt.Errorf("curia: could not stop old `curia run` pid(s) %s; stop manually and retry", strings.Join(s, ", "))
		}
	}

	if len(opts.WaitPIDs) > 0 && !c.WaitPIDSpecsExit(opts.WaitPIDs, 30*time.Second) {
		cleanupRunPID()
		return fmt.Errorf("curia: previous secretary pid(s) %s have not exited after 30s; no replacement started", strings.Join(opts.WaitPIDs, ", "))
	}

	if secAgent == "agy" {
		return c.runAgySecretary(opts, cfg, cleanupRunPID)
	}
	return c.runClaudeSecretary(opts, cfg, cleanupRunPID)
}

func (c *Controller) runClaudeSecretary(opts RunOptions, cfg *config.Config, cleanupRunPID func()) error {
	// Always flush any unread UMB secretary events (e.g. offline messages queued before
	// autostart, or events migrated from agy) into alerts/*.txt so Claude's secretary-watch
	// immediately consumes them on start.
	c.EventsToAlerts()
	prevSID := c.readRecordedSecretarySession()
	agy := agents.NewAgyAgent()
	if fileExists(filepath.Join(c.Home, AgySecStateFile)) || (prevSID != "" && agy.ConversationExists(c.runtimeCtx(), prevSID)) {
		_ = os.Remove(filepath.Join(c.Home, AgySecStateFile))
	}

	c.ensureQueueTemplate(cfg)

	settingsPath := filepath.Join(c.Home, "secretary-settings.json")
	if err := c.writeClaudeSecretarySettings(settingsPath); err != nil {
		cleanupRunPID()
		return err
	}
	promptPath, err := c.WriteSecretaryPrompt("claude")
	if err != nil {
		cleanupRunPID()
		return err
	}

	claudeBin, err := c.lookPath("claude")
	if err != nil || claudeBin == "" {
		cleanupRunPID()
		return errors.New("claude is not on PATH; nothing was started")
	}

	claude := agents.NewClaudeAgent()
	var resumeID string
	if !opts.New {
		sid, stale, rerr := c.ResolveSecretaryResumeID(cfg.SecretaryName, "claude")
		if rerr != nil {
			cleanupRunPID()
			return rerr
		}
		if stale != "" || (sid != "" && prevSID == "") {
			reason := "no secretary session is recorded"
			if stale != "" {
				reason = fmt.Sprintf("secretary session %s has no conversation to resume", stale)
			}
			action := "starting a new secretary."
			if sid != "" {
				action = fmt.Sprintf("resuming %s, the last secretary conversation.", sid)
			}
			note := fmt.Sprintf("curia: %s; %s", reason, action)
			fmt.Fprintln(c.errOut(), note)
			c.appendLifecycleLog(note)
			if sid == "" {
				_ = os.Remove(filepath.Join(c.Home, "secretary.session"))
			}
		}
		if sid != "" {
			_ = c.RecordSecretarySession(sid)
			resumeID = sid
		}
	}

	extra := []string{"--allowedTools", "Bash(curia *)"}
	extra = append(extra, opts.ExtraArgs...)
	cmdSpec, err := claude.BuildSecretaryCommand(c.runtimeCtx(), agents.SecretaryLaunchRequest{
		CuriaHome:    c.Home,
		CuriaBin:     c.SelfBin,
		ResumeID:     resumeID,
		SettingsPath: settingsPath,
		PromptFile:   promptPath,
		ExtraArgs:    extra,
		Config:       cfg,
	})
	if err != nil {
		cleanupRunPID()
		return err
	}
	argv := append([]string{claudeBin}, cmdSpec.Argv[1:]...)

	if c.getenv("TMUX_PANE") != "" && c.Tmux.HasSession(cfg.TmuxSession) {
		_ = c.ArrangeDashboard(cfg.TmuxSession)
	}
	_ = c.detachLifecycleJob("wake-all", os.Getpid())
	_ = c.detachLifecycleJob("reminders", os.Getpid())

	env := mergeEnv(os.Environ(), map[string]string{
		"CLAUDE_CODE_DISABLE_AGENT_VIEW": "1",
		"CURIA_HOME":                     c.Home,
	})
	started := c.now()
	exitCode, err := c.runSecretaryChild(argv, env, c.Home, nil)
	if err != nil {
		cleanupRunPID()
		return fmt.Errorf("curia: could not start %s: %w. The workers were left as they are", claudeBin, err)
	}

	if !c.consumeDeliberateRestart() {
		_ = c.detachLifecycleJob("shelve-all", os.Getpid())
		if exitCode != 0 && c.now().Sub(started) < QuickExitSeconds*time.Second {
			fmt.Fprintf(c.errOut(), "\ncuria: the secretary's claude exited with status %d right after it started; its error is above.\n", exitCode)
		}
	}
	return nil
}

func (c *Controller) runAgySecretary(opts RunOptions, cfg *config.Config, cleanupRunPID func()) error {
	agy := agents.NewAgyAgent()
	avail := agy.Available(c.runtimeCtx(), cfg)
	if !avail.OK {
		cleanupRunPID()
		return fmt.Errorf("curia: cannot start agy secretary — %s", avail.Reason)
	}

	_ = os.MkdirAll(filepath.Join(c.Home, "memory"), 0o700)
	c.EnsureAgyGeminiMD()
	c.ensureQueueTemplate(cfg)

	if _, err := agy.InstallSecretaryHooks(c.runtimeCtx(), agents.HookInstallOptions{
		CuriaBin:  c.SelfBin,
		CuriaHome: c.Home,
	}); err != nil {
		cleanupRunPID()
		return fmt.Errorf("install agy secretary hooks: %w", err)
	}
	if _, err := c.WriteSecretaryPrompt("agy"); err != nil {
		cleanupRunPID()
		return err
	}

	c.StopStaleEventWatches(0)
	c.AlertsToEvents()
	hooks.NewEngine(c.Home).RequeueDeliveredEvents(0, "", "", true, false)

	var sid string
	if !opts.New {
		var stale string
		var rerr error
		sid, stale, rerr = c.ResolveSecretaryResumeID(cfg.SecretaryName, "agy")
		if rerr != nil {
			cleanupRunPID()
			return rerr
		}
		if stale != "" {
			note := fmt.Sprintf("curia: agy secretary session %s has no conversation to resume; starting a new secretary.", stale)
			fmt.Fprintln(c.errOut(), note)
			c.appendLifecycleLog(note)
			_ = os.Remove(filepath.Join(c.Home, "secretary.session"))
		}
		if sid != "" {
			_ = c.RecordSecretarySession(sid)
		}
	}

	if sid != "" {
		sessions := c.readAgySecretarySessions()
		if rec, ok := sessions[sid]; !ok || rec["injected_at"] == nil {
			cpStep := -1
			if cp, ok := hooks.NewEngine(c.Home).AgyLatestCheckpoint(sid, 0); ok {
				cpStep = cp
			}
			_ = c.updateAgySecretarySession(sid, map[string]any{
				"injected_at":       float64(c.now().UnixNano()) / 1e9,
				"checkpoint_step":   cpStep,
				"last_active_date":  c.now().Format("2006-01-02"),
				"ctx_warned_tokens": 0,
			})
		}
	}

	initPrompt := cfg.Tr(AgyNewWatchBootZh, AgyNewWatchBootEn)
	cmdSpec, err := agy.BuildSecretaryCommand(c.runtimeCtx(), agents.SecretaryLaunchRequest{
		CuriaHome:     c.Home,
		CuriaBin:      c.SelfBin,
		ResumeID:      sid,
		InitialPrompt: initPrompt,
		ExtraArgs:     opts.ExtraArgs,
		Config:        cfg,
	})
	if err != nil {
		cleanupRunPID()
		return err
	}
	agyBin, err := c.lookPath("agy")
	if err != nil || agyBin == "" {
		cleanupRunPID()
		return errors.New("agy is not on PATH; nothing was started")
	}
	argv := append([]string{agyBin}, cmdSpec.Argv[1:]...)

	pane := c.getenv("TMUX_PANE")
	if pane != "" && c.Tmux.HasSession(cfg.TmuxSession) {
		_ = c.ArrangeDashboard(cfg.TmuxSession)
	}
	_ = c.detachLifecycleJob("wake-all", os.Getpid())
	_ = c.detachLifecycleJob("reminders", os.Getpid())

	env := mergeEnv(os.Environ(), cmdSpec.Env)
	started := c.now()
	var childPID int
	exitCode, err := c.runSecretaryChild(argv, env, c.Home, func(pid int) {
		childPID = pid
		_ = c.UpdateAgySecretaryState(AgySecretaryState{
			PID:                 pid,
			RunPID:              os.Getpid(),
			SessionID:           sid,
			Status:              "idle",
			UpdatedAt:           float64(c.now().UnixNano()) / 1e9,
			Pane:                pane,
			BriefingInjectedRun: 0,
		})
		hooks.NewEngine(c.Home).HoldEvents(0, "")
	})
	if err != nil {
		cleanupRunPID()
		return fmt.Errorf("curia: could not start %s: %w. The workers were left as they are", agyBin, err)
	}

	if st := c.ReadAgySecretaryState(); childPID > 0 && st.PID == childPID {
		_ = os.Remove(filepath.Join(c.Home, AgySecStateFile))
		cur := c.CurrentRunPID()
		if cur == 0 || cur == os.Getpid() {
			c.StopStaleEventWatches(0)
		}
	}

	if !c.consumeDeliberateRestart() {
		_ = c.detachLifecycleJob("shelve-all", os.Getpid())
		if exitCode != 0 && c.now().Sub(started) < QuickExitSeconds*time.Second {
			fmt.Fprintf(c.errOut(), "\ncuria: the secretary's agy exited with status %d right after it started; its error is above.\n", exitCode)
		}
	}
	return nil
}

func (c *Controller) runSecretaryChild(argv, env []string, dir string, onStart func(pid int)) (int, error) {
	if c.SpawnChildFn != nil {
		if onStart != nil {
			onStart(os.Getpid())
		}
		return c.SpawnChildFn(argv, env, dir)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = c.out()
	cmd.Stderr = c.errOut()

	// Ignore SIGINT in wrapper (belongs to interactive child); forward SIGTERM/SIGHUP.
	sigCh := make(chan os.Signal, 2)
	signal.Ignore(syscall.SIGINT)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGHUP)
	defer func() {
		signal.Stop(sigCh)
		signal.Reset(syscall.SIGINT)
	}()

	if err := cmd.Start(); err != nil {
		return 1, err
	}
	if onStart != nil {
		onStart(cmd.Process.Pid)
	}

	done := make(chan struct{})
	go func() {
		select {
		case <-sigCh:
			_ = cmd.Process.Signal(syscall.SIGTERM)
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), nil
		}
		return 1, err
	}
	return 0, nil
}

func (c *Controller) consumeDeliberateRestart() bool {
	p := filepath.Join(c.Home, "restarting")
	raw, err := os.ReadFile(p)
	_ = os.Remove(p)
	if err != nil {
		return false
	}
	ts, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
	if err != nil {
		return false
	}
	return float64(c.now().UnixNano())/1e9-ts < 120.0
}

func (c *Controller) detachLifecycleJob(job string, runPID int) error {
	if c.DetachJobFn != nil {
		return c.DetachJobFn(job, runPID)
	}
	cmd := exec.Command(c.SelfBin, "lifecycle", job, strconv.Itoa(runPID))
	cmd.Env = mergeEnv(os.Environ(), map[string]string{"CURIA_HOME": c.Home})
	cmd.Stdin = nil
	if logFile, err := os.OpenFile(filepath.Join(c.Home, "lifecycle.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		_ = os.Chmod(filepath.Join(c.Home, "lifecycle.log"), 0o600)
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		defer logFile.Close()
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// ---------- Secretary Prompt, Settings, Memory, Sessions ----------

func (c *Controller) writeClaudeSecretarySettings(path string) error {
	cmd := agents.ShellQuote(c.SelfBin)
	watch := map[string]any{
		"type":        "command",
		"command":     cmd + " hook secretary-watch",
		"asyncRewake": true,
		"timeout":     WatchTimeoutSeconds,
	}
	watchFailed := map[string]any{
		"type":        "command",
		"command":     cmd + " hook secretary-watch-failed",
		"asyncRewake": true,
		"timeout":     WatchTimeoutSeconds,
	}
	doc := map[string]any{
		"promptSuggestionEnabled": false,
		"disableAgentView":        true,
		"hooks": map[string]any{
			"SessionStart": []any{
				map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd + " hook secretary-session-start"}}},
				map[string]any{"hooks": []any{watch}},
			},
			"Stop": []any{
				map[string]any{"hooks": []any{watch}},
				map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd + " hook secretary-stop"}}},
			},
			"StopFailure": []any{
				map[string]any{"hooks": []any{watchFailed}},
			},
			"PreToolUse": []any{
				map[string]any{
					"matcher": "AskUserQuestion",
					"hooks":   []any{map[string]any{"type": "command", "command": cmd + " hook secretary-ask"}},
				},
			},
			"PostToolUse": []any{
				map[string]any{
					"matcher": "SendMessage",
					"hooks":   []any{map[string]any{"type": "command", "command": cmd + " hook secretary-send"}},
				},
				map[string]any{
					"matcher": "AskUserQuestion",
					"hooks":   []any{map[string]any{"type": "command", "command": cmd + " hook secretary-answered"}},
				},
			},
			"UserPromptSubmit": []any{
				map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd + " hook secretary-prompt"}}},
			},
		},
	}
	if memDir := c.autoMemorySetting(c.Home); memDir != "" {
		doc["autoMemoryDirectory"] = memDir
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return util.AtomicWriteFile(path, append(b, '\n'), 0o600, 0o700)
}

// FindPromptsDir locates the Curia prompts directory (env override, binary-relative, or cwd).
func (c *Controller) FindPromptsDir() string {
	candidates := []string{}
	if v := strings.TrimSpace(c.getenv("CURIA_PROMPTS_DIR")); v != "" {
		candidates = append(candidates, v)
	}
	if selfDir := filepath.Dir(c.SelfBin); selfDir != "" {
		candidates = append(candidates,
			filepath.Join(selfDir, "..", DefaultPromptsSubdir),
			filepath.Join(selfDir, DefaultPromptsSubdir),
		)
	}
	candidates = append(candidates, DefaultPromptsSubdir)
	for _, cand := range candidates {
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			if abs, err := filepath.Abs(cand); err == nil {
				return abs
			}
			return cand
		}
	}
	return ""
}

// RenderPrompt evaluates nested `<!-- if X --> ... [<!-- else --> ...] <!-- end X -->` / `<!-- endif -->`
// conditional blocks using a line-oriented stack parser so arbitrary nesting depth never leaks
// unexpanded tags or disabled branches.
func (c *Controller) RenderPrompt(text, secAgent string) string {
	cfg := c.cfg()
	reg := c.AgentRegistry
	if reg == nil {
		reg = agents.NewRegistry()
	}
	rctx := c.runtimeCtx()
	flags := map[string]bool{
		"agy-secretary": strings.EqualFold(secAgent, "agy"),
	}
	delegateAvail := false
	for _, a := range reg.List() {
		avail := a.Available(rctx, cfg).OK
		flags[a.Spec().ID] = avail
		if a.Spec().External && avail {
			delegateAvail = true
		}
	}
	flags["delegate"] = delegateAvail

	return evalPromptConditionals(text, flags)
}

type condFrame struct {
	name     string
	condTrue bool
	inElse   bool
	parentOn bool
}

func (f condFrame) emitting() bool {
	if !f.parentOn {
		return false
	}
	if f.inElse {
		return !f.condTrue
	}
	return f.condTrue
}

func evalPromptConditionals(text string, flags map[string]bool) string {
	var out strings.Builder
	out.Grow(len(text))

	var stack []condFrame
	isEmitting := func() bool {
		if len(stack) == 0 {
			return true
		}
		return stack[len(stack)-1].emitting()
	}

	remaining := text
	for len(remaining) > 0 {
		var rawLine string
		if idx := strings.IndexByte(remaining, '\n'); idx >= 0 {
			rawLine = remaining[:idx+1]
			remaining = remaining[idx+1:]
		} else {
			rawLine = remaining
			remaining = ""
		}

		trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(rawLine, "\n"), "\r"))
		if m := condIfRe.FindStringSubmatch(trimmed); len(m) == 2 {
			stack = append(stack, condFrame{
				name:     m[1],
				condTrue: flags[m[1]],
				parentOn: isEmitting(),
			})
			continue
		}
		if condElseRe.MatchString(trimmed) && len(stack) > 0 {
			stack[len(stack)-1].inElse = true
			continue
		}
		if m := condEndRe.FindStringSubmatch(trimmed); len(m) >= 1 && len(stack) > 0 {
			endName := ""
			if len(m) >= 2 {
				endName = m[1]
			}
			// Pop matching frame (exact name match or generic <!-- endif -->).
			if endName == "" || stack[len(stack)-1].name == endName {
				stack = stack[:len(stack)-1]
				continue
			}
			// If mismatched, search up the stack for an enclosing frame with endName.
			matched := -1
			for i := len(stack) - 1; i >= 0; i-- {
				if stack[i].name == endName {
					matched = i
					break
				}
			}
			if matched >= 0 {
				stack = stack[:matched]
				continue
			}
		}

		if isEmitting() {
			out.WriteString(rawLine)
		}
	}
	return out.String()
}

// WriteSecretaryPrompt renders and writes `<home>/secretary-prompt.md`.
func (c *Controller) WriteSecretaryPrompt(secAgent string) (string, error) {
	promptsDir := c.FindPromptsDir()
	var base string
	if promptsDir != "" {
		if b, err := os.ReadFile(filepath.Join(promptsDir, "secretary.md")); err == nil {
			base = string(b)
		}
	}
	if base == "" {
		base = "# Curia Secretary\n"
	}
	rendered := c.RenderPrompt(base, secAgent)

	memDir := c.SecretaryMemoryDir(secAgent)
	replacements := map[string]string{
		"{{HOME}}":           c.Home,
		"{{MEMORY}}":         memDir,
		"{{SECRETARY_NAME}}": c.cfg().SecretaryName,
	}
	for k, v := range replacements {
		rendered = strings.ReplaceAll(rendered, k, v)
	}
	if strings.EqualFold(secAgent, "agy") && !strings.Contains(rendered, "curia watch") {
		rendered += fmt.Sprintf("\n\n## Antigravity CLI (agy) Secretary Mode\n\n"+
			"- State home: `%s`\n"+
			"- Use `curia send <worker>` to message workers, `curia watch` in background to wait for events, and `curia silent` to end a turn silently.\n", c.Home)
	}

	// Collect optional external plugin prompt additions via plugins.Manager.HookPrompt.
	if pm := c.pluginManager(); pm != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		for _, add := range pm.HookPrompt(ctx, map[string]any{
			"who": map[string]any{"role": "secretary", "agent": secAgent},
		}) {
			if t := strings.TrimSpace(add); t != "" {
				rendered += "\n\n" + t + "\n"
			}
		}
		cancel()
	}

	// Append user personal handbook ($CURIA_HOME/handbook.md) as the highest-priority override layer.
	if hb := config.FormatPersonalHandbookSection(c.Home, c.cfg()); hb != "" {
		rendered = strings.TrimRight(rendered, "\n") + "\n\n" + hb
	}

	dest := filepath.Join(c.Home, "secretary-prompt.md")
	if err := util.AtomicWriteFile(dest, []byte(rendered), 0o600, 0o700); err != nil {
		return "", err
	}
	return dest, nil
}

func (c *Controller) pluginManager() *plugins.Manager {
	if c.PluginMgr != nil {
		return c.PluginMgr
	}
	return plugins.NewManager(c.Home, plugins.HostHandlers{})
}

// ClaudeDir resolves $CLAUDE_CONFIG_DIR or ~/.claude.
func (c *Controller) ClaudeDir() string {
	if d := strings.TrimSpace(c.getenv("CLAUDE_CONFIG_DIR")); d != "" {
		return d
	}
	if h := c.userHomeDir(); h != "" {
		return filepath.Join(h, ".claude")
	}
	return ".claude"
}

// ClaudeProjectDir computes Claude Code's project storage directory for cwd.
func (c *Controller) ClaudeProjectDir(cwd string) string {
	return filepath.Join(c.ClaudeDir(), "projects", claudeProjectRe.ReplaceAllString(cwd, "-"))
}

// SecretaryMemoryDir returns the secretary's long-term memory directory for the given agent.
func (c *Controller) SecretaryMemoryDir(secAgent string) string {
	if strings.EqualFold(secAgent, "agy") {
		return filepath.Join(c.Home, "memory")
	}
	resolved := c.Home
	if r, err := filepath.EvalSymlinks(c.Home); err == nil {
		resolved = r
	} else if abs, err := filepath.Abs(c.Home); err == nil {
		resolved = abs
	}
	return filepath.Join(c.ClaudeProjectDir(resolved), "memory")
}

func (c *Controller) autoMemorySetting(cwd string) string {
	resolved, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		resolved, _ = filepath.Abs(cwd)
	}
	name := claudeProjectRe.ReplaceAllString(resolved, "-")
	if len(name) > 200 {
		return ""
	}
	d := filepath.Join(c.ClaudeDir(), "projects", name, "memory")
	realD, err := filepath.EvalSymlinks(d)
	if err == nil && realD != d {
		return realD
	}
	return ""
}

// EnsureAgyGeminiMD seeds a static GEMINI.md pointer for fresh agy homes without overwriting existing files/symlinks.
func (c *Controller) EnsureAgyGeminiMD() string {
	p := filepath.Join(c.Home, "GEMINI.md")
	if _, err := os.Lstat(p); err == nil {
		return p
	}
	memDir := c.SecretaryMemoryDir("agy")
	if abs, err := filepath.Abs(memDir); err == nil {
		memDir = abs
	}
	absHome := c.Home
	if abs, err := filepath.Abs(c.Home); err == nil {
		absHome = abs
	}
	content := fmt.Sprintf("# Curia Secretary Pointer (Static — do not edit mid-session)\n\n"+
		"- Long-term memory index: `%s` (read on demand; also check `%s` if present).\n"+
		"- Live working notes: `%s`.\n"+
		"- Do not modify this file during an active session: `agy` reloads `GEMINI.md` into the system prompt prefix every turn, so mid-session edits invalidate the entire prompt cache.\n",
		filepath.Join(memDir, "INDEX.md"),
		filepath.Join(memDir, "MEMORY.md"),
		filepath.Join(absHome, "secretary-notes.md"),
	)
	_ = util.AtomicWriteFile(p, []byte(content), 0o600, 0o700)
	return p
}

func (c *Controller) ensureQueueTemplate(cfg *config.Config) {
	qp := filepath.Join(c.Home, "queue.md")
	if fileExists(qp) {
		return
	}
	q := queue.NewStore(c.Home)
	_, _ = q.LoadQueue()
	if !fileExists(qp) {
		tpl := "# 决策队列\n\n## 搁置\n\n## 待问\n\n## 待答\n\n## 已处理\n\n## 记录\n"
		if !cfg.IsZh() {
			tpl = "# Decision queue\n\n## Backlog\n\n## To ask\n\n## Waiting\n\n## Done\n\n## Ideas\n"
		}
		_ = util.AtomicWriteFile(qp, []byte(tpl), 0o600, 0o700)
	}
}

// RecordSecretarySession atomically writes `<home>/secretary.session`.
func (c *Controller) RecordSecretarySession(sid string) error {
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return nil
	}
	p := filepath.Join(c.Home, "secretary.session")
	if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) == sid {
		return nil
	}
	return util.AtomicWriteFile(p, []byte(sid+"\n"), 0o600, 0o700)
}

func (c *Controller) readRecordedSecretarySession() string {
	b, err := os.ReadFile(filepath.Join(c.Home, "secretary.session"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// HasConversation checks whether a Claude transcript JSONL holds at least one user/assistant message.
// Returns (true, true) if messages exist, (false, true) if readable with no messages, (false, false) if unreadable.
func HasConversation(path string) (hasMsg bool, readable bool) {
	if path == "" {
		return false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(`"type"`)) {
			continue
		}
		var rec struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &rec) == nil && (rec.Type == "user" || rec.Type == "assistant") {
			return true, true
		}
	}
	return false, true
}

// NamedInTranscript reports whether a Claude transcript carries agentName or customTitle == name.
func NamedInTranscript(path, name string) bool {
	if path == "" || name == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	nameJSON, _ := json.Marshal(name)
	k1 := append([]byte(`"agentName":`), nameJSON...)
	k2 := append([]byte(`"customTitle":`), nameJSON...)
	const chunk = 4 << 20
	st, err := f.Stat()
	if err != nil {
		return false
	}
	size := st.Size()
	tailStart := size - chunk
	if tailStart < 0 {
		tailStart = 0
	}
	tailBuf := make([]byte, size-tailStart)
	if _, err := f.ReadAt(tailBuf, tailStart); err == nil {
		if bytes.Contains(tailBuf, k1) || bytes.Contains(tailBuf, k2) {
			return true
		}
	}
	if tailStart > 0 {
		headLen := tailStart
		if headLen > chunk {
			headLen = chunk
		}
		headBuf := make([]byte, headLen)
		if _, err := f.ReadAt(headBuf, 0); err == nil {
			if bytes.Contains(headBuf, k1) || bytes.Contains(headBuf, k2) {
				return true
			}
		}
	}
	return false
}

// ResolveSecretaryResumeID finds the session ID to resume (and any stale recorded ID).
func (c *Controller) ResolveSecretaryResumeID(secName, secAgent string) (sid string, stale string, err error) {
	recorded := c.readRecordedSecretarySession()
	agy := agents.NewAgyAgent()
	if strings.EqualFold(secAgent, "agy") {
		if recorded != "" && agy.ConversationExists(c.runtimeCtx(), recorded) {
			return recorded, "", nil
		}
		return "", recorded, nil
	}

	findTranscript := func(id string) string {
		if id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
			return ""
		}
		matches, _ := filepath.Glob(filepath.Join(c.ClaudeDir(), "projects", "*", id+".jsonl"))
		if len(matches) > 0 {
			return matches[0]
		}
		return ""
	}

	if recorded != "" {
		trPath := findTranscript(recorded)
		hasMsg, readable := HasConversation(trPath)
		if !readable {
			if agy.ConversationExists(c.runtimeCtx(), recorded) {
				// Switching back from agy secretary: recover last Claude transcript below.
				hasMsg = false
			} else {
				return "", recorded, fmt.Errorf(
					"curia: cannot read secretary transcript %s under %s/projects; check CLAUDE_CONFIG_DIR. "+
						"The session marker was kept; nothing was started. Use `curia --new` if abandoned",
					recorded, c.ClaudeDir(),
				)
			}
		}
		if hasMsg {
			return recorded, "", nil
		}
	}

	// Scan Claude project directories for the most recent transcript named secName.
	projSet := map[string]bool{
		c.ClaudeProjectDir(c.Home): true,
	}
	if realHome, rerr := filepath.EvalSymlinks(c.Home); rerr == nil {
		projSet[c.ClaudeProjectDir(realHome)] = true
	}
	type cand struct {
		path  string
		stem  string
		mtime time.Time
	}
	var cands []cand
	for proj := range projSet {
		matches, _ := filepath.Glob(filepath.Join(proj, "*.jsonl"))
		for _, m := range matches {
			st, serr := os.Stat(m)
			if serr != nil {
				continue
			}
			stem := strings.TrimSuffix(filepath.Base(m), ".jsonl")
			cands = append(cands, cand{path: m, stem: stem, mtime: st.ModTime()})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mtime.After(cands[j].mtime) })
	for _, cd := range cands {
		if cd.stem == recorded {
			continue
		}
		if NamedInTranscript(cd.path, secName) {
			if hasMsg, _ := HasConversation(cd.path); hasMsg {
				return cd.stem, recorded, nil
			}
		}
	}
	return "", recorded, nil
}

// ---------- Agy Secretary State & Event/Alert Migration ----------

// AgySecretaryState mirrors `<home>/agy-secretary-state.json`.
type AgySecretaryState struct {
	PID                 int     `json:"pid"`
	RunPID              int     `json:"run_pid"`
	SessionID           string  `json:"session_id"`
	Status              string  `json:"status"`
	UpdatedAt           float64 `json:"updated_at"`
	Pane                string  `json:"pane"`
	BriefingInjectedRun int     `json:"briefing_injected_run"`
}

func (c *Controller) ReadAgySecretaryState() AgySecretaryState {
	b, err := os.ReadFile(filepath.Join(c.Home, AgySecStateFile))
	if err != nil {
		return AgySecretaryState{}
	}
	var st AgySecretaryState
	_ = json.Unmarshal(b, &st)
	return st
}

func (c *Controller) UpdateAgySecretaryState(st AgySecretaryState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return util.AtomicWriteFile(filepath.Join(c.Home, AgySecStateFile), append(b, '\n'), 0o600, 0o700)
}

func (c *Controller) readAgySecretarySessions() map[string]map[string]any {
	b, err := os.ReadFile(filepath.Join(c.Home, AgySecSessionsFile))
	if err != nil {
		return map[string]map[string]any{}
	}
	var doc struct {
		Sessions map[string]map[string]any `json:"sessions"`
	}
	if json.Unmarshal(b, &doc) != nil || doc.Sessions == nil {
		return map[string]map[string]any{}
	}
	return doc.Sessions
}

func (c *Controller) updateAgySecretarySession(sid string, fields map[string]any) error {
	if sid == "" {
		return nil
	}
	lockPath := filepath.Join(c.Home, "."+AgySecSessionsFile+".lock")
	lf, err := acquireFlock(lockPath)
	if err != nil {
		return err
	}
	defer releaseFlock(lf)

	sessions := c.readAgySecretarySessions()
	rec := sessions[sid]
	if rec == nil {
		rec = map[string]any{}
	}
	for k, v := range fields {
		rec[k] = v
	}
	sessions[sid] = rec

	if len(sessions) > AgySecSessionsMax {
		type kv struct {
			id string
			ts float64
		}
		items := make([]kv, 0, len(sessions))
		for id, r := range sessions {
			ts, _ := r["injected_at"].(float64)
			items = append(items, kv{id: id, ts: ts})
		}
		sort.Slice(items, func(i, j int) bool { return items[i].ts > items[j].ts })
		pruned := make(map[string]map[string]any, AgySecSessionsMax)
		for i := 0; i < AgySecSessionsMax && i < len(items); i++ {
			pruned[items[i].id] = sessions[items[i].id]
		}
		sessions = pruned
	}

	b, err := json.MarshalIndent(map[string]any{"sessions": sessions}, "", "  ")
	if err != nil {
		return err
	}
	return util.AtomicWriteFile(filepath.Join(c.Home, AgySecSessionsFile), append(b, '\n'), 0o600, 0o700)
}

// AlertsToEvents migrates pending Claude alerts/*.txt into UMB/events for an agy secretary.
func (c *Controller) AlertsToEvents() int {
	alertsDir := filepath.Join(c.Home, "alerts")
	entries, err := os.ReadDir(alertsDir)
	if err != nil {
		return 0
	}
	deliveredDir := filepath.Join(alertsDir, "delivered")
	_ = os.MkdirAll(deliveredDir, 0o700)
	eng := hooks.NewEngine(c.Home)
	moved := 0
	for _, en := range entries {
		if en.IsDir() || !strings.HasSuffix(en.Name(), ".txt") {
			continue
		}
		full := filepath.Join(alertsDir, en.Name())
		raw, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		text := strings.TrimSpace(string(raw))
		if text != "" {
			eng.RecordEvent(text, umb.AlertKind(text), "", "", "migrated:alerts")
			moved++
		}
		_ = os.Rename(full, filepath.Join(deliveredDir, en.Name()))
	}
	return moved
}

// EventsToAlerts migrates unread agy secretary UMB/events into Claude alerts/*.txt files.
func (c *Controller) EventsToAlerts() int {
	st, err := umb.Open(c.Home)
	if err != nil {
		return 0
	}
	defer st.Close()
	_, _ = st.SyncFromLegacyEvents(c.Home, "secretary")
	evs, err := st.ListEvents("secretary", []string{"new", "delivered"}, 0, 200)
	if err != nil || len(evs) == 0 {
		return 0
	}
	eng := hooks.NewEngine(c.Home)
	ids := make([]int64, 0, len(evs))
	for _, ev := range evs {
		eng.RaiseAlertFile(ev.Text, "")
		ids = append(ids, ev.ID)
	}
	_, _ = st.MarkAcked(ids)
	return len(ids)
}

// StopStaleEventWatches terminates any lingering `curia watch` process holding events-watch.lock.
func (c *Controller) StopStaleEventWatches(keepPID int) {
	lockPath := filepath.Join(c.Home, "events-watch.lock")
	b, err := os.ReadFile(lockPath)
	if err != nil {
		return
	}
	var meta struct {
		PID int `json:"pid"`
	}
	if json.Unmarshal(b, &meta) != nil || meta.PID <= 0 || meta.PID == os.Getpid() || meta.PID == keepPID {
		return
	}
	if util.PIDAlive(meta.PID) {
		_ = syscall.Kill(meta.PID, syscall.SIGTERM)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if !util.PIDAlive(meta.PID) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// ---------- Process Identity & Single-Run Management ----------

// ProcRef identifies a process by PID and kernel start ticks.
type ProcRef struct {
	PID   int
	Start string
}

// CurrentRunPID returns the PID recorded in `<home>/run.pid` if alive and still a `curia run`.
func (c *Controller) CurrentRunPID() int {
	b, err := os.ReadFile(filepath.Join(c.Home, "run.pid"))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0
	}
	if !util.PIDAlive(pid) {
		return 0
	}
	if !c.isCuriaRunPID(pid) {
		return 0
	}
	return pid
}

func (c *Controller) processStartTicks(pid int) string {
	raw, err := os.ReadFile(filepath.Join(c.procRoot(), strconv.Itoa(pid), "stat"))
	if err != nil {
		return ""
	}
	s := string(raw)
	end := strings.LastIndexByte(s, ')')
	if end < 0 || end+2 >= len(s) {
		return ""
	}
	fields := strings.Fields(s[end+2:])
	// Field index 19 after ')' is starttime (field 22 in /proc/pid/stat).
	if len(fields) > 19 {
		return fields[19]
	}
	return ""
}

func (c *Controller) isCuriaRunPID(pid int) bool {
	if _, err := os.Stat(filepath.Join(c.procRoot(), "self")); err != nil {
		return true
	}
	raw, err := os.ReadFile(filepath.Join(c.procRoot(), strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return false
	}
	parts := bytes.Split(raw, []byte{0})
	var argv []string
	for _, p := range parts {
		if len(p) > 0 {
			argv = append(argv, string(p))
		}
	}
	for i, a := range argv {
		base := filepath.Base(a)
		if base == "curia" && i+1 < len(argv) && argv[i+1] == "run" {
			return true
		}
	}
	return false
}

func (c *Controller) runHomeOf(pid int) string {
	raw, err := os.ReadFile(filepath.Join(c.procRoot(), strconv.Itoa(pid), "environ"))
	if err != nil {
		return ""
	}
	env := map[string]string{}
	for _, item := range bytes.Split(raw, []byte{0}) {
		if k, v, ok := bytes.Cut(item, []byte("=")); ok {
			env[string(k)] = string(v)
		}
	}
	if h := strings.TrimSpace(env["CURIA_HOME"]); h != "" {
		return h
	}
	if h := strings.TrimSpace(env["HOME"]); h != "" {
		return filepath.Join(h, ".curia")
	}
	return ""
}

func sameResolvedPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ra, err1 := filepath.EvalSymlinks(a)
	if err1 != nil {
		ra, _ = filepath.Abs(a)
	}
	rb, err2 := filepath.EvalSymlinks(b)
	if err2 != nil {
		rb, _ = filepath.Abs(b)
	}
	return filepath.Clean(ra) == filepath.Clean(rb)
}

// OtherRunPIDs scans /proc for live `curia run` processes bound to the same CURIA_HOME.
func (c *Controller) OtherRunPIDs() []ProcRef {
	entries, err := os.ReadDir(c.procRoot())
	if err != nil {
		return nil
	}
	me := os.Getpid()
	var found []ProcRef
	for _, en := range entries {
		pid, err := strconv.Atoi(en.Name())
		if err != nil || pid == me {
			continue
		}
		if !c.isCuriaRunPID(pid) || !util.PIDAlive(pid) {
			continue
		}
		if !sameResolvedPath(c.runHomeOf(pid), c.Home) {
			continue
		}
		ticks := c.processStartTicks(pid)
		if ticks == "" {
			continue
		}
		found = append(found, ProcRef{PID: pid, Start: ticks})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].PID < found[j].PID })
	return found
}

func (c *Controller) procStillMatches(pid int, startTicks string) bool {
	if !util.PIDAlive(pid) {
		return false
	}
	if startTicks != "" {
		cur := c.processStartTicks(pid)
		if cur != "" && cur != startTicks {
			return false
		}
	}
	return true
}

func (c *Controller) waitProcExit(pid int, startTicks string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !c.procStillMatches(pid, startTicks) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return !c.procStillMatches(pid, startTicks)
}

// WaitPIDSpecsExit waits for each "pid" or "pid:startTicks" identity to exit within timeout.
func (c *Controller) WaitPIDSpecsExit(specs []string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for _, spec := range specs {
		pidStr, ticks, _ := strings.Cut(spec, ":")
		pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
		if err != nil || pid <= 0 || pid == os.Getpid() {
			continue
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			rem = time.Millisecond
		}
		if !c.waitProcExit(pid, strings.TrimSpace(ticks), rem) {
			return false
		}
	}
	return true
}

// StopOtherRuns terminates all competing `curia run` processes for the same CURIA_HOME.
func (c *Controller) StopOtherRuns(timeout time.Duration) []int {
	stale := c.OtherRunPIDs()
	if len(stale) == 0 {
		return nil
	}
	stillOurs := func(r ProcRef) bool {
		return c.procStillMatches(r.PID, r.Start) && c.isCuriaRunPID(r.PID) && sameResolvedPath(c.runHomeOf(r.PID), c.Home)
	}
	for _, r := range stale {
		if stillOurs(r) {
			_ = syscall.Kill(r.PID, syscall.SIGTERM)
		}
	}
	var left []ProcRef
	for _, r := range stale {
		if !c.waitProcExit(r.PID, r.Start, timeout) {
			left = append(left, r)
		}
	}
	for _, r := range left {
		if stillOurs(r) {
			_ = syscall.Kill(r.PID, syscall.SIGKILL)
		}
	}
	var stuck []int
	for _, r := range left {
		if !c.waitProcExit(r.PID, r.Start, 5*time.Second) {
			stuck = append(stuck, r.PID)
		}
	}
	return stuck
}

// ---------- Shared internal helpers ----------

func acquireFlock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func releaseFlock(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, exists := overrides[k]; exists {
				continue
			}
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}
