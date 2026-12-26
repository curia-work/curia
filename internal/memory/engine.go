package memory

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// SearchItem is a single ranked memory search or catalog result.
type SearchItem struct {
	Name        string   `json:"name"`
	File        string   `json:"file"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Type        string   `json:"type"`
	Tags        []string `json:"tags"`
	Related     []string `json:"related"`
	UpdatedAt   string   `json:"updated_at"`
	Score       float64  `json:"score"`
	Excerpt     string   `json:"excerpt"`
}

// BriefItem extends SearchItem with scope and selection reason for project briefs.
type BriefItem struct {
	Name        string   `json:"name"`
	File        string   `json:"file"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Type        string   `json:"type"`
	Tags        []string `json:"tags"`
	Related     []string `json:"related"`
	UpdatedAt   string   `json:"updated_at"`
	Score       float64  `json:"score"`
	Excerpt     string   `json:"excerpt"`
	Scope       []string `json:"scope"`
	Reason      string   `json:"reason"`
}

// ProjectBrief is the output of Engine.BuildProjectBrief.
type ProjectBrief struct {
	ProjectDir    string      `json:"project_dir"`
	Items         []BriefItem `json:"items"`
	MarkdownBrief string      `json:"markdown_brief"`
}

// BrokenLink records an unresolved index, frontmatter, wikilink, or markdown link.
type BrokenLink struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Kind   string `json:"kind"`
}

// DuplicatePair records two memories whose body shingles exceed the Jaccard threshold.
type DuplicatePair struct {
	Files      [2]string `json:"files"`
	Titles     [2]string `json:"titles"`
	Similarity float64   `json:"similarity"`
}

// HealthReport is the output of Engine.InspectHealth.
type HealthReport struct {
	Total       int             `json:"total"`
	Indexed     int             `json:"indexed"`
	Orphans     []string        `json:"orphans"`
	BrokenLinks []BrokenLink    `json:"broken_links"`
	Duplicates  []DuplicatePair `json:"duplicates"`
}

// CatalogResult is the output of Engine.QueryCatalog.
type CatalogResult struct {
	Items      []SearchItem   `json:"items"`
	Health     HealthReport   `json:"health"`
	Categories map[string]int `json:"categories"`
}

// RecordOptions configures Engine.RecordMemory.
type RecordOptions struct {
	Slug    string
	Title   string
	Summary string
	Body    string
	MemType string
	Tags    []string
	Related []string
	Scope   []string
}

// RecordResult is returned by Engine.RecordMemory.
type RecordResult struct {
	Slug        string   `json:"slug"`
	File        string   `json:"file"`
	Path        string   `json:"path"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Type        string   `json:"type"`
	Tags        []string `json:"tags"`
	Related     []string `json:"related"`
	Indexed     bool     `json:"indexed"`
}

// RebuildResult is returned by Engine.RebuildIndex.
type RebuildResult struct {
	DryRun        bool     `json:"dry_run"`
	Changed       bool     `json:"changed"`
	TotalIndexed  int      `json:"total_indexed"`
	AddedOrphans  []string `json:"added_orphans"`
	RemovedBroken []string `json:"removed_broken"`
	BackupPath    *string  `json:"backup_path"`
	IndexPath     string   `json:"index_path"`
	Rendered      string   `json:"rendered"`
}

type memoryDoc struct {
	file        string
	path        string
	stem        string
	name        string
	title       string
	description string
	memType     string
	tags        []string
	scope       []string
	body        string
	mtime       float64
	updatedAt   string
	rawLinks    []rawLink
	related     []string
	indexed     bool
	indexSource string
	titleTokens []string
	tagTokens   []string
	bodyTokens  []string
	shingles    map[string]struct{}
}

func (d *memoryDoc) isGlobalScope() bool {
	for _, s := range d.scope {
		low := strings.ToLower(s)
		if low == "global" || low == "all" || low == "*" {
			return true
		}
	}
	return false
}

func (d *memoryDoc) explicitProjectScopes() map[string]bool {
	out := make(map[string]bool)
	for _, s := range d.scope {
		low := strings.ToLower(strings.TrimSpace(s))
		if low != "" && low != "global" && low != "all" && low != "*" && low != "local" && low != "default" {
			for a := range projectAliases(low) {
				out[a] = true
			}
		}
	}
	return out
}

type indexEntry struct {
	source      string
	title       string
	target      string
	filename    string
	description string
	rawLine     string
}

// Engine implements Curia's Structured Memory System v2 for <state_dir>/memory/.
type Engine struct {
	StateDir     string
	MemoryDir    string
	DupThreshold float64
	mu           sync.Mutex
}

// NewEngine creates a MemoryEngine rooted at stateDir/memory.
func NewEngine(stateDir string, dupThreshold float64) *Engine {
	if dupThreshold <= 0 {
		dupThreshold = 0.55
	}
	return &Engine{
		StateDir:     stateDir,
		MemoryDir:    filepath.Join(stateDir, "memory"),
		DupThreshold: dupThreshold,
	}
}

// NewEngineFromMemoryDir creates a MemoryEngine directly from an explicit memory directory.
func NewEngineFromMemoryDir(memoryDir string, dupThreshold float64) *Engine {
	if dupThreshold <= 0 {
		dupThreshold = 0.55
	}
	return &Engine{
		StateDir:     filepath.Dir(memoryDir),
		MemoryDir:    memoryDir,
		DupThreshold: dupThreshold,
	}
}

// IndexPath returns the canonical INDEX.md path.
func (e *Engine) IndexPath() string {
	return filepath.Join(e.MemoryDir, IndexFilename)
}

func (e *Engine) lockPath() string {
	return filepath.Join(e.MemoryDir, ".memory-engine.lock")
}

func isSymlink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func isSafeRegularFile(path, baseDir string) bool {
	if isForbiddenFilename(filepath.Base(path)) {
		return false
	}
	if isSymlink(baseDir) || isSymlink(path) {
		return false
	}
	rel, err := filepath.Rel(baseDir, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := baseDir
	for _, part := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, part)
		if isSymlink(cur) {
			return false
		}
	}
	resolvedBase, err1 := filepath.EvalSymlinks(baseDir)
	resolvedPath, err2 := filepath.EvalSymlinks(path)
	if err1 != nil || err2 != nil {
		return false
	}
	relReal, err := filepath.Rel(resolvedBase, resolvedPath)
	if err != nil || relReal == ".." || strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
		return false
	}
	if isForbiddenFilename(filepath.Base(resolvedPath)) {
		return false
	}
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular()
}

func safeReadTextAndMtime(path, baseDir string) (string, float64, bool) {
	if !isSafeRegularFile(path, baseDir) {
		return "", 0, false
	}
	rel, err := filepath.Rel(baseDir, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", 0, false
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return "", 0, false
	}
	defer root.Close()
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return "", 0, false
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", 0, false
	}
	mtime := float64(st.ModTime().UnixNano()) / 1e9
	return string(b), mtime, true
}

func atomicWriteText(path, content, baseDir string) error {
	if isForbiddenFilename(filepath.Base(path)) {
		return &ValueError{Msg: "refusing to write forbidden file: " + filepath.Base(path)}
	}
	if isSymlink(path) {
		return &ValueError{Msg: "refusing to write symlink target: " + path}
	}
	if baseDir != "" {
		if isSymlink(baseDir) {
			return &ValueError{Msg: "refusing to write inside symlinked directory: " + baseDir}
		}
		rel, err := filepath.Rel(baseDir, path)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return &ValueError{Msg: "refusing to write outside base_dir: " + path}
		}
		parts := strings.Split(rel, string(filepath.Separator))
		cur := baseDir
		for _, part := range parts[:len(parts)-1] {
			cur = filepath.Join(cur, part)
			if isSymlink(cur) {
				return &ValueError{Msg: "refusing to traverse symlinked directory: " + cur}
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.%d.%s.tmp", filepath.Base(path), os.Getpid(), hex.EncodeToString(rnd[:])))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(content)
	var serr error
	if werr == nil {
		serr = f.Sync()
	}
	cerr := f.Close()
	if werr != nil || serr != nil || cerr != nil {
		_ = os.Remove(tmp)
		if werr != nil {
			return werr
		}
		if serr != nil {
			return serr
		}
		return cerr
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(path, 0o600)
	return nil
}

func (e *Engine) withLock(fn func() error) error {
	if isSymlink(e.MemoryDir) {
		return &ValueError{Msg: "refusing to lock symlinked memory_dir: " + e.MemoryDir}
	}
	if err := os.MkdirAll(e.MemoryDir, 0o755); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	lp := e.lockPath()
	if isSymlink(lp) {
		return &ValueError{Msg: "refusing to open symlinked lock file: " + lp}
	}
	fd, err := syscall.Open(lp, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(fd, unix.LOCK_UN) }()
	return fn()
}

func (e *Engine) readIndexEntries() (map[string]indexEntry, []indexEntry) {
	byFile := make(map[string]indexEntry)
	var all []indexEntry
	if isSymlink(e.MemoryDir) {
		return byFile, all
	}
	st, err := os.Stat(e.MemoryDir)
	if err != nil || !st.IsDir() {
		return byFile, all
	}
	for _, idxName := range []string{IndexFilename, LegacyIndexFilename} {
		idxPath := filepath.Join(e.MemoryDir, idxName)
		text, _, ok := safeReadTextAndMtime(idxPath, e.MemoryDir)
		if !ok {
			continue
		}
		for _, rawLine := range splitLines(text) {
			s := strings.TrimSpace(rawLine)
			m := memoryLinkRe.FindStringSubmatch(s)
			if m == nil {
				continue
			}
			title := strings.TrimSpace(m[1])
			target := strings.TrimSpace(m[2])
			desc := strings.TrimSpace(m[3])
			targetClean, _, _ := strings.Cut(target, "#")
			targetClean = strings.TrimSpace(targetClean)
			fname := filepath.Base(targetClean)
			if isForbiddenFilename(fname) {
				continue
			}
			ent := indexEntry{
				source:      idxName,
				title:       title,
				target:      targetClean,
				filename:    fname,
				description: desc,
				rawLine:     s,
			}
			all = append(all, ent)
			if _, exists := byFile[fname]; !exists {
				byFile[fname] = ent
			}
		}
	}
	return byFile, all
}

func isoFromMtime(mtime float64) string {
	return time.Unix(int64(mtime), 0).UTC().Format("2006-01-02T15:04:05Z")
}

func (e *Engine) loadCorpus() ([]*memoryDoc, map[string]indexEntry, []indexEntry, []BrokenLink) {
	indexByFile, allIndexEntries := e.readIndexEntries()
	var docs []*memoryDoc
	brokenLinks := make([]BrokenLink, 0)

	if isSymlink(e.MemoryDir) {
		return docs, indexByFile, allIndexEntries, brokenLinks
	}
	dirEntries, err := os.ReadDir(e.MemoryDir)
	if err != nil {
		return docs, indexByFile, allIndexEntries, brokenLinks
	}
	var mdNames []string
	for _, de := range dirEntries {
		name := de.Name()
		if !strings.HasSuffix(name, ".md") || strings.HasPrefix(name, ".") || isIndexFilename(name) || isForbiddenFilename(name) {
			continue
		}
		mdNames = append(mdNames, name)
	}
	sort.Strings(mdNames)

	for _, name := range mdNames {
		p := filepath.Join(e.MemoryDir, name)
		text, mtime, ok := safeReadTextAndMtime(p, e.MemoryDir)
		if !ok {
			continue
		}
		fm, body := ParseFrontmatter(text)
		idxEntry, indexed := indexByFile[name]
		stem := strings.TrimSuffix(name, ".md")
		fmName := strings.TrimSpace(stringifyAny(fm["name"]))
		fmTitle := strings.TrimSpace(stringifyAny(fm["title"]))
		heading := firstHeading(body)

		memName := fmName
		if memName == "" && indexed {
			memName = idxEntry.title
		}
		if memName == "" {
			memName = heading
		}
		if memName == "" {
			memName = stem
		}

		title := fmTitle
		if title == "" && indexed {
			title = idxEntry.title
		}
		if title == "" {
			title = heading
		}
		if title == "" {
			title = fmName
		}
		if title == "" {
			title = stem
		}

		desc := strings.TrimSpace(stringifyAny(fm["description"]))
		if desc == "" && indexed {
			desc = idxEntry.description
		}
		if desc == "" {
			desc = firstSummaryLine(body, 160)
		}

		memType := inferType(fm["type"], stem)
		tags := normalizeStrList(fm["tags"])
		scope := normalizeStrList(fm["scope"])
		fmRelated := normalizeStrList(fm["related"])
		rawLinks := extractRawLinks(body, fmRelated)

		titleBlob := fmt.Sprintf("%s %s %s %s", stem, memName, title, desc)
		tagParts := make([]string, 0, 1+len(tags)+len(scope))
		tagParts = append(tagParts, memType)
		tagParts = append(tagParts, tags...)
		tagParts = append(tagParts, scope...)
		tagBlob := strings.Join(tagParts, " ")

		idxSrc := ""
		if indexed {
			idxSrc = idxEntry.source
		}
		docs = append(docs, &memoryDoc{
			file:        name,
			path:        p,
			stem:        stem,
			name:        memName,
			title:       title,
			description: desc,
			memType:     memType,
			tags:        tags,
			scope:       scope,
			body:        body,
			mtime:       mtime,
			updatedAt:   isoFromMtime(mtime),
			rawLinks:    rawLinks,
			related:     []string{},
			indexed:     indexed,
			indexSource: idxSrc,
			titleTokens: TokenizeBilingual(titleBlob),
			tagTokens:   TokenizeBilingual(tagBlob),
			bodyTokens:  TokenizeBilingual(body),
			shingles:    BodyShingles(body),
		})
	}

	byFilename := make(map[string]*memoryDoc, len(docs))
	byStem := make(map[string]*memoryDoc, len(docs))
	byNorm := make(map[string]*memoryDoc, len(docs))
	byName := make(map[string]*memoryDoc, len(docs))
	for _, d := range docs {
		byFilename[strings.ToLower(d.file)] = d
		byStem[strings.ToLower(d.stem)] = d
		byNorm[normStemSepRe.ReplaceAllString(strings.ToLower(d.stem), "-")] = d
		byName[strings.ToLower(d.name)] = d
	}

	resolveTarget := func(rawTarget string) *memoryDoc {
		cleaned := strings.TrimSpace(rawTarget)
		if cleaned == "" {
			return nil
		}
		fname := strings.ToLower(filepath.Base(cleaned))
		if d, ok := byFilename[fname]; ok {
			return d
		}
		stemCand := strings.TrimSuffix(fname, ".md")
		if d, ok := byStem[stemCand]; ok {
			return d
		}
		normCand := normStemSepRe.ReplaceAllString(stemCand, "-")
		if d, ok := byNorm[normCand]; ok {
			return d
		}
		if d, ok := byName[strings.ToLower(cleaned)]; ok {
			return d
		}
		return nil
	}

	seenBroken := make(map[BrokenLink]bool)
	for _, entry := range allIndexEntries {
		if _, ok := byFilename[strings.ToLower(entry.filename)]; !ok {
			bl := BrokenLink{Source: entry.source, Target: entry.target, Kind: "index"}
			if !seenBroken[bl] {
				seenBroken[bl] = true
				brokenLinks = append(brokenLinks, bl)
			}
		}
	}

	adj := make(map[string]map[string]bool)
	for _, d := range docs {
		for _, rl := range d.rawLinks {
			fnameCheck := filepath.Base(rl.target)
			if isIndexFilename(fnameCheck) || isForbiddenFilename(fnameCheck) {
				continue
			}
			targetDoc := resolveTarget(rl.target)
			if targetDoc == nil {
				bl := BrokenLink{Source: d.file, Target: rl.target, Kind: rl.kind}
				if !seenBroken[bl] {
					seenBroken[bl] = true
					brokenLinks = append(brokenLinks, bl)
				}
			} else if targetDoc.file != d.file {
				if adj[d.stem] == nil {
					adj[d.stem] = make(map[string]bool)
				}
				if adj[targetDoc.stem] == nil {
					adj[targetDoc.stem] = make(map[string]bool)
				}
				adj[d.stem][targetDoc.stem] = true
				adj[targetDoc.stem][d.stem] = true
			}
		}
	}

	for _, d := range docs {
		if neighbors := adj[d.stem]; len(neighbors) > 0 {
			rel := make([]string, 0, len(neighbors))
			for n := range neighbors {
				rel = append(rel, n)
			}
			sort.Strings(rel)
			d.related = rel
		}
	}
	return docs, indexByFile, allIndexEntries, brokenLinks
}

func projectMatchStrength(doc *memoryDoc, aliases map[string]bool) float64 {
	if len(aliases) == 0 {
		return 0.0
	}
	// 1. Explicit frontmatter scope match
	for s := range doc.explicitProjectScopes() {
		if aliases[s] {
			return 3.0
		}
	}
	// 2. Tag / filename / stem match
	tagAndFile := make(map[string]bool, len(doc.tags)+2)
	for _, t := range doc.tags {
		tagAndFile[strings.ToLower(t)] = true
	}
	lowStem := strings.ToLower(doc.stem)
	tagAndFile[lowStem] = true
	tagAndFile[normStemSepRe.ReplaceAllString(lowStem, "")] = true
	for a := range aliases {
		if tagAndFile[a] {
			return 2.2
		}
		for t := range tagAndFile {
			if strings.Contains(t, a) {
				return 2.2
			}
		}
	}
	// 3. Title / name / description match
	headerLow := strings.ToLower(fmt.Sprintf("%s %s %s", doc.name, doc.title, doc.description))
	headerCompact := normStemSepRe.ReplaceAllString(headerLow, "")
	for a := range aliases {
		if utf8.RuneCountInString(a) >= 2 && (strings.Contains(headerLow, a) || strings.Contains(headerCompact, a)) {
			return 1.6
		}
	}
	// 4. Body mention
	bodyLow := strings.ToLower(doc.body)
	for a := range aliases {
		if utf8.RuneCountInString(a) >= 3 && strings.Contains(bodyLow, a) {
			return 0.8
		}
	}
	return 0.0
}

func bm25FieldScores(docs []*memoryDoc, queryTokens []string, fieldGetter func(*memoryDoc) []string) map[string]float64 {
	const k1 = 1.5
	const b = 0.75
	nDocs := len(docs)
	if nDocs == 0 || len(queryTokens) == 0 {
		return nil
	}
	seenQ := make(map[string]bool, len(queryTokens))
	var qTerms []string
	for _, t := range queryTokens {
		if !seenQ[t] {
			seenQ[t] = true
			qTerms = append(qTerms, t)
		}
	}

	docTFs := make(map[string]map[string]int, nDocs)
	docLens := make(map[string]int, nDocs)
	df := make(map[string]int)
	totalLen := 0
	for _, d := range docs {
		toks := fieldGetter(d)
		tf := make(map[string]int, len(toks))
		for _, tok := range toks {
			tf[tok]++
		}
		docTFs[d.stem] = tf
		docLens[d.stem] = len(toks)
		totalLen += len(toks)
		for tok := range tf {
			df[tok]++
		}
	}
	avgDL := float64(totalLen) / float64(nDocs)
	scores := make(map[string]float64, nDocs)
	if avgDL <= 0 {
		return scores
	}
	for _, d := range docs {
		tf := docTFs[d.stem]
		dl := float64(docLens[d.stem])
		s := 0.0
		for _, t := range qTerms {
			f := tf[t]
			if f <= 0 {
				continue
			}
			nt := float64(df[t])
			idf := math.Log(1.0 + (float64(nDocs)-nt+0.5)/(nt+0.5))
			denom := float64(f) + k1*(1.0-b+b*(dl/avgDL))
			s += idf * ((float64(f) * (k1 + 1.0)) / denom)
		}
		scores[d.stem] = s
	}
	return scores
}

func scoreDocuments(docs []*memoryDoc, query, project string) map[string]float64 {
	if len(docs) == 0 {
		return map[string]float64{}
	}
	qClean := strings.TrimSpace(query)
	var qTokens []string
	if qClean != "" {
		qTokens = TokenizeBilingual(qClean)
	}
	projAliases := projectAliases(project)

	baseScores := make(map[string]float64, len(docs))
	if len(qTokens) > 0 {
		bodyS := bm25FieldScores(docs, qTokens, func(d *memoryDoc) []string { return d.bodyTokens })
		titleS := bm25FieldScores(docs, qTokens, func(d *memoryDoc) []string { return d.titleTokens })
		tagS := bm25FieldScores(docs, qTokens, func(d *memoryDoc) []string { return d.tagTokens })
		qLow := strings.ToLower(qClean)
		qRuneLen := utf8.RuneCountInString(qLow)
		for _, d := range docs {
			raw := 1.0*bodyS[d.stem] + 2.2*titleS[d.stem] + 2.5*tagS[d.stem]
			if qRuneLen >= 2 {
				hdr := strings.ToLower(fmt.Sprintf("%s %s %s %s", d.stem, d.name, d.title, d.description))
				if strings.Contains(hdr, qLow) {
					raw += 2.0
				} else if strings.Contains(strings.ToLower(d.body), qLow) {
					raw += 0.8
				}
			}
			if raw > 0 {
				if d.memType == "feedback" {
					raw *= 1.28
				} else if d.memType == "preference" || d.memType == "architecture" {
					raw *= 1.08
				}
			}
			baseScores[d.stem] = raw
		}
	}

	if len(projAliases) > 0 {
		for _, d := range docs {
			ps := projectMatchStrength(d, projAliases)
			if ps > 0 {
				if qClean != "" {
					if baseScores[d.stem] > 0 {
						baseScores[d.stem] += ps * 0.6
					}
				} else {
					mult := 1.0
					if d.memType == "feedback" {
						mult = 1.25
					}
					baseScores[d.stem] += ps * mult
				}
			}
		}
	}

	finalScores := make(map[string]float64, len(docs))
	for _, d := range docs {
		finalScores[d.stem] = baseScores[d.stem]
	}
	if len(qTokens) > 0 {
		docByStem := make(map[string]*memoryDoc, len(docs))
		for _, d := range docs {
			docByStem[d.stem] = d
		}
		for _, d := range docs {
			s := baseScores[d.stem]
			if s <= 0 || len(d.related) == 0 {
				continue
			}
			damp := 0.25 / math.Sqrt(float64(len(d.related)))
			spread := s * damp
			for _, neighborStem := range d.related {
				if _, ok := docByStem[neighborStem]; ok {
					finalScores[neighborStem] += spread
				}
			}
		}
	}
	return finalScores
}

func round4(v float64) float64 {
	return math.RoundToEven(v*10000.0) / 10000.0
}

func docToSearchItem(d *memoryDoc, score float64, queryTokens []string) SearchItem {
	tags := make([]string, len(d.tags))
	copy(tags, d.tags)
	related := make([]string, len(d.related))
	copy(related, d.related)
	return SearchItem{
		Name:        d.name,
		File:        d.file,
		Title:       d.title,
		Description: d.description,
		Type:        d.memType,
		Tags:        tags,
		Related:     related,
		UpdatedAt:   d.updatedAt,
		Score:       round4(score),
		Excerpt:     extractExcerpt(d.body, queryTokens, d.description, 180),
	}
}

func (e *Engine) searchLoaded(docs []*memoryDoc, query, project, memType string, limit int) []SearchItem {
	if len(docs) == 0 {
		return []SearchItem{}
	}
	qClean := strings.TrimSpace(query)
	var qTokens []string
	if qClean != "" {
		qTokens = TokenizeBilingual(qClean)
	}
	projAliases := projectAliases(project)
	wantType := strings.ToLower(strings.TrimSpace(memType))
	scores := scoreDocuments(docs, qClean, project)

	type scoredDoc struct {
		doc   *memoryDoc
		score float64
	}
	var matched []scoredDoc
	for _, d := range docs {
		if wantType != "" && strings.ToLower(d.memType) != wantType {
			continue
		}
		if len(projAliases) > 0 && projectMatchStrength(d, projAliases) <= 0.0 {
			continue
		}
		sc := scores[d.stem]
		if qClean != "" && sc <= 0.0 {
			continue
		}
		matched = append(matched, scoredDoc{doc: d, score: sc})
	}

	if qClean != "" || len(projAliases) > 0 {
		sort.Slice(matched, func(i, j int) bool {
			if matched[i].score != matched[j].score {
				return matched[i].score > matched[j].score
			}
			fi := 1
			if matched[i].doc.memType == "feedback" {
				fi = 0
			}
			fj := 1
			if matched[j].doc.memType == "feedback" {
				fj = 0
			}
			if fi != fj {
				return fi < fj
			}
			if matched[i].doc.mtime != matched[j].doc.mtime {
				return matched[i].doc.mtime > matched[j].doc.mtime
			}
			return matched[i].doc.file < matched[j].doc.file
		})
	} else {
		sort.Slice(matched, func(i, j int) bool {
			fi := 1
			if matched[i].doc.memType == "feedback" {
				fi = 0
			}
			fj := 1
			if matched[j].doc.memType == "feedback" {
				fj = 0
			}
			if fi != fj {
				return fi < fj
			}
			if matched[i].doc.mtime != matched[j].doc.mtime {
				return matched[i].doc.mtime > matched[j].doc.mtime
			}
			return matched[i].doc.file < matched[j].doc.file
		})
	}

	if limit > 0 && len(matched) > limit {
		matched = matched[:limit]
	}
	out := make([]SearchItem, len(matched))
	for i, m := range matched {
		out[i] = docToSearchItem(m.doc, m.score, qTokens)
	}
	return out
}

// Search executes hybrid bilingual BM25 + metadata boost + 1-hop graph retrieval.
func (e *Engine) Search(query, project, memType string, limit int) []SearchItem {
	docs, _, _, _ := e.loadCorpus()
	return e.searchLoaded(docs, query, project, memType, limit)
}

// BuildProjectBrief builds a compact, high-signal project memory brief for worker dispatch.
func (e *Engine) BuildProjectBrief(projectDir, prompt string, topK int) ProjectBrief {
	projName := normalizeProjectName(projectDir)
	projAliases := projectAliases(projectDir)
	if topK < 0 {
		topK = 0
	}
	docs, _, _, _ := e.loadCorpus()
	if len(docs) == 0 || topK == 0 {
		return ProjectBrief{
			ProjectDir:    projectDir,
			Items:         []BriefItem{},
			MarkdownBrief: "",
		}
	}

	promptClean := strings.TrimSpace(prompt)
	var promptTokens []string
	var promptScores map[string]float64
	if promptClean != "" {
		promptTokens = TokenizeBilingual(promptClean)
		promptScores = scoreDocuments(docs, promptClean, projName)
	}

	type cand struct {
		score  float64
		doc    *memoryDoc
		reason string
	}
	var globalCands, projectCands []cand
	for _, d := range docs {
		ps := projectMatchStrength(d, projAliases)
		qs := 0.0
		if promptScores != nil {
			qs = promptScores[d.stem]
		}
		explicitScopes := d.explicitProjectScopes()
		hasOverlap := false
		for s := range explicitScopes {
			if projAliases[s] {
				hasOverlap = true
				break
			}
		}
		otherScoped := len(explicitScopes) > 0 && !hasOverlap
		if otherScoped && qs <= 0.0 {
			continue
		}
		isGlobalRule := (d.isGlobalScope() && (d.memType == "feedback" || d.memType == "preference" || d.memType == "architecture")) ||
			(d.memType == "feedback" && len(explicitScopes) == 0 && ps == 0.0)

		if ps > 0.0 {
			fbBoost := 0.0
			if d.memType == "feedback" {
				fbBoost = 0.8
			}
			combined := ps*2.0 + qs*1.4 + fbBoost
			reason := "prompt_match"
			if ps >= 1.6 || qs <= 0.0 {
				reason = "project_match"
			}
			projectCands = append(projectCands, cand{score: combined, doc: d, reason: reason})
		} else if isGlobalRule {
			gBoost := 0.0
			if d.isGlobalScope() {
				gBoost = 0.8
			}
			combined := 2.0 + gBoost + qs*1.2
			globalCands = append(globalCands, cand{score: combined, doc: d, reason: "global_rule"})
		} else if qs > 0.0 && !otherScoped {
			projectCands = append(projectCands, cand{score: qs * 1.3, doc: d, reason: "prompt_match"})
		}
	}

	sortCands := func(list []cand) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].score != list[j].score {
				return list[i].score > list[j].score
			}
			if list[i].doc.mtime != list[j].doc.mtime {
				return list[i].doc.mtime > list[j].doc.mtime
			}
			return list[i].doc.file < list[j].doc.file
		})
	}
	sortCands(globalCands)
	sortCands(projectCands)

	var selected []cand
	seenFiles := make(map[string]bool)
	take := func(pool []cand, count int) {
		for _, item := range pool {
			if len(selected) >= topK || count <= 0 {
				break
			}
			if seenFiles[item.doc.file] {
				continue
			}
			seenFiles[item.doc.file] = true
			selected = append(selected, item)
			count--
		}
	}

	if len(globalCands) > 0 && len(projectCands) > 0 {
		gq := topK / 3
		if gq < 1 {
			gq = 1
		}
		if gq > len(globalCands) {
			gq = len(globalCands)
		}
		pq := topK - gq
		take(globalCands, gq)
		take(projectCands, pq)
		var rem []cand
		for _, x := range projectCands {
			if !seenFiles[x.doc.file] {
				rem = append(rem, x)
			}
		}
		for _, x := range globalCands {
			if !seenFiles[x.doc.file] {
				rem = append(rem, x)
			}
		}
		sortCands(rem)
		take(rem, topK-len(selected))
	} else {
		merged := make([]cand, 0, len(projectCands)+len(globalCands))
		merged = append(merged, projectCands...)
		merged = append(merged, globalCands...)
		sortCands(merged)
		take(merged, topK)
	}

	items := make([]BriefItem, 0, len(selected))
	for _, s := range selected {
		base := docToSearchItem(s.doc, s.score, promptTokens)
		sc := make([]string, len(s.doc.scope))
		copy(sc, s.doc.scope)
		items = append(items, BriefItem{
			Name:        base.Name,
			File:        base.File,
			Title:       base.Title,
			Description: base.Description,
			Type:        base.Type,
			Tags:        base.Tags,
			Related:     base.Related,
			UpdatedAt:   base.UpdatedAt,
			Score:       base.Score,
			Excerpt:     base.Excerpt,
			Scope:       sc,
			Reason:      s.reason,
		})
	}

	var mdLines []string
	if len(items) > 0 {
		headerName := projName
		if headerName == "" {
			headerName = projectDir
		}
		if headerName == "" {
			headerName = "workspace"
		}
		mdLines = append(mdLines, fmt.Sprintf("## Memory Brief (%s)", headerName), "")
		var globalItems, otherItems []BriefItem
		for _, it := range items {
			if it.Reason == "global_rule" {
				globalItems = append(globalItems, it)
			} else {
				otherItems = append(otherItems, it)
			}
		}
		if len(globalItems) > 0 {
			mdLines = append(mdLines, "### Global Hard Rules")
			for _, it := range globalItems {
				summary := it.Description
				if summary == "" {
					summary = it.Excerpt
				}
				mdLines = append(mdLines, fmt.Sprintf("- **[%s] %s** (`%s`): %s", it.Type, it.Title, it.File, summary))
			}
			mdLines = append(mdLines, "")
		}
		if len(otherItems) > 0 {
			mdLines = append(mdLines, "### Project & Task Context")
			for _, it := range otherItems {
				summary := it.Description
				if summary == "" {
					summary = it.Excerpt
				}
				mdLines = append(mdLines, fmt.Sprintf("- **[%s] %s** (`%s`): %s", it.Type, it.Title, it.File, summary))
			}
			mdLines = append(mdLines, "")
		}
	}

	return ProjectBrief{
		ProjectDir:    projectDir,
		Items:         items,
		MarkdownBrief: strings.TrimSpace(strings.Join(mdLines, "\n")),
	}
}

func (e *Engine) healthFromLoaded(docs []*memoryDoc, brokenLinks []BrokenLink) HealthReport {
	orphans := make([]string, 0)
	for _, d := range docs {
		if !d.indexed {
			orphans = append(orphans, d.file)
		}
	}
	sort.Strings(orphans)

	dups := make([]DuplicatePair, 0)
	for i := 0; i < len(docs); i++ {
		if len(docs[i].shingles) < 2 {
			continue
		}
		for j := i + 1; j < len(docs); j++ {
			if len(docs[j].shingles) < 2 {
				continue
			}
			sim := jaccard(docs[i].shingles, docs[j].shingles)
			if sim >= e.DupThreshold {
				dups = append(dups, DuplicatePair{
					Files:      [2]string{docs[i].file, docs[j].file},
					Titles:     [2]string{docs[i].title, docs[j].title},
					Similarity: round4(sim),
				})
			}
		}
	}
	sort.Slice(dups, func(i, j int) bool {
		if dups[i].Similarity != dups[j].Similarity {
			return dups[i].Similarity > dups[j].Similarity
		}
		if dups[i].Files[0] != dups[j].Files[0] {
			return dups[i].Files[0] < dups[j].Files[0]
		}
		return dups[i].Files[1] < dups[j].Files[1]
	})

	blCopy := make([]BrokenLink, len(brokenLinks))
	copy(blCopy, brokenLinks)
	return HealthReport{
		Total:       len(docs),
		Indexed:     len(docs) - len(orphans),
		Orphans:     orphans,
		BrokenLinks: blCopy,
		Duplicates:  dups,
	}
}

// InspectHealth audits memory health: orphans, dead links, and bilingual near-duplicates.
func (e *Engine) InspectHealth() HealthReport {
	docs, _, _, broken := e.loadCorpus()
	return e.healthFromLoaded(docs, broken)
}

// QueryCatalog returns items, health, and category counts aligning with GET /api/memory.
func (e *Engine) QueryCatalog(q, project, memType string, limit int) CatalogResult {
	if limit <= 0 {
		limit = 200
	}
	docs, _, _, broken := e.loadCorpus()
	cats := make(map[string]int)
	for _, d := range docs {
		cats[d.memType]++
	}
	return CatalogResult{
		Items:      e.searchLoaded(docs, q, project, memType, limit),
		Health:     e.healthFromLoaded(docs, broken),
		Categories: cats,
	}
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// RecordMemory atomically writes a normalized memory .md file and idempotently updates INDEX.md.
func (e *Engine) RecordMemory(opts RecordOptions) (RecordResult, error) {
	cleanSlug, err := SanitizeSlug(opts.Slug)
	if err != nil {
		return RecordResult{}, err
	}
	cleanTitle := collapseSpaces(opts.Title)
	if cleanTitle == "" {
		cleanTitle = cleanSlug
	}
	indexTitle := sanitizeIndexTitle(cleanTitle, cleanSlug)
	cleanSummary := collapseSpaces(opts.Summary)
	cleanType := strings.ToLower(strings.TrimSpace(opts.MemType))
	if cleanType == "" {
		cleanType = "feedback"
	}
	cleanTags := normalizeStrList(opts.Tags)
	cleanRelated := normalizeStrList(opts.Related)
	cleanScope := normalizeStrList(opts.Scope)

	filename := cleanSlug + ".md"
	targetPath := filepath.Join(e.MemoryDir, filename)

	fmLines := []string{
		"---",
		"name: " + jsonString(cleanSlug),
		"title: " + jsonString(cleanTitle),
		"description: " + jsonString(cleanSummary),
		"type: " + cleanType,
	}
	if len(cleanTags) > 0 {
		fmLines = append(fmLines, "tags: "+jsonString(cleanTags))
	}
	if len(cleanScope) == 1 {
		fmLines = append(fmLines, "scope: "+jsonString(cleanScope[0]))
	} else if len(cleanScope) > 1 {
		fmLines = append(fmLines, "scope: "+jsonString(cleanScope))
	}
	if len(cleanRelated) > 0 {
		fmLines = append(fmLines, "related: "+jsonString(cleanRelated))
	}
	fmLines = append(fmLines, "---")

	cleanBody := strings.TrimSpace(opts.Body)
	var content string
	if cleanBody != "" && !strings.HasPrefix(cleanBody, "# ") {
		content = strings.Join(fmLines, "\n") + "\n\n# " + cleanTitle + "\n\n" + cleanBody + "\n"
	} else if cleanBody != "" {
		content = strings.Join(fmLines, "\n") + "\n\n" + cleanBody + "\n"
	} else {
		content = strings.Join(fmLines, "\n") + "\n\n# " + cleanTitle + "\n"
	}

	indexLine := fmt.Sprintf("- [%s](%s)", indexTitle, filename)
	if cleanSummary != "" {
		indexLine = fmt.Sprintf("- [%s](%s) — %s", indexTitle, filename, cleanSummary)
	}

	err = e.withLock(func() error {
		if isSymlink(e.IndexPath()) {
			return &ValueError{Msg: "refusing to update symlinked index: " + e.IndexPath()}
		}
		if isSymlink(targetPath) {
			return &ValueError{Msg: "refusing to overwrite symlinked memory file: " + targetPath}
		}
		if err := atomicWriteText(targetPath, content, e.MemoryDir); err != nil {
			return err
		}
		return e.upsertIndexLine(filename, indexLine)
	})
	if err != nil {
		return RecordResult{}, err
	}
	return RecordResult{
		Slug:        cleanSlug,
		File:        filename,
		Path:        targetPath,
		Title:       cleanTitle,
		Description: cleanSummary,
		Type:        cleanType,
		Tags:        cleanTags,
		Related:     cleanRelated,
		Indexed:     true,
	}, nil
}

func (e *Engine) upsertIndexLine(filename, indexLine string) error {
	if isSymlink(e.MemoryDir) {
		return &ValueError{Msg: "refusing to update index inside symlinked memory_dir: " + e.MemoryDir}
	}
	idxPath := e.IndexPath()
	if isSymlink(idxPath) {
		return &ValueError{Msg: "refusing to update symlinked index: " + idxPath}
	}
	var existing []string
	if _, err := os.Stat(idxPath); err == nil {
		rawText, _, ok := safeReadTextAndMtime(idxPath, e.MemoryDir)
		if !ok {
			return &ValueError{Msg: "refusing to update unsafe index path: " + idxPath}
		}
		existing = splitLines(rawText)
	} else {
		existing = []string{"# Memory Index", ""}
	}

	var out []string
	replaced := false
	for _, raw := range existing {
		m := memoryLinkRe.FindStringSubmatch(strings.TrimSpace(raw))
		if m != nil {
			targetClean, _, _ := strings.Cut(m[2], "#")
			if filepath.Base(strings.TrimSpace(targetClean)) == filename {
				if !replaced {
					out = append(out, indexLine)
					replaced = true
				}
				continue
			}
		}
		out = append(out, raw)
	}
	if !replaced {
		out = append(out, indexLine)
	}
	rendered := strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n"
	return atomicWriteText(idxPath, rendered, e.MemoryDir)
}

// RebuildIndex losslessly rebuilds INDEX.md, adopting orphans and pruning dead links.
func (e *Engine) RebuildIndex(dryRun, backup bool) (RebuildResult, error) {
	if isSymlink(e.MemoryDir) {
		return RebuildResult{}, &ValueError{Msg: "refusing to rebuild index in symlinked memory_dir: " + e.MemoryDir}
	}
	idxPath := e.IndexPath()
	if isSymlink(idxPath) {
		return RebuildResult{}, &ValueError{Msg: "refusing to rebuild symlinked index: " + idxPath}
	}
	if _, err := os.Stat(idxPath); err == nil && !isSafeRegularFile(idxPath, e.MemoryDir) {
		return RebuildResult{}, &ValueError{Msg: "refusing to rebuild unsafe index path: " + idxPath}
	}

	var res RebuildResult
	work := func() error {
		if isSymlink(idxPath) {
			return &ValueError{Msg: "refusing to rebuild symlinked index: " + idxPath}
		}
		docs, _, allIndexEntries, _ := e.loadCorpus()
		diskFiles := make(map[string]bool, len(docs))
		for _, d := range docs {
			diskFiles[d.file] = true
		}

		addedOrphans := make([]string, 0)
		for _, d := range docs {
			if !d.indexed {
				addedOrphans = append(addedOrphans, d.file)
			}
		}
		sort.Strings(addedOrphans)

		removedSet := make(map[string]bool)
		for _, ent := range allIndexEntries {
			if !diskFiles[ent.filename] {
				removedSet[ent.target] = true
			}
		}
		removedBroken := make([]string, 0, len(removedSet))
		for t := range removedSet {
			removedBroken = append(removedBroken, t)
		}
		sort.Strings(removedBroken)

		byType := make(map[string][]*memoryDoc)
		for _, d := range docs {
			byType[d.memType] = append(byType[d.memType], d)
		}

		isCanonical := make(map[string]bool, len(canonicalTypes))
		var orderedTypes []string
		for _, t := range canonicalTypes {
			isCanonical[t] = true
			if len(byType[t]) > 0 {
				orderedTypes = append(orderedTypes, t)
			}
		}
		var extraTypes []string
		for t := range byType {
			if !isCanonical[t] {
				extraTypes = append(extraTypes, t)
			}
		}
		sort.Strings(extraTypes)
		orderedTypes = append(orderedTypes, extraTypes...)

		lines := []string{"# Memory Index", ""}
		for _, mtype := range orderedTypes {
			heading, ok := typeDisplayHeadings[mtype]
			if !ok {
				heading = titleWords(strings.ReplaceAll(mtype, "_", " "))
			}
			lines = append(lines, "## "+heading, "")
			group := byType[mtype]
			sort.Slice(group, func(i, j int) bool { return group[i].file < group[j].file })
			for _, d := range group {
				idxTitle := sanitizeIndexTitle(d.title, d.stem)
				desc := collapseSpaces(d.description)
				if desc != "" {
					lines = append(lines, fmt.Sprintf("- [%s](%s) — %s", idxTitle, d.file, desc))
				} else {
					lines = append(lines, fmt.Sprintf("- [%s](%s)", idxTitle, d.file))
				}
			}
			lines = append(lines, "")
		}

		rendered := strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
		prevText := ""
		hasExisting := false
		if _, err := os.Stat(idxPath); err == nil {
			hasExisting = true
			txt, _, ok := safeReadTextAndMtime(idxPath, e.MemoryDir)
			if !ok {
				return &ValueError{Msg: "refusing to read unsafe index path: " + idxPath}
			}
			prevText = txt
		}
		changed := rendered != prevText

		var backupPath *string
		if !dryRun && changed {
			if backup && hasExisting {
				stamp := time.Now().UTC().Format("20060102T150405Z")
				bak := filepath.Join(e.MemoryDir, fmt.Sprintf("%s.bak.%s", IndexFilename, stamp))
				suffix := 2
				for {
					if _, err := os.Lstat(bak); os.IsNotExist(err) {
						break
					}
					bak = filepath.Join(e.MemoryDir, fmt.Sprintf("%s.bak.%s.%d", IndexFilename, stamp, suffix))
					suffix++
				}
				if err := atomicWriteText(bak, prevText, e.MemoryDir); err != nil {
					return err
				}
				bp := bak
				backupPath = &bp
			}
			if err := atomicWriteText(idxPath, rendered, e.MemoryDir); err != nil {
				return err
			}
		}

		res = RebuildResult{
			DryRun:        dryRun,
			Changed:       changed,
			TotalIndexed:  len(docs),
			AddedOrphans:  addedOrphans,
			RemovedBroken: removedBroken,
			BackupPath:    backupPath,
			IndexPath:     idxPath,
			Rendered:      rendered,
		}
		return nil
	}

	if dryRun {
		if _, err := os.Stat(e.MemoryDir); os.IsNotExist(err) {
			if err := work(); err != nil {
				return RebuildResult{}, err
			}
			return res, nil
		}
	}
	if err := e.withLock(work); err != nil {
		return RebuildResult{}, err
	}
	return res, nil
}

func titleWords(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + strings.ToLower(w[1:])
		}
	}
	return strings.Join(words, " ")
}
