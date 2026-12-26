package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/plugins"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/secretary"
	"github.com/curia-work/curia/internal/util"
)

// ---------- remind ----------

func runRemind(args []string) int {
	// Handle `--move ID WHEN...` manually because it takes 2 values.
	var moveID, moveWhen string
	filtered := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--move" {
			if i+2 >= len(args) {
				fmt.Fprintln(os.Stderr, "usage: curia remind --move ID WHEN")
				return 2
			}
			moveID = args[i+1]
			moveWhen = args[i+2]
			i += 2
			continue
		}
		filtered = append(filtered, args[i])
	}

	pa, err := parseFlexArgs(filtered,
		map[string]bool{"list": true, "all": true, "json": true},
		map[string]bool{"cancel": true, "every": true, "cron": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remind: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia remind [WHEN TARGET TEXT...] [--every PERIOD | --cron EXPR] [--list [--all]] [--cancel ID] [--move ID WHEN] [--json]")
		return 0
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	zh := cfg.IsZh()
	store := lifecycle.NewReminderStore(home, nil)

	// 1. --cancel ID
	if pa.hasVal["cancel"] {
		rid := strings.TrimSpace(pa.values["cancel"])
		all, _ := store.ListAll()
		var targetText string
		for _, r := range all {
			if r.ID == rid {
				targetText = r.Text
				break
			}
		}
		if _, err := store.Cancel(rid, true); err != nil {
			fmt.Fprintf(os.Stderr, "no pending reminder %s; see `curia remind --list`\n", rid)
			return 1
		}
		fmt.Printf("cancelled %s: %s\n", rid, targetText)
		return 0
	}

	// 2. --move ID WHEN [extra words...]
	if moveID != "" {
		whenExpr := strings.TrimSpace(strings.Join(append([]string{moveWhen}, pa.pos...), " "))
		now := time.Now()
		dueTime, err := secretary.ParseRemindWhen(whenExpr, now)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		all, _ := store.ListAll()
		oldDue := ""
		for _, r := range all {
			if r.ID == moveID {
				oldDue = r.Due
				break
			}
		}
		updated, err := store.Move(moveID, dueTime.UTC().Format(time.RFC3339))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(cfg.Tr(
			fmt.Sprintf("已改期 %s：%s → %s（给 %s：%s）", moveID, secretary.FormatReminderTime(oldDue), secretary.FormatReminderTime(updated.Due), updated.Target, updated.Text),
			fmt.Sprintf("moved %s: %s -> %s (for %s: %s)", moveID, secretary.FormatReminderTime(oldDue), secretary.FormatReminderTime(updated.Due), updated.Target, updated.Text),
		))
		for _, note := range callPluginRemindCheck(home, updated) {
			fmt.Println(note)
		}
		return 0
	}

	// 3. --list or no positional args
	if pa.bools["list"] || len(pa.pos) == 0 {
		var items []lifecycle.Reminder
		if pa.bools["all"] {
			items, err = store.ListAll()
		} else {
			items, err = store.ListOpen()
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "remind: %v\n", err)
			return 1
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Due < items[j].Due })
		if pa.bools["json"] {
			b, _ := json.MarshalIndent(items, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		if len(items) == 0 {
			if pa.bools["all"] {
				fmt.Println(cfg.Tr("没有定时任务。", "Nothing scheduled."))
			} else {
				fmt.Println(cfg.Tr("没有未到点的定时任务。", "Nothing scheduled ahead."))
			}
			return 0
		}
		hdr := []string{"id", "when", "repeat", "for", "status", "text"}
		if zh {
			hdr = []string{"id", "时间", "重复", "给", "状态", "内容"}
		}
		rows := [][]string{hdr}
		for _, r := range items {
			stLabel := reminderStatusLabel(r.Status, zh)
			rows = append(rows, []string{
				r.ID,
				secretary.FormatReminderTime(r.Due),
				secretary.FormatRepeat(r.Every, r.Cron, zh),
				r.Target,
				stLabel,
				util.TruncateEllipsis(r.Text, 60),
			})
		}
		fmt.Print(formatSimpleTable(rows))
		return 0
	}

	// 4. Add new reminder: WHEN TARGET TEXT...
	if len(pa.pos) < 3 {
		fmt.Fprintln(os.Stderr, "usage: curia remind WHEN TARGET TEXT...   (TARGET: a worker name, or `secretary`)")
		return 2
	}
	whenRaw := pa.pos[0]
	target := pa.pos[1]
	text := strings.TrimSpace(strings.Join(pa.pos[2:], " "))
	every := strings.TrimSpace(pa.values["every"])
	cronExpr := strings.TrimSpace(pa.values["cron"])
	if every != "" && cronExpr != "" {
		fmt.Fprintln(os.Stderr, "cannot combine --every and --cron; use one recurrence mode")
		return 1
	}

	now := time.Now()
	var dueStr string
	if cronExpr != "" && (strings.EqualFold(whenRaw, "auto") || strings.EqualFold(whenRaw, "next")) {
		dueStr = "" // ReminderStore computes next cron occurrence
	} else {
		due, perr := secretary.ParseRemindWhen(whenRaw, now)
		if perr != nil {
			fmt.Fprintln(os.Stderr, perr)
			return 1
		}
		if due.Before(now.Add(-30 * time.Second)) {
			fmt.Fprintf(os.Stderr, "%q is %s, already past\n", whenRaw, secretary.FormatReminderTime(due.UTC().Format(time.RFC3339)))
			return 1
		}
		dueStr = due.UTC().Format(time.RFC3339)
	}

	rem, _, err := store.Add(dueStr, target, text, every, cronExpr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if pa.bools["json"] {
		b, _ := json.MarshalIndent(rem, "", "  ")
		fmt.Println(string(b))
		return 0
	}

	note := ""
	if target != "secretary" {
		if w, _ := registry.New(home).Lookup(target, true); w == nil {
			note = cfg.Tr(fmt.Sprintf("（注意：%s 现在不是 worker）", target), fmt.Sprintf(" (note: %s is not a worker now)", target))
		}
	}
	rep := secretary.FormatRepeat(rem.Every, rem.Cron, zh)
	repeatSuffix := ""
	if rep != "" {
		repeatSuffix = cfg.Tr("起，"+rep, " on, "+rep)
	}
	fmt.Println(cfg.Tr(
		fmt.Sprintf("%s: %s%s 叫醒秘书，给 %s：%s%s", rem.ID, secretary.FormatReminderTime(rem.Due), repeatSuffix, rem.Target, rem.Text, note),
		fmt.Sprintf("%s: %s%s wakes the secretary, for %s: %s%s", rem.ID, secretary.FormatReminderTime(rem.Due), repeatSuffix, rem.Target, rem.Text, note),
	))
	for _, advice := range callPluginRemindCheck(home, rem) {
		fmt.Println(advice)
	}
	return 0
}

func reminderStatusLabel(status string, zh bool) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "pending", "open":
		if zh {
			return "未到点"
		}
		return "pending"
	case "done", "fired":
		if zh {
			return "已发"
		}
		return "fired"
	case "cancelled":
		if zh {
			return "已取消"
		}
		return "cancelled"
	default:
		return status
	}
}

func callPluginRemindCheck(home string, rem lifecycle.Reminder) []string {
	pm := plugins.NewManager(home, plugins.HostHandlers{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return pm.HookRemindCheck(ctx, map[string]any{"reminder": rem})
}

// ---------- watchdog ----------

func runWatchdog(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"repair": true, "once": true, "json": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "watchdog: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia watchdog [--repair] [--once] [--json]")
		return 0
	}

	ctrl := secretary.NewController(config.DefaultHome())
	if pa.bools["repair"] {
		msg := ctrl.EnsureReminderChecker()
		if msg == "" {
			msg = "[curia watchdog] Background checker is healthy."
		}
		fmt.Println(msg)
		return 0
	}
	if pa.bools["once"] {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rep := ctrl.RunWatchdogOnce(ctx)
		if pa.bools["json"] {
			b, _ := json.MarshalIndent(rep, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		fmt.Printf("watchdog tick: fired=%d stalled=%d window_alerts=%d auto_muted=%d stuck=%d stale=%d idle_nudged=%v\n",
			len(rep.FiredReminders), len(rep.StalledWorkers), rep.WindowAlerts,
			len(rep.AutoMutedTrust), len(rep.StuckDialogs), rep.StaleAlerted, rep.IdleNudged)
		return 0
	}
	fmt.Print(ctrl.WatchdogStatusSummary())
	return 0
}

// ---------- lifecycle ----------

func runLifecycle(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lifecycle: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia lifecycle {shelve-all|wake-all|reminders} [RUN_PID]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	job := pa.pos[0]
	var runPID int
	if len(pa.pos) > 1 {
		pid, err := parseOptionalRunPID(pa.pos[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "lifecycle: invalid RUN_PID %q\n", pa.pos[1])
			return 2
		}
		runPID = pid
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctrl := secretary.NewController(config.DefaultHome())
	if err := ctrl.RunLifecycleJob(ctx, job, runPID); err != nil {
		fmt.Fprintf(os.Stderr, "lifecycle: %v\n", err)
		return 1
	}
	return 0
}

// ---------- stale ----------

func runStale(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"json": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "stale: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia stale [--json]")
		return 0
	}
	home := config.DefaultHome()
	cfg := config.Load(home)
	ctrl := secretary.NewController(home)
	found := ctrl.StaleItems()
	hygiene := ctrl.CheckDiskHygiene()
	if pa.bools["json"] {
		if found == nil {
			found = []secretary.StaleFinding{}
		}
		b, _ := json.MarshalIndent(map[string]any{
			"items":        found,
			"disk_hygiene": hygiene,
		}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	hasHygiene := hygiene != nil && len(hygiene.Findings) > 0
	if len(found) == 0 && !hasHygiene {
		fmt.Println(cfg.Tr("没有看起来过期的条目。", "Nothing looks out of date."))
		return 0
	}
	if len(found) > 0 {
		fmt.Println(strings.Join(secretary.FormatStaleLines(cfg, found), "\n"))
	}
	if hasHygiene {
		if len(found) > 0 {
			fmt.Println()
		}
		fmt.Println(cfg.Tr(
			fmt.Sprintf("磁盘卫生巡检（只读提示，未删除任何文件；共 %d 项，约 %s）：", len(hygiene.Findings), hygiene.TotalReclaimHuman),
			fmt.Sprintf("Disk hygiene (read-only hint, nothing deleted; %d item(s), ~%s):", len(hygiene.Findings), hygiene.TotalReclaimHuman),
		))
		fmt.Println(strings.Join(secretary.FormatDiskHygieneLines(cfg, hygiene), "\n"))
	}
	return 0
}

// ---------- dnd ----------

func runDND(args []string) int {
	pa, err := parseFlexArgs(args, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dnd: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia dnd [on|off]")
		return 0
	}
	state := ""
	if len(pa.pos) > 0 {
		state = pa.pos[0]
	}
	ctrl := secretary.NewController(config.DefaultHome())
	line, err := ctrl.SetDND(state)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	fmt.Println(line)
	return 0
}

// ---------- review ----------

func runReview(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"print": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "review: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia review [--print]")
		return 0
	}
	ctrl := secretary.NewController(config.DefaultHome())
	if err := ctrl.RunReview(pa.bools["print"]); err != nil {
		fmt.Fprintf(os.Stderr, "review: %v\n", err)
		return 1
	}
	return 0
}

func formatSimpleTable(rows [][]string) string {
	if len(rows) == 0 {
		return ""
	}
	cols := len(rows[0])
	widths := make([]int, cols)
	for _, r := range rows {
		for c := 0; c < len(r) && c < cols; c++ {
			if w := util.DispWidth(r[c]); w > widths[c] {
				widths[c] = w
			}
		}
	}
	var b strings.Builder
	for _, r := range rows {
		for c := 0; c < cols; c++ {
			val := ""
			if c < len(r) {
				val = r[c]
			}
			if c == cols-1 {
				b.WriteString(val)
			} else {
				pad := widths[c] - util.DispWidth(val)
				if pad < 0 {
					pad = 0
				}
				b.WriteString(val)
				b.WriteString(strings.Repeat(" ", pad+2))
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}
