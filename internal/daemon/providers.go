package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/insights"
	"github.com/curia-work/curia/internal/memory"
	"github.com/curia-work/curia/internal/plugins"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/tui"
	"github.com/curia-work/curia/internal/usage"
)

// GuardConflict describes a 409 Conflict TUI guard rejection matching daemon-http-ws-v1 §1.6.
type GuardConflict struct {
	OK      bool   `json:"ok"`
	Session string `json:"session"`
	Via     string `json:"via"`
	Reason  string `json:"reason"`
	Error   string `json:"error"`
	Draft   string `json:"draft,omitempty"`
}

// TUIProvider abstracts Phase 2A's `internal/tui/` projection and guard engine.
type TUIProvider interface {
	ProjectScreen(engine, screen string) map[string]any
	CheckGuard(session, engine, via, screen string, force bool) *GuardConflict
}

// DialogKeyResolver is an optional extension on TUIProvider that maps structured
// `/api/sessions/<name>/dialog` actions onto terminal key sequences using the
// projected `tui.PromptDialog`.
type DialogKeyResolver interface {
	ResolveDialogKeys(engine, screen, action string, optionIndex int, selectedIndices []int, writeInText string) []string
}

// TranscriptProvider abstracts Phase 2A's `internal/transcript/` streaming & inspector engine.
type TranscriptProvider interface {
	GetTurns(home, session, engine string, meta registry.Worker, after string, limit int) map[string]any
	GetInspector(home, session string, meta registry.Worker) map[string]any
}

// TranscriptPathResolver is an optional extension on TranscriptProvider that returns the
// canonical transcript file path for a session so the daemon can watch it for live changes.
type TranscriptPathResolver interface {
	ResolveTranscriptPath(home, session, engine string, meta registry.Worker) string
}

// AgyStreamContextProvider is an optional extension on TranscriptProvider that exposes
// zero-clone persisted round context for active agy live-stream deduplication.
type AgyStreamContextProvider interface {
	AgyLiveStreamContext(home, session, engine string, meta registry.Worker) (lastUserText, lastAssistantText string, roundDone bool)
}

// AgyStreamToolsProvider is an optional extension on TranscriptProvider that exposes
// persisted tool calls in the current open round for live tool-card deduplication.
type AgyStreamToolsProvider interface {
	AgyLiveStreamOpenRoundTools(home, session, engine string, meta registry.Worker) []transcript.ToolCall
}

// MemoryProvider abstracts Phase 2A's `internal/memory/` engine and user insights.
type MemoryProvider interface {
	Query(home, q, project, memType string, limit int) (map[string]any, error)
	ReadItem(home, file string) (map[string]any, error)
	BuildBrief(home, projectDir, prompt string, topK int) (map[string]any, error)
	GetInsights(home string, refresh bool) (map[string]any, error)
}

// UsageProvider abstracts Phase 2A's `internal/usage/` metrics & cost engine.
type UsageProvider interface {
	CostAndQuota(home string, cfg map[string]any, reg *registry.Registry) map[string]any
}

// SessionMetricsProvider is an optional extension on UsageProvider for per-session context metrics.
type SessionMetricsProvider interface {
	SessionMetrics(home, engine, sessionID, model, transcriptPath string) *usage.SessionMetrics
}

// SessionContextProvider is an optional extension on UsageProvider for rich real-time per-session context details.
type SessionContextProvider interface {
	SessionContext(home, engine, sessionID, model, transcriptPath string, customPrices map[string][usage.UsageParts]float64) *usage.SessionContext
}

// PluginProvider abstracts Phase 2A's `internal/plugins/` models, commands, and CLI actions.
type PluginProvider interface {
	ListModels(home, engine string, refresh bool) (map[string]any, error)
	SessionCommands(session, engine string, voiceActive bool, voiceMode string) map[string]any
}

// PluginRegistryProvider is an optional extension on PluginProvider exposing built-in & external plugins.
type PluginRegistryProvider interface {
	ListPlugins(ctx context.Context) map[string]any
	Manager() *plugins.Manager
}

// EngineProviders bundles the Phase 2A engine interfaces wired into the Go Daemon.
type EngineProviders struct {
	TUI        TUIProvider
	Transcript TranscriptProvider
	Memory     MemoryProvider
	Usage      UsageProvider
	Plugins    PluginProvider
}

// DefaultProviders returns the real Phase 2A engines (`internal/tui`, `internal/transcript`,
// `internal/memory`, `internal/usage`, `internal/plugins`) with sensible standalone defaults.
func DefaultProviders() EngineProviders {
	return NewRealProviders("", nil, nil, nil)
}

// NewRealProviders constructs all 5 real Phase 2A engine providers bound to `home` and
// optional live daemon callbacks (screen capture, registry lookup, and plugin host handlers).
func NewRealProviders(
	home string,
	regStore *registry.Store,
	captureScreen func(session string) string,
	pluginHandlers *plugins.HostHandlers,
) EngineProviders {
	tuiProv := NewRealTUIProvider()
	var handlers plugins.HostHandlers
	if pluginHandlers != nil {
		handlers = *pluginHandlers
	}
	return EngineProviders{
		TUI:        tuiProv,
		Transcript: NewRealTranscriptProvider(home, tuiProv, regStore, captureScreen),
		Memory:     NewRealMemoryProvider(home),
		Usage:      NewRealUsageProvider(),
		Plugins:    NewRealPluginProvider(home, handlers),
	}
}

func (p *EngineProviders) fillDefaults(
	home string,
	regStore *registry.Store,
	captureScreen func(session string) string,
	pluginHandlers *plugins.HostHandlers,
) {
	if p.TUI == nil {
		p.TUI = NewRealTUIProvider()
	}
	if p.Transcript == nil {
		p.Transcript = NewRealTranscriptProvider(home, p.TUI, regStore, captureScreen)
	}
	if p.Memory == nil {
		p.Memory = NewRealMemoryProvider(home)
	}
	if p.Usage == nil {
		p.Usage = NewRealUsageProvider()
	}
	if p.Plugins == nil {
		var handlers plugins.HostHandlers
		if pluginHandlers != nil {
			handlers = *pluginHandlers
		}
		p.Plugins = NewRealPluginProvider(home, handlers)
	}
}

// ---------- Real Phase 2A TUI Provider (internal/tui) ----------

type RealTUIProvider struct {
	projector *tui.Projector
}

func NewRealTUIProvider() *RealTUIProvider {
	return &RealTUIProvider{projector: tui.NewProjector()}
}

func (p *RealTUIProvider) ProjectScreen(engine, screen string) map[string]any {
	if engine == "" {
		engine = "claude"
	}
	st := p.projector.Project(screen, engine)
	var dlgVal any
	if st.PromptDialog != nil {
		if b, err := json.Marshal(st.PromptDialog); err == nil {
			var dm map[string]any
			if json.Unmarshal(b, &dm) == nil {
				dlgVal = dm
			}
		}
	}
	return map[string]any{
		"engine":          engine,
		"status":          st.Status,
		"spinner_text":    transcript.RedactSensitiveCommand(st.SpinnerText),
		"active_tool":     transcript.RedactSensitiveCommand(st.ActiveTool),
		"stream_tokens":   st.StreamTokens,
		"has_user_draft":  st.HasUserDraft,
		"user_draft_text": st.UserDraftText,
		"prompt_dialog":   dlgVal,
		"updated_at":      time.Now().UTC().Format(time.RFC3339),
	}
}

func (p *RealTUIProvider) CheckGuard(session, engine, via, screen string, force bool) *GuardConflict {
	if force || strings.TrimSpace(screen) == "" {
		return nil
	}
	st := p.projector.Project(screen, engine)
	if st.PromptDialog != nil {
		return &GuardConflict{
			OK:      false,
			Session: session,
			Via:     via,
			Reason:  "dialog_active",
			Error:   "interactive confirmation dialog is active; answer dialog or pass force=true",
		}
	}
	if st.HasUserDraft {
		return &GuardConflict{
			OK:      false,
			Session: session,
			Via:     via,
			Reason:  "user_draft_present",
			Error:   "user has an unsent draft in the prompt; clear draft or pass force=true",
			Draft:   st.UserDraftText,
		}
	}
	// Fallback guard for bare single-line confirmation prompts without a TUI footer line.
	low := strings.ToLower(tui.StripANSI(screen))
	if strings.Contains(low, "do you want to proceed?") && strings.Contains(low, "allow once") && strings.Contains(low, "allow always") {
		return &GuardConflict{
			OK:      false,
			Session: session,
			Via:     via,
			Reason:  "dialog_active",
			Error:   "interactive confirmation dialog is active; answer dialog or pass force=true",
		}
	}
	return nil
}

// ResolveDialogKeys maps a structured dialog action onto concrete terminal keys
// using the projected `tui.PromptDialog`.
func (p *RealTUIProvider) ResolveDialogKeys(engine, screen, action string, optionIndex int, selectedIndices []int, writeInText string) []string {
	st := p.projector.Project(screen, engine)
	dlg := st.PromptDialog
	switch action {
	case "cancel":
		return []string{"Escape"}
	case "skip":
		return []string{"Tab"}
	case "back":
		return []string{"Left"}
	case "next":
		return []string{"Right"}
	case "review":
		return []string{"Enter"}
	case "write_in":
		if strings.TrimSpace(writeInText) != "" {
			return []string{writeInText, "Enter"}
		}
		return []string{"Enter"}
	case "multi_select":
		if dlg != nil && len(selectedIndices) > 0 && len(dlg.Options) > 0 {
			cur := 0
			if dlg.QuestionMeta != nil {
				cur = dlg.QuestionMeta.SelectedIndex
			}
			var keys []string
			for _, idx := range selectedIndices {
				if idx < 0 || idx >= len(dlg.Options) {
					continue
				}
				for cur < idx {
					keys = append(keys, "Down")
					cur++
				}
				for cur > idx {
					keys = append(keys, "Up")
					cur--
				}
				keys = append(keys, "Space")
			}
			keys = append(keys, "Enter")
			return keys
		}
		return []string{"Enter"}
	default: // "select"
		if dlg != nil && optionIndex >= 0 && optionIndex < len(dlg.Options) {
			if raw := strings.TrimSpace(dlg.Options[optionIndex].Keys); raw != "" {
				return strings.Fields(raw)
			}
		}
		return []string{"Enter"}
	}
}

// ---------- Real Phase 2A Transcript & Inspector Provider (internal/transcript) ----------

type RealTranscriptProvider struct {
	mu            sync.Mutex
	home          string
	streamer      *transcript.Streamer
	tui           TUIProvider
	regStore      *registry.Store
	captureScreen func(session string) string
}

func claudeConfigDirForHome(home string) string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		return v
	}
	if home == "" {
		return ""
	}
	cfg := config.Load(home)
	if cfg.Raw == nil {
		return ""
	}
	raw, _ := cfg.Raw["claude_config_dir"].(string)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		if uh, err := os.UserHomeDir(); err == nil && uh != "" {
			if raw == "~" {
				return uh
			}
			return filepath.Join(uh, raw[2:])
		}
	}
	return raw
}

func NewRealTranscriptProvider(
	home string,
	tuiProv TUIProvider,
	regStore *registry.Store,
	captureScreen func(session string) string,
) *RealTranscriptProvider {
	if tuiProv == nil {
		tuiProv = NewRealTUIProvider()
	}
	var st *transcript.Streamer
	if home != "" {
		st = transcript.NewStreamer(transcript.StreamerOptions{
			StateDir:  home,
			ClaudeDir: claudeConfigDirForHome(home),
		})
	}
	return &RealTranscriptProvider{
		home:          home,
		streamer:      st,
		tui:           tuiProv,
		regStore:      regStore,
		captureScreen: captureScreen,
	}
}

func (p *RealTranscriptProvider) streamerFor(home string) *transcript.Streamer {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.streamer != nil && (home == "" || home == p.home) {
		return p.streamer
	}
	st := transcript.NewStreamer(transcript.StreamerOptions{
		StateDir:  home,
		ClaudeDir: claudeConfigDirForHome(home),
	})
	if p.home == "" || p.home == home {
		p.home = home
		p.streamer = st
	}
	return st
}

func resolveTranscriptSource(engine string, meta registry.Worker) string {
	eng := strings.ToLower(strings.TrimSpace(engine))
	switch eng {
	case "agy":
		return "agy"
	case "codex":
		return "codex"
	case "claude":
		return "claude"
	default:
		// Honor recorded runtime metadata from external agent plugins (e.g., curia-plugins).
		switch strings.ToLower(strings.TrimSpace(meta.String("runtime"))) {
		case "agy":
			return "agy"
		case "codex":
			return "codex"
		case "claude":
			return "claude"
		}
		return "curia"
	}
}

func resolveTranscriptTarget(meta registry.Worker) string {
	if meta == nil {
		return ""
	}
	if tp := strings.TrimSpace(meta.String("transcript_path")); tp != "" {
		return tp
	}
	if sid := strings.TrimSpace(meta.String("session_id")); sid != "" {
		return sid
	}
	if sid := strings.TrimSpace(meta.String("session")); sid != "" {
		return sid
	}
	return ""
}

func (p *RealTranscriptProvider) ResolveTranscriptPath(home, session, engine string, meta registry.Worker) string {
	st := p.streamerFor(home)
	src := resolveTranscriptSource(engine, meta)
	target := resolveTranscriptTarget(meta)

	if src != "curia" && target != "" {
		if resolved, err := st.ResolveSourcePath(src, target); err == nil && resolved != "" {
			return resolved
		}
		if strings.ContainsAny(target, `/\`) && !strings.Contains(target, "..") {
			return filepath.Clean(target)
		}
		if src == "agy" && !strings.Contains(target, "..") && !strings.ContainsAny(target, "\x00\n\r*?[]/\\") {
			return filepath.Join(st.AgyDir, "brain", target, ".system_generated", "logs", "transcript.jsonl")
		}
	}
	if resolved, err := st.ResolveSourcePath("curia", session); err == nil && resolved != "" {
		return resolved
	}
	return ""
}

func (p *RealTranscriptProvider) AgyLiveStreamContext(home, session, engine string, meta registry.Worker) (string, string, bool) {
	if resolveTranscriptSource(engine, meta) != "agy" {
		return "", "", false
	}
	target := resolveTranscriptTarget(meta)
	if target == "" {
		return "", "", false
	}
	return p.streamerFor(home).PeekAgyLiveStreamContext(target)
}

func (p *RealTranscriptProvider) AgyLiveStreamOpenRoundTools(home, session, engine string, meta registry.Worker) []transcript.ToolCall {
	if resolveTranscriptSource(engine, meta) != "agy" {
		return nil
	}
	target := resolveTranscriptTarget(meta)
	if target == "" {
		return nil
	}
	return p.streamerFor(home).PeekAgyOpenRoundToolCalls(target)
}

func (p *RealTranscriptProvider) readSessionTurns(home, session, engine string, meta registry.Worker, opts transcript.ReadTurnsOptions) transcript.TurnsResult {
	st := p.streamerFor(home)
	src := resolveTranscriptSource(engine, meta)
	target := resolveTranscriptTarget(meta)

	if src != "curia" && target != "" {
		if res, err := st.ReadTurns(src, target, opts); err == nil && (res.Path != "" || len(res.Turns) > 0) {
			return res
		}
	}
	res, err := st.ReadTurns("curia", session, opts)
	if err != nil {
		return transcript.TurnsResult{
			Source:       "curia",
			Turns:        []transcript.Turn{},
			LiveSteps:    []transcript.LiveStep{},
			LiveSubtasks: []transcript.LiveSubtask{},
			LiveActions:  []transcript.LiveAction{},
		}
	}
	return res
}

func (p *RealTranscriptProvider) GetTurns(home, session, engine string, meta registry.Worker, after string, limit int) map[string]any {
	var opts transcript.ReadTurnsOptions
	if limit > 0 {
		opts.Limit = limit
	}
	trimmedAfter := strings.TrimSpace(after)
	if strings.HasPrefix(trimmedAfter, "offset:") {
		if off, err := strconv.ParseInt(strings.TrimPrefix(trimmedAfter, "offset:"), 10, 64); err == nil && off >= 0 {
			opts.SinceOffset = &off
		}
	} else if trimmedAfter != "" {
		opts.SinceTurnID = trimmedAfter
	}

	res := p.readSessionTurns(home, session, engine, meta, opts)

	screen := ""
	if p.captureScreen != nil {
		screen = p.captureScreen(session)
	}
	tuiState := p.tui.ProjectScreen(engine, screen)

	liveModel := res.LiveModel
	if liveModel == "" && meta != nil {
		liveModel = meta.String("model")
	}
	turns := res.Turns
	if turns == nil {
		turns = []transcript.Turn{}
	}
	steps := res.LiveSteps
	if steps == nil {
		steps = []transcript.LiveStep{}
	}
	subtasks := res.LiveSubtasks
	if subtasks == nil {
		subtasks = []transcript.LiveSubtask{}
	}
	actions := res.LiveActions
	if actions == nil {
		actions = []transcript.LiveAction{}
	}

	return map[string]any{
		"session":                session,
		"engine":                 engine,
		"source":                 res.Source,
		"path":                   res.Path,
		"turns":                  turns,
		"total_turns":            res.TotalTurns,
		"has_more":               res.HasMore,
		"tui_state":              tuiState,
		"next_after":             fmt.Sprintf("offset:%d", res.Offset),
		"offset":                 res.Offset,
		"live_steps":             steps,
		"live_subtasks":          subtasks,
		"live_thinking":          res.LiveThinking,
		"live_model":             liveModel,
		"live_model_display":     res.LiveModelDisplay,
		"live_actions":           actions,
		"live_metrics":           res.LiveMetrics,
		"live_stream_text":       "",
		"live_stream_tools":      []transcript.ToolCall{},
		"live_stream_updated_at": "",
	}
}

func readCachedWorkerSteps(home, session string) []transcript.LiveStep {
	if home == "" || session == "" || strings.Contains(session, "..") || strings.ContainsAny(session, `/\`) {
		return nil
	}
	p := filepath.Join(home, "workers", session, "steps.json")
	lfi, err := os.Lstat(p)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() || lfi.Size() > 64*1024 {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil || len(raw) == 0 {
		return nil
	}
	return transcript.ParseLiveStepsJSON(raw)
}

func resolveLocalInspectorGoal(home, session string, meta registry.Worker) *transcript.InspectorGoal {
	if home != "" && session != "" && !strings.Contains(session, "..") && !strings.ContainsAny(session, `/\`) {
		if g := transcript.ReadInspectorGoalFile(filepath.Join(home, "workers", session, "initial.md"), "initial.md"); g != nil {
			return g
		}
		if g := transcript.ReadInspectorGoalFile(filepath.Join(home, "workers", session, "task.md"), "task.md"); g != nil {
			return g
		}
	}
	if meta != nil {
		if task := strings.TrimSpace(meta.String("task")); task != "" {
			return transcript.ParseInspectorGoal(task, "meta")
		}
	}
	return nil
}

func resolveInspectorTimeline(home, session string, meta registry.Worker) []transcript.TimelineEntry {
	var timeline []transcript.TimelineEntry
	if home != "" && session != "" && !strings.Contains(session, "..") && !strings.ContainsAny(session, `/\`) {
		timeline = transcript.ParseReportTimeline(
			filepath.Join(home, "reports", session+".log"),
			transcript.DefaultInspectorTimelineLimit,
		)
	}
	if len(timeline) == 0 && meta != nil {
		if ls := strings.TrimSpace(meta.String("last_summary")); ls != "" {
			stType := strings.ToUpper(strings.TrimSpace(meta.String("status")))
			if stType == "" {
				stType = "PROGRESS"
			}
			timeline = []transcript.TimelineEntry{{
				Timestamp: strings.TrimSpace(meta.String("last_report_at")),
				Type:      stType,
				Summary:   ls,
			}}
		}
	}
	if timeline == nil {
		timeline = []transcript.TimelineEntry{}
	}
	return timeline
}

func (p *RealTranscriptProvider) GetInspector(home, session string, meta registry.Worker) map[string]any {
	eng := "claude"
	if meta != nil {
		if a := meta.String("agent"); a != "" {
			eng = a
		}
	}
	res := p.readSessionTurns(home, session, eng, meta, transcript.ReadTurnsOptions{})
	steps := res.LiveSteps
	if len(steps) == 0 {
		if cached := readCachedWorkerSteps(home, session); len(cached) > 0 {
			steps = cached
		}
	}
	if steps == nil {
		steps = []transcript.LiveStep{}
	}
	subtasks := res.LiveSubtasks
	if subtasks == nil {
		subtasks = []transcript.LiveSubtask{}
	}
	goal := resolveLocalInspectorGoal(home, session, meta)
	timeline := resolveInspectorTimeline(home, session, meta)

	children := []map[string]any{}
	regStore := p.regStore
	if regStore == nil && home != "" {
		regStore = registry.New(home)
	}
	if regStore != nil {
		if reg, err := regStore.Read(); err == nil && reg != nil {
			names := make([]string, 0, len(reg.Workers))
			for n := range reg.Workers {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				w := reg.Workers[n]
				if w.String("delegated_by") == session || w.String("for_worker") == session {
					children = append(children, map[string]any{
						"name":         n,
						"status":       w.String("status"),
						"agent":        w.String("agent"),
						"model":        w.String("model"),
						"task":         w.String("task"),
						"last_summary": w.String("last_summary"),
					})
				}
			}
		}
	}

	workdir := ""
	if meta != nil {
		workdir = strings.TrimSpace(meta.String("dir"))
	}
	if workdir == "" {
		workdir = home
	}
	gitDiff := inspectGitDiff(workdir)

	reports := []map[string]any{}
	repDir := filepath.Join(home, "reports")
	if entries, err := os.ReadDir(repDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasPrefix(e.Name(), session) {
				continue
			}
			full := filepath.Join(repDir, e.Name())
			lfi, err := os.Lstat(full)
			if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
				continue
			}
			digest := ""
			if lfi.Size() <= MaxSafeFileBytes {
				if raw, rerr := os.ReadFile(full); rerr == nil {
					sum := sha256.Sum256(raw)
					digest = hex.EncodeToString(sum[:])
				}
			}
			reports = append(reports, map[string]any{
				"path":   full,
				"title":  e.Name(),
				"name":   e.Name(),
				"mtime":  lfi.ModTime().UTC().Format(time.RFC3339),
				"size":   lfi.Size(),
				"sha256": digest,
			})
		}
	}

	workerMeta := map[string]any{}
	for k, v := range meta {
		workerMeta[k] = v
	}

	return map[string]any{
		"session":     session,
		"worker_meta": workerMeta,
		"goal":        goal,
		"steps":       steps,
		"timeline":    timeline,
		"subtasks":    subtasks,
		"children":    children,
		"git_diff":    gitDiff,
		"reports":     reports,
		"leftovers":   []any{},
	}
}

func inspectGitDiff(workdir string) map[string]any {
	gitDiff := map[string]any{
		"workdir":     workdir,
		"repo_dir":    workdir,
		"is_git_repo": false,
		"files":       []map[string]any{},
	}
	if workdir == "" {
		return gitDiff
	}
	fi, err := os.Stat(filepath.Join(workdir, ".git"))
	if err != nil || (!fi.IsDir() && !fi.Mode().IsRegular()) {
		return gitDiff
	}
	gitDiff["is_git_repo"] = true
	if _, err := exec.LookPath("git"); err != nil {
		return gitDiff
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if brOut, err := exec.CommandContext(ctx, "git", "-C", workdir, "rev-parse", "--abbrev-ref", "HEAD").Output(); err == nil {
		if br := strings.TrimSpace(string(brOut)); br != "" {
			gitDiff["branch"] = br
		}
	}
	if stOut, err := exec.CommandContext(ctx, "git", "-C", workdir, "status", "--porcelain", "--untracked-files=normal").Output(); err == nil {
		files := []map[string]any{}
		for _, line := range strings.Split(strings.TrimRight(string(stOut), "\r\n"), "\n") {
			if len(line) < 4 {
				continue
			}
			statusCode := strings.TrimSpace(line[:2])
			fp := strings.TrimSpace(line[3:])
			if fp == "" {
				continue
			}
			files = append(files, map[string]any{
				"path":   fp,
				"status": statusCode,
			})
			if len(files) >= 200 {
				break
			}
		}
		gitDiff["files"] = files
	}
	return gitDiff
}

// ---------- Real Phase 2A Memory & Insights Provider (internal/memory) ----------

var safeMemoryFileRe = regexp.MustCompile(`^[A-Za-z0-9._-]+\.md$`)

type insightsCacheEntry struct {
	at   time.Time
	data map[string]any
}

type RealMemoryProvider struct {
	mu            sync.Mutex
	home          string
	engine        *memory.Engine
	insightsCache map[string]insightsCacheEntry
}

func NewRealMemoryProvider(home string) *RealMemoryProvider {
	var eng *memory.Engine
	if home != "" {
		eng = memory.NewEngine(home, 0.55)
	}
	return &RealMemoryProvider{
		home:          home,
		engine:        eng,
		insightsCache: map[string]insightsCacheEntry{},
	}
}

func (p *RealMemoryProvider) engineFor(home string) *memory.Engine {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.engine != nil && (home == "" || home == p.home) {
		return p.engine
	}
	eng := memory.NewEngine(home, 0.55)
	if p.home == "" || p.home == home {
		p.home = home
		p.engine = eng
	}
	return eng
}

func (p *RealMemoryProvider) Query(home, q, project, memType string, limit int) (map[string]any, error) {
	if limit <= 0 {
		limit = 200
	}
	eng := p.engineFor(home)
	res := eng.QueryCatalog(q, project, memType, limit)
	return map[string]any{
		"items": res.Items,
		"health": map[string]any{
			"ok":           len(res.Health.Orphans) == 0 && len(res.Health.BrokenLinks) == 0,
			"total":        res.Health.Total,
			"total_files":  res.Health.Total,
			"indexed":      res.Health.Indexed,
			"orphans":      res.Health.Orphans,
			"broken_links": res.Health.BrokenLinks,
			"duplicates":   res.Health.Duplicates,
		},
		"categories": res.Categories,
	}, nil
}

func (p *RealMemoryProvider) ReadItem(home, file string) (map[string]any, error) {
	f := strings.TrimSpace(file)
	if f == "" {
		return nil, &BadRequestError{Msg: "file query parameter is required"}
	}
	if strings.Contains(f, "/") || strings.Contains(f, "\\") || strings.Contains(f, "..") || !safeMemoryFileRe.MatchString(f) {
		return nil, &PathAccessError{Msg: "invalid memory file name"}
	}
	if strings.EqualFold(f, "GEMINI.md") {
		return nil, &PathAccessError{Msg: "GEMINI.md is forbidden"}
	}

	memDir := filepath.Join(home, "memory")
	dirLfi, err := os.Lstat(memDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, &NotFoundError{Msg: "memory item not found"}
		}
		return nil, &PathAccessError{Msg: "cannot stat memory directory"}
	}
	if dirLfi.Mode()&os.ModeSymlink != 0 || !dirLfi.IsDir() {
		return nil, &PathAccessError{Msg: "symlink memory directory is forbidden"}
	}

	full := filepath.Join(memDir, f)
	lfi, err := os.Lstat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, &NotFoundError{Msg: "memory item not found"}
		}
		return nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, &PathAccessError{Msg: "symlink memory file is forbidden"}
	}

	rootDir, err := os.OpenRoot(memDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, &NotFoundError{Msg: "memory item not found"}
		}
		return nil, &PathAccessError{Msg: "cannot open memory root"}
	}
	defer rootDir.Close()

	fh, err := rootDir.OpenFile(f, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, &NotFoundError{Msg: "memory item not found"}
		}
		return nil, &PathAccessError{Msg: "memory file access denied"}
	}
	defer fh.Close()

	st, err := fh.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, &PathAccessError{Msg: "memory file is not regular"}
	}
	raw, err := io.ReadAll(io.LimitReader(fh, MaxSafeFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > MaxSafeFileBytes {
		return nil, &BodyTooLargeError{Msg: "memory item exceeds size limit"}
	}

	fm, _ := memory.ParseFrontmatter(string(raw))
	title := ""
	if t, ok := fm["title"].(string); ok && strings.TrimSpace(t) != "" {
		title = strings.TrimSpace(t)
	} else if n, ok := fm["name"].(string); ok && strings.TrimSpace(n) != "" {
		title = strings.TrimSpace(n)
	} else {
		title = strings.TrimSuffix(f, ".md")
	}
	return map[string]any{
		"file":       f,
		"title":      title,
		"content":    string(raw),
		"updated_at": st.ModTime().UTC().Format(time.RFC3339),
	}, nil
}

func (p *RealMemoryProvider) BuildBrief(home, projectDir, prompt string, topK int) (map[string]any, error) {
	if strings.TrimSpace(projectDir) == "" {
		return nil, &BadRequestError{Msg: "project_dir is required"}
	}
	if topK < 0 || topK > 50 {
		return nil, &BadRequestError{Msg: "top_k must be between 0 and 50"}
	}
	if topK == 0 {
		topK = 5
	}
	eng := p.engineFor(home)
	brief := eng.BuildProjectBrief(projectDir, prompt, topK)
	return map[string]any{
		"project_dir":    brief.ProjectDir,
		"items":          brief.Items,
		"markdown_brief": brief.MarkdownBrief,
	}, nil
}

func (p *RealMemoryProvider) GetInsights(home string, refresh bool) (map[string]any, error) {
	const ttl = 300 * time.Second
	p.mu.Lock()
	if !refresh {
		if ent, ok := p.insightsCache[home]; ok && time.Since(ent.at) < ttl {
			p.mu.Unlock()
			return ent.data, nil
		}
	}
	p.mu.Unlock()

	analyzer := insights.NewAnalyzer(home)
	res, err := analyzer.Analyze(true)
	if err != nil {
		return nil, err
	}

	eng := p.engineFor(home)
	cat := eng.QueryCatalog("", "", "", 200)

	recs := append([]string{}, res.Recommendations...)
	if len(cat.Health.Orphans) > 0 {
		recs = append(recs, fmt.Sprintf("Run `curia memory rebuild` to index %d orphan memory file(s).", len(cat.Health.Orphans)))
	}
	if len(cat.Health.BrokenLinks) > 0 {
		recs = append(recs, fmt.Sprintf("Resolve %d broken memory link(s) detected by `curia memory doctor`.", len(cat.Health.BrokenLinks)))
	}
	if len(cat.Health.Duplicates) > 0 {
		recs = append(recs, fmt.Sprintf("Review %d near-duplicate memory pair(s) for consolidation.", len(cat.Health.Duplicates)))
	}
	res.Recommendations = recs

	// Convert typed Result into map[string]any for API response parity.
	rawBytes, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(rawBytes, &out); err != nil {
		return nil, err
	}

	p.mu.Lock()
	p.insightsCache[home] = insightsCacheEntry{at: time.Now(), data: out}
	p.mu.Unlock()
	return out, nil
}

// ---------- Real Phase 2A Usage & Quota Provider (internal/usage) ----------

type RealUsageProvider struct {
	collector *usage.Collector
}

func NewRealUsageProvider() *RealUsageProvider {
	return &RealUsageProvider{collector: usage.NewCollector()}
}

func defaultUsageDirs() (agyDir string, claudeDirs, codexDirs []string) {
	userHome, _ := os.UserHomeDir()
	agyDir = strings.TrimSpace(os.Getenv("AGY_DATA_DIR"))
	if agyDir == "" && userHome != "" {
		agyDir = filepath.Join(userHome, ".gemini", "antigravity-cli")
	}
	if cd := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); cd != "" {
		claudeDirs = []string{cd}
	} else if userHome != "" {
		claudeDirs = []string{filepath.Join(userHome, ".claude")}
	}
	if cx := strings.TrimSpace(os.Getenv("CODEX_HOME")); cx != "" {
		codexDirs = []string{cx}
	} else if userHome != "" {
		codexDirs = []string{filepath.Join(userHome, ".codex")}
	}
	return agyDir, claudeDirs, codexDirs
}

func (p *RealUsageProvider) SessionMetrics(home, engine, sessionID, model, transcriptPath string) *usage.SessionMetrics {
	ctx := p.SessionContext(home, engine, sessionID, model, transcriptPath, nil)
	if ctx == nil || (ctx.TokensTotal == nil && ctx.ContextTokens == nil) {
		return nil
	}
	m := ctx.SessionMetrics
	return &m
}

func (p *RealUsageProvider) SessionContext(home, engine, sessionID, model, transcriptPath string, customPrices map[string][usage.UsageParts]float64) *usage.SessionContext {
	if strings.TrimSpace(sessionID) == "" && strings.TrimSpace(transcriptPath) == "" {
		return nil
	}
	agyDir, claudeDirs, codexDirs := defaultUsageDirs()
	var extraRoots []string
	if home != "" {
		extraRoots = []string{home}
	}
	claudeSettingsPath := ""
	if len(claudeDirs) > 0 && claudeDirs[0] != "" {
		claudeSettingsPath = filepath.Join(claudeDirs[0], "settings.json")
	}
	sc := p.collector.CollectSessionContext(usage.SessionCollectOptions{
		Engine:             engine,
		SessionID:          sessionID,
		Model:              model,
		TranscriptPath:     transcriptPath,
		AgyDir:             agyDir,
		ClaudeDirs:         claudeDirs,
		CodexDirs:          codexDirs,
		ClaudeSettingsPath: claudeSettingsPath,
		ExtraRoots:         extraRoots,
	}, customPrices)
	if sc.TokensTotal == nil && sc.ContextTokens == nil {
		return nil
	}
	return &sc
}

func (p *RealUsageProvider) InvalidateTodayCache() {
	if p != nil && p.collector != nil {
		p.collector.ClearTodaySummaryCache()
	}
}

func (p *RealUsageProvider) CostAndQuota(home string, cfg map[string]any, reg *registry.Registry) map[string]any {
	sources := make([]usage.SessionSource, 0)

	secAgent := ""
	secModel := ""
	if cfg != nil {
		if v, ok := cfg["secretary_agent"].(string); ok {
			secAgent = strings.TrimSpace(v)
		}
		if v, ok := cfg["agy_secretary_model"].(string); ok && strings.TrimSpace(v) != "" {
			secModel = strings.TrimSpace(v)
		} else if v, ok := cfg["secretary_model"].(string); ok && strings.TrimSpace(v) != "" {
			secModel = strings.TrimSpace(v)
		}
	}
	if secAgent == "" && home != "" {
		secAgent = strings.TrimSpace(config.Load(home).SecretaryAgent)
	}
	for _, secSrc := range usage.SecretarySessionSources(home, secAgent) {
		if secSrc.Model == "" && secModel != "" {
			secSrc.Model = secModel
		}
		sources = append(sources, secSrc)
	}

	if reg != nil {
		names := make([]string, 0, len(reg.Workers))
		for n := range reg.Workers {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			w := reg.Workers[n]
			sid := strings.TrimSpace(w.String("session_id"))
			if sid == "" {
				sid = strings.TrimSpace(w.String("session"))
			}
			tp := strings.TrimSpace(w.String("transcript_path"))
			if sid == "" && tp == "" {
				continue
			}
			eng := strings.TrimSpace(w.String("agent"))
			if eng == "" {
				eng = "claude"
			}
			sources = append(sources, usage.SessionSource{
				Engine:         eng,
				SessionID:      sid,
				Model:          w.String("model"),
				TranscriptPath: tp,
			})
		}
	}

	agyDir, claudeDirs, codexDirs := defaultUsageDirs()
	summary := p.collector.CollectTodaySummary(usage.TodaySummaryOptions{
		Home:           home,
		SessionSources: sources,
		AgyDir:         agyDir,
		ClaudeDirs:     claudeDirs,
		CodexDirs:      codexDirs,
		CustomPrices:   usage.CustomPricesFromRaw(cfg),
	})

	todayUSD := 0.0
	if summary.ComputedUSD != nil {
		todayUSD = *summary.ComputedUSD
	}
	var inpTok, outTok, cacheWriteTok, cacheReadTok, totalTok int64
	if summary.TokensToday != nil {
		totalTok = *summary.TokensToday
	}
	if summary.TokenBreakdownToday != nil {
		inpTok = summary.TokenBreakdownToday.InputTokens
		cacheWriteTok = summary.TokenBreakdownToday.CacheCreationTokens
		cacheReadTok = summary.TokenBreakdownToday.CacheReadTokens
		outTok = summary.TokenBreakdownToday.OutputTokens
	}

	out := map[string]any{
		"today_usd":             todayUSD,
		"computed_usd":          summary.ComputedUSD,
		"tokens_today":          totalTok,
		"input_tokens":          inpTok,
		"output_tokens":         outTok,
		"cache_creation_tokens": cacheWriteTok,
		"cache_read_tokens":     cacheReadTok,
		"cache_hit_rate":        summary.CacheHitRate,
		"token_breakdown_today": summary.TokenBreakdownToday,
		"buckets":               []usage.QuotaBucket{},
	}

	now := time.Now()
	if pq := usage.ReadAgyQuota(home, secModel, now, 15*time.Minute); pq != nil {
		out["buckets"] = pq.Buckets
		out["quota"] = pq
		for _, b := range pq.Buckets {
			usedPct := math.RoundToEven((100.0-b.RemainingPct)*10.0) / 10.0
			if usedPct < 0 {
				usedPct = 0
			}
			if usedPct > 100 {
				usedPct = 100
			}
			switch b.Label {
			case "5h":
				out["agy_5h_used_pct"] = usedPct
				out["agy_5h_remaining_pct"] = b.RemainingPct
				if b.ResetTime != "" {
					out["agy_5h_reset_at"] = b.ResetTime
				}
			case "7d":
				out["agy_7d_used_pct"] = usedPct
				out["agy_7d_remaining_pct"] = b.RemainingPct
				if b.ResetTime != "" {
					out["agy_7d_reset_at"] = b.ResetTime
				}
			}
		}
	}
	if dec := usage.CheckBudget(home, "", todayUSD, 0, now); dec.Active {
		out["budget"] = dec
	}

	// Preserve any additional legacy keys from agy-quota.json without overwriting computed totals.
	if b, err := os.ReadFile(filepath.Join(home, "agy-quota.json")); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil && m != nil {
			for k, v := range m {
				if _, exists := out[k]; !exists {
					out[k] = v
				}
			}
		}
	}
	return out
}

// ---------- Real Phase 2A Plugin / Models / Commands Provider (internal/plugins) ----------

type RealPluginProvider struct {
	mu      sync.Mutex
	home    string
	manager *plugins.Manager
}

func NewRealPluginProvider(home string, handlers plugins.HostHandlers) *RealPluginProvider {
	var mgr *plugins.Manager
	if home != "" {
		mgr = plugins.NewManager(home, handlers)
	}
	return &RealPluginProvider{
		home:    home,
		manager: mgr,
	}
}

func (p *RealPluginProvider) Manager() *plugins.Manager {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.manager == nil {
		p.manager = plugins.NewManager(p.home, plugins.HostHandlers{})
	}
	return p.manager
}

func (p *RealPluginProvider) ListPlugins(ctx context.Context) map[string]any {
	mgr := p.Manager()
	records, warnings := mgr.DiscoverAndSync(ctx)
	if records == nil {
		records = []plugins.PluginRecord{}
	}
	if warnings == nil {
		warnings = []plugins.DiscoveryWarning{}
	}
	return map[string]any{
		"ok":       true,
		"builtins": plugins.BuiltinAgents(),
		"plugins":  records,
		"warnings": warnings,
	}
}

func (p *RealPluginProvider) ListModels(home, engine string, refresh bool) (map[string]any, error) {
	builtins := plugins.BuiltinAgents()
	byID := make(map[string]plugins.BuiltinAgent, len(builtins))
	for _, b := range builtins {
		byID[b.ID] = b
	}

	// Discover external agent plugins installed under <home>/plugins/ (cache-backed).
	var extAgentRecs []plugins.PluginRecord
	if home != "" {
		if st, err := os.Stat(filepath.Join(home, "plugins")); err == nil && st.IsDir() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			extAgentRecs = p.Manager().ExternalAgents(ctx)
			cancel()
		}
	}
	extByID := make(map[string]plugins.PluginRecord, len(extAgentRecs))
	for _, rec := range extAgentRecs {
		id := strings.ToLower(strings.TrimSpace(rec.Manifest.Agent.ID))
		if id == "" {
			id = strings.ToLower(rec.Plugin.Name)
		}
		if _, isBuiltin := byID[id]; !isBuiltin {
			extByID[id] = rec
		}
	}
	if engine != "" {
		want := strings.ToLower(strings.TrimSpace(engine))
		_, okBuiltin := byID[want]
		_, okExt := extByID[want]
		if !okBuiltin && !okExt {
			return nil, &BadRequestError{Msg: fmt.Sprintf("unsupported engine %q", engine)}
		}
	}

	cfg := config.Load(home)
	configDefault := func(key, fallback string) string {
		if key == "" {
			return fallback
		}
		if v, ok := cfg.Raw[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return fallback
	}

	// Built-in canonical model catalogs enriched by config.json & cached agy-models.json.
	defaultCatalog := map[string]struct {
		def    string
		models []map[string]any
	}{
		"agy": {
			def: configDefault("agy_worker_model", "gemini-4-neon-high"),
			models: []map[string]any{
				{"id": "gemini-4-neon-high", "label": "Gemini 4 Neon (High)", "is_default": true},
				{"id": "gemini-4-neon-medium", "label": "Gemini 4 Neon (Medium)", "is_default": false},
			},
		},
		"claude": {
			def: configDefault("worker_model", "claude-sonnet-4-5"),
			models: []map[string]any{
				{"id": "claude-sonnet-4-5", "label": "Claude Sonnet 4.5", "is_default": true},
				{"id": "claude-opus-4-5", "label": "Claude Opus 4.5", "is_default": false},
			},
		},
		"codex": {
			def: configDefault("codex_worker_model", "gpt-5.3-codex"),
			models: []map[string]any{
				{"id": "gpt-5.3-codex", "label": "GPT-5.3 Codex", "is_default": true},
			},
		},
		"cursor": {
			def: configDefault("cursor_worker_model", "auto"),
			models: []map[string]any{
				{"id": "auto", "label": "Auto", "is_default": true},
			},
		},
	}

	// Load cached agy models if present in <home>/agy-models.json.
	agySource := "builtin"
	if home != "" {
		if raw, err := os.ReadFile(filepath.Join(home, "agy-models.json")); err == nil {
			var parsed struct {
				Models []map[string]any `json:"models"`
			}
			if json.Unmarshal(raw, &parsed) == nil && len(parsed.Models) > 0 {
				entry := defaultCatalog["agy"]
				entry.models = parsed.Models
				defaultCatalog["agy"] = entry
				agySource = "cache"
			}
		}
	}

	engines := map[string]any{}
	for _, b := range builtins {
		cat := defaultCatalog[b.ID]
		src := "builtin"
		if b.ID == "agy" {
			src = agySource
		}
		engines[b.ID] = map[string]any{
			"engine":          b.ID,
			"label":           b.Label,
			"runtime":         b.Runtime,
			"installed":       plugins.BuiltinAgentAvailable(b.ID),
			"supports_remote": b.SupportsRemote,
			"source":          src,
			"default_model":   cat.def,
			"models":          cat.models,
		}
	}
	for id, rec := range extByID {
		ag := rec.Manifest.Agent
		lbl := ag.Label
		if lbl == "" {
			lbl = rec.Plugin.Name
		}
		engines[id] = map[string]any{
			"engine":          id,
			"label":           lbl,
			"runtime":         ag.Runtime,
			"installed":       true,
			"supports_remote": ag.SupportsRemote,
			"source":          "plugin",
			"default_model":   configDefault(ag.ModelKey, ag.DefaultModel),
			"models":          []map[string]any{},
		}
	}

	resp := map[string]any{
		"ok":      true,
		"engines": engines,
	}
	if engine != "" {
		key := strings.ToLower(strings.TrimSpace(engine))
		if em, ok := engines[key].(map[string]any); ok {
			for k, v := range em {
				resp[k] = v
			}
		}
	}
	return resp, nil
}

func (p *RealPluginProvider) SessionCommands(session, engine string, voiceActive bool, voiceMode string) map[string]any {
	if engine == "" {
		engine = "claude"
	}
	if voiceMode == "" {
		voiceMode = "default"
	}
	engKey := strings.ToLower(strings.TrimSpace(engine))
	voiceSupported := engKey == "agy" || engKey == "claude"

	commands := []map[string]any{
		{"command": "/model", "usage": "/model <id>", "description": "Switch model", "category": "model", "supports_args": true},
		{"command": "/compact", "usage": "/compact", "description": "Compact context", "category": "context", "supports_args": false},
		{"command": "/clear", "usage": "/clear", "description": "Clear conversation", "category": "context", "supports_args": false},
	}
	switch engKey {
	case "agy":
		commands = append(commands,
			map[string]any{"command": "/context", "usage": "/context", "description": "Inspect context window usage", "category": "context", "supports_args": false},
			map[string]any{"command": "/usage", "usage": "/usage", "description": "View model quota usage", "category": "info", "supports_args": false},
			map[string]any{"command": "/statusline", "usage": "/statusline", "description": "Configure CLI status line", "category": "config", "supports_args": false},
			map[string]any{"command": "/tasks", "usage": "/tasks", "description": "Show background tasks", "category": "info", "supports_args": false},
			map[string]any{"command": "/effort", "usage": "/effort <level>", "description": "Set reasoning effort", "category": "model", "supports_args": true},
			map[string]any{"command": "/diff", "usage": "/diff", "description": "Inspect workspace diff", "category": "workflow", "supports_args": false},
			map[string]any{"command": "/plan", "usage": "/plan", "description": "Enter planning mode", "category": "mode", "supports_args": true},
			map[string]any{"command": "/settings", "usage": "/settings", "description": "Open CLI settings", "category": "config", "supports_args": false},
			map[string]any{"command": "/permissions", "usage": "/permissions", "description": "Manage tool permissions", "category": "config", "supports_args": false},
			map[string]any{"command": "/agents", "usage": "/agents", "description": "List available agents", "category": "info", "supports_args": false},
			map[string]any{"command": "/skills", "usage": "/skills", "description": "List available skills", "category": "info", "supports_args": false},
			map[string]any{"command": "/hooks", "usage": "/hooks", "description": "Manage hook configurations", "category": "config", "supports_args": false},
			map[string]any{"command": "/credits", "usage": "/credits", "description": "Show remaining credits", "category": "info", "supports_args": false},
			map[string]any{"command": "/help", "usage": "/help", "description": "Show available CLI commands", "category": "info", "supports_args": false},
		)
	case "claude":
		commands = append(commands,
			map[string]any{"command": "/context", "usage": "/context", "description": "Inspect context window usage", "category": "context", "supports_args": false},
			map[string]any{"command": "/status", "usage": "/status", "description": "Show session status", "category": "info", "supports_args": false},
			map[string]any{"command": "/cost", "usage": "/cost", "description": "Show token usage and cost", "category": "info", "supports_args": false},
			map[string]any{"command": "/plan", "usage": "/plan", "description": "Toggle planning mode", "category": "mode", "supports_args": true},
			map[string]any{"command": "/review", "usage": "/review", "description": "Review current changes", "category": "workflow", "supports_args": true},
			map[string]any{"command": "/memory", "usage": "/memory", "description": "Inspect or edit memory files", "category": "config", "supports_args": false},
			map[string]any{"command": "/mcp", "usage": "/mcp", "description": "Show MCP server status", "category": "info", "supports_args": false},
			map[string]any{"command": "/settings", "usage": "/settings", "description": "Open CLI settings", "category": "config", "supports_args": false},
			map[string]any{"command": "/help", "usage": "/help", "description": "Show available CLI commands", "category": "info", "supports_args": false},
		)
	case "codex":
		commands = append(commands,
			map[string]any{"command": "/status", "usage": "/status", "description": "Show session status and limits", "category": "info", "supports_args": false},
			map[string]any{"command": "/diff", "usage": "/diff", "description": "Show git diff summary", "category": "workflow", "supports_args": false},
			map[string]any{"command": "/review", "usage": "/review", "description": "Review workspace changes", "category": "workflow", "supports_args": true},
			map[string]any{"command": "/plan", "usage": "/plan", "description": "Switch into planning mode", "category": "mode", "supports_args": true},
			map[string]any{"command": "/permissions", "usage": "/permissions", "description": "Inspect or change approval policy", "category": "config", "supports_args": false},
			map[string]any{"command": "/help", "usage": "/help", "description": "Show available CLI commands", "category": "info", "supports_args": false},
		)
	default:
		commands = append(commands,
			map[string]any{"command": "/status", "usage": "/status", "description": "Show session status", "category": "info", "supports_args": false},
			map[string]any{"command": "/plan", "usage": "/plan", "description": "Enter planning mode", "category": "mode", "supports_args": true},
			map[string]any{"command": "/review", "usage": "/review", "description": "Review current changes", "category": "workflow", "supports_args": true},
			map[string]any{"command": "/help", "usage": "/help", "description": "Show available CLI commands", "category": "info", "supports_args": false},
		)
	}
	if voiceSupported {
		voiceUsage := "/voice"
		voiceDesc := "Toggle native voice dictation"
		voiceSupportsArgs := false
		if engKey == "agy" {
			voiceUsage = "/voice [dictate|live]"
			voiceDesc = "Start native voice input"
			voiceSupportsArgs = true
		}
		commands = append(commands, map[string]any{
			"command":       "/voice",
			"usage":         voiceUsage,
			"description":   voiceDesc,
			"category":      "voice",
			"supports_args": voiceSupportsArgs,
		})
	}
	if b, ok := plugins.LookupBuiltinAgent(engKey); ok {
		if b.ResumeCmd != "" {
			commands = append(commands, map[string]any{
				"command":       "/resume",
				"usage":         "/resume [id]",
				"description":   "Resume session",
				"category":      "session",
				"supports_args": true,
			})
		}
	}

	// Include commands exposed by discovered external plugins (cache-backed, zero idle overhead).
	if p.home != "" {
		if st, err := os.Stat(filepath.Join(p.home, "plugins")); err == nil && st.IsDir() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			records, _ := p.Manager().DiscoverAndSync(ctx)
			cancel()
			for _, rec := range records {
				if rec.Unhealthy || rec.Manifest == nil {
					continue
				}
				for _, cmdSpec := range rec.Manifest.Commands {
					commands = append(commands, map[string]any{
						"command":       fmt.Sprintf("/plugin %s %s", rec.Plugin.Name, cmdSpec.Name),
						"usage":         fmt.Sprintf("curia plugin %s %s", rec.Plugin.Name, cmdSpec.Name),
						"description":   cmdSpec.Summary,
						"category":      "plugin",
						"plugin":        rec.Plugin.Name,
						"supports_args": true,
					})
				}
			}
		}
	}

	return map[string]any{
		"session":         session,
		"engine":          engine,
		"voice_supported": voiceSupported,
		"voice_active":    voiceActive,
		"voice_mode":      voiceMode,
		"commands":        commands,
	}
}
