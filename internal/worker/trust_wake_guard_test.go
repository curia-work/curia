package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/registry"
)

func TestVerifyStartupTrustDialogAndConfirmWakeGuard(t *testing.T) {
	home := t.TempDir()
	workDir := filepath.Join(home, "work", "w-wake")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Direct unit checks for verifyStartupTrustDialog (shared by spawn & wake).
	exactScreen := "Accessing workspace:\n" + workDir + "\nDo you trust the contents of this project?\n> 1. Yes, I trust this folder\n  2. No, exit\n↑/↓ Navigate · enter Confirm\n"
	if ok, hint := verifyStartupTrustDialog(exactScreen, "agy", workDir, false); !ok {
		t.Fatalf("expected exact modal match to pass, got hint=%q", hint)
	}

	mismatchScreen := "Accessing workspace:\n/etc/ssh\nDo you trust the contents of this project?\n> 1. Yes, I trust this folder\n  2. No, exit\n↑/↓ Navigate · enter Confirm\n"
	if ok, _ := verifyStartupTrustDialog(mismatchScreen, "agy", workDir, false); ok {
		t.Fatalf("expected mismatched modal path to be rejected")
	}

	scrollbackSpoofScreen := workDir + "\n" + strings.Repeat("old log line\n", 20) +
		"Do you trust the contents of this project?\n> 1. Yes, I trust this folder\n  2. No, exit\n↑/↓ Navigate · enter Confirm\n"
	if ok, _ := verifyStartupTrustDialog(scrollbackSpoofScreen, "agy", workDir, false); ok {
		t.Fatalf("expected scrollback path above pathless modal to be rejected")
	}

	noSelectedScreen := "Accessing workspace:\n" + workDir + "\nDo you trust the contents of this project?\n  1. Yes, I trust this folder\n> 2. No, exit\n↑/↓ Navigate · enter Confirm\n" + strings.Repeat("\n", 25)
	if ok, _ := verifyStartupTrustDialog(noSelectedScreen, "agy", workDir, false); ok {
		t.Fatalf("expected No-selected trust dialog with trailing blank lines to be rejected")
	}

	// 2. End-to-end confirmWake check using a fake tmux binary shim (no real tmux server needed).
	regStore := registry.New(home)
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["w-wake"] = registry.Worker{
			"name":   "w-wake",
			"agent":  "agy",
			"dir":    workDir,
			"status": "STARTING",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	screenFile := filepath.Join(stateDir, "screen.txt")
	afterKeyFile := filepath.Join(stateDir, "after.txt")
	sentLog := filepath.Join(stateDir, "sent.log")
	fakeTmux := filepath.Join(stateDir, "fake-tmux")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"capture-pane"*)
    if [ -s %q ] && [ -f %q ]; then
      cat %q
    else
      cat %q
    fi
    exit 0
    ;;
  *"display"*"pane_dead"*)
    printf '0\n'
    exit 0
    ;;
  *"send-keys"*)
    printf '%%s\n' "$*" >> %q
    exit 0
    ;;
esac
exit 0
`, sentLog, afterKeyFile, afterKeyFile, screenFile, sentLog)
	if err := os.WriteFile(fakeTmux, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(Options{Home: home})
	mgr.Sleep = func(time.Duration) {}
	mgr.Tmux = &TmuxRunner{TmuxBin: fakeTmux}
	ag := agents.NewAgyAgent()

	// Case A: Mismatched trust path (/etc/ssh) MUST return "dialog" and send ZERO keys!
	if err := os.WriteFile(screenFile, []byte(mismatchScreen), 0o600); err != nil {
		t.Fatal(err)
	}
	verdict, _, _ := mgr.confirmWake(context.Background(), "w-wake", "%1", ag, "old-sid", false, "", 2*time.Second)
	if verdict != "dialog" {
		t.Fatalf("expected confirmWake verdict=dialog for mismatched trust path, got %q", verdict)
	}
	if b, _ := os.ReadFile(sentLog); len(strings.TrimSpace(string(b))) != 0 {
		t.Fatalf("confirmWake MUST NOT send keys for mismatched trust path, got %q", string(b))
	}

	// Case B: Scrollback spoofing with pathless trust dialog MUST return "dialog" and send ZERO keys!
	if err := os.WriteFile(screenFile, []byte(scrollbackSpoofScreen), 0o600); err != nil {
		t.Fatal(err)
	}
	verdict, _, _ = mgr.confirmWake(context.Background(), "w-wake", "%1", ag, "old-sid", false, "", 2*time.Second)
	if verdict != "dialog" {
		t.Fatalf("expected confirmWake verdict=dialog for scrollback-spoofed trust dialog, got %q", verdict)
	}
	if b, _ := os.ReadFile(sentLog); len(strings.TrimSpace(string(b))) != 0 {
		t.Fatalf("confirmWake MUST NOT send keys for scrollback-spoofed trust dialog, got %q", string(b))
	}

	// Case C: Exact matching trust path sends Enter and proceeds to "ok" once agent comes up!
	if err := os.WriteFile(screenFile, []byte(exactScreen), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(afterKeyFile, []byte("> ready\n? for shortcuts\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	mgr.Now = func() time.Time {
		now = now.Add(500 * time.Millisecond)
		return now
	}
	verdict, _, _ = mgr.confirmWake(context.Background(), "w-wake", "%1", ag, "old-sid", false, "", 10*time.Second)
	if verdict != "ok" {
		t.Fatalf("expected confirmWake verdict=ok after verified trust auto-confirm, got %q", verdict)
	}
	sentBytes, _ := os.ReadFile(sentLog)
	if !strings.Contains(string(sentBytes), "Enter") {
		t.Fatalf("expected Enter sent for verified wake trust dialog, got %q", string(sentBytes))
	}
}
