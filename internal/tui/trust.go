package tui

import (
	"os"
	"path/filepath"
	"strings"
)

// TrustClassifyOptions configures workspace trust dialog classification.
type TrustClassifyOptions struct {
	SessionName            string
	RegisteredDir          string
	StateHome              string
	RawStatus              string
	IsSecretary            bool
	SimulatedTrustScenario bool
}

func stripBoxSideBorders(line string) string {
	s := strings.TrimSpace(line)
	for len(s) > 0 {
		r := []rune(s)
		if r[0] == '│' || r[0] == '┃' || r[0] == '|' {
			s = strings.TrimSpace(string(r[1:]))
		} else {
			break
		}
	}
	for len(s) > 0 {
		r := []rune(s)
		last := r[len(r)-1]
		if last == '│' || last == '┃' || last == '|' {
			s = strings.TrimSpace(string(r[:len(r)-1]))
		} else {
			break
		}
	}
	return s
}

func cleanCandidatePath(raw string) string {
	cand := strings.Trim(strings.TrimSpace(stripBoxSideBorders(raw)), "\"'`")
	if cand == "" {
		return ""
	}
	if !hasAnySuffix(cand, "...", "…") {
		cand = strings.TrimRight(cand, "?,")
	}
	if !(cand == "~" || hasAnyPrefix(cand, "~/", "/") || winPathRe.MatchString(cand)) {
		return ""
	}
	if shellMetaRe.MatchString(cand) {
		return ""
	}
	if !hasAnySuffix(cand, "...", "…") && proseEndingSentenceRe.MatchString(cand) {
		return ""
	}
	return cand
}

// ExtractWorkspaceTrustPath extracts the target workspace path from a workspace-trust modal dialog.
func ExtractWorkspaceTrustPath(lines []string) string {
	nonEmpty := make([]string, 0, len(lines))
	for _, l := range lines {
		c := stripBoxSideBorders(l)
		if c != "" {
			nonEmpty = append(nonEmpty, c)
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}

	// 1. Explicit `Accessing workspace:` line
	for idx, line := range nonEmpty {
		m := accessingWorkspaceLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if same := cleanCandidatePath(m[1]); same != "" {
			return same
		}
		if idx+1 < len(nonEmpty) {
			if next := cleanCandidatePath(nonEmpty[idx+1]); next != "" {
				return next
			}
		}
	}

	// 2. Inline `Trust this folder: /path`
	for _, line := range nonEmpty {
		if m := inlineTrustPathRe.FindStringSubmatch(line); m != nil {
			if cand := cleanCandidatePath(m[1]); cand != "" {
				return cand
			}
		}
	}

	// 3. Standalone filesystem path line
	for _, line := range nonEmpty {
		if accessingWorkspaceLineRe.MatchString(line) {
			continue
		}
		if cand := cleanCandidatePath(line); cand != "" {
			return cand
		}
	}
	return ""
}

// IsWorkspaceTrustDialog returns true when dialog is a workspace/folder trust prompt.
func IsWorkspaceTrustDialog(dialog *PromptDialog) bool {
	if dialog == nil {
		return false
	}
	kind := strings.ToLower(strings.TrimSpace(dialog.Kind))
	if kind != "trust" && kind != "" {
		return false
	}
	var optLabels []string
	for _, o := range dialog.Options {
		optLabels = append(optLabels, o.Label)
	}
	optJoined := strings.Join(optLabels, " ")
	combined := dialog.Title + "\n" + dialog.CommandOrDetail
	if hooksReviewRe.MatchString(combined) || hooksReviewRe.MatchString(optJoined) {
		return false
	}
	if permissionDialogRe.MatchString(combined) || permissionDialogRe.MatchString(optJoined) {
		return false
	}
	if dialog.WorkspaceTrust {
		return true
	}
	if workspaceTrustRe.MatchString(combined) {
		return true
	}
	if kind == "trust" && doYouTrustRe.MatchString(combined) && workspaceTrustOptRe.MatchString(optJoined) {
		return true
	}
	return false
}

func hasParentTraversal(pathStr string) bool {
	for _, part := range strings.FieldsFunc(pathStr, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return false
}

func expandUser(pathStr string) string {
	s := strings.TrimSpace(pathStr)
	if s == "~" || strings.HasPrefix(s, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if s == "~" {
				return home
			}
			return filepath.Join(home, s[2:])
		}
	}
	return s
}

// canonicalLocalPath mirrors Python's os.path.normpath(os.path.realpath(os.path.expanduser(p))),
// resolving symlinks on the longest existing ancestor prefix even if the target does not exist yet.
func canonicalLocalPath(pathStr string) string {
	expanded := expandUser(pathStr)
	cleaned := filepath.Clean(expanded)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	// Resolve deepest existing ancestor to match Python os.path.realpath behavior on non-existent leaf paths.
	cur := cleaned
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
	return cleaned
}

func trimTrailingSlashOrRoot(p string) string {
	res := strings.TrimRight(p, "/")
	if res == "" {
		return "/"
	}
	return res
}

func isBareRootOrHome(pathStr string) bool {
	norm := trimTrailingSlashOrRoot(filepath.Clean(pathStr))
	if norm == "/" || norm == "~" || norm == "/root" {
		return true
	}
	if bareHomeRe.MatchString(norm) {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		homeNorm := trimTrailingSlashOrRoot(filepath.Clean(home))
		homeReal := trimTrailingSlashOrRoot(canonicalLocalPath(homeNorm))
		if norm == homeNorm || norm == homeReal {
			return true
		}
	}
	return false
}

func homeRelativeSuffix(pathStr string) (string, bool) {
	s := strings.TrimSpace(pathStr)
	if s == "" || hasParentTraversal(s) {
		return "", false
	}
	if s == "~" || strings.HasPrefix(s, "~/") {
		realHome := strings.TrimRight(canonicalLocalPath("~"), "/")
		realPath := canonicalLocalPath(s)
		if realPath == realHome {
			return "", true
		}
		if strings.HasPrefix(realPath, realHome+"/") {
			return strings.Trim(realPath[len(realHome)+1:], "/"), true
		}
		return "", false
	}
	norm := filepath.Clean(s)
	if m := userHomePrefixRe.FindString(norm); m != "" {
		prefix := strings.TrimRight(m, "/")
		realPrefix := strings.TrimRight(canonicalLocalPath(prefix), "/")
		realPath := canonicalLocalPath(norm)
		if realPath == realPrefix {
			return "", true
		}
		if strings.HasPrefix(realPath, realPrefix+"/") {
			return strings.Trim(realPath[len(realPrefix)+1:], "/"), true
		}
		return "", false
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		realHome := strings.TrimRight(canonicalLocalPath(home), "/")
		realPath := canonicalLocalPath(norm)
		if realPath == realHome {
			return "", true
		}
		if strings.HasPrefix(realPath, realHome+"/") {
			return strings.Trim(realPath[len(realHome)+1:], "/"), true
		}
	}
	return "", false
}

func truncatedMatchesTarget(truncPrefix, targetClean string, allowSubdir bool) bool {
	if truncPrefix == "" || targetClean == "" {
		return false
	}
	if allowSubdir && !isBareRootOrHome(targetClean) {
		prefixWithSlash := strings.TrimRight(targetClean, "/") + "/"
		if strings.HasPrefix(truncPrefix, prefixWithSlash) {
			return true
		}
	}
	if len(targetClean) <= len(truncPrefix) || !strings.HasPrefix(targetClean, truncPrefix) {
		return false
	}
	parent := filepath.Dir(targetClean)
	if parent == "" || parent == "/" || parent == "." {
		return false
	}
	parentPrefix := strings.TrimRight(parent, "/") + "/"
	if !strings.HasPrefix(truncPrefix, parentPrefix) {
		return false
	}
	matchedBase := truncPrefix[len(parentPrefix):]
	return len([]rune(matchedBase)) >= 4
}

func pathMatchesTargetDir(candPath, targetDir string, allowSubdir bool) bool {
	rawCand := strings.TrimSpace(candPath)
	rawTarget := strings.TrimSpace(targetDir)
	if rawCand == "" || rawTarget == "" {
		return false
	}
	if hasParentTraversal(rawCand) || hasParentTraversal(rawTarget) {
		return false
	}

	isTruncated := hasAnySuffix(rawCand, "...", "…")
	truncPrefix := ""
	if strings.HasSuffix(rawCand, "...") {
		truncPrefix = rawCand[:len(rawCand)-3]
	} else if strings.HasSuffix(rawCand, "…") {
		truncPrefix = strings.TrimSuffix(rawCand, "…")
	}

	realTarget := trimTrailingSlashOrRoot(canonicalLocalPath(rawTarget))

	if isTruncated {
		if truncPrefix == "" || hasParentTraversal(truncPrefix) {
			return false
		}
		hadTrailingSlash := strings.HasSuffix(truncPrefix, "/")
		realTrunc := canonicalLocalPath(truncPrefix)
		if hadTrailingSlash && !strings.HasSuffix(realTrunc, "/") {
			realTrunc += "/"
		}
		if truncatedMatchesTarget(realTrunc, realTarget, allowSubdir) {
			return true
		}
		if strings.HasPrefix(rawCand, "~/") || strings.HasPrefix(rawTarget, "~/") {
			candRel, ok1 := homeRelativeSuffix(truncPrefix)
			tgtRel, ok2 := homeRelativeSuffix(rawTarget)
			if ok1 && ok2 && tgtRel != "" {
				candRelCheck := candRel
				if hadTrailingSlash && !strings.HasSuffix(candRelCheck, "/") {
					candRelCheck += "/"
				}
				if truncatedMatchesTarget("/~/"+candRelCheck, "/~/"+tgtRel, allowSubdir) {
					return true
				}
			}
		}
		return false
	}

	realCand := trimTrailingSlashOrRoot(canonicalLocalPath(rawCand))
	if realCand == realTarget {
		return true
	}
	if allowSubdir && !isBareRootOrHome(realTarget) {
		if strings.HasPrefix(realCand, realTarget+"/") {
			return true
		}
	}

	if rawCand == "~" || strings.HasPrefix(rawCand, "~/") || rawTarget == "~" || strings.HasPrefix(rawTarget, "~/") {
		cRel, ok1 := homeRelativeSuffix(rawCand)
		tRel, ok2 := homeRelativeSuffix(rawTarget)
		if ok1 && ok2 {
			if cRel == tRel {
				return true
			}
			if allowSubdir && tRel != "" && strings.HasPrefix(cRel, tRel+"/") {
				return true
			}
		}
	}
	return false
}

// IsOwnWorkspacePath returns true iff trustPath belongs to the session's own registered or standard work dir.
func IsOwnWorkspacePath(trustPath string, opts TrustClassifyOptions) bool {
	raw := cleanCandidatePath(trustPath)
	if raw == "" || hasParentTraversal(raw) {
		return false
	}
	sname := strings.TrimSpace(opts.SessionName)
	sec := opts.IsSecretary || sname == "secretary"
	regDir := strings.TrimSpace(opts.RegisteredDir)
	stateHome := strings.TrimSpace(opts.StateHome)

	if sec {
		if regDir != "" && pathMatchesTargetDir(raw, regDir, !isBareRootOrHome(regDir)) {
			return true
		}
		if stateHome != "" && pathMatchesTargetDir(raw, stateHome, !isBareRootOrHome(stateHome)) {
			return true
		}
		if !hasAnySuffix(raw, "...", "…") {
			realRaw := trimTrailingSlashOrRoot(canonicalLocalPath(raw))
			allowedHomes := map[string]bool{
				trimTrailingSlashOrRoot(canonicalLocalPath("~")): true,
			}
			if stateHome != "" {
				realSt := trimTrailingSlashOrRoot(canonicalLocalPath(stateHome))
				base := filepath.Base(realSt)
				if base == ".curia" || base == ".agentsec" || base == ".claudesec" {
					stParent := trimTrailingSlashOrRoot(filepath.Dir(realSt))
					if stParent != "/" {
						allowedHomes[stParent] = true
					}
				}
			}
			if realRaw != "/" && allowedHomes[realRaw] {
				return true
			}
		}
		return false
	}

	if regDir != "" && pathMatchesTargetDir(raw, regDir, !isBareRootOrHome(regDir)) {
		return true
	}
	if sname == "" {
		return false
	}

	candidateWorkDirs := make([]string, 0, 4)
	if stateHome != "" {
		candidateWorkDirs = append(candidateWorkDirs, filepath.Join(stateHome, "work", sname))
	}
	candidateWorkDirs = append(candidateWorkDirs,
		"~/.curia/work/"+sname,
		"~/.agentsec/work/"+sname,
		"~/.claudesec/work/"+sname,
	)
	for _, wdir := range candidateWorkDirs {
		if pathMatchesTargetDir(raw, wdir, true) {
			return true
		}
	}

	isTruncated := hasAnySuffix(raw, "...", "…")
	if isTruncated {
		truncPrefix := strings.TrimSuffix(raw, "...")
		if strings.HasSuffix(raw, "…") {
			truncPrefix = strings.TrimSuffix(raw, "…")
		}
		if !hasParentTraversal(truncPrefix) {
			hadTrailingSlash := strings.HasSuffix(truncPrefix, "/")
			if idx := curiaWorkDirRe.FindStringSubmatchIndex(truncPrefix); idx != nil {
				wpart := truncPrefix[idx[2]:idx[3]]
				hasSub := idx[4] >= 0
				workBase := truncPrefix[:idx[2]] + sname
				realWorkBase := trimTrailingSlashOrRoot(canonicalLocalPath(workBase))
				realTrunc := canonicalLocalPath(truncPrefix)
				if hadTrailingSlash && !strings.HasSuffix(realTrunc, "/") {
					realTrunc += "/"
				}
				if hasSub {
					if wpart == sname && strings.HasPrefix(realTrunc, realWorkBase+"/") {
						return true
					}
				} else {
					if len([]rune(sname)) > len([]rune(wpart)) && len([]rune(wpart)) >= 4 &&
						strings.HasPrefix(sname, wpart) &&
						strings.HasPrefix(realWorkBase, realTrunc) {
						return true
					}
				}
			}
		}
	} else {
		normRaw := filepath.Clean(raw)
		if idx := curiaWorkDirRe.FindStringSubmatchIndex(normRaw); idx != nil {
			wpart := normRaw[idx[2]:idx[3]]
			if wpart == sname {
				workBase := normRaw[:idx[2]] + sname
				realWorkBase := trimTrailingSlashOrRoot(canonicalLocalPath(workBase))
				realRaw := trimTrailingSlashOrRoot(canonicalLocalPath(normRaw))
				if realRaw == realWorkBase || strings.HasPrefix(realRaw, realWorkBase+"/") {
					return true
				}
			}
		}
	}
	return false
}

// ClassifyWorkspaceTrustDialog enriches a projected prompt dialog with workspace_trust, trust_path, and auto_handled.
func ClassifyWorkspaceTrustDialog(dialog *PromptDialog, opts TrustClassifyOptions) *PromptDialog {
	if dialog == nil {
		return nil
	}
	out := dialog.clone()
	if !IsWorkspaceTrustDialog(out) {
		return out
	}
	out.WorkspaceTrust = true
	trustPath := strings.TrimSpace(out.TrustPath)
	if trustPath == "" {
		trustPath = ExtractWorkspaceTrustPath(splitLines(out.CommandOrDetail + "\n" + out.Title))
		if trustPath != "" {
			out.TrustPath = trustPath
		}
	}
	if opts.SimulatedTrustScenario {
		return out
	}
	if trustPath != "" {
		if IsOwnWorkspacePath(trustPath, opts) {
			out.AutoHandled = true
		}
	} else if strings.ToLower(strings.TrimSpace(opts.RawStatus)) == "starting" {
		out.AutoHandled = true
	}
	return out
}
