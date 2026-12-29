package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/transcript"
)

const (
	defaultLiveStreamInterval   = 150 * time.Millisecond
	liveStreamRemoteMinInterval = 200 * time.Millisecond
	liveStreamIdleStopStreak    = 2
	liveStreamStartupGrace      = 3500 * time.Millisecond
)

type liveStreamEntry struct {
	session   string
	text      string
	updatedAt string
	watching  bool
	gen       uint64
	cancel    context.CancelFunc
	triggered time.Time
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
	d.liveStreamMu.Lock()
	defer d.liveStreamMu.Unlock()
	if e := d.liveStreams[session]; e != nil {
		return e.text, e.updatedAt
	}
	return "", ""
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

func (d *Daemon) captureSessionScreenForLiveStream(ctx context.Context, session string, meta registry.Worker) string {
	if d.opts.LiveStreamCaptureFn != nil {
		return d.opts.LiveStreamCaptureFn(ctx, session)
	}
	if sess := d.PTYHost.GetSession(session); sess != nil {
		return sess.CaptureScreen(80)
	}
	if bridge, paneID, _, ok := d.resolveTmuxCCBridge(session); ok {
		capCtx, cancel := context.WithTimeout(ctx, 1000*time.Millisecond)
		out, err := bridge.CapturePane(capCtx, paneID, true, true, nil)
		cancel()
		if err == nil {
			return out
		}
	}
	if meta != nil && strings.TrimSpace(meta.String("host")) != "" && d.RemoteMux != nil {
		win := strings.TrimSpace(meta.String("window"))
		if win != "" {
			cfg := config.Load(d.Home)
			if mux := d.lookupHostMuxForWorker(meta, cfg); mux != nil && mux.Connected() {
				capCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
				resp, err := mux.SendHostCommand(capCtx, "tmux.capture_pane", map[string]any{
					"target": win,
					"lines":  60,
				})
				cancel()
				if err == nil && resp != nil && resp.OK && resp.Payload != nil {
					if out, ok := resp.Payload["output"].(string); ok {
						return out
					}
				}
			}
		}
	}
	return ""
}

func (d *Daemon) readAgyPersistedContext(session, engine string, meta registry.Worker) (lastUser, lastAssistant string, roundDone bool) {
	if p, ok := d.Providers.Transcript.(AgyStreamContextProvider); ok {
		return p.AgyLiveStreamContext(d.Home, session, engine, meta)
	}
	return "", "", false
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

	isRemote := meta != nil && strings.TrimSpace(meta.String("host")) != ""
	go d.runLiveStreamLoop(watchCtx, s, gen, fromUserSend, isRemote)
}

func (d *Daemon) stopLiveStream(session string, broadcastClear bool, reason string) {
	s := strings.TrimSpace(session)
	if s == "" {
		return
	}
	var cancel context.CancelFunc
	hadText := false

	d.liveStreamMu.Lock()
	if e := d.liveStreams[s]; e != nil {
		cancel = e.cancel
		e.cancel = nil
		e.watching = false
		e.gen++
		if e.text != "" {
			hadText = true
			e.text = ""
			e.updatedAt = ""
		}
	}
	d.liveStreamMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if broadcastClear && hadText && !d.isStopped() && d.Events.ClientCount() > 0 {
		d.Events.Broadcast("live_stream.updated", map[string]any{
			"session":                s,
			"live_stream_text":       "",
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
	hasActivity := e != nil && (e.watching || e.text != "")
	curText := ""
	if e != nil {
		curText = e.text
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
				cur.updatedAt = ""
			}
			d.liveStreamMu.Unlock()
		}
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

	sawActive := !fromUserSend
	idleStreak := 0
	startedAt := time.Now()

	sampleOnce := func() bool {
		if ctx.Err() != nil || d.isStopped() || d.Events.ClientCount() == 0 {
			d.clearLiveStreamIfGen(session, gen, false, "no_clients", nil)
			return false
		}
		meta, eng := d.sessionMetaAndEngine(session)
		if !isAgyLiveStreamSession(eng, meta) {
			d.clearLiveStreamIfGen(session, gen, true, "non_agy", nil)
			return false
		}

		screen := d.captureSessionScreenForLiveStream(ctx, session, meta)
		if ctx.Err() != nil {
			return false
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

		lastUser, lastAssistant, _ := d.readAgyPersistedContext(session, eng, meta)
		extracted := transcript.ExtractAgyLiveStreamTextWithOptions(screen, transcript.AgyLiveStreamOptions{
			LastUserText:      lastUser,
			LastAssistantText: lastAssistant,
		})

		d.updateLiveStreamIfGen(session, gen, extracted, tuiState)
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
	hadText := false
	d.liveStreamMu.Lock()
	if e := d.liveStreams[session]; e != nil && e.gen == gen {
		if e.text != "" {
			hadText = true
			e.text = ""
			e.updatedAt = ""
		}
	}
	d.liveStreamMu.Unlock()

	if broadcast && hadText && !d.isStopped() && d.Events.ClientCount() > 0 {
		payload := map[string]any{
			"session":                session,
			"live_stream_text":       "",
			"live_stream_updated_at": "",
			"reason":                 reason,
		}
		if tuiState != nil {
			payload["tui_state"] = tuiState
		}
		d.Events.Broadcast("live_stream.updated", payload, session)
	}
	return hadText
}

func (d *Daemon) updateLiveStreamIfGen(session string, gen uint64, nextText string, tuiState map[string]any) {
	nowStr := ""
	if nextText != "" {
		nowStr = time.Now().UTC().Format(time.RFC3339Nano)
	}
	changed := false
	d.liveStreamMu.Lock()
	if e := d.liveStreams[session]; e != nil && e.gen == gen {
		if e.text != nextText {
			e.text = nextText
			e.updatedAt = nowStr
			changed = true
		}
	}
	d.liveStreamMu.Unlock()

	if changed && !d.isStopped() && d.Events.ClientCount() > 0 {
		payload := map[string]any{
			"session":                session,
			"live_stream_text":       nextText,
			"live_stream_updated_at": nowStr,
		}
		if tuiState != nil {
			payload["tui_state"] = tuiState
		}
		d.Events.Broadcast("live_stream.updated", payload, session)
	}
}

// enrichTurnsWithLiveStream attaches live_stream_text & live_stream_updated_at to a
// GET /api/sessions/<name>/turns response and arms active-only live stream sampling
// when an agy session is actively running and at least one frontend WS client is subscribed.
func (d *Daemon) enrichTurnsWithLiveStream(session, engine string, meta registry.Worker, resp map[string]any) {
	if resp == nil {
		return
	}
	resp["live_stream_text"] = ""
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

	text, updatedAt := d.liveStreamSnapshot(session)
	if text == "" {
		return
	}

	// Ensure we never return stale live_stream_text that is already covered by the
	// persisted turns in this exact HTTP response.
	_, lastAssistant, _ := d.readAgyPersistedContext(session, engine, meta)
	if lastAssistant != "" {
		text = transcript.DeduplicateAgyLiveStreamText(text, lastAssistant)
		if text == "" {
			updatedAt = ""
		}
	}
	resp["live_stream_text"] = text
	resp["live_stream_updated_at"] = updatedAt
}
