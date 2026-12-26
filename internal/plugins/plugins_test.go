package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestBuiltinAgentsCatalogAndExternalPluginBoundary(t *testing.T) {
	agents := BuiltinAgents()
	if len(agents) != 4 {
		t.Fatalf("expected 4 public built-in agents, got %d", len(agents))
	}
	wantIDs := []string{"claude", "agy", "codex", "cursor"}
	for i, id := range wantIDs {
		if agents[i].ID != id {
			t.Fatalf("agent[%d] = %q, want %q", i, agents[i].ID, id)
		}
		if !IsBuiltinAgent(id) {
			t.Fatalf("IsBuiltinAgent(%q) = false, want true", id)
		}
	}
	// External / split-out plugins (curia-work/curia-plugins) must not be hardcoded as built-ins.
	for _, ext := range []string{"ttadk", "ark", "ferry", "telegram", "calendar", "rc"} {
		if IsBuiltinAgent(ext) {
			t.Fatalf("external plugin %q must not be reported as a built-in agent", ext)
		}
	}

	agy, ok := LookupBuiltinAgent("AGY")
	if !ok || !agy.SupportsRemote || agy.InterruptKey != "C-c" || agy.Statusline != "custom-curia-statusline" {
		t.Fatalf("unexpected agy descriptor: %+v", agy)
	}
	cursor, ok := LookupBuiltinAgent("cursor")
	if !ok || cursor.FallbackModel != "gpt-5.6-sol-high" || cursor.InterruptKey != "C-c" {
		t.Fatalf("unexpected cursor descriptor: %+v", cursor)
	}

	// Mutating returned slice must not mutate internal catalog
	agents[0].Commands[0] = "mutated"
	claude, _ := LookupBuiltinAgent("claude")
	if claude.Commands[0] != "claude" {
		t.Fatalf("catalog was mutated through returned copy")
	}
}

func TestExternalCuriaPluginsDiscoveryAndExecution(t *testing.T) {
	home := t.TempDir()
	pdir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Direct executable external agent plugin (modeled after curia-plugins/ttadk)
	ttadkScript := `#!/bin/sh
IFS= read -r line
case "$line" in
  *'"plugin.describe"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"name":"ttadk","version":"1.0.0","protocol":"curia.plugin.stdio.v1","hooks":["agent_args"],"commands":[{"name":"status","summary":"Pool status","cli_mode":"rpc"}],"agent":{"id":"ttadk","label":"ttadk (External)","runtime":"codex|claude","model_key":"ttadk_worker_model","resume_cmd":"ttadk claude --resume"}}}\n'
    ;;
  *'"hook.agent_args"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"args":["--external-flag"]}}\n'
    ;;
  *'"command.exec"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"exit_code":0,"stdout":"ttadk-ok\\n"}}\n'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(pdir, "ttadk"), []byte(ttadkScript), 0o700); err != nil {
		t.Fatal(err)
	}

	// 2. Direct executable integration plugin (modeled after curia-plugins/telegram)
	tgScript := `#!/bin/sh
IFS= read -r line
case "$line" in
  *'"plugin.describe"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"name":"telegram","version":"1.0.0","protocol":"curia.plugin.stdio.v1","hooks":["reported"],"commands":[{"name":"send","summary":"Send message","cli_mode":"rpc"}]}}\n'
    ;;
  *'"command.exec"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"exit_code":0,"stdout":"tg-sent\\n"}}\n'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(pdir, "telegram"), []byte(tgScript), 0o700); err != nil {
		t.Fatal(err)
	}

	// 3. Directory plugin with `run` + `plugin.json` (modeled after curia-plugins/calendar)
	calDir := filepath.Join(pdir, "calendar")
	if err := os.MkdirAll(calDir, 0o700); err != nil {
		t.Fatal(err)
	}
	calScript := `#!/bin/sh
IFS= read -r line
case "$line" in
  *'"plugin.describe"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"name":"calendar","version":"1.0.0","protocol":"curia.plugin.stdio.v1","hooks":["daily_context"],"commands":[{"name":"today","summary":"List today events","cli_mode":"rpc"}]}}\n'
    ;;
  *'"command.exec"'*)
    printf '{"v":1,"id":"1","ok":true,"result":{"exit_code":0,"stdout":"cal-today\\n"}}\n'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(calDir, "run"), []byte(calScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(calDir, "plugin.json"), []byte(`{"name":"calendar"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(home, HostHandlers{})
	ctx := context.Background()
	recs, warns := mgr.DiscoverAndSync(ctx)
	if len(warns) != 0 {
		t.Fatalf("unexpected discovery warnings: %+v", warns)
	}
	if len(recs) != 3 {
		t.Fatalf("expected 3 external plugins, got %d", len(recs))
	}

	extAgents := mgr.ExternalAgents(ctx)
	if len(extAgents) != 1 || extAgents[0].Manifest.Agent.ID != "ttadk" {
		t.Fatalf("unexpected ExternalAgents: %+v", extAgents)
	}
	if _, ok := mgr.LookupPlugin(ctx, "telegram"); !ok {
		t.Fatal("LookupPlugin(telegram) = false, want true")
	}
	if rec, ok := mgr.LookupPlugin(ctx, "calendar"); !ok || rec.Plugin.StaticManifestPath == "" {
		t.Fatalf("LookupPlugin(calendar) unexpected: ok=%v rec=%+v", ok, rec)
	}

	if args := mgr.HookAgentArgs(ctx, map[string]any{"agent": "ttadk"}); !reflect.DeepEqual(args, []string{"--external-flag"}) {
		t.Fatalf("HookAgentArgs = %v, want [--external-flag]", args)
	}

	var out bytes.Buffer
	code, err := mgr.ExecCommand(ctx, "calendar", "today", nil, "", nil, &out, nil)
	if err != nil || code != 0 || strings.TrimSpace(out.String()) != "cal-today" {
		t.Fatalf("ExecCommand(calendar today) code=%d err=%v out=%q", code, err, out.String())
	}
}

func TestTimeoutBudgetClamping(t *testing.T) {
	if got := TimeoutBudget(MethodDescribe, nil); got != 2*time.Second {
		t.Fatalf("describe default = %v, want 2s", got)
	}
	if got := TimeoutBudget(MethodDescribe, map[string]int{"describe_ms": 99999}); got != 5*time.Second {
		t.Fatalf("describe max clamp = %v, want 5s", got)
	}
	if got := TimeoutBudget(MethodHookClaudeArgs, nil); got != 1*time.Second {
		t.Fatalf("claude_args alias default = %v, want 1s", got)
	}
	if got := TimeoutBudget(MethodHookWatchdogTick, map[string]int{"watchdog_tick_ms": 25000}); got != 25*time.Second {
		t.Fatalf("watchdog_tick override = %v, want 25s", got)
	}
	if got := TimeoutBudget(MethodHookWatchdogTick, map[string]int{"watchdog_tick_ms": 99999}); got != 30*time.Second {
		t.Fatalf("watchdog_tick max clamp = %v, want 30s", got)
	}
	if got := TimeoutBudget(MethodCommandExec, map[string]int{"command_exec_ms": 500000}); got != 300*time.Second {
		t.Fatalf("command_exec max clamp = %v, want 300s", got)
	}
}

func TestDiscoverySecurityChecks(t *testing.T) {
	home := t.TempDir()
	pdir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeExec := func(path string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Explicitly chmod so umask doesn't mask writable bits when testing rejection.
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Valid direct executable
	writeExec(filepath.Join(pdir, "alpha"), 0o755)
	// 2. Valid directory plugin with `run` + `plugin.json`
	writeExec(filepath.Join(pdir, "beta-dir", "run"), 0o700)
	if err := os.WriteFile(filepath.Join(pdir, "beta-dir", "plugin.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// 3. Valid contained symlink inside plugins/ (_shared is ignored as a plugin entry)
	targetBin := filepath.Join(pdir, "_shared", "gamma-bin")
	writeExec(targetBin, 0o755)
	if err := os.Symlink(targetBin, filepath.Join(pdir, "gamma_link")); err != nil {
		t.Fatal(err)
	}
	// 3b. Rejected: top-level symlink escaping outside plugins/
	outsideBin := filepath.Join(t.TempDir(), "escape-bin")
	writeExec(outsideBin, 0o755)
	if err := os.Symlink(outsideBin, filepath.Join(pdir, "escape_link")); err != nil {
		t.Fatal(err)
	}
	// 3c. Rejected: directory plugin whose entrypoint symlink escapes the plugin dir
	if err := os.MkdirAll(filepath.Join(pdir, "escape-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetBin, filepath.Join(pdir, "escape-dir", "plugin")); err != nil {
		t.Fatal(err)
	}
	// 4. Ignored dotfiles / underscore files (no warning)
	writeExec(filepath.Join(pdir, "_disabled"), 0o755)
	writeExec(filepath.Join(pdir, ".hidden"), 0o755)
	// 5. Rejected: invalid name
	writeExec(filepath.Join(pdir, "BadName"), 0o755)
	// 6. Rejected: group-writable executable
	writeExec(filepath.Join(pdir, "writable-group"), 0o775)
	// 7. Rejected: world-writable executable
	writeExec(filepath.Join(pdir, "writable-world"), 0o757)
	// 8. Rejected: non-executable file
	writeExec(filepath.Join(pdir, "no-exec"), 0o644)
	// 9. Rejected: group-writable directory plugin
	writeExec(filepath.Join(pdir, "bad-dir", "plugin"), 0o755)
	if err := os.Chmod(filepath.Join(pdir, "bad-dir"), 0o775); err != nil {
		t.Fatal(err)
	}

	found, warnings := Discover(home)
	var gotNames []string
	for _, p := range found {
		gotNames = append(gotNames, p.Name)
	}
	wantNames := []string{"alpha", "beta-dir", "gamma_link"}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("discovered = %v, want %v (warnings=%+v)", gotNames, wantNames, warnings)
	}
	if found[1].StaticManifestPath == "" {
		t.Fatalf("expected StaticManifestPath for beta-dir")
	}

	// Verify ignored entries did not produce warnings, while all 5 invalid ones did.
	warnNames := map[string]string{}
	for _, w := range warnings {
		warnNames[w.Name] = w.Reason
	}
	for _, ignored := range []string{"_disabled", ".hidden", "_shared"} {
		if _, exists := warnNames[ignored]; exists {
			t.Fatalf("ignored entry %q should not produce a warning", ignored)
		}
	}
	for _, rejected := range []string{"BadName", "writable-group", "writable-world", "no-exec", "bad-dir", "escape_link", "escape-dir"} {
		if _, exists := warnNames[rejected]; !exists {
			t.Fatalf("expected security/validation warning for %q, got %+v", rejected, warnNames)
		}
	}

	// 10. Group-writable plugins/ root directory itself must be rejected!
	if err := os.Chmod(pdir, 0o775); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(pdir, 0o755)
	foundBadRoot, warningsBadRoot := Discover(home)
	if len(foundBadRoot) != 0 || len(warningsBadRoot) == 0 {
		t.Fatalf("expected 0 plugins and warning for group-writable plugins dir, got found=%+v warnings=%+v", foundBadRoot, warningsBadRoot)
	}
}

func writeTestPluginScript(t *testing.T, home, name, script string) string {
	t.Helper()
	pdir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(pdir, name)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestManifestCacheAndEnvSanitization(t *testing.T) {
	home := t.TempDir()
	counterFile := filepath.Join(home, "describe-count.txt")
	envDumpFile := filepath.Join(home, "env-dump.txt")

	script := `#!/bin/sh
if [ "$1" = "--curia-plugin-stdio=v1" ]; then
  read -r line
  printf "x" >> "` + counterFile + `"
  env > "` + envDumpFile + `"
  printf '{"v":1,"id":"1","ok":true,"result":{"name":"demo","version":"1.0.0","protocol":"curia.plugin.stdio.v1","hooks":["prompt"],"commands":[{"name":"echo","cli_mode":"passthrough"}]}}\n'
fi
`
	pPath := writeTestPluginScript(t, home, "demo", script)

	// Inject sensitive env vars that MUST NOT leak to plugins (§3.1).
	t.Setenv("CURIA_BRIDGE_TOKEN", "super-secret-bridge")
	t.Setenv("OPENAI_API_KEY", "sk-secret-openai")
	t.Setenv("ARK_API_KEY", "ark-secret")

	mgr := NewManager(home, HostHandlers{})
	mgr.Lang = "en"

	// First sync runs plugin.describe and writes cache.
	recs, warnings := mgr.DiscoverAndSync(context.Background())
	if len(warnings) != 0 || len(recs) != 1 || recs[0].Unhealthy || recs[0].Manifest == nil {
		t.Fatalf("first DiscoverAndSync failed: recs=%+v warnings=%+v", recs, warnings)
	}
	if _, err := os.Stat(ManifestCachePath(home)); err != nil {
		t.Fatalf("manifest cache not created: %v", err)
	}

	// Verify env sanitization.
	envRaw, err := os.ReadFile(envDumpFile)
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envRaw)
	for _, mustHave := range []string{"CURIA_PLUGIN_PROTOCOL=v1", "CURIA_PLUGIN_NAME=demo", "CURIA_LANG=en"} {
		if !strings.Contains(envText, mustHave) {
			t.Fatalf("plugin env missing %q:\n%s", mustHave, envText)
		}
	}
	for _, mustNotHave := range []string{"CURIA_BRIDGE_TOKEN", "super-secret-bridge", "OPENAI_API_KEY", "sk-secret-openai", "ARK_API_KEY"} {
		if strings.Contains(envText, mustNotHave) {
			t.Fatalf("plugin env leaked secret %q!", mustNotHave)
		}
	}

	// Second sync MUST use manifest cache (describe count stays 1).
	recs2, _ := mgr.DiscoverAndSync(context.Background())
	if len(recs2) != 1 || recs2[0].Manifest == nil {
		t.Fatalf("second sync failed: %+v", recs2)
	}
	cntBytes, _ := os.ReadFile(counterFile)
	if len(cntBytes) != 1 {
		t.Fatalf("expected cached manifest to avoid re-running plugin.describe, count=%d", len(cntBytes))
	}

	// Modify executable (size & mtime change) -> invalidates cache and re-runs describe.
	if err := os.WriteFile(pPath, []byte(script+"# updated\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(pPath, future, future)

	recs3, _ := mgr.DiscoverAndSync(context.Background())
	if len(recs3) != 1 || recs3[0].Unhealthy {
		t.Fatalf("third sync failed: %+v", recs3)
	}
	cntBytes, _ = os.ReadFile(counterFile)
	if len(cntBytes) != 2 {
		t.Fatalf("expected cache invalidation on mtime/size change, describe count=%d", len(cntBytes))
	}
}

func TestHooksCallbacksEffectsAndPermissions(t *testing.T) {
	home := t.TempDir()

	// Write a rich POSIX sh stdio plugin exercising all hooks, callbacks, effects, and CLI modes (zero python3).
	shPlugin := `#!/bin/sh
if [ "$1" = "--curia-cli" ]; then
  sub="$2"
  shift 2
  printf 'PASSTHROUGH:%s:%s\n' "$sub" "$*"
  exit 0
fi

IFS= read -r line || exit 1
tmp="${line#*\"id\":\"}"
if [ "$tmp" != "$line" ]; then
  req_id="${tmp%%\"*}"
else
  req_id="1"
fi

case "$line" in
  *'"method":"plugin.describe"'*|*'"method": "plugin.describe"'*)
    printf '{"v":1,"id":"%s","ok":true,"result":{"name":"calrc","version":"1.0.0","protocol":"curia.plugin.stdio.v1","description":"Combined calendar + rc test plugin","hooks":["agent_args","prompt","answer_dialog","reported","remind_check","daily_context","watchdog_tick"],"commands":[{"name":"today","summary":"Show today","cli_mode":"passthrough"},{"name":"ping","summary":"RPC ping","cli_mode":"rpc"}],"permissions":["reminders:read","reminders:move_secretary","alerts:raise","log:lifecycle","mux:answer_dialog"],"host_callbacks":true}}\n' "$req_id"
    ;;
  *'"method":"hook.agent_args"'*|*'"method": "hook.agent_args"'*)
    printf '{"v":1,"id":"%s","ok":true,"result":{"args":["--rc"]}}\n' "$req_id"
    ;;
  *'"method":"hook.prompt"'*|*'"method": "hook.prompt"'*)
    printf '{"v":1,"id":"%s","ok":true,"result":{"text":"Use calendar plugin for OOO."}}\n' "$req_id"
    ;;
  *'"method":"hook.answer_dialog"'*|*'"method": "hook.answer_dialog"'*)
    tgt=$(printf '%s\n' "$line" | sed -n 's/.*"target"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
    printf '{"v":1,"id":"%s","ok":true,"result":{"handled":true,"keys":["Enter"]},"effects":[{"type":"mux.send_keys","target":"%s","keys":["Enter"]},{"type":"mux.send_keys","target":"other:99","keys":["C-c"]}]}\n' "$req_id" "$tgt"
    ;;
  *'"method":"hook.reported"'*|*'"method": "hook.reported"'*)
    printf '{"v":1,"id":"%s","ok":true,"result":{},"effects":[{"type":"log.lifecycle","line":"reported-hook-fired"}]}\n' "$req_id"
    ;;
  *'"method":"hook.remind_check"'*|*'"method": "hook.remind_check"'*)
    printf '{"v":1,"id":"%s","ok":true,"result":{"notes":["Conflicts with OOO"]},"effects":[{"type":"alerts.raise","message":"should be rejected","key":"bad"}]}\n' "$req_id"
    ;;
  *'"method":"hook.daily_context"'*|*'"method": "hook.daily_context"'*)
    printf '{"v":1,"id":"%s","ok":true,"result":{"text":"10:00 Design Review"}}\n' "$req_id"
    ;;
  *'"method":"hook.watchdog_tick"'*|*'"method": "hook.watchdog_tick"'*)
    printf '{"v":1,"cb_id":"cb-1","call":"host.reminders.list","params":{}}\n'
    IFS= read -r cb_reply || exit 1
    rem_count=$(printf '%s\n' "$cb_reply" | tr ',' '\n' | grep -c '"id"[[:space:]]*:' || true)
    printf '{"v":1,"id":"%s","ok":true,"result":{"summary":"checked %s reminders"},"effects":[{"type":"reminders.move_secretary","id":"rem-sec","new_due":"2026-12-27T09:00:00Z","reason":"OOO"},{"type":"reminders.move_secretary","id":"rem-worker","new_due":"2026-12-27T09:00:00Z","reason":"forged"},{"type":"alerts.raise","message":"Deferred rem-sec","key":"ooo-rem-sec"},{"type":"log.lifecycle","line":"calendar watchdog ok"}]}\n' "$req_id" "$rem_count"
    ;;
  *'"method":"command.exec"'*|*'"method": "command.exec"'*)
    sub=$(printf '%s\n' "$line" | sed -n 's/.*"subcommand"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
    argv_raw=$(printf '%s\n' "$line" | sed -n 's/.*"argv"[[:space:]]*:[[:space:]]*\[\([^]]*\)\].*/\1/p' | tr -d '" ')
    printf '{"v":1,"id":"%s","ok":true,"result":{"exit_code":0,"stdout":"RPC:%s:%s\\n","stderr":""}}\n' "$req_id" "$sub" "$argv_raw"
    ;;
esac
`
	writeTestPluginScript(t, home, "calrc", shPlugin)

	// Write config.json granting permissions (deliberately OMIT alerts:raise first? No, grant all except test unauthorized separately)
	cfgData := map[string]any{
		"language": "en",
		"plugin_permissions": map[string][]string{
			"calrc": {
				PermRemindersRead,
				PermRemindersMoveSecretary,
				PermAlertsRaise,
				PermLogLifecycle,
				PermMuxAnswerDialog,
			},
		},
	}
	b, _ := json.Marshal(cfgData)
	if err := os.WriteFile(filepath.Join(home, "config.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var alerts []string
	var movedReminders []string
	var lifecycleLines []string
	var muxSends []string
	var warnings []string

	mgr := NewManager(home, HostHandlers{
		ListReminders: func(ctx context.Context) ([]map[string]any, error) {
			return []map[string]any{
				{"id": "rem-sec", "target": "secretary"},
				{"id": "rem-worker", "target": "w-backend"},
			}, nil
		},
		LookupReminderTarget: func(ctx context.Context, id string) (string, error) {
			if id == "rem-sec" {
				return "secretary", nil
			}
			return "w-backend", nil
		},
		RaiseAlert: func(ctx context.Context, message, key string) error {
			mu.Lock()
			alerts = append(alerts, key+":"+message)
			mu.Unlock()
			return nil
		},
		MoveSecretaryRemind: func(ctx context.Context, id, newDue, reason string) error {
			mu.Lock()
			movedReminders = append(movedReminders, id)
			mu.Unlock()
			return nil
		},
		LogLifecycle: func(ctx context.Context, line string) error {
			mu.Lock()
			lifecycleLines = append(lifecycleLines, line)
			mu.Unlock()
			return nil
		},
		SendMuxKeys: func(ctx context.Context, target string, keys []string) error {
			mu.Lock()
			muxSends = append(muxSends, target+":"+strings.Join(keys, ","))
			mu.Unlock()
			return nil
		},
		OnWarning: func(pluginName, msg string) {
			mu.Lock()
			warnings = append(warnings, pluginName+":"+msg)
			mu.Unlock()
		},
	})

	ctx := context.Background()

	// 1. hook.agent_args
	args := mgr.HookAgentArgs(ctx, map[string]any{"who": map[string]any{"role": "secretary"}})
	if !reflect.DeepEqual(args, []string{"--rc"}) {
		t.Fatalf("HookAgentArgs = %v, want [--rc]", args)
	}

	// 2. hook.prompt
	prompts := mgr.HookPrompt(ctx, map[string]any{})
	if len(prompts) != 1 || !strings.Contains(prompts[0], "calendar") {
		t.Fatalf("HookPrompt = %v", prompts)
	}

	// 3. hook.answer_dialog (valid target sent; forged other:99 rejected!)
	handled, keys, who := mgr.HookAnswerDialog(ctx, map[string]any{"target": "curia:0.0", "screen": "Enable RC?"})
	if !handled || who != "calrc" || !reflect.DeepEqual(keys, []string{"Enter"}) {
		t.Fatalf("HookAnswerDialog = (%v, %v, %q)", handled, keys, who)
	}
	if !reflect.DeepEqual(muxSends, []string{"curia:0.0:Enter"}) {
		t.Fatalf("muxSends = %v, want only [curia:0.0:Enter]", muxSends)
	}

	// 4. hook.reported
	mgr.HookReported(ctx, map[string]any{"type": "DONE"})
	if len(lifecycleLines) != 1 || lifecycleLines[0] != "reported-hook-fired" {
		t.Fatalf("hook.reported lifecycleLines = %v", lifecycleLines)
	}

	// 5. hook.remind_check (notes returned, but alerts.raise effect MUST be rejected!)
	notes := mgr.HookRemindCheck(ctx, map[string]any{"reminder": map[string]any{"id": "r1"}})
	if !reflect.DeepEqual(notes, []string{"Conflicts with OOO"}) {
		t.Fatalf("HookRemindCheck = %v", notes)
	}
	if len(alerts) != 0 {
		t.Fatalf("remind_check must be read-only, yet alerts were raised: %v", alerts)
	}

	// 6. hook.daily_context
	daily := mgr.HookDailyContext(ctx, map[string]any{"source": "session_start"})
	if !reflect.DeepEqual(daily, []string{"10:00 Design Review"}) {
		t.Fatalf("HookDailyContext = %v", daily)
	}

	// 7. hook.watchdog_tick (callback host.reminders.list + rem-sec moved + rem-worker REJECTED!)
	ticks := mgr.HookWatchdogTick(ctx, map[string]any{"now_iso": "2026-12-26T10:00:00Z"})
	if len(ticks) != 1 || ticks[0].Error != "" || ticks[0].Summary != "checked 2 reminders" {
		t.Fatalf("HookWatchdogTick = %+v", ticks)
	}
	if !reflect.DeepEqual(movedReminders, []string{"rem-sec"}) {
		t.Fatalf("movedReminders = %v, want only [rem-sec] (rem-worker must be rejected)", movedReminders)
	}
	if len(alerts) != 1 || alerts[0] != "ooo-rem-sec:Deferred rem-sec" {
		t.Fatalf("watchdog alerts = %v", alerts)
	}

	// 8. CLI passthrough command
	var outBuf, errBuf bytes.Buffer
	code, err := mgr.ExecCommand(ctx, "calrc", "today", []string{"--tz", "UTC"}, "", nil, &outBuf, &errBuf)
	if err != nil || code != 0 || strings.TrimSpace(outBuf.String()) != "PASSTHROUGH:today:--tz UTC" {
		t.Fatalf("passthrough ExecCommand: code=%d err=%v out=%q", code, err, outBuf.String())
	}

	// 9. CLI rpc command
	outBuf.Reset()
	code, err = mgr.ExecCommand(ctx, "calrc", "ping", []string{"a", "b"}, "", nil, &outBuf, &errBuf)
	if err != nil || code != 0 || strings.TrimSpace(outBuf.String()) != "RPC:ping:a,b" {
		t.Fatalf("rpc ExecCommand: code=%d err=%v out=%q", code, err, outBuf.String())
	}
}

func TestUnauthorizedPermissionAndCircuitBreaker(t *testing.T) {
	home := t.TempDir()

	// Plugin that succeeds on describe, then fails every watchdog_tick.
	flakyScript := `#!/bin/sh
read -r line
case "$line" in
  *"plugin.describe"*)
    printf '{"v":1,"id":"1","ok":true,"result":{"name":"flaky","version":"1.0.0","protocol":"curia.plugin.stdio.v1","hooks":["watchdog_tick"],"permissions":["alerts:raise"]}}\n'
    ;;
  *)
    printf '{"v":1,"id":"1","ok":false,"error":{"code":"UPSTREAM_ERROR","message":"boom"}}\n'
    ;;
esac
`
	writeTestPluginScript(t, home, "flaky", flakyScript)

	fakeNow := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	mgr := NewManager(home, HostHandlers{})
	mgr.Now = func() time.Time { return fakeNow }

	// Run 5 consecutive failing watchdog ticks -> trips circuit breaker!
	for i := 1; i <= CircuitBreakerThreshold; i++ {
		res := mgr.HookWatchdogTick(context.Background(), map[string]any{"now_iso": fakeNow.Format(time.RFC3339)})
		if len(res) != 1 || res[0].Error == "" || res[0].Skipped {
			t.Fatalf("tick %d: got %+v", i, res)
		}
	}

	st := mgr.CircuitStatus("flaky")
	if !st.Open || st.ConsecutiveFailures != CircuitBreakerThreshold {
		t.Fatalf("expected open circuit after %d failures, got %+v", CircuitBreakerThreshold, st)
	}

	// 6th tick during cooldown MUST be skipped without invoking plugin.
	res := mgr.HookWatchdogTick(context.Background(), map[string]any{})
	if len(res) != 1 || !res[0].Skipped {
		t.Fatalf("expected skipped tick while circuit open, got %+v", res)
	}

	// Advance clock past 5 min cooldown -> circuit closes and attempts again.
	fakeNow = fakeNow.Add(CircuitBreakerCooldown + time.Second)
	if mgr.CircuitStatus("flaky").Open {
		t.Fatalf("expected circuit closed after cooldown")
	}
}

func TestTimeoutEnforcementKillsProcessGroup(t *testing.T) {
	home := t.TempDir()
	slowScript := `#!/bin/sh
if [ "$1" = "--curia-cli" ]; then
  sleep 30
  exit 0
fi
read -r line
case "$line" in
  *"plugin.describe"*)
    printf '{"v":1,"id":"1","ok":true,"result":{"name":"slow","version":"1.0.0","protocol":"curia.plugin.stdio.v1","hooks":["agent_args"],"commands":[{"name":"hang","cli_mode":"passthrough"}],"timeout_overrides":{"agent_args_ms":150,"command_exec_ms":200}}}\n'
    ;;
  *)
    sleep 30
    ;;
esac
`
	writeTestPluginScript(t, home, "slow", slowScript)

	mgr := NewManager(home, HostHandlers{})
	recs, _ := mgr.DiscoverAndSync(context.Background())
	if len(recs) != 1 || recs[0].Manifest == nil {
		t.Fatalf("DiscoverAndSync failed: %+v", recs)
	}

	start := time.Now()
	_, err := mgr.Invoke(context.Background(), recs[0].Plugin, recs[0].Manifest, MethodHookAgentArgs, map[string]any{})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got err=%v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout kill took too long: %v", elapsed)
	}

	// Passthrough command timeout returns exit code 124 (§5.1).
	code, err := mgr.ExecCommand(context.Background(), "slow", "hang", nil, "", nil, nil, nil)
	if code != 124 || err == nil {
		t.Fatalf("expected exit 124 on passthrough timeout, got code=%d err=%v", code, err)
	}
}

func TestLargeStderrDoesNotDeadlock(t *testing.T) {
	home := t.TempDir()
	// Write 256 KiB (>128 KiB Linux pipe buffer, >64 KiB MaxStderrBytes) to stderr before responding (pure POSIX sh).
	shPlugin := `#!/bin/sh
IFS= read -r line || exit 1
tmp="${line#*\"id\":\"}"
if [ "$tmp" != "$line" ]; then
  req_id="${tmp%%\"*}"
else
  req_id="1"
fi
case "$line" in
  *"plugin.describe"*)
    printf '{"v":1,"id":"%s","ok":true,"result":{"name":"noisy","version":"1.0.0","protocol":"curia.plugin.stdio.v1","hooks":["prompt"]}}\n' "$req_id"
    exit 0
    ;;
esac
c="EEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEE"
c="$c$c"; c="$c$c"; c="$c$c"; c="$c$c"; c="$c$c"
c="$c$c"; c="$c$c"; c="$c$c"; c="$c$c"; c="$c$c"
i=0
while [ "$i" -lt 8 ]; do
  printf '%s' "$c" >&2
  i=$((i + 1))
done
printf '{"v":1,"id":"%s","ok":true,"result":{"text":"survived-256k-stderr"}}\n' "$req_id"
`
	writeTestPluginScript(t, home, "noisy", shPlugin)

	mgr := NewManager(home, HostHandlers{})
	recs, _ := mgr.DiscoverAndSync(context.Background())
	if len(recs) != 1 || recs[0].Manifest == nil {
		t.Fatalf("DiscoverAndSync failed: %+v", recs)
	}

	start := time.Now()
	res, err := mgr.Invoke(context.Background(), recs[0].Plugin, recs[0].Manifest, MethodHookPrompt, map[string]any{})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Invoke with 256 KiB stderr failed: %v (elapsed=%v)", err, elapsed)
	}
	if !res.Response.OK || !strings.Contains(string(res.Response.Result), "survived-256k-stderr") {
		t.Fatalf("unexpected response: %+v", res.Response)
	}
	if len(res.Stderr) != MaxStderrBytes {
		t.Fatalf("expected captured stderr capped at %d bytes, got %d", MaxStderrBytes, len(res.Stderr))
	}
}

func TestOversizedStdoutFailsFastWithoutTimeout(t *testing.T) {
	home := t.TempDir()
	// Emit a 5 MiB frame (> 4 MiB MaxFrameBytes) on stdout and then sleep; host must kill immediately (pure POSIX sh).
	shPlugin := `#!/bin/sh
IFS= read -r line || exit 1
tmp="${line#*\"id\":\"}"
if [ "$tmp" != "$line" ]; then
  req_id="${tmp%%\"*}"
else
  req_id="1"
fi
case "$line" in
  *"plugin.describe"*)
    printf '{"v":1,"id":"%s","ok":true,"result":{"name":"huge","version":"1.0.0","protocol":"curia.plugin.stdio.v1","hooks":["prompt"]}}\n' "$req_id"
    exit 0
    ;;
esac
c="AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
c="$c$c"; c="$c$c"; c="$c$c"; c="$c$c"; c="$c$c"
c="$c$c"; c="$c$c"; c="$c$c"; c="$c$c"; c="$c$c"
c="$c$c"
printf '{"v":1,"id":"%s","ok":true,"result":{"text":"' "$req_id"
i=0
while [ "$i" -lt 80 ]; do
  printf '%s' "$c" || exit 0
  i=$((i + 1))
done
printf '"}}\n' || exit 0
sleep 10
`
	writeTestPluginScript(t, home, "huge", shPlugin)

	mgr := NewManager(home, HostHandlers{})
	recs, _ := mgr.DiscoverAndSync(context.Background())
	if len(recs) != 1 || recs[0].Manifest == nil {
		t.Fatalf("DiscoverAndSync failed: %+v", recs)
	}

	start := time.Now()
	_, err := mgr.Invoke(context.Background(), recs[0].Plugin, recs[0].Manifest, MethodHookPrompt, map[string]any{})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected frame size error for 5 MiB stdout")
	}
	if !strings.Contains(err.Error(), "exceeds max size") {
		t.Fatalf("expected frame size error, got: %v", err)
	}
	// Default hook.prompt timeout is 2s; failing fast should complete well under 1.5s.
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("oversized stdout took too long (likely waited for timeout): %v", elapsed)
	}
}

func TestBackgroundGrandchildReapedOnNormalExit(t *testing.T) {
	home := t.TempDir()
	pidFile1 := filepath.Join(home, "grandchild-detached.pid")
	pidFile2 := filepath.Join(home, "grandchild-stderr.pid")
	script := `#!/bin/sh
read -r line
case "$line" in
  *"plugin.describe"*)
    printf '{"v":1,"id":"1","ok":true,"result":{"name":"spawner","version":"1.0.0","protocol":"curia.plugin.stdio.v1","hooks":["prompt"]}}\n'
    ;;
  *)
    sleep 30 >/dev/null 2>&1 &
    echo $! > "` + pidFile1 + `"
    sleep 30 >/dev/null &
    echo $! > "` + pidFile2 + `"
    printf '{"v":1,"id":"1","ok":true,"result":{"text":"ok"}}\n'
    ;;
esac
`
	writeTestPluginScript(t, home, "spawner", script)

	mgr := NewManager(home, HostHandlers{})
	recs, _ := mgr.DiscoverAndSync(context.Background())
	if len(recs) != 1 || recs[0].Manifest == nil {
		t.Fatalf("DiscoverAndSync failed: %+v", recs)
	}

	start := time.Now()
	res, err := mgr.Invoke(context.Background(), recs[0].Plugin, recs[0].Manifest, MethodHookPrompt, map[string]any{})
	elapsed := time.Since(start)
	if err != nil || !res.Response.OK {
		t.Fatalf("Invoke failed: err=%v res=%+v (elapsed=%v)", err, res, elapsed)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("Invoke waited too long for FD-holding grandchild: %v", elapsed)
	}

	for _, pf := range []string{pidFile1, pidFile2} {
		rawPID, err := os.ReadFile(pf)
		if err != nil {
			t.Fatalf("grandchild pid file %s missing: %v", pf, err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if err != nil || pid <= 0 {
			t.Fatalf("invalid grandchild pid %q: %v", string(rawPID), err)
		}
		alive := true
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if !processAliveNonZombie(pid) {
				alive = false
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if alive {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("background grandchild pid %d (%s) survived after plugin exit", pid, pf)
		}
	}
}

// processAliveNonZombie reports whether pid exists and is not a zombie ('Z') or dead ('X') process.
// Containers without a PID 1 reaper leave SIGKILLed orphan grandchildren as zombies where
// syscall.Kill(pid, 0) still returns nil on Linux.
func processAliveNonZombie(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	if runtime.GOOS == "linux" {
		raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			return false
		}
		if idx := bytes.LastIndexByte(raw, ')'); idx >= 0 && idx+2 < len(raw) {
			state := raw[idx+2]
			if state == 'Z' || state == 'X' {
				return false
			}
		}
	}
	return true
}

func TestMoveSecretaryFailClosedAndZeroValueManager(t *testing.T) {
	// Zero-value &Manager{} must not panic on circuit breaker writes.
	zeroMgr := &Manager{}
	zeroMgr.recordWatchdogFailure("demo", "err")
	zeroMgr.recordWatchdogSuccess("demo")
	if st := zeroMgr.CircuitStatus("demo"); st.Open || st.ConsecutiveFailures != 0 {
		t.Fatalf("unexpected zero-value manager circuit state: %+v", st)
	}

	// EffectRemindersMoveSecretary without LookupReminderTarget and empty Target MUST be rejected.
	var moved bool
	mgr := &Manager{
		GrantedPermissions: map[string][]string{
			"cal": {PermRemindersMoveSecretary},
		},
		Handlers: HostHandlers{
			MoveSecretaryRemind: func(ctx context.Context, id, newDue, reason string) error {
				moved = true
				return nil
			},
		},
	}
	manifest := &Manifest{
		Name:        "cal",
		Permissions: []string{PermRemindersMoveSecretary},
	}
	applied, rejected := mgr.applyEffects(
		context.Background(),
		"cal",
		manifest,
		MethodHookWatchdogTick,
		"",
		[]Effect{{Type: EffectRemindersMoveSecretary, ID: "r-unverified", NewDue: "2026-12-27T09:00:00Z"}},
	)
	if moved || len(applied) != 0 || len(rejected) != 1 {
		t.Fatalf("expected fail-closed rejection when LookupReminderTarget is nil and Target is empty; moved=%v applied=%+v rejected=%+v", moved, applied, rejected)
	}
}
