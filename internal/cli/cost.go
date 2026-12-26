package cli

import (
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/usage"
)

// runCost executes `curia cost [NAME] [--today] [--since WHEN] [--until WHEN]` natively in pure Go,
// directly reusing internal/usage as the single source of truth for transcript parsing and pricing.
func runCost(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"today": true},
		map[string]bool{"since": true, "until": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cost: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia cost [NAME] [--today] [--since WHEN] [--until WHEN]")
		return 0
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	nowT := time.Now()

	var sinceT, untilT *time.Time
	if pa.bools["today"] {
		t := time.Date(nowT.Year(), nowT.Month(), nowT.Day(), 0, 0, 0, 0, nowT.Location())
		sinceT = &t
	} else if pa.hasVal["since"] {
		t, err := hooks.ParseMoment(pa.values["since"], nowT)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		sinceT = &t
	}
	if pa.hasVal["until"] {
		t, err := hooks.ParseMoment(pa.values["until"], nowT)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		untilT = &t
	}

	customPrices := usage.CustomPricesFromRaw(cfg.Raw)
	sessions := usage.ManagedOwnerSessions(home, cfg.SecretaryName, cfg.SecretaryAgent)
	collector := usage.NewCollector()
	byOwner := collector.CollectUsageByOwner(usage.OwnerUsageOptions{
		Home:         home,
		Sessions:     sessions,
		Since:        sinceT,
		Until:        untilT,
		CustomPrices: customPrices,
	})

	if len(pa.pos) > 0 {
		target := registry.New(home).Resolve(pa.pos[0])
		filtered := make(map[string]map[string][usage.UsageParts]int64)
		if per, ok := byOwner[target]; ok {
			filtered[target] = per
		}
		byOwner = filtered
	}

	var span string
	switch {
	case pa.bools["today"]:
		span = cfg.Tr("今天", "today")
	case sinceT != nil && untilT != nil:
		span = fmt.Sprintf("%s – %s", sinceT.Format("01-02 15:04"), untilT.Format("01-02 15:04"))
	case sinceT != nil:
		span = cfg.Tr(fmt.Sprintf("%s 起", sinceT.Format("01-02 15:04")), fmt.Sprintf("since %s", sinceT.Format("01-02 15:04")))
	case untilT != nil:
		span = cfg.Tr(fmt.Sprintf("截至 %s", untilT.Format("01-02 15:04")), fmt.Sprintf("until %s", untilT.Format("01-02 15:04")))
	default:
		span = cfg.Tr("全部", "all time")
	}

	if len(byOwner) == 0 {
		fmt.Println(cfg.Tr(fmt.Sprintf("%s：没有花费记录。", span), fmt.Sprintf("%s: nothing spent.", span)))
		return 0
	}

	var head []string
	if cfg.IsZh() {
		head = []string{"worker", "模型", "输入", "缓存写5m", "缓存写1h", "缓存读", "命中率", "输出", "USD"}
	} else {
		head = []string{"worker", "model", "input", "write 5m", "write 1h", "read", "cache", "output", "USD"}
	}

	type ownerEntry struct {
		total float64
		owner string
		per   map[string][usage.UsageParts]int64
	}
	owners := make([]ownerEntry, 0, len(byOwner))
	for owner, per := range byOwner {
		var tot float64
		for msKey, v := range per {
			model, speed, _ := strings.Cut(msKey, "|")
			if speed == "" {
				speed = "standard"
			}
			if usd, ok := usage.CostOf(v, model, speed, customPrices); ok {
				tot += usd
			}
		}
		owners = append(owners, ownerEntry{total: tot, owner: owner, per: per})
	}
	sort.Slice(owners, func(i, j int) bool {
		if owners[i].total != owners[j].total {
			return owners[i].total > owners[j].total
		}
		return owners[i].owner < owners[j].owner
	})

	rows := [][]string{head}
	var grand float64
	var totParts [usage.UsageParts]int64
	unpriced := make(map[string]bool)

	for _, oe := range owners {
		type modelRow struct {
			key   string
			parts [usage.UsageParts]int64
			sum   int64
		}
		mrows := make([]modelRow, 0, len(oe.per))
		for k, v := range oe.per {
			mrows = append(mrows, modelRow{key: k, parts: v, sum: v[0] + v[1] + v[2] + v[3] + v[4]})
		}
		sort.Slice(mrows, func(i, j int) bool {
			if mrows[i].sum != mrows[j].sum {
				return mrows[i].sum > mrows[j].sum
			}
			return mrows[i].key < mrows[j].key
		})

		var ownerParts [usage.UsageParts]int64
		for i, mr := range mrows {
			model, speed, _ := strings.Cut(mr.key, "|")
			if speed == "" {
				speed = "standard"
			}
			usd, priced := usage.CostOf(mr.parts, model, speed, customPrices)
			if !priced {
				unpriced[model] = true
			}
			for p := 0; p < usage.UsageParts; p++ {
				ownerParts[p] += mr.parts[p]
				totParts[p] += mr.parts[p]
			}
			ownerCol := ""
			if i == 0 {
				ownerCol = oe.owner
			}
			modelDisp := hooks.ShortModel(model)
			if speed == "fast" {
				modelDisp += " fast"
			}
			usdStr := cfg.Tr("未计价", "unpriced")
			if priced {
				usdStr = hooks.Money(usd)
			}
			rows = append(rows, []string{
				ownerCol,
				modelDisp,
				hooks.ShortCount(mr.parts[0]),
				hooks.ShortCount(mr.parts[1]),
				hooks.ShortCount(mr.parts[2]),
				hooks.ShortCount(mr.parts[3]),
				hooks.CacheHitWord(mr.parts[0], mr.parts[1]+mr.parts[2], mr.parts[3]),
				hooks.ShortCount(mr.parts[4]),
				usdStr,
			})
		}
		if len(mrows) > 1 {
			rows = append(rows, []string{
				"",
				cfg.Tr("小计", "subtotal"),
				"", "", "", "",
				hooks.CacheHitWord(ownerParts[0], ownerParts[1]+ownerParts[2], ownerParts[3]),
				"",
				hooks.Money(oe.total),
			})
		}
		grand += oe.total
	}

	rows = append(rows, []string{
		cfg.Tr("合计", "total"),
		"",
		hooks.ShortCount(totParts[0]),
		hooks.ShortCount(totParts[1]),
		hooks.ShortCount(totParts[2]),
		hooks.ShortCount(totParts[3]),
		hooks.CacheHitWord(totParts[0], totParts[1]+totParts[2], totParts[3]),
		hooks.ShortCount(totParts[4]),
		hooks.Money(grand),
	})

	fmt.Println(cfg.Tr(
		fmt.Sprintf("花费（%s，按官方单价折算，不含未计价的模型）：", span),
		fmt.Sprintf("Spend (%s, at list prices, unpriced models left out):", span),
	))
	fmt.Print(formatCostTable(rows))

	if agyInUse(home, cfg) {
		if q := formatAgyQuotaLine(usage.ReadAgyQuota(home, "", nowT, 0)); q != "" {
			fmt.Println(cfg.Tr(fmt.Sprintf("agy 周额度剩余：%s", q), fmt.Sprintf("agy weekly quota remaining: %s", q)))
		}
	}

	if len(unpriced) > 0 {
		list := make([]string, 0, len(unpriced))
		for m := range unpriced {
			list = append(list, m)
		}
		sort.Strings(list)
		fmt.Println(cfg.Tr(
			"未计价（单价表里没有，不算进合计；可在 config.json 的 prices 里补）：",
			"Unpriced (not in the price table, left out of the total; add them under prices in config.json): ",
		) + strings.Join(list, ", "))
	}
	return 0
}

func agyInUse(home string, cfg *config.Config) bool {
	if strings.EqualFold(cfg.SecretaryAgent, "agy") {
		return true
	}
	reg, err := registry.New(home).Read()
	if err != nil {
		return false
	}
	for _, w := range reg.Workers {
		if strings.EqualFold(w.String("agent"), "agy") {
			return true
		}
	}
	return false
}

func formatAgyQuotaLine(pq *usage.PlatformQuota) string {
	if pq == nil || len(pq.Buckets) == 0 {
		return ""
	}
	parts := make([]string, 0, len(pq.Buckets))
	for _, b := range pq.Buckets {
		pct := int(math.Round(b.RemainingPct))
		prefix := ""
		if len(pq.Buckets) > 1 && b.Label != "" {
			prefix = b.Label + " "
		}
		seg := fmt.Sprintf("%s%d%%", prefix, pct)
		if b.ResetInSeconds > 0 {
			seg += fmt.Sprintf(" (%s)", formatResetSecs(b.ResetInSeconds))
		}
		parts = append(parts, seg)
	}
	return strings.Join(parts, " / ")
}

func formatResetSecs(secs int64) string {
	days := secs / 86400
	rem := secs % 86400
	hours := rem / 3600
	mins := (rem % 3600) / 60
	if days > 0 {
		return fmt.Sprintf("%dd%dh", days, hours)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh%dm", hours, mins)
	}
	return fmt.Sprintf("%dm", mins)
}

func costDispWidth(s string) int {
	w := 0
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
			continue
		}
		if (r >= 0x1100 && r <= 0x115F) ||
			(r >= 0x2E80 && r <= 0x303E) ||
			(r >= 0x3040 && r <= 0xA4CF) ||
			(r >= 0xAC00 && r <= 0xD7A3) ||
			(r >= 0xF900 && r <= 0xFAFF) ||
			(r >= 0xFE30 && r <= 0xFE6F) ||
			(r >= 0xFF00 && r <= 0xFF60) ||
			(r >= 0xFFE0 && r <= 0xFFE6) {
			w += 2
		} else {
			w++
		}
	}
	return w
}

func formatCostTable(rows [][]string) string {
	if len(rows) == 0 {
		return ""
	}
	cols := len(rows[0])
	widths := make([]int, cols)
	for _, row := range rows {
		for c := 0; c < len(row) && c < cols; c++ {
			if w := costDispWidth(row[c]); w > widths[c] {
				widths[c] = w
			}
		}
	}
	var b strings.Builder
	for _, row := range rows {
		for c := 0; c < cols; c++ {
			val := ""
			if c < len(row) {
				val = row[c]
			}
			if c == cols-1 {
				b.WriteString(val)
			} else {
				pad := widths[c] - costDispWidth(val)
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
