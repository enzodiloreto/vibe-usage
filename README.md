# vibe-usage

`vibe-usage` reads the token counters from Vibe's local session summaries and
reports usage per session — or aggregated by model, project, or day — with
optional cost estimation, delta tracking, recorded history, and budget alerts.

![vibe-usage recorded-history dashboard with custom since, recorder status, and budget status, light theme](docs/dashboard-light.png)

_The screenshots use a synthetic demo workspace with four recorded snapshots._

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
vibe-usage --history        # record a snapshot; keep the live cumulative report
vibe-usage --history --today # recorded usage since local midnight
vibe-usage --history --week --by-day    # recorded daily usage for the last 7 days
vibe-usage --history --delta --cost --budget 5 # budget the latest recorded interval
vibe-usage --csv            # spreadsheet-friendly output
vibe-usage --breakdown      # context composition after the report
vibe-usage --session abc123 # one session by ID or unique prefix
vibe-usage --roots-only     # exclude subagent sessions
vibe-usage --json           # machine-readable output
vibe-usage --watch          # refresh every 5s; clears the screen on a TTY
vibe-usage --strict         # exit non-zero on any data warning (not notices)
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
| `--history` | Record append-only JSONL snapshots and use recorded deltas for period, grouping, delta, and budget reports |
| `--history-file FILE` | History file (default `<user cache dir>/vibe-usage/history.jsonl`); implies `--history` |
| `--cost` | Estimate cost in USD using automatically cached Mistral prices |
| `--prices FILE` | Explicit price table file; disables automatic downloads |
| `--refresh-prices` | Force an immediate Mistral price update (normally automatic when the cache is missing or over 24 hours old) |
| `--budget USD` | Exit with code 3 when the estimated cost exceeds USD (requires `--cost`) |
| `--include-archived` | Include archived sessions (excluded by default, with a warning) |
| `--breakdown` | Print the context breakdown (system/tools/skills/conversation) after the report |
| `--strict` | Exit non-zero on data warnings; informational history notices do not fail |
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

## Recorded history

`--history` enables an append-only, versioned JSONL history. It is opt-in so
existing reports and legacy `--delta` state files keep their current behavior.
The default file is `<user cache dir>/vibe-usage/history.jsonl`; use
`--history-file FILE` to choose another path (this also enables `--history`).
The file is written with owner-only permissions and writers are serialized with
a lock file, including writers in other processes. Crash recovery may truncate
only an incomplete, unterminated tail; complete JSONL records are never
rewritten. A snapshot whose timestamp predates the latest appended record is
skipped with a warning so a delayed writer cannot create a false counter reset.

```sh
vibe-usage --history                         # record a baseline; show live totals
vibe-usage --history --watch --interval 60s # record every watch tick
vibe-usage --history --today                 # recorded usage since local midnight
vibe-usage --history --week --by-day         # recorded daily groups
vibe-usage --history --delta                 # latest recorded interval
vibe-usage --history --serve                 # read recorded history in the dashboard
```

Each CLI report and watch tick records a timestamped snapshot of every
session's cumulative counters. Dashboard index and export requests are
read-only: run a CLI report, `--history --watch`, or a scheduled recorder to
write snapshots, then start `--history --serve` to read them. This prevents
web polls from stealing CLI delta intervals or growing the file on every
request. Snapshots retain session metadata needed for filtering and pricing,
including sessions that later disappear from Vibe's current log directory.

The first snapshot is a **baseline**, not a claim about earlier usage. Until a
second snapshot exists, period, grouped, delta, and budget reports fall back to
the legacy current-counter display and emit an informational notice. Once intervals are available:

- `--since`, `--today`, and `--week` sum recorded deltas whose interval ends
  within the requested period; `--by-day` uses the interval end's local day.
  An interval crossing midnight is therefore assigned to its ending snapshot,
  not split between days. Use a shorter watch interval for finer granularity.
- `--by-model`, `--by-project`, and `--by-day` aggregate recorded deltas when
  history is enabled. Plain `--history` without a period, grouping, `--delta`,
  or `--budget` remains a live cumulative report.
- Historical reports do not synthesize current context windows or context
  breakdowns; those remain available only in live session-detail views.
- `--history --delta` reports only the latest recorded interval (normally the
  latest adjacent-snapshot pair).
  Costs and `--budget` use the same recorded usage as the report, so a period
  or delta budget is not calculated from lifetime counters. Prices are the
  table loaded for the current report; history does not retain a separate
  historical price series.
- A session first observed after the baseline contributes its current counters
  as a new session. If a session is temporarily missing from a snapshot, its
  next delta is measured from its last valid sighting rather than counting its
  lifetime again. A full primary-counter reset starts a new epoch; an isolated
  decrease clamps only the affected field. Decreases and corrupt records emit
  warnings, and negative deltas are never emitted.
- If an existing legacy `--state` file is present when the history is empty,
  it is imported as the first baseline before the current snapshot. Usage
  before that baseline cannot be reconstructed and is marked as unavailable in
  human output, JSON (`history` and `notices`), and the web UI. A baseline
  dated after the current snapshot is rejected with a warning. History mode
  does not rewrite the legacy state file after migration; use separate state
  paths if you intentionally mix legacy and history modes.

History is stored separately from Vibe's internal session files. Deleting the
history file starts a new baseline (or reimports an existing legacy state);
it does not restore earlier usage. The legacy `--delta` mode continues to use
`--state` exactly as before unless `--history` is also enabled.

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
  period, custom `since` (duration, local date, or RFC3339), grouping, rows per
  page, roots-only, archived, and latest recorded delta (`delta=1`, requires
  `--history`)
- **sortable columns**: click a header to sort, click again to reverse; the
  active column shows an arrow and filters are preserved
- **click any session row** for a detail page: live views retain usage cards,
  full metadata, subagent links, and context breakdown; historical views show
  recorded cards and per-day/model/project buckets instead. Parent/root links
  and the back link preserve your filters
- **pagination** when a per-page row count is set, with prev/next links
- a **daily trend chart** (CSS only) above the table, respecting all filters;
  with `--history` it uses recorded deltas and labels the ending-snapshot
  convention, otherwise it uses the legacy last-active-day grouping
- **export links** (CSV / JSON) downloading the full filtered report, using
  recorded deltas for historical filters when history is enabled
- separate **notes** for expected history-coverage limits and **warnings** for
  data problems; notes do not trigger `--strict`
- a **recorder status banner** showing history enabled/disabled, snapshot count,
  last snapshot, file path, and the external CLI/watch/cron recorder requirement;
  it does not claim to detect a running process
- a **budget status banner** when started with `--budget`: estimated cost,
  remaining/overage, and whether the current view uses live counters or recorded
  deltas. HTTP displays the status rather than exiting with the CLI's code 3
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

Custom periods and latest-delta views are ordinary bookmarkable URLs, and the
same parameters are preserved by exports and detail links:

```text
/?period=custom&since=72h
/?period=custom&since=2026-12-01T00:00:00Z
/?delta=1
/session/abc123?delta=1
```

The latest-delta view shows only the most recent recorded interval:

![vibe-usage latest recorded delta dashboard with recorder and budget status](docs/dashboard-delta.png)

`since` alone implies `period=custom`. Combining it with `today` or `week`,
using `period=custom` without a value, or requesting `delta=1` without
`--history` returns an HTTP 400 explanation. A baseline-only history retains
the clearly labeled live fallback.

Dark theme, with the same custom-period history controls and status banners:

![vibe-usage recorded-history dashboard with custom since, recorder status, and budget status, dark theme](docs/dashboard-dark.png)

Historical subagent session detail, showing its inherited model, recorded
usage cards, and per-day interval rows:

![vibe-usage historical subagent session detail with inherited model and recorded daily usage](docs/session-detail.png)

It binds to localhost by default. To expose it beyond localhost, set
`--auth-token TOKEN` to require HTTP basic auth (username `vibe`, password
TOKEN, compared in constant time); without it there is **no authentication**,
so do not expose an unprotected instance to untrusted networks. In serve mode
`--vibe-home`, `--cost`, `--prices`, `--refresh-prices`, `--addr`,
`--auth-token`, `--budget`, `--history`, and `--history-file` apply; the
report-output flags are ignored. The server reads history but does not write
it, migrate the legacy state file, or manage a recorder process. The recorder
banner reports the last snapshot found in the file, not liveness of an
external process.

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
  be misread;
- malformed or unsupported history records, counter resets, and reappearing
  sessions produce history warnings instead of silent negative or duplicated
  deltas.

Warnings go to stderr, the JSON `warnings` field, and the web UI warnings
panel; `--strict` turns them into a hard failure. Expected history-coverage
messages (such as a first baseline or unavailable earlier usage) are
informational `notices`: they appear as notes on stderr, in JSON, and in the
web UI without triggering `--strict`.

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
combine with `--delta` or `--today` for period budgets, or with `--history` to
use recorded deltas for those scopes. With `--history`, `--budget` selects the
recorded timeline even without another period or grouping flag. Plain
`--history` without a budget remains a live cumulative report. In `--watch`
mode the watch stops when the budget is tripped. Snapshots are recorded before
the budget check, so an over-budget interval remains in history and is not
silently reported again as a new delta on the next run.

## CSV output

`--csv` emits one row per session (or per group with `--by-*`) with a stable
column layout: `session_id, parent_id, root_id, title, status, model, project,
created_at, last_active, input_tokens, output_tokens, total_tokens,
cached_input_tokens, context_tokens, cost_usd, archived, source,
model_inherited`. The `cost_usd` column is empty unless `--cost` is enabled.
Historical JSON reports include a `history` object with snapshot coverage,
`recorded_deltas`, and migration status; historical session rows can include `history_day` to
distinguish rows for the same session on different recorded days. Grouped CSV
exports use the recorded day as `group_key`.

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
per day. Without `--history`, `--since`, `--today`, and `--week` select
sessions *active* since the cutoff, but the totals are those sessions'
lifetime totals, not usage within the window. Sessions with no discoverable
timestamp are excluded from a time-filtered report (with a warning). Legacy
`--delta` provides only the interval since its previous state file.

With `--history` and at least two snapshots, these flags instead use recorded
deltas between consecutive session sightings. The interval's ending timestamp determines period
membership and the local day used by `--by-day` and the dashboard trend;
intervals are not split at midnight. The first baseline and any earlier usage
are explicitly marked as unavailable rather than reconstructed.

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
