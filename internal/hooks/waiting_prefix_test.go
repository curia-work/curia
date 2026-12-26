package hooks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/registry"
)

func TestBackAtWorkWaitingPrefixIdempotent(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"zh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(home)
	workerDir := filepath.Join(home, "workers", "w-wait")
	if err := os.MkdirAll(workerDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Simulate repeated WAITING -> BackAtWork cycles.
	if err := eng.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["w-wait"] = registry.Worker{
			"status":       "WAITING",
			"last_summary": "等待 CI 跑完",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(workerDir, AfterReportFile), []byte("idle"), 0o600); err != nil {
			t.Fatal(err)
		}
		eng.BackAtWork("w-wait", true)
		reg, err := eng.Registry.Read()
		if err != nil {
			t.Fatal(err)
		}
		got := reg.Workers["w-wait"].String("last_summary")
		want := "等待结束，继续处理：等待 CI 跑完"
		if got != want {
			t.Fatalf("cycle %d: last_summary = %q, want %q", i, got, want)
		}
		// Put worker back in WAITING keeping the same summary (as happens when a turn resumes then waits again).
		if err := eng.Registry.Update(func(r *registry.Registry) error {
			r.Workers["w-wait"]["status"] = "WAITING"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Also verify already-duplicated prefixes collapse to a single prefix (self-healing) and English works too.
	if got := formatWaitingResumedSummary("等待结束，继续处理：等待结束，继续处理：等待结束，继续处理：任务 A", true); got != "等待结束，继续处理：任务 A" {
		t.Fatalf("zh collapse = %q", got)
	}
	if got := formatWaitingResumedSummary("resumed after waiting: resumed after waiting: waiting CI", false); got != "resumed after waiting: waiting CI" {
		t.Fatalf("en collapse = %q", got)
	}
	if got := formatWaitingResumedSummary("等待结束，继续处理", true); got != "等待结束，继续处理" {
		t.Fatalf("zh bare = %q", got)
	}
}

func TestInstallScriptAtomicChmodAndSymlink(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	installSh := filepath.Join(repoRoot, "install.sh")
	if _, err := os.Stat(installSh); err != nil {
		t.Skipf("install.sh not found at %s", installSh)
	}

	distDir := t.TempDir()
	binDir := t.TempDir()
	fakeBin := filepath.Join(distDir, "curia")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\necho ok:$0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("/bin/sh", installSh, "--no-build")
	cmd.Env = append(os.Environ(),
		"DIST_DIR="+distDir,
		"CURIA_INSTALL_DIR="+binDir,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh --no-build failed: %v\n%s", err, string(out))
	}

	installedBin := filepath.Join(binDir, "curia")
	st, err := os.Stat(installedBin)
	if err != nil {
		t.Fatalf("stat installed curia: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o755 {
		t.Fatalf("installed curia perm = %#o, want 0755", perm)
	}

	statusLink := filepath.Join(binDir, "curia-agy-statusline")
	if target, err := os.Readlink(statusLink); err != nil || target != "curia" {
		t.Fatalf("curia-agy-statusline symlink = %q (err=%v), want curia", target, err)
	}
	// Execute via the symlink to confirm no EACCES / exit 126.
	runOut, err := exec.Command(statusLink).CombinedOutput()
	if err != nil || !strings.Contains(string(runOut), "ok:") {
		t.Fatalf("executing curia-agy-statusline failed: err=%v out=%q", err, string(runOut))
	}
	// Verify no leftover temp install files remain in binDir.
	entries, err := os.ReadDir(binDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".curia") {
			t.Fatalf("leftover temp file in binDir: %s", e.Name())
		}
	}
}
