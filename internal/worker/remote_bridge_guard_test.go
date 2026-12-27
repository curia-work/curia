package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/uds"
)

func TestEnsureRemoteBridgeReadyAutoStartsDaemonAndVerifiesSocket(t *testing.T) {
	home := t.TempDir()
	sockPath := config.ResolveControlSocketPath(home)

	var srv *uds.Server
	startCalls := 0
	syncWorker := ""
	verifiedSock := ""

	mgr := NewManager(Options{
		Home:  home,
		Sleep: func(time.Duration) {},
		StartDaemonFn: func(_ context.Context) error {
			startCalls++
			srv = uds.NewServer(home, sockPath)
			srv.OnRemoteSync = func(_ context.Context, params map[string]any) (map[string]any, error) {
				syncWorker, _ = params["worker"].(string)
				return map[string]any{"ok": true, "connected": true, "worker": syncWorker}, nil
			}
			return srv.Start()
		},
		VerifyRemoteSockFn: func(_ context.Context, _ any, sp string) error {
			verifiedSock = sp
			return nil
		},
	})
	defer func() {
		if srv != nil {
			_ = srv.Close()
		}
		_ = mgr.Shutdown()
	}()

	hc := RemoteHostConfig{Alias: "gce", Target: "dev@gce-dev", TmuxSession: "curia-remote"}
	rpaths := makeRemoteWorkerPaths("/home/dev", "al-cn-p0")

	if err := mgr.ensureRemoteBridgeReady(context.Background(), nil, "al-cn-p0", hc, "tok-123", rpaths, config.Load(home)); err != nil {
		t.Fatalf("ensureRemoteBridgeReady failed: %v", err)
	}
	if startCalls != 1 {
		t.Fatalf("expected 1 daemon auto-start call, got %d", startCalls)
	}
	if syncWorker != "al-cn-p0" {
		t.Fatalf("expected remote.sync for al-cn-p0, got %q", syncWorker)
	}
	if verifiedSock != "/home/dev/.curia-remote/agent.sock" {
		t.Fatalf("expected remote socket verification for agent.sock, got %q", verifiedSock)
	}

	// Second call when daemon is already running must NOT call StartDaemonFn again.
	if err := mgr.ensureRemoteBridgeReady(context.Background(), nil, "al-cn-p1", hc, "tok-456", rpaths, config.Load(home)); err != nil {
		t.Fatalf("2nd ensureRemoteBridgeReady failed: %v", err)
	}
	if startCalls != 1 {
		t.Fatalf("expected daemon auto-start skipped when already running, got %d", startCalls)
	}
}

func TestEnsureRemoteBridgeReadyAbortsOnFailure(t *testing.T) {
	hc := RemoteHostConfig{Alias: "gce", Target: "dev@gce-dev", TmuxSession: "curia-remote"}
	rpaths := makeRemoteWorkerPaths("/home/dev", "al-cn-p0")

	t.Run("DaemonAutoStartFails", func(t *testing.T) {
		home := t.TempDir()
		mgr := NewManager(Options{
			Home:  home,
			Sleep: func(time.Duration) {},
			StartDaemonFn: func(_ context.Context) error {
				return errors.New("boom: daemon binary missing")
			},
		})
		defer mgr.Shutdown()

		err := mgr.ensureRemoteBridgeReady(context.Background(), nil, "al-cn-p0", hc, "tok", rpaths, config.Load(home))
		if !errors.Is(err, ErrPrecondition) || !strings.Contains(err.Error(), "no local bridge daemon") {
			t.Fatalf("expected ErrPrecondition on daemon start failure, got %v", err)
		}
	})

	t.Run("RemoteSyncSkippedOrError", func(t *testing.T) {
		home := t.TempDir()
		sockPath := config.ResolveControlSocketPath(home)
		srv := uds.NewServer(home, sockPath)
		srv.OnRemoteSync = func(_ context.Context, _ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": false, "skipped": true}, nil
		}
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		mgr := NewManager(Options{Home: home, Sleep: func(time.Duration) {}})
		defer mgr.Shutdown()

		err := mgr.ensureRemoteBridgeReady(context.Background(), nil, "al-cn-p0", hc, "tok", rpaths, config.Load(home))
		if !errors.Is(err, ErrPrecondition) || !strings.Contains(err.Error(), "HostMux") {
			t.Fatalf("expected ErrPrecondition when HostMux disabled/skipped, got %v", err)
		}
	})

	t.Run("RemoteSocketMissingAfterSync", func(t *testing.T) {
		home := t.TempDir()
		sockPath := config.ResolveControlSocketPath(home)
		srv := uds.NewServer(home, sockPath)
		srv.OnRemoteSync = func(_ context.Context, _ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true, "connected": true}, nil
		}
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		mgr := NewManager(Options{
			Home:  home,
			Sleep: func(time.Duration) {},
			VerifyRemoteSockFn: func(_ context.Context, _ any, sp string) error {
				return errors.New("socket not found: " + sp)
			},
		})
		defer mgr.Shutdown()

		err := mgr.ensureRemoteBridgeReady(context.Background(), nil, "al-cn-p0", hc, "tok", rpaths, config.Load(home))
		if !errors.Is(err, ErrPrecondition) || !strings.Contains(err.Error(), "agent.sock") {
			t.Fatalf("expected ErrPrecondition when remote agent.sock missing, got %v", err)
		}
	})
}
