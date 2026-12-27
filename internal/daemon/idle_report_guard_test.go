package daemon

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/registry"
)

type daemonFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *daemonFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *daemonFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestDaemonLifecycleWiresIdleUnreportedAndEscalation(t *testing.T) {
	home := t.TempDir()
	start := time.Date(2026, 12, 27, 13, 15, 0, 0, time.UTC)
	clk := &daemonFakeClock{now: start}

	paneState := lifecycle.PaneStateWorking
	paneTail := "go test ./...\n⣯ Working..."

	d, err := New(Options{
		Home:             home,
		Port:             0,
		DisableUDS:       true,
		DisableFSWatch:   true,
		DisableLifecycle: true, // drive ticks deterministically via d.Lifecycle.Tick()
		DisableRemoteMux: true,
		DisableWorkbench: true,
		Clock:            clk,
		WindowLivenessCheck: func(_ string, w registry.Worker) lifecycle.WindowCheckResult {
			return lifecycle.WindowCheckResult{Status: lifecycle.WindowStatusAlive, Host: w.String("host"), Window: w.String("window")}
		},
		PaneStateCheck: func(_ context.Context, _ string, w registry.Worker) lifecycle.PaneSnapshot {
			return lifecycle.PaneSnapshot{
				State: paneState,
				Host:  w.String("host_alias"),
				Tail:  paneTail,
			}
		},
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	defer d.Stop()

	if err := d.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["rem-worker-1"] = registry.Worker{
			"status":     "STARTING",
			"agent":      "agy",
			"host":       "user@remote-host",
			"host_alias": "remote-host",
			"started_at": start.Format(time.RFC3339),
			"window":     "@0",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// T+3m: 1st STARTING stall alert (working)
	clk.Advance(3 * time.Minute)
	s1 := d.Lifecycle.Tick()
	if len(s1.StalledWorkers) != 1 || len(s1.IdleUnreportedWorkers) != 0 {
		t.Fatalf("T+3m expected 1 stall and 0 idle, got %+v", s1)
	}

	// T+18m (+15m): repeat escalation fires even while still working!
	clk.Advance(15 * time.Minute)
	s2 := d.Lifecycle.Tick()
	if len(s2.StalledWorkers) != 1 {
		t.Fatalf("T+18m expected repeat STARTING escalation, got %+v", s2)
	}

	// T+25m: worker finishes PR and becomes idle at prompt without calling curia report.
	paneState = lifecycle.PaneStateIdle
	paneTail = "Opened PR #42\nAll tests passed.\n> "
	clk.Advance(7 * time.Minute)
	s3 := d.Lifecycle.Tick()
	if len(s3.IdleUnreportedWorkers) != 0 {
		t.Fatalf("1st idle tick should wait for 2nd consecutive idle, got %+v", s3)
	}

	// T+26m (+60s): 2nd consecutive idle -> IMMEDIATE urgent idle_unreported alert!
	clk.Advance(60 * time.Second)
	s4 := d.Lifecycle.Tick()
	if len(s4.IdleUnreportedWorkers) != 1 || s4.IdleUnreportedWorkers[0] != "rem-worker-1" {
		t.Fatalf("2nd consecutive idle must emit idle_unreported, got %+v", s4)
	}

	evs, err := d.UMB.ListEvents("secretary", nil, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 3 {
		t.Fatalf("expected 3 UMB alerts (3m stall, 18m escalation, 26m idle_unreported), got %d", len(evs))
	}
	last := evs[len(evs)-1]
	if last.Subtype != "idle_unreported" || last.Priority != "urgent" || !strings.Contains(last.Text, "[remote-host]") || !strings.Contains(last.Text, "Opened PR #42") {
		t.Fatalf("unexpected idle_unreported event: %+v", last)
	}
}

func TestDaemonRemotePaneFallbackNegativeCacheBackoff(t *testing.T) {
	home := t.TempDir()
	d, err := New(Options{
		Home:             home,
		Port:             0,
		DisableUDS:       true,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableRemoteMux: false,
		DisableWorkbench: true,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	defer d.Stop()

	// Seed an active negative-cache backoff entry and verify checkWorkersPaneStateBatch
	// returns immediately (zero SSH dial delay!) with PaneStateUnknown.
	d.remotePaneBackoffMu.Lock()
	d.remotePaneBackoff["offline-host"] = time.Now().Add(60 * time.Second)
	d.remotePaneBackoffMu.Unlock()

	t0 := time.Now()
	res := d.checkWorkersPaneStateBatch(context.Background(), map[string]registry.Worker{
		"w-off": {
			"status":     "STARTING",
			"agent":      "agy",
			"host":       "user@offline-host",
			"host_alias": "offline-host",
			"window":     "@1",
		},
	})
	if elapsed := time.Since(t0); elapsed > 500*time.Millisecond {
		t.Fatalf("backed-off offline host should skip SSH dial immediately, took %v", elapsed)
	}
	if res["w-off"].State != lifecycle.PaneStateUnknown || res["w-off"].Host != "offline-host" {
		t.Fatalf("unexpected result for backed-off host: %+v", res["w-off"])
	}
}
