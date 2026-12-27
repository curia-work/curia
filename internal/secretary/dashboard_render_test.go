package secretary

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/util"
)

func TestDisplayWidthAndWordWrap(t *testing.T) {
	if got := DisplayWidth("待办事项"); got != 8 {
		t.Fatalf("DisplayWidth(待办事项) = %d, want 8", got)
	}
	if got := DisplayWidth("Oracle Cloud"); got != 12 {
		t.Fatalf("DisplayWidth(Oracle Cloud) = %d, want 12", got)
	}
	if got := CutToWidth("Oracle中文测试", 9); DisplayWidth(got) > 9 || got != "Oracle中" {
		t.Fatalf("CutToWidth(Oracle中文测试, 9) = %q (w=%d), want Oracle中", got, DisplayWidth(got))
	}

	// Verify WrapSegs never splits English words mid-word like "Alwa / ys" or "Produ / cts".
	segs := []DashSeg{{Text: "挂手机流量注册 Oracle Cloud Always Free (Products -> Container Registry)"}}
	lines := WrapSegs(segs, 32, 32)
	if len(lines) < 2 {
		t.Fatalf("expected wrapped lines, got %d", len(lines))
	}
	for i, ln := range lines {
		plain := PaintLine(ln, true)
		if w := DisplayWidth(plain); w > 32 {
			t.Fatalf("line %d exceeds 32 cols (got %d): %q", i, w, plain)
		}
		for _, broken := range []string{"Alwa", "Produ", "Contai", "Regis"} {
			if strings.HasSuffix(strings.TrimSpace(plain), broken) {
				t.Fatalf("line %d split English word mid-word (%s): %q", i, broken, plain)
			}
		}
	}
}

func TestRenderDashboardFramesIsolatedAndClamped(t *testing.T) {
	home := t.TempDir()
	// Set Chinese language to match default user experience.
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	qs := queue.NewStore(home)
	if _, err := qs.AddNotice("挂手机流量注册 Oracle Cloud Always Free（优先新加坡/悉尼区）", "secretary"); err != nil {
		t.Fatal(err)
	}
	if _, err := qs.AddNotice("按需注册 Brevo 免费账号及 Azure Pipelines", "secretary"); err != nil {
		t.Fatal(err)
	}
	if _, err := qs.AddNotice("在 Vultr 控制台（Products -> Container Registry）开启 Tag Retention Policy", "ops-image-retention"); err != nil {
		t.Fatal(err)
	}
	if _, err := qs.AddQueueItem("是否开启新部署通道？", queue.AddQueueOptions{Worker: "deploy-w", Priority: "high"}); err != nil {
		t.Fatal(err)
	}

	reg := registry.New(home)
	now := time.Now()
	if err := reg.Update(func(d *registry.Registry) error {
		d.Focus = "worker-alpha"
		d.Workers["worker-alpha"] = registry.Worker{
			"status":         "PROGRESS",
			"model":          "claude-opus-4-6",
			"last_summary":   "正在修复 tmux 右边栏渲染与宽字符折行",
			"last_report_at": now.Add(-5 * time.Minute).Format(time.RFC3339),
		}
		d.Workers["worker-beta"] = registry.Worker{
			"status":         "NEED_DECISION",
			"model":          "gpt-5.4",
			"pending_ask":    "是否合并 PR #42？",
			"last_report_at": now.Add(-12 * time.Minute).Format(time.RFC3339),
		}
		d.Workers["worker-old"] = registry.Worker{
			"status":       "SHELVED",
			"last_summary": "已搁置的旧任务",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	remStore := lifecycle.NewReminderStore(home, nil)
	if _, _, err := remStore.Add(now.Add(2*time.Hour).Format(time.RFC3339), "secretary", "检查夜间构建状态", "", ""); err != nil {
		t.Fatal(err)
	}

	ctrl := NewController(home)
	const cols, rows = 51, 8

	checkFrame := func(what string, spend string) (DashViewResult, string) {
		t.Helper()
		res := ctrl.RenderDashboardFrame(what, DashRenderOptions{
			Width:     cols,
			Height:    rows,
			NoColor:   false,
			Now:       now,
			SpendLine: spend,
		})
		if len(res.Lines) > rows {
			t.Fatalf("%s: rendered %d lines > height %d", what, len(res.Lines), rows)
		}
		if strings.Contains(res.Frame, "\x1b[2J") {
			t.Fatalf("%s: frame must not contain \\x1b[2J (causes scrollback pollution)", what)
		}
		if len(res.Lines) == rows && strings.HasSuffix(res.Frame, "\n") {
			t.Fatalf("%s: full-height frame must not end with trailing newline", what)
		}
		// Must have reverse-bold title bar ANSI styling.
		if !strings.Contains(res.Frame, "\x1b[1;7m") {
			t.Fatalf("%s: expected reverse-bold title bar in frame", what)
		}
		for i, ln := range res.Lines {
			plain := util.StripANSI(PaintLine(ln, false))
			if w := DisplayWidth(plain); w > cols {
				t.Fatalf("%s: row %d width %d > %d: %q", what, i, w, cols, plain)
			}
		}
		return res, util.StripANSI(res.Frame)
	}

	// Pane 1: notices only
	_, p1 := checkFrame("notices", "")
	if !strings.Contains(p1, "待办事项") || !strings.Contains(p1, "Oracle Cloud") {
		t.Fatalf("notices pane missing expected content:\n%s", p1)
	}
	if strings.Contains(p1, "决策队列") || strings.Contains(p1, "worker-alpha") || strings.Contains(p1, "检查夜间构建状态") {
		t.Fatalf("notices pane cross-wired with other pane content:\n%s", p1)
	}

	// Pane 2: queue only
	_, p2 := checkFrame("queue", "")
	if !strings.Contains(p2, "决策队列") || !strings.Contains(p2, "是否开启新部署通道") {
		t.Fatalf("queue pane missing expected content:\n%s", p2)
	}
	if strings.Contains(p2, "Oracle Cloud") || strings.Contains(p2, "worker-alpha") || strings.Contains(p2, "检查夜间构建状态") {
		t.Fatalf("queue pane cross-wired with other pane content:\n%s", p2)
	}

	// Pane 3: status only (MUST NOT show notices!)
	_, p3 := checkFrame("status", "今日花费 $1.23 · 45k tok")
	if !strings.Contains(p3, "任务进展") || !strings.Contains(p3, "worker-alpha") || !strings.Contains(p3, "worker-beta") {
		t.Fatalf("status pane missing expected workers:\n%s", p3)
	}
	if !strings.Contains(p3, "今日花费 $1.23") {
		t.Fatalf("status pane missing today's spend footer:\n%s", p3)
	}
	if strings.Contains(p3, "Oracle Cloud") || strings.Contains(p3, "Brevo") || strings.Contains(p3, "Vultr") {
		t.Fatalf("status pane cross-wired with notices:\n%s", p3)
	}

	// Pane 4: reminders only
	_, p4 := checkFrame("reminders", "")
	if !strings.Contains(p4, "定时任务") || !strings.Contains(p4, "检查夜间构建状态") {
		t.Fatalf("reminders pane missing expected content:\n%s", p4)
	}
	if strings.Contains(p4, "Oracle Cloud") || strings.Contains(p4, "worker-alpha") {
		t.Fatalf("reminders pane cross-wired with other pane content:\n%s", p4)
	}
}

func TestDashViewScrollAndFoldAndNoColor(t *testing.T) {
	home := t.TempDir()
	_ = config.Load(home)
	qs := queue.NewStore(home)
	for i := 0; i < 12; i++ {
		if _, err := qs.AddNotice("Long notice item number with English words Always Products Retention", "sec"); err != nil {
			t.Fatal(err)
		}
	}
	ctrl := NewController(home)

	// Narrow 40x6 viewport triggers scroll indicator
	res := ctrl.RenderDashboardFrame("notices", DashRenderOptions{
		Width:   40,
		Height:  6,
		NoColor: true,
		Top:     0,
	})
	if strings.Contains(res.Frame, "\x1b[") {
		// Only allow \x1b[K / \x1b[J clearing sequences, not SGR color codes (\x1b[...m)
		if strings.Contains(res.Frame, "m") && strings.Contains(res.Frame, "\x1b[1") {
			t.Fatalf("NoColor frame emitted SGR color codes: %q", res.Frame)
		}
	}
	plain := util.StripANSI(res.Frame)
	if !strings.Contains(plain, "↓") {
		t.Fatalf("expected scroll-down indicator on overflowing 40x6 pane, got:\n%s", plain)
	}

	// Scroll down -> shows scroll-up indicator
	res2 := ctrl.RenderDashboardFrame("notices", DashRenderOptions{
		Width:   40,
		Height:  6,
		NoColor: true,
		Top:     4,
	})
	plain2 := util.StripANSI(res2.Frame)
	if !strings.Contains(plain2, "↑") {
		t.Fatalf("expected scroll-up indicator when Top=4, got:\n%s", plain2)
	}

	// Unfold first item -> wraps across multiple lines without mid-word split
	opened := map[string]bool{res.Blocks[0].Key: true}
	resOpen := ctrl.RenderDashboardFrame("notices", DashRenderOptions{
		Width:   36,
		Height:  10,
		NoColor: true,
		Opened:  opened,
	})
	if len(resOpen.Blocks[0].Unfolded) <= 1 {
		t.Fatalf("expected unfolded block to span >1 lines, got %d", len(resOpen.Blocks[0].Unfolded))
	}
}

func TestParseDashInput(t *testing.T) {
	act := ParseDashInput([]byte("\x1b[<64;10;3M\x1b[<65;10;3M\x1b[<65;10;3M\x1b[<0;12;1M\x1b[<0;12;4M\t"), 5)
	if act.Scroll != 3 {
		t.Fatalf("Scroll = %d, want 3", act.Scroll)
	}
	if len(act.Clicks) != 2 || act.Clicks[0] != 0 || act.Clicks[1] != 3 {
		t.Fatalf("Clicks = %v, want [0 3]", act.Clicks)
	}
	if !act.ToggleAll {
		t.Fatalf("expected ToggleAll = true")
	}
	if act.Quit {
		t.Fatalf("expected Quit = false")
	}

	q := ParseDashInput([]byte("q"), 5)
	if !q.Quit {
		t.Fatalf("expected q to set Quit = true")
	}
}

func TestRenderWorkerSidebarFrame(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	reg := registry.New(home)
	if err := reg.Update(func(d *registry.Registry) error {
		d.Workers["w-render"] = registry.Worker{
			"status":         "PROGRESS",
			"agent":          "agy",
			"model":          "claude-opus-4-6",
			"dir":            "/tmp/my-project",
			"task":           "修复 tmux worker 右边栏渲染与 Oracle Cloud Always Free 宽字符折行",
			"last_summary":   "已完成 alt-screen 与 SGR mouse 改造",
			"started_at":     now.Add(-15 * time.Minute).Format(time.RFC3339),
			"last_report_at": now.Add(-2 * time.Minute).Format(time.RFC3339),
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "reports"), 0o755); err != nil {
		t.Fatal(err)
	}
	repLog := "2026-12-26T22:40:00+08:00 worker→secretary\nTYPE: PROGRESS\nDID: 排查 worker 右边栏根因\n---\n2026-12-26T22:45:00+08:00 worker→secretary\nTYPE: DONE\nDID: 完成全部修复\n"
	if err := os.WriteFile(filepath.Join(home, "reports", "w-render.log"), []byte(repLog), 0o600); err != nil {
		t.Fatal(err)
	}

	ctrl := NewController(home)
	const cols, rows = 44, 18
	res := ctrl.RenderWorkerSidebarFrame("w-render", DashRenderOptions{
		Width:   cols,
		Height:  rows,
		NoColor: false,
		Now:     now,
	})
	if len(res.Lines) > rows {
		t.Fatalf("worker sidebar rendered %d lines > %d", len(res.Lines), rows)
	}
	if !strings.Contains(res.Frame, "\x1b[1;7m") {
		t.Fatalf("worker sidebar missing reverse-bold title bar")
	}
	if strings.Contains(res.Frame, "\x1b[2J") {
		t.Fatalf("worker sidebar must not contain \\x1b[2J")
	}
	for i, ln := range res.Lines {
		plain := util.StripANSI(PaintLine(ln, false))
		if w := DisplayWidth(plain); w > cols {
			t.Fatalf("worker sidebar row %d width %d > %d: %q", i, w, cols, plain)
		}
	}
	plainAll := util.StripANSI(res.Frame)
	for _, want := range []string{"w-render", "agy", "my-project", "最新进展", "最近汇报", "DONE", "点击回主窗"} {
		if !strings.Contains(plainAll, want) {
			t.Fatalf("worker sidebar missing %q:\n%s", want, plainAll)
		}
	}
}

func TestSpendTodayLineReusesCollectorAndSkipsStale(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "curia")
	claudeDir := filepath.Join(root, "claude")
	projDir := filepath.Join(claudeDir, "projects", "curia")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "history", "2020-01-01"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh","secretary_agent":"claude"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Truncate(time.Minute)
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	staleTime := startOfDay.Add(-72 * time.Hour)

	// Ancient archived history worker (should be skipped by ManagedOwnerSessionsSince cutoff)
	oldHist := "---\nworker: \"ancient-w\"\nagent: \"claude\"\nsession: \"sid-ancient\"\n---\n"
	if err := os.WriteFile(filepath.Join(home, "history", "2020-01-01", "2020-01-01-ancient.md"), []byte(oldHist), 0o600); err != nil {
		t.Fatal(err)
	}
	ancientJSONL := filepath.Join(projDir, "sid-ancient.jsonl")
	if err := os.WriteFile(ancientJSONL, []byte(`{"type":"assistant","timestamp":"2020-01-01T10:00:00Z","message":{"id":"m0","model":"claude-opus-4-7","usage":{"input_tokens":500,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":100}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(ancientJSONL, staleTime, staleTime)

	// Stale shelved worker in registry.json (skipped by mtime < startOfDay - 1m)
	staleJSONL := filepath.Join(projDir, "sid-shelved.jsonl")
	if err := os.WriteFile(staleJSONL, []byte(`{"type":"assistant","timestamp":"`+staleTime.Format(time.RFC3339)+`","message":{"id":"m1","model":"claude-opus-4-7","usage":{"input_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":200}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(staleJSONL, staleTime, staleTime)

	// Active secretary session with usage today
	if err := os.WriteFile(filepath.Join(home, "secretary.session"), []byte("sid-sec-today\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	todayJSONL := filepath.Join(projDir, "sid-sec-today.jsonl")
	if err := os.WriteFile(todayJSONL, []byte(`{"type":"assistant","timestamp":"`+now.Format(time.RFC3339)+`","message":{"id":"m2","model":"claude-opus-4-7","usage":{"input_tokens":10000,"cache_creation_input_tokens":0,"cache_read_input_tokens":40000,"output_tokens":1000}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := registry.New(home)
	if err := reg.Update(func(d *registry.Registry) error {
		d.Workers["w-shelved"] = registry.Worker{
			"status":  "SHELVED",
			"agent":   "claude",
			"session": "sid-shelved",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("AGY_DATA_DIR", filepath.Join(root, "agy-empty"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex-empty"))

	ctrl := NewController(home)
	line1 := ctrl.SpendTodayLine(now)
	if !strings.Contains(line1, "今日花费") {
		t.Fatalf("expected non-empty SpendTodayLine, got %q", line1)
	}
	st1 := ctrl.UsageCollector().Stats()
	if st1.JSONLReads != 1 {
		t.Fatalf("expected exactly 1 JSONL read on first SpendTodayLine, got %+v", st1)
	}
	if st1.SkippedStale < 1 {
		t.Fatalf("expected stale shelved session to be skipped, got %+v", st1)
	}

	// Second and third calls on same Controller MUST hit Collector cache with zero extra reads.
	line2 := ctrl.SpendTodayLine(now.Add(60 * time.Second))
	line3 := ctrl.SpendTodayLine(now.Add(120 * time.Second))
	if line2 != line1 || line3 != line1 {
		t.Fatalf("expected identical spend line across cached calls: %q / %q / %q", line1, line2, line3)
	}
	st3 := ctrl.UsageCollector().Stats()
	if st3.JSONLReads != 1 {
		t.Fatalf("SpendTodayLine re-read unchanged JSONL across calls: before=%+v after=%+v", st1, st3)
	}
	if st3.CacheHits < 2 {
		t.Fatalf("expected >= 2 cache hits across 3 SpendTodayLine calls, got %+v", st3)
	}
}
