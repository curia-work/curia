package gitsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const defaultGitTimeout = 60 * time.Second

// Manager orchestrates private Git synchronization inside a `$CURIA_HOME` directory.
type Manager struct {
	Home       string
	NowFn      func() time.Time
	HostnameFn func() (string, error)
	Timeout    time.Duration
}

// NewManager creates a Manager rooted at home.
func NewManager(home string) *Manager {
	return &Manager{
		Home:       home,
		NowFn:      time.Now,
		HostnameFn: os.Hostname,
		Timeout:    defaultGitTimeout,
	}
}

func (m *Manager) now() time.Time {
	if m.NowFn != nil {
		return m.NowFn()
	}
	return time.Now()
}

func (m *Manager) hostname() string {
	if m.HostnameFn != nil {
		if h, err := m.HostnameFn(); err == nil && strings.TrimSpace(h) != "" {
			return strings.TrimSpace(h)
		}
	}
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return strings.TrimSpace(h)
	}
	return "unknown-host"
}

func (m *Manager) timeout() time.Duration {
	if m.Timeout > 0 {
		return m.Timeout
	}
	return defaultGitTimeout
}

// ---------- Structured Errors ----------

// NotInitializedError indicates `$CURIA_HOME` has not been configured with `curia sync init`.
type NotInitializedError struct {
	Home string
}

func (e *NotInitializedError) Error() string {
	return fmt.Sprintf("curia sync is not initialized in %s (run `curia sync init <remote-url>` first)", e.Home)
}

// ForbiddenTrackedError indicates forbidden/non-whitelist or symlink paths are tracked, staged, or present.
type ForbiddenTrackedError struct {
	Home   string
	Paths  []string
	Reason string
}

func (e *ForbiddenTrackedError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("refusing to sync %s: %s", e.Reason, strings.Join(e.Paths, ", "))
	}
	return fmt.Sprintf("refusing to sync forbidden/non-whitelist tracked paths: %s", strings.Join(e.Paths, ", "))
}

// SecretScanError indicates potential secrets were detected in files about to be pushed.
type SecretScanError struct {
	Findings []SecretFinding
}

func (e *SecretScanError) Error() string {
	var commits []string
	seen := map[string]bool{}
	for _, f := range e.Findings {
		if f.Commit != "" && !seen[f.Commit] {
			seen[f.Commit] = true
			commits = append(commits, f.Commit)
		}
	}
	if len(commits) > 0 {
		return fmt.Sprintf("pre-push secret guard blocked push: %d sensitive pattern(s) detected (in commit(s): %s)", len(e.Findings), strings.Join(commits, ", "))
	}
	return fmt.Sprintf("pre-push secret guard blocked commit: %d sensitive pattern(s) detected", len(e.Findings))
}

// OversizedFileError indicates one or more staged files exceed MaxSyncedFileBytes.
type OversizedFileError struct {
	Files []OversizedFile
}

// OversizedFile records a single file exceeding the size guard.
type OversizedFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

func (e *OversizedFileError) Error() string {
	parts := make([]string, len(e.Files))
	for i, f := range e.Files {
		parts[i] = fmt.Sprintf("%s (%d bytes)", f.Path, f.Size)
	}
	return fmt.Sprintf("file(s) exceed %d-byte sync limit: %s", MaxSyncedFileBytes, strings.Join(parts, ", "))
}

// NonFastForwardError indicates `git push` was rejected because the remote has newer commits.
type NonFastForwardError struct {
	Branch    string
	RemoteURL string
	Detail    string
}

func (e *NonFastForwardError) Error() string {
	return fmt.Sprintf("remote branch %q has newer commits (non-fast-forward); run `curia sync pull` first, then retry `curia sync push`", e.Branch)
}

// ConflictError indicates a pull/rebase/merge hit merge conflicts that require user resolution.
type ConflictError struct {
	Home   string
	Branch string
	Mode   string // "rebase", "merge", "autostash", or "untracked"
	Files  []string
	Detail string
}

func (e *ConflictError) Error() string {
	if len(e.Files) > 0 {
		return fmt.Sprintf("sync conflict (%s) in %d file(s): %s", e.Mode, len(e.Files), strings.Join(e.Files, ", "))
	}
	return fmt.Sprintf("sync conflict (%s): %s", e.Mode, strings.TrimSpace(e.Detail))
}

// ---------- Options & Result Types ----------

// InitOptions configures `curia sync init`.
type InitOptions struct {
	RemoteURL string
	Branch    string
}

// InitResult summarizes `curia sync init`.
type InitResult struct {
	Home             string `json:"home"`
	RemoteURL        string `json:"remote_url"`
	Branch           string `json:"branch"`
	CreatedRepo      bool   `json:"created_repo"`
	UpdatedRemote    bool   `json:"updated_remote"`
	UpdatedGitignore bool   `json:"updated_gitignore"`
	HasLocalCommits  bool   `json:"has_local_commits"`
	RemoteReachable  bool   `json:"remote_reachable"`
	RemoteHasCommits bool   `json:"remote_has_commits"`
	NeedsPull        bool   `json:"needs_pull"`
	RemoteWarning    string `json:"remote_warning,omitempty"`
}

// FileChange describes one pending local change in the sync repository.
type FileChange struct {
	Status string `json:"status"` // "A", "M", "D", "R", "?"
	Path   string `json:"path"`
}

// FileOverview summarizes one whitelisted file present on disk.
type FileOverview struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// StatusResult summarizes `curia sync status`.
type StatusResult struct {
	Home             string         `json:"home"`
	Initialized      bool           `json:"initialized"`
	RemoteURL        string         `json:"remote_url,omitempty"`
	Branch           string         `json:"branch,omitempty"`
	HasLocalCommits  bool           `json:"has_local_commits"`
	HasRemoteBranch  bool           `json:"has_remote_branch"`
	Ahead            int            `json:"ahead"`
	Behind           int            `json:"behind"`
	InConflict       bool           `json:"in_conflict"`
	ConflictMode     string         `json:"conflict_mode,omitempty"`
	ConflictFiles    []string       `json:"conflict_files,omitempty"`
	PendingChanges   []FileChange   `json:"pending_changes,omitempty"`
	ForbiddenTracked []string       `json:"forbidden_tracked,omitempty"`
	WhitelistFiles   []FileOverview `json:"whitelist_files,omitempty"`
	HandbookPresent  bool           `json:"handbook_present"`
	MemoryFileCount  int            `json:"memory_file_count"`
}

// PushOptions configures `curia sync push`.
type PushOptions struct {
	Message string
	DryRun  bool
	Force   bool
}

// PushResult summarizes `curia sync push`.
type PushResult struct {
	Branch           string          `json:"branch"`
	RemoteURL        string          `json:"remote_url"`
	DryRun           bool            `json:"dry_run"`
	UpToDate         bool            `json:"up_to_date"`
	Committed        bool            `json:"committed"`
	Pushed           bool            `json:"pushed"`
	CommitHash       string          `json:"commit_hash,omitempty"`
	CommitMessage    string          `json:"commit_message,omitempty"`
	ChangedFiles     []FileChange    `json:"changed_files,omitempty"`
	AheadCommits     int             `json:"ahead_commits,omitempty"`
	BypassedFindings []SecretFinding `json:"bypassed_findings,omitempty"`
	BypassedSizes    []OversizedFile `json:"bypassed_sizes,omitempty"`
}

// PullOptions configures `curia sync pull`.
type PullOptions struct {
	Rebase *bool
}

// PullResult summarizes `curia sync pull`.
type PullResult struct {
	Branch      string `json:"branch"`
	RemoteURL   string `json:"remote_url"`
	RemoteEmpty bool   `json:"remote_empty"`
	UpToDate    bool   `json:"up_to_date"`
	Updated     bool   `json:"updated"`
	InitialJoin bool   `json:"initial_join"`
	BeforeHash  string `json:"before_hash,omitempty"`
	AfterHash   string `json:"after_hash,omitempty"`
}

// SyncOptions configures bidirectional `curia sync`.
type SyncOptions struct {
	Message string
	DryRun  bool
	Force   bool
	Rebase  *bool
}

// SyncResult summarizes bidirectional `curia sync`.
type SyncResult struct {
	Pull *PullResult `json:"pull,omitempty"`
	Push *PushResult `json:"push,omitempty"`
}

// ---------- Git Command Runner ----------

type gitOutput struct {
	stdout string
	stderr string
	code   int
}

func sanitizedGitEnv() []string {
	blocked := map[string]bool{
		"GIT_DIR":                          true,
		"GIT_WORK_TREE":                    true,
		"GIT_INDEX_FILE":                   true,
		"GIT_COMMON_DIR":                   true,
		"GIT_OBJECT_DIRECTORY":             true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_PREFIX":                       true,
		"GIT_TERMINAL_PROMPT":              true,
	}
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if ok && blocked[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	return env
}

func (m *Manager) runGit(ctx context.Context, args ...string) (gitOutput, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return gitOutput{code: 127}, fmt.Errorf("git not found on PATH: %w", err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, m.timeout())
	defer cancel()

	cmd := exec.CommandContext(cctx, "git", args...)
	cmd.Dir = m.Home
	cmd.Env = sanitizedGitEnv()

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	out := gitOutput{
		stdout: stdout.String(),
		stderr: stderr.String(),
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			out.code = ee.ExitCode()
		} else {
			out.code = 1
		}
		return out, err
	}
	return out, nil
}

func (m *Manager) runGitBytes(ctx context.Context, args ...string) ([]byte, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, fmt.Errorf("git not found on PATH: %w", err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, m.timeout())
	defer cancel()

	cmd := exec.CommandContext(cctx, "git", args...)
	cmd.Dir = m.Home
	cmd.Env = sanitizedGitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func (m *Manager) hasGitDir() bool {
	_, err := os.Stat(filepath.Join(m.Home, ".git"))
	return err == nil
}

func (m *Manager) originURL(ctx context.Context) (string, bool) {
	if !m.hasGitDir() {
		return "", false
	}
	out, err := m.runGit(ctx, "remote", "get-url", "origin")
	if err != nil {
		return "", false
	}
	u := strings.TrimSpace(out.stdout)
	return u, u != ""
}

// IsInitialized reports whether `$CURIA_HOME` has a git repo with an `origin` remote.
func (m *Manager) IsInitialized(ctx context.Context) bool {
	_, ok := m.originURL(ctx)
	return ok
}

func (m *Manager) hasCommits(ctx context.Context) bool {
	_, err := m.runGit(ctx, "rev-parse", "--verify", "HEAD")
	return err == nil
}

func (m *Manager) headHash(ctx context.Context) string {
	out, err := m.runGit(ctx, "rev-parse", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out.stdout)
}

func (m *Manager) currentBranch(ctx context.Context) string {
	if out, err := m.runGit(ctx, "symbolic-ref", "--short", "HEAD"); err == nil {
		if b := strings.TrimSpace(out.stdout); b != "" {
			return b
		}
	}
	if out, err := m.runGit(ctx, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
		if b := strings.TrimSpace(out.stdout); b != "" && b != "HEAD" {
			return b
		}
	}
	return DefaultBranch
}

func (m *Manager) remoteBranchExists(ctx context.Context, branch string) bool {
	_, err := m.runGit(ctx, "rev-parse", "--verify", "refs/remotes/origin/"+branch)
	return err == nil
}

func (m *Manager) conflictState(ctx context.Context) (mode string, files []string) {
	gitDir := filepath.Join(m.Home, ".git")
	if _, err := os.Stat(filepath.Join(gitDir, "rebase-merge")); err == nil {
		mode = "rebase"
	} else if _, err := os.Stat(filepath.Join(gitDir, "rebase-apply")); err == nil {
		mode = "rebase"
	} else if _, err := os.Stat(filepath.Join(gitDir, "MERGE_HEAD")); err == nil {
		mode = "merge"
	}
	if out, err := m.runGit(ctx, "diff", "--name-only", "--diff-filter=U", "-z"); err == nil && out.stdout != "" {
		seen := map[string]bool{}
		for _, p := range strings.Split(out.stdout, "\x00") {
			if p != "" && !seen[p] {
				seen[p] = true
				files = append(files, p)
			}
		}
	}
	sort.Strings(files)
	if mode == "" && len(files) > 0 {
		mode = "autostash"
	}
	return mode, files
}

func (m *Manager) gitIdentityArgs(ctx context.Context) []string {
	var extra []string
	if out, err := m.runGit(ctx, "config", "--get", "user.name"); err != nil || strings.TrimSpace(out.stdout) == "" {
		extra = append(extra, "-c", "user.name=Curia")
	}
	if out, err := m.runGit(ctx, "config", "--get", "user.email"); err != nil || strings.TrimSpace(out.stdout) == "" {
		extra = append(extra, "-c", fmt.Sprintf("user.email=curia@%s.local", sanitizeHostForEmail(m.hostname())))
	}
	return extra
}

func sanitizeHostForEmail(host string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(host) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			b.WriteRune(r)
		}
	}
	res := strings.Trim(b.String(), ".-")
	if res == "" {
		return "curia"
	}
	return res
}

func (m *Manager) trackedFiles(ctx context.Context) ([]string, error) {
	out, err := m.runGit(ctx, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	if out.stdout == "" {
		return nil, nil
	}
	var res []string
	for _, item := range strings.Split(out.stdout, "\x00") {
		if item != "" {
			res = append(res, item)
		}
	}
	return res, nil
}

func (m *Manager) findForbiddenTracked(ctx context.Context) ([]string, error) {
	bad, _, err := m.findForbiddenTrackedDetailed(ctx)
	return bad, err
}

func (m *Manager) findForbiddenTrackedDetailed(ctx context.Context) (paths []string, hasSymlink bool, err error) {
	out, err := m.runGit(ctx, "ls-files", "-s", "-z")
	if err != nil {
		return nil, false, fmt.Errorf("inspect git index (ls-files -s): %w (%s)", err, strings.TrimSpace(out.stderr))
	}
	seen := map[string]bool{}
	for _, entry := range strings.Split(out.stdout, "\x00") {
		if entry == "" {
			continue
		}
		meta, p, ok := strings.Cut(entry, "\t")
		if !ok || p == "" {
			continue
		}
		fields := strings.Fields(meta)
		mode := ""
		if len(fields) > 0 {
			mode = fields[0]
		}
		isSym := mode == "120000"
		isNonRegular := mode != "100644" && mode != "100755"
		if isSym || isNonRegular || !IsAllowedPath(p) {
			if isSym {
				hasSymlink = true
			}
			if !seen[p] {
				seen[p] = true
				paths = append(paths, p)
			}
		}
	}
	sort.Strings(paths)
	return paths, hasSymlink, nil
}

func (m *Manager) checkTreeForSymlinks(ctx context.Context, ref string) error {
	out, err := m.runGit(ctx, "ls-tree", "-r", "-z", ref)
	if err != nil {
		return fmt.Errorf("inspect remote tree %q for symlinks: %w (%s)", ref, err, strings.TrimSpace(out.stderr))
	}
	seen := map[string]bool{}
	var symlinks []string
	for _, entry := range strings.Split(out.stdout, "\x00") {
		if entry == "" {
			continue
		}
		meta, p, ok := strings.Cut(entry, "\t")
		if !ok || p == "" {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) > 0 && fields[0] == "120000" {
			if !seen[p] {
				seen[p] = true
				symlinks = append(symlinks, p)
			}
		}
	}
	if len(symlinks) > 0 {
		sort.Strings(symlinks)
		return &ForbiddenTrackedError{
			Home:   m.Home,
			Paths:  symlinks,
			Reason: "remote symlink path(s) (mode 120000)",
		}
	}
	return nil
}

func (m *Manager) checkWhitelistSymlinks() error {
	seen := map[string]bool{}
	var symlinks []string
	recordSymlink := func(rel string) {
		norm := NormalizeRelPath(rel)
		if !seen[norm] {
			seen[norm] = true
			symlinks = append(symlinks, norm)
		}
	}

	// Check every whitelisted root path and all parent directories within $CURIA_HOME.
	for _, p := range WhitelistedRootFiles {
		parts := strings.Split(NormalizeRelPath(p), "/")
		cur := ""
		for _, seg := range parts {
			if cur == "" {
				cur = seg
			} else {
				cur = cur + "/" + seg
			}
			fi, err := os.Lstat(filepath.Join(m.Home, filepath.FromSlash(cur)))
			if err != nil {
				if os.IsNotExist(err) {
					break
				}
				return fmt.Errorf("lstat %s: %w", cur, err)
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				recordSymlink(cur)
				break
			}
		}
	}

	// Check memory/ itself and walk every entry with os.Lstat (blocking both directory and file symlinks).
	memDir := filepath.Join(m.Home, "memory")
	if fi, err := os.Lstat(memDir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			recordSymlink("memory")
		} else if fi.IsDir() {
			walkErr := filepath.WalkDir(memDir, func(p string, d fs.DirEntry, werr error) error {
				if werr != nil {
					return werr
				}
				rel, rerr := filepath.Rel(m.Home, p)
				if rerr != nil {
					return rerr
				}
				norm := NormalizeRelPath(rel)
				lfi, lerr := os.Lstat(p)
				if lerr != nil {
					return lerr
				}
				if lfi.Mode()&os.ModeSymlink != 0 {
					recordSymlink(norm)
					return nil
				}
				if lfi.IsDir() && norm != "memory" && IsHardExcluded(norm+"/placeholder.md") {
					return filepath.SkipDir
				}
				return nil
			})
			if walkErr != nil {
				return fmt.Errorf("scan memory/ for symlinks: %w", walkErr)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("lstat memory: %w", err)
	}

	if len(symlinks) > 0 {
		sort.Strings(symlinks)
		return &ForbiddenTrackedError{
			Home:   m.Home,
			Paths:  symlinks,
			Reason: "symlink path(s)",
		}
	}
	return nil
}

func (m *Manager) collectWhitelistFiles() ([]FileOverview, bool, int) {
	var files []FileOverview
	seen := map[string]bool{}
	handbookPresent := false
	memoryCount := 0

	hasSymlinkParent := func(rel string) bool {
		parts := strings.Split(NormalizeRelPath(rel), "/")
		cur := ""
		for _, seg := range parts {
			if cur == "" {
				cur = seg
			} else {
				cur = cur + "/" + seg
			}
			fi, err := os.Lstat(filepath.Join(m.Home, filepath.FromSlash(cur)))
			if err != nil || fi.Mode()&os.ModeSymlink != 0 {
				return true
			}
		}
		return false
	}

	addFile := func(rel string) {
		rel = NormalizeRelPath(rel)
		if seen[rel] || !IsAllowedPath(rel) || rel == ".gitignore" {
			return
		}
		if hasSymlinkParent(rel) {
			return
		}
		st, err := os.Lstat(filepath.Join(m.Home, filepath.FromSlash(rel)))
		if err != nil || !st.Mode().IsRegular() {
			return
		}
		seen[rel] = true
		files = append(files, FileOverview{Path: rel, Size: st.Size()})
		if rel == "handbook.md" && st.Size() > 0 {
			handbookPresent = true
		}
		if strings.HasPrefix(rel, "memory/") {
			memoryCount++
		}
	}

	for _, root := range WhitelistedRootFiles {
		if root == ".gitignore" {
			continue
		}
		addFile(root)
	}

	memDir := filepath.Join(m.Home, "memory")
	if mfi, merr := os.Lstat(memDir); merr == nil && mfi.IsDir() && mfi.Mode()&os.ModeSymlink == 0 {
		_ = filepath.WalkDir(memDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			rel, rerr := filepath.Rel(m.Home, p)
			if rerr != nil {
				return nil
			}
			norm := NormalizeRelPath(rel)
			if d.IsDir() {
				if norm != "memory" && IsHardExcluded(norm+"/placeholder.md") {
					return filepath.SkipDir
				}
				return nil
			}
			if IsAllowedPath(norm) {
				addFile(norm)
			}
			return nil
		})
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, handbookPresent, memoryCount
}

func (m *Manager) stageWhitelist(ctx context.Context) error {
	// Security: block all symlinks under whitelisted paths and memory/ before staging.
	if err := m.checkWhitelistSymlinks(); err != nil {
		return err
	}

	tracked, err := m.trackedFiles(ctx)
	if err != nil {
		return err
	}
	trackedSet := make(map[string]bool, len(tracked))
	hasTrackedMemory := false
	for _, p := range tracked {
		trackedSet[p] = true
		if strings.HasPrefix(p, "memory/") {
			hasTrackedMemory = true
		}
	}

	var pathspecs []string
	for _, p := range WhitelistedRootFiles {
		if _, serr := os.Lstat(filepath.Join(m.Home, filepath.FromSlash(p))); serr == nil || trackedSet[p] {
			pathspecs = append(pathspecs, p)
		}
	}
	if _, serr := os.Lstat(filepath.Join(m.Home, "memory")); serr == nil || hasTrackedMemory {
		pathspecs = append(pathspecs, "memory")
	}
	if len(pathspecs) == 0 {
		return nil
	}
	args := append([]string{"add", "-A", "--"}, pathspecs...)
	if out, err := m.runGit(ctx, args...); err != nil {
		return fmt.Errorf("git add whitelist failed: %s", strings.TrimSpace(firstNonEmpty(out.stderr, err.Error())))
	}
	return nil
}

func (m *Manager) unstageAll(ctx context.Context) {
	if m.hasCommits(ctx) {
		_, _ = m.runGit(ctx, "reset", "-q", "HEAD")
	} else {
		_, _ = m.runGit(ctx, "rm", "-r", "--cached", "--quiet", "--ignore-unmatch", ".")
	}
}

func (m *Manager) stagedChanges(ctx context.Context) ([]FileChange, error) {
	out, err := m.runGit(ctx, "diff", "--cached", "--name-status", "-z")
	if err != nil {
		return nil, fmt.Errorf("git diff --cached: %w (%s)", err, strings.TrimSpace(out.stderr))
	}
	if out.stdout == "" {
		return nil, nil
	}
	tokens := strings.Split(out.stdout, "\x00")
	var changes []FileChange
	for i := 0; i < len(tokens); {
		st := tokens[i]
		if st == "" {
			i++
			continue
		}
		code := st[:1]
		if code == "R" || code == "C" {
			if i+2 >= len(tokens) {
				break
			}
			changes = append(changes, FileChange{Status: code, Path: tokens[i+2]})
			i += 3
		} else {
			if i+1 >= len(tokens) {
				break
			}
			changes = append(changes, FileChange{Status: code, Path: tokens[i+1]})
			i += 2
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes, nil
}

func (m *Manager) aheadBehind(ctx context.Context, branch string) (ahead, behind int, hasRemote bool) {
	if !m.hasCommits(ctx) {
		if m.remoteBranchExists(ctx, branch) {
			if out, err := m.runGit(ctx, "rev-list", "--count", "refs/remotes/origin/"+branch); err == nil {
				n, _ := strconv.Atoi(strings.TrimSpace(out.stdout))
				return 0, n, true
			}
			return 0, 0, true
		}
		return 0, 0, false
	}
	if !m.remoteBranchExists(ctx, branch) {
		if out, err := m.runGit(ctx, "rev-list", "--count", "HEAD"); err == nil {
			n, _ := strconv.Atoi(strings.TrimSpace(out.stdout))
			return n, 0, false
		}
		return 0, 0, false
	}
	out, err := m.runGit(ctx, "rev-list", "--left-right", "--count", "refs/remotes/origin/"+branch+"...HEAD")
	if err != nil {
		return 0, 0, true
	}
	fields := strings.Fields(out.stdout)
	if len(fields) == 2 {
		behind, _ = strconv.Atoi(fields[0])
		ahead, _ = strconv.Atoi(fields[1])
	}
	return ahead, behind, true
}

// ---------- Public Operations ----------

// Init initializes (or idempotently updates) the private Git sync repo inside `$CURIA_HOME`.
func (m *Manager) Init(ctx context.Context, opts InitOptions) (*InitResult, error) {
	remoteURL := strings.TrimSpace(opts.RemoteURL)
	if err := ValidateRemoteURL(remoteURL); err != nil {
		return nil, err
	}
	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		branch = DefaultBranch
	}
	if err := ValidateBranchName(branch); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.Home, 0o700); err != nil {
		return nil, fmt.Errorf("create curia home %s: %w", m.Home, err)
	}

	res := &InitResult{
		Home:      m.Home,
		RemoteURL: remoteURL,
		Branch:    branch,
	}

	if !m.hasGitDir() {
		if _, err := m.runGit(ctx, "init", "-b", branch); err != nil {
			// Fallback for git < 2.28 without `git init -b`.
			if out2, err2 := m.runGit(ctx, "init"); err2 != nil {
				return nil, fmt.Errorf("git init failed: %s", strings.TrimSpace(firstNonEmpty(out2.stderr, err2.Error())))
			}
			if out3, err3 := m.runGit(ctx, "symbolic-ref", "HEAD", "refs/heads/"+branch); err3 != nil {
				return nil, fmt.Errorf("set default branch %q: %s", branch, strings.TrimSpace(firstNonEmpty(out3.stderr, err3.Error())))
			}
		}
		res.CreatedRepo = true
	} else {
		// If HEAD is unborn, align branch name to requested branch.
		if !m.hasCommits(ctx) {
			_, _ = m.runGit(ctx, "symbolic-ref", "HEAD", "refs/heads/"+branch)
		} else if cur := m.currentBranch(ctx); cur != "" {
			res.Branch = cur
			if opts.Branch != "" && cur != branch {
				// Switch or report if branch differs when explicitly requested.
				if _, err := m.runGit(ctx, "rev-parse", "--verify", "refs/heads/"+branch); err == nil {
					if out, err := m.runGit(ctx, "checkout", branch); err != nil {
						return nil, fmt.Errorf("switch to branch %q: %s", branch, strings.TrimSpace(firstNonEmpty(out.stderr, err.Error())))
					}
					res.Branch = branch
				} else {
					if out, err := m.runGit(ctx, "checkout", "-b", branch); err != nil {
						return nil, fmt.Errorf("create branch %q: %s", branch, strings.TrimSpace(firstNonEmpty(out.stderr, err.Error())))
					}
					res.Branch = branch
				}
			}
		}
	}

	if existingURL, ok := m.originURL(ctx); ok {
		if existingURL != remoteURL {
			if out, err := m.runGit(ctx, "remote", "set-url", "origin", "--", remoteURL); err != nil {
				// Some older git versions don't accept `--` in `remote set-url`; URL was already validated not to start with `-`.
				if out2, err2 := m.runGit(ctx, "remote", "set-url", "origin", remoteURL); err2 != nil {
					return nil, fmt.Errorf("update origin remote: %s", strings.TrimSpace(firstNonEmpty(out2.stderr, out.stderr, err2.Error())))
				}
			}
			res.UpdatedRemote = true
		}
	} else {
		if out, err := m.runGit(ctx, "remote", "add", "--", "origin", remoteURL); err != nil {
			// Fallback for older git versions that don't accept `--` in `remote add`; URL is already validated not to start with `-`.
			if out2, err2 := m.runGit(ctx, "remote", "add", "origin", remoteURL); err2 != nil {
				return nil, fmt.Errorf("add origin remote: %s", strings.TrimSpace(firstNonEmpty(out2.stderr, out.stderr, err2.Error())))
			}
		}
		res.UpdatedRemote = true
	}

	changed, err := EnsureGitignore(m.Home)
	if err != nil {
		return nil, fmt.Errorf("write whitelist .gitignore: %w", err)
	}
	res.UpdatedGitignore = changed
	res.HasLocalCommits = m.hasCommits(ctx)

	// Probe remote heads without modifying working tree.
	lsOut, lsErr := m.runGit(ctx, "ls-remote", "--heads", "origin", "refs/heads/"+res.Branch)
	if lsErr == nil {
		res.RemoteReachable = true
		if strings.TrimSpace(lsOut.stdout) != "" {
			res.RemoteHasCommits = true
			if !res.HasLocalCommits {
				res.NeedsPull = true
			}
		}
	} else {
		res.RemoteWarning = strings.TrimSpace(firstNonEmpty(lsOut.stderr, lsErr.Error()))
	}

	return res, nil
}

// Status inspects synchronization state, pending changes, ahead/behind counts, and whitelist overview.
func (m *Manager) Status(ctx context.Context) (*StatusResult, error) {
	files, handbookPresent, memCount := m.collectWhitelistFiles()
	res := &StatusResult{
		Home:            m.Home,
		WhitelistFiles:  files,
		HandbookPresent: handbookPresent,
		MemoryFileCount: memCount,
	}

	remoteURL, ok := m.originURL(ctx)
	if !ok {
		return res, nil
	}
	res.Initialized = true
	res.RemoteURL = remoteURL
	res.Branch = m.currentBranch(ctx)
	res.HasLocalCommits = m.hasCommits(ctx)

	mode, conflicts := m.conflictState(ctx)
	if mode != "" || len(conflicts) > 0 {
		res.InConflict = true
		res.ConflictMode = mode
		res.ConflictFiles = conflicts
	}

	ahead, behind, hasRemote := m.aheadBehind(ctx, res.Branch)
	res.Ahead = ahead
	res.Behind = behind
	res.HasRemoteBranch = hasRemote

	if bad, err := m.findForbiddenTracked(ctx); err == nil && len(bad) > 0 {
		res.ForbiddenTracked = bad
	}

	// Collect pending local changes across whitelisted paths.
	out, err := m.runGit(ctx, "status", "--porcelain=v1", "-uall", "-z")
	if err == nil && out.stdout != "" {
		res.PendingChanges = parsePorcelainWhitelist(out.stdout)
	}

	return res, nil
}

func parsePorcelainWhitelist(raw string) []FileChange {
	tokens := strings.Split(raw, "\x00")
	var changes []FileChange
	for i := 0; i < len(tokens); i++ {
		entry := tokens[i]
		if len(entry) < 4 {
			continue
		}
		xy := entry[:2]
		p := entry[3:]
		// In porcelain -z, rename/copy entries emit an extra NUL-terminated source path next.
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			i++
		}
		if !IsAllowedPath(p) {
			continue
		}
		st := "M"
		switch {
		case xy == "??":
			st = "A"
		case xy[0] == 'A' || xy[1] == 'A':
			st = "A"
		case xy[0] == 'D' || xy[1] == 'D':
			st = "D"
		case xy[0] == 'R' || xy[1] == 'R':
			st = "R"
		case xy[0] == 'U' || xy[1] == 'U':
			st = "U"
		}
		changes = append(changes, FileChange{Status: st, Path: p})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes
}

// Push stages whitelisted changes, enforces the whitelist and pre-push secret guard, commits, and pushes.
func (m *Manager) Push(ctx context.Context, opts PushOptions) (*PushResult, error) {
	remoteURL, ok := m.originURL(ctx)
	if !ok {
		return nil, &NotInitializedError{Home: m.Home}
	}
	branch := m.currentBranch(ctx)
	if err := ValidateBranchName(branch); err != nil {
		return nil, fmt.Errorf("invalid current branch: %w", err)
	}

	if mode, conflicts := m.conflictState(ctx); mode != "" || len(conflicts) > 0 {
		return nil, &ConflictError{Home: m.Home, Branch: branch, Mode: mode, Files: conflicts}
	}

	if _, err := EnsureGitignore(m.Home); err != nil {
		return nil, fmt.Errorf("ensure whitelist .gitignore: %w", err)
	}

	// Hard security check: refuse if any forbidden path or symlink (mode 120000) is tracked or staged (never bypassed by --force).
	if bad, hasSym, err := m.findForbiddenTrackedDetailed(ctx); err != nil {
		return nil, err
	} else if len(bad) > 0 {
		reason := ""
		if hasSym {
			reason = "symlink or forbidden tracked path(s)"
		}
		return nil, &ForbiddenTrackedError{Home: m.Home, Paths: bad, Reason: reason}
	}

	if err := m.stageWhitelist(ctx); err != nil {
		return nil, err
	}

	// Defense-in-depth: re-verify index strictly contains regular whitelisted files only (no symlinks / forbidden paths).
	if bad, hasSym, err := m.findForbiddenTrackedDetailed(ctx); err != nil {
		m.unstageAll(ctx)
		return nil, err
	} else if len(bad) > 0 {
		m.unstageAll(ctx)
		reason := ""
		if hasSym {
			reason = "symlink or forbidden tracked path(s)"
		}
		return nil, &ForbiddenTrackedError{Home: m.Home, Paths: bad, Reason: reason}
	}

	// Also reject unpushed commits that introduce symlinks (mode 120000) or forbidden paths (never bypassed by --force).
	if bad, hasSym, err := m.findUnpushedForbidden(ctx, branch); err != nil {
		m.unstageAll(ctx)
		return nil, err
	} else if len(bad) > 0 {
		m.unstageAll(ctx)
		reason := "forbidden path(s) in unpushed commit(s)"
		if hasSym {
			reason = "symlink path(s) (mode 120000) in unpushed commit(s)"
		}
		return nil, &ForbiddenTrackedError{Home: m.Home, Paths: bad, Reason: reason}
	}

	staged, err := m.stagedChanges(ctx)
	if err != nil {
		return nil, err
	}

	// Pre-push secret & size scan over staged files AND all unpushed commits.
	findings, oversized, err := m.scanPendingPush(ctx, branch, staged)
	if err != nil {
		m.unstageAll(ctx)
		return nil, err
	}
	if len(findings) > 0 && !opts.Force {
		m.unstageAll(ctx)
		return nil, &SecretScanError{Findings: findings}
	}
	if len(oversized) > 0 && !opts.Force {
		m.unstageAll(ctx)
		return nil, &OversizedFileError{Files: oversized}
	}

	ahead, _, hasRemote := m.aheadBehind(ctx, branch)
	res := &PushResult{
		Branch:           branch,
		RemoteURL:        remoteURL,
		DryRun:           opts.DryRun,
		ChangedFiles:     staged,
		AheadCommits:     ahead,
		BypassedFindings: findings,
		BypassedSizes:    oversized,
	}

	if opts.DryRun {
		m.unstageAll(ctx)
		res.UpToDate = len(staged) == 0 && (ahead == 0 && hasRemote || (ahead == 0 && !m.hasCommits(ctx)))
		return res, nil
	}

	if len(staged) == 0 {
		// Nothing new to commit; check if there are unpushed commits.
		if !m.hasCommits(ctx) || (hasRemote && ahead == 0) {
			res.UpToDate = true
			return res, nil
		}
	} else {
		msg := strings.TrimSpace(opts.Message)
		if msg == "" {
			msg = fmt.Sprintf("curia sync: %s %s (%d file(s))",
				m.hostname(),
				m.now().Format("2006-01-02 15:04:05"),
				len(staged),
			)
		}
		commitArgs := append(m.gitIdentityArgs(ctx), "commit", "-m", msg)
		if out, err := m.runGit(ctx, commitArgs...); err != nil {
			return nil, fmt.Errorf("git commit failed: %s", strings.TrimSpace(firstNonEmpty(out.stderr, out.stdout, err.Error())))
		}
		res.Committed = true
		res.CommitMessage = msg
		res.CommitHash = m.headHash(ctx)
	}

	pushOut, pushErr := m.runGit(ctx, "push", "-u", "origin", "refs/heads/"+branch)
	if pushErr != nil {
		combined := strings.TrimSpace(pushOut.stderr + "\n" + pushOut.stdout)
		if isNonFastForward(combined) {
			return res, &NonFastForwardError{
				Branch:    branch,
				RemoteURL: remoteURL,
				Detail:    combined,
			}
		}
		return res, fmt.Errorf("git push failed: %s", strings.TrimSpace(firstNonEmpty(pushOut.stderr, pushOut.stdout, pushErr.Error())))
	}
	res.Pushed = true
	if res.CommitHash == "" {
		res.CommitHash = m.headHash(ctx)
	}
	return res, nil
}

type commitBlobEntry struct {
	commitSHA string
	shortSHA  string
	newMode   string
	blobSHA   string
	path      string
}

func (m *Manager) unpushedCommitBlobs(ctx context.Context, branch string) ([]commitBlobEntry, error) {
	if !m.hasCommits(ctx) {
		return nil, nil
	}
	revRange := "HEAD"
	if m.remoteBranchExists(ctx, branch) {
		revRange = "refs/remotes/origin/" + branch + "..HEAD"
	}
	revOut, err := m.runGit(ctx, "rev-list", "--reverse", revRange)
	if err != nil {
		return nil, fmt.Errorf("list unpushed commits (%s): %w (%s)", revRange, err, strings.TrimSpace(revOut.stderr))
	}
	var commits []string
	for _, line := range strings.Split(strings.TrimSpace(revOut.stdout), "\n") {
		if sha := strings.TrimSpace(line); sha != "" {
			commits = append(commits, sha)
		}
	}
	if len(commits) == 0 {
		return nil, nil
	}

	var entries []commitBlobEntry
	for _, sha := range commits {
		shortSHA := sha
		if len(shortSHA) > 7 {
			shortSHA = shortSHA[:7]
		}
		dtOut, err := m.runGit(ctx, "diff-tree", "-m", "--root", "-r", "--raw", "-z", "--no-commit-id", "--no-renames", "--diff-filter=ACMT", sha)
		if err != nil {
			return nil, fmt.Errorf("inspect unpushed commit %s: %w (%s)", shortSHA, err, strings.TrimSpace(dtOut.stderr))
		}
		if dtOut.stdout == "" {
			continue
		}
		tokens := strings.Split(dtOut.stdout, "\x00")
		for i := 0; i+1 < len(tokens); {
			meta := tokens[i]
			if meta == "" {
				i++
				continue
			}
			p := tokens[i+1]
			i += 2
			fields := strings.Fields(strings.TrimPrefix(meta, ":"))
			if len(fields) < 5 {
				continue
			}
			newMode := fields[1]
			newSHA := fields[3]
			if newMode == "000000" || newSHA == "" {
				continue
			}
			entries = append(entries, commitBlobEntry{
				commitSHA: sha,
				shortSHA:  shortSHA,
				newMode:   newMode,
				blobSHA:   newSHA,
				path:      p,
			})
		}
	}
	return entries, nil
}

func (m *Manager) findUnpushedForbidden(ctx context.Context, branch string) (paths []string, hasSymlink bool, err error) {
	entries, err := m.unpushedCommitBlobs(ctx, branch)
	if err != nil {
		return nil, false, err
	}
	seen := map[string]bool{}
	for _, en := range entries {
		isSym := en.newMode == "120000"
		isNonRegular := en.newMode != "100644" && en.newMode != "100755"
		if isSym || isNonRegular || !IsAllowedPath(en.path) {
			if isSym {
				hasSymlink = true
			}
			if !seen[en.path] {
				seen[en.path] = true
				paths = append(paths, en.path)
			}
		}
	}
	sort.Strings(paths)
	return paths, hasSymlink, nil
}

func (m *Manager) scanPendingPush(ctx context.Context, branch string, staged []FileChange) ([]SecretFinding, []OversizedFile, error) {
	var findings []SecretFinding
	var oversized []OversizedFile
	scannedBlobs := map[string]bool{}

	for _, ch := range staged {
		if ch.Status == "D" || ch.Path == ".gitignore" {
			continue
		}
		data, err := m.runGitBytes(ctx, "show", ":"+ch.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("read staged %s for secret scan: %w", ch.Path, err)
		}
		if shaOut, serr := m.runGit(ctx, "rev-parse", "--verify", ":"+ch.Path); serr == nil {
			if blobSHA := strings.TrimSpace(shaOut.stdout); blobSHA != "" {
				scannedBlobs[blobSHA] = true
			}
		}
		if int64(len(data)) > MaxSyncedFileBytes {
			oversized = append(oversized, OversizedFile{Path: ch.Path, Size: int64(len(data))})
		}
		findings = append(findings, ScanBytes(ch.Path, data)...)
	}

	// Scan EVERY blob introduced or modified across ALL unpushed commits (origin/<branch>..HEAD,
	// or full HEAD history on initial push), fail-closed on any read error so secrets in earlier
	// unpushed commits can never slip past even if cleaned up in a later commit or working tree.
	entries, err := m.unpushedCommitBlobs(ctx, branch)
	if err != nil {
		return nil, nil, err
	}
	for _, en := range entries {
		if en.path == ".gitignore" || en.newMode == "160000" {
			continue
		}
		if scannedBlobs[en.blobSHA] {
			continue
		}
		data, err := m.runGitBytes(ctx, "cat-file", "blob", en.blobSHA)
		if err != nil {
			return nil, nil, fmt.Errorf("read blob %s (%s at commit %s) for secret scan: %w", en.blobSHA, en.path, en.shortSHA, err)
		}
		scannedBlobs[en.blobSHA] = true
		if int64(len(data)) > MaxSyncedFileBytes {
			oversized = append(oversized, OversizedFile{Path: en.path, Size: int64(len(data))})
		}
		for _, f := range ScanBytes(en.path, data) {
			f.Commit = en.shortSHA
			findings = append(findings, f)
		}
	}

	return findings, oversized, nil
}

func isNonFastForward(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "non-fast-forward") ||
		strings.Contains(lower, "fetch first") ||
		strings.Contains(lower, "[rejected]") ||
		strings.Contains(lower, "updates were rejected")
}

// Pull safely fetches and integrates remote updates using `--rebase --autostash` by default.
// On conflict, local files are never discarded; ConflictError reports affected files and recovery steps.
func (m *Manager) Pull(ctx context.Context, opts PullOptions) (*PullResult, error) {
	remoteURL, ok := m.originURL(ctx)
	if !ok {
		return nil, &NotInitializedError{Home: m.Home}
	}
	branch := m.currentBranch(ctx)
	if err := ValidateBranchName(branch); err != nil {
		return nil, fmt.Errorf("invalid current branch: %w", err)
	}

	if mode, conflicts := m.conflictState(ctx); mode != "" || len(conflicts) > 0 {
		return nil, &ConflictError{Home: m.Home, Branch: branch, Mode: mode, Files: conflicts}
	}

	if _, err := EnsureGitignore(m.Home); err != nil {
		return nil, fmt.Errorf("ensure whitelist .gitignore: %w", err)
	}

	useRebase := true
	if opts.Rebase != nil {
		useRebase = *opts.Rebase
	}

	res := &PullResult{
		Branch:    branch,
		RemoteURL: remoteURL,
	}

	if out, err := m.runGit(ctx, "fetch", "origin"); err != nil {
		return nil, fmt.Errorf("git fetch origin failed: %s", strings.TrimSpace(firstNonEmpty(out.stderr, out.stdout, err.Error())))
	}

	if !m.remoteBranchExists(ctx, branch) {
		res.RemoteEmpty = true
		res.UpToDate = true
		return res, nil
	}

	// Hard security check: inspect the fetched remote tree for symlinks (mode 120000)
	// BEFORE checking out, rebasing, or merging any remote content into $CURIA_HOME.
	remoteRef := "refs/remotes/origin/" + branch
	if err := m.checkTreeForSymlinks(ctx, remoteRef); err != nil {
		return nil, err
	}

	// Case 1: Local repo has no commits yet (e.g. second device joining sync).
	if !m.hasCommits(ctx) {
		if err := m.initialPullFromRemote(ctx, branch, useRebase); err != nil {
			return nil, err
		}
		_, _ = EnsureGitignore(m.Home)
		res.InitialJoin = true
		res.Updated = true
		res.AfterHash = m.headHash(ctx)
		return res, nil
	}

	// Case 2: Normal pull on an established local repo.
	// Integrate the exact fetched remoteRef we just audited (eliminating any TOCTOU re-fetch).
	res.BeforeHash = m.headHash(ctx)

	var pullArgs []string
	pullArgs = append(pullArgs, m.gitIdentityArgs(ctx)...)
	if useRebase {
		pullArgs = append(pullArgs, "rebase", "--autostash", remoteRef)
	} else {
		pullArgs = append(pullArgs, "merge", remoteRef)
	}

	pullOut, pullErr := m.runGit(ctx, pullArgs...)
	// Check conflict state unconditionally: `git rebase --autostash` / `git pull --rebase --autostash`
	// can exit 0 even when re-applying the autostash leaves unmerged conflict entries!
	if mode, conflicts := m.conflictState(ctx); mode != "" || len(conflicts) > 0 {
		return nil, &ConflictError{
			Home:   m.Home,
			Branch: branch,
			Mode:   mode,
			Files:  conflicts,
			Detail: strings.TrimSpace(firstNonEmpty(pullOut.stderr, pullOut.stdout)),
		}
	}
	if pullErr != nil {
		combined := strings.TrimSpace(pullOut.stderr + "\n" + pullOut.stdout)
		if strings.Contains(strings.ToLower(combined), "untracked working tree files would be overwritten") {
			return nil, &ConflictError{
				Home:   m.Home,
				Branch: branch,
				Mode:   "untracked",
				Files:  extractOverwrittenUntracked(combined),
				Detail: combined,
			}
		}
		return nil, fmt.Errorf("git pull failed: %s", strings.TrimSpace(firstNonEmpty(pullOut.stderr, pullOut.stdout, pullErr.Error())))
	}

	_, _ = m.runGit(ctx, "branch", "--set-upstream-to=origin/"+branch, branch)
	_, _ = EnsureGitignore(m.Home)
	res.AfterHash = m.headHash(ctx)
	res.Updated = res.AfterHash != res.BeforeHash
	res.UpToDate = !res.Updated
	return res, nil
}

func (m *Manager) initialPullFromRemote(ctx context.Context, branch string, useRebase bool) error {
	remoteRef := "refs/remotes/origin/" + branch
	if err := m.checkTreeForSymlinks(ctx, remoteRef); err != nil {
		return err
	}

	out, err := m.runGit(ctx, "ls-tree", "-r", "--name-only", "-z", remoteRef)
	if err != nil {
		return fmt.Errorf("inspect remote branch %q: %w", branch, err)
	}
	var remoteFiles []string
	for _, p := range strings.Split(out.stdout, "\x00") {
		if p != "" {
			remoteFiles = append(remoteFiles, p)
		}
	}

	var identicalLocal []string
	var differingLocal []string
	for _, rf := range remoteFiles {
		full := filepath.Join(m.Home, filepath.FromSlash(rf))
		fi, lerr := os.Lstat(full)
		if lerr != nil {
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return &ForbiddenTrackedError{Home: m.Home, Paths: []string{rf}, Reason: "symlink path(s)"}
		}
		localBytes, rerr := os.ReadFile(full)
		if rerr != nil {
			continue
		}
		if rf == ".gitignore" {
			identicalLocal = append(identicalLocal, rf)
			continue
		}
		remoteBytes, gerr := m.runGitBytes(ctx, "show", remoteRef+":"+rf)
		if gerr == nil && bytes.Equal(localBytes, remoteBytes) {
			identicalLocal = append(identicalLocal, rf)
		} else {
			differingLocal = append(differingLocal, rf)
		}
	}

	// If no user files collide with different content, clean checkout preserves any
	// non-overlapping local files untouched and tracks origin/<branch>.
	// Back up any removed files (especially .gitignore) so checkout failure never loses them.
	if len(differingLocal) == 0 {
		type fileBackup struct {
			full string
			data []byte
			perm os.FileMode
		}
		backups := make([]fileBackup, 0, len(identicalLocal))
		for _, p := range identicalLocal {
			full := filepath.Join(m.Home, filepath.FromSlash(p))
			fi, serr := os.Lstat(full)
			if serr != nil || !fi.Mode().IsRegular() {
				continue
			}
			data, rerr := os.ReadFile(full)
			if rerr != nil {
				continue
			}
			backups = append(backups, fileBackup{full: full, data: data, perm: fi.Mode().Perm()})
			_ = os.Remove(full)
		}
		if coOut, coErr := m.runGit(ctx, "checkout", "-B", branch, "--track", remoteRef); coErr != nil {
			for _, bk := range backups {
				_ = os.MkdirAll(filepath.Dir(bk.full), 0o700)
				_ = os.WriteFile(bk.full, bk.data, bk.perm)
			}
			_, _ = EnsureGitignore(m.Home)
			return fmt.Errorf("initial checkout of %q failed: %s", branch, strings.TrimSpace(firstNonEmpty(coOut.stderr, coErr.Error())))
		}
		return nil
	}

	// User has local whitelisted files whose content differs from remote:
	// commit local whitelisted files first, then integrate with remote via rebase/merge
	// so conflicts are surfaced cleanly and nothing is ever silently overwritten.
	if err := m.stageWhitelist(ctx); err != nil {
		return err
	}
	if bad, hasSym, err := m.findForbiddenTrackedDetailed(ctx); err != nil {
		m.unstageAll(ctx)
		return err
	} else if len(bad) > 0 {
		m.unstageAll(ctx)
		reason := ""
		if hasSym {
			reason = "symlink or forbidden tracked path(s)"
		}
		return &ForbiddenTrackedError{Home: m.Home, Paths: bad, Reason: reason}
	}
	commitArgs := append(m.gitIdentityArgs(ctx), "commit", "-m",
		fmt.Sprintf("curia sync: local state on %s before initial pull", m.hostname()))
	if cOut, cErr := m.runGit(ctx, commitArgs...); cErr != nil {
		return fmt.Errorf("preserve local files before initial pull: %s", strings.TrimSpace(firstNonEmpty(cOut.stderr, cErr.Error())))
	}

	var integrateArgs []string
	integrateArgs = append(integrateArgs, m.gitIdentityArgs(ctx)...)
	if useRebase {
		integrateArgs = append(integrateArgs, "rebase", remoteRef)
	} else {
		integrateArgs = append(integrateArgs, "merge", "--allow-unrelated-histories", remoteRef)
	}
	iOut, iErr := m.runGit(ctx, integrateArgs...)
	if mode, conflicts := m.conflictState(ctx); mode != "" || len(conflicts) > 0 {
		return &ConflictError{
			Home:   m.Home,
			Branch: branch,
			Mode:   mode,
			Files:  conflicts,
			Detail: strings.TrimSpace(firstNonEmpty(iOut.stderr, iOut.stdout)),
		}
	}
	if iErr != nil {
		return fmt.Errorf("integrate remote branch %q: %s", branch, strings.TrimSpace(firstNonEmpty(iOut.stderr, iOut.stdout, iErr.Error())))
	}
	_, _ = m.runGit(ctx, "branch", "--set-upstream-to=origin/"+branch, branch)
	return nil
}

func extractOverwrittenUntracked(msg string) []string {
	var files []string
	inList := false
	for _, raw := range strings.Split(msg, "\n") {
		line := strings.TrimRight(raw, "\r")
		lower := strings.ToLower(line)
		if strings.Contains(lower, "untracked working tree files would be overwritten") {
			inList = true
			continue
		}
		if !inList {
			continue
		}
		if strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "  ") {
			f := strings.TrimSpace(line)
			if f != "" {
				files = append(files, f)
			}
			continue
		}
		if strings.TrimSpace(line) != "" {
			inList = false
		}
	}
	sort.Strings(files)
	return files
}

// Sync performs bidirectional synchronization (`Pull` followed by `Push`).
// DryRun is refused because Pull modifies the working tree; use `Push` with `DryRun: true` instead.
func (m *Manager) Sync(ctx context.Context, opts SyncOptions) (*SyncResult, error) {
	if opts.DryRun {
		return nil, fmt.Errorf("--dry-run is only supported for `curia sync push --dry-run` (bidirectional sync pulls remote commits into the working tree)")
	}
	pullRes, err := m.Pull(ctx, PullOptions{Rebase: opts.Rebase})
	if err != nil {
		return &SyncResult{Pull: pullRes}, err
	}
	pushRes, err := m.Push(ctx, PushOptions{
		Message: opts.Message,
		DryRun:  false,
		Force:   opts.Force,
	})
	return &SyncResult{
		Pull: pullRes,
		Push: pushRes,
	}, err
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
