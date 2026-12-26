package statusline

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/usage"
	"github.com/curia-work/curia/internal/util"
	"golang.org/x/sys/unix"
)

const (
	CtxWarnDefault = 300_000
	CtxCritMin     = 450_000
)

var durationFieldRe = regexp.MustCompile(`"[a-z_]*duration_ms"\s*:\s*[0-9.eE+-]*`)

// Options configures a statusline render call.
type Options struct {
	Home          string
	Worker        string
	BridgeSock    string
	AgyDataDir    string
	NoColor       bool
	CtxWarnTokens *int // nil -> read env / config / default
	TTLSeconds    int  // <=0 disables cache
}

// RenderResult is returned by Renderer.Render.
type RenderResult struct {
	Output        string `json:"output"`
	CacheHit      bool   `json:"cache_hit"`
	WatchRunning  bool   `json:"watch_running"`
	ContextTokens int64  `json:"context_tokens"`
}

type sessionDBRecord struct {
	V       int       `json:"v"`
	Sig     [4]int64  `json:"sig"`
	In      int64     `json:"in"`
	Out     int64     `json:"out"`
	Cache   int64     `json:"cache"`
	LastCtx int64     `json:"last_ctx"`
	Cost    float64   `json:"cost"`
}

type memCacheEntry struct {
	ts            time.Time
	cfgMtime      int64
	quotaMtime    int64
	result        RenderResult
}

// Renderer renders agy statusLine payloads with in-memory TTL/mtime caching and SQLite RO WAL caching.
type Renderer struct {
	mu             sync.Mutex
	memCache       map[string]memCacheEntry
	dbCache        map[string]sessionDBRecord
	usageCollector *usage.Collector
}

// NewRenderer creates a statusline renderer with in-memory caches.
func NewRenderer() *Renderer {
	return &Renderer{
		memCache:       map[string]memCacheEntry{},
		dbCache:        map[string]sessionDBRecord{},
		usageCollector: usage.NewCollector(),
	}
}

func (r *Renderer) collector() *usage.Collector {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.usageCollector == nil {
		r.usageCollector = usage.NewCollector()
	}
	return r.usageCollector
}

func watchLockPath(home, worker, bridgeSock string) string {
	if bridgeSock != "" {
		return filepath.Join(filepath.Dir(bridgeSock), "events-watch.lock")
	}
	if home != "" {
		if worker != "" {
			return filepath.Join(home, "workers", worker, "events-watch.lock")
		}
		return filepath.Join(home, "events-watch.lock")
	}
	if worker != "" {
		if uh, err := os.UserHomeDir(); err == nil {
			return filepath.Join(uh, ".curia-remote", worker, "events-watch.lock")
		}
	}
	return ""
}

// WatchLockHeld checks via non-blocking flock if events-watch.lock is currently held.
func WatchLockHeld(home, worker, bridgeSock string) bool {
	p := watchLockPath(home, worker, bridgeSock)
	if p == "" {
		return false
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()

	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return true
		}
		return false
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	return false
}

func fileMtimeNS(path string) int64 {
	if path == "" {
		return 0
	}
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.ModTime().UnixNano()
}

func (r *Renderer) readSessionDB(cid, agyDataDir string) *sessionDBRecord {
	if cid == "" || strings.ContainsAny(cid, `/\`) {
		return nil
	}
	if agyDataDir == "" {
		if uh, err := os.UserHomeDir(); err == nil {
			agyDataDir = filepath.Join(uh, ".gemini", "antigravity-cli")
		}
	}
	if agyDataDir == "" {
		return nil
	}
	dbPath := filepath.Join(agyDataDir, "conversations", cid+".db")
	st, err := os.Stat(dbPath)
	if err != nil || !st.Mode().IsRegular() {
		return nil
	}
	var walMtime, walSize int64
	if wst, err := os.Stat(dbPath + "-wal"); err == nil {
		walMtime = wst.ModTime().UnixNano()
		walSize = wst.Size()
	}
	sig := [4]int64{st.ModTime().UnixNano(), st.Size(), walMtime, walSize}

	// Check in-memory cache first.
	r.mu.Lock()
	if cached, ok := r.dbCache[dbPath]; ok && cached.Sig == sig {
		r.mu.Unlock()
		c := cached
		return &c
	}
	r.mu.Unlock()

	// Check disk cache compatible with bin/curia-agy-statusline.
	cacheDir := filepath.Join(os.TempDir(), fmt.Sprintf("curia-agy-sl-%d", os.Getuid()))
	cacheFile := filepath.Join(cacheDir, cid+".json")
	if b, err := os.ReadFile(cacheFile); err == nil {
		var rec sessionDBRecord
		if json.Unmarshal(b, &rec) == nil && rec.V == 2 && rec.Sig == sig {
			r.mu.Lock()
			r.dbCache[dbPath] = rec
			r.mu.Unlock()
			return &rec
		}
	}

	// Reuse internal/usage SQLite WAL protobuf reader & pricing table.
	agyRec := r.collector().ReadAgyDB(dbPath)
	if agyRec == nil {
		return nil
	}
	var estCost float64
	for bkey, parts := range agyRec.Buckets {
		segs := strings.SplitN(bkey, "|", 3)
		if len(segs) == 3 {
			if c, ok := usage.CostOf(parts, segs[1], segs[2], nil); ok {
				estCost += c
			}
		}
	}

	rec := sessionDBRecord{
		V:       2,
		Sig:     sig,
		In:      agyRec.Totals[0],
		Out:     agyRec.Totals[4],
		Cache:   agyRec.Totals[3],
		LastCtx: agyRec.LatestCtx,
		Cost:    estCost,
	}
	r.mu.Lock()
	if r.dbCache == nil {
		r.dbCache = map[string]sessionDBRecord{}
	}
	r.dbCache[dbPath] = rec
	r.mu.Unlock()

	if b, err := json.Marshal(rec); err == nil {
		_ = util.AtomicWriteFile(cacheFile, b, 0o600, 0o700)
	}
	return &rec
}

func fmtTok(n int64) string {
	if n >= 1_000_000 {
		s := fmt.Sprintf("%.2f", float64(n)/1_000_000.0)
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
		return s + "M"
	}
	if n >= 1_000 {
		s := fmt.Sprintf("%.1f", float64(n)/1_000.0)
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
		return s + "k"
	}
	return strconv.FormatInt(n, 10)
}

func fmtPct(p float64) string {
	if p > 0 && p < 1 {
		return fmt.Sprintf("%.1f%%", p)
	}
	return fmt.Sprintf("%d%%", int(math.RoundToEven(p)))
}

func fmtDur(secs int64) string {
	if secs <= 0 {
		return ""
	}
	mins := (secs + 59) / 60
	days := mins / 1440
	rem := mins % 1440
	hours := rem / 60
	rem = rem % 60
	if days > 0 {
		return fmt.Sprintf("%dd%dh", days, hours)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh%02dm", hours, rem)
	}
	return fmt.Sprintf("%dm", rem)
}

func colorize(text, code string, useColor bool) string {
	if !useColor || code == "" {
		return text
	}
	return "\033[" + code + "m" + text + "\033[0m"
}

func ctxWarnThreshold(opts Options) int64 {
	if opts.CtxWarnTokens != nil {
		if *opts.CtxWarnTokens < 0 {
			return 0
		}
		return int64(*opts.CtxWarnTokens)
	}
	if raw := strings.TrimSpace(os.Getenv("CURIA_CTX_WARN_TOKENS")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			if v < 0 {
				return 0
			}
			return v
		}
	}
	if opts.Home != "" {
		if b, err := os.ReadFile(filepath.Join(opts.Home, "config.json")); err == nil {
			var cfg map[string]any
			if json.Unmarshal(b, &cfg) == nil {
				if rawV, ok := cfg["agy_ctx_warn_tokens"]; ok && rawV != nil {
					if f, ok := rawV.(float64); ok {
						if f < 0 {
							return 0
						}
						return int64(f)
					}
				}
			}
		}
	}
	return CtxWarnDefault
}

func ctxCritThreshold(ctxWarn int64) int64 {
	if ctxWarn <= 0 {
		return 0
	}
	v := int64(float64(ctxWarn) * 1.5)
	if v < CtxCritMin {
		return CtxCritMin
	}
	return v
}

type quotaItem struct {
	lbl    string
	remPct float64
	dur    string
}

func quotaItemsFromBuckets(buckets []usage.QuotaBucket) []quotaItem {
	if len(buckets) == 0 {
		return nil
	}
	out := make([]quotaItem, 0, len(buckets))
	for _, b := range buckets {
		out = append(out, quotaItem{
			lbl:    b.Label,
			remPct: b.RemainingFraction * 100.0,
			dur:    fmtDur(b.ResetInSeconds),
		})
	}
	return out
}

func pickQuotaItems(quota map[string]any, home, modelID string) []quotaItem {
	now := time.Now()
	if buckets := usage.SelectQuotaBucketsFromMap(quota, modelID, now); len(buckets) > 0 {
		return quotaItemsFromBuckets(buckets)
	}
	if pq := usage.ReadAgyQuota(home, modelID, now, 0); pq != nil && len(pq.Buckets) > 0 {
		return quotaItemsFromBuckets(pq.Buckets)
	}
	return nil
}

func fmtQuotaItem(q quotaItem, cells int, useColor bool) (plain, ansi string) {
	qc := "31"
	if q.remPct >= 40 {
		qc = "32"
	} else if q.remPct >= 15 {
		qc = "33"
	}
	ps := fmtPct(q.remPct)
	var pParts, aParts strings.Builder
	pParts.WriteString(q.lbl + " ")
	aParts.WriteString(colorize(q.lbl+" ", "2", useColor))
	if cells > 0 {
		filled := int(q.remPct/100.0*float64(cells) + 0.5)
		if filled < 0 {
			filled = 0
		}
		if filled > cells {
			filled = cells
		}
		bar := strings.Repeat("▰", filled)
		rest := strings.Repeat("▱", cells-filled)
		pParts.WriteString(bar + rest + " ")
		aParts.WriteString(colorize(bar, qc, useColor) + colorize(rest, "2", useColor) + " ")
	}
	pParts.WriteString(ps)
	aParts.WriteString(colorize(ps, qc, useColor))
	if q.dur != "" {
		pParts.WriteString(" ⟳" + q.dur)
		aParts.WriteString(colorize(" ⟳"+q.dur, "2", useColor))
	}
	return pParts.String(), aParts.String()
}

// RenderRaw parses raw stdin JSON and renders the statusline with optional TTL disk & memory caching.
func (r *Renderer) RenderRaw(raw string, opts Options, useDiskCache bool) RenderResult {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return RenderResult{}
	}
	lockHeld := WatchLockHeld(opts.Home, opts.Worker, opts.BridgeSock)
	lockState := "0"
	if lockHeld {
		lockState = "1"
	}

	var cacheKey, diskCacheFile, diskCacheDir string
	cfgMtime := fileMtimeNS(filepath.Join(opts.Home, "config.json"))
	quotaMtime := fileMtimeNS(filepath.Join(opts.Home, "agy-quota.json"))

	if opts.TTLSeconds > 0 {
		hashRaw := trimmed
		if strings.Contains(hashRaw, "duration_ms") {
			hashRaw = durationFieldRe.ReplaceAllString(hashRaw, "")
		}
		noCol := "0"
		if opts.NoColor {
			noCol = "1"
		}
		ctxWarnKey := ""
		if opts.CtxWarnTokens != nil {
			ctxWarnKey = strconv.Itoa(*opts.CtxWarnTokens)
		} else {
			ctxWarnKey = os.Getenv("CURIA_CTX_WARN_TOKENS")
		}
		h := sha256.Sum256([]byte(strings.Join([]string{
			noCol, opts.Home, opts.Worker, opts.BridgeSock, opts.AgyDataDir, ctxWarnKey, lockState, hashRaw,
		}, "\x1f")))
		cacheKey = hex.EncodeToString(h[:])

		// 1. In-memory cache check (for UDS daemon hot path).
		r.mu.Lock()
		if entry, ok := r.memCache[cacheKey]; ok {
			if entry.cfgMtime == cfgMtime && entry.quotaMtime == quotaMtime &&
				time.Since(entry.ts) < time.Duration(opts.TTLSeconds)*time.Second {
				res := entry.result
				res.CacheHit = true
				r.mu.Unlock()
				return res
			}
		}
		r.mu.Unlock()

		// 2. Disk TTL cache check (for standalone CLI invocations).
		if useDiskCache {
			diskCacheDir = filepath.Join(os.TempDir(), fmt.Sprintf("curia-agy-sl-%d", os.Getuid()))
			diskCacheFile = filepath.Join(diskCacheDir, "out-"+cacheKey+".cache")
			if st, err := os.Stat(diskCacheFile); err == nil {
				cMtime := st.ModTime().UnixNano()
				if cfgMtime <= cMtime && quotaMtime <= cMtime {
					if b, err := os.ReadFile(diskCacheFile); err == nil {
						s := string(b)
						if nl := strings.IndexByte(s, '\n'); nl > 0 {
							if ts, err := strconv.ParseInt(s[:nl], 10, 64); err == nil {
								now := time.Now().Unix()
								if now >= ts && now-ts < int64(opts.TTLSeconds) {
									return RenderResult{
										Output:       s[nl+1:],
										CacheHit:     true,
										WatchRunning: lockHeld,
									}
								}
							}
						}
					}
				}
			}
		}
	}

	var data map[string]any
	if err := json.Unmarshal([]byte(trimmed), &data); err != nil || data == nil {
		return RenderResult{}
	}
	res := r.renderData(data, opts, lockHeld)

	if opts.TTLSeconds > 0 && cacheKey != "" {
		r.mu.Lock()
		if len(r.memCache) > 256 {
			r.memCache = map[string]memCacheEntry{}
		}
		r.memCache[cacheKey] = memCacheEntry{
			ts:         time.Now(),
			cfgMtime:   cfgMtime,
			quotaMtime: quotaMtime,
			result:     res,
		}
		r.mu.Unlock()

		if useDiskCache && res.Output != "" && diskCacheFile != "" {
			_ = os.MkdirAll(diskCacheDir, 0o700)
			tmp := filepath.Join(diskCacheDir, fmt.Sprintf(".out-%s.%d.%d.tmp", cacheKey[:12], os.Getpid(), time.Now().UnixNano()))
			payload := fmt.Sprintf("%d\n%s", time.Now().Unix(), res.Output)
			if os.WriteFile(tmp, []byte(payload), 0o600) == nil {
				_ = os.Rename(tmp, diskCacheFile)
			}
		}
	}
	return res
}

// RenderMap renders a pre-decoded JSON payload map (used by UDS statusline.render).
func (r *Renderer) RenderMap(data map[string]any, opts Options) RenderResult {
	if len(data) == 0 {
		return RenderResult{}
	}
	b, err := json.Marshal(data)
	if err != nil {
		return RenderResult{}
	}
	return r.RenderRaw(string(b), opts, false)
}

func (r *Renderer) renderData(data map[string]any, opts Options, lockHeld bool) RenderResult {
	useColor := !opts.NoColor
	cid := asStr(data["conversation_id"])
	if cid == "" {
		cid = asStr(data["session_id"])
	}
	dbRec := r.readSessionDB(cid, opts.AgyDataDir)

	cw := asMap(data["context_window"])
	cur := asMap(cw["current_usage"])

	var tokIn, tokOut, tokCache int64
	if dbRec != nil && (dbRec.In != 0 || dbRec.Out != 0 || dbRec.Cache != 0) {
		tokIn, tokOut, tokCache = dbRec.In, dbRec.Out, dbRec.Cache
	} else {
		tokIn = asInt(cur["input_tokens"])
		if tokIn == 0 {
			tokIn = asInt(cw["total_input_tokens"])
		}
		tokOut = asInt(cur["output_tokens"])
		if tokOut == 0 {
			tokOut = asInt(cw["total_output_tokens"])
		}
		tokCache = asInt(cur["cache_read_input_tokens"])
	}

	totalInp := tokIn + tokCache
	hasHitPct := totalInp > 0
	var hitPct float64
	if hasHitPct {
		hitPct = float64(tokCache) / float64(totalInp) * 100.0
	}

	costObj := asMap(data["cost"])
	costUSD := asFloat(costObj["total_usd"])
	hasCost := costObj["total_usd"] != nil && costUSD > 0
	if !hasCost && dbRec != nil && dbRec.Cost > 0 {
		costUSD = dbRec.Cost
		hasCost = true
	}

	hasUsedPct := cw["used_percentage"] != nil
	usedPct := asFloat(cw["used_percentage"])

	model := asMap(data["model"])
	modelID := asStr(model["id"])
	modelName := asStr(model["display_name"])
	if modelName == "" {
		modelName = modelID
	}
	cycleMode := asStr(data["cycle_mode"])

	taskCount := asInt(data["task_count"])
	if taskCount > 0 && lockHeld {
		taskCount--
	}

	runningSubs := 0
	if subs, ok := data["subagents"].([]any); ok {
		for _, s := range subs {
			if sm, ok := s.(map[string]any); ok && asStr(sm["status"]) == "running" {
				runningSubs++
			}
		}
	}

	type seg struct{ plain, ansi string }
	segs := map[string]seg{}

	var headP, headA []string
	if cycleMode != "" {
		headP = append(headP, cycleMode)
		headA = append(headA, colorize(cycleMode, "36", useColor))
	}
	if modelName != "" {
		headP = append(headP, modelName)
		headA = append(headA, colorize(modelName, "2", useColor))
	}
	if runningSubs > 0 {
		t := fmt.Sprintf("%d sub", runningSubs)
		headP = append(headP, t)
		headA = append(headA, colorize(t, "35", useColor))
	}
	if taskCount > 0 {
		suf := "s"
		if taskCount == 1 {
			suf = ""
		}
		t := fmt.Sprintf("%d task%s", taskCount, suf)
		headP = append(headP, t)
		headA = append(headA, colorize(t, "33", useColor))
	}
	if len(headP) > 0 {
		segs["head"] = seg{
			plain: strings.Join(headP, " · "),
			ansi:  strings.Join(headA, colorize(" · ", "2", useColor)),
		}
	}

	curCtx := asInt(cur["input_tokens"]) + asInt(cur["cache_read_input_tokens"])
	cwSize := asInt(cw["context_window_size"])
	var ctxTokens int64
	if curCtx > 0 {
		ctxTokens = curCtx
	} else if hasUsedPct && cwSize > 0 {
		ctxTokens = int64(usedPct / 100.0 * float64(cwSize))
	} else if dbRec != nil && dbRec.LastCtx > 0 {
		ctxTokens = dbRec.LastCtx
	}

	ctxWarn := ctxWarnThreshold(opts)
	ctxCrit := ctxCritThreshold(ctxWarn)
	ctxHigh := ctxWarn > 0 && ctxTokens >= ctxWarn
	ctxRed := ctxCrit > 0 && ctxTokens >= ctxCrit

	if hasUsedPct && usedPct > 0 {
		cc := "32"
		if usedPct >= 85 || ctxRed {
			cc = "31"
		} else if usedPct >= 60 || ctxHigh {
			cc = "33"
		}
		ps := fmtPct(usedPct)
		segs["ctx"] = seg{
			plain: "ctx " + ps,
			ansi:  colorize("ctx ", "2", useColor) + colorize(ps, cc, useColor),
		}
	}
	if ctxHigh {
		hintCmd := "/compact·--new"
		if opts.Worker != "" {
			hintCmd = "/compact"
		}
		hintPlain := fmt.Sprintf("⚠%s %s", fmtTok(ctxTokens), hintCmd)
		hc := "33"
		if ctxRed {
			hc = "31"
		}
		segs["ctx_hint"] = seg{plain: hintPlain, ansi: colorize(hintPlain, hc, useColor)}
	}

	if hasHitPct {
		hc := "31"
		if hitPct >= 80 {
			hc = "32"
		} else if hitPct >= 50 {
			hc = "33"
		}
		ps := fmtPct(hitPct)
		segs["cache"] = seg{
			plain: "⛁ " + ps,
			ansi:  colorize("⛁ ", "36", useColor) + colorize(ps, hc, useColor),
		}
	}

	if tokIn != 0 || tokOut != 0 || tokCache != 0 {
		ti, to, tc := fmtTok(tokIn), fmtTok(tokOut), fmtTok(tokCache)
		segs["tokens"] = seg{
			plain: fmt.Sprintf("↑%s ↓%s ⛁%s", ti, to, tc),
			ansi:  colorize("↑", "2", useColor) + ti + " " + colorize("↓", "2", useColor) + to + " " + colorize("⛁", "2", useColor) + tc,
		}
	}

	if hasCost {
		cs := fmt.Sprintf("$%.2f", costUSD)
		segs["cost"] = seg{plain: cs, ansi: colorize(cs, "1", useColor)}
	}

	modelKey := modelID
	if modelKey == "" {
		modelKey = modelName
	}
	qItems := pickQuotaItems(asMap(data["quota"]), opts.Home, modelKey)

	width := int(asInt(data["terminal_width"]))
	budget := 0
	if width > 0 {
		budget = width - 2
		if budget < 0 {
			budget = 0
		}
	}
	sepP := " │ "
	sepA := colorize(" │ ", "2", useColor)

	joinKeys := func(keys []string, cells int) (string, string) {
		var pList, aList []string
		for _, k := range keys {
			if k == "q0" && len(qItems) >= 1 {
				p, a := fmtQuotaItem(qItems[0], cells, useColor)
				pList = append(pList, p)
				aList = append(aList, a)
			} else if k == "q1" && len(qItems) >= 2 {
				p, a := fmtQuotaItem(qItems[1], cells, useColor)
				pList = append(pList, p)
				aList = append(aList, a)
			} else if s, ok := segs[k]; ok {
				pList = append(pList, s.plain)
				aList = append(aList, s.ansi)
			}
		}
		if len(pList) == 0 {
			return "", ""
		}
		return strings.Join(pList, sepP), strings.Join(aList, sepA)
	}

	var lines []string

	line1Layouts := [][]string{
		{"head", "ctx", "cache", "ctx_hint"},
		{"head", "ctx", "cache"},
		{"ctx", "cache", "ctx_hint"},
		{"ctx", "cache"},
		{"head", "cache"},
		{"head", "ctx"},
		{"head"},
		{"cache"},
		{"ctx"},
	}
	line1Ansi := ""
	for _, keys := range line1Layouts {
		plain, ansi := joinKeys(keys, 0)
		if plain == "" {
			continue
		}
		if budget == 0 || util.DispWidth(plain) <= budget {
			line1Ansi = ansi
			break
		}
	}
	if line1Ansi == "" {
		_, line1Ansi = joinKeys([]string{"ctx", "cache"}, 0)
	}
	if line1Ansi != "" {
		lines = append(lines, line1Ansi)
	}

	type line2Layout struct {
		cells int
		keys  []string
	}
	line2Layouts := []line2Layout{
		{8, []string{"q0", "q1", "tokens", "cost"}},
		{5, []string{"q0", "q1", "tokens", "cost"}},
		{0, []string{"q0", "q1", "tokens", "cost"}},
		{0, []string{"q0", "q1", "cost"}},
		{0, []string{"q0", "cost"}},
		{0, []string{"tokens", "cost"}},
		{0, []string{"cost"}},
	}
	line2Ansi := ""
	for _, lay := range line2Layouts {
		plain, ansi := joinKeys(lay.keys, lay.cells)
		if plain == "" {
			continue
		}
		if budget == 0 || util.DispWidth(plain) <= budget {
			line2Ansi = ansi
			break
		}
	}
	if line2Ansi == "" {
		_, line2Ansi = joinKeys([]string{"q0", "cost"}, 0)
	}
	if line2Ansi != "" {
		lines = append(lines, line2Ansi)
	}

	return RenderResult{
		Output:        strings.Join(lines, "\n"),
		CacheHit:      false,
		WatchRunning:  lockHeld,
		ContextTokens: ctxTokens,
	}
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func asStr(v any) string { return util.StrVal(v) }

func asFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	}
	return 0
}

func asInt(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	case json.Number:
		i, _ := n.Int64()
		return i
	}
	return 0
}
