# `curia distill` — Pure Face-to-Face Dialog Distillation

`curia distill` extracts a **zero-noise, face-to-face dialog stream** (user prompts + surface secretary replies only) from secretary main sessions in pure Go (zero Python dependencies), achieving **~16x–20x compression (~95% denoising)**, and spawns a dedicated `distill-<YYYYMMDD>` worker to distill uncaptured personal working habits and systemic friction into approval-gated proposals for your private handbook (`~/.curia/handbook.md`).

## Positioning: `review` vs `distill` vs `sync`

| Command | Target Layer | Scope | Modification Gate |
|---|---|---|---|
| `curia review` | `prompts/secretary.md` + `memory/` | Universal rules applicable to every Curia user (tracked in the open-source repo); runs every 3 days. | Memory tidied directly (with backup); prompt diffs require `NEED_DECISION` approval. |
| `curia distill` | `~/.curia/handbook.md` | **Personal** cross-project collaboration preferences, communication style, decision boundaries, and systemic friction distilled from real face-to-face dialogs. | **Read-only until approved**: writes report to `~/.curia/reports/distill-<YYYYMMDD>.md` and asks via `NEED_DECISION` (`[新增]` / `[合并]` / `[删旧]`). Never edits `handbook.md`, `prompts/secretary.md`, or `GEMINI.md` without user confirmation. |
| `curia sync` | Private personal brain | Multi-device synchronization of `~/.curia/handbook.md`, `memory/`, and personal notes via your private Git repository. | Explicit sync command. |

## Usage

```sh
curia distill [--since 7d] [--dump-only] [--output PATH] [--dry-run] [--no-discuss] [--no-inbox]
```

### Flags

- `--since DURATION`: Time window to extract (default: `7d`). Accepts relative durations (`24h`, `7d`, `14d`, `30d`, `2w`, `1d12h`) or absolute dates/timestamps (`2026-12-22`, RFC3339).
- `--dump-only`: Extract the pure face-to-face dialog stream (including compression statistics header) to stdout or `--output <path>` without spawning a worker. Ideal for piping, inspection, or debugging.
- `-o, --output PATH`: Write `clean-dialog.md` to `PATH` (used with `--dump-only`, or overrides the default `$CURIA_HOME/work/distill-<YYYYMMDD>/clean-dialog.md` path).
- `--dry-run`: Run extraction, print compression stats and the rendered `prompts/distill.md` worker brief, without writing files or spawning a worker.
- `--no-discuss`: Exclude `--discuss` worker sessions.
- `--no-inbox`: Exclude offline inbox user messages.

### Examples

```sh
# Inspect compression ratio and pure dialog from the last 7 days
curia distill --since 7d --dump-only

# Export 30 days of pure dialog to a file
curia distill --since 30d --dump-only --output /tmp/dialog-30d.md

# Preview stats and worker prompt without side effects
curia distill --since 14d --dry-run

# Full distillation: extract to ~/.curia/work/distill-YYYYMMDD/clean-dialog.md and spawn worker
curia distill --since 7d
```

## Zero-Noise Extraction Rules (`internal/distill`)

### Included Sources
1. **Secretary main sessions**:
   - **Antigravity CLI (`agy`)**: `$AGY_DATA_DIR/brain/<sid>/.system_generated/logs/transcript.jsonl` (with `transcript_full.jsonl` hydration via `internal/transcript`), identified via `agy-secretary-sessions.json`, `agy-secretary-state.json`, `secretary.session`, and secretary markers.
   - **Claude Code (`claude`)**: `$CLAUDE_CONFIG_DIR/projects/<encoded-curia-home>/*.jsonl` and `secretary.session`.
2. **Optional lightweight sources** (enabled by default):
   - `--discuss` worker sessions (active or archived within the window).
   - User-originated offline inbox records (`umb.db` read-only / `events/*.json`, deduplicated against transcripts).

### Strictly Excluded
- **Worker sub-sessions & sidechains**: Sessions registered in `registry.json` or `history/`, Claude `subagents/`, `isSidechain: true`, non-secretary `agentName`/`customTitle` (including `review-*` and `distill-*` workers running in `$CURIA_HOME`), and transcripts carrying worker prompt markers.
- **Model & tool noise**: `thinking` / `thought` / `redacted_thinking`, `tool_use` / `functionCall`, `tool_result` / `functionResponse`, `isMeta`, and compact summaries.
- **System hooks & wakeups**: `<SYSTEM_MESSAGE>`, `<CONTEXT_SUMMARY>`, `<system-reminder>`, `<task-notification>`, `[curia] 秘书启动`, `[curia 通知]`, `[curia 进度]`, `[curia 异常]`, `[定时任务 ...]`, and silent turns (`curia silent` / bare placeholder punctuation).

### Preserved Face-to-Face Signal
- Real user prompts (including desktop/Workbench user messages and inline `[BatchReview ...]` / `[curia 划词批注...]` annotations).
- Uploaded images / documents normalized to compact `[attachment]` placeholders.
- Surface secretary replies shown to the user.

## Worker Workflow (`prompts/distill.md`)

In default mode, `curia distill`:
1. Writes the denoised Markdown stream to `$CURIA_HOME/work/distill-<YYYYMMDD>/clean-dialog.md`.
2. Spawns an isolated worker `distill-<YYYYMMDD>` (using `distill_agent`/`distill_model`, falling back to `review_agent`/`review_model`, then default `spawn`).
3. The worker reads `clean-dialog.md`, deduplicates against `$CURIA_HOME/handbook.md`, `$CURIA_HOME/memory/INDEX.md` (or `MEMORY.md`), and `prompts/secretary.md`, writes a structured report to `$CURIA_HOME/reports/distill-<YYYYMMDD>.md`, and submits `NEED_DECISION` proposals citing real user quotes.
4. Only after the user explicitly approves selected proposals does the worker apply those updates to `$CURIA_HOME/handbook.md`.
