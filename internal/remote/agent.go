package remote

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/uds"
	"golang.org/x/sys/unix"
)

var (
	agentUmaskMu       sync.Mutex
	validTmuxTargetRE  = regexp.MustCompile(`^[@%]\d+$`)
	validTmuxSessionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	validInspectorSID  = regexp.MustCompile(`^[A-Za-z0-9._:@-]+$`)
	allowedTmuxSendKey = map[string]bool{
		"Enter": true, "Escape": true, "Up": true, "Down": true, "Left": true, "Right": true,
		"Space": true, "Tab": true, "BTab": true, "C-c": true,
		"1": true, "2": true, "3": true, "4": true, "5": true, "y": true, "n": true, "Y": true, "N": true,
	}
)

// RemoteAgentOptions configures `curia remote-agent`.
type RemoteAgentOptions struct {
	RemoteDir  string    // default: ~/.curia-remote
	SocketPath string    // default: <RemoteDir>/agent.sock
	In         io.Reader // Channel 1 stdin (from local HostMux)
	Out        io.Writer // Channel 1 stdout (to local HostMux)
	Version    string
}

// RemoteAgent is the single host-wide remote proxy process (`curia remote-agent --stdio`).
// It listens on `~/.curia-remote/agent.sock` (0600, same-UID peercred) and multiplexes
// all local worker CLI invocations over the single SSH Channel 1 NDJSON stdio stream.
type RemoteAgent struct {
	RemoteDir  string
	SocketPath string
	Version    string

	in  io.Reader
	out io.Writer

	ln      net.Listener
	writeMu sync.Mutex

	nextStream uint64

	mu      sync.Mutex
	closed  bool
	bound   bool
	streams map[uint64]chan MuxFrame
	conns   map[net.Conn]struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewRemoteAgent constructs a RemoteAgent with safe defaults.
func NewRemoteAgent(opts RemoteAgentOptions) *RemoteAgent {
	remoteDir := opts.RemoteDir
	if remoteDir == "" {
		if envDir := strings.TrimSpace(os.Getenv("CURIA_REMOTE_DIR")); envDir != "" {
			remoteDir = envDir
		} else if home, err := os.UserHomeDir(); err == nil {
			remoteDir = filepath.Join(home, DefaultRemoteDirName)
		} else {
			remoteDir = DefaultRemoteDirName
		}
	}
	sockPath := opts.SocketPath
	if sockPath == "" {
		sockPath = filepath.Join(remoteDir, "agent.sock")
	}
	in := opts.In
	if in == nil {
		in = os.Stdin
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	ver := opts.Version
	if ver == "" {
		ver = "phase1b"
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &RemoteAgent{
		RemoteDir:  remoteDir,
		SocketPath: sockPath,
		Version:    ver,
		in:         in,
		out:        out,
		streams:    map[uint64]chan MuxFrame{},
		conns:      map[net.Conn]struct{}{},
		ctx:        ctx,
		cancel:     cancel,
	}
}

// Start binds `~/.curia-remote/agent.sock` securely (os.Lstat + umask(0o077) + chmod 0600)
// and begins serving UDS clients and reading Channel 1 frames from stdio.
func (a *RemoteAgent) Start() error {
	if err := os.MkdirAll(filepath.Dir(a.SocketPath), 0o700); err != nil {
		return err
	}
	_ = os.Chmod(filepath.Dir(a.SocketPath), 0o700)

	// Phase 1A safety rule: never overwrite non-socket files/dirs/symlinks or live sockets.
	if fi, err := os.Lstat(a.SocketPath); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to overwrite non-socket path %s (mode %v)", a.SocketPath, fi.Mode())
		}
		c, dialErr := net.DialTimeout("unix", a.SocketPath, 100*time.Millisecond)
		if dialErr == nil {
			_ = c.Close()
			return fmt.Errorf("remote-agent already listening on %s", a.SocketPath)
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, syscall.ENOENT) {
			return fmt.Errorf("existing socket %s is not stale: %w", a.SocketPath, dialErr)
		}
		if err := os.Remove(a.SocketPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale socket %s: %w", a.SocketPath, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	agentUmaskMu.Lock()
	oldMask := unix.Umask(0o077)
	ln, err := net.Listen("unix", a.SocketPath)
	unix.Umask(oldMask)
	agentUmaskMu.Unlock()
	if err != nil {
		return err
	}
	if err := os.Chmod(a.SocketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(a.SocketPath)
		return err
	}

	a.ln = ln
	a.bound = true

	a.wg.Add(1)
	go a.acceptLoop()
	if a.in == os.Stdin {
		// os.Stdin cannot be reliably unblocked on SIGTERM/SIGINT across all pipe types;
		// do not block Close()'s wg.Wait() on os.Stdin so signal shutdown completes immediately.
		go a.stdioReadLoop(false)
	} else {
		a.wg.Add(1)
		go a.stdioReadLoop(true)
	}
	return nil
}

// Wait blocks until the agent stops (e.g. Channel 1 stdin EOF or Close).
func (a *RemoteAgent) Wait() {
	<-a.ctx.Done()
	_ = a.Close()
}

// Close shuts down the UDS listener, closes active worker connections, removes agent.sock,
// and waits for all goroutines to exit cleanly.
func (a *RemoteAgent) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	a.cancel()
	// Never close stream channels here: stdioReadLoop may concurrently send after unlocking a.mu.
	// Receivers exit immediately via <-a.ctx.Done().
	a.streams = map[uint64]chan MuxFrame{}
	for c := range a.conns {
		_ = c.Close()
	}
	bound := a.bound
	a.mu.Unlock()

	var err error
	if a.ln != nil {
		err = a.ln.Close()
	}
	// If stdin is an io.Closer (e.g. pipe or SSH channel in tests), closing it unblocks stdioReadLoop.
	if cl, ok := a.in.(io.Closer); ok && a.in != os.Stdin {
		_ = cl.Close()
	}
	a.wg.Wait()
	if bound {
		if fi, lerr := os.Lstat(a.SocketPath); lerr == nil && fi.Mode()&os.ModeSocket != 0 {
			_ = os.Remove(a.SocketPath)
		}
	}
	return err
}

func (a *RemoteAgent) writeChannel1(frame MuxFrame) error {
	b, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	a.writeMu.Lock()
	_, err = a.out.Write(b)
	a.writeMu.Unlock()
	return err
}

func (a *RemoteAgent) registerStream() (uint64, chan MuxFrame) {
	id := atomic.AddUint64(&a.nextStream, 1)
	ch := make(chan MuxFrame, 32)
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return id, ch
	}
	a.streams[id] = ch
	a.mu.Unlock()
	return id, ch
}

func (a *RemoteAgent) unregisterStream(id uint64) {
	a.mu.Lock()
	delete(a.streams, id)
	a.mu.Unlock()
}

func (a *RemoteAgent) acceptLoop() {
	defer a.wg.Done()
	for {
		conn, err := a.ln.Accept()
		if err != nil {
			select {
			case <-a.ctx.Done():
				return
			default:
			}
			a.mu.Lock()
			closed := a.closed
			a.mu.Unlock()
			if closed {
				return
			}
			continue
		}
		a.mu.Lock()
		if a.closed || len(a.conns) >= 512 {
			a.mu.Unlock()
			_ = conn.Close()
			continue
		}
		a.conns[conn] = struct{}{}
		a.mu.Unlock()

		a.wg.Add(1)
		go func(c net.Conn) {
			defer a.wg.Done()
			defer func() {
				a.mu.Lock()
				delete(a.conns, c)
				a.mu.Unlock()
				_ = c.Close()
			}()
			a.handleUDSConn(c)
		}(conn)
	}
}

func (a *RemoteAgent) handleUDSConn(conn net.Conn) {
	if err := uds.VerifyPeerCred(conn); err != nil {
		_ = writeMuxJSON(conn, MuxFrame{
			V:          ProtocolVersion,
			Dir:        "l2r",
			Kind:       "response",
			OK:         false,
			ReturnCode: 1,
			Error:      "unauthorized: " + err.Error(),
		})
		return
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	line, tooLarge, err := readMuxLine(reader)
	if tooLarge {
		_ = writeMuxJSON(conn, MuxFrame{
			V:          ProtocolVersion,
			Dir:        "l2r",
			Kind:       "response",
			OK:         false,
			ReturnCode: 1,
			Error:      "frame exceeds 2 MiB limit",
		})
		return
	}
	if err != nil {
		return
	}

	var req MuxFrame
	if err := json.Unmarshal(line, &req); err != nil {
		_ = writeMuxJSON(conn, MuxFrame{
			V:          ProtocolVersion,
			Dir:        "l2r",
			Kind:       "response",
			OK:         false,
			ReturnCode: 1,
			Error:      "malformed JSON: " + err.Error(),
		})
		return
	}
	if req.V == 0 {
		req.V = ProtocolVersion
	}
	req.Dir = "r2l"

	streamID, respCh := a.registerStream()
	defer a.unregisterStream(streamID)
	req.StreamID = streamID

	if err := a.writeChannel1(req); err != nil {
		_ = writeMuxJSON(conn, MuxFrame{
			V:          ProtocolVersion,
			StreamID:   streamID,
			Dir:        "l2r",
			Kind:       "response",
			OK:         false,
			ReturnCode: 1,
			Error:      "channel 1 write failed: " + err.Error(),
		})
		return
	}

	if req.Method != "watch.subscribe" {
		select {
		case resp, ok := <-respCh:
			if !ok {
				return
			}
			_ = writeMuxJSON(conn, resp)
		case <-time.After(60 * time.Second):
			_ = writeMuxJSON(conn, MuxFrame{
				V:          ProtocolVersion,
				StreamID:   streamID,
				Dir:        "l2r",
				Kind:       "response",
				OK:         false,
				ReturnCode: 124,
				Error:      "remote RPC timed out",
			})
		case <-a.ctx.Done():
			return
		}
		return
	}

	// Streaming watch.subscribe: clear read deadline and pump both directions.
	_ = conn.SetReadDeadline(time.Time{})

	type udsRead struct {
		line []byte
		err  error
	}
	udsCh := make(chan udsRead, 4)
	udsDone := make(chan struct{})
	watchDone := make(chan struct{})
	defer func() {
		close(watchDone)
		_ = conn.Close()
		<-udsDone
	}()

	go func() {
		defer close(udsDone)
		defer close(udsCh)
		for {
			l, tl, rerr := readMuxLine(reader)
			if tl {
				rerr = errors.New("frame exceeds 2 MiB limit")
			}
			select {
			case udsCh <- udsRead{line: l, err: rerr}:
			case <-watchDone:
				return
			case <-a.ctx.Done():
				return
			}
			if rerr != nil {
				return
			}
		}
	}()

	for {
		select {
		case frame, ok := <-respCh:
			if !ok {
				return
			}
			if err := writeMuxJSON(conn, frame); err != nil {
				// Client disconnected while writing; cancel remote watch immediately.
				_ = a.writeChannel1(MuxFrame{
					V:        ProtocolVersion,
					StreamID: streamID,
					Dir:      "r2l",
					Worker:   req.Worker,
					Token:    req.Token,
					Method:   "watch.cancel",
				})
				return
			}
			if frame.Kind == "stream_end" || frame.Kind == "response" {
				return
			}
		case ur, ok := <-udsCh:
			if !ok || ur.err != nil {
				// Remote `curia watch` exited/EOF -> immediately send watch.cancel on streamID.
				_ = a.writeChannel1(MuxFrame{
					V:        ProtocolVersion,
					StreamID: streamID,
					Dir:      "r2l",
					Worker:   req.Worker,
					Token:    req.Token,
					Method:   "watch.cancel",
				})
				return
			}
			if len(strings.TrimSpace(string(ur.line))) == 0 {
				continue
			}
			var follow MuxFrame
			if err := json.Unmarshal(ur.line, &follow); err != nil {
				continue
			}
			follow.V = ProtocolVersion
			follow.StreamID = streamID
			follow.Dir = "r2l"
			if follow.Worker == "" {
				follow.Worker = req.Worker
			}
			if follow.Token == "" {
				follow.Token = req.Token
			}
			_ = a.writeChannel1(follow)
		case <-a.ctx.Done():
			return
		}
	}
}

func (a *RemoteAgent) stdioReadLoop(tracked bool) {
	if tracked {
		defer a.wg.Done()
	}
	defer a.cancel()

	reader := bufio.NewReaderSize(a.in, 64*1024)
	for {
		line, tooLarge, err := readMuxLine(reader)
		if err != nil {
			return
		}
		if tooLarge || len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var frame MuxFrame
		if err := json.Unmarshal(line, &frame); err != nil {
			continue
		}
		if frame.Kind == "host_cmd" {
			go a.handleHostCmd(frame)
			continue
		}
		a.mu.Lock()
		ch := a.streams[frame.StreamID]
		a.mu.Unlock()
		if ch != nil {
			select {
			case ch <- frame:
			case <-a.ctx.Done():
				return
			}
		}
	}
}

func (a *RemoteAgent) handleHostCmd(frame MuxFrame) {
	resp := MuxFrame{
		V:        ProtocolVersion,
		StreamID: frame.StreamID,
		Dir:      "r2l",
		Kind:     "response",
		OK:       true,
	}
	switch frame.Method {
	case "probe.host_check":
		hostname, _ := os.Hostname()
		resp.Payload = map[string]any{
			"ok":          true,
			"hostname":    hostname,
			"os":          runtime.GOOS,
			"arch":        runtime.GOARCH,
			"version":     a.Version,
			"protocol":    ProtocolID,
			"socket_path": a.SocketPath,
			"pid":         os.Getpid(),
		}
	case "worker.stage_token":
		worker, _ := frame.Params["worker"].(string)
		token, _ := frame.Params["token"].(string)
		if err := ValidateWorkerName(worker); err != nil || token == "" {
			resp.OK = false
			resp.Error = "invalid worker or empty token"
		} else {
			tokPath := filepath.Join(a.RemoteDir, "workers", worker, "token")
			if err := WriteSecretFile(tokPath, []byte(token+"\n"), 0o600); err != nil {
				resp.OK = false
				resp.Error = err.Error()
			} else {
				resp.Payload = map[string]any{"token_path": tokPath}
			}
		}
	case "worker.cleanup_files":
		worker, _ := frame.Params["worker"].(string)
		if err := ValidateWorkerName(worker); err != nil {
			resp.OK = false
			resp.Error = err.Error()
		} else {
			wDir := filepath.Join(a.RemoteDir, "workers", worker)
			for _, f := range []string{"token", "initial.md", "agy-settings.json", "events-watch.lock", "reported", "offline-stop-nags"} {
				_ = os.Remove(filepath.Join(wDir, f))
			}
			resp.Payload = map[string]any{"cleaned": worker}
		}
	case "tmux.list_windows":
		sock, _ := frame.Params["socket"].(string)
		sock = strings.TrimSpace(sock)
		if sock != "" && !validTmuxSessionRE.MatchString(sock) {
			resp.OK = false
			resp.Error = fmt.Sprintf("invalid tmux socket %q", sock)
			break
		}
		sess, _ := frame.Params["session"].(string)
		sess = strings.TrimSpace(sess)
		var args []string
		if sock != "" {
			args = append(args, "-L", sock)
		}
		args = append(args, "list-windows")
		if sess != "" {
			if !validTmuxSessionRE.MatchString(sess) {
				resp.OK = false
				resp.Error = fmt.Sprintf("invalid tmux session %q", sess)
				break
			}
			args = append(args, "-t", "="+sess)
		} else {
			args = append(args, "-a")
		}
		args = append(args, "-F", "#{window_id}|#{window_name}|#{pane_dead}|#{pane_dead_status}")
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
		cmd := exec.CommandContext(ctx, "tmux", args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		cancel()
		errText := strings.TrimSpace(stderr.String())
		if runErr != nil && errText == "" {
			errText = runErr.Error()
		}
		resp.Payload = map[string]any{
			"output": stdout.String(),
			"error":  errText,
		}
	case "tmux.capture_pane":
		sock, _ := frame.Params["socket"].(string)
		sock = strings.TrimSpace(sock)
		if sock != "" && !validTmuxSessionRE.MatchString(sock) {
			resp.OK = false
			resp.Error = fmt.Sprintf("invalid tmux socket %q", sock)
			break
		}
		target, _ := frame.Params["target"].(string)
		target = strings.TrimSpace(target)
		if !validTmuxTargetRE.MatchString(target) {
			resp.OK = false
			resp.Error = fmt.Sprintf("invalid tmux target %q", target)
			break
		}
		lines := 40
		switch v := frame.Params["lines"].(type) {
		case float64:
			if int(v) > 0 && int(v) <= 500 {
				lines = int(v)
			}
		case int:
			if v > 0 && v <= 500 {
				lines = v
			}
		}
		var args []string
		if sock != "" {
			args = append(args, "-L", sock)
		}
		args = append(args, "capture-pane", "-p", "-J", "-S", "-"+strconv.Itoa(lines), "-t", target)
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
		cmd := exec.CommandContext(ctx, "tmux", args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		cancel()
		if runErr != nil {
			resp.OK = false
			errText := strings.TrimSpace(stderr.String())
			if errText == "" {
				errText = runErr.Error()
			}
			resp.Error = errText
		} else {
			resp.Payload = map[string]any{"output": stdout.String()}
		}
	case "tmux.send_keys":
		sock, _ := frame.Params["socket"].(string)
		sock = strings.TrimSpace(sock)
		if sock != "" && !validTmuxSessionRE.MatchString(sock) {
			resp.OK = false
			resp.Error = fmt.Sprintf("invalid tmux socket %q", sock)
			break
		}
		target, _ := frame.Params["target"].(string)
		target = strings.TrimSpace(target)
		if !validTmuxTargetRE.MatchString(target) {
			resp.OK = false
			resp.Error = fmt.Sprintf("invalid tmux target %q", target)
			break
		}
		var keys []string
		if rawKeys, ok := frame.Params["keys"].([]any); ok {
			for _, rk := range rawKeys {
				if ks, ok := rk.(string); ok && allowedTmuxSendKey[ks] {
					keys = append(keys, ks)
				} else {
					resp.OK = false
					resp.Error = fmt.Sprintf("disallowed tmux key %v", rk)
					keys = nil
					break
				}
			}
		}
		if !resp.OK {
			break
		}
		if len(keys) == 0 {
			resp.OK = false
			resp.Error = "keys must not be empty"
			break
		}
		var args []string
		if sock != "" {
			args = append(args, "-L", sock)
		}
		args = append(args, "send-keys", "-t", target)
		args = append(args, keys...)
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
		cmd := exec.CommandContext(ctx, "tmux", args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		cancel()
		if runErr != nil {
			resp.OK = false
			errText := strings.TrimSpace(stderr.String())
			if errText == "" {
				errText = runErr.Error()
			}
			resp.Error = errText
		} else {
			resp.Payload = map[string]any{"sent": keys}
		}
	case "tmux.kill_window":
		sock, _ := frame.Params["socket"].(string)
		sock = strings.TrimSpace(sock)
		if sock != "" && !validTmuxSessionRE.MatchString(sock) {
			resp.OK = false
			resp.Error = fmt.Sprintf("invalid tmux socket %q", sock)
			break
		}
		target, _ := frame.Params["target"].(string)
		target = strings.TrimSpace(target)
		if !validTmuxTargetRE.MatchString(target) {
			resp.OK = false
			resp.Error = fmt.Sprintf("invalid tmux target %q", target)
			break
		}
		var args []string
		if sock != "" {
			args = append(args, "-L", sock)
		}
		args = append(args, "kill-window", "-t", target)
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
		cmd := exec.CommandContext(ctx, "tmux", args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		cancel()
		if runErr != nil {
			resp.OK = false
			errText := strings.TrimSpace(stderr.String())
			if errText == "" {
				errText = runErr.Error()
			}
			resp.Error = errText
		} else {
			resp.Payload = map[string]any{"killed": target}
		}
	case "worker.read_inspector_data":
		worker, _ := frame.Params["worker"].(string)
		worker = strings.TrimSpace(worker)
		if err := ValidateWorkerName(worker); err != nil {
			resp.OK = false
			resp.Error = err.Error()
			break
		}
		agentName, _ := frame.Params["agent"].(string)
		agentName = strings.ToLower(strings.TrimSpace(agentName))
		if agentName == "" {
			agentName = "agy"
		}
		sid, _ := frame.Params["session_id"].(string)
		sid = strings.TrimSpace(sid)
		if sid != "" && (strings.Contains(sid, "..") || strings.ContainsAny(sid, `/\`) || !validInspectorSID.MatchString(sid)) {
			resp.OK = false
			resp.Error = fmt.Sprintf("invalid session_id %q", sid)
			break
		}
		needInitial, _ := frame.Params["need_initial"].(bool)

		steps := []transcript.LiveStep{}
		subtasks := []transcript.LiveSubtask{}
		if sid != "" {
			switch agentName {
			case "agy":
				if s, sub := transcript.ExtractAgyLiveStepsBySessionID("", sid); len(s) > 0 || len(sub) > 0 {
					if s != nil {
						steps = s
					}
					if sub != nil {
						subtasks = sub
					}
				}
			case "claude", "codex":
				st := transcript.NewStreamer(transcript.StreamerOptions{})
				if tr, err := st.ReadTurns(agentName, sid, transcript.ReadTurnsOptions{}); err == nil {
					if tr.LiveSteps != nil {
						steps = tr.LiveSteps
					}
					if tr.LiveSubtasks != nil {
						subtasks = tr.LiveSubtasks
					}
				}
			}
		}

		initialMD := ""
		if needInitial {
			initPath := filepath.Join(a.RemoteDir, "workers", worker, "initial.md")
			if lfi, err := os.Lstat(initPath); err == nil && lfi.Mode()&os.ModeSymlink == 0 && lfi.Mode().IsRegular() {
				if f, ferr := os.Open(initPath); ferr == nil {
					if raw, rerr := io.ReadAll(io.LimitReader(f, 64*1024)); rerr == nil {
						initialMD = string(raw)
					}
					_ = f.Close()
				}
			}
		}

		resp.Payload = map[string]any{
			"steps":      steps,
			"subtasks":   subtasks,
			"initial_md": initialMD,
		}
	default:
		resp.OK = false
		resp.Error = fmt.Sprintf("unknown host_cmd %q", frame.Method)
	}
	_ = a.writeChannel1(resp)
}

func readMuxLine(r *bufio.Reader) ([]byte, bool, error) {
	var buf []byte
	tooLarge := false
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			if tooLarge && errors.Is(err, io.EOF) {
				return nil, true, nil
			}
			return nil, false, err
		}
		if !tooLarge {
			if len(buf)+len(chunk) > MaxFrameBytes {
				tooLarge = true
				buf = nil // release accumulated bytes immediately while draining to '\n'
			} else {
				buf = append(buf, chunk...)
			}
		}
		if !isPrefix {
			if tooLarge {
				return nil, true, nil
			}
			return buf, false, nil
		}
	}
}

func writeMuxJSON(w io.Writer, frame MuxFrame) error {
	if c, ok := w.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	}
	b, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}
