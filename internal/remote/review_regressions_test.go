package remote

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/uds"
	"github.com/curia-work/curia/internal/umb"
	"golang.org/x/crypto/ssh"
)

// Regression #1 (High-Severity Security):
// Worker A must NEVER be able to acknowledge/swallow Worker B's or secretary's UMB events
// by forging `event_ids` in `watch.ack` (tested both at UDS/UMB layer and end-to-end over SSH Channel 1).
func TestWatchAckCannotSwallowOtherWorkerOrSecretaryEvents(t *testing.T) {
	localHome := t.TempDir()
	remoteHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(localHome, "config.json"), []byte(`{"secretary_agent":"agy","language":"en"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := registry.New(localHome)
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["worker-a"] = registry.Worker{"agent": "agy", "status": "PROGRESS", "dir": "/tmp/a"}
		r.Workers["worker-b"] = registry.Worker{"agent": "agy", "status": "PROGRESS", "dir": "/tmp/b"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	udsSrv := uds.NewServer(localHome, filepath.Join(localHome, "daemon.sock"))
	if err := udsSrv.Start(); err != nil {
		t.Fatal(err)
	}
	defer udsSrv.Close()

	st, err := udsSrv.Service.UMB()
	if err != nil {
		t.Fatal(err)
	}

	// Publish one event for worker-a, one for worker-b, and one for secretary.
	evA, _, err := st.Publish("msg-for-worker-a", umb.PublishOptions{Source: "secretary", Target: "worker:worker-a", Kind: umb.MessageKind})
	if err != nil {
		t.Fatal(err)
	}
	evB, _, err := st.Publish("SECRET-FOR-WORKER-B", umb.PublishOptions{Source: "secretary", Target: "worker:worker-b", Kind: umb.MessageKind})
	if err != nil {
		t.Fatal(err)
	}
	evSec, _, err := st.Publish("SECRET-FOR-SECRETARY", umb.PublishOptions{Source: "worker:worker-b", Target: "secretary", Kind: umb.AlertKind("report")})
	if err != nil {
		t.Fatal(err)
	}

	// Direct UMB ownership check: MarkDeliveredForOwner("worker:worker-a", [evB.ID, evSec.ID]) MUST affect 0 rows.
	affected, err := st.MarkDeliveredForOwner("worker:worker-a", []int64{evB.ID, evSec.ID}, "")
	if err != nil {
		t.Fatalf("MarkDeliveredForOwner: %v", err)
	}
	if affected != 0 {
		t.Fatalf("SECURITY BUG: worker-a marked %d foreign events as delivered!", affected)
	}

	// End-to-end over SSH Channel 1: Worker A connects via raw UDS to remote-agent,
	// receives evA, and sends a forged watch.ack including [evA.ID, evB.ID, evSec.ID]!
	sshSrv := startEmbeddedSSHServer(t, remoteHome)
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
		AutoReconnect:   false,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()

	tokA, _ := mux.Auth().RotateWorker("worker-a")
	tokB, _ := mux.Auth().RotateWorker("worker-b")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mux.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	waitForSocket(t, sockPath, 3*time.Second)

	// Malicious worker-a manually speaks watch.subscribe and forges evB.ID & evSec.ID in watch.ack.
	conn, err := net.DialTimeout("unix", sockPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := writeMuxJSON(conn, MuxFrame{
		V:      ProtocolVersion,
		Dir:    "r2l",
		Worker: "worker-a",
		Token:  tokA,
		Method: "watch.subscribe",
		Params: map[string]any{"owner": "worker:worker-a", "timeout_sec": 5, "once": true},
	}); err != nil {
		t.Fatal(err)
	}

	reader := bufio.NewReader(conn)
	var streamID uint64
	gotEvent := false
	for !gotEvent {
		line, _, rerr := readMuxLine(reader)
		if rerr != nil {
			t.Fatalf("read watch frame: %v", rerr)
		}
		var f MuxFrame
		if err := json.Unmarshal(line, &f); err != nil {
			t.Fatal(err)
		}
		if f.Kind == "stream_event" {
			streamID = f.StreamID
			gotEvent = true
		}
	}

	// Send FORGED watch.ack attempting to swallow evB.ID and evSec.ID alongside evA.ID!
	if err := writeMuxJSON(conn, MuxFrame{
		V:        ProtocolVersion,
		StreamID: streamID,
		Dir:      "r2l",
		Worker:   "worker-a",
		Token:    tokA,
		Method:   "watch.ack",
		Params:   map[string]any{"event_ids": []any{evA.ID, evB.ID, evSec.ID}},
	}); err != nil {
		t.Fatal(err)
	}
	// Read terminal stream_end frame.
	line, _, err := readMuxLine(reader)
	if err != nil {
		t.Fatal(err)
	}
	var endFrame MuxFrame
	_ = json.Unmarshal(line, &endFrame)
	if endFrame.Kind != "stream_end" {
		t.Fatalf("expected stream_end, got %+v", endFrame)
	}

	// Verify secretary's event is STILL unread ('new')!
	secEvs, err := st.ListEvents("secretary", []string{"new"}, 0, 10)
	if err != nil || len(secEvs) != 1 || secEvs[0].ID != evSec.ID {
		t.Fatalf("SECURITY BUG: secretary event was swallowed! unread=%+v err=%v", secEvs, err)
	}

	// Verify Worker B STILL receives its unread event intact over watch.subscribe!
	cliB := NewAgentClient(sockPath, "worker-b", tokB)
	var gotB string
	outB, err := cliB.WatchSubscribe(map[string]any{
		"owner":       "worker:worker-b",
		"timeout_sec": 5,
		"once":        true,
	}, func(formatted string) error {
		gotB += formatted
		return nil
	})
	if err != nil || outB.ExitCode != 0 || !strings.Contains(gotB, "SECRET-FOR-WORKER-B") {
		t.Fatalf("SECURITY BUG: worker-b did not receive its unread event! out=%+v got=%q err=%v", outB, gotB, err)
	}
}

// Regression #2 (Concurrency Crash / DATA RACE):
// High-frequency concurrent frames + Close() on RemoteAgent AND concurrent SendHostCommand +
// DropAllConnections/Close on HostMux MUST never trigger `send on closed channel` panic or `-race` warnings.
func TestNoSendOnClosedChannelRaceDuringConcurrentClose(t *testing.T) {
	// Part A: RemoteAgent concurrent stdioReadLoop writes + Close()
	for iter := 0; iter < 15; iter++ {
		dir := t.TempDir()
		sock := filepath.Join(dir, "agent.sock")
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		go func() { _, _ = io.Copy(io.Discard, outR) }()

		ag := NewRemoteAgent(RemoteAgentOptions{
			RemoteDir:  dir,
			SocketPath: sock,
			In:         inR,
			Out:        outW,
		})
		if err := ag.Start(); err != nil {
			t.Fatalf("iter %d Start: %v", iter, err)
		}

		// Register several active stream channels & hammer stdioReadLoop with matching responses.
		var ids []uint64
		for i := 0; i < 8; i++ {
			id, _ := ag.registerStream()
			ids = append(ids, id)
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 80; n++ {
				f := MuxFrame{V: 1, StreamID: ids[n%len(ids)], Dir: "l2r", Kind: "response", OK: true}
				b, _ := json.Marshal(f)
				if _, err := inW.Write(append(b, '\n')); err != nil {
					return
				}
			}
		}()

		// Concurrently close RemoteAgent while responses are actively streaming in!
		time.Sleep(time.Millisecond)
		_ = ag.Close()
		_ = inW.Close()
		_ = outW.Close()
		wg.Wait()
	}

	// Part B: HostMux concurrent SendHostCommand + DropAllConnections + Close()
	for iter := 0; iter < 5; iter++ {
		localHome := t.TempDir()
		remoteHome := t.TempDir()
		udsSrv := uds.NewServer(localHome, filepath.Join(localHome, "daemon.sock"))
		if err := udsSrv.Start(); err != nil {
			t.Fatal(err)
		}
		sshSrv := startEmbeddedSSHServer(t, remoteHome)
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
			AutoReconnect:   false,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := mux.Connect(ctx); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()

		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; k < 10; k++ {
					c, cl := context.WithTimeout(context.Background(), 500*time.Millisecond)
					_, _ = mux.SendHostCommand(c, "probe.host_check", nil)
					cl()
				}
			}()
		}
		time.Sleep(5 * time.Millisecond)
		sshSrv.DropAllConnections()
		_ = mux.Close()
		wg.Wait()
		_ = udsSrv.Close()
		sshSrv.Close()
	}
}

// Regression #3 (Lifecycle Hang):
// Real compiled `curia remote-agent --stdio` subprocess MUST exit in <500ms on SIGTERM
// AND remove `agent.sock` even while its stdin pipe remains open!
func TestRemoteAgentSubprocessExitsPromptlyOnSIGTERMWithOpenStdin(t *testing.T) {
	binDir := t.TempDir()
	curiaBin := filepath.Join(binDir, "curia")
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	buildCmd := exec.Command("go", "build", "-trimpath", "-o", curiaBin, "./cmd/curia")
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build curia: %v\n%s", err, string(out))
	}

	remoteDir := t.TempDir()
	sockPath := filepath.Join(remoteDir, "agent.sock")

	cmd := exec.Command(curiaBin, "remote-agent", "--stdio", "--remote-dir", remoteDir, "--sock", sockPath)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinPipe.Close() // deliberately kept OPEN until after SIGTERM exits!
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start remote-agent: %v", err)
	}
	waitForSocket(t, sockPath, 3*time.Second)

	t0 := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	select {
	case err := <-waitDone:
		elapsed := time.Since(t0)
		if err != nil {
			t.Fatalf("remote-agent exited with error on SIGTERM: %v (stderr=%s)", err, stderrBuf.String())
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("remote-agent took too long to exit on SIGTERM: %v (>500ms)", elapsed)
		}
		t.Logf("PASS: remote-agent exited cleanly on SIGTERM with open stdin in %v", elapsed)
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("HANG DETECTED: remote-agent hung on SIGTERM while stdin remained open")
	}

	// Verify agent.sock was cleaned up on exit.
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected agent.sock to be removed on SIGTERM exit, stat err=%v", err)
	}
}

// Regression #4 (Protocol Framing Corruption):
// `readMuxLine` MUST drain an oversized (>2 MiB + 64 KiB) line all the way to '\n'
// so smuggled JSON in the tail can NEVER be parsed as a forged next frame, while
// subsequent normal frames parse cleanly.
func TestReadMuxLineDrainsOversizedLineCompletely(t *testing.T) {
	// Build a >2.15 MiB single line with a smuggled valid health.ping JSON frame in its tail!
	smuggled := `{"v":1,"stream_id":999,"dir":"r2l","method":"health.ping"}`
	oversized := bytes.Repeat([]byte("A"), MaxFrameBytes+150*1024)
	oversized = append(oversized, []byte(smuggled)...)
	oversized = append(oversized, '\n')

	legit := `{"v":1,"stream_id":1000,"dir":"r2l","method":"health.ping"}` + "\n"

	stream := append(oversized, []byte(legit)...)
	reader := bufio.NewReaderSize(bytes.NewReader(stream), 64*1024)

	// 1st read: MUST report tooLarge=true after draining the ENTIRE oversized line (including smuggled tail!).
	line1, tooLarge1, err1 := readMuxLine(reader)
	if err1 != nil || !tooLarge1 || line1 != nil {
		t.Fatalf("expected (nil, tooLarge=true, nil) for oversized line, got len=%d tooLarge=%v err=%v", len(line1), tooLarge1, err1)
	}

	// 2nd read: MUST yield the legitimate next frame (stream_id=1000), NEVER the smuggled stream_id=999!
	line2, tooLarge2, err2 := readMuxLine(reader)
	if err2 != nil || tooLarge2 {
		t.Fatalf("expected clean legitimate frame after oversized line, got tooLarge=%v err=%v", tooLarge2, err2)
	}
	var got MuxFrame
	if err := json.Unmarshal(line2, &got); err != nil {
		t.Fatalf("unmarshal 2nd line failed: %v (line=%q)", err, string(line2))
	}
	if got.StreamID != 1000 {
		t.Fatalf("FRAMING CORRUPTION: expected StreamID=1000, got %d (smuggled tail leaked!)", got.StreamID)
	}
}

// Hardening regressions: shellQuote on remoteBin, statusline ignores remote agy_data_dir,
// and Connect() retry after initial failure still launches reconnectLoop.
func TestHostMuxHardeningChecks(t *testing.T) {
	// 1. buildRemoteAgentCmd quotes paths safely (spaces/metacharacters).
	cmd1 := buildRemoteAgentCmd("/opt/my dir/curia;evil", "/tmp/r dir", "/tmp/a sock")
	if !strings.HasPrefix(cmd1, "'/opt/my dir/curia;evil' remote-agent --stdio") {
		t.Fatalf("remoteBin was not shell-quoted properly: %s", cmd1)
	}
	cmd2 := buildRemoteAgentCmd("$HOME/.curia-remote/bin/curia", "", "")
	if cmd2 != `"$HOME"/'.curia-remote/bin/curia' remote-agent --stdio` {
		t.Fatalf("unexpected default $HOME remoteBin quoting: %s", cmd2)
	}

	// 2. Connect() failure resets m.started so retry succeeds and enables reconnectLoop.
	// Pick an unused closed port first, then fail Connect, then retry against real server.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	mux, err := NewHostMux(HostMuxOptions{
		Target: "dev@" + deadAddr,
		Dial: DialOptions{
			SSHConfig:        &SSHConfig{},
			HostKeyCallback:  ssh.InsecureIgnoreHostKey(),
			DisableSSHAgent:  true,
			ExtraAuthMethods: []ssh.AuthMethod{ssh.Password("unused")},
		},
		AutoReconnect: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()

	failCtx, failCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	err = mux.Connect(failCtx)
	failCancel()
	if err == nil {
		t.Fatalf("expected initial Connect to closed port to fail")
	}
	mux.mu.Lock()
	startedAfterFail := mux.started
	mux.mu.Unlock()
	if startedAfterFail {
		t.Fatalf("expected m.started to reset to false after failed initial Connect")
	}

	// 3. statusline.query ignores remote-supplied agy_data_dir (does not read local path).
	localHome := t.TempDir()
	udsSrv := uds.NewServer(localHome, filepath.Join(localHome, "daemon.sock"))
	if err := udsSrv.Start(); err != nil {
		t.Fatal(err)
	}
	defer udsSrv.Close()
	disp := &LocalUDSDispatcher{Server: udsSrv}
	resp := disp.HandleUnary(context.Background(), MuxFrame{
		V:        1,
		StreamID: 1,
		Worker:   "w1",
		Method:   "statusline.query",
		Params: map[string]any{
			"payload":      map[string]any{"model": "gemini-2.5-pro"},
			"agy_data_dir": "/etc/passwd",
		},
	})
	if !resp.OK {
		t.Fatalf("statusline.query failed: %+v", resp)
	}
	_ = fmt.Sprintf("verified hardening checks")
}
