package uds

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
)

func setupReportTestHome(t *testing.T, cfgJSON string) string {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := registry.New(home).Update(func(r *registry.Registry) error {
		r.Workers["w-slim"] = registry.Worker{
			"status":  "PROGRESS",
			"agent":   "agy",
			"model":   "gemini-4-neon-high",
			"session": "conv-w-slim",
			"dir":     home,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestReportDigestShortPassthroughAndLongDoneStructuredCard(t *testing.T) {
	home := setupReportTestHome(t, `{"language":"zh","secretary_agent":"agy"}`)
	sockPath := filepath.Join(home, "daemon.sock")
	srv := NewServer(home, sockPath)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	client := NewClient(sockPath)

	// 1. Short DONE report -> passed through inline, NO *-report-*.md offload file.
	shortBody := "TYPE: DONE\nDID: 修好了小 bug\nRESULT: 单元测试全绿\nDECISIONS: 无\n"
	resShort, errCode, errMsg, code := srv.Service.ReportSubmit("w-slim", shortBody, "conv-w-slim")
	if errCode != "" || code != 0 {
		t.Fatalf("short ReportSubmit failed: code=%d errCode=%s msg=%s", code, errCode, errMsg)
	}
	if dp, _ := resShort["digest_path"].(string); dp != "" {
		t.Fatalf("short report should not be offloaded, got digest_path=%q", dp)
	}

	// Drain event from UMB before testing long report via live watch.subscribe.
	st, err := srv.Service.UMB()
	if err != nil {
		t.Fatal(err)
	}
	evs, _ := st.ListEvents("secretary", []string{"new"}, 0, 10)
	if len(evs) > 0 {
		ids := make([]int64, len(evs))
		for i, e := range evs {
			ids[i] = e.ID
		}
		_, _ = st.MarkDelivered(ids, "drain")
	}

	// 2. Long DONE report (> 14 lines & > 900 chars) delivered via curia watch (watch.subscribe).
	watchDone := make(chan string, 1)
	go func() {
		var got string
		_, _ = client.WatchSubscribe(map[string]any{
			"owner":       "secretary",
			"timeout_sec": 5,
			"once":        true,
			"conv_id":     "conv-sec-slim",
		}, nil, func(formatted string) error {
			got = formatted
			return nil
		})
		watchDone <- got
	}()
	deadline := time.Now().Add(time.Second)
	for !srv.hasWatcher("secretary") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	var resultLines []string
	resultLines = append(resultLines,
		"HEAD-1: 完成核心重构",
		"HEAD-2: 零 Python 静态门禁全绿",
		"HEAD-3: UDS 吞吐提升 35%",
	)
	for i := 1; i <= 16; i++ {
		resultLines = append(resultLines, "MID-DETAIL: "+strings.Repeat("中间冗余明细内容", 6))
	}
	resultLines = append(resultLines,
		"TAIL-1: 所有 42 项单测通过",
		"TAIL-2: PR 链接 https://github.com/curia-work/curia/pull/99",
	)
	longBody := "TYPE: DONE\n" +
		"DID: " + strings.Repeat("实现上下文瘦身方案A", 20) + "\n" +
		"RESULT:\n" + strings.Join(resultLines, "\n") + "\n" +
		"DECISIONS:\n选了原子落盘而非截断丢弃，因为零信息丢失\n"

	resLong, errCode, errMsg, code := srv.Service.ReportSubmit("w-slim", longBody, "conv-w-slim")
	if errCode != "" || code != 0 {
		t.Fatalf("long ReportSubmit failed: code=%d errCode=%s msg=%s", code, errCode, errMsg)
	}
	digestPath, _ := resLong["digest_path"].(string)
	if digestPath == "" || !filepath.IsAbs(digestPath) {
		t.Fatalf("expected absolute digest_path, got %q", digestPath)
	}
	// Verify 100% raw original content on disk.
	savedRaw, err := os.ReadFile(digestPath)
	if err != nil {
		t.Fatalf("read offloaded report %s: %v", digestPath, err)
	}
	if strings.TrimSpace(string(savedRaw)) != strings.TrimSpace(longBody) {
		t.Fatalf("offloaded file content mismatch!\ngot len=%d want len=%d", len(savedRaw), len(longBody))
	}

	var delivered string
	select {
	case delivered = <-watchDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("watch.subscribe timed out waiting for slimmed DONE report")
	}

	// Verify structured card fields in curia watch output.
	for _, mustContain := range []string{
		"TYPE: DONE",
		"DID: ",
		"HEAD-1: 完成核心重构",
		"HEAD-3: UDS 吞吐提升 35%",
		"TAIL-1: 所有 42 项单测通过",
		"TAIL-2: PR 链接 https://github.com/curia-work/curia/pull/99",
		"DECISIONS: 选了原子落盘而非截断丢弃，因为零信息丢失",
		"完整原文: " + digestPath,
	} {
		if !strings.Contains(delivered, mustContain) {
			t.Fatalf("delivered watch card missing %q:\n%s", mustContain, delivered)
		}
	}
	if strings.Contains(delivered, "MID-DETAIL:") {
		t.Fatalf("delivered watch card should have omitted middle RESULT lines:\n%s", delivered)
	}
}

func TestReportDigestNeedDecisionPreservesFullAskOptions(t *testing.T) {
	home := setupReportTestHome(t, `{"language":"zh","secretary_agent":"agy"}`)
	svc := NewService(home)
	defer svc.Close()
	svc.HasActiveWatcher = func(string) bool { return true }

	askBlock := "请选择默认落盘目录策略：\n" +
		"A: 放 $CURIA_HOME/reports/（推荐）—— 与既有报告统一，零新目录，cleanup 方便\n" +
		"B: 放 $CURIA_HOME/work/slim/ —— 独立子目录，隔离度更高，但需新增巡检项\n" +
		"C: 放 /tmp/curia-slim/ —— 重启自动清空，但跨重启丢溯源\n"

	var longResult []string
	for i := 1; i <= 20; i++ {
		longResult = append(longResult, "背景排查第 "+strings.Repeat("x", 40))
	}
	body := "TYPE: NEED_DECISION\n" +
		"DID: 完成方案 A 调研，需确认落盘目录\n" +
		"RESULT:\n" + strings.Join(longResult, "\n") + "\n" +
		"ASK: " + askBlock

	res, errCode, errMsg, code := svc.ReportSubmit("w-slim", body, "conv-w-slim")
	if errCode != "" || code != 0 {
		t.Fatalf("ReportSubmit failed: %d %s %s", code, errCode, errMsg)
	}
	dp, _ := res["digest_path"].(string)
	if dp == "" {
		t.Fatalf("expected long NEED_DECISION report to be offloaded")
	}

	st, err := svc.UMB()
	if err != nil {
		t.Fatal(err)
	}
	evs, err := st.ListEvents("secretary", []string{"new"}, 0, 10)
	if err != nil || len(evs) != 1 {
		t.Fatalf("expected 1 UMB event, got len=%d err=%v", len(evs), err)
	}
	card := evs[0].Text
	// Every option in ASK MUST survive completely untruncated!
	for _, opt := range []string{
		"请选择默认落盘目录策略：",
		"A: 放 $CURIA_HOME/reports/（推荐）—— 与既有报告统一，零新目录，cleanup 方便",
		"B: 放 $CURIA_HOME/work/slim/ —— 独立子目录，隔离度更高，但需新增巡检项",
		"C: 放 /tmp/curia-slim/ —— 重启自动清空，但跨重启丢溯源",
		"完整原文: " + dp,
	} {
		if !strings.Contains(card, opt) {
			t.Fatalf("NEED_DECISION card truncated or dropped ASK option %q:\n%s", opt, card)
		}
	}
}

func TestReportDigestThresholdOverridesAndCompactStatus(t *testing.T) {
	// Config override: raise thresholds to 5000 chars / 100 lines -> 16-line report stays inline.
	home := setupReportTestHome(t, `{"language":"en","secretary_agent":"agy","report_slim_max_chars":5000,"report_slim_max_lines":100}`)
	svc := NewService(home)
	defer svc.Close()
	svc.HasActiveWatcher = func(string) bool { return true }

	body16 := "TYPE: BLOCKED\nDID: hit rate limit\nISSUE:\n" + strings.Repeat("line\n", 15)
	res, errCode, _, code := svc.ReportSubmit("w-slim", body16, "conv-w-slim")
	if errCode != "" || code != 0 {
		t.Fatalf("ReportSubmit failed: %d %s", code, errCode)
	}
	if dp, _ := res["digest_path"].(string); dp != "" {
		t.Fatalf("expected config override to keep 16-line report inline, got digest_path=%q", dp)
	}

	// Env override beats config: set max lines to 5 -> triggers offload & English Full report pointer.
	t.Setenv("CURIA_REPORT_SLIM_MAX_LINES", "5")
	res2, errCode, _, code := svc.ReportSubmit("w-slim", body16, "conv-w-slim")
	if errCode != "" || code != 0 {
		t.Fatalf("ReportSubmit with env override failed: %d %s", code, errCode)
	}
	if dp, _ := res2["digest_path"].(string); dp == "" {
		t.Fatalf("expected env override CURIA_REPORT_SLIM_MAX_LINES=5 to trigger offload")
	}

	// Compact status hides placeholder "-" columns and trims trailing spaces.
	stRes, errMsg, stCode := svc.Status(StatusQueryOptions{ActiveOnly: true, Compact: true})
	if errMsg != "" || stCode != 0 {
		t.Fatalf("Status compact failed: %d %s", stCode, errMsg)
	}
	out := stRes["stdout"].(string)
	if strings.Contains(out, "$ today") || strings.Contains(out, "tokens") {
		t.Fatalf("compact status should omit placeholder tokens/$ today columns:\n%s", out)
	}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.HasSuffix(line, " ") {
			t.Fatalf("status line has trailing whitespace: %q", line)
		}
	}
}

func TestParseReportAnchoringAndNoTypeOverwrite(t *testing.T) {
	body := strings.Join([]string{
		"TYPE: NEED_DECISION",
		"DID: 排查上下文瘦身配置与代码片段",
		"RESULT:",
		"配置样例：",
		`  type: "slim"`,
		"  result: ok",
		"```yaml",
		"type: foo",
		"result: bar",
		"```",
		"引用日志里也有一行列首大写 TYPE：",
		"TYPE: PROGRESS",
		"其余上下文行仍属于 RESULT。",
		"ASK: 请选择方案：",
		"A: 严格列首大写锚定（推荐）",
		"B: 兼容旧格式",
	}, "\n")

	parsed := ParseReport(body)
	if got := ReportType(parsed); got != "NEED_DECISION" {
		t.Fatalf("ReportType = %q, want NEED_DECISION (parsed[TYPE]=%q)", got, parsed["TYPE"])
	}
	if parsed["TYPE"] != "NEED_DECISION" {
		t.Fatalf("parsed[TYPE] = %q, want NEED_DECISION", parsed["TYPE"])
	}
	for _, mustInResult := range []string{
		`  type: "slim"`,
		"  result: ok",
		"type: foo",
		"TYPE: PROGRESS",
		"其余上下文行仍属于 RESULT。",
	} {
		if !strings.Contains(parsed["RESULT"], mustInResult) {
			t.Fatalf("parsed[RESULT] missing %q:\n%s", mustInResult, parsed["RESULT"])
		}
	}
	for _, mustInAsk := range []string{
		"请选择方案：",
		"A: 严格列首大写锚定（推荐）",
		"B: 兼容旧格式",
	} {
		if !strings.Contains(parsed["ASK"], mustInAsk) {
			t.Fatalf("parsed[ASK] missing %q:\n%s", mustInAsk, parsed["ASK"])
		}
	}

	// End-to-end through ReportSubmit + reportDigest: TYPE stays NEED_DECISION and ASK survives intact.
	home := setupReportTestHome(t, `{"language":"zh","secretary_agent":"agy"}`)
	svc := NewService(home)
	defer svc.Close()
	svc.HasActiveWatcher = func(string) bool { return true }

	longBody := body + "\n" + strings.Repeat("补充选项说明行。\n", 15)
	res, errCode, errMsg, code := svc.ReportSubmit("w-slim", longBody, "conv-w-slim")
	if errCode != "" || code != 0 {
		t.Fatalf("ReportSubmit failed: code=%d errCode=%s msg=%s", code, errCode, errMsg)
	}
	if gotType, _ := res["type"].(string); gotType != "NEED_DECISION" {
		t.Fatalf("ReportSubmit type = %q, want NEED_DECISION", gotType)
	}
	st, err := svc.UMB()
	if err != nil {
		t.Fatal(err)
	}
	evs, err := st.ListEvents("secretary", []string{"new"}, 0, 10)
	if err != nil || len(evs) != 1 {
		t.Fatalf("expected 1 UMB event, got len=%d err=%v", len(evs), err)
	}
	if !strings.Contains(evs[0].Text, "TYPE: NEED_DECISION") ||
		!strings.Contains(evs[0].Text, "A: 严格列首大写锚定（推荐）") ||
		!strings.Contains(evs[0].Text, "B: 兼容旧格式") {
		t.Fatalf("delivered NEED_DECISION event lost TYPE or ASK:\n%s", evs[0].Text)
	}
}

func TestReportDigestPermissionsAndFixedTimestampCollisionFree(t *testing.T) {
	home := setupReportTestHome(t, `{"language":"zh","secretary_agent":"agy","report_slim_max_lines":4}`)
	svc := NewService(home)
	defer svc.Close()
	svc.HasActiveWatcher = func(string) bool { return true }

	// 123456789 ns -> real 6-digit microseconds must be 123456 (NOT 456789 from UnixNano()%1e6).
	fixedNow := time.Date(2026, 12, 29, 17, 30, 0, 123456789, time.UTC)
	svc.Now = func() time.Time { return fixedNow }

	body1 := "TYPE: DONE\nDID: first report\nRESULT:\n" + strings.Repeat("first-payload-line\n", 8)
	body2 := "TYPE: DONE\nDID: second report\nRESULT:\n" + strings.Repeat("second-payload-line\n", 8)

	res1, errCode, errMsg, code := svc.ReportSubmit("w-slim", body1, "conv-w-slim")
	if errCode != "" || code != 0 {
		t.Fatalf("first ReportSubmit failed: %d %s %s", code, errCode, errMsg)
	}
	res2, errCode, errMsg, code := svc.ReportSubmit("w-slim", body2, "conv-w-slim")
	if errCode != "" || code != 0 {
		t.Fatalf("second ReportSubmit failed: %d %s %s", code, errCode, errMsg)
	}

	dp1, _ := res1["digest_path"].(string)
	dp2, _ := res2["digest_path"].(string)
	if dp1 == "" || dp2 == "" {
		t.Fatalf("expected both reports to offload, got dp1=%q dp2=%q", dp1, dp2)
	}
	if dp1 == dp2 {
		t.Fatalf("fixed-timestamp offloads collided on same path: %q", dp1)
	}

	nameRe := regexp.MustCompile(`^w-slim-report-20261229-173000-123456-[0-9a-f]{8}\.md$`)
	for _, dp := range []string{dp1, dp2} {
		if !nameRe.MatchString(filepath.Base(dp)) {
			t.Fatalf("unexpected offload filename %q (want %s)", filepath.Base(dp), nameRe.String())
		}
	}

	raw1, err := os.ReadFile(dp1)
	if err != nil || strings.TrimSpace(string(raw1)) != strings.TrimSpace(body1) {
		t.Fatalf("first offloaded report overwritten or corrupted: err=%v got=%q", err, string(raw1))
	}
	raw2, err := os.ReadFile(dp2)
	if err != nil || strings.TrimSpace(string(raw2)) != strings.TrimSpace(body2) {
		t.Fatalf("second offloaded report corrupted: err=%v got=%q", err, string(raw2))
	}

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Join(home, "reports"))
		if err != nil {
			t.Fatalf("stat reports dir: %v", err)
		}
		if dirPerm := dirInfo.Mode().Perm(); dirPerm != 0o700 || dirPerm&0o077 != 0 {
			t.Fatalf("reports dir perm = %04o, want 0700 (no group/other bits)", dirPerm)
		}
		for _, p := range []string{dp1, dp2, filepath.Join(home, "reports", "w-slim.log")} {
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 || perm&0o077 != 0 {
				t.Fatalf("file %s perm = %04o, want 0600 (no group/other bits)", p, perm)
			}
		}
	}
}
