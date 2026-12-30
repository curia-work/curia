package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/worker"
	"golang.org/x/crypto/ssh"
)

// handleUDSWorkerSpawn executes `curia spawn` inside the unsandboxed daemon process via UDS
// so callers running inside a restricted sandbox (blocked /tmp/tmux-*, agy oauth token, or ~/.ssh/*)
// can reliably spawn local and remote workers without double-running.
func (d *Daemon) handleUDSWorkerSpawn(ctx context.Context, params map[string]any) (map[string]any, int, error) {
	name := strings.TrimSpace(strVal(params, "name"))
	if name == "" {
		return nil, 1, fmt.Errorf("spawn: worker name is required")
	}
	callerCwd := strings.TrimSpace(strVal(params, "caller_cwd"))
	host := strings.TrimSpace(strVal(params, "host"))
	dir := strings.TrimSpace(strVal(params, "dir"))
	if host == "" {
		dir = resolveCallerRelativePath(dir, callerCwd)
	}
	briefFiles := strSliceVal(params, "brief_files")
	for i, bf := range briefFiles {
		briefFiles[i] = resolveCallerRelativePath(bf, callerCwd)
	}

	agentName := strings.TrimSpace(strVal(params, "agent"))
	if agentName == "" {
		agentName = strings.TrimSpace(strVal(params, "engine"))
	}
	forWorker := strings.TrimSpace(strVal(params, "for"))
	if forWorker == "" {
		forWorker = strings.TrimSpace(strVal(params, "for_worker"))
	}
	budgetUSD := floatVal(params, "budget")
	if budgetUSD == 0 {
		budgetUSD = floatVal(params, "budget_usd")
	}

	mgr := d.workerManager()
	defer mgr.Shutdown()

	res, err := mgr.Spawn(ctx, worker.SpawnOptions{
		Name:       name,
		Task:       strVal(params, "task"),
		BriefFiles: briefFiles,
		Dir:        dir,
		Host:       host,
		Model:      strVal(params, "model"),
		Agent:      agentName,
		Discuss:    boolVal(params, "discuss", false),
		ForWorker:  forWorker,
		BudgetUSD:  budgetUSD,
		Effort:     strVal(params, "effort"),
		NoWait:     boolVal(params, "no_wait", false),
	})
	if err != nil {
		return nil, 1, err
	}

	d.clearRemoteInspectorCache(res.Name)
	d.broadcastStateAsync(true, "worker.spawn", false)

	return map[string]any{
		"ok":     true,
		"stdout": res.Message + "\n",
		"result": res,
	}, 0, nil
}

// handleUDSWorkerWake executes `curia wake` inside the unsandboxed daemon process via UDS.
func (d *Daemon) handleUDSWorkerWake(ctx context.Context, params map[string]any) (map[string]any, int, error) {
	name := strings.TrimSpace(strVal(params, "name"))
	if name == "" {
		return nil, 1, fmt.Errorf("wake: worker name is required")
	}
	callerCwd := strings.TrimSpace(strVal(params, "caller_cwd"))
	briefPath := resolveCallerRelativePath(strings.TrimSpace(strVal(params, "brief_path")), callerCwd)
	useBrief := boolVal(params, "brief", false) || briefPath != ""

	mgr := d.workerManager()
	defer mgr.Shutdown()

	dir := d.resolveWakeDir(mgr, name, strVal(params, "dir"), callerCwd)

	res, err := mgr.Wake(ctx, worker.WakeOptions{
		Name:        name,
		Model:       strVal(params, "model"),
		Dir:         dir,
		UseBrief:    useBrief,
		BriefPath:   briefPath,
		Effort:      strVal(params, "effort"),
		Instruction: strVal(params, "instruction"),
		Quiet:       boolVal(params, "quiet", false),
		NoWait:      boolVal(params, "no_wait", false),
	})
	if err != nil {
		return nil, 1, err
	}

	d.clearRemoteInspectorCache(res.Name)
	d.broadcastStateAsync(true, "worker.woken", false)

	return map[string]any{
		"ok":     true,
		"stdout": res.Message + "\n",
		"result": res,
	}, 0, nil
}

func (d *Daemon) resolveWakeDir(mgr *worker.Manager, name, dir, callerCwd string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" || callerCwd == "" {
		return dir
	}
	resolvedName := mgr.ResolveName(name)
	if w, err := d.Registry.Lookup(resolvedName, false); err == nil && w != nil && strings.TrimSpace(w.String("host")) != "" {
		return dir
	}
	return resolveCallerRelativePath(dir, callerCwd)
}

func resolveCallerRelativePath(p, callerCwd string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || callerCwd == "" {
		return p
	}
	if filepath.IsAbs(trimmed) || trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		return trimmed
	}
	return filepath.Join(callerCwd, trimmed)
}

func strSliceVal(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	switch v := m[key].(type) {
	case []string:
		out := make([]string, len(v))
		copy(out, v)
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func floatVal(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return f
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return f
		}
	}
	return 0
}

// handleUDSWorkerClose executes `curia close` inside the unsandboxed daemon process via UDS
// so callers running inside a restricted sandbox (blocked /tmp/tmux-* or ~/.ssh/*) still
// reliably kill local and remote tmux windows and never leave zombie windows behind.
func (d *Daemon) handleUDSWorkerClose(ctx context.Context, params map[string]any) (map[string]any, int, error) {
	name := strings.TrimSpace(strVal(params, "name"))
	if name == "" {
		return nil, 1, fmt.Errorf("close: worker name is required")
	}
	mgr := d.workerManager()
	defer mgr.Shutdown()

	res, err := mgr.Close(ctx, worker.CloseOptions{
		Name:          name,
		KillLeftovers: boolVal(params, "kill_leftovers", false),
		Force:         boolVal(params, "force", false),
	})
	if err != nil {
		return nil, 1, err
	}

	d.stopLiveStream(name, true, "uds.close")
	d.clearRemoteInspectorCache(name)
	if res != nil && res.Name != "" && res.Name != name {
		d.stopLiveStream(res.Name, true, "uds.close")
		d.clearRemoteInspectorCache(res.Name)
	}
	d.broadcastStateAsync(true, "worker.closed", false)

	out := map[string]any{
		"ok":     !res.WindowKillFailed,
		"stdout": res.Message + "\n",
		"result": res,
	}
	exitCode := 0
	if res.WindowKillFailed {
		out["stderr"] = res.Warning + "\n"
		exitCode = 1
	}
	return out, exitCode, nil
}

// handleUDSWorkerShelve executes `curia shelve` inside the unsandboxed daemon process via UDS.
func (d *Daemon) handleUDSWorkerShelve(ctx context.Context, params map[string]any) (map[string]any, int, error) {
	name := strings.TrimSpace(strVal(params, "name"))
	if name == "" {
		return nil, 1, fmt.Errorf("shelve: worker name is required")
	}
	mgr := d.workerManager()
	defer mgr.Shutdown()

	res, err := mgr.Shelve(ctx, worker.ShelveOptions{
		Name:    name,
		Note:    strVal(params, "note"),
		AsName:  strVal(params, "as"),
		Force:   boolVal(params, "force", false),
		Handoff: boolVal(params, "handoff", false),
	})
	if err != nil {
		return nil, 1, err
	}

	d.stopLiveStream(name, true, "uds.shelve")
	if res != nil && res.Name != "" && res.Name != name {
		d.stopLiveStream(res.Name, true, "uds.shelve")
	}
	d.Events.Broadcast("worker_shelved", map[string]any{"worker": res.Name}, res.Name)
	d.broadcastStateAsync(true, "worker.shelved", false)

	out := map[string]any{
		"ok":     !res.WindowKillFailed,
		"stdout": res.Message + "\n",
		"result": res,
	}
	exitCode := 0
	if res.WindowKillFailed {
		out["stderr"] = res.Warning + "\n"
		exitCode = 1
	}
	return out, exitCode, nil
}

// handleUDSWorkerLeftovers executes `curia leftovers [NAME] [--kill]` inside the unsandboxed
// daemon process via UDS so orphan local and remote tmux windows can be inspected and killed
// reliably even when invoked from a sandboxed secretary session.
func (d *Daemon) handleUDSWorkerLeftovers(ctx context.Context, params map[string]any) (map[string]any, int, error) {
	mgr := d.workerManager()
	defer mgr.Shutdown()

	res, err := mgr.Leftovers(worker.LeftoversOptions{
		Name:           strVal(params, "name"),
		Kill:           boolVal(params, "kill", false),
		CallerTmuxPane: strVal(params, "caller_tmux_pane"),
	})
	if err != nil {
		return nil, 1, err
	}

	var stderrLines []string
	stderrLines = append(stderrLines, res.Warnings...)
	stderrLines = append(stderrLines, res.Errors...)

	out := map[string]any{
		"ok":     len(res.Errors) == 0,
		"stdout": res.Message + "\n",
		"result": res,
	}
	if len(stderrLines) > 0 {
		out["stderr"] = strings.Join(stderrLines, "\n") + "\n"
	}
	exitCode := 0
	if len(res.Errors) > 0 {
		exitCode = 1
	}
	return out, exitCode, nil
}

func (d *Daemon) lookupHostMuxForHostConfig(hc worker.RemoteHostConfig) *remote.HostMux {
	if d.RemoteMux == nil || d.opts.DisableRemoteMux {
		return nil
	}
	hostSpec := hc.Alias
	if hostSpec == "" {
		hostSpec = hc.Target
	}
	cfg := config.Load(d.Home)
	rt, err := resolveRemoteTargetSpec(hostSpec, cfg)
	if err != nil {
		return nil
	}
	if hc.TmuxSession != "" {
		rt.TmuxSession = hc.TmuxSession
	}
	dialOpts := d.buildRemoteDialOptions(rt)
	if dialOpts.SSHConfig == nil {
		dialOpts.SSHConfig = remote.LoadDefaultSSHConfig()
	}
	resolved, err := dialOpts.SSHConfig.Resolve(rt.dialTarget())
	if err != nil {
		return nil
	}
	return d.RemoteMux.Get(resolved.CanonicalHostKey())
}

func runDaemonSSHCommand(ctx context.Context, cli *ssh.Client, cmd string) (string, error) {
	sess, err := cli.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	stopCancel := context.AfterFunc(ctx, func() {
		_ = sess.Close()
	})
	defer stopCancel()
	out, err := sess.CombinedOutput(cmd)
	if err != nil && ctx.Err() != nil {
		return string(out), ctx.Err()
	}
	return string(out), err
}

func isRemoteTmuxGoneText(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	if strings.Contains(low, "permission denied") ||
		strings.Contains(low, "operation not permitted") ||
		strings.Contains(low, "command not found") ||
		strings.Contains(low, "error connecting to") {
		return false
	}
	return strings.Contains(low, "can't find window") ||
		strings.Contains(low, "can't find session") ||
		strings.Contains(low, "can't find pane") ||
		strings.Contains(low, "no server running")
}

// daemonRemoteKillWindow kills a remote tmux window using a connected HostMux Channel 1
// (`tmux.kill_window`) when available, transparently falling back to SSH execution over the
// daemon's reused SSH connection or a direct DialSSH. Never swallows failures.
func (d *Daemon) daemonRemoteKillWindow(ctx context.Context, hc worker.RemoteHostConfig, windowID string) error {
	windowID = strings.TrimSpace(windowID)
	if windowID == "" {
		return nil
	}
	if mux := d.lookupHostMuxForHostConfig(hc); mux != nil && mux.Connected() {
		cmdCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		resp, err := mux.SendHostCommand(cmdCtx, "tmux.kill_window", map[string]any{"target": windowID})
		cancel()
		if err == nil && resp != nil {
			if resp.OK {
				return nil
			}
			if isRemoteTmuxGoneText(resp.Error) {
				return nil
			}
			// Backward compatibility: older remote-agent binaries may not implement tmux.kill_window yet.
			if !strings.Contains(strings.ToLower(resp.Error), "unknown host_cmd") {
				return fmt.Errorf("remote tmux.kill_window %s on %s failed: %s", windowID, hc.Target, resp.Error)
			}
		}
	}

	hostSpec := hc.Alias
	if hostSpec == "" {
		hostSpec = hc.Target
	}
	cli, closeFn, err := d.acquireRemoteSSHClient(ctx, hostSpec, hc.TmuxSession)
	if err != nil {
		return fmt.Errorf("ssh dial %s to kill remote window %s failed: %w", hc.Target, windowID, err)
	}
	defer closeFn()
	out, err := runDaemonSSHCommand(ctx, cli, fmt.Sprintf("tmux kill-window -t %s", agents.ShellQuote(windowID)))
	if err != nil {
		if isRemoteTmuxGoneText(out) {
			return nil
		}
		msg := strings.TrimSpace(out)
		if msg != "" {
			return fmt.Errorf("remote tmux kill-window -t %s on %s failed: %v (%s)", windowID, hc.Target, err, msg)
		}
		return fmt.Errorf("remote tmux kill-window -t %s on %s failed: %v", windowID, hc.Target, err)
	}
	return nil
}

// daemonRemoteListWindows lists remote tmux windows using a connected HostMux Channel 1
// (`tmux.list_windows`) when available, falling back to SSH execution via acquireRemoteSSHClient.
func (d *Daemon) daemonRemoteListWindows(ctx context.Context, hc worker.RemoteHostConfig) ([]worker.RemoteTmuxWindow, error) {
	sess := strings.TrimSpace(hc.TmuxSession)
	if sess == "" {
		sess = remote.DefaultRemoteTmuxSession
	}
	if mux := d.lookupHostMuxForHostConfig(hc); mux != nil && mux.Connected() {
		cmdCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		resp, err := mux.SendHostCommand(cmdCtx, "tmux.list_windows", map[string]any{"session": sess})
		cancel()
		if err == nil && resp != nil && resp.OK && resp.Payload != nil {
			out, _ := resp.Payload["output"].(string)
			errText, _ := resp.Payload["error"].(string)
			if strings.TrimSpace(errText) != "" && strings.TrimSpace(out) == "" {
				if isRemoteTmuxGoneText(errText) {
					return nil, nil
				}
				return nil, fmt.Errorf("remote tmux.list_windows on %s: %s", hc.Target, errText)
			}
			return worker.ParseRemoteTmuxWindowsOutput(out), nil
		}
	}

	hostSpec := hc.Alias
	if hostSpec == "" {
		hostSpec = hc.Target
	}
	cli, closeFn, err := d.acquireRemoteSSHClient(ctx, hostSpec, sess)
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s failed: %w", hc.Target, err)
	}
	defer closeFn()
	cmd := fmt.Sprintf("tmux list-windows -t =%s -F '#{window_id}|#{window_name}|#{pane_dead}'", agents.ShellQuote(sess))
	out, err := runDaemonSSHCommand(ctx, cli, cmd)
	if err != nil {
		if isRemoteTmuxGoneText(out) {
			return nil, nil
		}
		msg := strings.TrimSpace(out)
		if msg != "" {
			return nil, fmt.Errorf("remote tmux list-windows on %s failed: %v (%s)", hc.Target, err, msg)
		}
		return nil, fmt.Errorf("remote tmux list-windows on %s failed: %v", hc.Target, err)
	}
	return worker.ParseRemoteTmuxWindowsOutput(out), nil
}

// daemonRemoteCleanupFiles cleans remote worker state files using connected HostMux when available.
func (d *Daemon) daemonRemoteCleanupFiles(ctx context.Context, hc worker.RemoteHostConfig, workerName string) error {
	if mux := d.lookupHostMuxForHostConfig(hc); mux != nil && mux.Connected() {
		cmdCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		resp, err := mux.SendHostCommand(cmdCtx, "worker.cleanup_files", map[string]any{"worker": workerName})
		cancel()
		if err == nil && resp != nil && resp.OK {
			return nil
		}
	}
	hostSpec := hc.Alias
	if hostSpec == "" {
		hostSpec = hc.Target
	}
	cli, closeFn, err := d.acquireRemoteSSHClient(ctx, hostSpec, hc.TmuxSession)
	if err != nil {
		return err
	}
	defer closeFn()
	_, err = runDaemonSSHCommand(ctx, cli, fmt.Sprintf("rm -rf \"$HOME/.curia-remote/workers/\"%s", agents.ShellQuote(workerName)))
	return err
}
