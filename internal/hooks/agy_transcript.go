package hooks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/usage"
	_ "modernc.org/sqlite"
)

var (
	agyUserReqRe        = regexp.MustCompile(`(?s)<USER_REQUEST>(.*?)</USER_REQUEST>`)
	agyWatchCmdRe       = regexp.MustCompile(`(?:^|[/\s'"])curia['"]?\s+watch(?:\s|$)`)
	agyBgStartRe        = regexp.MustCompile(`(?i)\btask\s+id:\s*(\S+)`)
	agyBgDescRe         = regexp.MustCompile(`(?m)^Task Description:\s*(.+)$`)
	agyBgDoneRe         = regexp.MustCompile(`(?i)Task id\s+"([^"]+)"\s+(?:(?:was|has\s+been)\s+)?(?:finished|completed|failed|exited|cancell?ed|killed)`)
	agyBgStillRunningRe = regexp.MustCompile(`(?i)\bstill\s+running\b`)
	agyBgAllStoppedRe   = regexp.MustCompile(`(?i)background tasks have been stopped`)
	agyMsgHeaderRe      = regexp.MustCompile(`\bsender=(\S+)[^\n]*?\bcontent=([^\n]*)`)
	agyBgStatusDoneRe   = regexp.MustCompile(`(?im)^Task:\s*(\S+)\s*\nStatus:\s*(?:DONE|COMPLETED|FAILED|KILLED|CANCELL?ED|STOPPED)\b`)
)

// AgyDir returns $AGY_DATA_DIR or ~/.gemini/antigravity-cli.
func (e *Engine) AgyDir() string {
	if v := strings.TrimSpace(e.getenv("AGY_DATA_DIR")); v != "" {
		return v
	}
	return usage.DefaultAgyDir()
}

// AgyTranscriptPath returns the transcript.jsonl path for sid if it exists.
func (e *Engine) AgyTranscriptPath(sid string) string {
	if sid == "" {
		return ""
	}
	p := filepath.Join(e.AgyDir(), "brain", sid, ".system_generated", "logs", "transcript.jsonl")
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return p
	}
	return ""
}

// AgyConversationDBPath returns conversations/<sid>.db if it exists.
func (e *Engine) AgyConversationDBPath(sid string) string {
	if sid == "" {
		return ""
	}
	p := filepath.Join(e.AgyDir(), "conversations", sid+".db")
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return p
	}
	return ""
}

// AgyIsSubagent reports whether an agy hook payload comes from a spawned subagent.
func AgyIsSubagent(data map[string]any) bool {
	if data == nil {
		return false
	}
	cid := firstNonEmpty(asStr(data["conversationId"]), asStr(data["conversation_id"]))
	root := asStr(data["rootConversationId"])
	return cid != "" && root != "" && cid != root
}

// SplitAgyText splits text into UTF-8 chunks each <= maxBytes, preferring markdown boundaries.
func SplitAgyText(text string, maxBytes int) []string {
	if text == "" {
		return nil
	}
	if maxBytes < 1 {
		maxBytes = 1
	}
	raw := []byte(text)
	if len(raw) <= maxBytes {
		return []string{text}
	}
	type markerSpec struct {
		pat     []byte
		minFrac float64
		drop    int
	}
	markers := []markerSpec{
		{[]byte("\n## "), 0.4, 1},
		{[]byte("\n# "), 0.4, 1},
		{[]byte("\n\n"), 0.25, 2},
		{[]byte("\n"), 0.1, 1},
	}
	var chunks []string
	pos, n := 0, len(raw)
	for pos < n {
		if n-pos <= maxBytes {
			if chunk := string(raw[pos:]); chunk != "" {
				chunks = append(chunks, chunk)
			}
			break
		}
		end := pos + maxBytes
		for end > pos && (raw[end]&0xC0) == 0x80 {
			end--
		}
		if end == pos {
			end = pos + 1
			for end < n && (raw[end]&0xC0) == 0x80 {
				end++
			}
		}
		cut := -1
		for _, m := range markers {
			startSearch := pos + int(float64(maxBytes)*m.minFrac)
			if startSearch >= end {
				continue
			}
			idx := bytes.LastIndex(raw[startSearch:end], m.pat)
			if idx != -1 {
				absIdx := startSearch + idx
				if chunk := string(raw[pos:absIdx]); chunk != "" {
					chunks = append(chunks, chunk)
				}
				pos = absIdx + m.drop
				cut = absIdx
				break
			}
		}
		if cut == -1 {
			chunks = append(chunks, string(raw[pos:end]))
			pos = end
		}
	}
	return chunks
}

// AgyInjectSteps builds `{"injectSteps": [{"systemMessage": {"systemMessage": ...}}, ...]}`
// packing small parts with sep and splitting oversized parts <= AgySystemMessageMaxBytes.
func AgyInjectSteps(parts ...string) map[string]any {
	return AgyInjectStepsLimit(AgySystemMessageMaxBytes, "\n\n", parts...)
}

// AgyInjectStepsLimit builds injectSteps with a custom byte limit and separator.
func AgyInjectStepsLimit(maxBytes int, sep string, parts ...string) map[string]any {
	sepBytes := len([]byte(sep))
	var chunks []string
	for _, part := range parts {
		if part == "" {
			continue
		}
		for _, piece := range SplitAgyText(part, maxBytes) {
			if len(chunks) > 0 && len([]byte(chunks[len(chunks)-1]))+sepBytes+len([]byte(piece)) <= maxBytes {
				chunks[len(chunks)-1] = chunks[len(chunks)-1] + sep + piece
			} else {
				chunks = append(chunks, piece)
			}
		}
	}
	if len(chunks) == 0 {
		return map[string]any{}
	}
	steps := make([]map[string]any, 0, len(chunks))
	for _, c := range chunks {
		steps = append(steps, map[string]any{
			"systemMessage": map[string]any{"systemMessage": c},
		})
	}
	return map[string]any{"injectSteps": steps}
}

func parseInvocationNum(data map[string]any) (int, bool) {
	if data == nil {
		return 0, false
	}
	raw, ok := data["invocationNum"]
	if !ok || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n), true
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n, true
		}
	}
	return 0, false
}

// AgyFirstInTurn reports whether an agy PreInvocation hook opens a new turn.
// Preserves 0-based (0,1,2...) and 1-based compat (1 when !wasBusy) + prevTurnKey dedup.
func AgyFirstInTurn(data map[string]any, wasBusy bool, prevTurnKey *string) bool {
	inv, ok := parseInvocationNum(data)
	if !ok {
		return true
	}
	turnKey := fmt.Sprintf("%s:%s", asStr(data["initialNumSteps"]), truncateRunes(asStr(data["lastUserInput"]), 120))
	if inv <= 0 {
		return !wasBusy || prevTurnKey == nil || turnKey != *prevTurnKey
	}
	if inv == 1 && !wasBusy {
		return prevTurnKey == nil || turnKey != *prevTurnKey
	}
	return false
}

// AgyTextHash returns a 32-char SHA-256 hex digest of text for turn comparison.
func AgyTextHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:32]
}

func agyUserText(content string) string {
	if m := agyUserReqRe.FindStringSubmatch(content); m != nil {
		return strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(content)
}

// AgyNewestUserInput reads the newest USER_INPUT step from the tail of transcript.jsonl.
func (e *Engine) AgyNewestUserInput(sid string, tailSize int64) (step int, words string, ok bool) {
	p := e.AgyTranscriptPath(sid)
	if p == "" {
		return 0, "", false
	}
	if tailSize <= 0 {
		tailSize = 1 << 18
	}
	f, err := os.Open(p)
	if err != nil {
		return 0, "", false
	}
	defer f.Close()
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, "", false
	}
	start := end - tailSize
	if start < 0 {
		start = 0
	}
	_, _ = f.Seek(start, io.SeekStart)
	data, err := io.ReadAll(f)
	if err != nil {
		return 0, "", false
	}
	best := -1
	bestWords := ""
	for _, line := range bytes.Split(data, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"USER_INPUT"`)) {
			continue
		}
		var entry map[string]any
		if json.Unmarshal(line, &entry) != nil || asStr(entry["type"]) != "USER_INPUT" {
			continue
		}
		if rawIdx, has := entry["step_index"]; has && rawIdx != nil {
			idx := intField(entry, "step_index")
			if idx > best {
				best = idx
				bestWords = agyUserText(asStr(entry["content"]))
			}
		}
	}
	if best < 0 {
		return 0, "", false
	}
	return best, bestWords, true
}

// AgyLatestCheckpoint finds the newest CHECKPOINT step index in transcript.jsonl (backward chunked scan)
// or falls back to SQLite steps table when transcript.jsonl is absent.
func (e *Engine) AgyLatestCheckpoint(sid string, chunkSize int64) (int, bool) {
	if chunkSize <= 0 {
		chunkSize = 1 << 18
	}
	if p := e.AgyTranscriptPath(sid); p != "" {
		f, err := os.Open(p)
		if err != nil {
			return 0, false
		}
		defer f.Close()
		end, err := f.Seek(0, io.SeekEnd)
		if err != nil {
			return 0, false
		}
		var carry []byte
		pos := end
		for pos > 0 {
			readStart := pos - chunkSize
			if readStart < 0 {
				readStart = 0
			}
			_, _ = f.Seek(readStart, io.SeekStart)
			buf := make([]byte, pos-readStart)
			n, _ := io.ReadFull(f, buf)
			block := append(buf[:n], carry...)
			pos = readStart

			var complete []byte
			if pos > 0 {
				nl := bytes.IndexByte(block, '\n')
				if nl == -1 {
					carry = block
					continue
				}
				carry = block[:nl]
				complete = block[nl+1:]
			} else {
				carry = nil
				complete = block
			}
			if !bytes.Contains(complete, []byte(`"CHECKPOINT"`)) {
				continue
			}
			found := false
			best := 0
			for _, line := range bytes.Split(complete, []byte("\n")) {
				if !bytes.Contains(line, []byte(`"CHECKPOINT"`)) {
					continue
				}
				var entry map[string]any
				if json.Unmarshal(line, &entry) != nil || asStr(entry["type"]) != "CHECKPOINT" {
					continue
				}
				if _, has := entry["step_index"]; has {
					idx := intField(entry, "step_index")
					if !found || idx > best {
						best = idx
						found = true
					}
				}
			}
			if found {
				return best, true
			}
		}
		return 0, false
	}

	if dbPath := e.AgyConversationDBPath(sid); dbPath != "" {
		uri := "file:" + strings.ReplaceAll(dbPath, "?", "%3F") + "?mode=ro&_busy_timeout=500"
		db, err := sql.Open("sqlite", uri)
		if err != nil {
			return 0, false
		}
		defer db.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		var idx sql.NullInt64
		err = db.QueryRowContext(ctx, "SELECT MAX(idx) FROM steps WHERE typeof(step_type) = 'text' AND UPPER(step_type) = 'CHECKPOINT'").Scan(&idx)
		if err == nil && idx.Valid {
			return int(idx.Int64), true
		}
	}
	return 0, false
}

// AgyLatestContextTokens returns the latest prompt context size (input_tokens + cache_read_tokens).
func (e *Engine) AgyLatestContextTokens(sid string) int {
	if p := e.AgyTranscriptPath(sid); p != "" {
		if f, err := os.Open(p); err == nil {
			defer f.Close()
			if end, err := f.Seek(0, io.SeekEnd); err == nil {
				start := end - (1 << 18)
				if start < 0 {
					start = 0
				}
				_, _ = f.Seek(start, io.SeekStart)
				if data, err := io.ReadAll(f); err == nil {
					lines := bytes.Split(data, []byte("\n"))
					for i := len(lines) - 1; i >= 0; i-- {
						line := lines[i]
						if !bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) {
							continue
						}
						var entry map[string]any
						if json.Unmarshal(line, &entry) != nil || asStr(entry["type"]) != "PLANNER_RESPONSE" {
							continue
						}
						inp := intField(entry, "input_tokens")
						cr := intField(entry, "cache_read_tokens")
						if inp > 0 || cr > 0 {
							return inp + cr
						}
					}
				}
			}
		}
	}

	if dbPath := e.AgyConversationDBPath(sid); dbPath != "" {
		uri := "file:" + strings.ReplaceAll(dbPath, "?", "%3F") + "?mode=ro&_busy_timeout=500"
		db, err := sql.Open("sqlite", uri)
		if err != nil {
			return 0
		}
		defer db.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		rows, err := db.QueryContext(ctx, "SELECT metadata FROM steps WHERE metadata IS NOT NULL ORDER BY idx DESC LIMIT 32")
		if err != nil {
			return 0
		}
		defer rows.Close()
		for rows.Next() {
			var meta []byte
			if rows.Scan(&meta) != nil || len(meta) == 0 {
				continue
			}
			mfs, ok := usage.DecodeProtobuf(meta)
			if !ok {
				continue
			}
			var usageBlob []byte
			for _, f := range mfs {
				if f.Num == 9 && f.Wire == 2 {
					usageBlob = f.Raw
					break
				}
			}
			if len(usageBlob) == 0 {
				continue
			}
			ufs, _ := usage.DecodeProtobuf(usageBlob)
			var inp, cr int64
			for _, f := range ufs {
				if f.Wire == 0 {
					if f.Num == 2 {
						inp = int64(f.Val)
					} else if f.Num == 5 {
						cr = int64(f.Val)
					}
				}
			}
			if inp > 0 || cr > 0 {
				return int(inp + cr)
			}
		}
	}
	return 0
}

// AgyPayloadBackgroundTasks extracts active non-watch, non-daemon background tasks from a Stop payload.
func (e *Engine) AgyPayloadBackgroundTasks(data map[string]any) []string {
	raw, ok := data["background_tasks"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	cfg := e.cfg()
	var out []string
	for _, item := range raw {
		switch v := item.(type) {
		case string:
			desc := strings.TrimSpace(v)
			if desc != "" && !agyWatchCmdRe.MatchString(desc) {
				out = append(out, desc)
			}
		case map[string]any:
			st := strings.ToLower(strings.TrimSpace(asStr(v["status"])))
			if st == "" {
				st = "running"
			}
			if st != "running" {
				continue
			}
			if boolField(v, "is_daemon") || boolField(v, "isDaemon") {
				continue
			}
			desc := strings.TrimSpace(firstNonEmpty(asStr(v["command"]), asStr(v["description"]), asStr(v["label"]), asStr(v["id"])))
			if desc != "" && agyWatchCmdRe.MatchString(desc) {
				continue
			}
			if desc == "" {
				desc = cfg.Tr("后台任务", "bg task")
			}
			out = append(out, desc)
		}
	}
	return out
}

func agyUnwrapArg(val any) any {
	s, ok := val.(string)
	if !ok {
		return val
	}
	t := strings.TrimSpace(s)
	if len(t) >= 2 && ((t[0] == '"' && t[len(t)-1] == '"') || ((t[0] == '[' || t[0] == '{') && (t[len(t)-1] == ']' || t[len(t)-1] == '}'))) {
		var parsed any
		if json.Unmarshal([]byte(t), &parsed) == nil {
			return parsed
		}
	}
	return val
}

func isTruthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	case string:
		low := strings.ToLower(strings.TrimSpace(x))
		return low == "true" || low == "1"
	}
	return false
}

// AgyBackgroundTasks scans transcript.jsonl for active non-watch, non-daemon background tasks.
func (e *Engine) AgyBackgroundTasks(sid, sinceISO string) []string {
	p := e.AgyTranscriptPath(sid)
	if p == "" {
		return nil
	}
	var sinceTS *float64
	if sinceISO != "" {
		if t, ok := parseEventTS(sinceISO); ok {
			v := float64(t.UnixNano())/1e9 - 5.0
			sinceTS = &v
		}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}

	type callMeta struct {
		kind      string
		desc      string
		condition string
	}
	type taskInfo struct {
		desc      string
		kind      string
		condition string
	}

	daemonCmds := make(map[string]bool)
	var pendingCalls []callMeta
	running := make(map[string]taskInfo)
	var runningOrder []string

	for _, rawLine := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		switch asStr(entry["type"]) {
		case "PLANNER_RESPONSE":
			pendingCalls = nil
			tcs, _ := entry["tool_calls"].([]any)
			for _, rawTC := range tcs {
				tc, ok := rawTC.(map[string]any)
				if !ok {
					continue
				}
				tname := asStr(tc["name"])
				targs, _ := tc["args"].(map[string]any)
				cm := callMeta{kind: "command"}
				switch tname {
				case "run_command":
					cmd := strings.TrimSpace(asStr(agyUnwrapArg(targs["CommandLine"])))
					cm.desc = cmd
					if isTruthy(agyUnwrapArg(targs["IsDaemon"])) {
						cm.kind = "daemon"
						if cmd != "" {
							daemonCmds[cmd] = true
						}
					}
				case "schedule":
					cron := strings.TrimSpace(asStr(agyUnwrapArg(targs["CronExpression"])))
					prompt := strings.TrimSpace(asStr(agyUnwrapArg(targs["Prompt"])))
					cond := strings.TrimSpace(asStr(agyUnwrapArg(targs["TimerCondition"])))
					if prompt != "" {
						cm.desc = truncateRunes(strings.SplitN(prompt, "\n", 2)[0], 120)
					}
					if cron != "" || isTruthy(agyUnwrapArg(targs["IsDaemon"])) {
						cm.kind = "cron"
					} else {
						cm.kind = "timer"
						if !strings.EqualFold(cond, "never") {
							cm.condition = cond
						}
					}
				case "manage_task":
					act := strings.ToLower(strings.TrimSpace(asStr(agyUnwrapArg(targs["Action"]))))
					tid := strings.TrimSpace(asStr(agyUnwrapArg(targs["TaskId"])))
					if act == "kill" && tid != "" {
						delete(running, tid)
					}
				}
				pendingCalls = append(pendingCalls, cm)
			}

		case "GENERIC":
			var cm *callMeta
			if len(pendingCalls) > 0 {
				c := pendingCalls[0]
				pendingCalls = pendingCalls[1:]
				cm = &c
			}
			content := asStr(entry["content"])
			st := strings.ToUpper(strings.TrimSpace(asStr(entry["status"])))
			if st == "RUNNING" {
				m := agyBgStartRe.FindStringSubmatch(content)
				if m == nil {
					continue
				}
				if sinceTS != nil {
					if cts, ok := parseEventTS(asStr(entry["created_at"])); ok {
						if float64(cts.UnixNano())/1e9 < *sinceTS {
							continue
						}
					}
				}
				tid := m[1]
				desc := tid
				if dm := agyBgDescRe.FindStringSubmatch(content); dm != nil {
					desc = strings.TrimSpace(dm[1])
				} else if cm != nil && cm.desc != "" {
					desc = cm.desc
				}
				kind := "command"
				cond := ""
				if cm != nil {
					kind = cm.kind
					cond = cm.condition
				}
				if kind == "daemon" || kind == "cron" {
					continue
				}
				if agyWatchCmdRe.MatchString(desc) || daemonCmds[desc] {
					continue
				}
				if _, exists := running[tid]; !exists {
					runningOrder = append(runningOrder, tid)
				}
				running[tid] = taskInfo{desc: desc, kind: kind, condition: cond}
			} else if sm := agyBgStatusDoneRe.FindStringSubmatch(content); sm != nil {
				delete(running, sm[1])
			}

		case "SYSTEM_MESSAGE":
			content := asStr(entry["content"])
			matches := agyMsgHeaderRe.FindAllStringSubmatchIndex(content, -1)
			if len(matches) > 0 {
				for _, idx := range matches {
					sender := content[idx[2]:idx[3]]
					firstLine := strings.TrimSpace(content[idx[4]:idx[5]])
					if firstLine == "" {
						for _, l := range strings.Split(content[idx[1]:], "\n") {
							if t := strings.TrimSpace(l); t != "" {
								firstLine = t
								break
							}
						}
					}
					if sender == "system" && agyBgAllStoppedRe.MatchString(firstLine) {
						running = make(map[string]taskInfo)
						continue
					}
					isStillRunning := agyBgStillRunningRe.MatchString(firstLine)
					if !isStillRunning {
						for tid, info := range running {
							if tid != sender && info.kind == "timer" && info.condition != "" {
								if strings.EqualFold(info.condition, "any") || info.condition == sender {
									delete(running, tid)
								}
							}
						}
					}
					if isStillRunning {
						continue
					}
					if info, exists := running[sender]; exists {
						if info.kind == "timer" || agyBgDoneRe.MatchString(firstLine) || !strings.HasPrefix(strings.ToLower(firstLine), "task id") {
							delete(running, sender)
						}
					}
					for _, dm := range agyBgDoneRe.FindAllStringSubmatch(firstLine, -1) {
						delete(running, dm[1])
					}
				}
			} else {
				first := strings.SplitN(content, "\n", 2)[0]
				if !agyBgStillRunningRe.MatchString(first) {
					for _, dm := range agyBgDoneRe.FindAllStringSubmatch(content, -1) {
						delete(running, dm[1])
					}
				}
			}
		}
	}

	var out []string
	for _, tid := range runningOrder {
		if info, ok := running[tid]; ok {
			out = append(out, info.desc)
		}
	}
	return out
}

// ---------- Agy secretary persistent state & session tracking ----------

// ReadAgySecretaryState reads HOME/agy-secretary-state.json.
func (e *Engine) ReadAgySecretaryState() map[string]any {
	b, err := os.ReadFile(filepath.Join(e.Home, AgySecStateFile))
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

// UpdateAgySecretaryState merges fields into HOME/agy-secretary-state.json atomically.
func (e *Engine) UpdateAgySecretaryState(fields map[string]any) map[string]any {
	st := e.ReadAgySecretaryState()
	for k, v := range fields {
		st[k] = v
	}
	if b, err := json.MarshalIndent(st, "", "  "); err == nil {
		_ = atomicWriteFile(filepath.Join(e.Home, AgySecStateFile), append(b, '\n'), 0o644)
	}
	return st
}

// ReadAgySecretarySessions reads HOME/agy-secretary-sessions.json.
func (e *Engine) ReadAgySecretarySessions() map[string]map[string]any {
	b, err := os.ReadFile(filepath.Join(e.Home, AgySecSessionsFile))
	if err != nil {
		return map[string]map[string]any{}
	}
	var doc struct {
		Sessions map[string]map[string]any `json:"sessions"`
	}
	if json.Unmarshal(b, &doc) != nil || doc.Sessions == nil {
		return map[string]map[string]any{}
	}
	return doc.Sessions
}

// UpdateAgySecretarySession updates a single conversation record in agy-secretary-sessions.json with flock.
func (e *Engine) UpdateAgySecretarySession(sid string, fields map[string]any) map[string]any {
	if sid == "" {
		return map[string]any{}
	}
	lf, err := acquireFileLock(filepath.Join(e.Home, "."+AgySecSessionsFile+".lock"))
	if err == nil {
		defer releaseFileLock(lf)
	}
	sessions := e.ReadAgySecretarySessions()
	rec := sessions[sid]
	if rec == nil {
		rec = map[string]any{}
	}
	for k, v := range fields {
		rec[k] = v
	}
	sessions[sid] = rec
	if len(sessions) > AgySecSessionsMax {
		type kv struct {
			k string
			t float64
		}
		all := make([]kv, 0, len(sessions))
		for k, v := range sessions {
			all = append(all, kv{k: k, t: floatField(v, "injected_at")})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].t > all[j].t })
		trimmed := make(map[string]map[string]any, AgySecSessionsMax)
		for i := 0; i < AgySecSessionsMax && i < len(all); i++ {
			trimmed[all[i].k] = sessions[all[i].k]
		}
		sessions = trimmed
	}
	if b, err := json.MarshalIndent(map[string]any{"sessions": sessions}, "", "  "); err == nil {
		_ = atomicWriteFile(filepath.Join(e.Home, AgySecSessionsFile), append(b, '\n'), 0o644)
	}
	return rec
}

var notUserPrefixes = []string{"<cross-session-message", "<task-notification", "[curia", "<system-reminder"}

func isDesktopUserPromptPrefix(s string) bool {
	t := strings.TrimLeft(s, " \t\r\n")
	return strings.HasPrefix(t, "[curia] 用户从桌面端发来的消息") ||
		strings.HasPrefix(t, "[curia] User message from desktop")
}

func startsWithNotUser(s string) bool {
	if isDesktopUserPromptPrefix(s) {
		return false
	}
	t := strings.TrimLeft(s, " \t\r\n")
	for _, p := range notUserPrefixes {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

// AgyUserTurn determines whether the user typed to open this PreInvocation turn.
func (e *Engine) AgyUserTurn(data, st map[string]any) (bool, map[string]any) {
	if e.AgyUserTurnFn != nil {
		return e.AgyUserTurnFn(data, st)
	}
	text := asStr(data["lastUserInput"])
	if startsWithNotUser(text) {
		return false, map[string]any{}
	}
	h := AgyTextHash(text)
	conv := asStr(data["conversationId"])
	was := asStr(st["last_user_conv"])
	newConv := conv != "" && was != "" && conv != was
	var base *int
	if !newConv && st["last_user_step"] != nil {
		v := intField(st, "last_user_step")
		base = &v
	}
	idx, words, hasStep := e.AgyNewestUserInput(conv, 0)
	located := hasStep && AgyTextHash(words) == h
	confirmed := located && (base == nil || idx > *base)
	newWords := newConv || h != asStr(st["last_user_hash"])
	var byUser bool
	if newWords {
		byUser = true
	} else {
		byUser = confirmed && asStr(st["user_pending"]) != h
	}
	var step any
	if confirmed {
		if base == nil || idx > *base {
			step = idx
		} else {
			step = *base
		}
	} else if located && base != nil {
		if idx > *base {
			step = idx
		} else {
			step = *base
		}
	} else if base != nil {
		step = *base
	}
	var pending any = h
	if confirmed {
		pending = nil
	}
	return byUser, map[string]any{
		"last_user_hash":  h,
		"last_user_input": truncateRunes(text, 120),
		"last_user_conv":  firstNonEmpty(conv, was),
		"last_user_step":  step,
		"user_pending":    pending,
	}
}

// AgySettleUserStep records the flushed USER_INPUT step index after a turn completes.
func (e *Engine) AgySettleUserStep() {
	st := e.ReadAgySecretaryState()
	h := asStr(st["last_user_hash"])
	if h == "" {
		return
	}
	idx, words, ok := e.AgyNewestUserInput(asStr(st["last_user_conv"]), 0)
	if !ok || AgyTextHash(words) != h {
		return
	}
	newStep := idx
	hasBase := st["last_user_step"] != nil
	base := intField(st, "last_user_step")
	if hasBase && base > newStep {
		newStep = base
	}
	if !hasBase || newStep != base || st["user_pending"] != nil {
		e.UpdateAgySecretaryState(map[string]any{
			"last_user_step": newStep,
			"user_pending":   nil,
		})
	}
}

// AgyCtxSoftReminder returns a soft context-size / overnight reminder paragraph when due, else "".
func (e *Engine) AgyCtxSoftReminder(sid string, rec map[string]any, fallbackSeenDate string) string {
	if sid == "" {
		return ""
	}
	cfg := e.cfg()
	warnTok := configInt(cfg, "agy_ctx_warn_tokens", AgyCtxWarnDefault)
	overnightTok := configInt(cfg, "agy_overnight_ctx_warn_tokens", AgyOvernightCtxWarnDefault)
	if warnTok <= 0 && overnightTok <= 0 {
		return ""
	}
	today := e.now().Format("2006-01-02")
	if rec == nil {
		rec = e.ReadAgySecretarySessions()[sid]
	}
	hasInjectedRec := rec != nil && floatField(rec, "injected_at") > 0
	prevDate := asStr(rec["last_active_date"])
	if prevDate == "" {
		seenDate := strings.TrimSpace(fallbackSeenDate)
		if seenDate == "" {
			if b, err := os.ReadFile(filepath.Join(e.Home, "user-seen.date")); err == nil {
				seenDate = strings.TrimSpace(string(b))
			}
		}
		if seenDate != "" && seenDate < today {
			prevDate = seenDate
		}
	}
	ctx := e.AgyLatestContextTokens(sid)
	updates := map[string]any{}
	if prevDate != today {
		updates["last_active_date"] = today
	}
	if ctx <= 0 {
		if len(updates) > 0 && hasInjectedRec {
			e.UpdateAgySecretarySession(sid, updates)
		}
		return ""
	}
	prevWarned := intField(rec, "ctx_warned_tokens")
	sizeDue := warnTok > 0 && ctx >= warnTok && (prevWarned <= 0 || ctx >= prevWarned+100_000)
	overnightDue := prevDate != "" && prevDate < today && overnightTok > 0 && ctx >= overnightTok && asStr(rec["overnight_warned_date"]) != today
	if !sizeDue && !overnightDue {
		if len(updates) > 0 && hasInjectedRec {
			e.UpdateAgySecretarySession(sid, updates)
		}
		return ""
	}
	if sizeDue {
		updates["ctx_warned_tokens"] = ctx
	}
	if overnightDue {
		updates["overnight_warned_date"] = today
	}
	if hasInjectedRec {
		e.UpdateAgySecretarySession(sid, updates)
	}
	ctxK := int(math.Round(float64(ctx) / 1000.0))
	warnK := int(math.Round(float64(warnTok) / 1000.0))
	if warnK <= 0 {
		warnK = AgyCtxWarnDefault / 1000
	}
	if overnightDue && sizeDue {
		return cfg.Tr(
			fmt.Sprintf("[curia] 提示：隔夜首次唤醒且当前上下文已达约 %dk tokens（≥ %dk 软阈值，隔夜缓存多已失效）。处理完手头事且无待定项时，可更新 `secretary-notes.md` 后手动执行 `curia start --new -d` 换新会话或 `/compact`（不会自动切换）。", ctxK, warnK),
			fmt.Sprintf("[curia] Tip: first wake overnight and context is ~%dk tokens (>= %dk soft threshold; overnight cache has likely expired). Once current items are settled, consider updating `secretary-notes.md` and running `curia start --new -d` or `/compact` manually (never auto-switched).", ctxK, warnK),
		)
	}
	if overnightDue {
		return cfg.Tr(
			fmt.Sprintf("[curia] 提示：隔夜首次唤醒，当前会话上下文约 %dk tokens（隔夜缓存多已失效）。处理完当前事项后，可更新 `secretary-notes.md` 并手动执行 `curia start --new -d` 换新会话或 `/compact`（不会自动切换）。", ctxK),
			fmt.Sprintf("[curia] Tip: first wake overnight with ~%dk tokens in context (overnight cache has likely expired). After handling current items, consider updating `secretary-notes.md` and running `curia start --new -d` or `/compact` manually (never auto-switched).", ctxK),
		)
	}
	return cfg.Tr(
		fmt.Sprintf("[curia] 提示：当前会话上下文约 %dk tokens（≥ %dk 软阈值），缓存前缀较长。忙完手头事且无待定项时，可更新 `secretary-notes.md` 后手动执行 `curia start --new -d` 换新会话或 `/compact`（不会自动切换）。", ctxK, warnK),
		fmt.Sprintf("[curia] Tip: current context is ~%dk tokens (>= %dk soft threshold). When current work settles, consider updating `secretary-notes.md` and running `curia start --new -d` or `/compact` manually (never auto-switched).", ctxK, warnK),
	)
}
