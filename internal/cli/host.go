package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/remote"
	"golang.org/x/crypto/ssh"
)

const (
	defaultRemoteTmuxSession = "curia-remote"
	defaultHostCheckTimeout  = 30 * time.Second
)

var (
	validHostAliasRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	validTmuxSessionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	validHostEnvKey    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

const hostHelpText = `usage: curia host <action> [options]

Manage and inspect remote SSH hosts configured in ~/.curia/config.json and ~/.ssh/config.

Actions:
  list   [--ssh-config PATH] [--json]                         list configured hosts & resolved SSH settings
  show   TARGET [--ssh-config PATH] [--json]                  show effective SSH resolution for an alias or target
  add    ALIAS TARGET [options]                               add or update a host alias in config.json
  remove ALIAS [--json]                                       remove a host alias from config.json
  check  TARGET [--dir DIR] [--timeout S] [--ssh-config PATH] [--json]
                                                              check remote SSH host readiness (zero Python required)
  sync   TARGET [--remote-dir DIR] [--bin PATH] [--ssh-config PATH] [--json]
                                                              verify/deploy static Go curia binary over SFTP

Aliases:
  ls -> list, info/resolve -> show, rm/delete -> remove
  curia host-check TARGET ... -> curia host check TARGET ...
`

// HostConfigEntry represents one normalized host alias entry from config.json["hosts"].
type HostConfigEntry struct {
	Alias        string            `json:"alias"`
	Target       string            `json:"target"`
	TmuxSession  string            `json:"tmux_session"`
	IdentityFile string            `json:"identity_file,omitempty"`
	Port         int               `json:"port,omitempty"`
	SSHOptions   []string          `json:"ssh_options,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
}

// ResolvedHostView merges config.json["hosts"] with internal/remote.SSHConfig resolution.
type ResolvedHostView struct {
	Alias                 string            `json:"alias,omitempty"`
	Target                string            `json:"target"`
	HostName              string            `json:"hostname"`
	User                  string            `json:"user"`
	Port                  int               `json:"port"`
	Address               string            `json:"address"`
	HostKey               string            `json:"host_key"`
	TmuxSession           string            `json:"tmux_session"`
	IdentityFiles         []string          `json:"identity_files,omitempty"`
	ProxyJump             []string          `json:"proxy_jump,omitempty"`
	ConnectTimeout        string            `json:"connect_timeout"`
	ServerAliveInterval   string            `json:"server_alive_interval"`
	StrictHostKeyChecking string            `json:"strict_host_key"`
	SSHOptions            []string          `json:"ssh_options,omitempty"`
	Env                   map[string]string `json:"env,omitempty"`
}

// HostToolStatus describes one remote CLI tool discovered during `host check`.
type HostToolStatus struct {
	Found   bool   `json:"found"`
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
}

// HostDirStatus describes the optional `--dir` check on the remote host.
type HostDirStatus struct {
	Path     string `json:"path"`
	Exists   bool   `json:"exists"`
	Writable bool   `json:"writable"`
}

// HostBridgeSockStatus describes the remote `~/.curia-remote/agent.sock` bridge socket state.
type HostBridgeSockStatus struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Live   bool   `json:"live"`
	Ready  bool   `json:"ready"`
}

// HostCheckResult is the structured output of `curia host check` / `curia host-check`.
type HostCheckResult struct {
	OK           bool                      `json:"ok"`
	Alias        string                    `json:"alias,omitempty"`
	Target       string                    `json:"target"`
	Address      string                    `json:"address,omitempty"`
	HostKey      string                    `json:"host_key,omitempty"`
	User         string                    `json:"user,omitempty"`
	Home         string                    `json:"home,omitempty"`
	HomeWritable bool                      `json:"home_writable"`
	OS           string                    `json:"os,omitempty"`
	Arch         string                    `json:"arch,omitempty"`
	Tools        map[string]HostToolStatus `json:"tools,omitempty"`
	BridgeSock   *HostBridgeSockStatus     `json:"bridge_sock,omitempty"`
	Dir          *HostDirStatus            `json:"dir,omitempty"`
	Missing      []string                  `json:"missing,omitempty"`
	Error        string                    `json:"error,omitempty"`
}

// runHost dispatches `curia host <action> ...`.
func runHost(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(hostHelpText)
		return 0
	}
	action := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	switch action {
	case "list", "ls":
		return runHostList(rest)
	case "show", "info", "resolve":
		return runHostShow(rest)
	case "add", "set":
		return runHostAdd(rest)
	case "remove", "rm", "delete":
		return runHostRemove(rest)
	case "check":
		return runHostCheck(rest)
	case "sync", "sync-bin":
		return runHostSync(rest)
	default:
		fmt.Fprintf(os.Stderr, "host: unknown action %q (expected list|show|add|remove|check|sync)\n", action)
		return 2
	}
}

func loadSSHConfig(path string) *remote.SSHConfig {
	if strings.TrimSpace(path) != "" {
		return remote.LoadSSHConfigFile(path, "")
	}
	return remote.LoadDefaultSSHConfig()
}

// resolveHostEntry resolves hostSpec against config.json["hosts"] aliases.
func resolveHostEntry(hostSpec string, cfg *config.Config) (HostConfigEntry, bool, error) {
	raw := strings.TrimSpace(hostSpec)
	entry := HostConfigEntry{
		Target:      raw,
		TmuxSession: defaultRemoteTmuxSession,
	}
	if raw == "" {
		return entry, false, fmt.Errorf("host target must not be empty")
	}
	if cfg != nil && cfg.Raw != nil {
		if hostsMap, ok := cfg.Raw["hosts"].(map[string]any); ok {
			if rawEntry, found := hostsMap[raw]; found {
				entry.Alias = raw
				switch v := rawEntry.(type) {
				case string:
					if s := strings.TrimSpace(v); s != "" {
						entry.Target = s
					}
				case map[string]any:
					for _, k := range []string{"target", "host", "ssh_target"} {
						if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
							entry.Target = strings.TrimSpace(s)
							break
						}
					}
					if s, ok := v["tmux_session"].(string); ok && strings.TrimSpace(s) != "" {
						ts := strings.TrimSpace(s)
						if err := validateTmuxSessionName(ts); err != nil {
							return entry, true, err
						}
						entry.TmuxSession = ts
					}
					if s, ok := v["identity_file"].(string); ok && strings.TrimSpace(s) != "" {
						entry.IdentityFile = strings.TrimSpace(s)
					} else if s, ok := v["key"].(string); ok && strings.TrimSpace(s) != "" {
						entry.IdentityFile = strings.TrimSpace(s)
					}
					switch p := v["port"].(type) {
					case float64:
						if int(p) > 0 {
							entry.Port = int(p)
						}
					case int:
						if p > 0 {
							entry.Port = p
						}
					case string:
						if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n > 0 {
							entry.Port = n
						}
					}
					if opts, ok := v["ssh_options"].([]any); ok {
						for _, o := range opts {
							if s, ok := o.(string); ok && strings.TrimSpace(s) != "" {
								entry.SSHOptions = append(entry.SSHOptions, strings.TrimSpace(s))
							}
						}
					} else if s, ok := v["ssh_options"].(string); ok && strings.TrimSpace(s) != "" {
						entry.SSHOptions = append(entry.SSHOptions, strings.TrimSpace(s))
					}
					if envMap, ok := v["env"].(map[string]any); ok && len(envMap) > 0 {
						clean, err := validateHostEnvMap(envMap)
						if err != nil {
							return entry, true, err
						}
						entry.Env = clean
					}
				}
				if err := remote.ValidateSSHTarget(entry.Target); err != nil {
					return entry, true, err
				}
				return entry, true, nil
			}
		}
	}
	if err := remote.ValidateSSHTarget(entry.Target); err != nil {
		return entry, false, err
	}
	return entry, false, nil
}

func resolveHostView(hostSpec string, cfg *config.Config, sshCfg *remote.SSHConfig) (ResolvedHostView, remote.ResolvedSSHConfig, HostConfigEntry, error) {
	entry, _, err := resolveHostEntry(hostSpec, cfg)
	if err != nil {
		return ResolvedHostView{}, remote.ResolvedSSHConfig{}, entry, err
	}
	if sshCfg == nil {
		sshCfg = remote.LoadDefaultSSHConfig()
	}
	resolved, err := sshCfg.Resolve(dialTargetForEntry(entry))
	if err != nil {
		return ResolvedHostView{}, remote.ResolvedSSHConfig{}, entry, err
	}
	if entry.IdentityFile != "" {
		exp := remote.ExpandTilde(entry.IdentityFile, "")
		found := false
		for _, idf := range resolved.IdentityFiles {
			if idf == exp {
				found = true
				break
			}
		}
		if !found {
			resolved.IdentityFiles = append([]string{exp}, resolved.IdentityFiles...)
		}
	}
	jumps := make([]string, len(resolved.ProxyJump))
	for i, j := range resolved.ProxyJump {
		jumps[i] = j.Raw
	}
	view := ResolvedHostView{
		Alias:                 entry.Alias,
		Target:                entry.Target,
		HostName:              resolved.HostName,
		User:                  resolved.User,
		Port:                  resolved.Port,
		Address:               resolved.Address(),
		HostKey:               resolved.CanonicalHostKey(),
		TmuxSession:           entry.TmuxSession,
		IdentityFiles:         resolved.IdentityFiles,
		ProxyJump:             jumps,
		ConnectTimeout:        resolved.ConnectTimeout.String(),
		ServerAliveInterval:   resolved.ServerAliveInterval.String(),
		StrictHostKeyChecking: resolved.StrictHostKeyChecking,
		SSHOptions:            entry.SSHOptions,
		Env:                   entry.Env,
	}
	return view, resolved, entry, nil
}

func buildDialOptionsForHost(sshCfg *remote.SSHConfig, entry HostConfigEntry) remote.DialOptions {
	opts := remote.DialOptions{SSHConfig: sshCfg}
	if entry.IdentityFile != "" {
		exp := remote.ExpandTilde(entry.IdentityFile, "")
		if raw, err := os.ReadFile(exp); err == nil {
			if signer, perr := ssh.ParsePrivateKey(raw); perr == nil {
				opts.ExtraAuthMethods = append(opts.ExtraAuthMethods, ssh.PublicKeys(signer))
			}
		}
	}
	return opts
}

func dialTargetForEntry(entry HostConfigEntry) string {
	if entry.Port <= 0 {
		return entry.Target
	}
	// If target does not already specify an explicit port, append :port so DialSSH
	// uses the config.json port override while keeping SSHConfig alias resolution.
	u, h, p, err := remote.ParseTargetSpec(entry.Target)
	if err != nil || p > 0 {
		return entry.Target
	}
	var b strings.Builder
	if u != "" {
		b.WriteString(u)
		b.WriteByte('@')
	}
	if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
		fmt.Fprintf(&b, "[%s]:%d", h, entry.Port)
	} else {
		fmt.Fprintf(&b, "%s:%d", h, entry.Port)
	}
	return b.String()
}

// ---------- host list ----------

func runHostList(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"json": true},
		map[string]bool{"ssh-config": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "host list: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia host list [--ssh-config PATH] [--json]")
		return 0
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	sshCfg := loadSSHConfig(pa.values["ssh-config"])

	var aliases []string
	if rawHosts, ok := cfg.Raw["hosts"].(map[string]any); ok {
		for k := range rawHosts {
			aliases = append(aliases, k)
		}
	}
	sort.Strings(aliases)

	views := make([]ResolvedHostView, 0, len(aliases))
	var errs []map[string]string
	for _, alias := range aliases {
		v, _, _, verr := resolveHostView(alias, cfg, sshCfg)
		if verr != nil {
			errs = append(errs, map[string]string{"alias": alias, "error": verr.Error()})
			continue
		}
		views = append(views, v)
	}

	if pa.bools["json"] {
		out := map[string]any{
			"hosts": views,
		}
		if len(errs) > 0 {
			out["errors"] = errs
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return 0
	}

	if len(views) == 0 && len(errs) == 0 {
		fmt.Println(cfg.Tr(
			"未配置远端主机（可用 `curia host add <alias> <user@host>` 添加）。",
			"No remote hosts configured (use `curia host add <alias> <user@host>` to add one).",
		))
		return 0
	}
	for _, v := range views {
		jumpNote := ""
		if len(v.ProxyJump) > 0 {
			jumpNote = "  via " + strings.Join(v.ProxyJump, ",")
		}
		fmt.Printf("%-16s  %-28s  %s@%s  tmux:%s%s\n",
			v.Alias, v.Target, v.User, v.Address, v.TmuxSession, jumpNote)
	}
	for _, e := range errs {
		fmt.Fprintf(os.Stderr, "  [error] %s: %s\n", e["alias"], e["error"])
	}
	return 0
}

// ---------- host show ----------

func runHostShow(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"json": true},
		map[string]bool{"ssh-config": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "host show: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia host show TARGET [--ssh-config PATH] [--json]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	home := config.DefaultHome()
	cfg := config.Load(home)
	sshCfg := loadSSHConfig(pa.values["ssh-config"])

	view, _, _, err := resolveHostView(pa.pos[0], cfg, sshCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "host show %q: %v\n", pa.pos[0], err)
		return 1
	}
	if pa.bools["json"] {
		b, _ := json.MarshalIndent(view, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	aliasSuffix := ""
	if view.Alias != "" && view.Alias != view.Target {
		aliasSuffix = fmt.Sprintf(" (alias %s)", view.Alias)
	}
	fmt.Printf("host %s%s:\n", view.Target, aliasSuffix)
	fmt.Printf("  address:        %s\n", view.Address)
	fmt.Printf("  user:           %s\n", view.User)
	fmt.Printf("  host_key:       %s\n", view.HostKey)
	fmt.Printf("  tmux_session:   %s\n", view.TmuxSession)
	fmt.Printf("  strict_hostkey: %s\n", view.StrictHostKeyChecking)
	fmt.Printf("  timeout:        %s (keepalive %s)\n", view.ConnectTimeout, view.ServerAliveInterval)
	if len(view.IdentityFiles) > 0 {
		fmt.Printf("  identity_files: %s\n", strings.Join(view.IdentityFiles, ", "))
	}
	if len(view.ProxyJump) > 0 {
		fmt.Printf("  proxy_jump:     %s\n", strings.Join(view.ProxyJump, " -> "))
	}
	if len(view.Env) > 0 {
		keys := make([]string, 0, len(view.Env))
		for k := range view.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Printf("  env_keys:       %s\n", strings.Join(keys, ", "))
	}
	return 0
}

// ---------- host add ----------

func runHostAdd(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"force": true, "json": true},
		map[string]bool{"port": true, "identity": true, "tmux-session": true, "ssh-option": true, "env": true},
		map[string]string{"-p": "port", "-i": "identity", "-f": "force"},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "host add: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) < 2 {
		fmt.Println("usage: curia host add ALIAS TARGET [--port N] [--identity FILE] [--tmux-session NAME] [--ssh-option OPT] [--env K=V] [--force] [--json]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	alias := strings.TrimSpace(pa.pos[0])
	target := strings.TrimSpace(pa.pos[1])
	if !validHostAliasRE.MatchString(alias) {
		fmt.Fprintf(os.Stderr, "host add: invalid alias %q (must match ^[a-z0-9][a-z0-9._-]{0,63}$)\n", alias)
		return 2
	}
	if err := remote.ValidateSSHTarget(target); err != nil {
		fmt.Fprintf(os.Stderr, "host add: %v\n", err)
		return 2
	}

	var port int
	if pa.hasVal["port"] {
		p, perr := strconv.Atoi(strings.TrimSpace(pa.values["port"]))
		if perr != nil || p <= 0 || p > 65535 {
			fmt.Fprintf(os.Stderr, "host add: invalid --port %q (expected 1..65535)\n", pa.values["port"])
			return 2
		}
		port = p
	}

	if pa.hasVal["tmux-session"] {
		ts := strings.TrimSpace(pa.values["tmux-session"])
		if err := validateTmuxSessionName(ts); err != nil {
			fmt.Fprintf(os.Stderr, "host add: %v\n", err)
			return 2
		}
	}

	envMap := map[string]string{}
	for _, rawKV := range pa.multi["env"] {
		k, v, ok := strings.Cut(rawKV, "=")
		if !ok {
			fmt.Fprintf(os.Stderr, "host add: --env %q must be KEY=VALUE\n", rawKV)
			return 2
		}
		if err := validateHostEnvPair(k, v); err != nil {
			fmt.Fprintf(os.Stderr, "host add: %v\n", err)
			return 2
		}
		envMap[k] = v
	}

	home := config.DefaultHome()
	rawCfg, err := readRawConfigFile(home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "host add: read config.json: %v\n", err)
		return 1
	}
	hostsMap, _ := rawCfg["hosts"].(map[string]any)
	if hostsMap == nil {
		hostsMap = map[string]any{}
	}
	if _, exists := hostsMap[alias]; exists && !pa.bools["force"] {
		fmt.Fprintf(os.Stderr, "host add: alias %q already exists (use --force to overwrite)\n", alias)
		return 1
	}

	hasExtra := port > 0 || pa.hasVal["identity"] || pa.hasVal["tmux-session"] || len(pa.multi["ssh-option"]) > 0 || len(envMap) > 0
	if !hasExtra {
		hostsMap[alias] = target
	} else {
		obj := map[string]any{"target": target}
		if port > 0 {
			obj["port"] = port
		}
		if idf := strings.TrimSpace(pa.values["identity"]); idf != "" {
			obj["identity_file"] = idf
		}
		if ts := strings.TrimSpace(pa.values["tmux-session"]); ts != "" {
			obj["tmux_session"] = ts
		}
		if len(pa.multi["ssh-option"]) > 0 {
			obj["ssh_options"] = pa.multi["ssh-option"]
		}
		if len(envMap) > 0 {
			obj["env"] = envMap
		}
		hostsMap[alias] = obj
	}
	rawCfg["hosts"] = hostsMap

	if err := writeRawConfigFile(home, rawCfg); err != nil {
		fmt.Fprintf(os.Stderr, "host add: write config.json: %v\n", err)
		return 1
	}

	if pa.bools["json"] {
		b, _ := json.MarshalIndent(map[string]any{
			"ok":     true,
			"alias":  alias,
			"target": target,
			"entry":  hostsMap[alias],
		}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("saved host %s -> %s\n", alias, target)
	return 0
}

// ---------- host remove ----------

func runHostRemove(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"json": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "host remove: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia host remove ALIAS [--json]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	alias := strings.TrimSpace(pa.pos[0])
	home := config.DefaultHome()
	rawCfg, err := readRawConfigFile(home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "host remove: read config.json: %v\n", err)
		return 1
	}
	hostsMap, _ := rawCfg["hosts"].(map[string]any)
	if hostsMap == nil {
		fmt.Fprintf(os.Stderr, "host remove: alias %q not found\n", alias)
		return 1
	}
	if _, exists := hostsMap[alias]; !exists {
		fmt.Fprintf(os.Stderr, "host remove: alias %q not found\n", alias)
		return 1
	}
	delete(hostsMap, alias)
	rawCfg["hosts"] = hostsMap
	if err := writeRawConfigFile(home, rawCfg); err != nil {
		fmt.Fprintf(os.Stderr, "host remove: write config.json: %v\n", err)
		return 1
	}
	if pa.bools["json"] {
		b, _ := json.MarshalIndent(map[string]any{"ok": true, "removed": alias}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("removed host %s\n", alias)
	return 0
}

// ---------- host check / host-check ----------

// zeroPythonHostProbeScript is a pure POSIX sh probe executed over SSH with
// ZERO Python dependency on the remote host.
const zeroPythonHostProbeScript = `PATH="$HOME/.local/bin:$HOME/.curia-remote/bin:$PATH"
export PATH
echo "CURIA_USER=${USER:-$(id -un 2>/dev/null || true)}"
echo "CURIA_HOME_DIR=$HOME"
if [ -w "$HOME" ]; then echo "CURIA_HOME_WRITABLE=1"; else echo "CURIA_HOME_WRITABLE=0"; fi
echo "CURIA_UNAME=$(uname -s) $(uname -m)"
for t in tmux git claude codex agy agent curia; do
  p=$(command -v "$t" 2>/dev/null || true)
  if [ -n "$p" ]; then
    if v=$("$p" --version 2>/dev/null) && [ -n "$v" ]; then
      v=$(printf '%s\n' "$v" | head -n 1)
    elif v=$("$p" -V 2>/dev/null) && [ -n "$v" ]; then
      v=$(printf '%s\n' "$v" | head -n 1)
    else
      v=""
    fi
    printf 'CURIA_TOOL=%s\t1\t%s\t%s\n' "$t" "$p" "$v"
  else
    printf 'CURIA_TOOL=%s\t0\t\t\n' "$t"
  fi
done
sock="$HOME/.curia-remote/agent.sock"
if [ -S "$sock" ]; then
  sock_exists=1
  sock_live=0
  if command -v pgrep >/dev/null 2>&1 && pgrep -f '(^|/)curia[[:space:]]+remote-agent([[:space:]]|$)' >/dev/null 2>&1; then
    sock_live=1
  elif command -v ps >/dev/null 2>&1 && command -v grep >/dev/null 2>&1 && ps -eo args 2>/dev/null | grep -E '(^|/)curia[[:space:]]+remote-agent([[:space:]]|$)' | grep -v grep >/dev/null 2>&1; then
    sock_live=1
  fi
else
  sock_exists=0
  sock_live=0
fi
printf 'CURIA_BRIDGE_SOCK=%s\t%s\t%s\n' "$sock" "$sock_exists" "$sock_live"
if [ -n "$1" ]; then
  d="$1"
  case "$d" in
    "~") d="$HOME" ;;
    "~/"*) d="$HOME/${d#~/}" ;;
  esac
  if [ -d "$d" ]; then de=1; else de=0; fi
  if [ -d "$d" ] && [ -w "$d" ]; then dw=1; else dw=0; fi
  printf 'CURIA_DIR=%s\t%s\t%s\n' "$d" "$de" "$dw"
fi
`

func parseHostProbeOutput(out string, alias, target, address, hostKey string) HostCheckResult {
	res := HostCheckResult{
		Alias:   alias,
		Target:  target,
		Address: address,
		HostKey: hostKey,
		Tools:   map[string]HostToolStatus{},
	}
	for _, rawLine := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "CURIA_USER="):
			res.User = strings.TrimPrefix(line, "CURIA_USER=")
		case strings.HasPrefix(line, "CURIA_HOME_DIR="):
			res.Home = strings.TrimPrefix(line, "CURIA_HOME_DIR=")
		case strings.HasPrefix(line, "CURIA_HOME_WRITABLE="):
			res.HomeWritable = strings.TrimPrefix(line, "CURIA_HOME_WRITABLE=") == "1"
		case strings.HasPrefix(line, "CURIA_UNAME="):
			fields := strings.Fields(strings.TrimPrefix(line, "CURIA_UNAME="))
			if len(fields) >= 2 {
				if goos, goarch, err := remote.MapUnameToGoPlatform(fields[0], fields[1]); err == nil {
					res.OS = goos
					res.Arch = goarch
				} else {
					res.OS = strings.ToLower(fields[0])
					res.Arch = strings.ToLower(fields[1])
				}
			}
		case strings.HasPrefix(line, "CURIA_TOOL="):
			parts := strings.SplitN(strings.TrimPrefix(line, "CURIA_TOOL="), "\t", 4)
			if len(parts) >= 2 {
				st := HostToolStatus{Found: parts[1] == "1"}
				if len(parts) >= 3 {
					st.Path = strings.TrimSpace(parts[2])
				}
				if len(parts) >= 4 {
					st.Version = strings.TrimSpace(parts[3])
				}
				res.Tools[parts[0]] = st
			}
		case strings.HasPrefix(line, "CURIA_BRIDGE_SOCK="):
			parts := strings.SplitN(strings.TrimPrefix(line, "CURIA_BRIDGE_SOCK="), "\t", 3)
			if len(parts) == 3 {
				exists := parts[1] == "1"
				live := parts[2] == "1"
				res.BridgeSock = &HostBridgeSockStatus{
					Path:   parts[0],
					Exists: exists,
					Live:   live,
					Ready:  exists && live,
				}
			}
		case strings.HasPrefix(line, "CURIA_DIR="):
			parts := strings.SplitN(strings.TrimPrefix(line, "CURIA_DIR="), "\t", 3)
			if len(parts) == 3 {
				res.Dir = &HostDirStatus{
					Path:     parts[0],
					Exists:   parts[1] == "1",
					Writable: parts[2] == "1",
				}
			}
		}
	}

	// Zero-Python readiness criteria: tmux + git + writable $HOME (+ writable --dir when specified).
	for _, reqTool := range []string{"tmux", "git"} {
		if !res.Tools[reqTool].Found {
			res.Missing = append(res.Missing, reqTool)
		}
	}
	dirOK := true
	if res.Dir != nil {
		dirOK = res.Dir.Exists && res.Dir.Writable
	}
	res.OK = len(res.Missing) == 0 && res.HomeWritable && dirOK
	return res
}

// runRemoteHostCheck executes the zero-Python POSIX probe over an SSH client.
func runRemoteHostCheck(ctx context.Context, client *ssh.Client, remoteDir, alias, target, address, hostKey string) HostCheckResult {
	sess, err := client.NewSession()
	if err != nil {
		return HostCheckResult{
			OK:      false,
			Alias:   alias,
			Target:  target,
			Address: address,
			HostKey: hostKey,
			Error:   fmt.Sprintf("open ssh session: %v", err),
		}
	}
	defer sess.Close()

	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr
	sess.Stdin = strings.NewReader(zeroPythonHostProbeScript)

	cmd := "sh -s -- ''"
	if strings.TrimSpace(remoteDir) != "" {
		cmd = "sh -s -- " + agents.ShellQuote(strings.TrimSpace(remoteDir))
	}

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(cmd)
	}()

	select {
	case <-ctx.Done():
		_ = sess.Close()
		return HostCheckResult{
			OK:      false,
			Alias:   alias,
			Target:  target,
			Address: address,
			HostKey: hostKey,
			Error:   fmt.Sprintf("probe timed out: %v", ctx.Err()),
		}
	case runErr := <-done:
		if runErr != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = strings.TrimSpace(stdout.String())
			}
			if msg == "" {
				msg = runErr.Error()
			}
			return HostCheckResult{
				OK:      false,
				Alias:   alias,
				Target:  target,
				Address: address,
				HostKey: hostKey,
				Error:   msg,
			}
		}
	}
	return parseHostProbeOutput(stdout.String(), alias, target, address, hostKey)
}

func runHostCheck(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"json": true},
		map[string]bool{"dir": true, "ssh-config": true, "timeout": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "host-check: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia host check TARGET [--dir DIR] [--timeout SECS] [--ssh-config PATH] [--json]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	timeout := defaultHostCheckTimeout
	if pa.hasVal["timeout"] {
		sec, perr := strconv.Atoi(strings.TrimSpace(pa.values["timeout"]))
		if perr != nil || sec <= 0 {
			fmt.Fprintf(os.Stderr, "host-check: invalid --timeout %q\n", pa.values["timeout"])
			return 2
		}
		timeout = time.Duration(sec) * time.Second
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	sshCfg := loadSSHConfig(pa.values["ssh-config"])

	view, _, entry, err := resolveHostView(pa.pos[0], cfg, sshCfg)
	if err != nil {
		if pa.bools["json"] {
			b, _ := json.MarshalIndent(HostCheckResult{OK: false, Target: pa.pos[0], Error: err.Error()}, "", "  ")
			fmt.Println(string(b))
		} else {
			fmt.Fprintf(os.Stderr, "host-check %q: %v\n", pa.pos[0], err)
		}
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	bundle, _, dialErr := remote.DialSSH(ctx, dialTargetForEntry(entry), buildDialOptionsForHost(sshCfg, entry))
	if dialErr != nil {
		res := HostCheckResult{
			OK:      false,
			Alias:   view.Alias,
			Target:  view.Target,
			Address: view.Address,
			HostKey: view.HostKey,
			Error:   dialErr.Error(),
		}
		return emitHostCheckResult(res, pa.bools["json"])
	}
	defer bundle.Close()

	res := runRemoteHostCheck(ctx, bundle.Client, pa.values["dir"], view.Alias, view.Target, view.Address, view.HostKey)
	return emitHostCheckResult(res, pa.bools["json"])
}

func emitHostCheckResult(res HostCheckResult, asJSON bool) int {
	if asJSON {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		if !res.OK {
			return 1
		}
		return 0
	}
	if !res.OK && res.Error != "" {
		fmt.Printf("host-check %s: FAILED — %s\n", res.Target, res.Error)
		return 1
	}
	aliasNote := ""
	if res.Alias != "" && res.Alias != res.Target {
		aliasNote = fmt.Sprintf(" (alias %s)", res.Alias)
	}
	fmt.Printf("host-check %s%s:\n", res.Target, aliasNote)
	writableStr := "NOT writable"
	if res.HomeWritable {
		writableStr = "writable"
	}
	platNote := ""
	if res.OS != "" && res.Arch != "" {
		platNote = fmt.Sprintf("  platform: %s/%s", res.OS, res.Arch)
	}
	fmt.Printf("  user: %s  home: %s (%s)%s\n", orQuestion(res.User), orQuestion(res.Home), writableStr, platNote)

	for _, tool := range []string{"tmux", "git", "claude", "codex", "agy", "agent", "curia"} {
		info := res.Tools[tool]
		if info.Found {
			ver := ""
			if info.Version != "" {
				ver = " (" + info.Version + ")"
			}
			fmt.Printf("  [ok]      %s: %s%s\n", tool, info.Path, ver)
		} else {
			fmt.Printf("  [missing] %s\n", tool)
		}
	}
	if res.BridgeSock != nil {
		if res.BridgeSock.Ready {
			fmt.Printf("  [ok]      bridge_sock: %s (ready)\n", res.BridgeSock.Path)
		} else if res.BridgeSock.Exists {
			fmt.Printf("  [warn]    bridge_sock: %s (stale socket; run `curia daemon start` locally)\n", res.BridgeSock.Path)
		} else {
			fmt.Printf("  [missing] bridge_sock: %s (not connected; run `curia daemon start` locally — auto-started on remote spawn)\n", res.BridgeSock.Path)
		}
	}
	if res.Dir != nil {
		mark := "error"
		detail := "does not exist"
		if res.Dir.Exists && res.Dir.Writable {
			mark = "ok"
			detail = "exists, writable"
		} else if res.Dir.Exists {
			detail = "exists, NOT writable"
		}
		fmt.Printf("  [%-7s] dir %s: %s\n", mark, res.Dir.Path, detail)
	}
	if !res.OK {
		why := "directory/permission check failed"
		if len(res.Missing) > 0 {
			why = "missing " + strings.Join(res.Missing, ", ")
		}
		fmt.Printf("NOT READY: %s\n", why)
		return 1
	}
	fmt.Println("READY")
	return 0
}

func orQuestion(s string) string {
	if strings.TrimSpace(s) == "" {
		return "?"
	}
	return s
}

// ---------- host sync ----------

func runHostSync(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"json": true},
		map[string]bool{"remote-dir": true, "bin": true, "ssh-config": true, "timeout": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "host sync: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia host sync TARGET [--remote-dir DIR] [--bin PATH] [--timeout SECS] [--ssh-config PATH] [--json]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}

	timeout := 2 * time.Minute
	if pa.hasVal["timeout"] {
		sec, perr := strconv.Atoi(strings.TrimSpace(pa.values["timeout"]))
		if perr != nil || sec <= 0 {
			fmt.Fprintf(os.Stderr, "host sync: invalid --timeout %q\n", pa.values["timeout"])
			return 2
		}
		timeout = time.Duration(sec) * time.Second
	}

	remoteDir := ""
	if pa.hasVal["remote-dir"] {
		rd, rerr := validateRemoteDirPath(pa.values["remote-dir"])
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "host sync: %v\n", rerr)
			return 2
		}
		remoteDir = rd
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	sshCfg := loadSSHConfig(pa.values["ssh-config"])

	view, _, entry, err := resolveHostView(pa.pos[0], cfg, sshCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "host sync %q: %v\n", pa.pos[0], err)
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	bundle, _, err := remote.DialSSH(ctx, dialTargetForEntry(entry), buildDialOptionsForHost(sshCfg, entry))
	if err != nil {
		fmt.Fprintf(os.Stderr, "host sync %s: dial: %v\n", view.Target, err)
		return 1
	}
	defer bundle.Close()

	var provider remote.BinaryProvider = remote.DefaultBinaryProvider{}
	if binPath := pa.values["bin"]; binPath != "" {
		provider = remote.BinaryProviderFunc(func(_, _ string) (string, error) {
			return binPath, nil
		})
	}
	var onProgress func(remote.DeployProgress)
	printedProgress := false
	if !pa.bools["json"] {
		started := time.Now()
		lastPrint := time.Time{}
		onProgress = func(p remote.DeployProgress) {
			now := time.Now()
			if !p.Done && !lastPrint.IsZero() && now.Sub(lastPrint) < 500*time.Millisecond {
				return
			}
			lastPrint = now
			pct := 0
			if p.TotalBytes > 0 {
				pct = int(p.BytesSent * 100 / p.TotalBytes)
				if pct > 100 {
					pct = 100
				}
			}
			elapsed := now.Sub(started).Seconds()
			rateStr := ""
			if elapsed > 0.1 && p.WireBytesSent > 0 {
				rateStr = fmt.Sprintf(", %.1f MiB/s", float64(p.WireBytesSent)/(1024*1024)/elapsed)
			}
			fmt.Fprintf(os.Stderr, "\rhost sync %s: uploading via %s %.1f/%.1f MiB (%d%%%s)   ",
				view.Target, p.Method,
				float64(p.BytesSent)/(1024*1024),
				float64(p.TotalBytes)/(1024*1024),
				pct, rateStr)
			printedProgress = true
		}
	}
	res, err := remote.EnsureRemoteBinary(ctx, bundle.Client, remote.DeployOptions{
		RemoteDir:  remoteDir,
		Version:    Version,
		Provider:   provider,
		OnProgress: onProgress,
	})
	if printedProgress {
		fmt.Fprintln(os.Stderr)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "host sync %s: %v\n", view.Target, err)
		return 1
	}

	hooksRes, hooksErr := remote.SyncRemoteHooks(ctx, bundle.Client, remote.SyncHooksOptions{
		RemoteBin: res.RemoteBinaryPath,
	})
	if hooksErr != nil {
		fmt.Fprintf(os.Stderr, "host sync %s: sync remote hooks: %v\n", view.Target, hooksErr)
		return 1
	}

	if pa.bools["json"] {
		out := map[string]any{
			"RemoteOS":         res.RemoteOS,
			"RemoteArch":       res.RemoteArch,
			"RemoteBinaryPath": res.RemoteBinaryPath,
			"SHA256":           res.SHA256,
			"Skipped":          res.Skipped,
			"BytesTransferred": res.BytesTransferred,
			"Method":           res.Method,
			"hooks":            hooksRes,
		}
		if res.WireBytes > 0 {
			out["WireBytes"] = res.WireBytes
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	verb := "synced"
	if res.Skipped {
		verb = "up-to-date"
	} else if res.Method != "" {
		verb = fmt.Sprintf("synced (%s, %.1f MiB wire)", res.Method, float64(res.WireBytes)/(1024*1024))
	}
	fmt.Printf("host sync %s (%s/%s): %s -> %s (%s)\n",
		view.Target, res.RemoteOS, res.RemoteArch, verb, res.RemoteBinaryPath, res.SHA256[:min(12, len(res.SHA256))])
	if hooksRes != nil && (len(hooksRes.Updated) > 0 || len(hooksRes.Migrated) > 0) {
		extra := ""
		if len(hooksRes.Migrated) > 0 {
			extra = fmt.Sprintf(" (migrated legacy: %s)", strings.Join(hooksRes.Migrated, ", "))
		}
		fmt.Printf("host sync %s: hooks updated (%s)%s\n", view.Target, strings.Join(hooksRes.Updated, ", "), extra)
	}
	return 0
}

// ---------- config.json persistence & validation ----------

func validateTmuxSessionName(name string) error {
	if !validTmuxSessionRE.MatchString(name) {
		return fmt.Errorf("invalid --tmux-session %q (must match ^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$; no spaces, control chars, ':' or '.')", name)
	}
	return nil
}

func validateRemoteDirPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("invalid --remote-dir: must not be empty")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid --remote-dir %q: contains control character", raw)
		}
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return "", fmt.Errorf("invalid --remote-dir %q: literal '~' is not expanded over SFTP; pass a path relative to remote home (e.g. .curia-remote) or an absolute path", raw)
	}
	for _, seg := range strings.Split(strings.ReplaceAll(p, `\`, "/"), "/") {
		if seg == ".." {
			return "", fmt.Errorf("invalid --remote-dir %q: path traversal '..' is forbidden", raw)
		}
	}
	cleaned := filepath.ToSlash(filepath.Clean(p))
	if cleaned == "/" || cleaned == "." || cleaned == "" {
		return "", fmt.Errorf("invalid --remote-dir %q: refusing to target root or home root directory", raw)
	}
	return cleaned, nil
}

func validateHostEnvPair(k, v string) error {
	if !validHostEnvKey.MatchString(k) {
		return fmt.Errorf("invalid environment variable name %q", k)
	}
	if agents.IsProtectedEnvKey(k) {
		return fmt.Errorf("protected environment variable %q cannot be overridden in host config", k)
	}
	if strings.ContainsRune(v, 0) {
		return fmt.Errorf("invalid environment variable value for %q: contains NUL", k)
	}
	return nil
}

func validateHostEnvMap(raw map[string]any) (map[string]string, error) {
	clean := make(map[string]string, len(raw))
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("invalid environment variable value for %q: must be string", k)
		}
		if err := validateHostEnvPair(k, s); err != nil {
			return nil, err
		}
		clean[k] = s
	}
	return clean, nil
}

func readRawConfigFile(home string) (map[string]any, error) {
	path := filepath.Join(home, "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	if strings.TrimSpace(string(data)) == "" {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func writeRawConfigFile(home string, m map[string]any) error {
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	path := filepath.Join(home, "config.json")
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := fmt.Sprintf("%s.curia-tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
