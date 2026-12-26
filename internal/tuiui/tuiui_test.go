package tuiui

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/daemon"
	"github.com/curia-work/curia/internal/queue"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestPushDashboardAndSidebarLiveUpdates(t *testing.T) {
	home := t.TempDir()
	qs := queue.NewStore(home)
	_, _ = qs.AddQueueItem("Approve thin TUI push?", queue.AddQueueOptions{})

	d, err := daemon.New(daemon.Options{
		Home:          home,
		Host:          "127.0.0.1",
		Port:          0,
		StateThrottle: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer d.Stop()

	// 1. One-shot sidebar render
	var sideBuf bytes.Buffer
	if err := RunSidebar(context.Background(), ClientOptions{
		Home:    home,
		Worker:  "w-demo",
		NoColor: true,
		Once:    true,
		Out:     &sideBuf,
	}); err != nil {
		t.Fatalf("RunSidebar once: %v", err)
	}
	if !strings.Contains(sideBuf.String(), "SIDEBAR · w-demo") {
		t.Fatalf("unexpected sidebar output: %q", sideBuf.String())
	}

	// 2. Live push dashboard receives queue update via /ws/events with zero polling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &syncBuffer{}
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunDashboard(ctx, ClientOptions{
			Home:    home,
			NoColor: true,
			Out:     out,
		})
	}()

	// Wait for initial render
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "Approve thin TUI push?") {
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "Approve thin TUI push?") {
		t.Fatalf("initial dashboard frame missing queue item: %q", out.String())
	}

	// Add a new notice and trigger broadcast -> dashboard re-renders via push!
	_, _ = qs.AddNotice("Pushed notice item", "test")
	d.Events.BroadcastStateUpdated(d.StateSnapshot(false), true, "test-push", false)

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "Pushed notice item") {
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "Pushed notice item") {
		t.Fatalf("pushed update never reached thin dashboard: %q", out.String())
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("RunDashboard exit error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunDashboard did not exit after ctx cancel")
	}
}
