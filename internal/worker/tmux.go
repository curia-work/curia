package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
)

// TmuxRunner executes local tmux commands with strict socket/TMUX_TMPDIR isolation
// so tests and scoped sessions never touch the host's default tmux server.
type TmuxRunner struct {
	TmuxBin string
	Socket  string
	Session string
	TmpDir  string
	Bridge  *tmuxcc.Client
	Sleep   func(time.Duration)
}

func (t *TmuxRunner) bin() string {
	if t != nil && t.TmuxBin != "" {
		return t.TmuxBin
	}
	return "tmux"
}

func (t *TmuxRunner) env(sock string) []string {
	tmpDir := ""
	if t != nil {
		tmpDir = t.TmpDir
	}
	if tmpDir != "" || sock != "" {
		return tmuxcc.IsolatedEnv(tmpDir)
	}
	return os.Environ()
}

func (t *TmuxRunner) run(ctx context.Context, sock string, stdin string, args ...string) (string, error) {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}
	if sock == "" && t != nil {
		sock = t.Socket
	}
	full := make([]string, 0, len(args)+2)
	if sock != "" {
		full = append(full, "-L", sock)
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, t.bin(), full...)
	cmd.Env = t.env(sock)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// HasSession checks whether tmux session exists on sock.
func (t *TmuxRunner) HasSession(sock, session string) bool {
	if session == "" && t != nil {
		session = t.Session
	}
	if session == "" {
		return false
	}
	_, err := t.run(nil, sock, "", "has-session", "-t", "="+session)
	return err == nil
}

// SessionWindowInspect summarizes live and dead windows in a local tmux session
// while explicitly guarding secretary windows (pane %0 or secretary role).
type SessionWindowInspect struct {
	LiveWindows      map[string]bool
	DeadWindows      map[string]bool
	LiveNameToWindow map[string]string
	DeadNameToWindow map[string]string
	SecretaryWindows map[string]bool
}

// InspectSessionWindows inspects all panes in a local tmux session in one tmux call.
func (t *TmuxRunner) InspectSessionWindows(sock, session string) SessionWindowInspect {
	res := SessionWindowInspect{
		LiveWindows:      map[string]bool{},
		DeadWindows:      map[string]bool{},
		LiveNameToWindow: map[string]string{},
		DeadNameToWindow: map[string]string{},
		SecretaryWindows: map[string]bool{},
	}
	if session == "" && t != nil {
		session = t.Session
	}
	if session == "" {
		return res
	}
	raw, err := t.run(nil, sock, "",
		"list-panes", "-s", "-t", "="+session,
		"-F", "#{window_id}|#{window_name}|#{pane_id}|#{pane_dead}|#{@curia-role}|#{@curia_role}",
	)
	if err != nil {
		return res
	}
	winNames := map[string]string{}
	hasLiveWorkerPane := map[string]bool{}
	hasDeadWorkerPane := map[string]bool{}
	hasSidebarPane := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 6)
		if len(parts) < 4 {
			continue
		}
		wid := strings.TrimSpace(parts[0])
		wname := strings.TrimSpace(parts[1])
		pid := strings.TrimSpace(parts[2])
		dead := strings.TrimSpace(parts[3]) == "1"
		role1 := ""
		role2 := ""
		if len(parts) >= 5 {
			role1 = strings.ToLower(strings.TrimSpace(parts[4]))
		}
		if len(parts) >= 6 {
			role2 = strings.ToLower(strings.TrimSpace(parts[5]))
		}
		if wid == "" {
			continue
		}
		winNames[wid] = wname
		role := role1
		if role == "" {
			role = role2
		}
		if pid == "%0" || role == "secretary" || wname == "secretary" ||
			role == "notices" || role == "queue" || role == "status" ||
			role == "reminders" || role == "dashboard" {
			res.SecretaryWindows[wid] = true
		}
		if role == "worker-sidebar" || role == "sidebar" || strings.Contains(role, "sidebar") {
			hasSidebarPane[wid] = true
			continue
		}
		if role == "notices" || role == "queue" || role == "status" ||
			role == "reminders" || role == "dashboard" {
			continue
		}
		if dead {
			hasDeadWorkerPane[wid] = true
		} else {
			hasLiveWorkerPane[wid] = true
		}
	}
	for wid := range winNames {
		if hasLiveWorkerPane[wid] {
			res.LiveWindows[wid] = true
			if !res.SecretaryWindows[wid] {
				if wn := winNames[wid]; wn != "" {
					if _, exists := res.LiveNameToWindow[wn]; !exists {
						res.LiveNameToWindow[wn] = wid
					}
				}
			}
		} else if !res.SecretaryWindows[wid] && (hasDeadWorkerPane[wid] || hasSidebarPane[wid]) {
			res.DeadWindows[wid] = true
			if wn := winNames[wid]; wn != "" {
				if _, exists := res.DeadNameToWindow[wn]; !exists {
					res.DeadNameToWindow[wn] = wid
				}
			}
		}
	}
	return res
}

// AliveWindows returns a map of live window IDs (e.g. "@1") across the session (or server if session == "").
func (t *TmuxRunner) AliveWindows(sock, session string) map[string]bool {
	out := map[string]bool{}
	args := []string{"list-windows", "-F", "#{window_id}"}
	if session != "" {
		args = append(args, "-t", "="+session)
	} else {
		args = append(args, "-a")
	}
	raw, err := t.run(nil, sock, "", args...)
	if err != nil && session != "" {
		// Fallback to server-wide list if session name differs (e.g. adopted windows).
		raw, err = t.run(nil, sock, "", "list-windows", "-a", "-F", "#{window_id}")
	}
	if err != nil {
		return out
	}
	for _, line := range strings.Split(raw, "\n") {
		if id := strings.TrimSpace(line); id != "" {
			out[id] = true
		}
	}
	return out
}

// NewWindow spawns a new detached tmux window running cmd in dir.
// If the target session does not yet exist, it creates the detached session first.
func (t *TmuxRunner) NewWindow(sock, session, name, dir, cmd string) (windowID, paneID string, err error) {
	if session == "" && t != nil {
		session = t.Session
	}
	if session == "" {
		session = "curia"
	}
	newWindowArgs := func() []string {
		args := []string{
			"new-window", "-d",
			"-t", "=" + session + ":",
			"-P", "-F", "#{window_id} #{pane_id}",
			"-n", name,
		}
		if dir != "" {
			args = append(args, "-c", dir)
		}
		if cmd != "" {
			args = append(args, cmd)
		}
		return args
	}

	var out string
	if t.HasSession(sock, session) {
		out, err = t.run(nil, sock, "", newWindowArgs()...)
	} else {
		args := []string{
			"new-session", "-d",
			"-s", session,
			"-n", name,
			"-x", "120", "-y", "40",
			"-P", "-F", "#{window_id} #{pane_id}",
		}
		if dir != "" {
			args = append(args, "-c", dir)
		}
		if cmd != "" {
			args = append(args, cmd)
		}
		out, err = t.run(nil, sock, "", args...)
		if err != nil && strings.Contains(out, "duplicate session") {
			// Concurrent spawner created the session first; attach a new window instead.
			out, err = t.run(nil, sock, "", newWindowArgs()...)
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("tmux new-window %q failed: %v (%s)", name, err, strings.TrimSpace(out))
	}
	parts := strings.Fields(strings.TrimSpace(out))
	if len(parts) < 2 {
		return "", "", fmt.Errorf("unexpected tmux window output: %q", strings.TrimSpace(out))
	}
	// Lock window name so automatic-rename doesn't clobber the worker name.
	_, _ = t.run(nil, sock, "", "set-option", "-w", "-t", parts[0], "automatic-rename", "off")
	_, _ = t.run(nil, sock, "", "set-option", "-w", "-t", parts[0], "allow-rename", "off")
	return parts[0], parts[1], nil
}

// RespawnPane replaces the process inside paneID with cmd in dir.
func (t *TmuxRunner) RespawnPane(sock, paneID, dir, cmd string) error {
	args := []string{"respawn-pane", "-k", "-t", paneID}
	if dir != "" {
		args = append(args, "-c", dir)
	}
	if cmd != "" {
		args = append(args, cmd)
	}
	out, err := t.run(nil, sock, "", args...)
	if err != nil {
		return fmt.Errorf("tmux respawn-pane %s failed: %v (%s)", paneID, err, strings.TrimSpace(out))
	}
	return nil
}

// KillWindow kills a tmux window by ID (scoped to session if provided and windowID is unqualified).
func (t *TmuxRunner) KillWindow(sock, session, windowID string) error {
	if windowID == "" {
		return nil
	}
	target := windowID
	if session != "" && !strings.Contains(windowID, ":") && !strings.HasPrefix(windowID, "@") {
		target = "=" + session + ":" + windowID
	}
	out, err := t.run(nil, sock, "", "kill-window", "-t", target)
	if err != nil {
		msg := strings.TrimSpace(out)
		if msg != "" {
			return fmt.Errorf("tmux kill-window -t %s: %v (%s)", target, err, msg)
		}
		return fmt.Errorf("tmux kill-window -t %s: %v", target, err)
	}
	return nil
}

// IsSecretaryWindow reports whether windowID contains the secretary pane (%0),
// is named "secretary", or holds any secretary/dashboard pane role.
func (t *TmuxRunner) IsSecretaryWindow(sock, windowID string) bool {
	return t.IsSecretaryWindowForWorker(sock, windowID, "")
}

// IsSecretaryWindowForWorker reports whether windowID is a protected secretary window.
// When workerName is non-empty, pane %0 is permitted ONLY if the window has no
// secretary/dashboard role and is explicitly named after that registered worker
// (which happens when a worker is the very first window in a standalone tmux server).
func (t *TmuxRunner) IsSecretaryWindowForWorker(sock, windowID, workerName string) bool {
	if windowID == "" {
		return false
	}
	raw, err := t.run(nil, sock, "",
		"list-panes", "-t", windowID,
		"-F", "#{window_name}|#{pane_id}|#{@curia-role}|#{@curia_role}",
	)
	if err != nil {
		return false
	}
	workerLower := strings.ToLower(strings.TrimSpace(workerName))
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) < 2 {
			continue
		}
		wname := strings.ToLower(strings.TrimSpace(parts[0]))
		pid := strings.TrimSpace(parts[1])
		role := ""
		if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
			role = strings.ToLower(strings.TrimSpace(parts[2]))
		} else if len(parts) >= 4 {
			role = strings.ToLower(strings.TrimSpace(parts[3]))
		}
		if wname == "secretary" || isProtectedSecretaryRole(role) {
			return true
		}
		if pid == "%0" {
			if workerLower != "" && (wname == workerLower || strings.HasPrefix(wname, workerLower+"@")) {
				continue
			}
			return true
		}
	}
	return false
}

func isProtectedSecretaryRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "secretary", "notices", "queue", "status", "reminders", "dashboard":
		return true
	}
	return false
}

// SessionWindowDetail summarizes one tmux window and its panes for orphan detection.
type SessionWindowDetail struct {
	ID            string
	Name          string
	PaneIDs       []string
	IsSecretary   bool
	HasSidebar    bool
	AllDead       bool
	AutoRenameOn  bool
	StartCommands []string
}

// ListSessionWindowDetails lists all windows and pane metadata in a local tmux session.
// Returns (nil, nil) when the session or server genuinely does not exist; returns an error
// when tmux cannot be contacted (e.g. sandbox socket permission denied).
func (t *TmuxRunner) ListSessionWindowDetails(sock, session string) ([]SessionWindowDetail, error) {
	if session == "" && t != nil {
		session = t.Session
	}
	if session == "" {
		return nil, nil
	}
	raw, err := t.run(nil, sock, "",
		"list-panes", "-s", "-t", "="+session,
		"-F", "#{window_id}|#{window_name}|#{pane_id}|#{pane_dead}|#{@curia-role}|#{@curia_role}|#{automatic-rename}|#{pane_start_command}",
	)
	if err != nil {
		msg := strings.TrimSpace(raw)
		wrapped := fmt.Errorf("tmux list-panes -s -t =%s: %v (%s)", session, err, msg)
		if isLocalTmuxTargetGone(sock, wrapped) {
			return nil, nil
		}
		return nil, wrapped
	}

	var order []string
	byID := map[string]*SessionWindowDetail{}
	hasLivePane := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 8)
		if len(parts) < 4 {
			continue
		}
		wid := strings.TrimSpace(parts[0])
		if wid == "" {
			continue
		}
		wname := strings.TrimSpace(parts[1])
		pid := strings.TrimSpace(parts[2])
		dead := strings.TrimSpace(parts[3]) == "1"
		role := ""
		if len(parts) >= 5 && strings.TrimSpace(parts[4]) != "" {
			role = strings.ToLower(strings.TrimSpace(parts[4]))
		} else if len(parts) >= 6 {
			role = strings.ToLower(strings.TrimSpace(parts[5]))
		}
		autoRename := false
		if len(parts) >= 7 {
			ar := strings.ToLower(strings.TrimSpace(parts[6]))
			autoRename = ar == "1" || ar == "on"
		}
		startCmd := ""
		if len(parts) >= 8 {
			startCmd = strings.TrimSpace(parts[7])
		}

		wd := byID[wid]
		if wd == nil {
			wd = &SessionWindowDetail{
				ID:           wid,
				Name:         wname,
				AllDead:      true,
				AutoRenameOn: autoRename,
			}
			byID[wid] = wd
			order = append(order, wid)
		}
		if pid != "" {
			wd.PaneIDs = append(wd.PaneIDs, pid)
		}
		if startCmd != "" {
			wd.StartCommands = append(wd.StartCommands, startCmd)
		}
		if pid == "%0" || strings.EqualFold(wname, "secretary") || isProtectedSecretaryRole(role) {
			wd.IsSecretary = true
		}
		if role == "worker-sidebar" || role == "sidebar" || strings.Contains(role, "sidebar") {
			wd.HasSidebar = true
			continue
		}
		if !dead {
			hasLivePane[wid] = true
		}
	}

	out := make([]SessionWindowDetail, 0, len(order))
	for _, wid := range order {
		wd := byID[wid]
		if hasLivePane[wid] {
			wd.AllDead = false
		}
		out = append(out, *wd)
	}
	return out, nil
}

// isLocalTmuxTargetGone reports whether a local tmux error proves the target window/session
// is genuinely already gone (as opposed to sandbox/permission/socket access errors).
func isLocalTmuxTargetGone(sock string, err error) bool {
	if err == nil {
		return true
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "permission denied") ||
		strings.Contains(low, "operation not permitted") ||
		strings.Contains(low, "connection refused") ||
		strings.Contains(low, "failed to connect to server") ||
		strings.Contains(low, "executable file not found") {
		return false
	}
	if strings.Contains(low, "can't find window") ||
		strings.Contains(low, "can't find session") ||
		strings.Contains(low, "can't find pane") {
		return true
	}
	// tmux <=3.3 reports "no server running on <sock>"; tmux 3.4+ reports
	// "error connecting to <sock> (No such file or directory)" when no server exists.
	noServer := strings.Contains(low, "no server running") ||
		(strings.Contains(low, "error connecting to") && strings.Contains(low, "no such file or directory"))
	if noServer {
		// If TMUX env points at this socket (e.g. sandboxed secretary running inside tmux
		// where /tmp/tmux-<uid> is hidden by the sandbox), missing socket is NOT
		// confirmation that the window is gone.
		if tmuxEnv := strings.TrimSpace(os.Getenv("TMUX")); tmuxEnv != "" {
			envSockPath, _, _ := strings.Cut(tmuxEnv, ",")
			envSockName := filepath.Base(strings.TrimSpace(envSockPath))
			targetSock := strings.TrimSpace(sock)
			if targetSock == "" || targetSock == "default" || targetSock == envSockName {
				return false
			}
		}
		var sockPath string
		if idx := strings.Index(low, "no server running on "); idx >= 0 {
			rest := strings.TrimSpace(err.Error()[idx+len("no server running on "):])
			sockPath = strings.TrimRight(rest, ").\n\r ")
		} else if idx := strings.Index(low, "error connecting to "); idx >= 0 {
			rest := strings.TrimSpace(err.Error()[idx+len("error connecting to "):])
			if pIdx := strings.Index(rest, " ("); pIdx >= 0 {
				rest = rest[:pIdx]
			}
			sockPath = strings.TrimSpace(rest)
		}
		if sockPath != "" {
			if _, statErr := os.Stat(filepath.Dir(sockPath)); statErr != nil && errors.Is(statErr, os.ErrPermission) {
				return false
			}
		}
		return true
	}
	return false
}

// RenameWindow renames a tmux window and disables automatic-rename / allow-rename.
func (t *TmuxRunner) RenameWindow(sock, windowID, newName string) error {
	if windowID == "" {
		return nil
	}
	if out, err := t.run(nil, sock, "", "rename-window", "-t", windowID, newName); err != nil {
		return fmt.Errorf("tmux rename-window %s -> %s: %v (%s)", windowID, newName, err, strings.TrimSpace(out))
	}
	_, _ = t.run(nil, sock, "", "set-option", "-w", "-t", windowID, "automatic-rename", "off")
	_, _ = t.run(nil, sock, "", "set-option", "-w", "-t", windowID, "allow-rename", "off")
	return nil
}

// SelectWindow switches tmux focus to windowID.
func (t *TmuxRunner) SelectWindow(sock, windowID string) error {
	if windowID == "" {
		return nil
	}
	_, err := t.run(nil, sock, "", "select-window", "-t", windowID)
	return err
}

// SelectPane switches tmux pane focus to paneID.
func (t *TmuxRunner) SelectPane(sock, paneID string) error {
	if paneID == "" {
		return nil
	}
	_, err := t.run(nil, sock, "", "select-pane", "-t", paneID)
	return err
}

// SetPaneOption sets a pane-scoped tmux option (e.g. remain-on-exit).
func (t *TmuxRunner) SetPaneOption(sock, paneID, opt, val string) {
	if paneID == "" {
		return
	}
	_, _ = t.run(nil, sock, "", "set-option", "-p", "-t", paneID, opt, val)
}

// UnsetPaneOption unsets a pane-scoped tmux option.
func (t *TmuxRunner) UnsetPaneOption(sock, paneID, opt string) {
	if paneID == "" {
		return
	}
	_, _ = t.run(nil, sock, "", "set-option", "-p", "-u", "-t", paneID, opt)
}

// PaneDead reports whether paneID has exited (pane_dead != "0").
func (t *TmuxRunner) PaneDead(sock, paneID string) bool {
	if paneID == "" {
		return true
	}
	out, err := t.run(nil, sock, "", "display", "-p", "-t", paneID, "#{pane_dead}")
	if err != nil {
		return true
	}
	return strings.TrimSpace(out) != "0"
}

// CapturePane captures visible pane text (and scrollback if lines > 0).
func (t *TmuxRunner) CapturePane(sock, target string, lines int, keepANSI bool) (string, error) {
	if target == "" {
		return "", fmt.Errorf("empty tmux target")
	}
	args := []string{"capture-pane", "-p", "-J"}
	if keepANSI {
		args = append(args, "-e")
	}
	if lines > 0 {
		args = append(args, "-S", fmt.Sprintf("-%d", lines))
	}
	args = append(args, "-t", target)
	return t.run(nil, sock, "", args...)
}

// SendKeys sends key sequences (e.g. "Escape", "C-c", "Enter", "1") to target.
func (t *TmuxRunner) SendKeys(sock, target string, keys ...string) error {
	if target == "" || len(keys) == 0 {
		return nil
	}
	args := append([]string{"send-keys", "-t", target}, keys...)
	out, err := t.run(nil, sock, "", args...)
	if err != nil {
		return fmt.Errorf("tmux send-keys %v to %s: %v (%s)", keys, target, err, strings.TrimSpace(out))
	}
	return nil
}

// SendLiteral sends literal text via `tmux send-keys -l`.
func (t *TmuxRunner) SendLiteral(sock, target, text string) error {
	if target == "" || text == "" {
		return nil
	}
	out, err := t.run(nil, sock, "", "send-keys", "-t", target, "-l", text)
	if err != nil {
		return fmt.Errorf("tmux send-keys -l to %s: %v (%s)", target, err, strings.TrimSpace(out))
	}
	return nil
}

// BracketedPaste delivers text into target using tmux named buffer + paste-buffer -p -d,
// optionally waiting submitDelay before sending Enter.
func (t *TmuxRunner) BracketedPaste(sock, target, text string, submit bool, submitDelay time.Duration) error {
	if target == "" {
		return fmt.Errorf("empty tmux target")
	}
	bufName := fmt.Sprintf("curia-send-%d-%d", os.Getpid(), time.Now().UnixNano())
	if out, err := t.run(nil, sock, text, "load-buffer", "-b", bufName, "-"); err != nil {
		return fmt.Errorf("tmux load-buffer failed: %v (%s)", err, strings.TrimSpace(out))
	}
	if out, err := t.run(nil, sock, "", "paste-buffer", "-p", "-d", "-b", bufName, "-t", target); err != nil {
		_, _ = t.run(nil, sock, "", "delete-buffer", "-b", bufName)
		return fmt.Errorf("tmux paste-buffer failed: %v (%s)", err, strings.TrimSpace(out))
	}
	if submit {
		if submitDelay > 0 {
			if t != nil && t.Sleep != nil {
				t.Sleep(submitDelay)
			} else {
				time.Sleep(submitDelay)
			}
		}
		if err := t.SendKeys(sock, target, "Enter"); err != nil {
			return err
		}
	}
	return nil
}

// ResolveWorkerPane resolves the primary (non-sidebar) pane ID for a tmux window.
func (t *TmuxRunner) ResolveWorkerPane(sock, windowID string) string {
	if windowID == "" {
		return ""
	}
	if strings.HasPrefix(windowID, "%") {
		return windowID
	}
	// Use printable '|' delimiter (tmux 3.7+ sanitizes literal '\t' in -F format output to '_').
	out, err := t.run(nil, sock, "", "list-panes", "-t", windowID, "-F", "#{pane_id}|#{@curia-role}|#{@curia_role}")
	if err != nil {
		return windowID
	}
	first := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 3)
		pid := parts[0]
		role := ""
		if len(parts) >= 2 && parts[1] != "" {
			role = parts[1]
		} else if len(parts) >= 3 {
			role = parts[2]
		}
		if first == "" {
			first = pid
		}
		rl := strings.ToLower(strings.TrimSpace(role))
		if rl != "sidebar" && rl != "worker-sidebar" && !strings.Contains(rl, "sidebar") {
			return pid
		}
	}
	if first != "" {
		return first
	}
	return windowID
}

// WorkerTarget returns the best pane/window target and tmux socket for a local worker record.
func (t *TmuxRunner) WorkerTarget(w registry.Worker, defaultSock string) (sock, target string) {
	sock = w.String("tmux_socket")
	if sock == "" {
		sock = defaultSock
	}
	if sock == "" && t != nil {
		sock = t.Socket
	}
	if pid := strings.TrimSpace(w.String("pane_id")); pid != "" {
		return sock, pid
	}
	win := strings.TrimSpace(w.String("window"))
	if win == "" {
		return sock, ""
	}
	return sock, t.ResolveWorkerPane(sock, win)
}

// WindowPlace records the window's index within session for restoring placement on wake.
func (t *TmuxRunner) WindowPlace(sock, session, windowID string) string {
	if session == "" || windowID == "" {
		return ""
	}
	out, err := t.run(nil, sock, "", "list-windows", "-t", "="+session, "-F", "#{window_id} #{window_index}")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == windowID {
			return fields[1]
		}
	}
	return ""
}

// ListSessionPanes returns all pane IDs currently in session.
func (t *TmuxRunner) ListSessionPanes(sock, session string) map[string]bool {
	out := map[string]bool{}
	if session == "" {
		return out
	}
	raw, err := t.run(nil, sock, "", "list-panes", "-s", "-t", "="+session+":", "-F", "#{pane_id}")
	if err != nil {
		return out
	}
	for _, line := range strings.Fields(raw) {
		if line != "" {
			out[line] = true
		}
	}
	return out
}

// MoveWindow moves windowID into targetSession.
func (t *TmuxRunner) MoveWindow(sock, windowID, targetSession string) {
	if windowID == "" || targetSession == "" {
		return
	}
	_, _ = t.run(nil, sock, "", "move-window", "-d", "-s", windowID, "-t", "="+targetSession+":")
}
