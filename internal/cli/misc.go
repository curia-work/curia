package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
)

const (
	lessonsHeaderZH = "# 秘书的教训（用户说「复盘」时交给 curia worker 归类，处理过的移到「已处理」）\n\n"
	lessonsHeaderEN = "# The secretary's lessons (sorted by a curia worker at the daily review; reviewed ones move to Done)\n\n"
)

func doneHeading(text string) string {
	if strings.Contains(text, "\n## Done") && !strings.Contains(text, "\n## 已处理") {
		return "\n## Done"
	}
	return "\n## 已处理"
}

func runLesson(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lesson: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia lesson TYPE SITUATION CORRECTION")
		return 0
	}
	if len(pa.pos) != 3 {
		fmt.Fprintln(os.Stderr, "usage: curia lesson TYPE SITUATION CORRECTION")
		return 2
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	if err := recordLesson(home, cfg, pa.pos[0], pa.pos[1], pa.pos[2], time.Now()); err != nil {
		fmt.Fprintf(os.Stderr, "curia lesson: %v\n", err)
		return 1
	}
	fmt.Println("noted")
	return 0
}

func recordLesson(home string, cfg *config.Config, lessonType, situation, correction string, now time.Time) error {
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	path := filepath.Join(home, "lessons.md")
	var text string
	if b, err := os.ReadFile(path); err == nil {
		text = string(b)
	} else if os.IsNotExist(err) {
		text = cfg.Tr(lessonsHeaderZH, lessonsHeaderEN)
	} else {
		return err
	}

	dateStr := now.Format("2006-01-02")
	quoted := cfg.Tr(fmt.Sprintf("「%s」\n", correction), fmt.Sprintf("\"%s\"\n", correction))
	entry := fmt.Sprintf("- %s · %s · %s · %s", dateStr, lessonType, situation, quoted)

	mark := doneHeading(text)
	var updated string
	if idx := strings.Index(text, mark); idx >= 0 {
		pending := text[:idx]
		done := text[idx+len(mark):]
		updated = strings.TrimRight(pending, "\n") + "\n" + entry + "\n" + strings.TrimLeft(mark, "\n") + done
	} else {
		updated = strings.TrimRight(text, "\n") + "\n" + entry
	}
	return os.WriteFile(path, []byte(updated), 0o644)
}

// ---------- curia resurrect-hook (replaces contrib/resurrect-agent-commands.py) ----------

var (
	resurrectUUIDFullRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	resurrectUUIDAnyRe  = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
)

type paneKey struct {
	session string
	window  string
	pane    string
}

type resurrectRunner struct {
	procRoot     string
	homeDir      string
	logPath      string
	listPanes    func() (string, error)
	listSessions func() (string, error)
	stdout       io.Writer
	now          func() time.Time
}

func defaultResurrectRunner() *resurrectRunner {
	userHome, _ := os.UserHomeDir()
	return &resurrectRunner{
		procRoot: "/proc",
		homeDir:  userHome,
		logPath:  filepath.Join(userHome, ".tmux", "resurrect-agents.log"),
		listPanes: func() (string, error) {
			// Use printable '|' delimiter (tmux 3.7+ sanitizes literal '\t' in -F format output to '_').
			// Place fixed fields first and free-form #{session_name} last so session names containing '|' parse safely.
			out, err := exec.Command("tmux", "list-panes", "-a", "-F", "#{window_index}|#{pane_index}|#{pane_pid}|#{session_name}").Output()
			return string(out), err
		},
		listSessions: func() (string, error) {
			// Place fixed #{@resurrect-skip} flag first and free-form #{session_name} last.
			out, err := exec.Command("tmux", "list-sessions", "-F", "#{@resurrect-skip}|#{session_name}").Output()
			return string(out), err
		},
		stdout: os.Stdout,
		now:    time.Now,
	}
}

func (r *resurrectRunner) log(msg string) {
	if r.logPath == "" {
		return
	}
	nowFn := r.now
	if nowFn == nil {
		nowFn = time.Now
	}
	if err := os.MkdirAll(filepath.Dir(r.logPath), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(r.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "%s %s\n", nowFn().Format("2006-01-02T15:04:05"), msg)
}

func (r *resurrectRunner) readCmdline(pid int) []string {
	raw, err := os.ReadFile(filepath.Join(r.procRoot, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil
	}
	parts := bytes.Split(raw, []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}

func (r *resurrectRunner) readComm(pid int) string {
	raw, err := os.ReadFile(filepath.Join(r.procRoot, strconv.Itoa(pid), "comm"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (r *resurrectRunner) readEnviron(pid int) map[string]string {
	raw, err := os.ReadFile(filepath.Join(r.procRoot, strconv.Itoa(pid), "environ"))
	if err != nil {
		return map[string]string{}
	}
	env := map[string]string{}
	for _, item := range bytes.Split(raw, []byte{0}) {
		idx := bytes.IndexByte(item, '=')
		if idx < 0 {
			continue
		}
		env[string(item[:idx])] = string(item[idx+1:])
	}
	return env
}

func (r *resurrectRunner) childMap() map[int][]int {
	children := map[int][]int{}
	entries, err := os.ReadDir(r.procRoot)
	if err != nil {
		return children
	}
	for _, de := range entries {
		pid, err := strconv.Atoi(de.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(r.procRoot, de.Name(), "stat"))
		if err != nil {
			continue
		}
		stat := string(raw)
		end := strings.LastIndexByte(stat, ')')
		if end < 0 || end+2 >= len(stat) {
			continue
		}
		fields := strings.Fields(stat[end+2:])
		if len(fields) < 2 {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}
	for ppid := range children {
		sort.Ints(children[ppid])
	}
	return children
}

func resurrectDescendants(root int, children map[int][]int, limit int) []int {
	type node struct {
		pid   int
		depth int
	}
	var found []int
	queue := []node{{pid: root, depth: 0}}
	seen := map[int]bool{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur.pid] || cur.depth > limit {
			continue
		}
		seen[cur.pid] = true
		found = append(found, cur.pid)
		if cur.depth == limit {
			continue
		}
		for _, ch := range children[cur.pid] {
			queue = append(queue, node{pid: ch, depth: cur.depth + 1})
		}
	}
	return found
}

func resurrectUUIDFromArgs(args []string) string {
	for i, arg := range args {
		if (arg == "--resume" || arg == "--continue" || arg == "resume") && i+1 < len(args) {
			if resurrectUUIDFullRe.MatchString(args[i+1]) {
				return args[i+1]
			}
		}
		if strings.HasPrefix(arg, "--resume=") {
			val := strings.TrimPrefix(arg, "--resume=")
			if resurrectUUIDFullRe.MatchString(val) {
				return val
			}
		}
	}
	return ""
}

func (r *resurrectRunner) claudeSessionID(pid int, args []string, env map[string]string) string {
	var candidates []string
	if cfgDir := env["CLAUDE_CONFIG_DIR"]; cfgDir != "" {
		candidates = append(candidates, filepath.Join(cfgDir, "sessions", fmt.Sprintf("%d.json", pid)))
	}
	if r.homeDir != "" {
		candidates = append(candidates, filepath.Join(r.homeDir, ".claude", "sessions", fmt.Sprintf("%d.json", pid)))
	}
	for _, p := range candidates {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var data map[string]any
		if json.Unmarshal(b, &data) != nil {
			continue
		}
		if sid, ok := data["sessionId"].(string); ok && resurrectUUIDFullRe.MatchString(sid) {
			return sid
		}
	}
	return resurrectUUIDFromArgs(args)
}

func (r *resurrectRunner) cursorChatID(pid int, args []string) string {
	if explicit := resurrectUUIDFromArgs(args); explicit != "" {
		return explicit
	}
	fdDir := filepath.Join(r.procRoot, strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return ""
	}
	for _, de := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, de.Name()))
		if err != nil || !strings.HasSuffix(target, "/store.db") {
			continue
		}
		parts := strings.Split(target, "/")
		hasChats, hasCursor := false, false
		for _, p := range parts {
			if p == "chats" {
				hasChats = true
			}
			if p == ".cursor" {
				hasCursor = true
			}
		}
		if !hasChats || !hasCursor || len(parts) < 2 {
			continue
		}
		chatID := parts[len(parts)-2]
		if resurrectUUIDFullRe.MatchString(chatID) {
			return chatID
		}
	}
	return ""
}

func (r *resurrectRunner) codexSessionID(pid int, args []string) string {
	if explicit := resurrectUUIDFromArgs(args); explicit != "" {
		return explicit
	}
	fdDir := filepath.Join(r.procRoot, strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return ""
	}
	for _, de := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, de.Name()))
		if err != nil || !strings.Contains(target, "codex") {
			continue
		}
		if m := resurrectUUIDAnyRe.FindString(target); m != "" {
			return m
		}
	}
	return ""
}

func (r *resurrectRunner) resumeCommand(pid int) string {
	args := r.readCmdline(pid)
	if len(args) == 0 {
		return ""
	}
	base := filepath.Base(args[0])
	comm := r.readComm(pid)
	env := r.readEnviron(pid)
	invoked := env["CURSOR_INVOKED_AS"]

	if base == "claude" || comm == "claude" {
		if sid := r.claudeSessionID(pid, args, env); sid != "" {
			return "claude --resume " + sid
		}
		return ""
	}
	if base == "agent" || base == "cursor-agent" || invoked == "agent" || invoked == "cursor-agent" {
		if cid := r.cursorChatID(pid, args); cid != "" {
			return "agent --resume " + cid
		}
		return ""
	}
	if base == "codex" || comm == "codex" {
		if sid := r.codexSessionID(pid, args); sid != "" {
			return "codex resume " + sid
		}
		return ""
	}
	return ""
}

func (r *resurrectRunner) resumeCommandForPane(panePID int, children map[int][]int) string {
	for _, pid := range resurrectDescendants(panePID, children, 6) {
		if cmd := r.resumeCommand(pid); cmd != "" {
			return cmd
		}
	}
	return ""
}

func (r *resurrectRunner) paneIndex() (map[paneKey]int, error) {
	out, err := r.listPanes()
	if err != nil {
		return nil, err
	}
	mapping := map[paneKey]int{}
	for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
		if line == "" {
			continue
		}
		var session, win, pane, pidStr string
		if strings.Contains(line, "|") {
			// Pipe format: window_index|pane_index|pane_pid|session_name (session_name may contain '|').
			fields := strings.SplitN(line, "|", 4)
			if len(fields) != 4 {
				continue
			}
			win, pane, pidStr, session = fields[0], fields[1], fields[2], fields[3]
		} else {
			// Legacy tab format (used by older test fixtures): session_name\twindow_index\tpane_index\tpane_pid.
			fields := strings.Split(line, "\t")
			if len(fields) != 4 {
				continue
			}
			session, win, pane, pidStr = fields[0], fields[1], fields[2], fields[3]
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil {
			continue
		}
		mapping[paneKey{session: session, window: win, pane: pane}] = pid
	}
	return mapping, nil
}

func (r *resurrectRunner) skippedSessions() (map[string]bool, error) {
	out, err := r.listSessions()
	if err != nil {
		return nil, err
	}
	skipped := map[string]bool{}
	for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
		if line == "" {
			continue
		}
		var session, flag string
		if strings.Contains(line, "|") {
			// Pipe format: @resurrect-skip|session_name (session_name may contain '|').
			flag, session, _ = strings.Cut(line, "|")
		} else {
			// Legacy tab format: session_name\t@resurrect-skip.
			session, flag, _ = strings.Cut(line, "\t")
		}
		if flag != "" && flag != "0" && flag != "off" {
			skipped[session] = true
		}
	}
	return skipped, nil
}

func (r *resurrectRunner) rewrite(path string) (int, error) {
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	panes, err := r.paneIndex()
	if err != nil {
		return 0, err
	}
	children := r.childMap()
	skipped, err := r.skippedSessions()
	if err != nil {
		return 0, err
	}

	original := string(rawBytes)
	var rewritten []string
	changes := 0
	dropped := 0

	// Split preserving trailing newline semantics matching Python splitlines(keepends=True)
	for len(original) > 0 {
		var line string
		if idx := strings.IndexByte(original, '\n'); idx >= 0 {
			line = original[:idx+1]
			original = original[idx+1:]
		} else {
			line = original
			original = ""
		}
		newline := ""
		body := line
		if strings.HasSuffix(line, "\n") {
			newline = "\n"
			body = line[:len(line)-1]
		}
		fields := strings.Split(body, "\t")
		if len(fields) > 2 && (fields[0] == "pane" || fields[0] == "window" || fields[0] == "grouped_session") {
			if skipped[fields[1]] || (fields[0] == "grouped_session" && skipped[fields[2]]) {
				dropped++
				continue
			}
		}
		if len(fields) > 0 && fields[0] == "state" {
			for i := 1; i < len(fields); i++ {
				if skipped[fields[i]] {
					fields[i] = ""
				}
			}
			rewritten = append(rewritten, strings.Join(fields, "\t")+newline)
			continue
		}
		if len(fields) < 11 || fields[0] != "pane" {
			rewritten = append(rewritten, line)
			continue
		}
		key := paneKey{session: fields[1], window: fields[2], pane: fields[5]}
		panePID, ok := panes[key]
		if !ok || panePID == 0 {
			rewritten = append(rewritten, line)
			continue
		}
		cmd := r.resumeCommandForPane(panePID, children)
		if cmd == "" {
			rewritten = append(rewritten, line)
			continue
		}
		fields[10] = ":" + cmd
		rewritten = append(rewritten, strings.Join(fields, "\t")+newline)
		changes++
		r.log(fmt.Sprintf("%s:%s.%s -> %s", key.session, key.window, key.pane, cmd))
	}

	if err := os.WriteFile(path, []byte(strings.Join(rewritten, "")), 0o644); err != nil {
		return changes, err
	}
	if dropped > 0 {
		names := make([]string, 0, len(skipped))
		for s := range skipped {
			names = append(names, s)
		}
		sort.Strings(names)
		r.log(fmt.Sprintf("left out %d line(s) of @resurrect-skip session(s) %s", dropped, strings.Join(names, ", ")))
	}
	r.log(fmt.Sprintf("rewrote %d pane(s) in %s", changes, path))
	return changes, nil
}

func (r *resurrectRunner) check() error {
	panes, err := r.paneIndex()
	if err != nil {
		return err
	}
	children := r.childMap()
	skipped, err := r.skippedSessions()
	if err != nil {
		return err
	}
	keys := make([]paneKey, 0, len(panes))
	for k := range panes {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].session != keys[j].session {
			return keys[i].session < keys[j].session
		}
		wi, _ := strconv.Atoi(keys[i].window)
		wj, _ := strconv.Atoi(keys[j].window)
		if wi != wj {
			return wi < wj
		}
		pi, _ := strconv.Atoi(keys[i].pane)
		pj, _ := strconv.Atoi(keys[j].pane)
		return pi < pj
	})
	out := r.stdout
	if out == nil {
		out = os.Stdout
	}
	for _, k := range keys {
		cmd := ""
		if skipped[k.session] {
			cmd = "(not saved: @resurrect-skip)"
		} else {
			cmd = r.resumeCommandForPane(panes[k], children)
		}
		if cmd == "" {
			cmd = "-"
		}
		fmt.Fprintf(out, "%s:%s.%s\t%s\n", k.session, k.window, k.pane, cmd)
	}
	return nil
}

func runResurrectHook(args []string) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Println("usage: curia resurrect-hook SAVE_FILE | --check")
		return 0
	}
	r := defaultResurrectRunner()
	if len(args) == 1 && args[0] == "--check" {
		if err := r.check(); err != nil {
			fmt.Fprintf(os.Stderr, "curia resurrect-hook: %v\n", err)
			return 1
		}
		return 0
	}
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: curia resurrect-hook SAVE_FILE | --check")
		return 0
	}
	if _, err := r.rewrite(args[0]); err != nil {
		r.log(fmt.Sprintf("error: %v", err))
	}
	return 0
}
