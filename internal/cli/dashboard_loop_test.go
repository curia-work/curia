package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/secretary"
)

func TestDashLoopEngineSkipsUnchangedStaticPanes(t *testing.T) {
	for _, tc := range []struct {
		what     string
		fileName string
	}{
		{"queue", "queue.md"},
		{"notices", "notices.md"},
		{"reminders", "reminders.json"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			home := t.TempDir()
			backingPath := filepath.Join(home, tc.fileName)
			if err := os.WriteFile(backingPath, []byte("initial content\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			renderCalls := 0
			eng := &dashLoopEngine{
				home:    home,
				what:    tc.what,
				noColor: true,
				renderFn: func(what string, opts secretary.DashRenderOptions) secretary.DashViewResult {
					renderCalls++
					return secretary.DashViewResult{
						Top:   opts.Top,
						Frame: what + ":frame",
					}
				},
				spendTTL:  dashSpendRefreshTTL,
				aliveTTL:  dashAliveRefreshTTL,
				statusAge: dashStatusAgeRefreshTTL,
			}

			base := time.Date(2026, 12, 28, 1, 0, 0, 0, time.Local)
			opened := map[string]bool{}

			// Initial force draw renders once.
			r0 := eng.step(base, 60, 12, 0, opened, true)
			if !r0.Rendered || !r0.WriteOut || renderCalls != 1 {
				t.Fatalf("initial draw expected 1 render, got rendered=%v writeOut=%v calls=%d", r0.Rendered, r0.WriteOut, renderCalls)
			}

			// 10 subsequent 2s ticks with unchanged files must NOT re-parse or re-render.
			for i := 1; i <= 10; i++ {
				ri := eng.step(base.Add(time.Duration(i*2)*time.Second), 60, 12, 0, opened, false)
				if ri.Rendered || ri.WriteOut {
					t.Fatalf("tick %d unexpectedly re-rendered static %s pane", i, tc.what)
				}
			}
			if renderCalls != 1 {
				t.Fatalf("expected 1 total render across 10 unchanged ticks, got %d", renderCalls)
			}

			// Modifying the backing file triggers an immediate re-render.
			if err := os.WriteFile(backingPath, []byte("updated content with more bytes\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			rMod := eng.step(base.Add(22*time.Second), 60, 12, 0, opened, false)
			if !rMod.Rendered || renderCalls != 2 {
				t.Fatalf("expected re-render after %s change, got rendered=%v calls=%d", tc.fileName, rMod.Rendered, renderCalls)
			}

			// Changing scroll offset (top) triggers re-render.
			rScroll := eng.step(base.Add(24*time.Second), 60, 12, 3, opened, false)
			if !rScroll.Rendered || renderCalls != 3 {
				t.Fatalf("expected re-render after scroll top change, got rendered=%v calls=%d", rScroll.Rendered, renderCalls)
			}

			// Toggling opened map triggers re-render.
			opened["item-1"] = true
			rOpen := eng.step(base.Add(26*time.Second), 60, 12, 3, opened, false)
			if !rOpen.Rendered || renderCalls != 4 {
				t.Fatalf("expected re-render after opened state change, got rendered=%v calls=%d", rOpen.Rendered, renderCalls)
			}

			// Changing terminal dimensions triggers re-render.
			rResize := eng.step(base.Add(28*time.Second), 80, 20, 3, opened, false)
			if !rResize.Rendered || !rResize.WriteOut || renderCalls != 5 {
				t.Fatalf("expected re-render after resize, got rendered=%v writeOut=%v calls=%d", rResize.Rendered, rResize.WriteOut, renderCalls)
			}
		})
	}
}

func TestDashLoopEngineStatusDirtyCheckAndTTLs(t *testing.T) {
	home := t.TempDir()
	regPath := filepath.Join(home, "registry.json")
	if err := os.WriteFile(regPath, []byte(`{"workers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	wDir := filepath.Join(home, "workers", "alpha")
	if err := os.MkdirAll(wDir, 0o755); err != nil {
		t.Fatal(err)
	}

	renderCalls := 0
	spendCalls := 0
	aliveCalls := 0
	aliveMap := map[string]bool{"@1": true}

	eng := &dashLoopEngine{
		home:    home,
		what:    "status",
		noColor: true,
		renderFn: func(what string, opts secretary.DashRenderOptions) secretary.DashViewResult {
			renderCalls++
			return secretary.DashViewResult{
				Top:   opts.Top,
				Frame: "status:" + opts.SpendLine,
			}
		},
		spendFn: func(now time.Time) string {
			spendCalls++
			return "Today $1.00"
		},
		aliveFn: func() map[string]bool {
			aliveCalls++
			return aliveMap
		},
		spendTTL:  dashSpendRefreshTTL,
		aliveTTL:  dashAliveRefreshTTL,
		statusAge: dashStatusAgeRefreshTTL,
	}

	base := time.Date(2026, 12, 28, 1, 0, 0, 0, time.Local)
	opened := map[string]bool{}

	// t=0s: initial force draw
	r0 := eng.step(base, 60, 12, 0, opened, true)
	if !r0.Rendered || renderCalls != 1 || spendCalls != 1 || aliveCalls != 1 {
		t.Fatalf("t=0 unexpected counts: render=%d spend=%d alive=%d", renderCalls, spendCalls, aliveCalls)
	}

	// t=2s..18s: unchanged files, spend TTL (60s) not expired, age TTL (20s) not expired -> 0 extra renders!
	for sec := 2; sec <= 18; sec += 2 {
		ri := eng.step(base.Add(time.Duration(sec)*time.Second), 60, 12, 0, opened, false)
		if ri.Rendered {
			t.Fatalf("t=%ds unexpectedly re-rendered status pane", sec)
		}
	}
	if renderCalls != 1 || spendCalls != 1 {
		t.Fatalf("expected 1 render and 1 spend call before 20s, got render=%d spend=%d", renderCalls, spendCalls)
	}

	// t=20s: relative age refresh fires once; spend still cached (60s TTL).
	rAge := eng.step(base.Add(20*time.Second), 60, 12, 0, opened, false)
	if !rAge.Rendered || renderCalls != 2 || spendCalls != 1 {
		t.Fatalf("t=20s expected age refresh render without spend refresh: render=%d spend=%d", renderCalls, spendCalls)
	}

	// t=22s: creating worker busy marker triggers immediate re-render.
	if err := os.WriteFile(filepath.Join(wDir, "busy"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	rBusy := eng.step(base.Add(22*time.Second), 60, 12, 0, opened, false)
	if !rBusy.Rendered || renderCalls != 3 {
		t.Fatalf("t=22s expected immediate re-render on worker busy file creation: render=%d", renderCalls)
	}

	// t=60s: spend TTL expires -> spendFn called a second time.
	_ = eng.step(base.Add(60*time.Second), 60, 12, 0, opened, false)
	if spendCalls != 2 {
		t.Fatalf("t=60s expected spendFn refresh at 60s TTL, got spendCalls=%d", spendCalls)
	}
}
