package secretary

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/registry"
)

func TestArrangeAllWorkerSidebarsNeverCorruptsSecretaryOnRemoteWindowIDCollision(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}

	tmpDir, err := os.MkdirTemp("", "ct-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	t.Setenv("TMUX_TMPDIR", tmpDir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	sock := "curia-sb-iso-test"
	sess := "curia-test"
	home := t.TempDir()

	// Dummy curia binary that keeps dashboard/sidebar panes alive cleanly.
	fakeBin := filepath.Join(t.TempDir(), "curia")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Config enables both dashboard and worker_sidebar on our isolated tmux socket/session.
	cfgJSON := `{"tmux_socket":"` + sock + `","tmux_session":"` + sess + `","dashboard":true,"worker_sidebar":true}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	ctrl := NewController(home)
	ctrl.SelfBin = fakeBin
	t.Cleanup(func() {
		_, _ = ctrl.Tmux.Run("kill-server")
	})

	// 1. Create secretary window (wide enough for 4 dashboard panes) and arrange dashboard.
	secOut, err := ctrl.Tmux.Run("new-session", "-d", "-s", sess, "-n", "secretary", "-x", "160", "-y", "40", "-P", "-F", "#{window_id}|#{pane_id}", "sleep 30")
	if err != nil {
		t.Fatalf("new-session: %v (%s)", err, secOut)
	}
	secParts := strings.Split(strings.TrimSpace(secOut), "|")
	if len(secParts) != 2 {
		t.Fatalf("unexpected new-session output: %q", secOut)
	}
	secWin, secPane := secParts[0], secParts[1]
	_, _ = ctrl.Tmux.Run("set-option", "-p", "-t", secPane, "@curia-role", "secretary")

	if err := ctrl.ArrangeDashboard(sess); err != nil {
		t.Fatalf("ArrangeDashboard: %v", err)
	}

	assertSecretaryDashboardIntact := func(stage string) {
		t.Helper()
		panes := ctrl.Tmux.WindowPanes(secWin)
		roles := map[string]int{}
		for _, p := range panes {
			roles[p.Role]++
		}
		if roles["secretary"] != 1 {
			t.Fatalf("[%s] expected 1 secretary pane in %s, got roles=%v panes=%+v", stage, secWin, roles, panes)
		}
		if roles[WorkerSidebarRole] != 0 {
			t.Fatalf("[%s] worker-sidebar leaked into secretary window %s! roles=%v panes=%+v", stage, secWin, roles, panes)
		}
		for _, dp := range DashPanes {
			if roles[dp] != 1 {
				t.Fatalf("[%s] missing dashboard pane %q in secretary window %s! roles=%v panes=%+v", stage, dp, secWin, roles, panes)
			}
		}
	}
	assertSecretaryDashboardIntact("initial")

	// 2. Register a remote worker whose REMOTE `window` collides with local secretary's `secWin` (e.g. "@0"),
	// and `local_window` is empty. ArrangeAllWorkerSidebars AND direct ArrangeWorkerSidebar(secWin, ...) MUST NOT touch secretary!
	regStore := registry.New(home)
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["curia-tauri-shell"] = registry.Worker{
			"name":       "curia-tauri-shell",
			"host":       "gce-dev",
			"host_alias": "gce",
			"window":     secWin, // intentional collision with local secretary window ID!
			"status":     "STARTING",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ctrl.ArrangeAllWorkerSidebars()
	_ = ctrl.ArrangeWorkerSidebar(secWin, "curia-tauri-shell", "")
	assertSecretaryDashboardIntact("remote-collision-no-local-window")

	// 3. Open a local mirror tab for the remote worker, record `local_window`, and call ArrangeAllWorkerSidebars.
	mirrorOut, err := ctrl.Tmux.Run("new-window", "-d", "-t", "="+sess+":", "-n", "curia-tauri-shell@gce", "-P", "-F", "#{window_id}", "sleep 30")
	if err != nil {
		t.Fatalf("new-window mirror: %v (%s)", err, mirrorOut)
	}
	mirrorWin := strings.TrimSpace(mirrorOut)
	if err := regStore.Update(func(reg *registry.Registry) error {
		reg.Workers["curia-tauri-shell"]["local_window"] = mirrorWin
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ctrl.ArrangeAllWorkerSidebars()

	// Secretary must STILL have all 4 dashboard panes intact, and mirrorWin must have its own worker-sidebar!
	assertSecretaryDashboardIntact("after-mirror-tab-sidebar")

	mirrorPanes := ctrl.Tmux.WindowPanes(mirrorWin)
	mirrorRoles := map[string]int{}
	for _, p := range mirrorPanes {
		mirrorRoles[p.Role]++
	}
	if mirrorRoles[WorkerMainRole] != 1 || mirrorRoles[WorkerSidebarRole] != 1 {
		t.Fatalf("expected mirror window %s to have 1 worker + 1 worker-sidebar pane, got roles=%v panes=%+v", mirrorWin, mirrorRoles, mirrorPanes)
	}
}
