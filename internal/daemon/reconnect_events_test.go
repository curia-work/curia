package daemon

import (
	"fmt"
	"net/url"
	"testing"
	"time"
)

func TestEventHubSubscribeResetsWhenSinceIDExceedsCurSeq(t *testing.T) {
	hub := NewEventHub(0)

	// 1. Fresh hub (curSeq == 0), stale client reconnects with since_id=500.
	stale := int64(500)
	sub, curSeq, replay, unsub := hub.Subscribe(nil, &stale)
	defer unsub()

	if curSeq != 0 {
		t.Fatalf("expected curSeq=0, got %d", curSeq)
	}
	if !sub.reset {
		t.Fatalf("expected sub.reset=true when since_id (%d) > curSeq (%d)", stale, curSeq)
	}
	if sub.lastSeq != 0 {
		t.Fatalf("expected sub.lastSeq reset to 0, got %d", sub.lastSeq)
	}
	if len(replay) != 0 {
		t.Fatalf("expected empty replay on fresh hub, got %d", len(replay))
	}

	// Subsequent new events (seq 1, 2, 3) must be queued and not dropped.
	hub.Broadcast("ev.one", map[string]any{"n": 1}, "")
	hub.Broadcast("ev.two", map[string]any{"n": 2}, "")
	hub.Broadcast("ev.three", map[string]any{"n": 3}, "")

	for wantSeq := int64(1); wantSeq <= 3; wantSeq++ {
		select {
		case ev := <-sub.sendCh:
			if ev.Seq != wantSeq {
				t.Fatalf("expected seq %d, got %d", wantSeq, ev.Seq)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for seq %d", wantSeq)
		}
	}

	// 2. Restarted hub already has seq=3, stale client reconnects with since_id=500.
	sub2, curSeq2, replay2, unsub2 := hub.Subscribe(nil, &stale)
	defer unsub2()

	if curSeq2 != 3 {
		t.Fatalf("expected curSeq=3, got %d", curSeq2)
	}
	if !sub2.reset {
		t.Fatalf("expected sub2.reset=true when since_id (%d) > curSeq (%d)", stale, curSeq2)
	}
	if sub2.lastSeq != 0 {
		t.Fatalf("expected sub2.lastSeq=0, got %d", sub2.lastSeq)
	}
	if len(replay2) != 3 || replay2[0].Seq != 1 || replay2[2].Seq != 3 {
		t.Fatalf("expected full replay [1..3], got %+v", replay2)
	}

	// 3. Normal reconnect with valid since_id=1 <= curSeq=3 does not trigger reset.
	valid := int64(1)
	sub3, curSeq3, replay3, unsub3 := hub.Subscribe(nil, &valid)
	defer unsub3()

	if curSeq3 != 3 {
		t.Fatalf("expected curSeq=3, got %d", curSeq3)
	}
	if sub3.reset {
		t.Fatalf("expected sub3.reset=false for valid since_id=%d <= curSeq=%d", valid, curSeq3)
	}
	if sub3.lastSeq != 1 {
		t.Fatalf("expected sub3.lastSeq=1, got %d", sub3.lastSeq)
	}
	if len(replay3) != 2 || replay3[0].Seq != 2 || replay3[1].Seq != 3 {
		t.Fatalf("expected replay [2, 3], got %+v", replay3)
	}
}

func TestWSEventsSinceIDInversionAndDaemonInstanceID(t *testing.T) {
	home := t.TempDir()

	startDaemon := func() *Daemon {
		t.Helper()
		d, err := New(Options{
			Home:                   home,
			Host:                   "127.0.0.1",
			Port:                   0,
			DisableUDS:             true,
			DisableFSWatch:         true,
			DisableLifecycle:       true,
			DisableRemoteMux:       true,
			DisableWorkbench:       true,
			DisableAgyQuotaRefresh: true,
			StateThrottle:          0,
		})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}
		if err := d.Start(t.Context()); err != nil {
			t.Fatalf("daemon.Start: %v", err)
		}
		return d
	}

	// Instance 1: verify hello includes daemon_instance_id and no reset on normal connect.
	d1 := startDaemon()
	if d1.InstanceID == "" {
		_ = d1.Stop()
		t.Fatalf("expected non-empty InstanceID on daemon 1")
	}

	ws1 := dialTestWS(t, d1.URL(), "/ws/events?token="+url.QueryEscape(d1.Token), nil)
	h1 := ws1.recvJSON(t, 3*time.Second)
	if h1["type"] != "hello" {
		_ = d1.Stop()
		t.Fatalf("expected hello frame, got %+v", h1)
	}
	p1, _ := h1["payload"].(map[string]any)
	inst1, _ := p1["daemon_instance_id"].(string)
	if inst1 == "" || inst1 != d1.InstanceID {
		_ = d1.Stop()
		t.Fatalf("expected hello daemon_instance_id=%q, got %+v", d1.InstanceID, p1)
	}
	if resetVal, ok := p1["reset"].(bool); ok && resetVal {
		_ = d1.Stop()
		t.Fatalf("did not expect reset=true on initial connect: %+v", p1)
	}
	ws1.Close()
	_ = d1.Stop()

	// Instance 2 (simulating daemon restart where seq resets to 0):
	d2 := startDaemon()
	defer d2.Stop()

	if d2.InstanceID == "" || d2.InstanceID == inst1 {
		t.Fatalf("expected fresh unique daemon_instance_id after restart, got d1=%q d2=%q", inst1, d2.InstanceID)
	}

	// Case A: Reconnect with stale since_id=500 when curSeq=0 -> reset=true and new seq=1 delivered!
	ws2 := dialTestWS(t, d2.URL(), fmt.Sprintf("/ws/events?token=%s&since_id=500", url.QueryEscape(d2.Token)), nil)
	defer ws2.Close()

	h2 := ws2.recvJSON(t, 3*time.Second)
	if h2["type"] != "hello" {
		t.Fatalf("expected hello on reconnect, got %+v", h2)
	}
	p2, _ := h2["payload"].(map[string]any)
	if gotInst, _ := p2["daemon_instance_id"].(string); gotInst != d2.InstanceID {
		t.Fatalf("expected daemon_instance_id=%q, got %+v", d2.InstanceID, p2)
	}
	if resetVal, _ := p2["reset"].(bool); !resetVal {
		t.Fatalf("expected hello payload.reset=true when since_id(500) > curSeq(0), got %+v", p2)
	}

	// Emit new event seq=1 and verify it is delivered immediately (not silently dropped).
	d2.Events.Broadcast("post.restart.event", map[string]any{"msg": "hello-after-restart"}, "secretary")
	ev1 := ws2.recvJSON(t, 3*time.Second)
	if ev1["type"] != "post.restart.event" {
		t.Fatalf("expected post.restart.event after cursor reset, got %+v", ev1)
	}
	if seq := int64(ev1["seq"].(float64)); seq != 1 {
		t.Fatalf("expected seq=1, got %d", seq)
	}

	// Emit seq=2 before another stale client connects.
	d2.Events.Broadcast("post.restart.event2", map[string]any{"msg": "second"}, "secretary")
	ev2 := ws2.recvJSON(t, 3*time.Second)
	if seq := int64(ev2["seq"].(float64)); seq != 2 {
		t.Fatalf("expected seq=2, got %d", seq)
	}

	// Case B: Stale client connects with since_id=500 when curSeq=2 -> reset=true, replays [1, 2], receives live [3].
	ws3 := dialTestWS(t, d2.URL(), fmt.Sprintf("/ws/events?token=%s&since_id=500", url.QueryEscape(d2.Token)), nil)
	defer ws3.Close()

	h3 := ws3.recvJSON(t, 3*time.Second)
	p3, _ := h3["payload"].(map[string]any)
	if resetVal, _ := p3["reset"].(bool); !resetVal {
		t.Fatalf("expected reset=true when since_id(500) > curSeq(2), got %+v", p3)
	}
	r1 := ws3.recvJSON(t, 3*time.Second)
	r2 := ws3.recvJSON(t, 3*time.Second)
	if int64(r1["seq"].(float64)) != 1 || int64(r2["seq"].(float64)) != 2 {
		t.Fatalf("expected replayed seqs 1 and 2, got %+v and %+v", r1, r2)
	}
	d2.Events.Broadcast("post.restart.live", map[string]any{"msg": "live-3"}, "secretary")
	r3 := ws3.recvJSON(t, 3*time.Second)
	if r3["type"] != "post.restart.live" || int64(r3["seq"].(float64)) != 3 {
		t.Fatalf("expected live seq=3 event after reset replay, got %+v", r3)
	}
}
