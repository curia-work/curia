package tmuxcc

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	// ReadChunkBytes is the 64 KiB read buffer size for high-throughput %output streams.
	ReadChunkBytes = 64 * 1024
	// RawHexChunkBytes is the max byte count per `send-keys -H` command.
	RawHexChunkBytes = 256
	// BufChunkSize is the max byte/char chunk size per `set-buffer` command.
	BufChunkSize = 4096
)

var (
	dcsStartPrefix = []byte("\x1bP1000p")
	dcsEndSuffix   = []byte("\x1b\\")

	beginRe = regexp.MustCompile(`^%begin\s+(\d+)\s+(\d+)\s+(\d+)\s*$`)
	endRe   = regexp.MustCompile(`^%end\s+(\d+)\s+(\d+)\s+(\d+)\s*$`)
	errorRe = regexp.MustCompile(`^%error\s+(\d+)\s+(\d+)\s+(\d+)\s*$`)
)

// Event represents an asynchronous tmux Control Mode notification (%output, %window-add, etc.).
type Event struct {
	Type          string
	PaneID        string
	WindowID      string
	WindowIndex   string
	SessionID     string
	Name          string
	Layout        string
	VisibleLayout string
	Flags         string
	Value         string
	Reason        string
	Buffer        string
	Raw           string
	Data          []byte
	AgeMs         *int
}

// Response represents a completed %begin ... %end/%error command response frame.
type Response struct {
	OK        bool
	Output    string
	Timestamp int64
	Number    int64
	Flags     int64
}

// ParsedItem is emitted by Parser.FeedLine. Exactly one of Response or Event is non-nil.
type ParsedItem struct {
	Response *Response
	Event    *Event
}

// DecodeTmuxOctal decodes tmux %output / %extended-output octal-escaped payloads to raw bytes.
// Handles 3-digit octal escapes (\012, \033, \134, \344\270\255) and literal \\ while
// preserving raw UTF-8 byte sequences emitted under `tmux -u`.
func DecodeTmuxOctal(raw []byte) []byte {
	if !bytes.ContainsRune(raw, '\\') {
		out := make([]byte, len(raw))
		copy(out, raw)
		return out
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) {
			out = append(out, raw[i])
			continue
		}
		if raw[i+1] == '\\' {
			out = append(out, '\\')
			i++
			continue
		}
		if i+3 < len(raw) && isOctalDigit(raw[i+1]) && isOctalDigit(raw[i+2]) && isOctalDigit(raw[i+3]) {
			v := (raw[i+1]-'0')*64 + (raw[i+2]-'0')*8 + (raw[i+3] - '0')
			out = append(out, v)
			i += 3
			continue
		}
		out = append(out, raw[i])
	}
	return out
}

func isOctalDigit(b byte) bool {
	return b >= '0' && b <= '7'
}

// TmuxQuote quotes an arbitrary UTF-8 string for tmux's double-quoted command parser.
func TmuxQuote(text string) string {
	var b strings.Builder
	b.Grow(len(text) + 2)
	b.WriteByte('"')
	for _, r := range text {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '$':
			b.WriteString(`\$`)
		case '~':
			// Prevent tmux from expanding leading ~/~user even inside double quotes.
			b.WriteString(`\176`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\%03o`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// ValidateControlCommand validates a single control-mode command to prevent FIFO desynchronization.
// Rejects empty lines, embedded newlines, leading `#` comments, and unquoted `;` separators.
func ValidateControlCommand(cmd string) error {
	if cmd == "" {
		return errors.New("tmux command must not be empty")
	}
	if strings.ContainsAny(cmd, "\r\n") {
		return errors.New("tmux control command must be a single line")
	}
	if strings.HasPrefix(cmd, "#") {
		return errors.New("tmux control command must not start with '#' comment")
	}
	inSingle := false
	inDouble := false
	braceDepth := 0
	escaped := false
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if braceDepth > 0 {
			if ch == '{' {
				braceDepth++
			} else if ch == '}' {
				braceDepth--
			}
			continue
		}
		switch ch {
		case '\\':
			escaped = true
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '{':
			braceDepth++
		case ';':
			return errors.New("tmux control command must not contain unquoted ';' command separator")
		}
	}
	return nil
}

func stripLineDecorations(rawLine []byte) []byte {
	line := bytes.TrimRight(rawLine, "\r\n")
	line = bytes.TrimPrefix(line, dcsStartPrefix)
	line = bytes.TrimSuffix(line, dcsEndSuffix)
	return line
}

// ParseAsyncNotification parses a single tmux Control Mode asynchronous `%...` line.
func ParseAsyncNotification(rawLine []byte) *Event {
	line := stripLineDecorations(rawLine)
	if !bytes.HasPrefix(line, []byte("%")) {
		return nil
	}

	if bytes.HasPrefix(line, []byte("%output ")) {
		rest := line[len("%output "):]
		sep := bytes.IndexByte(rest, ' ')
		if sep <= 0 {
			return nil
		}
		paneID := string(rest[:sep])
		payload := DecodeTmuxOctal(rest[sep+1:])
		return &Event{
			Type:   "output",
			PaneID: paneID,
			Data:   payload,
		}
	}

	if bytes.HasPrefix(line, []byte("%extended-output ")) {
		rest := line[len("%extended-output "):]
		colon := bytes.Index(rest, []byte(" : "))
		if colon < 0 {
			return nil
		}
		meta := strings.Fields(string(rest[:colon]))
		if len(meta) == 0 {
			return nil
		}
		ev := &Event{
			Type:   "output",
			PaneID: meta[0],
			Data:   DecodeTmuxOctal(rest[colon+3:]),
		}
		if len(meta) >= 2 {
			if age, err := strconv.Atoi(meta[1]); err == nil {
				ev.AgeMs = &age
			}
		}
		return ev
	}

	text := string(line)
	head, tail, _ := strings.Cut(text, " ")
	switch head {
	case "%window-add", "%window-close", "%unlinked-window-add", "%unlinked-window-close":
		if strings.TrimSpace(tail) == "" {
			return nil
		}
		return &Event{Type: head[1:], WindowID: strings.TrimSpace(tail)}
	case "%window-renamed", "%unlinked-window-renamed":
		winID, name, _ := strings.Cut(tail, " ")
		if winID == "" {
			return nil
		}
		return &Event{Type: head[1:], WindowID: winID, Name: name}
	case "%layout-change":
		parts := strings.SplitN(tail, " ", 4)
		if len(parts) < 2 {
			return nil
		}
		ev := &Event{
			Type:     "layout-change",
			WindowID: parts[0],
			Layout:   parts[1],
		}
		if len(parts) >= 3 {
			ev.VisibleLayout = parts[2]
		}
		if len(parts) >= 4 {
			ev.Flags = parts[3]
		}
		return ev
	case "%subscription-changed":
		metaPart, val, ok := strings.Cut(tail, " : ")
		if !ok {
			return nil
		}
		parts := strings.Fields(metaPart)
		if len(parts) < 5 {
			return nil
		}
		return &Event{
			Type:        "subscription-changed",
			Name:        parts[0],
			SessionID:   parts[1],
			WindowID:    parts[2],
			WindowIndex: parts[3],
			PaneID:      parts[4],
			Value:       val,
		}
	case "%session-changed":
		sessID, name, _ := strings.Cut(tail, " ")
		if sessID == "" {
			return nil
		}
		return &Event{Type: "session-changed", SessionID: sessID, Name: name}
	case "%sessions-changed":
		return &Event{Type: "sessions-changed"}
	case "%pause", "%continue", "%pane-mode-changed":
		if strings.TrimSpace(tail) == "" {
			return nil
		}
		return &Event{Type: head[1:], PaneID: strings.TrimSpace(tail)}
	case "%exit":
		return &Event{Type: "exit", Reason: strings.TrimSpace(tail)}
	case "%paste-buffer-changed", "%paste-buffer-deleted":
		if strings.TrimSpace(tail) == "" {
			return nil
		}
		return &Event{Type: head[1:], Buffer: strings.TrimSpace(tail)}
	default:
		return &Event{Type: head[1:], Raw: tail}
	}
}

type activeBlock struct {
	timestamp int64
	number    int64
	flags     int64
	lines     []string
}

// Parser is a stateful line-by-line parser for tmux Control Mode streams.
type Parser struct {
	block *activeBlock
}

// NewParser returns a fresh Parser.
func NewParser() *Parser {
	return &Parser{}
}

// Reset clears any in-progress %begin block.
func (p *Parser) Reset() {
	p.block = nil
}

// FeedLine consumes one newline-delimited frame and returns a ParsedItem if complete.
func (p *Parser) FeedLine(rawLine []byte) *ParsedItem {
	cleaned := stripLineDecorations(rawLine)

	if p.block != nil {
		text := string(cleaned)
		if m := endRe.FindStringSubmatch(text); len(m) == 4 {
			ts, _ := strconv.ParseInt(m[1], 10, 64)
			num, _ := strconv.ParseInt(m[2], 10, 64)
			flags, _ := strconv.ParseInt(m[3], 10, 64)
			if ts == p.block.timestamp && num == p.block.number && flags == p.block.flags {
				blk := p.block
				p.block = nil
				return &ParsedItem{
					Response: &Response{
						OK:        true,
						Output:    strings.Join(blk.lines, "\n"),
						Timestamp: blk.timestamp,
						Number:    blk.number,
						Flags:     blk.flags,
					},
				}
			}
		}
		if m := errorRe.FindStringSubmatch(text); len(m) == 4 {
			ts, _ := strconv.ParseInt(m[1], 10, 64)
			num, _ := strconv.ParseInt(m[2], 10, 64)
			flags, _ := strconv.ParseInt(m[3], 10, 64)
			if ts == p.block.timestamp && num == p.block.number && flags == p.block.flags {
				blk := p.block
				p.block = nil
				return &ParsedItem{
					Response: &Response{
						OK:        false,
						Output:    strings.Join(blk.lines, "\n"),
						Timestamp: blk.timestamp,
						Number:    blk.number,
						Flags:     blk.flags,
					},
				}
			}
		}
		p.block.lines = append(p.block.lines, text)
		return nil
	}

	if len(cleaned) == 0 {
		return nil
	}

	if bytes.HasPrefix(cleaned, []byte("%begin ")) {
		text := string(cleaned)
		if m := beginRe.FindStringSubmatch(text); len(m) == 4 {
			ts, _ := strconv.ParseInt(m[1], 10, 64)
			num, _ := strconv.ParseInt(m[2], 10, 64)
			flags, _ := strconv.ParseInt(m[3], 10, 64)
			p.block = &activeBlock{
				timestamp: ts,
				number:    num,
				flags:     flags,
			}
			return nil
		}
	}

	if ev := ParseAsyncNotification(cleaned); ev != nil {
		return &ParsedItem{Event: ev}
	}
	return nil
}
