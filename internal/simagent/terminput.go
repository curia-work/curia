package simagent

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type rawTTYHandle interface {
	Restore()
}

// InputEvent represents a decoded terminal keystroke, character, bracketed paste, or EOF.
type InputEvent struct {
	Kind  string // "key", "char", "paste", "eof"
	Value string
}

var (
	pasteStartSeq = []byte("\x1b[200~")
	pasteEndSeq   = []byte("\x1b[201~")
)

// TerminalInput reads non-blocking decoded keystrokes and bracketed pastes from a PTY or pipe.
type TerminalInput struct {
	in     io.Reader
	out    io.Writer
	inFile *os.File
	isTTY  bool
	rawTTY rawTTYHandle

	chunkCh chan []byte
	eof     bool

	buf      []byte
	events   []InputEvent
	inPaste  bool
	pasteBuf []byte

	closeOnce sync.Once
}

// NewTerminalInput creates a TerminalInput backed by in (defaults to os.Stdin) and out (defaults to os.Stdout).
func NewTerminalInput(in io.Reader, out io.Writer) *TerminalInput {
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	ti := &TerminalInput{
		in:      in,
		out:     out,
		chunkCh: make(chan []byte, 64),
	}
	if f, ok := in.(*os.File); ok && isTTYFile(f) {
		ti.inFile = f
		ti.isTTY = true
	}
	return ti
}

// Open switches a TTY into raw-input mode (keeping OPOST) with bracketed paste enabled,
// and starts the background byte reader.
func (ti *TerminalInput) Open() {
	if ti.isTTY && ti.inFile != nil {
		ti.rawTTY = enableRawTTY(ti.inFile, ti.out)
	}
	go func() {
		defer close(ti.chunkCh)
		tmp := make([]byte, 4096)
		for {
			n, err := ti.in.Read(tmp)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, tmp[:n])
				ti.chunkCh <- cp
			}
			if err != nil {
				return
			}
		}
	}()
}

// Close restores original terminal attributes if modified.
func (ti *TerminalInput) Close() {
	ti.closeOnce.Do(func() {
		if ti.rawTTY != nil {
			ti.rawTTY.Restore()
			ti.rawTTY = nil
		}
	})
}

// PushFront puts an already-read event back at the head of the queue.
func (ti *TerminalInput) PushFront(ev InputEvent) {
	ti.events = append([]InputEvent{ev}, ti.events...)
}

func (ti *TerminalInput) readMore(ctx context.Context, timeout time.Duration) bool {
	if ti.eof {
		return false
	}
	if timeout <= 0 {
		select {
		case chunk, ok := <-ti.chunkCh:
			if !ok {
				ti.eof = true
				return false
			}
			ti.buf = append(ti.buf, chunk...)
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case chunk, ok := <-ti.chunkCh:
		if !ok {
			ti.eof = true
			return false
		}
		ti.buf = append(ti.buf, chunk...)
		return true
	case <-timer.C:
		return false
	}
}

func (ti *TerminalInput) parseBuffer(ctx context.Context) {
	for len(ti.buf) > 0 {
		if ti.inPaste {
			endPos := bytes.Index(ti.buf, pasteEndSeq)
			if endPos >= 0 {
				ti.pasteBuf = append(ti.pasteBuf, ti.buf[:endPos]...)
				ti.buf = ti.buf[endPos+len(pasteEndSeq):]
				ti.inPaste = false
				rawText := string(ti.pasteBuf)
				ti.pasteBuf = ti.pasteBuf[:0]
				norm := strings.ReplaceAll(strings.ReplaceAll(rawText, "\r\n", "\n"), "\r", "\n")
				ti.events = append(ti.events, InputEvent{Kind: "paste", Value: norm})
				continue
			}
			keep := len(pasteEndSeq) - 1
			if len(ti.buf) > keep {
				ti.pasteBuf = append(ti.pasteBuf, ti.buf[:len(ti.buf)-keep]...)
				ti.buf = ti.buf[len(ti.buf)-keep:]
			}
			return
		}

		b0 := ti.buf[0]
		if b0 == 0x1B {
			if bytes.HasPrefix(ti.buf, pasteStartSeq) {
				ti.buf = ti.buf[len(pasteStartSeq):]
				ti.inPaste = true
				ti.pasteBuf = ti.pasteBuf[:0]
				continue
			}
			if len(ti.buf) < len(pasteStartSeq) && bytes.HasPrefix(pasteStartSeq, ti.buf) {
				if ti.readMore(ctx, 30*time.Millisecond) {
					continue
				}
			}
			if len(ti.buf) >= 3 && (ti.buf[1] == '[' || ti.buf[1] == 'O') {
				seq3 := string(ti.buf[:3])
				switch seq3 {
				case "\x1b[A", "\x1bOA":
					ti.buf = ti.buf[3:]
					ti.events = append(ti.events, InputEvent{Kind: "key", Value: "Up"})
					continue
				case "\x1b[B", "\x1bOB":
					ti.buf = ti.buf[3:]
					ti.events = append(ti.events, InputEvent{Kind: "key", Value: "Down"})
					continue
				case "\x1b[C", "\x1bOC":
					ti.buf = ti.buf[3:]
					ti.events = append(ti.events, InputEvent{Kind: "key", Value: "Right"})
					continue
				case "\x1b[D", "\x1bOD":
					ti.buf = ti.buf[3:]
					ti.events = append(ti.events, InputEvent{Kind: "key", Value: "Left"})
					continue
				}
				// Generic CSI sequence \x1b[...<final>
				j := 2
				for j < len(ti.buf) && !(ti.buf[j] >= 0x40 && ti.buf[j] <= 0x7E) {
					j++
				}
				if j < len(ti.buf) {
					ti.buf = ti.buf[j+1:]
					continue
				}
				if ti.readMore(ctx, 20*time.Millisecond) {
					continue
				}
			}
			if len(ti.buf) == 1 {
				if ti.readMore(ctx, 30*time.Millisecond) {
					continue
				}
			}
			ti.buf = ti.buf[1:]
			ti.events = append(ti.events, InputEvent{Kind: "key", Value: "Escape"})
			continue
		}

		if b0 == 0x0D || b0 == 0x0A {
			ti.buf = ti.buf[1:]
			if b0 == 0x0D && len(ti.buf) > 0 && ti.buf[0] == '\n' {
				ti.buf = ti.buf[1:]
			}
			ti.events = append(ti.events, InputEvent{Kind: "key", Value: "Enter"})
			continue
		}
		if b0 == 0x03 {
			ti.buf = ti.buf[1:]
			ti.events = append(ti.events, InputEvent{Kind: "key", Value: "C-c"})
			continue
		}
		if b0 == 0x04 {
			ti.buf = ti.buf[1:]
			ti.events = append(ti.events, InputEvent{Kind: "key", Value: "C-d"})
			continue
		}
		if b0 == 0x7F || b0 == 0x08 {
			ti.buf = ti.buf[1:]
			ti.events = append(ti.events, InputEvent{Kind: "key", Value: "Backspace"})
			continue
		}
		if b0 == 0x09 {
			ti.buf = ti.buf[1:]
			ti.events = append(ti.events, InputEvent{Kind: "key", Value: "Tab"})
			continue
		}
		if b0 < 0x80 {
			ti.buf = ti.buf[1:]
			ti.events = append(ti.events, InputEvent{Kind: "char", Value: string(rune(b0))})
			continue
		}

		// Decode one UTF-8 rune
		need := 2
		if (b0 & 0xF0) == 0xE0 {
			need = 3
		} else if (b0 & 0xF8) == 0xF0 {
			need = 4
		}
		if len(ti.buf) < need {
			if ti.readMore(ctx, 20*time.Millisecond) {
				continue
			}
			ti.buf = ti.buf[1:]
			continue
		}
		r, sz := utf8.DecodeRune(ti.buf)
		ti.buf = ti.buf[sz:]
		ti.events = append(ti.events, InputEvent{Kind: "char", Value: string(r)})
	}
}

// ReadEvent returns the next decoded InputEvent, or (ev, false) on timeout/cancel.
func (ti *TerminalInput) ReadEvent(ctx context.Context, timeout time.Duration) (InputEvent, bool) {
	ti.parseBuffer(ctx)
	if len(ti.events) > 0 {
		ev := ti.events[0]
		ti.events = ti.events[1:]
		return ev, true
	}
	if ti.eof {
		if ti.inPaste && len(ti.pasteBuf) > 0 {
			rawText := string(ti.pasteBuf)
			ti.pasteBuf = ti.pasteBuf[:0]
			ti.inPaste = false
			norm := strings.ReplaceAll(strings.ReplaceAll(rawText, "\r\n", "\n"), "\r", "\n")
			return InputEvent{Kind: "paste", Value: norm}, true
		}
		return InputEvent{Kind: "eof"}, true
	}

	deadline := time.Now().Add(timeout)
	for {
		if ctx.Err() != nil {
			return InputEvent{}, false
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return InputEvent{}, false
		}
		step := rem
		if step > 150*time.Millisecond {
			step = 150 * time.Millisecond
		}
		ti.readMore(ctx, step)
		ti.parseBuffer(ctx)
		if len(ti.events) > 0 {
			ev := ti.events[0]
			ti.events = ti.events[1:]
			return ev, true
		}
		if ti.eof {
			if ti.inPaste && len(ti.pasteBuf) > 0 {
				rawText := string(ti.pasteBuf)
				ti.pasteBuf = ti.pasteBuf[:0]
				ti.inPaste = false
				norm := strings.ReplaceAll(strings.ReplaceAll(rawText, "\r\n", "\n"), "\r", "\n")
				return InputEvent{Kind: "paste", Value: norm}, true
			}
			return InputEvent{Kind: "eof"}, true
		}
	}
}
