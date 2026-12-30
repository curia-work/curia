package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/tmuxcc"
	"github.com/curia-work/curia/internal/uds"
	"github.com/curia-work/curia/internal/worker"
)

// TestUDSWorkerSpawnAndWakeParamForwardingAndConcurrency verifies that:
//  1. worker.spawn forwards all CLI parameters (brief_files, host, dir, model, agent, discuss, for, budget, effort, no_wait, task)
//     and resolves caller_cwd from req.Ctx;
//  2. worker.wake forwards all CLI parameters cleanly;
//  3. a slow in-flight worker.spawn on one UDS connection does NOT block concurrent UDS RPCs (e.g. health.ping).
func TestUDSWorkerSpawnAndWakeParamForwardingAndConcurrency(t *testing.T) {
	home := t.TempDir()
	sock := filepath.Join(home, "daemon.sock")
	srv := uds.NewServer(home, sock)

	var (
		mu          sync.Mutex
		gotSpawn    map[string]any
		gotWake     map[string]any
		spawnBlock  = make(chan struct{})
		spawnEnter  = make(chan struct{})
		releaseOnce sync.Once
	)
	srv.OnWorkerSpawn = func(ctx context.Context, params map[string]any) (map[string]any, int, error) {
		mu.Lock()
		gotSpawn = params
		mu.Unlock()
		if params["name"] == "slow-remote" {
			close(spawnEnter)
			select {
			case <-spawnBlock:
			case <-ctx.Done():
				return nil, 1, ctx.Err()
			}
		}
		return map[string]any{
			"ok":     true,
			"stdout": "spawned " + fmt.Sprint(params["name"]) + "\n",
		}, 0, nil
	}
	srv.OnWorkerWake = func(ctx context.Context, params map[string]any) (map[string]any, int, error) {
		mu.Lock()
		gotWake = params
		mu.Unlock()
		return map[string]any{
			"ok":     true,
			"stdout": "woke " + fmt.Sprint(params["name"]) + "\n",
		}, 0, nil
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("uds start: %v", err)
	}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(spawnBlock) })
		_ = srv.Close()
	})

	cli := uds.NewClient(sock)

	// 1. health.ping advertises worker.spawn & worker.wake capabilities.
	pingResp, err := cli.Call("health.ping", nil, uds.DefaultContext())
	if err != nil || pingResp.Error != nil {
		t.Fatalf("health.ping failed: err=%v resp=%+v", err, pingResp)
	}
	pingJSON, _ := json.Marshal(pingResp.Result)
	if !strings.Contains(string(pingJSON), "worker.spawn") || !strings.Contains(string(pingJSON), "worker.wake") {
		t.Fatalf("expected worker.spawn and worker.wake in health.ping capabilities, got: %s", string(pingJSON))
	}

	// 2. worker.spawn forwards every parameter including brief_files, host, dir, and caller_cwd.
	reqCtx := &uds.RequestContext{Cwd: "/caller/repo"}
	spawnParams := map[string]any{
		"name":        "rem-worker",
		"task":        "implement feature",
		"brief_files": []string{"/tmp/brief1.md", "docs/brief2.md"},
		"dir":         "/remote/repo",
		"host":        "gce-dev",
		"model":       "gemini-3",
		"agent":       "agy",
		"discuss":     true,
		"for":         "boss-w",
		"budget":      12.5,
		"effort":      "high",
		"no_wait":     true,
	}
	resp, err := cli.CallContext(t.Context(), "worker.spawn", spawnParams, reqCtx)
	if err != nil || resp.Error != nil || resp.ExitCode != 0 {
		t.Fatalf("worker.spawn failed: err=%v resp=%+v", err, resp)
	}
	mu.Lock()
	if gotSpawn["name"] != "rem-worker" ||
		gotSpawn["host"] != "gce-dev" ||
		gotSpawn["dir"] != "/remote/repo" ||
		gotSpawn["model"] != "gemini-3" ||
		gotSpawn["agent"] != "agy" ||
		gotSpawn["discuss"] != true ||
		gotSpawn["for"] != "boss-w" ||
		gotSpawn["effort"] != "high" ||
		gotSpawn["no_wait"] != true ||
		gotSpawn["caller_cwd"] != "/caller/repo" {
		mu.Unlock()
		t.Fatalf("worker.spawn params mismatch: %+v", gotSpawn)
	}
	gotBriefs := strSliceVal(gotSpawn, "brief_files")
	if len(gotBriefs) != 2 || gotBriefs[0] != "/tmp/brief1.md" || gotBriefs[1] != "docs/brief2.md" {
		mu.Unlock()
		t.Fatalf("brief_files mismatch: %+v", gotBriefs)
	}
	if floatVal(gotSpawn, "budget") != 12.5 {
		mu.Unlock()
		t.Fatalf("budget mismatch: %v", gotSpawn["budget"])
	}
	mu.Unlock()

	// 3. worker.wake forwards all parameters.
	wakeResp, err := cli.CallContext(t.Context(), "worker.wake", map[string]any{
		"name":        "shelved-w",
		"model":       "sonnet",
		"dir":         "./sub",
		"brief":       true,
		"brief_path":  "briefs/shelved-w.md",
		"effort":      "medium",
		"instruction": "continue",
		"quiet":       false,
		"no_wait":     true,
	}, reqCtx)
	if err != nil || wakeResp.Error != nil || wakeResp.ExitCode != 0 {
		t.Fatalf("worker.wake failed: err=%v resp=%+v", err, wakeResp)
	}
	mu.Lock()
	if gotWake["name"] != "shelved-w" || gotWake["brief"] != true || gotWake["brief_path"] != "briefs/shelved-w.md" || gotWake["caller_cwd"] != "/caller/repo" {
		mu.Unlock()
		t.Fatalf("worker.wake params mismatch: %+v", gotWake)
	}
	mu.Unlock()

	// 4. Slow in-flight worker.spawn must NOT block concurrent health.ping on another UDS connection.
	slowDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r, callErr := cli.CallContext(ctx, "worker.spawn", map[string]any{"name": "slow-remote"}, reqCtx)
		if callErr != nil {
			slowDone <- callErr
			return
		}
		if r.Error != nil || r.ExitCode != 0 {
			slowDone <- fmt.Errorf("unexpected resp: %+v", r)
			return
		}
		slowDone <- nil
	}()

	<-spawnEnter
	t0 := time.Now()
	fastPing, err := cli.Call("health.ping", nil, uds.DefaultContext())
	elapsed := time.Since(t0)
	if err != nil || fastPing.Error != nil {
		t.Fatalf("concurrent health.ping failed while worker.spawn in-flight: err=%v resp=%+v", err, fastPing)
	}
	if elapsed > time.Second {
		t.Fatalf("health.ping blocked behind in-flight worker.spawn (%v)", elapsed)
	}
	releaseOnce.Do(func() { close(spawnBlock) })
	if err := <-slowDone; err != nil {
		t.Fatalf("slow worker.spawn failed: %v", err)
	}
}

// TestDaemonUDSWorkerSpawnAndWakeEndToEnd exercises real daemon handleUDSWorkerSpawn
// and handleUDSWorkerWake against an isolated tmux server with a stub codex binary.
func TestDaemonUDSWorkerSpawnAndWakeEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required")
	}

	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	workDir := filepath.Join(root, "work")
	codexDir := filepath.Join(root, "codex")
	fakeBin := filepath.Join(root, "fake-bin")
	tmuxTmp, err := os.MkdirTemp("/tmp", "curia-udssp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmp) })

	for _, dir := range []string{home, workDir, codexDir, fakeBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Fake codex executable + auth.json so CodexAgent.Available passes and tmux window stays alive.
	fakeCodex := filepath.Join(fakeBin, "codex")
	if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sock := fmt.Sprintf("dsp-%d", os.Getpid())
	sess := "curia"
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sess)
	})

	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "agy",
		"tmux_session":    sess,
		"tmux_socket":     sock,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	origPath := os.Getenv("PATH")
	t.Setenv("PATH", fakeBin+":"+origPath)
	t.Setenv("TMUX_TMPDIR", tmuxTmp)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CODEX_HOME", codexDir)

	// Start isolated tmux session.
	cmd := exec.Command("tmux", "-L", sock, "new-session", "-d", "-s", sess, "-n", "secretary", "sleep", "60")
	cmd.Env = tmuxcc.IsolatedEnv(tmuxTmp)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session failed: %v (%s)", err, string(out))
	}

	d := startTestDaemon(t, Options{
		Home:             home,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableWorkbench: true,
		DisableRemoteMux: true,
	})

	briefPath := filepath.Join(root, "brief.md")
	if err := os.WriteFile(briefPath, []byte("# Detailed Brief\nShip UDS spawn proxy.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cli := uds.NewClient(d.ControlSock())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Spawn via UDS with --brief-file and relative --dir resolved via caller_cwd.
	resp, err := cli.CallContext(ctx, "worker.spawn", map[string]any{
		"name":        "uds-sp-w",
		"task":        "run brief",
		"brief_files": []string{"brief.md"},
		"dir":         "work",
		"agent":       "codex",
		"model":       "gpt-5.4",
		"no_wait":     true,
	}, &uds.RequestContext{Cwd: root})
	if err != nil || resp.Error != nil || resp.ExitCode != 0 {
		t.Fatalf("UDS worker.spawn failed: err=%v rpcErr=%+v resp=%+v", err, resp.Error, resp)
	}
	w, err := d.Registry.Lookup("uds-sp-w", false)
	if err != nil || w == nil {
		t.Fatalf("expected uds-sp-w in registry, got w=%+v err=%v", w, err)
	}
	if w.String("dir") != workDir {
		t.Fatalf("expected resolved dir %s, got %s", workDir, w.String("dir"))
	}
	taskBytes, err := os.ReadFile(filepath.Join(home, "workers", "uds-sp-w", "task.md"))
	if err != nil || !strings.Contains(string(taskBytes), "Ship UDS spawn proxy.") {
		t.Fatalf("expected brief-file content in task.md, got err=%v content=%q", err, string(taskBytes))
	}
	tr := &worker.TmuxRunner{Socket: sock, Session: sess, TmpDir: tmuxTmp}
	if !tr.AliveWindows(sock, sess)[w.String("window")] {
		t.Fatalf("expected spawned window %s to be alive", w.String("window"))
	}

	// 2. Seed session transcript, shelve via UDS, then wake via UDS.
	sid := "uds-wake-sid-1"
	rDir := filepath.Join(codexDir, "sessions", "2026", "12", "30")
	_ = os.MkdirAll(rDir, 0o755)
	_ = os.WriteFile(filepath.Join(rDir, "rollout-1-"+sid+".jsonl"), []byte("{}\n"), 0o644)
	_ = d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["uds-sp-w"]["session"] = sid
		r.Workers["uds-sp-w"]["status"] = "DONE"
		return nil
	})

	shResp, err := cli.CallContext(ctx, "worker.shelve", map[string]any{"name": "uds-sp-w", "note": "pause"}, uds.DefaultContext())
	if err != nil || shResp.Error != nil || shResp.ExitCode != 0 {
		t.Fatalf("UDS worker.shelve failed: err=%v resp=%+v", err, shResp)
	}

	wkResp, err := cli.CallContext(ctx, "worker.wake", map[string]any{
		"name":        "uds-sp-w",
		"instruction": "resume via uds",
		"no_wait":     true,
	}, &uds.RequestContext{Cwd: root})
	if err != nil || wkResp.Error != nil || wkResp.ExitCode != 0 {
		t.Fatalf("UDS worker.wake failed: err=%v resp=%+v", err, wkResp)
	}
	wAfter, _ := d.Registry.Lookup("uds-sp-w", false)
	if wAfter == nil || wAfter.String("status") == "SHELVED" || wAfter.String("window") == "" {
		t.Fatalf("expected uds-sp-w woken with live window, got %+v", wAfter)
	}
	if !tr.AliveWindows(sock, sess)[wAfter.String("window")] {
		t.Fatalf("expected woken window %s to be alive", wAfter.String("window"))
	}
}

func TestResolveWakeDirUsesManagerResolveNameForRenamedRemoteWorker(t *testing.T) {
	home := t.TempDir()
	d, err := New(Options{
		Home:             home,
		DisableFSWatch:   true,
		DisableLifecycle: true,
		DisableWorkbench: true,
		DisableRemoteMux: true,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	if err := d.Registry.Update(func(r *registry.Registry) error {
		r.Workers["rem-new"] = registry.Worker{
			"name":   "rem-new",
			"host":   "gce-dev",
			"status": "SHELVED",
			"dir":    "/remote/orig",
		}
		r.Workers["loc-new"] = registry.Worker{
			"name":   "loc-new",
			"status": "SHELVED",
			"dir":    "/local/orig",
		}
		if r.Extra == nil {
			r.Extra = map[string]any{}
		}
		r.Extra["renamed"] = map[string]any{"rem-from-reg": "rem-new"}
		return nil
	}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "aliases.json"), []byte(`{"rem-from-alias":"rem-new"}`+"\n"), 0o644); err != nil {
		t.Fatalf("write aliases.json: %v", err)
	}

	mgr := d.workerManager()
	defer mgr.Shutdown()

	callerCwd := "/local/caller/dir"
	// Renamed remote worker resolved via aliases.json must NOT join local callerCwd.
	if got := d.resolveWakeDir(mgr, "rem-from-alias", "sub/repo", callerCwd); got != "sub/repo" {
		t.Fatalf("expected remote dir untouched for aliases.json alias, got %q", got)
	}
	// Renamed remote worker resolved via registry.json["renamed"] must NOT join local callerCwd.
	if got := d.resolveWakeDir(mgr, "rem-from-reg", "sub/repo", callerCwd); got != "sub/repo" {
		t.Fatalf("expected remote dir untouched for registry renamed alias, got %q", got)
	}
	// Local worker MUST still resolve relative dir against callerCwd.
	wantLocal := filepath.Join(callerCwd, "sub/repo")
	if got := d.resolveWakeDir(mgr, "loc-new", "sub/repo", callerCwd); got != wantLocal {
		t.Fatalf("expected local dir resolved against callerCwd (%q), got %q", wantLocal, got)
	}
}
