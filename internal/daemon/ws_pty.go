package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/ptyhost"
	"github.com/curia-work/curia/internal/tmuxcc"
)

var (
	paneIDRe     = regexp.MustCompile(`^%\d+$`)
	workerNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
)

const paneCursorFormat = "#{cursor_flag}|#{cursor_x}|#{cursor_y}|#{alternate_on}|#{pane_width}|#{pane_height}"

func validateSessionName(name string) error {
	s := strings.TrimSpace(name)
	if s == "secretary" || workerNameRe.MatchString(s) {
		return nil
	}
	return &BadRequestError{Msg: fmt.Sprintf("invalid session name: %q", name)}
}

func parsePaneCursorState(raw string) map[string]any {
	parts := strings.Split(strings.TrimSpace(raw), "|")
	if len(parts) < 6 {
		return nil
	}
	atoi := func(s string, def int) int {
		v, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return def
		}
		return v
	}
	cf := atoi(parts[0], 1)
	return map[string]any{
		"visible":      cf != 0,
		"cursor_flag":  cf,
		"x":            atoi(parts[1], 0),
		"y":            atoi(parts[2], 0),
		"alternate_on": atoi(parts[3], 0) != 0,
		"pane_width":   atoi(parts[4], 120),
		"pane_height":  atoi(parts[5], 36),
	}
}

func composeTmuxPTYSnapshot(snap string, cursor map[string]any) string {
	out := snap
	if cursor != nil {
		if alt, ok := cursor["alternate_on"].(bool); ok && alt && !strings.Contains(out, "\x1b[?1049h") {
			out = "\x1b[?1049h" + out
		}
		if x, okX := cursor["x"].(int); okX {
			if y, okY := cursor["y"].(int); okY {
				out += fmt.Sprintf("\x1b[%d;%dH", y+1, x+1)
			}
		}
		if vis, ok := cursor["visible"].(bool); ok && !vis && !strings.HasSuffix(out, "\x1b[?25l") {
			out += "\x1b[?25l"
		}
	}
	return out
}

// ---------- /ws/events Handler ----------

func (d *Daemon) handleWSEvents(w http.ResponseWriter, r *http.Request) {
	ws, err := UpgradeWebSocket(w, r)
	if err != nil {
		return
	}
	d.trackWS(ws)
	defer d.untrackWS(ws)
	defer ws.Close(1000, "")

	var sinceID *int64
	if raw := strings.TrimSpace(r.URL.Query().Get("since_id")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			sinceID = &v
		}
	}

	sub, curSeq, replay, unsub := d.Events.Subscribe(ws, sinceID)
	defer func() {
		unsub()
		if d.Events.ClientCount() == 0 {
			d.stopAllLiveStreamsOnNoClients()
		}
	}()

	// Send hello frame first.
	helloPayload := map[string]any{
		"daemon":  d.URL(),
		"version": DaemonAPIVersion,
	}
	if d.InstanceID != "" {
		helloPayload["daemon_instance_id"] = d.InstanceID
	}
	if sub.reset {
		helloPayload["reset"] = true
	}
	hello := WSEventEnvelope{
		ID:      curSeq,
		Seq:     curSeq,
		Type:    "hello",
		Payload: helloPayload,
		At:      time.Now().UTC().Format(time.RFC3339),
	}
	if err := ws.WriteJSON(hello); err != nil {
		return
	}

	// Send buffered replay events in strictly ascending seq order.
	lastSent := sub.lastSeq
	for _, ev := range replay {
		if ev.Seq <= lastSent {
			continue
		}
		if err := ws.WriteJSON(ev); err != nil {
			return
		}
		lastSent = ev.Seq
	}

	// Dedicated writer goroutine drains sub.sendCh while preserving strict seq > lastSent monotonicity.
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for ev := range sub.sendCh {
			if ev.Seq <= lastSent {
				continue
			}
			if err := ws.WriteJSON(ev); err != nil {
				ws.Abort()
				return
			}
			lastSent = ev.Seq
		}
	}()

	// Reader loop handles text "ping" -> {"type":"pong","at":...} and WS close/Ping(auto-Pong).
	for !ws.Closed() && !d.isStopped() {
		op, payload, rerr := ws.ReadMessage(500 * time.Millisecond)
		if rerr != nil {
			break
		}
		if op == 0 {
			continue
		}
		if op == OpText && strings.TrimSpace(string(payload)) == "ping" {
			if err := ws.WriteJSON(map[string]any{
				"type": "pong",
				"at":   time.Now().UTC().Format(time.RFC3339),
			}); err != nil {
				break
			}
		}
	}
	unsub()
	<-writerDone
}

// ---------- /ws/pty/<ref> Handler ----------

func (d *Daemon) handleWSPTY(w http.ResponseWriter, r *http.Request, sessionRef string) {
	// Priority 1: In-process PTY worker host (POST /api/workers).
	if sess := d.PTYHost.GetSession(sessionRef); sess != nil {
		ws, err := UpgradeWebSocket(w, r)
		if err != nil {
			return
		}
		d.trackWS(ws)
		defer d.untrackWS(ws)
		defer ws.Close(1000, "")
		d.serveWSLocalPTY(ws, r, sess)
		return
	}

	// Validate ref before probing tmux.
	if strings.HasPrefix(sessionRef, "%") {
		if !paneIDRe.MatchString(sessionRef) {
			writeJSONError(w, r, http.StatusBadRequest, fmt.Sprintf("invalid tmux pane id: %q", sessionRef))
			return
		}
	} else {
		if err := validateSessionName(sessionRef); err != nil {
			writeJSONError(w, r, http.StatusBadRequest, err.Error())
			return
		}
	}

	// Priority 2: Direct tmux -CC bridge (attached or configured), zero polling forks!
	bridge, paneID, windowID, ok := d.resolveTmuxCCBridge(sessionRef)
	if !ok {
		writeJSONError(w, r, http.StatusNotFound, fmt.Sprintf("unknown PTY session: %s", sessionRef))
		return
	}

	ws, err := UpgradeWebSocket(w, r)
	if err != nil {
		return
	}
	d.trackWS(ws)
	defer d.untrackWS(ws)
	defer ws.Close(1000, "")

	d.serveWSTmuxCC(ws, r, bridge, sessionRef, paneID, windowID)
}

func (d *Daemon) serveWSLocalPTY(ws *WSConn, r *http.Request, sess *ptyhost.Session) {
	cols := queryInt(r, "cols", 0)
	rows := queryInt(r, "rows", 0)
	if cols > 0 && rows > 0 {
		_ = sess.Resize(cols, rows)
	}

	pump := ptyhost.NewUTF8Pump(func(chunk string) error {
		return ws.WriteJSON(map[string]any{
			"type": "output",
			"data": chunk,
		})
	})
	defer pump.Close()

	snapBytes, detach := sess.SnapshotAndAttach(func(_ string, chunk []byte) {
		pump.Push(chunk)
	})
	defer detach()

	cur := sess.CursorState()
	snapText := string(snapBytes)
	if !cur.Visible && !strings.HasSuffix(snapText, "\x1b[?25l") {
		snapText += "\x1b[?25l"
	}
	if err := ws.WriteJSON(map[string]any{
		"type":    "snapshot",
		"session": sess.ToMap(),
		"cursor":  cur,
		"data":    snapText,
	}); err != nil {
		return
	}
	pump.StartLive()

	for !ws.Closed() && !d.isStopped() {
		op, payload, err := ws.ReadMessage(500 * time.Millisecond)
		if err != nil {
			break
		}
		if op == 0 || op != OpText {
			continue
		}
		var cmd map[string]any
		if json.Unmarshal(payload, &cmd) != nil || cmd == nil {
			continue
		}
		switch strVal(cmd, "type") {
		case "input":
			if sess.IsAlive() {
				_ = sess.WriteString(strVal(cmd, "data"))
			}
		case "key":
			if sess.IsAlive() {
				if k := strVal(cmd, "key"); k != "" {
					_ = sess.SendKey(k)
				}
			}
		case "resize":
			c := intVal(cmd, "cols", ptyhost.DefaultCols)
			rr := intVal(cmd, "rows", ptyhost.DefaultRows)
			_ = sess.Resize(c, rr)
		}
	}
}

type tmuxPTYWinState struct {
	mu              sync.Mutex
	refs            int
	resizedByDrawer bool
}

func (d *Daemon) getTmuxPTYWinState(windowID string) *tmuxPTYWinState {
	key := strings.TrimSpace(windowID)
	d.tmuxPTYWinMu.Lock()
	defer d.tmuxPTYWinMu.Unlock()
	if d.tmuxPTYWins == nil {
		d.tmuxPTYWins = map[string]*tmuxPTYWinState{}
	}
	st := d.tmuxPTYWins[key]
	if st == nil {
		st = &tmuxPTYWinState{}
		d.tmuxPTYWins[key] = st
	}
	return st
}

func (d *Daemon) resolveTmuxWindowID(bridge *tmuxcc.Client, paneID, windowID string) string {
	wid := strings.TrimSpace(windowID)
	if strings.HasPrefix(wid, "@") {
		return wid
	}
	pid := strings.TrimSpace(paneID)
	if !strings.HasPrefix(pid, "%") {
		return wid
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	out, err := bridge.SendCommand(ctx, fmt.Sprintf("display-message -p -t %s %s", tmuxcc.TmuxQuote(pid), tmuxcc.TmuxQuote("#{window_id}")))
	cancel()
	if err == nil {
		if resolved := strings.TrimSpace(out); strings.HasPrefix(resolved, "@") {
			return resolved
		}
	}
	return wid
}

func parsePaneDimensions(raw string) (int, int, bool) {
	parts := strings.Split(strings.TrimSpace(raw), "|")
	if len(parts) < 2 {
		return 0, 0, false
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

// applyTmuxCCWindowSize keeps the control client's ignore-size flag permanently enabled
// and only sends single-window `refresh-client -C @wid:colsxrows` when no interactive
// client is attached to windowID, serialized per window to avoid TOCTOU races.
// Returns true when the drawer owns the window size, or false when an external interactive
// client owns the size (or resize could not be applied).
func (d *Daemon) applyTmuxCCWindowSize(ctx context.Context, bridge *tmuxcc.Client, winState *tmuxPTYWinState, windowID string, cols, rows int) bool {
	if cols <= 0 || rows <= 0 || !strings.HasPrefix(windowID, "@") || winState == nil {
		return false
	}
	winState.mu.Lock()
	defer winState.mu.Unlock()

	hasInteractive, err := bridge.HasInteractiveClient(ctx, windowID)
	if err != nil {
		return false
	}
	if hasInteractive {
		if winState.resizedByDrawer {
			_ = bridge.ReleaseWindowSize(ctx, windowID)
			winState.resizedByDrawer = false
		}
		return false
	}
	if err := bridge.SetWindowSize(ctx, windowID, cols, rows); err == nil {
		winState.resizedByDrawer = true
	}
	return winState.resizedByDrawer
}

func (d *Daemon) serveWSTmuxCC(ws *WSConn, r *http.Request, bridge *tmuxcc.Client, sessionRef, paneID, windowID string) {
	windowID = d.resolveTmuxWindowID(bridge, paneID, windowID)

	pump := ptyhost.NewUTF8Pump(func(chunk string) error {
		return ws.WriteJSON(map[string]any{
			"type": "output",
			"data": chunk,
		})
	})
	defer pump.Close()

	// Watch bridge disconnect without leaking callbacks on long-lived tmuxcc.Client,
	// ensuring tmux-cc reader NEVER stalls on slow client.
	wsDone := make(chan struct{})
	defer close(wsDone)
	go func() {
		select {
		case <-bridge.Done():
			ws.Abort()
			pump.SignalClose()
		case <-wsDone:
		}
	}()

	subCtx, subCancel := context.WithTimeout(context.Background(), 3*time.Second)
	unsubPane, err := bridge.SubscribePaneOutput(subCtx, paneID, func(_ string, data []byte) {
		pump.Push(data)
	})
	subCancel()
	if err != nil {
		return
	}
	defer unsubPane()

	var winState *tmuxPTYWinState
	if strings.HasPrefix(windowID, "@") {
		winState = d.getTmuxPTYWinState(windowID)
		winState.mu.Lock()
		winState.refs++
		winState.mu.Unlock()

		defer func(st *tmuxPTYWinState, wid string) {
			st.mu.Lock()
			st.refs--
			if st.refs < 0 {
				st.refs = 0
			}
			if st.refs == 0 && st.resizedByDrawer {
				if bridge.Connected() {
					relCtx, relCancel := context.WithTimeout(context.Background(), 2*time.Second)
					_ = bridge.ReleaseWindowSize(relCtx, wid)
					relCancel()
				}
				st.resizedByDrawer = false
			}
			isEmpty := st.refs == 0 && !st.resizedByDrawer
			st.mu.Unlock()

			if isEmpty {
				d.tmuxPTYWinMu.Lock()
				if cur, ok := d.tmuxPTYWins[wid]; ok && cur == st {
					cur.mu.Lock()
					if cur.refs == 0 && !cur.resizedByDrawer {
						delete(d.tmuxPTYWins, wid)
					}
					cur.mu.Unlock()
				}
				d.tmuxPTYWinMu.Unlock()
			}
		}(winState, windowID)
	}

	cols := queryInt(r, "cols", 0)
	rows := queryInt(r, "rows", 0)
	resizedByDrawer := false
	if cols > 0 && rows > 0 && winState != nil {
		rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Second)
		resizedByDrawer = d.applyTmuxCCWindowSize(rCtx, bridge, winState, windowID, cols, rows)
		rCancel()
	} else if winState != nil {
		winState.mu.Lock()
		resizedByDrawer = winState.resizedByDrawer
		winState.mu.Unlock()
	}

	// Clear pre-snapshot resize artifacts and capture initial pane snapshot.
	pump.ClearPending()
	capCtx, capCancel := context.WithTimeout(context.Background(), 2*time.Second)
	snap, _ := bridge.CapturePane(capCtx, paneID, false, true, nil)
	rawCur, _ := bridge.SendCommand(capCtx, fmt.Sprintf("display-message -p -t %s %s", tmuxcc.TmuxQuote(paneID), tmuxcc.TmuxQuote(paneCursorFormat)))
	capCancel()
	curState := parsePaneCursorState(rawCur)

	sessPayload := map[string]any{
		"name":              sessionRef,
		"pane_id":           paneID,
		"window_id":         windowID,
		"resized_by_drawer": resizedByDrawer,
	}
	if curState != nil {
		if pw := intVal(curState, "pane_width", 0); pw > 0 {
			sessPayload["pane_cols"] = pw
		}
		if ph := intVal(curState, "pane_height", 0); ph > 0 {
			sessPayload["pane_rows"] = ph
		}
	}

	snapPayload := map[string]any{
		"type":    "snapshot",
		"session": sessPayload,
		"data":    composeTmuxPTYSnapshot(snap, curState),
	}
	if curState != nil {
		snapPayload["cursor"] = curState
	}
	if err := ws.WriteJSON(snapPayload); err != nil {
		return
	}
	lastResizedByDrawer := resizedByDrawer
	pump.StartLive()

	for !ws.Closed() && !d.isStopped() && bridge.Connected() {
		op, payload, err := ws.ReadMessage(500 * time.Millisecond)
		if err != nil {
			break
		}
		if op == 0 {
			continue
		}
		if op == OpBinary {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = bridge.SendRawBytes(ctx, paneID, payload)
			cancel()
			continue
		}
		rawStr := string(payload)
		var cmd map[string]any
		if json.Unmarshal(payload, &cmd) != nil || cmd == nil {
			// Non-JSON text in tmux mode forwarded as raw input via low-latency send-keys -H.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = bridge.SendRawBytes(ctx, paneID, []byte(rawStr))
			cancel()
			continue
		}
		switch strVal(cmd, "type") {
		case "input":
			if data := strVal(cmd, "data"); data != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = bridge.SendRawBytes(ctx, paneID, []byte(data))
				cancel()
			}
		case "key":
			if k := strVal(cmd, "key"); k != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = bridge.SendKeys(ctx, paneID, k)
				cancel()
			}
		case "resize":
			c := intVal(cmd, "cols", 0)
			rr := intVal(cmd, "rows", 0)
			if c > 0 && rr > 0 && winState != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				resized := d.applyTmuxCCWindowSize(ctx, bridge, winState, windowID, c, rr)
				if !resized {
					if rawSz, qerr := bridge.SendCommand(ctx, fmt.Sprintf("display-message -p -t %s %s", tmuxcc.TmuxQuote(paneID), tmuxcc.TmuxQuote("#{pane_width}|#{pane_height}"))); qerr == nil {
						if pc, pr, ok := parsePaneDimensions(rawSz); ok {
							_ = ws.WriteJSON(map[string]any{
								"type":              "pane_size",
								"cols":              pc,
								"rows":              pr,
								"resized_by_drawer": false,
							})
						}
					}
				} else if !lastResizedByDrawer {
					_ = ws.WriteJSON(map[string]any{
						"type":              "pane_size",
						"cols":              c,
						"rows":              rr,
						"resized_by_drawer": true,
					})
				}
				lastResizedByDrawer = resized
				cancel()
			}
		}
	}
}

// ---------- /ws/shell/<id> Handler ----------

const maxShellPumpQueuedBytes = 1024 * 1024 // 1 MiB per /ws/shell subscriber

// shellOutputPump is a bounded asynchronous output + exit writer for /ws/shell/<id>.
// It guarantees:
//  1. PushData / PushExit NEVER block ptyhost.readAndWaitLoop (slow clients are aborted on overflow).
//  2. `ready` + replay snapshot are sent strictly before any live chunks or `exit` frame.
//  3. `exit` is delivered strictly AFTER `ready` and all preceding output, and at most ONCE.
type shellOutputPump struct {
	ws        *WSConn
	shellID   string
	maxQueued int

	mu          sync.Mutex
	cond        *sync.Cond
	closed      bool
	chunks      [][]byte
	queuedBytes int
	exitPending bool
	exitCode    *int
	exitSent    bool
	wg          sync.WaitGroup
	startOnce   sync.Once
	closeOnce   sync.Once
}

func newShellOutputPump(ws *WSConn, shellID string, maxQueued int) *shellOutputPump {
	if maxQueued <= 0 {
		maxQueued = maxShellPumpQueuedBytes
	}
	p := &shellOutputPump{
		ws:        ws,
		shellID:   shellID,
		maxQueued: maxQueued,
	}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *shellOutputPump) PushData(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if p.queuedBytes+len(chunk) > p.maxQueued {
		// Slow client overflow: drop buffer, mark closed, and abort TCP socket non-blockingly
		// so ptyhost.readAndWaitLoop, sibling subscribers, and Kill() are never stalled.
		p.closed = true
		p.chunks = nil
		p.queuedBytes = 0
		p.cond.Broadcast()
		p.mu.Unlock()
		p.ws.Abort()
		return
	}
	p.chunks = append(p.chunks, chunk)
	p.queuedBytes += len(chunk)
	p.cond.Signal()
	p.mu.Unlock()
}

func (p *shellOutputPump) PushExit(exitCode *int) {
	p.mu.Lock()
	if p.closed || p.exitPending || p.exitSent {
		p.mu.Unlock()
		return
	}
	p.exitPending = true
	if exitCode != nil {
		v := *exitCode
		p.exitCode = &v
	}
	p.cond.Signal()
	p.mu.Unlock()
}

func (p *shellOutputPump) StartLive() {
	p.startOnce.Do(func() {
		p.wg.Add(1)
		go p.writeLoop()
	})
}

func (p *shellOutputPump) sendBinaryChunked(data []byte) error {
	for off := 0; off < len(data); off += ptyhost.MaxChunkBytes {
		end := off + ptyhost.MaxChunkBytes
		if end > len(data) {
			end = len(data)
		}
		if err := p.ws.WriteBinary(data[off:end]); err != nil {
			return err
		}
	}
	return nil
}

func (p *shellOutputPump) writeLoop() {
	defer p.wg.Done()
	for {
		p.mu.Lock()
		for !p.closed && len(p.chunks) == 0 && !(p.exitPending && !p.exitSent) {
			p.cond.Wait()
		}
		if p.closed {
			p.mu.Unlock()
			return
		}
		if len(p.chunks) > 0 {
			chunk := p.chunks[0]
			p.chunks[0] = nil
			p.chunks = p.chunks[1:]
			p.queuedBytes -= len(chunk)
			p.mu.Unlock()
			if err := p.sendBinaryChunked(chunk); err != nil {
				p.mu.Lock()
				p.closed = true
				p.chunks = nil
				p.queuedBytes = 0
				p.cond.Broadcast()
				p.mu.Unlock()
				p.ws.Abort()
				return
			}
			continue
		}
		if p.exitPending && !p.exitSent {
			p.exitSent = true
			ec := p.exitCode
			p.mu.Unlock()
			if err := p.ws.WriteJSON(map[string]any{
				"type":      "exit",
				"shell_id":  p.shellID,
				"exit_code": ec,
			}); err != nil {
				p.mu.Lock()
				p.closed = true
				p.cond.Broadcast()
				p.mu.Unlock()
				p.ws.Abort()
				return
			}
			continue
		}
		p.mu.Unlock()
	}
}

func (p *shellOutputPump) Close() {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.chunks = nil
		p.queuedBytes = 0
		p.cond.Broadcast()
		p.mu.Unlock()
		p.ws.Abort()
		p.wg.Wait()
	})
}

func (d *Daemon) handleWSShell(w http.ResponseWriter, r *http.Request, shellID string) {
	sid := strings.TrimSpace(shellID)
	if !ptyhost.ShellIDRe.MatchString(sid) {
		writeJSONError(w, r, http.StatusBadRequest, fmt.Sprintf("invalid shell id: %q", shellID))
		return
	}
	sh := d.Shells.Get(sid)
	if sh == nil {
		writeJSONError(w, r, http.StatusNotFound, fmt.Sprintf("unknown interactive shell: %s", sid))
		return
	}

	ws, err := UpgradeWebSocket(w, r)
	if err != nil {
		return
	}
	d.trackWS(ws)
	defer d.untrackWS(ws)
	defer ws.Close(1000, "")

	cols := queryInt(r, "cols", 0)
	rows := queryInt(r, "rows", 0)
	if cols > 0 && rows > 0 {
		_ = d.Shells.Resize(sh.ID, cols, rows)
	}

	replayRaw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("replay")))
	wantReplay := replayRaw != "0" && replayRaw != "false" && replayRaw != "no"

	pump := newShellOutputPump(ws, sh.ID, maxShellPumpQueuedBytes)
	defer pump.Close()

	snapBytes, detachOut := sh.PTY.SnapshotAndAttach(func(_ string, chunk []byte) {
		pump.PushData(chunk)
	})
	// Disconnect MUST NOT kill the shell process — only detach output/exit callbacks!
	defer detachOut()

	detachExit := sh.PTY.OnExit(func(s *ptyhost.Session) {
		pump.PushExit(s.ExitCode())
	})
	defer detachExit()

	var sendSnap []byte
	if wantReplay {
		sendSnap = snapBytes
	}
	if err := ws.WriteJSON(map[string]any{
		"type":           "ready",
		"shell":          sh.ToMap(),
		"snapshot_bytes": len(sendSnap),
	}); err != nil {
		return
	}
	if len(sendSnap) > 0 {
		if err := pump.sendBinaryChunked(sendSnap); err != nil {
			return
		}
	}
	pump.StartLive()

	for !ws.Closed() && !d.isStopped() {
		op, payload, err := ws.ReadMessage(500 * time.Millisecond)
		if err != nil {
			break
		}
		if op == 0 {
			continue
		}
		if op == OpBinary {
			if len(payload) > 0 && sh.PTY.IsAlive() {
				_ = sh.PTY.Write(payload)
			}
			continue
		}
		// Text frame: JSON control or raw text passthrough.
		text := string(payload)
		var cmd map[string]any
		if strings.HasPrefix(text, "{") && json.Unmarshal(payload, &cmd) == nil && cmd != nil && cmd["type"] != nil {
			switch strVal(cmd, "type") {
			case "input":
				if sh.PTY.IsAlive() {
					_ = sh.PTY.WriteString(strVal(cmd, "data"))
				}
			case "input_b64":
				if sh.PTY.IsAlive() {
					if raw, err := base64.StdEncoding.DecodeString(strVal(cmd, "data")); err == nil {
						_ = sh.PTY.Write(raw)
					}
				}
			case "resize":
				c := intVal(cmd, "cols", ptyhost.DefaultCols)
				rr := intVal(cmd, "rows", ptyhost.DefaultRows)
				_ = d.Shells.Resize(sh.ID, c, rr)
			case "ping":
				_ = ws.WriteJSON(map[string]any{
					"type": "pong",
					"at":   time.Now().UTC().Format(time.RFC3339),
				})
			}
		} else if len(payload) > 0 && sh.PTY.IsAlive() {
			_ = sh.PTY.Write(payload)
		}
	}
}

func queryInt(r *http.Request, key string, def int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

func intVal(m map[string]any, key string, def int) int {
	if m == nil {
		return def
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(t)); err == nil {
			return n
		}
	}
	return def
}

func boolVal(m map[string]any, key string, def bool) bool {
	if m == nil {
		return def
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return def
}
