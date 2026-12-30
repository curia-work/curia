package plugins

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
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
)

// HostHandlers provides host-side implementations for permission-gated plugin
// callbacks and declarative effects.
type HostHandlers struct {
	ListReminders        func(ctx context.Context) ([]map[string]any, error)
	LookupReminderTarget func(ctx context.Context, id string) (string, error)
	RaiseAlert           func(ctx context.Context, message, key string) error
	MoveSecretaryRemind  func(ctx context.Context, id, newDue, reason string) error
	LogLifecycle         func(ctx context.Context, line string) error
	SendMuxKeys          func(ctx context.Context, target string, keys []string) error
	OnWarning            func(pluginName, msg string)
}

// CircuitState describes a plugin's watchdog_tick circuit breaker state.
type CircuitState struct {
	ConsecutiveFailures int       `json:"consecutive_failures"`
	Open                bool      `json:"open"`
	OpenUntil           time.Time `json:"open_until,omitempty"`
	LastError           string    `json:"last_error,omitempty"`
}

// PluginRecord combines a discovered plugin with its cached/live manifest and health.
type PluginRecord struct {
	Plugin    DiscoveredPlugin `json:"plugin"`
	Manifest  *Manifest        `json:"manifest,omitempty"`
	Unhealthy bool             `json:"unhealthy,omitempty"`
	LastError string           `json:"last_error,omitempty"`
	Circuit   CircuitState     `json:"circuit"`
}

// InvokeResult is the parsed outcome of a single JSON-over-stdio plugin RPC call.
type InvokeResult struct {
	Response       ResponseEnvelope `json:"response"`
	AppliedEffects []Effect         `json:"applied_effects,omitempty"`
	RejectedEffect []string         `json:"rejected_effects,omitempty"`
	Stderr         string           `json:"stderr,omitempty"`
}

// WatchdogTickResult captures the isolated outcome of one plugin's watchdog_tick.
type WatchdogTickResult struct {
	Plugin  string `json:"plugin"`
	Skipped bool   `json:"skipped,omitempty"`
	Summary string `json:"summary,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Manager coordinates plugin discovery, manifest caching, JSON-over-stdio RPC
// execution, permission enforcement, and circuit breaking.
type Manager struct {
	CuriaHome          string
	Lang               string
	CuriaVersion       string
	GrantedPermissions map[string][]string
	Handlers           HostHandlers
	Now                func() time.Time

	mu       sync.Mutex
	circuits map[string]*circuitEntry
}

type circuitEntry struct {
	consecutiveFailures int
	openUntil           time.Time
	lastError           string
}

// NewManager constructs a plugin Manager using CuriaHome and config.json settings.
func NewManager(curiaHome string, handlers HostHandlers) *Manager {
	if curiaHome == "" {
		curiaHome = config.DefaultHome()
	}
	cfg := config.Load(curiaHome)
	perms := loadPluginPermissionsFromConfig(cfg)
	return &Manager{
		CuriaHome:          curiaHome,
		Lang:               cfg.Lang(),
		CuriaVersion:       "v1",
		GrantedPermissions: perms,
		Handlers:           handlers,
		Now:                time.Now,
		circuits:           map[string]*circuitEntry{},
	}
}

func loadPluginPermissionsFromConfig(cfg *config.Config) map[string][]string {
	out := map[string][]string{}
	if cfg == nil || cfg.Raw == nil {
		return out
	}
	rawPerms, ok := cfg.Raw["plugin_permissions"].(map[string]any)
	if !ok {
		return out
	}
	for name, val := range rawPerms {
		arr, ok := val.([]any)
		if !ok {
			continue
		}
		var list []string
		for _, item := range arr {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				list = append(list, strings.TrimSpace(s))
			}
		}
		out[name] = list
	}
	return out
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) warn(pluginName, format string, args ...any) {
	if m.Handlers.OnWarning != nil {
		m.Handlers.OnWarning(pluginName, fmt.Sprintf(format, args...))
	}
}

func (m *Manager) hasGrantedPermission(pluginName string, manifest *Manifest, perm string) bool {
	if manifest == nil || !manifest.HasDeclaredPermission(perm) {
		return false
	}
	if m.GrantedPermissions == nil {
		return false
	}
	for _, p := range m.GrantedPermissions[pluginName] {
		if p == perm {
			return true
		}
	}
	return false
}

// CircuitStatus returns the current circuit breaker status for pluginName.
func (m *Manager) CircuitStatus(pluginName string) CircuitState {
	m.mu.Lock()
	defer m.mu.Unlock()
	ent := m.circuits[pluginName]
	if ent == nil {
		return CircuitState{}
	}
	now := m.now()
	open := !ent.openUntil.IsZero() && now.Before(ent.openUntil)
	return CircuitState{
		ConsecutiveFailures: ent.consecutiveFailures,
		Open:                open,
		OpenUntil:           ent.openUntil,
		LastError:           ent.lastError,
	}
}

func (m *Manager) isCircuitOpen(pluginName string) (bool, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ent := m.circuits[pluginName]
	if ent == nil {
		return false, time.Time{}
	}
	if !ent.openUntil.IsZero() && m.now().Before(ent.openUntil) {
		return true, ent.openUntil
	}
	return false, time.Time{}
}

func (m *Manager) recordWatchdogSuccess(pluginName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.circuits == nil {
		m.circuits = map[string]*circuitEntry{}
	}
	m.circuits[pluginName] = &circuitEntry{}
}

func (m *Manager) recordWatchdogFailure(pluginName, errMsg string) CircuitState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.circuits == nil {
		m.circuits = map[string]*circuitEntry{}
	}
	ent := m.circuits[pluginName]
	if ent == nil {
		ent = &circuitEntry{}
		m.circuits[pluginName] = ent
	}
	ent.consecutiveFailures++
	ent.lastError = errMsg
	if ent.consecutiveFailures >= CircuitBreakerThreshold {
		ent.openUntil = m.now().Add(CircuitBreakerCooldown)
	}
	open := !ent.openUntil.IsZero() && m.now().Before(ent.openUntil)
	return CircuitState{
		ConsecutiveFailures: ent.consecutiveFailures,
		Open:                open,
		OpenUntil:           ent.openUntil,
		LastError:           ent.lastError,
	}
}

// DiscoverAndSync discovers all external plugins, refreshes manifests via
// plugin.describe only when executable (mtime_ns, size) changes, and persists
// the manifest cache to $CURIA_HOME/cache/plugins-manifest.json (§2.2).
func (m *Manager) DiscoverAndSync(ctx context.Context) ([]PluginRecord, []DiscoveryWarning) {
	discovered, warnings := Discover(m.CuriaHome)
	cache := LoadManifestCache(m.CuriaHome)
	cacheDirty := false

	seen := make(map[string]bool, len(discovered))
	records := make([]PluginRecord, 0, len(discovered))

	for _, p := range discovered {
		seen[p.Name] = true
		cached, ok := cache.Plugins[p.Name]
		if ok && cached.MatchesPlugin(p) {
			records = append(records, PluginRecord{
				Plugin:   p,
				Manifest: cached.Manifest,
				Circuit:  m.CircuitStatus(p.Name),
			})
			continue
		}

		// Cache miss or executable changed: invoke plugin.describe handshake.
		manifest, err := m.Describe(ctx, p)
		nowISO := m.now().UTC().Format(time.RFC3339)
		if err != nil {
			m.warn(p.Name, "plugin.describe failed: %v", err)
			cache.Plugins[p.Name] = ManifestCacheEntry{
				ExecPath:  p.ExecPath,
				MtimeNs:   p.MtimeNs,
				Size:      p.Size,
				Unhealthy: true,
				LastError: err.Error(),
				UpdatedAt: nowISO,
			}
			cacheDirty = true
			records = append(records, PluginRecord{
				Plugin:    p,
				Unhealthy: true,
				LastError: err.Error(),
				Circuit:   m.CircuitStatus(p.Name),
			})
			continue
		}

		cache.Plugins[p.Name] = ManifestCacheEntry{
			ExecPath:  p.ExecPath,
			MtimeNs:   p.MtimeNs,
			Size:      p.Size,
			Manifest:  manifest,
			Unhealthy: false,
			UpdatedAt: nowISO,
		}
		cacheDirty = true
		records = append(records, PluginRecord{
			Plugin:   p,
			Manifest: manifest,
			Circuit:  m.CircuitStatus(p.Name),
		})
	}

	// Prune deleted plugins from cache.
	for name := range cache.Plugins {
		if !seen[name] {
			delete(cache.Plugins, name)
			cacheDirty = true
		}
	}

	if cacheDirty && len(discovered) > 0 || (cacheDirty && len(cache.Plugins) == 0) {
		if _, err := os.Stat(ManifestCachePath(m.CuriaHome)); err == nil || len(discovered) > 0 {
			if err := SaveManifestCache(m.CuriaHome, cache); err != nil {
				m.warn("", "failed to save manifest cache: %v", err)
			}
		}
	}

	return records, warnings
}

// Describe invokes plugin.describe on a single discovered plugin and validates its manifest.
func (m *Manager) Describe(ctx context.Context, plugin DiscoveredPlugin) (*Manifest, error) {
	lang := m.Lang
	if lang == "" {
		lang = "en"
	}
	ver := m.CuriaVersion
	if ver == "" {
		ver = "v1"
	}
	res, err := m.Invoke(ctx, plugin, nil, MethodDescribe, map[string]any{
		"curia_version": ver,
		"lang":          lang,
	})
	if err != nil {
		return nil, err
	}
	if !res.Response.OK {
		if res.Response.Error != nil {
			return nil, fmt.Errorf("%s: %s", res.Response.Error.Code, res.Response.Error.Message)
		}
		return nil, errors.New("plugin.describe returned ok=false")
	}
	var manifest Manifest
	if err := json.Unmarshal(res.Response.Result, &manifest); err != nil {
		return nil, fmt.Errorf("invalid manifest JSON: %w", err)
	}
	if manifest.Protocol != ProtocolID {
		return nil, fmt.Errorf("unsupported plugin protocol %q (expected %q)", manifest.Protocol, ProtocolID)
	}
	if manifest.Name == "" {
		manifest.Name = plugin.Name
	}
	return &manifest, nil
}

// buildPluginEnv constructs the sanitized environment for an external plugin (§3.1).
// Secret variables (daemon.token, CURIA_BRIDGE_TOKEN, API keys, etc.) are excluded.
func (m *Manager) buildPluginEnv(pluginName string) []string {
	absHome, err := filepath.Abs(m.CuriaHome)
	if err != nil {
		absHome = m.CuriaHome
	}
	lang := m.Lang
	if lang == "" {
		lang = "en"
	}

	env := make([]string, 0, 16)
	allowExact := map[string]bool{
		"HOME":   true,
		"PATH":   true,
		"TMPDIR": true,
		"LANG":   true,
	}
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if allowExact[k] || strings.HasPrefix(k, "LC_") {
			env = append(env, kv)
		}
	}
	env = append(env,
		"CURIA_PLUGIN_PROTOCOL=v1",
		"CURIA_PLUGIN_NAME="+pluginName,
		"CURIA_HOME="+absHome,
		"CURIA_LANG="+lang,
	)
	return env
}

// boundedDiscardWriter retains up to max bytes and silently discards all
// subsequent writes so a chatty plugin writing >128 KiB to stderr never stalls
// on a full OS pipe buffer.
type boundedDiscardWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (w *boundedDiscardWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if rem := w.max - w.buf.Len(); rem > 0 {
		if len(p) <= rem {
			w.buf.Write(p)
		} else {
			w.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (w *boundedDiscardWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// Invoke executes a single JSON-over-stdio RPC call against plugin, enforcing
// framing limits, timeouts, process-group kill, bidirectional callbacks, and
// audited effect execution (§3, §4, §5).
func (m *Manager) Invoke(ctx context.Context, plugin DiscoveredPlugin, manifest *Manifest, method string, params any) (*InvokeResult, error) {
	if params == nil {
		params = map[string]any{}
	}
	var overrides map[string]int
	if manifest != nil {
		overrides = manifest.TimeoutOverrides
	}
	timeout := TimeoutBudget(method, overrides)
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.Command(plugin.ExecPath, StdioFlag)
	cmd.Env = m.buildPluginEnv(plugin.Name)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrBuf := &boundedDiscardWriter{max: MaxStderrBytes}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start plugin %s: %w", plugin.Name, err)
	}
	pgid := cmd.Process.Pid

	// Watch context cancellation/timeout to kill the entire process group.
	doneCh := make(chan struct{})
	stopWatcher := sync.OnceFunc(func() { close(doneCh) })
	var timedOut atomic.Bool
	go func() {
		select {
		case <-callCtx.Done():
			timedOut.Store(true)
			killProcessGroup(pgid, canonicalMethodName(method) == MethodCommandExec)
		case <-doneCh:
		}
	}()

	// Write single NDJSON request envelope.
	reqID := "1"
	reqEnv := RequestEnvelope{
		V:      ProtocolVersion,
		ID:     reqID,
		Method: method,
		Params: params,
	}
	reqBytes, err := json.Marshal(reqEnv)
	if err != nil {
		stopWatcher()
		killProcessGroup(pgid, false)
		_ = cmd.Wait()
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	reqBytes = append(reqBytes, '\n')
	if _, err := stdinPipe.Write(reqBytes); err != nil {
		stopWatcher()
		killProcessGroup(pgid, false)
		_ = cmd.Wait()
		return nil, fmt.Errorf("write request to plugin %s: %w", plugin.Name, err)
	}

	allowCallbacks := manifest != nil && manifest.HostCallbacks
	if !allowCallbacks {
		_ = stdinPipe.Close()
	}

	// Read NDJSON frames from stdout with 4 MiB max frame limit.
	reader := bufio.NewReaderSize(stdoutPipe, 64*1024)
	var respEnv *ResponseEnvelope
	var protoErr error

	for {
		line, err := readBoundedLine(reader, MaxFrameBytes)
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) == 0 {
				break
			}
			protoErr = err
			break
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		var probe struct {
			V    int    `json:"v"`
			ID   string `json:"id"`
			CBID string `json:"cb_id"`
			Call string `json:"call"`
		}
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			protoErr = fmt.Errorf("malformed JSON frame from plugin %s: %w", plugin.Name, err)
			break
		}
		if probe.V != ProtocolVersion {
			protoErr = fmt.Errorf("invalid protocol frame version %d from plugin %s", probe.V, plugin.Name)
			break
		}

		// Bidirectional host callback frame?
		if probe.CBID != "" && probe.Call != "" {
			var cbReq CallbackRequest
			if err := json.Unmarshal(trimmed, &cbReq); err != nil {
				protoErr = fmt.Errorf("malformed callback frame from plugin %s: %w", plugin.Name, err)
				break
			}
			reply := m.handleCallback(callCtx, plugin.Name, manifest, allowCallbacks, cbReq)
			replyBytes, _ := json.Marshal(reply)
			replyBytes = append(replyBytes, '\n')
			if _, werr := stdinPipe.Write(replyBytes); werr != nil {
				protoErr = fmt.Errorf("write callback reply to plugin %s: %w", plugin.Name, werr)
				break
			}
			continue
		}

		// Terminal response frame.
		var resp ResponseEnvelope
		if err := json.Unmarshal(trimmed, &resp); err != nil {
			protoErr = fmt.Errorf("malformed response frame from plugin %s: %w", plugin.Name, err)
			break
		}
		if resp.ID != reqID {
			protoErr = fmt.Errorf("mismatched response id %q (want %q) from plugin %s", resp.ID, reqID, plugin.Name)
			break
		}
		respEnv = &resp
		break
	}

	if allowCallbacks {
		_ = stdinPipe.Close()
	}

	// If a protocol or frame-size error occurred, immediately terminate the
	// process group before Wait so we never stall waiting for timeout.
	if protoErr != nil {
		stopWatcher()
		killProcessGroup(pgid, false)
		_ = cmd.Wait()
		if timedOut.Load() {
			return nil, fmt.Errorf("plugin %s method %s timed out after %v", plugin.Name, method, timeout)
		}
		return nil, protoErr
	}

	// Wait for process exit; if the plugin already sent its terminal response
	// but lingers or spawned background grandchildren holding FDs open, reap
	// the process group promptly.
	waitErrCh := make(chan error, 1)
	go func() {
		waitErrCh <- cmd.Wait()
	}()
	var waitErr error
	if respEnv != nil {
		select {
		case waitErr = <-waitErrCh:
		case <-time.After(150 * time.Millisecond):
			stopWatcher()
			killProcessGroup(pgid, false)
			waitErr = <-waitErrCh
		}
	} else {
		waitErr = <-waitErrCh
	}
	stopWatcher()
	// Always kill any remaining background grandchildren in the plugin's process group.
	killProcessGroup(pgid, false)

	if timedOut.Load() {
		return nil, fmt.Errorf("plugin %s method %s timed out after %v", plugin.Name, method, timeout)
	}
	if respEnv == nil {
		if waitErr != nil {
			return nil, fmt.Errorf("plugin %s exited without response (%v); stderr=%q", plugin.Name, waitErr, strings.TrimSpace(stderrBuf.String()))
		}
		return nil, fmt.Errorf("plugin %s closed stdout without response", plugin.Name)
	}
	if waitErr != nil && respEnv.OK {
		return nil, fmt.Errorf("plugin %s exited non-zero after ok response (%v)", plugin.Name, waitErr)
	}

	result := &InvokeResult{
		Response: *respEnv,
		Stderr:   strings.TrimSpace(stderrBuf.String()),
	}

	// Apply audited effects if response succeeded.
	if respEnv.OK && len(respEnv.Effects) > 0 {
		reqTarget := extractRequestTarget(params)
		applied, rejected := m.applyEffects(callCtx, plugin.Name, manifest, method, reqTarget, respEnv.Effects)
		result.AppliedEffects = applied
		result.RejectedEffect = rejected
	}

	return result, nil
}

func (m *Manager) handleCallback(ctx context.Context, pluginName string, manifest *Manifest, allowCallbacks bool, req CallbackRequest) CallbackReply {
	if !allowCallbacks {
		return CallbackReply{
			V:    ProtocolVersion,
			CBID: req.CBID,
			OK:   false,
			Error: &ProtocolError{
				Code:    ErrCodePermissionDenied,
				Message: "plugin did not declare host_callbacks=true",
			},
		}
	}
	perm, known := requiredPermissionForCallback(req.Call)
	if !known {
		return CallbackReply{
			V:    ProtocolVersion,
			CBID: req.CBID,
			OK:   false,
			Error: &ProtocolError{
				Code:    ErrCodeInvalidArgs,
				Message: fmt.Sprintf("unknown host callback %q", req.Call),
			},
		}
	}
	if !m.hasGrantedPermission(pluginName, manifest, perm) {
		m.warn(pluginName, "denied callback %s: missing permission %s", req.Call, perm)
		return CallbackReply{
			V:    ProtocolVersion,
			CBID: req.CBID,
			OK:   false,
			Error: &ProtocolError{
				Code:    ErrCodePermissionDenied,
				Message: fmt.Sprintf("missing granted permission %q for %s", perm, req.Call),
			},
		}
	}

	switch req.Call {
	case CallbackRemindersList:
		if m.Handlers.ListReminders == nil {
			return CallbackReply{
				V:      ProtocolVersion,
				CBID:   req.CBID,
				OK:     true,
				Result: map[string]any{"reminders": []map[string]any{}},
			}
		}
		items, err := m.Handlers.ListReminders(ctx)
		if err != nil {
			return CallbackReply{
				V:    ProtocolVersion,
				CBID: req.CBID,
				OK:   false,
				Error: &ProtocolError{
					Code:    ErrCodeInternalError,
					Message: err.Error(),
				},
			}
		}
		if items == nil {
			items = []map[string]any{}
		}
		return CallbackReply{
			V:      ProtocolVersion,
			CBID:   req.CBID,
			OK:     true,
			Result: map[string]any{"reminders": items},
		}
	default:
		return CallbackReply{
			V:    ProtocolVersion,
			CBID: req.CBID,
			OK:   false,
			Error: &ProtocolError{
				Code:    ErrCodeInvalidArgs,
				Message: fmt.Sprintf("unsupported callback %q", req.Call),
			},
		}
	}
}

func (m *Manager) applyEffects(ctx context.Context, pluginName string, manifest *Manifest, method, reqTarget string, effects []Effect) ([]Effect, []string) {
	var applied []Effect
	var rejected []string

	for _, eff := range effects {
		if !effectAllowedForMethod(method, eff.Type) {
			msg := fmt.Sprintf("effect %q not allowed for method %s", eff.Type, method)
			m.warn(pluginName, "%s", msg)
			rejected = append(rejected, msg)
			continue
		}
		perm, ok := requiredPermissionForEffect(eff.Type)
		if !ok {
			msg := fmt.Sprintf("unknown effect type %q", eff.Type)
			m.warn(pluginName, "%s", msg)
			rejected = append(rejected, msg)
			continue
		}
		if !m.hasGrantedPermission(pluginName, manifest, perm) {
			msg := fmt.Sprintf("effect %q rejected: missing granted permission %q", eff.Type, perm)
			m.warn(pluginName, "%s", msg)
			rejected = append(rejected, msg)
			continue
		}

		switch eff.Type {
		case EffectAlertsRaise:
			if m.Handlers.RaiseAlert != nil {
				if err := m.Handlers.RaiseAlert(ctx, eff.Message, eff.Key); err != nil {
					rejected = append(rejected, fmt.Sprintf("alerts.raise failed: %v", err))
					continue
				}
			}
			applied = append(applied, eff)

		case EffectRemindersMoveSecretary:
			// Host MUST reject any reminder whose target != "secretary" (§4.3).
			if eff.Target != "" && eff.Target != "secretary" {
				msg := fmt.Sprintf("reminders.move_secretary rejected: target %q is not secretary", eff.Target)
				m.warn(pluginName, "%s", msg)
				rejected = append(rejected, msg)
				continue
			}
			if m.Handlers.LookupReminderTarget != nil {
				tgt, err := m.Handlers.LookupReminderTarget(ctx, eff.ID)
				if err != nil {
					msg := fmt.Sprintf("reminders.move_secretary rejected: lookup %q failed: %v", eff.ID, err)
					m.warn(pluginName, "%s", msg)
					rejected = append(rejected, msg)
					continue
				}
				if tgt != "secretary" {
					msg := fmt.Sprintf("reminders.move_secretary rejected: reminder %q targets %q (not secretary)", eff.ID, tgt)
					m.warn(pluginName, "%s", msg)
					rejected = append(rejected, msg)
					continue
				}
			} else if eff.Target != "secretary" {
				msg := fmt.Sprintf("reminders.move_secretary rejected: unverified target for reminder %q (missing LookupReminderTarget)", eff.ID)
				m.warn(pluginName, "%s", msg)
				rejected = append(rejected, msg)
				continue
			}
			if m.Handlers.MoveSecretaryRemind != nil {
				if err := m.Handlers.MoveSecretaryRemind(ctx, eff.ID, eff.NewDue, eff.Reason); err != nil {
					rejected = append(rejected, fmt.Sprintf("reminders.move_secretary failed: %v", err))
					continue
				}
			}
			applied = append(applied, eff)

		case EffectLogLifecycle:
			if m.Handlers.LogLifecycle != nil {
				if err := m.Handlers.LogLifecycle(ctx, eff.Line); err != nil {
					rejected = append(rejected, fmt.Sprintf("log.lifecycle failed: %v", err))
					continue
				}
			}
			applied = append(applied, eff)

		case EffectMuxSendKeys:
			// Valid ONLY during hook.answer_dialog for the exact target in request (§4.3).
			if canonicalMethodName(method) != MethodHookAnswerDialog || eff.Target == "" || eff.Target != reqTarget {
				msg := fmt.Sprintf("mux.send_keys rejected: target %q does not match request target %q", eff.Target, reqTarget)
				m.warn(pluginName, "%s", msg)
				rejected = append(rejected, msg)
				continue
			}
			if m.Handlers.SendMuxKeys != nil {
				if err := m.Handlers.SendMuxKeys(ctx, eff.Target, eff.Keys); err != nil {
					rejected = append(rejected, fmt.Sprintf("mux.send_keys failed: %v", err))
					continue
				}
			}
			applied = append(applied, eff)
		}
	}
	return applied, rejected
}

// LookupPlugin finds a discovered healthy external plugin by name (case-insensitive).
func (m *Manager) LookupPlugin(ctx context.Context, name string) (PluginRecord, bool) {
	want := strings.ToLower(strings.TrimSpace(name))
	if want == "" {
		return PluginRecord{}, false
	}
	records, _ := m.DiscoverAndSync(ctx)
	for _, rec := range records {
		if rec.Unhealthy || rec.Manifest == nil {
			continue
		}
		if strings.EqualFold(rec.Plugin.Name, want) || strings.EqualFold(rec.Manifest.Name, want) {
			return rec, true
		}
		if rec.Manifest.Agent != nil && strings.EqualFold(rec.Manifest.Agent.ID, want) {
			return rec, true
		}
	}
	return PluginRecord{}, false
}

// ExternalAgents returns all healthy discovered plugins that advertise an ExternalAgentSpec.
func (m *Manager) ExternalAgents(ctx context.Context) []PluginRecord {
	records, _ := m.DiscoverAndSync(ctx)
	var out []PluginRecord
	for _, rec := range records {
		if rec.Unhealthy || rec.Manifest == nil || rec.Manifest.Agent == nil {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// WidgetPluginRecord pairs a healthy plugin with its validated widget declarations.
type WidgetPluginRecord struct {
	Record  PluginRecord
	Widgets []WidgetSpec
}

// DiscoverWidgets returns all healthy discovered plugins that declare at least
// one valid declarative Workbench UI widget (§4.4).
func (m *Manager) DiscoverWidgets(ctx context.Context) []WidgetPluginRecord {
	records, _ := m.DiscoverAndSync(ctx)
	var out []WidgetPluginRecord
	for _, rec := range records {
		if rec.Unhealthy || rec.Manifest == nil {
			continue
		}
		ws := rec.Manifest.ValidWidgets()
		if len(ws) == 0 {
			continue
		}
		out = append(out, WidgetPluginRecord{
			Record:  rec,
			Widgets: ws,
		})
	}
	return out
}

// RenderWidget executes a plugin's declarative UI widget command via command.exec
// inside the standard stdio sandbox with host-enforced timeout, parsing and
// sanitizing the declarative WidgetData JSON output (§4.4).
func (m *Manager) RenderWidget(ctx context.Context, rec PluginRecord, spec WidgetSpec) (*WidgetData, error) {
	if rec.Unhealthy || rec.Manifest == nil {
		return nil, fmt.Errorf("plugin %q is unhealthy", rec.Plugin.Name)
	}
	timeout := spec.EffectiveTimeout()
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := spec.Args
	if args == nil {
		args = []string{}
	}
	params := map[string]any{
		"subcommand": spec.Command,
		"argv":       args,
	}
	res, err := m.Invoke(callCtx, rec.Plugin, rec.Manifest, MethodCommandExec, params)
	if err != nil {
		return nil, err
	}
	if !res.Response.OK {
		if res.Response.Error != nil {
			return nil, fmt.Errorf("%s: %s", res.Response.Error.Code, res.Response.Error.Message)
		}
		return nil, errors.New("widget command.exec returned ok=false")
	}
	var cmdOut struct {
		ExitCode int    `json:"exit_code"`
		Stdout   string `json:"stdout"`
		Stderr   string `json:"stderr"`
	}
	if err := json.Unmarshal(res.Response.Result, &cmdOut); err != nil {
		return nil, fmt.Errorf("invalid command.exec result: %w", err)
	}
	if cmdOut.ExitCode != 0 {
		msg := strings.TrimSpace(cmdOut.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(cmdOut.Stdout)
		}
		if msg != "" {
			return nil, fmt.Errorf("widget command %q exited with status %d: %s", spec.Command, cmdOut.ExitCode, clampWidgetText(msg, 160))
		}
		return nil, fmt.Errorf("widget command %q exited with status %d", spec.Command, cmdOut.ExitCode)
	}
	raw := strings.TrimSpace(cmdOut.Stdout)
	if raw == "" {
		return nil, fmt.Errorf("widget command %q returned empty stdout", spec.Command)
	}
	var data WidgetData
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil, fmt.Errorf("invalid widget JSON from %s/%s: %w", rec.Plugin.Name, spec.ID, err)
	}
	data.Sanitize()
	return &data, nil
}

// --- High-level Hook Dispatchers (with on-demand filtering & failure isolation) ---

func (m *Manager) pluginsForHook(ctx context.Context, hookName string) []PluginRecord {
	records, _ := m.DiscoverAndSync(ctx)
	var matched []PluginRecord
	for _, rec := range records {
		if rec.Unhealthy || rec.Manifest == nil {
			continue
		}
		if rec.Manifest.SupportsHook(hookName) {
			matched = append(matched, rec)
		}
	}
	return matched
}

// HookAgentArgs collects extra CLI args from plugins subscribing to "agent_args".
func (m *Manager) HookAgentArgs(ctx context.Context, params map[string]any) []string {
	var allArgs []string
	for _, rec := range m.pluginsForHook(ctx, "agent_args") {
		res, err := m.Invoke(ctx, rec.Plugin, rec.Manifest, MethodHookAgentArgs, params)
		if err != nil || !res.Response.OK {
			m.warn(rec.Plugin.Name, "hook.agent_args skipped: err=%v", err)
			continue
		}
		var out struct {
			Args []string `json:"args"`
		}
		if err := json.Unmarshal(res.Response.Result, &out); err != nil {
			m.warn(rec.Plugin.Name, "hook.agent_args bad result: %v", err)
			continue
		}
		allArgs = append(allArgs, out.Args...)
	}
	return allArgs
}

// HookPrompt collects markdown snippets from plugins subscribing to "prompt".
func (m *Manager) HookPrompt(ctx context.Context, params map[string]any) []string {
	var snippets []string
	for _, rec := range m.pluginsForHook(ctx, "prompt") {
		res, err := m.Invoke(ctx, rec.Plugin, rec.Manifest, MethodHookPrompt, params)
		if err != nil || !res.Response.OK {
			m.warn(rec.Plugin.Name, "hook.prompt skipped: err=%v", err)
			continue
		}
		var out struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(res.Response.Result, &out); err != nil {
			m.warn(rec.Plugin.Name, "hook.prompt bad result: %v", err)
			continue
		}
		if strings.TrimSpace(out.Text) != "" {
			snippets = append(snippets, out.Text)
		}
	}
	return snippets
}

// HookAnswerDialog dispatches hook.answer_dialog to subscribed plugins until one handles it.
// If the plugin returns handled=true with keys and has mux:answer_dialog permission,
// the host invokes SendMuxKeys if it wasn't already triggered via an explicit mux.send_keys effect.
func (m *Manager) HookAnswerDialog(ctx context.Context, params map[string]any) (bool, []string, string) {
	reqTarget := extractRequestTarget(params)
	for _, rec := range m.pluginsForHook(ctx, "answer_dialog") {
		res, err := m.Invoke(ctx, rec.Plugin, rec.Manifest, MethodHookAnswerDialog, params)
		if err != nil || !res.Response.OK {
			m.warn(rec.Plugin.Name, "hook.answer_dialog skipped: err=%v", err)
			continue
		}
		var out struct {
			Handled bool     `json:"handled"`
			Keys    []string `json:"keys"`
		}
		if err := json.Unmarshal(res.Response.Result, &out); err != nil {
			m.warn(rec.Plugin.Name, "hook.answer_dialog bad result: %v", err)
			continue
		}
		if !out.Handled {
			continue
		}
		if len(out.Keys) > 0 {
			alreadySent := false
			for _, eff := range res.AppliedEffects {
				if eff.Type == EffectMuxSendKeys {
					alreadySent = true
					break
				}
			}
			if !alreadySent {
				if !m.hasGrantedPermission(rec.Plugin.Name, rec.Manifest, PermMuxAnswerDialog) {
					m.warn(rec.Plugin.Name, "hook.answer_dialog keys rejected: missing permission %s", PermMuxAnswerDialog)
					continue
				}
				if m.Handlers.SendMuxKeys != nil && reqTarget != "" {
					if err := m.Handlers.SendMuxKeys(ctx, reqTarget, out.Keys); err != nil {
						m.warn(rec.Plugin.Name, "hook.answer_dialog SendMuxKeys failed: %v", err)
						continue
					}
				}
			}
		}
		return true, out.Keys, rec.Plugin.Name
	}
	return false, nil, ""
}

// HookReported notifies plugins subscribed to "reported".
func (m *Manager) HookReported(ctx context.Context, params map[string]any) {
	for _, rec := range m.pluginsForHook(ctx, "reported") {
		res, err := m.Invoke(ctx, rec.Plugin, rec.Manifest, MethodHookReported, params)
		if err != nil {
			m.warn(rec.Plugin.Name, "hook.reported error: %v", err)
		} else if !res.Response.OK {
			m.warn(rec.Plugin.Name, "hook.reported ok=false: %+v", res.Response.Error)
		}
	}
}

// HookReportedAsync fires HookReported in a detached goroutine so hot-path
// `curia report` never blocks (§4.2).
func (m *Manager) HookReportedAsync(params map[string]any) {
	go func() {
		m.HookReported(context.Background(), params)
	}()
}

// HookRemindCheck collects advisory notes from plugins subscribed to "remind_check".
func (m *Manager) HookRemindCheck(ctx context.Context, params map[string]any) []string {
	var notes []string
	for _, rec := range m.pluginsForHook(ctx, "remind_check") {
		res, err := m.Invoke(ctx, rec.Plugin, rec.Manifest, MethodHookRemindCheck, params)
		if err != nil || !res.Response.OK {
			m.warn(rec.Plugin.Name, "hook.remind_check skipped: err=%v", err)
			continue
		}
		var out struct {
			Notes []string `json:"notes"`
		}
		if err := json.Unmarshal(res.Response.Result, &out); err != nil {
			m.warn(rec.Plugin.Name, "hook.remind_check bad result: %v", err)
			continue
		}
		for _, n := range out.Notes {
			if strings.TrimSpace(n) != "" {
				notes = append(notes, n)
			}
		}
	}
	return notes
}

// HookDailyContext collects daily context sections from plugins subscribed to "daily_context".
func (m *Manager) HookDailyContext(ctx context.Context, params map[string]any) []string {
	var sections []string
	for _, rec := range m.pluginsForHook(ctx, "daily_context") {
		res, err := m.Invoke(ctx, rec.Plugin, rec.Manifest, MethodHookDailyContext, params)
		if err != nil || !res.Response.OK {
			m.warn(rec.Plugin.Name, "hook.daily_context skipped: err=%v", err)
			continue
		}
		var out struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(res.Response.Result, &out); err != nil {
			m.warn(rec.Plugin.Name, "hook.daily_context bad result: %v", err)
			continue
		}
		if strings.TrimSpace(out.Text) != "" {
			sections = append(sections, out.Text)
		}
	}
	return sections
}

// HookWatchdogTick dispatches hook.watchdog_tick with per-plugin circuit breaking
// (>= 5 consecutive failures -> 5 min cooldown per §5.2).
func (m *Manager) HookWatchdogTick(ctx context.Context, params map[string]any) []WatchdogTickResult {
	var results []WatchdogTickResult
	for _, rec := range m.pluginsForHook(ctx, "watchdog_tick") {
		if open, until := m.isCircuitOpen(rec.Plugin.Name); open {
			results = append(results, WatchdogTickResult{
				Plugin:  rec.Plugin.Name,
				Skipped: true,
				Error:   fmt.Sprintf("circuit open until %s", until.UTC().Format(time.RFC3339)),
			})
			continue
		}
		res, err := m.Invoke(ctx, rec.Plugin, rec.Manifest, MethodHookWatchdogTick, params)
		if err != nil {
			m.recordWatchdogFailure(rec.Plugin.Name, err.Error())
			m.warn(rec.Plugin.Name, "hook.watchdog_tick failed: %v", err)
			results = append(results, WatchdogTickResult{
				Plugin: rec.Plugin.Name,
				Error:  err.Error(),
			})
			continue
		}
		if !res.Response.OK {
			errMsg := "ok=false"
			if res.Response.Error != nil {
				errMsg = fmt.Sprintf("%s: %s", res.Response.Error.Code, res.Response.Error.Message)
			}
			m.recordWatchdogFailure(rec.Plugin.Name, errMsg)
			m.warn(rec.Plugin.Name, "hook.watchdog_tick error: %s", errMsg)
			results = append(results, WatchdogTickResult{
				Plugin: rec.Plugin.Name,
				Error:  errMsg,
			})
			continue
		}
		m.recordWatchdogSuccess(rec.Plugin.Name)
		var out struct {
			Summary string `json:"summary"`
		}
		_ = json.Unmarshal(res.Response.Result, &out)
		results = append(results, WatchdogTickResult{
			Plugin:  rec.Plugin.Name,
			Summary: out.Summary,
		})
	}
	return results
}

// ExecCommand runs a plugin CLI subcommand in either "passthrough" mode
// (`<plugin> --curia-cli <subcommand> <args...>`) or "rpc" mode (`command.exec`).
// On timeout, returns exit code 124 per §5.1.
func (m *Manager) ExecCommand(
	ctx context.Context,
	pluginName, subcommand string,
	argv []string,
	stdinText string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) (int, error) {
	records, _ := m.DiscoverAndSync(ctx)
	var target *PluginRecord
	for i := range records {
		if records[i].Plugin.Name == pluginName {
			target = &records[i]
			break
		}
	}
	if target == nil {
		return 1, fmt.Errorf("plugin %q not found", pluginName)
	}
	if target.Unhealthy || target.Manifest == nil {
		return 1, fmt.Errorf("plugin %q is unhealthy: %s", pluginName, target.LastError)
	}

	cmdSpec, ok := target.Manifest.LookupCommand(subcommand)
	mode := "rpc"
	if ok && cmdSpec.CLIMode == "passthrough" {
		mode = "passthrough"
	}

	if mode == "passthrough" {
		return m.execPassthrough(ctx, target.Plugin, target.Manifest, subcommand, argv, stdin, stdout, stderr)
	}

	params := map[string]any{
		"subcommand": subcommand,
		"argv":       argv,
	}
	if stdinText != "" {
		params["stdin_text"] = stdinText
	}
	res, err := m.Invoke(ctx, target.Plugin, target.Manifest, MethodCommandExec, params)
	if err != nil {
		if strings.Contains(err.Error(), "timed out") {
			return 124, err
		}
		return 1, err
	}
	if !res.Response.OK {
		if res.Response.Error != nil {
			if stderr != nil {
				_, _ = fmt.Fprintf(stderr, "%s: %s\n", res.Response.Error.Code, res.Response.Error.Message)
			}
			return 1, fmt.Errorf("%s: %s", res.Response.Error.Code, res.Response.Error.Message)
		}
		return 1, errors.New("command.exec returned ok=false")
	}
	var out struct {
		ExitCode int    `json:"exit_code"`
		Stdout   string `json:"stdout"`
		Stderr   string `json:"stderr"`
	}
	if err := json.Unmarshal(res.Response.Result, &out); err != nil {
		return 1, fmt.Errorf("invalid command.exec result: %w", err)
	}
	if stdout != nil && out.Stdout != "" {
		_, _ = io.WriteString(stdout, out.Stdout)
	}
	if stderr != nil && out.Stderr != "" {
		_, _ = io.WriteString(stderr, out.Stderr)
	}
	return out.ExitCode, nil
}

func (m *Manager) execPassthrough(
	ctx context.Context,
	plugin DiscoveredPlugin,
	manifest *Manifest,
	subcommand string,
	argv []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) (int, error) {
	timeout := TimeoutBudget(MethodCommandExec, manifest.TimeoutOverrides)
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := append([]string{CLIFlag, subcommand}, argv...)
	cmd := exec.Command(plugin.ExecPath, fullArgs...)
	cmd.Env = m.buildPluginEnv(plugin.Name)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return 1, fmt.Errorf("start passthrough plugin %s: %w", plugin.Name, err)
	}

	doneCh := make(chan struct{})
	var timedOut bool
	var mu sync.Mutex
	go func() {
		select {
		case <-callCtx.Done():
			mu.Lock()
			timedOut = true
			mu.Unlock()
			killProcessGroup(cmd.Process.Pid, true)
		case <-doneCh:
		}
	}()

	waitErr := cmd.Wait()
	close(doneCh)

	mu.Lock()
	wasTimedOut := timedOut
	mu.Unlock()
	if wasTimedOut {
		return 124, fmt.Errorf("plugin %s passthrough command %s timed out after %v", plugin.Name, subcommand, timeout)
	}
	if waitErr == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	return 1, waitErr
}

// killProcessGroup terminates the entire process group rooted at pid.
// When graceful is true (command.exec / passthrough per §5.1), sends SIGTERM
// first and waits up to 2s before escalating to SIGKILL.
func killProcessGroup(pid int, graceful bool) {
	if pid <= 0 {
		return
	}
	if graceful {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(-pid, 0); err != nil {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// readBoundedLine reads one '\n'-delimited line up to maxBytes.
func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if len(frag) > 0 {
			if len(buf)+len(frag) > maxBytes {
				return nil, fmt.Errorf("frame exceeds max size of %d bytes", maxBytes)
			}
			buf = append(buf, frag...)
		}
		if err != nil {
			return buf, err
		}
		if !isPrefix {
			return buf, nil
		}
	}
}

func extractRequestTarget(params any) string {
	switch p := params.(type) {
	case map[string]any:
		if s, ok := p["target"].(string); ok {
			return s
		}
	case map[string]string:
		return p["target"]
	}
	return ""
}
