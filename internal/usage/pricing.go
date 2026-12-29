package usage

import (
	"encoding/json"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// UsageParts is the 5-tuple order: [input, cache_w5m, cache_w1h, cache_read, output].
const UsageParts = 5

// Prices maps model prefixes to USD per 1M tokens: [input, cache_w5m, cache_w1h, cache_read, output].
var Prices = map[string][UsageParts]float64{
	"claude-fable-5-1":     {10, 12.5, 20, 0.25, 50},
	"claude-mythos-5-1":    {10, 12.5, 20, 0.25, 50},
	"claude-fable-5":       {10, 12.5, 20, 1, 50},
	"claude-mythos-5":      {10, 12.5, 20, 1, 50},
	"claude-opus-5-5":      {4, 5, 8, 0.20, 20},
	"claude-opus-5-5 fast": {8, 10, 16, 0.40, 40},
	"claude-opus-5":        {5, 6.25, 10, 0.50, 25},
	"claude-opus-5 fast":   {10, 12.5, 20, 1, 50},
	"claude-opus-4-8":      {5, 6.25, 10, 0.50, 25},
	"claude-opus-4-8 fast": {10, 12.5, 20, 1, 50},
	"claude-opus-4-7":      {5, 6.25, 10, 0.50, 25},
	"claude-opus-4-6":      {5, 6.25, 10, 0.50, 25},
	"claude-opus-4-5":      {5, 6.25, 10, 0.50, 25},
	"claude-opus-4-1":      {15, 18.75, 30, 1.50, 75},
	"claude-opus-4":        {15, 18.75, 30, 1.50, 75},
	"claude-sonnet-5-5":    {2, 2.5, 4, 0.10, 10},
	"claude-sonnet-5":      {2, 2.5, 4, 0.20, 10},
	"claude-sonnet-4-6":    {3, 3.75, 6, 0.30, 15},
	"claude-sonnet-4-5":    {3, 3.75, 6, 0.30, 15},
	"claude-sonnet-4":      {3, 3.75, 6, 0.30, 15},
	"claude-haiku-5-5":     {0.10, 0.125, 0.20, 0.01, 0.50},
	"claude-haiku-4-5":     {1, 1.25, 2, 0.10, 5},
	"gemini-4-neon":        {3.00, 3.00, 3.00, 0.15, 15.00},
	"gemini-4-hydrogen":    {1.50, 1.50, 1.50, 0.075, 7.50},
	"gemini-4-carbon":      {0.50, 0.50, 0.50, 0.025, 3.00},
	"gemini-4-argon":       {0.30, 0.30, 0.30, 0.015, 2.50},
}

type modelWindow struct {
	prefix string
	window int64
}

var modelContextWindows = []modelWindow{
	{"gemini-4", 1_000_000},
	{"gemini-3", 1_000_000},
	{"gemini-2.5", 1_000_000},
	{"gemini-2", 1_000_000},
	{"gemini-pro-orchestrator", 1_000_000},
	{"gemini neon", 1_000_000},
	{"gemini carbon", 1_000_000},
	{"gemini hydrogen", 1_000_000},
	{"gemini helium", 1_000_000},
	{"gemini argon", 1_000_000},
	{"orchestrator", 1_000_000},
	{"claude-opus", 200_000},
	{"claude-sonnet", 200_000},
	{"claude-haiku", 200_000},
	{"claude-fable", 200_000},
	{"claude-mythos", 200_000},
	{"claude opus", 200_000},
	{"claude sonnet", 200_000},
	{"claude haiku", 200_000},
	{"gpt-4.1", 1_047_576},
	{"gpt-4o", 128_000},
	{"gpt-5.4", 272_000},
	{"gpt-5.3-codex", 272_000},
	{"gpt-5.2-codex", 272_000},
	{"gpt-5.1-codex", 272_000},
	{"gpt-5-codex", 272_000},
	{"gpt-5.6-sol", 272_000},
	{"gpt-6", 272_000},
	{"gpt-5", 400_000},
	{"o4-mini", 200_000},
	{"o3", 200_000},
	{"o1", 200_000},
	{"deepseek", 128_000},
	{"kimi", 256_000},
	{"glm", 128_000},
	{"qwen", 128_000},
}

var claudeAliases = map[string]bool{
	"opus":   true,
	"sonnet": true,
	"haiku":  true,
	"fable":  true,
	"mythos": true,
}

var (
	explicitCtxWindowRe = regexp.MustCompile(`(?i)(?:\[|\bcontext=)(\d+(?:\.\d+)?)\s*([km])(?:\]|,|[\s)]|$)`)
	bracketSuffixRe     = regexp.MustCompile(`(?i)\[[^\]]+\]$`)
)

// SafeInt safely converts an arbitrary JSON value to int64 without panicking.
func SafeInt(val any) int64 {
	switch v := val.(type) {
	case nil, bool:
		return 0
	case int:
		return int64(v)
	case int64:
		return v
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0
		}
		return int64(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f)
		}
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f)
		}
	}
	return 0
}

// CalcCacheHitPct returns cache hit rate percentage (0.0..100.0, rounded to 1 decimal),
// or nil when prompt tokens == 0.
func CalcCacheHitPct(inp, cacheCreation, cacheRead int64) *float64 {
	denom := inp + cacheCreation + cacheRead
	if denom <= 0 {
		return nil
	}
	rate := float64(cacheRead) / float64(denom)
	if rate < 0 {
		rate = 0
	}
	if rate > 1 {
		rate = 1
	}
	v := math.RoundToEven(rate*100.0*10.0) / 10.0
	return &v
}

// CalcContextPct returns context usage percentage (0.0..100.0, rounded to 1 decimal),
// or nil if contextTokens or contextWindow is unknown/non-positive.
func CalcContextPct(contextTokens, contextWindow *int64) *float64 {
	if contextTokens == nil || *contextTokens <= 0 || contextWindow == nil || *contextWindow <= 0 {
		return nil
	}
	pct := (float64(*contextTokens) / float64(*contextWindow)) * 100.0
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	v := math.RoundToEven(pct*10.0) / 10.0
	return &v
}

func readClaudeSettingsWindow(settingsPath, model string) (int64, bool) {
	if settingsPath == "" {
		return 0, false
	}
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		return 0, false
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil {
		return 0, false
	}
	ms, ok := data["modelSettings"].(map[string]any)
	if !ok {
		return 0, false
	}
	clean := strings.TrimSpace(bracketSuffixRe.ReplaceAllString(strings.TrimSpace(model), ""))
	if clean == "" {
		return 0, false
	}
	for _, cand := range []string{clean, strings.ToLower(clean)} {
		entry, ok := ms[cand].(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"autoCompactWindow", "contextWindow"} {
			if w, ok := entry[key].(float64); ok && !math.IsNaN(w) && !math.IsInf(w, 0) && w > 0 {
				return int64(w), true
			}
		}
	}
	return 0, false
}

var agy512kModelPrefixes = []string{
	"gemini-4",
	"gemini-3",
	"gemini-2.5",
	"gemini-2",
	"gemini-pro-orchestrator",
	"gemini neon",
	"gemini carbon",
	"gemini hydrogen",
	"gemini helium",
	"gemini argon",
	"orchestrator",
}

func isAgy512kGeminiModel(baseModel string) bool {
	for _, p := range agy512kModelPrefixes {
		if baseModel == p || strings.HasPrefix(baseModel, p) || strings.Contains(baseModel, p) {
			return true
		}
	}
	return false
}

// ResolveContextWindow resolves the context window size (tokens) for a model/engine,
// returning nil when genuinely unknown.
func ResolveContextWindow(model, engine string, reportedWindow *int64, claudeSettingsPath string, observedContextTokens int64) *int64 {
	if reportedWindow != nil && *reportedWindow > 0 {
		v := *reportedWindow
		return &v
	}

	rawModel := strings.TrimSpace(model)
	lowModel := strings.ToLower(rawModel)
	eng := strings.ToLower(strings.TrimSpace(engine))

	// 1. Explicit annotation in model name (e.g. `opus[1m]`, `gemini-4-neon[context=1m]`)
	if rawModel != "" {
		if m := explicitCtxWindowRe.FindStringSubmatch(rawModel); m != nil {
			if num, err := strconv.ParseFloat(m[1], 64); err == nil {
				mult := 1_000.0
				if strings.ToLower(m[2]) == "m" {
					mult = 1_000_000.0
				}
				val := int64(math.RoundToEven(num * mult))
				if val > 0 {
					return &val
				}
			}
		}
	}

	// 2. Claude Code per-model autoCompactWindow override in settings.json
	if eng == "claude" && claudeSettingsPath != "" {
		if sw, ok := readClaudeSettingsWindow(claudeSettingsPath, rawModel); ok {
			return &sw
		}
	}

	// 3. Known model table (longest prefix match)
	if lowModel != "" && lowModel != "default" {
		baseModel := strings.TrimSpace(bracketSuffixRe.ReplaceAllString(lowModel, ""))
		if claudeAliases[baseModel] {
			win := int64(200_000)
			if observedContextTokens > 200_000 {
				win = 1_000_000
			}
			return &win
		}
		bestLen := -1
		var bestWin int64
		for _, mw := range modelContextWindows {
			if baseModel == mw.prefix || strings.HasPrefix(baseModel, mw.prefix) || strings.Contains(baseModel, mw.prefix) {
				if len(mw.prefix) > bestLen {
					bestLen = len(mw.prefix)
					bestWin = mw.window
				}
			}
		}
		if bestLen >= 0 {
			if eng == "agy" && bestWin == 1_000_000 && isAgy512kGeminiModel(baseModel) {
				bestWin = 512_000
				if observedContextTokens > 512_000 {
					bestWin = 1_000_000
				}
			} else if bestWin == 200_000 && observedContextTokens > 200_000 && strings.Contains(baseModel, "claude") {
				bestWin = 1_000_000
			}
			return &bestWin
		}
	}

	// 4. Engine defaults when model is empty / "default"
	switch eng {
	case "agy":
		v := int64(512_000)
		if observedContextTokens > 512_000 {
			v = 1_000_000
		}
		return &v
	case "claude":
		v := int64(200_000)
		if observedContextTokens > 200_000 {
			v = 1_000_000
		}
		return &v
	case "codex":
		v := int64(272_000)
		return &v
	}
	return nil
}

// PriceOf returns USD per 1M token rates for model+speed, or (zero, false) if unknown.
func PriceOf(model, speed string, customPrices map[string][UsageParts]float64) ([UsageParts]float64, bool) {
	table := Prices
	if len(customPrices) > 0 {
		table = make(map[string][UsageParts]float64, len(Prices)+len(customPrices))
		for k, v := range Prices {
			table[k] = v
		}
		for k, v := range customPrices {
			table[k] = v
		}
	}
	low := strings.ToLower(strings.TrimSpace(model))
	if low == "" {
		return [UsageParts]float64{}, false
	}
	best := ""
	for k := range table {
		if strings.HasSuffix(k, " fast") {
			continue
		}
		if low == k || strings.HasPrefix(low, k+"-") {
			if len(k) > len(best) {
				best = k
			}
		}
	}
	if best == "" {
		return [UsageParts]float64{}, false
	}
	if speed == "fast" {
		p, ok := table[best+" fast"]
		return p, ok
	}
	return table[best], true
}

// CostOf computes the USD cost for a 5-part token count array and model/speed.
func CostOf(parts [UsageParts]int64, model, speed string, customPrices map[string][UsageParts]float64) (float64, bool) {
	price, ok := PriceOf(model, speed, customPrices)
	if !ok {
		return 0, false
	}
	var sum float64
	for i := 0; i < UsageParts; i++ {
		sum += float64(parts[i]) * price[i]
	}
	return sum / 1e6, true
}
