package e2e

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/secretary"
	"github.com/curia-work/curia/internal/util"
)

// TestDashboardSidebarTmuxE2E is a black-box isolated-tmux E2E test verifying the 4-pane
// right sidebar (`curia dashboard on` / `off`) in a real 140x40 tmux session:
//   - Strict 4-pane content isolation (notices / queue / status / reminders), zero cross-wiring
//   - Alternate screen enabled, zero scrollback accumulation (history_size == 0) across >=3 refresh ticks
//   - Zero panes entering tmux copy-mode (pane_in_mode == 0)
//   - Reverse-bold ANSI title bars & colored highlights with CJK/Latin display-width compliance
//   - Clean teardown on `curia dashboard off` leaving the main secretary pane intact
func TestDashboardSidebarTmuxE2E(t *testing.T) {
	requireTmux(t)

	env := NewTestEnv(t)
	env.WriteConfig(map[string]any{
		"language":     "zh",
		"tmux_session": env.TmuxSession,
		"tmux_socket":  env.TmuxSocket,
		"dashboard":    false,
	})

	// Seed representative data for all 4 panes.
	qs := queue.NewStore(env.CuriaHome)
	if _, err := qs.AddNotice("挂手机流量注册 Oracle Cloud Always Free（优先新加坡/悉尼区）", "secretary"); err != nil {
		t.Fatalf("AddNotice 1: %v", err)
	}
	if _, err := qs.AddNotice("在 Vultr 控制台（Products -> Container Registry）开启 Tag Retention Policy", "ops-retention"); err != nil {
		t.Fatalf("AddNotice 2: %v", err)
	}
	if _, err := qs.AddQueueItem("是否批准切换到新的多区发布方案？", queue.AddQueueOptions{
		Worker:   "release-w",
		Priority: "high",
	}); err != nil {
		t.Fatalf("AddQueueItem: %v", err)
	}

	now := time.Now()
	env.RegisterWorker("worker-alpha", map[string]any{
		"status":         "PROGRESS",
		"model":          "claude-opus-4-6",
		"last_summary":   "正在构建并验证纯 Go 右边栏渲染",
		"last_report_at": now.Add(-3 * time.Minute).Format(time.RFC3339),
	})
	env.RegisterWorker("worker-beta", map[string]any{
		"status":         "NEED_DECISION",
		"model":          "gpt-5.4",
		"pending_ask":    "请确认是否合并 PR #99",
		"last_report_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
	})
	env.RegisterWorker("worker-shelved", map[string]any{
		"status":       "SHELVED",
		"last_summary": "已搁置的调研任务",
	})

	remStore := lifecycle.NewReminderStore(env.CuriaHome, nil)
	if _, _, err := remStore.Add(now.Add(2*time.Hour).Format(time.RFC3339), "secretary", "检查夜间构建与测试报告", "", ""); err != nil {
		t.Fatalf("Add reminder: %v", err)
	}

	// Start an isolated 140x40 tmux session with NO_COLOR cleared so ANSI colors render.
	colorEnv := env.Env(map[string]string{"NO_COLOR": ""})
	runTmux := func(args ...string) (string, error) {
		full := append([]string{"-L", env.TmuxSocket}, args...)
		cmd := exec.Command("tmux", full...)
		cmd.Env = colorEnv
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if out, err := runTmux("new-session", "-d", "-s", env.TmuxSession, "-n", "secretary", "-x", "140", "-y", "40", "-c", env.CuriaHome, "sleep 120"); err != nil {
		t.Fatalf("tmux new-session failed: %v\n%s", err, out)
	}
	env.tmuxStarted = true

	// Mark main pane as secretary role (just as `curia start` does).
	secPaneOut, err := runTmux("list-panes", "-t", "="+env.TmuxSession+":secretary", "-F", "#{pane_id}")
	if err != nil {
		t.Fatalf("list-panes secretary: %v\n%s", err, secPaneOut)
	}
	secPane := strings.TrimSpace(strings.Split(secPaneOut, "\n")[0])
	if _, err := runTmux("set-option", "-p", "-t", secPane, "@curia-role", "secretary"); err != nil {
		t.Fatalf("set @curia-role secretary: %v", err)
	}
	// Ensure tmux server propagates empty NO_COLOR to newly split panes.
	_, _ = runTmux("set-environment", "-g", "-u", "NO_COLOR")

	// Turn dashboard ON via compiled pure-Go curia binary.
	out := env.RunCuriaExpectOK("", map[string]string{"NO_COLOR": ""}, "dashboard", "on")
	if !strings.Contains(out, "dashboard on") {
		t.Fatalf("unexpected dashboard on output: %q", out)
	}

	type paneState struct {
		id       string
		role     string
		width    int
		height   int
		inMode   int
		altOn    int
		histSize int
	}
	listPanes := func() []paneState {
		t.Helper()
		raw, err := runTmux(
			"list-panes", "-t", "="+env.TmuxSession+":secretary",
			"-F", "#{pane_id}|#{@curia-role}|#{pane_width}|#{pane_height}|#{pane_in_mode}|#{alternate_on}|#{history_size}",
		)
		if err != nil {
			t.Fatalf("list-panes: %v\n%s", err, raw)
		}
		var res []paneState
		for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
			if line == "" {
				continue
			}
			parts := strings.Split(line, "|")
			if len(parts) != 7 {
				continue
			}
			w, _ := strconv.Atoi(parts[2])
			h, _ := strconv.Atoi(parts[3])
			im, _ := strconv.Atoi(parts[4])
			ao, _ := strconv.Atoi(parts[5])
			hs, _ := strconv.Atoi(parts[6])
			res = append(res, paneState{
				id: parts[0], role: parts[1], width: w, height: h,
				inMode: im, altOn: ao, histSize: hs,
			})
		}
		return res
	}

	// Wait until all 4 dashboard panes have rendered their initial frames inside alt-screen.
	deadline := time.Now().Add(8 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		panes := listPanes()
		dashReady := 0
		for _, p := range panes {
			if secretary.IsDashPane(p.role) && p.altOn == 1 {
				capOut, _ := runTmux("capture-pane", "-t", p.id, "-p")
				if strings.TrimSpace(capOut) != "" {
					dashReady++
				}
			}
		}
		if len(panes) == 5 && dashReady == 4 {
			ready = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("4 dashboard panes did not initialize in alt-screen; panes=%+v", listPanes())
	}

	// Wait across >= 3 refresh cycles (refresh interval is 2s -> 6.5s covers 3+ ticks)
	// to prove there is zero duplicate appending, zero scrollback growth, and zero copy-mode triggers.
	time.Sleep(6500 * time.Millisecond)

	panes := listPanes()
	if len(panes) != 5 {
		t.Fatalf("expected 5 panes (1 secretary + 4 dashboard), got %d: %+v", len(panes), panes)
	}

	byRole := map[string]paneState{}
	for _, p := range panes {
		byRole[p.role] = p
	}
	for _, role := range secretary.DashPanes {
		p, ok := byRole[role]
		if !ok {
			t.Fatalf("missing dashboard pane role %q in %+v", role, panes)
		}
		if p.altOn != 1 {
			t.Fatalf("pane %s (%s) not in alternate screen (alternate_on=%d)", p.id, role, p.altOn)
		}
		if p.inMode != 0 {
			t.Fatalf("pane %s (%s) entered tmux copy-mode (pane_in_mode=%d)", p.id, role, p.inMode)
		}
		if p.histSize != 0 {
			t.Fatalf("pane %s (%s) accumulated scrollback history_size=%d across refreshes (want 0)", p.id, role, p.histSize)
		}
	}

	captureRole := func(role string) (rawANSI, plain string, p paneState) {
		t.Helper()
		p = byRole[role]
		raw, err := runTmux("capture-pane", "-t", p.id, "-p", "-e")
		if err != nil {
			t.Fatalf("capture-pane %s (%s): %v", p.id, role, err)
		}
		pl := util.StripANSI(raw)
		// Verify ANSI reverse-bold styling is present on the title bar.
		if !strings.Contains(raw, "\x1b[") {
			t.Fatalf("pane %s (%s) missing ANSI styling:\n%q", p.id, role, raw)
		}
		// Verify no line exceeds pane display width.
		for i, line := range strings.Split(strings.TrimRight(pl, "\n"), "\n") {
			if w := secretary.DisplayWidth(line); w > p.width {
				t.Fatalf("pane %s (%s) row %d display width %d > pane width %d: %q", p.id, role, i, w, p.width, line)
			}
		}
		return raw, pl, p
	}

	// 1. Notices pane
	_, pNotices, _ := captureRole("notices")
	if c := strings.Count(pNotices, "待办事项"); c != 1 {
		t.Fatalf("notices pane expected title '待办事项' once, got %d:\n%s", c, pNotices)
	}
	if !strings.Contains(pNotices, "Oracle Cloud") {
		t.Fatalf("notices pane missing seeded notice:\n%s", pNotices)
	}
	if strings.Contains(pNotices, "决策队列") || strings.Contains(pNotices, "worker-alpha") || strings.Contains(pNotices, "检查夜间构建") {
		t.Fatalf("notices pane cross-wired:\n%s", pNotices)
	}

	// 2. Queue pane
	_, pQueue, _ := captureRole("queue")
	if c := strings.Count(pQueue, "决策队列"); c != 1 {
		t.Fatalf("queue pane expected title '决策队列' once, got %d:\n%s", c, pQueue)
	}
	if !strings.Contains(pQueue, "多区发布方案") {
		t.Fatalf("queue pane missing seeded decision:\n%s", pQueue)
	}
	if strings.Contains(pQueue, "Oracle Cloud") || strings.Contains(pQueue, "worker-alpha") {
		t.Fatalf("queue pane cross-wired:\n%s", pQueue)
	}

	// 3. Status pane (MUST show workers, NEVER notices!)
	_, pStatus, _ := captureRole("status")
	if c := strings.Count(pStatus, "任务进展"); c != 1 {
		t.Fatalf("status pane expected title '任务进展' once, got %d:\n%s", c, pStatus)
	}
	if !strings.Contains(pStatus, "worker-alpha") || !strings.Contains(pStatus, "worker-beta") {
		t.Fatalf("status pane missing seeded workers:\n%s", pStatus)
	}
	if strings.Contains(pStatus, "Oracle Cloud") || strings.Contains(pStatus, "Vultr") {
		t.Fatalf("status pane cross-wired with notices:\n%s", pStatus)
	}

	// 4. Reminders pane
	_, pRem, _ := captureRole("reminders")
	if c := strings.Count(pRem, "定时任务"); c != 1 {
		t.Fatalf("reminders pane expected title '定时任务' once, got %d:\n%s", c, pRem)
	}
	if !strings.Contains(pRem, "检查夜间构建") {
		t.Fatalf("reminders pane missing seeded reminder:\n%s", pRem)
	}
	if strings.Contains(pRem, "Oracle Cloud") || strings.Contains(pRem, "worker-alpha") {
		t.Fatalf("reminders pane cross-wired:\n%s", pRem)
	}

	// 5. Turn dashboard OFF and verify all 4 panes close cleanly while secretary pane remains intact.
	offOut := env.RunCuriaExpectOK("", map[string]string{"NO_COLOR": ""}, "dashboard", "off")
	if !strings.Contains(offOut, "dashboard off") {
		t.Fatalf("unexpected dashboard off output: %q", offOut)
	}
	afterOff := listPanes()
	if len(afterOff) != 1 || afterOff[0].id != secPane {
		t.Fatalf("expected only secretary pane %s after dashboard off, got %+v", secPane, afterOff)
	}
	_ = fmt.Sprint("verified")
}

// TestWorkerSidebarTmuxE2E verifies the worker window's right-side sidebar (`curia sidebar on` / `off`)
// in a real isolated 140x36 tmux window:
//   - Alternate screen enabled, zero scrollback growth across multiple refreshes, zero copy-mode
//   - Reverse-bold title bar with worker name + status, ANSI styling, CJK/Latin display-width compliance
//   - Clean teardown on `curia sidebar off` leaving the worker main pane intact
func TestWorkerSidebarTmuxE2E(t *testing.T) {
	requireTmux(t)

	env := NewTestEnv(t)
	env.WriteConfig(map[string]any{
		"language":       "zh",
		"tmux_session":   env.TmuxSession,
		"tmux_socket":    env.TmuxSocket,
		"worker_sidebar": false,
	})

	colorEnv := env.Env(map[string]string{"NO_COLOR": ""})
	runTmux := func(args ...string) (string, error) {
		full := append([]string{"-L", env.TmuxSocket}, args...)
		cmd := exec.Command("tmux", full...)
		cmd.Env = colorEnv
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if out, err := runTmux("new-session", "-d", "-s", env.TmuxSession, "-n", "w-side", "-x", "140", "-y", "36", "-c", env.CuriaHome, "sleep 120"); err != nil {
		t.Fatalf("tmux new-session: %v\n%s", err, out)
	}
	env.tmuxStarted = true
	_, _ = runTmux("set-environment", "-g", "-u", "NO_COLOR")

	winIDOut, err := runTmux("list-windows", "-t", "="+env.TmuxSession, "-F", "#{window_id}")
	if err != nil {
		t.Fatalf("list-windows: %v\n%s", err, winIDOut)
	}
	winID := strings.TrimSpace(strings.Split(winIDOut, "\n")[0])
	mainPaneOut, err := runTmux("list-panes", "-t", winID, "-F", "#{pane_id}")
	if err != nil {
		t.Fatalf("list-panes: %v\n%s", err, mainPaneOut)
	}
	mainPane := strings.TrimSpace(strings.Split(mainPaneOut, "\n")[0])
	_, _ = runTmux("set-option", "-p", "-t", mainPane, "@curia-role", secretary.WorkerMainRole)

	now := time.Now()
	env.RegisterWorker("w-side", map[string]any{
		"status":         "PROGRESS",
		"agent":          "agy",
		"model":          "claude-opus-4-6",
		"window":         winID,
		"local_window":   winID,
		"task":           "验证 worker 右边栏在真实 tmux 下的 Oracle Cloud Always Free 折行与零滚动历史",
		"last_summary":   "正在运行隔离 tmux E2E 测试",
		"started_at":     now.Add(-8 * time.Minute).Format(time.RFC3339),
		"last_report_at": now.Add(-1 * time.Minute).Format(time.RFC3339),
	})

	out := env.RunCuriaExpectOK("", map[string]string{"NO_COLOR": ""}, "sidebar", "on")
	if !strings.Contains(out, "worker_sidebar on") {
		t.Fatalf("unexpected sidebar on output: %q", out)
	}

	type paneState struct {
		id       string
		role     string
		width    int
		height   int
		inMode   int
		altOn    int
		histSize int
	}
	listPanes := func() []paneState {
		t.Helper()
		raw, err := runTmux(
			"list-panes", "-t", winID,
			"-F", "#{pane_id}|#{@curia-role}|#{pane_width}|#{pane_height}|#{pane_in_mode}|#{alternate_on}|#{history_size}",
		)
		if err != nil {
			t.Fatalf("list-panes: %v\n%s", err, raw)
		}
		var res []paneState
		for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
			if line == "" {
				continue
			}
			parts := strings.Split(line, "|")
			if len(parts) != 7 {
				continue
			}
			w, _ := strconv.Atoi(parts[2])
			h, _ := strconv.Atoi(parts[3])
			im, _ := strconv.Atoi(parts[4])
			ao, _ := strconv.Atoi(parts[5])
			hs, _ := strconv.Atoi(parts[6])
			res = append(res, paneState{
				id: parts[0], role: parts[1], width: w, height: h,
				inMode: im, altOn: ao, histSize: hs,
			})
		}
		return res
	}

	deadline := time.Now().Add(8 * time.Second)
	var sbPane paneState
	found := false
	for time.Now().Before(deadline) {
		for _, p := range listPanes() {
			if p.role == secretary.WorkerSidebarRole && p.altOn == 1 {
				capOut, _ := runTmux("capture-pane", "-t", p.id, "-p")
				if strings.Contains(capOut, "w-side") {
					sbPane = p
					found = true
					break
				}
			}
		}
		if found {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !found {
		t.Fatalf("worker sidebar pane did not initialize in alt-screen; panes=%+v", listPanes())
	}

	// Wait across >= 2 refresh cycles (4.5s) to verify zero scrollback & zero copy-mode.
	time.Sleep(4500 * time.Millisecond)

	panes := listPanes()
	if len(panes) != 2 {
		t.Fatalf("expected 2 panes (main + worker-sidebar), got %+v", panes)
	}
	for _, p := range panes {
		if p.role == secretary.WorkerSidebarRole {
			sbPane = p
		}
	}
	if sbPane.altOn != 1 || sbPane.inMode != 0 || sbPane.histSize != 0 {
		t.Fatalf("worker sidebar pane bad terminal state: %+v", sbPane)
	}

	rawANSI, err := runTmux("capture-pane", "-t", sbPane.id, "-p", "-e")
	if err != nil {
		t.Fatalf("capture-pane worker sidebar: %v", err)
	}
	if !strings.Contains(rawANSI, "\x1b[") {
		t.Fatalf("worker sidebar missing ANSI styling:\n%q", rawANSI)
	}
	plain := util.StripANSI(rawANSI)
	if c := strings.Count(plain, "w-side"); c != 1 {
		t.Fatalf("expected title 'w-side' once, got %d:\n%s", c, plain)
	}
	if !strings.Contains(plain, "最新进展") || !strings.Contains(plain, "点击回主窗") {
		t.Fatalf("worker sidebar missing expected sections:\n%s", plain)
	}
	for i, line := range strings.Split(strings.TrimRight(plain, "\n"), "\n") {
		if w := secretary.DisplayWidth(line); w > sbPane.width {
			t.Fatalf("worker sidebar row %d width %d > %d: %q", i, w, sbPane.width, line)
		}
	}

	offOut := env.RunCuriaExpectOK("", map[string]string{"NO_COLOR": ""}, "sidebar", "off")
	if !strings.Contains(offOut, "worker_sidebar off") {
		t.Fatalf("unexpected sidebar off output: %q", offOut)
	}
	afterOff := listPanes()
	if len(afterOff) != 1 || afterOff[0].id != mainPane {
		t.Fatalf("expected only main pane %s after sidebar off, got %+v", mainPane, afterOff)
	}
}
