// Package prompts embeds all built-in Curia markdown prompt templates (`prompts/*.md`)
// into the curia binary and provides a single canonical loader with explicit lookup priority:
//
//  1. User local override: filepath.Join(home, "prompts", name) (if present and non-empty)
//  2. Source/install dir:  filepath.Join(promptsDir, name) (if promptsDir != "" and non-empty)
//  3. Built-in go:embed:   prompts.FS (name)
package prompts

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// FS embeds all built-in prompt templates (`prompts/*.md`) directly into the binary.
//
//go:embed *.md
var FS embed.FS

// Source describes where a prompt template was resolved from.
type Source string

const (
	SourceHomeOverride Source = "home_override" // $CURIA_HOME/prompts/<name>
	SourcePromptsDir   Source = "prompts_dir"   // CURIA_PROMPTS_DIR / binary-relative / cwd prompts/<name>
	SourceEmbedded     Source = "embedded"      // go:embed built-in prompts/<name>
	SourceNone         Source = ""              // not found anywhere
)

// Loaded holds a resolved prompt template along with its source metadata.
type Loaded struct {
	Content string
	Source  Source
	Path    string // absolute disk path when loaded from disk; empty for SourceEmbedded
}

// OK reports whether a non-empty prompt template was successfully resolved.
func (l Loaded) OK() bool {
	return l.Source != SourceNone && strings.TrimSpace(l.Content) != ""
}

// FindDir locates an optional on-disk prompts directory using the standard search order:
//  1. envDir (typically $CURIA_PROMPTS_DIR)
//  2. <dir(selfBin)>/../prompts and <dir(selfBin)>/prompts (when selfBin includes a directory)
//  3. ./prompts (current working directory)
//
// Returns "" when no prompts directory exists on disk (the normal case for single-binary installs).
func FindDir(envDir, selfBin string) string {
	candidates := make([]string, 0, 4)
	if v := strings.TrimSpace(envDir); v != "" {
		candidates = append(candidates, v)
	}
	if selfBin != "" {
		if selfDir := filepath.Dir(selfBin); selfDir != "" && selfDir != "." {
			candidates = append(candidates,
				filepath.Join(selfDir, "..", "prompts"),
				filepath.Join(selfDir, "prompts"),
			)
		}
	}
	candidates = append(candidates, "prompts")
	for _, cand := range candidates {
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			if abs, err := filepath.Abs(cand); err == nil {
				return abs
			}
			return cand
		}
	}
	return ""
}

// Resolve loads a prompt template by filename (e.g. "secretary.md") and reports its provenance.
//
// Lookup priority:
//  1. User local override: filepath.Join(home, "prompts", name) (if present and non-empty)
//  2. Source/install dir:  filepath.Join(promptsDir, name) (if promptsDir != "" and non-empty)
//  3. Built-in go:embed:   FS/<name>
func Resolve(home, promptsDir, name string) Loaded {
	name = strings.TrimSpace(name)
	if name == "" {
		return Loaded{}
	}

	if h := strings.TrimSpace(home); h != "" {
		p := filepath.Join(h, "prompts", name)
		if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) != "" {
			return Loaded{
				Content: string(b),
				Source:  SourceHomeOverride,
				Path:    absOrSelf(p),
			}
		}
	}

	if d := strings.TrimSpace(promptsDir); d != "" {
		p := filepath.Join(d, name)
		if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) != "" {
			return Loaded{
				Content: string(b),
				Source:  SourcePromptsDir,
				Path:    absOrSelf(p),
			}
		}
	}

	if b, err := fs.ReadFile(FS, name); err == nil && strings.TrimSpace(string(b)) != "" {
		return Loaded{
			Content: string(b),
			Source:  SourceEmbedded,
		}
	}

	return Loaded{}
}

// Load resolves a prompt template using Resolve and returns its content and whether it was found.
func Load(home, promptsDir, name string) (string, bool) {
	res := Resolve(home, promptsDir, name)
	return res.Content, res.OK()
}

// EmbeddedNames returns the sorted filenames of all embedded markdown prompt templates.
func EmbeddedNames() []string {
	entries, err := FS.ReadDir(".")
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, en := range entries {
		if !en.IsDir() && strings.HasSuffix(en.Name(), ".md") {
			names = append(names, en.Name())
		}
	}
	sort.Strings(names)
	return names
}

func absOrSelf(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}
