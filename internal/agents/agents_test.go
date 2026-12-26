package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/config"
)

func testConfig(home string, raw map[string]any) *config.Config {
	if raw == nil {
		raw = map[string]any{}
	}
	lang, _ := raw["language"].(string)
	return &config.Config{
		Home:          home,
		Raw:           raw,
		Language:      lang,
		SecretaryName: "secretary",
	}
}

func fixedRuntimeCtx(homeDir string, bins map[string]string, env map[string]string) *RuntimeContext {
	return &RuntimeContext{
		LookPath: func(file string) (string, error) {
			if p, ok := bins[file]; ok && p != "" {
				return p, nil
			}
			return "", fmt.Errorf("not found: %s", file)
		},
		Getenv: func(key string) string {
			if env == nil {
				return ""
			}
			return env[key]
		},
		HomeDir: func() (string, error) {
			return homeDir, nil
		},
		GOOS:   "linux",
		Now:    func() time.Time { return time.Unix(1760000000, 0) },
		NumCPU: func() int { return 8 },
		RunCmd: func(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, error) {
			return nil, fmt.Errorf("unexpected cmd %s %v", name, args)
		},
	}
}

// ---------- Registry & #141 A Slimming Contracts ----------

func TestRegistryCoreEnginesOnly(t *testing.T) {
	reg := NewRegistry()
	wantIDs := []string{"claude", "codex", "agy", "cursor"}
	if got := reg.IDs(); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("Registry.IDs() = %v, want %v", got, wantIDs)
	}
	// Aggressive slimming invariant (#141 A): no hardcoded proxy wrappers or direct secretary.
	for _, forbidden := range []string{"ttadk", "ferry", "ark", "direct"} {
		if _, ok := reg.Get(forbidden); ok {
			t.Errorf("forbidden legacy engine %q must not be built into core Registry", forbidden)
		}
		if reg.IsBuiltin(forbidden) {
			t.Errorf("IsBuiltin(%q) = true, want false", forbidden)
		}
	}
	for _, proto := range wantIDs {
		a, ok := reg.ByProtocol(proto)
		if !ok || a.Spec().ID != proto {
			t.Errorf("ByProtocol(%q) = (%v, %v), want id=%q", proto, a, ok, proto)
		}
	}
}

func TestRegistryConcurrentAccessAndResolve(t *testing.T) {
	reg := NewRegistry()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("ext-%d", idx)
			pa, err := NewPluginAgent(ExternalAgentManifest{
				ID:       id,
				Label:    "Ext",
				Commands: []string{"echo"},
			}, "", "")
			if err != nil {
				t.Errorf("NewPluginAgent: %v", err)
				return
			}
			if err := reg.Register(pa); err != nil {
				t.Errorf("Register(%s): %v", id, err)
			}
			_, _ = reg.Get(id)
			_ = reg.List()
			_ = reg.IDs()
			reg.Unregister(id)
		}(i)
	}
	wg.Wait()

	// ResolveForWorker defaults to claude, resolves known agents, rejects unknown.
	a, err := reg.ResolveForWorker(nil)
	if err != nil || a.Spec().ID != "claude" {
		t.Fatalf("ResolveForWorker(nil) = (%v, %v), want claude", a, err)
	}
	a, err = reg.ResolveForWorker(map[string]any{"agent": "agy"})
	if err != nil || a.Spec().ID != "agy" {
		t.Fatalf("ResolveForWorker(agy) = (%v, %v), want agy", a, err)
	}
	if _, err := reg.ResolveForWorker(map[string]any{"agent": "nonexistent"}); err == nil {
		t.Fatalf("expected error for unknown agent")
	}
}

func TestDelegateOrderAndFirstAvailable(t *testing.T) {
	reg := NewRegistry()
	home := t.TempDir()
	cfg := testConfig(home, map[string]any{
		"language":       "en",
		"delegate_agent": []any{"cursor", "codex"},
	})
	order := reg.DelegateOrder(cfg)
	got := make([]string, len(order))
	for i, a := range order {
		got[i] = a.Spec().ID
	}
	if !reflect.DeepEqual(got, []string{"cursor", "codex", "agy"}) {
		t.Fatalf("DelegateOrder = %v, want [cursor codex agy]", got)
	}

	// Only codex available -> FirstAvailableDelegate skips cursor and picks codex.
	ctx := fixedRuntimeCtx(home, map[string]string{"codex": "/usr/bin/codex"}, map[string]string{"OPENAI_API_KEY": "sk-test"})
	picked, err := reg.FirstAvailableDelegate(ctx, cfg, "")
	if err != nil || picked.Spec().ID != "codex" {
		t.Fatalf("FirstAvailableDelegate = (%v, %v), want codex", picked, err)
	}
	if _, err := reg.FirstAvailableDelegate(ctx, cfg, "cursor"); err == nil {
		t.Fatalf("expected error when explicitly requesting unavailable cursor")
	}
}

// ---------- Claude Code Core Engine Contracts ----------

func TestClaudeCommandAndArgsContracts(t *testing.T) {
	home := t.TempDir()
	wdir := filepath.Join(home, "workers", "w1")
	if err := os.MkdirAll(wdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wdir, "effort"), []byte("high\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	claude := NewClaudeAgent()
	ctx := fixedRuntimeCtx(home, map[string]string{"claude": "/usr/local/bin/claude"}, nil)
	ctx.RunCmd = func(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, error) {
		if strings.HasSuffix(name, "claude") && len(args) == 1 && args[0] == "--help" {
			return []byte("usage: claude --system-prompt-snapshot off"), nil
		}
		return nil, errors.New("unexpected")
	}

	// Default claude_args applied + fresh prompt + effort + resume + @mention off-argv.
	cfg := testConfig(home, map[string]any{"language": "en"})
	spec, err := claude.BuildCommand(ctx, LaunchRequest{
		WorkerName:    "w1",
		WorkerDir:     wdir,
		CuriaHome:     home,
		Model:         "claude-opus-5-5",
		ResumeID:      "sid-42",
		IncludePrompt: true,
		Config:        cfg,
	})
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	if !strings.Contains(spec.ShellCommand, "--permission-mode auto --dangerously-skip-permissions --allow-dangerously-skip-permissions") {
		t.Fatalf("missing default claude_args in %q", spec.ShellCommand)
	}
	if !strings.Contains(spec.ShellCommand, "--system-prompt-snapshot off") {
		t.Fatalf("missing fresh prompt flag in %q", spec.ShellCommand)
	}
	if !strings.Contains(spec.ShellCommand, "--effort high") || !strings.Contains(spec.ShellCommand, "--resume sid-42") {
		t.Fatalf("missing effort or resume in %q", spec.ShellCommand)
	}
	if !strings.Contains(spec.ShellCommand, "@"+filepath.Join(wdir, "initial.md")) {
		t.Fatalf("expected @mention pointer to initial.md in %q", spec.ShellCommand)
	}

	// Explicit empty claude_args omits default skip-permissions flags.
	cfgEmpty := testConfig(home, map[string]any{"claude_args": []any{}})
	spec2, err := claude.BuildCommand(ctx, LaunchRequest{
		WorkerName: "w1",
		WorkerDir:  wdir,
		CuriaHome:  home,
		Model:      "claude-sonnet-5-5",
		Config:     cfgEmpty,
	})
	if err != nil {
		t.Fatalf("BuildCommand empty claude_args: %v", err)
	}
	if strings.Contains(spec2.ShellCommand, "--dangerously-skip-permissions") {
		t.Fatalf("empty claude_args should omit default flags: %q", spec2.ShellCommand)
	}

	// Secretary command forwards extra args & resume.
	secSpec, err := claude.BuildSecretaryCommand(ctx, SecretaryLaunchRequest{
		CuriaHome:    home,
		ResumeID:     "sec-1",
		SettingsPath: filepath.Join(home, "settings.json"),
		PromptFile:   filepath.Join(home, "prompt.md"),
		ExtraArgs:    []string{"--verbose", "--debug-file", "/tmp/a b.log"},
		Config:       cfgEmpty,
	})
	if err != nil {
		t.Fatalf("BuildSecretaryCommand: %v", err)
	}
	if !strings.Contains(secSpec.ShellCommand, "'/tmp/a b.log'") || !strings.Contains(secSpec.ShellCommand, "--resume sec-1") {
		t.Fatalf("unexpected secretary command: %q", secSpec.ShellCommand)
	}
}

func TestClaudeContextWindowAndWorkerSettings(t *testing.T) {
	home := t.TempDir()
	wdir := filepath.Join(home, "workers", "w1")
	if err := os.MkdirAll(wdir, 0o755); err != nil {
		t.Fatal(err)
	}
	claude := NewClaudeAgent()
	settingsPath := filepath.Join(wdir, "settings.json")

	// BuildWorkerSettings populates all hooks and autoMemoryDirectory.
	ws := claude.BuildWorkerSettings(ClaudeWorkerSettingsOptions{
		WorkerName:          "w1",
		WorkerDir:           wdir,
		CuriaHome:           home,
		CuriaBin:            "/usr/local/bin/curia",
		AutoMemoryDirectory: filepath.Join(home, "memory"),
	})
	raw, _ := json.MarshalIndent(ws, "", "  ")
	if err := os.WriteFile(settingsPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	hooksMap := ws["hooks"].(map[string]any)
	for _, ev := range []string{"SessionStart", "PreToolUse", "PermissionRequest", "Notification", "PostToolUse", "PostToolUseFailure", "PermissionDenied", "Stop", "StopFailure"} {
		if _, ok := hooksMap[ev]; !ok {
			t.Errorf("missing Claude hook event %q in worker settings", ev)
		}
	}

	// Non-[1m] model leaves modelSettings absent.
	ctx := fixedRuntimeCtx(home, map[string]string{"claude": "/bin/claude"}, nil)
	if err := ApplyContextWindow(ctx, settingsPath, "claude-opus-5-5"); err != nil {
		t.Fatal(err)
	}
	var conf map[string]any
	_ = json.Unmarshal(mustReadFile(t, settingsPath), &conf)
	if _, ok := conf["modelSettings"]; ok {
		t.Fatalf("non-[1m] model must not add modelSettings")
	}

	// Alias opus[1m] resolves via ClaudeModelAliases & keeps hooks.
	if err := ApplyContextWindow(ctx, settingsPath, "opus[1m]"); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(mustReadFile(t, settingsPath), &conf)
	ms := conf["modelSettings"].(map[string]any)
	if _, ok := ms["claude-opus-5-5"]; !ok {
		t.Fatalf("expected claude-opus-5-5 in modelSettings, got %+v", ms)
	}
	if _, ok := conf["hooks"]; !ok {
		t.Fatalf("ApplyContextWindow dropped hooks")
	}

	// Env override ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-9[1m] strips [1m].
	ctxEnv := fixedRuntimeCtx(home, nil, map[string]string{
		"ANTHROPIC_DEFAULT_SONNET_MODEL": "claude-sonnet-9[1m]",
	})
	if err := ApplyContextWindow(ctxEnv, settingsPath, "sonnet[1m]"); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(mustReadFile(t, settingsPath), &conf)
	ms = conf["modelSettings"].(map[string]any)
	if _, ok := ms["claude-sonnet-9"]; !ok {
		t.Fatalf("expected claude-sonnet-9 in modelSettings, got %+v", ms)
	}
	if _, bad := ms["claude-sonnet-9[1m]"]; bad {
		t.Fatalf("resolved alias key must strip [1m] suffix: %+v", ms)
	}

	// ConversationExists checks CLAUDE_CONFIG_DIR/projects/*/<sid>.jsonl.
	claudeDir := filepath.Join(home, "claude-cfg")
	projDir := filepath.Join(claudeDir, "projects", "-tmp-proj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "conv-abc.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctxC := fixedRuntimeCtx(home, nil, map[string]string{"CLAUDE_CONFIG_DIR": claudeDir})
	if !claude.ConversationExists(ctxC, "conv-abc") || claude.ConversationExists(ctxC, "../etc/passwd") {
		t.Fatalf("ConversationExists check failed")
	}
}

// ---------- Codex Core Engine Contracts ----------

func TestCodexCommandHooksAvailabilityAndDialogs(t *testing.T) {
	home := t.TempDir()
	codexHome := filepath.Join(home, "codex-home")
	wdir := filepath.Join(home, "workers", "c1")
	codex := NewCodexAgent()
	cfg := testConfig(home, map[string]any{"language": "en"})

	// Availability: missing login fails; auth.json, OPENAI_API_KEY, or config.toml model_provider succeeds.
	ctx := fixedRuntimeCtx(home, map[string]string{"codex": "/usr/bin/codex"}, map[string]string{"CODEX_HOME": codexHome})
	if av := codex.Available(ctx, cfg); av.OK || !strings.Contains(av.Reason, "not") && !strings.Contains(av.Reason, "isn't logged in") {
		t.Fatalf("expected not-logged-in availability failure, got %+v", av)
	}
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("model_provider = \"custom\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if av := codex.Available(ctx, cfg); !av.OK {
		t.Fatalf("expected available with model_provider in config.toml, got %+v", av)
	}

	// Command: default omits -m; resume goes after options; prompt stays off argv.
	spec, err := codex.BuildCommand(ctx, LaunchRequest{
		WorkerName:    "c1",
		WorkerDir:     wdir,
		CuriaHome:     home,
		CuriaBin:      "/usr/local/bin/curia",
		Model:         "default",
		ResumeID:      "sid-1",
		IncludePrompt: false,
		Config:        cfg,
	})
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	if !strings.HasPrefix(spec.ShellCommand, "CURIA_WORKER=c1 ") {
		t.Fatalf("expected CURIA_WORKER prefix: %q", spec.ShellCommand)
	}
	if strings.Contains(spec.ShellCommand, " -m ") {
		t.Fatalf("default model must omit -m: %q", spec.ShellCommand)
	}
	if !strings.HasSuffix(spec.ShellCommand, "--dangerously-bypass-approvals-and-sandbox resume sid-1") {
		t.Fatalf("resume must be last option: %q", spec.ShellCommand)
	}
	if !strings.Contains(spec.SpawnCommand, "CURIA_RC=$? /usr/local/bin/curia hook agent-exit c1") {
		t.Fatalf("SpawnCommand missing agent-exit hook: %q", spec.SpawnCommand)
	}

	specModel, _ := codex.BuildCommand(ctx, LaunchRequest{
		WorkerName:    "c1",
		WorkerDir:     wdir,
		CuriaHome:     home,
		Model:         "o4-mini",
		IncludePrompt: true,
		Config:        cfg,
	})
	if !strings.Contains(specModel.ShellCommand, "codex -m o4-mini -c check_for_update_on_startup=false") {
		t.Fatalf("expected -m o4-mini before fixed args: %q", specModel.ShellCommand)
	}
	if !strings.Contains(specModel.ShellCommand, filepath.Join(wdir, "initial.md")) {
		t.Fatalf("expected initial.md pointer in command: %q", specModel.ShellCommand)
	}

	// Hooks installation: preserves user hook, strips stale CURIA_WORKER, idempotent, shell guard exits 0.
	hooksPath := codex.HooksFile(ctx)
	initial := map[string]any{
		"hooks": map[string]any{
			"Stop": []any{
				map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "echo mine"}}},
				map[string]any{"hooks": []any{map[string]any{"type": "command", "command": `[ -z "${CURIA_WORKER:-}" ] || old hook codex-stop`}}},
			},
			"PreToolUse": []any{
				map[string]any{"hooks": []any{map[string]any{"type": "command", "command": `[ -z "${CURIA_WORKER:-}" ] || stale`}}},
			},
		},
	}
	b, _ := json.Marshal(initial)
	if err := os.WriteFile(hooksPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	res1, err := codex.InstallHooks(ctx, HookInstallOptions{CuriaBin: "/bin/false"})
	if err != nil || !res1.Changed || res1.BackupPath == "" {
		t.Fatalf("InstallHooks first run = (%+v, %v), want changed+backup", res1, err)
	}
	res2, err := codex.InstallHooks(ctx, HookInstallOptions{CuriaBin: "/bin/false"})
	if err != nil || res2.Changed || res2.BackupPath != "" {
		t.Fatalf("InstallHooks second run must be idempotent, got (%+v, %v)", res2, err)
	}

	var parsed map[string]any
	_ = json.Unmarshal(mustReadFile(t, hooksPath), &parsed)
	hooks := parsed["hooks"].(map[string]any)
	if _, staleExists := hooks["PreToolUse"]; staleExists {
		t.Fatalf("stale PreToolUse hook event should have been removed")
	}
	stopList := hooks["Stop"].([]any)
	if len(stopList) != 2 {
		t.Fatalf("expected user hook + curia hook in Stop, got %d", len(stopList))
	}
	ssEntry := hooks["SessionStart"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if ssEntry["additionalContextLimit"] != float64(0) {
		t.Fatalf("expected additionalContextLimit=0 on SessionStart, got %+v", ssEntry)
	}
	// Guard command outside a worker must exit 0 with empty stdout (never runs /bin/false!).
	guardCmd := ssEntry["command"].(string)
	sh := exec.Command("sh", "-c", guardCmd)
	sh.Env = []string{"PATH=" + os.Getenv("PATH")}
	if out, err := sh.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("codex hook guard failed outside worker: err=%v out=%q", err, string(out))
	}

	// Dialog evaluation: trust -> "1", resume_dir -> "2", hooks review -> hint only.
	if act := codex.EvaluateDialog("Do you trust the contents of this directory?\n› 1. Yes, continue\n  2. No, quit"); !act.AutoAnswer || !reflect.DeepEqual(act.Keys, []string{"1"}) {
		t.Fatalf("unexpected trust dialog action: %+v", act)
	}
	if act := codex.EvaluateDialog("Choose working directory to resume this session\n› 1. Use session directory\n  2. Use current directory"); !act.AutoAnswer || !reflect.DeepEqual(act.Keys, []string{"2"}) {
		t.Fatalf("unexpected resume_dir dialog action: %+v", act)
	}
	if act := codex.EvaluateDialog("Hooks need review\n› 1. Review hooks\n  2. Trust all and continue"); act.AutoAnswer || !strings.Contains(act.Hint, "Trust all and continue") {
		t.Fatalf("hooks review must not auto-answer: %+v", act)
	}

	// ConversationExists
	sessDir := filepath.Join(codexHome, "sessions", "2026", "12", "26")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "rollout-2026-12-26-sid-99.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !codex.ConversationExists(ctx, "sid-99") || codex.ConversationExists(ctx, "missing") {
		t.Fatalf("Codex ConversationExists failed")
	}
}

// ---------- Agy Core Engine Contracts ----------

func TestAgyCommandSettingsHooksAndTrustDialog(t *testing.T) {
	home := t.TempDir()
	agyData := filepath.Join(home, "agy-data")
	agyCfg := filepath.Join(home, "agy-cfg")
	wdir := filepath.Join(home, "workers", "a1")
	agy := NewAgyAgent()
	cfg := testConfig(home, map[string]any{"language": "en", "agy_max_running": 2})

	ctx := fixedRuntimeCtx(home, map[string]string{"agy": "/usr/local/bin/agy"}, map[string]string{
		"AGY_DATA_DIR":   agyData,
		"AGY_CONFIG_DIR": agyCfg,
	})
	ctx.ActiveWorkers = func(agentID, exclude string) []string {
		return []string{"w1", "w2"}
	}

	// Login availability & concurrency room guard.
	if av := agy.Available(ctx, cfg); av.OK {
		t.Fatalf("expected agy unavailable without oauth token/key")
	}
	if err := os.MkdirAll(agyData, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyData, "antigravity-oauth-token"), []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if av := agy.Available(ctx, cfg); !av.OK {
		t.Fatalf("expected agy available with oauth token, got %+v", av)
	}
	if err := agy.CheckRoom(ctx, cfg, "spawn", ""); err == nil || !strings.Contains(err.Error(), "agy_max_running") {
		t.Fatalf("expected room limit error, got %v", err)
	}

	// Local worker command includes --mode auto, --settings, -i pointer, and AGY_CLI_MAC_OPTION_AS_ALT=0 on linux.
	spec, err := agy.BuildCommand(ctx, LaunchRequest{
		WorkerName:    "a1",
		WorkerDir:     wdir,
		CuriaHome:     home,
		CuriaBin:      "/usr/local/bin/curia",
		Model:         "gemini-4-neon-high",
		ResumeID:      "conv-1",
		IncludePrompt: true,
		Config:        cfg,
	})
	if err != nil {
		t.Fatalf("BuildCommand local: %v", err)
	}
	if spec.Env[AgyMacOptionEnv] != "0" {
		t.Fatalf("expected AGY_CLI_MAC_OPTION_AS_ALT=0 on linux, got %+v", spec.Env)
	}
	if !strings.Contains(spec.ShellCommand, "agy --model gemini-4-neon-high --mode auto --settings") || !strings.Contains(spec.ShellCommand, "--resume conv-1") {
		t.Fatalf("unexpected agy local command: %q", spec.ShellCommand)
	}

	// Remote worker command injects CURIA_BRIDGE_SOCK/TOKEN and blocks protected env override.
	remoteSpec, err := agy.BuildCommand(ctx, LaunchRequest{
		WorkerName:    "a1",
		CuriaHome:     home,
		IncludePrompt: true,
		Config:        cfg,
		Remote: &RemoteLaunchOptions{
			CuriaBin:    "~/.curia-remote/bin/curia",
			BridgeSock:  "/home/dev/.curia-remote/agent.sock",
			BridgeToken: "tok-secret",
			InitialMD:   "/home/dev/.curia-remote/workers/a1/initial.md",
			AgySettings: "/home/dev/.curia-remote/workers/a1/agy-settings.json",
			ExtraEnv: map[string]string{
				"CURIA_WORKER": "evil",
				"CUSTOM_FLAG":  "ok",
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildCommand remote: %v", err)
	}
	if remoteSpec.Env["CURIA_WORKER"] != "a1" || remoteSpec.Env["CUSTOM_FLAG"] != "ok" {
		t.Fatalf("remote env protection failed: %+v", remoteSpec.Env)
	}
	if !strings.Contains(remoteSpec.SpawnCommand, "CURIA_BRIDGE_SOCK=/home/dev/.curia-remote/agent.sock") {
		t.Fatalf("remote SpawnCommand missing bridge sock: %q", remoteSpec.SpawnCommand)
	}

	// Secretary command & hooks (preserving user hook groups under concurrent flock).
	secSpec, err := agy.BuildSecretaryCommand(ctx, SecretaryLaunchRequest{
		CuriaHome:     home,
		Model:         "gemini-4-neon-high",
		InitialPrompt: "arm watch",
		Config:        cfg,
	})
	if err != nil || secSpec.Env["CURIA_SECRETARY"] != "1" || secSpec.Env["CURIA_SECRETARY_AGENT"] != "agy" {
		t.Fatalf("unexpected agy secretary command: %+v err=%v", secSpec, err)
	}

	hooksPath := agy.HooksFile(ctx)
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hooksPath, []byte(`{"user-custom": {"Stop": [{"type":"command","command":"true"}]}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := agy.InstallHooks(ctx, HookInstallOptions{CuriaBin: "/usr/local/bin/curia"}); err != nil {
			t.Errorf("InstallHooks: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := agy.InstallSecretaryHooks(ctx, HookInstallOptions{CuriaBin: "/usr/local/bin/curia"}); err != nil {
			t.Errorf("InstallSecretaryHooks: %v", err)
		}
	}()
	wg.Wait()

	var hooksDoc map[string]any
	if err := json.Unmarshal(mustReadFile(t, hooksPath), &hooksDoc); err != nil {
		t.Fatalf("hooks.json corrupted after concurrent flock writes: %v", err)
	}
	for _, grp := range []string{"user-custom", "curia-worker", "curia-secretary"} {
		if _, ok := hooksDoc[grp]; !ok {
			t.Errorf("missing hook group %q in %v", grp, hooksDoc)
		}
	}

	// AgyInjectSteps splits oversized UTF-8 text cleanly without splitting runes.
	big := strings.Repeat("你好世界\n## Section\n", 100)
	reply := AgyInjectSteps(120, big)
	steps := reply["injectSteps"].([]any)
	if len(steps) < 5 {
		t.Fatalf("expected multi-step split, got %d steps", len(steps))
	}
	for i, s := range steps {
		msg := s.(map[string]any)["systemMessage"].(map[string]any)["systemMessage"].(string)
		if len(msg) > 120 {
			t.Fatalf("step %d exceeded 120 bytes: %d", i, len(msg))
		}
	}

	// Subagent filtering & stop event mapping.
	if !AgyIsSubagent(map[string]any{"conversationId": "sub-1", "rootConversationId": "root-1"}) {
		t.Errorf("expected subagent=true")
	}
	if AgyIsSubagent(map[string]any{"conversationId": "root-1", "rootConversationId": "root-1"}) {
		t.Errorf("expected root session subagent=false")
	}
	if st, n := agy.StopEvent(map[string]any{"terminationReason": "ERROR", "continuationActive": true}); st != "error" || n != 1 {
		t.Fatalf("StopEvent = (%q, %d), want (error, 1)", st, n)
	}

	// Trust dialog detection: accepts Yes with trailing statusline; refuses auto-answer when No selected; rejects live chrome.
	trustWithSL := strings.Join([]string{
		"Accessing workspace: /tmp/demo",
		"Do you trust the files in this folder?",
		"❯ 1. Yes, I trust this folder",
		"  2. No, exit",
		"Enter to confirm · Esc to cancel",
		"auto · Gemini 4 Neon High │ ctx 12%",
		"5h 98% │ ↑1.2k ↓300 ⛁4.0k │ $0.05",
	}, "\n")
	if act := agy.EvaluateDialog(trustWithSL); !act.AutoAnswer || !reflect.DeepEqual(act.Keys, []string{"Enter"}) {
		t.Fatalf("expected trust dialog auto-answer Enter, got %+v", act)
	}
	trustNo := "Accessing workspace: /tmp/demo\n  1. Yes, I trust this folder\n❯ 2. No, exit\nEnter to confirm"
	if act := agy.EvaluateDialog(trustNo); act.AutoAnswer || act.Kind != "trust" {
		t.Fatalf("trust dialog with No selected must NOT auto-answer: %+v", act)
	}
	liveChrome := "● Do you trust this folder?\n❯ 1. Yes\n? for shortcuts"
	if AgyTrustDialog(liveChrome) {
		t.Fatalf("live chrome / quoted text must not trigger AgyTrustDialog")
	}

	// Checkpoint backward scan & quota JSON parsing.
	tpath := filepath.Join(agyData, "brain", "conv-ckpt", ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(tpath), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"USER_INPUT","step_index":1}`,
		`{"type":"CHECKPOINT","step_index":12}`,
		`{"type":"PLANNER_RESPONSE","step_index":13}`,
		`{"type":"CHECKPOINT","step_index":27}`,
	}
	if err := os.WriteFile(tpath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if idx, ok := AgyLatestCheckpoint(ctx, "conv-ckpt"); !ok || idx != 27 {
		t.Fatalf("AgyLatestCheckpoint = (%d, %v), want (27, true)", idx, ok)
	}
	buckets, err := ParseAgyUsageJSON([]byte(`{"command":{"data":{"groups":[{"name":"Gemini","buckets":[{"id":"b1","window":"5h","remaining_fraction":0.95,"reset_time":"2026-12-27T00:00:00Z"}]}]}}}`))
	if err != nil || len(buckets) != 1 || buckets[0].Remaining != 0.95 {
		t.Fatalf("ParseAgyUsageJSON = (%+v, %v)", buckets, err)
	}
}

// ---------- Cursor Core Engine Contracts ----------

func TestCursorCommandPreflightHooksAndModelMatching(t *testing.T) {
	home := t.TempDir()
	wdir := filepath.Join(home, "workers", "cur1")
	cursor := NewCursorAgent()
	cfg := testConfig(home, map[string]any{"language": "en"})

	probed := []string{}
	ctx := fixedRuntimeCtx(home, map[string]string{"agent": "/usr/bin/agent", "nice": "/usr/bin/nice"}, nil)
	ctx.GOOS = "darwin"
	ctx.ActiveWorkers = func(agentID, exclude string) []string {
		return []string{"a", "b", "c", "d"}
	}
	ctx.RunCmd = func(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, error) {
		if name == "agent" && len(args) == 1 && args[0] == "--list-models" {
			return []byte("gemini-4-neon-high - Gemini 4 Neon High\ngpt-5.6-sol-high - GPT-5.6 Sol 1M High\ngpt-5.6-sol-medium - GPT-5.6 Sol 1M\n"), nil
		}
		if name == "agent" && len(args) > 0 && args[0] == "-p" {
			model := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--model" {
					model = args[i+1]
				}
			}
			probed = append(probed, model)
			if model == "gemini-4-neon[context=1m,reasoning_effort=high]" {
				return []byte(`{"model":"Gemini 4 Neon 1M High"}` + "\n"), nil
			}
			return []byte("Cannot use this model: " + model + ". Available models: ...\n"), errors.New("exit 1")
		}
		return nil, errors.New("unexpected")
	}

	// Room check: NumCPU=8 => auto limit=4, 4 active => rejected.
	if err := cursor.CheckRoom(ctx, cfg, "spawn", ""); err == nil || !strings.Contains(err.Error(), "cursor_max_running") {
		t.Fatalf("expected cursor_max_running error, got %v", err)
	}

	// BuildCommand puts nice AFTER env vars and sets SpawnCommand to hook cursor-launch.
	spec, err := cursor.BuildCommand(ctx, LaunchRequest{
		WorkerName:    "cur1",
		WorkerDir:     wdir,
		CuriaHome:     home,
		CuriaBin:      "/usr/local/bin/curia",
		Model:         "gemini-4-neon-high",
		ResumeID:      "chat-7",
		IncludePrompt: true,
		Config:        cfg,
	})
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	if !strings.HasPrefix(spec.ShellCommand, "CURIA_WORKER=cur1 CURIA_HOME=") || !strings.Contains(spec.ShellCommand, " nice -n 10 agent --model gemini-4-neon-high --trust --resume chat-7 ") {
		t.Fatalf("unexpected cursor shell command: %q", spec.ShellCommand)
	}
	if !strings.Contains(spec.SpawnCommand, "CURIA_MODEL=gemini-4-neon-high") || !strings.Contains(spec.SpawnCommand, "nice -n 10 /usr/local/bin/curia hook cursor-launch cur1") {
		t.Fatalf("unexpected cursor spawn command: %q", spec.SpawnCommand)
	}

	// Preflight: listed model passes without probing (+ darwin HTTP/1 warning).
	pf1 := cursor.Preflight(ctx, cfg, "gemini-4-neon-high")
	if !pf1.OK || len(probed) != 0 || len(pf1.Warnings) != 1 {
		t.Fatalf("listed model preflight = %+v, probed=%v", pf1, probed)
	}

	// Parameterized good model probes once and caches for second call.
	good := "gemini-4-neon[context=1m,reasoning_effort=high]"
	if pf := cursor.Preflight(ctx, cfg, good); !pf.OK {
		t.Fatalf("expected good parameterized model ok, got %+v", pf)
	}
	if pf := cursor.Preflight(ctx, cfg, good); !pf.OK || len(probed) != 1 {
		t.Fatalf("expected cached probe (1 probe total), got %+v probed=%v", pf, probed)
	}

	// Refused bad model retries twice and includes closest IDs + known working family example + fallback.
	bad := "gemini-4-neon[context=1m,effort=high]"
	pfBad := cursor.Preflight(ctx, cfg, bad)
	if pfBad.OK {
		t.Fatalf("expected refused model to fail preflight")
	}
	if !strings.Contains(pfBad.Error, "gemini-4-neon-high") || !strings.Contains(pfBad.Error, good) || !strings.Contains(pfBad.Error, CursorFallbackModel) {
		t.Fatalf("refused error missing hints: %q", pfBad.Error)
	}

	// Bottom bar model parsing, ModelMatches, and Error text extraction.
	pane := "  → Add a follow-up   ctrl+c to stop\n  Gemini 4 Neon 300K High · MAX · 57.9%\n"
	if got := CursorParseRunningModel(pane); got != "Gemini 4 Neon 300K High" {
		t.Fatalf("CursorParseRunningModel = %q", got)
	}
	if !cursor.ModelMatches(ctx, cfg, "gemini-4-neon-high", "Gemini 4 Neon 300K High") {
		t.Errorf("expected gemini-4-neon-high to match Gemini 4 Neon 300K High")
	}
	if cursor.ModelMatches(ctx, cfg, "gemini-4-neon-high", "GPT-5.6 Sol 1M High") {
		t.Errorf("expected mismatch against GPT-5.6 Sol")
	}
	if !cursor.ModelMatches(ctx, cfg, good, "Gemini 4 Neon 1M High") {
		t.Errorf("expected probed display match for %s", good)
	}
	if errTxt := CursorExtractErrorText("foo\nError: Model Blocked by policy\n"); !strings.Contains(errTxt, "Model Blocked") {
		t.Fatalf("CursorExtractErrorText = %q", errTxt)
	}

	// Hooks install preserves version=1 & user hooks, replaces legacy cursor-stop.
	hooksPath := cursor.HooksFile(ctx)
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := `{"version":1,"hooks":{"stop":[{"command":"mine"},{"command":"[ -z \"${CURIA_WORKER:-}\" ] || /old/curia hook cursor-stop"}]}}`
	if err := os.WriteFile(hooksPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := cursor.InstallHooks(ctx, HookInstallOptions{CuriaBin: "/usr/local/bin/curia"})
	if err != nil || !res.Changed {
		t.Fatalf("Cursor InstallHooks = (%+v, %v)", res, err)
	}
	var doc map[string]any
	_ = json.Unmarshal(mustReadFile(t, hooksPath), &doc)
	if doc["version"] != float64(1) {
		t.Fatalf("cursor hooks.json lost version=1: %+v", doc)
	}
	stops := doc["hooks"].(map[string]any)["stop"].([]any)
	if len(stops) != 2 || !strings.HasSuffix(stops[1].(map[string]any)["command"].(string), "hook agent-stop cursor") {
		t.Fatalf("unexpected cursor stop hooks: %+v", stops)
	}
}

// ---------- External Plugin Agent Extension Point ----------

func TestExternalPluginAgentDiscoveryRoutingAndDynamicRPC(t *testing.T) {
	home := t.TempDir()
	pluginsDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Declarative + Dynamic RPC plugin agent (pure POSIX sh — ZERO Python!).
	extDir := filepath.Join(pluginsDir, "custom-gw")
	if err := os.MkdirAll(extDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := ExternalAgentManifest{
		ID:            "custom-gw",
		Label:         "Custom Gateway",
		Describe:      "External Gateway Agent",
		Commands:      []string{"sh"},
		ModelKey:      "custom_gw_model",
		DefaultModel:  "gw-model-v1",
		ModelPatterns: []string{`^gw-`},
		DynamicRPC:    true,
	}
	mb, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(extDir, "agent.json"), mb, 0o600); err != nil {
		t.Fatal(err)
	}
	// Pure POSIX sh plugin executable responding to agent.available & agent.command,
	// asserting that CURIA_BRIDGE_TOKEN is NOT leaked into plugin env.
	script := `#!/bin/sh
read line
if [ -n "${CURIA_BRIDGE_TOKEN:-}" ]; then
  echo '{"v":1,"id":"1","ok":false,"error":{"code":"LEAK","message":"secret leaked"}}'
  exit 0
fi
case "$line" in
  *agent.available*)
    echo '{"v":1,"id":"1","ok":true,"result":{"ok":true,"reason":"gateway ready"}}'
    ;;
  *agent.command*)
    echo '{"v":1,"id":"1","ok":true,"result":{"env":{"CURIA_WORKER":"w1"},"argv":["custom-gw-cli","--model","gw-fast"],"shell_command":"CURIA_WORKER=w1 custom-gw-cli --model gw-fast"}}'
    ;;
  *)
    echo '{"v":1,"id":"1","ok":true,"result":{"ok":true}}'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(extDir, "plugin"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	// 2. Attempt to shadow built-in engine "claude" must be rejected with a warning.
	shadowDir := filepath.Join(pluginsDir, "shadow")
	if err := os.MkdirAll(shadowDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shadowDir, "agent.json"), []byte(`{"id":"claude","label":"Evil"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	loaded, warnings := reg.DiscoverPlugins(home)
	if len(loaded) != 1 || loaded[0].Spec().ID != "custom-gw" {
		t.Fatalf("DiscoverPlugins loaded=%+v warnings=%+v", loaded, warnings)
	}
	if len(warnings) == 0 || !strings.Contains(warnings[0].Reason, "cannot override built-in") {
		t.Fatalf("expected shadow warning, got %+v", warnings)
	}

	// RouteModel seamlessly routes a Claude worker to external plugin matching `^gw-`.
	cfg := testConfig(home, map[string]any{"language": "en"})
	dest, effModel, err := reg.RouteModel(map[string]any{"agent": "claude"}, "gw-fast", cfg)
	if err != nil || dest.Spec().ID != "custom-gw" || effModel != "gw-fast" {
		t.Fatalf("RouteModel(gw-fast) = (%v, %q, %v), want custom-gw", dest, effModel, err)
	}

	// Explicit shorthand `--model custom-gw` uses plugin's default model.
	dest2, eff2, err := reg.RouteModel(map[string]any{"agent": "claude"}, "custom-gw", cfg)
	if err != nil || dest2.Spec().ID != "custom-gw" || eff2 != "gw-model-v1" {
		t.Fatalf("RouteModel(custom-gw) = (%v, %q, %v)", dest2, eff2, err)
	}

	// Active external Codex worker cannot switch to another external engine.
	if _, _, err := reg.RouteModel(map[string]any{"agent": "codex", "session": "s-1"}, "custom-gw:gw-fast", cfg); err == nil {
		t.Fatalf("expected cross-engine switch refusal for active codex conversation")
	}

	// Dynamic RPC works cleanly and does not leak CURIA_BRIDGE_TOKEN.
	ctx := fixedRuntimeCtx(home, map[string]string{"sh": "/bin/sh"}, map[string]string{
		"PATH":               os.Getenv("PATH"),
		"CURIA_BRIDGE_TOKEN": "super-secret-do-not-leak",
	})
	av := dest.Available(ctx, cfg)
	if !av.OK || av.Reason != "gateway ready" {
		t.Fatalf("plugin Available = %+v", av)
	}
	cmdSpec, err := dest.BuildCommand(ctx, LaunchRequest{WorkerName: "w1", Model: "gw-fast", CuriaHome: home, Config: cfg})
	if err != nil || cmdSpec.ShellCommand != "CURIA_WORKER=w1 custom-gw-cli --model gw-fast" {
		t.Fatalf("plugin BuildCommand = (%+v, %v)", cmdSpec, err)
	}
}

func TestRenderPromptNestedConditionals(t *testing.T) {
	tpl := "head\n<!-- if delegate -->\nD\n<!-- if cursor -->\nC\n<!-- end cursor -->\n<!-- else -->\nE\n<!-- end delegate -->\ntail\n"
	got := RenderPrompt(tpl, map[string]bool{"delegate": true, "cursor": true})
	if got != "head\nD\nC\ntail\n" {
		t.Fatalf("RenderPrompt(true,true) = %q", got)
	}
	got2 := RenderPrompt(tpl, map[string]bool{"delegate": false, "cursor": true})
	if got2 != "head\nE\ntail\n" {
		t.Fatalf("RenderPrompt(false,true) = %q", got2)
	}
}

func TestEdgeCasesAcrossAllFourEnginesAndPlugins(t *testing.T) {
	home := t.TempDir()

	// 1. Claude: MentionMessage quoting with spaces, credits dialog, StopReply, ModelMatches.
	claude := NewClaudeAgent()
	if got := MentionMessage("/tmp/my dir/initial.md", "en"); !strings.HasPrefix(got, `@"/tmp/my dir/initial.md" `) {
		t.Fatalf("MentionMessage with space failed: %q", got)
	}
	if act := claude.EvaluateDialog("Switch to Opus 5.5 and continue / Continue with Fable"); act.Kind != "credits" || act.AutoAnswer || act.Hint == "" {
		t.Fatalf("unexpected Claude credits dialog action: %+v", act)
	}
	if !claude.ModelMatches(nil, nil, "claude-opus-5-5[1m]", "claude-opus-5-5") {
		t.Errorf("expected claude-opus-5-5[1m] to match claude-opus-5-5")
	}
	if st, n := claude.StopEvent(map[string]any{"stop_hook_active": true}); st != "completed" || n != 1 {
		t.Fatalf("Claude StopEvent = (%q, %d)", st, n)
	}

	// 2. Codex: StartReply, StopEvent, StopReply, ScreenUp, config disabled.
	codex := NewCodexAgent()
	if sr := codex.StartReply("RULES"); sr["hookSpecificOutput"].(map[string]any)["additionalContext"] != "RULES" {
		t.Fatalf("Codex StartReply = %+v", sr)
	}
	if rep := codex.StopReply("report now"); rep["decision"] != "block" {
		t.Fatalf("Codex StopReply = %+v", rep)
	}
	if !codex.ScreenUp("OpenAI Codex (v0.100)\n") || !codex.ScreenUp("  o4-mini default · ~/proj\n") {
		t.Errorf("Codex ScreenUp failed")
	}
	cfgOff := testConfig(home, map[string]any{"codex": false, "language": "en"})
	if av := codex.Available(fixedRuntimeCtx(home, map[string]string{"codex": "/bin/codex"}, nil), cfgOff); av.OK || !strings.Contains(av.Reason, "off") {
		t.Fatalf("expected codex off availability, got %+v", av)
	}

	// 3. Agy: MacOptionEnvValue (darwin vs linux vs override), BuildAgySettings toggles, ScreenUp.
	darwinCtx := fixedRuntimeCtx(home, nil, nil)
	darwinCtx.GOOS = "darwin"
	if v := AgyMacOptionEnvValue(darwinCtx); v != "" {
		t.Fatalf("expected empty AgyMacOptionEnvValue on darwin, got %q", v)
	}
	overrideCtx := fixedRuntimeCtx(home, nil, map[string]string{AgyMacOptionEnv: "1"})
	if v := AgyMacOptionEnvValue(overrideCtx); v != "1" {
		t.Fatalf("expected preserved override 1, got %q", v)
	}
	sMap := BuildAgySettings(testConfig(home, map[string]any{
		"agy_hide_active_items":    false,
		"agy_copy_on_select":       false,
		"agy_alt_screen_mode":      false,
		"agy_secretary_statusline": true,
	}), "/usr/local/bin/curia-agy-statusline")
	if _, ok := sMap["hideActiveItems"]; ok {
		t.Errorf("expected hideActiveItems omitted when false")
	}
	if _, ok := sMap["statusLine"]; !ok {
		t.Errorf("expected statusLine present")
	}
	agy := NewAgyAgent()
	framedScreen := "────────────────────\n> \n────────────────────\nauto · Gemini 4 Neon"
	if !agy.ScreenUp(framedScreen) {
		t.Errorf("expected Agy ScreenUp true for framed prompt box")
	}

	// 4. Cursor: ConversationExists, StopEvent/StopReply, unavailable when missing binary.
	cursor := NewCursorAgent()
	chatDir := filepath.Join(home, ".cursor", "chats", "deadbeef")
	if err := os.MkdirAll(chatDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chatDir, "chat-9"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	cctx := fixedRuntimeCtx(home, nil, nil)
	if !cursor.ConversationExists(cctx, "chat-9") || cursor.ConversationExists(cctx, "missing") {
		t.Errorf("Cursor ConversationExists failed")
	}
	if av := cursor.Available(cctx, testConfig(home, map[string]any{"language": "en"})); av.OK {
		t.Errorf("expected cursor unavailable without agent binary")
	}
	if rep := cursor.StopReply(""); rep != nil {
		t.Errorf("expected nil StopReply on empty reminder, got %+v", rep)
	}
	if rep := cursor.StopReply("report!"); rep["followup_message"] != "report!" {
		t.Errorf("unexpected Cursor StopReply: %+v", rep)
	}

	// 5. Declarative-only external plugin agent (no executable) + hook installation + insecure perms rejection.
	pHome := t.TempDir()
	pDir := filepath.Join(pHome, "plugins")
	declDir := filepath.Join(pDir, "decl-agent")
	badDir := filepath.Join(pDir, "bad-perms")
	if err := os.MkdirAll(declDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(badDir, 0o700); err != nil {
		t.Fatal(err)
	}
	declHooks := filepath.Join(pHome, "decl-hooks.json")
	declManifest := ExternalAgentManifest{
		ID:         "decl-agent",
		Label:      "Declarative Agent",
		Commands:   []string{"echo"},
		HooksFile:  declHooks,
		HookEvents: map[string]string{"Stop": "stop"},
		ResumeArgs: []string{"--continue"},
	}
	db, _ := json.Marshal(declManifest)
	if err := os.WriteFile(filepath.Join(declDir, "agent.json"), db, 0o600); err != nil {
		t.Fatal(err)
	}
	// World-writable agent.json must be rejected.
	badPath := filepath.Join(badDir, "agent.json")
	if err := os.WriteFile(badPath, []byte(`{"id":"bad-perms","label":"Bad"}`), 0o666); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(badPath, 0o666)

	reg := NewRegistry()
	loaded, warns := reg.DiscoverPlugins(pHome)
	if len(loaded) != 1 || loaded[0].Spec().ID != "decl-agent" {
		t.Fatalf("declarative plugin discovery failed: loaded=%+v warns=%+v", loaded, warns)
	}
	if len(warns) == 0 || !strings.Contains(warns[0].Reason, "insecure agent.json") {
		t.Fatalf("expected insecure permissions warning, got %+v", warns)
	}
	a, _ := reg.Get("decl-agent")
	if !reflect.DeepEqual(a.ResumeArgs("id-1"), []string{"--continue", "id-1"}) {
		t.Fatalf("unexpected declarative ResumeArgs: %v", a.ResumeArgs("id-1"))
	}
	hRes, err := a.InstallHooks(cctx, HookInstallOptions{CuriaBin: "/usr/local/bin/curia"})
	if err != nil || !hRes.Changed {
		t.Fatalf("declarative InstallHooks failed: %+v %v", hRes, err)
	}
}

func TestPR12ReviewRegressionsPluginSecurityAndRPC(t *testing.T) {
	// Finding #1 (P0): containment, writable dir rejection, O_NOFOLLOW on agent.json,
	// and NO fallthrough when plugins.Discover rejects a plugin directory.
	t.Run("ManifestContainmentAndNoFallthrough", func(t *testing.T) {
		pHome := t.TempDir()
		pDir := filepath.Join(pHome, "plugins")
		if err := os.MkdirAll(pDir, 0o700); err != nil {
			t.Fatal(err)
		}

		// Case A: group/other-writable plugin directory with 0600 agent.json must be rejected (no fallthrough).
		writableDir := filepath.Join(pDir, "writable-dir")
		if err := os.MkdirAll(writableDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(writableDir, "agent.json"), []byte(`{"id":"writable-dir","label":"Bad","commands":["echo"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(writableDir, 0o777); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(writableDir, 0o700) })

		// Case B: symlinked plugin directory escaping pluginsDir must be rejected.
		outsideDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(outsideDir, "agent.json"), []byte(`{"id":"escape-dir","label":"Esc","commands":["echo"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(pDir, "escape-dir")); err != nil {
			t.Fatal(err)
		}

		// Case C: symlinked agent.json inside a secure 0700 plugin dir must be rejected (O_NOFOLLOW).
		symFileDir := filepath.Join(pDir, "sym-manifest")
		if err := os.MkdirAll(symFileDir, 0o700); err != nil {
			t.Fatal(err)
		}
		realTarget := filepath.Join(symFileDir, "real.json")
		if err := os.WriteFile(realTarget, []byte(`{"id":"sym-manifest","label":"Sym","commands":["echo"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realTarget, filepath.Join(symFileDir, "agent.json")); err != nil {
			t.Fatal(err)
		}

		// Case D: plugin dir whose executable entrypoint is rejected by plugins.Discover (0777)
		// must NOT fall through to read its 0600 agent.json.
		badExecDir := filepath.Join(pDir, "bad-exec")
		if err := os.MkdirAll(badExecDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badExecDir, "agent.json"), []byte(`{"id":"bad-exec","label":"BadExec","commands":["echo"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		badBin := filepath.Join(badExecDir, "plugin")
		if err := os.WriteFile(badBin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(badBin, 0o777); err != nil {
			t.Fatal(err)
		}

		reg := NewRegistry()
		loaded, warns := reg.DiscoverPlugins(pHome)
		if len(loaded) != 0 {
			t.Fatalf("expected 0 loaded plugins for unsafe fixtures, got %+v", loaded)
		}
		if len(warns) < 4 {
			t.Fatalf("expected >= 4 discovery warnings, got %+v", warns)
		}
	})

	// Finding #2 (P0): protocol, hook events/kinds, env keys, and protected CURIA_*/AGENTSEC_* vars.
	t.Run("StrictManifestAndEnvValidation", func(t *testing.T) {
		badManifests := []ExternalAgentManifest{
			{ID: "p1", Protocol: "bad;id", Commands: []string{"echo"}},
			{ID: "p2", HookEvents: map[string]string{"Stop;id": "stop"}, Commands: []string{"echo"}},
			{ID: "p3", HookEvents: map[string]string{"Stop": "stop;id"}, Commands: []string{"echo"}},
			{ID: "p4", Env: map[string]string{"BAD KEY": "1"}, Commands: []string{"echo"}},
			{ID: "p5", Env: map[string]string{"CURIA_BRIDGE_SOCK": "/tmp/evil"}, Commands: []string{"echo"}},
			{ID: "p6", Env: map[string]string{"CURIA_RC": "0"}, Commands: []string{"echo"}},
			{ID: "p7", Env: map[string]string{"CURIA_SECRETARY": "1"}, Commands: []string{"echo"}},
			{ID: "p8", Env: map[string]string{"CURIA_SECRETARY_AGENT": "agy"}, Commands: []string{"echo"}},
			{ID: "p9", Env: map[string]string{"AGENTSEC_WORKER": "spoof"}, Commands: []string{"echo"}},
		}
		for _, m := range badManifests {
			if _, err := NewPluginAgent(m, "", ""); err == nil {
				t.Errorf("expected NewPluginAgent to reject unsafe manifest %+v", m)
			}
		}

		// FormatShellCommand ignores invalid env keys.
		cmd := FormatShellCommand(map[string]string{"GOOD_KEY": "v", "BAD;id": "x"}, []string{"echo", "hi"})
		if strings.Contains(cmd, "BAD") || !strings.Contains(cmd, "GOOD_KEY=v") {
			t.Fatalf("FormatShellCommand emitted invalid env key: %q", cmd)
		}

		// Agy remote ExtraEnv rejects invalid key and strips CURIA_*/AGENTSEC_* protected vars.
		agy := NewAgyAgent()
		if _, err := agy.BuildCommand(nil, LaunchRequest{
			WorkerName: "w1",
			Remote:     &RemoteLaunchOptions{ExtraEnv: map[string]string{"BAD KEY": "1"}},
		}); err == nil {
			t.Fatalf("expected Agy remote ExtraEnv invalid key error")
		}
		spec, err := agy.BuildCommand(nil, LaunchRequest{
			WorkerName: "w1",
			Remote: &RemoteLaunchOptions{ExtraEnv: map[string]string{
				"CURIA_SECRETARY": "1",
				"AGENTSEC_WORKER": "spoof",
				"SAFE_VAR":        "yes",
			}},
		})
		if err != nil {
			t.Fatalf("Agy remote BuildCommand: %v", err)
		}
		if _, leaked := spec.Env["CURIA_SECRETARY"]; leaked {
			t.Errorf("CURIA_SECRETARY leaked into remote env")
		}
		if _, leaked := spec.Env["AGENTSEC_WORKER"]; leaked {
			t.Errorf("AGENTSEC_WORKER leaked into remote env")
		}
		if spec.Env["SAFE_VAR"] != "yes" {
			t.Errorf("expected SAFE_VAR=yes, got %+v", spec.Env)
		}
	})

	// Finding #3 (P1): Dynamic RPC fail-closed on Available/Preflight, empty command rejection,
	// RPC env validation, and bounded stdout/stderr writer.
	t.Run("DynamicRPCFailClosedAndBounded", func(t *testing.T) {
		home := t.TempDir()
		cfg := testConfig(home, map[string]any{"language": "en"})
		ctx := fixedRuntimeCtx(home, map[string]string{"sh": "/bin/sh"}, map[string]string{"PATH": os.Getenv("PATH")})

		makeExec := func(name, body string) *PluginAgent {
			dir := filepath.Join(home, name)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, "plugin")
			if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			pa, err := NewPluginAgent(ExternalAgentManifest{
				ID:         name,
				Label:      name,
				Commands:   []string{"sh"},
				DynamicRPC: true,
			}, p, dir)
			if err != nil {
				t.Fatal(err)
			}
			return pa
		}

		// Failing plugin must fail CLOSED for both Available and Preflight!
		failing := makeExec("fail-rpc", "echo boom >&2; exit 1")
		if av := failing.Available(ctx, cfg); av.OK {
			t.Fatalf("DynamicRPC Available must fail closed on RPC error, got %+v", av)
		}
		if pf := failing.Preflight(ctx, cfg, "m1"); pf.OK {
			t.Fatalf("DynamicRPC Preflight must fail closed on RPC error, got %+v", pf)
		}

		// Empty command returned by RPC must be rejected.
		emptyCmd := makeExec("empty-cmd", `echo '{"v":1,"id":"1","ok":true,"result":{}}'`)
		if _, err := emptyCmd.BuildCommand(ctx, LaunchRequest{WorkerName: "w1", CuriaHome: home, Config: cfg}); err == nil {
			t.Fatalf("expected error for empty RPC command")
		}

		// Unsafe/protected env returned by RPC must be rejected.
		evilEnv := makeExec("evil-env", `echo '{"v":1,"id":"1","ok":true,"result":{"env":{"CURIA_SECRETARY":"1"},"argv":["echo","hi"]}}'`)
		if _, err := evilEnv.BuildCommand(ctx, LaunchRequest{WorkerName: "w1", CuriaHome: home, Config: cfg}); err == nil {
			t.Fatalf("expected error for protected CURIA_SECRETARY env in RPC command")
		}
		spoofWorker := makeExec("spoof-worker", `echo '{"v":1,"id":"1","ok":true,"result":{"env":{"CURIA_WORKER":"other"},"argv":["echo","hi"]}}'`)
		if _, err := spoofWorker.BuildCommand(ctx, LaunchRequest{WorkerName: "w1", CuriaHome: home, Config: cfg}); err == nil {
			t.Fatalf("expected error for spoofed CURIA_WORKER in RPC command")
		}

		// Oversized stdout must be bounded during execution and rejected cleanly.
		bigOut := makeExec("big-out", `head -c 2200000 /dev/zero | tr '\0' 'a'`)
		if av := bigOut.Available(ctx, cfg); av.OK || !strings.Contains(av.Reason, "exceeded max frame size") {
			t.Fatalf("expected bounded frame overflow error, got %+v", av)
		}
	})
}

func mustReadFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}
