package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
)

func TestRemoteViewTabNameAndAttachCommand(t *testing.T) {
	if got := RemoteViewTabName("curia-tauri-shell", "gce", "gce-dev"); got != "curia-tauri-shell@gce" {
		t.Fatalf("RemoteViewTabName = %q, want curia-tauri-shell@gce", got)
	}
	if got := RemoteViewTabName("rv-al-pr824", "", "gce-dev"); got != "rv-al-pr824@gce-dev" {
		t.Fatalf("RemoteViewTabName fallback = %q, want rv-al-pr824@gce-dev", got)
	}
	longTab := RemoteViewTabName("very-long-worker-name-exceeding-limit", "gce-prod-cluster", "gce-dev")
	if len(longTab) != 32 {
		t.Fatalf("expected 32-char truncation, got len=%d (%q)", len(longTab), longTab)
	}

	cfg := &config.Config{
		Raw: map[string]any{
			"hosts": map[string]any{
				"gce": map[string]any{
					"target":        "gce-dev",
					"port":          2222,
					"identity_file": "~/.ssh/id_ed25519",
				},
			},
		},
	}
	w := registry.Worker{
		"name":           "curia-tauri-shell",
		"host":           "gce-dev",
		"host_alias":     "gce",
		"window":         "@0",
		"remote_session": "curia-remote",
	}
	argv, err := RemoteAttachCommand(w, cfg)
	if err != nil {
		t.Fatalf("RemoteAttachCommand: %v", err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{
		"ssh -t",
		"ControlMaster=no",
		"-p 2222",
		"-- gce-dev",
		"tmux new-session -t curia-remote",
		"destroy-unattached on",
		"status off",
		"aggressive-resize on",
		"select-window -t @0",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("RemoteAttachCommand missing %q in: %s", want, joined)
		}
	}
}

func TestOpenAndCloseRemoteViewTabIsolatedTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}

	tmpDir := t.TempDir()
	sock := "curia-rview-test"
	sess := "curia-test"
	home := t.TempDir()

	// Create a dummy executable that exits immediately for `sidebar` and sleeps for `remote-view`
	// so the mirror tab stays alive during the test.
	fakeBin := filepath.Join(t.TempDir(), "curia")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nif [ \"$1\" = \"sidebar\" ]; then exit 0; fi\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	tr := &TmuxRunner{
		Socket:  sock,
		Session: sess,
		TmpDir:  tmpDir,
	}
	t.Cleanup(func() {
		_, _ = tr.run(nil, sock, "", "kill-server")
	})

	// Create an isolated local tmux session with a secretary window.
	secWin, _, err := tr.NewWindow(sock, sess, "secretary", "", "sleep 30")
	if err != nil {
		t.Fatalf("create isolated tmux session: %v", err)
	}

	mgr := NewManager(Options{
		Home:     home,
		CuriaBin: fakeBin,
	})
	mgr.Tmux = tr
	cfg := &config.Config{
		Home:        home,
		TmuxSocket:  sock,
		TmuxSession: sess,
		Raw:         map[string]any{},
	}

	w := registry.Worker{
		"name":       "curia-tauri-shell",
		"host":       "gce-dev",
		"host_alias": "gce",
		"window":     "@0",
		"status":     "PROGRESS",
	}
	if err := mgr.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["curia-tauri-shell"] = w
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. OpenRemoteViewTab creates `<name>@<host_alias>` in the local session and persists local_window.
	lw := mgr.OpenRemoteViewTab("curia-tauri-shell", w, cfg, false)
	if lw == "" {
		t.Fatalf("expected non-empty local_window from OpenRemoteViewTab")
	}
	if lw == secWin {
		t.Fatalf("mirror tab must not reuse secretary window")
	}

	// Verify window name is `curia-tauri-shell@gce`.
	out, err := tr.run(nil, sock, "", "list-windows", "-t", "="+sess, "-F", "#{window_id}|#{window_name}")
	if err != nil {
		t.Fatalf("list-windows: %v", err)
	}
	if !strings.Contains(out, lw+"|curia-tauri-shell@gce") {
		t.Fatalf("expected mirror tab %s|curia-tauri-shell@gce in tmux windows:\n%s", lw, out)
	}

	// Verify local_window persisted in registry.json.
	saved, err := mgr.Registry.Lookup("curia-tauri-shell", false)
	if err != nil || saved == nil || saved.String("local_window") != lw {
		t.Fatalf("expected local_window=%q in registry, got %+v (err=%v)", lw, saved, err)
	}

	// 2. Second call reuses the existing live mirror tab idempotently.
	lw2 := mgr.OpenRemoteViewTab("curia-tauri-shell", saved, cfg, false)
	if lw2 != lw {
		t.Fatalf("expected OpenRemoteViewTab to reuse %q, got %q", lw, lw2)
	}

	// 3. CloseRemoteViewTab closes ONLY the mirror tab and leaves the secretary window alive!
	mgr.CloseRemoteViewTab(saved, cfg)
	time.Sleep(100 * time.Millisecond)
	alive := tr.AliveWindows(sock, sess)
	if alive[lw] {
		t.Fatalf("expected mirror tab %s to be closed, still alive: %+v", lw, alive)
	}
	if !alive[secWin] {
		t.Fatalf("secretary window %s must remain alive after CloseRemoteViewTab", secWin)
	}
}

func TestWorkerSidebarEnabledDefaultAndOverrides(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.Config
		want bool
	}{
		{name: "nil config defaults true", cfg: nil, want: true},
		{name: "nil raw defaults true", cfg: &config.Config{}, want: true},
		{name: "omitted key defaults true", cfg: &config.Config{Raw: map[string]any{"dashboard": true}}, want: true},
		{name: "bool true", cfg: &config.Config{Raw: map[string]any{"worker_sidebar": true}}, want: true},
		{name: "bool false", cfg: &config.Config{Raw: map[string]any{"worker_sidebar": false}}, want: false},
		{name: "string on", cfg: &config.Config{Raw: map[string]any{"worker_sidebar": "on"}}, want: true},
		{name: "string off", cfg: &config.Config{Raw: map[string]any{"worker_sidebar": "off"}}, want: false},
		{name: "string false", cfg: &config.Config{Raw: map[string]any{"worker_sidebar": "false"}}, want: false},
		{name: "number 0", cfg: &config.Config{Raw: map[string]any{"worker_sidebar": float64(0)}}, want: false},
		{name: "number 1", cfg: &config.Config{Raw: map[string]any{"worker_sidebar": float64(1)}}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerSidebarEnabled(tc.cfg); got != tc.want {
				t.Fatalf("workerSidebarEnabled(%+v) = %v, want %v", tc.cfg, got, tc.want)
			}
		})
	}
}
