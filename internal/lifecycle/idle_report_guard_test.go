package lifecycle

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
)

func TestClassifyPaneScreenIdleWorkingWaitingAndEmpty(t *testing.T) {
	agyIdle := strings.Join([]string{
		"● PR created: https://github.com/example/repo/pull/42",
		"All unit tests passed.",
		"────────────────────────────────────────",
		"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)",
		"────────────────────────────────────────",
		"auto · Gemini 4 Neon (High) │ ctx 22%",
	}, "\n")
	snap := ClassifyPaneScreen(agyIdle, "agy")
	if snap.State != PaneStateIdle {
		t.Fatalf("expected agy idle screen -> idle, got %q (tail=%q)", snap.State, snap.Tail)
	}
	if !strings.Contains(snap.Tail, "pull/42") {
		t.Fatalf("expected tail to include recent output, got %q", snap.Tail)
	}

	agyWorking := strings.Join([]string{
		"● Read(src/app.go)",
		"⣯  Generating...",
		"────────────────────────────────────────",
		"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)",
		"────────────────────────────────────────",
	}, "\n")
	if st := ClassifyPaneScreen(agyWorking, "agy").State; st != PaneStateWorking {
		t.Fatalf("expected agy spinner screen -> working, got %q", st)
	}

	agyDialog := strings.Join([]string{
		"Accessing workspace: /workspace/demo-project",
		"Do you trust the contents of this folder?",
		"> 1. Yes, I trust this folder",
		"  2. No, exit",
		"Enter to confirm · Esc to exit",
	}, "\n")
	if st := ClassifyPaneScreen(agyDialog, "agy").State; st != PaneStateWaiting {
		t.Fatalf("expected dialog screen -> waiting, got %q", st)
	}

	if st := ClassifyPaneScreen("   \n\n  ", "agy").State; st != PaneStateUnknown {
		t.Fatalf("expected empty screen -> unknown, got %q", st)
	}

	// Scrolling build output with no prompt box must NOT be falsely classified as idle.
	buildLogs := "Compiling pkg/foo...\nCompiling pkg/bar...\nRunning integration step 4/10...\n"
	if st := ClassifyPaneScreen(buildLogs, "agy").State; st != PaneStateUnknown {
		t.Fatalf("expected plain log output without prompt -> unknown, got %q", st)
	}
}

func TestWatchdogIdleUnreportedConsecutiveDetectionLocalAndRemote(t *testing.T) {
	home := t.TempDir()
	start := time.Date(2026, 12, 27, 13, 15, 0, 0, time.UTC)
	clk := &fakeClock{now: start}

	umbStore, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer umbStore.Close()

	regStore := registry.New(home)
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["rem-worker-1"] = registry.Worker{
			"status":     "STARTING",
			"agent":      "agy",
			"host":       "user@remote-host",
			"host_alias": "remote-host",
			"started_at": start.Format(time.RFC3339),
			"window":     "@0",
		}
		reg.Workers["local-prog"] = registry.Worker{
			"status":         "PROGRESS",
			"agent":          "claude",
			"started_at":     start.Format(time.RFC3339),
			"last_report_at": start.Format(time.RFC3339),
			"window":         "@5",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	probeCalls := 0
	paneStates := map[string]PaneSnapshot{
		"rem-worker-1": {
			State: PaneStateIdle,
			Host:  "remote-host",
			Tail:  "Opened PR #42\nAll tests pass.\n> ",
		},
		"local-prog": {
			State: PaneStateIdle,
			Tail:  "Finished refactoring.\n❯ ",
		},
	}

	sched := NewScheduler(SchedulerOptions{
		Home:                   home,
		Clock:                  clk,
		UMB:                    umbStore,
		Registry:               regStore,
		StartingStallThreshold: 10 * time.Minute, // isolate idle check from 3m stall in this test
		StallThreshold:         20 * time.Minute,
		IdleCheckInterval:      60 * time.Second,
		IdleConsecutiveNeeded:  2,
		IdleRepeatInterval:     15 * time.Minute,
		IdleMinWorkerAge:       45 * time.Second,
		BatchPaneStateCheck: func(_ context.Context, workers map[string]registry.Worker) map[string]PaneSnapshot {
			probeCalls++
			out := map[string]PaneSnapshot{}
			for name := range workers {
				out[name] = paneStates[name]
			}
			return out
		},
	})

	// T+30s (< 45s min age): no probe yet, no alert.
	clk.Advance(30 * time.Second)
	s0 := sched.Tick()
	if probeCalls != 0 || len(s0.IdleUnreportedWorkers) != 0 {
		t.Fatalf("expected 0 probes/alerts before min age, calls=%d idle=%v", probeCalls, s0.IdleUnreportedWorkers)
	}

	// T+60s: 1st consecutive idle observation -> NOT alerting yet.
	clk.Advance(30 * time.Second)
	s1 := sched.Tick()
	if probeCalls != 1 || len(s1.IdleUnreportedWorkers) != 0 {
		t.Fatalf("expected 1 probe and 0 alerts on 1st idle, calls=%d idle=%v", probeCalls, s1.IdleUnreportedWorkers)
	}

	// T+90s (only 30s since last probe): throttled, no new probe!
	clk.Advance(30 * time.Second)
	s2 := sched.Tick()
	if probeCalls != 1 || len(s2.IdleUnreportedWorkers) != 0 {
		t.Fatalf("expected throttled tick at +30s, calls=%d idle=%v", probeCalls, s2.IdleUnreportedWorkers)
	}

	// T+120s (60s since 1st probe): 2nd consecutive idle -> IMMEDIATE urgent [curia 异常] alerts for BOTH!
	clk.Advance(30 * time.Second)
	s3 := sched.Tick()
	if probeCalls != 2 || len(s3.IdleUnreportedWorkers) != 2 {
		t.Fatalf("expected 2 idle-unreported alerts on 2nd consecutive idle, calls=%d idle=%v", probeCalls, s3.IdleUnreportedWorkers)
	}

	evs, err := umbStore.ListEvents("secretary", nil, 0, 20)
	if err != nil || len(evs) != 2 {
		t.Fatalf("expected 2 secretary UMB events, got len=%d err=%v", len(evs), err)
	}
	byText := map[string]umb.Event{}
	for _, ev := range evs {
		if ev.Kind != "error" || ev.Priority != "urgent" || ev.Subtype != "idle_unreported" {
			t.Fatalf("unexpected UMB event metadata: kind=%q prio=%q subtype=%q", ev.Kind, ev.Priority, ev.Subtype)
		}
		if strings.Contains(ev.Text, "rem-worker-1") {
			byText["rem-worker-1"] = ev
		} else if strings.Contains(ev.Text, "local-prog") {
			byText["local-prog"] = ev
		}
	}
	remEv, ok := byText["rem-worker-1"]
	if !ok {
		t.Fatalf("missing remote rem-worker-1 alert: %+v", evs)
	}
	for _, want := range []string{"[curia 异常]", "rem-worker-1", "[remote-host]", "STARTING", "curia report", "Opened PR #42"} {
		if !strings.Contains(remEv.Text, want) {
			t.Fatalf("remote idle alert missing %q: %q", want, remEv.Text)
		}
	}
	locEv, ok := byText["local-prog"]
	if !ok {
		t.Fatalf("missing local-prog alert: %+v", evs)
	}
	for _, want := range []string{"[curia 异常]", "local-prog", "PROGRESS", "Finished refactoring."} {
		if !strings.Contains(locEv.Text, want) {
			t.Fatalf("local idle alert missing %q: %q", want, locEv.Text)
		}
	}

	// T+180s (1m after alert): cooldown (15m) prevents alert storm!
	clk.Advance(60 * time.Second)
	s4 := sched.Tick()
	if len(s4.IdleUnreportedWorkers) != 0 {
		t.Fatalf("expected cooldown to suppress duplicate idle alert, got %v", s4.IdleUnreportedWorkers)
	}

	// T+17m (15m after 1st alert): repeats alert cleanly.
	clk.Advance(14 * time.Minute)
	s5 := sched.Tick()
	if len(s5.IdleUnreportedWorkers) != 2 {
		t.Fatalf("expected repeated idle alert after 15m cooldown, got %v", s5.IdleUnreportedWorkers)
	}
}

func TestWatchdogWorkingResetsIdleConsecutiveCounter(t *testing.T) {
	home := t.TempDir()
	start := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	clk := &fakeClock{now: start}

	umbStore, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer umbStore.Close()

	regStore := registry.New(home)
	_ = regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["w-work"] = registry.Worker{
			"status":     "PROGRESS",
			"started_at": start.Format(time.RFC3339),
			"window":     "@1",
		}
		return nil
	})

	curState := PaneStateIdle
	sched := NewScheduler(SchedulerOptions{
		Home:                  home,
		Clock:                 clk,
		UMB:                   umbStore,
		Registry:              regStore,
		IdleCheckInterval:     60 * time.Second,
		IdleConsecutiveNeeded: 2,
		IdleMinWorkerAge:      -1,
		PaneStateCheck: func(_ context.Context, _ string, _ registry.Worker) PaneSnapshot {
			return PaneSnapshot{State: curState, Tail: "line\n> "}
		},
	})

	// Probe 1: idle (count=1)
	if s := sched.Tick(); len(s.IdleUnreportedWorkers) != 0 {
		t.Fatalf("unexpected alert on 1st idle: %v", s.IdleUnreportedWorkers)
	}
	// Probe 2 (+60s): working -> resets consecutive count to 0!
	curState = PaneStateWorking
	clk.Advance(60 * time.Second)
	if s := sched.Tick(); len(s.IdleUnreportedWorkers) != 0 {
		t.Fatalf("unexpected alert while working: %v", s.IdleUnreportedWorkers)
	}
	// Probe 3 (+60s): idle again (count=1, must NOT alert yet!)
	curState = PaneStateIdle
	clk.Advance(60 * time.Second)
	if s := sched.Tick(); len(s.IdleUnreportedWorkers) != 0 {
		t.Fatalf("expected count reset after working; got premature alert: %v", s.IdleUnreportedWorkers)
	}
	// Probe 4 (+60s): 2nd consecutive idle -> alerts now!
	clk.Advance(60 * time.Second)
	if s := sched.Tick(); len(s.IdleUnreportedWorkers) != 1 {
		t.Fatalf("expected alert on 2nd consecutive idle, got %v", s.IdleUnreportedWorkers)
	}
}

func TestWatchdogStartingStall3mAnd15mRepeatEscalation(t *testing.T) {
	home := t.TempDir()
	start := time.Date(2026, 12, 27, 13, 15, 0, 0, time.UTC)
	clk := &fakeClock{now: start}

	umbStore, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer umbStore.Close()

	regStore := registry.New(home)
	_ = regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["rem-worker-1"] = registry.Worker{
			"status":     "STARTING",
			"host":       "remote-host",
			"started_at": start.Format(time.RFC3339),
			"window":     "@0",
		}
		return nil
	})

	sched := NewScheduler(SchedulerOptions{
		Home:                   home,
		Clock:                  clk,
		UMB:                    umbStore,
		Registry:               regStore,
		StartingStallThreshold: DefaultStartingStallThreshold, // 3m
		StallThreshold:         DefaultStallThreshold,         // 20m
		StallRepeatInterval:    DefaultStallRepeatInterval,    // 15m
		PaneStateCheck: func(_ context.Context, _ string, _ registry.Worker) PaneSnapshot {
			return PaneSnapshot{
				State: PaneStateWorking,
				Host:  "remote-host",
				Tail:  "Running go test ./...\n⣯ Working...",
			}
		},
	})

	// T+3m: 1st STARTING alert
	clk.Advance(3 * time.Minute)
	s1 := sched.Tick()
	if len(s1.StalledWorkers) != 1 {
		t.Fatalf("expected 1st STARTING alert at 3m, got %v", s1.StalledWorkers)
	}

	// T+10m (+7m): still within 15m repeat cooldown -> 0 alerts
	clk.Advance(7 * time.Minute)
	s2 := sched.Tick()
	if len(s2.StalledWorkers) != 0 {
		t.Fatalf("expected 0 alerts at 10m (cooldown), got %v", s2.StalledWorkers)
	}

	// T+18m (+15m since 3m alert): 2nd repeat escalation alert MUST fire!
	clk.Advance(8 * time.Minute)
	s3 := sched.Tick()
	if len(s3.StalledWorkers) != 1 {
		t.Fatalf("expected 2nd escalation alert at 18m, got %v", s3.StalledWorkers)
	}

	// T+33m (+15m since 18m alert): 3rd repeat escalation alert MUST fire!
	clk.Advance(15 * time.Minute)
	s4 := sched.Tick()
	if len(s4.StalledWorkers) != 1 {
		t.Fatalf("expected 3rd escalation alert at 33m, got %v", s4.StalledWorkers)
	}

	// All 3 alerts must be persisted in UMB (never deduped away!) with pane state & tail.
	evs, err := umbStore.ListEvents("secretary", nil, 0, 20)
	if err != nil || len(evs) != 3 {
		t.Fatalf("expected 3 persisted UMB escalation events, got len=%d err=%v", len(evs), err)
	}
	for i, ev := range evs {
		if ev.Kind != "error" || ev.Priority != "urgent" {
			t.Fatalf("event %d expected urgent error, got kind=%q prio=%q", i, ev.Kind, ev.Priority)
		}
		if !strings.Contains(ev.Text, "working") || !strings.Contains(ev.Text, "Running go test") {
			t.Fatalf("event %d missing pane state/tail: %q", i, ev.Text)
		}
	}
	if !strings.Contains(evs[1].Text, "第 2 次提醒") && !strings.Contains(evs[1].Text, "reminder #2") {
		t.Fatalf("2nd escalation missing reminder #2 label: %q", evs[1].Text)
	}
	if !strings.Contains(evs[2].Text, "第 3 次提醒") && !strings.Contains(evs[2].Text, "reminder #3") {
		t.Fatalf("3rd escalation missing reminder #3 label: %q", evs[2].Text)
	}
}

func TestWatchdogNormalReportAndSendResetTimersNoFalseAlarm(t *testing.T) {
	home := t.TempDir()
	start := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	clk := &fakeClock{now: start}

	umbStore, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer umbStore.Close()

	regStore := registry.New(home)
	_ = regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["w-good"] = registry.Worker{
			"status":     "STARTING",
			"started_at": start.Format(time.RFC3339),
			"window":     "@2",
		}
		reg.Workers["w-sent"] = registry.Worker{
			"status":         "PROGRESS",
			"started_at":     start.Add(-25 * time.Minute).Format(time.RFC3339),
			"last_report_at": start.Add(-25 * time.Minute).Format(time.RFC3339),
			"last_sent_at":   start.Format(time.RFC3339),
			"window":         "@3",
		}
		reg.Workers["w-resumed"] = registry.Worker{
			"status":         "PROGRESS",
			"started_at":     start.Add(-30 * time.Minute).Format(time.RFC3339),
			"last_report_at": start.Add(-30 * time.Minute).Format(time.RFC3339),
			"resumed_at":     start.Format(time.RFC3339),
			"window":         "@4",
		}
		return nil
	})

	sched := NewScheduler(SchedulerOptions{
		Home:                   home,
		Clock:                  clk,
		UMB:                    umbStore,
		Registry:               regStore,
		StartingStallThreshold: DefaultStartingStallThreshold,
		StallThreshold:         DefaultStallThreshold,
		IdleCheckInterval:      60 * time.Second,
		IdleConsecutiveNeeded:  2,
		IdleMinWorkerAge:       45 * time.Second,
		PaneStateCheck: func(_ context.Context, _ string, _ registry.Worker) PaneSnapshot {
			return PaneSnapshot{State: PaneStateIdle, Tail: "> "}
		},
	})

	// T+10s: w-sent (just sent message) and w-resumed (just resumed via BackAtWork) must NOT
	// false-alarm stall or idle based on old 25m/30m last_report_at!
	clk.Advance(10 * time.Second)
	if s := sched.Tick(); len(s.StalledWorkers) != 0 || len(s.IdleUnreportedWorkers) != 0 {
		t.Fatalf("unexpected false alarm after send/resume: stalled=%v idle=%v", s.StalledWorkers, s.IdleUnreportedWorkers)
	}

	// T+2m: w-good gets 1st idle observation (count=1), still under 3m stall.
	clk.Advance(1*time.Minute + 50*time.Second)
	if s := sched.Tick(); len(s.IdleUnreportedWorkers) != 0 || len(s.StalledWorkers) != 0 {
		t.Fatalf("unexpected early alert: %+v", s)
	}

	// T+2m30s: w-good reports PROGRESS and w-sent receives another `curia send` -> both reset!
	clk.Advance(30 * time.Second)
	_ = regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["w-good"]["status"] = "PROGRESS"
		reg.Workers["w-good"]["last_report_at"] = clk.Now().Format(time.RFC3339)
		reg.Workers["w-sent"]["last_sent_at"] = clk.Now().Format(time.RFC3339)
		reg.Workers["w-resumed"]["resumed_at"] = clk.Now().Format(time.RFC3339)
		return nil
	})

	// T+3m30s (60s after report/send): zero stalls, zero idle alerts (counters reset!).
	clk.Advance(60 * time.Second)
	s := sched.Tick()
	if len(s.StalledWorkers) != 0 || len(s.IdleUnreportedWorkers) != 0 {
		t.Fatalf("expected timers reset after report/send/resume, got stalled=%v idle=%v", s.StalledWorkers, s.IdleUnreportedWorkers)
	}
}

func TestWatchdogSettledStatusesNeverFalseAlarm(t *testing.T) {
	home := t.TempDir()
	start := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	clk := &fakeClock{now: start}

	umbStore, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer umbStore.Close()

	regStore := registry.New(home)
	_ = regStore.Update(func(reg *registry.Registry) error {
		for _, tc := range []struct {
			name, status, mode string
		}{
			{"w-wait", "WAITING", "task"},
			{"w-ask", "NEED_DECISION", "task"},
			{"w-done", "DONE", "task"},
			{"w-shelved", "SHELVED", "task"},
			{"w-discuss", "PROGRESS", "discuss"},
		} {
			reg.Workers[tc.name] = registry.Worker{
				"status":         tc.status,
				"mode":           tc.mode,
				"started_at":     start.Format(time.RFC3339),
				"last_report_at": start.Format(time.RFC3339),
				"window":         "@9",
			}
		}
		return nil
	})

	sched := NewScheduler(SchedulerOptions{
		Home:                   home,
		Clock:                  clk,
		UMB:                    umbStore,
		Registry:               regStore,
		StartingStallThreshold: DefaultStartingStallThreshold,
		StallThreshold:         DefaultStallThreshold,
		IdleCheckInterval:      60 * time.Second,
		IdleConsecutiveNeeded:  2,
		IdleMinWorkerAge:       -1,
		WrapupThreshold:        0, // isolate stall & idle checks
		PaneStateCheck: func(_ context.Context, _ string, _ registry.Worker) PaneSnapshot {
			return PaneSnapshot{State: PaneStateIdle, Tail: "> "}
		},
	})

	for _, step := range []time.Duration{60 * time.Second, 60 * time.Second, 3 * time.Minute, 20 * time.Minute, 20 * time.Minute} {
		clk.Advance(step)
		s := sched.Tick()
		if len(s.IdleUnreportedWorkers) != 0 {
			t.Fatalf("settled/discuss workers must NEVER fire idle_unreported: %v", s.IdleUnreportedWorkers)
		}
		if len(s.StalledWorkers) != 0 {
			t.Fatalf("settled/discuss workers must NEVER fire stall alert: %v", s.StalledWorkers)
		}
	}
}
