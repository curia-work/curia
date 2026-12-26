package secretary

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/util"
)

// IsDashPane reports whether role is one of the 4 dashboard panes.
func IsDashPane(role string) bool {
	for _, p := range DashPanes {
		if p == role {
			return true
		}
	}
	return false
}

// DashHeights computes target row heights for each dashboard pane in top-to-bottom order.
// When focus matches one of roles, that pane takes all remaining rows and others collapse to 1 row.
// Returns nil if totalHeight cannot fit every pane.
func DashHeights(totalHeight int, roles []string, focus string) []int {
	n := len(roles)
	if n == 0 {
		return []int{}
	}
	avail := totalHeight - (n - 1)
	if avail < n {
		return nil
	}
	heights := make([]int, n)
	hasFocus := false
	for _, r := range roles {
		if r == focus {
			hasFocus = true
			break
		}
	}
	if hasFocus {
		for i, r := range roles {
			if r == focus {
				heights[i] = avail - (n - 1)
			} else {
				heights[i] = 1
			}
		}
		return heights
	}
	base := avail / n
	extra := avail % n
	for i := 0; i < n; i++ {
		h := base
		if i < extra {
			h++
		}
		heights[i] = h
	}
	return heights
}

func dashLayoutStamp(cfg *config.Config) string {
	side := DashDefaultSide
	if cfg != nil && cfg.Raw != nil {
		if s, ok := cfg.Raw["dashboard_side"].(string); ok && strings.TrimSpace(s) != "" {
			side = strings.TrimSpace(s)
		}
	}
	return strings.Join(DashPanes, ",") + ":" + side
}

func configBoolDefault(cfg *config.Config, key string, def bool) bool {
	if cfg == nil || cfg.Raw == nil {
		return def
	}
	v, ok := cfg.Raw[key]
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return !agents.SettingOff(x)
	case float64:
		return x != 0
	default:
		return def
	}
}

func configIntDefault(cfg *config.Config, key string, def int) int {
	if cfg == nil || cfg.Raw == nil {
		return def
	}
	v, ok := cfg.Raw[key]
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return def
}

// ArrangeDashboard aligns the secretary window's dashboard panes to width & config under dashboard.lock.
func (c *Controller) ArrangeDashboard(sess string) error {
	lf, err := acquireFlock(filepath.Join(c.Home, "dashboard.lock"))
	if err != nil {
		return err
	}
	defer releaseFlock(lf)

	c.Tmux.KeepSecretaryFirst(sess)
	c.arrangeDashboardLocked(sess)
	return nil
}

func (c *Controller) arrangeDashboardLocked(sess string) {
	sec := c.Tmux.SecretaryPane(sess)
	if sec == "" {
		return
	}
	_, _ = c.Tmux.Run("set-option", "-p", "-t", sec, "@curia-role", "secretary")
	cfg := c.cfg()
	winWidth, _ := strconv.Atoi(strings.TrimSpace(c.Tmux.RunQuiet("display", "-p", "-t", sec, "#{window_width}")))
	minCols := configIntDefault(cfg, "dashboard_min", DashMinCols)
	want := configBoolDefault(cfg, "dashboard", true) && winWidth >= minCols
	layout := dashLayoutStamp(cfg)

	panes := c.Tmux.WindowPanes(sec)
	var dashHave []PaneInfo
	stamps := map[string]bool{}
	haveRoles := map[string]bool{}
	for _, p := range panes {
		if IsDashPane(p.Role) {
			dashHave = append(dashHave, p)
			haveRoles[p.Role] = true
			stamps[strings.TrimSpace(c.Tmux.RunQuiet("show-options", "-pqv", "-t", p.ID, "@curia-layout"))] = true
		}
	}
	if !want {
		for _, p := range dashHave {
			_, _ = c.Tmux.Run("kill-pane", "-t", p.ID)
		}
		return
	}
	if len(dashHave) == len(DashPanes) && len(haveRoles) == len(DashPanes) && len(stamps) == 1 && stamps[layout] {
		focus := c.DashFocus(sec)
		c.ApplyDashHeights(sec, panes, focus)
		return
	}

	for _, p := range dashHave {
		_, _ = c.Tmux.Run("kill-pane", "-t", p.ID)
	}

	side := DashDefaultSide
	if cfg.Raw != nil {
		if s, ok := cfg.Raw["dashboard_side"].(string); ok && strings.TrimSpace(s) != "" {
			side = strings.TrimSpace(s)
		}
	}
	share := configIntDefault(cfg, "dashboard_share", DashSharePct)
	if share < 20 {
		share = 20
	} else if share > 55 {
		share = 55
	}

	cmdPrefix := fmt.Sprintf("CURIA_HOME=%s %s dashboard show ", agents.ShellQuote(c.Home), agents.ShellQuote(c.SelfBin))
	firstArgs := []string{"split-window", "-d", "-h"}
	if side == "left" {
		firstArgs = append(firstArgs, "-b")
	}
	firstArgs = append(firstArgs, "-l", fmt.Sprintf("%d%%", share), "-t", sec, "-c", c.Home, "-P", "-F", "#{pane_id}", cmdPrefix+DashPanes[0])
	prev, err := c.Tmux.Run(firstArgs...)
	if err != nil {
		return
	}
	prev = strings.TrimSpace(prev)
	_, _ = c.Tmux.Run("set-option", "-p", "-t", prev, "@curia-role", DashPanes[0])
	_, _ = c.Tmux.Run("set-option", "-p", "-t", prev, "@curia-layout", layout)

	for i := 1; i < len(DashPanes); i++ {
		role := DashPanes[i]
		pct := 100 * (len(DashPanes) - i) / (len(DashPanes) - i + 1)
		nextID, err := c.Tmux.Run("split-window", "-d", "-v", "-l", fmt.Sprintf("%d%%", pct), "-t", prev, "-c", c.Home, "-P", "-F", "#{pane_id}", cmdPrefix+role)
		if err != nil {
			break
		}
		prev = strings.TrimSpace(nextID)
		_, _ = c.Tmux.Run("set-option", "-p", "-t", prev, "@curia-role", role)
		_, _ = c.Tmux.Run("set-option", "-p", "-t", prev, "@curia-layout", layout)
	}

	c.ApplyDashHeights(sec, c.Tmux.WindowPanes(sec), c.DashFocus(sec))
	_, _ = c.Tmux.Run("select-pane", "-t", sec)
}

// DashFocus reads `@curia-dash-focus` from the secretary pane.
func (c *Controller) DashFocus(sec string) string {
	val := strings.TrimSpace(c.Tmux.RunQuiet("show-options", "-pqv", "-t", sec, "@curia-dash-focus"))
	if IsDashPane(val) {
		return val
	}
	return ""
}

// SetDashFocus updates `@curia-dash-focus` on the secretary pane.
func (c *Controller) SetDashFocus(sec, role string) string {
	val := ""
	if IsDashPane(role) {
		val = role
	}
	_, _ = c.Tmux.Run("set-option", "-p", "-t", sec, "@curia-dash-focus", val)
	return val
}

// ApplyDashHeights resizes the dashboard panes to match focus ("" restores equal heights).
func (c *Controller) ApplyDashHeights(sec string, panes []PaneInfo, focus string) bool {
	byRole := map[string]string{}
	for _, p := range panes {
		if IsDashPane(p.Role) {
			byRole[p.Role] = p.ID
		}
	}
	var orderedRoles []string
	var orderedIDs []string
	for _, r := range DashPanes {
		if id, ok := byRole[r]; ok {
			orderedRoles = append(orderedRoles, r)
			orderedIDs = append(orderedIDs, id)
		}
	}
	if len(orderedRoles) < 2 {
		return false
	}
	totalH, _ := strconv.Atoi(strings.TrimSpace(c.Tmux.RunQuiet("display", "-p", "-t", sec, "#{window_height}")))
	heights := DashHeights(totalH, orderedRoles, focus)
	if len(heights) != len(orderedRoles) {
		return false
	}
	for i := 0; i < len(orderedIDs)-1; i++ {
		_, _ = c.Tmux.Run("resize-pane", "-t", orderedIDs[i], "-y", strconv.Itoa(heights[i]))
	}
	return true
}

// ToggleDashboardFocus toggles maximizing a dashboard pane role or restoring equal layout.
func (c *Controller) ToggleDashboardFocus(role, sec string) string {
	if sec == "" {
		return ""
	}
	lf, err := acquireFlock(filepath.Join(c.Home, "dashboard.lock"))
	if err == nil {
		defer releaseFlock(lf)
	}
	nxt := ""
	if role != "" && IsDashPane(role) && c.DashFocus(sec) != role {
		nxt = role
	}
	c.SetDashFocus(sec, nxt)
	c.ApplyDashHeights(sec, c.Tmux.WindowPanes(sec), nxt)
	return nxt
}

// SetConfigBool persists a boolean key into `<home>/config.json` atomically.
func (c *Controller) SetConfigBool(key string, val bool) error {
	return c.SetConfigKey(key, val)
}

// ArrangeWorkerSidebar ensures a worker window has/removes its sidebar pane per config.
func (c *Controller) ArrangeWorkerSidebar(window, name, mainPane string) error {
	if window == "" {
		return nil
	}
	lf, err := acquireFlock(filepath.Join(c.Home, "sidebar.lock"))
	if err != nil {
		return err
	}
	defer releaseFlock(lf)

	panes := c.Tmux.WindowPanes(window)
	if len(panes) == 0 && mainPane == "" {
		return nil
	}
	// Never attach a worker sidebar to the secretary window (guards against remote window IDs
	// like "@0" colliding with local secretary window "@0").
	for _, p := range panes {
		if p.Role == "secretary" || IsDashPane(p.Role) {
			return nil
		}
	}
	cfg := c.cfg()
	if secPane := c.Tmux.SecretaryPane(cfg.TmuxSession); secPane != "" {
		secWin := strings.TrimSpace(c.Tmux.RunQuiet("display", "-p", "-t", secPane, "#{window_id}"))
		if secWin != "" && secWin == window {
			return nil
		}
	}
	main := mainPane
	if main == "" {
		for _, p := range panes {
			if p.Role == WorkerMainRole {
				main = p.ID
				break
			}
		}
	}
	if main == "" {
		var others []PaneInfo
		for _, p := range panes {
			if p.Role != WorkerSidebarRole {
				others = append(others, p)
			}
		}
		sort.Slice(others, func(i, j int) bool { return others[i].Index < others[j].Index })
		if len(others) > 0 {
			main = others[0].ID
		}
	}
	if main == "" {
		return nil
	}
	_, _ = c.Tmux.Run("set-option", "-p", "-t", main, "@curia-role", WorkerMainRole)
	winWidth, _ := strconv.Atoi(strings.TrimSpace(c.Tmux.RunQuiet("display", "-p", "-t", main, "#{window_width}")))
	minCols := configIntDefault(cfg, "worker_sidebar_min", WorkerSidebarMinCols)
	want := configBoolDefault(cfg, "worker_sidebar", true) && winWidth >= minCols
	share := configIntDefault(cfg, "worker_sidebar_share", WorkerSidebarSharePct)
	if share < 20 {
		share = 20
	} else if share > 50 {
		share = 50
	}
	side := DashDefaultSide
	if cfg.Raw != nil {
		if s, ok := cfg.Raw["worker_sidebar_side"].(string); ok && strings.TrimSpace(s) != "" {
			side = strings.TrimSpace(s)
		} else if s, ok := cfg.Raw["dashboard_side"].(string); ok && strings.TrimSpace(s) != "" {
			side = strings.TrimSpace(s)
		}
	}
	layout := fmt.Sprintf("worker-sidebar:%d:%s", share, side)

	var have []PaneInfo
	stamps := map[string]bool{}
	for _, p := range panes {
		if p.Role == WorkerSidebarRole {
			have = append(have, p)
			stamps[strings.TrimSpace(c.Tmux.RunQuiet("show-options", "-pqv", "-t", p.ID, "@curia-layout"))] = true
		}
	}
	wantCount := 0
	if want {
		wantCount = 1
	}
	if len(have) == wantCount && (!want || (len(stamps) == 1 && stamps[layout])) {
		return nil
	}
	for _, p := range have {
		_, _ = c.Tmux.Run("kill-pane", "-t", p.ID)
	}
	if !want {
		return nil
	}

	args := []string{"split-window", "-d", "-h"}
	if side == "left" {
		args = append(args, "-b")
	}
	cmd := fmt.Sprintf("CURIA_HOME=%s %s sidebar show %s", agents.ShellQuote(c.Home), agents.ShellQuote(c.SelfBin), agents.ShellQuote(name))
	args = append(args, "-l", fmt.Sprintf("%d%%", share), "-t", main, "-c", c.Home, "-P", "-F", "#{pane_id}", cmd)
	sb, err := c.Tmux.Run(args...)
	if err == nil && strings.TrimSpace(sb) != "" {
		sb = strings.TrimSpace(sb)
		_, _ = c.Tmux.Run("set-option", "-p", "-t", sb, "@curia-role", WorkerSidebarRole)
		_, _ = c.Tmux.Run("set-option", "-p", "-t", sb, "@curia-layout", layout)
	}
	_, _ = c.Tmux.Run("select-pane", "-t", main)
	return nil
}

// ArrangeAllWorkerSidebars re-lays out sidebars for all live non-shelved workers.
func (c *Controller) ArrangeAllWorkerSidebars() {
	alive := c.Tmux.AliveWindows()
	reg, err := registry.New(c.Home).Read()
	if err != nil {
		return
	}
	for name, w := range reg.Workers {
		if w.String("status") == "SHELVED" {
			continue
		}
		// Remote workers MUST ONLY target their local mirror tab (`local_window`);
		// never fall back to remote `window` (e.g. "@0"), which collides with local secretary "@0".
		win := w.String("window")
		if w.String("host") != "" {
			win = w.String("local_window")
		}
		if win != "" && alive[win] {
			_ = c.ArrangeWorkerSidebar(win, name, "")
		}
	}
}

// RenderDashboardPane renders a single pure-Go snapshot of a dashboard pane (notices|queue|status|reminders).
func (c *Controller) RenderDashboardPane(what string) string {
	cfg := c.cfg()
	zh := cfg.IsZh()
	qStore := queue.NewStore(c.Home)
	var b strings.Builder

	switch what {
	case "notices":
		fmt.Fprintln(&b, cfg.Tr("【待办事项】", "[To do]"))
		snap, err := qStore.LoadNotices()
		if err != nil || len(snap.Open) == 0 {
			fmt.Fprintln(&b, cfg.Tr("  （无）", "  (none)"))
			return b.String()
		}
		for _, it := range snap.Open {
			num := "·"
			if it.Num != nil {
				num = fmt.Sprintf("#%d", *it.Num)
			}
			tag := ""
			if it.Worker != nil && *it.Worker != "" {
				tag = fmt.Sprintf("[%s] ", *it.Worker)
			}
			fmt.Fprintf(&b, "  %s %s%s\n", num, tag, util.TruncateEllipsis(strings.Join(strings.Fields(it.Text), " "), 72))
		}

	case "queue":
		fmt.Fprintln(&b, cfg.Tr("【决策队列】", "[Decision queue]"))
		snap, err := qStore.LoadQueue()
		if err != nil || (len(snap.Doing) == 0 && len(snap.Todo) == 0) {
			fmt.Fprintln(&b, cfg.Tr("  （无待问/待答）", "  (no open items)"))
			return b.String()
		}
		for _, it := range snap.Doing {
			fmt.Fprintf(&b, "  %s %s\n", queue.SectionLabel("doing", zh), formatQueueItemCompact(it))
		}
		for _, it := range snap.Todo {
			fmt.Fprintf(&b, "  %s %s\n", queue.SectionLabel("todo", zh), formatQueueItemCompact(it))
		}

	case "reminders":
		fmt.Fprintln(&b, cfg.Tr("【定时任务】", "[Reminders]"))
		remStore := lifecycle.NewReminderStore(c.Home, nil)
		open, err := remStore.ListOpen()
		if err != nil || len(open) == 0 {
			fmt.Fprintln(&b, cfg.Tr("  （无）", "  (none)"))
			return b.String()
		}
		sort.Slice(open, func(i, j int) bool { return open[i].Due < open[j].Due })
		for _, r := range open {
			fmt.Fprintf(&b, "  %s  %s → %s  %s\n", r.ID, FormatReminderTime(r.Due), r.Target, util.TruncateEllipsis(r.Text, 50))
		}

	default: // "status"
		fmt.Fprintln(&b, cfg.Tr("【Worker 状态】", "[Workers]"))
		reg, err := registry.New(c.Home).Read()
		if err != nil || len(reg.Workers) == 0 {
			fmt.Fprintln(&b, cfg.Tr("  （没有 worker）", "  (no workers)"))
			return b.String()
		}
		var active []string
		shelved := 0
		for name, w := range reg.Workers {
			if w.String("status") == "SHELVED" {
				shelved++
				continue
			}
			active = append(active, name)
		}
		sort.Strings(active)
		if len(active) == 0 {
			fmt.Fprintln(&b, cfg.Tr("  （没有活跃 worker）", "  (no active workers)"))
		}
		for _, name := range active {
			w := reg.Workers[name]
			st := w.String("status")
			if st == "" {
				st = "STARTING"
			}
			if st == "STARTING" && fileExists(filepath.Join(c.Home, "workers", name, "busy")) {
				st = "PROGRESS"
			}
			sum := util.TruncateEllipsis(strings.Join(strings.Fields(w.String("last_summary")), " "), 48)
			fmt.Fprintf(&b, "  %-14s %-12s %s\n", name, st, sum)
		}
		if shelved > 0 {
			fmt.Fprintf(&b, cfg.Tr("\n  搁置：%d 个\n", "\n  Shelved: %d\n"), shelved)
		}
	}
	return b.String()
}

// RenderWorkerSidebar renders a pure-Go snapshot of a worker's sidebar state.
func (c *Controller) RenderWorkerSidebar(rawName string) string {
	cfg := c.cfg()
	regSt := registry.New(c.Home)
	name := regSt.Resolve(rawName)
	w, err := regSt.Lookup(name, true)
	if err != nil || w == nil {
		return cfg.Tr(fmt.Sprintf("未找到 worker：%s\n", name), fmt.Sprintf("worker not found: %s\n", name))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s ===\n", name)
	fmt.Fprintf(&b, "status: %s\n", w.String("status"))
	if a := w.String("agent"); a != "" {
		fmt.Fprintf(&b, "agent:  %s\n", a)
	}
	if m := w.String("model"); m != "" {
		fmt.Fprintf(&b, "model:  %s\n", m)
	}
	if d := w.String("dir"); d != "" {
		fmt.Fprintf(&b, "dir:    %s\n", d)
	}
	if t := w.String("task"); t != "" {
		fmt.Fprintf(&b, "\ntask:\n  %s\n", util.TruncateEllipsis(strings.Join(strings.Fields(t), " "), 200))
	}
	if s := w.String("last_summary"); s != "" {
		fmt.Fprintf(&b, "\nlatest:\n  %s\n", util.TruncateEllipsis(strings.Join(strings.Fields(s), " "), 200))
	}
	if pa := w.String("pending_ask"); pa != "" {
		fmt.Fprintf(&b, "\npending:\n  %s\n", util.TruncateEllipsis(strings.Join(strings.Fields(pa), " "), 200))
	}
	return b.String()
}

func formatQueueItemCompact(it queue.QueueItem) string {
	var b strings.Builder
	if it.Num != nil {
		fmt.Fprintf(&b, "#%d ", *it.Num)
	}
	if it.Worker != nil && *it.Worker != "" {
		fmt.Fprintf(&b, "[%s] ", *it.Worker)
	}
	b.WriteString(util.TruncateEllipsis(strings.Join(strings.Fields(it.Text), " "), 64))
	return b.String()
}

// ReadConfigRaw loads `<home>/config.json` as a raw map (empty map if missing).
func ReadConfigRaw(home string) (map[string]any, error) {
	p := filepath.Join(home, "config.json")
	b, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}
