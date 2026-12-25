# Changelog

All notable changes to `vibe-usage` are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/), and the project adheres to
[Semantic Versioning](https://semver.org/) (pre-1.0: minor may include
feature additions).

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
