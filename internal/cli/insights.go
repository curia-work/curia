package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/insights"
)

func formatInsightsFloat(v float64) string {
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

func runInsights(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"json": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "insights: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia insights [--json]")
		return 0
	}
	if len(pa.pos) > 0 {
		fmt.Fprintf(os.Stderr, "insights: unexpected arguments: %s\n", strings.Join(pa.pos, " "))
		return 2
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	tr := cfg.Tr

	analyzer := insights.NewAnalyzer(home)
	data, err := analyzer.Analyze(true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "curia insights: %v\n", err)
		return 1
	}

	if pa.bools["json"] {
		b, _ := json.MarshalIndent(data, "", "  ")
		fmt.Println(string(b))
		return 0
	}

	prof := data.Profile
	act := data.Activity
	recs := data.Recommendations

	fmt.Println(tr(
		fmt.Sprintf("用户沟通画像与注意力洞察（%s）", data.GeneratedAt),
		fmt.Sprintf("User Communication & Attention Insights (%s)", data.GeneratedAt),
	))
	fmt.Println(tr(
		fmt.Sprintf("- 沟通简洁度：%s（平均 %s 字/条）", prof.BrevityLevel, formatInsightsFloat(prof.AvgPromptChars)),
		fmt.Sprintf("- Brevity: %s (avg %s chars/prompt)", prof.BrevityLevel, formatInsightsFloat(prof.AvgPromptChars)),
	))
	fmt.Println(tr(
		fmt.Sprintf("- 决策偏好：自动决策/委托率 %.0f%% · 推荐方案采纳率 %.0f%%", prof.AutoDecideRate*100, prof.RecommendAdoptRate*100),
		fmt.Sprintf("- Decision style: auto-decide %.0f%%, recommend-adopt %.0f%%", prof.AutoDecideRate*100, prof.RecommendAdoptRate*100),
	))
	fmt.Println(tr(
		fmt.Sprintf("- 注意力杠杆：%sx（总任务 %d · 自主 %.0f%% / 讨论 %.0f%%）",
			formatInsightsFloat(act.AttentionLeverage), act.TotalTasks, act.AutonomousRatio*100, act.DiscussRatio*100),
		fmt.Sprintf("- Attention leverage: %sx (%d tasks · %.0f%% autonomous / %.0f%% discuss)",
			formatInsightsFloat(act.AttentionLeverage), act.TotalTasks, act.AutonomousRatio*100, act.DiscussRatio*100),
	))

	if len(prof.CodeSwitchingTerms) > 0 {
		lim := len(prof.CodeSwitchingTerms)
		if lim > 8 {
			lim = 8
		}
		terms := strings.Join(prof.CodeSwitchingTerms[:lim], ", ")
		fmt.Println(tr(
			fmt.Sprintf("- 高频技术术语：%s", terms),
			fmt.Sprintf("- Code-switching terms: %s", terms),
		))
	}
	if len(act.TopProjects) > 0 {
		lim := len(act.TopProjects)
		if lim > 5 {
			lim = 5
		}
		parts := make([]string, lim)
		for i := 0; i < lim; i++ {
			parts[i] = fmt.Sprintf("%s(%d)", act.TopProjects[i].Project, act.TopProjects[i].Count)
		}
		topP := strings.Join(parts, ", ")
		fmt.Println(tr(
			fmt.Sprintf("- 主要项目：%s", topP),
			fmt.Sprintf("- Top projects: %s", topP),
		))
	}
	if len(act.PeakHours) > 0 {
		parts := make([]string, len(act.PeakHours))
		for i, h := range act.PeakHours {
			parts[i] = fmt.Sprintf("%02d:00(%d)", h.Hour, h.Count)
		}
		peaks := strings.Join(parts, ", ")
		fmt.Println(tr(
			fmt.Sprintf("- 活跃高峰：%s", peaks),
			fmt.Sprintf("- Peak hours: %s", peaks),
		))
	}
	if len(prof.PreferredStyle) > 0 {
		fmt.Println(tr("\n偏好风格：", "\nPreferred style:"))
		lim := len(prof.PreferredStyle)
		if lim > 4 {
			lim = 4
		}
		for _, item := range prof.PreferredStyle[:lim] {
			fmt.Printf("  - %s\n", item)
		}
	}
	if len(prof.AntiPatterns) > 0 {
		fmt.Println(tr("\n硬禁区 / 避免事项：", "\nAnti-patterns:"))
		lim := len(prof.AntiPatterns)
		if lim > 4 {
			lim = 4
		}
		for _, item := range prof.AntiPatterns[:lim] {
			fmt.Printf("  - %s\n", item)
		}
	}
	if len(recs) > 0 {
		fmt.Println(tr("\n优化建议：", "\nRecommendations:"))
		lim := len(recs)
		if lim > 5 {
			lim = 5
		}
		for _, rec := range recs[:lim] {
			fmt.Printf("  - %s\n", rec)
		}
	}
	fmt.Println(tr(
		fmt.Sprintf("\n完整报告：%s", data.ReportPath),
		fmt.Sprintf("\nFull report: %s", data.ReportPath),
	))
	fmt.Println(tr(
		fmt.Sprintf("画像 JSON：%s", analyzer.ProfilePath()),
		fmt.Sprintf("Profile JSON: %s", analyzer.ProfilePath()),
	))
	return 0
}
