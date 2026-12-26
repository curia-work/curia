package history

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/curia-work/curia/internal/config"
)

func makeTestLine(date, project, worker, status, summary string, tags []string, rel string) string {
	tp := make([]string, len(tags))
	for i, t := range tags {
		tp[i] = "#" + t
	}
	return fmt.Sprintf("- %s · %s · %s · %s · %s · %s → %s", date, project, worker, status, summary, strings.Join(tp, " "), rel)
}

func writeConfigJSON(t *testing.T, home string, cfg map[string]any) {
	t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func countBulletLines(text string) []string {
	var out []string
	for _, l := range splitLines(text) {
		if strings.HasPrefix(l, "- ") {
			out = append(out, l)
		}
	}
	return out
}

func TestIndexAddShardsDeduplicatesAndTruncatesSummary(t *testing.T) {
	home := t.TempDir()
	writeConfigJSON(t, home, map[string]any{"language": "zh"})
	s := NewStore(home, nil)

	longSummary := "第一行说明\n第二行详情 " + strings.Repeat("长摘要内容", 30)
	rel := "2026-12/2026-12-10-alpha.md"
	if err := s.IndexAdd(rel, fmt.Sprintf("- 2026-12-10 · cmux · alpha · DONE · %s · #feat #cli", longSummary), nil); err != nil {
		t.Fatal(err)
	}

	shard := filepath.Join(home, "history", "2026-12", "INDEX.md")
	top := filepath.Join(home, "history", "INDEX.md")
	shardBytes, err := os.ReadFile(shard)
	if err != nil {
		t.Fatalf("monthly shard missing: %v", err)
	}
	topBytes, err := os.ReadFile(top)
	if err != nil {
		t.Fatalf("top index missing: %v", err)
	}

	shardItems := countBulletLines(string(shardBytes))
	if len(shardItems) != 1 {
		t.Fatalf("expected 1 shard item, got %d", len(shardItems))
	}
	parsed := ParseLine(shardItems[0])
	if parsed == nil {
		t.Fatalf("ParseLine returned nil for %q", shardItems[0])
	}
	if strings.Contains(parsed.Summary, "\n") {
		t.Fatalf("summary contains newline: %q", parsed.Summary)
	}
	if utf8.RuneCountInString(parsed.Summary) > 80 {
		t.Fatalf("summary exceeds 80 runes: %d (%q)", utf8.RuneCountInString(parsed.Summary), parsed.Summary)
	}
	if !strings.HasSuffix(parsed.Summary, "…") {
		t.Fatalf("expected truncated summary ending with …, got %q", parsed.Summary)
	}
	if strings.Join(parsed.Tags, ",") != "feat,cli" || parsed.Rel != rel {
		t.Fatalf("unexpected parsed fields: %+v", parsed)
	}

	// Updating same rel replaces in-place without duplicates and preserves middle dot inside summary.
	if err := s.IndexAdd(rel, "- 2026-12-11 · cmux · alpha · DONE · 更新后的「含 · 分隔符」摘要 · ", nil); err != nil {
		t.Fatal(err)
	}
	shardBytes, _ = os.ReadFile(shard)
	shardItems = countBulletLines(string(shardBytes))
	if len(shardItems) != 1 {
		t.Fatalf("expected 1 deduplicated shard item, got %d", len(shardItems))
	}
	parsed2 := ParseLine(shardItems[0])
	if parsed2 == nil || parsed2.Date != "2026-12-11" || parsed2.Summary != "更新后的「含 · 分隔符」摘要" || len(parsed2.Tags) != 0 {
		t.Fatalf("unexpected updated entry: %+v", parsed2)
	}

	topBytes, _ = os.ReadFile(top)
	topText := string(topBytes)
	if !strings.Contains(topText, "* 2026-12 (1 条) → 2026-12/INDEX.md") {
		t.Fatalf("top index missing monthly directory bullet:\n%s", topText)
	}
	topItems := countBulletLines(topText)
	if len(topItems) != 1 || !strings.Contains(topItems[0], "更新后的「含 · 分隔符」摘要") {
		t.Fatalf("unexpected top items: %v", topItems)
	}
}

func TestHotWindowCapsAt50SkipsDelegatedAndKeepsChronologicalOrder(t *testing.T) {
	home := t.TempDir()
	writeConfigJSON(t, home, map[string]any{"language": "zh"})
	s := NewStore(home, nil)

	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= 70; i++ {
		d := base.AddDate(0, 0, i)
		dateS := d.Format("2006-01-02")
		month := dateS[:7]
		rel := fmt.Sprintf("%s/%s-w%02d.md", month, dateS, i)
		tags := "#feat"
		if i%7 == 0 {
			tags = "#delegated #cursor"
		}
		if err := s.IndexAdd(rel, fmt.Sprintf("- %s · proj · w%02d · DONE · task number %02d · %s", dateS, i, i, tags), nil); err != nil {
			t.Fatal(err)
		}
	}

	topBytes, err := os.ReadFile(filepath.Join(home, "history", "INDEX.md"))
	if err != nil {
		t.Fatal(err)
	}
	topItems := countBulletLines(string(topBytes))
	if len(topItems) != 50 {
		t.Fatalf("expected 50 hot window items, got %d", len(topItems))
	}
	prevDate := ""
	for _, l := range topItems {
		if strings.Contains(l, "#delegated") {
			t.Fatalf("hot window must exclude #delegated: %s", l)
		}
		p := ParseLine(l)
		if p == nil || p.Date < prevDate {
			t.Fatalf("hot window not chronological: prev=%s cur=%+v", prevDate, p)
		}
		prevDate = p.Date
	}
	if !strings.Contains(topItems[len(topItems)-1], "· w69 ·") {
		t.Fatalf("expected w69 as newest main task, got %s", topItems[len(topItems)-1])
	}

	w70Month := base.AddDate(0, 0, 70).Format("2006-01")
	w70Shard, _ := os.ReadFile(filepath.Join(home, "history", w70Month, "INDEX.md"))
	if !strings.Contains(string(w70Shard), "· w70 ·") {
		t.Fatalf("w70 must still exist in monthly shard %s", w70Month)
	}

	// Re-archiving old worker puts it at bottom of hot window without duplicating in oct shard.
	if err := s.IndexAdd("2026-10/2026-10-02-w01.md", "- 2026-12-20 · proj · w01 · DONE · re-archived · #feat", nil); err != nil {
		t.Fatal(err)
	}
	topAfter, _ := os.ReadFile(filepath.Join(home, "history", "INDEX.md"))
	topItemsAfter := countBulletLines(string(topAfter))
	if len(topItemsAfter) != 50 || !strings.Contains(topItemsAfter[len(topItemsAfter)-1], "· w01 ·") {
		t.Fatalf("expected w01 at end of hot window, got len=%d last=%q", len(topItemsAfter), topItemsAfter[len(topItemsAfter)-1])
	}
	octShard, _ := os.ReadFile(filepath.Join(home, "history", "2026-10", "INDEX.md"))
	countW01 := 0
	for _, l := range splitLines(string(octShard)) {
		if strings.Contains(l, "2026-10/2026-10-02-w01.md") {
			countW01++
		}
	}
	if countW01 != 1 {
		t.Fatalf("expected exactly 1 w01 line in 2026-10 shard, got %d", countW01)
	}
}

func TestIndexAddAutoMigratesLegacyTopIndexWithoutLoss(t *testing.T) {
	home := t.TempDir()
	writeConfigJSON(t, home, map[string]any{"language": "zh"})
	hist := filepath.Join(home, "history")
	if err := os.MkdirAll(hist, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := strings.Join([]string{
		"# curia 历史索引",
		"",
		makeTestLine("2026-10-20", "proj", "old1", "DONE", "legacy one", []string{"fix"}, "2026-10/2026-10-20-old1.md"),
		makeTestLine("2026-11-05", "proj", "old2", "DONE", "为 boss：delegated legacy", []string{"delegated"}, "2026-11/2026-11-05-old2.md"),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(hist, "INDEX.md"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	s := NewStore(home, nil)
	if err := s.IndexAdd("2026-12/2026-12-16-new1.md", "- 2026-12-16 · proj · new1 · DONE · brand new · #feat", nil); err != nil {
		t.Fatal(err)
	}

	backups, _ := filepath.Glob(filepath.Join(home, "backups", "history-INDEX-*.md"))
	if len(backups) != 1 {
		t.Fatalf("expected 1 backup, got %v", backups)
	}
	bData, _ := os.ReadFile(backups[0])
	if !strings.Contains(string(bData), "old1") {
		t.Fatalf("backup missing legacy content")
	}

	for _, pair := range [][2]string{
		{"2026-10", "old1"},
		{"2026-11", "old2"},
		{"2026-12", "new1"},
	} {
		shData, err := os.ReadFile(filepath.Join(hist, pair[0], "INDEX.md"))
		if err != nil || !strings.Contains(string(shData), pair[1]) {
			t.Fatalf("shard %s missing %s (err=%v)", pair[0], pair[1], err)
		}
	}

	topData, _ := os.ReadFile(filepath.Join(hist, "INDEX.md"))
	topItems := countBulletLines(string(topData))
	if len(topItems) != 2 || !strings.Contains(topItems[0], "old1") || !strings.Contains(topItems[1], "new1") {
		t.Fatalf("unexpected top items after migration: %v", topItems)
	}
}

func TestReindexLosslessRecoversOrphansAndIsIdempotent(t *testing.T) {
	home := t.TempDir()
	writeConfigJSON(t, home, map[string]any{"language": "zh"})
	hist := filepath.Join(home, "history")
	for _, m := range []string{"2026-10", "2026-11", "2026-12"} {
		if err := os.MkdirAll(filepath.Join(hist, m), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	longLegacySum := "历史超长摘要保留关键信息 " + strings.Repeat("很长的细节词", 25) + " TAIL_TOKEN_XYZ"
	legacyEntries := []string{
		makeTestLine("2026-10-20", "cmux", "oct1", "DONE", longLegacySum, []string{"audit"}, "2026-10/2026-10-20-oct1.md"),
		makeTestLine("2026-11-02", "cmux", "oct2", "DONE", "re-archived in Nov", []string{"fix"}, "2026-10/2026-10-29-oct2.md"),
		makeTestLine("2026-11-15", "atlas", "novdel", "DONE", "为 boss：delegated work", []string{"delegated"}, "2026-11/2026-11-15-novdel.md"),
	}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= 55; i++ {
		d := base.AddDate(0, 0, i).Format("2006-01-02")
		m := d[:7]
		legacyEntries = append(legacyEntries, makeTestLine(d, "atlas", fmt.Sprintf("job%02d", i), "DONE",
			fmt.Sprintf("detail %02d ", i)+strings.Repeat("x", 100), []string{"feat"}, fmt.Sprintf("%s/%s-job%02d.md", m, d, i)))
	}
	if err := os.WriteFile(filepath.Join(hist, "INDEX.md"), []byte("# curia 历史索引\n\n"+strings.Join(legacyEntries, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Unindexed frontmatter archive file + hand-written non-frontmatter note.
	orphanContent := "---\ndate: \"2026-10-25\"\nproject: \"/tmp/demo\"\nworker: \"orphan\"\nstatus: \"DONE\"\ntags: [\"recover\"]\n---\n\n## 任务\nfind bug\n\n## 结果\nRecovered summary from archive body.\n"
	if err := os.WriteFile(filepath.Join(hist, "2026-10", "2026-10-25-orphan.md"), []byte(orphanContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hist, "2026-10", "2026-10-22-handnote.md"), []byte("# Just a manual note without frontmatter\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := NewStore(home, nil)
	res1, err := s.Reindex(true)
	if err != nil {
		t.Fatal(err)
	}
	if res1.Total != len(legacyEntries)+1 || res1.Recovered != 1 || res1.HotCount != 50 {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	if res1.Backup == nil || *res1.Backup == "" {
		t.Fatalf("expected backup path")
	}
	if _, err := os.Stat(*res1.Backup); err != nil {
		t.Fatalf("backup file missing: %v", err)
	}
	if res1.TopBytesAfter >= res1.TopBytesBefore {
		t.Fatalf("expected top bytes to shrink: before=%d after=%d", res1.TopBytesBefore, res1.TopBytesAfter)
	}

	octBytes, _ := os.ReadFile(filepath.Join(hist, "2026-10", "INDEX.md"))
	octText := string(octBytes)
	if !strings.Contains(octText, "TAIL_TOKEN_XYZ") ||
		!strings.Contains(octText, "2026-10/2026-10-29-oct2.md") ||
		!strings.Contains(octText, "Recovered summary from archive body.") ||
		strings.Contains(octText, "2026-10-22-handnote.md") {
		t.Fatalf("unexpected 2026-10 shard content:\n%s", octText)
	}

	topText1Bytes, _ := os.ReadFile(filepath.Join(hist, "INDEX.md"))
	topItems := countBulletLines(string(topText1Bytes))
	if len(topItems) != 50 {
		t.Fatalf("expected 50 top items, got %d", len(topItems))
	}
	for _, l := range topItems {
		if strings.Contains(l, "#delegated") {
			t.Fatalf("hot window contains delegated: %s", l)
		}
		if p := ParseLine(l); p == nil || utf8.RuneCountInString(p.Summary) > 80 {
			t.Fatalf("hot window summary >80 runes: %+v", p)
		}
	}

	// Second reindex is strictly idempotent.
	res2, err := s.Reindex(true)
	if err != nil {
		t.Fatal(err)
	}
	if res2.ChangedFiles != 0 || res2.Backup != nil || res2.Recovered != 0 || res2.Total != res1.Total {
		t.Fatalf("second reindex not idempotent: %+v", res2)
	}
}

func TestSearchFiltersOrderingLineCapAndLegacyFallback(t *testing.T) {
	home := t.TempDir()
	writeConfigJSON(t, home, map[string]any{"language": "zh"})
	hist := filepath.Join(home, "history")
	if err := os.MkdirAll(hist, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := strings.Join([]string{
		"# curia 历史索引",
		"",
		makeTestLine("2026-10-20", "alert-atlas", "badpod-a", "DONE",
			"BadPod migration P99 analysis "+strings.Repeat("extra ", 30), []string{"badpod", "p99"},
			"2026-10/2026-10-20-badpod-a.md"),
		makeTestLine("2026-11-05", "alert-atlas", "rv100", "DONE",
			"Review BadPod MR !100", []string{"badpod", "review"},
			"2026-11/2026-11-05-rv100.md"),
		makeTestLine("2026-11-06", "cmux", "del1", "DONE",
			"为 boss：delegated BadPod check", []string{"badpod", "delegated"},
			"2026-11/2026-11-06-del1.md"),
		makeTestLine("2026-12-15", "cmux", "hist-w", "DONE",
			"Slim history index and search CLI", []string{"curia", "history"},
			"2026-12/2026-12-15-hist-w.md"),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(hist, "INDEX.md"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	s := NewStore(home, nil)
	entries, err := s.LoadEntries("")
	if err != nil {
		t.Fatal(err)
	}
	matched := s.FilterEntries(entries, FilterOptions{Query: []string{"badpod"}})
	if len(matched) != 3 {
		t.Fatalf("expected 3 legacy matches, got %d", len(matched))
	}
	relRe := regexp.MustCompile(` → \d{4}-\d{2}/[^ ]+\.md$`)
	for _, e := range matched {
		line := FormatSearchLine(e, SearchLineMax)
		if utf8.RuneCountInString(line) > SearchLineMax {
			t.Fatalf("line exceeds %d runes (%d): %s", SearchLineMax, utf8.RuneCountInString(line), line)
		}
		if !relRe.MatchString(line) {
			t.Fatalf("line lost rel suffix: %s", line)
		}
	}

	// Reindex and verify filters.
	if _, err := s.Reindex(false); err != nil {
		t.Fatal(err)
	}
	entries, err = s.LoadEntries("")
	if err != nil {
		t.Fatal(err)
	}

	m1 := s.FilterEntries(entries, FilterOptions{Query: []string{"BADPOD", "p99"}})
	if len(m1) != 1 || m1[0].Worker != "badpod-a" {
		t.Fatalf("multi-keyword AND failed: %+v", m1)
	}
	m2 := s.FilterEntries(entries, FilterOptions{Query: []string{"badpod"}, NoDelegated: true, NoReview: true})
	if len(m2) != 1 || m2[0].Worker != "badpod-a" {
		t.Fatalf("no-delegated/no-review failed: %+v", m2)
	}
	mTag := s.FilterEntries(entries, FilterOptions{Tags: []string{"#badpod,#review"}})
	if len(mTag) != 1 || mTag[0].Worker != "rv100" {
		t.Fatalf("comma tag filter failed: %+v", mTag)
	}
	mRange := s.FilterEntries(entries, FilterOptions{Since: "2026-11-01", Until: "2026-11-30"})
	if len(mRange) != 2 {
		t.Fatalf("date range filter failed: %+v", mRange)
	}

	// Invalid --month values rejected.
	for _, bad := range []string{"2026-13", "2026-00", "2026-1", "not-a-month"} {
		if _, err := s.LoadEntries(bad); err == nil {
			t.Fatalf("expected error for invalid month %q", bad)
		}
	}
}

func TestConfigOverridesAndEnglishOutputs(t *testing.T) {
	home := t.TempDir()
	writeConfigJSON(t, home, map[string]any{
		"language":             "en",
		"history_index_recent": 3,
		"history_summary_max":  20,
	})
	s := NewStore(home, config.Load(home))
	for i := 1; i <= 5; i++ {
		d := fmt.Sprintf("2026-12-%02d", i)
		if err := s.IndexAdd(fmt.Sprintf("2026-12/%s-e%d.md", d, i),
			fmt.Sprintf("- %s · proj · e%d · DONE · very long english summary number %d · #feat", d, i, i), nil); err != nil {
			t.Fatal(err)
		}
	}
	topBytes, _ := os.ReadFile(filepath.Join(home, "history", "INDEX.md"))
	topText := string(topBytes)
	topItems := countBulletLines(topText)
	if len(topItems) != 3 || !strings.Contains(topItems[2], "· e5 ·") {
		t.Fatalf("expected 3 recent items ending with e5, got %v", topItems)
	}
	for _, l := range topItems {
		p := ParseLine(l)
		if p == nil || utf8.RuneCountInString(p.Summary) > 20 {
			t.Fatalf("expected summary <=20 runes, got %+v", p)
		}
	}
	for _, r := range topText {
		if r >= 0x4e00 && r <= 0x9fff {
			t.Fatalf("unexpected CJK rune %q in English top index:\n%s", r, topText)
		}
	}
}

func TestConcurrentIndexAddAndReindexLoseZeroEntries(t *testing.T) {
	home := t.TempDir()
	writeConfigJSON(t, home, map[string]any{"language": "zh"})

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for idx := 0; idx < 6; idx++ {
		idx := idx
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := NewStore(home, nil)
			for j := 0; j < 5; j++ {
				w := fmt.Sprintf("p%d-j%d", idx, j)
				rel := fmt.Sprintf("2026-12/2026-12-16-%s.md", w)
				if err := s.IndexAdd(rel, fmt.Sprintf("- 2026-12-16 · proj · %s · DONE · concurrent %s · #conc", w, w), nil); err != nil {
					errs <- err
					return
				}
			}
			if idx%2 == 0 {
				if _, err := s.Reindex(false); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	shardBytes, err := os.ReadFile(filepath.Join(home, "history", "2026-12", "INDEX.md"))
	if err != nil {
		t.Fatal(err)
	}
	shardItems := countBulletLines(string(shardBytes))
	if len(shardItems) != 30 {
		t.Fatalf("expected 30 entries after concurrent adds/reindex, got %d", len(shardItems))
	}
}

func TestLegacyShardedHeadingMentionAndSkippedLinesRegressions(t *testing.T) {
	// P1-2: Summary mentioning "## 月度索引" or standalone heading with zero shards on disk.
	home := t.TempDir()
	writeConfigJSON(t, home, map[string]any{"language": "zh"})
	hist := filepath.Join(home, "history")
	if err := os.MkdirAll(hist, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := strings.Join([]string{
		"# curia 历史索引",
		"",
		"## 月度索引",
		"- malformed line without arrow or separators",
		makeTestLine("2026-10-20", "cmux", "mention1", "DONE",
			"设计文档提到 ## 月度索引 和 ## Monthly indexes 标题", []string{"plan"},
			"2026-10/2026-10-20-mention1.md"),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(hist, "INDEX.md"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	s := NewStore(home, nil)
	var errBuf bytes.Buffer
	if err := s.IndexAdd("2026-12/2026-12-16-fresh.md", "- 2026-12-16 · cmux · fresh · DONE · new entry · #feat", &errBuf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errBuf.String(), "跳过 1 条非标准行") {
		t.Fatalf("expected skipped line notice on stderr, got %q", errBuf.String())
	}
	octData, err := os.ReadFile(filepath.Join(hist, "2026-10", "INDEX.md"))
	if err != nil || !strings.Contains(string(octData), "mention1") {
		t.Fatalf("legacy entry lost during migration: err=%v data=%s", err, string(octData))
	}
	backups, _ := filepath.Glob(filepath.Join(home, "backups", "history-INDEX-*.md"))
	if len(backups) != 1 {
		t.Fatalf("expected 1 backup, got %v", backups)
	}

	// P2-1: Malformed line injected into monthly shard is skipped and reported by Reindex.
	shardPath := filepath.Join(hist, "2026-12", "INDEX.md")
	b, _ := os.ReadFile(shardPath)
	if err := os.WriteFile(shardPath, append(b, []byte("- broken shard line\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := s.Reindex(false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 1 {
		t.Fatalf("expected Skipped=1, got %+v", res)
	}
	res2, err := s.Reindex(false)
	if err != nil || res2.Skipped != 0 {
		t.Fatalf("expected Skipped=0 on second reindex, got %+v err=%v", res2, err)
	}
}
