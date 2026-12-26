package daemon

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/uds"
	"golang.org/x/crypto/ssh"
)

type miniRemoteAgentSSHServer struct {
	Addr          string
	ClientKeyPath string
	RemoteHome    string
	SocketPath    string
	ln            net.Listener
}

func startMiniRemoteAgentSSHServer(t *testing.T) *miniRemoteAgentSSHServer {
	t.Helper()
	remoteHome := t.TempDir()
	remoteDir := filepath.Join(remoteHome, ".curia-remote")
	sockPath := filepath.Join(remoteDir, "agent.sock")

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}

	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSSHPub, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatal(err)
	}
	privBlock, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	clientKeyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(clientKeyPath, pem.EncodeToMemory(privBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) == string(clientSSHPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unauthorized key")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &miniRemoteAgentSSHServer{
		Addr:          ln.Addr().String(),
		ClientKeyPath: clientKeyPath,
		RemoteHome:    remoteHome,
		SocketPath:    sockPath,
		ln:            ln,
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go func() {
					for req := range reqs {
						if req.WantReply {
							_ = req.Reply(true, nil)
						}
					}
				}()
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						continue
					}
					go func(channel ssh.Channel, creqs <-chan *ssh.Request) {
						defer channel.Close()
						for req := range creqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var payload struct{ Command string }
							_ = ssh.Unmarshal(req.Payload, &payload)
							if strings.Contains(payload.Command, "remote-agent") {
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
								ag := remote.NewRemoteAgent(remote.RemoteAgentOptions{
									RemoteDir:  remoteDir,
									SocketPath: sockPath,
									In:         channel,
									Out:        channel,
									Version:    "test",
								})
								if err := ag.Start(); err != nil {
									_, _ = fmt.Fprintf(channel.Stderr(), "agent start: %v\n", err)
									_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{1}))
									return
								}
								ag.Wait()
								_ = ag.Close()
								_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
								return
							}
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
						}
					}(ch, chReqs)
				}
			}(nc)
		}
	}()

	return srv
}

func TestDaemonRemoteSyncAndReportDeliveryEndToEnd(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	sshSrv := startMiniRemoteAgentSSHServer(t)
	host, port, _ := net.SplitHostPort(sshSrv.Addr)

	home := t.TempDir()
	sshCfgPath := filepath.Join(t.TempDir(), "ssh_config")
	sshCfgText := fmt.Sprintf(`Host gce-test
  HostName %s
  Port %s
  User dev
  IdentityFile %s
  StrictHostKeyChecking no
`, host, port, sshSrv.ClientKeyPath)
	if err := os.WriteFile(sshCfgPath, []byte(sshCfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write curia config.json with host alias `gce` -> `gce-test`.
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"secretary_agent": "agy",
		"hosts": map[string]any{
			"gce": map[string]any{
				"target": "gce-test",
			},
		},
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed a remote worker in registry.json (status STARTING) and its bridge.token.
	workerName := "rv-al-pr824"
	token := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	wDir := filepath.Join(home, "workers", workerName)
	if err := os.MkdirAll(wDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wDir, "bridge.token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	regStore := registry.New(home)
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers[workerName] = registry.Worker{
			"name":             workerName,
			"agent":            "agy",
			"model":            "default",
			"status":           "STARTING",
			"host":             "gce-test",
			"host_alias":       "gce",
			"window":           "@1",
			"remote_curia_bin": "/home/dev/.curia-remote/bin/curia",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:             home,
		Host:             "127.0.0.1",
		Port:             0,
		DisableLifecycle: true,
		DisableWorkbench: true,
		SSHConfigPath:    sshCfgPath,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	if err := d.Start(nil); err != nil {
		t.Fatalf("daemon.Start: %v", err)
	}
	defer d.Stop()

	// 1. Call UDS `remote.sync` (just like `curia spawn --host gce` does) and verify readiness.
	udsCli := uds.NewClient(d.ControlSock())
	syncResp, err := udsCli.Call("remote.sync", map[string]any{
		"host":       "gce",
		"worker":     workerName,
		"token":      token,
		"remote_bin": "/home/dev/.curia-remote/bin/curia",
	}, uds.DefaultContext())
	if err != nil {
		t.Fatalf("UDS remote.sync call: %v", err)
	}
	if syncResp.Error != nil {
		t.Fatalf("UDS remote.sync error: %+v", syncResp.Error)
	}

	// Verify remote-agent bound agent.sock.
	if _, err := os.Stat(sshSrv.SocketPath); err != nil {
		t.Fatalf("expected remote-agent socket at %s: %v", sshSrv.SocketPath, err)
	}

	// 2. Simulate remote worker calling `curia hook agent-prompt agy` over agent.sock -> transitions STARTING -> PROGRESS.
	agentCli := remote.NewAgentClient(sshSrv.SocketPath, workerName, token)
	hookResp, err := agentCli.Call("hook", map[string]any{
		"event":      "agent-prompt",
		"name":       workerName,
		"protocol":   "agy",
		"stdin_json": map[string]any{"conversationId": "conv-remote-1"},
	})
	if err != nil || !hookResp.OK {
		t.Fatalf("remote hook agent-prompt failed: err=%v resp=%+v", err, hookResp)
	}
	w, err := regStore.Lookup(workerName, true)
	if err != nil || w == nil || w.String("status") != "PROGRESS" {
		t.Fatalf("expected worker status PROGRESS after agent-prompt hook, got %+v (err=%v)", w, err)
	}

	// 3. Simulate remote worker calling `curia report rv-al-pr824` with TYPE: DONE -> updates registry to DONE!
	repResp, err := agentCli.Call("report", map[string]any{
		"name": workerName,
		"body": "TYPE: DONE\nDID: PR #824 review finished on gce-dev\n",
	})
	if err != nil || !repResp.OK {
		t.Fatalf("remote report DONE failed: err=%v resp=%+v", err, repResp)
	}
	w, err = regStore.Lookup(workerName, true)
	if err != nil || w == nil || w.String("status") != "DONE" {
		t.Fatalf("expected worker status DONE after remote report, got %+v (err=%v)", w, err)
	}
	if !strings.Contains(w.String("last_summary"), "PR #824") {
		t.Fatalf("expected last_summary to contain report DID, got %q", w.String("last_summary"))
	}

	// 4. Shelve/close worker + revoke via `remote.sync` -> subsequent report MUST be rejected!
	if err := regStore.Update(func(reg *registry.Registry) error {
		delete(reg.Workers, workerName)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	revResp, err := udsCli.Call("remote.sync", map[string]any{
		"host":   "gce",
		"worker": workerName,
		"revoke": true,
	}, uds.DefaultContext())
	if err != nil || revResp.Error != nil {
		t.Fatalf("remote.sync revoke failed: err=%v resp=%+v", err, revResp)
	}
	// Give async reconcile a moment, then verify revoked token cannot report.
	time.Sleep(50 * time.Millisecond)
	badResp, err := agentCli.Call("report", map[string]any{
		"name": workerName,
		"body": "TYPE: DONE\nDID: forged after revoke\n",
	})
	if err == nil && badResp != nil && badResp.OK {
		t.Fatalf("expected report after revoke to be rejected, got %+v", badResp)
	}
}
