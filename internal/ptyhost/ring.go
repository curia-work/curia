package ptyhost

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/curia-work/curia/internal/util"
)

const (
	DefaultCols      = 120
	DefaultRows      = 36
	DefaultRingBytes = 512 * 1024 // 512 KiB raw PTY scrollback ring
	MaxChunkBytes    = 64 * 1024  // 64 KiB max WS/PTY output frame chunk
	MaxPumpBufBytes  = 2 * 1024 * 1024
	DefaultMaxShells = 32
)

var (
	terminalModeRe   = regexp.MustCompile(`\x1b(?:\[\?([0-9;]+)([hl])|(\[!p)|c)`)
	trailingIncEscRe = regexp.MustCompile(`\x1b(?:\[[\?!0-9;]*)?$`)
)

// CursorState describes terminal cursor visibility and screen dimensions matching daemon-http-ws-v1.
type CursorState struct {
	Visible     bool `json:"visible"`
	CursorFlag  int  `json:"cursor_flag"`
	X           int  `json:"x"`
	Y           int  `json:"y"`
	AlternateOn bool `json:"alternate_on"`
	PaneWidth   int  `json:"pane_width"`
	PaneHeight  int  `json:"pane_height"`
}

// StripANSI removes ANSI CSI/OSC/single ESC sequences from terminal output.
func StripANSI(text string) string {
	return util.StripANSI(text)
}

// RenderPlainLines converts raw PTY output into clean lines handling \r, \n, and backspace.
func RenderPlainLines(rawText string) []string {
	cleaned := StripANSI(rawText)
	var lines []string
	var cur []rune
	pos := 0
	for _, ch := range cleaned {
		switch ch {
		case '\n':
			lines = append(lines, strings.TrimRight(string(cur), " \t"))
			cur = cur[:0]
			pos = 0
		case '\r':
			pos = 0
		case '\x08':
			if pos > 0 {
				pos--
			}
		case '\x07':
			continue
		default:
			if pos < len(cur) {
				cur[pos] = ch
			} else {
				cur = append(cur, ch)
			}
			pos++
		}
	}
	if len(cur) > 0 {
		lines = append(lines, strings.TrimRight(string(cur), " \t"))
	}
	return lines
}

// RingBuffer is a thread-safe bounded raw byte scrollback ring that also tracks
// DECTCEM cursor visibility (?25h/?25l) and alternate screen mode (?1049h/?1049l).
type RingBuffer struct {
	mu          sync.Mutex
	maxBytes    int
	buf         []byte
	escCarry    []byte
	cursorVis   bool
	alternateOn bool
	cols        int
	rows        int
}

// NewRingBuffer creates a RingBuffer with maxBytes capacity (default 512 KiB).
func NewRingBuffer(maxBytes, cols, rows int) *RingBuffer {
	if maxBytes <= 0 {
		maxBytes = DefaultRingBytes
	}
	if cols <= 0 {
		cols = DefaultCols
	}
	if rows <= 0 {
		rows = DefaultRows
	}
	return &RingBuffer{
		maxBytes:  maxBytes,
		cursorVis: true,
		cols:      cols,
		rows:      rows,
	}
}

// Append appends raw PTY bytes into the bounded ring and updates terminal mode state.
func (r *RingBuffer) Append(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	r.updateModesLocked(chunk)
	r.buf = append(r.buf, chunk...)
	if len(r.buf) > r.maxBytes {
		excess := len(r.buf) - r.maxBytes
		// Advance past any UTF-8 continuation bytes (10xxxxxx) so ring starts on a clean rune boundary.
		for excess < len(r.buf) && (r.buf[excess]&0xC0) == 0x80 {
			excess++
		}
		copy(r.buf, r.buf[excess:])
		r.buf = r.buf[:len(r.buf)-excess]
	}
}

func (r *RingBuffer) updateModesLocked(chunk []byte) {
	scan := chunk
	if len(r.escCarry) > 0 {
		scan = make([]byte, len(r.escCarry)+len(chunk))
		copy(scan, r.escCarry)
		copy(scan[len(r.escCarry):], chunk)
		r.escCarry = nil
	}
	matches := terminalModeRe.FindAllSubmatch(scan, -1)
	for _, m := range matches {
		if len(m[3]) > 0 || bytes.Equal(m[0], []byte("\x1bc")) {
			// Full / soft reset
			r.cursorVis = true
			r.alternateOn = false
			continue
		}
		params := string(m[1])
		op := string(m[2])
		enabled := op == "h"
		for _, tok := range strings.Split(params, ";") {
			code, err := strconv.Atoi(tok)
			if err != nil {
				continue
			}
			switch code {
			case 25:
				r.cursorVis = enabled
			case 47, 1047, 1049:
				r.alternateOn = enabled
			}
		}
	}
	if loc := trailingIncEscRe.FindIndex(scan); loc != nil && loc[1] == len(scan) && loc[1] > loc[0] {
		tail := scan[loc[0]:loc[1]]
		if len(tail) <= 32 {
			r.escCarry = append([]byte(nil), tail...)
		}
	}
}

// SetSize records updated terminal dimensions.
func (r *RingBuffer) SetSize(cols, rows int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cols > 0 {
		r.cols = cols
	}
	if rows > 0 {
		r.rows = rows
	}
}

// Snapshot returns a copy of all currently buffered raw PTY bytes.
func (r *RingBuffer) Snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) == 0 {
		return nil
	}
	out := make([]byte, len(r.buf))
	copy(out, r.buf)
	return out
}

// CursorState returns the tracked terminal cursor/mode snapshot.
func (r *RingBuffer) CursorState() CursorState {
	r.mu.Lock()
	defer r.mu.Unlock()
	flag := 0
	if r.cursorVis {
		flag = 1
	}
	return CursorState{
		Visible:     r.cursorVis,
		CursorFlag:  flag,
		X:           0,
		Y:           0,
		AlternateOn: r.alternateOn,
		PaneWidth:   r.cols,
		PaneHeight:  r.rows,
	}
}

// CaptureScreen renders ANSI-stripped plain text and returns the last `lines` lines.
func (r *RingBuffer) CaptureScreen(lines int) string {
	raw := r.Snapshot()
	if len(raw) == 0 {
		return ""
	}
	plain := RenderPlainLines(string(raw))
	if lines > 0 && len(plain) > lines {
		plain = plain[len(plain)-lines:]
	}
	return strings.Join(plain, "\n")
}
