package worker

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/util"
	"golang.org/x/crypto/ssh"
)

// ShelveOptions configures Manager.Shelve.
type ShelveOptions struct {
	Name    string
	Note    string
	AsName  string
	Force   bool
	Handoff bool
	By      string // "user" (default), "exit", "model"
	Place   string
}

// ShelveResult describes the outcome of Manager.Shelve.
type ShelveResult struct {
	Name             string `json:"name"`
	SessionID        string `json:"session_id"`
	Handoff          string `json:"handoff,omitempty"`
	Message          string `json:"message"`
	Warning          string `json:"warning,omitempty"`
	WindowKillFailed bool   `json:"window_kill_failed,omitempty"`
	WindowKillError  string `json:"window_kill_error,omitempty"`
	OrphanWindow     string `json:"orphan_window,omitempty"`
	OrphanHost       string `json:"orphan_host,omitempty"`
	ManualCleanupCmd string `json:"manual_cleanup_cmd,omitempty"`
}

// Shelve suspends a running worker (or unmanaged Claude session) while preserving its
// conversation ID, directory, and optional handoff brief for later `wake`.
func (m *Manager) Shelve(ctx context.Context, opts ShelveOptions) (*ShelveResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rawName := strings.TrimSpace(opts.Name)
	resolvedName := m.ResolveName(rawName)
	if reg, err := m.Registry.Read(); err == nil && reg != nil {
		if _, ok := reg.Workers[resolvedName]; ok && ValidWorkerName(resolvedName) {
			var res *ShelveResult
			err := m.withSpawnLock(resolvedName, func() error {
				var serr error
				res, serr = m.shelveInner(ctx, opts)
				return serr
			})
			return res, err
		}
	}
	return m.shelveInner(ctx, opts)
}

func (m *Manager) shelveInner(ctx context.Context, opts ShelveOptions) (*ShelveResult, error) {
	cfg := m.cfg()
	by := opts.By
	if by == "" {
		by = "user"
	}

	reg, err := m.Registry.Read()
	if err != nil {
		return nil, err
	}

	rawName := strings.TrimSpace(opts.Name)
	resolvedName := m.ResolveName(rawName)
	wasRegistered := false
	var (
		name         string
		label        string
		sid          string
		cwd          string
		entry        registry.Worker
		killWarning  string
		killFailed   bool
		killErrMsg   string
		orphanWin    string
		orphanHost   string
		manualCmd    string
		wasRemote    bool
		remoteKilled bool
		origWindow   string
	)

	if w, ok := reg.Workers[resolvedName]; ok && w != nil {
		wasRegistered = true
		name = resolvedName
		label = name
		if w.String("status") == "SHELVED" {
			return nil, wrapErr(ErrConflict, "%s is already shelved", name)
		}
		ag, err := m.agentForWorker(w)
		if err != nil {
			return nil, err
		}
		sid = w.String("session")
		cwd = w.String("dir")
		isRemote := w.String("host") != ""
		wasRemote = isRemote
		origWindow = strings.TrimSpace(w.String("window"))
		rt := m.runtimeCtxFor(cfg)
		hasConv := sid != "" && (isRemote || ag.ConversationExists(rt, sid))
		if !hasConv {
			return nil, wrapErr(ErrPrecondition, "%s: no conversation recorded for it, so it could not be woken later. Not shelved.", name)
		}

		// Refuse mid-task PROGRESS/WAITING unless forced (or exit/model switch).
		if last := m.unfinishedProgress(name); last != "" && !opts.Force && by != "exit" && by != "model" {
			lastType := ReportType(ParseReport(last))
			return nil, wrapErr(ErrPrecondition, "%s isn't done: its last report is a %s, with no DONE / FAILED / BLOCKED / NEED_DECISION after it, so shelving it now would leave that work hanging. Its last report:\n%s\nAsk it to finish and report first, or pass --force if it should stop anyway. Not shelved.",
				name, lastType, util.TruncateEllipsis(last, 1500))
		}
		if w.String("status") == "WAITING" && !opts.Force && by != "exit" && by != "model" {
			summary := firstNonEmpty(w.String("last_summary"), w.String("task"))
			detail := ""
			if summary != "" {
				detail = " (" + summary + ")"
			}
			return nil, wrapErr(ErrPrecondition, "%s is waiting on a background task / external step%s, so shelving it now would cut that wait short. Wait for it to finish, or pass --force if it should stop anyway. Not shelved.", name, detail)
		}
		if ag.Spec().External && m.workerBusy(name, w, cfg) && !opts.Force {
			return nil, wrapErr(ErrPrecondition, "%s is busy; shelving would cut it off mid-task. Wait for it, or pass --force", name)
		}

		var holder *ClaudeSession
		if !ag.Spec().External && !isRemote {
			holder = m.liveHolder(sid)
		}
		if holder != nil && !opts.Force {
			if err := m.refuseIfWorking(name, holder); err != nil {
				return nil, err
			}
		}
		if !isRemote && !opts.Force && by != "exit" && by != "model" {
			if err := m.refuseIfLeftovers(name, w); err != nil {
				return nil, err
			}
		}

		sock := w.String("tmux_socket")
		if sock == "" {
			sock = cfg.TmuxSocket
		}
		sess := w.String("tmux_session")
		if sess == "" {
			sess = cfg.TmuxSession
		}
		place := opts.Place
		if !isRemote && place == "" && w.String("window") != "" {
			place = m.Tmux.WindowPlace(sock, sess, w.String("window"))
		}

		if holder != nil {
			m.stopForeground(holder)
		}
		if m.PTYHost != nil {
			_ = m.PTYHost.Kill(name)
		}
		if win := origWindow; win != "" {
			if isRemote {
				// Close local mirror tab before killing the remote window when not forced,
				// so a local tmux refusal never kills the remote window or deletes remote files
				// while leaving registry.json unchanged.
				lTabErr := m.CloseRemoteViewTabErr(w, cfg)
				if lTabErr != nil && !opts.Force {
					kErr, oWin, oHost, mCmd := combineWindowKillFailures(w, cfg, sock, nil, lTabErr)
					return nil, wrapErr(ErrPrecondition, "%s", formatWindowKillRefusal(cfg, "shelve", name, oWin, oHost, kErr, mCmd))
				}
				opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				rKillErr := m.remoteKillWindow(opCtx, w, cfg)
				cancel()
				if rKillErr == nil {
					remoteKilled = true
				}
				if rKillErr != nil || lTabErr != nil {
					kErr, oWin, oHost, mCmd := combineWindowKillFailures(w, cfg, sock, rKillErr, lTabErr)
					if !opts.Force {
						return nil, wrapErr(ErrPrecondition, "%s", formatWindowKillRefusal(cfg, "shelve", name, oWin, oHost, kErr, mCmd))
					}
					killFailed = true
					killErrMsg = kErr
					orphanWin = oWin
					orphanHost = oHost
					manualCmd = mCmd
					killWarning = formatWindowKillForceWarning(cfg, "shelve", name, oWin, oHost, kErr, mCmd)
				}
			} else {
				if lErr := m.killLocalWorkerWindow(w, cfg); lErr != nil {
					kErr, oWin, oHost, mCmd := combineWindowKillFailures(w, cfg, sock, lErr, nil)
					if !opts.Force {
						return nil, wrapErr(ErrPrecondition, "%s", formatWindowKillRefusal(cfg, "shelve", name, oWin, oHost, kErr, mCmd))
					}
					killFailed = true
					killErrMsg = kErr
					orphanWin = oWin
					orphanHost = oHost
					manualCmd = mCmd
					killWarning = formatWindowKillForceWarning(cfg, "shelve", name, oWin, oHost, kErr, mCmd)
				}
			}
		}

		entry = registry.Worker{}
		for k, v := range w {
			entry[k] = v
		}
		if isRemote {
			entry["local_window"] = nil
		}
		if place != "" {
			entry["window_place"] = place
		}
	} else {
		// Unmanaged live or exited Claude session.
		ext := m.findExternalSession(rawName)
		if ext == nil {
			var eerr error
			ext, eerr = m.findExitedSession(rawName)
			if eerr != nil {
				return nil, eerr
			}
		}
		if ext == nil {
			return nil, wrapErr(ErrNotFound, "no worker, unmanaged live session or exited session id %q; see `curia status`", rawName)
		}
		conv := ext.effective()
		if !opts.Force {
			if err := m.refuseIfWorking(rawName, conv); err != nil {
				return nil, err
			}
		}
		sid = conv.SessionID
		cwd = conv.CWD
		if m.claudeTranscriptPath(sid) == "" {
			return nil, wrapErr(ErrPrecondition, "%s: no transcript for session %s; nothing could be woken later. Nothing was touched.", rawName, sid)
		}
		label = firstNonEmpty(ext.Name, conv.JobID, util.TruncateRunes(sid, 8))
		var nerr error
		name, nerr = m.workerNameForSession(ext, conv, opts.AsName)
		if nerr != nil {
			return nil, nerr
		}
		if conv.Kind == "bg" {
			if err := m.stopBGJob(conv); err != nil {
				return nil, err
			}
		}
		if ext.Kind == "interactive" {
			m.stopForeground(ext)
		}
		entry = registry.Worker{
			"name":         name,
			"dir":          cwd,
			"model":        agents.NewClaudeAgent().DefaultModel(cfg),
			"agent":        "claude",
			"task":         cfg.Tr("搁置的会话 "+label, "shelved session "+label),
			"started_at":   m.nowISO(),
			"archived":     nil,
			"adopted_from": label,
		}
	}

	summary := strings.TrimSpace(opts.Note)
	if summary == "" {
		summary = m.lastTurnSummary(sid)
	}
	if summary == "" {
		summary = cfg.Tr("（无记录）", "(no record)")
	}

	var briefFile string
	if opts.Handoff {
		cp := registry.Worker{}
		for k, v := range entry {
			cp[k] = v
		}
		cp["dir"] = cwd
		bp, err := m.writeHandoff(name, cp)
		if err != nil {
			return nil, err
		}
		briefFile = bp
	}

	nowStr := m.nowISO()
	prevStatus := entry.String("status")
	if labelStatuses[prevStatus] {
		prevStatus = entry.String("status_before")
	}

	if err := m.Registry.Update(func(r *registry.Registry) error {
		if wasRegistered {
			cur := r.Workers[name]
			if cur == nil {
				return wrapErr(ErrNotFound, "no worker %s", name)
			}
			if cur.String("status") == "SHELVED" {
				return wrapErr(ErrConflict, "%s is already shelved", name)
			}
		}
		updated := registry.Worker{}
		for k, v := range entry {
			updated[k] = v
		}
		updated["name"] = name
		updated["status"] = "SHELVED"
		updated["window"] = nil
		delete(updated, "pane_id")
		updated["session"] = sid
		updated["status_before"] = settledStatus(prevStatus)
		updated["shelved_by"] = by
		updated["dir"] = cwd
		updated["shelved_at"] = nowStr
		updated["note"] = opts.Note
		updated["shelf_summary"] = summary
		updated["pending_ask"] = nil
		if briefFile != "" {
			updated["handoff"] = briefFile
			updated["handoff_at"] = nowStr
		}
		if updated.String("last_summary") == "" {
			updated["last_summary"] = summary
		}
		if updated.String("last_report_at") == "" {
			updated["last_report_at"] = nowStr
		}
		r.Workers[name] = updated
		if r.Focus == name {
			r.Focus = ""
		}
		return nil
	}); err != nil {
		return nil, err
	}

	if wasRemote {
		opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if remoteKilled || origWindow == "" {
			m.remoteCleanupFiles(opCtx, entry, name, cfg)
		} else if hc, herr := remoteHostFromWorker(entry, cfg); herr == nil {
			m.notifyDaemonRemoteSync(name, hc, "", "", true)
		}
		cancel()
	}

	m.SettleRename(name)
	m.removeWorkerFile(name, "waiting-permission")
	m.removeWorkerFile(name, StartingMarker)
	_ = m.AppendLog(name, "shelved", fmt.Sprintf("session %s, %s\n%s", sid, cwd, summary))

	who := name
	if label != name {
		who = fmt.Sprintf("%s as %s", label, name)
	}
	briefNote := ""
	if briefFile != "" {
		briefNote = "; brief " + briefFile
	}
	msg := fmt.Sprintf("shelved %s (session %s; `curia wake %s`%s)", who, sid, name, briefNote)
	return &ShelveResult{
		Name:             name,
		SessionID:        sid,
		Handoff:          briefFile,
		Message:          msg,
		Warning:          killWarning,
		WindowKillFailed: killFailed,
		WindowKillError:  killErrMsg,
		OrphanWindow:     orphanWin,
		OrphanHost:       orphanHost,
		ManualCleanupCmd: manualCmd,
	}, nil
}

func (m *Manager) briefPath(name string, w registry.Worker) string {
	if w != nil {
		if p := strings.TrimSpace(w.String("handoff")); p != "" {
			return p
		}
	}
	return filepath.Join(m.Home, "briefs", name+".md")
}

func (m *Manager) writeHandoff(name string, w registry.Worker) (string, error) {
	cfg := m.cfg()
	path := filepath.Join(m.Home, "briefs", name+".md")
	task := ""
	if b, err := m.readWorkerFile(name, "task.md"); err == nil {
		task = strings.TrimSpace(string(b))
	} else if w != nil {
		task = strings.TrimSpace(w.String("task"))
	}
	entries := m.ReadLog(name)
	start := len(entries) - 10
	if start < 0 {
		start = 0
	}
	var recent []string
	for _, e := range entries[start:] {
		recent = append(recent, fmt.Sprintf("### %s\n%s", e.Header, util.TruncateRunes(strings.TrimSpace(e.Body), 700)))
	}
	lastFinal := ""
	for i := len(entries) - 1; i >= 0; i-- {
		if terminalTypes[ReportType(ParseReport(entries[i].Body))] {
			lastFinal = strings.TrimSpace(entries[i].Body)
			break
		}
	}
	isRemote := w != nil && w.String("host") != ""
	lines := []string{
		cfg.Tr(
			fmt.Sprintf("# worker %s 的交接摘要（收起时从磁盘生成；新会话从这里接手，不是原对话续）", name),
			fmt.Sprintf("# worker %s handoff (built on disk at shelve; a fresh session picks up from here, not the old chat)", name),
		),
		"",
		fmt.Sprintf("- dir: %s", w.String("dir")),
		fmt.Sprintf("- status when shelved: %s", w.String("status")),
	}
	if !isRemote {
		lines = append(lines, fmt.Sprintf("- rules: %s; full history: `%s log %s`",
			filepath.Join(m.workerDir(name), "prompt.md"), agents.ShellQuote(m.CuriaBin), name))
	}
	lines = append(lines,
		"",
		cfg.Tr("## 它原来的任务", "## Its original task"),
		firstNonEmpty(util.TruncateRunes(task, 1500), cfg.Tr("（没有记录）", "(none)")),
		"",
		cfg.Tr("## 最近的往来（最新在后）", "## Recent exchanges (newest last)"),
	)
	if len(recent) > 0 {
		lines = append(lines, recent...)
	} else {
		lines = append(lines, cfg.Tr("（没有记录）", "(none)"))
	}
	lines = append(lines,
		"",
		cfg.Tr("## 它最后一条最终汇报", "## Its last final report"),
		firstNonEmpty(util.TruncateRunes(lastFinal, 2000), cfg.Tr("（还没有最终汇报）", "(no final report yet)")),
	)
	if err := util.AtomicWriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644, 0o755); err != nil {
		return "", err
	}
	return path, nil
}

// WakeOptions configures Manager.Wake.
type WakeOptions struct {
	Name              string
	Model             string
	Dir               string
	UseBrief          bool
	BriefPath         string   // empty with UseBrief=true uses default briefs/<name>.md
	BriefAllowedRoots []string // when non-empty (e.g. Daemon HTTP API), BriefPath must reside strictly within one of these roots
	Effort            string
	Instruction       string
	Intro             string
	Quiet             bool
	NoWait            bool
	ConfirmWait       *time.Duration // optional override for tests
	SkipPreflight     bool
}

// WakeResult describes the outcome of Manager.Wake.
type WakeResult struct {
	Name      string `json:"name"`
	Agent     string `json:"agent"`
	Model     string `json:"model"`
	Dir       string `json:"dir"`
	Window    string `json:"window"`
	PaneID    string `json:"pane_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	WokenAt   string `json:"woken_at"`
	Message   string `json:"message"`
}

// Wake resumes a shelved worker (preserving original session/dir or starting fresh from --brief)
// and writes woken_at into registry.json.
func (m *Manager) Wake(ctx context.Context, opts WakeOptions) (*WakeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name := m.ResolveName(opts.Name)
	if !ValidWorkerName(name) {
		return nil, wrapErr(ErrNotFound, "no worker %s", opts.Name)
	}
	var res *WakeResult
	err := m.withSpawnLock(name, func() error {
		var werr error
		res, werr = m.wakeLocked(ctx, name, opts)
		return werr
	})
	return res, err
}

func (m *Manager) wakeLocked(ctx context.Context, name string, opts WakeOptions) (*WakeResult, error) {
	cfg := m.cfg()
	w, err := m.Registry.Lookup(name, false)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, wrapErr(ErrNotFound, "no worker %s", name)
	}
	if w.String("status") != "SHELVED" {
		return nil, wrapErr(ErrConflict, "%s is not shelved (status %s)", name, w.String("status"))
	}

	sid := w.String("session")
	cwd := w.String("dir")
	isRemote := w.String("host") != ""

	ag, selectedModel, err := m.Agents.RouteModel(map[string]any(w), opts.Model, cfg)
	if err != nil {
		return nil, wrapErr(ErrInvalidInput, "%v", err)
	}

	var freshText string
	if opts.UseBrief {
		if ag.Spec().External {
			return nil, wrapErr(ErrInvalidInput, "--brief: only for Claude Code workers; %s runs %s, whose continuation curia can't reseed from a file. `curia wake %s` resumes it instead.", name, ag.Spec().Label, name)
		}
		bp := strings.TrimSpace(opts.BriefPath)
		if bp != "" {
			bp = expandHomePath(bp)
		} else {
			bp = m.briefPath(name, w)
			if _, serr := os.Lstat(bp); os.IsNotExist(serr) {
				bp, err = m.writeHandoff(name, w)
				if err != nil {
					return nil, err
				}
			}
		}
		raw, err := readSafeBriefFile(bp, opts.BriefAllowedRoots)
		if err != nil {
			return nil, err
		}
		freshText = strings.TrimSpace(string(raw))
		if freshText == "" {
			return nil, wrapErr(ErrInvalidInput, "--brief: %s is empty", bp)
		}
	}

	rt := m.runtimeCtxFor(cfg)
	if freshText == "" && !(sid != "" && (isRemote || ag.ConversationExists(rt, sid))) {
		return nil, wrapErr(ErrPrecondition, "%s: conversation %s is gone; it can't be resumed (`curia wake %s --brief` starts fresh from a brief instead)", name, sid, name)
	}

	var (
		hc       RemoteHostConfig
		sshCli   *ssh.Client
		sshClose func() error
	)
	if isRemote {
		hc, err = remoteHostFromWorker(w, cfg)
		if err != nil {
			return nil, wrapErr(ErrInvalidInput, "wake %s: %v", name, err)
		}
		dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		sshCli, sshClose, err = m.dialRemote(dialCtx, hc)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("wake %s: dial %s: %w", name, hc.Target, err)
		}
		defer sshClose()
	}

	// Directory resolution & move tracking (supports `curia redir`, `--dir`, and wiped `/tmp`).
	left := w.String("moved_from")
	var moved string
	if isRemote {
		newDir := cwd
		if strings.TrimSpace(opts.Dir) != "" {
			newDir = strings.TrimSpace(opts.Dir)
		}
		opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		exists := remoteDirExists(opCtx, sshCli, newDir)
		cancel()
		if !exists {
			return nil, wrapErr(ErrNotFound, "%s: its directory %s does not exist on %s", name, newDir, w.String("host"))
		}
		if newDir != cwd {
			moved = fmt.Sprintf("%s → %s (--dir)", cwd, newDir)
			left = cwd
			cwd = newDir
		}
	} else if strings.TrimSpace(opts.Dir) != "" {
		abs, err := filepath.Abs(expandHomePath(strings.TrimSpace(opts.Dir)))
		if err != nil {
			return nil, wrapErr(ErrInvalidInput, "--dir %s: %v", opts.Dir, err)
		}
		if fi, serr := os.Stat(abs); serr != nil || !fi.IsDir() {
			return nil, wrapErr(ErrNotFound, "--dir %s: no such directory", abs)
		}
		if abs != cwd {
			moved = fmt.Sprintf("%s → %s (--dir)", cwd, abs)
			left = cwd
			cwd = abs
		}
	} else {
		newDir, note := m.whereNow(cwd)
		if newDir == "" {
			return nil, wrapErr(ErrNotFound, "%s: its directory %s is gone, so wake has nowhere to resume it. If it moved (a renamed repo): `curia redir %s NEW_DIR` points every worker recorded there at the new place; `curia wake %s --dir NEW_DIR` moves just this one.",
				name, cwd, agents.ShellQuote(cwd), name)
		}
		if newDir != cwd {
			left = cwd
			cwd = newDir
		}
		moved = note
	}

	if !isRemote && !opts.SkipPreflight {
		avail := ag.Available(rt, cfg)
		if !avail.OK {
			return nil, wrapErr(ErrPrecondition, "wake %s: %s workers are not available here — %s.", name, ag.Spec().Label, avail.Reason)
		}
		if !opts.Quiet {
			if err := ag.CheckRoom(rt, cfg, "wake "+name, name); err != nil {
				return nil, wrapErr(ErrPrecondition, "%v", err)
			}
		}
		checkModel := firstNonEmpty(selectedModel, w.String("model"), ag.DefaultModel(cfg))
		pre := ag.Preflight(rt, cfg, checkModel)
		if !pre.OK {
			return nil, wrapErr(ErrInvalidInput, "%s", pre.Error)
		}
	}

	if !ag.Spec().External && !isRemote && freshText == "" {
		if holder := m.liveHolder(sid); holder != nil {
			return nil, wrapErr(ErrConflict, "%s: session %s is already running as pid %d (%s); someone resumed it outside curia", name, sid, holder.PID, holder.Name)
		}
	}

	if !opts.Quiet {
		if err := m.checkBudgetFrozen("wake " + name); err != nil {
			return nil, err
		}
	}

	if opts.Effort != "" && ag.Spec().External {
		return nil, wrapErr(ErrInvalidInput, "--effort: only for Claude Code workers (%s runs %s)", name, ag.Spec().Label)
	}

	model := firstNonEmpty(selectedModel, w.String("model"), ag.DefaultModel(cfg), "default")
	pinned := (opts.Model != "" || w["model_pinned"] == true) && !ag.Spec().External
	byCmd := ag.Spec().External || w.String("delegated_by") != "" || !isClaudeModel(model)

	// Build initial wake prompt.
	instruction := strings.TrimSpace(opts.Instruction)
	intro := opts.Intro
	if intro == "" {
		intro = cfg.Tr(
			"秘书转来用户的新指令（原话），照做并按规则汇报：",
			"The secretary passes on the user's new instruction, in their own words. Do it and report by the rules:",
		)
	}
	var initial string
	if freshText != "" {
		newPart := ""
		if instruction != "" {
			newPart = cfg.Tr(
				fmt.Sprintf("\n\n## 新指令（这次唤醒要做的事，以这里为准；上面的摘要只是背景）\n%s\n\n%s", intro, instruction),
				fmt.Sprintf("\n\n## New instruction (what this wake is for; it wins over the summary above, which is only background)\n%s\n\n%s", intro, instruction),
			)
		}
		if isRemote {
			initial = cfg.Tr(
				fmt.Sprintf("（这是从交接摘要重新开始的新会话，不是原对话的续。）\n\n%s%s\n\n按系统提示里的 worker 规则汇报（DONE / FAILED / BLOCKED / NEED_DECISION）。", freshText, newPart),
				fmt.Sprintf("(A fresh session restarted from a handoff summary, not the original conversation.)\n\n%s%s\n\nReport by the worker rules in your system prompt (DONE / FAILED / BLOCKED / NEED_DECISION).", freshText, newPart),
			)
		} else {
			initial = cfg.Tr(
				fmt.Sprintf("（这是从交接摘要重新开始的新会话，不是原对话的续；原对话全文可用 `%s log %s` 查。）\n\n%s%s\n\n按系统提示里的 worker 规则汇报（DONE / FAILED / BLOCKED / NEED_DECISION）。", agents.ShellQuote(m.CuriaBin), name, freshText, newPart),
				fmt.Sprintf("(A fresh session restarted from a handoff summary, not the original conversation; its full text is at `%s log %s`.)\n\n%s%s\n\nReport by the worker rules in your system prompt (DONE / FAILED / BLOCKED / NEED_DECISION).", agents.ShellQuote(m.CuriaBin), name, freshText, newPart),
			)
		}
	} else {
		base := cfg.Tr(wakePromptZH, wakePromptEN)
		if instruction != "" {
			initial = base + "\n" + intro + "\n\n" + instruction + "\n"
		} else {
			initial = base + "\n" + cfg.Tr(wakeReportZH, wakeReportEN)
		}
	}
	if byCmd {
		prefix := cfg.Tr(
			"[curia] curia 发来的系统消息（不是用户在你窗口里打的字）：\n",
			"[curia] A notice from curia itself (not the user typing in your window):\n",
		)
		initial = prefix + strings.NewReplacer(
			"用 SendMessage ", "用规则里的 report 命令",
			"with SendMessage", "with the report command in your rules",
		).Replace(initial)
	}

	// Move Claude transcript if directory moved away.
	var followed string
	if !isRemote && freshText == "" && !ag.Spec().External && sid != "" {
		followed = m.followClaudeConversation(sid, cwd)
	}
	if moved != "" || followed != "" || left != "" {
		_ = m.Registry.Update(func(r *registry.Registry) error {
			if rw := r.Workers[name]; rw != nil {
				rw["dir"] = cwd
				delete(rw, "moved_from")
			}
			return nil
		})
		parts := []string{}
		if moved != "" {
			parts = append(parts, moved)
		}
		if followed != "" {
			parts = append(parts, followed)
		}
		note := strings.Join(parts, "; ")
		if note == "" {
			note = "now in " + cwd
		}
		_ = m.AppendLog(name, "task", note)
	}

	resumeID := sid
	if freshText != "" {
		resumeID = ""
	}
	wokenAt := m.nowISO()
	effort := firstNonEmpty(opts.Effort, w.String("effort"))
	mode := firstNonEmpty(w.String("mode"), "task")

	if isRemote {
		opCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
		bridgeTok, err := m.ensureBridgeToken(name, true)
		if err != nil {
			return nil, err
		}
		rpaths, err := m.deployRemoteWorkerFiles(opCtx, sshCli, name, initial, ag, cfg)
		if err != nil {
			return nil, err
		}
		wDir, err := m.prepareWorker(name, cfg, initial, cwd, false, ag, w.String("memory"), mode, byCmd, agents.ShellQuote(rpaths.CuriaBin), true)
		if err != nil {
			return nil, err
		}
		m.removeWorkerFile(name, "exit")
		m.setEffortFile(name, effort)

		cmdSpec, err := ag.BuildCommand(rt, agents.LaunchRequest{
			WorkerName:    name,
			WorkerDir:     wDir,
			WorkDir:       cwd,
			CuriaHome:     m.Home,
			CuriaBin:      m.CuriaBin,
			Model:         model,
			ResumeID:      resumeID,
			IncludePrompt: !opts.Quiet,
			Effort:        effort,
			Config:        cfg,
			Remote: &agents.RemoteLaunchOptions{
				CuriaBin:    rpaths.CuriaBin,
				BridgeSock:  rpaths.BridgeSock,
				BridgeToken: bridgeTok,
				InitialMD:   rpaths.InitialMD,
				AgySettings: rpaths.AgySettings,
				ExtraEnv:    hc.Env,
			},
		})
		if err != nil {
			return nil, err
		}
		if err := m.ensureRemoteBridgeReady(opCtx, sshCli, name, hc, bridgeTok, rpaths, cfg); err != nil {
			return nil, err
		}
		winID, err := remoteSpawnTmuxWindow(opCtx, sshCli, hc.TmuxSession, name, cwd, cmdSpec.ShellCommand, cmdSpec.Env)
		if err != nil {
			return nil, err
		}
		if err := m.Registry.Update(func(r *registry.Registry) error {
			rw := r.Workers[name]
			if rw == nil {
				return wrapErr(ErrNotFound, "no worker %s", name)
			}
			if rw.String("status") != "SHELVED" {
				return wrapErr(ErrConflict, "%s is not shelved (status %s)", name, rw.String("status"))
			}
			rw["window"] = winID
			rw["model"] = model
			rw["status"] = "STARTING"
			if ag.Spec().External && freshText == "" {
				rw["session"] = sid
			} else {
				rw["session"] = nil
			}
			rw["woken_at"] = wokenAt
			if rpaths.CuriaBin != "" {
				rw["remote_curia_bin"] = rpaths.CuriaBin
			}
			if opts.Model != "" {
				rw["agent"] = ag.Spec().ID
			}
			delete(rw, "shelved_by")
			if opts.Quiet {
				rw["status"] = settledStatus(rw.String("status_before"))
			} else if rw.String("delegated_by") == "" {
				r.Focus = name
			}
			return nil
		}); err != nil {
			_, _ = runSSHCommand(opCtx, sshCli, fmt.Sprintf("tmux kill-window -t %s 2>/dev/null || true", agents.ShellQuote(winID)), "")
			return nil, err
		}
		if updatedW, lerr := m.Registry.Lookup(name, false); lerr == nil && updatedW != nil {
			m.OpenRemoteViewTab(name, updatedW, cfg, false)
		}
		if instruction != "" {
			from := firstNonEmpty(w.String("delegated_by"), "secretary")
			_ = m.AppendLog(name, from+"→worker", instruction)
		}
		qWord := ""
		if opts.Quiet {
			qWord = " quietly"
		}
		_ = m.AppendLog(name, "task", fmt.Sprintf("woken%s on [%s] (session %s, %s)", qWord, w.String("host"), sid, cwd))
		desc := "it will report what it was doing"
		if opts.Quiet {
			desc = "idle, history loaded"
		} else if instruction != "" {
			desc = "it will report on the new instruction"
		}
		movedNote := ""
		if moved != "" {
			movedNote = ". Directory: " + moved
		}
		return &WakeResult{
			Name:      name,
			Agent:     ag.Spec().ID,
			Model:     model,
			Dir:       cwd,
			Window:    winID,
			SessionID: sid,
			WokenAt:   wokenAt,
			Message:   fmt.Sprintf("woke %s (%s) on [%s] in window %s; %s%s", name, model, w.String("host"), winID, desc, movedNote),
		}, nil
	}

	// Local wake.
	wDir, err := m.prepareWorker(name, cfg, initial, cwd, false, ag, w.String("memory"), mode, byCmd, "", false)
	if err != nil {
		return nil, err
	}
	m.removeWorkerFile(name, "exit")
	m.setEffortFile(name, effort)

	cmdSpec, err := ag.BuildCommand(rt, agents.LaunchRequest{
		WorkerName:    name,
		WorkerDir:     wDir,
		WorkDir:       cwd,
		CuriaHome:     m.Home,
		CuriaBin:      m.CuriaBin,
		Model:         model,
		ResumeID:      resumeID,
		IncludePrompt: !opts.Quiet,
		Effort:        effort,
		Config:        cfg,
	})
	if err != nil {
		return nil, err
	}
	exitFile := filepath.Join(wDir, "exit")
	launchCmd := fmt.Sprintf("%s; echo $? > %s", cmdSpec.ShellCommand, agents.ShellQuote(exitFile))

	tmuxSock := w.String("tmux_socket")
	if tmuxSock == "" {
		tmuxSock = m.Tmux.Socket
	}
	if tmuxSock == "" {
		tmuxSock = cfg.TmuxSocket
	}
	tmuxSess := w.String("tmux_session")
	if tmuxSess == "" {
		tmuxSess = m.Tmux.Session
	}
	if tmuxSess == "" {
		tmuxSess = cfg.TmuxSession
	}

	winID, paneID, err := m.Tmux.NewWindow(tmuxSock, tmuxSess, name, cwd, "sleep 3600")
	if err != nil {
		return nil, err
	}
	m.Tmux.SetPaneOption(tmuxSock, paneID, "remain-on-exit", "on")

	if err := m.Registry.Update(func(r *registry.Registry) error {
		rw := r.Workers[name]
		if rw == nil {
			return wrapErr(ErrNotFound, "no worker %s", name)
		}
		if rw.String("status") != "SHELVED" {
			return wrapErr(ErrConflict, "%s is not shelved (status %s)", name, rw.String("status"))
		}
		rw["window"] = winID
		if paneID != "" {
			rw["pane_id"] = paneID
		}
		if tmuxSock != "" {
			rw["tmux_socket"] = tmuxSock
		}
		if tmuxSess != "" {
			rw["tmux_session"] = tmuxSess
		}
		rw["model"] = model
		rw["status"] = "STARTING"
		if ag.Spec().External && freshText == "" {
			rw["session"] = sid
		} else {
			rw["session"] = nil
		}
		rw["woken_at"] = wokenAt
		if opts.Model != "" {
			rw["agent"] = ag.Spec().ID
		}
		if effort != "" {
			rw["effort"] = effort
		}
		delete(rw, "model_pinned")
		if pinned {
			rw["model_pinned"] = true
		}
		return nil
	}); err != nil {
		_ = m.Tmux.KillWindow(tmuxSock, tmuxSess, winID)
		return nil, err
	}

	if err := m.Tmux.RespawnPane(tmuxSock, paneID, cwd, launchCmd); err != nil {
		_ = m.Tmux.KillWindow(tmuxSock, tmuxSess, winID)
		return nil, err
	}
	if instruction != "" {
		from := firstNonEmpty(w.String("delegated_by"), "secretary")
		_ = m.AppendLog(name, from+"→worker", instruction)
	}

	verdict := "ok"
	screen := ""
	newSID := sid
	if !opts.NoWait {
		waitDur := 30 * time.Second
		if !ag.Spec().External {
			waitDur = 60 * time.Second
		}
		if opts.ConfirmWait != nil {
			waitDur = *opts.ConfirmWait
		}
		verdict, screen, newSID = m.confirmWake(ctx, name, paneID, ag, sid, freshText != "", tmuxSock, waitDur)
	}

	tail := screenTail(screen, 1200)
	if verdict == "ok" {
		m.Tmux.UnsetPaneOption(tmuxSock, paneID, "remain-on-exit")
		_ = m.Registry.Update(func(r *registry.Registry) error {
			rw := r.Workers[name]
			if rw == nil {
				return nil
			}
			if opts.Quiet {
				rw["status"] = settledStatus(rw.String("status_before"))
			} else if rw.String("delegated_by") == "" {
				r.Focus = name
			}
			delete(rw, "shelved_by")
			if freshText != "" {
				delete(rw, "handoff")
				delete(rw, "handoff_at")
			}
			return nil
		})
		m.arrangeLocalWorkerSidebar(cfg)
		qWord := ""
		if opts.Quiet {
			qWord = " quietly"
		}
		briefTag := ""
		if freshText != "" {
			briefTag = " from handoff brief"
		}
		_ = m.AppendLog(name, "task", fmt.Sprintf("woken%s (session %s, %s)%s", qWord, newSID, cwd, briefTag))

		desc := "it will report what it was doing"
		if freshText != "" {
			desc = "fresh from the handoff brief, old conversation left aside"
		} else if opts.Quiet {
			desc = "idle, history loaded"
		} else if instruction != "" {
			desc = "it will report on the new instruction"
		}
		movedNote := ""
		if moved != "" {
			movedNote = ". Directory: " + moved
		}
		return &WakeResult{
			Name:      name,
			Agent:     ag.Spec().ID,
			Model:     model,
			Dir:       cwd,
			Window:    winID,
			PaneID:    paneID,
			SessionID: newSID,
			WokenAt:   wokenAt,
			Message:   fmt.Sprintf("woke %s (%s) in window %s; %s%s", name, model, winID, desc, movedNote),
		}, nil
	}

	if verdict == "dialog" {
		m.arrangeLocalWorkerSidebar(cfg)
		action := ag.EvaluateDialog(screen)
		hint := ""
		if action.Hint != "" {
			hint = "\n" + action.Hint
		}
		return &WakeResult{
			Name:      name,
			Agent:     ag.Spec().ID,
			Model:     model,
			Dir:       cwd,
			Window:    winID,
			PaneID:    paneID,
			SessionID: newSID,
			WokenAt:   wokenAt,
			Message:   fmt.Sprintf("%s is resuming in %s, but it is STUCK ON A DIALOG — tell the user to switch to window '%s' and answer it:\n%s%s", name, winID, name, tail, hint),
		}, nil
	}

	// Failed to wake: roll back worker to SHELVED and kill window (unless already archived).
	archivedAlready := false
	_ = m.Registry.Update(func(r *registry.Registry) error {
		rw, ok := r.Workers[name]
		if !ok {
			archivedAlready = true
			return nil
		}
		rw["status"] = "SHELVED"
		rw["window"] = nil
		delete(rw, "pane_id")
		rw["session"] = sid
		return nil
	})
	if archivedAlready {
		return &WakeResult{
			Name:    name,
			Agent:   ag.Spec().ID,
			Model:   model,
			Dir:     cwd,
			WokenAt: wokenAt,
			Message: fmt.Sprintf("woke %s (%s); it has finished its turn and been archived already", name, model),
		}, nil
	}
	_ = m.Tmux.KillWindow(tmuxSock, tmuxSess, winID)
	return nil, wrapErr(ErrPrecondition, "wake FAILED (%s): %s stays shelved; its window is closed. Its last screen is below. The conversation is intact: `%s` in %s.\n%s",
		verdict, name, ag.ResumeHint(sid), cwd, tail)
}

func (m *Manager) confirmWake(ctx context.Context, name, paneID string, ag agents.Agent, oldSID string, isFresh bool, tmuxSock string, waitDur time.Duration) (verdict, screen, newSID string) {
	started := m.Now()
	deadline := started.Add(waitDur)
	upAfter := time.Duration(ag.Spec().UpAfterSec) * time.Second
	if upAfter <= 0 {
		upAfter = 2 * time.Second
	}
	answeredKinds := map[string]bool{}
	dialogStreak := 0

	for {
		if ctx.Err() != nil {
			return "cancelled", screen, oldSID
		}
		if m.Now().After(deadline) {
			if ag.Spec().External {
				return fmt.Sprintf("agent did not come up within %ds", int(waitDur.Seconds())), screen, oldSID
			}
			return fmt.Sprintf("no SessionStart within %ds", int(waitDur.Seconds())), screen, oldSID
		}
		m.Sleep(250 * time.Millisecond)

		screen, _ = m.Tmux.CapturePane(tmuxSock, paneID, 0, false)

		if m.workerFileExists(name, "exit") || m.Tmux.PaneDead(tmuxSock, paneID) {
			if ag.Spec().External {
				return "agent exited", screen, oldSID
			}
			return "claude exited", screen, oldSID
		}

		// Auto-answer known dialogs (strictly enforcing exact registered dir match for trust dialogs).
		if action := ag.EvaluateDialog(screen); action.Kind != "" && action.Kind != "none" {
			allowAuto := action.AutoAnswer && len(action.Keys) > 0 && !answeredKinds[action.Kind]
			if allowAuto && action.Kind == "trust" {
				expectedDir := ""
				isRemote := false
				if w, _ := m.Registry.Lookup(name, true); w != nil {
					expectedDir = w.String("dir")
					isRemote = strings.TrimSpace(w.String("host")) != ""
				}
				if ok, _ := verifyStartupTrustDialog(screen, ag.Spec().ID, expectedDir, isRemote); !ok {
					allowAuto = false
				}
			}
			if allowAuto {
				answeredKinds[action.Kind] = true
				_ = m.Tmux.SendKeys(tmuxSock, paneID, action.Keys...)
				continue
			}
			return "dialog", screen, oldSID
		}

		if ag.Spec().External {
			if m.Now().Sub(started) >= upAfter && ag.ScreenUp(screen) && !genericDialogRE.MatchString(screen) {
				return "ok", screen, oldSID
			}
			continue
		}

		// Claude Code: check registry session ID updated by SessionStart hook.
		if w, _ := m.Registry.Lookup(name, false); w != nil {
			got := w.String("session")
			if isFresh {
				if got != "" && got != oldSID {
					return "ok", screen, got
				}
			} else {
				if got == oldSID && oldSID != "" {
					return "ok", screen, got
				}
				if got != "" && oldSID != "" && got != oldSID {
					return fmt.Sprintf("resumed as a different session %s", got), screen, got
				}
			}
		}

		if genericDialogRE.MatchString(screen) && !ag.ScreenUp(screen) {
			dialogStreak++
			if dialogStreak >= 12 {
				return "dialog", screen, oldSID
			}
		} else {
			dialogStreak = 0
		}
	}
}

func (m *Manager) whereNow(dir string) (string, string) {
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		return dir, ""
	}
	reg, err := m.Registry.Read()
	if err == nil && reg != nil {
		if rawMoved, ok := reg.Extra["moved"].(map[string]any); ok {
			olds := make([]string, 0, len(rawMoved))
			for k := range rawMoved {
				olds = append(olds, k)
			}
			sort.Slice(olds, func(i, j int) bool { return len(olds[i]) > len(olds[j]) })
			for _, old := range olds {
				newBase, ok := rawMoved[old].(string)
				if !ok || newBase == "" {
					continue
				}
				if dir == old || strings.HasPrefix(dir, old+"/") {
					cand := newBase + dir[len(old):]
					if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
						return cand, fmt.Sprintf("%s moved to %s", dir, cand)
					}
				}
			}
		}
	}
	// Recreate scratch directories under /tmp or os.TempDir() wiped across reboots.
	scratchRoots := []string{"/tmp"}
	if td := filepath.Clean(os.TempDir()); td != "" && td != "/tmp" {
		scratchRoots = append(scratchRoots, td)
	}
	clean := filepath.Clean(dir)
	for _, root := range scratchRoots {
		if strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			if err := os.MkdirAll(clean, 0o755); err == nil {
				return clean, fmt.Sprintf("%s was under %s, which a reboot wipes: made it again, empty", dir, root)
			}
		}
	}
	return "", ""
}

func (m *Manager) followClaudeConversation(sid, cwd string) string {
	src := m.claudeTranscriptPath(sid)
	if src == "" {
		return ""
	}
	startDir := transcriptStartedIn(src)
	dstDir := filepath.Join(m.claudeDir(), "projects", claudeProjectSlug(cwd))
	if filepath.Dir(src) == dstDir || startDir == "" || startDir == cwd {
		return ""
	}
	if fi, err := os.Stat(startDir); err == nil && fi.IsDir() {
		return ""
	}
	dstFile := filepath.Join(dstDir, filepath.Base(src))
	if _, err := os.Stat(dstFile); err == nil {
		return ""
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return ""
	}
	subSrc := filepath.Join(filepath.Dir(src), sid)
	subDst := filepath.Join(dstDir, sid)
	if fi, err := os.Stat(subSrc); err == nil && fi.IsDir() {
		if _, err2 := os.Stat(subDst); os.IsNotExist(err2) {
			_ = os.Rename(subSrc, subDst)
		}
	}
	if err := os.Rename(src, dstFile); err != nil {
		return ""
	}
	return fmt.Sprintf("transcript %s moved from %s to %s", sid, filepath.Base(filepath.Dir(src)), filepath.Base(dstDir))
}

func claudeProjectSlug(dir string) string {
	var b strings.Builder
	for _, r := range dir {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// readSafeBriefFile reads a wake --brief file safely using os.OpenRoot, O_NOFOLLOW|O_NONBLOCK,
// regular-file verification, and io.LimitReader size cap (MaxBriefBytes).
// When allowedRoots is non-empty (e.g. Daemon HTTP API), rawPath must reside strictly inside
// one of the allowed root directories (blocking traversal, out-of-root paths, and symlink escapes).
func readSafeBriefFile(rawPath string, allowedRoots []string) ([]byte, error) {
	if strings.ContainsRune(rawPath, 0) || strings.TrimSpace(rawPath) == "" {
		return nil, wrapErr(ErrInvalidInput, "--brief: invalid path")
	}
	absPath, err := filepath.Abs(filepath.Clean(rawPath))
	if err != nil {
		return nil, wrapErr(ErrInvalidInput, "--brief: invalid path %q: %v", rawPath, err)
	}

	var rootDir, relPath string
	if len(allowedRoots) > 0 {
		matched := false
		for _, r := range allowedRoots {
			if strings.TrimSpace(r) == "" {
				continue
			}
			absRoot, rerr := filepath.Abs(filepath.Clean(r))
			if rerr != nil {
				continue
			}
			candidates := []string{absRoot}
			if evalRoot, eerr := filepath.EvalSymlinks(absRoot); eerr == nil && evalRoot != absRoot {
				candidates = append(candidates, evalRoot)
			}
			for _, cand := range candidates {
				rel, rerr := filepath.Rel(cand, absPath)
				if rerr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel) {
					rootDir = cand
					relPath = rel
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			return nil, wrapErr(ErrForbidden, "--brief: path %q is outside allowed directories", rawPath)
		}
	} else {
		rootDir = filepath.Dir(absPath)
		relPath = filepath.Base(absPath)
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, wrapErr(ErrNotFound, "--brief: no such file %s", rawPath)
		}
		return nil, wrapErr(ErrForbidden, "--brief: cannot open root %s: %v", rootDir, err)
	}
	defer root.Close()

	// Open with O_NOFOLLOW|O_NONBLOCK inside os.Root so symlink escapes and FIFOs are blocked without hanging.
	f, err := root.OpenFile(relPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, wrapErr(ErrNotFound, "--brief: no such file %s. Write the task/handoff there, or pass --brief PATH.", rawPath)
		}
		return nil, wrapErr(ErrForbidden, "--brief: cannot open %s safely: %v", rawPath, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, wrapErr(ErrForbidden, "--brief: %s is not a regular file", rawPath)
	}
	if fi.Size() > MaxBriefBytes {
		return nil, wrapErr(ErrInvalidInput, "--brief: %s exceeds maximum size of %d bytes", rawPath, MaxBriefBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxBriefBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxBriefBytes {
		return nil, wrapErr(ErrInvalidInput, "--brief: %s exceeds maximum size of %d bytes", rawPath, MaxBriefBytes)
	}
	return data, nil
}
