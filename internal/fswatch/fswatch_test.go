package fswatch

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestWatcherCuriaHomeAtomicRenameAndDebounce(t *testing.T) {
	home := t.TempDir()
	w, err := New(Options{Debounce: 40 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()

	if err := w.WatchCuriaHome(home); err != nil {
		t.Fatalf("WatchCuriaHome: %v", err)
	}

	got := make(chan BatchEvent, 16)
	unsub := w.Subscribe(func(b BatchEvent) {
		got <- b
	})
	defer unsub()

	// 1. Atomic write (temp file + rename) to registry.json should emit CategoryRegistry
	//    and ignore the hidden .tmp staging file.
	tmp := filepath.Join(home, ".registry.json.123.tmp")
	if err := os.WriteFile(tmp, []byte(`{"workers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(home, "registry.json")); err != nil {
		t.Fatal(err)
	}

	select {
	case ev := <-got:
		if !ev.Has(CategoryRegistry) {
			t.Fatalf("expected CategoryRegistry, got %+v", ev.Categories)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for registry.json event")
	}

	// 2. Burst writes to queue.md and notices.md coalesce into a single debounced batch.
	for i := 0; i < 6; i++ {
		_ = os.WriteFile(filepath.Join(home, "queue.md"), []byte("# queue\n"), 0o644)
		_ = os.WriteFile(filepath.Join(home, "notices.md"), []byte("# notices\n"), 0o644)
	}

	seenQ, seenN := false, false
	deadline := time.After(2 * time.Second)
	for !(seenQ && seenN) {
		select {
		case ev := <-got:
			if ev.Has(CategoryQueue) {
				seenQ = true
			}
			if ev.Has(CategoryNotices) {
				seenN = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for queue/notices (seenQ=%v seenN=%v)", seenQ, seenN)
		}
	}
}

func TestWatcherTranscriptAndAgyWAL(t *testing.T) {
	dir := t.TempDir()
	trDir := filepath.Join(dir, "transcripts")
	agyDir := filepath.Join(dir, "conversations")

	w, err := New(Options{Debounce: 30 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if err := w.AddTranscriptDir(trDir); err != nil {
		t.Fatal(err)
	}
	if err := w.AddAgyDBDir(agyDir); err != nil {
		t.Fatal(err)
	}

	got := make(chan BatchEvent, 16)
	w.Subscribe(func(b BatchEvent) { got <- b })

	if err := os.WriteFile(filepath.Join(trDir, "sess-1.jsonl"), []byte(`{"type":"turn"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyDir, "conv-1.db-wal"), []byte("wal-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	seenTR, seenWAL := false, false
	deadline := time.After(2 * time.Second)
	for !(seenTR && seenWAL) {
		select {
		case ev := <-got:
			if ev.Has(CategoryTranscript) {
				seenTR = true
			}
			if ev.Has(CategoryAgyWAL) {
				seenWAL = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for transcript/wal (seenTR=%v seenWAL=%v)", seenTR, seenWAL)
		}
	}
}

func TestWatcherCloseNoGoroutineLeak(t *testing.T) {
	before := runtime.NumGoroutine()
	dir := t.TempDir()
	for i := 0; i < 5; i++ {
		w, err := New(Options{Debounce: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WatchCuriaHome(dir); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		// Double close must be safe.
		_ = w.Close()
	}
	time.Sleep(100 * time.Millisecond)
	after := runtime.NumGoroutine()
	if after > before+2 {
		t.Fatalf("goroutine leak detected: before=%d after=%d", before, after)
	}
}

func TestWatcherDirRemoveRecreateAndLazyEventsDir(t *testing.T) {
	home := t.TempDir()
	trDir := filepath.Join(home, "transcripts")

	w, err := New(Options{Debounce: 30 * time.Millisecond, MaxWait: 120 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// WatchCuriaHome BEFORE events/ exists!
	if err := w.WatchCuriaHome(home); err != nil {
		t.Fatal(err)
	}
	if err := w.AddTranscriptDir(trDir); err != nil {
		t.Fatal(err)
	}

	got := make(chan BatchEvent, 32)
	unsub := w.Subscribe(func(b BatchEvent) { got <- b })
	defer unsub()

	// 1. Create events/ lazily after WatchCuriaHome and write an event file -> MUST be detected!
	evDir := filepath.Join(home, "events")
	if err := os.MkdirAll(evDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evDir, "000001.json"), []byte(`{"id":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-got:
			if ev.Has(CategoryEvents) {
				goto eventsOK
			}
		case <-deadline:
			t.Fatal("timed out waiting for CategoryEvents after lazy creation of events/")
		}
	}
eventsOK:

	// 2. Delete & recreate trDir via RemoveAll + MkdirAll, then write new .jsonl -> MUST still receive event!
	if err := os.RemoveAll(trDir); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if err := os.MkdirAll(trDir, 0o755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(trDir, "recreated.jsonl"), []byte(`{"ok":true}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline = time.After(2 * time.Second)
	for {
		select {
		case ev := <-got:
			if ev.Has(CategoryTranscript) {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for CategoryTranscript after RemoveAll + MkdirAll directory recreation")
		}
	}
}

func TestWatcherWriteStormFlushesWithinMaxWait(t *testing.T) {
	home := t.TempDir()
	w, err := New(Options{Debounce: 60 * time.Millisecond, MaxWait: 180 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if err := w.WatchCuriaHome(home); err != nil {
		t.Fatal(err)
	}

	flushed := make(chan time.Time, 32)
	unsub := w.Subscribe(func(b BatchEvent) {
		if b.Has(CategoryQueue) {
			flushed <- time.Now()
		}
	})
	defer unsub()

	// Continuous write storm every 15ms (< 60ms debounce) for 500ms; maxWait (180ms) MUST prevent starvation!
	start := time.Now()
	qPath := filepath.Join(home, "queue.md")
	doneStorm := make(chan struct{})
	go func() {
		defer close(doneStorm)
		for i := 0; i < 34; i++ {
			_ = os.WriteFile(qPath, []byte("# storm\n"), 0o644)
			time.Sleep(15 * time.Millisecond)
		}
	}()

	select {
	case ts := <-flushed:
		if ts.Sub(start) > 350*time.Millisecond {
			t.Fatalf("first flush arrived too late (%v > 350ms); debounce starved!", ts.Sub(start))
		}
	case <-time.After(400 * time.Millisecond):
		t.Fatal("debounce starved under continuous <20ms write storm (no flush within maxWait)")
	}
	<-doneStorm
}
