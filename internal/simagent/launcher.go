package simagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/ptyhost"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
)

const (
	// DefaultMaxActiveSimulated caps concurrent active simulated workers to prevent resource exhaustion.
	DefaultMaxActiveSimulated = 8

	maxScenarioFileBytes = 1 << 20 // 1 MiB
)

var (
	// ErrInvalidRequest indicates bad input parameters (maps to HTTP 400).
	ErrInvalidRequest = errors.New("invalid sim request")
	// ErrForbidden indicates a disallowed path/access attempt (maps to HTTP 403).
	ErrForbidden = errors.New("forbidden sim request")
	// ErrConflict indicates an active worker/session with the same name already exists (maps to HTTP 409).
	ErrConflict = errors.New("active session already exists")
	// ErrTooManySimulated indicates the active simulated worker cap was reached (maps to HTTP 429).
	ErrTooManySimulated = errors.New("active simulated worker limit reached")

	workerNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	tmuxSessionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

	inactiveStatuses = map[string]bool{
		"":         true,
		"shelved":  true,
		"closed":   true,
		"archived": true,
		"exited":   true,
	}

	simLaunchMu sync.Mutex
)

// LaunchOptions configures launching a simulated worker into tmux (or PTY fallback)
// and registering it atomically in `<Home>/registry.json`.
type LaunchOptions struct {
	Home                   string
	Engine                 string
	Scenario               string
	ScenarioFile           string
	ScenarioFileAllowedDir string // when non-empty, ScenarioFile must reside within this dir (enforced via os.OpenRoot)
	MaxActiveSimulated     int    // 0 -> DefaultMaxActiveSimulated; <0 -> unlimited
	Name                   string
	Task                   string
	SessionID              string
	TmuxSession            string
	TmuxSocket             string
	TmuxTmpDir             string
	TmuxBin                string
	SimBin                 string
	CuriaBin               string
	EmitReports            bool
	StepDelay              time.Duration
	RetryDelay             time.Duration
	Cols                   int
	Rows                   int
	PreferPTY              bool
	TmuxBridge             *tmuxcc.Client
	BridgeSocket           string
	PTYHost                *ptyhost.Host
	Registry               *registry.Store
	ExtraEnv               map[string]string
}

// LaunchResult describes the launched simulated worker session.
type LaunchResult struct {
	OK             bool   `json:"ok"`
	Session        string `json:"session"`
	Engine         string `json:"engine"`
	Scenario       string `json:"scenario"`
	Simulated      bool   `json:"simulated"`
	Via            string `json:"via"`
	TmuxSession    string `json:"tmux_session"`
	TmuxSocket     string `json:"tmux_socket"`
	Window         string `json:"window"`
	PaneID         string `json:"pane_id"`
	SessionID      string `json:"session_id"`
	Dir            string `json:"dir"`
	TranscriptPath string `json:"transcript_path"`
	ClaudeDir      string `json:"claude_dir,omitempty"`
	AgyDir         string `json:"agy_dir,omitempty"`
	CodexDir       string `json:"codex_dir,omitempty"`
}

// ExpectedTranscriptPath computes the deterministic JSONL transcript path for claude/agy.
func ExpectedTranscriptPath(engine, sessionID, workDir, claudeDir, agyDir string) string {
	switch engine {
	case "claude":
		return filepath.Join(claudeDir, "projects", SlugifyPath(workDir), sessionID+".jsonl")
	case "agy":
		return filepath.Join(agyDir, "brain", sessionID, ".system_generated", "logs", "transcript.jsonl")
	default:
		return ""
	}
}

func resolveSimCommand(opts LaunchOptions, simArgs []string) []string {
	for _, cand := range []string{opts.SimBin, strings.TrimSpace(os.Getenv("CURIA_SIM_BIN"))} {
		if cand != "" {
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return append([]string{cand}, simArgs...)
			}
		}
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		sibling := filepath.Join(filepath.Dir(exe), "curia-sim")
		if st, err := os.Stat(sibling); err == nil && !st.IsDir() {
			return append([]string{sibling}, simArgs...)
		}
	}
	if p, err := exec.LookPath("curia-sim"); err == nil && p != "" {
		return append([]string{p}, simArgs...)
	}
	// Self-exec fallback via `curia sim exec ...` so single-binary deployments always work.
	for _, cand := range []string{opts.CuriaBin, strings.TrimSpace(os.Getenv("CURIA_BIN"))} {
		if cand != "" {
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return append([]string{cand, "sim", "exec"}, simArgs...)
			}
		}
	}
	if p, err := exec.LookPath("curia"); err == nil && p != "" {
		return append([]string{p, "sim", "exec"}, simArgs...)
	}
	if exe, err := os.Executable(); err == nil && exe != "" && !strings.HasSuffix(filepath.Base(exe), ".test") {
		return append([]string{exe, "sim", "exec"}, simArgs...)
	}
	return append([]string{"curia-sim"}, simArgs...)
}

// validateScenarioFile preflight-checks that rawPath exists, is a regular file (never a FIFO/dir/device),
// fits within maxScenarioFileBytes, and contains valid ScenarioScript JSON.
// When allowedDir is non-empty (HTTP API mode), it strictly confines rawPath inside allowedDir using
// lexical containment + os.OpenRoot to block path traversal and symlink escapes.
func validateScenarioFile(rawPath, allowedDir string) (string, error) {
	cleaned := strings.TrimSpace(rawPath)
	if cleaned == "" || strings.ContainsRune(cleaned, '\x00') {
		return "", fmt.Errorf("%w: invalid scenario_file", ErrInvalidRequest)
	}

	var data []byte
	var resolvedPath string

	if strings.TrimSpace(allowedDir) != "" {
		allowedAbs, err := filepath.Abs(allowedDir)
		if err != nil {
			return "", fmt.Errorf("%w: invalid scenario allowlist dir", ErrForbidden)
		}
		allowedReal := allowedAbs
		if eval, err := filepath.EvalSymlinks(allowedAbs); err == nil {
			allowedReal = eval
		}

		var rel string
		if filepath.IsAbs(cleaned) {
			cleanAbs := filepath.Clean(cleaned)
			r, rErr := filepath.Rel(allowedAbs, cleanAbs)
			if rErr != nil || r == "." || r == ".." || strings.HasPrefix(r, ".."+string(os.PathSeparator)) {
				// Also try against symlink-resolved allowedReal (e.g. /var -> /private/var)
				r2, rErr2 := filepath.Rel(allowedReal, cleanAbs)
				if rErr2 != nil || r2 == "." || r2 == ".." || strings.HasPrefix(r2, ".."+string(os.PathSeparator)) {
					return "", fmt.Errorf("%w: scenario_file must reside within %s", ErrForbidden, allowedAbs)
				}
				rel = r2
			} else {
				rel = r
			}
		} else {
			rel = filepath.Clean(cleaned)
			if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
				return "", fmt.Errorf("%w: scenario_file traversal outside allowed directory", ErrForbidden)
			}
		}

		root, err := os.OpenRoot(allowedReal)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("%w: scenario_file not found: %s", ErrInvalidRequest, rel)
			}
			return "", fmt.Errorf("%w: cannot open scenario allowlist dir: %v", ErrForbidden, err)
		}
		defer root.Close()

		lfi, err := root.Lstat(rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("%w: scenario_file not found: %s", ErrInvalidRequest, rel)
			}
			return "", fmt.Errorf("%w: scenario_file access denied: %v", ErrForbidden, err)
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: scenario_file cannot be a symlink", ErrForbidden)
		}
		if !lfi.Mode().IsRegular() {
			return "", fmt.Errorf("%w: scenario_file must be a regular file", ErrInvalidRequest)
		}
		if lfi.Size() > maxScenarioFileBytes {
			return "", fmt.Errorf("%w: scenario_file exceeds %d bytes", ErrInvalidRequest, maxScenarioFileBytes)
		}

		f, err := root.Open(rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("%w: scenario_file not found", ErrInvalidRequest)
			}
			return "", fmt.Errorf("%w: cannot open scenario_file: %v", ErrForbidden, err)
		}
		defer f.Close()

		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			return "", fmt.Errorf("%w: scenario_file must be a regular file", ErrInvalidRequest)
		}
		if st.Size() > maxScenarioFileBytes {
			return "", fmt.Errorf("%w: scenario_file exceeds %d bytes", ErrInvalidRequest, maxScenarioFileBytes)
		}
		data, err = io.ReadAll(io.LimitReader(f, maxScenarioFileBytes+1))
		if err != nil {
			return "", fmt.Errorf("%w: read scenario_file: %v", ErrInvalidRequest, err)
		}
		if len(data) > maxScenarioFileBytes {
			return "", fmt.Errorf("%w: scenario_file exceeds %d bytes", ErrInvalidRequest, maxScenarioFileBytes)
		}
		resolvedPath = filepath.Join(allowedReal, rel)
	} else {
		absPath, err := filepath.Abs(cleaned)
		if err != nil {
			return "", fmt.Errorf("%w: invalid scenario_file path: %v", ErrInvalidRequest, err)
		}
		fi, err := os.Stat(absPath)
		if err != nil {
			return "", fmt.Errorf("%w: scenario_file not found: %v", ErrInvalidRequest, err)
		}
		if !fi.Mode().IsRegular() {
			return "", fmt.Errorf("%w: scenario_file must be a regular file", ErrInvalidRequest)
		}
		if fi.Size() > maxScenarioFileBytes {
			return "", fmt.Errorf("%w: scenario_file exceeds %d bytes", ErrInvalidRequest, maxScenarioFileBytes)
		}
		f, err := os.Open(absPath)
		if err != nil {
			return "", fmt.Errorf("%w: open scenario_file: %v", ErrInvalidRequest, err)
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			return "", fmt.Errorf("%w: scenario_file must be a regular file", ErrInvalidRequest)
		}
		data, err = io.ReadAll(io.LimitReader(f, maxScenarioFileBytes+1))
		if err != nil {
			return "", fmt.Errorf("%w: read scenario_file: %v", ErrInvalidRequest, err)
		}
		if len(data) > maxScenarioFileBytes {
			return "", fmt.Errorf("%w: scenario_file exceeds %d bytes", ErrInvalidRequest, maxScenarioFileBytes)
		}
		resolvedPath = absPath
	}

	var sc ScenarioScript
	if err := json.Unmarshal(data, &sc); err != nil {
		return "", fmt.Errorf("%w: invalid scenario_file JSON: %v", ErrInvalidRequest, err)
	}
	return resolvedPath, nil
}

// LaunchWorker validates, launches, and registers a pure-Go simulated worker session.
// Shared by `curia sim` and Go Daemon `POST /api/sim/run`.
func LaunchWorker(ctx context.Context, opts LaunchOptions) (*LaunchResult, error) {
	home := strings.TrimSpace(opts.Home)
	if home == "" {
		home = config.DefaultHome()
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return nil, fmt.Errorf("create curia home: %w", err)
	}

	eng, ok := IsValidEngine(strings.ToLower(strings.TrimSpace(opts.Engine)))
	if !ok {
		return nil, fmt.Errorf("%w: unsupported sim engine %q (expected one of %s)", ErrInvalidRequest, opts.Engine, strings.Join(ValidEngines, ", "))
	}
	scen := strings.TrimSpace(opts.Scenario)
	validatedScenarioFile := ""
	if strings.TrimSpace(opts.ScenarioFile) != "" {
		sf, err := validateScenarioFile(opts.ScenarioFile, opts.ScenarioFileAllowedDir)
		if err != nil {
			return nil, err
		}
		validatedScenarioFile = sf
		if scen == "" {
			scen = "custom"
		}
	} else {
		if scen == "" {
			scen = "normal_lifecycle"
		}
		if !IsValidScenario(scen) {
			return nil, fmt.Errorf("%w: unsupported sim scenario %q (expected one of %s)", ErrInvalidRequest, opts.Scenario, strings.Join(ValidScenarios, ", "))
		}
	}

	cfg := config.Load(home)
	tmuxSession := strings.TrimSpace(opts.TmuxSession)
	if tmuxSession == "" {
		tmuxSession = strings.TrimSpace(cfg.TmuxSession)
	}
	if tmuxSession == "" {
		tmuxSession = "curia"
	}
	if !tmuxSessionRe.MatchString(tmuxSession) || strings.Contains(tmuxSession, "..") {
		return nil, fmt.Errorf("%w: invalid tmux session name %q", ErrInvalidRequest, tmuxSession)
	}

	tmuxSocket := strings.TrimSpace(opts.TmuxSocket)
	if tmuxSocket == "" {
		tmuxSocket = strings.TrimSpace(cfg.TmuxSocket)
	}
	if tmuxSocket != "" {
		if err := ValidateSocketName(tmuxSocket); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
	}

	regStore := opts.Registry
	if regStore == nil {
		regStore = registry.New(home)
	}

	stepDelay := opts.StepDelay
	if stepDelay <= 0 {
		stepDelay = 50 * time.Millisecond
	}
	retryDelay := opts.RetryDelay
	if retryDelay <= 0 {
		retryDelay = 600 * time.Millisecond
	}
	cols := opts.Cols
	if cols <= 0 {
		cols = 120
	}
	rows := opts.Rows
	if rows <= 0 {
		rows = 40
	}

	simLaunchMu.Lock()
	defer simLaunchMu.Unlock()

	reg, err := regStore.Read()
	if err != nil {
		reg = &registry.Registry{Workers: map[string]registry.Worker{}}
	}

	workerName := strings.TrimSpace(opts.Name)
	if workerName != "" {
		if !workerNameRe.MatchString(workerName) || strings.Contains(workerName, "..") {
			return nil, fmt.Errorf("%w: invalid worker name %q", ErrInvalidRequest, workerName)
		}
		if strings.EqualFold(workerName, "secretary") {
			return nil, fmt.Errorf("%w: cannot use reserved session name 'secretary'", ErrInvalidRequest)
		}
	} else {
		for {
			cand := fmt.Sprintf("sim-%s-%s", eng, randHex(3))
			_, inReg := reg.Workers[cand]
			inPTY := opts.PTYHost != nil && opts.PTYHost.GetSession(cand) != nil
			if !inReg && !inPTY {
				workerName = cand
				break
			}
		}
	}

	if ex, exists := reg.Workers[workerName]; exists {
		st := strings.ToLower(strings.TrimSpace(ex.String("status")))
		if !inactiveStatuses[st] {
			return nil, fmt.Errorf("%w: %s", ErrConflict, workerName)
		}
	}
	if opts.PTYHost != nil {
		if exPTY := opts.PTYHost.GetSession(workerName); exPTY != nil && exPTY.IsAlive() {
			return nil, fmt.Errorf("%w: %s", ErrConflict, workerName)
		}
	}

	// Enforce active simulated worker concurrency cap.
	maxActive := opts.MaxActiveSimulated
	if maxActive == 0 {
		maxActive = DefaultMaxActiveSimulated
	}
	if maxActive > 0 {
		activeSim := 0
		for n, w := range reg.Workers {
			if n == workerName {
				continue
			}
			if isSim, _ := w["simulated"].(bool); isSim {
				st := strings.ToLower(strings.TrimSpace(w.String("status")))
				if !inactiveStatuses[st] {
					activeSim++
				}
			}
		}
		if activeSim >= maxActive {
			return nil, fmt.Errorf("%w: %d/%d active simulated workers", ErrTooManySimulated, activeSim, maxActive)
		}
	}

	simRoot := filepath.Join(home, "sim", workerName)
	workDir := filepath.Join(simRoot, "workspace")
	claudeDir := filepath.Join(simRoot, "claude")
	agyDir := filepath.Join(simRoot, "agy")
	codexDir := filepath.Join(simRoot, "codex")
	for _, d := range []string{workDir, claudeDir, agyDir, codexDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("create sim dir %s: %w", d, err)
		}
	}

	sid := strings.TrimSpace(opts.SessionID)
	if sid == "" {
		sid = fmt.Sprintf("sim-%s-%s", workerName, randHex(4))
	}

	simArgs := []string{
		"--engine", eng,
		"--session-id", sid,
		"--work-dir", workDir,
		"--state-dir", home,
		"--claude-dir", claudeDir,
		"--agy-dir", agyDir,
		"--codex-dir", codexDir,
		"--worker-name", workerName,
		"--step-delay", strconv.FormatFloat(stepDelay.Seconds(), 'f', 3, 64),
		"--retry-delay", strconv.FormatFloat(retryDelay.Seconds(), 'f', 3, 64),
	}
	if validatedScenarioFile != "" {
		simArgs = append(simArgs, "--scenario-file", validatedScenarioFile)
	} else {
		simArgs = append(simArgs, "--scenario", scen)
	}
	if strings.TrimSpace(opts.Task) != "" {
		simArgs = append(simArgs, "--task", strings.TrimSpace(opts.Task))
	}
	if opts.EmitReports {
		simArgs = append(simArgs, "--emit-reports")
	}
	if opts.CuriaBin != "" {
		simArgs = append(simArgs, "--curia-bin", opts.CuriaBin)
	}

	execCmd := resolveSimCommand(opts, simArgs)
	envCmd := []string{
		"env",
		"-u", "TMUX",
		"-u", "TMUX_PANE",
		"-u", "ANTIGRAVITY_CONVERSATION_ID",
		"-u", "CURIA_HOME",
		"TERM=xterm-256color",
	}
	for k, v := range opts.ExtraEnv {
		if ValidateEnvKey(k) == nil {
			envCmd = append(envCmd, k+"="+v)
		}
	}
	fullArgv := append(envCmd, execCmd...)
	quotedParts := make([]string, len(fullArgv))
	for i, a := range fullArgv {
		quotedParts[i] = shellQuote(a)
	}
	shellCmd := strings.Join(quotedParts, " ")

	windowID := ""
	paneID := ""
	via := ""

	// 1. Prefer connected tmux -CC bridge when targeting the same socket.
	if !opts.PreferPTY && opts.TmuxBridge != nil && opts.TmuxBridge.Connected() && tmuxSocket == opts.BridgeSocket {
		tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		cmdStr := fmt.Sprintf(
			"new-window -d -t %s -n %s -P -F %s %s",
			tmuxcc.TmuxQuote("="+tmuxSession+":"),
			tmuxcc.TmuxQuote(workerName),
			tmuxcc.TmuxQuote("#{window_id} #{pane_id}"),
			tmuxcc.TmuxQuote(shellCmd),
		)
		out, err := opts.TmuxBridge.SendCommand(tctx, cmdStr)
		cancel()
		if err == nil {
			parts := strings.Fields(strings.TrimSpace(out))
			if len(parts) >= 2 && strings.HasPrefix(parts[0], "@") && strings.HasPrefix(parts[1], "%") {
				windowID, paneID, via = parts[0], parts[1], "tmux_cc"
			}
		}
	}

	// 2. Direct tmux CLI launch (strictly respecting TMUX_TMPDIR & -L socket, never touching host TMUX).
	tmuxBin := opts.TmuxBin
	if tmuxBin == "" {
		tmuxBin = "tmux"
	}
	var tmuxCleanup func()
	if !opts.PreferPTY && via == "" {
		if _, err := exec.LookPath(tmuxBin); err == nil {
			tmuxEnv := SanitizeEnv(os.Environ(), nil)
			if opts.TmuxTmpDir != "" {
				tmuxEnv = SanitizeEnv(os.Environ(), map[string]string{"TMUX_TMPDIR": opts.TmuxTmpDir})
			}
			runTmux := func(args ...string) (string, error) {
				full := make([]string, 0, len(args)+2)
				if tmuxSocket != "" {
					full = append(full, "-L", tmuxSocket)
				}
				full = append(full, args...)
				cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
				defer cancel()
				c := exec.CommandContext(cctx, tmuxBin, full...)
				c.Env = tmuxEnv
				out, err := c.CombinedOutput()
				return string(out), err
			}

			// Check if session exists; create new-window if yes, else new-session.
			var out string
			var launchErr error
			if _, hasErr := runTmux("has-session", "-t", "="+tmuxSession); hasErr == nil {
				out, launchErr = runTmux(
					"new-window", "-d",
					"-t", "="+tmuxSession+":",
					"-n", workerName,
					"-P", "-F", "#{window_id} #{pane_id}",
					shellCmd,
				)
			} else {
				out, launchErr = runTmux(
					"new-session", "-d",
					"-s", tmuxSession,
					"-n", workerName,
					"-x", strconv.Itoa(cols),
					"-y", strconv.Itoa(rows),
					"-P", "-F", "#{window_id} #{pane_id}",
					shellCmd,
				)
			}
			if launchErr == nil {
				parts := strings.Fields(strings.TrimSpace(out))
				if len(parts) >= 2 && strings.HasPrefix(parts[0], "@") && strings.HasPrefix(parts[1], "%") {
					windowID, paneID, via = parts[0], parts[1], "tmux"
					winToKill := windowID
					tmuxCleanup = func() {
						_, _ = runTmux("kill-window", "-t", winToKill)
					}
				}
			}
		}
	}

	// 3. Embedded PTYHost fallback (works even in headless environments without tmux).
	if via == "" && opts.PTYHost != nil {
		ptyEnv := map[string]string{
			"TERM": "xterm-256color",
		}
		for k, v := range opts.ExtraEnv {
			ptyEnv[k] = v
		}
		if _, err := opts.PTYHost.Spawn(workerName, workDir, execCmd, ptyEnv, cols, rows); err != nil {
			return nil, fmt.Errorf("spawn sim worker via PTYHost: %w", err)
		}
		via = "pty"
	}

	if via == "" {
		return nil, fmt.Errorf("failed to launch simulated worker %q: tmux unavailable and no PTYHost provided", workerName)
	}

	rollbackLaunched := func() {
		switch via {
		case "tmux_cc":
			if opts.TmuxBridge != nil && windowID != "" {
				rctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_, _ = opts.TmuxBridge.SendCommand(rctx, fmt.Sprintf("kill-window -t %s", tmuxcc.TmuxQuote(windowID)))
				cancel()
			}
		case "tmux":
			if tmuxCleanup != nil {
				tmuxCleanup()
			}
		case "pty":
			if opts.PTYHost != nil {
				_ = opts.PTYHost.Kill(workerName)
			}
		}
	}

	tpath := ExpectedTranscriptPath(eng, sid, workDir, claudeDir, agyDir)
	nowISO := utcNowISO()

	if err := regStore.Update(func(r *registry.Registry) error {
		entry := registry.Worker{
			"name":       workerName,
			"agent":      eng,
			"engine":     eng,
			"model":      DefaultModels[eng],
			"dir":        workDir,
			"window":     windowID,
			"pane_id":    paneID,
			"session":    sid,
			"status":     "working",
			"simulated":  true,
			"scenario":   scen,
			"started_at": nowISO,
		}
		if strings.TrimSpace(opts.Task) != "" {
			entry["task"] = strings.TrimSpace(opts.Task)
		}
		if tmuxSocket != "" {
			entry["tmux_socket"] = tmuxSocket
		}
		if tpath != "" {
			entry["transcript_path"] = tpath
		}
		switch eng {
		case "agy":
			entry["agy_conv_id"] = sid
		case "claude":
			entry["claude_session_id"] = sid
		case "codex":
			entry["codex_session_id"] = sid
		}
		r.Workers[workerName] = entry
		r.Focus = workerName
		return nil
	}); err != nil {
		rollbackLaunched()
		return nil, fmt.Errorf("register simulated worker: %w", err)
	}

	return &LaunchResult{
		OK:             true,
		Session:        workerName,
		Engine:         eng,
		Scenario:       scen,
		Simulated:      true,
		Via:            via,
		TmuxSession:    tmuxSession,
		TmuxSocket:     tmuxSocket,
		Window:         windowID,
		PaneID:         paneID,
		SessionID:      sid,
		Dir:            workDir,
		TranscriptPath: tpath,
		ClaudeDir:      claudeDir,
		AgyDir:         agyDir,
		CodexDir:       codexDir,
	}, nil
}
