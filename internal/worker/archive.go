package worker

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/curia-work/curia/internal/history"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/util"
)

// ArchiveOptions configures Manager.Archive.
type ArchiveOptions struct {
	Name     string
	Summary  string
	Tags     []string
	Files    []string
	Subagent bool
	Task     string
	Dir      string
	Body     string // stdin body when Subagent=true
	Stderr   io.Writer
}

// ArchiveResult describes the outcome of Manager.Archive.
type ArchiveResult struct {
	Path       string     `json:"path"`
	RelPath    string     `json:"rel_path"`
	Status     string     `json:"status"`
	Leftovers  []Leftover `json:"leftovers,omitempty"`
	Message    string     `json:"message"`
}

// Archive writes a structured history markdown record under `<home>/history/YYYY-MM/`
// (for either a worker or `--subagent`), updates `registry.json["archived"]` for workers,
// and updates the sharded monthly + top-level hot history index via `internal/history`.
func (m *Manager) Archive(opts ArchiveOptions) (*ArchiveResult, error) {
	cfg := m.cfg()
	rawName := strings.TrimSpace(opts.Name)
	if rawName == "" {
		return nil, wrapErr(ErrInvalidInput, "archive: name is required")
	}
	name := rawName
	if !opts.Subagent {
		name = m.ResolveName(rawName)
	}
	if !ValidWorkerName(name) && !opts.Subagent {
		return nil, wrapErr(ErrInvalidInput, "bad worker name %q", rawName)
	}

	tags := cleanCSVSlice(opts.Tags)
	files := cleanCSVSlice(opts.Files)
	now := m.Now()
	date := now.Format("2006-01-02")

	var (
		archivePath string
		status      string
		projectDir  string
		leftovers   []Leftover
		lines       []string
	)

	if opts.Subagent {
		archivePath = m.historyFilePath(date, sanitizeArchiveSlug(name), "")
		if strings.TrimSpace(opts.Dir) != "" {
			if abs, err := filepath.Abs(expandHomePath(strings.TrimSpace(opts.Dir))); err == nil {
				projectDir = abs
			} else {
				projectDir = opts.Dir
			}
		}
		fm := formatFrontmatter([]fmField{
			{"date", date},
			{"project", projectDir},
			{"worker", "subagent"},
			{"session", nil},
			{"status", "DONE"},
			{"files", files},
			{"tags", tags},
		})
		body := strings.TrimSpace(opts.Body)
		content := fm + cfg.Tr(
			fmt.Sprintf("## 任务\n%s\n\n## 结果\n%s\n\n## 过程\n%s\n", opts.Task, opts.Summary, body),
			fmt.Sprintf("## Task\n%s\n\n## Result\n%s\n\n## Process\n%s\n", opts.Task, opts.Summary, body),
		)
		if err := util.AtomicWriteFile(archivePath, []byte(content), 0o644, 0o755); err != nil {
			return nil, err
		}
		status = "DONE"
	} else {
		w, err := m.Registry.Lookup(name, false)
		if err != nil {
			return nil, err
		}
		if w == nil {
			return nil, wrapErr(ErrNotFound, "no worker %s", name)
		}
		entries := m.ReadLog(name)
		var finalReport map[string]string
		var finalType string
		var userDecisions []string
		var traceParts []string
		for _, e := range entries {
			traceParts = append(traceParts, fmt.Sprintf("=== %s\n%s", e.Header, e.Body))
			if strings.HasSuffix(e.Header, "worker→secretary") {
				r := ParseReport(e.Body)
				t := ReportType(r)
				if t == "DONE" || t == "FAILED" {
					finalReport = r
					finalType = t
				}
			}
			if strings.HasSuffix(e.Header, "secretary→worker") && isUserDecision(e.Body) {
				ts := strings.Fields(e.Header)[0]
				userDecisions = append(userDecisions, fmt.Sprintf("- %s %s", ts, strings.TrimSpace(e.Body)))
			}
		}

		archivePath = m.historyFilePath(date, name, w.String("archived"))
		status = firstNonEmpty(finalType, w.String("status"), "DONE")
		projectDir = w.String("dir")
		startedDate := date
		if sa := w.String("started_at"); len(sa) >= 10 {
			startedDate = sa[:10]
		}
		var sessionVal any
		if s := w.String("session"); s != "" {
			sessionVal = s
		}

		fields := []fmField{
			{"date", startedDate},
			{"archived", now.Format("2006-01-02T15:04:05-07:00")},
			{"project", projectDir},
			{"worker", name},
			{"model", w.String("model")},
			{"session", sessionVal},
			{"status", status},
			{"files", files},
			{"tags", tags},
		}
		if db := w.String("delegated_by"); db != "" {
			fields = append(fields, fmField{"delegated_by", db})
		}
		if fn := formerNames(w); len(fn) > 0 {
			fields = append(fields, fmField{"renamed_from", fn})
		}
		if h := w.String("host"); h != "" {
			fields = append(fields, fmField{"host", h})
		}
		if agName := w.String("agent"); agName != "" && agName != "claude" {
			fields = append(fields, fmField{"agent", agName})
		}

		ag, _ := m.agentForWorker(w)
		resumeHint := "claude --resume " + w.String("session")
		if ag != nil {
			resumeHint = ag.ResumeHint(w.String("session"))
		}

		decStr := strings.Join(userDecisions, "\n")
		resText := firstNonEmpty(finalReport["RESULT"], opts.Summary)
		wDecs := finalReport["DECISIONS"]
		todoText := finalReport["TODO"]
		trace := strings.Join(traceParts, "\n")

		var bodyMD string
		if cfg.IsZh() {
			if decStr == "" {
				decStr = "无"
			}
			if resText == "" {
				resText = "（worker 未给出 RESULT）"
			}
			if wDecs == "" {
				wDecs = "（worker 未给出）"
			}
			todoPart := ""
			if todoText != "" {
				todoPart = fmt.Sprintf("## 待办\n%s\n\n", todoText)
			}
			bodyMD = fmt.Sprintf("## 任务\n%s\n\n## 用户决策\n%s\n\n## 结果\n%s\n\n## worker 决策\n%s\n\n%s## 过程\n```\n%s\n```\n\n完整 transcript：`%s`\n",
				w.String("task"), decStr, resText, wDecs, todoPart, trace, resumeHint)
		} else {
			if decStr == "" {
				decStr = "none"
			}
			if resText == "" {
				resText = "(the worker gave no RESULT)"
			}
			if wDecs == "" {
				wDecs = "(the worker gave none)"
			}
			todoPart := ""
			if todoText != "" {
				todoPart = fmt.Sprintf("## To do\n%s\n\n", todoText)
			}
			bodyMD = fmt.Sprintf("## Task\n%s\n\n## User decisions\n%s\n\n## Result\n%s\n\n## Worker decisions\n%s\n\n%s## Process\n```\n%s\n```\n\nFull transcript: `%s`\n",
				w.String("task"), decStr, resText, wDecs, todoPart, trace, resumeHint)
		}

		if err := util.AtomicWriteFile(archivePath, []byte(formatFrontmatter(fields)+bodyMD), 0o644, 0o755); err != nil {
			return nil, err
		}

		relForReg, _ := filepath.Rel(filepath.Join(m.Home, "history"), archivePath)
		relForReg = filepath.ToSlash(relForReg)
		if err := m.Registry.Update(func(reg *registry.Registry) error {
			if rw := reg.Workers[name]; rw != nil {
				rw["archived"] = relForReg
			}
			return nil
		}); err != nil {
			return nil, err
		}

		if w.String("host") == "" && w["simulated"] != true {
			leftovers = m.WorkerLeftovers(name, w, false)
			if len(leftovers) > 0 {
				lines = append(lines, cfg.Tr(
					fmt.Sprintf("注意：%s 留下的进程 / 容器还在跑，close 前叫它清掉、汇报里写清了什么：\n%s", name, ShowLeftovers(leftovers, true)),
					fmt.Sprintf("Note: %s left processes / containers running; before close, ask it to clean them up and report what it cleaned:\n%s", name, ShowLeftovers(leftovers, false)),
				))
			}
		}
	}

	rel, err := filepath.Rel(filepath.Join(m.Home, "history"), archivePath)
	if err != nil {
		return nil, err
	}
	rel = filepath.ToSlash(rel)

	projectName := ""
	if projectDir != "" {
		projectName = filepath.Base(projectDir)
	}
	idxSummary := history.NormalizeSummary(opts.Summary, m.History.SummaryMax())
	tagParts := make([]string, 0, len(tags))
	for _, t := range tags {
		tagParts = append(tagParts, "#"+t)
	}
	indexLine := fmt.Sprintf("- %s · %s · %s · %s · %s · %s",
		date, projectName, name, status, idxSummary, strings.Join(tagParts, " "))
	if err := m.History.IndexAdd(rel, indexLine, opts.Stderr); err != nil {
		return nil, err
	}

	lines = append(lines, fmt.Sprintf("archived → %s", archivePath))
	return &ArchiveResult{
		Path:      archivePath,
		RelPath:   rel,
		Status:    status,
		Leftovers: leftovers,
		Message:   strings.Join(lines, "\n"),
	}, nil
}

func (m *Manager) historyFilePath(date, name, existingRel string) string {
	histRoot := filepath.Join(m.Home, "history")
	if existingRel != "" && !strings.Contains(existingRel, "..") {
		cand := filepath.Join(histRoot, filepath.FromSlash(existingRel))
		if strings.HasPrefix(filepath.Clean(cand), filepath.Clean(histRoot)+string(os.PathSeparator)) {
			return cand
		}
	}
	month := date[:7]
	dir := filepath.Join(histRoot, month)
	base := fmt.Sprintf("%s-%s.md", date, name)
	cand := filepath.Join(dir, base)
	for i := 2; ; i++ {
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
		}
		cand = filepath.Join(dir, fmt.Sprintf("%s-%s-%d.md", date, name, i))
	}
}

type fmField struct {
	k string
	v any
}

func formatFrontmatter(fields []fmField) string {
	var sb strings.Builder
	sb.WriteString("---\n")
	for _, f := range fields {
		b, err := json.Marshal(f.v)
		if err != nil {
			continue
		}
		fmt.Fprintf(&sb, "%s: %s\n", f.k, string(b))
	}
	sb.WriteString("---\n\n")
	return sb.String()
}

func cleanCSVSlice(in []string) []string {
	var out []string
	for _, item := range in {
		for _, part := range strings.Split(item, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func sanitizeArchiveSlug(s string) string {
	s = strings.Trim(nonSlugRE.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if s == "" {
		return "subagent"
	}
	if len(s) > 48 {
		s = strings.Trim(s[:48], "-")
	}
	return s
}
