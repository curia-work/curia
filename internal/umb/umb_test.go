package umb

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUmbSqliteWALConcurrentAndLegacySync(t *testing.T) {
	home := t.TempDir()
	st, err := Open(home)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	mode, err := st.JournalMode()
	if err != nil {
		t.Fatalf("JournalMode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}

	// Pub/Sub 0ms wakeup test.
	gotCh := make(chan Event, 16)
	unsub := st.Subscribe("secretary", func(ev Event) {
		gotCh <- ev
	})
	defer unsub()

	// Concurrent publishers + readers under -race.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, err := st.Publish(fmt.Sprintf("concurrent msg %d", idx), PublishOptions{
				Source:          "worker:w1",
				Target:          "secretary",
				Kind:            "notice",
				EnforceACL:      true,
				WriteLegacyFile: true,
			})
			if err != nil {
				t.Errorf("publish %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	// Verify all 12 delivered to Pub/Sub immediately.
	for i := 0; i < 12; i++ {
		select {
		case <-gotCh:
		case <-time.After(1 * time.Second):
			t.Fatalf("timed out waiting for pubsub event %d", i)
		}
	}

	evs, err := st.ListEvents("secretary", []string{"new"}, 0, 100)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evs) != 12 {
		t.Fatalf("len(evs)=%d, want 12", len(evs))
	}

	// ACL check: peer worker -> peer worker denied by default.
	if _, _, err := st.Publish("secret", PublishOptions{
		Source:     "worker:a",
		Target:     "worker:b",
		EnforceACL: true,
	}); err == nil {
		t.Fatalf("expected ACL error for peer worker messaging")
	}

	// Mark delivered & acked.
	if n, err := st.MarkDelivered([]int64{evs[0].ID}, "conv-1"); err != nil || n != 1 {
		t.Fatalf("MarkDelivered: n=%d err=%v", n, err)
	}
	if n, err := st.MarkAcked([]int64{evs[0].ID}); err != nil || n != 1 {
		t.Fatalf("MarkAcked: n=%d err=%v", n, err)
	}

	// Seed a legacy file directly and verify SyncFromLegacyEvents imports it.
	evDir := filepath.Join(home, "events")
	_ = os.MkdirAll(evDir, 0o755)
	legacyPath := filepath.Join(evDir, "000999.json")
	if err := os.WriteFile(legacyPath, []byte(`{"id":999,"at":"2026-12-22T10:00:00Z","kind":"notice","status":"new","fp":"legacy-fp-999","text":"LEGACY_SEEDED","to":"secretary"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	imp, err := st.SyncFromLegacyEvents(home, "secretary")
	if err != nil {
		t.Fatalf("SyncFromLegacyEvents: %v", err)
	}
	if imp != 1 {
		t.Fatalf("imported=%d, want 1", imp)
	}

	// Large payload offload test.
	big := strings.Repeat("A", BlobOffloadBytes+512)
	bigEv, inserted, err := st.Publish(big, PublishOptions{Target: "secretary", Source: "system"})
	if err != nil || !inserted {
		t.Fatalf("big publish: inserted=%v err=%v", inserted, err)
	}
	if bigEv.PayloadRef == nil || *bigEv.PayloadRef == "" {
		t.Fatalf("expected payload_ref for oversized event")
	}
	if _, err := os.Stat(*bigEv.PayloadRef); err != nil {
		t.Fatalf("blob file missing: %v", err)
	}
}

func TestDoorbellWakeup(t *testing.T) {
	home := t.TempDir()
	dl := NewDoorbellListener(home)
	if !dl.Active() {
		t.Fatalf("doorbell listener not active")
	}
	defer dl.Close()

	done := make(chan bool, 1)
	go func() {
		done <- dl.Wait(2 * time.Second)
	}()

	time.Sleep(15 * time.Millisecond)
	t0 := time.Now()
	if !RingDoorbell(home) {
		t.Fatalf("RingDoorbell returned false")
	}
	select {
	case rung := <-done:
		if !rung {
			t.Fatalf("Wait returned false")
		}
		if elapsed := time.Since(t0); elapsed > 200*time.Millisecond {
			t.Fatalf("doorbell wakeup too slow: %v", elapsed)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("doorbell timed out")
	}
}

func TestConcurrentPublishAndLegacySyncNoDuplicates(t *testing.T) {
	home := t.TempDir()
	st, err := Open(home)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const nEvents = 20
	var wg sync.WaitGroup

	// Concurrent publishers writing both SQLite WAL and legacy events/NNNNNN.json.
	for i := 0; i < nEvents; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ev, _, err := st.Publish(fmt.Sprintf("dual-write-event-%02d", idx), PublishOptions{
				Source:          "worker:w1",
				Target:          "secretary",
				Kind:            "notice",
				WriteLegacyFile: true,
			})
			if err != nil {
				t.Errorf("publish %d: %v", idx, err)
				return
			}
			if idx%3 == 0 {
				_, _ = st.MarkDelivered([]int64{ev.ID}, "conv-race")
			}
		}(i)
	}

	// Concurrent SyncFromLegacyEvents racing with dual-write publishes.
	for j := 0; j < 6; j++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 10; k++ {
				if _, err := st.SyncFromLegacyEvents(home, "secretary"); err != nil {
					t.Errorf("SyncFromLegacyEvents: %v", err)
				}
				time.Sleep(2 * time.Millisecond)
			}
		}()
	}

	wg.Wait()

	// Final sync after burst.
	if _, err := st.SyncFromLegacyEvents(home, "secretary"); err != nil {
		t.Fatalf("final SyncFromLegacyEvents: %v", err)
	}

	all, err := st.ListEvents("secretary", nil, 0, 200)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(all) != nEvents {
		t.Fatalf("expected exactly %d events with zero duplicates, got %d", nEvents, len(all))
	}
	// Verify every event has a non-nil unique legacy_file_id.
	seenLegacy := map[int64]bool{}
	for _, ev := range all {
		if ev.LegacyFileID == nil {
			t.Fatalf("event %d missing legacy_file_id", ev.ID)
		}
		if seenLegacy[*ev.LegacyFileID] {
			t.Fatalf("duplicate legacy_file_id %d", *ev.LegacyFileID)
		}
		seenLegacy[*ev.LegacyFileID] = true
	}

	// Steady-state incremental cache check after 60ms settle window.
	time.Sleep(60 * time.Millisecond)
	imp1, err := st.SyncFromLegacyEvents(home, "secretary")
	if err != nil || imp1 != 0 {
		t.Fatalf("settled sync 1: imp=%d err=%v", imp1, err)
	}
	imp2, err := st.SyncFromLegacyEvents(home, "secretary")
	if err != nil || imp2 != 0 {
		t.Fatalf("settled sync 2 (fast O(1) cache): imp=%d err=%v", imp2, err)
	}
}

func TestIsDesktopUserEventAndRequeueEvents(t *testing.T) {
	cases := []struct {
		name string
		ev   Event
		want bool
	}{
		{"workbench_chat", Event{To: "secretary", From: "user:workbench", Kind: "user_message"}, true},
		{"api_send", Event{To: "secretary", From: "user:api", Kind: "user_message"}, true},
		{"review_bundle", Event{To: "secretary", From: "user:review", Kind: "review_bundle"}, true},
		{"decision_reply", Event{To: "secretary", From: "user:daemon", Kind: "notice"}, true},
		{"bare_user", Event{To: "secretary", From: "user", Kind: "user_message"}, true},
		{"worker_report", Event{To: "secretary", From: "worker:w1", Kind: "notice"}, false},
		{"system_alert", Event{To: "secretary", From: "system", Kind: "error"}, false},
		{"lifecycle_reminder", Event{To: "secretary", From: "system:lifecycle", Kind: "notice"}, false},
		{"plugin", Event{To: "secretary", From: "plugin", Kind: "notice"}, false},
		{"worker_target", Event{To: "worker:w1", From: "user:api", Kind: "user_message"}, false},
		{"spoofed_system_kind", Event{To: "secretary", From: "system", Kind: "user_message"}, false},
		{"user_error_kind", Event{To: "secretary", From: "user:workbench", Kind: "error"}, false},
	}
	for _, tc := range cases {
		if got := IsDesktopUserEvent(tc.ev); got != tc.want {
			t.Errorf("%s: IsDesktopUserEvent(%+v) = %v, want %v", tc.name, tc.ev, got, tc.want)
		}
	}

	home := t.TempDir()
	st, err := Open(home)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ev, _, err := st.Publish("requeue me", PublishOptions{
		Source: "user:workbench", Target: "secretary", Kind: "user_message",
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if _, err := st.MarkDelivered([]int64{ev.ID}, "conv-rq"); err != nil {
		t.Fatalf("MarkDelivered: %v", err)
	}
	n, err := st.RequeueEvents([]int64{ev.ID})
	if err != nil || n != 1 {
		t.Fatalf("RequeueEvents: n=%d err=%v", n, err)
	}
	evs, err := st.ListEvents("secretary", []string{"new"}, 0, 10)
	if err != nil || len(evs) != 1 || evs[0].RetryCount != 1 || evs[0].ConvID != "" || evs[0].DeliveredAt != nil {
		t.Fatalf("unexpected requeued event: %+v err=%v", evs, err)
	}
}
