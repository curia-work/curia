package workbench

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/curia-work/curia/internal/remote"
	"golang.org/x/crypto/ssh"
)

const (
	defaultTunnelKeepaliveInterval = 15 * time.Second
	defaultRemoteProbeTimeout      = 10 * time.Second
)

// SSHJumpHop mirrors desktop/src/types/bridge.ts SshJumpHop.
type SSHJumpHop struct {
	Raw  string `json:"raw"`
	User string `json:"user,omitempty"`
	Host string `json:"host"`
	Port int    `json:"port,omitempty"`
}

// SSHHostEntry mirrors desktop/src/types/bridge.ts SshHostEntry.
type SSHHostEntry struct {
	Alias               string       `json:"alias"`
	HostName            string       `json:"hostName"`
	User                string       `json:"user,omitempty"`
	Port                int          `json:"port"`
	IdentityFiles       []string     `json:"identityFiles"`
	ProxyJump           []SSHJumpHop `json:"proxyJump"`
	ForwardAgent        *bool        `json:"forwardAgent,omitempty"`
	ServerAliveInterval *int         `json:"serverAliveInterval,omitempty"`
}

// TunnelStatus describes the live status of a managed SSH loopback tunnel.
type TunnelStatus struct {
	ServerID   string    `json:"serverId"`
	Alive      bool      `json:"alive"`
	LocalPort  int       `json:"localPort,omitempty"`
	LocalURL   string    `json:"localUrl,omitempty"`
	WSBaseURL  string    `json:"wsBaseUrl,omitempty"`
	RemotePort int       `json:"remotePort,omitempty"`
	RemoteHost string    `json:"remoteHost,omitempty"`
	RemoteUDS  string    `json:"remoteUdsPath,omitempty"`
	CreatedAt  time.Time `json:"createdAt,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// ---------- OpenSSH Config Host Discovery (reusing internal/remote) ----------

// ListSSHHosts reads ~/.ssh/config (or configPath) and resolves all concrete Host aliases
// using internal/remote.ParseSSHConfig + Resolve.
func ListSSHHosts(configPath, homeDir string) []SSHHostEntry {
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	if configPath == "" {
		configPath = filepath.Join(homeDir, ".ssh", "config")
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return []SSHHostEntry{}
	}
	return ParseSSHHostEntries(string(data), filepath.Dir(configPath), homeDir)
}

// ParseSSHHostEntries parses OpenSSH config text into concrete deduplicated SSHHostEntry items,
// delegating Include expansion, option inheritance, and ProxyJump parsing to internal/remote.
func ParseSSHHostEntries(content, baseDir, homeDir string) []SSHHostEntry {
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	if baseDir == "" {
		baseDir = filepath.Join(homeDir, ".ssh")
	}

	sshCfg := remote.ParseSSHConfig(content, baseDir, homeDir)
	aliases := sshCfg.ConcreteAliases()
	if len(aliases) == 0 {
		return []SSHHostEntry{}
	}

	entries := make([]SSHHostEntry, 0, len(aliases))
	for _, alias := range aliases {
		resolved, err := sshCfg.Resolve(alias)
		if err != nil {
			continue
		}
		jumps := make([]SSHJumpHop, 0, len(resolved.ProxyJump))
		for _, j := range resolved.ProxyJump {
			jumps = append(jumps, SSHJumpHop{
				Raw:  j.Raw,
				User: j.User,
				Host: j.Host,
				Port: j.Port,
			})
		}
		ids := make([]string, len(resolved.IdentityFiles))
		copy(ids, resolved.IdentityFiles)

		entry := SSHHostEntry{
			Alias:         alias,
			HostName:      resolved.HostName,
			User:          resolved.User,
			Port:          resolved.Port,
			IdentityFiles: ids,
			ProxyJump:     jumps,
		}
		if resolved.ForwardAgent {
			fa := true
			entry.ForwardAgent = &fa
		}
		if resolved.ServerAliveInterval > 0 {
			sec := int(resolved.ServerAliveInterval / time.Second)
			entry.ServerAliveInterval = &sec
		}
		entries = append(entries, entry)
	}
	return entries
}

// ---------- POSIX-Safe Remote Daemon Probe ----------

// PosixSingleQuote quotes an arbitrary string safely for POSIX sh using single quotes.
func PosixSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// BuildRemoteHomeShellExpr safely quotes a remote CURIA_HOME path expression for POSIX sh.
func BuildRemoteHomeShellExpr(remoteHome string) (string, error) {
	if strings.ContainsAny(remoteHome, "\x00\r\n") {
		return "", errors.New("invalid remoteCuriaHome: control characters (\\0, \\r, \\n) are not allowed")
	}
	trimmed := strings.TrimSpace(remoteHome)
	if trimmed == "" {
		return `"$HOME"/` + PosixSingleQuote(".curia"), nil
	}
	if trimmed == "$HOME" || trimmed == "${HOME}" || trimmed == "~" {
		return `"$HOME"`, nil
	}
	for _, prefix := range []string{"$HOME/", "${HOME}/", "~/"} {
		if strings.HasPrefix(trimmed, prefix) {
			rest := trimmed[len(prefix):]
			if rest == "" {
				return `"$HOME"`, nil
			}
			return `"$HOME"/` + PosixSingleQuote(rest), nil
		}
	}
	return PosixSingleQuote(trimmed), nil
}

// BuildRemoteDaemonProbeCommand builds a shell-injection-safe probe script that works
// both with and without Python3 on the remote host.
func BuildRemoteDaemonProbeCommand(remoteHome string, autoStartDaemon bool) (string, error) {
	if remoteHome == "" {
		remoteHome = "$HOME/.curia"
	}
	homeExpr, err := BuildRemoteHomeShellExpr(remoteHome)
	if err != nil {
		return "", err
	}
	autoFlag := "false"
	if autoStartDaemon {
		autoFlag = "true"
	}
	return strings.Join([]string{
		"H=" + homeExpr,
		fmt.Sprintf(`if [ ! -f "$H/daemon.json" ] && %s; then`, autoFlag),
		`  (command -v curia >/dev/null 2>&1 && curia daemon start >/dev/null 2>&1) || true`,
		`fi`,
		`PORT=""; TOKEN=""`,
		`if [ -f "$H/daemon.json" ]; then PORT=$(sed -n 's/.*"port"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p' "$H/daemon.json" | head -n 1); fi`,
		`if [ -f "$H/daemon.token" ]; then TOKEN=$(tr -d "\r\n" < "$H/daemon.token" 2>/dev/null || true); fi`,
		`printf "%s\n%s\n" "$PORT" "$TOKEN"`,
	}, "\n"), nil
}

// ---------- Native Go SSH Loopback Tunnel Manager ----------

// SSHTunnelManagerOptions configures SSHTunnelManager.
type SSHTunnelManagerOptions struct {
	SSHConfigPath     string
	HomeDir           string
	DialOptions       remote.DialOptions
	SingleActive      bool
	KeepaliveInterval time.Duration
	OnTunnelClosed    func(serverID string, localPort int)
}

type activeSSHTunnel struct {
	serverID   string
	gen        uint64
	remoteHost string
	remotePort int
	remoteUDS  string
	localPort  int
	token      string
	createdAt  time.Time

	sshClient *ssh.Client
	closeSSH  func() error
	listener  net.Listener

	mu        sync.Mutex
	conns     map[net.Conn]struct{}
	closed    bool
	closeOnce sync.Once
	done      chan struct{}
}

func (t *activeSSHTunnel) trackConn(c net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.conns[c] = struct{}{}
	return true
}

func (t *activeSSHTunnel) untrackConn(c net.Conn) {
	t.mu.Lock()
	delete(t.conns, c)
	t.mu.Unlock()
}

// close tears down the tunnel at most once and reports whether this call performed the close.
func (t *activeSSHTunnel) close() bool {
	first := false
	t.closeOnce.Do(func() {
		first = true
		t.mu.Lock()
		t.closed = true
		conns := make([]net.Conn, 0, len(t.conns))
		for c := range t.conns {
			conns = append(conns, c)
		}
		t.conns = map[net.Conn]struct{}{}
		t.mu.Unlock()

		close(t.done)
		if t.listener != nil {
			_ = t.listener.Close()
		}
		for _, c := range conns {
			_ = c.Close()
		}
		if t.closeSSH != nil {
			_ = t.closeSSH()
		} else if t.sshClient != nil {
			_ = t.sshClient.Close()
		}
	})
	return first
}

func (t *activeSSHTunnel) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// SSHTunnelManager manages native Go x/crypto/ssh local loopback port-forwarding tunnels.
type SSHTunnelManager struct {
	opts SSHTunnelManagerOptions

	mu           sync.Mutex
	nextGen      uint64
	tunnels      map[string]*activeSSHTunnel
	profileLocks map[string]chan struct{}
}

// NewSSHTunnelManager creates a new SSHTunnelManager.
func NewSSHTunnelManager(opts SSHTunnelManagerOptions) *SSHTunnelManager {
	if opts.KeepaliveInterval <= 0 {
		opts.KeepaliveInterval = defaultTunnelKeepaliveInterval
	}
	return &SSHTunnelManager{
		opts:         opts,
		tunnels:      map[string]*activeSSHTunnel{},
		profileLocks: map[string]chan struct{}{},
	}
}

func (m *SSHTunnelManager) acquireProfileLock(ctx context.Context, serverID string) (func(), error) {
	m.mu.Lock()
	sem, ok := m.profileLocks[serverID]
	if !ok {
		sem = make(chan struct{}, 1)
		m.profileLocks[serverID] = sem
	}
	m.mu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *SSHTunnelManager) closeTunnel(t *activeSSHTunnel) bool {
	if t == nil {
		return false
	}
	closedNow := t.close()
	if closedNow && m.opts.OnTunnelClosed != nil {
		m.opts.OnTunnelClosed(t.serverID, t.localPort)
	}
	return closedNow
}

func (m *SSHTunnelManager) disconnectIfCurrent(t *activeSSHTunnel) bool {
	if t == nil {
		return false
	}
	m.mu.Lock()
	if cur, ok := m.tunnels[t.serverID]; ok && cur == t && cur.gen == t.gen {
		delete(m.tunnels, t.serverID)
	}
	m.mu.Unlock()
	return m.closeTunnel(t)
}

// ListImportedSSHHosts returns concrete host entries parsed from the configured OpenSSH config.
func (m *SSHTunnelManager) ListImportedSSHHosts() []SSHHostEntry {
	return ListSSHHosts(m.opts.SSHConfigPath, m.opts.HomeDir)
}

// Connect establishes (or reuses an existing live) SSH loopback tunnel for profile.
func (m *SSHTunnelManager) Connect(ctx context.Context, profile ServerProfile) (ServerConnectionResult, error) {
	if profile.Kind != "ssh" || profile.SSH == nil {
		return ServerConnectionResult{}, fmt.Errorf("profile %q is not an SSH server profile", profile.ID)
	}
	if strings.TrimSpace(profile.ID) == "" {
		return ServerConnectionResult{}, errors.New("server profile id is required")
	}
	if err := ctx.Err(); err != nil {
		return ServerConnectionResult{}, err
	}

	// Serialize concurrent Connect attempts for the same profile ID to prevent
	// duplicate dials and stale-probe mis-kills.
	unlockProfile, err := m.acquireProfileLock(ctx, profile.ID)
	if err != nil {
		return ServerConnectionResult{}, err
	}
	defer unlockProfile()

	// Reuse existing tunnel if still alive.
	m.mu.Lock()
	existing := m.tunnels[profile.ID]
	m.mu.Unlock()
	if existing != nil && !existing.isClosed() {
		if m.probeTunnel(ctx, existing) == nil {
			return ServerConnectionResult{
				ServerID:   profile.ID,
				Connected:  true,
				LocalURL:   fmt.Sprintf("http://127.0.0.1:%d", existing.localPort),
				WSBaseURL:  fmt.Sprintf("ws://127.0.0.1:%d", existing.localPort),
				Token:      existing.token,
				RemotePort: existing.remotePort,
			}, nil
		}
		if err := ctx.Err(); err != nil {
			return ServerConnectionResult{}, err
		}
		m.disconnectIfCurrent(existing)
	}

	// Build effective SSHConfig by layering profile.SSH overrides over user ~/.ssh/config.
	effCfg, targetAlias, err := m.buildEffectiveSSHConfig(profile)
	if err != nil {
		return ServerConnectionResult{}, err
	}

	// Validate remoteHome strictly before dialing.
	fallbackPort := profile.SSH.RemoteDaemonPort
	if fallbackPort <= 0 || fallbackPort > 65535 {
		fallbackPort = DefaultLocalPort
	}
	autoStart := true
	if profile.SSH.AutoStartDaemon != nil {
		autoStart = *profile.SSH.AutoStartDaemon
	}
	remoteHome := profile.SSH.RemoteCuriaHome
	if strings.TrimSpace(remoteHome) == "" {
		remoteHome = "$HOME/.curia"
	}
	probeCmd, err := BuildRemoteDaemonProbeCommand(remoteHome, autoStart)
	if err != nil {
		return ServerConnectionResult{}, err
	}

	dialOpts := m.opts.DialOptions
	dialOpts.SSHConfig = effCfg

	bundle, resolved, err := remote.DialSSH(ctx, targetAlias, dialOpts)
	if err != nil {
		return ServerConnectionResult{}, fmt.Errorf("ssh connect %s: %w", targetAlias, err)
	}
	if err := ctx.Err(); err != nil {
		_ = bundle.Close()
		return ServerConnectionResult{}, err
	}

	// Discover remote daemon port & token (non-fatal fallback to profile settings).
	remotePort, token := discoverRemoteDaemon(ctx, bundle.Client, probeCmd, fallbackPort, profile.Token)
	if err := ctx.Err(); err != nil {
		_ = bundle.Close()
		return ServerConnectionResult{}, err
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = bundle.Close()
		return ServerConnectionResult{}, fmt.Errorf("listen loopback tunnel: %w", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		_ = ln.Close()
		_ = bundle.Close()
		return ServerConnectionResult{}, errors.New("failed to determine local loopback port")
	}

	if err := ctx.Err(); err != nil {
		_ = ln.Close()
		_ = bundle.Close()
		return ServerConnectionResult{}, err
	}

	tunnel := &activeSSHTunnel{
		serverID:   profile.ID,
		remoteHost: resolved.HostName,
		remotePort: remotePort,
		remoteUDS:  strings.TrimSpace(profile.SSH.RemoteUDSPath),
		localPort:  tcpAddr.Port,
		token:      token,
		createdAt:  time.Now(),
		sshClient:  bundle.Client,
		closeSSH:   bundle.Close,
		listener:   ln,
		conns:      map[net.Conn]struct{}{},
		done:       make(chan struct{}),
	}

	// Install tunnel into map (tearing down previous tunnel for same ID or all if SingleActive).
	var toClose []*activeSSHTunnel
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		_ = ln.Close()
		_ = bundle.Close()
		return ServerConnectionResult{}, err
	}
	m.nextGen++
	tunnel.gen = m.nextGen
	if m.opts.SingleActive {
		for id, prev := range m.tunnels {
			delete(m.tunnels, id)
			toClose = append(toClose, prev)
		}
	} else if prev, exists := m.tunnels[profile.ID]; exists {
		delete(m.tunnels, profile.ID)
		toClose = append(toClose, prev)
	}
	m.tunnels[profile.ID] = tunnel
	m.mu.Unlock()

	for _, prev := range toClose {
		m.closeTunnel(prev)
	}

	go m.serveForwarder(tunnel)
	go m.watchSSHClient(tunnel)

	return ServerConnectionResult{
		ServerID:   profile.ID,
		Connected:  true,
		LocalURL:   fmt.Sprintf("http://127.0.0.1:%d", tunnel.localPort),
		WSBaseURL:  fmt.Sprintf("ws://127.0.0.1:%d", tunnel.localPort),
		Token:      tunnel.token,
		RemotePort: tunnel.remotePort,
	}, nil
}

// validateSSHConfigToken strictly rejects control characters (\0, \r, \n, tabs, etc.),
// whitespace, comments, and quotes to prevent OpenSSH config directive injection.
func validateSSHConfigToken(field, val string, disallowLeadingDash bool) error {
	if val == "" {
		return nil
	}
	if disallowLeadingDash && strings.HasPrefix(val, "-") {
		return fmt.Errorf("invalid ssh %s: must not start with '-'", field)
	}
	for _, r := range val {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("invalid ssh %s: whitespace and control characters are not allowed", field)
		}
		if r == '#' || r == '"' || r == '\'' {
			return fmt.Errorf("invalid ssh %s: quotes and '#' are not allowed", field)
		}
	}
	return nil
}

func (m *SSHTunnelManager) buildEffectiveSSHConfig(profile ServerProfile) (*remote.SSHConfig, string, error) {
	sshSpec := profile.SSH
	if sshSpec == nil {
		return nil, "", fmt.Errorf("ssh config is required for server %q", profile.Name)
	}

	if err := validateSSHConfigToken("alias", sshSpec.Alias, true); err != nil {
		return nil, "", err
	}
	if strings.ContainsAny(sshSpec.Alias, "*?!") {
		return nil, "", fmt.Errorf("invalid ssh alias %q: wildcards/negation are not allowed", sshSpec.Alias)
	}
	if err := validateSSHConfigToken("hostName", sshSpec.HostName, true); err != nil {
		return nil, "", err
	}
	if sshSpec.Port < 0 || sshSpec.Port > 65535 {
		return nil, "", fmt.Errorf("invalid ssh port %d: expected 0..65535", sshSpec.Port)
	}
	if err := validateSSHConfigToken("user", sshSpec.User, true); err != nil {
		return nil, "", err
	}
	if sshSpec.ProxyJump != "" {
		if err := validateSSHConfigToken("proxyJump", sshSpec.ProxyJump, true); err != nil {
			return nil, "", err
		}
		if !strings.EqualFold(sshSpec.ProxyJump, "none") {
			for _, hop := range strings.Split(sshSpec.ProxyJump, ",") {
				if hop == "" {
					return nil, "", fmt.Errorf("invalid ssh proxyJump %q: empty hop", sshSpec.ProxyJump)
				}
				if _, _, _, err := remote.ParseTargetSpec(hop); err != nil {
					return nil, "", fmt.Errorf("invalid ssh proxyJump hop %q: %w", hop, err)
				}
			}
		}
	}
	for _, idf := range sshSpec.IdentityFiles {
		if idf == "" {
			continue
		}
		if err := validateSSHConfigToken("identityFiles", idf, true); err != nil {
			return nil, "", err
		}
	}

	alias := sshSpec.Alias
	hostName := sshSpec.HostName
	if alias == "" && hostName == "" {
		return nil, "", fmt.Errorf("ssh hostName or alias is required for server %q", profile.Name)
	}
	targetAlias := alias
	if targetAlias == "" {
		targetAlias = hostName
	}
	if err := remote.ValidateSSHTarget(targetAlias); err != nil {
		return nil, "", err
	}

	homeDir := m.opts.HomeDir
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	cfgPath := m.opts.SSHConfigPath
	if cfgPath == "" {
		cfgPath = filepath.Join(homeDir, ".ssh", "config")
	}

	var baseContent string
	baseDir := filepath.Dir(cfgPath)
	if raw, err := os.ReadFile(cfgPath); err == nil {
		baseContent = string(raw)
	}

	// Prepend explicit overrides from ServerProfile.SSH so OpenSSH first-match-wins applies them
	// while still inheriting defaults & ProxyJump host definitions from user ~/.ssh/config.
	var override strings.Builder
	override.WriteString("Host ")
	override.WriteString(targetAlias)
	override.WriteByte('\n')
	if hostName != "" {
		override.WriteString("  HostName ")
		override.WriteString(hostName)
		override.WriteByte('\n')
	}
	if sshSpec.Port > 0 && sshSpec.Port <= 65535 {
		override.WriteString("  Port ")
		override.WriteString(strconv.Itoa(sshSpec.Port))
		override.WriteByte('\n')
	}
	if sshSpec.User != "" {
		override.WriteString("  User ")
		override.WriteString(sshSpec.User)
		override.WriteByte('\n')
	}
	if sshSpec.ProxyJump != "" {
		override.WriteString("  ProxyJump ")
		override.WriteString(sshSpec.ProxyJump)
		override.WriteByte('\n')
	}
	for _, idf := range sshSpec.IdentityFiles {
		if idf != "" {
			override.WriteString("  IdentityFile ")
			override.WriteString(idf)
			override.WriteByte('\n')
		}
	}
	override.WriteByte('\n')
	override.WriteString(baseContent)

	return remote.ParseSSHConfig(override.String(), baseDir, homeDir), targetAlias, nil
}

func discoverRemoteDaemon(ctx context.Context, client *ssh.Client, probeCmd string, fallbackPort int, fallbackToken string) (int, string) {
	if ctx.Err() != nil {
		return fallbackPort, fallbackToken
	}
	probeCtx, cancel := context.WithTimeout(ctx, defaultRemoteProbeTimeout)
	defer cancel()

	type sessRes struct {
		sess *ssh.Session
		err  error
	}
	sessCh := make(chan sessRes, 1)
	go func() {
		s, err := client.NewSession()
		sessCh <- sessRes{sess: s, err: err}
	}()

	var sess *ssh.Session
	select {
	case <-probeCtx.Done():
		go func() {
			res := <-sessCh
			if res.sess != nil {
				_ = res.sess.Close()
			}
		}()
		return fallbackPort, fallbackToken
	case res := <-sessCh:
		if res.err != nil {
			return fallbackPort, fallbackToken
		}
		sess = res.sess
	}

	var closeOnce sync.Once
	closeSess := func() {
		closeOnce.Do(func() {
			_ = sess.Close()
		})
	}
	defer closeSess()

	// Immediately close the SSH session if probeCtx is cancelled so sess.Run never hangs/leaks.
	runDone := make(chan struct{})
	go func() {
		select {
		case <-probeCtx.Done():
			closeSess()
		case <-runDone:
		}
	}()

	var stdout bytes.Buffer
	sess.Stdout = &stdout
	err := sess.Run(probeCmd)
	close(runDone)

	if probeCtx.Err() != nil {
		return fallbackPort, fallbackToken
	}
	output := stdout.String()
	if err != nil && strings.TrimSpace(output) == "" {
		return fallbackPort, fallbackToken
	}

	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")
	port := fallbackPort
	token := fallbackToken
	if len(lines) > 0 {
		if p, err := strconv.Atoi(strings.TrimSpace(lines[0])); err == nil && p > 0 && p <= 65535 {
			port = p
		}
	}
	if len(lines) > 1 {
		if tok := strings.TrimSpace(lines[1]); tok != "" {
			token = tok
		}
	}
	return port, token
}

func (m *SSHTunnelManager) serveForwarder(t *activeSSHTunnel) {
	for {
		localConn, err := t.listener.Accept()
		if err != nil {
			return
		}
		if !t.trackConn(localConn) {
			_ = localConn.Close()
			return
		}
		go m.forwardConn(t, localConn)
	}
}

func (m *SSHTunnelManager) forwardConn(t *activeSSHTunnel, localConn net.Conn) {
	defer func() {
		t.untrackConn(localConn)
		_ = localConn.Close()
	}()

	var remoteRW io.ReadWriteCloser
	var err error
	if t.remoteUDS != "" {
		remoteRW, err = dialSSHStreamLocal(t.sshClient, t.remoteUDS)
	} else {
		remoteRW, err = t.sshClient.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", t.remotePort))
	}
	if err != nil {
		return
	}
	defer remoteRW.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(remoteRW, localConn)
		if cw, ok := remoteRW.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(localConn, remoteRW)
		if cw, ok := localConn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	wg.Wait()
}

// dialSSHStreamLocal opens an OpenSSH direct-streamlocal@openssh.com channel to a remote UDS.
func dialSSHStreamLocal(client *ssh.Client, socketPath string) (ssh.Channel, error) {
	payload := ssh.Marshal(struct {
		SocketPath string
		Reserved0  string
		Reserved1  uint32
	}{
		SocketPath: socketPath,
	})
	ch, reqs, err := client.OpenChannel("direct-streamlocal@openssh.com", payload)
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(reqs)
	return ch, nil
}

func (m *SSHTunnelManager) watchSSHClient(t *activeSSHTunnel) {
	waitDone := make(chan struct{})
	go func() {
		_ = t.sshClient.Wait()
		close(waitDone)
	}()

	ticker := time.NewTicker(m.opts.KeepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-t.done:
			return
		case <-waitDone:
			m.cleanupClosedTunnel(t)
			return
		case <-ticker.C:
			probeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := m.probeTunnel(probeCtx, t)
			cancel()
			if err != nil {
				m.cleanupClosedTunnel(t)
				return
			}
		}
	}
}

func (m *SSHTunnelManager) cleanupClosedTunnel(t *activeSSHTunnel) {
	m.disconnectIfCurrent(t)
}

func (m *SSHTunnelManager) probeTunnel(ctx context.Context, t *activeSSHTunnel) error {
	if t == nil || t.isClosed() || t.sshClient == nil {
		return errors.New("tunnel closed")
	}
	errCh := make(chan error, 1)
	go func() {
		_, _, err := t.sshClient.SendRequest("keepalive@openssh.com", true, nil)
		errCh <- err
	}()
	select {
	case err := <-errCh:
		return err
	case <-t.done:
		return errors.New("tunnel closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Probe verifies that the SSH tunnel for serverID is alive and responsive.
func (m *SSHTunnelManager) Probe(ctx context.Context, serverID string) TunnelStatus {
	m.mu.Lock()
	t := m.tunnels[serverID]
	m.mu.Unlock()
	if t == nil || t.isClosed() {
		return TunnelStatus{
			ServerID: serverID,
			Alive:    false,
			Error:    "tunnel not active",
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := m.probeTunnel(probeCtx, t); err != nil {
		// Only tear down if pool still holds this exact tunnel generation;
		// never kill a concurrently established healthy tunnel.
		m.disconnectIfCurrent(t)
		return TunnelStatus{
			ServerID: serverID,
			Alive:    false,
			Error:    err.Error(),
		}
	}
	return TunnelStatus{
		ServerID:   t.serverID,
		Alive:      true,
		LocalPort:  t.localPort,
		LocalURL:   fmt.Sprintf("http://127.0.0.1:%d", t.localPort),
		WSBaseURL:  fmt.Sprintf("ws://127.0.0.1:%d", t.localPort),
		RemotePort: t.remotePort,
		RemoteHost: t.remoteHost,
		RemoteUDS:  t.remoteUDS,
		CreatedAt:  t.createdAt,
	}
}

// ListTunnels returns snapshots of all currently open tunnels.
func (m *SSHTunnelManager) ListTunnels() []TunnelStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]TunnelStatus, 0, len(m.tunnels))
	for _, t := range m.tunnels {
		if t.isClosed() {
			continue
		}
		out = append(out, TunnelStatus{
			ServerID:   t.serverID,
			Alive:      true,
			LocalPort:  t.localPort,
			LocalURL:   fmt.Sprintf("http://127.0.0.1:%d", t.localPort),
			WSBaseURL:  fmt.Sprintf("ws://127.0.0.1:%d", t.localPort),
			RemotePort: t.remotePort,
			RemoteHost: t.remoteHost,
			RemoteUDS:  t.remoteUDS,
			CreatedAt:  t.createdAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ServerID < out[j].ServerID })
	return out
}

// Disconnect closes the active tunnel for serverID (or all tunnels if serverID is empty).
func (m *SSHTunnelManager) Disconnect(serverID string) bool {
	if strings.TrimSpace(serverID) == "" {
		m.DisconnectAll()
		return true
	}
	m.mu.Lock()
	t, ok := m.tunnels[serverID]
	if ok {
		delete(m.tunnels, serverID)
	}
	m.mu.Unlock()
	if !ok {
		return false
	}
	m.closeTunnel(t)
	return true
}

// DisconnectAll tears down all active SSH tunnels.
func (m *SSHTunnelManager) DisconnectAll() {
	m.mu.Lock()
	all := make([]*activeSSHTunnel, 0, len(m.tunnels))
	for id, t := range m.tunnels {
		delete(m.tunnels, id)
		all = append(all, t)
	}
	m.mu.Unlock()
	for _, t := range all {
		m.closeTunnel(t)
	}
}
