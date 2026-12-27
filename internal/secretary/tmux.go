package secretary

import (
	"bytes"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	DashMinCols           = 110
	DashSharePct          = 36
	DashDefaultSide       = "right"
	WorkerSidebarMinCols  = 110
	WorkerSidebarSharePct = 32
	WorkerSidebarRole     = "worker-sidebar"
	WorkerMainRole        = "worker"
)

// DashPanes lists dashboard pane roles from top to bottom.
var DashPanes = []string{"notices", "queue", "status", "reminders"}

var (
	dashShowCmdRe    = regexp.MustCompile(`\bdashboard show(?:\s+(\w+))?`)
	sidebarShowCmdRe = regexp.MustCompile(`\bsidebar show\b`)
)

// PaneInfo describes one tmux pane inside a window.
type PaneInfo struct {
	ID    string
	Role  string
	Index int
	Cmd   string
}

// WindowInfo describes one tmux window inside a session.
type WindowInfo struct {
	Index int
	ID    string
	Name  string
}

// WindowPlace records neighboring windows so `wake` can restore a worker's tab position.
type WindowPlace struct {
	Before [][2]string `json:"before"`
	After  [][2]string `json:"after"`
}

// TmuxRunner wraps tmux CLI calls with optional socket selection and test seam injection.
type TmuxRunner struct {
	Socket string
	// RunFn optionally replaces exec.Command("tmux", ...) in unit tests.
	RunFn func(args ...string) (string, error)
}

// NewTmuxRunner creates a TmuxRunner for the optional tmux -L socket.
func NewTmuxRunner(socket string) *TmuxRunner {
	return &TmuxRunner{Socket: strings.TrimSpace(socket)}
}

// Run executes `tmux [-L socket] args...` and returns stdout (trimmed of trailing CR/LF).
func (t *TmuxRunner) Run(args ...string) (string, error) {
	full := make([]string, 0, len(args)+2)
	if t != nil && t.Socket != "" {
		full = append(full, "-L", t.Socket)
	}
	full = append(full, args...)
	if t != nil && t.RunFn != nil {
		return t.RunFn(full...)
	}
	cmd := exec.Command("tmux", full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return stdout.String(), fmt.Errorf("tmux %s: %w (%s)", strings.Join(args, " "), err, msg)
		}
		return stdout.String(), fmt.Errorf("tmux %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

// RunQuiet executes tmux and returns trimmed stdout, ignoring non-zero exit codes.
func (t *TmuxRunner) RunQuiet(args ...string) string {
	out, _ := t.Run(args...)
	return strings.TrimRight(out, "\r\n")
}

// HasSession returns true if tmux session `sess` exists.
func (t *TmuxRunner) HasSession(sess string) bool {
	if strings.TrimSpace(sess) == "" {
		return false
	}
	_, err := t.Run("has-session", "-t", "="+sess)
	return err == nil
}

// WindowPanes lists panes in target's window, inferring @curia-role from start commands when unmarked.
func (t *TmuxRunner) WindowPanes(target string) []PaneInfo {
	out, err := t.Run("list-panes", "-t", target, "-F", "#{pane_id}|#{@curia-role}|#{pane_index}|#{pane_start_command}")
	if err != nil || strings.TrimSpace(out) == "" {
		return nil
	}
	var panes []PaneInfo
	for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
		parts := strings.SplitN(line, "|", 4)
		if len(parts) < 3 {
			continue
		}
		id, role, idxStr := parts[0], parts[1], parts[2]
		cmd := ""
		if len(parts) == 4 {
			cmd = parts[3]
		}
		if role == "" && cmd != "" {
			if m := dashShowCmdRe.FindStringSubmatch(cmd); len(m) >= 1 {
				if len(m) > 1 && m[1] != "" {
					role = m[1]
				} else {
					role = "status"
				}
			} else if sidebarShowCmdRe.MatchString(cmd) {
				role = WorkerSidebarRole
			}
		}
		idx, _ := strconv.Atoi(idxStr)
		panes = append(panes, PaneInfo{ID: id, Role: role, Index: idx, Cmd: cmd})
	}
	return panes
}

// SecretaryPane returns the secretary's pane ID in session `sess`, or "".
func (t *TmuxRunner) SecretaryPane(sess string) string {
	panes := t.WindowPanes("=" + sess + ":secretary")
	for _, p := range panes {
		if p.Role == "secretary" {
			return p.ID
		}
	}
	var plain []PaneInfo
	for _, p := range panes {
		if p.Role == "" {
			plain = append(plain, p)
		}
	}
	sort.Slice(plain, func(i, j int) bool { return plain[i].Index < plain[j].Index })
	if len(plain) > 0 {
		return plain[0].ID
	}
	return ""
}

// InSecretaryPane returns true if currentPane matches the secretary's pane in `sess`.
func (t *TmuxRunner) InSecretaryPane(sess, currentPane string) bool {
	if currentPane == "" || !t.HasSession(sess) {
		return false
	}
	return t.SecretaryPane(sess) == currentPane
}

// SessionWindows returns all windows in `sess` sorted by window index.
func (t *TmuxRunner) SessionWindows(sess string) []WindowInfo {
	out, err := t.Run("list-windows", "-t", "="+sess, "-F", "#{window_index} #{window_id} #{window_name}")
	if err != nil || strings.TrimSpace(out) == "" {
		return nil
	}
	var wins []WindowInfo
	for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
		parts := strings.SplitN(line, " ", 3)
		if len(parts) < 2 {
			continue
		}
		idx, err := strconv.Atoi(parts[0])
		if err != nil {
			continue
		}
		name := ""
		if len(parts) == 3 {
			name = parts[2]
		}
		wins = append(wins, WindowInfo{Index: idx, ID: parts[1], Name: name})
	}
	sort.Slice(wins, func(i, j int) bool { return wins[i].Index < wins[j].Index })
	return wins
}

// KeepSecretaryFirst moves the secretary window to the session's base-index.
func (t *TmuxRunner) KeepSecretaryFirst(sess string) {
	pane := t.SecretaryPane(sess)
	if pane == "" {
		return
	}
	win := strings.TrimSpace(t.RunQuiet("display-message", "-p", "-t", pane, "#{window_id}"))
	wins := t.SessionWindows(sess)
	if win == "" || len(wins) == 0 {
		return
	}
	found := false
	for _, w := range wins {
		if w.ID == win {
			found = true
			break
		}
	}
	if !found {
		return
	}
	baseStr := strings.TrimSpace(t.RunQuiet("display-message", "-p", "-t", "="+sess+":", "#{base-index}"))
	base, err := strconv.Atoi(baseStr)
	if err != nil {
		base = wins[0].Index
	}
	if wins[0].ID == win && wins[0].Index <= base {
		return
	}
	taken := false
	for _, w := range wins {
		if w.Index == base {
			taken = true
			break
		}
	}
	args := []string{"move-window", "-d"}
	if taken {
		args = append(args, "-b")
	}
	args = append(args, "-s", win, "-t", fmt.Sprintf("=%s:%d", sess, base))
	_, _ = t.Run(args...)
}

// WindowPlaceOf returns the neighboring windows of `windowID` inside `sess`.
func (t *TmuxRunner) WindowPlaceOf(sess, windowID string) *WindowPlace {
	wins := t.SessionWindows(sess)
	pos := -1
	for i, w := range wins {
		if w.ID == windowID {
			pos = i
			break
		}
	}
	if pos < 0 {
		return nil
	}
	place := &WindowPlace{
		Before: make([][2]string, 0, pos),
		After:  make([][2]string, 0, len(wins)-pos-1),
	}
	for i := pos - 1; i >= 0; i-- {
		place.Before = append(place.Before, [2]string{wins[i].ID, wins[i].Name})
	}
	for i := pos + 1; i < len(wins); i++ {
		place.After = append(place.After, [2]string{wins[i].ID, wins[i].Name})
	}
	return place
}

// AliveWindows returns a set of all live tmux window IDs across all sessions.
func (t *TmuxRunner) AliveWindows() map[string]bool {
	out, err := t.Run("list-windows", "-a", "-F", "#{window_id}")
	if err != nil {
		return map[string]bool{}
	}
	res := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if id := strings.TrimSpace(line); id != "" {
			res[id] = true
		}
	}
	return res
}

// CapturePane captures the visible pane content (with optional history lines).
func (t *TmuxRunner) CapturePane(target string, startLine int) string {
	args := []string{"capture-pane", "-p", "-t", target}
	if startLine != 0 {
		args = append(args, "-S", strconv.Itoa(startLine))
	}
	out, _ := t.Run(args...)
	return out
}

// SendKeys sends literal or special keys to a tmux pane.
func (t *TmuxRunner) SendKeys(target string, keys ...string) error {
	args := append([]string{"send-keys", "-t", target}, keys...)
	_, err := t.Run(args...)
	return err
}

// ExtendedKeys enables tmux extended-keys for Shift+Enter / Alt support on the server.
func (t *TmuxRunner) ExtendedKeys() {
	_, _ = t.Run("set-option", "-s", "extended-keys", "on")
}

// ClipboardForwarding enables OSC 52 clipboard forwarding (set-clipboard on).
func (t *TmuxRunner) ClipboardForwarding() {
	_, _ = t.Run("set-option", "-s", "set-clipboard", "on")
}

// PaneDead reports whether pane has exited (remain-on-exit dead pane: pane_dead == "1").
func (t *TmuxRunner) PaneDead(pane string) bool {
	if pane == "" {
		return false
	}
	return strings.TrimSpace(t.RunQuiet("display-message", "-p", "-t", pane, "#{pane_dead}")) == "1"
}

// SecretaryRunsCuria reports whether the secretary pane currently runs `curia run`.
func (t *TmuxRunner) SecretaryRunsCuria(sess, pane string) bool {
	if pane == "" {
		return false
	}
	cmd := strings.TrimSpace(t.RunQuiet("display-message", "-p", "-t", pane, "#{pane_start_command}"))
	if strings.Contains(cmd, " run") && strings.Contains(cmd, "curia") {
		return true
	}
	cur := strings.TrimSpace(t.RunQuiet("display-message", "-p", "-t", pane, "#{pane_current_command}"))
	return cur == "curia"
}
