package remote

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRemoteAgentTmuxHostCommandsSecurityAndIsolatedTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tmuxTmp, err := os.MkdirTemp("/tmp", "ct-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmp) })
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	sock := fmt.Sprintf("cr-%d", os.Getpid())
	sess := fmt.Sprintf("curia-rem-%d", os.Getpid())
	// Start an isolated tmux server in short TMUX_TMPDIR + unique -L socket so default tmux server is never touched.
	out, err := exec.Command("tmux", "-L", sock, "new-session", "-d", "-s", sess, "-n", "w-rem", "-P", "-F", "#{window_id}", "sh", "-c", "printf 'HELLO_REMOTE_TMUX\\n'; sleep 30").CombinedOutput()
	if err != nil {
		t.Fatalf("start isolated tmux session: %v (%s)", err, string(out))
	}
	winID := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		_ = exec.Command("tmux", "-L", sock, "kill-server").Run()
	})
	time.Sleep(150 * time.Millisecond)

	inR, inW := io.Pipe()
	var outBuf bytes.Buffer
	outR, outW := io.Pipe()

	ag := NewRemoteAgent(RemoteAgentOptions{
		RemoteDir:  t.TempDir(),
		SocketPath: t.TempDir() + "/a.sock",
		In:         inR,
		Out:        outW,
	})
	if err := ag.Start(); err != nil {
		t.Fatalf("RemoteAgent.Start: %v", err)
	}
	defer func() {
		_ = inW.Close()
		_ = ag.Close()
		_ = outR.Close()
		_ = outW.Close()
	}()

	dec := json.NewDecoder(outR)
	sendCmd := func(id uint64, method string, params map[string]any) MuxFrame {
		t.Helper()
		b, _ := json.Marshal(MuxFrame{
			V:        ProtocolVersion,
			StreamID: id,
			Dir:      "l2r",
			Kind:     "host_cmd",
			Method:   method,
			Params:   params,
		})
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write host_cmd: %v", err)
		}
		var resp MuxFrame
		if err := dec.Decode(&resp); err != nil {
			t.Fatalf("decode response for %s: %v", method, err)
		}
		return resp
	}
	_ = outBuf

	// 1. Valid tmux.list_windows
	r1 := sendCmd(1, "tmux.list_windows", map[string]any{"socket": sock, "session": sess})
	if !r1.OK || !strings.Contains(fmt.Sprint(r1.Payload["output"]), winID) {
		t.Fatalf("tmux.list_windows failed: %+v", r1)
	}

	// 2. Valid tmux.capture_pane
	r2 := sendCmd(2, "tmux.capture_pane", map[string]any{"socket": sock, "target": winID, "lines": 20})
	if !r2.OK || !strings.Contains(fmt.Sprint(r2.Payload["output"]), "HELLO_REMOTE_TMUX") {
		t.Fatalf("tmux.capture_pane failed: %+v", r2)
	}

	// 3. Valid tmux.send_keys
	r3 := sendCmd(3, "tmux.send_keys", map[string]any{"socket": sock, "target": winID, "keys": []string{"Enter"}})
	if !r3.OK {
		t.Fatalf("tmux.send_keys failed: %+v", r3)
	}

	// 4. Security validation: reject shell/flag injection in socket, session, target, and disallowed keys.
	if r := sendCmd(4, "tmux.list_windows", map[string]any{"socket": "../evil"}); r.OK {
		t.Fatalf("expected invalid socket rejected, got %+v", r)
	}
	if r := sendCmd(5, "tmux.list_windows", map[string]any{"session": "bad;id"}); r.OK {
		t.Fatalf("expected invalid session rejected, got %+v", r)
	}
	if r := sendCmd(6, "tmux.capture_pane", map[string]any{"target": "-evil"}); r.OK {
		t.Fatalf("expected invalid target rejected, got %+v", r)
	}
	if r := sendCmd(7, "tmux.send_keys", map[string]any{"target": winID, "keys": []string{"rm -rf /"}}); r.OK {
		t.Fatalf("expected disallowed key rejected, got %+v", r)
	}
	if r := sendCmd(8, "tmux.kill_window", map[string]any{"socket": "../evil", "target": winID}); r.OK {
		t.Fatalf("expected invalid socket rejected for tmux.kill_window, got %+v", r)
	}
	if r := sendCmd(9, "tmux.kill_window", map[string]any{"socket": sock, "target": "bad;target"}); r.OK {
		t.Fatalf("expected invalid target rejected for tmux.kill_window, got %+v", r)
	}

	// 5. Valid tmux.kill_window kills the window cleanly, and killing it again reports error (not silent OK).
	rKill := sendCmd(10, "tmux.kill_window", map[string]any{"socket": sock, "target": winID})
	if !rKill.OK || fmt.Sprint(rKill.Payload["killed"]) != winID {
		t.Fatalf("tmux.kill_window failed: %+v", rKill)
	}
	rKillAgain := sendCmd(11, "tmux.kill_window", map[string]any{"socket": sock, "target": winID})
	if rKillAgain.OK {
		t.Fatalf("expected second tmux.kill_window on gone window to return OK=false with tmux error, got %+v", rKillAgain)
	}
}

func TestRemoteAgentReadInspectorDataHostCmd(t *testing.T) {
	remoteDir := t.TempDir()
	agyDir := t.TempDir()
	t.Setenv("AGY_DATA_DIR", agyDir)

	sid := "rem-agy-conv-42"
	logDir := filepath.Join(agyDir, "brain", sid, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptLines := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-30T06:00:00Z","content":"Run build"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-30T06:00:03Z","tool_calls":[{"name":"update_steps","args":{"steps":"[{\"status\":\"done\",\"title\":\"Build binary\"},{\"status\":\"in_progress\",\"title\":\"Run tests\"}]"}}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(transcriptLines), 0o600); err != nil {
		t.Fatal(err)
	}

	wDir := filepath.Join(remoteDir, "workers", "rem-w1")
	if err := os.MkdirAll(wDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wDir, "initial.md"), []byte("# Remote Task\n\nVerify steps.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ag := NewRemoteAgent(RemoteAgentOptions{
		RemoteDir:  remoteDir,
		SocketPath: filepath.Join(t.TempDir(), "a.sock"),
		In:         inR,
		Out:        outW,
	})
	if err := ag.Start(); err != nil {
		t.Fatalf("RemoteAgent.Start: %v", err)
	}
	defer func() {
		_ = inW.Close()
		_ = ag.Close()
		_ = outR.Close()
		_ = outW.Close()
	}()

	dec := json.NewDecoder(outR)
	sendCmd := func(id uint64, params map[string]any) MuxFrame {
		t.Helper()
		b, _ := json.Marshal(MuxFrame{
			V:        ProtocolVersion,
			StreamID: id,
			Dir:      "l2r",
			Kind:     "host_cmd",
			Method:   "worker.read_inspector_data",
			Params:   params,
		})
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write host_cmd: %v", err)
		}
		var resp MuxFrame
		if err := dec.Decode(&resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return resp
	}

	// Valid request returns remote agy steps + initial.md
	r1 := sendCmd(1, map[string]any{
		"worker":       "rem-w1",
		"agent":        "agy",
		"session_id":   sid,
		"need_initial": true,
	})
	if !r1.OK || r1.Payload == nil {
		t.Fatalf("worker.read_inspector_data failed: %+v", r1)
	}
	steps, _ := r1.Payload["steps"].([]any)
	if len(steps) != 2 {
		t.Fatalf("expected 2 remote agy steps, got %+v", r1.Payload["steps"])
	}
	if !strings.Contains(fmt.Sprint(r1.Payload["initial_md"]), "# Remote Task") {
		t.Fatalf("expected remote initial_md, got %+v", r1.Payload["initial_md"])
	}

	// Security validation: reject path traversal in worker name or session_id
	if r := sendCmd(2, map[string]any{"worker": "../etc", "session_id": sid}); r.OK {
		t.Fatalf("expected invalid worker rejected, got %+v", r)
	}
	if r := sendCmd(3, map[string]any{"worker": "rem-w1", "session_id": "../../etc/passwd"}); r.OK {
		t.Fatalf("expected invalid session_id rejected, got %+v", r)
	}
}
