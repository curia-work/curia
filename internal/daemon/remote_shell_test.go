package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/ptyhost"
	"github.com/curia-work/curia/internal/remote"
)

func TestResolveRemoteShellTarget(t *testing.T) {
	cfg := &config.Config{
		Raw: map[string]any{
			"hosts": map[string]any{
				"gce": map[string]any{
					"target":        "gce-dev",
					"port":          float64(2222),
					"identity_file": "~/.ssh/id_gce",
					"ssh_options":   []any{"ForwardAgent=yes"},
				},
				"syd": "dev@51.161.160.169",
				"dup1": map[string]any{
					"target":        "dev@10.0.0.9",
					"identity_file": "~/.ssh/dup1",
				},
				"dup2": map[string]any{
					"target":        "dev@10.0.0.9",
					"identity_file": "~/.ssh/dup2",
				},
			},
		},
	}

	t.Run("resolves alias via host_alias", func(t *testing.T) {
		rt, err := resolveRemoteShellTarget("gce-dev", "gce", cfg)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if rt.Target != "gce-dev" || rt.Alias != "gce" || rt.Port != 2222 || rt.IdentityFile != "~/.ssh/id_gce" {
			t.Fatalf("unexpected resolved target: %+v", rt)
		}
		if !reflect.DeepEqual(rt.SSHOptions, []string{"ForwardAgent=yes"}) {
			t.Fatalf("unexpected ssh_options: %+v", rt.SSHOptions)
		}
	})

	t.Run("resolves alias passed directly in host", func(t *testing.T) {
		rt, err := resolveRemoteShellTarget("syd", "", cfg)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if rt.Target != "dev@51.161.160.169" || rt.Alias != "syd" {
			t.Fatalf("unexpected resolved target: %+v", rt)
		}
	})

	t.Run("falls back to host when host_alias was removed from config", func(t *testing.T) {
		rt, err := resolveRemoteShellTarget("dev@203.0.113.5", "deleted-alias", cfg)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if rt.Target != "dev@203.0.113.5" || rt.Alias != "deleted-alias" {
			t.Fatalf("unexpected resolved target: %+v", rt)
		}
	})

	t.Run("inherits config options on unique target match when host_alias omitted", func(t *testing.T) {
		rt, err := resolveRemoteShellTarget("gce-dev", "", cfg)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if rt.Target != "gce-dev" || rt.Port != 2222 || rt.IdentityFile != "~/.ssh/id_gce" {
			t.Fatalf("expected inherited config options, got %+v", rt)
		}
	})

	t.Run("does not guess config options on ambiguous target match", func(t *testing.T) {
		rt, err := resolveRemoteShellTarget("dev@10.0.0.9", "", cfg)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if rt.Target != "dev@10.0.0.9" || rt.IdentityFile != "" {
			t.Fatalf("expected no guessed identity_file on ambiguous match, got %+v", rt)
		}
	})

	t.Run("accepts direct user@host", func(t *testing.T) {
		rt, err := resolveRemoteShellTarget("dev@51.161.160.169", "", nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if rt.Target != "dev@51.161.160.169" || rt.Alias != "" {
			t.Fatalf("unexpected target: %+v", rt)
		}
	})

	t.Run("rejects unsafe targets and control chars", func(t *testing.T) {
		for _, bad := range [][2]string{
			{"-oProxyCommand=evil", ""},
			{"dev@host with space", ""},
			{"dev@host\nid", ""},
			{"dev@51.161.160.169", "bad\nalias"},
			{"", ""},
		} {
			_, err := resolveRemoteShellTarget(bad[0], bad[1], cfg)
			var bre *BadRequestError
			if !errors.As(err, &bre) {
				t.Fatalf("expected BadRequestError for (%q, %q), got %v", bad[0], bad[1], err)
			}
		}
	})
}

func TestBuildRemoteShellCommand(t *testing.T) {
	t.Run("alias with port, identity_file, ssh_options, ssh_config, and remote cwd", func(t *testing.T) {
		rt := resolvedRemoteTarget{
			Alias:        "gce",
			Target:       "gce-dev",
			Port:         2222,
			IdentityFile: "~/.ssh/id_gce",
			SSHOptions:   []string{"ForwardAgent=yes", "-o", "StrictHostKeyChecking=accept-new"},
		}
		argv, err := buildRemoteShellCommand(rt, "/home/dev/curia", "/tmp/test_ssh_config")
		if err != nil {
			t.Fatalf("buildRemoteShellCommand: %v", err)
		}
		want := []string{
			"ssh", "-t",
			"-F", "/tmp/test_ssh_config",
			"-o", "ForwardAgent=yes",
			"-o", "StrictHostKeyChecking=accept-new",
			"-o", "ControlMaster=no",
			"-o", "ServerAliveInterval=15",
			"-o", "ServerAliveCountMax=3",
			"-p", "2222",
			"-i", remote.ExpandTilde("~/.ssh/id_gce", ""),
			"--", "gce-dev",
			`cd -- '/home/dev/curia' 2>/dev/null || cd; exec "${SHELL:-/bin/sh}" -l`,
		}
		if !reflect.DeepEqual(argv, want) {
			t.Fatalf("argv mismatch:\ngot:  %#v\nwant: %#v", argv, want)
		}
	})

	t.Run("direct user@host:port splits explicit port into -p", func(t *testing.T) {
		rt := resolvedRemoteTarget{
			Target: "dev@51.161.160.169:2200",
		}
		argv, err := buildRemoteShellCommand(rt, "/home/dev/scholarpedia-bilingual", "")
		if err != nil {
			t.Fatalf("buildRemoteShellCommand: %v", err)
		}
		want := []string{
			"ssh", "-t",
			"-o", "ControlMaster=no",
			"-o", "ServerAliveInterval=15",
			"-o", "ServerAliveCountMax=3",
			"-p", "2200",
			"--", "dev@51.161.160.169",
			`cd -- '/home/dev/scholarpedia-bilingual' 2>/dev/null || cd; exec "${SHELL:-/bin/sh}" -l`,
		}
		if !reflect.DeepEqual(argv, want) {
			t.Fatalf("argv mismatch:\ngot:  %#v\nwant: %#v", argv, want)
		}
	})

	t.Run("empty cwd or ~ launches direct interactive ssh login shell", func(t *testing.T) {
		rt := resolvedRemoteTarget{Target: "dev@51.161.160.169"}
		for _, cwd := range []string{"", "   ", "~", "$HOME", "${HOME}"} {
			argv, err := buildRemoteShellCommand(rt, cwd, "")
			if err != nil {
				t.Fatalf("cwd=%q err=%v", cwd, err)
			}
			if argv[len(argv)-1] != "dev@51.161.160.169" || argv[len(argv)-2] != "--" {
				t.Fatalf("cwd=%q expected direct login shell without remote cmd, got %#v", cwd, argv)
			}
		}
	})

	t.Run("tilde and $HOME paths expand on remote side without local $HOME leak", func(t *testing.T) {
		rt := resolvedRemoteTarget{Target: "dev@51.161.160.169"}
		argv, err := buildRemoteShellCommand(rt, "~/my repo's/$(id)", "")
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		remoteCmd := argv[len(argv)-1]
		wantCmd := `cd -- "$HOME"/'my repo'\''s/$(id)' 2>/dev/null || cd; exec "${SHELL:-/bin/sh}" -l`
		if remoteCmd != wantCmd {
			t.Fatalf("remoteCmd = %q, want %q", remoteCmd, wantCmd)
		}
		if localHome := ptyhost.ResolveLocalHome(); localHome != "/" && strings.Contains(remoteCmd, localHome) {
			t.Fatalf("remoteCmd must not contain local home %q: %q", localHome, remoteCmd)
		}
	})

	t.Run("rejects control characters in remote cwd", func(t *testing.T) {
		rt := resolvedRemoteTarget{Target: "dev@51.161.160.169"}
		for _, bad := range []string{"/tmp/ok\nid", "/tmp/ok\rid", "/tmp/ok\x00id"} {
			_, err := buildRemoteShellCommand(rt, bad, "")
			var bre *BadRequestError
			if !errors.As(err, &bre) {
				t.Fatalf("expected BadRequestError for cwd %q, got %v", bad, err)
			}
		}
	})
}

func TestBuildRemoteShellInitCommandPOSIXSafety(t *testing.T) {
	fakeHome := t.TempDir()
	trickyDir := filepath.Join(fakeHome, "proj with space & 'quote'")
	if err := os.MkdirAll(trickyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pwnFile := filepath.Join(fakeHome, "should-not-exist")

	runInit := func(remoteCWD string) string {
		t.Helper()
		rcmd, err := buildRemoteShellInitCommand(remoteCWD)
		if err != nil {
			t.Fatalf("buildRemoteShellInitCommand(%q): %v", remoteCWD, err)
		}
		// Replace the interactive shell exec with `pwd` so we can verify the resulting directory safely.
		const suffix = `; exec "${SHELL:-/bin/sh}" -l`
		if !strings.HasSuffix(rcmd, suffix) {
			t.Fatalf("unexpected remote init command suffix: %q", rcmd)
		}
		testCmd := strings.TrimSuffix(rcmd, suffix) + `; pwd`
		cmd := exec.Command("/bin/sh", "-c", testCmd)
		cmd.Env = []string{"HOME=" + fakeHome, "PATH=" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("sh -c %q failed: %v (%s)", testCmd, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	if got := runInit(trickyDir); !sameResolvedPath(got, trickyDir) {
		t.Fatalf("existing tricky dir: got %q, want %q", got, trickyDir)
	}
	if got := runInit("~/proj with space & 'quote'"); !sameResolvedPath(got, trickyDir) {
		t.Fatalf("tilde tricky dir: got %q, want %q", got, trickyDir)
	}
	if got := runInit("/nonexistent/curia/remote/dir"); !sameResolvedPath(got, fakeHome) {
		t.Fatalf("missing remote dir must fall back to HOME %q, got %q", fakeHome, got)
	}

	// Shell injection attempt in remoteCWD must NEVER execute.
	evilCWD := "/nonexistent'; touch '" + pwnFile + "'; $(touch '" + pwnFile + "') #"
	if got := runInit(evilCWD); !sameResolvedPath(got, fakeHome) {
		t.Fatalf("evil cwd must fall back to HOME %q, got %q", fakeHome, got)
	}
	if _, err := os.Stat(pwnFile); err == nil {
		t.Fatalf("command injection occurred: %s was created!", pwnFile)
	}
}

func TestDaemonCreateShellRemoteSSHAndLocalFallback(t *testing.T) {
	// Install a fake POSIX `ssh` in a temp PATH dir so we verify the real `exec.Command("ssh", ...)`
	// invocation and PTY streaming end-to-end without network access or Python.
	fakeBinDir := t.TempDir()
	fakeSSH := filepath.Join(fakeBinDir, "ssh")
	fakeScript := `#!/bin/sh
printf 'FAKE_SSH_START\n'
for arg in "$@"; do
  printf 'ARG=%s\n' "$arg"
done
printf 'FAKE_SSH_END\n'
sleep 5
`
	if err := os.WriteFile(fakeSSH, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	home := t.TempDir()
	projDir := t.TempDir()
	cfgBytes, _ := json.Marshal(map[string]any{
		"hosts": map[string]any{
			"gce": map[string]any{
				"target":        "gce-dev",
				"port":          2222,
				"identity_file": "~/.ssh/id_gce_test",
				"ssh_options":   []string{"ForwardAgent=yes"},
			},
			"syd": "dev@51.161.160.169",
		},
	})
	if err := os.WriteFile(filepath.Join(home, "config.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	d := startTestDaemon(t, Options{Home: home})

	readShellOutput := func(shellID string) string {
		t.Helper()
		ws := dialTestWS(t, d.URL(), "/ws/shell/"+shellID+"?token="+url.QueryEscape(d.Token), nil)
		defer ws.Close()
		ready := ws.recvJSON(t, 3*time.Second)
		if ready["type"] != "ready" {
			t.Fatalf("expected ready, got %+v", ready)
		}
		var buf bytes.Buffer
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) && !bytes.Contains(buf.Bytes(), []byte("FAKE_SSH_END")) {
			op, p, err := ws.recvFrame(2 * time.Second)
			if err != nil {
				t.Fatalf("ws shell recv: %v", err)
			}
			if op == OpBinary {
				buf.Write(p)
			}
		}
		return buf.String()
	}

	// 1. Direct user@host remote worker with non-local remote working directory.
	resp, raw := doHTTP(t, "POST", d.URL()+"/api/shells", d.Token, map[string]any{
		"host": "dev@51.161.160.169",
		"cwd":  "/home/dev/scholarpedia-bilingual",
		"cols": 100,
		"rows": 30,
	}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("POST /api/shells direct remote: %d %s", resp.StatusCode, string(raw))
	}
	var out1 map[string]any
	_ = json.Unmarshal(raw, &out1)
	sh1 := out1["shell"].(map[string]any)
	id1 := sh1["id"].(string)
	defer func() { _ = d.Shells.Delete(id1) }()

	if sh1["remote"] != true {
		t.Fatalf("expected remote=true, got %+v", sh1)
	}
	if sh1["shell"] != "ssh" || sh1["shell_name"] != "ssh" {
		t.Fatalf("expected shell/shell_name=ssh, got %+v", sh1)
	}
	if sh1["title"] != "ssh · dev@51.161.160.169:scholarpedia-bilingual" {
		t.Fatalf("unexpected title: %q", sh1["title"])
	}
	if sh1["cwd"] != "/home/dev/scholarpedia-bilingual" {
		t.Fatalf("expected remote cwd preserved, got %q", sh1["cwd"])
	}
	got1 := readShellOutput(id1)
	for _, wantLine := range []string{
		"ARG=-t",
		"ARG=--",
		"ARG=dev@51.161.160.169",
		`ARG=cd -- '/home/dev/scholarpedia-bilingual' 2>/dev/null || cd; exec "${SHELL:-/bin/sh}" -l`,
	} {
		if !strings.Contains(got1, wantLine) {
			t.Fatalf("direct remote ssh missing %q in output:\n%s", wantLine, got1)
		}
	}

	// 2. Remote worker using config.json alias (host_alias="gce", host="gce-dev").
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/shells", d.Token, map[string]any{
		"host":       "gce-dev",
		"host_alias": "gce",
		"cwd":        "/home/dev/curia",
	}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("POST /api/shells alias remote: %d %s", resp.StatusCode, string(raw))
	}
	var out2 map[string]any
	_ = json.Unmarshal(raw, &out2)
	sh2 := out2["shell"].(map[string]any)
	id2 := sh2["id"].(string)
	defer func() { _ = d.Shells.Delete(id2) }()

	if sh2["title"] != "ssh · gce:curia" {
		t.Fatalf("expected alias title 'ssh · gce:curia', got %q", sh2["title"])
	}
	if sh2["host"] != "gce-dev" || sh2["host_alias"] != "gce" {
		t.Fatalf("unexpected host metadata: %+v", sh2)
	}
	got2 := readShellOutput(id2)
	for _, wantLine := range []string{
		"ARG=ForwardAgent=yes",
		"ARG=-p",
		"ARG=2222",
		"ARG=-i",
		"ARG=" + remote.ExpandTilde("~/.ssh/id_gce_test", ""),
		"ARG=--",
		"ARG=gce-dev",
		`ARG=cd -- '/home/dev/curia' 2>/dev/null || cd; exec "${SHELL:-/bin/sh}" -l`,
	} {
		if !strings.Contains(got2, wantLine) {
			t.Fatalf("alias remote ssh missing %q in output:\n%s", wantLine, got2)
		}
	}

	// 3. Remote alias passed directly in `host` with empty cwd -> direct login shell without local username in title.
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/shells", d.Token, map[string]any{
		"host": "syd",
	}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("POST /api/shells syd alias: %d %s", resp.StatusCode, string(raw))
	}
	var out3 map[string]any
	_ = json.Unmarshal(raw, &out3)
	sh3 := out3["shell"].(map[string]any)
	id3 := sh3["id"].(string)
	defer func() { _ = d.Shells.Delete(id3) }()

	if sh3["title"] != "ssh · syd" || sh3["host"] != "dev@51.161.160.169" || sh3["host_alias"] != "syd" || sh3["cwd"] != "" {
		t.Fatalf("unexpected syd shell descriptor: %+v", sh3)
	}
	got3 := readShellOutput(id3)
	if strings.Contains(got3, "cd --") {
		t.Fatalf("empty remote cwd should open direct ssh login shell without cd wrapper:\n%s", got3)
	}
	if !strings.Contains(got3, "ARG=dev@51.161.160.169") {
		t.Fatalf("expected resolved target dev@51.161.160.169 in ssh args:\n%s", got3)
	}

	// 4. Reject invalid remote host / cwd with HTTP 400.
	resp, _ = doHTTP(t, "POST", d.URL()+"/api/shells", d.Token, map[string]any{
		"host": "-oProxyCommand=evil",
	}, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("expected 400 for unsafe host, got %d", resp.StatusCode)
	}
	resp, _ = doHTTP(t, "POST", d.URL()+"/api/shells", d.Token, map[string]any{
		"host": "dev@51.161.160.169",
		"cwd":  "/tmp/bad\nid",
	}, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("expected 400 for control chars in remote cwd, got %d", resp.StatusCode)
	}

	// 5. Local secretary (empty cwd) and local worker (projDir) still spawn local shell.
	resp, raw = doHTTP(t, "POST", d.URL()+"/api/shells", d.Token, map[string]any{}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("POST /api/shells local secretary: %d %s", resp.StatusCode, string(raw))
	}
	var outSec map[string]any
	_ = json.Unmarshal(raw, &outSec)
	shSec := outSec["shell"].(map[string]any)
	defer func() { _ = d.Shells.Delete(shSec["id"].(string)) }()
	if shSec["remote"] != false || shSec["host"] != "" || shSec["shell_name"] == "ssh" {
		t.Fatalf("local secretary must open local shell, got %+v", shSec)
	}
	if !sameResolvedPath(shSec["cwd"].(string), ptyhost.ResolveLocalHome()) {
		t.Fatalf("local secretary cwd = %q, want %q", shSec["cwd"], ptyhost.ResolveLocalHome())
	}

	resp, raw = doHTTP(t, "POST", d.URL()+"/api/shells", d.Token, map[string]any{
		"cwd": projDir,
	}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("POST /api/shells local worker: %d %s", resp.StatusCode, string(raw))
	}
	var outLoc map[string]any
	_ = json.Unmarshal(raw, &outLoc)
	shLoc := outLoc["shell"].(map[string]any)
	defer func() { _ = d.Shells.Delete(shLoc["id"].(string)) }()
	if shLoc["remote"] != false || shLoc["host"] != "" || shLoc["shell_name"] == "ssh" {
		t.Fatalf("local worker must open local shell, got %+v", shLoc)
	}
	if !sameResolvedPath(shLoc["cwd"].(string), projDir) {
		t.Fatalf("local worker cwd = %q, want %q", shLoc["cwd"], projDir)
	}
}
