package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// makeZeroPythonEnv builds an isolated environment where `python` and `python3` in PATH
// always fail with exit 127 and TMUX is isolated.
func makeZeroPythonEnv(t *testing.T, home string) []string {
	t.Helper()
	shimDir := t.TempDir()
	for _, name := range []string{"python", "python3"} {
		p := filepath.Join(shimDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho 'PYTHON_FORBIDDEN' >&2\nexit 127\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tmuxTmp := t.TempDir()

	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "CURIA_") || strings.HasPrefix(k, "ANTIGRAVITY_") || strings.HasPrefix(k, "CLAUDE_CODE_") {
			continue
		}
		switch k {
		case "PATH", "TMUX", "TMUX_PANE", "TMUX_TMPDIR":
			continue
		default:
			env = append(env, kv)
		}
	}
	env = append(env,
		"PATH="+shimDir+":"+os.Getenv("PATH"),
		"TMUX_TMPDIR="+tmuxTmp,
		"CURIA_HOME="+home,
		"NO_COLOR=1",
	)
	return env
}

func runCuriaZeroPy(t *testing.T, bin string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	s := string(out)
	if strings.Contains(s, "PYTHON_FORBIDDEN") || strings.Contains(s, "PY_FALLBACK_BOMB") {
		t.Fatalf("command %v invoked forbidden Python runtime!\noutput: %s", args, s)
	}
	return s, err
}

func TestPR07ActiveCommandsZeroPython(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	env := makeZeroPythonEnv(t, home)

	// 1. init / setup / install + doctor
	out, err := runCuriaZeroPy(t, bin, env, "init", "--non-interactive", "--json")
	if err != nil {
		t.Fatalf("init failed: %v\n%s", err, out)
	}
	var initRes map[string]any
	if err := json.Unmarshal([]byte(out), &initRes); err != nil || initRes["ok"] != true {
		t.Fatalf("invalid init JSON: %v\n%s", err, out)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "setup", "--skip-trust"); err != nil {
		t.Fatalf("setup failed: %v\n%s", err, out)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "install", "--skip-trust"); err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}
	out, err = runCuriaZeroPy(t, bin, env, "doctor", "--json")
	if err != nil {
		t.Fatalf("doctor failed: %v\n%s", err, out)
	}
	var docRes map[string]any
	if err := json.Unmarshal([]byte(out), &docRes); err != nil || docRes["ok"] != true || docRes["ready"] != true {
		t.Fatalf("unexpected doctor JSON: %v\n%s", err, out)
	}

	// 2. config path / set / get / show / unset / validate (#141 A rejects direct)
	if out, err = runCuriaZeroPy(t, bin, env, "config", "path"); err != nil || !strings.HasSuffix(strings.TrimSpace(out), "config.json") {
		t.Fatalf("config path: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "config", "set", "language", "en"); err != nil {
		t.Fatalf("config set language: %v\n%s", err, out)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "config", "get", "language"); err != nil || strings.TrimSpace(out) != "en" {
		t.Fatalf("config get language: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "config", "set", "secretary_agent", "direct"); err == nil || !strings.Contains(out, "retired") {
		t.Fatalf("expected config set secretary_agent=direct rejected, got out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "config", "validate"); err != nil || !strings.Contains(out, "valid") {
		t.Fatalf("config validate: out=%q err=%v", out, err)
	}

	// 3. dnd on / off
	if out, err = runCuriaZeroPy(t, bin, env, "dnd", "on"); err != nil || !strings.Contains(out, "on") {
		t.Fatalf("dnd on: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "dnd", "off"); err != nil || !strings.Contains(out, "off") {
		t.Fatalf("dnd off: out=%q err=%v", out, err)
	}

	// 4. remind add / list / move / cron / cancel
	if out, err = runCuriaZeroPy(t, bin, env, "remind", "30m", "secretary", "Check", "PR"); err != nil || !strings.Contains(out, "r1") {
		t.Fatalf("remind add: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "remind", "--list", "--json"); err != nil || !strings.Contains(out, "Check PR") {
		t.Fatalf("remind list: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "remind", "--move", "r1", "2h"); err != nil || !strings.Contains(out, "moved r1") {
		t.Fatalf("remind move: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "remind", "auto", "secretary", "Daily", "standup", "--cron", "0 9 * * *"); err != nil || !strings.Contains(out, "r2") {
		t.Fatalf("remind cron: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "remind", "--cancel", "r1"); err != nil || !strings.Contains(out, "cancelled r1") {
		t.Fatalf("remind cancel: out=%q err=%v", out, err)
	}

	// 5. stale, review --print, watchdog, dashboard, sidebar
	if out, err = runCuriaZeroPy(t, bin, env, "stale"); err != nil || !strings.Contains(out, "Nothing looks out of date") {
		t.Fatalf("stale: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "review", "--print"); err != nil || !strings.Contains(out, home) {
		t.Fatalf("review --print: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "watchdog"); err != nil || !strings.Contains(out, "checker:") {
		t.Fatalf("watchdog: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "watchdog", "--once", "--json"); err != nil {
		t.Fatalf("watchdog --once --json: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "dashboard", "show", "status", "--once"); err != nil || !strings.Contains(out, "[Workers]") {
		t.Fatalf("dashboard show status: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "sidebar", "show", "missing-w", "--once"); err != nil || !strings.Contains(out, "not found") {
		t.Fatalf("sidebar show: out=%q err=%v", out, err)
	}

	// 6. silent (guarded outside secretary, armed inside agy secretary)
	if out, err = runCuriaZeroPy(t, bin, env, "silent"); err != nil {
		t.Fatalf("silent no-op: out=%q err=%v", out, err)
	}
	secEnv := append(append([]string(nil), env...), "CURIA_SECRETARY=1", "ANTIGRAVITY_CONVERSATION_ID=conv-1")
	if out, err = runCuriaZeroPy(t, bin, secEnv, "silent"); err != nil {
		t.Fatalf("silent armed: out=%q err=%v", out, err)
	}
	if _, err := os.Stat(filepath.Join(home, "agy-silent-turn.json")); err != nil {
		t.Fatalf("expected agy-silent-turn.json created: %v", err)
	}

	// 7. queue / notice / show / watch --once (confirm 100% pure Go zero fallback)
	if out, err = runCuriaZeroPy(t, bin, env, "queue", "add", "Zero python queue item"); err != nil || strings.TrimSpace(out) != "#1" {
		t.Fatalf("queue add: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "notice", "add", "Zero python notice item"); err != nil || strings.TrimSpace(out) != "#2" {
		t.Fatalf("notice add: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "show", "1"); err != nil || !strings.Contains(out, "Zero python queue item") {
		t.Fatalf("show 1: out=%q err=%v", out, err)
	}
	if _, err = runCuriaZeroPy(t, bin, env, "config", "set", "secretary_agent", "agy"); err != nil {
		t.Fatalf("config set agy: %v", err)
	}
	// watch --once --timeout 0 exits 1 on empty queue without touching Python.
	if _, err = runCuriaZeroPy(t, bin, env, "watch", "--once", "--timeout", "0"); err == nil {
		t.Fatalf("expected watch --once --timeout 0 to exit 1 when no events")
	}

	// 8. start leading flag & #141 A direct rejection
	if out, err = runCuriaZeroPy(t, bin, env, "start", "--secretary-agent", "direct"); err == nil || !strings.Contains(out, "retired") {
		t.Fatalf("expected start --secretary-agent direct rejected, got out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "--new", "--help"); err != nil || !strings.Contains(out, "usage: curia start") {
		t.Fatalf("expected leading --new --help to route to start, got out=%q err=%v", out, err)
	}
}

func TestPluginCLIManagementAndExecutionZeroPython(t *testing.T) {
	bin := buildTestBinary(t)
	home := t.TempDir()
	env := makeZeroPythonEnv(t, home)

	// Build a pure POSIX /bin/sh curia.plugin.stdio.v1 external plugin in a source dir.
	srcDir := filepath.Join(t.TempDir(), "echoplug")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pluginScript := `#!/bin/sh
if [ "$1" = "--curia-plugin-stdio=v1" ]; then
  IFS= read -r line
  case "$line" in
    *'"plugin.describe"'*)
      printf '{"v":1,"id":"1","ok":true,"result":{"protocol":"curia.plugin.stdio.v1","name":"echoplug","version":"0.1.0","description":"POSIX echo plugin","hooks":[],"commands":[{"name":"say","description":"echo words","cli_mode":"rpc"}],"permissions":["alerts.raise"]}}\n'
      ;;
    *'"command.exec"'*)
      printf '{"v":1,"id":"1","ok":true,"result":{"exit_code":0,"stdout":"HELLO_FROM_SH_PLUGIN\\n","stderr":""}}\n'
      ;;
    *)
      printf '{"v":1,"id":"1","ok":false,"error":{"code":"method_not_found","message":"unknown"}}\n'
      ;;
  esac
  exit 0
fi
exit 1
`
	if err := os.WriteFile(filepath.Join(srcDir, "plugin"), []byte(pluginScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Install local plugin directory.
	out, err := runCuriaZeroPy(t, bin, env, "plugin", "install", srcDir)
	if err != nil || !strings.Contains(out, "installed plugin echoplug") {
		t.Fatalf("plugin install: out=%q err=%v", out, err)
	}

	// 2. List & doctor & info.
	out, err = runCuriaZeroPy(t, bin, env, "plugin", "list", "--json")
	if err != nil || !strings.Contains(out, `"echoplug"`) {
		t.Fatalf("plugin list --json: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "plugin", "doctor"); err != nil || !strings.Contains(out, "plugins ok") {
		t.Fatalf("plugin doctor: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "plugin", "info", "echoplug"); err != nil || !strings.Contains(out, "POSIX echo plugin") {
		t.Fatalf("plugin info: out=%q err=%v", out, err)
	}

	// 3. Grant & revoke permissions.
	if out, err = runCuriaZeroPy(t, bin, env, "plugin", "grant", "echoplug", "alerts.raise"); err != nil || !strings.Contains(out, "alerts.raise") {
		t.Fatalf("plugin grant: out=%q err=%v", out, err)
	}
	if out, err = runCuriaZeroPy(t, bin, env, "plugin", "revoke", "echoplug", "alerts.raise"); err != nil {
		t.Fatalf("plugin revoke: out=%q err=%v", out, err)
	}

	// 4. Execute custom plugin command via stdio RPC!
	out, err = runCuriaZeroPy(t, bin, env, "plugin", "echoplug", "say", "hi")
	if err != nil || strings.TrimSpace(out) != "HELLO_FROM_SH_PLUGIN" {
		t.Fatalf("plugin exec: out=%q err=%v", out, err)
	}

	// 5. Remove plugin.
	if out, err = runCuriaZeroPy(t, bin, env, "plugin", "remove", "echoplug"); err != nil || !strings.Contains(out, "removed plugin echoplug") {
		t.Fatalf("plugin remove: out=%q err=%v", out, err)
	}
}

func TestPluginInstallSecurityRejectsInjectionsAndSymlinkEscape(t *testing.T) {
	// 1. Source/protocol whitelist & subpath lexical checks.
	rejectedSources := []struct {
		src  string
		name string
	}{
		{"--upload-pack=sh -c id", ""},
		{"-oProxyCommand=evil", ""},
		{"ext::sh -c id", ""},
		{"EXT::sh -c id", ""},
		{"file:///etc/passwd", ""},
		{"fd::0", ""},
		{"http://example.com/owner/repo.git", ""},
		{"git://example.com/owner/repo.git", ""},
		{"https://example.com/owner/repo.git\nevil", ""},
		{"https://-badhost/owner/repo.git", ""},
		{"git@github.com:owner/../../etc/passwd", ""},
		{"curia-work/curia-plugins/../escape", ""},
		{"curia-work/curia-plugins/a//b", ""},
		{"curia-work/curia-plugins/-flag", ""},
		{"curia-work/curia-plugins/sub/..", ""},
		{"https://github.com/org/repo.git", "../escape"},
		{"https://github.com/org/repo.git", ".hidden"},
	}
	for _, tc := range rejectedSources {
		if spec, err := parsePluginInstallSource(tc.src, tc.name); err == nil {
			t.Fatalf("expected parsePluginInstallSource(%q, %q) to fail, got %+v", tc.src, tc.name, spec)
		}
	}

	acceptedSources := []struct {
		src      string
		wantRepo string
		wantSub  string
		wantName string
	}{
		{"https://github.com/curia-work/demo-plug.git", "https://github.com/curia-work/demo-plug.git", "", "demo-plug"},
		{"ssh://git@github.com/curia-work/demo-plug.git", "ssh://git@github.com/curia-work/demo-plug.git", "", "demo-plug"},
		{"git@github.com:curia-work/demo-plug.git", "git@github.com:curia-work/demo-plug.git", "", "demo-plug"},
		{"curia-work/demo-plug", "https://github.com/curia-work/demo-plug.git", "", "demo-plug"},
		{"curia-work/curia-plugins/cal", curiaPluginsRepoURL, "cal", "cal"},
	}
	for _, tc := range acceptedSources {
		spec, err := parsePluginInstallSource(tc.src, "")
		if err != nil {
			t.Fatalf("parsePluginInstallSource(%q) unexpected error: %v", tc.src, err)
		}
		if spec.RepoURL != tc.wantRepo || spec.SubPath != tc.wantSub || spec.PluginName != tc.wantName {
			t.Fatalf("parsePluginInstallSource(%q) = %+v, want repo=%q sub=%q name=%q", tc.src, spec, tc.wantRepo, tc.wantSub, tc.wantName)
		}
	}

	// 2. os.OpenRoot + Lstat rejects symlink escape inside plugin directory & symlink subpath.
	secretDir := t.TempDir()
	secretFile := filepath.Join(secretDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("TOP_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	evilRepo := t.TempDir()
	evilSub := filepath.Join(evilRepo, "badplug")
	if err := os.MkdirAll(evilSub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretFile, filepath.Join(evilSub, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "out")
	if err := copyPluginDirFromRoot(evilRepo, "badplug", dst); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink inside plugin rejected, got err=%v", err)
	}

	// Symlink subpath pointing outside root must also be rejected!
	if err := os.Symlink(secretDir, filepath.Join(evilRepo, "symplug")); err != nil {
		t.Fatal(err)
	}
	if err := copyPluginDirFromRoot(evilRepo, "symplug", filepath.Join(t.TempDir(), "out2")); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink subpath rejected, got err=%v", err)
	}

	// 3. Valid plugin install enforces 0700 dirs, 0700 executable, 0600 data files, and rejects CLI injections.
	bin := buildTestBinary(t)
	home := t.TempDir()
	env := makeZeroPythonEnv(t, home)

	for _, bad := range [][]string{
		{"plugin", "install", "--", "--upload-pack=sh -c id"},
		{"plugin", "install", "file:///etc/passwd"},
		{"plugin", "install", "ext::sh -c id"},
		{"plugin", "install", "curia-work/curia-plugins/../escape"},
	} {
		out, err := runCuriaZeroPy(t, bin, env, bad...)
		if err == nil {
			t.Fatalf("expected %v to fail, got exit 0: %s", bad, out)
		}
	}

	goodDir := filepath.Join(t.TempDir(), "permplug")
	if err := os.MkdirAll(goodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nIFS= read -r line\nprintf '{\"v\":1,\"id\":\"1\",\"ok\":true,\"result\":{\"protocol\":\"curia.plugin.stdio.v1\",\"name\":\"permplug\",\"version\":\"1.0.0\",\"hooks\":[],\"commands\":[],\"permissions\":[]}}\\n'\n"
	if err := os.WriteFile(filepath.Join(goodDir, "plugin"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goodDir, "README.md"), []byte("docs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCuriaZeroPy(t, bin, env, "plugin", "install", goodDir); err != nil {
		t.Fatalf("plugin install goodDir failed: %v\n%s", err, out)
	}

	checkPerm := func(p string, want os.FileMode) {
		t.Helper()
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if got := st.Mode().Perm(); got != want {
			t.Fatalf("%s perm=%#o, want %#o", p, got, want)
		}
	}
	checkPerm(filepath.Join(home, "plugins"), 0o700)
	checkPerm(filepath.Join(home, "plugins", "permplug"), 0o700)
	checkPerm(filepath.Join(home, "plugins", "permplug", "plugin"), 0o700)
	checkPerm(filepath.Join(home, "plugins", "permplug", "README.md"), 0o600)
}
