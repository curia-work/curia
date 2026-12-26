package remote

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// DialOptions customizes SSH authentication, known_hosts verification, and ProxyJump dialing.
type DialOptions struct {
	SSHConfig          *SSHConfig
	ExtraAuthMethods   []ssh.AuthMethod
	HostKeyCallback    ssh.HostKeyCallback // overrides StrictHostKeyChecking / known_hosts when set
	DisableSSHAgent    bool
	PrivateKeyPass     func(path string) ([]byte, error)
	MaxProxyJumpDepth  int
}

// sshConnBundle holds the final ssh.Client plus any intermediate jump clients & agent sockets
// that must be closed when the outer connection closes.
type sshConnBundle struct {
	Client  *ssh.Client
	closers []func() error
	mu      sync.Mutex
	closed  bool
}

func (b *sshConnBundle) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	closers := append([]func() error(nil), b.closers...)
	client := b.Client
	b.mu.Unlock()

	var firstErr error
	if client != nil {
		if err := client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	// Close in reverse order (innermost jump hop first, agent socket last).
	for i := len(closers) - 1; i >= 0; i-- {
		if err := closers[i](); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// DialSSH connects to target using OpenSSH config (~/.ssh/config), SSH_AUTH_SOCK agent,
// private key files, known_hosts verification, and multi-hop ProxyJump chains.
func DialSSH(ctx context.Context, target string, opts DialOptions) (*sshConnBundle, ResolvedSSHConfig, error) {
	cfg := opts.SSHConfig
	if cfg == nil {
		cfg = LoadDefaultSSHConfig()
	}
	resolved, err := cfg.Resolve(target)
	if err != nil {
		return nil, ResolvedSSHConfig{}, err
	}
	maxDepth := opts.MaxProxyJumpDepth
	if maxDepth <= 0 {
		maxDepth = 4
	}
	bundle, err := dialResolved(ctx, cfg, resolved, opts, maxDepth)
	if err != nil {
		return nil, resolved, err
	}
	return bundle, resolved, nil
}

func dialResolved(ctx context.Context, cfg *SSHConfig, resolved ResolvedSSHConfig, opts DialOptions, depthLeft int) (*sshConnBundle, error) {
	if depthLeft < 0 {
		return nil, errors.New("ProxyJump chain exceeded maximum depth")
	}

	authMethods, agentClosers := buildAuthMethods(resolved, opts)
	if len(authMethods) == 0 {
		for _, cl := range agentClosers {
			_ = cl()
		}
		return nil, fmt.Errorf("no SSH authentication methods available for %s", resolved.Alias)
	}

	hkCallback, err := buildHostKeyCallback(resolved, opts)
	if err != nil {
		for _, cl := range agentClosers {
			_ = cl()
		}
		return nil, err
	}

	clientCfg := &ssh.ClientConfig{
		User:            resolved.User,
		Auth:            authMethods,
		HostKeyCallback: hkCallback,
		Timeout:         resolved.ConnectTimeout,
	}

	bundle := &sshConnBundle{closers: agentClosers}
	cleanupOnErr := func(err error) (*sshConnBundle, error) {
		_ = bundle.Close()
		return nil, err
	}

	var rawConn net.Conn
	if len(resolved.ProxyJump) > 0 {
		// Dial through each ProxyJump hop sequentially.
		var curClient *ssh.Client
		for i, hop := range resolved.ProxyJump {
			hopResolved, err := cfg.Resolve(hop.Raw)
			if err != nil {
				return cleanupOnErr(fmt.Errorf("resolve ProxyJump hop %q: %w", hop.Raw, err))
			}
			// Prevent recursive ProxyJump loops on the same hop.
			hopResolved.ProxyJump = nil
			if i == 0 {
				hopBundle, err := dialResolved(ctx, cfg, hopResolved, opts, depthLeft-1)
				if err != nil {
					return cleanupOnErr(fmt.Errorf("dial ProxyJump hop %q: %w", hop.Raw, err))
				}
				bundle.closers = append(bundle.closers, hopBundle.Close)
				curClient = hopBundle.Client
			} else {
				hopConn, err := dialViaSSHClient(ctx, curClient, hopResolved.Address())
				if err != nil {
					return cleanupOnErr(fmt.Errorf("tunnel to ProxyJump hop %q: %w", hop.Raw, err))
				}
				hopAuth, hopClosers := buildAuthMethods(hopResolved, opts)
				bundle.closers = append(bundle.closers, hopClosers...)
				hopHK, err := buildHostKeyCallback(hopResolved, opts)
				if err != nil {
					_ = hopConn.Close()
					return cleanupOnErr(err)
				}
				c, chans, reqs, err := newClientConnWithContext(ctx, hopConn, hopResolved.Address(), &ssh.ClientConfig{
					User:            hopResolved.User,
					Auth:            hopAuth,
					HostKeyCallback: hopHK,
					Timeout:         hopResolved.ConnectTimeout,
				})
				if err != nil {
					_ = hopConn.Close()
					return cleanupOnErr(fmt.Errorf("SSH handshake on ProxyJump hop %q: %w", hop.Raw, err))
				}
				nextClient := ssh.NewClient(c, chans, reqs)
				bundle.closers = append(bundle.closers, nextClient.Close)
				curClient = nextClient
			}
		}
		rawConn, err = dialViaSSHClient(ctx, curClient, resolved.Address())
		if err != nil {
			return cleanupOnErr(fmt.Errorf("ProxyJump dial target %s: %w", resolved.Address(), err))
		}
	} else {
		dialer := &net.Dialer{Timeout: resolved.ConnectTimeout}
		rawConn, err = dialer.DialContext(ctx, "tcp", resolved.Address())
		if err != nil {
			return cleanupOnErr(fmt.Errorf("dial %s: %w", resolved.Address(), err))
		}
	}

	c, ch, rq, err := newClientConnWithContext(ctx, rawConn, resolved.Address(), clientCfg)
	if err != nil {
		_ = rawConn.Close()
		return cleanupOnErr(fmt.Errorf("ssh handshake %s: %w", resolved.Address(), err))
	}

	bundle.Client = ssh.NewClient(c, ch, rq)
	return bundle, nil
}

func dialViaSSHClient(ctx context.Context, client *ssh.Client, addr string) (net.Conn, error) {
	if ctx == nil {
		return client.Dial("tcp", addr)
	}
	type dialRes struct {
		conn net.Conn
		err  error
	}
	resCh := make(chan dialRes, 1)
	go func() {
		c, err := client.Dial("tcp", addr)
		resCh <- dialRes{conn: c, err: err}
	}()
	select {
	case r := <-resCh:
		return r.conn, r.err
	case <-ctx.Done():
		_ = client.Close()
		r := <-resCh
		if r.conn != nil {
			_ = r.conn.Close()
		}
		return nil, ctx.Err()
	}
}

func newClientConnWithContext(ctx context.Context, rawConn net.Conn, addr string, cfg *ssh.ClientConfig) (ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request, error) {
	type handshakeRes struct {
		c     ssh.Conn
		chans <-chan ssh.NewChannel
		reqs  <-chan *ssh.Request
		err   error
	}
	hCh := make(chan handshakeRes, 1)
	go func() {
		c, ch, rq, herr := ssh.NewClientConn(rawConn, addr, cfg)
		hCh <- handshakeRes{c: c, chans: ch, reqs: rq, err: herr}
	}()
	if ctx == nil {
		hr := <-hCh
		return hr.c, hr.chans, hr.reqs, hr.err
	}
	select {
	case hr := <-hCh:
		return hr.c, hr.chans, hr.reqs, hr.err
	case <-ctx.Done():
		_ = rawConn.Close()
		<-hCh
		return nil, nil, nil, ctx.Err()
	}
}

func buildAuthMethods(resolved ResolvedSSHConfig, opts DialOptions) ([]ssh.AuthMethod, []func() error) {
	var methods []ssh.AuthMethod
	var closers []func() error

	if len(opts.ExtraAuthMethods) > 0 {
		methods = append(methods, opts.ExtraAuthMethods...)
	}

	// 1. SSH_AUTH_SOCK ssh-agent authentication.
	if !opts.DisableSSHAgent {
		if sock := strings.TrimSpace(os.Getenv("SSH_AUTH_SOCK")); sock != "" {
			if conn, err := net.Dial("unix", sock); err == nil {
				agClient := agent.NewClient(conn)
				methods = append(methods, ssh.PublicKeysCallback(agClient.Signers))
				closers = append(closers, conn.Close)
			}
		}
	}

	// 2. Configured IdentityFile entries, plus OpenSSH defaults if none specified.
	keyFiles := append([]string(nil), resolved.IdentityFiles...)
	if len(keyFiles) == 0 {
		if home, err := os.UserHomeDir(); err == nil {
			for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
				keyFiles = append(keyFiles, filepath.Join(home, ".ssh", name))
			}
		}
	}
	var signers []ssh.Signer
	seen := map[string]bool{}
	for _, kf := range keyFiles {
		if kf == "" || seen[kf] {
			continue
		}
		seen[kf] = true
		pemBytes, err := os.ReadFile(kf)
		if err != nil {
			continue
		}
		signer, err := ssh.ParsePrivateKey(pemBytes)
		if err != nil {
			var passErr *ssh.PassphraseMissingError
			if errors.As(err, &passErr) && opts.PrivateKeyPass != nil {
				if pass, perr := opts.PrivateKeyPass(kf); perr == nil {
					signer, err = ssh.ParsePrivateKeyWithPassphrase(pemBytes, pass)
				}
			}
		}
		if err == nil && signer != nil {
			signers = append(signers, signer)
		}
	}
	if len(signers) > 0 {
		methods = append(methods, ssh.PublicKeys(signers...))
	}
	return methods, closers
}

func buildHostKeyCallback(resolved ResolvedSSHConfig, opts DialOptions) (ssh.HostKeyCallback, error) {
	if opts.HostKeyCallback != nil {
		return opts.HostKeyCallback, nil
	}
	mode := strings.ToLower(strings.TrimSpace(resolved.StrictHostKeyChecking))
	if mode == "no" {
		return ssh.InsecureIgnoreHostKey(), nil
	}

	var existing []string
	for _, p := range resolved.UserKnownHostsFiles {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			existing = append(existing, p)
		}
	}

	if mode == "accept-new" {
		targetFile := ""
		if len(resolved.UserKnownHostsFiles) > 0 {
			targetFile = resolved.UserKnownHostsFiles[0]
		}
		return acceptNewHostKeyCallback(existing, targetFile), nil
	}

	// Default strict ("yes" / "ask"): require match in known_hosts.
	if len(existing) == 0 {
		return nil, fmt.Errorf("StrictHostKeyChecking=%s but no known_hosts file found (%v)", mode, resolved.UserKnownHostsFiles)
	}
	cb, err := knownhosts.New(existing...)
	if err != nil {
		return nil, fmt.Errorf("load known_hosts: %w", err)
	}
	return cb, nil
}

func acceptNewHostKeyCallback(existing []string, writeFile string) ssh.HostKeyCallback {
	var mu sync.Mutex
	return func(hostname string, remoteAddr net.Addr, key ssh.PublicKey) error {
		mu.Lock()
		defer mu.Unlock()
		if len(existing) > 0 {
			cb, err := knownhosts.New(existing...)
			if err == nil {
				err = cb(hostname, remoteAddr, key)
				if err == nil {
					return nil
				}
				var keyErr *knownhosts.KeyError
				if errors.As(err, &keyErr) && len(keyErr.Want) > 0 {
					// Key mismatch (potential MITM) MUST still be rejected!
					return err
				}
			}
		}
		if writeFile == "" {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(writeFile), 0o700); err != nil {
			return err
		}
		line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key) + "\n"
		f, err := os.OpenFile(writeFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, werr := f.WriteString(line)
		_ = f.Close()
		if werr != nil {
			return werr
		}
		// Include writeFile in existing list for subsequent checks.
		found := false
		for _, p := range existing {
			if p == writeFile {
				found = true
				break
			}
		}
		if !found {
			existing = append(existing, writeFile)
		}
		return nil
	}
}
