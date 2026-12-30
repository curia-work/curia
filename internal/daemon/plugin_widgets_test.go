package daemon

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func installMockWidgetPlugin(t *testing.T, curiaHome, name, script string) string {
	t.Helper()
	dir := filepath.Join(curiaHome, "plugins")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func httpJSON(t *testing.T, method, rawURL, token string, body any) (int, map[string]any) {
	t.Helper()
	resp, raw := doHTTP(t, method, rawURL, token, body, nil)
	var parsed map[string]any
	_ = json.Unmarshal(raw, &parsed)
	return resp.StatusCode, parsed
}

func TestPluginWidgetsAPINonBlockingSingleflightAndCircuitBreaker(t *testing.T) {
	home := t.TempDir()
	counterFile := filepath.Join(home, "widget-invocations.log")
	failFlag := filepath.Join(home, "widget-fail.flag")

	script := `#!/bin/sh
read line
case "$line" in
  *'"method":"plugin.describe"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"name":"host-probe","version":"1.1.0","protocol":"curia.plugin.stdio.v1","hooks":[],"commands":[{"name":"check","cli_mode":"rpc"}],"widgets":[{"id":"remote-hosts","title":"Remote Hosts","slots":["sidebar","statusbar"],"command":"check","args":["--widget-json"],"refresh_seconds":30,"timeout_ms":4000}]}}\n'
    ;;
  *'"subcommand":"check"'*)
    printf '1\n' >> "` + counterFile + `"
    if [ -f "` + failFlag + `" ]; then
      printf '{"v":1,"id":"1","ok":false,"error":{"code":"UPSTREAM_ERROR","message":"simulated probe error"}}\n'
      exit 0
    fi
    sleep 0.15
    printf '{"v":1,"id":"1","ok":true,"result":{"exit_code":0,"stdout":"{\\"title\\":\\"Remote Hosts\\",\\"subtitle\\":\\"1/2 online\\",\\"status\\":\\"warn\\",\\"badge\\":\\"1/2 online\\",\\"summary\\":\\"dev-box 12.5%% · 25%%\\",\\"items\\":[{\\"id\\":\\"dev-box\\",\\"title\\":\\"dev-box\\",\\"subtitle\\":\\"up 7d 12h\\",\\"status\\":\\"ok\\",\\"badge\\":\\"ONLINE\\",\\"metrics\\":[{\\"label\\":\\"CPU\\",\\"value\\":\\"4c 12.5%%\\",\\"percent\\":12.5,\\"status\\":\\"ok\\"}]},{\\"id\\":\\"down-node\\",\\"title\\":\\"down-node\\",\\"status\\":\\"offline\\",\\"badge\\":\\"OFFLINE\\",\\"error\\":\\"Connection timed out\\"}]}","stderr":""}}\n'
    ;;
esac
`
	installMockWidgetPlugin(t, home, "host-probe", script)

	d := startTestDaemon(t, Options{Home: home, DisableFSWatch: true, DisableLifecycle: true})
	d.pluginWidgets.minManualInterval = 0 // disabled initially to test singleflight & circuit breaker deterministically

	// 1. Bearer-only auth check: query token must be rejected.
	resp, err := http.Get(d.URL() + "/api/plugins/widgets?token=" + d.Token)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /api/plugins/widgets with query token = %d, want 401", resp.StatusCode)
	}

	// 2. First GET returns immediately (non-blocking) with loading=true while background fetch runs.
	start := time.Now()
	status, body := httpJSON(t, "GET", d.URL()+"/api/plugins/widgets", d.Token, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/plugins/widgets = %d, want 200: %v", status, body)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("GET /api/plugins/widgets blocked too long: %v", elapsed)
	}

	rawBytes, _ := json.Marshal(body)
	var listResp struct {
		OK      bool                   `json:"ok"`
		Widgets []PluginWidgetSnapshot `json:"widgets"`
	}
	if err := json.Unmarshal(rawBytes, &listResp); err != nil {
		t.Fatal(err)
	}
	if !listResp.OK || len(listResp.Widgets) != 1 {
		t.Fatalf("unexpected widgets response: %+v", listResp)
	}

	// 3. Poll until initial background refresh populates cached data.
	deadline := time.Now().Add(4 * time.Second)
	var populated PluginWidgetSnapshot
	for time.Now().Before(deadline) {
		_, b := httpJSON(t, "GET", d.URL()+"/api/plugins/widgets?slot=statusbar", d.Token, nil)
		rb, _ := json.Marshal(b)
		var r struct {
			Widgets []PluginWidgetSnapshot `json:"widgets"`
		}
		_ = json.Unmarshal(rb, &r)
		if len(r.Widgets) == 1 && !r.Widgets[0].Loading && r.Widgets[0].Data != nil {
			populated = r.Widgets[0]
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if populated.Data == nil || populated.Data.Summary != "dev-box 12.5% · 25%" || len(populated.Data.Items) != 2 {
		t.Fatalf("widget did not populate: %+v", populated)
	}
	if populated.Data.Items[1].Status != "offline" || populated.Data.Items[1].Badge != "OFFLINE" {
		t.Fatalf("offline host item unexpected: %+v", populated.Data.Items[1])
	}

	// 4. Slot filtering returns empty for non-matching slot.
	_, bNone := httpJSON(t, "GET", d.URL()+"/api/plugins/widgets?slot=unknown-slot", d.Token, nil)
	if arr, ok := bNone["widgets"].([]any); !ok || len(arr) != 0 {
		t.Fatalf("expected 0 widgets for unknown slot, got %+v", bNone)
	}

	// 5. Concurrent manual POST refresh calls deduplicate via singleflight.
	_ = os.Remove(counterFile)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, _ := httpJSON(t, "POST", d.URL()+"/api/plugins/widgets/host-probe/remote-hosts/refresh", d.Token, map[string]any{})
			if st != http.StatusOK {
				t.Errorf("concurrent refresh status = %d, want 200", st)
			}
		}()
	}
	wg.Wait()
	cntRaw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counter file: %v", err)
	}
	lines := 0
	for _, b := range cntRaw {
		if b == '\n' {
			lines++
		}
	}
	if lines != 1 {
		t.Fatalf("singleflight failed: expected 1 plugin invocation for 4 concurrent refreshes, got %d", lines)
	}

	// 6. Rate-limit guard returns cached snapshot without invoking plugin again.
	d.pluginWidgets.minManualInterval = 30 * time.Second
	st, rlBody := httpJSON(t, "POST", d.URL()+"/api/plugins/widgets/host-probe/remote-hosts/refresh", d.Token, map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("rate-limited refresh status = %d, want 200", st)
	}
	if rl, _ := rlBody["rate_limited"].(bool); !rl {
		t.Fatalf("expected rate_limited=true, got %+v", rlBody)
	}

	// 7. Circuit breaker opens after 5 consecutive failures.
	d.pluginWidgets.minManualInterval = 0
	if err := os.WriteFile(failFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	var lastWidget map[string]any
	for i := 0; i < 5; i++ {
		st, b := httpJSON(t, "POST", d.URL()+"/api/plugins/widgets/host-probe/remote-hosts/refresh", d.Token, map[string]any{})
		if st != http.StatusOK {
			t.Fatalf("failure refresh %d status = %d", i, st)
		}
		lastWidget, _ = b["widget"].(map[string]any)
	}
	if open, _ := lastWidget["circuit_open"].(bool); !open {
		t.Fatalf("expected circuit_open=true after 5 consecutive failures, got %+v", lastWidget)
	}

	// 8. Invalid plugin/widget IDs are rejected with 400/404.
	stBad, _ := httpJSON(t, "POST", d.URL()+"/api/plugins/widgets/..bad/remote-hosts/refresh", d.Token, map[string]any{})
	if stBad != http.StatusBadRequest {
		t.Fatalf("invalid plugin name status = %d, want 400", stBad)
	}
	stMiss, _ := httpJSON(t, "POST", d.URL()+"/api/plugins/widgets/host-probe/nonexistent/refresh", d.Token, map[string]any{})
	if stMiss != http.StatusNotFound {
		t.Fatalf("missing widget id status = %d, want 404", stMiss)
	}
}

func TestPluginWidgetsRefreshNowSingleflightPropagatesCircuitOpen(t *testing.T) {
	home := t.TempDir()
	counterFile := filepath.Join(home, "widget-invocations.log")
	holdFlag := filepath.Join(home, "widget-hold.flag")
	startedFlag := filepath.Join(home, "widget-started.flag")
	releaseFlag := filepath.Join(home, "widget-release.flag")

	script := `#!/bin/sh
read line
case "$line" in
  *'"method":"plugin.describe"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"name":"host-probe","version":"1.1.0","protocol":"curia.plugin.stdio.v1","hooks":[],"commands":[{"name":"check","cli_mode":"rpc"}],"widgets":[{"id":"remote-hosts","title":"Remote Hosts","slots":["sidebar","statusbar"],"command":"check","args":["--widget-json"],"refresh_seconds":30,"timeout_ms":4000}]}}\n'
    ;;
  *'"subcommand":"check"'*)
    printf '1\n' >> "` + counterFile + `"
    if [ -f "` + holdFlag + `" ]; then
      printf 'started\n' > "` + startedFlag + `"
      while [ ! -f "` + releaseFlag + `" ]; do
        sleep 0.02
      done
    fi
    printf '{"v":1,"id":"1","ok":false,"error":{"code":"UPSTREAM_ERROR","message":"simulated probe error"}}\n'
    ;;
esac
`
	installMockWidgetPlugin(t, home, "host-probe", script)

	d := startTestDaemon(t, Options{Home: home, DisableFSWatch: true, DisableLifecycle: true})
	d.pluginWidgets.minManualInterval = 0

	// First 4 failures stay below the circuit breaker threshold (5).
	for i := 0; i < 4; i++ {
		st, b := httpJSON(t, "POST", d.URL()+"/api/plugins/widgets/host-probe/remote-hosts/refresh", d.Token, map[string]any{})
		if st != http.StatusOK {
			t.Fatalf("failure refresh %d status = %d", i, st)
		}
		w, _ := b["widget"].(map[string]any)
		if open, _ := w["circuit_open"].(bool); open {
			t.Fatalf("expected circuit_open=false after %d failures, got %+v", i+1, w)
		}
	}

	// Hold the 5th failure in flight so a concurrent waiter joins singleflight.
	if err := os.WriteFile(holdFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	type refreshResult struct {
		status int
		widget map[string]any
	}
	leaderCh := make(chan refreshResult, 1)
	waiterCh := make(chan refreshResult, 1)

	go func() {
		st, b := httpJSON(t, "POST", d.URL()+"/api/plugins/widgets/host-probe/remote-hosts/refresh", d.Token, map[string]any{})
		w, _ := b["widget"].(map[string]any)
		leaderCh <- refreshResult{status: st, widget: w}
	}()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(startedFlag); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(startedFlag); err != nil {
		t.Fatalf("5th refresh did not start in time: %v", err)
	}

	go func() {
		st, b := httpJSON(t, "POST", d.URL()+"/api/plugins/widgets/host-probe/remote-hosts/refresh", d.Token, map[string]any{})
		w, _ := b["widget"].(map[string]any)
		waiterCh <- refreshResult{status: st, widget: w}
	}()

	// Give the waiter goroutine time to enter RefreshNow and wait on existing.done.
	time.Sleep(120 * time.Millisecond)
	if err := os.WriteFile(releaseFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	leaderRes := <-leaderCh
	waiterRes := <-waiterCh

	for label, res := range map[string]refreshResult{"leader": leaderRes, "waiter": waiterRes} {
		if res.status != http.StatusOK {
			t.Fatalf("%s refresh status = %d, want 200", label, res.status)
		}
		if open, _ := res.widget["circuit_open"].(bool); !open {
			t.Fatalf("%s expected circuit_open=true on 5th failure, got %+v", label, res.widget)
		}
		if until, _ := res.widget["circuit_open_until"].(string); until == "" {
			t.Fatalf("%s expected non-empty circuit_open_until on 5th failure, got %+v", label, res.widget)
		}
	}

	cntRaw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counter file: %v", err)
	}
	lines := 0
	for _, b := range cntRaw {
		if b == '\n' {
			lines++
		}
	}
	if lines != 5 {
		t.Fatalf("expected 5 total plugin invocations (waiter joined 5th via singleflight), got %d", lines)
	}
}
