package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/util"
)

var (
	tmuxSpecRE     = regexp.MustCompile(`^[^:]*:(@\d+)\.(%\d+)$`)
	hexPrefixRE    = regexp.MustCompile(`^[0-9a-f-]+$`)
	stripHexTailRE = regexp.MustCompile(`-[0-9a-f]{2}$`)
	nonSlugRE      = regexp.MustCompile(`[^a-z0-9-]+`)
)

// ClaudeSession models an entry from `<CLAUDE_CONFIG_DIR>/sessions/<pid>.json`.
type ClaudeSession struct {
	PID                 int            `json:"pid"`
	ProcStart           any            `json:"procStart,omitempty"`
	SessionID           string         `json:"sessionId"`
	Name                string         `json:"name"`
	Kind                string         `json:"kind"` // "interactive" | "bg" | "exited"
	JobID               string         `json:"jobId,omitempty"`
	ParkedJobID         string         `json:"parkedJobId,omitempty"`
	CWD                 string         `json:"cwd"`
	Status              string         `json:"status"` // "idle" | "busy" | "waiting" | "shell"
	Tmux                string         `json:"tmux,omitempty"`
	StartedAt           int64          `json:"startedAt,omitempty"`
	MessagingSocketPath string         `json:"messagingSocketPath,omitempty"`
	BG                  *ClaudeSession `json:"-"`
}

func (s *ClaudeSession) effective() *ClaudeSession {
	if s != nil && s.BG != nil {
		return s.BG
	}
	return s
}

func (m *Manager) claudeDir() string {
	if m.Runtime != nil && m.Runtime.Getenv != nil {
		if d := strings.TrimSpace(m.Runtime.Getenv("CLAUDE_CONFIG_DIR")); d != "" {
			return d
		}
	}
	if d := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); d != "" {
		return d
	}
	if m.Runtime != nil && m.Runtime.HomeDir != nil {
		if h, err := m.Runtime.HomeDir(); err == nil && h != "" {
			return filepath.Join(h, ".claude")
		}
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return filepath.Join(h, ".claude")
	}
	return ".claude"
}

func (m *Manager) claudeTranscriptPath(sid string) string {
	sid = strings.TrimSpace(sid)
	if sid == "" || strings.ContainsAny(sid, `/\`) || strings.Contains(sid, "..") {
		return ""
	}
	matches, err := filepath.Glob(filepath.Join(m.claudeDir(), "projects", "*", sid+".jsonl"))
	if err != nil || len(matches) == 0 {
		return ""
	}
	return matches[0]
}

func procAliveWithStart(pid int, procStart any) bool {
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	if !util.PIDAlive(pid) {
		return false
	}
	if procStart == nil {
		return true
	}
	want := strings.TrimSpace(fmt.Sprint(procStart))
	if want == "" {
		return true
	}
	statBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	s := string(statBytes)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+2 >= len(s) {
		return true
	}
	fields := strings.Fields(s[idx+2:])
	if len(fields) > 19 {
		return fields[19] == want
	}
	return true
}

func (m *Manager) claudeSessions() []*ClaudeSession {
	dir := filepath.Join(m.claudeDir(), "sessions")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []*ClaudeSession
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, de.Name()))
		if err != nil {
			continue
		}
		var s ClaudeSession
		if json.Unmarshal(raw, &s) != nil || s.PID <= 0 {
			continue
		}
		if !procAliveWithStart(s.PID, s.ProcStart) {
			continue
		}
		out = append(out, &s)
	}
	return out
}

func (m *Manager) liveHolder(sid string) *ClaudeSession {
	if sid == "" {
		return nil
	}
	for _, s := range m.claudeSessions() {
		if s.SessionID == sid {
			return s
		}
	}
	return nil
}

func (m *Manager) sessionStatus(conv *ClaudeSession) (string, []string) {
	if conv == nil {
		return "unknown", nil
	}
	st := conv.Status
	if st == "" {
		st = "?"
	}
	if st != "idle" && st != "shell" {
		return st, nil
	}
	cfg := m.cfg()
	var tasks []string
	if conv.Kind == "bg" && conv.JobID != "" {
		raw, err := os.ReadFile(filepath.Join(m.claudeDir(), "jobs", conv.JobID, "state.json"))
		if err == nil {
			var state struct {
				InFlight struct {
					Tasks  int `json:"tasks"`
					Queued int `json:"queued"`
				} `json:"inFlight"`
				Fan []struct {
					Kind  string `json:"kind"`
					Label string `json:"label"`
				} `json:"fan"`
			}
			if json.Unmarshal(raw, &state) == nil {
				n := state.InFlight.Tasks + state.InFlight.Queued
				for i := 0; i < len(state.Fan) && i < n; i++ {
					tasks = append(tasks, fmt.Sprintf("%s「%s」", state.Fan[i].Kind, state.Fan[i].Label))
				}
				for len(tasks) < n {
					tasks = append(tasks, cfg.Tr("后台任务", "bg task"))
				}
			}
		}
	}
	if st == "shell" && len(tasks) == 0 {
		tasks = append(tasks, cfg.Tr("后台命令", "bg command"))
	}
	if len(tasks) > 0 {
		return "background", tasks
	}
	return "idle", nil
}

func (m *Manager) refuseIfWorking(name string, conv *ClaudeSession) error {
	status, tasks := m.sessionStatus(conv)
	switch status {
	case "busy":
		return wrapErr(ErrPrecondition, "%s is busy; shelving would cut it off mid-task. Wait for it, or pass --force", name)
	case "waiting":
		return wrapErr(ErrPrecondition, "%s is mid-turn, waiting on a permission prompt or a question in its window; shelving would drop that turn. Have it answered first, or pass --force", name)
	}
	if len(tasks) > 0 {
		return wrapErr(ErrPrecondition, "%s is at its prompt, but its background tasks are still running (%s); shelving would kill them. Wait for them, or pass --force", name, strings.Join(tasks, ", "))
	}
	return nil
}

func (m *Manager) externalSessions() []*ClaudeSession {
	cfg := m.cfg()
	reg, _ := m.Registry.Read()
	ids := map[string]bool{}
	windows := map[string]bool{}
	if reg != nil {
		for _, w := range reg.Workers {
			if sid := w.String("session"); sid != "" {
				ids[sid] = true
			}
			if win := w.String("window"); win != "" {
				windows[win] = true
			}
		}
	}
	if b, err := m.readHomeFile("secretary.session"); err == nil {
		if sid := strings.TrimSpace(string(b)); sid != "" {
			ids[sid] = true
		}
	}
	panes := m.Tmux.ListSessionPanes(cfg.TmuxSocket, cfg.TmuxSession)

	live := m.claudeSessions()
	jobs := map[string]*ClaudeSession{}
	for _, s := range live {
		if s.Kind == "bg" && s.JobID != "" {
			jobs[s.JobID] = s
		}
	}
	for _, s := range live {
		if s.Kind == "interactive" && s.ParkedJobID != "" {
			if bg, ok := jobs[s.ParkedJobID]; ok {
				s.BG = bg
				delete(jobs, s.ParkedJobID)
			}
		}
	}

	var out []*ClaudeSession
	for _, s := range live {
		if s.Kind == "bg" {
			if _, remaining := jobs[s.JobID]; !remaining {
				continue
			}
		}
		if s.Kind != "interactive" && s.Kind != "bg" {
			continue
		}
		conv := s.effective()
		if ids[conv.SessionID] || ids[s.SessionID] {
			continue
		}
		if match := tmuxSpecRE.FindStringSubmatch(s.Tmux); len(match) == 3 {
			if windows[match[1]] || panes[match[2]] {
				continue
			}
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt < out[j].StartedAt })
	return out
}

func (m *Manager) findExternalSession(key string) *ClaudeSession {
	for _, s := range m.externalSessions() {
		conv := s.effective()
		if key == s.Name || key == conv.Name || (conv.JobID != "" && key == conv.JobID) ||
			(len(key) >= 8 && strings.HasPrefix(conv.SessionID, key)) {
			return s
		}
	}
	return nil
}

func (m *Manager) findExitedSession(key string) (*ClaudeSession, error) {
	if len(key) < 8 || !hexPrefixRE.MatchString(key) {
		return nil, nil
	}
	matches, err := filepath.Glob(filepath.Join(m.claudeDir(), "projects", "*", key+"*.jsonl"))
	if err != nil || len(matches) == 0 {
		return nil, nil
	}
	hits := map[string]string{}
	for _, p := range matches {
		sid := strings.TrimSuffix(filepath.Base(p), ".jsonl")
		hits[sid] = p
	}
	if len(hits) > 1 {
		keys := make([]string, 0, len(hits))
		for k := range hits {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return nil, wrapErr(ErrConflict, "%q matches several sessions: %s", key, strings.Join(keys, ", "))
	}
	var sid, path string
	for k, v := range hits {
		sid, path = k, v
	}
	if held := m.liveHolder(sid); held != nil {
		return nil, wrapErr(ErrConflict, "session %s is held by live pid %d (%s), which curia manages or can't take over", sid, held.PID, held.Name)
	}
	if reg, err := m.Registry.Read(); err == nil && reg != nil {
		for _, w := range reg.Workers {
			if w.String("session") == sid {
				return nil, wrapErr(ErrConflict, "session %s already belongs to a curia worker", sid)
			}
		}
	}
	cwd := transcriptStartedIn(path)
	if cwd == "" {
		return nil, wrapErr(ErrNotFound, "session %s: its directory %q is gone; nothing to resume in", sid, cwd)
	}
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return nil, wrapErr(ErrNotFound, "session %s: its directory %q is gone; nothing to resume in", sid, cwd)
	}
	return &ClaudeSession{
		SessionID: sid,
		CWD:       cwd,
		Kind:      "exited",
		Status:    "idle",
	}, nil
}

func transcriptStartedIn(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	cwd := ""
	for _, line := range util.SplitLines(string(b)) {
		if !strings.Contains(line, `"cwd"`) {
			continue
		}
		var rec struct {
			CWD string `json:"cwd"`
		}
		if json.Unmarshal([]byte(line), &rec) == nil && rec.CWD != "" {
			cwd = rec.CWD
		}
	}
	return cwd
}

func (m *Manager) lastTurnSummary(sid string) string {
	path := m.claudeTranscriptPath(sid)
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var userText, replyText string
	for _, line := range util.SplitLines(string(b)) {
		var rec struct {
			Type    string `json:"type"`
			IsMeta  bool   `json:"isMeta"`
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		var text string
		switch c := rec.Message.Content.(type) {
		case string:
			text = c
		case []any:
			var parts []string
			for _, blk := range c {
				if bm, ok := blk.(map[string]any); ok && bm["type"] == "text" {
					if t, ok := bm["text"].(string); ok {
						parts = append(parts, t)
					}
				}
			}
			text = strings.Join(parts, " ")
		}
		text = strings.Join(strings.Fields(text), " ")
		if text == "" {
			continue
		}
		if rec.Type == "user" && !rec.IsMeta {
			userText = text
		} else if rec.Type == "assistant" {
			replyText = text
		}
	}
	if userText == "" && replyText == "" {
		return ""
	}
	cfg := m.cfg()
	return cfg.Tr("最后：", "last: ") + fmt.Sprintf("%s → %s", util.TruncateRunes(userText, 80), util.TruncateRunes(replyText, 120))
}

func (m *Manager) workerNameForSession(s, conv *ClaudeSession, asName string) (string, error) {
	cfg := m.cfg()
	raw := strings.TrimSpace(asName)
	if raw == "" {
		base := firstNonEmpty(s.Name, conv.JobID, filepath.Base(conv.CWD))
		raw = stripHexTailRE.ReplaceAllString(strings.ToLower(base), "")
	}
	name := strings.Trim(nonSlugRE.ReplaceAllString(strings.ToLower(raw), "-"), "-")
	if len(name) > 32 {
		name = strings.Trim(name[:32], "-")
	}
	if name == cfg.SecretaryName {
		return "", wrapErr(ErrInvalidInput, "worker name %q is reserved for the secretary; pass --as NAME", name)
	}
	reg, _ := m.Registry.Read()
	aliases := m.RenamedAliases()
	if !ValidWorkerName(name) || (reg != nil && reg.Workers[name] != nil) || aliases[name] != "" {
		return "", wrapErr(ErrConflict, "can't use %q as the worker name; pass --as NAME", name)
	}
	return name, nil
}

func (m *Manager) stopForeground(s *ClaudeSession) {
	if s == nil || s.PID <= 1 || s.PID == os.Getpid() {
		return
	}
	_ = syscall.Kill(s.PID, syscall.SIGTERM)
	deadline := m.Now().Add(10 * time.Second)
	for m.Now().Before(deadline) {
		if !procAliveWithStart(s.PID, s.ProcStart) {
			return
		}
		m.Sleep(250 * time.Millisecond)
	}
}

func (m *Manager) stopBGJob(conv *ClaudeSession) error {
	if conv == nil || conv.JobID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "claude", "stop", conv.JobID).CombinedOutput()
	deadline := m.Now().Add(15 * time.Second)
	for m.Now().Before(deadline) {
		if !procAliveWithStart(conv.PID, conv.ProcStart) {
			return nil
		}
		m.Sleep(250 * time.Millisecond)
	}
	return wrapErr(ErrPrecondition, "`claude stop %s` did not stop host pid %d (%v: %s). Nothing else was touched.",
		conv.JobID, conv.PID, err, strings.TrimSpace(string(out)))
}

// ---------- Sessions Command ----------

// Sessions lists unmanaged Claude Code sessions outside Curia.
func (m *Manager) Sessions() ([]*ClaudeSession, string) {
	cfg := m.cfg()
	sessions := m.externalSessions()
	if len(sessions) == 0 {
		return nil, cfg.Tr("没有 curia 之外的 Claude 会话。", "No Claude sessions outside curia.")
	}
	hdr := []string{"session", "kind", "state", "tmux", "dir"}
	if cfg.IsZh() {
		hdr = []string{"会话", "类型", "状态", "tmux", "目录"}
	}
	rows := [][]string{hdr}
	for _, s := range sessions {
		conv := s.effective()
		kind := cfg.Tr("前台", "interactive")
		if s.BG != nil {
			kind = cfg.Tr("前台挂在后台 "+s.BG.JobID, "attached to bg "+s.BG.JobID)
		} else if s.Kind == "bg" {
			kind = cfg.Tr("后台 "+s.JobID, "bg "+s.JobID)
		}
		st, tasks := m.sessionStatus(conv)
		stLabel := st
		if len(tasks) > 0 {
			stLabel = cfg.Tr(fmt.Sprintf("后台任务×%d", len(tasks)), fmt.Sprintf("bg tasks ×%d", len(tasks)))
		}
		tmuxLoc := s.Tmux
		if tmuxLoc == "" {
			tmuxLoc = cfg.Tr("（不在 tmux）", "(not in tmux)")
		}
		rows = append(rows, []string{
			firstNonEmpty(s.Name, conv.JobID, util.TruncateRunes(conv.SessionID, 8), "?"),
			kind,
			stLabel,
			tmuxLoc,
			filepath.Base(conv.CWD),
		})
	}
	return sessions, strings.TrimRight(formatTable(rows), "\n")
}

// ---------- Adopt Command ----------

// AdoptOptions configures Manager.Adopt.
type AdoptOptions struct {
	Session     string
	AsName      string
	Model       string
	Wait        bool
	NoWait      bool // skip post-respawn resume confirmation (tests)
	ConfirmWait *time.Duration
}

// AdoptResult describes the outcome of Manager.Adopt.
type AdoptResult struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	Model     string `json:"model"`
	SessionID string `json:"session_id"`
	Window    string `json:"window"`
	Message   string `json:"message"`
}

// Adopt takes over an unmanaged live or exited Claude Code session as a managed Curia worker.
func (m *Manager) Adopt(ctx context.Context, opts AdoptOptions) (*AdoptResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := m.cfg()
	key := strings.TrimSpace(opts.Session)
	if key == "" {
		return nil, wrapErr(ErrInvalidInput, "session is required")
	}

	s := m.findExternalSession(key)
	if s == nil {
		var err error
		s, err = m.findExitedSession(key)
		if err != nil {
			return nil, err
		}
	}
	if s == nil {
		return nil, wrapErr(ErrNotFound, "no unmanaged live session or exited session id %q; see `curia sessions`", key)
	}
	conv := s.effective()
	if s.Tmux == "" && conv.Kind != "bg" && conv.Kind != "exited" {
		return nil, wrapErr(ErrPrecondition, "%s is not running in tmux; it can't be taken over in place", key)
	}

	if opts.Wait && conv.Kind != "exited" {
		var idleSince time.Time
		deadline := m.Now().Add(12 * time.Hour)
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			s = m.findExternalSession(key)
			if s == nil {
				return nil, wrapErr(ErrNotFound, "%s exited before it could be adopted", key)
			}
			conv = s.effective()
			if st, _ := m.sessionStatus(conv); st == "idle" {
				if idleSince.IsZero() {
					idleSince = m.Now()
				}
				if m.Now().Sub(idleSince) >= 30*time.Second {
					break
				}
			} else {
				idleSince = time.Time{}
			}
			if m.Now().After(deadline) {
				return nil, wrapErr(ErrPrecondition, "gave up: %s was not idle for 12h", key)
			}
			m.Sleep(5 * time.Second)
		}
	} else if conv.Kind != "exited" {
		st, tasks := m.sessionStatus(conv)
		if len(tasks) > 0 {
			return nil, wrapErr(ErrPrecondition, "%s is at its prompt, but its background tasks are still running (%s); adopting restarts it and kills them. Wait for them: run `curia adopt %s --wait` in the background", key, strings.Join(tasks, ", "), key)
		}
		if st != "idle" {
			return nil, wrapErr(ErrPrecondition, "%s is %s. Only idle sessions are adopted: ask the user to stop it, or run `curia adopt %s --wait` in the background", key, st, key)
		}
	}

	sid := conv.SessionID
	cwd := conv.CWD
	if m.claudeTranscriptPath(sid) == "" {
		return nil, wrapErr(ErrPrecondition, "%s: no transcript for session %s under %s/projects; nothing to resume. Nothing was touched.", key, sid, m.claudeDir())
	}

	label := firstNonEmpty(s.Name, conv.JobID, util.TruncateRunes(sid, 8))
	name, err := m.workerNameForSession(s, conv, opts.AsName)
	if err != nil {
		return nil, err
	}
	claudeAg := agents.NewClaudeAgent()
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = claudeAg.DefaultModel(cfg)
	}

	initial := cfg.Tr(adoptPromptZH, adoptPromptEN)
	wDir, err := m.prepareWorker(name, cfg, initial, cwd, true, claudeAg, "", "task", false, "", false)
	if err != nil {
		return nil, err
	}
	m.removeWorkerFile(name, "exit")

	rt := m.runtimeCtxFor(cfg)
	cmdSpec, err := claudeAg.BuildCommand(rt, agents.LaunchRequest{
		WorkerName:    name,
		WorkerDir:     wDir,
		WorkDir:       cwd,
		CuriaHome:     m.Home,
		CuriaBin:      m.CuriaBin,
		Model:         model,
		ResumeID:      sid,
		IncludePrompt: true,
		Config:        cfg,
	})
	if err != nil {
		return nil, err
	}
	launchCmd := fmt.Sprintf("%s; echo $? > %s", cmdSpec.ShellCommand, agents.ShellQuote(filepath.Join(wDir, "exit")))

	if conv.Kind == "bg" {
		if err := m.stopBGJob(conv); err != nil {
			return nil, err
		}
	}

	tmuxSock := m.Tmux.Socket
	if tmuxSock == "" {
		tmuxSock = cfg.TmuxSocket
	}
	tmuxSess := m.Tmux.Session
	if tmuxSess == "" {
		tmuxSess = cfg.TmuxSession
	}

	var windowID, paneID string
	if match := tmuxSpecRE.FindStringSubmatch(s.Tmux); len(match) == 3 {
		windowID, paneID = match[1], match[2]
		m.Tmux.SetPaneOption(tmuxSock, paneID, "remain-on-exit", "on")
		m.stopForeground(s)
	} else {
		windowID, paneID, err = m.Tmux.NewWindow(tmuxSock, tmuxSess, name, cwd, "sleep 3600")
		if err != nil {
			return nil, err
		}
		m.Tmux.SetPaneOption(tmuxSock, paneID, "remain-on-exit", "on")
	}

	if err := m.Registry.Update(func(reg *registry.Registry) error {
		entry := registry.Worker{
			"name":           name,
			"window":         windowID,
			"pane_id":        paneID,
			"dir":            cwd,
			"model":          model,
			"agent":          "claude",
			"task":           cfg.Tr(fmt.Sprintf("接管的会话 %s（原任务见其汇报）", label), fmt.Sprintf("adopted session %s (its task: see its report)", label)),
			"mode":           "task",
			"status":         "STARTING",
			"started_at":     m.nowISO(),
			"last_report_at": nil,
			"last_summary":   "",
			"pending_ask":    nil,
			"session":        nil,
			"archived":       nil,
			"adopted_from":   label,
		}
		if tmuxSock != "" {
			entry["tmux_socket"] = tmuxSock
		}
		if tmuxSess != "" {
			entry["tmux_session"] = tmuxSess
		}
		reg.Workers[name] = entry
		return nil
	}); err != nil {
		return nil, err
	}

	if err := m.Tmux.RespawnPane(tmuxSock, paneID, cwd, launchCmd); err != nil {
		return nil, err
	}
	_ = m.Tmux.RenameWindow(tmuxSock, windowID, name)
	if m.Tmux.HasSession(tmuxSock, tmuxSess) {
		m.Tmux.MoveWindow(tmuxSock, windowID, tmuxSess)
	}

	verdict := "ok"
	screen := ""
	if !opts.NoWait {
		waitDur := 60 * time.Second
		if opts.ConfirmWait != nil {
			waitDur = *opts.ConfirmWait
		}
		verdict, screen, _ = m.confirmWake(ctx, name, paneID, claudeAg, sid, false, tmuxSock, waitDur)
	}

	tail := screenTail(screen, 1200)
	if verdict == "ok" {
		m.Tmux.UnsetPaneOption(tmuxSock, paneID, "remain-on-exit")
		_ = m.Registry.Update(func(reg *registry.Registry) error {
			reg.Focus = name
			if rw := reg.Workers[name]; rw != nil && rw.String("session") == "" {
				rw["session"] = sid
			}
			return nil
		})
		m.arrangeLocalWorkerSidebar(cfg)
		_ = m.AppendLog(name, "task", fmt.Sprintf("adopted %s (session %s, %s)", label, sid, cwd))
		return &AdoptResult{
			Name:      name,
			Label:     label,
			Model:     model,
			SessionID: sid,
			Window:    windowID,
			Message:   fmt.Sprintf("adopted %s as %s (%s) in window %s, session %s; it will report what it was doing", label, name, model, windowID, sid),
		}, nil
	}
	if verdict == "dialog" {
		m.arrangeLocalWorkerSidebar(cfg)
		_ = m.AppendLog(name, "task", fmt.Sprintf("adopted %s (session %s, %s)", label, sid, cwd))
		return &AdoptResult{
			Name:      name,
			Label:     label,
			Model:     model,
			SessionID: sid,
			Window:    windowID,
			Message:   fmt.Sprintf("%s is resuming in %s, but it is STUCK ON A DIALOG — tell the user to switch to window '%s' and answer it:\n%s", name, windowID, name, tail),
		}, nil
	}
	_ = m.Registry.Update(func(reg *registry.Registry) error {
		delete(reg.Workers, name)
		return nil
	})
	return nil, wrapErr(ErrPrecondition, "adopt FAILED (%s): %s did not resume session %s. Window %s is left as it is. The conversation is intact: run `claude --resume %s` in %s.\n%s",
		verdict, name, sid, windowID, sid, cwd, tail)
}
