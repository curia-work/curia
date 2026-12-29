package gitsync

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/curia-work/curia/internal/util"
)

// DefaultBranch is the default git branch used by `curia sync`.
const DefaultBranch = "main"

// MaxSyncedFileBytes is the soft safety limit (5 MiB) for a single synced markdown/index file.
// Exceeding it aborts `curia sync push` unless `--force` is explicitly provided.
const MaxSyncedFileBytes = 5 << 20

// WhitelistGitignoreContent is the strict default-deny `.gitignore` maintained in `$CURIA_HOME`.
// Line 1 is strictly `*` (ignore everything by default), followed by explicit `!` allowlist
// entries and defense-in-depth hard exclusions for secrets and runtime artifacts.
const WhitelistGitignoreContent = `*
# Managed by 'curia sync' — strict whitelist (ignore everything by default).
# Only personal handbook, long-term memory markdown, lessons, notes, queues, and
# the lightweight history index are permitted. Secrets and runtime state are never synced.

# Explicit allowlist
!/.gitignore
!/handbook.md
!/lessons.md
!/secretary-notes.md
!/queue.md
!/notices.md
!/memory/
!/memory/*.md
!/memory/**/
!/memory/**/*.md
!/history/
!/history/INDEX.md

# Hard exclusions (defense-in-depth — always ignored even if nested)
secrets/
**/secrets/
.env
.env.*
*.env
*.token
*.key
*.pem
*.p12
*.pfx
*.db
*.db-wal
*.db-shm
*.sqlite
*.sqlite*
daemon.json
daemon.sock
daemon.log
config.json
agy-quota.json
usage.json
workers/
work/
attachments/
backups/
logs/
reports/
reviews/
`

var (
	// WhitelistedRootFiles are the explicit top-level (and history/INDEX.md) paths synced.
	WhitelistedRootFiles = []string{
		".gitignore",
		"handbook.md",
		"lessons.md",
		"secretary-notes.md",
		"queue.md",
		"notices.md",
		"history/INDEX.md",
	}

	allowedExactPaths = map[string]bool{
		".gitignore":         true,
		"handbook.md":        true,
		"lessons.md":         true,
		"secretary-notes.md": true,
		"queue.md":           true,
		"notices.md":         true,
		"history/INDEX.md":   true,
	}

	hardExcludedDirSegments = map[string]bool{
		".git":        true,
		"secrets":     true,
		"workers":     true,
		"work":        true,
		"attachments": true,
		"backups":     true,
		"logs":        true,
		"reports":     true,
		"reviews":     true,
	}

	hardExcludedExactNames = map[string]bool{
		"daemon.json":    true,
		"daemon.sock":    true,
		"daemon.log":     true,
		"config.json":    true,
		"agy-quota.json": true,
		"usage.json":     true,
		".env":           true,
	}

	hardExcludedSuffixes = []string{
		".env",
		".token",
		".key",
		".pem",
		".p12",
		".pfx",
		".db",
		".db-wal",
		".db-shm",
	}

	scpRemoteRE = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+@)?[A-Za-z0-9._-]+:[^\s]+$`)
)

// NormalizeRelPath converts a relative repo path to clean slash-separated form.
func NormalizeRelPath(rel string) string {
	s := filepath.ToSlash(strings.TrimSpace(rel))
	s = strings.TrimPrefix(s, "./")
	return path.Clean(s)
}

// IsHardExcluded reports whether rel matches a hard-excluded directory, filename, or extension.
func IsHardExcluded(rel string) bool {
	clean := NormalizeRelPath(rel)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return true
	}
	parts := strings.Split(clean, "/")
	for _, seg := range parts {
		if hardExcludedDirSegments[strings.ToLower(seg)] {
			return true
		}
	}
	base := strings.ToLower(parts[len(parts)-1])
	if hardExcludedExactNames[base] {
		return true
	}
	if strings.HasPrefix(base, ".env.") {
		return true
	}
	if strings.Contains(base, ".sqlite") {
		return true
	}
	for _, suf := range hardExcludedSuffixes {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	return false
}

// IsAllowedPath reports whether a repo-relative path is permitted by the strict sync whitelist.
// Hard exclusions always take precedence over allowlist rules.
func IsAllowedPath(rel string) bool {
	clean := NormalizeRelPath(rel)
	if IsHardExcluded(clean) {
		return false
	}
	if allowedExactPaths[clean] {
		return true
	}
	if strings.HasPrefix(clean, "memory/") {
		base := strings.ToLower(path.Base(clean))
		if strings.HasSuffix(base, ".md") && base != ".md" {
			return true
		}
	}
	return false
}

// EnsureGitignore writes or updates `$CURIA_HOME/.gitignore` to the canonical strict whitelist.
// Returns changed=true when the file was created or updated.
func EnsureGitignore(home string) (changed bool, err error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return false, err
	}
	dest := filepath.Join(home, ".gitignore")
	if fi, lerr := os.Lstat(dest); lerr == nil && fi.Mode().IsRegular() {
		if existing, rerr := os.ReadFile(dest); rerr == nil && string(existing) == WhitelistGitignoreContent {
			return false, nil
		}
	}
	if err := util.AtomicWriteFile(dest, []byte(WhitelistGitignoreContent), 0o600, 0o700); err != nil {
		return false, err
	}
	return true, nil
}

// ValidateRemoteURL checks that raw is a safe, syntactically valid git remote URL or local repo path.
func ValidateRemoteURL(raw string) error {
	u := strings.TrimSpace(raw)
	if u == "" {
		return fmt.Errorf("remote URL must not be empty")
	}
	if strings.HasPrefix(u, "-") {
		return fmt.Errorf("invalid remote URL %q: must not start with '-'", u)
	}
	for _, r := range u {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("invalid remote URL %q: must not contain whitespace or control characters", u)
		}
	}
	lower := strings.ToLower(u)
	for _, scheme := range []string{"https://", "http://", "ssh://", "git://", "file://"} {
		if strings.HasPrefix(lower, scheme) {
			rest := u[len(scheme):]
			if rest == "" || strings.HasPrefix(rest, "-") {
				return fmt.Errorf("invalid remote URL %q: missing host/path after %s", u, scheme)
			}
			return nil
		}
	}
	// Reject unknown schemes like ext::... or fd::... (security: prevent git remote helper execution).
	if strings.Contains(u, "::") {
		return fmt.Errorf("invalid remote URL %q: remote helper syntax '::' is not allowed", u)
	}
	if scpRemoteRE.MatchString(u) && !strings.Contains(strings.SplitN(u, ":", 2)[0], "/") {
		return nil
	}
	// Local filesystem paths (absolute, relative, or ~/...).
	if strings.HasPrefix(u, "/") || strings.HasPrefix(u, "./") || strings.HasPrefix(u, "../") || strings.HasPrefix(u, "~/") {
		return nil
	}
	if st, err := os.Stat(u); err == nil && st.IsDir() {
		return nil
	}
	return fmt.Errorf("invalid remote URL %q: expected https://, ssh://, git@host:path, file://, or a local path", u)
}

// ValidateBranchName checks that raw is a valid, safe git branch name.
func ValidateBranchName(raw string) error {
	b := strings.TrimSpace(raw)
	if b == "" {
		return fmt.Errorf("branch name must not be empty")
	}
	if strings.HasPrefix(b, "-") || strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") ||
		strings.HasPrefix(b, ".") || strings.HasSuffix(b, ".") || strings.HasSuffix(b, ".lock") {
		return fmt.Errorf("invalid branch name %q", b)
	}
	if strings.Contains(b, "..") || strings.Contains(b, "//") || strings.Contains(b, "@{") || b == "@" {
		return fmt.Errorf("invalid branch name %q", b)
	}
	for _, r := range b {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return fmt.Errorf("invalid branch name %q", b)
		}
	}
	return nil
}
