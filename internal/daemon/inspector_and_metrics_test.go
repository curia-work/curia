package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/usage"
)

type stubMetricsUsageProvider struct {
	UsageProvider
	metrics *usage.SessionMetrics
}

func (s *stubMetricsUsageProvider) SessionMetrics(home, engine, sessionID, model, transcriptPath string) *usage.SessionMetrics {
	return s.metrics
}

func TestInspectorGoalStepsTimelineAndRemoteCache(t *testing.T) {
	home := t.TempDir()
	wDir := filepath.Join(home, "workers", "w-remote")
	if err := os.MkdirAll(wDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "reports"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Write worker report log for timeline parsing (leave local initial.md absent to verify remote fetch + cache).
	repLog := strings.Join([]string{
		"=== 2026-12-30T10:00:00Z worker→secretary",
		"TYPE: PROGRESS",
		"DID: 启动远端构建",
		"=== 2026-12-30T10:12:00Z worker→secretary",
		"TYPE: WAITING",
		"WAITING_FOR: 等待 CI 完成",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(home, "reports", "w-remote.log"), []byte(repLog), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := registry.New(home)
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["w-remote"] = registry.Worker{
			"name":       "w-remote",
			"agent":      "agy",
			"model":      "gemini-4-neon-high",
			"status":     "PROGRESS",
			"host":       "dev@remote-box",
			"session":    "conv-rem-1",
			"window":     "@9",
			"dir":        "/remote/repo",
			"started_at": "2026-12-30T09:55:00Z",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:             home,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableRemoteMux: true,
	})
	if err != nil {
		t.Fatalf("New daemon: %v", err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	defer func() { _ = d.Stop() }()

	var remoteCalls atomic.Int32
	d.remoteInspectorCmdFn = func(ctx context.Context, mux *remote.HostMux, hostKey, method string, params map[string]any) (*remote.MuxFrame, error) {
		remoteCalls.Add(1)
		if method != "worker.read_inspector_data" {
			t.Errorf("unexpected method: %q", method)
		}
		return &remote.MuxFrame{
			OK: true,
			Payload: map[string]any{
				"steps": []map[string]any{
					{"status": "done", "title": "Check remote repo"},
					{"status": "in_progress", "title": "Sync agy steps"},
				},
				"subtasks": []map[string]any{
					{"id": "sub-1", "title": "Run tests", "kind": "background_task", "status": "running", "engine": "agy"},
				},
				"initial_md": "秘书派给你的任务（用户原话）：\n\n# 修复远端 agy 步骤同步\n\n排查远端 worker steps 为空并补齐缓存。\n",
			},
		}, nil
	}

	// 1st GET /api/sessions/w-remote/inspector -> fetches once via HostMux and caches.
	resp, raw := doHTTP(t, "GET", d.URL()+"/api/sessions/w-remote/inspector", d.Token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET inspector: %d %s", resp.StatusCode, string(raw))
	}
	var insp map[string]any
	if err := json.Unmarshal(raw, &insp); err != nil {
		t.Fatal(err)
	}
	goal, _ := insp["goal"].(map[string]any)
	if goal == nil || goal["title"] != "修复远端 agy 步骤同步" {
		t.Fatalf("expected remote goal parsed, got %+v", insp["goal"])
	}
	steps, _ := insp["steps"].([]any)
	if len(steps) != 2 {
		t.Fatalf("expected 2 remote agy steps, got %+v", insp["steps"])
	}
	timeline, _ := insp["timeline"].([]any)
	if len(timeline) != 2 {
		t.Fatalf("expected 2 timeline entries, got %+v", insp["timeline"])
	}
	firstTL, _ := timeline[0].(map[string]any)
	if firstTL["type"] != "WAITING" {
		t.Fatalf("expected newest timeline entry WAITING first, got %+v", firstTL)
	}
	if remoteCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 remote call, got %d", remoteCalls.Load())
	}

	// Verify steps.json persisted locally for offline/post-completion resilience.
	cachedBytes, err := os.ReadFile(filepath.Join(wDir, "steps.json"))
	if err != nil || !strings.Contains(string(cachedBytes), "Sync agy steps") {
		t.Fatalf("expected steps.json persisted locally, err=%v content=%q", err, string(cachedBytes))
	}

	// 2nd hot-path GET within TTL -> served from cache without calling HostMux again!
	resp2, raw2 := doHTTP(t, "GET", d.URL()+"/api/sessions/w-remote/inspector", d.Token, nil, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("2nd GET inspector: %d %s", resp2.StatusCode, string(raw2))
	}
	if remoteCalls.Load() != 1 {
		t.Fatalf("expected cached hot-path inspector to avoid repeat remote call, got %d calls", remoteCalls.Load())
	}

	// 3rd: Older remote binary fallback (unknown host_cmd -> tmux.capture_pane screen parsing)
	d.remoteInspectorMu.Lock()
	delete(d.remoteInspectorCache, "w-remote")
	d.remoteInspectorMu.Unlock()
	_ = os.Remove(filepath.Join(wDir, "steps.json"))

	d.remoteInspectorCmdFn = func(ctx context.Context, mux *remote.HostMux, hostKey, method string, params map[string]any) (*remote.MuxFrame, error) {
		if method == "worker.read_inspector_data" {
			return &remote.MuxFrame{OK: false, Error: `unknown host_cmd "worker.read_inspector_data"`}, nil
		}
		if method == "tmux.capture_pane" {
			return &remote.MuxFrame{
				OK: true,
				Payload: map[string]any{
					"output": "● Updated steps\n  ⎿  ✓ Step A\n     ● Step B\n",
				},
			}, nil
		}
		return &remote.MuxFrame{OK: false, Error: "unexpected"}, nil
	}
	resp3, raw3 := doHTTP(t, "GET", d.URL()+"/api/sessions/w-remote/inspector", d.Token, nil, nil)
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("fallback GET inspector: %d %s", resp3.StatusCode, string(raw3))
	}
	var insp3 map[string]any
	_ = json.Unmarshal(raw3, &insp3)
	steps3, _ := insp3["steps"].([]any)
	if len(steps3) != 2 {
		t.Fatalf("expected 2 fallback steps from tmux screen, got %+v", insp3["steps"])
	}
}

func TestTurnsAndTranscriptWatchSyncLiveContextMetrics(t *testing.T) {
	home := t.TempDir()
	ctxTokens := int64(388383)
	ctxWindow := int64(512000)
	ctxPct := 75.9
	cacheHit := 88.4
	totTokens := int64(410000)

	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","secretary_model":"gemini-4-neon-high"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), []byte(`{"session_id":"sec-conv-metrics","status":"idle"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:             home,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableRemoteMux: true,
	})
	if err != nil {
		t.Fatalf("New daemon: %v", err)
	}
	d.Providers.Usage = &stubMetricsUsageProvider{
		UsageProvider: d.Providers.Usage,
		metrics: &usage.SessionMetrics{
			ContextTokens: &ctxTokens,
			ContextWindow: &ctxWindow,
			ContextPct:    &ctxPct,
			CacheHitRate:  &cacheHit,
			TokensTotal:   &totTokens,
		},
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	defer func() { _ = d.Stop() }()

	// 1. GET /api/sessions/secretary/turns returns enriched live_metrics & metrics even when transcript.jsonl lacked them.
	resp, raw := doHTTP(t, "GET", d.URL()+"/api/sessions/secretary/turns", d.Token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET turns: %d %s", resp.StatusCode, string(raw))
	}
	var turnsResp map[string]any
	if err := json.Unmarshal(raw, &turnsResp); err != nil {
		t.Fatal(err)
	}
	liveMetrics, _ := turnsResp["live_metrics"].(map[string]any)
	metricsObj, _ := turnsResp["metrics"].(map[string]any)
	if liveMetrics == nil || liveMetrics["context_pct"] != 75.9 || liveMetrics["context_tokens"] != float64(388383) {
		t.Fatalf("expected enriched live_metrics on /turns, got %+v", turnsResp["live_metrics"])
	}
	if metricsObj == nil || metricsObj["context_window"] != float64(512000) || metricsObj["cache_hit_rate"] != 88.4 {
		t.Fatalf("expected enriched metrics on /turns, got %+v", turnsResp["metrics"])
	}

	// 2. broadcastTurnsUpdated pushes fresh metrics inside the turns.updated WS event.
	d.broadcastTurnsUpdated(map[string]string{"secretary": "/tmp/transcript.jsonl"}, "fswatch")

	d.Events.mu.Lock()
	hist := append([]WSEventEnvelope(nil), d.Events.history...)
	d.Events.mu.Unlock()

	found := false
	for _, ev := range hist {
		if ev.Type != "turns.updated" {
			continue
		}
		found = true
		m, _ := ev.Payload["metrics"].(*usage.SessionMetrics)
		if m == nil || m.ContextPct == nil || *m.ContextPct != 75.9 || m.ContextTokens == nil || *m.ContextTokens != 388383 {
			t.Fatalf("expected fresh metrics in turns.updated payload, got %+v", ev.Payload)
		}
		lm, _ := ev.Payload["live_metrics"].(*usage.SessionMetrics)
		if lm == nil || lm.ContextWindow == nil || *lm.ContextWindow != 512000 {
			t.Fatalf("expected fresh live_metrics in turns.updated payload, got %+v", ev.Payload)
		}
	}
	if !found {
		t.Fatalf("expected turns.updated event in EventHub history, got %+v", hist)
	}
	_ = transcript.LiveStep{}
}

func TestRemoteInspectorCacheResetOnSessionSwitchAndClose(t *testing.T) {
	home := t.TempDir()
	wDir := filepath.Join(home, "workers", "w-switch")
	if err := os.MkdirAll(wDir, 0o755); err != nil {
		t.Fatal(err)
	}

	reg := registry.New(home)
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["w-switch"] = registry.Worker{
			"name":    "w-switch",
			"agent":   "agy",
			"status":  "PROGRESS",
			"host":    "dev@remote-box",
			"session": "conv-old",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:             home,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableRemoteMux: true,
	})
	if err != nil {
		t.Fatalf("New daemon: %v", err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	defer func() { _ = d.Stop() }()

	// 1. Seed cache for conv-old with steps, subtasks, initial_md.
	d.remoteInspectorCmdFn = func(ctx context.Context, mux *remote.HostMux, hostKey, method string, params map[string]any) (*remote.MuxFrame, error) {
		return &remote.MuxFrame{
			OK: true,
			Payload: map[string]any{
				"steps": []map[string]any{
					{"status": "done", "title": "Old Step"},
				},
				"subtasks": []map[string]any{
					{"id": "sub-old", "title": "Old Subtask", "kind": "background_task", "status": "done", "engine": "agy"},
				},
				"initial_md": "# 旧任务标题\n\n旧任务描述\n",
			},
		}, nil
	}

	resp, raw := doHTTP(t, "GET", d.URL()+"/api/sessions/w-switch/inspector", d.Token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("1st GET inspector: %d %s", resp.StatusCode, string(raw))
	}

	// Simulate an active failure backoff on conv-old to ensure session switch bypasses it.
	d.remoteInspectorMu.Lock()
	oldEntry := d.remoteInspectorCache["w-switch"]
	if oldEntry == nil || oldEntry.sessionID != "conv-old" {
		d.remoteInspectorMu.Unlock()
		t.Fatalf("expected cache entry for conv-old, got %+v", oldEntry)
	}
	oldEntry.failures = 3
	oldEntry.failUntil = time.Now().Add(time.Minute)
	d.remoteInspectorMu.Unlock()

	// 2. Switch same-named worker to conv-new (and remove local steps.json from old run).
	_ = os.Remove(filepath.Join(wDir, "steps.json"))
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["w-switch"]["session"] = "conv-new"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var sawNeedInitial atomic.Bool
	var newCalls atomic.Int32
	d.remoteInspectorCmdFn = func(ctx context.Context, mux *remote.HostMux, hostKey, method string, params map[string]any) (*remote.MuxFrame, error) {
		newCalls.Add(1)
		if params["session_id"] != "conv-new" {
			t.Errorf("expected session_id=conv-new, got %v", params["session_id"])
		}
		if b, _ := params["need_initial"].(bool); b {
			sawNeedInitial.Store(true)
		}
		// New session only has a fresh initial_md; steps/subtasks are empty so old ones must NOT leak.
		return &remote.MuxFrame{
			OK: true,
			Payload: map[string]any{
				"initial_md": "# 新任务标题\n\n新任务描述\n",
			},
		}, nil
	}

	resp2, raw2 := doHTTP(t, "GET", d.URL()+"/api/sessions/w-switch/inspector", d.Token, nil, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("2nd GET inspector after session switch: %d %s", resp2.StatusCode, string(raw2))
	}
	if newCalls.Load() != 1 {
		t.Fatalf("expected session switch to bypass old backoff and query remote once, got %d calls", newCalls.Load())
	}
	if !sawNeedInitial.Load() {
		t.Fatalf("expected session switch to reset alreadyHasInitial and send need_initial=true")
	}
	var insp2 map[string]any
	if err := json.Unmarshal(raw2, &insp2); err != nil {
		t.Fatal(err)
	}
	goal2, _ := insp2["goal"].(map[string]any)
	if goal2 == nil || goal2["title"] != "新任务标题" {
		t.Fatalf("expected new goal title, got %+v", insp2["goal"])
	}
	if steps2, _ := insp2["steps"].([]any); len(steps2) != 0 {
		t.Fatalf("expected old steps cleared on session switch, got %+v", insp2["steps"])
	}
	if subtasks2, _ := insp2["subtasks"].([]any); len(subtasks2) != 0 {
		t.Fatalf("expected old subtasks cleared on session switch, got %+v", insp2["subtasks"])
	}

	// 3. Switch to conv-fail where remote RPC fails: old conv-new initial_md must not leak, and failures resets to 1.
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["w-switch"]["session"] = "conv-fail"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d.remoteInspectorMu.Lock()
	d.remoteInspectorCache["w-switch"].failures = 4
	d.remoteInspectorCache["w-switch"].failUntil = time.Now().Add(time.Minute)
	d.remoteInspectorMu.Unlock()

	d.remoteInspectorCmdFn = func(ctx context.Context, mux *remote.HostMux, hostKey, method string, params map[string]any) (*remote.MuxFrame, error) {
		return &remote.MuxFrame{OK: false, Error: "remote timeout"}, nil
	}
	resp3, raw3 := doHTTP(t, "GET", d.URL()+"/api/sessions/w-switch/inspector", d.Token, nil, nil)
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("3rd GET inspector: %d %s", resp3.StatusCode, string(raw3))
	}
	var insp3 map[string]any
	if err := json.Unmarshal(raw3, &insp3); err != nil {
		t.Fatal(err)
	}
	if insp3["goal"] != nil {
		t.Fatalf("expected no stale goal leaked on failed fetch after session switch, got %+v", insp3["goal"])
	}
	d.remoteInspectorMu.Lock()
	failEntry := d.remoteInspectorCache["w-switch"]
	if failEntry == nil || failEntry.sessionID != "conv-fail" || failEntry.failures != 1 || failEntry.initialMD != "" || failEntry.hasInitial {
		d.remoteInspectorMu.Unlock()
		t.Fatalf("expected reset cache entry with failures=1 for conv-fail, got %+v", failEntry)
	}
	d.remoteInspectorMu.Unlock()

	// 4. Worker close must delete the remoteInspectorCache entry.
	respClose, rawClose := doHTTP(t, "POST", d.URL()+"/api/sessions/w-switch/control", d.Token, map[string]any{
		"action": "close",
	}, nil)
	if respClose.StatusCode != http.StatusOK {
		t.Fatalf("POST close: %d %s", respClose.StatusCode, string(rawClose))
	}
	d.remoteInspectorMu.Lock()
	_, stillCached := d.remoteInspectorCache["w-switch"]
	d.remoteInspectorMu.Unlock()
	if stillCached {
		t.Fatalf("expected worker close to delete remoteInspectorCache entry")
	}
}

func TestRemoteInspectorDynamicTTLAndNewerLocalSteps(t *testing.T) {
	home := t.TempDir()
	wDir := filepath.Join(home, "workers", "w-ttl")
	if err := os.MkdirAll(wDir, 0o755); err != nil {
		t.Fatal(err)
	}

	reg := registry.New(home)
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["w-ttl"] = registry.Worker{
			"name":    "w-ttl",
			"agent":   "agy",
			"status":  "DONE",
			"host":    "dev@remote-box",
			"session": "conv-ttl-1",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:             home,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableRemoteMux: true,
	})
	if err != nil {
		t.Fatalf("New daemon: %v", err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	defer func() { _ = d.Stop() }()

	var calls atomic.Int32
	d.remoteInspectorCmdFn = func(ctx context.Context, mux *remote.HostMux, hostKey, method string, params map[string]any) (*remote.MuxFrame, error) {
		n := calls.Add(1)
		title := "Remote Step v1"
		if n >= 2 {
			title = "Remote Step v2"
		}
		return &remote.MuxFrame{
			OK: true,
			Payload: map[string]any{
				"steps": []map[string]any{
					{"status": "in_progress", "title": title},
				},
				"initial_md": "# 动态 TTL 验证\n",
			},
		}, nil
	}

	// 1. Initial fetch while DONE (idle).
	resp1, raw1 := doHTTP(t, "GET", d.URL()+"/api/sessions/w-ttl/inspector", d.Token, nil, nil)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("1st GET inspector: %d %s", resp1.StatusCode, string(raw1))
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 remote call, got %d", calls.Load())
	}

	// Backdate fetchedAt to 10s ago: still fresh under idle 60s TTL, expired under active 5s TTL.
	tenSecAgo := time.Now().Add(-10 * time.Second)
	d.remoteInspectorMu.Lock()
	d.remoteInspectorCache["w-ttl"].fetchedAt = tenSecAgo
	d.remoteInspectorCache["w-ttl"].stepsFetchedAt = tenSecAgo
	d.remoteInspectorMu.Unlock()

	// Also backdate persisted steps.json so it's not newer than tenSecAgo.
	stepsPath := filepath.Join(wDir, "steps.json")
	_ = os.Chtimes(stepsPath, tenSecAgo.Add(-time.Second), tenSecAgo.Add(-time.Second))

	// 2. While still DONE, 10s-old cache is fresh (60s idle TTL) -> no remote call.
	resp2, raw2 := doHTTP(t, "GET", d.URL()+"/api/sessions/w-ttl/inspector", d.Token, nil, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("2nd GET inspector: %d %s", resp2.StatusCode, string(raw2))
	}
	if calls.Load() != 1 {
		t.Fatalf("expected idle cache hit at 10s age, got %d remote calls", calls.Load())
	}

	// 3. Worker transitions from DONE -> PROGRESS (active): dynamic 5s TTL immediately expires 10s-old cache!
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["w-ttl"]["status"] = "PROGRESS"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	resp3, raw3 := doHTTP(t, "GET", d.URL()+"/api/sessions/w-ttl/inspector", d.Token, nil, nil)
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("3rd GET inspector: %d %s", resp3.StatusCode, string(raw3))
	}
	if calls.Load() != 2 {
		t.Fatalf("expected active transition to immediately switch to 5s TTL and refresh, got %d calls", calls.Load())
	}
	var insp3 map[string]any
	if err := json.Unmarshal(raw3, &insp3); err != nil {
		t.Fatal(err)
	}
	steps3, _ := insp3["steps"].([]any)
	if len(steps3) != 1 || steps3[0].(map[string]any)["title"] != "Remote Step v2" {
		t.Fatalf("expected refreshed Remote Step v2, got %+v", insp3["steps"])
	}

	// 4. Write a newer local steps.json (ModTime > cached.fetchedAt) -> cached Remote Step v2 must NOT overwrite it.
	d.remoteInspectorMu.Lock()
	fetchedAt := d.remoteInspectorCache["w-ttl"].fetchedAt
	d.remoteInspectorMu.Unlock()

	newerLocal := `[{"status":"done","title":"Local Newer Step"}]` + "\n"
	if err := os.WriteFile(stepsPath, []byte(newerLocal), 0o600); err != nil {
		t.Fatal(err)
	}
	newerMT := fetchedAt.Add(2 * time.Second)
	if err := os.Chtimes(stepsPath, newerMT, newerMT); err != nil {
		t.Fatal(err)
	}

	resp4, raw4 := doHTTP(t, "GET", d.URL()+"/api/sessions/w-ttl/inspector", d.Token, nil, nil)
	if resp4.StatusCode != http.StatusOK {
		t.Fatalf("4th GET inspector: %d %s", resp4.StatusCode, string(raw4))
	}
	if calls.Load() != 2 {
		t.Fatalf("expected cache hit (still within 5s TTL), got %d calls", calls.Load())
	}
	var insp4 map[string]any
	if err := json.Unmarshal(raw4, &insp4); err != nil {
		t.Fatal(err)
	}
	steps4, _ := insp4["steps"].([]any)
	if len(steps4) != 1 || steps4[0].(map[string]any)["title"] != "Local Newer Step" {
		t.Fatalf("expected newer local steps.json preserved over stale cache, got %+v", insp4["steps"])
	}
	goal4, _ := insp4["goal"].(map[string]any)
	if goal4 == nil || goal4["title"] != "动态 TTL 验证" {
		t.Fatalf("expected cached remote goal still applied alongside newer local steps, got %+v", insp4["goal"])
	}

	// 5. Conversely, an older local steps.json (ModTime < cached.fetchedAt) IS overwritten by cached steps.
	staleLocal := `[{"status":"pending","title":"Local Stale Step"}]` + "\n"
	if err := os.WriteFile(stepsPath, []byte(staleLocal), 0o600); err != nil {
		t.Fatal(err)
	}
	olderMT := fetchedAt.Add(-5 * time.Second)
	if err := os.Chtimes(stepsPath, olderMT, olderMT); err != nil {
		t.Fatal(err)
	}

	resp5, raw5 := doHTTP(t, "GET", d.URL()+"/api/sessions/w-ttl/inspector", d.Token, nil, nil)
	if resp5.StatusCode != http.StatusOK {
		t.Fatalf("5th GET inspector: %d %s", resp5.StatusCode, string(raw5))
	}
	var insp5 map[string]any
	if err := json.Unmarshal(raw5, &insp5); err != nil {
		t.Fatal(err)
	}
	steps5, _ := insp5["steps"].([]any)
	if len(steps5) != 1 || steps5[0].(map[string]any)["title"] != "Remote Step v2" {
		t.Fatalf("expected cached Remote Step v2 to override older local steps.json, got %+v", insp5["steps"])
	}
}

func TestSessionContextEndpointRealMetricsEmptyAndAuth(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, "claude-cfg")
	projDir := filepath.Join(claudeDir, "projects", "demo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)

	line := `{"type":"assistant","timestamp":"2026-12-30T07:00:00Z","message":{"id":"msg-ctx-1","model":"claude-sonnet-4-6","usage":{"input_tokens":10000,"cache_creation_input_tokens":6000,"cache_creation":{"ephemeral_5m_input_tokens":4000,"ephemeral_1h_input_tokens":2000},"cache_read_input_tokens":84000,"output_tokens":2000}}}` + "\n"
	if err := os.WriteFile(filepath.Join(projDir, "worker-ctx-sid.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := registry.New(home)
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["w-metrics"] = registry.Worker{
			"name":    "w-metrics",
			"agent":   "claude",
			"model":   "claude-sonnet-4-6",
			"status":  "PROGRESS",
			"session": "worker-ctx-sid",
		}
		r.Workers["w-empty"] = registry.Worker{
			"name":   "w-empty",
			"agent":  "agy",
			"model":  "gemini-4-neon-high",
			"status": "STARTING",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:             home,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableRemoteMux: true,
	})
	if err != nil {
		t.Fatalf("New daemon: %v", err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	defer func() { _ = d.Stop() }()

	// 1. Unauthorized request -> 401
	unauthResp, _ := doHTTP(t, "GET", d.URL()+"/api/sessions/w-metrics/context", "", nil, nil)
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthResp.StatusCode)
	}

	// 2. Worker with real Claude JSONL usage -> full metrics, remaining tokens, 5m/1h split, cost, session_id
	resp, raw := doHTTP(t, "GET", d.URL()+"/api/sessions/w-metrics/context", d.Token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /context w-metrics: %d %s", resp.StatusCode, string(raw))
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["ok"] != true || payload["has_data"] != true {
		t.Fatalf("expected ok=true has_data=true, got %+v", payload)
	}
	if payload["session"] != "w-metrics" || payload["session_id"] != "worker-ctx-sid" {
		t.Fatalf("unexpected session/session_id: %+v", payload)
	}
	if payload["context_tokens"] != float64(100000) || payload["context_window"] != float64(200000) || payload["remaining_tokens"] != float64(100000) {
		t.Fatalf("unexpected context numbers: %+v", payload)
	}
	if payload["context_pct"] != float64(50) || payload["cache_hit_rate"] != float64(84) {
		t.Fatalf("unexpected pct/cache_hit: %+v", payload)
	}
	if payload["estimated_cost_usd"] != float64(0.1122) {
		t.Fatalf("expected estimated_cost_usd=0.1122, got %v", payload["estimated_cost_usd"])
	}
	bd, _ := payload["token_breakdown"].(map[string]any)
	if bd == nil || bd["cache_creation_5m_tokens"] != float64(4000) || bd["cache_creation_1h_tokens"] != float64(2000) {
		t.Fatalf("expected 5m/1h breakdown, got %+v", payload["token_breakdown"])
	}

	// 3. Worker with no usage data yet -> 200 OK with has_data=false and nil metrics (never fabricated)
	respEmpty, rawEmpty := doHTTP(t, "GET", d.URL()+"/api/sessions/w-empty/context", d.Token, nil, nil)
	if respEmpty.StatusCode != http.StatusOK {
		t.Fatalf("GET /context w-empty: %d %s", respEmpty.StatusCode, string(rawEmpty))
	}
	var emptyPayload map[string]any
	if err := json.Unmarshal(rawEmpty, &emptyPayload); err != nil {
		t.Fatal(err)
	}
	if emptyPayload["has_data"] != false || emptyPayload["context_pct"] != nil || emptyPayload["token_breakdown"] != nil {
		t.Fatalf("expected empty context metrics, got %+v", emptyPayload)
	}
	if emptyPayload["model"] != "gemini-4-neon-high" || emptyPayload["engine"] != "agy" {
		t.Fatalf("expected model/engine preserved on empty context, got %+v", emptyPayload)
	}

	// 4. GET /api/state exposes session_id on workers too
	stateResp, stateRaw := doHTTP(t, "GET", d.URL()+"/api/state", d.Token, nil, nil)
	if stateResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/state: %d %s", stateResp.StatusCode, string(stateRaw))
	}
	var statePayload map[string]any
	if err := json.Unmarshal(stateRaw, &statePayload); err != nil {
		t.Fatal(err)
	}
	sessions, _ := statePayload["sessions"].([]any)
	foundWorkerSID := false
	for _, s := range sessions {
		sm, _ := s.(map[string]any)
		if sm["name"] == "w-metrics" && sm["session_id"] == "worker-ctx-sid" {
			foundWorkerSID = true
		}
	}
	if !foundWorkerSID {
		t.Fatalf("expected w-metrics session_id in /api/state sessions, got %+v", sessions)
	}
}
