# Curia Local Control-Plane UDS RPC Protocol Contract (`v1`)

> **Status**: Frozen (Phase 1 Go hot-path CLI ↔ Daemon control plane contract)  
> **Contract ID**: `curia.uds.control-rpc.v1`  
> **Socket Path**: `$CURIA_HOME/daemon.sock` (default `~/.curia/daemon.sock`, POSIX mode `0600`)  
> **Wire Framing**: NDJSON (newline-delimited UTF-8 JSON objects, `\n` terminated, over `AF_UNIX` `SOCK_STREAM`)

---

## 1. Design Goals & Architectural Role

In the Python baseline, every short-lived CLI invocation (`hook`, `report`, `send`, `status`, `queue`, `notice`, `statusline`) cold-starts CPython and recompiles `bin/curia` (~348 ms on EPYC, 500–800 ms on 2-core ThinkPad), and `core/daemon.py` recursively forks `bin/curia` via `_run_cli_action` for 12 lifecycle operations.

In Phase 1+, the single static Go `curia` binary acts as both **UDS server** (inside `curia daemon`) and **UDS client** (for all short-lived CLI commands):
- Cold-start target: **1.5–3 ms P95** over `daemon.sock` with **zero child forks**.
- **Graceful offline fallback**: When `daemon.sock` is absent or unreachable (`ENOENT` / `ECONNREFUSED`), read-only/local commands (`status`, `queue`, `notice`, `statusline`, `report`, `hook`) MAY execute directly against `$CURIA_HOME` files (`registry.json`, `queue.md`, `notices.md`, `umb.db`, `events/`) using the exact same lock semantics (`registry.lock`, `queue.lock`, SQLite WAL), preserving 100% standalone CLI behavior.

---

## 2. Transport, Permissions & Connection Security

1. **Socket path**: `<CURIA_HOME>/daemon.sock`.
   - If `len(path) >= 100` bytes (macOS/Linux `sun_path` safety margin), server MUST fall back to a deterministic per-user runtime path `/tmp/curia-ctl-<uid>-<sha256(real_home)[:16]>.sock` and record the resolved path in `<CURIA_HOME>/daemon.json` under `"control_sock"`.
2. **POSIX permissions (MUST)**:
   - Parent directory `<CURIA_HOME>`: `0700` (or at least no group/other write).
   - Socket file: created with `umask(0o077)` and explicitly `chmod 0600`.
   - Peer credential check (MUST on Linux/macOS): Server SHOULD verify `SO_PEERCRED` (Linux) / `LOCAL_PEERCRED` (macOS/BSD) UID matches `os.Geteuid()`. Reject mismatched UIDs immediately.
   - Because `daemon.sock` is local same-UID `0600`, bearer tokens are NOT required on local control requests (unlike remote TCP/SSH tunnels or HTTP).
3. **Framing & Limits**:
   - Transport: `AF_UNIX` `SOCK_STREAM`.
   - Each frame is a single UTF-8 JSON object terminated by `\n` (0x0A). No unescaped embedded newlines.
   - Maximum single request/response frame size: **`4 MiB`** (`4,194,304` bytes); oversized frames return error code `PAYLOAD_TOO_LARGE` (`-32013`) and close the connection.
   - Idle read timeout for unary calls: **`10s`** (cleared for streaming `watch.subscribe`).
   - Concurrent connection limit: `>= 256` lightweight goroutines; client dials with `200ms` connect timeout before fallback/error.
   - **Connection reuse**: Clients MAY send a single unary request and close, or pipeline multiple requests on one connection using distinct `id` values.

---

## 3. Wire Envelope (JSON-RPC / NDJSON v1)

### 3.1 Request Frame (Client → Daemon)
```json
{
  "v": 1,
  "id": "req-1",
  "method": "<namespace.action>",
  "params": {},
  "ctx": {
    "cwd": "/abs/path",
    "worker": "optional CURIA_WORKER",
    "secretary": false,
    "conv_id": "optional ANTIGRAVITY_CONVERSATION_ID or CURSOR_CONVERSATION_ID",
    "root_conv_id": "optional ANTIGRAVITY_ROOT_CONVERSATION_ID",
    "tmux_pane": "optional TMUX_PANE",
    "no_color": false
  }
}
```
- `v`: integer protocol version, MUST be `1`.
- `id`: string or integer request correlation ID (echoed in response/stream frames).
- `method`: dot-namespaced method identifier (Section 4).
- `params`: JSON object (default `{}`).
- `ctx`: optional caller environment metadata; daemon MUST never trust `ctx` to cross security boundaries when an authoritative daemon-side record contradicts it (e.g., subagent `conv_id != worker.session` check).

### 3.2 Unary Response Frame (Daemon → Client)
```json
{
  "v": 1,
  "id": "req-1",
  "ok": true,
  "result": {},
  "exit_code": 0
}
```
Or on error:
```json
{
  "v": 1,
  "id": "req-1",
  "ok": false,
  "error": {
    "code": "NOT_FOUND",
    "message": "no worker foo",
    "details": {}
  },
  "exit_code": 1
}
```
- `exit_code`: Exact CLI exit code the thin `curia` CLI binary MUST return (`0`, `1`, or `2` for Claude Code `asyncRewake` hooks).

### 3.3 Streaming Push Frames (Daemon → Client, used by `watch.subscribe`)
1. **Subscription ack**:
   ```json
   {"v": 1, "id": "req-1", "stream": "ready", "result": {"owner": "secretary", "held_by_other": false}}
   ```
2. **Pushed event frame(s)** (zero or more):
   ```json
   {"v": 1, "id": "req-1", "stream": "event", "result": {"event_ids": [42], "kind": "notice", "formatted": "[curia notice]\n...", "events": [...]}}
   ```
3. **Client delivery ack** (Client → Daemon, required before marking delivered in `umb.db` / `events/*.json` to preserve crash/broken-pipe safety):
   ```json
   {"v": 1, "id": "req-1", "method": "watch.ack", "params": {"event_ids": [42]}}
   ```
4. **Stream terminal frame**:
   ```json
   {"v": 1, "id": "req-1", "stream": "end", "ok": true, "result": {"reason": "delivered | timeout | held | cancelled"}, "stderr": "", "exit_code": 0}
   ```

### 3.4 Standard Error Codes
| Code | Typical `exit_code` | Meaning |
|---|---:|---|
| `INVALID_REQUEST` | `1` | Malformed JSON, unsupported `v`, missing required param |
| `METHOD_NOT_FOUND` | `1` | Unknown `method` |
| `UNAUTHORIZED` | `1` | Peer UID mismatch or forbidden subagent/caller action |
| `NOT_FOUND` | `1` | Worker, queue number, notice number, or reminder ID does not exist |
| `CONFLICT` | `1` | Worker already exists/shelved, unfinished report, leftovers present, or active dialog/draft guard |
| `PRECONDITION_FAILED` | `1` | Budget frozen, agent unavailable, invalid state transition |
| `PAYLOAD_TOO_LARGE` | `1` | Frame exceeds `4 MiB` |
| `TIMEOUT` | `1` | Operation exceeded deadline |
| `INTERNAL_ERROR` | `1` | Unexpected daemon failure |

---

## 4. Complete Method Catalog (Phase 1 Hot-Path & Lifecycle Commands)

### 4.1 Health & Capability Discovery

#### `health.ping`
- **Params**: `{}`
- **Result**: `{"ok": true, "version": "v1", "pid": int, "uptime_sec": int, "home": str, "http_url": str, "capabilities": string[]}`

---

### 4.2 Statusline (`curia-agy-statusline` / `curia statusline`)

#### `statusline.render`
- **Purpose**: Sub-2ms cached statusline rendering backed by daemon's in-memory SQLite RO handles, `fsnotify`-watched `conversations/<cid>.db-wal`, `agy-quota.json`, and in-memory watch lock state.
- **Params**:
  ```json
  {
    "payload": { "...raw JSON stdin from agy statusLine..." },
    "no_color": false,
    "worker": "optional worker name",
    "bridge_sock": "optional CURIA_BRIDGE_SOCK",
    "agy_data_dir": "optional AGY_DATA_DIR",
    "ctx_warn_tokens": 300000
  }
  ```
- **Result**:
  ```json
  {
    "output": "<1-or-2 line rendered string without trailing newline>",
    "cache_hit": true,
    "watch_running": true,
    "context_tokens": 68400
  }
  ```
- **Contract invariant**: Empty/invalid `payload` returns `output: ""`, `exit_code: 0`. When `watch_running == true`, daemon subtracts `1` from `task_count`. Output MUST match `bin/curia-agy-statusline` formatting rules (line 1 mode/model/subagents/tasks/ctx/cache-hit/warn; line 2 5h/7d quota bars, token arrows, cost, degraded to `terminal_width - 2`).

---

### 4.3 Hooks (`curia hook <event> [name]`)

#### `hook.invoke`
- **Params**:
  ```json
  {
    "event": "<one of the 33 registered hook event names>",
    "name": "optional worker name or protocol (agy|cursor|codex)",
    "stdin_json": {},
    "env": { "CURIA_RC": "0", "CURIA_MODEL": "", "CURIA_TOKEN": "", "CURIA_DELAY": "" }
  }
  ```
- **Registered `event` values**:
  - Claude worker: `worker-session-start`, `worker-permission`, `worker-permission-alert`, `worker-permission-done`, `worker-send`, `worker-report`, `worker-stop`, `worker-stop-failure`, `worker-budget`
  - Claude secretary: `secretary-watch`, `secretary-watch-failed`, `secretary-session-start`, `secretary-send`, `secretary-prompt`, `secretary-stop`, `secretary-ask`, `secretary-answered`
  - Agy secretary: `agy-secretary-session-start`, `agy-secretary-prompt`, `agy-secretary-ask`, `agy-secretary-post-invocation`, `agy-secretary-stop`
  - External agents: `agent-start`, `agent-prompt`, `agent-stop`, `agent-exit`, `agent-finish`
  - Legacy Cursor aliases: `cursor-session-start`, `cursor-prompt`, `cursor-stop`, `cursor-launch`, `cursor-exit`, `cursor-finish`
- **Result**:
  ```json
  {
    "stdout": "<exact text or JSON string to write to CLI stdout>",
    "stderr": "<exact text to write to CLI stderr>"
  }
  ```
- **Exit code contract**:
  - `secretary-watch` / `secretary-watch-failed` MUST return `exit_code: 2` with payload on `stderr` when delivering alerts or on timeout (Claude Code `asyncRewake` contract), and `exit_code: 0` with empty output when lock is already held.
  - All other hooks return `exit_code: 0` on normal handling (even when returning `{"decision": "block", ...}` or `{"decision": "deny", ...}` on `stdout`), or `exit_code: 1` on invalid event name.

---

### 4.4 Messaging & Event Bus (`report`, `send`, `watch`)

#### `report.submit` (`curia report <name>`)
- **Params**:
  ```json
  {
    "name": "<worker name or alias>",
    "body": "<raw stdin text in KEY: value format>",
    "conv_id": "<optional ANTIGRAVITY_CONVERSATION_ID or CURSOR_CONVERSATION_ID>"
  }
  ```
- **Validation & Security**:
  - Empty `body` → `INVALID_REQUEST`, `exit_code: 1` (`empty report: pass it on stdin`).
  - Unknown worker → `NOT_FOUND`, `exit_code: 1` (`no worker <name>`).
  - Subagent mismatch (`conv_id` non-empty and `worker.session` set and `conv_id != worker.session`) → `UNAUTHORIZED`, `exit_code: 1` (`NOT REPORTED: you are a subagent ...`).
  - Body `> 4000` chars (`REPORT_INLINE_MAX`) is spilled to `<home>/reports/<name>-report-<ns>.md` and summarized in alert payload.
- **Result**:
  ```json
  {
    "worker": "<resolved name>",
    "type": "DONE | FAILED | BLOCKED | NEED_DECISION | PROGRESS | WAITING | UNTYPED",
    "notified": true,
    "digest_path": "<optional spilled file path>",
    "stdout": "<exact CLI confirmation line: 'reported to ...' or 'recorded: ...'>"
  }
  ```
- **Side effects**: Updates `registry.json`, appends to `reports/<name>.log`, writes `progress-inbox.jsonl` (silent `PROGRESS`/`WAITING`) or publishes UMB event + wakes `watch.subscribe` / WS `/ws/events` subscribers immediately (`0ms`).

#### `send.message` (`curia send <name>`)
- **Params**:
  ```json
  {
    "name": "<worker name or alias>",
    "text": "<non-empty message text>",
    "force": false
  }
  ```
- **Validation**: Rejects empty text and messages starting with `/model` (`INVALID_REQUEST`, `exit_code: 1`).
- **Delivery priority**:
  1. Agy worker with `agy_worker_events` enabled → in-process UMB + `workers/<name>/events/` queue (`via: "queued"`), 0ms wake of `watch.subscribe`.
  2. Claude Code worker with `umb_claude_uds` enabled → Claude messaging UDS (`via: "uds"`).
  3. Fallback → `tmux -CC` / host `send_input` (`via: "pasted"`).
- **Result**:
  ```json
  {
    "worker": "<resolved name>",
    "via": "queued | uds | pasted",
    "busy_note": "<optional busy status string>",
    "stdout": "<exact CLI confirmation line>"
  }
  ```

#### `watch.subscribe` (`curia watch [--timeout S] [--once] [--batch] [--coalesce-ms MS]`)
- **Streaming method** (Section 3.3).
- **Params**:
  ```json
  {
    "owner": "secretary | worker:<name>",
    "timeout_sec": 86400,
    "once": false,
    "batch": false,
    "coalesce_ms": 0,
    "pid": 12345,
    "ppid": 12300,
    "conv_id": "<optional ANTIGRAVITY_CONVERSATION_ID>"
  }
  ```
- **Single-holder & takeover semantics**:
  - Daemon enforces single active watcher per `owner` (maintaining compatibility lockfile `events-watch.lock` during Phase 1 coexistence).
  - If an active watcher exists with the **same** `conv_id` (or empty `conv_id`), returns terminal stream frame `reason: "held"`, `exit_code: 0`.
  - If an active watcher exists with a **different** non-empty `conv_id`, daemon terminates/cancels the stale watcher and grants ownership to the new subscriber.
- **Delivery guarantee (at-least-once)**:
  - Daemon pushes `stream: "event"` frame with `event_ids` and `formatted` text.
  - Client writes `formatted` to stdout, flushes, and sends `watch.ack` with `event_ids`.
  - Only upon receiving `watch.ack` does daemon mark those events `delivered` in `umb.db` and `events/*.json`; if client disconnects/broken-pipes before `watch.ack`, events remain `status = "new"` for redelivery.
- **Timeout semantics**:
  - If `once: true` → `stream: "end"`, `reason: "timeout"`, `stderr: ""`, `exit_code: 1`.
  - If `once: false` → `stream: "end"`, `reason: "timeout"`, `stderr: "[curia] 监听到期重挂：..."`, `exit_code: 0`.

---

### 4.5 Status, Queue & Notice (`status`, `queue`, `notice`)

#### `status.query` (`curia status`)
- **Params**:
  ```json
  {
    "all": false,
    "shelved": false,
    "shelved_limit": null,
    "active_only": false,
    "format": "text | json"
  }
  ```
- **Validation**: Rejects `shelved_limit < 0` or `active_only` combined with `all`/`shelved`/`shelved_limit` (`INVALID_REQUEST`, `exit_code: 1`).
- **Result**:
  ```json
  {
    "stdout": "<formatted status tables matching curia status>",
    "snapshot": { "workers": [], "shelved": [], "reminders": [], "notices": [], "spend_today": {} }
  }
  ```

#### `queue.list` / `queue.add` / `queue.move` / `queue.doctor` / `queue.number`
| Method | Params | Result |
|---|---|---|
| `queue.list` | `{"older_days"?: int, "all"?: bool}` | `{"queue": QueueSnapshot, "stdout": str}` |
| `queue.add` | `{"text": str, "section"?: "todo"\|"doing"\|"later"\|"ideas", "worker"?: str, "priority"?: "high"\|"medium"\|"low"}` | `{"item": QueueItem, "stdout": "#<n>\n"}` |
| `queue.move` | `{"num": int, "to": "ideas"\|"later"\|"backlog"\|"todo"\|"doing"\|"done", "note"?: str}` | `{"item": QueueItem, "previous_section": str, "stdout": str}` |
| `queue.doctor` | `{"fix"?: bool}` | `{"ok": bool, "problems": string[], "stdout": str}` (`exit_code: 1` if problems and not `fix`) |
| `queue.number` | `{}` | `{"assigned": QueueItem[], "stdout": str}` |

#### `notice.list` / `notice.add` / `notice.done`
| Method | Params | Result |
|---|---|---|
| `notice.list` | `{}` | `{"notices": NoticeSnapshot, "stdout": str}` |
| `notice.add` | `{"text": str, "from"?: str}` | `{"item": NoticeItem, "stdout": "#<n>\n"}` |
| `notice.done` | `{"num": int}` | `{"item": NoticeItem, "stdout": "#<n> → 已完成\n"}` |

---

### 4.6 Lifecycle Control (`spawn`, `shelve`, `wake`, `interrupt`, `close`, `discuss`, `remind`)

Replaces all 12 `_run_cli_action` subprocess forks in `core/daemon.py`:

| Method | Params | Result |
|---|---|---|
| `worker.spawn` | `{"name": str, "task": str, "dir"?: str, "host"?: str, "model"?: str, "agent"?: str, "profile"?: str, "discuss"?: bool, "delegated_by"?: str, "budget_usd"?: float, "effort"?: str, "no_wait"?: bool}` | `{"ok": true, "worker": str, "model": str, "window": str, "dir": str, "host"?: str, "stdout": str}` |
| `worker.shelve` | `{"name": str, "note"?: str, "as_name"?: str, "force"?: bool, "handoff"?: bool}` | `{"ok": true, "worker": str, "session": str, "brief_path"?: str, "stdout": str}` |
| `worker.wake` | `{"name": str, "instruction"?: str, "model"?: str, "dir"?: str, "brief"?: str\|bool, "effort"?: str}` | `{"ok": true, "worker": str, "model": str, "window": str, "stdout": str}` |
| `worker.interrupt` | `{"name": str, "key"?: str}` | `{"ok": true, "worker": str, "key": str, "via": str, "stdout": str}` |
| `worker.close` | `{"name": str, "kill_leftovers"?: bool, "force"?: bool}` | `{"ok": true, "worker": str, "leftovers": [], "stdout": str}` |
| `worker.discuss` | `{"name": str, "mode"?: "on"\|"off"}` | `{"ok": true, "worker": str, "mode": "discuss"\|"task", "stdout": str}` |
| `remind.list` | `{"all"?: bool}` | `{"reminders": ReminderItem[], "stdout": str}` |
| `remind.add` | `{"when": str, "target": str, "text": str, "every"?: str, "cron"?: str}` | `{"reminder": ReminderItem, "stdout": str}` |
| `remind.cancel` | `{"id": str}` | `{"id": str, "reminders": ReminderItem[], "stdout": str}` |
| `remind.move` | `{"id": str, "when": str, "text"?: str}` | `{"reminder": ReminderItem, "stdout": str}` |

---

## 5. Phase 1 Coexistence & Storage Lock Invariants

During Phase 1 (Go hot-path CLI + Python daemon coexistence), BOTH runtimes MUST obey identical on-disk locking and schema invariants:
1. **`registry.json`**: Exclusive `flock(LOCK_EX)` on `<home>/registry.lock` + atomic write via temp file in `<home>` + `rename(2)`.
2. **`queue.md` & `notices.md`**: Exclusive `flock(LOCK_EX)` on `<home>/queue.lock` + shared sequence counter `<home>/queue.last` + atomic temp-file rename.
3. **`umb.db`**: SQLite WAL (`PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA busy_timeout=5000;`) using the exact `events` table DDL from `core/umb_store.py`.
4. **Legacy file dual-sync**: Until Phase 2 completes, `report.submit` and `send.message` keep writing `<event_home>/events/NNNNNN.json` (Envelope v2) alongside `umb.db` and ringing `.umb.doorbell.sock` so legacy Python watchers and Go watchers interoperate seamlessly.
