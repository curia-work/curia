package queue

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/util"
	"golang.org/x/sys/unix"
)

// Canonical queue section order matching core/queue_store.py.
var QueueSectionOrder = []string{"ideas", "later", "todo", "doing", "done"}

var QueueSections = map[string][2]string{
	"ideas": {"记录", "Ideas"},
	"later": {"搁置", "Backlog"},
	"todo":  {"待问", "To ask"},
	"doing": {"待答", "Waiting"},
	"done":  {"已处理", "Done"},
}

var QueueAliases = map[string][]string{
	"ideas": {"idea", "notes"},
	"later": {"backlog", "later"},
	"todo":  {"todo"},
	"doing": {"已问未答", "doing", "asked"},
	"done":  {"已决定"},
}

var NoticeSectionOrder = []string{"open", "done"}

var NoticeSections = map[string][2]string{
	"open": {"待办", "To do"},
	"done": {"已完成", "Done"},
}

var NoticeAliases = map[string][]string{
	"open": {"未完成", "open", "todo"},
	"done": {"done"},
}

const QueueIntroZh = `# 决策队列

秘书维护。worker 的 NEED_DECISION、要用户定的 TODO 先进这里，按重要程度排序，一次只问用户一件。
像 backlog → todo → doing → done：「搁置」用户说以后再说的，不主动问；「待问」接下来一件件问的；
「待答」问过了、等用户回答；「已处理」定了的，新的在上。「记录」是用户只让记下的想法，不是要问的问题。
每条一行 ` + "`- #编号 [worker] 问题（高|中|低）`" + `。编号用 ` + "`curia queue add`" + ` 拿，跟着条目走，不改；满上限
（默认 999）后从 1 轮转跳过未处理的号，复用已处理的号时旧条目改为 ` + "`#编号@日期`" + `；
在块之间挪用 ` + "`curia queue move 编号 backlog|todo|doing|done`" + `。用户看着面板用编号回答。
`

const QueueIntroEn = `# Decision queue

Kept by the secretary. Workers' NEED_DECISIONs and TODOs the user has to decide land here, most
important first; the user is asked one at a time.
Like backlog -> todo -> doing -> done: Backlog, what the user put off (not asked about); To ask,
asked next, one by one; Waiting, asked and waiting for the answer; Done, decided, newest first.
Ideas holds what the user only asked to note down: not questions.
One line an item: ` + "`- #number [worker] question (high|medium|low)`" + `. Numbers come from
` + "`curia queue add`" + ` and stay with the item; past the cap (default 999) they wrap back to 1,
skipping open items and rewriting reused Done entries to ` + "`#number@YYYY-MM-DD`" + `;
` + "`curia queue move N backlog|todo|doing|done`" + ` moves one. The user answers by number from the panel.
`

const NoticeIntroZh = `# 待办事项

秘书维护。要用户去做、但不用用户拍板的事：去某个 worker 窗口说 push、在 VNC 里装扩展、登录一下。
要用户定的仍然进决策队列。每条一行 ` + "`- #编号 [worker] 要做什么`" + `；` + "`curia notice add`" + ` 登记（编号和
决策队列共用一个序列），用户做完 ` + "`curia notice done 编号`" + `。
`

const NoticeIntroEn = `# To do

Kept by the secretary: things the user has to do that need no decision (say push in a worker's
window, install the extension over VNC, log in somewhere). Decisions still go to the queue. One line
each, ` + "`- #number [worker] what to do`" + `; ` + "`curia notice add`" + ` files one (numbers shared with the
decision queue), ` + "`curia notice done number`" + ` once the user has done it.
`

var (
	LineNumberRe    = regexp.MustCompile(`^(?: *\d+\t)+`)
	bulletRe        = regexp.MustCompile(`^\s*(?:[0-9A-Za-z]{1,4}\.|[-*])\s+(?:(?:\[[ xX]\]\s+)?#(\d+)(?:@(\S+))?\s+)?(\S.*)$`)
	QueueItemRe     = regexp.MustCompile(`^\s*(?:[0-9A-Za-z]{1,4}\.|[-*])\s+(?:(?:\[[ xX]\]\s+)?#(\d+)\s+)?(\S.*)$`)
	RetiredItemRe   = regexp.MustCompile(`^\s*(?:[0-9A-Za-z]{1,4}\.|[-*])\s+(?:\[[ xX]\]\s+)?#(\d+)@(\S+)(?:\s+(\S.*))?$`)
	DoneDateRe      = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})(?:\s+(.*))?$`)
	AskedOnRe       = regexp.MustCompile(`(?i)(\d{4}-\d{2}-\d{2})\s*(?:已问|asked)[:：]\s*`)
	WorkerTagRe     = regexp.MustCompile(`^\[([^\]]+)\]\s*`)
	TrailingParenRe = regexp.MustCompile(`\s*[（(]([^（）()]*)[）)]\s*$`)
	CjkRe           = regexp.MustCompile(`[\x{4e00}-\x{9fff}]`)
	answerPrefixRe  = regexp.MustCompile(`(?i)^(?:用户答|选择框|user\s+answered|choice\s+box)\s*[:：，,]?`)
	firstTokenRe    = regexp.MustCompile(`^\s*([^\s,，;；]+)`)
)

var PriorityMap = map[string]string{
	"高":      "high",
	"high":   "high",
	"中":      "medium",
	"medium": "medium",
	"med":    "medium",
	"低":      "low",
	"low":    "low",
}

var PriorityDisplayZh = map[string]string{"high": "高", "medium": "中", "low": "低"}
var PriorityDisplayEn = map[string]string{"high": "high", "medium": "medium", "low": "low"}

// Typed errors so callers & golden tests can distinguish ValueError vs KeyError semantics.
type ValueError struct{ Msg string }

func (e *ValueError) Error() string { return e.Msg }

type KeyError struct{ Msg string }

func (e *KeyError) Error() string { return e.Msg }

// QueueItem is the canonical structured queue item matching core/queue_store.py.
type QueueItem struct {
	Num             *int    `json:"num"`
	ArchivedDate    *string `json:"archived_date"`
	Worker          *string `json:"worker"`
	Text            string  `json:"text"`
	Priority        *string `json:"priority"`
	AskedAt         *string `json:"asked_at"`
	RawLine         string  `json:"raw_line"`
	Section         string  `json:"section,omitempty"`
	PreviousSection string  `json:"previous_section,omitempty"`
}

// NoticeItem is the canonical structured notice item matching core/queue_store.py.
type NoticeItem struct {
	Num          *int    `json:"num"`
	ArchivedDate *string `json:"archived_date"`
	Worker       *string `json:"worker"`
	Text         string  `json:"text"`
	DoneDate     *string `json:"done_date"`
	RawLine      string  `json:"raw_line"`
	Section      string  `json:"section,omitempty"`
}

// QueueSnapshot holds all five queue sections.
type QueueSnapshot struct {
	Todo  []QueueItem `json:"todo"`
	Doing []QueueItem `json:"doing"`
	Later []QueueItem `json:"later"`
	Ideas []QueueItem `json:"ideas"`
	Done  []QueueItem `json:"done"`
}

// NoticeSnapshot holds open and done notices.
type NoticeSnapshot struct {
	Open []NoticeItem `json:"open"`
	Done []NoticeItem `json:"done"`
}

// SplitLines mimics Python str.splitlines().
func SplitLines(s string) []string {
	if s == "" {
		return []string{}
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return []string{""}
	}
	return strings.Split(s, "\n")
}

// QueueSectionOf maps a "## ..." heading to its canonical section key or "".
func QueueSectionOf(heading string) string {
	low := strings.ToLower(heading)
	for _, key := range QueueSectionOrder {
		words := QueueSections[key]
		for _, w := range words {
			if strings.Contains(low, strings.ToLower(w)) {
				return key
			}
		}
		for _, w := range QueueAliases[key] {
			if strings.Contains(low, strings.ToLower(w)) {
				return key
			}
		}
	}
	return ""
}

// NoticeSectionOf maps a "## ..." heading to "open", "done", or "".
func NoticeSectionOf(heading string) string {
	low := strings.ToLower(heading)
	for _, key := range NoticeSectionOrder {
		words := NoticeSections[key]
		for _, w := range words {
			if strings.Contains(low, strings.ToLower(w)) {
				return key
			}
		}
		for _, w := range NoticeAliases[key] {
			if strings.Contains(low, strings.ToLower(w)) {
				return key
			}
		}
	}
	return ""
}

// NormalizeSectionKey normalizes any section name or alias to canonical key.
func NormalizeSectionKey(name string) (string, error) {
	s := strings.TrimSpace(name)
	low := strings.ToLower(s)
	if _, ok := QueueSections[low]; ok {
		return low, nil
	}
	for _, key := range QueueSectionOrder {
		words := QueueSections[key]
		for _, w := range words {
			wl := strings.ToLower(w)
			if low == wl || strings.Contains(low, wl) {
				return key, nil
			}
		}
		for _, w := range QueueAliases[key] {
			wl := strings.ToLower(w)
			if low == wl || strings.Contains(low, wl) {
				return key, nil
			}
		}
	}
	return "", &ValueError{Msg: fmt.Sprintf("unknown queue section: %q", name)}
}

// SectionLabel returns the human-readable section name for zh or en.
func SectionLabel(key string, zh bool) string {
	pair, ok := QueueSections[key]
	if !ok {
		return key
	}
	if zh {
		return pair[0]
	}
	return pair[1]
}

// NoticeSectionLabel returns the human-readable notice section name for zh or en.
func NoticeSectionLabel(key string, zh bool) string {
	pair, ok := NoticeSections[key]
	if !ok {
		return key
	}
	if zh {
		return pair[0]
	}
	return pair[1]
}

func extractPriority(note string) string {
	m := firstTokenRe.FindStringSubmatch(note)
	if len(m) < 2 {
		return ""
	}
	return PriorityMap[strings.ToLower(m[1])]
}

func normalizePriorityArg(priority string) (string, error) {
	p := strings.TrimSpace(priority)
	if p == "" {
		return "", nil
	}
	norm, ok := PriorityMap[strings.ToLower(p)]
	if !ok {
		return "", &ValueError{Msg: fmt.Sprintf("invalid priority: %q", priority)}
	}
	return norm, nil
}

// RepairQueueLines strips Read-style line numbers and merges duplicated sections.
func RepairQueueLines(lines []string, zh bool) ([]string, []string) {
	problems := []string{}
	outLines := make([]string, len(lines))
	copy(outLines, lines)

	numbered := 0
	for _, line := range outLines {
		if LineNumberRe.MatchString(line) {
			numbered++
		}
	}
	if numbered > 0 {
		for i, line := range outLines {
			outLines[i] = LineNumberRe.ReplaceAllString(line, "")
		}
		if zh {
			problems = append(problems, fmt.Sprintf("%d 行前面有行号", numbered))
		} else {
			problems = append(problems, fmt.Sprintf("%d lines had line numbers in front", numbered))
		}
	}

	var heads []int
	var keys []string
	counts := map[string]int{}
	for i, line := range outLines {
		if strings.HasPrefix(line, "## ") {
			if k := QueueSectionOf(line); k != "" {
				heads = append(heads, i)
				keys = append(keys, k)
				counts[k]++
			}
		}
	}

	var twice []string
	for _, k := range QueueSectionOrder {
		if counts[k] > 1 {
			twice = append(twice, k)
		}
	}
	if len(twice) == 0 {
		return outLines, problems
	}

	labelIdx := 1
	sep := ", "
	prefix := "sections twice: "
	if zh {
		labelIdx = 0
		sep = "、"
		prefix = "分区重复："
	}
	labels := make([]string, 0, len(twice))
	for _, k := range twice {
		labels = append(labels, QueueSections[k][labelIdx])
	}
	problems = append(problems, prefix+strings.Join(labels, sep))

	type block struct {
		head string
		body []string
	}
	blocks := map[string]block{}
	for n, i := range heads {
		key := keys[n]
		end := len(outLines)
		if n+1 < len(heads) {
			end = heads[n+1]
		}
		body := append([]string(nil), outLines[i+1:end]...)
		for len(body) > 0 && strings.TrimSpace(body[0]) == "" {
			body = body[1:]
		}
		for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
			body = body[:len(body)-1]
		}
		existing, exists := blocks[key]
		if !exists {
			blocks[key] = block{head: outLines[i], body: body}
		} else if key == "done" {
			combined := make([]string, 0, len(body)+1+len(existing.body))
			combined = append(combined, body...)
			combined = append(combined, "")
			combined = append(combined, existing.body...)
			blocks["done"] = block{head: existing.head, body: combined}
		} else {
			combined := append(append([]string(nil), existing.body...), body...)
			blocks[key] = block{head: existing.head, body: combined}
		}
	}

	merged := append([]string(nil), outLines[:heads[0]]...)
	for _, key := range QueueSectionOrder {
		if b, ok := blocks[key]; ok {
			merged = append(merged, b.head, "")
			merged = append(merged, b.body...)
			if len(b.body) > 0 {
				merged = append(merged, "")
			}
		}
	}
	return merged, problems
}

func queueHeading(key string, zh bool) string {
	idx := 1
	if zh {
		idx = 0
	}
	label := QueueSections[key][idx]
	if key == "todo" {
		if zh {
			return "## " + label + "（按优先级）"
		}
		return "## " + label + " (by priority)"
	}
	return "## " + label
}

// QueueTemplate returns the default queue.md content.
func QueueTemplate(zh bool) string {
	var b strings.Builder
	if zh {
		b.WriteString(QueueIntroZh)
	} else {
		b.WriteString(QueueIntroEn)
	}
	for _, key := range QueueSectionOrder {
		b.WriteString("\n")
		b.WriteString(queueHeading(key, zh))
		b.WriteString("\n")
	}
	return b.String()
}

// NoticeTemplate returns the default notices.md content.
func NoticeTemplate(zh bool) string {
	var b strings.Builder
	idx := 1
	if zh {
		b.WriteString(NoticeIntroZh)
		idx = 0
	} else {
		b.WriteString(NoticeIntroEn)
	}
	for _, key := range NoticeSectionOrder {
		b.WriteString("\n## ")
		b.WriteString(NoticeSections[key][idx])
		b.WriteString("\n")
	}
	return b.String()
}

func collapseBlankLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	for i, line := range lines {
		if strings.TrimSpace(line) != "" || i == 0 || strings.TrimSpace(lines[i-1]) != "" {
			out = append(out, line)
		}
	}
	return out
}

// NormalizeQueueLines repairs lines and ensures all five canonical sections exist in order.
func NormalizeQueueLines(lines []string, defaultZh bool) []string {
	repaired, _ := RepairQueueLines(lines, defaultZh)
	var heads []int
	for i, line := range repaired {
		if strings.HasPrefix(line, "## ") {
			heads = append(heads, i)
		}
	}
	var old []int
	for _, i := range heads {
		if strings.Contains(repaired[i], "已问未答") {
			old = append(old, i)
		}
	}
	for _, i := range old {
		repaired[i] = "## 待答"
	}
	if len(old) > 0 && len(heads) > 0 {
		titleIdx := -1
		for i := 0; i < heads[0]; i++ {
			if strings.HasPrefix(repaired[i], "# ") {
				titleIdx = i
				break
			}
		}
		if titleIdx >= 0 {
			intro := append(SplitLines(QueueIntroZh), "")
			next := make([]string, 0, titleIdx+len(intro)+len(repaired)-heads[0])
			next = append(next, repaired[:titleIdx]...)
			next = append(next, intro...)
			next = append(next, repaired[heads[0]:]...)
			repaired = next
			heads = heads[:0]
			for i, line := range repaired {
				if strings.HasPrefix(line, "## ") {
					heads = append(heads, i)
				}
			}
		}
	}
	zh := defaultZh
	if len(heads) > 0 {
		zh = false
		for _, i := range heads {
			if CjkRe.MatchString(repaired[i]) {
				zh = true
				break
			}
		}
	}

	for idxKey, key := range QueueSectionOrder {
		have := map[string]int{}
		for i, line := range repaired {
			if strings.HasPrefix(line, "## ") {
				if k := QueueSectionOf(line); k != "" {
					have[k] = i
				}
			}
		}
		if _, ok := have[key]; ok {
			continue
		}
		minLater := -1
		for _, lk := range QueueSectionOrder[idxKey+1:] {
			if pos, ok := have[lk]; ok {
				if minLater == -1 || pos < minLater {
					minLater = pos
				}
			}
		}
		head := "## " + SectionLabel(key, zh)
		if minLater >= 0 {
			next := make([]string, 0, len(repaired)+2)
			next = append(next, repaired[:minLater]...)
			next = append(next, head, "")
			next = append(next, repaired[minLater:]...)
			repaired = next
		} else {
			repaired = append(repaired, "", head)
		}
	}
	return collapseBlankLines(repaired)
}

func sectionSpan(lines []string, key string, sectionFn func(string) string) (int, int) {
	var heads []int
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			heads = append(heads, i)
		}
	}
	at := -1
	for _, i := range heads {
		if sectionFn(lines[i]) == key {
			at = i
			break
		}
	}
	if at < 0 {
		return len(lines), len(lines)
	}
	end := len(lines)
	for _, i := range heads {
		if i > at {
			end = i
			break
		}
	}
	return at, end
}

func sectionAppend(lines []string, key, itemLine string, sectionFn func(string) string, doneKey string) []string {
	at, end := sectionSpan(lines, key, sectionFn)
	if at >= len(lines) {
		return append(lines, itemLine)
	}
	if key == doneKey {
		next := make([]string, 0, len(lines)+2)
		next = append(next, lines[:at+1]...)
		next = append(next, "", itemLine)
		next = append(next, lines[at+1:]...)
		return next
	}
	for end > at+1 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	insert := []string{itemLine}
	if end == at+1 {
		insert = []string{"", itemLine}
	}
	next := make([]string, 0, len(lines)+len(insert))
	next = append(next, lines[:end]...)
	next = append(next, insert...)
	next = append(next, lines[end:]...)
	return next
}

func withAskedDate(text string, zh bool, today string) string {
	if AskedOnRe.MatchString(text) {
		return text
	}
	at := 0
	if loc := WorkerTagRe.FindStringIndex(text); loc != nil {
		at = loc[1]
	}
	if today == "" {
		today = time.Now().Format("2006-01-02")
	}
	label := "asked: "
	if zh {
		label = "已问："
	}
	return text[:at] + today + " " + label + text[at:]
}

func withoutAskedDate(text string) string {
	loc := AskedOnRe.FindStringIndex(text)
	if loc == nil {
		return text
	}
	return text[:loc[0]] + text[loc[1]:]
}

// RetireClosedLines rewrites closed entries carrying bare #num to #num@YYYY-MM-DD (or #num@old).
func RetireClosedLines(lines []string, num int, sectionOf func(string) string, doneKey, fallbackDate string) bool {
	target := strconv.Itoa(num)
	section := ""
	changed := false
	for i, line := range lines {
		clean := LineNumberRe.ReplaceAllString(line, "")
		if strings.HasPrefix(clean, "## ") {
			section = sectionOf(clean)
			continue
		}
		if section != doneKey {
			continue
		}
		m := QueueItemRe.FindStringSubmatch(clean)
		if len(m) < 3 || m[1] != target {
			continue
		}
		body := strings.TrimSpace(m[2])
		prefix := ""
		rest := body
		if loc := WorkerTagRe.FindStringIndex(body); loc != nil {
			prefix = body[:loc[1]]
			rest = body[loc[1]:]
		}
		stamp := fallbackDate
		if dm := DoneDateRe.FindStringSubmatch(rest); len(dm) >= 3 {
			stamp = dm[1]
			rest = strings.TrimSpace(dm[2])
		} else if stamp == "" {
			stamp = "old"
		}
		lines[i] = strings.TrimRight(fmt.Sprintf("- #%s@%s %s%s", target, stamp, prefix, rest), " \t")
		changed = true
	}
	return changed
}

func matchBullet(clean string) (num *int, archivedDate *string, body string, ok bool) {
	if rm := RetiredItemRe.FindStringSubmatch(clean); len(rm) >= 4 {
		n, _ := strconv.Atoi(rm[1])
		ad := rm[2]
		return &n, &ad, strings.TrimSpace(rm[3]), true
	}
	m := bulletRe.FindStringSubmatch(clean)
	if len(m) < 4 {
		return nil, nil, "", false
	}
	if m[1] != "" {
		n, _ := strconv.Atoi(m[1])
		num = &n
	}
	if m[2] != "" {
		ad := m[2]
		archivedDate = &ad
	}
	return num, archivedDate, strings.TrimSpace(m[3]), true
}

// ParseQueueLine parses a single queue.md item line into a canonical QueueItem.
func ParseQueueLine(line, section string) *QueueItem {
	clean := strings.TrimRight(LineNumberRe.ReplaceAllString(line, ""), "\r\n")
	num, archivedDate, body, ok := matchBullet(clean)
	if !ok {
		return nil
	}
	var worker *string
	if m := WorkerTagRe.FindStringSubmatchIndex(body); m != nil {
		w := body[m[2]:m[3]]
		worker = &w
		body = body[m[1]:]
	}

	var askedAt *string
	var priority *string
	if loc := AskedOnRe.FindStringSubmatchIndex(body); loc != nil && loc[0] == 0 {
		a := body[loc[2]:loc[3]]
		askedAt = &a
		body = body[loc[1]:]
	} else if pm := TrailingParenRe.FindStringSubmatchIndex(body); pm != nil {
		prio := extractPriority(body[pm[2]:pm[3]])
		if prio != "" {
			priority = &prio
			body = strings.TrimRight(body[:pm[0]], " \t")
		}
	}

	return &QueueItem{
		Num:          num,
		ArchivedDate: archivedDate,
		Worker:       worker,
		Text:         body,
		Priority:     priority,
		AskedAt:      askedAt,
		RawLine:      clean,
	}
}

// ParseNoticeLine parses a single notices.md item line into a canonical NoticeItem.
func ParseNoticeLine(line, section string) *NoticeItem {
	clean := strings.TrimRight(LineNumberRe.ReplaceAllString(line, ""), "\r\n")
	num, archivedDate, body, ok := matchBullet(clean)
	if !ok {
		return nil
	}
	var worker *string
	if m := WorkerTagRe.FindStringSubmatchIndex(body); m != nil {
		w := body[m[2]:m[3]]
		worker = &w
		body = body[m[1]:]
	}
	var doneDate *string
	if section == "done" {
		if dm := DoneDateRe.FindStringSubmatch(body); len(dm) >= 3 {
			d := dm[1]
			doneDate = &d
			body = strings.TrimSpace(dm[2])
		}
	}
	return &NoticeItem{
		Num:          num,
		ArchivedDate: archivedDate,
		Worker:       worker,
		Text:         body,
		DoneDate:     doneDate,
		RawLine:      clean,
	}
}

// Store is a lock-safe, format-compatible reader/writer for queue.md and notices.md.
type Store struct {
	Home              string
	LanguageOverride  string
	MaxNumberOverride *int
	mu                sync.Mutex
}

// NewStore creates a QueueStore for home.
func NewStore(home string) *Store {
	return &Store{Home: home}
}

func (s *Store) QueuePath() string      { return filepath.Join(s.Home, "queue.md") }
func (s *Store) NoticesPath() string    { return filepath.Join(s.Home, "notices.md") }
func (s *Store) LastNumberPath() string { return filepath.Join(s.Home, "queue.last") }
func (s *Store) MetaPath() string       { return filepath.Join(s.Home, "queue-meta.json") }
func (s *Store) LockPath() string       { return filepath.Join(s.Home, ".queue-store.lock") }

func (s *Store) withLock(fn func() error) error {
	if err := os.MkdirAll(s.Home, 0o755); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	lf, err := os.OpenFile(s.LockPath(), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lf.Close()

	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX); err != nil {
		return fmt.Errorf("flock queue store: %w", err)
	}
	defer func() { _ = unix.Flock(int(lf.Fd()), unix.LOCK_UN) }()

	return fn()
}

func (s *Store) isZh() bool {
	if s.LanguageOverride != "" {
		return strings.HasPrefix(strings.ToLower(s.LanguageOverride), "zh")
	}
	cfg := config.Load(s.Home)
	return cfg.IsZh()
}

func (s *Store) queueMaxNumber() int {
	if s.MaxNumberOverride != nil {
		if *s.MaxNumberOverride <= 0 {
			return 0
		}
		return *s.MaxNumberOverride
	}
	cfg := config.Load(s.Home)
	return cfg.EffectiveQueueMaxNumber()
}

func (s *Store) readMeta() map[string]map[string]any {
	out := map[string]map[string]any{}
	b, err := os.ReadFile(s.MetaPath())
	if err != nil {
		return out
	}
	_ = json.Unmarshal(b, &out)
	if out == nil {
		out = map[string]map[string]any{}
	}
	return out
}

func (s *Store) writeMeta(meta map[string]map[string]any) {
	b, err := json.MarshalIndent(meta, "", " ")
	if err != nil {
		return
	}
	_ = atomicWriteText(s.MetaPath(), string(b)+"\n")
}

func (s *Store) noteAdded(num int) {
	meta := s.readMeta()
	now := time.Now()
	meta[strconv.Itoa(num)] = map[string]any{
		"added": now.Format("2006-01-02"),
		"at":    now.Format(time.RFC3339),
	}
	s.writeMeta(meta)
}

func (s *Store) noteToAsk(num int) {
	meta := s.readMeta()
	k := strconv.Itoa(num)
	if meta[k] == nil {
		meta[k] = map[string]any{}
	}
	meta[k]["todo_at"] = time.Now().Format(time.RFC3339)
	s.writeMeta(meta)
}

func (s *Store) forgetNumberState(num int) {
	stalePath := filepath.Join(s.Home, "stale.json")
	if b, err := os.ReadFile(stalePath); err == nil {
		var told map[string]any
		if json.Unmarshal(b, &told) == nil && told != nil {
			k1 := fmt.Sprintf("queue:%d", num)
			k2 := fmt.Sprintf("notice:%d", num)
			_, has1 := told[k1]
			_, has2 := told[k2]
			if has1 || has2 {
				delete(told, k1)
				delete(told, k2)
				if out, err := json.MarshalIndent(told, "", " "); err == nil {
					_ = atomicWriteText(stalePath, string(out)+"\n")
				}
			}
		}
	}
	idlePath := filepath.Join(s.Home, "idle-nudges.json")
	if b, err := os.ReadFile(idlePath); err == nil {
		var state map[string]any
		if json.Unmarshal(b, &state) == nil && state != nil {
			if items, ok := state["items"].([]any); ok {
				filtered := make([]any, 0, len(items))
				changed := false
				for _, x := range items {
					if fx, ok := x.(float64); ok && int(fx) == num {
						changed = true
						continue
					}
					filtered = append(filtered, x)
				}
				if changed {
					state["items"] = filtered
					if out, err := json.Marshal(state); err == nil {
						_ = atomicWriteText(idlePath, string(out))
					}
				}
			}
		}
	}
}

func (s *Store) backupDamagedQueue(rawLines []string) string {
	backups := filepath.Join(s.Home, "backups")
	_ = os.MkdirAll(backups, 0o755)
	keep := filepath.Join(backups, fmt.Sprintf("queue-%s.md", time.Now().Format("20060102-150405")))
	_ = os.WriteFile(keep, []byte(strings.Join(rawLines, "\n")+"\n"), 0o644)
	return keep
}

func openQueueNumbers(lines []string) map[int]bool {
	nums := map[int]bool{}
	section := ""
	for _, line := range lines {
		clean := LineNumberRe.ReplaceAllString(line, "")
		if strings.HasPrefix(clean, "## ") {
			section = QueueSectionOf(clean)
			continue
		}
		if section == "" || section == "done" {
			continue
		}
		if m := QueueItemRe.FindStringSubmatch(clean); len(m) >= 2 && m[1] != "" {
			if n, err := strconv.Atoi(m[1]); err == nil {
				nums[n] = true
			}
		}
	}
	return nums
}

func openNoticeNumbers(lines []string) map[int]bool {
	nums := map[int]bool{}
	section := ""
	for _, line := range lines {
		clean := LineNumberRe.ReplaceAllString(line, "")
		if strings.HasPrefix(clean, "## ") {
			section = NoticeSectionOf(clean)
			continue
		}
		if section != "open" {
			continue
		}
		if m := QueueItemRe.FindStringSubmatch(clean); len(m) >= 2 && m[1] != "" {
			if n, err := strconv.Atoi(m[1]); err == nil {
				nums[n] = true
			}
		}
	}
	return nums
}

func (s *Store) takeNumberLocked(queueLines, noticeLines []string) (int, error) {
	qLines := queueLines
	if qLines == nil {
		if b, err := os.ReadFile(s.QueuePath()); err == nil {
			qLines, _ = RepairQueueLines(SplitLines(string(b)), s.isZh())
		} else {
			qLines = []string{}
		}
	}
	nLines := noticeLines
	if nLines == nil {
		if b, err := os.ReadFile(s.NoticesPath()); err == nil {
			nLines = SplitLines(string(b))
		} else {
			nLines = []string{}
		}
	}

	inUse := openQueueNumbers(qLines)
	for n := range openNoticeNumbers(nLines) {
		inUse[n] = true
	}

	var lastNum *int
	if b, err := os.ReadFile(s.LastNumberPath()); err == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			lastNum = &v
		}
	}

	allSeenMax := func() int {
		maxN := 0
		scan := func(ls []string) {
			for _, line := range ls {
				clean := LineNumberRe.ReplaceAllString(line, "")
				if m := QueueItemRe.FindStringSubmatch(clean); len(m) >= 2 && m[1] != "" {
					if v, err := strconv.Atoi(m[1]); err == nil && v > maxN {
						maxN = v
					}
				}
			}
		}
		scan(qLines)
		scan(nLines)
		return maxN
	}

	capN := s.queueMaxNumber()
	var chosen int
	if capN <= 0 {
		maxN := allSeenMax()
		if lastNum != nil && *lastNum > maxN {
			maxN = *lastNum
		}
		chosen = maxN + 1
	} else {
		ln := 0
		if lastNum == nil {
			ln = allSeenMax()
		} else {
			ln = *lastNum
		}
		start := 1
		if ln >= 0 && ln < capN {
			start = ln + 1
		}
		found := false
		for offset := 0; offset < capN; offset++ {
			cand := ((start - 1 + offset) % capN) + 1
			if !inUse[cand] {
				chosen = cand
				found = true
				break
			}
		}
		if !found {
			maxN := capN
			for n := range inUse {
				if n > maxN {
					maxN = n
				}
			}
			chosen = maxN + 1
		}
	}

	if err := atomicWriteText(s.LastNumberPath(), fmt.Sprintf("%d\n", chosen)); err != nil {
		return 0, err
	}
	return chosen, nil
}

func (s *Store) retireClosedInFileLocked(path string, num int, sectionFn func(string) string, fallbackDate string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	lines := SplitLines(string(b))
	if !RetireClosedLines(lines, num, sectionFn, "done", fallbackDate) {
		return false
	}
	_ = atomicWriteText(path, strings.Join(lines, "\n")+"\n")
	return true
}

func (s *Store) claimReusedNumberLocked(num int, queueLines, noticeLines []string) {
	fallback := ""
	if rec := s.readMeta()[strconv.Itoa(num)]; rec != nil {
		if added, ok := rec["added"].(string); ok {
			fallback = added
		}
	}
	if queueLines != nil {
		RetireClosedLines(queueLines, num, QueueSectionOf, "done", fallback)
	} else {
		s.retireClosedInFileLocked(s.QueuePath(), num, QueueSectionOf, fallback)
	}
	if noticeLines != nil {
		RetireClosedLines(noticeLines, num, NoticeSectionOf, "done", fallback)
	} else {
		s.retireClosedInFileLocked(s.NoticesPath(), num, NoticeSectionOf, fallback)
	}
	s.forgetNumberState(num)
	s.noteAdded(num)
}

// LoadQueue reads queue.md into a canonical QueueSnapshot.
func (s *Store) LoadQueue() (QueueSnapshot, error) {
	res := QueueSnapshot{
		Todo:  []QueueItem{},
		Doing: []QueueItem{},
		Later: []QueueItem{},
		Ideas: []QueueItem{},
		Done:  []QueueItem{},
	}
	b, err := os.ReadFile(s.QueuePath())
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return res, err
	}
	lines, _ := RepairQueueLines(SplitLines(string(b)), s.isZh())
	section := ""
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			section = QueueSectionOf(line)
			continue
		}
		if section == "" {
			continue
		}
		item := ParseQueueLine(line, section)
		if item == nil {
			continue
		}
		switch section {
		case "todo":
			res.Todo = append(res.Todo, *item)
		case "doing":
			res.Doing = append(res.Doing, *item)
		case "later":
			res.Later = append(res.Later, *item)
		case "ideas":
			res.Ideas = append(res.Ideas, *item)
		case "done":
			res.Done = append(res.Done, *item)
		}
	}
	return res, nil
}

// AddQueueOptions configures AddQueueItem.
type AddQueueOptions struct {
	Worker   string
	Section  string
	Priority string
	Today    string
}

// AddQueueItem adds a new item to queue.md with shared numbering, wrap/retirement, and atomic write.
func (s *Store) AddQueueItem(text string, opts AddQueueOptions) (QueueItem, error) {
	cleanText := strings.TrimSpace(strings.Join(SplitLines(text), " "))
	if cleanText == "" {
		return QueueItem{}, &ValueError{Msg: "queue item text must not be empty"}
	}
	sec := opts.Section
	if sec == "" {
		sec = "todo"
	}
	secKey, err := NormalizeSectionKey(sec)
	if err != nil {
		return QueueItem{}, err
	}
	prio, err := normalizePriorityArg(opts.Priority)
	if err != nil {
		return QueueItem{}, err
	}

	var result QueueItem
	err = s.withLock(func() error {
		zh := s.isZh()
		var lines []string
		if b, err := os.ReadFile(s.QueuePath()); err == nil {
			raw := SplitLines(string(b))
			_, problems := RepairQueueLines(raw, zh)
			if len(problems) > 0 {
				s.backupDamagedQueue(raw)
			}
			lines = NormalizeQueueLines(raw, zh)
		} else {
			lines = NormalizeQueueLines(SplitLines(QueueTemplate(zh)), zh)
		}

		fileZh := zh
		hasHeads := false
		for _, line := range lines {
			if strings.HasPrefix(line, "## ") {
				if !hasHeads {
					fileZh = false
					hasHeads = true
				}
				if CjkRe.MatchString(line) {
					fileZh = true
					break
				}
			}
		}

		body := cleanText
		if w := strings.Trim(strings.TrimSpace(opts.Worker), "[]"); w != "" && !WorkerTagRe.MatchString(body) {
			body = fmt.Sprintf("[%s] %s", w, body)
		}
		if prio != "" {
			hasPrio := false
			if pm := TrailingParenRe.FindStringSubmatch(body); len(pm) >= 2 && extractPriority(pm[1]) != "" {
				hasPrio = true
			}
			if !hasPrio {
				if fileZh {
					body = fmt.Sprintf("%s（%s）", body, PriorityDisplayZh[prio])
				} else {
					body = fmt.Sprintf("%s (%s)", body, PriorityDisplayEn[prio])
				}
			}
		}

		num, err := s.takeNumberLocked(lines, nil)
		if err != nil {
			return err
		}
		s.claimReusedNumberLocked(num, lines, nil)
		if secKey == "todo" {
			s.noteToAsk(num)
		}

		dateStr := opts.Today
		if dateStr == "" {
			dateStr = time.Now().Format("2006-01-02")
		}
		var formatted string
		switch secKey {
		case "doing":
			formatted = withAskedDate(body, fileZh, dateStr)
		case "done":
			at := 0
			if loc := WorkerTagRe.FindStringIndex(body); loc != nil {
				at = loc[1]
			}
			formatted = body[:at] + dateStr + " " + body[at:]
		default:
			formatted = body
		}

		itemLine := fmt.Sprintf("- #%d %s", num, formatted)
		lines = sectionAppend(lines, secKey, itemLine, QueueSectionOf, "done")
		lines = collapseBlankLines(lines)
		if err := atomicWriteText(s.QueuePath(), strings.Join(lines, "\n")+"\n"); err != nil {
			return err
		}
		parsed := ParseQueueLine(itemLine, secKey)
		if parsed == nil {
			return errors.New("internal: failed to parse written queue item")
		}
		parsed.Section = secKey
		result = *parsed
		return nil
	})
	return result, err
}

// DecideItem atomically moves #num to moveTo (default "done") with an optional answer/note.
func (s *Store) DecideItem(num int, answer, moveTo, today string) (QueueItem, error) {
	if moveTo == "" {
		moveTo = "done"
	}
	targetKey, err := NormalizeSectionKey(moveTo)
	if err != nil {
		return QueueItem{}, err
	}
	targetNum := strconv.Itoa(num)
	cleanAnswer := strings.TrimSpace(strings.Join(SplitLines(answer), " "))

	var result QueueItem
	err = s.withLock(func() error {
		qBytes, err := os.ReadFile(s.QueuePath())
		if err != nil {
			if os.IsNotExist(err) {
				if nb, err2 := os.ReadFile(s.NoticesPath()); err2 == nil {
					if openNoticeNumbers(SplitLines(string(nb)))[num] {
						return &ValueError{Msg: fmt.Sprintf("#%s is an open notice in %s, not a queue decision; use complete_notice(%s)", targetNum, s.NoticesPath(), targetNum)}
					}
				}
				return &KeyError{Msg: fmt.Sprintf("queue item #%s not found (queue.md does not exist)", targetNum)}
			}
			return err
		}

		zh := s.isZh()
		raw := SplitLines(string(qBytes))
		_, problems := RepairQueueLines(raw, zh)
		if len(problems) > 0 {
			s.backupDamagedQueue(raw)
		}
		lines := NormalizeQueueLines(raw, zh)

		fileZh := zh
		hasHeads := false
		for _, line := range lines {
			if strings.HasPrefix(line, "## ") {
				if !hasHeads {
					fileZh = false
					hasHeads = true
				}
				if CjkRe.MatchString(line) {
					fileZh = true
					break
				}
			}
		}

		var openFound, doneFound []int
		sec := ""
		for i, line := range lines {
			if strings.HasPrefix(line, "## ") {
				sec = QueueSectionOf(line)
				continue
			}
			if m := QueueItemRe.FindStringSubmatch(line); len(m) >= 2 && m[1] == targetNum {
				if sec == "done" {
					doneFound = append(doneFound, i)
				} else {
					openFound = append(openFound, i)
				}
			}
		}

		openNotice := false
		if len(openFound) == 0 {
			if nb, err2 := os.ReadFile(s.NoticesPath()); err2 == nil {
				openNotice = openNoticeNumbers(SplitLines(string(nb)))[num]
			}
		}
		if len(openFound) == 0 && openNotice {
			return &ValueError{Msg: fmt.Sprintf("#%s is an open notice in %s, not a queue decision; use complete_notice(%s)", targetNum, s.NoticesPath(), targetNum)}
		}
		if len(openFound) == 0 && len(doneFound) == 0 {
			return &KeyError{Msg: fmt.Sprintf("queue item #%s not found in %s", targetNum, s.QueuePath())}
		}

		idx := 0
		if len(openFound) > 0 {
			idx = openFound[0]
		} else {
			idx = doneFound[0]
		}
		fromSection := ""
		for j := idx; j >= 0; j-- {
			if strings.HasPrefix(lines[j], "## ") {
				fromSection = QueueSectionOf(lines[j])
				break
			}
		}

		mLine := QueueItemRe.FindStringSubmatch(lines[idx])
		body := strings.TrimSpace(mLine[2])
		dateStr := today
		if dateStr == "" {
			dateStr = time.Now().Format("2006-01-02")
		}

		switch targetKey {
		case "doing":
			body = withAskedDate(body, fileZh, dateStr)
		case "todo", "later":
			body = withoutAskedDate(body)
		}

		if targetKey == "done" {
			at := 0
			if loc := WorkerTagRe.FindStringIndex(body); loc != nil {
				at = loc[1]
			}
			var rest string
			if cleanAnswer != "" {
				if answerPrefixRe.MatchString(cleanAnswer) {
					rest = cleanAnswer
				} else if fileZh {
					rest = "用户答：" + cleanAnswer
				} else {
					rest = "user answered: " + cleanAnswer
				}
			} else {
				rest = withoutAskedDate(body[at:])
			}
			body = body[:at] + dateStr + " " + rest
		} else if cleanAnswer != "" {
			body = body + " " + cleanAnswer
		}

		lines = append(lines[:idx], lines[idx+1:]...)
		if idx < len(lines) && strings.TrimSpace(lines[idx]) == "" && idx > 0 && strings.TrimSpace(lines[idx-1]) == "" {
			lines = append(lines[:idx], lines[idx+1:]...)
		}

		if targetKey == "done" && fromSection != "done" {
			fallback := ""
			if rec := s.readMeta()[targetNum]; rec != nil {
				if added, ok := rec["added"].(string); ok {
					fallback = added
				}
			}
			RetireClosedLines(lines, num, QueueSectionOf, "done", fallback)
		}

		newLine := fmt.Sprintf("- #%s %s", targetNum, body)
		lines = sectionAppend(lines, targetKey, newLine, QueueSectionOf, "done")
		lines = collapseBlankLines(lines)
		if err := atomicWriteText(s.QueuePath(), strings.Join(lines, "\n")+"\n"); err != nil {
			return err
		}

		if targetKey == "todo" && fromSection != "todo" {
			s.noteToAsk(num)
		}

		parsed := ParseQueueLine(newLine, targetKey)
		if parsed == nil {
			return errors.New("internal: failed to parse moved queue item")
		}
		parsed.Section = targetKey
		parsed.PreviousSection = fromSection
		result = *parsed
		return nil
	})
	return result, err
}

// DoctorReport holds the results of checking queue.md health.
type DoctorReport struct {
	OK       bool     `json:"ok"`
	Problems []string `json:"problems"`
	Backup   string   `json:"backup,omitempty"`
}

// Doctor checks queue.md for formatting damage, duplicate numbers, unnumbered open items, and loose items.
func (s *Store) Doctor(fix bool) (DoctorReport, error) {
	zh := s.isZh()
	var raw []string
	if b, err := os.ReadFile(s.QueuePath()); err == nil {
		raw = SplitLines(string(b))
	} else if os.IsNotExist(err) {
		raw = SplitLines(QueueTemplate(zh))
	} else {
		return DoctorReport{}, err
	}

	repaired, problems := RepairQueueLines(raw, zh)
	seen := map[string][]string{}
	section := ""
	loose := 0
	unnumbered := 0
	for _, line := range repaired {
		if strings.HasPrefix(line, "## ") {
			section = QueueSectionOf(line)
			continue
		}
		m := QueueItemRe.FindStringSubmatch(line)
		if len(m) >= 3 {
			if section == "" {
				loose++
			}
			if m[1] != "" {
				seen[m[1]] = append(seen[m[1]], section)
			} else if section != "" && section != "done" {
				unnumbered++
			}
		}
	}

	var twiceKeys []string
	for n, secs := range seen {
		if len(secs) > 1 {
			twiceKeys = append(twiceKeys, n)
		}
	}
	sort.Strings(twiceKeys)
	if len(twiceKeys) > 0 {
		parts := make([]string, 0, len(twiceKeys))
		for _, n := range twiceKeys {
			snames := make([]string, 0, len(seen[n]))
			for _, k := range seen[n] {
				if k == "" {
					snames = append(snames, "?")
				} else {
					snames = append(snames, SectionLabel(k, zh))
				}
			}
			parts = append(parts, fmt.Sprintf("#%s（%s）", n, strings.Join(snames, "/")))
		}
		if zh {
			problems = append(problems, "编号出现多次："+strings.Join(parts, ", "))
		} else {
			problems = append(problems, "numbers more than once: "+strings.Join(parts, ", "))
		}
	}
	if unnumbered > 0 {
		if zh {
			problems = append(problems, fmt.Sprintf("%d 条未定的没有编号（`curia queue number`）", unnumbered))
		} else {
			problems = append(problems, fmt.Sprintf("%d open items without a number (`curia queue number`)", unnumbered))
		}
	}
	if loose > 0 {
		if zh {
			problems = append(problems, fmt.Sprintf("%d 条在所有分区之前", loose))
		} else {
			problems = append(problems, fmt.Sprintf("%d items above the first section", loose))
		}
	}

	rep := DoctorReport{
		OK:       len(problems) == 0,
		Problems: problems,
	}

	if fix && len(problems) > 0 {
		err := s.withLock(func() error {
			rep.Backup = s.backupDamagedQueue(raw)
			norm := NormalizeQueueLines(raw, zh)
			return atomicWriteText(s.QueuePath(), strings.Join(norm, "\n")+"\n")
		})
		if err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// NumberOpen assigns numbers to any unnumbered open items in queue.md.
func (s *Store) NumberOpen() ([]string, error) {
	var assigned []string
	err := s.withLock(func() error {
		zh := s.isZh()
		var raw []string
		if b, err := os.ReadFile(s.QueuePath()); err == nil {
			raw = SplitLines(string(b))
		} else {
			raw = SplitLines(QueueTemplate(zh))
		}
		lines := NormalizeQueueLines(raw, zh)
		inOpen := false
		for i, line := range lines {
			if strings.HasPrefix(line, "## ") {
				sec := QueueSectionOf(line)
				inOpen = sec != "" && sec != "done"
				continue
			}
			if !inOpen {
				continue
			}
			if m := QueueItemRe.FindStringSubmatch(line); len(m) >= 3 && m[1] == "" {
				n, err := s.takeNumberLocked(lines, nil)
				if err != nil {
					return err
				}
				s.claimReusedNumberLocked(n, lines, nil)
				lines[i] = fmt.Sprintf("- #%d %s", n, strings.TrimSpace(m[2]))
				assigned = append(assigned, lines[i])
			}
		}
		return atomicWriteText(s.QueuePath(), strings.Join(lines, "\n")+"\n")
	})
	return assigned, err
}

// ---------- Notices API ----------

func (s *Store) ensureNoticeLines(zh bool) []string {
	var lines []string
	if b, err := os.ReadFile(s.NoticesPath()); err == nil {
		lines = SplitLines(string(b))
	} else {
		if zh {
			lines = SplitLines(NoticeIntroZh)
		} else {
			lines = SplitLines(NoticeIntroEn)
		}
	}
	fileZh := zh
	hasHeads := false
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			if !hasHeads {
				fileZh = false
				hasHeads = true
			}
			if CjkRe.MatchString(line) {
				fileZh = true
				break
			}
		}
	}
	idx := 1
	if fileZh {
		idx = 0
	}
	for _, key := range NoticeSectionOrder {
		found := false
		for _, line := range lines {
			if strings.HasPrefix(line, "## ") && NoticeSectionOf(line) == key {
				found = true
				break
			}
		}
		if !found {
			lines = append(lines, "", "## "+NoticeSections[key][idx])
		}
	}
	return lines
}

// LoadNotices loads notices.md into NoticeSnapshot.
func (s *Store) LoadNotices() (NoticeSnapshot, error) {
	res := NoticeSnapshot{
		Open: []NoticeItem{},
		Done: []NoticeItem{},
	}
	b, err := os.ReadFile(s.NoticesPath())
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return res, err
	}
	section := ""
	for _, rawLine := range SplitLines(string(b)) {
		clean := LineNumberRe.ReplaceAllString(rawLine, "")
		if strings.HasPrefix(clean, "## ") {
			section = NoticeSectionOf(clean)
			continue
		}
		if section == "" {
			continue
		}
		item := ParseNoticeLine(clean, section)
		if item == nil {
			continue
		}
		if section == "open" {
			res.Open = append(res.Open, *item)
		} else if section == "done" {
			res.Done = append(res.Done, *item)
		}
	}
	return res, nil
}

// AddNotice adds an open to-do item to notices.md sharing the queue number sequence.
func (s *Store) AddNotice(text, worker string) (NoticeItem, error) {
	cleanText := strings.TrimSpace(strings.Join(SplitLines(text), " "))
	if cleanText == "" {
		return NoticeItem{}, &ValueError{Msg: "notice text must not be empty"}
	}
	var result NoticeItem
	err := s.withLock(func() error {
		zh := s.isZh()
		lines := s.ensureNoticeLines(zh)
		num, err := s.takeNumberLocked(nil, lines)
		if err != nil {
			return err
		}
		s.claimReusedNumberLocked(num, nil, lines)

		body := cleanText
		if w := strings.Trim(strings.TrimSpace(worker), "[]"); w != "" && !WorkerTagRe.MatchString(body) {
			body = fmt.Sprintf("[%s] %s", w, body)
		}
		itemLine := fmt.Sprintf("- #%d %s", num, body)
		lines = sectionAppend(lines, "open", itemLine, NoticeSectionOf, "done")
		lines = collapseBlankLines(lines)
		if err := atomicWriteText(s.NoticesPath(), strings.Join(lines, "\n")+"\n"); err != nil {
			return err
		}
		parsed := ParseNoticeLine(itemLine, "open")
		if parsed == nil {
			return errors.New("internal: failed to parse added notice")
		}
		parsed.Section = "open"
		result = *parsed
		return nil
	})
	return result, err
}

// CompleteNotice moves open notice #num to done (newest first, dated after [worker]).
func (s *Store) CompleteNotice(num int, today string) (NoticeItem, error) {
	targetNum := strconv.Itoa(num)
	var result NoticeItem
	err := s.withLock(func() error {
		if _, err := os.Stat(s.NoticesPath()); err != nil {
			if os.IsNotExist(err) {
				return &KeyError{Msg: fmt.Sprintf("notice #%s not found (notices.md does not exist)", targetNum)}
			}
			return err
		}
		zh := s.isZh()
		lines := s.ensureNoticeLines(zh)
		var openFound, doneFound []int
		sec := ""
		for i, line := range lines {
			clean := LineNumberRe.ReplaceAllString(line, "")
			if strings.HasPrefix(clean, "## ") {
				sec = NoticeSectionOf(clean)
				continue
			}
			if m := QueueItemRe.FindStringSubmatch(clean); len(m) >= 2 && m[1] == targetNum {
				if sec == "open" {
					openFound = append(openFound, i)
				} else {
					doneFound = append(doneFound, i)
				}
			}
		}
		if len(openFound) == 0 {
			if len(doneFound) > 0 {
				return &ValueError{Msg: fmt.Sprintf("notice #%s is already done", targetNum)}
			}
			return &KeyError{Msg: fmt.Sprintf("notice #%s not found in %s", targetNum, s.NoticesPath())}
		}

		idx := openFound[0]
		cleanSrc := LineNumberRe.ReplaceAllString(lines[idx], "")
		mSrc := QueueItemRe.FindStringSubmatch(cleanSrc)
		body := strings.TrimSpace(mSrc[2])
		lines = append(lines[:idx], lines[idx+1:]...)

		fallback := ""
		if rec := s.readMeta()[targetNum]; rec != nil {
			if added, ok := rec["added"].(string); ok {
				fallback = added
			}
		}
		RetireClosedLines(lines, num, NoticeSectionOf, "done", fallback)

		dateStr := today
		if dateStr == "" {
			dateStr = time.Now().Format("2006-01-02")
		}
		atTag := 0
		if loc := WorkerTagRe.FindStringIndex(body); loc != nil {
			atTag = loc[1]
		}
		datedBody := body[:atTag] + dateStr + " " + body[atTag:]
		doneLine := fmt.Sprintf("- #%s %s", targetNum, datedBody)

		lines = sectionAppend(lines, "done", doneLine, NoticeSectionOf, "done")
		lines = collapseBlankLines(lines)
		if err := atomicWriteText(s.NoticesPath(), strings.Join(lines, "\n")+"\n"); err != nil {
			return err
		}
		parsed := ParseNoticeLine(doneLine, "done")
		if parsed == nil {
			return errors.New("internal: failed to parse completed notice")
		}
		parsed.Section = "done"
		result = *parsed
		return nil
	})
	return result, err
}

// Show finds item #raw (supporting N or N@YYYY-MM-DD / N@old) across queue.md and notices.md.
func (s *Store) Show(rawNum string) (string, error) {
	raw := strings.TrimPrefix(strings.TrimSpace(rawNum), "#")
	zh := s.isZh()
	type source struct {
		path      string
		sectionOf func(string) string
		labelOf   func(string, bool) string
		kind      string
		isQueue   bool
	}
	sources := []source{
		{s.QueuePath(), QueueSectionOf, SectionLabel, trStr(zh, "决策队列", "decision queue"), true},
		{s.NoticesPath(), NoticeSectionOf, NoticeSectionLabel, trStr(zh, "待办事项", "to-dos"), false},
	}

	if strings.Contains(raw, "@") {
		var hits []string
		for _, src := range sources {
			b, err := os.ReadFile(src.path)
			if err != nil {
				continue
			}
			lines := SplitLines(string(b))
			if src.isQueue {
				lines, _ = RepairQueueLines(lines, zh)
			}
			section := ""
			for _, line := range lines {
				clean := LineNumberRe.ReplaceAllString(line, "")
				if strings.HasPrefix(clean, "## ") {
					section = src.sectionOf(clean)
					continue
				}
				if rm := RetiredItemRe.FindStringSubmatch(clean); len(rm) >= 4 && rm[1]+"@"+rm[2] == raw {
					where := "?"
					if section != "" {
						where = src.labelOf(section, zh)
					}
					hits = append(hits, fmt.Sprintf("#%s（%s · %s）\n%s", raw, src.kind, where, strings.TrimSpace(rm[3])))
				}
			}
		}
		if len(hits) > 0 {
			return strings.Join(hits, "\n\n"), nil
		}
		return "", &KeyError{Msg: trStr(zh, fmt.Sprintf("没有 #%s：queue.md 和 notices.md 里都找不到", raw), fmt.Sprintf("no #%s in queue.md or notices.md", raw))}
	}

	var openHits, doneHits, retiredHits []string
	for _, src := range sources {
		b, err := os.ReadFile(src.path)
		if err != nil {
			continue
		}
		lines := SplitLines(string(b))
		if src.isQueue {
			lines, _ = RepairQueueLines(lines, zh)
		}
		section := ""
		for _, line := range lines {
			clean := LineNumberRe.ReplaceAllString(line, "")
			if strings.HasPrefix(clean, "## ") {
				section = src.sectionOf(clean)
				continue
			}
			if m := QueueItemRe.FindStringSubmatch(clean); len(m) >= 3 && m[1] == raw {
				where := "?"
				if section != "" {
					where = src.labelOf(section, zh)
				}
				entry := fmt.Sprintf("#%s（%s · %s）\n%s", raw, src.kind, where, strings.TrimSpace(m[2]))
				if section == "done" {
					doneHits = append(doneHits, entry)
				} else {
					openHits = append(openHits, entry)
				}
				continue
			}
			if rm := RetiredItemRe.FindStringSubmatch(clean); len(rm) >= 4 && rm[1] == raw {
				where := "?"
				if section != "" {
					where = src.labelOf(section, zh)
				}
				retiredHits = append(retiredHits, fmt.Sprintf("#%s@%s（%s · %s）\n%s", rm[1], rm[2], src.kind, where, strings.TrimSpace(rm[3])))
			}
		}
	}
	if len(openHits) > 0 {
		return openHits[0], nil
	}
	if len(doneHits) > 0 {
		return doneHits[0], nil
	}
	if len(retiredHits) > 0 {
		return strings.Join(retiredHits, "\n\n"), nil
	}
	return "", &KeyError{Msg: trStr(zh, fmt.Sprintf("没有 #%s：queue.md 和 notices.md 里都找不到", raw), fmt.Sprintf("no #%s in queue.md or notices.md", raw))}
}

// ItemAgeDays returns how many days ago an item was added (or asked), or -1 if unknown.
func (s *Store) ItemAgeDays(num *int, section string, askedAt *string) int {
	dateStr := ""
	if section == "doing" && askedAt != nil && *askedAt != "" {
		dateStr = *askedAt
	}
	if dateStr == "" && num != nil {
		meta := s.readMeta()
		if rec := meta[strconv.Itoa(*num)]; rec != nil {
			if section == "todo" {
				if ta, ok := rec["todo_at"].(string); ok && len(ta) >= 10 {
					dateStr = ta[:10]
				}
			}
			if dateStr == "" {
				if ad, ok := rec["added"].(string); ok && len(ad) >= 10 {
					dateStr = ad[:10]
				}
			}
		}
	}
	if dateStr == "" {
		return -1
	}
	t, err := time.Parse("2006-01-02", dateStr)
	if err != nil {
		return -1
	}
	today, _ := time.Parse("2006-01-02", time.Now().Format("2006-01-02"))
	days := int(today.Sub(t).Hours() / 24)
	if days < 0 {
		return 0
	}
	return days
}

func trStr(zh bool, z, e string) string {
	if zh {
		return z
	}
	return e
}

func atomicWriteText(path, content string) error {
	return util.AtomicWriteFile(path, []byte(content), 0o644, 0o755)
}
