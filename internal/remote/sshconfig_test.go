package remote

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSSHConfigParsingAndResolution(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	confD := filepath.Join(sshDir, "config.d")
	if err := os.MkdirAll(confD, 0o700); err != nil {
		t.Fatal(err)
	}
	inc := `
Host gpu-* !gpu-blocked
  User mlops
  Port 2222
  IdentityFile ~/.ssh/id_gpu
  ProxyJump bastion1:2200,admin@bastion2
  ConnectTimeout 8
  ServerAliveInterval 12
  StrictHostKeyChecking accept-new
`
	if err := os.WriteFile(filepath.Join(confD, "gpu.conf"), []byte(inc), 0o600); err != nil {
		t.Fatal(err)
	}
	mainCfg := `
Include config.d/*.conf

Host gpu-a100
  HostName 10.20.30.40
  IdentityFile ~/.ssh/id_specific

Host *
  User fallback-user
  Port 22
  IdentityFile ~/.ssh/id_default
  ServerAliveInterval 20
`
	cfg := ParseSSHConfig(mainCfg, sshDir, home)

	r, err := cfg.Resolve("gpu-a100")
	if err != nil {
		t.Fatalf("Resolve gpu-a100: %v", err)
	}
	if r.HostName != "10.20.30.40" {
		t.Errorf("HostName = %q, want 10.20.30.40", r.HostName)
	}
	if r.User != "mlops" {
		t.Errorf("User = %q, want mlops (first-match-wins from included block)", r.User)
	}
	if r.Port != 2222 {
		t.Errorf("Port = %d, want 2222", r.Port)
	}
	if r.ConnectTimeout != 8*time.Second {
		t.Errorf("ConnectTimeout = %v, want 8s", r.ConnectTimeout)
	}
	if r.ServerAliveInterval != 12*time.Second {
		t.Errorf("ServerAliveInterval = %v, want 12s", r.ServerAliveInterval)
	}
	if r.StrictHostKeyChecking != "accept-new" {
		t.Errorf("StrictHostKeyChecking = %q, want accept-new", r.StrictHostKeyChecking)
	}
	if len(r.ProxyJump) != 2 || r.ProxyJump[0].Host != "bastion1" || r.ProxyJump[0].Port != 2200 || r.ProxyJump[1].User != "admin" {
		t.Errorf("unexpected ProxyJump: %+v", r.ProxyJump)
	}
	if len(r.IdentityFiles) != 3 {
		t.Errorf("expected 3 accumulated IdentityFiles, got %v", r.IdentityFiles)
	}

	// Negated pattern !gpu-blocked must skip gpu-* block and fall through to Host *
	blocked, err := cfg.Resolve("gpu-blocked")
	if err != nil {
		t.Fatalf("Resolve gpu-blocked: %v", err)
	}
	if blocked.User != "fallback-user" || blocked.Port != 22 {
		t.Errorf("negated pattern failed: got user=%q port=%d", blocked.User, blocked.Port)
	}

	// Option injection MUST be rejected!
	for _, bad := range []string{"-oProxyCommand=evil", "-Jevil", "host with space", "host\nnewline", ""} {
		if _, err := cfg.Resolve(bad); err == nil {
			t.Errorf("expected option-injection target %q to be rejected", bad)
		}
	}
}
