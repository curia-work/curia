package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/util"
)

func newDaemonInstanceID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("inst-%d-%d", os.Getpid(), time.Now().UnixNano())
}

// handleUDSSecretaryStart executes `curia start --new -d` / `--restart -d` from inside the
// unsandboxed daemon process via UDS so callers running inside a restricted sandbox
// (without /tmp/tmux-* access) or inside the secretary's own pane/shell reliably rotate
// or restart the secretary session without being blocked or reaped.
func (d *Daemon) handleUDSSecretaryStart(ctx context.Context, params map[string]any) (map[string]any, int, error) {
	detach := boolVal(params, "detach", true)
	if !detach {
		return nil, 1, fmt.Errorf("secretary.start via daemon UDS requires --detach")
	}
	host := strings.TrimSpace(strVal(params, "host"))
	if strings.EqualFold(host, "daemon") {
		return nil, 1, fmt.Errorf("secretary.start via daemon UDS does not support --host daemon")
	}

	newFlag := boolVal(params, "new", false)
	restartFlag := boolVal(params, "restart", false)
	secAgent := strings.TrimSpace(strVal(params, "secretary_agent"))
	extraArgs := stringSliceVal(params, "extra_args")

	exe := strings.TrimSpace(d.opts.CuriaBin)
	if exe == "" {
		resolved, err := util.ResolveCuriaBin("", true)
		if err != nil {
			return nil, 1, fmt.Errorf("resolve curia binary: %w", err)
		}
		exe = resolved
	}

	args := []string{"start", "-d"}
	if newFlag {
		args = append(args, "--new")
	}
	if restartFlag {
		args = append(args, "--restart")
	}
	if secAgent != "" {
		args = append(args, "--secretary-agent", secAgent)
	}
	if host != "" {
		args = append(args, "--host", host)
	}
	if len(extraArgs) > 0 {
		args = append(args, "--")
		args = append(args, extraArgs...)
	}

	d.secStartUDSMu.Lock()
	defer d.secStartUDSMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd := exec.CommandContext(cmdCtx, exe, args...)
	cmd.Env = append(buildSecretaryAutostartEnv(os.Environ(), d.Home), "CURIA_SKIP_START_UDS=1")
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		code := 1
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() > 0 {
			code = ee.ExitCode()
		}
		errMsg := strings.TrimSpace(stderrBuf.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdoutBuf.String())
		}
		if errMsg != "" {
			return nil, code, fmt.Errorf("%s", errMsg)
		}
		return nil, code, err
	}

	d.invalidateSecretaryTmuxCache()
	d.triggerSecretaryLivenessSync()
	d.syncTranscriptWatches()
	d.broadcastStateAsync(true, "secretary.started", false)

	out := map[string]any{
		"ok":     true,
		"stdout": stdoutBuf.String(),
	}
	if stderrBuf.Len() > 0 {
		out["stderr"] = stderrBuf.String()
	}
	return out, 0, nil
}

func stringSliceVal(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		if len(v) == 0 {
			return nil
		}
		out := make([]string, len(v))
		copy(out, v)
		return out
	case []any:
		if len(v) == 0 {
			return nil
		}
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}
