# vibe-usage

`vibe-usage` reads the token counters from Vibe's local session summaries and
reports usage per session — or aggregated by model, project, or day — with
optional cost estimation, delta tracking, and budget alerts.

![vibe-usage web dashboard with automatic Mistral pricing and inherited subagent models, light theme](docs/dashboard-light.png)

## Install

```sh
go build -o vibe-usage .
```

Prebuilt binaries for linux/darwin/windows (amd64/arm64) are attached to
GitHub releases, built with GoReleaser.

## Usage

```sh
vibe-usage                  # report over all sessions
vibe-usage --top 10         # only the 10 heaviest sessions
vibe-usage --today          # sessions active since local midnight
vibe-usage --week           # sessions active in the last 7 days (rolling)
vibe-usage --since 72h      # custom lookback: duration, date, or RFC3339
vibe-usage --by-model       # aggregate by model
vibe-usage --by-project     # aggregate by working directory
vibe-usage --by-day         # aggregate by day (local time)
vibe-usage --project ~/Apps/MyApp  # one project only
vibe-usage --cost           # estimate cost in USD (see below)
vibe-usage --refresh-prices # force a price update (normally automatic)
vibe-usage --delta          # only what accumulated since the previous run
vibe-usage --cost --delta --budget 5    # exit 3 when over budget
vibe-usage --csv            # spreadsheet-friendly output
vibe-usage --breakdown      # context composition after the report
vibe-usage --session abc123 # one session by ID or unique prefix
vibe-usage --roots-only     # exclude subagent sessions
vibe-usage --json           # machine-readable output
vibe-usage --watch          # refresh every 5s; clears the screen on a TTY
vibe-usage --strict         # exit non-zero on any session-file warning
vibe-usage --completions bash   # shell completion script
vibe-usage --serve          # web dashboard on http://127.0.0.1:8080
vibe-usage --compact        # one-line summary for shell prompts
vibe-usage --output report.txt  # write the report to a file
```

Exit codes: `0` success, `1` runtime error, `2` flag error, `3` budget exceeded.

## Flags

| Flag | Description |
| --- | --- |
| `--vibe-home DIR` | Vibe home (default `$VIBE_HOME` or `~/.vibe`) |
| `--session ID` | Show one session by full ID or unique prefix |
| `--roots-only` | Exclude subagent sessions |
| `--json` | Emit JSON (JSON Lines with `--watch`) |
| `--csv` | Emit CSV instead of the human table (mutually exclusive with `--json`) |
| `--watch` | Refresh until Ctrl+C |
| `--interval D` | Refresh interval for `--watch` (default `5s`) |
| `--top N` | Show only the top N sessions by total tokens; the summary still covers all matched sessions |
| `--by-model`, `--by-project`, `--by-day` | Aggregate instead of listing sessions (mutually exclusive) |
| `--project DIR` | Only sessions whose working directory is under DIR |
| `--since VALUE` | Only sessions active since a duration (`72h`), date (`2006-01-02`, local midnight), or RFC3339 time |
| `--today`, `--week` | Time-filter shortcuts (mutually exclusive with `--since` and each other) |
| `--delta` | Report only usage accumulated since the previous run (uses a state file) |
| `--state FILE` | Delta state file (default `<user cache dir>/vibe-usage/state.json`) |
| `--cost` | Estimate cost in USD using automatically cached Mistral prices |
| `--prices FILE` | Explicit price table file; disables automatic downloads |
| `--refresh-prices` | Force an immediate Mistral price update (normally automatic when the cache is missing or over 24 hours old) |
| `--budget USD` | Exit with code 3 when the estimated cost exceeds USD (requires `--cost`) |
| `--include-archived` | Include archived sessions (excluded by default, with a warning) |
| `--breakdown` | Print the context breakdown (system/tools/skills/conversation) after the report |
| `--strict` | Exit non-zero if any session file produces warnings |
| `--completions SHELL` | Print a completion script for `bash`, `zsh`, or `fish` and exit |
| `--serve` | Serve the web dashboard over HTTP instead of printing a report |
| `--addr ADDR` | Listen address for `--serve` (default `127.0.0.1:8080`) |
| `--auth-token TOKEN` | Require HTTP basic auth (user `vibe`, password TOKEN) for `--serve` |
| `--compact` | Print a single-line summary (for shell prompts and statuslines) |
| `--config FILE` | Config file with default flag values (default `<user config dir>/vibe-usage/config.json`) |
| `--output FILE` | Write the report to FILE instead of stdout |
| `--version` | Print version and exit |

The human report shows per-session `CONTEXT` (current context window) and
`SHARE` (percentage of the report's total tokens) columns, a cache hit rate,
and total current context tokens in the summary.

## Delta mode: true period usage

Vibe only keeps *current* cumulative counters on disk: old journal records and
generation checkpoints are pruned, so historical per-period usage **cannot be
reconstructed** from existing files. `--delta` solves this going forward — it
snapshots every session's counters to a state file and reports only what
changed since the previous run:

```sh
vibe-usage --delta                         # first run: full totals + baseline saved
vibe-usage --delta                         # later: only the increase since last run
vibe-usage --delta --watch --interval 60s  # per-minute deltas
```

Combine with cron for real accounting (cron mails you on the exit-3 alert):

```cron
# crontab: daily report of the last 24h; exit 3 when the estimate exceeds $5
0 23 * * *  vibe-usage --delta --cost --budget 5
```

Notes:

- The first run (or a missing/corrupt state file) shows full totals and saves
  a baseline, with a note on stderr.
- Sessions with no change are omitted; decreasing counters are clamped to zero
  with a warning.
- The state file is written atomically after each successful report; in watch
  mode every tick becomes the next baseline.
- `--delta` composes with the other filters (`--project`, `--today`,
  `--by-model`, `--cost`, ...), so a delta report can be grouped and priced.

## Web UI

`vibe-usage --serve` starts a local web dashboard (default
<http://127.0.0.1:8080>, override with `--addr`):

```sh
vibe-usage --serve
vibe-usage --serve --addr 127.0.0.1:9000 --cost
```

The dashboard is server-rendered with Go's `html/template` and hand-written
CSS — **no JavaScript, no Node, no external dependencies**. The template and
stylesheet are embedded in the binary via `go:embed`. It offers:

- summary cards (sessions, tokens, cache hit rate, context, and cost with `--cost` using automatically cached Mistral prices)
- model labels that distinguish directly recorded models from parent-inherited subagent models
- a filter form (GET, no JS): session ID prefix, title substring, project,
  period, grouping, rows per page, roots-only, archived
- **sortable columns**: click a header to sort, click again to reverse; the
  active column shows an arrow and filters are preserved
- **click any session row** for a detail page: usage cards, full metadata
  (IDs, model, project, timestamps, source file), a subagent session list
  with links, and the context breakdown; parent/root links and the back link
  preserve your filters
- **pagination** when a per-page row count is set, with prev/next links
- a **daily trend chart** (CSS only) above the table, respecting all filters
- **export links** (CSV / JSON) downloading the full filtered report
- a **theme switch** (System / Light / Dark) in the header, persisted in a
  cookie via a small POST form — no JavaScript; System follows the OS setting
- CSS bar charts in the Total column (decorative; the numbers are also text)
- the table fits the screen: long text cells ellipsize and secondary columns
  (context, status, model, project, input/output, share) collapse
  responsively as the window narrows, with the wrapper scrolling only as a
  last resort
- light/dark themes via explicit token blocks keyed on `color-scheme` and
  `data-theme` on `<html>`
- optional auto-refresh through the Refresh select (a `<meta refresh>` tag,
  still no JS)

Dark theme, with the same automatic prices and inherited-model labels:

![vibe-usage web dashboard with automatic Mistral pricing and inherited subagent models, dark theme](docs/dashboard-dark.png)

Subagent session detail page, showing its inherited model and automatically priced usage:

![vibe-usage subagent session detail with inherited model](docs/session-detail.png)

It binds to localhost by default. To expose it beyond localhost, set
`--auth-token TOKEN` to require HTTP basic auth (username `vibe`, password
TOKEN, compared in constant time); without it there is **no authentication**,
so do not expose an unprotected instance to untrusted networks. In serve mode
only `--vibe-home`, `--cost`, `--prices`, `--refresh-prices`, `--addr`, and
`--auth-token` apply; the report-output flags are ignored.

## Compact output

`--compact` prints a single line for shell prompts and statuslines:

```sh
$ vibe-usage --compact --today
since 2026-12-23 · 9 sessions · 207.2M tok · 97% cache
```

The line shows the active filters, session count, total tokens (K/M/B
suffixes), estimated cost with `--cost`, and cache hit rate. It composes with
`--watch` for a live-updating status line.

## Configuration file

Default flag values can live in `<user config dir>/vibe-usage/config.json`
(override with `--config FILE`). The command line always wins; unknown keys
warn; invalid values error. Example:

```json
{
  "cost": true,
  "top": 20,
  "interval": "10s"
}
```

## Data accuracy warnings

The tool surfaces data problems instead of silently summing them:

- sessions with **no model**, or models **missing from the price table**, are
  priced at the default rate — with `--cost` a warning states how many
  sessions and tokens that covers;
- a prices file older than **30 days** triggers a staleness warning;
- impossible counters (negative counts, cached input exceeding input, total
  differing from input + output) warn per session;
- an unknown `listing-summary.json` `summary_version` warns that fields may
  be misread.

Warnings go to stderr, the JSON `warnings` field, and the web UI warnings
panel; `--strict` turns them into a hard failure.

## Cost estimation

`--cost` multiplies token counts by a price table in USD per million tokens.
Cached input tokens are billed at the `cached_input` rate and subtracted from
the billable input, so they are never double-counted. Models without an entry
use the `default` price.

By default, `--cost` downloads current prices from Mistral's official
[pricing documentation](https://docs.mistral.ai/inference/pricing) and its
linked model pages. The downloaded table is cached at
`<user cache dir>/vibe-usage/mistral-prices.json` and refreshed when missing or
more than **24 hours old**. A fresh cache needs no network access. If a refresh
fails, the tool warns and uses the existing cache, custom prices, or built-in
fallbacks.

The optional custom file `<user config dir>/vibe-usage/prices.json` (usually
`~/.config/vibe-usage/prices.json`) is merged field-wise over the cache and
built-in **example** prices. Passing `--prices FILE` explicitly disables
automatic downloads and loads that file over the built-ins instead:

- a zero field means "inherit" (a price cannot be set to zero);
- model entries inherit unset fields from the effective default;
- a missing or invalid explicit `--prices` file is a hard error; an invalid
  optional custom file produces a warning.

The downloader records every listed API model ID and alias. It includes only
models with input **and** output rates per million tokens; audio, OCR, and
embedding-only prices are excluded. When Mistral lists no separate cached-input
rate, cached tokens use the standard input rate. Skipped model pages produce
warnings.

To force an update without waiting for the cache to expire:

```sh
vibe-usage --refresh-prices         # update the cache
vibe-usage --refresh-prices --cost  # update the cache and report immediately
```

Reports without `--cost` never access the network. Use explicit `--prices` when
you want fully offline, custom pricing.

## Budget guard

`--budget USD` (requires `--cost`) exits with code **3** when the report's
estimated cost exceeds the budget. The report is still printed first, so the
output is never lost. The budget applies to whatever the report covers —
combine with `--delta` or `--today` for period budgets. In `--watch` mode the
watch stops when the budget is tripped.

## CSV output

`--csv` emits one row per session (or per group with `--by-*`) with a stable
column layout: `session_id, parent_id, root_id, title, status, model, project,
created_at, last_active, input_tokens, output_tokens, total_tokens,
cached_input_tokens, context_tokens, cost_usd, archived, source,
model_inherited`. The `cost_usd` column is empty unless `--cost` is enabled.

## Context columns and breakdown

The `CONTEXT` column and the summary's "Context tokens" line come from
`contextUsage` / `context_usage` — the session's **current context window**.
`--breakdown` appends the aggregate composition from `context-breakdown.json`
(system / tools / skills / conversation). The two files measure different
things (their totals differ), so they are reported separately.

## Shell completions

Scripts are generated from the flag registry, so they always list every flag:

```sh
vibe-usage --completions bash > ~/.local/share/bash-completion/completions/vibe-usage
vibe-usage --completions zsh  > ~/.zfunc/_vibe-usage   # add ~/.zfunc to fpath
vibe-usage --completions fish > ~/.config/fish/completions/vibe-usage.fish
```

## Archived sessions

Sessions with `archived_at` set in `meta.json` are excluded from reports by
default, with a warning naming the count. `--include-archived` includes them.

## Time filters caveat

Token counters in Vibe's session files are **cumulative per session**, not
per day. `--since`, `--today`, and `--week` select sessions *active* since the
cutoff, but the totals are those sessions' lifetime totals, not usage within
the window. Sessions with no discoverable timestamp are excluded from a
time-filtered report (with a warning). For true per-period usage, use
`--delta` (see above).

## Data source and schema coupling

The tool reads `<vibe-home>/logs/session/unified/<session>/`:

- `listing-summary.json` (preferred): `entry.session.tokenUsage`,
  `entry.session.contextUsage`, `entry.session.createdAt`/`updatedAt`
  (unix milliseconds), `entry.metadata.cwd`/`active_model`
- `meta.json` (fallback, also read for enrichment): `token_usage`,
  `context_usage`/`context_tokens`, `start_time`/`end_time`/`bumped_at`
  (RFC3339), `archived_at`, `environment.working_directory`,
  `config.active_model`
- `context-breakdown.json` (optional): system/tools/skills/conversation
  composition

Both listing and meta are read for every session; the primary source provides
the usage counters and the other fills empty fields (title, model, working
directory, context, archived). Last-activity timestamps fall back to the
source file's mtime when the JSON has none. If Vibe changes these internal
files, this tool breaks: parse problems surface as warnings on stderr and in
the JSON `warnings` field, and `--strict` turns them into a hard failure.

When a child session's model is empty, the tool walks its parent links and uses
the nearest known model. Inherited values appear as `model (inherited)` in the
CLI and web UI, and as `model_inherited: true` in JSON and CSV. This is an
inference for subagent summaries that omit the model; verify it for custom
agents whose model overrides are not recorded in the logs. Sessions with no
resolvable ancestor still produce the no-model pricing warning.

Watch mode caches parsed sessions and only re-reads files whose size or mtime
changed. Model inheritance is recomputed after each load so parent updates
propagate to children.

## Development

```sh
go vet ./...
go test ./... -cover
```

## Releasing

Push a `v*` tag; the release workflow builds archives with GoReleaser
(`.goreleaser.yaml`) for linux/darwin/windows on amd64/arm64 and attaches them
to a GitHub release. Locally: `goreleaser release --snapshot`.
