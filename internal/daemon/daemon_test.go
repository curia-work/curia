package daemon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/curia-work/curia/internal/ptyhost"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/uds"
)

var png1x1, _ = base64.StdEncoding.DecodeString(
	"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8/5+hHgAHggJ/PchI7wAAAABJRU5ErkJggg==",
)

// ---------- Minimal RFC 6455 test WS client ----------

type testWS struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialTestWS(t *testing.T, baseURL, path string, hdrs map[string]string) *testWS {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var keyB [16]byte
	_, _ = rand.Read(keyB[:])
	key := base64.StdEncoding.EncodeToString(keyB[:])
	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n", path, u.Host, key)
	for k, v := range hdrs {
		fmt.Fprintf(&req, "%s: %s\r\n", k, v)
	}
	req.WriteString("\r\n")
	if _, err := conn.Write([]byte(req.String())); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, " 101 ") {
		t.Fatalf("expected 101 Switching Protocols, got %q", status)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimRight(line, "\r\n") == "" {
			break
		}
	}
	return &testWS{conn: conn, br: br}
}

func (w *testWS) Close() {
	_ = w.sendFrame(OpClose, nil)
	_ = w.conn.Close()
}

func (w *testWS) sendFrame(op byte, payload []byte) error {
	var hdr [14]byte
	hdr[0] = 0x80 | op
	off := 2
	n := len(payload)
	switch {
	case n < 126:
		hdr[1] = 0x80 | byte(n)
	case n <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		off = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		off = 10
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	copy(hdr[off:off+4], mask[:])
	off += 4
	if _, err := w.conn.Write(hdr[:off]); err != nil {
		return err
	}
	if n > 0 {
		m := make([]byte, n)
		for i := range payload {
			m[i] = payload[i] ^ mask[i&3]
		}
		_, err := w.conn.Write(m)
		return err
	}
	return nil
}

func (w *testWS) sendJSON(v any) error {
	b, _ := json.Marshal(v)
	return w.sendFrame(OpText, b)
}

func (w *testWS) recvFrame(timeout time.Duration) (byte, []byte, error) {
	_ = w.conn.SetReadDeadline(time.Now().Add(timeout))
	var h2 [2]byte
	if _, err := io.ReadFull(w.br, h2[:]); err != nil {
		return 0, nil, err
	}
	op := h2[0] & 0x0F
	l := uint64(h2[1] & 0x7F)
	switch l {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return 0, nil, err
		}
		l = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return 0, nil, err
		}
		l = binary.BigEndian.Uint64(ext[:])
	}
	p := make([]byte, int(l))
	if l > 0 {
		if _, err := io.ReadFull(w.br, p); err != nil {
			return 0, nil, err
		}
	}
	return op, p, nil
}

func (w *testWS) recvJSON(t *testing.T, timeout time.Duration) map[string]any {
	t.Helper()
	op, p, err := w.recvFrame(timeout)
	if err != nil {
		t.Fatalf("recvFrame: %v", err)
	}
	if op != OpText {
		t.Fatalf("expected text frame, got %#x", op)
	}
	var m map[string]any
	if err := json.Unmarshal(p, &m); err != nil {
		t.Fatalf("unmarshal ws json: %v (raw=%q)", err, string(p))
	}
	return m
}

func doHTTP(t *testing.T, method, fullURL, token string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, fullURL, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, raw
}

func startTestDaemon(t *testing.T, opts Options) *Daemon {
	t.Helper()
	if opts.Home == "" {
		opts.Home = t.TempDir()
	}
	opts.Host = "127.0.0.1"
	opts.Port = 0
	d, err := New(opts)
	if err != nil {
		t.Fatalf("New daemon: %v", err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	t.Cleanup(func() { _ = d.Stop() })
	return d
}

// ---------- Tests ----------

func TestLoopbackHostRejection(t *testing.T) {
	for _, bad := range []string{"0.0.0.0", "192.168.1.5", "example.com"} {
		if _, err := ValidateLoopbackHost(bad); err == nil {
			t.Fatalf("expected non-loopback host %q to be rejected", bad)
		}
	}
	for _, good := range []string{"127.0.0.1", "localhost", "::1"} {
		if _, err := ValidateLoopbackHost(good); err != nil {
			t.Fatalf("expected loopback host %q to be allowed: %v", good, err)
		}
	}
}

func TestHTTPv1AuthOriginCORSAndContentType(t *testing.T) {
	home := t.TempDir()
	d := startTestDaemon(t, Options{Home: home})

	// Check daemon.token and daemon.json modes (0600)
	fiTok, err := os.Stat(filepath.Join(home, "daemon.token"))
	if err != nil || fiTok.Mode().Perm() != 0o600 {
		t.Fatalf("expected daemon.token 0600, got err=%v mode=%o", err, fiTok.Mode().Perm())
	}
	fiInf, err := os.Stat(filepath.Join(home, "daemon.json"))
	if err != nil || fiInf.Mode().Perm() != 0o600 {
		t.Fatalf("expected daemon.json 0600, got err=%v mode=%o", err, fiInf.Mode().Perm())
	}

	// 1. Health public (both /api/health and /api/v1/health)
	for _, p := range []string{"/api/health", "/api/v1/health"} {
		resp, raw := doHTTP(t, "GET", d.URL()+p, "", nil, nil)
		if resp.StatusCode != 200 || !strings.Contains(string(raw), `"version":"v1"`) {
			t.Fatalf("GET %s failed: %d %s", p, resp.StatusCode, string(raw))
		}
	}

	// 2. /api/server/info uptime_sec is an integer (not float with decimal)
	resp, raw := doHTTP(t, "GET", d.URL()+"/api/server/info", d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("server/info: %d %s", resp.StatusCode, string(raw))
	}
	var sinfo map[string]any
	_ = json.Unmarshal(raw, &sinfo)
	if _, ok := sinfo["uptime_sec"].(float64); !ok {
		t.Fatalf("missing numeric uptime_sec in %v", sinfo)
	}
	if strings.Contains(string(raw), `"uptime_sec":0.`) {
		t.Fatalf("uptime_sec must be int, got %s", string(raw))
	}

	// 3. Auth matrix: missing -> 401; ?token= works on /api/state, rejected on Bearer-only /api/shells and POST
	resp, _ = doHTTP(t, "GET", d.URL()+"/api/state", "", nil, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
	resp, _ = doHTTP(t, "GET", d.URL()+"/api/v1/state?token="+url.QueryEscape(d.Token), "", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 with ?token on /api/v1/state, got %d", resp.StatusCode)
	}
	resp, _ = doHTTP(t, "GET", d.URL()+"/api/shells?token="+url.QueryEscape(d.Token), "", nil, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401 with ?token on Bearer-only /api/shells, got %d", resp.StatusCode)
	}
	resp, _ = doHTTP(t, "POST", d.URL()+"/api/reminders?token="+url.QueryEscape(d.Token), "", map[string]any{"when": "5m", "text": "x"}, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401 with ?token on POST, got %d", resp.StatusCode)
	}

	// 4. Origin & CORS
	resp, _ = doHTTP(t, "GET", d.URL()+"/api/health", "", nil, map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 for evil Origin, got %d", resp.StatusCode)
	}
	resp, _ = doHTTP(t, "OPTIONS", d.URL()+"/api/state", "", nil, map[string]string{"Origin": "http://127.0.0.1:5173"})
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "http://127.0.0.1:5173" {
		t.Fatalf("OPTIONS CORS mismatch: status=%d hdr=%q", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
	}

	// 5. Non-JSON Content-Type -> 415
	req, _ := http.NewRequest("POST", d.URL()+"/api/memory/brief", strings.NewReader("plain text"))
	req.Header.Set("Authorization", "Bearer "+d.Token)
	req.Header.Set("Content-Type", "text/plain")
	resp, _ = http.DefaultClient.Do(req)
	_ = resp.Body.Close()
	if resp.StatusCode != 415 {
		t.Fatalf("expected 415 for text/plain POST, got %d", resp.StatusCode)
	}

	// 6. Embedded UDS Server runs in the SAME process!
	udsResp, err := uds.NewClient(d.ControlSock()).Call("health.ping", nil, nil)
	if err != nil || udsResp.Error != nil {
		t.Fatalf("embedded UDS health.ping failed: resp=%+v err=%v", udsResp, err)
	}
}

func TestConflict409GuardSchema(t *testing.T) {
	d := startTestDaemon(t, Options{})
	// Spawn a PTY worker that outputs a confirmation dialog prompt so TUI guard triggers 409!
	resp, raw := doHTTP(t, "POST", d.URL()+"/api/workers", d.Token, map[string]any{
		"name": "w-dialog",
		"cmd":  []string{"/bin/sh", "-c", "printf 'Do you want to proceed? Allow once / Allow always\\n'; sleep 10"},
		"cwd":  d.Home,
	}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("spawn worker: %d %s", resp.StatusCode, string(raw))
	}
	// Wait briefly for PTY ring to capture the dialog prompt.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(d.PTYHost.CaptureScreen("w-dialog", 20), "Do you want to proceed?") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Without force -> 409 with frozen GuardConflict schema!
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/w-dialog/send", d.Token, map[string]any{
		"text": "hello",
	}, nil)
	if resp.StatusCode != 409 {
		t.Fatalf("expected 409 conflict on active dialog, got %d %s", resp.StatusCode, string(raw))
	}
	var conflict map[string]any
	_ = json.Unmarshal(raw, &conflict)
	if conflict["ok"] != false || conflict["reason"] != "dialog_active" || conflict["via"] != "pty" || conflict["session"] != "w-dialog" {
		t.Fatalf("unexpected 409 conflict schema: %+v", conflict)
	}

	// With force=true -> 200 OK!
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/w-dialog/send", d.Token, map[string]any{
		"text":  "forced",
		"force": true,
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 with force=true, got %d %s", resp.StatusCode, string(raw))
	}
}

func TestWSEventsSinceIDReplayAndIdleDedup(t *testing.T) {
	home := t.TempDir()
	qs := queue.NewStore(home)
	if _, err := qs.AddQueueItem("Ship Go Phase 2B?", queue.AddQueueOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := qs.AddNotice("Verify RSS", "ci"); err != nil {
		t.Fatal(err)
	}

	d := startTestDaemon(t, Options{Home: home, StateThrottle: 10 * time.Millisecond})

	// Semantic digest MUST ignore updated_at and server.uptime_sec!
	snap1 := d.StateSnapshot(false)
	snap2 := d.StateSnapshot(false)
	snap2["updated_at"] = "2099-01-01T00:00:00Z"
	snap2["server"].(map[string]any)["uptime_sec"] = 99999
	if StateSnapshotDigest(snap1) != StateSnapshotDigest(snap2) {
		t.Fatal("StateSnapshotDigest must ignore updated_at and server.uptime_sec")
	}

	// Connect /ws/events
	ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
	defer ws.Close()

	hello := ws.recvJSON(t, 3*time.Second)
	if hello["type"] != "hello" {
		t.Fatalf("expected hello, got %+v", hello)
	}
	startSeq := int64(hello["seq"].(float64))

	// Text ping -> pong
	_ = ws.sendFrame(OpText, []byte("ping"))
	pong := ws.recvJSON(t, 3*time.Second)
	if pong["type"] != "pong" {
		t.Fatalf("expected pong, got %+v", pong)
	}

	// WS Ping -> WS Pong
	_ = ws.sendFrame(OpPing, []byte("curia-go"))
	op, payload, err := ws.recvFrame(3 * time.Second)
	if err != nil || op != OpPong || string(payload) != "curia-go" {
		t.Fatalf("expected WS Pong 'curia-go', got op=%#x payload=%q err=%v", op, string(payload), err)
	}

	// Idle BroadcastStateUpdated with dedup=true: first fires, subsequent ticks with only uptime_sec changed MUST NOT fire!
	if !d.Events.BroadcastStateUpdated(snap1, true, "init", true) {
		t.Fatal("expected initial state broadcast")
	}
	initEv := ws.recvJSON(t, 2*time.Second)
	if initEv["type"] != "state.updated" {
		t.Fatalf("expected initial state.updated on wire, got %+v", initEv)
	}
	for i := 0; i < 5; i++ {
		snapIdle := d.StateSnapshot(false)
		snapIdle["updated_at"] = fmt.Sprintf("2099-01-01T00:00:0%dZ", i)
		snapIdle["server"].(map[string]any)["uptime_sec"] = 1000 + i
		if d.Events.BroadcastStateUpdated(snapIdle, true, "idle-tick", true) {
			t.Fatalf("idle tick #%d with only uptime_sec/updated_at change MUST be deduplicated", i)
		}
	}
	// Verify zero redundant frames arrive on the wire during idle window.
	if op, p, err := ws.recvFrame(200 * time.Millisecond); err == nil {
		t.Fatalf("unexpected redundant WS frame during idle window: op=%#x payload=%q", op, string(p))
	}

	// Mutate queue #1 and notice #2
	resp, raw := doHTTP(t, "POST", d.URL()+"/api/queue/1/decide", d.Token, map[string]any{"answer": "Ship it"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("decide: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/notices/2/done", d.Token, map[string]any{}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("notice done: %d %s", resp.StatusCode, string(raw))
	}

	seen := map[string]bool{}
	lastSeq := startSeq
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && !(seen["queue.updated"] && seen["todo_done"]) {
		ev := ws.recvJSON(t, 2*time.Second)
		seq := int64(ev["seq"].(float64))
		if seq <= lastSeq {
			t.Fatalf("non-monotonic seq: got %d after %d", seq, lastSeq)
		}
		lastSeq = seq
		seen[fmt.Sprint(ev["type"])] = true
	}
	if !seen["queue.updated"] || !seen["todo_done"] {
		t.Fatalf("missing expected ws events: %+v", seen)
	}

	// Reconnect with since_id=startSeq and verify lossless ordered replay!
	ws2 := dialTestWS(t, d.URL(), fmt.Sprintf("/ws/events?token=%s&since_id=%d", url.QueryEscape(d.Token), startSeq), nil)
	defer ws2.Close()
	h2 := ws2.recvJSON(t, 3*time.Second)
	if h2["type"] != "hello" {
		t.Fatalf("expected hello on reconnect, got %+v", h2)
	}
	replayed := map[string]bool{}
	prev := startSeq
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !replayed["todo_done"] {
		ev := ws2.recvJSON(t, 2*time.Second)
		seq := int64(ev["seq"].(float64))
		if seq <= prev {
			t.Fatalf("replayed seq not strictly increasing: %d <= %d", seq, prev)
		}
		prev = seq
		replayed[fmt.Sprint(ev["type"])] = true
	}
	if !replayed["todo_done"] || !replayed["queue.updated"] {
		t.Fatalf("replay missing events: %+v", replayed)
	}
}

func TestWSShellCreackPTYBinaryAndReconnect(t *testing.T) {
	d := startTestDaemon(t, Options{})

	resp, raw := doHTTP(t, "POST", d.URL()+"/api/shells", d.Token, map[string]any{
		"cwd":   d.Home,
		"title": "go-shell",
		"cols":  80,
		"rows":  24,
	}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("POST /api/shells: %d %s", resp.StatusCode, string(raw))
	}
	var created map[string]any
	_ = json.Unmarshal(raw, &created)
	shellID := created["shell"].(map[string]any)["id"].(string)

	// Connect WS #1, send binary input, verify binary output.
	ws := dialTestWS(t, d.URL(), "/ws/shell/"+shellID+"?token="+url.QueryEscape(d.Token), nil)
	ready := ws.recvJSON(t, 3*time.Second)
	if ready["type"] != "ready" {
		t.Fatalf("expected ready, got %+v", ready)
	}
	_ = ws.sendJSON(map[string]any{"type": "resize", "cols": 100, "rows": 30})
	_ = ws.sendFrame(OpBinary, []byte("printf 'GO_SHELL_BIN_OK\\n'\n"))

	var buf bytes.Buffer
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && !bytes.Contains(buf.Bytes(), []byte("GO_SHELL_BIN_OK")) {
		op, p, err := ws.recvFrame(2 * time.Second)
		if err != nil {
			t.Fatalf("ws shell recv: %v", err)
		}
		if op == OpBinary {
			buf.Write(p)
		}
	}
	if !bytes.Contains(buf.Bytes(), []byte("GO_SHELL_BIN_OK")) {
		t.Fatalf("missing binary shell echo: %q", buf.String())
	}
	// Disconnect MUST keep shell alive!
	ws.Close()
	time.Sleep(100 * time.Millisecond)

	// Reconnect WS #2 and verify scrollback replay contains GO_SHELL_BIN_OK!
	ws2 := dialTestWS(t, d.URL(), "/ws/shell/"+shellID+"?token="+url.QueryEscape(d.Token), nil)
	defer ws2.Close()
	ready2 := ws2.recvJSON(t, 3*time.Second)
	if ready2["type"] != "ready" || int(ready2["snapshot_bytes"].(float64)) == 0 {
		t.Fatalf("expected non-empty replay snapshot on reconnect: %+v", ready2)
	}
	op, snap, err := ws2.recvFrame(2 * time.Second)
	if err != nil || op != OpBinary || !bytes.Contains(snap, []byte("GO_SHELL_BIN_OK")) {
		t.Fatalf("expected binary replay with GO_SHELL_BIN_OK, got op=%#x snap=%q err=%v", op, string(snap), err)
	}

	// DELETE terminates shell.
	resp, _ = doHTTP(t, "DELETE", d.URL()+"/api/shells/"+shellID, d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("DELETE shell failed: %d", resp.StatusCode)
	}
}

func TestWSPtyRealIsolatedTmuxCCLowLatency(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	// Strictly isolated short TMUX_TMPDIR + unique non-default socket + cleared TMUX env.
	tmuxTmp, err := os.MkdirTemp("", "curia-tmux-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	sockName := fmt.Sprintf("curia-p2b-%d", time.Now().UnixNano()%1000000)
	sessName := fmt.Sprintf("curia-p2b-cc-%d", time.Now().UnixNano()%100000)

	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sockName, sessName)
		_ = os.RemoveAll(tmuxTmp)
	})

	client, err := tmuxcc.StartLocal(tmuxcc.LocalOptions{
		Session:         sessName,
		SocketName:      sockName,
		TmuxTmpDir:      tmuxTmp,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("StartLocal tmux -C: %v", err)
	}
	defer func() {
		_ = client.Close()
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sockName, sessName)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	client.EnableAutoMute(ctx, 5)
	panes, err := client.ListPanes(ctx)
	cancel()
	if err != nil || len(panes) == 0 {
		t.Fatalf("ListPanes: %v panes=%v", err, panes)
	}
	paneID := panes[0]

	// Respawn pane with quiet raw cat echo so stress test measures pure tmux -CC + WS latency.
	respawnCtx, respawnCancel := context.WithTimeout(context.Background(), 3*time.Second)
	if _, err := client.SendCommand(respawnCtx, fmt.Sprintf("respawn-pane -k -t %s %s", tmuxcc.TmuxQuote(paneID), tmuxcc.TmuxQuote("stty -echo; cat"))); err != nil {
		respawnCancel()
		t.Fatalf("respawn-pane cat: %v", err)
	}
	respawnCancel()
	time.Sleep(150 * time.Millisecond)

	d := startTestDaemon(t, Options{TmuxBridge: client})

	ws := dialTestWS(t, d.URL(), "/ws/pty/"+url.PathEscape(paneID)+"?token="+url.QueryEscape(d.Token)+"&cols=90&rows=28", nil)
	defer ws.Close()

	snap := ws.recvJSON(t, 4*time.Second)
	if snap["type"] != "snapshot" {
		t.Fatalf("expected initial snapshot, got %+v", snap)
	}

	// Low-latency stress test: 20 sequential roundtrips through tmux -CC send-keys -H + %output push (incl. UTF-8).
	const rounds = 20
	latencies := make([]time.Duration, 0, rounds)
	for i := 0; i < rounds; i++ {
		marker := fmt.Sprintf("CURIA_TMUXCC_FAST_%02d_你好", i)
		t0 := time.Now()
		if err := ws.sendJSON(map[string]any{"type": "input", "data": marker + "\n"}); err != nil {
			t.Fatalf("round %d sendJSON: %v", i, err)
		}
		var got strings.Builder
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) && !strings.Contains(got.String(), marker) {
			msg := ws.recvJSON(t, 2*time.Second)
			if msg["type"] == "output" {
				got.WriteString(fmt.Sprint(msg["data"]))
			}
		}
		elapsed := time.Since(t0)
		if !strings.Contains(got.String(), marker) {
			t.Fatalf("round %d: did not receive tmux -CC output %q, got %q", i, marker, got.String())
		}
		latencies = append(latencies, elapsed)
	}
	var total time.Duration
	var maxLat time.Duration
	for _, l := range latencies {
		total += l
		if l > maxLat {
			maxLat = l
		}
	}
	avgLat := total / time.Duration(len(latencies))
	t.Logf("tmux -CC /ws/pty %d-round stress latency: avg=%v max=%v", rounds, avgLat, maxLat)
	if avgLat > 250*time.Millisecond {
		t.Fatalf("tmux -CC /ws/pty avg latency too high: %v", avgLat)
	}
}

func TestWSPtyTmuxCCPreservesInteractiveClientSizeAndReleasesOnClose(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tmuxTmp, err := os.MkdirTemp("", "curia-wsz-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	sockName := fmt.Sprintf("curia-wsz-%d", time.Now().UnixNano()%1000000)
	sessName := fmt.Sprintf("curia-wsz-cc-%d", time.Now().UnixNano()%100000)

	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sockName, sessName)
		_ = os.RemoveAll(tmuxTmp)
	})

	client, err := tmuxcc.StartLocal(tmuxcc.LocalOptions{
		Session:         sessName,
		SocketName:      sockName,
		TmuxTmpDir:      tmuxTmp,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("StartLocal tmux -C: %v", err)
	}
	defer func() {
		_ = client.Close()
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sockName, sessName)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client.EnableAutoMute(ctx, 5)
	panes, err := client.ListPanes(ctx)
	if err != nil || len(panes) == 0 {
		t.Fatalf("ListPanes: %v panes=%v", err, panes)
	}
	paneID := panes[0]
	winIDOut, err := client.SendCommand(ctx, fmt.Sprintf("display-message -p -t %s %s", tmuxcc.TmuxQuote(paneID), tmuxcc.TmuxQuote("#{window_id}")))
	if err != nil || strings.TrimSpace(winIDOut) == "" {
		t.Fatalf("resolve window_id: %q err=%v", winIDOut, err)
	}
	winID := strings.TrimSpace(winIDOut)

	getWinSize := func() string {
		out, gerr := client.SendCommand(ctx, fmt.Sprintf("display-message -p -t %s %s", tmuxcc.TmuxQuote(winID), tmuxcc.TmuxQuote("#{window_width}x#{window_height}")))
		if gerr != nil {
			return ""
		}
		return strings.TrimSpace(out)
	}
	getWinSizeOpt := func() string {
		out, gerr := client.SendCommand(ctx, fmt.Sprintf("display-message -p -t %s %s", tmuxcc.TmuxQuote(winID), tmuxcc.TmuxQuote("#{window-size}")))
		if gerr != nil {
			return ""
		}
		return strings.TrimSpace(out)
	}
	hasControlIgnoreSize := func() bool {
		flagsOut, ferr := client.SendCommand(ctx, `list-clients -F "#{client_control_mode}|#{client_flags}"`)
		if ferr != nil {
			return false
		}
		for _, line := range strings.Split(flagsOut, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "1|") && strings.Contains(line, "ignore-size") {
				return true
			}
		}
		return false
	}

	// Name window "secretary" and tag role so /ws/pty/secretary resolves non-empty @window_id too.
	if _, err := client.SendCommand(ctx, fmt.Sprintf("rename-window -t %s %s", tmuxcc.TmuxQuote(winID), tmuxcc.TmuxQuote("secretary"))); err != nil {
		t.Fatalf("rename-window secretary: %v", err)
	}
	if _, err := client.SendCommand(ctx, fmt.Sprintf("set-option -p -t %s @curia-role secretary", tmuxcc.TmuxQuote(paneID))); err != nil {
		t.Fatalf("set @curia-role: %v", err)
	}

	startInteractiveClient := func(cols, rows uint16) func() {
		cmd := exec.Command("tmux", "-L", sockName, "attach-session", "-t", sessName)
		cmd.Env = append(tmuxcc.IsolatedEnv(tmuxTmp), "TERM=xterm-256color")
		ptmx, perr := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
		if perr != nil {
			t.Fatalf("pty.StartWithSize(%dx%d): %v", cols, rows, perr)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = io.Copy(io.Discard, ptmx)
		}()
		return func() {
			_ = ptmx.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
			<-done
		}
	}

	d := startTestDaemon(t, Options{TmuxBridge: client})

	// P1-2 assertion: resolveTmuxCCBridge("%pane") MUST resolve the real @window_id.
	if _, gotPane, gotWin, ok := d.resolveTmuxCCBridge(paneID); !ok || gotPane != paneID || gotWin != winID {
		t.Fatalf("P1-2 BUG: resolveTmuxCCBridge(%q) = (%q, %q, ok=%v), want (%q, %q, true)", paneID, gotPane, gotWin, ok, paneID, winID)
	}

	// Phase A: Real interactive client (180x45) is attached -> opening & resizing drawer MUST NOT shrink tmux!
	stopInteractive1 := startInteractiveClient(180, 45)
	var fullSizeA string
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ok, _ := client.HasInteractiveClient(ctx, winID)
		sz := getWinSize()
		if ok && strings.HasPrefix(sz, "180x") {
			fullSizeA = sz
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !strings.HasPrefix(fullSizeA, "180x") {
		stopInteractive1()
		t.Fatalf("Phase A setup: expected 180-col window, got %q", getWinSize())
	}

	wsA := dialTestWS(t, d.URL(), "/ws/pty/"+url.PathEscape(paneID)+"?token="+url.QueryEscape(d.Token)+"&cols=88&rows=14", nil)
	snapA := wsA.recvJSON(t, 4*time.Second)
	if snapA["type"] != "snapshot" {
		wsA.Close()
		stopInteractive1()
		t.Fatalf("Phase A: expected snapshot, got %+v", snapA)
	}
	if sessMap, ok := snapA["session"].(map[string]any); !ok || sessMap["window_id"] != winID {
		wsA.Close()
		stopInteractive1()
		t.Fatalf("P1-2 BUG: expected snapshot session.window_id=%q for %%pane ref, got %+v", winID, snapA["session"])
	} else {
		if rbd, ok := sessMap["resized_by_drawer"].(bool); !ok || rbd {
			wsA.Close()
			stopInteractive1()
			t.Fatalf("Phase A: expected snapshot session.resized_by_drawer=false when interactive client attached, got %+v", sessMap)
		}
		if pc := intVal(sessMap, "pane_cols", 0); pc != 180 {
			wsA.Close()
			stopInteractive1()
			t.Fatalf("Phase A: expected snapshot session.pane_cols=180, got %d (%+v)", pc, sessMap)
		}
		if pr := intVal(sessMap, "pane_rows", 0); pr <= 0 {
			wsA.Close()
			stopInteractive1()
			t.Fatalf("Phase A: expected snapshot session.pane_rows>0, got %d (%+v)", pr, sessMap)
		}
	}
	if err := wsA.sendJSON(map[string]any{"type": "resize", "cols": 82, "rows": 12}); err != nil {
		wsA.Close()
		stopInteractive1()
		t.Fatalf("Phase A send resize: %v", err)
	}
	// Backend must respond with a lightweight pane_size frame carrying real tmux dims and resized_by_drawer=false.
	var gotPaneSize map[string]any
	psDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(psDeadline) {
		msg := wsA.recvJSON(t, time.Until(psDeadline))
		if msg["type"] == "pane_size" {
			gotPaneSize = msg
			break
		}
	}
	if gotPaneSize == nil {
		wsA.Close()
		stopInteractive1()
		t.Fatalf("Phase A: expected pane_size frame after drawer resize while interactive client attached")
	}
	if intVal(gotPaneSize, "cols", 0) != 180 || gotPaneSize["resized_by_drawer"] != false {
		wsA.Close()
		stopInteractive1()
		t.Fatalf("Phase A: unexpected pane_size payload: %+v", gotPaneSize)
	}
	if got := getWinSize(); got != fullSizeA {
		wsA.Close()
		stopInteractive1()
		t.Fatalf("Phase A BUG: interactive tmux window was shrunk to %q (expected %s)", got, fullSizeA)
	}
	wsA.Close()
	time.Sleep(150 * time.Millisecond)
	if got := getWinSize(); got != fullSizeA {
		stopInteractive1()
		t.Fatalf("Phase A after close: expected %s, got %q", fullSizeA, got)
	}

	// Detach interactive client before Phase B.
	stopInteractive1()
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ok, herr := client.HasInteractiveClient(ctx, winID)
		if herr == nil && !ok {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	// Phase B (P0-1 + P1-2 + P1-3): Pure desktop using real session name "secretary" AND "%pane" ref
	// sharing the same @wid bucket -> keeps ignore-size permanently ON, resizes @wid to 100x20,
	// ref-counts across both subscribers, and closing the LAST subscriber clears window-size != manual
	// so a newly attached 185x46 interactive terminal immediately gets full 185 cols!
	wsB1 := dialTestWS(t, d.URL(), "/ws/pty/secretary?token="+url.QueryEscape(d.Token)+"&cols=100&rows=20", nil)
	snapB1 := wsB1.recvJSON(t, 4*time.Second)
	if snapB1["type"] != "snapshot" {
		wsB1.Close()
		t.Fatalf("Phase B wsB1 expected snapshot, got %+v", snapB1)
	}
	if sessB1, ok := snapB1["session"].(map[string]any); !ok || sessB1["resized_by_drawer"] != true || intVal(sessB1, "pane_cols", 0) != 100 || intVal(sessB1, "pane_rows", 0) != 20 {
		wsB1.Close()
		t.Fatalf("Phase B wsB1 expected resized_by_drawer=true and 100x20 in snapshot session, got %+v", snapB1["session"])
	}
	// P1-3 assertion: control client keeps ignore-size permanently enabled even during pure-desktop resize!
	if !hasControlIgnoreSize() {
		wsB1.Close()
		t.Fatalf("P1-3 BUG: control client lost ignore-size flag during pure-desktop single-window resize")
	}
	if got := getWinSize(); got != "100x20" {
		wsB1.Close()
		t.Fatalf("Phase B: expected pure-desktop resize to 100x20, got %q", got)
	}

	// Second subscriber joins via %pane ref WITHOUT resize query params -> must share @wid bucket & resizedByDrawer state!
	wsB2 := dialTestWS(t, d.URL(), "/ws/pty/"+url.PathEscape(paneID)+"?token="+url.QueryEscape(d.Token), nil)
	if snap := wsB2.recvJSON(t, 4*time.Second); snap["type"] != "snapshot" {
		wsB1.Close()
		wsB2.Close()
		t.Fatalf("Phase B wsB2 expected snapshot, got %+v", snap)
	}

	// Close first WS (the one that originally resized) -> second WS still active, so size stays 100x20.
	wsB1.Close()
	time.Sleep(150 * time.Millisecond)
	if got := getWinSize(); got != "100x20" {
		wsB2.Close()
		t.Fatalf("Phase B after wsB1 close: expected size to remain 100x20 while wsB2 active, got %q", got)
	}

	// Close last WS (wsB2, which never resized itself!) -> shared per-window resizedByDrawer triggers ReleaseWindowSize
	// and MUST clear window-size != manual! Wait for serveWSTmuxCC's defer cleanup to finish first so we
	// don't race between resize-window -A and set-window-option -u window-size.
	wsB2.Close()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		d.tmuxPTYWinMu.Lock()
		_, stillTracked := d.tmuxPTYWins[winID]
		d.tmuxPTYWinMu.Unlock()
		if !stillTracked && getWinSizeOpt() != "manual" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if opt := getWinSizeOpt(); opt == "manual" {
		t.Fatalf("P0-1 BUG: window-size remained %q after last /ws/pty subscriber closed", opt)
	}
	if !hasControlIgnoreSize() {
		t.Fatalf("Phase B: expected control client ignore-size to remain enabled after close")
	}

	// Attaching a new interactive 185x46 client must immediately expand to 185 cols (never locked at 100x20!).
	stopInteractive2 := startInteractiveClient(185, 46)
	defer stopInteractive2()
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && !strings.HasPrefix(getWinSize(), "185x") {
		time.Sleep(30 * time.Millisecond)
	}
	if got := getWinSize(); !strings.HasPrefix(got, "185x") {
		t.Fatalf("P0-1 BUG: newly attached interactive client stuck at %q instead of 185-col auto size", got)
	}
}

func TestAttachmentsReviewsLocalesAndMemorySecurity(t *testing.T) {
	home := t.TempDir()
	memDir := filepath.Join(home, "memory")
	_ = os.MkdirAll(memDir, 0o755)
	_ = os.WriteFile(filepath.Join(memDir, "GEMINI.md"), []byte("SECRET"), 0o600)
	_ = os.WriteFile(filepath.Join(memDir, "rule.md"), []byte("---\ntitle: Go Rule\ntype: feedback\n---\nKeep it clean.\n"), 0o644)

	d := startTestDaemon(t, Options{Home: home})

	// 1. Memory query excludes GEMINI.md; reading GEMINI.md or traversal -> 403
	resp, raw := doHTTP(t, "GET", d.URL()+"/api/memory?q=clean", d.Token, nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "rule.md") || strings.Contains(string(raw), "GEMINI.md") {
		t.Fatalf("GET /api/memory unexpected: %d %s", resp.StatusCode, string(raw))
	}
	resp, _ = doHTTP(t, "GET", d.URL()+"/api/memory/item?file=GEMINI.md", d.Token, nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 for GEMINI.md, got %d", resp.StatusCode)
	}
	resp, _ = doHTTP(t, "GET", d.URL()+"/api/memory/item?file=../daemon.token", d.Token, nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 for traversal, got %d", resp.StatusCode)
	}

	// 2. Attachments: upload PNG -> 201, reject ELF -> 400, preview image -> 200 nosniff
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/attachments", d.Token, map[string]any{
		"data_base64": base64.StdEncoding.EncodeToString(png1x1),
		"filename":    "dot.png",
		"mime_type":   "image/png",
	}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("upload attachment: %d %s", resp.StatusCode, string(raw))
	}
	var att map[string]any
	_ = json.Unmarshal(raw, &att)
	resp, imgBytes := doHTTP(t, "GET", d.URL()+"/api/files/image?path="+url.QueryEscape(fmt.Sprint(att["path"]))+"&token="+url.QueryEscape(d.Token), "", nil, nil)
	if resp.StatusCode != 200 || resp.Header.Get("X-Content-Type-Options") != "nosniff" || !bytes.Equal(imgBytes, png1x1) {
		t.Fatalf("image preview mismatch: status=%d hdr=%q len=%d", resp.StatusCode, resp.Header.Get("X-Content-Type-Options"), len(imgBytes))
	}
	resp, _ = doHTTP(t, "POST", d.URL()+"/api/attachments", d.Token, map[string]any{
		"data_base64": base64.StdEncoding.EncodeToString([]byte("\x7fELFbinary")),
		"filename":    "evil.png",
		"mime_type":   "image/png",
	}, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("expected 400 for ELF payload, got %d", resp.StatusCode)
	}

	// 3. Review draft + submit
	resp, _ = doHTTP(t, "PUT", d.URL()+"/api/reviews/drafts/secretary", d.Token, map[string]any{
		"summary_note": "LGTM",
		"items": []map[string]any{{
			"id":      "i1",
			"comment": "nice",
			"anchor":  map[string]any{"source_type": "git_diff", "file_path": "main.go", "quote": map[string]any{"exact": "func main()"}},
		}},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("PUT draft: %d", resp.StatusCode)
	}
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/reviews/submit", d.Token, map[string]any{
		"target_session": "secretary",
		"items": []map[string]any{{
			"id":      "i1",
			"comment": "nice",
			"anchor":  map[string]any{"source_type": "git_diff", "file_path": "main.go", "quote": map[string]any{"exact": "func main()"}},
		}},
	}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"routed_to":"secretary"`) {
		t.Fatalf("POST review submit: %d %s", resp.StatusCode, string(raw))
	}

	// 4. Locales CRUD + __proto__ rejection
	resp, _ = doHTTP(t, "PUT", d.URL()+"/api/locales/ja", d.Token, map[string]any{
		"name":     "Japanese",
		"messages": map[string]any{"__proto__": "evil"},
	}, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("expected 400 for __proto__ locale key, got %d", resp.StatusCode)
	}
	resp, _ = doHTTP(t, "PUT", d.URL()+"/api/locales/ja", d.Token, map[string]any{
		"name":     "Japanese",
		"messages": map[string]any{"app.title": "Curia"},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("PUT locale: %d", resp.StatusCode)
	}
	resp, _ = doHTTP(t, "DELETE", d.URL()+"/api/locales/ja", d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("DELETE locale: %d", resp.StatusCode)
	}
}

func TestConcurrentShutdownNoGoroutineLeak(t *testing.T) {
	before := runtime.NumGoroutine()
	for i := 0; i < 3; i++ {
		d, err := New(Options{Home: t.TempDir(), Host: "127.0.0.1", Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
		_ = ws.recvJSON(t, 2*time.Second)

		// Concurrent Stop calls while WS client is attached must not race or leak.
		done := make(chan struct{}, 2)
		go func() { _ = d.Stop(); done <- struct{}{} }()
		go func() { _ = d.Stop(); done <- struct{}{} }()
		<-done
		<-done
		ws.Close()
	}
	time.Sleep(150 * time.Millisecond)
	after := runtime.NumGoroutine()
	if after > before+4 {
		t.Fatalf("goroutine leak after concurrent shutdowns: before=%d after=%d", before, after)
	}
}

func TestLifecycleAlertOnIsolatedTmuxWindowClose(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tmuxTmp, err := os.MkdirTemp("", "curia-tmux-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	sockName := fmt.Sprintf("curia-lc-%d", time.Now().UnixNano()%1000000)
	sessName := fmt.Sprintf("curia-lc-s-%d", time.Now().UnixNano()%100000)
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sockName, sessName)
		_ = os.RemoveAll(tmuxTmp)
	})

	client, err := tmuxcc.StartLocal(tmuxcc.LocalOptions{
		Session:         sessName,
		SocketName:      sockName,
		TmuxTmpDir:      tmuxTmp,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer func() {
		_ = client.Close()
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sockName, sessName)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	winID, err := client.SendCommand(ctx, `new-window -d -P -F "#{window_id}" -n "w-starting" "sleep 30"`)
	cancel()
	winID = strings.TrimSpace(winID)
	if err != nil || winID == "" {
		t.Fatalf("new-window: winID=%q err=%v", winID, err)
	}

	home := t.TempDir()
	reg := registry.New(home)
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["w-starting"] = registry.Worker{
			"status":     "STARTING",
			"started_at": time.Now().UTC().Format(time.RFC3339),
			"window":     winID,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	d := startTestDaemon(t, Options{
		Home:                   home,
		TmuxBridge:             client,
		LifecycleCheckInterval: 30 * time.Second, // prove %window-close wakes scheduler immediately!
	})

	ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
	defer ws.Close()
	_ = ws.recvJSON(t, 2*time.Second) // hello

	// Kill the worker's tmux window -> %window-close wakes lifecycle -> immediate urgent alert!
	killCtx, killCancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, err = client.SendCommand(killCtx, fmt.Sprintf("kill-window -t %s", tmuxcc.TmuxQuote(winID)))
	killCancel()
	if err != nil {
		t.Fatalf("kill-window: %v", err)
	}

	gotAlert := false
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, 2*time.Second)
		if ev["type"] == "lifecycle.window_vanished" {
			gotAlert = true
			break
		}
	}
	if !gotAlert {
		t.Fatal("expected immediate lifecycle.window_vanished event on /ws/events when STARTING worker's tmux window closed")
	}
}

func TestHostHeaderDNSRebindingRejection(t *testing.T) {
	d := startTestDaemon(t, Options{})

	// Disallowed Host headers MUST be rejected with 403 (DNS Rebinding protection).
	for _, badHost := range []string{"evil.example:17830", "evil.example", "127.0.0.1.evil.com:17830", "192.168.1.5:17830"} {
		req, err := http.NewRequest("GET", d.URL()+"/api/health", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = badHost
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("Host=%q: expected 403 Forbidden, got %d", badHost, resp.StatusCode)
		}
	}

	// Valid loopback Host headers MUST succeed.
	for _, goodHost := range []string{"127.0.0.1:17830", "localhost:17830", "[::1]:17830", "localhost"} {
		req, err := http.NewRequest("GET", d.URL()+"/api/health", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = goodHost
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Host=%q: expected 200 OK, got %d", goodHost, resp.StatusCode)
		}
	}
}

func TestFilesEndpointFIFONoBlockAndOpenRootSymlinkEscape(t *testing.T) {
	home := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("OUTSIDE_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	d := startTestDaemon(t, Options{Home: home})

	// 1. Named pipe (FIFO) inside home MUST immediately return 400 without blocking!
	fifoPath := filepath.Join(home, "test.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	for _, ep := range []string{"/api/files/content?path=test.fifo", "/api/files/image?path=test.fifo"} {
		t0 := time.Now()
		resp, raw := doHTTP(t, "GET", d.URL()+ep, d.Token, nil, nil)
		if time.Since(t0) > 1*time.Second {
			t.Fatalf("GET %s took too long (%v) on FIFO", ep, time.Since(t0))
		}
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET %s on FIFO: expected 400/403, got %d %s", ep, resp.StatusCode, string(raw))
		}
	}

	// 2. Symlink escaping allowed root MUST be rejected by os.OpenRoot with 403!
	escLink := filepath.Join(home, "escape.txt")
	if err := os.Symlink(outsideFile, escLink); err != nil {
		t.Fatal(err)
	}
	resp, _ := doHTTP(t, "GET", d.URL()+"/api/files/content?path=escape.txt", d.Token, nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for escaping symlink, got %d", resp.StatusCode)
	}

	// 3. In-root symlink to daemon.token MUST also be rejected with 403!
	tokLink := filepath.Join(home, "innocent.txt")
	if err := os.Symlink(filepath.Join(home, "daemon.token"), tokLink); err != nil {
		t.Fatal(err)
	}
	resp, _ = doHTTP(t, "GET", d.URL()+"/api/files/content?path=innocent.txt", d.Token, nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for in-root symlink to daemon.token, got %d", resp.StatusCode)
	}

	// 4. Out-of-root existing vs non-existent paths MUST both return 403 (zero existence oracle).
	for _, outPath := range []string{outsideFile, filepath.Join(outsideDir, "does-not-exist.txt")} {
		resp, _ = doHTTP(t, "GET", d.URL()+"/api/files/content?path="+url.QueryEscape(outPath), d.Token, nil, nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("out-of-root path %q: expected 403, got %d", outPath, resp.StatusCode)
		}
	}
}

func TestWSShellSlowClientDoesNotBlockSiblingOrKill(t *testing.T) {
	d := startTestDaemon(t, Options{})

	resp, raw := doHTTP(t, "POST", d.URL()+"/api/shells", d.Token, map[string]any{
		"cwd":   d.Home,
		"title": "burst-shell",
		"cols":  80,
		"rows":  24,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/shells: %d %s", resp.StatusCode, string(raw))
	}
	var created map[string]any
	_ = json.Unmarshal(raw, &created)
	shellID := created["shell"].(map[string]any)["id"].(string)

	// Slow client #1: connects, reads `ready`, then intentionally NEVER reads again.
	slowWS := dialTestWS(t, d.URL(), "/ws/shell/"+shellID+"?token="+url.QueryEscape(d.Token), nil)
	defer slowWS.Close()
	if m := slowWS.recvJSON(t, 3*time.Second); m["type"] != "ready" {
		t.Fatalf("slow client expected ready, got %+v", m)
	}

	// Fast client #2 on the SAME shell.
	fastWS := dialTestWS(t, d.URL(), "/ws/shell/"+shellID+"?token="+url.QueryEscape(d.Token), nil)
	defer fastWS.Close()
	if m := fastWS.recvJSON(t, 3*time.Second); m["type"] != "ready" {
		t.Fatalf("fast client expected ready, got %+v", m)
	}

	// Emit >2 MiB burst plus sentinel marker so slowWS overflows its bounded queue.
	cmd := "dd if=/dev/zero bs=65536 count=40 2>/dev/null | tr '\\0' 'A'; printf '\\nFAST_SIBLING_OK\\n'\n"
	if err := fastWS.sendFrame(OpBinary, []byte(cmd)); err != nil {
		t.Fatal(err)
	}

	var fastBuf bytes.Buffer
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !bytes.Contains(fastBuf.Bytes(), []byte("FAST_SIBLING_OK")) {
		op, p, err := fastWS.recvFrame(2 * time.Second)
		if err != nil {
			t.Fatalf("fast sibling recvFrame failed: %v", err)
		}
		if op == OpBinary {
			fastBuf.Write(p)
		}
	}
	if !bytes.Contains(fastBuf.Bytes(), []byte("FAST_SIBLING_OK")) {
		t.Fatalf("fast sibling never received sentinel marker while slow client stalled")
	}

	// Killing the shell via DELETE MUST succeed promptly (<2s) even with slow client attached.
	t0 := time.Now()
	resp, _ = doHTTP(t, "DELETE", d.URL()+"/api/shells/"+shellID, d.Token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/shells/%s: %d", shellID, resp.StatusCode)
	}
	if time.Since(t0) > 2*time.Second {
		t.Fatalf("DELETE shell stalled for %v due to slow client", time.Since(t0))
	}
}

func TestWSShellImmediateExitReadyBeforeSingleExit(t *testing.T) {
	d := startTestDaemon(t, Options{})

	// Spawn a shell directly that exits immediately with code 7.
	sh, err := d.Shells.Create(ptyhost.CreateShellOptions{
		CWD:   d.Home,
		Title: "fast-exit",
		Cols:  80,
		Rows:  24,
		Cmd:   []string{"/bin/sh", "-c", "printf 'EXIT_SOON\\n'; exit 7"},
	})
	if err != nil {
		t.Fatalf("Create shell: %v", err)
	}
	// Wait until the process has already exited to test the hardest race (already-dead shell).
	<-sh.PTY.Done()

	ws := dialTestWS(t, d.URL(), "/ws/shell/"+sh.ID+"?token="+url.QueryEscape(d.Token), nil)
	defer ws.Close()

	// Frame 1 MUST strictly be `ready`.
	first := ws.recvJSON(t, 2*time.Second)
	if first["type"] != "ready" {
		t.Fatalf("expected first frame to be ready, got %+v", first)
	}

	// Collect frames until `exit`, then wait 250ms to confirm ZERO duplicate `exit` frames arrive!
	exitCount := 0
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && exitCount == 0 {
		op, p, err := ws.recvFrame(1 * time.Second)
		if err != nil {
			t.Fatalf("recvFrame waiting for exit: %v", err)
		}
		if op == OpText {
			var m map[string]any
			if json.Unmarshal(p, &m) == nil && m["type"] == "exit" {
				exitCount++
			}
		}
	}
	if exitCount != 1 {
		t.Fatalf("expected exactly 1 exit frame after ready, got %d", exitCount)
	}
	// Ensure no duplicate exit arrives.
	if op, p, err := ws.recvFrame(250 * time.Millisecond); err == nil && op == OpText && strings.Contains(string(p), `"exit"`) {
		t.Fatalf("received duplicate exit frame: %q", string(p))
	}
}

func TestWSPTYForwardEscapeAndArrowKeysToTmuxPane(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tmuxTmp, err := os.MkdirTemp("", "curia-wskeys-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sockName := fmt.Sprintf("wk-%d", time.Now().UnixNano()%1000000)
	sessName := fmt.Sprintf("wk-%d", time.Now().UnixNano()%100000)
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sockName, sessName)
		_ = os.RemoveAll(tmuxTmp)
	})

	client, err := tmuxcc.StartLocal(tmuxcc.LocalOptions{
		Session:         sessName,
		SocketName:      sockName,
		TmuxTmpDir:      tmuxTmp,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer func() {
		_ = client.Close()
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sockName, sessName)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	panes, err := client.ListPanes(ctx)
	cancel()
	if err != nil || len(panes) == 0 {
		t.Fatalf("ListPanes: %v panes=%v", err, panes)
	}
	paneID := panes[0]

	d := startTestDaemon(t, Options{TmuxBridge: client})
	ws := dialTestWS(t, d.URL(), "/ws/pty/"+url.PathEscape(paneID)+"?token="+url.QueryEscape(d.Token)+"&cols=90&rows=28", nil)
	defer ws.Close()

	snap := ws.recvJSON(t, 4*time.Second)
	if snap["type"] != "snapshot" {
		t.Fatalf("expected initial snapshot, got %+v", snap)
	}

	// Respawn pane into raw echo mode and synchronize on READY before sending Escape/Arrow keys.
	respawnCtx, respawnCancel := context.WithTimeout(context.Background(), 3*time.Second)
	if _, err := client.SendCommand(respawnCtx, fmt.Sprintf("respawn-pane -k -t %s %s", tmuxcc.TmuxQuote(paneID), tmuxcc.TmuxQuote("stty raw -echo; printf READY; exec cat"))); err != nil {
		respawnCancel()
		t.Fatalf("respawn-pane raw echo: %v", err)
	}
	respawnCancel()

	var raw strings.Builder
	readyDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(readyDeadline) && !strings.Contains(raw.String(), "READY") {
		msg := ws.recvJSON(t, 3*time.Second)
		if msg["type"] == "output" {
			raw.WriteString(fmt.Sprint(msg["data"]))
		}
	}
	if !strings.Contains(raw.String(), "READY") {
		t.Fatalf("timed out waiting for raw echo READY; got %q", raw.String())
	}

	inputs := []string{"\x1b", "\x1b[A", "\x1bOA", "\x1b[B", "\x1b[Z", "END"}
	for _, seq := range inputs {
		if err := ws.sendJSON(map[string]any{"type": "input", "data": seq}); err != nil {
			t.Fatalf("sendJSON %q: %v", seq, err)
		}
	}

	wantSeq := "\x1b\x1b[A\x1bOA\x1b[B\x1b[ZEND"
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(raw.String(), wantSeq) {
			return
		}
		msg := ws.recvJSON(t, 3*time.Second)
		if msg["type"] == "output" {
			raw.WriteString(fmt.Sprint(msg["data"]))
		}
	}
	t.Fatalf("timed out waiting for /ws/pty Escape/Arrow bytes; got %x (%q), want substring %x", []byte(raw.String()), raw.String(), []byte(wantSeq))
}

func TestStateAndDecisionsIncludeAskedDoingAndTodoQueueItems(t *testing.T) {
	home := t.TempDir()
	// Pre-populate queue.md with the exact `curia queue add --asked` format under `## 待答`
	// plus a `## 待问` item and `## 搁置` / `## 记录` items.
	queueMD := `# 决策队列

## 记录

- #150 记录一条备忘

## 搁置

- #151 [curia] 以后再看的问题

## 待问（按优先级）

- #163 [worker-a] 是否开启自动清理？（高）

## 待答

- #162 [curia] 2026-12-30 已问：Workbench 右栏是否展示待答条目？

## 已处理

- #140 2026-12-29 旧决策（用户答：好的）
`
	if err := os.WriteFile(filepath.Join(home, "queue.md"), []byte(queueMD), 0o644); err != nil {
		t.Fatalf("write queue.md: %v", err)
	}

	// Also add another `--asked` item via queue.Store.AddQueueItem to verify CLI-produced format round-trips cleanly.
	qs := queue.NewStore(home)
	qs.LanguageOverride = "zh"
	added, err := qs.AddQueueItem("是否保留旧版兼容字段？", queue.AddQueueOptions{
		Worker:  "curia",
		Section: "doing",
		Today:   "2026-12-30",
	})
	if err != nil {
		t.Fatalf("AddQueueItem doing: %v", err)
	}
	if added.Num == nil {
		t.Fatalf("expected assigned number for added doing item")
	}

	d := startTestDaemon(t, Options{Home: home})

	resp, raw := doHTTP(t, "GET", d.URL()+"/api/state", d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/state: %d %s", resp.StatusCode, string(raw))
	}
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("unmarshal /api/state: %v", err)
	}

	qMap, ok := state["queue"].(map[string]any)
	if !ok {
		t.Fatalf("expected queue object in /api/state, got %T", state["queue"])
	}
	doingList, _ := qMap["doing"].([]any)
	todoList, _ := qMap["todo"].([]any)
	if len(doingList) != 2 || len(todoList) != 1 {
		t.Fatalf("expected queue.doing=2 and queue.todo=1, got doing=%d todo=%d (%s)", len(doingList), len(todoList), string(raw))
	}

	decs, ok := state["decisions"].([]any)
	if !ok {
		t.Fatalf("expected decisions array in /api/state, got %T", state["decisions"])
	}
	if len(decs) != 3 {
		t.Fatalf("expected 3 decisions (2 doing + 1 todo), got %d: %+v", len(decs), decs)
	}

	byNum := map[int]map[string]any{}
	for _, entry := range decs {
		m, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("decision entry is not object: %T", entry)
		}
		num := int(m["number"].(float64))
		byNum[num] = m
	}

	d162, ok := byNum[162]
	if !ok {
		t.Fatalf("expected #162 (doing/待答) in /api/state decisions, got %+v", decs)
	}
	if d162["section"] != "doing" {
		t.Fatalf("expected #162 section=doing, got %v", d162["section"])
	}
	if d162["status"] != "pending" {
		t.Fatalf("expected #162 status=pending, got %v", d162["status"])
	}
	if d162["asked_at"] != "2026-12-30" {
		t.Fatalf("expected #162 asked_at=2026-12-30, got %v", d162["asked_at"])
	}
	if d162["worker"] != "curia" {
		t.Fatalf("expected #162 worker=curia, got %v", d162["worker"])
	}
	if d162["question"] != "Workbench 右栏是否展示待答条目？" || d162["text"] != "Workbench 右栏是否展示待答条目？" {
		t.Fatalf("expected #162 question & text to match parsed body, got question=%q text=%q", d162["question"], d162["text"])
	}
	if _, ok := d162["details"].([]any); !ok {
		t.Fatalf("expected #162 details array, got %T", d162["details"])
	}
	if _, ok := d162["options"].([]any); !ok {
		t.Fatalf("expected #162 options array, got %T", d162["options"])
	}

	dAdded, ok := byNum[*added.Num]
	if !ok {
		t.Fatalf("expected CLI-added doing #%d in decisions, got %+v", *added.Num, decs)
	}
	if dAdded["section"] != "doing" || dAdded["asked_at"] != "2026-12-30" || dAdded["status"] != "pending" {
		t.Fatalf("unexpected CLI-added doing decision: %+v", dAdded)
	}

	d163, ok := byNum[163]
	if !ok {
		t.Fatalf("expected #163 (todo/待问) in decisions, got %+v", decs)
	}
	if d163["section"] != "todo" || d163["status"] != "pending" || d163["question"] != "是否开启自动清理？" {
		t.Fatalf("unexpected #163 decision: %+v", d163)
	}

	// Verify /api/decisions matches /api/state decisions
	resp2, raw2 := doHTTP(t, "GET", d.URL()+"/api/decisions", d.Token, nil, nil)
	if resp2.StatusCode != 200 {
		t.Fatalf("GET /api/decisions: %d %s", resp2.StatusCode, string(raw2))
	}
	var decResp map[string]any
	if err := json.Unmarshal(raw2, &decResp); err != nil {
		t.Fatalf("unmarshal /api/decisions: %v", err)
	}
	if got, _ := decResp["decisions"].([]any); len(got) != 3 {
		t.Fatalf("expected 3 items from /api/decisions, got %d", len(got))
	}

	// Answering #162 removes it from decisions and queue.doing
	resp3, raw3 := doHTTP(t, "POST", d.URL()+"/api/queue/162/decide", d.Token, map[string]any{"answer": "必须展示"}, nil)
	if resp3.StatusCode != 200 {
		t.Fatalf("POST /api/queue/162/decide: %d %s", resp3.StatusCode, string(raw3))
	}
	resp4, raw4 := doHTTP(t, "GET", d.URL()+"/api/state", d.Token, nil, nil)
	if resp4.StatusCode != 200 {
		t.Fatalf("GET /api/state after decide: %d %s", resp4.StatusCode, string(raw4))
	}
	var after map[string]any
	if err := json.Unmarshal(raw4, &after); err != nil {
		t.Fatalf("unmarshal /api/state after decide: %v", err)
	}
	if afterDecs, _ := after["decisions"].([]any); len(afterDecs) != 2 {
		t.Fatalf("expected 2 decisions after answering #162, got %d: %+v", len(afterDecs), afterDecs)
	}
}
