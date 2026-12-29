package secretary

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/curia-work/curia/internal/distill"
	"github.com/curia-work/curia/internal/util"
)

// DistillOptions configures Controller.RunDistill.
type DistillOptions struct {
	Since          string // duration or date expression (default "7d")
	DumpOnly       bool   // write clean-dialog markdown to stdout or OutputPath without spawning worker
	OutputPath     string // optional output path override
	DryRun         bool   // extract stats & print rendered worker brief without writing files or spawning
	IncludeDiscuss bool   // include --discuss sessions (default true)
	IncludeInbox   bool   // include offline inbox messages (default true)
	AgyDir         string // optional override (tests)
	ClaudeDir      string // optional override (tests)
}

// DistillResult summarizes the result of Controller.RunDistill.
type DistillResult struct {
	Date       string
	WorkerName string
	DialogPath string
	ReportPath string
	Extracted  *distill.Result
	Brief      string
	Spawned    bool
}

// BuildDistillBrief renders `prompts/distill.md` for the given extraction result and date.
func (c *Controller) BuildDistillBrief(date string, sinceLabel, dialogPath, reportPath string, stats distill.Stats) string {
	promptsDir := c.FindPromptsDir()
	var tpl string
	if promptsDir != "" {
		if b, err := os.ReadFile(filepath.Join(promptsDir, "distill.md")); err == nil {
			tpl = string(b)
		}
	}
	if tpl == "" {
		tpl = "# Curia Distill ({{DATE}}, window {{SINCE}})\n\n" +
			"- Clean dialog: {{DIALOG}}\n" +
			"- Stats: {{STATS}}\n" +
			"- Personal handbook (DO NOT edit without user approval): {{HANDBOOK}}\n" +
			"- Memory index: {{MEMORY_INDEX}} (dir: {{MEMORY}})\n" +
			"- Generic secretary manual (read-only): {{SECRETARY_PROMPT}}\n" +
			"- Output report: {{REPORT}}\n\n" +
			"Read {{DIALOG}}, deduplicate against {{HANDBOOK}}, {{MEMORY_INDEX}}, and {{SECRETARY_PROMPT}}, " +
			"write structured report to {{REPORT}}, and report NEED_DECISION with concise [新增]/[合并]/[删旧] proposals citing user quotes.\n"
	}

	cfg := c.cfg()
	secAgent, _ := ResolveSecretaryAgent(cfg, "")
	memDir := c.SecretaryMemoryDir(secAgent)
	if r, err := filepath.EvalSymlinks(memDir); err == nil {
		memDir = r
	} else if abs, err := filepath.Abs(memDir); err == nil {
		memDir = abs
	}
	memIndex := filepath.Join(memDir, "MEMORY.md")
	if strings.EqualFold(secAgent, "agy") {
		memIndex = filepath.Join(memDir, "INDEX.md")
	}

	secPrompt := filepath.Join(c.Home, "secretary-prompt.md")
	if promptsDir != "" {
		cand := filepath.Join(promptsDir, "secretary.md")
		if _, err := os.Stat(cand); err == nil {
			secPrompt = cand
		}
	}

	absHome := c.Home
	if abs, err := filepath.Abs(c.Home); err == nil {
		absHome = abs
	}
	handbookPath := filepath.Join(absHome, "handbook.md")
	dateCompact := strings.ReplaceAll(date, "-", "")

	repl := map[string]string{
		"{{DATE}}":             date,
		"{{DATE_COMPACT}}":     dateCompact,
		"{{SINCE}}":            sinceLabel,
		"{{DIALOG}}":           dialogPath,
		"{{HANDBOOK}}":         handbookPath,
		"{{MEMORY}}":           memDir,
		"{{MEMORY_INDEX}}":     memIndex,
		"{{SECRETARY_PROMPT}}": secPrompt,
		"{{REPORT}}":           reportPath,
		"{{STATS}}":            stats.FormatSummaryLine(),
	}
	brief := tpl
	for k, v := range repl {
		brief = strings.ReplaceAll(brief, k, v)
	}
	return brief
}

// RunDistill extracts pure face-to-face secretary dialogs and either dumps them (--dump-only),
// previews the extraction & brief (--dry-run), or writes clean-dialog.md and spawns distill-<YYYYMMDD>.
func (c *Controller) RunDistill(opts DistillOptions) (*DistillResult, error) {
	now := c.now()
	sinceLabel := strings.TrimSpace(opts.Since)
	if sinceLabel == "" {
		sinceLabel = distill.DefaultSince
	}
	sinceTime, err := distill.ParseSince(sinceLabel, now)
	if err != nil {
		return nil, err
	}

	extracted, err := distill.Extract(distill.Options{
		Home:           c.Home,
		AgyDir:         opts.AgyDir,
		ClaudeDir:      opts.ClaudeDir,
		Since:          sinceTime,
		SinceLabel:     sinceLabel,
		Now:            now,
		IncludeDiscuss: opts.IncludeDiscuss,
		IncludeInbox:   opts.IncludeInbox,
	})
	if err != nil {
		return nil, err
	}

	date := now.Format("2006-01-02")
	dateCompact := strings.ReplaceAll(date, "-", "")
	workerName := "distill-" + dateCompact

	absHome := c.Home
	if abs, aerr := filepath.Abs(c.Home); aerr == nil {
		absHome = abs
	}
	workDir := filepath.Join(absHome, "work", workerName)
	dialogPath := filepath.Join(workDir, "clean-dialog.md")
	if strings.TrimSpace(opts.OutputPath) != "" {
		if abs, aerr := filepath.Abs(strings.TrimSpace(opts.OutputPath)); aerr == nil {
			dialogPath = abs
		} else {
			dialogPath = strings.TrimSpace(opts.OutputPath)
		}
	}
	reportPath := filepath.Join(absHome, "reports", workerName+".md")

	res := &DistillResult{
		Date:       date,
		WorkerName: workerName,
		DialogPath: dialogPath,
		ReportPath: reportPath,
		Extracted:  extracted,
	}

	if opts.DumpOnly {
		if strings.TrimSpace(opts.OutputPath) != "" {
			if err := util.AtomicWriteFile(dialogPath, []byte(extracted.Markdown), 0o600, 0o700); err != nil {
				return nil, fmt.Errorf("write %s: %w", dialogPath, err)
			}
			fmt.Fprintf(c.out(), "distill: wrote %s (%s)\n", dialogPath, extracted.Stats.FormatSummaryLine())
		} else {
			fmt.Fprint(c.out(), extracted.Markdown)
		}
		return res, nil
	}

	brief := c.BuildDistillBrief(date, sinceLabel, dialogPath, reportPath, extracted.Stats)
	res.Brief = brief

	if opts.DryRun {
		fmt.Fprintf(c.out(), "[dry-run] worker=%s dialog=%s report=%s\n", workerName, dialogPath, reportPath)
		fmt.Fprintf(c.out(), "[dry-run] stats: %s\n\n", extracted.Stats.FormatSummaryLine())
		fmt.Fprintln(c.out(), brief)
		return res, nil
	}

	if extracted.Stats.TotalTurns == 0 {
		cfg := c.cfg()
		fmt.Fprintln(c.out(), cfg.Tr(
			fmt.Sprintf("distill: 最近 %s 内未发现有效秘书台面对话（已扫描 %d 个会话），跳过派发 %s。", sinceLabel, extracted.Stats.SessionsScanned, workerName),
			fmt.Sprintf("distill: no secretary face-to-face dialog turns found in the last %s (scanned %d session(s)); skipping spawn of %s.", sinceLabel, extracted.Stats.SessionsScanned, workerName),
		))
		return res, nil
	}

	if err := util.AtomicWriteFile(dialogPath, []byte(extracted.Markdown), 0o600, 0o700); err != nil {
		return nil, fmt.Errorf("write clean dialog %s: %w", dialogPath, err)
	}
	if err := os.MkdirAll(filepath.Join(absHome, "reports"), 0o700); err != nil {
		return nil, fmt.Errorf("create reports dir: %w", err)
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, fmt.Errorf("create distill work dir: %w", err)
	}

	spawnArgs := []string{"spawn", workerName, "--dir", workDir}
	cfg := c.cfg()
	if cfg.Raw != nil {
		agent, model := resolveDistillSpawnTarget(cfg.Raw)
		if agent != "" {
			spawnArgs = append(spawnArgs, "--agent", agent)
		}
		if model != "" {
			spawnArgs = append(spawnArgs, "--model", model)
		}
	}

	cmd := exec.Command(c.SelfBin, spawnArgs...)
	cmd.Env = mergeEnv(os.Environ(), map[string]string{"CURIA_HOME": c.Home})
	cmd.Stdin = strings.NewReader(brief)
	cmd.Stdout = c.out()
	cmd.Stderr = c.errOut()
	if err := cmd.Run(); err != nil {
		return res, err
	}
	res.Spawned = true
	return res, nil
}

// resolveDistillSpawnTarget resolves distill worker agent & model from config.
// It only falls back from distill_model to review_model when distill_agent is unset
// or matches review_agent, preventing incompatible cross-agent model combinations.
func resolveDistillSpawnTarget(raw map[string]any) (agent, model string) {
	distillAgent := firstConfigString(raw, "distill_agent")
	reviewAgent := firstConfigString(raw, "review_agent")
	distillModel := firstConfigString(raw, "distill_model")
	reviewModel := firstConfigString(raw, "review_model")

	agent = distillAgent
	if agent == "" {
		agent = reviewAgent
	}
	model = distillModel
	if model == "" && (distillAgent == "" || strings.EqualFold(distillAgent, reviewAgent)) {
		model = reviewModel
	}
	return agent, model
}

func firstConfigString(raw map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := raw[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}
