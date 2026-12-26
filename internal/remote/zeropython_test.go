package remote

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/uds"
	"golang.org/x/crypto/ssh"
)

// TestZeroPythonIsolatedRemoteE2E verifies Acceptance Criterion #3:
// Builds the real static Go `curia` binary (CGO_ENABLED=0), places it in an isolated
// PATH directory containing NO python3 (verified via LookPath failure), spawns the real
// static `curia remote-agent --stdio` over an embedded Go SSH Server, and runs real
// `curia health`, `curia hook`, `curia report`, `curia watch`, `curia statusline`, and
// forbidden `curia send` subprocesses end-to-end with ZERO Python anywhere in PATH!
func TestZeroPythonIsolatedRemoteE2E(t *testing.T) {
	// 1. Build static Go `curia` binary (CGO_ENABLED=0) into an isolated bin directory.
	isolatedBinDir := t.TempDir()
	curiaBin := filepath.Join(isolatedBinDir, "curia")

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	buildCmd := exec.Command("go", "build", "-trimpath", "-o", curiaBin, "./cmd/curia")
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build static curia binary: %v\n%s", err, string(out))
	}

	// Verify python3 does NOT exist in isolatedBinDir!
	if _, err := os.Stat(filepath.Join(isolatedBinDir, "python3")); err == nil {
		t.Fatalf("python3 must not exist in isolated PATH")
	}

	localHome := t.TempDir()
	remoteHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(localHome, "config.json"), []byte(`{"secretary_agent":"agy","language":"en"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := registry.New(localHome)
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["zeropy-w"] = registry.Worker{"agent": "agy", "status": "PROGRESS", "dir": "/remote/app"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	udsSrv := uds.NewServer(localHome, filepath.Join(localHome, "daemon.sock"))
	if err := udsSrv.Start(); err != nil {
		t.Fatal(err)
	}
	defer udsSrv.Close()

	sshSrv := startEmbeddedSSHServer(t, remoteHome)
	sshSrv.ExecRealBinary = curiaBin
	sshSrv.RestrictedPATH = isolatedBinDir

	remoteDir := filepath.Join(remoteHome, DefaultRemoteDirName)
	sockPath := filepath.Join(remoteDir, "agent.sock")

	mux, err := NewHostMux(HostMuxOptions{
		Target: "dev@" + sshSrv.Addr,
		Dial: DialOptions{
			SSHConfig:        &SSHConfig{},
			ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
			HostKeyCallback:  ssh.FixedHostKey(sshSrv.HostKey),
			DisableSSHAgent:  true,
		},
		Dispatcher:       &LocalUDSDispatcher{Server: udsSrv},
		RemoteDir:        remoteDir,
		RemoteBinaryPath: curiaBin,
		RemoteAgentSock:  sockPath,
		AutoReconnect:    false,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()

	tok, err := mux.Auth().RotateWorker("zeropy-w")
	if err != nil {
		t.Fatal(err)
	}
	tokPath := filepath.Join(remoteDir, "workers", "zeropy-w", "token")
	if err := WriteSecretFile(tokPath, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := mux.Connect(ctx); err != nil {
		t.Fatalf("HostMux.Connect: %v", err)
	}
	waitForSocket(t, sockPath, 4*time.Second)

	// Helper to run the static `curia` binary with PATH=isolatedBinDir (ZERO python3!).
	runRemoteCLI := func(stdin string, args ...string) (string, string, int) {
		cmd := exec.Command(curiaBin, args...)
		cmd.Env = []string{
			"PATH=" + isolatedBinDir,
			"HOME=" + remoteHome,
			"CURIA_REMOTE_DIR=" + remoteDir,
			"CURIA_REMOTE_SOCK=" + sockPath,
			"CURIA_WORKER=zeropy-w",
		}
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		rc := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				rc = ee.ExitCode()
			} else {
				rc = 1
			}
		}
		return outBuf.String(), errBuf.String(), rc
	}

	// 1. Verify --self-hash works with zero external binaries.
	out, errOut, rc := runRemoteCLI("", "--self-hash")
	if rc != 0 || len(strings.TrimSpace(out)) != 64 {
		t.Fatalf("--self-hash failed: rc=%d out=%q err=%q", rc, out, errOut)
	}

	// 2. `curia health` via remote-agent (zero Python).
	out, errOut, rc = runRemoteCLI("", "health")
	if rc != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("remote `curia health` failed: rc=%d out=%q err=%q", rc, out, errOut)
	}

	// 3. `curia hook agent-start agy` via remote-agent (zero Python).
	out, errOut, rc = runRemoteCLI(`{"session_id":"zeropy-sess-1"}`, "hook", "agent-start", "agy")
	if rc != 0 {
		t.Fatalf("remote `curia hook agent-start` failed: rc=%d out=%q err=%q", rc, out, errOut)
	}

	// 4. `curia report zeropy-w` via remote-agent (zero Python).
	out, errOut, rc = runRemoteCLI("TYPE: DONE\nDID: built zero-python remote agent\nRESULT: all green\n", "report", "zeropy-w")
	if rc != 0 {
		t.Fatalf("remote `curia report` failed: rc=%d out=%q err=%q", rc, out, errOut)
	}

	// 5. `curia watch --once --timeout 5` via remote-agent woken by local secretary SendMessage (zero Python).
	watchDone := make(chan struct {
		out, errOut string
		rc          int
	}, 1)
	go func() {
		o, e, c := runRemoteCLI("", "watch", "--once", "--timeout", "5")
		watchDone <- struct {
			out, errOut string
			rc          int
		}{o, e, c}
	}()
	time.Sleep(150 * time.Millisecond)
	_, errCode, errMsg, _ := udsSrv.Service.SendMessage("zeropy-w", "HELLO-FROM-LOCAL-ZERO-PYTHON", false)
	if errCode != "" {
		t.Fatalf("SendMessage failed: %s %s", errCode, errMsg)
	}
	select {
	case wr := <-watchDone:
		if wr.rc != 0 || !strings.Contains(wr.out, "HELLO-FROM-LOCAL-ZERO-PYTHON") {
			t.Fatalf("remote `curia watch` failed: rc=%d out=%q err=%q", wr.rc, wr.out, wr.errOut)
		}
	case <-time.After(6 * time.Second):
		t.Fatalf("remote `curia watch` timed out")
	}

	// 6. `curia statusline` via remote-agent (zero Python).
	out, errOut, rc = runRemoteCLI(`{"model":"gemini-2.5-pro","mode":"agent"}`, "statusline")
	if rc != 0 {
		t.Fatalf("remote `curia statusline` failed: rc=%d out=%q err=%q", rc, out, errOut)
	}

	// 7. `curia send other-worker` from remote worker MUST be rejected by Channel 1 allowlist (still zero Python!).
	_, errOut, rc = runRemoteCLI("unauthorized message", "send", "other-worker")
	if rc == 0 || !strings.Contains(errOut, "method not allowed") {
		t.Fatalf("expected remote `curia send` to be rejected by allowlist, got rc=%d err=%q", rc, errOut)
	}

	// Confirm local registry recorded both session_id from hook and DONE from report.
	w, _ := reg.Lookup("zeropy-w", false)
	if w.String("status") != "DONE" || w.String("session") != "zeropy-sess-1" {
		t.Fatalf("unexpected local worker state: status=%q session=%q", w.String("status"), w.String("session"))
	}

	t.Logf("PASS: Zero-Python isolated E2E (PATH=%s, 0 python3) succeeded for health/hook/report/watch/statusline + rejected send", isolatedBinDir)
}
