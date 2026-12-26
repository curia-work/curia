package tuiui

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// WSClient is a minimal RFC 6455 client used by thin TUI clients to subscribe to
// daemon `/ws/events` push streams with zero polling and zero external deps.
type WSClient struct {
	conn    net.Conn
	br      *bufio.Reader
	writeMu sync.Mutex
}

// DialWS connects to wsURL (e.g. "ws://127.0.0.1:17830/ws/events?token=...").
func DialWS(ctx context.Context, wsURL string, headers http.Header) (*WSClient, error) {
	u, err := url.Parse(wsURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&req, "Host: %s\r\n", host)
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&req, "Sec-WebSocket-Key: %s\r\n", key)
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vs := range headers {
		for _, v := range vs {
			fmt.Fprintf(&req, "%s: %s\r\n", k, v)
		}
	}
	req.WriteString("\r\n")

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(req.String())); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if !strings.Contains(statusLine, " 101 ") {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket upgrade failed: %s", strings.TrimSpace(statusLine))
	}
	acceptGot := ""
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if idx := strings.IndexByte(line, ':'); idx > 0 {
			if strings.EqualFold(strings.TrimSpace(line[:idx]), "Sec-WebSocket-Accept") {
				acceptGot = strings.TrimSpace(line[idx+1:])
			}
		}
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	want := base64.StdEncoding.EncodeToString(sum[:])
	if acceptGot != want {
		_ = conn.Close()
		return nil, errors.New("invalid Sec-WebSocket-Accept")
	}
	_ = conn.SetDeadline(time.Time{})
	return &WSClient{conn: conn, br: br}, nil
}

// Close closes the underlying WebSocket connection.
func (c *WSClient) Close() error {
	_ = c.SendFrame(0x8, nil)
	return c.conn.Close()
}

// SendFrame writes a masked client-to-server RFC 6455 frame.
func (c *WSClient) SendFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	n := len(payload)
	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	off := 2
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

	if _, err := c.conn.Write(hdr[:off]); err != nil {
		return err
	}
	if n > 0 {
		masked := make([]byte, n)
		for i := range payload {
			masked[i] = payload[i] ^ mask[i&3]
		}
		if _, err := c.conn.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

// ReadFrame reads the next server frame (handling Ping->Pong transparently).
func (c *WSClient) ReadFrame(timeout time.Duration) (byte, []byte, error) {
	for {
		if timeout > 0 {
			_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
		} else {
			_ = c.conn.SetReadDeadline(time.Time{})
		}
		var h2 [2]byte
		if _, err := io.ReadFull(c.br, h2[:]); err != nil {
			return 0, nil, err
		}
		opcode := h2[0] & 0x0F
		masked := (h2[1] & 0x80) != 0
		length := uint64(h2[1] & 0x7F)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		payload := make([]byte, int(length))
		if length > 0 {
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return 0, nil, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
			}
		}
		switch opcode {
		case 0x9: // Ping -> Pong
			_ = c.SendFrame(0xA, payload)
			continue
		case 0xA: // Pong
			continue
		case 0x8: // Close
			return 0x8, payload, io.EOF
		default:
			return opcode, payload, nil
		}
	}
}

// ReadJSON reads the next text frame and unmarshals JSON into a map.
func (c *WSClient) ReadJSON(timeout time.Duration) (map[string]any, error) {
	op, payload, err := c.ReadFrame(timeout)
	if err != nil {
		return nil, err
	}
	if op != 0x1 {
		return nil, fmt.Errorf("expected text frame, got opcode %#x", op)
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		return nil, err
	}
	return m, nil
}
