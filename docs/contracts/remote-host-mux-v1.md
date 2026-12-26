# Curia Remote Host SSH Multiplexing Protocol Contract (`v1`)

> **Status**: Frozen (Phase 1+ Go `SshHostMux` + `curia remote-agent` contract, superseding per-worker `remote_bridge.py` + `ssh -R` + `remote-view`)  
> **Contract ID**: `curia.remote.host-mux.v1`  
> **Source of Truth**: `core/remote_bridge.py`, `core/host.py`, `core/tmux_control.py`, `bin/curia`

---

## 1. Topology Transformation & Core Invariant

| Dimension | Legacy Python (`3 + 6N` model) | Frozen v1 (`curia.remote.host-mux.v1`) |
|---|---|---|
| Local processes for `N` workers on 1 host | `5N` (`remote-bridge`, `ssh -R`, `remote-view`, `ssh -t`, `sidebar` per worker) | **0 per-worker processes** (goroutines inside single `curia daemon`) |
| SSH TCP connections per remote host | `2N + ControlMaster` | **1 persistent Go `x/crypto/ssh` connection per host** |
| Remote runtime dependency | Python 3 + `tmux` + per-worker shims | **Zero Python dependency** — single static Go binary `~/.curia-remote/bin/curia` + `tmux` |
| Worker isolation boundary | Per-worker `bridge.sock` + `token` (`0600`) | **Preserved**: Per-worker `token` (`0600`) validated on every RPC frame against `(host, worker)` ownership in daemon |

**Host Identity Key**: `host_key = canonical(ssh_target, port, identity_file, proxy_jump)` resolved from `~/.curia/config.json["hosts"]` (strictly whitelisted; option-injection targets starting with `-` or containing whitespace/control chars MUST be rejected).

---

## 2. SSH Connection Lifecycle & Multiplexed Channels

Each remote host maintains **one** `SshHostMux` manager inside `curia daemon` using `golang.org/x/crypto/ssh` (honoring `~/.ssh/config` including `HostName`, `User`, `Port`, `IdentityFile`, `ProxyJump`, `ServerAliveInterval`).

- **Keepalive**: SSH global request `keepalive@curia.work` every `15s`; disconnect after `3` consecutive missed replies (`45s` detection bound).
- **Reconnect**: Exponential backoff (`500ms → 1s → 2s → 5s → 10s` cap + jitter). Re-establishes Channel 1 (`remote-agent`), Channel 2 (`tmux -CC`), and re-synchronizes active worker token table without killing remote tmux windows.
- **Channel allocation over the single SSH connection**:
  - **SFTP Subsystem (`sftp`)**: On-demand bootstrap, binary version check/upload, attachment sync, and remote config/file staging.
  - **Channel 1 — Reverse Control RPC Stream**: Single persistent SSH `session` running `~/.curia-remote/bin/curia remote-agent --stdio`.
  - **Channel 2 — Remote `tmux -CC` Persistent Control Stream**: Single persistent SSH `session` running `tmux -C -u new-session -A -s <remote_session>` (default `curia-remote`).
  - **Channel 3+ (On-demand)**: Short-lived `exec` channels for `host-check` probes or interactive `POST /api/shells` (`ssh` PTY) sessions when explicitly requested by user.

---

## 3. SFTP Single-Binary Version Verification & Auto-Deployment

Before opening Channel 1 on a newly connected host, `SshHostMux` ensures the remote host has an up-to-date static `curia` binary with **zero Python dependency**.

### 3.1 Remote Directory Layout (`~/.curia-remote`, dir mode `0700`)
```text
~/.curia-remote/
├── bin/
│   ├── curia                  (0755, static Go binary matching remote OS/ARCH)
│   └── curia.meta.json        (0644, {"version","git_sha","os","arch","sha256","protocol":"curia.remote.host-mux.v1"})
├── agent.sock                 (0600, host-wide UDS served by `curia remote-agent`)
├── workers/
│   └── <worker>/
│       ├── token              (0600, per-worker 256-bit secret, rotated on spawn/wake)
│       ├── initial.md         (0600, task prompt)
│       ├── agy-settings.json  (0600, optional agy statusline settings)
│       └── events-watch.lock  (0600, flock held while worker watch active)
└── work/
    └── <worker>/              (0700, default working directory when --dir omitted)
```

### 3.2 Version Probe & Atomic Upload Rules
1. **Remote architecture probe** (single lightweight SSH exec):
   - Runs `uname -s -m` + reads `~/.curia-remote/bin/curia.meta.json` (or `~/.curia-remote/bin/curia --version-json`).
   - Supported target matrix: `linux/amd64`, `linux/arm64`, `darwin/arm64`, `darwin/amd64`.
2. **Version matching rule**:
   - Local daemon computes expected `sha256` of its embedded or cached release binary for `(remote_os, remote_arch)`.
   - Skip upload **only if** remote `curia.meta.json` exists AND `meta.sha256 == expected_sha256` AND `meta.protocol == "curia.remote.host-mux.v1"` AND `~/.curia-remote/bin/curia` is executable.
3. **Atomic SFTP upload (MUST)**:
   - Ensure `~/.curia-remote` (`0700`) and `~/.curia-remote/bin` (`0700`).
   - Stream binary to `~/.curia-remote/bin/.curia.<pid>.<rand>.tmp` with mode `0755`.
   - Verify uploaded byte length (and remote SHA-256 via exec `sha256sum` / `shasum -a 256` or `curia --self-hash`).
   - Atomic `rename` to `~/.curia-remote/bin/curia` (safe even while an older `curia remote-agent` process is running on Linux/macOS), then atomically write `curia.meta.json`.
   - If the running `remote-agent` has a mismatched version, daemon gracefully closes Channel 1 stdin (triggering clean `remote-agent` exit) and opens a fresh Channel 1 with the newly deployed binary.
4. **Remote Hooks Staging**:
   - For `agy` workers, `curia remote-agent` (or SFTP staging) updates `<AGY_CONFIG_DIR|~/.gemini/config>/hooks.json` under `LOCK_EX` on `.hooks.json.curia.lock` with timestamped backup `.bak-curia-<ts>-<pid>`, installing group `"curia-worker"` pointing at `~/.curia-remote/bin/curia hook agent-<kind> agy` guarded by `[ -z "${CURIA_WORKER:-}" ]`.
5. **Cleanup on `shelve` / `close`**:
   - Daemon revokes worker token immediately in memory and instructs `remote-agent` to delete `~/.curia-remote/workers/<worker>/{token,initial.md,agy-settings.json,events-watch.lock}`.

---

## 4. Channel 1: Reverse Multiplexed RPC Stream & Per-Worker Token Security

Channel 1 carries **bidirectional NDJSON frames** (one JSON object per `\n`, max frame `2 MiB`) over the single SSH `session` stdin/stdout of `~/.curia-remote/bin/curia remote-agent --stdio`.

On the remote host, `curia remote-agent` listens on `~/.curia-remote/agent.sock` (`0600`) for all local worker CLI invocations (`curia report`, `curia hook`, `curia watch`, `curia statusline`).

### 4.1 Per-Worker Authentication & Isolation Boundary (CRITICAL SECURITY CONTRACT)
Even though all workers on a remote host share one SSH connection and one `agent.sock`, **strict per-worker isolation MUST NOT regress** compared to legacy `core/remote_bridge.py`:

1. **Per-worker token generation & rotation**:
   - Local daemon generates a unique `secrets.token_urlsafe(32)` token per worker (`>= 256` bits entropy), rotated on every `spawn` and `wake`.
   - Token is stored on remote host strictly at `~/.curia-remote/workers/<worker>/token` (`0600`) and injected via `CURIA_BRIDGE_TOKEN` (protected env var; user `host_env` MUST NOT override `CURIA_WORKER`, `CURIA_BRIDGE_SOCK`, `CURIA_BRIDGE_TOKEN`, `CURIA_HOME`, `CURIA_RC`).
2. **Mandatory daemon-side verification on EVERY RPC frame**:
   - Remote worker CLI reads `worker = $CURIA_WORKER` and `token = $CURIA_BRIDGE_TOKEN` (fallback `~/.curia-remote/workers/<worker>/token`) and attaches both to every frame sent through `agent.sock` → Channel 1.
   - Local daemon verifies:
     1. `worker` matches `^[a-z0-9][a-z0-9_-]*$` and is registered to **this exact `host_key`**.
     2. `constant_time_equal(frame.token, active_tokens[worker])` is `true`.
     3. If `params.name` is present, `params.name == frame.worker` (otherwise reject `"worker mismatch"`).
     4. `method` is in the strict allowlist below.
   - A compromised worker `A` on host `H` **cannot** submit reports, forge hooks, or read watch events for worker `B` on host `H` or for `secretary` (unless it can read `B`'s `0600` token under the same OS UID; even then, cross-host and non-allowlisted daemon methods remain impossible).
3. **Strict Remote RPC Allowlist**:
   - Allowed `method` values from remote workers:
     - `report` (submits report for `frame.worker` only)
     - `hook` (ONLY `event` in `{"agent-start", "agent-prompt", "agent-stop", "agent-exit"}`)
     - `watch.subscribe` / `watch.ack` / `watch.cancel` (ONLY for `owner = "worker:" + frame.worker`)
     - `statusline.query` (read-only quota/watch/ctx metadata for `frame.worker`)
     - `agent.heartbeat` (host-level ping/pong from `remote-agent`, authenticated by Channel 1 SSH session)
   - **Explicitly forbidden from Channel 1**: `worker.spawn`, `worker.close`, `send.message`, `queue.*`, `notice.*`, `memory.*`, `files.*`, `secretary-*` hooks, or any method targeting another worker.

### 4.2 Channel 1 Multiplexed Wire Frames
All frames carry a unique integer/string `stream_id` so concurrent `report`, `hook`, and multiple long-blocking `watch.subscribe` streams multiplex cleanly over the single SSH pipe without head-of-line blocking:

**Remote → Local (Request / Stream Control)**:
```json
{
  "v": 1,
  "stream_id": 17,
  "dir": "r2l",
  "worker": "api-fix",
  "token": "<256-bit worker token>",
  "method": "report | hook | watch.subscribe | watch.ack | watch.cancel | statusline.query",
  "params": {}
}
```

**Local → Remote (Unary Response / Pushed Watch Event / Host Command)**:
```json
{
  "v": 1,
  "stream_id": 17,
  "dir": "l2r",
  "kind": "response | stream_event | stream_end | host_cmd",
  "ok": true,
  "returncode": 0,
  "stdout": "",
  "stderr": "",
  "error": "",
  "payload": {}
}
```
- **Watch cancellation**: When a remote `curia watch` process disconnects from `agent.sock` (EOF/SIGTERM), `remote-agent` immediately sends `method: "watch.cancel"` for that `stream_id` so local daemon unsubscribes in `0ms` without leaking watchers.
- **Host-level commands (`dir: "l2r", kind: "host_cmd"`)**: Local daemon may invoke lightweight host-side operations over Channel 1 (`probe.sidebar`, `probe.host_check`, `worker.cleanup_files`, `worker.stage_files`), eliminating separate SSH exec round-trips for sidebar git/transcript probes.

---

## 5. Channel 2: Remote `tmux -CC` Persistent Control Stream

Channel 2 eliminates legacy `remote-view`, `ssh -t`, per-action `ssh tmux ...` subprocesses, and polling captures:

### 5.1 Session Command & Framing
- Executed on Channel 2 SSH `session` (non-PTY pipe, so `-C` is used per `core/tmux_control.py:_normalize_pipe_command`):
  ```sh
  tmux -C -u new-session -A -s curia-remote
  ```
- Parser obeys the exact `ControlProtocolParser` state machine frozen from `core/tmux_control.py`:
  - `%begin <ts> <num> <flags>` … `%end <ts> <num> <flags>` / `%error <ts> <num> <flags>` (strict `(ts, num, flags)` match; unsolicited blocks with `(flags & 1) == 0` ignored; command responses matched FIFO).
  - Unescaped `;`, `#`, and embedded newlines in outbound commands are rejected to guarantee FIFO framing integrity.
  - Octal payload decoding (`decode_tmux_octal`): `\NNN` 3-digit octal escapes and `\\`, preserving raw UTF-8 bytes under `-u`.

### 5.2 Async Event Handling & On-Demand Pane Muting
- **Events consumed on Channel 2**:
  - `%output <pane_id> <octal>` / `%extended-output <pane_id> <age_ms> ... : <octal>`
  - `%window-add`, `%window-close`, `%window-renamed`, `%layout-change`
  - `%subscription-changed` (`refresh-client -B curia-state:%*:...`)
  - `%pause`, `%continue`, `%pane-mode-changed`, `%exit`
- **Zero-idle bandwidth rule (MUST)**:
  - Immediately after attaching Channel 2 (and whenever `%window-add` arrives), daemon mutes unsubscribed panes via `refresh-client -f pause-after=5 -A "<pane_id>:off"`.
  - Only when a client subscribes to `/ws/pty/<remote_worker>` does daemon issue `refresh-client -A "<pane_id>:on"` and stream `%output` directly to the WebSocket.
  - When the last `/ws/pty` subscriber for that pane disconnects, daemon issues `refresh-client -A "<pane_id>:off"`.
  - Background TUI projection (`tui_projector`) runs on debounced quiet-window capture (`>= 250ms` after state change) instead of fixed-interval `ssh capture-pane` loops.
- **Input injection over Channel 2**:
  - Raw keystrokes (`/ws/pty`): `send-keys -H -t <pane_id> -- <hex...>` in `256`-byte chunks.
  - Multi-line text (`send`): `set-buffer` in `4096`-byte chunks into unique buffer `curia-cc-<12hex>` + `paste-buffer -p -d -b <buf> -t <pane_id>` + optional `Enter` after dialog/draft guard check.
  - Resize (`/ws/pty`): `refresh-client -C "@<wid>:<cols>x<rows>"`.

---

## 6. Conformance & Failure Mode Matrix

| Failure Scenario | Required Behavior |
|---|---|
| Remote host loses network mid-session | Keepalive detects within `45s`; local daemon marks `remote_hosts[].connected = false`, emits `state.updated`, closes active `/ws/pty` streams cleanly, reconnects with backoff; remote tmux windows stay alive uninterrupted. |
| Worker `A` sends RPC claiming `worker: "B"` or using invalid token | Daemon rejects frame with `ok: false, error: "unauthorized"` / `"worker mismatch"`, logs audit warning, never touches worker `B` state. |
| Remote host has no `python3` installed | Full lifecycle (`spawn`, `report`, `hook`, `watch`, `statusline`, `/ws/pty`, `shelve`, `close`) MUST succeed 100% using only the uploaded static Go `curia` binary and `tmux`. |
| Remote host binary version mismatch on daemon upgrade | Daemon atomically uploads new binary via SFTP temp+rename, restarts Channel 1 `remote-agent`, and seamlessly resumes control without interrupting running remote agent panes. |
