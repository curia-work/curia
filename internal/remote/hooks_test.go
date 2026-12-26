package remote

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestSyncRemoteHooksMigratesLegacyAndPreservesCustomGroups(t *testing.T) {
	remoteHome := t.TempDir()
	srv := startEmbeddedSSHServer(t, remoteHome)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	bundle, _, err := DialSSH(ctx, "dev@"+srv.Addr, DialOptions{
		SSHConfig:        &SSHConfig{},
		ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(srv.ClientSigner)},
		HostKeyCallback:  ssh.FixedHostKey(srv.HostKey),
		DisableSSHAgent:  true,
	})
	if err != nil {
		t.Fatalf("DialSSH: %v", err)
	}
	defer bundle.Close()
	client := bundle.Client

	// Seed legacy agentsec-worker + custom user group in remote ~/.gemini/config/hooks.json.
	agyDir := filepath.Join(remoteHome, ".gemini", "config")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyAgy := `{
  "agentsec-worker": {
    "SessionStart": [{"type": "command", "command": "[ -z \"${AGENTSEC_WORKER:-}\" ] || /home/dev/.agentsec-remote/bin/agentsec hook agent-start agy"}],
    "PreInvocation": [{"type": "command", "command": "[ -z \"${AGENTSEC_WORKER:-}\" ] || /home/dev/.agentsec-remote/bin/agentsec hook agent-prompt agy"}],
    "Stop": [{"type": "command", "command": "[ -z \"${AGENTSEC_WORKER:-}\" ] || /home/dev/.agentsec-remote/bin/agentsec hook agent-stop agy"}]
  },
  "user-custom": {
    "Stop": [{"type": "command", "command": "echo keep-me"}]
  }
}
`
	agyPath := filepath.Join(agyDir, "hooks.json")
	if err := os.WriteFile(agyPath, []byte(legacyAgy), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed legacy AGENTSEC_WORKER + user hook in remote ~/.codex/hooks.json.
	codexDir := filepath.Join(remoteHome, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyCodex := `{
  "hooks": {
    "Stop": [
      {"hooks": [{"type": "command", "command": "[ -z \"${AGENTSEC_WORKER:-}\" ] || /old/agentsec hook agent-stop codex"}]},
      {"hooks": [{"type": "command", "command": "echo user-codex-hook"}]}
    ]
  }
}
`
	codexPath := filepath.Join(codexDir, "hooks.json")
	if err := os.WriteFile(codexPath, []byte(legacyCodex), 0o600); err != nil {
		t.Fatal(err)
	}

	remoteBin := filepath.Join(remoteHome, ".curia-remote", "bin", "curia")
	fixedNow := func() time.Time { return time.Date(2026, 12, 26, 23, 50, 0, 0, time.UTC) }

	res1, err := SyncRemoteHooks(context.Background(), client, SyncHooksOptions{
		RemoteBin: remoteBin,
		Now:       fixedNow,
	})
	if err != nil {
		t.Fatalf("SyncRemoteHooks 1: %v", err)
	}
	if len(res1.Updated) != 2 {
		t.Fatalf("expected 2 updated hook files (agy + codex, not missing cursor), got %+v", res1)
	}
	if len(res1.Migrated) != 2 {
		t.Fatalf("expected 2 migrated legacy entries, got %+v", res1.Migrated)
	}

	// Verify ~/.cursor was NOT created when absent.
	if _, err := os.Stat(filepath.Join(remoteHome, ".cursor")); !os.IsNotExist(err) {
		t.Fatalf("expected ~/.cursor not to be created when absent")
	}

	// Verify agy hooks.json content.
	agyBytes, err := os.ReadFile(agyPath)
	if err != nil {
		t.Fatal(err)
	}
	var agyDoc map[string]any
	if err := json.Unmarshal(agyBytes, &agyDoc); err != nil {
		t.Fatalf("invalid agy hooks.json: %v", err)
	}
	if _, hasLegacy := agyDoc["agentsec-worker"]; hasLegacy {
		t.Fatalf("legacy agentsec-worker group was not removed: %s", string(agyBytes))
	}
	if _, hasCustom := agyDoc["user-custom"]; !hasCustom {
		t.Fatalf("user-custom group was clobbered: %s", string(agyBytes))
	}
	cw, ok := agyDoc["curia-worker"].(map[string]any)
	if !ok {
		t.Fatalf("missing curia-worker group: %s", string(agyBytes))
	}
	for _, ev := range []string{"SessionStart", "PreInvocation", "Stop"} {
		if _, ok := cw[ev]; !ok {
			t.Fatalf("missing %s in curia-worker: %s", ev, string(agyBytes))
		}
	}
	if !strings.Contains(string(agyBytes), remoteBin) || !strings.Contains(string(agyBytes), "CURIA_WORKER") {
		t.Fatalf("expected curia-worker commands to reference %s and CURIA_WORKER: %s", remoteBin, string(agyBytes))
	}

	// Verify backup was created.
	baks, _ := filepath.Glob(agyPath + ".bak-curia-*")
	if len(baks) == 0 {
		t.Fatalf("expected timestamped backup for agy hooks.json")
	}

	// Verify codex hooks.json migrated AGENTSEC_WORKER and preserved user hook.
	codexBytes, err := os.ReadFile(codexPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(codexBytes), "AGENTSEC_WORKER") {
		t.Fatalf("legacy AGENTSEC_WORKER still present in codex hooks.json: %s", string(codexBytes))
	}
	if !strings.Contains(string(codexBytes), "user-codex-hook") {
		t.Fatalf("user-codex-hook was clobbered: %s", string(codexBytes))
	}
	if !strings.Contains(string(codexBytes), "CURIA_WORKER") {
		t.Fatalf("expected CURIA_WORKER in codex hooks.json: %s", string(codexBytes))
	}

	// Second run must be idempotent (no updates, no migrations).
	res2, err := SyncRemoteHooks(context.Background(), client, SyncHooksOptions{
		RemoteBin: remoteBin,
		Now:       fixedNow,
	})
	if err != nil {
		t.Fatalf("SyncRemoteHooks 2: %v", err)
	}
	if len(res2.Updated) != 0 || len(res2.Migrated) != 0 {
		t.Fatalf("expected idempotent second run, got %+v", res2)
	}
}
