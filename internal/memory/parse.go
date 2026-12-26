package memory

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/curia-work/curia/internal/util"
)

// ValueError mirrors Python ValueError for invalid slugs, forbidden paths, etc.
type ValueError struct {
	Msg string
}

func (e *ValueError) Error() string { return e.Msg }

const (
	IndexFilename       = "INDEX.md"
	LegacyIndexFilename = "MEMORY.md"
)

var canonicalTypes = []string{
	"feedback",
	"project",
	"architecture",
	"preference",
	"reference",
}

var typeDisplayHeadings = map[string]string{
	"feedback":     "Feedback & Hard Rules",
	"project":      "Project Context",
	"architecture": "Architecture",
	"preference":   "Preferences",
	"reference":    "References",
}

var defaultProjectAliases = map[string][]string{
	"curia":       {"claudesec", "agentsec", "curia"},
	"agentsec":    {"claudesec", "agentsec", "curia"},
	"claudesec":   {"claudesec", "agentsec", "curia"},
	"agentlodge":  {"agentlodge", "agent-lodge", "lodge"},
	"agent-lodge": {"agentlodge", "agent-lodge", "lodge"},
	"kfd":         {"kfd"},
	"xixitv":      {"xixitv", "xixi"},
	"tether":      {"tether"},
}

var enStopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "for": true, "from": true, "in": true, "is": true,
	"it": true, "of": true, "on": true, "or": true, "that": true, "the": true,
	"this": true, "to": true, "was": true, "were": true, "with": true,
}

var (
	memoryLinkRe      = regexp.MustCompile(`^[-*]\s+\[([^\]]+)\]\(([^)]+)\)(?:\s*[—\-–:：]\s*(.*))?$`)
	wikilinkRe        = regexp.MustCompile(`\[\[([^\]|#]+)(?:#[^\]|]*)?(?:\|[^\]]*)?\]\]`)
	mdLinkCoreRe      = regexp.MustCompile(`\[([^\]]*)\]\(([^)]+)\)`)
	cjkRunRe          = regexp.MustCompile("[\u4e00-\u9fff]+")
	latinWordRe       = regexp.MustCompile(`[A-Za-z0-9]+`)
	slugSafeRe        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	worktreeSuffixRe  = regexp.MustCompile(`(?i)(?:-wt-[A-Za-z0-9._-]+|\.worktree-[A-Za-z0-9._-]+)$`)
	codeFenceRe       = regexp.MustCompile("(?s)```.*?```")
	inlineCodeRe      = regexp.MustCompile("`([^`]*)`")
	urlRe             = regexp.MustCompile(`https?://\S+`)
	compactSepRe      = regexp.MustCompile(`[-_.\s]+`)
	normStemSepRe     = regexp.MustCompile(`[-_\s]+`)
)

func isForbiddenFilename(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "GEMINI.MD")
}

func isIndexFilename(name string) bool {
	return name == IndexFilename || name == LegacyIndexFilename
}

func splitLines(s string) []string { return util.SplitLines(s) }

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string { return util.TruncateRunes(s, maxRunes) }

func sanitizeIndexTitle(title, fallback string) string {
	cleaned := collapseSpaces(title)
	cleaned = strings.ReplaceAll(strings.ReplaceAll(cleaned, "[", "("), "]", ")")
	cleaned = collapseSpaces(cleaned)
	if cleaned != "" {
		return cleaned
	}
	fb := collapseSpaces(fallback)
	fb = strings.ReplaceAll(strings.ReplaceAll(fb, "[", "("), "]", ")")
	fb = collapseSpaces(fb)
	if fb != "" {
		return fb
	}
	return "untitled"
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func stemEnglish(word string) string {
	w := strings.ToLower(word)
	if len(w) <= 3 || isAllDigits(w) {
		return w
	}
	if len(w) > 5 && strings.HasSuffix(w, "ies") {
		return w[:len(w)-3] + "y"
	}
	if len(w) > 5 && strings.HasSuffix(w, "ing") {
		base := w[:len(w)-3]
		if len(base) >= 3 && base[len(base)-1] == base[len(base)-2] && !strings.ContainsRune("lsz", rune(base[len(base)-1])) {
			base = base[:len(base)-1]
		}
		return base
	}
	if len(w) > 4 && strings.HasSuffix(w, "ed") {
		base := w[:len(w)-2]
		if len(base) >= 3 && base[len(base)-1] == base[len(base)-2] && !strings.ContainsRune("lsz", rune(base[len(base)-1])) {
			base = base[:len(base)-1]
		}
		return base
	}
	if len(w) > 4 {
		for _, suf := range []string{"ches", "shes", "sses", "xes", "zes"} {
			if strings.HasSuffix(w, suf) {
				return w[:len(w)-2]
			}
		}
	}
	if len(w) > 3 && strings.HasSuffix(w, "s") &&
		!strings.HasSuffix(w, "ss") && !strings.HasSuffix(w, "us") && !strings.HasSuffix(w, "is") {
		return w[:len(w)-1]
	}
	return w
}

func splitCamelCase(s string) []string {
	if len(s) <= 1 {
		return []string{s}
	}
	isLowerOrDigit := func(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') }
	isUpper := func(b byte) bool { return b >= 'A' && b <= 'Z' }
	isLower := func(b byte) bool { return b >= 'a' && b <= 'z' }

	var parts []string
	start := 0
	for i := 1; i < len(s); i++ {
		if (isLowerOrDigit(s[i-1]) && isUpper(s[i])) ||
			(isUpper(s[i-1]) && isUpper(s[i]) && i+1 < len(s) && isLower(s[i+1])) {
			parts = append(parts, s[start:i])
			start = i
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// TokenizeBilingual tokenizes mixed English/Chinese text for BM25 retrieval.
func TokenizeBilingual(text string) []string {
	if text == "" {
		return []string{}
	}
	tokens := make([]string, 0)
	for _, raw := range latinWordRe.FindAllString(text, -1) {
		low := strings.ToLower(raw)
		if low != "" && !enStopwords[low] {
			tokens = append(tokens, stemEnglish(low))
		}
		parts := splitCamelCase(raw)
		if len(parts) > 1 {
			for _, part := range parts {
				pl := strings.ToLower(part)
				if pl != "" && pl != low && !enStopwords[pl] {
					tokens = append(tokens, stemEnglish(pl))
				}
			}
		}
	}
	for _, run := range cjkRunRe.FindAllString(text, -1) {
		runes := []rune(run)
		for _, r := range runes {
			tokens = append(tokens, string(r))
		}
		for i := 0; i < len(runes)-1; i++ {
			tokens = append(tokens, string(runes[i:i+2]))
		}
	}
	return tokens
}

// replaceNonImageMDLinks replaces `[label](url)` with `label` while ignoring `![alt](url)`.
func replaceNonImageMDLinks(s string) string {
	locs := mdLinkCoreRe.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	pos := 0
	for _, loc := range locs {
		if loc[0] > 0 && s[loc[0]-1] == '!' {
			continue
		}
		b.WriteString(s[pos:loc[0]])
		b.WriteString(s[loc[2]:loc[3]])
		pos = loc[1]
	}
	b.WriteString(s[pos:])
	return b.String()
}

// BodyShingles extracts normalized bilingual shingles for Jaccard near-duplicate comparison.
func BodyShingles(text string) map[string]struct{} {
	shingles := make(map[string]struct{})
	if text == "" {
		return shingles
	}
	cleaned := codeFenceRe.ReplaceAllString(text, " ")
	cleaned = inlineCodeRe.ReplaceAllString(cleaned, "$1")
	cleaned = urlRe.ReplaceAllString(cleaned, " ")
	cleaned = wikilinkRe.ReplaceAllString(cleaned, "$1")
	cleaned = replaceNonImageMDLinks(cleaned)

	var cjkBuilder strings.Builder
	for _, run := range cjkRunRe.FindAllString(cleaned, -1) {
		cjkBuilder.WriteString(run)
	}
	cjkRunes := []rune(cjkBuilder.String())
	if len(cjkRunes) >= 2 {
		for i := 0; i < len(cjkRunes)-1; i++ {
			shingles["c:"+string(cjkRunes[i:i+2])] = struct{}{}
		}
	} else if len(cjkRunes) == 1 {
		shingles["c:"+string(cjkRunes[0])] = struct{}{}
	}

	var enWords []string
	for _, raw := range latinWordRe.FindAllString(cleaned, -1) {
		w := stemEnglish(strings.ToLower(raw))
		if len(w) >= 2 && !enStopwords[w] {
			enWords = append(enWords, w)
		}
	}
	if len(enWords) >= 2 {
		for i := 0; i < len(enWords)-1; i++ {
			shingles["e:"+enWords[i]+"|"+enWords[i+1]] = struct{}{}
		}
	} else if len(enWords) == 1 {
		shingles["e:"+enWords[0]] = struct{}{}
	}
	return shingles
}

func jaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0.0
	}
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	if inter == 0 {
		return 0.0
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0.0
	}
	return float64(inter) / float64(union)
}

func unquoteYAMLScalar(val string) string {
	s := strings.TrimSpace(val)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		if s[0] == '"' {
			var parsed string
			if json.Unmarshal([]byte(s), &parsed) == nil {
				return parsed
			}
		}
		return s[1 : len(s)-1]
	}
	return s
}

func parseYAMLListValue(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return []string{}
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		var parsed []any
		if json.Unmarshal([]byte(s), &parsed) == nil {
			out := make([]string, 0, len(parsed))
			for _, x := range parsed {
				if xs := strings.TrimSpace(stringifyAny(x)); xs != "" {
					out = append(out, xs)
				}
			}
			return out
		}
		inner := strings.TrimSpace(s[1 : len(s)-1])
		if inner == "" {
			return []string{}
		}
		out := make([]string, 0)
		for _, part := range strings.Split(inner, ",") {
			if u := unquoteYAMLScalar(part); u != "" {
				out = append(out, u)
			}
		}
		return out
	}
	if strings.Contains(s, ",") {
		out := make([]string, 0)
		for _, part := range strings.Split(s, ",") {
			if u := unquoteYAMLScalar(part); u != "" {
				out = append(out, u)
			}
		}
		return out
	}
	if v := unquoteYAMLScalar(s); v != "" {
		return []string{v}
	}
	return []string{}
}

func stringifyAny(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// ParseFrontmatter parses lightweight YAML/JSON frontmatter without external dependencies.
func ParseFrontmatter(text string) (map[string]any, string) {
	if !strings.HasPrefix(text, "---") {
		return map[string]any{}, text
	}
	lines := splitLines(text)
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return map[string]any{}, text
	}
	endIdx := -1
	for idx := 1; idx < len(lines); idx++ {
		if strings.TrimSpace(lines[idx]) == "---" {
			endIdx = idx
			break
		}
	}
	if endIdx < 0 {
		return map[string]any{}, text
	}

	fmLines := lines[1:endIdx]
	body := strings.TrimLeft(strings.Join(lines[endIdx+1:], "\n"), "\n")
	meta := make(map[string]any)

	for i := 0; i < len(fmLines); {
		rawLine := fmLines[i]
		stripped := strings.TrimSpace(rawLine)
		if stripped == "" || strings.HasPrefix(stripped, "#") {
			i++
			continue
		}
		if !strings.Contains(rawLine, ":") || strings.HasPrefix(rawLine, " ") || strings.HasPrefix(rawLine, "\t") || strings.HasPrefix(rawLine, "-") {
			i++
			continue
		}
		key, rest, _ := strings.Cut(rawLine, ":")
		key = strings.ToLower(strings.TrimSpace(key))
		valStr := strings.TrimSpace(rest)
		if key == "" {
			i++
			continue
		}

		if valStr == "" || valStr == "|" || valStr == ">" || valStr == "|-" || valStr == ">-" {
			isBlockScalar := valStr == "|" || valStr == ">" || valStr == "|-" || valStr == ">-"
			var items []string
			var scalarLines []string
			j := i + 1
			for j < len(fmLines) {
				nxt := fmLines[j]
				if strings.TrimSpace(nxt) == "" {
					if isBlockScalar {
						scalarLines = append(scalarLines, "")
					}
					j++
					continue
				}
				if strings.HasPrefix(nxt, " ") || strings.HasPrefix(nxt, "\t") {
					ns := strings.TrimSpace(nxt)
					if !isBlockScalar && strings.HasPrefix(ns, "- ") {
						if iv := unquoteYAMLScalar(ns[2:]); iv != "" {
							items = append(items, iv)
						}
					} else {
						scalarLines = append(scalarLines, ns)
					}
					j++
				} else {
					break
				}
			}
			if isBlockScalar {
				joiner := " "
				if strings.HasPrefix(valStr, "|") {
					joiner = "\n"
				}
				meta[key] = strings.TrimSpace(strings.Join(scalarLines, joiner))
			} else if len(items) > 0 {
				meta[key] = items
			} else if len(scalarLines) > 0 {
				meta[key] = strings.TrimSpace(strings.Join(scalarLines, " "))
			} else {
				meta[key] = ""
			}
			i = j
			continue
		}

		if key == "tags" || key == "related" || key == "aliases" || key == "projects" ||
			(strings.HasPrefix(valStr, "[") && strings.HasSuffix(valStr, "]")) {
			meta[key] = parseYAMLListValue(valStr)
		} else {
			meta[key] = unquoteYAMLScalar(valStr)
		}
		i++
	}
	return meta, body
}

func inferType(fmType any, stem string) string {
	if s := strings.ToLower(strings.TrimSpace(stringifyAny(fmType))); s != "" {
		return s
	}
	low := strings.ToLower(stem)
	switch {
	case hasAnyPrefix(low, "feedback_", "feedback-", "rule_", "rule-"):
		return "feedback"
	case hasAnyPrefix(low, "project_", "project-", "proj_", "proj-"):
		return "project"
	case hasAnyPrefix(low, "arch_", "arch-", "architecture_", "architecture-"):
		return "architecture"
	case hasAnyPrefix(low, "pref_", "pref-", "preference_", "preference-", "user_", "user-"):
		return "preference"
	case hasAnyPrefix(low, "ref_", "ref-", "reference_", "reference-"):
		return "reference"
	default:
		return "reference"
	}
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func normalizeStrList(raw any) []string {
	if raw == nil {
		return []string{}
	}
	var items []string
	switch v := raw.(type) {
	case string:
		items = parseYAMLListValue(v)
	case []string:
		for _, x := range v {
			if s := strings.TrimSpace(x); s != "" {
				items = append(items, s)
			}
		}
	case []any:
		for _, x := range v {
			if s := strings.TrimSpace(stringifyAny(x)); s != "" {
				items = append(items, s)
			}
		}
	default:
		if s := strings.TrimSpace(stringifyAny(v)); s != "" {
			items = []string{s}
		}
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		k := strings.ToLower(item)
		if !seen[k] {
			seen[k] = true
			out = append(out, item)
		}
	}
	return out
}

func firstHeading(body string) string {
	for _, line := range splitLines(body) {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "# ") {
			return strings.TrimSpace(s[2:])
		}
	}
	return ""
}

func firstSummaryLine(body string, maxLen int) string {
	for _, raw := range splitLines(body) {
		s := strings.TrimSpace(raw)
		if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "```") || s == "---" {
			continue
		}
		clean := collapseSpaces(strings.TrimLeft(s, "-* "))
		if clean != "" {
			if utf8.RuneCountInString(clean) <= maxLen {
				return clean
			}
			return strings.TrimRightFunc(truncateRunes(clean, maxLen-1), unicode.IsSpace) + "…"
		}
	}
	return ""
}

func extractExcerpt(body string, queryTokens []string, fallback string, maxLen int) string {
	var lines []string
	inCode := false
	for _, raw := range splitLines(body) {
		s := strings.TrimSpace(raw)
		if strings.HasPrefix(s, "```") {
			inCode = !inCode
			continue
		}
		if inCode || s == "" || s == "---" {
			continue
		}
		lines = append(lines, s)
	}

	if len(queryTokens) > 0 && len(lines) > 0 {
		qset := make(map[string]bool, len(queryTokens))
		for _, qt := range queryTokens {
			qset[qt] = true
		}
		bestLine := ""
		bestHits := 0
		for _, line := range lines {
			if strings.HasPrefix(line, "#") {
				continue
			}
			seen := make(map[string]bool)
			hits := 0
			for _, tok := range TokenizeBilingual(line) {
				if qset[tok] && !seen[tok] {
					seen[tok] = true
					hits++
				}
			}
			if hits > bestHits {
				bestHits = hits
				bestLine = line
			}
		}
		if bestLine != "" {
			clean := collapseSpaces(bestLine)
			if utf8.RuneCountInString(clean) <= maxLen {
				return clean
			}
			return strings.TrimRightFunc(truncateRunes(clean, maxLen-1), unicode.IsSpace) + "…"
		}
	}

	if fallback != "" {
		clean := collapseSpaces(fallback)
		if utf8.RuneCountInString(clean) <= maxLen {
			return clean
		}
		return strings.TrimRightFunc(truncateRunes(clean, maxLen-1), unicode.IsSpace) + "…"
	}
	return firstSummaryLine(body, maxLen)
}

func normalizeProjectName(projectDirOrName string) string {
	s := strings.TrimRight(strings.TrimSpace(projectDirOrName), `/\`)
	if s == "" {
		return ""
	}
	base := s
	if strings.ContainsAny(s, `/\`) {
		base = filepath.Base(strings.ReplaceAll(s, `\`, "/"))
	}
	return strings.TrimSpace(worktreeSuffixRe.ReplaceAllString(base, ""))
}

func projectAliases(projectDirOrName string) map[string]bool {
	base := normalizeProjectName(projectDirOrName)
	if base == "" {
		return nil
	}
	low := strings.ToLower(base)
	compact := compactSepRe.ReplaceAllString(low, "")
	aliases := map[string]bool{}
	if low != "" {
		aliases[low] = true
	}
	if compact != "" {
		aliases[compact] = true
	}
	for _, key := range []string{low, compact} {
		if list, ok := defaultProjectAliases[key]; ok {
			for _, a := range list {
				al := strings.ToLower(a)
				if al != "" {
					aliases[al] = true
				}
				if ac := compactSepRe.ReplaceAllString(al, ""); ac != "" {
					aliases[ac] = true
				}
			}
		}
	}
	if strings.Contains(low, "-") {
		aliases[strings.ReplaceAll(low, "-", "_")] = true
	}
	if strings.Contains(low, "_") {
		aliases[strings.ReplaceAll(low, "_", "-")] = true
	}
	return aliases
}

type rawLink struct {
	kind   string
	target string
}

func extractRawLinks(body string, fmRelated []string) []rawLink {
	var links []rawLink
	seen := make(map[rawLink]bool)
	add := func(kind, target string) {
		t := strings.TrimSpace(target)
		if t == "" {
			return
		}
		rl := rawLink{kind: kind, target: t}
		if !seen[rl] {
			seen[rl] = true
			links = append(links, rl)
		}
	}

	for _, rel := range fmRelated {
		add("frontmatter", rel)
	}

	scrubbed := codeFenceRe.ReplaceAllString(body, "")
	for _, m := range wikilinkRe.FindAllStringSubmatch(scrubbed, -1) {
		add("wikilink", m[1])
	}
	for _, loc := range mdLinkCoreRe.FindAllStringSubmatchIndex(scrubbed, -1) {
		if loc[0] > 0 && scrubbed[loc[0]-1] == '!' {
			continue
		}
		target := strings.TrimSpace(scrubbed[loc[4]:loc[5]])
		if target == "" || hasAnyPrefix(target, "#", "http://", "https://", "mailto:", "file://", "/") {
			continue
		}
		targetNoAnchor, _, _ := strings.Cut(target, "#")
		targetNoAnchor = strings.TrimSpace(targetNoAnchor)
		if targetNoAnchor == "" || !strings.HasSuffix(strings.ToLower(targetNoAnchor), ".md") {
			continue
		}
		add("markdown_link", targetNoAnchor)
	}
	return links
}

// SanitizeSlug validates and normalizes a memory slug (without `.md`).
func SanitizeSlug(slug string) (string, error) {
	s := strings.TrimSpace(slug)
	if strings.HasSuffix(strings.ToLower(s), ".md") {
		s = s[:len(s)-3]
	}
	if s == "" ||
		s == "." || s == ".." ||
		strings.Contains(s, "..") ||
		strings.ContainsAny(s, `/\`+"\x00") ||
		!slugSafeRe.MatchString(s) {
		return "", &ValueError{Msg: "invalid memory slug: " + slug}
	}
	upper := strings.ToUpper(s)
	if upper == "INDEX" || upper == "MEMORY" || upper == "GEMINI" {
		return "", &ValueError{Msg: "reserved memory slug not allowed: " + slug}
	}
	return s, nil
}
