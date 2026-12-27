package e2e

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/tmuxcc"
	"golang.org/x/crypto/ssh"
)

// e2eRemoteSSHServer is an in-process Go SSH+SFTP server whose `exec` subsystem
// runs POSIX `sh -c` strictly inside an isolated remote $HOME, isolated short-path
// remote TMUX_TMPDIR + unique `-L <socket>` tmux wrapper, and zero-Python PATH
// (`python`/`python3 -> exit 127`).
type e2eRemoteSSHServer struct {
	Host          string
	Port          int
	User          string
	HostKey       ssh.PublicKey
	ClientKeyPath string
	KnownHosts    string
	RemoteHome    string
	RemoteWorkDir string
	RemoteBinDir  string
	TmuxTmpDir    string
	TmuxSocket    string

	ln        net.Listener
	serverCfg *ssh.ServerConfig
	mu        sync.Mutex
	active    map[net.Conn]struct{}
	closed    bool
	wg        sync.WaitGroup
}

func startE2ERemoteSSHServer(t *testing.T, curiaBin, simBin string) *e2eRemoteSSHServer {
	t.Helper()
	requireTmux(t)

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
	sshClientPub, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatalf("ssh client pub: %v", err)
	}

	keyBlock, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	keyDir := t.TempDir()
	keyPath := filepath.Join(keyDir, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(keyBlock), 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}

	remoteRoot := t.TempDir()
	remoteHome := filepath.Join(remoteRoot, "rhome")
	remoteWorkDir := filepath.Join(remoteRoot, "rwork")
	remoteBinDir := filepath.Join(remoteRoot, "rbin")
	remoteAgyDir := filepath.Join(remoteRoot, "ragy")
	for _, d := range []string{remoteHome, remoteWorkDir, remoteBinDir, remoteAgyDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Short isolated remote TMUX_TMPDIR + unique -L socket so remote tmux NEVER touches host default socket!
	remoteTmuxTmp, err := os.MkdirTemp("/tmp", "c-r-*")
	if err != nil {
		t.Fatalf("mktemp remote TMUX_TMPDIR: %v", err)
	}
	remoteTmuxSock := fmt.Sprintf("cr-%d-%s", os.Getpid(), e2eRandHex(3))

	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("lookpath tmux: %v", err)
	}

	// Install isolated tmux wrapper, zero-Python blockers, and `agy` sim shim into remoteBinDir!
	tmuxWrapper := fmt.Sprintf("#!/bin/sh\nunset TMUX TMUX_PANE\nexport TMUX_TMPDIR=%s\nexec %s -L %s \"$@\"\n",
		shellQuoteArg(remoteTmuxTmp), shellQuoteArg(realTmux), shellQuoteArg(remoteTmuxSock))
	if err := os.WriteFile(filepath.Join(remoteBinDir, "tmux"), []byte(tmuxWrapper), 0o755); err != nil {
		t.Fatalf("write remote tmux wrapper: %v", err)
	}
	pyBlocker := "#!/bin/sh\necho \"ERROR: remote python is forbidden in zero-Python E2E\" >&2\nexit 127\n"
	for _, py := range []string{"python", "python3"} {
		if err := os.WriteFile(filepath.Join(remoteBinDir, py), []byte(pyBlocker), 0o755); err != nil {
			t.Fatalf("write remote %s blocker: %v", py, err)
		}
	}
	if err := os.Symlink(simBin, filepath.Join(remoteBinDir, "agy")); err != nil {
		t.Fatalf("symlink remote agy: %v", err)
	}
	// Provide a curia-sim copy for remote symlinks if needed, plus stub agy auth.
	_ = os.WriteFile(filepath.Join(remoteAgyDir, "antigravity-oauth-token"), []byte("rem-tok\n"), 0o600)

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
		t.Fatalf("listen ssh: %v", err)
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)

	// Write known_hosts entry for [127.0.0.1]:<port>
	knownHostsPath := filepath.Join(keyDir, "known_hosts")
	khLine := fmt.Sprintf("[127.0.0.1]:%d %s", tcpAddr.Port, string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey())))
	if err := os.WriteFile(knownHostsPath, []byte(khLine), 0o600); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}

	srv := &e2eRemoteSSHServer{
		Host:          "127.0.0.1",
		Port:          tcpAddr.Port,
		User:          "curiatest",
		HostKey:       hostSigner.PublicKey(),
		ClientKeyPath: keyPath,
		KnownHosts:    knownHostsPath,
		RemoteHome:    remoteHome,
		RemoteWorkDir: remoteWorkDir,
		RemoteBinDir:  remoteBinDir,
		TmuxTmpDir:    remoteTmuxTmp,
		TmuxSocket:    remoteTmuxSock,
		ln:            ln,
		serverCfg:     cfg,
		active:        map[net.Conn]struct{}{},
	}

	srv.wg.Add(1)
	go srv.acceptLoop()

	t.Cleanup(func() {
		srv.Close()
		_ = tmuxcc.KillIsolatedServer(srv.TmuxTmpDir, srv.TmuxSocket, "")
		_ = os.RemoveAll(srv.TmuxTmpDir)
	})
	_ = curiaBin
	return srv
}

func (s *e2eRemoteSSHServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	conns := make([]net.Conn, 0, len(s.active))
	for c := range s.active {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	_ = s.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
}

func (s *e2eRemoteSSHServer) acceptLoop() {
	defer s.wg.Done()
	for {
		rawConn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = rawConn.Close()
			return
		}
		s.active[rawConn] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.active, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.handleConn(c)
		}(rawConn)
	}
}

func (s *e2eRemoteSSHServer) handleConn(rawConn net.Conn) {
	sshConn, chans, reqs, err := ssh.NewServerConn(rawConn, s.serverCfg)
	if err != nil {
		return
	}
	defer sshConn.Close()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for req := range reqs {
			if strings.HasPrefix(req.Type, "keepalive@") {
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
		wg.Add(1)
		go func(c ssh.Channel, rq <-chan *ssh.Request) {
			defer wg.Done()
			defer c.Close()
			s.handleSession(c, rq)
		}(ch, chReqs)
	}
	wg.Wait()
}

func (s *e2eRemoteSSHServer) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	for req := range reqs {
		switch req.Type {
		case "subsystem":
			if len(req.Payload) >= 4 {
				n := binary.BigEndian.Uint32(req.Payload[:4])
				if int(4+n) <= len(req.Payload) && string(req.Payload[4:4+n]) == "sftp" {
					_ = req.Reply(true, nil)
					sftpSrv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(s.RemoteHome))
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

			// Execute POSIX sh strictly inside isolated remote sandbox (zero Python + isolated tmux)!
			cmd := exec.Command("sh", "-c", cmdStr)
			cmd.Dir = s.RemoteHome
			cmd.Env = simagent.SanitizeEnv(os.Environ(), map[string]string{
				"HOME":                  s.RemoteHome,
				"USER":                  s.User,
				"PATH":                  s.RemoteBinDir + ":" + os.Getenv("PATH"),
				"TMUX_TMPDIR":           s.TmuxTmpDir,
				"AGY_DATA_DIR":          filepath.Join(filepath.Dir(s.RemoteHome), "ragy"),
				"CURIA_SIM_SCENARIO":    "normal_lifecycle",
				"CURIA_SIM_STEP_DELAY":  "0.02",
				"TERM":                  "xterm-256color",
				"NO_COLOR":              "1",
			})
			cmd.Stdin = ch
			cmd.Stdout = ch
			cmd.Stderr = ch.Stderr()
			rc := uint32(0)
			if err := cmd.Run(); err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					rc = uint32(ee.ExitCode())
				} else {
					rc = 1
				}
			}
			var payload [4]byte
			binary.BigEndian.PutUint32(payload[:], rc)
			_, _ = ch.SendRequest("exit-status", false, payload[:])
			return

		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

// TestSuite7RemoteHostZeroPythonE2E verifies zero-Python remote SSH+SFTP operations
// against a real in-process Go SSH+SFTP server:
// - `curia host add / list / show / check / sync` (with static Go `curia` SFTP deployment)
// - Full remote worker lifecycle: `spawn --host`, `peek`, `send --force`, `shelve`, `wake`, `close`
func TestSuite7RemoteHostZeroPythonE2E(t *testing.T) {
	t.Parallel()
	requireTmux(t)
	env := NewTestEnv(t)

	srv := startE2ERemoteSSHServer(t, env.CuriaBin, env.SimBin)

	// Write isolated ~/.ssh/config pointing at embedded SSH server with strict host key verification.
	sshDir := filepath.Join(env.HomeDir, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sshConfigContent := fmt.Sprintf(
		"Host remotebox\n  HostName %s\n  Port %d\n  User %s\n  IdentityFile %s\n  UserKnownHostsFile %s\n  StrictHostKeyChecking yes\n",
		srv.Host, srv.Port, srv.User, srv.ClientKeyPath, srv.KnownHosts,
	)
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(sshConfigContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "known_hosts"), mustReadFile(t, srv.KnownHosts), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Register host alias via real `curia host add`.
	t.Cleanup(func() {
		_, _, _ = env.RunCuria("", nil, "daemon", "stop")
	})
	env.RunCuriaExpectOK("", nil,
		"host", "add", "remotebox", srv.User+"@"+srv.Host,
		"--port", strconv.Itoa(srv.Port),
		"--identity", srv.ClientKeyPath,
		"--tmux-session", "curia-rem-e2e",
	)
	listOut := env.RunCuriaExpectOK("", nil, "host", "list", "--json")
	if !strings.Contains(listOut, "remotebox") {
		t.Fatalf("host list --json missing remotebox:\n%s", listOut)
	}

	// 2. `curia host check remotebox --dir <remoteWorkDir> --json` (zero Python on BOTH sides!).
	checkOut := env.RunCuriaExpectOK("", nil, "host", "check", "remotebox", "--dir", srv.RemoteWorkDir, "--json")
	var checkRes struct {
		OK           bool `json:"ok"`
		HomeWritable bool `json:"home_writable"`
		Tools map[string]struct {
			Found bool `json:"found"`
		} `json:"tools"`
		BridgeSock *struct {
			Path   string `json:"path"`
			Exists bool   `json:"exists"`
			Live   bool   `json:"live"`
			Ready  bool   `json:"ready"`
		} `json:"bridge_sock"`
		Dir struct {
			Exists   bool `json:"exists"`
			Writable bool `json:"writable"`
		} `json:"dir"`
	}
	if err := json.Unmarshal([]byte(checkOut), &checkRes); err != nil {
		t.Fatalf("parse host check --json: %v\n%s", err, checkOut)
	}
	if !checkRes.OK || !checkRes.HomeWritable || !checkRes.Tools["tmux"].Found || !checkRes.Tools["git"].Found || !checkRes.Dir.Exists || !checkRes.Dir.Writable || checkRes.BridgeSock == nil {
		t.Fatalf("unexpected host check result: %+v\nraw:\n%s", checkRes, checkOut)
	}

	// 3. `curia host sync remotebox --json` deploys static Go `curia` binary over SFTP + verifies SHA-256!
	syncOut := env.RunCuriaExpectOK("", nil, "host", "sync", "remotebox", "--bin", env.CuriaBin, "--json")
	var syncRes map[string]any
	if err := json.Unmarshal([]byte(syncOut), &syncRes); err != nil ||
		syncRes["RemoteBinaryPath"] == "" || syncRes["SHA256"] == "" {
		t.Fatalf("host sync failed: err=%v out=%s", err, syncOut)
	}
	remoteCuriaBin := filepath.Join(srv.RemoteHome, ".curia-remote", "bin", "curia")
	if st, err := os.Stat(remoteCuriaBin); err != nil || st.Size() == 0 {
		t.Fatalf("expected deployed static Go curia binary at %s: err=%v", remoteCuriaBin, err)
	}

	// 4. Remote worker `spawn --host remotebox`!
	const workerName = "rem-w1"
	spawnOut := env.RunCuriaExpectOK("Audit remote service metrics", nil,
		"spawn", workerName, "--agent", "agy", "--host", "remotebox", "--dir", srv.RemoteWorkDir, "--no-wait",
	)
	if !strings.Contains(spawnOut, "spawned "+workerName) || !strings.Contains(spawnOut, srv.User+"@"+srv.Host) {
		t.Fatalf("unexpected remote spawn output: %q", spawnOut)
	}

	wSpawned := env.ReadRegistry().Workers[workerName]
	if wSpawned == nil || wSpawned.String("host") == "" || wSpawned.String("window") == "" {
		t.Fatalf("unexpected remote worker registry entry: %+v", wSpawned)
	}
	// Verify initial.md was uploaded over SFTP into remote ~/.curia-remote/workers/rem-w1/initial.md!
	remoteInitial := filepath.Join(srv.RemoteHome, ".curia-remote", "workers", workerName, "initial.md")
	if b, err := os.ReadFile(remoteInitial); err != nil || !strings.Contains(string(b), "Audit remote service metrics") {
		t.Fatalf("expected uploaded remote initial.md at %s: err=%v body=%q", remoteInitial, err, string(b))
	}

	// 5. Remote `peek` captures real remote tmux pane output over SSH!
	env.WaitUntil(6*time.Second, "remote agy sim renders pane content", func() bool {
		out, _, code := env.RunCuria("", nil, "peek", workerName, "-n", "30")
		return code == 0 && (strings.Contains(out, "Audit remote") || strings.Contains(out, "Completed simulated") || strings.Contains(out, "gemini"))
	})

	// 6. Remote `send --force` delivers via pure-Go SSH tmux bracketed paste!
	sendOut := env.RunCuriaExpectOK("Run remote follow-up check", nil, "send", workerName, "--force")
	if !strings.Contains(sendOut, "sent to "+workerName) {
		t.Fatalf("unexpected remote send output: %q", sendOut)
	}
	env.WaitUntil(6*time.Second, "remote agy sim processes follow-up pasted over SSH", func() bool {
		out, _, code := env.RunCuria("", nil, "peek", workerName, "-n", "30")
		return code == 0 && strings.Contains(out, "Handled follow-up")
	})

	// 7. Remote `shelve` & `wake`!
	// Record remote conversation ID in registry (normally written by bridge hook) so shelve/wake preserve it.
	if err := registry.New(env.CuriaHome).Update(func(r *registry.Registry) error {
		if rw := r.Workers[workerName]; rw != nil {
			rw["session"] = "rem-agy-conv-001"
			rw["status"] = "DONE"
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	shelveOut := env.RunCuriaExpectOK("", nil, "shelve", workerName, "--force", "--note", "remote pause")
	if !strings.Contains(shelveOut, "shelved "+workerName) {
		t.Fatalf("unexpected remote shelve output: %q", shelveOut)
	}
	if w := env.ReadRegistry().Workers[workerName]; w.String("status") != "SHELVED" || w.String("window") != "" {
		t.Fatalf("expected SHELVED remote worker with cleared window, got %+v", w)
	}

	wakeOut := env.RunCuriaExpectOK("Resume remote audit", nil, "wake", workerName, "--no-wait")
	if !strings.Contains(wakeOut, "woke "+workerName) {
		t.Fatalf("unexpected remote wake output: %q", wakeOut)
	}
	wWoken := env.ReadRegistry().Workers[workerName]
	if wWoken.String("woken_at") == "" || wWoken.String("window") == "" {
		t.Fatalf("expected woken remote worker with new window and woken_at, got %+v", wWoken)
	}

	// 8. Remote `close` kills remote tmux window, cleans up remote worker dir, and removes registry entry!
	closeOut := env.RunCuriaExpectOK("", nil, "close", workerName, "--force")
	if !strings.Contains(closeOut, "closed "+workerName) {
		t.Fatalf("unexpected remote close output: %q", closeOut)
	}
	if _, exists := env.ReadRegistry().Workers[workerName]; exists {
		t.Fatalf("remote worker %s still in registry after close", workerName)
	}
	if _, err := os.Stat(filepath.Join(srv.RemoteHome, ".curia-remote", "workers", workerName)); !os.IsNotExist(err) {
		t.Fatalf("expected remote worker dir cleaned up after close, stat err=%v", err)
	}
}

func mustReadFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}
