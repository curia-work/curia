package distill

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/usage"
	_ "modernc.org/sqlite"
)

// SessionCandidate describes a discovered transcript source to extract.
type SessionCandidate struct {
	SessionID string
	Source    string // "agy" | "claude" | "report"
	Kind      string // "secretary" | "discuss"
	Label     string
	Path      string
	ModTime   time.Time
}

// InboxMessage represents a user-originated offline inbox message.
type InboxMessage struct {
	Timestamp time.Time
	RawTS     string
	Text      string
	Source    string
}

var (
	claudeProjectSanitizeRe = regexp.MustCompile(`[^A-Za-z0-9]`)
	safeSIDRe               = regexp.MustCompile(`^[A-Za-z0-9._:@-]+$`)
	historyDatePrefixRe     = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})`)
	historyMonthDirRe       = regexp.MustCompile(`^(\d{4}-\d{2})$`)

	workerPromptMarkers = []string{
		"# 你是 Curia worker",
		"You are a Curia worker",
	}

	secretaryPromptMarkers = []string{
		"# 你是 Curia 秘书",
		"You are the Curia secretary",
		"[curia] 秘书启动",
		"[curia] 秘书会话启动",
		"[curia] Secretary started",
	}
)

func hasAnyMarker(s string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func claudeProjectDir(claudeDir, cwd string) string {
	return filepath.Join(claudeDir, "projects", claudeProjectSanitizeRe.ReplaceAllString(cwd, "-"))
}

func isSafeSID(sid string) bool {
	return sid != "" && sid != "." && sid != ".." && !strings.Contains(sid, "..") && safeSIDRe.MatchString(sid)
}

func resolveNoEscape(path, root string) (string, os.FileInfo, bool) {
	if path == "" || root == "" {
		return "", nil, false
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", nil, false
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		realRoot = absRoot
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil, false
	}
	rel, err := filepath.Rel(realRoot, realPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", nil, false
	}
	st, err := os.Stat(realPath)
	if err != nil {
		return "", nil, false
	}
	return filepath.Clean(realPath), st, true
}

func isRegularNoEscape(path, root string) (string, os.FileInfo, bool) {
	p, st, ok := resolveNoEscape(path, root)
	if !ok || !st.Mode().IsRegular() {
		return "", nil, false
	}
	return p, st, true
}

func isDirNoEscape(path, root string) (string, bool) {
	p, st, ok := resolveNoEscape(path, root)
	if !ok || !st.IsDir() {
		return "", false
	}
	return p, true
}

type workerIndex struct {
	workerSIDs      map[string]bool
	workerNames     map[string]bool
	discussSessions []SessionCandidate
}

func buildWorkerIndex(home, agyDir, claudeDir, secretaryName string, since time.Time, includeDiscuss bool) *workerIndex {
	idx := &workerIndex{
		workerSIDs:  make(map[string]bool),
		workerNames: make(map[string]bool),
	}
	if secretaryName == "" {
		secretaryName = "secretary"
	}
	seenDiscuss := make(map[string]bool)

	addDiscuss := func(name, agent, sid, transcriptPath string) {
		if !includeDiscuss || name == "" {
			return
		}
		key := sid
		if key == "" {
			key = "worker:" + name
		}
		if seenDiscuss[key] {
			return
		}
		eng := strings.ToLower(strings.TrimSpace(agent))
		if eng == "" {
			eng = "claude"
		}
		var resolved string
		var st os.FileInfo
		var ok bool
		if transcriptPath != "" {
			for _, root := range []string{agyDir, claudeDir, home} {
				if p, info, good := isRegularNoEscape(transcriptPath, root); good {
					resolved, st, ok = p, info, true
					break
				}
			}
		}
		if !ok && isSafeSID(sid) {
			switch eng {
			case "agy":
				if agyDir != "" {
					cand := filepath.Join(agyDir, "brain", sid, ".system_generated", "logs", "transcript.jsonl")
					resolved, st, ok = isRegularNoEscape(cand, agyDir)
				}
			case "claude":
				if claudeDir != "" {
					resolved, st, ok = findClaudeTranscriptBySID(claudeDir, sid)
				}
			}
		}
		if !ok {
			// Fallback to reports/<worker>.log if present and recent.
			rep := filepath.Join(home, "reports", name+".log")
			if p, info, good := isRegularNoEscape(rep, home); good {
				if since.IsZero() || !info.ModTime().Before(since) {
					seenDiscuss[key] = true
					idx.discussSessions = append(idx.discussSessions, SessionCandidate{
						SessionID: name,
						Source:    "report",
						Kind:      "discuss",
						Label:     "discuss:" + name,
						Path:      p,
						ModTime:   info.ModTime(),
					})
				}
			}
			return
		}
		if !since.IsZero() && st.ModTime().Before(since) {
			return
		}
		seenDiscuss[key] = true
		idx.discussSessions = append(idx.discussSessions, SessionCandidate{
			SessionID: sid,
			Source:    eng,
			Kind:      "discuss",
			Label:     "discuss:" + name,
			Path:      resolved,
			ModTime:   st.ModTime(),
		})
	}

	// 1. registry.json
	if raw, err := os.ReadFile(filepath.Join(home, "registry.json")); err == nil {
		var reg struct {
			Workers map[string]map[string]any `json:"workers"`
		}
		if json.Unmarshal(raw, &reg) == nil {
			for name, w := range reg.Workers {
				if name != "" && !strings.EqualFold(name, secretaryName) {
					idx.workerNames[strings.ToLower(name)] = true
				}
				sid := strings.TrimSpace(anyStr(w["session"]))
				if sid == "" {
					sid = strings.TrimSpace(anyStr(w["session_id"]))
				}
				if sid != "" {
					idx.workerSIDs[sid] = true
				}
				isDiscuss := strings.EqualFold(strings.TrimSpace(anyStr(w["mode"])), "discuss") ||
					strings.EqualFold(strings.TrimSpace(anyStr(w["status"])), "DISCUSS")
				if isDiscuss {
					addDiscuss(name, anyStr(w["agent"]), sid, anyStr(w["transcript_path"]))
				}
			}
		}
	}

	// 2. history/ archived workers (must not escape $CURIA_HOME)
	histRoot := filepath.Join(home, "history")
	histCutoff := time.Time{}
	if !since.IsZero() {
		sl := since.In(time.Local)
		histCutoff = time.Date(sl.Year(), sl.Month(), sl.Day(), 0, 0, 0, 0, time.Local).AddDate(0, 0, -1)
	}
	if realHist, ok := isDirNoEscape(histRoot, home); ok {
		if dirs, err := os.ReadDir(realHist); err == nil {
			for _, d := range dirs {
				if !d.IsDir() {
					continue
				}
				subDir, ok := isDirNoEscape(filepath.Join(realHist, d.Name()), realHist)
				if !ok {
					continue
				}
				files, err := os.ReadDir(subDir)
				if err != nil {
					continue
				}
				dirWithinWindow := true
				if !histCutoff.IsZero() {
					if m := historyMonthDirRe.FindStringSubmatch(d.Name()); m != nil {
						if mt, perr := time.ParseInLocation("2006-01", m[1], time.Local); perr == nil {
							nextMonth := mt.AddDate(0, 1, 0)
							if !nextMonth.After(histCutoff) {
								dirWithinWindow = false
							}
						}
					}
				}
				for _, fe := range files {
					if fe.IsDir() || !strings.HasSuffix(fe.Name(), ".md") || fe.Name() == "INDEX.md" {
						continue
					}
					fp, _, ok := isRegularNoEscape(filepath.Join(subDir, fe.Name()), realHist)
					if !ok {
						continue
					}
					b, err := os.ReadFile(fp)
					if err != nil {
						continue
					}
					text := string(b)
					if !strings.HasPrefix(text, "---\n") {
						continue
					}
					parts := strings.SplitN(text, "\n---\n", 2)
					meta := parseFrontmatterJSON(parts[0])
					worker := strings.TrimSpace(anyStr(meta["worker"]))
					sid := strings.TrimSpace(anyStr(meta["session"]))
					agent := strings.TrimSpace(anyStr(meta["agent"]))
					if worker != "" && !strings.EqualFold(worker, secretaryName) && worker != "subagent" {
						idx.workerNames[strings.ToLower(worker)] = true
						if sid != "" {
							idx.workerSIDs[sid] = true
						}
					}
					if includeDiscuss && dirWithinWindow && worker != "" && worker != "subagent" {
						fileRecent := true
						if !histCutoff.IsZero() {
							if dm := historyDatePrefixRe.FindStringSubmatch(fe.Name()); dm != nil {
								if dt, perr := time.ParseInLocation("2006-01-02", dm[1], time.Local); perr == nil {
									if dt.Before(histCutoff) {
										fileRecent = false
									}
								}
							}
						}
						if fileRecent && isDiscussHistoryRecord(meta, text) {
							addDiscuss(worker, agent, sid, "")
						}
					}
				}
			}
		}
	}

	return idx
}

func parseFrontmatterJSON(header string) map[string]any {
	meta := make(map[string]any)
	lines := strings.Split(header, "\n")
	for _, line := range lines[1:] {
		k, v, has := strings.Cut(line, ": ")
		if !has {
			continue
		}
		var parsed any
		if json.Unmarshal([]byte(v), &parsed) == nil {
			meta[k] = parsed
		} else {
			meta[k] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return meta
}

func isDiscussHistoryRecord(meta map[string]any, fullText string) bool {
	if strings.EqualFold(strings.TrimSpace(anyStr(meta["mode"])), "discuss") {
		return true
	}
	if tags, ok := meta["tags"].([]any); ok {
		for _, t := range tags {
			s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(anyStr(t)), "#"))
			if s == "discuss" || s == "discussion" {
				return true
			}
		}
	}
	return strings.Contains(fullText, "用户想跟你讨论") || strings.Contains(fullText, "wants to talk this over")
}

func findClaudeTranscriptBySID(claudeDir, sid string) (string, os.FileInfo, bool) {
	if claudeDir == "" || !isSafeSID(sid) {
		return "", nil, false
	}
	projects := filepath.Join(claudeDir, "projects")
	entries, err := os.ReadDir(projects)
	if err != nil {
		return "", nil, false
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		cand := filepath.Join(projects, e.Name(), sid+".jsonl")
		if p, st, ok := isRegularNoEscape(cand, claudeDir); ok {
			return p, st, true
		}
	}
	return "", nil, false
}

const agySecSessionsFile = "agy-secretary-sessions.json"

func readKnownAgySecretarySIDs(home string) map[string]bool {
	known := make(map[string]bool)
	if b, err := os.ReadFile(filepath.Join(home, agySecSessionsFile)); err == nil {
		var doc struct {
			Sessions map[string]any `json:"sessions"`
		}
		if json.Unmarshal(b, &doc) == nil {
			for sid := range doc.Sessions {
				if isSafeSID(sid) {
					known[sid] = true
				}
			}
		}
	}
	for _, src := range usage.SecretarySessionSources(home, "agy") {
		if isSafeSID(src.SessionID) {
			known[src.SessionID] = true
		}
	}
	return known
}

func readRecordedSecretarySID(home string) string {
	b, err := os.ReadFile(filepath.Join(home, "secretary.session"))
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(b))
	if isSafeSID(s) {
		return s
	}
	return ""
}

// DiscoverSessions locates secretary main sessions (agy & claude) and optional --discuss sessions
// within the given time window, strictly excluding worker sub-sessions and sidechains.
func DiscoverSessions(opts Options) ([]SessionCandidate, error) {
	home := opts.Home
	if home == "" {
		home = config.DefaultHome()
	}
	cfg := config.Load(home)
	secName := cfg.SecretaryName
	if secName == "" {
		secName = "secretary"
	}

	agyDir := opts.AgyDir
	if agyDir == "" {
		agyDir = usage.DefaultAgyDir()
	}
	claudeDir := opts.ClaudeDir
	if claudeDir == "" {
		if dirs := usage.DefaultClaudeDirs(); len(dirs) > 0 {
			claudeDir = dirs[0]
		}
	}

	wIdx := buildWorkerIndex(home, agyDir, claudeDir, secName, opts.Since, opts.IncludeDiscuss)
	knownAgySIDs := readKnownAgySecretarySIDs(home)
	recordedSID := readRecordedSecretarySID(home)

	var out []SessionCandidate
	seenPaths := make(map[string]bool)
	addCand := func(c SessionCandidate) {
		if c.Path == "" || seenPaths[c.Path] {
			return
		}
		seenPaths[c.Path] = true
		out = append(out, c)
	}

	// 1. Discover Agy secretary sessions.
	if agyDir != "" {
		brainDir := filepath.Join(agyDir, "brain")
		if entries, err := os.ReadDir(brainDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				sid := e.Name()
				if !isSafeSID(sid) || wIdx.workerSIDs[sid] {
					continue
				}
				candPath := filepath.Join(brainDir, sid, ".system_generated", "logs", "transcript.jsonl")
				realPath, st, ok := isRegularNoEscape(candPath, agyDir)
				if !ok {
					continue
				}
				if !opts.Since.IsZero() && st.ModTime().Before(opts.Since) {
					continue
				}
				if knownAgySIDs[sid] {
					if looksLikeWorkerTranscript(realPath) {
						continue
					}
					addCand(SessionCandidate{
						SessionID: sid,
						Source:    "agy",
						Kind:      "secretary",
						Path:      realPath,
						ModTime:   st.ModTime(),
					})
					continue
				}
				if classifyAgySecretaryFile(realPath) {
					addCand(SessionCandidate{
						SessionID: sid,
						Source:    "agy",
						Kind:      "secretary",
						Path:      realPath,
						ModTime:   st.ModTime(),
					})
				}
			}
		}
	}

	// 2. Discover Claude Code secretary sessions.
	if claudeDir != "" {
		// 2a. Explicit recorded secretary.session (if it resolves to a Claude JSONL).
		if recordedSID != "" && !wIdx.workerSIDs[recordedSID] {
			if p, st, ok := findClaudeTranscriptBySID(claudeDir, recordedSID); ok {
				if opts.Since.IsZero() || !st.ModTime().Before(opts.Since) {
					if classifyClaudeSecretaryFile(p, secName, wIdx.workerNames, true) {
						addCand(SessionCandidate{
							SessionID: recordedSID,
							Source:    "claude",
							Kind:      "secretary",
							Path:      p,
							ModTime:   st.ModTime(),
						})
					}
				}
			}
		}

		// 2b. Scan Claude project dir(s) corresponding to $CURIA_HOME (top-level *.jsonl only; never subagents/).
		projDirs := map[string]bool{}
		if absHome, err := filepath.Abs(home); err == nil {
			projDirs[claudeProjectDir(claudeDir, absHome)] = true
		}
		if realHome, err := filepath.EvalSymlinks(home); err == nil {
			projDirs[claudeProjectDir(claudeDir, realHome)] = true
		}
		for pdir := range projDirs {
			entries, err := os.ReadDir(pdir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
					continue
				}
				sid := strings.TrimSuffix(e.Name(), ".jsonl")
				if !isSafeSID(sid) || wIdx.workerSIDs[sid] {
					continue
				}
				realPath, st, ok := isRegularNoEscape(filepath.Join(pdir, e.Name()), claudeDir)
				if !ok {
					continue
				}
				if !opts.Since.IsZero() && st.ModTime().Before(opts.Since) {
					continue
				}
				if classifyClaudeSecretaryFile(realPath, secName, wIdx.workerNames, sid == recordedSID) {
					addCand(SessionCandidate{
						SessionID: sid,
						Source:    "claude",
						Kind:      "secretary",
						Path:      realPath,
						ModTime:   st.ModTime(),
					})
				}
			}
		}
	}

	// 3. Optional --discuss sessions.
	if opts.IncludeDiscuss {
		for _, dc := range wIdx.discussSessions {
			addCand(dc)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].ModTime.Equal(out[j].ModTime) {
			return out[i].ModTime.Before(out[j].ModTime)
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out, nil
}

// readFileHeadTail reads up to maxBytes from head (and tail if larger) for fast classification.
func readFileSample(path string, headLimit int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, headLimit)
	n, _ := io.ReadFull(f, buf)
	return buf[:n]
}

func looksLikeWorkerTranscript(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	hasWorker := false
	hasSecretary := false
	parsedJSON := false

	for lines := 0; lines < 40; lines++ {
		line, err := r.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			break
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var rec map[string]any
			if json.Unmarshal(trimmed, &rec) == nil {
				parsedJSON = true
				recType := strings.ToUpper(strings.TrimSpace(anyStr(rec["type"])))
				// Stop once the first assistant/planner turn starts so later discussions
				// quoting worker headers do not misclassify an active secretary session.
				if recType == "PLANNER_RESPONSE" || recType == "ASSISTANT" {
					break
				}
				probe := string(trimmed)
				if len(probe) > 65536 {
					probe = probe[:65536]
				}
				if hasAnyMarker(probe, secretaryPromptMarkers) {
					hasSecretary = true
				}
				if hasAnyMarker(probe, workerPromptMarkers) {
					hasWorker = true
				}
			}
		}
		if err != nil {
			break
		}
	}

	if !parsedJSON {
		sample := string(readFileSample(path, 64*1024))
		if sample == "" {
			return false
		}
		return hasAnyMarker(sample, workerPromptMarkers) && !hasAnyMarker(sample, secretaryPromptMarkers)
	}
	return hasWorker && !hasSecretary
}

func classifyAgySecretaryFile(path string) bool {
	sample := string(readFileSample(path, 96*1024))
	if sample == "" {
		return false
	}
	if looksLikeWorkerTranscript(path) {
		return false
	}
	// Reject subagent transcripts that carry rootConversationId unless strong secretary header is present.
	if strings.Contains(sample, `"rootConversationId"`) &&
		!strings.Contains(sample, "# 你是 Curia 秘书") &&
		!strings.Contains(sample, "You are the Curia secretary") {
		return false
	}

	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	parsedJSON := false
	bytesRead := 0
	for lines := 0; lines < 60 && bytesRead < 96*1024; lines++ {
		line, err := r.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			break
		}
		bytesRead += len(line)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var rec map[string]any
			if json.Unmarshal(trimmed, &rec) == nil {
				parsedJSON = true
				recType := strings.ToUpper(strings.TrimSpace(anyStr(rec["type"])))
				// Only trust strong secretary identity anchors in prompt/system entries,
				// never in tool outputs (GENERIC) or model text that merely reads prompts/secretary.md.
				if recType == "USER_INPUT" || recType == "SYSTEM_MESSAGE" || recType == "" {
					probe := string(trimmed)
					if len(probe) > 65536 {
						probe = probe[:65536]
					}
					if hasAnyMarker(probe, secretaryPromptMarkers) {
						return true
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	if !parsedJSON {
		return hasAnyMarker(sample, secretaryPromptMarkers)
	}
	return false
}

func classifyClaudeSecretaryFile(path, secretaryName string, workerNames map[string]bool, isRecorded bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	hasConversation := false
	hasSecretaryMarker := false
	firstMsgHasWorkerHeader := false
	hasAnyWorkerHeader := false
	explicitTitle := ""
	firstSidechainChecked := false
	seenFirstAssistant := false
	linesChecked := 0

	for linesChecked < 200 {
		line, err := r.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			break
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			linesChecked++
			var rec map[string]any
			if json.Unmarshal(trimmed, &rec) == nil {
				if sc, ok := rec["isSidechain"].(bool); ok && sc && !firstSidechainChecked {
					return false
				}
				recType := strings.ToLower(anyStr(rec["type"]))
				if recType == "user" || recType == "assistant" {
					hasConversation = true
					firstSidechainChecked = true
				}
				if recType == "assistant" {
					seenFirstAssistant = true
				}
				if an := strings.TrimSpace(anyStr(rec["agentName"])); an != "" {
					explicitTitle = an
				}
				if ct := strings.TrimSpace(anyStr(rec["customTitle"])); ct != "" {
					explicitTitle = ct
				}
				// Inspect early content for strong worker vs secretary identity anchors (cap per line).
				probe := string(trimmed)
				if len(probe) > 16384 {
					probe = probe[:16384]
				}
				if hasAnyMarker(probe, secretaryPromptMarkers) {
					hasSecretaryMarker = true
				}
				if hasAnyMarker(probe, workerPromptMarkers) {
					hasAnyWorkerHeader = true
					if !seenFirstAssistant {
						firstMsgHasWorkerHeader = true
					}
				}
			}
		}
		if err != nil {
			break
		}
	}

	if !hasConversation {
		return false
	}
	// If the session is explicitly named something other than the secretary (e.g. review-20261229, distill-20261229, auth), exclude it!
	if explicitTitle != "" && !strings.EqualFold(explicitTitle, secretaryName) {
		return false
	}
	if explicitTitle != "" && workerNames[strings.ToLower(explicitTitle)] {
		return false
	}
	// Exclude if the opening prompt(s) carry a strong worker identity header without a secretary anchor.
	if firstMsgHasWorkerHeader && !hasSecretaryMarker {
		return false
	}
	// Prefer explicit recording (secretary.session) and explicit secretary naming (agentName/customTitle).
	if isRecorded || strings.EqualFold(explicitTitle, secretaryName) || namedInClaudeTranscript(path, secretaryName) {
		return true
	}
	// Unrecorded/unnamed top-level session in $CURIA_HOME's Claude project dir without strong worker headers.
	return !(hasAnyWorkerHeader && !hasSecretaryMarker)
}

func namedInClaudeTranscript(path, name string) bool {
	if path == "" || name == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	nameJSON, _ := json.Marshal(name)
	k1 := append([]byte(`"agentName":`), nameJSON...)
	k2 := append([]byte(`"customTitle":`), nameJSON...)
	const chunk = 4 << 20
	st, err := f.Stat()
	if err != nil {
		return false
	}
	size := st.Size()
	tailStart := size - chunk
	if tailStart < 0 {
		tailStart = 0
	}
	tailBuf := make([]byte, size-tailStart)
	if _, err := f.ReadAt(tailBuf, tailStart); err == nil {
		if bytes.Contains(tailBuf, k1) || bytes.Contains(tailBuf, k2) {
			return true
		}
	}
	if tailStart > 0 {
		headLen := tailStart
		if headLen > chunk {
			headLen = chunk
		}
		headBuf := make([]byte, headLen)
		if _, err := f.ReadAt(headBuf, 0); err == nil {
			if bytes.Contains(headBuf, k1) || bytes.Contains(headBuf, k2) {
				return true
			}
		}
	}
	return false
}

// DiscoverOfflineInbox collects user-originated offline inbox messages from umb.db (read-only),
// events/*.json, and alerts/*.txt within [since, until]. Never creates or mutates any files.
func DiscoverOfflineInbox(home string, since time.Time) []InboxMessage {
	var msgs []InboxMessage

	// 1. Read-only UMB SQLite query (only if umb.db already exists and does not escape home).
	dbPath := filepath.Join(home, "umb.db")
	if realDB, _, ok := isRegularNoEscape(dbPath, home); ok {
		uri := "file:" + strings.ReplaceAll(realDB, "?", "%3F") + "?mode=ro&_busy_timeout=500"
		if db, err := sql.Open("sqlite", uri); err == nil {
			defer db.Close()
			rows, err := db.Query(`SELECT at, text, sender, subtype FROM events WHERE recipient = 'secretary' ORDER BY id ASC`)
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var atStr, text, sender, subtype string
					if rows.Scan(&atStr, &text, &sender, &subtype) != nil {
						continue
					}
					if !isUserInboxEvent(sender, subtype, text) {
						continue
					}
					ts, ok := ParseTimestamp(atStr)
					if ok && !since.IsZero() && ts.Before(since) {
						continue
					}
					clean, _, keep := PurifyUserText(text, 0)
					if !keep {
						continue
					}
					msgs = append(msgs, InboxMessage{
						Timestamp: ts,
						RawTS:     atStr,
						Text:      clean,
						Source:    "umb",
					})
				}
			}
		}
	}

	// 2. Legacy events/*.json (only user-originated messages, guarded against symlink escapes).
	if eventsDir, ok := isDirNoEscape(filepath.Join(home, "events"), home); ok {
		if entries, err := os.ReadDir(eventsDir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
					continue
				}
				fp, st, ok := isRegularNoEscape(filepath.Join(eventsDir, e.Name()), home)
				if !ok || (!since.IsZero() && st.ModTime().Before(since)) {
					continue
				}
				b, err := os.ReadFile(fp)
				if err != nil {
					continue
				}
				var ev map[string]any
				if json.Unmarshal(b, &ev) != nil {
					continue
				}
				text := anyStr(ev["text"])
				sender := anyStr(ev["from"])
				subtype := anyStr(ev["subtype"])
				if !isUserInboxEvent(sender, subtype, text) {
					continue
				}
				atStr := anyStr(ev["at"])
				ts, hasTS := ParseTimestamp(atStr)
				if !hasTS {
					ts = st.ModTime()
				}
				if !since.IsZero() && ts.Before(since) {
					continue
				}
				clean, _, keep := PurifyUserText(text, 0)
				if !keep {
					continue
				}
				msgs = append(msgs, InboxMessage{
					Timestamp: ts,
					RawTS:     atStr,
					Text:      clean,
					Source:    "events",
				})
			}
		}
	}

	sort.Slice(msgs, func(i, j int) bool {
		return msgs[i].Timestamp.Before(msgs[j].Timestamp)
	})
	return msgs
}

func isUserInboxEvent(sender, subtype, text string) bool {
	sLow := strings.ToLower(strings.TrimSpace(sender))
	stLow := strings.ToLower(strings.TrimSpace(subtype))
	if sLow == "desktop" || sLow == "user" || stLow == "desktop_user" || stLow == "user_chat" || stLow == "batch_review" {
		return true
	}
	trimmed := strings.TrimSpace(text)
	if desktopUserPrefixRe.MatchString(trimmed) || batchReviewPreserveRe.MatchString(trimmed) {
		return true
	}
	return false
}

func anyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
