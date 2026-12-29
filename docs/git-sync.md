# Multi-Device Private Git Sync & Personal Handbook (`curia sync`)

Curia stores your secretary's personal rules, long-term memory, lessons, working notes, and lightweight queues locally under `$CURIA_HOME` (default `~/.curia`). `curia sync` synchronizes **only** those personal knowledge files across machines using **your own private Git repository** — local-first, zero cloud hosting, and strict secret isolation.

---

## 3-Step Quick Start (Multi-Device)

### Device A (First Machine)

```sh
# 1. Create an empty *private* repository on GitHub / GitLab / self-hosted Git
#    (for example: git@github.com:<you>/curia-memory.git)

# 2. Initialize sync in $CURIA_HOME (writes the strict whitelist .gitignore)
curia sync init git@github.com:<you>/curia-memory.git

# 3. Preview what will be synced, then run bidirectional sync
curia sync push --dry-run
curia sync
```

### Device B (Second Machine)

```sh
# 1. Point Device B at the same private repository
curia sync init git@github.com:<you>/curia-memory.git

# 2. Safely pull existing handbook, memory, and queues (local secrets/config.json stay untouched)
curia sync pull

# 3. From now on, run one command whenever you switch devices
curia sync
```

---

## CLI Reference

| Command | Description |
|---|---|
| `curia sync` | Bidirectional sync (`curia sync pull && curia sync push`). Prints a quick-start guide when sync is not yet initialized. |
| `curia sync init <remote-url> [--branch main] [--json]` | Initializes a Git repo in `$CURIA_HOME` (or idempotently updates `origin` and `.gitignore` if already initialized), validates the remote URL, and warns if the remote branch already has commits so you can pull first. |
| `curia sync status [--json]` | Displays remote URL, active branch, ahead/behind commit counts, pending local changes, active conflict state, and whitelisted file summary. |
| `curia sync push [-m "msg"] [--dry-run] [--force] [--json]` | Re-applies the whitelist `.gitignore`, stages **only** whitelisted paths, runs the pre-push secret guard & size guard, commits with hostname + timestamp (or `-m`), and pushes. Exits cleanly when already up to date; prints clear guidance on non-fast-forward rejection. |
| `curia sync pull [--rebase\|--no-rebase] [--json]` | Safely fetches and integrates remote updates using `git pull --rebase --autostash` by default (`--no-rebase` uses merge). Never silently destroys local files on conflict; prints every conflicted file with exact resolve and rollback commands. |

---

## Security Boundary: Strict Whitelist vs. Hard-Isolated Files

`curia sync` uses a **default-deny `.gitignore`** whose very first line is `*`, followed by explicit `!` allowlist entries and defense-in-depth hard exclusions. In addition, the Go CLI enforces the same whitelist in code before staging or pushing and refuses to push if any forbidden path was manually force-added to Git.

| Category | Synced (Strict Whitelist) | Never Synced (Hard-Isolated) |
|---|---|---|
| **Personal manual & knowledge** | `handbook.md`, `memory/**/*.md` (incl. `memory/INDEX.md`), `lessons.md`, `secretary-notes.md` | `GEMINI.md`, `secretary-prompt.md`, `secretary-settings.json` |
| **Lightweight state** | `queue.md`, `notices.md`, `history/INDEX.md`, `.gitignore` | `history/20*.md` raw shards, `reports/`, `reviews/`, `registry.json` |
| **Secrets & credentials** | *(none — ever)* | `secrets/`, `**/secrets/`, `.env`, `.env.*`, `*.env`, `*.token`, `*.key`, `*.pem`, `*.p12`, `*.pfx` |
| **Machine-local config & runtime** | *(none — ever)* | `config.json`, `daemon.json`, `daemon.sock`, `daemon.log`, `agy-quota.json`, `usage.json`, `workers/`, `work/`, `attachments/`, `backups/`, `logs/`, `*.db`, `*.db-wal`, `*.db-shm`, `*.sqlite*` |

### Pre-Push Secret Guard

Before every `curia sync push` (including `--dry-run`), Curia scans staged and unpushed files line by line for accidental credential leaks:

- Private key headers (`-----BEGIN ... PRIVATE KEY-----`)
- GitHub tokens (`ghp_`, `gho_`, `ghu_`, `ghs_`, `ghr_`, `github_pat_`)
- API secret keys (`sk-`, `sk-ant-`, `sk-proj-`)
- AWS access key IDs (`AKIA...`, `ASIA...`)
- Google API keys (`AIza...`), Slack tokens (`xox...`), GitLab PATs (`glpat-...`)

If any pattern matches, the commit is **aborted immediately** and the staged index is reset, showing the exact `file:line`, rule name, and a redacted preview (never printing raw secret values). Only if you have confirmed a false positive can you override the scan with `curia sync push --force`. Note that `--force` **never** bypasses the strict file whitelist (`secrets/`, `*.token`, `config.json`, etc. remain permanently blocked).

---

## Personal Handbook (`$CURIA_HOME/handbook.md`) Layering & Priority

Curia separates the **open-source generic secretary manual** from **your personal operating rules**:

```text
Priority (highest -> lowest):
  1. $CURIA_HOME/handbook.md       <- Your personal handbook (synced privately via `curia sync`)
  2. External plugin prompt hooks  <- Installed plugins in `$CURIA_HOME/plugins/`
  3. prompts/secretary.md          <- Open-source generic Curia defaults
```

- **Automatic loading**: Whenever `$CURIA_HOME/handbook.md` exists and is non-empty, Curia automatically appends it to the rendered secretary prompt (`secretary-prompt.md`) and startup context for both Claude Code and Antigravity CLI (`agy`) secretaries, explicitly marked as overriding generic defaults.
- **No `GEMINI.md` edits required**: `GEMINI.md` stays a static pointer so `agy` prompt caching is never invalidated mid-session.
- **Zero impact when absent**: If `$CURIA_HOME/handbook.md` does not exist or is blank, behavior is completely unchanged with zero warnings or errors.
- **Applying edits**: After editing or pulling a new `handbook.md`, run `curia --restart` to reload the secretary prompt without disturbing running workers.

---

## Conflict Recovery

If two devices edit the same lines of a file (e.g., `handbook.md` or `queue.md`) before syncing, `curia sync pull` stops safely without overwriting your local edits and prints the exact commands:

```sh
# 1. Inspect and resolve conflict markers in the listed file(s)
# 2. Continue the rebase:
git -C ~/.curia add <conflicted-file>
git -C ~/.curia rebase --continue

# Or abort and restore your local branch to its pre-pull state:
git -C ~/.curia rebase --abort
```
