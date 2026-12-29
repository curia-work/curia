package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PersonalHandbookFile is the filename of the user's personal handbook inside $CURIA_HOME.
const PersonalHandbookFile = "handbook.md"

// PersonalHandbookPath returns the path to `$CURIA_HOME/handbook.md`.
func PersonalHandbookPath(home string) string {
	if home == "" {
		home = DefaultHome()
	}
	return filepath.Join(home, PersonalHandbookFile)
}

// ReadPersonalHandbook reads `$CURIA_HOME/handbook.md` if present, a regular file (never a symlink), and non-empty.
// Returns ("", false) when the file does not exist, is a symlink or non-regular file, cannot be read,
// or contains only whitespace.
func ReadPersonalHandbook(home string) (string, bool) {
	p := PersonalHandbookPath(home)
	fi, err := os.Lstat(p)
	if err != nil {
		return "", false
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return "", false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

// FormatPersonalHandbookSection returns the prompt section to append for `$CURIA_HOME/handbook.md`,
// or "" when the file is absent or empty.
func FormatPersonalHandbookSection(home string, cfg *Config) string {
	body, ok := ReadPersonalHandbook(home)
	if !ok {
		return ""
	}
	if cfg == nil {
		cfg = Load(home)
	}
	path := PersonalHandbookPath(home)
	header := cfg.Tr(
		fmt.Sprintf("## 用户个人工作手册（优先级高于通用默认值）\n\n> 以下内容自动加载自 `%s`，为用户个人工作手册，**优先级高于开源通用工作手册（`prompts/secretary.md`）**；若与通用规则存在冲突，以本节为准。", path),
		fmt.Sprintf("## Personal Handbook (Overrides Generic Defaults)\n\n> Loaded automatically from `%s`. This is the user's personal work manual and **takes precedence over the generic defaults (`prompts/secretary.md`)**; when anything conflicts with generic rules, follow this section.", path),
	)
	return header + "\n\n" + body + "\n"
}
