package lifecycle

import (
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/umb"
)

func TestStartingThreeMinuteStallVsProgressTwentyMinuteStall(t *testing.T) {
	home := t.TempDir()
	clk := &fakeClock{now: time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)}

	umbStore, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer umbStore.Close()

	regStore := registry.New(home)
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["w-start"] = registry.Worker{
			"status":     "STARTING",
			"started_at": clk.Now().Format(time.RFC3339),
			"window":     "@10",
		}
		reg.Workers["w-prog"] = registry.Worker{
			"status":     "PROGRESS",
			"started_at": clk.Now().Format(time.RFC3339),
			"window":     "@11",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	sched := NewScheduler(SchedulerOptions{
		Home:                   home,
		Clock:                  clk,
		UMB:                    umbStore,
		Registry:               regStore,
		StartingStallThreshold: DefaultStartingStallThreshold, // 3m
		StallThreshold:         DefaultStallThreshold,         // 20m
		WindowLivenessCheck: func(_ string, w registry.Worker) WindowCheckResult {
			return WindowCheckResult{Status: WindowStatusAlive, Window: w.String("window")}
		},
	})

	// T+2m59s: neither worker should alert yet.
	clk.Advance(2*time.Minute + 59*time.Second)
	s0 := sched.Tick()
	if len(s0.StalledWorkers) != 0 {
		t.Fatalf("expected 0 stalled workers before 3m, got %+v", s0.StalledWorkers)
	}

	// T+3m01s: STARTING worker MUST alert immediately with urgent [curia 异常], PROGRESS must NOT!
	clk.Advance(2 * time.Second)
	s1 := sched.Tick()
	if len(s1.StalledWorkers) != 1 || s1.StalledWorkers[0] != "w-start" {
		t.Fatalf("expected only w-start stalled at 3m, got %+v", s1.StalledWorkers)
	}

	evs, err := umbStore.ListEvents("secretary", nil, 0, 20)
	if err != nil || len(evs) != 1 {
		t.Fatalf("expected 1 secretary UMB alert, got len=%d err=%v", len(evs), err)
	}
	if evs[0].Kind != "error" || evs[0].Priority != "urgent" || !strings.Contains(evs[0].Text, "STARTING") {
		t.Fatalf("expected urgent error STARTING alert, got kind=%q prio=%q text=%q", evs[0].Kind, evs[0].Priority, evs[0].Text)
	}
	if !strings.Contains(evs[0].Text, "[curia 异常]") && !strings.Contains(evs[0].Text, "[curia error]") {
		t.Fatalf("expected [curia 异常]/[curia error] tag in alert, got %q", evs[0].Text)
	}

	// T+10m: w-start deduped; w-prog still under 20m threshold.
	clk.Advance(7 * time.Minute)
	s2 := sched.Tick()
	if len(s2.StalledWorkers) != 0 {
		t.Fatalf("expected 0 new stalls at 10m, got %+v", s2.StalledWorkers)
	}

	// T+20m01s: PROGRESS worker crosses 20m threshold AND STARTING worker triggers its 15m repeat escalation (17m after 3m alert).
	clk.Advance(10 * time.Minute)
	s3 := sched.Tick()
	gotStalled := map[string]bool{}
	for _, n := range s3.StalledWorkers {
		gotStalled[n] = true
	}
	if len(s3.StalledWorkers) != 2 || !gotStalled["w-prog"] || !gotStalled["w-start"] {
		t.Fatalf("expected w-prog (20m) and w-start (15m repeat) stalled at 20m, got %+v", s3.StalledWorkers)
	}
}

func TestPaneDeadNonZeroExitAndFastStartingInterval(t *testing.T) {
	// 1. ParseTmuxWindowCheckOutput distinguishes pane_dead non-zero exit vs alive.
	resDead := ParseTmuxWindowCheckOutput("@1|sec|0|0\n@2|w-crash|1|137\n", "", "@2", "gpu-box")
	if resDead.Status != WindowStatusPaneDead || resDead.Host != "gpu-box" || !strings.Contains(resDead.Detail, "137") {
		t.Fatalf("expected pane_dead with exit 137, got %+v", resDead)
	}
	resAlive := ParseTmuxWindowCheckOutput("@1|sec|0|0\n@2|w-ok|0|0\n", "", "@2", "")
	if resAlive.Status != WindowStatusAlive {
		t.Fatalf("expected alive, got %+v", resAlive)
	}

	// 2. Scheduler immediately emits [curia 异常] urgent alert on pane_dead and uses 4s interval while STARTING exists.
	home := t.TempDir()
	clk := &fakeClock{now: time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)}
	umbStore, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer umbStore.Close()
	regStore := registry.New(home)
	_ = regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["w-deadpane"] = registry.Worker{
			"status":     "STARTING",
			"host":       "remote-1",
			"started_at": clk.Now().Format(time.RFC3339),
			"window":     "@44",
		}
		return nil
	})

	sched := NewScheduler(SchedulerOptions{
		Home:                  home,
		Clock:                 clk,
		UMB:                   umbStore,
		Registry:              regStore,
		CheckInterval:         15 * time.Second,
		StartingCheckInterval: 4 * time.Second,
		WindowLivenessCheck: func(_ string, _ registry.Worker) WindowCheckResult {
			return WindowCheckResult{
				Status: WindowStatusPaneDead,
				Host:   "remote-1",
				Window: "@44",
				Detail: "pane exited with status 1",
			}
		},
	})

	if wait := sched.nextWaitDuration(); wait != 4*time.Second {
		t.Fatalf("expected fast 4s wait while STARTING worker present, got %v", wait)
	}

	sum := sched.Tick()
	if len(sum.WindowAlerts) != 1 || sum.WindowAlerts[0].Reason != WindowStatusPaneDead {
		t.Fatalf("expected 1 pane_dead alert, got %+v", sum.WindowAlerts)
	}
	evs, _ := umbStore.ListEvents("secretary", nil, 0, 10)
	if len(evs) != 1 || evs[0].Kind != "error" || evs[0].Priority != "urgent" || !strings.Contains(evs[0].Text, "status 1") {
		t.Fatalf("unexpected UMB pane_dead alert: %+v", evs)
	}

	// Once no STARTING worker remains, nextWaitDuration returns normal 15s CheckInterval.
	_ = regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["w-deadpane"]["status"] = "DONE"
		return nil
	})
	if wait := sched.nextWaitDuration(); wait != 15*time.Second {
		t.Fatalf("expected normal 15s wait when no STARTING worker exists, got %v", wait)
	}
}

func TestStartingStallUsesWokenAtAfterWake(t *testing.T) {
	home := t.TempDir()
	wakeAt := time.Date(2026, 12, 27, 5, 0, 0, 0, time.UTC)
	clk := &fakeClock{now: wakeAt}

	umbStore, err := umb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer umbStore.Close()

	regStore := registry.New(home)
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["w-woken"] = registry.Worker{
			"status":         "STARTING",
			"started_at":     wakeAt.Add(-2 * time.Hour).Format(time.RFC3339),
			"last_report_at": wakeAt.Add(-1 * time.Hour).Format(time.RFC3339),
			"woken_at":       wakeAt.Format(time.RFC3339),
			"window":         "@50",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	sched := NewScheduler(SchedulerOptions{
		Home:                   home,
		Clock:                  clk,
		UMB:                    umbStore,
		Registry:               regStore,
		StartingStallThreshold: DefaultStartingStallThreshold,
		StallThreshold:         DefaultStallThreshold,
		WindowLivenessCheck: func(_ string, w registry.Worker) WindowCheckResult {
			return WindowCheckResult{Status: WindowStatusAlive, Window: w.String("window")}
		},
	})

	// T+4s and T+2m59s after wake: MUST NOT false-alarm based on old pre-shelve started_at/last_report_at!
	clk.Advance(4 * time.Second)
	if s := sched.Tick(); len(s.StalledWorkers) != 0 {
		t.Fatalf("unexpected false STARTING stall 4s after wake: %+v", s.StalledWorkers)
	}
	clk.Advance(2*time.Minute + 55*time.Second)
	if s := sched.Tick(); len(s.StalledWorkers) != 0 {
		t.Fatalf("unexpected false STARTING stall 2m59s after wake: %+v", s.StalledWorkers)
	}

	// T+3m01s after wake: still STARTING with no new report -> MUST alert!
	clk.Advance(2 * time.Second)
	s := sched.Tick()
	if len(s.StalledWorkers) != 1 || s.StalledWorkers[0] != "w-woken" {
		t.Fatalf("expected w-woken STARTING stall at 3m01s after wake, got %+v", s.StalledWorkers)
	}
}
