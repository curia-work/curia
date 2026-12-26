package simagent

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var (
	batchReviewHeaderRe = regexp.MustCompile(`(?im)^\s*\[(?:BatchReview\s+[^\]]+|curia\s+划词批注[^\]]*)\]`)
	batchItemHeadRe     = regexp.MustCompile(`^\s*###\s+(?:批注\s*)?#(\d+)\b(.*)$`)
	summaryHeadRe       = regexp.MustCompile(`(?i)^\s*###\s+(?:总体补充|Summary|补充说明)\s*$`)
	commentPrefixRe     = regexp.MustCompile(`(?i)^\s*(?:\*\*(?:批注/指令|Comment)\*\*|批注/指令|批注|指令|Comment)\s*[:：]\s*(.*)$`)
	spillPathRe         = regexp.MustCompile("已落盘至：`([^`]+\\.md)`")
	compactBulletRe     = regexp.MustCompile(`^\s*[-*]\s+#(\d+)\s+(.+)$`)
)

// ParsedReviewItem represents a single inline review annotation item (#1..#N).
type ParsedReviewItem struct {
	Index    int
	Location string
	Quote    string
	Comment  string
}

// ParsedBatchReview represents a parsed BatchReviewBundle or Curia inline review message.
type ParsedBatchReview struct {
	Header      string
	Items       []ParsedReviewItem
	SummaryNote string
	RawText     string
}

// ParseBatchReviewMessage parses either ReviewBundleService (`[BatchReview ...]`, `### #1 ...`)
// or Curia inline review format (`[curia 划词批注回复 · 共 N 处]`, `### 批注 #1 ...`).
func ParseBatchReviewMessage(text string) *ParsedBatchReview {
	return parseBatchReviewDepth(text, 0)
}

func parseBatchReviewDepth(text string, depth int) *ParsedBatchReview {
	if depth > 2 {
		return nil
	}
	raw := strings.TrimSpace(text)
	if raw == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n"), "\n")
	hasHeader := batchReviewHeaderRe.MatchString(raw)
	hasItems := false
	for _, l := range lines {
		if batchItemHeadRe.MatchString(l) {
			hasItems = true
			break
		}
	}
	if !hasHeader && !hasItems {
		return nil
	}

	if !hasItems {
		if sm := spillPathRe.FindStringSubmatch(raw); len(sm) == 2 {
			if data, err := os.ReadFile(sm[1]); err == nil {
				return parseBatchReviewDepth(string(data), depth+1)
			}
		}
	}

	headerLine := strings.TrimSpace(lines[0])
	var items []ParsedReviewItem
	var summaryLines []string

	curIdx := -1
	curLoc := ""
	var curQuotes []string
	var curComments []string
	inSummary := false

	flushItem := func() {
		if curIdx < 0 {
			return
		}
		items = append(items, ParsedReviewItem{
			Index:    curIdx,
			Location: strings.TrimSpace(curLoc),
			Quote:    strings.TrimSpace(strings.Join(curQuotes, "\n")),
			Comment:  strings.TrimSpace(strings.Join(curComments, "\n")),
		})
		curIdx = -1
		curLoc = ""
		curQuotes = nil
		curComments = nil
	}

	for _, line := range lines[1:] {
		if summaryHeadRe.MatchString(line) {
			flushItem()
			inSummary = true
			continue
		}
		if im := batchItemHeadRe.FindStringSubmatch(line); len(im) == 3 {
			flushItem()
			inSummary = false
			idx, _ := strconv.Atoi(im[1])
			curIdx = idx
			curLoc = strings.Trim(strings.TrimSpace(im[2]), " ·:-")
			continue
		}
		if inSummary {
			if s := strings.TrimSpace(line); s != "" {
				summaryLines = append(summaryLines, s)
			}
			continue
		}
		if curIdx >= 0 {
			stripped := strings.TrimSpace(line)
			if stripped == "" {
				continue
			}
			if strings.HasPrefix(stripped, ">") {
				if q := strings.TrimSpace(stripped[1:]); q != "" {
					curQuotes = append(curQuotes, q)
				}
				continue
			}
			if cm := commentPrefixRe.FindStringSubmatch(stripped); len(cm) == 2 {
				if c := strings.TrimSpace(cm[1]); c != "" {
					curComments = append(curComments, c)
				}
				continue
			}
			curComments = append(curComments, stripped)
		}
	}
	flushItem()

	if len(items) == 0 && hasHeader {
		for _, line := range lines {
			if bm := compactBulletRe.FindStringSubmatch(line); len(bm) == 3 {
				idx, _ := strconv.Atoi(bm[1])
				items = append(items, ParsedReviewItem{
					Index:   idx,
					Comment: strings.TrimSpace(bm[2]),
				})
			}
		}
	}
	if len(items) == 0 {
		return nil
	}
	return &ParsedBatchReview{
		Header:      headerLine,
		Items:       items,
		SummaryNote: strings.TrimSpace(strings.Join(summaryLines, "\n")),
		RawText:     raw,
	}
}

// FormatBatchReviewReply generates a deterministic single-turn Markdown reply addressing #1..#N.
func FormatBatchReviewReply(parsed *ParsedBatchReview) string {
	lines := []string{
		fmt.Sprintf("## 划词批注逐条修订回复（共 %d 处）", len(parsed.Items)),
		"",
		"已完整接收并解析本次批量批注，以下按编号逐条落实修订方案：",
	}
	idxStrs := make([]string, 0, len(parsed.Items))
	for _, item := range parsed.Items {
		idxStrs = append(idxStrs, strconv.Itoa(item.Index))
		lines = append(lines, "")
		locSuffix := ""
		if item.Location != "" {
			locSuffix = fmt.Sprintf("（%s）", item.Location)
		}
		lines = append(lines, fmt.Sprintf("### 批注 #%d 处理结果%s", item.Index, locSuffix))
		if item.Quote != "" {
			firstQ := strings.Split(item.Quote, "\n")[0]
			r := []rune(firstQ)
			if len(r) > 140 {
				firstQ = string(r[:140])
			}
			lines = append(lines, fmt.Sprintf("> 原文引用：%s", firstQ))
		}
		if item.Comment != "" {
			lines = append(lines, fmt.Sprintf("- **已采纳意见**：%s", item.Comment))
			lines = append(lines, fmt.Sprintf("- **修订措施**：针对 #%d 已更新对应章节规格与边界条件，补充可执行验证点。", item.Index))
		} else {
			lines = append(lines, fmt.Sprintf("- **修订措施**：已按 #%d 标定位置完成文字与结构核对。", item.Index))
		}
	}
	if parsed.SummaryNote != "" {
		lines = append(lines,
			"",
			"### 总体补充回应",
			fmt.Sprintf("已同步纳入总体要求：%s", parsed.SummaryNote),
		)
	}
	lines = append(lines,
		"",
		"```python",
		"# Verified revision checklist",
		fmt.Sprintf("APPLIED_REVIEW_ITEMS = [%s]", strings.Join(idxStrs, ", ")),
		"```",
	)
	return strings.Join(lines, "\n")
}
