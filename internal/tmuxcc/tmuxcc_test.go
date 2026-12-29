package tmuxcc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestDecodeTmuxOctal(t *testing.T) {
	// Octal ANSI + UTF-8 Chinese ("你好") + literal backslash + newline
	in := []byte(`\033[32m\344\275\240\345\245\275\\ok\012`)
	got := DecodeTmuxOctal(in)
	want := []byte("\x1b[32m你好\\ok\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("DecodeTmuxOctal mismatch:\n got: %q\nwant: %q", got, want)
	}

	// Raw UTF-8 pass-through (under tmux -u)
	rawUTF8 := []byte("中文 UTF-8 测试")
	if got := DecodeTmuxOctal(rawUTF8); !bytes.Equal(got, rawUTF8) {
		t.Fatalf("raw UTF-8 mismatch: got %q want %q", got, rawUTF8)
	}
}

func TestValidateControlCommand(t *testing.T) {
	valid := []string{
		`list-panes -s -F "#{pane_id}"`,
		`send-keys -H -t "%0" -- 61 62 0d`,
		`set-buffer -b "curia-cc-123" -- "hello; world # ok"`,
		`display-message -p '#{window_id};#{pane_id}'`,
		`if-shell true { display-message "a;b" }`,
	}
	for _, cmd := range valid {
		if err := ValidateControlCommand(cmd); err != nil {
			t.Errorf("expected valid command %q, got error: %v", cmd, err)
		}
	}

	invalid := []string{
		"",
		"# comment line",
		"list-panes\nlist-windows",
		"list-panes\rlist-windows",
		"list-panes ; list-windows",
		`send-keys -t "%0" a; kill-server`,
	}
	for _, cmd := range invalid {
		if err := ValidateControlCommand(cmd); err == nil {
			t.Errorf("expected invalid command %q to be rejected", cmd)
		}
	}
}

func TestParserStateMachine(t *testing.T) {
	p := NewParser()

	// Unsolicited block (flags=0)
	if item := p.FeedLine([]byte("\x1bP1000p%begin 1700000000 1 0\n")); item != nil {
		t.Fatalf("unexpected item on begin: %+v", item)
	}
	if item := p.FeedLine([]byte("banner\n")); item != nil {
		t.Fatalf("unexpected item inside block: %+v", item)
	}
	item := p.FeedLine([]byte("%end 1700000000 1 0\n"))
	if item == nil || item.Response == nil || !item.Response.OK || item.Response.Flags != 0 || item.Response.Output != "banner" {
		t.Fatalf("unexpected unsolicited response: %+v", item)
	}

	// Client command response (flags=1) with %error
	p.FeedLine([]byte("%begin 1700000001 2 1\n"))
	p.FeedLine([]byte("can't find pane: %99\n"))
	item = p.FeedLine([]byte("%error 1700000001 2 1\n"))
	if item == nil || item.Response == nil || item.Response.OK || item.Response.Output != "can't find pane: %99" {
		t.Fatalf("unexpected error response: %+v", item)
	}

	// Async notifications
	cases := []struct {
		line     string
		wantType string
		check    func(ev *Event) bool
	}{
		{
			line:     `%output %3 hello\012\344\270\255\346\226\207`,
			wantType: "output",
			check:    func(ev *Event) bool { return ev.PaneID == "%3" && string(ev.Data) == "hello\n中文" },
		},
		{
			line:     `%extended-output %4 12 : \033[1mhi`,
			wantType: "output",
			check: func(ev *Event) bool {
				return ev.PaneID == "%4" && ev.AgeMs != nil && *ev.AgeMs == 12 && string(ev.Data) == "\x1b[1mhi"
			},
		},
		{
			line:     "%window-add @2",
			wantType: "window-add",
			check:    func(ev *Event) bool { return ev.WindowID == "@2" },
		},
		{
			line:     "%window-close @2",
			wantType: "window-close",
			check:    func(ev *Event) bool { return ev.WindowID == "@2" },
		},
		{
			line:     "%window-renamed @2 my-worker",
			wantType: "window-renamed",
			check:    func(ev *Event) bool { return ev.WindowID == "@2" && ev.Name == "my-worker" },
		},
		{
			line:     "%layout-change @2 bb62,80x24,0,0,1 bb62,80x24,0,0,1 *",
			wantType: "layout-change",
			check:    func(ev *Event) bool { return ev.WindowID == "@2" && ev.Layout == "bb62,80x24,0,0,1" },
		},
	}
	for _, tc := range cases {
		it := p.FeedLine([]byte(tc.line + "\n"))
		if it == nil || it.Event == nil || it.Event.Type != tc.wantType || !tc.check(it.Event) {
			t.Fatalf("line %q parsed unexpectedly: %+v", tc.line, it)
		}
	}
}

func TestKillIsolatedServerRefusesUnsafeTargets(t *testing.T) {
	badCases := []struct {
		dir  string
		sock string
	}{
		{"", "curia-test"},
		{"/tmp", "curia-test"},
		{os.TempDir(), "curia-test"},
		{"/home/dev/curia-tmp", "curia-test"},
		{"relative/tmp", "curia-test"},
		{"/tmp/curia-safe-dir", ""},
		{"/tmp/curia-safe-dir", "default"},
	}
	for _, tc := range badCases {
		if err := KillIsolatedServer(tc.dir, tc.sock, "sess"); err == nil {
			t.Fatalf("expected KillIsolatedServer(%q, %q) to refuse", tc.dir, tc.sock)
		}
	}
}

func TestRealIsolatedTmuxControlMode(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}

	// Strictly isolated TMUX_TMPDIR, cleared TMUX env, and unique non-default socket; NEVER touches host tmux!
	tmpDir, err := os.MkdirTemp("", "curia-tmux-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Setenv("TMUX_TMPDIR", tmpDir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	var rb [4]byte
	_, _ = rand.Read(rb[:])
	sockName := "curia-cc-" + hex.EncodeToString(rb[:])
	sessionName := "cc-test"

	t.Cleanup(func() {
		_ = KillIsolatedServer(tmpDir, sockName, sessionName)
		_ = os.RemoveAll(tmpDir)
	})

	client, err := StartLocal(LocalOptions{
		Session:         sessionName,
		SocketName:      sockName,
		TmuxTmpDir:      tmpDir,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("StartLocal tmux -C failed: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Query panes and enable auto-mute.
	panes, err := client.ListPanes(ctx)
	if err != nil || len(panes) == 0 {
		t.Fatalf("ListPanes failed: panes=%v err=%v", panes, err)
	}
	pane0 := panes[0]
	client.EnableAutoMute(ctx, 5)

	// Verify pane0 is initially muted before any subscriber attaches.
	if !client.IsPaneMuted(pane0) {
		t.Fatalf("expected pane %s to be muted after EnableAutoMute", pane0)
	}

	// Start a simple `cat` echo process inside pane0 via SendCommand so raw bytes echo back cleanly.
	if _, err := client.SendCommand(ctx, fmt.Sprintf("respawn-pane -k -t %s %s", TmuxQuote(pane0), TmuxQuote("stty -echo; cat"))); err != nil {
		t.Fatalf("respawn-pane cat failed: %v", err)
	}
	time.Sleep(150 * time.Millisecond)

	// Attach 3 concurrent subscribers to pane0 (ref-counted unmute without deadlock/race).
	const numSubs = 3
	var mu sync.Mutex
	collected := make([][]byte, numSubs)
	unsubs := make([]func(), numSubs)

	var subWG sync.WaitGroup
	for i := 0; i < numSubs; i++ {
		i := i
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			u, uerr := client.SubscribePaneOutput(ctx, pane0, func(_ string, data []byte) {
				mu.Lock()
				collected[i] = append(collected[i], data...)
				mu.Unlock()
			})
			if uerr != nil {
				t.Errorf("SubscribePaneOutput[%d]: %v", i, uerr)
				return
			}
			mu.Lock()
			unsubs[i] = u
			mu.Unlock()
		}()
	}
	subWG.Wait()

	if client.IsPaneMuted(pane0) {
		t.Fatalf("expected pane %s to be unmuted while subscribers active", pane0)
	}

	// Send UTF-8 Chinese + ANSI escape sequence via `send-keys -H` and measure echo latency!
	payload := "你好世界-Phase1B-\x1b[36mANSI\x1b[0m\n"
	t0 := time.Now()
	if err := client.SendRawBytes(ctx, pane0, []byte(payload)); err != nil {
		t.Fatalf("SendRawBytes failed: %v", err)
	}

	// Wait until all 3 subscribers receive the UTF-8 + ANSI echo.
	deadline := time.Now().Add(4 * time.Second)
	for {
		mu.Lock()
		allGot := true
		for i := 0; i < numSubs; i++ {
			if !strings.Contains(string(collected[i]), "你好世界-Phase1B-") {
				allGot = false
				break
			}
		}
		mu.Unlock()
		if allGot {
			break
		}
		if time.Now().After(deadline) {
			mu.Lock()
			t.Fatalf("timed out waiting for UTF-8 echo across %d subscribers; got[0]=%q", numSubs, string(collected[0]))
			mu.Unlock()
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Logf("tmux -CC send-keys -H UTF-8 + ANSI echo across %d concurrent subscribers completed in %v", numSubs, time.Since(t0))

	// Verify ANSI bytes were decoded properly too.
	mu.Lock()
	for i := 0; i < numSubs; i++ {
		if !bytes.Contains(collected[i], []byte("\x1b[36mANSI\x1b[0m")) {
			t.Errorf("subscriber %d missing ANSI sequence: %q", i, string(collected[i]))
		}
	}
	mu.Unlock()

	// Unsubscribe 2 of 3 -> pane MUST stay unmuted.
	unsubs[0]()
	unsubs[1]()
	if client.IsPaneMuted(pane0) {
		t.Fatalf("pane %s muted prematurely while 1 subscriber still active", pane0)
	}

	// Unsubscribe last subscriber -> pane MUST automatically re-mute!
	unsubs[2]()
	if !client.IsPaneMuted(pane0) {
		t.Fatalf("expected pane %s to re-mute after last subscriber unsubscribed", pane0)
	}

	// Create a new window and verify %window-add event fires and auto-mutes the new pane.
	winAddCh := make(chan string, 4)
	unsubWin := client.OnEvent("window-add", func(ev Event) {
		select {
		case winAddCh <- ev.WindowID:
		default:
		}
	})
	defer unsubWin()

	if _, err := client.SendCommand(ctx, `new-window -d -n "w2" "sleep 30"`); err != nil {
		t.Fatalf("new-window failed: %v", err)
	}
	select {
	case wid := <-winAddCh:
		if wid == "" {
			t.Fatalf("empty window ID in window-add")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("did not receive %%window-add event")
	}

	// Close cleanly and ensure zero lingering client state.
	if err := client.Close(); err != nil {
		t.Logf("client.Close returned: %v", err)
	}
	if client.Connected() {
		t.Fatalf("expected client.Connected()==false after Close")
	}
}

// Regression #5A: Calling client.Close() inside an OnDisconnect callback MUST NOT deadlock!
func TestTmuxCCOnDisconnectCallsCloseNoDeadlock(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, inR) }()

	client := Attach(Stream{
		Stdin:  inW,
		Stdout: outR,
		Close: func() error {
			_ = inW.Close()
			_ = outW.Close()
			return nil
		},
	})

	closedCh := make(chan struct{})
	client.OnDisconnect(func(_ string) {
		_ = client.Close()
		close(closedCh)
	})

	// Trigger unexpected EOF on stdout.
	_ = outW.Close()

	select {
	case <-closedCh:
	case <-time.After(1 * time.Second):
		t.Fatalf("DEADLOCK: OnDisconnect calling client.Close() hung!")
	}
}

// Regression #5B: Calling unsub() inside a SubscribePaneOutput callback MUST complete in <200ms
// (never blocking readLoop or stalling for the 2s muteCtx timeout!).
func TestTmuxCCCallbackUnsubFastNoDeadlock(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	var cmdMu sync.Mutex
	var receivedCmds []string

	var outMu sync.Mutex
	writeOut := func(s string) {
		outMu.Lock()
		_, _ = io.WriteString(outW, s)
		outMu.Unlock()
	}

	// Fake tmux control server responding to every stdin command with %begin/%end (flags=1).
	go func() {
		defer outW.Close()
		sc := bufio.NewScanner(inR)
		seq := 1
		for sc.Scan() {
			line := sc.Text()
			cmdMu.Lock()
			receivedCmds = append(receivedCmds, line)
			cmdMu.Unlock()
			if line == "detach-client" {
				return
			}
			writeOut(fmt.Sprintf("%%begin 1700000000 %d 1\n%%end 1700000000 %d 1\n", seq, seq))
			seq++
		}
	}()

	client := Attach(Stream{
		Stdin:  inW,
		Stdout: outR,
		Close: func() error {
			_ = inW.Close()
			_ = inR.Close()
			return nil
		},
	})
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	unsubDone := make(chan time.Duration, 1)
	var unsubFn func()
	var err error
	unsubFn, err = client.SubscribePaneOutput(ctx, "%0", func(_ string, _ []byte) {
		t0 := time.Now()
		unsubFn()
		select {
		case unsubDone <- time.Since(t0):
		default:
		}
	})
	if err != nil {
		t.Fatalf("SubscribePaneOutput: %v", err)
	}

	// Emit %output for %0 to invoke the callback that calls unsub().
	writeOut("%output %0 hello\\012\n")

	select {
	case dur := <-unsubDone:
		if dur > 300*time.Millisecond {
			t.Fatalf("unsub() inside callback stalled for %v (readLoop deadlock/timeout!)", dur)
		}
		t.Logf("PASS: unsub() inside SubscribePaneOutput callback completed in %v", dur)
	case <-time.After(1 * time.Second):
		t.Fatalf("DEADLOCK: unsub() inside SubscribePaneOutput callback did not return")
	}

	if !client.IsPaneMuted("%0") {
		t.Fatalf("expected pane %%0 to be muted after unsub()")
	}
}

// Regression #5C: Concurrent %window-add auto-mute + EnableAutoMute + SubscribePaneOutput
// MUST serialize via paneGateMu and NEVER mistakenly mute an actively subscribed pane!
func TestTmuxCCAutoMuteWindowAddNoTOCTOU(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	var cmdMu sync.Mutex
	var pane1MuteEvents []string

	var outMu sync.Mutex
	writeOut := func(s string) {
		outMu.Lock()
		_, _ = io.WriteString(outW, s)
		outMu.Unlock()
	}

	// Fake tmux server answering list-panes with %1 and introducing slight delay to widen TOCTOU window.
	go func() {
		defer outW.Close()
		sc := bufio.NewScanner(inR)
		seq := 1
		for sc.Scan() {
			line := sc.Text()
			if line == "detach-client" {
				return
			}
			if strings.Contains(line, "%1:on") {
				cmdMu.Lock()
				pane1MuteEvents = append(pane1MuteEvents, "on")
				cmdMu.Unlock()
			} else if strings.Contains(line, "%1:off") {
				cmdMu.Lock()
				pane1MuteEvents = append(pane1MuteEvents, "off")
				cmdMu.Unlock()
			}
			if strings.HasPrefix(line, "list-panes") {
				time.Sleep(5 * time.Millisecond)
				writeOut(fmt.Sprintf("%%begin 1700000000 %d 1\n%%1\n%%end 1700000000 %d 1\n", seq, seq))
			} else {
				writeOut(fmt.Sprintf("%%begin 1700000000 %d 1\n%%end 1700000000 %d 1\n", seq, seq))
			}
			seq++
		}
	}()

	client := Attach(Stream{
		Stdin:  inW,
		Stdout: outR,
		Close: func() error {
			_ = inW.Close()
			_ = inR.Close()
			return nil
		},
	})
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client.EnableAutoMute(ctx, 5)

	// Concurrently fire %window-add @2 (whose pane is %1) while subscribing to %1 and calling EnableAutoMute!
	var unsub func()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			writeOut("%window-add @2\n")
			time.Sleep(2 * time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(3 * time.Millisecond)
		u, err := client.SubscribePaneOutput(ctx, "%1", func(_ string, _ []byte) {})
		if err != nil {
			t.Errorf("SubscribePaneOutput %%1: %v", err)
			return
		}
		unsub = u
		client.EnableAutoMute(ctx, 5)
	}()
	wg.Wait()
	time.Sleep(50 * time.Millisecond)

	// Because %1 still has an active subscriber, it MUST NOT be muted!
	if client.IsPaneMuted("%1") {
		t.Fatalf("TOCTOU BUG: actively subscribed pane %%1 ended up muted! history=%v", pane1MuteEvents)
	}
	if unsub != nil {
		unsub()
	}
}

func TestTmuxCCIgnoreSizeHasInteractiveClientAndReleaseWindowSize(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}

	tmpDir, err := os.MkdirTemp("", "curia-sz-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Setenv("TMUX_TMPDIR", tmpDir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	var rb [4]byte
	_, _ = rand.Read(rb[:])
	sockName := "curia-sz-" + hex.EncodeToString(rb[:])
	sessionName := "sz-test"

	t.Cleanup(func() {
		_ = KillIsolatedServer(tmpDir, sockName, sessionName)
		_ = os.RemoveAll(tmpDir)
	})

	client, err := StartLocal(LocalOptions{
		Session:         sessionName,
		SocketName:      sockName,
		TmuxTmpDir:      tmpDir,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("StartLocal tmux -C: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Control client starts with ignore-size enabled by default.
	flagsOut, err := client.SendCommand(ctx, `list-clients -F "#{client_control_mode}|#{client_flags}"`)
	if err != nil {
		t.Fatalf("list-clients flags: %v", err)
	}
	if !strings.Contains(flagsOut, "1|") || !strings.Contains(flagsOut, "ignore-size") {
		t.Fatalf("expected control client to have ignore-size on startup, got %q", flagsOut)
	}

	winID, err := client.SendCommand(ctx, `display-message -p "#{window_id}"`)
	if err != nil || strings.TrimSpace(winID) == "" {
		t.Fatalf("resolve window_id: %q err=%v", winID, err)
	}
	winID = strings.TrimSpace(winID)

	// 2. With only control client attached, HasInteractiveClient MUST be false.
	hasInteractive, err := client.HasInteractiveClient(ctx, winID)
	if err != nil {
		t.Fatalf("HasInteractiveClient (none): %v", err)
	}
	if hasInteractive {
		t.Fatalf("expected HasInteractiveClient=false with only -C client attached")
	}

	// 3. Attach a real interactive tmux client (190x48) on a PTY.
	attachCmd := exec.Command("tmux", "-L", sockName, "attach-session", "-t", sessionName)
	attachCmd.Env = append(IsolatedEnv(tmpDir), "TERM=xterm-256color")
	ptmx, err := pty.StartWithSize(attachCmd, &pty.Winsize{Cols: 190, Rows: 48})
	if err != nil {
		t.Fatalf("pty.StartWithSize interactive tmux: %v", err)
	}
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_, _ = io.Copy(io.Discard, ptmx)
	}()
	defer func() {
		_ = ptmx.Close()
		if attachCmd.Process != nil {
			_ = attachCmd.Process.Kill()
		}
		_ = attachCmd.Wait()
		<-drainDone
	}()

	getWinSize := func() string {
		out, gerr := client.SendCommand(ctx, fmt.Sprintf("display-message -p -t %s %s", TmuxQuote(winID), TmuxQuote("#{window_width}x#{window_height}")))
		if gerr != nil {
			return ""
		}
		return strings.TrimSpace(out)
	}

	// Wait for interactive client to attach and size window to 190 cols (height = 48 minus tmux status lines).
	var fullSize string
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ok, herr := client.HasInteractiveClient(ctx, winID)
		sz := getWinSize()
		if herr == nil && ok && strings.HasPrefix(sz, "190x") {
			fullSize = sz
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if ok, herr := client.HasInteractiveClient(ctx, winID); herr != nil || !ok {
		t.Fatalf("expected HasInteractiveClient=true after real PTY attach, got (%v, %v)", ok, herr)
	}
	if !strings.HasPrefix(fullSize, "190x") {
		t.Fatalf("expected interactive window width 190, got %q", getWinSize())
	}

	// 4. Simulate manual small-drawer override and verify ReleaseWindowSize restores fullSize + ignore-size.
	if err := client.SetIgnoreSize(ctx, false); err != nil {
		t.Fatalf("SetIgnoreSize(false): %v", err)
	}
	if err := client.SetWindowSize(ctx, winID, 95, 14); err != nil {
		t.Fatalf("SetWindowSize(95x14): %v", err)
	}
	if got := getWinSize(); got != "95x14" {
		t.Fatalf("expected window to shrink to 95x14 during simulated override, got %q", got)
	}

	if err := client.ReleaseWindowSize(ctx, winID); err != nil {
		t.Fatalf("ReleaseWindowSize: %v", err)
	}
	// P0-1 assertion: ReleaseWindowSize must clear window-size=manual (unset AFTER resize-window -A).
	wsOpt, err := client.SendCommand(ctx, fmt.Sprintf("display-message -p -t %s %s", TmuxQuote(winID), TmuxQuote("#{window-size}")))
	if err != nil {
		t.Fatalf("query window-size option: %v", err)
	}
	if strings.TrimSpace(wsOpt) == "manual" {
		t.Fatalf("P0-1 BUG: window-size remained %q after ReleaseWindowSize", strings.TrimSpace(wsOpt))
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && getWinSize() != fullSize {
		time.Sleep(30 * time.Millisecond)
	}
	if got := getWinSize(); got != fullSize {
		t.Fatalf("expected ReleaseWindowSize to restore %s, got %q", fullSize, got)
	}
	flagsAfter, err := client.SendCommand(ctx, `list-clients -F "#{client_control_mode}|#{client_flags}"`)
	if err != nil {
		t.Fatalf("list-clients after release: %v", err)
	}
	foundControlIgnore := false
	for _, line := range strings.Split(flagsAfter, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "1|") && strings.Contains(line, "ignore-size") {
			foundControlIgnore = true
			break
		}
	}
	if !foundControlIgnore {
		t.Fatalf("expected control client ignore-size restored after ReleaseWindowSize, got %q", flagsAfter)
	}
}

func TestTmuxCCHasInteractiveClientGroupedSession(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}

	tmpDir, err := os.MkdirTemp("", "curia-grp-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Setenv("TMUX_TMPDIR", tmpDir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	var rb [4]byte
	_, _ = rand.Read(rb[:])
	sockName := "curia-grp-" + hex.EncodeToString(rb[:])
	mainSess := "grp-main"
	groupedSess := "grp-view"

	t.Cleanup(func() {
		_ = KillIsolatedServer(tmpDir, sockName, mainSess)
		_ = os.RemoveAll(tmpDir)
	})

	client, err := StartLocal(LocalOptions{
		Session:         mainSess,
		SocketName:      sockName,
		TmuxTmpDir:      tmpDir,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("StartLocal tmux -C: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	winID, err := client.SendCommand(ctx, `display-message -p "#{window_id}"`)
	if err != nil || !strings.HasPrefix(strings.TrimSpace(winID), "@") {
		t.Fatalf("resolve window_id: %q err=%v", winID, err)
	}
	winID = strings.TrimSpace(winID)

	// Create a grouped session linked to mainSess sharing the same window @wid.
	if _, err := client.SendCommand(ctx, fmt.Sprintf("new-session -d -t %s -s %s", TmuxQuote(mainSess), TmuxQuote(groupedSess))); err != nil {
		t.Fatalf("create grouped session: %v", err)
	}

	if ok, herr := client.HasInteractiveClient(ctx, winID); herr != nil || ok {
		t.Fatalf("expected HasInteractiveClient=false before grouped attach, got (%v, %v)", ok, herr)
	}

	// Attach a real interactive client to groupedSess (NOT mainSess!).
	attachCmd := exec.Command("tmux", "-L", sockName, "attach-session", "-t", groupedSess)
	attachCmd.Env = append(IsolatedEnv(tmpDir), "TERM=xterm-256color")
	ptmx, err := pty.StartWithSize(attachCmd, &pty.Winsize{Cols: 160, Rows: 40})
	if err != nil {
		t.Fatalf("pty.StartWithSize grouped attach: %v", err)
	}
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_, _ = io.Copy(io.Discard, ptmx)
	}()
	stopGrouped := func() {
		_ = ptmx.Close()
		if attachCmd.Process != nil {
			_ = attachCmd.Process.Kill()
		}
		_ = attachCmd.Wait()
		<-drainDone
	}
	defer stopGrouped()

	deadline := time.Now().Add(4 * time.Second)
	detected := false
	for time.Now().Before(deadline) {
		ok, herr := client.HasInteractiveClient(ctx, winID)
		if herr == nil && ok {
			detected = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !detected {
		t.Fatalf("P1-4 BUG: HasInteractiveClient(%q) missed interactive client attached to grouped session %q", winID, groupedSess)
	}

	stopGrouped()
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ok, herr := client.HasInteractiveClient(ctx, winID)
		if herr == nil && !ok {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("expected HasInteractiveClient(%q)=false after grouped client detached", winID)
}

func TestTmuxCCSendRawBytesEscapeAndArrowKeys(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	tmpDir, err := os.MkdirTemp("", "curia-cckeys-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sockName := fmt.Sprintf("ck-%d", time.Now().UnixNano()%1000000)
	sessName := "keys-test"
	t.Cleanup(func() {
		_ = KillIsolatedServer(tmpDir, sockName, sessName)
		_ = os.RemoveAll(tmpDir)
	})

	client, err := StartLocal(LocalOptions{
		Session:         sessName,
		SocketName:      sockName,
		TmuxTmpDir:      tmpDir,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("StartLocal: %v", err)
	}
	defer func() {
		_ = client.Close()
		_ = KillIsolatedServer(tmpDir, sockName, sessName)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	paneID, err := client.SendCommand(ctx, fmt.Sprintf("display-message -p -t %s %s", TmuxQuote(sessName), TmuxQuote("#{pane_id}")))
	if err != nil {
		t.Fatalf("resolve pane_id: %v", err)
	}
	paneID = strings.TrimSpace(paneID)

	var mu sync.Mutex
	var out bytes.Buffer
	unsub, err := client.SubscribePaneOutput(ctx, paneID, func(_ string, data []byte) {
		mu.Lock()
		out.Write(data)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("SubscribePaneOutput: %v", err)
	}
	defer unsub()

	// Run a zero-buffering raw TTY echo loop (`stty raw -echo; printf READY; exec cat`)
	// so we synchronize deterministically on READY before sending Escape/Arrow sequences
	// and assert exact byte-for-byte delivery across GNU, Alpine BusyBox, and macOS.
	readerCmd := `stty raw -echo; printf READY; exec cat`
	if _, err := client.SendCommand(ctx, fmt.Sprintf("respawn-pane -k -t %s %s", TmuxQuote(paneID), TmuxQuote(readerCmd))); err != nil {
		t.Fatalf("respawn-pane raw echo: %v", err)
	}

	readyDeadline := time.Now().Add(4 * time.Second)
	for {
		mu.Lock()
		ready := bytes.Contains(out.Bytes(), []byte("READY"))
		mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(readyDeadline) {
			mu.Lock()
			t.Fatalf("timed out waiting for raw echo READY; got %q", out.Bytes())
			mu.Unlock()
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Send: Escape (\x1b), ArrowUp (\x1b[A), App ArrowUp (\x1bOA), ArrowDown (\x1b[B), Shift+Tab (\x1b[Z), sentinel END
	seqs := [][]byte{
		{0x1b},
		{0x1b, '[', 'A'},
		{0x1b, 'O', 'A'},
		{0x1b, '[', 'B'},
		{0x1b, '[', 'Z'},
		[]byte("END"),
	}
	for _, seq := range seqs {
		if err := client.SendRawBytes(ctx, paneID, seq); err != nil {
			t.Fatalf("SendRawBytes(%x): %v", seq, err)
		}
	}

	wantSeq := []byte("\x1b\x1b[A\x1bOA\x1b[B\x1b[ZEND")
	deadline := time.Now().Add(4 * time.Second)
	for {
		mu.Lock()
		got := append([]byte(nil), out.Bytes()...)
		mu.Unlock()
		if bytes.Contains(got, wantSeq) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for raw Escape/Arrow bytes; got %x (%q), want substring %x", got, string(got), wantSeq)
		}
		time.Sleep(15 * time.Millisecond)
	}
}
