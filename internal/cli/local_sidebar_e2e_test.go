package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/secretary"
	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/tmuxcc"
)

func TestLocalWorkerSpawnAndWakeAutoAttachSidebarIsolatedTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required for local worker sidebar E2E test")
	}

	curiaBin := buildTestBinary(t)
	simBin := filepath.Join(t.TempDir(), "curia-sim")
	if out, err := exec.Command("go", "build", "-o", simBin, "../../cmd/curia-sim").CombinedOutput(); err != nil {
		t.Fatalf("build curia-sim: %v\n%s", err, string(out))
	}

	// Use short path for TMUX_TMPDIR to stay well below Unix socket path limits.
	tmuxTmp, err := os.MkdirTemp("", "ct-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxTmp) })

	root := t.TempDir()
	home := filepath.Join(root, "curia-home")
	workDir := filepath.Join(root, "work")
	codexDir := filepath.Join(root, "codex")
	binDir := filepath.Join(root, "bin")
	sock := fmt.Sprintf("curia-lsb-%d", os.Getpid())
	sess := "curia-lsb"

	for _, d := range []string{home, workDir, codexDir, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = tmuxcc.KillIsolatedServer(tmuxTmp, sock, sess)
	})

	if err := os.Symlink(curiaBin, filepath.Join(binDir, "curia")); err != nil {
		t.Fatal(err)
	}
	if _, err := simagent.InstallWrapperShims(binDir, simBin, map[string]string{
		"CURIA_HOME":      home,
		"CODEX_HOME":      codexDir,
		"TMUX_TMPDIR":     tmuxTmp,
		"CURIA_SIM_SPEED": "fast",
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"token":"tok"}`+"\n"), 0o600)

	// Omit worker_sidebar to verify default-enabled behavior alongside dashboard: true.
	cfgBytes, _ := json.MarshalIndent(map[string]any{
		"language":        "en",
		"secretary_agent": "codex",
		"dashboard":       true,
		"tmux_session":    sess,
		"tmux_socket":     sock,
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(home, "config.json"), append(cfgBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	cleanEnv := simagent.SanitizeEnv(os.Environ(), map[string]string{
		"PATH":        binDir + ":" + os.Getenv("PATH"),
		"CURIA_HOME":  home,
		"TMUX_TMPDIR": tmuxTmp,
		"CODEX_HOME":  codexDir,
		"CURIA_BIN":   filepath.Join(binDir, "curia"),
		"NO_COLOR":    "1",
	})

	runTmux := func(args ...string) string {
		t.Helper()
		full := append([]string{"-L", sock}, args...)
		cmd := exec.Command("tmux", full...)
		cmd.Env = tmuxcc.IsolatedEnv(tmuxTmp)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runCLI := func(stdin string, args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(curiaBin, args...)
		cmd.Env = cleanEnv
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = 1
			}
		}
		return stdout.String(), stderr.String(), code
	}

	type paneDetail struct {
		ID    string
		Role  string
		Width int
		Cmd   string
	}
	listWindowPanes := func(win string) []paneDetail {
		t.Helper()
		raw := runTmux("list-panes", "-t", win, "-F", "#{pane_id}|#{@curia-role}|#{pane_width}|#{pane_start_command}")
		var res []paneDetail
		for _, line := range strings.Split(raw, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			parts := strings.SplitN(line, "|", 4)
			if len(parts) < 4 {
				continue
			}
			w, _ := strconv.Atoi(parts[2])
			res = append(res, paneDetail{
				ID:    parts[0],
				Role:  parts[1],
				Width: w,
				Cmd:   parts[3],
			})
		}
		return res
	}

	// 1. Create wide secretary window (160x40) and lay out the 4 dashboard panes.
	secOut := runTmux("new-session", "-d", "-s", sess, "-n", "secretary", "-x", "160", "-y", "40", "-P", "-F", "#{window_id}|#{pane_id}", "sleep 60")
	secParts := strings.Split(secOut, "|")
	if len(secParts) != 2 {
		t.Fatalf("unexpected new-session output: %q", secOut)
	}
	secWin, secPane := secParts[0], secParts[1]
	runTmux("set-option", "-p", "-t", secPane, "@curia-role", "secretary")

	if out, errOut, code := runCLI("", "dashboard", "layout"); code != 0 {
		t.Fatalf("dashboard layout failed: code=%d out=%q err=%q", code, out, errOut)
	}

	assertSecretaryIntact := func(stage string) {
		t.Helper()
		panes := listWindowPanes(secWin)
		roles := map[string]int{}
		for _, p := range panes {
			roles[p.Role]++
		}
		if roles["secretary"] != 1 {
			t.Fatalf("[%s] expected 1 secretary pane in %s, got roles=%v panes=%+v", stage, secWin, roles, panes)
		}
		if roles[secretary.WorkerSidebarRole] != 0 {
			t.Fatalf("[%s] worker-sidebar leaked into secretary window %s! roles=%v panes=%+v", stage, secWin, roles, panes)
		}
		for _, dp := range secretary.DashPanes {
			if roles[dp] != 1 {
				t.Fatalf("[%s] missing dashboard pane %q in secretary window %s: roles=%v panes=%+v", stage, dp, secWin, roles, panes)
			}
		}
	}
	assertSecretaryIntact("initial")

	assertWorkerHasSidebar := func(stage, win, workerName string) {
		t.Helper()
		panes := listWindowPanes(win)
		if len(panes) != 2 {
			t.Fatalf("[%s] expected 2 panes (worker + worker-sidebar) in %s, got %d: %+v", stage, win, len(panes), panes)
		}
		var mainPane, sbPane *paneDetail
		for i := range panes {
			switch panes[i].Role {
			case secretary.WorkerMainRole:
				mainPane = &panes[i]
			case secretary.WorkerSidebarRole:
				sbPane = &panes[i]
			}
		}
		if mainPane == nil || sbPane == nil {
			t.Fatalf("[%s] expected worker + worker-sidebar roles in %s, got %+v", stage, win, panes)
		}
		if sbPane.Width < 35 || sbPane.Width > 70 {
			t.Fatalf("[%s] unexpected sidebar pane width %d (window 160 cols, 32%% target) in %s", stage, sbPane.Width, win)
		}
		if !strings.Contains(sbPane.Cmd, "sidebar show") || !strings.Contains(sbPane.Cmd, workerName) {
			t.Fatalf("[%s] unexpected sidebar start command %q (want sidebar show %s)", stage, sbPane.Cmd, workerName)
		}

		// Verify sidebar renders worker content cleanly.
		var rendered string
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			out := runTmux("capture-pane", "-p", "-t", sbPane.ID)
			if strings.Contains(out, workerName) {
				rendered = out
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if rendered == "" {
			// Fallback: verify `curia sidebar show <worker> --once` renders the worker name.
			onceOut, onceErr, onceCode := runCLI("", "sidebar", "show", workerName, "--once")
			if onceCode != 0 || !strings.Contains(onceOut, workerName) {
				t.Fatalf("[%s] sidebar pane did not render %q and --once failed: code=%d out=%q err=%q", stage, workerName, onceCode, onceOut, onceErr)
			}
		}
	}

	// 2. Spawn a local worker and verify right-hand worker-sidebar attaches automatically.
	out, errOut, code := runCLI("Check local sidebar on spawn", "spawn", "local-sb", "--dir", workDir, "--agent", "codex", "--no-wait")
	if code != 0 || !strings.Contains(out, "spawned local-sb") {
		t.Fatalf("spawn local-sb failed: code=%d out=%q err=%q", code, out, errOut)
	}

	regStore := registry.New(home)
	w, err := regStore.Lookup("local-sb", false)
	if err != nil || w == nil || w.String("window") == "" {
		t.Fatalf("expected local-sb in registry with window, got %+v (err=%v)", w, err)
	}
	spawnWin := w.String("window")
	assertWorkerHasSidebar("after-spawn", spawnWin, "local-sb")
	assertSecretaryIntact("after-spawn")

	// 3. Record a session ID so codex worker can be shelved, then shelve & wake it.
	// Create a fake codex rollout file so ConversationExists returns true.
	sessID := "01950000-0000-7000-8000-000000000001"
	rolloutDir := filepath.Join(codexDir, "sessions", "2026", "12", "27")
	if err := os.MkdirAll(rolloutDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rolloutDir, "rollout-2026-12-27T00-00-00-"+sessID+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := regStore.Update(func(r *registry.Registry) error {
		if rw := r.Workers["local-sb"]; rw != nil {
			rw["session"] = sessID
			rw["status"] = "DONE"
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	out, errOut, code = runCLI("", "shelve", "local-sb", "--force")
	if code != 0 || !strings.Contains(out, "shelved local-sb") {
		t.Fatalf("shelve local-sb failed: code=%d out=%q err=%q", code, out, errOut)
	}

	out, errOut, code = runCLI("", "wake", "local-sb", "--no-wait")
	if code != 0 || !strings.Contains(out, "woke local-sb") {
		t.Fatalf("wake local-sb failed: code=%d out=%q err=%q", code, out, errOut)
	}
	w, err = regStore.Lookup("local-sb", false)
	if err != nil || w == nil || w.String("window") == "" {
		t.Fatalf("expected woken local-sb in registry with window, got %+v (err=%v)", w, err)
	}
	wakeWin := w.String("window")
	assertWorkerHasSidebar("after-wake", wakeWin, "local-sb")
	assertSecretaryIntact("after-wake")

	// 4. Disable worker_sidebar and verify a newly spawned local worker does NOT attach a sidebar.
	if out, errOut, code := runCLI("", "sidebar", "off"); code != 0 {
		t.Fatalf("sidebar off failed: code=%d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = runCLI("No sidebar expected", "spawn", "local-sb-off", "--dir", workDir, "--agent", "codex", "--no-wait")
	if code != 0 || !strings.Contains(out, "spawned local-sb-off") {
		t.Fatalf("spawn local-sb-off failed: code=%d out=%q err=%q", code, out, errOut)
	}
	wOff, err := regStore.Lookup("local-sb-off", false)
	if err != nil || wOff == nil || wOff.String("window") == "" {
		t.Fatalf("expected local-sb-off in registry with window, got %+v (err=%v)", wOff, err)
	}
	offPanes := listWindowPanes(wOff.String("window"))
	if len(offPanes) != 1 {
		t.Fatalf("expected 1 pane when worker_sidebar=false, got %d: %+v", len(offPanes), offPanes)
	}
	assertSecretaryIntact("after-sidebar-off")
}
