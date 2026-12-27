package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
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

func TestRemoteOfflineStopFallbackGuard(t *testing.T) {
	remoteDir := t.TempDir()
	env := &remote.RemoteEnv{
		Worker:     "al-cn-p0",
		SocketPath: filepath.Join(remoteDir, "agent.sock"),
		Token:      "tok-123",
	}
	dialErr := errors.New("dial unix agent.sock: connect: no such file or directory")

	// 1st stop while bridge down and unreported -> emits agy decision=continue JSON (exit 0).
	var code1 int
	var handled1 bool
	out1 := captureStdout(t, func() {
		code1, handled1 = remoteOfflineStopFallback(env, "agent-stop", "agy", "al-cn-p0", []byte(`{"executionNum":0,"terminationReason":"NO_TOOL_CALL"}`), dialErr)
	})
	if !handled1 || code1 != 0 {
		t.Fatalf("1st offline stop expected handled=true code=0, got handled=%v code=%d", handled1, code1)
	}
	var m1 map[string]any
	if err := json.Unmarshal([]byte(out1), &m1); err != nil {
		t.Fatalf("invalid json stdout %q: %v", out1, err)
	}
	if m1["decision"] != "continue" || !strings.Contains(m1["reason"].(string), "report al-cn-p0") {
		t.Fatalf("expected continue reminder with report command, got %+v", m1)
	}

	// 2nd stop while bridge still down -> hits offline retry limit -> allows stop ({}), never loops.
	var code2 int
	var handled2 bool
	out2 := captureStdout(t, func() {
		code2, handled2 = remoteOfflineStopFallback(env, "agent-stop", "agy", "al-cn-p0", []byte(`{"executionNum":1,"continuationActive":true}`), dialErr)
	})
	if !handled2 || code2 != 0 || strings.TrimSpace(out2) != "{}" {
		t.Fatalf("2nd offline stop expected {} exit 0, got handled=%v code=%d out=%q", handled2, code2, out2)
	}

	// After a turn-ended report was recorded locally -> offline stop passes immediately with {}.
	markRemoteTurnReported(env.SocketPath, "al-cn-p0", "TYPE: DONE\nDID: PR opened")
	var code3 int
	var handled3 bool
	out3 := captureStdout(t, func() {
		code3, handled3 = remoteOfflineStopFallback(env, "agent-stop", "agy", "al-cn-p0", []byte(`{"executionNum":0}`), dialErr)
	})
	if !handled3 || code3 != 0 || strings.TrimSpace(out3) != "{}" {
		t.Fatalf("reported worker offline stop expected {} exit 0, got handled=%v code=%d out=%q", handled3, code3, out3)
	}
}

func TestParseHostProbeBridgeSockStatus(t *testing.T) {
	base := "CURIA_USER=dev\nCURIA_HOME_DIR=/home/dev\nCURIA_HOME_WRITABLE=1\nCURIA_UNAME=Linux x86_64\nCURIA_TOOL=tmux\t1\t/usr/bin/tmux\ttmux 3.4\nCURIA_TOOL=git\t1\t/usr/bin/git\tgit 2.43\n"

	readyRes := parseHostProbeOutput(base+"CURIA_BRIDGE_SOCK=/home/dev/.curia-remote/agent.sock\t1\t1\n", "gce", "dev@gce", "1.2.3.4:22", "k")
	if !readyRes.OK || readyRes.BridgeSock == nil || !readyRes.BridgeSock.Ready || !readyRes.BridgeSock.Exists || !readyRes.BridgeSock.Live {
		t.Fatalf("expected ready bridge_sock, got %+v", readyRes.BridgeSock)
	}

	staleRes := parseHostProbeOutput(base+"CURIA_BRIDGE_SOCK=/home/dev/.curia-remote/agent.sock\t1\t0\n", "gce", "dev@gce", "1.2.3.4:22", "k")
	if staleRes.BridgeSock == nil || !staleRes.BridgeSock.Exists || staleRes.BridgeSock.Live || staleRes.BridgeSock.Ready {
		t.Fatalf("expected stale bridge_sock (exists=true, live=false, ready=false), got %+v", staleRes.BridgeSock)
	}

	missingRes := parseHostProbeOutput(base+"CURIA_BRIDGE_SOCK=/home/dev/.curia-remote/agent.sock\t0\t0\n", "gce", "dev@gce", "1.2.3.4:22", "k")
	if !missingRes.OK || missingRes.BridgeSock == nil || missingRes.BridgeSock.Exists || missingRes.BridgeSock.Ready {
		t.Fatalf("expected missing bridge_sock (exists=false, ready=false, OK=true), got ok=%v bs=%+v", missingRes.OK, missingRes.BridgeSock)
	}
}

