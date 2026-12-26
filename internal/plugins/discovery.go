package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/curia-work/curia/internal/util"
)

var validPluginNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// DiscoveredPlugin represents a validated executable external plugin under
// $CURIA_HOME/plugins/.
type DiscoveredPlugin struct {
	Name               string `json:"name"`
	ExecPath           string `json:"exec_path"`
	Dir                string `json:"dir"`
	MtimeNs            int64  `json:"mtime_ns"`
	Size               int64  `json:"size"`
	StaticManifestPath string `json:"static_manifest_path,omitempty"`
}

// DiscoveryWarning records a skipped or rejected plugin candidate during discovery.
type DiscoveryWarning struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ValidPluginName checks whether name conforms to ^[a-z0-9][a-z0-9_-]{0,63}$
// and does not start with '.' or '_'.
func ValidPluginName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return false
	}
	return validPluginNameRE.MatchString(name)
}

// Discover scans $CURIA_HOME/plugins/ and returns all security-validated
// external plugins along with any rejection warnings (§2.1).
func Discover(curiaHome string) ([]DiscoveredPlugin, []DiscoveryWarning) {
	pluginsDir := filepath.Join(curiaHome, "plugins")
	myUID := uint32(os.Getuid())

	dirLinfo, err := os.Lstat(pluginsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, []DiscoveryWarning{{
			Name:   "",
			Path:   pluginsDir,
			Reason: fmt.Sprintf("lstat plugins dir: %v", err),
		}}
	}
	if dirLinfo.Mode()&os.ModeSymlink != 0 {
		if err := verifyOwnerUID(dirLinfo, myUID); err != nil {
			return nil, []DiscoveryWarning{{
				Name:   "",
				Path:   pluginsDir,
				Reason: fmt.Sprintf("plugins dir symlink rejected: %v", err),
			}}
		}
	}
	realPluginsDir, err := filepath.EvalSymlinks(pluginsDir)
	if err != nil {
		return nil, []DiscoveryWarning{{
			Name:   "",
			Path:   pluginsDir,
			Reason: fmt.Sprintf("resolve plugins dir: %v", err),
		}}
	}
	dirInfo, err := os.Stat(realPluginsDir)
	if err != nil {
		return nil, []DiscoveryWarning{{
			Name:   "",
			Path:   pluginsDir,
			Reason: fmt.Sprintf("stat plugins dir: %v", err),
		}}
	}
	if !dirInfo.IsDir() {
		return nil, []DiscoveryWarning{{
			Name:   "",
			Path:   pluginsDir,
			Reason: "plugins path is not a directory",
		}}
	}
	if err := verifySecureOwnershipAndPerms(dirInfo, myUID, false); err != nil {
		return nil, []DiscoveryWarning{{
			Name:   "",
			Path:   pluginsDir,
			Reason: fmt.Sprintf("insecure plugins directory: %v", err),
		}}
	}

	entries, err := os.ReadDir(realPluginsDir)
	if err != nil {
		return nil, []DiscoveryWarning{{
			Name:   "",
			Path:   pluginsDir,
			Reason: fmt.Sprintf("read plugins dir: %v", err),
		}}
	}

	var found []DiscoveredPlugin
	var warnings []DiscoveryWarning

	for _, entry := range entries {
		name := entry.Name()
		// Entries starting with _ or . are silently ignored per §2.1.
		if strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
			continue
		}
		fullPath := filepath.Join(realPluginsDir, name)
		if !ValidPluginName(name) {
			warnings = append(warnings, DiscoveryWarning{
				Name:   name,
				Path:   fullPath,
				Reason: "invalid plugin name (must match ^[a-z0-9][a-z0-9_-]{0,63}$)",
			})
			continue
		}

		resolvedPath, info, err := resolveContainedEntry(fullPath, realPluginsDir, myUID)
		if err != nil {
			warnings = append(warnings, DiscoveryWarning{
				Name:   name,
				Path:   fullPath,
				Reason: err.Error(),
			})
			continue
		}

		if info.IsDir() {
			// Directory plugin: check directory permissions/ownership, then locate `plugin` or `run`.
			if err := verifySecureOwnershipAndPerms(info, myUID, false); err != nil {
				warnings = append(warnings, DiscoveryWarning{
					Name:   name,
					Path:   fullPath,
					Reason: err.Error(),
				})
				continue
			}
			execPath, execInfo, findErr := resolveDirPluginEntrypoint(resolvedPath, myUID)
			if findErr != nil {
				warnings = append(warnings, DiscoveryWarning{
					Name:   name,
					Path:   fullPath,
					Reason: findErr.Error(),
				})
				continue
			}
			if err := verifySecureOwnershipAndPerms(execInfo, myUID, true); err != nil {
				warnings = append(warnings, DiscoveryWarning{
					Name:   name,
					Path:   execPath,
					Reason: err.Error(),
				})
				continue
			}
			staticPath := ""
			candidateStatic := filepath.Join(resolvedPath, "plugin.json")
			if stPath, st, err := resolveContainedEntry(candidateStatic, resolvedPath, myUID); err == nil && !st.IsDir() && st.Mode().IsRegular() {
				staticPath = stPath
			}
			found = append(found, DiscoveredPlugin{
				Name:               name,
				ExecPath:           execPath,
				Dir:                resolvedPath,
				MtimeNs:            execInfo.ModTime().UnixNano(),
				Size:               execInfo.Size(),
				StaticManifestPath: staticPath,
			})
			continue
		}

		// Direct executable file or contained symlink to executable.
		if err := verifySecureOwnershipAndPerms(info, myUID, true); err != nil {
			warnings = append(warnings, DiscoveryWarning{
				Name:   name,
				Path:   fullPath,
				Reason: err.Error(),
			})
			continue
		}
		found = append(found, DiscoveredPlugin{
			Name:     name,
			ExecPath: resolvedPath,
			Dir:      realPluginsDir,
			MtimeNs:  info.ModTime().UnixNano(),
			Size:     info.Size(),
		})
	}

	sort.Slice(found, func(i, j int) bool { return found[i].Name < found[j].Name })
	sort.Slice(warnings, func(i, j int) bool {
		if warnings[i].Name != warnings[j].Name {
			return warnings[i].Name < warnings[j].Name
		}
		return warnings[i].Path < warnings[j].Path
	})
	return found, warnings
}

// resolveContainedEntry performs os.Lstat (verifying symlink owner UID when
// applicable), resolves symlinks, and rejects targets escaping rootDir.
func resolveContainedEntry(entryPath, rootDir string, currentUID uint32) (string, os.FileInfo, error) {
	linfo, err := os.Lstat(entryPath)
	if err != nil {
		return "", nil, fmt.Errorf("lstat failed: %w", err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		if err := verifyOwnerUID(linfo, currentUID); err != nil {
			return "", nil, fmt.Errorf("symlink rejected: %w", err)
		}
	}
	resolved, err := filepath.EvalSymlinks(entryPath)
	if err != nil {
		return "", nil, fmt.Errorf("resolve path failed: %w", err)
	}
	if !isWithinDir(rootDir, resolved) {
		return "", nil, fmt.Errorf("symlink target %q escapes allowed directory %q", resolved, rootDir)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("stat failed: %w", err)
	}
	return resolved, info, nil
}

func isWithinDir(root, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveDirPluginEntrypoint(dir string, currentUID uint32) (string, os.FileInfo, error) {
	var firstErr error
	for _, candidate := range []string{"plugin", "run"} {
		p := filepath.Join(dir, candidate)
		if _, err := os.Lstat(p); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		resolved, info, err := resolveContainedEntry(p, dir, currentUID)
		if err != nil {
			return "", nil, fmt.Errorf("entrypoint %s rejected: %w", candidate, err)
		}
		if info.IsDir() {
			continue
		}
		return resolved, info, nil
	}
	if firstErr != nil {
		return "", nil, firstErr
	}
	return "", nil, fmt.Errorf("missing executable entrypoint (expected %s/plugin or %s/run)", dir, dir)
}

func verifyOwnerUID(info os.FileInfo, currentUID uint32) error {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if st.Uid != currentUID && st.Uid != 0 {
			return fmt.Errorf("untrusted owner uid %d (expected %d or 0)", st.Uid, currentUID)
		}
	}
	return nil
}

// verifySecureOwnershipAndPerms enforces §2.1 security checks:
//   - Reject group/other writable files or directories (mode & 0o022 != 0)
//   - Verify owner UID matches current UID or root (0)
//   - When requireExec is true, verify regular file with execute permission (mode & 0o111 != 0)
func verifySecureOwnershipAndPerms(info os.FileInfo, currentUID uint32, requireExec bool) error {
	mode := info.Mode()
	if mode.Perm()&0o022 != 0 {
		return fmt.Errorf("insecure permissions %#o: writable by group or others", mode.Perm())
	}
	if err := verifyOwnerUID(info, currentUID); err != nil {
		return err
	}
	if requireExec {
		if !mode.IsRegular() {
			return fmt.Errorf("not a regular executable file (mode %v)", mode)
		}
		if mode.Perm()&0o111 == 0 {
			return fmt.Errorf("missing execute permission (mode %#o)", mode.Perm())
		}
	}
	return nil
}

// ManifestCacheFile is the disk representation of $CURIA_HOME/cache/plugins-manifest.json.
type ManifestCacheFile struct {
	Version int                           `json:"version"`
	Plugins map[string]ManifestCacheEntry `json:"plugins"`
}

// ManifestCacheEntry stores a cached plugin manifest keyed by (mtime_ns, size).
type ManifestCacheEntry struct {
	ExecPath  string    `json:"exec_path"`
	MtimeNs   int64     `json:"mtime_ns"`
	Size      int64     `json:"size"`
	Manifest  *Manifest `json:"manifest,omitempty"`
	Unhealthy bool      `json:"unhealthy,omitempty"`
	LastError string    `json:"last_error,omitempty"`
	UpdatedAt string    `json:"updated_at"`
}

// ManifestCachePath returns $CURIA_HOME/cache/plugins-manifest.json.
func ManifestCachePath(curiaHome string) string {
	return filepath.Join(curiaHome, "cache", "plugins-manifest.json")
}

// LoadManifestCache reads the manifest cache from disk, returning an empty cache
// if missing or corrupt.
func LoadManifestCache(curiaHome string) *ManifestCacheFile {
	empty := &ManifestCacheFile{
		Version: ProtocolVersion,
		Plugins: map[string]ManifestCacheEntry{},
	}
	data, err := os.ReadFile(ManifestCachePath(curiaHome))
	if err != nil {
		return empty
	}
	var cache ManifestCacheFile
	if err := json.Unmarshal(data, &cache); err != nil || cache.Plugins == nil {
		return empty
	}
	if cache.Version == 0 {
		cache.Version = ProtocolVersion
	}
	return &cache
}

// SaveManifestCache atomically persists the manifest cache with 0600 permissions.
func SaveManifestCache(curiaHome string, cache *ManifestCacheFile) error {
	if cache == nil {
		return nil
	}
	if cache.Version == 0 {
		cache.Version = ProtocolVersion
	}
	if cache.Plugins == nil {
		cache.Plugins = map[string]ManifestCacheEntry{}
	}
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return util.AtomicWriteFile(ManifestCachePath(curiaHome), data, 0o600, 0o700)
}

// MatchesPlugin checks whether a cached entry still matches the executable's
// path, mtime_ns, and byte size.
func (e ManifestCacheEntry) MatchesPlugin(p DiscoveredPlugin) bool {
	return e.ExecPath == p.ExecPath && e.MtimeNs == p.MtimeNs && e.Size == p.Size && e.Manifest != nil && !e.Unhealthy
}
