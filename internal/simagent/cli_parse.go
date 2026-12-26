package simagent

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func envBool(key string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes"
}

func envDurationSeconds(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
		return time.Duration(f * float64(time.Second))
	}
	return def
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// ParseCLIArgs parses `argv` (including `argv[0]` symlink dispatch for `claude`, `codex`,
// `agy`, `agent`) into a simulator Config, faithfully accepting real CLI passthrough flags.
func ParseCLIArgs(argv []string) (Config, bool, error) {
	cfg := Config{
		Engine:         firstEnv("CURIA_SIM_ENGINE"),
		Scenario:       firstEnv("CURIA_SIM_SCENARIO"),
		ScenarioFile:   firstEnv("CURIA_SIM_SCENARIO_FILE"),
		SessionID:      firstEnv("CURIA_SIM_SESSION_ID"),
		WorkDir:        firstEnv("CURIA_SIM_WORK_DIR"),
		StateDir:       firstEnv("CURIA_SIM_STATE_DIR", "CURIA_HOME"),
		ClaudeDir:      firstEnv("CURIA_SIM_CLAUDE_DIR", "CLAUDE_CONFIG_DIR"),
		AgyDir:         firstEnv("CURIA_SIM_AGY_DIR", "AGY_DATA_DIR"),
		AgyConfigDir:   firstEnv("CURIA_SIM_AGY_CONFIG_DIR", "AGY_CONFIG_DIR"),
		CodexDir:       firstEnv("CURIA_SIM_CODEX_DIR", "CODEX_HOME"),
		AgyHooksFile:   firstEnv("CURIA_SIM_AGY_HOOKS_FILE"),
		HookLogFile:    firstEnv("CURIA_SIM_HOOK_LOG"),
		Slug:           firstEnv("CURIA_SIM_SLUG"),
		Model:          firstEnv("CURIA_SIM_MODEL"),
		Task:           firstEnv("CURIA_SIM_TASK"),
		WorkerName:     firstEnv("CURIA_SIM_WORKER_NAME", "CURIA_WORKER"),
		CuriaBin:       firstEnv("CURIA_SIM_CURIA_BIN"),
		EmitReports:    envBool("CURIA_SIM_EMIT_REPORTS"),
		StepDelay:      envDurationSeconds("CURIA_SIM_STEP_DELAY", 50*time.Millisecond),
		RetryDelay:     envDurationSeconds("CURIA_SIM_RETRY_DELAY", 600*time.Millisecond),
		NonInteractive: envBool("CURIA_SIM_NON_INTERACTIVE"),
	}

	// Auto-detect engine from argv[0] basename when invoked via symlink (claude/agy/codex/agent).
	if len(argv) > 0 {
		base := strings.ToLower(filepath.Base(argv[0]))
		if eng, ok := IsValidEngine(base); ok {
			cfg.Engine = eng
		}
	}
	if cfg.Engine == "" {
		cfg.Engine = "claude"
	}
	if cfg.Scenario == "" && cfg.ScenarioFile == "" {
		cfg.Scenario = "normal_lifecycle"
	}

	args := []string{}
	if len(argv) > 1 {
		args = argv[1:]
	}

	var positional []string
	var resumeID string
	hasExplicitSessionID := cfg.SessionID != ""

	takeVal := func(idx *int, flagBody string) (string, bool) {
		if _, val, ok := strings.Cut(flagBody, "="); ok {
			return val, true
		}
		if *idx+1 < len(args) {
			*idx++
			return args[*idx], true
		}
		return "", false
	}

	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if a == "-h" || a == "--help" {
			return cfg, true, nil
		}
		if a == "-p" || a == "--print" {
			cfg.PrintMode = true
			continue
		}
		if a == "--rc" {
			cfg.RCMode = true
			continue
		}
		if a == "--list-models" {
			cfg.ListModels = true
			continue
		}
		if a == "--emit-reports" {
			cfg.EmitReports = true
			continue
		}
		if a == "--non-interactive" {
			cfg.NonInteractive = true
			continue
		}
		if a == "-m" {
			if i+1 < len(args) {
				i++
				cfg.Model = args[i]
			}
			continue
		}
		if a == "-n" {
			if i+1 < len(args) {
				i++
				if cfg.WorkerName == "" {
					cfg.WorkerName = args[i]
				}
				cfg.ExtraArgs = append(cfg.ExtraArgs, "-n", args[i])
			}
			continue
		}
		if a == "-i" {
			if i+1 < len(args) {
				i++
				if cfg.Task == "" {
					cfg.Task = args[i]
				}
				cfg.ExtraArgs = append(cfg.ExtraArgs, "-i", args[i])
			}
			continue
		}
		if a == "-c" {
			// Codex `-c key=val` passthrough
			if i+1 < len(args) {
				i++
				cfg.ExtraArgs = append(cfg.ExtraArgs, "-c", args[i])
			}
			continue
		}
		if strings.HasPrefix(a, "--") {
			name, _, _ := strings.Cut(a[2:], "=")
			switch name {
			case "engine":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.Engine = v
				}
			case "scenario":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.Scenario = v
				}
			case "scenario-file":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.ScenarioFile = v
				}
			case "session-id":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.SessionID = v
					hasExplicitSessionID = true
				}
			case "resume":
				if v, ok := takeVal(&i, a[2:]); ok {
					resumeID = v
				}
			case "work-dir", "cwd", "cd":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.WorkDir = v
				}
			case "state-dir":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.StateDir = v
				}
			case "claude-dir":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.ClaudeDir = v
				}
			case "agy-dir":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.AgyDir = v
				}
			case "agy-config-dir":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.AgyConfigDir = v
				}
			case "agy-hooks-file":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.AgyHooksFile = v
				}
			case "codex-dir":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.CodexDir = v
				}
			case "settings":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.SettingsFile = v
				}
			case "hook-log":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.HookLogFile = v
				}
			case "slug":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.Slug = v
				}
			case "model":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.Model = v
				}
			case "task":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.Task = v
				}
			case "worker-name":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.WorkerName = v
				}
			case "curia-bin":
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.CuriaBin = v
				}
			case "step-delay":
				if v, ok := takeVal(&i, a[2:]); ok {
					if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
						cfg.StepDelay = time.Duration(f * float64(time.Second))
					}
				}
			case "retry-delay":
				if v, ok := takeVal(&i, a[2:]); ok {
					if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
						cfg.RetryDelay = time.Duration(f * float64(time.Second))
					}
				}
			case "append-system-prompt", "append-system-prompt-file", "system-prompt-snapshot",
				"effort", "mode", "permission-mode", "output-format":
				// Known value-taking passthrough flags from claude/agy/codex/cursor
				if v, ok := takeVal(&i, a[2:]); ok {
					cfg.ExtraArgs = append(cfg.ExtraArgs, "--"+name, v)
				}
			case "dangerously-skip-permissions", "allow-dangerously-skip-permissions",
				"dangerously-bypass-approvals-and-sandbox", "yolo", "force", "full-auto", "trust":
				cfg.ExtraArgs = append(cfg.ExtraArgs, a)
			default:
				cfg.ExtraArgs = append(cfg.ExtraArgs, a)
			}
			continue
		}
		positional = append(positional, a)
	}

	// Codex subcommands: `codex resume <sid> [prompt...]` or `codex exec [prompt...]`
	if cfg.Engine == "codex" && len(positional) > 0 {
		switch positional[0] {
		case "resume":
			if len(positional) >= 2 && resumeID == "" {
				resumeID = positional[1]
				positional = positional[2:]
			} else {
				positional = positional[1:]
			}
		case "exec":
			cfg.NonInteractive = true
			positional = positional[1:]
		}
	}

	// Adopt --resume / `codex resume <sid>` as SessionID unless --session-id was explicitly provided.
	if !hasExplicitSessionID && resumeID != "" {
		cfg.SessionID = resumeID
	}

	// If positional prompt text was passed (e.g. `claude -p "do X"` or `codex exec "do X"`), use as task.
	if cfg.Task == "" && len(positional) > 0 {
		cfg.Task = strings.Join(positional, " ")
	}

	return cfg, false, nil
}

const simHelpText = `usage: curia-sim [--engine claude|agy|codex|cursor] [--scenario NAME | --scenario-file PATH] [options]

Zero-subscription interactive CLI agent simulator for Curia.
Also supports argv[0] symlink dispatch as claude, agy, codex, or agent (cursor).
`

// RunCLI parses argv, runs the simulator, and returns the process exit code.
func RunCLI(argv []string) int {
	return RunCLIWithIO(argv, os.Stdin, os.Stdout, os.Stderr)
}

// RunCLIWithIO runs the simulator CLI with explicit I/O streams (used by tests).
func RunCLIWithIO(argv []string, in io.Reader, out, errOut io.Writer) int {
	cfg, showHelp, err := ParseCLIArgs(argv)
	if err != nil {
		fmt.Fprintf(errOut, "curia-sim: %v\n", err)
		return 2
	}
	if showHelp {
		_, _ = io.WriteString(out, simHelpText)
		return 0
	}
	sim, err := NewSimulator(cfg, in, out)
	if err != nil {
		fmt.Fprintf(errOut, "curia-sim: %v\n", err)
		return 2
	}
	return sim.Run(context.Background())
}
