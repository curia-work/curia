package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/memory"
)

func memoryEngineForCLI(home string) *memory.Engine {
	memDir := filepath.Join(home, "memory")
	return memory.NewEngineFromMemoryDir(memDir, 0.55)
}

func runMemory(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("usage: curia memory {search|doctor|brief|rebuild} ...")
		return 0
	}
	home := config.DefaultHome()
	cfg := config.Load(home)
	zh := cfg.IsZh()
	tr := func(z, e string) string {
		if zh {
			return z
		}
		return e
	}

	action := args[0]
	rest := args[1:]
	eng := memoryEngineForCLI(home)

	switch action {
	case "search":
		pa, err := parseFlexArgs(
			rest,
			map[string]bool{"v2": true, "json": true},
			map[string]bool{"project": true, "type": true, "limit": true},
			nil,
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "memory search: %v\n", err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia memory search [--v2] [--project P] [--type T] [--limit N] [--json] QUERY...")
			return 0
		}
		limit := 20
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
		qText := strings.TrimSpace(strings.Join(pa.pos, " "))
		proj := pa.values["project"]
		mtype := pa.values["type"]
		if qText == "" && proj == "" && mtype == "" {
			fmt.Fprintln(os.Stderr, "usage: curia memory search [--v2] [--project P] [--type T] [--limit N] [--json] QUERY...")
			return 2
		}
		effLimit := limit
		if effLimit == 0 {
			effLimit = 200
		}
		items := eng.Search(qText, proj, mtype, effLimit)
		if pa.bools["json"] {
			b, _ := json.MarshalIndent(map[string]any{
				"dir":     eng.MemoryDir,
				"engine":  "v2",
				"total":   len(items),
				"shown":   len(items),
				"matches": items,
				"items":   items,
			}, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		if len(items) == 0 {
			fmt.Println(tr("未找到匹配的记忆。", "No matching memory entries."))
			return 0
		}
		fmt.Println(tr(
			fmt.Sprintf("命中 %d 条记忆 [v2]（%s）：", len(items), eng.MemoryDir),
			fmt.Sprintf("%d memory matches [v2] (%s):", len(items), eng.MemoryDir),
		))
		for _, it := range items {
			scoreS := ""
			if it.Score > 0 {
				scoreS = fmt.Sprintf(" (score=%.2f)", it.Score)
			}
			tagsS := ""
			if len(it.Tags) > 0 {
				tagsS = fmt.Sprintf(" [%s]", strings.Join(it.Tags, ", "))
			}
			fmt.Printf("- [%s] %s — %s%s%s\n", it.Type, it.File, it.Title, tagsS, scoreS)
			if it.Excerpt != "" {
				fmt.Printf("  > %s\n", it.Excerpt)
			}
		}
		return 0

	case "doctor":
		pa, err := parseFlexArgs(rest, map[string]bool{"json": true}, nil, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "memory doctor: %v\n", err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia memory doctor [--json]")
			return 0
		}
		health := eng.InspectHealth()
		if pa.bools["json"] {
			b, _ := json.MarshalIndent(map[string]any{
				"dir":          eng.MemoryDir,
				"total":        health.Total,
				"indexed":      health.Indexed,
				"orphans":      health.Orphans,
				"broken_links": health.BrokenLinks,
				"duplicates":   health.Duplicates,
			}, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		fmt.Println(tr(
			fmt.Sprintf("记忆库健康检查（%s）：", eng.MemoryDir),
			fmt.Sprintf("Memory Health Check (%s):", eng.MemoryDir),
		))
		fmt.Println(tr(
			fmt.Sprintf("- 总条目：%d（已索引 %d / 孤儿 %d）", health.Total, health.Indexed, len(health.Orphans)),
			fmt.Sprintf("- Total entries: %d (indexed %d / orphans %d)", health.Total, health.Indexed, len(health.Orphans)),
		))
		fmt.Println(tr(
			fmt.Sprintf("- 断链数：%d", len(health.BrokenLinks)),
			fmt.Sprintf("- Broken links: %d", len(health.BrokenLinks)),
		))
		fmt.Println(tr(
			fmt.Sprintf("- 近似重复对：%d", len(health.Duplicates)),
			fmt.Sprintf("- Near-duplicate pairs: %d", len(health.Duplicates)),
		))
		if len(health.Orphans) > 0 {
			fmt.Println(tr("\n孤儿文件（未收录进 INDEX.md）：", "\nOrphan files (not listed in INDEX.md):"))
			for _, f := range health.Orphans {
				fmt.Printf("  - %s\n", f)
			}
		}
		if len(health.BrokenLinks) > 0 {
			fmt.Println(tr("\n断链详情：", "\nBroken links:"))
			for _, b := range health.BrokenLinks {
				fmt.Printf("  - %s -> %s (%s)\n", b.Source, b.Target, b.Kind)
			}
		}
		if len(health.Duplicates) > 0 {
			fmt.Println(tr("\n近似重复提醒：", "\nNear-duplicate candidates:"))
			for _, d := range health.Duplicates {
				fmt.Printf("  - %s <-> %s (similarity=%.2f)\n", d.Files[0], d.Files[1], d.Similarity)
			}
		}
		if len(health.Orphans) > 0 || len(health.BrokenLinks) > 0 {
			fmt.Println(tr(
				"\n建议执行 `curia memory rebuild --dry-run` 预览规范化索引修复。",
				"\nTip: run `curia memory rebuild --dry-run` to preview lossless index repair.",
			))
		}
		return 0

	case "brief":
		pa, err := parseFlexArgs(rest, map[string]bool{"json": true}, map[string]bool{"top-k": true}, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "memory brief: %v\n", err)
			return 2
		}
		if pa.bools["help"] || len(pa.pos) == 0 {
			fmt.Println("usage: curia memory brief PROJECT_DIR [PROMPT...] [--top-k N] [--json]")
			if pa.bools["help"] {
				return 0
			}
			return 2
		}
		topK := 5
		if pa.hasVal["top-k"] {
			n, err := strconv.Atoi(pa.values["top-k"])
			if err != nil || n < 0 {
				fmt.Fprintln(os.Stderr, tr(
					fmt.Sprintf("无效的 --top-k 参数：%s（需要 >= 0）", pa.values["top-k"]),
					fmt.Sprintf("invalid --top-k value: %s (expected >= 0)", pa.values["top-k"]),
				))
				return 1
			}
			topK = n
		}
		projDir := pa.pos[0]
		promptText := strings.TrimSpace(strings.Join(pa.pos[1:], " "))
		brief := eng.BuildProjectBrief(projDir, promptText, topK)
		if pa.bools["json"] {
			b, _ := json.MarshalIndent(brief, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		if brief.MarkdownBrief != "" {
			fmt.Println(brief.MarkdownBrief)
		} else {
			fmt.Println(tr(
				fmt.Sprintf("未找到与项目 %s 匹配的高信号记忆。", projDir),
				fmt.Sprintf("No high-signal memories matched project %s.", projDir),
			))
		}
		return 0

	case "rebuild":
		pa, err := parseFlexArgs(rest, map[string]bool{"dry-run": true, "no-backup": true, "json": true}, nil, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "memory rebuild: %v\n", err)
			return 2
		}
		if pa.bools["help"] {
			fmt.Println("usage: curia memory rebuild [--dry-run] [--no-backup] [--json]")
			return 0
		}
		res, err := eng.RebuildIndex(pa.bools["dry-run"], !pa.bools["no-backup"])
		if err != nil {
			fmt.Fprintf(os.Stderr, "curia memory rebuild: %v\n", err)
			return 1
		}
		if pa.bools["json"] {
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		mode := tr("已重建", "rebuilt")
		if res.DryRun {
			mode = tr("预览（--dry-run，未写入）", "dry-run (no files written)")
		}
		status := tr("无变更", "unchanged")
		if res.Changed {
			status = tr("有变更", "changed")
		}
		fmt.Println(tr(
			fmt.Sprintf("记忆索引%s（%s）：共索引 %d 条，收录孤儿 %d 条，清理断链 %d 条。", mode, status, res.TotalIndexed, len(res.AddedOrphans), len(res.RemovedBroken)),
			fmt.Sprintf("Memory index %s (%s): %d indexed, %d orphans adopted, %d broken links removed.", mode, status, res.TotalIndexed, len(res.AddedOrphans), len(res.RemovedBroken)),
		))
		fmt.Printf("- index: %s\n", res.IndexPath)
		if res.BackupPath != nil && *res.BackupPath != "" {
			fmt.Printf("- backup: %s\n", *res.BackupPath)
		}
		if res.DryRun && res.Changed && res.Rendered != "" {
			fmt.Println("\n" + strings.TrimRight(res.Rendered, "\n"))
		}
		return 0

	default:
		fmt.Fprintf(os.Stderr, "memory: unknown action %q (expected search|doctor|brief|rebuild)\n", action)
		return 2
	}
}
