package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tui"
	"github.com/curia-work/curia/internal/util"
	"golang.org/x/crypto/ssh"
)

var genericDialogRE = regexp.MustCompile(`(?i)trust this (?:folder|workspace|directory|project)|Do you trust|Enter to confirm|Enter to select|Do you want to`)

const (
	// MaxBriefFileBytes bounds a single --brief-file input (512 KiB).
	MaxBriefFileBytes = 512 * 1024
	// MaxTotalBriefBytes bounds the combined size across repeated --brief-file inputs (1 MiB).
	MaxTotalBriefBytes = 1024 * 1024
	// maxRegistryTaskRunes bounds the inline task summary stored in workers.json.
	maxRegistryTaskRunes = 4000
)

// SpawnOptions configures Manager.Spawn.
type SpawnOptions struct {
	Name       string
	Task       string
	BriefFiles []string
	Dir        string
	Host       string
	Model      string
	Agent      string
	Discuss    bool
	ForWorker  string
	BudgetUSD  float64
	Effort     string
	NoWait     bool
	Memory     string
	Intro      string
	ExtraArgs  []string
	StartWait  *time.Duration // optional override for tests
	SkipPrefly bool           // skip preflight/availability check in specialized daemon/test flows
}

// SpawnResult describes the outcome of Manager.Spawn.
type SpawnResult struct {
	Name          string `json:"name"`
	Agent         string `json:"agent"`
	Model         string `json:"model"`
	Dir           string `json:"dir"`
	Window        string `json:"window"`
	PaneID        string `json:"pane_id,omitempty"`
	Host          string `json:"host,omitempty"`
	Mode          string `json:"mode"`
	StuckOnDialog bool   `json:"stuck_on_dialog,omitempty"`
	DialogTail    string `json:"dialog_tail,omitempty"`
	DialogHint    string `json:"dialog_hint,omitempty"`
	Message       string `json:"message"`
}

// ComposeSpawnTask validates and reads one or more --brief-file paths (each <= MaxBriefFileBytes)
// and composes them with an optional inline task note into (fullTask, summaryTask).
func ComposeSpawnTask(cfg *config.Config, inlineTask string, briefFiles []string) (string, string, error) {
	note := strings.TrimSpace(inlineTask)
	if len(briefFiles) == 0 {
		return note, truncateTaskSummary(note, maxRegistryTaskRunes), nil
	}

	type briefDoc struct {
		base    string
		content string
	}
	docs := make([]briefDoc, 0, len(briefFiles))
	var totalBytes int64
	for _, rawPath := range briefFiles {
		trimmed := strings.TrimSpace(rawPath)
		if trimmed == "" {
			return "", "", wrapErr(ErrInvalidInput, "--brief-file: path must not be empty")
		}
		expanded := expandHomePath(trimmed)
		fi, err := os.Stat(expanded)
		if err != nil {
			if os.IsNotExist(err) {
				return "", "", wrapErr(ErrNotFound, "--brief-file %s: file not found", trimmed)
			}
			return "", "", wrapErr(ErrInvalidInput, "--brief-file %s: %v", trimmed, err)
		}
		if !fi.Mode().IsRegular() {
			return "", "", wrapErr(ErrInvalidInput, "--brief-file %s: not a regular file", trimmed)
		}
		if fi.Size() > MaxBriefFileBytes {
			return "", "", wrapErr(ErrInvalidInput, "--brief-file %s: file too large (%d bytes, max %d bytes)", trimmed, fi.Size(), MaxBriefFileBytes)
		}
		f, err := os.Open(expanded)
		if err != nil {
			return "", "", wrapErr(ErrInvalidInput, "--brief-file %s: %v", trimmed, err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, MaxBriefFileBytes+1))
		_ = f.Close()
		if readErr != nil {
			return "", "", wrapErr(ErrInvalidInput, "--brief-file %s: %v", trimmed, readErr)
		}
		if len(raw) > MaxBriefFileBytes {
			return "", "", wrapErr(ErrInvalidInput, "--brief-file %s: file too large (exceeds %d bytes)", trimmed, MaxBriefFileBytes)
		}
		totalBytes += int64(len(raw))
		if totalBytes > MaxTotalBriefBytes {
			return "", "", wrapErr(ErrInvalidInput, "--brief-file: combined size exceeds %d bytes", MaxTotalBriefBytes)
		}
		content := strings.TrimSpace(string(raw))
		if content == "" {
			return "", "", wrapErr(ErrInvalidInput, "--brief-file %s: file is empty", trimmed)
		}
		docs = append(docs, briefDoc{
			base:    filepath.Base(expanded),
			content: content,
		})
	}

	if len(docs) == 1 && note == "" {
		full := docs[0].content
		return full, truncateTaskSummary(full, maxRegistryTaskRunes), nil
	}

	tr := func(zh, en string) string {
		if cfg != nil {
			return cfg.Tr(zh, en)
		}
		return en
	}

	var parts []string
	if note != "" {
		parts = append(parts, note)
	}
	for i, d := range docs {
		var heading string
		if len(docs) == 1 {
			heading = tr(
				fmt.Sprintf("## 附带任务书：%s", d.base),
				fmt.Sprintf("## Attached Brief: %s", d.base),
			)
		} else {
			heading = tr(
				fmt.Sprintf("## 附带任务书 %d：%s", i+1, d.base),
				fmt.Sprintf("## Attached Brief %d: %s", i+1, d.base),
			)
		}
		parts = append(parts, heading+"\n\n"+d.content)
	}
	full := strings.Join(parts, "\n\n---\n\n")

	summary := full
	if len([]rune(summary)) > maxRegistryTaskRunes {
		if note != "" {
			names := make([]string, 0, len(docs))
			for _, d := range docs {
				names = append(names, d.base)
			}
			summary = truncateTaskSummary(fmt.Sprintf("%s [brief-file: %s]", note, strings.Join(names, ", ")), maxRegistryTaskRunes)
		} else {
			summary = truncateTaskSummary(full, maxRegistryTaskRunes)
		}
	}
	return full, summary, nil
}

func truncateTaskSummary(s string, maxRunes int) string {
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return "…"
	}
	return strings.TrimRight(string(rs[:maxRunes-1]), " \t\n\r") + "…"
}

// Spawn creates and launches a worker (local tmux or remote SSH) using pure Go.
func (m *Manager) Spawn(ctx context.Context, opts SpawnOptions) (*SpawnResult, error) {
	cfg := m.cfg()
	name := strings.TrimSpace(opts.Name)
	if !ValidWorkerName(name) {
		return nil, wrapErr(ErrInvalidInput, "bad worker name %q: use lowercase letters, digits, dashes", name)
	}
	if name == cfg.SecretaryName {
		return nil, wrapErr(ErrInvalidInput, "worker name %q is reserved for the secretary; pick another name", name)
	}
	if aliases := m.RenamedAliases(); aliases[name] != "" {
		return nil, wrapErr(ErrConflict, "%s was %s's name, and %s's process still calls its hooks with it until it is restarted; pick another name", name, aliases[name], aliases[name])
	}
	if err := m.checkBudgetFrozen("spawn " + name); err != nil {
		return nil, err
	}
	task, summaryTask, err := ComposeSpawnTask(cfg, opts.Task, opts.BriefFiles)
	if err != nil {
		return nil, err
	}
	if task == "" {
		return nil, wrapErr(ErrInvalidInput, "empty task: pass the user's words on stdin or via --brief-file")
	}

	var result *SpawnResult
	err = m.withSpawnLock(name, func() error {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		reg, err := m.Registry.Read()
		if err != nil {
			return err
		}
		if old := reg.Workers[name]; old != nil {
			if old.String("status") == "SHELVED" {
				return wrapErr(ErrConflict, "%s is a shelved worker: `curia wake %s` it, or `curia close %s` to forget it", name, name, name)
			}
			if m.workerAlive(old, cfg) {
				return wrapErr(ErrConflict, "worker %s is already running in window %s", name, old.String("window"))
			}
		}
		if opts.ForWorker != "" {
			if _, ok := reg.Workers[opts.ForWorker]; !ok {
				return wrapErr(ErrNotFound, "--for %s: no such worker", opts.ForWorker)
			}
		}
		var spawnErr error
		result, spawnErr = m.spawnLocked(ctx, cfg, name, task, summaryTask, opts)
		return spawnErr
	})
	return result, err
}

func (m *Manager) resolveSpawnAgentAndModel(cfg *config.Config, opts SpawnOptions) (agents.Agent, string, error) {
	chosen := strings.ToLower(strings.TrimSpace(opts.Agent))
	if chosen == "" && cfg.Raw != nil {
		if s, ok := cfg.Raw["spawn_agent"].(string); ok && strings.TrimSpace(s) != "" {
			chosen = strings.ToLower(strings.TrimSpace(s))
		}
	}
	if chosen == "" {
		chosen = "claude"
	}

	ag, ok := m.Agents.Get(chosen)
	if !ok {
		return nil, "", wrapErr(ErrInvalidInput, "unknown agent %q (registered: %s)", chosen, strings.Join(m.Agents.IDs(), ", "))
	}

	// Allow `--model agent:model` or external plugin model matching via RouteModel.
	model := strings.TrimSpace(opts.Model)
	if model != "" && opts.Agent == "" {
		routedAg, routedModel, rerr := m.Agents.RouteModel(map[string]any{"agent": ag.Spec().ID}, model, cfg)
		if rerr != nil {
			return nil, "", wrapErr(ErrInvalidInput, "%v", rerr)
		}
		ag = routedAg
		model = routedModel
	}

	if model == "" {
		if opts.Agent == "" && cfg.Raw != nil {
			if sm, ok := cfg.Raw["spawn_model"].(string); ok && strings.TrimSpace(sm) != "" {
				model = strings.TrimSpace(sm)
			}
		}
	}
	if model == "" {
		model = ag.DefaultModel(cfg)
	}
	if model == "" {
		model = "default"
	}
	return ag, model, nil
}

func (m *Manager) spawnLocked(ctx context.Context, cfg *config.Config, name, task, summaryTask string, opts SpawnOptions) (*SpawnResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ag, model, err := m.resolveSpawnAgentAndModel(cfg, opts)
	if err != nil {
		return nil, err
	}

	if opts.BudgetUSD < 0 {
		return nil, wrapErr(ErrInvalidInput, "--budget must be above 0")
	}
	if opts.BudgetUSD > 0 && ag.Spec().External {
		return nil, wrapErr(ErrInvalidInput, "--budget: only for Claude Code workers (curia can't see what a %s agent spends), and above 0", ag.Spec().Label)
	}
	if opts.Effort != "" && ag.Spec().External {
		return nil, wrapErr(ErrInvalidInput, "--effort: only for Claude Code workers, not %s", ag.Spec().Label)
	}

	isRemote := strings.TrimSpace(opts.Host) != ""
	var (
		hc       RemoteHostConfig
		sshCli   *ssh.Client
		sshClose func() error
	)
	if isRemote {
		hc, err = ResolveRemoteHost(opts.Host, cfg)
		if err != nil {
			return nil, wrapErr(ErrInvalidInput, "--host %q: %v", opts.Host, err)
		}
		dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		sshCli, sshClose, err = m.dialRemote(dialCtx, hc)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("connect remote host %s: %w", hc.Target, err)
		}
		defer sshClose()
	} else if !opts.SkipPrefly {
		rt := m.runtimeCtxFor(cfg)
		avail := ag.Available(rt, cfg)
		if !avail.OK {
			return nil, wrapErr(ErrPrecondition, "spawn --agent %s: %s workers are not available here — %s.", ag.Spec().ID, ag.Spec().Label, avail.Reason)
		}
		if opts.ForWorker == "" {
			if err := ag.CheckRoom(rt, cfg, "spawn "+name, name); err != nil {
				return nil, wrapErr(ErrPrecondition, "%v", err)
			}
		}
		pre := ag.Preflight(rt, cfg, model)
		if !pre.OK {
			return nil, wrapErr(ErrInvalidInput, "%s", pre.Error)
		}
		if pre.ResolvedModel != "" {
			model = pre.ResolvedModel
		}
	}

	// Resolve working directory.
	var project string
	if isRemote {
		opCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if strings.TrimSpace(opts.Dir) != "" {
			project = strings.TrimSpace(opts.Dir)
			if !remoteDirExists(opCtx, sshCli, project) {
				return nil, wrapErr(ErrNotFound, "--dir %s: no such directory on %s. Create it first, or leave --dir out.", project, hc.Target)
			}
		} else {
			rHome, err := remoteHomeDir(opCtx, sshCli)
			if err != nil {
				return nil, err
			}
			rpaths := makeRemoteWorkerPaths(rHome, name)
			if err := remoteEnsureDir(opCtx, sshCli, rpaths.WorkDir, "0700"); err != nil {
				return nil, err
			}
			project = rpaths.WorkDir
		}
	} else if strings.TrimSpace(opts.Dir) != "" {
		expanded := expandHomePath(strings.TrimSpace(opts.Dir))
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return nil, wrapErr(ErrInvalidInput, "--dir %s: %v", opts.Dir, err)
		}
		fi, err := os.Stat(abs)
		if err != nil || !fi.IsDir() {
			return nil, wrapErr(ErrNotFound, "--dir %s: no such directory. Create it first, or leave --dir out for a directory of its own (%s)",
				abs, filepath.Join(m.Home, "work", name))
		}
		project = abs
	} else {
		workDir := filepath.Join(m.Home, "work", name)
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			return nil, err
		}
		if abs, err := filepath.Abs(workDir); err == nil {
			project = abs
		} else {
			project = workDir
		}
	}

	// Build initial.md text (task stays off process argv!).
	var initial string
	mode := "task"
	if opts.Discuss {
		mode = "discuss"
		initial = cfg.Tr(
			fmt.Sprintf("用户想跟你讨论，秘书转来的原话：\n\n%s\n\n这是讨论模式：用户现在就在看你这个窗口，直接跟用户对话。规则见系统提示里的「讨论模式」。\n", task),
			fmt.Sprintf("The user wants to talk this over with you; the secretary passes on their words:\n\n%s\n\nThis is discussion mode: the user is looking at this window now; talk to them directly. The rules are under \"Discussion mode\" in your system prompt.\n", task),
		)
	} else if opts.ForWorker != "" {
		initial = cfg.Tr(
			fmt.Sprintf("worker %s 委托给你的任务（它写的任务书原文）：\n\n%s\n", opts.ForWorker, task),
			fmt.Sprintf("A task delegated to you by worker %s (its brief as written):\n\n%s\n", opts.ForWorker, task),
		)
	} else {
		intro := opts.Intro
		if intro == "" {
			intro = cfg.Tr("秘书派给你的任务（用户原话）：\n\n", "A task from the secretary (the user's own words):\n\n")
		}
		initial = intro + task + "\n"
	}

	workerEntry := registry.Worker{
		"name":           name,
		"window":         nil,
		"dir":            project,
		"model":          model,
		"task":           summaryTask,
		"agent":          ag.Spec().ID,
		"delegated_by":   nil,
		"memory":         nil,
		"mode":           mode,
		"status":         "STARTING",
		"started_at":     m.nowISO(),
		"last_report_at": nil,
		"last_summary":   "",
		"pending_ask":    nil,
		"session":        nil,
		"archived":       nil,
	}
	if opts.ForWorker != "" {
		workerEntry["delegated_by"] = opts.ForWorker
	}
	if opts.Memory != "" {
		workerEntry["memory"] = opts.Memory
	}
	if opts.BudgetUSD > 0 {
		workerEntry["budget_usd"] = opts.BudgetUSD
	}
	if opts.Model != "" && !ag.Spec().External {
		workerEntry["model_pinned"] = true
	}
	if opts.Effort != "" {
		workerEntry["effort"] = opts.Effort
	}
	if isRemote {
		workerEntry["host"] = hc.Target
		workerEntry["remote_session"] = hc.TmuxSession
		if hc.Alias != "" && hc.Alias != hc.Target {
			workerEntry["host_alias"] = hc.Alias
		}
		if len(hc.Env) > 0 {
			workerEntry["host_env"] = hc.Env
		}
	}

	delegated := opts.ForWorker != "" || !isClaudeModel(model)
	staged := false
	committed := false
	var (
		windowID string
		paneID   string
		tmuxSock = m.Tmux.Socket
		tmuxSess = m.Tmux.Session
	)
	if tmuxSock == "" {
		tmuxSock = cfg.TmuxSocket
	}
	if tmuxSess == "" {
		tmuxSess = cfg.TmuxSession
	}
	if !isRemote {
		if tmuxSock != "" {
			workerEntry["tmux_socket"] = tmuxSock
		}
		if tmuxSess != "" {
			workerEntry["tmux_session"] = tmuxSess
		}
	}

	cleanupOnError := func() {
		if committed {
			return
		}
		if windowID != "" {
			if isRemote {
				opCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_, _ = runSSHCommand(opCtx, sshCli, fmt.Sprintf("tmux kill-window -t %s 2>/dev/null || true", agents.ShellQuote(windowID)), "")
				cancel()
			} else {
				_ = m.Tmux.KillWindow(tmuxSock, tmuxSess, windowID)
			}
		}
		if staged {
			m.clearSpawningWorker(name)
		}
		if opts.BudgetUSD > 0 {
			m.setWorkerBudgetMarker(name, 0)
		}
	}

	var cmdSpec agents.CommandSpec
	rt := m.runtimeCtxFor(cfg)

	if isRemote {
		opCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
		bridgeTok, err := m.ensureBridgeToken(name, true)
		if err != nil {
			cleanupOnError()
			return nil, err
		}
		rpaths, err := m.deployRemoteWorkerFiles(opCtx, sshCli, name, initial, ag, cfg)
		if err != nil {
			cleanupOnError()
			return nil, err
		}
		if rpaths.CuriaBin != "" {
			workerEntry["remote_curia_bin"] = rpaths.CuriaBin
		}
		wDir, err := m.prepareWorker(name, cfg, initial, project, true, ag, opts.Memory, mode, delegated, agents.ShellQuote(rpaths.CuriaBin), true)
		if err != nil {
			cleanupOnError()
			return nil, err
		}
		_ = m.writeWorkerFile(name, "task.md", []byte(task+"\n"), 0o644)
		m.setEffortFile(name, opts.Effort)

		cmdSpec, err = ag.BuildCommand(rt, agents.LaunchRequest{
			WorkerName:    name,
			WorkerDir:     wDir,
			WorkDir:       project,
			CuriaHome:     m.Home,
			CuriaBin:      m.CuriaBin,
			Model:         model,
			IncludePrompt: true,
			Effort:        opts.Effort,
			ExtraArgs:     opts.ExtraArgs,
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
			cleanupOnError()
			return nil, err
		}
		if err := m.stageSpawningWorker(name, workerEntry); err == nil {
			staged = true
		}
		if err := m.ensureRemoteBridgeReady(opCtx, sshCli, name, hc, bridgeTok, rpaths, cfg); err != nil {
			cleanupOnError()
			return nil, err
		}
		windowID, err = remoteSpawnTmuxWindow(opCtx, sshCli, hc.TmuxSession, name, project, cmdSpec.SpawnCommand, cmdSpec.Env)
		if err != nil {
			cleanupOnError()
			return nil, err
		}
		workerEntry["window"] = windowID
		if staged {
			_ = m.updateSpawningWindow(name, windowID, "")
		}
	} else {
		wDir, err := m.prepareWorker(name, cfg, initial, project, true, ag, opts.Memory, mode, delegated, "", false)
		if err != nil {
			cleanupOnError()
			return nil, err
		}
		_ = m.writeWorkerFile(name, "task.md", []byte(task+"\n"), 0o644)
		m.setEffortFile(name, opts.Effort)

		cmdSpec, err = ag.BuildCommand(rt, agents.LaunchRequest{
			WorkerName:    name,
			WorkerDir:     wDir,
			WorkDir:       project,
			CuriaHome:     m.Home,
			CuriaBin:      m.CuriaBin,
			Model:         model,
			IncludePrompt: true,
			Effort:        opts.Effort,
			ExtraArgs:     opts.ExtraArgs,
			Config:        cfg,
		})
		if err != nil {
			cleanupOnError()
			return nil, err
		}
		if err := m.stageSpawningWorker(name, workerEntry); err == nil {
			staged = true
		}
		windowID, paneID, err = m.Tmux.NewWindow(tmuxSock, tmuxSess, name, project, cmdSpec.SpawnCommand)
		if err != nil {
			cleanupOnError()
			return nil, err
		}
		workerEntry["window"] = windowID
		if paneID != "" {
			workerEntry["pane_id"] = paneID
		}
		if staged {
			_ = m.updateSpawningWindow(name, windowID, paneID)
		}
	}

	if opts.BudgetUSD > 0 {
		m.setWorkerBudgetMarker(name, opts.BudgetUSD)
	}
	_ = m.AppendLog(name, "task", summaryTask)

	// Wait for startup dialogs unless --no-wait.
	var (
		stuck      bool
		dialogTail string
		dialogHint string
	)
	if !opts.NoWait {
		waitDur := time.Duration(ag.Spec().StartWaitSec) * time.Second
		if opts.StartWait != nil {
			waitDur = *opts.StartWait
		}
		var dialogErr error
		stuck, dialogTail, dialogHint, dialogErr = m.waitForStartup(ctx, name, windowID, paneID, ag, waitDur, isRemote, sshCli, tmuxSock, tmuxSess)
		if dialogErr != nil {
			cleanupOnError()
			return nil, dialogErr
		}
	}

	if err := m.commitSpawningWorker(name, workerEntry, opts.ForWorker == "", staged); err != nil {
		cleanupOnError()
		return nil, err
	}
	committed = true
	staged = false

	if isRemote {
		m.OpenRemoteViewTab(name, workerEntry, cfg, opts.Discuss)
	} else {
		m.arrangeLocalWorkerSidebar(cfg)
		if opts.Discuss {
			_ = m.Tmux.SelectWindow(tmuxSock, windowID)
			if paneID != "" {
				_ = m.Tmux.SelectPane(tmuxSock, paneID)
			}
		}
	}

	verb := "spawned"
	if opts.Discuss {
		verb = "discussion window opened and switched to"
	}
	hostTag := ""
	if isRemote {
		hostTag = fmt.Sprintf(" on [%s]", hc.Target)
	}
	msg := fmt.Sprintf("%s %s (%s)%s in window %s, dir %s", verb, name, model, hostTag, windowID, project)
	if stuck {
		extra := ""
		if dialogHint != "" {
			extra = "\n" + dialogHint
		}
		msg = fmt.Sprintf("%s started in %s, but it is STUCK ON A DIALOG — tell the user to switch to window '%s' and answer it:\n%s%s",
			name, windowID, name, dialogTail, extra)
	}
	return &SpawnResult{
		Name:          name,
		Agent:         ag.Spec().ID,
		Model:         model,
		Dir:           project,
		Window:        windowID,
		PaneID:        paneID,
		Host:          hc.Target,
		Mode:          mode,
		StuckOnDialog: stuck,
		DialogTail:    dialogTail,
		DialogHint:    dialogHint,
		Message:       msg,
	}, nil
}

func (m *Manager) prepareWorker(name string, cfg *config.Config, initial, cwd string, freshLog bool, ag agents.Agent, memory, mode string, delegated bool, curiaCmd string, isRemote bool) (string, error) {
	m.SettleRename(name)
	if freshLog {
		lp := m.logPath(name)
		if _, err := os.Stat(lp); err == nil {
			putAside(lp)
		}
	}
	wDir := m.workerDir(name)
	if err := os.MkdirAll(wDir, 0o755); err != nil {
		return "", err
	}
	for _, mark := range []string{"reported", "finish", AfterReport, "waiting-permission", "busy", "stop-nag-count", "steps.json"} {
		m.removeWorkerFile(name, mark)
	}

	promptText := m.renderWorkerPrompt(name, cfg, ag, delegated, curiaCmd)
	if err := m.writeWorkerFile(name, "mode", []byte(mode), 0o644); err != nil {
		return "", err
	}
	if err := m.writeWorkerFile(name, "prompt.md", []byte(promptText), 0o644); err != nil {
		return "", err
	}
	if err := m.writeWorkerFile(name, "initial.md", []byte(initial), 0o600); err != nil {
		return "", err
	}

	if ag.Spec().External {
		// External workers transition STARTING -> PROGRESS via agent-prompt / MarkWorkerStarted.
		m.removeWorkerFile(name, StartingMarker)
		if !isRemote {
			_, _ = ag.InstallHooks(m.runtimeCtxFor(cfg), agents.HookInstallOptions{
				CuriaBin:  m.CuriaBin,
				CuriaHome: m.Home,
			})
		}
		return wDir, nil
	}

	// PR #7 invariant: Claude Code workers create `starting` marker so the first
	// non-report tool triggers worker-permission-done -> MarkWorkerStarted (STARTING -> PROGRESS).
	if err := m.writeWorkerFile(name, StartingMarker, []byte(m.nowISO()), 0o644); err != nil {
		return "", err
	}

	claudeAg, ok := ag.(*agents.ClaudeAgent)
	if !ok {
		claudeAg = agents.NewClaudeAgent()
	}
	settingsMap := claudeAg.BuildWorkerSettings(agents.ClaudeWorkerSettingsOptions{
		WorkerName:          name,
		WorkerDir:           wDir,
		CuriaHome:           m.Home,
		CuriaBin:            m.CuriaBin,
		AutoMemoryDirectory: memory,
	})
	b, err := json.MarshalIndent(settingsMap, "", "  ")
	if err != nil {
		return "", err
	}
	if err := m.writeWorkerFile(name, "settings.json", append(b, '\n'), 0o600); err != nil {
		return "", err
	}
	return wDir, nil
}

func (m *Manager) setEffortFile(name, effort string) {
	if strings.TrimSpace(effort) != "" {
		_ = m.writeWorkerFile(name, "effort", []byte(strings.TrimSpace(effort)+"\n"), 0o644)
	} else {
		m.removeWorkerFile(name, "effort")
	}
}

func (m *Manager) setWorkerBudgetMarker(name string, usd float64) {
	if usd > 0 {
		_ = m.writeWorkerFile(name, "budget_usd", []byte(fmt.Sprintf("%g\n", usd)), 0o644)
	} else {
		m.removeWorkerFile(name, "budget_usd")
	}
}

func (m *Manager) stageSpawningWorker(name string, entry registry.Worker) error {
	cp := registry.Worker{}
	for k, v := range entry {
		cp[k] = v
	}
	cp["_spawn_pid"] = os.Getpid()
	return m.Registry.Update(func(_ *registry.Registry) error {
		return m.Registry.WriteSpawningLocked(name, cp)
	})
}

func (m *Manager) updateSpawningWindow(name, windowID, paneID string) error {
	return m.Registry.Update(func(_ *registry.Registry) error {
		staged := m.Registry.ReadSpawning(name)
		if staged == nil {
			return nil
		}
		staged["window"] = windowID
		if paneID != "" {
			staged["pane_id"] = paneID
		}
		return m.Registry.WriteSpawningLocked(name, staged)
	})
}

func (m *Manager) clearSpawningWorker(name string) {
	m.removeWorkerFile(name, "spawning.json")
}

func (m *Manager) commitSpawningWorker(name string, baseEntry registry.Worker, setFocus bool, useStaged bool) error {
	return m.Registry.UpdateAfter(func(reg *registry.Registry) error {
		if existing := reg.Workers[name]; existing != nil && existing.String("status") != "SHELVED" {
			return wrapErr(ErrConflict, "worker %s was registered concurrently while starting", name)
		}
		final := registry.Worker{}
		for k, v := range baseEntry {
			final[k] = v
		}
		if useStaged {
			if staged := m.Registry.ReadSpawning(name); staged != nil {
				for k, v := range staged {
					if k == "_spawn_pid" {
						continue
					}
					// Preserve hook updates (e.g. session ID or STARTING -> PROGRESS transition).
					if k == "status" && final.String("status") == "STARTING" && util.StrVal(v) != "" {
						final[k] = v
					} else if k == "session" && util.StrVal(v) != "" {
						final[k] = v
					} else if k == "last_report_at" && v != nil {
						final[k] = v
					} else if k == "last_summary" && util.StrVal(v) != "" {
						final[k] = v
					} else if k == "pending_ask" && v != nil {
						final[k] = v
					}
				}
			}
		}
		reg.Workers[name] = final
		if setFocus {
			reg.Focus = name
		}
		return nil
	}, func() {
		// Remove spawning.json ONLY AFTER registry.json has been atomically written (still under registry.lock).
		m.removeWorkerFile(name, "spawning.json")
	})
}

func (m *Manager) waitForStartup(ctx context.Context, name, windowID, paneID string, ag agents.Agent, waitDur time.Duration, isRemote bool, sshCli *ssh.Client, tmuxSock, tmuxSess string) (stuck bool, tail, hint string, err error) {
	if waitDur <= 0 {
		return false, "", "", nil
	}
	target := paneID
	if target == "" {
		target = windowID
	}
	initW, _ := m.Registry.Lookup(name, true)
	initSession := ""
	initStatus := "STARTING"
	expectedDir := ""
	if initW != nil {
		initSession = initW.String("session")
		expectedDir = initW.String("dir")
		if st := initW.String("status"); st != "" {
			initStatus = st
		}
	}

	started := m.Now()
	deadline := started.Add(waitDur)
	upAfter := time.Duration(ag.Spec().UpAfterSec) * time.Second
	if upAfter <= 0 {
		upAfter = 2 * time.Second
	}
	answeredKinds := map[string]bool{}
	needVerify := false
	pollInterval := 250 * time.Millisecond
	if waitDur < pollInterval {
		pollInterval = waitDur
	}

	for {
		if err := ctx.Err(); err != nil {
			return false, "", "", err
		}
		rem := deadline.Sub(m.Now())
		if rem <= 0 && !needVerify {
			return false, "", "", nil
		}
		sleepFor := pollInterval
		if rem > 0 && rem < sleepFor {
			sleepFor = rem
		} else if rem <= 0 {
			sleepFor = 250 * time.Millisecond
		}
		m.Sleep(sleepFor)

		var screen string
		var alive bool
		if isRemote {
			opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			out, capErr := runSSHCommand(opCtx, sshCli, fmt.Sprintf("tmux capture-pane -p -J -t %s 2>/dev/null", agents.ShellQuote(windowID)), "")
			cancel()
			screen = out
			alive = capErr == nil
		} else {
			out, capErr := m.Tmux.CapturePane(tmuxSock, target, 0, false)
			screen = out
			alive = capErr == nil || m.Tmux.AliveWindows(tmuxSock, tmuxSess)[windowID]
		}
		if !alive {
			w, _ := m.Registry.Lookup(name, true)
			if w == nil || terminalTypes[w.String("status")] {
				return false, "", "", nil
			}
			return false, "", "", wrapErr(ErrPrecondition, "worker %s: %s exited right away", name, windowID)
		}

		// Fast path: check if hook already confirmed session or transitioned STARTING -> PROGRESS.
		if w, _ := m.Registry.Lookup(name, true); w != nil {
			curSess := w.String("session")
			curStatus := w.String("status")
			if (curSess != "" && curSess != initSession) || (initStatus == "STARTING" && curStatus != "" && curStatus != "STARTING") {
				return false, "", "", nil
			}
		}

		action := ag.EvaluateDialog(screen)
		if action.Kind != "" && action.Kind != "none" {
			allowAuto := action.AutoAnswer && len(action.Keys) > 0 && !answeredKinds[action.Kind]
			if allowAuto && action.Kind == "trust" {
				ok, rejectHint := verifyStartupTrustDialog(screen, ag.Spec().ID, expectedDir, isRemote)
				if !ok {
					allowAuto = false
					action.Hint = rejectHint
				}
			}
			if allowAuto {
				answeredKinds[action.Kind] = true
				if isRemote {
					opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					quoted := make([]string, len(action.Keys))
					for i, k := range action.Keys {
						quoted[i] = agents.ShellQuote(k)
					}
					_, _ = runSSHCommand(opCtx, sshCli, fmt.Sprintf("tmux send-keys -t %s %s", agents.ShellQuote(windowID), strings.Join(quoted, " ")), "")
					cancel()
				} else {
					_ = m.Tmux.SendKeys(tmuxSock, target, action.Keys...)
				}
				needVerify = true
				continue
			}
			return true, screenTail(screen, 1200), action.Hint, nil
		}
		needVerify = false

		if genericDialogRE.MatchString(screen) && !ag.ScreenUp(screen) {
			return true, screenTail(screen, 1200), "", nil
		}

		if m.Now().Sub(started) >= upAfter && ag.ScreenUp(screen) {
			return false, "", "", nil
		}
	}
}

// verifyStartupTrustDialog strictly verifies that a workspace-trust dialog detected
// during spawn or wake displays an explicit path inside the modal dialog itself
// (never historical scrollback) that 100% matches expectedDir after normalization
// and does not have "No" selected.
func verifyStartupTrustDialog(screen, agent, expectedDir string, isRemote bool) (bool, string) {
	proj := tui.NewProjector()
	state := proj.Project(screen, agent)
	dlg := state.PromptDialog
	if dlg == nil || !tui.IsWorkspaceTrustDialog(dlg) {
		return false, fmt.Sprintf("workspace trust modal could not be verified for registered dir %q; refusing auto-confirm", expectedDir)
	}
	trustPath := tui.ExtractDialogTrustPath(dlg)
	if !tui.ExactWorkspaceTrustPathMatch(trustPath, expectedDir, isRemote) {
		return false, fmt.Sprintf("workspace trust path %q did not exactly match registered dir %q; refusing auto-confirm", trustPath, expectedDir)
	}
	if _, ok := tui.TrustConfirmKeys(agent, dlg, screen); !ok {
		return false, fmt.Sprintf("workspace trust dialog has unsafe selection (path=%q); refusing auto-confirm", trustPath)
	}
	return true, ""
}

func screenTail(screen string, maxChars int) string {
	var nonEmpty []string
	for _, l := range util.SplitLines(screen) {
		if strings.TrimSpace(l) != "" {
			nonEmpty = append(nonEmpty, strings.TrimRight(l, " \t"))
		}
	}
	joined := strings.Join(nonEmpty, "\n")
	if len(joined) > maxChars {
		return joined[len(joined)-maxChars:]
	}
	return joined
}

func expandHomePath(p string) string {
	if p == "~" {
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}
