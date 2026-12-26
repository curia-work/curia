package statusline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestStatuslineMatchesGoldenParity(t *testing.T) {
	home := t.TempDir()
	payload := map[string]any{
		"conversation_id": "conv-parity-1",
		"cycle_mode":      "auto",
		"model":           map[string]any{"id": "gemini-4-neon-high", "display_name": "Gemini 4 Neon (High)"},
		"task_count":      2,
		"terminal_width":  120,
		"context_window": map[string]any{
			"used_percentage":     18,
			"context_window_size": 1000000,
			"current_usage": map[string]any{
				"input_tokens":            20000,
				"output_tokens":           4000,
				"cache_read_input_tokens": 160000,
			},
			"total_input_tokens":  50000,
			"total_output_tokens": 12000,
		},
		"cost": map[string]any{"total_usd": 0.42},
		"quota": map[string]any{
			"5h": map[string]any{"remaining_fraction": 0.75, "reset_in_seconds": 3600},
			"7d": map[string]any{"remaining_fraction": 0.60, "reset_in_seconds": 86400},
		},
	}
	rawBytes, _ := json.Marshal(payload)

	r := NewRenderer()
	goRes := r.RenderRaw(string(rawBytes), Options{
		Home:       home,
		NoColor:    true,
		TTLSeconds: 0,
	}, false)

	// Static Golden fixture captured from bin/curia-agy-statusline (zero python3 runtime dependency).
	const wantGolden = "auto · Gemini 4 Neon (High) · 2 tasks │ ctx 18% │ ⛁ 89%\n" +
		"5h ▰▰▰▰▰▰▱▱ 75% ⟳1h00m │ 7d ▰▰▰▰▰▱▱▱ 60% ⟳1d0h │ ↑20k ↓4k ⛁160k │ $0.42"
	if goRes.Output != wantGolden {
		t.Fatalf("statusline output mismatch vs Golden fixture:\n--- want ---\n%q\n--- got ---\n%q", wantGolden, goRes.Output)
	}

	// Narrow terminal falls back cleanly while preserving essential fields.
	narrowPayload := map[string]any{
		"conversation_id": "conv-narrow",
		"cycle_mode":      "auto",
		"model":           map[string]any{"id": "gemini-4-neon-high", "display_name": "Gemini 4 Neon (High)"},
		"task_count":      1,
		"terminal_width":  48,
		"context_window":  map[string]any{"used_percentage": 15},
		"cost":            map[string]any{"total_usd": 0.25},
	}
	narrowBytes, _ := json.Marshal(narrowPayload)
	narrowRes := r.RenderRaw(string(narrowBytes), Options{
		Home:       home,
		NoColor:    true,
		TTLSeconds: 0,
	}, false)
	if !strings.Contains(narrowRes.Output, "ctx 15%") || !strings.Contains(narrowRes.Output, "$0.25") {
		t.Fatalf("unexpected narrow statusline output: %q", narrowRes.Output)
	}

	// Verify holding events-watch.lock decrements task_count 2 -> 1 task.
	lockPath := filepath.Join(home, "events-watch.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Flock(int(lf.Fd()), unix.LOCK_UN) }()

	lockedRes := r.RenderRaw(string(rawBytes), Options{
		Home:       home,
		NoColor:    true,
		TTLSeconds: 0,
	}, false)
	if !lockedRes.WatchRunning {
		t.Fatalf("expected WatchRunning=true when lock held")
	}
	if !strings.Contains(lockedRes.Output, "1 task") || strings.Contains(lockedRes.Output, "2 tasks") {
		t.Fatalf("expected 1 task in output, got: %q", lockedRes.Output)
	}

	// Verify in-memory cache hit on second call with TTL > 0.
	c1 := r.RenderRaw(string(rawBytes), Options{Home: home, NoColor: true, TTLSeconds: 10}, false)
	c2 := r.RenderRaw(string(rawBytes), Options{Home: home, NoColor: true, TTLSeconds: 10}, false)
	if c1.CacheHit {
		t.Fatalf("first call should be cache miss")
	}
	if !c2.CacheHit || c2.Output != c1.Output {
		t.Fatalf("second call should be cache hit with identical output: c1=%+v c2=%+v", c1, c2)
	}
}
