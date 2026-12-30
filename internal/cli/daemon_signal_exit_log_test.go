package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/daemon"
)

func TestDaemonRunLogsSignalExitToDaemonLog(t *testing.T) {
	binDir := t.TempDir()
	curiaBin := filepath.Join(binDir, "curia")
	if out, err := exec.Command("go", "build", "-o", curiaBin, "../../cmd/curia").CombinedOutput(); err != nil {
		t.Fatalf("build curia: %v\n%s", err, string(out))
	}

	cases := []struct {
		name     string
		sig      syscall.Signal
		wantName string
	}{
		{name: "SIGTERM", sig: syscall.SIGTERM, wantName: "SIGTERM"},
		{name: "SIGINT", sig: syscall.SIGINT, wantName: "SIGINT"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			cmd := exec.Command(curiaBin, "daemon", "run", "--home", home, "--port", "0", "--no-uds")
			cmd.Env = append(os.Environ(), "CURIA_HOME="+home)
			if err := cmd.Start(); err != nil {
				t.Fatalf("start daemon run: %v", err)
			}
			pid := cmd.Process.Pid
			t.Cleanup(func() {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
			})

			// Wait until daemon is healthy.
			deadline := time.Now().Add(8 * time.Second)
			ready := false
			for time.Now().Before(deadline) {
				if info, err := daemon.ReadDaemonInfo(home); err == nil && info.PID == pid && checkDaemonHealth(info.URL) {
					ready = true
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if !ready {
				t.Fatalf("daemon did not become healthy in time")
			}

			if err := syscall.Kill(pid, tc.sig); err != nil {
				t.Fatalf("send %s: %v", tc.wantName, err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("daemon exited with error after %s: %v", tc.wantName, err)
			}

			raw, err := os.ReadFile(filepath.Join(home, "daemon.log"))
			if err != nil {
				t.Fatalf("read daemon.log: %v", err)
			}
			content := string(raw)
			if !strings.Contains(content, tc.wantName) {
				t.Fatalf("expected daemon.log to contain signal %s, got:\n%s", tc.wantName, content)
			}
			if !strings.Contains(content, fmt.Sprintf("pid=%d", pid)) {
				t.Fatalf("expected daemon.log to contain pid=%d, got:\n%s", pid, content)
			}
			// Verify RFC3339 timestamp prefix on the exit log line.
			foundTS := false
			for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
				if !strings.Contains(line, tc.wantName) {
					continue
				}
				fields := strings.Fields(line)
				if len(fields) > 0 {
					if _, perr := time.Parse(time.RFC3339, fields[0]); perr == nil {
						foundTS = true
						break
					}
				}
			}
			if !foundTS {
				t.Fatalf("expected RFC3339 timestamp on signal exit log line, got:\n%s", content)
			}
		})
	}

	t.Run("DetachedStartStopSingleLogEntry", func(t *testing.T) {
		home := t.TempDir()
		startCmd := exec.Command(curiaBin, "daemon", "start", "--home", home, "--port", "0", "--no-uds")
		startCmd.Env = append(os.Environ(), "CURIA_HOME="+home)
		if out, err := startCmd.CombinedOutput(); err != nil {
			t.Fatalf("daemon start failed: %v\n%s", err, string(out))
		}
		stopCmd := exec.Command(curiaBin, "daemon", "stop", "--home", home)
		stopCmd.Env = append(os.Environ(), "CURIA_HOME="+home)
		if out, err := stopCmd.CombinedOutput(); err != nil {
			t.Fatalf("daemon stop failed: %v\n%s", err, string(out))
		}

		raw, err := os.ReadFile(filepath.Join(home, "daemon.log"))
		if err != nil {
			t.Fatalf("read daemon.log: %v", err)
		}
		content := string(raw)
		if count := strings.Count(content, "exiting on signal SIGTERM"); count != 1 {
			t.Fatalf("expected exactly 1 SIGTERM exit log line in detached daemon.log, got %d:\n%s", count, content)
		}
	})
}
