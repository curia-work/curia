package usage

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/util"
)

// TokenBreakdown breaks down a session or daily token count.
type TokenBreakdown struct {
	InputTokens           int64 `json:"input_tokens"`
	CacheCreationTokens   int64 `json:"cache_creation_tokens"`
	CacheCreation5mTokens int64 `json:"cache_creation_5m_tokens,omitempty"`
	CacheCreation1hTokens int64 `json:"cache_creation_1h_tokens,omitempty"`
	CacheReadTokens       int64 `json:"cache_read_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
}

// SessionMetrics holds per-session context and cache-hit metrics.
type SessionMetrics struct {
	ContextPct     *float64        `json:"context_pct"`
	ContextTokens  *int64          `json:"context_tokens"`
	ContextWindow  *int64          `json:"context_window"`
	CacheHitRate   *float64        `json:"cache_hit_rate"`
	TokensTotal    *int64          `json:"tokens_total"`
	TokenBreakdown *TokenBreakdown `json:"token_breakdown"`
}

// SessionContext holds real-time detailed per-session context window, breakdown, and cost metrics.
type SessionContext struct {
	SessionMetrics
	Model            string   `json:"model,omitempty"`
	RemainingTokens  *int64   `json:"remaining_tokens"`
	EstimatedCostUSD *float64 `json:"estimated_cost_usd"`
}

// TodaySummary holds aggregated daily spend, tokens, and cache hit rate.
type TodaySummary struct {
	ComputedUSD         *float64        `json:"computed_usd"`
	TokensToday         *int64          `json:"tokens_today"`
	CacheHitRate        *float64        `json:"cache_hit_rate"`
	TokenBreakdownToday *TokenBreakdown `json:"token_breakdown_today"`
}

// SessionSource identifies one active or historical session for aggregation.
type SessionSource struct {
	Engine         string
	SessionID      string
	Model          string
	TranscriptPath string
	CodexDir       string
}

// SessionCollectOptions configures CollectSessionMetrics.
type SessionCollectOptions struct {
	Engine             string
	SessionID          string
	Model              string
	TranscriptPath     string
	AgyDir             string
	ClaudeDirs         []string
	CodexDirs          []string
	ClaudeSettingsPath string
	ExtraRoots         []string
}

// TodaySummaryOptions configures CollectTodaySummary.
type TodaySummaryOptions struct {
	Home           string
	SessionSources []SessionSource
	AgyDir         string
	ClaudeDirs     []string
	CodexDirs      []string
	CustomPrices   map[string][UsageParts]float64
	Now            time.Time
	ForceRefresh   bool
	TTL            *time.Duration
}

type jsonlCacheRec struct {
	ino            uint64
	mtimeNS        int64
	size           int64
	offset         int64
	buckets        map[string][UsageParts]int64
	totals         [UsageParts]int64
	latestCtx      int64
	latestModel    string
	hasUsage       bool
	// Claude streaming deduplication state
	lastID  string
	lastKey string
	lastUse [UsageParts]int64
	// Codex cumulative delta state
	prevUncached   int64
	prevCached     int64
	prevOut        int64
	reportedWindow *int64
}

type rawSessionUsage struct {
	buckets        map[string][UsageParts]int64
	totals         [UsageParts]int64
	latestCtx      int64
	latestModel    string
	reportedWindow *int64
}

type todayCacheEntry struct {
	ts      time.Time
	summary TodaySummary
}

var (
	blockedSecretDirNames = map[string]bool{
		".ssh":    true,
		".aws":    true,
		".gnupg":  true,
		".kube":   true,
		".docker": true,
	}
	histMonthDirRe = regexp.MustCompile(`^(\d{4})-(\d{2})$`)
	histDayDirRe   = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})$`)
	histFileDateRe = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})(?:[^0-9]|$)`)
)

// CollectorStats tracks cache hits, parses, and stale-file skips on a Collector.
type CollectorStats struct {
	DBOpens      int64
	JSONLReads   int64
	CacheHits    int64
	SkippedStale int64
}

const staleMtimeSkewMargin = 1 * time.Minute

func staleSinceCutoff(since *time.Time) (time.Time, bool) {
	if since == nil {
		return time.Time{}, false
	}
	return since.Add(-staleMtimeSkewMargin), true
}

// Collector is a thread-safe incremental usage and context collector for agy, claude, codex, and cursor.
type Collector struct {
	mu               sync.Mutex
	maxCache         int
	todaySummaryTTL  time.Duration
	agyDBCache       map[string]*AgyDBRecord
	agyJSONLCache    map[string]*jsonlCacheRec
	claudeJSONLCache map[string]*jsonlCacheRec
	codexJSONLCache  map[string]*jsonlCacheRec
	todayCache       map[string]todayCacheEntry
	stats            CollectorStats
}

// Stats returns a snapshot of cache hit / disk read / stale skip counters.
func (c *Collector) Stats() CollectorStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}

// NewCollector creates a new UsageMetricsCollector with sensible defaults.
func NewCollector() *Collector {
	return &Collector{
		maxCache:         512,
		todaySummaryTTL:  30 * time.Second,
		agyDBCache:       make(map[string]*AgyDBRecord),
		agyJSONLCache:    make(map[string]*jsonlCacheRec),
		claudeJSONLCache: make(map[string]*jsonlCacheRec),
		codexJSONLCache:  make(map[string]*jsonlCacheRec),
		todayCache:       make(map[string]todayCacheEntry),
	}
}

// ClearCaches resets all internal caches.
func (c *Collector) ClearCaches() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.agyDBCache = make(map[string]*AgyDBRecord)
	c.agyJSONLCache = make(map[string]*jsonlCacheRec)
	c.claudeJSONLCache = make(map[string]*jsonlCacheRec)
	c.codexJSONLCache = make(map[string]*jsonlCacheRec)
	c.todayCache = make(map[string]todayCacheEntry)
}

// ClearTodaySummaryCache invalidates only cached CollectTodaySummary entries.
func (c *Collector) ClearTodaySummaryCache() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.todayCache = make(map[string]todayCacheEntry)
}

func isSafeSessionID(sid string) bool {
	s := strings.TrimSpace(sid)
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	return !strings.ContainsAny(s, "/\\*?[]#%\x00\n\r")
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			if p == "~" {
				return h
			}
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

func safeFileInRoots(path string, allowedRoots []string) (string, os.FileInfo, bool) {
	if path == "" || strings.ContainsRune(path, 0) {
		return "", nil, false
	}
	var resolvedRoots []string
	for _, r := range allowedRoots {
		if r == "" {
			continue
		}
		if rr, err := filepath.EvalSymlinks(expandHome(r)); err == nil {
			if st, err := os.Stat(rr); err == nil && st.IsDir() {
				resolvedRoots = append(resolvedRoots, filepath.Clean(rr))
			}
		}
	}
	if len(resolvedRoots) == 0 {
		return "", nil, false
	}
	realPath, err := filepath.EvalSymlinks(expandHome(path))
	if err != nil {
		return "", nil, false
	}
	realPath = filepath.Clean(realPath)
	for _, part := range strings.Split(filepath.ToSlash(realPath), "/") {
		if blockedSecretDirNames[strings.ToLower(part)] {
			return "", nil, false
		}
	}
	contained := false
	for _, root := range resolvedRoots {
		rel, err := filepath.Rel(root, realPath)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			contained = true
			break
		}
	}
	if !contained {
		return "", nil, false
	}
	st, err := os.Stat(realPath)
	if err != nil || !st.Mode().IsRegular() {
		return "", nil, false
	}
	return realPath, st, true
}

func localHourFromISO(rawTS any) string {
	s, _ := rawTS.(string)
	s = strings.TrimSpace(s)
	if s == "" {
		return "unknown"
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.In(time.Local).Format("2006-01-02T15")
		}
	}
	return "unknown"
}

func inPeriod(bucketKey string, since, until *time.Time) bool {
	hour := strings.SplitN(bucketKey, "|", 2)[0]
	if hour == "unknown" {
		return since == nil && until == nil
	}
	start, err := time.ParseInLocation("2006-01-02T15", hour, time.Local)
	if err != nil {
		return false
	}
	if since != nil {
		sl := since.In(time.Local)
		sinceEff := time.Date(sl.Year(), sl.Month(), sl.Day(), sl.Hour(), 0, 0, 0, time.Local)
		if start.Before(sinceEff) {
			return false
		}
	}
	if until != nil {
		ul := until.In(time.Local)
		if !start.Before(ul) {
			return false
		}
	}
	return true
}

func claudeResponseParts(u map[string]any) [UsageParts]int64 {
	write := SafeInt(u["cache_creation_input_tokens"])
	var w5m, w1h int64
	if split, ok := u["cache_creation"].(map[string]any); ok && len(split) > 0 {
		w1h = SafeInt(split["ephemeral_1h_input_tokens"])
		w5m = SafeInt(split["ephemeral_5m_input_tokens"])
		if w5m == 0 && w1h == 0 && write > 0 {
			w5m = write
		}
	} else {
		w5m = write
	}
	return [UsageParts]int64{
		SafeInt(u["input_tokens"]),
		w5m,
		w1h,
		SafeInt(u["cache_read_input_tokens"]),
		SafeInt(u["output_tokens"]),
	}
}

func cloneBuckets(in map[string][UsageParts]int64) map[string][UsageParts]int64 {
	out := make(map[string][UsageParts]int64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func evictCacheIfFull[K comparable, V any](m map[K]V, max int) {
	if max <= 0 {
		max = 512
	}
	if len(m) < max {
		return
	}
	toDrop := len(m) - max/2
	if toDrop < 1 {
		toDrop = 1
	}
	for k := range m {
		delete(m, k)
		toDrop--
		if toDrop <= 0 {
			break
		}
	}
}

func readFileRange(path string, offset, size int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, err
		}
	}
	toRead := size - offset
	if toRead <= 0 {
		return nil, nil
	}
	return io.ReadAll(io.LimitReader(f, toRead))
}

func (c *Collector) readAgyJSONL(path string, st os.FileInfo) *jsonlCacheRec {
	ino := fileInode(st)
	mtime := st.ModTime().UnixNano()
	size := st.Size()

	c.mu.Lock()
	seen := c.agyJSONLCache[path]
	if seen != nil && seen.ino == ino && seen.mtimeNS == mtime && seen.size == size {
		c.stats.CacheHits++
		c.mu.Unlock()
		return seen
	}
	var startOffset int64
	buckets := make(map[string][UsageParts]int64)
	var totals [UsageParts]int64
	var latestCtx int64
	latestModel := ""
	if seen != nil && seen.ino == ino && seen.offset < size {
		startOffset = seen.offset
		buckets = cloneBuckets(seen.buckets)
		totals = seen.totals
		latestCtx = seen.latestCtx
		latestModel = seen.latestModel
	}
	c.stats.JSONLReads++
	c.mu.Unlock()

	raw, err := readFileRange(path, startOffset, size)
	if err != nil {
		return nil
	}
	nl := bytes.LastIndexByte(raw, '\n')
	if nl < 0 {
		if seen != nil {
			return seen
		}
		return &jsonlCacheRec{buckets: buckets}
	}
	data := raw[:nl+1]
	for _, line := range bytes.Split(data, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) {
			continue
		}
		var e map[string]any
		if json.Unmarshal(line, &e) != nil || e["type"] != "PLANNER_RESPONSE" {
			continue
		}
		inp := SafeInt(e["input_tokens"])
		w := SafeInt(e["cache_creation_tokens"])
		if w == 0 {
			w = SafeInt(e["cache_creation_input_tokens"])
		}
		cr := SafeInt(e["cache_read_tokens"])
		if cr == 0 {
			cr = SafeInt(e["cache_read_input_tokens"])
		}
		out := SafeInt(e["output_tokens"])
		if inp == 0 && w == 0 && cr == 0 && out == 0 {
			continue
		}
		model := strings.TrimSpace(strVal(e["model"]))
		if model != "" {
			latestModel = model
		}
		bModel := model
		if bModel == "" {
			bModel = "agy"
		}
		ts := e["created_at"]
		if ts == nil {
			ts = e["timestamp"]
		}
		bkey := localHourFromISO(ts) + "|" + bModel + "|standard"
		prev := buckets[bkey]
		prev[0] += inp
		prev[1] += w
		prev[3] += cr
		prev[4] += out
		buckets[bkey] = prev

		totals[0] += inp
		totals[1] += w
		totals[3] += cr
		totals[4] += out
		if inp != 0 || w != 0 || cr != 0 {
			latestCtx = inp + w + cr
		}
	}

	rec := &jsonlCacheRec{
		ino:         ino,
		mtimeNS:     mtime,
		size:        size,
		offset:      startOffset + int64(len(data)),
		buckets:     buckets,
		totals:      totals,
		latestCtx:   latestCtx,
		latestModel: latestModel,
		hasUsage:    anyNonZero(totals),
	}
	c.mu.Lock()
	evictCacheIfFull(c.agyJSONLCache, c.maxCache)
	c.agyJSONLCache[path] = rec
	c.mu.Unlock()
	return rec
}

func (c *Collector) readClaudeJSONL(path string, st os.FileInfo) *jsonlCacheRec {
	ino := fileInode(st)
	mtime := st.ModTime().UnixNano()
	size := st.Size()

	c.mu.Lock()
	seen := c.claudeJSONLCache[path]
	if seen != nil && seen.ino == ino && seen.mtimeNS == mtime && seen.size == size {
		c.stats.CacheHits++
		c.mu.Unlock()
		return seen
	}
	var startOffset int64
	buckets := make(map[string][UsageParts]int64)
	lastID, lastKey := "", ""
	var lastUse [UsageParts]int64
	var latestCtx int64
	latestModel := ""
	if seen != nil && seen.ino == ino && seen.offset < size {
		startOffset = seen.offset
		buckets = cloneBuckets(seen.buckets)
		lastID = seen.lastID
		lastKey = seen.lastKey
		lastUse = seen.lastUse
		latestCtx = seen.latestCtx
		latestModel = seen.latestModel
	}
	c.stats.JSONLReads++
	c.mu.Unlock()

	raw, err := readFileRange(path, startOffset, size)
	if err != nil {
		return nil
	}
	nl := bytes.LastIndexByte(raw, '\n')
	if nl < 0 {
		if seen != nil {
			return seen
		}
		return &jsonlCacheRec{buckets: buckets}
	}
	data := raw[:nl+1]
	for _, line := range bytes.Split(data, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"usage"`)) {
			continue
		}
		var e map[string]any
		if json.Unmarshal(line, &e) != nil || e["type"] != "assistant" {
			continue
		}
		m, ok := e["message"].(map[string]any)
		if !ok {
			continue
		}
		u, ok := m["usage"].(map[string]any)
		if !ok {
			continue
		}
		use := claudeResponseParts(u)
		model := strVal(m["model"])
		if model == "" {
			model = "unknown"
		}
		speed := strVal(u["speed"])
		if speed == "" {
			speed = "standard"
		}
		bkey := localHourFromISO(e["timestamp"]) + "|" + model + "|" + speed
		msgID := strVal(m["id"])
		if msgID != "" && msgID == lastID {
			if prev, exists := buckets[lastKey]; exists {
				for i := 0; i < UsageParts; i++ {
					prev[i] -= lastUse[i]
				}
				buckets[lastKey] = prev
			}
		}
		cur := buckets[bkey]
		for i := 0; i < UsageParts; i++ {
			cur[i] += use[i]
		}
		buckets[bkey] = cur
		lastID, lastKey, lastUse = msgID, bkey, use
		if model != "" && model != "unknown" {
			latestModel = model
		}
		promptTok := use[0] + use[1] + use[2] + use[3]
		if promptTok > 0 {
			latestCtx = promptTok
		}
	}

	var totals [UsageParts]int64
	for _, v := range buckets {
		for i := 0; i < UsageParts; i++ {
			totals[i] += v[i]
		}
	}
	rec := &jsonlCacheRec{
		ino:         ino,
		mtimeNS:     mtime,
		size:        size,
		offset:      startOffset + int64(len(data)),
		buckets:     buckets,
		totals:      totals,
		lastID:      lastID,
		lastKey:     lastKey,
		lastUse:     lastUse,
		latestCtx:   latestCtx,
		latestModel: latestModel,
		hasUsage:    anyNonZero(totals),
	}
	c.mu.Lock()
	evictCacheIfFull(c.claudeJSONLCache, c.maxCache)
	c.claudeJSONLCache[path] = rec
	c.mu.Unlock()
	return rec
}

func (c *Collector) readCodexJSONL(path string, st os.FileInfo) *jsonlCacheRec {
	ino := fileInode(st)
	mtime := st.ModTime().UnixNano()
	size := st.Size()

	c.mu.Lock()
	seen := c.codexJSONLCache[path]
	if seen != nil && seen.ino == ino && seen.mtimeNS == mtime && seen.size == size {
		c.stats.CacheHits++
		c.mu.Unlock()
		return seen
	}
	var startOffset int64
	buckets := make(map[string][UsageParts]int64)
	var totals [UsageParts]int64
	var prevUncached, prevCached, prevOut int64
	var latestCtx int64
	latestModel := ""
	var reportedWindow *int64
	if seen != nil && seen.ino == ino && seen.offset < size {
		startOffset = seen.offset
		buckets = cloneBuckets(seen.buckets)
		totals = seen.totals
		prevUncached = seen.prevUncached
		prevCached = seen.prevCached
		prevOut = seen.prevOut
		latestCtx = seen.latestCtx
		latestModel = seen.latestModel
		if seen.reportedWindow != nil {
			v := *seen.reportedWindow
			reportedWindow = &v
		}
	}
	c.stats.JSONLReads++
	c.mu.Unlock()

	raw, err := readFileRange(path, startOffset, size)
	if err != nil {
		return nil
	}
	nl := bytes.LastIndexByte(raw, '\n')
	if nl < 0 {
		if seen != nil {
			return seen
		}
		return &jsonlCacheRec{buckets: buckets}
	}
	data := raw[:nl+1]
	for _, line := range bytes.Split(data, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"token_count"`)) &&
			!bytes.Contains(line, []byte(`"session_meta"`)) &&
			!bytes.Contains(line, []byte(`"turn_context"`)) {
			continue
		}
		var e map[string]any
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		etype := strings.ToLower(strVal(e["type"]))
		payload, ok := e["payload"].(map[string]any)
		if !ok {
			continue
		}
		if etype == "session_meta" || etype == "turn_context" {
			if m := strings.TrimSpace(strVal(payload["model"])); m != "" {
				latestModel = m
			}
			continue
		}
		if etype != "event_msg" || strings.ToLower(strVal(payload["type"])) != "token_count" {
			continue
		}
		info, ok := payload["info"].(map[string]any)
		if !ok {
			continue
		}
		if cw := SafeInt(info["model_context_window"]); cw > 0 {
			v := cw
			reportedWindow = &v
		}
		lastU, _ := info["last_token_usage"].(map[string]any)
		if lastU != nil {
			li := SafeInt(lastU["input_tokens"])
			lc := SafeInt(lastU["cached_input_tokens"])
			if li != 0 || lc != 0 {
				if li > lc {
					latestCtx = li
				} else {
					latestCtx = lc
				}
			}
		}
		totU, _ := info["total_token_usage"].(map[string]any)
		if totU != nil {
			ti := SafeInt(totU["input_tokens"])
			tc := SafeInt(totU["cached_input_tokens"])
			to := SafeInt(totU["output_tokens"])
			uncached := ti - tc
			if uncached < 0 {
				uncached = 0
			}
			if uncached != 0 || tc != 0 || to != 0 {
				dUn := maxInt64(0, uncached-prevUncached)
				dCa := maxInt64(0, tc-prevCached)
				dOut := maxInt64(0, to-prevOut)
				if dUn != 0 || dCa != 0 || dOut != 0 {
					bm := latestModel
					if bm == "" {
						bm = "codex"
					}
					bkey := localHourFromISO(e["timestamp"]) + "|" + bm + "|standard"
					prev := buckets[bkey]
					prev[0] += dUn
					prev[3] += dCa
					prev[4] += dOut
					buckets[bkey] = prev
				}
				prevUncached = maxInt64(prevUncached, uncached)
				prevCached = maxInt64(prevCached, tc)
				prevOut = maxInt64(prevOut, to)
				totals = [UsageParts]int64{prevUncached, 0, 0, prevCached, prevOut}
			}
		} else if lastU != nil {
			li := SafeInt(lastU["input_tokens"])
			lc := SafeInt(lastU["cached_input_tokens"])
			lo := SafeInt(lastU["output_tokens"])
			uncached := maxInt64(0, li-lc)
			if uncached != 0 || lc != 0 || lo != 0 {
				bm := latestModel
				if bm == "" {
					bm = "codex"
				}
				bkey := localHourFromISO(e["timestamp"]) + "|" + bm + "|standard"
				prev := buckets[bkey]
				prev[0] += uncached
				prev[3] += lc
				prev[4] += lo
				buckets[bkey] = prev
				totals[0] += uncached
				totals[3] += lc
				totals[4] += lo
			}
		}
	}

	rec := &jsonlCacheRec{
		ino:            ino,
		mtimeNS:        mtime,
		size:           size,
		offset:         startOffset + int64(len(data)),
		buckets:        buckets,
		totals:         totals,
		prevUncached:   prevUncached,
		prevCached:     prevCached,
		prevOut:        prevOut,
		latestCtx:      latestCtx,
		latestModel:    latestModel,
		reportedWindow: reportedWindow,
		hasUsage:       anyNonZero(totals) || latestCtx > 0,
	}
	c.mu.Lock()
	evictCacheIfFull(c.codexJSONLCache, c.maxCache)
	c.codexJSONLCache[path] = rec
	c.mu.Unlock()
	return rec
}

func findClaudeMain(sid string, claudeDirs []string) (string, os.FileInfo, bool) {
	if !isSafeSessionID(sid) {
		return "", nil, false
	}
	for _, cdir := range claudeDirs {
		if cdir == "" {
			continue
		}
		projects := filepath.Join(expandHome(cdir), "projects")
		entries, err := os.ReadDir(projects)
		if err != nil {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			cand := filepath.Join(projects, e.Name(), sid+".jsonl")
			if p, st, ok := safeFileInRoots(cand, []string{cdir}); ok {
				return p, st, true
			}
		}
	}
	return "", nil, false
}

func findCodexRollout(sid string, codexDirs []string) (string, os.FileInfo, bool) {
	if !isSafeSessionID(sid) {
		return "", nil, false
	}
	suffix := "-" + sid + ".jsonl"
	for _, cdir := range codexDirs {
		if cdir == "" {
			continue
		}
		sessions := filepath.Join(expandHome(cdir), "sessions")
		var exact, fuzzy []string
		_ = filepath.WalkDir(sessions, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
				return nil
			}
			if strings.HasPrefix(d.Name(), "rollout-") && strings.HasSuffix(d.Name(), suffix) {
				exact = append(exact, p)
			} else if strings.Contains(d.Name(), sid) {
				fuzzy = append(fuzzy, p)
			}
			return nil
		})
		sort.Strings(exact)
		for i := len(exact) - 1; i >= 0; i-- {
			if sp, st, ok := safeFileInRoots(exact[i], []string{cdir}); ok {
				return sp, st, true
			}
		}
		sort.Strings(fuzzy)
		for i := len(fuzzy) - 1; i >= 0; i-- {
			if sp, st, ok := safeFileInRoots(fuzzy[i], []string{cdir}); ok {
				return sp, st, true
			}
		}
	}
	return "", nil, false
}

func (c *Collector) collectRawSession(engine, sid, transcriptPath, agyDir string, claudeDirs, codexDirs, extraRoots []string) *rawSessionUsage {
	return c.collectRawSessionSince(engine, sid, transcriptPath, agyDir, claudeDirs, codexDirs, extraRoots, nil)
}

func (c *Collector) collectRawSessionSince(engine, sid, transcriptPath, agyDir string, claudeDirs, codexDirs, extraRoots []string, since *time.Time) *rawSessionUsage {
	eng := strings.ToLower(strings.TrimSpace(engine))
	sid = strings.TrimSpace(sid)
	cutoff, hasCutoff := staleSinceCutoff(since)

	switch eng {
	case "agy":
		if isSafeSessionID(sid) && agyDir != "" {
			cand := filepath.Join(agyDir, "conversations", sid+".db")
			if sp, st, ok := safeFileInRoots(cand, []string{agyDir}); ok {
				if hasCutoff && agyDBEffectiveModTime(sp, st).Before(cutoff) {
					c.mu.Lock()
					c.stats.SkippedStale++
					c.mu.Unlock()
				} else if rec := c.readAgyDBWithStat(sp, st); rec != nil && rec.HasUsage {
					return &rawSessionUsage{
						buckets:     rec.Buckets,
						totals:      rec.Totals,
						latestCtx:   rec.LatestCtx,
						latestModel: rec.LatestModel,
					}
				}
			}
		}
		roots := append([]string{agyDir}, extraRoots...)
		var tpath string
		var tst os.FileInfo
		var ok bool
		if transcriptPath != "" {
			tpath, tst, ok = safeFileInRoots(transcriptPath, roots)
		}
		if !ok && isSafeSessionID(sid) && agyDir != "" {
			cand := filepath.Join(agyDir, "brain", sid, ".system_generated", "logs", "transcript.jsonl")
			tpath, tst, ok = safeFileInRoots(cand, []string{agyDir})
		}
		if ok {
			if hasCutoff && tst.ModTime().Before(cutoff) {
				c.mu.Lock()
				c.stats.SkippedStale++
				c.mu.Unlock()
				return nil
			}
			if rec := c.readAgyJSONL(tpath, tst); rec != nil && rec.hasUsage {
				return &rawSessionUsage{
					buckets:     rec.buckets,
					totals:      rec.totals,
					latestCtx:   rec.latestCtx,
					latestModel: rec.latestModel,
				}
			}
		}
		return nil

	case "claude":
		allowed := append(append([]string(nil), claudeDirs...), extraRoots...)
		var mainPath string
		var mainSt os.FileInfo
		var ok bool
		if transcriptPath != "" {
			mainPath, mainSt, ok = safeFileInRoots(transcriptPath, allowed)
		}
		if !ok {
			mainPath, mainSt, ok = findClaudeMain(sid, claudeDirs)
		}
		if !ok {
			return nil
		}
		if hasCutoff && mainSt.ModTime().Before(cutoff) {
			c.mu.Lock()
			c.stats.SkippedStale++
			c.mu.Unlock()
			return nil
		}
		mainRec := c.readClaudeJSONL(mainPath, mainSt)
		if mainRec == nil {
			return nil
		}
		mergedBuckets := cloneBuckets(mainRec.buckets)
		totals := mainRec.totals
		effSID := sid
		if !isSafeSessionID(effSID) {
			stem := strings.TrimSuffix(filepath.Base(mainPath), filepath.Ext(mainPath))
			if isSafeSessionID(stem) {
				effSID = stem
			}
		}
		if effSID != "" {
			subDir := filepath.Join(filepath.Dir(mainPath), effSID, "subagents")
			subRoots := append([]string{filepath.Dir(mainPath)}, allowed...)
			if entries, err := os.ReadDir(subDir); err == nil {
				for _, e := range entries {
					if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
						continue
					}
					if sp, sst, ok := safeFileInRoots(filepath.Join(subDir, e.Name()), subRoots); ok {
						if hasCutoff && sst.ModTime().Before(cutoff) {
							c.mu.Lock()
							c.stats.SkippedStale++
							c.mu.Unlock()
							continue
						}
						if srec := c.readClaudeJSONL(sp, sst); srec != nil {
							for k, v := range srec.buckets {
								cur := mergedBuckets[k]
								for i := 0; i < UsageParts; i++ {
									cur[i] += v[i]
								}
								mergedBuckets[k] = cur
							}
							for i := 0; i < UsageParts; i++ {
								totals[i] += srec.totals[i]
							}
						}
					}
				}
			}
		}
		if !anyNonZero(totals) && mainRec.latestCtx == 0 {
			return nil
		}
		return &rawSessionUsage{
			buckets:     mergedBuckets,
			totals:      totals,
			latestCtx:   mainRec.latestCtx,
			latestModel: mainRec.latestModel,
		}

	case "codex":
		allowed := append(append([]string(nil), codexDirs...), extraRoots...)
		var rPath string
		var rSt os.FileInfo
		var ok bool
		if transcriptPath != "" {
			rPath, rSt, ok = safeFileInRoots(transcriptPath, allowed)
		}
		if !ok {
			rPath, rSt, ok = findCodexRollout(sid, codexDirs)
		}
		if !ok {
			return nil
		}
		if hasCutoff && rSt.ModTime().Before(cutoff) {
			c.mu.Lock()
			c.stats.SkippedStale++
			c.mu.Unlock()
			return nil
		}
		crec := c.readCodexJSONL(rPath, rSt)
		if crec == nil || !crec.hasUsage {
			return nil
		}
		return &rawSessionUsage{
			buckets:        crec.buckets,
			totals:         crec.totals,
			latestCtx:      crec.latestCtx,
			latestModel:    crec.latestModel,
			reportedWindow: crec.reportedWindow,
		}
	}
	return nil
}

// CollectSessionMetrics collects per-session context and cache-hit metrics.
func (c *Collector) CollectSessionMetrics(opts SessionCollectOptions) SessionMetrics {
	return c.CollectSessionContext(opts, nil).SessionMetrics
}

// CollectSessionContext collects detailed per-session context window, breakdown, model,
// remaining tokens, and estimated USD cost metrics from real transcript/DB usage data.
func (c *Collector) CollectSessionContext(opts SessionCollectOptions, customPrices map[string][UsageParts]float64) SessionContext {
	raw := c.collectRawSession(
		opts.Engine,
		opts.SessionID,
		opts.TranscriptPath,
		opts.AgyDir,
		opts.ClaudeDirs,
		opts.CodexDirs,
		opts.ExtraRoots,
	)
	if raw == nil {
		return SessionContext{
			Model: strings.TrimSpace(opts.Model),
		}
	}
	inp := raw.totals[0]
	cacheW5m := raw.totals[1]
	cacheW1h := raw.totals[2]
	cacheCreation := cacheW5m + cacheW1h
	cacheRead := raw.totals[3]
	output := raw.totals[4]
	totalTokens := inp + cacheCreation + cacheRead + output

	var ctxTokens *int64
	if raw.latestCtx > 0 {
		v := raw.latestCtx
		ctxTokens = &v
	}
	effModel := strings.TrimSpace(raw.latestModel)
	if effModel == "" {
		effModel = strings.TrimSpace(opts.Model)
	}
	safeSettings := ""
	if opts.ClaudeSettingsPath != "" {
		allowed := append(append([]string(nil), opts.ClaudeDirs...), opts.ExtraRoots...)
		if sp, _, ok := safeFileInRoots(opts.ClaudeSettingsPath, allowed); ok {
			safeSettings = sp
		}
	}
	var ctxWindow *int64
	if ctxTokens != nil {
		ctxWindow = ResolveContextWindow(effModel, opts.Engine, raw.reportedWindow, safeSettings, raw.latestCtx)
	}
	var remainingTokens *int64
	if ctxTokens != nil && ctxWindow != nil && *ctxWindow > 0 {
		rem := maxInt64(0, *ctxWindow-*ctxTokens)
		remainingTokens = &rem
	}
	var totalPtr *int64
	var bd *TokenBreakdown
	if totalTokens > 0 {
		v := totalTokens
		totalPtr = &v
		bd = &TokenBreakdown{
			InputTokens:           inp,
			CacheCreationTokens:   cacheCreation,
			CacheCreation5mTokens: cacheW5m,
			CacheCreation1hTokens: cacheW1h,
			CacheReadTokens:       cacheRead,
			OutputTokens:          output,
		}
	}

	var estUSD *float64
	var sumUSD float64
	priced := false
	for bkey, v := range raw.buckets {
		if !anyNonZero(v) {
			continue
		}
		parts := strings.Split(bkey, "|")
		model := "unknown"
		speed := "standard"
		if len(parts) > 1 {
			model = parts[1]
		}
		if len(parts) > 2 {
			speed = parts[2]
		}
		if usd, ok := CostOf(v, model, speed, customPrices); ok {
			sumUSD += usd
			priced = true
		}
	}
	if priced {
		v := math.RoundToEven(sumUSD*10000.0) / 10000.0
		estUSD = &v
	}

	return SessionContext{
		SessionMetrics: SessionMetrics{
			ContextPct:     CalcContextPct(ctxTokens, ctxWindow),
			ContextTokens:  ctxTokens,
			ContextWindow:  ctxWindow,
			CacheHitRate:   CalcCacheHitPct(inp, cacheCreation, cacheRead),
			TokensTotal:    totalPtr,
			TokenBreakdown: bd,
		},
		Model:            effModel,
		RemainingTokens:  remainingTokens,
		EstimatedCostUSD: estUSD,
	}
}

func historyDirBeforeCutoff(dirName string, cutoff time.Time) bool {
	if m := histMonthDirRe.FindStringSubmatch(dirName); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		if mo >= 1 && mo <= 12 {
			return y < cutoff.Year() || (y == cutoff.Year() && mo < int(cutoff.Month()))
		}
		return false
	}
	if m := histDayDirRe.FindStringSubmatch(dirName); m != nil {
		if d, err := time.Parse("2006-01-02", m[0]); err == nil {
			return d.Before(cutoff)
		}
	}
	return false
}

func historyFileBeforeCutoff(fileName string, cutoff time.Time) bool {
	if m := histFileDateRe.FindStringSubmatch(fileName); m != nil {
		if d, err := time.Parse("2006-01-02", m[1]+"-"+m[2]+"-"+m[3]); err == nil {
			return d.Before(cutoff)
		}
	}
	return false
}

type archivedSession struct {
	sessionID string
	engine    string
}

func archivedHistorySessions(home string, cutoff time.Time) []archivedSession {
	if home == "" {
		return nil
	}
	histRoot := filepath.Join(home, "history")
	realHist, err := filepath.EvalSymlinks(histRoot)
	if err != nil {
		return nil
	}
	var out []archivedSession
	dayEntries, err := os.ReadDir(realHist)
	if err != nil {
		return nil
	}
	for _, de := range dayEntries {
		if !de.IsDir() || blockedSecretDirNames[strings.ToLower(de.Name())] {
			continue
		}
		if historyDirBeforeCutoff(de.Name(), cutoff) {
			continue
		}
		dayDir := filepath.Join(realHist, de.Name())
		files, err := os.ReadDir(dayDir)
		if err != nil {
			continue
		}
		for _, fe := range files {
			if fe.IsDir() || !strings.HasSuffix(fe.Name(), ".md") || fe.Name() == "INDEX.md" {
				continue
			}
			if historyFileBeforeCutoff(fe.Name(), cutoff) {
				continue
			}
			sp, _, ok := safeFileInRoots(filepath.Join(dayDir, fe.Name()), []string{realHist})
			if !ok {
				continue
			}
			b, err := os.ReadFile(sp)
			if err != nil {
				continue
			}
			text := string(b)
			if !strings.HasPrefix(text, "---\n") {
				continue
			}
			parts := strings.SplitN(text, "\n---\n", 2)
			meta := make(map[string]any)
			for _, line := range strings.Split(parts[0], "\n")[1:] {
				k, v, has := strings.Cut(line, ": ")
				if !has {
					continue
				}
				var parsed any
				if json.Unmarshal([]byte(v), &parsed) == nil {
					meta[k] = parsed
				}
			}
			sid := strings.TrimSpace(strVal(meta["session"]))
			worker := strVal(meta["worker"])
			if sid != "" && isSafeSessionID(sid) && worker != "" && worker != "subagent" {
				out = append(out, archivedSession{
					sessionID: sid,
					engine:    strings.ToLower(strings.TrimSpace(strVal(meta["agent"]))),
				})
			}
		}
	}
	return out
}

// CollectTodaySummary computes today's global token total, cache hit rate, breakdown, and USD spend.
func (c *Collector) CollectTodaySummary(opts TodaySummaryOptions) TodaySummary {
	nowLocal := opts.Now
	if nowLocal.IsZero() {
		nowLocal = time.Now()
	}
	nowLocal = nowLocal.In(time.Local)
	today := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, time.Local)
	cutoff := today.AddDate(0, 0, -1)

	effTTL := c.todaySummaryTTL
	if opts.TTL != nil {
		effTTL = *opts.TTL
		if effTTL < 0 {
			effTTL = 0
		}
	}

	seenIDs := make(map[string]bool)
	seenPaths := make(map[string]bool)
	type cand struct {
		engine    string
		sid       string
		tpath     string
		codexDirs []string
	}
	var cands []cand
	var keyParts []string

	for _, item := range opts.SessionSources {
		eng := strings.ToLower(strings.TrimSpace(item.Engine))
		sid := strings.TrimSpace(item.SessionID)
		tp := strings.TrimSpace(item.TranscriptPath)
		extraCodex := append([]string(nil), opts.CodexDirs...)
		if strings.TrimSpace(item.CodexDir) != "" {
			extraCodex = append([]string{strings.TrimSpace(item.CodexDir)}, extraCodex...)
		}
		if sid != "" {
			if seenIDs[sid] {
				continue
			}
			seenIDs[sid] = true
		} else if tp != "" {
			if seenPaths[tp] {
				continue
			}
			seenPaths[tp] = true
		} else {
			continue
		}
		cands = append(cands, cand{engine: eng, sid: sid, tpath: tp, codexDirs: extraCodex})
		keyParts = append(keyParts, eng+"|"+sid+"|"+tp+"|"+item.CodexDir)
	}
	for _, sec := range SecretarySessionSources(opts.Home, "") {
		if seenIDs[sec.SessionID] {
			continue
		}
		seenIDs[sec.SessionID] = true
		cands = append(cands, cand{engine: sec.Engine, sid: sec.SessionID, codexDirs: opts.CodexDirs})
		keyParts = append(keyParts, sec.Engine+"|"+sec.SessionID+"||")
	}
	sort.Strings(keyParts)
	cacheKey := opts.Home + "|" + today.Format("2006-01-02") + "|" + opts.AgyDir + "|" + strings.Join(keyParts, ";")

	if !opts.ForceRefresh && effTTL > 0 {
		c.mu.Lock()
		if ent, ok := c.todayCache[cacheKey]; ok && time.Since(ent.ts) < effTTL {
			c.mu.Unlock()
			return cloneTodaySummary(ent.summary)
		}
		c.mu.Unlock()
	}

	for _, arch := range archivedHistorySessions(opts.Home, cutoff) {
		if seenIDs[arch.sessionID] {
			continue
		}
		seenIDs[arch.sessionID] = true
		cands = append(cands, cand{engine: arch.engine, sid: arch.sessionID, codexDirs: opts.CodexDirs})
	}

	var totInp, totW5m, totW1h, totRead, totOut int64
	var totalUSD float64
	hasUSD := false

	for _, cd := range cands {
		var raw *rawSessionUsage
		switch cd.engine {
		case "agy", "claude", "codex":
			raw = c.collectRawSessionSince(cd.engine, cd.sid, cd.tpath, opts.AgyDir, opts.ClaudeDirs, cd.codexDirs, []string{opts.Home}, &today)
		default:
			for _, probe := range []string{"claude", "agy", "codex"} {
				raw = c.collectRawSessionSince(probe, cd.sid, cd.tpath, opts.AgyDir, opts.ClaudeDirs, cd.codexDirs, []string{opts.Home}, &today)
				if raw != nil {
					break
				}
			}
		}
		if raw == nil {
			continue
		}
		for bkey, v := range raw.buckets {
			if !inPeriod(bkey, &today, nil) || !anyNonZero(v) {
				continue
			}
			parts := strings.Split(bkey, "|")
			model := "unknown"
			speed := "standard"
			if len(parts) > 1 {
				model = parts[1]
			}
			if len(parts) > 2 {
				speed = parts[2]
			}
			if usd, ok := CostOf(v, model, speed, opts.CustomPrices); ok {
				totalUSD += usd
				hasUSD = true
			}
			totInp += v[0]
			totW5m += v[1]
			totW1h += v[2]
			totRead += v[3]
			totOut += v[4]
		}
	}

	totWrite := totW5m + totW1h
	totPrompt := totInp + totWrite + totRead
	tokensToday := totPrompt + totOut

	var usdPtr *float64
	if hasUSD {
		v := math.RoundToEven(totalUSD*10000.0) / 10000.0
		usdPtr = &v
	}
	var tokPtr *int64
	var bd *TokenBreakdown
	if tokensToday > 0 {
		v := tokensToday
		tokPtr = &v
		bd = &TokenBreakdown{
			InputTokens:           totInp,
			CacheCreationTokens:   totWrite,
			CacheCreation5mTokens: totW5m,
			CacheCreation1hTokens: totW1h,
			CacheReadTokens:       totRead,
			OutputTokens:          totOut,
		}
	}

	res := TodaySummary{
		ComputedUSD:         usdPtr,
		TokensToday:         tokPtr,
		CacheHitRate:        CalcCacheHitPct(totInp, totWrite, totRead),
		TokenBreakdownToday: bd,
	}

	c.mu.Lock()
	evictCacheIfFull(c.todayCache, c.maxCache)
	c.todayCache[cacheKey] = todayCacheEntry{ts: time.Now(), summary: res}
	c.mu.Unlock()
	return cloneTodaySummary(res)
}

func cloneTodaySummary(s TodaySummary) TodaySummary {
	cp := s
	if s.ComputedUSD != nil {
		v := *s.ComputedUSD
		cp.ComputedUSD = &v
	}
	if s.TokensToday != nil {
		v := *s.TokensToday
		cp.TokensToday = &v
	}
	if s.CacheHitRate != nil {
		v := *s.CacheHitRate
		cp.CacheHitRate = &v
	}
	if s.TokenBreakdownToday != nil {
		bd := *s.TokenBreakdownToday
		cp.TokenBreakdownToday = &bd
	}
	return cp
}

func anyNonZero(v [UsageParts]int64) bool {
	return v[0] != 0 || v[1] != 0 || v[2] != 0 || v[3] != 0 || v[4] != 0
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func strVal(v any) string { return util.StrVal(v) }
