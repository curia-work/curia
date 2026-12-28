package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/plugins"
	"github.com/curia-work/curia/internal/ptyhost"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/transcript"
	"github.com/curia-work/curia/internal/umb"
	"github.com/curia-work/curia/internal/usage"
	_ "modernc.org/sqlite"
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

func testEncodeVarint(v uint64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			out = append(out, b|0x80)
		} else {
			out = append(out, b)
			break
		}
	}
	return out
}

func testPBVarint(fieldNum, val uint64) []byte {
	return append(testEncodeVarint((fieldNum<<3)|0), testEncodeVarint(val)...)
}

func testPBBytes(fieldNum uint64, payload []byte) []byte {
	out := testEncodeVarint((fieldNum << 3) | 2)
	out = append(out, testEncodeVarint(uint64(len(payload)))...)
	return append(out, payload...)
}

func TestCostAndQuotaAndStateMetrics_ActiveAgySecretaryWALCrossDay(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "curia")
	agyDir := filepath.Join(root, "agy")
	if err := os.MkdirAll(filepath.Join(agyDir, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGY_DATA_DIR", agyDir)

	sid := "sec-wal-crossday-001"
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy","agy_secretary_model":"gemini-4-neon-high"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-state.json"), []byte(fmt.Sprintf(`{"session_id":%q,"status":"IDLE"}`, sid)), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	yesterday := todayStart.Add(-6 * time.Hour)
	todayTurn1 := todayStart.Add(10 * time.Minute)
	if todayTurn1.After(now) {
		todayTurn1 = todayStart.Add(1 * time.Second)
	}

	dbPath := filepath.Join(agyDir, "conversations", sid+".db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, _ = db.Exec("PRAGMA journal_mode=WAL")
	_, _ = db.Exec("PRAGMA wal_autocheckpoint=0")
	_, _ = db.Exec("CREATE TABLE gen_metadata (data BLOB)")
	_, _ = db.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY, metadata BLOB)")
	genMeta := testPBBytes(1, append(testPBBytes(4, testPBVarint(1, 1)), testPBBytes(19, []byte("gemini-4-neon-high"))...))
	_, _ = db.Exec("INSERT INTO gen_metadata (data) VALUES (?)", genMeta)

	insertStep := func(idx int, ts time.Time, inp, outTok, cr uint64, respID string) {
		tsBlob := testPBVarint(1, uint64(ts.Unix()))
		usageBlob := append(testPBVarint(1, 1), testPBVarint(2, inp)...)
		usageBlob = append(usageBlob, testPBVarint(3, outTok)...)
		usageBlob = append(usageBlob, testPBVarint(5, cr)...)
		usageBlob = append(usageBlob, testPBBytes(7, []byte(respID))...)
		stepMeta := append(testPBBytes(1, tsBlob), testPBBytes(9, usageBlob)...)
		if _, err := db.Exec("INSERT INTO steps (idx, metadata) VALUES (?, ?)", idx, stepMeta); err != nil {
			t.Fatalf("insert step %d: %v", idx, err)
		}
	}

	// Step 0 happened yesterday and was checkpointed into main .db; backdate .db mtime to yesterday.
	insertStep(0, yesterday, 50_000, 5_000, 500_000, "resp-yesterday")
	_, _ = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	if err := os.Chtimes(dbPath, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}

	// Step 1 happened today and remains in -wal (uncheckpointed, live writer still open).
	insertStep(1, todayTurn1, 20_000, 4_000, 180_000, "resp-today-1")
	// Keep main .db mtime backdated to yesterday while -wal has today's mtime.
	if err := os.Chtimes(dbPath, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}

	// 1. Verify RealUsageProvider.CostAndQuota matches CollectUsageByOwner (`curia cost --today`)
	p := NewRealUsageProvider()
	cost1 := p.CostAndQuota(home, map[string]any{
		"secretary_agent":     "agy",
		"agy_secretary_model": "gemini-4-neon-high",
	}, nil)

	// Today-only tokens: 20k input + 180k cache_read + 4k output = 204k, hit = 90.0%
	// USD: 20k*3 + 180k*0.15 + 4k*15 = 0.06 + 0.027 + 0.06 = 0.147
	if gotTok, _ := cost1["tokens_today"].(int64); gotTok != 204_000 {
		t.Fatalf("expected tokens_today=204000 (excluding yesterday), got %#v (cost=%#v)", cost1["tokens_today"], cost1)
	}
	if gotUSD, _ := cost1["today_usd"].(float64); math.Abs(gotUSD-0.147) > 1e-6 {
		t.Fatalf("expected today_usd=0.147, got %#v", cost1["today_usd"])
	}
	if gotHit, ok := cost1["cache_hit_rate"].(*float64); !ok || gotHit == nil || math.Abs(*gotHit-90.0) > 1e-6 {
		t.Fatalf("expected cache_hit_rate=90.0, got %#v", cost1["cache_hit_rate"])
	}

	// Compare parity with usage.CollectUsageByOwner (`curia cost --today` code path).
	col := usage.NewCollector()
	ownerSessions := usage.ManagedOwnerSessions(home, "secretary", "agy")
	byOwner := col.CollectUsageByOwner(usage.OwnerUsageOptions{
		Home:     home,
		Sessions: ownerSessions,
		Since:    &todayStart,
		AgyDir:   agyDir,
	})
	ownerUSD := usage.TotalSpendUSD(byOwner, nil)
	if math.Abs(ownerUSD-0.147) > 1e-6 {
		t.Fatalf("expected CollectUsageByOwner spend=0.147, got %v", ownerUSD)
	}

	// 2. Insert a second turn today into WAL, invalidate cache, and confirm real-time increment.
	insertStep(2, todayTurn1.Add(time.Second), 10_000, 1_000, 90_000, "resp-today-2")
	p.InvalidateTodayCache()
	cost2 := p.CostAndQuota(home, map[string]any{
		"secretary_agent":     "agy",
		"agy_secretary_model": "gemini-4-neon-high",
	}, nil)
	if gotTok, _ := cost2["tokens_today"].(int64); gotTok != 305_000 {
		t.Fatalf("expected updated tokens_today=305000, got %#v", cost2["tokens_today"])
	}
	if gotUSD, _ := cost2["today_usd"].(float64); math.Abs(gotUSD-0.2055) > 1e-6 {
		t.Fatalf("expected updated today_usd=0.2055, got %#v", cost2["today_usd"])
	}

	// 3. Verify GET /api/state returns BOTH nested metrics and flattened top-level ctx/cache fields
	// on sessions[0] AND accurate cost.today_usd.
	d := startTestDaemon(t, Options{Home: home})
	state := d.StateSnapshot(false)
	sessions, ok := state["sessions"].([]map[string]any)
	if !ok || len(sessions) == 0 {
		t.Fatalf("expected secretary in StateSnapshot sessions, got %#v", state["sessions"])
	}
	sec := sessions[0]
	if sec["metrics"] == nil {
		t.Fatalf("expected nested metrics on secretary session, got %#v", sec)
	}
	if _, ok := sec["context_pct"].(float64); !ok {
		t.Fatalf("expected flattened context_pct on secretary session, got %#v", sec)
	}
	if _, ok := sec["cache_hit_rate"].(float64); !ok {
		t.Fatalf("expected flattened cache_hit_rate on secretary session, got %#v", sec)
	}
	if _, ok := sec["context_tokens"].(int64); !ok {
		t.Fatalf("expected flattened context_tokens on secretary session, got %#v", sec)
	}
	if _, ok := sec["context_window"].(int64); !ok {
		t.Fatalf("expected flattened context_window on secretary session, got %#v", sec)
	}
	stateCost, _ := state["cost"].(map[string]any)
	if gotUSD, _ := stateCost["today_usd"].(float64); math.Abs(gotUSD-0.2055) > 1e-6 {
		t.Fatalf("expected StateSnapshot cost.today_usd=0.2055, got %#v", stateCost)
	}
}

func TestRealPluginProviderSessionCommands_AgyIncludesContextAndUsage(t *testing.T) {
	home := t.TempDir()
	prov := NewRealPluginProvider(home, plugins.HostHandlers{})

	agyResp := prov.SessionCommands("secretary", "agy", false, "default")
	rawCmds, ok := agyResp["commands"].([]map[string]any)
	if !ok {
		t.Fatalf("expected commands slice, got %#v", agyResp["commands"])
	}
	byName := make(map[string]map[string]any, len(rawCmds))
	for _, c := range rawCmds {
		if name, _ := c["command"].(string); name != "" {
			byName[name] = c
		}
	}
	wantAgy := []string{
		"/model", "/compact", "/clear", "/context", "/usage", "/statusline",
		"/tasks", "/effort", "/diff", "/plan", "/settings", "/permissions",
		"/agents", "/skills", "/hooks", "/credits", "/help", "/voice", "/resume",
	}
	for _, want := range wantAgy {
		if _, ok := byName[want]; !ok {
			t.Fatalf("expected agy SessionCommands to include %q, got %+v", want, byName)
		}
	}
	for _, forbidden := range []string{"/cost", "/review", "/status", "/voice dictate", "/voice live", "/voice stop", "/voice mute"} {
		if _, ok := byName[forbidden]; ok {
			t.Fatalf("expected agy SessionCommands to exclude %q, got %+v", forbidden, byName[forbidden])
		}
	}
	if len(byName) != len(wantAgy) {
		t.Fatalf("expected exactly %d agy commands, got %d (%+v)", len(wantAgy), len(byName), byName)
	}
	if gotVoiceUsage, _ := byName["/voice"]["usage"].(string); gotVoiceUsage != "/voice [dictate|live]" {
		t.Fatalf("expected agy /voice usage=/voice [dictate|live], got %q", gotVoiceUsage)
	}
	if gotResumeUsage, _ := byName["/resume"]["usage"].(string); gotResumeUsage != "/resume [id]" {
		t.Fatalf("expected agy /resume usage=/resume [id], got %q", gotResumeUsage)
	}

	claudeResp := prov.SessionCommands("w1", "claude", false, "default")
	claudeCmds, _ := claudeResp["commands"].([]map[string]any)
	hasClaudeContext := false
	for _, c := range claudeCmds {
		if c["command"] == "/context" {
			hasClaudeContext = true
			break
		}
	}
	if !hasClaudeContext {
		t.Fatalf("expected claude SessionCommands to include /context")
	}
}

type countingUsageProvider struct {
	costCalls       atomic.Int32
	invalidateCalls atomic.Int32
	turnSeq         atomic.Int32
}

func (c *countingUsageProvider) InvalidateTodayCache() {
	c.invalidateCalls.Add(1)
}

func (c *countingUsageProvider) CostAndQuota(_ string, _ map[string]any, _ *registry.Registry) map[string]any {
	c.costCalls.Add(1)
	seq := c.turnSeq.Load()
	return map[string]any{
		"today_usd":    float64(seq),
		"tokens_today": int64(seq) * 1000,
	}
}

func TestBroadcastTurnsUpdated_CoalescesSnapshotsAndTodayCacheInvalidation(t *testing.T) {
	home := t.TempDir()
	usageProv := &countingUsageProvider{}
	throttle := 120 * time.Millisecond
	d := startTestDaemon(t, Options{
		Home:          home,
		StateThrottle: throttle,
		Providers: EngineProviders{
			Usage: usageProv,
		},
	})

	sub, _, _, unsub := d.Events.Subscribe(nil, nil)
	defer unsub()

	if !d.Events.CanBroadcastState(false) {
		t.Fatalf("expected initial CanBroadcastState(false)=true")
	}
	if delay := d.Events.NextStateBroadcastDelay(false); delay != 0 {
		t.Fatalf("expected initial NextStateBroadcastDelay(false)=0, got %v", delay)
	}

	// Simulate 10 rapid streaming transcript updates well inside the throttle window.
	for i := int32(1); i <= 10; i++ {
		usageProv.turnSeq.Store(i)
		d.broadcastTurnsUpdated(map[string]string{"secretary": "/tmp/secretary.jsonl"}, "fswatch")
		time.Sleep(2 * time.Millisecond)
	}

	// Inside the throttle window, only the leading broadcast should have run StateSnapshot / InvalidateTodayCache.
	if got := usageProv.costCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 leading CostAndQuota call during burst, got %d", got)
	}
	if got := usageProv.invalidateCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 leading InvalidateTodayCache call during burst, got %d", got)
	}
	if d.Events.CanBroadcastState(false) {
		t.Fatalf("expected CanBroadcastState(false)=false inside throttle window")
	}
	if delay := d.Events.NextStateBroadcastDelay(false); delay <= 0 {
		t.Fatalf("expected NextStateBroadcastDelay(false)>0 inside throttle window, got %v", delay)
	}
	if !d.Events.CanBroadcastState(true) || d.Events.NextStateBroadcastDelay(true) != 0 {
		t.Fatalf("expected urgent broadcast check to bypass throttle")
	}

	// Wait for the trailing state.updated snapshot to deliver the final turnSeq=10 cost.
	deadline := time.After(2 * time.Second)
	var stateEvents []float64
	gotFinal := false
	for !gotFinal {
		select {
		case ev := <-sub.sendCh:
			if ev.Type != "state.updated" {
				continue
			}
			st, _ := ev.Payload["state"].(map[string]any)
			cost, _ := st["cost"].(map[string]any)
			usd, _ := cost["today_usd"].(float64)
			stateEvents = append(stateEvents, usd)
			if usd == 10.0 {
				gotFinal = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for trailing state.updated with today_usd=10, received=%v costCalls=%d invalCalls=%d",
				stateEvents, usageProv.costCalls.Load(), usageProv.invalidateCalls.Load())
		}
	}

	// Confirm no extra snapshots fire after the trailing broadcast settles.
	time.Sleep(throttle + 40*time.Millisecond)
	if got := usageProv.costCalls.Load(); got != 2 {
		t.Fatalf("expected exactly 2 CostAndQuota calls (1 leading + 1 trailing), got %d", got)
	}
	if got := usageProv.invalidateCalls.Load(); got != 2 {
		t.Fatalf("expected exactly 2 InvalidateTodayCache calls (1 leading + 1 trailing), got %d", got)
	}
	if len(stateEvents) != 2 || stateEvents[0] != 1.0 || stateEvents[1] != 10.0 {
		t.Fatalf("expected [1, 10] state.updated costs, got %v", stateEvents)
	}
}

func TestSecretaryStateFileIdleBroadcastsTurnsUpdated(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"secretary_agent":"agy"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(home, "agy-secretary-state.json")
	if err := os.WriteFile(statePath, []byte(`{"session_id":"conv-idle-test","status":"busy"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	d, err := New(Options{
		Home:                   home,
		Host:                   "127.0.0.1",
		Port:                   0,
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

	ws := dialTestWS(t, d.URL(), "/ws/events?token="+url.QueryEscape(d.Token), nil)
	defer ws.Close()
	_ = ws.recvJSON(t, 2*time.Second) // hello

	// 1. Transitioning agy-secretary-state.json from busy -> idle MUST emit turns.updated (reason=state.idle).
	if err := os.WriteFile(statePath, []byte(`{"session_id":"conv-idle-test","status":"idle"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gotIdle := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "turns.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["session"] == "secretary" && p["reason"] == "state.idle" {
				gotIdle = true
				break
			}
		}
	}
	if !gotIdle {
		t.Fatalf("expected turns.updated with session=secretary reason=state.idle when agy-secretary-state.json flipped to idle")
	}

	assertNoIdleTurnsUpdated := func(label string, dur time.Duration) {
		t.Helper()
		until := time.Now().Add(dur)
		for time.Now().Before(until) {
			op, raw, rerr := ws.recvFrame(time.Until(until))
			if rerr != nil || op != OpText {
				break
			}
			var ev map[string]any
			if json.Unmarshal(raw, &ev) == nil && ev["type"] == "turns.updated" {
				if p, ok := ev["payload"].(map[string]any); ok && p["reason"] == "state.idle" {
					t.Fatalf("unexpected turns.updated reason=state.idle (%s): %+v", label, ev)
				}
			}
		}
	}

	// 1b. Writing status=idle a second time consecutively MUST NOT re-broadcast state.idle.
	if err := os.WriteFile(statePath, []byte(`{"session_id":"conv-idle-test","status":"idle","updated_at":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	assertNoIdleTurnsUpdated("consecutive idle write", 250*time.Millisecond)

	// 2. Writing status=busy MUST NOT emit turns.updated with reason=state.idle.
	if err := os.WriteFile(statePath, []byte(`{"session_id":"conv-idle-test","status":"busy"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	assertNoIdleTurnsUpdated("status became busy", 250*time.Millisecond)

	// 2b. Removing primary agy-secretary-state.json while a stale secretary-agy.json (status=idle)
	// sits on disk MUST only reset tracked state and MUST NOT broadcast state.idle.
	fallbackPath := filepath.Join(home, "secretary-agy.json")
	if err := os.WriteFile(fallbackPath, []byte(`{"session_id":"conv-idle-test","status":"idle"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	assertNoIdleTurnsUpdated("fallback written while primary busy exists", 200*time.Millisecond)
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	assertNoIdleTurnsUpdated("primary state file removed with stale fallback", 250*time.Millisecond)

	// 3. When primary does not exist, fallback secretary-agy.json transitioning busy -> IDLE emits state.idle once.
	if err := os.WriteFile(fallbackPath, []byte(`{"session_id":"conv-idle-test","status":"busy"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	assertNoIdleTurnsUpdated("fallback became busy", 200*time.Millisecond)
	if err := os.WriteFile(fallbackPath, []byte(`{"session_id":"conv-idle-test","status":"IDLE"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gotFallbackIdle := false
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev := ws.recvJSON(t, time.Until(deadline))
		if ev["type"] == "turns.updated" {
			if p, ok := ev["payload"].(map[string]any); ok && p["session"] == "secretary" && p["reason"] == "state.idle" {
				gotFallbackIdle = true
				break
			}
		}
	}
	if !gotFallbackIdle {
		t.Fatalf("expected turns.updated with session=secretary reason=state.idle when secretary-agy.json flipped busy->IDLE")
	}
}
