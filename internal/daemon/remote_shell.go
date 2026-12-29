package daemon

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/remote"
)

func posixSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// resolveRemoteShellTarget resolves a remote interactive shell request's host/host_alias
// against config.json["hosts"], supporting:
//   - alias in host_alias (e.g. host="gce-dev", host_alias="gce")
//   - alias directly in host (e.g. host="gce", host_alias="")
//   - unique target match in config.json["hosts"] when caller only passes resolved target
//   - direct SSH target or ~/.ssh/config alias (e.g. "dev@51.161.160.169", "gce-dev")
//
// Rejects option-injection targets (leading '-', whitespace, control chars) with BadRequestError.
func resolveRemoteShellTarget(host, hostAlias string, cfg *config.Config) (resolvedRemoteTarget, error) {
	rawHost := strings.TrimSpace(host)
	rawAlias := strings.TrimSpace(hostAlias)
	if strings.ContainsAny(rawAlias, "\x00\r\n") {
		return resolvedRemoteTarget{}, &BadRequestError{Msg: "invalid host_alias: control characters are not allowed"}
	}
	if rawHost == "" && rawAlias == "" {
		return resolvedRemoteTarget{}, &BadRequestError{Msg: "remote host is required"}
	}

	var hostsMap map[string]any
	if cfg != nil && cfg.Raw != nil {
		hostsMap, _ = cfg.Raw["hosts"].(map[string]any)
	}

	// 1. Prefer explicit host_alias when it exists in config.json["hosts"].
	if rawAlias != "" && hostsMap != nil {
		if _, found := hostsMap[rawAlias]; found {
			rt, err := resolveRemoteTargetSpec(rawAlias, cfg)
			if err != nil {
				return rt, &BadRequestError{Msg: err.Error()}
			}
			rt.Alias = rawAlias
			return rt, nil
		}
	}

	// 2. Next check whether host itself is a configured alias in config.json["hosts"].
	if rawHost != "" && hostsMap != nil {
		if _, found := hostsMap[rawHost]; found {
			rt, err := resolveRemoteTargetSpec(rawHost, cfg)
			if err != nil {
				return rt, &BadRequestError{Msg: err.Error()}
			}
			if rawAlias != "" {
				rt.Alias = rawAlias
			} else {
				rt.Alias = rawHost
			}
			return rt, nil
		}
	}

	// 3. Fall back to direct host target (if alias was removed or direct user@host was given).
	targetSpec := rawHost
	if targetSpec == "" {
		targetSpec = rawAlias
	}
	rt, err := resolveRemoteTargetSpec(targetSpec, cfg)
	if err != nil {
		return rt, &BadRequestError{Msg: err.Error()}
	}

	// If no explicit alias matched, inherit port/identity_file/ssh_options when config.json["hosts"]
	// has a single unambiguous alias pointing to the exact same target.
	if rawHost != "" && hostsMap != nil {
		var (
			matched    resolvedRemoteTarget
			matchCount int
		)
		for alias := range hostsMap {
			cand, cerr := resolveRemoteTargetSpec(alias, cfg)
			if cerr != nil {
				continue
			}
			if cand.Target == rt.Target {
				matched = cand
				matchCount++
			}
		}
		if matchCount == 1 {
			rt.Port = matched.Port
			rt.IdentityFile = matched.IdentityFile
			rt.SSHOptions = matched.SSHOptions
		}
	}

	if rawAlias != "" && rawAlias != rt.Target {
		rt.Alias = rawAlias
	}
	return rt, nil
}

// buildRemoteShellInitCommand builds the POSIX remote shell startup command that attempts to
// `cd` into remoteCWD and gracefully falls back to remote $HOME before exec'ing the user's
// interactive login shell. Returns "" when remoteCWD is empty or refers to remote $HOME
// (letting ssh start the default interactive login shell directly).
func buildRemoteShellInitCommand(remoteCWD string) (string, error) {
	if strings.ContainsAny(remoteCWD, "\x00\r\n") {
		return "", &BadRequestError{Msg: "invalid remote cwd: control characters are not allowed"}
	}
	trimmed := strings.TrimSpace(remoteCWD)
	if trimmed == "" || trimmed == "~" || trimmed == "$HOME" || trimmed == "${HOME}" {
		return "", nil
	}

	var cdExpr string
	switch {
	case strings.HasPrefix(trimmed, "~/"):
		rest := trimmed[2:]
		if rest == "" {
			return "", nil
		}
		cdExpr = `"$HOME"/` + posixSingleQuote(rest)
	case strings.HasPrefix(trimmed, "$HOME/"):
		rest := trimmed[len("$HOME/"):]
		if rest == "" {
			return "", nil
		}
		cdExpr = `"$HOME"/` + posixSingleQuote(rest)
	case strings.HasPrefix(trimmed, "${HOME}/"):
		rest := trimmed[len("${HOME}/"):]
		if rest == "" {
			return "", nil
		}
		cdExpr = `"$HOME"/` + posixSingleQuote(rest)
	default:
		cdExpr = posixSingleQuote(trimmed)
	}

	return fmt.Sprintf(`cd -- %s 2>/dev/null || cd; exec "${SHELL:-/bin/sh}" -l`, cdExpr), nil
}

// buildRemoteShellCommand constructs a safe exec.Command argv for opening an interactive SSH
// terminal to rt, optionally cd'ing into remoteCWD. Never invokes a local shell.
func buildRemoteShellCommand(rt resolvedRemoteTarget, remoteCWD, sshConfigPath string) ([]string, error) {
	usr, hostOnly, explicitPort, err := remote.ParseTargetSpec(rt.Target)
	if err != nil {
		return nil, &BadRequestError{Msg: err.Error()}
	}
	dest := hostOnly
	if usr != "" {
		dest = usr + "@" + hostOnly
	}
	if err := remote.ValidateSSHTarget(dest); err != nil {
		return nil, &BadRequestError{Msg: err.Error()}
	}

	port := explicitPort
	if port <= 0 {
		port = rt.Port
	}
	if port < 0 || port > 65535 {
		return nil, &BadRequestError{Msg: fmt.Sprintf("invalid ssh port: %d", port)}
	}

	argv := []string{"ssh", "-t"}
	if cfgPath := strings.TrimSpace(sshConfigPath); cfgPath != "" {
		if strings.ContainsAny(cfgPath, "\x00\r\n") {
			return nil, &BadRequestError{Msg: "invalid ssh config path"}
		}
		argv = append(argv, "-F", cfgPath)
	}

	// Apply user-configured ssh_options before defaults (OpenSSH uses first-match-wins).
	for i := 0; i < len(rt.SSHOptions); i++ {
		opt := strings.TrimSpace(rt.SSHOptions[i])
		if opt == "" {
			continue
		}
		if strings.ContainsAny(opt, "\x00\r\n") {
			return nil, &BadRequestError{Msg: fmt.Sprintf("invalid ssh_option %q", opt)}
		}
		switch {
		case opt == "-o" && i+1 < len(rt.SSHOptions):
			val := strings.TrimSpace(rt.SSHOptions[i+1])
			i++
			if val != "" {
				if strings.ContainsAny(val, "\x00\r\n") {
					return nil, &BadRequestError{Msg: fmt.Sprintf("invalid ssh_option %q", val)}
				}
				argv = append(argv, "-o", val)
			}
		case strings.HasPrefix(opt, "-o") && len(opt) > 2:
			val := strings.TrimSpace(opt[2:])
			if val != "" {
				argv = append(argv, "-o", val)
			}
		case !strings.HasPrefix(opt, "-") && strings.Contains(opt, "="):
			argv = append(argv, "-o", opt)
		}
	}

	argv = append(argv,
		"-o", "ControlMaster=no",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
	)
	if port > 0 {
		argv = append(argv, "-p", strconv.Itoa(port))
	}
	if idf := strings.TrimSpace(rt.IdentityFile); idf != "" {
		if strings.ContainsAny(idf, "\x00\r\n") {
			return nil, &BadRequestError{Msg: "invalid identity_file"}
		}
		argv = append(argv, "-i", remote.ExpandTilde(idf, ""))
	}

	argv = append(argv, "--", dest)

	remoteInitCmd, err := buildRemoteShellInitCommand(remoteCWD)
	if err != nil {
		return nil, err
	}
	if remoteInitCmd != "" {
		argv = append(argv, remoteInitCmd)
	}
	return argv, nil
}
