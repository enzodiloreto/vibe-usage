package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Usage struct {
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
}

// ContextBreakdown is the composition of a session's current context window,
// from context-breakdown.json. Sessions counts how many sessions contributed
// when aggregated into a report.
type ContextBreakdown struct {
	System       int64 `json:"system"`
	Tools        int64 `json:"tools"`
	Skills       int64 `json:"skills"`
	Conversation int64 `json:"conversation"`
	Sessions     int   `json:"sessions,omitempty"`
}

type Session struct {
	ID               string            `json:"id"`
	ParentID         string            `json:"parent_id,omitempty"`
	RootID           string            `json:"root_id,omitempty"`
	Title            string            `json:"title,omitempty"`
	Status           string            `json:"status,omitempty"`
	Model            string            `json:"model,omitempty"`
	ModelInherited   bool              `json:"model_inherited,omitempty"`
	WorkingDirectory string            `json:"working_directory,omitempty"`
	CreatedAt        *time.Time        `json:"created_at,omitempty"`
	LastActive       *time.Time        `json:"last_active,omitempty"`
	Context          *Usage            `json:"context,omitempty"`
	ContextBreakdown *ContextBreakdown `json:"context_breakdown,omitempty"`
	Archived         bool              `json:"archived,omitempty"`
	Usage            Usage             `json:"usage"`
	CostUSD          float64           `json:"cost_usd,omitempty"`
	Source           string            `json:"source"`
	HistoryDay       string            `json:"history_day,omitempty"`
}

// activeTime returns the session's last activity timestamp, or the zero time
// when unknown.
func (s Session) activeTime() time.Time {
	if s.LastActive != nil {
		return *s.LastActive
	}
	return time.Time{}
}

type Summary struct {
	Sessions          int     `json:"sessions"`
	RootSessions      int     `json:"root_sessions"`
	ChildSessions     int     `json:"child_sessions"`
	InputTokens       int64   `json:"input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	TotalTokens       int64   `json:"total_tokens"`
	CachedInputTokens int64   `json:"cached_input_tokens"`
	ContextTokens     int64   `json:"context_tokens,omitempty"`
	CacheHitRate      float64 `json:"cache_hit_rate"`
	CostUSD           float64 `json:"cost_usd,omitempty"`
}

type Scope struct {
	Session         string     `json:"session,omitempty"`
	RootsOnly       bool       `json:"roots_only"`
	Project         string     `json:"project,omitempty"`
	Since           *time.Time `json:"since,omitempty"`
	DeltaSince      *time.Time `json:"delta_since,omitempty"`
	Top             int        `json:"top,omitempty"`
	GroupBy         string     `json:"group_by,omitempty"`
	IncludeArchived bool       `json:"include_archived,omitempty"`
}

type Group struct {
	Key      string  `json:"key"`
	Sessions int     `json:"sessions"`
	Usage    Usage   `json:"usage"`
	CostUSD  float64 `json:"cost_usd,omitempty"`
}

// ReportBasis identifies the accounting population a report totals. Different
// views independently chose a population in the past, which produced
// contradictory budget figures; the basis makes the choice explicit and shared
// so every consumer (CLI, JSON, dashboard, budget, forecast) agrees.
type ReportBasis string

const (
	// BasisLifetime totals live cumulative counters with no time filter. An
	// explicit lifetime budget may be evaluated against it.
	BasisLifetime ReportBasis = "lifetime"
	// BasisLivePeriod totals live cumulative counters of sessions active since
	// a date. The counters are still lifetime values, so a period budget is
	// never evaluated against them.
	BasisLivePeriod ReportBasis = "live-period"
	// BasisLegacyDelta totals a measured interval computed against a valid
	// prior delta state file (--delta without --history).
	BasisLegacyDelta ReportBasis = "legacy-delta"
	// BasisRecorded totals measured intervals reconstructed from recorded
	// history snapshots.
	BasisRecorded ReportBasis = "recorded"
	// BasisBaselineOnly is a requested period/grouping/delta view that could
	// not use recorded deltas because only a baseline exists; it falls back to
	// lifetime counters and must not be budget-evaluated as a period.
	BasisBaselineOnly ReportBasis = "baseline-only"
)

// measured reports whether the basis is a measured interval (recorded deltas
// or a valid legacy delta) rather than lifetime cumulative counters.
func (b ReportBasis) measured() bool {
	return b == BasisRecorded || b == BasisLegacyDelta
}

// BudgetStatus is the machine-readable result of evaluating a configured
// budget against a report. A recorded-period budget is never evaluated against
// lifetime counters; in that state Status is "unavailable" with a Reason, and
// no over-budget exit or success banner is produced.
type BudgetStatus struct {
	Status    string  `json:"status"`          // "ok", "over", or "unavailable"
	Basis     string  `json:"basis,omitempty"` // "recorded", "delta", or "lifetime"
	Scope     string  `json:"scope,omitempty"` // what the budget covers
	Budget    float64 `json:"budget"`
	Spent     float64 `json:"spent"`
	Remaining float64 `json:"remaining,omitempty"`
	Reason    string  `json:"reason,omitempty"`
	// Period is the budget window selection: "report", "day", "week", "month".
	Period string `json:"period,omitempty"`
	// WindowStart/WindowEnd bound the budget window for fixed calendar
	// periods; ResetAt is when the window next resets.
	WindowStart *time.Time `json:"window_start,omitempty"`
	WindowEnd   *time.Time `json:"window_end,omitempty"`
	ResetAt     *time.Time `json:"reset_at,omitempty"`
	// Coverage is "full" when recorded history covers the whole window and
	// "partial" when earlier usage is unobserved (Spent is then a lower bound).
	Coverage string `json:"coverage,omitempty"`
	// Note carries extra context such as a partial-coverage lower-bound caveat.
	Note string `json:"note,omitempty"`
}

// moneyExceeds reports whether cost exceeds budget by more than a negligible
// epsilon, so floating-point noise cannot cause a false over-budget alert and
// exact equality is not an overage.
func moneyExceeds(cost, budget float64) bool {
	return cost-budget > 1e-9
}

// evalBudget evaluates a configured budget against a finished report and
// returns the machine-readable status. The report's Basis decides whether the
// totals are a measured interval (evaluated directly) or lifetime counters
// (evaluated only for an explicit lifetime budget). periodRequested reports
// whether the user asked for a period, grouping, delta, or history-backed
// view; when such a view falls back to lifetime counters the budget is
// "unavailable" rather than falsely evaluated against lifetime totals.
// fellBack reports whether a requested history view could not use recorded
// deltas (baseline only).
func evalBudget(report Report, opts ReportOptions, periodRequested, fellBack bool) *BudgetStatus {
	if opts.Budget <= 0 {
		return nil
	}
	status := &BudgetStatus{Budget: opts.Budget, Spent: report.Summary.CostUSD}
	if !report.CostEnabled {
		status.Status = "unavailable"
		status.Reason = "budget requires --cost; no cost estimate is enabled for this report"
		return status
	}
	// Measured-interval bases are evaluated directly against the budget: the
	// totals are real period spend, not lifetime counters.
	switch report.Basis {
	case BasisRecorded:
		status.Basis = "recorded"
		status.Scope = "recorded usage in the selected period"
		if moneyExceeds(report.Summary.CostUSD, opts.Budget) {
			status.Status = "over"
		} else {
			status.Status = "ok"
			status.Remaining = opts.Budget - report.Summary.CostUSD
		}
		return status
	case BasisLegacyDelta:
		// A valid legacy delta (--delta with a prior state file) is a measured
		// interval. Restore the documented alerting use case: evaluate it.
		status.Basis = "delta"
		status.Scope = "usage accumulated since the previous run"
		if report.Scope.DeltaSince != nil {
			status.Scope = "usage since " + report.Scope.DeltaSince.Local().Format("2006-01-02 15:04:05 MST")
		}
		if moneyExceeds(report.Summary.CostUSD, opts.Budget) {
			status.Status = "over"
		} else {
			status.Status = "ok"
			status.Remaining = opts.Budget - report.Summary.CostUSD
		}
		return status
	}
	status.Basis = "lifetime"
	if periodRequested || report.Basis == BasisLivePeriod || report.Basis == BasisBaselineOnly {
		// A period or recorded view fell back to lifetime counters. Never
		// evaluate a period budget against lifetime totals.
		status.Status = "unavailable"
		switch {
		case fellBack && report.History != nil && report.History.BaselineOnly:
			status.Reason = "waiting for a second snapshot; a recorded-period budget is not evaluated against lifetime counters"
		case fellBack:
			status.Reason = "recorded history is unavailable for this period; a period budget is not evaluated against lifetime counters"
		default:
			status.Reason = "this view totals lifetime counters; a period budget is not evaluated against lifetime counters"
		}
		return status
	}
	// Explicit lifetime budget: plain --cost --budget with no period filter.
	status.Scope = "lifetime cumulative usage (no period filter)"
	if moneyExceeds(report.Summary.CostUSD, opts.Budget) {
		status.Status = "over"
	} else {
		status.Status = "ok"
		status.Remaining = opts.Budget - report.Summary.CostUSD
	}
	return status
}

// budgetWindow resolves a fixed calendar budget period against one clock
// instant. It returns the window start, end (the report instant), the next
// reset, and a human label. Calendar arithmetic uses AddDate so week and month
// boundaries stay correct across daylight-saving transitions and month lengths.
func budgetWindow(period string, now time.Time) (start, end, reset time.Time, label string) {
	loc := now.Location()
	local := now.In(loc)
	end = now
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	switch period {
	case "day":
		start = midnight
		reset = midnight.AddDate(0, 0, 1)
		label = "today (local midnight through the report instant)"
	case "week":
		// Current calendar week starting Monday at local midnight.
		daysSinceMonday := (int(local.Weekday()) + 6) % 7 // Monday=0 ... Sunday=6
		start = midnight.AddDate(0, 0, -daysSinceMonday)
		reset = start.AddDate(0, 0, 7)
		label = "calendar week (Monday local midnight through the report instant)"
	case "month":
		start = time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc)
		reset = start.AddDate(0, 1, 0)
		label = "month to date (first of the month local midnight through the report instant)"
	default:
		start = midnight
		reset = midnight.AddDate(0, 0, 1)
		label = "today (local midnight through the report instant)"
	}
	return start, end, reset, label
}

// evalCalendarBudget evaluates a fixed calendar budget (day/week/month) against
// recorded history over the budget window, independently of the visible report
// window. A fixed calendar budget requires a recorded basis; without enough
// history it is "unavailable" rather than guessed from lifetime counters.
// historyStart is the true first recorded timestamp (zero when unknown); it
// drives the coverage assessment.
func evalCalendarBudget(report Report, opts ReportOptions, snapshots []historySnapshot, historyStart time.Time, now time.Time, period string) *BudgetStatus {
	status := &BudgetStatus{Budget: opts.Budget, Period: period}
	if !report.CostEnabled {
		status.Status = "unavailable"
		status.Reason = "budget requires --cost; no cost estimate is enabled for this report"
		return status
	}
	start, end, reset, label := budgetWindow(period, now)
	status.WindowStart = &start
	status.WindowEnd = &end
	status.ResetAt = &reset
	status.Scope = label

	if len(snapshots) < 2 {
		status.Status = "unavailable"
		status.Basis = "lifetime"
		status.Reason = "a fixed calendar budget requires recorded history with at least two snapshots; only a baseline or live counters are available"
		return status
	}

	events, _ := makeHistoryEvents(snapshots)
	spend, _, _, _ := windowTotals(events, opts.Prices, start, end, true)
	status.Spent = spend
	status.Basis = "recorded"

	// Coverage: recorded deltas only exist at or after the first baseline, so
	// usage before historyStart is unobserved and Spent is a lower bound.
	if historyStart.IsZero() {
		historyStart = snapshots[0].RecordedAt
	}
	if historyStart.After(start) {
		status.Coverage = "partial"
		status.Note = fmt.Sprintf("partial coverage: usage before %s is not recorded, so the observed spend is a lower bound", historyStart.Local().Format("2006-01-02 15:04"))
	} else {
		status.Coverage = "full"
	}

	if moneyExceeds(spend, opts.Budget) {
		// A lower bound above the limit is a real overage: even unobserved
		// usage cannot reduce the measured total.
		status.Status = "over"
	} else {
		status.Status = "ok"
		status.Remaining = opts.Budget - spend
	}
	return status
}

// evalBudgetForPeriod dispatches budget evaluation on the configured budget
// period. "report" (the compatibility default) follows the selected report
// usage; fixed calendar periods are computed from recorded history over their
// own window. snapshots and historyStart feed the calendar windows.
func evalBudgetForPeriod(report Report, opts ReportOptions, snapshots []historySnapshot, historyStart time.Time, now time.Time, periodRequested, fellBack bool) *BudgetStatus {
	if opts.Budget <= 0 {
		return nil
	}
	period := opts.BudgetPeriod
	if period == "" {
		period = "report"
	}
	if period == "report" {
		status := evalBudget(report, opts, periodRequested, fellBack)
		if status != nil {
			status.Period = "report"
		}
		return status
	}
	return evalCalendarBudget(report, opts, snapshots, historyStart, now, period)
}

type Report struct {
	VibeHome        string            `json:"vibe_home"`
	GeneratedAt     time.Time         `json:"generated_at"`
	Scope           Scope             `json:"scope"`
	Summary         Summary           `json:"summary"`
	Sessions        []Session         `json:"sessions"`
	Groups          []Group           `json:"groups,omitempty"`
	Breakdown       *ContextBreakdown `json:"breakdown,omitempty"`
	CostEnabled     bool              `json:"cost_enabled,omitempty"`
	PriceSource     string            `json:"price_source,omitempty"`
	PriceProvenance *PriceProvenance  `json:"price_provenance,omitempty"`
	Budget          *BudgetStatus     `json:"budget,omitempty"`
	// NamedBudgets holds the per-rule results for configured named budgets
	// (C1); additive and never summed into a fictitious total.
	NamedBudgets []NamedBudgetStatus `json:"named_budgets,omitempty"`
	Insights     *Insights           `json:"insights,omitempty"` // opt-in via --insights
	// LifetimeBasis is true when the totals are lifetime cumulative counters
	// (optionally filtered to sessions active in a period) rather than
	// recorded period deltas. Displayed so lifetime totals are never mistaken
	// for measured period spend.
	LifetimeBasis bool `json:"lifetime_basis,omitempty"`
	// Basis is the explicit accounting population behind the totals, shared by
	// every consumer so budget, forecast and display never disagree.
	Basis    ReportBasis  `json:"basis,omitempty"`
	Warnings []string     `json:"warnings,omitempty"`
	Notices  []string     `json:"notices,omitempty"`
	History  *HistoryInfo `json:"history,omitempty"`
}

type ReportOptions struct {
	Session         string
	RootsOnly       bool
	Project         string
	Model           string // exact model match filter (used by dashboard drill-downs)
	TitleQuery      string // case-insensitive substring match on titles
	IncludeArchived bool
	Since           time.Time  // zero means no time filter
	Until           *time.Time // optional exclusive upper bound on interval end (C3 drill-down)
	DeltaSince      *time.Time
	Top             int    // zero means no limit
	GroupBy         string // "", "model", "project", or "day"
	HistoryRequired bool   // use recorded deltas even without a period or grouping
	Sort            string // optional re-sort field (used by the web UI)
	Desc            bool   // sort descending when Sort is set
	Cost            bool
	Prices          PriceTable
	PriceSource     string
	PriceProvenance *PriceProvenance
	Budget          float64 // configured budget; <= 0 disables budget evaluation
	// BudgetPeriod selects the budget window: "report" (follow the report),
	// "day", "week", or "month". Empty means "report".
	BudgetPeriod string
	// LegacyDeltaValid is true when the report sessions are deltas computed
	// against a valid prior delta state file (--delta without --history and a
	// previous baseline exists). It marks the totals as a measured interval.
	LegacyDeltaValid bool
}

// tokenUsageJSON mirrors the camelCase usage objects in listing-summary.json.
type tokenUsageJSON struct {
	InputTokens       int64 `json:"inputTokens"`
	OutputTokens      int64 `json:"outputTokens"`
	TotalTokens       int64 `json:"totalTokens"`
	CachedInputTokens int64 `json:"cachedInputTokens"`
}

// tokenUsageSnakeJSON mirrors the snake_case usage objects in meta.json.
type tokenUsageSnakeJSON struct {
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
}

func (u *tokenUsageJSON) usage() Usage {
	return Usage{
		InputTokens:       u.InputTokens,
		OutputTokens:      u.OutputTokens,
		TotalTokens:       totalTokens(u.TotalTokens, u.InputTokens, u.OutputTokens),
		CachedInputTokens: u.CachedInputTokens,
	}
}

func (u *tokenUsageSnakeJSON) usage() Usage {
	return Usage{
		InputTokens:       u.InputTokens,
		OutputTokens:      u.OutputTokens,
		TotalTokens:       totalTokens(u.TotalTokens, u.InputTokens, u.OutputTokens),
		CachedInputTokens: u.CachedInputTokens,
	}
}

// supportedListingVersion is the newest listing-summary.json schema version
// this tool understands; newer versions produce a warning.
const supportedListingVersion = 1

type listingFile struct {
	SummaryVersion int `json:"summary_version"`
	Entry          struct {
		Session struct {
			ID              string `json:"id"`
			ParentSessionID string `json:"parentSessionId"`
			RootSessionID   string `json:"rootSessionId"`
			Title           string `json:"title"`
			CreatedAt       int64  `json:"createdAt"`
			UpdatedAt       int64  `json:"updatedAt"`
			Status          struct {
				Type string `json:"type"`
			} `json:"status"`
			TokenUsage   *tokenUsageJSON `json:"tokenUsage"`
			ContextUsage *tokenUsageJSON `json:"contextUsage"`
		} `json:"session"`
		Metadata struct {
			CWD         string `json:"cwd"`
			ActiveModel string `json:"active_model"`
		} `json:"metadata"`
	} `json:"entry"`
}

type metaFile struct {
	SessionID       string `json:"session_id"`
	ParentSessionID string `json:"parent_session_id"`
	Title           string `json:"title"`
	StartTime       string `json:"start_time"`
	EndTime         string `json:"end_time"`
	BumpedAt        string `json:"bumped_at"`
	ArchivedAt      string `json:"archived_at"`
	ContextTokens   int64  `json:"context_tokens"`
	Environment     struct {
		WorkingDirectory string `json:"working_directory"`
	} `json:"environment"`
	OriginDirectory string `json:"origin_directory"`
	Config          struct {
		ActiveModel string `json:"active_model"`
		ModelName   string `json:"model_name"`
	} `json:"config"`
	TokenUsage   *tokenUsageSnakeJSON `json:"token_usage"`
	ContextUsage *tokenUsageSnakeJSON `json:"context_usage"`
}

// fileStamp identifies a file version for cache invalidation.
type fileStamp struct {
	modTime time.Time
	size    int64
	exists  bool
}

func stampFile(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{modTime: info.ModTime(), size: info.Size(), exists: true}
}

// sameFile reports whether two stamps refer to the same file version.
func (s fileStamp) sameFile(o fileStamp) bool {
	if s.exists != o.exists {
		return false
	}
	if !s.exists {
		return true
	}
	return s.size == o.size && s.modTime.UnixNano() == o.modTime.UnixNano()
}

type cacheEntry struct {
	listing   fileStamp
	meta      fileStamp
	breakdown fileStamp
	session   Session
	source    string
	warnings  []string
}

// sessionCache caches parsed sessions by directory, invalidated by file
// stamps, so watch mode does not re-read unchanged files on every tick.
type sessionCache map[string]cacheEntry

func loadSessions(vibeHome string) ([]Session, []string, error) {
	return loadSessionsCached(vibeHome, nil)
}

func loadSessionsCached(vibeHome string, cache sessionCache) ([]Session, []string, error) {
	root := filepath.Join(vibeHome, "logs", "session", "unified")
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("no Vibe session logs found at %s; run vibe once first or pass --vibe-home with the correct path", root)
		}
		return nil, nil, fmt.Errorf("read session log directory %s: %w", root, err)
	}

	var sessions []Session
	var warnings []string
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		seen[dir] = true
		listingStamp := stampFile(filepath.Join(dir, "listing-summary.json"))
		metaStamp := stampFile(filepath.Join(dir, "meta.json"))
		breakdownStamp := stampFile(filepath.Join(dir, "context-breakdown.json"))

		if cache != nil {
			if cached, ok := cache[dir]; ok &&
				cached.listing.sameFile(listingStamp) &&
				cached.meta.sameFile(metaStamp) &&
				cached.breakdown.sameFile(breakdownStamp) {
				warnings = append(warnings, cached.warnings...)
				if cached.source == "" {
					continue
				}
				sessions = append(sessions, cached.session)
				continue
			}
		}

		result := readSessionDir(dir, listingStamp, metaStamp, breakdownStamp)
		warnings = append(warnings, result.warnings...)
		if cache != nil {
			cache[dir] = cacheEntry{
				listing:   listingStamp,
				meta:      metaStamp,
				breakdown: breakdownStamp,
				session:   result.session,
				source:    result.source,
				warnings:  result.warnings,
			}
		}
		if result.source == "" {
			continue
		}
		sessions = append(sessions, result.session)
	}

	if cache != nil {
		for dir := range cache {
			if !seen[dir] {
				delete(cache, dir)
			}
		}
	}
	resolveSessionModels(sessions)
	return sessions, warnings, nil
}

// resolveSessionModels fills missing child models from the nearest ancestor.
// Vibe can omit a subagent's model from its summary; the inherited marker keeps
// that assumption visible instead of presenting it as directly recorded data.
func resolveSessionModels(sessions []Session) {
	byID := make(map[string]int, len(sessions))
	for i := range sessions {
		byID[sessions[i].ID] = i
	}
	var resolve func(int, map[int]bool) string
	resolve = func(i int, visiting map[int]bool) string {
		s := &sessions[i]
		if s.Model != "" && !s.ModelInherited {
			return s.Model
		}
		if visiting[i] {
			return ""
		}
		s.Model = ""
		s.ModelInherited = false
		if s.ParentID == "" {
			return ""
		}
		visiting[i] = true
		defer delete(visiting, i)
		parent, ok := byID[s.ParentID]
		if !ok {
			return ""
		}
		model := resolve(parent, visiting)
		if model != "" {
			s.Model = model
			s.ModelInherited = true
		}
		return model
	}
	for i := range sessions {
		resolve(i, make(map[int]bool))
	}
}

func displayModel(s Session) string {
	if s.Model == "" {
		return "-"
	}
	if s.ModelInherited {
		return s.Model + " (inherited)"
	}
	return s.Model
}

type readResult struct {
	session  Session
	source   string
	warnings []string
}

// readSessionDir reads both listing-summary.json and meta.json. The listing is
// the primary source when valid, meta.json the fallback; the non-primary file
// still enriches empty fields (title, model, context, archived flag).
// context-breakdown.json is optional enrichment and never fails the session.
func readSessionDir(dir string, listingStamp, metaStamp, breakdownStamp fileStamp) readResult {
	var result readResult
	base := filepath.Base(dir)

	var listing *Session
	listingPath := filepath.Join(dir, "listing-summary.json")
	if data, err := os.ReadFile(listingPath); err == nil {
		var header struct {
			SummaryVersion int `json:"summary_version"`
		}
		if err := json.Unmarshal(data, &header); err == nil &&
			header.SummaryVersion > supportedListingVersion {
			result.warnings = append(result.warnings, fmt.Sprintf("%s: unknown summary_version %d (this tool supports up to %d); fields may be misread", listingPath, header.SummaryVersion, supportedListingVersion))
		}
		if session, err := parseListingSummary(data, base, listingStamp.modTime); err == nil {
			listing = &session
		} else {
			result.warnings = append(result.warnings, fmt.Sprintf("%s: %v", listingPath, err))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		result.warnings = append(result.warnings, fmt.Sprintf("read %s: %v", listingPath, err))
	}

	var meta *Session
	metaPath := filepath.Join(dir, "meta.json")
	if data, err := os.ReadFile(metaPath); err == nil {
		if session, err := parseMeta(data, base, metaStamp.modTime); err == nil {
			meta = &session
		} else {
			result.warnings = append(result.warnings, fmt.Sprintf("%s: %v", metaPath, err))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		result.warnings = append(result.warnings, fmt.Sprintf("read %s: %v", metaPath, err))
	}

	switch {
	case listing != nil:
		result.session = *listing
		result.source = "listing-summary.json"
		mergeSession(&result.session, meta)
	case meta != nil:
		result.session = *meta
		result.source = "meta.json"
		mergeSession(&result.session, listing)
	default:
		return result
	}

	breakdownPath := filepath.Join(dir, "context-breakdown.json")
	if data, err := os.ReadFile(breakdownPath); err == nil {
		var breakdown ContextBreakdown
		if err := json.Unmarshal(data, &breakdown); err == nil {
			result.session.ContextBreakdown = &breakdown
		} else {
			result.warnings = append(result.warnings, fmt.Sprintf("%s: %v", breakdownPath, err))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		result.warnings = append(result.warnings, fmt.Sprintf("read %s: %v", breakdownPath, err))
	}

	result.session.Source = result.source
	result.warnings = append(result.warnings, sanityWarnings(result.session)...)
	return result
}

// sanityWarnings flags impossible or inconsistent token counters so bad data
// surfaces as a warning instead of being silently summed.
func sanityWarnings(s Session) []string {
	var warnings []string
	u := s.Usage
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.TotalTokens < 0 || u.CachedInputTokens < 0 {
		warnings = append(warnings, fmt.Sprintf("session %s: negative token count in %s", s.ID, s.Source))
	}
	if u.CachedInputTokens > u.InputTokens {
		warnings = append(warnings, fmt.Sprintf("session %s: cached input tokens (%s) exceed input tokens (%s)", s.ID, formatInt(u.CachedInputTokens), formatInt(u.InputTokens)))
	}
	if u.TotalTokens != 0 && u.TotalTokens != u.InputTokens+u.OutputTokens {
		warnings = append(warnings, fmt.Sprintf("session %s: total tokens (%s) differ from input + output (%s)", s.ID, formatInt(u.TotalTokens), formatInt(u.InputTokens+u.OutputTokens)))
	}
	return warnings
}

// mergeSession fills the empty fields of dst from src, the non-primary source.
func mergeSession(dst *Session, src *Session) {
	if src == nil {
		return
	}
	if dst.Title == "" {
		dst.Title = src.Title
	}
	if dst.Model == "" {
		dst.Model = src.Model
	}
	if dst.WorkingDirectory == "" {
		dst.WorkingDirectory = src.WorkingDirectory
	}
	if dst.CreatedAt == nil {
		dst.CreatedAt = src.CreatedAt
	}
	if dst.LastActive == nil {
		dst.LastActive = src.LastActive
	}
	if dst.Context == nil {
		dst.Context = src.Context
	}
	dst.Archived = dst.Archived || src.Archived
}

func parseListingSummary(data []byte, fallbackID string, modTime time.Time) (Session, error) {
	var doc listingFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return Session{}, fmt.Errorf("parse listing summary: %w", err)
	}
	raw := doc.Entry.Session
	if raw.TokenUsage == nil {
		return Session{}, errors.New("parse listing summary: missing tokenUsage")
	}

	id := raw.ID
	if id == "" {
		id = fallbackID
	}
	rootID := raw.RootSessionID
	if rootID == "" && raw.ParentSessionID == "" {
		rootID = id
	}
	lastActive := modTime
	switch {
	case raw.UpdatedAt != 0:
		lastActive = time.UnixMilli(raw.UpdatedAt)
	case raw.CreatedAt != 0:
		lastActive = time.UnixMilli(raw.CreatedAt)
	}
	var createdAt *time.Time
	if raw.CreatedAt != 0 {
		t := time.UnixMilli(raw.CreatedAt)
		createdAt = &t
	}
	var context *Usage
	if raw.ContextUsage != nil {
		u := raw.ContextUsage.usage()
		context = &u
	}
	return Session{
		ID:               id,
		ParentID:         raw.ParentSessionID,
		RootID:           rootID,
		Title:            raw.Title,
		Status:           raw.Status.Type,
		Model:            doc.Entry.Metadata.ActiveModel,
		WorkingDirectory: doc.Entry.Metadata.CWD,
		CreatedAt:        createdAt,
		LastActive:       timePtr(lastActive),
		Context:          context,
		Usage:            raw.TokenUsage.usage(),
	}, nil
}

func parseMeta(data []byte, fallbackID string, modTime time.Time) (Session, error) {
	var doc metaFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return Session{}, fmt.Errorf("parse meta: %w", err)
	}
	if doc.TokenUsage == nil {
		return Session{}, errors.New("parse meta: missing token_usage")
	}

	id := doc.SessionID
	if id == "" {
		id = fallbackID
	}
	rootID := id
	if doc.ParentSessionID != "" {
		rootID = ""
	}
	model := doc.Config.ActiveModel
	if model == "" {
		model = doc.Config.ModelName
	}
	workingDirectory := doc.Environment.WorkingDirectory
	if workingDirectory == "" {
		workingDirectory = doc.OriginDirectory
	}
	createdAt := parseTimeField(doc.StartTime)
	lastActive := modTime
	for _, raw := range []string{doc.EndTime, doc.BumpedAt, doc.StartTime} {
		if t := parseTimeField(raw); !t.IsZero() {
			lastActive = t
			break
		}
	}
	var context *Usage
	if doc.ContextUsage != nil {
		u := doc.ContextUsage.usage()
		context = &u
	} else if doc.ContextTokens != 0 {
		context = &Usage{TotalTokens: doc.ContextTokens}
	}
	return Session{
		ID:               id,
		ParentID:         doc.ParentSessionID,
		RootID:           rootID,
		Title:            doc.Title,
		Model:            model,
		WorkingDirectory: workingDirectory,
		CreatedAt:        timePtr(createdAt),
		LastActive:       timePtr(lastActive),
		Context:          context,
		Archived:         doc.ArchivedAt != "",
		Usage:            doc.TokenUsage.usage(),
	}, nil
}

// parseTimeField parses an RFC3339 timestamp; empty or invalid input yields
// the zero time.
func parseTimeField(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return t
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func totalTokens(total, input, output int64) int64 {
	if total == 0 && (input != 0 || output != 0) {
		return input + output
	}
	return total
}

func buildReport(vibeHome string, sessions []Session, warnings []string, opts ReportOptions, now time.Time) (Report, error) {
	selected := sessions
	if opts.Session != "" {
		matches := matchingSessions(sessions, opts.Session)
		if len(matches) == 0 {
			return Report{}, fmt.Errorf("no session matches %q", opts.Session)
		}
		if len(matches) > 1 {
			return Report{}, fmt.Errorf("session prefix %q matches %d sessions; use a longer prefix", opts.Session, len(matches))
		}
		selected = matches
	}
	if opts.RootsOnly {
		roots := make([]Session, 0, len(selected))
		for _, session := range selected {
			if session.ParentID == "" {
				roots = append(roots, session)
			}
		}
		selected = roots
	}
	if opts.Session != "" && len(selected) == 0 {
		return Report{}, fmt.Errorf("session %q is excluded by --roots-only", opts.Session)
	}

	allWarnings := append([]string(nil), warnings...)

	if opts.Project != "" {
		var kept []Session
		noWorkingDir := 0
		for _, session := range selected {
			if session.WorkingDirectory == "" {
				noWorkingDir++
				continue
			}
			if pathWithin(session.WorkingDirectory, opts.Project) {
				kept = append(kept, session)
			}
		}
		if noWorkingDir > 0 {
			allWarnings = append(allWarnings, fmt.Sprintf("%d session(s) have no working directory and were excluded by the project filter", noWorkingDir))
		}
		selected = kept
	}

	if opts.Model != "" {
		var kept []Session
		for _, session := range selected {
			if session.Model == opts.Model {
				kept = append(kept, session)
			}
		}
		selected = kept
	}

	if opts.TitleQuery != "" {
		needle := strings.ToLower(opts.TitleQuery)
		var kept []Session
		for _, session := range selected {
			if strings.Contains(strings.ToLower(session.Title), needle) {
				kept = append(kept, session)
			}
		}
		selected = kept
	}

	if !opts.IncludeArchived {
		var kept []Session
		archived := 0
		for _, session := range selected {
			if session.Archived {
				archived++
				continue
			}
			kept = append(kept, session)
		}
		if archived > 0 {
			allWarnings = append(allWarnings, fmt.Sprintf("%d archived session(s) excluded; pass --include-archived to include them", archived))
		}
		selected = kept
	}

	if !opts.Since.IsZero() {
		var kept []Session
		unknown := 0
		for _, session := range selected {
			active := session.activeTime()
			if active.IsZero() {
				unknown++
				continue
			}
			if !active.Before(opts.Since) {
				kept = append(kept, session)
			}
		}
		if unknown > 0 {
			allWarnings = append(allWarnings, fmt.Sprintf("%d session(s) have no timestamp and were excluded by the time filter", unknown))
		}
		selected = kept
	}

	// Compute costs before any sorting, limiting or pagination so cost-based
	// ordering uses real values and summary totals stay untruncated. Ties break
	// by ID for a deterministic order.
	if opts.Cost {
		var noModel int
		var noModelTokens int64
		missingModels := map[string]int{}
		for i := range selected {
			selected[i].CostUSD = costFor(selected[i].Usage, opts.Prices.priceFor(selected[i].Model))
			if selected[i].Model == "" {
				noModel++
				noModelTokens += selected[i].Usage.TotalTokens
			} else if _, ok := opts.Prices.Models[selected[i].Model]; !ok {
				missingModels[selected[i].Model]++
			}
		}
		if noModel > 0 {
			allWarnings = append(allWarnings, fmt.Sprintf("%d session(s) (%s tokens) have no model; priced at the default rate", noModel, formatInt(noModelTokens)))
		}
		if len(missingModels) > 0 {
			names := make([]string, 0, len(missingModels))
			for name := range missingModels {
				names = append(names, name)
			}
			sort.Strings(names)
			allWarnings = append(allWarnings, fmt.Sprintf("model(s) %s missing from the price table; priced at the default rate", strings.Join(names, ", ")))
		}
	}

	selected = append([]Session(nil), selected...)
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].Usage.TotalTokens == selected[j].Usage.TotalTokens {
			return selected[i].ID < selected[j].ID
		}
		return selected[i].Usage.TotalTokens > selected[j].Usage.TotalTokens
	})

	if opts.Sort != "" {
		sortSessions(selected, opts.Sort, opts.Desc)
	}

	report := Report{
		VibeHome:    vibeHome,
		GeneratedAt: now.UTC(),
		Scope: Scope{
			Session:         opts.Session,
			RootsOnly:       opts.RootsOnly,
			Project:         opts.Project,
			DeltaSince:      opts.DeltaSince,
			Top:             opts.Top,
			GroupBy:         opts.GroupBy,
			IncludeArchived: opts.IncludeArchived,
		},
		Sessions:        selected,
		CostEnabled:     opts.Cost,
		PriceSource:     opts.PriceSource,
		PriceProvenance: opts.PriceProvenance,
		// buildReport always sums live cumulative counters, so the totals are
		// a lifetime basis even when a period filter selected the sessions.
		LifetimeBasis: true,
		Basis:         BasisLifetime,
		Warnings:      allWarnings,
	}
	if !opts.Since.IsZero() {
		// Live sessions active since a date still total lifetime counters.
		report.Basis = BasisLivePeriod
	}
	if report.Sessions == nil {
		report.Sessions = []Session{}
	}
	if !opts.Since.IsZero() {
		since := opts.Since
		report.Scope.Since = &since
	}
	if opts.Top > 0 && len(selected) > opts.Top {
		report.Sessions = selected[:opts.Top]
	}

	report.Summary.Sessions = len(selected)
	var breakdown *ContextBreakdown
	for _, session := range selected {
		if session.ParentID == "" {
			report.Summary.RootSessions++
		} else {
			report.Summary.ChildSessions++
		}
		report.Summary.InputTokens += session.Usage.InputTokens
		report.Summary.OutputTokens += session.Usage.OutputTokens
		report.Summary.TotalTokens += session.Usage.TotalTokens
		report.Summary.CachedInputTokens += session.Usage.CachedInputTokens
		report.Summary.CostUSD += session.CostUSD
		if session.Context != nil {
			report.Summary.ContextTokens += session.Context.TotalTokens
		}
		if session.ContextBreakdown != nil {
			if breakdown == nil {
				breakdown = &ContextBreakdown{}
			}
			breakdown.System += session.ContextBreakdown.System
			breakdown.Tools += session.ContextBreakdown.Tools
			breakdown.Skills += session.ContextBreakdown.Skills
			breakdown.Conversation += session.ContextBreakdown.Conversation
			breakdown.Sessions++
		}
	}
	report.Breakdown = breakdown
	if report.Summary.InputTokens > 0 {
		report.Summary.CacheHitRate = float64(report.Summary.CachedInputTokens) / float64(report.Summary.InputTokens)
	}

	if opts.GroupBy != "" {
		report.Groups = buildGroups(selected, opts.GroupBy)
		if opts.Sort != "" {
			sortGroups(report.Groups, opts.Sort, opts.Desc)
		}
	}
	return report, nil
}

// pathWithin reports whether path equals root or lives underneath it.
func pathWithin(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == root {
		return true
	}
	return strings.HasPrefix(path, root+string(os.PathSeparator))
}

func buildGroups(sessions []Session, groupBy string) []Group {
	index := make(map[string]int)
	var groups []Group
	for _, session := range sessions {
		key := groupKey(session, groupBy)
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, Group{Key: key})
		}
		g := &groups[i]
		g.Sessions++
		g.Usage.InputTokens += session.Usage.InputTokens
		g.Usage.OutputTokens += session.Usage.OutputTokens
		g.Usage.TotalTokens += session.Usage.TotalTokens
		g.Usage.CachedInputTokens += session.Usage.CachedInputTokens
		g.CostUSD += session.CostUSD
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].Usage.TotalTokens == groups[j].Usage.TotalTokens {
			return groups[i].Key < groups[j].Key
		}
		return groups[i].Usage.TotalTokens > groups[j].Usage.TotalTokens
	})
	return groups
}

func groupKey(session Session, groupBy string) string {
	switch groupBy {
	case "model":
		if session.Model != "" {
			return session.Model
		}
	case "project":
		if session.WorkingDirectory != "" {
			return session.WorkingDirectory
		}
	case "day":
		if session.HistoryDay != "" {
			return session.HistoryDay
		}
		if active := session.activeTime(); !active.IsZero() {
			return active.Local().Format("2006-01-02")
		}
	}
	return "(unknown)"
}

func matchingSessions(sessions []Session, idOrPrefix string) []Session {
	for _, session := range sessions {
		if session.ID == idOrPrefix {
			return []Session{session}
		}
	}
	var matches []Session
	for _, session := range sessions {
		if strings.HasPrefix(session.ID, idOrPrefix) {
			matches = append(matches, session)
		}
	}
	return matches
}

func compareInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func compareFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func contextTokens(s Session) int64 {
	if s.Context == nil {
		return -1 // unknown sorts before any known value
	}
	return s.Context.TotalTokens
}

// compareSessions compares two sessions by the given sort field.
func compareSessions(field string, a, b Session) int {
	switch field {
	case "id":
		return strings.Compare(a.ID, b.ID)
	case "title":
		return strings.Compare(a.Title, b.Title)
	case "status":
		return strings.Compare(a.Status, b.Status)
	case "model":
		return strings.Compare(a.Model, b.Model)
	case "project":
		return strings.Compare(a.WorkingDirectory, b.WorkingDirectory)
	case "context":
		return compareInt64(contextTokens(a), contextTokens(b))
	case "input":
		return compareInt64(a.Usage.InputTokens, b.Usage.InputTokens)
	case "output":
		return compareInt64(a.Usage.OutputTokens, b.Usage.OutputTokens)
	case "total", "share":
		return compareInt64(a.Usage.TotalTokens, b.Usage.TotalTokens)
	case "cached":
		return compareInt64(a.Usage.CachedInputTokens, b.Usage.CachedInputTokens)
	case "cost":
		return compareFloat(a.CostUSD, b.CostUSD)
	default:
		return 0
	}
}

// sortSessions re-sorts by field; ties break by ID ascending for a stable,
// deterministic order that does not flip with the sort direction (matching the
// default total-tokens sort).
func sortSessions(sessions []Session, field string, desc bool) {
	sort.SliceStable(sessions, func(i, j int) bool {
		c := compareSessions(field, sessions[i], sessions[j])
		if c == 0 {
			return sessions[i].ID < sessions[j].ID
		}
		if desc {
			return c > 0
		}
		return c < 0
	})
}

// compareGroups compares two groups by the given sort field.
func compareGroups(field string, a, b Group) int {
	switch field {
	case "key":
		return strings.Compare(a.Key, b.Key)
	case "sessions":
		return compareInt64(int64(a.Sessions), int64(b.Sessions))
	case "input":
		return compareInt64(a.Usage.InputTokens, b.Usage.InputTokens)
	case "output":
		return compareInt64(a.Usage.OutputTokens, b.Usage.OutputTokens)
	case "total", "share":
		return compareInt64(a.Usage.TotalTokens, b.Usage.TotalTokens)
	case "cached":
		return compareInt64(a.Usage.CachedInputTokens, b.Usage.CachedInputTokens)
	case "cost":
		return compareFloat(a.CostUSD, b.CostUSD)
	default:
		return 0
	}
}

// sortGroups re-sorts by field; ties break by key ascending for a stable,
// deterministic order that does not flip with the sort direction.
func sortGroups(groups []Group, field string, desc bool) {
	sort.SliceStable(groups, func(i, j int) bool {
		c := compareGroups(field, groups[i], groups[j])
		if c == 0 {
			return groups[i].Key < groups[j].Key
		}
		if desc {
			return c > 0
		}
		return c < 0
	})
}
