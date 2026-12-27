package usage

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/util"
)

// BudgetSoftShare is the remaining share (15%, i.e., 85% consumed) at which wrap-up warning fires.
const BudgetSoftShare = 0.15

// BudgetWindow models ~/.curia/budget.json.
type BudgetWindow struct {
	Start   string   `json:"start"`
	Until   string   `json:"until"`
	USD     *float64 `json:"usd,omitempty"`
	Frozen  bool     `json:"frozen,omitempty"`
	Stopped []string `json:"stopped,omitempty"`
}

// BudgetDecision describes the outcome of checking a global or per-worker budget.
type BudgetDecision struct {
	Active         bool     `json:"active"`
	Scope          string   `json:"scope"` // "", "global", "worker"
	State          string   `json:"state"` // "ok", "soft_warn", "exceeded"
	SpentUSD       float64  `json:"spent_usd"`
	LimitUSD       *float64 `json:"limit_usd,omitempty"`
	TimeUsedRatio  *float64 `json:"time_used_ratio,omitempty"`
	MoneyUsedRatio *float64 `json:"money_used_ratio,omitempty"`
	Reason         string   `json:"reason,omitempty"`
}

// LoadBudget reads ~/.curia/budget.json, returning nil if absent or invalid.
func LoadBudget(home string) *BudgetWindow {
	if home == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(home, "budget.json"))
	if err != nil {
		return nil
	}
	var b BudgetWindow
	if json.Unmarshal(raw, &b) != nil {
		return nil
	}
	return &b
}

// LoadWorkerBudgetUSD reads ~/.curia/workers/<worker>/budget_usd if configured.
func LoadWorkerBudgetUSD(home, worker string) (float64, bool) {
	if home == "" || worker == "" {
		return 0, false
	}
	raw, err := os.ReadFile(filepath.Join(home, "workers", worker, "budget_usd"))
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, false
	}
	return v, true
}

func budgetStateRank(state string) int {
	switch state {
	case "exceeded":
		return 2
	case "soft_warn":
		return 1
	default:
		return 0
	}
}

// CheckBudget evaluates global window and/or per-worker USD limits at `now`.
// Both scopes are evaluated independently so a worker soft_warn can never mask
// a global exceeded/frozen state, and a configured worker <85% without a global
// budget still returns its active worker decision.
func CheckBudget(home, worker string, spentGlobalUSD, spentWorkerUSD float64, now time.Time) BudgetDecision {
	if now.IsZero() {
		now = time.Now()
	}

	var workerDec *BudgetDecision
	// 1. Evaluate per-worker budget if configured
	if limit, ok := LoadWorkerBudgetUSD(home, worker); ok {
		ratio := spentWorkerUSD / limit
		lim := limit
		dec := BudgetDecision{
			Active:         true,
			Scope:          "worker",
			State:          "ok",
			SpentUSD:       math.RoundToEven(spentWorkerUSD*10000) / 10000,
			LimitUSD:       &lim,
			MoneyUsedRatio: &ratio,
		}
		if spentWorkerUSD >= limit {
			dec.State = "exceeded"
			dec.Reason = "worker USD budget exhausted"
		} else if ratio >= 1.0-BudgetSoftShare {
			dec.State = "soft_warn"
			dec.Reason = "worker USD budget >= 85%"
		}
		workerDec = &dec
	}

	// 2. Evaluate global window budget (~/.curia/budget.json)
	var globalDec *BudgetDecision
	if bw := LoadBudget(home); bw != nil {
		dec := BudgetDecision{
			Active:   true,
			Scope:    "global",
			State:    "ok",
			SpentUSD: math.RoundToEven(spentGlobalUSD*10000) / 10000,
			LimitUSD: bw.USD,
		}
		if bw.Frozen {
			dec.State = "exceeded"
			dec.Reason = "global budget window frozen"
		} else {
			startT, errS := time.Parse(time.RFC3339, bw.Start)
			untilT, errU := time.Parse(time.RFC3339, bw.Until)
			if errS == nil && errU == nil && untilT.After(startT) {
				totalDur := untilT.Sub(startT).Seconds()
				elapsed := now.Sub(startT).Seconds()
				tr := elapsed / totalDur
				dec.TimeUsedRatio = &tr
				if !now.Before(untilT) {
					dec.State = "exceeded"
					dec.Reason = "global budget time window ended"
				}
			}
			if dec.State != "exceeded" && bw.USD != nil && *bw.USD > 0 {
				mr := spentGlobalUSD / *bw.USD
				dec.MoneyUsedRatio = &mr
				if spentGlobalUSD >= *bw.USD {
					dec.State = "exceeded"
					dec.Reason = "global USD budget exhausted"
				}
			}
			if dec.State != "exceeded" &&
				((dec.TimeUsedRatio != nil && *dec.TimeUsedRatio >= 1.0-BudgetSoftShare) ||
					(dec.MoneyUsedRatio != nil && *dec.MoneyUsedRatio >= 1.0-BudgetSoftShare)) {
				dec.State = "soft_warn"
				dec.Reason = "global budget >= 85% consumed"
			}
		}
		globalDec = &dec
	}

	// 3. Merge by severity: exceeded > soft_warn > ok.
	if workerDec == nil && globalDec == nil {
		return BudgetDecision{Active: false, State: "ok"}
	}
	if globalDec == nil {
		return *workerDec
	}
	if workerDec == nil {
		return *globalDec
	}
	if budgetStateRank(globalDec.State) > budgetStateRank(workerDec.State) {
		return *globalDec
	}
	return *workerDec
}

// QuotaBucket represents a single platform rate-limit window (e.g., 5h or 7d).
type QuotaBucket struct {
	ID                string  `json:"id"`
	Label             string  `json:"label"` // "5h", "7d", or raw bucket id
	RemainingFraction float64 `json:"remaining_fraction"`
	RemainingPct      float64 `json:"remaining_pct"`
	ResetTime         string  `json:"reset_time,omitempty"`
	ResetInSeconds    int64   `json:"reset_in_seconds,omitempty"`
}

// PlatformQuota holds parsed 5h/7d quota windows for an engine.
type PlatformQuota struct {
	Engine    string        `json:"engine"`
	UpdatedAt string        `json:"updated_at,omitempty"`
	Stale     bool          `json:"stale"`
	Buckets   []QuotaBucket `json:"buckets"`
}

// SelectQuotaBuckets filters, matches (3p- vs gemini-), sorts, and trims up to 2
// active rate-limit buckets (5h / 7d) from raw bucket maps.
func SelectQuotaBuckets(rawBuckets []map[string]any, modelID string, now time.Time) []QuotaBucket {
	if len(rawBuckets) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}

	lowModel := strings.ToLower(modelID)
	want3p := false
	for _, k := range []string{"claude", "gpt", "opus", "sonnet", "haiku"} {
		if strings.Contains(lowModel, k) {
			want3p = true
			break
		}
	}
	pref := "gemini-"
	if want3p {
		pref = "3p-"
	}

	var all []QuotaBucket
	var matched []QuotaBucket
	for _, bm := range rawBuckets {
		if bm == nil {
			continue
		}
		if dis, ok := bm["disabled"].(bool); ok && dis {
			continue
		}
		bid := util.StrVal(bm["id"])
		if bid == "" {
			bid = util.StrVal(bm["window"])
		}
		if bid == "" {
			continue
		}
		remRaw, hasRem := bm["remaining"]
		if !hasRem || remRaw == nil {
			remRaw, hasRem = bm["remaining_fraction"]
		}
		if !hasRem || remRaw == nil {
			continue
		}
		rem, ok := asQuotaFloat(remRaw)
		if !ok {
			continue
		}
		if rem < 0 {
			rem = 0
		}
		if rem > 1 {
			rem = 1
		}
		rt := util.StrVal(bm["reset_time"])
		if strings.HasPrefix(rt, "1970-01-01") {
			continue
		}
		var resetSecs int64
		if s, ok := asQuotaFloat(bm["reset_in_seconds"]); ok && s > 0 {
			resetSecs = int64(s)
		} else if rt != "" {
			if t, err := time.Parse(time.RFC3339, rt); err == nil {
				if d := int64(t.Sub(now).Seconds()); d > 0 {
					resetSecs = d
				}
			}
		}
		kl := strings.ToLower(bid)
		lbl := bid
		if strings.Contains(kl, "weekly") || strings.Contains(kl, "7d") {
			lbl = "7d"
		} else if strings.Contains(kl, "5h") {
			lbl = "5h"
		}
		qb := QuotaBucket{
			ID:                bid,
			Label:             lbl,
			RemainingFraction: rem,
			RemainingPct:      math.RoundToEven(rem*100.0*10.0) / 10.0,
			ResetTime:         rt,
			ResetInSeconds:    resetSecs,
		}
		all = append(all, qb)
		if strings.HasPrefix(kl, pref) {
			matched = append(matched, qb)
		}
	}
	chosen := matched
	if len(chosen) == 0 {
		chosen = all
	}
	if len(chosen) == 0 {
		return nil
	}
	sort.Slice(chosen, func(i, j int) bool {
		wi := 0
		if chosen[i].Label == "7d" {
			wi = 1
		}
		wj := 0
		if chosen[j].Label == "7d" {
			wj = 1
		}
		if wi != wj {
			return wi < wj
		}
		return chosen[i].ID < chosen[j].ID
	})
	if len(chosen) > 2 {
		chosen = chosen[:2]
	}
	return chosen
}

// SelectQuotaBucketsFromMap converts a keyed quota map (as embedded in statusline stdin payloads)
// into selected QuotaBucket entries.
func SelectQuotaBucketsFromMap(quota map[string]any, modelID string, now time.Time) []QuotaBucket {
	if len(quota) == 0 {
		return nil
	}
	list := make([]map[string]any, 0, len(quota))
	for k, raw := range quota {
		bm, ok := raw.(map[string]any)
		if !ok || bm == nil {
			continue
		}
		cp := make(map[string]any, len(bm)+1)
		for bk, bv := range bm {
			cp[bk] = bv
		}
		cp["id"] = k
		list = append(list, cp)
	}
	return SelectQuotaBuckets(list, modelID, now)
}

func asQuotaFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func parseQuotaDocTimestamp(doc map[string]any) (time.Time, string, bool) {
	updatedAt := util.StrVal(doc["updated_at"])
	fetchedAt := util.StrVal(doc["fetched_at"])
	displayAt := updatedAt
	if displayAt == "" {
		displayAt = fetchedAt
	}

	if ts, ok := asQuotaFloat(doc["ts"]); ok && ts > 0 {
		t := time.Unix(int64(ts), 0).UTC()
		if displayAt == "" {
			displayAt = t.Format(time.RFC3339)
		}
		return t, displayAt, true
	}
	if ts, ok := asQuotaFloat(doc["fetched_at"]); ok && ts > 0 {
		t := time.Unix(int64(ts), 0).UTC()
		if displayAt == "" {
			displayAt = t.Format(time.RFC3339)
		}
		return t, displayAt, true
	}
	for _, raw := range []string{fetchedAt, updatedAt} {
		if raw == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			if displayAt == "" {
				displayAt = raw
			}
			return t, displayAt, true
		}
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			if displayAt == "" {
				displayAt = raw
			}
			return t, displayAt, true
		}
	}
	return time.Time{}, displayAt, false
}

// ReadAgyQuota reads ~/.curia/agy-quota.json and selects the active 5h/7d buckets for modelID.
func ReadAgyQuota(home, modelID string, now time.Time, maxAge time.Duration) *PlatformQuota {
	if home == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	raw, err := os.ReadFile(filepath.Join(home, "agy-quota.json"))
	if err != nil {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	rawBuckets, ok := doc["buckets"].([]any)
	if !ok || len(rawBuckets) == 0 {
		return nil
	}

	maps := make([]map[string]any, 0, len(rawBuckets))
	for _, item := range rawBuckets {
		if bm, ok := item.(map[string]any); ok {
			maps = append(maps, bm)
		}
	}
	chosen := SelectQuotaBuckets(maps, modelID, now)
	if len(chosen) == 0 {
		return nil
	}

	docTime, updatedAt, hasTime := parseQuotaDocTimestamp(doc)
	stale := false
	if maxAge > 0 {
		if !hasTime {
			stale = true
		} else if now.Sub(docTime) > maxAge {
			stale = true
		}
	}
	if !stale {
		for _, b := range chosen {
			if b.ResetTime == "" {
				continue
			}
			if rt, err := time.Parse(time.RFC3339, b.ResetTime); err == nil {
				if !rt.After(now) {
					stale = true
					break
				}
			}
		}
	}
	return &PlatformQuota{
		Engine:    "agy",
		UpdatedAt: updatedAt,
		Stale:     stale,
		Buckets:   chosen,
	}
}
