# Curia Built-in Agents Boundary & External Plugin Stdio Protocol Contract (`v1`)

> **Status**: Frozen (Pure-Go built-in core agents + language-agnostic external plugin contract)  
> **Contract ID**: `curia.plugin.stdio.v1`  
> **Source of Truth**: `internal/plugins/`, `internal/agents/`

---

## 1. Boundary: 4 Built-in Core Agents vs. External Plugins

To achieve `<10ms` CLI startup with zero dynamic interpreter overhead while preserving an open, language-agnostic ecosystem:

### 1.1 The 4 Built-in Core Agents (Compiled into `curia` Binary)
The 4 public core coding agents are compiled directly into the Go `curia` binary with a unified internal `Agent` interface (`internal/agents/`):

| Agent ID | Family / Runtime | External Hook Protocol | Transcript & Usage Source | Statusline | Interrupt Key | Concurrency / Preflight Guards |
|---|---|---|---|---|---|---|
| `claude` | Native Claude Code | Per-worker `settings.json` (`SessionStart`, `PreToolUse`, `PostToolUse`, `PermissionRequest`, `Notification`, `Stop`, `StopFailure`) | `$CLAUDE_CONFIG_DIR/projects/<enc>/<sid>.jsonl` | Native | `Escape` | Native `modelSettings` `[1m]` auto-compact window |
| `agy` | Antigravity CLI | Global `$AGY_CONFIG_DIR/hooks.json` group `"curia-worker"` (`SessionStart`, `PreInvocation`, `Stop`) | `$AGY_DATA_DIR/brain/<sid>/.system_generated/logs/transcript.jsonl` (+ `transcript_full.jsonl`) & `conversations/<sid>.db` (SQLite WAL protobuf) | Custom `curia statusline` (2-line ANSI) | `C-c` | `agy_max_running` (default 4); OAuth/settings/API key check; `agy usage --json` 120s cache |
| `codex` | OpenAI Codex CLI | Global `$CODEX_HOME/hooks.json` (`SessionStart`, `UserPromptSubmit`, `Stop`) | `$CODEX_HOME/sessions/*/*/*/rollout-*-<sid>.jsonl` | Native footer | `Escape` | Checks `auth.json` / `OPENAI_API_KEY` / `model_provider`; auto-answers trust & resume-dir dialogs |
| `cursor` | Cursor Agent (`agent`) | Global `~/.cursor/hooks.json` (`sessionStart`, `beforeSubmitPrompt`, `stop`) | `~/.cursor/chats/<md5(cwd)>/<sid>` (+ `reports/<w>.log`) | Native bottom bar | `C-c` | `cursor_max_running` (half cores); `nice -n 10`; `agent --list-models` + probe cache; fallback model `gpt-5.6-sol-high` |

**Built-in Agent Invariants**:
- All 4 built-in agents MUST support: availability/lacking check, preflight, spawn & resume command construction, hook install/dispatch, dialog detection/auto-answer, idle/stall signal extraction, model catalog/switching, and remote execution (where applicable, e.g. `agy`).
- Built-in agents MUST NOT require external plugin processes on hot paths.

### 1.2 External Plugins (`~/.curia/plugins/<name>`)
Everything outside the 4 built-in core agents — including custom/private model-gateway agent adapters and integrations such as `telegram`, `calendar`, `rc`, and community extensions — runs as an **isolated external executable** communicating over **JSON over stdio**.
- **Language-agnostic**: Any executable binary or script (Go, Rust, Python, Node, shell, etc.) with execute permission (`+x`).
- **On-demand invocation**: Plugins are NOT loaded on unrelated hot paths (`statusline`, `report` when no plugin subscribes to `reported`, `watch`, `status`).

---

## 2. Plugin Discovery & Directory Layout

### 2.1 Discovery Rules
Curia discovers enabled plugins under `$CURIA_HOME/plugins/` (default `~/.curia/plugins/`):
1. `<CURIA_HOME>/plugins/<name>` — directly executable file or symlink to an executable (`name` matches `^[a-z0-9][a-z0-9_-]{0,63}$`; entries starting with `_` or `.` are ignored).
2. `<CURIA_HOME>/plugins/<name>/plugin` (or `<name>/run`) — executable entrypoint inside a plugin directory (with optional sibling `plugin.json` static manifest cache).
- **Security check on discovery (MUST)**:
  - Reject plugins writable by group or others (`mode & 0o022 != 0`).
  - Verify plugin directory/file is owned by current UID (or root).
  - Never `exec()` plugin source code inside the `curia` daemon process.

### 2.2 Manifest Caching (`describe`)
To avoid spawning plugins on every CLI invocation:
- When a plugin is installed/enabled or its executable `(mtime_ns, size)` changes, `curia` invokes the plugin once with `method: "plugin.describe"` and caches the returned manifest in `$CURIA_HOME/cache/plugins-manifest.json`.
- Only plugins whose cached `hooks` list includes a given hook are spawned when that hook fires.

---

## 3. JSON over Stdio Wire Protocol (`curia.plugin.stdio.v1`)

### 3.1 Process Execution & Framing
- **Invocation**: Host spawns `<plugin_exec> --curia-plugin-stdio=v1` (with `stdin`, `stdout`, `stderr` pipes).
- **Environment passed to plugin**:
  - `CURIA_PLUGIN_PROTOCOL=v1`
  - `CURIA_PLUGIN_NAME=<name>`
  - `CURIA_HOME=<abs state dir>`
  - `CURIA_LANG=<zh|en>`
  - Standard user `HOME`, `PATH`, `TMPDIR`, `LANG`/`LC_*`.
  - **MUST NOT pass** `daemon.token`, `CURIA_BRIDGE_TOKEN`, or other plugins' secret files.
- **Framing**: NDJSON (one UTF-8 JSON object per `\n` on `stdin` and `stdout`).
  - `stderr` is captured exclusively for diagnostic logging (never parsed as protocol frames; MUST be token-scrubbed by plugins).
  - Max single frame size: **`4 MiB`** (`4,194,304` bytes).
- **Execution modes**:
  - **One-shot mode (default)**: Host writes 1 request JSON line to `stdin`, closes `stdin` (or keeps open if plugin declares `host_callbacks`), reads response JSON line(s) until terminal response, then waits for process exit.
  - **CLI passthrough mode (`command` invocation)**: For interactive or large-binary CLI subcommands (e.g. `curia plugin telegram send` with 50 MiB attachments), host invokes `method: "command.exec"` OR spawns `<plugin_exec> --curia-cli <subcommand> <args...>` directly inheriting `stdin`/`stdout`/`stderr` when the manifest declares `"cli_mode": "passthrough"`.

### 3.2 Message Envelopes

**Host → Plugin Request**:
```json
{
  "v": 1,
  "id": "1",
  "method": "plugin.describe | hook.agent_args | hook.prompt | hook.answer_dialog | hook.reported | hook.remind_check | hook.daily_context | hook.watchdog_tick | command.exec",
  "params": {}
}
```

**Plugin → Host Terminal Response**:
```json
{
  "v": 1,
  "id": "1",
  "ok": true,
  "result": {},
  "effects": []
}
```
Or on error:
```json
{
  "v": 1,
  "id": "1",
  "ok": false,
  "error": {
    "code": "CONFIG_MISSING | PERMISSION_DENIED | INVALID_ARGS | RATE_LIMITED | UPSTREAM_ERROR | INTERNAL_ERROR",
    "message": "<human-readable, secret-scrubbed message>"
  }
}
```

### 3.3 Bidirectional Host Callbacks (Optional, Permission-Gated)
Plugins that declare `"host_callbacks": true` and request explicit permissions in `plugin.describe` may emit callback requests on `stdout` before their terminal response:

**Plugin → Host Callback**:
```json
{ "v": 1, "cb_id": "cb-1", "call": "host.reminders.list", "params": {} }
```
**Host → Plugin Callback Reply**:
```json
{ "v": 1, "cb_id": "cb-1", "ok": true, "result": { "reminders": [...] } }
```

---

## 4. Method & Hook Specifications (100% Parity with Existing Plugins)

### 4.1 `plugin.describe` (Manifest Handshake)
- **Params**: `{"curia_version": "v1", "lang": "zh|en"}`
- **Result**:
  ```json
  {
    "name": "calendar",
    "version": "1.0.0",
    "protocol": "curia.plugin.stdio.v1",
    "description": "Calendar OOO sync and reminder deferral",
    "hooks": ["prompt", "remind_check", "daily_context", "watchdog_tick"],
    "commands": [
      {"name": "today", "summary": "Show today's events", "cli_mode": "passthrough"},
      {"name": "check", "summary": "Run OOO conflict check", "cli_mode": "passthrough"}
    ],
    "permissions": ["reminders:read", "reminders:move_secretary", "alerts:raise", "log:lifecycle"],
    "host_callbacks": true,
    "timeout_overrides": {
      "watchdog_tick_ms": 15000
    },
    "widgets": [
      {
        "id": "remote-hosts",
        "title": "Remote Hosts",
        "slots": ["sidebar", "statusbar"],
        "command": "check",
        "args": ["--widget-json"],
        "refresh_seconds": 60,
        "timeout_ms": 10000
      }
    ]
  }
  ```

### 4.4 Declarative Workbench UI Widgets (Optional, Zero-JS Sandbox)
Plugins may optionally declare safe, declarative UI widgets in `plugin.describe` (`widgets` array) and mirror them in static `plugin.json`. Legacy plugins without `widgets` continue to work with zero changes.

**Manifest `widgets[]` item schema**:
- `id` *(required, `^[a-z0-9][a-z0-9_-]{0,63}$`)*: plugin-scoped widget identifier.
- `title` *(required, string)*: display title for cards and popovers.
- `slots` *(optional, string[])* / `slot` *(optional, string)*: supported Workbench mount points:
  - `"sidebar"` — Right Inspector card.
  - `"statusbar"` — Compact bottom statusbar pill with expandable detail popover.
  - Defaults to `["sidebar"]` when omitted.
- `command` *(required, string)*: plugin subcommand executed via `command.exec` (e.g. `"check"`).
- `args` *(optional, string[])*: arguments passed in `params.argv` (e.g. `["--widget-json"]`).
- `refresh_seconds` *(optional, int)*: recommended background refresh interval in seconds. Host enforces a safety floor of **`>= 15s`** (default `60s`, max `3600s`).
- `timeout_ms` *(optional, int)*: per-refresh timeout budget in milliseconds. Host clamps to **`1000..30000 ms`** (default `10000 ms`).

**Declarative Widget JSON Payload (`command.exec` `result.stdout`)**:
When refreshed, the daemon invokes `method: "command.exec"` with `{"subcommand": widget.command, "argv": widget.args}` inside the same sanitized plugin sandbox. `result.stdout` MUST be a single UTF-8 JSON object conforming to the declarative schema:
```json
{
  "title": "Remote Hosts",
  "subtitle": "2/2 online",
  "status": "ok",
  "badge": "2/2 online",
  "summary": "dev-box 12% · 25%",
  "statusbar": {
    "text": "dev-box 12% · 25%",
    "status": "ok",
    "tooltip": "dev-box: CPU 12.5%, Mem 25%"
  },
  "metrics": [
    { "label": "Average Load", "value": "0.35", "status": "ok" }
  ],
  "items": [
    {
      "id": "dev-box",
      "title": "dev-box",
      "subtitle": "up 7d 12h",
      "status": "ok",
      "badge": "ONLINE",
      "metrics": [
        { "label": "Load", "value": "0.35 / 0.28 / 0.21", "status": "ok" },
        { "label": "CPU", "value": "4c 12.5%", "percent": 12.5, "status": "ok" },
        { "label": "Mem", "value": "4.0G / 16.0G", "percent": 25.0, "status": "ok" },
        { "label": "Disk", "value": "25G / 100G", "percent": 25.0, "status": "ok" }
      ]
    }
  ],
  "empty_text": "No remote hosts configured",
  "error": ""
}
```
- **Allowed `status` tokens**: `"ok"`, `"warn"`, `"error"`, `"offline"`, `"info"`, `"unknown"`.
- **Security & Isolation (MUST)**:
  - Workbench renders all fields strictly as declarative React text/elements — **never** `dangerouslySetInnerHTML`, raw HTML, or plugin-supplied scripts.
  - Daemon caches widget snapshots in memory, deduplicates concurrent refreshes (singleflight), rate-limits manual refreshes, enforces `timeout_ms`, trips a per-widget circuit breaker after `5` consecutive execution failures (`5 min` cooldown), and **never** blocks `/api/state`.
  - Background refreshes run on-demand only when Workbench clients request widgets (zero idle polling when no clients are connected).
  - Daemon endpoints (Bearer-only): `GET /api/plugins/widgets` and `POST /api/plugins/widgets/:plugin/:widgetId/refresh`.

### 4.2 All 8 Hook Methods

| Hook Method | Trigger | Request `params` | Expected `result` | Allowed `effects` |
|---|---|---|---|---|
| `hook.agent_args` *(alias `hook.claude_args`)* | Secretary or worker launch | `{"cfg": {...}, "who": {"role": "secretary"\|"worker", "name"?, "agent", "discuss"?}}` | `{"args": ["--rc"]}` | none |
| `hook.prompt` | Secretary or non-external worker prompt assembly | `{"cfg": {...}, "who": {...}}` | `{"text": "<markdown snippet>"}` | none |
| `hook.answer_dialog` | Startup/resume dialog inspection (replaces `rc` raw tmux scrape) | `{"target": str, "who": {...}, "screen": "<normalized screen>", "raw_screen": "<raw capture-pane -p>"}` | `{"handled": bool, "keys": ["Enter"]}` | `mux.send_keys` (applied by host when `handled=true` and `keys` non-empty) |
| `hook.reported` | Worker submits report (`record_report`) | `{"cfg": {...}, "who": {...}, "type": "DONE\|...", "summary"?: str}` | `{}` (executed asynchronously in Go daemon so hot-path `report` never blocks) | `alerts.raise`, `log.lifecycle` |
| `hook.remind_check` | After `remind` add or move | `{"cfg": {...}, "reminder": ReminderItem}` | `{"notes": ["<advisory line>"]}` | none (strictly read-only) |
| `hook.daily_context` | Secretary `session_start` or `first_sight` of day | `{"cfg": {...}, "source": "session_start"\|"first_sight"}` | `{"text": "<context lines>"}` | none |
| `hook.watchdog_tick` | Daemon scheduler every `60s` (`PLUGIN_TICK_SECS`) | `{"cfg": {...}, "now_iso": "<ISO8601>"}` | `{"summary"?: str}` | `reminders.move_secretary`, `alerts.raise`, `log.lifecycle` |
| `command.exec` | `curia plugin <name> <subcmd> ...` (when `cli_mode == "rpc"`) | `{"subcommand": str, "argv": string[], "stdin_text"?: str}` | `{"exit_code": int, "stdout": str, "stderr": str}` | per declared permissions |

### 4.3 Structured `effects` Directives (Declarative Alternative to Callbacks)
Instead of unrestricted in-process `PluginView` (`cs.*`), plugins return audited `effects` executed by the host ONLY if permitted:
- `{"type": "alerts.raise", "message": str, "key": str}` (requires `alerts:raise`)
- `{"type": "reminders.move_secretary", "id": str, "new_due": str, "reason": str}` (requires `reminders:move_secretary`; host MUST reject any reminder whose `target != "secretary"`)
- `{"type": "log.lifecycle", "line": str}` (requires `log:lifecycle`)
- `{"type": "mux.send_keys", "target": str, "keys": string[]}` (requires `mux:answer_dialog`; valid ONLY during `hook.answer_dialog` for the exact `target` in request)

---

## 5. Timeouts, Error Codes & Permission Model

### 5.1 Strict Timeout Budgets (Host-Enforced)
| Method | Default Timeout | Max Allowed Override | On Timeout |
|---|---:|---:|---|
| `plugin.describe` | `2,000 ms` | `5,000 ms` | `SIGKILL` process group; mark plugin unhealthy |
| `hook.agent_args` | `1,000 ms` | `2,000 ms` | Kill; skip plugin args, log warning |
| `hook.prompt` | `2,000 ms` | `5,000 ms` | Kill; skip plugin prompt, log warning |
| `hook.answer_dialog` | `2,000 ms` | `5,000 ms` | Kill; treat as `handled: false` |
| `hook.reported` | `3,000 ms` (async) | `10,000 ms` | Kill; log warning (never blocks `curia report`) |
| `hook.remind_check` | `3,000 ms` | `10,000 ms` | Kill; omit advisory notes |
| `hook.daily_context` | `5,000 ms` | `15,000 ms` | Kill; omit plugin section |
| `hook.watchdog_tick` | `15,000 ms` | `30,000 ms` | Kill; record watchdog health error |
| `command.exec` / passthrough | `60,000 ms` | `300,000 ms` | `SIGTERM` (2s) → `SIGKILL`; return exit code `124` |

### 5.2 Permission Grants & Least-Privilege Constraints
- **Declared permissions** are validated against `~/.curia/config.json["plugin_permissions"][<name>]` (or approved on `curia plugin enable <name>`).
- **Available permission tokens**:
  - `reminders:read` — allow `host.reminders.list` callback
  - `reminders:move_secretary` — allow deferring secretary-only reminders (never worker reminders)
  - `alerts:raise` — allow raising deduplicated secretary alerts
  - `log:lifecycle` — allow appending lines to `lifecycle.log`
  - `mux:answer_dialog` — allow returning `keys` during `hook.answer_dialog`
  - `network` / `fs:config` — documentary capability markers for user review (`telegram` uses `$CURIA_HOME/telegram.json` mode `0600`; `calendar` uses `$CURIA_HOME/calendar.json` + L3 write guard)
- **Failure Isolation (MUST)**:
  - Any plugin crash (non-zero exit), malformed JSON, unauthorized callback/effect, or timeout MUST be caught, logged with plugin name, and MUST NEVER crash `curia daemon` or block built-in agent workflows.
  - Consecutive failures (`>= 5`) in `hook.watchdog_tick` trip a per-plugin circuit breaker (`5 min` cooldown) surfaced in `curia doctor` and `curia plugin`.

### 5.3 Migration Mapping for Existing Repo Plugins
- **`rc`**: Subscribes to `["agent_args", "answer_dialog"]`, permission `["mux:answer_dialog"]`. Uses `raw_screen` from `hook.answer_dialog` and returns `{"handled": true, "keys": ["Enter"]}` — zero direct `tmux` subprocesses needed.
- **`telegram`**: Subscribes to `["prompt"]`, CLI passthrough commands `["send", "check", "chats"]`. Retains its `0600` `telegram.json`, token scrubbing, anti-TOCTOU single-open file guard, and credential denylist inside the standalone plugin binary/script.
- **`calendar`**: Subscribes to `["prompt", "remind_check", "daily_context", "watchdog_tick"]`, CLI passthrough commands `["today", "range", "ooo", "freebusy", "search", "check", "create"]`, permissions `["reminders:read", "reminders:move_secretary", "alerts:raise", "log:lifecycle"]`. Uses `host.reminders.list` + structured `effects` instead of `cs.*`.
