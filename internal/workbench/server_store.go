package workbench

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/curia-work/curia/internal/config"
)

const (
	DefaultLocalHost = "127.0.0.1"
	DefaultLocalPort = 17830
)

// SSHProfileConfig holds SSH connection parameters for a ServerProfile with kind == "ssh".
// JSON field names match desktop/src/types/bridge.ts 1:1.
type SSHProfileConfig struct {
	Alias            string   `json:"alias,omitempty"`
	HostName         string   `json:"hostName"`
	Port             int      `json:"port,omitempty"`
	User             string   `json:"user,omitempty"`
	IdentityFiles    []string `json:"identityFiles,omitempty"`
	ProxyJump        string   `json:"proxyJump,omitempty"`
	RemoteDaemonPort int      `json:"remoteDaemonPort,omitempty"`
	RemoteUDSPath    string   `json:"remoteUdsPath,omitempty"`
	RemoteCuriaHome  string   `json:"remoteCuriaHome,omitempty"`
	AutoStartDaemon  *bool    `json:"autoStartDaemon,omitempty"`
}

// ServerProfile mirrors desktop/src/types/bridge.ts ServerProfile.
type ServerProfile struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Kind        string            `json:"kind"` // "local" | "ssh" | "direct_url" | "demo"
	URL         string            `json:"url,omitempty"`
	Token       string            `json:"token,omitempty"`
	SSH         *SSHProfileConfig `json:"ssh,omitempty"`
	Color       string            `json:"color,omitempty"`
	AutoConnect *bool             `json:"autoConnect,omitempty"`
}

// LocalDaemonInfo mirrors desktop/src/types/bridge.ts LocalDaemonInfo.
type LocalDaemonInfo struct {
	Found bool   `json:"found"`
	URL   string `json:"url"`
	Port  int    `json:"port"`
	Token string `json:"token"`
	PID   *int   `json:"pid,omitempty"`
}

// ServerConnectionResult mirrors desktop/src/types/bridge.ts ServerConnectionResult.
type ServerConnectionResult struct {
	ServerID   string `json:"serverId"`
	Connected  bool   `json:"connected"`
	LocalURL   string `json:"localUrl"`
	WSBaseURL  string `json:"wsBaseUrl"`
	Token      string `json:"token"`
	RemotePort int    `json:"remotePort,omitempty"`
	Error      string `json:"error,omitempty"`
}

// DetectLocalDaemon inspects $CURIA_HOME/{config.json,daemon.json,daemon.token}
// (with an optional explicit daemonURL override such as `--daemon-url`).
func DetectLocalDaemon(curiaHome, daemonURLOverride string) LocalDaemonInfo {
	if curiaHome == "" {
		curiaHome = config.DefaultHome()
	}
	cfg := config.Load(curiaHome)

	host := strings.TrimSpace(cfg.DaemonHost)
	if host == "" {
		host = DefaultLocalHost
	}
	port := cfg.DaemonPort
	if port <= 0 || port > 65535 {
		port = DefaultLocalPort
	}
	daemonURL := fmt.Sprintf("http://%s:%d", host, port)
	var pid *int
	found := false

	daemonJSONPath := filepath.Join(curiaHome, "daemon.json")
	if raw, err := os.ReadFile(daemonJSONPath); err == nil {
		var parsed struct {
			Host string `json:"host"`
			Port int    `json:"port"`
			URL  string `json:"url"`
			PID  *int   `json:"pid"`
		}
		if json.Unmarshal(raw, &parsed) == nil {
			if h := strings.TrimSpace(parsed.Host); h != "" {
				host = h
			}
			if parsed.Port > 0 && parsed.Port <= 65535 {
				port = parsed.Port
			}
			if u := strings.TrimRight(strings.TrimSpace(parsed.URL), "/"); u != "" {
				daemonURL = u
			} else {
				daemonURL = fmt.Sprintf("http://%s:%d", host, port)
			}
			pid = parsed.PID
			found = true
		}
	}

	token := ""
	if rawTok, err := os.ReadFile(filepath.Join(curiaHome, "daemon.token")); err == nil {
		token = strings.TrimSpace(string(rawTok))
	}

	if ov := strings.TrimRight(strings.TrimSpace(daemonURLOverride), "/"); ov != "" {
		if parsed, err := url.Parse(ov); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
			daemonURL = ov
			found = true
			if pStr := parsed.Port(); pStr != "" {
				if p, perr := strconv.Atoi(pStr); perr == nil && p > 0 && p <= 65535 {
					port = p
				}
			}
		}
	}

	return LocalDaemonInfo{
		Found: found,
		URL:   daemonURL,
		Port:  port,
		Token: token,
		PID:   pid,
	}
}

// ResolveInitialProfile selects the default startup server profile.
func ResolveInitialProfile(profiles []ServerProfile, preferredActiveID string) *ServerProfile {
	if len(profiles) == 0 {
		return nil
	}
	cleanPref := strings.TrimSpace(preferredActiveID)
	if cleanPref != "" && cleanPref != "all" {
		for i := range profiles {
			if profiles[i].ID == cleanPref {
				p := profiles[i]
				return &p
			}
		}
	}
	for i := range profiles {
		if profiles[i].Kind == "local" && (profiles[i].AutoConnect == nil || *profiles[i].AutoConnect) {
			p := profiles[i]
			return &p
		}
	}
	for i := range profiles {
		if profiles[i].AutoConnect == nil || *profiles[i].AutoConnect {
			p := profiles[i]
			return &p
		}
	}
	p := profiles[0]
	return &p
}

// ServerStore provides thread-safe, atomic 0600 persistence for servers.json and active-server.json
// (supporting both JSON array and {"profiles": [...]} formats).
type ServerStore struct {
	mu                sync.Mutex
	filePath          string
	activeFilePath    string
	curiaHome         string
	daemonURLOverride string
}

// NewServerStore creates a ServerStore rooted at storageDir (defaults to curiaHome).
func NewServerStore(storageDir, curiaHome string) *ServerStore {
	if curiaHome == "" {
		curiaHome = config.DefaultHome()
	}
	if storageDir == "" {
		storageDir = curiaHome
	}
	return &ServerStore{
		filePath:       filepath.Join(storageDir, "servers.json"),
		activeFilePath: filepath.Join(storageDir, "active-server.json"),
		curiaHome:      curiaHome,
	}
}

// SetDaemonURLOverride configures an explicit local daemon URL override (e.g. from `curia ui --daemon-url`).
func (s *ServerStore) SetDaemonURLOverride(u string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.daemonURLOverride = strings.TrimSpace(u)
}

// DetectLocal returns local daemon metadata using this store's curiaHome and override.
func (s *ServerStore) DetectLocal() LocalDaemonInfo {
	s.mu.Lock()
	home := s.curiaHome
	ov := s.daemonURLOverride
	s.mu.Unlock()
	return DetectLocalDaemon(home, ov)
}

// List returns all valid server profiles from servers.json, supporting both top-level array
// `[...]` and object `{"profiles": [...]}` formats. Falls back to the default local profile
// if the file is absent or malformed.
func (s *ServerStore) List() []ServerProfile {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

func (s *ServerStore) listLocked() []ServerProfile {
	raw, err := os.ReadFile(s.filePath)
	if err != nil {
		return s.defaultProfilesLocked()
	}
	profiles, ok := parseServersJSON(raw)
	if !ok {
		return s.defaultProfilesLocked()
	}
	return profiles
}

func parseServersJSON(raw []byte) ([]ServerProfile, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, false
	}

	var items []ServerProfile
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, false
		}
	case '{':
		var wrapper struct {
			Profiles json.RawMessage `json:"profiles"`
		}
		if err := json.Unmarshal(raw, &wrapper); err != nil || len(wrapper.Profiles) == 0 {
			return nil, false
		}
		if err := json.Unmarshal(wrapper.Profiles, &items); err != nil {
			return nil, false
		}
	default:
		return nil, false
	}

	valid := make([]ServerProfile, 0, len(items))
	for _, p := range items {
		if strings.TrimSpace(p.ID) == "" || strings.TrimSpace(p.Name) == "" {
			continue
		}
		valid = append(valid, p)
	}
	return valid, true
}

func (s *ServerStore) defaultProfilesLocked() []ServerProfile {
	local := DetectLocalDaemon(s.curiaHome, s.daemonURLOverride)
	auto := true
	return []ServerProfile{
		{
			ID:          "local",
			Name:        "Local Daemon",
			Kind:        "local",
			URL:         local.URL,
			Token:       local.Token,
			Color:       "#22c55e",
			AutoConnect: &auto,
		},
	}
}

// GetActiveServerID reads active-server.json, returning "" if absent, malformed, or "all".
func (s *ServerStore) GetActiveServerID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getActiveServerIDLocked()
}

func (s *ServerStore) getActiveServerIDLocked() string {
	raw, err := os.ReadFile(s.activeFilePath)
	if err != nil {
		return ""
	}
	var parsed struct {
		ActiveServerID string `json:"activeServerId"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ""
	}
	clean := strings.TrimSpace(parsed.ActiveServerID)
	if clean == "" || clean == "all" {
		return ""
	}
	return clean
}

// SetActiveServerID persists active-server.json atomically (0600), or deletes it when empty/"all".
func (s *ServerStore) SetActiveServerID(serverID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setActiveServerIDLocked(serverID)
}

func (s *ServerStore) setActiveServerIDLocked(serverID string) error {
	clean := strings.TrimSpace(serverID)
	if clean == "" || clean == "all" {
		err := os.Remove(s.activeFilePath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	payload, err := json.MarshalIndent(map[string]string{"activeServerId": clean}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeFileAtomic0600(s.activeFilePath, payload)
}

// Save upserts profile by ID and persists servers.json atomically with 0600 permissions.
func (s *ServerStore) Save(profile ServerProfile) ([]ServerProfile, error) {
	if strings.TrimSpace(profile.ID) == "" {
		return nil, errors.New("server profile id is required")
	}
	if strings.TrimSpace(profile.Name) == "" {
		return nil, errors.New("server profile name is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	list := s.listLocked()
	replaced := false
	for i := range list {
		if list[i].ID == profile.ID {
			list[i] = profile
			replaced = true
			break
		}
	}
	if !replaced {
		list = append(list, profile)
	}
	if err := s.writeLocked(list); err != nil {
		return nil, err
	}
	return list, nil
}

// Remove deletes the profile matching serverID and clears active-server.json if it referenced serverID.
func (s *ServerStore) Remove(serverID string) ([]ServerProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cur := s.listLocked()
	next := make([]ServerProfile, 0, len(cur))
	for _, p := range cur {
		if p.ID != serverID {
			next = append(next, p)
		}
	}
	if err := s.writeLocked(next); err != nil {
		return nil, err
	}
	if s.getActiveServerIDLocked() == serverID {
		_ = s.setActiveServerIDLocked("")
	}
	return next, nil
}

func (s *ServerStore) writeLocked(profiles []ServerProfile) error {
	if profiles == nil {
		profiles = []ServerProfile{}
	}
	data, err := json.MarshalIndent(profiles, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic0600(s.filePath, data)
}

func writeFileAtomic0600(targetPath string, data []byte) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	// os.CreateTemp creates a unique file with O_CREATE|O_EXCL and mode 0600,
	// preventing temp-file collisions and symlink-following attacks.
	f, err := os.CreateTemp(dir, filepath.Base(targetPath)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	cleanup = false
	_ = os.Chmod(targetPath, 0o600)
	return nil
}
