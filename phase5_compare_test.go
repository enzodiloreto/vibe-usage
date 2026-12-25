package main

import (
	"strings"
	"testing"
	"time"
)

// cumSession builds a session whose counters are all input tokens (no cached,
// no output) so cost = tokens * price.Input / 1e6 and tokens are easy to reason
// about in known-answer comparison tests.
func cumSession(id string, input, cached int64) Session {
	return Session{
		ID:               id,
		Title:            "Title for " + id,
		Model:            "test-model",
		WorkingDirectory: "/tmp/" + id,
		Usage:            Usage{InputTokens: input, CachedInputTokens: cached, TotalTokens: input},
		Source:           "listing-summary.json",
	}
}

func testPrices() PriceTable {
	return PriceTable{
		Default: Price{Input: 2.0, Output: 6.0, CachedInput: 0.5},
		Models: map[string]Price{
			"test-model": {Input: 2.0, Output: 6.0, CachedInput: 0.5},
			"mini":       {Input: 1.0, Output: 3.0, CachedInput: 0.1},
		},
	}
}

// TestComparisonWindowsToday verifies the today window and the
// same-wall-clock-time yesterday window.
func TestComparisonWindowsToday(t *testing.T) {
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	curStart, curEnd, curLabel, prevStart, prevEnd, prevLabel, _ := comparisonWindows(CompareToday, now)
	if !curStart.Equal(time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC)) || !curEnd.Equal(now) {
		t.Errorf("current window = %v..%v, want today midnight..now", curStart, curEnd)
	}
	if !prevStart.Equal(time.Date(2024, 6, 9, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("previous start = %v, want yesterday midnight", prevStart)
	}
	if !prevEnd.Equal(time.Date(2024, 6, 9, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("previous end = %v, want yesterday same wall-clock time", prevEnd)
	}
	if curLabel == "" || prevLabel == "" {
		t.Error("both windows must be labelled")
	}
}

// TestComparisonWindowsTodayDST proves the today comparison compares the same
// wall-clock interval across a daylight-saving shift (spring forward), so the
// two windows span the same clock times even though their absolute durations
// differ by an hour.
func TestComparisonWindowsTodayDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("timezone database unavailable:", err)
	}
	// 2024-03-10 is the US spring-forward day (2:00 -> 3:00).
	now := time.Date(2024, 3, 11, 12, 30, 0, 0, loc)
	curStart, curEnd, _, prevStart, prevEnd, _, _ := comparisonWindows(CompareToday, now)
	if prevEnd.Hour() != now.Hour() || prevEnd.Minute() != now.Minute() {
		t.Errorf("previous end wall clock = %v, want same as now %v", prevEnd, now)
	}
	curDur := curEnd.Sub(curStart)
	prevDur := prevEnd.Sub(prevStart)
	// Yesterday (03-10) contained the spring-forward, so its midnight-to-12:30
	// span is one hour shorter in absolute time than today's.
	if curDur == prevDur {
		t.Errorf("expected DST to make the absolute durations differ (cur=%v prev=%v)", curDur, prevDur)
	}
	if prevDur != 11*time.Hour+30*time.Minute {
		t.Errorf("previous window absolute duration = %v, want 11h30m across spring-forward", prevDur)
	}
}

// TestComparisonWindowsMonthLeapClamp proves the month comparison clamps the
// prior-month day to the prior month's length in both leap and non-leap years.
func TestComparisonWindowsMonthLeapClamp(t *testing.T) {
	// 2024 is a leap year: February has 29 days. Now is March 31.
	nowLeap := time.Date(2024, 3, 31, 12, 0, 0, 0, time.UTC)
	_, _, _, prevStart, prevEnd, _, note := comparisonWindows(CompareMonth, nowLeap)
	if prevStart.Month() != time.February || prevStart.Day() != 1 {
		t.Errorf("previous start = %v, want 2024-02-01", prevStart)
	}
	if prevEnd.Month() != time.February || prevEnd.Day() != 29 {
		t.Errorf("previous end = %v, want clamped to 2024-02-29 (leap)", prevEnd)
	}
	if note == "" {
		t.Error("clamping a shorter prior month must set an explanatory note")
	}
	// 2023 is not a leap year: February has 28 days.
	nowCommon := time.Date(2023, 3, 31, 12, 0, 0, 0, time.UTC)
	_, _, _, _, prevEndCommon, _, noteCommon := comparisonWindows(CompareMonth, nowCommon)
	if prevEndCommon.Day() != 28 {
		t.Errorf("previous end = %v, want clamped to 2023-02-28 (non-leap)", prevEndCommon)
	}
	if noteCommon == "" {
		t.Error("non-leap clamp must set an explanatory note")
	}
	// A day that fits in the prior month needs no clamp and no note.
	nowFit := time.Date(2024, 3, 15, 12, 0, 0, 0, time.UTC)
	_, _, _, _, prevEndFit, _, noteFit := comparisonWindows(CompareMonth, nowFit)
	if prevEndFit.Day() != 15 || noteFit != "" {
		t.Errorf("fitting day: prevEnd=%v note=%q, want day 15 and no note", prevEndFit, noteFit)
	}
}

// todayFixture builds the canonical today-comparison timeline: yesterday's
// window totals 2000 input (1000 cached) and today's window totals 3000 input
// (2400 cached). Returns the snapshots and the true history start.
func todayFixture() ([]historySnapshot, time.Time) {
	t0 := time.Date(2024, 6, 9, 0, 0, 0, 0, time.UTC)
	snapshots := []historySnapshot{
		historyTestSnapshot(t0, cumSession("s1", 0, 0)),
		historyTestSnapshot(t0.Add(6*time.Hour), cumSession("s1", 1000, 500)),
		historyTestSnapshot(t0.Add(12*time.Hour), cumSession("s1", 2000, 1000)),
		historyTestSnapshot(t0.Add(24*time.Hour), cumSession("s1", 2000, 1000)), // idle tick, zero delta
		historyTestSnapshot(t0.Add(36*time.Hour), cumSession("s1", 5000, 3400)),
	}
	return snapshots, t0
}

// TestBuildWindowComparisonTodayKnownAnswer proves the today comparison totals
// and percentage deltas against hand-computed windows.
func TestBuildWindowComparisonTodayKnownAnswer(t *testing.T) {
	snapshots, start := todayFixture()
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	cmp := BuildWindowComparison(snapshots, start, testPrices(), now, CompareToday, true)
	if cmp == nil {
		t.Fatal("expected a comparison")
	}
	if cmp.Kind != "today" {
		t.Errorf("kind = %q, want today", cmp.Kind)
	}
	// Today window [06-10 00:00, 06-10 12:00]: one delta of 3000 input / 2400 cached.
	if cmp.CurrentTokens != 3000 {
		t.Errorf("current tokens = %d, want 3000", cmp.CurrentTokens)
	}
	// Yesterday window [06-09 00:00, 06-09 12:00]: two deltas of 1000 each.
	if cmp.PreviousTokens != 2000 {
		t.Errorf("previous tokens = %d, want 2000", cmp.PreviousTokens)
	}
	if cmp.TokenDeltaPct == nil || !nearlyEqual(*cmp.TokenDeltaPct, 50.0) {
		t.Errorf("token delta = %v, want +50%%", cmp.TokenDeltaPct)
	}
	// Cost: cached input bills at the cached rate. Today delta is 3000 input of
	// which 2400 cached: (600*2.0 + 2400*0.5)/1e6 = $0.0024. Yesterday delta is
	// 2000 input of which 1000 cached: (1000*2.0 + 1000*0.5)/1e6 = $0.0025.
	if !nearlyEqual(cmp.CurrentCost, 0.0024) || !nearlyEqual(cmp.PreviousCost, 0.0025) {
		t.Errorf("costs = %f / %f, want 0.0024 / 0.0025", cmp.CurrentCost, cmp.PreviousCost)
	}
	// Tokens rose 50% but cost fell 4% because today's usage is more cached.
	if cmp.CostDeltaPct == nil || !nearlyEqual(*cmp.CostDeltaPct, -4.0) {
		t.Errorf("cost delta = %v, want -4%%", cmp.CostDeltaPct)
	}
	// Cache hit rates: today 2400/3000 = 0.8, yesterday 1000/2000 = 0.5.
	if cmp.CurrentCacheHitRate == nil || !nearlyEqual(*cmp.CurrentCacheHitRate, 0.8) {
		t.Errorf("current cache hit rate = %v, want 0.8", cmp.CurrentCacheHitRate)
	}
	if cmp.PreviousCacheHitRate == nil || !nearlyEqual(*cmp.PreviousCacheHitRate, 0.5) {
		t.Errorf("previous cache hit rate = %v, want 0.5", cmp.PreviousCacheHitRate)
	}
	if cmp.SuppressedReason != "" {
		t.Errorf("unexpected suppression: %s", cmp.SuppressedReason)
	}
}

// TestBuildWindowComparisonSuppressesZeroDenominator proves a percentage is
// suppressed (with a reason) when the previous window is zero, even though
// coverage is complete.
func TestBuildWindowComparisonSuppressesZeroDenominator(t *testing.T) {
	t0 := time.Date(2024, 6, 9, 0, 0, 0, 0, time.UTC)
	// One big delta that ends today; nothing recorded in yesterday's window.
	snapshots := []historySnapshot{
		historyTestSnapshot(t0, cumSession("s1", 0, 0)),
		historyTestSnapshot(time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC), cumSession("s1", 3000, 0)),
	}
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	cmp := BuildWindowComparison(snapshots, t0, testPrices(), now, CompareToday, true)
	if cmp == nil {
		t.Fatal("expected a comparison")
	}
	if cmp.PreviousTokens != 0 || cmp.PreviousCost != 0 {
		t.Errorf("previous window should be zero, got tokens=%d cost=%f", cmp.PreviousTokens, cmp.PreviousCost)
	}
	if cmp.TokenDeltaPct != nil || cmp.CostDeltaPct != nil {
		t.Errorf("zero previous window must suppress percentages, got token=%v cost=%v", cmp.TokenDeltaPct, cmp.CostDeltaPct)
	}
	if !strings.Contains(cmp.SuppressedReason, "zero") {
		t.Errorf("suppression reason should mention zero, got %q", cmp.SuppressedReason)
	}
}

// TestBuildWindowComparisonSuppressesIncompleteCoverage proves a percentage is
// suppressed when recorded history does not cover the previous window.
func TestBuildWindowComparisonSuppressesIncompleteCoverage(t *testing.T) {
	snapshots, _ := todayFixture()
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	// History only starts at yesterday noon, after the previous window opened.
	historyStart := time.Date(2024, 6, 9, 12, 0, 0, 0, time.UTC)
	cmp := BuildWindowComparison(snapshots, historyStart, testPrices(), now, CompareToday, true)
	if cmp == nil {
		t.Fatal("expected a comparison")
	}
	if cmp.TokenDeltaPct != nil || cmp.CostDeltaPct != nil {
		t.Errorf("incomplete coverage must suppress percentages, got token=%v cost=%v", cmp.TokenDeltaPct, cmp.CostDeltaPct)
	}
	if !strings.Contains(cmp.SuppressedReason, "cover") {
		t.Errorf("suppression reason should mention coverage, got %q", cmp.SuppressedReason)
	}
}

// TestBuildWindowComparisonTooFewRecords proves no comparison is fabricated
// without at least two records.
func TestBuildWindowComparisonTooFewRecords(t *testing.T) {
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	one := []historySnapshot{historyTestSnapshot(now, cumSession("s1", 100, 0))}
	if cmp := BuildWindowComparison(one, now, testPrices(), now, CompareToday, true); cmp != nil {
		t.Errorf("single record should yield no comparison, got %+v", cmp)
	}
	if cmp := BuildWindowComparison(nil, time.Time{}, testPrices(), now, CompareToday, true); cmp != nil {
		t.Errorf("no records should yield no comparison, got %+v", cmp)
	}
}

// TestBuildWindowComparisonWeekKnownAnswer proves the rolling 7-day comparison
// against the preceding 7 days.
func TestBuildWindowComparisonWeekKnownAnswer(t *testing.T) {
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	start := time.Date(2024, 5, 27, 0, 0, 0, 0, time.UTC)
	snapshots := []historySnapshot{
		historyTestSnapshot(start, cumSession("s1", 0, 0)),
		// Previous window is [05-27 12:00, 06-03 12:00]: one delta of 1000.
		historyTestSnapshot(time.Date(2024, 5, 30, 12, 0, 0, 0, time.UTC), cumSession("s1", 1000, 0)),
		historyTestSnapshot(time.Date(2024, 6, 3, 12, 0, 0, 0, time.UTC), cumSession("s1", 1000, 0)), // idle
		// Current window is [06-03 12:00, 06-10 12:00]: two deltas of 2000.
		historyTestSnapshot(time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC), cumSession("s1", 3000, 0)),
		historyTestSnapshot(now, cumSession("s1", 5000, 0)),
	}
	cmp := BuildWindowComparison(snapshots, start, testPrices(), now, CompareWeek, false)
	if cmp == nil {
		t.Fatal("expected a comparison")
	}
	if cmp.PreviousTokens != 1000 {
		t.Errorf("previous tokens = %d, want 1000", cmp.PreviousTokens)
	}
	if cmp.CurrentTokens != 4000 {
		t.Errorf("current tokens = %d, want 4000", cmp.CurrentTokens)
	}
	if cmp.TokenDeltaPct == nil || !nearlyEqual(*cmp.TokenDeltaPct, 300.0) {
		t.Errorf("token delta = %v, want +300%%", cmp.TokenDeltaPct)
	}
	// Cost disabled: no cost delta even though tokens moved.
	if cmp.CostDeltaPct != nil {
		t.Errorf("cost delta should be nil when cost is disabled, got %v", *cmp.CostDeltaPct)
	}
}

// TestDetectHeavySessions proves the explainable threshold and minimum sample.
func TestDetectHeavySessions(t *testing.T) {
	mkReport := func(costs ...float64) Report {
		report := Report{CostEnabled: true}
		for i, c := range costs {
			id := string(rune('a' + i))
			report.Sessions = append(report.Sessions, Session{ID: id, Model: "m", Usage: Usage{TotalTokens: 100}, CostUSD: c})
			report.Summary.CostUSD += c
		}
		report.Summary.Sessions = len(costs)
		return report
	}
	// Too few sessions: never flag a single-session report as an outlier.
	if got := DetectHeavySessions(mkReport(100.0)); got != nil {
		t.Errorf("one session should not be flagged, got %+v", got)
	}
	if got := DetectHeavySessions(mkReport(100.0, 1.0)); got != nil {
		t.Errorf("two sessions should not be flagged (below minimum sample), got %+v", got)
	}
	// Share threshold: 8 of 10 total = 80% >= 50%.
	heavy := DetectHeavySessions(mkReport(8.0, 1.0, 1.0))
	if len(heavy) != 1 || heavy[0].ID != "a" {
		t.Fatalf("expected session a flagged by share, got %+v", heavy)
	}
	if !strings.Contains(heavy[0].Reason, "of the selected cost") {
		t.Errorf("share reason should explain the share, got %q", heavy[0].Reason)
	}
	if !nearlyEqual(heavy[0].CostShare, 0.8) {
		t.Errorf("share = %f, want 0.8", heavy[0].CostShare)
	}
	// Absolute threshold without dominance: 10 of 22 = 45% < 50% but >= $10.
	heavyAbs := DetectHeavySessions(mkReport(10.0, 6.0, 6.0))
	if len(heavyAbs) != 1 || heavyAbs[0].ID != "a" {
		t.Fatalf("expected session a flagged by absolute cost, got %+v", heavyAbs)
	}
	if !strings.Contains(heavyAbs[0].Reason, "heavy threshold") {
		t.Errorf("absolute reason should mention the threshold, got %q", heavyAbs[0].Reason)
	}
	// Nothing dominant and nothing expensive: no flags.
	if got := DetectHeavySessions(mkReport(4.0, 3.0, 3.0)); got != nil {
		t.Errorf("balanced costs should not be flagged, got %+v", got)
	}
	// Cost disabled: never flag.
	report := mkReport(100.0, 1.0, 1.0)
	report.CostEnabled = false
	if got := DetectHeavySessions(report); got != nil {
		t.Errorf("cost-disabled report should not be flagged, got %+v", got)
	}
}

// TestSimulateCheaperAlternatives proves the per-model what-if picks the
// cheapest known alternative for the same volumes.
func TestSimulateCheaperAlternatives(t *testing.T) {
	prices := PriceTable{Models: map[string]Price{
		"big":   {Input: 4.0, CachedInput: 0.4, Output: 12.0},
		"mid":   {Input: 2.0, CachedInput: 0.2, Output: 6.0},
		"small": {Input: 1.0, CachedInput: 0.1, Output: 3.0},
	}}
	usage := Usage{InputTokens: 1_000_000, CachedInputTokens: 500_000, OutputTokens: 100_000, TotalTokens: 1_100_000}
	report := Report{
		CostEnabled: true,
		Sessions: []Session{
			{ID: "a", Model: "big", Usage: usage, CostUSD: costFor(usage, prices.Models["big"])},
		},
	}
	report.Summary.CostUSD = costFor(usage, prices.Models["big"])
	sims := simulateCheaperAlternatives(report, prices, "test", 3)
	if len(sims) != 1 {
		t.Fatalf("expected one alternative for the big model, got %+v", sims)
	}
	if sims[0].FromModel != "big" || sims[0].ToModel != "small" {
		t.Errorf("expected big -> small (cheapest), got %s -> %s", sims[0].FromModel, sims[0].ToModel)
	}
	if sims[0].DifferenceUSD <= 0 {
		t.Errorf("cheaper alternative must show a positive difference, got %f", sims[0].DifferenceUSD)
	}
	// The cheapest model has no cheaper alternative, so it is not surfaced.
	cheapReport := Report{CostEnabled: true, Sessions: []Session{{ID: "b", Model: "small", Usage: usage, CostUSD: costFor(usage, prices.Models["small"])}}}
	if sims := simulateCheaperAlternatives(cheapReport, prices, "test", 3); len(sims) != 0 {
		t.Errorf("cheapest model should have no cheaper alternative, got %+v", sims)
	}
	// Cost disabled: nothing surfaced.
	offReport := report
	offReport.CostEnabled = false
	if sims := simulateCheaperAlternatives(offReport, prices, "test", 3); sims != nil {
		t.Errorf("cost-disabled report should surface nothing, got %+v", sims)
	}
}

// TestSimulateWholeReport proves the whole-report what-if reprices all selected
// usage on one target model against the actual mixed cost.
func TestSimulateWholeReport(t *testing.T) {
	prices := PriceTable{Models: map[string]Price{
		"big":   {Input: 4.0, CachedInput: 0.4, Output: 12.0},
		"small": {Input: 1.0, CachedInput: 0.1, Output: 3.0},
	}}
	usage := Usage{InputTokens: 1_000_000, CachedInputTokens: 500_000, OutputTokens: 100_000, TotalTokens: 1_100_000}
	actual := costFor(usage, prices.Models["big"]) // 3.4
	report := Report{
		CostEnabled: true,
		Sessions:    []Session{{ID: "a", Model: "big", Usage: usage, CostUSD: actual}},
	}
	report.Summary.CostUSD = actual
	sim, ok := simulateWholeReport(report, "small", prices, "test")
	if !ok {
		t.Fatal("expected a whole-report simulation")
	}
	if sim.FromModel != "current mix" || sim.ToModel != "small" {
		t.Errorf("unexpected models %q -> %q", sim.FromModel, sim.ToModel)
	}
	if !nearlyEqual(sim.CurrentCostUSD, 3.4) || !nearlyEqual(sim.SimulatedCostUSD, 0.85) {
		t.Errorf("costs = %f -> %f, want 3.4 -> 0.85", sim.CurrentCostUSD, sim.SimulatedCostUSD)
	}
	if !nearlyEqual(sim.DifferenceUSD, 2.55) {
		t.Errorf("difference = %f, want 2.55", sim.DifferenceUSD)
	}
	// Unknown target model must refuse.
	if _, ok := simulateWholeReport(report, "unknown", prices, "test"); ok {
		t.Error("unknown target model must be refused")
	}
}

// forecastFixture builds five fully-observed prior days at $2 plus a partially
// observed today at $1, with now at noon on the 10th.
func forecastFixture() (days []dailySpend, now time.Time) {
	loc := time.UTC
	now = time.Date(2024, 6, 10, 12, 0, 0, 0, loc)
	for i := 5; i >= 1; i-- {
		days = append(days, dailySpend{day: time.Date(2024, 6, 10-i, 0, 0, 0, 0, loc), cost: 2.0})
	}
	days = append(days, dailySpend{day: time.Date(2024, 6, 10, 0, 0, 0, 0, loc), cost: 1.0}) // today so far
	return days, now
}

// TestExtendForecastEstimatedToday proves the estimated spend for today combines
// measured-so-far with the projected remainder at the average daily rate.
func TestExtendForecastEstimatedToday(t *testing.T) {
	days, now := forecastFixture()
	f := BuildForecast(days, now, 21.0, time.Minute) // MTD = 5*2 + 1 = 11? see below
	if f.Status != "ok" {
		t.Fatalf("forecast unavailable: %s", f.Reason)
	}
	// Avg over the 5 prior days = $2. Today measured $1 at noon (0.5 elapsed).
	extendForecast(&f, days, now, 0)
	// Estimated today = measured $1 + avg $2 * remaining 0.5 = $2.
	if !nearlyEqual(f.EstimatedTodayUSD, 2.0) {
		t.Errorf("estimated today = %f, want 2.0", f.EstimatedTodayUSD)
	}
	if f.TimeToBudgetStatus != "no-budget" {
		t.Errorf("no budget should give no-budget status, got %q", f.TimeToBudgetStatus)
	}
}

// TestExtendForecastTimeToBudget proves the time-to-budget estimate and its
// edge cases: ok, already exceeded, and zero pace.
func TestExtendForecastTimeToBudget(t *testing.T) {
	days, now := forecastFixture()
	// Ok case: MTD $11, budget $100, avg $2/day -> remaining $89 / $2 = 44.5 days.
	f := BuildForecast(days, now, 11.0, 0)
	extendForecast(&f, days, now, 100.0)
	if f.TimeToBudgetStatus != "ok" {
		t.Fatalf("expected ok time-to-budget, got %q (%s)", f.TimeToBudgetStatus, f.TimeToBudgetNote)
	}
	if !nearlyEqual(f.TimeToBudgetDays, 44.5) {
		t.Errorf("time-to-budget days = %f, want 44.5", f.TimeToBudgetDays)
	}
	if !nearlyEqual(f.BudgetUSD, 100.0) {
		t.Errorf("budget = %f, want 100", f.BudgetUSD)
	}
	// Exceeded: MTD already meets the budget.
	fExceeded := BuildForecast(days, now, 11.0, 0)
	extendForecast(&fExceeded, days, now, 5.0)
	if fExceeded.TimeToBudgetStatus != "exceeded" {
		t.Errorf("expected exceeded status, got %q", fExceeded.TimeToBudgetStatus)
	}
	// Zero pace: average daily spend is zero, so the budget is never reached.
	var zeroDays []dailySpend
	for i := 5; i >= 1; i-- {
		zeroDays = append(zeroDays, dailySpend{day: time.Date(2024, 6, 10-i, 0, 0, 0, 0, time.UTC), cost: 0})
	}
	fZero := BuildForecast(zeroDays, now, 0.0, 0)
	if fZero.Status != "ok" {
		t.Fatalf("zero-cost days should still forecast, got %s", fZero.Reason)
	}
	extendForecast(&fZero, zeroDays, now, 100.0)
	if fZero.TimeToBudgetStatus != "zero-pace" {
		t.Errorf("expected zero-pace status, got %q", fZero.TimeToBudgetStatus)
	}
	if fZero.TimeToBudgetDays != 0 {
		t.Errorf("zero pace must not fabricate a day count, got %f", fZero.TimeToBudgetDays)
	}
}

// TestBuildInsightsFullWiresComparison proves buildInsightsFull populates the
// window comparison, the cache hit-rate change in percentage points, heavy
// sessions, cheaper-model alternatives, and forecast extras.
func TestBuildInsightsFullWiresComparison(t *testing.T) {
	snapshots, start := todayFixture()
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	days, _ := forecastFixture()

	// A report whose selected total matches the "today" window (3000 input,
	// 2400 cached) so the base insights and the comparison agree.
	prices := testPrices()
	report := Report{
		CostEnabled: true,
		PriceSource: "test",
		Summary: Summary{
			Sessions:          1,
			InputTokens:       3000,
			CachedInputTokens: 2400,
			TotalTokens:       3000,
			CostUSD:           0.006,
			CacheHitRate:      0.8,
		},
		Sessions: []Session{
			{ID: "s1", Model: "test-model", Usage: Usage{InputTokens: 3000, CachedInputTokens: 2400, TotalTokens: 3000}, CostUSD: 0.006},
		},
	}
	ins := buildInsightsFull(report, InsightsOptions{
		Snapshots:    snapshots,
		HistoryStart: start,
		DailyCosts:   days,
		Now:          now,
		Prices:       prices,
		PriceSource:  "test",
		DataAge:      time.Minute,
		Budget:       100.0,
		CompareKind:  CompareToday,
	})
	if ins == nil {
		t.Fatal("expected insights")
	}
	if ins.Comparison == nil {
		t.Fatal("expected a window comparison")
	}
	if ins.Comparison.Kind != "today" || ins.Comparison.CurrentTokens != 3000 || ins.Comparison.PreviousTokens != 2000 {
		t.Errorf("unexpected comparison %+v", ins.Comparison)
	}
	// Cache hit-rate change: 0.5 -> 0.8 = +30 percentage points.
	if ins.CacheHitRateChangePP == nil || !nearlyEqual(*ins.CacheHitRateChangePP, 30.0) {
		t.Errorf("cache hit-rate change = %v, want +30pp", ins.CacheHitRateChangePP)
	}
	if ins.CacheHitRateChangeNote == "" {
		t.Error("cache hit-rate change must state both windows")
	}
	// Forecast extras wired through.
	if ins.Forecast == nil || ins.Forecast.Status != "ok" {
		t.Fatalf("expected an ok forecast, got %+v", ins.Forecast)
	}
	if ins.Forecast.TimeToBudgetStatus != "ok" {
		t.Errorf("expected ok time-to-budget, got %q", ins.Forecast.TimeToBudgetStatus)
	}
	// Cheaper-model alternative surfaced for the known test-model -> mini.
	if len(ins.CheaperModels) == 0 {
		t.Error("expected a cheaper-model alternative for test-model")
	} else if ins.CheaperModels[0].ToModel != "mini" {
		t.Errorf("expected alternative mini, got %q", ins.CheaperModels[0].ToModel)
	}
}

// TestBuildInsightsFullSimulation proves the optional whole-report what-if is
// attached only when a target model is requested and known.
func TestBuildInsightsFullSimulation(t *testing.T) {
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	prices := testPrices()
	usage := Usage{InputTokens: 1_000_000, CachedInputTokens: 500_000, OutputTokens: 100_000, TotalTokens: 1_100_000}
	report := Report{
		CostEnabled: true,
		PriceSource: "test",
		Summary:     Summary{InputTokens: usage.InputTokens, CachedInputTokens: usage.CachedInputTokens, TotalTokens: usage.TotalTokens, CostUSD: costFor(usage, prices.Models["test-model"])},
		Sessions:    []Session{{ID: "s1", Model: "test-model", Usage: usage, CostUSD: costFor(usage, prices.Models["test-model"])}},
	}
	// No target: no simulation.
	ins := buildInsightsFull(report, InsightsOptions{Now: now, Prices: prices, PriceSource: "test"})
	if ins.Simulation != nil {
		t.Errorf("no target model should mean no simulation, got %+v", ins.Simulation)
	}
	// Known target: simulation attached.
	ins = buildInsightsFull(report, InsightsOptions{Now: now, Prices: prices, PriceSource: "test", SimulateModel: "mini"})
	if ins.Simulation == nil || ins.Simulation.ToModel != "mini" {
		t.Errorf("expected a simulation to mini, got %+v", ins.Simulation)
	}
	// Unknown target: refused, no simulation.
	ins = buildInsightsFull(report, InsightsOptions{Now: now, Prices: prices, PriceSource: "test", SimulateModel: "nope"})
	if ins.Simulation != nil {
		t.Errorf("unknown target should be refused, got %+v", ins.Simulation)
	}
}

// TestCompareKindMapping proves the period/filter to comparison-kind mapping
// and the previous-window start used to bound windowed reads.
func TestCompareKindMapping(t *testing.T) {
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	for period, want := range map[string]CompareKind{"today": CompareToday, "week": CompareWeek, "month": CompareMonth} {
		kind, ok := CompareKindForPeriod(period)
		if !ok || kind != want {
			t.Errorf("period %q -> %q,%v want %q,true", period, kind, ok, want)
		}
	}
	for _, period := range []string{"", "custom", "all"} {
		if kind, ok := CompareKindForPeriod(period); ok {
			t.Errorf("period %q should have no comparison, got %q", period, kind)
		}
	}
	// Filter mapping.
	if kind, ok := CompareKindForFilter(timeFilter{kind: filterToday}, time.Time{}, now); !ok || kind != CompareToday {
		t.Errorf("filterToday -> %q,%v", kind, ok)
	}
	if kind, ok := CompareKindForFilter(timeFilter{kind: filterWeek}, time.Time{}, now); !ok || kind != CompareWeek {
		t.Errorf("filterWeek -> %q,%v", kind, ok)
	}
	// An absolute since on local midnight maps to today.
	midnight := time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC)
	if kind, ok := CompareKindForFilter(timeFilter{kind: filterAbsolute, abs: midnight}, midnight, now); !ok || kind != CompareToday {
		t.Errorf("absolute midnight -> %q,%v", kind, ok)
	}
	// PreviousWindowStart bounds the read to cover the previous window.
	if got := PreviousWindowStart(CompareWeek, now); !got.Equal(now.Add(-14 * 24 * time.Hour)) {
		t.Errorf("week previous start = %v, want now-14d", got)
	}
	if got := PreviousWindowStart("", now); !got.IsZero() {
		t.Errorf("empty kind should give zero previous start, got %v", got)
	}
}

// TestExtendForecastNilAndUnavailable proves extendForecast is a no-op for a
// nil or unavailable forecast.
func TestExtendForecastNilAndUnavailable(t *testing.T) {
	extendForecast(nil, nil, time.Now(), 100) // must not panic
	f := Forecast{Status: "unavailable", Reason: "too few days"}
	extendForecast(&f, nil, time.Now(), 100)
	if f.EstimatedTodayUSD != 0 || f.TimeToBudgetStatus != "" {
		t.Errorf("unavailable forecast must stay untouched, got %+v", f)
	}
}
