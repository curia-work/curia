package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// MetricDelta captures the before/after comparison for a single numeric metric (lower is better).
type MetricDelta struct {
	Name        string  `json:"name"`
	Unit        string  `json:"unit"`
	Baseline    float64 `json:"baseline"`
	Current     float64 `json:"current"`
	Delta       float64 `json:"delta"`
	ChangePct   float64 `json:"change_pct"`
	SpeedupX    float64 `json:"speedup_x,omitempty"`
	Improvement bool    `json:"improvement"`
}

// ComparisonReport summarizes all comparable metrics against a baseline report JSON.
type ComparisonReport struct {
	BaselinePath   string        `json:"baseline_path"`
	BaselineSchema string        `json:"baseline_schema"`
	Items          []MetricDelta `json:"items"`
}

// CompareWithBaseline loads a legacy `curia.bench.v1` (scripts/bench-arch.sh) or `curia.bench.v2`
// (cmd/curia-bench) baseline JSON and computes deltas and speedup factors against current.
func CompareWithBaseline(baselinePath string, current *BenchReport) (*ComparisonReport, error) {
	raw, err := os.ReadFile(baselinePath)
	if err != nil {
		return nil, fmt.Errorf("read baseline %s: %w", baselinePath, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse baseline %s: %w", baselinePath, err)
	}
	schema, _ := doc["schema_version"].(string)
	if schema == "" {
		schema = "unknown"
	}
	metricsMap, _ := doc["metrics"].(map[string]any)
	if metricsMap == nil {
		return nil, fmt.Errorf("baseline %s missing top-level 'metrics' object", baselinePath)
	}

	comp := &ComparisonReport{
		BaselinePath:   baselinePath,
		BaselineSchema: schema,
	}

	addLatency := func(label, jsonKey string, cur LatencySummary) {
		sub, ok := metricsMap[jsonKey].(map[string]any)
		if !ok {
			return
		}
		if baseP50, ok := numField(sub, "p50_ms"); ok && baseP50 > 0 && cur.Samples > 0 {
			comp.Items = append(comp.Items, buildDelta(label+" (p50)", "ms", baseP50, cur.P50Ms))
		}
		if baseP95, ok := numField(sub, "p95_ms"); ok && baseP95 > 0 && cur.Samples > 0 {
			comp.Items = append(comp.Items, buildDelta(label+" (p95)", "ms", baseP95, cur.P95Ms))
		}
	}

	addLatency("CLI --help", "cli_cold_start_help_ms", current.Metrics.CLIHelpMs)
	addLatency("CLI status", "cli_cold_start_status_ms", current.Metrics.CLIStatusMs)
	addLatency("CLI statusline (cold)", "statusline_cold_ms", current.Metrics.StatuslineColdMs)
	addLatency("CLI statusline (warm)", "statusline_warm_ms", current.Metrics.StatuslineWarmMs)
	addLatency("CLI queue list", "cli_cold_start_queue_list_ms", current.Metrics.CLIQueueListMs)
	addLatency("CLI history search", "cli_cold_start_history_search_ms", current.Metrics.CLIHistorySearchMs)
	addLatency("CLI memory search", "cli_cold_start_memory_search_ms", current.Metrics.CLIMemorySearchMs)
	addLatency("HTTP concurrent", "http_concurrent_ms", current.Metrics.HTTPConcurrentMs)
	addLatency("WS concurrent", "ws_concurrent_ms", current.Metrics.WSConcurrentMs)
	if current.Metrics.WSPtyEchoMs != nil {
		addLatency("WS /ws/pty echo", "ws_pty_echo_ms", *current.Metrics.WSPtyEchoMs)
	}

	if idleMap, ok := metricsMap["daemon_idle"].(map[string]any); ok {
		if baseRSS, ok := numField(idleMap, "rss_mean_mib"); ok && baseRSS > 0 && current.Metrics.DaemonIdle.RSSMeanMiB > 0 {
			comp.Items = append(comp.Items, buildDelta("Daemon idle RSS (mean)", "MiB", baseRSS, current.Metrics.DaemonIdle.RSSMeanMiB))
		}
		if basePeak, ok := numField(idleMap, "rss_peak_mib"); ok && basePeak > 0 && current.Metrics.DaemonIdle.RSSPeakMiB > 0 {
			comp.Items = append(comp.Items, buildDelta("Daemon idle RSS (peak)", "MiB", basePeak, current.Metrics.DaemonIdle.RSSPeakMiB))
		}
		if baseCPU, ok := numField(idleMap, "total_cpu_pct"); ok {
			comp.Items = append(comp.Items, buildDelta("Daemon idle CPU", "%", baseCPU, current.Metrics.DaemonIdle.TotalCPUPct))
		}
	}

	if binMap, ok := doc["binary"].(map[string]any); ok {
		if baseMiB, ok := numField(binMap, "mib"); ok && baseMiB > 0 && current.Binary.MiB > 0 {
			comp.Items = append(comp.Items, buildDelta("Static binary size", "MiB", baseMiB, current.Binary.MiB))
		}
	}

	return comp, nil
}

func buildDelta(name, unit string, base, cur float64) MetricDelta {
	delta := round3(cur - base)
	var changePct float64
	if base != 0 {
		changePct = round2(((cur - base) / base) * 100.0)
	}
	var speedup float64
	if cur > 0 && base > 0 {
		speedup = round2(base / cur)
	}
	return MetricDelta{
		Name:        name,
		Unit:        unit,
		Baseline:    round3(base),
		Current:     round3(cur),
		Delta:       delta,
		ChangePct:   changePct,
		SpeedupX:    speedup,
		Improvement: cur <= base,
	}
}

func numField(m map[string]any, key string) (float64, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// RenderMarkdown formats a BenchReport (including optional baseline comparison) as Markdown.
func RenderMarkdown(r *BenchReport) string {
	var sb strings.Builder
	sb.WriteString("# Curia Pure-Go Performance Benchmark Report\n\n")
	fmt.Fprintf(&sb, "- **Schema**: `%s` | **Timestamp**: `%s`\n", r.SchemaVersion, r.TimestampUTC)
	fmt.Fprintf(&sb, "- **Environment**: `%s/%s`, `%s`, %d CPU cores", r.Environment.OS, r.Environment.Arch, r.Environment.GoVersion, r.Environment.CPUCores)
	if r.Environment.CPUModel != "" {
		fmt.Fprintf(&sb, " (%s)", r.Environment.CPUModel)
	}
	sb.WriteString("\n")
	fmt.Fprintf(&sb, "- **Binary**: `%s` — **%.2f MiB** (%d bytes", r.Binary.Path, r.Binary.MiB, r.Binary.Bytes)
	if r.Binary.StaticHint != "" {
		fmt.Fprintf(&sb, ", %s", r.Binary.StaticHint)
	}
	sb.WriteString(")\n\n")

	sb.WriteString("## 1. CLI Cold-Start Latency (ms)\n\n")
	sb.WriteString("| Command | Samples | Min (ms) | p50 (ms) | p95 (ms) | Mean (ms) | Max (ms) |\n")
	sb.WriteString("|---|---:|---:|---:|---:|---:|---:|\n")
	writeLatRow := func(name string, s LatencySummary) {
		fmt.Fprintf(&sb, "| %s | %d | %.2f | **%.2f** | **%.2f** | %.2f | %.2f |\n",
			name, s.Samples, s.MinMs, s.P50Ms, s.P95Ms, s.MeanMs, s.MaxMs)
	}
	writeLatRow("`curia --help`", r.Metrics.CLIHelpMs)
	writeLatRow("`curia status`", r.Metrics.CLIStatusMs)
	writeLatRow("`curia statusline` (cold)", r.Metrics.StatuslineColdMs)
	writeLatRow("`curia statusline` (warm)", r.Metrics.StatuslineWarmMs)
	writeLatRow("`curia queue list`", r.Metrics.CLIQueueListMs)
	writeLatRow("`curia history search`", r.Metrics.CLIHistorySearchMs)
	writeLatRow("`curia memory search`", r.Metrics.CLIMemorySearchMs)
	sb.WriteString("\n")

	sb.WriteString("## 2. Go Daemon Idle Footprint & Concurrent HTTP / WebSocket Latency\n\n")
	sb.WriteString("| Metric | Value |\n")
	sb.WriteString("|---|---|\n")
	fmt.Fprintf(&sb, "| Daemon Idle Window | %.2fs |\n", r.Metrics.DaemonIdle.WindowSec)
	fmt.Fprintf(&sb, "| Daemon Idle RSS (mean / peak) | **%.2f MiB** / %.2f MiB |\n", r.Metrics.DaemonIdle.RSSMeanMiB, r.Metrics.DaemonIdle.RSSPeakMiB)
	fmt.Fprintf(&sb, "| Daemon Idle CPU%% (self / children / total) | %.3f%% / %.3f%% / **%.3f%%** |\n",
		r.Metrics.DaemonIdle.DaemonCPUPct, r.Metrics.DaemonIdle.ChildrenCPUPct, r.Metrics.DaemonIdle.TotalCPUPct)
	fmt.Fprintf(&sb, "| Concurrent HTTP (`c=%d`, `n=%d`) | p50 **%.2f ms** / p95 **%.2f ms** (%.1f req/s, %d errors) |\n",
		r.Config.HTTPConcurrency, r.Metrics.HTTPConcurrentMs.Samples,
		r.Metrics.HTTPConcurrentMs.P50Ms, r.Metrics.HTTPConcurrentMs.P95Ms, r.Metrics.HTTPConcurrentMs.RPS, r.Metrics.HTTPConcurrentMs.Errors)
	fmt.Fprintf(&sb, "| Concurrent WS `/ws/events` (`c=%d`, `n=%d`) | p50 **%.2f ms** / p95 **%.2f ms** (%.1f conn/s, %d errors) |\n",
		r.Config.WSConcurrency, r.Metrics.WSConcurrentMs.Samples,
		r.Metrics.WSConcurrentMs.P50Ms, r.Metrics.WSConcurrentMs.P95Ms, r.Metrics.WSConcurrentMs.RPS, r.Metrics.WSConcurrentMs.Errors)
	if r.Metrics.WSPtyEchoMs != nil && r.Metrics.WSPtyEchoMs.Samples > 0 {
		fmt.Fprintf(&sb, "| WS `/ws/pty` Keystroke Echo (`n=%d`) | p50 **%.2f ms** / p95 **%.2f ms** |\n",
			r.Metrics.WSPtyEchoMs.Samples, r.Metrics.WSPtyEchoMs.P50Ms, r.Metrics.WSPtyEchoMs.P95Ms)
	}
	sb.WriteString("\n")

	if r.Comparison != nil && len(r.Comparison.Items) > 0 {
		fmt.Fprintf(&sb, "## 3. Baseline Comparison vs `%s` (`%s`)\n\n", r.Comparison.BaselinePath, r.Comparison.BaselineSchema)
		sb.WriteString("| Metric | Baseline | Current (Go) | Change | Factor |\n")
		sb.WriteString("|---|---:|---:|---:|---:|\n")
		for _, it := range r.Comparison.Items {
			factorStr := "-"
			if it.SpeedupX > 0 {
				factorStr = fmt.Sprintf("%.2fx", it.SpeedupX)
			}
			fmt.Fprintf(&sb, "| %s | %.2f %s | **%.2f %s** | %+.1f%% | **%s** |\n",
				it.Name, it.Baseline, it.Unit, it.Current, it.Unit, it.ChangePct, factorStr)
		}
		sb.WriteString("\n")
	}

	return sb.String()
}
