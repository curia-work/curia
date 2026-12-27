package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/uds"
	"github.com/curia-work/curia/internal/workbench"
)

func TestPhase2CRealEnginesIntegration(t *testing.T) {
	home := t.TempDir()
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)

	// 1. Seed real Claude transcript JSONL with TodoWrite steps + token usage for today!
	todayTS := time.Now().UTC().Format(time.RFC3339)
	projDir := filepath.Join(claudeDir, "projects", "test-proj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sid := "sess-p2c-real-1"
	claudeJSONL := strings.Join([]string{
		fmt.Sprintf(`{"type":"user","timestamp":%q,"uuid":"u1","message":{"role":"user","content":"Implement Phase 2C"}}`, todayTS),
		fmt.Sprintf(`{"type":"assistant","timestamp":%q,"uuid":"a1","message":{"id":"msg_p2c_1","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"Wiring real Phase 2A engines now."},{"type":"tool_use","id":"tu1","name":"TodoWrite","input":{"todos":[{"id":"1","content":"Wire engines","status":"completed"},{"id":"2","content":"Run tests","status":"in_progress"}]}}],"usage":{"input_tokens":1200,"cache_creation_input_tokens":500,"cache_read_input_tokens":8000,"output_tokens":300}}}`, todayTS),
	}, "\n") + "\n"
	transcriptPath := filepath.Join(projDir, sid+".jsonl")
	if err := os.WriteFile(transcriptPath, []byte(claudeJSONL), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Seed registry with parent worker + child delegated worker.
	reg := registry.New(home)
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["w-real"] = registry.Worker{
			"status":          "PROGRESS",
			"agent":           "claude",
			"model":           "claude-sonnet-4-5-20250929",
			"session_id":      sid,
			"transcript_path": transcriptPath,
			"dir":             home,
			"task":            "Phase 2C wiring",
		}
		r.Workers["w-child"] = registry.Worker{
			"status":       "DONE",
			"agent":        "codex",
			"delegated_by": "w-real",
			"last_summary": "Verified sub-check",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Seed Memory v2 corpus with INDEX.md, feedback rule, related link, and an orphan file!
	memDir := filepath.Join(home, "memory")
	_ = os.MkdirAll(memDir, 0o755)
	_ = os.WriteFile(filepath.Join(memDir, "INDEX.md"), []byte("# Memory Index\n\n- [Tmux Isolation](tmux_iso.md) — Always set TMUX_TMPDIR\n"), 0o600)
	_ = os.WriteFile(filepath.Join(memDir, "tmux_iso.md"), []byte("---\ntitle: \"Tmux Isolation\"\ntype: feedback\nscope: global\ntags: [\"tmux\", \"isolation\"]\nrelated: [\"daemon_guide\"]\n---\nAlways isolate TMUX_TMPDIR and never touch default tmux server.\n"), 0o600)
	_ = os.WriteFile(filepath.Join(memDir, "daemon_guide.md"), []byte("---\ntitle: \"Daemon Architecture\"\ntype: architecture\nscope: curia\ntags: [\"daemon\", \"go\"]\n---\nSingle Go daemon unifies HTTP, WS, UDS, and Workbench.\n"), 0o600)

	// 4. Seed agy-quota.json and agy-models.json and reports/w-real.log
	resetTime := time.Now().Add(4 * time.Hour).UTC().Format(time.RFC3339)
	_ = os.WriteFile(filepath.Join(home, "agy-quota.json"), []byte(fmt.Sprintf(`{"updated_at":%q,"buckets":[{"id":"gemini-5h","remaining":0.82,"reset_time":%q}]}`, todayTS, resetTime)), 0o600)
	_ = os.WriteFile(filepath.Join(home, "agy-models.json"), []byte(`{"models":[{"id":"gemini-neon-high","label":"Gemini Neon (High)","is_default":true}]}`), 0o600)
	_ = os.MkdirAll(filepath.Join(home, "reports"), 0o755)
	_ = os.WriteFile(filepath.Join(home, "reports", "w-real.log"), []byte("=== 2026-12-26T00:00:00Z PROGRESS ===\nDID: started\n"), 0o600)

	// 5. Seed a real executable stdio plugin under <home>/plugins/hello-plug
	plugDir := filepath.Join(home, "plugins")
	_ = os.MkdirAll(plugDir, 0o700)
	plugPath := filepath.Join(plugDir, "hello-plug")
	plugScript := `#!/bin/sh
read -r _line
echo '{"v":1,"id":"1","ok":true,"result":{"name":"hello-plug","version":"1.0.0","protocol":"curia.plugin.stdio.v1","description":"Demo plugin","hooks":["prompt"],"commands":[{"name":"ping","summary":"Ping demo","cli_mode":"rpc"}],"permissions":["alerts:raise"]}}'
`
	if err := os.WriteFile(plugPath, []byte(plugScript), 0o700); err != nil {
		t.Fatal(err)
	}

	d := startTestDaemon(t, Options{Home: home})

	// A. Real Transcript + LiveSteps + LiveMetrics via /api/sessions/w-real/turns
	resp, raw := doHTTP(t, "GET", d.URL()+"/api/sessions/w-real/turns", d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET turns: %d %s", resp.StatusCode, string(raw))
	}
	var turnsResp map[string]any
	_ = json.Unmarshal(raw, &turnsResp)
	if turnsResp["source"] != "claude" {
		t.Fatalf("expected claude source, got %+v", turnsResp["source"])
	}
	steps, _ := turnsResp["live_steps"].([]any)
	if len(steps) != 2 {
		t.Fatalf("expected 2 real TodoWrite live_steps, got %+v", turnsResp["live_steps"])
	}
	metrics, _ := turnsResp["live_metrics"].(map[string]any)
	if metrics == nil || metrics["tokens_total"] == nil {
		t.Fatalf("expected non-empty real live_metrics, got %+v", turnsResp["live_metrics"])
	}

	// B. Real Inspector + Children + Reports SHA256 + Worker Steps
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/sessions/w-real/inspector", d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET inspector: %d %s", resp.StatusCode, string(raw))
	}
	var insp map[string]any
	_ = json.Unmarshal(raw, &insp)
	if ch, ok := insp["children"].([]any); !ok || len(ch) != 1 {
		t.Fatalf("expected 1 delegated child in inspector, got %+v", insp["children"])
	}
	if reps, ok := insp["reports"].([]any); !ok || len(reps) != 1 || reps[0].(map[string]any)["sha256"] == "" {
		t.Fatalf("expected report with real sha256, got %+v", insp["reports"])
	}
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/workers/w-real/steps", d.Token, nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "Wire engines") {
		t.Fatalf("GET worker steps missing real TodoWrite steps: %d %s", resp.StatusCode, string(raw))
	}

	// C. Real Memory v2 BM25 + Orphan Health + Brief + Insights
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/memory?q=TMUX_TMPDIR", d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET memory: %d %s", resp.StatusCode, string(raw))
	}
	var memResp map[string]any
	_ = json.Unmarshal(raw, &memResp)
	health := memResp["health"].(map[string]any)
	orphans := health["orphans"].([]any)
	if len(orphans) != 1 || orphans[0] != "daemon_guide.md" {
		t.Fatalf("expected real Memory v2 orphan detection for daemon_guide.md, got %+v", health)
	}
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/memory/brief", d.Token, map[string]any{
		"project_dir": "/workspace/curia",
		"prompt":      "daemon architecture",
		"top_k":       5,
	}, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "Global Hard Rules") || !strings.Contains(string(raw), "Daemon Architecture") {
		t.Fatalf("POST memory/brief did not use real Memory v2 engine: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/insights?refresh=1", d.Token, nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "curia memory rebuild") {
		t.Fatalf("GET insights missing orphan recommendation: %d %s", resp.StatusCode, string(raw))
	}

	// D. Real Usage Collector + Quota + Idle Digest Stability
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/state", d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET state: %d %s", resp.StatusCode, string(raw))
	}
	var stateResp map[string]any
	_ = json.Unmarshal(raw, &stateResp)
	cost := stateResp["cost"].(map[string]any)
	if cost["tokens_today"].(float64) < 10000 || cost["today_usd"].(float64) <= 0 {
		t.Fatalf("expected real usage tokens & USD from Claude JSONL, got %+v", cost)
	}
	buckets, _ := cost["buckets"].([]any)
	if len(buckets) != 1 {
		t.Fatalf("expected real agy quota bucket, got %+v", cost["buckets"])
	}
	// Verify StateSnapshotDigest ignores ticking reset_in_seconds!
	snapA := d.StateSnapshot(false)
	time.Sleep(1100 * time.Millisecond)
	snapB := d.StateSnapshot(false)
	if StateSnapshotDigest(snapA) != StateSnapshotDigest(snapB) {
		t.Fatal("StateSnapshotDigest changed across idle 1.1s tick with active agy-quota.json")
	}

	// E. Real Plugins (built-ins + agy-models.json + external stdio plugin + session commands)
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/models?engine=agy", d.Token, nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "gemini-neon-high") || !strings.Contains(string(raw), `"source":"cache"`) {
		t.Fatalf("GET /api/models?engine=agy did not load real cached models: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/plugins", d.Token, nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"hello-plug"`) || !strings.Contains(string(raw), `"claude"`) {
		t.Fatalf("GET /api/plugins missing external or builtin plugins: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/sessions/w-real/commands", d.Token, nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "/plugin hello-plug ping") {
		t.Fatalf("GET /api/sessions/w-real/commands missing plugin command: %d %s", resp.StatusCode, string(raw))
	}

	// F. Real TUI Provider: user_draft_present guard!
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/workers", d.Token, map[string]any{
		"name": "w-draft",
		"cmd":  []string{"/bin/sh", "-c", "printf '───────────────\\n❯ half typed draft\\n───────────────\\n'; sleep 10"},
		"cwd":  home,
	}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("spawn w-draft: %d %s", resp.StatusCode, string(raw))
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(d.PTYHost.CaptureScreen("w-draft", 20), "half typed draft") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/sessions/w-draft/send", d.Token, map[string]any{"text": "hi"}, nil)
	if resp.StatusCode != 409 || !strings.Contains(string(raw), `"user_draft_present"`) || !strings.Contains(string(raw), `"half typed draft"`) {
		t.Fatalf("expected 409 user_draft_present from real tui.Projector, got %d %s", resp.StatusCode, string(raw))
	}
}

func TestPhase2CEmbeddedWorkbenchAndSecurity(t *testing.T) {
	home := t.TempDir()
	d := startTestDaemon(t, Options{Home: home})

	// 1. Embedded go:embed Web/PWA UI served at / and /manifest.webmanifest with security headers.
	resp, raw := doHTTP(t, "GET", d.URL()+"/", "", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "Curia") {
		t.Fatalf("GET / embedded workbench failed: %d %s", resp.StatusCode, string(raw))
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing UI security headers: xfo=%q xcto=%q", resp.Header.Get("X-Frame-Options"), resp.Header.Get("X-Content-Type-Options"))
	}
	resp, raw = doHTTP(t, "GET", d.URL()+"/manifest.webmanifest", "", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"standalone"`) {
		t.Fatalf("GET /manifest.webmanifest failed: %d %s", resp.StatusCode, string(raw))
	}

	// 2. Mounted /api/v1/workbench/* MUST require Daemon Bearer AuthToken (never leak daemon.token
	// or allow unauthenticated local/multi-user access).
	unauthRoutes := []struct {
		method string
		path   string
		body   any
	}{
		{"GET", "/api/v1/workbench/info", nil},
		{"GET", "/api/v1/workbench/servers", nil},
		{"GET", "/api/v1/workbench/servers/local", nil},
		{"GET", "/api/v1/workbench/tunnels", nil},
		{"GET", "/api/v1/workbench/ssh-hosts", nil},
		{"POST", "/api/v1/workbench/open-external", map[string]any{"url": "https://curia.work"}},
	}
	for _, tc := range unauthRoutes {
		resp, raw = doHTTP(t, tc.method, d.URL()+tc.path, "", tc.body, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s without token: expected 401, got %d %s", tc.method, tc.path, resp.StatusCode, string(raw))
		}
		if strings.Contains(string(raw), d.Token) {
			t.Fatalf("%s %s leaked daemon.token in unauthenticated response", tc.method, tc.path)
		}
		resp, raw = doHTTP(t, tc.method, d.URL()+tc.path, "wrong-token-value", tc.body, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s with wrong token: expected 401, got %d %s", tc.method, tc.path, resp.StatusCode, string(raw))
		}
	}

	// 2b. Authenticated requests with valid Daemon Bearer token succeed (200 OK).
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/v1/workbench/info", d.Token, nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"workbench-go"`) || !strings.Contains(string(raw), d.URL()) {
		t.Fatalf("GET /api/v1/workbench/info with token failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/v1/workbench/servers/local", d.Token, nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), d.Token) || !strings.Contains(string(raw), d.URL()) {
		t.Fatalf("GET /api/v1/workbench/servers/local with token failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/v1/workbench/tunnels", d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/v1/workbench/tunnels with token failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/v1/workbench/ssh-hosts", d.Token, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/v1/workbench/ssh-hosts with token failed: %d %s", resp.StatusCode, string(raw))
	}
	// Same-origin header with valid token is allowed.
	resp, raw = doHTTP(t, "GET", d.URL()+"/api/v1/workbench/info", d.Token, nil, map[string]string{"Origin": d.URL()})
	if resp.StatusCode != 200 || resp.Header.Get("Access-Control-Allow-Origin") != d.URL() {
		t.Fatalf("same-origin authenticated GET failed: %d hdr=%q %s", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"), string(raw))
	}

	// 3. DNS Rebinding + Cross-Port Loopback Origin + Evil Origin + Cross-Site CSRF enforcement on /api/v1/workbench/*
	reqBadHost, _ := http.NewRequest("GET", d.URL()+"/api/v1/workbench/info", nil)
	reqBadHost.Host = "evil.attacker.invalid:17830"
	reqBadHost.Header.Set("Authorization", "Bearer "+d.Token)
	rBadHost, err := http.DefaultClient.Do(reqBadHost)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, rBadHost.Body)
	_ = rBadHost.Body.Close()
	if rBadHost.StatusCode != 403 {
		t.Fatalf("expected 403 for bad Host on workbench, got %d", rBadHost.StatusCode)
	}

	// Cross-port loopback Origins and external Origins MUST be rejected with 403 and NO CORS header (even with valid token or OPTIONS).
	for _, badOrigin := range []string{
		"https://evil.example",
		"http://localhost:9999",
		"http://127.0.0.1:5173",
		"http://[::1]:8080",
	} {
		for _, method := range []string{"GET", "OPTIONS"} {
			resp, _ = doHTTP(t, method, d.URL()+"/api/v1/workbench/servers/local", d.Token, nil, map[string]string{"Origin": badOrigin})
			if resp.StatusCode != 403 {
				t.Fatalf("%s with disallowed Origin %q: expected 403, got %d", method, badOrigin, resp.StatusCode)
			}
			if acao := resp.Header.Get("Access-Control-Allow-Origin"); acao != "" {
				t.Fatalf("%s with disallowed Origin %q unexpectedly echoed ACAO=%q", method, badOrigin, acao)
			}
		}
	}

	// Cross-site Sec-Fetch-Site write rejected with 403 even when carrying valid Bearer token.
	resp, _ = doHTTP(t, "POST", d.URL()+"/api/v1/workbench/servers", d.Token, map[string]any{"id": "x", "name": "X", "kind": "local"}, map[string]string{
		"Sec-Fetch-Site": "cross-site",
	})
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 for cross-site Sec-Fetch-Site write on workbench, got %d", resp.StatusCode)
	}

	// 3b. Symlinked <home>/memory directory MUST be rejected by ReadItem with 403.
	symHome := t.TempDir()
	outsideMem := t.TempDir()
	_ = os.WriteFile(filepath.Join(outsideMem, "leak.md"), []byte("---\ntitle: Leak\n---\nsecret\n"), 0o600)
	_ = os.Symlink(outsideMem, filepath.Join(symHome, "memory"))
	dSym := startTestDaemon(t, Options{Home: symHome})
	resp, _ = doHTTP(t, "GET", dSym.URL()+"/api/memory/item?file=leak.md", dSym.Token, nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 for symlinked memory directory, got %d", resp.StatusCode)
	}

	// 4. Standalone workbench.Service (curia ui) detects running Go Daemon with zero conflict.
	standalone := workbench.NewService(workbench.ServiceOptions{CuriaHome: home})
	defer standalone.Close()
	local := standalone.Servers.DetectLocal()
	if !local.Found || local.URL != d.URL() || local.Token != d.Token {
		t.Fatalf("standalone curia ui failed to detect live Go daemon: %+v", local)
	}

	// 5. Daemon /api/v1/unknown still enforces auth and returns 404 (not swallowed by SPA fallback).
	resp, _ = doHTTP(t, "GET", d.URL()+"/api/v1/does-not-exist", "", nil, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401 on unknown unauthenticated /api/v1 route, got %d", resp.StatusCode)
	}
	resp, _ = doHTTP(t, "GET", d.URL()+"/api/v1/does-not-exist", d.Token, nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("expected 404 on unknown authenticated /api/v1 route, got %d", resp.StatusCode)
	}
	_ = context.Background()
}

func TestPhase2CStressGoroutineLeak(t *testing.T) {
	// Warm up Go runtime & default HTTP transport idle pool before measuring baseline.
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	for round := 1; round <= 3; round++ {
		home := t.TempDir()
		d, err := New(Options{Home: home, Host: "127.0.0.1", Port: 0})
		if err != nil {
			t.Fatalf("round %d New: %v", round, err)
		}
		if err := d.Start(context.Background()); err != nil {
			t.Fatalf("round %d Start: %v", round, err)
		}

		// Spawn 6 concurrent /ws/events clients + 12 concurrent HTTP callers hitting daemon & workbench routes.
		var wg sync.WaitGroup
		wsClients := make([]*testWS, 6)
		for i := range wsClients {
			ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
			_ = ws.recvJSON(t, 2*time.Second)
			wsClients[i] = ws
		}
		tr := &http.Transport{DisableKeepAlives: true}
		client := &http.Client{Timeout: 3 * time.Second, Transport: tr}
		for g := 0; g < 12; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				paths := []string{"/api/health", "/api/state", "/api/memory", "/api/models", "/api/plugins", "/api/v1/workbench/info", "/"}
				for i := 0; i < 10; i++ {
					p := paths[(id+i)%len(paths)]
					req, _ := http.NewRequest("GET", d.URL()+p, nil)
					if strings.HasPrefix(p, "/api/") && p != "/api/health" {
						req.Header.Set("Authorization", "Bearer "+d.Token)
					}
					resp, err := client.Do(req)
					if err == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
					}
				}
			}(g)
		}
		wg.Wait()
		tr.CloseIdleConnections()

		for _, ws := range wsClients {
			ws.Close()
		}
		if err := d.Stop(); err != nil {
			t.Fatalf("round %d Stop: %v", round, err)
		}
		runtime.GC()
		time.Sleep(150 * time.Millisecond)
		cur := runtime.NumGoroutine()
		t.Logf("round %d goroutines: baseline=%d after_stop=%d delta=%+d", round, baseGoroutines, cur, cur-baseGoroutines)
		if cur > baseGoroutines+4 {
			t.Fatalf("round %d goroutine leak detected: baseline=%d after=%d", round, baseGoroutines, cur)
		}
	}
}

func TestSecretarySessionTranscriptResolution(t *testing.T) {
	t.Run("agy via agy-secretary-state.json and fallback secretary.session", func(t *testing.T) {
		home := t.TempDir()
		agyDir := t.TempDir()
		t.Setenv("AGY_DATA_DIR", agyDir)

		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{
			"secretary_agent": "agy",
			"agy_secretary_model": "gemini-4-neon-high"
		}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// Legacy report log exists too — daemon must NOT fall back to it when live transcript is available.
		if err := os.MkdirAll(filepath.Join(home, "reports"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "reports", "secretary.log"), []byte("=== 2026-12-03T12:00:00Z reminder ===\nold reminder\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		sid1 := "conv-sec-agy-state-1"
		logsDir1 := filepath.Join(agyDir, "brain", sid1, ".system_generated", "logs")
		if err := os.MkdirAll(logsDir1, 0o755); err != nil {
			t.Fatal(err)
		}
		nowTS := time.Now().UTC().Format(time.RFC3339)
		agyJSONL1 := strings.Join([]string{
			fmt.Sprintf(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":%q,"content":"<USER_REQUEST>\nping from curia ui\n</USER_REQUEST>"}`, nowTS),
			fmt.Sprintf(`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":%q,"model":"gemini-4-neon-high","input_tokens":1500,"cache_read_tokens":20000,"output_tokens":120,"content":"pong from live secretary session"}`, nowTS),
		}, "\n") + "\n"
		transcript1 := filepath.Join(logsDir1, "transcript.jsonl")
		if err := os.WriteFile(transcript1, []byte(agyJSONL1), 0o600); err != nil {
			t.Fatal(err)
		}

		restorePID := uds.SetSecretaryPIDMatcherForTest(func(pid int, _ ...string) bool { return pid == os.Getpid() })
		t.Cleanup(restorePID)
		if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), []byte(fmt.Sprintf(`{
			"pid": %d,
			"session_id": %q,
			"status": "running",
			"pane": "%%0"
		}`, os.Getpid(), sid1)), 0o600); err != nil {
			t.Fatal(err)
		}

		d := startTestDaemon(t, Options{Home: home})

		// 1. /api/sessions/secretary/turns resolves live agy transcript
		resp, raw := doHTTP(t, "GET", d.URL()+"/api/sessions/secretary/turns", d.Token, nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("GET secretary turns: %d %s", resp.StatusCode, string(raw))
		}
		var turnsResp map[string]any
		if err := json.Unmarshal(raw, &turnsResp); err != nil {
			t.Fatal(err)
		}
		if turnsResp["source"] != "agy" {
			t.Fatalf("expected source=agy, got %+v (path=%v)", turnsResp["source"], turnsResp["path"])
		}
		if !strings.Contains(string(raw), "pong from live secretary session") {
			t.Fatalf("expected live agy reply in turns, got: %s", string(raw))
		}
		if turnsResp["live_model"] != "gemini-4-neon-high" {
			t.Fatalf("expected live_model=gemini-4-neon-high, got %+v", turnsResp["live_model"])
		}

		// 2. /api/sessions reflects secretary session_id, model, status, metrics
		resp, raw = doHTTP(t, "GET", d.URL()+"/api/sessions", d.Token, nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("GET sessions: %d %s", resp.StatusCode, string(raw))
		}
		var sessResp struct {
			Sessions []map[string]any `json:"sessions"`
		}
		if err := json.Unmarshal(raw, &sessResp); err != nil {
			t.Fatal(err)
		}
		if len(sessResp.Sessions) == 0 || sessResp.Sessions[0]["id"] != "secretary" {
			t.Fatalf("expected secretary session first, got %+v", sessResp.Sessions)
		}
		sec := sessResp.Sessions[0]
		if sec["session_id"] != sid1 {
			t.Fatalf("expected secretary session_id=%s, got %+v", sid1, sec["session_id"])
		}
		if sec["model"] != "gemini-4-neon-high" {
			t.Fatalf("expected secretary model=gemini-4-neon-high, got %+v", sec["model"])
		}
		if sec["status"] != "RUNNING" {
			t.Fatalf("expected secretary status=RUNNING, got %+v", sec["status"])
		}
		if sec["metrics"] == nil {
			t.Fatalf("expected secretary metrics populated, got nil")
		}

		// 3. Removing agy-secretary-state.json falls back cleanly to secretary.session
		if err := os.Remove(filepath.Join(home, "agy-secretary-state.json")); err != nil {
			t.Fatal(err)
		}
		sid2 := "conv-sec-agy-fallback-2"
		logsDir2 := filepath.Join(agyDir, "brain", sid2, ".system_generated", "logs")
		if err := os.MkdirAll(logsDir2, 0o755); err != nil {
			t.Fatal(err)
		}
		agyJSONL2 := fmt.Sprintf(`{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":%q,"model":"gemini-4-neon-high","content":"fallback via secretary.session"}`+"\n", nowTS)
		if err := os.WriteFile(filepath.Join(logsDir2, "transcript.jsonl"), []byte(agyJSONL2), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "secretary.session"), []byte(sid2+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		resp, raw = doHTTP(t, "GET", d.URL()+"/api/sessions/secretary/turns", d.Token, nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("GET secretary turns fallback: %d %s", resp.StatusCode, string(raw))
		}
		if !strings.Contains(string(raw), "fallback via secretary.session") {
			t.Fatalf("expected fallback transcript turns, got: %s", string(raw))
		}
	})

	t.Run("claude via secretary.session and config claude_config_dir", func(t *testing.T) {
		home := t.TempDir()
		claudeDir := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", "")

		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(fmt.Sprintf(`{
			"secretary_agent": "claude",
			"secretary_model": "claude-sonnet-4-5-20250929",
			"claude_config_dir": %q
		}`, claudeDir)), 0o600); err != nil {
			t.Fatal(err)
		}

		sid := "sess-claude-sec-1"
		projDir := filepath.Join(claudeDir, "projects", "sec-proj")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		nowTS := time.Now().UTC().Format(time.RFC3339)
		claudeJSONL := strings.Join([]string{
			fmt.Sprintf(`{"type":"user","timestamp":%q,"uuid":"u1","message":{"role":"user","content":"hello claude secretary"}}`, nowTS),
			fmt.Sprintf(`{"type":"assistant","timestamp":%q,"uuid":"a1","message":{"id":"msg_sec_1","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"claude secretary connected"}],"usage":{"input_tokens":500,"output_tokens":50}}}`, nowTS),
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(projDir, sid+".jsonl"), []byte(claudeJSONL), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "secretary.session"), []byte(sid+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		d := startTestDaemon(t, Options{Home: home})
		resp, raw := doHTTP(t, "GET", d.URL()+"/api/sessions/secretary/turns", d.Token, nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("GET claude secretary turns: %d %s", resp.StatusCode, string(raw))
		}
		var turnsResp map[string]any
		if err := json.Unmarshal(raw, &turnsResp); err != nil {
			t.Fatal(err)
		}
		if turnsResp["source"] != "claude" {
			t.Fatalf("expected source=claude, got %+v", turnsResp["source"])
		}
		if !strings.Contains(string(raw), "claude secretary connected") {
			t.Fatalf("expected claude secretary turns, got: %s", string(raw))
		}
	})
}
