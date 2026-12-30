package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/uds"
	"github.com/curia-work/curia/internal/worker"
	"golang.org/x/crypto/ssh"
)

func TestDaemonUDSWorkerCloseShelveAndLeftoversEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required")
	}

	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	workDir := filepath.Join(root, "work")
	codexDir := filepath.Join(root, "codex")
	tmuxTmp, err := os.MkdirTemp("/tmp", "curia-udsc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmp) })

	for _, dir := range []string{home, workDir, codexDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	sock := fmt.Sprintf("du-%d", os.Getpid())
	sess := "curia"
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sess)
	})

	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    sess,
		"tmux_socket":     sock,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CODEX_HOME", codexDir)

	runTmux := func(args ...string) string {
		t.Helper()
		full := append([]string{"-L", sock}, args...)
		cmd := exec.Command("tmux", full...)
		cmd.Env = tmuxcc.IsolatedEnv(tmuxTmp)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v failed: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	// Start secretary window (%0) + two real worker windows + one orphan window.
	secOut := runTmux("new-session", "-d", "-s", sess, "-n", "secretary", "-P", "-F", "#{window_id} #{pane_id}", "sleep", "60")
	secFields := strings.Fields(secOut)
	secWin, secPane := secFields[0], secFields[1]
	runTmux("set-option", "-p", "-t", secPane, "@curia-role", "secretary")

	wCloseWin := runTmux("new-window", "-d", "-t", "="+sess+":", "-n", "uds-close-w", "-P", "-F", "#{window_id}", "sleep", "60")
	wShelveWin := runTmux("new-window", "-d", "-t", "="+sess+":", "-n", "uds-shelve-w", "-P", "-F", "#{window_id}", "sleep", "60")
	orphanWin := runTmux("new-window", "-d", "-t", "="+sess+":", "-n", "uds-orphan-w", "-P", "-F", "#{window_id}", "sleep", "60")

	// Seed codex transcript for uds-shelve-w so Shelve precondition passes.
	sid := "uds-shelve-sid-1"
	rDir := filepath.Join(codexDir, "sessions", "2026", "12", "30")
	_ = os.MkdirAll(rDir, 0o755)
	_ = os.WriteFile(filepath.Join(rDir, "rollout-1-"+sid+".jsonl"), []byte("{}\n"), 0o644)

	d := startTestDaemon(t, Options{
		Home:             home,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableWorkbench: true,
		DisableRemoteMux: true,
	})

	if err := d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["uds-close-w"] = registry.Worker{
			"name":         "uds-close-w",
			"agent":        "codex",
			"model":        "gpt-5.4",
			"dir":          workDir,
			"status":       "DONE",
			"window":       wCloseWin,
			"tmux_socket":  sock,
			"tmux_session": sess,
		}
		r.Workers["uds-shelve-w"] = registry.Worker{
			"name":         "uds-shelve-w",
			"agent":        "codex",
			"model":        "gpt-5.4",
			"dir":          workDir,
			"status":       "DONE",
			"session":      sid,
			"window":       wShelveWin,
			"tmux_socket":  sock,
			"tmux_session": sess,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	cli := uds.NewClient(d.ControlSock())

	// 1. UDS worker.close kills the real tmux window and removes worker from registry.json.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := cli.CallContext(ctx, "worker.close", map[string]any{"name": "uds-close-w"}, uds.DefaultContext())
	if err != nil || resp.Error != nil || resp.ExitCode != 0 {
		t.Fatalf("UDS worker.close failed: err=%v resp=%+v", err, resp)
	}
	if w, _ := d.Registry.Lookup("uds-close-w", false); w != nil {
		t.Fatalf("expected uds-close-w removed from registry")
	}
	tr := &worker.TmuxRunner{Socket: sock, Session: sess, TmpDir: tmuxTmp}
	if tr.AliveWindows(sock, sess)[wCloseWin] {
		t.Fatalf("expected tmux window %s killed via daemon UDS worker.close", wCloseWin)
	}

	// 2. UDS worker.shelve kills the real tmux window and marks worker SHELVED.
	resp, err = cli.CallContext(ctx, "worker.shelve", map[string]any{"name": "uds-shelve-w", "note": "via uds"}, uds.DefaultContext())
	if err != nil || resp.Error != nil || resp.ExitCode != 0 {
		t.Fatalf("UDS worker.shelve failed: err=%v resp=%+v", err, resp)
	}
	if w, _ := d.Registry.Lookup("uds-shelve-w", false); w == nil || w.String("status") != "SHELVED" {
		t.Fatalf("expected uds-shelve-w marked SHELVED, got %+v", w)
	}
	if tr.AliveWindows(sock, sess)[wShelveWin] {
		t.Fatalf("expected tmux window %s killed via daemon UDS worker.shelve", wShelveWin)
	}

	// 3. UDS worker.leftovers detects uds-orphan-w and --kill removes it while preserving secretary (%0).
	resp, err = cli.CallContext(ctx, "worker.leftovers", map[string]any{"kill": false}, uds.DefaultContext())
	if err != nil || resp.Error != nil || resp.ExitCode != 0 {
		t.Fatalf("UDS worker.leftovers scan failed: err=%v resp=%+v", err, resp)
	}
	resMap, _ := resp.Result.(map[string]any)
	if !strings.Contains(fmt.Sprint(resMap["stdout"]), orphanWin) {
		t.Fatalf("expected orphan window %s in leftovers stdout, got: %v", orphanWin, resMap["stdout"])
	}

	resp, err = cli.CallContext(ctx, "worker.leftovers", map[string]any{"kill": true}, uds.DefaultContext())
	if err != nil || resp.Error != nil || resp.ExitCode != 0 {
		t.Fatalf("UDS worker.leftovers --kill failed: err=%v resp=%+v", err, resp)
	}
	alive := tr.AliveWindows(sock, sess)
	if !alive[secWin] {
		t.Fatalf("FATAL: secretary window %s was killed by UDS worker.leftovers --kill", secWin)
	}
	if alive[orphanWin] {
		t.Fatalf("expected orphan window %s killed by UDS worker.leftovers --kill", orphanWin)
	}
}

func TestDaemonUDSRemoteCloseAndOrphanCleanupOverSSH(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")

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

	var mu sync.Mutex
	remoteWindows := map[string]string{
		"@20": "rem-close-me",
		"@21": "rem-keep-active",
		"@22": "rem-orphan",
		"@23": "rem-fail-kill",
	}
	failKillTarget := "@23"

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) == string(clientSSHPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unauthorized")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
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
				go ssh.DiscardRequests(reqs)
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
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
							cmd := payload.Command
							var exitCode uint32
							switch {
							case strings.Contains(cmd, "tmux list-windows"):
								mu.Lock()
								var lines []string
								for wid, wname := range remoteWindows {
									lines = append(lines, fmt.Sprintf("%s|%s|0", wid, wname))
								}
								mu.Unlock()
								_, _ = channel.Write([]byte(strings.Join(lines, "\n") + "\n"))
							case strings.Contains(cmd, "tmux kill-window"):
								mu.Lock()
								if strings.Contains(cmd, failKillTarget) {
									_, _ = channel.Stderr().Write([]byte("error connecting to /tmp/tmux-1000/default (Permission denied)\n"))
									exitCode = 1
								} else {
									found := false
									for wid := range remoteWindows {
										if strings.Contains(cmd, wid) {
											delete(remoteWindows, wid)
											found = true
											break
										}
									}
									if !found {
										_, _ = channel.Stderr().Write([]byte("can't find window\n"))
										exitCode = 1
									}
								}
								mu.Unlock()
							default:
								// rm -rf cleanup etc.
							}
							_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{exitCode}))
							return
						}
					}(ch, chReqs)
				}
			}(nc)
		}
	}()

	host, port, _ := net.SplitHostPort(ln.Addr().String())
	sshCfgPath := filepath.Join(t.TempDir(), "ssh_config")
	sshCfgText := fmt.Sprintf(`Host gce-sim
  HostName %s
  Port %s
  User dev
  IdentityFile %s
  StrictHostKeyChecking no
`, host, port, clientKeyPath)
	if err := os.WriteFile(sshCfgPath, []byte(sshCfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    "curia-nonexistent-session",
		"hosts": map[string]any{
			"gce-dev": map[string]any{
				"target":       "gce-sim",
				"tmux_session": "curia-remote",
			},
		},
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	d := startTestDaemon(t, Options{
		Home:             home,
		SSHConfigPath:    sshCfgPath,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableWorkbench: true,
	})

	if err := d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["rem-close-me"] = registry.Worker{
			"name":           "rem-close-me",
			"agent":          "agy",
			"model":          "gemini-3",
			"dir":            "/home/dev/repo",
			"status":         "DONE",
			"host":           "gce-sim",
			"host_alias":     "gce-dev",
			"remote_session": "curia-remote",
			"window":         "@20",
		}
		r.Workers["rem-keep-active"] = registry.Worker{
			"name":           "rem-keep-active",
			"agent":          "agy",
			"model":          "gemini-3",
			"dir":            "/home/dev/repo",
			"status":         "PROGRESS",
			"host":           "gce-sim",
			"host_alias":     "gce-dev",
			"remote_session": "curia-remote",
			"window":         "@21",
		}
		r.Workers["rem-fail-kill"] = registry.Worker{
			"name":           "rem-fail-kill",
			"agent":          "agy",
			"model":          "gemini-3",
			"dir":            "/home/dev/repo",
			"status":         "DONE",
			"host":           "gce-sim",
			"host_alias":     "gce-dev",
			"remote_session": "curia-remote",
			"window":         "@23",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	cli := uds.NewClient(d.ControlSock())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. UDS worker.close closes remote worker @20 via SSH cleanly.
	resp, err := cli.CallContext(ctx, "worker.close", map[string]any{"name": "rem-close-me"}, uds.DefaultContext())
	if err != nil || resp.Error != nil || resp.ExitCode != 0 {
		t.Fatalf("UDS remote close failed: err=%v resp=%+v", err, resp)
	}
	mu.Lock()
	if _, stillThere := remoteWindows["@20"]; stillThere {
		mu.Unlock()
		t.Fatalf("expected remote window @20 to be killed via daemon UDS")
	}
	mu.Unlock()
	if w, _ := d.Registry.Lookup("rem-close-me", false); w != nil {
		t.Fatalf("expected rem-close-me removed from registry")
	}

	// 2. UDS worker.close on failing remote kill (@23): fails without force & keeps registry; with force returns exit_code=1 + stderr warning!
	resp, err = cli.CallContext(ctx, "worker.close", map[string]any{"name": "rem-fail-kill"}, uds.DefaultContext())
	if err != nil || resp.Error == nil || resp.ExitCode == 0 {
		t.Fatalf("expected remote close error without --force, got err=%v resp=%+v", err, resp)
	}
	if w, _ := d.Registry.Lookup("rem-fail-kill", false); w == nil {
		t.Fatalf("expected rem-fail-kill preserved in registry after non-force remote kill failure")
	}
	resp, err = cli.CallContext(ctx, "worker.close", map[string]any{"name": "rem-fail-kill", "force": true}, uds.DefaultContext())
	if err != nil || resp.Error != nil || resp.ExitCode == 0 {
		t.Fatalf("expected remote close --force to return non-zero exit_code with warning, got err=%v resp=%+v", err, resp)
	}
	resMap, _ := resp.Result.(map[string]any)
	if !strings.Contains(fmt.Sprint(resMap["stderr"]), "WARNING") || !strings.Contains(fmt.Sprint(resMap["stderr"]), "@23") {
		t.Fatalf("expected stderr warning with @23, got %+v", resMap)
	}

	// 3. UDS worker.leftovers detects @22 (rem-orphan) and --kill cleans @22 while protecting @21 (rem-keep-active)!
	resp, err = cli.CallContext(ctx, "worker.leftovers", map[string]any{"kill": false}, uds.DefaultContext())
	if err != nil || resp.Error != nil || resp.ExitCode != 0 {
		t.Fatalf("UDS remote leftovers scan failed: err=%v resp=%+v", err, resp)
	}
	resMap, _ = resp.Result.(map[string]any)
	outStr := fmt.Sprint(resMap["stdout"])
	if !strings.Contains(outStr, "@22") || strings.Contains(outStr, "@21") {
		t.Fatalf("expected @22 detected and @21 protected, got: %s", outStr)
	}

	// Remove @23 from simulated remoteWindows so --kill succeeds cleanly on @22 (and test @22 specifically).
	mu.Lock()
	delete(remoteWindows, "@23")
	mu.Unlock()
	resp, err = cli.CallContext(ctx, "worker.leftovers", map[string]any{"kill": true}, uds.DefaultContext())
	if err != nil || resp.Error != nil || resp.ExitCode != 0 {
		t.Fatalf("UDS remote leftovers --kill failed: err=%v resp=%+v", err, resp)
	}
	mu.Lock()
	if _, stillOrphan := remoteWindows["@22"]; stillOrphan {
		mu.Unlock()
		t.Fatalf("expected remote orphan @22 killed")
	}
	if _, stillActive := remoteWindows["@21"]; !stillActive {
		mu.Unlock()
		t.Fatalf("FATAL: active remote worker @21 was killed!")
	}
	mu.Unlock()
}
