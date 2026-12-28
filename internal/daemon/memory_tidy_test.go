package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
)

type tidyFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *tidyFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *tidyFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func makeSecretaryLiveViaStateFile(t *testing.T, home string) {
	t.Helper()
	livePID := spawnTaggedDummyProc(t, "agy-secretary-watch")
	stateJSON := fmt.Sprintf(`{"pid":%d,"session_id":"sec-live-1","status":"idle"}`, livePID)
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), []byte(stateJSON), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryTidySecretaryExitedReturns409AndDoesNotAutostart(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var autostartCalls atomic.Int32
	d := startTestDaemon(t, Options{
		Home: home,
		StartSecretaryFn: func(context.Context, string) error {
			autostartCalls.Add(1)
			return nil
		},
	})

	// 1. Clean home -> EXITED -> 409 secretary_not_running
	resp, raw := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on exited secretary, got %d: %s", resp.StatusCode, string(raw))
	}
	var errBody map[string]any
	if err := json.Unmarshal(raw, &errBody); err != nil {
		t.Fatalf("unmarshal 409 body: %v", err)
	}
	if errBody["code"] != "secretary_not_running" {
		t.Fatalf("expected code=secretary_not_running, got %+v", errBody)
	}
	if errBody["ok"] != false {
		t.Fatalf("expected ok=false, got %+v", errBody)
	}

	// 2. Empty-shell state file without live PID -> STILL 409 secretary_not_running
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), []byte(`{"session_id":"stale","status":"idle"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	resp2, raw2 := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, nil, nil)
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for empty-shell state file, got %d: %s", resp2.StatusCode, string(raw2))
	}
	var errBody2 map[string]any
	_ = json.Unmarshal(raw2, &errBody2)
	if errBody2["code"] != "secretary_not_running" {
		t.Fatalf("expected code=secretary_not_running, got %+v", errBody2)
	}

	// Must never cold-start a blank secretary or publish UMB events
	if autostartCalls.Load() != 0 {
		t.Fatalf("expected 0 autostart calls, got %d", autostartCalls.Load())
	}
	evs, err := d.UMB.ListEvents("secretary", nil, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected 0 UMB events when secretary is EXITED, got %d", len(evs))
	}
}

func TestMemoryTidyDispatchesWithRotateWhenNoActiveWorkers(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	makeSecretaryLiveViaStateFile(t, home)

	d := startTestDaemon(t, Options{Home: home})

	// Seed only inactive workers (SHELVED, DONE, CLOSED, ARCHIVED, EXITED, FAILED) -> active_workers must be 0
	if err := d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["w-shelved"] = registry.Worker{"status": "SHELVED", "agent": "claude"}
		r.Workers["w-done"] = registry.Worker{"status": "DONE", "agent": "claude"}
		r.Workers["w-closed"] = registry.Worker{"status": "CLOSED", "agent": "claude"}
		r.Workers["w-archived"] = registry.Worker{"status": "ARCHIVED", "agent": "claude"}
		r.Workers["w-exited"] = registry.Worker{"status": "EXITED", "agent": "claude"}
		r.Workers["w-failed"] = registry.Worker{"status": "FAILED", "agent": "claude"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Empty body defaults rotate_session to true
	resp, raw := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", resp.StatusCode, string(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if out["ok"] != true || out["dispatched"] != true || out["rotate_session"] != true || out["will_rotate"] != true || out["session"] != "secretary" {
		t.Fatalf("unexpected tidy response: %+v", out)
	}
	if out["active_workers"] != float64(0) {
		t.Fatalf("expected active_workers=0, got %+v", out["active_workers"])
	}

	// Verify UMB event delivery & Chinese instruction contents
	evs, err := d.UMB.ListEvents("secretary", nil, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 {
		t.Fatalf("expected 1 UMB event for secretary, got %d", len(evs))
	}
	ev := evs[0]
	if ev.From != "user:workbench" || ev.Kind != "user_message" || ev.To != "secretary" {
		t.Fatalf("unexpected UMB event metadata: %+v", ev)
	}
	for _, want := range []string{
		"$CURIA_HOME/memory/*.md",
		"INDEX.md",
		"GEMINI.md",
		"$CURIA_HOME/secretary-notes.md",
		"lessons.md",
		"curia status --active",
		"curia start --new -d",
	} {
		if !strings.Contains(ev.Text, want) {
			t.Fatalf("expected zh rotate instruction to contain %q, got:\n%s", want, ev.Text)
		}
	}
}

func TestMemoryTidyActiveWorkersAndRotateFalseDisableRotation(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	makeSecretaryLiveViaStateFile(t, home)

	clk := &tidyFakeClock{now: time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)}
	d := startTestDaemon(t, Options{
		Home:  home,
		Clock: clk,
	})

	if err := d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["w-prog"] = registry.Worker{"status": "PROGRESS", "agent": "claude"}
		r.Workers["w-wait"] = registry.Worker{"status": "WAITING", "agent": "agy"}
		r.Workers["w-start"] = registry.Worker{"status": "STARTING", "agent": "claude"}
		r.Workers["w-done"] = registry.Worker{"status": "DONE", "agent": "claude"}
		r.Workers["w-shelved"] = registry.Worker{"status": "SHELVED", "agent": "claude"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	resp, raw := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", resp.StatusCode, string(raw))
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out["active_workers"] != float64(3) {
		t.Fatalf("expected active_workers=3, got %+v", out["active_workers"])
	}
	if out["rotate_session"] != true || out["will_rotate"] != false {
		t.Fatalf("expected rotate_session=true will_rotate=false, got %+v", out)
	}

	evs, err := d.UMB.ListEvents("secretary", nil, 0, 10)
	if err != nil || len(evs) != 1 {
		t.Fatalf("expected 1 UMB event, got %d err=%v", len(evs), err)
	}
	if !strings.Contains(evs[0].Text, "绝不换会话") || !strings.Contains(evs[0].Text, "3 个活跃在跑 worker") {
		t.Fatalf("expected zh no-rotate instruction mentioning 3 active workers, got:\n%s", evs[0].Text)
	}

	// Clear active workers, advance clock past cooldown, test explicit rotate_session=false
	if err := d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["w-prog"]["status"] = "DONE"
		r.Workers["w-wait"]["status"] = "DONE"
		r.Workers["w-start"]["status"] = "DONE"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(16 * time.Second)

	resp2, raw2 := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": false}, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK with rotate_session=false, got %d: %s", resp2.StatusCode, string(raw2))
	}
	var out2 map[string]any
	_ = json.Unmarshal(raw2, &out2)
	if out2["active_workers"] != float64(0) || out2["rotate_session"] != false || out2["will_rotate"] != false {
		t.Fatalf("expected active_workers=0 rotate_session=false will_rotate=false, got %+v", out2)
	}
}

func TestMemoryTidyDedupCooldownReturns409(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	makeSecretaryLiveViaStateFile(t, home)

	clk := &tidyFakeClock{now: time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)}
	d := startTestDaemon(t, Options{
		Home:  home,
		Clock: clk,
	})

	// First call succeeds
	resp1, raw1 := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, nil)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first call expected 200, got %d: %s", resp1.StatusCode, string(raw1))
	}

	// Second call within 15s cooldown -> 409 tidy_already_in_progress
	clk.Advance(5 * time.Second)
	resp2, raw2 := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, nil)
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("second call within cooldown expected 409, got %d: %s", resp2.StatusCode, string(raw2))
	}
	var errBody map[string]any
	_ = json.Unmarshal(raw2, &errBody)
	if errBody["code"] != "tidy_already_in_progress" {
		t.Fatalf("expected code=tidy_already_in_progress, got %+v", errBody)
	}

	evs, _ := d.UMB.ListEvents("secretary", nil, 0, 10)
	if len(evs) != 1 {
		t.Fatalf("expected only 1 UMB event during cooldown, got %d", len(evs))
	}

	// Simulate secretary consuming the first event, then advance clock past 15s cooldown -> succeeds again
	if _, err := d.UMB.MarkAcked([]int64{evs[0].ID}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(10 * time.Second)
	resp3, raw3 := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, nil)
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("third call after cooldown expected 200, got %d: %s", resp3.StatusCode, string(raw3))
	}
	evs2, _ := d.UMB.ListEvents("secretary", nil, 0, 10)
	if len(evs2) != 2 {
		t.Fatalf("expected 2 UMB events after cooldown expired, got %d", len(evs2))
	}
}

func TestMemoryTidyEnglishInstructionGeneration(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","language":"en"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	makeSecretaryLiveViaStateFile(t, home)

	clk := &tidyFakeClock{now: time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)}
	d := startTestDaemon(t, Options{Home: home, Clock: clk})

	// 1. No active workers -> English instruction with rotation
	resp, raw := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", resp.StatusCode, string(raw))
	}
	evs, _ := d.UMB.ListEvents("secretary", nil, 0, 10)
	if len(evs) != 1 {
		t.Fatalf("expected 1 event, got %d", len(evs))
	}
	for _, want := range []string{
		"[Memory Tidy Request from Workbench]",
		"STRICTLY DO NOT modify `GEMINI.md`",
		"$CURIA_HOME/secretary-notes.md",
		"lessons.md",
		"curia status --active",
		"curia start --new -d",
	} {
		if !strings.Contains(evs[0].Text, want) {
			t.Fatalf("expected en rotate instruction to contain %q, got:\n%s", want, evs[0].Text)
		}
	}

	// 2. With active worker -> English no-rotate instruction
	if err := d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["w-run"] = registry.Worker{"status": "RUNNING", "agent": "claude"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(20 * time.Second)
	resp2, raw2 := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", resp2.StatusCode, string(raw2))
	}
	evs2, _ := d.UMB.ListEvents("secretary", nil, 0, 10)
	if len(evs2) != 2 {
		t.Fatalf("expected 2 events, got %d", len(evs2))
	}
	latest := evs2[len(evs2)-1]
	if !strings.Contains(latest.Text, "Detected 1 active worker(s)") || !strings.Contains(latest.Text, "Do NOT rotate") {
		t.Fatalf("expected en no-rotate instruction, got:\n%s", latest.Text)
	}
}

func TestMemoryTidySecurityAuthOriginAndV1Alias(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	makeSecretaryLiveViaStateFile(t, home)

	d := startTestDaemon(t, Options{Home: home})

	// 1. Missing Bearer token -> 401
	respNoAuth, _ := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", "", map[string]any{"rotate_session": true}, nil)
	if respNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", respNoAuth.StatusCode)
	}

	// 2. Wrong Bearer token -> 401
	respBadAuth, _ := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", "wrong-token", map[string]any{"rotate_session": true}, nil)
	if respBadAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token, got %d", respBadAuth.StatusCode)
	}

	// 3. Disallowed cross-origin -> 403
	respBadOrigin, _ := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, map[string]string{
		"Origin": "https://evil.example.com",
	})
	if respBadOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed Origin, got %d", respBadOrigin.StatusCode)
	}

	// 4. Non-JSON Content-Type -> 415
	req, err := http.NewRequest("POST", d.URL()+"/api/memory/tidy", strings.NewReader("rotate_session=true"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+d.Token)
	req.Header.Set("Content-Type", "text/plain")
	respCT, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = respCT.Body.Close()
	if respCT.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain Content-Type, got %d", respCT.StatusCode)
	}

	// 5. /api/v1/memory/tidy alias works with valid token + loopback origin
	respV1, rawV1 := doHTTP(t, "POST", d.URL()+"/api/v1/memory/tidy", d.Token, map[string]any{"rotate_session": true}, map[string]string{
		"Origin": "http://127.0.0.1:17830",
	})
	if respV1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /api/v1/memory/tidy, got %d: %s", respV1.StatusCode, string(rawV1))
	}
}

func TestMemoryTidyActiveWorkerStatusesComprehensive(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	makeSecretaryLiveViaStateFile(t, home)

	d := startTestDaemon(t, Options{Home: home})

	if err := d.Registry.Update(func(r *registry.Registry) error {
		// Active / in-flight statuses that MUST prevent session rotation (7 total)
		r.Workers["w-need-decision"] = registry.Worker{"status": "NEED_DECISION", "agent": "claude"}
		r.Workers["w-blocked"] = registry.Worker{"status": "BLOCKED", "agent": "claude"}
		r.Workers["w-wait-perm"] = registry.Worker{"status": "WAITING_PERMISSION", "agent": "claude"}
		r.Workers["w-discuss-st"] = registry.Worker{"status": "DISCUSS", "agent": "claude"}
		r.Workers["w-api-err"] = registry.Worker{"status": "API_ERROR", "agent": "agy"}
		r.Workers["w-empty"] = registry.Worker{"status": "", "agent": "claude"}
		r.Workers["w-discuss-mode"] = registry.Worker{"status": "IDLE", "mode": "discuss", "agent": "claude"}

		// Terminal / inactive statuses that MUST be excluded
		r.Workers["w-done"] = registry.Worker{"status": "DONE", "agent": "claude"}
		r.Workers["w-done-discuss"] = registry.Worker{"status": "DONE", "mode": "discuss", "agent": "claude"}
		r.Workers["w-shelved"] = registry.Worker{"status": "SHELVED", "mode": "discuss", "agent": "claude"}
		r.Workers["w-closed"] = registry.Worker{"status": "CLOSED", "agent": "claude"}
		r.Workers["w-archived"] = registry.Worker{"status": "ARCHIVED", "agent": "claude"}
		r.Workers["w-exited"] = registry.Worker{"status": "EXITED", "agent": "claude"}
		r.Workers["w-failed"] = registry.Worker{"status": "FAILED", "agent": "claude"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	resp, raw := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", resp.StatusCode, string(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out["active_workers"] != float64(7) {
		t.Fatalf("expected active_workers=7, got %+v", out["active_workers"])
	}
	if out["will_rotate"] != false {
		t.Fatalf("expected will_rotate=false when active_workers=7, got %+v", out)
	}
}

type tidyGuardStubTUI struct {
	block atomic.Bool
}

func (s *tidyGuardStubTUI) ProjectScreen(engine, screen string) map[string]any {
	return map[string]any{"status": "idle"}
}

func (s *tidyGuardStubTUI) CheckGuard(session, engine, via, screen string, force bool) *GuardConflict {
	if s.block.Load() {
		return &GuardConflict{
			OK:      false,
			Session: session,
			Via:     via,
			Reason:  "pending_dialog",
			Error:   "secretary has an active prompt dialog",
		}
	}
	return nil
}

func TestMemoryTidyRollbackCooldownOnDeliveryFailure(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	tuiStub := &tidyGuardStubTUI{}
	tuiStub.block.Store(true)
	clk := &tidyFakeClock{now: time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)}
	d := startTestDaemon(t, Options{
		Home:      home,
		Clock:     clk,
		Providers: EngineProviders{TUI: tuiStub},
	})

	// Spawn a live local PTY secretary so deliverToSessionPrepared hits TUI CheckGuard
	if _, err := d.PTYHost.Spawn("secretary", home, []string{"/bin/sh", "-c", "sleep 30"}, nil, 80, 24); err != nil {
		t.Fatalf("spawn secretary PTY: %v", err)
	}
	t.Cleanup(func() { _ = d.PTYHost.Kill("secretary") })

	// 1. First attempt fails delivery with GuardConflict (409) -> cooldown MUST be rolled back
	resp1, raw1 := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, nil)
	if resp1.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on guarded delivery failure, got %d: %s", resp1.StatusCode, string(raw1))
	}
	var errBody map[string]any
	_ = json.Unmarshal(raw1, &errBody)
	if errBody["reason"] != "pending_dialog" {
		t.Fatalf("expected reason=pending_dialog, got %+v", errBody)
	}

	// 2. Clear guard and retry immediately WITHOUT advancing clock -> MUST succeed (not 409 tidy_already_in_progress)
	tuiStub.block.Store(false)
	resp2, raw2 := doHTTP(t, "POST", d.URL()+"/api/memory/tidy", d.Token, map[string]any{"rotate_session": true}, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK after cooldown rollback, got %d: %s", resp2.StatusCode, string(raw2))
	}
	var okBody map[string]any
	_ = json.Unmarshal(raw2, &okBody)
	if okBody["dispatched"] != true || okBody["via"] != "pty" {
		t.Fatalf("unexpected retry response: %+v", okBody)
	}
}
