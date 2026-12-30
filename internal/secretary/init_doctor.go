package secretary

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/daemon"
	"github.com/curia-work/curia/internal/plugins"
	"github.com/curia-work/curia/internal/util"
	"github.com/curia-work/curia/prompts"
)

const initStateFile = "init-state.json"

type trustCLISpec struct {
	Name  string
	Label string
}

var workspaceTrustCLIs = []trustCLISpec{
	{Name: "agy", Label: "Antigravity CLI (agy)"},
	{Name: "claude", Label: "Claude Code (claude)"},
	{Name: "codex", Label: "OpenAI Codex (codex)"},
	{Name: "cursor", Label: "Cursor Agent (agent)"},
}

// InitOptions configures `curia init` / `curia setup` / `curia install`.
type InitOptions struct {
	NonInteractive bool
	SkipTrust      bool
	CLIs           []string
	JSON           bool
	In             io.Reader
	IsTTY          *bool
}

// InitResult is the structured JSON output of `curia init`.
type InitResult struct {
	OK             bool              `json:"ok"`
	Home           string            `json:"home"`
	ConfigPath     string            `json:"config_path"`
	ConfigCreated  bool              `json:"config_created"`
	WorkDir        string            `json:"work_dir"`
	WorkDirCreated bool              `json:"work_dir_created"`
	Interactive    bool              `json:"interactive"`
	InstalledCLIs  []string          `json:"installed_clis"`
	LaunchedCLIs   []string          `json:"launched_clis"`
	ConfirmedCLIs  []string          `json:"confirmed_clis"`
	TrustedCLIs    []string          `json:"trusted_clis"`
	SkippedCLIs    []string          `json:"skipped_clis"`
	ManualCommands map[string]string `json:"manual_commands"`
}

type initStateRecord struct {
	WorkDir       string                      `json:"work_dir"`
	InitializedAt string                      `json:"initialized_at"`
	UpdatedAt     string                      `json:"updated_at"`
	TrustedCLIs   map[string]trustedCLIRecord `json:"trusted_clis"`
}

type trustedCLIRecord struct {
	At      string `json:"at"`
	WorkDir string `json:"work_dir"`
}

// WorkRoot returns the workspace parent directory (`<home>/work` or config `work_dir`).
func (c *Controller) WorkRoot() string {
	cfg := c.cfg()
	if cfg.Raw != nil {
		if s, ok := cfg.Raw["work_dir"].(string); ok && strings.TrimSpace(s) != "" {
			p := strings.TrimSpace(s)
			if strings.HasPrefix(p, "~/") {
				if h := c.userHomeDir(); h != "" {
					p = filepath.Join(h, p[2:])
				}
			}
			return p
		}
	}
	return filepath.Join(c.Home, "work")
}

func (c *Controller) readInitState() initStateRecord {
	var rec initStateRecord
	if b, err := os.ReadFile(filepath.Join(c.Home, initStateFile)); err == nil {
		_ = json.Unmarshal(b, &rec)
	}
	if rec.TrustedCLIs == nil {
		rec.TrustedCLIs = map[string]trustedCLIRecord{}
	}
	return rec
}

func (c *Controller) writeInitState(rec initStateRecord) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return util.AtomicWriteFile(filepath.Join(c.Home, initStateFile), append(b, '\n'), 0o600, 0o700)
}

func trustedCLIMatchesWorkDir(rec initStateRecord, cliName, workDir string) bool {
	ent, ok := rec.TrustedCLIs[cliName]
	if !ok || ent.WorkDir == "" {
		return false
	}
	return sameResolvedPath(ent.WorkDir, workDir)
}

func manualTrustCommand(cliName, workDir string) string {
	qDir := agents.ShellQuote(workDir)
	switch cliName {
	case "cursor":
		return fmt.Sprintf("cd %s && agent", qDir)
	default:
		return fmt.Sprintf("cd %s && %s", qDir, cliName)
	}
}

func cliBinaryName(cliName string) string {
	if cliName == "cursor" {
		return "agent"
	}
	return cliName
}

func isStdinTTY() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// Init executes `curia init` / `setup` / `install`. Strictly never edits third-party CLI trust files.
func (c *Controller) Init(opts InitOptions) (*InitResult, error) {
	if err := os.MkdirAll(c.Home, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(c.Home, 0o700)
	cfgPath := filepath.Join(c.Home, "config.json")
	cfgExisted := fileExists(cfgPath)
	if !cfgExisted {
		defCfg := map[string]any{
			"language":        "zh",
			"secretary_agent": "claude",
			"tmux_session":    "curia",
		}
		b, _ := json.MarshalIndent(defCfg, "", "  ")
		if err := util.AtomicWriteFile(cfgPath, append(b, '\n'), 0o600, 0o700); err != nil {
			return nil, err
		}
	}
	cfg := c.cfg()

	wdirRaw := c.WorkRoot()
	workExisted := false
	if st, err := os.Stat(wdirRaw); err == nil {
		workExisted = true
		if !st.IsDir() {
			return nil, fmt.Errorf("%s", cfg.Tr(
				fmt.Sprintf("工作区父目录路径已被非目录文件占用：%s", wdirRaw),
				fmt.Sprintf("workspace parent path exists and is not a directory: %s", wdirRaw),
			))
		}
	}
	if err := os.MkdirAll(wdirRaw, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(wdirRaw, 0o700)
	workDir := wdirRaw
	if r, err := filepath.EvalSymlinks(wdirRaw); err == nil {
		workDir = r
	} else if abs, err := filepath.Abs(wdirRaw); err == nil {
		workDir = abs
	}
	if !dirWritable(workDir) {
		return nil, fmt.Errorf("%s", cfg.Tr(
			fmt.Sprintf("工作区父目录不可写：%s", workDir),
			fmt.Sprintf("workspace parent directory is not writable: %s", workDir),
		))
	}

	onlySet := map[string]bool{}
	for _, cl := range opts.CLIs {
		onlySet[strings.ToLower(strings.TrimSpace(cl))] = true
	}

	type cliInfo struct {
		name      string
		label     string
		installed bool
		path      string
	}
	var infos []cliInfo
	var installed []cliInfo
	for _, spec := range workspaceTrustCLIs {
		if len(onlySet) > 0 && !onlySet[spec.Name] {
			continue
		}
		p, err := c.lookPath(cliBinaryName(spec.Name))
		ci := cliInfo{name: spec.Name, label: spec.Label, installed: err == nil && p != "", path: p}
		infos = append(infos, ci)
		if ci.installed {
			installed = append(installed, ci)
		}
	}

	tty := isStdinTTY()
	if opts.IsTTY != nil {
		tty = *opts.IsTTY
	}
	interactive := !opts.NonInteractive && !opts.JSON && tty

	prevState := c.readInitState()
	trustedCLIs := map[string]trustedCLIRecord{}
	for k, v := range prevState.TrustedCLIs {
		trustedCLIs[k] = v
	}
	manualCmds := map[string]string{}
	installedNames := make([]string, 0, len(installed))
	for _, ci := range installed {
		installedNames = append(installedNames, ci.name)
		manualCmds[ci.name] = manualTrustCommand(ci.name, workDir)
	}

	launched := []string{}
	confirmed := []string{}
	skipped := []string{}

	if !opts.JSON {
		fmt.Fprintln(c.out(), cfg.Tr(fmt.Sprintf("已初始化 curia 状态目录：%s", c.Home), fmt.Sprintf("Initialized curia state home: %s", c.Home)))
		cSuffix := cfg.Tr("（已创建）", " (created)")
		if cfgExisted {
			cSuffix = cfg.Tr("（已存在）", " (existing)")
		}
		fmt.Fprintf(c.out(), "  [ok] %s: %s%s\n", cfg.Tr("配置文件", "config"), cfgPath, cSuffix)
		wSuffix := cfg.Tr("（已创建）", " (created)")
		if workExisted {
			wSuffix = cfg.Tr("（已存在）", " (existing)")
		}
		fmt.Fprintf(c.out(), "  [ok] %s: %s%s\n", cfg.Tr("工作区父目录", "workspace parent dir"), workDir, wSuffix)
	}

	switch {
	case opts.SkipTrust:
		for _, ci := range installed {
			skipped = append(skipped, ci.name)
		}
		if !opts.JSON && len(installed) > 0 {
			fmt.Fprintln(c.out(), cfg.Tr(
				"\n已跳过工作区信任引导（--skip-trust）。后续可手动执行以下一次性命令：",
				"\nSkipped workspace trust onboarding (--skip-trust). Run each one-time command below later:",
			))
			for _, ci := range installed {
				fmt.Fprintf(c.out(), "  %s\n", manualCmds[ci.name])
			}
		}
	case len(installed) == 0:
		if !opts.JSON {
			fmt.Fprintln(c.out(), cfg.Tr(
				"\n未在 PATH 中检测到可引导信任的 CLI；安装后可重新执行 `curia init`。",
				"\nNo supported workspace-trust CLI found on PATH; re-run `curia init` after installing one.",
			))
		}
	case interactive:
		in := opts.In
		if in == nil {
			in = os.Stdin
		}
		reader := bufio.NewReader(in)
		fmt.Fprintln(c.out(), cfg.Tr(
			fmt.Sprintf("\n一次性父目录信任引导（%s）：curia 不会暗改任何第三方 CLI 的信任配置文件，请由你亲自在官方界面中确认。", workDir),
			fmt.Sprintf("\nOne-time parent workspace trust onboarding (%s): curia never modifies third-party CLI trust files on your behalf.", workDir),
		))
		for _, ci := range installed {
			already := trustedCLIMatchesWorkDir(prevState, ci.name, workDir)
			defYes := !already
			prompt := cfg.Tr(
				fmt.Sprintf("  现在在 `%s` 中启动一次 %s 以完成一次性目录信任吗？[Y/n]: ", workDir, ci.label),
				fmt.Sprintf("  Launch %s in `%s` now to complete one-time workspace trust? [Y/n]: ", ci.label, workDir),
			)
			if already {
				prompt = cfg.Tr(
					fmt.Sprintf("  %s 已记录完成过 `%s` 的信任引导，是否重新确认？[y/N]: ", ci.label, workDir),
					fmt.Sprintf("  %s is already recorded as trusted for `%s`. Re-run? [y/N]: ", ci.label, workDir),
				)
			}
			if !promptYesNo(c.out(), reader, prompt, defYes) {
				skipped = append(skipped, ci.name)
				continue
			}
			launched = append(launched, ci.name)
			cmd := exec.Command(ci.path)
			cmd.Dir = workDir
			cmd.Stdin = os.Stdin
			cmd.Stdout = c.out()
			cmd.Stderr = c.errOut()
			runErr := cmd.Run()
			confirmMsg := cfg.Tr(
				fmt.Sprintf("  你是否已在 %s 官方界面完成了 `%s` 的目录信任？[Y/n]: ", ci.label, workDir),
				fmt.Sprintf("  Did you complete workspace trust for `%s` in %s? [Y/n]: ", workDir, ci.label),
			)
			if promptYesNo(c.out(), reader, confirmMsg, runErr == nil) {
				trustedCLIs[ci.name] = trustedCLIRecord{At: c.nowISO(), WorkDir: workDir}
				confirmed = append(confirmed, ci.name)
			} else {
				skipped = append(skipped, ci.name)
			}
		}
	default:
		for _, ci := range installed {
			if !trustedCLIMatchesWorkDir(prevState, ci.name, workDir) {
				skipped = append(skipped, ci.name)
			}
		}
		if !opts.JSON {
			fmt.Fprintln(c.out(), cfg.Tr(
				fmt.Sprintf("\n当前为非交互模式，不会启动交互式 CLI 或修改第三方信任文件。\n请在交互终端执行以下一次性命令信任 `%s`：", workDir),
				fmt.Sprintf("\nNon-interactive mode: run each one-time command below to approve trust for `%s`:", workDir),
			))
			for _, ci := range installed {
				tag := ""
				if trustedCLIMatchesWorkDir(prevState, ci.name, workDir) {
					tag = cfg.Tr("（已通过 init 确认）", " (recorded via init)")
				}
				fmt.Fprintf(c.out(), "  - %s%s: %s\n", ci.label, tag, manualCmds[ci.name])
			}
		}
	}

	initAt := prevState.InitializedAt
	if initAt == "" {
		initAt = c.nowISO()
	}
	rec := initStateRecord{
		WorkDir:       workDir,
		InitializedAt: initAt,
		UpdatedAt:     c.nowISO(),
		TrustedCLIs:   trustedCLIs,
	}
	_ = c.writeInitState(rec)

	trustedNames := []string{}
	for _, ci := range installed {
		if trustedCLIMatchesWorkDir(rec, ci.name, workDir) {
			trustedNames = append(trustedNames, ci.name)
		}
	}
	sort.Strings(trustedNames)

	res := &InitResult{
		OK:             true,
		Home:           c.Home,
		ConfigPath:     cfgPath,
		ConfigCreated:  !cfgExisted,
		WorkDir:        workDir,
		WorkDirCreated: !workExisted,
		Interactive:    interactive,
		InstalledCLIs:  installedNames,
		LaunchedCLIs:   launched,
		ConfirmedCLIs:  confirmed,
		TrustedCLIs:    trustedNames,
		SkippedCLIs:    skipped,
		ManualCommands: manualCmds,
	}
	if opts.JSON {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Fprintln(c.out(), string(b))
	} else {
		fmt.Fprintln(c.out(), cfg.Tr(
			"\n初始化完成，可运行 `curia doctor` 检查环境就绪状态。",
			"\nInitialization complete. Run `curia doctor` to verify environment readiness.",
		))
	}
	return res, nil
}

func promptYesNo(w io.Writer, r *bufio.Reader, prompt string, def bool) bool {
	fmt.Fprint(w, prompt)
	line, err := r.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return def
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "" {
		return def
	}
	return ans == "y" || ans == "yes"
}

func dirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".curia-write-check-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// ---------- Doctor (`curia doctor`) ----------

// DoctorReport is the structured JSON report returned by `curia doctor`.
type DoctorReport struct {
	OK             bool               `json:"ok"`
	Ready          bool               `json:"ready"`
	Home           map[string]any     `json:"home"`
	Config         map[string]any     `json:"config"`
	WorkDir        map[string]any     `json:"work_dir"`
	Tools          map[string]any     `json:"tools"`
	Agents         map[string]any     `json:"agents"`
	Plugins        map[string]any     `json:"plugins"`
	Prompts        map[string]any     `json:"prompts,omitempty"`
	Daemon         map[string]any     `json:"daemon"`
	WorkspaceTrust map[string]any     `json:"workspace_trust"`
	DiskHygiene    *DiskHygieneReport `json:"disk_hygiene,omitempty"`
}

// Doctor performs a read-only Pure-Go environment check (zero python3 dependency!).
func (c *Controller) Doctor(asJSON bool) (*DoctorReport, error) {
	homeSt, homeErr := os.Stat(c.Home)
	homeExists := homeErr == nil
	homeIsDir := homeExists && homeSt.IsDir()
	homeWritable := homeIsDir && dirWritable(c.Home)
	homeStatus := "error"
	if homeWritable {
		homeStatus = "ok"
	} else if !homeExists {
		homeStatus = "missing"
	}

	cfgPath := filepath.Join(c.Home, "config.json")
	cfgStatus := "missing"
	cfgErrMsg := ""
	if fileExists(cfgPath) {
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			cfgStatus = "error"
			cfgErrMsg = err.Error()
		} else {
			var parsed map[string]any
			if jerr := json.Unmarshal(raw, &parsed); jerr != nil || parsed == nil {
				cfgStatus = "error"
				if jerr != nil {
					cfgErrMsg = jerr.Error()
				} else {
					cfgErrMsg = "config.json root must be a JSON object"
				}
			} else {
				cfgStatus = "ok"
			}
		}
	}

	cfg := config.Load(c.Home)
	wdir := c.WorkRoot()
	wSt, wErr := os.Stat(wdir)
	workExists := wErr == nil
	workIsDir := workExists && wSt.IsDir()
	workWritable := workIsDir && dirWritable(wdir)
	workStatus := "error"
	if !workExists {
		workStatus = "missing"
	} else if workIsDir && workWritable {
		workStatus = "ok"
	}
	workResolved := wdir
	if workExists {
		if r, err := filepath.EvalSymlinks(wdir); err == nil {
			workResolved = r
		}
	}

	// Core tools: tmux and git (zero Python requirement!).
	tools := map[string]any{}
	for _, t := range []string{"tmux", "git"} {
		p, err := c.lookPath(t)
		tools[t] = map[string]any{"found": err == nil && p != "", "path": p}
	}

	// Core agents availability via internal/agents.
	reg := c.AgentRegistry
	if reg == nil {
		reg = agents.NewRegistry()
	}
	rctx := c.runtimeCtx()
	agentInfo := map[string]any{}
	for _, a := range reg.List() {
		av := a.Available(rctx, cfg)
		agentInfo[a.Spec().ID] = map[string]any{
			"label":      a.Spec().Label,
			"available":  av.OK,
			"reason":     av.Reason,
			"ready_path": av.ReadyPath,
		}
	}

	// External plugins discovery via internal/plugins.
	discovered, warnings := plugins.Discover(c.Home)
	pluginNames := make([]string, 0, len(discovered))
	for _, dp := range discovered {
		pluginNames = append(pluginNames, dp.Name)
	}
	pluginsInfo := map[string]any{
		"dir":      filepath.Join(c.Home, "plugins"),
		"count":    len(discovered),
		"plugins":  pluginNames,
		"warnings": len(warnings),
	}

	// Daemon info.
	daemonInfo := map[string]any{"running": false}
	if dInfo, err := daemon.ReadDaemonInfo(c.Home); err == nil {
		daemonInfo = map[string]any{
			"running":      true,
			"pid":          dInfo.PID,
			"url":          dInfo.URL,
			"control_sock": dInfo.ControlSock,
			"runtime":      dInfo.Runtime,
		}
	}

	// Workspace trust onboarding status.
	initState := c.readInitState()
	trustCLIs := map[string]any{}
	for _, spec := range workspaceTrustCLIs {
		p, err := c.lookPath(cliBinaryName(spec.Name))
		inst := err == nil && p != ""
		recorded := workStatus == "ok" && trustedCLIMatchesWorkDir(initState, spec.Name, wdir)
		trustCLIs[spec.Name] = map[string]any{
			"label":            spec.Label,
			"installed":        inst,
			"path":             p,
			"trusted_via_init": recorded,
			"manual_cmd":       manualTrustCommand(spec.Name, workResolved),
		}
	}

	// Built-in / override prompt templates check (read-only).
	promptsDir := c.FindPromptsDir()
	secPrompt := prompts.Resolve(c.Home, promptsDir, "secretary.md")
	overrideDir := filepath.Join(c.Home, "prompts")
	renderedPromptPath := filepath.Join(c.Home, "secretary-prompt.md")
	renderedExists := false
	renderedBytes := 0
	renderedDegraded := false
	if b, err := os.ReadFile(renderedPromptPath); err == nil {
		renderedExists = true
		renderedBytes = len(b)
		renderedDegraded = isDegradedSecretaryPrompt(string(b))
	}
	_, hbLoaded := config.ReadPersonalHandbook(c.Home)
	promptsStatus := "ok"
	if !secPrompt.OK() {
		promptsStatus = "error"
	} else if renderedDegraded {
		promptsStatus = "warn"
	}
	promptsInfo := map[string]any{
		"status":            promptsStatus,
		"source":            string(secPrompt.Source),
		"path":              secPrompt.Path,
		"bytes":             len(secPrompt.Content),
		"home_override_dir": overrideDir,
		"embedded_count":    len(prompts.EmbeddedNames()),
		"handbook_path":     config.PersonalHandbookPath(c.Home),
		"handbook_loaded":   hbLoaded,
		"rendered_path":     renderedPromptPath,
		"rendered_exists":   renderedExists,
		"rendered_bytes":    renderedBytes,
		"rendered_degraded": renderedDegraded,
	}

	ok := homeStatus != "error" && cfgStatus != "error" && workStatus != "error" && promptsStatus != "error"
	ready := ok && homeStatus == "ok" && workStatus == "ok"

	cfgReport := map[string]any{
		"path":   cfgPath,
		"exists": fileExists(cfgPath),
		"status": cfgStatus,
	}
	if cfgErrMsg != "" {
		cfgReport["error"] = cfgErrMsg
	}

	hygiene := c.CheckDiskHygiene()

	report := &DoctorReport{
		OK:    ok,
		Ready: ready,
		Home: map[string]any{
			"path":     c.Home,
			"exists":   homeExists,
			"is_dir":   homeIsDir,
			"writable": homeWritable,
			"status":   homeStatus,
		},
		Config: cfgReport,
		WorkDir: map[string]any{
			"path":     workResolved,
			"exists":   workExists,
			"is_dir":   workIsDir,
			"writable": workWritable,
			"status":   workStatus,
		},
		Tools:   tools,
		Agents:  agentInfo,
		Plugins: pluginsInfo,
		Prompts: promptsInfo,
		Daemon:  daemonInfo,
		WorkspaceTrust: map[string]any{
			"work_dir":          workResolved,
			"init_state_exists": fileExists(filepath.Join(c.Home, initStateFile)),
			"clis":              trustCLIs,
		},
		DiskHygiene: hygiene,
	}

	if asJSON {
		b, _ := json.MarshalIndent(report, "", "  ")
		fmt.Fprintln(c.out(), string(b))
		if !ok {
			return report, errors.New("doctor reported blocking errors")
		}
		return report, nil
	}

	fmt.Fprintln(c.out(), cfg.Tr(fmt.Sprintf("curia 环境检查（%s）：", c.Home), fmt.Sprintf("curia doctor (%s):", c.Home)))
	fmt.Fprintf(c.out(), "  [%-5s] state_home: %s (%s)\n", statusMark(homeStatus), c.Home, homeStatus)
	cExtra := ""
	if cfgErrMsg != "" {
		cExtra = " — " + cfgErrMsg
	}
	fmt.Fprintf(c.out(), "  [%-5s] config.json: %s (%s%s)\n", statusMark(cfgStatus), cfgPath, cfgStatus, cExtra)
	wHint := ""
	if workStatus == "missing" {
		wHint = cfg.Tr(" — 请先运行 `curia init` 创建工作区目录", " — run `curia init` to create it")
	}
	fmt.Fprintf(c.out(), "  [%-5s] work_dir: %s (%s)%s\n", statusMark(workStatus), workResolved, workStatus, wHint)
	for _, t := range []string{"tmux", "git"} {
		info := tools[t].(map[string]any)
		if info["found"].(bool) {
			fmt.Fprintf(c.out(), "  [ok   ] %s: %s\n", t, info["path"])
		} else {
			fmt.Fprintf(c.out(), "  [warn ] %s: missing\n", t)
		}
	}
	fmt.Fprintf(c.out(), "  [info ] plugins: %d installed (%s)\n", len(discovered), filepath.Join(c.Home, "plugins"))
	switch secPrompt.Source {
	case prompts.SourceHomeOverride:
		fmt.Fprintf(c.out(), "  [ok   ] prompts: %s\n", cfg.Tr(
			fmt.Sprintf("用户覆盖（%s，%d B）", secPrompt.Path, len(secPrompt.Content)),
			fmt.Sprintf("user override (%s, %d B)", secPrompt.Path, len(secPrompt.Content)),
		))
	case prompts.SourcePromptsDir:
		fmt.Fprintf(c.out(), "  [ok   ] prompts: %s\n", cfg.Tr(
			fmt.Sprintf("目录加载（%s，%d B）", secPrompt.Path, len(secPrompt.Content)),
			fmt.Sprintf("prompts dir (%s, %d B)", secPrompt.Path, len(secPrompt.Content)),
		))
	case prompts.SourceEmbedded:
		fmt.Fprintf(c.out(), "  [ok   ] prompts: %s\n", cfg.Tr(
			fmt.Sprintf("内置内嵌（secretary.md: %d B；可放覆盖文件至 %s）", len(secPrompt.Content), overrideDir),
			fmt.Sprintf("embedded built-in (secretary.md: %d B; local overrides dir: %s)", len(secPrompt.Content), overrideDir),
		))
	default:
		fmt.Fprintf(c.out(), "  [error] prompts: %s\n", cfg.Tr("无法加载 secretary.md 工作手册", "failed to load secretary.md work manual"))
	}
	if renderedDegraded {
		fmt.Fprintf(c.out(), "  [warn ] secretary-prompt.md: %s\n", cfg.Tr(
			fmt.Sprintf("仅 %d B（疑似旧版空壳降级产物），请重启秘书以用完整工作手册重新渲染", renderedBytes),
			fmt.Sprintf("only %d B (looks like a degraded hollow prompt from an older build); restart secretary to re-render full manual", renderedBytes),
		))
	}
	fmt.Fprintln(c.out(), cfg.Tr("\n工作区父目录信任引导状态：", "\nWorkspace parent trust onboarding:"))
	for _, spec := range workspaceTrustCLIs {
		info := trustCLIs[spec.Name].(map[string]any)
		if !info["installed"].(bool) {
			fmt.Fprintf(c.out(), "  [skip ] %s: not installed\n", spec.Label)
		} else if info["trusted_via_init"].(bool) {
			fmt.Fprintf(c.out(), "  [ok   ] %s: %s\n", spec.Label, cfg.Tr(
				fmt.Sprintf("已通过 `curia init` 确认信任 `%s`", workResolved),
				fmt.Sprintf("recorded as trusted for `%s` via `curia init`", workResolved),
			))
		} else {
			fmt.Fprintf(c.out(), "  [hint ] %s: %s\n", spec.Label, cfg.Tr(
				fmt.Sprintf("尚未通过 `curia init` 记录信任（建议运行 `curia init` 或 `%s`）", info["manual_cmd"]),
				fmt.Sprintf("not yet recorded via `curia init` (run `curia init` or `%s`)", info["manual_cmd"]),
			))
		}
	}

	fmt.Fprintln(c.out(), cfg.Tr("\n磁盘卫生检查（只读，绝不自动删除文件）：", "\nDisk hygiene check (read-only; never deletes files):"))
	if hygiene == nil || len(hygiene.Findings) == 0 {
		fmt.Fprintf(c.out(), "  [ok   ] %s\n", cfg.Tr("backups/ 与 work/ 未发现超期/超大旧备份或已关任务残留目录", "no oversized/expired backups or orphaned work directories found"))
	} else {
		fmt.Fprintf(c.out(), "  [warn ] %s\n", cfg.Tr(
			fmt.Sprintf("发现 %d 项可人工清理（预计可释放 %s）：", len(hygiene.Findings), hygiene.TotalReclaimHuman),
			fmt.Sprintf("found %d item(s) eligible for manual cleanup (~%s):", len(hygiene.Findings), hygiene.TotalReclaimHuman),
		))
		for _, line := range FormatDiskHygieneLines(cfg, hygiene) {
			fmt.Fprintf(c.out(), "    %s\n", line)
		}
	}

	if !ok {
		fmt.Fprintln(c.out(), cfg.Tr("\n结果：存在阻塞错误，请先修复上述 [error] 项。", "\nResult: NOT OK — fix the [error] item(s) above."))
		return report, errors.New("doctor reported blocking errors")
	}
	if !ready {
		fmt.Fprintln(c.out(), cfg.Tr("\n结果：基本可用，建议先执行 `curia init` 完成工作区初始化。", "\nResult: NEEDS INIT — run `curia init` to initialize workspace."))
	} else {
		fmt.Fprintln(c.out(), cfg.Tr("\n结果：READY", "\nResult: READY"))
	}
	return report, nil
}

func isDegradedSecretaryPrompt(content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return true
	}
	return len(content) < 1024 && strings.HasPrefix(trimmed, "# Curia Secretary")
}

func statusMark(s string) string {
	switch s {
	case "ok":
		return "ok"
	case "missing":
		return "warn"
	default:
		return "error"
	}
}
