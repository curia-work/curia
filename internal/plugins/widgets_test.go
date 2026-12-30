package plugins

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWidgetSpecDefaultsAndClamping(t *testing.T) {
	spec := WidgetSpec{
		ID:             "remote-hosts",
		Title:          "Remote Hosts",
		RefreshSeconds: 2, // below MinWidgetRefreshSeconds (15)
		TimeoutMs:      100,
	}
	if got := spec.EffectiveRefreshSeconds(); got != MinWidgetRefreshSeconds {
		t.Fatalf("EffectiveRefreshSeconds(2) = %d, want %d", got, MinWidgetRefreshSeconds)
	}
	if got := spec.EffectiveTimeout(); got != time.Duration(MinWidgetTimeoutMs)*time.Millisecond {
		t.Fatalf("EffectiveTimeout(100) = %v, want %dms", got, MinWidgetTimeoutMs)
	}
	if slots := spec.EffectiveSlots(); len(slots) != 1 || slots[0] != WidgetSlotSidebar {
		t.Fatalf("EffectiveSlots() = %v, want [sidebar]", slots)
	}

	hi := WidgetSpec{
		ID:             "metrics",
		Slot:           "STATUSBAR",
		Slots:          []string{"sidebar", "statusbar", "invalid-slot"},
		RefreshSeconds: 99999,
		TimeoutMs:      999999,
	}
	if got := hi.EffectiveRefreshSeconds(); got != MaxWidgetRefreshSeconds {
		t.Fatalf("EffectiveRefreshSeconds(99999) = %d, want %d", got, MaxWidgetRefreshSeconds)
	}
	if got := hi.EffectiveTimeout(); got != time.Duration(MaxWidgetTimeoutMs)*time.Millisecond {
		t.Fatalf("EffectiveTimeout(999999) = %v, want %dms", got, MaxWidgetTimeoutMs)
	}
	slots := hi.EffectiveSlots()
	if len(slots) != 2 || slots[0] != WidgetSlotStatusbar || slots[1] != WidgetSlotSidebar {
		t.Fatalf("EffectiveSlots() = %v, want [statusbar sidebar]", slots)
	}
	if !hi.HasSlot("sidebar") || !hi.HasSlot("statusbar") || hi.HasSlot("topbar") {
		t.Fatalf("HasSlot unexpected results for %v", slots)
	}
}

func TestWidgetDataSanitize(t *testing.T) {
	neg := -10.5
	over := 142.0
	nan := math.NaN()
	d := &WidgetData{
		Title:  "  " + strings.Repeat("a", 200),
		Status: "ONLINE",
		Statusbar: &WidgetSummary{
			Text:   "  dev-box 12%  ",
			Status: "WARNING",
		},
		Metrics: []WidgetMetric{
			{Label: "CPU", Value: "12%", Percent: &neg, Status: "healthy"},
			{Label: "Mem", Value: "99%", Percent: &over, Status: "CRITICAL"},
			{Label: "Bad", Value: "x", Percent: &nan, Status: "weird"},
			{Label: "", Value: ""}, // dropped
		},
		Items: []WidgetItem{
			{Title: "", Badge: "empty-title-dropped"},
			{Title: "dev-box", Status: "down", Badge: "OFFLINE"},
		},
	}
	d.Sanitize()

	if d.Status != "ok" {
		t.Fatalf("Status = %q, want ok", d.Status)
	}
	if len([]rune(d.Title)) != 120 {
		t.Fatalf("Title rune len = %d, want 120", len([]rune(d.Title)))
	}
	if d.Statusbar == nil || d.Statusbar.Status != "warn" || d.Statusbar.Text != "dev-box 12%" {
		t.Fatalf("Statusbar = %+v", d.Statusbar)
	}
	if len(d.Metrics) != 3 {
		t.Fatalf("len(Metrics) = %d, want 3", len(d.Metrics))
	}
	if d.Metrics[0].Percent == nil || *d.Metrics[0].Percent != 0 {
		t.Fatalf("clamped low percent = %v", d.Metrics[0].Percent)
	}
	if d.Metrics[1].Percent == nil || *d.Metrics[1].Percent != 100 || d.Metrics[1].Status != "error" {
		t.Fatalf("clamped high metric = %+v", d.Metrics[1])
	}
	if d.Metrics[2].Percent != nil || d.Metrics[2].Status != "unknown" {
		t.Fatalf("NaN metric = %+v", d.Metrics[2])
	}
	if len(d.Items) != 1 || d.Items[0].Title != "dev-box" || d.Items[0].Status != "offline" {
		t.Fatalf("Items = %+v", d.Items)
	}
}

func TestDiscoverAndRenderWidget(t *testing.T) {
	home := t.TempDir()
	pluginsDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Legacy plugin without widgets (backward compatibility).
	legacyPath := filepath.Join(pluginsDir, "legacy-plug")
	legacyScript := `#!/bin/sh
read line
printf '{"v":1,"id":"1","ok":true,"result":{"name":"legacy-plug","version":"1.0.0","protocol":"curia.plugin.stdio.v1","hooks":[]}}\n'
`
	if err := os.WriteFile(legacyPath, []byte(legacyScript), 0o700); err != nil {
		t.Fatal(err)
	}

	// Widget plugin with valid + invalid widget declarations.
	widgetPath := filepath.Join(pluginsDir, "host-probe")
	widgetScript := `#!/bin/sh
read line
case "$line" in
  *'"method":"plugin.describe"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"name":"host-probe","version":"1.1.0","protocol":"curia.plugin.stdio.v1","hooks":[],"commands":[{"name":"check","cli_mode":"rpc"}],"widgets":[{"id":"remote-hosts","title":"Remote Hosts","slots":["sidebar","statusbar"],"command":"check","args":["--widget-json"],"refresh_seconds":5,"timeout_ms":4000},{"id":"../bad","title":"Bad","command":"check"},{"id":"slow-widget","title":"Slow","command":"slow","timeout_ms":1000}]}}\n'
    ;;
  *'"subcommand":"slow"'*)
    sleep 5
    printf '{"v":1,"id":"1","ok":true,"result":{"exit_code":0,"stdout":"{}","stderr":""}}\n'
    ;;
  *'"subcommand":"check"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"exit_code":0,"stdout":"{\\"title\\":\\"Remote Hosts\\",\\"status\\":\\"ok\\",\\"summary\\":\\"dev-box 12%% · 25%%\\",\\"items\\":[{\\"id\\":\\"dev-box\\",\\"title\\":\\"dev-box\\",\\"status\\":\\"ok\\",\\"badge\\":\\"ONLINE\\",\\"metrics\\":[{\\"label\\":\\"CPU\\",\\"value\\":\\"4c 12.5%%\\",\\"percent\\":12.5,\\"status\\":\\"ok\\"}]}]}","stderr":""}}\n'
    ;;
esac
`
	if err := os.WriteFile(widgetPath, []byte(widgetScript), 0o700); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(home, HostHandlers{})
	ctx := context.Background()
	wps := mgr.DiscoverWidgets(ctx)
	if len(wps) != 1 {
		t.Fatalf("DiscoverWidgets len = %d, want 1", len(wps))
	}
	if wps[0].Record.Plugin.Name != "host-probe" {
		t.Fatalf("plugin name = %q, want host-probe", wps[0].Record.Plugin.Name)
	}
	// Invalid "../bad" widget must be filtered out.
	if len(wps[0].Widgets) != 2 {
		t.Fatalf("valid widgets len = %d, want 2: %+v", len(wps[0].Widgets), wps[0].Widgets)
	}

	spec := wps[0].Widgets[0]
	if spec.EffectiveRefreshSeconds() != MinWidgetRefreshSeconds {
		t.Fatalf("clamped refresh_seconds = %d, want %d", spec.EffectiveRefreshSeconds(), MinWidgetRefreshSeconds)
	}

	data, err := mgr.RenderWidget(ctx, wps[0].Record, spec)
	if err != nil {
		t.Fatalf("RenderWidget failed: %v", err)
	}
	if data.Status != "ok" || data.Summary != "dev-box 12% · 25%" || len(data.Items) != 1 {
		t.Fatalf("unexpected widget data: %+v", data)
	}

	// Timeout enforcement on slow widget.
	slowSpec := wps[0].Widgets[1]
	start := time.Now()
	if _, err := mgr.RenderWidget(ctx, wps[0].Record, slowSpec); err == nil {
		t.Fatalf("expected timeout error from slow widget")
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("slow widget timeout took too long: %v", elapsed)
	}
}
