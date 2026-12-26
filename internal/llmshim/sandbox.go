package llmshim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	MaxReadFileBytes  = 256 * 1024
	MaxWriteFileBytes = 2 * 1024 * 1024
	MaxCmdOutputBytes = 64 * 1024
	DefaultCmdTimeout = 15 * time.Second
)

// DefaultAllowedCommands defines the minimal safe command allowlist for sandboxed `run_cmd`.
// Arbitrary command-executing tools (`find`, `git`, `go`, shells, etc.) are intentionally excluded.
var DefaultAllowedCommands = []string{
	"curia",
	"ls",
	"cat",
	"head",
	"tail",
	"wc",
	"echo",
	"pwd",
	"mkdir",
	"touch",
}

// Sandbox enforces OS-level directory confinement (`os.OpenRoot`), `O_NOFOLLOW|O_NONBLOCK`
// regular-file safety, strict command allowlisting, argument path confinement, and
// secret-scrubbed subprocess execution for LLM tool calls.
type Sandbox struct {
	WorkDir         string
	StateDir        string
	WorkerName      string
	CuriaBin        string
	APIKey          string
	AllowedReadDirs []string
	AllowedCommands map[string]bool
	CmdTimeout      time.Duration
}

// NewSandbox constructs a Sandbox rooted at cfg.WorkDir.
func NewSandbox(cfg Config) (*Sandbox, error) {
	absWork, err := filepath.Abs(cfg.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("resolve work dir: %w", err)
	}
	if err := os.MkdirAll(absWork, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir work dir: %w", err)
	}
	realWork, err := filepath.EvalSymlinks(absWork)
	if err != nil {
		realWork = absWork
	}

	readDirs := []string{realWork}
	seen := map[string]bool{realWork: true}
	for _, d := range cfg.AllowedReadDirs {
		if abs, err := filepath.Abs(d); err == nil {
			cand := abs
			if real, err := filepath.EvalSymlinks(abs); err == nil {
				cand = real
			}
			if !seen[cand] {
				seen[cand] = true
				readDirs = append(readDirs, cand)
			}
		}
	}

	allowList := cfg.AllowedCommands
	if len(allowList) == 0 {
		allowList = DefaultAllowedCommands
	}
	allowMap := make(map[string]bool, len(allowList))
	for _, c := range allowList {
		c = strings.TrimSpace(c)
		if c != "" {
			allowMap[c] = true
		}
	}

	return &Sandbox{
		WorkDir:         realWork,
		StateDir:        cfg.StateDir,
		WorkerName:      cfg.WorkerName,
		CuriaBin:        cfg.CuriaBin,
		APIKey:          cfg.APIKey,
		AllowedReadDirs: readDirs,
		AllowedCommands: allowMap,
		CmdTimeout:      DefaultCmdTimeout,
	}, nil
}

// ToolDefinitions returns the schema of tools exposed to the LLM.
func ToolDefinitions() []ToolDef {
	return []ToolDef{
		{
			Name:        "read_file",
			Description: "Read a UTF-8 regular text file inside the sandbox workspace (or the worker's initial.md brief).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "Relative path inside the workspace, or absolute path to initial.md.",
					},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "write_file",
			Description: "Create or overwrite a regular file strictly inside the sandbox workspace directory.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "Relative or absolute path strictly inside the workspace.",
					},
					"content": map[string]any{
						"type":        "string",
						"description": "Complete text content to write to the file.",
					},
				},
				"required": []string{"path", "content"},
			},
		},
		{
			Name:        "run_cmd",
			Description: "Execute an allowlisted command directly (no shell) inside the workspace, such as `curia report <worker>`, `ls`, `cat`, `head`, `tail`, `wc`, `mkdir`, or `touch`.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "Executable name (e.g. 'curia', 'ls', 'cat') or simple whitespace-separated argv without shell operators.",
					},
					"args": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional explicit argument list passed directly to the executable.",
					},
					"stdin": map[string]any{
						"type":        "string",
						"description": "Optional standard input text (e.g., report body for `curia report <worker>`).",
					},
				},
				"required": []string{"command"},
			},
		},
		{
			Name:        "curia_report",
			Description: "Submit a structured Curia worker report via `curia report <worker>` (use TYPE: DONE when finished).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"type": map[string]any{
						"type":        "string",
						"enum":        []string{"DONE", "PROGRESS", "ASK", "BLOCKED", "FAILED"},
						"description": "Report type, typically DONE when the task is complete.",
					},
					"did": map[string]any{
						"type":        "string",
						"description": "Brief summary of what was accomplished.",
					},
					"result": map[string]any{
						"type":        "string",
						"description": "Final result or verification summary.",
					},
					"next": map[string]any{
						"type":        "string",
						"description": "Optional next step (for PROGRESS reports).",
					},
				},
				"required": []string{"type", "did"},
			},
		},
	}
}

// ToolExecResult captures the result of executing a single LLM tool call.
type ToolExecResult struct {
	Output   string
	IsError  bool
	Reported bool // true when `curia report` succeeded
}

// Execute parses and executes a tool call inside the sandbox.
func (s *Sandbox) Execute(ctx context.Context, tc ToolCall) ToolExecResult {
	var args map[string]any
	if strings.TrimSpace(tc.Arguments) != "" {
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
			return ToolExecResult{Output: fmt.Sprintf("error: invalid JSON tool arguments: %v", err), IsError: true}
		}
	}
	if args == nil {
		args = map[string]any{}
	}

	switch tc.Name {
	case "read_file":
		p, _ := args["path"].(string)
		content, err := s.ReadFile(p)
		if err != nil {
			return ToolExecResult{Output: "error: " + err.Error(), IsError: true}
		}
		return ToolExecResult{Output: content}

	case "write_file":
		p, _ := args["path"].(string)
		content, _ := args["content"].(string)
		if err := s.WriteFile(p, content); err != nil {
			return ToolExecResult{Output: "error: " + err.Error(), IsError: true}
		}
		return ToolExecResult{Output: fmt.Sprintf("wrote %d bytes to %s", len(content), p)}

	case "run_cmd":
		cmdStr, _ := args["command"].(string)
		stdinStr, _ := args["stdin"].(string)
		var argv []string
		if rawArgs, ok := args["args"].([]any); ok {
			for _, item := range rawArgs {
				argv = append(argv, fmt.Sprint(item))
			}
		}
		out, reported, err := s.RunCmd(ctx, cmdStr, argv, stdinStr)
		if err != nil {
			if out != "" {
				return ToolExecResult{Output: fmt.Sprintf("error: %v\n%s", err, out), IsError: true, Reported: reported}
			}
			return ToolExecResult{Output: "error: " + err.Error(), IsError: true, Reported: reported}
		}
		if out == "" {
			out = "(ok)"
		}
		return ToolExecResult{Output: out, Reported: reported}

	case "curia_report":
		repType, _ := args["type"].(string)
		did, _ := args["did"].(string)
		resText, _ := args["result"].(string)
		nextText, _ := args["next"].(string)
		out, err := s.CuriaReport(ctx, repType, did, resText, nextText)
		if err != nil {
			return ToolExecResult{Output: "error: " + err.Error(), IsError: true}
		}
		return ToolExecResult{Output: out, Reported: true}

	default:
		return ToolExecResult{Output: fmt.Sprintf("error: unknown tool %q", tc.Name), IsError: true}
	}
}

// ResolvePath verifies rawPath is confined to WorkDir (for writes) or AllowedReadDirs (for reads),
// blocking path traversal (`..`) and symlink escape attacks.
func (s *Sandbox) ResolvePath(rawPath string, allowWrite bool) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", errors.New("path is required")
	}
	if strings.ContainsRune(p, 0) {
		return "", errors.New("invalid path: contains NUL byte")
	}

	var cand string
	if filepath.IsAbs(p) {
		cand = filepath.Clean(p)
	} else {
		cand = filepath.Clean(filepath.Join(s.WorkDir, p))
	}

	resolved, err := resolvePathWithSymlinks(cand)
	if err != nil {
		return "", err
	}

	if allowWrite {
		if !isWithinDir(resolved, s.WorkDir) {
			return "", fmt.Errorf("sandbox violation: write path %q escapes workspace %q", rawPath, s.WorkDir)
		}
		return resolved, nil
	}

	for _, root := range s.AllowedReadDirs {
		if isWithinDir(resolved, root) {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("sandbox violation: read path %q is outside allowed directories", rawPath)
}

// resolveRootRel maps rawPath to an allowed (rootDir, relPath) pair for `os.OpenRoot`.
func (s *Sandbox) resolveRootRel(rawPath string, allowWrite bool) (rootDir, relPath string, err error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", "", errors.New("path is required")
	}
	if strings.ContainsRune(p, 0) {
		return "", "", errors.New("invalid path: contains NUL byte")
	}

	var cand string
	if filepath.IsAbs(p) {
		cand = filepath.Clean(p)
	} else {
		cand = filepath.Clean(filepath.Join(s.WorkDir, p))
	}

	roots := []string{s.WorkDir}
	if !allowWrite {
		roots = s.AllowedReadDirs
	}
	for _, root := range roots {
		if isWithinDir(cand, root) {
			rel, rerr := filepath.Rel(root, cand)
			if rerr != nil {
				continue
			}
			rel = filepath.Clean(rel)
			if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				continue
			}
			return root, rel, nil
		}
	}
	// Handle symlinked root aliases (e.g. /var -> /private/var on macOS) via realpath check.
	resolved, rerr := resolvePathWithSymlinks(cand)
	if rerr == nil {
		for _, root := range roots {
			if isWithinDir(resolved, root) {
				rel, err2 := filepath.Rel(root, resolved)
				if err2 == nil {
					rel = filepath.Clean(rel)
					if rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
						return root, rel, nil
					}
				}
			}
		}
	}
	if allowWrite {
		return "", "", fmt.Errorf("sandbox violation: write path %q escapes workspace %q", rawPath, s.WorkDir)
	}
	return "", "", fmt.Errorf("sandbox violation: read path %q is outside allowed directories", rawPath)
}

func resolvePathWithSymlinks(absPath string) (string, error) {
	if real, err := filepath.EvalSymlinks(absPath); err == nil {
		return real, nil
	}
	// Walk upward to the deepest existing ancestor, resolve its symlinks, then re-join missing suffix.
	cur := absPath
	var suffix []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return absPath, nil
		}
		suffix = append([]string{filepath.Base(cur)}, suffix...)
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{real}, suffix...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
}

func isWithinDir(target, root string) bool {
	cleanTarget := filepath.Clean(target)
	cleanRoot := filepath.Clean(root)
	if cleanTarget == cleanRoot {
		return true
	}
	return strings.HasPrefix(cleanTarget, cleanRoot+string(os.PathSeparator))
}

// ReadFile safely reads a regular text file within allowed read directories using
// `os.OpenRoot`, `O_NOFOLLOW|O_NONBLOCK`, regular-file verification, and `io.LimitReader`.
func (s *Sandbox) ReadFile(rawPath string) (string, error) {
	rootDir, relPath, err := s.resolveRootRel(rawPath, false)
	if err != nil {
		return "", err
	}
	if relPath == "" || relPath == "." {
		return "", fmt.Errorf("%q is a directory", rawPath)
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", fmt.Errorf("open sandbox root: %w", err)
	}
	defer root.Close()

	// Reject symlinks explicitly before and during open (`O_NOFOLLOW|O_NONBLOCK` prevents
	// symlink following and guarantees FIFOs never block).
	f, err := root.OpenFile(relPath, os.O_RDONLY|openReadSafeFlags, 0)
	if err != nil {
		return "", fmt.Errorf("sandbox open %q: %w", rawPath, err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("sandbox violation: %q is not a regular file (mode=%s)", rawPath, st.Mode().Type())
	}
	if st.Size() > MaxReadFileBytes {
		return "", fmt.Errorf("file %q exceeds max read size (%d bytes)", rawPath, MaxReadFileBytes)
	}

	b, err := io.ReadAll(io.LimitReader(f, MaxReadFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > MaxReadFileBytes {
		return "", fmt.Errorf("file %q exceeds max read size (%d bytes)", rawPath, MaxReadFileBytes)
	}
	return string(b), nil
}

// WriteFile atomically writes content strictly inside WorkDir using `os.OpenRoot` +
// `O_NOFOLLOW` temp creation (`0600`) + `root.Rename`.
func (s *Sandbox) WriteFile(rawPath, content string) error {
	if len(content) > MaxWriteFileBytes {
		return fmt.Errorf("content exceeds max write size (%d bytes)", MaxWriteFileBytes)
	}
	_, relPath, err := s.resolveRootRel(rawPath, true)
	if err != nil {
		return err
	}
	if relPath == "" || relPath == "." {
		return errors.New("cannot overwrite workspace root directory")
	}

	root, err := os.OpenRoot(s.WorkDir)
	if err != nil {
		return fmt.Errorf("open sandbox root: %w", err)
	}
	defer root.Close()

	parentRel := filepath.Dir(relPath)
	if parentRel != "" && parentRel != "." {
		if err := root.MkdirAll(parentRel, 0o755); err != nil {
			return fmt.Errorf("sandbox mkdir %q: %w", parentRel, err)
		}
	}

	// Refuse overwriting a symlink or directory at target path.
	if fi, err := root.Lstat(relPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("sandbox violation: refusing to write through symlink %q", rawPath)
		}
		if fi.IsDir() {
			return fmt.Errorf("%q is a directory", rawPath)
		}
	}

	tmpName := fmt.Sprintf(".curia-llm-tmp-%s", randHex(6))
	tmpRel := tmpName
	if parentRel != "" && parentRel != "." {
		tmpRel = filepath.Join(parentRel, tmpName)
	}

	f, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY|openNoFollowFlags, 0o600)
	if err != nil {
		return fmt.Errorf("sandbox create temp file: %w", err)
	}
	if _, err := io.WriteString(f, content); err != nil {
		_ = f.Close()
		_ = root.Remove(tmpRel)
		return err
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmpRel)
		return err
	}
	if err := root.Rename(tmpRel, relPath); err != nil {
		_ = root.Remove(tmpRel)
		return fmt.Errorf("sandbox rename %q: %w", rawPath, err)
	}
	return nil
}

// CuriaReport invokes real `curia report <worker>` with canonical Curia report stdin.
func (s *Sandbox) CuriaReport(ctx context.Context, repType, did, result, next string) (string, error) {
	rt := strings.ToUpper(strings.TrimSpace(repType))
	if rt == "" {
		rt = "DONE"
	}
	if strings.TrimSpace(did) == "" {
		did = "Completed task"
	}
	lines := []string{
		"TYPE: " + rt,
		"DID: " + strings.TrimSpace(did),
	}
	if strings.TrimSpace(next) != "" {
		lines = append(lines, "NEXT: "+strings.TrimSpace(next))
	}
	if strings.TrimSpace(result) != "" {
		lines = append(lines, "RESULT: "+strings.TrimSpace(result))
	}
	payload := strings.Join(lines, "\n") + "\n"

	workerName := strings.TrimSpace(s.WorkerName)
	if workerName == "" {
		return "", errors.New("worker name not configured for curia_report")
	}
	out, _, err := s.RunCmd(ctx, "curia", []string{"report", workerName}, payload)
	if err != nil {
		return out, err
	}
	if out == "" {
		out = fmt.Sprintf("reported %s for worker %s", rt, workerName)
	}
	return out, nil
}

// RunCmd executes an allowlisted command directly without invoking a shell.
func (s *Sandbox) RunCmd(ctx context.Context, command string, explicitArgs []string, stdinText string) (output string, reported bool, err error) {
	cmdText := strings.TrimSpace(command)
	if cmdText == "" {
		return "", false, errors.New("command is required")
	}

	var bin string
	var args []string
	if len(explicitArgs) > 0 {
		bin = cmdText
		args = explicitArgs
	} else {
		parts, perr := splitSafeArgv(cmdText)
		if perr != nil {
			return "", false, perr
		}
		if len(parts) == 0 {
			return "", false, errors.New("empty command")
		}
		bin = parts[0]
		args = parts[1:]
	}

	// Reject shell metacharacter injection in bin.
	if strings.ContainsAny(bin, ";|&`$()<>") {
		return "", false, fmt.Errorf("sandbox violation: disallowed shell metacharacters in command %q", bin)
	}

	base := filepath.Base(bin)
	if !s.AllowedCommands[base] {
		return "", false, fmt.Errorf("sandbox violation: command %q is not in allowlist", base)
	}

	// Only allow bare command names (resolved via PATH) or the exact configured CuriaBin.
	execPath := ""
	if strings.ContainsRune(bin, os.PathSeparator) {
		if base == "curia" && s.CuriaBin != "" && filepath.Clean(bin) == filepath.Clean(s.CuriaBin) {
			execPath = s.CuriaBin
		} else {
			return "", false, fmt.Errorf("sandbox violation: path-qualified executable %q is not allowed", bin)
		}
	} else if base == "curia" && s.CuriaBin != "" {
		execPath = s.CuriaBin
	} else {
		p, lerr := exec.LookPath(base)
		if lerr != nil {
			return "", false, fmt.Errorf("executable %q not found in PATH", base)
		}
		execPath = p
	}

	// Strictly validate all arguments for filesystem commands (including relative symlinks,
	// hyphen-attached path flags like `-f/etc/passwd`, and read-only vs write confinement).
	if err := s.validateCmdArgs(base, args); err != nil {
		return "", false, err
	}

	timeout := s.CmdTimeout
	if timeout <= 0 {
		timeout = DefaultCmdTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	overrides := map[string]string{}
	if s.StateDir != "" {
		overrides["CURIA_HOME"] = s.StateDir
	}
	if s.WorkerName != "" {
		overrides["CURIA_WORKER"] = s.WorkerName
	}
	if s.CuriaBin != "" {
		curDir := filepath.Dir(s.CuriaBin)
		curPath := os.Getenv("PATH")
		if !strings.HasPrefix(curPath, curDir+":") {
			overrides["PATH"] = curDir + ":" + curPath
		}
	}

	cmd := exec.CommandContext(cctx, execPath, args...)
	cmd.Dir = s.WorkDir
	cmd.Env = SanitizeSubprocessEnv(os.Environ(), overrides)
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText)
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	runErr := cmd.Run()
	outStr := RedactSecrets(truncateString(strings.TrimSpace(buf.String()), MaxCmdOutputBytes), s.APIKey)
	isReport := base == "curia" && len(args) > 0 && args[0] == "report"
	if runErr != nil {
		return outStr, false, runErr
	}
	return outStr, isReport, nil
}

// validateCmdArgs enforces strict argument & path confinement for filesystem commands.
func (s *Sandbox) validateCmdArgs(base string, args []string) error {
	switch base {
	case "curia", "echo":
		return nil
	case "pwd":
		if len(args) > 0 {
			return fmt.Errorf("sandbox violation: pwd does not accept arguments")
		}
		return nil
	}

	allowWrite := base == "mkdir" || base == "touch"
	endOfFlags := false
	expectNumeric := false

	for _, a := range args {
		if expectNumeric {
			if !isDigitsOnly(a) {
				return fmt.Errorf("sandbox violation: %s expects numeric count, got %q", base, a)
			}
			expectNumeric = false
			continue
		}
		if !endOfFlags && a == "--" {
			endOfFlags = true
			continue
		}
		if !endOfFlags && strings.HasPrefix(a, "-") && a != "-" {
			ok, needsNum := isAllowedSafeFlag(base, a)
			if !ok {
				return fmt.Errorf("sandbox violation: flag %q is not allowed for %s", a, base)
			}
			expectNumeric = needsNum
			continue
		}
		if a == "-" {
			return fmt.Errorf("sandbox violation: stdin placeholder '-' is not allowed for %s", base)
		}
		// Every non-flag argument is validated against sandbox boundaries (resolving symlinks).
		if _, err := s.ResolvePath(a, allowWrite); err != nil {
			return fmt.Errorf("sandbox violation in %s argument %q: %w", base, a, err)
		}
	}
	if expectNumeric {
		return fmt.Errorf("sandbox violation: %s missing numeric argument", base)
	}
	return nil
}

func isAllowedSafeFlag(base, flag string) (allowed bool, needsNumericArg bool) {
	if strings.HasPrefix(flag, "--") {
		return false, false
	}
	body := flag[1:]
	if body == "" {
		return false, false
	}
	switch base {
	case "ls":
		return allCharsIn(body, "la1hFrtS"), false
	case "cat":
		return allCharsIn(body, "nbsAETv"), false
	case "wc":
		return allCharsIn(body, "lwcLm"), false
	case "mkdir":
		return allCharsIn(body, "pv"), false
	case "touch":
		return allCharsIn(body, "acm"), false
	case "head", "tail":
		if body == "n" || body == "c" {
			return true, true
		}
		if (body[0] == 'n' || body[0] == 'c') && len(body) > 1 && isDigitsOnly(body[1:]) {
			return true, false
		}
		if isDigitsOnly(body) {
			return true, false
		}
		return allCharsIn(body, "qv"), false
	default:
		return false, false
	}
}

func allCharsIn(s, charset string) bool {
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(charset, s[i]) < 0 {
			return false
		}
	}
	return len(s) > 0
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	start := 0
	if s[0] == '+' && len(s) > 1 {
		start = 1
	}
	for i := start; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// splitSafeArgv parses a simple whitespace-separated command string with quote support
// while rejecting shell chaining/redirection operators.
func splitSafeArgv(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if !inSingle && !inDouble {
			switch ch {
			case ';', '|', '&', '`', '<', '>', '\n', '\r':
				return nil, fmt.Errorf("sandbox violation: shell operator %q is forbidden in run_cmd", string(ch))
			case '$':
				if i+1 < len(s) && s[i+1] == '(' {
					return nil, errors.New("sandbox violation: command substitution '$(' is forbidden in run_cmd")
				}
			case ' ', '\t':
				if cur.Len() > 0 {
					out = append(out, cur.String())
					cur.Reset()
				}
				continue
			}
		}
		cur.WriteByte(ch)
	}
	if inSingle || inDouble {
		return nil, errors.New("unterminated quote in command")
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out, nil
}
