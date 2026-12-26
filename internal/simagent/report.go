package simagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ReportFields defines the structured fields of a `curia report` payload.
type ReportFields struct {
	Type   string
	DID    string
	Next   string
	Result string
	Ask    string
	Issue  string
	Notify string
}

// ReportEmitter submits Curia worker reports via real `curia report <worker>` when available,
// falling back to direct `reports/<worker>.log` + `events/sim-*.json` when running standalone.
type ReportEmitter struct {
	Engine     string
	StateDir   string
	WorkerName string
	SessionID  string
	CuriaBin   string
	Enabled    bool
}

// ResolveCuriaBin returns the best available `curia` executable path.
func (r *ReportEmitter) ResolveCuriaBin() string {
	if r.CuriaBin != "" {
		if st, err := os.Stat(r.CuriaBin); err == nil && !st.IsDir() {
			return r.CuriaBin
		}
	}
	if p, err := exec.LookPath("curia"); err == nil {
		return p
	}
	return ""
}

// FormatReport builds canonical Curia report stdin text.
func FormatReport(f ReportFields) string {
	rt := strings.TrimSpace(f.Type)
	if rt == "" {
		rt = "DONE"
	}
	did := strings.TrimSpace(f.DID)
	if did == "" {
		did = "Completed simulated step"
	}
	lines := []string{
		"TYPE: " + rt,
		"DID: " + did,
	}
	if s := strings.TrimSpace(f.Next); s != "" {
		lines = append(lines, "NEXT: "+s)
	}
	if s := strings.TrimSpace(f.Result); s != "" {
		lines = append(lines, "RESULT: "+s)
	}
	if s := strings.TrimSpace(f.Ask); s != "" {
		lines = append(lines, "ASK: "+s)
	}
	if s := strings.TrimSpace(f.Issue); s != "" {
		lines = append(lines, "ISSUE: "+s)
	}
	if s := strings.TrimSpace(f.Notify); s != "" {
		lines = append(lines, "NOTIFY: "+s)
	}
	return strings.Join(lines, "\n") + "\n"
}

// Emit submits a report unconditionally (when Force=true) or if Enabled is set.
func (r *ReportEmitter) Emit(ctx context.Context, fields ReportFields, force bool) error {
	if (!r.Enabled && !force) || r.StateDir == "" || r.WorkerName == "" {
		return nil
	}
	payload := FormatReport(fields)

	if bin := r.ResolveCuriaBin(); bin != "" {
		overrides := map[string]string{
			"CURIA_HOME":   r.StateDir,
			"CURIA_WORKER": r.WorkerName,
		}
		if r.Engine == "agy" && r.SessionID != "" {
			overrides["ANTIGRAVITY_CONVERSATION_ID"] = r.SessionID
		} else if r.Engine == "cursor" && r.SessionID != "" {
			overrides["CURSOR_CONVERSATION_ID"] = r.SessionID
		}
		if binDir := filepath.Dir(bin); binDir != "" {
			overrides["PATH"] = binDir + ":" + os.Getenv("PATH")
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		cmd := exec.CommandContext(cctx, bin, "report", r.WorkerName)
		cmd.Stdin = strings.NewReader(payload)
		cmd.Env = SanitizeEnv(os.Environ(), overrides)
		err := cmd.Run()
		cancel()
		if err == nil {
			return nil
		}
	}

	// Fallback: direct reports/<worker>.log + events/sim-*.json parity.
	repPath := filepath.Join(r.StateDir, "reports", r.WorkerName+".log")
	if err := os.MkdirAll(filepath.Dir(repPath), 0o755); err != nil {
		return err
	}
	entry := fmt.Sprintf("=== %s worker→secretary\n%s", utcNowISO(), payload)
	f, err := os.OpenFile(repPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, wErr := f.WriteString(entry)
	_ = f.Close()
	if wErr != nil {
		return wErr
	}

	evDir := filepath.Join(r.StateDir, "events")
	_ = os.MkdirAll(evDir, 0o755)
	evPath := filepath.Join(evDir, fmt.Sprintf("sim-%s-%d.json", r.WorkerName, time.Now().UnixMilli()))
	evDoc := map[string]any{
		"source": "worker:" + r.WorkerName,
		"target": "secretary",
		"kind":   "report",
		"type":   fields.Type,
		"body":   strings.TrimSpace(payload),
		"at":     utcNowISO(),
	}
	if b, err := json.Marshal(evDoc); err == nil {
		_ = os.WriteFile(evPath, append(b, '\n'), 0o644)
	}
	return nil
}

// RunWatch invokes real `curia watch [--once] [--timeout S]` and returns its stdout & exit code.
func (r *ReportEmitter) RunWatch(ctx context.Context, once bool, timeoutSec int) (string, int, error) {
	bin := r.ResolveCuriaBin()
	if bin == "" {
		return "", 1, fmt.Errorf("curia binary not found for watch")
	}
	args := []string{"watch"}
	if once {
		args = append(args, "--once")
	}
	if timeoutSec > 0 {
		args = append(args, "--timeout", strconv.Itoa(timeoutSec))
	}
	overrides := map[string]string{
		"CURIA_HOME": r.StateDir,
	}
	if r.WorkerName != "" {
		overrides["CURIA_WORKER"] = r.WorkerName
	}
	if r.SessionID != "" {
		overrides["ANTIGRAVITY_CONVERSATION_ID"] = r.SessionID
	}
	if binDir := filepath.Dir(bin); binDir != "" {
		overrides["PATH"] = binDir + ":" + os.Getenv("PATH")
	}
	waitDur := 15 * time.Second
	if timeoutSec > 0 {
		waitDur = time.Duration(timeoutSec+5) * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, waitDur)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Env = SanitizeEnv(os.Environ(), overrides)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 1
		}
	}
	return stdout.String(), exitCode, err
}

// RunCuriaCommand invokes an arbitrary `curia <args...>` subcommand (e.g. `silent`, `delegate`, `wait`).
func (r *ReportEmitter) RunCuriaCommand(ctx context.Context, args []string, stdinText string) (string, int, error) {
	bin := r.ResolveCuriaBin()
	if bin == "" {
		return "", 1, fmt.Errorf("curia binary not found")
	}
	overrides := map[string]string{
		"CURIA_HOME": r.StateDir,
	}
	if r.WorkerName != "" {
		overrides["CURIA_WORKER"] = r.WorkerName
	}
	if r.SessionID != "" {
		if r.Engine == "agy" {
			overrides["ANTIGRAVITY_CONVERSATION_ID"] = r.SessionID
		} else if r.Engine == "cursor" {
			overrides["CURSOR_CONVERSATION_ID"] = r.SessionID
		}
	}
	if binDir := filepath.Dir(bin); binDir != "" {
		overrides["PATH"] = binDir + ":" + os.Getenv("PATH")
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Env = SanitizeEnv(os.Environ(), overrides)
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText)
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 1
		}
	}
	return stdout.String(), exitCode, err
}
