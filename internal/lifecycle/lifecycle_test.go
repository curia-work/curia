package lifecycle

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func TestCronParserAndNextAfter(t *testing.T) {
	// Leap year month-end L: Feb 29, 2024 vs Feb 28, 2025
	spec, err := ParseCron("0 9 L 2 *")
	if err != nil {
		t.Fatalf("ParseCron L: %v", err)
	}
	next2024, err := spec.NextAfter(time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if next2024.Day() != 29 || next2024.Month() != 2 || next2024.Hour() != 9 {
		t.Fatalf("expected 2024-02-29 09:00, got %v", next2024)
	}
	next2025, err := spec.NextAfter(next2024)
	if err != nil {
		t.Fatal(err)
	}
	if next2025.Year() != 2025 || next2025.Month() != 2 || next2025.Day() != 28 {
		t.Fatalf("expected 2025-02-28 09:00, got %v", next2025)
	}

	// Impossible dates MUST be rejected up front.
	for _, bad := range []string{"0 9 31 2 *", "0 9 31 4 *", "bad cron", "60 * * * *"} {
		if _, err := ParseCron(bad); err == nil {
			t.Fatalf("expected error for invalid cron %q", bad)
		}
	}

	// Weekday names & Sunday=7
	specDow, err := ParseCron("30 14 * * MON-FRI")
	if err != nil {
		t.Fatalf("ParseCron MON-FRI: %v", err)
	}
	// 2026-12-26 is Saturday -> next should be Monday 2026-12-28 14:30
	nxt, err := specDow.NextAfter(time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if nxt.Weekday() != time.Monday || nxt.Hour() != 14 || nxt.Minute() != 30 {
		t.Fatalf("expected Monday 14:30, got %v (%v)", nxt, nxt.Weekday())
	}
}

func TestSchedulerDeterministicRemindersStallAndWrapup(t *testing.T) {
	home := t.TempDir()
	clk := &fakeClock{now: time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)}

	umbStore, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer umbStore.Close()

	regStore := registry.New(home)
	// Seed three workers: one WORKING (will stall), one DONE (will trigger wrapup), one dead.
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["w-stall"] = registry.Worker{
			"status":     "WORKING",
			"started_at": clk.Now().Format(time.RFC3339),
			"window":     "@1",
		}
		reg.Workers["w-done"] = registry.Worker{
			"status":         "DONE",
			"started_at":     clk.Now().Format(time.RFC3339),
			"last_report_at": clk.Now().Format(time.RFC3339),
			"window":         "@2",
		}
		reg.Workers["w-dead"] = registry.Worker{
			"status":     "WORKING",
			"started_at": clk.Now().Format(time.RFC3339),
			"window":     "@3",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	aliveMap := map[string]bool{"w-stall": true, "w-done": true, "w-dead": false}
	var events []string
	var evMu sync.Mutex

	sched := NewScheduler(SchedulerOptions{
		Home:            home,
		Clock:           clk,
		UMB:             umbStore,
		Registry:        regStore,
		StallThreshold:  20 * time.Minute,
		WrapupThreshold: 30 * time.Minute,
		LivenessCheck: func(name string, _ registry.Worker) bool {
			return aliveMap[name]
		},
		OnEvent: func(eventType string, _ map[string]any) {
			evMu.Lock()
			events = append(events, eventType)
			evMu.Unlock()
		},
	})

	// Add a one-shot reminder (+5m) and a recurring reminder (+10m every 10m)
	r1, _, err := sched.Reminders().Add("5m", "secretary", "Check build", "", "")
	if err != nil {
		t.Fatal(err)
	}
	r2, _, err := sched.Reminders().Add("10m", "secretary", "Periodic sweep", "10m", "")
	if err != nil {
		t.Fatal(err)
	}

	// T+0: only w-dead triggers watchdog; no reminders due yet.
	s0 := sched.Tick()
	if len(s0.FiredReminders) != 0 {
		t.Fatalf("unexpected early reminders: %+v", s0.FiredReminders)
	}
	if len(s0.DeadWorkers) != 1 || s0.DeadWorkers[0] != "w-dead" {
		t.Fatalf("expected w-dead watchdog alert, got %+v", s0.DeadWorkers)
	}

	// T+5m: r1 fires (one-shot); w-dead is NOT re-alerted (dedup).
	clk.Advance(5 * time.Minute)
	s1 := sched.Tick()
	if len(s1.FiredReminders) != 1 || s1.FiredReminders[0] != r1.ID {
		t.Fatalf("expected %s to fire, got %+v", r1.ID, s1.FiredReminders)
	}
	if len(s1.DeadWorkers) != 0 {
		t.Fatalf("expected deduped dead worker alert, got %+v", s1.DeadWorkers)
	}

	// T+10m: r2 fires and reschedules to T+20m.
	clk.Advance(5 * time.Minute)
	s2 := sched.Tick()
	if len(s2.FiredReminders) != 1 || s2.FiredReminders[0] != r2.ID {
		t.Fatalf("expected %s to fire, got %+v", r2.ID, s2.FiredReminders)
	}

	// T+20m: r2 fires AGAIN, and w-stall triggers stall alert!
	clk.Advance(10 * time.Minute)
	s3 := sched.Tick()
	if len(s3.FiredReminders) != 1 || s3.FiredReminders[0] != r2.ID {
		t.Fatalf("expected recurring %s to fire again, got %+v", r2.ID, s3.FiredReminders)
	}
	if len(s3.StalledWorkers) != 1 || s3.StalledWorkers[0] != "w-stall" {
		t.Fatalf("expected w-stall alert, got %+v", s3.StalledWorkers)
	}

	// T+35m: w-done triggers auto-wrapup alert!
	clk.Advance(15 * time.Minute)
	s4 := sched.Tick()
	if len(s4.WrapupWorkers) != 1 || s4.WrapupWorkers[0] != "w-done" {
		t.Fatalf("expected w-done wrapup alert, got %+v", s4.WrapupWorkers)
	}

	// Verify UMB persisted the alerts.
	evs, err := umbStore.ListEvents("secretary", nil, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) < 5 {
		t.Fatalf("expected >= 5 UMB events from lifecycle, got %d", len(evs))
	}

	// Start/Stop goroutine cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	sched.Start(ctx)
	sched.Wake()
	cancel()
	sched.Stop()
}

func TestParseTmuxWindowCheckOutput(t *testing.T) {
	// Alive window
	res := ParseTmuxWindowCheckOutput("@1|secretary\n@2|worker-a\n", "", "@2", "")
	if res.Status != WindowStatusAlive {
		t.Fatalf("expected alive, got %+v", res)
	}
	// Window gone while tmux server still alive
	res = ParseTmuxWindowCheckOutput("@1|secretary\n", "", "@2", "gpu-box")
	if res.Status != WindowStatusGone || res.Host != "gpu-box" {
		t.Fatalf("expected window_gone on gpu-box, got %+v", res)
	}
	// Remote/local tmux server crashed or unreachable
	for _, errMsg := range []string{
		"no server running on /tmp/tmux-1001/default",
		"lost server",
		"failed to connect to server",
		"tmux control stream disconnected: eof",
	} {
		res = ParseTmuxWindowCheckOutput("", errMsg, "@3", "remote-1")
		if res.Status != WindowStatusServerDown {
			t.Fatalf("errMsg=%q: expected tmux_server_down, got %+v", errMsg, res)
		}
	}
}

func TestWindowVanishedAndRemoteTmuxServerDownAlerts(t *testing.T) {
	home := t.TempDir()
	clk := &fakeClock{now: time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)}

	umbStore, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer umbStore.Close()

	regStore := registry.New(home)
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["local-starting"] = registry.Worker{
			"status":     "STARTING",
			"started_at": clk.Now().Format(time.RFC3339),
			"window":     "@10",
		}
		reg.Workers["local-progress"] = registry.Worker{
			"status":     "PROGRESS",
			"started_at": clk.Now().Format(time.RFC3339),
			"window":     "@11",
		}
		reg.Workers["remote-starting"] = registry.Worker{
			"status":     "STARTING",
			"host":       "dev-gpu",
			"started_at": clk.Now().Format(time.RFC3339),
			"window":     "@20",
		}
		reg.Workers["remote-progress"] = registry.Worker{
			"status":     "PROGRESS",
			"host":       "dev-cpu",
			"started_at": clk.Now().Format(time.RFC3339),
			"window":     "@21",
		}
		reg.Workers["done-closed"] = registry.Worker{
			"status":     "DONE",
			"started_at": clk.Now().Format(time.RFC3339),
			"window":     "@30",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	probeState := map[string]WindowCheckResult{
		"local-starting":  {Status: WindowStatusGone, Window: "@10", Detail: "window @10 closed"},
		"local-progress":  {Status: WindowStatusAlive, Window: "@11"},
		"remote-starting": {Status: WindowStatusServerDown, Host: "dev-gpu", Window: "@20", Detail: "no server running"},
		"remote-progress": {Status: WindowStatusGone, Host: "dev-cpu", Window: "@21", Detail: "window @21 missing"},
		"done-closed":     {Status: WindowStatusGone, Window: "@30"},
	}

	var mu sync.Mutex
	var emitted []map[string]any

	sched := NewScheduler(SchedulerOptions{
		Home:     home,
		Clock:    clk,
		UMB:      umbStore,
		Registry: regStore,
		WindowLivenessCheck: func(name string, _ registry.Worker) WindowCheckResult {
			return probeState[name]
		},
		OnEvent: func(eventType string, payload map[string]any) {
			mu.Lock()
			cp := map[string]any{"event": eventType}
			for k, v := range payload {
				cp[k] = v
			}
			emitted = append(emitted, cp)
			mu.Unlock()
		},
	})

	// Tick 1: local-starting (window_gone), remote-starting (tmux_server_down), remote-progress (window_gone)
	// MUST immediately alert secretary; done-closed and alive local-progress MUST NOT alert!
	s1 := sched.Tick()
	if len(s1.WindowAlerts) != 3 {
		t.Fatalf("expected 3 window alerts, got %d: %+v", len(s1.WindowAlerts), s1.WindowAlerts)
	}
	byWorker := map[string]WindowAlert{}
	for _, a := range s1.WindowAlerts {
		byWorker[a.Worker] = a
	}
	if byWorker["local-starting"].Reason != WindowStatusGone {
		t.Fatalf("expected local-starting window_gone, got %+v", byWorker["local-starting"])
	}
	if byWorker["remote-starting"].Reason != WindowStatusServerDown || byWorker["remote-starting"].Host != "dev-gpu" {
		t.Fatalf("expected remote-starting tmux_server_down on dev-gpu, got %+v", byWorker["remote-starting"])
	}
	if byWorker["remote-progress"].Reason != WindowStatusGone || byWorker["remote-progress"].Host != "dev-cpu" {
		t.Fatalf("expected remote-progress window_gone on dev-cpu, got %+v", byWorker["remote-progress"])
	}
	if _, bad := byWorker["done-closed"]; bad {
		t.Fatalf("DONE worker must not trigger STARTING/PROGRESS window-vanished alert")
	}

	// Tick 2: Dedup prevents duplicate alerts for unchanged vanished windows.
	s2 := sched.Tick()
	if len(s2.WindowAlerts) != 0 {
		t.Fatalf("expected 0 duplicate window alerts on tick 2, got %+v", s2.WindowAlerts)
	}

	// Tick 3: local-progress window now disappears -> alerts immediately!
	probeState["local-progress"] = WindowCheckResult{Status: WindowStatusGone, Window: "@11"}
	s3 := sched.Tick()
	if len(s3.WindowAlerts) != 1 || s3.WindowAlerts[0].Worker != "local-progress" {
		t.Fatalf("expected local-progress alert on tick 3, got %+v", s3.WindowAlerts)
	}

	// Verify UMB high-priority secretary notifications were persisted.
	evs, err := umbStore.ListEvents("secretary", nil, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 4 {
		t.Fatalf("expected 4 secretary UMB alerts, got %d", len(evs))
	}
	for _, ev := range evs {
		if ev.Kind != "error" || ev.Priority != "urgent" || ev.WakePolicy != "immediate" {
			t.Fatalf("expected error/urgent/immediate UMB alert, got kind=%q priority=%q wake=%q text=%q", ev.Kind, ev.Priority, ev.WakePolicy, ev.Text)
		}
	}
}

func TestSchedulerStopDoesNotBlockOnSlowBatchProbe(t *testing.T) {
	home := t.TempDir()
	regStore := registry.New(home)
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["w-slow"] = registry.Worker{
			"status":     "STARTING",
			"started_at": time.Now().UTC().Format(time.RFC3339),
			"window":     "@9",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	probeEntered := make(chan struct{}, 1)
	sched := NewScheduler(SchedulerOptions{
		Home:     home,
		Registry: regStore,
		BatchWindowLivenessCheck: func(ctx context.Context, workers map[string]registry.Worker) map[string]WindowCheckResult {
			select {
			case probeEntered <- struct{}{}:
			default:
			}
			// Simulate slow tmux probe that respects ctx cancellation.
			<-ctx.Done()
			return nil
		},
	})

	sched.Start(context.Background())
	select {
	case <-probeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for batch probe to start")
	}

	t0 := time.Now()
	sched.Stop()
	if time.Since(t0) > 500*time.Millisecond {
		t.Fatalf("Scheduler.Stop() blocked for %v on slow probe", time.Since(t0))
	}
}
