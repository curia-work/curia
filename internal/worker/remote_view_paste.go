package worker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/remote"
)

const (
	bracketedPasteStart = "\x1b[200~"
	bracketedPasteEnd   = "\x1b[201~"
	ctrlVByte           = 0x16
	ctrlVCSIU           = "\x1b[118;5u"
	ctrlVXtermMod       = "\x1b[27;5;118~"

	defaultEscFlushDelay       = 15 * time.Millisecond
	defaultMaxPasteBufferBytes = 16 * 1024
)

var watchedEscSeqs = [][]byte{
	[]byte(bracketedPasteStart),
	[]byte(ctrlVCSIU),
	[]byte(ctrlVXtermMod),
}

// RemotePasteProxyOptions configures local terminal stdin interception for `curia remote-view`.
type RemotePasteProxyOptions struct {
	// Home is CURIA_HOME where clipboard images are saved locally before SFTP upload.
	Home string
	// SyncFile uploads a local file path to the remote host and returns its remote path.
	SyncFile remote.AttachmentSyncFunc
	// SyncBytes uploads raw image bytes directly when Home is empty or SyncFile is nil.
	SyncBytes func(ctx context.Context, data []byte, filename, mimeType string) (*remote.AttachmentSyncResult, error)
	// Clipboard probes the local OS clipboard on Ctrl+V.
	Clipboard ClipboardReader
	// BracketedPasteInject wraps Ctrl+V injected remote paths in \x1b[200~<path> \x1b[201~
	// (default true; remote tmux forwards brackets to bracketed-paste CLIs like agy/claude/codex
	// and strips them automatically for plain shells).
	BracketedPasteInject *bool
	// EscFlushDelay is how long a trailing partial prefix of \x1b[200~ / CSI-u Ctrl+V is held
	// before flushing verbatim (default 15ms so bare Escape stays imperceptible).
	EscFlushDelay time.Duration
	// MaxPasteBufferBytes caps buffered bracketed-paste size before switching to zero-copy
	// streaming passthrough (default 16 KiB).
	MaxPasteBufferBytes int
	// OnNotice receives non-fatal human-readable warnings (e.g. upload failure).
	OnNotice func(msg string)
	// Now overrides clock for deterministic local attachment timestamps in tests.
	Now func() time.Time
}

type pasteProxyMode int

const (
	pasteModeNormal pasteProxyMode = iota
	pasteModeInBracketed
	pasteModePassthrough
)

// RemotePasteProxy intercepts terminal stdin between the user's local terminal and the remote
// SSH PTY, enabling seamless drag-and-drop image upload and Ctrl+V clipboard image paste while
// passing all normal keystrokes, escape sequences, and text pastes through untouched.
type RemotePasteProxy struct {
	opts                 RemotePasteProxyOptions
	bracketedPasteInject bool
	escFlushDelay        time.Duration
	maxPasteBuf          int

	mode      pasteProxyMode
	escBuf    []byte
	pasteBuf  []byte
	passTail  []byte
}

// NewRemotePasteProxy constructs a RemotePasteProxy with safe defaults.
func NewRemotePasteProxy(opts RemotePasteProxyOptions) *RemotePasteProxy {
	bpInject := true
	if opts.BracketedPasteInject != nil {
		bpInject = *opts.BracketedPasteInject
	}
	escDelay := opts.EscFlushDelay
	if escDelay <= 0 {
		escDelay = defaultEscFlushDelay
	}
	maxBuf := opts.MaxPasteBufferBytes
	if maxBuf <= 0 {
		maxBuf = defaultMaxPasteBufferBytes
	}
	return &RemotePasteProxy{
		opts:                 opts,
		bracketedPasteInject: bpInject,
		escFlushDelay:        escDelay,
		maxPasteBuf:          maxBuf,
	}
}

type readChunk struct {
	data []byte
	err  error
}

// Run proxies bytes from in to out until in returns EOF/error or ctx is cancelled.
func (p *RemotePasteProxy) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ch := make(chan readChunk, 16)
	go func() {
		defer close(ch)
		buf := make([]byte, 4096)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				select {
				case ch <- readChunk{data: cp}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				select {
				case ch <- readChunk{err: err}:
				case <-ctx.Done():
				}
				return
			}
		}
	}()
	return p.runEventLoop(ctx, ch, out)
}

// RunChunks proxies byte chunks from a shared caller-managed channel (such as a persistent
// os.Stdin reader across SSH reconnects) to out until ctx is cancelled or chunks is closed.
func (p *RemotePasteProxy) RunChunks(ctx context.Context, chunks <-chan []byte, out io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		escTimer   *time.Timer
		escTimerCh <-chan time.Time
	)
	stopTimer := func() {
		if escTimer != nil {
			if !escTimer.Stop() {
				select {
				case <-escTimer.C:
				default:
				}
			}
			escTimer = nil
			escTimerCh = nil
		}
	}
	armTimer := func() {
		stopTimer()
		if p.mode == pasteModeNormal && len(p.escBuf) > 0 {
			escTimer = time.NewTimer(p.escFlushDelay)
			escTimerCh = escTimer.C
		}
	}
	defer stopTimer()

	for {
		select {
		case <-ctx.Done():
			return p.flushPending(out)
		case <-escTimerCh:
			escTimer = nil
			escTimerCh = nil
			if len(p.escBuf) > 0 {
				if _, err := out.Write(p.escBuf); err != nil {
					return err
				}
				p.escBuf = p.escBuf[:0]
			}
		case data, ok := <-chunks:
			stopTimer()
			if !ok {
				return p.flushPending(out)
			}
			if len(data) > 0 {
				if err := p.processChunk(ctx, data, out); err != nil {
					return err
				}
			}
			armTimer()
		}
	}
}

func (p *RemotePasteProxy) runEventLoop(ctx context.Context, ch <-chan readChunk, out io.Writer) error {
	var (
		escTimer   *time.Timer
		escTimerCh <-chan time.Time
	)
	stopTimer := func() {
		if escTimer != nil {
			if !escTimer.Stop() {
				select {
				case <-escTimer.C:
				default:
				}
			}
			escTimer = nil
			escTimerCh = nil
		}
	}
	armTimer := func() {
		stopTimer()
		if p.mode == pasteModeNormal && len(p.escBuf) > 0 {
			escTimer = time.NewTimer(p.escFlushDelay)
			escTimerCh = escTimer.C
		}
	}
	defer stopTimer()

	for {
		select {
		case <-ctx.Done():
			return p.flushPending(out)
		case <-escTimerCh:
			escTimer = nil
			escTimerCh = nil
			if len(p.escBuf) > 0 {
				if _, err := out.Write(p.escBuf); err != nil {
					return err
				}
				p.escBuf = p.escBuf[:0]
			}
		case ev, ok := <-ch:
			stopTimer()
			if !ok {
				return p.flushPending(out)
			}
			if len(ev.data) > 0 {
				if err := p.processChunk(ctx, ev.data, out); err != nil {
					return err
				}
			}
			if ev.err != nil {
				if ferr := p.flushPending(out); ferr != nil {
					return ferr
				}
				if ev.err == io.EOF {
					return nil
				}
				return ev.err
			}
			armTimer()
		}
	}
}

func (p *RemotePasteProxy) flushPending(out io.Writer) error {
	if len(p.escBuf) > 0 {
		if _, err := out.Write(p.escBuf); err != nil {
			return err
		}
		p.escBuf = p.escBuf[:0]
	}
	if p.mode == pasteModeInBracketed {
		if _, err := out.Write([]byte(bracketedPasteStart)); err != nil {
			return err
		}
		if len(p.pasteBuf) > 0 {
			if _, err := out.Write(p.pasteBuf); err != nil {
				return err
			}
			p.pasteBuf = p.pasteBuf[:0]
		}
		p.mode = pasteModeNormal
	} else if p.mode == pasteModePassthrough {
		if len(p.passTail) > 0 {
			if _, err := out.Write(p.passTail); err != nil {
				return err
			}
			p.passTail = p.passTail[:0]
		}
		p.mode = pasteModeNormal
	}
	return nil
}

func (p *RemotePasteProxy) notify(msg string) {
	if p.opts.OnNotice != nil && strings.TrimSpace(msg) != "" {
		p.opts.OnNotice(msg)
	}
}

func isStrictPrefixOfWatched(buf []byte) bool {
	if len(buf) == 0 {
		return false
	}
	for _, seq := range watchedEscSeqs {
		if len(buf) < len(seq) && bytes.HasPrefix(seq, buf) {
			return true
		}
	}
	return false
}

func matchedWatchedSeq(buf []byte) []byte {
	for _, seq := range watchedEscSeqs {
		if bytes.Equal(buf, seq) {
			return seq
		}
	}
	return nil
}

func (p *RemotePasteProxy) processChunk(ctx context.Context, data []byte, out io.Writer) error {
	// Fast path for non-bracketed single-line/multi-file local image drag-and-drop bursts.
	if p.mode == pasteModeNormal && len(p.escBuf) == 0 && len(data) >= 6 && len(data) <= p.maxPasteBuf &&
		bytes.IndexByte(data, 0x1b) < 0 && bytes.IndexByte(data, ctrlVByte) < 0 && p.opts.SyncFile != nil {
		rw := remote.RewriteDraggedImagePaths(ctx, string(data), p.opts.SyncFile)
		for _, w := range rw.Warnings {
			p.notify(w)
		}
		if rw.Changed {
			_, err := io.WriteString(out, rw.Text)
			return err
		}
	}

	rem := data
	for len(rem) > 0 {
		switch p.mode {
		case pasteModeNormal:
			var err error
			rem, err = p.processNormal(ctx, rem, out)
			if err != nil {
				return err
			}
		case pasteModeInBracketed:
			var err error
			rem, err = p.processInBracketed(ctx, rem, out)
			if err != nil {
				return err
			}
		case pasteModePassthrough:
			var err error
			rem, err = p.processPassthrough(rem, out)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *RemotePasteProxy) processNormal(ctx context.Context, rem []byte, out io.Writer) ([]byte, error) {
	// Continue matching an in-progress escape sequence prefix if any.
	if len(p.escBuf) > 0 {
		b := rem[0]
		rem = rem[1:]
		p.escBuf = append(p.escBuf, b)
		if seq := matchedWatchedSeq(p.escBuf); seq != nil {
			matched := append([]byte(nil), p.escBuf...)
			p.escBuf = p.escBuf[:0]
			if bytes.Equal(matched, []byte(bracketedPasteStart)) {
				p.mode = pasteModeInBracketed
				p.pasteBuf = p.pasteBuf[:0]
				return rem, nil
			}
			return rem, p.handleCtrlV(ctx, matched, out)
		}
		if isStrictPrefixOfWatched(p.escBuf) {
			return rem, nil
		}
		// Mismatch: if the new byte itself is 0x1b or 0x16, flush everything before it and reprocess b.
		if b == 0x1b || b == ctrlVByte {
			flush := p.escBuf[:len(p.escBuf)-1]
			if len(flush) > 0 {
				if _, err := out.Write(flush); err != nil {
					return nil, err
				}
			}
			p.escBuf = p.escBuf[:0]
			if b == 0x1b {
				p.escBuf = append(p.escBuf, b)
				return rem, nil
			}
			return rem, p.handleCtrlV(ctx, []byte{ctrlVByte}, out)
		}
		if _, err := out.Write(p.escBuf); err != nil {
			return nil, err
		}
		p.escBuf = p.escBuf[:0]
		return rem, nil
	}

	// Scan for next special byte (0x1b or 0x16) and flush plain bytes in one write.
	specialIdx := -1
	for i, b := range rem {
		if b == 0x1b || b == ctrlVByte {
			specialIdx = i
			break
		}
	}
	if specialIdx < 0 {
		_, err := out.Write(rem)
		return nil, err
	}
	if specialIdx > 0 {
		if _, err := out.Write(rem[:specialIdx]); err != nil {
			return nil, err
		}
		rem = rem[specialIdx:]
	}

	b := rem[0]
	rem = rem[1:]
	if b == ctrlVByte {
		return rem, p.handleCtrlV(ctx, []byte{ctrlVByte}, out)
	}
	// b == 0x1b
	p.escBuf = append(p.escBuf[:0], b)
	return rem, nil
}

func (p *RemotePasteProxy) processInBracketed(ctx context.Context, rem []byte, out io.Writer) ([]byte, error) {
	p.pasteBuf = append(p.pasteBuf, rem...)
	endSeq := []byte(bracketedPasteEnd)

	if idx := bytes.Index(p.pasteBuf, endSeq); idx >= 0 {
		payload := string(p.pasteBuf[:idx])
		after := append([]byte(nil), p.pasteBuf[idx+len(endSeq):]...)
		p.pasteBuf = p.pasteBuf[:0]
		p.mode = pasteModeNormal

		rewritten := payload
		if p.opts.SyncFile != nil {
			rw := remote.RewritePastedInput(ctx, payload, p.opts.SyncFile)
			for _, w := range rw.Warnings {
				p.notify(w)
			}
			if rw.Changed {
				rewritten = rw.Text
			}
		}

		var frame bytes.Buffer
		frame.Grow(len(bracketedPasteStart) + len(rewritten) + len(bracketedPasteEnd))
		frame.WriteString(bracketedPasteStart)
		frame.WriteString(rewritten)
		frame.WriteString(bracketedPasteEnd)
		if _, err := out.Write(frame.Bytes()); err != nil {
			return nil, err
		}
		return after, nil
	}

	// Large text paste exceeding buffer limit: switch immediately to zero-copy passthrough.
	if len(p.pasteBuf) > p.maxPasteBuf {
		if _, err := out.Write([]byte(bracketedPasteStart)); err != nil {
			return nil, err
		}
		tailLen := len(endSeq) - 1
		split := len(p.pasteBuf) - tailLen
		if split < 0 {
			split = 0
		}
		if split > 0 {
			if _, err := out.Write(p.pasteBuf[:split]); err != nil {
				return nil, err
			}
		}
		p.passTail = append(p.passTail[:0], p.pasteBuf[split:]...)
		p.pasteBuf = p.pasteBuf[:0]
		p.mode = pasteModePassthrough
	}
	return nil, nil
}

func (p *RemotePasteProxy) processPassthrough(rem []byte, out io.Writer) ([]byte, error) {
	endSeq := []byte(bracketedPasteEnd)
	combined := append(p.passTail, rem...)
	if idx := bytes.Index(combined, endSeq); idx >= 0 {
		endPos := idx + len(endSeq)
		if _, err := out.Write(combined[:endPos]); err != nil {
			return nil, err
		}
		after := append([]byte(nil), combined[endPos:]...)
		p.passTail = p.passTail[:0]
		p.mode = pasteModeNormal
		return after, nil
	}
	tailLen := len(endSeq) - 1
	if len(combined) > tailLen {
		split := len(combined) - tailLen
		if _, err := out.Write(combined[:split]); err != nil {
			return nil, err
		}
		p.passTail = append(p.passTail[:0], combined[split:]...)
	} else {
		p.passTail = append(p.passTail[:0], combined...)
	}
	return nil, nil
}

func (p *RemotePasteProxy) handleCtrlV(ctx context.Context, rawSeq []byte, out io.Writer) error {
	if p.opts.Clipboard == nil {
		_, err := out.Write(rawSeq)
		return err
	}

	img, hasImage, err := p.opts.Clipboard.ReadImage(ctx)
	if !hasImage {
		// Non-image clipboard (text, empty, or unsupported env): preserve normal Ctrl+V 100%!
		_, werr := out.Write(rawSeq)
		return werr
	}
	if err != nil {
		p.notify(fmt.Sprintf("clipboard image read failed: %v", err))
		return nil
	}
	if img == nil || len(img.Data) == 0 {
		_, werr := out.Write(rawSeq)
		return werr
	}

	ext := img.Ext
	if ext == "" {
		ext = ".png"
	}
	filename := "clipboard" + ext

	var (
		res       *remote.AttachmentSyncResult
		uploadErr error
	)
	if p.opts.Home != "" && p.opts.SyncFile != nil {
		localPath, _, _, _, serr := remote.SaveLocalAttachmentBytes(p.opts.Home, img.Data, filename, img.MimeType, p.opts.Now)
		if serr != nil {
			p.notify(fmt.Sprintf("save local clipboard image failed: %v", serr))
			return nil
		}
		res, uploadErr = p.opts.SyncFile(ctx, localPath, false)
	} else if p.opts.SyncBytes != nil {
		res, uploadErr = p.opts.SyncBytes(ctx, img.Data, filename, img.MimeType)
	} else {
		_, werr := out.Write(rawSeq)
		return werr
	}

	if uploadErr != nil {
		p.notify(fmt.Sprintf("remote image upload failed: %v", uploadErr))
		return nil
	}
	if res == nil || res.RemotePath == "" {
		p.notify("remote image upload returned empty path")
		return nil
	}

	injected := res.RemotePath + " "
	if p.bracketedPasteInject {
		injected = bracketedPasteStart + injected + bracketedPasteEnd
	}
	_, werr := io.WriteString(out, injected)
	return werr
}
