package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/queue"
)

func TestNoticeAddFormatsWorkerBracketAndPreservesPlainText(t *testing.T) {
	home := t.TempDir()
	// Seed a registered worker without hyphens to verify registry-backed recognition.
	if err := os.WriteFile(
		filepath.Join(home, "registry.json"),
		[]byte(`{"workers":{"alice":{"engine":"claude"}}}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		args     []string
		wantFrom string
		wantText string
	}{
		{
			name:     "positional secretary shorthand",
			args:     []string{"secretary", "把 https://tether.curia.work/oauth/callback/google 加进 Google Cloud OAuth 授权重定向 URI"},
			wantFrom: "secretary",
			wantText: "把 https://tether.curia.work/oauth/callback/google 加进 Google Cloud OAuth 授权重定向 URI",
		},
		{
			name:     "explicit --from flag",
			args:     []string{"--from", "oauth-worker", "Check callback URL"},
			wantFrom: "oauth-worker",
			wantText: "Check callback URL",
		},
		{
			name:     "explicit --worker alias",
			args:     []string{"--worker", "ui-polish", "Verify popover spacing"},
			wantFrom: "ui-polish",
			wantText: "Verify popover spacing",
		},
		{
			name:     "positional registered worker",
			args:     []string{"alice", "Confirm production release"},
			wantFrom: "alice",
			wantText: "Confirm production release",
		},
		{
			name:     "positional slug worker with quoted body",
			args:     []string{"curia-quota-popover", "Verify https://example.com/callback"},
			wantFrom: "curia-quota-popover",
			wantText: "Verify https://example.com/callback",
		},
		{
			name:     "positional bracketed worker",
			args:     []string{"[custom]", "Check logs"},
			wantFrom: "custom",
			wantText: "Check logs",
		},
		{
			name:     "plain unquoted words must not invent worker tag",
			args:     []string{"check", "the", "dashboard"},
			wantFrom: "",
			wantText: "check the dashboard",
		},
		{
			name:     "single quoted text without worker",
			args:     []string{"Zero python notice item"},
			wantFrom: "",
			wantText: "Zero python notice item",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pa, err := parseFlexArgs(tc.args, nil, map[string]bool{"from": true, "worker": true}, nil)
			if err != nil {
				t.Fatalf("parseFlexArgs(%v): %v", tc.args, err)
			}
			gotFrom, gotText := resolveNoticeAddArgs(home, pa)
			if gotFrom != tc.wantFrom || gotText != tc.wantText {
				t.Fatalf("resolveNoticeAddArgs(%v) = (%q, %q), want (%q, %q)", tc.args, gotFrom, gotText, tc.wantFrom, tc.wantText)
			}
		})
	}

	// End-to-end write to notices.md via queue.Store verifies `[secretary]` formatting
	// and clean round-trip parsing without bare `secretary` leaking into item.Text.
	store := queue.NewStore(home)
	pa, err := parseFlexArgs(
		[]string{"secretary", "把 https://tether.curia.work/oauth/callback/google 加进 Google Cloud OAuth 授权重定向 URI"},
		nil,
		map[string]bool{"from": true, "worker": true},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	from, text := resolveNoticeAddArgs(home, pa)
	item, err := store.AddNotice(text, from)
	if err != nil {
		t.Fatalf("AddNotice: %v", err)
	}
	if item.Worker == nil || *item.Worker != "secretary" {
		t.Fatalf("expected parsed worker=secretary, got %#v", item.Worker)
	}
	if strings.HasPrefix(item.Text, "secretary") {
		t.Fatalf("worker name leaked into notice body text: %q", item.Text)
	}
	raw, err := os.ReadFile(store.NoticesPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "- #1 [secretary] 把 https://tether.curia.work/oauth/callback/google 加进 Google Cloud OAuth 授权重定向 URI") {
		t.Fatalf("expected bracketed [secretary] line in notices.md, got:\n%s", string(raw))
	}
}
