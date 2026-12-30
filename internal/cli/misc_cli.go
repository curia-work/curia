package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/plugins"
	"github.com/curia-work/curia/internal/secretary"
)

const curiaPluginsRepoURL = "https://github.com/curia-work/curia-plugins.git"

// ---------- init / setup / install ----------

func runInit(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"non-interactive": true, "skip-trust": true, "json": true},
		map[string]bool{"cli": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "init: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia init|setup|install [--non-interactive] [--skip-trust] [--cli CLI]... [--json]")
		return 0
	}
	ctrl := secretary.NewController(config.DefaultHome())
	if _, err := ctrl.Init(secretary.InitOptions{
		NonInteractive: pa.bools["non-interactive"],
		SkipTrust:      pa.bools["skip-trust"],
		CLIs:           pa.multi["cli"],
		JSON:           pa.bools["json"],
	}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// ---------- doctor ----------

func runDoctor(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"json": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "doctor: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia doctor [--json]")
		return 0
	}
	ctrl := secretary.NewController(config.DefaultHome())
	if _, err := ctrl.Doctor(pa.bools["json"]); err != nil {
		return 1
	}
	return 0
}

// ---------- config ----------

const configUsageText = `usage: curia config [ACTION] [ARGS...]

Inspect or modify $CURIA_HOME/config.json.

Actions:
  show [--json]           print current config.json (default when omitted)
  path                    print config.json file path
  get KEY [--json]        print value of KEY (supports dot.notation)
  set KEY VALUE           set KEY to typed VALUE (bool/int/float/JSON/string)
  unset KEY               remove KEY from config.json
  validate                check config.json syntax and invariants
`

func runConfig(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Print(configUsageText)
		return 0
	}
	home := config.DefaultHome()
	ctrl := secretary.NewController(home)

	action := "show"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action = args[0]
		rest = args[1:]
	}

	switch action {
	case "path":
		fmt.Println(ctrl.ConfigPath())
		return 0

	case "show", "list":
		pa, err := parseFlexArgs(rest, map[string]bool{"json": true}, nil, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "config %s: %v\n", action, err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Print(configUsageText)
			return 0
		}
		raw, err := secretary.ReadConfigRaw(home)
		if err != nil {
			fmt.Fprintf(os.Stderr, "config: %v\n", err)
			return 1
		}
		b, _ := json.MarshalIndent(raw, "", "  ")
		fmt.Println(string(b))
		return 0

	case "get":
		pa, err := parseFlexArgs(rest, map[string]bool{"json": true}, nil, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "config get: %v\n", err)
			return 2
		}
		if pa.bools["help"] || len(pa.pos) != 1 {
			fmt.Fprintln(os.Stderr, "usage: curia config get KEY [--json]")
			if pa.bools["help"] {
				return 0
			}
			return 2
		}
		val, found, err := ctrl.GetConfigKey(pa.pos[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "config get: %v\n", err)
			return 1
		}
		if !found {
			fmt.Fprintf(os.Stderr, "config key %q not set\n", pa.pos[0])
			return 1
		}
		if pa.bools["json"] {
			b, _ := json.Marshal(val)
			fmt.Println(string(b))
			return 0
		}
		switch v := val.(type) {
		case string:
			fmt.Println(v)
		default:
			b, _ := json.Marshal(v)
			fmt.Println(string(b))
		}
		return 0

	case "set":
		pa, err := parseFlexArgs(rest, map[string]bool{"string": true}, nil, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "config set: %v\n", err)
			return 2
		}
		if pa.bools["help"] || len(pa.pos) < 2 {
			fmt.Fprintln(os.Stderr, "usage: curia config set KEY VALUE [--string]")
			if pa.bools["help"] {
				return 0
			}
			return 2
		}
		key := pa.pos[0]
		rawVal := strings.Join(pa.pos[1:], " ")
		var val any = rawVal
		if !pa.bools["string"] {
			val = secretary.ParseTypedValue(rawVal)
		}
		if err := ctrl.SetConfigKey(key, val); err != nil {
			fmt.Fprintf(os.Stderr, "config set: %v\n", err)
			return 1
		}
		b, _ := json.Marshal(val)
		fmt.Printf("%s = %s\n", key, string(b))
		return 0

	case "unset", "delete", "rm":
		pa, err := parseFlexArgs(rest, nil, nil, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "config unset: %v\n", err)
			return 2
		}
		if pa.bools["help"] || len(pa.pos) != 1 {
			fmt.Fprintln(os.Stderr, "usage: curia config unset KEY")
			if pa.bools["help"] {
				return 0
			}
			return 2
		}
		removed, err := ctrl.UnsetConfigKey(pa.pos[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "config unset: %v\n", err)
			return 1
		}
		if !removed {
			fmt.Fprintf(os.Stderr, "config key %q not set\n", pa.pos[0])
			return 1
		}
		fmt.Printf("unset %s\n", pa.pos[0])
		return 0

	case "validate":
		problems := ctrl.ValidateConfig()
		if len(problems) == 0 {
			fmt.Println("config.json is valid")
			return 0
		}
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "- %s\n", p)
		}
		return 1

	default:
		fmt.Fprintf(os.Stderr, "config: unknown action %q (expected show|path|get|set|unset|validate)\n", action)
		return 2
	}
}

// ---------- plugin (external plugin manager for <home>/plugins/, curia-work/curia-plugins) ----------

const pluginUsageText = `usage: curia plugin [ACTION | PLUGIN_NAME COMMAND [ARGS...]]

Manage external plugins under $CURIA_HOME/plugins/ (curia.plugin.stdio.v1, e.g. curia-work/curia-plugins).

Actions:
  list [--json]                   list installed plugins, hooks, commands, and discovery warnings (default)
  info NAME [--json]              show full manifest and health details for plugin NAME
  doctor|check [--json]           verify all plugins and refresh manifest cache
  install SOURCE [--name NAME]    install plugin from local path, git URL, or curia-work/curia-plugins/<name>
  remove|uninstall NAME           remove plugin NAME from $CURIA_HOME/plugins/
  grant NAME PERM...              grant permission(s) to plugin NAME in config.json
  revoke NAME PERM...             revoke permission(s) from plugin NAME in config.json
  NAME SUBCMD [ARGS...]           run a custom command provided by plugin NAME
`

func runPlugin(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Print(pluginUsageText)
		return 0
	}
	home := config.DefaultHome()
	cfg := config.Load(home)
	pm := plugins.NewManager(home, plugins.HostHandlers{})

	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return runPluginList(home, cfg, pm, args)
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "list", "ls":
		return runPluginList(home, cfg, pm, rest)
	case "info":
		return runPluginInfo(pm, rest)
	case "doctor", "check":
		return runPluginDoctor(home, pm, rest)
	case "install", "add":
		return runPluginInstall(home, pm, rest)
	case "remove", "rm", "uninstall":
		return runPluginRemove(home, rest)
	case "grant":
		return runPluginPerm(home, rest, true)
	case "revoke":
		return runPluginPerm(home, rest, false)
	default:
		return runPluginExec(pm, sub, rest)
	}
}

func runPluginList(home string, cfg *config.Config, pm *plugins.Manager, args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"json": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "plugin list: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Print(pluginUsageText)
		return 0
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	records, warnings := pm.DiscoverAndSync(ctx)

	if pa.bools["json"] {
		b, _ := json.MarshalIndent(map[string]any{
			"dir":      filepath.Join(home, "plugins"),
			"plugins":  records,
			"warnings": warnings,
		}, "", "  ")
		fmt.Println(string(b))
		return 0
	}

	where := filepath.Join(home, "plugins")
	fmt.Println(cfg.Tr(fmt.Sprintf("插件（%s）：", where), fmt.Sprintf("Plugins (%s):", where)))
	if len(records) == 0 && len(warnings) == 0 {
		fmt.Println(cfg.Tr("  （没有）", "  (none)"))
		fmt.Println(cfg.Tr(
			"外部插件仓库：https://github.com/curia-work/curia-plugins（用 `curia plugin install <路径或仓库>` 安装）。",
			"External plugin catalog: https://github.com/curia-work/curia-plugins (install with `curia plugin install <path-or-repo>`).",
		))
		return 0
	}
	for _, rec := range records {
		if rec.Unhealthy || rec.Manifest == nil {
			fmt.Printf("  %s: %s (%s)\n", rec.Plugin.Name, cfg.Tr("没加载上", "unhealthy"), rec.LastError)
			continue
		}
		m := rec.Manifest
		ver := ""
		if m.Version != "" {
			ver = " v" + m.Version
		}
		desc := ""
		if m.Description != "" {
			desc = "  " + m.Description
		}
		fmt.Printf("  %s%s%s\n", rec.Plugin.Name, ver, desc)
		hooksStr := strings.Join(m.Hooks, " ")
		if hooksStr == "" {
			hooksStr = cfg.Tr("无", "none")
		}
		fmt.Printf("    %s%s\n", cfg.Tr("挂载点：", "hooks: "), hooksStr)
		if len(m.Commands) > 0 {
			names := make([]string, len(m.Commands))
			for i, c := range m.Commands {
				names[i] = c.Name
			}
			fmt.Printf("    %scuria plugin %s %s\n", cfg.Tr("命令：", "commands: "), rec.Plugin.Name, strings.Join(names, "|"))
		}
		if ws := m.ValidWidgets(); len(ws) > 0 {
			parts := make([]string, len(ws))
			for i, w := range ws {
				parts[i] = fmt.Sprintf("%s [%s]", w.ID, strings.Join(w.EffectiveSlots(), ", "))
			}
			fmt.Printf("    %s%s\n", cfg.Tr("界面挂载点：", "widgets: "), strings.Join(parts, "; "))
		}
		if len(m.Permissions) > 0 {
			fmt.Printf("    %s%s\n", cfg.Tr("声明权限：", "permissions: "), strings.Join(m.Permissions, ", "))
		}
	}
	for _, w := range warnings {
		label := w.Name
		if label == "" {
			label = w.Path
		}
		fmt.Printf("  %s: %s (%s)\n", label, cfg.Tr("已忽略", "rejected"), w.Reason)
	}
	return 0
}

func runPluginInfo(pm *plugins.Manager, args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"json": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "plugin info: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) != 1 {
		fmt.Fprintln(os.Stderr, "usage: curia plugin info NAME [--json]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rec, ok := pm.LookupPlugin(ctx, pa.pos[0])
	if !ok {
		fmt.Fprintf(os.Stderr, "plugin %q not found or unhealthy\n", pa.pos[0])
		return 1
	}
	b, _ := json.MarshalIndent(rec, "", "  ")
	fmt.Println(string(b))
	return 0
}

func runPluginDoctor(home string, pm *plugins.Manager, args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"json": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "plugin doctor: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	records, warnings := pm.DiscoverAndSync(ctx)
	unhealthy := 0
	for _, rec := range records {
		if rec.Unhealthy {
			unhealthy++
		}
	}
	ok := unhealthy == 0 && len(warnings) == 0
	if pa.bools["json"] {
		b, _ := json.MarshalIndent(map[string]any{
			"ok":        ok,
			"dir":       filepath.Join(home, "plugins"),
			"total":     len(records),
			"unhealthy": unhealthy,
			"warnings":  warnings,
			"plugins":   records,
		}, "", "  ")
		fmt.Println(string(b))
		if !ok {
			return 1
		}
		return 0
	}
	if ok {
		fmt.Printf("plugins ok (%d loaded)\n", len(records))
		return 0
	}
	for _, rec := range records {
		if rec.Unhealthy {
			fmt.Fprintf(os.Stderr, "- %s: unhealthy (%s)\n", rec.Plugin.Name, rec.LastError)
		}
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "- %s: %s\n", w.Name, w.Reason)
	}
	return 1
}

var (
	scpGitURLRe      = regexp.MustCompile(`^git@[A-Za-z0-9][A-Za-z0-9._-]*:[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*(?:\.git)?$`)
	githubOwnerRepRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

func hasControlOrNUL(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// validatePluginSubPath enforces strict lexical safety on a repository subpath:
// non-empty, no control/NUL/backslash chars, relative, no empty segments, no "." or "..", no leading "-".
func validatePluginSubPath(subPath string) error {
	if subPath == "" {
		return fmt.Errorf("empty plugin subpath")
	}
	if hasControlOrNUL(subPath) || strings.ContainsRune(subPath, '\\') {
		return fmt.Errorf("invalid plugin subpath %q: contains forbidden characters", subPath)
	}
	if strings.HasPrefix(subPath, "/") || strings.HasSuffix(subPath, "/") || filepath.IsAbs(subPath) {
		return fmt.Errorf("invalid plugin subpath %q: must be relative without leading/trailing slash", subPath)
	}
	for _, seg := range strings.Split(subPath, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, "-") {
			return fmt.Errorf("invalid plugin subpath %q: forbidden path segment %q", subPath, seg)
		}
	}
	return nil
}

type pluginInstallSpec struct {
	IsLocal    bool
	LocalPath  string
	RepoURL    string
	SubPath    string
	PluginName string
}

// parsePluginInstallSource validates and classifies a `curia plugin install` source.
// Remote sources are restricted to https://, ssh://, git@host:owner/repo, owner/repo,
// curia-work/curia-plugins/<subpath>, or bare catalog plugin names.
func parsePluginInstallSource(source, explicitName string) (pluginInstallSpec, error) {
	source = strings.TrimSpace(source)
	name := strings.TrimSpace(explicitName)
	if source == "" {
		return pluginInstallSpec{}, fmt.Errorf("plugin source must not be empty")
	}
	if hasControlOrNUL(source) {
		return pluginInstallSpec{}, fmt.Errorf("invalid plugin source: contains control characters")
	}
	if strings.HasPrefix(source, "-") {
		return pluginInstallSpec{}, fmt.Errorf("invalid plugin source %q: must not start with '-'", source)
	}

	low := strings.ToLower(source)
	// Reject dangerous git remote helpers and non-allowlisted URL schemes before any stat/clone.
	if strings.HasPrefix(low, "ext:") || strings.HasPrefix(low, "fd:") || strings.HasPrefix(low, "file:") {
		return pluginInstallSpec{}, fmt.Errorf("unsupported plugin source scheme in %q (allowed: https://, ssh://, git@host:owner/repo, owner/repo, or local path)", source)
	}
	if strings.Contains(source, "://") {
		if !strings.HasPrefix(low, "https://") && !strings.HasPrefix(low, "ssh://") {
			return pluginInstallSpec{}, fmt.Errorf("unsupported plugin URL scheme in %q (only https:// and ssh:// are allowed)", source)
		}
		if strings.ContainsAny(source, " \t") {
			return pluginInstallSpec{}, fmt.Errorf("invalid plugin URL %q: contains whitespace", source)
		}
		rest := source[strings.Index(source, "://")+3:]
		host, pathPart, hasSlash := strings.Cut(rest, "/")
		if host == "" || strings.HasPrefix(host, "-") || !hasSlash || strings.Trim(pathPart, "/") == "" {
			return pluginInstallSpec{}, fmt.Errorf("invalid plugin URL %q", source)
		}
		if name == "" {
			base := strings.TrimSuffix(filepath.Base(strings.TrimRight(source, "/")), ".git")
			name = strings.ToLower(base)
		}
		if !plugins.ValidPluginName(name) {
			return pluginInstallSpec{}, fmt.Errorf("invalid plugin name %q", name)
		}
		return pluginInstallSpec{RepoURL: source, PluginName: name}, nil
	}

	if strings.HasPrefix(source, "git@") {
		if !scpGitURLRe.MatchString(source) || strings.Contains(source, "..") {
			return pluginInstallSpec{}, fmt.Errorf("invalid git SSH source %q (expected git@host:owner/repo)", source)
		}
		if name == "" {
			base := strings.TrimSuffix(filepath.Base(strings.TrimRight(source, "/")), ".git")
			name = strings.ToLower(base)
		}
		if !plugins.ValidPluginName(name) {
			return pluginInstallSpec{}, fmt.Errorf("invalid plugin name %q", name)
		}
		return pluginInstallSpec{RepoURL: source, PluginName: name}, nil
	}

	if strings.HasPrefix(source, "curia-work/curia-plugins/") {
		subPath := strings.TrimPrefix(source, "curia-work/curia-plugins/")
		if err := validatePluginSubPath(subPath); err != nil {
			return pluginInstallSpec{}, err
		}
		if name == "" {
			name = strings.ToLower(filepath.Base(subPath))
		}
		if !plugins.ValidPluginName(name) {
			return pluginInstallSpec{}, fmt.Errorf("invalid plugin name %q", name)
		}
		return pluginInstallSpec{RepoURL: curiaPluginsRepoURL, SubPath: subPath, PluginName: name}, nil
	}

	if st, err := os.Lstat(source); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return pluginInstallSpec{}, fmt.Errorf("refusing to install from symlink source %q", source)
		}
		if name == "" {
			if st.IsDir() {
				name = strings.ToLower(filepath.Base(source))
			} else {
				name = strings.ToLower(filepath.Base(strings.TrimSuffix(source, filepath.Ext(source))))
			}
		}
		if !plugins.ValidPluginName(name) {
			return pluginInstallSpec{}, fmt.Errorf("invalid plugin name %q", name)
		}
		return pluginInstallSpec{IsLocal: true, LocalPath: source, PluginName: name}, nil
	}

	if githubOwnerRepRe.MatchString(source) && !strings.Contains(source, "..") {
		owner, repo, _ := strings.Cut(source, "/")
		if name == "" {
			name = strings.ToLower(strings.TrimSuffix(repo, ".git"))
		}
		if !plugins.ValidPluginName(name) {
			return pluginInstallSpec{}, fmt.Errorf("invalid plugin name %q", name)
		}
		repoURL := fmt.Sprintf("https://github.com/%s/%s.git", owner, strings.TrimSuffix(repo, ".git"))
		return pluginInstallSpec{RepoURL: repoURL, PluginName: name}, nil
	}

	if plugins.ValidPluginName(source) {
		if name == "" {
			name = source
		}
		if !plugins.ValidPluginName(name) {
			return pluginInstallSpec{}, fmt.Errorf("invalid plugin name %q", name)
		}
		return pluginInstallSpec{RepoURL: curiaPluginsRepoURL, SubPath: source, PluginName: name}, nil
	}

	return pluginInstallSpec{}, fmt.Errorf("unsupported plugin source %q (allowed: local path, https://, ssh://, git@host:owner/repo, owner/repo, or curia-work/curia-plugins/<name>)", source)
}

func runPluginInstall(home string, pm *plugins.Manager, args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"force": true}, map[string]bool{"name": true}, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "plugin install: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) != 1 {
		fmt.Fprintln(os.Stderr, "usage: curia plugin install SOURCE [--name NAME] [--force]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	spec, err := parsePluginInstallSource(pa.pos[0], pa.values["name"])
	if err != nil {
		fmt.Fprintf(os.Stderr, "plugin install: %v\n", err)
		return 2
	}
	name := spec.PluginName

	if err := os.MkdirAll(home, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "plugin install: mkdir %s: %v\n", home, err)
		return 1
	}
	pluginsDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "plugin install: mkdir %s: %v\n", pluginsDir, err)
		return 1
	}
	_ = os.Chmod(pluginsDir, 0o700)

	dest := filepath.Join(pluginsDir, name)
	if filepath.Dir(filepath.Clean(dest)) != filepath.Clean(pluginsDir) {
		fmt.Fprintf(os.Stderr, "plugin install: unsafe destination for %q\n", name)
		return 2
	}

	if spec.IsLocal {
		st, err := os.Lstat(spec.LocalPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "plugin install: %v\n", err)
			return 1
		}
		if st.Mode()&os.ModeSymlink != 0 {
			fmt.Fprintf(os.Stderr, "plugin install: refusing symlink source %q\n", spec.LocalPath)
			return 2
		}
		if _, err := os.Lstat(dest); err == nil {
			if !pa.bools["force"] {
				fmt.Fprintf(os.Stderr, "plugin %q already exists at %s (pass --force to replace)\n", name, dest)
				return 1
			}
			_ = os.RemoveAll(dest)
		}
		if st.IsDir() {
			if err := copyPluginDirFromRoot(spec.LocalPath, "", dest); err != nil {
				_ = os.RemoveAll(dest)
				fmt.Fprintf(os.Stderr, "plugin install: %v\n", err)
				return 1
			}
		} else {
			if err := copyPluginFile(spec.LocalPath, dest, 0o700); err != nil {
				_ = os.RemoveAll(dest)
				fmt.Fprintf(os.Stderr, "plugin install: %v\n", err)
				return 1
			}
		}
	} else {
		tmpDir, err := os.MkdirTemp("", "curia-plugin-install-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "plugin install: %v\n", err)
			return 1
		}
		defer os.RemoveAll(tmpDir)
		cloneCmd := exec.Command("git", "clone", "--depth", "1", "--", spec.RepoURL, tmpDir)
		cloneCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		if out, err := cloneCmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "plugin install: git clone %s failed: %v\n%s\n", spec.RepoURL, err, strings.TrimSpace(string(out)))
			return 1
		}
		if _, err := os.Lstat(dest); err == nil {
			if !pa.bools["force"] {
				fmt.Fprintf(os.Stderr, "plugin %q already exists at %s (pass --force to replace)\n", name, dest)
				return 1
			}
			_ = os.RemoveAll(dest)
		}
		if err := copyPluginDirFromRoot(tmpDir, spec.SubPath, dest); err != nil {
			_ = os.RemoveAll(dest)
			fmt.Fprintf(os.Stderr, "plugin install: %v\n", err)
			return 1
		}
	}

	// Verify discovery & manifest handshake.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	records, warnings := pm.DiscoverAndSync(ctx)
	for _, rec := range records {
		if rec.Plugin.Name == name {
			if rec.Unhealthy {
				fmt.Fprintf(os.Stderr, "installed %s, but plugin.describe failed: %s\n", name, rec.LastError)
				return 1
			}
			fmt.Printf("installed plugin %s (%s)\n", name, rec.Plugin.ExecPath)
			return 0
		}
	}
	for _, w := range warnings {
		if w.Name == name {
			fmt.Fprintf(os.Stderr, "installed %s, but rejected by discovery: %s\n", name, w.Reason)
			return 1
		}
	}
	fmt.Printf("installed plugin %s\n", name)
	return 0
}

func runPluginRemove(home string, args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "plugin remove: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) != 1 {
		fmt.Fprintln(os.Stderr, "usage: curia plugin remove NAME")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	name := strings.TrimSpace(pa.pos[0])
	if !plugins.ValidPluginName(name) {
		fmt.Fprintf(os.Stderr, "plugin remove: invalid plugin name %q\n", name)
		return 2
	}
	target := filepath.Join(home, "plugins", name)
	if _, err := os.Lstat(target); err != nil {
		fmt.Fprintf(os.Stderr, "plugin %q is not installed\n", name)
		return 1
	}
	if err := os.RemoveAll(target); err != nil {
		fmt.Fprintf(os.Stderr, "plugin remove: %v\n", err)
		return 1
	}
	cache := plugins.LoadManifestCache(home)
	delete(cache.Plugins, name)
	_ = plugins.SaveManifestCache(home, cache)
	fmt.Printf("removed plugin %s\n", name)
	return 0
}

func runPluginPerm(home string, args []string, grant bool) int {
	verb := "grant"
	if !grant {
		verb = "revoke"
	}
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "plugin %s: %v\n", verb, err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) < 2 {
		fmt.Fprintf(os.Stderr, "usage: curia plugin %s NAME PERM...\n", verb)
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	name := strings.TrimSpace(pa.pos[0])
	if !plugins.ValidPluginName(name) {
		fmt.Fprintf(os.Stderr, "plugin %s: invalid plugin name %q\n", verb, name)
		return 2
	}
	ctrl := secretary.NewController(home)
	raw, err := secretary.ReadConfigRaw(home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "plugin %s: %v\n", verb, err)
		return 1
	}
	permMap, _ := raw["plugin_permissions"].(map[string]any)
	if permMap == nil {
		permMap = map[string]any{}
	}
	curSet := map[string]bool{}
	if existing, ok := permMap[name].([]any); ok {
		for _, item := range existing {
			if s, ok := item.(string); ok && s != "" {
				curSet[s] = true
			}
		}
	}
	for _, p := range pa.pos[1:] {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if grant {
			curSet[p] = true
		} else {
			delete(curSet, p)
		}
	}
	list := make([]string, 0, len(curSet))
	for p := range curSet {
		list = append(list, p)
	}
	sort.Strings(list)
	if len(list) == 0 {
		delete(permMap, name)
	} else {
		permMap[name] = list
	}
	if err := ctrl.SetConfigKey("plugin_permissions", permMap); err != nil {
		fmt.Fprintf(os.Stderr, "plugin %s: %v\n", verb, err)
		return 1
	}
	fmt.Printf("plugin %s permissions: %s\n", name, strings.Join(list, ", "))
	return 0
}

func runPluginExec(pm *plugins.Manager, pluginName string, args []string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	subcommand := ""
	var subArgs []string
	if len(args) > 0 {
		subcommand = args[0]
		subArgs = args[1:]
	}
	code, err := pm.ExecCommand(ctx, pluginName, subcommand, subArgs, "", os.Stdin, os.Stdout, os.Stderr)
	if err != nil && code == 0 {
		fmt.Fprintf(os.Stderr, "plugin %s: %v\n", pluginName, err)
		return 1
	}
	if err != nil && code != 0 {
		// ExecCommand already wrote plugin stderr when available; only print error if not already shown.
		if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "unhealthy") || strings.Contains(err.Error(), "timed out") {
			fmt.Fprintf(os.Stderr, "plugin %s: %v\n", pluginName, err)
		}
	}
	return code
}

func copyPluginFile(src, dst string, mode os.FileMode) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular file %q", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

// copyPluginDirFromRoot safely copies a plugin directory using os.OpenRoot + Lstat,
// rejecting any symlink (preventing escape out of rootDir) and enforcing 0700 dirs /
// 0700 executables / 0600 regular files on destination.
func copyPluginDirFromRoot(rootDir, subPath, dst string) error {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("open root %s: %w", rootDir, err)
	}
	defer root.Close()

	srcRoot := root
	if subPath != "" {
		if err := validatePluginSubPath(subPath); err != nil {
			return err
		}
		st, err := root.Lstat(subPath)
		if err != nil {
			return fmt.Errorf("plugin subpath %q not found: %w", subPath, err)
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("plugin subpath %q is a symlink (rejected)", subPath)
		}
		if !st.IsDir() {
			return fmt.Errorf("plugin subpath %q is not a directory", subPath)
		}
		sub, err := root.OpenRoot(subPath)
		if err != nil {
			return fmt.Errorf("open plugin subpath %q: %w", subPath, err)
		}
		defer sub.Close()
		srcRoot = sub
	}

	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dst, 0o700); err != nil {
		return err
	}
	return copyRootTree(srcRoot, ".", dst)
}

func copyRootTree(root *os.Root, relDir, dstDir string) error {
	f, err := root.Open(relDir)
	if err != nil {
		return err
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return err
	}
	for _, en := range entries {
		name := en.Name()
		if name == ".git" {
			continue
		}
		childRel := name
		if relDir != "." && relDir != "" {
			childRel = relDir + "/" + name
		}
		info, err := root.Lstat(childRel)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink %q inside plugin package", childRel)
		}
		target := filepath.Join(dstDir, name)
		if info.IsDir() {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			if err := os.Chmod(target, 0o700); err != nil {
				return err
			}
			if err := copyRootTree(root, childRel, target); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular file %q inside plugin package", childRel)
		}
		perm := os.FileMode(0o600)
		if info.Mode().Perm()&0o111 != 0 {
			perm = 0o700
		}
		in, err := root.Open(childRel)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
		if err != nil {
			_ = in.Close()
			return err
		}
		_, cpErr := io.Copy(out, in)
		_ = in.Close()
		clErr := out.Close()
		if cpErr != nil {
			return cpErr
		}
		if clErr != nil {
			return clErr
		}
		if err := os.Chmod(target, perm); err != nil {
			return err
		}
	}
	return nil
}
