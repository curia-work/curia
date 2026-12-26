package e2e_test

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/plugins"
)

var pythonShebangRe = regexp.MustCompile(`(?i)^#!.*(?:^|[/\s])python(?:\d+(?:\.\d+)*)?(?:\s|$)`)

// TestZeroPythonRepoGate enforces the Wave 4 static gate:
//  1. Zero .py files anywhere in the repository.
//  2. Zero extensionless/script files carrying a `#!...python` shebang.
//  3. Zero Python packaging manifests (pyproject.toml, requirements*.txt, setup.py, setup.cfg, Pipfile, poetry.lock).
//  4. Zero legacy Python directories (agents/, bin/, contrib/, core/, plugins/, scripts/, site/, tests/).
//  5. Zero FallbackExec / CURIA_PYTHON_BIN / CURIA_FALLBACK_ACTIVE references in Go sources.
//  6. Built-in core agents strictly limited to the 4 public engines: claude, agy, codex, cursor.
func TestZeroPythonRepoGate(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("repo root %s missing go.mod: %v", repoRoot, err)
	}

	// Anchored repo-root relative directories to skip (never skip arbitrary nested build/ or dist/ subdirs).
	skipRelDirs := map[string]bool{
		".git":                 true,
		"desktop/node_modules": true,
		"desktop/dist":         true,
		"dist-go":              true,
		"build":                true,
	}

	forbiddenTopDirs := []string{"agents", "bin", "contrib", "core", "plugins", "scripts", "site", "tests"}
	for _, d := range forbiddenTopDirs {
		if info, err := os.Stat(filepath.Join(repoRoot, d)); err == nil && info.IsDir() {
			t.Errorf("legacy directory %q must not exist in zero-Python repo", d)
		}
	}

	forbiddenManifests := map[string]bool{
		"pyproject.toml": true,
		"setup.py":       true,
		"setup.cfg":      true,
		"pipfile":        true,
		"poetry.lock":    true,
	}

	var pyFiles []string
	var pyShebangs []string
	var pyManifests []string
	var fallbackHits []string

	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)

		if d.IsDir() {
			if skipRelDirs[relSlash] {
				return filepath.SkipDir
			}
			return nil
		}

		name := d.Name()
		lower := strings.ToLower(name)

		if strings.HasSuffix(lower, ".py") {
			pyFiles = append(pyFiles, relSlash)
		}
		if forbiddenManifests[lower] || (strings.HasPrefix(lower, "requirements") && strings.HasSuffix(lower, ".txt")) {
			pyManifests = append(pyManifests, relSlash)
		}

		// Scan first line of every regular file for a `#!...python` shebang (catches extensionless Python scripts).
		if d.Type().IsRegular() {
			if firstLine, ok := readFirstLine(path); ok && pythonShebangRe.MatchString(firstLine) {
				pyShebangs = append(pyShebangs, relSlash+": "+firstLine)
			}
		}

		// Ensure no Go production code retains Strangler Fig Python fallback plumbing.
		if strings.HasSuffix(lower, ".go") && (strings.HasPrefix(relSlash, "cmd/") || strings.HasPrefix(relSlash, "internal/")) {
			raw, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			text := string(raw)
			for _, banned := range []string{"FallbackExec", "CURIA_PYTHON_BIN", "CURIA_FALLBACK_ACTIVE", "CURIA_DAEMON_RUNTIME", "CURIA_PYTHON_DAEMON"} {
				if strings.Contains(text, banned) {
					fallbackHits = append(fallbackHits, relSlash+": contains "+banned)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	if len(pyFiles) > 0 {
		t.Errorf("zero-Python gate failed: found %d .py file(s): %v", len(pyFiles), pyFiles)
	}
	if len(pyShebangs) > 0 {
		t.Errorf("zero-Python gate failed: found Python shebang file(s):\n%s", strings.Join(pyShebangs, "\n"))
	}
	if len(pyManifests) > 0 {
		t.Errorf("zero-Python gate failed: found Python manifest(s): %v", pyManifests)
	}
	if len(fallbackHits) > 0 {
		t.Errorf("zero-Python gate failed: found legacy fallback symbol(s) in Go code:\n%s", strings.Join(fallbackHits, "\n"))
	}

	// Verify built-in core engine catalog is strictly the 4 public engines.
	builtins := plugins.BuiltinAgents()
	gotIDs := make([]string, 0, len(builtins))
	for _, a := range builtins {
		gotIDs = append(gotIDs, a.ID)
	}
	slices.Sort(gotIDs)
	wantIDs := []string{"agy", "claude", "codex", "cursor"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Errorf("built-in core engines = %v, want strictly %v", gotIDs, wantIDs)
	}
}

func readFirstLine(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	var buf [256]byte
	n, err := f.Read(buf[:])
	if n == 0 || (err != nil && err != io.EOF) {
		return "", false
	}
	chunk := buf[:n]
	if !bytes.HasPrefix(chunk, []byte("#!")) {
		return "", false
	}
	if idx := bytes.IndexByte(chunk, '\n'); idx >= 0 {
		chunk = chunk[:idx]
	}
	return strings.TrimRight(string(chunk), "\r"), true
}
