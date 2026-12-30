package history

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const showTaskSummaryMaxRunes = 200

// ShowOptions configures Store.Show / FormatShow.
type ShowOptions struct {
	Full     bool
	Raw      bool
	WithTask bool
}

// ShowResult holds the resolved path and rendered content for `curia history show`.
type ShowResult struct {
	Path                string
	RelPath             string
	Content             string
	OmittedProcessBytes int
	HadProcessSection   bool
}

// Show resolves a history file reference (absolute path, path relative to <home>/history,
// or worker name / filename suffix matching the latest archive) and formats it according to opts.
func (s *Store) Show(ref string, opts ShowOptions) (*ShowResult, error) {
	absPath, relPath, err := s.ResolveFile(ref)
	if err != nil {
		return nil, err
	}
	rawBytes, err := os.ReadFile(absPath)
	if err != nil {
		return nil, err
	}
	rendered, omitted, hadProcess := s.FormatShow(string(rawBytes), opts)
	return &ShowResult{
		Path:                absPath,
		RelPath:             relPath,
		Content:             rendered,
		OmittedProcessBytes: omitted,
		HadProcessSection:   hadProcess,
	}, nil
}

// ResolveFile resolves a path, history-relative path, or worker/suffix name to an archive file.
func (s *Store) ResolveFile(ref string) (string, string, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return "", "", errors.New(s.tr(
			"history show: 需要指定文件路径或 worker 名称",
			"history show: path or worker name is required",
		))
	}

	histDir := filepath.Clean(s.HistoryDir())
	relOf := func(abs string) string {
		if rel, err := filepath.Rel(histDir, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return filepath.ToSlash(rel)
		}
		return filepath.Base(abs)
	}

	// 1. Direct file path (absolute, ~/..., or cwd-relative).
	expanded := expandUserHome(trimmed)
	if fi, err := os.Stat(expanded); err == nil && !fi.IsDir() {
		abs, aerr := filepath.Abs(expanded)
		if aerr != nil {
			abs = expanded
		}
		return abs, relOf(abs), nil
	}

	// 2. Relative path under <home>/history/ (e.g. 2026-12/2026-12-30-foo.md or without .md).
	if !filepath.IsAbs(expanded) {
		candidates := []string{trimmed}
		if !strings.HasSuffix(strings.ToLower(trimmed), ".md") {
			candidates = append(candidates, trimmed+".md")
		}
		for _, cand := range candidates {
			joined := filepath.Clean(filepath.Join(histDir, filepath.FromSlash(cand)))
			if strings.HasPrefix(joined, histDir+string(os.PathSeparator)) {
				if fi, err := os.Stat(joined); err == nil && !fi.IsDir() {
					return joined, relOf(joined), nil
				}
			}
		}
	}

	// 3. Index lookup (newest first, prioritized by exact rel/base > exact worker > suffix > contains).
	lowRef := strings.ToLower(trimmed)
	lowRefNoExt := strings.TrimSuffix(lowRef, ".md")
	bestPrio := 99
	bestPath := ""
	bestRel := ""

	consider := func(prio int, absPath, rel string) {
		if prio >= bestPrio {
			return
		}
		if fi, err := os.Stat(absPath); err == nil && !fi.IsDir() {
			bestPrio = prio
			bestPath = absPath
			bestRel = rel
		}
	}

	if entries, err := s.LoadEntries(""); err == nil && len(entries) > 0 {
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			abs := filepath.Clean(filepath.Join(histDir, filepath.FromSlash(e.Rel)))
			if !strings.HasPrefix(abs, histDir+string(os.PathSeparator)) {
				continue
			}
			relLow := strings.ToLower(e.Rel)
			baseLow := strings.ToLower(filepath.Base(e.Rel))
			baseNoExt := strings.TrimSuffix(baseLow, ".md")
			workerLow := strings.ToLower(e.Worker)

			switch {
			case relLow == lowRef || relLow == lowRef+".md" || baseLow == lowRef || baseNoExt == lowRefNoExt:
				consider(1, abs, e.Rel)
			case workerLow != "" && workerLow == lowRefNoExt:
				consider(2, abs, e.Rel)
			case strings.HasSuffix(baseNoExt, "-"+lowRefNoExt) || strings.HasSuffix(relLow, lowRef):
				consider(3, abs, e.Rel)
			case (workerLow != "" && strings.Contains(workerLow, lowRefNoExt)) || strings.Contains(baseNoExt, lowRefNoExt):
				consider(4, abs, e.Rel)
			}
			if bestPrio == 1 {
				break
			}
		}
	}
	if bestPath != "" {
		return bestPath, bestRel, nil
	}

	// 4. Fallback disk scan under <home>/history/YYYY-MM/*.md (and <home>/history/*.md), newest first.
	var diskFiles []string
	if dirEntries, err := os.ReadDir(histDir); err == nil {
		for _, de := range dirEntries {
			name := de.Name()
			if de.IsDir() && MonthDirRe.MatchString(name) {
				if matches, gerr := filepath.Glob(filepath.Join(histDir, name, "*.md")); gerr == nil {
					for _, p := range matches {
						if filepath.Base(p) != "INDEX.md" {
							diskFiles = append(diskFiles, p)
						}
					}
				}
			} else if !de.IsDir() && strings.HasSuffix(strings.ToLower(name), ".md") && name != "INDEX.md" {
				diskFiles = append(diskFiles, filepath.Join(histDir, name))
			}
		}
	}
	sort.Slice(diskFiles, func(i, j int) bool {
		return diskFiles[i] > diskFiles[j]
	})
	for _, p := range diskFiles {
		rel := relOf(p)
		relLow := strings.ToLower(rel)
		baseLow := strings.ToLower(filepath.Base(p))
		baseNoExt := strings.TrimSuffix(baseLow, ".md")
		switch {
		case relLow == lowRef || relLow == lowRef+".md" || baseLow == lowRef || baseNoExt == lowRefNoExt:
			consider(1, p, rel)
		case strings.HasSuffix(baseNoExt, "-"+lowRefNoExt) || strings.HasSuffix(relLow, lowRef):
			consider(3, p, rel)
		case strings.Contains(baseNoExt, lowRefNoExt):
			consider(4, p, rel)
		}
		if bestPrio == 1 {
			break
		}
	}
	if bestPath != "" {
		return bestPath, bestRel, nil
	}

	return "", "", errors.New(s.tr(
		fmt.Sprintf("未找到匹配的历史记录：%s", trimmed),
		fmt.Sprintf("history record not found: %s", trimmed),
	))
}

func expandUserHome(p string) string {
	if p == "~" {
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// FormatShow renders a history markdown document, omitting `## 过程` / `## Process` by default
// while keeping key frontmatter metadata, task summary (or full task with --with-task),
// non-empty user decisions, result, worker decisions, non-empty todo, and any other custom sections.
func (s *Store) FormatShow(raw string, opts ShowOptions) (string, int, bool) {
	if opts.Full || opts.Raw {
		if raw != "" && !strings.HasSuffix(raw, "\n") {
			return raw + "\n", 0, false
		}
		return raw, 0, false
	}

	fm, body := splitFrontmatter(raw)
	var blocks []string

	if fmBlock := renderKeyFrontmatter(fm); fmBlock != "" {
		blocks = append(blocks, fmBlock)
	}

	preamble, sections := parseMarkdownSections(body)
	if trimmedPre := strings.TrimSpace(preamble); trimmedPre != "" {
		blocks = append(blocks, trimmedPre)
	}

	var omittedBytes int
	hadProcess := false

	for _, sec := range sections {
		titleNorm := strings.ToLower(strings.TrimSpace(sec.title))
		switch titleNorm {
		case "过程", "process":
			hadProcess = true
			omittedBytes += len(sec.raw)
		case "任务", "task":
			if opts.WithTask {
				if trimmed := strings.TrimSpace(sec.body); trimmed != "" {
					blocks = append(blocks, sec.headingLine+"\n"+trimmed)
				} else {
					blocks = append(blocks, sec.headingLine)
				}
			} else {
				summary := firstLineTaskSummary(sec.body, showTaskSummaryMaxRunes)
				if summary != "" {
					blocks = append(blocks, sec.headingLine+"\n"+summary)
				} else {
					blocks = append(blocks, sec.headingLine)
				}
			}
		case "用户决策", "user decisions":
			if !isEmptyOrNoneSection(sec.body) {
				blocks = append(blocks, sec.headingLine+"\n"+strings.TrimSpace(sec.body))
			}
		case "待办", "to do", "todo":
			if !isEmptyOrNoneSection(sec.body) {
				blocks = append(blocks, sec.headingLine+"\n"+strings.TrimSpace(sec.body))
			}
		default:
			if trimmed := strings.TrimSpace(sec.body); trimmed != "" {
				blocks = append(blocks, sec.headingLine+"\n"+trimmed)
			} else {
				blocks = append(blocks, sec.headingLine)
			}
		}
	}

	if hadProcess {
		kb := float64(omittedBytes) / 1024.0
		if kb < 0.1 {
			kb = 0.1
		}
		blocks = append(blocks, s.tr(
			fmt.Sprintf("（已省略 ## 过程 %.1f KB；需看原文加 --full）", kb),
			fmt.Sprintf("(omitted ## Process %.1f KB; pass --full for full text)", kb),
		))
	}

	if len(blocks) == 0 {
		return "", omittedBytes, hadProcess
	}
	return strings.Join(blocks, "\n\n") + "\n", omittedBytes, hadProcess
}

func splitFrontmatter(text string) (map[string]any, string) {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return nil, normalized
	}
	rest := normalized[len("---\n"):]
	endIdx := -1
	offset := 0
	for _, line := range strings.Split(rest, "\n") {
		if strings.TrimSpace(line) == "---" {
			endIdx = offset
			break
		}
		offset += len(line) + 1
	}
	if endIdx < 0 {
		return nil, normalized
	}
	fmText := rest[:endIdx]
	afterEnd := endIdx + len("---")
	if afterEnd < len(rest) && rest[afterEnd] == '\n' {
		afterEnd++
	}
	body := rest[afterEnd:]

	meta := map[string]any{}
	for _, line := range strings.Split(fmText, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		rawVal := strings.TrimSpace(v)
		if key == "" || rawVal == "" {
			continue
		}
		var decoded any
		if err := json.Unmarshal([]byte(rawVal), &decoded); err == nil {
			meta[key] = decoded
		} else {
			meta[key] = strings.Trim(rawVal, `"'`)
		}
	}
	return meta, body
}

var showFrontmatterKeys = []string{"date", "worker", "status", "host", "files", "tags"}

func renderKeyFrontmatter(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	var lines []string
	for _, key := range showFrontmatterKeys {
		val, ok := meta[key]
		if !ok || val == nil {
			continue
		}
		formatted := formatFrontmatterValue(val)
		if formatted == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: %s", key, formatted))
	}
	if len(lines) == 0 {
		return ""
	}
	return "---\n" + strings.Join(lines, "\n") + "\n---"
}

func formatFrontmatterValue(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if item == nil {
				continue
			}
			if s := strings.TrimSpace(fmt.Sprintf("%v", item)); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	case []string:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s := strings.TrimSpace(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", x))
	}
}

type mdSection struct {
	headingLine string
	title       string
	body        string
	raw         string
}

func parseMarkdownSections(body string) (string, []mdSection) {
	lines := strings.Split(body, "\n")
	var preLines []string
	var sections []mdSection
	var cur *mdSection
	var curBodyLines []string

	inFence := false
	var fenceChar byte
	fenceLen := 0

	flush := func() {
		if cur == nil {
			return
		}
		cur.body = strings.Join(curBodyLines, "\n")
		if cur.body != "" {
			cur.raw = cur.headingLine + "\n" + cur.body
		} else {
			cur.raw = cur.headingLine
		}
		sections = append(sections, *cur)
		cur = nil
		curBodyLines = nil
	}

	for _, line := range lines {
		if !inFence && strings.HasPrefix(line, "## ") {
			flush()
			title := strings.TrimSpace(strings.TrimPrefix(line, "## "))
			cur = &mdSection{
				headingLine: strings.TrimRight(line, " \t"),
				title:       title,
			}
			continue
		}
		inFence, fenceChar, fenceLen = updateFenceState(line, inFence, fenceChar, fenceLen)
		if cur == nil {
			preLines = append(preLines, line)
		} else {
			curBodyLines = append(curBodyLines, line)
		}
	}
	flush()
	return strings.Join(preLines, "\n"), sections
}

func updateFenceState(line string, inFence bool, fenceChar byte, fenceLen int) (bool, byte, int) {
	// Up to 3 leading spaces per CommonMark.
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) {
		return inFence, fenceChar, fenceLen
	}
	ch := line[i]
	if ch != '`' && ch != '~' {
		return inFence, fenceChar, fenceLen
	}
	n := 0
	for i+n < len(line) && line[i+n] == ch {
		n++
	}
	if n < 3 {
		return inFence, fenceChar, fenceLen
	}
	rest := line[i+n:]
	if !inFence {
		if ch == '`' && strings.ContainsRune(rest, '`') {
			return false, 0, 0
		}
		return true, ch, n
	}
	if ch == fenceChar && n >= fenceLen && strings.TrimSpace(rest) == "" {
		return false, 0, 0
	}
	return inFence, fenceChar, fenceLen
}

func firstLineTaskSummary(body string, maxRunes int) string {
	var first string
	extraNonEmpty := false
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if first == "" {
			first = t
		} else {
			extraNonEmpty = true
			break
		}
	}
	if first == "" {
		return ""
	}
	if maxRunes > 0 && utf8.RuneCountInString(first) > maxRunes {
		return truncateRunes(first, maxRunes)
	}
	if extraNonEmpty && !strings.HasSuffix(first, "…") {
		return first + " …"
	}
	return first
}

func isEmptyOrNoneSection(body string) bool {
	s := strings.TrimSpace(body)
	if s == "" {
		return true
	}
	switch strings.ToLower(s) {
	case "无", "（无）", "(无)", "none", "(none)", "n/a", "-", "—":
		return true
	}
	return false
}
