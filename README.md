# vibe-usage

`vibe-usage` reads the token counters from Vibe's local session summaries and
reports usage per session — or aggregated by model, project, or day — with
optional cost estimation.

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
vibe-usage --cost           # estimate cost in USD (see below)
vibe-usage --session abc123 # one session by ID or unique prefix
vibe-usage --roots-only     # exclude subagent sessions
vibe-usage --json           # machine-readable output
vibe-usage --watch          # refresh every 5s; clears the screen on a TTY
vibe-usage --strict         # exit non-zero on any session-file warning
```

Exit codes: `0` success, `1` runtime error, `2` flag error.

## Flags

| Flag | Description |
| --- | --- |
| `--vibe-home DIR` | Vibe home (default `$VIBE_HOME` or `~/.vibe`) |
| `--session ID` | Show one session by full ID or unique prefix |
| `--roots-only` | Exclude subagent sessions |
| `--json` | Emit JSON (JSON Lines with `--watch`) |
| `--watch` | Refresh until Ctrl+C |
| `--interval D` | Refresh interval for `--watch` (default `5s`) |
| `--top N` | Show only the top N sessions by total tokens; the summary still covers all matched sessions |
| `--by-model`, `--by-project`, `--by-day` | Aggregate instead of listing sessions (mutually exclusive) |
| `--since VALUE` | Only sessions active since a duration (`72h`), date (`2006-01-02`, local midnight), or RFC3339 time |
| `--today`, `--week` | Time-filter shortcuts (mutually exclusive with `--since` and each other) |
| `--cost` | Estimate cost in USD using a price table |
| `--prices FILE` | Price table file (default `<user config dir>/vibe-usage/prices.json`) |
| `--strict` | Exit non-zero if any session file produces warnings |
| `--version` | Print version and exit |

## Cost estimation

`--cost` multiplies token counts by a price table in USD per million tokens.
Cached input tokens are billed at the `cached_input` rate and subtracted from
the billable input, so they are never double-counted. Models without an entry
use the `default` price.

Prices load from `--prices` (default `<user config dir>/vibe-usage/prices.json`,
usually `~/.config/vibe-usage/prices.json`), merged field-wise over the
built-in **example** prices:

- a zero field means "inherit" (a price cannot be set to zero);
- model entries inherit unset fields from the effective default;
- a missing or invalid file warns and falls back to built-ins, unless
  `--prices` was passed explicitly, in which case it is a hard error.

The built-in prices are illustrative, not authoritative — check your
provider's pricing page and put real numbers in the file. To get started:

```sh
mkdir -p ~/.config/vibe-usage
cp prices.example.json ~/.config/vibe-usage/prices.json
# edit the numbers, then:
vibe-usage --cost
```

## Time filters caveat

Token counters in Vibe's session files are **cumulative per session**, not
per day. `--since`, `--today`, and `--week` select sessions *active* since the
cutoff, but the totals are those sessions' lifetime totals, not usage within
the window. Sessions with no discoverable timestamp are excluded from a
time-filtered report (with a warning). Use `--watch` to watch usage
accumulate over a period.

## Data source and schema coupling

The tool reads `<vibe-home>/logs/session/unified/<session>/`:

- `listing-summary.json` (preferred): `entry.session.tokenUsage`,
  `entry.session.updatedAt`/`createdAt` (unix milliseconds),
  `entry.metadata.cwd`/`active_model`
- `meta.json` (fallback): `token_usage`, `end_time`/`bumped_at`/`start_time`
  (RFC3339), `environment.working_directory`, `config.active_model`

Last-activity timestamps fall back to the source file's mtime when the JSON
has none. If Vibe changes these internal files, this tool breaks: parse
problems surface as warnings on stderr and in the JSON `warnings` field, and
`--strict` turns them into a hard failure.

Watch mode caches parsed sessions and only re-reads files whose size or mtime
changed.

## Development

```sh
go vet ./...
go test ./... -cover
```

## Releasing

Push a `v*` tag; the release workflow builds archives with GoReleaser
(`.goreleaser.yaml`) for linux/darwin/windows on amd64/arm64 and attaches them
to a GitHub release. Locally: `goreleaser release --snapshot`.
