package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pkg/sftp"
	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/uds"
	"github.com/curia-work/curia/internal/util"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

const defaultRemoteTmuxSession = "curia-remote"

var validRemoteSessionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// RemoteHostConfig is the normalized SSH host specification from config.json["hosts"] or CLI --host.
type RemoteHostConfig struct {
	Alias        string
	Target       string
	TmuxSession  string
	IdentityFile string
	Port         int
	Env          map[string]string
}

// ResolveRemoteHost resolves hostSpec against config.json["hosts"] aliases and validates safety.
func ResolveRemoteHost(hostSpec string, cfg *config.Config) (RemoteHostConfig, error) {
	raw := strings.TrimSpace(hostSpec)
	hc := RemoteHostConfig{
		Target:      raw,
		TmuxSession: defaultRemoteTmuxSession,
	}
	if raw == "" {
		return hc, wrapErr(ErrInvalidInput, "host target must not be empty")
	}
	if cfg != nil && cfg.Raw != nil {
		if hostsMap, ok := cfg.Raw["hosts"].(map[string]any); ok {
			if rawEntry, found := hostsMap[raw]; found {
				hc.Alias = raw
				switch v := rawEntry.(type) {
				case string:
					if s := strings.TrimSpace(v); s != "" {
						hc.Target = s
					}
				case map[string]any:
					for _, k := range []string{"target", "host", "ssh_target"} {
						if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
							hc.Target = strings.TrimSpace(s)
							break
						}
					}
					if s, ok := v["tmux_session"].(string); ok && strings.TrimSpace(s) != "" {
						ts := strings.TrimSpace(s)
						if !validRemoteSessionRE.MatchString(ts) {
							return hc, wrapErr(ErrInvalidInput, "invalid tmux_session %q", ts)
						}
						hc.TmuxSession = ts
					}
					if s, ok := v["identity_file"].(string); ok && strings.TrimSpace(s) != "" {
						hc.IdentityFile = strings.TrimSpace(s)
					} else if s, ok := v["key"].(string); ok && strings.TrimSpace(s) != "" {
						hc.IdentityFile = strings.TrimSpace(s)
					}
					switch p := v["port"].(type) {
					case float64:
						if int(p) > 0 {
							hc.Port = int(p)
						}
					case int:
						if p > 0 {
							hc.Port = p
						}
					case string:
						if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n > 0 {
							hc.Port = n
						}
					}
					if envMap, ok := v["env"].(map[string]any); ok && len(envMap) > 0 {
						clean := map[string]string{}
						for k, val := range envMap {
							if !agents.ValidEnvKey(k) {
								return hc, wrapErr(ErrInvalidInput, "invalid host env key %q", k)
							}
							if agents.IsProtectedEnvKey(k) {
								continue
							}
							sv := fmt.Sprint(val)
							if strings.ContainsRune(sv, 0) {
								return hc, wrapErr(ErrInvalidInput, "invalid host env value for %q: contains NUL", k)
							}
							clean[k] = sv
						}
						hc.Env = clean
					}
				}
			}
		}
	}
	if err := remote.ValidateSSHTarget(hc.Target); err != nil {
		return hc, wrapErr(ErrInvalidInput, "%v", err)
	}
	return hc, nil
}

func (m *Manager) loadSSHConfig() *remote.SSHConfig {
	if strings.TrimSpace(m.SSHConfig) != "" {
		return remote.LoadSSHConfigFile(m.SSHConfig, "")
	}
	return remote.LoadDefaultSSHConfig()
}

func dialTargetFor(hc RemoteHostConfig) string {
	if hc.Port <= 0 {
		return hc.Target
	}
	u, h, p, err := remote.ParseTargetSpec(hc.Target)
	if err != nil || p > 0 {
		return hc.Target
	}
	var b strings.Builder
	if u != "" {
		b.WriteString(u)
		b.WriteByte('@')
	}
	if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
		fmt.Fprintf(&b, "[%s]:%d", h, hc.Port)
	} else {
		fmt.Fprintf(&b, "%s:%d", h, hc.Port)
	}
	return b.String()
}

func (m *Manager) dialRemote(ctx context.Context, hc RemoteHostConfig) (*ssh.Client, func() error, error) {
	opts := remote.DialOptions{SSHConfig: m.loadSSHConfig()}
	if hc.IdentityFile != "" {
		exp := remote.ExpandTilde(hc.IdentityFile, "")
		if raw, err := os.ReadFile(exp); err == nil {
			if signer, perr := ssh.ParsePrivateKey(raw); perr == nil {
				opts.ExtraAuthMethods = append(opts.ExtraAuthMethods, ssh.PublicKeys(signer))
			}
		}
	}
	bundle, _, err := remote.DialSSH(ctx, dialTargetFor(hc), opts)
	if err != nil {
		return nil, nil, err
	}
	return bundle.Client, bundle.Close, nil
}

func remoteHostFromWorker(w registry.Worker, cfg *config.Config) (RemoteHostConfig, error) {
	lookup := w.String("host_alias")
	if lookup == "" {
		lookup = w.String("host")
	}
	hc, err := ResolveRemoteHost(lookup, cfg)
	if err != nil {
		// Fall back to direct target stored on worker if alias was removed.
		if t := w.String("host"); t != "" && t != lookup {
			hc, err = ResolveRemoteHost(t, cfg)
		}
		if err != nil {
			return hc, err
		}
	}
	if rs := w.String("remote_session"); rs != "" && validRemoteSessionRE.MatchString(rs) {
		hc.TmuxSession = rs
	}
	if rawEnv, ok := w["host_env"].(map[string]any); ok && len(rawEnv) > 0 {
		merged := map[string]string{}
		for k, v := range rawEnv {
			if agents.ValidEnvKey(k) && !agents.IsProtectedEnvKey(k) {
				merged[k] = fmt.Sprint(v)
			}
		}
		for k, v := range hc.Env {
			merged[k] = v
		}
		hc.Env = merged
	}
	return hc, nil
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func runSSHCommand(ctx context.Context, client *ssh.Client, cmd string, stdin string) (string, error) {
	sess, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	var out lockedBuffer
	sess.Stdout = &out
	sess.Stderr = &out
	if stdin != "" {
		sess.Stdin = strings.NewReader(stdin)
	}
	done := make(chan error, 1)
	go func() {
		done <- sess.Run(cmd)
	}()
	select {
	case <-ctx.Done():
		_ = sess.Close()
		<-done
		return out.String(), ctx.Err()
	case err := <-done:
		return out.String(), err
	}
}

func remoteHomeDir(ctx context.Context, client *ssh.Client) (string, error) {
	out, err := runSSHCommand(ctx, client, `printf '%s' "$HOME"`, "")
	if err != nil {
		return "", err
	}
	h := strings.TrimSpace(out)
	if h == "" {
		return "", fmt.Errorf("empty remote $HOME")
	}
	return h, nil
}

func remoteDirExists(ctx context.Context, client *ssh.Client, dir string) bool {
	q := agents.ShellQuote(dir)
	_, err := runSSHCommand(ctx, client, fmt.Sprintf(`d=%s; case "$d" in "~") d="$HOME";; "~/"*) d="$HOME/${d#~/}";; esac; [ -d "$d" ]`, q), "")
	return err == nil
}

func remoteEnsureDir(ctx context.Context, client *ssh.Client, dir string, mode string) error {
	q := agents.ShellQuote(dir)
	cmd := fmt.Sprintf(`mkdir -p %s && chmod %s %s`, q, mode, q)
	out, err := runSSHCommand(ctx, client, cmd, "")
	if err != nil {
		return fmt.Errorf("remote mkdir %s: %v (%s)", dir, err, strings.TrimSpace(out))
	}
	return nil
}

type remoteWorkerPaths struct {
	RemoteDir   string
	WorkerDir   string
	WorkDir     string
	InitialMD   string
	BridgeSock  string
	CuriaBin    string
	AgySettings string
}

func makeRemoteWorkerPaths(rHome, name string) remoteWorkerPaths {
	base := path.Join(rHome, remote.DefaultRemoteDirName)
	wDir := path.Join(base, "workers", name)
	return remoteWorkerPaths{
		RemoteDir:   base,
		WorkerDir:   wDir,
		WorkDir:     path.Join(rHome, ".curia-remote", "work", name),
		InitialMD:   path.Join(wDir, "initial.md"),
		BridgeSock:  path.Join(base, "agent.sock"),
		CuriaBin:    path.Join(base, "bin", "curia"),
		AgySettings: path.Join(wDir, "agy-settings.json"),
	}
}

func (m *Manager) ensureBridgeToken(name string, rotate bool) (string, error) {
	tokFile := filepath.Join(m.Home, "workers", name, "bridge.token")
	if !rotate {
		if b, err := m.readWorkerFile(name, "bridge.token"); err == nil {
			if tok := strings.TrimSpace(string(b)); tok != "" {
				return tok, nil
			}
		}
	}
	var rb [32]byte
	if _, err := rand.Read(rb[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(rb[:])
	if err := util.AtomicWriteFile(tokFile, []byte(tok+"\n"), 0o600, 0o755); err != nil {
		return "", err
	}
	return tok, nil
}

func writeSFTPFile(sc *sftp.Client, remotePath string, data []byte, perm os.FileMode) error {
	dir := path.Dir(remotePath)
	_ = sc.MkdirAll(dir)
	tmp := fmt.Sprintf("%s.%d.tmp", remotePath, os.Getpid())
	f, err := sc.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = sc.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = sc.Remove(tmp)
		return err
	}
	_ = sc.Chmod(tmp, perm)
	if err := sc.PosixRename(tmp, remotePath); err != nil {
		_ = sc.Remove(remotePath)
		if err2 := sc.Rename(tmp, remotePath); err2 != nil {
			_ = sc.Remove(tmp)
			return err2
		}
	}
	return nil
}

func (m *Manager) deployRemoteWorkerFiles(ctx context.Context, client *ssh.Client, name, initialMD string, ag agents.Agent, cfg *config.Config) (remoteWorkerPaths, error) {
	rHome, err := remoteHomeDir(ctx, client)
	if err != nil {
		return remoteWorkerPaths{}, err
	}
	rpaths := makeRemoteWorkerPaths(rHome, name)

	// Deploy static Go curia binary via internal/remote (zero Python!).
	depRes, depErr := remote.EnsureRemoteBinary(ctx, client, remote.DeployOptions{
		RemoteDir: rpaths.RemoteDir,
		Provider: remote.DefaultBinaryProvider{
			SearchDirs: []string{filepath.Dir(m.CuriaBin)},
		},
	})
	if ctx.Err() != nil {
		return rpaths, fmt.Errorf("deploy remote binary: %w", ctx.Err())
	}
	if depErr == nil && depRes != nil && depRes.RemoteBinaryPath != "" {
		rpaths.CuriaBin = depRes.RemoteBinaryPath
	}

	sc, err := sftp.NewClient(client, sftp.UseConcurrentWrites(true))
	if err != nil {
		// Fallback to POSIX sh writes when SFTP subsystem isn't enabled on test SSH server.
		if err := remoteEnsureDir(ctx, client, rpaths.WorkerDir, "0700"); err != nil {
			return rpaths, err
		}
		_, err = runSSHCommand(ctx, client, fmt.Sprintf("cat > %s && chmod 600 %s", agents.ShellQuote(rpaths.InitialMD), agents.ShellQuote(rpaths.InitialMD)), initialMD)
		return rpaths, err
	}
	defer sc.Close()

	_ = sc.MkdirAll(rpaths.WorkerDir)
	_ = sc.Chmod(rpaths.WorkerDir, 0o700)
	if err := writeSFTPFile(sc, rpaths.InitialMD, []byte(initialMD), 0o600); err != nil {
		return rpaths, fmt.Errorf("upload remote initial.md: %w", err)
	}

	if ag.Spec().Protocol == "agy" {
		settings := agents.BuildAgySettings(cfg, "")
		if len(settings) > 0 {
			if b, jerr := json.MarshalIndent(settings, "", "  "); jerr == nil {
				_ = writeSFTPFile(sc, rpaths.AgySettings, append(b, '\n'), 0o600)
			}
		} else {
			rpaths.AgySettings = ""
		}
	} else {
		rpaths.AgySettings = ""
	}

	// Ensure remote CLI hooks (e.g. ~/.gemini/config/hooks.json) are installed and any
	// legacy agentsec-worker hooks are migrated before the worker process starts.
	if ag.Spec().External && rpaths.CuriaBin != "" {
		_, _ = remote.SyncRemoteHooks(ctx, client, remote.SyncHooksOptions{
			RemoteBin: rpaths.CuriaBin,
			Agents:    []string{ag.Spec().Protocol},
		})
	}
	return rpaths, nil
}

// notifyDaemonRemoteSync asks the running local curia daemon (via UDS `remote.sync`) to
// connect the host's HostMux (`curia remote-agent --stdio` -> `~/.curia-remote/agent.sock`)
// and register or revoke the worker's bridge token synchronously.
func (m *Manager) notifyDaemonRemoteSync(name string, hc RemoteHostConfig, token, remoteBin string, revoke bool) {
	sock := config.ControlSocketPath(m.Home)
	if _, err := os.Stat(sock); err != nil {
		return
	}
	hostSpec := hc.Alias
	if hostSpec == "" {
		hostSpec = hc.Target
	}
	params := map[string]any{
		"host":         hostSpec,
		"worker":       name,
		"tmux_session": hc.TmuxSession,
		"revoke":       revoke,
	}
	if token != "" {
		params["token"] = token
	}
	if remoteBin != "" {
		params["remote_bin"] = remoteBin
	}
	cli := uds.NewClient(sock)
	syncCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	_, _ = cli.CallContext(syncCtx, "remote.sync", params, uds.DefaultContext())
}

func (m *Manager) daemonUDSAlive(ctx context.Context, sock string) bool {
	if _, err := os.Stat(sock); err != nil {
		return false
	}
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := uds.NewClient(sock).CallContext(pingCtx, "health.ping", map[string]any{}, uds.DefaultContext())
	return err == nil && resp != nil && resp.Error == nil
}

func (m *Manager) withDaemonStartLock(fn func() error) error {
	if err := os.MkdirAll(m.Home, 0o700); err != nil {
		return err
	}
	// Distinct from daemon_cmd.go's `.daemon-start.lock` so invoking `curia daemon start`
	// as a child process while holding this lock can never self-deadlock.
	lockPath := filepath.Join(m.Home, ".daemon-autostart.lock")
	fd, err := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("open daemon start lock: %w", err)
	}
	defer syscall.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		return fmt.Errorf("flock daemon start lock: %w", err)
	}
	defer func() { _ = unix.Flock(fd, unix.LOCK_UN) }()
	return fn()
}

func tcpPortAvailable(host string, port int) bool {
	if port <= 0 {
		return true
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

func (m *Manager) ensureLocalDaemonRunning(ctx context.Context, cfg *config.Config) (string, error) {
	sock := config.ControlSocketPath(m.Home)
	if m.daemonUDSAlive(ctx, sock) {
		return sock, nil
	}

	var readySock string
	err := m.withDaemonStartLock(func() error {
		// Double-check after acquiring the per-home lock in case a concurrent spawn/wake started it.
		sock = config.ControlSocketPath(m.Home)
		if m.daemonUDSAlive(ctx, sock) {
			readySock = sock
			return nil
		}

		if m.StartDaemonFn != nil {
			if err := m.StartDaemonFn(ctx); err != nil {
				// Re-check UDS in case another process started the daemon concurrently.
				sock = config.ControlSocketPath(m.Home)
				if m.daemonUDSAlive(ctx, sock) {
					readySock = sock
					return nil
				}
				return fmt.Errorf("auto-start local curia daemon failed: %w", err)
			}
		} else {
			host := "127.0.0.1"
			port := 17830
			if cfg != nil {
				if strings.TrimSpace(cfg.DaemonHost) != "" {
					host = strings.TrimSpace(cfg.DaemonHost)
				}
				if cfg.DaemonPort > 0 {
					port = cfg.DaemonPort
				}
			}
			// If the default/configured port is already bound (e.g. another CURIA_HOME or service),
			// fall back to an ephemeral free port (--port 0) instead of failing on bind conflict.
			if port > 0 && !tcpPortAvailable(host, port) {
				port = 0
			}
			runStart := func(p int) (string, error) {
				if util.IsGoTestBinary(m.CuriaBin) {
					return "", fmt.Errorf("refusing to invoke go test binary %q as curia daemon", m.CuriaBin)
				}
				startCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				cmd := exec.CommandContext(startCtx, m.CuriaBin, "daemon", "start",
					"--home", m.Home,
					"--host", host,
					"--port", strconv.Itoa(p),
				)
				out, err := cmd.CombinedOutput()
				return strings.TrimSpace(string(out)), err
			}
			outStr, err := runStart(port)
			if err != nil {
				sock = config.ControlSocketPath(m.Home)
				if m.daemonUDSAlive(ctx, sock) {
					readySock = sock
					return nil
				}
				// Retry once with ephemeral port 0 if a racing process grabbed the port.
				if port > 0 {
					if out2, err2 := runStart(0); err2 == nil {
						err = nil
					} else {
						outStr = out2
						err = err2
					}
				}
				if err != nil {
					sock = config.ControlSocketPath(m.Home)
					if m.daemonUDSAlive(ctx, sock) {
						readySock = sock
						return nil
					}
					return fmt.Errorf("auto-start local curia daemon failed: %v (%s)", err, outStr)
				}
			}
		}

		deadline := m.Now().Add(8 * time.Second)
		for {
			sock = config.ControlSocketPath(m.Home)
			if m.daemonUDSAlive(ctx, sock) {
				readySock = sock
				return nil
			}
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("waiting for local curia daemon UDS socket %s: %w", sock, err)
			}
			if !m.Now().Before(deadline) {
				return fmt.Errorf("local curia daemon did not become ready on %s within 8s; run `curia daemon start` and retry", sock)
			}
			m.Sleep(200 * time.Millisecond)
		}
	})
	if err != nil {
		return "", err
	}
	return readySock, nil
}

func (m *Manager) waitRemoteBridgeSocket(ctx context.Context, client *ssh.Client, sockPath string) error {
	if m.VerifyRemoteSockFn != nil {
		return m.VerifyRemoteSockFn(ctx, client, sockPath)
	}
	if client == nil || strings.TrimSpace(sockPath) == "" {
		return fmt.Errorf("missing ssh client or remote bridge socket path")
	}
	qSock := agents.ShellQuote(sockPath)
	deadline := m.Now().Add(5 * time.Second)
	for {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := runSSHCommand(probeCtx, client, fmt.Sprintf("[ -S %s ]", qSock), "")
		cancel()
		if err == nil {
			return nil
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if !m.Now().Before(deadline) {
			return fmt.Errorf("remote bridge socket %s does not exist after remote.sync", sockPath)
		}
		m.Sleep(250 * time.Millisecond)
	}
}

// ensureRemoteBridgeReady is Defense 0 for remote workers (`curia spawn --host` / `curia wake`):
// it guarantees the local `curia daemon` (with HostMux) is running (auto-starting it if needed),
// runs synchronous UDS `remote.sync` so `curia remote-agent` connects and registers the worker's
// bridge token, and verifies that `~/.curia-remote/agent.sock` is actually present on the remote
// host BEFORE launching the remote tmux worker — preventing deaf-mute remote workers.
func (m *Manager) ensureRemoteBridgeReady(ctx context.Context, client *ssh.Client, name string, hc RemoteHostConfig, token string, rpaths remoteWorkerPaths, cfg *config.Config) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sock, err := m.ensureLocalDaemonRunning(ctx, cfg)
	if err != nil {
		return wrapErr(ErrPrecondition, "remote worker %s aborted (no local bridge daemon): %v", name, err)
	}

	hostSpec := hc.Alias
	if hostSpec == "" {
		hostSpec = hc.Target
	}
	params := map[string]any{
		"host":         hostSpec,
		"worker":       name,
		"tmux_session": hc.TmuxSession,
		"revoke":       false,
	}
	if token != "" {
		params["token"] = token
	}
	if rpaths.CuriaBin != "" {
		params["remote_bin"] = rpaths.CuriaBin
	}

	syncCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	resp, err := uds.NewClient(sock).CallContext(syncCtx, "remote.sync", params, uds.DefaultContext())
	cancel()
	if err != nil {
		return wrapErr(ErrPrecondition, "remote worker %s aborted: daemon remote.sync for %s failed (%v); run `curia daemon status` / `curia daemon start`", name, hostSpec, err)
	}
	if resp == nil {
		return wrapErr(ErrPrecondition, "remote worker %s aborted: daemon remote.sync returned empty response", name)
	}
	if resp.Error != nil {
		return wrapErr(ErrPrecondition, "remote worker %s aborted: daemon remote.sync for %s failed: %s", name, hostSpec, resp.Error.Message)
	}
	resMap, _ := resp.Result.(map[string]any)
	if resMap == nil {
		return wrapErr(ErrPrecondition, "remote worker %s aborted: daemon remote.sync returned unexpected payload", name)
	}
	if skipped, _ := resMap["skipped"].(bool); skipped {
		return wrapErr(ErrPrecondition, "remote worker %s aborted: local curia daemon has remote bridge (HostMux) disabled", name)
	}
	if okVal, _ := resMap["ok"].(bool); !okVal {
		return wrapErr(ErrPrecondition, "remote worker %s aborted: daemon remote.sync for %s did not succeed", name, hostSpec)
	}

	if err := m.waitRemoteBridgeSocket(ctx, client, rpaths.BridgeSock); err != nil {
		return wrapErr(ErrPrecondition, "remote worker %s aborted: remote bridge socket %s is not ready on %s (%v); check `curia daemon status` and retry", name, rpaths.BridgeSock, hc.Target, err)
	}
	return nil
}

func remoteSpawnTmuxWindow(ctx context.Context, client *ssh.Client, session, name, dir, cmd string, env map[string]string) (string, error) {
	qSess := agents.ShellQuote(session)
	qName := agents.ShellQuote(name)
	qDir := agents.ShellQuote(dir)
	var envExports []string
	for k, v := range env {
		if agents.ValidEnvKey(k) {
			envExports = append(envExports, fmt.Sprintf("%s=%s", k, agents.ShellQuote(v)))
		}
	}
	fullCmd := cmd
	if len(envExports) > 0 {
		fullCmd = "env " + strings.Join(envExports, " ") + " sh -c " + agents.ShellQuote(cmd)
	}
	qCmd := agents.ShellQuote(fullCmd)

	script := fmt.Sprintf(`d=%s
case "$d" in
  "~") d="$HOME" ;;
  "~/"*) d="$HOME/${d#~/}" ;;
esac
if tmux has-session -t =%s 2>/dev/null; then
  tmux new-window -d -t =%s: -P -F '#{window_id}' -n %s -c "$d" %s
else
  tmux new-session -d -s %s -n %s -x 120 -y 40 -P -F '#{window_id}' -c "$d" %s
fi`, qDir, qSess, qSess, qName, qCmd, qSess, qName, qCmd)

	out, err := runSSHCommand(ctx, client, script, "")
	if err != nil {
		return "", fmt.Errorf("remote tmux spawn %q failed: %v (%s)", name, err, strings.TrimSpace(out))
	}
	winID := strings.TrimSpace(out)
	if lines := strings.Split(winID, "\n"); len(lines) > 0 {
		winID = strings.TrimSpace(lines[len(lines)-1])
	}
	if winID == "" {
		return "", fmt.Errorf("remote tmux spawn %q returned empty window id", name)
	}
	return winID, nil
}

func (m *Manager) remoteWindowAlive(ctx context.Context, w registry.Worker, cfg *config.Config) bool {
	hc, err := remoteHostFromWorker(w, cfg)
	if err != nil {
		return false
	}
	client, closeFn, err := m.dialRemote(ctx, hc)
	if err != nil {
		return false
	}
	defer closeFn()
	win := w.String("window")
	if win == "" {
		return false
	}
	out, err := runSSHCommand(ctx, client, fmt.Sprintf("tmux list-windows -t =%s -F '#{window_id}' 2>/dev/null", agents.ShellQuote(hc.TmuxSession)), "")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == win {
			return true
		}
	}
	return false
}

// isRemoteTmuxOutputGone reports whether remote tmux output proves the target
// window/session/server does not exist on the remote host (as opposed to SSH
// transport/auth errors or tmux permission/missing-binary failures).
func isRemoteTmuxOutputGone(out string) bool {
	low := strings.ToLower(strings.TrimSpace(out))
	if low == "" {
		return false
	}
	if strings.Contains(low, "permission denied") ||
		strings.Contains(low, "operation not permitted") ||
		strings.Contains(low, "command not found") ||
		strings.Contains(low, "error connecting to") {
		return false
	}
	return strings.Contains(low, "can't find window") ||
		strings.Contains(low, "can't find session") ||
		strings.Contains(low, "can't find pane") ||
		strings.Contains(low, "no server running")
}

// ParseRemoteTmuxWindowsOutput parses `tmux list-windows -F '#{window_id}|#{window_name}|#{pane_dead}'` output.
func ParseRemoteTmuxWindowsOutput(out string) []RemoteTmuxWindow {
	var wins []RemoteTmuxWindow
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) < 2 {
			continue
		}
		wid := strings.TrimSpace(parts[0])
		if wid == "" {
			continue
		}
		wname := strings.TrimSpace(parts[1])
		dead := len(parts) >= 3 && strings.TrimSpace(parts[2]) == "1"
		wins = append(wins, RemoteTmuxWindow{
			ID:   wid,
			Name: wname,
			Dead: dead,
		})
	}
	return wins
}

func (m *Manager) remoteKillTmuxWindowByHost(ctx context.Context, hc RemoteHostConfig, win string) error {
	win = strings.TrimSpace(win)
	if win == "" {
		return nil
	}
	if m.RemoteKillWindowFn != nil {
		err := m.RemoteKillWindowFn(ctx, hc, win)
		if err != nil && isRemoteTmuxOutputGone(err.Error()) {
			return nil
		}
		return err
	}
	client, closeFn, err := m.dialRemote(ctx, hc)
	if err != nil {
		return fmt.Errorf("ssh dial %s to kill remote window %s failed: %w", hc.Target, win, err)
	}
	defer closeFn()
	out, err := runSSHCommand(ctx, client, fmt.Sprintf("tmux kill-window -t %s", agents.ShellQuote(win)), "")
	if err != nil {
		if isRemoteTmuxOutputGone(out) {
			return nil
		}
		msg := strings.TrimSpace(out)
		if msg != "" {
			return fmt.Errorf("remote tmux kill-window -t %s on %s failed: %v (%s)", win, hc.Target, err, msg)
		}
		return fmt.Errorf("remote tmux kill-window -t %s on %s failed: %v", win, hc.Target, err)
	}
	return nil
}

func (m *Manager) remoteKillWindow(ctx context.Context, w registry.Worker, cfg *config.Config) error {
	win := strings.TrimSpace(w.String("window"))
	if win == "" {
		return nil
	}
	hc, err := remoteHostFromWorker(w, cfg)
	if err != nil {
		return err
	}
	return m.remoteKillTmuxWindowByHost(ctx, hc, win)
}

func (m *Manager) remoteListTmuxWindows(ctx context.Context, hc RemoteHostConfig) ([]RemoteTmuxWindow, error) {
	if m.RemoteListWindowsFn != nil {
		return m.RemoteListWindowsFn(ctx, hc)
	}
	client, closeFn, err := m.dialRemote(ctx, hc)
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s failed: %w", hc.Target, err)
	}
	defer closeFn()
	sess := hc.TmuxSession
	if sess == "" {
		sess = defaultRemoteTmuxSession
	}
	cmd := fmt.Sprintf("tmux list-windows -t =%s -F '#{window_id}|#{window_name}|#{pane_dead}'", agents.ShellQuote(sess))
	out, err := runSSHCommand(ctx, client, cmd, "")
	if err != nil {
		if isRemoteTmuxOutputGone(out) {
			return nil, nil
		}
		msg := strings.TrimSpace(out)
		if msg != "" {
			return nil, fmt.Errorf("remote tmux list-windows on %s failed: %v (%s)", hc.Target, err, msg)
		}
		return nil, fmt.Errorf("remote tmux list-windows on %s failed: %v", hc.Target, err)
	}
	return ParseRemoteTmuxWindowsOutput(out), nil
}

func (m *Manager) remoteCleanupFiles(ctx context.Context, w registry.Worker, name string, cfg *config.Config) {
	hc, err := remoteHostFromWorker(w, cfg)
	if err != nil {
		return
	}
	m.notifyDaemonRemoteSync(name, hc, "", "", true)
	if m.RemoteCleanupFn != nil {
		_ = m.RemoteCleanupFn(ctx, hc, name)
		return
	}
	client, closeFn, err := m.dialRemote(ctx, hc)
	if err != nil {
		return
	}
	defer closeFn()
	if rHome, err := remoteHomeDir(ctx, client); err == nil {
		rpaths := makeRemoteWorkerPaths(rHome, name)
		_, _ = runSSHCommand(ctx, client, fmt.Sprintf("rm -rf %s", agents.ShellQuote(rpaths.WorkerDir)), "")
	}
}

func (m *Manager) remoteSendInput(ctx context.Context, w registry.Worker, text string, submit bool, cfg *config.Config) error {
	win := w.String("window")
	if win == "" {
		return wrapErr(ErrPrecondition, "remote worker has no window")
	}
	hc, err := remoteHostFromWorker(w, cfg)
	if err != nil {
		return err
	}
	client, closeFn, err := m.dialRemote(ctx, hc)
	if err != nil {
		return err
	}
	defer closeFn()
	bufName := fmt.Sprintf("curia-send-%d-%d", os.Getpid(), m.Now().UnixNano())
	qBuf := agents.ShellQuote(bufName)
	qWin := agents.ShellQuote(win)
	submitPart := ""
	if submit {
		submitPart = fmt.Sprintf(" && sleep 0.5 && tmux send-keys -t %s Enter", qWin)
	}
	script := fmt.Sprintf("tmux load-buffer -b %s - && tmux paste-buffer -p -d -b %s -t %s%s", qBuf, qBuf, qWin, submitPart)
	out, err := runSSHCommand(ctx, client, script, text)
	if err != nil {
		return fmt.Errorf("remote tmux send failed: %v (%s)", err, strings.TrimSpace(out))
	}
	return nil
}

func (m *Manager) remoteSendKeys(ctx context.Context, w registry.Worker, keys []string, cfg *config.Config) error {
	win := w.String("window")
	if win == "" || len(keys) == 0 {
		return nil
	}
	hc, err := remoteHostFromWorker(w, cfg)
	if err != nil {
		return err
	}
	client, closeFn, err := m.dialRemote(ctx, hc)
	if err != nil {
		return err
	}
	defer closeFn()
	quoted := make([]string, len(keys))
	for i, k := range keys {
		quoted[i] = agents.ShellQuote(k)
	}
	_, err = runSSHCommand(ctx, client, fmt.Sprintf("tmux send-keys -t %s %s", agents.ShellQuote(win), strings.Join(quoted, " ")), "")
	return err
}

func (m *Manager) remoteCapturePane(ctx context.Context, w registry.Worker, lines int, cfg *config.Config) (string, error) {
	win := w.String("window")
	if win == "" {
		return "", wrapErr(ErrPrecondition, "remote worker has no window")
	}
	hc, err := remoteHostFromWorker(w, cfg)
	if err != nil {
		return "", err
	}
	client, closeFn, err := m.dialRemote(ctx, hc)
	if err != nil {
		return "", err
	}
	defer closeFn()
	extra := ""
	if lines > 0 {
		extra = fmt.Sprintf(" -S -%d", lines)
	}
	return runSSHCommand(ctx, client, fmt.Sprintf("tmux capture-pane -p -J%s -t %s", extra, agents.ShellQuote(win)), "")
}

// syncRemoteAttachmentViaDaemon tries to sync a local file via the running local daemon's
// UDS `remote.sync_attachments` RPC (which reuses the daemon's persistent HostMux SSH connection).
// Returns (res, handled, err). When handled==false, callers should fall back to direct SSH/SFTP.
// Context cancellation and RPC timeout return handled==true so large uploads are never double-sent.
func (m *Manager) syncRemoteAttachmentViaDaemon(ctx context.Context, hc RemoteHostConfig, localPath string, allowNonImage bool) (*remote.AttachmentSyncResult, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	sock := config.ControlSocketPath(m.Home)
	if _, err := os.Stat(sock); err != nil {
		return nil, false, nil
	}
	hostSpec := hc.Alias
	if hostSpec == "" {
		hostSpec = hc.Target
	}
	cli := uds.NewClient(sock)
	rpcCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := cli.CallContext(rpcCtx, "remote.sync_attachments", map[string]any{
		"host":            hostSpec,
		"tmux_session":    hc.TmuxSession,
		"path":            localPath,
		"allow_non_image": allowNonImage,
	}, uds.DefaultContext())
	if err != nil {
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			return nil, true, fmt.Errorf("daemon remote attachment sync timed out: %w", err)
		}
		return nil, false, nil
	}
	if resp == nil {
		return nil, false, nil
	}
	if resp.Error != nil {
		// Method unsupported by older daemon -> fall back to direct SSH.
		if resp.Error.Code == uds.ErrMethodNotFound {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("%s", resp.Error.Message)
	}
	resMap, ok := resp.Result.(map[string]any)
	if !ok || resMap == nil {
		return nil, false, nil
	}
	if skipped, _ := resMap["skipped"].(bool); skipped {
		return nil, false, nil
	}
	if rawErrs, ok := resMap["errors"].(map[string]any); ok {
		if msg, exists := rawErrs[localPath]; exists && fmt.Sprint(msg) != "" {
			return nil, true, fmt.Errorf("%s", fmt.Sprint(msg))
		}
	}
	if rawList, ok := resMap["results"].([]any); ok && len(rawList) > 0 {
		if b, jerr := json.Marshal(rawList[0]); jerr == nil {
			var parsed remote.AttachmentSyncResult
			if json.Unmarshal(b, &parsed) == nil && parsed.RemotePath != "" {
				return &parsed, true, nil
			}
		}
	}
	return nil, false, nil
}

// rewriteRemoteMessageAttachments detects local `[Attachments]` / `附图：` / explicit local image
// paths in text, uploads existing local files to the remote host via SFTP (reusing daemon HostMux
// when available, else a single direct Go SSH+SFTP connection), and rewrites paths in-place.
func (m *Manager) rewriteRemoteMessageAttachments(ctx context.Context, w registry.Worker, text string, cfg *config.Config) (rewritten string, synced []string, warnings []string) {
	if w == nil || strings.TrimSpace(w.String("host")) == "" {
		return text, nil, nil
	}
	if !strings.Contains(text, "/") && !strings.Contains(text, "~") {
		return text, nil, nil
	}
	hc, err := remoteHostFromWorker(w, cfg)
	if err != nil {
		return text, nil, []string{fmt.Sprintf("resolve remote host for attachment sync: %v", err)}
	}

	var (
		syncer  *remote.AttachmentSyncer
		closeFn func() error
	)
	defer func() {
		if syncer != nil {
			_ = syncer.Close()
		}
		if closeFn != nil {
			_ = closeFn()
		}
	}()

	ensureDirectSyncer := func(sctx context.Context) (*remote.AttachmentSyncer, error) {
		if syncer != nil {
			return syncer, nil
		}
		dialCtx, cancel := context.WithTimeout(sctx, 30*time.Second)
		defer cancel()
		cli, cf, derr := m.dialRemote(dialCtx, hc)
		if derr != nil {
			return nil, derr
		}
		closeFn = cf
		syncer = remote.NewAttachmentSyncer(cli, remote.AttachmentSyncOptions{})
		return syncer, nil
	}

	rw := remote.RewriteMessageAttachments(ctx, text, func(sctx context.Context, localPath string, allowNonImage bool) (*remote.AttachmentSyncResult, error) {
		if res, handled, derr := m.syncRemoteAttachmentViaDaemon(sctx, hc, localPath, allowNonImage); handled {
			return res, derr
		}
		s, serr := ensureDirectSyncer(sctx)
		if serr != nil {
			return nil, serr
		}
		opCtx, cancel := context.WithTimeout(sctx, 45*time.Second)
		defer cancel()
		return s.SyncFile(opCtx, localPath, remote.AttachmentSyncOptions{
			AllowNonImage: allowNonImage,
		})
	})

	for _, sr := range rw.Synced {
		if sr.RemotePath != "" {
			synced = append(synced, sr.RemotePath)
		}
	}
	return rw.Text, synced, rw.Warnings
}
