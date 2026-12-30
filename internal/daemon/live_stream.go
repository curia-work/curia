package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/transcript"
)

const (
	defaultLiveStreamInterval = 150 * time.Millisecond
	liveStreamIdleStopStreak  = 2
	liveStreamStartupGrace    = 3500 * time.Millisecond

	liveStreamMaxPerHostCaptures = 2
	liveStreamMaxGlobalCaptures  = 4
	remoteHostKeyCacheTTL        = 30 * time.Second
)

var (
	liveStreamRemoteMinInterval   = 200 * time.Millisecond
	liveStreamRemoteBackoffBase   = 400 * time.Millisecond
	liveStreamRemoteBackoffMax    = 10 * time.Second
	liveStreamRemoteMaxFailures   = 5
	liveStreamRemoteStaleViewTTL  = 10 * time.Second
)

type liveStreamEntry struct {
	session   string
	text      string
	tools     []transcript.ToolCall
	toolsSig  string
	updatedAt string
	watching  bool
	isRemote  bool
	gen       uint64
	cancel    context.CancelFunc
	triggered time.Time
}

func cloneToolCallsSlice(in []transcript.ToolCall) []transcript.ToolCall {
	if len(in) == 0 {
		return nil
	}
	out := make([]transcript.ToolCall, len(in))
	copy(out, in)
	return out
}

func liveToolsFingerprint(tools []transcript.ToolCall) string {
	if len(tools) == 0 {
		return ""
	}
	b, err := json.Marshal(tools)
	if err != nil {
		return ""
	}
	return string(b)
}

type remoteHostKeyCacheEntry struct {
	hostKey   string
	expiresAt time.Time
}

type liveStreamBackoffState struct {
	failures  int
	nextAllow time.Time
}

type liveStreamRemoteTargetCache struct {
	hostSpec string
	hostKey  string
	mux      *remote.HostMux
	resolved bool
}

func isAgyLiveStreamSession(engine string, meta registry.Worker) bool {
	return resolveTranscriptSource(engine, meta) == "agy"
}

func isActiveLiveStreamTUIStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "thinking", "tool", "tool_running", "streaming":
		return true
	default:
		return false
	}
}

func (d *Daemon) liveStreamInterval(isRemote bool) time.Duration {
	iv := d.opts.LiveStreamInterval
	if iv <= 0 {
		iv = defaultLiveStreamInterval
	}
	if isRemote && iv < liveStreamRemoteMinInterval {
		iv = liveStreamRemoteMinInterval
	}
	return iv
}

// ActiveLiveStreamWatcherCount returns the number of currently running agy live-stream
// sampler goroutines (0 when idle or when no frontend WS clients are connected).
func (d *Daemon) ActiveLiveStreamWatcherCount() int {
	d.liveStreamMu.Lock()
	defer d.liveStreamMu.Unlock()
	n := 0
	for _, e := range d.liveStreams {
		if e != nil && e.watching {
			n++
		}
	}
	return n
}

func (d *Daemon) liveStreamSnapshot(session string) (text, updatedAt string) {
	text, _, updatedAt = d.liveStreamFullSnapshot(session)
	return text, updatedAt
}

func (d *Daemon) liveStreamFullSnapshot(session string) (text string, tools []transcript.ToolCall, updatedAt string) {
	d.liveStreamMu.Lock()
	defer d.liveStreamMu.Unlock()
	if e := d.liveStreams[session]; e != nil {
		return e.text, cloneToolCallsSlice(e.tools), e.updatedAt
	}
	return "", nil, ""
}

func (d *Daemon) isSessionViewedForLiveStream(session string) bool {
	if session == "secretary" {
		return true
	}
	d.transcriptWatchMu.Lock()
	_, ok := d.viewedSessions[session]
	d.transcriptWatchMu.Unlock()
	return ok
}

func workerHostSpec(w registry.Worker) string {
	if w == nil {
		return ""
	}
	hostSpec := strings.TrimSpace(w.String("host_alias"))
	if hostSpec == "" {
		hostSpec = strings.TrimSpace(w.String("host"))
	}
	return hostSpec
}

func buildRemoteCapturePaneParams(meta registry.Worker, lines int) map[string]any {
	win := strings.TrimSpace(meta.String("window"))
	params := map[string]any{
		"target": win,
		"lines":  lines,
	}
	if sock := strings.TrimSpace(meta.String("tmux_socket")); sock != "" {
		params["socket"] = sock
	}
	return params
}

// resolveRemoteHostKeyCached resolves a worker's canonical SSH host key with an in-memory
// TTL cache so high-frequency live-stream loops never re-read config.json or ~/.ssh/config.
func (d *Daemon) resolveRemoteHostKeyCached(w registry.Worker) (string, bool) {
	hostSpec := workerHostSpec(w)
	if hostSpec == "" {
		return "", false
	}

	now := time.Now()
	d.remoteHostKeyMu.Lock()
	if d.remoteHostKeyCache != nil {
		if entry, ok := d.remoteHostKeyCache[hostSpec]; ok && now.Before(entry.expiresAt) {
			d.remoteHostKeyMu.Unlock()
			return entry.hostKey, entry.hostKey != ""
		}
	}
	d.remoteHostKeyMu.Unlock()

	hostKey := ""
	cfg := config.Load(d.Home)
	if rt, err := resolveRemoteTargetSpec(hostSpec, cfg); err == nil {
		dialCfg := d.buildRemoteDialOptions(rt)
		if dialCfg.SSHConfig == nil {
			dialCfg.SSHConfig = remote.LoadDefaultSSHConfig()
		}
		if resolved, rerr := dialCfg.SSHConfig.Resolve(rt.dialTarget()); rerr == nil {
			hostKey = resolved.CanonicalHostKey()
		}
	}
	if hostKey == "" && d.liveStreamRemoteCmdFn != nil {
		hostKey = hostSpec
	}

	d.remoteHostKeyMu.Lock()
	if d.remoteHostKeyCache == nil {
		d.remoteHostKeyCache = map[string]remoteHostKeyCacheEntry{}
	}
	d.remoteHostKeyCache[hostSpec] = remoteHostKeyCacheEntry{
		hostKey:   hostKey,
		expiresAt: now.Add(remoteHostKeyCacheTTL),
	}
	d.remoteHostKeyMu.Unlock()

	return hostKey, hostKey != ""
}

func (d *Daemon) lookupHostMuxForWorkerCached(w registry.Worker) (*remote.HostMux, string) {
	hostKey, ok := d.resolveRemoteHostKeyCached(w)
	if !ok {
		return nil, ""
	}
	if d.RemoteMux == nil {
		return nil, hostKey
	}
	return d.RemoteMux.Get(hostKey), hostKey
}

func (d *Daemon) acquireLiveStreamRemoteSlots(ctx context.Context, hostKey string) (release func(), err error) {
	if hostKey == "" {
		hostKey = "_default"
	}
	d.liveStreamMu.Lock()
	if d.liveStreamGlobalSem == nil {
		d.liveStreamGlobalSem = make(chan struct{}, liveStreamMaxGlobalCaptures)
	}
	globalSem := d.liveStreamGlobalSem
	if d.liveStreamHostSem == nil {
		d.liveStreamHostSem = map[string]chan struct{}{}
	}
	hostSem := d.liveStreamHostSem[hostKey]
	if hostSem == nil {
		hostSem = make(chan struct{}, liveStreamMaxPerHostCaptures)
		d.liveStreamHostSem[hostKey] = hostSem
	}
	d.liveStreamMu.Unlock()

	// Always acquire global first, then per-host, to guarantee deadlock freedom.
	select {
	case globalSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	select {
	case hostSem <- struct{}{}:
	case <-ctx.Done():
		<-globalSem
		return nil, ctx.Err()
	}

	return func() {
		<-hostSem
		<-globalSem
	}, nil
}

func (d *Daemon) isRemoteHostInLiveStreamBackoff(hostKey string) bool {
	if hostKey == "" {
		return false
	}
	d.liveStreamMu.Lock()
	defer d.liveStreamMu.Unlock()
	if st := d.liveStreamHostBackoff[hostKey]; st != nil && time.Now().Before(st.nextAllow) {
		return true
	}
	return false
}

func (d *Daemon) recordRemoteLiveStreamFailure(hostKey string, sessionFailures int) time.Duration {
	now := time.Now()
	d.liveStreamMu.Lock()
	if d.liveStreamHostBackoff == nil {
		d.liveStreamHostBackoff = map[string]*liveStreamBackoffState{}
	}
	failures := sessionFailures
	var st *liveStreamBackoffState
	if hostKey != "" {
		st = d.liveStreamHostBackoff[hostKey]
		if st == nil {
			st = &liveStreamBackoffState{}
			d.liveStreamHostBackoff[hostKey] = st
		}
		st.failures++
		if st.failures > failures {
			failures = st.failures
		}
	}
	if failures < 1 {
		failures = 1
	}
	shift := failures - 1
	if shift > 10 {
		shift = 10
	}
	backoff := liveStreamRemoteBackoffBase << shift
	if backoff > liveStreamRemoteBackoffMax {
		backoff = liveStreamRemoteBackoffMax
	}
	if st != nil {
		st.nextAllow = now.Add(backoff)
	}
	d.liveStreamMu.Unlock()
	return backoff
}

func (d *Daemon) recordRemoteLiveStreamSuccess(hostKey string) {
	if hostKey == "" {
		return
	}
	d.liveStreamMu.Lock()
	delete(d.liveStreamHostBackoff, hostKey)
	d.liveStreamMu.Unlock()
}

func (d *Daemon) captureRemotePaneWithLimit(
	ctx context.Context,
	mux *remote.HostMux,
	hostKey string,
	meta registry.Worker,
	lines int,
) (string, error) {
	release, err := d.acquireLiveStreamRemoteSlots(ctx, hostKey)
	if err != nil {
		return "", err
	}
	defer release()

	params := buildRemoteCapturePaneParams(meta, lines)
	var resp *remote.MuxFrame
	if d.liveStreamRemoteCmdFn != nil {
		resp, err = d.liveStreamRemoteCmdFn(ctx, mux, hostKey, "tmux.capture_pane", params)
	} else {
		if mux == nil || !mux.Connected() {
			return "", errors.New("remote host mux disconnected")
		}
		resp, err = mux.SendHostCommand(ctx, "tmux.capture_pane", params)
	}
	if err != nil {
		return "", err
	}
	if resp == nil || !resp.OK {
		errMsg := "empty response"
		if resp != nil && strings.TrimSpace(resp.Error) != "" {
			errMsg = strings.TrimSpace(resp.Error)
		}
		return "", fmt.Errorf("remote tmux.capture_pane failed: %s", errMsg)
	}
	if resp.Payload == nil {
		return "", nil
	}
	out, _ := resp.Payload["output"].(string)
	return out, nil
}

func (d *Daemon) captureSessionScreenForLiveStream(
	ctx context.Context,
	session string,
	meta registry.Worker,
	remoteCache *liveStreamRemoteTargetCache,
) (string, error) {
	if d.opts.LiveStreamCaptureFn != nil {
		return d.opts.LiveStreamCaptureFn(ctx, session), nil
	}
	if sess := d.PTYHost.GetSession(session); sess != nil {
		return sess.CaptureScreen(80), nil
	}
	if bridge, paneID, _, ok := d.resolveTmuxCCBridge(session); ok {
		capCtx, cancel := context.WithTimeout(ctx, 1000*time.Millisecond)
		out, err := bridge.CapturePane(capCtx, paneID, true, true, nil)
		cancel()
		if err == nil {
			return out, nil
		}
	}
	if meta != nil && strings.TrimSpace(meta.String("host")) != "" && (d.RemoteMux != nil || d.liveStreamRemoteCmdFn != nil) {
		win := strings.TrimSpace(meta.String("window"))
		if win == "" {
			return "", nil
		}
		hostSpec := workerHostSpec(meta)
		var mux *remote.HostMux
		hostKey := ""
		if remoteCache != nil && remoteCache.resolved && remoteCache.hostSpec == hostSpec {
			hostKey = remoteCache.hostKey
			mux = remoteCache.mux
			if (mux == nil || !mux.Connected()) && d.RemoteMux != nil && hostKey != "" {
				mux = d.RemoteMux.Get(hostKey)
				remoteCache.mux = mux
			}
		} else {
			mux, hostKey = d.lookupHostMuxForWorkerCached(meta)
			if remoteCache != nil {
				remoteCache.hostSpec = hostSpec
				remoteCache.hostKey = hostKey
				remoteCache.mux = mux
				remoteCache.resolved = true
			}
		}
		if hostKey == "" {
			return "", errors.New("remote host key unresolved")
		}
		if d.liveStreamRemoteCmdFn == nil && (mux == nil || !mux.Connected()) {
			return "", errors.New("remote host mux disconnected")
		}
		capCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
		out, err := d.captureRemotePaneWithLimit(capCtx, mux, hostKey, meta, 60)
		cancel()
		return out, err
	}
	return "", nil
}

func (d *Daemon) readAgyPersistedContext(session, engine string, meta registry.Worker) (lastUser, lastAssistant string, roundDone bool) {
	if p, ok := d.Providers.Transcript.(AgyStreamContextProvider); ok {
		return p.AgyLiveStreamContext(d.Home, session, engine, meta)
	}
	return "", "", false
}

func (d *Daemon) readAgyPersistedOpenRoundTools(session, engine string, meta registry.Worker) []transcript.ToolCall {
	if p, ok := d.Providers.Transcript.(AgyStreamToolsProvider); ok {
		return p.AgyLiveStreamOpenRoundTools(d.Home, session, engine, meta)
	}
	return nil
}

// convergeRemoteLiveStreamsOnView stops remote live-stream samplers for sessions the user
// has navigated away from, preventing background SSH/HostMux polling of unviewed remote workers.
func (d *Daemon) convergeRemoteLiveStreamsOnView(activeSession string) {
	active := strings.TrimSpace(activeSession)
	if active == "" {
		return
	}
	singleClient := d.Events.ClientCount() <= 1
	now := time.Now()

	var toStop []string
	d.liveStreamMu.Lock()
	for s, e := range d.liveStreams {
		if e == nil || !e.watching || !e.isRemote || s == active {
			continue
		}
		if singleClient {
			toStop = append(toStop, s)
			continue
		}
		d.transcriptWatchMu.Lock()
		viewedAt, ok := d.viewedSessions[s]
		d.transcriptWatchMu.Unlock()
		if !ok || now.Sub(viewedAt) >= liveStreamRemoteStaleViewTTL {
			toStop = append(toStop, s)
		}
	}
	d.liveStreamMu.Unlock()

	for _, s := range toStop {
		d.stopLiveStream(s, false, "session.switched")
	}
}

func (d *Daemon) isRemoteLiveStreamStale(session string) bool {
	if session == "secretary" {
		return false
	}
	d.transcriptWatchMu.Lock()
	viewedAt, ok := d.viewedSessions[session]
	latestOther := time.Time{}
	for name, at := range d.viewedSessions {
		if name != session && at.After(latestOther) {
			latestOther = at
		}
	}
	d.transcriptWatchMu.Unlock()
	if !ok {
		return true
	}
	// If another session was viewed more recently and this remote session hasn't been
	// polled/sent within the stale view TTL, converge and stop sampling.
	return latestOther.After(viewedAt) && time.Since(viewedAt) >= liveStreamRemoteStaleViewTTL
}

// maybeStartLiveStream arms an active-only, throttled live-stream sampler goroutine for an
// agy session when at least one frontend WS client is subscribed. Idle, non-agy, or
// unsubscribed sessions incur zero goroutines and zero sampling CPU.
func (d *Daemon) maybeStartLiveStream(session string, fromUserSend bool) {
	s := strings.TrimSpace(session)
	if s == "" || d.isStopped() || d.Events.ClientCount() == 0 {
		return
	}
	meta, eng := d.sessionMetaAndEngine(s)
	if !isAgyLiveStreamSession(eng, meta) {
		return
	}
	if fromUserSend {
		d.recordViewedSession(s)
	} else if !d.isSessionViewedForLiveStream(s) {
		return
	}

	isRemote := meta != nil && strings.TrimSpace(meta.String("host")) != ""

	d.liveStreamMu.Lock()
	if d.liveStreamsClosed || d.isStopped() {
		d.liveStreamMu.Unlock()
		return
	}
	if d.liveStreams == nil {
		d.liveStreams = map[string]*liveStreamEntry{}
	}
	e := d.liveStreams[s]
	if e == nil {
		e = &liveStreamEntry{session: s}
		d.liveStreams[s] = e
	}
	now := time.Now()
	e.triggered = now
	e.isRemote = isRemote
	if e.watching {
		d.liveStreamMu.Unlock()
		return
	}
	parentCtx := d.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	watchCtx, cancel := context.WithCancel(parentCtx)
	e.gen++
	gen := e.gen
	e.watching = true
	e.cancel = cancel
	d.wg.Add(1)
	d.liveStreamMu.Unlock()

	go d.runLiveStreamLoop(watchCtx, s, gen, fromUserSend, isRemote)
}

func (d *Daemon) stopLiveStream(session string, broadcastClear bool, reason string) {
	s := strings.TrimSpace(session)
	if s == "" {
		return
	}
	var cancel context.CancelFunc
	hadPreview := false

	d.liveStreamMu.Lock()
	if e := d.liveStreams[s]; e != nil {
		cancel = e.cancel
		e.cancel = nil
		e.watching = false
		e.gen++
		if e.text != "" || len(e.tools) > 0 {
			hadPreview = true
			e.text = ""
			e.tools = nil
			e.toolsSig = ""
			e.updatedAt = ""
		}
	}
	d.liveStreamMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if broadcastClear && hadPreview && !d.isStopped() && d.Events.ClientCount() > 0 {
		d.Events.Broadcast("live_stream.updated", map[string]any{
			"session":                s,
			"live_stream_text":       "",
			"live_stream_tools":      []transcript.ToolCall{},
			"live_stream_updated_at": "",
			"reason":                 reason,
		}, s)
	}
}

func (d *Daemon) stopAllLiveStreams() {
	d.liveStreamMu.Lock()
	d.liveStreamsClosed = true
	cancels := make([]context.CancelFunc, 0, len(d.liveStreams))
	for _, e := range d.liveStreams {
		if e == nil {
			continue
		}
		if e.cancel != nil {
			cancels = append(cancels, e.cancel)
			e.cancel = nil
		}
		e.watching = false
		e.gen++
		e.text = ""
		e.tools = nil
		e.toolsSig = ""
		e.updatedAt = ""
	}
	d.liveStreamMu.Unlock()

	for _, c := range cancels {
		c()
	}
}

func (d *Daemon) stopAllLiveStreamsOnNoClients() {
	d.liveStreamMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(d.liveStreams))
	for _, e := range d.liveStreams {
		if e == nil {
			continue
		}
		if e.cancel != nil {
			cancels = append(cancels, e.cancel)
			e.cancel = nil
		}
		e.watching = false
		e.gen++
		e.text = ""
		e.tools = nil
		e.toolsSig = ""
		e.updatedAt = ""
	}
	d.liveStreamMu.Unlock()

	for _, c := range cancels {
		c()
	}
}

// onSessionTranscriptUpdated is called right before `turns.updated` is broadcast.
// When the current round's PLANNER_RESPONSE has landed in transcript.jsonl (or the
// persisted assistant turn already covers the live preview), it clears the cached
// live_stream_text and stops the sampler silently so the client's subsequent
// GET /turns atomically swaps preview -> persisted turn with zero blink or duplication.
func (d *Daemon) onSessionTranscriptUpdated(session string) {
	s := strings.TrimSpace(session)
	if s == "" {
		return
	}
	d.liveStreamMu.Lock()
	e := d.liveStreams[s]
	hasActivity := e != nil && (e.watching || e.text != "" || len(e.tools) > 0)
	curText := ""
	var curTools []transcript.ToolCall
	if e != nil {
		curText = e.text
		curTools = cloneToolCallsSlice(e.tools)
	}
	d.liveStreamMu.Unlock()
	if !hasActivity {
		return
	}

	meta, eng := d.sessionMetaAndEngine(s)
	if !isAgyLiveStreamSession(eng, meta) {
		return
	}
	_, lastAssistant, roundDone := d.readAgyPersistedContext(s, eng, meta)
	if roundDone {
		d.stopLiveStream(s, false, "transcript.persisted")
		return
	}
	if curText != "" && lastAssistant != "" {
		if remaining := transcript.DeduplicateAgyLiveStreamText(curText, lastAssistant); remaining == "" {
			d.liveStreamMu.Lock()
			if cur := d.liveStreams[s]; cur != nil && cur.text == curText {
				cur.text = ""
				if len(cur.tools) == 0 {
					cur.updatedAt = ""
				}
			}
			d.liveStreamMu.Unlock()
		}
	}
	if len(curTools) > 0 {
		persistedTools := d.readAgyPersistedOpenRoundTools(s, eng, meta)
		remainingTools := transcript.DeduplicateAgyLiveStreamTools(curTools, persistedTools)
		nextSig := liveToolsFingerprint(remainingTools)
		d.liveStreamMu.Lock()
		if cur := d.liveStreams[s]; cur != nil && cur.toolsSig == liveToolsFingerprint(curTools) {
			cur.tools = remainingTools
			cur.toolsSig = nextSig
			if cur.text == "" && len(cur.tools) == 0 {
				cur.updatedAt = ""
			}
		}
		d.liveStreamMu.Unlock()
	}
}

func (d *Daemon) runLiveStreamLoop(ctx context.Context, session string, gen uint64, fromUserSend, isRemote bool) {
	defer d.wg.Done()
	defer func() {
		d.liveStreamMu.Lock()
		if e := d.liveStreams[session]; e != nil && e.gen == gen {
			e.watching = false
			e.cancel = nil
		}
		d.liveStreamMu.Unlock()
	}()

	interval := d.liveStreamInterval(isRemote)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Pre-resolve remote HostMux / SSH config outside the sampling loop so we never
	// re-read config.json or ~/.ssh/config every 200ms.
	var remoteCache liveStreamRemoteTargetCache
	if isRemote {
		if initMeta, _ := d.sessionMetaAndEngine(session); initMeta != nil {
			hostSpec := workerHostSpec(initMeta)
			if hostSpec != "" {
				mux, hostKey := d.lookupHostMuxForWorkerCached(initMeta)
				remoteCache = liveStreamRemoteTargetCache{
					hostSpec: hostSpec,
					hostKey:  hostKey,
					mux:      mux,
					resolved: true,
				}
			}
		}
	}

	sawActive := !fromUserSend
	idleStreak := 0
	remoteFailures := 0
	nextRemoteAttempt := time.Time{}
	startedAt := time.Now()

	sampleOnce := func() bool {
		if ctx.Err() != nil || d.isStopped() || d.Events.ClientCount() == 0 {
			d.clearLiveStreamIfGen(session, gen, false, "no_clients", nil)
			return false
		}
		if isRemote && d.isRemoteLiveStreamStale(session) {
			d.clearLiveStreamIfGen(session, gen, false, "session.stale", nil)
			return false
		}
		meta, eng := d.sessionMetaAndEngine(session)
		if !isAgyLiveStreamSession(eng, meta) {
			d.clearLiveStreamIfGen(session, gen, true, "non_agy", nil)
			return false
		}

		if isRemote {
			now := time.Now()
			if now.Before(nextRemoteAttempt) || d.isRemoteHostInLiveStreamBackoff(remoteCache.hostKey) {
				return true
			}
		}

		screen, capErr := d.captureSessionScreenForLiveStream(ctx, session, meta, &remoteCache)
		if ctx.Err() != nil {
			return false
		}
		if capErr != nil {
			if isRemote {
				remoteFailures++
				backoff := d.recordRemoteLiveStreamFailure(remoteCache.hostKey, remoteFailures)
				nextRemoteAttempt = time.Now().Add(backoff)
				if remoteFailures >= liveStreamRemoteMaxFailures {
					d.clearLiveStreamIfGen(session, gen, true, "remote.capture_failed", nil)
					return false
				}
			}
			return true
		}
		if isRemote {
			if remoteFailures > 0 {
				remoteFailures = 0
				nextRemoteAttempt = time.Time{}
			}
			d.recordRemoteLiveStreamSuccess(remoteCache.hostKey)
		}

		tuiState := d.Providers.TUI.ProjectScreen(eng, screen)
		status, _ := tuiState["status"].(string)
		hasDialog := tuiState["prompt_dialog"] != nil

		if hasDialog || status == "waiting_permission" || status == "interrupted" {
			d.clearLiveStreamIfGen(session, gen, true, "tui."+status, tuiState)
			return false
		}

		if status == "api_retry" {
			d.clearLiveStreamIfGen(session, gen, true, "tui.api_retry", tuiState)
			return true
		}

		if !isActiveLiveStreamTUIStatus(status) {
			// Check whether transcript.jsonl already persisted the final reply.
			_, _, roundDone := d.readAgyPersistedContext(session, eng, meta)
			if roundDone && sawActive {
				hadPrev := d.clearLiveStreamIfGen(session, gen, false, "transcript.persisted", tuiState)
				if hadPrev {
					d.broadcastTurnsUpdated(map[string]string{session: ""}, "live_stream.settled")
				}
				return false
			}
			if !sawActive {
				d.liveStreamMu.Lock()
				trig := startedAt
				if e := d.liveStreams[session]; e != nil && !e.triggered.IsZero() {
					trig = e.triggered
				}
				d.liveStreamMu.Unlock()
				if time.Since(trig) >= liveStreamStartupGrace {
					d.clearLiveStreamIfGen(session, gen, true, "startup_idle", tuiState)
					return false
				}
				return true
			}
			idleStreak++
			if idleStreak >= liveStreamIdleStopStreak {
				d.clearLiveStreamIfGen(session, gen, true, "tui.idle", tuiState)
				return false
			}
			return true
		}

		sawActive = true
		idleStreak = 0

		lastUser, lastAssistant, roundDone := d.readAgyPersistedContext(session, eng, meta)
		streamOpts := transcript.AgyLiveStreamOptions{
			LastUserText:      lastUser,
			LastAssistantText: lastAssistant,
			RoundDone:         roundDone,
		}
		newerTurn := false
		if roundDone && transcript.HasNewerAgyUserTurn(screen, lastUser) {
			// A new user prompt has appeared after the previous completed round's
			// lastUserText, meaning the new round's USER_INPUT has not landed in
			// transcript.jsonl yet. Do not suppress via RoundDone or anchor/dedup
			// against the previous round.
			streamOpts = transcript.AgyLiveStreamOptions{}
			newerTurn = true
		}
		extracted := transcript.ExtractAgyLiveStreamTextWithOptions(screen, streamOpts)
		extractedTools := transcript.ExtractAgyLiveStreamToolsWithOptions(screen, streamOpts)
		if !newerTurn && !streamOpts.RoundDone && len(extractedTools) > 0 {
			persistedTools := d.readAgyPersistedOpenRoundTools(session, eng, meta)
			extractedTools = transcript.DeduplicateAgyLiveStreamTools(extractedTools, persistedTools)
		}

		d.updateLiveStreamIfGen(session, gen, extracted, extractedTools, tuiState)
		return true
	}

	// Run an immediate sample when armed from an already-active turns request.
	if !fromUserSend {
		if !sampleOnce() {
			return
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !sampleOnce() {
				return
			}
		}
	}
}

func (d *Daemon) clearLiveStreamIfGen(session string, gen uint64, broadcast bool, reason string, tuiState map[string]any) bool {
	hadPreview := false
	d.liveStreamMu.Lock()
	if e := d.liveStreams[session]; e != nil && e.gen == gen {
		if e.text != "" || len(e.tools) > 0 {
			hadPreview = true
			e.text = ""
			e.tools = nil
			e.toolsSig = ""
			e.updatedAt = ""
		}
	}
	d.liveStreamMu.Unlock()

	if broadcast && hadPreview && !d.isStopped() && d.Events.ClientCount() > 0 {
		payload := map[string]any{
			"session":                session,
			"live_stream_text":       "",
			"live_stream_tools":      []transcript.ToolCall{},
			"live_stream_updated_at": "",
			"reason":                 reason,
		}
		if tuiState != nil {
			payload["tui_state"] = tuiState
		}
		d.Events.Broadcast("live_stream.updated", payload, session)
	}
	return hadPreview
}

func (d *Daemon) updateLiveStreamIfGen(session string, gen uint64, nextText string, nextTools []transcript.ToolCall, tuiState map[string]any) {
	nowStr := ""
	if nextText != "" || len(nextTools) > 0 {
		nowStr = time.Now().UTC().Format(time.RFC3339Nano)
	}
	nextSig := liveToolsFingerprint(nextTools)
	changed := false
	d.liveStreamMu.Lock()
	if e := d.liveStreams[session]; e != nil && e.gen == gen {
		if e.text != nextText || e.toolsSig != nextSig {
			e.text = nextText
			e.tools = cloneToolCallsSlice(nextTools)
			e.toolsSig = nextSig
			e.updatedAt = nowStr
			changed = true
		}
	}
	d.liveStreamMu.Unlock()

	if changed && !d.isStopped() && d.Events.ClientCount() > 0 {
		outTools := cloneToolCallsSlice(nextTools)
		if outTools == nil {
			outTools = []transcript.ToolCall{}
		}
		payload := map[string]any{
			"session":                session,
			"live_stream_text":       nextText,
			"live_stream_tools":      outTools,
			"live_stream_updated_at": nowStr,
		}
		if tuiState != nil {
			payload["tui_state"] = tuiState
		}
		d.Events.Broadcast("live_stream.updated", payload, session)
	}
}

// enrichTurnsWithLiveStream attaches live_stream_text, live_stream_tools &
// live_stream_updated_at to a GET /api/sessions/<name>/turns response and arms
// active-only live stream sampling when an agy session is actively running and
// at least one frontend WS client is subscribed.
func (d *Daemon) enrichTurnsWithLiveStream(session, engine string, meta registry.Worker, resp map[string]any) {
	if resp == nil {
		return
	}
	d.convergeRemoteLiveStreamsOnView(session)
	resp["live_stream_text"] = ""
	resp["live_stream_tools"] = []transcript.ToolCall{}
	resp["live_stream_updated_at"] = ""
	if !isAgyLiveStreamSession(engine, meta) {
		return
	}

	tuiMap, _ := resp["tui_state"].(map[string]any)
	status, _ := tuiMap["status"].(string)
	hasDialog := tuiMap != nil && tuiMap["prompt_dialog"] != nil

	if hasDialog || !isActiveLiveStreamTUIStatus(status) {
		d.stopLiveStream(session, false, "turns.inactive")
		return
	}

	if d.Events.ClientCount() > 0 {
		d.maybeStartLiveStream(session, false)
	}

	text, tools, updatedAt := d.liveStreamFullSnapshot(session)
	if text == "" && len(tools) == 0 {
		return
	}

	// Ensure we never return stale live preview that is already covered by the
	// persisted turns in this exact HTTP response (skipping when roundDone==true so
	// an unpersisted newer round isn't deduped against the previous completed round).
	_, lastAssistant, roundDone := d.readAgyPersistedContext(session, engine, meta)
	if !roundDone && lastAssistant != "" && text != "" {
		text = transcript.DeduplicateAgyLiveStreamText(text, lastAssistant)
	}
	if !roundDone && len(tools) > 0 {
		persistedTools := d.readAgyPersistedOpenRoundTools(session, engine, meta)
		tools = transcript.DeduplicateAgyLiveStreamTools(tools, persistedTools)
	}
	if text == "" && len(tools) == 0 {
		updatedAt = ""
	}
	if tools == nil {
		tools = []transcript.ToolCall{}
	}
	resp["live_stream_text"] = text
	resp["live_stream_tools"] = tools
	resp["live_stream_updated_at"] = updatedAt
}
