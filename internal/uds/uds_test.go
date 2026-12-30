package uds

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
	"github.com/curia-work/curia/internal/util"
)

func umbPublishNotice() umb.PublishOptions {
	return umb.PublishOptions{Source: "system", Target: "secretary", Kind: "notice"}
}

func TestUDSControlServerEndToEndAndPubSub0msWakeup(t *testing.T) {
	home := t.TempDir()
	// Configure en + agy secretary.
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed a worker in registry.json.
	reg := `{"focus":null,"workers":{"w1":{"status":"STARTING","agent":"agy","model":"gemini-4-neon-high","session":"conv-w1","dir":"` + home + `"}}}`
	if err := os.WriteFile(filepath.Join(home, "registry.json"), []byte(reg), 0o644); err != nil {
		t.Fatal(err)
	}

	sockPath := filepath.Join(home, "daemon.sock")
	srv := NewServer(home, sockPath)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	// Verify 0600 permissions on daemon.sock.
	st, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat sock: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket mode=%o, want 0600", perm)
	}

	client := NewClient(sockPath)

	// 1. health.ping (uptime_sec MUST be integer).
	pingResp, err := client.Call("health.ping", nil, nil)
	if err != nil {
		t.Fatalf("health.ping: %v", err)
	}
	if pingResp.OK == nil || !*pingResp.OK {
		t.Fatalf("health.ping not ok: %+v", pingResp)
	}
	pm, _ := pingResp.Result.(map[string]any)
	if pm["version"] != "v1" {
		t.Fatalf("version=%v, want v1", pm["version"])
	}
	// Verify uptime_sec encodes as integer (no fractional part).
	rawRes, _ := json.Marshal(pm["uptime_sec"])
	if strings.Contains(string(rawRes), ".") {
		t.Fatalf("uptime_sec must be integer, got %s", string(rawRes))
	}

	// 2. statusline.render (first miss, second in-memory cache hit).
	slParams := map[string]any{
		"no_color": true,
		"payload": map[string]any{
			"cycle_mode":     "auto",
			"model":          map[string]any{"id": "gemini-4-neon-high", "display_name": "Gemini 4 Neon"},
			"task_count":     1,
			"terminal_width": 120,
			"context_window": map[string]any{"used_percentage": 22},
			"cost":           map[string]any{"total_usd": 0.15},
		},
	}
	sl1, err := client.Call("statusline.render", slParams, nil)
	if err != nil {
		t.Fatalf("statusline.render 1: %v", err)
	}
	sl1Map := sl1.Result.(map[string]any)
	if !strings.Contains(sl1Map["output"].(string), "ctx 22%") {
		t.Fatalf("unexpected statusline output: %v", sl1Map["output"])
	}
	sl2, err := client.Call("statusline.render", slParams, nil)
	if err != nil {
		t.Fatalf("statusline.render 2: %v", err)
	}
	sl2Map := sl2.Result.(map[string]any)
	if hit, _ := sl2Map["cache_hit"].(bool); !hit {
		t.Fatalf("expected cache_hit=true on second statusline.render")
	}

	// 3. queue.add / notice.add / status.get
	qa, err := client.Call("queue.add", map[string]any{"text": "Test UDS queue"}, nil)
	if err != nil || qa.ExitCode != 0 {
		t.Fatalf("queue.add: %+v err=%v", qa, err)
	}
	if qa.Result.(map[string]any)["stdout"] != "#1\n" {
		t.Fatalf("queue.add stdout=%v", qa.Result)
	}
	na, err := client.Call("notice.add", map[string]any{"text": "Test UDS notice", "from": "w1"}, nil)
	if err != nil || na.ExitCode != 0 {
		t.Fatalf("notice.add: %+v err=%v", na, err)
	}
	if na.Result.(map[string]any)["stdout"] != "#2\n" {
		t.Fatalf("notice.add stdout=%v", na.Result)
	}
	stResp, err := client.Call("status.get", map[string]any{}, nil)
	if err != nil || stResp.ExitCode != 0 {
		t.Fatalf("status.get: %+v err=%v", stResp, err)
	}
	if !strings.Contains(stResp.Result.(map[string]any)["stdout"].(string), "w1") {
		t.Fatalf("status.get missing w1: %v", stResp.Result)
	}

	// 4. watch.subscribe 0ms Pub/Sub wakeup triggered by report.submit!
	watchDone := make(chan struct {
		text string
		res  *WatchResult
		err  error
	}, 1)
	go func() {
		var got string
		res, err := client.WatchSubscribe(map[string]any{
			"owner":       "secretary",
			"timeout_sec": 5,
			"once":        true,
			"conv_id":     "conv-sec-1",
		}, nil, func(formatted string) error {
			got = formatted
			return nil
		})
		watchDone <- struct {
			text string
			res  *WatchResult
			err  error
		}{got, res, err}
	}()

	// Wait briefly until server registers the active watcher.
	deadline := time.Now().Add(1 * time.Second)
	for !srv.hasWatcher("secretary") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !srv.hasWatcher("secretary") {
		t.Fatalf("watcher never registered")
	}

	// Trigger report.submit -> should wake watch.subscribe in <50ms via in-memory Pub/Sub!
	t0 := time.Now()
	repResp, err := client.Call("report.submit", map[string]any{
		"name":    "w1",
		"body":    "TYPE: DONE\nDID: Built UDS Pub/Sub\nRESULT: Green\n",
		"conv_id": "conv-w1",
	}, nil)
	if err != nil || repResp.ExitCode != 0 {
		t.Fatalf("report.submit: %+v err=%v", repResp, err)
	}

	select {
	case got := <-watchDone:
		elapsed := time.Since(t0)
		if got.err != nil {
			t.Fatalf("watch error: %v", got.err)
		}
		if got.res.Reason != "delivered" || got.res.ExitCode != 0 {
			t.Fatalf("watch result=%+v", got.res)
		}
		if !strings.Contains(got.text, "Built UDS Pub/Sub") {
			t.Fatalf("watch text missing payload: %q", got.text)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("0ms Pub/Sub wakeup too slow: %v", elapsed)
		}
		t.Logf("UDS Pub/Sub report->watch wakeup latency: %v", elapsed)
	case <-time.After(2 * time.Second):
		t.Fatalf("watch.subscribe did not wake up on report.submit")
	}
}

func TestWatcherDisconnectReleasesLockImmediately(t *testing.T) {
	home := t.TempDir()
	sockPath := filepath.Join(home, "daemon.sock")
	srv := NewServer(home, sockPath)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	// Client 1 opens raw UDS connection, subscribes, reads "ready", then abruptly closes!
	c1, err := net.DialTimeout("unix", sockPath, time.Second)
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	subReq := `{"v":1,"id":"w1","method":"watch.subscribe","params":{"owner":"secretary","timeout_sec":60,"once":true,"conv_id":"conv-1"}}` + "\n"
	if _, err := c1.Write([]byte(subReq)); err != nil {
		t.Fatalf("write c1: %v", err)
	}
	r1 := bufio.NewReader(c1)
	line1, err := r1.ReadString('\n')
	if err != nil || !strings.Contains(line1, `"held_by_other":false`) {
		t.Fatalf("c1 ready frame unexpected: %q err=%v", line1, err)
	}
	// Abruptly disconnect Client 1.
	_ = c1.Close()

	// Within 200ms, Client 2 MUST be able to subscribe and acquire the lock!
	deadline := time.Now().Add(200 * time.Millisecond)
	for srv.hasWatcher("secretary") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if srv.hasWatcher("secretary") {
		t.Fatalf("zombie watcher was not released within 200ms after client disconnect")
	}

	c2, err := net.DialTimeout("unix", sockPath, time.Second)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer c2.Close()
	subReq2 := `{"v":1,"id":"w2","method":"watch.subscribe","params":{"owner":"secretary","timeout_sec":2,"once":true,"conv_id":"conv-1"}}` + "\n"
	if _, err := c2.Write([]byte(subReq2)); err != nil {
		t.Fatalf("write c2: %v", err)
	}
	r2 := bufio.NewReader(c2)
	line2, err := r2.ReadString('\n')
	if err != nil || !strings.Contains(line2, `"held_by_other":false`) {
		t.Fatalf("c2 failed to acquire watcher lock after c1 disconnect: %q err=%v", line2, err)
	}
}

func TestServerCloseUnblocksIdleConnections(t *testing.T) {
	home := t.TempDir()
	sockPath := filepath.Join(home, "daemon.sock")
	srv := NewServer(home, sockPath)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Open an idle unary connection that never sends a request (would otherwise block for UnaryReadTimeout=10s).
	idleConn, err := net.DialTimeout("unix", sockPath, time.Second)
	if err != nil {
		t.Fatalf("dial idle: %v", err)
	}
	defer idleConn.Close()
	time.Sleep(20 * time.Millisecond)

	t0 := time.Now()
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(t0); elapsed > 200*time.Millisecond {
		t.Fatalf("Server.Close() blocked on idle connection: %v", elapsed)
	}
}

func TestWatchSubscribeRespectsEventsHold(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(home, "daemon.sock")
	srv := NewServer(home, sockPath)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	// Seed an unread event AND hold delivery for 300ms via events-hold.json.
	st, err := srv.Service.UMB()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Publish("HELD_EVENT_PAYLOAD", umbPublishNotice()); err != nil {
		t.Fatal(err)
	}
	holdUntil := float64(time.Now().Add(300*time.Millisecond).UnixNano()) / 1e9
	if err := os.WriteFile(filepath.Join(home, "events-hold.json"), []byte(fmt.Sprintf(`{"quiet_until": %.6f}`, holdUntil)), 0o644); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now()
	var got string
	res, err := NewClient(sockPath).WatchSubscribe(map[string]any{
		"owner":       "secretary",
		"timeout_sec": 3,
		"once":        true,
	}, nil, func(formatted string) error {
		got = formatted
		return nil
	})
	elapsed := time.Since(t0)
	if err != nil || res.Reason != "delivered" {
		t.Fatalf("WatchSubscribe: res=%+v err=%v", res, err)
	}
	if !strings.Contains(got, "HELD_EVENT_PAYLOAD") {
		t.Fatalf("unexpected payload: %q", got)
	}
	if elapsed < 250*time.Millisecond {
		t.Fatalf("delivered too early (ignored events-hold.json): %v", elapsed)
	}
}

func TestServerRefusesToOverwriteRegularFileOrSymlink(t *testing.T) {
	home := t.TempDir()
	regPath := filepath.Join(home, "not-a-socket")
	if err := os.WriteFile(regPath, []byte("DO_NOT_DELETE"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(home, regPath)
	if err := srv.Start(); err == nil {
		_ = srv.Close()
		t.Fatalf("expected Start() to refuse regular file at socket path")
	}
	b, err := os.ReadFile(regPath)
	if err != nil || string(b) != "DO_NOT_DELETE" {
		t.Fatalf("regular file was deleted or modified: err=%v content=%q", err, string(b))
	}

	// Symlink must also be refused and left untouched.
	linkPath := filepath.Join(home, "link-sock")
	if err := os.Symlink(regPath, linkPath); err != nil {
		t.Fatal(err)
	}
	srv2 := NewServer(home, linkPath)
	if err := srv2.Start(); err == nil {
		_ = srv2.Close()
		t.Fatalf("expected Start() to refuse symlink at socket path")
	}
	if _, err := os.Lstat(linkPath); err != nil {
		t.Fatalf("symlink was deleted: %v", err)
	}
}

func TestGuardrailsAndNativeHookSemantics(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","secretary_agent":"claude","secretary_name":"secretary"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := `{
  "focus": null,
  "workers": {
    "cw1": {"status": "WAITING_PERMISSION", "status_before": "PROGRESS", "agent": "claude", "model": "claude-opus-4-6", "dir": "` + home + `"},
    "dw1": {"status": "STARTING", "agent": "agy", "model": "gemini-4-neon-high", "delegated_by": "boss", "dir": "` + home + `"},
    "bw1": {"status": "PROGRESS", "agent": "claude", "model": "claude-opus-4-6", "budget_usd": 10.0, "dir": "` + home + `"}
  }
}`
	if err := os.WriteFile(filepath.Join(home, "registry.json"), []byte(reg), 0o644); err != nil {
		t.Fatal(err)
	}

	svc := NewService(home)
	defer svc.Close()

	// 1. Claude secretary rejects Claude worker terminal report (must use SendMessage).
	_, errCode, errMsg, code := svc.ReportSubmit("cw1", "TYPE: DONE\nDID: x\n", "")
	if errCode == "" || code == 0 || !strings.Contains(errMsg, "SendMessage") {
		t.Fatalf("expected SendMessage guardrail for Claude worker DONE, got code=%d err=%q", code, errMsg)
	}

	// 2. Claude secretary rejects `curia send` to Claude worker.
	_, errCode, errMsg, code = svc.SendMessage("cw1", "hello", false)
	if errCode == "" || code == 0 || !strings.Contains(errMsg, "SendMessage") {
		t.Fatalf("expected SendMessage guardrail for Claude send, got code=%d err=%q", code, errMsg)
	}

	// 3. Delegated worker FAILED sends delegation receipt alert when secretary is alive (via watch.pid).
	restoreMatcher := SetSecretaryPIDMatcherForTest(func(pid int, _ ...string) bool { return util.PIDAlive(pid) })
	defer restoreMatcher()
	if err := os.WriteFile(filepath.Join(home, "watch.pid"), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errCode, errMsg, code = svc.ReportSubmit("dw1", "TYPE: FAILED\nISSUE: build exploded\n", "")
	if errCode != "" || code != 0 {
		t.Fatalf("delegated FAILED report failed: %s %s", errCode, errMsg)
	}
	alertFiles, _ := os.ReadDir(filepath.Join(home, "alerts"))
	if len(alertFiles) == 0 {
		t.Fatalf("expected delegation receipt alert file for delegated worker FAILED")
	}
	alertBody, _ := os.ReadFile(filepath.Join(home, "alerts", alertFiles[0].Name()))
	if !strings.Contains(string(alertBody), "[delegation receipt]") || !strings.Contains(string(alertBody), "build exploded") {
		t.Fatalf("unexpected delegation receipt alert: %q", string(alertBody))
	}

	// 4. worker-permission-done runs BOTH permission_answered (with log) AND back_at_work (when after-report=="idle").
	wDir := filepath.Join(home, "workers", "cw1")
	_ = os.MkdirAll(wDir, 0o755)
	_ = os.WriteFile(filepath.Join(wDir, "waiting-permission"), []byte(`{"token":"1"}`), 0o644)
	if _, handled, _ := svc.HookInvoke("worker-permission-done", "cw1", map[string]any{"tool_name": "Bash"}); !handled {
		t.Fatalf("expected worker-permission-done to be handled natively")
	}
	w, _ := svc.Registry.Lookup("cw1", false)
	if w.String("status") != "PROGRESS" {
		t.Fatalf("expected cw1 status restored to PROGRESS, got %q", w.String("status"))
	}
	logBytes, _ := os.ReadFile(filepath.Join(wDir, "log.md"))
	if !strings.Contains(string(logBytes), "permission") {
		t.Fatalf("expected permission answered log entry, got: %q", string(logBytes))
	}

	// Now simulate DONE + after-report="idle" -> back_at_work transitions DONE -> PROGRESS + logs resumed.
	_ = svc.Registry.Update(func(r *registry.Registry) error {
		r.Workers["cw1"]["status"] = "DONE"
		r.Workers["cw1"]["last_summary"] = "finished task 1"
		return nil
	})
	_ = os.WriteFile(filepath.Join(wDir, "after-report"), []byte("idle"), 0o644)
	_, handled, _ := svc.HookInvoke("worker-permission-done", "cw1", map[string]any{"tool_name": "Bash"})
	if !handled {
		t.Fatalf("expected worker-permission-done handled")
	}
	w, _ = svc.Registry.Lookup("cw1", false)
	if w.String("status") != "PROGRESS" {
		t.Fatalf("expected back_at_work to transition DONE->PROGRESS, got %q", w.String("status"))
	}
	logBytes, _ = os.ReadFile(filepath.Join(wDir, "log.md"))
	if !strings.Contains(string(logBytes), "resumed") {
		t.Fatalf("expected resumed log entry from back_at_work, got: %q", string(logBytes))
	}

	// 5. worker-budget with per-worker budget_usd now runs natively via hooks.Engine (zero Python fallback).
	if _, handled, code := svc.HookInvoke("worker-budget", "bw1", map[string]any{"tool_name": "Bash"}); !handled || code != 0 {
		t.Fatalf("worker-budget with per-worker budget_usd should be handled natively by hooks.Engine, got handled=%v code=%d", handled, code)
	}

	// 6. worker-session-start with source=="compact" now runs natively via hooks.Engine and returns recovery context.
	if res, handled, code := svc.HookInvoke("worker-session-start", "cw1", map[string]any{"session_id": "s1", "source": "compact"}); !handled || code != 0 || !strings.Contains(asStrAny(res["stdout"]), "cw1") {
		t.Fatalf("worker-session-start compact should be handled natively by hooks.Engine, got handled=%v code=%d res=%+v", handled, code, res)
	}

	// 7. secretary-answered runs natively via hooks.Engine (guarded by foreign pane -> safe no-op exit 0).
	if _, handled, code := svc.HookInvoke("secretary-answered", "", nil); !handled || code != 0 {
		t.Fatalf("secretary-answered should be handled natively by hooks.Engine, got handled=%v code=%d", handled, code)
	}

	// 8. Unknown hook event returns handled=false.
	if _, handled, _ := svc.HookInvoke("nonexistent-hook", "", nil); handled {
		t.Fatalf("unknown hook event must return handled=false")
	}
}

func TestStartingToProgressHookWatchAndStatusConvergence(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := `{
  "focus": null,
  "workers": {
    "rem-agy": {"status": "STARTING", "agent": "agy", "model": "gemini-4-neon-high", "host": "dev@gce", "dir": "/srv/repo"},
    "rem-watch": {"status": "STARTING", "agent": "agy", "model": "gemini-4-neon-high", "host": "dev@gce", "session": "conv-watch", "dir": "/srv/repo"},
    "cw-start": {"status": "STARTING", "agent": "claude", "model": "claude-opus-4-6", "dir": "` + home + `"},
    "busy-only": {"status": "STARTING", "agent": "agy", "model": "gemini-4-neon-high", "dir": "` + home + `"},
    "fresh-empty": {"status": "STARTING", "agent": "agy", "model": "gemini-4-neon-high", "dir": "` + home + `"},
    "done-w": {"status": "DONE", "agent": "agy", "model": "gemini-4-neon-high", "session": "conv-done", "dir": "` + home + `"},
    "wait-w": {"status": "WAITING", "agent": "agy", "model": "gemini-4-neon-high", "session": "conv-wait", "dir": "` + home + `"}
  }
}`
	if err := os.WriteFile(filepath.Join(home, "registry.json"), []byte(reg), 0o644); err != nil {
		t.Fatal(err)
	}

	sockPath := filepath.Join(home, "daemon.sock")
	srv := NewServer(home, sockPath)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()
	svc := srv.Service

	// 1. agent-start records session and preserves STARTING.
	if _, handled, _ := svc.HookInvoke("agent-start", "rem-agy", map[string]any{"conversationId": "conv-gce-1"}); !handled {
		t.Fatalf("expected agent-start handled")
	}
	w, _ := svc.Registry.Lookup("rem-agy", false)
	if w.String("status") != "STARTING" || w.String("session") != "conv-gce-1" {
		t.Fatalf("unexpected rem-agy after agent-start: status=%q session=%q", w.String("status"), w.String("session"))
	}

	// 2. Subagent agent-prompt must NOT transition root worker or write root busy.
	if _, handled, _ := svc.HookInvoke("agent-prompt", "rem-agy", map[string]any{
		"conversationId":     "conv-sub-99",
		"rootConversationId": "conv-gce-1",
	}); !handled {
		t.Fatalf("expected subagent agent-prompt handled")
	}
	w, _ = svc.Registry.Lookup("rem-agy", false)
	if w.String("status") != "STARTING" {
		t.Fatalf("subagent prompt must not flip STARTING, got %q", w.String("status"))
	}
	if _, err := os.Stat(filepath.Join(home, "workers", "rem-agy", "busy")); !os.IsNotExist(err) {
		t.Fatalf("subagent prompt must not write busy marker")
	}

	// 3. Root agent-prompt immediately transitions STARTING -> PROGRESS and writes busy.
	if _, handled, _ := svc.HookInvoke("agent-prompt", "rem-agy", map[string]any{"conversationId": "conv-gce-1"}); !handled {
		t.Fatalf("expected root agent-prompt handled")
	}
	w, _ = svc.Registry.Lookup("rem-agy", false)
	if w.String("status") != "PROGRESS" {
		t.Fatalf("expected rem-agy STARTING -> PROGRESS, got %q", w.String("status"))
	}
	if _, err := os.Stat(filepath.Join(home, "workers", "rem-agy", "busy")); err != nil {
		t.Fatalf("expected busy marker after agent-prompt: %v", err)
	}

	// 4. Claude worker-permission-done transitions STARTING -> PROGRESS on non-SendMessage tool call and clears starting marker.
	cwDir := filepath.Join(home, "workers", "cw-start")
	_ = os.MkdirAll(cwDir, 0o755)
	_ = os.WriteFile(filepath.Join(cwDir, "starting"), []byte("1"), 0o644)
	_, _, _ = svc.HookInvoke("worker-permission-done", "cw-start", map[string]any{"tool_name": "SendMessage"})
	w, _ = svc.Registry.Lookup("cw-start", false)
	if w.String("status") != "STARTING" {
		t.Fatalf("SendMessage must not transition STARTING, got %q", w.String("status"))
	}
	_, _, _ = svc.HookInvoke("worker-permission-done", "cw-start", map[string]any{"tool_name": "Bash"})
	w, _ = svc.Registry.Lookup("cw-start", false)
	if w.String("status") != "PROGRESS" {
		t.Fatalf("expected cw-start STARTING -> PROGRESS, got %q", w.String("status"))
	}
	if _, err := os.Stat(filepath.Join(cwDir, "starting")); !os.IsNotExist(err) {
		t.Fatalf("expected starting marker removed")
	}

	// 5. Terminal (DONE) and WAITING statuses are never clobbered by agent-prompt.
	_, _, _ = svc.HookInvoke("agent-prompt", "done-w", map[string]any{"conversationId": "conv-done"})
	_, _, _ = svc.HookInvoke("agent-prompt", "wait-w", map[string]any{"conversationId": "conv-wait"})
	if wd, _ := svc.Registry.Lookup("done-w", false); wd.String("status") != "DONE" {
		t.Fatalf("DONE clobbered to %q", wd.String("status"))
	}
	if ww, _ := svc.Registry.Lookup("wait-w", false); ww.String("status") != "WAITING" {
		t.Fatalf("WAITING clobbered to %q", ww.String("status"))
	}

	// 6. Worker watch.subscribe transitions STARTING -> PROGRESS without clobbering DONE.
	_, _ = NewClient(sockPath).WatchSubscribe(map[string]any{
		"owner":       "worker:rem-watch",
		"conv_id":     "conv-watch",
		"timeout_sec": 1,
		"once":        true,
	}, nil, nil)
	if wr, _ := svc.Registry.Lookup("rem-watch", false); wr.String("status") != "PROGRESS" {
		t.Fatalf("expected watch.subscribe to transition rem-watch STARTING -> PROGRESS, got %q", wr.String("status"))
	}
	_, _ = NewClient(sockPath).WatchSubscribe(map[string]any{
		"owner":       "worker:done-w",
		"conv_id":     "conv-done",
		"timeout_sec": 1,
		"once":        true,
	}, nil, nil)
	if wd, _ := svc.Registry.Lookup("done-w", false); wd.String("status") != "DONE" {
		t.Fatalf("watch.subscribe clobbered DONE to %q", wd.String("status"))
	}

	// 7. Status query displays PROGRESS for STARTING worker with busy marker, and keeps STARTING for fresh-empty.
	busyDir := filepath.Join(home, "workers", "busy-only")
	_ = os.MkdirAll(busyDir, 0o755)
	_ = os.WriteFile(filepath.Join(busyDir, "busy"), []byte("now"), 0o644)
	res, errMsg, code := svc.Status(StatusQueryOptions{ActiveOnly: true})
	if errMsg != "" || code != 0 {
		t.Fatalf("Status failed: code=%d err=%q", code, errMsg)
	}
	snap := res["snapshot"].(map[string]any)
	byName := map[string]string{}
	for _, raw := range snap["workers"].([]map[string]any) {
		byName[raw["name"].(string)] = raw["status"].(string)
	}
	if byName["busy-only"] != "PROGRESS" {
		t.Fatalf("expected busy-only status=PROGRESS, got %q", byName["busy-only"])
	}
	if byName["fresh-empty"] != "STARTING" {
		t.Fatalf("expected fresh-empty status=STARTING, got %q", byName["fresh-empty"])
	}
}

func TestAgentPromptSameTurnAfterReportPreservesTerminalAndWaiting(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := `{
  "focus": null,
  "workers": {
    "w-need": {"status": "PROGRESS", "agent": "agy", "model": "gemini-4-neon-high", "session": "conv-need", "dir": "` + home + `"},
    "w-done": {"status": "PROGRESS", "agent": "agy", "model": "gemini-4-neon-high", "session": "conv-done", "dir": "` + home + `"},
    "w-wait": {"status": "PROGRESS", "agent": "agy", "model": "gemini-4-neon-high", "session": "conv-wait", "dir": "` + home + `"}
  }
}`
	if err := os.WriteFile(filepath.Join(home, "registry.json"), []byte(reg), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := NewService(home)

	// Start turn (invocationNum=0) so busy marker exists.
	for name, sid := range map[string]string{"w-need": "conv-need", "w-done": "conv-done", "w-wait": "conv-wait"} {
		_, handled, _ := svc.HookInvoke("agent-prompt", name, map[string]any{
			"conversationId": sid,
			"invocationNum":  float64(0),
		})
		if !handled {
			t.Fatalf("agent-prompt not handled for %s", name)
		}
	}

	// Submit NEED_DECISION, DONE, and WAITING reports (each writes after-report = "reported").
	if _, _, errMsg, code := svc.ReportSubmit("w-need", "TYPE: NEED_DECISION\nDID: analyzed options\nASK: choose A or B?\n", "conv-need"); code != 0 {
		t.Fatalf("ReportSubmit w-need failed: %s", errMsg)
	}
	if _, _, errMsg, code := svc.ReportSubmit("w-done", "TYPE: DONE\nDID: fixed the race condition\nRESULT: all tests pass\n", "conv-done"); code != 0 {
		t.Fatalf("ReportSubmit w-done failed: %s", errMsg)
	}
	if _, _, errMsg, code := svc.ReportSubmit("w-wait", "TYPE: WAITING\nDID: waiting on CI run #42\n", "conv-wait"); code != 0 {
		t.Fatalf("ReportSubmit w-wait failed: %s", errMsg)
	}

	// Same-turn subsequent PreInvocation (invocationNum=2 and invocationNum=1 while busy) must NOT call backAtWork.
	for _, tc := range []struct {
		name        string
		sid         string
		wantStatus  string
		wantAsk     string
		wantSummary string
	}{
		{"w-need", "conv-need", "NEED_DECISION", "choose A or B?", "analyzed options"},
		{"w-done", "conv-done", "DONE", "", "fixed the race condition"},
		{"w-wait", "conv-wait", "WAITING", "", "waiting on CI run #42"},
	} {
		for _, inv := range []float64{1, 2} {
			_, handled, _ := svc.HookInvoke("agent-prompt", tc.name, map[string]any{
				"conversationId": tc.sid,
				"invocationNum":  inv,
			})
			if !handled {
				t.Fatalf("agent-prompt not handled for %s inv=%v", tc.name, inv)
			}
			w, _ := svc.Registry.Lookup(tc.name, false)
			if w.String("status") != tc.wantStatus {
				t.Fatalf("%s inv=%v clobbered status to %q (want %q)", tc.name, inv, w.String("status"), tc.wantStatus)
			}
			if w.String("pending_ask") != tc.wantAsk {
				t.Fatalf("%s inv=%v clobbered pending_ask to %q (want %q)", tc.name, inv, w.String("pending_ask"), tc.wantAsk)
			}
			if w.String("last_summary") != tc.wantSummary {
				t.Fatalf("%s inv=%v clobbered last_summary to %q (want %q)", tc.name, inv, w.String("last_summary"), tc.wantSummary)
			}
		}
	}

	// Once the turn stops (agent-stop removes busy & marks after-report idle) and a new turn starts
	// (invocationNum=0), backAtWork transitions NEED_DECISION back to PROGRESS.
	_, _, _ = svc.HookInvoke("agent-stop", "w-need", map[string]any{"conversationId": "conv-need"})
	_, _, _ = svc.HookInvoke("agent-prompt", "w-need", map[string]any{
		"conversationId": "conv-need",
		"invocationNum":  float64(0),
	})
	if w, _ := svc.Registry.Lookup("w-need", false); w.String("status") != "PROGRESS" {
		t.Fatalf("expected new turn after agent-stop to resume w-need -> PROGRESS, got %q", w.String("status"))
	}
}

func TestWatchSubscribeRequiresConvIDAndAgyAgentAndSubagentStartGuard(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := `{
  "focus": null,
  "workers": {
    "agy-nosid": {"status": "STARTING", "agent": "agy", "model": "gemini-4-neon-high", "dir": "` + home + `"},
    "claude-start": {"status": "STARTING", "agent": "claude", "model": "claude-opus-4-6", "dir": "` + home + `"},
    "agy-root": {"status": "STARTING", "agent": "agy", "model": "gemini-4-neon-high", "session": "conv-root", "dir": "` + home + `"},
    "done-mark": {"status": "DONE", "agent": "claude", "model": "claude-opus-4-6", "dir": "` + home + `"}
  }
}`
	if err := os.WriteFile(filepath.Join(home, "registry.json"), []byte(reg), 0o644); err != nil {
		t.Fatal(err)
	}

	sockPath := filepath.Join(home, "daemon.sock")
	srv := NewServer(home, sockPath)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()
	svc := srv.Service

	// 1. WatchSubscribe with empty conv_id must NOT promote STARTING agy worker even when session is empty.
	_, _ = NewClient(sockPath).WatchSubscribe(map[string]any{
		"owner":       "worker:agy-nosid",
		"conv_id":     "",
		"timeout_sec": 1,
		"once":        true,
	}, nil, nil)
	if w, _ := svc.Registry.Lookup("agy-nosid", false); w.String("status") != "STARTING" {
		t.Fatalf("empty conv_id watch.subscribe must not promote agy-nosid, got %q", w.String("status"))
	}

	// Also verify in-process SubscribeWatch with empty conv_id does not promote.
	_, _ = srv.SubscribeWatch(nil, Request{
		Params: map[string]any{
			"owner":       "worker:agy-nosid",
			"conv_id":     "",
			"timeout_sec": 1,
			"once":        true,
		},
	}, WatchStreamCallbacks{})
	if w, _ := svc.Registry.Lookup("agy-nosid", false); w.String("status") != "STARTING" {
		t.Fatalf("empty conv_id SubscribeWatch must not promote agy-nosid, got %q", w.String("status"))
	}

	// 2. WatchSubscribe on non-agy worker (claude) must NOT promote even with non-empty conv_id.
	_, _ = NewClient(sockPath).WatchSubscribe(map[string]any{
		"owner":       "worker:claude-start",
		"conv_id":     "conv-claude-1",
		"timeout_sec": 1,
		"once":        true,
	}, nil, nil)
	if w, _ := svc.Registry.Lookup("claude-start", false); w.String("status") != "STARTING" {
		t.Fatalf("non-agy worker watch.subscribe must not promote claude-start, got %q", w.String("status"))
	}

	// 3. WatchSubscribe with non-empty conv_id on agy worker with empty session DOES promote and backfill session.
	_, _ = NewClient(sockPath).WatchSubscribe(map[string]any{
		"owner":       "worker:agy-nosid",
		"conv_id":     "conv-real-1",
		"timeout_sec": 1,
		"once":        true,
	}, nil, nil)
	if w, _ := svc.Registry.Lookup("agy-nosid", false); w.String("status") != "PROGRESS" || w.String("session") != "conv-real-1" {
		t.Fatalf("expected agy-nosid -> PROGRESS with session=conv-real-1, got status=%q session=%q", w.String("status"), w.String("session"))
	}

	// 4. agent-start from agy subagent must NOT overwrite root worker's session.
	_, handled, _ := svc.HookInvoke("agent-start", "agy-root", map[string]any{
		"conversationId":     "conv-sub-1",
		"rootConversationId": "conv-root",
	})
	if !handled {
		t.Fatalf("expected subagent agent-start handled")
	}
	if w, _ := svc.Registry.Lookup("agy-root", false); w.String("session") != "conv-root" {
		t.Fatalf("subagent agent-start overwrote root session to %q", w.String("session"))
	}
	// Root worker's subsequent agent-prompt still matches conv-root and transitions STARTING -> PROGRESS.
	_, _, _ = svc.HookInvoke("agent-prompt", "agy-root", map[string]any{
		"conversationId": "conv-root",
		"invocationNum":  float64(0),
	})
	if w, _ := svc.Registry.Lookup("agy-root", false); w.String("status") != "PROGRESS" {
		t.Fatalf("root agent-prompt after subagent agent-start failed to transition, got %q", w.String("status"))
	}

	// 5. Genuine new root session agent-start (no differing rootConversationId) IS allowed to update session.
	_, _, _ = svc.HookInvoke("agent-start", "agy-root", map[string]any{
		"conversationId": "conv-root-v2",
	})
	if w, _ := svc.Registry.Lookup("agy-root", false); w.String("session") != "conv-root-v2" {
		t.Fatalf("genuine root agent-start should update session to conv-root-v2, got %q", w.String("session"))
	}

	// 6. MarkWorkerStarted must NOT unlink starting marker when worker is not STARTING.
	doneMarkDir := filepath.Join(home, "workers", "done-mark")
	_ = os.MkdirAll(doneMarkDir, 0o755)
	startMarker := filepath.Join(doneMarkDir, "starting")
	_ = os.WriteFile(startMarker, []byte("1"), 0o644)
	svc.MarkWorkerStarted("done-mark", "")
	if _, err := os.Stat(startMarker); err != nil {
		t.Fatalf("MarkWorkerStarted should not remove starting marker when worker is not STARTING: %v", err)
	}
}

func TestUDSNewHookEngineFiltersDaemonEnv(t *testing.T) {
	home := t.TempDir()
	svc := NewService(home)
	defer svc.Close()

	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "daemon-own-conv")
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", "daemon-root-conv")
	t.Setenv("CURIA_TOKEN", "daemon-token")
	t.Setenv("CURIA_DELAY", "42")

	eng := svc.newHookEngine("w1")
	for _, k := range []string{"ANTIGRAVITY_CONVERSATION_ID", "ANTIGRAVITY_ROOT_CONVERSATION_ID", "CURIA_TOKEN", "CURIA_DELAY"} {
		if v, ok := eng.EnvLookupFn(k); ok || v != "" {
			t.Fatalf("expected daemon env %s filtered out, got (%q, %v)", k, v, ok)
		}
	}
	if v, ok := eng.EnvLookupFn("CURIA_WORKER"); !ok || v != "w1" {
		t.Fatalf("expected CURIA_WORKER=w1, got (%q, %v)", v, ok)
	}
}

func TestUDSWatchDesktopUserMessageAskQuestionE2E(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh","secretary_agent":"agy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "user-seen.date"), []byte(time.Now().Format("2006-01-02")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "secretary-prompt.md"), []byte("# RULES"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, hooks.AskToldFile), []byte(time.Now().Format(time.RFC3339)), 0o644); err != nil {
		t.Fatal(err)
	}

	sockPath := filepath.Join(home, "daemon.sock")
	srv := NewServer(home, sockPath)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	st, err := srv.Service.UMB()
	if err != nil {
		t.Fatalf("UMB: %v", err)
	}

	conv := "conv-e2e-desktop"
	client := NewClient(sockPath)
	eng := hooks.NewEngine(home)
	eng.SleepFn = func(time.Duration) {}
	eng.InSecretaryPaneFn = func(string) bool { return true }
	eng.EnsureReminderCheckFn = func() string { return "" }
	eng.EnvLookupFn = func(k string) (string, bool) {
		if k == "CURIA_SECRETARY" {
			return "1", true
		}
		return "", false
	}
	eng.AgyUserTurnFn = func(data, st map[string]any) (bool, map[string]any) { return false, map[string]any{} }

	invoke := func(ev string, payload map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(payload)
		res := eng.Invoke(ev, "", func() []byte { return b })
		var out map[string]any
		_ = json.Unmarshal([]byte(res.Stdout), &out)
		return out
	}

	// 1) Desktop user sends message -> UDS watch.subscribe + watch.ack consumes it.
	if _, _, err := st.Publish("请用选择框问我选哪个方案", umb.PublishOptions{
		Source:     "user:workbench",
		Target:     "secretary",
		Kind:       "user_message",
		WakePolicy: "immediate",
		Ring:       true,
	}); err != nil {
		t.Fatalf("Publish desktop msg: %v", err)
	}

	var gotText string
	wRes, err := client.WatchSubscribe(map[string]any{
		"owner":       "secretary",
		"timeout_sec": 3,
		"once":        true,
		"conv_id":     conv,
	}, &RequestContext{ConvID: conv, Secretary: true}, func(formatted string) error {
		gotText = formatted
		return nil
	})
	if err != nil || wRes == nil || wRes.Reason != "delivered" {
		t.Fatalf("WatchSubscribe desktop msg: res=%+v err=%v", wRes, err)
	}
	if !strings.Contains(gotText, "用户从桌面端发来的消息") {
		t.Fatalf("unexpected desktop watch output: %q", gotText)
	}

	// 2) PreInvocation + PreToolUse(ask_question) MUST allow!
	invoke("agy-secretary-prompt", map[string]any{
		"conversationId": conv, "rootConversationId": conv,
		"invocationNum": 0, "initialNumSteps": 1, "lastUserInput": "",
	})
	ask1 := invoke("agy-secretary-ask", map[string]any{
		"conversationId": conv, "rootConversationId": conv,
		"toolCall": map[string]any{"name": "ask_question", "args": map[string]any{"question": "A 还是 B？"}},
	})
	if ask1["decision"] != "allow" {
		t.Fatalf("expected ask_question allow after UDS watch desktop user msg, got %+v", ask1)
	}

	// 3) Turn ends -> Stop clears UserTurnFile and acks the UMB event.
	eng.WatcherArmedFn = func(string, string) bool { return true }
	invoke("agy-secretary-stop", map[string]any{
		"conversationId": conv, "rootConversationId": conv,
		"terminationReason": "NO_TOOL_CALL",
	})

	// 4) Next turn woken solely by worker report via UDS watch -> PreToolUse(ask_question) MUST deny!
	if _, _, err := st.Publish("worker w1 TYPE: NEED_DECISION\nASK: 合并吗？", umb.PublishOptions{
		Source:     "worker:w1",
		Target:     "secretary",
		Kind:       "notice",
		WakePolicy: "immediate",
		Ring:       true,
	}); err != nil {
		t.Fatalf("Publish worker report: %v", err)
	}
	wRes2, err := client.WatchSubscribe(map[string]any{
		"owner":       "secretary",
		"timeout_sec": 3,
		"once":        true,
		"conv_id":     conv,
	}, &RequestContext{ConvID: conv, Secretary: true}, func(string) error { return nil })
	if err != nil || wRes2 == nil || wRes2.Reason != "delivered" {
		t.Fatalf("WatchSubscribe worker report: res=%+v err=%v", wRes2, err)
	}

	eng.WatcherArmedFn = func(string, string) bool { return false }
	invoke("agy-secretary-prompt", map[string]any{
		"conversationId": conv, "rootConversationId": conv,
		"invocationNum": 0, "initialNumSteps": 5, "lastUserInput": "",
	})
	ask2 := invoke("agy-secretary-ask", map[string]any{
		"conversationId": conv, "rootConversationId": conv,
		"toolCall": map[string]any{"name": "ask_question", "args": map[string]any{"question": "合并吗？"}},
	})
	if ask2["decision"] != "deny" {
		t.Fatalf("expected ask_question deny on subsequent worker-report turn, got %+v", ask2)
	}
}
