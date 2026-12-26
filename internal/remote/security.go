package remote

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"strings"
	"sync"
)

var (
	ErrUnauthorized   = errors.New("unauthorized")
	ErrWorkerMismatch = errors.New("worker mismatch")
	ErrMethodDenied   = errors.New("method not allowed")
)

// AuthGate enforces docs/contracts/remote-host-mux-v1.md §4.1 per-worker isolation on Channel 1:
// - Per-worker 256-bit random token verified with subtle.ConstantTimeCompare
// - Strict (host, worker) ownership binding
// - Strict RPC method and hook-event allowlist
// - Cross-worker impersonation (params.name / params.owner mismatch) rejected
type AuthGate struct {
	hostKey string
	mu      sync.RWMutex
	tokens  map[string]string // worker -> active token
}

// NewAuthGate creates an AuthGate bound to hostKey.
func NewAuthGate(hostKey string) *AuthGate {
	return &AuthGate{
		hostKey: hostKey,
		tokens:  map[string]string{},
	}
}

// HostKey returns the canonical host key this gate is bound to.
func (g *AuthGate) HostKey() string {
	return g.hostKey
}

// RegisterWorker registers or updates a worker's active token on this host.
func (g *AuthGate) RegisterWorker(worker, token string) error {
	if err := ValidateWorkerName(worker); err != nil {
		return err
	}
	if strings.TrimSpace(token) == "" {
		return errors.New("worker token must not be empty")
	}
	g.mu.Lock()
	g.tokens[worker] = token
	g.mu.Unlock()
	return nil
}

// RotateWorker generates and installs a fresh 256-bit token for worker on this host.
func (g *AuthGate) RotateWorker(worker string) (string, error) {
	if err := ValidateWorkerName(worker); err != nil {
		return "", err
	}
	tok, err := GenerateWorkerToken()
	if err != nil {
		return "", err
	}
	g.mu.Lock()
	g.tokens[worker] = tok
	g.mu.Unlock()
	return tok, nil
}

// RevokeWorker immediately revokes a worker's token in memory.
func (g *AuthGate) RevokeWorker(worker string) {
	g.mu.Lock()
	delete(g.tokens, worker)
	g.mu.Unlock()
}

// Workers returns a snapshot list of registered worker names on this host.
func (g *AuthGate) Workers() []string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]string, 0, len(g.tokens))
	for w := range g.tokens {
		out = append(out, w)
	}
	return out
}

// AuthorizeFrame validates every inbound r2l Channel 1 frame against the security contract.
func (g *AuthGate) AuthorizeFrame(frame *MuxFrame) error {
	if frame == nil {
		return fmt.Errorf("%w: nil frame", ErrUnauthorized)
	}
	if frame.V != ProtocolVersion {
		return fmt.Errorf("%w: unsupported protocol version %d", ErrUnauthorized, frame.V)
	}
	if !AllowedRemoteMethods[frame.Method] {
		return fmt.Errorf("%w: %q", ErrMethodDenied, frame.Method)
	}

	// Host-level heartbeats / health pings from `curia remote-agent` itself are authenticated
	// by the SSH Channel 1 session when worker is empty.
	if (frame.Method == "agent.heartbeat" || frame.Method == "health.ping") && frame.Worker == "" {
		return nil
	}

	if err := ValidateWorkerName(frame.Worker); err != nil {
		return fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}

	g.mu.RLock()
	expected, ok := g.tokens[frame.Worker]
	g.mu.RUnlock()
	if !ok || expected == "" {
		return fmt.Errorf("%w: worker %q not registered on host %s", ErrUnauthorized, frame.Worker, g.hostKey)
	}
	if frame.Token == "" || subtle.ConstantTimeCompare([]byte(frame.Token), []byte(expected)) != 1 {
		return fmt.Errorf("%w: invalid token for worker %q", ErrUnauthorized, frame.Worker)
	}

	p := frame.Params
	// Enforce worker identity binding across all target fields.
	if p != nil {
		if targetName, ok := p["name"].(string); ok && targetName != "" && targetName != frame.Worker {
			return fmt.Errorf("%w: param name %q != authenticated worker %q", ErrWorkerMismatch, targetName, frame.Worker)
		}
		if targetWorker, ok := p["worker"].(string); ok && targetWorker != "" && targetWorker != frame.Worker {
			return fmt.Errorf("%w: param worker %q != authenticated worker %q", ErrWorkerMismatch, targetWorker, frame.Worker)
		}
		if owner, ok := p["owner"].(string); ok && owner != "" && owner != "worker:"+frame.Worker {
			return fmt.Errorf("%w: param owner %q != worker:%s", ErrWorkerMismatch, owner, frame.Worker)
		}
	}

	// Enforce strict hook event allowlist (reject secretary-* and privileged hooks).
	if frame.Method == "hook" {
		ev, _ := p["event"].(string)
		if !AllowedRemoteHookEvents[ev] {
			return fmt.Errorf("%w: hook event %q not allowed from remote worker", ErrMethodDenied, ev)
		}
	}

	return nil
}
