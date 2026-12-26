package registry

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/curia-work/curia/internal/util"
	"golang.org/x/sys/unix"
)

// Worker represents a worker record in registry.json while preserving all unknown JSON fields.
type Worker map[string]any

// String returns a string field or "".
func (w Worker) String(key string) string {
	if w == nil {
		return ""
	}
	v, ok := w[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// Registry represents the full registry.json document.
type Registry struct {
	Focus   string            `json:"focus"`
	Workers map[string]Worker `json:"workers"`
	Extra   map[string]any    `json:"-"`
}

// Store manages flock-synchronized atomic access to registry.json and aliases.
type Store struct {
	Home string
}

// New creates a registry store for the given CURIA_HOME.
func New(home string) *Store {
	return &Store{Home: home}
}

func (s *Store) registryPath() string { return filepath.Join(s.Home, "registry.json") }
func (s *Store) lockPath() string     { return filepath.Join(s.Home, "registry.lock") }
func (s *Store) aliasesPath() string  { return filepath.Join(s.Home, "aliases.json") }

// Resolve maps a renamed worker alias to its current canonical name (with cycle guard).
func (s *Store) Resolve(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	b, err := os.ReadFile(s.aliasesPath())
	if err != nil {
		return name
	}
	var aliases map[string]string
	if json.Unmarshal(b, &aliases) != nil || len(aliases) == 0 {
		return name
	}
	seen := map[string]bool{name: true}
	cur := name
	for {
		next, ok := aliases[cur]
		if !ok || next == "" || seen[next] {
			return cur
		}
		seen[next] = true
		cur = next
	}
}

func parseRegistryBytes(data []byte) (*Registry, error) {
	reg := &Registry{
		Workers: map[string]Worker{},
		Extra:   map[string]any{},
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return reg, nil
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if f, ok := raw["focus"].(string); ok {
		reg.Focus = f
	}
	if wm, ok := raw["workers"].(map[string]any); ok {
		for k, v := range wm {
			if m, ok := v.(map[string]any); ok {
				reg.Workers[k] = Worker(m)
			}
		}
	}
	for k, v := range raw {
		if k != "focus" && k != "workers" {
			reg.Extra[k] = v
		}
	}
	return reg, nil
}

func marshalRegistry(reg *Registry) ([]byte, error) {
	out := map[string]any{}
	for k, v := range reg.Extra {
		out[k] = v
	}
	if reg.Focus == "" {
		out["focus"] = nil
	} else {
		out["focus"] = reg.Focus
	}
	workers := map[string]any{}
	for k, v := range reg.Workers {
		workers[k] = map[string]any(v)
	}
	out["workers"] = workers
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Read loads registry.json without acquiring the write lock.
func (s *Store) Read() (*Registry, error) {
	data, err := os.ReadFile(s.registryPath())
	if err != nil {
		if os.IsNotExist(err) {
			return &Registry{Workers: map[string]Worker{}, Extra: map[string]any{}}, nil
		}
		return nil, err
	}
	return parseRegistryBytes(data)
}

// ReadSpawning reads workers/<name>/spawning.json if present and its spawner PID is alive.
func (s *Store) ReadSpawning(name string) Worker {
	if name == "" {
		return nil
	}
	path := filepath.Join(s.Home, "workers", name, "spawning.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil || m == nil {
		return nil
	}
	if rawPID, ok := m["_spawn_pid"]; ok && rawPID != nil {
		if fpid, ok := rawPID.(float64); ok {
			pid := int(fpid)
			if pid > 0 && !processAlive(pid) {
				_ = os.Remove(path)
				return nil
			}
		}
	}
	return Worker(m)
}

// Lookup returns a worker record, checking spawning.json first when includeSpawning is true.
func (s *Store) Lookup(name string, includeSpawning bool) (Worker, error) {
	name = s.Resolve(name)
	if name == "" {
		return nil, nil
	}
	if includeSpawning {
		if staged := s.ReadSpawning(name); staged != nil {
			return staged, nil
		}
	}
	reg, err := s.Read()
	if err != nil {
		return nil, err
	}
	return reg.Workers[name], nil
}

// Update acquires exclusive flock on registry.lock, loads registry.json, invokes fn,
// and atomically writes registry.json back via temp file + rename.
func (s *Store) Update(fn func(reg *Registry) error) error {
	return s.UpdateAfter(fn, nil)
}

// UpdateAfter behaves like Update, and if afterWrite is non-nil it executes afterWrite
// while STILL holding registry.lock immediately after registry.json has been atomically
// committed (eliminating TOCTOU windows such as removing spawning.json).
func (s *Store) UpdateAfter(fn func(reg *Registry) error, afterWrite func()) error {
	if err := os.MkdirAll(s.Home, 0o755); err != nil {
		return err
	}
	lf, err := os.OpenFile(s.lockPath(), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lf.Close()

	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX); err != nil {
		return fmt.Errorf("flock registry.lock: %w", err)
	}
	defer func() { _ = unix.Flock(int(lf.Fd()), unix.LOCK_UN) }()

	reg, err := s.Read()
	if err != nil {
		return err
	}
	if err := fn(reg); err != nil {
		return err
	}
	data, err := marshalRegistry(reg)
	if err != nil {
		return err
	}
	if err := atomicWrite(s.registryPath(), data, 0o644); err != nil {
		return err
	}
	if afterWrite != nil {
		afterWrite()
	}
	return nil
}

// WriteSpawningLocked atomically writes workers/<name>/spawning.json (caller holds registry lock).
func (s *Store) WriteSpawningLocked(name string, w Worker) error {
	path := filepath.Join(s.Home, "workers", name, "spawning.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(map[string]any(w), "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, append(b, '\n'), 0o644)
}

func processAlive(pid int) bool { return util.PIDAlive(pid) }

func atomicWrite(path string, data []byte, perm os.FileMode) error {
	return util.AtomicWriteFile(path, data, perm, 0o755)
}
