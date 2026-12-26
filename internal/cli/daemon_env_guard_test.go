package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/curia-work/curia/internal/daemon"
	"github.com/curia-work/curia/internal/worker"
)

func TestSanitizeDaemonEnvStripsAllWorkerVars(t *testing.T) {
	in := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/home/dev",
		"USER=dev",
		"TMUX_TMPDIR=/tmp/t1",
		"CURIA_HOME=/old/home",
		"CURIA_WORKER=w-alpha",
		"CURIA_TASK_ID=task-42",
		"CURIA_SUBAGENT=1",
		"CURIA_BRIDGE_SOCK=/tmp/agent.sock",
		"CURIA_BRIDGE_TOKEN=super-secret-token",
		"CURIA_RC=1",
		"CURIA_MODEL=gemini",
		"CURIA_SECRETARY=1",
		"CURIA_SECRETARY_AGENT=agy",
		"CURIA_WORKER_EXTRA=dropme",
		"AGENTSEC_WORKER=w-alpha",
		"AGENTSEC_TASK_ID=legacy-42",
		"AGENTSEC_SUBAGENT=1",
		"AGENTSEC_BRIDGE_SOCK=/tmp/legacy.sock",
		"AGENTSEC_BRIDGE_TOKEN=legacy-tok",
		"AGENTSEC_WORKER_EXTRA=dropme",
		"CLAUDE_CODE_SESSION_ID=claude-sess-1",
		"ANTIGRAVITY_CONVERSATION_ID=conv-1",
		"ANTIGRAVITY_ROOT_CONVERSATION_ID=conv-root",
	}

	got := sanitizeDaemonEnv(in, "/new/curia-home")
	gotMap := map[string]string{}
	homeCount := 0
	for _, kv := range got {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		if k == "CURIA_HOME" {
			homeCount++
		}
		gotMap[k] = v
	}

	if homeCount != 1 || gotMap["CURIA_HOME"] != "/new/curia-home" {
		t.Fatalf("expected single CURIA_HOME=/new/curia-home, got count=%d val=%q", homeCount, gotMap["CURIA_HOME"])
	}
	for _, keep := range []string{"PATH", "HOME", "USER", "TMUX_TMPDIR"} {
		if gotMap[keep] == "" {
			t.Fatalf("expected %s preserved", keep)
		}
	}
	for _, stripped := range []string{
		"CURIA_WORKER",
		"CURIA_TASK_ID",
		"CURIA_SUBAGENT",
		"CURIA_BRIDGE_SOCK",
		"CURIA_BRIDGE_TOKEN",
		"CURIA_RC",
		"CURIA_MODEL",
		"CURIA_SECRETARY",
		"CURIA_SECRETARY_AGENT",
		"CURIA_WORKER_EXTRA",
		"AGENTSEC_WORKER",
		"AGENTSEC_TASK_ID",
		"AGENTSEC_SUBAGENT",
		"AGENTSEC_BRIDGE_SOCK",
		"AGENTSEC_BRIDGE_TOKEN",
		"AGENTSEC_WORKER_EXTRA",
		"CLAUDE_CODE_SESSION_ID",
		"ANTIGRAVITY_CONVERSATION_ID",
		"ANTIGRAVITY_ROOT_CONVERSATION_ID",
	} {
		if _, exists := gotMap[stripped]; exists {
			t.Fatalf("expected %s to be stripped, but still present: %q", stripped, gotMap[stripped])
		}
	}
}

func TestDaemonStartAndRestartFromWorkerStripsEnvAndAvoidsLeftovers(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	workerWorkDir := filepath.Join(home, "work", "w-daemon-owner")
	if err := os.MkdirAll(workerWorkDir, 0o755); err != nil {
		t.Fatal(err)
	}

	env := append(makeZeroPythonEnv(t, home),
		"CURIA_WORKER=w-daemon-owner",
		"CURIA_TASK_ID=task-999",
		"CURIA_SUBAGENT=1",
		"CURIA_BRIDGE_SOCK=/tmp/fake-bridge.sock",
		"CURIA_BRIDGE_TOKEN=fake-bridge-token",
		"AGENTSEC_WORKER=w-daemon-owner",
		"CLAUDE_CODE_SESSION_ID=claude-sess-999",
	)

	stopDaemon := func() {
		cmd := exec.Command(bin, "daemon", "stop", "--home", home)
		cmd.Env = env
		_ = cmd.Run()
	}
	t.Cleanup(stopDaemon)

	runFromWorkerDir := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = workerWorkDir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("curia %v failed: %v\n%s", args, err, string(out))
		}
		if strings.Contains(string(out), "PYTHON_FORBIDDEN") {
			t.Fatalf("curia %v invoked python!\n%s", args, string(out))
		}
		return string(out)
	}

	verifyDaemonClean := func(phase string) {
		t.Helper()
		info, err := daemon.ReadDaemonInfo(home)
		if err != nil || info.PID <= 0 {
			t.Fatalf("%s: ReadDaemonInfo failed: info=%+v err=%v", phase, info, err)
		}
		if runtime.GOOS == "linux" {
			rawEnv, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", info.PID))
			if err != nil {
				t.Fatalf("%s: read /proc/%d/environ: %v", phase, info.PID, err)
			}
			envMap := map[string]string{}
			for _, kv := range strings.Split(string(rawEnv), "\x00") {
				if k, v, ok := strings.Cut(kv, "="); ok {
					envMap[k] = v
				}
			}
			for _, forbidden := range []string{
				"CURIA_WORKER",
				"CURIA_TASK_ID",
				"CURIA_SUBAGENT",
				"CURIA_BRIDGE_SOCK",
				"CURIA_BRIDGE_TOKEN",
				"AGENTSEC_WORKER",
				"CLAUDE_CODE_SESSION_ID",
			} {
				if val, exists := envMap[forbidden]; exists {
					t.Fatalf("%s: daemon pid=%d leaked worker env %s=%q", phase, info.PID, forbidden, val)
				}
			}
			if envMap["CURIA_HOME"] != home {
				t.Fatalf("%s: daemon CURIA_HOME=%q, want %q", phase, envMap["CURIA_HOME"], home)
			}
			cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", info.PID))
			if err == nil && strings.HasPrefix(cwd, workerWorkDir) {
				t.Fatalf("%s: daemon cwd=%q stayed inside worker dir %q", phase, cwd, workerWorkDir)
			}
		}

		// Verify worker.Manager.WorkerLeftovers NEVER classifies the running daemon as a leftover of w-daemon-owner!
		mgr := worker.NewManager(worker.Options{Home: home})
		found := mgr.WorkerLeftovers("w-daemon-owner", nil, true)
		for _, lo := range found {
			if lo.PID == info.PID {
				t.Fatalf("%s: daemon pid=%d was misclassified as leftover of w-daemon-owner: %+v", phase, info.PID, lo)
			}
		}
	}

	// 1. `curia daemon start` invoked from worker dir + worker env
	runFromWorkerDir("daemon", "start", "--home", home, "--port", "0", "--no-uds")
	verifyDaemonClean("start")

	// 2. `curia daemon restart` invoked from worker dir + worker env
	runFromWorkerDir("daemon", "restart", "--home", home, "--port", "0", "--no-uds")
	verifyDaemonClean("restart")
}
