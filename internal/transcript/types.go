package transcript

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"regexp"
	"strconv"
	"syscall"

	"github.com/curia-work/curia/internal/usage"
)

// LiveStep represents a single step reported via update_steps / TodoWrite / update_plan.
type LiveStep struct {
	Status string `json:"status"`
	Title  string `json:"title"`
}

// LiveSubtask represents a running or completed subagent, swarm worker, monitor, or background command.
type LiveSubtask struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Engine     string `json:"engine"`
	AgentType  string `json:"agent_type,omitempty"`
	Detail     string `json:"detail,omitempty"`
	Timestamp  string `json:"timestamp,omitempty"`
	unknownCmd bool
}

// LiveAction represents a recent tool invocation for the live activity feed.
type LiveAction struct {
	Tool   string `json:"tool"`
	Detail string `json:"detail"`
	Status string `json:"status"`
}

// ReadTurnsOptions configures Streamer.ReadTurns.
type ReadTurnsOptions struct {
	SinceOffset   *int64
	SinceTurnID   string
	Limit         int
	IncludeSystem *bool // nil defaults to true
}

// TurnsResult is the structured output of Streamer.ReadTurns.
type TurnsResult struct {
	Source           string               `json:"source"`
	Path             string               `json:"path"`
	Offset           int64                `json:"offset"`
	TotalTurns       int                  `json:"total_turns"`
	Turns            []Turn               `json:"turns"`
	HasMore          bool                 `json:"has_more"`
	LiveSteps        []LiveStep           `json:"live_steps"`
	LiveSubtasks     []LiveSubtask        `json:"live_subtasks"`
	LiveThinking     string               `json:"live_thinking"`
	LiveModel        string               `json:"live_model"`
	LiveModelDisplay string               `json:"live_model_display"`
	LiveActions      []LiveAction         `json:"live_actions"`
	LiveMetrics      usage.SessionMetrics `json:"live_metrics"`
}

// DeltaTurnsResult is the structured output of Streamer.ReadDeltaTurns.
type DeltaTurnsResult struct {
	Source       string               `json:"source"`
	Path         string               `json:"path"`
	Offset       int64                `json:"offset"`
	TotalTurns   int                  `json:"total_turns"`
	Turns        []Turn               `json:"turns"`
	Unchanged    bool                 `json:"unchanged"`
	LiveSteps    []LiveStep           `json:"live_steps"`
	LiveSubtasks []LiveSubtask        `json:"live_subtasks"`
	LiveMetrics  usage.SessionMetrics `json:"live_metrics"`
}

type agyPendingTC struct {
	id         string
	name       string
	cmdSummary string
	cmdLine    string
}

type streamState struct {
	source        string
	path          string
	ino           uint64
	hasIno        bool
	offset        int64
	lineNo        int
	turns         []*Turn
	headingByTurn map[string]string

	liveSteps         []LiveStep
	liveSubtasks      []LiveSubtask
	subtaskIndexByID  map[string]int
	subtaskIDByCallID map[string]string
	ignoredSubtaskIDs map[string]bool
	agyPendingCmds    map[string][2]string
	agyPendingTCs     []agyPendingTC
	claudePendingCmds map[string][2]string
	codexPendingCmds  map[string][2]string
	liveThinking      string
	liveModel         string
	liveModelDisplay  string
	liveActions       []LiveAction

	lastClaudeMsgID    string
	claudeTasks        map[string]LiveStep
	claudeTaskOrder    []string
	claudeNextTaskID   int
	claudeHasTodoWrite bool

	lastCodexRole string
	lastCodexText string

	reportOpen      *Turn
	reportDirection string
	reportBodyLines []string

	agyFullIndex      *agyFullIndex
	agyRoundKind      string
	agyUserRoundDone  bool
	agyBgRoundDone    bool
	agyBgPromoted     bool
	agyBgSilent       bool
	agyBgTurnIdx      int
	agyBgTriggerLabel string
	agyBgTriggerTS    string
	agyBgStepKey      int
	agyBgPendingTurn  *Turn
	agyBgPendingHead  string

	metricsInput          int64
	metricsCacheCreation  int64
	metricsCacheRead      int64
	metricsOutput         int64
	metricsLastCtx        int64
	metricsReportedWindow *int64
	metricsClaudeLastID   string
	metricsClaudeLastPart [4]int64
	metricsCodexHasTot    bool
}

func newStreamState(source, path string, ino uint64, hasIno bool) *streamState {
	return &streamState{
		source:            source,
		path:              path,
		ino:               ino,
		hasIno:            hasIno,
		headingByTurn:     make(map[string]string),
		subtaskIndexByID:  make(map[string]int),
		subtaskIDByCallID: make(map[string]string),
		ignoredSubtaskIDs: make(map[string]bool),
		agyPendingCmds:    make(map[string][2]string),
		claudePendingCmds: make(map[string][2]string),
		codexPendingCmds:  make(map[string][2]string),
		claudeTasks:       make(map[string]LiveStep),
		claudeNextTaskID:  1,
		agyBgTurnIdx:      -1,
	}
}

func buildStreamLiveMetrics(st *streamState) usage.SessionMetrics {
	inp := st.metricsInput
	cc := st.metricsCacheCreation
	cr := st.metricsCacheRead
	out := st.metricsOutput
	total := inp + cc + cr + out

	var ctxTokens *int64
	var ctxWindow *int64
	if st.metricsLastCtx > 0 {
		v := st.metricsLastCtx
		ctxTokens = &v
		model := st.liveModel
		if model == "" {
			model = st.liveModelDisplay
		}
		ctxWindow = usage.ResolveContextWindow(model, st.source, st.metricsReportedWindow, "", st.metricsLastCtx)
	}
	var totalPtr *int64
	var bd *usage.TokenBreakdown
	if total > 0 {
		v := total
		totalPtr = &v
		bd = &usage.TokenBreakdown{
			InputTokens:         inp,
			CacheCreationTokens: cc,
			CacheReadTokens:     cr,
			OutputTokens:        out,
		}
	}
	return usage.SessionMetrics{
		ContextPct:     usage.CalcContextPct(ctxTokens, ctxWindow),
		ContextTokens:  ctxTokens,
		ContextWindow:  ctxWindow,
		CacheHitRate:   usage.CalcCacheHitPct(inp, cc, cr),
		TokensTotal:    totalPtr,
		TokenBreakdown: bd,
	}
}

// agyFullIndex provides lazy byte-offset lookup into transcript_full.jsonl.
type agyFullIndex struct {
	path          string
	ino           uint64
	hasIno        bool
	size          int64
	scannedOffset int64
	lineCount     int
	byLine        map[int][2]int64
	byStep        map[int][2]int64
}

var stepIndexBytesRe = regexp.MustCompile(`"step_index"\s*:\s*(\d+)`)

func newAgyFullIndex(fullPath string) *agyFullIndex {
	return &agyFullIndex{
		path:   fullPath,
		byLine: make(map[int][2]int64),
		byStep: make(map[int][2]int64),
	}
}

func statIno(info os.FileInfo) (uint64, bool) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return st.Ino, true
	}
	return 0, false
}

func (idx *agyFullIndex) syncStat() bool {
	st, err := os.Stat(idx.path)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	ino, hasIno := statIno(st)
	if idx.hasIno && (ino != idx.ino || st.Size() < idx.scannedOffset) {
		idx.scannedOffset = 0
		idx.lineCount = 0
		idx.byLine = make(map[int][2]int64)
		idx.byStep = make(map[int][2]int64)
	}
	idx.ino = ino
	idx.hasIno = hasIno
	idx.size = st.Size()
	return true
}

func (idx *agyFullIndex) scanUntil(targetStep *int, targetLine *int) {
	if !idx.syncStat() || idx.scannedOffset >= idx.size {
		return
	}
	f, err := os.Open(idx.path)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(idx.scannedOffset, io.SeekStart); err != nil {
		return
	}
	r := bufio.NewReaderSize(f, 64*1024)
	pos := idx.scannedOffset
	for {
		raw, err := r.ReadBytes('\n')
		if len(raw) == 0 {
			break
		}
		if raw[len(raw)-1] != '\n' {
			// Incomplete line still being written
			break
		}
		ln := int64(len(raw))
		lineNo := idx.lineCount
		idx.byLine[lineNo] = [2]int64{pos, ln}
		idx.lineCount++
		idx.scannedOffset = pos + ln
		pos += ln

		head := raw
		if len(head) > 256 {
			head = head[:256]
		}
		m := stepIndexBytesRe.FindSubmatch(head)
		if m == nil && len(raw) > 256 {
			m = stepIndexBytesRe.FindSubmatch(raw)
		}
		var stepVal *int
		if m != nil {
			if n, convErr := strconv.Atoi(string(m[1])); convErr == nil {
				stepVal = &n
				idx.byStep[n] = [2]int64{pos - ln, ln}
			}
		}
		if targetStep != nil && stepVal != nil && *stepVal == *targetStep {
			break
		}
		if targetStep == nil && targetLine != nil && lineNo >= *targetLine {
			break
		}
		if err != nil {
			break
		}
	}
}

func (idx *agyFullIndex) fetch(stepIndex *int, lineNo *int) map[string]any {
	if _, err := os.Stat(idx.path); err != nil {
		return nil
	}
	var loc [2]int64
	found := false
	if stepIndex != nil {
		loc, found = idx.byStep[*stepIndex]
		if !found {
			idx.scanUntil(stepIndex, lineNo)
			loc, found = idx.byStep[*stepIndex]
		}
	}
	if !found && lineNo != nil {
		loc, found = idx.byLine[*lineNo]
		if !found {
			idx.scanUntil(nil, lineNo)
			loc, found = idx.byLine[*lineNo]
		}
	}
	if !found {
		return nil
	}
	f, err := os.Open(idx.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(loc[0], io.SeekStart); err != nil {
		return nil
	}
	buf := make([]byte, loc[1])
	if _, err := io.ReadFull(f, buf); err != nil {
		return nil
	}
	var parsed map[string]any
	if json.Unmarshal(buf, &parsed) != nil {
		return nil
	}
	return parsed
}
