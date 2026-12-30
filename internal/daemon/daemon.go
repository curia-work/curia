package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/fswatch"
	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/plugins"
	"github.com/curia-work/curia/internal/ptyhost"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/tui"
	"github.com/curia-work/curia/internal/uds"
	"github.com/curia-work/curia/internal/umb"
	"github.com/curia-work/curia/internal/usage"
	"github.com/curia-work/curia/internal/util"
	"github.com/curia-work/curia/internal/workbench"
)

const (
	stateDoneLimit                    = 20
	stateRecentEventsLimit            = 10
	stateEventTextLimit               = 500
	defaultSecretaryAutostartCooldown = 5 * time.Second
	defaultSecretaryAutostartTimeout  = 30 * time.Second
	defaultSecretaryLivenessInterval  = 3 * time.Second
	secretaryTmuxPaneCacheTTL         = 500 * time.Millisecond
	defaultMemoryTidyCooldown         = 15 * time.Second
)

var (
	reTmuxDashShowCmd    = regexp.MustCompile(`\bdashboard show(?:\s+(\w+))?`)
	reTmuxSidebarShowCmd = regexp.MustCompile(`\bsidebar show\b`)
)

// Options configures a native Go Curia Daemon instance.
type Options struct {
	Home                   string
	Host                   string
	Port                   int // 0 picks an ephemeral port; <0 uses config default (17830)
	ControlSock            string
	DisableUDS             bool
	DisableFSWatch         bool
	DisableLifecycle       bool
	DisableRemoteMux       bool
	SSHConfigPath          string
	EnableTmuxCC           bool
	TmuxBridge             *tmuxcc.Client // optional pre-attached tmux -CC client (for tests / embedded mode)
	Providers              EngineProviders
	StateThrottle          time.Duration
	LifecycleCheckInterval time.Duration
	WindowLivenessCheck    lifecycle.WindowLivenessChecker
	PaneStateCheck         lifecycle.PaneStateChecker
	Clock                  lifecycle.Clock
	CockpitHTMLPath            string
	UIDistDir                  string
	WorkbenchStorageDir        string
	DisableWorkbench           bool
	StartSecretaryFn           func(ctx context.Context, home string) error
	SecretaryAutostartCooldown time.Duration
	SecretaryAutostartTimeout  time.Duration
	SecretaryLivenessInterval  time.Duration
	MemoryTidyCooldown         time.Duration
	TranscriptPollInterval     time.Duration
	DisableAgyQuotaRefresh     bool
	AgyQuotaRefreshInterval    time.Duration
	AgyQuotaFetchFn            func(ctx context.Context) ([]byte, error)
	LiveStreamInterval             time.Duration
	LiveStreamCaptureFn            func(ctx context.Context, session string) string
	DisableRemoteViewAutoRestore   bool
	RemoteViewRestoreThrottle      time.Duration
	CuriaBin                       string
}

// Daemon is the single authoritative Go Curia Daemon process:
// HTTP + WebSocket v1 (127.0.0.1:17830) + UDS Control RPC (~/.curia/daemon.sock)
// + fsnotify watcher + creack/pty host/shells + embedded lifecycle scheduler + tmux -CC.
type Daemon struct {
	Home      string
	Host      string
	Port      int
	Token      string
	TokenFile  string
	StartedAt  time.Time
	InstanceID string

	Providers   EngineProviders
	Queue       *queue.Store
	Registry    *registry.Store
	UMB         *umb.Store
	Events      *EventHub
	PTYHost     *ptyhost.Host
	Shells      *ptyhost.ShellManager
	Attachments *AttachmentStore
	Reviews     *ReviewStore
	Locales     *LocaleStore
	Lifecycle     *lifecycle.Scheduler
	UDS           *uds.Server
	FSWatch       *fswatch.Watcher
	RemoteMux     *remote.Manager
	Workbench     *workbench.Service
	PluginManager *plugins.Manager
	pluginWidgets *pluginWidgetHub

	opts                     Options
	controlSock              string
	remoteReconcileMu        sync.Mutex
	remoteReconcileCh        chan struct{}
	remoteSyncHold           map[string]time.Time
	remoteViewRestoreMu      sync.Mutex
	remoteViewRestoreAt      map[string]time.Time
	remoteViewPendingMu      sync.Mutex
	remoteViewPendingHosts   map[string]bool
	remoteViewRestoreAll     bool
	remoteViewRestoreCh      chan struct{}
	remoteViewRestoreRunning atomic.Bool
	testBeforeRemoteViewOpen func(name string) // optional test hook before registry re-check/open
	tmuxVersionOnce          sync.Once
	tmuxVersionVal           string

	tmuxMu       sync.RWMutex
	tmuxBridge   *tmuxcc.Client
	tmuxOwned    bool
	tmuxUnsub    func()
	tmuxWatchCh  chan struct{}
	tmuxPTYWinMu sync.Mutex
	tmuxPTYWins  map[string]*tmuxPTYWinState
	umbUnsub     func()
	fswUnsub     func()

	voiceMu    sync.Mutex
	voiceState map[string]map[string]any

	trustMu       sync.Mutex
	trustSentAt   map[string]time.Time
	trustAttempts map[string]int

	remotePaneBackoffMu sync.Mutex
	remotePaneBackoff   map[string]time.Time

	secStartMu          sync.Mutex
	secStartUDSMu       sync.Mutex
	secStarting         bool
	secStartGen         uint64
	secStartRequestedAt time.Time
	secLastStartAttempt time.Time
	secLastStartErr     string

	secStatusMu            sync.Mutex
	secLastKnownStatus     string
	secLastStateFileStatus string
	secLivenessCh          chan struct{}

	secTmuxCacheMu    sync.Mutex
	secTmuxCacheGen   uint64
	secTmuxCacheValid bool
	secTmuxCacheVal   bool
	secTmuxCacheAt    time.Time

	transcriptWatchMu     sync.Mutex
	watchedTranscripts    map[string]map[string]bool
	sessionTranscriptPath map[string]string
	transcriptStats       map[string]transcriptFileSig
	viewedSessions        map[string]time.Time

	liveStreamMu          sync.Mutex
	liveStreams           map[string]*liveStreamEntry
	liveStreamsClosed     bool
	liveStreamGlobalSem   chan struct{}
	liveStreamHostSem     map[string]chan struct{}
	liveStreamHostBackoff map[string]*liveStreamBackoffState
	liveStreamRemoteCmdFn func(ctx context.Context, mux *remote.HostMux, hostKey, method string, params map[string]any) (*remote.MuxFrame, error)

	remoteHostKeyMu    sync.Mutex
	remoteHostKeyCache map[string]remoteHostKeyCacheEntry

	remoteInspectorMu    sync.Mutex
	remoteInspectorCache map[string]*remoteInspectorCacheEntry
	remoteInspectorCmdFn func(ctx context.Context, mux *remote.HostMux, hostKey, method string, params map[string]any) (*remote.MuxFrame, error)

	stateBroadcastMu      sync.Mutex
	stateBroadcastTimer   *time.Timer
	stateBroadcastPending bool
	stateBroadcastReason  string
	stateBroadcastDedup   bool
	stateBroadcastLastAt  time.Time

	todayCacheMu          sync.Mutex
	todayCacheDirty       atomic.Bool
	lastTodayCacheInvalAt time.Time

	agyQuotaRefreshing atomic.Bool

	memoryTidyMu     sync.Mutex
	memoryTidyLastAt time.Time

	wsMu     sync.Mutex
	activeWS map[*WSConn]struct{}
	httpSrv  *http.Server
	httpLn   net.Listener
	ctx      context.Context
	cancel   context.CancelFunc
	stopped  atomic.Bool
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// New creates a new Daemon without starting its listeners yet.
func New(opts Options) (*Daemon, error) {
	home := strings.TrimSpace(opts.Home)
	if home == "" {
		home = config.DefaultHome()
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	cfg := config.Load(home)

	host := strings.TrimSpace(opts.Host)
	if host == "" {
		host = cfg.DaemonHost
	}
	host, err := ValidateLoopbackHost(host)
	if err != nil {
		return nil, err
	}
	port := opts.Port
	if port < 0 {
		port = cfg.DaemonPort
		if port <= 0 {
			port = DefaultDaemonPort
		}
	}

	token, err := LoadOrCreateToken(home)
	if err != nil {
		return nil, fmt.Errorf("init daemon.token: %w", err)
	}

	umbStore, err := umb.Open(home)
	if err != nil {
		return nil, fmt.Errorf("open umb.db: %w", err)
	}

	throttle := opts.StateThrottle
	if throttle == 0 {
		throttle = 2 * time.Second
	}

	events := NewEventHub(throttle)
	qStore := queue.NewStore(home)
	regStore := registry.New(home)
	clk := opts.Clock
	if clk == nil {
		clk = lifecycle.RealClock()
	}

	d := &Daemon{
		Home:        home,
		Host:        host,
		Port:        port,
		Token:       token,
		TokenFile:   filepath.Join(home, "daemon.token"),
		InstanceID:  newDaemonInstanceID(),
		Queue:       qStore,
		Registry:    regStore,
		UMB:         umbStore,
		Events:      events,
		Shells:      ptyhost.NewShellManager(ptyhost.DefaultMaxShells),
		Attachments: NewAttachmentStore(home),
		Reviews:           NewReviewStore(home),
		Locales:           NewLocaleStore(home),
		RemoteMux:              remote.NewManager(),
		remoteReconcileCh:      make(chan struct{}, 1),
		remoteViewRestoreCh:    make(chan struct{}, 1),
		remoteViewRestoreAt:    map[string]time.Time{},
		remoteViewPendingHosts: map[string]bool{},
		secLivenessCh:          make(chan struct{}, 1),
		opts:              opts,
		tmuxBridge:    opts.TmuxBridge,
		voiceState:    map[string]map[string]any{},
		trustSentAt:       map[string]time.Time{},
		trustAttempts:     map[string]int{},
		remotePaneBackoff: map[string]time.Time{},
		liveStreams:       map[string]*liveStreamEntry{},
		activeWS:          map[*WSConn]struct{}{},
	}

	d.PTYHost = ptyhost.NewHost(func(eventType string, payload map[string]any) {
		d.Events.Broadcast(eventType, payload, "")
		d.broadcastStateAsync(false, eventType, true)
	})

	schedOpts := lifecycle.SchedulerOptions{
		Home:                   home,
		Clock:                  clk,
		UMB:                    umbStore,
		Registry:               regStore,
		CheckInterval:          opts.LifecycleCheckInterval,
		StartingCheckInterval:  lifecycle.DefaultStartingCheckInterval,
		StartingStallThreshold: lifecycle.DefaultStartingStallThreshold,
		StallThreshold:         lifecycle.DefaultStallThreshold,
		StallRepeatInterval:    lifecycle.DefaultStallRepeatInterval,
		IdleCheckInterval:      lifecycle.DefaultIdleCheckInterval,
		IdleConsecutiveNeeded:  lifecycle.DefaultIdleConsecutiveNeeded,
		IdleRepeatInterval:     lifecycle.DefaultIdleRepeatInterval,
		IdleMinWorkerAge:       lifecycle.DefaultIdleMinWorkerAge,
		WrapupThreshold:        lifecycle.DefaultWrapupThreshold,
		WindowLivenessCheck:    opts.WindowLivenessCheck,
		PaneStateCheck:         opts.PaneStateCheck,
		DialogCheck:            d.checkActiveWorkerDialogs,
		OnEvent: func(eventType string, payload map[string]any) {
			d.Events.Broadcast(eventType, payload, "")
			d.broadcastStateAsync(false, eventType, true)
		},
	}
	if opts.WindowLivenessCheck == nil {
		schedOpts.BatchWindowLivenessCheck = d.checkWorkersWindowLivenessBatch
	}
	if opts.PaneStateCheck == nil {
		schedOpts.BatchPaneStateCheck = d.checkWorkersPaneStateBatch
	}
	d.Lifecycle = lifecycle.NewScheduler(schedOpts)

	// Wire real Phase 2A engines (tui, transcript, memory, usage, plugins) with live daemon callbacks.
	pluginHandlers := d.buildPluginHostHandlers()
	opts.Providers.fillDefaults(home, regStore, d.captureSessionScreen, &pluginHandlers)
	d.Providers = opts.Providers
	if prp, ok := d.Providers.Plugins.(PluginRegistryProvider); ok {
		d.PluginManager = prp.Manager()
	}
	d.pluginWidgets = newPluginWidgetHub(d)

	// Mount Phase 3A Workbench (go:embed Web/PWA UI + /api/v1/workbench/*) unless explicitly disabled.
	// Enforce Daemon Bearer AuthToken and StrictSameOrigin so neither cross-port browser pages
	// nor unauthenticated local processes can read daemon.token or call workbench endpoints.
	if !opts.DisableWorkbench {
		d.Workbench = workbench.NewService(workbench.ServiceOptions{
			CuriaHome:        home,
			StorageDir:       opts.WorkbenchStorageDir,
			DaemonURL:        d.URL(),
			DistDir:          opts.UIDistDir,
			Version:          DaemonAPIVersion,
			AuthToken:        token,
			StrictSameOrigin: true,
		})
	}

	return d, nil
}

func (d *Daemon) captureSessionScreen(session string) string {
	if d.opts.LiveStreamCaptureFn != nil {
		return d.opts.LiveStreamCaptureFn(context.Background(), session)
	}
	if sess := d.PTYHost.GetSession(session); sess != nil {
		return sess.CaptureScreen(80)
	}
	if bridge, paneID, _, ok := d.resolveTmuxCCBridge(session); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		if out, err := bridge.CapturePane(ctx, paneID, true, true, nil); err == nil {
			return out
		}
	}
	if session != "" && session != "secretary" && (d.RemoteMux != nil || d.liveStreamRemoteCmdFn != nil) && d.Registry != nil {
		if w, err := d.Registry.Lookup(session, true); err == nil && w != nil && strings.TrimSpace(w.String("host")) != "" {
			if win := strings.TrimSpace(w.String("window")); win != "" {
				mux, hostKey := d.lookupHostMuxForWorkerCached(w)
				if (mux != nil && mux.Connected()) || d.liveStreamRemoteCmdFn != nil {
					if d.isRemoteHostInLiveStreamBackoff(hostKey) {
						return ""
					}
					ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
					out, cerr := d.captureRemotePaneWithLimit(ctx, mux, hostKey, w, 60)
					cancel()
					if cerr == nil {
						d.recordRemoteLiveStreamSuccess(hostKey)
						return out
					}
					d.recordRemoteLiveStreamFailure(hostKey, 0)
				}
			}
		}
	}
	return ""
}

func (d *Daemon) buildPluginHostHandlers() plugins.HostHandlers {
	return plugins.HostHandlers{
		ListReminders: func(_ context.Context) ([]map[string]any, error) {
			rems, err := d.Lifecycle.Reminders().ListOpen()
			if err != nil {
				return nil, err
			}
			out := make([]map[string]any, 0, len(rems))
			for _, r := range rems {
				out = append(out, map[string]any{
					"id":     r.ID,
					"due":    r.Due,
					"target": r.Target,
					"text":   r.Text,
					"every":  r.Every,
					"cron":   r.Cron,
					"status": r.Status,
				})
			}
			return out, nil
		},
		LookupReminderTarget: func(_ context.Context, id string) (string, error) {
			all, err := d.Lifecycle.Reminders().ListAll()
			if err != nil {
				return "", err
			}
			for _, r := range all {
				if r.ID == id {
					return r.Target, nil
				}
			}
			return "", os.ErrNotExist
		},
		RaiseAlert: func(_ context.Context, message, key string) error {
			_, _, err := d.UMB.Publish(message, umb.PublishOptions{
				Source:     "plugin",
				Target:     "secretary",
				Kind:       "alert",
				Subtype:    "plugin_alert",
				Priority:   "high",
				WakePolicy: "immediate",
				Key:        key,
				Ring:       true,
			})
			d.Events.Broadcast("plugin.alert", map[string]any{"message": message, "key": key}, "")
			return err
		},
		MoveSecretaryRemind: func(_ context.Context, id, newDue, reason string) error {
			_, err := d.Lifecycle.Reminders().Move(id, newDue)
			if err == nil {
				d.Lifecycle.Wake()
				d.Events.Broadcast("reminder.moved", map[string]any{"id": id, "due": newDue, "reason": reason}, "")
			}
			return err
		},
		LogLifecycle: func(_ context.Context, line string) error {
			f, err := os.OpenFile(filepath.Join(d.Home, "lifecycle.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format(time.RFC3339), strings.TrimSpace(line))
			return err
		},
		SendMuxKeys: func(_ context.Context, target string, keys []string) error {
			_, err := d.sendKeysToSession(target, keys)
			return err
		},
	}
}

// URL returns the daemon's HTTP base URL (e.g. "http://127.0.0.1:17830").
func (d *Daemon) URL() string {
	return formatDaemonURL(d.Host, d.Port)
}

// ControlSock returns the active UDS control socket path (or "" if disabled).
func (d *Daemon) ControlSock() string {
	return d.controlSock
}

// AttachTmuxBridge attaches (or replaces) the persistent tmux -CC client.
func (d *Daemon) AttachTmuxBridge(client *tmuxcc.Client, owned bool) {
	d.tmuxMu.Lock()
	if d.tmuxUnsub != nil {
		d.tmuxUnsub()
		d.tmuxUnsub = nil
	}
	if d.tmuxWatchCh != nil {
		close(d.tmuxWatchCh)
		d.tmuxWatchCh = nil
	}
	d.tmuxBridge = client
	d.tmuxOwned = owned
	d.invalidateSecretaryTmuxCache()
	if client != nil {
		d.tmuxUnsub = client.OnEvent("*", func(ev tmuxcc.Event) {
			switch ev.Type {
			case "window-add", "window-close", "unlinked-window-add", "unlinked-window-close",
				"window-renamed", "unlinked-window-renamed", "layout-change", "exit":
				d.invalidateSecretaryTmuxCache()
				d.broadcastStateAsync(false, "tmux."+ev.Type, true)
				d.triggerSecretaryLivenessSync()
			}
			// Immediately wake lifecycle scheduler when a tmux window closes or server exits
			// so STARTING/PROGRESS workers never sit silently with a vanished window.
			if (ev.Type == "window-close" || ev.Type == "unlinked-window-close" || ev.Type == "exit") && d.Lifecycle != nil {
				d.Lifecycle.Wake()
			}
		})
		// Also wake lifecycle immediately on abrupt tmux server crash / EOF without leaking goroutines.
		watchCh := make(chan struct{})
		d.tmuxWatchCh = watchCh
		go func(c *tmuxcc.Client, stopCh <-chan struct{}) {
			select {
			case <-c.Done():
				d.invalidateSecretaryTmuxCache()
				if !d.isStopped() {
					if d.Lifecycle != nil {
						d.Lifecycle.Wake()
					}
					d.triggerSecretaryLivenessSync()
				}
			case <-stopCh:
			}
		}(client, watchCh)
	}
	d.tmuxMu.Unlock()
}

// checkWorkersWindowLivenessBatch performs zero-fork liveness verification for all active
// workers in a single tick using ctx (derived from d.ctx so Stop() cancels immediately)
// and reusing ONE `list-windows -a` tmux -CC query across all local tmux workers.
func (d *Daemon) checkWorkersWindowLivenessBatch(ctx context.Context, workers map[string]registry.Worker) map[string]lifecycle.WindowCheckResult {
	results := make(map[string]lifecycle.WindowCheckResult, len(workers))
	needTmux := make([]string, 0, len(workers))
	remoteWorkers := make([]string, 0, len(workers))

	for name, w := range workers {
		host := strings.TrimSpace(w.String("host"))
		win := strings.TrimSpace(w.String("window"))
		if sess := d.PTYHost.GetSession(name); sess != nil {
			if sess.IsAlive() {
				results[name] = lifecycle.WindowCheckResult{Status: lifecycle.WindowStatusAlive, Host: host, Window: win}
			} else {
				results[name] = lifecycle.WindowCheckResult{Status: lifecycle.WindowStatusGone, Host: host, Window: win, Detail: "pty session exited"}
			}
			continue
		}
		if win == "" {
			results[name] = lifecycle.WindowCheckResult{Status: lifecycle.WindowStatusUnknown, Host: host, Window: win}
			continue
		}
		if host != "" {
			remoteWorkers = append(remoteWorkers, name)
			continue
		}
		needTmux = append(needTmux, name)
	}

	// Probe remote workers over connected HostMux Channel 1 (`tmux.list_windows`).
	if len(remoteWorkers) > 0 && d.RemoteMux != nil {
		parentCtx := ctx
		if parentCtx == nil {
			parentCtx = d.ctx
		}
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		cfg := config.Load(d.Home)
		type hostSessKey struct {
			hostKey string
			sess    string
		}
		type listCache struct {
			out string
			err string
		}
		cache := map[hostSessKey]listCache{}
		for _, name := range remoteWorkers {
			w := workers[name]
			host := strings.TrimSpace(w.String("host"))
			win := strings.TrimSpace(w.String("window"))
			mux := d.lookupHostMuxForWorker(w, cfg)
			if mux == nil || !mux.Connected() {
				results[name] = lifecycle.WindowCheckResult{Status: lifecycle.WindowStatusUnknown, Host: host, Window: win}
				continue
			}
			sess := strings.TrimSpace(w.String("remote_session"))
			key := hostSessKey{hostKey: mux.HostKey(), sess: sess}
			res, ok := cache[key]
			if !ok {
				cmdCtx, cancel := context.WithTimeout(parentCtx, 3*time.Second)
				resp, herr := mux.SendHostCommand(cmdCtx, "tmux.list_windows", map[string]any{"session": sess})
				cancel()
				if herr != nil {
					if parentCtx.Err() != nil {
						return results
					}
					res.err = herr.Error()
				} else if resp != nil {
					if !resp.OK && resp.Error != "" {
						res.err = resp.Error
					} else if resp.Payload != nil {
						res.out, _ = resp.Payload["output"].(string)
						res.err, _ = resp.Payload["error"].(string)
					}
				}
				cache[key] = res
			}
			results[name] = lifecycle.ParseTmuxWindowCheckOutput(res.out, res.err, win, host)
		}
		// If any remote worker was confirmed alive over a connected HostMux during
		// periodic liveness sync, asynchronously check & restore any missing local
		// tmux mirror tabs (idempotent, throttled, non-focus-stealing).
		var aliveRemoteHosts map[string]bool
		for _, name := range remoteWorkers {
			if results[name].Status != lifecycle.WindowStatusAlive {
				continue
			}
			w := workers[name]
			st := strings.ToUpper(strings.TrimSpace(w.String("status")))
			if st == "SHELVED" || st == "CLOSED" {
				continue
			}
			if mux := d.lookupHostMuxForWorker(w, cfg); mux != nil && mux.Connected() {
				if aliveRemoteHosts == nil {
					aliveRemoteHosts = map[string]bool{}
				}
				aliveRemoteHosts[mux.HostKey()] = true
			}
		}
		for hk := range aliveRemoteHosts {
			d.triggerRemoteViewRestore(hk)
		}
	}

	if len(needTmux) == 0 {
		return results
	}

	d.tmuxMu.RLock()
	bridge := d.tmuxBridge
	d.tmuxMu.RUnlock()
	if bridge == nil {
		for _, name := range needTmux {
			w := workers[name]
			results[name] = lifecycle.WindowCheckResult{
				Status: lifecycle.WindowStatusUnknown,
				Host:   strings.TrimSpace(w.String("host")),
				Window: strings.TrimSpace(w.String("window")),
			}
		}
		return results
	}
	if !bridge.Connected() {
		for _, name := range needTmux {
			w := workers[name]
			results[name] = lifecycle.WindowCheckResult{
				Status: lifecycle.WindowStatusServerDown,
				Host:   strings.TrimSpace(w.String("host")),
				Window: strings.TrimSpace(w.String("window")),
				Detail: "tmux control stream disconnected",
			}
		}
		return results
	}

	parentCtx := ctx
	if parentCtx == nil {
		parentCtx = d.ctx
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	cmdCtx, cancel := context.WithTimeout(parentCtx, 2*time.Second)
	defer cancel()
	out, err := bridge.SendCommand(cmdCtx, fmt.Sprintf("list-windows -a -F %s", tmuxcc.TmuxQuote("#{window_id}|#{window_name}|#{pane_dead}|#{pane_dead_status}")))
	errText := ""
	if err != nil {
		if parentCtx.Err() != nil {
			return results
		}
		errText = err.Error()
	}
	for _, name := range needTmux {
		w := workers[name]
		results[name] = lifecycle.ParseTmuxWindowCheckOutput(out, errText, w.String("window"), w.String("host"))
	}
	return results
}

func (d *Daemon) lookupHostMuxForWorker(w registry.Worker, cfg *config.Config) *remote.HostMux {
	if d.RemoteMux == nil || w == nil {
		return nil
	}
	hostSpec := strings.TrimSpace(w.String("host_alias"))
	if hostSpec == "" {
		hostSpec = strings.TrimSpace(w.String("host"))
	}
	if hostSpec == "" {
		return nil
	}
	rt, err := resolveRemoteTargetSpec(hostSpec, cfg)
	if err != nil {
		return nil
	}
	dialCfg := d.buildRemoteDialOptions(rt)
	if dialCfg.SSHConfig == nil {
		dialCfg.SSHConfig = remote.LoadDefaultSSHConfig()
	}
	resolved, err := dialCfg.SSHConfig.Resolve(rt.dialTarget())
	if err != nil {
		return nil
	}
	return d.RemoteMux.Get(resolved.CanonicalHostKey())
}

// checkWorkersPaneStateBatch captures live pane screens for active local and remote workers
// (preferring PTYHost / tmux -CC / connected HostMux Channel 1, with bounded concurrent
// direct SSH fallback + 60s unreachable-host backoff when HostMux is disconnected)
// and classifies each pane into working / idle / waiting / unknown.
func (d *Daemon) checkWorkersPaneStateBatch(ctx context.Context, workers map[string]registry.Worker) map[string]lifecycle.PaneSnapshot {
	results := make(map[string]lifecycle.PaneSnapshot, len(workers))
	if len(workers) == 0 {
		return results
	}
	parentCtx := ctx
	if parentCtx == nil {
		parentCtx = d.ctx
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	batchCtx, batchCancel := context.WithTimeout(parentCtx, 12*time.Second)
	defer batchCancel()

	cfg := config.Load(d.Home)

	names := make([]string, 0, len(workers))
	for n := range workers {
		names = append(names, n)
	}
	sort.Strings(names)

	type remoteFallbackItem struct {
		name      string
		worker    registry.Worker
		hostLabel string
		win       string
		tmuxSock  string
	}
	type remoteFallbackGroup struct {
		hostSpec string
		tmuxSess string
		items    []remoteFallbackItem
	}
	fallbackGroups := map[string]*remoteFallbackGroup{}
	var resMu sync.Mutex

	for _, name := range names {
		if batchCtx.Err() != nil {
			return results
		}
		w := workers[name]
		host := strings.TrimSpace(w.String("host"))
		hostLabel := strings.TrimSpace(w.String("host_alias"))
		if hostLabel == "" {
			hostLabel = host
		}
		win := strings.TrimSpace(w.String("window"))

		var screen string
		if host != "" {
			if win == "" {
				results[name] = lifecycle.PaneSnapshot{State: lifecycle.PaneStateUnknown, Host: hostLabel}
				continue
			}
			// Fast path: connected HostMux Channel 1 (`tmux.capture_pane`).
			if mux := d.lookupHostMuxForWorker(w, cfg); mux != nil && mux.Connected() {
				cmdCtx, cancel := context.WithTimeout(batchCtx, 3*time.Second)
				resp, herr := mux.SendHostCommand(cmdCtx, "tmux.capture_pane", map[string]any{"target": win, "lines": 40})
				cancel()
				if herr == nil && resp != nil && resp.OK && resp.Payload != nil {
					screen, _ = resp.Payload["output"].(string)
				}
				snap := lifecycle.ClassifyPaneScreen(screen, w.String("agent"))
				snap.Host = hostLabel
				results[name] = snap
				continue
			}
			// Disconnected HostMux: schedule bounded concurrent SSH fallback grouped by hostSpec
			// with cross-tick 60s negative cache so unreachable hosts never stall the scheduler.
			if !d.opts.DisableRemoteMux {
				if hostSpec, tmuxSess, ok := remoteHostSpecForWorker(w); ok {
					grp := fallbackGroups[hostSpec]
					if grp == nil {
						grp = &remoteFallbackGroup{hostSpec: hostSpec, tmuxSess: tmuxSess}
						fallbackGroups[hostSpec] = grp
					}
					grp.items = append(grp.items, remoteFallbackItem{
						name:      name,
						worker:    w,
						hostLabel: hostLabel,
						win:       win,
						tmuxSock:  strings.TrimSpace(w.String("tmux_socket")),
					})
					continue
				}
			}
			results[name] = lifecycle.PaneSnapshot{State: lifecycle.PaneStateUnknown, Host: hostLabel}
			continue
		}

		screen = d.captureSessionScreen(name)
		if screen == "" {
			// Fallback when neither PTYHost nor tmux -CC bridge is attached.
			target := strings.TrimSpace(w.String("pane_id"))
			if target == "" {
				target = win
			}
			if target != "" {
				sock := strings.TrimSpace(w.String("tmux_socket"))
				if sock == "" {
					sock = cfg.TmuxSocket
				}
				if sock != "" || d.tmuxBridge == nil {
					capCtx, cancel := context.WithTimeout(batchCtx, 2*time.Second)
					args := []string{}
					if sock != "" {
						args = append(args, "-L", sock)
					}
					args = append(args, "capture-pane", "-p", "-J", "-S", "-40", "-t", target)
					if out, err := exec.CommandContext(capCtx, "tmux", args...).Output(); err == nil {
						screen = string(out)
					}
					cancel()
				}
			}
		}

		snap := lifecycle.ClassifyPaneScreen(screen, w.String("agent"))
		snap.Host = hostLabel
		results[name] = snap
	}

	if len(fallbackGroups) > 0 {
		d.triggerRemoteReconcile()
		const maxConcurrentHosts = 4
		const unreachableBackoff = 60 * time.Second
		sem := make(chan struct{}, maxConcurrentHosts)
		var wg sync.WaitGroup

		for _, grp := range fallbackGroups {
			grp := grp
			d.remotePaneBackoffMu.Lock()
			backoffUntil := d.remotePaneBackoff[grp.hostSpec]
			d.remotePaneBackoffMu.Unlock()
			if !backoffUntil.IsZero() && time.Now().Before(backoffUntil) {
				resMu.Lock()
				for _, it := range grp.items {
					results[it.name] = lifecycle.PaneSnapshot{State: lifecycle.PaneStateUnknown, Host: it.hostLabel}
				}
				resMu.Unlock()
				continue
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-batchCtx.Done():
					return
				}

				dialCtx, cancel := context.WithTimeout(batchCtx, 5*time.Second)
				cli, closeFn, derr := d.acquireRemoteSSHClient(dialCtx, grp.hostSpec, grp.tmuxSess)
				cancel()
				if derr != nil || cli == nil {
					d.remotePaneBackoffMu.Lock()
					d.remotePaneBackoff[grp.hostSpec] = time.Now().Add(unreachableBackoff)
					d.remotePaneBackoffMu.Unlock()
					resMu.Lock()
					for _, it := range grp.items {
						results[it.name] = lifecycle.PaneSnapshot{State: lifecycle.PaneStateUnknown, Host: it.hostLabel}
					}
					resMu.Unlock()
					return
				}
				defer closeFn()

				d.remotePaneBackoffMu.Lock()
				delete(d.remotePaneBackoff, grp.hostSpec)
				d.remotePaneBackoffMu.Unlock()

				for _, it := range grp.items {
					if batchCtx.Err() != nil {
						return
					}
					capCtx, capCancel := context.WithTimeout(batchCtx, 4*time.Second)
					out, cerr := runRemoteCapturePaneSSH(capCtx, cli, it.tmuxSock, it.win, 40)
					capCancel()
					var snap lifecycle.PaneSnapshot
					if cerr == nil {
						snap = lifecycle.ClassifyPaneScreen(out, it.worker.String("agent"))
					} else {
						snap = lifecycle.PaneSnapshot{State: lifecycle.PaneStateUnknown}
					}
					snap.Host = it.hostLabel
					resMu.Lock()
					results[it.name] = snap
					resMu.Unlock()
				}
			}()
		}
		wg.Wait()
	}

	return results
}

// checkActiveWorkerDialogs runs strict own-workspace trust auto-confirm and
// immediate [curia 异常] permission-dialog alerting for active local & remote workers.
func (d *Daemon) checkActiveWorkerDialogs(ctx context.Context) {
	if d.Registry == nil || d.UMB == nil {
		return
	}
	reg, err := d.Registry.Read()
	if err != nil || reg == nil || len(reg.Workers) == 0 {
		return
	}
	cfg := config.Load(d.Home)
	proj := tui.NewProjector()
	now := time.Now()
	const trustDebounce = 15 * time.Second
	const maxTrustAttempts = 2

	names := make([]string, 0, len(reg.Workers))
	for n := range reg.Workers {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		w := reg.Workers[name]
		st := strings.ToUpper(strings.TrimSpace(w.String("status")))
		if !lifecycle.IsActiveWorkerStatus(st) {
			continue
		}
		host := strings.TrimSpace(w.String("host"))
		isRemote := host != ""
		win := strings.TrimSpace(w.String("window"))

		var screen string
		var mux *remote.HostMux
		if isRemote {
			if win == "" {
				continue
			}
			mux = d.lookupHostMuxForWorker(w, cfg)
			if mux == nil || !mux.Connected() {
				continue
			}
			cmdCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			resp, cerr := mux.SendHostCommand(cmdCtx, "tmux.capture_pane", map[string]any{"target": win, "lines": 40})
			cancel()
			if cerr != nil || resp == nil || !resp.OK || resp.Payload == nil {
				continue
			}
			screen, _ = resp.Payload["output"].(string)
		} else {
			screen = d.captureSessionScreen(name)
		}
		if strings.TrimSpace(screen) == "" {
			continue
		}

		agent := w.String("agent")
		state := proj.Project(screen, agent)
		trustKey := name + "|" + host + "|" + win
		if state.PromptDialog == nil {
			d.trustMu.Lock()
			delete(d.trustSentAt, trustKey)
			delete(d.trustAttempts, trustKey)
			d.trustMu.Unlock()
			continue
		}

		dlg := state.PromptDialog
		hostTag := ""
		if isRemote {
			hostTag = fmt.Sprintf(" (host=%s)", host)
		}
		if tui.IsWorkspaceTrustDialog(dlg) {
			trustPath := tui.ExtractDialogTrustPath(dlg)
			regDir := strings.TrimSpace(w.String("dir"))
			exactMatch := tui.ExactWorkspaceTrustPathMatch(trustPath, regDir, isRemote)
			keys, keysOK := tui.TrustConfirmKeys(agent, dlg, screen)
			if exactMatch && keysOK {
				d.trustMu.Lock()
				lastSent := d.trustSentAt[trustKey]
				attempts := d.trustAttempts[trustKey]
				if !lastSent.IsZero() && now.Sub(lastSent) < trustDebounce {
					d.trustMu.Unlock()
					continue
				}
				if attempts >= maxTrustAttempts {
					d.trustMu.Unlock()
					detail := fmt.Sprintf("workspace trust dialog persisted after %d auto-confirm attempt(s): %s", attempts, trustPath)
					d.alertDaemonBlockedDialog(cfg, name, hostTag, w, detail, "trust-stuck|"+name+"|"+trustPath)
					continue
				}
				d.trustSentAt[trustKey] = now
				d.trustAttempts[trustKey] = attempts + 1
				d.trustMu.Unlock()

				var sendErr error
				if isRemote && mux != nil {
					cmdCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
					resp, serr := mux.SendHostCommand(cmdCtx, "tmux.send_keys", map[string]any{"target": win, "keys": keys})
					cancel()
					if serr != nil {
						sendErr = serr
					} else if resp != nil && !resp.OK {
						sendErr = fmt.Errorf("%s", resp.Error)
					}
				} else {
					_, sendErr = d.sendKeysToSession(name, keys)
				}
				if sendErr == nil {
					d.logLifecycleLine(fmt.Sprintf("[trust-auto] worker=%s host=%s window=%s agent=%s path=%q dir=%q keys=%v attempt=%d",
						name, host, win, agent, trustPath, regDir, keys, attempts+1))
					continue
				}
				d.logLifecycleLine(fmt.Sprintf("[trust-send-error] worker=%s host=%s window=%s agent=%s path=%q err=%v",
					name, host, win, agent, trustPath, sendErr))
				detail := cfg.Tr(
					fmt.Sprintf("目录信任框自动确认发送按键失败（%v）", sendErr),
					fmt.Sprintf("workspace trust auto-confirm failed to send keys (%v)", sendErr),
				)
				d.alertDaemonBlockedDialog(cfg, name, hostTag, w, detail, "trust-send-error|"+name+"|"+util.TruncateRunes(trustPath, 48))
				continue
			}
			reason := fmt.Sprintf("path=%q != registered dir=%q", trustPath, regDir)
			if exactMatch && !keysOK {
				reason = fmt.Sprintf("trust dialog has unsafe selection (path=%q)", trustPath)
			}
			d.logLifecycleLine(fmt.Sprintf("[trust-reject] worker=%s host=%s window=%s agent=%s %s -> alerting secretary",
				name, host, win, agent, reason))
			detail := cfg.Tr(
				fmt.Sprintf("目录信任框未自动确认（%s）", reason),
				fmt.Sprintf("workspace trust dialog NOT auto-confirmed (%s)", reason),
			)
			d.alertDaemonBlockedDialog(cfg, name, hostTag, w, detail, "trust-reject|"+name+"|"+util.TruncateRunes(trustPath+"|"+regDir, 64))
			continue
		}

		detail := strings.TrimSpace(dlg.CommandOrDetail)
		if detail == "" {
			detail = strings.TrimSpace(dlg.Title)
		}
		if detail == "" {
			detail = dlg.Kind
		}
		d.alertDaemonBlockedDialog(cfg, name, hostTag, w, detail, "screen|"+name+"|"+util.TruncateRunes(detail, 64))
	}
}

func (d *Daemon) logLifecycleLine(line string) {
	f, err := os.OpenFile(filepath.Join(d.Home, "lifecycle.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format(time.RFC3339), strings.TrimSpace(line))
}

func (d *Daemon) alertDaemonBlockedDialog(cfg *config.Config, name, hostTag string, w registry.Worker, detail, alertKey string) {
	if w.String("alerted_for") == alertKey {
		return
	}
	_ = d.Registry.Update(func(r *registry.Registry) error {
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
	msg := cfg.Tr(
		fmt.Sprintf("[curia 异常] worker %s%s 窗口里卡在确认框上（未自动确认）：%s", name, hostTag, util.TruncateEllipsis(detail, 140)),
		fmt.Sprintf("[curia error] worker %s%s is waiting on a confirmation dialog in its window (not auto-confirmed): %s", name, hostTag, util.TruncateEllipsis(detail, 140)),
	)
	_, _, _ = d.UMB.Publish(msg, umb.PublishOptions{
		Source:     "system:lifecycle",
		Target:     "secretary",
		Kind:       "error",
		Subtype:    "dialog_blocked",
		Priority:   "urgent",
		WakePolicy: "immediate",
		Key:        "dialog:" + alertKey,
		Ring:       true,
	})
}

// Start launches the HTTP/WS listener, embedded UDS Control Server, fsnotify watcher,
// and in-process lifecycle scheduler, then writes <home>/daemon.json atomically.
func (d *Daemon) Start(parentCtx context.Context) error {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	d.ctx, d.cancel = context.WithCancel(parentCtx)
	d.StartedAt = time.Now().UTC()

	// 1. Bind loopback HTTP listener first so ephemeral port 0 resolves immediately.
	ln, err := net.Listen("tcp", formatHostPort(d.Host, d.Port))
	if err != nil {
		d.cleanupOnStartFailure()
		return fmt.Errorf("listen %s: %w", formatHostPort(d.Host, d.Port), err)
	}
	d.httpLn = ln
	if addr, ok := ln.Addr().(*net.TCPAddr); ok {
		d.Port = addr.Port
	}
	if d.Workbench != nil {
		d.Workbench.Servers.SetDaemonURLOverride(d.URL())
	}

	// 2. Start embedded UDS Control Server in the same process (unless disabled).
	if !d.opts.DisableUDS {
		sockPath := d.opts.ControlSock
		if sockPath == "" {
			sockPath = config.ResolveControlSocketPath(d.Home)
		}
		d.UDS = uds.NewServer(d.Home, sockPath)
		d.UDS.OnWatcherChange = func(owner string, _ bool) {
			if owner == "secretary" && !d.isStopped() {
				d.triggerSecretaryLivenessSync()
			}
		}
		d.UDS.OnWorkerSpawn = d.handleUDSWorkerSpawn
		d.UDS.OnWorkerWake = d.handleUDSWorkerWake
		d.UDS.OnWorkerClose = d.handleUDSWorkerClose
		d.UDS.OnWorkerShelve = d.handleUDSWorkerShelve
		d.UDS.OnWorkerLeftovers = d.handleUDSWorkerLeftovers
		if !d.opts.DisableRemoteMux {
			d.UDS.OnRemoteSync = d.handleRemoteSync
			d.UDS.OnRemoteSyncAttachments = d.handleRemoteSyncAttachments
		}
		d.UDS.OnSecretaryStart = d.handleUDSSecretaryStart
		if err := d.UDS.Start(); err != nil {
			d.cleanupOnStartFailure()
			return fmt.Errorf("start UDS control server: %w", err)
		}
		d.controlSock = d.UDS.SocketPath
		if !d.opts.DisableRemoteMux {
			d.wg.Add(1)
			go d.remoteReconcileLoop()
			d.triggerRemoteReconcile()
		}
	}
	if !d.opts.DisableRemoteMux && !d.opts.DisableRemoteViewAutoRestore {
		d.startRemoteViewRestoreLoop()
	}

	// 3. Subscribe to UMB 0ms in-memory Pub/Sub -> /ws/events.
	d.umbUnsub = d.UMB.Subscribe("", func(ev umb.Event) {
		var m map[string]any
		if b, err := json.Marshal(ev); err == nil {
			_ = json.Unmarshal(b, &m)
		}
		if m == nil {
			m = map[string]any{"id": ev.ID, "text": ev.Text}
		}
		d.Events.Broadcast("umb_event", m, "")
		d.broadcastStateAsync(false, "umb_event", true)
	})

	// Record initial secretary state-file status before starting FSWatch.
	initSecFileStatus := d.readSecretaryStateFileStatus()
	d.secStatusMu.Lock()
	d.secLastStateFileStatus = initSecFileStatus
	d.secStatusMu.Unlock()

	// 4. Start fsnotify event-driven watcher (0.00% CPU idle, zero polling).
	if !d.opts.DisableFSWatch {
		fsw, err := fswatch.New(fswatch.Options{Debounce: 50 * time.Millisecond})
		if err == nil {
			_ = fsw.WatchCuriaHome(d.Home)
			d.FSWatch = fsw
			d.fswUnsub = fsw.Subscribe(func(batch fswatch.BatchEvent) {
				if batch.Has(fswatch.CategoryTranscript) {
					d.handleTranscriptBatch(batch.Paths)
				}
				if batch.Has(fswatch.CategoryQueue) || batch.Has(fswatch.CategoryNotices) {
					d.broadcastQueueUpdated(map[string]any{"source": "fswatch"})
				}
				if batch.Has(fswatch.CategoryRegistry) {
					d.triggerRemoteReconcile()
					d.syncTranscriptWatches()
				}
				if batch.Has(fswatch.CategorySecretary) {
					d.triggerSecretaryLivenessSync()
					d.syncTranscriptWatches()
					d.handleSecretaryStateChange(batch.Paths)
				}
				d.broadcastStateAsync(false, "fswatch", true)
			})
			d.syncTranscriptWatches()
			if d.opts.TranscriptPollInterval >= 0 {
				d.wg.Add(1)
				go d.transcriptWatchLoop()
			}
		}
	}

	// 5. Optional tmux -CC attachment (if provided or explicitly requested).
	if d.tmuxBridge != nil {
		d.AttachTmuxBridge(d.tmuxBridge, d.tmuxOwned)
	} else if d.opts.EnableTmuxCC {
		cfg := config.Load(d.Home)
		if client, err := tmuxcc.StartLocal(tmuxcc.LocalOptions{
			Session:         cfg.TmuxSession,
			SocketName:      cfg.TmuxSocket,
			CreateIfMissing: false,
		}); err == nil {
			client.EnableAutoMute(d.ctx, 5)
			d.AttachTmuxBridge(client, true)
		}
	}

	// 6. Start embedded lifecycle scheduler goroutine (replaces standalone Python lifecycle process).
	if !d.opts.DisableLifecycle {
		d.Lifecycle.Start(d.ctx)
	}

	// 6b. Record initial secretary liveness and start lightweight event+periodic liveness loop.
	initSecStatus := d.secretaryMeta(nil).String("status")
	d.secStatusMu.Lock()
	d.secLastKnownStatus = initSecStatus
	d.secStatusMu.Unlock()
	d.wg.Add(1)
	go d.secretaryLivenessLoop()

	// 6c. Start throttled single-flight background refresher for agy-quota.json (when agy is available).
	if d.shouldRunAgyQuotaRefresher() {
		d.wg.Add(1)
		go d.agyQuotaRefreshLoop()
	}

	// 7. Start HTTP/WS server.
	d.httpSrv = &http.Server{
		Handler:           http.HandlerFunc(d.serveHTTP),
		ReadHeaderTimeout: 10 * time.Second,
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		_ = d.httpSrv.Serve(d.httpLn)
	}()

	// 8. Atomically write daemon.json (0600).
	if err := d.writeDaemonInfo(); err != nil {
		_ = d.Stop()
		return err
	}
	return nil
}

func (d *Daemon) cleanupOnStartFailure() {
	if d.httpLn != nil {
		_ = d.httpLn.Close()
		d.httpLn = nil
	}
	if d.UDS != nil {
		_ = d.UDS.Close()
		d.UDS = nil
	}
	if d.FSWatch != nil {
		_ = d.FSWatch.Close()
		d.FSWatch = nil
	}
	if d.UMB != nil {
		_ = d.UMB.Close()
	}
	if d.Workbench != nil {
		d.Workbench.Close()
	}
}

// Stop gracefully shuts down all listeners, WebSocket clients, PTYs, shells,
// fswatch, lifecycle scheduler, UDS server, and removes daemon.json if owned by this PID.
// Safe to call concurrently; guarantees zero goroutine leaks.
func (d *Daemon) Stop() error {
	d.stopOnce.Do(func() {
		d.stopped.Store(true)
		d.stopAllLiveStreams()
		d.stopPendingStateBroadcast()
		if d.pluginWidgets != nil {
			d.pluginWidgets.Stop()
		}
		if d.cancel != nil {
			d.cancel()
		}
		if d.umbUnsub != nil {
			d.umbUnsub()
			d.umbUnsub = nil
		}
		if d.fswUnsub != nil {
			d.fswUnsub()
			d.fswUnsub = nil
		}
		d.tmuxMu.Lock()
		if d.tmuxUnsub != nil {
			d.tmuxUnsub()
			d.tmuxUnsub = nil
		}
		if d.tmuxWatchCh != nil {
			close(d.tmuxWatchCh)
			d.tmuxWatchCh = nil
		}
		bridge := d.tmuxBridge
		owned := d.tmuxOwned
		d.tmuxBridge = nil
		d.tmuxMu.Unlock()
		if owned && bridge != nil {
			_ = bridge.Close()
		}

		if d.FSWatch != nil {
			_ = d.FSWatch.Close()
		}
		if d.Lifecycle != nil {
			d.Lifecycle.Stop()
		}

		// Close all active WebSockets immediately so HTTP handlers unwind promptly.
		d.Events.CloseAll()
		d.wsMu.Lock()
		for ws := range d.activeWS {
			ws.Abort()
		}
		d.wsMu.Unlock()

		// Terminate all managed PTYs & standalone shells cleanly.
		d.PTYHost.ShutdownAll()
		d.Shells.ShutdownAll()

		if d.httpSrv != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = d.httpSrv.Shutdown(shutCtx)
			cancel()
		}
		if d.httpLn != nil {
			_ = d.httpLn.Close()
		}
		if d.RemoteMux != nil {
			d.RemoteMux.CloseAll()
		}
		d.wg.Wait()

		if d.UDS != nil {
			_ = d.UDS.Close()
		}
		if d.UMB != nil {
			_ = d.UMB.Close()
		}
		if d.Workbench != nil {
			d.Workbench.Close()
		}
		d.removeDaemonInfo()
	})
	return nil
}

func (d *Daemon) isStopped() bool {
	return d.stopped.Load()
}

func (d *Daemon) trackWS(ws *WSConn) {
	d.wsMu.Lock()
	d.activeWS[ws] = struct{}{}
	d.wsMu.Unlock()
}

func (d *Daemon) untrackWS(ws *WSConn) {
	d.wsMu.Lock()
	delete(d.activeWS, ws)
	d.wsMu.Unlock()
}

func (d *Daemon) writeDaemonInfo() error {
	info := DaemonInfo{
		PID:         os.Getpid(),
		Host:        d.Host,
		Port:        d.Port,
		URL:         d.URL(),
		TokenFile:   d.TokenFile,
		ControlSock: d.controlSock,
		StartedAt:   d.StartedAt.Format(time.RFC3339),
		Version:     DaemonAPIVersion,
		Runtime:     "go",
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(d.Home, "daemon.json"), append(b, '\n'), 0o600)
}

func (d *Daemon) removeDaemonInfo() {
	p := filepath.Join(d.Home, "daemon.json")
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var info DaemonInfo
	if json.Unmarshal(b, &info) == nil && info.PID == os.Getpid() {
		_ = os.Remove(p)
	}
}

func (d *Daemon) detectTmuxVersion() string {
	d.tmuxVersionOnce.Do(func() {
		// Detect once on demand — NEVER fork tmux on idle ticks!
		// Only run if tmux binary exists in PATH.
		if _, err := exec.LookPath("tmux"); err != nil {
			d.tmuxVersionVal = ""
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "tmux", "-V").Output()
		if err == nil {
			d.tmuxVersionVal = strings.TrimSpace(string(out))
		}
	})
	return d.tmuxVersionVal
}

func (d *Daemon) markTodayCacheDirty() {
	d.todayCacheDirty.Store(true)
}

func (d *Daemon) flushTodayCacheIfDirty(force bool) {
	if !d.todayCacheDirty.Load() {
		return
	}
	d.todayCacheMu.Lock()
	defer d.todayCacheMu.Unlock()
	if !d.todayCacheDirty.Load() {
		return
	}
	minInterval := d.Events.ThrottleInterval()
	if !force && minInterval > 0 && !d.lastTodayCacheInvalAt.IsZero() && time.Since(d.lastTodayCacheInvalAt) < minInterval {
		return
	}
	if !d.todayCacheDirty.Swap(false) {
		return
	}
	d.lastTodayCacheInvalAt = time.Now()
	if inv, ok := d.Providers.Usage.(interface{ InvalidateTodayCache() }); ok {
		inv.InvalidateTodayCache()
	}
}

func (d *Daemon) stopPendingStateBroadcast() {
	d.stateBroadcastMu.Lock()
	if d.stateBroadcastTimer != nil {
		d.stateBroadcastTimer.Stop()
		d.stateBroadcastTimer = nil
	}
	d.stateBroadcastPending = false
	d.stateBroadcastMu.Unlock()
}

func (d *Daemon) nextStateBroadcastDelayLocked(urgent bool) time.Duration {
	if urgent {
		return 0
	}
	delay := d.Events.NextStateBroadcastDelay(false)
	throttle := d.Events.ThrottleInterval()
	if throttle > 0 && !d.stateBroadcastLastAt.IsZero() {
		elapsed := time.Since(d.stateBroadcastLastAt)
		if elapsed < throttle {
			if rem := throttle - elapsed; rem > delay {
				delay = rem
			}
		}
	}
	return delay
}

func (d *Daemon) runPendingStateBroadcast() {
	d.stateBroadcastMu.Lock()
	d.stateBroadcastTimer = nil
	if d.isStopped() || !d.stateBroadcastPending {
		d.stateBroadcastPending = false
		d.stateBroadcastMu.Unlock()
		return
	}
	if d.Events.ClientCount() == 0 {
		d.stateBroadcastPending = false
		d.stateBroadcastMu.Unlock()
		return
	}
	if delay := d.nextStateBroadcastDelayLocked(false); delay > 0 {
		d.stateBroadcastTimer = time.AfterFunc(delay, d.runPendingStateBroadcast)
		d.stateBroadcastMu.Unlock()
		return
	}
	reason := d.stateBroadcastReason
	dedup := d.stateBroadcastDedup
	d.stateBroadcastPending = false
	d.stateBroadcastLastAt = time.Now()
	d.wg.Add(1)
	d.stateBroadcastMu.Unlock()
	defer d.wg.Done()

	if d.isStopped() || d.Events.ClientCount() == 0 {
		return
	}
	d.flushTodayCacheIfDirty(true)
	snap := d.StateSnapshot(false)
	d.Events.BroadcastStateUpdated(snap, false, reason, dedup)
}

func (d *Daemon) broadcastStateAsync(urgent bool, reason string, dedup bool) {
	if d.isStopped() || d.Events.ClientCount() == 0 {
		return
	}
	d.stateBroadcastMu.Lock()
	if d.isStopped() {
		d.stateBroadcastMu.Unlock()
		return
	}
	if !urgent {
		if delay := d.nextStateBroadcastDelayLocked(false); delay > 0 {
			if !d.stateBroadcastPending {
				d.stateBroadcastPending = true
				d.stateBroadcastReason = reason
				d.stateBroadcastDedup = dedup
			} else {
				d.stateBroadcastReason = reason
				d.stateBroadcastDedup = d.stateBroadcastDedup && dedup
			}
			if d.stateBroadcastTimer == nil {
				d.stateBroadcastTimer = time.AfterFunc(delay, d.runPendingStateBroadcast)
			}
			d.stateBroadcastMu.Unlock()
			return
		}
	}
	if d.stateBroadcastTimer != nil {
		d.stateBroadcastTimer.Stop()
		d.stateBroadcastTimer = nil
	}
	d.stateBroadcastPending = false
	d.stateBroadcastLastAt = time.Now()
	d.stateBroadcastMu.Unlock()

	d.flushTodayCacheIfDirty(true)
	snap := d.StateSnapshot(false)
	d.Events.BroadcastStateUpdated(snap, urgent, reason, dedup)
}

func (d *Daemon) broadcastQueueUpdated(extra map[string]any) {
	qSnap, _ := d.Queue.LoadQueue()
	nSnap, _ := d.Queue.LoadNotices()
	payload := map[string]any{
		"queue":     slimQueuePayload(qSnap, false),
		"notices":   slimNoticesPayload(nSnap, false),
		"decisions": buildDecisions(qSnap),
		"todos":     buildTodos(nSnap),
	}
	for k, v := range extra {
		payload[k] = v
	}
	d.Events.Broadcast("queue.updated", payload, "")
}

// ---------- State & Server Info Builders ----------

// ServerInfo builds the GET /api/server/info payload (uptime_sec is strictly int).
func (d *Daemon) ServerInfo() map[string]any {
	cfg := config.Load(d.Home)
	reg, _ := d.Registry.Read()
	hostname, _ := os.Hostname()
	serverID := hostname
	if v, ok := cfg.Raw["server_id"].(string); ok && strings.TrimSpace(v) != "" {
		serverID = strings.TrimSpace(v)
	}
	if serverID == "" {
		serverID = "local"
	}
	uptime := int(time.Since(d.StartedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	return map[string]any{
		"server_id":    serverID,
		"hostname":     hostname,
		"platform":     runtime.GOOS,
		"version":      DaemonAPIVersion,
		"tmux_version": d.detectTmuxVersion(),
		"session_name": cfg.TmuxSession,
		"home":         d.Home,
		"daemon_url":   d.URL(),
		"capabilities": append([]string(nil), DaemonCapabilities...),
		"remote_hosts": collectRemoteHosts(reg),
		"uptime_sec":   uptime,
	}
}

func collectRemoteHosts(reg *registry.Registry) []map[string]any {
	if reg == nil {
		return []map[string]any{}
	}
	byHost := map[string]map[string]any{}
	for name, w := range reg.Workers {
		h := w.String("host")
		if h == "" {
			continue
		}
		entry, ok := byHost[h]
		if !ok {
			alias := w.String("host_alias")
			if alias == "" {
				alias = h
			}
			entry = map[string]any{
				"host":    h,
				"alias":   alias,
				"workers": []string{},
			}
			byHost[h] = entry
		}
		entry["workers"] = append(entry["workers"].([]string), name)
	}
	keys := make([]string, 0, len(byHost))
	for k := range byHost {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		sort.Strings(byHost[k]["workers"].([]string))
		out = append(out, byHost[k])
	}
	return out
}

func slimQueuePayload(q queue.QueueSnapshot, full bool) map[string]any {
	doneTotal := len(q.Done)
	done := q.Done
	if !full && len(done) > stateDoneLimit {
		done = done[:stateDoneLimit]
	}
	return map[string]any{
		"todo":       nonNilQueueItems(q.Todo),
		"doing":      nonNilQueueItems(q.Doing),
		"later":      nonNilQueueItems(q.Later),
		"ideas":      nonNilQueueItems(q.Ideas),
		"done":       nonNilQueueItems(done),
		"done_total": doneTotal,
	}
}

func nonNilQueueItems(in []queue.QueueItem) []queue.QueueItem {
	if in == nil {
		return []queue.QueueItem{}
	}
	return in
}

func slimNoticesPayload(n queue.NoticeSnapshot, full bool) map[string]any {
	doneTotal := len(n.Done)
	done := n.Done
	if !full && len(done) > stateDoneLimit {
		done = done[:stateDoneLimit]
	}
	open := n.Open
	if open == nil {
		open = []queue.NoticeItem{}
	}
	if done == nil {
		done = []queue.NoticeItem{}
	}
	return map[string]any{
		"open":       open,
		"done":       done,
		"done_total": doneTotal,
	}
}

func buildDecisions(q queue.QueueSnapshot) []map[string]any {
	out := []map[string]any{}
	add := func(sec string, items []queue.QueueItem) {
		for _, it := range items {
			id := ""
			if it.Num != nil {
				id = fmt.Sprintf("q-%d", *it.Num)
			}
			out = append(out, map[string]any{
				"id":       id,
				"num":      it.Num,
				"number":   it.Num,
				"section":  sec,
				"worker":   it.Worker,
				"text":     it.Text,
				"question": it.Text,
				"details":  []string{},
				"options":  []any{},
				"priority": it.Priority,
				"asked_at": it.AskedAt,
				"status":   "pending",
			})
		}
	}
	add("doing", q.Doing)
	add("todo", q.Todo)
	return out
}

func buildTodos(n queue.NoticeSnapshot) []map[string]any {
	out := make([]map[string]any, 0, len(n.Open))
	for _, it := range n.Open {
		out = append(out, map[string]any{
			"num":    it.Num,
			"number": it.Num,
			"worker": it.Worker,
			"text":   it.Text,
			"status": "open",
		})
	}
	return out
}

func (d *Daemon) listWorkers(reg *registry.Registry) []map[string]any {
	if reg == nil {
		reg, _ = d.Registry.Read()
	}
	if reg == nil {
		return []map[string]any{}
	}
	names := make([]string, 0, len(reg.Workers))
	for n := range reg.Workers {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, n := range names {
		w := reg.Workers[n]
		m := map[string]any{"name": n}
		for k, v := range w {
			m[k] = v
		}
		out = append(out, m)
	}
	return out
}

func (d *Daemon) secretaryMeta(cfg *config.Config) registry.Worker {
	if cfg == nil {
		cfg = config.Load(d.Home)
	}
	eng := strings.TrimSpace(cfg.SecretaryAgent)
	if eng == "" {
		eng = "claude"
	}
	meta := registry.Worker{
		"agent": eng,
		"dir":   d.Home,
	}

	var sid string
	var status string
	if strings.EqualFold(eng, "agy") {
		for _, fname := range []string{"agy-secretary-state.json", "secretary-agy.json"} {
			b, err := os.ReadFile(filepath.Join(d.Home, fname))
			if err != nil {
				continue
			}
			var state map[string]any
			if json.Unmarshal(b, &state) != nil {
				continue
			}
			if s, ok := state["session_id"].(string); ok && strings.TrimSpace(s) != "" && sid == "" {
				sid = strings.TrimSpace(s)
			}
			if st, ok := state["status"].(string); ok && strings.TrimSpace(st) != "" && status == "" {
				status = strings.TrimSpace(st)
			}
			if pane, ok := state["pane"].(string); ok && strings.TrimSpace(pane) != "" {
				if _, exists := meta["pane"]; !exists {
					meta["pane"] = strings.TrimSpace(pane)
				}
			}
			if sid != "" {
				break
			}
		}
	}
	if sid == "" {
		if b, err := os.ReadFile(filepath.Join(d.Home, "secretary.session")); err == nil {
			if s := strings.TrimSpace(string(b)); s != "" {
				sid = s
			}
		}
	}
	if sid != "" {
		meta["session_id"] = sid
		meta["session"] = sid
	}

	model := ""
	if cfg.Raw != nil {
		if strings.EqualFold(eng, "agy") {
			if v, ok := cfg.Raw["agy_secretary_model"].(string); ok {
				model = strings.TrimSpace(v)
			}
		}
		if model == "" {
			if v, ok := cfg.Raw["secretary_model"].(string); ok {
				model = strings.TrimSpace(v)
			}
		}
	}
	if model != "" {
		meta["model"] = model
	}

	meta["status"] = d.resolveSecretaryStatus(status)
	return meta
}

func isAuxiliaryTmuxPaneRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "sidebar", "worker-sidebar", "notices", "queue", "status", "reminders":
		return true
	default:
		return false
	}
}

func effectiveTmuxPaneRole(role1, role2, startCmd string) string {
	role := strings.TrimSpace(role1)
	if role == "" {
		role = strings.TrimSpace(role2)
	}
	if role == "" && strings.TrimSpace(startCmd) != "" {
		if m := reTmuxDashShowCmd.FindStringSubmatch(startCmd); len(m) >= 1 {
			if len(m) > 1 && m[1] != "" {
				return m[1]
			}
			return "status"
		}
		if reTmuxSidebarShowCmd.MatchString(startCmd) {
			return "worker-sidebar"
		}
	}
	return role
}

func (d *Daemon) invalidateSecretaryTmuxCache() {
	d.secTmuxCacheMu.Lock()
	d.secTmuxCacheGen++
	d.secTmuxCacheValid = false
	d.secTmuxCacheMu.Unlock()
}

func (d *Daemon) triggerSecretaryLivenessSync() {
	if d.isStopped() || d.secLivenessCh == nil {
		return
	}
	select {
	case d.secLivenessCh <- struct{}{}:
	default:
	}
}

func (d *Daemon) hasLiveTmuxCCSecretaryPane() bool {
	d.tmuxMu.RLock()
	bridge := d.tmuxBridge
	d.tmuxMu.RUnlock()
	if bridge == nil || !bridge.Connected() {
		d.invalidateSecretaryTmuxCache()
		return false
	}

	d.secTmuxCacheMu.Lock()
	if d.secTmuxCacheValid && time.Since(d.secTmuxCacheAt) < secretaryTmuxPaneCacheTTL {
		val := d.secTmuxCacheVal
		d.secTmuxCacheMu.Unlock()
		return val
	}
	gen := d.secTmuxCacheGen
	d.secTmuxCacheMu.Unlock()

	parentCtx := d.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 1500*time.Millisecond)
	defer cancel()
	out, err := bridge.SendCommand(ctx, fmt.Sprintf("list-panes -s -F %s", tmuxcc.TmuxQuote("#{pane_id}|#{window_name}|#{@curia-worker}|#{@curia-role}|#{@curia_role}|#{pane_dead}|#{pane_start_command}")))
	alive := false
	if err == nil {
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			parts := strings.SplitN(strings.TrimSpace(line), "|", 7)
			if len(parts) < 6 || !strings.HasPrefix(parts[0], "%") {
				continue
			}
			if strings.TrimSpace(parts[5]) == "1" {
				continue
			}
			startCmd := ""
			if len(parts) >= 7 {
				startCmd = parts[6]
			}
			role := effectiveTmuxPaneRole(parts[3], parts[4], startCmd)
			if isAuxiliaryTmuxPaneRole(role) {
				continue
			}
			if role == "secretary" {
				alive = true
				break
			}
			if role == "" && (parts[1] == "secretary" || parts[2] == "secretary") {
				alive = true
				break
			}
		}
	}

	d.secTmuxCacheMu.Lock()
	if d.secTmuxCacheGen == gen {
		d.secTmuxCacheValid = true
		d.secTmuxCacheVal = alive
		d.secTmuxCacheAt = time.Now()
	}
	d.secTmuxCacheMu.Unlock()
	return alive
}

// secretaryAlive checks real secretary liveness across live PTY, connected tmux -CC
// secretary pane, active UDS watcher, watch locks, and live PIDs in runtime state files.
func (d *Daemon) secretaryAlive() bool {
	if d.PTYHost != nil {
		if sess := d.PTYHost.GetSession("secretary"); sess != nil && sess.IsAlive() {
			return true
		}
	}
	if d.hasLiveTmuxCCSecretaryPane() {
		return true
	}
	if d.UDS != nil && d.UDS.HasActiveWatcher("secretary") {
		return true
	}
	return uds.CheckSecretaryHomeAlive(d.Home)
}

func (d *Daemon) secretaryAutostartTimeout() time.Duration {
	if d.opts.SecretaryAutostartTimeout > 0 {
		return d.opts.SecretaryAutostartTimeout
	}
	return defaultSecretaryAutostartTimeout
}

func (d *Daemon) secretaryAutostartCooldown() time.Duration {
	if d.opts.SecretaryAutostartCooldown > 0 {
		return d.opts.SecretaryAutostartCooldown
	}
	return defaultSecretaryAutostartCooldown
}

func (d *Daemon) secretaryLivenessInterval() time.Duration {
	if d.opts.SecretaryLivenessInterval > 0 {
		return d.opts.SecretaryLivenessInterval
	}
	return defaultSecretaryLivenessInterval
}

func (d *Daemon) memoryTidyCooldown() time.Duration {
	if d.opts.MemoryTidyCooldown > 0 {
		return d.opts.MemoryTidyCooldown
	}
	return defaultMemoryTidyCooldown
}

func (d *Daemon) memoryTidyNow() time.Time {
	if d.opts.Clock != nil {
		return d.opts.Clock.Now()
	}
	return time.Now()
}

func isTerminalWorkerStatusForTidy(st string) bool {
	switch st {
	case "DONE", "SHELVED", "CLOSED", "ARCHIVED", "EXITED", "FAILED":
		return true
	default:
		return false
	}
}

// isActiveWorkerStatusForTidy reports whether a worker status represents an active/in-flight
// worker that should prevent rotating the secretary session during memory tidying.
func isActiveWorkerStatusForTidy(status string) bool {
	st := strings.ToUpper(strings.TrimSpace(status))
	if isTerminalWorkerStatusForTidy(st) {
		return false
	}
	if st == "" || lifecycle.IsActiveWorkerStatus(st) {
		return true
	}
	switch st {
	case "WAITING", "WAITING_PERMISSION", "DISCUSS", "DISCUSSING", "NEED_DECISION", "BLOCKED", "API_ERROR":
		return true
	default:
		return false
	}
}

func isActiveWorkerForTidy(w registry.Worker) bool {
	if w == nil {
		return false
	}
	st := strings.ToUpper(strings.TrimSpace(w.String("status")))
	if isTerminalWorkerStatusForTidy(st) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(w.String("mode")), "discuss") {
		return true
	}
	return isActiveWorkerStatusForTidy(st)
}

func (d *Daemon) countActiveWorkersForTidy() int {
	if d.Registry == nil {
		return 0
	}
	reg, err := d.Registry.Read()
	if err != nil || reg == nil {
		return 0
	}
	count := 0
	for _, w := range reg.Workers {
		if isActiveWorkerForTidy(w) {
			count++
		}
	}
	return count
}

func (d *Daemon) resolveSecretaryStatus(rawStatus string) string {
	if d.secretaryAlive() {
		d.secStartMu.Lock()
		d.secStarting = false
		d.secStartMu.Unlock()
		switch strings.ToLower(strings.TrimSpace(rawStatus)) {
		case "running", "busy", "working":
			return "RUNNING"
		case "waiting":
			return "WAITING"
		case "", "idle", "exited", "stopped":
			return "IDLE"
		default:
			return strings.ToUpper(strings.TrimSpace(rawStatus))
		}
	}
	d.secStartMu.Lock()
	starting := d.secStarting
	if starting && !d.secStartRequestedAt.IsZero() && time.Since(d.secStartRequestedAt) >= d.secretaryAutostartTimeout() {
		d.secStarting = false
		starting = false
	}
	d.secStartMu.Unlock()
	if starting {
		return "STARTING"
	}
	return "EXITED"
}

func (d *Daemon) broadcastSecretaryStatusUpdate(reason string) {
	if d.isStopped() {
		return
	}
	if d.Events.ClientCount() == 0 {
		curStatus := d.secretaryMeta(nil).String("status")
		d.secStatusMu.Lock()
		d.secLastKnownStatus = curStatus
		d.secStatusMu.Unlock()
		return
	}
	cfg := config.Load(d.Home)
	reg, _ := d.Registry.Read()
	sessions := d.listSessions(cfg, reg)
	if len(sessions) > 0 {
		if st, ok := sessions[0]["status"].(string); ok {
			d.secStatusMu.Lock()
			d.secLastKnownStatus = st
			d.secStatusMu.Unlock()
		}
	}
	d.Events.Broadcast("sessions_updated", map[string]any{
		"sessions": sessions,
		"reason":   reason,
	}, "secretary")
	d.broadcastStateAsync(true, reason, true)
}

func (d *Daemon) syncSecretaryLiveness(reason string) {
	if d.isStopped() {
		return
	}
	cur := d.secretaryMeta(nil).String("status")
	d.secStatusMu.Lock()
	changed := cur != d.secLastKnownStatus
	if changed {
		d.secLastKnownStatus = cur
	}
	d.secStatusMu.Unlock()
	if changed {
		d.broadcastSecretaryStatusUpdate(reason)
	}
}

func (d *Daemon) secretaryLivenessLoop() {
	defer d.wg.Done()
	var tickCh <-chan time.Time
	if d.opts.SecretaryLivenessInterval >= 0 {
		ticker := time.NewTicker(d.secretaryLivenessInterval())
		defer ticker.Stop()
		tickCh = ticker.C
	}
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-tickCh:
			if d.Events.ClientCount() == 0 {
				continue
			}
			d.syncSecretaryLiveness("secretary.liveness_check")
		case <-d.secLivenessCh:
			d.syncSecretaryLiveness("secretary.event")
		}
	}
}

var secretaryAutostartStripEnvPrefixes = []string{
	"CURIA_HOME=",
	"TMUX=",
	"TMUX_PANE=",
	"CURIA_SECRETARY=",
	"CURIA_SECRETARY_AGENT=",
	"CURIA_WORKER=",
	"CURIA_REMOTE=",
	"CURIA_BRIDGE_SOCK=",
	"CURIA_BRIDGE_TOKEN=",
	"ANTIGRAVITY_CONVERSATION_ID=",
	"ANTIGRAVITY_ROOT_CONVERSATION_ID=",
	"CLAUDE_CODE_SESSION_ID=",
	"CLAUDECODE=",
}

func buildSecretaryAutostartEnv(baseEnv []string, home string) []string {
	env := make([]string, 0, len(baseEnv)+1)
	for _, kv := range baseEnv {
		strip := false
		for _, prefix := range secretaryAutostartStripEnvPrefixes {
			if strings.HasPrefix(kv, prefix) {
				strip = true
				break
			}
		}
		if strip {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "CURIA_HOME="+home)
	return env
}

func buildSecretaryAutostartCmd(ctx context.Context, home string) (*exec.Cmd, error) {
	exe, err := util.ResolveCuriaBin("", true)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, exe, "start", "-d", "--host", "tmux")
	cmd.Env = buildSecretaryAutostartEnv(os.Environ(), home)
	return cmd, nil
}

func (d *Daemon) defaultStartSecretary(ctx context.Context, home string) error {
	cmdCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd, err := buildSecretaryAutostartCmd(cmdCtx, home)
	if err != nil {
		return err
	}
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%w: %s", runErr, msg)
		}
		return runErr
	}
	return nil
}

// maybeAutoStartSecretary triggers a single-flight, debounced background launch of
// `curia start -d --host tmux` when the secretary is offline. Safe to call concurrently.
func (d *Daemon) maybeAutoStartSecretary() (autostart bool, status string) {
	if d.isStopped() || d.secretaryAlive() {
		return false, ""
	}
	now := time.Now()
	timeout := d.secretaryAutostartTimeout()
	cooldown := d.secretaryAutostartCooldown()

	d.secStartMu.Lock()
	if d.secStarting {
		if now.Sub(d.secStartRequestedAt) < timeout {
			d.secStartMu.Unlock()
			return true, "STARTING"
		}
		d.secStarting = false
	}
	if !d.secLastStartAttempt.IsZero() && now.Sub(d.secLastStartAttempt) < cooldown {
		d.secStartMu.Unlock()
		return false, "EXITED"
	}
	d.secStartGen++
	gen := d.secStartGen
	d.secStarting = true
	d.secStartRequestedAt = now
	d.secLastStartAttempt = now
	d.secLastStartErr = ""
	deadlineAt := now.Add(timeout)
	d.secStartMu.Unlock()

	d.broadcastSecretaryStatusUpdate("secretary.autostart_starting")

	startFn := d.opts.StartSecretaryFn
	if startFn == nil {
		startFn = d.defaultStartSecretary
	}
	parentCtx := d.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		startCtx, startCancel := context.WithDeadline(parentCtx, deadlineAt)
		err := startFn(startCtx, d.Home)
		startCancel()
		if err != nil {
			d.secStartMu.Lock()
			stale := d.secStartGen != gen
			if !stale {
				d.secStarting = false
				d.secLastStartErr = err.Error()
			}
			d.secStartMu.Unlock()
			if !stale {
				d.logLifecycleLine(fmt.Sprintf("[secretary-autostart] failed to start secretary: %v", err))
				d.broadcastSecretaryStatusUpdate("secretary.autostart_failed")
			}
			return
		}
		// Wait up to the unified deadlineAt for the detached secretary process / watcher to
		// become alive so status transitions promptly from STARTING -> IDLE/RUNNING (or EXITED).
		finishReady := func() {
			d.secStartMu.Lock()
			stale := d.secStartGen != gen
			if !stale {
				d.secStarting = false
			}
			d.secStartMu.Unlock()
			if !stale {
				d.broadcastSecretaryStatusUpdate("secretary.autostart_ready")
			}
		}
		finishTimeout := func() {
			d.secStartMu.Lock()
			stale := d.secStartGen != gen
			if !stale {
				d.secStarting = false
				d.secLastStartErr = "timed out waiting for secretary to come alive"
			}
			d.secStartMu.Unlock()
			if !stale {
				d.logLifecycleLine("[secretary-autostart] timed out waiting for secretary to come alive")
				d.broadcastSecretaryStatusUpdate("secretary.autostart_timeout")
			}
		}
		if d.secretaryAlive() {
			finishReady()
			return
		}
		remaining := time.Until(deadlineAt)
		if remaining <= 0 {
			finishTimeout()
			return
		}
		deadline := time.NewTimer(remaining)
		defer deadline.Stop()
		poll := time.NewTicker(100 * time.Millisecond)
		defer poll.Stop()
		for {
			d.secStartMu.Lock()
			superseded := d.secStartGen != gen
			d.secStartMu.Unlock()
			if superseded {
				return
			}
			if d.secretaryAlive() {
				finishReady()
				return
			}
			select {
			case <-parentCtx.Done():
				return
			case <-deadline.C:
				finishTimeout()
				return
			case <-poll.C:
			}
		}
	}()

	return true, "STARTING"
}

func attachSessionMetrics(item map[string]any, m *usage.SessionMetrics) {
	if item == nil || m == nil {
		return
	}
	item["metrics"] = m
	if m.ContextPct != nil {
		item["context_pct"] = *m.ContextPct
	}
	if m.ContextTokens != nil {
		item["context_tokens"] = *m.ContextTokens
	}
	if m.ContextWindow != nil {
		item["context_window"] = *m.ContextWindow
	}
	if m.CacheHitRate != nil {
		item["cache_hit_rate"] = *m.CacheHitRate
	}
	if m.TokensTotal != nil {
		item["tokens_total"] = *m.TokensTotal
	}
	if m.TokenBreakdown != nil {
		item["token_breakdown"] = m.TokenBreakdown
	}
}

func (d *Daemon) sessionMetricsFor(sname, eng string, meta registry.Worker) *usage.SessionMetrics {
	if d == nil || meta == nil {
		return nil
	}
	smp, ok := d.Providers.Usage.(SessionMetricsProvider)
	if !ok {
		return nil
	}
	sid := strings.TrimSpace(meta.String("session_id"))
	if sid == "" {
		sid = strings.TrimSpace(meta.String("session"))
	}
	tp := strings.TrimSpace(meta.String("transcript_path"))
	if sid == "" && tp == "" {
		return nil
	}
	if eng == "" {
		eng = strings.TrimSpace(meta.String("agent"))
	}
	return smp.SessionMetrics(d.Home, eng, sid, strings.TrimSpace(meta.String("model")), tp)
}

func mergeSessionMetrics(live usage.SessionMetrics, fresh *usage.SessionMetrics) usage.SessionMetrics {
	if fresh == nil {
		return live
	}
	preferFresh := false
	if fresh.TokensTotal != nil {
		if live.TokensTotal == nil || *fresh.TokensTotal >= *live.TokensTotal {
			preferFresh = true
		}
	} else if live.TokensTotal == nil && fresh.ContextTokens != nil {
		preferFresh = true
	}

	pickInt := func(a, b *int64) *int64 {
		if preferFresh {
			if b != nil {
				return b
			}
			return a
		}
		if a != nil {
			return a
		}
		return b
	}
	pickFloat := func(a, b *float64) *float64 {
		if preferFresh {
			if b != nil {
				return b
			}
			return a
		}
		if a != nil {
			return a
		}
		return b
	}
	merged := usage.SessionMetrics{
		ContextPct:    pickFloat(live.ContextPct, fresh.ContextPct),
		ContextTokens: pickInt(live.ContextTokens, fresh.ContextTokens),
		ContextWindow: pickInt(live.ContextWindow, fresh.ContextWindow),
		CacheHitRate:  pickFloat(live.CacheHitRate, fresh.CacheHitRate),
		TokensTotal:   pickInt(live.TokensTotal, fresh.TokensTotal),
	}
	if preferFresh {
		if fresh.TokenBreakdown != nil {
			merged.TokenBreakdown = fresh.TokenBreakdown
		} else {
			merged.TokenBreakdown = live.TokenBreakdown
		}
	} else if live.TokenBreakdown != nil {
		merged.TokenBreakdown = live.TokenBreakdown
	} else {
		merged.TokenBreakdown = fresh.TokenBreakdown
	}
	return merged
}

func (d *Daemon) enrichTurnsWithMetrics(sname, eng string, meta registry.Worker, resp map[string]any) {
	if d == nil || resp == nil {
		return
	}
	fresh := d.sessionMetricsFor(sname, eng, meta)
	var live usage.SessionMetrics
	hasLive := false
	switch v := resp["live_metrics"].(type) {
	case usage.SessionMetrics:
		live = v
		hasLive = v.ContextTokens != nil || v.ContextPct != nil || v.TokensTotal != nil || v.CacheHitRate != nil
	case *usage.SessionMetrics:
		if v != nil {
			live = *v
			hasLive = v.ContextTokens != nil || v.ContextPct != nil || v.TokensTotal != nil || v.CacheHitRate != nil
		}
	}
	if fresh == nil && !hasLive {
		return
	}
	merged := mergeSessionMetrics(live, fresh)
	resp["live_metrics"] = merged
	resp["metrics"] = merged
}

func (d *Daemon) sessionContextSnapshot(sname string) map[string]any {
	meta, eng := d.sessionMetaAndEngine(sname)
	sid := ""
	model := ""
	tp := ""
	if meta != nil {
		sid = strings.TrimSpace(meta.String("session_id"))
		if sid == "" {
			sid = strings.TrimSpace(meta.String("session"))
		}
		model = strings.TrimSpace(meta.String("model"))
		tp = strings.TrimSpace(meta.String("transcript_path"))
		if eng == "" {
			eng = strings.TrimSpace(meta.String("agent"))
		}
	}
	if tp == "" && d.Providers.Transcript != nil {
		if resolver, ok := d.Providers.Transcript.(TranscriptPathResolver); ok {
			tp = strings.TrimSpace(resolver.ResolveTranscriptPath(d.Home, sname, eng, meta))
		}
	}

	cfg := config.Load(d.Home)
	customPrices := usage.CustomPricesFromRaw(cfg.Raw)

	var metrics usage.SessionMetrics
	var remainingTokens *int64
	var estimatedCostUSD *float64
	effectiveModel := model

	if scp, ok := d.Providers.Usage.(SessionContextProvider); ok {
		if sc := scp.SessionContext(d.Home, eng, sid, model, tp, customPrices); sc != nil {
			metrics = sc.SessionMetrics
			remainingTokens = sc.RemainingTokens
			estimatedCostUSD = sc.EstimatedCostUSD
			if strings.TrimSpace(sc.Model) != "" {
				effectiveModel = strings.TrimSpace(sc.Model)
			}
		}
	} else if smp, ok := d.Providers.Usage.(SessionMetricsProvider); ok {
		if m := smp.SessionMetrics(d.Home, eng, sid, model, tp); m != nil {
			metrics = *m
		}
	}

	if remainingTokens == nil && metrics.ContextTokens != nil && metrics.ContextWindow != nil && *metrics.ContextWindow > 0 {
		rem := *metrics.ContextWindow - *metrics.ContextTokens
		if rem < 0 {
			rem = 0
		}
		remainingTokens = &rem
	}

	hasData := metrics.ContextPct != nil ||
		metrics.ContextTokens != nil ||
		metrics.TokensTotal != nil ||
		metrics.CacheHitRate != nil

	var metricsPayload any
	if hasData {
		metricsPayload = metrics
	}

	return map[string]any{
		"ok":                 true,
		"session":            sname,
		"engine":             eng,
		"model":              effectiveModel,
		"session_id":         sid,
		"updated_at":         time.Now().UTC().Format(time.RFC3339),
		"has_data":           hasData,
		"context_pct":        metrics.ContextPct,
		"context_tokens":     metrics.ContextTokens,
		"context_window":     metrics.ContextWindow,
		"remaining_tokens":   remainingTokens,
		"cache_hit_rate":     metrics.CacheHitRate,
		"tokens_total":       metrics.TokensTotal,
		"estimated_cost_usd": estimatedCostUSD,
		"token_breakdown":    metrics.TokenBreakdown,
		"metrics":            metricsPayload,
	}
}

func readJSONStatusField(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var state map[string]any
	if json.Unmarshal(b, &state) != nil {
		return ""
	}
	if st, ok := state["status"].(string); ok {
		return strings.ToLower(strings.TrimSpace(st))
	}
	return ""
}

func (d *Daemon) readSecretaryStateFileStatus() string {
	for _, fname := range []string{"agy-secretary-state.json", "secretary-agy.json"} {
		if st := readJSONStatusField(filepath.Join(d.Home, fname)); st != "" {
			return st
		}
	}
	return ""
}

func (d *Daemon) handleSecretaryStateChange(paths []string) {
	if d.isStopped() || len(paths) == 0 {
		return
	}
	touchedPrimary := false
	touchedFallback := false
	for _, p := range paths {
		switch filepath.Base(p) {
		case "agy-secretary-state.json":
			touchedPrimary = true
		case "secretary-agy.json":
			touchedFallback = true
		}
	}
	if !touchedPrimary && !touchedFallback {
		return
	}

	primaryPath := filepath.Join(d.Home, "agy-secretary-state.json")
	fallbackPath := filepath.Join(d.Home, "secretary-agy.json")
	_, primaryStatErr := os.Stat(primaryPath)
	primaryExists := primaryStatErr == nil

	if touchedPrimary && !primaryExists && !touchedFallback {
		// Primary state file was removed: reset tracked status without broadcasting
		// even if a stale fallback secretary-agy.json remains on disk.
		d.secStatusMu.Lock()
		d.secLastStateFileStatus = ""
		d.secStatusMu.Unlock()
		return
	}

	curStatus := ""
	if primaryExists {
		curStatus = readJSONStatusField(primaryPath)
	} else if touchedFallback {
		curStatus = readJSONStatusField(fallbackPath)
	}

	d.secStatusMu.Lock()
	prevStatus := d.secLastStateFileStatus
	d.secLastStateFileStatus = curStatus
	d.secStatusMu.Unlock()

	if curStatus == "busy" || curStatus == "running" {
		d.maybeStartLiveStream("secretary", false)
		return
	}

	if curStatus != "idle" || prevStatus == "idle" {
		return
	}

	d.stopLiveStream("secretary", false, "secretary.idle")

	d.transcriptWatchMu.Lock()
	secPath := d.sessionTranscriptPath["secretary"]
	d.transcriptWatchMu.Unlock()
	d.Events.Broadcast("turns.updated", map[string]any{
		"session": "secretary",
		"path":    secPath,
		"reason":  "state.idle",
	}, "secretary")
}

func (d *Daemon) secretaryHasPTY(secMeta registry.Worker) bool {
	if d.PTYHost != nil {
		if sess := d.PTYHost.GetSession("secretary"); sess != nil && sess.IsAlive() {
			return true
		}
	}
	if d.hasLiveTmuxCCSecretaryPane() {
		return true
	}
	if secMeta != nil && strings.TrimSpace(secMeta.String("pane")) != "" {
		st := strings.ToUpper(strings.TrimSpace(secMeta.String("status")))
		if st != "" && st != "EXITED" && st != "STARTING" {
			return true
		}
	}
	return false
}

func (d *Daemon) listSessions(cfg *config.Config, reg *registry.Registry) []map[string]any {
	secMeta := d.secretaryMeta(cfg)
	secEng := secMeta.String("agent")
	secItem := map[string]any{
		"id":     "secretary",
		"name":   "secretary",
		"role":   "secretary",
		"engine": secEng,
		"status": secMeta.String("status"),
		"dir":    secMeta.String("dir"),
	}
	if d.secretaryHasPTY(secMeta) {
		secItem["has_pty"] = true
	}
	if m := secMeta.String("model"); m != "" {
		secItem["model"] = m
	}
	if sid := secMeta.String("session_id"); sid != "" {
		secItem["session_id"] = sid
		if smp, ok := d.Providers.Usage.(SessionMetricsProvider); ok {
			if metrics := smp.SessionMetrics(d.Home, secEng, sid, secMeta.String("model"), ""); metrics != nil {
				attachSessionMetrics(secItem, metrics)
			}
		}
	}
	out := []map[string]any{secItem}
	if reg != nil {
		names := make([]string, 0, len(reg.Workers))
		for n := range reg.Workers {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			w := reg.Workers[n]
			eng := w.String("agent")
			if eng == "" {
				eng = "claude"
			}
			item := map[string]any{
				"id":           n,
				"name":         n,
				"role":         "worker",
				"engine":       eng,
				"model":        w.String("model"),
				"dir":          w.String("dir"),
				"task":         w.String("task"),
				"status":       w.String("status"),
				"mode":         w.String("mode"),
				"window":       w.String("window"),
				"host":         w.String("host"),
				"host_alias":   w.String("host_alias"),
				"last_summary": w.String("last_summary"),
			}
			sid := strings.TrimSpace(w.String("session_id"))
			if sid == "" {
				sid = strings.TrimSpace(w.String("session"))
			}
			if sid != "" {
				item["session_id"] = sid
			}
			if smp, ok := d.Providers.Usage.(SessionMetricsProvider); ok {
				if m := smp.SessionMetrics(d.Home, eng, sid, w.String("model"), w.String("transcript_path")); m != nil {
					attachSessionMetrics(item, m)
				}
			}
			out = append(out, item)
		}
	}
	return out
}

// StateSnapshot builds the unified GET /api/state payload matching daemon-http-ws-v1 §2.1.
func (d *Daemon) StateSnapshot(full bool) map[string]any {
	_, _ = d.UMB.SyncFromLegacyEvents(d.Home, "secretary")
	srv := d.ServerInfo()
	qSnap, _ := d.Queue.LoadQueue()
	nSnap, _ := d.Queue.LoadNotices()
	rems, _ := d.Lifecycle.Reminders().ListOpen()
	if rems == nil {
		rems = []lifecycle.Reminder{}
	}
	cfg := config.Load(d.Home)
	reg, _ := d.Registry.Read()
	d.flushTodayCacheIfDirty(false)
	cost := d.Providers.Usage.CostAndQuota(d.Home, cfg.Raw, reg)
	evLimit := stateRecentEventsLimit
	if full {
		evLimit = 40
	}
	rawEvs, _ := d.UMB.ListEvents("", nil, 0, evLimit)
	recentEvs := make([]map[string]any, 0, len(rawEvs))
	for _, ev := range rawEvs {
		txt := ev.Text
		if !full && len([]rune(txt)) > stateEventTextLimit {
			txt = string([]rune(txt)[:stateEventTextLimit])
		}
		recentEvs = append(recentEvs, map[string]any{
			"id":         ev.ID,
			"at":         ev.At,
			"kind":       ev.Kind,
			"status":     ev.Status,
			"from":       ev.From,
			"to":         ev.To,
			"subtype":    ev.Subtype,
			"priority":   ev.Priority,
			"summary":    ev.Summary,
			"text":       txt,
			"created_at": ev.CreatedAt,
		})
	}

	return map[string]any{
		"server":       srv,
		"sessions":     d.listSessions(cfg, reg),
		"queue":        slimQueuePayload(qSnap, full),
		"notices":      slimNoticesPayload(nSnap, full),
		"decisions":    buildDecisions(qSnap),
		"todos":        buildTodos(nSnap),
		"reminders":    rems,
		"cost":         cost,
		"cost_today":   cost,
		"remote_hosts": srv["remote_hosts"],
		"updated_at":   time.Now().UTC().Format(time.RFC3339),
		"daemon": map[string]any{
			"host":       d.Host,
			"port":       d.Port,
			"url":        d.URL(),
			"pid":        os.Getpid(),
			"started_at": d.StartedAt.Format(time.RFC3339),
			"home":       d.Home,
		},
		"workers":      d.listWorkers(reg),
		"pty_sessions": d.PTYHost.ListSessions(),
		"focused_id":   d.PTYHost.FocusedID(),
		"secretary": map[string]any{
			"runtime":           "external",
			"provider":          "",
			"model":             "",
			"busy":              false,
			"messages":          []any{},
			"pending_decisions": []any{},
		},
		"recent_events": recentEvs,
	}
}

func (d *Daemon) resolveTmuxCCBridge(sessionRef string) (*tmuxcc.Client, string, string, bool) {
	d.tmuxMu.RLock()
	bridge := d.tmuxBridge
	d.tmuxMu.RUnlock()
	if bridge == nil || !bridge.Connected() {
		return nil, "", "", false
	}
	if strings.HasPrefix(sessionRef, "%") {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		out, err := bridge.SendCommand(ctx, fmt.Sprintf("display-message -p -t %s %s", tmuxcc.TmuxQuote(sessionRef), tmuxcc.TmuxQuote("#{window_id}")))
		cancel()
		winID := ""
		if err == nil {
			if w := strings.TrimSpace(out); strings.HasPrefix(w, "@") {
				winID = w
			}
		}
		return bridge, sessionRef, winID, true
	}
	// Resolve worker window / pane from registry or tmuxcc control command (zero subprocess forks!).
	var targetWin string
	if w, err := d.Registry.Lookup(sessionRef, true); err == nil && w != nil {
		if w.String("host") != "" {
			targetWin = w.String("local_window")
		} else {
			targetWin = w.String("window")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if targetWin != "" {
		out, err := bridge.SendCommand(ctx, fmt.Sprintf("list-panes -t %s -F %s", tmuxcc.TmuxQuote(targetWin), tmuxcc.TmuxQuote("#{pane_id}|#{window_id}|#{@curia-role}|#{@curia_role}|#{pane_dead}|#{pane_start_command}")))
		if err == nil {
			var fallbackPane, fallbackWin string
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				parts := strings.SplitN(strings.TrimSpace(line), "|", 6)
				if len(parts) < 2 || !strings.HasPrefix(parts[0], "%") {
					continue
				}
				if len(parts) >= 5 && strings.TrimSpace(parts[4]) == "1" {
					continue
				}
				role1, role2, startCmd := "", "", ""
				if len(parts) >= 3 {
					role1 = parts[2]
				}
				if len(parts) >= 4 {
					role2 = parts[3]
				}
				if len(parts) >= 6 {
					startCmd = parts[5]
				}
				role := effectiveTmuxPaneRole(role1, role2, startCmd)
				if isAuxiliaryTmuxPaneRole(role) {
					continue
				}
				if fallbackPane == "" {
					fallbackPane, fallbackWin = parts[0], parts[1]
				}
				if (sessionRef == "secretary" && role == "secretary") || (sessionRef != "secretary" && (role == "" || role == "worker")) {
					return bridge, parts[0], parts[1], true
				}
			}
			if fallbackPane != "" {
				return bridge, fallbackPane, fallbackWin, true
			}
		}
	}
	// Match by window name (including remote `<name>@<host>` mirror tabs) or @curia-worker option over the persistent control stream.
	out, err := bridge.SendCommand(ctx, fmt.Sprintf("list-panes -s -F %s", tmuxcc.TmuxQuote("#{pane_id}|#{window_id}|#{window_name}|#{@curia-worker}|#{@curia-role}|#{@curia_role}|#{pane_dead}|#{pane_start_command}")))
	if err == nil {
		var secFallbackPane, secFallbackWin string
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			parts := strings.SplitN(strings.TrimSpace(line), "|", 8)
			if len(parts) < 4 || !strings.HasPrefix(parts[0], "%") {
				continue
			}
			if len(parts) >= 7 && strings.TrimSpace(parts[6]) == "1" {
				continue
			}
			role1, role2, startCmd := "", "", ""
			if len(parts) >= 5 {
				role1 = parts[4]
			}
			if len(parts) >= 6 {
				role2 = parts[5]
			}
			if len(parts) >= 8 {
				startCmd = parts[7]
			}
			role := effectiveTmuxPaneRole(role1, role2, startCmd)
			if isAuxiliaryTmuxPaneRole(role) {
				continue
			}
			if sessionRef == "secretary" {
				if role == "secretary" {
					return bridge, parts[0], parts[1], true
				}
				if role == "" && (parts[2] == "secretary" || parts[3] == "secretary") && secFallbackPane == "" {
					secFallbackPane, secFallbackWin = parts[0], parts[1]
				}
				continue
			}
			if parts[3] == sessionRef || parts[2] == sessionRef || strings.HasPrefix(parts[2], sessionRef+"@") {
				return bridge, parts[0], parts[1], true
			}
		}
		if secFallbackPane != "" {
			return bridge, secFallbackPane, secFallbackWin, true
		}
	}
	return nil, "", "", false
}
