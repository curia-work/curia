package daemon

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	wsGUID            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	MaxWSMessageBytes = 1024 * 1024 // 1 MiB
	wsWriteTimeout    = 5 * time.Second

	OpContinuation byte = 0x0
	OpText         byte = 0x1
	OpBinary       byte = 0x2
	OpClose        byte = 0x8
	OpPing         byte = 0x9
	OpPong         byte = 0xA
)

var (
	ErrWSClosed   = errors.New("websocket closed")
	ErrWSTooLarge = errors.New("websocket message too large")
	ErrWSProtocol = errors.New("websocket protocol error")
)

// WSConn is a pure-Go RFC 6455 server WebSocket connection with TCP_NODELAY,
// automatic Ping->Pong replies, 1 MiB message limit (close 1009), and a
// non-blocking Abort() safe to call from tmux-cc reader goroutines.
type WSConn struct {
	conn    net.Conn
	br      *bufio.Reader
	writeMu sync.Mutex
	closed  atomic.Bool
}

// ComputeWSAccept computes the RFC 6455 Sec-WebSocket-Accept header value.
func ComputeWSAccept(key string) string {
	h := sha1.Sum([]byte(strings.TrimSpace(key) + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// UpgradeWebSocket performs an RFC 6455 server handshake over an http.ResponseWriter.
// Caller must already have validated Origin and Auth.
func UpgradeWebSocket(w http.ResponseWriter, r *http.Request) (*WSConn, error) {
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		writeJSONError(w, r, http.StatusBadRequest, "missing Sec-WebSocket-Key")
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		writeJSONError(w, r, http.StatusInternalServerError, "websocket hijack unsupported")
		return nil, errors.New("hijack unsupported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	accept := ComputeWSAccept(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	_ = conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	if _, err := conn.Write([]byte(resp)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})

	// Preserve any bytes already buffered in rw.Reader after the HTTP headers.
	var br *bufio.Reader
	if rw != nil && rw.Reader != nil && rw.Reader.Buffered() > 0 {
		br = rw.Reader
	} else {
		br = bufio.NewReaderSize(conn, 64*1024)
	}
	return &WSConn{
		conn: conn,
		br:   br,
	}, nil
}

// Closed reports whether the WebSocket has been closed or aborted.
func (ws *WSConn) Closed() bool {
	return ws.closed.Load()
}

// Abort immediately closes the underlying TCP socket WITHOUT acquiring writeMu,
// unblocking any blocked reader or slow writer without deadlocking callers.
func (ws *WSConn) Abort() {
	if ws.closed.Swap(true) {
		return
	}
	_ = ws.conn.Close()
}

// Close sends an RFC 6455 close frame (best-effort) and closes the socket.
func (ws *WSConn) Close(code uint16, reason string) {
	if ws.closed.Swap(true) {
		return
	}
	ws.writeMu.Lock()
	var payload []byte
	if code > 0 {
		payload = make([]byte, 2+len(reason))
		binary.BigEndian.PutUint16(payload[:2], code)
		copy(payload[2:], reason)
	}
	_ = ws.writeFrameLocked(OpClose, payload)
	ws.writeMu.Unlock()
	_ = ws.conn.Close()
}

// WriteText sends an unmasked server text frame (opcode 0x1).
func (ws *WSConn) WriteText(s string) error {
	return ws.WriteFrame(OpText, []byte(s))
}

// WriteJSON marshals v as UTF-8 JSON and sends a text frame (opcode 0x1).
func (ws *WSConn) WriteJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return ws.WriteFrame(OpText, b)
}

// WriteBinary sends an unmasked server binary frame (opcode 0x2).
func (ws *WSConn) WriteBinary(data []byte) error {
	return ws.WriteFrame(OpBinary, data)
}

// WritePong sends a Pong control frame (opcode 0xA).
func (ws *WSConn) WritePong(payload []byte) error {
	if len(payload) > 125 {
		payload = payload[:125]
	}
	return ws.WriteFrame(OpPong, payload)
}

// WriteFrame writes a single complete server-to-client WebSocket frame.
func (ws *WSConn) WriteFrame(opcode byte, payload []byte) error {
	if ws.closed.Load() {
		return ErrWSClosed
	}
	ws.writeMu.Lock()
	defer ws.writeMu.Unlock()
	if ws.closed.Load() {
		return ErrWSClosed
	}
	return ws.writeFrameLocked(opcode, payload)
}

func (ws *WSConn) writeFrameLocked(opcode byte, payload []byte) error {
	_ = ws.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	n := len(payload)
	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	hLen := 2
	switch {
	case n < 126:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hLen = 10
	}
	if _, err := ws.conn.Write(hdr[:hLen]); err != nil {
		ws.closed.Store(true)
		_ = ws.conn.Close()
		return ErrWSClosed
	}
	if n > 0 {
		if _, err := ws.conn.Write(payload); err != nil {
			ws.closed.Store(true)
			_ = ws.conn.Close()
			return ErrWSClosed
		}
	}
	return nil
}

// ReadMessage reads the next complete text (0x1) or binary (0x2) message, transparently
// replying to Ping (0x9) with Pong (0xA) and handling fragmented frames.
// If timeout > 0 and no data arrives before timeout, returns (0, nil, nil).
func (ws *WSConn) ReadMessage(timeout time.Duration) (byte, []byte, error) {
	if ws.closed.Load() {
		return 0, nil, ErrWSClosed
	}
	var (
		fragOp  byte
		fragBuf []byte
	)
	for {
		if timeout > 0 && fragOp == 0 {
			_ = ws.conn.SetReadDeadline(time.Now().Add(timeout))
		} else {
			_ = ws.conn.SetReadDeadline(time.Time{})
		}

		// Read byte 0 with idle timeout so an idle connection returns (0, nil, nil) cleanly.
		// Once byte 0 arrives, extend deadline and require byte 1 to avoid discarding a partial header byte.
		var h2 [2]byte
		b0, err := ws.br.ReadByte()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() && fragOp == 0 {
				return 0, nil, nil
			}
			ws.closed.Store(true)
			return 0, nil, ErrWSClosed
		}
		h2[0] = b0
		_ = ws.conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		b1, err := ws.br.ReadByte()
		if err != nil {
			ws.closed.Store(true)
			return 0, nil, ErrWSClosed
		}
		h2[1] = b1

		fin := (h2[0] & 0x80) != 0
		rsv := h2[0] & 0x70
		opcode := h2[0] & 0x0F
		masked := (h2[1] & 0x80) != 0
		length := uint64(h2[1] & 0x7F)

		if rsv != 0 || !masked {
			ws.Close(1002, "protocol error")
			return 0, nil, ErrWSProtocol
		}

		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(ws.br, ext[:]); err != nil {
				ws.closed.Store(true)
				return 0, nil, ErrWSClosed
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(ws.br, ext[:]); err != nil {
				ws.closed.Store(true)
				return 0, nil, ErrWSClosed
			}
			if ext[0]&0x80 != 0 {
				ws.Close(1002, "invalid frame length")
				return 0, nil, ErrWSProtocol
			}
			length = binary.BigEndian.Uint64(ext[:])
		}

		isControl := (opcode & 0x08) != 0
		if isControl {
			if !fin || length > 125 {
				ws.Close(1002, "invalid control frame")
				return 0, nil, ErrWSProtocol
			}
		}

		if length > MaxWSMessageBytes || uint64(len(fragBuf))+length > MaxWSMessageBytes {
			ws.Close(1009, "message too large")
			return 0, nil, ErrWSTooLarge
		}

		var maskKey [4]byte
		if _, err := io.ReadFull(ws.br, maskKey[:]); err != nil {
			ws.closed.Store(true)
			return 0, nil, ErrWSClosed
		}

		payload := make([]byte, int(length))
		if length > 0 {
			if _, err := io.ReadFull(ws.br, payload); err != nil {
				ws.closed.Store(true)
				return 0, nil, ErrWSClosed
			}
			for i := range payload {
				payload[i] ^= maskKey[i&3]
			}
		}

		switch opcode {
		case OpPing:
			_ = ws.WritePong(payload)
			continue
		case OpPong:
			continue
		case OpClose:
			ws.Close(1000, "")
			return 0, nil, ErrWSClosed
		case OpText, OpBinary:
			if fragOp != 0 {
				ws.Close(1002, "unexpected data frame during fragmentation")
				return 0, nil, ErrWSProtocol
			}
			if fin {
				return opcode, payload, nil
			}
			fragOp = opcode
			fragBuf = append(fragBuf[:0], payload...)
		case OpContinuation:
			if fragOp == 0 {
				ws.Close(1002, "unexpected continuation frame")
				return 0, nil, ErrWSProtocol
			}
			fragBuf = append(fragBuf, payload...)
			if fin {
				op := fragOp
				out := fragBuf
				fragOp = 0
				fragBuf = nil
				return op, out, nil
			}
		default:
			ws.Close(1002, fmt.Sprintf("unsupported opcode %d", opcode))
			return 0, nil, ErrWSProtocol
		}
	}
}
