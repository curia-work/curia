package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/registry"
)

func TestPeekCompactsNoiseDedupesAndPreservesRaw(t *testing.T) {
	home := t.TempDir()
	screenFile := filepath.Join(home, "screen.txt")
	longLine := "prefix" + strings.Repeat(" ", 12) + strings.Repeat("x", 260)
	screen := strings.Join([]string{
		"────────────────────────",
		"running step 1",
		"running step 1",
		"  indented    wide          gap",
		longLine,
	}, "\n") + "\n"
	if err := os.WriteFile(screenFile, []byte(screen), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeTmux := filepath.Join(home, "fake-tmux")
	script := `#!/bin/sh
case "$*" in
  *list-windows*) printf '@9\n' ;;
  *capture-pane*) cat "` + screenFile + `" ;;
  *) exit 0 ;;
esac
`
	if err := os.WriteFile(fakeTmux, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(Options{Home: home})
	defer mgr.Shutdown()
	mgr.Tmux = &TmuxRunner{TmuxBin: fakeTmux, Session: "curia-test"}

	if err := mgr.Registry.Update(func(r *registry.Registry) error {
		r.Workers["p1"] = registry.Worker{
			"status": "PROGRESS",
			"agent":  "agy",
			"window": "@9",
			"dir":    home,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	res, err := mgr.Peek(context.Background(), "p1", 10, false)
	if err != nil {
		t.Fatalf("Peek(raw=false): %v", err)
	}
	if len(res.Lines) != 3 {
		t.Fatalf("expected 3 compacted lines (divider removed, duplicate collapsed), got %d: %#v", len(res.Lines), res.Lines)
	}
	if res.Lines[0] != "running step 1" {
		t.Fatalf("line 0 mismatch: %q", res.Lines[0])
	}
	if res.Lines[1] != "  indented  wide  gap" {
		t.Fatalf("expected wide spaces collapsed while preserving short indent, got %q", res.Lines[1])
	}
	if len([]rune(res.Lines[2])) > peekMaxLineRunes || !strings.HasSuffix(res.Lines[2], "…") {
		t.Fatalf("expected long line capped at %d runes with ellipsis, got len=%d (%q)", peekMaxLineRunes, len([]rune(res.Lines[2])), res.Lines[2])
	}

	rawRes, err := mgr.Peek(context.Background(), "p1", 10, true)
	if err != nil {
		t.Fatalf("Peek(raw=true): %v", err)
	}
	if len(rawRes.Lines) != 5 || rawRes.Lines[4] != longLine {
		t.Fatalf("expected --raw to preserve divider, duplicates, and full long line, got %d lines", len(rawRes.Lines))
	}
}
