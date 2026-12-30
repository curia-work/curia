# Curia

English | [中文](README.zh.md) | [curia.work](https://curia.work) | [GitHub](https://github.com/curia-work/curia)

An agent secretary in tmux — compiled to a **single static Go binary** (`CGO_ENABLED=0`) with **zero Python runtime dependencies**, an embedded HTTP/WS/UDS daemon, and an embedded zero-Electron Workbench Web/PWA UI.

You talk only to the secretary. It hands work out to subagents or to workers in their own tmux windows (local or remote over SSH), collects their reports, summarizes them, interrupts you only when it needs you, and keeps a searchable history you can trace back months later. The full design is in [DESIGN.md](DESIGN.md) (Chinese).

## Architecture at a Glance

- **Single static Go binary (`cmd/curia`)**: CLI, hooks, statusline (`curia-agy-statusline` symlink), lifecycle/watchdog, pure-Go SQLite UMB event store, BM25 memory engine, remote SSH multiplexer (`remote-mux` / `remote-agent`), and unified HTTP/WS/UDS daemon.
- **4 built-in core agent engines**:
  - `claude` — Claude Code (`claude`)
  - `agy` — Antigravity CLI (`agy`)
  - `codex` — OpenAI Codex CLI (`codex`)
  - `cursor` — Cursor Agent (`agent`)
- **External plugin extension point (`curia.plugin.stdio.v1`)**: Additional agents and integrations (e.g., `ttadk`, `telegram`, `calendar`, `rc` from `curia-work/curia-plugins`) live outside core in `~/.curia/plugins/` and communicate over a permission-gated JSON-RPC stdio protocol (see [`docs/contracts/plugin-stdio-v1.md`](docs/contracts/plugin-stdio-v1.md)).
- **Shared Workbench Web/PWA UI (`desktop/`)**: React + Vite + TypeScript frontend served directly by `curia daemon` / `curia ui` (no Electron).

## Install (from scratch)

Requirements:
- `tmux`
- At least one supported coding agent CLI on `PATH` (e.g. `claude`, `agy`, `codex`, or `agent`)
- Go toolchain (only needed when building from source; **no Python required at build or runtime**)

Build and install from source:

```sh
git clone https://github.com/curia-work/curia.git && cd curia
./install.sh          # builds CGO_ENABLED=0 static binary and installs ~/.local/bin/curia (+ curia-agy-statusline symlink)
curia init            # optional interactive setup & doctor check
curia                 # creates ~/.curia/ and opens the tmux session "curia" with the secretary
```

To embed the built Workbench Web UI into the static binary:

```sh
./install.sh --with-ui
```

For English CLI/dashboard output, set the language before starting (see [Language](#language)):

```sh
mkdir -p ~/.curia && echo '{"language": "en"}' > ~/.curia/config.json
```

The first time a worker starts in a new directory, Claude Code may ask whether you trust that
directory; answer it once in that window.

## Configuration: `~/.curia/config.json`

Written with defaults on the first run; omitted fields keep their defaults. Run `curia --restart` after editing.

| Field | Default | What it does |
|---|---|---|
| `secretary_agent` | `"claude"` | Secretary engine: `"claude"` or `"agy"` |
| `secretary_model` | `null` | Secretary model (`null` follows the agent's default; pinning a model avoids startup prompts) |
| `worker_model` | `"claude-sonnet-5-5"` | Default model for Claude Code workers (`curia spawn --model` overrides per worker; models ending in `[1m]` auto-configure 1M context window) |
| `worker_permission_mode` | `"auto"` | Workers' `--permission-mode` |
| `claude_args` | `["--dangerously-skip-permissions", "--allow-dangerously-skip-permissions"]` | Extra CLI arguments passed to Claude Code sessions (set to `[]` to omit) |
| `agy_worker_model` | `null` | Default model for `spawn --agent agy` (Antigravity CLI) |
| `agy_max_running` | `4` | Concurrency cap for local `agy` workers (`0`: unlimited) |
| `codex_worker_model` | `null` | Default model for `spawn --agent codex` (OpenAI Codex CLI; adds hooks to `$CODEX_HOME/hooks.json`) |
| `codex_args` | `["--dangerously-bypass-approvals-and-sandbox"]` | Extra CLI arguments for Codex workers |
| `cursor_worker_model` | `"gemini-4-neon[context=1m,reasoning_effort=high]"` | Default model for `spawn --agent cursor` (Cursor `agent` CLI; adds hooks to `~/.cursor/hooks.json`). Set `"network": {"useHttp1ForAgent": true}` in `~/.cursor/cli-config.json` to avoid HTTP/2 stalls |
| `cursor_max_running` | half CPU cores | Max concurrent active local Cursor workers (`0`: unlimited) |
| `cursor_nice` | `10` | `nice -n` priority for local Cursor workers (`0`: normal) |
| `delegate_agent` | `["cursor", "codex", "agy"]` | First available agent used by `curia delegate` when `--agent` is omitted |
| `delegate_model` | `null` | Default model for `curia delegate` (`null` uses the chosen agent's default) |
| `spawn_agent` / `spawn_model` | `null` / `null` | Default agent/model for `curia spawn` without `--agent` (`null` uses Claude Code on `worker_model`) |
| `review_agent` / `review_model` | `null` / `null` | Agent/model used by `curia review` |
| `distill_agent` / `distill_model` | `null` / `null` | Agent/model used by `curia distill` (falls back to `review_agent` / `review_model`, then default `spawn`) |
| `claude` / `agy` / `codex` / `cursor` | `"auto"` | Per-engine availability toggle (`"auto"`, `true`, or `false`) |
| `stale_days` | `7` | Days before open queue/to-do items are flagged in `curia stale` (`0`: off) |
| `review_every_days` | `3` | Days between automatic `curia review` prompts (`0`: never) |
| `idle_ask_minutes` | `[5, 15, 30]` | Minutes of idle time before nudging the secretary to ask pending queue items (`[]`: off) |
| `ask_overdue_minutes` | `30` | Minutes before an unasked queue item is surfaced as `[unasked]` (`0`: off) |
| `runaway_pool_share` / `runaway_usd` / `runaway_quiet_minutes` | `0.3` / `20` / `60` | Spend alerts for unbudgeted workers |
| `stall_minutes` / `retry_stall_minutes` / `waiting_stall_minutes` / `stall_cooldown_minutes` | `6` / `3` / `0` / `30` | Background watchdog stall detection thresholds (`0`: off) |
| `secretary_name` | `"secretary"` | Secretary session name |
| `tmux_session` | `"curia"` | tmux session hosting the secretary and workers |
| `daemon_host` / `daemon_port` | `"127.0.0.1"` / `17830` | Bind address for `curia daemon` (loopback only) |
| `dashboard` | `true` | Four-pane secretary tmux dashboard (`curia dashboard on|off`; `dashboard_side: "left"` places it on the left) |
| `language` | unset | `"en"` or `"zh"` (see [Language](#language)) |
| `claude_config_dir` | automatic | Override for `$CLAUDE_CONFIG_DIR` |

### Language

CLI output, dashboard panes, alerts, and hook context support English and Chinese.
Set `"language": "en"` (or `"zh"`) in `~/.curia/config.json` and run `curia --restart`.
When unset, Curia follows Claude Code's `settings.json` `language` field (English if English, else Chinese).

### With `tmux-resurrect` / `continuum`

Curia sets `@resurrect-skip on` on its tmux session so resurrect will not restore bare agent panes
without Curia's prompts and hooks. Use the built-in Go `curia resurrect-hook` in your `tmux.conf`:

```tmux
set -g @resurrect-processes 'claude agent codex cursor-agent'
set -g @resurrect-hook-post-save-layout 'curia resurrect-hook'
```

To verify: `curia resurrect-hook --check` should list Curia's panes as `(not saved: @resurrect-skip)`.

### Shift+Enter for a new line

`curia` enables tmux `extended-keys` (and `extkeys` for `xterm*` terminals) so Shift+Enter reaches
agents inside tmux. For kitty, add one line to `kitty.conf`:

```conf
map shift+enter send_text all \x1b[13;2u
```

## Common Commands

```sh
curia                             # attach/switch to tmux session "curia" (resuming the secretary)
curia --new                       # start a fresh secretary conversation
curia --restart                   # reload secretary prompt and hooks without disturbing workers
curia -d                          # start in background without attaching
curia doctor                      # check state dir, tools, core engines, plugins, and workspace trust
curia daemon start|stop|status    # manage the unified Go HTTP/WS/UDS daemon + embedded Workbench UI
curia ui                          # open the Workbench Web/PWA UI in browser
curia status [--all|--shelved]    # inspect active and shelved workers
curia spawn NAME [options]        # spawn a local or --host remote worker (supports --brief-file PATH)
curia host list|add|check|sync    # manage zero-Python SSH remote worker hosts
curia budget --until 20:00 --usd 100  # set a spending window across workers
curia cost --today                # inspect today's spend by worker and model
curia dashboard on|off            # toggle secretary tmux dashboard panes
curia notice add --from W "..."   # register a user to-do item
curia queue list|add|move|doctor  # manage the decision queue
curia memory search|doctor|brief  # BM25 memory index & project brief
curia history search|tail|reindex # search sharded worker history
curia review [--print]            # 3-day generic manual review & memory hygiene
curia distill [--since 7d] [--dump-only] [--dry-run]  # distill pure secretary dialogs into personal handbook.md proposals
curia sync [init|status|push|pull] # sync personal handbook, memory, lessons, notes & queues via private Git repo
curia plugin list|info|doctor     # inspect external plugins in ~/.curia/plugins/
curia sim claude happy            # launch a zero-subscription Go simulated worker
curia watchdog [--repair]         # check or repair background watchdog/reminders
```

## Evolution & Personal Brain (`review` / `distill` / `sync`)

Curia separates **universal secretary rules**, **your private working handbook**, and **multi-device sync** into a clean three-command loop:

| Command | Scope | What it maintains |
|---|---|---|
| `curia review` | Universal rules (open-source repo) | Runs every `review_every_days` (default `3`): tidies `memory/` and proposes generic rule diffs to `prompts/secretary.md` via `NEED_DECISION`. |
| `curia distill [--since 7d]` | Personal habits (`~/.curia/handbook.md`) | Strips tool calls, tool outputs, thinking, and system hooks from secretary main sessions (agy & Claude Code, ~16x–20x compression / ~95% denoising), then spawns `distill-<YYYYMMDD>` to output `~/.curia/reports/distill-<YYYYMMDD>.md` and approval-gated `[新增]`/`[合并]`/`[删旧]` handbook proposals. Never edits `handbook.md`, `prompts/secretary.md`, or `GEMINI.md` without approval. |
| `curia sync` | Multi-device personal brain | Private Git synchronization for your local personal brain (`handbook.md`, `memory/`, notes) across machines. |

Quick examples (see [`docs/distill.md`](docs/distill.md) for full details):

```sh
curia distill --since 7d --dump-only              # print zero-noise face-to-face dialog + compression stats
curia distill --since 14d --dump-only -o out.md   # dump 14 days of pure dialog to a file
curia distill --since 7d --dry-run                # preview stats and rendered worker brief without spawning
curia distill --since 7d                          # write clean-dialog.md and spawn distill-<YYYYMMDD> worker
```

## Multi-Device Private Git Sync & Personal Handbook

Sync your personal handbook, long-term memory, lessons, notes, and lightweight queues across machines using your own **private Git repository** — local-first, zero cloud hosting (full guide: [`docs/git-sync.md`](docs/git-sync.md)).

### 3-Step Quick Start

```sh
# 1. Create an empty *private* repository (e.g. git@github.com:<you>/curia-memory.git)
# 2. Initialize sync in $CURIA_HOME (writes strict whitelist .gitignore)
curia sync init git@github.com:<you>/curia-memory.git
# 3. Preview what will be synced, then run bidirectional sync
curia sync push --dry-run
curia sync
```

On a second device, run `curia sync init <remote-url>` followed by `curia sync pull` (then `curia sync` going forward). Additional subcommands: `curia sync status`, `curia sync push [-m "msg"] [--dry-run] [--force]`, and `curia sync pull [--rebase|--no-rebase]`.

### Strict Whitelist vs. Hard-Isolated Files

`$CURIA_HOME/.gitignore` starts with `*` on line 1 (default-deny everything) and enforces a strict allowlist plus a pre-push static secret scanner (`BEGIN ... PRIVATE KEY`, `ghp_`/`gho_`/`sk-`/`AKIA`…, aborting with `file:line` on match; `--force` overrides false positives only, never the whitelist):

| Synced (Strict Whitelist) | Never Synced (Hard-Isolated) |
|---|---|
| `handbook.md`, `memory/**/*.md` (incl. `INDEX.md`), `lessons.md`, `secretary-notes.md`, `queue.md`, `notices.md`, `history/INDEX.md`, `.gitignore` | `secrets/`, `*.env`, `*.token`, `*.key`, `*.pem`, `config.json`, `daemon.*`, `agy-quota.json`, `usage.json`, `workers/`, `work/`, `attachments/`, `backups/`, `logs/`, `reports/`, `reviews/`, `*.db`, `*.sqlite*` |

### Personal Handbook (`~/.curia/handbook.md`) Layering

- **Priority**: `$CURIA_HOME/handbook.md` (personal override layer) > plugin prompt hooks > open-source generic `prompts/secretary.md`.
- **Automatic & zero-config**: When `~/.curia/handbook.md` exists and is non-empty, Curia automatically appends it to the secretary prompt (for both Claude Code and `agy` secretaries) without touching `GEMINI.md`; when absent, zero impact and zero errors. Run `curia --restart` after updating `handbook.md` to reload immediately.
## External Plugins

Optional integrations and third-party/private agent adapters live outside this repository (for example,
`curia-work/curia-plugins` for `ttadk`, `telegram`, `calendar`, and `rc`). Place executable plugins under
`~/.curia/plugins/<name>` (or `~/.curia/plugins/<name>/run` with `plugin.json`), then inspect or grant
permissions via `curia plugin list` / `curia plugin doctor` / `curia plugin grant`.

See [`docs/contracts/plugin-stdio-v1.md`](docs/contracts/plugin-stdio-v1.md) for the full JSON-RPC
stdio plugin specification.

## Development & Verification

Use an isolated git worktree when developing Curia while an active secretary is running:

```sh
git worktree add ../curia-dev -b feat/my-change
cd ../curia-dev
make check-zero-python   # static gate: 0 .py files, 0 Python manifests
make test                # Go unit tests with -race
make test-e2e            # Layer-1 9-suite blackbox E2E + Layer-2 Mock-LLM E2E + zero-Python gate
make bench               # run pure-Go curia-bench (CLI cold-start, HTTP/WS, PTY echo, daemon RSS/CPU)
```

For the Workbench Web UI (`desktop/`):

```sh
cd desktop && npm ci && npm run typecheck && npm test && npm run build
```
