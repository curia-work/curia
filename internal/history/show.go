package history

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"
)

const (
	showTaskSummaryMaxRunes = 200
	// MaxShowFileBytes bounds the maximum history archive size `Show` will read (16 MiB).
	MaxShowFileBytes int64 = 16 * 1024 * 1024
)

var (
	errHistoryUnsafe         = errors.New("unsafe history file")
	errHistoryTooLarge       = errors.New("history file too large")
	errHistoryIsDir          = errors.New("history path is a directory")
	errHistoryForbiddenIndex = errors.New("INDEX.md is not a history record")
)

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

// Show resolves a history file reference (path strictly inside <home>/history,
// path relative to <home>/history, or worker name / filename suffix matching the latest archive),
// reads it safely via os.OpenRoot + O_NOFOLLOW|O_NONBLOCK, and formats it according to opts.
func (s *Store) Show(ref string, opts ShowOptions) (*ShowResult, error) {
	absPath, relPath, err := s.ResolveFile(ref)
	if err != nil {
		return nil, err
	}
	_, realHistDir, err := s.realHistoryDir()
	if err != nil {
		return nil, s.errNotFound(strings.TrimSpace(ref))
	}
	rawBytes, err := readSafeHistoryFile(realHistDir, relPath)
	if err != nil {
		return nil, s.formatHistoryOpenErr(strings.TrimSpace(ref), err)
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

// ResolveFile resolves a path strictly inside <home>/history/, a history-relative path,
// or a worker/suffix name to a safe, regular archive file inside <home>/history/.
// Cwd-relative paths outside <home>/history/, symlinks, INDEX.md, non-regular files,
// and oversized files are rejected.
func (s *Store) ResolveFile(ref string) (string, string, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return "", "", errors.New(s.tr(
			"history show: 需要指定文件路径或 worker 名称",
			"history show: path or worker name is required",
		))
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", "", errors.New(s.tr(
			"history show: 无效路径",
			"history show: invalid path",
		))
	}

	absHistDir, realHistDir, dirErr := s.realHistoryDir()
	expanded := expandUserHome(trimmed)

	// 1. Explicit absolute path (including ~/...): must reside strictly inside <home>/history/.
	if filepath.IsAbs(expanded) {
		if dirErr != nil {
			return "", "", s.errOutsideHistory(trimmed)
		}
		cleanAbs := filepath.Clean(expanded)
		rel, ok := relWithinHistory(cleanAbs, absHistDir, realHistDir)
		if !ok {
			return "", "", s.errOutsideHistory(trimmed)
		}
		if strings.EqualFold(filepath.Base(rel), "INDEX.md") {
			return "", "", s.errForbiddenIndex(trimmed)
		}
		candidates := []string{rel}
		if !strings.HasSuffix(strings.ToLower(rel), ".md") && !strings.EqualFold(filepath.Base(rel+".md"), "INDEX.md") {
			candidates = append(candidates, rel+".md")
		}
		for _, cand := range candidates {
			f, _, err := openSafeHistoryFile(realHistDir, cand)
			if err == nil {
				_ = f.Close()
				return filepath.Join(realHistDir, filepath.FromSlash(cand)), cand, nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return "", "", s.formatHistoryOpenErr(trimmed, err)
			}
		}
		return "", "", s.errNotFound(trimmed)
	}

	// Reject explicit relative path traversal or INDEX.md references before any lookup.
	cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(trimmed)))
	if cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || strings.HasPrefix(cleanRel, "/") {
		return "", "", s.errOutsideHistory(trimmed)
	}
	if strings.EqualFold(filepath.Base(cleanRel), "INDEX.md") {
		return "", "", s.errForbiddenIndex(trimmed)
	}
	if dirErr != nil {
		return "", "", s.errNotFound(trimmed)
	}

	// 2. Relative path strictly under <home>/history/ (e.g. 2026-12/2026-12-30-foo.md or without .md).
	// Never reads cwd-relative files.
	if cleanRel != "." {
		candidates := []string{cleanRel}
		if !strings.HasSuffix(strings.ToLower(cleanRel), ".md") && !strings.EqualFold(filepath.Base(cleanRel+".md"), "INDEX.md") {
			candidates = append(candidates, cleanRel+".md")
		}
		for _, cand := range candidates {
			f, _, err := openSafeHistoryFile(realHistDir, cand)
			if err == nil {
				_ = f.Close()
				return filepath.Join(realHistDir, filepath.FromSlash(cand)), cand, nil
			}
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, errHistoryIsDir) || errors.Is(err, errHistoryForbiddenIndex) {
				continue
			}
			return "", "", s.formatHistoryOpenErr(trimmed, err)
		}
	}

	// 3. Index lookup (newest first, prioritized by exact rel/base > exact worker > suffix > contains).
	lowRef := strings.ToLower(trimmed)
	lowRefNoExt := strings.TrimSuffix(lowRef, ".md")
	bestPrio := 99
	bestPath := ""
	bestRel := ""
	rejectedPrio := 99
	var rejectedErr error

	consider := func(prio int, rel string) {
		if prio >= bestPrio {
			return
		}
		normRel, _, verr := validateHistoryRel(rel)
		if verr != nil {
			return
		}
		f, _, err := openSafeHistoryFile(realHistDir, normRel)
		if err == nil {
			_ = f.Close()
			bestPrio = prio
			bestPath = filepath.Join(realHistDir, filepath.FromSlash(normRel))
			bestRel = normRel
			return
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errHistoryIsDir) && prio < rejectedPrio {
			rejectedPrio = prio
			rejectedErr = err
		}
	}

	if entries, err := s.LoadEntries(""); err == nil && len(entries) > 0 {
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			normRel, _, verr := validateHistoryRel(e.Rel)
			if verr != nil {
				continue
			}
			relLow := strings.ToLower(normRel)
			baseLow := strings.ToLower(filepath.Base(normRel))
			baseNoExt := strings.TrimSuffix(baseLow, ".md")
			workerLow := strings.ToLower(e.Worker)

			switch {
			case relLow == lowRef || relLow == lowRef+".md" || baseLow == lowRef || baseNoExt == lowRefNoExt:
				consider(1, normRel)
			case workerLow != "" && workerLow == lowRefNoExt:
				consider(2, normRel)
			case strings.HasSuffix(baseNoExt, "-"+lowRefNoExt) || strings.HasSuffix(relLow, lowRef):
				consider(3, normRel)
			case (workerLow != "" && strings.Contains(workerLow, lowRefNoExt)) || strings.Contains(baseNoExt, lowRefNoExt):
				consider(4, normRel)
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
	var diskRels []string
	if dirEntries, err := os.ReadDir(realHistDir); err == nil {
		for _, de := range dirEntries {
			name := de.Name()
			if de.Type()&os.ModeSymlink != 0 {
				continue
			}
			if de.IsDir() && MonthDirRe.MatchString(name) {
				if subEntries, serr := os.ReadDir(filepath.Join(realHistDir, name)); serr == nil {
					for _, sde := range subEntries {
						sname := sde.Name()
						if sde.IsDir() {
							continue
						}
						if strings.HasSuffix(strings.ToLower(sname), ".md") && !strings.EqualFold(sname, "INDEX.md") {
							diskRels = append(diskRels, name+"/"+sname)
						}
					}
				}
			} else if !de.IsDir() && strings.HasSuffix(strings.ToLower(name), ".md") && !strings.EqualFold(name, "INDEX.md") {
				diskRels = append(diskRels, name)
			}
		}
	}
	sort.Slice(diskRels, func(i, j int) bool {
		return diskRels[i] > diskRels[j]
	})
	for _, rel := range diskRels {
		relLow := strings.ToLower(rel)
		baseLow := strings.ToLower(filepath.Base(rel))
		baseNoExt := strings.TrimSuffix(baseLow, ".md")
		switch {
		case relLow == lowRef || relLow == lowRef+".md" || baseLow == lowRef || baseNoExt == lowRefNoExt:
			consider(1, rel)
		case strings.HasSuffix(baseNoExt, "-"+lowRefNoExt) || strings.HasSuffix(relLow, lowRef):
			consider(3, rel)
		case strings.Contains(baseNoExt, lowRefNoExt):
			consider(4, rel)
		}
		if bestPrio == 1 {
			break
		}
	}
	if bestPath != "" {
		return bestPath, bestRel, nil
	}
	if rejectedErr != nil {
		return "", "", s.formatHistoryOpenErr(trimmed, rejectedErr)
	}

	return "", "", s.errNotFound(trimmed)
}

func (s *Store) realHistoryDir() (string, string, error) {
	histDir := filepath.Clean(s.HistoryDir())
	absHistDir, err := filepath.Abs(histDir)
	if err != nil {
		absHistDir = histDir
	}
	realHistDir, err := filepath.EvalSymlinks(absHistDir)
	if err != nil {
		return absHistDir, "", err
	}
	return absHistDir, realHistDir, nil
}

func relWithinHistory(cleanAbs, absHistDir, realHistDir string) (string, bool) {
	candidates := []string{absHistDir}
	if realHistDir != "" && realHistDir != absHistDir {
		candidates = append(candidates, realHistDir)
	}
	for _, base := range candidates {
		rel, err := filepath.Rel(base, cleanAbs)
		if err != nil {
			continue
		}
		if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
			continue
		}
		return filepath.ToSlash(rel), true
	}
	return "", false
}

func validateHistoryRel(relSlash string) (string, []string, error) {
	if strings.ContainsRune(relSlash, 0) || strings.TrimSpace(relSlash) == "" {
		return "", nil, fmt.Errorf("%w: empty or invalid relative path", errHistoryUnsafe)
	}
	if filepath.IsAbs(relSlash) {
		return "", nil, fmt.Errorf("%w: absolute path not allowed", errHistoryUnsafe)
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(relSlash)))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", nil, fmt.Errorf("%w: path escapes history directory", errHistoryUnsafe)
	}
	parts := strings.Split(clean, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", nil, fmt.Errorf("%w: invalid path segment %q", errHistoryUnsafe, p)
		}
	}
	if strings.EqualFold(parts[len(parts)-1], "INDEX.md") {
		return "", nil, errHistoryForbiddenIndex
	}
	return clean, parts, nil
}

// openSafeHistoryFile opens relSlash strictly inside realHistDir using os.OpenRoot,
// rejecting symlinks at every intermediate directory segment and on the leaf file
// (O_NOFOLLOW|O_NONBLOCK), refusing INDEX.md, non-regular files (e.g. FIFO/device),
// and files exceeding MaxShowFileBytes.
func openSafeHistoryFile(realHistDir, relSlash string) (*os.File, os.FileInfo, error) {
	clean, parts, err := validateHistoryRel(relSlash)
	if err != nil {
		return nil, nil, err
	}
	root, err := os.OpenRoot(realHistDir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()

	curRoot := root
	var openedRoots []*os.Root
	defer func() {
		for i := len(openedRoots) - 1; i >= 0; i-- {
			_ = openedRoots[i].Close()
		}
	}()
	for _, part := range parts[:len(parts)-1] {
		lfi, lerr := curRoot.Lstat(part)
		if lerr != nil {
			return nil, nil, lerr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("%w: symlink directory %q rejected", errHistoryUnsafe, part)
		}
		if !lfi.IsDir() {
			return nil, nil, fmt.Errorf("%w: %q is not a directory", errHistoryUnsafe, part)
		}
		nextRoot, oerr := curRoot.OpenRoot(part)
		if oerr != nil {
			return nil, nil, oerr
		}
		openedRoots = append(openedRoots, nextRoot)
		curRoot = nextRoot
	}

	fileName := parts[len(parts)-1]
	f, err := curRoot.OpenFile(fileName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, fmt.Errorf("%w: symlink %q rejected", errHistoryUnsafe, clean)
		}
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if fi.IsDir() {
		_ = f.Close()
		return nil, nil, errHistoryIsDir
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %q is not a regular file", errHistoryUnsafe, clean)
	}
	if fi.Size() > MaxShowFileBytes {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %q exceeds maximum size of %d bytes", errHistoryTooLarge, clean, MaxShowFileBytes)
	}
	return f, fi, nil
}

func readSafeHistoryFile(realHistDir, relSlash string) ([]byte, error) {
	f, _, err := openSafeHistoryFile(realHistDir, relSlash)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxShowFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > MaxShowFileBytes {
		return nil, fmt.Errorf("%w: %q exceeds maximum size of %d bytes", errHistoryTooLarge, relSlash, MaxShowFileBytes)
	}
	return data, nil
}

func (s *Store) errOutsideHistory(ref string) error {
	return errors.New(s.tr(
		fmt.Sprintf("history show: 拒绝读取历史目录之外的路径：%s", ref),
		fmt.Sprintf("history show: path is outside history directory: %s", ref),
	))
}

func (s *Store) errForbiddenIndex(ref string) error {
	return errors.New(s.tr(
		fmt.Sprintf("history show: 拒绝读取索引文件：%s", ref),
		fmt.Sprintf("history show: refusing to read INDEX.md: %s", ref),
	))
}

func (s *Store) errNotFound(ref string) error {
	return errors.New(s.tr(
		fmt.Sprintf("未找到匹配的历史记录：%s", ref),
		fmt.Sprintf("history record not found: %s", ref),
	))
}

func (s *Store) formatHistoryOpenErr(ref string, err error) error {
	switch {
	case errors.Is(err, errHistoryForbiddenIndex):
		return s.errForbiddenIndex(ref)
	case errors.Is(err, errHistoryTooLarge):
		return errors.New(s.tr(
			fmt.Sprintf("history show: 文件超过最大体积限制（%d 字节）：%s", MaxShowFileBytes, ref),
			fmt.Sprintf("history show: file exceeds maximum size (%d bytes): %s", MaxShowFileBytes, ref),
		))
	case errors.Is(err, errHistoryIsDir):
		return errors.New(s.tr(
			fmt.Sprintf("history show: 目标是目录而非历史记录文件：%s", ref),
			fmt.Sprintf("history show: target is a directory, not a history record: %s", ref),
		))
	case errors.Is(err, errHistoryUnsafe):
		return errors.New(s.tr(
			fmt.Sprintf("history show: 拒绝读取不安全路径（符号链接或非普通文件）：%s (%v)", ref, err),
			fmt.Sprintf("history show: refusing to read unsafe path (symlink or non-regular file): %s (%v)", ref, err),
		))
	default:
		return errors.New(s.tr(
			fmt.Sprintf("history show: 无法安全读取历史记录 %s：%v", ref, err),
			fmt.Sprintf("history show: cannot safely read history record %s: %v", ref, err),
		))
	}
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
