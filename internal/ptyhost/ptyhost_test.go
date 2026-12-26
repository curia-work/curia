package ptyhost

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestUTF8PumpMultiByteBoundariesAndFraming(t *testing.T) {
	var mu sync.Mutex
	var chunks []string
	var full strings.Builder
	done := make(chan struct{}, 1)

	want := "你好世界🚀Curia-" + strings.Repeat("中文🎉", 40)
	pump := NewUTF8PumpWithLimits(func(chunk string) error {
		if !utf8.ValidString(chunk) {
			t.Errorf("emitted invalid UTF-8 chunk: %q", chunk)
		}
		if len(chunk) > 64 {
			t.Errorf("chunk exceeded maxChunkBytes: %d > 64", len(chunk))
		}
		mu.Lock()
		chunks = append(chunks, chunk)
		full.WriteString(chunk)
		if full.String() == want {
			select {
			case done <- struct{}{}:
			default:
			}
		}
		mu.Unlock()
		return nil
	}, 1024*1024, 64)
	defer pump.Close()

	pump.StartLive()
	// Feed byte-by-byte to guarantee multi-byte UTF-8 runes are split across Push calls.
	raw := []byte(want)
	for i := 0; i < len(raw); i += 2 {
		end := i + 2
		if end > len(raw) {
			end = len(raw)
		}
		pump.Push(raw[i:end])
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		mu.Lock()
		got := full.String()
		mu.Unlock()
		t.Fatalf("timed out; got len=%d want len=%d", len(got), len(want))
	}

	mu.Lock()
	if len(chunks) < 2 {
		t.Fatalf("expected chunked framing, got %d chunk(s)", len(chunks))
	}
	mu.Unlock()
}

func TestRingBufferModesAndCapture(t *testing.T) {
	rb := NewRingBuffer(1024, 100, 30)
	rb.Append([]byte("\x1b[?1049h\x1b[?25lHello\r\nWorld\x1b[32m!\x1b[0m\r\n"))
	cur := rb.CursorState()
	if cur.Visible || !cur.AlternateOn || cur.PaneWidth != 100 || cur.PaneHeight != 30 {
		t.Fatalf("unexpected cursor state: %+v", cur)
	}
	screen := rb.CaptureScreen(10)
	if !strings.Contains(screen, "Hello") || !strings.Contains(screen, "World!") {
		t.Fatalf("unexpected captured screen: %q", screen)
	}
	rb.Append([]byte("\x1b[?25h\x1b[?1049l"))
	cur = rb.CursorState()
	if !cur.Visible || cur.AlternateOn {
		t.Fatalf("expected visible cursor and normal screen: %+v", cur)
	}
}

func TestShellManagerInteractiveAndResize(t *testing.T) {
	mgr := NewShellManager(4)
	defer mgr.ShutdownAll()

	sh, err := mgr.Create(CreateShellOptions{
		CWD:   t.TempDir(),
		Title: "test-sh",
		Cols:  80,
		Rows:  24,
		Cmd:   []string{"/bin/sh", "-i"},
	})
	if err != nil {
		t.Fatalf("Create shell: %v", err)
	}

	var mu sync.Mutex
	var out bytes.Buffer
	snap, detach := sh.PTY.SnapshotAndAttach(func(_ string, chunk []byte) {
		mu.Lock()
		out.Write(chunk)
		mu.Unlock()
	})
	mu.Lock()
	out.Write(snap)
	mu.Unlock()
	defer detach()

	// Resize PTY to 105x33 and verify stty reports exact dimensions inside the child!
	if err := mgr.Resize(sh.ID, 105, 33); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if err := sh.PTY.WriteString("stty size; printf 'CURIA_PTY_OK\\n'\n"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		s := out.String()
		mu.Unlock()
		if strings.Contains(s, "CURIA_PTY_OK") && strings.Contains(s, "33 105") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	mu.Lock()
	got := out.String()
	mu.Unlock()
	if !strings.Contains(got, "CURIA_PTY_OK") {
		t.Fatalf("missing echo marker in PTY output: %q", got)
	}
	if !strings.Contains(got, "33 105") {
		t.Fatalf("expected resized stty size '33 105', got: %q", got)
	}

	if err := mgr.Delete(sh.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if sh.PTY.IsAlive() {
		t.Fatal("expected shell PTY to be dead after Delete")
	}
}

func TestSnapshotAndAttachNoBoundaryDuplicates(t *testing.T) {
	// Emit 120 distinct numbered lines while concurrently calling SnapshotAndAttach mid-stream;
	// verify every line in the combined stream appears at most once (zero duplicated boundary bytes).
	sess, err := StartSession(SpawnOptions{
		Name:     "boundary-test",
		CWD:      t.TempDir(),
		Cols:     80,
		Rows:     24,
		RingSize: 256 * 1024,
		Cmd: []string{
			"/bin/sh", "-c",
			"i=1; while [ $i -le 120 ]; do printf 'LINE_%04d\\n' $i; i=$((i+1)); done; sleep 0.1",
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Kill()

	time.Sleep(15 * time.Millisecond)

	var mu sync.Mutex
	var live bytes.Buffer
	snap, detach := sess.SnapshotAndAttach(func(_ string, chunk []byte) {
		mu.Lock()
		live.Write(chunk)
		mu.Unlock()
	})
	<-sess.Done()
	detach()

	mu.Lock()
	combined := string(snap) + live.String()
	mu.Unlock()

	seen := map[string]int{}
	for _, rawLine := range strings.Split(combined, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "LINE_") {
			seen[line]++
			if seen[line] > 1 {
				t.Fatalf("duplicate boundary line detected in SnapshotAndAttach stream: %q appeared %d times", line, seen[line])
			}
		}
	}
	if len(seen) != 120 {
		t.Fatalf("expected all 120 distinct lines without drops, got %d", len(seen))
	}
}
