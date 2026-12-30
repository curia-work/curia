package transcript

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/curia-work/curia/internal/usage"
)

var safeSessionIDRe = regexp.MustCompile(`^[A-Za-z0-9._:@-]+$`)

// StreamerOptions configures paths for a Streamer instance.
type StreamerOptions struct {
	StateDir  string
	AgyDir    string
	ClaudeDir string
	CodexDir  string
}

// Streamer is an incremental byte-offset transcript streamer normalizing agy, claude,
// codex, and curia report logs into unified Turn sequences, plus agy SQLite WAL DB reading.
type Streamer struct {
	StateDir  string
	AgyDir    string
	ClaudeDir string
	CodexDir  string

	mu        sync.Mutex
	states    map[string]*streamState
	collector *usage.Collector
}

// NewStreamer creates a Streamer with default paths derived from environment variables when omitted.
func NewStreamer(opts StreamerOptions) *Streamer {
	home, _ := os.UserHomeDir()
	stateDir := opts.StateDir
	if stateDir == "" {
		if v := os.Getenv("CURIA_HOME"); v != "" {
			stateDir = v
		} else {
			stateDir = filepath.Join(home, ".curia")
		}
	}
	agyDir := opts.AgyDir
	if agyDir == "" {
		if v := os.Getenv("AGY_DATA_DIR"); v != "" {
			agyDir = v
		} else {
			agyDir = filepath.Join(home, ".gemini", "antigravity-cli")
		}
	}
	claudeDir := opts.ClaudeDir
	if claudeDir == "" {
		if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" {
			claudeDir = v
		} else {
			claudeDir = filepath.Join(home, ".claude")
		}
	}
	codexDir := opts.CodexDir
	if codexDir == "" {
		if v := os.Getenv("CODEX_HOME"); v != "" {
			codexDir = v
		} else {
			codexDir = filepath.Join(home, ".codex")
		}
	}
	return &Streamer{
		StateDir:  stateDir,
		AgyDir:    agyDir,
		ClaudeDir: claudeDir,
		CodexDir:  codexDir,
		states:    make(map[string]*streamState),
		collector: usage.NewCollector(),
	}
}

func normalizeSource(source string) (string, error) {
	src := strings.ToLower(strings.TrimSpace(source))
	if src == "report" || src == "reports" {
		src = "curia"
	}
	switch src {
	case "agy", "claude", "codex", "curia":
		return src, nil
	default:
		return "", fmt.Errorf("unsupported transcript source: %q", source)
	}
}

// ResolveSourcePath resolves a transcript/log path from (source, identifier).
func (s *Streamer) ResolveSourcePath(source, identifier string) (string, error) {
	src, err := normalizeSource(source)
	if err != nil {
		return "", err
	}
	ident := strings.TrimSpace(identifier)
	if ident == "" ||
		strings.ContainsAny(ident, "\x00\n\r*?[]") ||
		strings.Contains(ident, "..") {
		return "", nil
	}

	if strings.ContainsAny(ident, `/\`) {
		realPath, err := filepath.EvalSymlinks(ident)
		if err != nil {
			return "", nil
		}
		st, err := os.Stat(realPath)
		if err != nil || !st.Mode().IsRegular() {
			return "", nil
		}
		return filepath.Clean(realPath), nil
	}

	if ident == "." || ident == ".." || !safeSessionIDRe.MatchString(ident) {
		return "", nil
	}

	var candidates []string
	switch src {
	case "agy":
		p := filepath.Join(s.AgyDir, "brain", ident, ".system_generated", "logs", "transcript.jsonl")
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			candidates = append(candidates, p)
		}
	case "claude":
		projects := filepath.Join(s.ClaudeDir, "projects")
		if entries, err := os.ReadDir(projects); err == nil {
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				p := filepath.Join(projects, e.Name(), ident+".jsonl")
				if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
					candidates = append(candidates, p)
				}
			}
		}
	case "codex":
		sessions := filepath.Join(s.CodexDir, "sessions")
		var exact, fuzzy []string
		suffix := "-" + ident + ".jsonl"
		_ = filepath.WalkDir(sessions, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
				return nil
			}
			if strings.HasPrefix(d.Name(), "rollout-") && strings.HasSuffix(d.Name(), suffix) {
				exact = append(exact, p)
			} else if strings.Contains(d.Name(), ident) {
				fuzzy = append(fuzzy, p)
			}
			return nil
		})
		sort.Strings(exact)
		for i := len(exact) - 1; i >= 0; i-- {
			candidates = append(candidates, exact[i])
		}
		sort.Strings(fuzzy)
		for i := len(fuzzy) - 1; i >= 0; i-- {
			candidates = append(candidates, fuzzy[i])
		}
	case "curia":
		p := filepath.Join(s.StateDir, "reports", ident+".log")
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			candidates = append(candidates, p)
		}
	}

	for _, cand := range candidates {
		if rp, err := filepath.EvalSymlinks(cand); err == nil {
			return filepath.Clean(rp), nil
		}
		return filepath.Clean(cand), nil
	}
	return "", nil
}

// Reset clears cached incremental stream state (all, or filtered by source/path).
func (s *Streamer) Reset(source, path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if source == "" && path == "" {
		s.states = make(map[string]*streamState)
		return
	}
	realPath := ""
	if path != "" {
		if rp, err := filepath.EvalSymlinks(path); err == nil {
			realPath = filepath.Clean(rp)
		} else {
			realPath = filepath.Clean(path)
		}
	}
	for k, st := range s.states {
		if (source == "" || st.source == source) && (realPath == "" || st.path == realPath) {
			delete(s.states, k)
		}
	}
}

// ReadAgyDB reads incremental usage records from an agy conversations/<sid>.db SQLite WAL file.
func (s *Streamer) ReadAgyDB(dbPath string) *usage.AgyDBRecord {
	return s.collector.ReadAgyDB(dbPath)
}

func (s *Streamer) resolveTarget(src, pathOrID string, isExplicitPath bool) string {
	if isExplicitPath {
		if rp, err := filepath.EvalSymlinks(pathOrID); err == nil {
			return filepath.Clean(rp)
		}
		return filepath.Clean(pathOrID)
	}
	resolved, _ := s.ResolveSourcePath(src, pathOrID)
	return resolved
}

func (s *Streamer) emptyTurnsResult(src, path string) TurnsResult {
	return TurnsResult{
		Source:       src,
		Path:         path,
		Turns:        []Turn{},
		LiveSteps:    []LiveStep{},
		LiveSubtasks: []LiveSubtask{},
		LiveActions:  []LiveAction{},
	}
}

// ReadTurns incrementally reads and normalizes turns from source (agy|claude|codex|curia).
func (s *Streamer) ReadTurns(source, pathOrID string, opts ReadTurnsOptions) (TurnsResult, error) {
	src, err := normalizeSource(source)
	if err != nil {
		return TurnsResult{}, err
	}
	if opts.SinceOffset != nil && *opts.SinceOffset < 0 {
		return TurnsResult{}, fmt.Errorf("invalid since_offset: %d", *opts.SinceOffset)
	}
	includeSystem := true
	if opts.IncludeSystem != nil {
		includeSystem = *opts.IncludeSystem
	}

	isPath := strings.ContainsAny(pathOrID, `/\`)
	resolved := s.resolveTarget(src, pathOrID, isPath)
	if resolved == "" {
		return s.emptyTurnsResult(src, ""), nil
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.Mode().IsRegular() {
		return s.emptyTurnsResult(src, resolved), nil
	}
	realPath := resolved
	if rp, err := filepath.EvalSymlinks(resolved); err == nil {
		realPath = filepath.Clean(rp)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readTurnsLocked(src, realPath, st, opts, includeSystem), nil
}

func (s *Streamer) readTurnsLocked(src, realPath string, info os.FileInfo, opts ReadTurnsOptions, includeSystem bool) TurnsResult {
	key := src + "\x00" + realPath
	state := s.states[key]
	ino, hasIno := statIno(info)
	fileSize := info.Size()

	makeFresh := func() *streamState {
		fresh := newStreamState(src, realPath, ino, hasIno)
		if src == "agy" {
			fullPath := filepath.Join(filepath.Dir(realPath), "transcript_full.jsonl")
			fresh.agyFullIndex = newAgyFullIndex(fullPath)
		}
		return fresh
	}

	needReset := state == nil ||
		(state.hasIno && hasIno && state.ino != ino) ||
		fileSize < state.offset ||
		(opts.SinceOffset != nil && *opts.SinceOffset == 0)

	var beforeFPs map[string]string
	if opts.SinceOffset != nil && *opts.SinceOffset > 0 {
		so := *opts.SinceOffset
		if so > fileSize {
			state = makeFresh()
			s.states[key] = state
			if fileSize > 0 {
				s.advanceState(state, fileSize)
			}
		} else if !needReset && state != nil && state.offset == so {
			beforeFPs = make(map[string]string, len(state.turns))
			for _, t := range state.turns {
				beforeFPs[t.TurnID] = turnFingerprint(cloneTurn(t))
			}
			if fileSize > state.offset {
				s.advanceState(state, fileSize)
			}
		} else {
			state = makeFresh()
			s.states[key] = state
			s.advanceState(state, so)
			beforeFPs = make(map[string]string, len(state.turns))
			for _, t := range state.turns {
				beforeFPs[t.TurnID] = turnFingerprint(cloneTurn(t))
			}
			if fileSize > state.offset {
				s.advanceState(state, fileSize)
			}
		}
	} else {
		if needReset {
			state = makeFresh()
			s.states[key] = state
		}
		if fileSize > state.offset {
			s.advanceState(state, fileSize)
		}
	}

	allTurns := make([]Turn, 0, len(state.turns))
	for _, t := range state.turns {
		if !includeSystem && t.Role == "system" {
			continue
		}
		allTurns = append(allTurns, cloneTurn(t))
	}

	selected := allTurns
	isIncremental := false
	if beforeFPs != nil {
		isIncremental = true
		filtered := make([]Turn, 0, len(selected))
		for _, t := range selected {
			if beforeFPs[t.TurnID] != turnFingerprint(t) {
				filtered = append(filtered, t)
			}
		}
		selected = filtered
	}
	if opts.SinceTurnID != "" {
		for i, t := range selected {
			if t.TurnID == opts.SinceTurnID {
				selected = selected[i+1:]
				isIncremental = true
				break
			}
		}
	}

	hasMore := false
	if opts.Limit > 0 && len(selected) > opts.Limit {
		if isIncremental {
			selected = selected[:opts.Limit]
		} else {
			selected = selected[len(selected)-opts.Limit:]
		}
		hasMore = true
	}

	liveSteps := make([]LiveStep, len(state.liveSteps))
	copy(liveSteps, state.liveSteps)
	liveSubtasks := make([]LiveSubtask, len(state.liveSubtasks))
	copy(liveSubtasks, state.liveSubtasks)

	actionsStart := len(state.liveActions) - 10
	if actionsStart < 0 {
		actionsStart = 0
	}
	liveActions := make([]LiveAction, len(state.liveActions)-actionsStart)
	copy(liveActions, state.liveActions[actionsStart:])

	modelDisp := state.liveModelDisplay
	if modelDisp == "" {
		modelDisp = FormatAgyModelDisplay(state.liveModel, "")
	}

	return TurnsResult{
		Source:           src,
		Path:             realPath,
		Offset:           state.offset,
		TotalTurns:       len(allTurns),
		Turns:            selected,
		HasMore:          hasMore,
		LiveSteps:        liveSteps,
		LiveSubtasks:     liveSubtasks,
		LiveThinking:     state.liveThinking,
		LiveModel:        state.liveModel,
		LiveModelDisplay: modelDisp,
		LiveActions:      liveActions,
		LiveMetrics:      buildStreamLiveMetrics(state),
	}
}

// PeekAgyLiveStreamContext advances the cached incremental stream state for an
// agy transcript (if the file grew) and returns the latest user prompt text,
// tail assistant text (only when the latest dialogue turn is an assistant turn),
// and whether the current round is already completed in transcript.jsonl.
// It avoids cloning the full turn slice so it is safe to call at live-stream cadence.
func (s *Streamer) PeekAgyLiveStreamContext(pathOrID string) (lastUserText, lastAssistantText string, roundDone bool) {
	isPath := strings.ContainsAny(pathOrID, `/\`)
	resolved := s.resolveTarget("agy", pathOrID, isPath)
	if resolved == "" {
		return "", "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return "", "", false
	}
	realPath := resolved
	if rp, err := filepath.EvalSymlinks(resolved); err == nil {
		realPath = filepath.Clean(rp)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	key := "agy\x00" + realPath
	state := s.states[key]
	ino, hasIno := statIno(info)
	fileSize := info.Size()

	if state == nil || (state.hasIno && hasIno && state.ino != ino) || fileSize < state.offset {
		state = newStreamState("agy", realPath, ino, hasIno)
		fullPath := filepath.Join(filepath.Dir(realPath), "transcript_full.jsonl")
		state.agyFullIndex = newAgyFullIndex(fullPath)
		s.states[key] = state
	}
	if fileSize > state.offset {
		s.advanceState(state, fileSize)
	}

	joinTurn := func(t *Turn) string {
		var parts []string
		for _, b := range t.Blocks {
			if b.Type == "tool_group" || b.Type == "report" {
				continue
			}
			if txt := strings.TrimSpace(b.RawMarkdown); txt != "" {
				parts = append(parts, txt)
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n\n"))
	}

	foundTailDialogue := false
	for i := len(state.turns) - 1; i >= 0; i-- {
		t := state.turns[i]
		if t == nil || t.Role == "system" || t.Silent {
			continue
		}
		if !foundTailDialogue {
			foundTailDialogue = true
			if t.Role == "assistant" {
				lastAssistantText = joinTurn(t)
			}
		}
		if t.Role == "user" {
			lastUserText = joinTurn(t)
			break
		}
	}

	switch state.agyRoundKind {
	case "user":
		roundDone = state.agyUserRoundDone
	case "background":
		roundDone = state.agyBgRoundDone
	}
	return lastUserText, lastAssistantText, roundDone
}

// PeekAgyOpenRoundToolCalls returns persisted tool calls belonging to the current
// open assistant turn (after the latest user turn) so live PTY tool previews can
// deduplicate cleanly without cloning the entire turn history.
func (s *Streamer) PeekAgyOpenRoundToolCalls(pathOrID string) []ToolCall {
	isPath := strings.ContainsAny(pathOrID, `/\`)
	resolved := s.resolveTarget("agy", pathOrID, isPath)
	if resolved == "" {
		return nil
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	realPath := resolved
	if rp, err := filepath.EvalSymlinks(resolved); err == nil {
		realPath = filepath.Clean(rp)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	key := "agy\x00" + realPath
	state := s.states[key]
	if state == nil {
		return nil
	}
	for i := len(state.turns) - 1; i >= 0; i-- {
		t := state.turns[i]
		if t == nil || t.Role == "system" || t.Silent {
			continue
		}
		if t.Role != "assistant" {
			return nil
		}
		var out []ToolCall
		for _, b := range t.Blocks {
			if b.Type != "tool_group" {
				continue
			}
			out = append(out, b.ToolCalls...)
		}
		return out
	}
	return nil
}

// ReadDeltaTurns advances the stream by byte offset and returns only newly created or modified turns.
func (s *Streamer) ReadDeltaTurns(source, pathOrID string, includeSystem bool) (DeltaTurnsResult, error) {
	src, err := normalizeSource(source)
	if err != nil {
		return DeltaTurnsResult{}, err
	}
	isPath := strings.ContainsAny(pathOrID, `/\`)
	resolved := s.resolveTarget(src, pathOrID, isPath)
	if resolved == "" {
		return DeltaTurnsResult{
			Source:       src,
			Turns:        []Turn{},
			LiveSteps:    []LiveStep{},
			LiveSubtasks: []LiveSubtask{},
		}, nil
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return DeltaTurnsResult{
			Source:       src,
			Turns:        []Turn{},
			LiveSteps:    []LiveStep{},
			LiveSubtasks: []LiveSubtask{},
		}, nil
	}
	realPath := resolved
	if rp, err := filepath.EvalSymlinks(resolved); err == nil {
		realPath = filepath.Clean(rp)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	key := src + "\x00" + realPath
	state := s.states[key]
	beforeFPs := make(map[string]string)
	if state != nil {
		ino, hasIno := statIno(info)
		sameStream := (!state.hasIno || !hasIno || state.ino == ino) && info.Size() >= state.offset
		if sameStream && info.Size() == state.offset {
			totalTurns := len(state.turns)
			if !includeSystem {
				totalTurns = 0
				for _, t := range state.turns {
					if t.Role != "system" {
						totalTurns++
					}
				}
			}
			liveSteps := make([]LiveStep, len(state.liveSteps))
			copy(liveSteps, state.liveSteps)
			liveSubtasks := make([]LiveSubtask, len(state.liveSubtasks))
			copy(liveSubtasks, state.liveSubtasks)
			return DeltaTurnsResult{
				Source:       src,
				Path:         realPath,
				Offset:       state.offset,
				TotalTurns:   totalTurns,
				Turns:        []Turn{},
				Unchanged:    true,
				LiveSteps:    liveSteps,
				LiveSubtasks: liveSubtasks,
				LiveMetrics:  buildStreamLiveMetrics(state),
			}, nil
		}
		if sameStream {
			for _, t := range state.turns {
				beforeFPs[t.TurnID] = turnFingerprint(cloneTurn(t))
			}
		}
	}

	res := s.readTurnsLocked(src, realPath, info, ReadTurnsOptions{}, includeSystem)
	delta := make([]Turn, 0)
	for _, t := range res.Turns {
		if beforeFPs[t.TurnID] != turnFingerprint(t) {
			delta = append(delta, t)
		}
	}
	return DeltaTurnsResult{
		Source:       res.Source,
		Path:         res.Path,
		Offset:       res.Offset,
		TotalTurns:   res.TotalTurns,
		Turns:        delta,
		Unchanged:    false,
		LiveSteps:    res.LiveSteps,
		LiveSubtasks: res.LiveSubtasks,
		LiveMetrics:  res.LiveMetrics,
	}, nil
}

func (s *Streamer) advanceState(state *streamState, fileSize int64) {
	f, err := os.Open(state.path)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(state.offset, io.SeekStart); err != nil {
		return
	}
	toRead := fileSize - state.offset
	if toRead <= 0 {
		return
	}
	raw := make([]byte, toRead)
	n, err := io.ReadFull(f, raw)
	if n == 0 {
		return
	}
	raw = raw[:n]
	lastNL := bytes.LastIndexByte(raw, '\n')
	if lastNL < 0 {
		// Wait for trailing newline so partial JSON/log lines are never torn.
		return
	}
	complete := raw[:lastNL+1]
	state.offset += int64(len(complete))

	if state.source == "curia" {
		s.consumeReportLines(state, splitLines(string(complete)))
		return
	}

	for _, rawLine := range splitLines(string(complete)) {
		curLineNo := state.lineNo
		state.lineNo++
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		var entry map[string]any
		if json.Unmarshal([]byte(trimmed), &entry) != nil || entry == nil {
			continue
		}
		switch state.source {
		case "agy":
			s.consumeAgyEntry(state, entry, curLineNo)
		case "claude":
			s.consumeClaudeEntry(state, entry, curLineNo)
		case "codex":
			s.consumeCodexEntry(state, entry, curLineNo)
		}
	}
}
