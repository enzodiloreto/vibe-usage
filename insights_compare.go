package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// insights_compare.go holds the Phase 5 derived-insight calculations that need
// the recorded timeline (not just the filtered report): equivalent-window
// comparisons, heavy-session detection, cheaper-model what-ifs, cache hit-rate
// change, and the forecast extras (estimated spend today, time-to-budget). Like
// insights.go, every function here is pure and deterministic: it derives locally
// from recorded data and the price table, never calls an external service, and
// suppresses a claim (with a stated reason) when the evidence is insufficient.

// CompareKind identifies which equivalent-window comparison to build.
type CompareKind string

const (
	CompareToday CompareKind = "today" // today so far vs yesterday at the same wall-clock time
	CompareWeek  CompareKind = "week"  // rolling last 7 days vs the preceding 7 days
	CompareMonth CompareKind = "month" // month to date vs the prior month at the same elapsed point
)

// comparisonWindows resolves the current and previous equivalent windows for a
// comparison kind. Calendar-aligned kinds (today, month) use AddDate so the
// comparison stays correct across daylight-saving transitions and month-length
// differences; the rolling week kind is duration-based by definition.
func comparisonWindows(kind CompareKind, now time.Time) (curStart, curEnd time.Time, curLabel string, prevStart, prevEnd time.Time, prevLabel, note string) {
	loc := now.Location()
	todayMidnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	switch kind {
	case CompareToday:
		curStart, curEnd = todayMidnight, now
		curLabel = "Today so far"
		// Same wall-clock time yesterday: AddDate preserves local time-of-day
		// across a DST shift, so both windows span the same clock interval.
		prevStart = todayMidnight.AddDate(0, 0, -1)
		prevEnd = now.AddDate(0, 0, -1)
		prevLabel = "Yesterday, same time"
	case CompareWeek:
		curStart, curEnd = now.Add(-7*24*time.Hour), now
		curLabel = "Last 7 days"
		prevStart, prevEnd = now.Add(-14*24*time.Hour), now.Add(-7*24*time.Hour)
		prevLabel = "Preceding 7 days"
	case CompareMonth:
		monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
		curStart, curEnd = monthStart, now
		curLabel = "Month to date"
		prevMonthStart := monthStart.AddDate(0, -1, 0)
		prevStart = prevMonthStart
		// Same day-of-month and wall-clock time in the prior month, clamped to
		// the prior month's length so leap years and shorter months are honest.
		daysInPrevMonth := monthStart.AddDate(0, 0, -1).Day()
		day := now.Day()
		if day > daysInPrevMonth {
			day = daysInPrevMonth
			note = "the prior month is shorter than the elapsed month-to-date; the comparison uses the prior month's last day"
		}
		prevEnd = time.Date(prevMonthStart.Year(), prevMonthStart.Month(), day, now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), loc)
		prevLabel = "Prior month, same elapsed"
	}
	return
}

// windowTotals sums the recorded deltas whose interval ends within (start, end]:
// cost (when enabled), total tokens, input tokens, and cached input tokens.
func windowTotals(events []historyEvent, prices PriceTable, start, end time.Time, costEnabled bool) (cost float64, tokens, input, cached int64) {
	for _, ev := range events {
		if !ev.end.After(start) {
			continue
		}
		if !end.IsZero() && ev.end.After(end) {
			continue
		}
		tokens += ev.session.Usage.TotalTokens
		input += ev.session.Usage.InputTokens
		cached += ev.session.Usage.CachedInputTokens
		if costEnabled {
			cost += costFor(ev.session.Usage, prices.priceFor(ev.session.Model))
		}
	}
	return
}

// BuildWindowComparison computes an equivalent-window comparison from the
// recorded timeline. historyStart is the true timestamp of the first recorded
// record (zero when unknown); it is used to detect incomplete coverage so a
// percentage is never computed over a partially observed window. It returns nil
// when there are too few records to form any delta.
func BuildWindowComparison(snapshots []historySnapshot, historyStart time.Time, prices PriceTable, now time.Time, kind CompareKind, costEnabled bool) *WindowComparison {
	if len(snapshots) < 2 {
		return nil
	}
	events, _ := makeHistoryEvents(snapshots)
	return buildWindowComparisonFromEvents(events, historyStart, prices, now, kind, costEnabled)
}

// buildWindowComparisonFromEvents computes the comparison from pre-filtered
// events, so a project/model/session filter isolates the comparison to the same
// population as the report (A1/A5). The events must already carry the report's
// non-time filters; the comparison applies its own adjacent time windows.
func buildWindowComparisonFromEvents(events []historyEvent, historyStart time.Time, prices PriceTable, now time.Time, kind CompareKind, costEnabled bool) *WindowComparison {
	curStart, curEnd, curLabel, prevStart, prevEnd, prevLabel, note := comparisonWindows(kind, now)
	curCost, curTok, curInput, curCached := windowTotals(events, prices, curStart, curEnd, costEnabled)
	prevCost, prevTok, prevInput, prevCached := windowTotals(events, prices, prevStart, prevEnd, costEnabled)

	cmp := &WindowComparison{
		Kind:           string(kind),
		CurrentLabel:   curLabel,
		CurrentStart:   curStart,
		CurrentEnd:     curEnd,
		CurrentCost:    curCost,
		CurrentTokens:  curTok,
		PreviousLabel:  prevLabel,
		PreviousStart:  prevStart,
		PreviousEnd:    prevEnd,
		PreviousCost:   prevCost,
		PreviousTokens: prevTok,
		Note:           note,
	}
	if rate, ok := CacheHitRate(curCached, curInput); ok {
		rate := rate
		cmp.CurrentCacheHitRate = &rate
	}
	if rate, ok := CacheHitRate(prevCached, prevInput); ok {
		rate := rate
		cmp.PreviousCacheHitRate = &rate
	}

	// Coverage: both windows must lie entirely at or after the first record.
	// When historyStart is unknown we cannot prove coverage, so we suppress.
	coverageOK := false
	if !historyStart.IsZero() {
		coverageOK = !curStart.Before(historyStart) && !prevStart.Before(historyStart)
	}
	var suppressed []string
	if !coverageOK {
		suppressed = append(suppressed, "recorded history does not fully cover both windows")
	}
	if costEnabled {
		if coverageOK && prevCost > 0 {
			d := (curCost - prevCost) / prevCost * 100
			cmp.CostDeltaPct = &d
		} else if coverageOK {
			suppressed = append(suppressed, "previous window cost is zero")
		}
	}
	if coverageOK && prevTok > 0 {
		d := float64(curTok-prevTok) / float64(prevTok) * 100
		cmp.TokenDeltaPct = &d
	} else if coverageOK {
		suppressed = append(suppressed, "previous window tokens are zero")
	}
	if len(suppressed) > 0 {
		cmp.SuppressedReason = strings.Join(suppressed, "; ")
	}
	return cmp
}

// CompareKindForPeriod maps a dashboard period selection to a comparison kind.
// Custom and all-time selections have no single equivalent previous window, so
// they return false rather than fabricating a comparison.
func CompareKindForPeriod(period string) (CompareKind, bool) {
	switch period {
	case "today":
		return CompareToday, true
	case "week":
		return CompareWeek, true
	case "month":
		return CompareMonth, true
	}
	return "", false
}

// CompareKindForFilter maps a CLI time filter to a comparison kind. Absolute
// and duration selections match only when they land exactly on a calendar
// boundary (local midnight for today, month start for month) or a rolling week.
func CompareKindForFilter(filter timeFilter, since time.Time, now time.Time) (CompareKind, bool) {
	switch filter.kind {
	case filterToday:
		return CompareToday, true
	case filterWeek:
		return CompareWeek, true
	}
	if since.IsZero() {
		return "", false
	}
	loc := now.Location()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
	if since.Equal(midnight) {
		return CompareToday, true
	}
	if since.Equal(monthStart) {
		return CompareMonth, true
	}
	if d := now.Sub(since); d >= 7*24*time.Hour-time.Minute && d <= 7*24*time.Hour+time.Minute {
		return CompareWeek, true
	}
	return "", false
}

// PreviousWindowStart returns the start of the previous equivalent window for a
// comparison kind, so a caller can bound a windowed history read to cover both
// the current and the previous window. It returns the zero time when the kind
// is empty.
func PreviousWindowStart(kind CompareKind, now time.Time) time.Time {
	if kind == "" {
		return time.Time{}
	}
	_, _, _, prevStart, _, _, _ := comparisonWindows(kind, now)
	return prevStart
}

const (
	// heavyMinSessions is the minimum number of sessions required before any
	// session is flagged heavy, so a single-session report is never called an
	// outlier.
	heavyMinSessions = 3
	// heavyShareThreshold flags a session that accounts for at least this
	// fraction of the selected total cost.
	heavyShareThreshold = 0.5
	// heavyAbsoluteUSD flags a session whose estimated cost alone reaches this
	// many dollars, regardless of share.
	heavyAbsoluteUSD = 10.0
	// heavyMaxReported bounds how many heavy sessions are surfaced.
	heavyMaxReported = 5
)

// DetectHeavySessions flags sessions whose estimated cost dominates the
// selected total. The threshold is explainable: a session is heavy when the
// report has at least heavyMinSessions sessions and the session either accounts
// for at least heavyShareThreshold of the total cost or costs at least
// heavyAbsoluteUSD on its own. It returns nil when cost is disabled or the
// sample is too small.
func DetectHeavySessions(report Report) []HeavySession {
	if !report.CostEnabled || len(report.Sessions) < heavyMinSessions {
		return nil
	}
	total := report.Summary.CostUSD
	var heavy []HeavySession
	for _, session := range report.Sessions {
		share := 0.0
		if total > 0 {
			share = session.CostUSD / total
		}
		var reasons []string
		if share >= heavyShareThreshold {
			reasons = append(reasons, fmt.Sprintf("accounts for %.0f%% of the selected cost", share*100))
		}
		if session.CostUSD >= heavyAbsoluteUSD {
			reasons = append(reasons, fmt.Sprintf("estimated cost $%.2f reaches the $%.2f heavy threshold", session.CostUSD, heavyAbsoluteUSD))
		}
		if len(reasons) == 0 {
			continue
		}
		heavy = append(heavy, HeavySession{
			ID:           session.ID,
			Title:        session.Title,
			Model:        session.Model,
			Project:      session.WorkingDirectory,
			CostUSD:      session.CostUSD,
			Tokens:       session.Usage.TotalTokens,
			CostShare:    share,
			ThresholdUSD: heavyAbsoluteUSD,
			Reason:       strings.Join(reasons, "; "),
		})
	}
	sort.Slice(heavy, func(i, j int) bool {
		if heavy[i].CostUSD != heavy[j].CostUSD {
			return heavy[i].CostUSD > heavy[j].CostUSD
		}
		return heavy[i].ID < heavy[j].ID
	})
	if len(heavy) > heavyMaxReported {
		heavy = heavy[:heavyMaxReported]
	}
	return heavy
}

// simulateCheaperAlternatives finds, for each of the top models by cost, the
// known model that would be cheapest for the same token volumes. It uses
// SimulateCheaperModel, so an alternative is only reported when both prices are
// known and the alternative is genuinely cheaper. It returns nil when cost is
// disabled.
func simulateCheaperAlternatives(report Report, prices PriceTable, source string, limit int) []CheaperModelSim {
	if !report.CostEnabled || limit <= 0 {
		return nil
	}
	// Aggregate usage per model across the selected sessions.
	usageByModel := make(map[string]Usage)
	for _, session := range report.Sessions {
		if session.Model == "" {
			continue
		}
		usageByModel[session.Model] = addHistoryUsage(usageByModel[session.Model], session.Usage)
	}
	// Rank models by their actual estimated cost to pick the top ones.
	groups := buildGroups(report.Sessions, "model")
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].CostUSD != groups[j].CostUSD {
			return groups[i].CostUSD > groups[j].CostUSD
		}
		return groups[i].Key < groups[j].Key
	})
	var sims []CheaperModelSim
	for _, g := range groups {
		if len(sims) >= limit {
			break
		}
		from := g.Key
		usage, ok := usageByModel[from]
		if !ok {
			continue
		}
		if _, known := prices.Models[from]; !known {
			continue // cannot price the current model; skip rather than guess
		}
		// Find the known alternative with the largest positive difference.
		var best CheaperModelSim
		found := false
		for to := range prices.Models {
			if to == from {
				continue
			}
			sim, ok := SimulateCheaperModel(from, to, usage, prices, source)
			if !ok || sim.DifferenceUSD <= 0 {
				continue
			}
			if !found || sim.DifferenceUSD > best.DifferenceUSD {
				best = sim
				found = true
			}
		}
		if found {
			sims = append(sims, best)
		}
	}
	return sims
}

// simulateWholeReport reprices the entire selected usage as if it all ran on
// targetModel, compared against the actual mixed-model cost. It returns false
// when the target model has no known price or cost is disabled.
func simulateWholeReport(report Report, targetModel string, prices PriceTable, source string) (CheaperModelSim, bool) {
	if !report.CostEnabled || targetModel == "" {
		return CheaperModelSim{}, false
	}
	toPrice, ok := prices.Models[targetModel]
	if !ok {
		return CheaperModelSim{}, false
	}
	var total Usage
	for _, session := range report.Sessions {
		total = addHistoryUsage(total, session.Usage)
	}
	simulated := costFor(total, toPrice)
	actual := report.Summary.CostUSD
	return CheaperModelSim{
		FromModel:        "current mix",
		ToModel:          targetModel,
		CurrentCostUSD:   actual,
		SimulatedCostUSD: simulated,
		DifferenceUSD:    actual - simulated,
		RateSource:       source,
		Assumptions:      "entire selected usage repriced on one model; quality, capability, availability, token counts and cache behavior may differ; estimate only, no settings changed",
	}, true
}

// extendForecast adds the estimated spend for today and the time-to-budget
// estimate to an already-computed forecast. It handles the edge cases
// explicitly: no budget configured, budget already exceeded, and zero average
// daily pace (which would otherwise divide by zero or imply an infinite wait).
func extendForecast(f *Forecast, days []dailySpend, now time.Time, budget float64) {
	if f == nil || f.Status != "ok" {
		return
	}
	loc := now.Location()
	todayMidnight := localMidnightAt(now, loc)
	var todayMeasured float64
	for _, d := range days {
		if d.day.Equal(todayMidnight) {
			todayMeasured = d.cost
		}
	}
	// Divide by the actual local day length so 23- and 25-hour DST days are
	// handled correctly rather than assuming a fixed 24-hour day.
	dayLength := localDayLength(now, loc).Hours()
	if dayLength <= 0 {
		dayLength = 24
	}
	elapsed := now.Sub(todayMidnight).Hours() / dayLength
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > 1 {
		elapsed = 1
	}
	f.EstimatedTodayUSD = todayMeasured + f.AvgDailyUSD*(1-elapsed)

	if budget <= 0 {
		f.TimeToBudgetStatus = "no-budget"
		f.TimeToBudgetNote = "no budget configured; pass --budget to estimate time-to-budget"
		return
	}
	f.BudgetUSD = budget
	remaining := budget - f.MonthToDateUSD
	if remaining <= 0 {
		f.TimeToBudgetStatus = "exceeded"
		f.TimeToBudgetNote = fmt.Sprintf("month-to-date spend $%.2f already meets or exceeds the $%.2f budget", f.MonthToDateUSD, budget)
		return
	}
	if f.AvgDailyUSD <= 0 {
		f.TimeToBudgetStatus = "zero-pace"
		f.TimeToBudgetNote = "average daily spend is zero; the budget is not reached at the current pace"
		return
	}
	f.TimeToBudgetDays = remaining / f.AvgDailyUSD
	f.TimeToBudgetStatus = "ok"
	f.TimeToBudgetNote = fmt.Sprintf("at $%.2f/day, the remaining $%.2f lasts about %.1f more days", f.AvgDailyUSD, remaining, f.TimeToBudgetDays)
}

// InsightsOptions bundles the inputs for buildInsightsFull that go beyond the
// filtered report: the recorded timeline, the true history start, and the
// optional comparison and simulation selections.
type InsightsOptions struct {
	Snapshots     []historySnapshot
	HistoryStart  time.Time // true first record time; zero when unknown
	DailyCosts    []dailySpend
	Now           time.Time
	Prices        PriceTable
	PriceSource   string
	DataAge       time.Duration
	Budget        float64
	CompareKind   CompareKind // empty disables the window comparison
	SimulateModel string      // optional --simulate-model target
	// Events are the report's non-time-filtered history events, used for the
	// comparison so a project/model/session filter isolates it to the same
	// population as the report. When nil, events are derived from Snapshots
	// (unfiltered) for backward compatibility.
	Events []historyEvent
}

// buildInsightsFull derives the complete insights for a report: the base
// insights from buildInsights plus the timeline-dependent Phase 5 measurements
// (window comparison, cache hit-rate change, heavy sessions, cheaper-model
// alternatives, forecast extras, and an optional whole-report simulation).
func buildInsightsFull(report Report, opts InsightsOptions) *Insights {
	ins := buildInsights(report, opts.DailyCosts, opts.Now, opts.Prices, opts.PriceSource, opts.DataAge)

	// Equivalent-window comparison and the cache hit-rate change it implies.
	// Use the report's filtered events when provided so the comparison matches
	// the report's population; otherwise fall back to the full timeline.
	if opts.CompareKind != "" && len(opts.Snapshots) >= 2 {
		var cmp *WindowComparison
		if opts.Events != nil {
			cmp = buildWindowComparisonFromEvents(opts.Events, opts.HistoryStart, opts.Prices, opts.Now, opts.CompareKind, report.CostEnabled)
		} else {
			cmp = BuildWindowComparison(opts.Snapshots, opts.HistoryStart, opts.Prices, opts.Now, opts.CompareKind, report.CostEnabled)
		}
		if cmp != nil {
			ins.Comparison = cmp
			if cmp.CurrentCacheHitRate != nil && cmp.PreviousCacheHitRate != nil {
				pp := PercentPointChange(*cmp.PreviousCacheHitRate, *cmp.CurrentCacheHitRate)
				ins.CacheHitRateChangePP = &pp
				ins.CacheHitRateChangeNote = fmt.Sprintf("cache hit rate moved from %.1f%% (%s) to %.1f%% (%s)", *cmp.PreviousCacheHitRate*100, cmp.PreviousLabel, *cmp.CurrentCacheHitRate*100, cmp.CurrentLabel)
			}
		}
	}

	// Heavy-session detection over the selected total.
	ins.HeavySessions = DetectHeavySessions(report)

	// Root-agent vs subagent cost breakdown (C5). Computed from the report's
	// filtered sessions so root-only, project, and time filters are respected.
	if report.CostEnabled && len(report.Sessions) > 0 {
		breakdown := buildRootCostBreakdown(report.Sessions)
		if breakdown.TotalUSD > 0 {
			ins.RootCosts = &breakdown
		}
	}

	// Spending anomalies (C4): unusual daily spend versus a median/MAD baseline
	// of previous eligible days, using the report's filtered events and daily
	// coverage so filters isolate the analysis.
	if report.CostEnabled && len(opts.DailyCosts) > 0 {
		contributors := buildDayContributors(opts.Events, opts.Prices, opts.Now.Location())
		ins.Anomalies = detectSpendingAnomalies(opts.DailyCosts, contributors, opts.Now)
	}

	// Cheaper-model what-ifs for the leading models.
	if report.CostEnabled {
		ins.CheaperModels = simulateCheaperAlternatives(report, opts.Prices, opts.PriceSource, 3)
	}

	// Forecast extras: estimated spend today and time-to-budget.
	extendForecast(ins.Forecast, opts.DailyCosts, opts.Now, opts.Budget)

	// Optional whole-report what-if requested via --simulate-model.
	if opts.SimulateModel != "" {
		if sim, ok := simulateWholeReport(report, opts.SimulateModel, opts.Prices, opts.PriceSource); ok {
			ins.Simulation = &sim
		}
	}
	return ins
}
