package worker

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/umb"
	"golang.org/x/crypto/ssh"
)

var (
	simBuildOnce sync.Once
	simBinPath   string
	curiaBinPath string
	simBuildDir  string
	simBuildErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if simBuildDir != "" {
		_ = os.RemoveAll(simBuildDir)
	}
	os.Exit(code)
}

func ensureTestBins(t *testing.T) (curiaBin, simBin string) {
	t.Helper()
	simBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "curia-worker-test-bins-*")
		if err != nil {
			simBuildErr = err
			return
		}
		simBuildDir = dir
		curiaOut := filepath.Join(dir, "curia")
		if out, err := exec.Command("go", "build", "-o", curiaOut, "../../cmd/curia").CombinedOutput(); err != nil {
			simBuildErr = fmt.Errorf("build curia: %v\n%s", err, string(out))
			return
		}
		simOut := filepath.Join(dir, "curia-sim")
		if out, err := exec.Command("go", "build", "-o", simOut, "../../cmd/curia-sim").CombinedOutput(); err != nil {
			simBuildErr = fmt.Errorf("build curia-sim: %v\n%s", err, string(out))
			return
		}
		curiaBinPath = curiaOut
		simBinPath = simOut
	})
	if simBuildErr != nil {
		t.Fatalf("build test bins: %v", simBuildErr)
	}
	return curiaBinPath, simBinPath
}

func requireTmux(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required")
	}
}

func randHex4() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

type testSandbox struct {
	T           *testing.T
	Root        string
	Home        string
	WorkDir     string
	ClaudeDir   string
	AgyDir      string
	AgyCfgDir   string
	CodexDir    string
	BinDir      string
	TmuxTmpDir  string
	TmuxSocket  string
	TmuxSession string
	CuriaBin    string
	SimBin      string
	Mgr         *Manager
}

func newTestSandbox(t *testing.T) *testSandbox {
	t.Helper()
	requireTmux(t)
	curiaSrc, simSrc := ensureTestBins(t)

	root := t.TempDir()
	// Use a short temp dir for TMUX_TMPDIR so Unix socket sun_path stays well under 108 bytes.
	tmuxTmpDir, err := os.MkdirTemp("", "ct-*")
	if err != nil {
		t.Fatalf("mktemp tmux-tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmpDir) })
	sb := &testSandbox{
		T:           t,
		Root:        root,
		Home:        filepath.Join(root, "curia-home"),
		WorkDir:     filepath.Join(root, "workspace"),
		ClaudeDir:   filepath.Join(root, "claude"),
		AgyDir:      filepath.Join(root, "agy"),
		AgyCfgDir:   filepath.Join(root, "agy-config"),
		CodexDir:    filepath.Join(root, "codex"),
		BinDir:      filepath.Join(root, "bin"),
		TmuxTmpDir:  tmuxTmpDir,
		TmuxSocket:  fmt.Sprintf("cw-%s", randHex4()),
		TmuxSession: "curia-wtest",
	}
	for _, d := range []string{
		sb.Home, sb.WorkDir, sb.ClaudeDir, sb.AgyDir, sb.AgyCfgDir, sb.CodexDir, sb.BinDir, sb.TmuxTmpDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Block python & python3 in BinDir to prove zero Python runtime dependency.
	for _, py := range []string{"python", "python3"} {
		p := filepath.Join(sb.BinDir, py)
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho 'PYTHON_BLOCKED' >&2\nexit 127\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Install curia + simagent wrappers (claude, agy, codex, agent) into BinDir.
	sb.CuriaBin = filepath.Join(sb.BinDir, "curia")
	sb.SimBin = filepath.Join(sb.BinDir, "curia-sim")
	if err := os.Symlink(curiaSrc, sb.CuriaBin); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(simSrc, sb.SimBin); err != nil {
		t.Fatal(err)
	}
	if _, err := simagent.InstallWrapperShims(sb.BinDir, sb.SimBin, map[string]string{
		"CURIA_HOME":        sb.Home,
		"CLAUDE_CONFIG_DIR": sb.ClaudeDir,
		"AGY_DATA_DIR":      sb.AgyDir,
		"AGY_CONFIG_DIR":    sb.AgyCfgDir,
		"CODEX_HOME":        sb.CodexDir,
		"TMUX_TMPDIR":       sb.TmuxTmpDir,
		"CURIA_SIM_SPEED":   "fast",
	}); err != nil {
		t.Fatalf("InstallWrapperShims: %v", err)
	}

	// Seed login markers so agy/codex Available() checks pass cleanly without host creds.
	_ = os.WriteFile(filepath.Join(sb.AgyDir, "antigravity-oauth-token"), []byte("sim-token\n"), 0o600)
	_ = os.WriteFile(filepath.Join(sb.CodexDir, "auth.json"), []byte(`{"token":"sim"}`+"\n"), 0o600)

	// Write isolated config.json.
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    sb.TmuxSession,
		"tmux_socket":     sb.TmuxSocket,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(sb.Home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", sb.BinDir+":"+os.Getenv("PATH"))
	t.Setenv("CURIA_HOME", sb.Home)
	t.Setenv("TMUX_TMPDIR", sb.TmuxTmpDir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDE_CONFIG_DIR", sb.ClaudeDir)
	t.Setenv("AGY_DATA_DIR", sb.AgyDir)
	t.Setenv("AGY_CONFIG_DIR", sb.AgyCfgDir)
	t.Setenv("CODEX_HOME", sb.CodexDir)
	t.Setenv("CURIA_BIN", sb.CuriaBin)

	sb.Mgr = NewManager(Options{
		Home:        sb.Home,
		CuriaBin:    sb.CuriaBin,
		TmuxSocket:  sb.TmuxSocket,
		TmuxSession: sb.TmuxSession,
		TmuxTmpDir:  sb.TmuxTmpDir,
		Sleep: func(d time.Duration) {
			if d > 50*time.Millisecond {
				time.Sleep(50 * time.Millisecond)
			} else {
				time.Sleep(d)
			}
		},
	})

	t.Cleanup(func() {
		_ = sb.Mgr.Shutdown()
		_ = tmuxcc.KillIsolatedServer(sb.TmuxTmpDir, sb.TmuxSocket, sb.TmuxSession)
	})
	return sb
}

func TestFullWorkerLifecycleLoopWithSimagent(t *testing.T) {
	sb := newTestSandbox(t)
	ctx := context.Background()

	// 1. Spawn a Claude worker with --no-wait and --budget, verifying STARTING + starting marker + task off argv.
	spawnRes, err := sb.Mgr.Spawn(ctx, SpawnOptions{
		Name:      "alpha",
		Task:      "Build pure-Go worker lifecycle with SECRET_PROMPT_VALUE",
		Dir:       sb.WorkDir,
		Agent:     "claude",
		Model:     "claude-sonnet-5-5",
		BudgetUSD: 5.0,
		NoWait:    true,
	})
	if err != nil {
		t.Fatalf("Spawn alpha failed: %v", err)
	}
	if spawnRes.Window == "" || spawnRes.Agent != "claude" {
		t.Fatalf("unexpected spawn result: %+v", spawnRes)
	}

	// Verify starting marker & budget marker exist and initial.md holds the task (off argv!).
	if !sb.Mgr.workerFileExists("alpha", StartingMarker) {
		t.Fatalf("expected starting marker to exist for newly spawned Claude worker (PR #7 invariant)")
	}
	if !sb.Mgr.workerFileExists("alpha", "budget_usd") {
		t.Fatalf("expected budget_usd marker to exist")
	}
	initBytes, err := sb.Mgr.readWorkerFile("alpha", "initial.md")
	if err != nil || !strings.Contains(string(initBytes), "SECRET_PROMPT_VALUE") {
		t.Fatalf("expected task inside initial.md, got err=%v content=%q", err, string(initBytes))
	}
	reg, _ := sb.Mgr.Registry.Read()
	w := reg.Workers["alpha"]
	if w == nil || w.String("status") != "STARTING" {
		t.Fatalf("expected status STARTING in registry, got %+v", w)
	}

	// 2. Simulate STARTING -> PROGRESS transition (creating a Claude transcript for shelve/wake checks).
	sid := "11111111-2222-3333-4444-555555555555"
	projDir := filepath.Join(sb.ClaudeDir, "projects", claudeProjectSlug(sb.WorkDir))
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(projDir, sid+".jsonl")
	transcriptBody := fmt.Sprintf("{\"type\":\"user\",\"cwd\":%q,\"message\":{\"content\":\"start\"}}\n{\"type\":\"assistant\",\"message\":{\"content\":\"working on it\"}}\n", sb.WorkDir)
	if err := os.WriteFile(transcriptPath, []byte(transcriptBody), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = sb.Mgr.Registry.Update(func(r *registry.Registry) error {
		r.Workers["alpha"]["session"] = sid
		r.Workers["alpha"]["status"] = "PROGRESS"
		return nil
	})
	sb.Mgr.removeWorkerFile("alpha", StartingMarker)
	_ = sb.Mgr.AppendLog("alpha", "worker→secretary", "TYPE: PROGRESS\nDID: started work\nNEXT: finish tests")

	// 3. Shelve MUST refuse unfinished PROGRESS without --force!
	if _, err := sb.Mgr.Shelve(ctx, ShelveOptions{Name: "alpha"}); err == nil {
		t.Fatalf("expected shelve to refuse unfinished PROGRESS without --force")
	}

	// 4. Send follow-up message (pure Go tmux bracketed paste, zero Python fallback!).
	sendRes, err := sb.Mgr.Send(ctx, SendOptions{
		Name:        "alpha",
		Text:        "Please finish up and report DONE",
		SubmitDelay: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Send alpha failed: %v", err)
	}
	if sendRes.Via != "pasted" {
		t.Fatalf("expected via=pasted for local tmux Claude worker, got %q", sendRes.Via)
	}

	// Reject /model via send.
	if _, err := sb.Mgr.Send(ctx, SendOptions{Name: "alpha", Text: "/model opus"}); err == nil {
		t.Fatalf("expected send to reject /model command")
	}

	// 5. Discuss toggle on/off, Peek, Log, Interrupt.
	dRes, err := sb.Mgr.Discuss(ctx, "alpha", "on")
	if err != nil || dRes.Mode != "discuss" {
		t.Fatalf("Discuss on failed: res=%+v err=%v", dRes, err)
	}
	dRes, err = sb.Mgr.Discuss(ctx, "alpha", "off")
	if err != nil || dRes.Mode != "task" {
		t.Fatalf("Discuss off failed: res=%+v err=%v", dRes, err)
	}
	if _, err := sb.Mgr.Interrupt(ctx, "alpha"); err != nil {
		t.Fatalf("Interrupt alpha failed: %v", err)
	}
	peekRes, err := sb.Mgr.Peek(ctx, "alpha", 10, false)
	if err != nil || peekRes.Name != "alpha" {
		t.Fatalf("Peek alpha failed: res=%+v err=%v", peekRes, err)
	}
	if logOut := sb.Mgr.Log("alpha", 5); !strings.Contains(logOut, "Please finish up") {
		t.Fatalf("expected sent message in log output, got: %q", logOut)
	}

	// 6. Record DONE report so shelve succeeds cleanly with --handoff.
	_ = sb.Mgr.AppendLog("alpha", "worker→secretary", "TYPE: DONE\nDID: finished all checks\nRESULT: all green\nDECISIONS: none")
	_ = sb.Mgr.Registry.Update(func(r *registry.Registry) error {
		r.Workers["alpha"]["status"] = "DONE"
		return nil
	})

	shelveRes, err := sb.Mgr.Shelve(ctx, ShelveOptions{
		Name:    "alpha",
		Note:    "paused for review",
		Handoff: true,
	})
	if err != nil {
		t.Fatalf("Shelve alpha failed: %v", err)
	}
	if shelveRes.Handoff == "" {
		t.Fatalf("expected handoff brief path")
	}
	if _, err := os.Stat(shelveRes.Handoff); err != nil {
		t.Fatalf("handoff file missing: %v", err)
	}
	reg, _ = sb.Mgr.Registry.Read()
	if reg.Workers["alpha"].String("status") != "SHELVED" || reg.Workers["alpha"].String("window") != "" {
		t.Fatalf("expected SHELVED with empty window, got %+v", reg.Workers["alpha"])
	}

	// 7. Wake worker -> writes woken_at, restores session & dir!
	wakeRes, err := sb.Mgr.Wake(ctx, WakeOptions{
		Name:        "alpha",
		Instruction: "Resume and verify final state",
		NoWait:      true,
	})
	if err != nil {
		t.Fatalf("Wake alpha failed: %v", err)
	}
	if wakeRes.WokenAt == "" || wakeRes.Window == "" || wakeRes.Dir != sb.WorkDir {
		t.Fatalf("unexpected wake result: %+v", wakeRes)
	}
	reg, _ = sb.Mgr.Registry.Read()
	if reg.Workers["alpha"].String("woken_at") == "" {
		t.Fatalf("expected woken_at recorded in registry.json")
	}

	// 8. Archive worker -> writes history file + updates sharded monthly & top-level INDEX.md!
	archRes, err := sb.Mgr.Archive(ArchiveOptions{
		Name:    "alpha",
		Summary: "Completed lifecycle loop",
		Tags:    []string{"go,worker"},
		Files:   []string{"internal/worker/spawn.go"},
	})
	if err != nil {
		t.Fatalf("Archive alpha failed: %v", err)
	}
	if _, err := os.Stat(archRes.Path); err != nil {
		t.Fatalf("archived markdown missing: %v", err)
	}
	topIdx, err := os.ReadFile(filepath.Join(sb.Home, "history", "INDEX.md"))
	if err != nil || !strings.Contains(string(topIdx), "Completed lifecycle loop") {
		t.Fatalf("expected top history/INDEX.md updated, err=%v content=%q", err, string(topIdx))
	}

	// Also test --subagent archive!
	subArch, err := sb.Mgr.Archive(ArchiveOptions{
		Name:     "quick-probe",
		Subagent: true,
		Task:     "Inspect files",
		Summary:  "Found 3 files",
		Dir:      sb.WorkDir,
		Tags:     []string{"research"},
		Body:     "Detailed trace here",
	})
	if err != nil {
		t.Fatalf("Archive --subagent failed: %v", err)
	}
	subContent, err := os.ReadFile(subArch.Path)
	if err != nil || !strings.Contains(string(subContent), `worker: "subagent"`) {
		t.Fatalf("unexpected subagent archive content: err=%v\n%s", err, string(subContent))
	}

	// 9. Close worker -> removes from registry, kills tmux window, marks stale-due.
	closeRes, err := sb.Mgr.Close(ctx, CloseOptions{Name: "alpha"})
	if err != nil {
		t.Fatalf("Close alpha failed: %v", err)
	}
	if !closeRes.Archived {
		t.Fatalf("expected closeRes.Archived=true after archive")
	}
	reg, _ = sb.Mgr.Registry.Read()
	if _, exists := reg.Workers["alpha"]; exists {
		t.Fatalf("expected alpha removed from registry after close")
	}
}

func TestSendAgyUMBQueueAndClaudeUDSZeroPython(t *testing.T) {
	sb := newTestSandbox(t)
	ctx := context.Background()

	// 1. Spawn an agy worker and send -> must enqueue to UMB (via=queued), NOT paste!
	if _, err := sb.Mgr.Spawn(ctx, SpawnOptions{
		Name:   "agy-w",
		Task:   "Handle agy task",
		Dir:    sb.WorkDir,
		Agent:  "agy",
		NoWait: true,
	}); err != nil {
		t.Fatalf("Spawn agy-w failed: %v", err)
	}
	res, err := sb.Mgr.Send(ctx, SendOptions{
		Name: "agy-w",
		Text: "Check status via watch queue",
	})
	if err != nil {
		t.Fatalf("Send agy-w failed: %v", err)
	}
	if res.Via != "queued" {
		t.Fatalf("expected via=queued for agy worker, got %q", res.Via)
	}
	st, err := umb.Open(sb.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	evs, err := st.ListEvents("worker:agy-w", nil, 0, 10)
	if err != nil || len(evs) == 0 || !strings.Contains(evs[0].Text, "Check status via watch queue") {
		t.Fatalf("expected UMB queued event for worker:agy-w, got evs=%+v err=%v", evs, err)
	}

	// 2. Claude UDS peer messaging (umb_claude_uds: true) delivers directly over UDS without Python!
	cfgRaw, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    sb.TmuxSession,
		"tmux_socket":     sb.TmuxSocket,
		"umb_claude_uds":  true,
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(sb.Home, "config.json"), cfgRaw, 0o644)

	// Start a mock peer UDS listener and a dummy live process to represent the Claude session.
	sockPath := filepath.Join("/tmp", fmt.Sprintf("curia-claude-uds-%d-%s.sock", os.Getpid(), randHex4()))
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close(); _ = os.Remove(sockPath) })

	receivedCh := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		n, _ := conn.Read(buf)
		receivedCh <- string(buf[:n])
	}()

	dummyProc := exec.Command("sleep", "30")
	if err := dummyProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dummyProc.Process.Kill(); _ = dummyProc.Wait() })

	sessDir := filepath.Join(sb.ClaudeDir, "sessions")
	_ = os.MkdirAll(sessDir, 0o755)
	_ = os.WriteFile(filepath.Join(sessDir, fmt.Sprintf("%d.peer.key", dummyProc.Process.Pid)), []byte(`{"peerToken":"tok-secret-123"}`), 0o600)
	sessJSON, _ := json.Marshal(map[string]any{
		"pid":                 dummyProc.Process.Pid,
		"sessionId":           "uds-sess-001",
		"name":                "uds-w",
		"kind":                "interactive",
		"cwd":                 sb.WorkDir,
		"status":              "idle",
		"messagingSocketPath": sockPath,
	})
	_ = os.WriteFile(filepath.Join(sessDir, fmt.Sprintf("%d.json", dummyProc.Process.Pid)), sessJSON, 0o644)

	_ = sb.Mgr.Registry.Update(func(r *registry.Registry) error {
		r.Workers["uds-w"] = registry.Worker{
			"name":    "uds-w",
			"agent":   "claude",
			"status":  "PROGRESS",
			"session": "uds-sess-001",
			"dir":     sb.WorkDir,
		}
		return nil
	})

	udsRes, err := sb.Mgr.Send(ctx, SendOptions{Name: "uds-w", Text: "hello over pure-Go UDS"})
	if err != nil {
		t.Fatalf("Send via Claude UDS failed: %v", err)
	}
	if udsRes.Via != "uds" {
		t.Fatalf("expected via=uds, got %q", udsRes.Via)
	}
	select {
	case got := <-receivedCh:
		if !strings.Contains(got, "tok-secret-123") || !strings.Contains(got, "hello over pure-Go UDS") {
			t.Fatalf("unexpected UDS frames: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Claude UDS frame")
	}
}

func TestRenameRedirAndModelSwitch(t *testing.T) {
	sb := newTestSandbox(t)
	ctx := context.Background()

	// Prepare a worker, queue item, notice item, and reminder tagged with its old name.
	if _, err := sb.Mgr.Spawn(ctx, SpawnOptions{
		Name:   "old-w",
		Task:   "test rename",
		Dir:    sb.WorkDir,
		Agent:  "codex",
		NoWait: true,
	}); err != nil {
		t.Fatalf("Spawn old-w: %v", err)
	}
	_ = os.WriteFile(filepath.Join(sb.Home, "queue.md"), []byte("## 待问\n- #1 [old-w] Should we ship?\n## 已处理\n- #2 [old-w] Already done\n"), 0o644)
	_ = os.WriteFile(filepath.Join(sb.Home, "notices.md"), []byte("## 待办\n- #3 [old-w] Check dashboard\n## 已完成\n- #4 [old-w] Archived notice\n"), 0o644)
	_ = os.WriteFile(filepath.Join(sb.Home, "reminders.json"), []byte(`[{"id":"r1","target":"old-w","status":"pending","text":"ping"}]`), 0o644)

	renRes, err := sb.Mgr.Rename(ctx, "old-w", "new-w")
	if err != nil {
		t.Fatalf("Rename old-w -> new-w failed: %v", err)
	}
	if !renRes.Running {
		t.Fatalf("expected renamed worker to be marked running")
	}
	if got := sb.Mgr.ResolveName("old-w"); got != "new-w" {
		t.Fatalf("expected alias old-w -> new-w, got %q", got)
	}
	qBytes, _ := os.ReadFile(filepath.Join(sb.Home, "queue.md"))
	if !strings.Contains(string(qBytes), "#1 [new-w]") || !strings.Contains(string(qBytes), "#2 [old-w]") {
		t.Fatalf("expected only open queue item retagged, got:\n%s", string(qBytes))
	}
	nBytes, _ := os.ReadFile(filepath.Join(sb.Home, "notices.md"))
	if !strings.Contains(string(nBytes), "#3 [new-w]") || !strings.Contains(string(nBytes), "#4 [old-w]") {
		t.Fatalf("expected only open notice retagged, got:\n%s", string(nBytes))
	}
	remBytes, _ := os.ReadFile(filepath.Join(sb.Home, "reminders.json"))
	if !strings.Contains(string(remBytes), `"target": "new-w"`) {
		t.Fatalf("expected pending reminder retargeted, got:\n%s", string(remBytes))
	}

	// Test Model switch (shelve + quiet wake with new model).
	codexSess := "codex-sid-001"
	codexSessDir := filepath.Join(sb.CodexDir, "sessions", "2026", "12", "26")
	_ = os.MkdirAll(codexSessDir, 0o755)
	_ = os.WriteFile(filepath.Join(codexSessDir, "rollout-1-"+codexSess+".jsonl"), []byte("{}\n"), 0o644)
	_ = sb.Mgr.Registry.Update(func(r *registry.Registry) error {
		r.Workers["new-w"]["session"] = codexSess
		r.Workers["new-w"]["status"] = "DONE"
		return nil
	})
	// Wait briefly for the spawned codex sim's initial turn to finish (clearing busy via Stop hook).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && sb.Mgr.workerFileExists("new-w", "busy") {
		time.Sleep(25 * time.Millisecond)
	}
	modRes, err := sb.Mgr.Model(ctx, ModelOptions{
		Name:   "new-w",
		Model:  "o4-mini",
		NoWait: true,
	})
	if err != nil {
		t.Fatalf("Model switch failed: %v", err)
	}
	if modRes.Model != "o4-mini" {
		t.Fatalf("expected model o4-mini, got %+v", modRes)
	}
	reg, _ := sb.Mgr.Registry.Read()
	if reg.Workers["new-w"].String("model") != "o4-mini" || reg.Workers["new-w"].String("woken_at") == "" {
		t.Fatalf("expected updated model & woken_at, got %+v", reg.Workers["new-w"])
	}

	// Test Redir when old directory moved away.
	oldDir := filepath.Join(sb.Root, "moved-away-repo")
	newDir := filepath.Join(sb.Root, "renamed-repo")
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = sb.Mgr.Registry.Update(func(r *registry.Registry) error {
		r.Workers["new-w"]["dir"] = oldDir
		return nil
	})
	redirRes, err := sb.Mgr.Redir(oldDir, newDir)
	if err != nil {
		t.Fatalf("Redir failed: %v", err)
	}
	if len(redirRes.Moved) != 1 {
		t.Fatalf("expected 1 worker redirected, got %+v", redirRes)
	}
	reg, _ = sb.Mgr.Registry.Read()
	if reg.Workers["new-w"].String("dir") != newDir {
		t.Fatalf("expected dir=%s, got %s", newDir, reg.Workers["new-w"].String("dir"))
	}
}

func TestLeftoversDetectionAndCloseGuard(t *testing.T) {
	sb := newTestSandbox(t)
	ctx := context.Background()

	if _, err := sb.Mgr.Spawn(ctx, SpawnOptions{
		Name:   "leaky",
		Task:   "test leftovers",
		Dir:    sb.WorkDir,
		Agent:  "codex",
		NoWait: true,
	}); err != nil {
		t.Fatalf("Spawn leaky: %v", err)
	}

	// Launch a detached leftover process carrying CURIA_WORKER=leaky + CURIA_HOME=<sb.Home>.
	leaker := exec.Command("sleep", "60")
	leaker.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	leaker.Env = append(os.Environ(), "CURIA_WORKER=leaky", "CURIA_HOME="+sb.Home)
	if err := leaker.Start(); err != nil {
		t.Fatalf("start leaker: %v", err)
	}
	t.Cleanup(func() {
		if leaker.Process != nil {
			_ = leaker.Process.Kill()
			_ = leaker.Wait()
		}
	})

	// 1. Leftovers must detect the detached process as Sure=true.
	lRes, err := sb.Mgr.Leftovers(LeftoversOptions{Name: "leaky"})
	if err != nil {
		t.Fatalf("Leftovers failed: %v", err)
	}
	if len(lRes.Groups) == 0 || len(lRes.Groups[0].Items) == 0 {
		t.Fatalf("expected leftover process detected for leaky, got %+v", lRes)
	}

	// 2. Close without --kill-leftovers / --force MUST refuse!
	if _, err := sb.Mgr.Close(ctx, CloseOptions{Name: "leaky"}); err == nil {
		t.Fatalf("expected Close to refuse when sure leftovers exist")
	}

	// 3. Close with --kill-leftovers must kill the process and close the worker.
	cRes, err := sb.Mgr.Close(ctx, CloseOptions{Name: "leaky", KillLeftovers: true})
	if err != nil {
		t.Fatalf("Close --kill-leftovers failed: %v", err)
	}
	if len(cRes.Stopped) == 0 {
		t.Fatalf("expected stopped leftovers reported, got %+v", cRes)
	}
	doneWait := make(chan error, 1)
	go func() { doneWait <- leaker.Wait() }()
	select {
	case <-doneWait:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected leftover process to terminate after Close --kill-leftovers")
	}
}

func TestDelegateGuardAndWaitClosedLoop(t *testing.T) {
	sb := newTestSandbox(t)
	ctx := context.Background()

	// Register boss worker.
	if _, err := sb.Mgr.Spawn(ctx, SpawnOptions{
		Name:   "boss",
		Task:   "boss work",
		Dir:    sb.WorkDir,
		Agent:  "claude",
		NoWait: true,
	}); err != nil {
		t.Fatalf("Spawn boss: %v", err)
	}

	// 1. Scope guard rejects git push without --ack and writes delegation-refused.json.
	if _, err := sb.Mgr.Delegate(ctx, DelegateOptions{
		Boss:   "boss",
		Name:   "sub-push",
		Task:   "Please git push to origin main",
		Agent:  "codex",
		NoWait: true,
	}); err == nil || !strings.Contains(err.Error(), "push / merge") {
		t.Fatalf("expected delegate guard refusal for git push, got err=%v", err)
	}
	// Wait after refusal must immediately explain refusal.
	if _, err := sb.Mgr.Wait(ctx, WaitOptions{Name: "sub-push", Timeout: time.Second}); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("expected Wait to report delegate refusal, got err=%v", err)
	}

	// 2. Valid delegation spawns child worker and Wait returns its DONE report.
	delRes, err := sb.Mgr.Delegate(ctx, DelegateOptions{
		Boss:   "boss",
		Name:   "sub-ok",
		Task:   "Count files in workspace",
		Agent:  "codex",
		NoWait: true,
	})
	if err != nil {
		t.Fatalf("Delegate sub-ok failed: %v", err)
	}
	if delRes.Verb != "spawned" {
		t.Fatalf("expected verb=spawned, got %+v", delRes)
	}

	// Append terminal report asynchronously and verify Wait unblocks with it.
	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = sb.Mgr.AppendLog("sub-ok", "worker→secretary", "TYPE: DONE\nDID: counted 42 files\nRESULT: 42\nDECISIONS: none")
	}()
	waitOut, err := sb.Mgr.Wait(ctx, WaitOptions{
		Name:         "sub-ok",
		Timeout:      3 * time.Second,
		PollInterval: 30 * time.Millisecond,
	})
	if err != nil || !strings.Contains(waitOut, "counted 42 files") {
		t.Fatalf("Wait failed: out=%q err=%v", waitOut, err)
	}
}

func TestSessionsAndAdoptExitedSession(t *testing.T) {
	sb := newTestSandbox(t)
	ctx := context.Background()

	// Create an unmanaged live Claude session file pointing at a live sleep process.
	dummy := exec.Command("sleep", "30")
	if err := dummy.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dummy.Process.Kill(); _ = dummy.Wait() })

	sessDir := filepath.Join(sb.ClaudeDir, "sessions")
	_ = os.MkdirAll(sessDir, 0o755)
	liveRec, _ := json.Marshal(map[string]any{
		"pid":       dummy.Process.Pid,
		"sessionId": "aaaa1111-bbbb-cccc-dddd-eeeeeeeeeeee",
		"name":      "ext-chat",
		"kind":      "interactive",
		"cwd":       sb.WorkDir,
		"status":    "idle",
		"tmux":      "other:@9.%9",
	})
	_ = os.WriteFile(filepath.Join(sessDir, fmt.Sprintf("%d.json", dummy.Process.Pid)), liveRec, 0o644)

	sessions, msg := sb.Mgr.Sessions()
	if len(sessions) != 1 || !strings.Contains(msg, "ext-chat") {
		t.Fatalf("expected 1 external session ext-chat, got len=%d msg=%q", len(sessions), msg)
	}

	// Create an exited session transcript and adopt it by 8-char prefix.
	exitedSID := "deadbeef-1111-2222-3333-444444444444"
	projDir := filepath.Join(sb.ClaudeDir, "projects", claudeProjectSlug(sb.WorkDir))
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, exitedSID+".jsonl"),
		[]byte(fmt.Sprintf("{\"type\":\"user\",\"cwd\":%q,\"message\":{\"content\":\"hi\"}}\n", sb.WorkDir)), 0o644)

	adoptRes, err := sb.Mgr.Adopt(ctx, AdoptOptions{
		Session: "deadbeef",
		AsName:  "adopted-w",
		NoWait:  true,
	})
	if err != nil {
		t.Fatalf("Adopt exited session failed: %v", err)
	}
	if adoptRes.Name != "adopted-w" || adoptRes.SessionID != exitedSID {
		t.Fatalf("unexpected adopt result: %+v", adoptRes)
	}
	reg, _ := sb.Mgr.Registry.Read()
	if reg.Workers["adopted-w"] == nil || reg.Workers["adopted-w"].String("session") != exitedSID {
		t.Fatalf("expected adopted-w in registry with session %s, got %+v", exitedSID, reg.Workers["adopted-w"])
	}
}

func TestSecurityBaselines(t *testing.T) {
	sb := newTestSandbox(t)

	// 1. Reject path-traversal & invalid worker names.
	for _, bad := range []string{"../evil", "a/b", "UPPER", "-dash", ""} {
		if ValidWorkerName(bad) {
			t.Fatalf("expected %q to be rejected by ValidWorkerName", bad)
		}
		if _, err := sb.Mgr.Spawn(context.Background(), SpawnOptions{Name: bad, Task: "x", NoWait: true}); err == nil {
			t.Fatalf("expected Spawn(%q) to fail", bad)
		}
	}

	// 2. Reject symlink escape in readWorkerFile (O_NOFOLLOW + os.OpenRoot).
	outside := filepath.Join(sb.Root, "outside-secret.txt")
	_ = os.WriteFile(outside, []byte("TOP_SECRET"), 0o600)
	wDir := filepath.Join(sb.Home, "workers", "sec-w")
	_ = os.MkdirAll(wDir, 0o755)
	if err := os.Symlink(outside, filepath.Join(wDir, "prompt.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Mgr.readWorkerFile("sec-w", "prompt.md"); err == nil {
		t.Fatalf("expected symlinked worker file to be rejected by O_NOFOLLOW")
	}

	// 3. Protected CURIA_* / AGENTSEC_* env keys are stripped by ResolveRemoteHost.
	cfg := config.Load(sb.Home)
	cfg.Raw["hosts"] = map[string]any{
		"gpu1": map[string]any{
			"target": "dev@127.0.0.1",
			"env": map[string]any{
				"CURIA_WORKER":    "spoofed",
				"AGENTSEC_SECRET": "spoofed",
				"SAFE_VAR":        "ok",
			},
		},
	}
	hc, err := ResolveRemoteHost("gpu1", cfg)
	if err != nil {
		t.Fatalf("ResolveRemoteHost gpu1 failed: %v", err)
	}
	if _, leaked := hc.Env["CURIA_WORKER"]; leaked {
		t.Fatalf("CURIA_WORKER must be stripped from host env")
	}
	if _, leaked := hc.Env["AGENTSEC_SECRET"]; leaked {
		t.Fatalf("AGENTSEC_SECRET must be stripped from host env")
	}
	if hc.Env["SAFE_VAR"] != "ok" {
		t.Fatalf("expected SAFE_VAR=ok, got %+v", hc.Env)
	}
}

func TestLeftoversProtectsAncestorsExternalClaudeAndSSHMux(t *testing.T) {
	sb := newTestSandbox(t)

	// 1. readProcSnapshot includes os.Getpid() and readSingleProc populates Start > 0.
	snap := readProcSnapshot()
	myPID := os.Getpid()
	me, ok := snap[myPID]
	if !ok || me == nil {
		t.Fatalf("expected readProcSnapshot to include current process %d", myPID)
	}
	if me.Start <= 0 {
		t.Fatalf("expected readSingleProc(%d).Start > 0, got %d", myPID, me.Start)
	}

	// 2. External live Claude session + child process must be protected in liveProtectedPIDs.
	extProc := exec.Command("sh", "-c", "sleep 30 & wait")
	if err := extProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if extProc.Process != nil {
			_ = extProc.Process.Kill()
			_ = extProc.Wait()
		}
	})
	sessDir := filepath.Join(sb.ClaudeDir, "sessions")
	_ = os.MkdirAll(sessDir, 0o755)
	rec, _ := json.Marshal(map[string]any{
		"pid":       extProc.Process.Pid,
		"sessionId": "ext-keep-001",
		"name":      "ext-keep",
		"kind":      "interactive",
		"cwd":       sb.WorkDir,
		"status":    "idle",
	})
	_ = os.WriteFile(filepath.Join(sessDir, fmt.Sprintf("%d.json", extProc.Process.Pid)), rec, 0o644)

	snap = readProcSnapshot()
	keep := sb.Mgr.liveProtectedPIDs(snap)
	if !keep[myPID] {
		t.Fatalf("expected myPID %d in keep", myPID)
	}
	if ppid := os.Getppid(); ppid > 1 && !keep[ppid] {
		t.Fatalf("expected parent PID %d in keep", ppid)
	}
	if !keep[extProc.Process.Pid] {
		t.Fatalf("expected external Claude session PID %d in keep", extProc.Process.Pid)
	}

	// 3. KillLeftovers must NEVER signal protected PIDs or SSH ControlMaster descendants.
	syntheticSnap := map[int]*procInfo{
		50001: {PID: 50001, PPID: 1, Argv: []string{"worker-leaker"}},
		50002: {PID: 50002, PPID: 50001, Argv: []string{"normal-child"}},
		50003: {PID: 50003, PPID: 50001, Argv: []string{"protected-ancestor-or-ext"}},
		50004: {PID: 50004, PPID: 50001, Argv: []string{"ssh:", "/tmp/u@host:22", "[mux]"}},
		50005: {PID: 50005, PPID: 1, Argv: []string{"protected-root"}},
	}
	syntheticKeep := map[int]bool{
		50003: true,
		50005: true,
	}
	signaled := map[int]bool{}
	done := sb.Mgr.killLeftoversWithSnapshot([]Leftover{
		{Kind: "proc", ID: "50001", PID: 50001, What: "worker-leaker", Sure: true},
		{Kind: "proc", ID: "50005", PID: 50005, What: "protected-root", Sure: true},
	}, syntheticSnap, syntheticKeep, func(pid int) error {
		signaled[pid] = true
		return nil
	})
	if !signaled[50001] || !signaled[50002] {
		t.Fatalf("expected leaker and normal child signaled, got %+v", signaled)
	}
	if signaled[50003] || signaled[50005] {
		t.Fatalf("protected PID was signaled! signaled=%+v", signaled)
	}
	if signaled[50004] {
		t.Fatalf("SSH ControlMaster descendant was signaled! signaled=%+v", signaled)
	}
	if len(done) != 1 {
		t.Fatalf("expected only 1 leftover reported as stopped, got %+v", done)
	}
}

func TestClaudeWakeRealConfirmAndRollback(t *testing.T) {
	sb := newTestSandbox(t)
	ctx := context.Background()

	// Replace `claude` shim with a simple sleeper (answering --help immediately) so our test controls SessionStart.
	sleepClaude := filepath.Join(sb.BinDir, "claude")
	_ = os.WriteFile(sleepClaude, []byte("#!/bin/sh\nif [ \"$1\" = \"--help\" ]; then exit 0; fi\nsleep 30\n"), 0o755)

	sid := "22222222-3333-4444-5555-666666666666"
	projDir := filepath.Join(sb.ClaudeDir, "projects", claudeProjectSlug(sb.WorkDir))
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, sid+".jsonl"),
		[]byte(fmt.Sprintf("{\"type\":\"user\",\"cwd\":%q,\"message\":{\"content\":\"hi\"}}\n", sb.WorkDir)), 0o644)

	seedShelved := func(name string) {
		_ = sb.Mgr.Registry.Update(func(r *registry.Registry) error {
			r.Workers[name] = registry.Worker{
				"name":         name,
				"agent":        "claude",
				"model":        "claude-sonnet-5-5",
				"dir":          sb.WorkDir,
				"status":       "SHELVED",
				"session":      sid,
				"tmux_socket":  sb.TmuxSocket,
				"tmux_session": sb.TmuxSession,
			}
			return nil
		})
	}

	// Case A: Wake clears session to nil and genuinely waits until SessionStart writes sid back!
	seedShelved("cw-ok")
	observedNilSession := make(chan bool, 1)
	go func() {
		// Poll until Wake clears session to nil, then wait 150ms and simulate SessionStart hook.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if w, _ := sb.Mgr.Registry.Lookup("cw-ok", false); w != nil && w.String("status") == "STARTING" && w.String("session") == "" {
				observedNilSession <- true
				time.Sleep(150 * time.Millisecond)
				_ = sb.Mgr.Registry.Update(func(r *registry.Registry) error {
					if rw := r.Workers["cw-ok"]; rw != nil {
						rw["session"] = sid
					}
					return nil
				})
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		observedNilSession <- false
	}()

	confirmWait := 4 * time.Second
	wRes, err := sb.Mgr.Wake(ctx, WakeOptions{
		Name:        "cw-ok",
		NoWait:      false,
		ConfirmWait: &confirmWait,
	})
	if err != nil {
		t.Fatalf("Wake cw-ok failed: %v", err)
	}
	if !<-observedNilSession {
		t.Fatalf("Wake did not clear Claude session to nil before waiting for SessionStart!")
	}
	if wRes.SessionID != sid || wRes.WokenAt == "" {
		t.Fatalf("unexpected wake result: %+v", wRes)
	}

	// Case B: Mismatched session ID rolls back worker to SHELVED with original sid preserved.
	seedShelved("cw-mismatch")
	go func() {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if w, _ := sb.Mgr.Registry.Lookup("cw-mismatch", false); w != nil && w.String("status") == "STARTING" && w.String("session") == "" {
				time.Sleep(80 * time.Millisecond)
				_ = sb.Mgr.Registry.Update(func(r *registry.Registry) error {
					if rw := r.Workers["cw-mismatch"]; rw != nil {
						rw["session"] = "wrong-session-999"
					}
					return nil
				})
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	if _, err := sb.Mgr.Wake(ctx, WakeOptions{
		Name:        "cw-mismatch",
		NoWait:      false,
		ConfirmWait: &confirmWait,
	}); err == nil || !strings.Contains(err.Error(), "different session") {
		t.Fatalf("expected wake failure on mismatched session, got err=%v", err)
	}
	reg, _ := sb.Mgr.Registry.Read()
	if reg.Workers["cw-mismatch"].String("status") != "SHELVED" || reg.Workers["cw-mismatch"].String("session") != sid {
		t.Fatalf("expected rollback to SHELVED with original sid=%s, got %+v", sid, reg.Workers["cw-mismatch"])
	}

	// Case C: Claude process exits immediately -> wake rolls back cleanly to SHELVED.
	_ = os.WriteFile(sleepClaude, []byte("#!/bin/sh\nif [ \"$1\" = \"--help\" ]; then exit 0; fi\nexit 1\n"), 0o755)
	seedShelved("cw-exit")
	if _, err := sb.Mgr.Wake(ctx, WakeOptions{
		Name:        "cw-exit",
		NoWait:      false,
		ConfirmWait: &confirmWait,
	}); err == nil || !strings.Contains(err.Error(), "claude exited") {
		t.Fatalf("expected wake failure on immediate claude exit, got err=%v", err)
	}
	reg, _ = sb.Mgr.Registry.Read()
	if reg.Workers["cw-exit"].String("status") != "SHELVED" || reg.Workers["cw-exit"].String("session") != sid {
		t.Fatalf("expected rollback to SHELVED after exit, got %+v", reg.Workers["cw-exit"])
	}
}

func TestReadSafeBriefFileSecurityAndInitialMDPerms(t *testing.T) {
	sb := newTestSandbox(t)
	briefsDir := filepath.Join(sb.Home, "briefs")
	_ = os.MkdirAll(briefsDir, 0o755)
	allowed := []string{briefsDir, filepath.Join(sb.Home, "work"), filepath.Join(sb.Home, "reports")}

	// 1. Out-of-root file -> ErrForbidden
	outside := filepath.Join(sb.Root, "secret.md")
	_ = os.WriteFile(outside, []byte("SECRET"), 0o600)
	if _, err := readSafeBriefFile(outside, allowed); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for outside file, got %v", err)
	}
	if _, err := readSafeBriefFile(filepath.Join(briefsDir, "..", "..", "secret.md"), allowed); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for traversal path, got %v", err)
	}

	// 2. Symlink inside allowed root escaping outside -> ErrForbidden
	symPath := filepath.Join(briefsDir, "evil-link.md")
	if err := os.Symlink(outside, symPath); err != nil {
		t.Fatal(err)
	}
	if _, err := readSafeBriefFile(symPath, allowed); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for symlink brief, got %v", err)
	}

	// 3. FIFO inside allowed root -> rejected immediately without blocking!
	fifoPath := filepath.Join(briefsDir, "hang.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := readSafeBriefFile(fifoPath, allowed)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected ErrForbidden for FIFO brief, got %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("readSafeBriefFile blocked on FIFO!")
	}

	// 4. Oversized file (> MaxBriefBytes) -> ErrInvalidInput
	bigPath := filepath.Join(briefsDir, "huge.md")
	_ = os.WriteFile(bigPath, make([]byte, MaxBriefBytes+64), 0o600)
	if _, err := readSafeBriefFile(bigPath, allowed); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for oversized brief, got %v", err)
	}

	// 5. Valid regular file succeeds, and prepareWorker writes initial.md with 0600 mode!
	goodPath := filepath.Join(briefsDir, "good.md")
	_ = os.WriteFile(goodPath, []byte("# Brief\nResume safely\n"), 0o600)
	got, err := readSafeBriefFile(goodPath, allowed)
	if err != nil || !strings.Contains(string(got), "Resume safely") {
		t.Fatalf("expected valid brief read, err=%v got=%q", err, string(got))
	}

	if _, err := sb.Mgr.Spawn(context.Background(), SpawnOptions{
		Name:   "perm-w",
		Task:   "Check initial.md permissions",
		Dir:    sb.WorkDir,
		Agent:  "codex",
		NoWait: true,
	}); err != nil {
		t.Fatalf("Spawn perm-w: %v", err)
	}
	fi, err := os.Stat(filepath.Join(sb.Home, "workers", "perm-w", "initial.md"))
	if err != nil {
		t.Fatalf("stat initial.md: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected initial.md mode 0600, got %04o", fi.Mode().Perm())
	}
}

func TestConcurrentWakeDoubleClickPrevented(t *testing.T) {
	sb := newTestSandbox(t)
	ctx := context.Background()

	codexSID := "race-codex-sid"
	rDir := filepath.Join(sb.CodexDir, "sessions", "2026", "12", "26")
	_ = os.MkdirAll(rDir, 0o755)
	_ = os.WriteFile(filepath.Join(rDir, "rollout-1-"+codexSID+".jsonl"), []byte("{}\n"), 0o644)

	_ = sb.Mgr.Registry.Update(func(r *registry.Registry) error {
		r.Workers["dbl-w"] = registry.Worker{
			"name":         "dbl-w",
			"agent":        "codex",
			"dir":          sb.WorkDir,
			"status":       "SHELVED",
			"session":      codexSID,
			"tmux_socket":  sb.TmuxSocket,
			"tmux_session": sb.TmuxSession,
		}
		return nil
	})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = sb.Mgr.Wake(ctx, WakeOptions{Name: "dbl-w", NoWait: true})
		}(i)
	}
	wg.Wait()

	successes := 0
	conflicts := 0
	for _, e := range errs {
		if e == nil {
			successes++
		} else if errors.Is(e, ErrConflict) {
			conflicts++
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("expected 1 success and 1 ErrConflict on concurrent Wake, got errs=%v", errs)
	}
}

func TestRunSSHCommandConcurrentStdoutStderrAndTimeoutRace(t *testing.T) {
	// Spin up an in-process loopback SSH server to verify runSSHCommand is -race clean
	// under concurrent stdout+stderr writes AND context cancellation timeout.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			rawConn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						continue
					}
					go func(ch ssh.Channel, in <-chan *ssh.Request) {
						defer ch.Close()
						for req := range in {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var payload struct{ Cmd string }
							_ = ssh.Unmarshal(req.Payload, &payload)
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
							if strings.Contains(payload.Cmd, "FLOOD") {
								var wg sync.WaitGroup
								wg.Add(2)
								go func() {
									defer wg.Done()
									for i := 0; i < 100; i++ {
										_, _ = ch.Write([]byte("STDOUT-LINE\n"))
									}
								}()
								go func() {
									defer wg.Done()
									for i := 0; i < 100; i++ {
										_, _ = ch.Stderr().Write([]byte("STDERR-LINE\n"))
									}
								}()
								wg.Wait()
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							}
							if strings.Contains(payload.Cmd, "HANG") {
								// Stream stdout & stderr concurrently until client closes session on timeout.
								for i := 0; i < 200; i++ {
									if _, werr := ch.Write([]byte("tick\n")); werr != nil {
										return
									}
									if _, werr := ch.Stderr().Write([]byte("err\n")); werr != nil {
										return
									}
									time.Sleep(15 * time.Millisecond)
								}
								return
							}
							if strings.Contains(payload.Cmd, `case "$d" in`) && strings.Contains(payload.Cmd, `"~/"*)`) {
								_, _ = ch.Write([]byte("@42\n"))
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							}
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
							return
						}
					}(ch, chReqs)
				}
			}(rawConn)
		}
	}()

	client, err := ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{
		User:            "test",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         3 * time.Second,
	})
	if err != nil {
		t.Fatalf("ssh.Dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	// 1. Concurrent stdout + stderr hammering under -race!
	out, err := runSSHCommand(context.Background(), client, "FLOOD", "")
	if err != nil {
		t.Fatalf("FLOOD failed: %v", err)
	}
	if !strings.Contains(out, "STDOUT-LINE") || !strings.Contains(out, "STDERR-LINE") {
		t.Fatalf("expected both stdout and stderr in combined output, got len=%d", len(out))
	}

	// 2. Context timeout cancellation under -race (must close session & wait <-done cleanly).
	tctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err = runSSHCommand(tctx, client, "HANG", "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	// 3. Verify remoteSpawnTmuxWindow expands ~/ properly on remote shell.
	winID, err := remoteSpawnTmuxWindow(context.Background(), client, "curia-remote", "rw1", "~/projects/demo", "echo hi", nil)
	if err != nil || winID != "@42" {
		t.Fatalf("expected remoteSpawnTmuxWindow to expand ~/ and return @42, got winID=%q err=%v", winID, err)
	}
}

func TestTmuxRunnerWorkerPanePipeDelimiterParsing(t *testing.T) {
	fakeBin := t.TempDir()
	outFile := filepath.Join(t.TempDir(), "tmux-worker-pane.txt")
	tmuxShim := filepath.Join(fakeBin, "tmux")
	if err := os.WriteFile(tmuxShim, []byte("#!/bin/sh\ncat "+outFile+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	tr := &TmuxRunner{TmuxBin: tmuxShim}

	// Case 1: Skip sidebar labeled via @curia-role, pick main worker pane.
	_ = os.WriteFile(outFile, []byte("%1|sidebar|\n%2||\n"), 0o644)
	if got := tr.ResolveWorkerPane("", "@5"); got != "%2" {
		t.Fatalf("ResolveWorkerPane(@curia-role=sidebar) = %q, want %%2", got)
	}

	// Case 2: Skip sidebar labeled via legacy @curia_role.
	_ = os.WriteFile(outFile, []byte("%3||sidebar\n%4||\n"), 0o644)
	if got := tr.ResolveWorkerPane("", "@6"); got != "%4" {
		t.Fatalf("ResolveWorkerPane(@curia_role=sidebar) = %q, want %%4", got)
	}

	// Case 3: Direct pane ID returns immediately without calling tmux.
	if got := tr.ResolveWorkerPane("", "%99"); got != "%99" {
		t.Fatalf("ResolveWorkerPane(%%99) = %q, want %%99", got)
	}
}
