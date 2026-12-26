package remote

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

const (
	// ProtocolID is the frozen contract identifier from docs/contracts/remote-host-mux-v1.md.
	ProtocolID = "curia.remote.host-mux.v1"
	// ProtocolVersion is the wire envelope version for Channel 1 NDJSON frames.
	ProtocolVersion = 1
	// MaxFrameBytes is the 2 MiB hard cap per Channel 1 NDJSON frame (§4).
	MaxFrameBytes = 2 * 1024 * 1024
	// DefaultRemoteDirName is the remote state directory under $HOME.
	DefaultRemoteDirName = ".curia-remote"
	// DefaultRemoteTmuxSession is the default tmux session name on remote hosts.
	DefaultRemoteTmuxSession = "curia-remote"
)

var workerNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// AllowedRemoteMethods is the strict Channel 1 RPC allowlist per docs/contracts/remote-host-mux-v1.md §4.1.
var AllowedRemoteMethods = map[string]bool{
	"report":           true,
	"hook":             true,
	"watch.subscribe":  true,
	"watch.ack":        true,
	"watch.cancel":     true,
	"statusline.query": true,
	"statusline":       true,
	"agent.heartbeat":  true,
	"health.ping":      true,
}

// AllowedRemoteHookEvents is the strict hook event allowlist from remote workers (§4.1).
var AllowedRemoteHookEvents = map[string]bool{
	"agent-start":  true,
	"agent-prompt": true,
	"agent-stop":   true,
	"agent-exit":   true,
}

// ValidateWorkerName ensures worker is a safe single path component matching ^[a-z0-9][a-z0-9_-]*$.
func ValidateWorkerName(name string) error {
	if !workerNameRe.MatchString(name) {
		return fmt.Errorf("invalid worker name %q: must match %s", name, workerNameRe.String())
	}
	return nil
}

// GenerateWorkerToken generates a 256-bit cryptographically random URL-safe token.
func GenerateWorkerToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// WriteSecretFile atomically writes content to path with exact mode (e.g. 0600) from creation,
// eliminating any umask race window.
func WriteSecretFile(path string, content []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%s.tmp", filepath.Base(path), hex.EncodeToString(rb[:])))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_ = f.Chmod(mode)
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// MuxFrame is the bidirectional NDJSON envelope carried over Channel 1 (curia.remote.host-mux.v1 §4.2)
// and between remote worker CLIs and `curia remote-agent` over `~/.curia-remote/agent.sock`.
type MuxFrame struct {
	V          int            `json:"v"`
	StreamID   uint64         `json:"stream_id"`
	Dir        string         `json:"dir"`                  // "r2l" | "l2r"
	Kind       string         `json:"kind,omitempty"`       // "response" | "stream_event" | "stream_end" | "host_cmd"
	Worker     string         `json:"worker,omitempty"`
	Token      string         `json:"token,omitempty"`
	Method     string         `json:"method,omitempty"`
	Params     map[string]any `json:"params,omitempty"`
	OK         bool           `json:"ok,omitempty"`
	ReturnCode int            `json:"returncode,omitempty"`
	Stdout     string         `json:"stdout,omitempty"`
	Stderr     string         `json:"stderr,omitempty"`
	Error      string         `json:"error,omitempty"`
	Payload    map[string]any `json:"payload,omitempty"`
}

// BinaryMeta is stored in `~/.curia-remote/bin/curia.meta.json` per §3.1.
type BinaryMeta struct {
	Version  string `json:"version"`
	GitSHA   string `json:"git_sha,omitempty"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	SHA256   string `json:"sha256"`
	Protocol string `json:"protocol"`
}
