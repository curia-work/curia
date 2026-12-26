package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/util"
)

type guardRule struct {
	zh string
	en string
	re *regexp.Regexp
}

var delegateGuardRules = []guardRule{
	{
		zh: "push / merge",
		en: "push / merge",
		re: regexp.MustCompile(`(?i)\bgit\s+push\b|\bpush\b|\bmerge\b|合入|合并到|推送|推到\s*(?:远端|远程|上游|origin|github|gitlab|仓库|主干|main|master)|推上去`),
	},
	{
		// Case-sensitive standalone MR / PR check (matches Python `(?<![\w/.-])(?-i:MR|PR)(?![\w/.-])`).
		zh: "push / merge",
		en: "push / merge",
		re: regexp.MustCompile(`(?:^|[^\w/.-])(?:MR|PR)(?:$|[^\w/.-])`),
	},
	{
		zh: "部署 / 发版",
		en: "deploy / release",
		re: regexp.MustCompile(`(?i)部署|发版|上线|发布|\bdeploy|\brelease\b|\brollout\b|回滚|\brollback\b`),
	},
	{
		zh: "凭据",
		en: "credentials",
		re: regexp.MustCompile(`(?i)凭据|凭证|密码|私钥|\bcredential|\bpassword|\bsecret|\btoken|\bAK\b|\bSK\b|access[ _-]?key|\.ssh\b|\.pem\b|\bcookie`),
	},
	{
		zh: "对外发消息",
		en: "messages to others",
		re: regexp.MustCompile(`(?i)发消息|发送消息|发到群|群里|通知.{0,6}(?:用户|群|人)|邮件|\bemail|\bslack|\bwebhook|\blark-cli\s+im|send[ _-]?message`),
	},
	{
		zh: "删除 / 改线上数据",
		en: "deleting / changing live data",
		re: regexp.MustCompile(`(?i)\brm\s+-rf\b|\bdrop\s+table\b|\bdelete\s+from\b|\btruncate\b|删库|删表`),
	},
}

// DelegateGuard returns the list of sensitive scope categories matched by task.
func DelegateGuard(task string, zh bool) []string {
	seen := map[string]bool{}
	var hits []string
	for _, r := range delegateGuardRules {
		if r.re.MatchString(task) {
			label := r.en
			if zh {
				label = r.zh
			}
			if !seen[label] {
				seen[label] = true
				hits = append(hits, label)
			}
		}
	}
	return hits
}

// DelegateOptions configures Manager.Delegate.
type DelegateOptions struct {
	Boss      string
	Name      string
	Task      string
	Dir       string
	Model     string
	Agent     string
	Ack       string
	BudgetUSD *float64
	NoWait    bool
	StartWait *time.Duration
}

// DelegateResult describes the outcome of Manager.Delegate.
type DelegateResult struct {
	Name    string `json:"name"`
	Boss    string `json:"boss"`
	Agent   string `json:"agent"`
	Verb    string `json:"verb"` // "spawned" | "sent to" | "resumed"
	Message string `json:"message"`
}

type delegationMark struct {
	By          string  `json:"by"`
	Since       float64 `json:"since"`
	LogStart    int     `json:"log_start"`
	Agent       string  `json:"agent"`
	Label       string  `json:"label"`
	DeliveredAt float64 `json:"delivered_at,omitempty"`
}

type delegationRefusedMark struct {
	By  string  `json:"by"`
	At  float64 `json:"at"`
	Why string  `json:"why"`
}

// Delegate dispatches a scoped sub-task from a boss worker to an external agent worker,
// supporting live follow-up, archived continuation, and scope-guard checks.
func (m *Manager) Delegate(ctx context.Context, opts DelegateOptions) (*DelegateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name := m.ResolveName(opts.Name)
	res, err := m.delegateInner(ctx, opts, name)
	if err != nil {
		if ValidWorkerName(name) {
			mark := delegationRefusedMark{
				By:  m.ResolveName(opts.Boss),
				At:  float64(m.Now().UnixNano()) / 1e9,
				Why: err.Error(),
			}
			if b, jerr := json.Marshal(mark); jerr == nil {
				_ = m.writeWorkerFile(name, "delegation-refused.json", b, 0o644)
			}
			cfg := m.cfg()
			suffix := cfg.Tr(
				fmt.Sprintf("\n（什么都没派出去：不要 `wait %s`，没有可等的。）", name),
				fmt.Sprintf("\n(Nothing was started: don't `wait %s`, there is nothing to wait for.)", name),
			)
			return nil, &Error{Kind: ErrPrecondition, Msg: err.Error() + suffix}
		}
		return nil, err
	}
	m.removeWorkerFile(name, "delegation-refused.json")
	return res, nil
}

func (m *Manager) delegateInner(ctx context.Context, opts DelegateOptions, name string) (*DelegateResult, error) {
	cfg := m.cfg()
	if opts.BudgetUSD != nil {
		return nil, wrapErr(ErrInvalidInput, "NOT DELEGATED: --budget is for Claude Code workers; a delegated worker is an external agent, whose spending curia can't see. Delegate without it, or do the work with a budgeted spawn.")
	}
	if err := m.checkBudgetFrozen("NOT DELEGATED: delegate " + opts.Name); err != nil {
		return nil, err
	}
	reg, err := m.Registry.Read()
	if err != nil {
		return nil, err
	}
	boss := m.ResolveName(opts.Boss)
	bossW, ok := reg.Workers[boss]
	if !ok {
		return nil, wrapErr(ErrNotFound, "no worker %s: the first argument is your own worker name", boss)
	}
	task := strings.TrimSpace(opts.Task)
	if task == "" {
		return nil, wrapErr(ErrInvalidInput, "empty task: pass the task brief on stdin")
	}
	if !ValidWorkerName(name) {
		return nil, wrapErr(ErrInvalidInput, "bad name %q: lowercase letters, digits, dashes", name)
	}

	existing := reg.Workers[name]
	var past *archivedDelegationInfo
	if existing == nil {
		past = m.archivedDelegation(name)
	}

	rt := m.runtimeCtxFor(cfg)
	var ag agents.Agent
	model := strings.TrimSpace(opts.Model)
	switch {
	case existing != nil:
		ag, err = m.agentForWorker(existing)
		if err != nil {
			return nil, err
		}
	case past != nil:
		pastAgent := past.Agent
		if pastAgent == "" {
			for _, t := range past.Tags {
				if _, ok := m.Agents.Get(t); ok {
					pastAgent = t
					break
				}
			}
		}
		if pastAgent == "" {
			pastAgent = "cursor"
		}
		ag, ok = m.Agents.Get(pastAgent)
		if !ok {
			return nil, wrapErr(ErrInvalidInput, "NOT DELEGATED: unknown archived agent %q", pastAgent)
		}
	default:
		ag, err = m.Agents.FirstAvailableDelegate(rt, cfg, opts.Agent)
		if err != nil {
			return nil, wrapErr(ErrPrecondition, "NOT DELEGATED: %v", err)
		}
		if model == "" {
			model = delegateDefaultModel(ag, cfg)
		}
	}

	avail := ag.Available(rt, cfg)
	if !avail.OK {
		return nil, wrapErr(ErrPrecondition, "NOT DELEGATED: %s workers are not available here — %s.", ag.Spec().Label, avail.Reason)
	}
	if err := ag.CheckRoom(rt, cfg, "delegating "+name, name); err != nil {
		return nil, wrapErr(ErrPrecondition, "NOT DELEGATED: %v", err)
	}

	hits := DelegateGuard(task, cfg.IsZh())
	if len(hits) > 0 && strings.TrimSpace(opts.Ack) == "" {
		_ = m.AppendLog(boss, "delegate-refused", fmt.Sprintf("%s: hits %s\n%s", name, strings.Join(hits, ", "), task))
		return nil, wrapErr(ErrPrecondition, "NOT DELEGATED: the task mentions %s. Delegated workers only get small jobs with none of that. If the task really does that, do it yourself (or report to the secretary). If the words are innocent (e.g. counting tokens, reading a deploy log), run again with --ack \"<why it's fine>\".", strings.Join(hits, " / "))
	}
	ackNote := ""
	if len(hits) > 0 {
		ackNote = cfg.Tr(
			fmt.Sprintf("（越界检查命中 %s，%s 确认：%s）", strings.Join(hits, " / "), boss, opts.Ack),
			fmt.Sprintf(" (the scope check hit %s; %s says: %s)", strings.Join(hits, " / "), boss, opts.Ack),
		)
	}

	since := float64(m.Now().UnixNano()) / 1e9
	logStart := 0
	var verb string
	var subMsg string

	switch {
	case existing != nil:
		if existing.String("delegated_by") != boss {
			return nil, wrapErr(ErrConflict, "%s is taken and isn't a worker you delegated to; pick another --name", name)
		}
		if !m.workerAlive(existing, cfg) {
			return nil, wrapErr(ErrPrecondition, "%s has no running agent any more (status %s); delegate under a new --name", name, existing.String("status"))
		}
		if ackNote != "" {
			_ = m.AppendLog(name, "ack", ackNote)
		}
		m.removeWorkerFile(name, "finish")
		logStart = len(m.ReadLog(name))
		if _, err := m.Send(ctx, SendOptions{Name: name, Text: task, By: boss}); err != nil {
			return nil, err
		}
		verb = "sent to"

	case past != nil:
		if past.DelegatedBy != "" && past.DelegatedBy != boss {
			return nil, wrapErr(ErrConflict, "NOT DELEGATED: %s was %s's delegation (archived %s); pick another --name", name, past.DelegatedBy, past.Path)
		}
		project, _ := m.whereNow(past.Project)
		if !ag.ConversationExists(rt, past.Session) || project == "" {
			return nil, wrapErr(ErrPrecondition, "NOT DELEGATED: %s already finished and was closed, and its conversation or its directory (%s) is gone, so it can't pick this up. Delegate under a new --name with --dir %s, and put in the task what it needs from the first round (its archive: %s).",
				name, past.Project, past.Project, past.Path)
		}
		relArchive, _ := filepath.Rel(filepath.Join(m.Home, "history"), past.Path)
		if err := m.Registry.Update(func(r *registry.Registry) error {
			entry := registry.Worker{
				"name":           name,
				"window":         nil,
				"dir":            project,
				"model":          past.Model,
				"task":           task,
				"agent":          ag.Spec().ID,
				"delegated_by":   boss,
				"mode":           "task",
				"status":         "SHELVED",
				"shelved_by":     "archived",
				"session":        past.Session,
				"started_at":     m.nowISO(),
				"last_report_at": m.nowISO(),
				"last_summary":   "",
				"pending_ask":    nil,
				"archived":       relArchive,
			}
			if project != past.Project {
				entry["moved_from"] = past.Project
			}
			r.Workers[name] = entry
			return nil
		}); err != nil {
			return nil, err
		}
		if ackNote != "" {
			_ = m.AppendLog(name, "ack", ackNote)
		}
		m.removeWorkerFile(name, "finish")
		logStart = len(m.ReadLog(name))
		wRes, err := m.Wake(ctx, WakeOptions{
			Name:        name,
			Model:       opts.Model,
			Instruction: task,
			Intro: cfg.Tr(
				fmt.Sprintf("worker %s 追加给你的任务（它写的原文），接着上一轮做，照做并按规则汇报：", boss),
				fmt.Sprintf("More work from worker %s (as it wrote it); carry on from your last turn, do it and report by the rules:", boss),
			),
			NoWait: opts.NoWait,
		})
		if err != nil {
			_ = m.Registry.Update(func(r *registry.Registry) error {
				delete(r.Workers, name)
				return nil
			})
			return nil, wrapErr(ErrPrecondition, "NOT DELEGATED: %s had finished and been closed; resuming its conversation failed: %v. Delegate under a new --name with --dir %s instead.", name, err, past.Project)
		}
		subMsg = wRes.Message
		verb = "resumed (it had finished and been closed; same conversation, same directory)"

	default:
		project := opts.Dir
		if project == "" {
			project = bossW.String("dir")
		}
		absProj, err := filepath.Abs(expandHomePath(project))
		if err != nil {
			return nil, wrapErr(ErrInvalidInput, "--dir %s: %v", project, err)
		}
		if fi, err := os.Stat(absProj); err != nil || !fi.IsDir() {
			return nil, wrapErr(ErrNotFound, "--dir %s: no such directory", absProj)
		}
		sRes, err := m.Spawn(ctx, SpawnOptions{
			Name:      name,
			Dir:       absProj,
			Model:     model,
			Agent:     ag.Spec().ID,
			ForWorker: boss,
			Task:      task,
			NoWait:    opts.NoWait,
			StartWait: opts.StartWait,
		})
		if err != nil {
			return nil, wrapErr(ErrPrecondition, "NOT DELEGATED: spawning %s failed: %v", name, err)
		}
		if ackNote != "" {
			_ = m.AppendLog(name, "ack", ackNote)
		}
		if sRes.StuckOnDialog {
			hintPart := ""
			if sRes.DialogHint != "" {
				hintPart = fmt.Sprintf(" (%s)", sRes.DialogHint)
			}
			m.receipt(cfg.Tr(
				fmt.Sprintf("%s 委托 %s 时 %s 卡在对话框上，要用户切到窗口 %s 处理%s", boss, name, ag.Spec().Label, name, hintPart),
				fmt.Sprintf("%s delegated %s, and %s is stuck on a dialog: the user has to handle it in window %s%s", boss, name, ag.Spec().Label, name, hintPart),
			))
		}
		subMsg = sRes.Message
		verb = "spawned"
	}

	markBytes, _ := json.Marshal(delegationMark{
		By:       boss,
		Since:    since,
		LogStart: logStart,
		Agent:    ag.Spec().ID,
		Label:    ag.Spec().Label,
	})
	_ = m.writeWorkerFile(name, "delegation.json", markBytes, 0o644)
	_ = m.AppendLog(boss, "delegated", fmt.Sprintf("%s%s\n%s", name, ackNote, task))
	if ackNote != "" {
		firstLine := util.TruncateRunes(strings.SplitN(task, "\n", 2)[0], 80)
		m.receipt(cfg.Tr(
			fmt.Sprintf("%s 委托了 %s：%s%s", boss, name, firstLine, ackNote),
			fmt.Sprintf("%s delegated %s: %s%s", boss, name, firstLine, ackNote),
		))
	}

	var outLines []string
	if subMsg != "" {
		outLines = append(outLines, subMsg)
	}
	outLines = append(outLines, fmt.Sprintf("%s %s worker %s. To get its result, run in a background Bash:\n  %s wait %s\nIt prints the report when %s sends DONE / FAILED / BLOCKED / NEED_DECISION, or why it stopped.",
		verb, ag.Spec().Label, name, agents.ShellQuote(m.CuriaBin), name, name))

	return &DelegateResult{
		Name:    name,
		Boss:    boss,
		Agent:   ag.Spec().ID,
		Verb:    verb,
		Message: strings.Join(outLines, "\n"),
	}, nil
}

func delegateDefaultModel(ag agents.Agent, cfg *config.Config) string {
	if cfg != nil && cfg.Raw != nil {
		if dm, ok := cfg.Raw["delegate_model"].(string); ok && strings.TrimSpace(dm) != "" {
			return strings.TrimSpace(dm)
		}
	}
	return ag.DefaultModel(cfg)
}

type archivedDelegationInfo struct {
	Path        string
	Project     string
	Session     string
	Model       string
	Agent       string
	DelegatedBy string
	Tags        []string
	ModTime     time.Time
}

func (m *Manager) archivedDelegation(name string) *archivedDelegationInfo {
	pattern := filepath.Join(m.Home, "history", "*", "*.md")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil
	}
	var best *archivedDelegationInfo
	for _, p := range matches {
		if filepath.Base(p) == "INDEX.md" {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		text := string(raw)
		if !strings.HasPrefix(text, "---\n") {
			continue
		}
		sep := strings.Index(text, "\n---\n")
		if sep < 0 {
			continue
		}
		meta := map[string]any{}
		for _, line := range util.SplitLines(text[4:sep]) {
			k, v, ok := strings.Cut(line, ": ")
			if !ok {
				continue
			}
			var dec any
			if json.Unmarshal([]byte(v), &dec) == nil {
				meta[k] = dec
			}
		}
		if util.StrVal(meta["worker"]) != name {
			continue
		}
		var tags []string
		isDel := false
		if rawTags, ok := meta["tags"].([]any); ok {
			for _, t := range rawTags {
				s := util.StrVal(t)
				tags = append(tags, s)
				if strings.EqualFold(s, "delegated") {
					isDel = true
				}
			}
		}
		if !isDel {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		cand := &archivedDelegationInfo{
			Path:        p,
			Project:     util.StrVal(meta["project"]),
			Session:     util.StrVal(meta["session"]),
			Model:       util.StrVal(meta["model"]),
			Agent:       util.StrVal(meta["agent"]),
			DelegatedBy: util.StrVal(meta["delegated_by"]),
			Tags:        tags,
			ModTime:     fi.ModTime(),
		}
		if best == nil || cand.ModTime.After(best.ModTime) {
			best = cand
		}
	}
	return best
}

// ---------- Wait ----------

// WaitOptions configures Manager.Wait.
type WaitOptions struct {
	Name         string
	Timeout      time.Duration
	PollInterval time.Duration
}

// Wait blocks until a delegated worker submits a terminal report (DONE/FAILED/BLOCKED/NEED_DECISION)
// or fails/stops.
func (m *Manager) Wait(ctx context.Context, opts WaitOptions) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := m.cfg()
	name := m.ResolveName(opts.Name)
	var mark *delegationMark
	var since float64
	start := 0
	if b, err := m.readWorkerFile(name, "delegation.json"); err == nil {
		var dm delegationMark
		if json.Unmarshal(b, &dm) == nil {
			mark = &dm
			since = dm.Since
			start = dm.LogStart
		}
	}
	if b, err := m.readWorkerFile(name, "delegation-refused.json"); err == nil {
		var ref delegationRefusedMark
		if json.Unmarshal(b, &ref) == nil && ref.At > since {
			at := time.Unix(int64(ref.At), 0).Format("15:04")
			return "", wrapErr(ErrPrecondition, "%s", cfg.Tr(
				fmt.Sprintf("%s 没有派出去：%s 的 delegate 被拒了，没有可等的。拒绝原因：\n%s", name, at, ref.Why),
				fmt.Sprintf("%s was not delegated: the delegate at %s was refused, so there is nothing to wait for. Why:\n%s", name, at, ref.Why),
			))
		}
	}
	if mark == nil {
		return "", wrapErr(ErrNotFound, "%s has no delegation to wait for", name)
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 4 * time.Hour
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	deadline := m.Now().Add(timeout)

	afterSince := func(fileName string) bool {
		fi, err := os.Stat(filepath.Join(m.workerDir(name), fileName))
		if err != nil {
			return false
		}
		return float64(fi.ModTime().UnixNano())/1e9 > since
	}

	for {
		entries := m.ReadLog(name)
		if start < len(entries) {
			for _, e := range entries[start:] {
				if strings.HasSuffix(e.Header, "worker→secretary") && terminalTypes[ReportType(ParseReport(e.Body))] {
					kind := mark.Label
					if kind == "" {
						kind = firstNonEmpty(mark.Agent, "cursor")
					}
					mark.DeliveredAt = float64(m.Now().UnixNano()) / 1e9
					if b, err := json.Marshal(mark); err == nil {
						_ = m.writeWorkerFile(name, "delegation.json", b, 0o644)
					}
					hhmm := ""
					if len(e.Header) >= 16 {
						hhmm = e.Header[11:16]
					}
					return cfg.Tr(
						fmt.Sprintf("%s worker %s 的汇报（你委托的，%s）：\n%s", kind, name, hhmm, e.Body),
						fmt.Sprintf("Report from %s worker %s (delegated by you, %s):\n%s", kind, name, hhmm, e.Body),
					), nil
				}
			}
		}

		name = m.ResolveName(name)
		w, _ := m.Registry.Lookup(name, false)
		if w == nil {
			return "", wrapErr(ErrPrecondition, "%s was closed without a final report; `curia log %s` has what it said", name, name)
		}
		if afterSince("ended-error") {
			return "", wrapErr(ErrPrecondition, "%s: its turn ended with an error. Tell it to carry on: `curia delegate <you> --name %s` with a short note, then wait again", name, name)
		}
		if afterSince("ended-unreported") {
			return "", wrapErr(ErrPrecondition, "%s stopped without a final report; `curia peek %s` to see where it is", name, name)
		}
		if !m.workerAlive(w, cfg) {
			return "", wrapErr(ErrPrecondition, "%s: its agent is no longer running (status %s)", name, w.String("status"))
		}
		if m.Now().After(deadline) {
			return "", wrapErr(ErrPrecondition, "gave up after %ds: %s is still going; wait again, or peek", int(timeout.Seconds()), name)
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		m.Sleep(poll)
	}
}
