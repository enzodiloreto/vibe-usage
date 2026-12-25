# vibe-usage

`vibe-usage` reads the token counters from Vibe's local session summaries and
reports usage per session — or aggregated by model, project, or day — with
optional cost estimation, delta tracking, recorded history, and budget alerts.

![vibe-usage recorded-history dashboard with a period comparison, forecast, anomaly and root/subagent cost panels, and budget status, light theme](docs/dashboard-light.png)

_The screenshots use a synthetic demo workspace with six weeks of daily recorded
snapshots, four models, a root session with subagent children, and one deliberate
spending spike._

## Quickstart

### 1. Get the binary

Download the archive for your platform from the GitHub releases page
(linux/darwin/windows, amd64/arm64), then verify it against the published
`checksums.txt` before running:

```sh
# Linux amd64 example; pick the archive matching your OS/architecture.
curl -LO https://github.com/enzodiloreto/vibe-usage/releases/latest/download/vibe-usage_linux_amd64.tar.gz
curl -LO https://github.com/enzodiloreto/vibe-usage/releases/latest/download/checksums.txt
grep vibe-usage_linux_amd64.tar.gz checksums.txt | sha256sum -c -
tar xzf vibe-usage_linux_amd64.tar.gz
```

Or build from source (Go 1.22+; no other dependencies):

```sh
go build -o vibe-usage .
```

### 2. Run your first report

```sh
vibe-usage                 # all sessions, live cumulative counters
vibe-usage --today         # sessions active since local midnight
vibe-usage --cost          # add a USD cost estimate
```

### 3. Start recording history (the baseline and the second snapshot)

Vibe only keeps *current* cumulative counters, so past usage cannot be
reconstructed from existing files. `vibe-usage` therefore **records** snapshots
going forward. The first snapshot is a **baseline** — it marks "from now on"
and is not a claim about earlier usage. Period and budget reports need a
**second snapshot** to measure an interval; until then they say so instead of
guessing. The simplest way to record continuously is the managed recorder:

```sh
vibe-usage --serve --record --interval 60s --cost
# then open http://127.0.0.1:8080
```

This starts the read-only dashboard **and** a recorder owned by the web process
that samples every 60s. Browser requests never write history. Once two or more
snapshots exist, period views show real recorded usage.

### 4. Set a budget

```sh
vibe-usage --history --today --cost --budget 5   # exit 3 only on a real overage
```

A recorded-period budget is never evaluated against lifetime counters: with
only a baseline it reports "waiting for a second snapshot" rather than a false
overage.

### 5. Use an explicit offline price file (optional)

```sh
vibe-usage --cost --prices ./my-prices.json      # fully offline, never overwritten
```

`--prices FILE` disables all downloads and is never modified by `--refresh-prices`
(that combination is rejected). See [Cost estimation](#cost-estimation) for the
file format.

### Common one-liners

```sh
vibe-usage --top 10                 # heaviest sessions
vibe-usage --week --by-day          # daily groups for the last 7 days
vibe-usage --since 72h --by-model   # custom lookback, grouped by model
vibe-usage --project ~/Apps/MyApp   # one project only
vibe-usage --delta                  # only what changed since the previous run
vibe-usage --csv                    # spreadsheet-friendly output
vibe-usage --json                   # machine-readable output
vibe-usage --watch                  # refresh every 5s
vibe-usage --serve                  # read-only dashboard on http://127.0.0.1:8080
vibe-usage --insights --cost        # cache savings, rankings, forecast, comparisons
vibe-usage --cost --simulate-model mistral-nano   # what-if: reprice usage on a cheaper model
vibe-usage --history-migrate --dry-run            # preview a v1<->v2 history format migration
vibe-usage --compact                # one-line summary for shell prompts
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
| `--budget-period P` | Budget window: `report` (follow the report, default), `day` (local midnight), `week` (Monday), or `month` (first of month) |
| `--include-archived` | Include archived sessions (excluded by default, with a warning) |
| `--breakdown` | Print the context breakdown (system/tools/skills/conversation) after the report |
| `--strict` | Exit non-zero on data warnings; informational history notices do not fail |
| `--completions SHELL` | Print a completion script for `bash`, `zsh`, or `fish` and exit |
| `--serve` | Serve the web dashboard over HTTP instead of printing a report |
| `--record` | With `--serve`, run a managed recorder owned by the web process (implies `--history`; default cadence `60s` when `--interval` is omitted) |
| `--addr ADDR` | Listen address for `--serve` (default `127.0.0.1:8080`) |
| `--auth-token TOKEN` | Require HTTP basic auth (user `vibe`, password TOKEN) for `--serve` |
| `--insights` | Append derived insights (cache savings, cost rankings, forecast, period comparisons, heavy sessions, cheaper-model what-ifs) to the report; requires `--cost` |
| `--simulate-model ID` | With `--cost`, reprice the selected usage on this model ID as a what-if estimate (implies `--insights`; never changes settings) |
| `--history-compact` | Compact the history file and exit (opt-in maintenance) |
| `--history-retain D` | With `--history-compact`, discard records older than duration D (e.g. `720h`) |
| `--history-migrate` | Migrate the history file between v1 and v2 record formats and exit (opt-in; backs up and verifies) |
| `--history-migrate-to v1\|v2` | With `--history-migrate`, target format (default `v2`) |
| `--dry-run` | With `--history-compact` or `--history-migrate`, preview the change without writing |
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

Combine with cron for real accounting. Cron mails you on *output*, not on the
exit code, so handle exit code 3 explicitly to turn an overage into an alert:

```cron
# crontab: daily report of the last 24h; alert when the estimate exceeds $5.
# vibe-usage prints the full report, then exits 3 on a genuine overage.
0 23 * * *  vibe-usage --delta --cost --budget 5 > /tmp/vibe-usage.log 2>&1; \
  code=$?; \
  if [ "$code" -eq 3 ]; then \
    echo "vibe-usage budget exceeded (see /tmp/vibe-usage.log)" | \
    mail -s "vibe-usage over budget" you@example.com; \
  elif [ "$code" -ne 0 ]; then \
    echo "vibe-usage failed with exit $code (see /tmp/vibe-usage.log)" | \
    mail -s "vibe-usage error" you@example.com; \
  fi
```

Exit codes: `0` success, `1` runtime error, `2` invalid usage, `3` confirmed
budget overage (after the report is printed). Only `3` is a budget alert; the
first run (no baseline) and unavailable budgets never produce a false `3`.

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
stylesheet are embedded in the binary via `go:embed`. A `/heatmap` page renders
a daily spending calendar (cost/token switch, discrete unknown/partial/zero/
unpriced states, an accessible data table, and exact-day drill-down links that
preserve filters).

![vibe-usage daily spending heatmap with a cost/token switch, Monday-first month grids, a discrete legend, and exact-day drill-down links](docs/heatmap.png)

The dashboard offers:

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
- a compact header showing the active period, live/recorded basis and last
  sample, with file paths and full pricing sources inside a native
  `<details>` disclosure
- bookmarkable quick-period links (Today / Last 7 days / This month / All
  time), active-filter chips with per-filter removal links, and advanced
  filters (custom since, model, grouping, paging, refresh, delta, roots,
  archived) inside a `<details>` panel that opens automatically on validation
  errors
- four primary metric cards (estimated spend, budget remaining, total tokens,
  cache hit rate when pricing is enabled) with input/output split, cached
  tokens, root/subagent counts and context moved into a "More metrics"
  disclosure
- a trend metric switch (Tokens / Estimated cost, via `?trend=cost`) with an
  accessible data table behind a disclosure, distinguishing measured zero from
  missing data
- a leading projects & models breakdown with filtered drill-down links
  (`?project=...`, `?model=...`)
- an **insights panel** (with `--cost` and recorded history): an
  equivalent-window comparison — today vs the same time yesterday, last 7 days
  vs the preceding 7 days, or month-to-date vs the prior month — stating both
  windows and suppressing the percentage when a window is zero or not fully
  covered; the cache hit-rate change in percentage points; a spend forecast
  with estimated spend today and time-to-budget; flagged heavy sessions; and
  cheaper-model what-ifs. Every estimate states its assumptions and is derived
  locally from the recorded timeline and price table

Custom periods and latest-delta views are ordinary bookmarkable URLs, and the
same parameters are preserved by exports and detail links:

```text
/?period=custom&since=72h
/?period=custom&since=2026-12-01T00:00:00Z
/?delta=1
/session/abc123?delta=1
```

The latest-delta view shows only the most recent recorded interval:

![vibe-usage latest recorded delta dashboard with recorder status, budget status, and insights](docs/dashboard-delta.png)

`since` alone implies `period=custom`. Combining it with `today` or `week`,
using `period=custom` without a value, or requesting `delta=1` without
`--history` returns an HTTP 400 explanation. A baseline-only history retains
the clearly labeled live fallback.

Dark theme, with the same period comparison, insights panel, and status banners:

![vibe-usage recorded-history dashboard with a period comparison, forecast, anomaly and root/subagent cost panels, and budget status, dark theme](docs/dashboard-dark.png)

Historical session detail, showing recorded usage cards and per-day interval
rows for the selected period:

![vibe-usage historical session detail with recorded usage cards and per-day interval rows](docs/session-detail.png)

It binds to localhost by default. To expose it beyond localhost, set
`--auth-token TOKEN` to require HTTP basic auth (username `vibe`, password
TOKEN, compared in constant time); without it there is **no authentication**,
so do not expose an unprotected instance to untrusted networks. Every response
carries a `Content-Security-Policy` with `script-src 'none'` and
`object-src 'none'`, and the budget status uses a native, labelled `<meter>`
with an exact text alternative.

In serve mode `--vibe-home`, `--cost`, `--prices`, `--refresh-prices`, `--addr`,
`--auth-token`, `--budget`, `--history`, `--history-file`, and `--record` apply;
the report-output flags are ignored. Without `--record` the server only reads
history and never writes it. With `--record` the web process owns a managed
recorder (see [Quickstart](#quickstart)); the recorder banner then reports the
real cadence, last sample, next sample and any errors, and distinguishes this
known in-process recorder from an external file whose writer liveness is
unknown. Browser GETs, exports and auto-refresh never record samples, and no
URL can enable recording or destructive maintenance.

## Insights and what-ifs

`--insights` (requires `--cost`) appends a derived insights section to the
human report and an `insights` object to JSON. Every figure is computed locally
from the report and the recorded timeline — never from an external service —
and estimates state their assumptions:

- cache hit rate and estimated cache savings;
- top models and projects by estimated cost, with actual shares;
- a spend **forecast** (projected month, estimated spend today, time-to-budget);
- an equivalent-window **comparison** when a period filter is active (today vs
  the same time yesterday, `--week` vs the preceding 7 days, or month-to-date
  vs the prior month), stating both windows and suppressing the percentage when
  a window is zero or not fully covered;
- **heavy sessions** whose estimated cost dominates the selected total;
- **cheaper-model what-ifs** for the leading models;
- a **root/subagent cost breakdown** (direct root vs direct subagent spend,
  per-root inclusive roll-ups, and an unresolved bucket for missing parents);
- **spending anomalies** — days whose spend exceeds a median + 3×MAD baseline
  of prior eligible days by a material absolute amount, with the top
  contributing project/model (recording gaps are never flagged).

`--simulate-model ID` reprices the entire selected usage on one model as a
whole-report what-if (implied `--insights`). It never changes settings and only
reports models with known prices. With `--history`, comparisons and the
forecast use recorded deltas; without enough recorded coverage they report
themselves unavailable rather than fabricating a number.

The forecast carries a deterministic **quality** level — **High** (seven fresh,
complete days), **Moderate** (three to six usable days), **Low** (significant
gaps), or **Unavailable** (inadequate or stale data) — with a stated reason.
Observed idle days count as $0 in the pace average, missing days are excluded,
and partial first/last days are ineligible. Intra-day fractions divide by the
actual local day length, so 23- and 25-hour daylight-saving days are handled
correctly. Forecasts and comparisons use the report's non-time filters, so a
project or model filter isolates them to the same population as the totals.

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

### Budget periods

`--budget-period` chooses the window the budget is measured over, independently
of the visible chart, so a single named budget shows exactly one answer:

| Choice | Window |
| --- | --- |
| `report` (default) | Follow the selected report usage (a valid delta interval or explicit lifetime scope) |
| `day` | Local midnight through the report instant |
| `week` | Current calendar week, starting Monday at local midnight |
| `month` | First of the current month at local midnight through the report instant |

Fixed calendar budgets (`day`/`week`/`month`) are computed from recorded
history over their own window, so `--week --budget-period month` keeps the
seven-day chart total while the budget shows month-to-date spend. Each result
states its scope, window, reset, and coverage. A fixed calendar budget requires
a recorded basis; without enough history it reports *unavailable* rather than
guessing from lifetime counters. Partial coverage is shown as a lower bound: a
lower bound above the limit is a real overage, while a lower bound below it is
not an unconditional "within budget".

### Named budget rules

The config file accepts an optional `budgets` array of named rules, additive to
the scalar `--budget` flag. Each rule keeps its own population and period, so a
temporary dashboard filter cannot make unrelated spend disappear from a rule.
Results are additive and never summed into a fictitious total; exit code 3
fires after output when any enforceable rule is genuinely over.

```json
{
  "cost": true,
  "budgets": [
    {"name": "All projects", "period": "month", "usd": 100},
    {"name": "Website", "period": "week", "usd": 20, "project": "/demo/website"},
    {"name": "Large model", "period": "day", "usd": 5, "model": "demo-large"}
  ]
}
```

Rules are validated for unique names, finite positive limits, known periods,
and an unambiguous scope (`project` and `model` are mutually exclusive).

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

## History format, migration and operations

### Versioned records (v1 and v2)

History is append-only JSONL. **Version 1** records store a full snapshot of
every session on each tick. **Version 2** records are incremental: a periodic
full **checkpoint**, then **deltas** that store only the sessions whose
counters or metadata changed, plus lightweight **markers** on idle ticks. This
means unchanged sessions no longer generate repeated full copies — measured on
a 500-session synthetic workload, idle ticks shrink disk growth by ~99% and
sparse-change ticks by ~94% versus v1 (see [Development](#development) for the
benchmark). Readers reconstruct the full timeline from either version, and a
file may mix v1 snapshots and v2 records: the last v1 snapshot anchors the
first v2 delta.

New writes use v2. **Older binaries only understand v1** and skip v2 records
with a warning, so rolling back to an older binary means its reports ignore the
newer v2 records. To roll back cleanly, restore a pre-upgrade backup of the
history file, or compact back to v1 (below). Nothing is rewritten on startup;
existing v1 files keep reading correctly and gain v2 records appended after
them.

A rebuildable sidecar index (`<history>.idx`) lets appends replay only from the
latest checkpoint instead of rescanning the archive, and provides headline
metadata in O(1). It is a cache, never a source of truth: a missing, corrupt or
stale index is rebuilt from the source records automatically.

### Compaction and retention (opt-in)

Compaction and retention are explicit, opt-in operations; nothing is discarded
unless you ask. Preview first with `--dry-run`:

```sh
# Preview: show the cutoff, affected records and reclaimable space.
vibe-usage --history-compact --history-retain 720h --dry-run

# Apply: keep the last 30 days, materializing a starting checkpoint at the cutoff.
vibe-usage --history-compact --history-retain 720h
```

The retained file always starts from a materialized full checkpoint at the
cutoff, preserving last-seen counters and coverage metadata, so the remaining
timeline stays correct. The replacement is written to a temporary file,
verified by reconstructing its timeline, and atomically renamed — an
interrupted compaction leaves the original untouched. The default is to keep
all history.

### Format migration (opt-in)

`--history-migrate` rewrites the history file between the v1 (full snapshot)
and v2 (incremental) record formats. It reconstructs the cumulative timeline —
the source of truth for both formats — and re-encodes it in the target version:
to v1 it writes full snapshots; to v2 it writes a leading checkpoint then
delta-encodes each later snapshot (markers on idle ticks). Use it to move an
old v1 file forward, or to roll a v2 file back to v1 for an older binary:

```sh
vibe-usage --history-migrate --dry-run                 # preview the change
vibe-usage --history-migrate                           # migrate to v2 (default)
vibe-usage --history-migrate --history-migrate-to v1   # roll back to v1
```

The operation backs up the original to `<history>.pre-migrate.bak`, writes the
replacement to a temporary file, verifies it reconstructs the identical
timeline (same snapshots, timestamps, and per-session state), and only then
atomically renames it into place. Any failure before the rename leaves the
original byte-identical, and the backup remains for manual recovery. Unreadable
records are refused rather than silently dropped.

### Recorder ownership

Only one managed recorder may write a given history file at a time. `--serve
--record` takes an exclusive heartbeat lock (`<history>.recorder.lock`); a
second recorder for the same file is refused with a clear error, and a crashed
recorder's stale lock is reclaimed automatically. Stop the recorder with
Ctrl+C or SIGTERM to release ownership cleanly. One-off CLI writes
(`--history`, `--history --watch`) remain safe and use the same cross-process
append lock.

## Privacy and data locality

`vibe-usage` is local-first. It reads Vibe's session files and writes its own
history, state, price-cache and index files under your cache/config
directories. **Nothing is uploaded.** The only network access is the optional
Mistral price refresh (disabled by `--prices FILE`); session data, project
names and file paths are never sent anywhere.

Files that contain potentially sensitive content:

- Vibe's own `listing-summary.json` / `meta.json` (read-only input): session
  titles and working-directory paths.
- The `vibe-usage` history file: session IDs, titles, models and working
  directories for recorded sessions.
- The delta state file and price files: counters and price rates (no titles).

The dashboard binds to localhost by default; keep it there or set
`--auth-token` before exposing it. All HTML is escaped by Go's `html/template`
and served with a `Content-Security-Policy` of `script-src 'none'`
(`object-src 'none'`), so user data is never interpreted as markup or script.

## Development

```sh
go vet ./...
go test ./... -cover
go test -race ./...
# Benchmarks (500 synthetic sessions; set VIBE_BENCH_LONG=1 for the one-day run):
go test -run '^$' -bench . -benchmem ./...
```

## Releasing

Push a `v*` tag; the release workflow builds archives with GoReleaser
(`.goreleaser.yaml`) for linux/darwin/windows on amd64/arm64 and attaches them
to a GitHub release. Locally: `goreleaser release --snapshot`.

Release notes come from [CHANGELOG.md](CHANGELOG.md). Before tagging, add a
`## [vX.Y.Z] - YYYY-MM-DD` section for the new version, then push the tag. The
workflow extracts that section and sets it as the release notes (falling back
to GoReleaser's auto-generated changelog when no section exists), so every
release ships with curated notes.

Homebrew and Scoop formulas live in `packaging/` as templates validated against
the real archive names and checksums, but **they are not published**: the
owner-controlled tap/bucket and credentials are required to release them, so do
not treat those channels as live until the owner publishes them.

### License

This repository currently has **no license file**. Choosing a license is an
owner decision (permissive options include MIT, Apache-2.0 and BSD-3-Clause;
copyleft options include GPL-3.0 and AGPL-3.0). Until the owner selects one, the
project is unlicensed and no licensing metadata is inserted into packages.

### Behavior changes in this release

- History writes are now **version 2** incremental records (checkpoints,
  deltas, markers); v1 files still read correctly and older binaries skip v2
  records (see [History format](#history-format-migration-and-operations).
- `--prices FILE` combined with `--refresh-prices` is rejected (exit 2) to
  protect custom price files; explicit prices stay fully offline.
- A recorded-period `--budget` with only a baseline reports "unavailable /
  waiting for a second snapshot" instead of evaluating lifetime counters;
  exit 3 is kept for genuine over-budget reports and explicit lifetime budgets.
- Relative time filters (`--today`, `--week`, `--since 72h`) now re-resolve on
  every watch tick against one clock value per report, so they cross local
  midnight correctly.
- Insights now include equivalent-window comparisons (today vs yesterday, last
  7 days vs the preceding 7 days, month-to-date vs the prior month), heavy
  session detection, cheaper-model what-ifs, the cache hit-rate change in
  percentage points, and forecast extras (estimated spend today, time-to-budget).
  They appear on the dashboard insights panel and via `--insights` /
  `--simulate-model`, each stating its assumptions and suppressing claims with
  insufficient evidence.
- Dashboard history reads are bounded to the window a request actually needs
  (report, trend, comparison, forecast) instead of rescanning the whole
  archive; headline metadata still comes from the O(1) sidecar index.
- A requested period that starts before the recorded history now emits an
  explicit coverage-gap notice stating both timestamps.
- New opt-in flags: `--record`, `--insights`, `--simulate-model`,
  `--history-compact`, `--history-retain`, `--history-migrate`,
  `--history-migrate-to`, `--dry-run`.
