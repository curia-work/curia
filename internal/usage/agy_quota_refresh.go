package usage

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/util"
)

// ParseAgyUsageJSON parses the JSON stdout of `agy usage --json` (supporting both
// structured `command.data.groups[].buckets[]` and fallback `response` TSV lines)
// into the canonical `agy-quota.json` payload consumed by ReadAgyQuota.
func ParseAgyUsageJSON(raw []byte, now time.Time) (map[string]any, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse agy usage json: %w", err)
	}
	if doc == nil {
		return nil, fmt.Errorf("empty agy usage json")
	}

	buckets := extractAgyCommandDataBuckets(doc)
	if len(buckets) == 0 {
		buckets = parseAgyResponseTSVBuckets(util.StrVal(doc["response"]))
	}
	if len(buckets) == 0 {
		return nil, fmt.Errorf("no quota buckets found in agy usage output")
	}

	nowISO := now.Format(time.RFC3339)
	out := map[string]any{
		"engine":     "agy",
		"ts":         float64(now.Unix()),
		"updated_at": nowISO,
		"fetched_at": nowISO,
		"buckets":    buckets,
	}
	return out, nil
}

func extractAgyCommandDataBuckets(doc map[string]any) []map[string]any {
	cmd, ok := doc["command"].(map[string]any)
	if !ok || cmd == nil {
		return nil
	}
	data, ok := cmd["data"].(map[string]any)
	if !ok || data == nil {
		return nil
	}
	groups, ok := data["groups"].([]any)
	if !ok || len(groups) == 0 {
		return nil
	}

	var out []map[string]any
	for _, gRaw := range groups {
		gm, ok := gRaw.(map[string]any)
		if !ok || gm == nil {
			continue
		}
		groupName := util.StrVal(gm["name"])
		rawBuckets, ok := gm["buckets"].([]any)
		if !ok {
			continue
		}
		for _, bRaw := range rawBuckets {
			bm, ok := bRaw.(map[string]any)
			if !ok || bm == nil {
				continue
			}
			bid := util.StrVal(bm["id"])
			win := util.StrVal(bm["window"])
			bname := util.StrVal(bm["name"])
			if bid == "" {
				bid = deriveAgyBucketID(groupName, bname, win)
			}
			if bid == "" {
				continue
			}
			remRaw, hasRem := bm["remaining_fraction"]
			if !hasRem || remRaw == nil {
				remRaw, hasRem = bm["remaining"]
			}
			rem, ok := asQuotaFloat(remRaw)
			if !ok {
				continue
			}
			rem = clampUnit(rem)
			item := map[string]any{
				"id":                 bid,
				"remaining":          rem,
				"remaining_fraction": rem,
			}
			if win != "" {
				item["window"] = win
			}
			if bname != "" {
				item["name"] = bname
			}
			if groupName != "" {
				item["group"] = groupName
			}
			if rt := strings.TrimSpace(util.StrVal(bm["reset_time"])); rt != "" {
				item["reset_time"] = rt
			}
			if dis, ok := bm["disabled"].(bool); ok && dis {
				item["disabled"] = true
			}
			out = append(out, item)
		}
	}
	return out
}

func parseAgyResponseTSVBuckets(resp string) []map[string]any {
	resp = strings.TrimSpace(resp)
	if resp == "" {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.ReplaceAll(resp, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) < 3 {
			continue
		}
		groupName := strings.TrimSpace(cols[0])
		limitLabel := strings.TrimSpace(cols[1])
		pctStr := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(cols[2]), "%"))
		pct, err := strconv.ParseFloat(pctStr, 64)
		if err != nil || math.IsNaN(pct) || math.IsInf(pct, 0) {
			continue
		}
		rem := clampUnit(pct / 100.0)
		win := deriveAgyWindow(limitLabel)
		bid := deriveAgyBucketID(groupName, limitLabel, win)
		if bid == "" {
			continue
		}
		item := map[string]any{
			"id":                 bid,
			"window":             win,
			"name":               limitLabel,
			"group":              groupName,
			"remaining":          rem,
			"remaining_fraction": rem,
		}
		if len(cols) >= 4 {
			if rt := strings.TrimSpace(cols[3]); rt != "" {
				item["reset_time"] = rt
			}
		}
		out = append(out, item)
	}
	return out
}

func deriveAgyWindow(label string) string {
	low := strings.ToLower(strings.TrimSpace(label))
	if strings.Contains(low, "weekly") || strings.Contains(low, "7d") || strings.Contains(low, "7-day") {
		return "weekly"
	}
	if strings.Contains(low, "five hour") || strings.Contains(low, "5 hour") || strings.Contains(low, "5-hour") || strings.Contains(low, "5h") {
		return "5h"
	}
	return ""
}

func deriveAgyBucketID(groupName, label, window string) string {
	win := strings.ToLower(strings.TrimSpace(window))
	if win == "" {
		win = deriveAgyWindow(label)
	}
	if win == "" {
		return ""
	}
	lowGroup := strings.ToLower(strings.TrimSpace(groupName))
	prefix := "gemini-"
	if strings.Contains(lowGroup, "claude") || strings.Contains(lowGroup, "gpt") || strings.Contains(lowGroup, "3p") {
		prefix = "3p-"
	}
	return prefix + win
}

func clampUnit(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
