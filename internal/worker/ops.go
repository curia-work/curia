package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/util"
)

var (
	peekNoiseRE      = regexp.MustCompile(`^(?:[─━═┄┈╌╍⎯\-_=·•\s]{4,}|[▀▄█▌▐░▒▓\s]+)$`)
	peekSpaceRunRE   = regexp.MustCompile(`[ \t]{4,}`)
)

const peekMaxLineRunes = 220

func compactPeekLine(line string) string {
	trimmedRight := strings.TrimRight(line, " \t")
	// Preserve short leading indentation (up to 4 spaces) while collapsing wide terminal padding gaps.
	leadLen := len(trimmedRight) - len(strings.TrimLeft(trimmedRight, " \t"))
	lead := ""
	rest := trimmedRight
	if leadLen > 0 {
		if leadLen > 4 {
			lead = "    "
		} else {
			lead = trimmedRight[:leadLen]
		}
		rest = trimmedRight[leadLen:]
	}
	rest = peekSpaceRunRE.ReplaceAllString(rest, "  ")
	return util.TruncateEllipsis(lead+rest, peekMaxLineRunes)
}

// ---------- Rename ----------

// RenameResult describes the outcome of Manager.Rename.
type RenameResult struct {
	Old     string   `json:"old"`
	New     string   `json:"new"`
	Running bool     `json:"running"`
	Details []string `json:"details,omitempty"`
	Message string   `json:"message"`
}

// Rename renames a worker across registry.json, workers/<name>, reports/<name>.log,
// tmux window, pending reminders, open queue/notice items, and (for live Claude sessions)
// its Claude Code messaging socket.
func (m *Manager) Rename(ctx context.Context, oldName, newName string) (*RenameResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := m.cfg()
	oldName = strings.TrimSpace(oldName)
	newName = strings.TrimSpace(newName)

	reg, err := m.Registry.Read()
	if err != nil {
		return nil, err
	}
	w, exists := reg.Workers[oldName]
	if !exists {
		nowAs := m.ResolveName(oldName)
		if nowAs != oldName {
			return nil, wrapErr(ErrNotFound, "no worker %s (it is called %s now)", oldName, nowAs)
		}
		return nil, wrapErr(ErrNotFound, "no worker %s; see `curia status`", oldName)
	}
	if w.String("host") != "" {
		return nil, wrapErr(ErrInvalidInput, "%s is a remote worker on %s: renaming remote workers is not supported (its remote bridge socket and token are bound to its worker name)", oldName, w.String("host"))
	}
	if newName == oldName {
		return nil, wrapErr(ErrInvalidInput, "%s is called that already", oldName)
	}
	if !ValidWorkerName(newName) {
		return nil, wrapErr(ErrInvalidInput, "bad worker name %q: lowercase letters, digits, dashes, up to 32, starting with a letter or digit", newName)
	}
	if newName == cfg.SecretaryName {
		return nil, wrapErr(ErrInvalidInput, "%s is the secretary's name", newName)
	}
	if existing, ok := reg.Workers[newName]; ok {
		return nil, wrapErr(ErrConflict, "%s is taken by another worker (%s); pick another name, or close that one first", newName, existing.String("status"))
	}
	if aliases := m.RenamedAliases(); aliases[newName] != "" && aliases[newName] != oldName {
		return nil, wrapErr(ErrConflict, "%s was %s's name, and %s's process still calls its hooks with it until it is restarted; pick another name", newName, aliases[newName], aliases[newName])
	}

	ag, err := m.agentForWorker(w)
	if err != nil {
		return nil, err
	}
	running := m.workerAlive(w, cfg)
	var holder *ClaudeSession
	if !ag.Spec().External {
		holder = m.liveHolder(w.String("session"))
	}
	if running && !ag.Spec().External && holder == nil && w["simulated"] != true {
		// Allow rename in isolated tests if no live Claude session file exists ONLY when simulated;
		// otherwise enforce Claude Code session socket rename invariant when session ID is recorded.
		if w.String("session") != "" {
			return nil, wrapErr(ErrPrecondition, "NOT RENAMED: %s is running in %s, but no live Claude Code session of its (%s) is found, so its session would keep the old name. Try again once it is up (`curia peek %s`).",
				oldName, w.String("window"), w.String("session"), oldName)
		}
	}

	// Reject if another live Claude session already holds newName.
	for _, s := range m.claudeSessions() {
		if strings.EqualFold(s.Name, newName) && (holder == nil || s.SessionID != holder.SessionID) {
			return nil, wrapErr(ErrConflict, "a live Claude Code session is already called %s (pid %d, %s): pick another name.",
				newName, s.PID, firstNonEmpty(s.Tmux, s.CWD))
		}
	}

	var said []string
	if holder != nil {
		if err := m.renameClaudeSession(holder, newName); err != nil {
			return nil, wrapErr(ErrPrecondition, "NOT RENAMED: %s's Claude Code session could not be renamed (%v); nothing was changed. By hand: `/rename %s` in its window, when its input box is empty, then run this again.",
				oldName, err, newName)
		}
		said = append(said, cfg.Tr(
			fmt.Sprintf("会话名 %s → %s（经它的消息 socket，对话和输入框都没碰）", holder.Name, newName),
			fmt.Sprintf("session name %s → %s (through its messaging socket; conversation and input box untouched)", holder.Name, newName),
		))
	}

	base := filepath.Join(m.Home, "workers")
	var delegates []string
	var startName string
	var updatedW registry.Worker
	if err := m.Registry.Update(func(r *registry.Registry) error {
		if _, dup := r.Workers[newName]; dup {
			return wrapErr(ErrConflict, "NOT RENAMED: the registry changed meanwhile; check `curia status` and try again")
		}
		orig, ok := r.Workers[oldName]
		if !ok {
			return wrapErr(ErrNotFound, "NOT RENAMED: %s disappeared from registry", oldName)
		}
		delete(r.Workers, oldName)
		orig["name"] = newName
		hist, _ := orig["renamed_from"].([]any)
		orig["renamed_from"] = append(hist, map[string]any{"name": oldName, "at": m.nowISO()})
		r.Workers[newName] = orig
		updatedW = orig

		for n, v := range r.Workers {
			if v.String("delegated_by") == oldName {
				v["delegated_by"] = newName
				delegates = append(delegates, n)
			}
		}
		if r.Focus == oldName {
			r.Focus = newName
		}

		oldPath := filepath.Join(base, oldName)
		newPath := filepath.Join(base, newName)
		var realOld string
		if _, serr := os.Stat(oldPath); serr == nil {
			if rp, rerr := filepath.EvalSymlinks(oldPath); rerr == nil {
				realOld = rp
			} else {
				realOld = oldPath
			}
		}
		if fi, lerr := os.Lstat(oldPath); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(oldPath)
		}
		if realOld != "" && filepath.Base(realOld) != newName {
			putAside(newPath)
			if running {
				_ = os.Symlink(filepath.Base(realOld), newPath)
			} else {
				_ = os.Rename(realOld, newPath)
			}
		} else if realOld == "" {
			putAside(newPath)
		}

		// Update registry["renamed"] aliases.
		kept := map[string]any{}
		if prev, ok := r.Extra["renamed"].(map[string]any); ok {
			for o, target := range prev {
				if s, ok := target.(string); ok && s != oldName {
					kept[o] = s
				}
			}
		}
		startName = oldName
		if realOld != "" {
			startName = filepath.Base(realOld)
		}
		if running && startName != newName {
			kept[startName] = newName
		}
		if len(kept) > 0 {
			r.Extra["renamed"] = kept
		} else {
			delete(r.Extra, "renamed")
		}

		if _, err := os.Stat(m.logPath(oldName)); err == nil {
			putAside(m.logPath(newName))
			_ = os.Rename(m.logPath(oldName), m.logPath(newName))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	m.syncAliasesFile()

	if len(delegates) > 0 {
		said = append(said, cfg.Tr(
			fmt.Sprintf("委托关系：%s 的委托人改成 %s", strings.Join(delegates, "、"), newName),
			fmt.Sprintf("delegations: %s now for %s", strings.Join(delegates, ", "), newName),
		))
	}

	if running && updatedW.String("window") != "" {
		sock := updatedW.String("tmux_socket")
		if sock == "" {
			sock = cfg.TmuxSocket
		}
		_ = m.Tmux.RenameWindow(sock, updatedW.String("window"), newName)
		said = append(said, cfg.Tr(
			fmt.Sprintf("tmux 窗口 %s 改名 %s（automatic-rename、allow-rename 关）", updatedW.String("window"), newName),
			fmt.Sprintf("tmux window %s renamed %s (automatic-rename, allow-rename off)", updatedW.String("window"), newName),
		))
	}

	if movedRems := m.retargetReminders(oldName, newName); len(movedRems) > 0 {
		said = append(said, cfg.Tr(
			fmt.Sprintf("定时任务 %s 改给 %s", strings.Join(movedRems, "、"), newName),
			fmt.Sprintf("reminders %s now for %s", strings.Join(movedRems, ", "), newName),
		))
	}

	var tagged []string
	tagged = append(tagged, retagMarkdownFile(filepath.Join(m.Home, "queue.md"), oldName, newName, func(heading string) bool {
		sec := queue.QueueSectionOf(heading)
		return sec != "" && sec != "done"
	})...)
	tagged = append(tagged, retagMarkdownFile(filepath.Join(m.Home, "notices.md"), oldName, newName, func(heading string) bool {
		return queue.NoticeSectionOf(heading) == "open"
	})...)
	if len(tagged) > 0 {
		said = append(said, cfg.Tr(
			fmt.Sprintf("标着 [%s] 的未结条目 %s 改标 [%s]", oldName, strings.Join(tagged, " "), newName),
			fmt.Sprintf("open items tagged [%s] retagged [%s]: %s", oldName, newName, strings.Join(tagged, " ")),
		))
	}

	_ = m.AppendLog(newName, "renamed", fmt.Sprintf("%s → %s", oldName, newName))

	var msgLines []string
	head := cfg.Tr(
		fmt.Sprintf("%s 已改名 %s：注册表、workers/ 目录、汇报日志", oldName, newName),
		fmt.Sprintf("renamed %s to %s: registry, workers/ dir, report log", oldName, newName),
	)
	if len(said) > 0 {
		head += cfg.Tr("；", "; ") + strings.Join(said, cfg.Tr("；", "; "))
	}
	head += cfg.Tr("。", ".")
	msgLines = append(msgLines, head)
	if running {
		msgLines = append(msgLines, cfg.Tr(
			fmt.Sprintf("它的进程是以 %s 起的：hook、规则里的 `curia report %s` 等仍用旧名，curia 当作 %s，不用告诉它；下次 wake / 换模型时换成新名。%s 这个名字到那时才能再给别的 worker 用。", startName, startName, newName, startName),
			fmt.Sprintf("Its process started as %s: its hooks and the `curia report %s` in its rules still use that name, which curia takes as %s; no need to tell it. Its next wake or model switch brings the new name in. Until then %s can't be given to another worker.", startName, startName, newName, startName),
		))
	}
	if holder != nil {
		msgLines = append(msgLines, cfg.Tr(
			fmt.Sprintf("给它发消息用 SendMessage(to: %q)。", newName),
			fmt.Sprintf("Message it with SendMessage(to: %q).", newName),
		))
	} else if !ag.Spec().External && updatedW.String("session") != "" {
		msgLines = append(msgLines, cfg.Tr(
			fmt.Sprintf("它没在跑：下次 wake 时会话名改成 %s。", newName),
			fmt.Sprintf("Not running: its session takes the name %s at its next wake.", newName),
		))
	}

	return &RenameResult{
		Old:     oldName,
		New:     newName,
		Running: running,
		Details: said,
		Message: strings.Join(msgLines, "\n"),
	}, nil
}

func (m *Manager) renameClaudeSession(holder *ClaudeSession, newName string) error {
	if holder == nil || holder.MessagingSocketPath == "" {
		return fmt.Errorf("its sessions file names no messaging socket")
	}
	frames := make([]map[string]any, 0, 2)
	if tok := m.readClaudePeerToken(holder.PID); tok != "" {
		frames = append(frames, map[string]any{"type": "auth", "token": tok})
	}
	frames = append(frames, map[string]any{
		"type":       "control",
		"action":     "rename",
		"name":       newName,
		"session_id": holder.SessionID,
	})
	if err := writeClaudeSocketFrames(holder.MessagingSocketPath, frames); err != nil {
		return fmt.Errorf("its messaging socket %s: %w", holder.MessagingSocketPath, err)
	}
	deadline := m.Now().Add(8 * time.Second)
	for m.Now().Before(deadline) {
		m.Sleep(250 * time.Millisecond)
		if h := m.liveHolder(holder.SessionID); h != nil && h.Name == newName {
			return nil
		}
	}
	return fmt.Errorf("it did not adopt name %q within 8s", newName)
}

func (m *Manager) retargetReminders(oldName, newName string) []string {
	path := filepath.Join(m.Home, "reminders.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc map[string]any
	var list []map[string]any
	isObj := false
	if json.Unmarshal(raw, &doc) == nil && doc != nil {
		if items, ok := doc["items"].([]any); ok {
			isObj = true
			for _, it := range items {
				if im, ok := it.(map[string]any); ok {
					list = append(list, im)
				}
			}
		}
	}
	if !isObj {
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil
		}
	}
	var moved []string
	for _, r := range list {
		st, _ := r["status"].(string)
		tgt, _ := r["target"].(string)
		if (st == "" || st == "pending" || st == "open") && tgt == oldName {
			r["target"] = newName
			if id, _ := r["id"].(string); id != "" {
				moved = append(moved, id)
			}
		}
	}
	if len(moved) == 0 {
		return nil
	}
	var out []byte
	if isObj {
		doc["items"] = list
		out, _ = json.MarshalIndent(doc, "", "  ")
	} else {
		out, _ = json.MarshalIndent(list, "", "  ")
	}
	_ = util.AtomicWriteFile(path, append(out, '\n'), 0o644, 0o755)
	return moved
}

func retagMarkdownFile(path, oldName, newName string, isOpen func(string) bool) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := util.SplitLines(string(raw))
	itemRE := regexp.MustCompile(`^(\s*(?:[0-9A-Za-z]{1,4}\.|[-*])\s+(?:#(\d+)\s+)?)\[` + regexp.QuoteMeta(oldName) + `\]`)
	inOpen := false
	var done []string
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			inOpen = isOpen(line)
			continue
		}
		if !inOpen {
			continue
		}
		if m := itemRE.FindStringSubmatchIndex(line); len(m) >= 4 {
			prefix := line[m[2]:m[3]]
			rest := line[m[1]:]
			lines[i] = prefix + "[" + newName + "]" + rest
			if len(m) >= 6 && m[4] >= 0 && m[5] >= 0 {
				done = append(done, "#"+line[m[4]:m[5]])
			} else {
				done = append(done, util.TruncateRunes(strings.TrimSpace(line), 40))
			}
		}
	}
	if len(done) > 0 {
		_ = util.AtomicWriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644, 0o755)
	}
	return done
}

// ---------- Redir ----------

// RedirResult describes the outcome of Manager.Redir.
type RedirResult struct {
	Old     string   `json:"old"`
	New     string   `json:"new"`
	Moved   []string `json:"moved"`
	Message string   `json:"message"`
}

// Redir updates all workers recorded under oldDir to point at newDir and remembers
// the move in registry.json["moved"] for future wakes and archived delegations.
func (m *Manager) Redir(oldDir, newDir string) (*RedirResult, error) {
	oldAbs, err := filepath.Abs(expandHomePath(strings.TrimSpace(oldDir)))
	if err != nil {
		return nil, wrapErr(ErrInvalidInput, "bad old dir %q: %v", oldDir, err)
	}
	oldAbs = filepath.Clean(oldAbs)
	newAbs, err := filepath.Abs(expandHomePath(strings.TrimSpace(newDir)))
	if err != nil {
		return nil, wrapErr(ErrInvalidInput, "bad new dir %q: %v", newDir, err)
	}
	if rp, err := filepath.EvalSymlinks(newAbs); err == nil {
		newAbs = rp
	}
	if fi, err := os.Stat(newAbs); err != nil || !fi.IsDir() {
		return nil, wrapErr(ErrNotFound, "%s: no such directory", newAbs)
	}
	if _, err := os.Stat(oldAbs); err == nil {
		return nil, wrapErr(ErrConflict, "%s is still there; redir is for a directory that moved away. To move one worker: `curia wake NAME --dir %s`", oldAbs, newAbs)
	}
	if newAbs == oldAbs || strings.HasPrefix(newAbs, oldAbs+string(os.PathSeparator)) {
		return nil, wrapErr(ErrInvalidInput, "%s is inside %s", newAbs, oldAbs)
	}

	var moved []string
	if err := m.Registry.Update(func(reg *registry.Registry) error {
		for name, w := range reg.Workers {
			d := w.String("dir")
			if d == oldAbs || strings.HasPrefix(d, oldAbs+"/") {
				if w.String("moved_from") == "" {
					w["moved_from"] = d
				}
				w["dir"] = newAbs + d[len(oldAbs):]
				moved = append(moved, fmt.Sprintf("%s (%s): %s", name, w.String("status"), w.String("dir")))
			}
		}
		mvMap, _ := reg.Extra["moved"].(map[string]any)
		if mvMap == nil {
			mvMap = map[string]any{}
		}
		mvMap[oldAbs] = newAbs
		reg.Extra["moved"] = mvMap
		return nil
	}); err != nil {
		return nil, err
	}

	body := "no worker was recorded there"
	if len(moved) > 0 {
		body = "\n  " + strings.Join(moved, "\n  ")
	}
	msg := fmt.Sprintf("%s → %s: %s\nRemembered for archived delegations too. `curia wake NAME` resumes a shelved one there.", oldAbs, newAbs, body)
	return &RedirResult{
		Old:     oldAbs,
		New:     newAbs,
		Moved:   moved,
		Message: msg,
	}, nil
}

// ---------- Interrupt ----------

// InterruptResult describes the outcome of Manager.Interrupt.
type InterruptResult struct {
	Name    string `json:"name"`
	Key     string `json:"key"`
	Message string `json:"message"`
}

// Interrupt sends the agent's interrupt key (Escape or C-c) to a running worker.
func (m *Manager) Interrupt(ctx context.Context, rawName string) (*InterruptResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := m.cfg()
	name := m.ResolveName(rawName)
	w, err := m.Registry.Lookup(name, false)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, wrapErr(ErrNotFound, "no worker %s", name)
	}
	ag, err := m.agentForWorker(w)
	if err != nil {
		return nil, err
	}
	key := ag.Spec().InterruptKey
	if key == "" {
		key = "Escape"
	}

	// Apply agent-specific interrupt markers before/after sending the key so Stop hooks
	// distinguish deliberate interrupts from API errors (matching agents/{agy,cursor,codex} contracts).
	proto := strings.ToLower(ag.Spec().Protocol)
	if proto == "cursor" || proto == "agy" {
		_ = m.writeWorkerFile(name, "interrupted", []byte(m.nowISO()), 0o644)
	}

	markCodexInterrupted := func() {
		if proto == "codex" {
			m.removeWorkerFile(name, "busy")
			_ = m.writeWorkerFile(name, "ended-unreported", []byte(m.nowISO()), 0o644)
		}
	}

	if m.PTYHost != nil {
		if sess := m.PTYHost.GetSession(name); sess != nil && sess.IsAlive() {
			if err := sess.SendKey(key); err != nil {
				return nil, err
			}
			markCodexInterrupted()
			return &InterruptResult{Name: name, Key: key, Message: fmt.Sprintf("sent %s to %s", key, name)}, nil
		}
	}

	if w.String("window") == "" {
		return nil, wrapErr(ErrPrecondition, "%s has no window (status %s)", name, w.String("status"))
	}
	if w.String("host") != "" {
		opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := m.remoteSendKeys(opCtx, w, []string{key}, cfg); err != nil {
			return nil, err
		}
		markCodexInterrupted()
		return &InterruptResult{Name: name, Key: key, Message: fmt.Sprintf("sent %s to %s", key, name)}, nil
	}

	sock, target := m.Tmux.WorkerTarget(w, cfg.TmuxSocket)
	if !m.workerAlive(w, cfg) {
		return nil, wrapErr(ErrPrecondition, "%s has no live window (status %s)", name, w.String("status"))
	}
	if err := m.Tmux.SendKeys(sock, target, key); err != nil {
		return nil, err
	}
	markCodexInterrupted()
	return &InterruptResult{
		Name:    name,
		Key:     key,
		Message: fmt.Sprintf("sent %s to %s", key, name),
	}, nil
}

// ---------- Peek ----------

// PeekResult describes the outcome of Manager.Peek.
type PeekResult struct {
	Name    string   `json:"name"`
	Host    string   `json:"host,omitempty"`
	State   string   `json:"state"`
	Lines   []string `json:"lines"`
	Message string   `json:"message"`
}

// Peek captures the last N lines of a worker's window along with its live execution state.
func (m *Manager) Peek(ctx context.Context, rawName string, n int, raw bool) (*PeekResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if n <= 0 {
		n = 15
	}
	cfg := m.cfg()
	name := m.ResolveName(rawName)
	w, err := m.Registry.Lookup(name, false)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, wrapErr(ErrNotFound, "no worker %s", name)
	}

	var screen string
	if m.PTYHost != nil {
		if sess := m.PTYHost.GetSession(name); sess != nil && sess.IsAlive() {
			screen = sess.CaptureScreen(n * 4)
		}
	}
	if screen == "" {
		if !m.workerAlive(w, cfg) {
			return nil, wrapErr(ErrPrecondition, "%s has no window (status %s)", name, w.String("status"))
		}
		if w.String("host") != "" {
			opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			screen, err = m.remoteCapturePane(opCtx, w, 0, cfg)
			cancel()
			if err != nil {
				return nil, err
			}
		} else {
			sock, target := m.Tmux.WorkerTarget(w, cfg.TmuxSocket)
			screen, err = m.Tmux.CapturePane(sock, target, 0, false)
			if err != nil {
				return nil, err
			}
		}
	}

	ag, _ := m.agentForWorker(w)
	state := "idle"
	if ag != nil && ag.Spec().External {
		if m.workerBusy(name, w, cfg) {
			state = "busy"
		} else if w.String("status") == "WAITING" {
			state = "waiting"
		}
	} else {
		if holder := m.liveHolder(w.String("session")); holder != nil {
			st, tasks := m.sessionStatus(holder)
			if len(tasks) > 0 {
				state = cfg.Tr(fmt.Sprintf("后台任务×%d", len(tasks)), fmt.Sprintf("bg tasks ×%d", len(tasks)))
			} else {
				state = st
			}
		} else if m.workerAlive(w, cfg) {
			state = "no live claude"
		} else {
			state = "no live agent"
		}
	}

	var filtered []string
	for _, l := range util.SplitLines(util.StripANSI(screen)) {
		trimmedRight := strings.TrimRight(l, " \t")
		if strings.TrimSpace(trimmedRight) == "" {
			continue
		}
		if !raw {
			if peekNoiseRE.MatchString(strings.TrimSpace(trimmedRight)) {
				continue
			}
			line := compactPeekLine(trimmedRight)
			if len(filtered) > 0 && filtered[len(filtered)-1] == line {
				continue
			}
			filtered = append(filtered, line)
			continue
		}
		filtered = append(filtered, trimmedRight)
	}
	if len(filtered) > n {
		filtered = filtered[len(filtered)-n:]
	}

	hostTag := ""
	if h := w.String("host"); h != "" {
		hostTag = fmt.Sprintf(" [%s]", h)
	}
	header := fmt.Sprintf("%s%s: %s", name, hostTag, state)
	msg := header
	if len(filtered) > 0 {
		msg += "\n" + strings.Join(filtered, "\n")
	}
	return &PeekResult{
		Name:    name,
		Host:    w.String("host"),
		State:   state,
		Lines:   filtered,
		Message: msg,
	}, nil
}

// ---------- Log ----------

// Log returns the formatted last N entries from reports/<name>.log.
func (m *Manager) Log(rawName string, n int) string {
	if n <= 0 {
		n = 3
	}
	name := m.ResolveName(rawName)
	entries := m.ReadLog(name)
	if len(entries) == 0 {
		return ""
	}
	if len(entries) > n {
		entries = entries[len(entries)-n:]
	}
	var sb strings.Builder
	for _, e := range entries {
		fmt.Fprintf(&sb, "=== %s\n%s\n\n", e.Header, e.Body)
	}
	return sb.String()
}

// ---------- Model ----------

// ModelOptions configures Manager.Model.
type ModelOptions struct {
	Name   string
	Model  string
	Force  bool
	Effort string
	NoWait bool
}

// ModelResult describes the outcome of Manager.Model.
type ModelResult struct {
	Name    string `json:"name"`
	Model   string `json:"model"`
	Effort  string `json:"effort,omitempty"`
	Message string `json:"message"`
}

// Model switches a worker's model by shelving (if active) and quietly waking on the new model.
func (m *Manager) Model(ctx context.Context, opts ModelOptions) (*ModelResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name := m.ResolveName(opts.Name)
	w, err := m.Registry.Lookup(name, false)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, wrapErr(ErrNotFound, "no worker %s", name)
	}
	if strings.TrimSpace(opts.Model) == "" {
		return nil, wrapErr(ErrInvalidInput, "model is required")
	}

	if w.String("status") != "SHELVED" {
		if _, err := m.Shelve(ctx, ShelveOptions{
			Name:  name,
			Note:  "switching to " + opts.Model,
			Force: opts.Force,
			By:    "model",
		}); err != nil {
			return nil, wrapErr(ErrPrecondition, "model: %v", err)
		}
	}
	_ = m.Registry.Update(func(reg *registry.Registry) error {
		if rw := reg.Workers[name]; rw != nil {
			rw["shelved_by"] = "model"
		}
		return nil
	})
	if _, err := m.Wake(ctx, WakeOptions{
		Name:   name,
		Model:  opts.Model,
		Quiet:  true,
		Effort: opts.Effort,
		NoWait: opts.NoWait,
	}); err != nil {
		return nil, wrapErr(ErrPrecondition, "model: %s is shelved now, but waking it on %s failed: %v. `curia wake %s --model <model>` tries again.",
			name, opts.Model, err, name)
	}

	effPart := ""
	if opts.Effort != "" {
		effPart = fmt.Sprintf(" at %s effort", opts.Effort)
	}
	msg := fmt.Sprintf("%s now runs %s%s (conversation kept; it waits for your next message)", name, opts.Model, effPart)
	return &ModelResult{
		Name:    name,
		Model:   opts.Model,
		Effort:  opts.Effort,
		Message: msg,
	}, nil
}

// ---------- Discuss ----------

// DiscussResult describes the outcome of Manager.Discuss.
type DiscussResult struct {
	Name    string `json:"name"`
	Mode    string `json:"mode"` // "discuss" | "task"
	Message string `json:"message"`
}

// Discuss queries or toggles a worker between "discuss" and "task" mode.
func (m *Manager) Discuss(ctx context.Context, rawName, state string) (*DiscussResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := m.cfg()
	name := m.ResolveName(rawName)
	w, err := m.Registry.Lookup(name, false)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, wrapErr(ErrNotFound, "no worker %s", name)
	}

	state = strings.ToLower(strings.TrimSpace(state))
	if state != "" && state != "on" && state != "off" {
		return nil, wrapErr(ErrInvalidInput, "discuss state must be 'on' or 'off', got %q", state)
	}

	if state != "" {
		mode := "task"
		if state == "on" {
			mode = "discuss"
		}
		if err := m.Registry.Update(func(reg *registry.Registry) error {
			if rw := reg.Workers[name]; rw != nil {
				rw["mode"] = mode
			}
			return nil
		}); err != nil {
			return nil, err
		}
		_ = m.writeWorkerFile(name, "mode", []byte(mode), 0o644)
		_ = m.AppendLog(name, "mode", mode)
		if mode == "discuss" && w.String("host") == "" && m.workerAlive(w, cfg) {
			sock, pane := m.Tmux.WorkerTarget(w, cfg.TmuxSocket)
			_ = m.Tmux.SelectWindow(sock, w.String("window"))
			if pane != "" {
				_ = m.Tmux.SelectPane(sock, pane)
			}
		}
		w, _ = m.Registry.Lookup(name, false)
	}

	mode := w.String("mode")
	if mode == "" {
		mode = "task"
	}
	lines := []string{
		cfg.Tr(
			fmt.Sprintf("%s：%s", name, map[string]string{"discuss": "讨论模式", "task": "任务模式"}[mode]),
			fmt.Sprintf("%s: %s mode", name, map[string]string{"discuss": "discussion", "task": "task"}[mode]),
		),
	}
	if state != "" && m.ResolveName(os.Getenv("CURIA_WORKER")) != name {
		ag, _ := m.agentForWorker(w)
		how := fmt.Sprintf("SendMessage(to: %q)", name)
		if ag != nil && ag.Spec().External {
			how = fmt.Sprintf("`curia send %s`", name)
		}
		if mode == "discuss" {
			lines = append(lines, cfg.Tr(
				fmt.Sprintf("它自己还不知道：用 %s 告诉它「你已切到讨论模式：按规则里的「讨论模式」跟用户在窗口里直接对话，每轮不用汇报，结束时发 DONE」。", how),
				fmt.Sprintf("It doesn't know yet: tell it with %s: \"You are in discussion mode now: talk to the user in your window as under 'Discussion mode' in your rules; no report each turn; send DONE at the end.\"", how),
			))
		} else {
			lines = append(lines, cfg.Tr(
				fmt.Sprintf("它自己还不知道：用 %s 告诉它「讨论模式已结束，回到任务模式：每轮结束前照常汇报」。", how),
				fmt.Sprintf("It doesn't know yet: tell it with %s: \"Discussion mode is over, back to task mode: report before each turn ends.\"", how),
			))
		}
	}

	return &DiscussResult{
		Name:    name,
		Mode:    mode,
		Message: strings.Join(lines, "\n"),
	}, nil
}

// ---------- View ----------

// View focuses a worker's tmux window.
func (m *Manager) View(ctx context.Context, rawName string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := m.cfg()
	name := m.ResolveName(rawName)
	w, err := m.Registry.Lookup(name, false)
	if err != nil {
		return "", err
	}
	if w == nil {
		return "", wrapErr(ErrNotFound, "no worker %s", name)
	}
	if w.String("host") != "" {
		if !m.workerAlive(w, cfg) {
			return "", wrapErr(ErrPrecondition, "%s is not running on %s (status %s)", name, w.String("host"), w.String("status"))
		}
		if lw := m.OpenRemoteViewTab(name, w, cfg, true); lw != "" {
			return fmt.Sprintf("opened mirror tab %s for %s on [%s]", lw, name, w.String("host")), nil
		}
		return fmt.Sprintf("%s is running on [%s] window %s (ssh %s tmux attach -t %s)", name, w.String("host"), w.String("window"), w.String("host"), firstNonEmpty(w.String("remote_session"), defaultRemoteTmuxSession)), nil
	}
	if !m.workerAlive(w, cfg) {
		return "", wrapErr(ErrPrecondition, "%s has no open window (status %s)", name, w.String("status"))
	}
	sock := w.String("tmux_socket")
	if sock == "" {
		sock = cfg.TmuxSocket
	}
	_ = m.Tmux.SelectWindow(sock, w.String("window"))
	return fmt.Sprintf("switched to %s (%s)", name, w.String("window")), nil
}
