package tmuxcc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	// ErrDisconnected indicates the tmux control stream is closed or disconnected.
	ErrDisconnected = errors.New("tmux control stream disconnected")
	// ErrTimeout indicates a control command exceeded its context deadline.
	ErrTimeout = errors.New("tmux control command timed out")
)

// CommandError is returned when tmux responds with %error for a control command.
type CommandError struct {
	Command string
	Message string
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("tmux command failed (%q): %s", e.Command, e.Message)
}

// Stream represents the underlying byte pipes of a `tmux -C -u` control session
// (either a local exec.Cmd or a remote SSH Channel 2 session).
type Stream struct {
	Stdin  io.WriteCloser
	Stdout io.Reader
	Stderr io.Reader
	Close  func() error
}

// LocalOptions configures spawning a local `tmux -C -u` control stream.
type LocalOptions struct {
	TmuxBin         string
	Session         string
	SocketName      string
	SocketPath      string
	TmuxTmpDir      string
	CreateIfMissing bool
	ExtraEnv        []string
}

// IsolatedEnv returns a copy of os.Environ() with TMUX, TMUX_PANE, and TMUX_TMPDIR
// removed and TMUX_TMPDIR set to tmuxTmpDir. Always use this when spawning isolated
// test tmux commands so an inherited host TMUX socket env var can NEVER hijack them.
func IsolatedEnv(tmuxTmpDir string) []string {
	env := os.Environ()
	filtered := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") || strings.HasPrefix(kv, "TMUX_TMPDIR=") {
			continue
		}
		filtered = append(filtered, kv)
	}
	if tmuxTmpDir != "" {
		filtered = append(filtered, "TMUX_TMPDIR="+tmuxTmpDir)
	}
	return filtered
}

func isSafeIsolatedTmpDir(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	clean := filepath.Clean(dir)
	if !filepath.IsAbs(clean) {
		return false
	}
	allowedRoots := []string{filepath.Clean(os.TempDir()), "/tmp"}
	for _, root := range allowedRoots {
		if clean == root {
			return false
		}
		if strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// KillIsolatedServer safely tears down an isolated test tmux session/server.
// It REFUSES to run unless tmuxTmpDir is a strict subdirectory of os.TempDir() / /tmp
// and socketName is non-empty and not "default", preventing any possibility of touching
// the host's default tmux server.
func KillIsolatedServer(tmuxTmpDir, socketName, sessionName string) error {
	if !isSafeIsolatedTmpDir(tmuxTmpDir) {
		return fmt.Errorf("refusing to kill tmux server outside isolated temp dir: %q", tmuxTmpDir)
	}
	sock := strings.TrimSpace(socketName)
	if sock == "" || sock == "default" {
		return fmt.Errorf("refusing to kill tmux server without non-default isolated socket name: %q", socketName)
	}
	env := IsolatedEnv(tmuxTmpDir)
	if sess := strings.TrimSpace(sessionName); sess != "" {
		killSess := exec.Command("tmux", "-L", sock, "kill-session", "-t", "="+sess)
		killSess.Env = env
		_ = killSess.Run()
	}
	killSrv := exec.Command("tmux", "-L", sock, "kill-server")
	killSrv.Env = env
	return killSrv.Run()
}

// StartLocal spawns a local `tmux -C -u` subprocess over pipes and wraps it in a Client.
func StartLocal(opts LocalOptions) (*Client, error) {
	tmuxBin := opts.TmuxBin
	if tmuxBin == "" {
		tmuxBin = "tmux"
	}
	session := opts.Session
	if session == "" {
		session = "curia"
	}
	args := make([]string, 0, 12)
	if opts.SocketName != "" {
		args = append(args, "-L", opts.SocketName)
	}
	if opts.SocketPath != "" {
		args = append(args, "-S", opts.SocketPath)
	}
	// Use -C (not -CC) over non-TTY pipes to avoid tcgetattr ioctl failure.
	args = append(args, "-C", "-u")
	if opts.CreateIfMissing {
		args = append(args, "new-session", "-A", "-s", session)
	} else {
		args = append(args, "attach-session", "-t", session)
	}

	cmd := exec.Command(tmuxBin, args...)
	var env []string
	if opts.TmuxTmpDir != "" || opts.SocketName != "" || opts.SocketPath != "" {
		env = IsolatedEnv(opts.TmuxTmpDir)
	} else {
		env = os.Environ()
	}
	if len(opts.ExtraEnv) > 0 {
		env = append(env, opts.ExtraEnv...)
	}
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("tmux stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("tmux stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("tmux stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start tmux -C: %w", err)
	}

	var waitOnce sync.Once
	var waitErr error
	closeFn := func() error {
		waitOnce.Do(func() {
			_ = stdin.Close()
			done := make(chan error, 1)
			go func() {
				done <- cmd.Wait()
			}()
			select {
			case waitErr = <-done:
			case <-time.After(800 * time.Millisecond):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				waitErr = <-done
			}
		})
		return waitErr
	}

	client := Attach(Stream{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
		Close:  closeFn,
	})
	initCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = client.SetIgnoreSize(initCtx, true)
	cancel()
	return client, nil
}

type pendingCmd struct {
	command  string
	done     chan struct{}
	output   string
	cmdErr   string
	discErr  string
	timedOut bool
}

type eventSub struct {
	id uint64
	fn func(Event)
}

type paneSub struct {
	id uint64
	fn func(paneID string, data []byte)
}

// Client manages a single persistent `tmux -C -u` control-mode stream.
// It is safe for concurrent use by multiple goroutines and supports
// ref-counted per-pane %output subscriptions with automatic `refresh-client -A` muting.
type Client struct {
	stream Stream

	writeMu sync.Mutex

	mu          sync.Mutex
	closed      bool
	connected   bool
	closeReason string
	pending     []*pendingCmd
	stderrTail  []string

	nextSubID  uint64
	eventSubs  map[string][]eventSub
	paneSubs   map[string][]paneSub
	discSubs   []func(string)
	pauseAfter int
	autoMute   bool
	mutedPanes map[string]bool
	paneGateMu sync.Mutex // serializes refresh-client -A transitions per client
	detachOnce sync.Once
	eventCh    chan Event
	closeCh    chan struct{}
	doneCh     chan struct{}
	wg         sync.WaitGroup
}

// Attach wraps an existing Stream (local pipe or SSH Channel 2) into a running Client.
func Attach(stream Stream) *Client {
	c := &Client{
		stream:     stream,
		connected:  true,
		eventSubs:  map[string][]eventSub{},
		paneSubs:   map[string][]paneSub{},
		mutedPanes: map[string]bool{},
		pauseAfter: 5,
		eventCh:    make(chan Event, 4096),
		closeCh:    make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
	c.wg.Add(2)
	go c.readLoop()
	go c.eventLoop()
	if stream.Stderr != nil {
		c.wg.Add(1)
		go c.stderrLoop()
	}
	return c
}

// Connected reports whether the control stream is currently alive.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected && !c.closed
}

// Done returns a channel closed when the reader loop exits.
func (c *Client) Done() <-chan struct{} {
	return c.doneCh
}

// LastStderr returns recent stderr lines drained from the tmux stream.
func (c *Client) LastStderr() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.stderrTail, "\n")
}

// EnableAutoMute configures the client to automatically mute newly added panes
// (`%window-add`) and unsubscribed panes via `refresh-client -A "<pane>:off"`.
func (c *Client) EnableAutoMute(ctx context.Context, pauseAfter int) {
	if pauseAfter <= 0 {
		pauseAfter = 5
	}
	c.mu.Lock()
	c.autoMute = true
	c.pauseAfter = pauseAfter
	c.mu.Unlock()

	// List panes first, then serialize mute transitions under paneGateMu to eliminate
	// TOCTOU races against concurrent SubscribePaneOutput calls.
	panes, err := c.ListPanes(ctx)
	if err == nil && len(panes) > 0 {
		c.paneGateMu.Lock()
		defer c.paneGateMu.Unlock()
		states := make(map[string]bool, len(panes))
		c.mu.Lock()
		for _, pid := range panes {
			if len(c.paneSubs[pid]) == 0 {
				states[pid] = false
			}
		}
		c.mu.Unlock()
		if len(states) > 0 {
			_ = c.SetPanesOutput(ctx, states, pauseAfter)
		}
	}
}

// OnEvent subscribes to asynchronous tmux notifications of eventType (e.g. "output",
// "window-add", "window-close", "window-renamed", "layout-change", or "*" for all).
// Returns an unsubscribe function.
func (c *Client) OnEvent(eventType string, fn func(Event)) func() {
	c.mu.Lock()
	c.nextSubID++
	id := c.nextSubID
	c.eventSubs[eventType] = append(c.eventSubs[eventType], eventSub{id: id, fn: fn})
	c.mu.Unlock()

	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		list := c.eventSubs[eventType]
		for i, s := range list {
			if s.id == id {
				c.eventSubs[eventType] = append(list[:i], list[i+1:]...)
				break
			}
		}
	}
}

// OnDisconnect registers a callback invoked once if the stream drops unexpectedly.
func (c *Client) OnDisconnect(fn func(reason string)) {
	c.mu.Lock()
	c.discSubs = append(c.discSubs, fn)
	c.mu.Unlock()
}

// SubscribePaneOutput subscribes to `%output` bytes for paneID with ref-counted
// on-demand unmuting (`refresh-client -A "<pane>:on"`) and automatic re-muting
// (`refresh-client -A "<pane>:off"`) when the last subscriber unsubscribes.
func (c *Client) SubscribePaneOutput(ctx context.Context, paneID string, fn func(paneID string, data []byte)) (func(), error) {
	pid := strings.TrimSpace(paneID)
	if pid == "" {
		return nil, errors.New("pane_id must not be empty")
	}

	c.paneGateMu.Lock()
	c.mu.Lock()
	if c.closed || !c.connected {
		c.mu.Unlock()
		c.paneGateMu.Unlock()
		return nil, ErrDisconnected
	}
	c.nextSubID++
	id := c.nextSubID
	wasEmpty := len(c.paneSubs[pid]) == 0
	pauseAfter := c.pauseAfter
	c.paneSubs[pid] = append(c.paneSubs[pid], paneSub{id: id, fn: fn})
	c.mu.Unlock()

	if wasEmpty {
		_ = c.SetPaneOutput(ctx, pid, true, pauseAfter)
	}
	c.paneGateMu.Unlock()

	var unsubOnce sync.Once
	return func() {
		unsubOnce.Do(func() {
			c.paneGateMu.Lock()
			c.mu.Lock()
			list := c.paneSubs[pid]
			for i, s := range list {
				if s.id == id {
					c.paneSubs[pid] = append(list[:i], list[i+1:]...)
					break
				}
			}
			nowEmpty := len(c.paneSubs[pid]) == 0
			if nowEmpty {
				delete(c.paneSubs, pid)
			}
			connected := c.connected && !c.closed
			pauseAfter := c.pauseAfter
			c.mu.Unlock()

			if nowEmpty && connected {
				muteCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = c.SetPaneOutput(muteCtx, pid, false, pauseAfter)
				cancel()
			}
			c.paneGateMu.Unlock()
		})
	}, nil
}

// Close detaches cleanly, closes the underlying transport, fails pending commands,
// and waits for all background goroutines to exit (zero goroutine leak).
func (c *Client) Close() error {
	var closeErr error
	c.detachOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.connected = false
		c.failAllPendingLocked("client closed")
		c.mu.Unlock()

		close(c.closeCh)

		// Best-effort detach-client before closing stdin.
		c.writeMu.Lock()
		if c.stream.Stdin != nil {
			_, _ = c.stream.Stdin.Write([]byte("detach-client\n"))
			_ = c.stream.Stdin.Close()
		}
		c.writeMu.Unlock()

		if c.stream.Close != nil {
			closeErr = c.stream.Close()
		}
		c.wg.Wait()
	})
	return closeErr
}

func (c *Client) failAllPendingLocked(reason string) {
	for _, p := range c.pending {
		p.discErr = reason
		close(p.done)
	}
	c.pending = nil
}

func (c *Client) stderrLoop() {
	defer c.wg.Done()
	buf := make([]byte, 4096)
	var acc bytes.Buffer
	for {
		n, err := c.stream.Stderr.Read(buf)
		if n > 0 {
			acc.Write(buf[:n])
			for {
				b := acc.Bytes()
				nl := bytes.IndexByte(b, '\n')
				if nl < 0 {
					break
				}
				line := strings.TrimRight(string(b[:nl]), "\r")
				acc.Next(nl + 1)
				if line != "" {
					if len(line) > 512 {
						line = line[:512]
					}
					c.mu.Lock()
					c.stderrTail = append(c.stderrTail, line)
					if len(c.stderrTail) > 64 {
						c.stderrTail = c.stderrTail[len(c.stderrTail)-64:]
					}
					c.mu.Unlock()
				}
			}
			if acc.Len() > 8192 {
				acc.Reset()
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *Client) eventLoop() {
	defer c.wg.Done()
	for ev := range c.eventCh {
		c.dispatchEvent(ev)
	}
}

func (c *Client) readLoop() {
	defer c.wg.Done()
	defer close(c.eventCh)
	defer close(c.doneCh)

	parser := NewParser()
	exitReason := "eof"
	readBuf := make([]byte, ReadChunkBytes)
	var lineBuf []byte
	scanPos := 0

	processLine := func(raw []byte) {
		item := parser.FeedLine(raw)
		if item == nil {
			return
		}
		if item.Response != nil {
			c.handleResponse(item.Response)
			return
		}
		if item.Event != nil {
			ev := *item.Event
			if ev.Type == "exit" && ev.Reason != "" {
				exitReason = ev.Reason
			}
			// Enqueue to dedicated eventLoop so user callbacks NEVER block readLoop
			// (avoiding deadlocks when callbacks call unsub()/SendCommand()).
			select {
			case c.eventCh <- ev:
			case <-c.closeCh:
			}
		}
	}

	if c.stream.Stdout != nil {
		for {
			n, err := c.stream.Stdout.Read(readBuf)
			if n > 0 {
				lineBuf = append(lineBuf, readBuf[:n]...)
				start := 0
				searchFrom := scanPos
				for {
					idx := bytes.IndexByte(lineBuf[searchFrom:], '\n')
					if idx < 0 {
						break
					}
					nl := searchFrom + idx
					processLine(lineBuf[start : nl+1])
					start = nl + 1
					searchFrom = start
				}
				if start > 0 {
					rem := len(lineBuf) - start
					copy(lineBuf[:rem], lineBuf[start:])
					lineBuf = lineBuf[:rem]
				}
				scanPos = len(lineBuf)
			}
			if err != nil {
				if len(lineBuf) > 0 {
					processLine(lineBuf)
					lineBuf = nil
				}
				if !errors.Is(err, io.EOF) {
					exitReason = err.Error()
				}
				break
			}
		}
	}

	c.mu.Lock()
	wasClosed := c.closed
	c.connected = false
	if exitReason == "eof" && len(c.stderrTail) > 0 {
		exitReason = "eof: " + c.stderrTail[len(c.stderrTail)-1]
	}
	c.closeReason = exitReason
	c.failAllPendingLocked(exitReason)
	discSubs := append([]func(string){}, c.discSubs...)
	c.mu.Unlock()

	// Fire OnDisconnect callbacks asynchronously outside c.wg so calling c.Close()
	// inside an OnDisconnect callback NEVER deadlocks on c.wg.Wait().
	if !wasClosed && len(discSubs) > 0 {
		go func(subs []func(string), reason string) {
			for _, fn := range subs {
				func() {
					defer func() { _ = recover() }()
					fn(reason)
				}()
			}
		}(discSubs, exitReason)
	}
}

func (c *Client) handleResponse(resp *Response) {
	// Per tmux control mode protocol, (flags & 1) == 0 marks unsolicited blocks
	// (attach-session banner or keybinding responses); ignore them for FIFO command matching.
	if (resp.Flags & 1) == 0 {
		return
	}
	c.mu.Lock()
	if len(c.pending) == 0 {
		c.mu.Unlock()
		return
	}
	p := c.pending[0]
	c.pending = c.pending[1:]
	if p.timedOut {
		c.mu.Unlock()
		return
	}
	if resp.OK {
		p.output = resp.Output
	} else {
		msg := resp.Output
		if msg == "" {
			msg = "tmux command error"
		}
		p.cmdErr = msg
	}
	close(p.done)
	c.mu.Unlock()
}

func (c *Client) dispatchEvent(ev Event) {
	c.mu.Lock()
	specific := append([]eventSub{}, c.eventSubs[ev.Type]...)
	wildcard := append([]eventSub{}, c.eventSubs["*"]...)
	var pSubs []paneSub
	if ev.Type == "output" && ev.PaneID != "" {
		pSubs = append([]paneSub{}, c.paneSubs[ev.PaneID]...)
	}
	autoMute := c.autoMute
	pauseAfter := c.pauseAfter
	c.mu.Unlock()

	for _, s := range specific {
		func() {
			defer func() { _ = recover() }()
			s.fn(ev)
		}()
	}
	for _, s := range wildcard {
		func() {
			defer func() { _ = recover() }()
			s.fn(ev)
		}()
	}
	for _, s := range pSubs {
		dataCopy := make([]byte, len(ev.Data))
		copy(dataCopy, ev.Data)
		func() {
			defer func() { _ = recover() }()
			s.fn(ev.PaneID, dataCopy)
		}()
	}

	// Zero-idle bandwidth rule: mute newly created windows' panes asynchronously if unsubscribed.
	// Serialize through paneGateMu + re-check paneSubs to prevent TOCTOU races with SubscribePaneOutput.
	if autoMute && ev.Type == "window-add" && ev.WindowID != "" {
		c.wg.Add(1)
		go func(winID string) {
			defer c.wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			out, err := c.SendCommand(ctx, fmt.Sprintf("list-panes -t %s -F %s", TmuxQuote(winID), TmuxQuote("#{pane_id}")))
			if err != nil {
				return
			}
			for _, line := range strings.Split(out, "\n") {
				pid := strings.TrimSpace(line)
				if pid == "" {
					continue
				}
				c.paneGateMu.Lock()
				c.mu.Lock()
				hasSub := len(c.paneSubs[pid]) > 0
				connected := c.connected && !c.closed
				c.mu.Unlock()
				if !hasSub && connected {
					_ = c.SetPaneOutput(ctx, pid, false, pauseAfter)
				}
				c.paneGateMu.Unlock()
			}
		}(ev.WindowID)
	}
}

// ---------- Control Primitives ----------

// SendCommand sends one validated tmux command over the control stream and waits for %end/%error.
func (c *Client) SendCommand(ctx context.Context, cmd string) (string, error) {
	cmdStr := strings.TrimSpace(cmd)
	if err := ValidateControlCommand(cmdStr); err != nil {
		return "", err
	}
	p := &pendingCmd{
		command: cmdStr,
		done:    make(chan struct{}),
	}
	payload := []byte(cmdStr + "\n")

	c.writeMu.Lock()
	c.mu.Lock()
	if c.closed || !c.connected || c.stream.Stdin == nil {
		c.mu.Unlock()
		c.writeMu.Unlock()
		return "", ErrDisconnected
	}
	c.pending = append(c.pending, p)
	c.mu.Unlock()

	_, werr := c.stream.Stdin.Write(payload)
	c.writeMu.Unlock()

	if werr != nil {
		c.mu.Lock()
		for i, item := range c.pending {
			if item == p {
				c.pending = append(c.pending[:i], c.pending[i+1:]...)
				break
			}
		}
		c.mu.Unlock()
		return "", fmt.Errorf("%w: %v", ErrDisconnected, werr)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-p.done:
		if p.discErr != "" {
			return "", fmt.Errorf("%w: %s", ErrDisconnected, p.discErr)
		}
		if p.cmdErr != "" {
			return "", &CommandError{Command: cmdStr, Message: p.cmdErr}
		}
		return p.output, nil
	case <-ctx.Done():
		c.mu.Lock()
		p.timedOut = true
		c.mu.Unlock()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("%w: %q", ErrTimeout, cmdStr)
		}
		return "", ctx.Err()
	}
}

// ListPanes returns all pane IDs (e.g. "%0", "%1") in the attached session.
func (c *Client) ListPanes(ctx context.Context) ([]string, error) {
	out, err := c.SendCommand(ctx, `list-panes -s -F "#{pane_id}"`)
	if err != nil {
		return nil, err
	}
	var panes []string
	for _, line := range strings.Split(out, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			panes = append(panes, s)
		}
	}
	return panes, nil
}

// SetPaneOutput gates %output streaming for paneID via `refresh-client -A "<pane>:on|off"`.
func (c *Client) SetPaneOutput(ctx context.Context, paneID string, enabled bool, pauseAfter int) error {
	pid := strings.TrimSpace(paneID)
	if pid == "" {
		return errors.New("pane_id must not be empty")
	}
	if enabled && pauseAfter > 0 {
		_, _ = c.SendCommand(ctx, fmt.Sprintf("refresh-client -f pause-after=%d", pauseAfter))
	}
	state := "off"
	if enabled {
		state = "on"
	}
	_, err := c.SendCommand(ctx, fmt.Sprintf("refresh-client -A %s", TmuxQuote(pid+":"+state)))
	if err == nil {
		c.mu.Lock()
		c.mutedPanes[pid] = !enabled
		c.mu.Unlock()
	}
	return err
}

// IsPaneMuted reports the last known mute state set via SetPaneOutput/SetPanesOutput.
func (c *Client) IsPaneMuted(paneID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mutedPanes[paneID]
}

// SetPanesOutput batch-updates %output gating for multiple panes in one refresh-client call.
func (c *Client) SetPanesOutput(ctx context.Context, paneStates map[string]bool, pauseAfter int) error {
	if len(paneStates) == 0 {
		return nil
	}
	parts := []string{"refresh-client"}
	anyEnabled := false
	for _, en := range paneStates {
		if en {
			anyEnabled = true
			break
		}
	}
	if anyEnabled && pauseAfter > 0 {
		parts = append(parts, "-f", fmt.Sprintf("pause-after=%d", pauseAfter))
	}
	for pid, en := range paneStates {
		pid = strings.TrimSpace(pid)
		if pid == "" {
			continue
		}
		state := "off"
		if en {
			state = "on"
		}
		parts = append(parts, "-A", TmuxQuote(pid+":"+state))
	}
	if _, err := c.SendCommand(ctx, strings.Join(parts, " ")); err == nil {
		c.mu.Lock()
		for pid, en := range paneStates {
			c.mutedPanes[strings.TrimSpace(pid)] = !en
		}
		c.mu.Unlock()
		return nil
	}
	// Fallback per-pane for older tmux servers.
	var firstErr error
	for pid, en := range paneStates {
		if err := c.SetPaneOutput(ctx, pid, en, pauseAfter); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// SetIgnoreSize sets or clears the tmux control-mode `ignore-size` client flag so
// the control client does not constrain or shrink windows viewed by interactive terminals.
func (c *Client) SetIgnoreSize(ctx context.Context, ignore bool) error {
	flag := "ignore-size"
	if !ignore {
		flag = "!ignore-size"
	}
	_, err := c.SendCommand(ctx, fmt.Sprintf("refresh-client -f %s", flag))
	return err
}

// HasInteractiveClient reports whether at least one real interactive (non-control-mode)
// tmux client (client_control_mode == 0) is attached to sessionOrWindow (or the server
// when sessionOrWindow is empty). For window (@wid) or pane (%pid) targets, all linked
// sessions (including grouped sessions) are inspected via #{window_linked_sessions_list}.
func (c *Client) HasInteractiveClient(ctx context.Context, sessionOrWindow string) (bool, error) {
	target := strings.TrimSpace(sessionOrWindow)
	if strings.HasPrefix(target, "@") || strings.HasPrefix(target, "%") {
		out, err := c.SendCommand(ctx, fmt.Sprintf(
			"display-message -p -t %s %s",
			TmuxQuote(target),
			TmuxQuote("#{window_linked_sessions_list}\t#{session_name}"),
		))
		if err == nil {
			linked := map[string]bool{}
			line := strings.TrimRight(out, "\r\n")
			parts := strings.SplitN(line, "\t", 2)
			if len(parts) >= 1 && strings.TrimSpace(parts[0]) != "" {
				for _, s := range strings.Split(parts[0], ",") {
					if name := strings.TrimSpace(s); name != "" {
						linked[name] = true
					}
				}
			}
			if len(parts) == 2 {
				if name := strings.TrimSpace(parts[1]); name != "" {
					linked[name] = true
				}
			}
			if len(linked) > 0 {
				clientsOut, cerr := c.SendCommand(ctx, fmt.Sprintf("list-clients -F %s", TmuxQuote("#{client_control_mode}\t#{session_name}")))
				if cerr != nil {
					return false, cerr
				}
				for _, cline := range strings.Split(clientsOut, "\n") {
					cline = strings.TrimRight(cline, "\r")
					if strings.TrimSpace(cline) == "" {
						continue
					}
					cparts := strings.SplitN(cline, "\t", 2)
					if len(cparts) == 2 && strings.TrimSpace(cparts[0]) == "0" && linked[strings.TrimSpace(cparts[1])] {
						return true, nil
					}
				}
				return false, nil
			}
		}
		// Fallback to server-wide list-clients if target lookup failed.
		target = ""
	}

	cmd := fmt.Sprintf("list-clients -F %s", TmuxQuote("#{client_control_mode}"))
	if target != "" {
		cmd = fmt.Sprintf("list-clients -t %s -F %s", TmuxQuote(target), TmuxQuote("#{client_control_mode}"))
	}
	out, err := c.SendCommand(ctx, cmd)
	if err != nil && target != "" {
		// Fall back to server-wide list-clients if target session lookup failed.
		out, err = c.SendCommand(ctx, fmt.Sprintf("list-clients -F %s", TmuxQuote("#{client_control_mode}")))
	}
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "0" {
			return true, nil
		}
	}
	return false, nil
}

// ReleaseWindowSize ensures ignore-size is enabled on the control client, snaps windowID
// to any attached interactive clients, and clears the manual window-size lock last so
// tmux 3.4+ returns to automatic sizing (never stuck in window-size=manual).
func (c *Client) ReleaseWindowSize(ctx context.Context, windowID string) error {
	var firstErr error
	if err := c.SetIgnoreSize(ctx, true); err != nil {
		firstErr = err
	}
	wid := strings.TrimSpace(windowID)
	if wid != "" {
		// Run resize-window -A BEFORE unsetting window-size because tmux 3.4's
		// resize-window -A sets window-size=manual; unsetting last clears that lock.
		if _, err := c.SendCommand(ctx, fmt.Sprintf("resize-window -A -t %s", TmuxQuote(wid))); err != nil && firstErr == nil {
			firstErr = err
		}
		if _, err := c.SendCommand(ctx, fmt.Sprintf("set-window-option -u -t %s window-size", TmuxQuote(wid))); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// SetWindowSize resizes windowID (or the client if windowID is empty) via `refresh-client -C`.
func (c *Client) SetWindowSize(ctx context.Context, windowID string, cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return fmt.Errorf("invalid window size: %dx%d", cols, rows)
	}
	wid := strings.TrimSpace(windowID)
	if wid != "" {
		_, err := c.SendCommand(ctx, fmt.Sprintf("refresh-client -C %s", TmuxQuote(fmt.Sprintf("%s:%dx%d", wid, cols, rows))))
		return err
	}
	_, err := c.SendCommand(ctx, fmt.Sprintf("refresh-client -C %dx%d", cols, rows))
	return err
}

// SendKeys sends tmux key names (e.g. "Enter", "Escape", "C-c") to target.
func (c *Client) SendKeys(ctx context.Context, target string, keys ...string) error {
	tgt := strings.TrimSpace(target)
	if tgt == "" {
		return errors.New("send-keys target must not be empty")
	}
	if len(keys) == 0 {
		return nil
	}
	quoted := make([]string, len(keys))
	for i, k := range keys {
		quoted[i] = TmuxQuote(k)
	}
	_, err := c.SendCommand(ctx, fmt.Sprintf("send-keys -t %s -- %s", TmuxQuote(tgt), strings.Join(quoted, " ")))
	return err
}

// SendRawBytes forwards raw terminal bytes to target via `send-keys -H` in 256-byte chunks.
// Preserves UTF-8 / IME sequences, escape sequences, arrows, and keystrokes with low latency.
func (c *Client) SendRawBytes(ctx context.Context, target string, data []byte) error {
	tgt := strings.TrimSpace(target)
	if tgt == "" {
		return errors.New("send-raw-bytes target must not be empty")
	}
	if len(data) == 0 {
		return nil
	}
	qTgt := TmuxQuote(tgt)
	for off := 0; off < len(data); off += RawHexChunkBytes {
		end := off + RawHexChunkBytes
		if end > len(data) {
			end = len(data)
		}
		chunk := data[off:end]
		hexParts := make([]string, len(chunk))
		for i, b := range chunk {
			hexParts[i] = fmt.Sprintf("%02x", b)
		}
		if _, err := c.SendCommand(ctx, fmt.Sprintf("send-keys -H -t %s -- %s", qTgt, strings.Join(hexParts, " "))); err != nil {
			return err
		}
	}
	return nil
}

// InjectText safely injects multi-line text via chunked `set-buffer` + bracketed `paste-buffer -p -d`.
func (c *Client) InjectText(ctx context.Context, target, text string, submit bool) error {
	tgt := strings.TrimSpace(target)
	if tgt == "" {
		return errors.New("inject-text target must not be empty")
	}
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	bufName := "curia-cc-" + hex.EncodeToString(rb[:])
	qBuf := TmuxQuote(bufName)

	if text != "" {
		runes := []rune(text)
		for i := 0; i < len(runes); i += BufChunkSize {
			end := i + BufChunkSize
			if end > len(runes) {
				end = len(runes)
			}
			flag := ""
			if i > 0 {
				flag = "-a "
			}
			if _, err := c.SendCommand(ctx, fmt.Sprintf("set-buffer %s-b %s -- %s", flag, qBuf, TmuxQuote(string(runes[i:end])))); err != nil {
				return err
			}
		}
		if _, err := c.SendCommand(ctx, fmt.Sprintf("paste-buffer -p -d -b %s -t %s", qBuf, TmuxQuote(tgt))); err != nil {
			_, _ = c.SendCommand(ctx, fmt.Sprintf("delete-buffer -b %s", qBuf))
			return err
		}
	}
	if submit {
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
		return c.SendKeys(ctx, tgt, "Enter")
	}
	return nil
}

// CapturePane captures pane text (`capture-pane -p [-e] [-J] [-S start] -t target`).
func (c *Client) CapturePane(ctx context.Context, target string, joinWrapped, keepANSI bool, startLine *int) (string, error) {
	tgt := strings.TrimSpace(target)
	if tgt == "" {
		return "", errors.New("capture-pane target must not be empty")
	}
	build := func(join bool) string {
		parts := []string{"capture-pane", "-p"}
		if keepANSI {
			parts = append(parts, "-e")
		}
		if join {
			parts = append(parts, "-J")
		}
		if startLine != nil {
			parts = append(parts, "-S", strconv.Itoa(*startLine))
		}
		parts = append(parts, "-t", TmuxQuote(tgt))
		return strings.Join(parts, " ")
	}
	out, err := c.SendCommand(ctx, build(joinWrapped))
	if err != nil && joinWrapped {
		return c.SendCommand(ctx, build(false))
	}
	return out, err
}

// SubscribeState registers a `refresh-client -B` format subscription.
func (c *Client) SubscribeState(ctx context.Context, name, target, format string) error {
	if name == "" || strings.Contains(name, ":") {
		return fmt.Errorf("invalid subscription name: %q", name)
	}
	if target == "" {
		target = "%*"
	}
	if format == "" {
		format = "#{session_id}|#{window_id}|#{window_name}|#{pane_id}|#{pane_current_command}|#{@curia-role}|#{@curia-worker}"
	}
	_, err := c.SendCommand(ctx, fmt.Sprintf("refresh-client -B %s", TmuxQuote(name+":"+target+":"+format)))
	return err
}

// UnsubscribeState removes an active `refresh-client -B` format subscription.
func (c *Client) UnsubscribeState(ctx context.Context, name string) error {
	if name == "" || strings.Contains(name, ":") {
		return fmt.Errorf("invalid subscription name: %q", name)
	}
	_, err := c.SendCommand(ctx, fmt.Sprintf("refresh-client -B %s", TmuxQuote(name)))
	return err
}
