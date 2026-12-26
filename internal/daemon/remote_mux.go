package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"golang.org/x/crypto/ssh"
)

type resolvedRemoteTarget struct {
	Target       string
	IdentityFile string
	Port         int
	TmuxSession  string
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
	muxOpts := remote.HostMuxOptions{
		Target:            rt.dialTarget(),
		Dial:              d.buildRemoteDialOptions(rt),
		Dispatcher:        &remote.LocalUDSDispatcher{Server: d.UDS},
		RemoteBinaryPath:  remoteBin,
		RemoteTmuxSession: rt.TmuxSession,
		AutoReconnect:     true,
		OnStateChange: func(connected bool, reason string) {
			d.broadcastStateAsync(false, "remote_host."+reason, true)
		},
	}
	// Only deploy automatically if no explicit remote binary path was provided;
	// if remoteBin is empty, let HostMux deploy/verify via EnsureRemoteBinary.
	if remoteBin == "" {
		muxOpts.Deploy = &remote.DeployOptions{}
	}
	mux, _, err := d.RemoteMux.GetOrCreate(muxOpts)
	return mux, err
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

	// Close any HostMux that no longer has active workers.
	for _, hk := range d.RemoteMux.Keys() {
		if _, keep := groups[hk]; !keep {
			d.RemoteMux.Remove(hk)
		}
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
		mux, err := d.ensureHostMux(rt, remoteBin)
		if err == nil && mux != nil && workerName != "" {
			mux.Auth().RevokeWorker(workerName)
		}
		d.triggerRemoteReconcile()
		return map[string]any{"ok": true, "revoked": workerName}, nil
	}

	mux, err := d.ensureHostMux(rt, remoteBin)
	if err != nil {
		return nil, fmt.Errorf("init remote host mux %q: %w", rt.Target, err)
	}
	if workerName != "" {
		if token == "" {
			token = d.readWorkerBridgeToken(workerName)
		}
		if token != "" {
			if err := mux.Auth().RegisterWorker(workerName, token); err != nil {
				return nil, fmt.Errorf("register worker %q: %w", workerName, err)
			}
		}
	}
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
