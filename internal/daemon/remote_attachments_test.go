package daemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/uds"
	"golang.org/x/crypto/ssh"
)

type miniRemoteAgentSFTPServer struct {
	Addr          string
	ClientKeyPath string
	RemoteHome    string
	SocketPath    string
	totalConns    int64
	ln            net.Listener
}

func (s *miniRemoteAgentSFTPServer) TotalConns() int64 {
	return atomic.LoadInt64(&s.totalConns)
}

func startMiniRemoteAgentSFTPServer(t *testing.T) *miniRemoteAgentSFTPServer {
	t.Helper()
	// Use a short temp dir so Unix socket `<remoteHome>/.curia-remote/agent.sock` stays well below 108-byte sun_path limit.
	remoteHome, err := os.MkdirTemp("", "curia-ra-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(remoteHome) })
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
	srv := &miniRemoteAgentSFTPServer{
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
				atomic.AddInt64(&srv.totalConns, 1)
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
							switch req.Type {
							case "subsystem":
								if len(req.Payload) >= 4 {
									n := binary.BigEndian.Uint32(req.Payload[:4])
									if int(4+n) <= len(req.Payload) && string(req.Payload[4:4+n]) == "sftp" {
										_ = req.Reply(true, nil)
										sftpSrv, err := sftp.NewServer(channel, sftp.WithServerWorkingDirectory(remoteHome))
										if err == nil {
											_ = sftpSrv.Serve()
											_ = sftpSrv.Close()
										}
										return
									}
								}
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
							case "exec":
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
							default:
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
							}
						}
					}(ch, chReqs)
				}
			}(nc)
		}
	}()

	return srv
}

func TestDaemonRemoteSessionSendAndReviewSyncAttachmentsOverReusedHostMux(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	sshSrv := startMiniRemoteAgentSFTPServer(t)
	_, portStr, err := net.SplitHostPort(sshSrv.Addr)
	if err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	sshCfgPath := filepath.Join(t.TempDir(), "ssh_config")
	if err := os.WriteFile(sshCfgPath, []byte(fmt.Sprintf(`
Host gce-dev
  HostName 127.0.0.1
  Port %s
  User dev
  IdentityFile %s
  StrictHostKeyChecking no
`, portStr, sshSrv.ClientKeyPath)), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{
		"language": "en",
		"hosts": {
			"gce": {
				"target": "gce-dev",
				"tmux_session": "curia-remote"
			}
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	workerName := "r-ui-worker"
	token := "remote-att-token-0123456789abcdef0123456789abcdef"
	wDir := filepath.Join(home, "workers", workerName)
	if err := os.MkdirAll(wDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wDir, "bridge.token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := registry.New(home).Update(func(reg *registry.Registry) error {
		reg.Workers[workerName] = registry.Worker{
			"name":             workerName,
			"agent":            "agy",
			"host":             "gce-dev",
			"host_alias":       "gce",
			"window":           "@0",
			"status":           "PROGRESS",
			"remote_curia_bin": "/usr/local/bin/curia",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:             home,
		Port:             0,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableWorkbench: true,
		SSHConfigPath:    sshCfgPath,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("daemon.Start: %v", err)
	}
	defer d.Stop()

	// 1. Connect HostMux via UDS remote.sync.
	udsCli := uds.NewClient(d.UDS.SocketPath)
	syncResp, err := udsCli.Call("remote.sync", map[string]any{
		"host":       "gce",
		"worker":     workerName,
		"token":      token,
		"remote_bin": "/usr/local/bin/curia",
	}, uds.DefaultContext())
	if err != nil || syncResp.Error != nil {
		t.Fatalf("remote.sync failed: err=%v rpcErr=%+v", err, syncResp.Error)
	}
	connsAfterMux := sshSrv.TotalConns()
	if connsAfterMux != 1 {
		t.Fatalf("expected exactly 1 HostMux SSH connection, got %d", connsAfterMux)
	}

	// 2. Upload PNG attachment via Desktop HTTP API `POST /api/attachments`.
	resp, raw := doHTTP(t, "POST", d.URL()+"/api/attachments", d.Token, map[string]any{
		"filename":    "screenshot.png",
		"mime_type":   "image/png",
		"data_base64": base64.StdEncoding.EncodeToString(png1x1),
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/attachments status=%d body=%s", resp.StatusCode, string(raw))
	}
	var attRec map[string]any
	if err := json.Unmarshal(raw, &attRec); err != nil {
		t.Fatal(err)
	}
	attID := strVal(attRec, "id")
	localAttPath := strVal(attRec, "path")

	// 3. Send message + attachment to remote worker via `POST /api/sessions/:name/send`.
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/"+workerName+"/send", d.Token, map[string]any{
		"text":        "Please fix the layout issue shown here",
		"attachments": []any{attRec},
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/sessions/%s/send status=%d body=%s", workerName, resp.StatusCode, string(raw))
	}
	var sendRes map[string]any
	if err := json.Unmarshal(raw, &sendRes); err != nil {
		t.Fatal(err)
	}
	rawAtts, _ := sendRes["attachments"].([]any)
	if len(rawAtts) != 1 {
		t.Fatalf("expected 1 resolved remote attachment in response, got %+v", sendRes)
	}
	remoteAttPath := fmt.Sprint(rawAtts[0])
	if !strings.HasPrefix(remoteAttPath, filepath.Join(sshSrv.RemoteHome, ".curia-remote", "attachments")) {
		t.Fatalf("expected remote attachment path under %s, got %q", sshSrv.RemoteHome, remoteAttPath)
	}

	// Verify file landed on remote SSH server with exact PNG bytes and 0600 permissions.
	gotBytes, err := os.ReadFile(remoteAttPath)
	if err != nil {
		t.Fatalf("expected uploaded remote attachment at %s: %v", remoteAttPath, err)
	}
	if !bytes.Equal(gotBytes, png1x1) {
		t.Fatalf("remote attachment PNG bytes mismatch")
	}
	fi, err := os.Stat(remoteAttPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("remote attachment mode = %o, want 0600", fi.Mode().Perm())
	}

	// Verify HostMux SSH connection was REUSED (still 1 TCP/SSH connection total!).
	if gotConns := sshSrv.TotalConns(); gotConns != connsAfterMux {
		t.Fatalf("expected HostMux SSH connection reuse (conns=%d), got %d", connsAfterMux, gotConns)
	}

	// Verify delivered UMB event contains the remote path (NOT the local path).
	evs, err := d.UMB.ListEvents("worker:"+workerName, nil, 0, 10)
	if err != nil || len(evs) == 0 {
		t.Fatalf("expected UMB event for %s, got %+v (err=%v)", workerName, evs, err)
	}
	deliveredText := evs[len(evs)-1].Text
	if !strings.Contains(deliveredText, remoteAttPath) {
		t.Fatalf("delivered UMB message missing remote path %q:\n%s", remoteAttPath, deliveredText)
	}
	if strings.Contains(deliveredText, localAttPath) {
		t.Fatalf("delivered UMB message leaked local path %q:\n%s", localAttPath, deliveredText)
	}

	// 4. GET /api/files/image with the remote attachment path safely resolves local cached preview via SHA-256 prefix.
	req, _ := http.NewRequest("GET", d.URL()+"/api/files/image?path="+remoteAttPath, nil)
	req.Header.Set("Authorization", "Bearer "+d.Token)
	imgResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer imgResp.Body.Close()
	if imgResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/files/image for synced remote attachment status=%d, want 200", imgResp.StatusCode)
	}

	// 5. POST /api/reviews/submit targeting remote worker with attachment also rewrites to remote path!
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/reviews/submit", d.Token, map[string]any{
		"target_session": workerName,
		"route_mode":     "direct",
		"items": []any{
			map[string]any{
				"comment":        "Fix icon alignment",
				"attachment_ids": []any{attID},
				"anchor": map[string]any{
					"source_type": "turn",
					"source_id":   "t1",
					"quote":       map[string]any{"exact": "header"},
				},
			},
		},
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/reviews/submit status=%d body=%s", resp.StatusCode, string(raw))
	}
	evs2, _ := d.UMB.ListEvents("worker:"+workerName, nil, 0, 10)
	reviewText := evs2[len(evs2)-1].Text
	if !strings.Contains(reviewText, remoteAttPath) || strings.Contains(reviewText, localAttPath) {
		t.Fatalf("review submission did not rewrite attachment to remote path:\n%s", reviewText)
	}

	// 6. UDS `remote.sync_attachments` RPC reuses HostMux and deduplicates already-uploaded PNG,
	// while reporting clear per-file errors for invalid files.
	badFile := filepath.Join(home, "attachments", "not_png.png")
	if err := os.WriteFile(badFile, []byte("plain text"), 0o600); err != nil {
		t.Fatal(err)
	}
	udsSyncResp, err := udsCli.Call("remote.sync_attachments", map[string]any{
		"host":  "gce",
		"paths": []string{localAttPath, badFile},
	}, uds.DefaultContext())
	if err != nil || udsSyncResp.Error != nil {
		t.Fatalf("UDS remote.sync_attachments failed: err=%v resp=%+v", err, udsSyncResp)
	}
	resMap, _ := udsSyncResp.Result.(map[string]any)
	results, _ := resMap["results"].([]any)
	errsMap, _ := resMap["errors"].(map[string]any)
	if len(results) != 1 {
		t.Fatalf("expected 1 synced result, got %+v", resMap)
	}
	firstRes, _ := results[0].(map[string]any)
	if skipped, _ := firstRes["skipped"].(bool); !skipped {
		t.Fatalf("expected idempotent dedup skipped=true on second upload, got %+v", firstRes)
	}
	if errMsg := fmt.Sprint(errsMap[badFile]); !strings.Contains(errMsg, "magic") {
		t.Fatalf("expected clear magic validation error for badFile, got %+v", errsMap)
	}
	// Still reusing the single HostMux SSH connection!
	if gotConns := sshSrv.TotalConns(); gotConns != connsAfterMux {
		t.Fatalf("expected single reused HostMux SSH connection (want %d, got %d)", connsAfterMux, gotConns)
	}

	// 7. Explicit attachment upload failure (invalid/corrupt file) returns clear HTTP error (never silently swallowed).
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/"+workerName+"/send", d.Token, map[string]any{
		"text":        "check broken file",
		"attachments": []any{map[string]any{"path": badFile}},
	}, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on explicit invalid attachment sync failure, got %d body=%s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), "magic") {
		t.Fatalf("expected clear error message on sync failure, got: %s", string(raw))
	}
	_ = time.Second
}
