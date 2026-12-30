package transcript

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// MaxToolCommandRunes bounds single-line command/argument previews sent to the Workbench.
	MaxToolCommandRunes = 120
	// MaxToolPurposeRunes bounds operation purpose/summary labels sent to the Workbench.
	MaxToolPurposeRunes = 120
	// MaxToolPathRunes bounds short file path previews.
	MaxToolPathRunes = 80
)

var (
	redactQuotedSingleHeaderRe = regexp.MustCompile(`(?i)(')(Authorization\s*:\s*(?:(?:Bearer|Basic|Token)\s+)?|(?:X-API-Key|Private-Token|Cookie)\s*:\s*)[^']+(')`)
	redactQuotedDoubleHeaderRe = regexp.MustCompile(`(?i)(")(Authorization\s*:\s*(?:(?:Bearer|Basic|Token)\s+)?|(?:X-API-Key|Private-Token|Cookie)\s*:\s*)[^"]+(")`)
	redactHeaderRe             = regexp.MustCompile(`(?i)\b(Authorization\s*:\s*(?:(?:Bearer|Basic|Token)\s+)?|(?:X-API-Key|Private-Token|Cookie)\s*:\s*)(?:'[^']*'|"[^"]*"|[^\s;'"]+)`)
	redactBearerRe             = regexp.MustCompile(`(?i)\b(Bearer)(\s+)[A-Za-z0-9._~+/=-]{8,}`)
	redactCurlUserRe           = regexp.MustCompile(`(?i)(^|\s)(-u|--user)(?:\s+|=)(?:'[^':]*:(?:[^'/]|/[^'/])[^']*'|"[^":]*:(?:[^"/]|/[^"/])[^"]*"|[^\s'":]+:(?:[^/\s'"]|/[^/\s'"])[^\s'"]*)`)
	redactSensitiveKVRe        = regexp.MustCompile(`(?i)(^|[\s;&|?(])([A-Za-z0-9_]*(?:TOKEN|SECRET|API_?KEY|PASSWORD|PASSWD|AUTH_?KEY|ACCESS_?KEY|PRIVATE_?KEY|SECRET_?KEY|COOKIE)(?:_?(?:VALUE|VAL))?)(\s*=\s*)(?:'[^']*'|"[^"]*"|[^\s;&|'")]+)`)
	redactFlagSecretRe         = regexp.MustCompile(`(?i)(--(?:token|api-key|apikey|secret|password|passwd|auth-token|access-token|private-token|bearer|cookie))(?:\s+|=)(?:'[^']*'|"[^"]*"|[^\s;&|'"]+)`)
	redactKnownKeyRe           = regexp.MustCompile(`(?:\bsk-[A-Za-z0-9_-]{12,}|\bgh[pousr]_[A-Za-z0-9_]{12,}|\bgithub_pat_[A-Za-z0-9_]{12,}|\bglpat-[A-Za-z0-9_-]{12,}|\bAIza[0-9A-Za-z_-]{20,}|\bxox[baprs]-[0-9A-Za-z-]{10,})`)
	redactURLCredsRe           = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)([^/\s:@'"]*):([^/\s@'"]+)@`)
)

// ToolPreview carries normalized, redacted display metadata extracted from a tool invocation.
type ToolPreview struct {
	Purpose    string
	Summary    string
	Command    string
	Detail     string
	TargetPath string
}

// RedactSensitiveCommand collapses whitespace to a single line and masks common credentials
// (Authorization/X-API-Key/Private-Token/Cookie headers, Bearer tokens, TOKEN/SECRET/PASSWORD env vars, API keys, URL creds).
func RedactSensitiveCommand(raw string) string {
	s := collapseSpaces(raw)
	if s == "" {
		return ""
	}
	s = redactQuotedSingleHeaderRe.ReplaceAllString(s, `${1}${2}[REDACTED]${3}`)
	s = redactQuotedDoubleHeaderRe.ReplaceAllString(s, `${1}${2}[REDACTED]${3}`)
	s = redactHeaderRe.ReplaceAllString(s, `${1}[REDACTED]`)
	s = redactBearerRe.ReplaceAllString(s, `${1}${2}[REDACTED]`)
	s = redactCurlUserRe.ReplaceAllString(s, `${1}${2} [REDACTED]`)
	s = redactSensitiveKVRe.ReplaceAllString(s, `${1}${2}${3}[REDACTED]`)
	s = redactFlagSecretRe.ReplaceAllString(s, `${1} [REDACTED]`)
	s = redactKnownKeyRe.ReplaceAllString(s, `[REDACTED]`)
	s = redactURLCredsRe.ReplaceAllString(s, `${1}[REDACTED]@`)
	return s
}

// TruncateSanitizedPreview collapses whitespace, masks credentials, and truncates safely at
// rune boundaries to maxRunes (appending "…" when shortened).
func TruncateSanitizedPreview(raw string, maxRunes int) string {
	clean := RedactSensitiveCommand(raw)
	if clean == "" {
		return ""
	}
	if maxRunes <= 0 {
		maxRunes = MaxToolCommandRunes
	}
	if utf8.RuneCountInString(clean) <= maxRunes {
		return clean
	}
	if maxRunes <= 1 {
		return "…"
	}
	return strings.TrimRight(truncateRunes(clean, maxRunes-1), " \t") + "…"
}

// ShortToolPath returns a concise file path suitable for inline display:
// the trailing 2 path segments ("dir/file.ext") when available, or the basename.
func ShortToolPath(rawPath string) string {
	s := strings.TrimSpace(rawPath)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, `\`, `/`)
	trimmed := strings.TrimRight(s, "/")
	if trimmed == "" {
		return "/"
	}
	rawParts := strings.Split(trimmed, "/")
	parts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return filepath.Base(trimmed)
	}
	out := parts[len(parts)-1]
	if len(parts) >= 2 {
		cand := parts[len(parts)-2] + "/" + parts[len(parts)-1]
		if utf8.RuneCountInString(cand) <= MaxToolPathRunes {
			out = cand
		}
	}
	if utf8.RuneCountInString(out) > MaxToolPathRunes {
		return strings.TrimRight(truncateRunes(out, MaxToolPathRunes-1), " ") + "…"
	}
	return out
}

func canonicalToolBaseName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if idx := strings.LastIndex(n, ":"); idx >= 0 && idx+1 < len(n) {
		n = n[idx+1:]
	}
	return n
}

func stringifyCommandArg(v any) string {
	if v == nil {
		return ""
	}
	if sl, ok := v.([]any); ok {
		parts := make([]string, 0, len(sl))
		for _, item := range sl {
			s := strings.TrimSpace(fmt.Sprint(item))
			if s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, " ")
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func unwrapToolArgsMap(args any) (map[string]any, bool) {
	if s, ok := args.(string); ok {
		var parsed map[string]any
		if json.Unmarshal([]byte(s), &parsed) == nil && parsed != nil {
			args = parsed
		}
	}
	m, ok := args.(map[string]any)
	if !ok || m == nil {
		return nil, false
	}
	unwrapped := make(map[string]any, len(m))
	for k, v := range m {
		unwrapped[k] = unwrapAgyArg(v)
	}
	return unwrapped, true
}

// BuildToolPreview extracts structured purpose, summary, sanitized command/short path,
// backward-compatible detail, and optional full target path from a tool invocation.
func BuildToolPreview(name string, args any) ToolPreview {
	unwrapped, isMap := unwrapToolArgsMap(args)
	if !isMap {
		if args == nil {
			return ToolPreview{}
		}
		cmd := TruncateSanitizedPreview(fmt.Sprint(args), MaxToolCommandRunes)
		return ToolPreview{
			Summary: cmd,
			Command: cmd,
			Detail:  cmd,
		}
	}

	firstNonEmpty := func(keys ...string) any {
		for _, k := range keys {
			if v, exists := unwrapped[k]; exists && v != nil {
				if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
					continue
				}
				return v
			}
		}
		return nil
	}
	firstString := func(keys ...string) string {
		v := firstNonEmpty(keys...)
		if v == nil {
			return ""
		}
		return strings.TrimSpace(fmt.Sprint(v))
	}

	lname := canonicalToolBaseName(name)
	explicitPurpose := TruncateSanitizedPreview(
		firstString("toolSummary", "description", "justification"),
		MaxToolPurposeRunes,
	)

	switch lname {
	case "run_command", "bash", "shell", "shell_command", "exec_command", "local_shell_call":
		rawCmd := stringifyCommandArg(firstNonEmpty("CommandLine", "command", "cmd"))
		cmd := TruncateSanitizedPreview(rawCmd, MaxToolCommandRunes)
		purpose := explicitPurpose
		summary := purpose
		if summary == "" {
			summary = cmd
		}
		detail := cmd
		if detail == "" {
			detail = purpose
		}
		return ToolPreview{
			Purpose: purpose,
			Summary: summary,
			Command: cmd,
			Detail:  detail,
		}

	case "read_file", "read", "view_file", "view_file_outline", "view_code_item":
		fullPath := firstString("Path", "path", "file_path", "AbsolutePath", "File")
		shortPath := ShortToolPath(fullPath)
		purpose := explicitPurpose
		if purpose == "" {
			purpose = "Read file"
		}
		summary := explicitPurpose
		if summary == "" {
			if shortPath != "" {
				summary = "Read " + shortPath
			} else {
				summary = purpose
			}
		}
		detail := shortPath
		if detail == "" {
			detail = purpose
		}
		return ToolPreview{
			Purpose:    purpose,
			Summary:    summary,
			Command:    shortPath,
			Detail:     detail,
			TargetPath: fullPath,
		}

	case "write_file", "write", "write_to_file", "create_file":
		fullPath := firstString("Path", "path", "file_path", "TargetFile", "AbsolutePath")
		shortPath := ShortToolPath(fullPath)
		purpose := explicitPurpose
		if purpose == "" {
			purpose = "Write file"
		}
		summary := explicitPurpose
		if summary == "" {
			if shortPath != "" {
				summary = "Write " + shortPath
			} else {
				summary = purpose
			}
		}
		detail := shortPath
		if detail == "" {
			detail = purpose
		}
		return ToolPreview{
			Purpose:    purpose,
			Summary:    summary,
			Command:    shortPath,
			Detail:     detail,
			TargetPath: fullPath,
		}

	case "edit_file", "edit", "multi_edit", "replace_file_content", "multi_replace_file_content", "apply_patch":
		fullPath := firstString("Path", "path", "file_path", "TargetFile", "AbsolutePath")
		shortPath := ShortToolPath(fullPath)
		purpose := explicitPurpose
		if purpose == "" {
			purpose = "Edit file"
		}
		summary := explicitPurpose
		if summary == "" {
			if shortPath != "" {
				summary = "Edit " + shortPath
			} else {
				summary = purpose
			}
		}
		detail := shortPath
		if detail == "" {
			detail = purpose
		}
		return ToolPreview{
			Purpose:    purpose,
			Summary:    summary,
			Command:    shortPath,
			Detail:     detail,
			TargetPath: fullPath,
		}

	case "search_web", "websearch", "web_search":
		q := TruncateSanitizedPreview(firstString("query", "Query", "q"), MaxToolCommandRunes)
		dom := strings.TrimSpace(firstString("domain", "Domain"))
		cmd := q
		if dom != "" && cmd != "" {
			cmd = TruncateSanitizedPreview(cmd+" ("+dom+")", MaxToolCommandRunes)
		} else if dom != "" {
			cmd = dom
		}
		purpose := explicitPurpose
		if purpose == "" {
			purpose = "Search web"
		}
		summary := explicitPurpose
		if summary == "" {
			summary = cmd
		}
		return ToolPreview{
			Purpose: purpose,
			Summary: summary,
			Command: cmd,
			Detail:  cmd,
		}

	case "grep", "grep_search", "ripgrep":
		pat := TruncateSanitizedPreview(firstString("pattern", "Pattern", "query", "Query"), MaxToolCommandRunes)
		fullPath := firstString("path", "Path", "SearchPath", "directory")
		shortPath := ShortToolPath(fullPath)
		cmd := pat
		if pat != "" && shortPath != "" {
			cmd = TruncateSanitizedPreview(pat+" · "+shortPath, MaxToolCommandRunes)
		} else if cmd == "" {
			cmd = shortPath
		}
		purpose := explicitPurpose
		if purpose == "" {
			purpose = "Search content"
		}
		summary := explicitPurpose
		if summary == "" {
			summary = cmd
		}
		return ToolPreview{
			Purpose:    purpose,
			Summary:    summary,
			Command:    cmd,
			Detail:     cmd,
			TargetPath: fullPath,
		}

	case "glob", "find_by_name", "list_dir", "ls":
		pat := TruncateSanitizedPreview(firstString("pattern", "Pattern", "glob"), MaxToolCommandRunes)
		fullPath := firstString("path", "Path", "SearchDirectory", "DirectoryPath", "directory")
		shortPath := ShortToolPath(fullPath)
		cmd := pat
		if pat != "" && shortPath != "" {
			cmd = TruncateSanitizedPreview(pat+" · "+shortPath, MaxToolCommandRunes)
		} else if cmd == "" {
			cmd = shortPath
		}
		purpose := explicitPurpose
		if purpose == "" {
			if lname == "list_dir" || lname == "ls" {
				purpose = "List directory"
			} else {
				purpose = "Find files"
			}
		}
		summary := explicitPurpose
		if summary == "" {
			summary = cmd
		}
		return ToolPreview{
			Purpose:    purpose,
			Summary:    summary,
			Command:    cmd,
			Detail:     cmd,
			TargetPath: fullPath,
		}

	case "webfetch", "web_fetch", "read_url_content":
		u := TruncateSanitizedPreview(firstString("url", "Url", "uri"), MaxToolCommandRunes)
		purpose := explicitPurpose
		if purpose == "" {
			purpose = "Fetch URL"
		}
		summary := explicitPurpose
		if summary == "" {
			summary = u
		}
		return ToolPreview{
			Purpose: purpose,
			Summary: summary,
			Command: u,
			Detail:  u,
		}

	case "invoke_subagent":
		role := strings.TrimSpace(firstString("Role", "role"))
		tname := strings.TrimSpace(firstString("TypeName", "type_name", "type"))
		prompt := TruncateSanitizedPreview(firstString("Prompt", "prompt"), MaxToolCommandRunes)
		label := role
		if role != "" && tname != "" && !strings.EqualFold(role, tname) {
			label = fmt.Sprintf("%s (%s)", role, tname)
		} else if label == "" {
			label = tname
		}
		purpose := TruncateSanitizedPreview(label, MaxToolPurposeRunes)
		if purpose == "" {
			purpose = "Invoke subagent"
		}
		cmd := prompt
		if cmd == "" && tname != "" && !strings.EqualFold(tname, purpose) {
			cmd = tname
		}
		detail := TruncateSanitizedPreview(label, MaxToolCommandRunes)
		if detail == "" {
			detail = cmd
		}
		return ToolPreview{
			Purpose: purpose,
			Summary: detail,
			Command: cmd,
			Detail:  detail,
		}

	case "agent", "task", "spawn_agent", "subagent", "delegate":
		desc := strings.TrimSpace(firstString("description", "role", "name"))
		stype := strings.TrimSpace(firstString("subagent_type", "agent_type", "type"))
		prompt := TruncateSanitizedPreview(firstString("prompt", "message"), MaxToolCommandRunes)
		label := desc
		if label == "" {
			label = stype
		}
		if label == "" {
			label = prompt
		}
		purpose := TruncateSanitizedPreview(label, MaxToolPurposeRunes)
		if purpose == "" {
			purpose = "Run subagent"
		}
		cmd := stype
		if cmd == "" || strings.EqualFold(cmd, purpose) {
			if prompt != "" && prompt != purpose {
				cmd = prompt
			} else {
				cmd = ""
			}
		}
		detail := TruncateSanitizedPreview(label, MaxToolCommandRunes)
		return ToolPreview{
			Purpose: purpose,
			Summary: detail,
			Command: cmd,
			Detail:  detail,
		}

	case "swarm":
		act := strings.TrimSpace(firstString("action"))
		nm := strings.TrimSpace(firstString("name", "title"))
		brief := TruncateSanitizedPreview(firstString("brief"), MaxToolCommandRunes)
		purpose := "Swarm"
		if act != "" {
			purpose = "Swarm " + act
		}
		cmd := strings.TrimSpace(nm)
		if brief != "" && cmd != "" {
			cmd = TruncateSanitizedPreview(cmd+" — "+brief, MaxToolCommandRunes)
		} else if cmd == "" {
			cmd = brief
		}
		detail := TruncateSanitizedPreview(strings.TrimSpace(act+" "+nm), MaxToolCommandRunes)
		return ToolPreview{
			Purpose: purpose,
			Summary: purpose,
			Command: cmd,
			Detail:  detail,
		}

	case "todowrite", "update_steps", "update_plan":
		purpose := "Update steps"
		if lname == "update_plan" {
			purpose = "Update plan"
		}
		items := firstNonEmpty("todos", "steps", "plan")
		if s, ok := items.(string); ok {
			items = unwrapAgyArg(s)
		}
		detail := ""
		cmd := ""
		if sl, ok := items.([]any); ok {
			detail = fmt.Sprintf("%d steps", len(sl))
			activeTitle := ""
			for _, it := range sl {
				if m, ok := it.(map[string]any); ok {
					st := normalizeStepStatus(m["status"])
					if st == "in_progress" {
						t := strings.TrimSpace(strVal(m["title"]))
						if t == "" {
							t = strings.TrimSpace(strVal(m["content"]))
						}
						if t == "" {
							t = strings.TrimSpace(strVal(m["step"]))
						}
						if t != "" {
							activeTitle = TruncateSanitizedPreview(t, 80)
							break
						}
					}
				}
			}
			if activeTitle != "" {
				cmd = TruncateSanitizedPreview(detail+" · "+activeTitle, MaxToolCommandRunes)
			} else {
				cmd = detail
			}
		}
		return ToolPreview{
			Purpose: purpose,
			Summary: purpose,
			Command: cmd,
			Detail:  detail,
		}

	case "taskcreate", "taskupdate":
		purpose := "Update task"
		if lname == "taskcreate" {
			purpose = "Create task"
		}
		cmd := TruncateSanitizedPreview(firstString("subject", "description", "status"), MaxToolCommandRunes)
		return ToolPreview{
			Purpose: purpose,
			Summary: purpose,
			Command: cmd,
			Detail:  cmd,
		}

	case "schedule":
		prompt := TruncateSanitizedPreview(firstString("Prompt", "prompt"), MaxToolCommandRunes)
		purpose := explicitPurpose
		if purpose == "" {
			if dur := firstString("DurationSeconds"); dur != "" && dur != "0" {
				purpose = "Timer " + dur + "s"
			} else if cron := firstString("CronExpression"); cron != "" {
				purpose = "Cron " + cron
			} else {
				purpose = "Schedule task"
			}
		}
		return ToolPreview{
			Purpose: purpose,
			Summary: purpose,
			Command: prompt,
			Detail:  prompt,
		}

	case "run_workflow":
		desc := TruncateSanitizedPreview(firstString("Description", "description"), MaxToolPurposeRunes)
		sp := firstString("ScriptPath", "script_path")
		shortSP := ShortToolPath(sp)
		purpose := desc
		if purpose == "" {
			purpose = "Run workflow"
		}
		return ToolPreview{
			Purpose:    purpose,
			Summary:    purpose,
			Command:    shortSP,
			Detail:     shortSP,
			TargetPath: sp,
		}

	case "manage_task", "manage_subagents", "taskstop", "killshell":
		act := strings.TrimSpace(firstString("Action", "action"))
		tid := strings.TrimSpace(firstString("TaskId", "task_id", "shell_id"))
		purpose := "Manage task"
		if act != "" {
			purpose = strings.ToUpper(act[:1]) + strings.ToLower(act[1:]) + " task"
		}
		return ToolPreview{
			Purpose: purpose,
			Summary: purpose,
			Command: tid,
			Detail:  tid,
		}

	case "send_message":
		rec := strings.TrimSpace(firstString("Recipient", "recipient", "to"))
		msg := TruncateSanitizedPreview(firstString("Message", "message"), MaxToolCommandRunes)
		cmd := rec
		if rec != "" && msg != "" {
			cmd = TruncateSanitizedPreview(rec+": "+msg, MaxToolCommandRunes)
		} else if cmd == "" {
			cmd = msg
		}
		return ToolPreview{
			Purpose: "Send message",
			Summary: "Send message",
			Command: cmd,
			Detail:  cmd,
		}

	case "ask_question":
		purpose := "Ask user"
		cmd := ""
		if qs, ok := unwrapped["questions"].([]any); ok && len(qs) > 0 {
			if qm, ok := qs[0].(map[string]any); ok {
				cmd = TruncateSanitizedPreview(strVal(qm["question"]), MaxToolCommandRunes)
			}
		}
		return ToolPreview{
			Purpose: purpose,
			Summary: purpose,
			Command: cmd,
			Detail:  cmd,
		}
	}

	// Generic / MCP / custom tool fallback: deterministic priority keys then sorted keys.
	purpose := explicitPurpose
	if purpose == "" {
		purpose = TruncateSanitizedPreview(firstString("summary", "title"), MaxToolPurposeRunes)
	}
	cmd := TruncateSanitizedPreview(
		stringifyCommandArg(firstNonEmpty("CommandLine", "command", "cmd", "query", "pattern", "url", "Path", "file_path", "path", "prompt", "message")),
		MaxToolCommandRunes,
	)
	if cmd == "" {
		keys := make([]string, 0, len(unwrapped))
		for k := range unwrapped {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if s, ok := unwrapped[k].(string); ok && strings.TrimSpace(s) != "" {
				cand := TruncateSanitizedPreview(s, MaxToolCommandRunes)
				if cand != "" && cand != purpose {
					cmd = cand
					break
				}
			}
		}
	}
	summary := purpose
	if summary == "" {
		summary = cmd
	}
	detail := cmd
	if detail == "" {
		detail = purpose
	}
	return ToolPreview{
		Purpose: purpose,
		Summary: summary,
		Command: cmd,
		Detail:  detail,
	}
}
