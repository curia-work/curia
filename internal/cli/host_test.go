package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// miniSSHServer is a lightweight in-process SSH + SFTP server for pure-Go
// end-to-end testing of `curia host check`, `curia host-check`, and `curia host sync`.
type miniSSHServer struct {
	Addr          string
	ClientKeyPath string
	RemoteHome    string
	RestrictedBin string
	ln            net.Listener
	wg            sync.WaitGroup
}

func startMiniSSHServer(t *testing.T, remoteHome, restrictedBin string) *miniSSHServer {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshClientPub, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatal(err)
	}
	keyBlock, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(keyBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, pub ssh.PublicKey) (*ssh.Permissions, error) {
			if string(pub.Marshal()) == string(sshClientPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unauthorized")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &miniSSHServer{
		Addr:          ln.Addr().String(),
		ClientKeyPath: keyPath,
		RemoteHome:    remoteHome,
		RestrictedBin: restrictedBin,
		ln:            ln,
	}
	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.wg.Add(1)
			go func(c net.Conn) {
				defer srv.wg.Done()
				defer c.Close()
				sConn, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				defer sConn.Close()
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						continue
					}
					go srv.handleSession(ch, chReqs)
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		srv.wg.Wait()
	})
	return srv
}

func (s *miniSSHServer) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		switch req.Type {
		case "subsystem":
			if len(req.Payload) >= 4 {
				ln := binary.BigEndian.Uint32(req.Payload[:4])
				if int(4+ln) <= len(req.Payload) && string(req.Payload[4:4+ln]) == "sftp" {
					_ = req.Reply(true, nil)
					server, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(s.RemoteHome))
					if err == nil {
						_ = server.Serve()
						_ = server.Close()
					}
					return
				}
			}
			_ = req.Reply(false, nil)
		case "exec":
			if len(req.Payload) < 4 {
				_ = req.Reply(false, nil)
				return
			}
			clen := binary.BigEndian.Uint32(req.Payload[:4])
			if int(4+clen) > len(req.Payload) {
				_ = req.Reply(false, nil)
				return
			}
			cmdline := string(req.Payload[4 : 4+clen])
			_ = req.Reply(true, nil)

			pathEnv := s.RestrictedBin
			if pathEnv == "" {
				pathEnv = "/usr/bin:/bin"
			}
			cmd := exec.Command("/bin/sh", "-c", cmdline)
			cmd.Dir = s.RemoteHome
			cmd.Env = []string{
				"HOME=" + s.RemoteHome,
				"USER=testuser",
				"PATH=" + pathEnv,
			}
			cmd.Stdin = ch
			cmd.Stdout = ch
			cmd.Stderr = ch.Stderr()
			rc := uint32(0)
			if err := cmd.Run(); err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					rc = uint32(ee.ExitCode())
				} else {
					rc = 1
				}
			}
			var status [4]byte
			binary.BigEndian.PutUint32(status[:], rc)
			_, _ = ch.SendRequest("exit-status", false, status[:])
			return
		default:
			_ = req.Reply(false, nil)
		}
	}
}

func TestHostCLICrudAndSSHConfigResolution(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	sshDir := filepath.Join(t.TempDir(), ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sshCfgPath := filepath.Join(sshDir, "config")
	sshCfgText := `
Host gpu-box
  HostName 10.10.20.30
  User mlops
  Port 2222
  IdentityFile ~/.ssh/id_gpu
  ProxyJump bastion.example:2200
  StrictHostKeyChecking accept-new
`
	if err := os.WriteFile(sshCfgPath, []byte(sshCfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en","worker_model":"claude-sonnet-5-5"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := makeZeroPythonEnv(t, home)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "PYTHON_FORBIDDEN") {
			t.Fatalf("command %v unexpectedly invoked Python: %s", args, string(out))
		}
		return string(out), err
	}

	// 1. Empty list works.
	out, err := run("host", "list", "--ssh-config", sshCfgPath)
	if err != nil || !strings.Contains(out, "No remote hosts configured") {
		t.Fatalf("host list empty: err=%v out=%q", err, out)
	}

	// 2. Add simple alias and rich alias with port/identity/env.
	if out, err := run("host", "add", "gpu", "gpu-box", "--tmux-session", "gpu-tmux", "--env", "FOO=bar", "--json"); err != nil {
		t.Fatalf("host add gpu: err=%v out=%s", err, out)
	}
	if out, err := run("host", "add", "dev", "alice@dev.example.org", "--port", "2201"); err != nil {
		t.Fatalf("host add dev: err=%v out=%s", err, out)
	}

	// 3. Duplicate alias rejected without --force; allowed with --force.
	if _, err := run("host", "add", "dev", "bob@dev.example.org"); err == nil {
		t.Fatalf("expected duplicate alias rejection without --force")
	}
	if out, err := run("host", "add", "dev", "bob@dev.example.org", "--force"); err != nil {
		t.Fatalf("host add --force failed: err=%v out=%s", err, out)
	}

	// 4. Security validation: option injection and protected CURIA_* env vars rejected.
	for _, badArgs := range [][]string{
		{"host", "add", "evil", "-oProxyCommand=id"},
		{"host", "add", "Bad Alias!", "user@host"},
		{"host", "add", "ok", "user@host", "--port", "99999"},
		{"host", "add", "ok", "user@host", "--env", "CURIA_BRIDGE_TOKEN=steal"},
	} {
		if _, err := run(badArgs...); err == nil {
			t.Fatalf("expected validation error for %v", badArgs)
		}
	}

	// 5. `host show gpu --json` merges config.json + ~/.ssh/config via internal/remote!
	out, err = run("host", "show", "gpu", "--ssh-config", sshCfgPath, "--json")
	if err != nil {
		t.Fatalf("host show gpu: err=%v out=%s", err, out)
	}
	var view ResolvedHostView
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatalf("invalid host show JSON: %v\n%s", err, out)
	}
	if view.Alias != "gpu" || view.HostName != "10.10.20.30" || view.User != "mlops" || view.Port != 2222 || view.TmuxSession != "gpu-tmux" {
		t.Fatalf("unexpected resolved view: %+v", view)
	}
	if len(view.ProxyJump) != 1 || view.ProxyJump[0] != "bastion.example:2200" {
		t.Fatalf("ProxyJump not resolved from ssh config: %+v", view.ProxyJump)
	}

	// 6. `host list --json` returns both aliases sorted.
	out, err = run("host", "list", "--ssh-config", sshCfgPath, "--json")
	if err != nil {
		t.Fatalf("host list --json: err=%v out=%s", err, out)
	}
	var listRes struct {
		Hosts []ResolvedHostView `json:"hosts"`
	}
	if err := json.Unmarshal([]byte(out), &listRes); err != nil || len(listRes.Hosts) != 2 || listRes.Hosts[0].Alias != "dev" || listRes.Hosts[1].Alias != "gpu" {
		t.Fatalf("unexpected host list JSON: err=%v res=%+v", err, listRes)
	}

	// 7. `host remove` deletes alias and preserves unrelated config.json keys.
	if out, err := run("host", "remove", "dev", "--json"); err != nil {
		t.Fatalf("host remove dev: err=%v out=%s", err, out)
	}
	if _, err := run("host", "remove", "dev"); err == nil {
		t.Fatalf("expected error removing non-existent alias")
	}
	rawCfgBytes, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawCfgBytes), `"worker_model": "claude-sonnet-5-5"`) {
		t.Fatalf("host add/remove clobbered unrelated config.json keys: %s", string(rawCfgBytes))
	}
}

func TestHostCheckAndSyncEndToEndZeroPython(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	remoteHome := t.TempDir()
	workDir := filepath.Join(remoteHome, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create a restricted remote PATH containing ONLY POSIX sh utilities + fake tmux/git/agy (NO python3!).
	remoteBin := filepath.Join(t.TempDir(), "rbin")
	if err := os.MkdirAll(remoteBin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, sysTool := range []string{"sh", "uname", "head", "id"} {
		if p, err := exec.LookPath(sysTool); err == nil {
			_ = os.Symlink(p, filepath.Join(remoteBin, sysTool))
		}
	}
	writeStubTool := func(name, ver string) {
		p := filepath.Join(remoteBin, name)
		body := fmt.Sprintf("#!/bin/sh\necho %q\n", ver)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeStubTool("tmux", "tmux 3.4")
	writeStubTool("git", "git version 2.45.0")
	writeStubTool("agy", "agy 1.7.0")
	writeStubTool("claude", "claude 2.0.0")

	srv := startMiniSSHServer(t, remoteHome, remoteBin)
	host, port, _ := net.SplitHostPort(srv.Addr)

	sshCfgPath := filepath.Join(t.TempDir(), "ssh_config")
	sshCfgText := fmt.Sprintf(`Host test-remote
  HostName %s
  Port %s
  User testuser
  IdentityFile %s
  StrictHostKeyChecking no
`, host, port, srv.ClientKeyPath)
	if err := os.WriteFile(sshCfgPath, []byte(sshCfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	env := makeZeroPythonEnv(t, home)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "PYTHON_FORBIDDEN") {
			t.Fatalf("command %v unexpectedly invoked Python: %s", args, string(out))
		}
		return string(out), err
	}

	// Register alias and run `curia host check` + top-level `curia host-check`!
	if out, err := run("host", "add", "rem", "test-remote"); err != nil {
		t.Fatalf("host add rem: err=%v out=%s", err, out)
	}

	out, err := run("host", "check", "rem", "--dir", workDir, "--ssh-config", sshCfgPath, "--json")
	if err != nil {
		t.Fatalf("host check --json failed: err=%v\n%s", err, out)
	}
	var chk HostCheckResult
	if err := json.Unmarshal([]byte(out), &chk); err != nil {
		t.Fatalf("invalid host check JSON: %v\n%s", err, out)
	}
	if !chk.OK || !chk.HomeWritable || !chk.Tools["tmux"].Found || !chk.Tools["git"].Found || !chk.Tools["agy"].Found {
		t.Fatalf("unexpected host check result: %+v", chk)
	}
	if chk.Dir == nil || !chk.Dir.Exists || !chk.Dir.Writable {
		t.Fatalf("expected writable workDir, got %+v", chk.Dir)
	}
	if chk.OS != runtime.GOOS || chk.Arch != runtime.GOARCH {
		t.Fatalf("unexpected platform %s/%s, want %s/%s", chk.OS, chk.Arch, runtime.GOOS, runtime.GOARCH)
	}

	// Top-level `curia host-check` routes natively without Python and prints READY.
	outText, err := run("host-check", "rem", "--dir", workDir, "--ssh-config", sshCfgPath)
	if err != nil || !strings.Contains(outText, "READY") || !strings.Contains(outText, "tmux 3.4") {
		t.Fatalf("host-check text output failed: err=%v\n%s", err, outText)
	}

	// Missing directory causes non-zero exit + NOT READY.
	outFail, errFail := run("host-check", "rem", "--dir", filepath.Join(remoteHome, "does-not-exist"), "--ssh-config", sshCfgPath)
	if errFail == nil || !strings.Contains(outFail, "NOT READY") {
		t.Fatalf("expected NOT READY for missing dir, err=%v out=%s", errFail, outFail)
	}

	// Seed legacy agentsec-worker hook in remoteHome before `curia host sync`.
	legacyHooksDir := filepath.Join(remoteHome, ".gemini", "config")
	if err := os.MkdirAll(legacyHooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyHooksPath := filepath.Join(legacyHooksDir, "hooks.json")
	if err := os.WriteFile(legacyHooksPath, []byte(`{"agentsec-worker":{"Stop":[{"type":"command","command":"[ -z \"${AGENTSEC_WORKER:-}\" ] || /old/agentsec hook agent-stop agy"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// `curia host sync` uploads static binary via SFTP on first run, skips on second run,
	// and migrates legacy agentsec-worker hooks to curia-worker.
	outSync1, err := run("host", "sync", "rem", "--bin", bin, "--ssh-config", sshCfgPath, "--json")
	if err != nil {
		t.Fatalf("host sync 1 failed: err=%v\n%s", err, outSync1)
	}
	var s1 map[string]any
	if err := json.Unmarshal([]byte(outSync1), &s1); err != nil || s1["Skipped"] != false {
		t.Fatalf("expected Skipped=false on first sync, got %s", outSync1)
	}
	syncedHooksBytes, err := os.ReadFile(legacyHooksPath)
	if err != nil {
		t.Fatalf("read synced hooks.json: %v", err)
	}
	if strings.Contains(string(syncedHooksBytes), "agentsec-worker") || !strings.Contains(string(syncedHooksBytes), "curia-worker") {
		t.Fatalf("expected host sync to migrate agentsec-worker -> curia-worker, got: %s", string(syncedHooksBytes))
	}
	outSync2, err := run("host", "sync", "rem", "--bin", bin, "--ssh-config", sshCfgPath, "--json")
	if err != nil {
		t.Fatalf("host sync 2 failed: err=%v\n%s", err, outSync2)
	}
	var s2 map[string]any
	if err := json.Unmarshal([]byte(outSync2), &s2); err != nil || s2["Skipped"] != true {
		t.Fatalf("expected Skipped=true on second sync, got %s", outSync2)
	}
}

func TestParseHostProbeOutputMissingTools(t *testing.T) {
	raw := strings.Join([]string{
		"CURIA_USER=bob",
		"CURIA_HOME_DIR=/home/bob",
		"CURIA_HOME_WRITABLE=1",
		"CURIA_UNAME=Linux x86_64",
		"CURIA_TOOL=tmux\t0\t\t",
		"CURIA_TOOL=git\t1\t/usr/bin/git\tgit version 2.40",
		"CURIA_DIR=/srv/missing\t0\t0",
	}, "\n")
	res := parseHostProbeOutput(raw, "box", "bob@box", "box:22", "bob@box:22|id=|jump=")
	if res.OK {
		t.Fatalf("expected OK=false when tmux and dir are missing")
	}
	if len(res.Missing) != 1 || res.Missing[0] != "tmux" {
		t.Fatalf("expected Missing=[tmux], got %v", res.Missing)
	}
	if res.OS != "linux" || res.Arch != "amd64" {
		t.Fatalf("unexpected platform: %s/%s", res.OS, res.Arch)
	}
	// Ensure io import is used cleanly (for sftp / stream tests).
	_ = io.EOF
}

func TestHostCLIHelpUnknownActionAndConfigOverrides(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	remoteHome := t.TempDir()
	remoteBin := filepath.Join(t.TempDir(), "rbin")
	if err := os.MkdirAll(remoteBin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, sysTool := range []string{"sh", "uname", "head", "id"} {
		if p, err := exec.LookPath(sysTool); err == nil {
			_ = os.Symlink(p, filepath.Join(remoteBin, sysTool))
		}
	}
	for _, tool := range []string{"tmux", "git"} {
		p := filepath.Join(remoteBin, tool)
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho "+tool+" 1.0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	srv := startMiniSSHServer(t, remoteHome, remoteBin)
	host, port, _ := net.SplitHostPort(srv.Addr)

	// Minimal ssh_config with ONLY StrictHostKeyChecking no; port & identity_file come from `curia host add`!
	sshCfgPath := filepath.Join(t.TempDir(), "ssh_config")
	if err := os.WriteFile(sshCfgPath, []byte("Host *\n  StrictHostKeyChecking no\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(), "CURIA_HOME="+home, "NO_COLOR=1")
	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if out, err := run("host", "--help"); err != nil || !strings.Contains(out, "curia host <action>") {
		t.Fatalf("host --help failed: err=%v out=%s", err, out)
	}
	if _, err := run("host", "bogus-action"); err == nil {
		t.Fatalf("expected error on unknown host action")
	}

	// Add host with explicit --port and --identity in config.json.
	if out, err := run("host", "add", "direct", "testuser@"+host, "--port", port, "--identity", srv.ClientKeyPath); err != nil {
		t.Fatalf("host add direct: err=%v out=%s", err, out)
	}
	if out, err := run("host", "show", "direct", "--ssh-config", sshCfgPath); err != nil || !strings.Contains(out, "address:") || !strings.Contains(out, ":"+port) {
		t.Fatalf("host show text output failed: err=%v out=%s", err, out)
	}
	if out, err := run("host", "list", "--ssh-config", sshCfgPath); err != nil || !strings.Contains(out, "direct") {
		t.Fatalf("host list text output failed: err=%v out=%s", err, out)
	}
	// Dial uses config.json port & identity_file overrides cleanly!
	if out, err := run("host", "check", "direct", "--ssh-config", sshCfgPath); err != nil || !strings.Contains(out, "READY") {
		t.Fatalf("host check with config.json port+identity overrides failed: err=%v out=%s", err, out)
	}
}

func TestPR12ReviewRegressionsHostCLI(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	remoteHome := t.TempDir()
	remoteBin := filepath.Join(t.TempDir(), "rbin")
	if err := os.MkdirAll(remoteBin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, sysTool := range []string{"sh", "uname", "head", "id"} {
		if p, err := exec.LookPath(sysTool); err == nil {
			_ = os.Symlink(p, filepath.Join(remoteBin, sysTool))
		}
	}
	// Finding #5 (P1): tmux stub ONLY supports -V and exits 1 on --version (matching real tmux!).
	tmuxStub := `#!/bin/sh
if [ "$1" = "-V" ]; then
  echo "tmux 3.4-v-only"
  exit 0
fi
echo "tmux: unknown option -- version" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(remoteBin, "tmux"), []byte(tmuxStub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteBin, "git"), []byte("#!/bin/sh\necho git version 2.45.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	srv := startMiniSSHServer(t, remoteHome, remoteBin)
	host, port, _ := net.SplitHostPort(srv.Addr)

	sshCfgPath := filepath.Join(t.TempDir(), "ssh_config")
	sshCfgText := fmt.Sprintf(`Host port-box
  HostName %s
  Port 2222
  User testuser
  StrictHostKeyChecking no

Host *
  StrictHostKeyChecking no
`, host)
	if err := os.WriteFile(sshCfgPath, []byte(sshCfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(), "CURIA_HOME="+home, "NO_COLOR=1")
	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// Finding #4 (P1): short flags -p, -i, -f work on `curia host add`.
	if out, err := run("host", "add", "shortbox", "testuser@"+host, "-p", port, "-i", srv.ClientKeyPath); err != nil {
		t.Fatalf("host add with -p/-i failed: err=%v out=%s", err, out)
	}
	if out, err := run("host", "add", "shortbox", "testuser@"+host, "-p", port, "-i", srv.ClientKeyPath, "-f"); err != nil {
		t.Fatalf("host add with -f failed: err=%v out=%s", err, out)
	}

	// Finding #5 (P1): `host check` retrieves version from -V-only tmux binary!
	out, err := run("host", "check", "shortbox", "--ssh-config", sshCfgPath, "--json")
	if err != nil {
		t.Fatalf("host check shortbox failed: err=%v out=%s", err, out)
	}
	var chk HostCheckResult
	if err := json.Unmarshal([]byte(out), &chk); err != nil {
		t.Fatalf("invalid host check JSON: %v\n%s", err, out)
	}
	if !chk.OK || chk.Tools["tmux"].Version != "tmux 3.4-v-only" {
		t.Fatalf("expected tmux -V version 'tmux 3.4-v-only', got %+v", chk.Tools["tmux"])
	}

	// Finding #6 (P1): `host sync --remote-dir` rejects unsafe paths before dialing.
	for _, badDir := range []string{"", "/", "///", ".", "..", "a/../b", "~", "~/curia", "/tmp/bad\npath"} {
		if out, err := run("host", "sync", "shortbox", "--remote-dir", badDir, "--ssh-config", sshCfgPath); err == nil {
			t.Fatalf("expected --remote-dir %q to be rejected, got ok: %s", badDir, out)
		}
	}
	// Valid relative --remote-dir succeeds.
	if out, err := run("host", "sync", "shortbox", "--remote-dir", ".custom-curia", "--bin", bin, "--ssh-config", sshCfgPath, "--json"); err != nil {
		t.Fatalf("expected valid relative --remote-dir to succeed, err=%v out=%s", err, out)
	}

	// Suggestion #7a: unified target:port vs config port precedence between `host show` and `dialTargetForEntry`.
	if out, err := run("host", "add", "prec-explicit", "testuser@port-box:2345", "-p", "2999"); err != nil {
		t.Fatalf("host add prec-explicit: err=%v out=%s", err, out)
	}
	outShow, err := run("host", "show", "prec-explicit", "--ssh-config", sshCfgPath, "--json")
	if err != nil {
		t.Fatalf("host show prec-explicit: err=%v out=%s", err, outShow)
	}
	var view ResolvedHostView
	if err := json.Unmarshal([]byte(outShow), &view); err != nil || view.Port != 2345 {
		t.Fatalf("expected explicit target:port (2345) to win in host show, got %+v err=%v", view, err)
	}

	// Suggestion #7b: `--tmux-session` rejects control chars, whitespace, ':' and '.'.
	for _, badSess := range []string{"", "bad:sess", "bad.sess", "bad sess", "bad\nsess"} {
		if out, err := run("host", "add", "sess-test", "testuser@example.org", "--tmux-session", badSess); err == nil {
			t.Fatalf("expected --tmux-session %q to be rejected, got ok: %s", badSess, out)
		}
	}
}
