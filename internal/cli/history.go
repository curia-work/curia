package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/history"
)

func runHistory(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("usage: curia history {search|tail|show|reindex} ...")
		return 0
	}
	home := config.DefaultHome()
	cfg := config.Load(home)
	tr := cfg.Tr
	store := history.NewStore(home, cfg)

	action := args[0]
	rest := args[1:]

	switch action {
	case "search":
		pa, err := parseFlexArgs(
			rest,
			map[string]bool{"no-delegated": true, "no-review": true, "json": true},
			map[string]bool{
				"project": true,
				"worker":  true,
				"tag":     true,
				"since":   true,
				"until":   true,
				"month":   true,
				"limit":   true,
			},
			nil,
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "history search: %v\n", err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia history search [QUERY...] [--project P] [--worker W] [--tag T] [--since YYYY-MM-DD] [--until YYYY-MM-DD] [--month YYYY-MM] [--no-delegated] [--no-review] [--limit N] [--json]")
			return 0
		}
		limit := history.SearchLimitDefault
		if strings.TrimSpace(os.Getenv("CURIA_SECRETARY")) != "" {
			limit = 10
		}
		if pa.hasVal["limit"] {
			n, err := strconv.Atoi(pa.values["limit"])
			if err != nil || n < 0 {
				fmt.Fprintln(os.Stderr, tr(
					fmt.Sprintf("无效的 --limit 参数：%s（需要 >= 0，0 表示不限）", pa.values["limit"]),
					fmt.Sprintf("invalid --limit value: %s (expected >= 0; 0 = all)", pa.values["limit"]),
				))
				return 1
			}
			limit = n
		}
		entries, err := store.LoadEntries(pa.values["month"])
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		matched := store.FilterEntries(entries, history.FilterOptions{
			Query:       pa.pos,
			Project:     pa.values["project"],
			Worker:      pa.values["worker"],
			Tags:        pa.multi["tag"],
			Since:       pa.values["since"],
			Until:       pa.values["until"],
			NoDelegated: pa.bools["no-delegated"],
			NoReview:    pa.bools["no-review"],
		})
		// Newest first
		for i, j := 0, len(matched)-1; i < j; i, j = i+1, j-1 {
			matched[i], matched[j] = matched[j], matched[i]
		}
		total := len(matched)
		shown := matched
		if limit > 0 && len(shown) > limit {
			shown = matched[:limit]
		}
		if pa.bools["json"] {
			outEntries := make([]history.EntryJSON, len(shown))
			for i, e := range shown {
				outEntries[i] = store.EntryToJSON(e)
			}
			b, _ := json.MarshalIndent(map[string]any{
				"total":   total,
				"shown":   len(shown),
				"entries": outEntries,
			}, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		if total == 0 {
			fmt.Println(tr("未找到匹配的历史记录。", "No matching history entries."))
			return 0
		}
		if total == len(shown) {
			fmt.Println(tr(fmt.Sprintf("命中 %d 条：", total), fmt.Sprintf("%d matches:", total)))
		} else {
			fmt.Println(tr(
				fmt.Sprintf("命中 %d 条（显示最新 %d 条）：", total, len(shown)),
				fmt.Sprintf("%d matches (showing latest %d):", total, len(shown)),
			))
		}
		for _, e := range shown {
			fmt.Println(history.FormatSearchLine(e, history.SearchLineMax))
		}
		if total > len(shown) {
			fmt.Println(tr(
				fmt.Sprintf("… 其余 %d 条略；加 --limit N 或更精确条件缩小范围。看详情用 `curia history show <路径或worker名>`。", total-len(shown)),
				fmt.Sprintf("... %d more omitted; use --limit N or narrower filters. View details with `curia history show <path-or-worker>`.", total-len(shown)),
			))
		} else {
			fmt.Println(tr(
				"提示：看某条结果/决策用 `curia history show <路径或worker名>`（默认跳过过程日志，加 --full 看原文）。",
				"Tip: view a record with `curia history show <path-or-worker>` (skips process log by default; add --full for raw text).",
			))
		}
		return 0

	case "tail":
		pa, err := parseFlexArgs(
			rest,
			map[string]bool{"no-delegated": true, "no-review": true, "json": true},
			map[string]bool{"month": true},
			nil,
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "history tail: %v\n", err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia history tail [N] [--month YYYY-MM] [--no-delegated] [--no-review] [--json]")
			return 0
		}
		n := history.TailDefault
		if strings.TrimSpace(os.Getenv("CURIA_SECRETARY")) != "" {
			n = 10
		}
		if len(pa.pos) > 1 {
			fmt.Fprintln(os.Stderr, "history tail: unexpected extra positional arguments")
			return 2
		}
		if len(pa.pos) == 1 {
			parsedN, err := strconv.Atoi(pa.pos[0])
			if err != nil {
				fmt.Fprintf(os.Stderr, "history tail: invalid count %q\n", pa.pos[0])
				return 2
			}
			if parsedN < 0 {
				fmt.Fprintln(os.Stderr, tr(
					fmt.Sprintf("无效的条数 N：%d（需要 >= 0，0 表示全部）", parsedN),
					fmt.Sprintf("invalid count N: %d (expected >= 0; 0 = all)", parsedN),
				))
				return 1
			}
			n = parsedN
		}
		entries, err := store.LoadEntries(pa.values["month"])
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		filtered := store.FilterEntries(entries, history.FilterOptions{
			NoDelegated: pa.bools["no-delegated"],
			NoReview:    pa.bools["no-review"],
		})
		shown := filtered
		if n > 0 && len(shown) > n {
			shown = filtered[len(filtered)-n:]
		}
		if pa.bools["json"] {
			outEntries := make([]history.EntryJSON, len(shown))
			for i, e := range shown {
				outEntries[i] = store.EntryToJSON(e)
			}
			b, _ := json.MarshalIndent(map[string]any{
				"total":   len(filtered),
				"shown":   len(shown),
				"entries": outEntries,
			}, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		if len(shown) == 0 {
			fmt.Println(tr("暂无历史记录。", "No history entries."))
			return 0
		}
		fmt.Println(tr(
			fmt.Sprintf("最近 %d 条历史记录（共 %d 条，正序）：", len(shown), len(filtered)),
			fmt.Sprintf("Latest %d history entries (%d total, oldest first):", len(shown), len(filtered)),
		))
		for _, e := range shown {
			fmt.Println(history.FormatSearchLine(e, history.SearchLineMax))
		}
		fmt.Println(tr(
			"提示：看某条结果/决策用 `curia history show <路径或worker名>`（默认跳过过程日志，加 --full 看原文）。",
			"Tip: view a record with `curia history show <path-or-worker>` (skips process log by default; add --full for raw text).",
		))
		return 0

	case "show":
		pa, err := parseFlexArgs(
			rest,
			map[string]bool{"full": true, "raw": true, "with-task": true},
			nil,
			nil,
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "history show: %v\n", err)
			return 2
		}
		if pa.bools["help"] || len(pa.pos) == 0 {
			fmt.Println("usage: curia history show <PATH|WORKER> [--with-task] [--full] [--raw]")
			if pa.bools["help"] {
				return 0
			}
			return 2
		}
		if len(pa.pos) > 1 {
			fmt.Fprintln(os.Stderr, "history show: unexpected extra positional arguments")
			return 2
		}
		res, err := store.Show(pa.pos[0], history.ShowOptions{
			Full:     pa.bools["full"],
			Raw:      pa.bools["raw"],
			WithTask: pa.bools["with-task"],
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		fmt.Print(res.Content)
		return 0

	case "reindex", "rebuild":
		pa, err := parseFlexArgs(
			rest,
			map[string]bool{"no-backup": true, "json": true},
			nil,
			nil,
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "history %s: %v\n", action, err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia history reindex [--no-backup] [--json]")
			return 0
		}
		res, err := store.Reindex(!pa.bools["no-backup"])
		if err != nil {
			fmt.Fprintf(os.Stderr, "curia history reindex: %v\n", err)
			return 1
		}
		if pa.bools["json"] {
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		months := make([]string, 0, len(res.Months))
		for m := range res.Months {
			months = append(months, m)
		}
		sort.Slice(months, func(i, j int) bool { return months[i] > months[j] })
		monthParts := make([]string, 0, len(months))
		for _, m := range months {
			monthParts = append(monthParts, fmt.Sprintf("%s:%d", m, res.Months[m]))
		}
		monthsDesc := "-"
		if len(monthParts) > 0 {
			monthsDesc = strings.Join(monthParts, ", ")
		}
		fmt.Println(tr(
			fmt.Sprintf("历史索引重建完成：共 %d 条（%d 个月：%s），顶层热窗 %d 条，顶层体积 %d B → %d B。",
				res.Total, len(res.Months), monthsDesc, res.HotCount, res.TopBytesBefore, res.TopBytesAfter),
			fmt.Sprintf("History reindex complete: %d entries (%d months: %s), top-level hot window %d entries, top-level size %d B -> %d B.",
				res.Total, len(res.Months), monthsDesc, res.HotCount, res.TopBytesBefore, res.TopBytesAfter),
		))
		if res.Recovered > 0 {
			fmt.Println(tr(
				fmt.Sprintf("从归档文件补录：%d 条。", res.Recovered),
				fmt.Sprintf("Recovered from archive files: %d.", res.Recovered),
			))
		}
		if res.Skipped > 0 {
			fmt.Println(tr(
				fmt.Sprintf("跳过非标准索引行：%d 条。", res.Skipped),
				fmt.Sprintf("Skipped non-standard index lines: %d.", res.Skipped),
			))
		}
		if res.Backup != nil && *res.Backup != "" {
			fmt.Println(tr(
				fmt.Sprintf("原索引已备份：%s", *res.Backup),
				fmt.Sprintf("Original index backed up to: %s", *res.Backup),
			))
		}
		return 0

	default:
		fmt.Fprintf(os.Stderr, "history: unknown action %q (expected search|tail|show|reindex)\n", action)
		return 2
	}
}
