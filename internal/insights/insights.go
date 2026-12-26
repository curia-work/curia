package insights

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/memory"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/util"
)

const (
	ProfileRelPath = "profile/communication_profile.json"
	ReportRelPath  = "reports/user-communication-and-attention.md"
	maxSafeBytes   = 8 * 1024 * 1024
)

var (
	monthDirRe       = regexp.MustCompile(`^\d{4}-\d{2}$`)
	worktreeSuffixRe = regexp.MustCompile(`(?i)(?:-wt-[A-Za-z0-9._-]+|\.worktree-[A-Za-z0-9._-]+)$`)
	cjkCharRe        = regexp.MustCompile(`[\x{4e00}-\x{9fff}]`)
	enTermRe         = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9_-]{1,24}\b`)
	urlOrPathRe      = regexp.MustCompile(`https?://\S+|(?:/[\w.\-]+){2,}`)
	codeFenceRe      = regexp.MustCompile("(?s)```.*?```")
	logHeaderRe      = regexp.MustCompile(`^===\s+(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(?::\d{2})?(?:[+-]\d{2}:?\d{2}|Z)?)\s+(.*)$`)
	isoHourRe        = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ](\d{2}):\d{2}`)
	queueAnswerRe    = regexp.MustCompile(`(?i)(?:用户答|选择框|user\s+answered|choice\s+box)\s*[:：]\s*(.+)$`)
	queueDatePrefRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\s+`)
	lessonBulletRe   = regexp.MustCompile(`^\s*[-*]\s+(\d{4}-\d{2}-\d{2})\s*[·|]\s*(.+)$`)
	lessonSplitRe    = regexp.MustCompile(`\s*[·|]\s*`)
	lessonQuoteRe    = regexp.MustCompile(`[「"]([^」"]+)[」"]`)
	hexHashRe        = regexp.MustCompile(`^[0-9a-f]{7,}$`)
	shortIDRe        = regexp.MustCompile(`^[a-z]\d{1,4}$`)
	dedupStripRe     = regexp.MustCompile(`[\s，,。；;：:「」"'()（）]+`)

	promptWrapperPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?m)^用户想跟你讨论，秘书转来的原话[:：]\s*`),
		regexp.MustCompile(`(?m)^秘书派给你的任务（用户原话）[:：]\s*`),
		regexp.MustCompile(`(?im)^The user wants to talk this over with you; the secretary passes on their words:\s*`),
	}

	discussMarkers = []string{
		"讨论模式",
		"discussion mode",
		"用户想跟你讨论",
		"wants to talk this over",
		"--discuss",
	}

	prohibitiveRe = regexp.MustCompile(`(?i)(?:禁止|严禁|不要|别再|别用|别发|别写|别问|不能|切勿|勿|少用|避免|don't|do not|never|avoid|stop|forbid|no\s+)`)
	preferenceRe  = regexp.MustCompile(`(?i)(?:喜欢|偏好|优先|结论先行|简短|直接|默认|推荐|一行|几行|先给|prefer|concise|brief|direct|bullet)`)

	rejectOverrideRe = regexp.MustCompile(`(?i)(?:^|[\s，,。；;])(?:不要|不行|不同意|拒绝|否决|暂缓|搁置|取消|都不|改用|改成|换成|别做|别改|先不|不启用|no\b|reject|cancel|don't|do not|instead|skip|hold off|none of)`)
	adoptRecommendRe = regexp.MustCompile(`(?i)(?:推荐|按推荐|选推荐|按建议|采纳|同意|全部同意|照办|照做|按你说的|按你|你定|你决定|默认|就按这个|方案\s*[A1]|选\s*[A1]|直接做|直接上|直接合|直接发|行|好|好的|可以|没问题|通过|\bok\b|\blgtm\b|\byes\b|\bapprove[d]?\b|\bproceed\b|\bgo ahead\b|\bdefault\b|\brecommended\b|\boption\s*[a1]\b)`)
	autoDelegateRe   = regexp.MustCompile(`(?i)(?:你定|你决定|按你说的|自行决定|自己定|自动|照办|照做|按推荐|选推荐|默认|都行|随便|直接|全部同意|同意|好|好的|行|可以|批|\bok\b|\blgtm\b|\byes\b|\bgo\b|\bproceed\b|\bauto\b|\bapprove[d]?\b|\bdefault\b)`)

	enStopwords = map[string]bool{
		"the": true, "and": true, "for": true, "that": true, "this": true, "with": true, "from": true,
		"have": true, "are": true, "was": true, "were": true, "been": true, "not": true, "but": true,
		"you": true, "your": true, "all": true, "can": true, "will": true, "just": true, "more": true,
		"one": true, "two": true, "out": true, "use": true, "using": true, "used": true, "into": true,
		"when": true, "what": true, "how": true, "why": true, "who": true, "where": true, "which": true,
		"only": true, "also": true, "then": true, "than": true, "here": true, "there": true, "their": true,
		"them": true, "they": true, "some": true, "any": true, "each": true, "very": true, "make": true,
		"done": true, "none": true, "true": true, "false": true, "null": true, "todo": true, "user": true,
		"task": true, "result": true, "process": true, "decisions": true, "status": true, "date": true,
		"files": true, "tags": true, "md": true, "txt": true, "json": true, "py": true, "sh": true,
		"ts": true, "js": true, "http": true, "https": true, "com": true, "org": true, "net": true,
		"dev": true, "home": true, "tmp": true, "var": true, "etc": true, "usr": true,
	}

	uppercaseAcronyms = map[string]bool{
		"PR": true, "MR": true, "API": true, "UI": true, "UX": true, "CLI": true, "TUI": true, "SSH": true,
		"DB": true, "CI": true, "CD": true, "SQL": true, "JSON": true, "YAML": true, "HTML": true, "CSS": true,
		"WS": true, "HTTP": true, "HTTPS": true, "URL": true, "URI": true, "JWT": true, "TLS": true,
		"DNS": true, "VPS": true, "GPU": true, "CPU": true, "LLM": true, "MCP": true, "SDK": true, "DOM": true,
		"E2E": true, "QA": true, "K8S": true, "BM25": true, "PTY": true, "EOF": true, "PID": true, "RBAC": true,
		"CRUD": true, "SSE": true, "REST": true, "GRPC": true, "VNC": true, "TTL": true, "SLO": true,
		"SLA": true, "P99": true, "P95": true, "OOM": true,
	}
)

// CategoryCount records correction count for a lesson category.
type CategoryCount struct {
	Category string `json:"category"`
	Count    int    `json:"count"`
}

// ProjectCount records task count for a normalized project name.
type ProjectCount struct {
	Project string `json:"project"`
	Count   int    `json:"count"`
}

// HourCount records active task count for an hour of day (0..23).
type HourCount struct {
	Hour  int `json:"hour"`
	Count int `json:"count"`
}

// CommunicationProfile holds the user communication habits and decision metrics.
type CommunicationProfile struct {
	AvgPromptChars          float64         `json:"avg_prompt_chars"`
	BrevityLevel            string          `json:"brevity_level"`
	CodeSwitchingTerms      []string        `json:"code_switching_terms"`
	PreferredStyle          []string        `json:"preferred_style"`
	AntiPatterns            []string        `json:"anti_patterns"`
	AutoDecideRate          float64         `json:"auto_decide_rate"`
	RecommendAdoptRate      float64         `json:"recommend_adopt_rate"`
	TopCorrectionCategories []CategoryCount `json:"top_correction_categories"`
}

// ActivityBreakdown holds task execution and attention leverage metrics.
type ActivityBreakdown struct {
	TotalTasks        int            `json:"total_tasks"`
	AutonomousRatio   float64        `json:"autonomous_ratio"`
	DiscussRatio      float64        `json:"discuss_ratio"`
	AttentionLeverage float64        `json:"attention_leverage"`
	TopProjects       []ProjectCount `json:"top_projects"`
	PeakHours         []HourCount    `json:"peak_hours"`
}

// Result is the canonical payload returned by Analyzer.Analyze and GET /api/insights.
type Result struct {
	GeneratedAt                string               `json:"generated_at"`
	Profile                    CommunicationProfile `json:"profile"`
	Activity                   ActivityBreakdown    `json:"activity"`
	Recommendations            []string             `json:"recommendations"`
	CommunicationGuideMarkdown string               `json:"communication_guide_markdown"`
	ReportPath                 string               `json:"report_path"`
}

// Analyzer analyzes local Curia state to produce communication and attention insights.
type Analyzer struct {
	StateDir string
	Now      func() time.Time
}

// NewAnalyzer constructs an Analyzer rooted at stateDir.
func NewAnalyzer(stateDir string) *Analyzer {
	return &Analyzer{
		StateDir: stateDir,
		Now:      time.Now,
	}
}

func (a *Analyzer) HistoryDir() string  { return filepath.Join(a.StateDir, "history") }
func (a *Analyzer) QueuePath() string   { return filepath.Join(a.StateDir, "queue.md") }
func (a *Analyzer) LessonsPath() string { return filepath.Join(a.StateDir, "lessons.md") }
func (a *Analyzer) MemoryDir() string   { return filepath.Join(a.StateDir, "memory") }
func (a *Analyzer) ProfilePath() string {
	return filepath.Join(a.StateDir, filepath.FromSlash(ProfileRelPath))
}
func (a *Analyzer) ReportPath() string {
	return filepath.Join(a.StateDir, filepath.FromSlash(ReportRelPath))
}

func (a *Analyzer) utcNowISO() string {
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	return now().UTC().Format("2006-01-02T15:04:05Z")
}

func isForbiddenFilename(name string) bool {
	return strings.EqualFold(filepath.Base(name), "GEMINI.md")
}

func isPathWithin(path, base string) bool {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func isSymlink(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeSymlink != 0
}

func hasSymlinkComponentBetween(baseDir, target string) bool {
	if isSymlink(baseDir) {
		return true
	}
	rel, err := filepath.Rel(baseDir, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return true
	}
	if rel == "." {
		return false
	}
	cur := baseDir
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		if isSymlink(cur) {
			return true
		}
	}
	return false
}

func isSafeRegularFile(path, baseDir string) bool {
	if isForbiddenFilename(path) || hasSymlinkComponentBetween(baseDir, path) {
		return false
	}
	lfi, err := os.Lstat(path)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return false
	}
	resolvedBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		return false
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	if !isPathWithin(resolvedPath, resolvedBase) || isForbiddenFilename(resolvedPath) {
		return false
	}
	return true
}

func safeReadTextAndMtime(path, baseDir string) (string, time.Time, bool) {
	if !isSafeRegularFile(path, baseDir) {
		return "", time.Time{}, false
	}
	rel, err := filepath.Rel(baseDir, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", time.Time{}, false
	}
	if isSymlink(baseDir) {
		return "", time.Time{}, false
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return "", time.Time{}, false
	}
	defer root.Close()

	parts := strings.Split(filepath.ToSlash(rel), "/")
	curRoot := root
	var openedRoots []*os.Root
	defer func() {
		for i := len(openedRoots) - 1; i >= 0; i-- {
			_ = openedRoots[i].Close()
		}
	}()
	for _, part := range parts[:len(parts)-1] {
		if part == "" || part == "." {
			continue
		}
		lfi, lerr := curRoot.Lstat(part)
		if lerr != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
			return "", time.Time{}, false
		}
		nextRoot, oerr := curRoot.OpenRoot(part)
		if oerr != nil {
			return "", time.Time{}, false
		}
		openedRoots = append(openedRoots, nextRoot)
		curRoot = nextRoot
	}

	fileName := parts[len(parts)-1]
	if fileName == "" || fileName == "." || fileName == ".." || isForbiddenFilename(fileName) {
		return "", time.Time{}, false
	}
	f, err := curRoot.OpenFile(fileName, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", time.Time{}, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", time.Time{}, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSafeBytes+1))
	if err != nil || len(data) > maxSafeBytes {
		return "", time.Time{}, false
	}
	return string(data), fi.ModTime(), true
}

func safeReadText(path, baseDir string) (string, bool) {
	text, _, ok := safeReadTextAndMtime(path, baseDir)
	return text, ok
}

func atomicWritePrivate(path, text, baseDir string) error {
	if isForbiddenFilename(path) {
		return fmt.Errorf("refusing to write forbidden file: %q", filepath.Base(path))
	}
	if isSymlink(path) {
		return fmt.Errorf("refusing to write symlink target: %s", path)
	}
	if baseDir == "" {
		baseDir = filepath.Dir(path)
	}
	if isSymlink(baseDir) {
		return fmt.Errorf("refusing to write inside symlinked directory: %s", baseDir)
	}
	rel, err := filepath.Rel(baseDir, path)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("refusing to write outside base_dir: %s", path)
	}
	if _, err := os.Lstat(baseDir); os.IsNotExist(err) {
		if mkErr := os.MkdirAll(baseDir, 0o755); mkErr != nil {
			return mkErr
		}
	}
	if isSymlink(baseDir) {
		return fmt.Errorf("refusing to write inside symlinked directory: %s", baseDir)
	}

	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return err
	}
	defer root.Close()

	parts := strings.Split(filepath.ToSlash(rel), "/")
	curRoot := root
	var openedRoots []*os.Root
	defer func() {
		for i := len(openedRoots) - 1; i >= 0; i-- {
			_ = openedRoots[i].Close()
		}
	}()

	dirParts := parts[:len(parts)-1]
	for idx, part := range dirParts {
		if part == "" || part == "." {
			continue
		}
		lfi, lerr := curRoot.Lstat(part)
		if lerr != nil {
			if !os.IsNotExist(lerr) {
				return lerr
			}
			if mkErr := curRoot.Mkdir(part, 0o700); mkErr != nil {
				// Tolerate concurrent creation, then re-verify with Lstat below.
				if !os.IsExist(mkErr) {
					return mkErr
				}
			}
			lfi, lerr = curRoot.Lstat(part)
			if lerr != nil {
				return lerr
			}
		}
		if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
			return fmt.Errorf("refusing to traverse symlinked directory: %s", part)
		}
		nextRoot, oerr := curRoot.OpenRoot(part)
		if oerr != nil {
			return oerr
		}
		openedRoots = append(openedRoots, nextRoot)
		curRoot = nextRoot
		if idx == len(dirParts)-1 {
			if df, derr := curRoot.Open("."); derr == nil {
				_ = df.Chmod(0o700)
				_ = df.Close()
			}
		}
	}

	fileName := parts[len(parts)-1]
	if fileName == "" || fileName == "." || fileName == ".." || isForbiddenFilename(fileName) {
		return fmt.Errorf("refusing to write forbidden or invalid file: %q", fileName)
	}
	if lfi, lerr := curRoot.Lstat(fileName); lerr == nil && lfi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write symlink target: %s", path)
	}

	var rb [4]byte
	_, _ = rand.Read(rb[:])
	tmpName := fmt.Sprintf(".%s.%d.%s.tmp", fileName, os.Getpid(), hex.EncodeToString(rb[:]))
	f, err := curRoot.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = curRoot.Remove(tmpName)
		}
	}()
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := curRoot.Rename(tmpName, fileName); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func normalizeProjectName(raw string) string {
	s := strings.TrimRight(strings.TrimSpace(raw), `/\`)
	if s == "" {
		return ""
	}
	name := s
	if strings.ContainsAny(s, `/\`) {
		sSlash := strings.ReplaceAll(s, `\`, `/`)
		name = filepath.Base(sSlash)
	}
	name = strings.TrimSpace(worktreeSuffixRe.ReplaceAllString(name, ""))
	return name
}

func splitLines(s string) []string { return util.SplitLines(s) }

func extractSections(body string) map[string]string {
	sections := map[string]string{}
	hasKey := false
	currentKey := ""
	var buf []string
	inCode := false
	for _, line := range splitLines(body) {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inCode = !inCode
		}
		if !inCode && strings.HasPrefix(line, "## ") {
			if hasKey {
				sections[currentKey] = strings.TrimSpace(strings.Join(buf, "\n"))
			}
			currentKey = strings.ToLower(strings.TrimSpace(line[3:]))
			hasKey = true
			buf = nil
		} else if hasKey {
			buf = append(buf, line)
		}
	}
	if hasKey {
		sections[currentKey] = strings.TrimSpace(strings.Join(buf, "\n"))
	}
	return sections
}

func cleanUserPrompt(raw string) string {
	text := strings.TrimSpace(raw)
	for _, pat := range promptWrapperPatterns {
		text = strings.TrimSpace(pat.ReplaceAllString(text, ""))
	}
	for _, cutoff := range []string{"这是讨论模式：", "This is discussion mode:"} {
		if idx := strings.Index(text, cutoff); idx > 0 {
			text = strings.TrimSpace(text[:idx])
		}
	}
	return text
}

func parseHourFromISO(val string) (int, bool) {
	s := strings.TrimSpace(val)
	if s == "" {
		return 0, false
	}
	m := isoHourRe.FindStringSubmatch(s)
	if len(m) < 2 {
		return 0, false
	}
	h, err := strconv.Atoi(m[1])
	if err != nil || h < 0 || h > 23 {
		return 0, false
	}
	return h, true
}

type taskRecord struct {
	file              string
	date              string
	project           string
	worker            string
	status            string
	tags              []string
	isDelegated       bool
	isDiscuss         bool
	promptText        string
	userDecisionCount int
	processTurns      int
	workerTurns       int
	hour              int
	hasHour           bool
}

type queueDecisionRecord struct {
	text      string
	answer    string
	adopted   bool
	delegated bool
}

type lessonRecord struct {
	date       string
	category   string
	situation  string
	correction string
	done       bool
}

func fmString(fm map[string]any, key string) string {
	v, ok := fm[key]
	if !ok || v == nil {
		return ""
	}
	return fmt.Sprintf("%v", v)
}

func fmStringSlice(fm map[string]any, key string) []string {
	v, ok := fm[key]
	if !ok || v == nil {
		return nil
	}
	switch x := v.(type) {
	case string:
		var out []string
		for _, p := range strings.Split(x, ",") {
			if t := strings.TrimSpace(p); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []string:
		var out []string
		for _, p := range x {
			if t := strings.TrimSpace(p); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		var out []string
		for _, p := range x {
			if t := strings.TrimSpace(fmt.Sprintf("%v", p)); t != "" {
				out = append(out, t)
			}
		}
		return out
	}
	return nil
}

func (a *Analyzer) scanHistory() []taskRecord {
	var records []taskRecord
	hdir := a.HistoryDir()
	if isSymlink(a.StateDir) || isSymlink(hdir) {
		return records
	}
	fi, err := os.Stat(hdir)
	if err != nil || !fi.IsDir() {
		return records
	}
	resState, err1 := filepath.EvalSymlinks(a.StateDir)
	resHdir, err2 := filepath.EvalSymlinks(hdir)
	if err1 != nil || err2 != nil || !isPathWithin(resHdir, resState) {
		return records
	}

	entries, err := os.ReadDir(hdir)
	if err != nil {
		return records
	}
	var monthDirs []string
	for _, de := range entries {
		name := de.Name()
		if !monthDirRe.MatchString(name) {
			continue
		}
		p := filepath.Join(hdir, name)
		if isSymlink(p) {
			continue
		}
		sfi, serr := os.Stat(p)
		if serr != nil || !sfi.IsDir() {
			continue
		}
		resM, rerr := filepath.EvalSymlinks(p)
		if rerr != nil || !isPathWithin(resM, resHdir) {
			continue
		}
		monthDirs = append(monthDirs, p)
	}
	sort.Strings(monthDirs)

	for _, mdir := range monthDirs {
		files, err := filepath.Glob(filepath.Join(mdir, "*.md"))
		if err != nil {
			continue
		}
		sort.Strings(files)
		for _, path := range files {
			base := filepath.Base(path)
			if base == "INDEX.md" || strings.HasPrefix(base, ".") || isForbiddenFilename(base) {
				continue
			}
			text, mtime, ok := safeReadTextAndMtime(path, a.StateDir)
			if !ok {
				continue
			}
			if rec := a.parseHistoryFile(path, text, mtime); rec != nil {
				records = append(records, *rec)
			}
		}
	}
	return records
}

func (a *Analyzer) parseHistoryFile(path, text string, mtime time.Time) *taskRecord {
	fm, body := memory.ParseFrontmatter(text)
	sections := extractSections(body)

	if len(fm) == 0 {
		hasKnown := false
		for _, k := range []string{"任务", "task", "结果", "result", "过程", "process"} {
			if _, ok := sections[k]; ok {
				hasKnown = true
				break
			}
		}
		if !hasKnown {
			return nil
		}
	}

	base := filepath.Base(path)
	date := fmString(fm, "date")
	if date == "" && len(base) >= 10 {
		date = base[:10]
	}
	if len(date) > 10 {
		date = date[:10]
	}
	project := normalizeProjectName(fmString(fm, "project"))
	worker := strings.TrimSpace(fmString(fm, "worker"))
	if worker == "" {
		worker = strings.TrimSuffix(base, filepath.Ext(base))
	}
	status := strings.ToUpper(strings.TrimSpace(fmString(fm, "status")))
	if status == "" {
		status = "DONE"
	}
	tags := fmStringSlice(fm, "tags")
	tagsLower := map[string]bool{}
	for _, t := range tags {
		tagsLower[strings.ToLower(strings.TrimLeft(t, "#"))] = true
	}

	isDelegated := strings.TrimSpace(fmString(fm, "delegated_by")) != "" || tagsLower["delegated"]

	rawTask := sections["任务"]
	if rawTask == "" {
		rawTask = sections["task"]
	}
	promptText := cleanUserPrompt(rawTask)

	udSec := sections["用户决策"]
	if udSec == "" {
		udSec = sections["user decisions"]
	}
	userDecisionCount := 0
	for _, line := range splitLines(udSec) {
		s := strings.TrimSpace(line)
		low := strings.ToLower(s)
		if s == "" || low == "无" || low == "none" || low == "-" || low == "n/a" {
			continue
		}
		if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "*") || strings.Contains(s, "用户决策") || strings.Contains(low, "user decision") {
			userDecisionCount++
		}
	}

	procSec := sections["过程"]
	if procSec == "" {
		procSec = sections["process"]
	}
	processTurns := 0
	workerTurns := 0
	firstLogHour := 0
	hasFirstLogHour := false
	for _, line := range splitLines(procSec) {
		m := logHeaderRe.FindStringSubmatch(strings.TrimSpace(line))
		if len(m) >= 3 {
			processTurns++
			if !hasFirstLogHour {
				if h, ok := parseHourFromISO(m[1]); ok {
					firstLogHour = h
					hasFirstLogHour = true
				}
			}
			if strings.Contains(m[2], "worker→secretary") || strings.Contains(m[2], "worker->secretary") {
				workerTurns++
			}
		}
	}

	modeVal := strings.ToLower(strings.TrimSpace(fmString(fm, "mode")))
	procPrefix := procSec
	if runes := []rune(procPrefix); len(runes) > 400 {
		procPrefix = string(runes[:400])
	}
	combinedHint := strings.ToLower(rawTask + "\n" + procPrefix)
	isDiscuss := modeVal == "discuss" || tagsLower["discuss"]
	if !isDiscuss {
		for _, marker := range discussMarkers {
			if strings.Contains(combinedHint, marker) {
				isDiscuss = true
				break
			}
		}
	}

	hour, hasHour := parseHourFromISO(fmString(fm, "archived"))
	if !hasHour {
		hour, hasHour = parseHourFromISO(fmString(fm, "started_at"))
	}
	if !hasHour && hasFirstLogHour {
		hour, hasHour = firstLogHour, true
	}
	if !hasHour && !mtime.IsZero() {
		hour, hasHour = mtime.Local().Hour(), true
	}

	return &taskRecord{
		file:              base,
		date:              date,
		project:           project,
		worker:            worker,
		status:            status,
		tags:              tags,
		isDelegated:       isDelegated,
		isDiscuss:         isDiscuss,
		promptText:        promptText,
		userDecisionCount: userDecisionCount,
		processTurns:      processTurns,
		workerTurns:       workerTurns,
		hour:              hour,
		hasHour:           hasHour,
	}
}

func (a *Analyzer) scanQueue() []queueDecisionRecord {
	raw, ok := safeReadText(a.QueuePath(), a.StateDir)
	if !ok {
		return nil
	}
	lines, _ := queue.RepairQueueLines(queue.SplitLines(raw), config.Load(a.StateDir).IsZh())
	section := ""
	var doneItems []queue.QueueItem
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			section = queue.QueueSectionOf(line)
			continue
		}
		if section != "done" {
			continue
		}
		if item := queue.ParseQueueLine(line, section); item != nil {
			doneItems = append(doneItems, *item)
		}
	}
	var records []queueDecisionRecord
	for _, item := range doneItems {
		text := strings.TrimSpace(item.Text)
		if text == "" {
			continue
		}
		cleaned := strings.TrimSpace(queueDatePrefRe.ReplaceAllString(text, ""))
		m := queueAnswerRe.FindStringSubmatch(cleaned)
		if len(m) < 2 {
			continue
		}
		answer := strings.TrimSpace(m[1])
		if answer == "" {
			continue
		}
		rejected := rejectOverrideRe.MatchString(answer)
		adopted := !rejected && adoptRecommendRe.MatchString(answer)
		if !rejected && !adopted && utf8.RuneCountInString(answer) <= 8 {
			adopted = true
		}
		delegated := !rejected && autoDelegateRe.MatchString(answer)
		records = append(records, queueDecisionRecord{
			text:      cleaned,
			answer:    answer,
			adopted:   adopted,
			delegated: delegated,
		})
	}
	return records
}

func (a *Analyzer) scanLessons() []lessonRecord {
	text, ok := safeReadText(a.LessonsPath(), a.StateDir)
	if !ok {
		return nil
	}
	var records []lessonRecord
	inDone := false
	for _, rawLine := range splitLines(text) {
		s := strings.TrimSpace(rawLine)
		if strings.HasPrefix(s, "## ") {
			low := strings.ToLower(s)
			inDone = strings.Contains(s, "已处理") || strings.Contains(low, "done") || strings.Contains(low, "reviewed")
			continue
		}
		m := lessonBulletRe.FindStringSubmatch(s)
		if len(m) < 3 {
			continue
		}
		dateStr := m[1]
		rest := strings.TrimSpace(m[2])
		rawParts := lessonSplitRe.Split(rest, -1)
		var parts []string
		for _, p := range rawParts {
			if pt := strings.TrimSpace(p); pt != "" {
				parts = append(parts, pt)
			}
		}
		if len(parts) == 0 {
			continue
		}
		category := strings.ToLower(parts[0])
		situation := ""
		if len(parts) >= 2 {
			situation = parts[1]
		}
		correction := situation
		if len(parts) >= 3 {
			correction = strings.Join(parts[2:], " · ")
		}
		correction = strings.TrimSpace(correction)
		if qm := lessonQuoteRe.FindStringSubmatch(correction); len(qm) >= 2 {
			correction = strings.TrimSpace(qm[1])
		} else {
			correction = strings.Trim(correction, "「」\"' ")
		}
		records = append(records, lessonRecord{
			date:       dateStr,
			category:   category,
			situation:  situation,
			correction: correction,
			done:       inDone,
		})
	}
	return records
}

func (a *Analyzer) scanFeedbackMemories() (anti []string, prefs []string) {
	mdir := a.MemoryDir()
	if isSymlink(a.StateDir) || isSymlink(mdir) {
		return nil, nil
	}
	fi, err := os.Stat(mdir)
	if err != nil || !fi.IsDir() {
		return nil, nil
	}
	resState, err1 := filepath.EvalSymlinks(a.StateDir)
	resMdir, err2 := filepath.EvalSymlinks(mdir)
	if err1 != nil || err2 != nil || !isPathWithin(resMdir, resState) {
		return nil, nil
	}

	files, err := filepath.Glob(filepath.Join(mdir, "*.md"))
	if err != nil {
		return nil, nil
	}
	sort.Strings(files)
	for _, path := range files {
		name := filepath.Base(path)
		if strings.HasPrefix(name, ".") || name == "INDEX.md" || name == "MEMORY.md" || isForbiddenFilename(name) {
			continue
		}
		text, ok := safeReadText(path, mdir)
		if !ok {
			continue
		}
		fm, _ := memory.ParseFrontmatter(text)
		mtype := strings.ToLower(strings.TrimSpace(fmString(fm, "type")))
		if mtype != "feedback" && mtype != "preference" {
			continue
		}
		desc := strings.TrimSpace(fmString(fm, "description"))
		if desc == "" {
			desc = strings.TrimSpace(fmString(fm, "title"))
		}
		if desc == "" {
			continue
		}
		if prohibitiveRe.MatchString(desc) {
			anti = append(anti, desc)
		} else if mtype == "preference" || preferenceRe.MatchString(desc) {
			prefs = append(prefs, desc)
		}
	}
	return anti, prefs
}

func classifyBrevity(avgChars float64, sampleCount int) string {
	if sampleCount == 0 {
		return "no_data"
	}
	if avgChars < 25.0 {
		return "ultra_concise"
	}
	if avgChars <= 85.0 {
		return "concise_imperative"
	}
	if avgChars <= 200.0 {
		return "moderate_structured"
	}
	return "detailed_contextual"
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func isMixedCamel(tok string) bool {
	runes := []rune(tok)
	if len(runes) < 2 || !unicode.IsUpper(runes[0]) {
		return false
	}
	hasLower, hasUpper := false, false
	for _, r := range runes[1:] {
		if unicode.IsLower(r) {
			hasLower = true
		}
		if unicode.IsUpper(r) {
			hasUpper = true
		}
	}
	return hasLower && hasUpper
}

func extractCodeSwitchingTerms(texts []string, limit int) []string {
	termCounts := map[string]int{}
	displayForms := map[string]map[string]int{}

	for _, raw := range texts {
		if raw == "" {
			continue
		}
		cleaned := codeFenceRe.ReplaceAllString(raw, " ")
		cleaned = urlOrPathRe.ReplaceAllString(cleaned, " ")
		weight := 1
		if cjkCharRe.MatchString(cleaned) {
			weight = 2
		}
		for _, match := range enTermRe.FindAllString(cleaned, -1) {
			tok := strings.Trim(match, "-_")
			if len(tok) < 2 || isAllDigits(tok) {
				continue
			}
			low := strings.ToLower(tok)
			if enStopwords[low] {
				continue
			}
			if hexHashRe.MatchString(low) || shortIDRe.MatchString(low) {
				continue
			}
			termCounts[low] += weight
			if displayForms[low] == nil {
				displayForms[low] = map[string]int{}
			}
			upper := strings.ToUpper(tok)
			canonical := low
			if uppercaseAcronyms[upper] {
				canonical = upper
			} else if isMixedCamel(tok) {
				canonical = tok
			}
			displayForms[low][canonical]++
		}
	}

	type kv struct {
		key   string
		count int
	}
	ranked := make([]kv, 0, len(termCounts))
	for k, v := range termCounts {
		ranked = append(ranked, kv{key: k, count: v})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].count != ranked[j].count {
			return ranked[i].count > ranked[j].count
		}
		return ranked[i].key < ranked[j].key
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}

	out := make([]string, 0, len(ranked))
	for _, item := range ranked {
		forms := displayForms[item.key]
		bestForm := item.key
		bestCnt := -1
		for f, c := range forms {
			if c > bestCnt || (c == bestCnt && f < bestForm) {
				bestForm = f
				bestCnt = c
			}
		}
		out = append(out, bestForm)
	}
	return out
}

func dedupPreserveOrder(items []string, limit int) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, raw := range items {
		s := strings.Trim(strings.Join(strings.Fields(raw), " "), "。；; ")
		if s == "" {
			continue
		}
		key := dedupStripRe.ReplaceAllString(strings.ToLower(s), "")
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, s)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func buildPreferredStyle(
	brevityLevel string,
	codeSwitchingTerms []string,
	recommendAdoptRate float64,
	autonomousRatio float64,
	memoryPrefs []string,
	totalTasks int,
) []string {
	var styles []string
	switch brevityLevel {
	case "ultra_concise", "concise_imperative":
		styles = append(styles, "结论先行、几行内给关键数字、变更点与路径")
	case "moderate_structured":
		styles = append(styles, "结构化分段汇报，先给结论再附关键细节")
	case "detailed_contextual":
		styles = append(styles, "提供完整上下文、依据与可验证路径")
	default:
		styles = append(styles, "默认简洁直接、结论先行（样本积累中）")
	}

	if len(codeSwitchingTerms) > 0 {
		n := len(codeSwitchingTerms)
		if n > 4 {
			n = 4
		}
		styles = append(styles, fmt.Sprintf("自然接受中英混排技术术语（如 %s），无需生硬翻译", strings.Join(codeSwitchingTerms[:n], "/")))
	}

	if recommendAdoptRate >= 0.7 {
		styles = append(styles, "遇决策题直接给出明确推荐方案与 1 行理由，便于一键拍板")
	} else if totalTasks > 0 && recommendAdoptRate > 0 {
		styles = append(styles, "遇决策题简明列出 2-3 个可选方案及权衡点")
	}

	if autonomousRatio >= 0.75 {
		styles = append(styles, "高自主派单偏好：低风险细节直接执行，仅在不可逆或关键取舍时打断")
	} else if totalTasks > 0 {
		styles = append(styles, "探索与复杂架构问题适时切入讨论模式协作对齐")
	}

	styles = append(styles, memoryPrefs...)
	return dedupPreserveOrder(styles, 8)
}

func buildAntiPatterns(lessons []lessonRecord, memoryAnti []string) []string {
	var patterns []string
	for _, les := range lessons {
		text := les.correction
		if text == "" {
			text = les.situation
		}
		if text == "" {
			continue
		}
		if prohibitiveRe.MatchString(text) {
			patterns = append(patterns, text)
		} else if les.situation != "" && prohibitiveRe.MatchString(les.situation) {
			if les.correction != "" {
				patterns = append(patterns, les.situation+"："+les.correction)
			} else {
				patterns = append(patterns, les.situation)
			}
		}
	}
	patterns = append(patterns, memoryAnti...)
	if len(patterns) == 0 {
		lim := len(lessons)
		if lim > 5 {
			lim = 5
		}
		for _, les := range lessons[:lim] {
			if les.correction != "" {
				patterns = append(patterns, fmt.Sprintf("避免 [%s] 问题：%s", les.category, les.correction))
			}
		}
	}
	return dedupPreserveOrder(patterns, 10)
}

func buildRecommendations(
	totalTasks int,
	autonomousRatio float64,
	discussRatio float64,
	attentionLeverage float64,
	autoDecideRate float64,
	recommendAdoptRate float64,
	topCorrectionCategories []CategoryCount,
	peakHours []HourCount,
	topProjects []ProjectCount,
	brevityLevel string,
) []string {
	if totalTasks == 0 {
		return []string{
			"当前历史样本较少，随着任务归档、queue 决策与 lessons 积累，系统会自动细化沟通与注意力画像。",
			"建议每次被纠正时用 `curia lesson` 记录原话，并在决策题中附带明确推荐选项以积累偏好基线。",
		}
	}
	var recs []string
	if recommendAdoptRate >= 0.75 {
		recs = append(recs, fmt.Sprintf("用户对推荐方案采纳率达 %.0f%%：可将同类低风险决策前置为默认策略或合并批量确认，进一步减少打断。", recommendAdoptRate*100))
	} else if recommendAdoptRate > 0 {
		recs = append(recs, fmt.Sprintf("用户推荐方案采纳率为 %.0f%%：决策提问前先补充上下文对比与替代方案，减少来回追问。", recommendAdoptRate*100))
	}
	if autoDecideRate >= 0.8 {
		recs = append(recs, fmt.Sprintf("自动决策/委托率达 %.0f%%：保持高自主执行，仅在涉及外部副作用、权限边界或方向取舍时升级给用户。", autoDecideRate*100))
	}
	if len(topCorrectionCategories) > 0 {
		topCat := topCorrectionCategories[0]
		recs = append(recs, fmt.Sprintf("最高频纠正集中在 `%s`（%d 次）：在派单/执行前增加该类检查清单以降低重复摩擦。", topCat.Category, topCat.Count))
	}
	if len(peakHours) > 0 {
		hParts := make([]string, len(peakHours))
		for i, item := range peakHours {
			hParts[i] = fmt.Sprintf("%02d:00", item.Hour)
		}
		recs = append(recs, fmt.Sprintf("用户活跃高峰集中在 %s：可将需要拍板的汇总简报安排在高峰时段前，长耗时自主任务错峰后台执行。", strings.Join(hParts, ", ")))
	}
	if discussRatio > 0.35 {
		recs = append(recs, fmt.Sprintf("讨论模式占比 %.0f%%（注意力杠杆 %.1fx）：明确需求的子任务可先由自主 worker 产出草案再评审。", discussRatio*100, attentionLeverage))
	} else if autonomousRatio >= 0.75 {
		recs = append(recs, fmt.Sprintf("自主执行占比 %.0f%%（注意力杠杆 %.1fx）：继续按项目自动注入 Memory Brief，放大单次指令产出。", autonomousRatio*100, attentionLeverage))
	}
	if len(topProjects) > 0 {
		topP := topProjects[0]
		recs = append(recs, fmt.Sprintf("近期精力最集中在 `%s`（%d 个任务）：优先保持该项目的专属记忆索引整洁无过期条目。", topP.Project, topP.Count))
	}
	if brevityLevel == "ultra_concise" || brevityLevel == "concise_imperative" {
		recs = append(recs, "用户指令极简凝练：汇报控制在 3-5 行内，重点标出结论、文件路径与下一步阻塞点。")
	}
	if len(recs) > 6 {
		recs = recs[:6]
	}
	return recs
}

func formatPyFloat(v float64) string {
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

func renderCommunicationGuide(profile CommunicationProfile, activity ActivityBreakdown, recommendations []string) string {
	lines := []string{
		"## User Communication Guide",
		"",
		fmt.Sprintf("- **Brevity**: `%s` (avg %s chars/prompt)", profile.BrevityLevel, formatPyFloat(profile.AvgPromptChars)),
		fmt.Sprintf("- **Decision Style**: auto-decide `%.0f%%`, recommend-adopt `%.0f%%`", profile.AutoDecideRate*100, profile.RecommendAdoptRate*100),
		fmt.Sprintf("- **Execution Mode**: %d tasks (`%.0f%%` autonomous / `%.0f%%` discuss, leverage `%sx`)",
			activity.TotalTasks, activity.AutonomousRatio*100, activity.DiscussRatio*100, formatPyFloat(activity.AttentionLeverage)),
	}
	if len(profile.CodeSwitchingTerms) > 0 {
		lim := len(profile.CodeSwitchingTerms)
		if lim > 10 {
			lim = 10
		}
		quoted := make([]string, lim)
		for i := 0; i < lim; i++ {
			quoted[i] = "`" + profile.CodeSwitchingTerms[i] + "`"
		}
		lines = append(lines, fmt.Sprintf("- **Code-Switching Terms**: %s", strings.Join(quoted, ", ")))
	}
	lines = append(lines, "")

	if len(profile.PreferredStyle) > 0 {
		lines = append(lines, "### Preferred Style")
		for _, item := range profile.PreferredStyle {
			lines = append(lines, "- "+item)
		}
		lines = append(lines, "")
	}
	if len(profile.AntiPatterns) > 0 {
		lines = append(lines, "### Anti-Patterns (Hard Don'ts)")
		for _, item := range profile.AntiPatterns {
			lines = append(lines, "- "+item)
		}
		lines = append(lines, "")
	}
	if len(recommendations) > 0 {
		lines = append(lines, "### Attention & Workflow Recommendations")
		for _, rec := range recommendations {
			lines = append(lines, "- "+rec)
		}
		lines = append(lines, "")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func renderFullReport(generatedAt string, profile CommunicationProfile, activity ActivityBreakdown, guideMD string) string {
	peakHoursFmt := "N/A"
	if len(activity.PeakHours) > 0 {
		parts := make([]string, len(activity.PeakHours))
		for i, h := range activity.PeakHours {
			parts[i] = fmt.Sprintf("%02d:00 (%d)", h.Hour, h.Count)
		}
		peakHoursFmt = strings.Join(parts, ", ")
	}
	lines := []string{
		"# User Communication & Attention Insights",
		"",
		fmt.Sprintf("> Generated at `%s`", generatedAt),
		"",
		guideMD,
		"",
		"## Activity & Attention Breakdown",
		"",
		fmt.Sprintf("- **Total Tasks Analyzed**: %d", activity.TotalTasks),
		fmt.Sprintf("- **Autonomous Ratio**: %.1f%%", activity.AutonomousRatio*100),
		fmt.Sprintf("- **Discuss Ratio**: %.1f%%", activity.DiscussRatio*100),
		fmt.Sprintf("- **Attention Leverage**: %sx", formatPyFloat(activity.AttentionLeverage)),
		fmt.Sprintf("- **Peak Active Hours**: %s", peakHoursFmt),
		"",
	}
	if len(activity.TopProjects) > 0 {
		lines = append(lines, "### Top Projects", "", "| Project | Tasks |", "| --- | ---: |")
		for _, item := range activity.TopProjects {
			lines = append(lines, fmt.Sprintf("| `%s` | %d |", item.Project, item.Count))
		}
		lines = append(lines, "")
	}
	if len(profile.TopCorrectionCategories) > 0 {
		lines = append(lines, "### Top Correction Categories", "", "| Category | Count |", "| --- | ---: |")
		for _, item := range profile.TopCorrectionCategories {
			lines = append(lines, fmt.Sprintf("| `%s` | %d |", item.Category, item.Count))
		}
		lines = append(lines, "")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}

func roundTo(v float64, decimals int) float64 {
	pow := math.Pow(10, float64(decimals))
	r := math.Round(v*pow) / pow
	if r == 0 {
		return 0
	}
	return r
}

// LoadCachedProfile reads the persisted communication_profile.json if valid and safe.
func (a *Analyzer) LoadCachedProfile() *Result {
	raw, ok := safeReadText(a.ProfilePath(), a.StateDir)
	if !ok {
		return nil
	}
	var res Result
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return nil
	}
	return &res
}

// Analyze runs the full local analysis and optionally persists profile JSON & Markdown report.
func (a *Analyzer) Analyze(persist bool) (*Result, error) {
	generatedAt := a.utcNowISO()
	tasks := a.scanHistory()
	queueDecisions := a.scanQueue()
	lessons := a.scanLessons()
	memoryAnti, memoryPrefs := a.scanFeedbackMemories()

	// 1. User utterances for prompt length & code-switching analysis
	var directTaskPrompts []string
	for _, t := range tasks {
		if t.promptText != "" && !t.isDelegated && !strings.HasPrefix(t.worker, "review-") {
			directTaskPrompts = append(directTaskPrompts, t.promptText)
		}
	}
	if len(directTaskPrompts) == 0 {
		for _, t := range tasks {
			if t.promptText != "" {
				directTaskPrompts = append(directTaskPrompts, t.promptText)
			}
		}
	}

	var queueAnswers []string
	for _, q := range queueDecisions {
		if q.answer != "" {
			queueAnswers = append(queueAnswers, q.answer)
		}
	}
	var lessonQuotes []string
	for _, les := range lessons {
		if les.correction != "" {
			lessonQuotes = append(lessonQuotes, les.correction)
		}
	}

	promptSamples := directTaskPrompts
	if len(promptSamples) == 0 {
		if len(queueAnswers) > 0 {
			promptSamples = queueAnswers
		} else {
			promptSamples = lessonQuotes
		}
	}

	avgPromptChars := 0.0
	if len(promptSamples) > 0 {
		totalChars := 0
		for _, p := range promptSamples {
			totalChars += utf8.RuneCountInString(p)
		}
		avgPromptChars = roundTo(float64(totalChars)/float64(len(promptSamples)), 1)
	}

	brevityLevel := classifyBrevity(avgPromptChars, len(promptSamples))
	allUserTexts := make([]string, 0, len(directTaskPrompts)+len(queueAnswers)+len(lessonQuotes))
	allUserTexts = append(allUserTexts, directTaskPrompts...)
	allUserTexts = append(allUserTexts, queueAnswers...)
	allUserTexts = append(allUserTexts, lessonQuotes...)
	codeSwitchingTerms := extractCodeSwitchingTerms(allUserTexts, 15)

	// 2. Decision preference metrics
	totalTasks := len(tasks)
	tasksWithoutUserDecision := 0
	for _, t := range tasks {
		if t.userDecisionCount == 0 && !t.isDiscuss {
			tasksWithoutUserDecision++
		}
	}
	totalQAnswers := len(queueDecisions)
	qAdopted := 0
	qDelegated := 0
	for _, q := range queueDecisions {
		if q.adopted {
			qAdopted++
		}
		if q.delegated {
			qDelegated++
		}
	}
	recommendAdoptRate := 0.0
	if totalQAnswers > 0 {
		recommendAdoptRate = roundTo(float64(qAdopted)/float64(totalQAnswers), 2)
	}
	autoDecideRate := 0.0
	if autoDenom := totalTasks + totalQAnswers; autoDenom > 0 {
		autoDecideRate = roundTo(float64(tasksWithoutUserDecision+qDelegated)/float64(autoDenom), 2)
	}

	// 3. Lesson correction categories
	catCounter := map[string]int{}
	for _, les := range lessons {
		if les.category != "" {
			catCounter[les.category]++
		}
	}
	topCorrectionCategories := make([]CategoryCount, 0, len(catCounter))
	for cat, cnt := range catCounter {
		topCorrectionCategories = append(topCorrectionCategories, CategoryCount{Category: cat, Count: cnt})
	}
	sort.Slice(topCorrectionCategories, func(i, j int) bool {
		if topCorrectionCategories[i].Count != topCorrectionCategories[j].Count {
			return topCorrectionCategories[i].Count > topCorrectionCategories[j].Count
		}
		return topCorrectionCategories[i].Category < topCorrectionCategories[j].Category
	})
	if len(topCorrectionCategories) > 10 {
		topCorrectionCategories = topCorrectionCategories[:10]
	}

	// 4. Activity & attention leverage
	discussCount := 0
	for _, t := range tasks {
		if t.isDiscuss {
			discussCount++
		}
	}
	autonomousCount := totalTasks - discussCount
	autonomousRatio := 0.0
	discussRatio := 0.0
	if totalTasks > 0 {
		autonomousRatio = roundTo(float64(autonomousCount)/float64(totalTasks), 2)
		discussRatio = roundTo(1.0-autonomousRatio, 2)
	}

	attentionLeverage := 0.0
	if totalTasks > 0 {
		workUnits := 0.0
		totalHistDecisions := 0
		nonDelegatedAuto := 0
		for _, t := range tasks {
			turns := t.workerTurns
			if turns == 0 {
				turns = t.processTurns
			}
			if turns < 1 {
				turns = 1
			}
			if t.isDelegated {
				workUnits += float64(turns)
			} else if t.isDiscuss {
				wu := float64(turns) * 0.5
				if wu < 1.0 {
					wu = 1.0
				}
				workUnits += wu
			} else {
				workUnits += float64(turns)
				nonDelegatedAuto++
			}
			totalHistDecisions += t.userDecisionCount
		}
		attentionCost := float64(discussCount)*2.0 + float64(totalHistDecisions) + float64(totalQAnswers)*0.5 + float64(nonDelegatedAuto)*0.35
		if attentionCost < 1.0 {
			attentionCost = 1.0
		}
		attentionLeverage = roundTo(workUnits/attentionCost, 2)
	}

	projCounter := map[string]int{}
	for _, t := range tasks {
		if t.project != "" {
			projCounter[t.project]++
		}
	}
	topProjects := make([]ProjectCount, 0, len(projCounter))
	for proj, cnt := range projCounter {
		topProjects = append(topProjects, ProjectCount{Project: proj, Count: cnt})
	}
	sort.Slice(topProjects, func(i, j int) bool {
		if topProjects[i].Count != topProjects[j].Count {
			return topProjects[i].Count > topProjects[j].Count
		}
		return topProjects[i].Project < topProjects[j].Project
	})
	if len(topProjects) > 10 {
		topProjects = topProjects[:10]
	}

	hourCounter := map[int]int{}
	for _, t := range tasks {
		if t.hasHour {
			hourCounter[t.hour]++
		}
	}
	peakHours := make([]HourCount, 0, len(hourCounter))
	for h, cnt := range hourCounter {
		peakHours = append(peakHours, HourCount{Hour: h, Count: cnt})
	}
	sort.Slice(peakHours, func(i, j int) bool {
		if peakHours[i].Count != peakHours[j].Count {
			return peakHours[i].Count > peakHours[j].Count
		}
		return peakHours[i].Hour < peakHours[j].Hour
	})
	if len(peakHours) > 4 {
		peakHours = peakHours[:4]
	}
	sort.Slice(peakHours, func(i, j int) bool { return peakHours[i].Hour < peakHours[j].Hour })

	// 5. Synthesize style, anti-patterns, recommendations & markdown outputs
	preferredStyle := buildPreferredStyle(brevityLevel, codeSwitchingTerms, recommendAdoptRate, autonomousRatio, memoryPrefs, totalTasks)
	antiPatterns := buildAntiPatterns(lessons, memoryAnti)
	recommendations := buildRecommendations(
		totalTasks, autonomousRatio, discussRatio, attentionLeverage,
		autoDecideRate, recommendAdoptRate, topCorrectionCategories,
		peakHours, topProjects, brevityLevel,
	)

	profile := CommunicationProfile{
		AvgPromptChars:          avgPromptChars,
		BrevityLevel:            brevityLevel,
		CodeSwitchingTerms:      codeSwitchingTerms,
		PreferredStyle:          preferredStyle,
		AntiPatterns:            antiPatterns,
		AutoDecideRate:          autoDecideRate,
		RecommendAdoptRate:      recommendAdoptRate,
		TopCorrectionCategories: topCorrectionCategories,
	}
	activity := ActivityBreakdown{
		TotalTasks:        totalTasks,
		AutonomousRatio:   autonomousRatio,
		DiscussRatio:      discussRatio,
		AttentionLeverage: attentionLeverage,
		TopProjects:       topProjects,
		PeakHours:         peakHours,
	}
	guideMD := renderCommunicationGuide(profile, activity, recommendations)

	res := &Result{
		GeneratedAt:                generatedAt,
		Profile:                    profile,
		Activity:                   activity,
		Recommendations:            recommendations,
		CommunicationGuideMarkdown: guideMD,
		ReportPath:                 a.ReportPath(),
	}

	if persist {
		b, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := atomicWritePrivate(a.ProfilePath(), string(b)+"\n", a.StateDir); err != nil {
			return nil, err
		}
		fullReport := renderFullReport(generatedAt, profile, activity, guideMD)
		if err := atomicWritePrivate(a.ReportPath(), fullReport, a.StateDir); err != nil {
			return nil, err
		}
	}

	return res, nil
}
