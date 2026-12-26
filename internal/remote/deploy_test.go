package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestSFTPAtomicDeployAndZeroByteSkip(t *testing.T) {
	remoteHome := t.TempDir()
	sshSrv := startEmbeddedSSHServer(t, remoteHome)

	// Create a dummy static binary payload (256 KiB random bytes).
	localDir := t.TempDir()
	binV1 := filepath.Join(localDir, "curia-v1")
	payloadV1 := make([]byte, 256*1024)
	if _, err := rand.Read(payloadV1); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binV1, payloadV1, 0o755); err != nil {
		t.Fatal(err)
	}
	expectedHashV1, _, err := FileSHA256(binV1)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	bundle, _, err := DialSSH(ctx, "dev@"+sshSrv.Addr, DialOptions{
		SSHConfig:        &SSHConfig{},
		ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
		HostKeyCallback:  ssh.FixedHostKey(sshSrv.HostKey),
		DisableSSHAgent:  true,
	})
	if err != nil {
		t.Fatalf("DialSSH: %v", err)
	}
	defer bundle.Close()

	remoteDir := filepath.Join(remoteHome, DefaultRemoteDirName)

	// 1. First deployment: MUST upload atomically, chmod 0755, verify SHA-256, leave zero .tmp files.
	res1, err := EnsureRemoteBinary(ctx, bundle.Client, DeployOptions{
		RemoteDir: remoteDir,
		Version:   "0.1.0-test1",
		Provider: BinaryProviderFunc(func(_, _ string) (string, error) {
			return binV1, nil
		}),
	})
	if err != nil {
		t.Fatalf("EnsureRemoteBinary (1st): %v", err)
	}
	if res1.Skipped {
		t.Fatalf("expected 1st deploy to upload, got Skipped=true")
	}
	if res1.BytesTransferred != int64(len(payloadV1)) {
		t.Fatalf("1st deploy BytesTransferred=%d, want %d", res1.BytesTransferred, len(payloadV1))
	}
	if res1.SHA256 != expectedHashV1 {
		t.Fatalf("1st deploy SHA256=%s, want %s", res1.SHA256, expectedHashV1)
	}
	if res1.Method != "sftp" {
		t.Fatalf("1st deploy Method=%q, want sftp (fallback when gzip unavailable)", res1.Method)
	}

	// Verify on-disk remote permissions (0755), SHA-256, and absence of leftover .tmp files.
	remoteBin := filepath.Join(remoteDir, "bin", "curia")
	st, err := os.Stat(remoteBin)
	if err != nil {
		t.Fatalf("stat remote binary: %v", err)
	}
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("remote binary mode = %#o, want 0755", st.Mode().Perm())
	}
	diskHash, _, err := FileSHA256(remoteBin)
	if err != nil || diskHash != expectedHashV1 {
		t.Fatalf("remote disk SHA256 = %s (err=%v), want %s", diskHash, err, expectedHashV1)
	}
	entries, err := os.ReadDir(filepath.Join(remoteDir, "bin"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file after atomic deploy: %s", e.Name())
		}
	}

	// 2. Second deployment with same binary: MUST skip with 0 bytes retransmitted!
	res2, err := EnsureRemoteBinary(ctx, bundle.Client, DeployOptions{
		RemoteDir: remoteDir,
		Version:   "0.1.0-test1",
		Provider: BinaryProviderFunc(func(_, _ string) (string, error) {
			return binV1, nil
		}),
	})
	if err != nil {
		t.Fatalf("EnsureRemoteBinary (2nd): %v", err)
	}
	if !res2.Skipped {
		t.Fatalf("expected 2nd deploy to skip when SHA-256 matches, got Skipped=false")
	}
	if res2.BytesTransferred != 0 {
		t.Fatalf("expected 0 bytes retransmitted on hash match, got %d", res2.BytesTransferred)
	}

	// 3. Upgrade deployment with new binary V2: MUST atomically replace and update SHA-256!
	binV2 := filepath.Join(localDir, "curia-v2")
	payloadV2 := make([]byte, 300*1024)
	if _, err := rand.Read(payloadV2); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binV2, payloadV2, 0o755); err != nil {
		t.Fatal(err)
	}
	expectedHashV2, _, _ := FileSHA256(binV2)

	res3, err := EnsureRemoteBinary(ctx, bundle.Client, DeployOptions{
		RemoteDir: remoteDir,
		Version:   "0.1.0-test2",
		Provider: BinaryProviderFunc(func(_, _ string) (string, error) {
			return binV2, nil
		}),
	})
	if err != nil {
		t.Fatalf("EnsureRemoteBinary (upgrade): %v", err)
	}
	if res3.Skipped || res3.BytesTransferred != int64(len(payloadV2)) || res3.SHA256 != expectedHashV2 {
		t.Fatalf("unexpected upgrade deploy result: %+v", res3)
	}
	diskHashV2, _, _ := FileSHA256(remoteBin)
	if diskHashV2 != expectedHashV2 {
		t.Fatalf("upgraded remote binary hash mismatch: got %s want %s", diskHashV2, expectedHashV2)
	}

	// 4. Verify StageWorkerToken writes 0600 token file atomically via SFTP.
	tokPath, err := StageWorkerToken(bundle.Client, remoteDir, "api-worker", "secret-token-value")
	if err != nil {
		t.Fatalf("StageWorkerToken: %v", err)
	}
	tst, err := os.Stat(tokPath)
	if err != nil {
		t.Fatal(err)
	}
	if tst.Mode().Perm() != 0o600 {
		t.Fatalf("worker token mode = %#o, want 0600", tst.Mode().Perm())
	}
}

func TestKnownHostsStrictAndAcceptNew(t *testing.T) {
	remoteHome := t.TempDir()
	sshSrv := startEmbeddedSSHServer(t, remoteHome)

	khFile := filepath.Join(t.TempDir(), "known_hosts")
	cfgStrict := ParseSSHConfig(
		"Host test-strict\n  HostName 127.0.0.1\n  StrictHostKeyChecking yes\n  UserKnownHostsFile "+khFile+"\n"+
			"Host test-accept\n  HostName 127.0.0.1\n  StrictHostKeyChecking accept-new\n  UserKnownHostsFile "+khFile+"\n",
		t.TempDir(),
		t.TempDir(),
	)

	_, portStr, _ := strings.Cut(sshSrv.Addr, ":")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// StrictHostKeyChecking=yes with empty known_hosts MUST fail.
	if _, _, err := DialSSH(ctx, "dev@test-strict:"+portStr, DialOptions{
		SSHConfig:        cfgStrict,
		ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
		DisableSSHAgent:  true,
	}); err == nil {
		t.Fatalf("expected StrictHostKeyChecking=yes without known_hosts entry to fail")
	}

	// StrictHostKeyChecking=accept-new MUST record the host key to known_hosts (0600) and succeed.
	b1, _, err := DialSSH(ctx, "dev@test-accept:"+portStr, DialOptions{
		SSHConfig:        cfgStrict,
		ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
		DisableSSHAgent:  true,
	})
	if err != nil {
		t.Fatalf("accept-new failed: %v", err)
	}
	_ = b1.Close()

	// Now StrictHostKeyChecking=yes MUST succeed against the recorded key!
	b2, _, err := DialSSH(ctx, "dev@test-strict:"+portStr, DialOptions{
		SSHConfig:        cfgStrict,
		ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
		DisableSSHAgent:  true,
	})
	if err != nil {
		t.Fatalf("strict check after accept-new failed: %v", err)
	}
	_ = b2.Close()
}

func TestGzipStreamingDeployIdempotentAndProgress(t *testing.T) {
	remoteHome := t.TempDir()
	sshSrv := startEmbeddedSSHServer(t, remoteHome)
	sshSrv.AllowGzipExec = true

	// Build a highly compressible 512 KiB payload so wire bytes << total bytes.
	localDir := t.TempDir()
	binPath := filepath.Join(localDir, "curia-compressible")
	payload := bytes.Repeat([]byte("curia-zero-python-static-binary-block-0123456789abcdef\n"), 10*1024)
	if err := os.WriteFile(binPath, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	expectedHash, _, err := FileSHA256(binPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	bundle, _, err := DialSSH(ctx, "dev@"+sshSrv.Addr, DialOptions{
		SSHConfig:        &SSHConfig{},
		ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
		HostKeyCallback:  ssh.FixedHostKey(sshSrv.HostKey),
		DisableSSHAgent:  true,
	})
	if err != nil {
		t.Fatalf("DialSSH: %v", err)
	}
	defer bundle.Close()

	remoteDir := filepath.Join(remoteHome, DefaultRemoteDirName)
	var (
		progMu   sync.Mutex
		progress []DeployProgress
	)
	res1, err := EnsureRemoteBinary(ctx, bundle.Client, DeployOptions{
		RemoteDir: remoteDir,
		Version:   "0.2.0-gzip",
		Provider: BinaryProviderFunc(func(_, _ string) (string, error) {
			return binPath, nil
		}),
		OnProgress: func(p DeployProgress) {
			progMu.Lock()
			progress = append(progress, p)
			progMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("EnsureRemoteBinary (gzip): %v", err)
	}
	if res1.Skipped || res1.Method != "gzip" {
		t.Fatalf("expected gzip deploy, got %+v", res1)
	}
	if res1.BytesTransferred != int64(len(payload)) {
		t.Fatalf("BytesTransferred=%d, want %d", res1.BytesTransferred, len(payload))
	}
	if res1.WireBytes <= 0 || res1.WireBytes >= res1.BytesTransferred/4 {
		t.Fatalf("expected compressed wire bytes << total bytes, got wire=%d total=%d", res1.WireBytes, res1.BytesTransferred)
	}
	if res1.SHA256 != expectedHash {
		t.Fatalf("SHA256=%s, want %s", res1.SHA256, expectedHash)
	}

	progMu.Lock()
	if len(progress) == 0 || !progress[len(progress)-1].Done {
		progMu.Unlock()
		t.Fatalf("expected progress callback with terminal Done=true, got %+v", progress)
	}
	progMu.Unlock()

	// Verify 0755 permissions, exact hash on disk, and zero leftover .tmp files.
	remoteBin := filepath.Join(remoteDir, "bin", "curia")
	st, err := os.Stat(remoteBin)
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("remote binary stat=%v err=%v", st, err)
	}
	diskHash, _, err := FileSHA256(remoteBin)
	if err != nil || diskHash != expectedHash {
		t.Fatalf("disk hash=%s err=%v want %s", diskHash, err, expectedHash)
	}
	entries, err := os.ReadDir(filepath.Join(remoteDir, "bin"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}

	// Second deploy MUST be idempotent (0 bytes transferred, Skipped=true).
	res2, err := EnsureRemoteBinary(ctx, bundle.Client, DeployOptions{
		RemoteDir: remoteDir,
		Version:   "0.2.0-gzip",
		Provider: BinaryProviderFunc(func(_, _ string) (string, error) {
			return binPath, nil
		}),
	})
	if err != nil {
		t.Fatalf("EnsureRemoteBinary (2nd): %v", err)
	}
	if !res2.Skipped || res2.BytesTransferred != 0 || res2.WireBytes != 0 || res2.Method != "skipped" {
		t.Fatalf("expected idempotent skip, got %+v", res2)
	}
}

func TestEnsureRemoteBinaryTimeoutDoesNotDeadlock(t *testing.T) {
	// Subtest 1: SFTP upload stalls mid-transfer; context timeout MUST abort promptly
	// without deadlocking on sftp.File.mu.
	t.Run("stalled_sftp", func(t *testing.T) {
		remoteHome := t.TempDir()
		sshSrv := startEmbeddedSSHServer(t, remoteHome)
		// Stall SFTP after handshake/mkdir/open (~2 KiB) while uploading a 512 KiB payload.
		sshSrv.StallSFTPAfterBytes = 2048

		localDir := t.TempDir()
		binPath := filepath.Join(localDir, "curia-stall-sftp")
		payload := make([]byte, 512*1024)
		_, _ = rand.Read(payload)
		if err := os.WriteFile(binPath, payload, 0o755); err != nil {
			t.Fatal(err)
		}

		dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dialCancel()
		bundle, _, err := DialSSH(dialCtx, "dev@"+sshSrv.Addr, DialOptions{
			SSHConfig:        &SSHConfig{},
			ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
			HostKeyCallback:  ssh.FixedHostKey(sshSrv.HostKey),
			DisableSSHAgent:  true,
		})
		if err != nil {
			t.Fatalf("DialSSH: %v", err)
		}
		defer bundle.Close()

		t0 := time.Now()
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer syncCancel()
		_, err = EnsureRemoteBinary(syncCtx, bundle.Client, DeployOptions{
			RemoteDir: filepath.Join(remoteHome, DefaultRemoteDirName),
			Provider: BinaryProviderFunc(func(_, _ string) (string, error) {
				return binPath, nil
			}),
		})
		elapsed := time.Since(t0)
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded on stalled SFTP, got err=%v (elapsed=%v)", err, elapsed)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("stalled SFTP timeout took too long (possible deadlock): %v", elapsed)
		}
	})

	// Subtest 2: gzip exec upload stalls mid-transfer; context timeout MUST abort promptly
	// and NOT silently fall back to SFTP after deadline expiration.
	t.Run("stalled_gzip", func(t *testing.T) {
		remoteHome := t.TempDir()
		sshSrv := startEmbeddedSSHServer(t, remoteHome)
		sshSrv.StallGzipExec = true

		localDir := t.TempDir()
		binPath := filepath.Join(localDir, "curia-stall-gzip")
		payload := make([]byte, 512*1024)
		_, _ = rand.Read(payload)
		if err := os.WriteFile(binPath, payload, 0o755); err != nil {
			t.Fatal(err)
		}

		dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dialCancel()
		bundle, _, err := DialSSH(dialCtx, "dev@"+sshSrv.Addr, DialOptions{
			SSHConfig:        &SSHConfig{},
			ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
			HostKeyCallback:  ssh.FixedHostKey(sshSrv.HostKey),
			DisableSSHAgent:  true,
		})
		if err != nil {
			t.Fatalf("DialSSH: %v", err)
		}
		defer bundle.Close()

		t0 := time.Now()
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer syncCancel()
		_, err = EnsureRemoteBinary(syncCtx, bundle.Client, DeployOptions{
			RemoteDir: filepath.Join(remoteHome, DefaultRemoteDirName),
			Provider: BinaryProviderFunc(func(_, _ string) (string, error) {
				return binPath, nil
			}),
		})
		elapsed := time.Since(t0)
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded on stalled gzip, got err=%v (elapsed=%v)", err, elapsed)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("stalled gzip timeout took too long (possible deadlock): %v", elapsed)
		}
	})
}
