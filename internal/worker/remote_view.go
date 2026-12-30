package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/util"
	"golang.org/x/sys/unix"
)

// RemoteViewTabName builds the local tmux mirror tab name for a remote worker,
// matching legacy `<name>@<host_label>` (truncated to 32 bytes).
func RemoteViewTabName(name, hostAlias, host string) string {
	hostLabel := firstNonEmpty(strings.TrimSpace(hostAlias), strings.TrimSpace(host), "remote")
	tab := name + "@" + hostLabel
	if len(tab) > 32 {
		tab = tab[:32]
	}
	return tab
}

// RemoteAttachCommand builds the interactive `ssh -t` argv that attaches to a remote
// worker's tmux window via an ephemeral grouped view session (`destroy-unattached on`,
// `status off`, `aggressive-resize on`) so each local mirror tab views its own remote
// worker independently without nested tmux status bars.
func RemoteAttachCommand(w registry.Worker, cfg *config.Config) ([]string, error) {
	if w == nil {
		return nil, wrapErr(ErrInvalidInput, "nil worker")
	}
	win := strings.TrimSpace(w.String("window"))
	if win == "" {
		return nil, wrapErr(ErrPrecondition, "remote worker has no window")
	}
	hc, err := remoteHostFromWorker(w, cfg)
	if err != nil {
		return nil, err
	}
	qSess := agents.ShellQuote(hc.TmuxSession)
	qWin := agents.ShellQuote(win)
	remoteCmd := fmt.Sprintf(
		"tmux new-session -t %s \\; set-option destroy-unattached on \\; set-option status off \\; set-window-option aggressive-resize on \\; select-window -t %s",
		qSess, qWin,
	)
	argv := []string{
		"ssh", "-t",
		"-o", "ControlMaster=no",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
	}
	if hc.Port > 0 {
		argv = append(argv, "-p", strconv.Itoa(hc.Port))
	}
	if hc.IdentityFile != "" {
		argv = append(argv, "-i", remote.ExpandTilde(hc.IdentityFile, ""))
	}
	argv = append(argv, "--", hc.Target, remoteCmd)
	return argv, nil
}

// OpenRemoteViewTab opens (or reuses) a local tmux mirror tab (`<name>@<host_label>`)
// in the local curia tmux session for remote worker `name` without stealing focus
// unless `selectTab` is true. Returns the local tmux window ID, or "" if no local
// tmux session is running.
func (m *Manager) OpenRemoteViewTab(name string, w registry.Worker, cfg *config.Config, selectTab bool) string {
	if w == nil || w.String("host") == "" || w.String("window") == "" {
		return ""
	}
	if cfg == nil {
		cfg = m.cfg()
	}
	sock := firstNonEmpty(m.Tmux.Socket, cfg.TmuxSocket)
	sess := firstNonEmpty(m.Tmux.Session, cfg.TmuxSession)
	if sess == "" || !m.Tmux.HasSession(sock, sess) {
		return ""
	}

	inspect := m.Tmux.InspectSessionWindows(sock, sess)
	tabName := RemoteViewTabName(name, w.String("host_alias"), w.String("host"))
	killedWin := ""
	if existing := strings.TrimSpace(w.String("local_window")); existing != "" && !inspect.SecretaryWindows[existing] {
		if inspect.LiveWindows[existing] {
			m.arrangeLocalWorkerSidebar(cfg)
			if selectTab {
				_ = m.Tmux.SelectWindow(sock, existing)
				if pane := m.Tmux.ResolveWorkerPane(sock, existing); pane != "" {
					_ = m.Tmux.SelectPane(sock, pane)
				}
			}
			return existing
		}
		if inspect.DeadWindows[existing] {
			_ = m.Tmux.KillWindow(sock, sess, existing)
			killedWin = existing
		}
	}
	// Idempotency guard: reuse an existing live mirror window with the exact tab name
	// (never touching secretary windows) instead of spawning duplicate `<name>@<host>` tabs.
	if byName := inspect.LiveNameToWindow[tabName]; byName != "" && !inspect.SecretaryWindows[byName] {
		_ = m.Registry.Update(func(reg *registry.Registry) error {
			if rw := reg.Workers[name]; rw != nil {
				rw["local_window"] = byName
			}
			return nil
		})
		m.arrangeLocalWorkerSidebar(cfg)
		if selectTab {
			_ = m.Tmux.SelectWindow(sock, byName)
			if pane := m.Tmux.ResolveWorkerPane(sock, byName); pane != "" {
				_ = m.Tmux.SelectPane(sock, pane)
			}
		}
		return byName
	}
	if deadByName := inspect.DeadNameToWindow[tabName]; deadByName != "" && deadByName != killedWin && !inspect.SecretaryWindows[deadByName] {
		_ = m.Tmux.KillWindow(sock, sess, deadByName)
	}

	viewCmd := fmt.Sprintf("CURIA_HOME=%s %s remote-view %s",
		agents.ShellQuote(m.Home),
		agents.ShellQuote(m.CuriaBin),
		agents.ShellQuote(name),
	)
	localWin, _, err := m.Tmux.NewWindow(sock, sess, tabName, "", viewCmd)
	if err != nil || localWin == "" {
		return ""
	}

	_ = m.Registry.Update(func(reg *registry.Registry) error {
		if rw := reg.Workers[name]; rw != nil {
			rw["local_window"] = localWin
		}
		return nil
	})

	m.arrangeLocalWorkerSidebar(cfg)
	if selectTab {
		_ = m.Tmux.SelectWindow(sock, localWin)
		if pane := m.Tmux.ResolveWorkerPane(sock, localWin); pane != "" {
			_ = m.Tmux.SelectPane(sock, pane)
		}
	}
	return localWin
}

// CloseRemoteViewTab closes a remote worker's local tmux mirror tab if present
// (best-effort; never affects the remote worker or any other local window).
func (m *Manager) CloseRemoteViewTab(w registry.Worker, cfg *config.Config) {
	_ = m.CloseRemoteViewTabErr(w, cfg)
}

// CloseRemoteViewTabErr closes a remote worker's local tmux mirror tab if present,
// returning any non-benign tmux failure (and refusing to touch a secretary window).
func (m *Manager) CloseRemoteViewTabErr(w registry.Worker, cfg *config.Config) error {
	if w == nil {
		return nil
	}
	lw := strings.TrimSpace(w.String("local_window"))
	if lw == "" {
		return nil
	}
	if cfg == nil {
		cfg = m.cfg()
	}
	sock := firstNonEmpty(m.Tmux.Socket, cfg.TmuxSocket)
	sess := firstNonEmpty(m.Tmux.Session, cfg.TmuxSession)
	if m.Tmux.IsSecretaryWindowForWorker(sock, lw, w.String("name")) {
		return fmt.Errorf("refusing to kill protected secretary window %s", lw)
	}
	err := m.Tmux.KillWindow(sock, sess, lw)
	if err != nil && !isLocalTmuxTargetGone(sock, err) {
		return err
	}
	return nil
}

func workerSidebarEnabled(cfg *config.Config) bool {
	if cfg == nil || cfg.Raw == nil {
		return true
	}
	v, ok := cfg.Raw["worker_sidebar"]
	if !ok || v == nil {
		return true
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return !agents.SettingOff(x)
	case float64:
		return x != 0
	case int:
		return x != 0
	default:
		return true
	}
}

func (m *Manager) arrangeLocalWorkerSidebar(cfg *config.Config) {
	if !workerSidebarEnabled(cfg) || m.CuriaBin == "" || util.IsGoTestBinary(m.CuriaBin) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.CuriaBin, "sidebar", "layout")
	var baseEnv []string
	if m.Tmux != nil && (m.Tmux.TmpDir != "" || m.Tmux.Socket != "") {
		baseEnv = tmuxcc.IsolatedEnv(m.Tmux.TmpDir)
	} else {
		baseEnv = os.Environ()
	}
	cmd.Env = append(baseEnv, "CURIA_HOME="+m.Home)
	_ = cmd.Run()
}

// RunRemoteView attaches interactively to a remote worker's tmux window via `ssh -t`
// proxied through a local Go PTY when stdin is a TTY, seamlessly intercepting:
//   - Bracketed paste / drag-and-drop of local image files -> SFTP upload & path rewrite
//   - Ctrl+V (0x16 / CSI-u) when local clipboard contains an image -> save locally, SFTP upload, inject remote path
//
// Intended to run inside a local tmux mirror tab (`<name>@<host>`): auto-reconnects on
// transient SSH drops while the remote worker stays alive, and exits cleanly once the
// worker is closed/shelved or the user detaches (rc == 0).
func (m *Manager) RunRemoteView(ctx context.Context, rawName string, retryDelay time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	name := strings.TrimSpace(rawName)
	if !ValidWorkerName(name) {
		return wrapErr(ErrInvalidInput, "bad worker name %q", rawName)
	}
	if retryDelay < 0 {
		retryDelay = 2 * time.Second
	}

	stdinFD := int(os.Stdin.Fd())
	stdinIsTTY := isTermFD(stdinFD)
	var stdinCh chan []byte
	if stdinIsTTY {
		// Single persistent os.Stdin reader across reconnects so no goroutine steals
		// keystrokes after a transient SSH disconnect.
		stdinCh = make(chan []byte, 32)
		go func() {
			defer close(stdinCh)
			buf := make([]byte, 4096)
			for {
				n, err := os.Stdin.Read(buf)
				if n > 0 {
					cp := make([]byte, n)
					copy(cp, buf[:n])
					select {
					case stdinCh <- cp:
					case <-ctx.Done():
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
	}

	uploader := &remoteViewUploader{mgr: m}
	defer uploader.Close()

	for {
		if ctx.Err() != nil {
			return nil
		}
		cfg := m.cfg()
		w, err := m.Registry.Lookup(name, false)
		if err != nil || w == nil || w.String("host") == "" || w.String("status") == "SHELVED" || w.String("window") == "" {
			return nil
		}
		checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		alive := m.remoteWindowAlive(checkCtx, w, cfg)
		cancel()
		if !alive {
			return nil
		}

		hc, err := remoteHostFromWorker(w, cfg)
		if err != nil {
			return err
		}
		uploader.SetHost(hc)

		argv, err := RemoteAttachCommand(w, cfg)
		if err != nil {
			return err
		}

		var runErr error
		if stdinIsTTY {
			runErr = m.runRemoteViewPTYSession(ctx, argv, stdinFD, stdinCh, uploader)
		} else {
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.Stdin = os.Stdin
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			runErr = cmd.Run()
		}

		if runErr == nil || ctx.Err() != nil {
			return nil
		}
		rc := 1
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			rc = exitErr.ExitCode()
			if rc == 0 {
				return nil
			}
		}

		// Reset cached SFTP client after an SSH drop so the next upload reconnects cleanly.
		uploader.ResetDirect()

		// Re-check whether the worker is still registered and alive remotely before reconnecting.
		wAfter, err := m.Registry.Lookup(name, false)
		if err != nil || wAfter == nil || wAfter.String("host") == "" || wAfter.String("status") == "SHELVED" || wAfter.String("window") == "" {
			return nil
		}
		recheckCtx, recancel := context.WithTimeout(ctx, 15*time.Second)
		stillAlive := m.remoteWindowAlive(recheckCtx, wAfter, cfg)
		recancel()
		if !stillAlive {
			return nil
		}

		fmt.Fprintf(os.Stdout, "[curia] connection to %s lost (rc %d); reconnecting in %ds...\n",
			wAfter.String("host"), rc, int(retryDelay.Seconds()))
		if retryDelay > 0 {
			timer := time.NewTimer(retryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}
	}
}

func (m *Manager) runRemoteViewPTYSession(ctx context.Context, argv []string, stdinFD int, stdinCh <-chan []byte, uploader *remoteViewUploader) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	ptmx, err := pty.Start(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = ptmx.Close() }()

	_ = pty.InheritSize(os.Stdin, ptmx)
	winchCh := make(chan os.Signal, 2)
	signal.Notify(winchCh, syscall.SIGWINCH)
	winchDone := make(chan struct{})
	go func() {
		defer close(winchDone)
		for range winchCh {
			_ = pty.InheritSize(os.Stdin, ptmx)
		}
	}()
	defer func() {
		signal.Stop(winchCh)
		close(winchCh)
		<-winchDone
	}()

	restoreTerm := makeRawTerm(stdinFD)
	defer restoreTerm()

	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()

	var stdoutMu sync.Mutex
	writeNotice := func(msg string) {
		stdoutMu.Lock()
		defer stdoutMu.Unlock()
		fmt.Fprintf(os.Stderr, "\r\n[curia] %s\r\n", msg)
	}

	proxy := NewRemotePasteProxy(RemotePasteProxyOptions{
		Home:      m.Home,
		SyncFile:  uploader.SyncFile,
		SyncBytes: uploader.SyncBytes,
		Clipboard: &OSClipboardReader{},
		OnNotice:  writeNotice,
		Now:       m.Now,
	})

	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		buf := make([]byte, 16*1024)
		for {
			n, rerr := ptmx.Read(buf)
			if n > 0 {
				stdoutMu.Lock()
				_, _ = os.Stdout.Write(buf[:n])
				stdoutMu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()

	inDone := make(chan struct{})
	go func() {
		defer close(inDone)
		_ = proxy.RunChunks(sessCtx, stdinCh, ptmx)
	}()

	runErr := cmd.Wait()
	restoreTerm()
	sessCancel()
	_ = ptmx.Close()
	<-inDone
	<-outDone
	return runErr
}

// remoteViewUploader uploads local attachments for `curia remote-view`, preferring the
// local daemon's persistent HostMux via UDS (`remote.sync_attachments`) and falling back
// to a lazily dialed, cached Go SSH+SFTP connection.
type remoteViewUploader struct {
	mgr *Manager

	mu       sync.Mutex
	hc       RemoteHostConfig
	syncer   *remote.AttachmentSyncer
	closeFn  func() error
}

func (u *remoteViewUploader) SetHost(hc RemoteHostConfig) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.hc.Target != hc.Target || u.hc.Port != hc.Port || u.hc.IdentityFile != hc.IdentityFile {
		u.resetLocked()
	}
	u.hc = hc
}

func (u *remoteViewUploader) ResetDirect() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.resetLocked()
}

func (u *remoteViewUploader) Close() {
	u.ResetDirect()
}

func (u *remoteViewUploader) resetLocked() {
	if u.syncer != nil {
		_ = u.syncer.Close()
		u.syncer = nil
	}
	if u.closeFn != nil {
		_ = u.closeFn()
		u.closeFn = nil
	}
}

func (u *remoteViewUploader) ensureSyncerLocked(ctx context.Context) (*remote.AttachmentSyncer, error) {
	if u.syncer != nil {
		return u.syncer, nil
	}
	dialCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cli, closeFn, err := u.mgr.dialRemote(dialCtx, u.hc)
	if err != nil {
		return nil, err
	}
	u.closeFn = closeFn
	u.syncer = remote.NewAttachmentSyncer(cli, remote.AttachmentSyncOptions{})
	return u.syncer, nil
}

func (u *remoteViewUploader) SyncFile(ctx context.Context, localPath string, allowNonImage bool) (*remote.AttachmentSyncResult, error) {
	u.mu.Lock()
	hc := u.hc
	u.mu.Unlock()

	if res, handled, err := u.mgr.syncRemoteAttachmentViaDaemon(ctx, hc, localPath, allowNonImage); handled {
		return res, err
	}

	u.mu.Lock()
	defer u.mu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		syncer, err := u.ensureSyncerLocked(ctx)
		if err != nil {
			return nil, err
		}
		opCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		res, serr := syncer.SyncFile(opCtx, localPath, remote.AttachmentSyncOptions{
			AllowNonImage: allowNonImage,
		})
		cancel()
		if serr == nil {
			return res, nil
		}
		// If the cached direct SSH connection dropped, reset and retry once.
		if attempt == 0 && !isLocalValidationError(serr) {
			u.resetLocked()
			continue
		}
		return nil, serr
	}
	return nil, errors.New("remote attachment upload failed")
}

func (u *remoteViewUploader) SyncBytes(ctx context.Context, data []byte, filename, mimeType string) (*remote.AttachmentSyncResult, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		syncer, err := u.ensureSyncerLocked(ctx)
		if err != nil {
			return nil, err
		}
		opCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		res, serr := syncer.SyncBytes(opCtx, data, filename, mimeType, remote.AttachmentSyncOptions{})
		cancel()
		if serr == nil {
			return res, nil
		}
		if attempt == 0 && !isLocalValidationError(serr) {
			u.resetLocked()
			continue
		}
		return nil, serr
	}
	return nil, errors.New("remote attachment upload failed")
}

func isLocalValidationError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "exceeds") ||
		strings.Contains(s, "not a regular file") ||
		strings.Contains(s, "magic header") ||
		strings.Contains(s, "unsupported") ||
		strings.Contains(s, "executable") ||
		strings.Contains(s, "protected path")
}

func isTermFD(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, workerTermiosGetReq)
	return err == nil
}

func makeRawTerm(fd int) func() {
	orig, err := unix.IoctlGetTermios(fd, workerTermiosGetReq)
	if err != nil || orig == nil {
		return func() {}
	}
	raw := *orig
	// Standard POSIX cfmakeraw flags so all keystrokes (Ctrl+C, Ctrl+V, Esc, Tab, arrows) pass cleanly.
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, workerTermiosSetReq, &raw); err != nil {
		return func() {}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unix.IoctlSetTermios(fd, workerTermiosSetReq, orig)
		})
	}
}

// Suppress unused import warning on platforms where io is used via RunRemoteView helpers.
var _ = io.EOF
