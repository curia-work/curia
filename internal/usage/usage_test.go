package usage

import (
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func pbVarint(v uint64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			out = append(out, b|0x80)
		} else {
			out = append(out, b)
			break
		}
	}
	return out
}

func pbFieldVarint(fn uint64, v uint64) []byte {
	return append(pbVarint((fn<<3)|0), pbVarint(v)...)
}

func pbFieldBytes(fn uint64, data []byte) []byte {
	out := append(pbVarint((fn<<3)|2), pbVarint(uint64(len(data)))...)
	return append(out, data...)
}

func TestPricingAndContextWindows(t *testing.T) {
	cost, ok := CostOf([UsageParts]int64{1_000_000, 0, 0, 1_000_000, 1_000_000}, "claude-opus-4-7", "standard", nil)
	if !ok {
		t.Fatalf("expected claude-opus-4-7 price")
	}
	// 5 + 0.50 + 25 = 30.50
	if math.Abs(cost-30.50) > 1e-9 {
		t.Fatalf("expected 30.50, got %v", cost)
	}

	fastCost, ok := CostOf([UsageParts]int64{1_000_000, 0, 0, 0, 0}, "claude-opus-5-5-20260101", "fast", nil)
	if !ok || math.Abs(fastCost-8.0) > 1e-9 {
		t.Fatalf("expected fast opus-5-5 input=8.0, got ok=%v cost=%v", ok, fastCost)
	}

	w1 := ResolveContextWindow("opus[1m]", "claude", nil, "", 0)
	if w1 == nil || *w1 != 1_000_000 {
		t.Fatalf("expected 1M for opus[1m], got %v", w1)
	}
	w2 := ResolveContextWindow("claude-opus-4-7", "claude", nil, "", 250_000)
	if w2 == nil || *w2 != 1_000_000 {
		t.Fatalf("expected 1M upgrade for >200k observed claude tokens, got %v", w2)
	}
	w3 := ResolveContextWindow("gemini-4-neon-high", "agy", nil, "", 50_000)
	if w3 == nil || *w3 != 512_000 {
		t.Fatalf("expected 512k for gemini-4-neon-high on agy, got %v", w3)
	}
	w4 := ResolveContextWindow("", "codex", nil, "", 10_000)
	if w4 == nil || *w4 != 272_000 {
		t.Fatalf("expected 272k codex default, got %v", w4)
	}
	if hit := CalcCacheHitPct(1000, 2000, 17000); hit == nil || *hit != 85.0 {
		t.Fatalf("expected 85.0 cache hit, got %v", hit)
	}
	if hit := CalcCacheHitPct(0, 0, 0); hit != nil {
		t.Fatalf("expected nil cache hit for 0 tokens, got %v", *hit)
	}
}

func TestAgyContextWindow512kAndOverflowUpgrade(t *testing.T) {
	// 1. 511,300 observed tokens under agy + gemini-4-neon-high -> 512k window & ~99.9%
	obs := int64(511_300)
	win := ResolveContextWindow("gemini-4-neon-high", "agy", nil, "", obs)
	if win == nil || *win != 512_000 {
		t.Fatalf("expected 512_000 window for agy gemini-4-neon-high at 511_300 tokens, got %v", win)
	}
	pct := CalcContextPct(&obs, win)
	if pct == nil || math.Abs(*pct-99.9) > 1e-9 {
		t.Fatalf("expected ctx pct 99.9%% for 511_300/512_000, got %v", pct)
	}

	// 2. All agy Gemini / Orchestrator display names & empty/default fallbacks resolve to 512_000
	for _, model := range []string{
		"gemini-4-neon-high",
		"gemini-4-carbon-medium",
		"gemini-4-hydrogen-high",
		"gemini-4-helium-high",
		"gemini-4-argon-low",
		"Gemini Neon (High)",
		"Gemini Carbon (Medium)",
		"Gemini Hydrogen (High)",
		"Gemini Helium (High)",
		"Gemini Argon (Low)",
		"Orchestrator (Neon)",
		"gemini-pro-orchestrator",
		"",
		"default",
	} {
		w := ResolveContextWindow(model, "agy", nil, "", 200_000)
		if w == nil || *w != 512_000 {
			t.Errorf("model=%q on agy: expected 512_000, got %v", model, w)
		}
	}

	// 3. Observed context > 512_000 upgrades upwards to 1_000_000 (overflow guard)
	for _, model := range []string{"gemini-4-neon-high", "Gemini Neon (High)", ""} {
		w := ResolveContextWindow(model, "agy", nil, "", 600_000)
		if w == nil || *w != 1_000_000 {
			t.Errorf("model=%q on agy with 600k observed: expected 1_000_000 upgrade, got %v", model, w)
		}
	}

	// 4. Explicit annotation `[1m]` and non-agy Gemini remain 1_000_000
	if w := ResolveContextWindow("gemini-4-neon[1m]", "agy", nil, "", 100_000); w == nil || *w != 1_000_000 {
		t.Fatalf("expected explicit [1m] to stay 1_000_000, got %v", w)
	}
	if w := ResolveContextWindow("gemini-4-neon-high", "", nil, "", 100_000); w == nil || *w != 1_000_000 {
		t.Fatalf("expected non-agy gemini-4-neon-high to stay 1_000_000, got %v", w)
	}
}

func TestClaudeSubagentsAndDedup(t *testing.T) {
	root := t.TempDir()
	cdir := filepath.Join(root, "claude")
	proj := filepath.Join(cdir, "projects", "demo")
	subDir := filepath.Join(proj, "sess-1", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Same message.id twice (streaming update) should be deduplicated, not doubled.
	mainContent := "" +
		`{"type":"assistant","timestamp":"2026-12-22T11:00:00Z","message":{"id":"msg-1","model":"claude-opus-4-7","usage":{"input_tokens":1000,"cache_creation_input_tokens":500,"cache_read_input_tokens":8500,"output_tokens":50}}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-12-22T11:00:01Z","message":{"id":"msg-1","model":"claude-opus-4-7","usage":{"input_tokens":1000,"cache_creation_input_tokens":500,"cache_read_input_tokens":8500,"output_tokens":200}}}` + "\n"
	subContent := `{"type":"assistant","timestamp":"2026-12-22T11:00:02Z","message":{"id":"sub-1","model":"claude-haiku-4-5","usage":{"input_tokens":500,"cache_creation_input_tokens":0,"cache_read_input_tokens":4500,"output_tokens":100}}}` + "\n"

	mainPath := filepath.Join(proj, "sess-1.jsonl")
	if err := os.WriteFile(mainPath, []byte(mainContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "agent-1.jsonl"), []byte(subContent), 0o644); err != nil {
		t.Fatal(err)
	}

	col := NewCollector()
	m := col.CollectSessionMetrics(SessionCollectOptions{
		Engine:     "claude",
		SessionID:  "sess-1",
		ClaudeDirs: []string{cdir},
	})
	// Main latest_ctx = 1000 + 500 + 8500 = 10000 (5.0% of 200000)
	if m.ContextTokens == nil || *m.ContextTokens != 10000 {
		t.Fatalf("expected context_tokens=10000, got %v", m.ContextTokens)
	}
	if m.ContextPct == nil || *m.ContextPct != 5.0 {
		t.Fatalf("expected context_pct=5.0, got %v", m.ContextPct)
	}
	// Combined: inp=1500, cc=500, cr=13000, out=300 => total=15300
	if m.TokensTotal == nil || *m.TokensTotal != 15300 {
		t.Fatalf("expected tokens_total=15300, got %v", m.TokensTotal)
	}
	// Cache hit = 13000 / 15000 = 86.7%
	if m.CacheHitRate == nil || *m.CacheHitRate != 86.7 {
		t.Fatalf("expected cache_hit_rate=86.7, got %v", m.CacheHitRate)
	}
}

func TestCodexCumulativeDeltaAndWindow(t *testing.T) {
	root := t.TempDir()
	cdir := filepath.Join(root, "codex")
	rdir := filepath.Join(cdir, "sessions", "2026", "12", "22")
	if err := os.MkdirAll(rdir, 0o755); err != nil {
		t.Fatal(err)
	}
	rpath := filepath.Join(rdir, "rollout-2026-codex-1.jsonl")
	content := "" +
		`{"timestamp":"2026-12-22T10:00:00Z","type":"session_meta","payload":{"model":"gpt-5.3-codex"}}` + "\n" +
		`{"timestamp":"2026-12-22T10:01:00Z","type":"event_msg","payload":{"type":"token_count","info":{"model_context_window":272000,"last_token_usage":{"input_tokens":10000,"cached_input_tokens":8000,"output_tokens":200},"total_token_usage":{"input_tokens":10000,"cached_input_tokens":8000,"output_tokens":200}}}}` + "\n" +
		`{"timestamp":"2026-12-22T10:02:00Z","type":"event_msg","payload":{"type":"token_count","info":{"model_context_window":272000,"last_token_usage":{"input_tokens":15000,"cached_input_tokens":12000,"output_tokens":300},"total_token_usage":{"input_tokens":25000,"cached_input_tokens":20000,"output_tokens":500}}}}` + "\n"
	if err := os.WriteFile(rpath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	col := NewCollector()
	m := col.CollectSessionMetrics(SessionCollectOptions{
		Engine:    "codex",
		SessionID: "codex-1",
		CodexDirs: []string{cdir},
	})
	if m.ContextWindow == nil || *m.ContextWindow != 272000 {
		t.Fatalf("expected 272000 window, got %v", m.ContextWindow)
	}
	if m.ContextTokens == nil || *m.ContextTokens != 15000 {
		t.Fatalf("expected 15000 ctx, got %v", m.ContextTokens)
	}
	// uncached=5000, cached=20000, out=500 => total=25500, hit=80.0%
	if m.TokensTotal == nil || *m.TokensTotal != 25500 {
		t.Fatalf("expected 25500 total, got %v", m.TokensTotal)
	}
	if m.CacheHitRate == nil || *m.CacheHitRate != 80.0 {
		t.Fatalf("expected 80.0 hit rate, got %v", m.CacheHitRate)
	}
}

func TestAgyDBReadAndTodaySummary(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "curia")
	agyDir := filepath.Join(root, "agy")
	dbPath := filepath.Join(agyDir, "conversations", "sid-today.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Truncate(time.Hour).Add(5 * time.Minute)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec("PRAGMA journal_mode=WAL")
	_, _ = db.Exec("CREATE TABLE gen_metadata (data BLOB)")
	_, _ = db.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY, metadata BLOB)")
	genMeta := pbFieldBytes(1, append(pbFieldBytes(4, pbFieldVarint(1, 1)), pbFieldBytes(19, []byte("gemini-4-neon-high"))...))
	_, _ = db.Exec("INSERT INTO gen_metadata (data) VALUES (?)", genMeta)

	tsBlob := pbFieldVarint(1, uint64(now.Unix()))
	usageBlob := append(pbFieldVarint(1, 1), pbFieldVarint(2, 10000)...)
	usageBlob = append(usageBlob, pbFieldVarint(3, 2000)...)
	usageBlob = append(usageBlob, pbFieldVarint(5, 90000)...)
	usageBlob = append(usageBlob, pbFieldBytes(7, []byte("resp-today"))...)
	stepMeta := append(pbFieldBytes(1, tsBlob), pbFieldBytes(9, usageBlob)...)
	_, _ = db.Exec("INSERT INTO steps (idx, metadata) VALUES (0, ?)", stepMeta)
	_ = db.Close()

	col := NewCollector()
	sum := col.CollectTodaySummary(TodaySummaryOptions{
		Home:   home,
		AgyDir: agyDir,
		Now:    now,
		SessionSources: []SessionSource{
			{Engine: "agy", SessionID: "sid-today"},
		},
	})
	if sum.TokensToday == nil || *sum.TokensToday != 102000 {
		t.Fatalf("expected 102000 tokens today, got %v", sum.TokensToday)
	}
	if sum.CacheHitRate == nil || *sum.CacheHitRate != 90.0 {
		t.Fatalf("expected 90.0 cache hit, got %v", sum.CacheHitRate)
	}
	// 10k*3 + 90k*0.15 + 2k*15 = 0.03 + 0.0135 + 0.03 = 0.0735
	if sum.ComputedUSD == nil || math.Abs(*sum.ComputedUSD-0.0735) > 1e-6 {
		t.Fatalf("expected 0.0735 USD, got %v", sum.ComputedUSD)
	}
}

func TestBudgetAndAgyQuota(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	// Per-worker soft warning at 85% and hard stop at 100%
	wdir := filepath.Join(home, "workers", "alpha")
	if err := os.MkdirAll(wdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wdir, "budget_usd"), []byte("10.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d := CheckBudget(home, "alpha", 0, 5.0, now); !d.Active || d.Scope != "worker" || d.State != "ok" {
		t.Fatalf("expected active worker ok, got %+v", d)
	}
	if d := CheckBudget(home, "alpha", 0, 8.6, now); d.State != "soft_warn" || d.Scope != "worker" {
		t.Fatalf("expected worker soft_warn, got %+v", d)
	}
	if d := CheckBudget(home, "alpha", 0, 10.0, now); d.State != "exceeded" || d.Scope != "worker" {
		t.Fatalf("expected worker exceeded, got %+v", d)
	}

	// Global budget window
	usd := 20.0
	bw := BudgetWindow{
		Start: now.Add(-1 * time.Hour).Format(time.RFC3339),
		Until: now.Add(1 * time.Hour).Format(time.RFC3339),
		USD:   &usd,
	}
	b, _ := json.Marshal(bw)
	if err := os.WriteFile(filepath.Join(home, "budget.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if d := CheckBudget(home, "other", 17.5, 0, now); d.State != "soft_warn" || d.Scope != "global" {
		t.Fatalf("expected global soft_warn, got %+v", d)
	}
	if d := CheckBudget(home, "other", 21.0, 0, now); d.State != "exceeded" || d.Scope != "global" {
		t.Fatalf("expected global exceeded, got %+v", d)
	}

	// Priority: global exceeded MUST override worker soft_warn!
	if d := CheckBudget(home, "alpha", 21.0, 8.6, now); d.State != "exceeded" || d.Scope != "global" {
		t.Fatalf("expected global exceeded to override worker soft_warn, got %+v", d)
	}
	// Priority: global soft_warn MUST override worker ok!
	if d := CheckBudget(home, "alpha", 17.5, 5.0, now); d.State != "soft_warn" || d.Scope != "global" {
		t.Fatalf("expected global soft_warn to override worker ok, got %+v", d)
	}
	// Priority: worker exceeded MUST override global soft_warn!
	if d := CheckBudget(home, "alpha", 17.5, 10.5, now); d.State != "exceeded" || d.Scope != "worker" {
		t.Fatalf("expected worker exceeded to override global soft_warn, got %+v", d)
	}
	// Priority: global frozen MUST override worker soft_warn!
	bwFrozen := bw
	bwFrozen.Frozen = true
	bf, _ := json.Marshal(bwFrozen)
	if err := os.WriteFile(filepath.Join(home, "budget.json"), bf, 0o644); err != nil {
		t.Fatal(err)
	}
	if d := CheckBudget(home, "alpha", 1.0, 8.6, now); d.State != "exceeded" || d.Scope != "global" {
		t.Fatalf("expected global frozen to override worker soft_warn, got %+v", d)
	}

	// Cache eviction helper stays bounded by maxCache
	m := map[string]int{}
	for i := 0; i < 10; i++ {
		evictCacheIfFull(m, 4)
		m[string(rune('a'+i))] = i
	}
	if len(m) > 4 {
		t.Fatalf("expected cache size <= 4 after eviction, got %d", len(m))
	}

	// Platform 5h/7d quota reading
	quotaDoc := map[string]any{
		"updated_at": now.Add(-30 * time.Second).Format(time.RFC3339),
		"buckets": []map[string]any{
			{"id": "gemini-weekly", "remaining": 0.95, "reset_time": now.Add(48 * time.Hour).Format(time.RFC3339)},
			{"id": "gemini-5h", "remaining": 0.72, "reset_time": now.Add(2 * time.Hour).Format(time.RFC3339)},
			{"id": "3p-5h", "remaining": 0.50, "reset_time": now.Add(1 * time.Hour).Format(time.RFC3339)},
		},
	}
	qb, _ := json.Marshal(quotaDoc)
	if err := os.WriteFile(filepath.Join(home, "agy-quota.json"), qb, 0o644); err != nil {
		t.Fatal(err)
	}
	q := ReadAgyQuota(home, "gemini-4-neon-high", now, 120*time.Second)
	if q == nil || q.Stale || len(q.Buckets) != 2 {
		t.Fatalf("unexpected quota: %+v", q)
	}
	if q.Buckets[0].Label != "5h" || q.Buckets[0].RemainingPct != 72.0 {
		t.Fatalf("expected 5h=72%%, got %+v", q.Buckets[0])
	}
	if q.Buckets[1].Label != "7d" || q.Buckets[1].RemainingPct != 95.0 {
		t.Fatalf("expected 7d=95%%, got %+v", q.Buckets[1])
	}
}

func TestCollectorSkipsStaleFilesAndReusesCache(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "curia")
	agyDir := filepath.Join(root, "agy")
	claudeDir := filepath.Join(root, "claude")
	if err := os.MkdirAll(filepath.Join(agyDir, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(claudeDir, "projects", "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Truncate(time.Minute)
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	staleTime := startOfDay.Add(-48 * time.Hour)

	createAgyDB := func(sid string, ts time.Time) string {
		dbPath := filepath.Join(agyDir, "conversations", sid+".db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = db.Exec("PRAGMA journal_mode=WAL")
		_, _ = db.Exec("CREATE TABLE gen_metadata (data BLOB)")
		_, _ = db.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY, metadata BLOB)")
		genMeta := pbFieldBytes(1, append(pbFieldBytes(4, pbFieldVarint(1, 1)), pbFieldBytes(19, []byte("gemini-4-neon-high"))...))
		_, _ = db.Exec("INSERT INTO gen_metadata (data) VALUES (?)", genMeta)
		tsBlob := pbFieldVarint(1, uint64(ts.Unix()))
		usageBlob := append(pbFieldVarint(1, 1), pbFieldVarint(2, 5000)...)
		usageBlob = append(usageBlob, pbFieldVarint(3, 1000)...)
		usageBlob = append(usageBlob, pbFieldVarint(5, 20000)...)
		usageBlob = append(usageBlob, pbFieldBytes(7, []byte("resp-"+sid))...)
		stepMeta := append(pbFieldBytes(1, tsBlob), pbFieldBytes(9, usageBlob)...)
		_, _ = db.Exec("INSERT INTO steps (idx, metadata) VALUES (0, ?)", stepMeta)
		_ = db.Close()
		return dbPath
	}

	// 1. Stale agy DB (mtime 2 days before today) -> must be skipped without opening SQLite.
	staleDB := createAgyDB("sid-stale", staleTime)
	_ = os.Remove(staleDB + "-wal")
	_ = os.Remove(staleDB + "-shm")
	if err := os.Chtimes(staleDB, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}

	// 2. Active agy DB whose main .db mtime is stale, but -wal sidecar was updated today -> must NOT be skipped!
	walDB := createAgyDB("sid-wal-active", now)
	if err := os.WriteFile(walDB+"-wal", []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(walDB, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(walDB+"-wal", now, now); err != nil {
		t.Fatal(err)
	}

	// 3. Stale claude JSONL (mtime 2 days before today) -> must be skipped without reading.
	staleClaude := filepath.Join(claudeDir, "projects", "demo", "claude-stale.jsonl")
	staleLine := `{"type":"assistant","timestamp":"` + staleTime.Format(time.RFC3339) + `","message":{"id":"m-old","model":"claude-opus-4-7","usage":{"input_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":100}}}` + "\n"
	if err := os.WriteFile(staleClaude, []byte(staleLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(staleClaude, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}

	// 4. Fresh claude JSONL from today -> parsed once, cached on subsequent calls.
	freshClaude := filepath.Join(claudeDir, "projects", "demo", "claude-today.jsonl")
	freshLine := `{"type":"assistant","timestamp":"` + now.Format(time.RFC3339) + `","message":{"id":"m-new","model":"claude-opus-4-7","usage":{"input_tokens":2000,"cache_creation_input_tokens":0,"cache_read_input_tokens":8000,"output_tokens":500}}}` + "\n"
	if err := os.WriteFile(freshClaude, []byte(freshLine), 0o644); err != nil {
		t.Fatal(err)
	}

	col := NewCollector()
	opts := OwnerUsageOptions{
		Home:       home,
		AgyDir:     agyDir,
		ClaudeDirs: []string{claudeDir},
		Since:      &startOfDay,
		Sessions: []OwnerSession{
			{Owner: "old-agy", Engine: "agy", SessionID: "sid-stale"},
			{Owner: "wal-agy", Engine: "agy", SessionID: "sid-wal-active"},
			{Owner: "old-claude", Engine: "claude", SessionID: "claude-stale"},
			{Owner: "new-claude", Engine: "claude", SessionID: "claude-today"},
		},
	}

	// First scan: stale files skipped, fresh files opened/read once.
	res1 := col.CollectUsageByOwner(opts)
	st1 := col.Stats()
	if st1.DBOpens != 1 {
		t.Fatalf("expected 1 SQLite DB open (only sid-wal-active), got %+v", st1)
	}
	if st1.JSONLReads != 1 {
		t.Fatalf("expected 1 JSONL read (only claude-today), got %+v", st1)
	}
	if st1.SkippedStale < 2 {
		t.Fatalf("expected >= 2 stale skips, got %+v", st1)
	}
	if len(res1["wal-agy"]) == 0 || len(res1["new-claude"]) == 0 {
		t.Fatalf("expected today usage for wal-agy and new-claude, got %+v", res1)
	}
	if len(res1["old-agy"]) != 0 || len(res1["old-claude"]) != 0 {
		t.Fatalf("expected no today usage for stale owners, got %+v", res1)
	}

	// Second scan on unchanged files: 0 additional DB opens, 0 additional JSONL reads, 2 cache hits.
	_ = col.CollectUsageByOwner(opts)
	st2 := col.Stats()
	if st2.DBOpens != st1.DBOpens {
		t.Fatalf("second scan re-opened SQLite DB despite unchanged mtime/size: before=%+v after=%+v", st1, st2)
	}
	if st2.JSONLReads != st1.JSONLReads {
		t.Fatalf("second scan re-read JSONL despite unchanged mtime/size: before=%+v after=%+v", st1, st2)
	}
	if st2.CacheHits < 2 {
		t.Fatalf("expected >= 2 cache hits on second scan, got %+v", st2)
	}
}

func TestCollectTodaySummary_AutoIncludesActiveAgySecretaryWALAcrossMidnight(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "curia")
	agyDir := filepath.Join(root, "agy")
	if err := os.MkdirAll(filepath.Join(agyDir, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}

	sid := "sec-midnight-wal"
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), []byte(`{"session_id":"`+sid+`","status":"IDLE"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	yesterday := todayStart.Add(-5 * time.Hour)
	todayStep := todayStart.Add(5 * time.Minute)
	if todayStep.After(now) {
		todayStep = todayStart.Add(time.Second)
	}

	dbPath := filepath.Join(agyDir, "conversations", sid+".db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, _ = db.Exec("PRAGMA journal_mode=WAL")
	_, _ = db.Exec("PRAGMA wal_autocheckpoint=0")
	_, _ = db.Exec("CREATE TABLE gen_metadata (data BLOB)")
	_, _ = db.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY, metadata BLOB)")
	genMeta := pbFieldBytes(1, append(pbFieldBytes(4, pbFieldVarint(1, 1)), pbFieldBytes(19, []byte("gemini-4-neon-high"))...))
	_, _ = db.Exec("INSERT INTO gen_metadata (data) VALUES (?)", genMeta)

	writeStep := func(idx int, ts time.Time, inp, outTok, cr uint64, respID string) {
		tsBlob := pbFieldVarint(1, uint64(ts.Unix()))
		usageBlob := append(pbFieldVarint(1, 1), pbFieldVarint(2, inp)...)
		usageBlob = append(usageBlob, pbFieldVarint(3, outTok)...)
		usageBlob = append(usageBlob, pbFieldVarint(5, cr)...)
		usageBlob = append(usageBlob, pbFieldBytes(7, []byte(respID))...)
		stepMeta := append(pbFieldBytes(1, tsBlob), pbFieldBytes(9, usageBlob)...)
		if _, err := db.Exec("INSERT INTO steps (idx, metadata) VALUES (?, ?)", idx, stepMeta); err != nil {
			t.Fatal(err)
		}
	}

	writeStep(0, yesterday, 100_000, 10_000, 900_000, "resp-prev-day")
	_, _ = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	if err := os.Chtimes(dbPath, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}

	// New turn today sits only in -wal while main .db mtime remains yesterday.
	writeStep(1, todayStep, 10_000, 2_000, 90_000, "resp-today-wal")
	if err := os.Chtimes(dbPath, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}

	col := NewCollector()
	// SessionSources intentionally empty: CollectTodaySummary must still discover active secretary.
	sum := col.CollectTodaySummary(TodaySummaryOptions{
		Home:   home,
		AgyDir: agyDir,
		Now:    now,
	})
	if sum.TokensToday == nil || *sum.TokensToday != 102_000 {
		t.Fatalf("expected 102000 today tokens from secretary WAL, got %v", sum.TokensToday)
	}
	if sum.CacheHitRate == nil || *sum.CacheHitRate != 90.0 {
		t.Fatalf("expected 90.0 cache hit rate, got %v", sum.CacheHitRate)
	}
	if sum.ComputedUSD == nil || math.Abs(*sum.ComputedUSD-0.0735) > 1e-6 {
		t.Fatalf("expected 0.0735 USD, got %v", sum.ComputedUSD)
	}
}

func TestCollectSessionContextWith5m1hCacheSplitAndCost(t *testing.T) {
	root := t.TempDir()
	cdir := filepath.Join(root, "claude")
	proj := filepath.Join(cdir, "projects", "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}

	line := `{"type":"assistant","timestamp":"2026-12-30T07:00:00Z","message":{"id":"m-1","model":"claude-sonnet-4-6","usage":{"input_tokens":10000,"cache_creation_input_tokens":6000,"cache_creation":{"ephemeral_5m_input_tokens":4000,"ephemeral_1h_input_tokens":2000},"cache_read_input_tokens":84000,"output_tokens":2000}}}` + "\n"
	if err := os.WriteFile(filepath.Join(proj, "sess-ctx-1.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	col := NewCollector()
	sc := col.CollectSessionContext(SessionCollectOptions{
		Engine:     "claude",
		SessionID:  "sess-ctx-1",
		ClaudeDirs: []string{cdir},
	}, nil)

	if sc.Model != "claude-sonnet-4-6" {
		t.Fatalf("expected model claude-sonnet-4-6, got %q", sc.Model)
	}
	if sc.ContextTokens == nil || *sc.ContextTokens != 100_000 {
		t.Fatalf("expected context_tokens=100000, got %v", sc.ContextTokens)
	}
	if sc.ContextWindow == nil || *sc.ContextWindow != 200_000 {
		t.Fatalf("expected context_window=200000, got %v", sc.ContextWindow)
	}
	if sc.RemainingTokens == nil || *sc.RemainingTokens != 100_000 {
		t.Fatalf("expected remaining_tokens=100000, got %v", sc.RemainingTokens)
	}
	if sc.ContextPct == nil || *sc.ContextPct != 50.0 {
		t.Fatalf("expected context_pct=50.0, got %v", sc.ContextPct)
	}
	if sc.CacheHitRate == nil || *sc.CacheHitRate != 84.0 {
		t.Fatalf("expected cache_hit_rate=84.0, got %v", sc.CacheHitRate)
	}
	if sc.TokenBreakdown == nil || sc.TokenBreakdown.CacheCreation5mTokens != 4000 || sc.TokenBreakdown.CacheCreation1hTokens != 2000 {
		t.Fatalf("expected 5m=4000 and 1h=2000 cache creation breakdown, got %+v", sc.TokenBreakdown)
	}
	// claude-sonnet-4-6 rates: [3, 3.75, 6, 0.30, 15] per 1M
	// 10k*3 + 4k*3.75 + 2k*6 + 84k*0.30 + 2k*15 = (30000 + 15000 + 12000 + 25200 + 30000)/1e6 = 0.1122
	if sc.EstimatedCostUSD == nil || math.Abs(*sc.EstimatedCostUSD-0.1122) > 1e-6 {
		t.Fatalf("expected estimated_cost_usd=0.1122, got %v", sc.EstimatedCostUSD)
	}

	// Missing session returns empty context without inventing fields
	empty := col.CollectSessionContext(SessionCollectOptions{
		Engine:     "claude",
		SessionID:  "nonexistent",
		Model:      "claude-sonnet-4-6",
		ClaudeDirs: []string{cdir},
	}, nil)
	if empty.ContextTokens != nil || empty.ContextPct != nil || empty.RemainingTokens != nil || empty.EstimatedCostUSD != nil || empty.TokenBreakdown != nil {
		t.Fatalf("expected nil metrics for missing session, got %+v", empty)
	}
	if empty.Model != "claude-sonnet-4-6" {
		t.Fatalf("expected fallback model preserved, got %q", empty.Model)
	}
}
