package remote

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/uds"
	"golang.org/x/crypto/ssh"
)

func TestAuthGatePrivilegeEscalationMatrix(t *testing.T) {
	gate := NewAuthGate("dev@host1:22")
	tokA, err := gate.RotateWorker("worker-a")
	if err != nil {
		t.Fatal(err)
	}
	tokB, err := gate.RotateWorker("worker-b")
	if err != nil {
		t.Fatal(err)
	}
	if tokA == tokB || len(tokA) < 32 {
		t.Fatalf("expected distinct >=256-bit tokens")
	}

	// Valid frames MUST pass.
	validFrames := []MuxFrame{
		{V: 1, Worker: "worker-a", Token: tokA, Method: "report", Params: map[string]any{"name": "worker-a", "body": "TYPE: DONE"}},
		{V: 1, Worker: "worker-a", Token: tokA, Method: "hook", Params: map[string]any{"event": "agent-start"}},
		{V: 1, Worker: "worker-a", Token: tokA, Method: "hook", Params: map[string]any{"event": "agent-prompt"}},
		{V: 1, Worker: "worker-a", Token: tokA, Method: "hook", Params: map[string]any{"event": "agent-stop"}},
		{V: 1, Worker: "worker-a", Token: tokA, Method: "hook", Params: map[string]any{"event": "agent-exit"}},
		{V: 1, Worker: "worker-a", Token: tokA, Method: "watch.subscribe", Params: map[string]any{"owner": "worker:worker-a"}},
		{V: 1, Worker: "worker-a", Token: tokA, Method: "watch.ack", Params: map[string]any{"event_ids": []any{1}}},
		{V: 1, Worker: "worker-a", Token: tokA, Method: "watch.cancel"},
		{V: 1, Worker: "worker-a", Token: tokA, Method: "statusline.query", Params: map[string]any{"worker": "worker-a"}},
		{V: 1, Worker: "", Token: "", Method: "agent.heartbeat"},
		{V: 1, Worker: "", Token: "", Method: "health.ping"},
	}
	for i, f := range validFrames {
		if err := gate.AuthorizeFrame(&f); err != nil {
			t.Errorf("valid frame #%d (%s) rejected unexpectedly: %v", i, f.Method, err)
		}
	}

	// Privilege escalation & spoofing attempts MUST ALL be rejected!
	attacks := []struct {
		desc    string
		frame   MuxFrame
		wantErr error
	}{
		{
			desc:    "worker A token trying to report as worker B (frame.Worker=worker-b)",
			frame:   MuxFrame{V: 1, Worker: "worker-b", Token: tokA, Method: "report", Params: map[string]any{"body": "TYPE: DONE"}},
			wantErr: ErrUnauthorized,
		},
		{
			desc:    "worker A token with params.name=worker-b impersonation",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "report", Params: map[string]any{"name": "worker-b", "body": "TYPE: DONE"}},
			wantErr: ErrWorkerMismatch,
		},
		{
			desc:    "worker A token attempting to watch worker B events",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "watch.subscribe", Params: map[string]any{"owner": "worker:worker-b"}},
			wantErr: ErrWorkerMismatch,
		},
		{
			desc:    "worker A token attempting to watch secretary events",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "watch.subscribe", Params: map[string]any{"owner": "secretary"}},
			wantErr: ErrWorkerMismatch,
		},
		{
			desc:    "worker A calling forbidden method worker.spawn",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "worker.spawn", Params: map[string]any{"name": "evil"}},
			wantErr: ErrMethodDenied,
		},
		{
			desc:    "worker A calling forbidden method worker.close",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "worker.close", Params: map[string]any{"name": "worker-b"}},
			wantErr: ErrMethodDenied,
		},
		{
			desc:    "worker A calling forbidden method send.message",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "send.message", Params: map[string]any{"name": "worker-b", "text": "pwn"}},
			wantErr: ErrMethodDenied,
		},
		{
			desc:    "worker A calling forbidden method queue.add",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "queue.add", Params: map[string]any{"text": "spam"}},
			wantErr: ErrMethodDenied,
		},
		{
			desc:    "worker A calling forbidden method notice.add",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "notice.add", Params: map[string]any{"text": "spam"}},
			wantErr: ErrMethodDenied,
		},
		{
			desc:    "worker A forging secretary-watch hook",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "hook", Params: map[string]any{"event": "secretary-watch"}},
			wantErr: ErrMethodDenied,
		},
		{
			desc:    "worker A forging worker-budget hook",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "hook", Params: map[string]any{"event": "worker-budget"}},
			wantErr: ErrMethodDenied,
		},
		{
			desc:    "empty token rejected",
			frame:   MuxFrame{V: 1, Worker: "worker-a", Token: "", Method: "report"},
			wantErr: ErrUnauthorized,
		},
		{
			desc:    "path traversal worker name rejected",
			frame:   MuxFrame{V: 1, Worker: "../worker-b", Token: tokA, Method: "report"},
			wantErr: ErrUnauthorized,
		},
		{
			desc:    "unregistered cross-host worker rejected",
			frame:   MuxFrame{V: 1, Worker: "worker-on-other-host", Token: tokA, Method: "report"},
			wantErr: ErrUnauthorized,
		},
	}

	for _, tc := range attacks {
		err := gate.AuthorizeFrame(&tc.frame)
		if err == nil {
			t.Errorf("SECURITY FAILURE [%s]: expected rejection, got nil", tc.desc)
			continue
		}
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("SECURITY [%s]: got err=%v, want %v", tc.desc, err, tc.wantErr)
		}
	}

	// Revoked worker MUST immediately be rejected.
	gate.RevokeWorker("worker-a")
	f := MuxFrame{V: 1, Worker: "worker-a", Token: tokA, Method: "report"}
	if err := gate.AuthorizeFrame(&f); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked worker should be unauthorized, got: %v", err)
	}
}

func TestSecurityEndToEndOverSSHChannel1(t *testing.T) {
	localHome := t.TempDir()
	remoteHome := t.TempDir()

	// Seed worker-a and worker-b in local registry.
	reg := registry.New(localHome)
	if err := reg.Update(func(r *registry.Registry) error {
		r.Workers["worker-a"] = registry.Worker{"agent": "agy", "status": "PROGRESS", "dir": "/tmp/a"}
		r.Workers["worker-b"] = registry.Worker{"agent": "agy", "status": "PROGRESS", "dir": "/tmp/b"}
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
	sockPath := filepath.Join(remoteHome, DefaultRemoteDirName, "agent.sock")

	mux, err := NewHostMux(HostMuxOptions{
		Target: "dev@" + sshSrv.Addr,
		Dial: DialOptions{
			SSHConfig:       &SSHConfig{},
			ExtraAuthMethods: []ssh.AuthMethod{ssh.PublicKeys(sshSrv.ClientSigner)},
			HostKeyCallback: ssh.FixedHostKey(sshSrv.HostKey),
			DisableSSHAgent: true,
		},
		Dispatcher:      &LocalUDSDispatcher{Server: udsSrv},
		RemoteDir:       filepath.Join(remoteHome, DefaultRemoteDirName),
		RemoteAgentSock: sockPath,
		AutoReconnect:   false,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()

	tokA, _ := mux.Auth().RotateWorker("worker-a")
	_, _ = mux.Auth().RotateWorker("worker-b")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mux.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	waitForSocket(t, sockPath, 3*time.Second)

	// 1. Worker A impersonating Worker B via `report` MUST fail and NEVER modify Worker B!
	attacker := NewAgentClient(sockPath, "worker-a", tokA)
	resp, err := attacker.Call("report", map[string]any{"name": "worker-b", "body": "TYPE: DONE\nDID: spoofed"})
	if err != nil {
		t.Fatalf("call error: %v", err)
	}
	if resp.OK || !strings.Contains(resp.Error, "worker mismatch") {
		t.Fatalf("expected worker mismatch rejection, got: %+v", resp)
	}

	// 2. Worker A using Worker A's token while claiming Worker B in envelope MUST fail!
	spoofEnv := NewAgentClient(sockPath, "worker-b", tokA)
	resp, err = spoofEnv.Call("report", map[string]any{"name": "worker-b", "body": "TYPE: DONE\nDID: spoofed"})
	if err != nil {
		t.Fatalf("call error: %v", err)
	}
	if resp.OK || !strings.Contains(resp.Error, "unauthorized") {
		t.Fatalf("expected unauthorized rejection, got: %+v", resp)
	}

	// 3. Worker A calling forbidden `send.message` MUST fail!
	resp, err = attacker.Call("send.message", map[string]any{"name": "worker-b", "text": "injected"})
	if err != nil {
		t.Fatalf("call error: %v", err)
	}
	if resp.OK || !strings.Contains(resp.Error, "method not allowed") {
		t.Fatalf("expected method not allowed, got: %+v", resp)
	}

	// 4. Worker A trying to subscribe to Worker B's watch stream MUST fail!
	out, err := attacker.WatchSubscribe(map[string]any{"owner": "worker:worker-b", "timeout_sec": 2}, nil)
	if err != nil {
		t.Fatalf("watch error: %v", err)
	}
	if out.ExitCode == 0 || !strings.Contains(out.Stderr, "worker mismatch") {
		t.Fatalf("expected watch worker mismatch rejection, got: %+v", out)
	}

	// Confirm Worker B status was completely untouched.
	wb, _ := reg.Lookup("worker-b", false)
	if wb.String("status") != "PROGRESS" {
		t.Fatalf("Worker B state was mutated to %q!", wb.String("status"))
	}
}
