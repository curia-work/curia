package uds

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/statusline"
	"github.com/curia-work/curia/internal/umb"
	"golang.org/x/sys/unix"
)

const (
	MaxConcurrentConns = 512
	WriteTimeout       = 5 * time.Second
)

var umaskMu sync.Mutex

type activeWatcher struct {
	id     uint64
	convID string
	cancel context.CancelFunc
	done   chan struct{}
}

// Server is the UDS Control Server implementing curia.uds.control-rpc.v1.
type Server struct {
	Home                    string
	SocketPath              string
	Service                 *Service
	OnRemoteSync            func(ctx context.Context, params map[string]any) (map[string]any, error)
	OnRemoteSyncAttachments func(ctx context.Context, params map[string]any) (map[string]any, error)
	OnWorkerSpawn           func(ctx context.Context, params map[string]any) (map[string]any, int, error)
	OnWorkerWake            func(ctx context.Context, params map[string]any) (map[string]any, int, error)
	OnWorkerClose           func(ctx context.Context, params map[string]any) (map[string]any, int, error)
	OnWorkerShelve          func(ctx context.Context, params map[string]any) (map[string]any, int, error)
	OnWorkerLeftovers       func(ctx context.Context, params map[string]any) (map[string]any, int, error)
	OnWatcherChange         func(owner string, active bool)
	OnSecretaryStart        func(ctx context.Context, params map[string]any) (map[string]any, int, error)

	startedAt time.Time
	ln        net.Listener

	mu       sync.Mutex
	closed   bool
	bound    bool
	nextWID  uint64
	watchers map[string]*activeWatcher
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
}

// NewServer constructs a UDS Control Server for home (and optional explicit socket path).
func NewServer(home, sockPath string) *Server {
	if home == "" {
		home = config.DefaultHome()
	}
	if sockPath == "" {
		sockPath = config.ResolveControlSocketPath(home)
	}
	svc := NewService(home)
	srv := &Server{
		Home:       home,
		SocketPath: sockPath,
		Service:    svc,
		startedAt:  time.Now(),
		watchers:   map[string]*activeWatcher{},
		conns:      map[net.Conn]struct{}{},
	}
	svc.HasActiveWatcher = srv.hasWatcher
	return srv
}

func (s *Server) hasWatcher(owner string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.watchers[owner] != nil
}

// HasActiveWatcher reports whether owner currently holds an in-process streaming watcher.
func (s *Server) HasActiveWatcher(owner string) bool {
	return s.hasWatcher(owner)
}

// Start binds the Unix domain socket atomically under umask(0o077) + mode 0600 and begins serving.
func (s *Server) Start() error {
	if err := os.MkdirAll(filepath.Dir(s.SocketPath), 0o700); err != nil {
		return err
	}

	// Safe pre-bind check: NEVER remove non-socket files/dirs/symlinks or live/ambiguous sockets.
	if fi, err := os.Lstat(s.SocketPath); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to overwrite non-socket path %s (mode %v)", s.SocketPath, fi.Mode())
		}
		c, dialErr := net.DialTimeout("unix", s.SocketPath, 100*time.Millisecond)
		if dialErr == nil {
			_ = c.Close()
			return fmt.Errorf("UDS server already listening on %s", s.SocketPath)
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, syscall.ENOENT) {
			return fmt.Errorf("existing socket %s is not stale: %w", s.SocketPath, dialErr)
		}
		if err := os.Remove(s.SocketPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale socket %s: %w", s.SocketPath, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	// Hold umask(0o077) across net.Listen so the socket inode is never transiently world/group-accessible.
	umaskMu.Lock()
	oldMask := unix.Umask(0o077)
	ln, err := net.Listen("unix", s.SocketPath)
	unix.Umask(oldMask)
	umaskMu.Unlock()
	if err != nil {
		return err
	}
	if err := os.Chmod(s.SocketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.SocketPath)
		return err
	}
	s.ln = ln
	s.bound = true
	s.startedAt = time.Now()

	if _, err := s.Service.UMB(); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.SocketPath)
		s.bound = false
		return err
	}

	s.wg.Add(1)
	go s.acceptLoop()
	return nil
}

// Close shuts down the listener, closes all active connections (unblocking idle readers/writers),
// cancels active watchers, and removes the socket file.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	for _, w := range s.watchers {
		w.cancel()
	}
	for c := range s.conns {
		_ = c.Close()
	}
	bound := s.bound
	s.mu.Unlock()

	var err error
	if s.ln != nil {
		err = s.ln.Close()
	}
	s.wg.Wait()
	if bound {
		if fi, lerr := os.Lstat(s.SocketPath); lerr == nil && fi.Mode()&os.ModeSocket != 0 {
			_ = os.Remove(s.SocketPath)
		}
	}
	_ = s.Service.Close()
	return err
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			continue
		}
		s.mu.Lock()
		if s.closed || len(s.conns) >= MaxConcurrentConns {
			s.mu.Unlock()
			_ = conn.Close()
			continue
		}
		s.conns[conn] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.handleConn(c)
		}(conn)
	}
}

func readNDJSONLine(r *bufio.Reader) ([]byte, bool, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, false, err
		}
		if len(buf)+len(chunk) > MaxFrameBytes {
			return nil, true, nil
		}
		buf = append(buf, chunk...)
		if !isPrefix {
			return buf, false, nil
		}
	}
}

func writeFrame(w io.Writer, frame Response) error {
	if c, ok := w.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = c.SetWriteDeadline(time.Now().Add(WriteTimeout))
	}
	b, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

func (s *Server) handleConn(conn net.Conn) {
	if err := VerifyPeerCred(conn); err != nil {
		_ = writeFrame(conn, errResponse(nil, ErrUnauthorized, err.Error(), 1))
		return
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(UnaryReadTimeout))
		line, tooLarge, err := readNDJSONLine(reader)
		if tooLarge {
			_ = writeFrame(conn, errResponse(nil, ErrPayloadTooLarge, "frame exceeds 4 MiB limit", 1))
			return
		}
		if err != nil {
			return
		}
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			_ = writeFrame(conn, errResponse(nil, ErrInvalidRequest, "malformed JSON: "+err.Error(), 1))
			continue
		}
		if req.V != ProtocolVersion {
			_ = writeFrame(conn, errResponse(req.ID, ErrInvalidRequest, fmt.Sprintf("unsupported protocol version: %d", req.V), 1))
			continue
		}
		if req.Method == "watch.subscribe" {
			_ = conn.SetReadDeadline(time.Time{})
			s.handleWatchSubscribe(conn, reader, req)
			return
		}
		resp := s.dispatchUnary(req)
		if err := writeFrame(conn, resp); err != nil {
			return
		}
	}
}

// DispatchUnary executes a single unary UDS RPC request in-process (used by local connections
// and authenticated HostMux Channel 1 bridges without spawning any subprocesses).
func (s *Server) DispatchUnary(req Request) Response {
	return s.dispatchUnary(req)
}

func (s *Server) dispatchUnary(req Request) Response {
	p := req.Params
	if p == nil {
		p = map[string]any{}
	}
	switch req.Method {
	case "health.ping":
		cfg := s.Service.cfg()
		httpURL := fmt.Sprintf("http://%s:%d", cfg.DaemonHost, cfg.DaemonPort)
		return okResponse(req.ID, map[string]any{
			"ok":         true,
			"version":    "v1",
			"pid":        os.Getpid(),
			"uptime_sec": int(time.Since(s.startedAt).Seconds()),
			"home":       s.Home,
			"http_url":   httpURL,
			"capabilities": []string{
				"health.ping",
				"statusline.render",
				"queue",
				"notice",
				"status",
				"report",
				"send",
				"watch.subscribe",
				"hook.invoke",
				"worker.spawn",
				"worker.wake",
				"worker.close",
				"worker.shelve",
				"worker.leftovers",
				"secretary.start",
			},
		}, 0)

	case "statusline.render":
		payload, _ := p["payload"].(map[string]any)
		if len(payload) == 0 {
			return okResponse(req.ID, statusline.RenderResult{}, 0)
		}
		opts := statusline.Options{
			Home:       s.Home,
			Worker:     paramStr(p, "worker"),
			BridgeSock: paramStr(p, "bridge_sock"),
			AgyDataDir: paramStr(p, "agy_data_dir"),
			NoColor:    paramBool(p, "no_color"),
			TTLSeconds: 3,
		}
		if v, ok := p["ttl_seconds"]; ok && v != nil {
			opts.TTLSeconds = paramInt(p, "ttl_seconds", 3)
		}
		if v, ok := p["ctx_warn_tokens"]; ok && v != nil {
			cw := paramInt(p, "ctx_warn_tokens", statusline.CtxWarnDefault)
			opts.CtxWarnTokens = &cw
		}
		if req.Ctx != nil {
			if opts.Worker == "" {
				opts.Worker = req.Ctx.Worker
			}
			if !opts.NoColor && req.Ctx.NoColor {
				opts.NoColor = true
			}
		}
		res := s.Service.Statusline.RenderMap(payload, opts)
		return okResponse(req.ID, res, 0)

	case "queue.list":
		var older *int
		if v, ok := p["older_days"]; ok && v != nil {
			n := paramInt(p, "older_days", 0)
			older = &n
		}
		res, err := s.Service.QueueList(older, paramBool(p, "all"))
		if err != nil {
			return errResponse(req.ID, errCodeFor(err), err.Error(), 1)
		}
		return okResponse(req.ID, res, 0)

	case "queue.add":
		res, err := s.Service.QueueAdd(
			paramStr(p, "text"),
			paramStr(p, "section"),
			paramStr(p, "worker"),
			paramStr(p, "priority"),
		)
		if err != nil {
			return errResponse(req.ID, errCodeFor(err), err.Error(), 1)
		}
		return okResponse(req.ID, res, 0)

	case "queue.move":
		num := paramInt(p, "num", 0)
		if num <= 0 {
			return errResponse(req.ID, ErrInvalidRequest, "missing or invalid num", 1)
		}
		res, err := s.Service.QueueMove(num, paramStr(p, "to"), paramStr(p, "note"))
		if err != nil {
			return errResponse(req.ID, errCodeFor(err), err.Error(), 1)
		}
		return okResponse(req.ID, res, 0)

	case "queue.doctor":
		res, code, err := s.Service.QueueDoctor(paramBool(p, "fix"))
		if err != nil {
			return errResponse(req.ID, errCodeFor(err), err.Error(), 1)
		}
		return okResponse(req.ID, res, code)

	case "queue.number":
		res, err := s.Service.QueueNumber()
		if err != nil {
			return errResponse(req.ID, errCodeFor(err), err.Error(), 1)
		}
		return okResponse(req.ID, res, 0)

	case "queue.show":
		res, err := s.Service.Show(paramStr(p, "number"))
		if err != nil {
			return errResponse(req.ID, errCodeFor(err), err.Error(), 1)
		}
		return okResponse(req.ID, res, 0)

	case "notice.list":
		res, err := s.Service.NoticeList()
		if err != nil {
			return errResponse(req.ID, errCodeFor(err), err.Error(), 1)
		}
		return okResponse(req.ID, res, 0)

	case "notice.add":
		res, err := s.Service.NoticeAdd(paramStr(p, "text"), paramStr(p, "from"))
		if err != nil {
			return errResponse(req.ID, errCodeFor(err), err.Error(), 1)
		}
		return okResponse(req.ID, res, 0)

	case "notice.done":
		num := paramInt(p, "num", 0)
		if num <= 0 {
			return errResponse(req.ID, ErrInvalidRequest, "missing or invalid num", 1)
		}
		res, err := s.Service.NoticeDone(num)
		if err != nil {
			return errResponse(req.ID, errCodeFor(err), err.Error(), 1)
		}
		return okResponse(req.ID, res, 0)

	case "status.query", "status.get":
		var shLim *int
		if v, ok := p["shelved_limit"]; ok && v != nil {
			n := paramInt(p, "shelved_limit", 0)
			shLim = &n
		}
		res, errMsg, code := s.Service.Status(StatusQueryOptions{
			All:          paramBool(p, "all"),
			Shelved:      paramBool(p, "shelved"),
			ShelvedLimit: shLim,
			ActiveOnly:   paramBool(p, "active_only"),
			Compact:      paramBool(p, "compact"),
			Format:       paramStr(p, "format"),
		})
		if errMsg != "" {
			return errResponse(req.ID, ErrInvalidRequest, errMsg, code)
		}
		return okResponse(req.ID, res, code)

	case "report.submit", "report.post":
		convID := paramStr(p, "conv_id")
		if convID == "" && req.Ctx != nil {
			convID = req.Ctx.ConvID
		}
		res, errCode, errMsg, code := s.Service.ReportSubmit(paramStr(p, "name"), paramStr(p, "body"), convID)
		if errCode != "" {
			return errResponse(req.ID, errCode, errMsg, code)
		}
		return okResponse(req.ID, res, code)

	case "send.message", "send.post":
		res, errCode, errMsg, code := s.Service.SendMessage(paramStr(p, "name"), paramStr(p, "text"), paramBool(p, "force"))
		if errCode != "" {
			return errResponse(req.ID, errCode, errMsg, code)
		}
		return okResponse(req.ID, res, code)

	case "hook.invoke":
		ev := paramStr(p, "event")
		name := paramStr(p, "name")
		stdinJSON, _ := p["stdin_json"].(map[string]any)
		res, handled, code := s.Service.HookInvoke(ev, name, stdinJSON)
		if !handled {
			return errResponse(req.ID, ErrMethodNotFound, fmt.Sprintf("hook %q not natively migrated", ev), 1)
		}
		return okResponse(req.ID, res, code)

	case "remote.sync":
		if s.OnRemoteSync == nil {
			return okResponse(req.ID, map[string]any{"ok": false, "skipped": true}, 0)
		}
		syncCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		res, err := s.OnRemoteSync(syncCtx, p)
		cancel()
		if err != nil {
			return errResponse(req.ID, ErrInternalError, err.Error(), 1)
		}
		if res == nil {
			res = map[string]any{"ok": true}
		}
		return okResponse(req.ID, res, 0)

	case "remote.sync_attachments":
		if s.OnRemoteSyncAttachments == nil {
			return okResponse(req.ID, map[string]any{"ok": false, "skipped": true}, 0)
		}
		syncCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		res, err := s.OnRemoteSyncAttachments(syncCtx, p)
		cancel()
		if err != nil {
			return errResponse(req.ID, ErrInternalError, err.Error(), 1)
		}
		if res == nil {
			res = map[string]any{"ok": true}
		}
		return okResponse(req.ID, res, 0)

	case "worker.spawn":
		if s.OnWorkerSpawn == nil {
			return errResponse(req.ID, ErrMethodNotFound, "worker.spawn not supported on this UDS server", 1)
		}
		if req.Ctx != nil && req.Ctx.Cwd != "" {
			if _, ok := p["caller_cwd"]; !ok {
				p["caller_cwd"] = req.Ctx.Cwd
			}
		}
		opCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		res, code, err := s.OnWorkerSpawn(opCtx, p)
		cancel()
		if err != nil {
			if code == 0 {
				code = 1
			}
			return errResponse(req.ID, errCodeFor(err), err.Error(), code)
		}
		if res == nil {
			res = map[string]any{"ok": code == 0}
		}
		return okResponse(req.ID, res, code)

	case "worker.wake":
		if s.OnWorkerWake == nil {
			return errResponse(req.ID, ErrMethodNotFound, "worker.wake not supported on this UDS server", 1)
		}
		if req.Ctx != nil && req.Ctx.Cwd != "" {
			if _, ok := p["caller_cwd"]; !ok {
				p["caller_cwd"] = req.Ctx.Cwd
			}
		}
		opCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		res, code, err := s.OnWorkerWake(opCtx, p)
		cancel()
		if err != nil {
			if code == 0 {
				code = 1
			}
			return errResponse(req.ID, errCodeFor(err), err.Error(), code)
		}
		if res == nil {
			res = map[string]any{"ok": code == 0}
		}
		return okResponse(req.ID, res, code)

	case "worker.close":
		if s.OnWorkerClose == nil {
			return errResponse(req.ID, ErrMethodNotFound, "worker.close not supported on this UDS server", 1)
		}
		opCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		res, code, err := s.OnWorkerClose(opCtx, p)
		cancel()
		if err != nil {
			if code == 0 {
				code = 1
			}
			return errResponse(req.ID, errCodeFor(err), err.Error(), code)
		}
		if res == nil {
			res = map[string]any{"ok": code == 0}
		}
		return okResponse(req.ID, res, code)

	case "worker.shelve":
		if s.OnWorkerShelve == nil {
			return errResponse(req.ID, ErrMethodNotFound, "worker.shelve not supported on this UDS server", 1)
		}
		opCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		res, code, err := s.OnWorkerShelve(opCtx, p)
		cancel()
		if err != nil {
			if code == 0 {
				code = 1
			}
			return errResponse(req.ID, errCodeFor(err), err.Error(), code)
		}
		if res == nil {
			res = map[string]any{"ok": code == 0}
		}
		return okResponse(req.ID, res, code)

	case "worker.leftovers":
		if s.OnWorkerLeftovers == nil {
			return errResponse(req.ID, ErrMethodNotFound, "worker.leftovers not supported on this UDS server", 1)
		}
		if req.Ctx != nil && req.Ctx.TmuxPane != "" {
			if _, ok := p["caller_tmux_pane"]; !ok {
				p["caller_tmux_pane"] = req.Ctx.TmuxPane
			}
		}
		opCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		res, code, err := s.OnWorkerLeftovers(opCtx, p)
		cancel()
		if err != nil {
			if code == 0 {
				code = 1
			}
			return errResponse(req.ID, errCodeFor(err), err.Error(), code)
		}
		if res == nil {
			res = map[string]any{"ok": code == 0}
		}
		return okResponse(req.ID, res, code)

	case "secretary.start":
		if s.OnSecretaryStart == nil {
			return errResponse(req.ID, ErrMethodNotFound, "secretary.start not supported on this UDS server", 1)
		}
		opCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		res, code, err := s.OnSecretaryStart(opCtx, p)
		cancel()
		if err != nil {
			if code == 0 {
				code = 1
			}
			return errResponse(req.ID, errCodeFor(err), err.Error(), code)
		}
		if res == nil {
			res = map[string]any{"ok": code == 0}
		}
		return okResponse(req.ID, res, code)

	default:
		return errResponse(req.ID, ErrMethodNotFound, fmt.Sprintf("unknown method %q", req.Method), 1)
	}
}

func readHoldUntil(eventHome string) float64 {
	b, err := os.ReadFile(filepath.Join(eventHome, "events-hold.json"))
	if err != nil {
		return 0
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return 0
	}
	if v, ok := m["quiet_until"].(float64); ok {
		return v
	}
	return 0
}

type peerReadResult struct {
	line     []byte
	tooLarge bool
	err      error
}

func (s *Server) handleWatchSubscribe(conn net.Conn, reader *bufio.Reader, req Request) {
	p := req.Params
	if p == nil {
		p = map[string]any{}
	}
	owner := paramStr(p, "owner")
	if owner == "" {
		owner = "secretary"
	}
	timeoutSec := paramInt(p, "timeout_sec", 86400)
	if timeoutSec <= 0 {
		timeoutSec = 1
	}
	once := paramBool(p, "once")
	batchMode := paramBool(p, "batch")
	coalesceMs := paramInt(p, "coalesce_ms", 0)
	if coalesceMs == 0 && batchMode {
		coalesceMs = umb.CoalesceDefaultMs
	}
	convID := paramStr(p, "conv_id")
	if convID == "" && req.Ctx != nil {
		convID = req.Ctx.ConvID
	}
	s.Service.maybePromoteWorkerOnWatch(owner, convID)

	st, err := s.Service.UMB()
	if err != nil {
		_ = writeFrame(conn, errResponse(req.ID, ErrInternalError, err.Error(), 1))
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w := &activeWatcher{
		convID: convID,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	var prev *activeWatcher
	s.mu.Lock()
	if cur := s.watchers[owner]; cur != nil {
		if convID != "" && cur.convID != "" && cur.convID != convID {
			prev = cur
		} else {
			s.mu.Unlock()
			_ = writeFrame(conn, Response{
				V:      ProtocolVersion,
				ID:     req.ID,
				Stream: "ready",
				Result: map[string]any{"owner": owner, "held_by_other": true},
			})
			_ = writeFrame(conn, Response{
				V:        ProtocolVersion,
				ID:       req.ID,
				Stream:   "end",
				OK:       boolPtr(true),
				Result:   map[string]any{"reason": "held"},
				ExitCode: 0,
			})
			return
		}
	}
	if prev != nil {
		prev.cancel()
	}
	s.mu.Unlock()

	if prev != nil {
		select {
		case <-prev.done:
		case <-time.After(1 * time.Second):
		}
	}

	// Acquire OS coexistence events-watch.lock non-blocking.
	eventHome := st.EventHome(owner)
	_ = os.MkdirAll(eventHome, 0o755)
	lockPath := filepath.Join(eventHome, "events-watch.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		_ = writeFrame(conn, errResponse(req.ID, ErrInternalError, err.Error(), 1))
		return
	}
	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lockFile.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			_ = writeFrame(conn, Response{
				V:      ProtocolVersion,
				ID:     req.ID,
				Stream: "ready",
				Result: map[string]any{"owner": owner, "held_by_other": true},
			})
			_ = writeFrame(conn, Response{
				V:        ProtocolVersion,
				ID:       req.ID,
				Stream:   "end",
				OK:       boolPtr(true),
				Result:   map[string]any{"reason": "held"},
				ExitCode: 0,
			})
			return
		}
		_ = writeFrame(conn, errResponse(req.ID, ErrInternalError, err.Error(), 1))
		return
	}
	meta := map[string]any{"pid": os.Getpid(), "who": owner}
	if convID != "" {
		meta["conv"] = convID
	}
	if mb, err := json.Marshal(meta); err == nil {
		_ = lockFile.Truncate(0)
		_, _ = lockFile.Seek(0, 0)
		_, _ = lockFile.Write(append(mb, '\n'))
	}

	s.mu.Lock()
	s.nextWID++
	w.id = s.nextWID
	s.watchers[owner] = w
	onChange := s.OnWatcherChange
	s.mu.Unlock()
	if onChange != nil {
		onChange(owner, true)
	}

	defer func() {
		_ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN)
		_ = lockFile.Close()
		var removed bool
		s.mu.Lock()
		if s.watchers[owner] != nil && s.watchers[owner].id == w.id {
			delete(s.watchers, owner)
			removed = true
		}
		cb := s.OnWatcherChange
		s.mu.Unlock()
		close(w.done)
		if removed && cb != nil {
			cb(owner, false)
		}
	}()

	// Send ready frame.
	if err := writeFrame(conn, Response{
		V:      ProtocolVersion,
		ID:     req.ID,
		Stream: "ready",
		Result: map[string]any{"owner": owner, "held_by_other": false},
	}); err != nil {
		return
	}

	// Dedicated peer-monitor goroutine: immediately detects client disconnect (EOF/error)
	// so disconnected clients NEVER leave zombie watchers holding the lock!
	peerCh := make(chan peerReadResult, 1)
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		defer close(peerCh)
		for {
			line, tooLarge, rerr := readNDJSONLine(reader)
			select {
			case peerCh <- peerReadResult{line: line, tooLarge: tooLarge, err: rerr}:
			case <-ctx.Done():
				return
			}
			if rerr != nil || tooLarge {
				return
			}
		}
	}()

	// Subscribe to 0ms in-memory Pub/Sub BEFORE checking DB.
	wakeCh := make(chan struct{}, 1)
	unsub := st.Subscribe(owner, func(_ umb.Event) {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	})
	defer unsub()

	// Also listen on doorbell for external writers (e.g. Python processes writing events/*.json).
	doorbell := umb.NewDoorbellListener(eventHome)
	dbDone := make(chan struct{})
	if doorbell.Active() {
		go func() {
			defer close(dbDone)
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				if !doorbell.Active() {
					return
				}
				if doorbell.Wait(500 * time.Millisecond) {
					select {
					case wakeCh <- struct{}{}:
					default:
					}
				}
			}
		}()
	} else {
		close(dbDone)
	}
	defer func() {
		cancel()
		doorbell.Close()
		// Close conn to unblock peer-monitor goroutine immediately after end frame has been sent.
		_ = conn.Close()
		<-dbDone
		<-peerDone
	}()

	deadlineTime := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	deadline := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer deadline.Stop()
	fallbackTicker := time.NewTicker(250 * time.Millisecond)
	defer fallbackTicker.Stop()

	cfg := s.Service.cfg()
	zh := cfg.IsZh()

	emitTimeout := func() {
		if once {
			_ = writeFrame(conn, Response{
				V:        ProtocolVersion,
				ID:       req.ID,
				Stream:   "end",
				OK:       boolPtr(true),
				Result:   map[string]any{"reason": "timeout"},
				Stderr:   "",
				ExitCode: 1,
			})
			return
		}
		var msg string
		if owner != "secretary" {
			msg = cfg.Tr(
				"[curia] 监听到期重挂：没有新消息，这不是任务，不用回复，直接结束这一轮。",
				"[curia] The watch timed out and is being re-armed: no new messages, this is not a task, don't reply; just end this turn.",
			)
		} else {
			msg = cfg.Tr(
				"[curia] 监听到期重挂：没有新事件，这不是任务，不用回复，直接结束这一轮（结束时会自动重挂）。",
				"[curia] The event watch timed out and is being re-armed: no new events, this is not a task, don't reply; just end this turn (ending it re-arms the watch).",
			)
		}
		_ = writeFrame(conn, Response{
			V:        ProtocolVersion,
			ID:       req.ID,
			Stream:   "end",
			OK:       boolPtr(true),
			Result:   map[string]any{"reason": "timeout"},
			Stderr:   msg + "\n",
			ExitCode: 0,
		})
	}

	for {
		// Respect events-hold.json (quiet_until) just like offline watch & Python wait_event.
		if quietUntil := readHoldUntil(eventHome); quietUntil > 0 {
			holdEnd := time.Unix(0, int64(quietUntil*1e9))
			if remHold := time.Until(holdEnd); remHold > 0 {
				if time.Now().Add(remHold).After(deadlineTime) {
					emitTimeout()
					return
				}
				waitFor := remHold
				if waitFor > time.Second {
					waitFor = time.Second
				}
				ht := time.NewTimer(waitFor)
				select {
				case <-ht.C:
				case <-ctx.Done():
					ht.Stop()
					_ = writeFrame(conn, Response{
						V:        ProtocolVersion,
						ID:       req.ID,
						Stream:   "end",
						OK:       boolPtr(true),
						Result:   map[string]any{"reason": "cancelled"},
						ExitCode: 0,
					})
					return
				case <-deadline.C:
					ht.Stop()
					emitTimeout()
					return
				case pr, ok := <-peerCh:
					ht.Stop()
					if !ok || pr.err != nil || pr.tooLarge {
						return
					}
				}
				continue
			}
		}

		_, _ = st.SyncFromLegacyEvents(eventHome, owner)
		evs, err := st.ListEvents(owner, []string{"new"}, 0, 50)
		if err == nil && len(evs) > 0 {
			var toSend []umb.Event
			more := 0
			first := evs[0]
			if coalesceMs > 0 && first.WakePolicy != "immediate" && first.Priority != "urgent" {
				timer := time.NewTimer(time.Duration(coalesceMs) * time.Millisecond)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				case pr, ok := <-peerCh:
					timer.Stop()
					if !ok || pr.err != nil || pr.tooLarge {
						return
					}
				}
				_, _ = st.SyncFromLegacyEvents(eventHome, owner)
				evs, _ = st.ListEvents(owner, []string{"new"}, 0, 50)
				toSend, more = umb.SelectCoalescedBatch(evs, umb.CoalesceMaxBytes)
			} else {
				toSend = []umb.Event{first}
				more = len(evs) - 1
			}

			if len(toSend) > 0 {
				ids := make([]int64, len(toSend))
				for i, e := range toSend {
					ids[i] = e.ID
				}
				formatted := umb.FormatEventBatch(toSend, more, zh)
				if err := writeFrame(conn, Response{
					V:      ProtocolVersion,
					ID:     req.ID,
					Stream: "event",
					Result: map[string]any{
						"event_ids": ids,
						"kind":      toSend[0].Kind,
						"formatted": formatted,
						"events":    toSend,
					},
				}); err != nil {
					return
				}

				// Wait for client watch.ack via peerCh before marking delivered (at-least-once!).
				ackTimer := time.NewTimer(UnaryReadTimeout)
				select {
				case pr, ok := <-peerCh:
					ackTimer.Stop()
					if !ok || pr.err != nil || pr.tooLarge {
						return
					}
					var ackReq Request
					if err := json.Unmarshal(pr.line, &ackReq); err != nil || ackReq.Method != "watch.ack" {
						return
					}
					ackIDs := extractInt64Slice(ackReq.Params, "event_ids")
					safeIDs := filterAckedIDs(ids, ackIDs)
					if len(safeIDs) > 0 {
						_, _ = st.MarkDeliveredForOwner(owner, safeIDs, convID)
					}
				case <-ackTimer.C:
					return
				case <-ctx.Done():
					ackTimer.Stop()
					return
				}

				_ = writeFrame(conn, Response{
					V:        ProtocolVersion,
					ID:       req.ID,
					Stream:   "end",
					OK:       boolPtr(true),
					Result:   map[string]any{"reason": "delivered"},
					ExitCode: 0,
				})
				return
			}
		}

		select {
		case <-ctx.Done():
			_ = writeFrame(conn, Response{
				V:        ProtocolVersion,
				ID:       req.ID,
				Stream:   "end",
				OK:       boolPtr(true),
				Result:   map[string]any{"reason": "cancelled"},
				ExitCode: 0,
			})
			return
		case pr, ok := <-peerCh:
			if !ok || pr.err != nil || pr.tooLarge {
				// Client closed socket; exit immediately and release watcher + lock.
				return
			}
		case <-deadline.C:
			emitTimeout()
			return
		case <-wakeCh:
		case <-fallbackTicker.C:
		}
	}
}

// WatchStreamCallbacks bridges an in-process watch.subscribe stream (such as SSH Channel 1)
// directly into Server's watcher table, OS lock, and 0ms UMB Pub/Sub without extra sockets or forks.
type WatchStreamCallbacks struct {
	OnReady func(owner string, heldByOther bool) error
	OnEvent func(eventIDs []int64, kind, formatted string, events []umb.Event) error
	WaitAck func(ctx context.Context) ([]int64, error)
}

// WatchStreamOutcome summarizes the terminal result of SubscribeWatch.
type WatchStreamOutcome struct {
	Reason   string
	Stderr   string
	ExitCode int
}

// SubscribeWatch runs watch.subscribe in-process using Server's watcher table and UMB store.
func (s *Server) SubscribeWatch(parentCtx context.Context, req Request, cb WatchStreamCallbacks) (*WatchStreamOutcome, error) {
	p := req.Params
	if p == nil {
		p = map[string]any{}
	}
	owner := paramStr(p, "owner")
	if owner == "" {
		owner = "secretary"
	}
	timeoutSec := paramInt(p, "timeout_sec", 86400)
	if timeoutSec <= 0 {
		timeoutSec = 1
	}
	once := paramBool(p, "once")
	batchMode := paramBool(p, "batch")
	coalesceMs := paramInt(p, "coalesce_ms", 0)
	if coalesceMs == 0 && batchMode {
		coalesceMs = umb.CoalesceDefaultMs
	}
	convID := paramStr(p, "conv_id")
	if convID == "" && req.Ctx != nil {
		convID = req.Ctx.ConvID
	}
	s.Service.maybePromoteWorkerOnWatch(owner, convID)

	st, err := s.Service.UMB()
	if err != nil {
		return nil, err
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	w := &activeWatcher{
		convID: convID,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	var prev *activeWatcher
	s.mu.Lock()
	if cur := s.watchers[owner]; cur != nil {
		if convID != "" && cur.convID != "" && cur.convID != convID {
			prev = cur
		} else {
			s.mu.Unlock()
			if cb.OnReady != nil {
				_ = cb.OnReady(owner, true)
			}
			return &WatchStreamOutcome{Reason: "held", ExitCode: 0}, nil
		}
	}
	if prev != nil {
		prev.cancel()
	}
	s.mu.Unlock()

	if prev != nil {
		select {
		case <-prev.done:
		case <-time.After(1 * time.Second):
		}
	}

	eventHome := st.EventHome(owner)
	_ = os.MkdirAll(eventHome, 0o755)
	lockPath := filepath.Join(eventHome, "events-watch.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lockFile.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			if cb.OnReady != nil {
				_ = cb.OnReady(owner, true)
			}
			return &WatchStreamOutcome{Reason: "held", ExitCode: 0}, nil
		}
		return nil, err
	}
	meta := map[string]any{"pid": os.Getpid(), "who": owner}
	if convID != "" {
		meta["conv"] = convID
	}
	if mb, err := json.Marshal(meta); err == nil {
		_ = lockFile.Truncate(0)
		_, _ = lockFile.Seek(0, 0)
		_, _ = lockFile.Write(append(mb, '\n'))
	}

	s.mu.Lock()
	s.nextWID++
	w.id = s.nextWID
	s.watchers[owner] = w
	onChange := s.OnWatcherChange
	s.mu.Unlock()
	if onChange != nil {
		onChange(owner, true)
	}

	defer func() {
		_ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN)
		_ = lockFile.Close()
		var removed bool
		s.mu.Lock()
		if s.watchers[owner] != nil && s.watchers[owner].id == w.id {
			delete(s.watchers, owner)
			removed = true
		}
		cb := s.OnWatcherChange
		s.mu.Unlock()
		close(w.done)
		if removed && cb != nil {
			cb(owner, false)
		}
	}()

	if cb.OnReady != nil {
		if err := cb.OnReady(owner, false); err != nil {
			return &WatchStreamOutcome{Reason: "cancelled", ExitCode: 1}, err
		}
	}

	wakeCh := make(chan struct{}, 1)
	unsub := st.Subscribe(owner, func(_ umb.Event) {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	})
	defer unsub()

	deadlineTime := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	deadline := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer deadline.Stop()
	fallbackTicker := time.NewTicker(250 * time.Millisecond)
	defer fallbackTicker.Stop()

	cfg := s.Service.cfg()
	zh := cfg.IsZh()

	timeoutOutcome := func() *WatchStreamOutcome {
		if once {
			return &WatchStreamOutcome{Reason: "timeout", ExitCode: 1}
		}
		var msg string
		if owner != "secretary" {
			msg = cfg.Tr(
				"[curia] 监听到期重挂：没有新消息，这不是任务，不用回复，直接结束这一轮。",
				"[curia] The watch timed out and is being re-armed: no new messages, this is not a task, don't reply; just end this turn.",
			)
		} else {
			msg = cfg.Tr(
				"[curia] 监听到期重挂：没有新事件，这不是任务，不用回复，直接结束这一轮（结束时会自动重挂）。",
				"[curia] The event watch timed out and is being re-armed: no new events, this is not a task, don't reply; just end this turn (ending it re-arms the watch).",
			)
		}
		return &WatchStreamOutcome{Reason: "timeout", Stderr: msg + "\n", ExitCode: 0}
	}

	for {
		if quietUntil := readHoldUntil(eventHome); quietUntil > 0 {
			holdEnd := time.Unix(0, int64(quietUntil*1e9))
			if remHold := time.Until(holdEnd); remHold > 0 {
				if time.Now().Add(remHold).After(deadlineTime) {
					return timeoutOutcome(), nil
				}
				waitFor := remHold
				if waitFor > time.Second {
					waitFor = time.Second
				}
				ht := time.NewTimer(waitFor)
				select {
				case <-ht.C:
				case <-ctx.Done():
					ht.Stop()
					return &WatchStreamOutcome{Reason: "cancelled", ExitCode: 0}, nil
				case <-deadline.C:
					ht.Stop()
					return timeoutOutcome(), nil
				}
				continue
			}
		}

		_, _ = st.SyncFromLegacyEvents(eventHome, owner)
		evs, err := st.ListEvents(owner, []string{"new"}, 0, 50)
		if err == nil && len(evs) > 0 {
			var toSend []umb.Event
			more := 0
			first := evs[0]
			if coalesceMs > 0 && first.WakePolicy != "immediate" && first.Priority != "urgent" {
				timer := time.NewTimer(time.Duration(coalesceMs) * time.Millisecond)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return &WatchStreamOutcome{Reason: "cancelled", ExitCode: 0}, nil
				}
				_, _ = st.SyncFromLegacyEvents(eventHome, owner)
				evs, _ = st.ListEvents(owner, []string{"new"}, 0, 50)
				toSend, more = umb.SelectCoalescedBatch(evs, umb.CoalesceMaxBytes)
			} else {
				toSend = []umb.Event{first}
				more = len(evs) - 1
			}

			if len(toSend) > 0 {
				ids := make([]int64, len(toSend))
				for i, e := range toSend {
					ids[i] = e.ID
				}
				formatted := umb.FormatEventBatch(toSend, more, zh)
				if cb.OnEvent != nil {
					if err := cb.OnEvent(ids, toSend[0].Kind, formatted, toSend); err != nil {
						return &WatchStreamOutcome{Reason: "cancelled", ExitCode: 1}, err
					}
				}
				if cb.WaitAck != nil {
					ackCtx, ackCancel := context.WithTimeout(ctx, UnaryReadTimeout)
					ackIDs, ackErr := cb.WaitAck(ackCtx)
					ackCancel()
					if ackErr != nil {
						return &WatchStreamOutcome{Reason: "cancelled", ExitCode: 1}, ackErr
					}
					safeIDs := filterAckedIDs(ids, ackIDs)
					if len(safeIDs) > 0 {
						_, _ = st.MarkDeliveredForOwner(owner, safeIDs, convID)
					}
				} else {
					_, _ = st.MarkDeliveredForOwner(owner, ids, convID)
				}
				return &WatchStreamOutcome{Reason: "delivered", ExitCode: 0}, nil
			}
		}

		select {
		case <-ctx.Done():
			return &WatchStreamOutcome{Reason: "cancelled", ExitCode: 0}, nil
		case <-deadline.C:
			return timeoutOutcome(), nil
		case <-wakeCh:
		case <-fallbackTicker.C:
		}
	}
}

// filterAckedIDs restricts client-supplied ack IDs strictly to the subset of event IDs
// that were actually delivered to this subscriber (preventing forged cross-worker acks).
// If ackIDs is empty (omitted), it defaults to sentIDs.
func filterAckedIDs(sentIDs, ackIDs []int64) []int64 {
	if len(ackIDs) == 0 {
		return sentIDs
	}
	allowed := make(map[int64]struct{}, len(sentIDs))
	for _, id := range sentIDs {
		allowed[id] = struct{}{}
	}
	out := make([]int64, 0, len(ackIDs))
	seen := make(map[int64]struct{}, len(ackIDs))
	for _, id := range ackIDs {
		if _, ok := allowed[id]; !ok {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func paramStr(m map[string]any, k string) string {
	if s, ok := m[k].(string); ok {
		return s
	}
	return ""
}

func paramBool(m map[string]any, k string) bool {
	if b, ok := m[k].(bool); ok {
		return b
	}
	return false
}

func paramInt(m map[string]any, k string, def int) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return def
}

func extractInt64Slice(m map[string]any, k string) []int64 {
	raw, ok := m[k].([]any)
	if !ok {
		return nil
	}
	out := make([]int64, 0, len(raw))
	for _, x := range raw {
		switch v := x.(type) {
		case float64:
			out = append(out, int64(v))
		case int64:
			out = append(out, v)
		case int:
			out = append(out, int64(v))
		}
	}
	return out
}
