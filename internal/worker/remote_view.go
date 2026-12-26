package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/tmuxcc"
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

	alive := m.Tmux.AliveWindows(sock, sess)
	if existing := strings.TrimSpace(w.String("local_window")); existing != "" && alive[existing] {
		m.arrangeLocalWorkerSidebar(cfg)
		if selectTab {
			_ = m.Tmux.SelectWindow(sock, existing)
			if pane := m.Tmux.ResolveWorkerPane(sock, existing); pane != "" {
				_ = m.Tmux.SelectPane(sock, pane)
			}
		}
		return existing
	}

	tabName := RemoteViewTabName(name, w.String("host_alias"), w.String("host"))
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
	if w == nil {
		return
	}
	lw := strings.TrimSpace(w.String("local_window"))
	if lw == "" {
		return
	}
	if cfg == nil {
		cfg = m.cfg()
	}
	sock := firstNonEmpty(m.Tmux.Socket, cfg.TmuxSocket)
	sess := firstNonEmpty(m.Tmux.Session, cfg.TmuxSession)
	_ = m.Tmux.KillWindow(sock, sess, lw)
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
	if !workerSidebarEnabled(cfg) || m.CuriaBin == "" {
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

// RunRemoteView attaches interactively to a remote worker's tmux window via `ssh -t`.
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

		argv, err := RemoteAttachCommand(w, cfg)
		if err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		runErr := cmd.Run()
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
