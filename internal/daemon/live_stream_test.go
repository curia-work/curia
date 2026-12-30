package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
)

func setupAgySecretaryDaemonForLiveStream(t *testing.T, captureFn func(ctx context.Context, session string) string) (*Daemon, string) {
	t.Helper()
	home := t.TempDir()
	agyDir := t.TempDir()
	t.Setenv("AGY_DATA_DIR", agyDir)

	sid := "conv-live-stream-1"
	transcriptPath := filepath.Join(agyDir, "brain", sid, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o755); err != nil {
		t.Fatal(err)
	}
	initUser := `{"type":"USER_INPUT","step_index":1,"created_at":"2026-12-29T09:00:00Z","content":"请帮我分析构建日志"}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(initUser), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgBytes, _ := json.Marshal(map[string]any{
		"secretary_agent": "agy",
	})
	if err := os.WriteFile(filepath.Join(home, "config.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	secState, _ := json.Marshal(map[string]any{
		"session_id": sid,
		"status":     "idle",
	})
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), secState, 0o600); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:                     home,
		Host:                     "127.0.0.1",
		Port:                     0,
		DisableUDS:               true,
		DisableLifecycle:         true,
		DisableRemoteMux:         true,
		DisableWorkbench:         true,
		DisableAgyQuotaRefresh:   true,
		SecretaryLivenessInterval: -1,
		TranscriptPollInterval:   50 * time.Millisecond,
		LiveStreamInterval:       35 * time.Millisecond,
		LiveStreamCaptureFn:      captureFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop() })
	return d, transcriptPath
}

func dialSubscribedTestWS(t *testing.T, d *Daemon) *testWS {
	t.Helper()
	ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
	// Consume initial hello frame so d.Events.Subscribe has completed before
	// subsequent GET /turns calls inspect d.Events.ClientCount().
	ev := ws.recvJSON(t, 2*time.Second)
	if ev["type"] != "hello" {
		t.Fatalf("expected initial hello frame on /ws/events, got %+v", ev)
	}
	return ws
}

func fetchTurnsJSON(t *testing.T, d *Daemon, session string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest("GET", d.URL()+"/api/sessions/"+session+"/turns", nil)
	req.Header.Set("Authorization", "Bearer "+d.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /turns status=%d", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestDaemonLiveStream_ZeroSamplingWhenIdleOrNoSubscribers(t *testing.T) {
	var screenMu sync.RWMutex
	curScreen := strings.Join([]string{
		"> 请帮我分析构建日志",
		"────────────────────────────────────────",
		"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)",
		"────────────────────────────────────────",
		"? for shortcuts",
	}, "\n")
	var captureCalls atomic.Int32

	d, _ := setupAgySecretaryDaemonForLiveStream(t, func(_ context.Context, _ string) string {
		captureCalls.Add(1)
		screenMu.RLock()
		defer screenMu.RUnlock()
		return curScreen
	})

	// 1. Connect WS subscriber while session is IDLE and fetch /turns once.
	ws := dialSubscribedTestWS(t, d)
	defer ws.Close()

	body := fetchTurnsJSON(t, d, "secretary")
	if got, _ := body["live_stream_text"].(string); got != "" {
		t.Fatalf("expected empty live_stream_text when idle, got %q", got)
	}
	if got := d.ActiveLiveStreamWatcherCount(); got != 0 {
		t.Fatalf("expected 0 live stream watchers when idle, got %d", got)
	}

	// Record calls after the single /turns request; idle session MUST incur zero background captures.
	afterIdleReq := captureCalls.Load()
	time.Sleep(180 * time.Millisecond)
	if got := captureCalls.Load(); got != afterIdleReq {
		t.Fatalf("expected ZERO background live-stream captures while idle, delta=%d", got-afterIdleReq)
	}

	// 2. Disconnect WS client and switch screen to active thinking: with 0 WS subscribers,
	//    GET /turns must NOT spawn any background live-stream watcher.
	ws.Close()
	deadline := time.Now().Add(2 * time.Second)
	for d.Events.ClientCount() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	screenMu.Lock()
	curScreen = strings.Join([]string{
		"> 请帮我分析构建日志",
		"正在流式输出中...",
		"⠋ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")
	screenMu.Unlock()

	_ = fetchTurnsJSON(t, d, "secretary")
	if got := d.ActiveLiveStreamWatcherCount(); got != 0 {
		t.Fatalf("expected 0 background watchers with 0 WS clients, got %d", got)
	}
	afterNoSubReq := captureCalls.Load()
	time.Sleep(180 * time.Millisecond)
	if got := captureCalls.Load(); got != afterNoSubReq {
		t.Fatalf("expected ZERO background captures with 0 WS clients, delta=%d", got-afterNoSubReq)
	}
}

func TestDaemonLiveStream_StreamsIncrementallyAndClearsAtomicallyOnPersist(t *testing.T) {
	var screenMu sync.RWMutex
	curScreen := strings.Join([]string{
		"> 请帮我分析构建日志",
		"⠋ Thinking...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"auto · Gemini 4 Neon (High) │ ctx 10%",
		"esc to cancel",
	}, "\n")
	var captureCalls atomic.Int32

	d, transcriptPath := setupAgySecretaryDaemonForLiveStream(t, func(_ context.Context, _ string) string {
		captureCalls.Add(1)
		screenMu.RLock()
		defer screenMu.RUnlock()
		return curScreen
	})

	ws := dialSubscribedTestWS(t, d)
	defer ws.Close()

	// Initial GET /turns while agy is in pure thinking phase arms the active watcher
	// but MUST NOT emit fake preview text.
	initBody := fetchTurnsJSON(t, d, "secretary")
	if got, _ := initBody["live_stream_text"].(string); got != "" {
		t.Fatalf("expected empty preview during pure thinking, got %q", got)
	}
	if d.ActiveLiveStreamWatcherCount() != 1 {
		t.Fatalf("expected 1 active live-stream watcher, got %d", d.ActiveLiveStreamWatcherCount())
	}

	// Stage 1: agy starts streaming first chunk of Chinese reply.
	screenMu.Lock()
	curScreen = strings.Join([]string{
		"> 请帮我分析构建日志",
		"○ Thought for 2s",
		"● Read(build.log)",
		"  ⎿  Read 80 lines",
		"",
		"构建日志已检查，发现一处",
		"⠙ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"5h ▰▰▰▰▰▰▱▱ 71% │ 7d ▰▰▰▰▰▱▱▱ 58%",
		"esc to cancel",
	}, "\n")
	screenMu.Unlock()

	waitForLiveStream := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			ev := ws.recvJSON(t, time.Until(deadline))
			if ev["type"] == "live_stream.updated" {
				if p, ok := ev["payload"].(map[string]any); ok && p["session"] == "secretary" {
					if txt, _ := p["live_stream_text"].(string); txt == want {
						return
					}
				}
			}
		}
		t.Fatalf("timed out waiting for live_stream.updated with text=%q", want)
	}

	waitForLiveStream("构建日志已检查，发现一处")

	// Stage 2: agy streams more tokens.
	screenMu.Lock()
	curScreen = strings.Join([]string{
		"> 请帮我分析构建日志",
		"○ Thought for 2s",
		"● Read(build.log)",
		"  ⎿  Read 80 lines",
		"",
		"构建日志已检查，发现一处未使用的导入并已修复。",
		"⠹ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")
	screenMu.Unlock()

	waitForLiveStream("构建日志已检查，发现一处未使用的导入并已修复。")

	// GET /turns while still streaming returns the cached live_stream_text.
	midBody := fetchTurnsJSON(t, d, "secretary")
	if got, _ := midBody["live_stream_text"].(string); got != "构建日志已检查，发现一处未使用的导入并已修复。" {
		t.Fatalf("expected mid-stream live_stream_text, got %q", got)
	}

	// Stage 3: PLANNER_RESPONSE DONE lands in transcript.jsonl (even while screen hasn't redrawn yet!).
	f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-12-29T09:00:08Z","status":"DONE","content":"构建日志已检查，发现一处未使用的导入并已修复。"}` + "\n")
	_ = f.Close()

	// Wait for turns.updated event.
	gotTurnsUpdated := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "turns.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["session"] == "secretary" {
				gotTurnsUpdated = true
				break
			}
		}
	}
	if !gotTurnsUpdated {
		t.Fatalf("did not receive turns.updated after PLANNER_RESPONSE persisted")
	}

	// Immediately after turns.updated, GET /turns MUST return the persisted assistant turn AND
	// live_stream_text == "" (atomic swap, zero duplicate!).
	finalBody := fetchTurnsJSON(t, d, "secretary")
	if got, _ := finalBody["live_stream_text"].(string); got != "" {
		t.Fatalf("expected live_stream_text cleared after PLANNER_RESPONSE persisted, got %q", got)
	}

	// Switch screen to idle as well and confirm watcher stopped -> zero idle sampling!
	screenMu.Lock()
	curScreen = strings.Join([]string{
		"> 请帮我分析构建日志",
		"构建日志已检查，发现一处未使用的导入并已修复。",
		"────────────────────────────────────────",
		"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)",
		"────────────────────────────────────────",
		"? for shortcuts",
	}, "\n")
	screenMu.Unlock()

	stopDeadline := time.Now().Add(2 * time.Second)
	for d.ActiveLiveStreamWatcherCount() > 0 && time.Now().Before(stopDeadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if d.ActiveLiveStreamWatcherCount() != 0 {
		t.Fatalf("expected live-stream watcher stopped after persist, got %d", d.ActiveLiveStreamWatcherCount())
	}

	callsAfterStop := captureCalls.Load()
	time.Sleep(180 * time.Millisecond)
	if delta := captureCalls.Load() - callsAfterStop; delta != 0 {
		t.Fatalf("expected zero captures after stopping watcher, got delta=%d", delta)
	}
}

func TestDaemonLiveStream_ClearsOnInterruptAndDialog(t *testing.T) {
	var screenMu sync.RWMutex
	curScreen := strings.Join([]string{
		"> 请继续",
		"正在生成一半的回复内容",
		"⠋ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	d, _ := setupAgySecretaryDaemonForLiveStream(t, func(_ context.Context, _ string) string {
		screenMu.RLock()
		defer screenMu.RUnlock()
		return curScreen
	})

	ws := dialSubscribedTestWS(t, d)
	defer ws.Close()

	// Arm via GET /turns while streaming.
	_ = fetchTurnsJSON(t, d, "secretary")

	// Wait until streaming preview is broadcast.
	gotPreview := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "live_stream.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["live_stream_text"] == "正在生成一半的回复内容" {
				gotPreview = true
				break
			}
		}
	}
	if !gotPreview {
		t.Fatalf("did not receive initial live_stream.updated preview")
	}

	// Simulate permission dialog appearing on screen -> must immediately clear live_stream_text!
	screenMu.Lock()
	curScreen = strings.Join([]string{
		"> 请继续",
		"Do you want to proceed?",
		"Bash command: rm -rf /tmp/test",
		"> 1. Allow once",
		"  2. Allow always",
		"  3. Deny",
		"Enter to confirm · Esc to cancel",
	}, "\n")
	screenMu.Unlock()

	gotCleared := false
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "live_stream.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["session"] == "secretary" {
				if txt, _ := p["live_stream_text"].(string); txt == "" {
					gotCleared = true
					break
				}
			}
		}
	}
	if !gotCleared {
		t.Fatalf("expected live_stream_text to clear immediately when permission dialog appeared")
	}

	// Also verify POST /control interrupt clears and stops any active stream.
	screenMu.Lock()
	curScreen = strings.Join([]string{
		"> 再试一次",
		"新的流式片段",
		"⠙ Generating...",
		"esc to cancel",
	}, "\n")
	screenMu.Unlock()

	_ = fetchTurnsJSON(t, d, "secretary")
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "live_stream.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["live_stream_text"] == "新的流式片段" {
				break
			}
		}
	}

	reqBody := bytes.NewBufferString(`{"action":"interrupt"}`)
	req, _ := http.NewRequest("POST", d.URL()+"/api/sessions/secretary/control", reqBody)
	req.Header.Set("Authorization", "Bearer "+d.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if txt, _ := d.liveStreamSnapshot("secretary"); txt != "" {
		t.Fatalf("expected liveStreamSnapshot cleared on interrupt, got %q", txt)
	}
	if d.ActiveLiveStreamWatcherCount() != 0 {
		t.Fatalf("expected 0 watchers after interrupt, got %d", d.ActiveLiveStreamWatcherCount())
	}
}

func TestDaemonLiveStream_P1_1_RemoteSocketCacheConcurrencyBackoffAndSwitchConvergence(t *testing.T) {
	origMinIv := liveStreamRemoteMinInterval
	origBackoffBase := liveStreamRemoteBackoffBase
	origBackoffMax := liveStreamRemoteBackoffMax
	origMaxFail := liveStreamRemoteMaxFailures
	liveStreamRemoteMinInterval = 25 * time.Millisecond
	liveStreamRemoteBackoffBase = 30 * time.Millisecond
	liveStreamRemoteBackoffMax = 120 * time.Millisecond
	liveStreamRemoteMaxFailures = 3
	t.Cleanup(func() {
		liveStreamRemoteMinInterval = origMinIv
		liveStreamRemoteBackoffBase = origBackoffBase
		liveStreamRemoteBackoffMax = origBackoffMax
		liveStreamRemoteMaxFailures = origMaxFail
	})

	home := t.TempDir()
	agyDir := t.TempDir()
	t.Setenv("AGY_DATA_DIR", agyDir)

	cfgBytes, _ := json.Marshal(map[string]any{
		"secretary_agent": "agy",
		"hosts": map[string]any{
			"gpu1": map[string]any{
				"ssh_target": "dev@10.0.0.10",
			},
		},
	})
	cfgPath := filepath.Join(home, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	regStore := registry.New(home)
	if err := regStore.Update(func(reg *registry.Registry) error {
		for _, name := range []string{"rw1", "rw2", "rw3", "rw4"} {
			reg.Workers[name] = registry.Worker{
				"name":        name,
				"agent":       "agy",
				"status":      "RUNNING",
				"host":        "gpu1",
				"window":      "curia:" + name,
				"tmux_socket": "curia-remote-sock",
				"session_id":  "conv-" + name,
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:                      home,
		Host:                      "127.0.0.1",
		Port:                      0,
		DisableUDS:                true,
		DisableLifecycle:          true,
		DisableRemoteMux:          true,
		DisableWorkbench:          true,
		DisableAgyQuotaRefresh:    true,
		SecretaryLivenessInterval: -1,
		TranscriptPollInterval:    50 * time.Millisecond,
		LiveStreamInterval:        25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu              sync.Mutex
		sawSockets      = map[string]string{}
		failMode        atomic.Bool
		failCalls       atomic.Int32
		failTimestamps  []time.Time
		inFlight        atomic.Int32
		maxInFlight     atomic.Int32
		simulateSlowCap atomic.Bool
	)
	d.liveStreamRemoteCmdFn = func(ctx context.Context, _ *remote.HostMux, hostKey, method string, params map[string]any) (*remote.MuxFrame, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		target, _ := params["target"].(string)
		sock, _ := params["socket"].(string)
		mu.Lock()
		sawSockets[target] = sock
		mu.Unlock()

		if simulateSlowCap.Load() {
			select {
			case <-time.After(60 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if failMode.Load() {
			failCalls.Add(1)
			mu.Lock()
			failTimestamps = append(failTimestamps, time.Now())
			mu.Unlock()
			return nil, errors.New("ssh transport timeout")
		}
		return &remote.MuxFrame{
			OK: true,
			Payload: map[string]any{
				"output": strings.Join([]string{
					"> 远端任务",
					"远端正在流式输出内容",
					"⠋ Generating...",
					"────────────────────────────────────────",
					">",
					"────────────────────────────────────────",
					"esc to cancel",
				}, "\n"),
			},
		}, nil
	}

	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop() })

	ws := dialSubscribedTestWS(t, d)
	defer ws.Close()

	// 1. Verify tmux_socket is forwarded on GET /turns and live stream arms for rw1.
	_ = fetchTurnsJSON(t, d, "rw1")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if txt, _ := d.liveStreamSnapshot("rw1"); txt == "远端正在流式输出内容" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if txt, _ := d.liveStreamSnapshot("rw1"); txt != "远端正在流式输出内容" {
		t.Fatalf("expected remote live stream preview for rw1, got %q", txt)
	}
	mu.Lock()
	gotSock := sawSockets["curia:rw1"]
	mu.Unlock()
	if gotSock != "curia-remote-sock" {
		t.Fatalf("expected tmux_socket %q forwarded as params.socket, got %q", "curia-remote-sock", gotSock)
	}

	// 2. Verify hostKey/config is cached outside the loop: deleting config.json must not
	//    break ongoing sampling.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if d.ActiveLiveStreamWatcherCount() != 1 {
		t.Fatalf("expected rw1 remote watcher to keep running using cached host resolution, got %d", d.ActiveLiveStreamWatcherCount())
	}

	// 3. Verify switching session to secretary immediately converges (stops) rw1 remote sampler.
	_ = fetchTurnsJSON(t, d, "secretary")
	stopDeadline := time.Now().Add(1 * time.Second)
	for d.ActiveLiveStreamWatcherCount() > 0 && time.Now().Before(stopDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if d.ActiveLiveStreamWatcherCount() != 0 {
		t.Fatalf("expected rw1 remote watcher stopped when switching to secretary, got %d", d.ActiveLiveStreamWatcherCount())
	}

	// 4. Verify per-host concurrency semaphore limits concurrent captures to <= liveStreamMaxPerHostCaptures.
	simulateSlowCap.Store(true)
	maxInFlight.Store(0)
	var wg sync.WaitGroup
	for _, name := range []string{"rw1", "rw2", "rw3", "rw4"} {
		w, _ := regStore.Lookup(name, true)
		wg.Add(1)
		go func(worker registry.Worker) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = d.captureRemotePaneWithLimit(ctx, nil, "dev@10.0.0.10:22", worker, 60)
		}(w)
	}
	wg.Wait()
	simulateSlowCap.Store(false)
	if peak := maxInFlight.Load(); peak > liveStreamMaxPerHostCaptures {
		t.Fatalf("expected per-host semaphore to cap concurrency at <= %d, observed peak=%d", liveStreamMaxPerHostCaptures, peak)
	}

	// 5. Verify exponential backoff and stopping after consecutive remote capture failures.
	_ = fetchTurnsJSON(t, d, "rw1")
	waitArm := time.Now().Add(1 * time.Second)
	for d.ActiveLiveStreamWatcherCount() == 0 && time.Now().Before(waitArm) {
		time.Sleep(10 * time.Millisecond)
	}
	if d.ActiveLiveStreamWatcherCount() != 1 {
		t.Fatalf("expected rw1 watcher armed before fault injection")
	}

	failMode.Store(true)
	failDeadline := time.Now().Add(2 * time.Second)
	for d.ActiveLiveStreamWatcherCount() > 0 && time.Now().Before(failDeadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if d.ActiveLiveStreamWatcherCount() != 0 {
		t.Fatalf("expected remote watcher to stop after %d consecutive failures, still running", liveStreamRemoteMaxFailures)
	}
	if got := int(failCalls.Load()); got != liveStreamRemoteMaxFailures {
		t.Fatalf("expected exactly %d remote failure attempts before stop, got %d", liveStreamRemoteMaxFailures, got)
	}
	mu.Lock()
	ts := append([]time.Time(nil), failTimestamps...)
	mu.Unlock()
	if len(ts) >= 3 {
		gap1 := ts[1].Sub(ts[0])
		gap2 := ts[2].Sub(ts[1])
		if gap2 < gap1 {
			t.Fatalf("expected exponential backoff gap2 (%v) >= gap1 (%v)", gap2, gap1)
		}
	}
}

func TestDaemonLiveStream_P1_2_RoundDoneSuppressesReplayAndDetectsNewUnpersistedRound(t *testing.T) {
	var screenMu sync.RWMutex
	curScreen := strings.Join([]string{
		"> 请帮我分析构建日志",
		"第一轮已落盘的旧回复内容。",
		"⠋ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	d, transcriptPath := setupAgySecretaryDaemonForLiveStream(t, func(_ context.Context, _ string) string {
		screenMu.RLock()
		defer screenMu.RUnlock()
		return curScreen
	})

	// Mark Round 1 DONE in transcript.jsonl and let the transcript watcher ingest it
	// before arming the live stream watcher (simulating steady-state Round 1 DONE).
	f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-12-29T09:00:05Z","status":"DONE","content":"第一轮已落盘的旧回复内容。"}` + "\n")
	_ = f.Close()
	time.Sleep(120 * time.Millisecond)

	ws := dialSubscribedTestWS(t, d)
	defer ws.Close()

	// Arm watcher while screen still shows Round 1 with stale spinner -> RoundDone=true MUST suppress replay!
	_ = fetchTurnsJSON(t, d, "secretary")
	time.Sleep(150 * time.Millisecond)
	if d.ActiveLiveStreamWatcherCount() != 1 {
		t.Fatalf("expected active watcher while spinner is visible, got %d", d.ActiveLiveStreamWatcherCount())
	}
	if txt, _ := d.liveStreamSnapshot("secretary"); txt != "" {
		t.Fatalf("expected RoundDone=true to suppress replaying round 1 reply, got %q", txt)
	}

	// Now a brand-new Round 2 starts on screen BEFORE USER_INPUT lands in transcript.jsonl!
	screenMu.Lock()
	curScreen = strings.Join([]string{
		"> 请帮我分析构建日志",
		"第一轮已落盘的旧回复内容。",
		"",
		"> 请再检查单测结果",
		"第二轮正在实时流式输出中",
		"⠙ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")
	screenMu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if txt, _ := d.liveStreamSnapshot("secretary"); txt == "第二轮正在实时流式输出中" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	got, _ := d.liveStreamSnapshot("secretary")
	t.Fatalf("expected unpersisted round 2 to stream despite roundDone=true, got %q", got)
}

func TestDaemonLiveStream_P2_2_SecretaryIdleClearsSilentlyWithoutFlashBroadcast(t *testing.T) {
	var screenMu sync.RWMutex
	curScreen := strings.Join([]string{
		"> 请帮我分析构建日志",
		"正在生成最终结论...",
		"⠋ Generating...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	d, _ := setupAgySecretaryDaemonForLiveStream(t, func(_ context.Context, _ string) string {
		screenMu.RLock()
		defer screenMu.RUnlock()
		return curScreen
	})

	ws := dialSubscribedTestWS(t, d)
	defer ws.Close()

	// Seed secretary state as busy and arm live stream.
	statePath := filepath.Join(d.Home, "agy-secretary-state.json")
	_ = os.WriteFile(statePath, []byte(`{"session_id":"conv-live-stream-1","status":"busy"}`), 0o600)
	d.handleSecretaryStateChange([]string{statePath})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "live_stream.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["live_stream_text"] == "正在生成最终结论..." {
				break
			}
		}
	}

	// Transition secretary state file to idle -> must NOT broadcast a blank live_stream.updated
	// before turns.updated (prevents brief flash-blank on handoff).
	_ = os.WriteFile(statePath, []byte(`{"session_id":"conv-live-stream-1","status":"idle"}`), 0o600)
	d.handleSecretaryStateChange([]string{statePath})

	gotTurnsUpdated := false
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "live_stream.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["reason"] == "secretary.idle" {
				t.Fatalf("unexpected live_stream.updated broadcastClear on secretary.idle: %+v", p)
			}
		}
		if ev["type"] == "turns.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["reason"] == "state.idle" {
				gotTurnsUpdated = true
				break
			}
		}
	}
	if !gotTurnsUpdated {
		t.Fatalf("expected turns.updated with reason=state.idle")
	}
	if txt, _ := d.liveStreamSnapshot("secretary"); txt != "" {
		t.Fatalf("expected daemon liveStreamSnapshot cleared silently on secretary.idle, got %q", txt)
	}
	if d.ActiveLiveStreamWatcherCount() != 0 {
		t.Fatalf("expected 0 active watchers after secretary.idle, got %d", d.ActiveLiveStreamWatcherCount())
	}
}

func TestDaemonLiveStream_StreamsRunningToolPreviewAndClearsOnPersist(t *testing.T) {
	var screenMu sync.RWMutex
	curScreen := strings.Join([]string{
		"> 请帮我分析构建日志",
		"○ Thought for 2s",
		"● Ran (TOKEN=secret123456 go test ./internal/daemon/...)",
		"  ⎿  Running...",
		"⣾ Running command...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	d, transcriptPath := setupAgySecretaryDaemonForLiveStream(t, func(_ context.Context, _ string) string {
		screenMu.RLock()
		defer screenMu.RUnlock()
		return curScreen
	})

	ws := dialSubscribedTestWS(t, d)
	defer ws.Close()

	// Arm watcher via GET /turns while agy is actively executing a tool.
	_ = fetchTurnsJSON(t, d, "secretary")

	// Wait for live_stream.updated carrying live_stream_tools with redacted command and RUNNING status.
	deadline := time.Now().Add(3 * time.Second)
	gotLiveTool := false
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] != "live_stream.updated" {
			continue
		}
		p, _ := ev["payload"].(map[string]any)
		if p == nil || p["session"] != "secretary" {
			continue
		}
		tools, _ := p["live_stream_tools"].([]any)
		if len(tools) == 0 {
			continue
		}
		first, _ := tools[0].(map[string]any)
		cmd, _ := first["command"].(string)
		status, _ := first["status"].(string)
		if first["name"] == "run_command" && status == "RUNNING" && strings.Contains(cmd, "TOKEN=[REDACTED]") && !strings.Contains(cmd, "secret123456") {
			if first["args"] != nil {
				t.Fatalf("expected WS live_stream_tools[0].args to be nil, got %#v", first["args"])
			}
			wsJSON, _ := json.Marshal(ev)
			if strings.Contains(string(wsJSON), "secret123456") {
				t.Fatalf("plaintext secret leaked in WS live_stream.updated JSON: %s", string(wsJSON))
			}
			gotLiveTool = true
			break
		}
	}
	if !gotLiveTool {
		t.Fatalf("timed out waiting for live_stream.updated with redacted RUNNING tool preview")
	}

	// GET /turns while still running returns the live_stream_tools snapshot without raw args or plaintext secrets.
	midBody := fetchTurnsJSON(t, d, "secretary")
	midTools, _ := midBody["live_stream_tools"].([]any)
	if len(midTools) != 1 {
		t.Fatalf("expected 1 live_stream_tool on mid-stream /turns, got %+v", midBody["live_stream_tools"])
	}
	midFirst, _ := midTools[0].(map[string]any)
	if midFirst["args"] != nil {
		t.Fatalf("expected HTTP GET /turns live_stream_tools[0].args to be nil, got %#v", midFirst["args"])
	}
	midBodyJSON, _ := json.Marshal(midBody)
	if strings.Contains(string(midBodyJSON), "secret123456") {
		t.Fatalf("plaintext secret leaked in HTTP GET /turns JSON: %s", string(midBodyJSON))
	}

	// Now persist PLANNER_RESPONSE (with rich toolSummary + CommandLine) + final reply to transcript.jsonl.
	f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(
		`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-12-29T09:00:02Z","status":"DONE","tool_calls":[{"id":"tc-live-1","name":"run_command","args":{"toolSummary":"运行 daemon 单测","CommandLine":"TOKEN=secret123456 go test ./internal/daemon/..."}}]}` + "\n" +
			`{"type":"GENERIC","step_index":3,"created_at":"2026-12-29T09:00:04Z","status":"DONE","tool_call_id":"tc-live-1","content":"ok internal/daemon"}` + "\n" +
			`{"type":"PLANNER_RESPONSE","step_index":4,"created_at":"2026-12-29T09:00:05Z","status":"DONE","content":"测试已全部通过。"}` + "\n",
	)
	_ = f.Close()

	// Wait for turns.updated and verify persisted turn carries purpose + redacted command while live_stream_tools clears.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "turns.updated" {
			break
		}
	}

	finalBody := fetchTurnsJSON(t, d, "secretary")
	if finalTools, _ := finalBody["live_stream_tools"].([]any); len(finalTools) != 0 {
		t.Fatalf("expected live_stream_tools cleared after persist, got %+v", finalTools)
	}
	turns, _ := finalBody["turns"].([]any)
	if len(turns) < 2 {
		t.Fatalf("expected persisted assistant turn, got %+v", turns)
	}
	asst, _ := turns[len(turns)-1].(map[string]any)
	blocks, _ := asst["blocks"].([]any)
	if len(blocks) == 0 {
		t.Fatalf("expected blocks on persisted assistant turn")
	}
	b0, _ := blocks[0].(map[string]any)
	tcs, _ := b0["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("expected 1 persisted tool call, got %+v", tcs)
	}
	tc0, _ := tcs[0].(map[string]any)
	if tc0["purpose"] != "运行 daemon 单测" {
		t.Fatalf("expected persisted purpose, got %+v", tc0)
	}
	if cmd, _ := tc0["command"].(string); !strings.Contains(cmd, "TOKEN=[REDACTED]") || strings.Contains(cmd, "secret123456") {
		t.Fatalf("expected redacted persisted command, got %q", cmd)
	}
}

func TestDaemonLiveStream_TUIStateNoSpinnerLineRedactsSpinnerTextAndPayloads(t *testing.T) {
	// Screen intentionally omits any spinner line (e.g. "⣾ Running command...") so
	// tui.Projector falls back to st.SpinnerText = activeTool.
	const secret = "secret987654"
	curScreen := strings.Join([]string{
		"> 请帮我分析构建日志",
		"○ Thought for 2s",
		"● Ran (TOKEN=" + secret + " go test ./internal/daemon/...)",
		"  ⎿  Running...",
		"────────────────────────────────────────",
		">",
		"────────────────────────────────────────",
		"esc to cancel",
	}, "\n")

	d, _ := setupAgySecretaryDaemonForLiveStream(t, func(_ context.Context, _ string) string {
		return curScreen
	})

	ws := dialSubscribedTestWS(t, d)
	defer ws.Close()

	// 1. HTTP GET /api/sessions/secretary/turns: tui_state.spinner_text (fallback from activeTool)
	//    and the entire HTTP JSON payload must contain zero plaintext credentials.
	httpBody := fetchTurnsJSON(t, d, "secretary")
	httpTUI, _ := httpBody["tui_state"].(map[string]any)
	if httpTUI == nil {
		t.Fatalf("expected tui_state in HTTP GET /turns response, got %+v", httpBody)
	}
	if gotStatus, _ := httpTUI["status"].(string); gotStatus != "tool_running" {
		t.Fatalf("expected HTTP tui_state.status=tool_running, got %q", gotStatus)
	}
	httpSpinner, _ := httpTUI["spinner_text"].(string)
	if !strings.Contains(httpSpinner, "TOKEN=[REDACTED]") || strings.Contains(httpSpinner, secret) {
		t.Fatalf("expected redacted HTTP tui_state.spinner_text, got %q", httpSpinner)
	}
	httpActiveTool, _ := httpTUI["active_tool"].(string)
	if !strings.Contains(httpActiveTool, "TOKEN=[REDACTED]") || strings.Contains(httpActiveTool, secret) {
		t.Fatalf("expected redacted HTTP tui_state.active_tool, got %q", httpActiveTool)
	}
	httpJSON, err := json.Marshal(httpBody)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(httpJSON), secret) {
		t.Fatalf("plaintext secret leaked in HTTP GET /turns JSON: %s", string(httpJSON))
	}

	// 2. WS live_stream.updated: tui_state.spinner_text and the entire WS JSON payload
	//    must contain zero plaintext credentials.
	deadline := time.Now().Add(3 * time.Second)
	gotWSEvent := false
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] != "live_stream.updated" {
			continue
		}
		p, _ := ev["payload"].(map[string]any)
		if p == nil || p["session"] != "secretary" {
			continue
		}
		wsTUI, _ := p["tui_state"].(map[string]any)
		if wsTUI == nil {
			continue
		}
		wsSpinner, _ := wsTUI["spinner_text"].(string)
		if !strings.Contains(wsSpinner, "TOKEN=[REDACTED]") || strings.Contains(wsSpinner, secret) {
			t.Fatalf("expected redacted WS tui_state.spinner_text, got %q", wsSpinner)
		}
		wsActiveTool, _ := wsTUI["active_tool"].(string)
		if !strings.Contains(wsActiveTool, "TOKEN=[REDACTED]") || strings.Contains(wsActiveTool, secret) {
			t.Fatalf("expected redacted WS tui_state.active_tool, got %q", wsActiveTool)
		}
		wsJSON, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(wsJSON), secret) {
			t.Fatalf("plaintext secret leaked in WS live_stream.updated JSON: %s", string(wsJSON))
		}
		gotWSEvent = true
		break
	}
	if !gotWSEvent {
		t.Fatalf("timed out waiting for WS live_stream.updated with redacted tui_state.spinner_text")
	}
}
