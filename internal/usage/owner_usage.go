package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// OwnerSession maps a managed session (worker or secretary) to its owner name.
type OwnerSession struct {
	Owner          string
	Engine         string
	SessionID      string
	TranscriptPath string
}

// OwnerUsageOptions configures CollectUsageByOwner and spend queries.
type OwnerUsageOptions struct {
	Home         string
	Sessions     []OwnerSession
	Since        *time.Time
	Until        *time.Time
	AgyDir       string
	ClaudeDirs   []string
	CodexDirs    []string
	CustomPrices map[string][UsageParts]float64
}

// DefaultAgyDir returns $AGY_DATA_DIR or ~/.gemini/antigravity-cli.
func DefaultAgyDir() string {
	if v := strings.TrimSpace(os.Getenv("AGY_DATA_DIR")); v != "" {
		return v
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return filepath.Join(h, ".gemini", "antigravity-cli")
	}
	return ""
}

// DefaultClaudeDirs returns the Claude Code config directories to scan.
func DefaultClaudeDirs() []string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		return []string{v}
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return []string{filepath.Join(h, ".claude")}
	}
	return nil
}

// DefaultCodexDirs returns the Codex config directories to scan.
func DefaultCodexDirs() []string {
	if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
		return []string{v}
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return []string{filepath.Join(h, ".codex")}
	}
	return nil
}

// CustomPricesFromRaw extracts config.json's optional "prices" override map.
func CustomPricesFromRaw(raw map[string]any) map[string][UsageParts]float64 {
	if raw == nil {
		return nil
	}
	pm, ok := raw["prices"].(map[string]any)
	if !ok || len(pm) == 0 {
		return nil
	}
	out := make(map[string][UsageParts]float64, len(pm))
	for model, val := range pm {
		arr, ok := val.([]any)
		if !ok || len(arr) != UsageParts {
			continue
		}
		var row [UsageParts]float64
		valid := true
		for i := 0; i < UsageParts; i++ {
			f, ok := toFloat64(arr[i])
			if !ok {
				valid = false
				break
			}
			row[i] = f
		}
		if valid {
			out[strings.ToLower(strings.TrimSpace(model))] = row
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// SessionCountable reports whether an engine produces countable token usage transcripts
// (Claude Code, Antigravity, Codex; Cursor has no readable token transcript).
func SessionCountable(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "", "claude", "agy", "codex":
		return true
	default:
		return false
	}
}

// SecretarySessionSources collects active secretary session sources from
// agy-secretary-state.json, secretary-agy.json, and secretary.session under home.
func SecretarySessionSources(home, secretaryAgent string) []SessionSource {
	if strings.TrimSpace(home) == "" {
		return nil
	}
	eng := strings.ToLower(strings.TrimSpace(secretaryAgent))
	seen := make(map[string]bool)
	out := make([]SessionSource, 0, 2)

	add := func(srcEng, sid string) {
		sid = strings.TrimSpace(sid)
		if sid == "" || !isSafeSessionID(sid) || seen[sid] {
			return
		}
		if srcEng != "" && !SessionCountable(srcEng) {
			return
		}
		seen[sid] = true
		out = append(out, SessionSource{
			Engine:    srcEng,
			SessionID: sid,
		})
	}

	if eng == "" || eng == "agy" {
		for _, fname := range []string{"agy-secretary-state.json", "secretary-agy.json"} {
			b, err := os.ReadFile(filepath.Join(home, fname))
			if err != nil {
				continue
			}
			var state map[string]any
			if json.Unmarshal(b, &state) != nil || state == nil {
				continue
			}
			if s, ok := state["session_id"].(string); ok && strings.TrimSpace(s) != "" {
				add("agy", s)
			}
		}
	}

	if b, err := os.ReadFile(filepath.Join(home, "secretary.session")); err == nil {
		if sid := strings.TrimSpace(string(b)); sid != "" {
			add(eng, sid)
		}
	}
	return out
}

// ManagedOwnerSessions collects all managed session IDs -> owners from history archives,
// active/shelved registry.json workers, and secretary.session.
func ManagedOwnerSessions(home, secretaryName, secretaryAgent string) []OwnerSession {
	return ManagedOwnerSessionsSince(home, secretaryName, secretaryAgent, nil)
}

// ManagedOwnerSessionsSince collects managed session IDs -> owners from history archives
// (skipping history dirs/files strictly older than since-1d when since is non-nil),
// active/shelved registry.json workers, and secretary.session.
func ManagedOwnerSessionsSince(home, secretaryName, secretaryAgent string, since *time.Time) []OwnerSession {
	if secretaryName == "" {
		secretaryName = "secretary"
	}
	if secretaryAgent == "" {
		secretaryAgent = "claude"
	}
	bySID := make(map[string]OwnerSession)

	var histCutoff time.Time
	hasHistCutoff := false
	if since != nil {
		sl := since.In(time.Local)
		histCutoff = time.Date(sl.Year(), sl.Month(), sl.Day(), 0, 0, 0, 0, time.Local).AddDate(0, 0, -1)
		hasHistCutoff = true
	}

	// 1. Archived history sessions (filtered by history cutoff when since != nil).
	histRoot := filepath.Join(home, "history")
	if realHist, err := filepath.EvalSymlinks(histRoot); err == nil {
		if dayEntries, err := os.ReadDir(realHist); err == nil {
			for _, de := range dayEntries {
				if !de.IsDir() || blockedSecretDirNames[strings.ToLower(de.Name())] {
					continue
				}
				if hasHistCutoff && historyDirBeforeCutoff(de.Name(), histCutoff) {
					continue
				}
				dayDir := filepath.Join(realHist, de.Name())
				files, err := os.ReadDir(dayDir)
				if err != nil {
					continue
				}
				for _, fe := range files {
					if fe.IsDir() || !strings.HasSuffix(fe.Name(), ".md") || fe.Name() == "INDEX.md" {
						continue
					}
					if hasHistCutoff && historyFileBeforeCutoff(fe.Name(), histCutoff) {
						continue
					}
					sp, _, ok := safeFileInRoots(filepath.Join(dayDir, fe.Name()), []string{realHist})
					if !ok {
						continue
					}
					b, err := os.ReadFile(sp)
					if err != nil {
						continue
					}
					text := string(b)
					if !strings.HasPrefix(text, "---\n") {
						continue
					}
					parts := strings.SplitN(text, "\n---\n", 2)
					meta := make(map[string]any)
					for _, line := range strings.Split(parts[0], "\n")[1:] {
						k, v, has := strings.Cut(line, ": ")
						if !has {
							continue
						}
						var parsed any
						if json.Unmarshal([]byte(v), &parsed) == nil {
							meta[k] = parsed
						}
					}
					sid := strings.TrimSpace(strVal(meta["session"]))
					worker := strings.TrimSpace(strVal(meta["worker"]))
					agent := strings.ToLower(strings.TrimSpace(strVal(meta["agent"])))
					if sid != "" && isSafeSessionID(sid) && worker != "" && worker != "subagent" && SessionCountable(agent) {
						bySID[sid] = OwnerSession{
							Owner:     worker,
							Engine:    agent,
							SessionID: sid,
						}
					}
				}
			}
		}
	}

	// 2. Registry workers (override history owner if renamed/active).
	if raw, err := os.ReadFile(filepath.Join(home, "registry.json")); err == nil {
		var reg struct {
			Workers map[string]map[string]any `json:"workers"`
		}
		if json.Unmarshal(raw, &reg) == nil {
			for name, w := range reg.Workers {
				sid := strings.TrimSpace(strVal(w["session"]))
				agent := strings.ToLower(strings.TrimSpace(strVal(w["agent"])))
				if sid != "" && SessionCountable(agent) {
					bySID[sid] = OwnerSession{
						Owner:     name,
						Engine:    agent,
						SessionID: sid,
					}
				}
			}
		}
	}

	// 3. Secretary session (agy-secretary-state.json, secretary-agy.json, secretary.session).
	for _, sec := range SecretarySessionSources(home, secretaryAgent) {
		secEng := sec.Engine
		if secEng == "" {
			secEng = strings.ToLower(strings.TrimSpace(secretaryAgent))
		}
		if SessionCountable(secEng) {
			bySID[sec.SessionID] = OwnerSession{
				Owner:     secretaryName,
				Engine:    secEng,
				SessionID: sec.SessionID,
			}
		}
	}

	out := make([]OwnerSession, 0, len(bySID))
	for _, s := range bySID {
		out = append(out, s)
	}
	return out
}

// CollectUsageByOwner aggregates token usage by owner -> "model|speed" -> [UsageParts]int64
// over the optional [Since, Until) period, reusing Collector's transcript/DB parsers.
func (c *Collector) CollectUsageByOwner(opts OwnerUsageOptions) map[string]map[string][UsageParts]int64 {
	agyDir := opts.AgyDir
	if agyDir == "" {
		agyDir = DefaultAgyDir()
	}
	claudeDirs := opts.ClaudeDirs
	if len(claudeDirs) == 0 {
		claudeDirs = DefaultClaudeDirs()
	}
	codexDirs := opts.CodexDirs
	if len(codexDirs) == 0 {
		codexDirs = DefaultCodexDirs()
	}

	var extraRoots []string
	if opts.Home != "" {
		extraRoots = []string{opts.Home}
	}

	out := make(map[string]map[string][UsageParts]int64)
	seen := make(map[string]bool)

	for _, item := range opts.Sessions {
		sid := strings.TrimSpace(item.SessionID)
		tp := strings.TrimSpace(item.TranscriptPath)
		dedupKey := sid
		if dedupKey == "" {
			dedupKey = tp
		}
		if dedupKey == "" || seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true

		eng := strings.ToLower(strings.TrimSpace(item.Engine))
		var raw *rawSessionUsage
		switch eng {
		case "agy", "claude", "codex":
			raw = c.collectRawSessionSince(eng, sid, tp, agyDir, claudeDirs, codexDirs, extraRoots, opts.Since)
		default:
			for _, probe := range []string{"claude", "agy", "codex"} {
				raw = c.collectRawSessionSince(probe, sid, tp, agyDir, claudeDirs, codexDirs, extraRoots, opts.Since)
				if raw != nil {
					break
				}
			}
		}
		if raw == nil {
			continue
		}
		for bkey, v := range raw.buckets {
			if !inPeriod(bkey, opts.Since, opts.Until) || !anyNonZero(v) {
				continue
			}
			parts := strings.Split(bkey, "|")
			model := "unknown"
			speed := "standard"
			if len(parts) > 1 {
				model = parts[1]
			}
			if len(parts) > 2 {
				speed = parts[2]
			}
			msKey := model + "|" + speed
			per := out[item.Owner]
			if per == nil {
				per = make(map[string][UsageParts]int64)
				out[item.Owner] = per
			}
			cur := per[msKey]
			for i := 0; i < UsageParts; i++ {
				cur[i] += v[i]
			}
			per[msKey] = cur
		}
	}
	return out
}

// TotalSpendUSD sums priced USD cost across an owner usage map returned by CollectUsageByOwner.
func TotalSpendUSD(byOwner map[string]map[string][UsageParts]int64, customPrices map[string][UsageParts]float64) float64 {
	var total float64
	for _, per := range byOwner {
		for msKey, parts := range per {
			model, speed, _ := strings.Cut(msKey, "|")
			if speed == "" {
				speed = "standard"
			}
			if usd, ok := CostOf(parts, model, speed, customPrices); ok {
				total += usd
			}
		}
	}
	return total
}

// SessionSpendUSD computes total priced USD spend for a single session (worker), returning (usd, true)
// when at least one priced bucket exists, or (0, false) otherwise.
func (c *Collector) SessionSpendUSD(engine, sid string, opts OwnerUsageOptions) (float64, bool) {
	if strings.TrimSpace(sid) == "" || !SessionCountable(engine) {
		return 0, false
	}
	opts.Sessions = []OwnerSession{{Owner: "_single", Engine: engine, SessionID: sid}}
	byOwner := c.CollectUsageByOwner(opts)
	per := byOwner["_single"]
	if len(per) == 0 {
		return 0, false
	}
	var total float64
	priced := false
	for msKey, parts := range per {
		model, speed, _ := strings.Cut(msKey, "|")
		if speed == "" {
			speed = "standard"
		}
		if usd, ok := CostOf(parts, model, speed, opts.CustomPrices); ok {
			total += usd
			priced = true
		}
	}
	return total, priced
}
