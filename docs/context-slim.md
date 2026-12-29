# Secretary Context Slimming (Scheme A: Stateless Ingress Slimming)

Curia's secretary context window is the proxy for the user's attention. Scheme A reduces high-noise tokens **strictly before content enters the context window**, without ever mutating prior turns:

- **100% Prompt Prefix Cache Preservation**: No history rewriting, no mid-session `GEMINI.md` edits.
- **Zero Information Loss**: Whenever output or a worker report is condensed, 100% of the raw original content is atomically written to `$CURIA_HOME/reports/` and referenced by absolute path so the secretary can `read_file` on demand.
- **Pure Go, Zero Python**: Implemented natively across `internal/hooks`, `internal/uds`, `internal/worker`, `internal/slim`, and `internal/cli`.

## Why Ingress Slimming Instead of `PostToolUse` Stdout Rewriting

Verified against local `agy` (`hooks.json` schema) and Claude Code hook contracts:
- `agy`'s `PostToolUse` hook receives `toolCall` metadata (`id`, `name`, `args`, `error`) and supports `overwriteResult`, **but does not receive the original tool stdout** in its stdin payload — it can only replace blindly, not compress or summarize real stdout.
- Claude Code's `PostToolUse` hook can append `additionalContext`, **not rewrite** tool stdout.

Accordingly, Curia never fakes stdout rewriting in `PostToolUse`. Instead, noise is slimmed at the actual ingress boundaries below.

## 1. PreInvocation `[curia 进度]` Deduplication & Truncation

In `internal/hooks/secretary_hooks.go` (`takeProgress`), queued `PROGRESS` / `WAITING` updates accumulated between turns are:
- **Collapsed per worker**: Multiple updates from the same worker fold into **only the latest 1 entry**, preserving chronological order by each worker's latest arrival.
- **Annotated when collapsed**: Omitted earlier entries add a compact suffix: `(已合并省略 N 条更早进度)` / `(N earlier progress updates collapsed)`.
- **Bounded per line**: Whitespace is normalized and each summary is capped at `200` runes (≤ 240).

## 2. Worker Long Report & `curia watch` Structured Card Offload

In `internal/uds/service.go` (`reportDigest`, invoked before publishing to UMB / `alerts/` for `curia watch` delivery):
- **Compact thresholds** (configurable via env or `config.json`):
  - Default: `> 900` runes OR `> 14` lines.
  - Env overrides: `CURIA_REPORT_SLIM_MAX_CHARS` (alias `CURIA_REPORT_SLIM_CHARS`), `CURIA_REPORT_SLIM_MAX_LINES` (alias `CURIA_REPORT_SLIM_LINES`).
  - `config.json` keys: `report_slim_max_chars`, `report_slim_max_lines` (`<= 0` disables that threshold).
- **Atomic full offload**: Full raw report text is atomically saved to `$CURIA_HOME/reports/<worker>-report-<ts>.md`.
- **High-density structured card**:
  - `TYPE` + single-line `DID` (≤ 220 runes)
  - `RESULT` head + tail key points (≤ 6 lines)
  - `DECISIONS` (if present and non-trivial)
  - `ISSUE` / `NOTIFY` / `TODO` (compact when present)
  - `完整原文: <abs-path>` / `Full report: <abs-path>`
- **`NEED_DECISION` protection**: The `ASK` question and option block is **never truncated** (and top-level field parsing only splits on recognized Curia report headers, so `A:` / `B:` option lines stay intact inside `ASK`), ensuring the secretary can present choices to the user immediately without a second file read.

## 3. Native Secretary-Mode CLI Slimming

When `CURIA_SECRETARY` is set (and safely across all modes for whitespace/line caps):
- `curia peek`: defaults to `12` lines in secretary mode (was `15`), collapses wide horizontal padding spaces, deduplicates consecutive identical lines, and caps non-`--raw` lines to `220` runes.
- `curia status`: trims trailing padding whitespace on every row, truncates long model/reminder/notice fields, and hides always-empty placeholder columns (`tokens` / `$ today`) in secretary compact mode.
- `curia history search` / `tail`: defaults to `10` entries in secretary mode (was `20` / `15`; explicit `--limit` / `N` always respected).
- Startup briefing `secretary-notes.md` excerpt: default cap tightened from `1200` to `800` runes (configurable via `briefing_notes_max` / `CURIA_BRIEFING_NOTES_MAX`), keeping the full file path pointer.

## 4. General Command Output Slimmer (`curia slim`)

`curia slim` wraps or pipes arbitrary high-noise shell commands:

```sh
# Pipe mode (reads stdin)
gh api repos/curia-work/curia/pulls | curia slim --label gh

# Command wrapper mode (preserves exact child exit code, merges stdout+stderr)
curia slim --label cargo -- cargo test --all
curia slim --max-bytes 4096 --head 15 --tail 20 --label diff -- git diff main
```

Behavior:
- **Below `--max-bytes`** (default `3072`, env override `CURIA_SLIM_MAX_BYTES`): verbatim passthrough, no disk file created.
- **Above `--max-bytes`**: atomically writes 100% raw bytes to `$CURIA_HOME/reports/slim-<ts>-<label>.log` and prints:
  - First `--head` lines (default `20`)
  - Extracted high-signal lines from the omitted middle (`ERROR`/`FAIL`/`WARN`/`PASS`/`Summary`/`https?://...`, prioritizing errors, tagged with `[L<line>]` for direct `read_file` lookup)
  - Last `--tail` lines (default `25`)
  - Footer: `完整输出 (X KB, Y 行): <绝对路径>` (or English equivalent when `language: "en"`)
- **Exit codes**: In `-- <cmd> [args...]` or `--cmd` mode, `curia slim` preserves the child command's exact exit code (including non-zero exits and signal exits `128 + sig`).
