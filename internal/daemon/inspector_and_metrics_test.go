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
