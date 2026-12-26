package insights

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

const sampleQueueMD = `# 决策队列

## 待问

- #41 [worker-x] 下一步是否拆模块？（中）

## 已处理

- #39 [as-mem] 2026-12-20 用户答：按推荐做
- #38 [lodge-ui] 2026-12-20 用户答：全部同意，直接上
- #37 [kfd-ops] 2026-12-19 用户答：ok
- #36 [xixitv-hls] 2026-12-18 用户答：选方案 A
- #35@2026-12-15 [tether] 用户答：不要用轮询，改成 WebSocket 推送
- #34 [as-core] 2026-12-14 用户答：你定，照办
`

const sampleLessonsMD = `# 秘书的教训

- 2026-12-21 · spawn · 开并行 worker 没开独立 worktree · 「并行改同一个 repo 必须开独立 worktree」
- 2026-12-20 · spawn · 派单任务书太长 · 「不要估工时，直接给路径和范围」
- 2026-12-19 · push · 回复中发了一个句号占位 · 「禁止孤立标点占位」
- 2026-12-18 · route · 把简单自检汇报给了用户 · 「自检无异常不要打扰我」

## 已处理

- 2026-12-15 · spawn · 没传 --dir 就 spawn · 「开 worker 必须显式指定项目目录」（已进规则）
- 2026-12-14 · status · 汇报太啰嗦 · 「结论先行，几行内给关键数字和 PR 链接」
`

type histFixture struct {
	month         string
	filename      string
	date          string
	archived      string
	project       string
	worker        string
	task          string
	status        string
	tags          []string
	mode          string
	delegatedBy   string
	userDecisions string
	processTurns  int
}

func writeHistoryFixture(t *testing.T, stateDir string, f histFixture) string {
	t.Helper()
	if f.status == "" {
		f.status = "DONE"
	}
	if f.userDecisions == "" {
		f.userDecisions = "无"
	}
	if f.processTurns == 0 {
		f.processTurns = 3
	}
	dir := filepath.Join(stateDir, "history", f.month)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tagsBytes, _ := json.Marshal(f.tags)
	if f.tags == nil {
		tagsBytes = []byte("[]")
	}
	fm := []string{
		"---",
		fmt.Sprintf(`date: %q`, f.date),
		fmt.Sprintf(`archived: %q`, f.archived),
		fmt.Sprintf(`project: %q`, f.project),
		fmt.Sprintf(`worker: %q`, f.worker),
		fmt.Sprintf(`status: %q`, f.status),
		fmt.Sprintf(`tags: %s`, string(tagsBytes)),
	}
	if f.mode != "" {
		fm = append(fm, fmt.Sprintf(`mode: %q`, f.mode))
	}
	if f.delegatedBy != "" {
		fm = append(fm, fmt.Sprintf(`delegated_by: %q`, f.delegatedBy))
	}
	fm = append(fm, "---")

	var trace []string
	for i := 0; i < f.processTurns; i++ {
		dirStr := "secretary→worker"
		if i%2 == 0 {
			dirStr = "worker→secretary"
		}
		trace = append(trace, fmt.Sprintf("=== %s %s", f.archived, dirStr))
		trace = append(trace, fmt.Sprintf("TYPE: PROGRESS turn %d", i+1))
	}
	content := strings.Join(fm, "\n") +
		fmt.Sprintf("\n\n## 任务\n%s\n\n## 用户决策\n%s\n\n## 结果\nCompleted %s\n\n## 过程\n```\n%s\n```\n",
			f.task, f.userDecisions, f.worker, strings.Join(trace, "\n"))
	p := filepath.Join(dir, f.filename)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertAlmostEqual(t *testing.T, got, want, tol float64, label string) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s: got %v, want %v (tol=%v)", label, got, want, tol)
	}
}

func TestEmptyStateDirDegradesGracefullyWithoutZeroDivision(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	a := NewAnalyzer(stateDir)

	res, err := a.Analyze(true)
	if err != nil {
		t.Fatal(err)
	}

	// Exact top-level JSON schema keys matching GET /api/insights
	rawBytes, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(rawBytes, &m); err != nil {
		t.Fatal(err)
	}
	wantKeys := map[string]bool{
		"generated_at":                 true,
		"profile":                      true,
		"activity":                     true,
		"recommendations":              true,
		"communication_guide_markdown": true,
		"report_path":                  true,
	}
	if len(m) != len(wantKeys) {
		t.Fatalf("unexpected top-level keys: %+v", m)
	}
	for k := range wantKeys {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing key %q in result", k)
		}
	}

	if res.Profile.AvgPromptChars != 0.0 || res.Profile.BrevityLevel != "no_data" ||
		len(res.Profile.CodeSwitchingTerms) != 0 || len(res.Profile.AntiPatterns) != 0 ||
		res.Profile.AutoDecideRate != 0.0 || res.Profile.RecommendAdoptRate != 0.0 ||
		len(res.Profile.TopCorrectionCategories) != 0 {
		t.Fatalf("unexpected empty profile: %+v", res.Profile)
	}
	if res.Activity.TotalTasks != 0 || res.Activity.AutonomousRatio != 0.0 ||
		res.Activity.DiscussRatio != 0.0 || res.Activity.AttentionLeverage != 0.0 ||
		len(res.Activity.TopProjects) != 0 || len(res.Activity.PeakHours) != 0 {
		t.Fatalf("unexpected empty activity: %+v", res.Activity)
	}
	if len(res.Recommendations) == 0 || !strings.Contains(res.CommunicationGuideMarkdown, "User Communication Guide") {
		t.Fatalf("missing fallback recommendations or guide")
	}

	profInfo, err := os.Stat(a.ProfilePath())
	if err != nil {
		t.Fatalf("profile file missing: %v", err)
	}
	if profInfo.Mode().Perm() != 0o600 {
		t.Fatalf("profile mode = %o, want 0600", profInfo.Mode().Perm())
	}
	parentInfo, _ := os.Stat(filepath.Dir(a.ProfilePath()))
	if parentInfo.Mode().Perm() != 0o700 {
		t.Fatalf("profile parent mode = %o, want 0700", parentInfo.Mode().Perm())
	}
	repInfo, err := os.Stat(res.ReportPath)
	if err != nil || repInfo.Mode().Perm() != 0o600 {
		t.Fatalf("report stat failed or wrong mode: err=%v info=%v", err, repInfo)
	}

	cached := a.LoadCachedProfile()
	if !reflect.DeepEqual(cached, res) {
		t.Fatalf("LoadCachedProfile mismatch:\ngot:  %+v\nwant: %+v", cached, res)
	}
}

func TestPersistFalseDoesNotWriteFiles(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	a := NewAnalyzer(stateDir)
	res, err := a.Analyze(false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Activity.TotalTasks != 0 {
		t.Fatalf("expected 0 tasks")
	}
	if _, err := os.Stat(a.ProfilePath()); !os.IsNotExist(err) {
		t.Fatalf("profile file should not exist")
	}
	if _, err := os.Stat(a.ReportPath()); !os.IsNotExist(err) {
		t.Fatalf("report file should not exist")
	}
	if a.LoadCachedProfile() != nil {
		t.Fatalf("expected nil cached profile")
	}
}

func TestFullRealisticStateAnalysisAndGeminiProtection(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	geminiPath := filepath.Join(stateDir, "GEMINI.md")
	if err := os.WriteFile(geminiPath, []byte("NEVER_READ_GEMINI_SENTINEL"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "queue.md"), []byte(sampleQueueMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "lessons.md"), []byte(sampleLessonsMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "history", "2026-12"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "history", "2026-12", "INDEX.md"), []byte("# 2026-12\n- line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	writeHistoryFixture(t, stateDir, histFixture{
		month: "2026-12", filename: "2026-12-18-lodge1.md",
		date: "2026-12-18", archived: "2026-12-18T14:15:00+08:00",
		project: "/workspace/AgentLodge", worker: "lodge-api",
		task: "给 AgentLodge 加一个 worker PR 状态检查 API，顺便跑完单测",
		tags: []string{"feat"}, processTurns: 6,
	})
	writeHistoryFixture(t, stateDir, histFixture{
		month: "2026-12", filename: "2026-12-19-lodge2.md",
		date: "2026-12-19", archived: "2026-12-19T14:40:00+08:00",
		project: "/workspace/AgentLodge", worker: "lodge-ui",
		task: "修一下 tmux sidebar 渲染闪烁并提 PR",
		tags: []string{"fix"}, processTurns: 5,
	})
	writeHistoryFixture(t, stateDir, histFixture{
		month: "2026-12", filename: "2026-12-20-lodge3.md",
		date: "2026-12-20", archived: "2026-12-20T21:10:00+08:00",
		project: "/workspace/AgentLodge", worker: "lodge-db",
		task: "优化 worker 队列索引性能并补 benchmark",
		tags: []string{"perf"}, processTurns: 5,
	})
	writeHistoryFixture(t, stateDir, histFixture{
		month: "2026-12", filename: "2026-12-20-cs1.md",
		date: "2026-12-20", archived: "2026-12-20T21:45:00+08:00",
		project: "/workspace/claudesec-wt-mem-insights", worker: "as-mem",
		task: "在 worktree 里重构 memory 索引和 BM25 检索，推 PR 到 main",
		tags: []string{"feat"}, processTurns: 6,
	})
	writeHistoryFixture(t, stateDir, histFixture{
		month: "2026-12", filename: "2026-12-21-cs2.md",
		date: "2026-12-21", archived: "2026-12-21T17:20:00+08:00",
		project: "/workspace/claudesec", worker: "as-sub",
		task: "delegated worker check should not skew user prompt avg length " + strings.Repeat("x", 300),
		tags: []string{"delegated"}, delegatedBy: "as-mem", processTurns: 4,
	})
	writeHistoryFixture(t, stateDir, histFixture{
		month: "2026-12", filename: "2026-12-21-kfd1.md",
		date: "2026-12-21", archived: "2026-12-21T17:50:00+08:00",
		project: "/workspace/kfd", worker: "kfd-arch",
		task: "讨论一下 kfd 的 daemon 架构怎么拆分最合适",
		tags: []string{"discuss"}, mode: "discuss",
		userDecisions: "- 2026-12-21 用户决策：先拆核心模块",
		processTurns:  4,
	})

	a := NewAnalyzer(stateDir)
	res, err := a.Analyze(true)
	if err != nil {
		t.Fatal(err)
	}
	prof := res.Profile
	act := res.Activity

	if prof.AvgPromptChars <= 15.0 || prof.AvgPromptChars >= 85.0 {
		t.Fatalf("unexpected avg_prompt_chars=%v", prof.AvgPromptChars)
	}
	if prof.BrevityLevel != "concise_imperative" {
		t.Fatalf("brevity=%q, want concise_imperative", prof.BrevityLevel)
	}
	termsLow := map[string]bool{}
	for _, term := range prof.CodeSwitchingTerms {
		termsLow[strings.ToLower(term)] = true
	}
	for _, want := range []string{"worker", "pr", "worktree"} {
		if !termsLow[want] {
			t.Fatalf("missing code_switching_term %q in %v", want, prof.CodeSwitchingTerms)
		}
	}
	if termsLow["never_read_gemini_sentinel"] {
		t.Fatalf("GEMINI.md sentinel leaked into terms")
	}

	assertAlmostEqual(t, prof.RecommendAdoptRate, 0.83, 0.01, "recommend_adopt_rate")
	if prof.AutoDecideRate <= 0.65 {
		t.Fatalf("expected auto_decide_rate > 0.65, got %v", prof.AutoDecideRate)
	}
	if len(prof.TopCorrectionCategories) == 0 || prof.TopCorrectionCategories[0] != (CategoryCount{Category: "spawn", Count: 3}) {
		t.Fatalf("unexpected top_correction_categories: %+v", prof.TopCorrectionCategories)
	}
	joinedAnti := strings.Join(prof.AntiPatterns, "\n")
	if !strings.Contains(joinedAnti, "不要估工时") || !strings.Contains(joinedAnti, "禁止孤立标点占位") {
		t.Fatalf("missing expected anti-patterns: %v", prof.AntiPatterns)
	}

	if act.TotalTasks != 6 {
		t.Fatalf("total_tasks=%d, want 6", act.TotalTasks)
	}
	assertAlmostEqual(t, act.AutonomousRatio, 0.83, 0.01, "autonomous_ratio")
	assertAlmostEqual(t, act.DiscussRatio, 0.17, 0.01, "discuss_ratio")
	if act.AttentionLeverage <= 1.5 {
		t.Fatalf("expected attention_leverage > 1.5, got %v", act.AttentionLeverage)
	}

	wantProjects := []ProjectCount{
		{Project: "AgentLodge", Count: 3},
		{Project: "claudesec", Count: 2},
		{Project: "kfd", Count: 1},
	}
	if !reflect.DeepEqual(act.TopProjects, wantProjects) {
		t.Fatalf("top_projects = %+v, want %+v", act.TopProjects, wantProjects)
	}
	wantHours := []HourCount{
		{Hour: 14, Count: 2},
		{Hour: 17, Count: 2},
		{Hour: 21, Count: 2},
	}
	if !reflect.DeepEqual(act.PeakHours, wantHours) {
		t.Fatalf("peak_hours = %+v, want %+v", act.PeakHours, wantHours)
	}

	reportBytes, err := os.ReadFile(res.ReportPath)
	if err != nil {
		t.Fatal(err)
	}
	reportText := string(reportBytes)
	for _, must := range []string{"# User Communication & Attention Insights", "14:00 (2)", "AgentLodge", "spawn"} {
		if !strings.Contains(reportText, must) {
			t.Fatalf("report missing %q:\n%s", must, reportText)
		}
	}
	gBytes, _ := os.ReadFile(geminiPath)
	if string(gBytes) != "NEVER_READ_GEMINI_SENTINEL" {
		t.Fatalf("GEMINI.md modified")
	}
}

func TestAttentionLeverageHigherForAutonomousThanDiscuss(t *testing.T) {
	base := t.TempDir()
	autoDir := filepath.Join(base, "auto_state")
	discDir := filepath.Join(base, "disc_state")

	for i := 0; i < 4; i++ {
		writeHistoryFixture(t, autoDir, histFixture{
			month: "2026-12", filename: fmt.Sprintf("2026-12-20-a%d.md", i),
			date: "2026-12-20", archived: fmt.Sprintf("2026-12-20T1%d:00:00+08:00", i),
			project: "/repo/AgentLodge", worker: fmt.Sprintf("auto-%d", i),
			task: "自主跑完构建和测试", processTurns: 6,
		})
		writeHistoryFixture(t, discDir, histFixture{
			month: "2026-12", filename: fmt.Sprintf("2026-12-20-d%d.md", i),
			date: "2026-12-20", archived: fmt.Sprintf("2026-12-20T1%d:00:00+08:00", i),
			project: "/repo/AgentLodge", worker: fmt.Sprintf("disc-%d", i),
			task: "讨论设计方案", mode: "discuss", tags: []string{"discuss"},
			userDecisions: "- 2026-12-20 用户决策：确认方案", processTurns: 2,
		})
	}

	autoRes, err := NewAnalyzer(autoDir).Analyze(false)
	if err != nil {
		t.Fatal(err)
	}
	discRes, err := NewAnalyzer(discDir).Analyze(false)
	if err != nil {
		t.Fatal(err)
	}
	if autoRes.Activity.AttentionLeverage <= discRes.Activity.AttentionLeverage {
		t.Fatalf("expected auto leverage (%v) > discuss leverage (%v)",
			autoRes.Activity.AttentionLeverage, discRes.Activity.AttentionLeverage)
	}
}

func TestQueueOnlyAndMalformedFilesDoNotCrash(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(filepath.Join(stateDir, "history", "2026-12"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "queue.md"), []byte(sampleQueueMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "history", "2026-12", "2026-12-01-note.md"), []byte("just random text without frontmatter or headings\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := NewAnalyzer(stateDir).Analyze(false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Activity.TotalTasks != 0 {
		t.Fatalf("expected 0 tasks, got %d", res.Activity.TotalTasks)
	}
	assertAlmostEqual(t, res.Profile.RecommendAdoptRate, 0.83, 0.01, "recommend_adopt_rate")
	if res.Profile.AutoDecideRate <= 0.0 {
		t.Fatalf("expected auto_decide_rate > 0, got %v", res.Profile.AutoDecideRate)
	}
}

func TestEnglishStateMultimonthPeakHoursAndMemoryEnrichment(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "queue.md"), []byte(
		"# Decision queue\n\n## Done\n\n"+
			"- #1 [w1] 2026-11-10 User answered: yes, proceed with option A\n"+
			"- #2 [w2] 2026-12-02 User answered: no, cancel the migration\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "lessons.md"), []byte(
		"# Lessons\n\n"+
			"- 2026-11-15 · push · noisy ping · \"Never send status pings with no delta\"\n\n"+
			"## Done\n\n"+
			"- 2026-11-10 · route · wrong worker · \"Do not route infra tasks to frontend\"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	memDir := filepath.Join(stateDir, "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(memDir, "GEMINI.md"), []byte("MEM_GEMINI_SENTINEL"), 0o644)
	_ = os.WriteFile(filepath.Join(memDir, "pref_direct.md"), []byte(
		"---\nname: pref_direct\ndescription: Prefer concise bullet points with file paths\ntype: preference\n---\nBody\n",
	), 0o644)
	_ = os.WriteFile(filepath.Join(memDir, "fb_no_sleep.md"), []byte(
		"---\nname: fb_no_sleep\ndescription: Avoid shell sleep loops for reminders\ntype: feedback\n---\nBody\n",
	), 0o644)

	schedule := [][3]string{
		{"2026-11", "2026-11-01-a.md", "2026-11-01T09:10:00Z"},
		{"2026-11", "2026-11-02-b.md", "2026-11-02T09:40:00Z"},
		{"2026-11", "2026-11-03-c.md", "2026-11-03T14:05:00Z"},
		{"2026-12", "2026-12-01-d.md", "2026-12-01T14:25:00Z"},
		{"2026-12", "2026-12-02-e.md", "2026-12-02T18:00:00Z"},
		{"2026-12", "2026-12-03-f.md", "2026-12-03T18:30:00Z"},
		{"2026-12", "2026-12-04-g.md", "2026-12-04T22:15:00Z"},
		{"2026-12", "2026-12-05-h.md", "2026-12-05T22:45:00Z"},
		{"2026-12", "2026-12-06-i.md", "2026-12-06T03:00:00Z"},
	}
	for _, s := range schedule {
		dir := filepath.Join(stateDir, "history", s[0])
		_ = os.MkdirAll(dir, 0o755)
		content := fmt.Sprintf("---\ndate: %q\narchived: %q\nproject: \"/repos/tether\"\nworker: \"w-%c\"\nstatus: \"DONE\"\ntags: [\"ops\"]\n---\n\n## Task\nCheck tether tunnel health and update PR\n\n## User decisions\nnone\n\n## Process\n```\n=== %s worker→secretary\nTYPE: DONE\n```\n",
			s[2][:10], s[2], s[1][11], s[2])
		_ = os.WriteFile(filepath.Join(dir, s[1]), []byte(content), 0o644)
	}

	res, err := NewAnalyzer(stateDir).Analyze(false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Activity.TotalTasks != 9 {
		t.Fatalf("total_tasks=%d, want 9", res.Activity.TotalTasks)
	}
	wantHours := []HourCount{
		{Hour: 9, Count: 2},
		{Hour: 14, Count: 2},
		{Hour: 18, Count: 2},
		{Hour: 22, Count: 2},
	}
	if !reflect.DeepEqual(res.Activity.PeakHours, wantHours) {
		t.Fatalf("peak_hours = %+v, want %+v", res.Activity.PeakHours, wantHours)
	}
	assertAlmostEqual(t, res.Profile.RecommendAdoptRate, 0.5, 0.01, "recommend_adopt_rate")
	joinedAnti := strings.Join(res.Profile.AntiPatterns, "\n")
	if !strings.Contains(joinedAnti, "Never send status pings with no delta") || !strings.Contains(joinedAnti, "Avoid shell sleep loops for reminders") {
		t.Fatalf("missing expected anti-patterns: %v", res.Profile.AntiPatterns)
	}
	joinedPrefs := strings.Join(res.Profile.PreferredStyle, "\n")
	if !strings.Contains(joinedPrefs, "Prefer concise bullet points with file paths") {
		t.Fatalf("missing expected preferred style: %v", res.Profile.PreferredStyle)
	}
}

func TestPeakHoursUnevenCountsAndSymlinkProtection(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(outside, "2026-11"), 0o755); err != nil {
		t.Fatal(err)
	}

	extMem := filepath.Join(outside, "secret_mem.txt")
	_ = os.WriteFile(extMem, []byte("---\nname: leak\ndescription: Never leak OUTSIDE_MEM_SECRET\ntype: feedback\n---\nBody\n"), 0o644)
	extHist := filepath.Join(outside, "secret_hist.md")
	_ = os.WriteFile(extHist, []byte("---\ndate: \"2026-12-20\"\narchived: \"2026-12-20T04:00:00Z\"\nproject: \"/outside/secret_proj\"\nworker: \"leak-w\"\nstatus: \"DONE\"\n---\n\n## Task\nOUTSIDE_HIST_SECRET\n"), 0o644)
	_ = os.WriteFile(filepath.Join(outside, "2026-11", "2026-11-10-leak.md"), []byte("---\ndate: \"2026-11-10\"\narchived: \"2026-11-10T05:00:00Z\"\nproject: \"/outside/month_proj\"\nworker: \"leak-m\"\nstatus: \"DONE\"\n---\n\n## Task\nOUTSIDE_MONTH_SECRET\n"), 0o644)
	extQueue := filepath.Join(outside, "secret_queue.md")
	_ = os.WriteFile(extQueue, []byte("# Queue\n\n## Done\n\n- #1 [leak] 2026-12-20 User answered: ok OUTSIDE_QUEUE_SECRET\n"), 0o644)
	extLessons := filepath.Join(outside, "secret_lessons.md")
	_ = os.WriteFile(extLessons, []byte("# Lessons\n\n- 2026-12-20 · leakcat · bad · \"Never expose OUTSIDE_LESSONS_SECRET\"\n"), 0o644)

	_ = os.WriteFile(filepath.Join(stateDir, "GEMINI.md"), []byte("---\nname: gemini\ndescription: Never leak GEMINI_INSIGHTS_SECRET\ntype: feedback\n---\nBody\n"), 0o644)

	memDir := filepath.Join(stateDir, "memory")
	_ = os.MkdirAll(memDir, 0o755)
	_ = os.Symlink(extMem, filepath.Join(memDir, "leak_ext.md"))
	_ = os.Symlink(filepath.Join("..", "GEMINI.md"), filepath.Join(memDir, "leak_gemini.md"))

	histDir := filepath.Join(stateDir, "history")
	_ = os.MkdirAll(filepath.Join(histDir, "2026-12"), 0o755)
	_ = os.Symlink(extHist, filepath.Join(histDir, "2026-12", "2026-12-20-leak.md"))
	_ = os.Symlink(filepath.Join(outside, "2026-11"), filepath.Join(histDir, "2026-11"))
	_ = os.Symlink(extQueue, filepath.Join(stateDir, "queue.md"))
	_ = os.Symlink(extLessons, filepath.Join(stateDir, "lessons.md"))

	timestamps := []string{
		"2026-12-18T14:05:00Z",
		"2026-12-19T14:15:00Z",
		"2026-12-20T14:45:00Z",
		"2026-12-18T09:10:00Z",
		"2026-12-19T09:30:00Z",
		"2026-12-20T21:00:00Z",
	}
	for idx, ts := range timestamps {
		writeHistoryFixture(t, stateDir, histFixture{
			month: "2026-12", filename: fmt.Sprintf("2026-12-20-legit-%d.md", idx),
			date: "2026-12-20", archived: ts,
			project: "/repo/curia", worker: fmt.Sprintf("w-%d", idx),
			task: "修复单测并推送 PR",
		})
	}

	res, err := NewAnalyzer(stateDir).Analyze(true)
	if err != nil {
		t.Fatal(err)
	}
	serializedBytes, _ := json.Marshal(res)
	serialized := string(serializedBytes)
	reportBytes, _ := os.ReadFile(res.ReportPath)
	reportText := string(reportBytes)

	for _, sentinel := range []string{
		"OUTSIDE_MEM_SECRET",
		"OUTSIDE_HIST_SECRET",
		"OUTSIDE_MONTH_SECRET",
		"OUTSIDE_QUEUE_SECRET",
		"OUTSIDE_LESSONS_SECRET",
		"GEMINI_INSIGHTS_SECRET",
		"leakcat",
		"secret_proj",
		"month_proj",
	} {
		if strings.Contains(serialized, sentinel) || strings.Contains(reportText, sentinel) {
			t.Fatalf("symlink/GEMINI secret %q leaked!", sentinel)
		}
	}

	if res.Activity.TotalTasks != 6 {
		t.Fatalf("total_tasks=%d, want 6", res.Activity.TotalTasks)
	}
	wantHours := []HourCount{
		{Hour: 9, Count: 2},
		{Hour: 14, Count: 3},
		{Hour: 21, Count: 1},
	}
	if !reflect.DeepEqual(res.Activity.PeakHours, wantHours) {
		t.Fatalf("peak_hours = %+v, want %+v", res.Activity.PeakHours, wantHours)
	}
	if !strings.Contains(reportText, "14:00 (3)") {
		t.Fatalf("report missing 14:00 (3):\n%s", reportText)
	}
}

func TestSafeReadRejectsFIFOAndSymlinkTraversalWithoutBlocking(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(stateDir, "history", "2026-12"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. FIFOs (named pipes with no writer) must never block safeReadTextAndMtime or Analyze().
	fifoPaths := []string{
		filepath.Join(stateDir, "queue.md"),
		filepath.Join(stateDir, "lessons.md"),
		filepath.Join(stateDir, "history", "2026-12", "2026-12-20-fifo.md"),
		filepath.Join(stateDir, "memory", "fifo_fb.md"),
	}
	for _, fp := range fifoPaths {
		if err := syscall.Mkfifo(fp, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", fp, err)
		}
	}

	done := make(chan error, 1)
	go func() {
		for _, fp := range fifoPaths {
			if _, _, ok := safeReadTextAndMtime(fp, stateDir); ok {
				done <- fmt.Errorf("safeReadTextAndMtime unexpectedly accepted FIFO %s", fp)
				return
			}
		}
		_, err := NewAnalyzer(stateDir).Analyze(false)
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Analyze with FIFOs returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Analyze / safeReadTextAndMtime blocked on FIFO!")
	}

	// 2. Intermediate symlink directory traversal (both outside-root and intra-root) must be rejected.
	outsideSecret := filepath.Join(outside, "secret.md")
	if err := os.WriteFile(outsideSecret, []byte("OUTSIDE_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(stateDir, "link_outside")); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := safeReadTextAndMtime(filepath.Join(stateDir, "link_outside", "secret.md"), stateDir); ok {
		t.Fatal("safeReadTextAndMtime accepted file through outside symlink dir")
	}

	// Intra-root directory symlink must also be rejected.
	realSub := filepath.Join(stateDir, "real_sub")
	if err := os.MkdirAll(realSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realSub, "note.md"), []byte("INTRA"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSub, filepath.Join(stateDir, "link_intra")); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := safeReadTextAndMtime(filepath.Join(stateDir, "link_intra", "note.md"), stateDir); ok {
		t.Fatal("safeReadTextAndMtime accepted file through intra-root symlink dir")
	}

	// 3. Files exceeding maxSafeBytes (8 MiB) must be rejected by scanQueue / safeReadText.
	bigFile := filepath.Join(stateDir, "oversized.md")
	if err := os.WriteFile(bigFile, make([]byte, maxSafeBytes+16), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := safeReadText(bigFile, stateDir); ok {
		t.Fatal("safeReadText accepted file exceeding maxSafeBytes")
	}
}

func TestAtomicWritePrivateSecurityAndPermissions(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Normal atomic write creates 0700 parent dir and 0600 file with no stray tmp files.
	target := filepath.Join(stateDir, "profile", "communication_profile.json")
	if err := atomicWritePrivate(target, "{\"ok\":true}\n", stateDir); err != nil {
		t.Fatalf("atomicWritePrivate valid write failed: %v", err)
	}
	fi, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("file perm = %o, want 0600", fi.Mode().Perm())
	}
	pfi, err := os.Lstat(filepath.Dir(target))
	if err != nil {
		t.Fatal(err)
	}
	if pfi.Mode().Perm() != 0o700 {
		t.Fatalf("parent dir perm = %o, want 0700", pfi.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(target))
	if len(entries) != 1 || entries[0].Name() != "communication_profile.json" {
		t.Fatalf("unexpected files in profile dir: %+v", entries)
	}

	// 2. Refuse writing to a symlink target without modifying or chmod'ing its target.
	outsideVictim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(outsideVictim, []byte("UNTOUCHED"), 0o644); err != nil {
		t.Fatal(err)
	}
	symTarget := filepath.Join(stateDir, "profile", "sym.json")
	if err := os.Symlink(outsideVictim, symTarget); err != nil {
		t.Fatal(err)
	}
	if err := atomicWritePrivate(symTarget, "OVERWRITTEN", stateDir); err == nil {
		t.Fatal("expected atomicWritePrivate to reject symlink target")
	}
	vBytes, _ := os.ReadFile(outsideVictim)
	vInfo, _ := os.Lstat(outsideVictim)
	if string(vBytes) != "UNTOUCHED" || vInfo.Mode().Perm() != 0o644 {
		t.Fatalf("symlink target was modified: content=%q mode=%o", string(vBytes), vInfo.Mode().Perm())
	}

	// 3. Refuse traversing a symlinked intermediate directory.
	if err := os.Symlink(outside, filepath.Join(stateDir, "reports")); err != nil {
		t.Fatal(err)
	}
	if err := atomicWritePrivate(filepath.Join(stateDir, "reports", "out.md"), "BAD", stateDir); err == nil {
		t.Fatal("expected atomicWritePrivate to reject symlinked parent directory")
	}
	if _, err := os.Stat(filepath.Join(outside, "out.md")); !os.IsNotExist(err) {
		t.Fatal("atomicWritePrivate wrote through symlinked parent directory!")
	}

	// 4. Refuse writing outside baseDir, into symlinked baseDir, or to GEMINI.md.
	if err := atomicWritePrivate(filepath.Join(outside, "escape.json"), "BAD", stateDir); err == nil {
		t.Fatal("expected atomicWritePrivate to reject path outside baseDir")
	}
	symBase := filepath.Join(base, "sym_state")
	if err := os.Symlink(stateDir, symBase); err != nil {
		t.Fatal(err)
	}
	if err := atomicWritePrivate(filepath.Join(symBase, "profile", "x.json"), "BAD", symBase); err == nil {
		t.Fatal("expected atomicWritePrivate to reject symlinked baseDir")
	}
	if err := atomicWritePrivate(filepath.Join(stateDir, "GEMINI.md"), "BAD", stateDir); err == nil {
		t.Fatal("expected atomicWritePrivate to reject GEMINI.md")
	}
}
