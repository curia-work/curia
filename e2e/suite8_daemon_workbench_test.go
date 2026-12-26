package e2e

import (
	"bufio"
	"bytes"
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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/simagent"
)

// TestSuite8DaemonHTTPWSAndWorkbenchSecurity verifies the real compiled `curia daemon`
// subprocess (HTTP/WS v1 + embedded Workbench UI) with zero Python:
// - Bearer AuthToken (401) & StrictSameOrigin / Host DNS-Rebinding protection (403)
// - Embedded Workbench UI (`/`) & `/api/v1/workbench/*` security
// - `POST /api/sessions/spawn` + `POST /api/sessions/:n/control` (`brief_path` 403/400 protection, shelve/wake/close)
// - `/ws/shell/:id` interactive PTY over real RFC 6455 WebSocket
// - `memory` / `insights` / `history` / `usage` / `plugins` endpoints
func TestSuite8DaemonHTTPWSAndWorkbenchSecurity(t *testing.T) {
	t.Parallel()
	requireTmux(t)
	env := NewTestEnv(t)

	// Seed history, memory & lesson data before starting daemon so memory/insights/history return real records.
	env.RunCuriaExpectOK("Implemented cache layer with benchmark results.\n", nil,
		"archive", "cache-audit", "--subagent",
		"--summary", "Audited cache hit ratio",
		"--task", "Audit cache layer",
		"--tags", "perf,cache",
		"--dir", env.WorkDir,
	)
	env.RunCuriaExpectOK("", nil, "lesson", "rule", "Always run race detector", "Add -race to CI")

	// Start REAL compiled `curia daemon run --port 0` subprocess (embedded Workbench + UDS enabled!).
	baseURL, token, stopDaemon := env.StartDaemonProcess()
	defer stopDaemon()

	client := &http.Client{Timeout: 8 * time.Second}
	doReq := func(method, path string, headers map[string]string, body any) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			reader = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, baseURL+path, reader)
		if err != nil {
			t.Fatalf("new request %s %s: %v", method, path, err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			if strings.EqualFold(k, "Host") {
				req.Host = v
			} else {
				req.Header.Set(k, v)
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("HTTP %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	authHdr := map[string]string{
		"Authorization": "Bearer " + token,
		"Origin":        baseURL,
	}

	// 1. Public health & embedded Workbench HTML UI (`GET /`).
	if code, body := doReq("GET", "/api/health", nil, nil); code != 200 || !strings.Contains(string(body), `"v1"`) {
		t.Fatalf("GET /api/health -> %d %s", code, string(body))
	}
	if code, body := doReq("GET", "/", nil, nil); code != 200 || !strings.Contains(strings.ToLower(string(body)), "<html") {
		t.Fatalf("GET / embedded workbench UI -> %d (len=%d)", code, len(body))
	}

	// 2. Bearer AuthToken (401) & StrictSameOrigin / Host (403) security checks!
	if code, _ := doReq("GET", "/api/state", nil, nil); code != 401 {
		t.Fatalf("expected 401 for unauthenticated /api/state, got %d", code)
	}
	if code, _ := doReq("GET", "/api/state", map[string]string{"Authorization": "Bearer wrong-tok"}, nil); code != 401 {
		t.Fatalf("expected 401 for bad bearer token on /api/state, got %d", code)
	}
	if code, _ := doReq("GET", "/api/state", map[string]string{
		"Authorization": "Bearer " + token,
		"Origin":        "https://evil.example.com",
	}, nil); code != 403 {
		t.Fatalf("expected 403 for forbidden Origin on /api/state, got %d", code)
	}
	if code, _ := doReq("GET", "/api/health", map[string]string{"Host": "evil.example.com"}, nil); code != 403 {
		t.Fatalf("expected 403 for DNS rebinding Host header, got %d", code)
	}

	// Embedded Workbench `/api/v1/workbench/servers` MUST enforce Bearer AuthToken (401) + StrictSameOrigin (403)!
	if code, _ := doReq("GET", "/api/v1/workbench/servers", nil, nil); code != 401 {
		t.Fatalf("expected 401 for unauthenticated /api/v1/workbench/servers, got %d", code)
	}
	if code, _ := doReq("GET", "/api/v1/workbench/servers", map[string]string{
		"Authorization": "Bearer " + token,
		"Origin":        "http://127.0.0.1:9999", // different port violates StrictSameOrigin!
	}, nil); code != 403 {
		t.Fatalf("expected 403 for cross-port Origin on StrictSameOrigin workbench, got %d", code)
	}
	if code, body := doReq("GET", "/api/v1/workbench/servers", authHdr, nil); code != 200 {
		t.Fatalf("expected 200 for same-origin authenticated /api/v1/workbench/servers, got %d: %s", code, string(body))
	}

	// 3. `POST /api/sessions/spawn` + `POST /api/sessions/:n/control` + `brief_path` 403/400 protection!
	const workerName = "d-w1"
	const sessionID = "d-w1-sid-001"
	nonInter := false
	env.WriteScenarioFile(workerName, simagent.ScenarioScript{
		Name:           "suite8-daemon-spawn",
		SessionID:      sessionID,
		NonInteractive: &nonInter,
		Steps: []simagent.ScenarioStep{
			{Action: "user_message", Text: "Daemon spawned task"},
			{Action: "assistant_markdown", Text: "Daemon task completed.", InputTokens: 1200, OutputTokens: 300},
			{Action: "report", ReportType: "DONE", DID: "daemon worker finished", Result: "ok"},
			{Action: "render_idle"},
		},
	})

	spawnCode, spawnRaw := doReq("POST", "/api/sessions/spawn", authHdr, map[string]any{
		"name":    workerName,
		"engine":  "claude",
		"dir":     env.WorkDir,
		"task":    "Daemon spawned task",
		"no_wait": true,
	})
	if spawnCode != 201 {
		t.Fatalf("POST /api/sessions/spawn -> %d: %s", spawnCode, string(spawnRaw))
	}
	env.WaitUntil(8*time.Second, "daemon-spawned worker records session & DONE", func() bool {
		w := env.ReadRegistry().Workers[workerName]
		return w != nil && w.String("session") == sessionID && w.String("status") == "DONE"
	})

	// Shelve via `/api/sessions/d-w1/control`.
	if code, raw := doReq("POST", "/api/sessions/"+workerName+"/control", authHdr, map[string]any{
		"action": "shelve",
		"note":   "paused via daemon API",
	}); code != 200 {
		t.Fatalf("control shelve -> %d: %s", code, string(raw))
	}

	// `brief_path` security tests:
	// 3a. Out-of-root path (`/etc/passwd`) -> 403 Forbidden!
	if code, raw := doReq("POST", "/api/sessions/"+workerName+"/control", authHdr, map[string]any{
		"action":     "wake",
		"brief":      true,
		"brief_path": "/etc/passwd",
		"no_wait":    true,
	}); code != 403 {
		t.Fatalf("expected 403 for out-of-root brief_path=/etc/passwd, got %d: %s", code, string(raw))
	}

	// 3b. Symlink escape inside `$CURIA_HOME/briefs/` pointing to `/etc/passwd` -> 403 Forbidden!
	briefsDir := filepath.Join(env.CuriaHome, "briefs")
	if err := os.MkdirAll(briefsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	evilLink := filepath.Join(briefsDir, "escape-link.md")
	_ = os.Symlink("/etc/passwd", evilLink)
	if code, raw := doReq("POST", "/api/sessions/"+workerName+"/control", authHdr, map[string]any{
		"action":     "wake",
		"brief":      true,
		"brief_path": evilLink,
		"no_wait":    true,
	}); code != 403 {
		t.Fatalf("expected 403 for symlink escape brief_path, got %d: %s", code, string(raw))
	}

	// 3c. Empty regular file inside `$CURIA_HOME/briefs/` -> 400 Bad Request!
	emptyBrief := filepath.Join(briefsDir, "empty.md")
	if err := os.WriteFile(emptyBrief, []byte("   \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, raw := doReq("POST", "/api/sessions/"+workerName+"/control", authHdr, map[string]any{
		"action":     "wake",
		"brief":      true,
		"brief_path": emptyBrief,
		"no_wait":    true,
	}); code != 400 {
		t.Fatalf("expected 400 for empty brief_path, got %d: %s", code, string(raw))
	}

	// 3d. Valid brief inside `$CURIA_HOME/briefs/` -> 200 OK!
	validBrief := filepath.Join(briefsDir, "handoff-ok.md")
	if err := os.WriteFile(validBrief, []byte("# Handoff\nContinue work from clean brief.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, raw := doReq("POST", "/api/sessions/"+workerName+"/control", authHdr, map[string]any{
		"action":     "wake",
		"brief":      true,
		"brief_path": validBrief,
		"no_wait":    true,
	}); code != 200 {
		t.Fatalf("expected 200 for valid brief_path wake, got %d: %s", code, string(raw))
	}

	// Close worker via control API.
	if code, raw := doReq("POST", "/api/sessions/"+workerName+"/control", authHdr, map[string]any{
		"action": "close",
		"force":  true,
	}); code != 200 {
		t.Fatalf("control close -> %d: %s", code, string(raw))
	}

	// 4. `/ws/shell/:id` interactive PTY roundtrip over real RFC 6455 WebSocket!
	shCode, shRaw := doReq("POST", "/api/shells", authHdr, map[string]any{
		"title": "e2e-pty",
		"cwd":   env.WorkDir,
		"cols":  80,
		"rows":  24,
	})
	if shCode != 201 {
		t.Fatalf("POST /api/shells -> %d: %s", shCode, string(shRaw))
	}
	var shResp struct {
		Shell struct {
			ID string `json:"id"`
		} `json:"shell"`
	}
	if err := json.Unmarshal(shRaw, &shResp); err != nil || shResp.Shell.ID == "" {
		t.Fatalf("invalid POST /api/shells response: %s", string(shRaw))
	}
	shellID := shResp.Shell.ID

	wsConn, wsReader := dialRawWS(t, baseURL, "/ws/shell/"+shellID+"?token="+url.QueryEscape(token))
	defer wsConn.Close()

	// Expect `ready` JSON frame first.
	op, firstPayload := readWSFrame(t, wsConn, wsReader, 4*time.Second)
	if op != 1 || !strings.Contains(string(firstPayload), `"ready"`) {
		t.Fatalf("expected ready text frame from /ws/shell, got op=%d payload=%q", op, string(firstPayload))
	}

	// Send shell command over WebSocket JSON input frame & verify PTY echoes our marker!
	inputMsg, _ := json.Marshal(map[string]any{
		"type": "input",
		"data": "echo CURIA_WS_PTY_VERIFIED\n",
	})
	writeWSMaskedText(t, wsConn, inputMsg)

	var ptyOut bytes.Buffer
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		fop, data := readWSFrame(t, wsConn, wsReader, time.Until(deadline))
		if fop == 2 || fop == 1 {
			ptyOut.Write(data)
			if strings.Contains(ptyOut.String(), "CURIA_WS_PTY_VERIFIED") {
				break
			}
		}
	}
	if !strings.Contains(ptyOut.String(), "CURIA_WS_PTY_VERIFIED") {
		t.Fatalf("expected CURIA_WS_PTY_VERIFIED from /ws/shell PTY, got:\n%s", ptyOut.String())
	}
	if code, raw := doReq("DELETE", "/api/shells/"+shellID, authHdr, nil); code != 200 {
		t.Fatalf("DELETE /api/shells/%s -> %d: %s", shellID, code, string(raw))
	}

	// 5. Verify `memory`, `insights`, `history`, `usage`/`cost`, and `plugins` endpoints!
	if code, raw := doReq("GET", "/api/memory?q=cache", authHdr, nil); code != 200 || !strings.Contains(string(raw), "items") {
		t.Fatalf("GET /api/memory -> %d: %s", code, string(raw))
	}
	if code, raw := doReq("POST", "/api/memory/brief", authHdr, map[string]any{
		"project_dir": env.WorkDir,
		"prompt":      "cache hit ratio",
		"top_k":       5,
	}); code != 200 {
		t.Fatalf("POST /api/memory/brief -> %d: %s", code, string(raw))
	}
	if code, raw := doReq("GET", "/api/insights?refresh=1", authHdr, nil); code != 200 {
		t.Fatalf("GET /api/insights -> %d: %s", code, string(raw))
	}
	if code, raw := doReq("GET", "/api/plugins", authHdr, nil); code != 200 ||
		!strings.Contains(string(raw), `"claude"`) || !strings.Contains(string(raw), `"agy"`) {
		t.Fatalf("GET /api/plugins -> %d: %s", code, string(raw))
	}
	if code, raw := doReq("GET", "/api/state?full=1", authHdr, nil); code != 200 ||
		!strings.Contains(string(raw), `"cost"`) || !strings.Contains(string(raw), `"cost_today"`) {
		t.Fatalf("GET /api/state?full=1 missing cost/usage summary -> %d: %s", code, string(raw))
	}
	// Also verify archived history record via `curia history search` over the same state home.
	histOut := env.RunCuriaExpectOK("", nil, "history", "search", "cache")
	if !strings.Contains(histOut, "Audited cache hit ratio") {
		t.Fatalf("expected archived history in `curia history search`, got:\n%s", histOut)
	}
}

// ---------- Minimal RFC 6455 WebSocket Client Helpers (Zero External Deps) ----------

func dialRawWS(t *testing.T, baseURL, path string) (net.Conn, *bufio.Reader) {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse baseURL: %v", err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 4*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", u.Host, err)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nOrigin: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, baseURL, wsKey)
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		t.Fatalf("write WS handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		_ = conn.Close()
		t.Fatalf("WS handshake failed: status=%q err=%v", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			t.Fatalf("WS read header: %v", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	return conn, br
}

func writeWSMaskedText(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	var frame bytes.Buffer
	frame.WriteByte(0x81) // FIN + Text
	n := len(payload)
	switch {
	case n < 126:
		frame.WriteByte(0x80 | byte(n))
	case n < 65536:
		frame.WriteByte(0x80 | 126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		frame.Write(ext[:])
	default:
		frame.WriteByte(0x80 | 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		frame.Write(ext[:])
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	frame.Write(mask[:])
	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i%4]
	}
	frame.Write(masked)
	if _, err := conn.Write(frame.Bytes()); err != nil {
		t.Fatalf("write WS frame: %v", err)
	}
}

func readWSFrame(t *testing.T, conn net.Conn, br *bufio.Reader, timeout time.Duration) (byte, []byte) {
	t.Helper()
	if timeout <= 0 {
		timeout = 100 * time.Millisecond
	}
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read WS frame header: %v", err)
	}
	opcode := hdr[0] & 0x0f
	length := int64(hdr[1] & 0x7f)
	if length == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read WS ext16: %v", err)
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	} else if length == 127 {
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read WS ext64: %v", err)
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(br, data); err != nil {
		t.Fatalf("read WS payload (%d bytes): %v", length, err)
	}
	return opcode, data
}
