# Changelog

All notable changes to `vibe-usage` are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/), and the project adheres to
[Semantic Versioning](https://semver.org/) (pre-1.0: minor may include
feature additions).

## [Unreleased]

## [v0.1.5] - 2026-12-25

### Fixed — accounting correctness and budgets

- **Restored legacy delta budget alerts.** `--delta --cost --budget N` now
  evaluates the budget against the measured interval when a prior state file
  exists, instead of always reporting "unavailable". A genuine overage emits
  the complete report and then exits 3; equality is not an overage; an
  unchanged run reports zero without a duplicate alert. The first run (no
  baseline) still shows lifetime counters with the budget unavailable, so no
  false overage is produced.
- **One explicit accounting basis.** Every report now carries a `basis`
  (`lifetime`, `live-period`, `legacy-delta`, `recorded`, `baseline-only`) so
  the CLI, JSON, dashboard, budget, and forecast can never disagree about the
  population being totaled.
- **Contradictory budget figures resolved.** A new `--budget-period
  report|day|week|month` flag selects the budget window independently of the
  visible chart. `report` (the default) follows the report; `day`, `week`
  (Monday), and `month` are fixed calendar windows computed from recorded
  history. Each budget result states its scope, window, reset, coverage, and
  status, and the same result drives the CLI, JSON, banner, meter, and cards.
  Partial coverage is shown as a lower bound; a lower bound above the limit is
  a real overage, while a lower bound below it is not an unconditional
  "within budget".

### Fixed — historical data integrity

- **Compaction and migration are loss-resistant.** Both now abort on any
  source warning (malformed, oversized, or unsupported records) instead of
  rewriting past them, and the line reader propagates non-EOF read errors
  rather than silently truncating the scan. Errors name the record/byte offset
  and a recovery suggestion, and the original is preserved byte-for-byte.
- **Collision-safe, verified backups.** Compaction and migration write an
  owner-only backup (`.pre-compact.bak` / `.pre-migrate.bak`, with numeric
  suffixes on collision) that is read back and compared byte-for-byte before
  replacement; an earlier recovery copy is never overwritten. Compaction also
  verifies the retained accounting state matches the original before the
  atomic rename.

### Fixed — coverage and forecast mathematics

- **DST-safe forecast fractions.** Intra-day elapsed/remaining fractions now
  divide by the actual local day length (23/24/25 hours across Europe/Brussels
  transitions) instead of a fixed 24 hours.
- **Coverage-aware forecasts.** Observed idle days count as $0 in the pace
  average; missing days are excluded; partial first/last days are ineligible.
  Forecasts carry a deterministic **High / Moderate / Low / Unavailable**
  quality with a reason, and stale data (beyond a 48h freshness threshold) is
  withheld rather than projected. Early-month gaps mark month-to-date as a
  lower bound.
- **Filter-isolated analytics.** Forecasts and equivalent-window comparisons
  now use the report's non-time filters, so a second project's larger usage
  cannot skew the first project's forecast or comparison.

### Fixed — dashboard rendering

- **Heatmap page rendered truncated.** The `/heatmap` template referenced the
  shared layout's `RefreshSeconds` field, which `heatmapPageData` did not
  define, and invoked a function-valued `MetricURL` field with arguments — both
  of which `html/template` rejects partway through rendering. Because `render`
  sends the status line before executing the template, the failure was silent:
  the page returned HTTP 200 with a clean CSP but only the layout head. The data
  struct now defines the field and exposes `MetricURL` as a method (matching the
  dashboard's URL builders), and a regression test asserts every rendered page
  is a complete HTML document.

### Added — performance

- **Bounded recent reads.** `readHistoryTimeline` now seeks via the sidecar
  index to a full-state anchor at or before the window start, so a recent
  window reads only from that anchor forward. On a 6,000-record archive the
  recent-window read measured ~50× faster and ~41× less memory than a full
  read (0.55 ms / 280 KB vs 27.5 ms / 11.6 MB). A missing, stale, or
  timestamp-mismatched index falls back to a correct full read.

### Added — analytics and budget controls

- **Named budget rules (config `budgets` array).** Opt-in overall, project, and
  model limits with their own periods, validated for unique names, finite
  positive limits, and unambiguous scope. Each rule keeps its own population
  and period; results are additive and never summed. Exit 3 fires after output
  when any enforceable rule is genuinely over.
- **Root/subagent cost breakdown.** Direct root spend, direct subagent spend,
  per-root inclusive roll-ups, and an unresolved bucket for missing parents,
  with cycle guards. A session spanning multiple days/models contributes once.
- **Spending anomalies.** Days whose spend exceeds a median + 3×MAD baseline of
  prior eligible days by a material absolute amount, with the top contributing
  project/model. Recording gaps are never flagged; partial days are deferred.
- **Daily spending heatmap.** A server-rendered `/heatmap` calendar with a
  cost/token switch, discrete states (unknown, partial, observed zero,
  unpriced, quartile levels), weekday/month labels, an accessible data table,
  and exact-day drill-down links (both bounds) that preserve other filters.

### Added — CI

- A Linux **race-detector** job (`go test -race -count=1 ./...`) alongside the
  existing vet/test/build checks.

## [v0.1.4] - 2026-12-25

This release completes the six-phase roadmap: trustworthy numbers, scaleable
recorded history, easy recording, a zero-JavaScript dashboard, actionable
insights, and docs/packaging. It also closes the remaining gaps in each phase.

### Added — insights and what-ifs

- `--insights` now derives a full insights set (requires `--cost`): cache hit
  rate and estimated savings, top models/projects by cost, a spend forecast,
  equivalent-window comparisons, heavy-session detection, and cheaper-model
  what-ifs. Each estimate states its assumptions and suppresses claims with
  insufficient evidence.
- Equivalent-window **comparisons**: today vs the same wall-clock time
  yesterday, last 7 days vs the preceding 7 days, and month-to-date vs the
  prior month. Both windows are stated; the percentage is suppressed when a
  window is zero or not fully covered. Calendar windows are DST-safe and clamp
  to the prior month's length for leap years and shorter months.
- **Heavy-session detection** with an explainable threshold (≥50% of selected
  cost or ≥$10) and a minimum sample of three sessions.
- **Cheaper-model what-ifs**: automatic per-model alternatives plus a new
  `--simulate-model ID` flag that reprices all selected usage on one model as a
  whole-report what-if (implies `--insights`; never changes settings).
- Cache hit-rate **change in percentage points** versus the previous window.
- Forecast extras: **estimated spend today** and **time-to-budget**, with
  explicit no-budget, already-exceeded, and zero-pace handling.
- A script-free **insights panel** on the dashboard rendering all of the above.

### Added — history scale and operations

- **Bounded windowed dashboard reads**: the dashboard reconstructs only the
  records a request needs (report, trend, comparison, forecast) instead of
  rescanning the whole archive, while headline metadata still comes from the
  O(1) sidecar index. A too-narrow window safely falls back to a full read.
- **`--history-migrate`** (with `--history-migrate-to v1|v2` and `--dry-run`):
  migrate the history file between v1 and v2 formats with a backup
  (`<history>.pre-migrate.bak`), verification that the replacement reconstructs
  the identical timeline, and an atomic rename. Failures leave the original
  byte-identical.
- The sidecar index now records the delta-migration flag (index format v2) so
  O(1) metadata reads report it without a full scan.

### Added — dashboard

- An explicit **coverage-gap notice** when a requested period starts before the
  recorded history began, stating both timestamps.

### Changed

- Dashboard history reads are bounded to the relevant window rather than
  scanning the entire archive.

### Fixed

- Cost-based sorting is now covered by exhaustive tests across historical,
  grouped, paginated, and CSV/JSON export paths (fixtures where cost order
  diverges from token order).

### Docs and packaging

- README: new "Insights and what-ifs" and "Format migration" sections, updated
  flag table and release notes, and regenerated dashboard screenshots
  (light/dark/delta/session-detail) showing the insights panel.
- `goreleaser release --snapshot` validated end-to-end (all six targets,
  archives, and checksums).

## [v0.1.3] and earlier

See the [GitHub releases](https://github.com/enzodiloreto/vibe-usage/releases)
for earlier versions.

[v0.1.4]: https://github.com/enzodiloreto/vibe-usage/releases/tag/v0.1.4
