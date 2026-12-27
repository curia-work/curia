package remote

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/uds"
	"github.com/curia-work/curia/internal/umb"
	"golang.org/x/crypto/ssh"
)

// Dispatcher handles authenticated Channel 1 RPC frames on the local daemon side.
type Dispatcher interface {
	HandleUnary(ctx context.Context, frame MuxFrame) MuxFrame
	HandleWatch(ctx context.Context, frame MuxFrame, send func(MuxFrame) error, ackCh <-chan MuxFrame)
}

// LocalUDSDispatcher routes authenticated Channel 1 frames directly into an in-process
// `*uds.Server` with ZERO per-worker child processes.
type LocalUDSDispatcher struct {
	Server *uds.Server
}

func (d *LocalUDSDispatcher) HandleUnary(_ context.Context, frame MuxFrame) MuxFrame {
	resp := MuxFrame{
		V:        ProtocolVersion,
		StreamID: frame.StreamID,
		Dir:      "l2r",
		Kind:     "response",
	}
	if d == nil || d.Server == nil {
		resp.OK = false
		resp.ReturnCode = 1
		resp.Error = "local UDS server unavailable"
		return resp
	}

	p := frame.Params
	if p == nil {
		p = map[string]any{}
	}

	switch frame.Method {
	case "agent.heartbeat", "health.ping":
		udsResp := d.Server.DispatchUnary(uds.Request{
			V:      uds.ProtocolVersion,
			ID:     frame.StreamID,
			Method: "health.ping",
		})
		resp.OK = udsResp.Error == nil
		resp.ReturnCode = udsResp.ExitCode
		if m, ok := udsResp.Result.(map[string]any); ok {
			resp.Payload = m
		}
		if udsResp.Error != nil {
			resp.Error = udsResp.Error.Message
		}
		return resp

	case "report":
		body, _ := p["body"].(string)
		if body == "" {
			body, _ = p["text"].(string)
		}
		convID, _ := p["conv_id"].(string)
		if convID == "" {
			convID, _ = p["conv"].(string)
		}
		udsResp := d.Server.DispatchUnary(uds.Request{
			V:      uds.ProtocolVersion,
			ID:     frame.StreamID,
			Method: "report.submit",
			Params: map[string]any{
				"name":    frame.Worker,
				"body":    body,
				"conv_id": convID,
			},
			Ctx: &uds.RequestContext{Worker: frame.Worker, ConvID: convID},
		})
		return udsToMuxResponse(frame.StreamID, udsResp)

	case "hook":
		ev, _ := p["event"].(string)
		stdinJSON, _ := p["stdin_json"].(map[string]any)
		if stdinJSON == nil {
			stdinJSON = map[string]any{}
		}
		if rawStdin, ok := p["stdin"].(string); ok && strings.TrimSpace(rawStdin) != "" && len(stdinJSON) == 0 {
			_ = json.Unmarshal([]byte(rawStdin), &stdinJSON)
		}
		if rc, ok := p["rc"]; ok && rc != nil {
			stdinJSON["rc"] = fmt.Sprint(rc)
		}
		udsResp := d.Server.DispatchUnary(uds.Request{
			V:      uds.ProtocolVersion,
			ID:     frame.StreamID,
			Method: "hook.invoke",
			Params: map[string]any{
				"event":      ev,
				"name":       frame.Worker,
				"stdin_json": stdinJSON,
			},
			Ctx: &uds.RequestContext{Worker: frame.Worker},
		})
		return udsToMuxResponse(frame.StreamID, udsResp)

	case "statusline.query", "statusline":
		payload, _ := p["payload"].(map[string]any)
		// Hardening: ignore remote-supplied agy_data_dir so remote workers cannot probe local paths.
		udsParams := map[string]any{
			"payload":  payload,
			"worker":   frame.Worker,
			"no_color": p["no_color"],
		}
		if v, ok := p["ctx_warn_tokens"]; ok {
			udsParams["ctx_warn_tokens"] = v
		}
		udsResp := d.Server.DispatchUnary(uds.Request{
			V:      uds.ProtocolVersion,
			ID:     frame.StreamID,
			Method: "statusline.render",
			Params: udsParams,
			Ctx:    &uds.RequestContext{Worker: frame.Worker},
		})
		out := udsToMuxResponse(frame.StreamID, udsResp)
		if out.Payload != nil {
			if rendered, ok := out.Payload["output"].(string); ok && out.Stdout == "" {
				out.Stdout = rendered
			}
		}
		return out

	default:
		resp.OK = false
		resp.ReturnCode = 1
		resp.Error = fmt.Sprintf("unsupported remote method %q", frame.Method)
		return resp
	}
}

func (d *LocalUDSDispatcher) HandleWatch(ctx context.Context, frame MuxFrame, send func(MuxFrame) error, ackCh <-chan MuxFrame) {
	if d == nil || d.Server == nil {
		_ = send(MuxFrame{
			V:          ProtocolVersion,
			StreamID:   frame.StreamID,
			Dir:        "l2r",
			Kind:       "stream_end",
			OK:         false,
			ReturnCode: 1,
			Error:      "local UDS server unavailable",
		})
		return
	}
	p := map[string]any{}
	for k, v := range frame.Params {
		p[k] = v
	}
	// Strictly bind watch owner to the authenticated worker!
	p["owner"] = "worker:" + frame.Worker

	convID, _ := p["conv_id"].(string)
	if convID == "" {
		convID, _ = p["conv"].(string)
	}

	outcome, err := d.Server.SubscribeWatch(ctx, uds.Request{
		V:      uds.ProtocolVersion,
		ID:     frame.StreamID,
		Method: "watch.subscribe",
		Params: p,
		Ctx:    &uds.RequestContext{Worker: frame.Worker, ConvID: convID},
	}, uds.WatchStreamCallbacks{
		OnReady: func(owner string, heldByOther bool) error {
			return send(MuxFrame{
				V:        ProtocolVersion,
				StreamID: frame.StreamID,
				Dir:      "l2r",
				Kind:     "stream_ready",
				OK:       true,
				Payload:  map[string]any{"owner": owner, "held_by_other": heldByOther},
			})
		},
		OnEvent: func(eventIDs []int64, kind, formatted string, events []umb.Event) error {
			return send(MuxFrame{
				V:        ProtocolVersion,
				StreamID: frame.StreamID,
				Dir:      "l2r",
				Kind:     "stream_event",
				OK:       true,
				Payload: map[string]any{
					"event_ids": eventIDs,
					"kind":      kind,
					"formatted": formatted,
					"events":    events,
				},
			})
		},
		WaitAck: func(ackCtx context.Context) ([]int64, error) {
			select {
			case ackFrame, ok := <-ackCh:
				if !ok {
					return nil, errors.New("watch ack channel closed")
				}
				if ackFrame.Method == "watch.cancel" {
					return nil, errors.New("watch cancelled before ack")
				}
				return extractInt64List(ackFrame.Params, "event_ids"), nil
			case <-ackCtx.Done():
				return nil, ackCtx.Err()
			}
		},
	})

	if err != nil && outcome == nil {
		_ = send(MuxFrame{
			V:          ProtocolVersion,
			StreamID:   frame.StreamID,
			Dir:        "l2r",
			Kind:       "stream_end",
			OK:         false,
			ReturnCode: 1,
			Error:      err.Error(),
		})
		return
	}
	if outcome != nil {
		_ = send(MuxFrame{
			V:          ProtocolVersion,
			StreamID:   frame.StreamID,
			Dir:        "l2r",
			Kind:       "stream_end",
			OK:         true,
			ReturnCode: outcome.ExitCode,
			Stderr:     outcome.Stderr,
			Payload:    map[string]any{"reason": outcome.Reason},
		})
	}
}

func udsToMuxResponse(streamID uint64, u uds.Response) MuxFrame {
	out := MuxFrame{
		V:          ProtocolVersion,
		StreamID:   streamID,
		Dir:        "l2r",
		Kind:       "response",
		OK:         u.Error == nil,
		ReturnCode: u.ExitCode,
		Stderr:     u.Stderr,
	}
	if u.Error != nil {
		out.Error = u.Error.Message
		if out.ReturnCode == 0 {
			out.ReturnCode = 1
		}
		return out
	}
	if m, ok := u.Result.(map[string]any); ok {
		out.Payload = m
		if s, ok := m["stdout"].(string); ok {
			out.Stdout = s
		}
		if s, ok := m["stderr"].(string); ok && s != "" {
			out.Stderr = s
		}
	}
	return out
}

// HostMuxOptions configures a single host-level Go SSH multiplexer (`HostMux`).
type HostMuxOptions struct {
	Target              string
	Dial                DialOptions
	Dispatcher          Dispatcher
	Deploy              *DeployOptions // nil = skip automatic SFTP binary deploy
	RemoteDir           string         // default: "~/.curia-remote"
	RemoteBinaryPath    string         // default: "~/.curia-remote/bin/curia"
	RemoteAgentSock     string         // optional explicit --sock passed to remote-agent
	EnableChannel1      *bool          // default: true
	EnableChannel2      bool           // attach persistent tmux -C -u Channel 2
	RemoteTmuxSession   string         // default: "curia-remote"
	RemoteTmuxBin       string         // default: "tmux"
	KeepaliveInterval   time.Duration  // default: 15s (or ServerAliveInterval)
	KeepaliveMaxMissed  int            // default: 3
	AutoReconnect       bool           // default: true
	ReconnectBaseDelay  time.Duration  // default: 500ms
	ReconnectMaxDelay   time.Duration  // default: 10s
	OnStateChange       func(connected bool, reason string)
}

type activeWatchSession struct {
	worker string
	cancel context.CancelFunc
	ackCh  chan MuxFrame
}

// HostMux maintains STRICTLY ONE persistent Go `golang.org/x/crypto/ssh` connection
// per remote host, multiplexing:
//   - SFTP subsystem (atomic SHA-256 zero-Python binary deploy & secret staging)
//   - Channel 1 (reverse multiplexed NDJSON RPC stream from `curia remote-agent --stdio`)
//   - Channel 2 (persistent `tmux -C -u` control stream via internal/tmuxcc)
// with keepalive, exponential backoff reconnect, strict per-worker AuthGate isolation,
// and zero-goroutine-leak graceful shutdown.
type HostMux struct {
	opts     HostMuxOptions
	resolved ResolvedSSHConfig
	auth     *AuthGate

	rootCtx    context.Context
	rootCancel context.CancelFunc

	connectMu      sync.Mutex
	mu             sync.Mutex
	closed         bool
	started        bool
	connected      bool
	connGeneration uint64
	connectCount   int64
	lastErr        string
	bundle         *sshConnBundle
	ch1Session     *ssh.Session
	ch1Stdin       io.WriteCloser
	ch1WriteMu     sync.Mutex
	ch2Client      *tmuxcc.Client
	ch2Session     *ssh.Session
	sessionCtx     context.Context
	sessionCancel  context.CancelFunc

	watches      map[uint64]*activeWatchSession
	hostCmdSeq   uint64
	hostCmdWait  map[uint64]chan MuxFrame
	errWriteSem  chan struct{}

	reconnectCh chan struct{}
	wg          sync.WaitGroup
}

// NewHostMux creates a HostMux for a remote host target.
func NewHostMux(opts HostMuxOptions) (*HostMux, error) {
	cfg := opts.Dial.SSHConfig
	if cfg == nil {
		cfg = LoadDefaultSSHConfig()
		opts.Dial.SSHConfig = cfg
	}
	resolved, err := cfg.Resolve(opts.Target)
	if err != nil {
		return nil, err
	}
	if opts.KeepaliveInterval <= 0 {
		if resolved.ServerAliveInterval > 0 {
			opts.KeepaliveInterval = resolved.ServerAliveInterval
		} else {
			opts.KeepaliveInterval = DefaultKeepaliveInterval
		}
	}
	if opts.KeepaliveMaxMissed <= 0 {
		if resolved.ServerAliveCountMax > 0 {
			opts.KeepaliveMaxMissed = resolved.ServerAliveCountMax
		} else {
			opts.KeepaliveMaxMissed = DefaultKeepaliveCountMax
		}
	}
	if opts.ReconnectBaseDelay <= 0 {
		opts.ReconnectBaseDelay = 500 * time.Millisecond
	}
	if opts.ReconnectMaxDelay <= 0 {
		opts.ReconnectMaxDelay = 10 * time.Second
	}
	if opts.RemoteTmuxSession == "" {
		opts.RemoteTmuxSession = DefaultRemoteTmuxSession
	}
	if opts.RemoteTmuxBin == "" {
		opts.RemoteTmuxBin = "tmux"
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	return &HostMux{
		opts:        opts,
		resolved:    resolved,
		auth:        NewAuthGate(resolved.CanonicalHostKey()),
		rootCtx:     rootCtx,
		rootCancel:  rootCancel,
		watches:     map[uint64]*activeWatchSession{},
		hostCmdWait: map[uint64]chan MuxFrame{},
		errWriteSem: make(chan struct{}, 64),
		reconnectCh: make(chan struct{}, 1),
	}, nil
}

// HostKey returns the canonical host identity key.
func (m *HostMux) HostKey() string { return m.resolved.CanonicalHostKey() }

// ResolvedConfig returns the resolved OpenSSH configuration.
func (m *HostMux) ResolvedConfig() ResolvedSSHConfig { return m.resolved }

// Auth returns the per-host worker AuthGate.
func (m *HostMux) Auth() *AuthGate { return m.auth }

// Connected reports whether the host SSH connection and channels are currently active.
func (m *HostMux) Connected() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.connected && !m.closed
}

// ConnectCount returns the total number of successful SSH connections established (initial + reconnects).
func (m *HostMux) ConnectCount() int64 {
	return atomic.LoadInt64(&m.connectCount)
}

// Tmux returns the Channel 2 `*tmuxcc.Client` if Channel 2 is attached (may be nil).
func (m *HostMux) Tmux() *tmuxcc.Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ch2Client
}

// SSHClient returns the active underlying `*ssh.Client` (nil if disconnected).
func (m *HostMux) SSHClient() *ssh.Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bundle == nil {
		return nil
	}
	return m.bundle.Client
}

// Status returns a JSON-serializable status snapshot of this HostMux.
func (m *HostMux) Status() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return map[string]any{
		"target":        m.opts.Target,
		"host_key":      m.HostKey(),
		"address":       m.resolved.Address(),
		"user":          m.resolved.User,
		"connected":     m.connected,
		"connect_count": atomic.LoadInt64(&m.connectCount),
		"workers":       m.auth.Workers(),
		"tmux_attached": m.ch2Client != nil && m.ch2Client.Connected(),
		"last_error":    m.lastErr,
	}
}

// Connect establishes the single host-level SSH connection, deploys the remote binary if configured,
// opens Channel 1 (`curia remote-agent --stdio`) and optionally Channel 2 (`tmux -C -u`),
// and starts the keepalive + reconnect supervisor loops.
// Safe to call concurrently; if already connected it returns nil immediately.
func (m *HostMux) Connect(ctx context.Context) error {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("hostmux is closed")
	}
	if m.connected {
		m.mu.Unlock()
		return nil
	}
	alreadyStarted := m.started
	m.started = true
	m.mu.Unlock()

	if err := m.establishOnce(ctx); err != nil {
		if !alreadyStarted {
			m.mu.Lock()
			m.started = false
			m.mu.Unlock()
		}
		return err
	}
	if !alreadyStarted && m.opts.AutoReconnect {
		m.wg.Add(1)
		go m.reconnectLoop()
	}
	return nil
}

func (m *HostMux) establishOnce(ctx context.Context) error {
	dialCtx := ctx
	if dialCtx == nil {
		dialCtx = m.rootCtx
	}
	bundle, _, err := DialSSH(dialCtx, m.opts.Target, m.opts.Dial)
	if err != nil {
		m.mu.Lock()
		m.lastErr = err.Error()
		m.mu.Unlock()
		return err
	}

	// Optional SFTP SHA-256 atomic binary deployment before opening Channel 1.
	remoteBin := m.opts.RemoteBinaryPath
	if m.opts.Deploy != nil {
		depRes, depErr := EnsureRemoteBinary(dialCtx, bundle.Client, *m.opts.Deploy)
		if depErr != nil {
			_ = bundle.Close()
			m.mu.Lock()
			m.lastErr = depErr.Error()
			m.mu.Unlock()
			return fmt.Errorf("deploy remote binary: %w", depErr)
		}
		if remoteBin == "" {
			remoteBin = depRes.RemoteBinaryPath
		}
	}
	if remoteBin == "" {
		remoteBin = "$HOME/" + DefaultRemoteDirName + "/bin/curia"
	}

	sessCtx, sessCancel := context.WithCancel(m.rootCtx)

	// Open Channel 1: reverse multiplexed RPC stream (`curia remote-agent --stdio`).
	enableCh1 := m.opts.EnableChannel1 == nil || *m.opts.EnableChannel1
	var (
		ch1Sess   *ssh.Session
		ch1Stdin  io.WriteCloser
		ch1Stdout io.Reader
		ch1Stderr io.Reader
	)
	if enableCh1 {
		ch1Sess, err = bundle.Client.NewSession()
		if err != nil {
			sessCancel()
			_ = bundle.Close()
			return fmt.Errorf("open Channel 1 session: %w", err)
		}
		ch1Stdin, err = ch1Sess.StdinPipe()
		if err != nil {
			_ = ch1Sess.Close()
			sessCancel()
			_ = bundle.Close()
			return fmt.Errorf("Channel 1 stdin pipe: %w", err)
		}
		ch1Stdout, err = ch1Sess.StdoutPipe()
		if err != nil {
			_ = ch1Sess.Close()
			sessCancel()
			_ = bundle.Close()
			return fmt.Errorf("Channel 1 stdout pipe: %w", err)
		}
		ch1Stderr, _ = ch1Sess.StderrPipe()

		agentCmd := buildRemoteAgentCmd(remoteBin, m.opts.RemoteDir, m.opts.RemoteAgentSock)
		if err := ch1Sess.Start(agentCmd); err != nil {
			_ = ch1Sess.Close()
			sessCancel()
			_ = bundle.Close()
			return fmt.Errorf("start Channel 1 remote-agent (%s): %w", agentCmd, err)
		}
	}

	// Optional Channel 2: persistent remote `tmux -C -u` control stream.
	var (
		ch2Sess   *ssh.Session
		ch2Client *tmuxcc.Client
	)
	if m.opts.EnableChannel2 {
		ch2Sess, ch2Client, err = m.openChannel2(bundle.Client)
		if err != nil {
			if ch1Sess != nil {
				_ = ch1Sess.Close()
			}
			sessCancel()
			_ = bundle.Close()
			return fmt.Errorf("open Channel 2 tmux -C: %w", err)
		}
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		if ch2Client != nil {
			_ = ch2Client.Close()
		}
		if ch1Sess != nil {
			_ = ch1Sess.Close()
		}
		sessCancel()
		_ = bundle.Close()
		return errors.New("hostmux closed during connect")
	}
	m.connGeneration++
	gen := m.connGeneration
	m.bundle = bundle
	m.ch1Session = ch1Sess
	m.ch1Stdin = ch1Stdin
	m.ch2Session = ch2Sess
	m.ch2Client = ch2Client
	m.sessionCtx = sessCtx
	m.sessionCancel = sessCancel
	m.connected = true
	m.lastErr = ""
	onState := m.opts.OnStateChange
	m.mu.Unlock()

	atomic.AddInt64(&m.connectCount, 1)

	if onState != nil {
		onState(true, "connected")
	}

	if enableCh1 {
		m.wg.Add(1)
		go m.channel1ReadLoop(sessCtx, gen, ch1Stdout, ch1Sess)
		if ch1Stderr != nil {
			m.wg.Add(1)
			go func(r io.Reader) {
				defer m.wg.Done()
				_, _ = io.Copy(io.Discard, r)
			}(ch1Stderr)
		}
	}

	// Keepalive + underlying SSH connection watcher.
	m.wg.Add(1)
	go m.keepaliveLoop(sessCtx, gen, bundle.Client)

	return nil
}

func buildRemoteAgentCmd(remoteBin, remoteDir, sockPath string) string {
	var quotedBin string
	if strings.HasPrefix(remoteBin, "$HOME/") {
		quotedBin = `"$HOME"/` + shellQuote(strings.TrimPrefix(remoteBin, "$HOME/"))
	} else {
		quotedBin = shellQuote(remoteBin)
	}
	args := []string{quotedBin, "remote-agent", "--stdio"}
	if remoteDir != "" {
		args = append(args, "--remote-dir", shellQuote(remoteDir))
	}
	if sockPath != "" {
		args = append(args, "--sock", shellQuote(sockPath))
	}
	return strings.Join(args, " ")
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (m *HostMux) openChannel2(client *ssh.Client) (*ssh.Session, *tmuxcc.Client, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		return nil, nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		return nil, nil, err
	}
	stderr, _ := sess.StderrPipe()

	cmd := fmt.Sprintf("%s -C -u new-session -A -s %s", shellQuote(m.opts.RemoteTmuxBin), shellQuote(m.opts.RemoteTmuxSession))
	if err := sess.Start(cmd); err != nil {
		_ = sess.Close()
		return nil, nil, err
	}

	tmClient := tmuxcc.Attach(tmuxcc.Stream{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
		Close: func() error {
			_ = stdin.Close()
			return sess.Close()
		},
	})
	initCtx, initCancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = tmClient.SetIgnoreSize(initCtx, true)
	initCancel()
	return sess, tmClient, nil
}

// AttachTmux opens Channel 2 (`tmux -C -u`) lazily on an already-connected HostMux.
func (m *HostMux) AttachTmux() (*tmuxcc.Client, error) {
	m.mu.Lock()
	if m.closed || !m.connected || m.bundle == nil {
		m.mu.Unlock()
		return nil, errors.New("hostmux is not connected")
	}
	if m.ch2Client != nil && m.ch2Client.Connected() {
		c := m.ch2Client
		m.mu.Unlock()
		return c, nil
	}
	client := m.bundle.Client
	m.mu.Unlock()

	sess, tmClient, err := m.openChannel2(client)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = tmClient.Close()
		return nil, errors.New("hostmux closed")
	}
	m.ch2Session = sess
	m.ch2Client = tmClient
	m.opts.EnableChannel2 = true
	m.mu.Unlock()
	return tmClient, nil
}

// SendHostCommand sends an `l2r` `host_cmd` frame to `curia remote-agent` over Channel 1
// and waits for its response.
func (m *HostMux) SendHostCommand(ctx context.Context, method string, params map[string]any) (*MuxFrame, error) {
	id := atomic.AddUint64(&m.hostCmdSeq, 1) | (1 << 63) // high bit separates l2r host_cmd IDs from r2l IDs
	waitCh := make(chan MuxFrame, 1)

	m.mu.Lock()
	if m.closed || !m.connected || m.ch1Stdin == nil || m.sessionCtx == nil {
		m.mu.Unlock()
		return nil, errors.New("hostmux Channel 1 not connected")
	}
	sessCtx := m.sessionCtx
	m.hostCmdWait[id] = waitCh
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.hostCmdWait, id)
		m.mu.Unlock()
	}()

	err := m.writeChannel1(MuxFrame{
		V:        ProtocolVersion,
		StreamID: id,
		Dir:      "l2r",
		Kind:     "host_cmd",
		Method:   method,
		Params:   params,
	})
	if err != nil {
		return nil, err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case resp := <-waitCh:
		return &resp, nil
	case <-sessCtx.Done():
		return nil, errors.New("hostmux disconnected while awaiting host_cmd response")
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-m.rootCtx.Done():
		return nil, errors.New("hostmux closed")
	}
}

func (m *HostMux) writeChannel1(frame MuxFrame) error {
	b, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	b = append(b, '\n')

	m.ch1WriteMu.Lock()
	defer m.ch1WriteMu.Unlock()

	m.mu.Lock()
	w := m.ch1Stdin
	m.mu.Unlock()
	if w == nil {
		return errors.New("Channel 1 stdin closed")
	}
	_, err = w.Write(b)
	return err
}

func (m *HostMux) channel1ReadLoop(sessCtx context.Context, gen uint64, stdout io.Reader, sess *ssh.Session) {
	defer m.wg.Done()
	reader := bufio.NewReaderSize(stdout, 64*1024)

	for {
		line, tooLarge, err := readMuxLine(reader)
		if err != nil {
			break
		}
		if tooLarge || len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var frame MuxFrame
		if err := json.Unmarshal(line, &frame); err != nil {
			continue
		}

		// Check if this is a response to an l2r host_cmd we initiated.
		if frame.Kind == "response" && (frame.StreamID&(1<<63)) != 0 {
			m.mu.Lock()
			ch := m.hostCmdWait[frame.StreamID]
			m.mu.Unlock()
			if ch != nil {
				select {
				case ch <- frame:
				default:
				}
			}
			continue
		}

		// Mandatory security boundary: verify EVERY inbound r2l frame!
		// Write auth-failure responses asynchronously (bounded) so slow peers cannot backpressure-stall channel1ReadLoop.
		if authErr := m.auth.AuthorizeFrame(&frame); authErr != nil {
			errResp := MuxFrame{
				V:          ProtocolVersion,
				StreamID:   frame.StreamID,
				Dir:        "l2r",
				Kind:       "response",
				OK:         false,
				ReturnCode: 1,
				Error:      authErr.Error(),
			}
			select {
			case m.errWriteSem <- struct{}{}:
				m.wg.Add(1)
				go func(resp MuxFrame) {
					defer m.wg.Done()
					defer func() { <-m.errWriteSem }()
					_ = m.writeChannel1(resp)
				}(errResp)
			default:
			}
			continue
		}

		switch frame.Method {
		case "watch.ack":
			m.mu.Lock()
			ws := m.watches[frame.StreamID]
			m.mu.Unlock()
			if ws != nil && ws.worker == frame.Worker {
				select {
				case ws.ackCh <- frame:
				default:
				}
			}

		case "watch.cancel":
			m.mu.Lock()
			ws := m.watches[frame.StreamID]
			if ws != nil && ws.worker == frame.Worker {
				delete(m.watches, frame.StreamID)
			} else {
				ws = nil
			}
			m.mu.Unlock()
			if ws != nil {
				ws.cancel()
			}

		case "watch.subscribe":
			wCtx, wCancel := context.WithCancel(sessCtx)
			ws := &activeWatchSession{
				worker: frame.Worker,
				cancel: wCancel,
				ackCh:  make(chan MuxFrame, 4),
			}
			m.mu.Lock()
			m.watches[frame.StreamID] = ws
			m.mu.Unlock()

			m.wg.Add(1)
			go func(f MuxFrame, s *activeWatchSession, c context.Context) {
				defer m.wg.Done()
				defer func() {
					s.cancel()
					m.mu.Lock()
					if m.watches[f.StreamID] == s {
						delete(m.watches, f.StreamID)
					}
					m.mu.Unlock()
				}()
				if m.opts.Dispatcher != nil {
					m.opts.Dispatcher.HandleWatch(c, f, m.writeChannel1, s.ackCh)
				}
			}(frame, ws, wCtx)

		default:
			// Unary RPC dispatched concurrently so no slow request causes head-of-line blocking.
			m.wg.Add(1)
			go func(f MuxFrame) {
				defer m.wg.Done()
				var resp MuxFrame
				if m.opts.Dispatcher != nil {
					resp = m.opts.Dispatcher.HandleUnary(sessCtx, f)
				} else {
					resp = MuxFrame{
						V:          ProtocolVersion,
						StreamID:   f.StreamID,
						Dir:        "l2r",
						Kind:       "response",
						OK:         false,
						ReturnCode: 1,
						Error:      "no dispatcher configured",
					}
				}
				_ = m.writeChannel1(resp)
			}(frame)
		}
	}

	_ = sess.Wait()
	m.handleDisconnect(gen, "channel 1 EOF")
}

func (m *HostMux) keepaliveLoop(sessCtx context.Context, gen uint64, client *ssh.Client) {
	defer m.wg.Done()

	waitDone := make(chan error, 1)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		waitDone <- client.Wait()
	}()

	ticker := time.NewTicker(m.opts.KeepaliveInterval)
	defer ticker.Stop()

	missed := 0
	for {
		select {
		case <-sessCtx.Done():
			return
		case err := <-waitDone:
			reason := "ssh connection closed"
			if err != nil {
				reason = err.Error()
			}
			m.handleDisconnect(gen, reason)
			return
		case <-ticker.C:
			kaDone := make(chan error, 1)
			m.wg.Add(1)
			go func() {
				defer m.wg.Done()
				_, _, err := client.SendRequest("keepalive@curia.work", true, nil)
				kaDone <- err
			}()
			kaTimeout := m.opts.KeepaliveInterval
			if kaTimeout > 10*time.Second {
				kaTimeout = 10 * time.Second
			}
			select {
			case err := <-kaDone:
				if err != nil {
					missed++
				} else {
					missed = 0
				}
			case <-time.After(kaTimeout):
				missed++
			case <-sessCtx.Done():
				return
			}
			if missed >= m.opts.KeepaliveMaxMissed {
				m.handleDisconnect(gen, fmt.Sprintf("keepalive missed %d consecutive replies", missed))
				return
			}
		}
	}
}

func (m *HostMux) handleDisconnect(gen uint64, reason string) {
	m.mu.Lock()
	if m.closed || m.connGeneration != gen || !m.connected {
		m.mu.Unlock()
		return
	}
	m.connected = false
	m.lastErr = reason
	sessCancel := m.sessionCancel
	bundle := m.bundle
	ch1Sess := m.ch1Session
	ch1Stdin := m.ch1Stdin
	ch2Client := m.ch2Client
	m.bundle = nil
	m.ch1Session = nil
	m.ch1Stdin = nil
	m.ch2Session = nil
	m.ch2Client = nil
	m.sessionCtx = nil
	m.sessionCancel = nil

	for id, ws := range m.watches {
		ws.cancel()
		delete(m.watches, id)
	}
	// Never close hostCmdWait channels here (channel1ReadLoop may concurrently send);
	// cancelling sessCancel/rootCancel unblocks all SendHostCommand waiters cleanly.
	for id := range m.hostCmdWait {
		delete(m.hostCmdWait, id)
	}
	onState := m.opts.OnStateChange
	autoReconnect := m.opts.AutoReconnect
	m.mu.Unlock()

	if sessCancel != nil {
		sessCancel()
	}
	if ch2Client != nil {
		_ = ch2Client.Close()
	}
	if ch1Stdin != nil {
		m.ch1WriteMu.Lock()
		_ = ch1Stdin.Close()
		m.ch1WriteMu.Unlock()
	}
	if ch1Sess != nil {
		_ = ch1Sess.Close()
	}
	if bundle != nil {
		_ = bundle.Close()
	}

	if onState != nil {
		onState(false, reason)
	}
	if autoReconnect {
		select {
		case m.reconnectCh <- struct{}{}:
		default:
		}
	}
}

func (m *HostMux) reconnectLoop() {
	defer m.wg.Done()
	for {
		select {
		case <-m.rootCtx.Done():
			return
		case <-m.reconnectCh:
		}

		delay := m.opts.ReconnectBaseDelay
		for {
			select {
			case <-m.rootCtx.Done():
				return
			default:
			}
			if m.Connected() {
				break
			}
			// Apply +/- 20% jitter.
			jitterRange := int64(delay / 5)
			waitDur := delay
			if jitterRange > 0 {
				waitDur = delay - time.Duration(jitterRange) + time.Duration(rand.Int64N(2*jitterRange))
			}
			timer := time.NewTimer(waitDur)
			select {
			case <-m.rootCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			dialCtx, cancel := context.WithTimeout(m.rootCtx, m.resolved.ConnectTimeout)
			err := m.establishOnce(dialCtx)
			cancel()
			if err == nil {
				break
			}
			delay *= 2
			if delay > m.opts.ReconnectMaxDelay {
				delay = m.opts.ReconnectMaxDelay
			}
		}
	}
}

// Close gracefully terminates all channels, cancels active watches, closes the SSH connection
// (and any ProxyJump hops), and waits for ALL goroutines to exit (0 goroutine leaks).
func (m *HostMux) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.connected = false
	sessCancel := m.sessionCancel
	bundle := m.bundle
	ch1Sess := m.ch1Session
	ch1Stdin := m.ch1Stdin
	ch2Client := m.ch2Client
	m.bundle = nil
	m.ch1Session = nil
	m.ch1Stdin = nil
	m.ch2Session = nil
	m.ch2Client = nil
	m.sessionCtx = nil
	m.sessionCancel = nil

	for id, ws := range m.watches {
		ws.cancel()
		delete(m.watches, id)
	}
	// Never close hostCmdWait channels here (channel1ReadLoop may concurrently send);
	// cancelling sessCancel/rootCancel unblocks all SendHostCommand waiters cleanly.
	for id := range m.hostCmdWait {
		delete(m.hostCmdWait, id)
	}
	m.mu.Unlock()

	m.rootCancel()
	if sessCancel != nil {
		sessCancel()
	}
	if ch2Client != nil {
		_ = ch2Client.Close()
	}
	if ch1Stdin != nil {
		m.ch1WriteMu.Lock()
		_ = ch1Stdin.Close()
		m.ch1WriteMu.Unlock()
	}
	if ch1Sess != nil {
		_ = ch1Sess.Close()
	}
	var err error
	if bundle != nil {
		err = bundle.Close()
	}
	m.wg.Wait()
	return err
}

// Manager maintains strictly one HostMux per canonical remote host inside the local daemon.
type Manager struct {
	mu    sync.Mutex
	hosts map[string]*HostMux
}

// NewManager creates a host-level multiplexer manager.
func NewManager() *Manager {
	return &Manager{hosts: map[string]*HostMux{}}
}

// GetOrCreate returns the existing HostMux for target's canonical host_key, or creates one.
func (mgr *Manager) GetOrCreate(opts HostMuxOptions) (*HostMux, bool, error) {
	candidate, err := NewHostMux(opts)
	if err != nil {
		return nil, false, err
	}
	key := candidate.HostKey()

	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	if existing, ok := mgr.hosts[key]; ok {
		_ = candidate.Close()
		return existing, false, nil
	}
	mgr.hosts[key] = candidate
	return candidate, true, nil
}

// Keys returns the canonical host keys of all currently managed HostMux instances.
func (mgr *Manager) Keys() []string {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	out := make([]string, 0, len(mgr.hosts))
	for k := range mgr.hosts {
		out = append(out, k)
	}
	return out
}

// Get returns the HostMux registered for hostKey, or nil if not present.
func (mgr *Manager) Get(hostKey string) *HostMux {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	return mgr.hosts[hostKey]
}

// Remove closes and unregisters the HostMux for hostKey (no-op if absent).
func (mgr *Manager) Remove(hostKey string) {
	mgr.mu.Lock()
	h, ok := mgr.hosts[hostKey]
	if ok {
		delete(mgr.hosts, hostKey)
	}
	mgr.mu.Unlock()
	if ok && h != nil {
		_ = h.Close()
	}
}

// List returns status snapshots for all managed hosts.
func (mgr *Manager) List() []map[string]any {
	mgr.mu.Lock()
	muxes := make([]*HostMux, 0, len(mgr.hosts))
	for _, h := range mgr.hosts {
		muxes = append(muxes, h)
	}
	mgr.mu.Unlock()

	out := make([]map[string]any, 0, len(muxes))
	for _, h := range muxes {
		out = append(out, h.Status())
	}
	return out
}

// CloseAll shuts down all HostMux instances cleanly.
func (mgr *Manager) CloseAll() {
	mgr.mu.Lock()
	muxes := make([]*HostMux, 0, len(mgr.hosts))
	for k, h := range mgr.hosts {
		muxes = append(muxes, h)
		delete(mgr.hosts, k)
	}
	mgr.mu.Unlock()
	for _, h := range muxes {
		_ = h.Close()
	}
}
