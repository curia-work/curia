package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/uds"
	"golang.org/x/sys/unix"
)

func getSecretarySessionItem(t *testing.T, d *Daemon) map[string]any {
	t.Helper()
	resp, raw := doHTTP(t, "GET", d.URL()+"/api/sessions", d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/sessions: %d %s", resp.StatusCode, string(raw))
	}
	var out struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal /api/sessions: %v", err)
	}
	for _, s := range out.Sessions {
		if s["id"] == "secretary" || s["name"] == "secretary" {
			return s
		}
	}
	t.Fatalf("secretary session missing from /api/sessions: %+v", out.Sessions)
	return nil
}

func getSecretarySessionStatus(t *testing.T, d *Daemon) string {
	t.Helper()
	st, _ := getSecretarySessionItem(t, d)["status"].(string)
	return st
}

func spawnTaggedDummyProc(t *testing.T, tag string) int {
	t.Helper()
	// Use `; true` so BusyBox ash (Alpine) cannot exec-optimize `sleep` and drop the shell argv tag.
	cmd := exec.Command("/bin/sh", "-c", "sleep 30; true", "--", tag)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start dummy proc (%s): %v", tag, err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd.Process.Pid
}

func waitForWSEventType(t *testing.T, ws *testWS, wantType string, pred func(map[string]any) bool, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		if rem > 500*time.Millisecond {
			rem = 500 * time.Millisecond
		}
		op, raw, err := ws.recvFrame(rem)
		if err != nil || op != OpText {
			continue
		}
		var ev map[string]any
		if json.Unmarshal(raw, &ev) != nil {
			continue
		}
		if ev["type"] != wantType {
			continue
		}
		if pred == nil || pred(ev) {
			return ev
		}
	}
	t.Fatalf("timed out waiting for WS event %q", wantType)
	return nil
}

func extractSecretaryStatusFromWSEvent(ev map[string]any) string {
	payload, _ := ev["payload"].(map[string]any)
	if payload == nil {
		return ""
	}
	var sessions []any
	if s, ok := payload["sessions"].([]any); ok {
		sessions = s
	} else if st, ok := payload["state"].(map[string]any); ok {
		sessions, _ = st["sessions"].([]any)
	}
	for _, raw := range sessions {
		m, _ := raw.(map[string]any)
		if m != nil && (m["id"] == "secretary" || m["name"] == "secretary") {
			s, _ := m["status"].(string)
			return s
		}
	}
	return ""
}

func TestSecretaryLivenessAndStatusTransitionsAndPIDIdentity(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	d := startTestDaemon(t, Options{
		Home:                      home,
		SecretaryLivenessInterval: 80 * time.Millisecond,
		StartSecretaryFn:          func(context.Context, string) error { return nil },
	})

	// 1. Clean home with no live process/watcher must honestly report EXITED (never fake IDLE).
	if st := getSecretarySessionStatus(t, d); st != "EXITED" {
		t.Fatalf("expected EXITED on empty home, got %q", st)
	}

	// 2. Empty-shell agy-secretary-state.json (no pid) and dead PID must STILL report EXITED.
	statePath := filepath.Join(home, "agy-secretary-state.json")
	if err := os.WriteFile(statePath, []byte(`{"session_id":"stale-sid","status":"idle"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := getSecretarySessionStatus(t, d); st != "EXITED" {
		t.Fatalf("expected EXITED for empty-shell state file without pid, got %q", st)
	}

	// Dead PID in run.pid & agy-secretary-state.json -> still EXITED.
	if err := os.WriteFile(filepath.Join(home, "run.pid"), []byte("99999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`{"pid":99999999,"session_id":"stale-sid","status":"running"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := getSecretarySessionStatus(t, d); st != "EXITED" {
		t.Fatalf("expected EXITED for dead pids, got %q", st)
	}

	// 2b. PID reuse protection: a LIVE unrelated process (`sleep 30`) whose /proc/<pid>/cmdline
	// does not match curia/agy/secretary-watch MUST STILL report EXITED.
	unrelatedPID := spawnTaggedDummyProc(t, "unrelated-browser-helper")
	if err := os.WriteFile(filepath.Join(home, "run.pid"), []byte(fmt.Sprintf("%d\n", unrelatedPID)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "watch.pid"), []byte(fmt.Sprintf("%d\n", unrelatedPID)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(fmt.Sprintf(`{"pid":%d,"run_pid":%d,"session_id":"stale-sid","status":"running"}`, unrelatedPID, unrelatedPID)), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := getSecretarySessionStatus(t, d); st != "EXITED" {
		t.Fatalf("expected EXITED when PID was reused by unrelated live process, got %q", st)
	}
	_ = os.Remove(filepath.Join(home, "run.pid"))
	_ = os.Remove(filepath.Join(home, "watch.pid"))

	// 3. Connect WS client and verify live status transitions broadcast sessions_updated.
	ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
	defer ws.Close()
	waitForWSEventType(t, ws, "hello", nil, 3*time.Second)

	// 4. Live agy-tagged PID in agy-secretary-state.json with status=running -> RUNNING + broadcasts sessions_updated.
	liveAgyPID := spawnTaggedDummyProc(t, "agy-secretary")
	if err := os.WriteFile(statePath, []byte(fmt.Sprintf(`{"pid":%d,"session_id":"live-sid","status":"running"}`, liveAgyPID)), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForWSEventType(t, ws, "sessions_updated", func(ev map[string]any) bool {
		return extractSecretaryStatusFromWSEvent(ev) == "RUNNING"
	}, 3*time.Second)
	if st := getSecretarySessionStatus(t, d); st != "RUNNING" {
		t.Fatalf("expected RUNNING with live agy pid, got %q", st)
	}

	// 5. Updating status=waiting -> WAITING; removing state file -> EXITED.
	if err := os.WriteFile(statePath, []byte(fmt.Sprintf(`{"pid":%d,"session_id":"live-sid","status":"waiting"}`, liveAgyPID)), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := getSecretarySessionStatus(t, d); st != "WAITING" {
		t.Fatalf("expected WAITING with live pid, got %q", st)
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	waitForWSEventType(t, ws, "sessions_updated", func(ev map[string]any) bool {
		return extractSecretaryStatusFromWSEvent(ev) == "EXITED"
	}, 3*time.Second)

	// 6. Active flock on watch.lock (Claude watcher) -> IDLE, unlocking -> EXITED.
	wlPath := filepath.Join(home, "watch.lock")
	wf, err := os.OpenFile(wlPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(wf.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		wf.Close()
		t.Fatal(err)
	}
	if st := getSecretarySessionStatus(t, d); st != "IDLE" {
		_ = unix.Flock(int(wf.Fd()), unix.LOCK_UN)
		wf.Close()
		t.Fatalf("expected IDLE while watch.lock held, got %q", st)
	}
	_ = unix.Flock(int(wf.Fd()), unix.LOCK_UN)
	_ = wf.Close()
	if st := getSecretarySessionStatus(t, d); st != "EXITED" {
		t.Fatalf("expected EXITED after watch.lock released, got %q", st)
	}

	// 7. Live PTY session -> IDLE, killed -> EXITED.
	if _, err := d.PTYHost.Spawn("secretary", home, []string{"/bin/sh", "-c", "sleep 30"}, nil, 80, 24); err != nil {
		t.Fatalf("spawn secretary PTY: %v", err)
	}
	if st := getSecretarySessionStatus(t, d); st != "IDLE" {
		t.Fatalf("expected IDLE while secretary PTY alive, got %q", st)
	}
	_ = d.PTYHost.Kill("secretary")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && getSecretarySessionStatus(t, d) != "EXITED" {
		time.Sleep(25 * time.Millisecond)
	}
	if st := getSecretarySessionStatus(t, d); st != "EXITED" {
		t.Fatalf("expected EXITED after secretary PTY killed, got %q", st)
	}
}

func TestSecretaryOfflineAutostartSingleFlightZeroLossAndWatchDrain(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var startCalls atomic.Int32
	startGate := make(chan struct{})
	startEntered := make(chan struct{}, 1)

	d := startTestDaemon(t, Options{
		Home:                       home,
		SecretaryAutostartCooldown: 200 * time.Millisecond,
		SecretaryAutostartTimeout:  5 * time.Second,
		SecretaryLivenessInterval:  80 * time.Millisecond,
		StartSecretaryFn: func(ctx context.Context, gotHome string) error {
			if gotHome != home {
				t.Errorf("StartSecretaryFn got home=%q, want %q", gotHome, home)
			}
			startCalls.Add(1)
			select {
			case startEntered <- struct{}{}:
			default:
			}
			select {
			case <-startGate:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})

	ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
	defer ws.Close()
	waitForWSEventType(t, ws, "hello", nil, 3*time.Second)

	// Send 5 concurrent user messages across /api/sessions/secretary/send and /api/secretary/chat while offline.
	const burst = 5
	var wg sync.WaitGroup
	autostartCount := atomic.Int32{}
	for i := 0; i < burst; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			endpoint := "/api/sessions/secretary/send"
			if i%2 == 1 {
				endpoint = "/api/secretary/chat"
			}
			resp, raw := doHTTP(t, "POST", d.URL()+endpoint, d.Token, map[string]any{
				"text": fmt.Sprintf("offline msg #%d", i),
			}, nil)
			if resp.StatusCode != 200 {
				t.Errorf("%s failed: %d %s", endpoint, resp.StatusCode, string(raw))
				return
			}
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("unmarshal response: %v", err)
				return
			}
			if body["via"] != "umb" {
				t.Errorf("expected via=umb, got %+v", body)
			}
			if auto, _ := body["secretary_autostart"].(bool); auto {
				autostartCount.Add(1)
			}
		}()
	}
	wg.Wait()

	<-startEntered

	// Single-flight guarantee: StartSecretaryFn called ONCE even under 5 concurrent user messages.
	if got := startCalls.Load(); got != 1 {
		t.Fatalf("expected StartSecretaryFn called exactly 1 time, got %d", got)
	}
	if autostartCount.Load() != burst {
		t.Fatalf("expected all %d concurrent sends to report secretary_autostart=true, got %d", burst, autostartCount.Load())
	}

	// Status must now be STARTING and broadcast via sessions_updated.
	if st := getSecretarySessionStatus(t, d); st != "STARTING" {
		t.Fatalf("expected status=STARTING while autostarting, got %q", st)
	}
	waitForWSEventType(t, ws, "sessions_updated", func(ev map[string]any) bool {
		return extractSecretaryStatusFromWSEvent(ev) == "STARTING"
	}, 3*time.Second)

	// Verify ZERO lost messages in UMB.
	evs, err := d.UMB.ListEvents("secretary", []string{"new"}, 0, 50)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evs) != burst {
		t.Fatalf("expected all %d offline messages persisted in UMB, got %d", burst, len(evs))
	}

	// Simulate `curia start -d` completing and secretary starting `curia run` + `curia watch` via UDS.
	close(startGate)
	liveRunPID := spawnTaggedDummyProc(t, "curia run")
	if err := os.WriteFile(filepath.Join(home, "run.pid"), []byte(fmt.Sprintf("%d\n", liveRunPID)), 0o600); err != nil {
		t.Fatal(err)
	}

	waitForWSEventType(t, ws, "sessions_updated", func(ev map[string]any) bool {
		return extractSecretaryStatusFromWSEvent(ev) == "IDLE"
	}, 3*time.Second)

	// Simulate secretary's `curia watch --once --batch` consuming the queued UMB backlog immediately.
	var delivered strings.Builder
	wRes, err := uds.NewClient(d.ControlSock()).WatchSubscribe(map[string]any{
		"owner":       "secretary",
		"timeout_sec": 3,
		"once":        true,
		"batch":       true,
		"coalesce_ms": 20,
		"pid":         os.Getpid(),
		"ppid":        os.Getppid(),
		"conv_id":     "conv-autostart-test",
	}, uds.DefaultContext(), func(formatted string) error {
		delivered.WriteString(formatted)
		return nil
	})
	if err != nil {
		t.Fatalf("WatchSubscribe failed: %v", err)
	}
	if wRes == nil || wRes.ExitCode != 0 {
		t.Fatalf("unexpected watch result: %+v", wRes)
	}
	if !strings.Contains(delivered.String(), "offline msg #") {
		t.Fatalf("expected curia watch to immediately consume queued offline message, got: %q", delivered.String())
	}
}

func TestClaudeSecretaryOfflineAutostartWritesAlertsWithoutDuplication(t *testing.T) {
	home := t.TempDir()
	// Default config (claude secretary).
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"claude"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var startCalls atomic.Int32
	d := startTestDaemon(t, Options{
		Home:                       home,
		SecretaryAutostartCooldown: 100 * time.Millisecond,
		SecretaryAutostartTimeout:  2 * time.Second,
		SecretaryLivenessInterval:  80 * time.Millisecond,
		StartSecretaryFn: func(context.Context, string) error {
			startCalls.Add(1)
			return nil
		},
	})

	resp, raw := doHTTP(t, "POST", d.URL()+"/api/secretary/chat", d.Token, map[string]any{
		"text": "hello offline claude secretary",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("POST /api/secretary/chat: %d %s", resp.StatusCode, string(raw))
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if auto, _ := body["secretary_autostart"].(bool); !auto {
		t.Fatalf("expected secretary_autostart=true for offline claude secretary, got %+v", body)
	}

	// Verify alert file was written for Claude's secretary-watch.
	entries, err := os.ReadDir(filepath.Join(home, "alerts"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected exactly 1 alert file in <home>/alerts, got err=%v entries=%v", err, entries)
	}
	alertBytes, err := os.ReadFile(filepath.Join(home, "alerts", entries[0].Name()))
	if err != nil || !strings.Contains(string(alertBytes), "hello offline claude secretary") {
		t.Fatalf("unexpected alert content: err=%v text=%q", err, string(alertBytes))
	}

	// Verify the UMB row was marked acked so runClaudeSecretary's EventsToAlerts() will NOT duplicate it.
	unacked, err := d.UMB.ListEvents("secretary", []string{"new", "delivered"}, 0, 50)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(unacked) != 0 {
		t.Fatalf("expected 0 unacked secretary UMB events after Claude alert mirroring, got %d", len(unacked))
	}
}

func TestSecretaryAutostartReviewGuardsCooldownTimeoutAndGeneration(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var startCalls atomic.Int32
	shouldFail := atomic.Bool{}
	shouldFail.Store(true)

	d := startTestDaemon(t, Options{
		Home:                       home,
		SecretaryAutostartCooldown: 250 * time.Millisecond,
		SecretaryAutostartTimeout:  220 * time.Millisecond,
		SecretaryLivenessInterval:  80 * time.Millisecond,
		StartSecretaryFn: func(ctx context.Context, _ string) error {
			startCalls.Add(1)
			if shouldFail.Load() {
				return errors.New("simulated curia start -d failure")
			}
			return nil
		},
	})

	// 1. Non-user / system / worker messages MUST NOT trigger autostart.
	for _, tc := range []struct {
		name   string
		source string
		kind   string
	}{
		{"secretary", "system:lifecycle", "alert"},
		{"secretary", "worker:w1", "notice"},
		{"secretary", "plugin", "alert"},
		{"worker-a", "user:api", "user_message"},
	} {
		res, conflict := d.deliverToSessionPrepared(tc.name, "bg event", true, false, tc.source, tc.kind, nil, nil)
		if conflict != nil {
			t.Fatalf("unexpected conflict for %+v: %+v", tc, conflict)
		}
		if auto, _ := res["secretary_autostart"].(bool); auto {
			t.Fatalf("must NOT autostart for non-interactive/non-secretary message %+v", tc)
		}
	}
	if got := startCalls.Load(); got != 0 {
		t.Fatalf("expected 0 autostart calls for background/worker events, got %d", got)
	}

	// 2. Failing StartSecretaryFn must fall back to EXITED, log error, broadcast EXITED,
	// and respect cooldown debounce on an immediate retry.
	ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
	defer ws.Close()
	waitForWSEventType(t, ws, "hello", nil, 3*time.Second)

	resp, raw := doHTTP(t, "POST", d.URL()+"/api/sessions/secretary/send", d.Token, map[string]any{
		"text": "wake up please",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("POST send: %d %s", resp.StatusCode, string(raw))
	}
	waitForWSEventType(t, ws, "sessions_updated", func(ev map[string]any) bool {
		return extractSecretaryStatusFromWSEvent(ev) == "EXITED"
	}, 3*time.Second)
	if st := getSecretarySessionStatus(t, d); st != "EXITED" {
		t.Fatalf("expected EXITED after autostart failure, got %q", st)
	}
	logBytes, err := os.ReadFile(filepath.Join(home, "lifecycle.log"))
	if err != nil || !strings.Contains(string(logBytes), "simulated curia start -d failure") {
		t.Fatalf("expected autostart failure logged in lifecycle.log, got err=%v content=%q", err, string(logBytes))
	}

	// Immediate retry within cooldown (250ms) must NOT re-invoke StartSecretaryFn.
	callsBeforeCooldown := startCalls.Load()
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/secretary/send", d.Token, map[string]any{
		"text": "during cooldown",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("POST during cooldown: %d %s", resp.StatusCode, string(raw))
	}
	if startCalls.Load() != callsBeforeCooldown {
		t.Fatalf("expected cooldown to suppress immediate retry, got %d calls (prev %d)", startCalls.Load(), callsBeforeCooldown)
	}

	// 3. Wait past cooldown -> review submit succeeds in StartSecretaryFn but secretary never
	// becomes alive -> MUST time out after SecretaryAutostartTimeout (220ms) and fall back to EXITED!
	time.Sleep(300 * time.Millisecond)
	shouldFail.Store(false)
	prevCalls := startCalls.Load()

	resp, raw = doHTTP(t, "POST", d.URL()+"/api/reviews/submit", d.Token, map[string]any{
		"target_session": "worker-x",
		"route_mode":     "via_secretary",
		"origin_session": "worker-x",
		"items": []map[string]any{
			{
				"index":   1,
				"comment": "please review this offline",
				"anchor": map[string]any{
					"source_type": "report_file",
					"file_path":   "report.md",
					"quote":       map[string]any{"exact": "section A"},
				},
			},
		},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("POST /api/reviews/submit: %d %s", resp.StatusCode, string(raw))
	}
	var revBody map[string]any
	if err := json.Unmarshal(raw, &revBody); err != nil {
		t.Fatal(err)
	}
	if auto, _ := revBody["secretary_autostart"].(bool); !auto {
		t.Fatalf("expected secretary_autostart=true on offline review routed to secretary, got %+v", revBody)
	}

	waitForWSEventType(t, ws, "sessions_updated", func(ev map[string]any) bool {
		return extractSecretaryStatusFromWSEvent(ev) == "EXITED"
	}, 3*time.Second)
	if startCalls.Load() != prevCalls+1 {
		t.Fatalf("expected StartSecretaryFn invoked on review submit, got %d calls (prev %d)", startCalls.Load(), prevCalls)
	}
	if st := getSecretarySessionStatus(t, d); st != "EXITED" {
		t.Fatalf("expected EXITED after SecretaryAutostartTimeout, got %q", st)
	}
}

func TestSecretaryAutostartGenerationPreventsStaleOverwrite(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	gen1Release := make(chan struct{})
	gen2Started := make(chan struct{}, 1)
	gen2Release := make(chan struct{})
	var callNum atomic.Int32

	d := startTestDaemon(t, Options{
		Home:                       home,
		SecretaryAutostartCooldown: 20 * time.Millisecond,
		SecretaryAutostartTimeout:  120 * time.Millisecond,
		SecretaryLivenessInterval:  -1,
		StartSecretaryFn: func(ctx context.Context, _ string) error {
			n := callNum.Add(1)
			if n == 1 {
				// Ignore ctx so gen1 returns an error AFTER gen2 has already started!
				<-gen1Release
				return errors.New("late gen1 error")
			}
			select {
			case gen2Started <- struct{}{}:
			default:
			}
			select {
			case <-gen2Release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})

	// Launch gen #1; let its timeout elapse (120ms) while gen1 goroutine is still blocked.
	auto1, st1 := d.maybeAutoStartSecretary()
	if !auto1 || st1 != "STARTING" {
		t.Fatalf("gen1 expected (true, STARTING), got (%v, %q)", auto1, st1)
	}
	time.Sleep(150 * time.Millisecond)

	// Launch gen #2 cleanly (now active with a newer secStartGen).
	auto2, st2 := d.maybeAutoStartSecretary()
	if !auto2 || st2 != "STARTING" {
		t.Fatalf("gen2 expected (true, STARTING), got (%v, %q)", auto2, st2)
	}
	<-gen2Started

	// Release stale gen #1 error -> MUST NOT clobber gen #2's STARTING state!
	close(gen1Release)
	time.Sleep(30 * time.Millisecond)
	if st := getSecretarySessionStatus(t, d); st != "STARTING" {
		close(gen2Release)
		t.Fatalf("stale gen1 error must not overwrite active gen2 STARTING state, got %q", st)
	}
	close(gen2Release)
}

func TestBuildSecretaryAutostartCmdEnvAndGuards(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TMUX", "/tmp/tmux-1001/default,123,0")
	t.Setenv("TMUX_PANE", "%9")
	t.Setenv("CURIA_SECRETARY", "1")
	t.Setenv("CURIA_SECRETARY_AGENT", "agy")
	t.Setenv("CURIA_WORKER", "w-leak")
	t.Setenv("CURIA_REMOTE", "1")
	t.Setenv("CURIA_BRIDGE_SOCK", "/tmp/bridge.sock")
	t.Setenv("CURIA_BRIDGE_TOKEN", "bridge-secret")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-leak")
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", "root-conv-leak")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "cc-leak")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CURIA_HOME", "/wrong/home")

	// 1. Without CURIA_BIN under `go test`, refuses to execute the compiled `.test` binary.
	t.Setenv("CURIA_BIN", "")
	if _, err := buildSecretaryAutostartCmd(context.Background(), home); err == nil {
		t.Fatalf("expected buildSecretaryAutostartCmd to refuse invoking go test binary when CURIA_BIN is unset")
	}

	// 2. With CURIA_BIN set, builds `curia start -d --host tmux` with sanitized env.
	fakeCuria := filepath.Join(t.TempDir(), "curia")
	t.Setenv("CURIA_BIN", fakeCuria)
	cmd, err := buildSecretaryAutostartCmd(context.Background(), home)
	if err != nil {
		t.Fatalf("buildSecretaryAutostartCmd: %v", err)
	}
	if cmd.Path != fakeCuria {
		t.Fatalf("expected cmd.Path=%q, got %q", fakeCuria, cmd.Path)
	}
	wantArgs := []string{fakeCuria, "start", "-d", "--host", "tmux"}
	if strings.Join(cmd.Args, "|") != strings.Join(wantArgs, "|") {
		t.Fatalf("expected args %v, got %v", wantArgs, cmd.Args)
	}
	envMap := map[string]string{}
	for _, kv := range cmd.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if envMap["CURIA_HOME"] != home {
		t.Fatalf("expected CURIA_HOME=%q, got %q", home, envMap["CURIA_HOME"])
	}
	for _, forbidden := range []string{
		"TMUX", "TMUX_PANE", "CURIA_SECRETARY", "CURIA_SECRETARY_AGENT",
		"CURIA_WORKER", "CURIA_REMOTE", "CURIA_BRIDGE_SOCK", "CURIA_BRIDGE_TOKEN",
		"ANTIGRAVITY_CONVERSATION_ID", "ANTIGRAVITY_ROOT_CONVERSATION_ID",
		"CLAUDE_CODE_SESSION_ID", "CLAUDECODE",
	} {
		if _, exists := envMap[forbidden]; exists {
			t.Fatalf("expected %s stripped from autostart env", forbidden)
		}
	}
}

func TestSecretaryTmuxCCPaneLivenessDashboardAndDeadPaneFiltering(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	// Strictly isolated short TMUX_TMPDIR + unique socket + unset TMUX/TMUX_PANE (never touch default tmux server).
	tmpDir, err := os.MkdirTemp("/tmp", "ctm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	t.Setenv("TMUX_TMPDIR", tmpDir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	sock := fmt.Sprintf("curia-sec-%d", time.Now().UnixNano()%1000000)
	sess := "curia-test-sec"
	runTmux := func(args ...string) string {
		cmd := exec.Command("tmux", append([]string{"-L", sock}, args...)...)
		cmd.Env = append(os.Environ(), "TMUX_TMPDIR="+tmpDir)
		out, rerr := cmd.CombinedOutput()
		if rerr != nil {
			t.Fatalf("tmux %v failed: %v (%s)", args, rerr, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	// Start secretary window with ONLY a dashboard pane (`@curia-role=notices`) and a dead secretary pane (`remain-on-exit`).
	dashPane := runTmux("new-session", "-d", "-s", sess, "-n", "secretary", "-P", "-F", "#{pane_id}", "sleep 30")
	t.Cleanup(func() {
		cmd := exec.Command("tmux", "-L", sock, "kill-server")
		cmd.Env = append(os.Environ(), "TMUX_TMPDIR="+tmpDir)
		_ = cmd.Run()
	})
	runTmux("set-option", "-p", "-t", dashPane, "@curia-role", "notices")
	runTmux("set-window-option", "-t", sess+":secretary", "remain-on-exit", "on")
	deadSecPane := runTmux("split-window", "-d", "-t", sess+":secretary", "-P", "-F", "#{pane_id}", "true")
	runTmux("set-option", "-p", "-t", deadSecPane, "@curia-role", "secretary")
	// Wait briefly until `true` exits and tmux marks pane_dead=1.
	for i := 0; i < 40; i++ {
		if runTmux("display-message", "-p", "-t", deadSecPane, "#{pane_dead}") == "1" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	client, err := tmuxcc.StartLocal(tmuxcc.LocalOptions{
		Session:         sess,
		SocketName:      sock,
		TmuxTmpDir:      tmpDir,
		CreateIfMissing: false,
	})
	if err != nil {
		t.Fatalf("StartLocal tmuxcc: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	d := startTestDaemon(t, Options{
		Home:                      t.TempDir(),
		TmuxBridge:                client,
		SecretaryLivenessInterval: 80 * time.Millisecond,
		StartSecretaryFn:          func(context.Context, string) error { return nil },
	})

	// Dashboard pane (`notices`) + dead secretary pane (`pane_dead=1`) MUST report EXITED
	// without has_pty=true, and resolveTmuxCCBridge("secretary") MUST NOT return either pane!
	secBefore := getSecretarySessionItem(t, d)
	if st, _ := secBefore["status"].(string); st != "EXITED" {
		t.Fatalf("expected EXITED when only dashboard + dead secretary pane exist, got %q", st)
	}
	if hasPTY, _ := secBefore["has_pty"].(bool); hasPTY {
		t.Fatalf("expected has_pty!=true when secretary pane is dead, got %+v", secBefore)
	}
	if _, paneID, _, ok := d.resolveTmuxCCBridge("secretary"); ok {
		t.Fatalf("expected resolveTmuxCCBridge(\"secretary\") to ignore dashboard/dead panes, got pane=%q", paneID)
	}

	// Respawn the dead secretary pane -> now live secretary pane exists -> IDLE, has_pty=true & resolves to exact pane!
	runTmux("respawn-pane", "-k", "-t", deadSecPane, "sleep 30")
	d.secTmuxCacheMu.Lock()
	genBefore := d.secTmuxCacheGen
	d.secTmuxCacheMu.Unlock()
	d.invalidateSecretaryTmuxCache()
	d.secTmuxCacheMu.Lock()
	genAfter := d.secTmuxCacheGen
	cacheValidAfter := d.secTmuxCacheValid
	d.secTmuxCacheMu.Unlock()
	if genAfter != genBefore+1 || cacheValidAfter {
		t.Fatalf("invalidateSecretaryTmuxCache should bump gen (%d->%d) and clear valid (%v)", genBefore, genAfter, cacheValidAfter)
	}
	secAfter := getSecretarySessionItem(t, d)
	if st, _ := secAfter["status"].(string); st != "IDLE" {
		t.Fatalf("expected IDLE after respawning secretary pane, got %q", st)
	}
	if hasPTY, _ := secAfter["has_pty"].(bool); !hasPTY {
		t.Fatalf("expected has_pty=true when live local secretary tmux pane exists, got %+v", secAfter)
	}
	if _, paneID, _, ok := d.resolveTmuxCCBridge("secretary"); !ok || paneID != deadSecPane {
		t.Fatalf("expected resolveTmuxCCBridge(\"secretary\") = %q, got (%q, ok=%v)", deadSecPane, paneID, ok)
	}

	// Kill the isolated tmux server -> daemon must detect EXITED.
	killCmd := exec.Command("tmux", "-L", sock, "kill-server")
	killCmd.Env = append(os.Environ(), "TMUX_TMPDIR="+tmpDir)
	_ = killCmd.Run()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && getSecretarySessionStatus(t, d) != "EXITED" {
		time.Sleep(30 * time.Millisecond)
	}
	if st := getSecretarySessionStatus(t, d); st != "EXITED" {
		t.Fatalf("expected EXITED after isolated tmux server killed, got %q", st)
	}
}
