package simagent

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// InstallSymlinkShims creates executable symlinks (`claude`, `agy`, `codex`, `agent`)
// in binDir pointing to simBinary. Putting binDir at the front of PATH lets real tmux
// and curia launch the pure-Go curia-sim binary transparently via argv[0] dispatch.
func InstallSymlinkShims(binDir, simBinary string) (map[string]string, error) {
	if strings.TrimSpace(simBinary) == "" {
		return nil, fmt.Errorf("simBinary path is required")
	}
	absBin, err := filepath.Abs(simBinary)
	if err != nil {
		return nil, fmt.Errorf("resolve simBinary: %w", err)
	}
	if st, err := os.Stat(absBin); err != nil || st.IsDir() {
		return nil, fmt.Errorf("simBinary %q is not an executable file", absBin)
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", binDir, err)
	}
	created := make(map[string]string, len(EngineShimNames))
	for engine, name := range EngineShimNames {
		linkPath := filepath.Join(binDir, name)
		_ = os.Remove(linkPath)
		if err := os.Symlink(absBin, linkPath); err != nil {
			return nil, fmt.Errorf("symlink %s -> %s: %w", linkPath, absBin, err)
		}
		created[engine] = linkPath
	}
	return created, nil
}

// InstallWrapperShims creates POSIX `#!/bin/sh` wrapper scripts (`claude`, `agy`, `codex`, `agent`)
// in binDir that apply validated defaultEnv entries (only when unset in caller env) and exec simBinary.
func InstallWrapperShims(binDir, simBinary string, defaultEnv map[string]string) (map[string]string, error) {
	keys := make([]string, 0, len(defaultEnv))
	for k := range defaultEnv {
		if err := ValidateEnvKey(k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	absBin, err := filepath.Abs(simBinary)
	if err != nil {
		return nil, fmt.Errorf("resolve simBinary: %w", err)
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", binDir, err)
	}

	created := make(map[string]string, len(EngineShimNames))
	for engine, name := range EngineShimNames {
		var sb strings.Builder
		sb.WriteString("#!/bin/sh\nset -eu\n")
		for _, k := range keys {
			v := defaultEnv[k]
			sb.WriteString(fmt.Sprintf("if [ -z \"${%s:-}\" ]; then export %s=%s; fi\n", k, k, shellQuote(v)))
		}
		sb.WriteString(fmt.Sprintf("exec %s --engine %s \"$@\"\n", shellQuote(absBin), shellQuote(engine)))

		scriptPath := filepath.Join(binDir, name)
		if err := os.WriteFile(scriptPath, []byte(sb.String()), 0o755); err != nil {
			return nil, fmt.Errorf("write shim %s: %w", scriptPath, err)
		}
		created[engine] = scriptPath
	}
	return created, nil
}
