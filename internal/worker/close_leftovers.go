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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/util"
)

var (
	sshMuxRE          = regexp.MustCompile(`^ssh: \S.*\[mux\]$`)
	headlessBrowserRE = regexp.MustCompile(`(?i)(?:chrom(?:e|ium)|playwright|firefox|webkit).*(?:--headless|--remote-debugging)`)
)

// Leftover describes a lingering process, Docker container, or orphan tmux window.
type Leftover struct {
	Kind        string `json:"kind"` // "proc" | "docker" | "tmux" | "remote_tmux"
	ID          string `json:"id"`
	PID         int    `json:"pid,omitempty"`
	Host        string `json:"host,omitempty"`
	TmuxSocket  string `json:"tmux_socket,omitempty"`
	TmuxSession string `json:"tmux_session,omitempty"`
	WindowName  string `json:"window_name,omitempty"`
	What        string `json:"what"`
	Why         string `json:"why"`
	Sure        bool   `json:"sure"`
	Shared      bool   `json:"shared,omitempty"`
	Count       int    `json:"n"`
	RSS         int64  `json:"rss"`
}

// LeftoversGroup groups leftovers under a worker name ("" means unattributed orphan).
type LeftoversGroup struct {
	Worker string     `json:"worker"`
	Items  []Leftover `json:"items"`
}

// LeftoversOptions configures Manager.Leftovers.
type LeftoversOptions struct {
	Name           string
	Kill           bool
	CallerTmuxPane string
}

// LeftoversResult describes the outcome of Manager.Leftovers.
type LeftoversResult struct {
	Groups   []LeftoversGroup `json:"groups"`
	Stopped  []string         `json:"stopped,omitempty"`
	Warnings []string         `json:"warnings,omitempty"`
	Errors   []string         `json:"errors,omitempty"`
	Message  string           `json:"message"`
}

// CloseOptions configures Manager.Close.
type CloseOptions struct {
	Name          string
	KillLeftovers bool
	Force         bool
}

// CloseResult describes the outcome of Manager.Close.
type CloseResult struct {
	Name             string     `json:"name"`
	Archived         bool       `json:"archived"`
	Stopped          []string   `json:"stopped,omitempty"`
	Remaining        []Leftover `json:"remaining,omitempty"`
	Message          string     `json:"message"`
	Warning          string     `json:"warning,omitempty"`
	WindowKillFailed bool       `json:"window_kill_failed,omitempty"`
	WindowKillError  string     `json:"window_kill_error,omitempty"`
	OrphanWindow     string     `json:"orphan_window,omitempty"`
	OrphanHost       string     `json:"orphan_host,omitempty"`
	ManualCleanupCmd string     `json:"manual_cleanup_cmd,omitempty"`
}

func (m *Manager) killLocalWorkerWindow(w registry.Worker, cfg *config.Config) error {
	if w == nil {
		return nil
	}
	win := strings.TrimSpace(w.String("window"))
	if win == "" {
		return nil
	}
	sock := firstNonEmpty(w.String("tmux_socket"), m.Tmux.Socket, cfg.TmuxSocket)
	sess := firstNonEmpty(w.String("tmux_session"), m.Tmux.Session, cfg.TmuxSession)
	if m.Tmux.IsSecretaryWindowForWorker(sock, win, w.String("name")) {
		return fmt.Errorf("refusing to kill protected secretary window %s", win)
	}
	err := m.Tmux.KillWindow(sock, sess, win)
	if err != nil && !isLocalTmuxTargetGone(sock, err) {
		return err
	}
	return nil
}

func manualTmuxKillCmd(sock, win string) string {
	if strings.TrimSpace(sock) != "" {
		return fmt.Sprintf("tmux -L %s kill-window -t %s", agents.ShellQuote(sock), agents.ShellQuote(win))
	}
	return fmt.Sprintf("tmux kill-window -t %s", agents.ShellQuote(win))
}

func combineWindowKillFailures(w registry.Worker, cfg *config.Config, sock string, primaryErr, localTabErr error) (errText, orphanWin, orphanHost, manualCmd string) {
	var errs []string
	var cmds []string
	isRemote := w != nil && strings.TrimSpace(w.String("host")) != ""
	win := strings.TrimSpace(w.String("window"))
	lw := strings.TrimSpace(w.String("local_window"))

	if primaryErr != nil {
		errs = append(errs, primaryErr.Error())
		if isRemote {
			orphanWin = win
			orphanHost = firstNonEmpty(strings.TrimSpace(w.String("host_alias")), strings.TrimSpace(w.String("host")))
			target := strings.TrimSpace(w.String("host"))
			if hc, err := remoteHostFromWorker(w, cfg); err == nil && hc.Target != "" {
				target = hc.Target
			}
			cmds = append(cmds, fmt.Sprintf("ssh %s tmux kill-window -t %s", agents.ShellQuote(target), agents.ShellQuote(win)))
		} else {
			orphanWin = win
			cmds = append(cmds, manualTmuxKillCmd(sock, win))
		}
	}
	if localTabErr != nil {
		errs = append(errs, fmt.Sprintf("local mirror tab %s: %v", lw, localTabErr))
		if orphanWin == "" {
			orphanWin = lw
		}
		cmds = append(cmds, manualTmuxKillCmd(sock, lw))
	}
	return strings.Join(errs, "; "), orphanWin, orphanHost, strings.Join(cmds, " && ")
}

func formatWindowKillRefusal(cfg *config.Config, op, name, win, host, reason, manualCmd string) string {
	where := fmt.Sprintf("window %s", win)
	whereZh := fmt.Sprintf("窗口 %s", win)
	if host != "" {
		where = fmt.Sprintf("remote window %s on [%s]", win, host)
		whereZh = fmt.Sprintf("远端 [%s] 窗口 %s", host, win)
	}
	return cfg.Tr(
		fmt.Sprintf("%s %s 失败：无法确认已关闭%s（%s）。\n为避免留下僵尸孤儿窗口，未修改 registry.json。\n请先确保本机 daemon 已启动（`curia daemon start`）或在沙箱外重试，或手动清理：%s；如确需强行注销请加 --force。",
			op, name, whereZh, reason, manualCmd),
		fmt.Sprintf("%s %s failed: could not confirm %s was killed (%s).\nRegistry entry was NOT modified to avoid leaving a zombie/orphan window.\nEnsure the local daemon is running (`curia daemon start`) or retry outside sandbox, or clean manually: %s; pass --force only if you want to unregister anyway.",
			op, name, where, reason, manualCmd),
	)
}

func formatWindowKillForceWarning(cfg *config.Config, op, name, win, host, reason, manualCmd string) string {
	where := fmt.Sprintf("window %s", win)
	whereZh := fmt.Sprintf("窗口 %s", win)
	if host != "" {
		where = fmt.Sprintf("remote window %s on [%s]", win, host)
		whereZh = fmt.Sprintf("远端 [%s] 窗口 %s", host, win)
	}
	return cfg.Tr(
		fmt.Sprintf("WARNING: --force 已更新 registry，但销毁 %s 的%s失败（%s）！\n残留窗口可能仍在运行并消耗资源，请尽快在沙箱外清理：%s 或执行 `curia leftovers --kill`。",
			name, whereZh, reason, manualCmd),
		fmt.Sprintf("WARNING: registry updated under --force, but killing %s for %s FAILED (%s)!\nThe residual window may still be running. Clean it up outside sandbox: %s or run `curia leftovers --kill`.",
			where, name, reason, manualCmd),
	)
}

// Close shuts down a worker, cleans up tmux/PTY/remote state, removes it from registry.json,
// and detects or kills leftover processes/containers.
func (m *Manager) Close(ctx context.Context, opts CloseOptions) (*CloseResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := m.cfg()
	name := m.ResolveName(opts.Name)
	w, err := m.Registry.Lookup(name, false)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, wrapErr(ErrNotFound, "no worker %s", name)
	}

	isRemote := w.String("host") != ""
	isSim := w["simulated"] == true

	var before []Leftover
	if !isRemote && !isSim {
		before = m.WorkerLeftovers(name, w, false)
	}
	hasSureBefore := false
	for _, f := range before {
		if f.Sure {
			hasSureBefore = true
			break
		}
	}
	if hasSureBefore && !opts.KillLeftovers && !opts.Force {
		return nil, wrapErr(ErrPrecondition, "%s", cfg.Tr(
			fmt.Sprintf("%s 留下的进程 / 容器还在跑：\n%s\n没有关。叫 %s 自己清掉、汇报里写清了什么（搁置了就先 wake），再 close；用户或你明确要杀，用 --kill-leftovers；要留着它们只关窗口，用 --force。",
				name, ShowLeftovers(before, true), name),
			fmt.Sprintf("%s left processes / containers running:\n%s\nNot closed. Ask %s to clean them up and report what it cleaned (wake it first if shelved), then close; --kill-leftovers if the user or you explicitly want them killed; --force to close and leave them.",
				name, ShowLeftovers(before, false), name),
		))
	}

	ag, _ := m.agentForWorker(w)
	var holder *ClaudeSession
	if ag != nil && !ag.Spec().External && !isRemote && !isSim {
		holder = m.liveHolder(w.String("session"))
	}

	if m.PTYHost != nil {
		_ = m.PTYHost.Kill(name)
	}

	var (
		killFailed   bool
		killErrMsg   string
		killWarning  string
		orphanWin    string
		orphanHost   string
		manualCmd    string
		remoteKilled bool
	)
	sock := firstNonEmpty(w.String("tmux_socket"), m.Tmux.Socket, cfg.TmuxSocket)
	if win := strings.TrimSpace(w.String("window")); win != "" {
		if isRemote {
			lTabErr := m.CloseRemoteViewTabErr(w, cfg)
			if lTabErr != nil && !opts.Force {
				kErr, oWin, oHost, mCmd := combineWindowKillFailures(w, cfg, sock, nil, lTabErr)
				return nil, wrapErr(ErrPrecondition, "%s", formatWindowKillRefusal(cfg, "close", name, oWin, oHost, kErr, mCmd))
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
					return nil, wrapErr(ErrPrecondition, "%s", formatWindowKillRefusal(cfg, "close", name, oWin, oHost, kErr, mCmd))
				}
				killFailed = true
				killErrMsg = kErr
				orphanWin = oWin
				orphanHost = oHost
				manualCmd = mCmd
				killWarning = formatWindowKillForceWarning(cfg, "close", name, oWin, oHost, kErr, mCmd)
			}
		} else {
			if lErr := m.killLocalWorkerWindow(w, cfg); lErr != nil {
				kErr, oWin, oHost, mCmd := combineWindowKillFailures(w, cfg, sock, lErr, nil)
				if !opts.Force {
					return nil, wrapErr(ErrPrecondition, "%s", formatWindowKillRefusal(cfg, "close", name, oWin, oHost, kErr, mCmd))
				}
				killFailed = true
				killErrMsg = kErr
				orphanWin = oWin
				orphanHost = oHost
				manualCmd = mCmd
				killWarning = formatWindowKillForceWarning(cfg, "close", name, oWin, oHost, kErr, mCmd)
			}
		}
	}

	var popped registry.Worker
	if err := m.Registry.Update(func(reg *registry.Registry) error {
		pw, ok := reg.Workers[name]
		if !ok {
			return wrapErr(ErrNotFound, "no worker %s", name)
		}
		popped = pw
		delete(reg.Workers, name)
		if reg.Focus == name {
			reg.Focus = ""
		}
		return nil
	}); err != nil {
		return nil, err
	}

	if isRemote {
		opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if remoteKilled || strings.TrimSpace(popped.String("window")) == "" {
			m.remoteCleanupFiles(opCtx, popped, name, cfg)
		} else if hc, herr := remoteHostFromWorker(popped, cfg); herr == nil {
			m.notifyDaemonRemoteSync(name, hc, "", "", true)
		}
		cancel()
	}

	if holder != nil && holder.PID > 0 {
		for i := 0; i < 20; i++ {
			if !util.PIDAlive(holder.PID) {
				break
			}
			m.Sleep(100 * time.Millisecond)
		}
	}

	m.SettleRename(name)
	m.removeWorkerFile(name, StartingMarker)
	m.removeWorkerFile(name, "waiting-permission")
	m.removeWorkerFile(name, "busy")

	var after []Leftover
	if !isRemote && !isSim {
		if popped.String("window") != "" {
			beforePIDs := map[string]bool{}
			for _, f := range before {
				if f.Kind == "proc" {
					beforePIDs[f.ID] = true
				}
			}
			after = m.WorkerLeftovers(name, popped, false)
			for i := 0; i < 5; i++ {
				hasNewProc := false
				for _, f := range after {
					if f.Kind == "proc" && !beforePIDs[f.ID] {
						hasNewProc = true
						break
					}
				}
				if !hasNewProc {
					break
				}
				m.Sleep(100 * time.Millisecond)
				after = m.WorkerLeftovers(name, popped, false)
			}
		} else {
			after = before
		}
	}

	var stopped []string
	var lines []string
	if opts.KillLeftovers {
		stopped = m.KillLeftovers(after)
		if len(stopped) > 0 {
			lines = append(lines, cfg.Tr("已停掉它留下的：", "stopped what it left: ")+strings.Join(stopped, "; "))
		}
		var kept []Leftover
		for _, f := range after {
			if !f.Sure {
				kept = append(kept, f)
			}
		}
		after = kept
	}

	archived := popped.String("archived") != ""
	note := ""
	if !archived {
		note = cfg.Tr("（注意：未归档）", " (note: not archived)")
	}
	_ = util.AtomicWriteFile(filepath.Join(m.Home, "stale-due"), []byte{}, 0o644, 0o755)
	lines = append(lines, fmt.Sprintf("closed %s%s", name, note))
	if len(after) > 0 {
		lines = append(lines, cfg.Tr(
			fmt.Sprintf("它留下的这些还在跑，没动：\n%s\n告诉用户；用户同意了再 `curia leftovers %s --kill`。", ShowLeftovers(after, true), name),
			fmt.Sprintf("These it left are still running, untouched:\n%s\nTell the user; once they agree, `curia leftovers %s --kill`.", ShowLeftovers(after, false), name),
		))
	}

	return &CloseResult{
		Name:             name,
		Archived:         archived,
		Stopped:          stopped,
		Remaining:        after,
		Message:          strings.Join(lines, "\n"),
		Warning:          killWarning,
		WindowKillFailed: killFailed,
		WindowKillError:  killErrMsg,
		OrphanWindow:     orphanWin,
		OrphanHost:       orphanHost,
		ManualCleanupCmd: manualCmd,
	}, nil
}

// Leftovers inspects (and optionally kills) lingering processes/containers and orphan
// local/remote tmux windows left by closed/unregistered workers.
func (m *Manager) Leftovers(opts LeftoversOptions) (*LeftoversResult, error) {
	cfg := m.cfg()
	zh := cfg.IsZh()
	callerPane := strings.TrimSpace(opts.CallerTmuxPane)
	if callerPane == "" {
		callerPane = strings.TrimSpace(os.Getenv("TMUX_PANE"))
	}

	if strings.TrimSpace(opts.Name) == "" {
		groups := m.AllLeftovers(true)
		orphanMap, warnings, localScanErrs := m.scanOrphanTmuxWindows(context.Background(), cfg, callerPane, "")
		var scanErrs []string
		if opts.Kill {
			scanErrs = append(scanErrs, localScanErrs...)
		} else {
			for _, e := range localScanErrs {
				warnings = append(warnings, "warning: "+e)
			}
		}
		groups = mergeOrphanTmuxGroups(groups, orphanMap)

		if len(groups) == 0 {
			msg := cfg.Tr("没有发现残留", "no leftovers found")
			if len(scanErrs) > 0 {
				msg = cfg.Tr("无法完成孤儿 tmux 窗口扫描（未清理）", "could not complete orphan tmux window scan (nothing killed)")
			}
			return &LeftoversResult{
				Groups:   nil,
				Warnings: warnings,
				Errors:   scanErrs,
				Message:  msg,
			}, nil
		}

		var parts []string
		for _, g := range groups {
			hdr := g.Worker
			if hdr == "" {
				hdr = cfg.Tr("（没对上 worker）", "(no worker)")
			}
			parts = append(parts, fmt.Sprintf("%s:\n%s", hdr, ShowLeftovers(g.Items, zh)))
		}

		var stopped []string
		var killErrs []string
		if opts.Kill {
			var orphanItems []Leftover
			hasNonTmux := false
			for _, g := range groups {
				for _, it := range g.Items {
					if it.Kind == "tmux" || it.Kind == "remote_tmux" {
						orphanItems = append(orphanItems, it)
					} else {
						hasNonTmux = true
					}
				}
			}
			if len(orphanItems) > 0 {
				stopped, killErrs = m.killOrphanTmuxLeftovers(context.Background(), orphanItems, cfg)
				stoppedStr := strings.Join(stopped, "; ")
				if stoppedStr == "" {
					stoppedStr = cfg.Tr("无", "none")
				}
				parts = append(parts, cfg.Tr("已清理孤儿窗口：", "killed orphan windows: ")+stoppedStr)
			} else {
				parts = append(parts, cfg.Tr("没有可自动清理的孤儿 tmux 窗口", "no orphan tmux windows to kill"))
			}
			if hasNonTmux {
				parts = append(parts, cfg.Tr(
					"提示：残留进程 / 容器需指定 worker 名称清理（`curia leftovers <NAME> --kill`）。",
					"note: process/container leftovers require a worker name (`curia leftovers <NAME> --kill`).",
				))
			}
		}

		allErrs := append(scanErrs, killErrs...)
		return &LeftoversResult{
			Groups:   groups,
			Stopped:  stopped,
			Warnings: warnings,
			Errors:   allErrs,
			Message:  strings.Join(parts, "\n"),
		}, nil
	}

	name := m.ResolveName(opts.Name)
	w, _ := m.Registry.Lookup(name, false)
	found := m.WorkerLeftovers(name, w, true)
	var warnings []string
	var scanErrs []string
	if w == nil {
		orphanMap, wWarn, lErrs := m.scanOrphanTmuxWindows(context.Background(), cfg, callerPane, name)
		warnings = append(warnings, wWarn...)
		if opts.Kill {
			scanErrs = append(scanErrs, lErrs...)
		} else {
			for _, e := range lErrs {
				warnings = append(warnings, "warning: "+e)
			}
		}
		for _, items := range orphanMap {
			found = append(found, items...)
		}
	}
	if len(found) == 0 {
		msg := cfg.Tr(fmt.Sprintf("%s 没有留下在跑的进程、容器或孤儿窗口", name), fmt.Sprintf("%s left nothing running", name))
		if len(scanErrs) > 0 {
			msg = cfg.Tr(fmt.Sprintf("%s 无法完成孤儿 tmux 窗口扫描（未清理）", name), fmt.Sprintf("%s could not complete orphan tmux window scan (nothing killed)", name))
		}
		return &LeftoversResult{
			Warnings: warnings,
			Errors:   scanErrs,
			Message:  msg,
		}, nil
	}

	var lines []string
	lines = append(lines, ShowLeftovers(found, zh))
	var stopped []string
	var killErrs []string
	if opts.Kill {
		var tmuxItems, otherItems []Leftover
		for _, f := range found {
			if f.Kind == "tmux" || f.Kind == "remote_tmux" {
				tmuxItems = append(tmuxItems, f)
			} else {
				otherItems = append(otherItems, f)
			}
		}
		if len(tmuxItems) > 0 {
			ts, te := m.killOrphanTmuxLeftovers(context.Background(), tmuxItems, cfg)
			stopped = append(stopped, ts...)
			killErrs = append(killErrs, te...)
		}
		if len(otherItems) > 0 {
			stopped = append(stopped, m.KillLeftovers(otherItems)...)
		}
		if len(stopped) > 0 && w != nil {
			_ = m.AppendLog(name, "task", "killed leftovers:\n"+strings.Join(stopped, "\n"))
		}
		allSure := true
		for _, f := range found {
			if !f.Sure {
				allSure = false
				break
			}
		}
		tail := ""
		if !allSure {
			tail = cfg.Tr("（不确定的没动）", " (left the unsure ones alone)")
		}
		stoppedStr := strings.Join(stopped, "; ")
		if stoppedStr == "" {
			stoppedStr = cfg.Tr("无", "none")
		}
		lines = append(lines, cfg.Tr("已停掉：", "stopped: ")+stoppedStr+tail)
	}
	allErrs := append(scanErrs, killErrs...)
	return &LeftoversResult{
		Groups:   []LeftoversGroup{{Worker: name, Items: found}},
		Stopped:  stopped,
		Warnings: warnings,
		Errors:   allErrs,
		Message:  strings.Join(lines, "\n"),
	}, nil
}

// ShowLeftovers formats a slice of Leftover records identically to Curia's CLI output.
func ShowLeftovers(found []Leftover, zh bool) string {
	lines := make([]string, 0, len(found))
	for _, f := range found {
		if f.Kind == "docker" {
			if zh {
				lines = append(lines, fmt.Sprintf("  docker %s %s（%s）", f.ID, f.What, f.Why))
			} else {
				lines = append(lines, fmt.Sprintf("  docker %s %s (%s)", f.ID, f.What, f.Why))
			}
			continue
		}
		if f.Kind == "tmux" {
			maybe := ""
			if !f.Sure {
				if zh {
					maybe = "，不确定是 worker 窗口"
				} else {
					maybe = ", not sure it's a worker window"
				}
			}
			if zh {
				lines = append(lines, fmt.Sprintf("  tmux %s  %s（%s%s）", f.ID, f.What, f.Why, maybe))
			} else {
				lines = append(lines, fmt.Sprintf("  tmux %s  %s (%s%s)", f.ID, f.What, f.Why, maybe))
			}
			continue
		}
		if f.Kind == "remote_tmux" {
			if zh {
				lines = append(lines, fmt.Sprintf("  remote-tmux [%s] %s  %s（%s）", f.Host, f.ID, f.WindowName, f.Why))
			} else {
				lines = append(lines, fmt.Sprintf("  remote-tmux [%s] %s  %s (%s)", f.Host, f.ID, f.WindowName, f.Why))
			}
			continue
		}
		size := ""
		if f.RSS > 0 {
			size = fmt.Sprintf(", ~%dMB", f.RSS/(1<<20))
		}
		maybe := ""
		if f.Shared {
			if zh {
				maybe = "，本机共用的 ssh 连接（ControlMaster），不是它独有的"
			} else {
				maybe = ", a shared ssh connection (ControlMaster), not its own"
			}
		} else if !f.Sure {
			if zh {
				maybe = "，不确定是它的"
			} else {
				maybe = ", not sure it's its"
			}
		}
		if zh {
			lines = append(lines, fmt.Sprintf("  %s  %s（%s；%d 个进程%s%s）", f.ID, f.What, f.Why, f.Count, size, maybe))
		} else {
			lines = append(lines, fmt.Sprintf("  %s  %s (%s; %d processes%s%s)", f.ID, f.What, f.Why, f.Count, size, maybe))
		}
	}
	return strings.Join(lines, "\n")
}

// KillLeftovers stops all `Sure` leftover processes (SIGTERM to process group/tree) and Docker containers.
// Before signaling any descendant process q, KillLeftovers re-verifies !keep[q] and skips SSH ControlMaster
// mux processes so ancestors, active external Claude sessions, and shared SSH mux connections are never killed.
func (m *Manager) KillLeftovers(found []Leftover) []string {
	snap := readProcSnapshot()
	keep := m.liveProtectedPIDs(snap)
	return m.killLeftoversWithSnapshot(found, snap, keep, func(pid int) error {
		return syscall.Kill(pid, syscall.SIGTERM)
	})
}

func isSSHMuxProc(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	cmdJoined := strings.Join(strings.Fields(strings.Join(argv, " ")), " ")
	return sshMuxRE.MatchString(cmdJoined)
}

func (m *Manager) killLeftoversWithSnapshot(found []Leftover, snap map[int]*procInfo, keep map[int]bool, signalFn func(int) error) []string {
	myPID := os.Getpid()
	var done []string
	for _, f := range found {
		if !f.Sure {
			continue
		}
		if f.Kind == "docker" {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			_ = exec.CommandContext(ctx, "docker", "stop", f.ID).Run()
			cancel()
			done = append(done, fmt.Sprintf("docker %s %s", f.ID, f.What))
			continue
		}
		pid := f.PID
		if pid <= 0 {
			pid, _ = strconv.Atoi(f.ID)
		}
		if pid <= 1 || pid == myPID || keep[pid] {
			continue
		}
		members := procTree(pid, snap)
		if len(members) == 0 {
			members = []int{pid}
		}
		signaled := 0
		for _, q := range members {
			if q <= 1 || q == myPID || keep[q] {
				continue
			}
			if mp := snap[q]; mp != nil && isSSHMuxProc(mp.Argv) {
				continue
			}
			if signalFn != nil {
				_ = signalFn(q)
			}
			signaled++
		}
		if signaled > 0 {
			done = append(done, fmt.Sprintf("%d %s", pid, util.TruncateRunes(f.What, 80)))
		}
	}
	return done
}

func (m *Manager) refuseIfLeftovers(name string, w registry.Worker) error {
	cfg := m.cfg()
	all := m.WorkerLeftovers(name, w, false)
	var sure []Leftover
	for _, f := range all {
		if f.Sure {
			sure = append(sure, f)
		}
	}
	if len(sure) == 0 {
		return nil
	}
	return wrapErr(ErrPrecondition, "%s", cfg.Tr(
		fmt.Sprintf("%s 留下的进程 / 容器还在跑：\n%s\n搁置会让它们没人管，醒来的 %s 也不知道它们。叫 %s 清掉（或者说明还要留着），或者加 --force。没有搁置。",
			name, ShowLeftovers(sure, true), name, name),
		fmt.Sprintf("%s left processes / containers running:\n%s\nShelved, nobody would look after them, and a woken %s would not know of them. Ask %s to clean them up (or say why they stay), or pass --force. Not shelved.",
			name, ShowLeftovers(sure, false), name, name),
	))
}

// WorkerLeftovers finds lingering processes and containers associated with worker name.
func (m *Manager) WorkerLeftovers(name string, w registry.Worker, shared bool) []Leftover {
	snap := readProcSnapshot()
	keep := m.liveProtectedPIDs(snap)
	var sid string
	var since int64
	var former []string
	if w != nil {
		sid = w.String("session")
		if t, err := time.Parse(time.RFC3339, w.String("started_at")); err == nil {
			since = t.Unix()
		}
		former = formerNames(w)
	}
	containers := readDockerContainers()
	return m.scanLeftovers(name, sid, since, snap, containers, keep, shared, former)
}

// AllLeftovers scans leftovers across all non-running workers known to Curia.
func (m *Manager) AllLeftovers(shared bool) []LeftoversGroup {
	cfg := m.cfg()
	reg, _ := m.Registry.Read()
	workers := map[string]registry.Worker{}
	if reg != nil {
		workers = reg.Workers
	}
	live := map[string]bool{}
	names := map[string]bool{}
	for n, w := range workers {
		names[n] = true
		if w.String("status") != "SHELVED" && m.workerAlive(w, cfg) {
			live[n] = true
		}
	}
	for _, sub := range []string{"workers", "work"} {
		if des, err := os.ReadDir(filepath.Join(m.Home, sub)); err == nil {
			for _, de := range des {
				if de.IsDir() && ValidWorkerName(de.Name()) {
					names[de.Name()] = true
				}
			}
		}
	}
	snap := readProcSnapshot()
	keep := m.liveProtectedPIDs(snap)
	containers := readDockerContainers()

	sortedNames := make([]string, 0, len(names))
	for n := range names {
		if !live[n] {
			sortedNames = append(sortedNames, n)
		}
	}
	sort.Strings(sortedNames)

	var out []LeftoversGroup
	for _, name := range sortedNames {
		w := workers[name]
		var sid string
		var former []string
		if w != nil {
			sid = w.String("session")
			former = formerNames(w)
		}
		items := m.scanLeftovers(name, sid, 0, snap, containers, keep, shared, former)
		if len(items) > 0 {
			out = append(out, LeftoversGroup{Worker: name, Items: items})
		}
	}
	return out
}

// ---------- Pure-Go /proc & Docker Inspector ----------

type procInfo struct {
	PID     int
	PPID    int
	PGRP    int
	State   string
	Start   int64
	RSS     int64
	Argv    []string
	CWD     string
	Env     map[string]string
}

var (
	bootTimeOnce sync.Once
	bootTimeSec  int64
)

func linuxBootTime() int64 {
	bootTimeOnce.Do(func() {
		raw, err := os.ReadFile("/proc/stat")
		if err != nil {
			return
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "btime ") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if v, perr := strconv.ParseInt(fields[1], 10, 64); perr == nil {
						bootTimeSec = v
					}
				}
				return
			}
		}
	})
	return bootTimeSec
}

func readProcSnapshot() map[int]*procInfo {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return map[int]*procInfo{}
	}
	out := make(map[int]*procInfo, len(entries))
	for _, de := range entries {
		if !de.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(de.Name())
		if err != nil || pid <= 1 {
			continue
		}
		p := readSingleProc(pid)
		if p != nil && p.State != "Z" && p.State != "X" {
			out[pid] = p
		}
	}
	return out
}

func readSingleProc(pid int) *procInfo {
	base := fmt.Sprintf("/proc/%d", pid)
	statBytes, err := os.ReadFile(base + "/stat")
	if err != nil {
		return nil
	}
	s := string(statBytes)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+2 >= len(s) {
		return nil
	}
	fields := strings.Fields(s[idx+2:])
	if len(fields) < 22 {
		return nil
	}
	state := fields[0]
	ppid, _ := strconv.Atoi(fields[1])
	pgrp, _ := strconv.Atoi(fields[2])
	startTicks, _ := strconv.ParseInt(fields[19], 10, 64)
	rssPages, _ := strconv.ParseInt(fields[21], 10, 64)

	var startEpoch int64
	if btime := linuxBootTime(); btime > 0 && startTicks > 0 {
		// Linux USER_HZ is 100 ticks/sec.
		startEpoch = btime + startTicks/100
	}

	cmdBytes, _ := os.ReadFile(base + "/cmdline")
	var argv []string
	for _, part := range strings.Split(string(cmdBytes), "\x00") {
		if part != "" {
			argv = append(argv, part)
		}
	}
	if len(argv) == 0 {
		return nil // kernel thread
	}
	cwd, _ := os.Readlink(base + "/cwd")

	env := map[string]string{}
	if envBytes, err := os.ReadFile(base + "/environ"); err == nil {
		for _, kv := range strings.Split(string(envBytes), "\x00") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				if k == "CURIA_WORKER" || k == "CLAUDE_CODE_SESSION_ID" || k == "CURIA_HOME" || k == "TMPDIR" {
					env[k] = v
				}
			}
		}
	}

	return &procInfo{
		PID:   pid,
		PPID:  ppid,
		PGRP:  pgrp,
		State: state,
		Start: startEpoch,
		RSS:   rssPages * int64(os.Getpagesize()),
		Argv:  argv,
		CWD:   cwd,
		Env:   env,
	}
}

func procTree(rootPID int, snap map[int]*procInfo) []int {
	if _, ok := snap[rootPID]; !ok {
		return nil
	}
	children := map[int][]int{}
	for pid, p := range snap {
		children[p.PPID] = append(children[p.PPID], pid)
	}
	seen := map[int]bool{rootPID: true}
	queue := []int{rootPID}
	out := []int{rootPID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, ch := range children[cur] {
			if !seen[ch] {
				seen[ch] = true
				queue = append(queue, ch)
				out = append(out, ch)
			}
		}
	}
	return out
}

func (m *Manager) liveProtectedPIDs(snap map[int]*procInfo) map[int]bool {
	keep := map[int]bool{}
	// 1. Protect our own complete ancestor chain all the way up to PID 1.
	myPID := os.Getpid()
	keep[myPID] = true
	cur := os.Getppid()
	if p, ok := snap[myPID]; ok && p.PPID > 1 {
		cur = p.PPID
	}
	for i := 0; i < 64 && cur > 1; i++ {
		if keep[cur] {
			break
		}
		keep[cur] = true
		if p, ok := snap[cur]; ok && p.PPID > 1 {
			cur = p.PPID
		} else {
			break
		}
	}
	// 2. Protect live external Claude Code sessions and their full process trees.
	for _, s := range m.claudeSessions() {
		if s.PID > 1 {
			keep[s.PID] = true
			for _, member := range procTree(s.PID, snap) {
				keep[member] = true
			}
		}
	}
	// 3. Protect active tmux pane processes for our configured socket/session.
	cfg := m.cfg()
	sock := m.Tmux.Socket
	if sock == "" {
		sock = cfg.TmuxSocket
	}
	if raw, err := m.Tmux.run(nil, sock, "", "list-panes", "-a", "-F", "#{pane_pid}"); err == nil {
		for _, field := range strings.Fields(raw) {
			if pid, err := strconv.Atoi(field); err == nil && pid > 1 {
				keep[pid] = true
				for _, member := range procTree(pid, snap) {
					keep[member] = true
				}
			}
		}
	}
	return keep
}

func (m *Manager) leftoverRoots(names []string) (sureRoots, maybeRoots []string) {
	workBase := filepath.Join(m.Home, "work")
	realWork, _ := filepath.EvalSymlinks(workBase)
	tmpBases := []string{"/tmp"}
	if td := filepath.Clean(os.TempDir()); td != "" && td != "/tmp" {
		tmpBases = append(tmpBases, td)
	}
	for _, n := range names {
		if n == "" {
			continue
		}
		sureRoots = append(sureRoots, filepath.Join(workBase, n))
		if realWork != "" && realWork != workBase {
			sureRoots = append(sureRoots, filepath.Join(realWork, n))
		}
		for _, tb := range tmpBases {
			sureRoots = append(sureRoots, filepath.Join(tb, "curia-"+n))
			maybeRoots = append(maybeRoots, filepath.Join(tb, n))
		}
	}
	return sureRoots, maybeRoots
}

func pathUnderAny(p string, roots []string) (string, bool) {
	if p == "" {
		return "", false
	}
	for _, r := range roots {
		if p == r || strings.HasPrefix(p, r+"/") {
			return r, true
		}
	}
	return "", false
}

func (m *Manager) scanLeftovers(name, sid string, since int64, snap map[int]*procInfo, containers []dockerContainer, keep map[int]bool, shared bool, former []string) []Leftover {
	names := append([]string{name}, former...)
	nameSet := map[string]bool{}
	for _, n := range names {
		if n != "" {
			nameSet[n] = true
		}
	}
	sureRoots, maybeRoots := m.leftoverRoots(names)
	cfg := m.cfg()

	type match struct {
		why    string
		sure   bool
		shared bool
	}
	found := map[int]match{}

	myPID := os.Getpid()
	for pid, p := range snap {
		if pid == myPID || keep[pid] {
			continue
		}
		var mk *match
		if wEnv := p.Env["CURIA_WORKER"]; wEnv != "" && nameSet[wEnv] {
			// Verify CURIA_HOME matches if set so workers in another CURIA_HOME aren't cross-matched.
			if hEnv := p.Env["CURIA_HOME"]; hEnv == "" || filepath.Clean(hEnv) == filepath.Clean(m.Home) {
				mk = &match{why: "CURIA_WORKER=" + wEnv, sure: true}
			}
		}
		if mk == nil && sid != "" && p.Env["CLAUDE_CODE_SESSION_ID"] == sid {
			mk = &match{why: "CLAUDE_CODE_SESSION_ID", sure: true}
		}
		if mk == nil {
			if r, ok := pathUnderAny(p.CWD, sureRoots); ok {
				mk = &match{why: "cwd " + r, sure: true}
			} else if r, ok := pathUnderAny(p.CWD, maybeRoots); ok {
				mk = &match{why: "cwd " + r, sure: false}
			}
		}
		if mk == nil {
			for _, arg := range p.Argv {
				val := arg
				if strings.HasPrefix(arg, "-") {
					if _, rhs, ok := strings.Cut(arg, "="); ok {
						val = rhs
					}
				}
				if r, ok := pathUnderAny(val, sureRoots); ok {
					mk = &match{why: "arg " + r, sure: true}
					break
				}
				if r, ok := pathUnderAny(val, maybeRoots); ok {
					mk = &match{why: "arg " + r, sure: false}
					break
				}
			}
		}
		if mk == nil && since > 0 && p.Start >= since && p.PPID == 1 && headlessBrowserRE.MatchString(strings.Join(p.Argv, " ")) {
			mk = &match{
				why:  cfg.Tr("孤儿无头浏览器，启动于它在跑期间", "orphan headless browser started while it ran"),
				sure: false,
			}
		}
		if mk == nil {
			continue
		}
		if isSSHMuxProc(p.Argv) {
			if shared {
				found[pid] = match{why: mk.why, sure: false, shared: true}
			}
			continue
		}
		found[pid] = *mk
	}

	var out []Leftover
	for pid, mk := range found {
		if _, parentMatched := found[snap[pid].PPID]; parentMatched {
			continue
		}
		members := procTree(pid, snap)
		var rss int64
		for _, q := range members {
			if mp := snap[q]; mp != nil {
				rss += mp.RSS
			}
		}
		what := util.TruncateRunes(strings.Join(strings.Fields(strings.Join(snap[pid].Argv, " ")), " "), 160)
		out = append(out, Leftover{
			Kind:   "proc",
			ID:     strconv.Itoa(pid),
			PID:    pid,
			What:   what,
			Why:    mk.why,
			Sure:   mk.sure,
			Shared: mk.shared,
			Count:  len(members),
			RSS:    rss,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })

	for _, c := range containers {
		if why := matchContainer(c, names, sureRoots, since, cfg.IsZh()); why != "" {
			out = append(out, Leftover{
				Kind:  "docker",
				ID:    c.ID,
				What:  c.Name,
				Why:   why,
				Sure:  true,
				Count: 1,
			})
		}
	}
	return out
}

type dockerContainer struct {
	ID      string
	Name    string
	Labels  map[string]string
	Mounts  []string
	Created int64
}

func readDockerContainers() []dockerContainer {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	idsOut, err := exec.CommandContext(ctx, "docker", "ps", "-q").Output()
	if err != nil {
		return nil
	}
	ids := strings.Fields(string(idsOut))
	if len(ids) == 0 {
		return nil
	}
	args := append([]string{"inspect"}, ids...)
	inspOut, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		return nil
	}
	var raw []struct {
		ID      string `json:"Id"`
		Name    string `json:"Name"`
		Created string `json:"Created"`
		Config  struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		Mounts []struct {
			Source string `json:"Source"`
		} `json:"Mounts"`
	}
	if json.Unmarshal(inspOut, &raw) != nil {
		return nil
	}
	out := make([]dockerContainer, 0, len(raw))
	for _, c := range raw {
		id := c.ID
		if len(id) > 12 {
			id = id[:12]
		}
		var mounts []string
		for _, m := range c.Mounts {
			if m.Source != "" {
				mounts = append(mounts, m.Source)
			}
		}
		var created int64
		if t, err := time.Parse(time.RFC3339Nano, c.Created); err == nil {
			created = t.Unix()
		}
		out = append(out, dockerContainer{
			ID:      id,
			Name:    strings.TrimPrefix(c.Name, "/"),
			Labels:  c.Config.Labels,
			Mounts:  mounts,
			Created: created,
		})
	}
	return out
}

func matchContainer(c dockerContainer, names, roots []string, since int64, zh bool) string {
	for _, n := range names {
		if n != "" && c.Labels["curia.worker"] == n {
			return "label curia.worker"
		}
	}
	for k, v := range c.Labels {
		if _, ok := pathUnderAny(v, roots); ok {
			return fmt.Sprintf("label %s=%s", k, v)
		}
	}
	for _, src := range c.Mounts {
		if _, ok := pathUnderAny(src, roots); ok {
			if zh {
				return "挂载 " + src
			}
			return "mount " + src
		}
	}
	if since > 0 && c.Created >= since {
		for _, n := range names {
			if n == "" {
				continue
			}
			if c.Name == n || strings.HasPrefix(c.Name, n+"-") || strings.HasPrefix(c.Name, n+"_") ||
				strings.HasPrefix(c.Name, "curia-"+n) || strings.HasSuffix(c.Name, "-"+n) ||
				strings.HasSuffix(c.Name, "_"+n) || c.Labels["com.docker.compose.project"] == n {
				if zh {
					return "名字"
				}
				return "name"
			}
		}
	}
	return ""
}
