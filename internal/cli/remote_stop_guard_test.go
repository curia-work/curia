package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/remote"
)

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	_ = w.Close()
	os.Stdout = orig
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String()
}

func TestRemoteOfflineStopFallbackGuardAndTurnMarkerReset(t *testing.T) {
	remoteDir := t.TempDir()
	env := &remote.RemoteEnv{
		Worker:     "rem-worker-1",
		SocketPath: filepath.Join(remoteDir, "agent.sock"),
		Token:      "tok-123",
	}
	dialErr := errors.New("dial unix agent.sock: connect: no such file or directory")

	// 1st stop while bridge down and unreported -> emits agy decision=continue JSON (exit 0).
	var code1 int
	var handled1 bool
	out1 := captureStdout(t, func() {
		code1, handled1 = remoteOfflineStopFallback(env, "agent-stop", "agy", "rem-worker-1", []byte(`{"executionNum":0,"terminationReason":"NO_TOOL_CALL"}`), dialErr)
	})
	if !handled1 || code1 != 0 {
		t.Fatalf("1st offline stop expected handled=true code=0, got handled=%v code=%d", handled1, code1)
	}
	var m1 map[string]any
	if err := json.Unmarshal([]byte(out1), &m1); err != nil {
		t.Fatalf("invalid json stdout %q: %v", out1, err)
	}
	if m1["decision"] != "continue" || !strings.Contains(m1["reason"].(string), "report rem-worker-1") {
		t.Fatalf("expected continue reminder with report command, got %+v", m1)
	}

	// 2nd stop while bridge still down -> hits offline retry limit -> allows stop ({}), never loops.
	var code2 int
	var handled2 bool
	out2 := captureStdout(t, func() {
		code2, handled2 = remoteOfflineStopFallback(env, "agent-stop", "agy", "rem-worker-1", []byte(`{"executionNum":1,"continuationActive":true}`), dialErr)
	})
	if !handled2 || code2 != 0 || strings.TrimSpace(out2) != "{}" {
		t.Fatalf("2nd offline stop expected {} exit 0, got handled=%v code=%d out=%q", handled2, code2, out2)
	}

	// Turn 1: report written -> mid-turn PreInvocation (invocationNum=1) must NOT clear marker!
	markRemoteTurnReported(env.SocketPath, "rem-worker-1", "TYPE: DONE\nDID: PR opened")
	if shouldClearRemoteMarkersOnHook("agent-prompt", "agy", []byte(`{"invocationNum":1}`), &remote.MuxFrame{OK: true}) {
		t.Fatalf("mid-turn agy agent-prompt (invocationNum=1) must not clear reported marker")
	}
	// Online stop returning continue/block must NOT clear marker either.
	if shouldClearRemoteMarkersOnHook("agent-stop", "agy", []byte(`{}`), &remote.MuxFrame{OK: true, Stdout: `{"decision":"continue","reason":"report"}`}) {
		t.Fatalf("blocked stop response must not clear turn markers")
	}
	// Online stop allowing turn end ({}) MUST clear reported marker so Turn 2 offline fallback works!
	if !shouldClearRemoteMarkersOnHook("agent-stop", "agy", []byte(`{}`), &remote.MuxFrame{OK: true, Stdout: `{}`}) {
		t.Fatalf("allowed online stop must clear turn markers")
	}
	clearRemoteTurnMarkers(env.SocketPath, "rem-worker-1")

	// Turn 2: fresh turn with disconnected bridge & no new report -> MUST block once (not bypassed by Turn 1 marker!).
	var code4 int
	var handled4 bool
	out4 := captureStdout(t, func() {
		code4, handled4 = remoteOfflineStopFallback(env, "agent-stop", "agy", "rem-worker-1", []byte(`{"executionNum":0,"terminationReason":"NO_TOOL_CALL"}`), dialErr)
	})
	if !handled4 || code4 != 0 || !strings.Contains(out4, `"decision":"continue"`) {
		t.Fatalf("Turn 2 unreported offline stop must block once, got handled=%v code=%d out=%q", handled4, code4, out4)
	}

	// Fresh Turn 2 prompt (invocationNum=0) also clears stale markers.
	if !shouldClearRemoteMarkersOnHook("agent-prompt", "agy", []byte(`{"invocationNum":0}`), &remote.MuxFrame{OK: true}) {
		t.Fatalf("fresh turn agent-prompt (invocationNum=0) must clear markers")
	}
}

func TestRemoteAgentClientDialErrorDistinction(t *testing.T) {
	// Missing socket -> DialError (safe to retry).
	missingSock := filepath.Join(t.TempDir(), "missing.sock")
	cli := remote.NewAgentClient(missingSock, "rem-worker-1", "tok")
	_, err := cli.Call("report", map[string]any{"body": "TYPE: DONE"})
	if err == nil || !remote.IsDialError(err) {
		t.Fatalf("expected remote.IsDialError(err)==true for missing socket, got err=%v", err)
	}

	// Connected socket that immediately closes after receiving request -> post-send EOF (NOT DialError; must NOT retry).
	sockDir, err := os.MkdirTemp("/tmp", "cr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "a.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			buf := make([]byte, 1024)
			_, _ = c.Read(buf)
			_ = c.Close()
		}
	}()

	cli2 := remote.NewAgentClient(sockPath, "rem-worker-1", "tok")
	_, err = cli2.Call("report", map[string]any{"body": "TYPE: DONE"})
	if err == nil {
		t.Fatalf("expected EOF error from abrupt server close")
	}
	if remote.IsDialError(err) {
		t.Fatalf("post-send EOF must NOT be classified as DialError (would risk duplicate report): %v", err)
	}
}

func TestParseHostProbeBridgeSockStatus(t *testing.T) {
	base := "CURIA_USER=remoteuser\nCURIA_HOME_DIR=/home/remoteuser\nCURIA_HOME_WRITABLE=1\nCURIA_UNAME=Linux x86_64\nCURIA_TOOL=tmux\t1\t/usr/bin/tmux\ttmux 3.4\nCURIA_TOOL=git\t1\t/usr/bin/git\tgit 2.43\n"

	readyRes := parseHostProbeOutput(base+"CURIA_BRIDGE_SOCK=/home/remoteuser/.curia-remote/agent.sock\t1\t1\n", "rem", "user@remote-host", "1.2.3.4:22", "k")
	if !readyRes.OK || readyRes.BridgeSock == nil || !readyRes.BridgeSock.Ready || !readyRes.BridgeSock.Exists || !readyRes.BridgeSock.Live {
		t.Fatalf("expected ready bridge_sock, got %+v", readyRes.BridgeSock)
	}

	staleRes := parseHostProbeOutput(base+"CURIA_BRIDGE_SOCK=/home/remoteuser/.curia-remote/agent.sock\t1\t0\n", "rem", "user@remote-host", "1.2.3.4:22", "k")
	if staleRes.BridgeSock == nil || !staleRes.BridgeSock.Exists || staleRes.BridgeSock.Live || staleRes.BridgeSock.Ready {
		t.Fatalf("expected stale bridge_sock (exists=true, live=false, ready=false), got %+v", staleRes.BridgeSock)
	}

	missingRes := parseHostProbeOutput(base+"CURIA_BRIDGE_SOCK=/home/remoteuser/.curia-remote/agent.sock\t0\t0\n", "rem", "user@remote-host", "1.2.3.4:22", "k")
	if !missingRes.OK || missingRes.BridgeSock == nil || missingRes.BridgeSock.Exists || missingRes.BridgeSock.Ready {
		t.Fatalf("expected missing bridge_sock (exists=false, ready=false, OK=true), got ok=%v bs=%+v", missingRes.OK, missingRes.BridgeSock)
	}
}
