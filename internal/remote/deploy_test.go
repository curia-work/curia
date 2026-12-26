package remote

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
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
