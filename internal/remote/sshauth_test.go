package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func TestSSHAuthSockAgentAuthentication(t *testing.T) {
	remoteHome := t.TempDir()
	srv := startEmbeddedSSHServer(t, remoteHome)

	// Load the server's authorized client key into an in-process ssh-agent keyring
	// (without passing any private key file or ExtraAuthMethods to DialSSH).
	pemBytes, err := os.ReadFile(srv.ClientKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	rawKey, err := ssh.ParseRawPrivateKey(pemBytes)
	if err != nil {
		t.Fatalf("parse raw private key: %v", err)
	}

	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: rawKey}); err != nil {
		t.Fatalf("add key to agent: %v", err)
	}
	agentSock := filepath.Join(t.TempDir(), "ssh-agent.sock")
	agentLn, err := net.Listen("unix", agentSock)
	if err != nil {
		t.Fatalf("listen agent sock: %v", err)
	}
	defer agentLn.Close()
	go func() {
		for {
			c, err := agentLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = agent.ServeAgent(kr, conn)
			}(c)
		}
	}()

	t.Setenv("SSH_AUTH_SOCK", agentSock)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bundle, _, err := DialSSH(ctx, "dev@"+srv.Addr, DialOptions{
		SSHConfig:       &SSHConfig{},
		HostKeyCallback: ssh.FixedHostKey(srv.HostKey),
		DisableSSHAgent: false,
	})
	if err != nil {
		t.Fatalf("DialSSH via SSH_AUTH_SOCK failed: %v", err)
	}
	defer bundle.Close()

	out, err := runSSHExec(ctx, bundle.Client, "uname -s -m")
	if err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("exec over ssh-agent authenticated conn failed: out=%q err=%v", out, err)
	}
}

func TestSSHProxyJumpEndToEnd(t *testing.T) {
	// Target SSH server
	targetSrv := startEmbeddedSSHServer(t, t.TempDir())

	// Bastion SSH server supporting `direct-tcpip` forwarding to targetSrv.
	_, bHostPriv, _ := ed25519.GenerateKey(rand.Reader)
	bHostSigner, _ := ssh.NewSignerFromKey(bHostPriv)

	bCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, pub ssh.PublicKey) (*ssh.Permissions, error) {
			if string(pub.Marshal()) == string(targetSrv.ClientSigner.PublicKey().Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unauthorized bastion key")
		},
	}
	bCfg.AddHostKey(bHostSigner)

	bLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var bWG sync.WaitGroup
	bWG.Add(1)
	go func() {
		defer bWG.Done()
		for {
			c, err := bLn.Accept()
			if err != nil {
				return
			}
			bWG.Add(1)
			go func(raw net.Conn) {
				defer bWG.Done()
				defer raw.Close()
				sc, chans, reqs, err := ssh.NewServerConn(raw, bCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "direct-tcpip" {
						_ = nc.Reject(ssh.UnknownChannelType, "only direct-tcpip")
						continue
					}
					host, port, ok := parseDirectTCPIP(nc.ExtraData())
					if !ok {
						_ = nc.Reject(ssh.ConnectionFailed, "bad direct-tcpip payload")
						continue
					}
					dst, derr := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), 5*time.Second)
					if derr != nil {
						_ = nc.Reject(ssh.ConnectionFailed, derr.Error())
						continue
					}
					ch, chReqs, aerr := nc.Accept()
					if aerr != nil {
						_ = dst.Close()
						continue
					}
					go ssh.DiscardRequests(chReqs)
					go func() {
						defer ch.Close()
						defer dst.Close()
						var cpWG sync.WaitGroup
						cpWG.Add(2)
						go func() { defer cpWG.Done(); _, _ = io.Copy(dst, ch) }()
						go func() { defer cpWG.Done(); _, _ = io.Copy(ch, dst) }()
						cpWG.Wait()
					}()
				}
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = bLn.Close()
		bWG.Wait()
	})

	_, bPort, _ := strings.Cut(bLn.Addr().String(), ":")
	_, tPort, _ := strings.Cut(targetSrv.Addr, ":")

	sshCfgText := fmt.Sprintf(`
Host bastion
  HostName 127.0.0.1
  Port %s
  User dev
  IdentityFile %s
  StrictHostKeyChecking no

Host target-behind-bastion
  HostName 127.0.0.1
  Port %s
  User dev
  IdentityFile %s
  ProxyJump bastion
  StrictHostKeyChecking no
`, bPort, targetSrv.ClientKeyPath, tPort, targetSrv.ClientKeyPath)

	cfg := ParseSSHConfig(sshCfgText, t.TempDir(), t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bundle, _, err := DialSSH(ctx, "target-behind-bastion", DialOptions{
		SSHConfig:       cfg,
		DisableSSHAgent: true,
	})
	if err != nil {
		t.Fatalf("DialSSH via ProxyJump failed: %v", err)
	}
	defer bundle.Close()

	out, err := runSSHExec(ctx, bundle.Client, "uname -s -m")
	if err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("exec via ProxyJump failed: out=%q err=%v", out, err)
	}
	if targetSrv.TotalConnections() != 1 {
		t.Fatalf("expected 1 connection on target server via bastion, got %d", targetSrv.TotalConnections())
	}
}

func TestRemoteAgentRefusesNonSocketPath(t *testing.T) {
	dir := t.TempDir()
	regularFile := filepath.Join(dir, "not-a-socket")
	if err := os.WriteFile(regularFile, []byte("precious-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()

	ag := NewRemoteAgent(RemoteAgentOptions{
		RemoteDir:  dir,
		SocketPath: regularFile,
		In:         r,
		Out:        io.Discard,
	})
	if err := ag.Start(); err == nil || !strings.Contains(err.Error(), "refusing to overwrite non-socket") {
		t.Fatalf("expected non-socket refusal, got: %v", err)
	}
	// Ensure file contents were completely untouched.
	b, _ := os.ReadFile(regularFile)
	if string(b) != "precious-data" {
		t.Fatalf("regular file was modified!")
	}
}

func parseDirectTCPIP(data []byte) (string, uint32, bool) {
	if len(data) < 4 {
		return "", 0, false
	}
	hl := binary.BigEndian.Uint32(data[:4])
	if int(4+hl+4) > len(data) {
		return "", 0, false
	}
	host := string(data[4 : 4+hl])
	port := binary.BigEndian.Uint32(data[4+hl : 4+hl+4])
	return host, port, true
}
