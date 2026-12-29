package ptyhost

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

var (
	ErrSessionNotFound = errors.New("pty session not found")
	ErrTooManyShells   = errors.New("maximum number of active interactive shells reached")
	ErrShellIDInvalid  = errors.New("invalid shell id")
	ShellIDRe          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// KeySequences maps tmux-compatible key names to terminal byte sequences.
var KeySequences = map[string][]byte{
	"Enter":     []byte("\r"),
	"Return":    []byte("\r"),
	"Escape":    []byte("\x1b"),
	"Esc":       []byte("\x1b"),
	"Tab":       []byte("\t"),
	"BTab":      []byte("\x1b[Z"),
	"S-Tab":     []byte("\x1b[Z"),
	"BSpace":    []byte("\x7f"),
	"Backspace": []byte("\x7f"),
	"Space":     []byte(" "),
	"Up":        []byte("\x1b[A"),
	"Down":      []byte("\x1b[B"),
	"Right":     []byte("\x1b[C"),
	"Left":      []byte("\x1b[D"),
	"Home":      []byte("\x1b[H"),
	"End":       []byte("\x1b[F"),
	"C-a":       []byte("\x01"),
	"C-c":       []byte("\x03"),
	"C-d":       []byte("\x04"),
	"C-e":       []byte("\x05"),
	"C-k":       []byte("\x0b"),
	"C-l":       []byte("\x0c"),
	"C-r":       []byte("\x12"),
	"C-u":       []byte("\x15"),
	"C-w":       []byte("\x17"),
	"C-z":       []byte("\x1a"),
}

var internalShellEnvExact = map[string]bool{
	"CURIA_WORKER":             true,
	"CURIA_HOME":               true,
	"CURIA_TOKEN":              true,
	"ANTIGRAVITY":              true,
	"CLAUDECODE":               true,
	"CLAUDE_CODE_ENTRYPOINT":   true,
	"TMUX":                     true,
	"TMUX_PANE":                true,
	"TMUX_PLUGIN_MANAGER_PATH": true,
}

var internalShellEnvPrefixes = []string{
	"CURIA_",
	"ANTIGRAVITY_",
	"CLAUDECODE_",
	"CLAUDE_CODE_",
	"TMUX_",
}

func isInternalShellEnvKey(key string) bool {
	if internalShellEnvExact[key] {
		return true
	}
	for _, p := range internalShellEnvPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// BuildCleanShellEnv builds an interactive shell environment stripped of internal agent/tmux vars.
func BuildCleanShellEnv(cwd string, extraEnv map[string]string) []string {
	m := map[string]string{}
	for _, kv := range os.Environ() {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		v := kv[idx+1:]
		if isInternalShellEnvKey(k) {
			continue
		}
		m[k] = v
	}
	m["TERM"] = "xterm-256color"
	m["COLORTERM"] = "truecolor"
	if cwd != "" {
		m["PWD"] = cwd
	}
	for k, v := range extraEnv {
		if !isInternalShellEnvKey(k) {
			m[k] = v
		}
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// ResolveLocalHome returns a valid existing home directory.
func ResolveLocalHome() string {
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" && !strings.ContainsRune(h, 0) {
		if fi, err := os.Stat(h); err == nil && fi.IsDir() {
			if abs, err2 := filepath.Abs(h); err2 == nil {
				return abs
			}
			return h
		}
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		if fi, err := os.Stat(h); err == nil && fi.IsDir() {
			return h
		}
	}
	return "/"
}

// ResolveLocalCWD validates cwd and falls back to $HOME if missing or invalid.
func ResolveLocalCWD(cwd string) string {
	fallback := ResolveLocalHome()
	raw := strings.TrimSpace(cwd)
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n") {
		return fallback
	}
	var cand string
	switch {
	case raw == "~":
		cand = fallback
	case strings.HasPrefix(raw, "~/"):
		cand = filepath.Join(fallback, raw[2:])
	case filepath.IsAbs(raw):
		cand = raw
	default:
		return fallback
	}
	if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
		if abs, err2 := filepath.Abs(cand); err2 == nil {
			return abs
		}
		return cand
	}
	return fallback
}

// ResolveDefaultShell picks $SHELL -> zsh -> bash -> sh with login/interactive flags.
func ResolveDefaultShell() []string {
	var candidates []string
	if s := strings.TrimSpace(os.Getenv("SHELL")); s != "" && filepath.IsAbs(s) && !strings.ContainsRune(s, 0) {
		candidates = append(candidates, s)
	}
	candidates = append(candidates, "/bin/zsh", "/usr/bin/zsh", "/bin/bash", "/usr/bin/bash", "/bin/sh")
	chosen := "/bin/sh"
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			chosen = c
			break
		}
	}
	base := strings.ToLower(filepath.Base(chosen))
	switch base {
	case "bash", "zsh", "fish", "ksh", "mksh":
		return []string{chosen, "-l"}
	default:
		return []string{chosen, "-i"}
	}
}

// FormatShellTitle builds a concise tab title for a local or remote interactive shell.
// Remote shells display `<shell> · <host_alias|host>[:<remote_dir_leaf>]` without
// consulting the local filesystem (so a missing remote path never falls back to local $HOME).
func FormatShellTitle(shellName, cwd, host, hostAlias string) string {
	label := strings.TrimSpace(shellName)
	if label == "" {
		label = "shell"
	}
	hl := strings.TrimSpace(hostAlias)
	if hl == "" {
		hl = strings.TrimSpace(host)
	}
	if hl != "" {
		trimmedCWD := strings.TrimSpace(cwd)
		if trimmedCWD != "" {
			clean := strings.TrimRight(trimmedCWD, "/")
			if clean == "" {
				return fmt.Sprintf("%s · %s:/", label, hl)
			}
			if leaf := path.Base(clean); leaf != "" && leaf != "." {
				return fmt.Sprintf("%s · %s:%s", label, hl, leaf)
			}
		}
		return fmt.Sprintf("%s · %s", label, hl)
	}
	if cwd != "" {
		clean := strings.TrimRight(cwd, "/")
		if clean == "" {
			return label + " · /"
		}
		if leaf := filepath.Base(clean); leaf != "" && leaf != "." {
			return fmt.Sprintf("%s · %s", label, leaf)
		}
	}
	return label
}

func formatShellTitle(shellName, cwd, host, hostAlias string) string {
	return FormatShellTitle(shellName, cwd, host, hostAlias)
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func clampColsRows(cols, rows int) (int, int) {
	if cols <= 0 {
		cols = DefaultCols
	}
	if rows <= 0 {
		rows = DefaultRows
	}
	if cols < 10 {
		cols = 10
	} else if cols > 500 {
		cols = 500
	}
	if rows < 4 {
		rows = 4
	} else if rows > 200 {
		rows = 200
	}
	return cols, rows
}

type chunkSub struct {
	id uint64
	fn func(sessionID string, chunk []byte)
}

type exitSub struct {
	id uint64
	fn func(sess *Session)
}

// Session manages one live OS PTY child process using creack/pty with a bounded
// scrollback ring, live subscriber fanout, resize, and process-group cleanup.
type Session struct {
	ID        string
	Name      string
	Cmd       []string
	CWD       string
	CreatedAt string

	ring *RingBuffer

	mu       sync.Mutex
	ptmx     *os.File
	cmd      *exec.Cmd
	pid      int
	cols     int
	rows     int
	alive    bool
	exitCode *int
	exitedAt string

	nextSubID uint64
	subs      []chunkSub
	exitSubs  []exitSub

	doneCh   chan struct{}
	killOnce sync.Once
	wg       sync.WaitGroup
}

// SpawnOptions configures spawning a new PTY Session.
type SpawnOptions struct {
	ID       string
	Name     string
	Cmd      []string
	CWD      string
	Env      []string
	Cols     int
	Rows     int
	RingSize int
}

// StartSession spawns a new PTY child process and starts its non-blocking reader goroutine.
func StartSession(opts SpawnOptions) (*Session, error) {
	if len(opts.Cmd) == 0 || strings.TrimSpace(opts.Cmd[0]) == "" {
		return nil, errors.New("pty command is required")
	}
	id := opts.ID
	if id == "" {
		id = "pty-" + randHex(6)
	}
	name := opts.Name
	if name == "" {
		name = id
	}
	cols, rows := clampColsRows(opts.Cols, opts.Rows)
	cwd := opts.CWD
	if cwd == "" {
		cwd = ResolveLocalHome()
	}

	c := exec.Command(opts.Cmd[0], opts.Cmd[1:]...)
	c.Dir = cwd
	if len(opts.Env) > 0 {
		c.Env = opts.Env
	} else {
		c.Env = BuildCleanShellEnv(cwd, nil)
	}

	winSize := &pty.Winsize{
		Cols: uint16(cols),
		Rows: uint16(rows),
	}
	ptmx, err := pty.StartWithSize(c, winSize)
	if err != nil {
		return nil, fmt.Errorf("start pty %q: %w", opts.Cmd[0], err)
	}

	s := &Session{
		ID:        id,
		Name:      name,
		Cmd:       append([]string(nil), opts.Cmd...),
		CWD:       cwd,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		ring:      NewRingBuffer(opts.RingSize, cols, rows),
		ptmx:      ptmx,
		cmd:       c,
		pid:       c.Process.Pid,
		cols:      cols,
		rows:      rows,
		alive:     true,
		doneCh:    make(chan struct{}),
	}

	s.wg.Add(1)
	go s.readAndWaitLoop()
	return s, nil
}

func (s *Session) readAndWaitLoop() {
	defer s.wg.Done()
	defer close(s.doneCh)

	buf := make([]byte, MaxChunkBytes)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])

			// Hold s.mu across ring.Append and copying s.subs so concurrent SnapshotAndAttach
			// sees an atomic cut point with zero lost or duplicated boundary bytes.
			s.mu.Lock()
			s.ring.Append(chunk)
			subs := append([]chunkSub(nil), s.subs...)
			s.mu.Unlock()

			for _, sub := range subs {
				// Pass copy per subscriber to avoid cross-subscriber mutation races.
				cCopy := make([]byte, len(chunk))
				copy(cCopy, chunk)
				func() {
					defer func() { _ = recover() }()
					sub.fn(s.ID, cCopy)
				}()
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
				// On Linux, reading master PTY after slave closes yields EIO.
			}
			break
		}
	}

	waitErr := s.cmd.Wait()
	code := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}

	s.mu.Lock()
	s.alive = false
	s.exitCode = &code
	s.exitedAt = time.Now().UTC().Format(time.RFC3339)
	_ = s.ptmx.Close()
	exitSubs := append([]exitSub(nil), s.exitSubs...)
	s.mu.Unlock()

	for _, sub := range exitSubs {
		func() {
			defer func() { _ = recover() }()
			sub.fn(s)
		}()
	}
}

// Done returns a channel closed once the child exits and the reader goroutine finishes.
func (s *Session) Done() <-chan struct{} {
	return s.doneCh
}

// IsAlive reports whether the child PTY process is still running.
func (s *Session) IsAlive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alive
}

// ExitCode returns the exit status pointer (nil while alive).
func (s *Session) ExitCode() *int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exitCode == nil {
		return nil
	}
	v := *s.exitCode
	return &v
}

// CursorState returns the terminal cursor/mode snapshot.
func (s *Session) CursorState() CursorState {
	return s.ring.CursorState()
}

// CaptureScreen returns the ANSI-stripped plain text screen tail.
func (s *Session) CaptureScreen(lines int) string {
	return s.ring.CaptureScreen(lines)
}

// SnapshotAndAttach atomically takes the scrollback snapshot and attaches fn so
// no output bytes are lost or duplicated across the snapshot->live boundary.
func (s *Session) SnapshotAndAttach(fn func(sessionID string, chunk []byte)) ([]byte, func()) {
	s.mu.Lock()
	snap := s.ring.Snapshot()
	s.nextSubID++
	id := s.nextSubID
	s.subs = append(s.subs, chunkSub{id: id, fn: fn})
	s.mu.Unlock()

	var once sync.Once
	return snap, func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			for i, sub := range s.subs {
				if sub.id == id {
					s.subs = append(s.subs[:i], s.subs[i+1:]...)
					break
				}
			}
		})
	}
}

// OnExit registers a callback fired when the child process exits.
func (s *Session) OnExit(fn func(sess *Session)) func() {
	s.mu.Lock()
	s.nextSubID++
	id := s.nextSubID
	alreadyDead := !s.alive
	if !alreadyDead {
		s.exitSubs = append(s.exitSubs, exitSub{id: id, fn: fn})
	}
	s.mu.Unlock()

	if alreadyDead {
		go fn(s)
		return func() {}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			for i, sub := range s.exitSubs {
				if sub.id == id {
					s.exitSubs = append(s.exitSubs[:i], s.exitSubs[i+1:]...)
					break
				}
			}
		})
	}
}

// Write writes raw bytes to the PTY master stdin.
func (s *Session) Write(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	s.mu.Lock()
	if !s.alive || s.ptmx == nil {
		s.mu.Unlock()
		return errors.New("pty session is not alive")
	}
	f := s.ptmx
	s.mu.Unlock()
	_, err := f.Write(data)
	return err
}

// WriteString writes a UTF-8 string to the PTY stdin.
func (s *Session) WriteString(text string) error {
	return s.Write([]byte(text))
}

// SendKey writes a tmux-compatible key name (e.g. "Enter", "Escape", "C-c").
func (s *Session) SendKey(key string) error {
	if seq, ok := KeySequences[key]; ok {
		return s.Write(seq)
	}
	return s.WriteString(key)
}

// SendInput writes text (optionally bracketed-pasted) and optionally presses Enter.
func (s *Session) SendInput(text string, bracketedPaste, submit bool) error {
	if text != "" {
		if bracketedPaste {
			if err := s.Write([]byte("\x1b[200~")); err != nil {
				return err
			}
		}
		raw := []byte(text)
		const pasteChunk = 512
		for off := 0; off < len(raw); off += pasteChunk {
			end := off + pasteChunk
			if end > len(raw) {
				end = len(raw)
			}
			if err := s.Write(raw[off:end]); err != nil {
				return err
			}
		}
		if bracketedPaste {
			if err := s.Write([]byte("\x1b[201~")); err != nil {
				return err
			}
		}
	}
	if submit {
		time.Sleep(25 * time.Millisecond)
		return s.SendKey("Enter")
	}
	return nil
}

// Resize updates the PTY window size via TIOCSWINSZ.
func (s *Session) Resize(cols, rows int) error {
	c, r := clampColsRows(cols, rows)
	s.mu.Lock()
	if !s.alive || s.ptmx == nil {
		s.mu.Unlock()
		return nil
	}
	f := s.ptmx
	s.cols = c
	s.rows = r
	s.mu.Unlock()

	s.ring.SetSize(c, r)
	return pty.Setsize(f, &pty.Winsize{
		Cols: uint16(c),
		Rows: uint16(r),
	})
}

// Kill terminates the child process group (SIGTERM -> grace -> SIGKILL), closes
// the PTY master FD, and waits for reader/reaper cleanup without hanging.
func (s *Session) Kill() error {
	s.killOnce.Do(func() {
		s.mu.Lock()
		pid := s.pid
		ptmx := s.ptmx
		alive := s.alive
		s.mu.Unlock()

		if alive && pid > 0 {
			// Signal entire process group created by Setsid inside creack/pty.
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
		if ptmx != nil {
			_ = ptmx.Close()
		}

		select {
		case <-s.doneCh:
		case <-time.After(350 * time.Millisecond):
			if pid > 0 {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			select {
			case <-s.doneCh:
			case <-time.After(1 * time.Second):
			}
		}
	})
	return nil
}

// ToMap returns the JSON-serializable session descriptor matching PtySession.to_dict().
func (s *Session) ToMap() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := map[string]any{
		"id":         s.ID,
		"name":       s.Name,
		"cmd":        s.Cmd,
		"cwd":        s.CWD,
		"pid":        s.pid,
		"cols":       s.cols,
		"rows":       s.rows,
		"alive":      s.alive,
		"exit_code":  s.exitCode,
		"created_at": s.CreatedAt,
	}
	if s.exitedAt != "" {
		m["exited_at"] = s.exitedAt
	}
	return m
}

// ---------- Host (PtyDaemonHost for /api/workers & /ws/pty) ----------

// Host manages in-process PTY worker sessions (Phase 1 compatibility).
type Host struct {
	mu        sync.Mutex
	sessions  map[string]*Session // by ID
	byName    map[string]*Session // by Name
	focusedID string
	onEvent   func(eventType string, payload map[string]any)
}

// NewHost creates a new PTY Host.
func NewHost(onEvent func(eventType string, payload map[string]any)) *Host {
	return &Host{
		sessions: map[string]*Session{},
		byName:   map[string]*Session{},
		onEvent:  onEvent,
	}
}

// Spawn starts a new managed PTY worker session.
func (h *Host) Spawn(name, cwd string, cmd []string, envMap map[string]string, cols, rows int) (*Session, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("worker name is required")
	}
	var envSlice []string
	if len(envMap) > 0 {
		envSlice = BuildCleanShellEnv(cwd, envMap)
	}
	sess, err := StartSession(SpawnOptions{
		ID:   "pty-" + randHex(6),
		Name: name,
		Cmd:  cmd,
		CWD:  cwd,
		Env:  envSlice,
		Cols: cols,
		Rows: rows,
	})
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	if old := h.byName[name]; old != nil {
		delete(h.sessions, old.ID)
		go func(o *Session) { _ = o.Kill() }(old)
	}
	h.sessions[sess.ID] = sess
	h.byName[name] = sess
	h.focusedID = sess.ID
	h.mu.Unlock()

	sess.OnExit(func(s *Session) {
		if h.onEvent != nil {
			h.onEvent("session_exit", s.ToMap())
		}
	})
	if h.onEvent != nil {
		h.onEvent("session_spawn", sess.ToMap())
	}
	return sess, nil
}

// GetSession looks up a session by ID or worker name.
func (h *Host) GetSession(ref string) *Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.sessions[ref]; ok {
		return s
	}
	return h.byName[ref]
}

// ListSessions returns descriptors for all managed PTY sessions.
func (h *Host) ListSessions() []map[string]any {
	h.mu.Lock()
	list := make([]*Session, 0, len(h.sessions))
	for _, s := range h.sessions {
		list = append(list, s)
	}
	h.mu.Unlock()
	out := make([]map[string]any, 0, len(list))
	for _, s := range list {
		out = append(out, s.ToMap())
	}
	return out
}

// FocusedID returns the currently focused PTY session ID (or "").
func (h *Host) FocusedID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.focusedID
}

// Resize resizes the session identified by ref.
func (h *Host) Resize(ref string, cols, rows int) error {
	s := h.GetSession(ref)
	if s == nil {
		return ErrSessionNotFound
	}
	return s.Resize(cols, rows)
}

// CaptureScreen captures plain text from the session identified by ref.
func (h *Host) CaptureScreen(ref string, lines int) string {
	s := h.GetSession(ref)
	if s == nil {
		return ""
	}
	return s.CaptureScreen(lines)
}

// Kill terminates and removes the session identified by ref.
func (h *Host) Kill(ref string) error {
	h.mu.Lock()
	s := h.sessions[ref]
	if s == nil {
		s = h.byName[ref]
	}
	if s != nil {
		delete(h.sessions, s.ID)
		if h.byName[s.Name] == s {
			delete(h.byName, s.Name)
		}
		if h.focusedID == s.ID {
			h.focusedID = ""
		}
	}
	h.mu.Unlock()
	if s == nil {
		return ErrSessionNotFound
	}
	err := s.Kill()
	if h.onEvent != nil {
		h.onEvent("session_kill", s.ToMap())
	}
	return err
}

// ShutdownAll terminates all PTY worker sessions cleanly.
func (h *Host) ShutdownAll() {
	h.mu.Lock()
	list := make([]*Session, 0, len(h.sessions))
	for _, s := range h.sessions {
		list = append(list, s)
	}
	h.sessions = map[string]*Session{}
	h.byName = map[string]*Session{}
	h.focusedID = ""
	h.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range list {
		wg.Add(1)
		go func(sess *Session) {
			defer wg.Done()
			_ = sess.Kill()
		}(s)
	}
	wg.Wait()
}

// ---------- ShellManager (Standalone OS Shells for /api/shells & /ws/shell/<id>) ----------

// ShellSession represents a standalone interactive OS shell session.
type ShellSession struct {
	ID        string
	Title     string
	Shell     string
	CWD       string
	Host      string
	HostAlias string
	Remote    bool
	PTY       *Session
	CreatedAt string
}

// ToMap returns the InteractiveShellSession JSON object matching daemon-http-ws-v1.
func (sh *ShellSession) ToMap() map[string]any {
	sh.PTY.mu.Lock()
	cols := sh.PTY.cols
	rows := sh.PTY.rows
	pid := sh.PTY.pid
	alive := sh.PTY.alive
	exitCode := sh.PTY.exitCode
	sh.PTY.mu.Unlock()

	return map[string]any{
		"id":         sh.ID,
		"title":      sh.Title,
		"shell":      sh.Shell,
		"shell_name": sh.Shell,
		"cwd":        sh.CWD,
		"host":       sh.Host,
		"host_alias": sh.HostAlias,
		"remote":     sh.Remote,
		"cols":       cols,
		"rows":       rows,
		"pid":        pid,
		"alive":      alive,
		"exit_code":  exitCode,
		"created_at": sh.CreatedAt,
	}
}

// CreateShellOptions configures creating a standalone OS shell.
type CreateShellOptions struct {
	CWD       string
	Host      string
	HostAlias string
	Remote    bool
	Title     string
	Cols      int
	Rows      int
	Cmd       []string // explicit command (required for remote SSH shells; optional override for tests)
}

// ShellManager manages standalone interactive OS shells (max 32 active shells).
type ShellManager struct {
	maxShells int
	mu        sync.Mutex
	shells    map[string]*ShellSession
}

// NewShellManager creates a ShellManager with default max 32 shells.
func NewShellManager(maxShells int) *ShellManager {
	if maxShells <= 0 {
		maxShells = DefaultMaxShells
	}
	return &ShellManager{
		maxShells: maxShells,
		shells:    map[string]*ShellSession{},
	}
}

// Create spawns a new interactive shell session.
func (m *ShellManager) Create(opts CreateShellOptions) (*ShellSession, error) {
	m.mu.Lock()
	active := 0
	for _, sh := range m.shells {
		if sh.PTY.IsAlive() {
			active++
		}
	}
	if active >= m.maxShells {
		m.mu.Unlock()
		return nil, ErrTooManyShells
	}
	m.mu.Unlock()

	host := strings.TrimSpace(opts.Host)
	hostAlias := strings.TrimSpace(opts.HostAlias)
	isRemote := opts.Remote || host != "" || hostAlias != ""

	var (
		spawnCWD   string
		displayCWD string
	)
	if isRemote {
		spawnCWD = ResolveLocalHome()
		displayCWD = strings.TrimSpace(opts.CWD)
	} else {
		spawnCWD = ResolveLocalCWD(opts.CWD)
		displayCWD = spawnCWD
	}

	cmd := opts.Cmd
	if len(cmd) == 0 {
		if isRemote {
			return nil, errors.New("remote shell command is required")
		}
		cmd = ResolveDefaultShell()
	}
	shellName := filepath.Base(cmd[0])
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = FormatShellTitle(shellName, displayCWD, host, hostAlias)
	}
	id := "sh-" + randHex(6)
	sess, err := StartSession(SpawnOptions{
		ID:   id,
		Name: title,
		Cmd:  cmd,
		CWD:  spawnCWD,
		Env:  BuildCleanShellEnv(spawnCWD, nil),
		Cols: opts.Cols,
		Rows: opts.Rows,
	})
	if err != nil {
		return nil, err
	}
	sh := &ShellSession{
		ID:        id,
		Title:     title,
		Shell:     shellName,
		CWD:       displayCWD,
		Host:      host,
		HostAlias: hostAlias,
		Remote:    isRemote,
		PTY:       sess,
		CreatedAt: sess.CreatedAt,
	}

	m.mu.Lock()
	m.shells[id] = sh
	m.mu.Unlock()
	return sh, nil
}

// Get returns the shell with id or nil.
func (m *ShellManager) Get(id string) *ShellSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.shells[id]
}

// List returns descriptors for all shells.
func (m *ShellManager) List() []map[string]any {
	m.mu.Lock()
	list := make([]*ShellSession, 0, len(m.shells))
	for _, sh := range m.shells {
		list = append(list, sh)
	}
	m.mu.Unlock()
	out := make([]map[string]any, 0, len(list))
	for _, sh := range list {
		out = append(out, sh.ToMap())
	}
	return out
}

// Resize resizes shell id.
func (m *ShellManager) Resize(id string, cols, rows int) error {
	sh := m.Get(id)
	if sh == nil {
		return ErrSessionNotFound
	}
	return sh.PTY.Resize(cols, rows)
}

// Delete kills and removes shell id.
func (m *ShellManager) Delete(id string) error {
	if !ShellIDRe.MatchString(id) {
		return ErrShellIDInvalid
	}
	m.mu.Lock()
	sh := m.shells[id]
	if sh != nil {
		delete(m.shells, id)
	}
	m.mu.Unlock()
	if sh == nil {
		return ErrSessionNotFound
	}
	return sh.PTY.Kill()
}

// ShutdownAll terminates all managed interactive shells cleanly.
func (m *ShellManager) ShutdownAll() {
	m.mu.Lock()
	list := make([]*ShellSession, 0, len(m.shells))
	for _, sh := range m.shells {
		list = append(list, sh)
	}
	m.shells = map[string]*ShellSession{}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, sh := range list {
		wg.Add(1)
		go func(s *ShellSession) {
			defer wg.Done()
			_ = s.PTY.Kill()
		}(sh)
	}
	wg.Wait()
}
