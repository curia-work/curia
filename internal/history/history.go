package history

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/util"
	"golang.org/x/sys/unix"
)

const (
	IndexRecentDefault = 50
	SummaryMaxDefault  = 80
	SearchLimitDefault = 20
	SearchLineMax      = 140
	TailDefault        = 15
)

var (
	MonthDirRe       = regexp.MustCompile(`^\d{4}-\d{2}$`)
	ShardDirBulletRe = regexp.MustCompile(`^\* \d{4}-\d{2}\s+\(\d+\s+(?:条|entries)\)\s+→\s+\d{4}-\d{2}/INDEX\.md$`)
	newlineRunRe     = regexp.MustCompile(`[\r\n]+`)
)

// Entry represents one parsed history index entry.
type Entry struct {
	Raw     string   `json:"-"`
	Date    string   `json:"date"`
	Project string   `json:"project"`
	Worker  string   `json:"worker"`
	Status  string   `json:"status"`
	Summary string   `json:"summary"`
	Tags    []string `json:"tags"`
	Rel     string   `json:"rel"`
	Month   string   `json:"-"`
}

// EntryJSON is the JSON representation returned by `curia history search/tail --json`.
type EntryJSON struct {
	Date    string   `json:"date"`
	Project string   `json:"project"`
	Worker  string   `json:"worker"`
	Status  string   `json:"status"`
	Summary string   `json:"summary"`
	Tags    []string `json:"tags"`
	Rel     string   `json:"rel"`
	Path    string   `json:"path"`
}

// MonthShard points to a single YYYY-MM/INDEX.md file.
type MonthShard struct {
	Month string
	Path  string
}

// FilterOptions configures FilterEntries.
type FilterOptions struct {
	Query       []string
	Project     string
	Worker      string
	Tags        []string
	Since       string
	Until       string
	NoDelegated bool
	NoReview    bool
}

// ReindexResult is returned by Store.Reindex (matches `curia history reindex --json`).
type ReindexResult struct {
	Months         map[string]int `json:"months"`
	Total          int            `json:"total"`
	HotCount       int            `json:"hot_count"`
	Recovered      int            `json:"recovered"`
	Skipped        int            `json:"skipped"`
	TopBytesBefore int            `json:"top_bytes_before"`
	TopBytesAfter  int            `json:"top_bytes_after"`
	Backup         *string        `json:"backup"`
	ChangedFiles   int            `json:"changed_files"`
}

// Store manages sharded history/YYYY-MM/INDEX.md and top-level history/INDEX.md.
type Store struct {
	Home string
	Cfg  *config.Config
	Now  func() time.Time
}

// NewStore creates a history Store bound to home (loading config.json if cfg is nil).
func NewStore(home string, cfg *config.Config) *Store {
	if home == "" {
		home = config.DefaultHome()
	}
	if cfg == nil {
		cfg = config.Load(home)
	}
	return &Store{
		Home: home,
		Cfg:  cfg,
		Now:  time.Now,
	}
}

func (s *Store) tr(zh, en string) string {
	if s.Cfg != nil {
		return s.Cfg.Tr(zh, en)
	}
	return zh
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// HistoryDir returns <home>/history.
func (s *Store) HistoryDir() string {
	return filepath.Join(s.Home, "history")
}

// SummaryMax returns configured history_summary_max (default 80).
func (s *Store) SummaryMax() int {
	if s.Cfg == nil || s.Cfg.Raw == nil {
		return SummaryMaxDefault
	}
	raw, exists := s.Cfg.Raw["history_summary_max"]
	if !exists || raw == nil {
		return SummaryMaxDefault
	}
	if n, ok := anyToInt(raw); ok {
		return n
	}
	return SummaryMaxDefault
}

// RecentLimit returns configured history_index_recent (default 50, clamped >= 0).
func (s *Store) RecentLimit() int {
	if s.Cfg == nil || s.Cfg.Raw == nil {
		return IndexRecentDefault
	}
	raw, exists := s.Cfg.Raw["history_index_recent"]
	if !exists || raw == nil {
		return IndexRecentDefault
	}
	if n, ok := anyToInt(raw); ok {
		if n < 0 {
			return 0
		}
		return n
	}
	return IndexRecentDefault
}

func anyToInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		if err == nil {
			return int(n), true
		}
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err == nil {
			return n, true
		}
	}
	return 0, false
}

// ValidateMonth validates a YYYY-MM month argument (empty string returns "", nil).
func (s *Store) ValidateMonth(month string) (string, error) {
	if month == "" {
		return "", nil
	}
	m := strings.TrimSpace(month)
	if !MonthDirRe.MatchString(m) {
		return "", errors.New(s.tr(
			fmt.Sprintf("无效的 --month 参数：%q（需要 YYYY-MM，例如 2026-12）", month),
			fmt.Sprintf("invalid --month value: %q (expected YYYY-MM, e.g. 2026-12)", month),
		))
	}
	mm, err := strconv.Atoi(m[5:7])
	if err != nil || mm < 1 || mm > 12 {
		return "", errors.New(s.tr(
			fmt.Sprintf("无效的 --month 参数：%q（需要 YYYY-MM，例如 2026-12）", month),
			fmt.Sprintf("invalid --month value: %q (expected YYYY-MM, e.g. 2026-12)", month),
		))
	}
	return m, nil
}

// NormalizeSummary collapses whitespace and truncates by rune count with trailing ellipsis.
func NormalizeSummary(summary string, maxLen int) string {
	s := strings.Join(strings.Fields(summary), " ")
	if maxLen > 0 {
		runes := []rune(s)
		if len(runes) > maxLen {
			cut := maxLen - 1
			if cut < 1 {
				cut = 1
			}
			return strings.TrimRightFunc(string(runes[:cut]), unicode.IsSpace) + "…"
		}
	}
	return s
}

func truncateRunes(s string, maxLen int) string { return util.TruncateEllipsis(s, maxLen) }

// MonthFor extracts YYYY-MM from rel path or date string, defaulting to today's month.
func MonthFor(rel, date string, now time.Time) string {
	if idx := strings.IndexByte(rel, '/'); idx > 0 {
		first := rel[:idx]
		if MonthDirRe.MatchString(first) {
			return first
		}
	}
	if len(date) >= 7 && MonthDirRe.MatchString(date[:7]) {
		return date[:7]
	}
	return now.Format("2006-01")
}

func splitLines(s string) []string { return util.SplitLines(s) }

// ParseLine parses one `- date · project · worker · status · summary [· #tags] → rel` line.
func ParseLine(line string) *Entry {
	return parseLineWithNow(line, time.Now())
}

func parseLineWithNow(line string, now time.Time) *Entry {
	raw := strings.TrimSpace(strings.Join(splitLines(line), " "))
	if !strings.HasPrefix(raw, "- ") {
		return nil
	}
	arrowIdx := strings.LastIndex(raw, " → ")
	if arrowIdx < 0 {
		return nil
	}
	body := raw[:arrowIdx]
	rel := strings.TrimSpace(raw[arrowIdx+len(" → "):])
	if rel == "" {
		return nil
	}
	fields := strings.SplitN(body[2:], " · ", 5)
	if len(fields) < 5 {
		return nil
	}
	date := strings.TrimSpace(fields[0])
	project := strings.TrimSpace(fields[1])
	worker := strings.TrimSpace(fields[2])
	status := strings.TrimSpace(fields[3])
	rest := fields[4]

	summary := rest
	tagsPart := ""
	trimmedRest := strings.TrimRightFunc(rest, unicode.IsSpace)
	if strings.HasSuffix(trimmedRest, " ·") {
		summary = trimmedRest[:len(trimmedRest)-len(" ·")]
		tagsPart = ""
	} else if sepIdx := strings.LastIndex(rest, " · "); sepIdx >= 0 {
		candSummary := rest[:sepIdx]
		candTags := rest[sepIdx+len(" · "):]
		tokens := strings.Fields(candTags)
		allHash := true
		for _, tok := range tokens {
			if !strings.HasPrefix(tok, "#") {
				allHash = false
				break
			}
		}
		if len(tokens) == 0 || allHash {
			summary = candSummary
			tagsPart = candTags
		}
	}

	tags := []string{}
	for _, tok := range strings.Fields(tagsPart) {
		if strings.HasPrefix(tok, "#") {
			tags = append(tags, strings.TrimLeft(tok, "#"))
		}
	}

	return &Entry{
		Raw:     raw,
		Date:    date,
		Project: project,
		Worker:  worker,
		Status:  status,
		Summary: strings.Join(strings.Fields(summary), " "),
		Tags:    tags,
		Rel:     rel,
		Month:   MonthFor(rel, date, now),
	}
}

// IsDelegated returns true if the entry carries the `#delegated` tag (case-insensitive).
func IsDelegated(e Entry) bool {
	for _, t := range e.Tags {
		if strings.ToLower(t) == "delegated" {
			return true
		}
	}
	return false
}

// FormatEntry renders an Entry to an index line. When maxSummary is nil and e.Raw is
// single-line, returns e.Raw verbatim to preserve legacy summaries losslessly.
func (s *Store) FormatEntry(e Entry, maxSummary *int) string {
	if maxSummary == nil && e.Raw != "" && !strings.Contains(e.Raw, "\n") {
		return e.Raw
	}
	lim := s.SummaryMax()
	if maxSummary != nil {
		lim = *maxSummary
	}
	summary := NormalizeSummary(e.Summary, lim)
	tagParts := make([]string, 0, len(e.Tags))
	for _, t := range e.Tags {
		tagParts = append(tagParts, "#"+t)
	}
	tagsStr := strings.Join(tagParts, " ")
	return fmt.Sprintf("- %s · %s · %s · %s · %s · %s → %s",
		e.Date, e.Project, e.Worker, e.Status, summary, tagsStr, e.Rel)
}

// FormatSearchLine renders an Entry capped at maxLen runes while strictly preserving ` → rel`.
func FormatSearchLine(e Entry, maxLen int) string {
	if maxLen <= 0 {
		maxLen = SearchLineMax
	}
	prefix := fmt.Sprintf("- %s · %s · %s · %s · ", e.Date, e.Project, e.Worker, e.Status)
	suffix := fmt.Sprintf(" → %s", e.Rel)
	tagParts := make([]string, 0, len(e.Tags))
	for _, t := range e.Tags {
		tagParts = append(tagParts, "#"+t)
	}
	tagsStr := strings.Join(tagParts, " ")
	summary := strings.Join(strings.Fields(e.Summary), " ")
	full := prefix + summary
	if tagsStr != "" {
		full += " · " + tagsStr
	}
	full += suffix
	if utf8.RuneCountInString(full) <= maxLen {
		return full
	}
	budget := maxLen - utf8.RuneCountInString(prefix) - utf8.RuneCountInString(suffix)
	if tagsStr != "" && budget-(utf8.RuneCountInString(tagsStr)+3) >= 20 {
		sumBudget := budget - (utf8.RuneCountInString(tagsStr) + 3)
		shortSum := truncateRunes(summary, sumBudget)
		return prefix + shortSum + " · " + tagsStr + suffix
	}
	if budget <= 1 {
		return prefix + "…" + suffix
	}
	shortSum := truncateRunes(summary, budget)
	return prefix + shortSum + suffix
}

func (s *Store) withIndexLock(fn func() error) error {
	histDir := s.HistoryDir()
	if err := os.MkdirAll(histDir, 0o755); err != nil {
		return err
	}
	lockPath := filepath.Join(histDir, ".index.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }()
	return fn()
}

func writeAtomic(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%d.%s.tmp", filepath.Base(path), os.Getpid(), hex.EncodeToString(rb[:])))
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// MonthShards returns all existing history/YYYY-MM/INDEX.md shards sorted by month.
func (s *Store) MonthShards() []MonthShard {
	root := s.HistoryDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []MonthShard
	for _, de := range entries {
		if !de.IsDir() || !MonthDirRe.MatchString(de.Name()) {
			continue
		}
		idx := filepath.Join(root, de.Name(), "INDEX.md")
		if fi, err := os.Stat(idx); err == nil && !fi.IsDir() {
			out = append(out, MonthShard{Month: de.Name(), Path: idx})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Month < out[j].Month })
	return out
}

// TopIsSharded detects whether top-level history/INDEX.md is already in sharded format.
func (s *Store) TopIsSharded(text string, checkDiskShards bool) bool {
	lines := splitLines(text)
	hasHeader := false
	hasDirBullet := false
	for _, l := range lines {
		st := strings.TrimSpace(l)
		if st == "## 月度索引" || st == "## Monthly indexes" {
			hasHeader = true
		}
		if ShardDirBulletRe.MatchString(st) {
			hasDirBullet = true
		}
	}
	if !hasHeader && !hasDirBullet {
		return false
	}
	if checkDiskShards && len(s.MonthShards()) == 0 {
		for _, l := range lines {
			if strings.HasPrefix(l, "- ") {
				return false
			}
		}
	}
	return true
}

func (s *Store) backupIndex(indexPath string) (string, error) {
	backups := filepath.Join(s.Home, "backups")
	if err := os.MkdirAll(backups, 0o755); err != nil {
		return "", err
	}
	ts := s.now().Local().Format("20060102-150405")
	dst := filepath.Join(backups, fmt.Sprintf("history-INDEX-%s.md", ts))
	for n := 2; ; n++ {
		if _, err := os.Stat(dst); os.IsNotExist(err) {
			break
		}
		dst = filepath.Join(backups, fmt.Sprintf("history-INDEX-%s-%d.md", ts, n))
	}
	data, err := os.ReadFile(indexPath)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return "", err
	}
	return dst, nil
}

func (s *Store) renderMonthIndex(month string, entries []Entry) string {
	header := s.tr(fmt.Sprintf("# curia 历史索引（%s）", month), fmt.Sprintf("# curia history index (%s)", month))
	lines := make([]string, 0, len(entries)+2)
	lines = append(lines, header, "")
	for _, e := range entries {
		lines = append(lines, s.FormatEntry(e, nil))
	}
	return strings.Join(lines, "\n") + "\n"
}

func (s *Store) renderTopIndex(monthCounts map[string]int, hotEntries []Entry, recentLimit int) string {
	maxSum := s.SummaryMax()
	lines := []string{
		s.tr("# curia 历史索引", "# curia history index"),
		"",
		s.tr(
			fmt.Sprintf("> 权威全量索引按月分片在 `YYYY-MM/INDEX.md`；本文件仅保留月度目录与最近 %d 条主任务热窗（不含 `#delegated`）。检索旧事用 `curia history search <关键词>` 或 `curia history tail`。", recentLimit),
			fmt.Sprintf("> Authoritative full indexes live in `YYYY-MM/INDEX.md`; this file keeps only the monthly directory and the latest %d main-task window (excluding `#delegated`). Use `curia history search <query>` or `curia history tail`.", recentLimit),
		),
		"",
		s.tr("## 月度索引", "## Monthly indexes"),
	}
	months := make([]string, 0, len(monthCounts))
	for m := range monthCounts {
		months = append(months, m)
	}
	sort.Slice(months, func(i, j int) bool { return months[i] > months[j] })
	for _, m := range months {
		cnt := monthCounts[m]
		lines = append(lines, s.tr(
			fmt.Sprintf("* %s (%d 条) → %s/INDEX.md", m, cnt, m),
			fmt.Sprintf("* %s (%d entries) → %s/INDEX.md", m, cnt, m),
		))
	}
	lines = append(lines,
		"",
		s.tr(
			fmt.Sprintf("## 最近主任务（%d 条，正序）", len(hotEntries)),
			fmt.Sprintf("## Recent tasks (%d, oldest first)", len(hotEntries)),
		),
	)
	for _, e := range hotEntries {
		lines = append(lines, s.FormatEntry(e, &maxSum))
	}
	return strings.Join(lines, "\n") + "\n"
}

type hotCandidate struct {
	date     string
	isNewest int
	mIdx     int
	lIdx     int
	entry    Entry
}

func (s *Store) rebuildTopIndexLocked(newestRel string) (int, error) {
	histDir := s.HistoryDir()
	shards := s.MonthShards()
	monthCounts := map[string]int{}
	var candidates []hotCandidate
	now := s.now()

	for mIdx, sh := range shards {
		rawBytes, err := os.ReadFile(sh.Path)
		if err != nil {
			continue
		}
		validCount := 0
		lIdx := 0
		for _, line := range splitLines(string(rawBytes)) {
			if !strings.HasPrefix(line, "- ") {
				continue
			}
			entry := parseLineWithNow(line, now)
			if entry == nil {
				lIdx++
				continue
			}
			validCount++
			if !IsDelegated(*entry) {
				isNew := 0
				if newestRel != "" && entry.Rel == newestRel {
					isNew = 1
				}
				candidates = append(candidates, hotCandidate{
					date:     entry.Date,
					isNewest: isNew,
					mIdx:     mIdx,
					lIdx:     lIdx,
					entry:    *entry,
				})
			}
			lIdx++
		}
		monthCounts[sh.Month] = validCount
	}

	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.date != b.date {
			return a.date < b.date
		}
		if a.isNewest != b.isNewest {
			return a.isNewest < b.isNewest
		}
		if a.mIdx != b.mIdx {
			return a.mIdx < b.mIdx
		}
		return a.lIdx < b.lIdx
	})

	recentLimit := s.RecentLimit()
	var hotEntries []Entry
	if recentLimit > 0 {
		start := len(candidates) - recentLimit
		if start < 0 {
			start = 0
		}
		for _, c := range candidates[start:] {
			hotEntries = append(hotEntries, c.entry)
		}
	}

	rendered := s.renderTopIndex(monthCounts, hotEntries, recentLimit)
	top := filepath.Join(histDir, "INDEX.md")
	existing, err := os.ReadFile(top)
	if err != nil || string(existing) != rendered {
		if err := writeAtomic(top, rendered); err != nil {
			return 0, err
		}
	}
	return len(hotEntries), nil
}

func (s *Store) migrateLegacyTopIndexLocked(stderr io.Writer) (int, error) {
	histDir := s.HistoryDir()
	top := filepath.Join(histDir, "INDEX.md")
	rawBytes, err := os.ReadFile(top)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	text := string(rawBytes)
	if s.TopIsSharded(text, true) {
		return 0, nil
	}
	now := s.now()
	var legacyEntries []Entry
	skipped := 0
	for _, l := range splitLines(text) {
		if !strings.HasPrefix(l, "- ") {
			continue
		}
		parsed := parseLineWithNow(l, now)
		if parsed != nil {
			legacyEntries = append(legacyEntries, *parsed)
		} else {
			skipped++
		}
	}
	if len(legacyEntries) == 0 {
		if skipped > 0 {
			backupPath, berr := s.backupIndex(top)
			if berr != nil {
				return skipped, berr
			}
			if stderr != nil {
				fmt.Fprintln(stderr, s.tr(
					fmt.Sprintf("注意：旧 history/INDEX.md 含 %d 条非标准行已跳过（原文件已备份至 %s）。", skipped, backupPath),
					fmt.Sprintf("Note: skipped %d non-standard lines in legacy history/INDEX.md (backed up to %s).", skipped, backupPath),
				))
			}
		}
		return skipped, nil
	}

	backupPath, berr := s.backupIndex(top)
	if berr != nil {
		return skipped, berr
	}
	if skipped > 0 && stderr != nil {
		fmt.Fprintln(stderr, s.tr(
			fmt.Sprintf("注意：迁移旧 history/INDEX.md 时跳过 %d 条非标准行（原文件已备份至 %s）。", skipped, backupPath),
			fmt.Sprintf("Note: skipped %d non-standard lines migrating legacy history/INDEX.md (backed up to %s).", skipped, backupPath),
		))
	}

	byMonth := map[string][]Entry{}
	var monthOrder []string
	for _, e := range legacyEntries {
		if _, ok := byMonth[e.Month]; !ok {
			monthOrder = append(monthOrder, e.Month)
		}
		byMonth[e.Month] = append(byMonth[e.Month], e)
	}

	for _, month := range monthOrder {
		entries := byMonth[month]
		shard := filepath.Join(histDir, month, "INDEX.md")
		var existing []Entry
		seen := map[string]bool{}
		if b, err := os.ReadFile(shard); err == nil {
			for _, l := range splitLines(string(b)) {
				if !strings.HasPrefix(l, "- ") {
					continue
				}
				if pe := parseLineWithNow(l, now); pe != nil {
					existing = append(existing, *pe)
					seen[pe.Rel] = true
				}
			}
		}
		merged := append([]Entry{}, existing...)
		for _, e := range entries {
			if !seen[e.Rel] {
				merged = append(merged, e)
				seen[e.Rel] = true
			}
		}
		if err := writeAtomic(shard, s.renderMonthIndex(month, merged)); err != nil {
			return skipped, err
		}
	}
	return skipped, nil
}

// IndexAdd adds or replaces an entry for rel in its monthly shard and updates top-level INDEX.md.
func (s *Store) IndexAdd(rel, line string, stderr io.Writer) error {
	return s.withIndexLock(func() error {
		histDir := s.HistoryDir()
		if _, err := s.migrateLegacyTopIndexLocked(stderr); err != nil {
			return err
		}
		cleanLine := strings.TrimLeftFunc(newlineRunRe.ReplaceAllString(line, " "), unicode.IsSpace)
		fullLine := fmt.Sprintf("%s → %s", cleanLine, rel)
		now := s.now()
		parsed := parseLineWithNow(fullLine, now)
		var month string
		if parsed != nil {
			maxSum := s.SummaryMax()
			fullLine = s.FormatEntry(*parsed, &maxSum)
			month = parsed.Month
		} else {
			month = MonthFor(rel, "", now)
		}

		shard := filepath.Join(histDir, month, "INDEX.md")
		var lines []string
		if b, err := os.ReadFile(shard); err == nil {
			lines = splitLines(string(b))
		} else {
			lines = []string{
				s.tr(fmt.Sprintf("# curia 历史索引（%s）", month), fmt.Sprintf("# curia history index (%s)", month)),
				"",
			}
		}
		suffix := "→ " + rel
		filtered := make([]string, 0, len(lines)+1)
		for _, l := range lines {
			if strings.HasPrefix(l, "- ") && strings.HasSuffix(strings.TrimRightFunc(l, unicode.IsSpace), suffix) {
				continue
			}
			filtered = append(filtered, l)
		}
		filtered = append(filtered, fullLine)
		if err := writeAtomic(shard, strings.Join(filtered, "\n")+"\n"); err != nil {
			return err
		}
		_, err := s.rebuildTopIndexLocked(rel)
		return err
	})
}

func (s *Store) synthesizeEntryFromFile(path string) *Entry {
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	text := string(rawBytes)
	if !strings.HasPrefix(text, "---\n") {
		return nil
	}
	sepIdx := strings.Index(text, "\n---\n")
	if sepIdx < 0 {
		return nil
	}
	head := text[:sepIdx]
	body := text[sepIdx+len("\n---\n"):]

	meta := map[string]any{}
	headLines := splitLines(head)
	if len(headLines) > 1 {
		for _, l := range headLines[1:] {
			key, val, ok := strings.Cut(l, ": ")
			if !ok {
				continue
			}
			var decoded any
			if err := json.Unmarshal([]byte(val), &decoded); err == nil {
				meta[key] = decoded
			}
		}
	}
	if meta["worker"] == nil && meta["date"] == nil {
		return nil
	}
	base := filepath.Base(path)
	dateStr := ""
	if v, ok := meta["date"]; ok && v != nil {
		dateStr = fmt.Sprintf("%v", v)
	}
	if dateStr == "" && len(base) >= 10 {
		dateStr = base[:10]
	}
	if len(dateStr) > 10 {
		dateStr = dateStr[:10]
	}

	project := ""
	if v, ok := meta["project"]; ok && v != nil {
		ps := fmt.Sprintf("%v", v)
		if ps != "" {
			project = filepath.Base(ps)
		}
	}

	worker := ""
	if v, ok := meta["worker"]; ok && v != nil {
		worker = fmt.Sprintf("%v", v)
	}
	if worker == "" {
		worker = strings.TrimSuffix(base, filepath.Ext(base))
	}

	status := "DONE"
	if v, ok := meta["status"]; ok && v != nil {
		if sv := fmt.Sprintf("%v", v); sv != "" {
			status = sv
		}
	}

	tags := []string{}
	if rawTags, ok := meta["tags"].([]any); ok {
		for _, t := range rawTags {
			if t != nil {
				ts := fmt.Sprintf("%v", t)
				if ts != "" {
					tags = append(tags, ts)
				}
			}
		}
	}

	summary := ""
	prefixedBody := "\n" + body
	for _, heading := range []string{"## 结果", "## Result", "## 任务", "## Task"} {
		marker := "\n" + heading + "\n"
		idx := strings.Index(prefixedBody, marker)
		if idx < 0 {
			continue
		}
		sec := prefixedBody[idx+len(marker):]
		if nextH := strings.Index(sec, "\n## "); nextH >= 0 {
			sec = sec[:nextH]
		}
		for _, sline := range splitLines(sec) {
			cand := strings.TrimSpace(sline)
			if cand == "" || cand == "（worker 未给出 RESULT）" || cand == "(the worker gave no RESULT)" || cand == "无" || cand == "none" {
				continue
			}
			summary = cand
			break
		}
		if summary != "" {
			break
		}
	}

	rel, err := filepath.Rel(s.HistoryDir(), path)
	if err != nil {
		return nil
	}
	rel = filepath.ToSlash(rel)
	maxSum := s.SummaryMax()
	e := &Entry{
		Date:    dateStr,
		Project: project,
		Worker:  worker,
		Status:  status,
		Summary: NormalizeSummary(summary, maxSum),
		Tags:    tags,
		Rel:     rel,
		Month:   MonthFor(rel, dateStr, s.now()),
	}
	e.Raw = s.FormatEntry(*e, &maxSum)
	return e
}

type orderedEntry struct {
	seq   int
	entry Entry
}

// Reindex rebuilds all monthly history/YYYY-MM/INDEX.md shards and the top-level hot window.
func (s *Store) Reindex(backup bool) (*ReindexResult, error) {
	var result *ReindexResult
	err := s.withIndexLock(func() error {
		histDir := s.HistoryDir()
		top := filepath.Join(histDir, "INDEX.md")
		topBeforeBytes, topReadErr := os.ReadFile(top)
		topExists := topReadErr == nil
		topBeforeText := ""
		topBytesBefore := 0
		if topExists {
			topBeforeText = string(topBeforeBytes)
			topBytesBefore = len(topBeforeBytes)
		}
		topWasSharded := topBeforeText != "" && s.TopIsSharded(topBeforeText, true)

		byRel := map[string]orderedEntry{}
		seq := 0
		skipped := 0
		now := s.now()

		// 1. Existing monthly shards (authoritative full lines)
		for _, sh := range s.MonthShards() {
			b, rerr := os.ReadFile(sh.Path)
			if rerr != nil {
				continue
			}
			for _, line := range splitLines(string(b)) {
				if !strings.HasPrefix(line, "- ") {
					continue
				}
				entry := parseLineWithNow(line, now)
				if entry == nil {
					skipped++
					continue
				}
				byRel[entry.Rel] = orderedEntry{seq: seq, entry: *entry}
				seq++
			}
		}

		// 2. Top-level INDEX.md (merge entries absent from shards; prefer un-truncated legacy lines)
		if topBeforeText != "" {
			for _, line := range splitLines(topBeforeText) {
				if !strings.HasPrefix(line, "- ") {
					continue
				}
				entry := parseLineWithNow(line, now)
				if entry == nil {
					skipped++
					continue
				}
				prev, exists := byRel[entry.Rel]
				if !exists {
					byRel[entry.Rel] = orderedEntry{seq: seq, entry: *entry}
					seq++
				} else if !topWasSharded {
					if entry.Date > prev.entry.Date || (entry.Date == prev.entry.Date && utf8.RuneCountInString(entry.Summary) > utf8.RuneCountInString(prev.entry.Summary)) {
						byRel[entry.Rel] = orderedEntry{seq: prev.seq, entry: *entry}
					}
				}
			}
		}

		// 3. Scan disk archives history/YYYY-MM/*.md for frontmatter files absent from indexes
		recovered := 0
		if dirEntries, derr := os.ReadDir(histDir); derr == nil {
			var mdirs []string
			for _, de := range dirEntries {
				if de.IsDir() && MonthDirRe.MatchString(de.Name()) {
					mdirs = append(mdirs, de.Name())
				}
			}
			sort.Strings(mdirs)
			for _, md := range mdirs {
				mpath := filepath.Join(histDir, md)
				files, ferr := filepath.Glob(filepath.Join(mpath, "*.md"))
				if ferr != nil {
					continue
				}
				sort.Strings(files)
				for _, p := range files {
					if filepath.Base(p) == "INDEX.md" {
						continue
					}
					rel, rerr := filepath.Rel(histDir, p)
					if rerr != nil {
						continue
					}
					rel = filepath.ToSlash(rel)
					if _, exists := byRel[rel]; exists {
						continue
					}
					if synth := s.synthesizeEntryFromFile(p); synth != nil {
						byRel[rel] = orderedEntry{seq: seq, entry: *synth}
						seq++
						recovered++
					}
				}
			}
		}

		// Group by month, preserving chronological order stably.
		byMonth := map[string][]orderedEntry{}
		for _, oe := range byRel {
			byMonth[oe.entry.Month] = append(byMonth[oe.entry.Month], oe)
		}

		months := make([]string, 0, len(byMonth))
		for m := range byMonth {
			months = append(months, m)
		}
		sort.Strings(months)

		monthCounts := map[string]int{}
		renderedShards := map[string]string{}
		var hotCandidates []hotCandidate

		for mIdx, month := range months {
			items := byMonth[month]
			sort.Slice(items, func(i, j int) bool {
				if items[i].entry.Date != items[j].entry.Date {
					return items[i].entry.Date < items[j].entry.Date
				}
				return items[i].seq < items[j].seq
			})
			entries := make([]Entry, len(items))
			for lIdx, it := range items {
				entries[lIdx] = it.entry
				if !IsDelegated(it.entry) {
					hotCandidates = append(hotCandidates, hotCandidate{
						date:  it.entry.Date,
						mIdx:  mIdx,
						lIdx:  lIdx,
						entry: it.entry,
					})
				}
			}
			monthCounts[month] = len(entries)
			renderedShards[month] = s.renderMonthIndex(month, entries)
		}

		sort.Slice(hotCandidates, func(i, j int) bool {
			a, b := hotCandidates[i], hotCandidates[j]
			if a.date != b.date {
				return a.date < b.date
			}
			if a.mIdx != b.mIdx {
				return a.mIdx < b.mIdx
			}
			return a.lIdx < b.lIdx
		})

		recentLimit := s.RecentLimit()
		var hotEntries []Entry
		if recentLimit > 0 {
			start := len(hotCandidates) - recentLimit
			if start < 0 {
				start = 0
			}
			for _, c := range hotCandidates[start:] {
				hotEntries = append(hotEntries, c.entry)
			}
		}

		renderedTop := s.renderTopIndex(monthCounts, hotEntries, recentLimit)

		var backupPtr *string
		if backup && topExists && topBeforeText != renderedTop {
			bp, berr := s.backupIndex(top)
			if berr != nil {
				return berr
			}
			backupPtr = &bp
		}

		changedFiles := 0
		for _, month := range months {
			content := renderedShards[month]
			shard := filepath.Join(histDir, month, "INDEX.md")
			existing, rerr := os.ReadFile(shard)
			if rerr != nil || string(existing) != content {
				if err := writeAtomic(shard, content); err != nil {
					return err
				}
				changedFiles++
			}
		}

		if !topExists || topBeforeText != renderedTop {
			if err := writeAtomic(top, renderedTop); err != nil {
				return err
			}
			changedFiles++
		}

		result = &ReindexResult{
			Months:         monthCounts,
			Total:          len(byRel),
			HotCount:       len(hotEntries),
			Recovered:      recovered,
			Skipped:        skipped,
			TopBytesBefore: topBytesBefore,
			TopBytesAfter:  len([]byte(renderedTop)),
			Backup:         backupPtr,
			ChangedFiles:   changedFiles,
		}
		return nil
	})
	return result, err
}

// LoadEntries loads history entries in chronological order from monthly shards
// (falling back to top-level history/INDEX.md when no monthly shards exist yet).
func (s *Store) LoadEntries(month string) ([]Entry, error) {
	validMonth, err := s.ValidateMonth(month)
	if err != nil {
		return nil, err
	}
	histDir := s.HistoryDir()
	shards := s.MonthShards()
	type loadedItem struct {
		date  string
		mIdx  int
		order int
		entry Entry
	}
	byRel := map[string]loadedItem{}
	order := 0
	now := s.now()

	if len(shards) > 0 {
		mIdx := 0
		for _, sh := range shards {
			if validMonth != "" && sh.Month != validMonth {
				continue
			}
			b, rerr := os.ReadFile(sh.Path)
			if rerr != nil {
				mIdx++
				continue
			}
			for _, line := range splitLines(string(b)) {
				entry := parseLineWithNow(line, now)
				if entry == nil {
					continue
				}
				byRel[entry.Rel] = loadedItem{date: entry.Date, mIdx: mIdx, order: order, entry: *entry}
				order++
			}
			mIdx++
		}
	} else {
		top := filepath.Join(histDir, "INDEX.md")
		if b, rerr := os.ReadFile(top); rerr == nil {
			for _, line := range splitLines(string(b)) {
				entry := parseLineWithNow(line, now)
				if entry == nil {
					continue
				}
				if validMonth != "" && entry.Month != validMonth {
					continue
				}
				byRel[entry.Rel] = loadedItem{date: entry.Date, mIdx: 0, order: order, entry: *entry}
				order++
			}
		}
	}

	items := make([]loadedItem, 0, len(byRel))
	for _, it := range byRel {
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.date != b.date {
			return a.date < b.date
		}
		if a.mIdx != b.mIdx {
			return a.mIdx < b.mIdx
		}
		return a.order < b.order
	})
	out := make([]Entry, len(items))
	for i, it := range items {
		out[i] = it.entry
	}
	return out, nil
}

// FilterEntries applies search/tail filters to entries.
func (s *Store) FilterEntries(entries []Entry, opts FilterOptions) []Entry {
	var terms []string
	for _, q := range opts.Query {
		if q != "" {
			terms = append(terms, strings.ToLower(q))
		}
	}
	projQ := strings.ToLower(opts.Project)
	workerQ := strings.ToLower(opts.Worker)
	var wantTags []string
	for _, rawT := range opts.Tags {
		for _, part := range strings.Split(rawT, ",") {
			t := strings.ToLower(strings.TrimLeft(strings.TrimSpace(part), "#"))
			if t != "" {
				wantTags = append(wantTags, t)
			}
		}
	}

	matched := make([]Entry, 0, len(entries))
	for _, e := range entries {
		etags := map[string]bool{}
		for _, t := range e.Tags {
			etags[strings.ToLower(t)] = true
		}
		if opts.NoDelegated && etags["delegated"] {
			continue
		}
		if opts.NoReview && etags["review"] {
			continue
		}
		if projQ != "" && !strings.Contains(strings.ToLower(e.Project), projQ) {
			continue
		}
		if workerQ != "" && !strings.Contains(strings.ToLower(e.Worker), workerQ) {
			continue
		}
		if len(wantTags) > 0 {
			ok := true
			for _, wt := range wantTags {
				if !etags[wt] {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
		}
		if opts.Since != "" && e.Date < opts.Since {
			continue
		}
		if opts.Until != "" {
			prefix := e.Date
			if len(prefix) > len(opts.Until) {
				prefix = prefix[:len(opts.Until)]
			}
			if prefix > opts.Until {
				continue
			}
		}
		if len(terms) > 0 {
			hay := e.Raw
			if hay == "" {
				hay = s.FormatEntry(e, nil)
			}
			hayLow := strings.ToLower(hay)
			ok := true
			for _, t := range terms {
				if !strings.Contains(hayLow, t) {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
		}
		matched = append(matched, e)
	}
	return matched
}

// EntryToJSON converts an Entry to its CLI JSON payload shape.
func (s *Store) EntryToJSON(e Entry) EntryJSON {
	tags := e.Tags
	if tags == nil {
		tags = []string{}
	}
	return EntryJSON{
		Date:    e.Date,
		Project: e.Project,
		Worker:  e.Worker,
		Status:  e.Status,
		Summary: e.Summary,
		Tags:    tags,
		Rel:     e.Rel,
		Path:    filepath.Join(s.Home, "history", filepath.FromSlash(e.Rel)),
	}
}
