package secretary

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/usage"
)

// ANSI SGR style constants used by dashboard pane rendering.
const (
	StylePlain   = ""
	StyleBold    = "1"
	StyleDim     = "2"
	StyleRev     = "7"
	StyleBoldRev = "1;7"
	StyleRed     = "31"
	StyleGreen   = "32"
	StyleYellow  = "33"
	StyleCyan    = "36"
)

// DashSeg is a single styled text segment in a dashboard line.
type DashSeg struct {
	Style string
	Text  string
}

// DashBlock represents one foldable or fixed block in a dashboard pane body.
type DashBlock struct {
	Key      string
	Folded   [][]DashSeg
	Unfolded [][]DashSeg
	JumpTo   string // optional worker name to jump to when unfolded content is clicked
}

// DashRenderOptions controls rendering of a single dashboard pane frame.
type DashRenderOptions struct {
	Width     int
	Height    int
	NoColor   bool
	Top       int
	Opened    map[string]bool
	Now       time.Time
	SpendLine string          // optional precomputed footer line for status pane
	AliveWins map[string]bool // optional precomputed alive tmux windows for status pane
}

// DashViewResult holds the laid-out rows and hit-test metadata for one dashboard pane frame.
type DashViewResult struct {
	Lines  [][]DashSeg
	Top    int
	RowMap []int       // body line index for each shown row (-1 for title/hint/pad/footer)
	Keys   []string    // block key per body line
	Blocks []DashBlock // underlying blocks
	Frame  string      // ANSI-formatted frame ready to write after "\x1b[H"
}

// DashInputAction represents decoded keyboard/mouse input from a dashboard pane terminal.
type DashInputAction struct {
	Scroll     int
	Clicks     []int // 0-based row indices clicked
	ToggleAll  bool
	Quit       bool
}

var (
	closingPunct = map[rune]bool{
		'，': true, '。': true, '、': true, '；': true, '：': true, '？': true, '！': true,
		'）': true, '」': true, '』': true, '》': true, '】': true,
		',': true, '.': true, ';': true, ':': true, '?': true, '!': true,
		')': true, ']': true, '}': true, '…': true,
	}
	openingPunct = map[rune]bool{
		'（': true, '「': true, '『': true, '《': true, '【': true,
		'(': true, '[': true, '{': true,
	}
	wrapTokenRe = regexp.MustCompile(`[!-~]+|\s+|.`)
	sgrMouseRe  = regexp.MustCompile(`\x1b\[<(\d+);\d+;(\d+)([Mm])|\x1b\[[0-9;]*[~A-Za-z]|\x1bO.|.`)
)

// RuneWidth returns the terminal display column width of a rune (0, 1, or 2).
func RuneWidth(r rune) int {
	if r == 0 || r < 0x20 || (r >= 0x7f && r < 0xa0) {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if isWideRune(r) {
		return 2
	}
	return 1
}

func isWideRune(r rune) bool {
	return (r >= 0x1100 && r <= 0x115F) || // Hangul Jamo
		r == 0x2329 || r == 0x232A ||
		(r >= 0x2E80 && r <= 0x303E) || // CJK Radicals, Ideographic Symbols & Punctuation
		(r >= 0x3040 && r <= 0x33FF) || // Hiragana, Katakana, Bopomofo, CJK Compat
		(r >= 0x3400 && r <= 0x4DBF) || // CJK Unified Ideographs Extension A
		(r >= 0x4E00 && r <= 0xA4CF) || // CJK Unified Ideographs, Yi
		(r >= 0xA960 && r <= 0xA97F) || // Hangul Jamo Extended-A
		(r >= 0xAC00 && r <= 0xD7A3) || // Hangul Syllables
		(r >= 0xF900 && r <= 0xFAFF) || // CJK Compatibility Ideographs
		(r >= 0xFE10 && r <= 0xFE19) || // Vertical Forms
		(r >= 0xFE30 && r <= 0xFE6F) || // CJK Compatibility Forms
		(r >= 0xFF01 && r <= 0xFF60) || // Fullwidth Forms
		(r >= 0xFFE0 && r <= 0xFFE6) || // Fullwidth Currency/Symbols
		(r >= 0x1F300 && r <= 0x1FAFF) || // Emoji & Pictographs
		(r >= 0x20000 && r <= 0x3FFFD) // CJK Extension B-G
}

// DisplayWidth returns the terminal column width of s.
func DisplayWidth(s string) int {
	w := 0
	for _, r := range s {
		w += RuneWidth(r)
	}
	return w
}

// CutToWidth returns the longest prefix of s whose display width is <= cols.
func CutToWidth(s string, cols int) string {
	if cols <= 0 {
		return ""
	}
	used := 0
	for i, r := range s {
		rw := RuneWidth(r)
		if used+rw > cols {
			return s[:i]
		}
		used += rw
	}
	return s
}

// SegsWidth returns the total display column width of a line of segments.
func SegsWidth(segs []DashSeg) int {
	w := 0
	for _, seg := range segs {
		w += DisplayWidth(seg.Text)
	}
	return w
}

// PaintLine renders styled segments to a string with SGR escape sequences (or plain if noColor).
func PaintLine(segs []DashSeg, noColor bool) string {
	var b strings.Builder
	for _, seg := range segs {
		if seg.Text == "" {
			continue
		}
		if noColor || seg.Style == "" {
			b.WriteString(seg.Text)
		} else {
			b.WriteString("\x1b[")
			b.WriteString(seg.Style)
			b.WriteString("m")
			b.WriteString(seg.Text)
			b.WriteString("\x1b[0m")
		}
	}
	return b.String()
}

// FitLine truncates segs to at most cols display columns, appending "…" if truncated.
func FitLine(segs []DashSeg, cols int) []DashSeg {
	if cols <= 0 {
		return nil
	}
	out := make([]DashSeg, 0, len(segs))
	used := 0
	for _, seg := range segs {
		if seg.Text == "" {
			continue
		}
		w := DisplayWidth(seg.Text)
		if used+w <= cols {
			out = append(out, seg)
			used += w
			continue
		}
		rem := cols - used
		if rem > 0 {
			if rem == 1 {
				out = append(out, DashSeg{Style: seg.Style, Text: "…"})
			} else {
				out = append(out, DashSeg{Style: seg.Style, Text: CutToWidth(seg.Text, rem-1) + "…"})
			}
		}
		break
	}
	return out
}

// WrapSegs wraps styled segments into lines of display width `first` (line 0) then `rest` (subsequent lines).
// It breaks at whitespace and between CJK characters without splitting Latin words unless a single word
// exceeds the line width, and keeps opening/closing punctuation attached.
func WrapSegs(segs []DashSeg, first, rest int) [][]DashSeg {
	if first < 1 {
		first = 1
	}
	if rest < 1 {
		rest = first
	}
	type tok struct {
		style string
		text  string
		space bool
	}
	var toks []tok
	for _, seg := range segs {
		if seg.Text == "" {
			continue
		}
		matches := wrapTokenRe.FindAllString(seg.Text, -1)
		for _, m := range matches {
			isSp := strings.TrimSpace(m) == ""
			if len(toks) > 0 && !isSp {
				prev := &toks[len(toks)-1]
				if prev.style == seg.Style && !prev.space {
					firstR := []rune(m)[0]
					prevRunes := []rune(prev.text)
					lastPrevR := prevRunes[len(prevRunes)-1]
					if closingPunct[firstR] || openingPunct[lastPrevR] {
						prev.text += m
						continue
					}
				}
			}
			toks = append(toks, tok{style: seg.Style, text: m, space: isSp})
		}
	}

	lines := [][]DashSeg{{}}
	used := 0
	room := first

	for _, t := range toks {
		if t.space {
			if used > 0 && used+1 < room {
				lines[len(lines)-1] = append(lines[len(lines)-1], DashSeg{Style: t.style, Text: " "})
				used++
			} else if used > 0 {
				lines = append(lines, nil)
				used = 0
				room = rest
			}
			continue
		}
		tw := DisplayWidth(t.text)
		if used > 0 && used+tw > room {
			// Trim trailing space on current line before breaking.
			cur := lines[len(lines)-1]
			for len(cur) > 0 && cur[len(cur)-1].Text == " " {
				cur = cur[:len(cur)-1]
			}
			lines[len(lines)-1] = cur
			lines = append(lines, nil)
			used = 0
			room = rest
		}
		rem := t.text
		for DisplayWidth(rem) > room {
			head := CutToWidth(rem, room)
			if head == "" {
				// Single wide char in 1-col room: take one rune to guarantee progress.
				rr := []rune(rem)
				head = string(rr[0])
			}
			lines[len(lines)-1] = append(lines[len(lines)-1], DashSeg{Style: t.style, Text: head})
			lines = append(lines, nil)
			rem = rem[len(head):]
			used = 0
			room = rest
		}
		if rem != "" {
			lines[len(lines)-1] = append(lines[len(lines)-1], DashSeg{Style: t.style, Text: rem})
			used += DisplayWidth(rem)
		}
	}
	return lines
}

// TitleBar creates a full-width reverse-bold title bar with left and right text.
func TitleBar(left, right string, cols int) []DashSeg {
	if cols < 1 {
		cols = 1
	}
	lw := DisplayWidth(left)
	rw := DisplayWidth(right)
	gap := cols - lw - rw
	var text string
	if gap >= 2 {
		text = left + strings.Repeat(" ", gap) + right
	} else if lw <= cols {
		text = left
	} else {
		text = CutToWidth(" "+strings.TrimSpace(right), cols)
	}
	pad := cols - DisplayWidth(text)
	if pad < 0 {
		pad = 0
	}
	return []DashSeg{{Style: StyleBoldRev, Text: text + strings.Repeat(" ", pad)}}
}

// SectionRule creates a bold heading followed by a dim horizontal rule filling cols.
func SectionRule(label string, cols int) []DashSeg {
	rem := cols - DisplayWidth(label) - 1
	if rem < 0 {
		rem = 0
	}
	return []DashSeg{
		{Style: StyleBold, Text: label},
		{Style: StyleDim, Text: " " + strings.Repeat("─", rem)},
	}
}

func fixedBlock(lines ...[]DashSeg) DashBlock {
	return DashBlock{Folded: lines, Unfolded: lines}
}

func foldableBlock(key string, full [][]DashSeg, short []DashSeg) DashBlock {
	if len(full) <= 1 {
		return DashBlock{Key: key, Folded: full, Unfolded: full}
	}
	return DashBlock{Key: key, Folded: [][]DashSeg{short}, Unfolded: full}
}

func padRightWidth(s string, target int) string {
	w := DisplayWidth(s)
	if w >= target {
		return s
	}
	return s + strings.Repeat(" ", target-w)
}

func padLeftWidth(s string, target int) string {
	w := DisplayWidth(s)
	if w >= target {
		return s
	}
	return strings.Repeat(" ", target-w) + s
}

func formatAgeShort(iso string, now time.Time) string {
	if strings.TrimSpace(iso) == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		t, err = time.Parse("2006-01-02T15:04:05", iso)
		if err != nil {
			return ""
		}
	}
	secs := int64(now.Sub(t).Seconds())
	if secs < 0 {
		secs = 0
	}
	switch {
	case secs < 3600:
		return fmt.Sprintf("%dm", secs/60)
	case secs < 86400:
		return fmt.Sprintf("%dh", secs/3600)
	default:
		return fmt.Sprintf("%dd", secs/86400)
	}
}

func priorityStyle(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "高", "high":
		return StyleRed
	case "中", "medium", "med":
		return StyleYellow
	case "低", "low":
		return StyleDim
	default:
		return ""
	}
}

// SpendTodayLine computes a compact one-line summary of today's spend across managed sessions,
// reusing the Controller's persistent usage.Collector cache so stale or unchanged files are not rescanned.
func (c *Controller) SpendTodayLine(now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	cfg := c.cfg()
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	customPrices := usage.CustomPricesFromRaw(cfg.Raw)
	sessions := usage.ManagedOwnerSessionsSince(c.Home, cfg.SecretaryName, cfg.SecretaryAgent, &startOfDay)
	collector := c.UsageCollector()
	byOwner := collector.CollectUsageByOwner(usage.OwnerUsageOptions{
		Home:         c.Home,
		Sessions:     sessions,
		Since:        &startOfDay,
		CustomPrices: customPrices,
	})
	var totalUSD float64
	var totalTok int64
	for _, per := range byOwner {
		for msKey, parts := range per {
			model, speed, _ := strings.Cut(msKey, "|")
			if speed == "" {
				speed = "standard"
			}
			if usd, ok := usage.CostOf(parts, model, speed, customPrices); ok {
				totalUSD += usd
			}
			totalTok += parts[0] + parts[1] + parts[2] + parts[3] + parts[4]
		}
	}
	if totalTok == 0 && totalUSD == 0 {
		return ""
	}
	if cfg.IsZh() {
		return fmt.Sprintf(" 今日花费 %s · %s tok", hooks.Money(totalUSD), hooks.ShortCount(totalTok))
	}
	return fmt.Sprintf(" Today %s · %s tok", hooks.Money(totalUSD), hooks.ShortCount(totalTok))
}

// buildNoticesPane builds the title bar and blocks for Pane 1 ("notices" / 待办事项).
func (c *Controller) buildNoticesPane(cols int) ([]DashSeg, []DashBlock) {
	cfg := c.cfg()
	snap, err := queue.NewStore(c.Home).LoadNotices()
	var items []queue.NoticeItem
	if err == nil {
		items = snap.Open
	}
	title := TitleBar(
		cfg.Tr(" 待办事项", " To do"),
		cfg.Tr(fmt.Sprintf("%d 件 ", len(items)), fmt.Sprintf("%d ", len(items))),
		cols,
	)
	if len(items) == 0 {
		return title, []DashBlock{fixedBlock([]DashSeg{{Style: StyleDim, Text: cfg.Tr(" 没有要你去做的事。", " Nothing for you to do.")}})}
	}
	numW := 1
	for _, it := range items {
		s := "·"
		if it.Num != nil {
			s = fmt.Sprintf("#%d", *it.Num)
		}
		if len(s) > numW {
			numW = len(s)
		}
	}
	blocks := make([]DashBlock, 0, len(items))
	for i, it := range items {
		numStr := "·"
		if it.Num != nil {
			numStr = fmt.Sprintf("#%d", *it.Num)
		}
		head := []DashSeg{
			{Style: StyleBold, Text: padLeftWidth(numStr, numW)},
			{Text: " "},
		}
		var body []DashSeg
		if it.Worker != nil && strings.TrimSpace(*it.Worker) != "" {
			body = append(body, DashSeg{Style: StyleCyan, Text: strings.TrimSpace(*it.Worker)}, DashSeg{Text: " "})
		}
		clean := strings.Join(strings.Fields(it.Text), " ")
		body = append(body, DashSeg{Text: clean})

		wrapped := WrapSegs(body, maxInt(1, cols-numW-1), maxInt(1, cols-numW-1))
		full := make([][]DashSeg, 0, len(wrapped))
		indent := strings.Repeat(" ", numW+1)
		for li, wl := range wrapped {
			if li == 0 {
				line := make([]DashSeg, 0, len(head)+len(wl))
				line = append(line, head...)
				line = append(line, wl...)
				full = append(full, line)
			} else {
				line := make([]DashSeg, 0, 1+len(wl))
				line = append(line, DashSeg{Text: indent})
				line = append(line, wl...)
				full = append(full, line)
			}
		}
		shortLine := make([]DashSeg, 0, len(head)+len(body))
		shortLine = append(shortLine, head...)
		shortLine = append(shortLine, body...)
		key := fmt.Sprintf("n:%d:%s", i, numStr)
		blocks = append(blocks, foldableBlock(key, full, FitLine(shortLine, cols)))
	}
	return title, blocks
}

// buildQueuePane builds the title bar and blocks for Pane 2 ("queue" / 决策队列).
func (c *Controller) buildQueuePane(cols int) ([]DashSeg, []DashBlock) {
	cfg := c.cfg()
	zh := cfg.IsZh()
	snap, err := queue.NewStore(c.Home).LoadQueue()
	var ask, asked, later, ideas []queue.QueueItem
	if err == nil {
		ask = snap.Todo
		asked = snap.Doing
		later = snap.Later
		ideas = snap.Ideas
	}
	todoLbl := queue.SectionLabel("todo", zh)
	doingLbl := queue.SectionLabel("doing", zh)
	title := TitleBar(
		cfg.Tr(" 决策队列", " Decisions"),
		fmt.Sprintf("%s %d  %s %d ", todoLbl, len(ask), doingLbl, len(asked)),
		cols,
	)

	var blocks []DashBlock
	if len(ask) == 0 && len(asked) == 0 {
		blocks = append(blocks, fixedBlock([]DashSeg{{Style: StyleDim, Text: cfg.Tr(" 没有要你定的事。", " Nothing for you to decide.")}}))
	} else {
		numW := 1
		for _, it := range append(append([]queue.QueueItem(nil), ask...), asked...) {
			s := "·"
			if it.Num != nil {
				s = fmt.Sprintf("#%d", *it.Num)
			}
			if len(s) > numW {
				numW = len(s)
			}
		}
		groups := []struct {
			sec   string
			label string
			items []queue.QueueItem
		}{
			{"todo", todoLbl, ask},
			{"doing", doingLbl, asked},
		}
		for _, g := range groups {
			if len(g.items) == 0 {
				continue
			}
			if len(blocks) > 0 {
				blocks = append(blocks, fixedBlock(nil))
			}
			blocks = append(blocks, fixedBlock(SectionRule(fmt.Sprintf("%s %d", g.label, len(g.items)), cols)))
			for i, it := range g.items {
				numStr := "·"
				if it.Num != nil {
					numStr = fmt.Sprintf("#%d", *it.Num)
				}
				numStyle := StyleBold
				if g.sec == "doing" {
					numStyle = StyleBold + ";" + StyleDim
				} else if it.Priority != nil {
					if ps := priorityStyle(*it.Priority); ps != "" {
						numStyle = StyleBold + ";" + ps
					}
				}
				head := []DashSeg{
					{Style: numStyle, Text: padLeftWidth(numStr, numW)},
					{Text: " "},
				}
				var body []DashSeg
				if it.Worker != nil && strings.TrimSpace(*it.Worker) != "" {
					body = append(body, DashSeg{Style: StyleCyan, Text: strings.TrimSpace(*it.Worker)}, DashSeg{Text: " "})
				}
				clean := strings.Join(strings.Fields(it.Text), " ")
				body = append(body, DashSeg{Text: clean})
				if g.sec == "doing" && it.AskedAt != nil && *it.AskedAt != "" {
					body = append(body, DashSeg{Style: StyleDim, Text: cfg.Tr("（"+*it.AskedAt+"）", " ("+*it.AskedAt+")")})
				} else if g.sec == "todo" && it.Priority != nil && *it.Priority != "" {
					body = append(body, DashSeg{Style: StyleDim, Text: cfg.Tr("（"+*it.Priority+"）", " ("+*it.Priority+")")})
				}

				wrapped := WrapSegs(body, maxInt(1, cols-numW-1), maxInt(1, cols-numW-1))
				full := make([][]DashSeg, 0, len(wrapped))
				indent := strings.Repeat(" ", numW+1)
				for li, wl := range wrapped {
					if li == 0 {
						line := make([]DashSeg, 0, len(head)+len(wl))
						line = append(line, head...)
						line = append(line, wl...)
						full = append(full, line)
					} else {
						line := make([]DashSeg, 0, 1+len(wl))
						line = append(line, DashSeg{Text: indent})
						line = append(line, wl...)
						full = append(full, line)
					}
				}
				shortLine := make([]DashSeg, 0, len(head)+len(body))
				shortLine = append(shortLine, head...)
				shortLine = append(shortLine, body...)
				key := fmt.Sprintf("q:%s:%d:%s", g.sec, i, numStr)
				blocks = append(blocks, foldableBlock(key, full, FitLine(shortLine, cols)))
			}
		}
	}

	// Passive groups (backlog / ideas) shown compactly at the bottom if non-empty.
	passive := []struct {
		sec   string
		items []queue.QueueItem
	}{
		{"backlog", later},
		{"ideas", ideas},
	}
	for _, pg := range passive {
		if len(pg.items) == 0 {
			continue
		}
		lbl := fmt.Sprintf("%s (%d)", queue.SectionLabel(pg.sec, zh), len(pg.items))
		folded := FitLine(SectionRule("▸ "+lbl, cols), cols)
		full := [][]DashSeg{FitLine(SectionRule("▾ "+lbl, cols), cols)}
		for _, it := range pg.items {
			prefix := "· "
			if it.Num != nil {
				prefix = fmt.Sprintf("#%d ", *it.Num)
			}
			if it.Worker != nil && strings.TrimSpace(*it.Worker) != "" {
				prefix += "[" + strings.TrimSpace(*it.Worker) + "] "
			}
			clean := strings.Join(strings.Fields(it.Text), " ")
			segs := []DashSeg{{Style: StyleDim, Text: prefix + clean}}
			for _, wl := range WrapSegs(segs, cols, maxInt(1, cols-2)) {
				full = append(full, wl)
			}
		}
		blocks = append(blocks, DashBlock{
			Key:      "qgroup:" + pg.sec,
			Folded:   [][]DashSeg{folded},
			Unfolded: full,
		})
	}
	return title, blocks
}

type statusLook struct {
	group int
	mark  string
	zh    string
	en    string
	color string
}

var workerStatusLooks = map[string]statusLook{
	"NEED_DECISION":      {0, "!", "要你拍板", "needs call", StyleYellow},
	"BLOCKED":            {0, "!", "卡住了", "blocked", StyleYellow},
	"WAITING_PERMISSION": {0, "!", "等你批权限", "permission", StyleYellow},
	"API_ERROR":          {1, "✗", "API 出错", "API error", StyleRed},
	"FAILED":             {1, "✗", "失败了", "failed", StyleRed},
	"STARTING":           {2, "▸", "启动中", "starting", StyleCyan},
	"PROGRESS":           {2, "▸", "进行中", "working", StyleGreen},
	"WAITING":            {2, "◌", "等待中", "waiting", StyleCyan},
	"DONE":               {3, "✓", "做完了", "done", StyleDim},
}

// buildStatusPane builds the title bar, worker blocks, and optional today-spend footer for Pane 3 ("status").
func (c *Controller) buildStatusPane(cols int, opts DashRenderOptions) ([]DashSeg, []DashBlock, [][]DashSeg) {
	cfg := c.cfg()
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	reg, _ := registry.New(c.Home).Read()
	focus := ""
	var workers map[string]registry.Worker
	if reg != nil {
		focus = reg.Focus
		workers = reg.Workers
	}

	type row struct {
		group   int
		ts      int64
		name    string
		mark    string
		word    string
		color   string
		summary string
		age     string
		model   string
		alive   bool
	}
	var rows []row
	var shelved []string
	var counts [4]int

	for name, w := range workers {
		st := w.String("status")
		if st == "SHELVED" {
			shelved = append(shelved, name)
			continue
		}
		if st == "" {
			st = "STARTING"
		}
		if st == "STARTING" && fileExists(filepath.Join(c.Home, "workers", name, "busy")) {
			st = "PROGRESS"
		}
		look, ok := workerStatusLooks[st]
		if !ok {
			look = statusLook{2, "▸", st, st, ""}
		}
		word := cfg.Tr(look.zh, look.en)
		color := look.color
		if w.String("mode") == "discuss" && look.group == 2 {
			word = cfg.Tr("讨论中", "discussing")
			color = StyleCyan
		}
		var isAlive bool
		if w.String("host") != "" {
			lw := w.String("local_window")
			// For remote workers, only check local_window against local AliveWins when present;
			// never match remote `window` (e.g. "@0") against local tmux window IDs.
			isAlive = opts.AliveWins == nil || lw == "" || opts.AliveWins[lw]
		} else {
			win := w.String("window")
			isAlive = opts.AliveWins == nil || (win != "" && opts.AliveWins[win])
		}
		if opts.AliveWins != nil && !isAlive && look.group < 3 && st != "FAILED" {
			word += cfg.Tr("·关", "·closed")
		}
		summary := w.String("last_summary")
		if look.group == 0 || st == "API_ERROR" {
			if pa := w.String("pending_ask"); pa != "" {
				summary = pa
			}
		}
		if summary == "" {
			summary = w.String("task")
		}
		summary = strings.Join(strings.Fields(summary), " ")
		if del := w.String("delegated_by"); del != "" {
			summary = cfg.Tr(fmt.Sprintf("为 %s：", del), fmt.Sprintf("for %s: ", del)) + summary
		}
		var ts int64
		lastAt := w.String("last_report_at")
		if t, err := time.Parse(time.RFC3339, lastAt); err == nil {
			ts = t.Unix()
		}
		counts[look.group]++
		rows = append(rows, row{
			group:   look.group,
			ts:      ts,
			name:    name,
			mark:    look.mark,
			word:    word,
			color:   color,
			summary: summary,
			age:     formatAgeShort(lastAt, now),
			model:   hooks.ShortModel(w.String("model")),
			alive:   isAlive,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].group != rows[j].group {
			return rows[i].group < rows[j].group
		}
		if rows[i].ts != rows[j].ts {
			return rows[i].ts > rows[j].ts
		}
		return rows[i].name < rows[j].name
	})
	sort.Strings(shelved)

	lbls := [5]string{"等你", "出错", "在做", "做完", "搁置"}
	if !cfg.IsZh() {
		lbls = [5]string{"you", "err", "run", "done", "shelved"}
	}
	var rightParts []string
	for g := 0; g < 4; g++ {
		if counts[g] > 0 {
			rightParts = append(rightParts, fmt.Sprintf("%s %d", lbls[g], counts[g]))
		}
	}
	if len(shelved) > 0 || len(rightParts) == 0 {
		rightParts = append(rightParts, fmt.Sprintf("%s %d", lbls[4], len(shelved)))
	}
	title := TitleBar(
		cfg.Tr(" 任务进展", " Workers"),
		strings.Join(rightParts, "  ")+" ",
		cols,
	)

	var blocks []DashBlock
	if len(rows) == 0 {
		blocks = append(blocks, fixedBlock([]DashSeg{{Style: StyleDim, Text: cfg.Tr(" 没有在跑的 worker。", " No workers running.")}}))
	} else {
		nameW, wordW, ageW, modelW := 0, 0, 0, 0
		for _, r := range rows {
			if w := DisplayWidth(r.name); w > nameW {
				nameW = w
			}
			if w := DisplayWidth(r.word); w > wordW {
				wordW = w
			}
			if w := DisplayWidth(r.age); w > ageW {
				ageW = w
			}
			if w := DisplayWidth(r.model); w > modelW {
				modelW = w
			}
		}
		if nameW > 18 {
			nameW = 18
		}
		for i, r := range rows {
			if i > 0 && r.group != rows[i-1].group {
				blocks = append(blocks, fixedBlock(nil))
			}
			markStyle := StyleBold
			if r.color != "" {
				markStyle = StyleBold + ";" + r.color
			}
			nameStyle := StyleBold
			if r.name == focus {
				nameStyle = StyleBold + ";4"
			}
			head := []DashSeg{
				{Style: markStyle, Text: r.mark},
				{Text: " "},
				{Style: nameStyle, Text: padRightWidth(CutToWidth(r.name, nameW), nameW)},
			}
			statusSeg := []DashSeg{
				{Text: "  "},
				{Style: r.color, Text: padRightWidth(r.word, wordW)},
			}
			var ageSeg, modelSeg []DashSeg
			if ageW > 0 {
				ageSeg = []DashSeg{{Text: " "}, {Style: StyleDim, Text: padLeftWidth(r.age, ageW)}}
			}
			if modelW > 0 {
				modelSeg = []DashSeg{{Text: " "}, {Style: StyleDim, Text: padRightWidth(r.model, modelW)}}
			}
			// Drop optional trailing model column if pane is too narrow to keep summary readable.
			right := append(append([]DashSeg(nil), statusSeg...), ageSeg...)
			if len(modelSeg) > 0 && cols-SegsWidth(head)-SegsWidth(right)-SegsWidth(modelSeg) >= 12 {
				right = append(right, modelSeg...)
			}
			room := cols - SegsWidth(head) - SegsWidth(right)
			var mid []DashSeg
			if room >= 8 && r.summary != "" {
				txt := CutToWidth(r.summary, room-3)
				if txt != r.summary {
					txt = CutToWidth(r.summary, room-4) + "…"
				}
				mid = []DashSeg{{Text: " "}, {Style: StyleDim, Text: "(" + txt + ")"}}
				if pad := room - SegsWidth(mid); pad > 0 {
					mid = append(mid, DashSeg{Text: strings.Repeat(" ", pad)})
				}
			} else if room > 0 {
				mid = []DashSeg{{Text: strings.Repeat(" ", room)}}
			}
			foldedLine := FitLine(append(append(head, mid...), right...), cols)

			full := [][]DashSeg{foldedLine}
			if r.summary != "" {
				for _, wl := range WrapSegs([]DashSeg{{Style: StyleDim, Text: r.summary}}, maxInt(1, cols-2), maxInt(1, cols-2)) {
					full = append(full, append([]DashSeg{{Text: "  "}}, wl...))
				}
			}
			if r.model != "" {
				full = append(full, []DashSeg{{Text: "  "}, {Style: StyleDim, Text: cfg.Tr("模型 ", "model ") + r.model}})
			}
			blocks = append(blocks, DashBlock{
				Key:      "s:" + r.name,
				Folded:   [][]DashSeg{foldedLine},
				Unfolded: full,
				JumpTo:   r.name,
			})
		}
	}

	if len(shelved) > 0 {
		if len(blocks) > 0 {
			blocks = append(blocks, fixedBlock(nil))
		}
		lbl := cfg.Tr(fmt.Sprintf("搁置 (%d)", len(shelved)), fmt.Sprintf("Shelved (%d)", len(shelved)))
		sep := cfg.Tr("、", ", ")
		short := FitLine([]DashSeg{
			{Style: StyleBold, Text: "▸ " + lbl},
			{Text: "  "},
			{Style: StyleDim, Text: strings.Join(shelved, sep)},
		}, cols)
		full := [][]DashSeg{FitLine(SectionRule("▾ "+lbl, cols), cols)}
		for _, name := range shelved {
			w := workers[name]
			sum := strings.Join(strings.Fields(w.String("note")), " ")
			if sum == "" {
				sum = strings.Join(strings.Fields(w.String("last_summary")), " ")
			}
			segs := []DashSeg{{Style: StyleBold, Text: name}}
			if sum != "" {
				segs = append(segs, DashSeg{Style: StyleDim, Text: "  " + sum})
			}
			for _, wl := range WrapSegs(segs, cols, maxInt(1, cols-2)) {
				full = append(full, wl)
			}
		}
		blocks = append(blocks, DashBlock{
			Key:      "sgroup:shelved",
			Folded:   [][]DashSeg{short},
			Unfolded: full,
		})
	}

	var footer [][]DashSeg
	if spend := strings.TrimSpace(opts.SpendLine); spend != "" {
		footer = [][]DashSeg{{{Style: StyleDim, Text: CutToWidth(" "+spend, cols)}}}
	}
	return title, blocks, footer
}

// buildRemindersPane builds the title bar and blocks for Pane 4 ("reminders" / 定时任务).
func (c *Controller) buildRemindersPane(cols int) ([]DashSeg, []DashBlock) {
	cfg := c.cfg()
	remStore := lifecycle.NewReminderStore(c.Home, nil)
	open, _ := remStore.ListOpen()
	sort.Slice(open, func(i, j int) bool { return open[i].Due < open[j].Due })

	title := TitleBar(
		cfg.Tr(" 定时任务", " Scheduled"),
		cfg.Tr(fmt.Sprintf("%d 个 ", len(open)), fmt.Sprintf("%d ", len(open))),
		cols,
	)
	if len(open) == 0 {
		return title, []DashBlock{fixedBlock([]DashSeg{{Style: StyleDim, Text: cfg.Tr(" 没有定时任务。", " Nothing scheduled.")}})}
	}
	blocks := make([]DashBlock, 0, len(open))
	for _, r := range open {
		segs := []DashSeg{
			{Style: StyleDim, Text: FormatReminderTime(r.Due)},
		}
		if r.Every != "" {
			segs = append(segs, DashSeg{Style: StyleDim, Text: " ↻" + r.Every})
		} else if r.Cron != "" {
			segs = append(segs, DashSeg{Style: StyleDim, Text: " ↻" + r.Cron})
		}
		segs = append(segs,
			DashSeg{Text: " "},
			DashSeg{Style: StyleCyan, Text: r.Target},
			DashSeg{Text: "  "},
			DashSeg{Text: strings.Join(strings.Fields(r.Text), " ")},
		)
		wrapped := WrapSegs(segs, cols, maxInt(1, cols-2))
		full := make([][]DashSeg, 0, len(wrapped))
		for li, wl := range wrapped {
			if li == 0 {
				full = append(full, wl)
			} else {
				full = append(full, append([]DashSeg{{Text: "  "}}, wl...))
			}
		}
		blocks = append(blocks, foldableBlock("r:"+r.ID, full, FitLine(segs, cols)))
	}
	return title, blocks
}

// RenderDashboardFrame renders one dashboard pane ("notices"|"queue"|"status"|"reminders")
// clamped strictly to opts.Width x opts.Height with zero line overflow and zero scrollback pollution.
func (c *Controller) RenderDashboardFrame(what string, opts DashRenderOptions) DashViewResult {
	cols := opts.Width
	if cols <= 0 {
		cols = 60
	}
	rows := opts.Height
	if rows <= 0 {
		rows = 12
	}

	var title []DashSeg
	var blocks []DashBlock
	var footer [][]DashSeg

	switch what {
	case "notices":
		title, blocks = c.buildNoticesPane(cols)
	case "queue":
		title, blocks = c.buildQueuePane(cols)
	case "reminders":
		title, blocks = c.buildRemindersPane(cols)
	default:
		title, blocks, footer = c.buildStatusPane(cols, opts)
	}

	return BuildDashView(title, blocks, footer, cols, rows, opts.Top, opts.Opened, opts.NoColor, c.cfg().IsZh())
}

// RenderWorkerSidebarFrame renders one worker's right-side live sidebar pane
// clamped strictly to opts.Width x opts.Height with zero line overflow and zero scrollback pollution.
func (c *Controller) RenderWorkerSidebarFrame(rawName string, opts DashRenderOptions) DashViewResult {
	cols := opts.Width
	if cols <= 0 {
		cols = 44
	}
	rows := opts.Height
	if rows <= 0 {
		rows = 24
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	cfg := c.cfg()
	regSt := registry.New(c.Home)
	name := regSt.Resolve(rawName)
	w, err := regSt.Lookup(name, true)
	if err != nil || w == nil {
		title := TitleBar(" "+name, cfg.Tr("未找到 ", "not found "), cols)
		blocks := []DashBlock{fixedBlock([]DashSeg{{Style: StyleDim, Text: cfg.Tr("  registry 中没有这个 worker", "  worker not in registry")}})}
		return BuildDashView(title, blocks, nil, cols, rows, opts.Top, opts.Opened, opts.NoColor, cfg.IsZh())
	}

	st := w.String("status")
	if st == "" {
		st = "STARTING"
	}
	busy := fileExists(filepath.Join(c.Home, "workers", name, "busy"))
	stText := st
	if look, ok := workerStatusLooks[st]; ok {
		stText = cfg.Tr(look.zh, look.en)
	}
	if w.String("mode") == "discuss" && st != "DONE" && st != "FAILED" {
		stText = cfg.Tr("讨论中", "discussing")
	} else if busy && (st == "STARTING" || st == "PROGRESS") {
		stText = cfg.Tr("运行中", "busy")
	} else if !busy && st == "PROGRESS" {
		stText = cfg.Tr("空闲", "idle")
	}

	title := TitleBar(" "+name, stText+" ", cols)

	var overview [][]DashSeg
	agentLbl := w.String("agent")
	if agentLbl == "" {
		agentLbl = "claude"
	}
	modelLbl := hooks.ShortModel(w.String("model"))
	if modelLbl == "" {
		modelLbl = "default"
	}
	agentLine := []DashSeg{
		{Style: StyleCyan, Text: " " + agentLbl},
		{Style: StyleDim, Text: " · " + modelLbl},
	}
	if host := w.String("host_alias"); host != "" {
		agentLine = append(agentLine, DashSeg{Style: StyleDim, Text: " · [" + host + "]"})
	} else if host := w.String("host"); host != "" {
		agentLine = append(agentLine, DashSeg{Style: StyleDim, Text: " · [" + host + "]"})
	}
	overview = append(overview, agentLine)

	if dir := w.String("dir"); dir != "" {
		dName := filepath.Base(dir)
		overview = append(overview, []DashSeg{
			{Style: StyleDim, Text: cfg.Tr(" 目录 ", " dir ")},
			{Text: dName},
		})
	}
	if started := formatAgeShort(w.String("started_at"), now); started != "" {
		overview = append(overview, []DashSeg{
			{Style: StyleDim, Text: cfg.Tr(" 耗时 ", " up ") + started},
		})
	}
	if pa := strings.Join(strings.Fields(w.String("pending_ask")), " "); pa != "" {
		overview = append(overview, WrapSegs([]DashSeg{{Style: StyleRed, Text: " ⚠ " + pa}}, cols, maxInt(1, cols-3))...)
	}
	if task := strings.Join(strings.Fields(w.String("task")), " "); task != "" {
		overview = append(overview, WrapSegs([]DashSeg{
			{Style: StyleDim, Text: cfg.Tr(" 任务: ", " task: ")},
			{Text: task},
		}, cols, maxInt(1, cols-2))...)
	}

	blocks := []DashBlock{fixedBlock(overview...)}

	if latest := strings.Join(strings.Fields(w.String("last_summary")), " "); latest != "" {
		latestLines := [][]DashSeg{nil, SectionRule(cfg.Tr("最新进展", "Latest"), cols)}
		for _, wl := range WrapSegs([]DashSeg{{Text: latest}}, maxInt(1, cols-1), maxInt(1, cols-1)) {
			latestLines = append(latestLines, append([]DashSeg{{Text: " "}}, wl...))
		}
		blocks = append(blocks, fixedBlock(latestLines...))
	}

	// Recent reports from $CURIA_HOME/reports/<name>.log (newest first, up to 5)
	if reports := readRecentWorkerReports(c.Home, name, 5); len(reports) > 0 {
		repLines := [][]DashSeg{nil, SectionRule(cfg.Tr("最近汇报", "Recent reports"), cols)}
		for _, rep := range reports {
			badgeStyle := StyleCyan
			switch rep.rtype {
			case "DONE":
				badgeStyle = StyleGreen
			case "FAILED", "BLOCKED":
				badgeStyle = StyleRed
			case "NEED_DECISION":
				badgeStyle = StyleYellow
			}
			segs := []DashSeg{
				{Style: StyleDim, Text: " "},
				{Style: badgeStyle, Text: rep.rtype},
				{Text: " " + rep.summary},
			}
			for li, wl := range WrapSegs(segs, cols, maxInt(1, cols-3)) {
				if li == 0 {
					repLines = append(repLines, wl)
				} else {
					repLines = append(repLines, append([]DashSeg{{Text: "   "}}, wl...))
				}
			}
		}
		blocks = append(blocks, fixedBlock(repLines...))
	}

	footer := [][]DashSeg{{{Style: StyleDim, Text: cfg.Tr(" ↑↓ 滚 · 点击回主窗", " ↑↓ scroll · click returns focus")}}}
	return BuildDashView(title, blocks, footer, cols, rows, opts.Top, opts.Opened, opts.NoColor, cfg.IsZh())
}

type sidebarReport struct {
	rtype   string
	summary string
}

func readRecentWorkerReports(home, name string, limit int) []sidebarReport {
	data, err := readFileLimited(filepath.Join(home, "reports", name+".log"), 64*1024)
	if err != nil || len(data) == 0 {
		return nil
	}
	var all []sidebarReport
	blocks := strings.Split(string(data), "\n---\n")
	for _, blk := range blocks {
		blk = strings.TrimSpace(blk)
		if blk == "" {
			continue
		}
		rtype := ""
		did := ""
		result := ""
		for _, line := range strings.Split(blk, "\n") {
			t := strings.TrimSpace(line)
			if strings.HasPrefix(t, "TYPE:") {
				rtype = strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(t, "TYPE:")))
			} else if strings.HasPrefix(t, "DID:") {
				did = strings.TrimSpace(strings.TrimPrefix(t, "DID:"))
			} else if strings.HasPrefix(t, "RESULT:") {
				result = strings.TrimSpace(strings.TrimPrefix(t, "RESULT:"))
			}
		}
		if rtype == "" {
			continue
		}
		sum := did
		if sum == "" {
			sum = result
		}
		sum = strings.Join(strings.Fields(sum), " ")
		all = append(all, sidebarReport{rtype: rtype, summary: sum})
	}
	// Reverse so newest is first, cap to limit.
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	if len(all) > limit {
		all = all[:limit]
	}
	return all
}

func readFileLimited(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := st.Size()
	if size > maxBytes {
		if _, err := f.Seek(size-maxBytes, 0); err != nil {
			return nil, err
		}
		size = maxBytes
	}
	buf := make([]byte, size)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		return nil, err
	}
	return buf[:n], nil
}

// BuildDashView lays out title + scrollable/foldable body + optional pinned footer into <= rows lines,
// each fitted strictly to <= cols display columns.
func BuildDashView(title []DashSeg, blocks []DashBlock, footer [][]DashSeg, cols, rows, top int, opened map[string]bool, noColor, zh bool) DashViewResult {
	if cols < 1 {
		cols = 1
	}
	if rows < 1 {
		rows = 1
	}
	var body [][]DashSeg
	var keys []string
	for _, blk := range blocks {
		src := blk.Folded
		if blk.Key != "" && opened != nil && opened[blk.Key] {
			src = blk.Unfolded
		}
		for _, ln := range src {
			body = append(body, ln)
			keys = append(keys, blk.Key)
		}
	}

	// Only pin footer when pane is tall enough to still show body content.
	activeFooter := footer
	if rows-len(activeFooter) < 4 {
		activeFooter = nil
	}
	bodyRows := rows - len(activeFooter)
	room := bodyRows - 1

	var lines [][]DashSeg
	var rowMap []int

	if room <= 0 {
		lines = [][]DashSeg{FitLine(title, cols)}
		rowMap = []int{-1}
		top = 0
	} else if len(body) <= room || room < 3 {
		top = 0
		shown := minInt(room, len(body))
		lines = make([][]DashSeg, 0, 1+shown)
		rowMap = make([]int, 0, 1+shown)
		lines = append(lines, FitLine(title, cols))
		rowMap = append(rowMap, -1)
		for i := 0; i < shown; i++ {
			lines = append(lines, FitLine(body[i], cols))
			rowMap = append(rowMap, i)
		}
	} else {
		maxTop := len(body) - room + 1
		if top < 0 {
			top = 0
		}
		if top > maxTop {
			top = maxTop
		}
		lines = append(lines, FitLine(title, cols))
		rowMap = append(rowMap, -1)

		shown := room
		if top > 0 {
			shown--
			hint := fmt.Sprintf("  ↑ %d more", top)
			if zh {
				hint = fmt.Sprintf("  ↑ 还有 %d 行", top)
			}
			lines = append(lines, FitLine([]DashSeg{{Style: StyleDim, Text: hint}}, cols))
			rowMap = append(rowMap, -1)
		}
		hasBelow := false
		if top+shown < len(body) {
			shown--
			hasBelow = true
		}
		for i := 0; i < shown && top+i < len(body); i++ {
			lines = append(lines, FitLine(body[top+i], cols))
			rowMap = append(rowMap, top+i)
		}
		if hasBelow {
			rem := len(body) - (top + shown)
			hint := fmt.Sprintf("  ↓ %d more · scroll · click", rem)
			if zh {
				hint = fmt.Sprintf("  ↓ 还有 %d 行 · 滚轮翻 · 点展开", rem)
			}
			lines = append(lines, FitLine([]DashSeg{{Style: StyleDim, Text: hint}}, cols))
			rowMap = append(rowMap, -1)
		}
	}

	if len(activeFooter) > 0 {
		pad := rows - len(activeFooter) - len(lines)
		for i := 0; i < pad; i++ {
			lines = append(lines, nil)
			rowMap = append(rowMap, -1)
		}
		for _, fl := range activeFooter {
			lines = append(lines, FitLine(fl, cols))
			rowMap = append(rowMap, -1)
		}
	}

	// Build final ANSI frame: never exceed cols per line, never emit a trailing newline
	// on the last row so tmux/terminal never scrolls or pushes lines into scrollback.
	var fb strings.Builder
	for i, ln := range lines {
		if i > 0 {
			fb.WriteString("\r\n")
		}
		fb.WriteString(PaintLine(ln, noColor))
		if SegsWidth(ln) < cols {
			fb.WriteString("\x1b[K")
		}
	}
	if len(lines) < rows {
		fb.WriteString("\r\n\x1b[J")
	}
	frame := fb.String()

	return DashViewResult{
		Lines:  lines,
		Top:    top,
		RowMap: rowMap,
		Keys:   keys,
		Blocks: blocks,
		Frame:  frame,
	}
}

// ParseDashInput decodes SGR mouse wheel/clicks and keyboard navigation from raw terminal input.
func ParseDashInput(data []byte, page int) DashInputAction {
	if page < 1 {
		page = 5
	}
	const big = 1 << 20
	var act DashInputAction
	matches := sgrMouseRe.FindAllSubmatch(data, -1)
	for _, m := range matches {
		if len(m[1]) > 0 {
			btn, err1 := strconv.Atoi(string(m[1]))
			row, err2 := strconv.Atoi(string(m[2]))
			if err1 == nil && err2 == nil {
				base := btn &^ 28
				switch base {
				case 64:
					act.Scroll -= 3
				case 65:
					act.Scroll += 3
				case 0:
					if string(m[3]) == "M" && row >= 1 {
						act.Clicks = append(act.Clicks, row-1)
					}
				}
			}
			continue
		}
		tok := string(m[0])
		switch tok {
		case "\t":
			act.ToggleAll = !act.ToggleAll
		case "\x03", "q":
			act.Quit = true
		case "\x1b[A", "\x1bOA", "k":
			act.Scroll--
		case "\x1b[B", "\x1bOB", "j":
			act.Scroll++
		case "\x1b[5~", "b":
			act.Scroll -= page
		case "\x1b[6~", " ":
			act.Scroll += page
		case "\x1b[H", "\x1bOH", "\x1b[1~", "g":
			act.Scroll -= big
		case "\x1b[F", "\x1bOF", "\x1b[4~", "G":
			act.Scroll += big
		}
	}
	return act
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
