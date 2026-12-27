package worker

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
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

	hc := RemoteHostConfig{Alias: "rem", Target: "user@remote-host", TmuxSession: "curia-remote"}
	rpaths := makeRemoteWorkerPaths("/home/remoteuser", "rem-worker-1")

	if err := mgr.ensureRemoteBridgeReady(context.Background(), nil, "rem-worker-1", hc, "tok-123", rpaths, config.Load(home)); err != nil {
		t.Fatalf("ensureRemoteBridgeReady failed: %v", err)
	}
	if startCalls != 1 {
		t.Fatalf("expected 1 daemon auto-start call, got %d", startCalls)
	}
	if syncWorker != "rem-worker-1" {
		t.Fatalf("expected remote.sync for rem-worker-1, got %q", syncWorker)
	}
	if verifiedSock != "/home/remoteuser/.curia-remote/agent.sock" {
		t.Fatalf("expected remote socket verification for agent.sock, got %q", verifiedSock)
	}

	// Second call when daemon is already running must NOT call StartDaemonFn again.
	if err := mgr.ensureRemoteBridgeReady(context.Background(), nil, "rem-worker-2", hc, "tok-456", rpaths, config.Load(home)); err != nil {
		t.Fatalf("2nd ensureRemoteBridgeReady failed: %v", err)
	}
	if startCalls != 1 {
		t.Fatalf("expected daemon auto-start skipped when already running, got %d", startCalls)
	}
}

func TestEnsureRemoteBridgeReadyConcurrentAutoStartSerialized(t *testing.T) {
	home := t.TempDir()
	sockPath := config.ResolveControlSocketPath(home)

	var srvMu sync.Mutex
	var srv *uds.Server
	var startCalls atomic.Int32

	mgr := NewManager(Options{
		Home:  home,
		Sleep: func(time.Duration) {},
		StartDaemonFn: func(_ context.Context) error {
			startCalls.Add(1)
			time.Sleep(50 * time.Millisecond)
			s := uds.NewServer(home, sockPath)
			s.OnRemoteSync = func(_ context.Context, params map[string]any) (map[string]any, error) {
				return map[string]any{"ok": true, "connected": true, "worker": params["worker"]}, nil
			}
			if err := s.Start(); err != nil {
				return err
			}
			srvMu.Lock()
			srv = s
			srvMu.Unlock()
			return nil
		},
		VerifyRemoteSockFn: func(_ context.Context, _ any, _ string) error {
			return nil
		},
	})
	defer func() {
		srvMu.Lock()
		if srv != nil {
			_ = srv.Close()
		}
		srvMu.Unlock()
		_ = mgr.Shutdown()
	}()

	hc := RemoteHostConfig{Alias: "rem", Target: "user@remote-host", TmuxSession: "curia-remote"}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for _, w := range []string{"rem-w1", "rem-w2", "rem-w3", "rem-w4"} {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			rpaths := makeRemoteWorkerPaths("/home/remoteuser", w)
			errs <- mgr.ensureRemoteBridgeReady(context.Background(), nil, w, hc, "tok-"+w, rpaths, config.Load(home))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ensureRemoteBridgeReady failed: %v", err)
		}
	}
	if got := startCalls.Load(); got != 1 {
		t.Fatalf("expected .daemon-start.lock to serialize auto-start to 1 call, got %d", got)
	}
}

func TestEnsureRemoteBridgeReadyAbortsOnFailure(t *testing.T) {
	hc := RemoteHostConfig{Alias: "rem", Target: "user@remote-host", TmuxSession: "curia-remote"}
	rpaths := makeRemoteWorkerPaths("/home/remoteuser", "rem-worker-1")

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

		err := mgr.ensureRemoteBridgeReady(context.Background(), nil, "rem-worker-1", hc, "tok", rpaths, config.Load(home))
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

		err := mgr.ensureRemoteBridgeReady(context.Background(), nil, "rem-worker-1", hc, "tok", rpaths, config.Load(home))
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

		err := mgr.ensureRemoteBridgeReady(context.Background(), nil, "rem-worker-1", hc, "tok", rpaths, config.Load(home))
		if !errors.Is(err, ErrPrecondition) || !strings.Contains(err.Error(), "agent.sock") {
			t.Fatalf("expected ErrPrecondition when remote agent.sock missing, got %v", err)
		}
	})
}
