package remote

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/curia-work/curia/internal/tmuxcc"
	"golang.org/x/crypto/ssh"
)

// embeddedSSHServer is a real in-process Go SSH server (`golang.org/x/crypto/ssh`)
// supporting public-key auth, keepalive@curia.work, real SFTP subsystem (`pkg/sftp`),
// in-process or real-binary `curia remote-agent --stdio`, and isolated `tmux -C -u`.
type embeddedSSHServer struct {
	Addr          string
	HostKey       ssh.PublicKey
	ClientSigner  ssh.Signer
	ClientKeyPath string
	RemoteHome    string
	TmuxTmpDir    string
	TmuxSockName  string

	// ExecRealBinary, when non-empty, spawns this binary for `remote-agent` / `--self-hash`
	// under RestrictedPATH (used by the zero-Python E2E test).
	ExecRealBinary string
	RestrictedPATH string

	// AllowGzipExec enables real `sh -c` execution for `gzip -dc` upload commands in tests.
	AllowGzipExec bool
	// StallGzipExec simulates a hung remote `gzip -dc` process until the SSH channel closes.
	StallGzipExec bool
	// StallSFTPAfterBytes, when > 0, blocks the SFTP server's reads after N bytes until the
	// SSH channel closes (used to verify context timeout aborts SFTP without deadlocking).
	StallSFTPAfterBytes int64

	ln         net.Listener
	serverCfg  *ssh.ServerConfig
	totalConns int64
	activeMu   sync.Mutex
	active     map[net.Conn]struct{}
	closed     bool
	wg         sync.WaitGroup
}

func startEmbeddedSSHServer(t *testing.T, remoteHome string) *embeddedSSHServer {
	t.Helper()

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen host key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}

	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen client key: %v", err)
	}
	clientSigner, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatalf("client signer: %v", err)
	}
	sshClientPub, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatalf("ssh client pub: %v", err)
	}

	keyBlock, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(keyBlock), 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, pub ssh.PublicKey) (*ssh.Permissions, error) {
			if string(pub.Marshal()) == string(sshClientPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unauthorized public key")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh server: %v", err)
	}

	if remoteHome == "" {
		remoteHome = t.TempDir()
	}

	srv := &embeddedSSHServer{
		Addr:          ln.Addr().String(),
		HostKey:       hostSigner.PublicKey(),
		ClientSigner:  clientSigner,
		ClientKeyPath: keyPath,
		RemoteHome:    remoteHome,
		ln:            ln,
		serverCfg:     cfg,
		active:        map[net.Conn]struct{}{},
	}

	srv.wg.Add(1)
	go srv.acceptLoop()

	t.Cleanup(func() {
		srv.Close()
		if srv.TmuxTmpDir != "" && srv.TmuxSockName != "" {
			_ = tmuxcc.KillIsolatedServer(srv.TmuxTmpDir, srv.TmuxSockName, "")
		}
	})

	return srv
}

func (s *embeddedSSHServer) TotalConnections() int64 {
	return atomic.LoadInt64(&s.totalConns)
}

func (s *embeddedSSHServer) ActiveConnections() int {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	return len(s.active)
}

// DropAllConnections forcibly closes all active TCP connections to simulate mid-session network loss.
func (s *embeddedSSHServer) DropAllConnections() {
	s.activeMu.Lock()
	conns := make([]net.Conn, 0, len(s.active))
	for c := range s.active {
		conns = append(conns, c)
	}
	s.activeMu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *embeddedSSHServer) Close() {
	s.activeMu.Lock()
	if s.closed {
		s.activeMu.Unlock()
		return
	}
	s.closed = true
	conns := make([]net.Conn, 0, len(s.active))
	for c := range s.active {
		conns = append(conns, c)
	}
	s.activeMu.Unlock()

	_ = s.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
}

func (s *embeddedSSHServer) acceptLoop() {
	defer s.wg.Done()
	for {
		rawConn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.activeMu.Lock()
		if s.closed {
			s.activeMu.Unlock()
			_ = rawConn.Close()
			return
		}
		s.active[rawConn] = struct{}{}
		s.activeMu.Unlock()

		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() {
				s.activeMu.Lock()
				delete(s.active, c)
				s.activeMu.Unlock()
				_ = c.Close()
			}()
			s.handleConn(c)
		}(rawConn)
	}
}

func (s *embeddedSSHServer) handleConn(rawConn net.Conn) {
	sshConn, chans, reqs, err := ssh.NewServerConn(rawConn, s.serverCfg)
	if err != nil {
		return
	}
	defer sshConn.Close()
	atomic.AddInt64(&s.totalConns, 1)

	var connWG sync.WaitGroup
	connWG.Add(1)
	go func() {
		defer connWG.Done()
		for req := range reqs {
			if req.Type == "keepalive@curia.work" || req.Type == "keepalive@openssh.com" {
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
				continue
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(ssh.UnknownChannelType, "unsupported channel type")
			continue
		}
		ch, chReqs, err := newChan.Accept()
		if err != nil {
			continue
		}
		connWG.Add(1)
		go func(c ssh.Channel, rq <-chan *ssh.Request) {
			defer connWG.Done()
			defer c.Close()
			s.handleSession(c, rq)
		}(ch, chReqs)
	}
	connWG.Wait()
}

func (s *embeddedSSHServer) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	for req := range reqs {
		switch req.Type {
		case "subsystem":
			if len(req.Payload) >= 4 {
				n := binary.BigEndian.Uint32(req.Payload[:4])
				if int(4+n) <= len(req.Payload) && string(req.Payload[4:4+n]) == "sftp" {
					_ = req.Reply(true, nil)
					var rw io.ReadWriteCloser = ch
					if s.StallSFTPAfterBytes > 0 {
						rw = &stallingRWC{ReadWriteCloser: ch, limit: s.StallSFTPAfterBytes}
					}
					sftpSrv, err := sftp.NewServer(rw, sftp.WithServerWorkingDirectory(s.RemoteHome))
					if err == nil {
						_ = sftpSrv.Serve()
						_ = sftpSrv.Close()
					}
					return
				}
			}
			_ = req.Reply(false, nil)

		case "exec":
			if len(req.Payload) < 4 {
				_ = req.Reply(false, nil)
				return
			}
			n := binary.BigEndian.Uint32(req.Payload[:4])
			if int(4+n) > len(req.Payload) {
				_ = req.Reply(false, nil)
				return
			}
			cmdStr := string(req.Payload[4 : 4+n])
			_ = req.Reply(true, nil)
			rc := s.execCommand(ch, cmdStr)
			sendExitStatus(ch, rc)
			return

		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func sendExitStatus(ch ssh.Channel, code uint32) {
	var payload [4]byte
	binary.BigEndian.PutUint32(payload[:], code)
	_, _ = ch.SendRequest("exit-status", false, payload[:])
}

func (s *embeddedSSHServer) execCommand(ch ssh.Channel, cmdStr string) uint32 {
	trimmed := strings.TrimSpace(cmdStr)

	if trimmed == "uname -s -m" {
		sysName := "Linux"
		if runtime.GOOS == "darwin" {
			sysName = "Darwin"
		}
		arch := "x86_64"
		if runtime.GOARCH == "arm64" {
			arch = "aarch64"
		}
		_, _ = fmt.Fprintf(ch, "%s %s\n", sysName, arch)
		return 0
	}

	if strings.Contains(trimmed, "remote-agent") {
		remoteDir := filepath.Join(s.RemoteHome, DefaultRemoteDirName)
		sockPath := filepath.Join(remoteDir, "agent.sock")
		if idx := strings.Index(trimmed, "--remote-dir "); idx >= 0 {
			rest := strings.TrimSpace(trimmed[idx+len("--remote-dir "):])
			remoteDir = extractShellArg(rest)
		}
		if idx := strings.Index(trimmed, "--sock "); idx >= 0 {
			rest := strings.TrimSpace(trimmed[idx+len("--sock "):])
			sockPath = extractShellArg(rest)
		}

		if s.ExecRealBinary != "" {
			args := []string{"remote-agent", "--stdio", "--remote-dir", remoteDir, "--sock", sockPath}
			cmd := exec.Command(s.ExecRealBinary, args...)
			env := []string{
				"HOME=" + s.RemoteHome,
				"CURIA_REMOTE_DIR=" + remoteDir,
			}
			if s.RestrictedPATH != "" {
				env = append(env, "PATH="+s.RestrictedPATH)
			}
			cmd.Env = env
			cmd.Stdin = ch
			cmd.Stdout = ch
			cmd.Stderr = ch.Stderr()
			if err := cmd.Run(); err != nil {
				return 1
			}
			return 0
		}

		ag := NewRemoteAgent(RemoteAgentOptions{
			RemoteDir:  remoteDir,
			SocketPath: sockPath,
			In:         ch,
			Out:        ch,
			Version:    "test-phase1b",
		})
		if err := ag.Start(); err != nil {
			_, _ = fmt.Fprintf(ch.Stderr(), "start remote-agent: %v\n", err)
			return 1
		}
		ag.Wait()
		_ = ag.Close()
		return 0
	}

	if strings.Contains(trimmed, "tmux") && strings.Contains(trimmed, "-C -u") && s.TmuxTmpDir != "" && s.TmuxSockName != "" {
		sessName := DefaultRemoteTmuxSession
		if idx := strings.Index(trimmed, "-s "); idx >= 0 {
			sessName = extractShellArg(strings.TrimSpace(trimmed[idx+3:]))
		}
		cmd := exec.Command("tmux", "-L", s.TmuxSockName, "-C", "-u", "new-session", "-A", "-s", sessName)
		cmd.Env = tmuxcc.IsolatedEnv(s.TmuxTmpDir)
		cmd.Stdin = ch
		cmd.Stdout = ch
		cmd.Stderr = ch.Stderr()
		if err := cmd.Run(); err != nil {
			return 1
		}
		return 0
	}

	if strings.Contains(trimmed, "gzip -dc") {
		if s.StallGzipExec {
			// Read a small prefix, then hold the session open without sending exit-status
			// so the client's upload/wait stalls until context cancellation closes the channel.
			buf := make([]byte, 1024)
			_, _ = ch.Read(buf)
			<-time.After(5 * time.Second)
			return 1
		}
		if s.AllowGzipExec {
			cmd := exec.Command("/bin/sh", "-c", trimmed)
			cmd.Dir = s.RemoteHome
			cmd.Stdin = ch
			cmd.Stdout = ch
			cmd.Stderr = ch.Stderr()
			if err := cmd.Run(); err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					return uint32(ee.ExitCode())
				}
				return 1
			}
			return 0
		}
	}

	if strings.HasPrefix(trimmed, "rm -f ") {
		firstQuote := strings.IndexByte(trimmed, '\'')
		if firstQuote >= 0 {
			rest := trimmed[firstQuote+1:]
			secondQuote := strings.IndexByte(rest, '\'')
			if secondQuote > 0 {
				_ = os.Remove(rest[:secondQuote])
				return 0
			}
		}
		return 0
	}

	if strings.Contains(trimmed, "--self-hash") || strings.Contains(trimmed, "sha256sum") {
		// Extract the single-quoted file path and compute SHA-256 directly in Go.
		firstQuote := strings.IndexByte(trimmed, '\'')
		if firstQuote >= 0 {
			rest := trimmed[firstQuote+1:]
			secondQuote := strings.IndexByte(rest, '\'')
			if secondQuote > 0 {
				p := rest[:secondQuote]
				if sum, _, err := FileSHA256(p); err == nil {
					_, _ = fmt.Fprintln(ch, sum)
					return 0
				}
			}
		}
		return 1
	}

	_, _ = io.WriteString(ch.Stderr(), "unsupported command: "+trimmed+"\n")
	return 127
}

func extractShellArg(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "'") {
		if end := strings.IndexByte(s[1:], '\''); end >= 0 {
			return s[1 : 1+end]
		}
	}
	fields := strings.Fields(s)
	if len(fields) > 0 {
		return fields[0]
	}
	return ""
}

type stallingRWC struct {
	io.ReadWriteCloser
	limit int64
	read  int64
}

func (s *stallingRWC) Read(p []byte) (int, error) {
	if s.read >= s.limit {
		// Wait until underlying channel is closed by client timeout; do not process SFTP packets.
		buf := make([]byte, 1)
		for {
			_, err := s.ReadWriteCloser.Read(buf)
			if err != nil {
				return 0, err
			}
		}
	}
	n, err := s.ReadWriteCloser.Read(p)
	s.read += int64(n)
	return n, err
}
