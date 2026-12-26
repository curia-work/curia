package remote

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/uds"
	"golang.org/x/crypto/ssh"
)

func waitForSocket(t *testing.T, sockPath string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if st, err := os.Stat(sockPath); err == nil && st.Mode()&os.ModeSocket != 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for socket %s", sockPath)
}

func countChildProcesses() int {
	entries, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return 0
	}
	total := 0
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join("/proc/self/task", e.Name(), "children"))
		if err != nil {
			continue
		}
		total += len(strings.Fields(string(b)))
	}
	return total
}

// TestSixWorkersConcurrentOverSingleSSHConnection verifies Acceptance Criterion #1:
// 6 remote workers share STRICTLY 1 host-level Go SSH connection, concurrently executing
// `hook` + `report` + `watch` (woken by secretary `SendMessage`), with:
//   - 0 dropped messages
//   - 0 cross-talk between workers
//   - Exactly 1 SSH connection on the server
//   - 0 local per-worker child processes spawned
//   - Optional Channel 2 (`tmux -C -u`) multiplexed over the SAME single SSH connection.
func TestSixWorkersConcurrentOverSingleSSHConnection(t *testing.T) {
	localHome := t.TempDir()
	remoteHome := t.TempDir()

	// Configure secretary_agent=agy so reports notify UMB cleanly without needing external processes.
	if err := os.WriteFile(filepath.Join(localHome, "config.json"), []byte(`{"secretary_agent":"agy","language":"en"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	const numWorkers = 6
	const rounds = 4
	workerNames := make([]string, numWorkers)
	reg := registry.New(localHome)
	if err := reg.Update(func(r *registry.Registry) error {
		for i := 0; i < numWorkers; i++ {
			w := fmt.Sprintf("worker-%d", i+1)
			workerNames[i] = w
			r.Workers[w] = registry.Worker{
				"agent":  "agy",
				"status": "PROGRESS",
				"dir":    fmt.Sprintf("/remote/work/%s", w),
				"host":   "dev-box",
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	udsSrv := uds.NewServer(localHome, filepath.Join(localHome, "daemon.sock"))
	if err := udsSrv.Start(); err != nil {
		t.Fatal(err)
	}
	defer udsSrv.Close()

	sshSrv := startEmbeddedSSHServer(t, remoteHome)
	// Also enable isolated tmux Channel 2 if tmux is installed, to prove Channel 1 + Channel 2 share 1 SSH conn!
	hasTmux := false
	if _, err := exec.LookPath("tmux"); err == nil {
		hasTmux = true
		var rb [4]byte
		_, _ = rand.Read(rb[:])
		tmuxTmp, mkErr := os.MkdirTemp("", "curia-tmux-*")
		if mkErr != nil {
			t.Fatalf("MkdirTemp: %v", mkErr)
		}
		t.Setenv("TMUX_TMPDIR", tmuxTmp)
		t.Setenv("TMUX", "")
		t.Setenv("TMUX_PANE", "")
		t.Cleanup(func() {
			_ = tmuxcc.KillIsolatedServer(tmuxTmp, sshSrv.TmuxSockName, "")
			_ = os.RemoveAll(tmuxTmp)
		})
		sshSrv.TmuxTmpDir = tmuxTmp
		sshSrv.TmuxSockName = "curia-ssh-ch2-" + hex.EncodeToString(rb[:])
	}

	remoteDir := filepath.Join(remoteHome, DefaultRemoteDirName)
	sockPath := filepath.Join(remoteDir, "agent.sock")

	mux, err := NewHostMux(HostMuxOptions{
		Target: "dev@" + sshSrv.Addr,
		Dial: DialOptions{
			SSHConfig:        &SSHConfig{},
			ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
			HostKeyCallback:  ssh.FixedHostKey(sshSrv.HostKey),
			DisableSSHAgent:  true,
		},
		Dispatcher:      &LocalUDSDispatcher{Server: udsSrv},
		RemoteDir:       remoteDir,
		RemoteAgentSock: sockPath,
		EnableChannel2:  hasTmux,
		AutoReconnect:   false,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()

	tokens := make(map[string]string, numWorkers)
	for _, w := range workerNames {
		tok, err := mux.Auth().RotateWorker(w)
		if err != nil {
			t.Fatal(err)
		}
		tokens[w] = tok
		tokPath := filepath.Join(remoteDir, "workers", w, "token")
		if err := WriteSecretFile(tokPath, []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mux.Connect(ctx); err != nil {
		t.Fatalf("HostMux.Connect: %v", err)
	}
	waitForSocket(t, sockPath, 3*time.Second)

	// Verify agent.sock has strict 0600 permissions.
	if st, err := os.Stat(sockPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("agent.sock mode = %#o (err=%v), want 0600", st.Mode().Perm(), err)
	}

	// Verify Channel 2 works over the SAME single SSH connection.
	if hasTmux {
		tm := mux.Tmux()
		if tm == nil || !tm.Connected() {
			t.Fatalf("expected Channel 2 tmux -CC client to be connected")
		}
		panes, err := tm.ListPanes(ctx)
		if err != nil || len(panes) == 0 {
			t.Fatalf("Channel 2 ListPanes failed: panes=%v err=%v", panes, err)
		}
	}

	// Verify host_cmd over Channel 1 works.
	hcResp, err := mux.SendHostCommand(ctx, "probe.host_check", nil)
	if err != nil || !hcResp.OK {
		t.Fatalf("SendHostCommand probe.host_check failed: resp=%+v err=%v", hcResp, err)
	}

	childrenBefore := countChildProcesses()

	// Concurrent 6-worker stress: each worker runs hooks + watch + report across multiple rounds!
	var wg sync.WaitGroup
	errCh := make(chan error, numWorkers*rounds*4)

	for i, w := range workerNames {
		i, w := i, w
		tok := tokens[w]
		wg.Add(1)
		go func() {
			defer wg.Done()
			cli := NewAgentClient(sockPath, w, tok)

			// 1. Hook: agent-start
			hResp, err := cli.Call("hook", map[string]any{
				"event":      "agent-start",
				"name":       w,
				"stdin_json": map[string]any{"session_id": fmt.Sprintf("sess-%s", w)},
			})
			if err != nil || !hResp.OK {
				errCh <- fmt.Errorf("%s hook agent-start failed: resp=%+v err=%v", w, hResp, err)
				return
			}

			for r := 0; r < rounds; r++ {
				secretTag := fmt.Sprintf("UNIQUE-MSG-FOR-%s-ROUND-%d", w, r)

				// Start watch.subscribe concurrently while local secretary sends a unique message!
				watchDone := make(chan string, 1)
				watchErr := make(chan error, 1)
				go func() {
					var got string
					out, werr := cli.WatchSubscribe(map[string]any{
						"owner":       "worker:" + w,
						"timeout_sec": 10,
						"once":        true,
					}, func(formatted string) error {
						got += formatted
						return nil
					})
					if werr != nil {
						watchErr <- werr
						return
					}
					if out.ExitCode != 0 {
						watchErr <- fmt.Errorf("watch exit=%d stderr=%s", out.ExitCode, out.Stderr)
						return
					}
					watchDone <- got
				}()

				// Small stagger so watch subscribes and exercises 0ms Pub/Sub wakeup.
				time.Sleep(time.Duration(10+i*5) * time.Millisecond)

				_, errCode, errMsg, _ := udsSrv.Service.SendMessage(w, secretTag, false)
				if errCode != "" {
					errCh <- fmt.Errorf("%s SendMessage round %d: %s %s", w, r, errCode, errMsg)
					return
				}

				select {
				case got := <-watchDone:
					if !strings.Contains(got, secretTag) {
						errCh <- fmt.Errorf("%s round %d MISSING expected tag %q in %q", w, r, secretTag, got)
						return
					}
					// Strict cross-talk check: MUST NOT contain any other worker's secret tag!
					for _, other := range workerNames {
						if other == w {
							continue
						}
						if strings.Contains(got, "UNIQUE-MSG-FOR-"+other+"-") {
							errCh <- fmt.Errorf("CROSS-TALK DETECTED: %s received message for %s: %q", w, other, got)
							return
						}
					}
				case werr := <-watchErr:
					errCh <- fmt.Errorf("%s watch round %d failed: %v", w, r, werr)
					return
				case <-time.After(8 * time.Second):
					errCh <- fmt.Errorf("%s watch round %d timed out", w, r)
					return
				}

				// Report back progress/done through Channel 1.
				repType := "PROGRESS"
				if r == rounds-1 {
					repType = "DONE"
				}
				repResp, err := cli.Call("report", map[string]any{
					"name": w,
					"body": fmt.Sprintf("TYPE: %s\nDID: %s completed round %d\nRESULT: ok-%d", repType, w, r, r),
				})
				if err != nil || !repResp.OK {
					errCh <- fmt.Errorf("%s report round %d failed: resp=%+v err=%v", w, r, repResp, err)
					return
				}
			}

			// Final hook: agent-stop
			sResp, err := cli.Call("hook", map[string]any{"event": "agent-stop", "name": w})
			if err != nil || !sResp.OK {
				errCh <- fmt.Errorf("%s hook agent-stop failed: resp=%+v err=%v", w, sResp, err)
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Hard invariants:
	// 1. STRICTLY 1 SSH connection used for all 6 workers + Channel 1 + Channel 2!
	if got := sshSrv.TotalConnections(); got != 1 {
		t.Fatalf("expected STRICTLY 1 SSH connection for 6 workers, got %d", got)
	}
	if got := sshSrv.ActiveConnections(); got != 1 {
		t.Fatalf("expected 1 active SSH connection, got %d", got)
	}

	// 2. Local per-worker child processes MUST be 0!
	childrenAfter := countChildProcesses()
	if delta := childrenAfter - childrenBefore; delta > 0 {
		t.Fatalf("expected 0 local per-worker child processes, got delta=%d", delta)
	}

	// 3. All 6 workers updated to DONE in local registry with their own session IDs.
	for _, w := range workerNames {
		entry, err := reg.Lookup(w, false)
		if err != nil || entry == nil {
			t.Fatalf("lookup %s: %v", w, err)
		}
		if entry.String("status") != "DONE" {
			t.Errorf("worker %s status=%q, want DONE", w, entry.String("status"))
		}
		if entry.String("session") != "sess-"+w {
			t.Errorf("worker %s session=%q, want sess-%s", w, entry.String("session"), w)
		}
	}

	t.Logf("PASS: %d workers × %d rounds (watch+report+hook) over %d SSH connection, 0 drops, 0 cross-talk, 0 local per-worker processes",
		numWorkers, rounds, sshSrv.TotalConnections())
}

// TestDisconnectReconnectAndZeroGoroutineLeak verifies Acceptance Criterion #6:
// Mid-session SSH drop is detected, HostMux automatically reconnects with backoff,
// recovers RPC + watch subscriptions, and graceful Close leaves zero leaked goroutines.
func TestDisconnectReconnectAndZeroGoroutineLeak(t *testing.T) {
	// Warm up runtime and capture baseline goroutine count.
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	localHome := t.TempDir()
	remoteHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(localHome, "config.json"), []byte(`{"secretary_agent":"agy","language":"en"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := registry.New(localHome)
	_ = reg.Update(func(r *registry.Registry) error {
		r.Workers["recon-w"] = registry.Worker{"agent": "agy", "status": "PROGRESS", "dir": "/tmp/r"}
		return nil
	})

	udsSrv := uds.NewServer(localHome, filepath.Join(localHome, "daemon.sock"))
	if err := udsSrv.Start(); err != nil {
		t.Fatal(err)
	}

	sshSrv := startEmbeddedSSHServer(t, remoteHome)
	remoteDir := filepath.Join(remoteHome, DefaultRemoteDirName)
	sockPath := filepath.Join(remoteDir, "agent.sock")

	disconnectedCh := make(chan struct{}, 4)
	reconnectedCh := make(chan struct{}, 4)

	mux, err := NewHostMux(HostMuxOptions{
		Target: "dev@" + sshSrv.Addr,
		Dial: DialOptions{
			SSHConfig:        &SSHConfig{},
			ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
			HostKeyCallback:  ssh.FixedHostKey(sshSrv.HostKey),
			DisableSSHAgent:  true,
		},
		Dispatcher:         &LocalUDSDispatcher{Server: udsSrv},
		RemoteDir:          remoteDir,
		RemoteAgentSock:    sockPath,
		KeepaliveInterval:  150 * time.Millisecond,
		KeepaliveMaxMissed: 2,
		AutoReconnect:      true,
		ReconnectBaseDelay: 80 * time.Millisecond,
		ReconnectMaxDelay:  300 * time.Millisecond,
		OnStateChange: func(connected bool, _ string) {
			if !connected {
				select {
				case disconnectedCh <- struct{}{}:
				default:
				}
			} else {
				select {
				case reconnectedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	tok, _ := mux.Auth().RotateWorker("recon-w")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mux.Connect(ctx); err != nil {
		t.Fatalf("initial Connect: %v", err)
	}
	// Drain initial connected event.
	<-reconnectedCh
	waitForSocket(t, sockPath, 3*time.Second)

	// 1. Pre-disconnect RPC succeeds.
	cli := NewAgentClient(sockPath, "recon-w", tok)
	resp, err := cli.Call("report", map[string]any{"name": "recon-w", "body": "TYPE: PROGRESS\nDID: before drop"})
	if err != nil || !resp.OK {
		t.Fatalf("pre-drop report failed: resp=%+v err=%v", resp, err)
	}

	// 2. Simulate abrupt SSH network drop!
	sshSrv.DropAllConnections()

	select {
	case <-disconnectedCh:
	case <-time.After(4 * time.Second):
		t.Fatalf("HostMux did not detect SSH drop within 4s")
	}

	// 3. Wait for automatic reconnect!
	select {
	case <-reconnectedCh:
	case <-time.After(6 * time.Second):
		t.Fatalf("HostMux did not auto-reconnect within 6s")
	}
	if !mux.Connected() || mux.ConnectCount() < 2 {
		t.Fatalf("expected Connected=true & ConnectCount>=2, got connected=%v count=%d", mux.Connected(), mux.ConnectCount())
	}
	waitForSocket(t, sockPath, 3*time.Second)

	// 4. Verify BOTH unary RPC and watch.subscribe recover seamlessly after reconnect!
	var postResp *MuxFrame
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		postResp, err = cli.Call("report", map[string]any{"name": "recon-w", "body": "TYPE: DONE\nDID: after reconnect"})
		if err == nil && postResp != nil && postResp.OK {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil || postResp == nil || !postResp.OK {
		t.Fatalf("post-reconnect report failed: resp=%+v err=%v", postResp, err)
	}

	// Verify watch subscription recovers after reconnect.
	watchRes := make(chan string, 1)
	go func() {
		var got string
		_, _ = cli.WatchSubscribe(map[string]any{
			"owner":       "worker:recon-w",
			"timeout_sec": 5,
			"once":        true,
		}, func(formatted string) error {
			got += formatted
			return nil
		})
		watchRes <- got
	}()
	time.Sleep(80 * time.Millisecond)
	_, errCode, errMsg, _ := udsSrv.Service.SendMessage("recon-w", "AFTER-RECONNECT-WAKEUP", false)
	if errCode != "" {
		t.Fatalf("SendMessage after reconnect: %s %s", errCode, errMsg)
	}
	select {
	case got := <-watchRes:
		if !strings.Contains(got, "AFTER-RECONNECT-WAKEUP") {
			t.Fatalf("post-reconnect watch did not receive wakeup: %q", got)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("post-reconnect watch timed out")
	}

	// 5. Graceful shutdown and zero goroutine leak verification!
	if err := mux.Close(); err != nil {
		t.Logf("mux.Close: %v", err)
	}
	_ = udsSrv.Close()
	sshSrv.Close()

	// Allow runtime scheduler a brief moment to reap finished goroutines.
	leakDeadline := time.Now().Add(2 * time.Second)
	var afterGoroutines int
	for time.Now().Before(leakDeadline) {
		runtime.GC()
		afterGoroutines = runtime.NumGoroutine()
		if afterGoroutines <= baseGoroutines+1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if afterGoroutines > baseGoroutines+2 {
		buf := make([]byte, 64*1024)
		n := runtime.Stack(buf, true)
		t.Fatalf("goroutine leak detected: before=%d after=%d\n%s", baseGoroutines, afterGoroutines, string(buf[:n]))
	}
	t.Logf("PASS: disconnect/reconnect recovered (connect_count=%d), goroutines before=%d after=%d",
		mux.ConnectCount(), baseGoroutines, afterGoroutines)
}
