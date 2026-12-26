# Curia Daemon HTTP & WebSocket Protocol Contract (`v1`)

> **Status**: Frozen (Phase 0 baseline for Python `core/daemon.py` ↔ Phase 2 Go `curia daemon` equivalence)  
> **Contract ID**: `curia.daemon.http-ws.v1`  
> **Source of Truth**: `core/daemon.py`, `desktop/src/api/client.ts`, `desktop/src/types/protocol.ts`, `core/pty_host.py`, `core/tmux_control.py`

---

## 1. Transport, Runtime Discovery & Security Boundaries

### 1.1 Listener Defaults & Loopback Invariant
- **Default bind address**: `127.0.0.1:17830` (overridable via CLI `--host`/`--port`, then `~/.curia/config.json` keys `daemon_host` / `daemon_port`).
- **Loopback enforcement (MUST)**: Daemon MUST bind only to loopback hosts (`127.0.0.1`, `localhost`, `::1`). Any non-loopback bind target MUST be rejected at startup.
- **Protocol**: HTTP/1.1 (`Connection: keep-alive` or upgrade to RFC 6455 WebSocket with `TCP_NODELAY = 1`).
- **API version & capability advertisement**:
  - `version = "v1"`
  - `capabilities = ["tmux_cc", "transcript_stream", "batch_review", "attachments", "memory_v2", "user_insights", "sim_harness"]`

### 1.2 Runtime State Files (`$CURIA_HOME`, default `~/.curia`)
| Path | Mode | Schema / Semantics |
|---|---|---|
| `<home>/daemon.token` | `0600` | Single-line random URL-safe bearer token (`>= 16` chars, `secrets.token_urlsafe(32)`), atomically created (`O_WRONLY\|O_CREAT\|O_EXCL`). |
| `<home>/daemon.json` | `0600`/`0644` | Atomic JSON discovery file: `{"pid": int, "host": str, "port": int, "url": str, "token_file": str, "started_at": ISO8601, "version": "v1"}`. Removed on graceful stop only when `pid == current_pid`. Readers MUST check PID liveness and reject Linux zombie (`Z`) processes. |
| `<home>/daemon.log` | `0644` | Stdout/stderr log for detached `curia daemon start`. |
| `<home>/config.json` | `0644` | Daemon & CLI configuration (`daemon_host`, `daemon_port`, `tmux_session`, `hosts`, `language`, etc.). |
| `<home>/registry.json` | `0644` | Worker/secretary registry, protected by `flock(LOCK_EX)` on `<home>/registry.lock` and atomic rename. |
| `<home>/umb.db` | `0644` | SQLite WAL event store (`events` table). |

### 1.3 Authentication Matrix
- **No cookie auth and no unauthenticated loopback bypass.**
- Token comparison MUST use constant-time comparison (`hmac.compare_digest` / `crypto/subtle.ConstantTimeCompare`).
- **Auth classes**:
  1. **Public (No Auth)**:
     - `GET /`, `GET /index.html` (no `Origin` check; serves embedded Web UI / Cockpit)
     - `GET /api/health` (`Origin` check applied)
     - `OPTIONS *` (`Origin` check applied)
  2. **Bearer Header OR `?token=` Query (`allow_query=true`)**:
     - WebSockets (browser `WebSocket` API cannot set `Authorization`): `/ws/events`, `/ws/pty/<ref>`, `/ws/shell/<id>`
     - Binary `<img>` preview: `GET /api/files/image`
     - Read-only v1 GET routes: `/api/server/info`, `/api/state`, `/api/files/content`, `/api/reviews/drafts`, `/api/sessions/<name>/turns`, `/api/sessions/<name>/inspector`, `/api/sessions/<name>/commands`
     - Legacy Phase-1 GET routes: `/api/workers`, `/api/decisions`, `/api/todos`, `/api/reminders`, `/api/events`, `/api/secretary`, `/api/workers/<name>/steps`, `/api/workers/<name>/peek`
  3. **Strictly `Authorization: Bearer <token>` Only (`allow_query=false`)**:
     - **ALL** `POST`, `PUT`, `DELETE` endpoints
     - Sensitive v1 `GET` routes: `/api/shells`, `/api/models`, `/api/locales`, `/api/locales/<id>`, `/api/memory`, `/api/memory/item`, `/api/insights`

### 1.4 Origin & CORS Policy
- Requests **without** an `Origin` header (CLI, Go/Python HTTP clients, Electron/Tauri native shell) are permitted.
- Requests **with** an `Origin` header MUST satisfy ALL of:
  - `scheme == "http"`
  - no userinfo (`username`/`password`)
  - `path` in `("", "/")`, no query or fragment
  - `hostname` in `("127.0.0.1", "localhost", "::1")` (valid numeric port if present)
  - Disallowed `Origin` MUST return `403 {"error": "forbidden origin"}`.
- When `Origin` is present and valid, responses MUST include:
  - `Access-Control-Allow-Origin: <echoed Origin>`
  - `Vary: Origin`
  - `Access-Control-Allow-Methods: GET, POST, PUT, DELETE, OPTIONS`
  - `Access-Control-Allow-Headers: Authorization, Content-Type`
  - `Access-Control-Max-Age: 600`
- `OPTIONS *` returns `204 No Content`, `Content-Length: 0` with CORS headers.

### 1.5 Content-Type, Size Limits & Standard Headers
- `POST` and `PUT` MUST require `Content-Type` base media type `application/json` whenever `Content-Type` is present or `Content-Length > 0`; otherwise `415 {"error": "Content-Type must be application/json"}`.
- Invalid or negative `Content-Length` MUST return `400 {"error": "..."}`.
- **Body size limits**:
  - Default JSON body: `2 MiB` (`2,097,152` bytes)
  - `POST /api/attachments`: `36 MiB` (`37,748,736` bytes)
  - `PUT /api/locales/<id>`: `512 KiB` (`524,288` bytes), strict JSON object only (max 5,000 keys; forbids `__proto__`, `constructor`, `prototype`).
- **Response headers**:
  - JSON: `Content-Type: application/json; charset=utf-8`, `Cache-Control: no-store`
  - HTML: `Content-Type: text/html; charset=utf-8`, `Cache-Control: no-store`
  - Binary images: `Content-Type: <image mime>`, `X-Content-Type-Options: nosniff`, `Content-Security-Policy: default-src 'none'`, `Cache-Control: private, max-age=300`

### 1.6 Error Schema & HTTP Status Mapping
- **Standard error body**:
  ```json
  { "error": "<human-readable message>" }
  ```
- **Guard/Conflict body (`409 Conflict` on `/send`, `/voice`, `/secretary/chat`, `/workers/<name>/send`)**:
  ```json
  {
    "ok": false,
    "session": "<name>",
    "via": "pty | tmux_cc | tmux_cli | ssh_tmux | none",
    "reason": "dialog_active | user_draft_present | pane_unavailable | tmux_send_failed | no_active_tui | inject_failed",
    "error": "<message>",
    "draft": "<optional active user draft text>"
  }
  ```
- **Status codes**:
  - `200 OK`: standard read/mutation success
  - `201 Created`: resource creation (`POST /api/sessions/spawn` when `ok:true`, `/api/attachments`, `/api/reminders`, `/api/sim/run`, `/api/shells`, `/api/workers`, `/api/events`)
  - `204 No Content`: `OPTIONS *`
  - `400 Bad Request`: invalid parameter/ID/payload, missing `Sec-WebSocket-Key`, spawn failure (`ok:false`)
  - `401 Unauthorized`: `{"error": "unauthorized"}`
  - `403 Forbidden`: `{"error": "forbidden origin"}` or `PathAccessError` (traversal, symlink escape, credential denylist, unregistered remote host)
  - `404 Not Found`: unknown route or missing entity (`KeyError` / `FileNotFoundError`)
  - `409 Conflict`: session conflict or TUI guard rejection (`dialog_active`, `user_draft_present`, etc.)
  - `413 Request Entity Too Large`: body exceeds size cap
  - `415 Unsupported Media Type`: non-`application/json` body on `POST`/`PUT`
  - `500 Internal Server Error`: unexpected internal error
  - `501 Not Implemented`: unsupported HTTP method (note: `PATCH` is not used in v1)

---

## 2. Unified v1 HTTP Endpoints

### 2.1 Health, Server Info, State & Models

| Method | Path | Auth | Query Params | Request JSON | Success Response JSON | Errors |
|---|---|---|---|---|---|---|
| `GET` | `/` or `/index.html` | Public | — | — | `200` `text/html` (Web Cockpit / embedded Workbench) | — |
| `GET` | `/api/health` | Public (Origin) | — | — | `{"ok": true, "version": "v1", "pid": int}` | `403` |
| `GET` | `/api/server/info` | Bearer / `?token` | — | — | `{"server_id", "hostname", "platform", "version", "tmux_version", "session_name", "home", "daemon_url", "capabilities": string[], "remote_hosts": RemoteHostNode[], "uptime_sec": int}` | `401, 403` |
| `GET` | `/api/state` | Bearer / `?token` | `full` (`1\|true\|yes`) | — | Unified `DaemonState`: `{"server", "sessions": SessionSummary[], "queue": {"todo", "doing", "later", "ideas", "done", "done_total"}, "notices": {"open", "done", "done_total"}, "decisions": DecisionItem[], "todos": TodoItem[], "reminders": ReminderItem[], "cost", "cost_today", "remote_hosts", "updated_at", "daemon", "workers", "pty_sessions", "focused_id", "secretary", "recent_events"}`. Default (non-`full`) caps `queue.done <= 20`, `notices.done <= 20`, `recent_events <= 10` (text <= 500 chars). | `401, 403` |
| `GET` | `/api/models` | **Bearer only** | `engine` (`agy\|claude\|codex\|cursor`), `refresh` (`1\|true\|yes`) | — | `{"ok": true, "engines": {<engine>: {"engine", "installed": bool, "source", "default_model", "models": [{"id", "label", "is_default"}]}}}` (+ flattened engine fields when `engine` query is set) | `400, 401, 403` |

### 2.2 Sessions, Turns, Inspector, Commands, Dialogs & Control

Path segment `<name>` is URL-decoded and validated (`secretary` or worker name `^[a-z0-9][a-z0-9_-]*$`).

| Method | Path | Auth | Query Params | Request JSON | Success Response JSON | Errors |
|---|---|---|---|---|---|---|
| `GET` | `/api/sessions/<name>/turns` | Bearer / `?token` | `after` (`turn_id` or `offset:<int>`), `limit` (`int`) | — | `{"session", "engine", "turns": Turn[], "tui_state": TuiState, "next_after", "offset": int, "live_steps": WorkerStep[], "live_subtasks": WorkerSubtask[], "live_thinking": string, "live_model": string}` | `400, 401, 403` |
| `GET` | `/api/sessions/<name>/inspector` | Bearer / `?token` | — | — | `{"session", "worker_meta", "steps": WorkerStep[], "subtasks": WorkerSubtask[], "children": WorkerChildSummary[], "git_diff": {"workdir", "repo_dir", "is_git_repo", "branch"?, "files": GitDiffFile[]}, "reports": [{"path", "title", "name", "mtime", "size", "sha256"}], "leftovers": [{"kind", "message", "severity"}]}` | `400, 401, 403` |
| `GET` | `/api/sessions/<name>/commands` | Bearer / `?token` | — | — | `{"session", "engine", "voice_supported": bool, "voice_active": bool, "voice_mode": string, "commands": [{"command", "usage", "description", "category", "supports_args"}]}` | `400, 401, 403` |
| `POST` | `/api/sessions/spawn` | **Bearer only** | — | `{"name": string, "task": string, "dir"?: string, "engine"?: string, "model"?: string, "host"?: string, "discuss"?: bool, "delegated_by"?: string}` | `201` (`400` if `ok:false`): `{"ok": bool, "session": string, "stdout": string, "stderr": string, "returncode": int}` | `400, 401, 403, 415` |
| `POST` | `/api/sessions/<name>/send` | **Bearer only** | — | `{"text"?: string, "attachment_ids"?: string[], "attachments"?: (string\|{"id"?, "path"?, "remote_path"?})[], "submit"?: bool (default true), "force"?: bool (default false)}` | `200`: `{"ok": true, "via", "session", "target"?, "delivery"?, "slash_command"?, "command"?, "reply"?, "event"?, "attachments": string[]}` | `400, 401, 403, 409, 415` |
| `POST` | `/api/sessions/<name>/tui-action` | **Bearer only** | — | `{"keys": string \| string[]}` (legacy alias `{"key": string}`) | `{"ok": true, "session", "keys": string[], "via", "tui_state", "prompt_dialog"}` | `400, 401, 403, 415` |
| `POST` | `/api/sessions/<name>/dialog` | **Bearer only** | — | `{"action"?: "select"\|"multi_select"\|"write_in"\|"skip"\|"cancel"\|"back"\|"next"\|"review"\|"keys", "option_index"?: int, "selected_indices"?: int[], "text"?: string, "write_in_text"?: string, "keys"?: string\|string[]}` | `{"ok": true, "session", "action", "keys": string[], "via", "tui_state", "prompt_dialog"}` | `400, 401, 403, 415` |
| `POST` | `/api/sessions/<name>/control` | **Bearer only** | — | `{"action": "interrupt"\|"shelve"\|"wake"\|"close"\|"discuss_on"\|"discuss_off"\|"model"\|"voice", "key"?, "note"?, "force"?, "model"?, "dir"?, "kill_leftovers"?, "provider"?, "voice_action"?, "sub_action"?, "mode"?}` | `{"ok": bool, "session", "action", "via"?, "model"?, "raw_model"?, "stdout"?, "stderr"?, "returncode"?}` | `400, 401, 403, 415` |
| `POST` | `/api/sessions/<name>/voice` | **Bearer only** | — | `{"action"?: "start"\|"stop"\|"toggle"\|"mute" (default "toggle"), "mode"?: "default"\|"dictate"\|"live" (default "default"), "force"?: bool}` | `200` (`409` if `ok:false`): `{"ok": bool, "session", "engine", "active": bool, "mode", "action", "via", "delivery", "slash_command", "command", "target"?, "attachments": string[], "reason"?, "error"?}` | `400, 401, 403, 409, 415` |

### 2.3 Queue, Notices, Reminders, Files, Reviews & Attachments

| Method | Path | Auth | Query Params | Request JSON | Success Response JSON | Errors |
|---|---|---|---|---|---|---|
| `POST` | `/api/queue/<num>/decide` | **Bearer only** | — | `{"answer": string, "target_worker"?: string, "move_to"?: string (default "done")}` | `{"ok": true, "decision": {"id", "number": int, "status", "answer", "worker", "item", "delivery"}}` | `400, 401, 403, 404, 415` |
| `POST` | `/api/notices/<num>/done` | **Bearer only** | — | `{}` | `{"ok": true, "number": int, "item"}` | `400, 401, 403, 404, 415` |
| `POST` | `/api/reminders` | **Bearer only** | — | `{"when": string, "target"?: string (default "secretary"), "text": string, "every"?: "^[1-9]\d*[mhd]$", "cron"?: string}` (`every` and `cron` mutually exclusive) | `201`: `{"ok": true, "id", "reminder", "reminders": ReminderItem[], "stdout"}` | `400, 401, 403, 415` |
| `POST` | `/api/reminders/parse` | **Bearer only** | — | `{"text": string, "now_iso"?: string, "tz"?: string}` | `200`: `{"ok": bool, "when"?, "every"?, "cron"?, "target"?, "text"?, "reason"?, "error_code"?, "source"?, "model"?}` | `401, 403, 415` |
| `DELETE` | `/api/reminders/<rid>` | **Bearer only** | — | — (`rid` matches `^r\d+$`) | `{"ok": true, "id", "reminders": ReminderItem[]}` | `400, 401, 403, 404` |
| `GET` | `/api/files/content` | Bearer / `?token` | `path` (required) | — | `{"path", "content", "size": int, "mtime", "sha256", "mime_type"}` (strictly whitelisted roots + credential denylist) | `400, 401, 403, 404, 413` |
| `GET` | `/api/files/image` | Bearer / `?token` | `path` (required) | — | Raw image bytes (`Content-Type: image/*`, magic-byte verified) | `400, 401, 403, 404, 413` |
| `GET` | `/api/reviews/drafts` | Bearer / `?token` | `target` (optional) | — | With `target`: `{"draft": ReviewDraft, "schema_version", "target", "target_session", "origin_session", "route_mode", "summary_note", "items", "updated_at"}`; without `target`: `{"drafts": ReviewDraft[]}` | `400, 401, 403` |
| `PUT` | `/api/reviews/drafts/<target>` | **Bearer only** | — | `{"summary_note"?: string, "items": ReviewItem[], "route_mode"?: "direct"\|"via_secretary", "origin_session"?: string}` | `{"ok": true, "draft": ReviewDraft}` | `400, 401, 403, 413, 415` |
| `POST` | `/api/reviews/submit` | **Bearer only** | — | `{"target_session": string (or "target"), "route_mode"?: "direct"\|"via_secretary", "origin_session"?, "summary_note"?, "items": [{"id", "anchor", "comment", "attachment_ids"?, "attachments"?}]}` | `{"ok": true, "routed_to", "review_id", "target_session", "effective_target", "route_mode", "origin_session", "item_count": int, "spilled": bool, "formatted_text", "full_markdown", "delivery"}` | `400, 401, 403, 415` |
| `POST` | `/api/attachments` | **Bearer only** | — | `{"data_base64": string, "filename"?: string (default "paste.png"), "mime_type"?: string, "content_type"?: string, "target_host"?: string}` (cap `36 MiB`) | `201`: `{"id", "filename", "mime_type", "content_type", "path", "relative_path", "size": int, "sha256", "created_at", "remote_path"?, "remote_sync"?}` | `400, 401, 403, 413, 415` |

### 2.4 Memory v2, Insights, Simulation, Locales & Standalone Shells

| Method | Path | Auth | Query Params | Request JSON | Success Response JSON | Errors |
|---|---|---|---|---|---|---|
| `GET` | `/api/memory` | **Bearer only** | `q`, `project`, `type`, `limit` (def `200`) | — | `{"items": MemoryItem[], "health": MemoryHealth, "categories": Record<string, int>}` | `400, 401, 403` |
| `GET` | `/api/memory/item` | **Bearer only** | `file` (required `.md` basename) | — | `{"file", "title", "content", "updated_at"}` (forbids `GEMINI.md`, traversal, symlinks) | `400, 401, 403, 404` |
| `POST` | `/api/memory/brief` | **Bearer only** | — | `{"project_dir": string, "prompt"?: string, "top_k"?: int (0..50, def 5)}` | `{"project_dir", "items": MemoryItem[], "markdown_brief": string}` | `400, 401, 403, 415` |
| `GET` | `/api/insights` | **Bearer only** | `refresh` (`1\|true\|yes`) | — | `{"generated_at", "profile", "activity", "recommendations": string[], "communication_guide_markdown", "report_path"?}` (300s TTL cache) | `401, 403` |
| `POST` | `/api/sim/run` | **Bearer only** | — | `{"engine": "agy"\|"claude"\|"codex"\|"cursor", "scenario": string, "name"?: string, "task"?: string}` | `201`: `{"ok": true, "session", "engine", "scenario", "simulated": true, "via", "tmux_session", "tmux_socket", "window", "pane_id", "session_id", "dir", "transcript_path"}` | `400, 401, 403, 409, 415` |
| `GET` | `/api/locales` | **Bearer only** | `include_messages` (`1\|true\|yes`) | — | `{"ok": true, "locales_dir", "locales": [{"id", "name", "baseLocale", "keyCount", "updatedAt", "messages"?}]}` | `401, 403` |
| `GET` | `/api/locales/<id>` | **Bearer only** | — | — | `{"ok": true, "locale": {"id", "name", "baseLocale", "keyCount", "updatedAt", "messages"}}` | `400, 401, 403, 404` |
| `PUT` | `/api/locales/<id>` | **Bearer only** | — | `{"name"?, "baseLocale"?, "messages": Record<string, string>}` (strict JSON, <=512 KiB) | `{"ok": true, "locale": {...}}` | `400, 401, 403, 413, 415` |
| `DELETE` | `/api/locales/<id>` | **Bearer only** | — | — | `{"ok": true, "id"}` | `400, 401, 403, 404` |
| `GET` | `/api/shells` | **Bearer only** | — | — | `{"ok": true, "shells": InteractiveShellSession[]}` | `401, 403` |
| `POST` | `/api/shells` | **Bearer only** | — | `{"cwd"?, "host"?, "host_alias"?, "title"?, "name"?, "cols"? (120), "rows"? (36)}` | `201`: `{"ok": true, "shell": InteractiveShellSession}` (max 32 active shells) | `400, 401, 403, 415` |
| `DELETE` | `/api/shells/<id>` | **Bearer only** | — | — (`id` matches `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`) | `{"ok": true, "id"}` | `400, 401, 403, 404` |

### 2.5 Phase-1 Backwards-Compatible Endpoints (Legacy Clients)

Go `curia daemon` preserves these endpoints for backwards compatibility with Phase-1 API clients:

| Method | Path | Auth | Notes |
|---|---|---|---|
| `GET` | `/api/workers` | Bearer / `?token` | `{"workers": [...]}` |
| `GET` | `/api/decisions` | Bearer / `?token` | `{"decisions": DecisionItem[]}` |
| `GET` | `/api/todos` | Bearer / `?token` | `{"todos": TodoItem[]}` |
| `GET` | `/api/reminders` | Bearer / `?token` | `{"reminders": ReminderItem[]}` |
| `GET` | `/api/events` | Bearer / `?token` | Query `target`, `status`, `limit` (100), `since_id` (0) -> `{"events": [...]}` |
| `GET` | `/api/secretary` | Bearer / `?token` | Secretary runtime snapshot (`{"runtime": "external", "messages": [], "pending_decisions": []}`) |
| `GET` | `/api/workers/<name>/steps` | Bearer / `?token` | Worker step list |
| `GET` | `/api/workers/<name>/peek` | Bearer / `?token` | Query `lines` (80) -> `{"worker", "lines", "text"}` |
| `POST` | `/api/workers` | **Bearer only** | `201` spawn in-process PTY session `{name, cmd, cwd?, env?, cols?, rows?}` |
| `POST` | `/api/events` | **Bearer only** | `201` publish UMB event `{text, source?, target?, kind?, subtype?, priority?, wake_policy?, key?, enforce_acl?}` |
| `POST` | `/api/secretary/chat` | **Bearer only** | `{text, force?}` -> `200`/`409` |
| `POST` | `/api/decisions/<dec_id>/answer` | **Bearer only** | `{answer}` -> `{"ok": true, "decision"}` |
| `POST` | `/api/todos/<num>/done` | **Bearer only** | `{}` -> `{"ok": true, "number", "item"?}` |
| `POST` | `/api/reminders/<rid>/cancel` | **Bearer only** | `{}` -> `{"ok": true, "id", "reminders"}` |
| `POST` | `/api/workers/<name>/send` | **Bearer only** | `{text, bracketed_paste?, submit?, force?}` -> `200`/`409` |
| `POST` | `/api/workers/<name>/interrupt` | **Bearer only** | `{key? ("Escape")}` |
| `POST` | `/api/workers/<name>/resize` | **Bearer only** | `{cols? (120), rows? (36)}` |
| `POST` | `/api/workers/<name>/kill` | **Bearer only** | `{}` |
| `POST` | `/api/workers/<name>/shelve` | **Bearer only** | `{}` |
| `POST` | `/api/workers/<name>/wake` | **Bearer only** | `{}` |

---

## 3. WebSocket Contracts

All WebSocket endpoints enforce RFC 6455, loopback `Origin` checks (`403`), auth via Bearer or `?token=` (`401`), `Sec-WebSocket-Key` (`400`), `TCP_NODELAY = 1`, `MAX_WS_MESSAGE_BYTES = 1 MiB` (close `1009`), protocol error close `1002`, and automatic Pong (`0xA`) replies to Ping (`0x9`).

### 3.1 Event Stream: `GET /ws/events`
> **Note**: The canonical path in `core/daemon.py` and `desktop/src/api/client.ts` is **`/ws/events`** (not `/ws`).

- **Query params**:
  - `token`: Bearer token fallback
  - `since_id`: optional integer sequence cursor. Server atomically snapshots current `seq` and replays buffered events from ring history (`maxlen = 500`) where `seq > since_id` in ascending order, guaranteeing strictly monotonic `seq > last_seq` with zero duplicates across the replay/live boundary.
- **Client → Server**:
  - Text `"ping"` (trimmed) → Server replies `{"type": "pong", "at": "<ISO-8601 UTC>"}`.
  - WS Ping (`0x9`) → WS Pong (`0xA`).
- **Server → Client Envelope** (JSON text frame `0x1`):
  ```json
  {
    "id": 42,
    "seq": 42,
    "type": "<event_type>",
    "session": "<optional session name>",
    "payload": {},
    "at": "2026-12-26T04:11:22Z"
  }
  ```
- **Frozen Event Types**:
  | `type` | `session` | `payload` schema |
  |---|---|---|
  | `hello` | — | `{"daemon": "<url>", "version": "v1"}` (sent first on connect; `id = seq = current_seq`) |
  | `pong` | — | Top-level `{"type": "pong", "at": "<ISO-8601 UTC>"}` (no `id`/`seq`/`payload`) |
  | `state.updated` | optional | `{"state": <DaemonState>, "reason"?: string, "session"?: string}` (deduplicated by content digest ignoring `updated_at`/`uptime_sec`, non-urgent updates throttled to `2.0s`) |
  | `queue.updated` | — | `{"queue"?, "notices"?, "decisions"?, "todos"?, "number"?, "answer"?, "move_to"?, "target_worker"?, "notice_completed"?}` |
  | `turn.appended` / `turn.updated` | required | `{"session": string, "turn": Turn}` |
  | `inspector.updated` | required | `{"session": string, "steps": WorkerStep[], "subtasks": WorkerSubtask[]}` |
  | `tui.state` | required | `{"session": string, "tui_state": TuiState}` |
  | `tui.dialog` | required | `{"session": string, "dialog": TuiPromptDialog, "tui_state": TuiState}` |
  | `review.submitted` | required | `{"review_id", "target_session", "effective_target", "routed_to", "route_mode", "origin_session", "count", "item_count", "spilled"}` |
  | `voice.state` | required | `{"session": string, "active": bool, "mode": string, "engine": string}` |
  | `decision_answered` | — | `{"id", "number", "status", "answer", "worker", ...}` |
  | `todo_done` | — | `{"number": int}` |
  | `reminder_cancelled` | — | `{"id": string}` |
  | `worker_shelved` | — | `{"worker": string}` |
  | `umb_event` | — | UMB event record dict |
  | `session_spawn` / `session_exit` / `session_kill` | — | `PtySession.to_dict()` |
  | `session_focus` | — | `{"id": string, "name": string}` |
  | `secretary_*` / `decision_created` | — | Direct API secretary runtime events (`secretary_model_switched`, `secretary_error`, `secretary_turn_start`, `secretary_tool_call`, `secretary_tool_result`, `secretary_message`, `decision_created`) |

### 3.2 Worker / Tmux PTY Stream: `GET /ws/pty/<session_ref>`
- **Path param**: `<session_ref>` (URL-decoded): worker/session name, `secretary`, PTY session ID (`pty-...`), or raw tmux pane ID (`^%\d+$`).
- **Query params**: `token`, optional `cols` (`int > 0`), optional `rows` (`int > 0`).
- **Pre-upgrade errors**: `400` invalid name/pane ID or missing WS key; `401`; `403`; `404` unknown target.
- **Framing**: **JSON text frames (`0x1`) only** (both directions).
- **Server → Client**:
  1. Initial (and polling-fallback refresh) snapshot:
     ```json
     {
       "type": "snapshot",
       "session": { "name": "...", "pane_id": "%41", "window_id": "@41" },
       "cursor": {
         "visible": true,
         "cursor_flag": 1,
         "x": 2,
         "y": 1,
         "alternate_on": true,
         "pane_width": 110,
         "pane_height": 24
       },
       "data": "<ANSI screen text + alt-screen/CUP/DECTCEM suffix>"
     }
     ```
  2. Live streaming output chunks (each chunk `<= 64 KiB` raw bytes; non-blocking `2 MiB` bounded queue with UTF-8-safe drop-oldest backpressure):
     ```json
     { "type": "output", "data": "<UTF-8 string>" }
     ```
- **Client → Server**:
  - `{"type": "input", "data": "<string>"}`: raw keystrokes/text sent to PTY or tmux (`send-keys -H` / `inject_text`).
  - `{"type": "key", "key": "<key_name>"}`: named tmux/PTY key (e.g. `"Enter"`, `"Escape"`, `"C-c"`, `"Up"`).
  - `{"type": "resize", "cols": int, "rows": int}`: resizes PTY or tmux window (`refresh-client -C @wid:WxH`).
  - Non-JSON text: forwarded as raw input in tmux modes (ignored in native `PtyDaemonHost` mode).
- **Backend subscription lifecycle**: When backed by `tmux -CC`, server MUST refcount pane subscribers, enable `%output` only while `refcount > 0`, mute unsubscribed sibling panes, and disable `%output` when the last subscriber disconnects.

### 3.3 Standalone OS Shell Stream: `GET /ws/shell/<shell_id>`
- **Path param**: `<shell_id>` matching `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$` (created via `POST /api/shells`).
- **Query params**: `token`, `cols`, `rows`, `replay` (`0|false|no` disables scrollback replay; default enabled).
- **Framing (Hybrid Text Control + Binary PTY Data)**:
  - **Server → Client**:
    1. Text JSON `{"type": "ready", "shell": InteractiveShellSession, "snapshot_bytes": int}`
    2. Binary (`0x2`): scrollback ring buffer bytes (up to `512 KiB`, if `replay` enabled and non-empty)
    3. Binary (`0x2`): live PTY stdout/stderr bytes
    4. Text JSON `{"type": "exit", "shell_id": "<id>", "exit_code": int | null}` on process exit
    5. Text JSON `{"type": "pong", "at": "<ISO-8601 UTC>"}` in reply to `{"type": "ping"}`
  - **Client → Server**:
    - Binary (`0x2`): raw bytes written directly to shell PTY stdin
    - Text (`0x1`): JSON control (`{"type": "input", "data": str}`, `{"type": "input_b64", "data": b64}`, `{"type": "resize", "cols": 10..500, "rows": 4..200}`, `{"type": "ping"}`), or non-JSON raw text written to PTY stdin.
- **Disconnect semantics**: Closing the WebSocket MUST NOT kill the shell process (allows UI drawer hide/show reconnect); termination happens only via `DELETE /api/shells/<id>` or daemon shutdown.

---

## 4. Known Client/Server Discrepancies Frozen for Compatibility

Auditing `core/daemon.py` against `desktop/src/api/client.ts` & `desktop/src/types/protocol.ts` identified the following benign supersets that Go `curia daemon` MUST preserve:
1. Daemon serves `/ws/events` (canonical) and `/ws/shell/<id>` alongside `/ws/pty/<ref>`.
2. Daemon accepts optional query params `GET /api/state?full=1`, `GET /api/memory?limit=<n>`, `GET /api/insights?refresh=1`, and parameterless `GET /api/reviews/drafts` even though `client.ts` currently omits some of them.
3. Daemon accepts `target_worker`/`move_to` on `POST /api/queue/<num>/decide`, `attachment_ids`/`submit` on `POST /api/sessions/<name>/send`, `action="voice"` on `POST /api/sessions/<name>/control`, and `task` on `POST /api/sim/run`.
4. Daemon returns additional fields (`ServerInfo.{tmux_version,session_name,capabilities}`, `FileContentResponse.{size,sha256}`, `MemoryItemContentResponse.{title,updated_at}`, `WsEventMessage.seq`) that `client.ts` tolerates as additive fields; Go MUST emit all of them for backward compatibility.
