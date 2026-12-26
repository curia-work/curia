package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
)

const (
	CursorFallbackModel = "gpt-5.6-sol-high"
	DefaultCursorModel  = "gemini-4-neon[context=1m,reasoning_effort=high]"
	DefaultCursorNice   = 10
	CursorModelsTTL     = time.Hour
	CursorProbeTTL      = 24 * time.Hour
)

var (
	cursorUpRE          = regexp.MustCompile(`Cursor Agent|Add a follow-up|ctrl\+c to stop`)
	cursorListLineRE    = regexp.MustCompile(`(?m)^(\S+) - (.+)$`)
	cursorPromptMarkRE  = regexp.MustCompile(`^\s*→ `)
	cursorErrorLineRE   = regexp.MustCompile(`\b(?:Error|error|ERROR)\b|Blocked|blocked`)
	cursorCtxSizeWordRE = regexp.MustCompile(`^\d+[km]$`)

	cursorEffortWords = map[string]bool{
		"none": true, "minimal": true, "low": true, "medium": true,
		"high": true, "xhigh": true, "max": true, "fast": true, "thinking": true,
	}
)

// CursorAgent implements the built-in Cursor Agent (`agent`) core engine.
type CursorAgent struct{}

// NewCursorAgent constructs the built-in Cursor Agent adapter.
func NewCursorAgent() *CursorAgent {
	return &CursorAgent{}
}

func (c *CursorAgent) Spec() Spec {
	return Spec{
		ID:             "cursor",
		Label:          "Cursor",
		Describe:       "Cursor agent",
		External:       true,
		HasUsage:       false,
		SupportsRemote: false,
		Commands:       []string{"agent"},
		ModelKey:       "cursor_worker_model",
		ResumeCmd:      "agent --resume",
		InterruptKey:   "C-c",
		SendBusy:       "queued until its turn ends",
		Protocol:       "cursor",
		HookEvents: map[string]string{
			"sessionStart":       "start",
			"beforeSubmitPrompt": "prompt",
			"stop":               "stop",
		},
		Nags:          3,
		UpAfterSec:    4,
		StartWaitSec:  8,
		FallbackModel: CursorFallbackModel,
		Source:        "builtin",
	}
}

func (c *CursorAgent) DefaultModel(cfg *config.Config) string {
	return configString(cfg, "cursor_worker_model", DefaultCursorModel)
}

func (c *CursorAgent) Available(ctx *RuntimeContext, cfg *config.Config) Availability {
	return checkBaseAvailability(ctx, cfg, c.Spec(), nil)
}

// CursorMaxRunning returns the effective concurrency limit for local Cursor workers
// (explicit config value where 0 means unlimited; nil/"auto" defaults to max(1, NumCPU/2)).
func CursorMaxRunning(ctx *RuntimeContext, cfg *config.Config) int {
	nctx := normalizeCtx(ctx)
	if n, ok := configInt(cfg, "cursor_max_running", 0); ok {
		if n < 0 {
			return 0
		}
		return n
	}
	cpus := nctx.NumCPU()
	if cpus < 2 {
		return 1
	}
	return cpus / 2
}

func (c *CursorAgent) CheckRoom(ctx *RuntimeContext, cfg *config.Config, action, excludeWorker string) error {
	nctx := normalizeCtx(ctx)
	limit := CursorMaxRunning(nctx, cfg)
	if limit <= 0 || nctx.ActiveWorkers == nil {
		return nil
	}
	busy := nctx.ActiveWorkers("cursor", excludeWorker)
	if len(busy) >= limit {
		return fmt.Errorf("%s: %d Cursor workers are already at work (%s), the limit (cursor_max_running in config.json) is %d. Wait for one to finish, or do it with a subagent or yourself",
			action, len(busy), strings.Join(busy, ", "), limit)
	}
	return nil
}

// CursorNiceArgs returns `["nice", "-n", "<N>"]` when cursor_nice > 0 and `nice` is on PATH.
func CursorNiceArgs(ctx *RuntimeContext, cfg *config.Config) []string {
	nctx := normalizeCtx(ctx)
	n, ok := configInt(cfg, "cursor_nice", DefaultCursorNice)
	if !ok {
		n = DefaultCursorNice
	}
	if n <= 0 {
		return nil
	}
	if _, err := nctx.LookPath("nice"); err != nil {
		return nil
	}
	return []string{"nice", "-n", fmt.Sprintf("%d", n)}
}

func (c *CursorAgent) BuildCommand(ctx *RuntimeContext, req LaunchRequest) (CommandSpec, error) {
	nctx := normalizeCtx(ctx)
	curiaHome := resolveCuriaHome(req.CuriaHome, req.Config)
	curiaBin := resolveCuriaBin(req.CuriaBin)

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = c.DefaultModel(req.Config)
	}

	niceArgs := CursorNiceArgs(nctx, req.Config)

	argv := append([]string(nil), niceArgs...)
	argv = append(argv, "agent", "--model", model, "--trust")
	argv = append(argv, req.ExtraArgs...)
	if req.ResumeID != "" {
		argv = append(argv, c.ResumeArgs(req.ResumeID)...)
	}
	if req.IncludePrompt && req.WorkerDir != "" {
		initialPath := filepath.Join(req.WorkerDir, "initial.md")
		if req.Remote != nil && req.Remote.InitialMD != "" {
			initialPath = req.Remote.InitialMD
		}
		argv = append(argv, PointerMessage(initialPath, langOf(req.Config)))
	}

	env := map[string]string{
		"CURIA_WORKER": req.WorkerName,
		"CURIA_HOME":   curiaHome,
	}
	shellCmd := FormatShellCommand(env, argv)

	// Spawn uses `hook cursor-launch` which retries once on transient model refusal
	// and falls back to CursorFallbackModel if refused twice.
	spawnEnv := map[string]string{
		"CURIA_MODEL": model,
		"CURIA_HOME":  curiaHome,
	}
	spawnArgv := append([]string(nil), niceArgs...)
	spawnArgv = append(spawnArgv, curiaBin, "hook", "cursor-launch", req.WorkerName)
	spawnCmd := FormatShellCommand(spawnEnv, spawnArgv)

	return CommandSpec{
		Env:          env,
		Argv:         argv,
		ShellCommand: shellCmd,
		SpawnCommand: spawnCmd,
	}, nil
}

func (c *CursorAgent) ResumeArgs(resumeID string) []string {
	sid := strings.TrimSpace(resumeID)
	if sid == "" {
		return nil
	}
	return []string{"--resume", sid}
}

func (c *CursorAgent) ResumeHint(resumeID string) string {
	sid := strings.TrimSpace(resumeID)
	if sid == "" {
		return "agent --resume"
	}
	return "agent --resume " + sid
}

func cursorConfigDir(ctx *RuntimeContext) string {
	nctx := normalizeCtx(ctx)
	if h := nctx.home(); h != "" {
		return filepath.Join(h, ".cursor")
	}
	return ".cursor"
}

func (c *CursorAgent) ConversationExists(ctx *RuntimeContext, sessionID string) bool {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || strings.ContainsAny(sid, `/\`) || strings.Contains(sid, "..") {
		return false
	}
	pattern := filepath.Join(cursorConfigDir(ctx), "chats", "*", sid)
	matches, err := filepath.Glob(pattern)
	return err == nil && len(matches) > 0
}

func (c *CursorAgent) HooksFile(ctx *RuntimeContext) string {
	return filepath.Join(cursorConfigDir(ctx), "hooks.json")
}

func (c *CursorAgent) InstallHooks(ctx *RuntimeContext, opts HookInstallOptions) (HookInstallResult, error) {
	nctx := normalizeCtx(ctx)
	path := opts.HooksFileOverride
	if path == "" {
		path = c.HooksFile(nctx)
	}
	return installGlobalHooksFile(
		path,
		map[string]any{"version": 1, "hooks": map[string]any{}},
		c.Spec().HookEvents,
		"cursor",
		resolveCuriaBin(opts.CuriaBin),
		func(_ string, command string) map[string]any {
			return map[string]any{"type": "command", "command": command}
		},
		nctx.Now(),
	)
}

func (c *CursorAgent) SessionIDFromPayload(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	for _, k := range []string{"session_id", "conversation_id"} {
		if s, ok := payload[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func (c *CursorAgent) StartReply(rules string) map[string]any {
	return map[string]any{"additional_context": rules}
}

func (c *CursorAgent) StopEvent(payload map[string]any) (string, int) {
	status, _ := payload["status"].(string)
	if status == "" {
		status = "completed"
	}
	loopCount := 0
	switch v := payload["loop_count"].(type) {
	case float64:
		loopCount = int(v)
	case int:
		loopCount = v
	}
	return status, loopCount
}

func (c *CursorAgent) StopReply(reminder string) map[string]any {
	if reminder == "" {
		return nil
	}
	return map[string]any{"followup_message": reminder}
}

func (c *CursorAgent) EvaluateDialog(_ string) DialogAction {
	return DialogAction{Kind: "none"}
}

func (c *CursorAgent) ScreenUp(screen string) bool {
	return cursorUpRE.MatchString(strings.TrimRight(screen, "\r\n \t"))
}

// ---------- Cursor model catalog, probing, and preflight ----------

type cursorModelsCache struct {
	At     float64           `json:"at"`
	Models map[string]string `json:"models"`
}

type cursorProbeEntry struct {
	Display string  `json:"display"`
	At      float64 `json:"at"`
}

// CursorModels returns `{model_id: display_name}` from `agent --list-models`,
// cached for 1 hour in `<curiaHome>/cursor-models.json`.
func CursorModels(ctx *RuntimeContext, curiaHome string) map[string]string {
	nctx := normalizeCtx(ctx)
	nowSec := float64(nctx.Now().Unix())
	cachePath := filepath.Join(curiaHome, "cursor-models.json")
	if raw, err := os.ReadFile(cachePath); err == nil {
		var cached cursorModelsCache
		if json.Unmarshal(raw, &cached) == nil && len(cached.Models) > 0 && nowSec-cached.At < CursorModelsTTL.Seconds() {
			return cached.Models
		}
	}

	rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := nctx.RunCmd(rctx, "", nil, "agent", "--list-models")
	if err != nil && len(out) == 0 {
		return map[string]string{}
	}
	models := ParseCursorModelList(string(out))
	if len(models) > 0 && curiaHome != "" {
		_ = os.MkdirAll(curiaHome, 0o755)
		if b, jerr := json.Marshal(cursorModelsCache{At: nowSec, Models: models}); jerr == nil {
			_ = os.WriteFile(cachePath, b, 0o600)
		}
	}
	return models
}

// ParseCursorModelList parses `agent --list-models` lines of the form `<id> - <Display Name>`.
func ParseCursorModelList(raw string) map[string]string {
	models := map[string]string{}
	for _, m := range cursorListLineRE.FindAllStringSubmatch(raw, -1) {
		if len(m) == 3 {
			models[m[1]] = strings.Join(strings.Fields(m[2]), " ")
		}
	}
	return models
}

func loadCursorProbes(ctx *RuntimeContext, curiaHome string) map[string]cursorProbeEntry {
	nctx := normalizeCtx(ctx)
	nowSec := float64(nctx.Now().Unix())
	out := map[string]cursorProbeEntry{}
	if curiaHome == "" {
		return out
	}
	raw, err := os.ReadFile(filepath.Join(curiaHome, "cursor-model-probes.json"))
	if err != nil {
		return out
	}
	var all map[string]cursorProbeEntry
	if json.Unmarshal(raw, &all) != nil {
		return out
	}
	for k, v := range all {
		if nowSec-v.At < CursorProbeTTL.Seconds() {
			out[k] = v
		}
	}
	return out
}

func saveCursorProbes(curiaHome string, probes map[string]cursorProbeEntry) {
	if curiaHome == "" {
		return
	}
	_ = os.MkdirAll(curiaHome, 0o755)
	if b, err := json.Marshal(probes); err == nil {
		_ = os.WriteFile(filepath.Join(curiaHome, "cursor-model-probes.json"), b, 0o600)
	}
}

// CursorProbeModel probes whether Cursor's `agent` accepts model, returning
// verdict ("ok" | "refused" | "unknown") and detail text.
func CursorProbeModel(ctx *RuntimeContext, curiaHome, model string) (verdict string, detail string) {
	nctx := normalizeCtx(ctx)
	probeDir := ""
	if curiaHome != "" {
		probeDir = filepath.Join(curiaHome, "tmp", "cursor-probe")
		_ = os.MkdirAll(probeDir, 0o755)
	}
	// Strip CURIA_WORKER so Cursor hooks ignore probe runs.
	var cleanEnv []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CURIA_WORKER=") {
			cleanEnv = append(cleanEnv, kv)
		}
	}
	rctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	out, err := nctx.RunCmd(rctx, probeDir, cleanEnv,
		"agent", "-p", "--trust", "--mode", "ask", "--output-format", "stream-json",
		"--model", model, "reply with just: ok")
	firstLine := ""
	if idx := strings.IndexByte(string(out), '\n'); idx >= 0 {
		firstLine = strings.TrimSpace(string(out[:idx]))
	} else {
		firstLine = strings.TrimSpace(string(out))
	}
	if firstLine != "" {
		var parsed struct {
			Model string `json:"model"`
		}
		if json.Unmarshal([]byte(firstLine), &parsed) == nil && strings.TrimSpace(parsed.Model) != "" {
			return "ok", strings.Join(strings.Fields(parsed.Model), " ")
		}
		if strings.Contains(firstLine, "Cannot use this model") {
			before, _, _ := strings.Cut(firstLine, ". Available models")
			return "refused", strings.TrimSpace(before)
		}
	}
	if err != nil && firstLine == "" {
		return "unknown", err.Error()
	}
	if len(firstLine) > 200 {
		firstLine = firstLine[:200]
	}
	if firstLine == "" {
		return "unknown", "no answer from agent probe"
	}
	return "unknown", firstLine
}

// CheckCursorHTTP1Warning checks macOS ~/.cursor/cli-config.json for
// network.useHttp1ForAgent=true and returns a non-empty warning when absent.
func CheckCursorHTTP1Warning(ctx *RuntimeContext) string {
	nctx := normalizeCtx(ctx)
	if nctx.GOOS != "darwin" {
		return ""
	}
	path := filepath.Join(cursorConfigDir(nctx), "cli-config.json")
	on := false
	if raw, err := os.ReadFile(path); err == nil {
		var parsed struct {
			Network struct {
				UseHTTP1ForAgent bool `json:"useHttp1ForAgent"`
			} `json:"network"`
		}
		if json.Unmarshal(raw, &parsed) == nil {
			on = parsed.Network.UseHTTP1ForAgent
		}
	}
	if on {
		return ""
	}
	return fmt.Sprintf(`WARNING: %s does not set "network": {"useHttp1ForAgent": true}. Without it Cursor's agent may stall on HTTP/2 on macOS.`, path)
}

func (c *CursorAgent) Preflight(ctx *RuntimeContext, cfg *config.Config, model string) PreflightResult {
	nctx := normalizeCtx(ctx)
	res := PreflightResult{OK: true, ResolvedModel: model}
	if w := CheckCursorHTTP1Warning(nctx); w != "" {
		res.Warnings = append(res.Warnings, w)
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return res
	}
	curiaHome := resolveCuriaHome("", cfg)
	models := CursorModels(nctx, curiaHome)
	if len(models) == 0 {
		return res
	}
	if _, ok := models[model]; ok {
		return res
	}
	probes := loadCursorProbes(nctx, curiaHome)
	if _, ok := probes[model]; ok {
		return res
	}

	verdict, said := CursorProbeModel(nctx, curiaHome, model)
	if verdict == "refused" {
		// Retry once on transient refusal (matches agents/cursor.py contract).
		verdict, said = CursorProbeModel(nctx, curiaHome, model)
	}
	switch verdict {
	case "ok":
		probes[model] = cursorProbeEntry{
			Display: said,
			At:      float64(nctx.Now().Unix()),
		}
		saveCursorProbes(curiaHome, probes)
		return res
	case "unknown":
		res.Warnings = append(res.Warnings, fmt.Sprintf("WARNING: couldn't check Cursor model %q (%s); started anyway.", model, said))
		return res
	default:
		base, _, hasBracket := strings.Cut(model, "[")
		near := closestModelIDs(base, models, 4)
		var family []string
		for k := range probes {
			kb, _, _ := strings.Cut(k, "[")
			if kb == base {
				family = append(family, k)
			}
		}
		sort.Strings(family)
		hint := ""
		if hasBracket {
			if len(family) > 0 {
				hint = fmt.Sprintf(" A parameterized model names every parameter, in the CLI's order; one known to work: %s.", family[0])
			} else {
				hint = " A parameterized model names every parameter, in the CLI's order (e.g. gemini-4-neon[context=1m,reasoning_effort=high]); a missing or misspelled one is refused."
			}
		}
		nearStr := "(none)"
		if len(near) > 0 {
			nearStr = strings.Join(near, ", ")
		}
		res.OK = false
		res.Error = fmt.Sprintf(
			"Cursor model %q is not one Cursor's agent takes: %s. Started on it, the worker would run %s instead. Closest IDs: %s (all: `agent --list-models`).%s",
			model, said, CursorFallbackModel, nearStr, hint,
		)
		return res
	}
}

// CursorParseRunningModel extracts the model shown in Cursor's bottom status bar
// (first line below the `→ ` prompt containing `" · "`).
func CursorParseRunningModel(screen string) string {
	lines := strings.Split(screen, "\n")
	lastPrompt := -1
	for i, l := range lines {
		if cursorPromptMarkRE.MatchString(l) {
			lastPrompt = i
		}
	}
	if lastPrompt < 0 {
		return ""
	}
	for _, l := range lines[lastPrompt+1:] {
		if before, _, ok := strings.Cut(l, " · "); ok {
			if cleaned := strings.Join(strings.Fields(before), " "); cleaned != "" {
				return cleaned
			}
		}
	}
	return ""
}

// CursorExtractErrorText returns the last error/blocked line from the bottom 40
// non-empty lines of a Cursor pane, truncated to 200 characters.
func CursorExtractErrorText(screen string) string {
	var nonEmpty []string
	for _, l := range strings.Split(screen, "\n") {
		if s := strings.TrimSpace(l); s != "" {
			nonEmpty = append(nonEmpty, s)
		}
	}
	if len(nonEmpty) > 40 {
		nonEmpty = nonEmpty[len(nonEmpty)-40:]
	}
	lastHit := ""
	for _, l := range nonEmpty {
		if cursorErrorLineRE.MatchString(l) {
			lastHit = l
		}
	}
	if lastHit == "" {
		return ""
	}
	collapsed := strings.Join(strings.Fields(lastHit), " ")
	if len(collapsed) > 200 {
		return collapsed[:200]
	}
	return collapsed
}

func cursorNormWords(s string) []string {
	var out []string
	for _, w := range strings.Fields(strings.ToLower(s)) {
		if !cursorCtxSizeWordRE.MatchString(w) {
			out = append(out, w)
		}
	}
	return out
}

func (c *CursorAgent) ModelMatches(ctx *RuntimeContext, cfg *config.Config, requested, shown string) bool {
	if strings.TrimSpace(requested) == "" || strings.TrimSpace(shown) == "" {
		return true
	}
	nctx := normalizeCtx(ctx)
	curiaHome := resolveCuriaHome("", cfg)

	wantDisplay := ""
	if models := CursorModels(nctx, curiaHome); len(models) > 0 {
		wantDisplay = models[requested]
	}
	if wantDisplay == "" {
		if probes := loadCursorProbes(nctx, curiaHome); len(probes) > 0 {
			wantDisplay = probes[requested].Display
		}
	}
	if wantDisplay != "" {
		w1 := cursorNormWords(wantDisplay)
		w2 := cursorNormWords(shown)
		if len(w1) != len(w2) {
			return false
		}
		for i := range w1 {
			if w1[i] != w2[i] {
				return false
			}
		}
		return true
	}

	// Fallback: match model family tokens in order (ignoring effort words and context size).
	base, _, _ := strings.Cut(strings.ToLower(requested), "[")
	var need []string
	for _, tok := range strings.Split(base, "-") {
		if tok != "" && !cursorEffortWords[tok] {
			need = append(need, tok)
		}
	}
	var got []string
	for _, w := range cursorNormWords(shown) {
		for _, sub := range strings.Split(w, "-") {
			if sub != "" {
				got = append(got, sub)
			}
		}
	}
	gi := 0
	for _, want := range need {
		matched := false
		for gi < len(got) {
			if got[gi] == want {
				matched = true
				gi++
				break
			}
			gi++
		}
		if !matched {
			return false
		}
	}
	return true
}

func closestModelIDs(target string, models map[string]string, limit int) []string {
	type scored struct {
		id    string
		score float64
	}
	var cands []scored
	tLower := strings.ToLower(target)
	for id := range models {
		sim := diceSimilarity(tLower, strings.ToLower(id))
		if sim >= 0.45 {
			cands = append(cands, scored{id: id, score: sim})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].id < cands[j].id
	})
	if len(cands) > limit {
		cands = cands[:limit]
	}
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.id
	}
	return out
}

func diceSimilarity(a, b string) float64 {
	if a == b {
		return 1.0
	}
	if len(a) < 2 || len(b) < 2 {
		return 0.0
	}
	bigrams := map[string]int{}
	for i := 0; i < len(a)-1; i++ {
		bigrams[a[i:i+2]]++
	}
	matches := 0
	for i := 0; i < len(b)-1; i++ {
		bg := b[i : i+2]
		if bigrams[bg] > 0 {
			matches++
			bigrams[bg]--
		}
	}
	return float64(2*matches) / float64((len(a)-1)+(len(b)-1))
}
