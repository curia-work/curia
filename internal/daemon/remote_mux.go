package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/worker"
	"golang.org/x/crypto/ssh"
)

type resolvedRemoteTarget struct {
	Alias        string
	Target       string
	IdentityFile string
	Port         int
	TmuxSession  string
	SSHOptions   []string
}

func resolveRemoteTargetSpec(hostSpec string, cfg *config.Config) (resolvedRemoteTarget, error) {
	raw := strings.TrimSpace(hostSpec)
	rt := resolvedRemoteTarget{
		Target:      raw,
		TmuxSession: remote.DefaultRemoteTmuxSession,
	}
	if raw == "" {
		return rt, fmt.Errorf("empty remote host target")
	}
	if cfg != nil && cfg.Raw != nil {
		if hostsMap, ok := cfg.Raw["hosts"].(map[string]any); ok {
			if rawEntry, found := hostsMap[raw]; found {
				rt.Alias = raw
				switch v := rawEntry.(type) {
				case string:
					if s := strings.TrimSpace(v); s != "" {
						rt.Target = s
					}
				case map[string]any:
					for _, k := range []string{"target", "host", "ssh_target"} {
						if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
							rt.Target = strings.TrimSpace(s)
							break
						}
					}
					if s, ok := v["tmux_session"].(string); ok && strings.TrimSpace(s) != "" {
						rt.TmuxSession = strings.TrimSpace(s)
					}
					if s, ok := v["identity_file"].(string); ok && strings.TrimSpace(s) != "" {
						rt.IdentityFile = strings.TrimSpace(s)
					} else if s, ok := v["key"].(string); ok && strings.TrimSpace(s) != "" {
						rt.IdentityFile = strings.TrimSpace(s)
					}
					switch p := v["port"].(type) {
					case float64:
						if int(p) > 0 {
							rt.Port = int(p)
						}
					case int:
						if p > 0 {
							rt.Port = p
						}
					case string:
						if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n > 0 {
							rt.Port = n
						}
					}
					switch opts := v["ssh_options"].(type) {
					case []any:
						for _, o := range opts {
							if s, ok := o.(string); ok && strings.TrimSpace(s) != "" {
								rt.SSHOptions = append(rt.SSHOptions, strings.TrimSpace(s))
							}
						}
					case []string:
						for _, s := range opts {
							if strings.TrimSpace(s) != "" {
								rt.SSHOptions = append(rt.SSHOptions, strings.TrimSpace(s))
							}
						}
					case string:
						if strings.TrimSpace(opts) != "" {
							rt.SSHOptions = append(rt.SSHOptions, strings.TrimSpace(opts))
						}
					}
				}
			}
		}
	}
	if err := remote.ValidateSSHTarget(rt.Target); err != nil {
		return rt, err
	}
	return rt, nil
}

func (rt resolvedRemoteTarget) dialTarget() string {
	if rt.Port <= 0 {
		return rt.Target
	}
	u, h, p, err := remote.ParseTargetSpec(rt.Target)
	if err != nil || p > 0 {
		return rt.Target
	}
	var b strings.Builder
	if u != "" {
		b.WriteString(u)
		b.WriteByte('@')
	}
	if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
		fmt.Fprintf(&b, "[%s]:%d", h, rt.Port)
	} else {
		fmt.Fprintf(&b, "%s:%d", h, rt.Port)
	}
	return b.String()
}

func (d *Daemon) buildRemoteDialOptions(rt resolvedRemoteTarget) remote.DialOptions {
	opts := remote.DialOptions{}
	if strings.TrimSpace(d.opts.SSHConfigPath) != "" {
		opts.SSHConfig = remote.LoadSSHConfigFile(d.opts.SSHConfigPath, "")
	} else {
		opts.SSHConfig = remote.LoadDefaultSSHConfig()
	}
	if rt.IdentityFile != "" {
		exp := remote.ExpandTilde(rt.IdentityFile, "")
		if raw, err := os.ReadFile(exp); err == nil {
			if signer, perr := ssh.ParsePrivateKey(raw); perr == nil {
				opts.ExtraAuthMethods = append(opts.ExtraAuthMethods, ssh.PublicKeys(signer))
			}
		}
	}
	return opts
}

func (d *Daemon) readWorkerBridgeToken(name string) string {
	b, err := os.ReadFile(filepath.Join(d.Home, "workers", name, "bridge.token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

type remoteWorkerDesired struct {
	name      string
	hostSpec  string
	remoteBin string
	token     string
	tmuxSess  string
}

func (d *Daemon) collectActiveRemoteWorkers() []remoteWorkerDesired {
	byName := map[string]registry.Worker{}
	if reg, err := d.Registry.Read(); err == nil && reg != nil {
		for name, w := range reg.Workers {
			if w != nil {
				byName[name] = w
			}
		}
	}
	// Also include workers currently in spawning.json so SessionStart hooks fire before commit.
	workersDir := filepath.Join(d.Home, "workers")
	if entries, err := os.ReadDir(workersDir); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			name := ent.Name()
			if staged := d.Registry.ReadSpawning(name); staged != nil {
				byName[name] = staged
			}
		}
	}

	var out []remoteWorkerDesired
	for name, w := range byName {
		if w == nil || w.String("status") == "SHELVED" {
			continue
		}
		host := strings.TrimSpace(w.String("host"))
		if host == "" {
			continue
		}
		hostSpec := strings.TrimSpace(w.String("host_alias"))
		if hostSpec == "" {
			hostSpec = host
		}
		tok := d.readWorkerBridgeToken(name)
		if tok == "" {
			continue
		}
		out = append(out, remoteWorkerDesired{
			name:      name,
			hostSpec:  hostSpec,
			remoteBin: strings.TrimSpace(w.String("remote_curia_bin")),
			token:     tok,
			tmuxSess:  strings.TrimSpace(w.String("remote_session")),
		})
	}
	return out
}

func (d *Daemon) ensureHostMux(rt resolvedRemoteTarget, remoteBin string) (*remote.HostMux, error) {
	if d.RemoteMux == nil || d.UDS == nil {
		return nil, fmt.Errorf("remote mux or UDS server not initialized")
	}
	var muxRef atomic.Pointer[remote.HostMux]
	muxOpts := remote.HostMuxOptions{
		Target:            rt.dialTarget(),
		Dial:              d.buildRemoteDialOptions(rt),
		Dispatcher:        &remote.LocalUDSDispatcher{Server: d.UDS},
		RemoteBinaryPath:  remoteBin,
		RemoteTmuxSession: rt.TmuxSession,
		AutoReconnect:     true,
		OnStateChange: func(connected bool, reason string) {
			d.broadcastStateAsync(false, "remote_host."+reason, true)
			if connected {
				hk := ""
				if m := muxRef.Load(); m != nil {
					hk = m.HostKey()
				}
				d.triggerRemoteViewRestore(hk)
			}
		},
	}
	// Only deploy automatically if no explicit remote binary path was provided;
	// if remoteBin is empty, let HostMux deploy/verify via EnsureRemoteBinary.
	if remoteBin == "" {
		muxOpts.Deploy = &remote.DeployOptions{}
	}
	mux, _, err := d.RemoteMux.GetOrCreate(muxOpts)
	if mux != nil {
		muxRef.Store(mux)
	}
	return mux, err
}

const defaultRemoteViewRestoreThrottle = 15 * time.Second

func autoRestoreRemoteViewEnabled(cfg *config.Config) bool {
	if cfg == nil || cfg.Raw == nil {
		return true
	}
	for _, key := range []string{"auto_restore_remote_view", "remote_view_auto_restore"} {
		v, ok := cfg.Raw[key]
		if !ok || v == nil {
			continue
		}
		switch x := v.(type) {
		case bool:
			return x
		case string:
			return !agents.SettingOff(x)
		case float64:
			return x != 0
		case int:
			return x != 0
		}
	}
	return true
}

func (d *Daemon) remoteViewRestoreThrottle() time.Duration {
	if d.opts.RemoteViewRestoreThrottle > 0 {
		return d.opts.RemoteViewRestoreThrottle
	}
	return defaultRemoteViewRestoreThrottle
}

func (d *Daemon) startRemoteViewRestoreLoop() {
	if d.remoteViewRestoreRunning.Swap(true) {
		return
	}
	d.wg.Add(1)
	go d.remoteViewRestoreLoop()
}

// triggerRemoteViewRestore schedules a debounced, non-blocking check to restore
// missing local tmux mirror tabs for alive remote workers on targetHostKey (or all
// connected remote hosts when targetHostKey == "").
func (d *Daemon) triggerRemoteViewRestore(targetHostKey string) {
	if d.opts.DisableRemoteMux || d.opts.DisableRemoteViewAutoRestore || d.RemoteMux == nil || d.isStopped() {
		return
	}
	d.remoteViewPendingMu.Lock()
	if strings.TrimSpace(targetHostKey) == "" {
		d.remoteViewRestoreAll = true
	} else {
		if d.remoteViewPendingHosts == nil {
			d.remoteViewPendingHosts = map[string]bool{}
		}
		d.remoteViewPendingHosts[targetHostKey] = true
	}
	d.remoteViewPendingMu.Unlock()

	select {
	case d.remoteViewRestoreCh <- struct{}{}:
	default:
	}
}

func (d *Daemon) remoteViewRestoreLoop() {
	defer d.wg.Done()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-d.remoteViewRestoreCh:
			// Brief coalesce window to absorb reconnect bursts before inspecting tmux.
			timer := time.NewTimer(150 * time.Millisecond)
			select {
			case <-d.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			d.remoteViewPendingMu.Lock()
			all := d.remoteViewRestoreAll
			d.remoteViewRestoreAll = false
			hosts := make([]string, 0, len(d.remoteViewPendingHosts))
			for hk := range d.remoteViewPendingHosts {
				hosts = append(hosts, hk)
				delete(d.remoteViewPendingHosts, hk)
			}
			d.remoteViewPendingMu.Unlock()

			if all {
				_ = d.restoreRemoteViewTabs(d.ctx, "")
			} else {
				for _, hk := range hosts {
					if d.ctx.Err() != nil {
						return
					}
					_ = d.restoreRemoteViewTabs(d.ctx, hk)
				}
			}
		}
	}
}

// restoreRemoteViewTabs idempotently recreates missing/dead local tmux mirror tabs
// (`<worker>@<host>`) for remote workers that are active in registry.json (non-shelved,
// non-closed) and confirmed alive on a connected remote HostMux, without ever stealing
// focus or touching the secretary window/pane (%0).
func (d *Daemon) restoreRemoteViewTabs(ctx context.Context, targetHostKey string) int {
	if d.isStopped() || d.opts.DisableRemoteMux || d.opts.DisableRemoteViewAutoRestore || d.RemoteMux == nil {
		return 0
	}
	if ctx == nil {
		ctx = d.ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return 0
	}

	cfg := config.Load(d.Home)
	if !autoRestoreRemoteViewEnabled(cfg) {
		return 0
	}

	d.remoteViewRestoreMu.Lock()
	defer d.remoteViewRestoreMu.Unlock()

	mgr := d.workerManager()
	defer mgr.Shutdown()

	sock := cfg.TmuxSocket
	sess := cfg.TmuxSession
	if sess == "" || !mgr.Tmux.HasSession(sock, sess) {
		return 0
	}

	reg, err := d.Registry.Read()
	if err != nil || reg == nil || len(reg.Workers) == 0 {
		return 0
	}

	inspect := mgr.Tmux.InspectSessionWindows(sock, sess)
	throttle := d.remoteViewRestoreThrottle()
	now := time.Now()

	type candidate struct {
		name string
		w    registry.Worker
		mux  *remote.HostMux
	}
	var cands []candidate
	for name, w := range reg.Workers {
		if w == nil {
			continue
		}
		host := strings.TrimSpace(w.String("host"))
		win := strings.TrimSpace(w.String("window"))
		if host == "" || win == "" {
			continue
		}
		st := strings.ToUpper(strings.TrimSpace(w.String("status")))
		if st == "SHELVED" || st == "CLOSED" {
			continue
		}
		mux := d.lookupHostMuxForWorker(w, cfg)
		if mux == nil || !mux.Connected() {
			continue
		}
		if targetHostKey != "" && mux.HostKey() != targetHostKey {
			continue
		}
		// Already has a live local mirror window -> nothing to do.
		if lw := strings.TrimSpace(w.String("local_window")); lw != "" && inspect.LiveWindows[lw] && !inspect.SecretaryWindows[lw] {
			continue
		}
		// Existing live window with exact `<worker>@<host>` tab name -> persist local_window idempotently.
		tabName := worker.RemoteViewTabName(name, w.String("host_alias"), host)
		if byName := inspect.LiveNameToWindow[tabName]; byName != "" && !inspect.SecretaryWindows[byName] {
			_ = d.Registry.Update(func(r *registry.Registry) error {
				if rw := r.Workers[name]; rw != nil {
					rw["local_window"] = byName
				}
				return nil
			})
			continue
		}
		// Per-worker throttle guard prevents rapid duplicate spawns on flaky links.
		if lastAt := d.remoteViewRestoreAt[name]; !lastAt.IsZero() && now.Sub(lastAt) < throttle {
			continue
		}
		cands = append(cands, candidate{name: name, w: w, mux: mux})
	}

	if len(cands) == 0 {
		return 0
	}

	type hostSessKey struct {
		hostKey string
		sess    string
	}
	type listRes struct {
		out string
		err string
	}
	remoteLists := map[hostSessKey]listRes{}
	restored := 0

	for _, c := range cands {
		if ctx.Err() != nil {
			break
		}
		remoteSess := strings.TrimSpace(c.w.String("remote_session"))
		k := hostSessKey{hostKey: c.mux.HostKey(), sess: remoteSess}
		lr, ok := remoteLists[k]
		if !ok {
			cmdCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			resp, herr := c.mux.SendHostCommand(cmdCtx, "tmux.list_windows", map[string]any{"session": remoteSess})
			cancel()
			if herr != nil {
				lr.err = herr.Error()
			} else if resp != nil {
				if !resp.OK && resp.Error != "" {
					lr.err = resp.Error
				} else if resp.Payload != nil {
					lr.out, _ = resp.Payload["output"].(string)
					lr.err, _ = resp.Payload["error"].(string)
				}
			}
			remoteLists[k] = lr
		}
		check := lifecycle.ParseTmuxWindowCheckOutput(lr.out, lr.err, strings.TrimSpace(c.w.String("window")), strings.TrimSpace(c.w.String("host")))
		if check.Status != lifecycle.WindowStatusAlive {
			continue
		}
		if d.testBeforeRemoteViewOpen != nil {
			d.testBeforeRemoteViewOpen(c.name)
		}
		freshW, _ := d.Registry.Lookup(c.name, false)
		if freshW == nil {
			continue
		}
		freshSt := strings.ToUpper(strings.TrimSpace(freshW.String("status")))
		if freshSt == "SHELVED" || freshSt == "CLOSED" {
			continue
		}
		if strings.TrimSpace(freshW.String("host")) == "" || strings.TrimSpace(freshW.String("window")) == "" {
			continue
		}
		d.remoteViewRestoreAt[c.name] = time.Now()
		if lw := mgr.OpenRemoteViewTab(c.name, freshW, cfg, false); lw != "" {
			restored++
		}
	}
	return restored
}

// triggerRemoteReconcile schedules an asynchronous remote HostMux reconciliation
// coalesced across bursts of fswatch events.
func (d *Daemon) triggerRemoteReconcile() {
	if d.opts.DisableRemoteMux || d.RemoteMux == nil || d.UDS == nil || d.isStopped() {
		return
	}
	select {
	case d.remoteReconcileCh <- struct{}{}:
	default:
	}
}

func (d *Daemon) remoteReconcileLoop() {
	defer d.wg.Done()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-d.remoteReconcileCh:
			d.reconcileRemoteHosts(d.ctx)
		}
	}
}

// reconcileRemoteHosts aligns d.RemoteMux with all active remote workers in registry.json
// and workers/*/spawning.json: connects missing HostMuxes, registers active worker tokens,
// revokes stale worker tokens, and closes idle HostMuxes with zero active workers.
func (d *Daemon) reconcileRemoteHosts(ctx context.Context) {
	if d.opts.DisableRemoteMux || d.RemoteMux == nil || d.UDS == nil || d.isStopped() {
		return
	}
	d.remoteReconcileMu.Lock()
	defer d.remoteReconcileMu.Unlock()

	cfg := config.Load(d.Home)
	desired := d.collectActiveRemoteWorkers()

	type hostGroup struct {
		rt        resolvedRemoteTarget
		remoteBin string
		workers   map[string]string // worker -> token
	}
	groups := map[string]*hostGroup{} // hostKey -> group

	for _, w := range desired {
		rt, err := resolveRemoteTargetSpec(w.hostSpec, cfg)
		if err != nil {
			continue
		}
		if w.tmuxSess != "" {
			rt.TmuxSession = w.tmuxSess
		}
		mux, err := d.ensureHostMux(rt, w.remoteBin)
		if err != nil {
			continue
		}
		hk := mux.HostKey()
		grp := groups[hk]
		if grp == nil {
			grp = &hostGroup{
				rt:        rt,
				remoteBin: w.remoteBin,
				workers:   map[string]string{},
			}
			groups[hk] = grp
		}
		grp.workers[w.name] = w.token
		if grp.remoteBin == "" && w.remoteBin != "" {
			grp.remoteBin = w.remoteBin
		}
	}

	// Update tokens and ensure connection for every active host.
	for hk, grp := range groups {
		mux := d.RemoteMux.Get(hk)
		if mux == nil {
			continue
		}
		for wName, tok := range grp.workers {
			_ = mux.Auth().RegisterWorker(wName, tok)
		}
		for _, existing := range mux.Auth().Workers() {
			if _, stillActive := grp.workers[existing]; !stillActive {
				mux.Auth().RevokeWorker(existing)
			}
		}
		if !mux.Connected() {
			d.wg.Add(1)
			go func(m *remote.HostMux) {
				defer d.wg.Done()
				cCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				_ = m.Connect(cCtx)
			}(mux)
		}
	}

	// Close any HostMux that no longer has active workers, unless a `remote.sync`
	// call (e.g. `curia spawn`/`curia wake`) is actively holding it open.
	now := time.Now()
	for _, hk := range d.RemoteMux.Keys() {
		if _, keep := groups[hk]; keep {
			continue
		}
		if exp, held := d.remoteSyncHold[hk]; held {
			if now.Before(exp) {
				continue
			}
			delete(d.remoteSyncHold, hk)
		}
		d.RemoteMux.Remove(hk)
	}
}

// handleRemoteSync handles the UDS `remote.sync` RPC invoked by `curia spawn --host` /
// `curia wake` / `curia close` / `curia shelve` to synchronously ensure the remote HostMux
// is connected, `curia remote-agent` is listening on `agent.sock`, and the worker's bridge
// token is registered BEFORE the remote agent process starts.
func (d *Daemon) handleRemoteSync(ctx context.Context, params map[string]any) (map[string]any, error) {
	if d.opts.DisableRemoteMux || d.RemoteMux == nil || d.UDS == nil {
		return map[string]any{"ok": false, "skipped": true}, nil
	}

	hostSpec, _ := params["host"].(string)
	workerName, _ := params["worker"].(string)
	token, _ := params["token"].(string)
	remoteBin, _ := params["remote_bin"].(string)
	revoke, _ := params["revoke"].(bool)

	if strings.TrimSpace(hostSpec) == "" {
		d.reconcileRemoteHosts(ctx)
		return map[string]any{"ok": true, "hosts": d.RemoteMux.List()}, nil
	}

	cfg := config.Load(d.Home)
	rt, err := resolveRemoteTargetSpec(hostSpec, cfg)
	if err != nil {
		return nil, fmt.Errorf("resolve remote host %q: %w", hostSpec, err)
	}
	if ts, _ := params["tmux_session"].(string); strings.TrimSpace(ts) != "" {
		rt.TmuxSession = strings.TrimSpace(ts)
	}

	if revoke {
		d.remoteReconcileMu.Lock()
		mux, err := d.ensureHostMux(rt, remoteBin)
		if err == nil && mux != nil {
			if workerName != "" {
				mux.Auth().RevokeWorker(workerName)
			}
			if d.remoteSyncHold != nil {
				delete(d.remoteSyncHold, mux.HostKey())
			}
		}
		d.remoteReconcileMu.Unlock()
		d.reconcileRemoteHosts(ctx)
		return map[string]any{"ok": true, "revoked": workerName}, nil
	}

	d.remoteReconcileMu.Lock()
	mux, err := d.ensureHostMux(rt, remoteBin)
	if err != nil {
		d.remoteReconcileMu.Unlock()
		return nil, fmt.Errorf("init remote host mux %q: %w", rt.Target, err)
	}
	if d.remoteSyncHold == nil {
		d.remoteSyncHold = map[string]time.Time{}
	}
	d.remoteSyncHold[mux.HostKey()] = time.Now().Add(30 * time.Second)
	if workerName != "" {
		if token == "" {
			token = d.readWorkerBridgeToken(workerName)
		}
		if token != "" {
			if err := mux.Auth().RegisterWorker(workerName, token); err != nil {
				d.remoteReconcileMu.Unlock()
				return nil, fmt.Errorf("register worker %q: %w", workerName, err)
			}
		}
	}
	d.remoteReconcileMu.Unlock()
	if err := mux.Connect(ctx); err != nil {
		return nil, fmt.Errorf("connect remote host %q: %w", rt.Target, err)
	}
	// Round-trip probe.host_check over Channel 1 to guarantee remote-agent has
	// finished binding ~/.curia-remote/agent.sock before the caller launches the worker.
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, probeErr := mux.SendHostCommand(probeCtx, "probe.host_check", nil)
	cancel()
	if probeErr != nil {
		return nil, fmt.Errorf("remote-agent readiness check on %q failed: %w", rt.Target, probeErr)
	}

	return map[string]any{
		"ok":        true,
		"host_key":  mux.HostKey(),
		"connected": mux.Connected(),
		"worker":    workerName,
	}, nil
}

// acquireRemoteSSHClient returns an active *ssh.Client for hostSpec, preferring the daemon's
// persistent HostMux connection (zero new SSH handshake) and falling back to a direct DialSSH.
func (d *Daemon) acquireRemoteSSHClient(ctx context.Context, hostSpec, tmuxSess string) (*ssh.Client, func() error, error) {
	cfg := config.Load(d.Home)
	rt, err := resolveRemoteTargetSpec(hostSpec, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve remote host %q: %w", hostSpec, err)
	}
	if strings.TrimSpace(tmuxSess) != "" {
		rt.TmuxSession = strings.TrimSpace(tmuxSess)
	}
	dialOpts := d.buildRemoteDialOptions(rt)
	dialTarget := rt.dialTarget()

	if d.RemoteMux != nil && !d.opts.DisableRemoteMux {
		if resolved, rerr := dialOpts.SSHConfig.Resolve(dialTarget); rerr == nil {
			if mux := d.RemoteMux.Get(resolved.CanonicalHostKey()); mux != nil && mux.Connected() {
				if cli := mux.SSHClient(); cli != nil {
					return cli, func() error { return nil }, nil
				}
			}
		}
	}

	bundle, _, err := remote.DialSSH(ctx, dialTarget, dialOpts)
	if err != nil {
		return nil, nil, fmt.Errorf("dial remote host %q: %w", rt.Target, err)
	}
	return bundle.Client, bundle.Close, nil
}

func runRemoteCapturePaneSSH(ctx context.Context, cli *ssh.Client, tmuxSock, target string, lines int) (string, error) {
	if cli == nil || strings.TrimSpace(target) == "" {
		return "", fmt.Errorf("ssh client or target empty")
	}
	if lines <= 0 || lines > 500 {
		lines = 40
	}
	sess, err := cli.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	stopCancel := context.AfterFunc(ctx, func() {
		_ = sess.Close()
	})
	defer stopCancel()

	qTarget := "'" + strings.ReplaceAll(strings.TrimSpace(target), "'", `'\''`) + "'"
	sockArg := ""
	if s := strings.TrimSpace(tmuxSock); s != "" {
		sockArg = " -L '" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	cmd := fmt.Sprintf(`PATH="/opt/homebrew/bin:/usr/local/bin:$HOME/.local/bin:$PATH" tmux%s capture-pane -p -J -S -%d -t %s`, sockArg, lines, qTarget)
	out, err := sess.Output(cmd)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", err
	}
	return string(out), nil
}

// handleRemoteSyncAttachments handles the UDS `remote.sync_attachments` RPC used by
// `curia send` and `curia remote-view` to upload local attachments via the daemon's reused
// HostMux SSH connection (zero extra SSH handshakes when HostMux is connected).
func (d *Daemon) handleRemoteSyncAttachments(ctx context.Context, params map[string]any) (map[string]any, error) {
	hostSpec, _ := params["host"].(string)
	if strings.TrimSpace(hostSpec) == "" {
		return nil, fmt.Errorf("host is required")
	}
	tmuxSess, _ := params["tmux_session"].(string)
	allowNonImage, _ := params["allow_non_image"].(bool)

	paths := extractStringSlice(params["paths"])
	if single, _ := params["path"].(string); strings.TrimSpace(single) != "" {
		paths = append(paths, strings.TrimSpace(single))
	}
	if len(paths) == 0 {
		return map[string]any{"ok": true, "results": []any{}, "errors": map[string]string{}}, nil
	}

	cli, closeFn, err := d.acquireRemoteSSHClient(ctx, hostSpec, tmuxSess)
	if err != nil {
		return nil, err
	}
	defer closeFn()

	syncer := remote.NewAttachmentSyncer(cli, remote.AttachmentSyncOptions{
		AllowNonImage: allowNonImage,
	})
	defer syncer.Close()

	results := make([]*remote.AttachmentSyncResult, 0, len(paths))
	errMap := map[string]string{}
	for _, p := range paths {
		res, serr := syncer.SyncFile(ctx, p, remote.AttachmentSyncOptions{
			AllowNonImage: allowNonImage,
		})
		if serr != nil {
			errMap[p] = serr.Error()
			continue
		}
		results = append(results, res)
	}
	return map[string]any{
		"ok":      len(errMap) == 0,
		"results": results,
		"errors":  errMap,
	}, nil
}

func remoteHostSpecForWorker(w registry.Worker) (hostSpec, tmuxSess string, ok bool) {
	if w == nil {
		return "", "", false
	}
	host := strings.TrimSpace(w.String("host"))
	if host == "" {
		return "", "", false
	}
	hostSpec = strings.TrimSpace(w.String("host_alias"))
	if hostSpec == "" {
		hostSpec = host
	}
	return hostSpec, strings.TrimSpace(w.String("remote_session")), true
}

// resolveExplicitSendAttachments resolves explicit `attachments` entries from POST /api/sessions/:name/send
// into authoritative local paths (or already-remote paths).
func (d *Daemon) resolveExplicitSendAttachments(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, &BadRequestError{Msg: "attachments must be an array"}
	}
	if len(items) == 0 {
		return nil, nil
	}

	out := make([]string, 0, len(items))
	for _, item := range items {
		var candID, candPath, candRemote string
		switch v := item.(type) {
		case string:
			s := strings.TrimSpace(v)
			if s == "" {
				continue
			}
			if strings.HasPrefix(s, "att-") {
				candID = s
			} else {
				candPath = s
			}
		case map[string]any:
			candID = strings.TrimSpace(strVal(v, "id"))
			candPath = strings.TrimSpace(strVal(v, "path"))
			candRemote = strings.TrimSpace(strVal(v, "remote_path"))
		default:
			return nil, &BadRequestError{Msg: "invalid attachment entry"}
		}

		if candID != "" && d.Attachments != nil {
			if rec := d.Attachments.Get(candID); rec != nil {
				if p := strings.TrimSpace(strVal(rec, "path")); p != "" {
					out = append(out, p)
					continue
				}
			}
		}
		if candPath != "" {
			out = append(out, candPath)
			continue
		}
		if candRemote != "" {
			out = append(out, candRemote)
			continue
		}
		if candID != "" {
			return nil, &BadRequestError{Msg: fmt.Sprintf("unknown attachment id %q", candID)}
		}
	}
	return out, nil
}

func appendAttachmentsBlock(text string, paths []string) string {
	var missing []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || strings.Contains(text, p) {
			continue
		}
		missing = append(missing, p)
	}
	if len(missing) == 0 {
		return text
	}
	var sb strings.Builder
	trimmed := strings.TrimSpace(text)
	if trimmed != "" {
		sb.WriteString(trimmed)
		sb.WriteString("\n\n")
	}
	sb.WriteString("[Attachments]")
	for _, p := range missing {
		sb.WriteString("\n- ")
		sb.WriteString(p)
	}
	return sb.String()
}

// prepareSessionMessageAttachments resolves explicit attachments and, when the target session
// is a remote worker, lazily uploads both explicit attachments and any local image / [Attachments]
// references in text via SFTP (reusing HostMux), rewriting paths to remote ~/.curia-remote/attachments/...
func (d *Daemon) prepareSessionMessageAttachments(ctx context.Context, w registry.Worker, text string, rawAttachments any) (finalText string, resolvedPaths []string, warnings []string, err error) {
	explicitPaths, err := d.resolveExplicitSendAttachments(rawAttachments)
	if err != nil {
		return "", nil, nil, err
	}

	hostSpec, tmuxSess, isRemote := remoteHostSpecForWorker(w)
	if !isRemote {
		finalText = appendAttachmentsBlock(text, explicitPaths)
		if explicitPaths == nil {
			explicitPaths = []string{}
		}
		return finalText, explicitPaths, nil, nil
	}

	// Lazy SSH+SFTP syncer: only connects if at least one local file actually needs syncing.
	var (
		syncer  *remote.AttachmentSyncer
		closeFn func() error
	)
	defer func() {
		if syncer != nil {
			_ = syncer.Close()
		}
		if closeFn != nil {
			_ = closeFn()
		}
	}()

	ensureSyncer := func() (*remote.AttachmentSyncer, error) {
		if syncer != nil {
			return syncer, nil
		}
		syncCtx := ctx
		if syncCtx == nil {
			syncCtx = context.Background()
		}
		opCtx, cancel := context.WithTimeout(syncCtx, 45*time.Second)
		defer cancel()
		cli, cf, derr := d.acquireRemoteSSHClient(opCtx, hostSpec, tmuxSess)
		if derr != nil {
			return nil, derr
		}
		closeFn = cf
		syncer = remote.NewAttachmentSyncer(cli, remote.AttachmentSyncOptions{})
		return syncer, nil
	}

	allowedRoots := d.allowedFileRoots()
	resolvedPaths = make([]string, 0, len(explicitPaths))
	for _, p := range explicitPaths {
		if strings.Contains(p, "/.curia-remote/attachments/") {
			resolvedPaths = append(resolvedPaths, p)
			continue
		}
		s, serr := ensureSyncer()
		if serr != nil {
			return "", nil, nil, fmt.Errorf("sync attachment %q to remote host %s: %w", filepath.Base(p), hostSpec, serr)
		}
		opCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		res, uerr := s.SyncFile(opCtx, p, remote.AttachmentSyncOptions{
			AllowNonImage: true,
			AllowedRoots:  allowedRoots,
		})
		cancel()
		if uerr != nil {
			return "", nil, nil, fmt.Errorf("sync attachment %q to remote host %s: %w", filepath.Base(p), hostSpec, uerr)
		}
		resolvedPaths = append(resolvedPaths, res.RemotePath)
	}

	rewritten := text
	if strings.Contains(text, "/") || strings.Contains(text, "~") {
		rw := remote.RewriteMessageAttachments(ctx, text, func(sctx context.Context, localPath string, allowNonImage bool) (*remote.AttachmentSyncResult, error) {
			s, serr := ensureSyncer()
			if serr != nil {
				return nil, serr
			}
			syncOpts := remote.AttachmentSyncOptions{
				AllowNonImage: allowNonImage,
			}
			if allowNonImage {
				syncOpts.AllowedRoots = allowedRoots
			}
			opCtx, cancel := context.WithTimeout(sctx, 45*time.Second)
			defer cancel()
			return s.SyncFile(opCtx, localPath, syncOpts)
		})
		rewritten = rw.Text
		warnings = rw.Warnings
		for _, sr := range rw.Synced {
			if sr.RemotePath != "" && !containsStr(resolvedPaths, sr.RemotePath) {
				resolvedPaths = append(resolvedPaths, sr.RemotePath)
			}
		}
	}

	finalText = appendAttachmentsBlock(rewritten, resolvedPaths)
	return finalText, resolvedPaths, warnings, nil
}
