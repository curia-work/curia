package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/ptyhost"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/umb"
)

func TestRealUsageProviderCostAndQuota_PopulatesFlatAndBuckets(t *testing.T) {
	home := t.TempDir()
	now := time.Now().UTC()
	reset5h := now.Add(2 * time.Hour).Format(time.RFC3339)
	reset7d := now.Add(48 * time.Hour).Format(time.RFC3339)

	quotaDoc := map[string]any{
		"engine":     "agy",
		"ts":         float64(now.Unix()),
		"updated_at": now.Format(time.RFC3339),
		"buckets": []map[string]any{
			{"id": "gemini-5h", "remaining_fraction": 0.72, "reset_time": reset5h},
			{"id": "gemini-weekly", "remaining_fraction": 0.45, "reset_time": reset7d},
		},
	}
	b, _ := json.Marshal(quotaDoc)
	if err := os.WriteFile(filepath.Join(home, "agy-quota.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	p := NewRealUsageProvider()
	out := p.CostAndQuota(home, map[string]any{"agy_secretary_model": "gemini-4-neon-high"}, nil)

	if got, ok := out["agy_5h_used_pct"].(float64); !ok || got != 28.0 {
		t.Fatalf("expected agy_5h_used_pct=28.0, got %#v", out["agy_5h_used_pct"])
	}
	if got, ok := out["agy_5h_remaining_pct"].(float64); !ok || got != 72.0 {
		t.Fatalf("expected agy_5h_remaining_pct=72.0, got %#v", out["agy_5h_remaining_pct"])
	}
	if out["agy_5h_reset_at"] != reset5h {
		t.Fatalf("expected agy_5h_reset_at=%q, got %#v", reset5h, out["agy_5h_reset_at"])
	}
	if got, ok := out["agy_7d_used_pct"].(float64); !ok || got != 55.0 {
		t.Fatalf("expected agy_7d_used_pct=55.0, got %#v", out["agy_7d_used_pct"])
	}
	if got, ok := out["agy_7d_remaining_pct"].(float64); !ok || got != 45.0 {
		t.Fatalf("expected agy_7d_remaining_pct=45.0, got %#v", out["agy_7d_remaining_pct"])
	}
	if out["agy_7d_reset_at"] != reset7d {
		t.Fatalf("expected agy_7d_reset_at=%q, got %#v", reset7d, out["agy_7d_reset_at"])
	}
	if out["buckets"] == nil || out["quota"] == nil {
		t.Fatalf("expected buckets and quota to be preserved: %#v", out)
	}
}

func TestDaemonAgyQuotaRefresher_AtomicRefreshAndSkipsRealBinaryInTests(t *testing.T) {
	// 1. Without AgyQuotaFetchFn, shouldRunAgyQuotaRefresher must NEVER run external agy binary in tests,
	// even if DisableFSWatch is false.
	dNoFn, err := New(Options{
		Home:           t.TempDir(),
		Host:           "127.0.0.1",
		Port:           0,
		DisableFSWatch: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if dNoFn.shouldRunAgyQuotaRefresher() {
		t.Fatalf("expected shouldRunAgyQuotaRefresher() == false in go test without injected AgyQuotaFetchFn")
	}

	// 2. With injected AgyQuotaFetchFn, daemon refreshes agy-quota.json atomically on startup.
	home := t.TempDir()
	var calls atomic.Int32
	reset5h := time.Now().UTC().Add(3 * time.Hour).Format(time.RFC3339)
	reset7d := time.Now().UTC().Add(96 * time.Hour).Format(time.RFC3339)

	d, err := New(Options{
		Home:                    home,
		Host:                    "127.0.0.1",
		Port:                    0,
		DisableFSWatch:          true,
		DisableLifecycle:        true,
		AgyQuotaRefreshInterval: 10 * time.Minute,
		AgyQuotaFetchFn: func(ctx context.Context) ([]byte, error) {
			calls.Add(1)
			payload := fmt.Sprintf(`{
				"command": {
					"data": {
						"groups": [{
							"name": "Gemini",
							"buckets": [
								{"id": "gemini-5h", "remaining_fraction": 0.85, "reset_time": %q},
								{"id": "gemini-weekly", "remaining_fraction": 0.62, "reset_time": %q}
							]
						}]
					}
				}
			}`, reset5h, reset7d)
			return []byte(payload), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	quotaPath := filepath.Join(home, "agy-quota.json")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(quotaPath); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw, err := os.ReadFile(quotaPath)
	if err != nil {
		t.Fatalf("expected agy-quota.json to be written by refresher: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("invalid agy-quota.json: %v", err)
	}
	if calls.Load() < 1 {
		t.Fatalf("expected AgyQuotaFetchFn to be called at least once")
	}
	if doc["engine"] != "agy" {
		t.Fatalf("expected engine=agy, got %#v", doc["engine"])
	}
}

func TestDaemonReadSafeImage_AgyUserUploadedSecurity(t *testing.T) {
	home := t.TempDir()
	agyDataDir := t.TempDir()
	t.Setenv("AGY_DATA_DIR", agyDataDir)

	convDir := filepath.Join(agyDataDir, "brain", "conv-12345")
	uploadDir := filepath.Join(convDir, ".user_uploaded")
	if err := os.MkdirAll(uploadDir, 0o700); err != nil {
		t.Fatal(err)
	}

	validPNG := filepath.Join(uploadDir, "shot.png")
	if err := os.WriteFile(validPNG, png1x1, 0o600); err != nil {
		t.Fatal(err)
	}
	fakePNG := filepath.Join(uploadDir, "fake.png")
	if err := os.WriteFile(fakePNG, []byte("not a real png"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Another PNG directly inside brain/<conv_id>/ (outside .user_uploaded)
	otherPNG := filepath.Join(convDir, "secret.png")
	if err := os.WriteFile(otherPNG, png1x1, 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink inside .user_uploaded pointing to ../secret.png (in-brain escape attempt!)
	escapeLink := filepath.Join(uploadDir, "escape.png")
	if err := os.Symlink(otherPNG, escapeLink); err != nil {
		t.Fatal(err)
	}
	// Symlinked .user_uploaded directory
	symConvDir := filepath.Join(agyDataDir, "brain", "conv-symlink")
	outsideDir := t.TempDir()
	outsidePNG := filepath.Join(outsideDir, "outside.png")
	if err := os.WriteFile(outsidePNG, png1x1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(symConvDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(symConvDir, ".user_uploaded")); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:             home,
		Host:             "127.0.0.1",
		Port:             0,
		DisableFSWatch:   true,
		DisableLifecycle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	doGet := func(endpoint, rawPath string) (*http.Response, []byte) {
		t.Helper()
		u := fmt.Sprintf("%s%s?path=%s&token=%s", d.URL(), endpoint, url.QueryEscape(rawPath), url.QueryEscape(d.Token))
		resp, err := http.Get(u)
		if err != nil {
			t.Fatalf("GET %s: %v", u, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, body
	}

	// 1. Valid PNG inside $AGY_DATA_DIR/brain/<conv>/.user_uploaded/ -> 200 image/png
	resp, body := doGet("/api/files/image", validPNG)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid uploaded PNG, got %d (%s)", resp.StatusCode, string(body))
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "image/png") || !bytes.Equal(body, png1x1) {
		t.Fatalf("unexpected image response: ct=%q len=%d", resp.Header.Get("Content-Type"), len(body))
	}

	// 2. /api/files/content MUST remain forbidden for $AGY_DATA_DIR/brain/...
	respContent, _ := doGet("/api/files/content", validPNG)
	if respContent.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on /api/files/content for agy uploaded image, got %d", respContent.StatusCode)
	}

	// 3. Non-image magic bytes inside .user_uploaded -> 400
	respFake, _ := doGet("/api/files/image", fakePNG)
	if respFake.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-image magic bytes, got %d", respFake.StatusCode)
	}

	// 4. Image outside .user_uploaded (directly in brain/<conv>/secret.png) -> 403
	respOther, _ := doGet("/api/files/image", otherPNG)
	if respOther.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for brain/<conv>/secret.png, got %d", respOther.StatusCode)
	}

	// 5. Path traversal via .. -> 403
	respTrav, _ := doGet("/api/files/image", filepath.Join(uploadDir, "..", "secret.png"))
	if respTrav.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for .. traversal, got %d", respTrav.StatusCode)
	}

	// 6. Symlink inside .user_uploaded escaping to brain/<conv>/secret.png -> 403
	respEsc, _ := doGet("/api/files/image", escapeLink)
	if respEsc.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for escaping symlink inside .user_uploaded, got %d", respEsc.StatusCode)
	}

	// 7. Symlinked .user_uploaded directory -> 403
	respSymDir, _ := doGet("/api/files/image", filepath.Join(symConvDir, ".user_uploaded", "outside.png"))
	if respSymDir.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for symlinked .user_uploaded directory, got %d", respSymDir.StatusCode)
	}
}

func TestDaemonTranscriptWatch_LiveSecretarySync(t *testing.T) {
	home := t.TempDir()
	agyDataDir := t.TempDir()
	t.Setenv("AGY_DATA_DIR", agyDataDir)

	convID := "sec-live-conv-1"
	logDir := filepath.Join(agyDataDir, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(logDir, "transcript.jsonl")

	// Seed config & agy secretary state pointing to convID
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), []byte(fmt.Sprintf(`{"session_id":%q,"status":"IDLE"}`, convID)), 0o600); err != nil {
		t.Fatal(err)
	}
	line1 := `{"type":"SYSTEM_MESSAGE","step_index":1,"created_at":"2026-12-27T10:00:00Z","content":"<SYSTEM_MESSAGE>[curia] 用户从桌面端发来的消息：\n帮我看下进度</SYSTEM_MESSAGE>"}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(line1), 0o600); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:                   home,
		Host:                   "127.0.0.1",
		Port:                   0,
		DisableFSWatch:         false,
		DisableLifecycle:       true,
		TranscriptPollInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	// Fetch initial turns to obtain next_after cursor and ensure transcript watch is registered.
	req, _ := http.NewRequest("GET", d.URL()+"/api/sessions/secretary/turns", nil)
	req.Header.Set("Authorization", "Bearer "+d.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var initBody map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&initBody)
	resp.Body.Close()

	afterCursor, _ := initBody["next_after"].(string)
	if !strings.HasPrefix(afterCursor, "offset:") {
		t.Fatalf("expected offset cursor, got %#v", initBody)
	}

	// Connect WS events client
	ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
	defer ws.Close()

	// Append a new assistant reply to secretary's agy transcript.jsonl
	line2 := `{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-12-27T10:00:05Z","content":"实时回复已送达！"}` + "\n"
	f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(line2)
	_ = f.Close()

	// Wait for turns.updated event for secretary
	gotTurnsUpdated := false
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "turns.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["session"] == "secretary" {
				gotTurnsUpdated = true
				break
			}
		}
	}
	if !gotTurnsUpdated {
		t.Fatalf("did not receive turns.updated WS event for secretary after appending to transcript.jsonl")
	}

	// Incremental fetch using afterCursor must return the new assistant turn
	req2, _ := http.NewRequest("GET", d.URL()+"/api/sessions/secretary/turns?after="+url.QueryEscape(afterCursor), nil)
	req2.Header.Set("Authorization", "Bearer "+d.Token)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	var deltaBody map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&deltaBody)
	resp2.Body.Close()

	turns, _ := deltaBody["turns"].([]any)
	if len(turns) == 0 {
		t.Fatalf("expected incremental turns after %s, got %#v", afterCursor, deltaBody)
	}
	rawDelta, _ := json.Marshal(turns)
	if !strings.Contains(string(rawDelta), "实时回复已送达！") {
		t.Fatalf("expected assistant reply in delta turns, got %s", string(rawDelta))
	}
}

func TestDaemonCreateShell_DefaultHomeForCuriaStateDir(t *testing.T) {
	home := t.TempDir()
	projDir := t.TempDir()

	d, err := New(Options{
		Home:             home,
		Host:             "127.0.0.1",
		Port:             0,
		DisableFSWatch:   true,
		DisableLifecycle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	postShell := func(cwd string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"cwd": cwd, "title": "test-sh"})
		req, _ := http.NewRequest("POST", d.URL()+"/api/shells", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+d.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("POST /api/shells status=%d body=%s", resp.StatusCode, string(b))
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		sh, _ := out["shell"].(map[string]any)
		id, _ := sh["id"].(string)
		if id != "" {
			defer func() { _ = d.Shells.Delete(id) }()
		}
		gotCwd, _ := sh["cwd"].(string)
		return gotCwd
	}

	wantHome := ptyhost.ResolveLocalHome()

	// 1. Empty cwd -> $HOME
	if got := postShell(""); !sameResolvedPath(got, wantHome) {
		t.Fatalf("empty cwd: expected %q, got %q", wantHome, got)
	}
	// 2. cwd == d.Home (~/.curia state dir) -> $HOME
	if got := postShell(home); !sameResolvedPath(got, wantHome) {
		t.Fatalf("curia home cwd: expected %q, got %q", wantHome, got)
	}
	// 3. Explicit project directory -> stays in project directory
	if got := postShell(projDir); !sameResolvedPath(got, projDir) {
		t.Fatalf("project dir cwd: expected %q, got %q", projDir, got)
	}
}

func TestUMBFormatDesktopUserMessage_ZhAndEnAndTranscriptParse(t *testing.T) {
	ev := umb.Event{
		To:   "secretary",
		From: "user:desktop",
		Kind: "user_message",
		Text: "请汇总今天 PR 状态",
	}
	zhMsg := umb.FormatEvent(ev, 0, true)
	if !strings.HasPrefix(zhMsg, "[curia] 用户从桌面端发来的消息：") {
		t.Fatalf("unexpected zh desktop message format: %q", zhMsg)
	}
	enMsg := umb.FormatEvent(ev, 0, false)
	if !strings.HasPrefix(enMsg, "[curia] User message from desktop:") {
		t.Fatalf("unexpected en desktop message format: %q", enMsg)
	}
	zhMoreMsg := umb.FormatEvent(umb.Event{
		To:   "secretary",
		From: "user:desktop",
		Kind: "user_message",
		Text: "中文排队消息体",
	}, 2, true)
	enMoreMsg := umb.FormatEvent(umb.Event{
		To:   "secretary",
		From: "user:desktop",
		Kind: "user_message",
		Text: "English queued desktop message",
	}, 2, false)
	if !strings.Contains(enMoreMsg, "User message from desktop (2 more unread") {
		t.Fatalf("expected space before parenthetical note in en more>0 format, got %q", enMoreMsg)
	}

	// Verify transcript streamer parses all 4 zh/en (more=0 and more>0) desktop messages as user turns
	dir := t.TempDir()
	tp := filepath.Join(dir, "transcript.jsonl")
	msgs := []string{zhMsg, enMsg, zhMoreMsg, enMoreMsg}
	var raw bytes.Buffer
	for idx, m := range msgs {
		line, _ := json.Marshal(map[string]any{
			"type":       "SYSTEM_MESSAGE",
			"step_index": idx + 1,
			"created_at": fmt.Sprintf("2026-12-27T10:0%d:00Z", idx),
			"content":    "<SYSTEM_MESSAGE>" + m + "</SYSTEM_MESSAGE>",
		})
		raw.Write(line)
		raw.WriteByte('\n')
	}
	if err := os.WriteFile(tp, raw.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	st := transcript.NewStreamer(transcript.StreamerOptions{StateDir: dir, AgyDir: dir})
	res, err := st.ReadTurns("agy", tp, transcript.ReadTurnsOptions{})
	if err != nil {
		t.Fatalf("ReadTurns failed: %v", err)
	}
	if len(res.Turns) != 4 {
		t.Fatalf("expected 4 parsed user turns (incl. zh/en more>0), got %d (%#v)", len(res.Turns), res.Turns)
	}
	wantBodies := []string{"请汇总今天 PR 状态", "请汇总今天 PR 状态", "中文排队消息体", "English queued desktop message"}
	for i, turn := range res.Turns {
		if turn.Role != "user" {
			t.Fatalf("turn %d: expected role=user, got %q", i, turn.Role)
		}
		if len(turn.Blocks) == 0 || !strings.Contains(turn.Blocks[0].RawMarkdown, wantBodies[i]) {
			t.Fatalf("turn %d: expected body containing %q, got %#v", i, wantBodies[i], turn.Blocks)
		}
	}
}

func TestDaemonTranscriptWatch_PrunesInactiveAndNotifiesOnNonEmptyRollover(t *testing.T) {
	home := t.TempDir()
	agyDataDir := t.TempDir()
	t.Setenv("AGY_DATA_DIR", agyDataDir)

	conv1 := "sec-rollover-conv-1"
	conv2 := "sec-rollover-conv-2"
	logDir1 := filepath.Join(agyDataDir, "brain", conv1, ".system_generated", "logs")
	logDir2 := filepath.Join(agyDataDir, "brain", conv2, ".system_generated", "logs")
	if err := os.MkdirAll(logDir1, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(logDir2, 0o700); err != nil {
		t.Fatal(err)
	}
	path1 := filepath.Join(logDir1, "transcript.jsonl")
	path2 := filepath.Join(logDir2, "transcript.jsonl")

	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), []byte(fmt.Sprintf(`{"session_id":%q,"status":"IDLE"}`, conv1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path1, []byte(`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-12-27T10:00:00Z","content":"old conv"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:                   home,
		Host:                   "127.0.0.1",
		Port:                   0,
		DisableFSWatch:         true,
		DisableLifecycle:       true,
		TranscriptPollInterval: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	// 1. Sync initial watch for secretary (conv1), plus register an inactive worker and >maxViewedTranscriptSessions viewed sessions.
	d.syncTranscriptWatches()
	inactivePath := filepath.Join(home, "inactive-worker.jsonl")
	_ = os.WriteFile(inactivePath, []byte("{}\n"), 0o600)
	d.registerTranscriptWatch("w-inactive", inactivePath)

	for i := 0; i < maxViewedTranscriptSessions+6; i++ {
		name := fmt.Sprintf("viewed-sess-%02d", i)
		p := filepath.Join(home, name+".jsonl")
		_ = os.WriteFile(p, []byte("{}\n"), 0o600)
		d.recordViewedSession(name)
		d.registerTranscriptWatch(name, p)
		time.Sleep(1 * time.Millisecond)
	}

	d.syncTranscriptWatches()

	d.transcriptWatchMu.Lock()
	if len(d.viewedSessions) > maxViewedTranscriptSessions {
		d.transcriptWatchMu.Unlock()
		t.Fatalf("expected viewedSessions <= %d, got %d", maxViewedTranscriptSessions, len(d.viewedSessions))
	}
	if _, stillExists := d.sessionTranscriptPath["w-inactive"]; stillExists {
		d.transcriptWatchMu.Unlock()
		t.Fatalf("expected inactive worker to be pruned from sessionTranscriptPath")
	}
	if _, stillWatched := d.watchedTranscripts[normalizeWatchPath(inactivePath)]; stillWatched {
		d.transcriptWatchMu.Unlock()
		t.Fatalf("expected inactive worker path to be pruned from watchedTranscripts")
	}
	if _, stillStat := d.transcriptStats[normalizeWatchPath(inactivePath)]; stillStat {
		d.transcriptWatchMu.Unlock()
		t.Fatalf("expected inactive worker path to be pruned from transcriptStats")
	}
	d.transcriptWatchMu.Unlock()

	// 2. Rollover secretary to conv2 which ALREADY has content before syncTranscriptWatches runs.
	ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
	defer ws.Close()

	if err := os.WriteFile(path2, []byte(`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-12-27T10:10:00Z","content":"rolled over reply"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), []byte(fmt.Sprintf(`{"session_id":%q,"status":"IDLE"}`, conv2)), 0o600); err != nil {
		t.Fatal(err)
	}

	d.syncTranscriptWatches()

	gotRollover := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "turns.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["session"] == "secretary" && p["reason"] == "rollover" {
				if p["path"] == normalizeWatchPath(path2) {
					gotRollover = true
					break
				}
			}
		}
	}
	if !gotRollover {
		t.Fatalf("expected turns.updated with reason=rollover when secretary switched to pre-populated %s", path2)
	}

	// Verify old conv1 path was cleaned up from watchedTranscripts and transcriptStats
	d.transcriptWatchMu.Lock()
	_, oldWatched := d.watchedTranscripts[normalizeWatchPath(path1)]
	_, oldStat := d.transcriptStats[normalizeWatchPath(path1)]
	curPath := d.sessionTranscriptPath["secretary"]
	d.transcriptWatchMu.Unlock()
	if oldWatched || oldStat {
		t.Fatalf("expected old conv1 path to be removed on rollover (watched=%v stat=%v)", oldWatched, oldStat)
	}
	if curPath != normalizeWatchPath(path2) {
		t.Fatalf("expected secretary watched path=%q, got %q", normalizeWatchPath(path2), curPath)
	}
}
