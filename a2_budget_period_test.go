package main

import (
	"strings"
	"testing"
	"time"
)

// fixedTestPrices returns a price table where every rate is 1000 USD per
// million tokens, so cost in dollars equals (input+output)/1000 exactly.
func fixedTestPrices() PriceTable {
	p := Price{Input: 1000, Output: 1000, CachedInput: 1000}
	return PriceTable{Default: p, Models: map[string]Price{"test-model": p}}
}

// budgetFixture builds the A2 regression fixture: a $50 budget where the last
// seven days total $30.79 and the month to date totals $49.60. Three snapshots
// reproduce the reviewed screenshot's figures exactly under the fixed price.
//
//	baseline  Dec 1 00:00  cumulative 0
//	snap      Dec 18 12:00 cumulative 18,810   (event ends at the 7d boundary)
//	snap      Dec 25 12:00 cumulative 49,600   (now)
//
// Month to date = 18,810 + 30,790 = 49,600 tokens = $49.60.
// Last 7 days (Dec 18 12:00, Dec 25 12:00] = 30,790 tokens = $30.79; the
// Dec 18 12:00 event ends exactly at the boundary and is excluded (intervals
// are (start, end]).
func budgetFixture(t *testing.T) (snapshots []historySnapshot, info HistoryInfo, now time.Time) {
	t.Helper()
	now = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	baseline := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	boundary := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	snapshots = []historySnapshot{
		historyTestSnapshot(baseline, historyTestSession("root-a", Usage{InputTokens: 0, TotalTokens: 0})),
		historyTestSnapshot(boundary, historyTestSession("root-a", Usage{InputTokens: 18810, TotalTokens: 18810})),
		historyTestSnapshot(now, historyTestSession("root-a", Usage{InputTokens: 49600, TotalTokens: 49600})),
	}
	info = makeHistoryInfo("fixture", snapshots)
	return snapshots, info, now
}

func buildBudgetFixtureReport(t *testing.T, budgetPeriod string) Report {
	t.Helper()
	snapshots, info, now := budgetFixture(t)
	live := []Session{historyTestSession("root-a", Usage{InputTokens: 49600, TotalTokens: 49600})}
	since := now.Add(-7 * 24 * time.Hour) // rolling last 7 days, like --week
	opts := ReportOptions{
		Since:           since,
		HistoryRequired: true,
		Cost:            true,
		Prices:          fixedTestPrices(),
		PriceSource:     "fixture",
		Budget:          50,
		BudgetPeriod:    budgetPeriod,
	}
	report, err := buildReportWithHistory("home", live, snapshots, true, false, info, nil, opts, now)
	if err != nil {
		t.Fatalf("buildReportWithHistory: %v", err)
	}
	return report
}

// TestBudgetPeriodReportFollowsReportWindow verifies the compatibility default:
// a $50 budget over a last-seven-days report shows $19.21 remaining, with no
// monthly countdown leaking in.
func TestBudgetPeriodReportFollowsReportWindow(t *testing.T) {
	report := buildBudgetFixtureReport(t, "report")
	// The chart/report total is the last-seven-days spend.
	if diff := report.Summary.CostUSD - 30.79; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("report total = $%.4f, want $30.79", report.Summary.CostUSD)
	}
	if report.Budget == nil {
		t.Fatal("budget status missing")
	}
	if report.Budget.Status != "ok" {
		t.Errorf("budget status = %q, want ok", report.Budget.Status)
	}
	if diff := report.Budget.Spent - 30.79; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("budget spent = $%.4f, want $30.79 (report window)", report.Budget.Spent)
	}
	if diff := report.Budget.Remaining - 19.21; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("budget remaining = $%.4f, want $19.21", report.Budget.Remaining)
	}
	if report.Budget.Period != "report" {
		t.Errorf("budget period = %q, want report", report.Budget.Period)
	}
}

// TestBudgetPeriodMonthSeparateFromChart verifies that --budget-period month
// keeps the $30.79 chart total but labels month-to-date spend $49.60 with
// $0.40 remaining, computed over the calendar month independently of the chart.
func TestBudgetPeriodMonthSeparateFromChart(t *testing.T) {
	report := buildBudgetFixtureReport(t, "month")
	// The visible report/chart total is unchanged: still the last 7 days.
	if diff := report.Summary.CostUSD - 30.79; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("report total = $%.4f, want $30.79 (chart must not change)", report.Summary.CostUSD)
	}
	if report.Budget == nil {
		t.Fatal("budget status missing")
	}
	if report.Budget.Period != "month" {
		t.Errorf("budget period = %q, want month", report.Budget.Period)
	}
	if diff := report.Budget.Spent - 49.60; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("budget spent = $%.4f, want $49.60 (month to date)", report.Budget.Spent)
	}
	if diff := report.Budget.Remaining - 0.40; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("budget remaining = $%.4f, want $0.40", report.Budget.Remaining)
	}
	if report.Budget.WindowStart == nil {
		t.Fatal("month budget should expose its window start")
	}
	wantStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if !report.Budget.WindowStart.Equal(wantStart) {
		t.Errorf("budget window start = %s, want %s", report.Budget.WindowStart, wantStart)
	}
	if report.Budget.Coverage != "full" {
		t.Errorf("budget coverage = %q, want full (history covers the month)", report.Budget.Coverage)
	}
}

// TestBudgetPeriodMonthPartialCoverage verifies a partial month shows observed
// spend with partial coverage, and that a lower bound above the limit is a real
// overage while a lower bound below it is not an unconditional "within budget".
func TestBudgetPeriodMonthPartialCoverage(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	// History only starts Dec 20, after the month start: partial coverage.
	snapshots := []historySnapshot{
		historyTestSnapshot(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), historyTestSession("root-a", Usage{InputTokens: 0, TotalTokens: 0})),
		historyTestSnapshot(now, historyTestSession("root-a", Usage{InputTokens: 30000, TotalTokens: 30000})),
	}
	info := makeHistoryInfo("fixture", snapshots)
	live := []Session{historyTestSession("root-a", Usage{InputTokens: 30000, TotalTokens: 30000})}
	opts := ReportOptions{
		Since:           now.Add(-7 * 24 * time.Hour),
		HistoryRequired: true,
		Cost:            true,
		Prices:          fixedTestPrices(),
		Budget:          50,
		BudgetPeriod:    "month",
	}
	report, err := buildReportWithHistory("home", live, snapshots, true, false, info, nil, opts, now)
	if err != nil {
		t.Fatal(err)
	}
	if report.Budget == nil {
		t.Fatal("budget missing")
	}
	if report.Budget.Coverage != "partial" {
		t.Errorf("coverage = %q, want partial (history starts after month start)", report.Budget.Coverage)
	}
	// Observed spend is a $30.00 lower bound below the $50 limit: not an
	// unconditional overage, and the partial coverage is surfaced.
	if report.Budget.Status == "over" {
		t.Errorf("lower bound $30.00 below $50 must not be an overage: %+v", report.Budget)
	}
	if report.Budget.Note == "" {
		t.Errorf("partial coverage should carry an explanatory note")
	}

	// Now a lower bound ABOVE the limit is a real overage.
	snapshots[1] = historyTestSnapshot(now, historyTestSession("root-a", Usage{InputTokens: 60000, TotalTokens: 60000}))
	live = []Session{historyTestSession("root-a", Usage{InputTokens: 60000, TotalTokens: 60000})}
	report, err = buildReportWithHistory("home", live, snapshots, true, false, info, nil, opts, now)
	if err != nil {
		t.Fatal(err)
	}
	if report.Budget.Status != "over" {
		t.Errorf("lower bound $60.00 above $50 is a real overage even with partial coverage: %+v", report.Budget)
	}
}

// TestBudgetPeriodCalendarBoundaries verifies the day/week/month window
// arithmetic, including the Monday week start and month start.
func TestBudgetPeriodCalendarBoundaries(t *testing.T) {
	// A Wednesday: 2026-12-23 is a Wednesday.
	now := time.Date(2026, 12, 23, 15, 30, 0, 0, time.UTC)

	start, end, reset, _ := budgetWindow("day", now)
	if !start.Equal(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("day start = %s, want local midnight", start)
	}
	if !end.Equal(now) {
		t.Errorf("day end = %s, want now", end)
	}
	if !reset.Equal(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("day reset = %s, want next midnight", reset)
	}

	start, _, reset, _ = budgetWindow("week", now)
	// Monday of that week is 2026-12-21.
	if !start.Equal(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("week start = %s, want Monday 2026-12-21", start)
	}
	if start.Weekday() != time.Monday {
		t.Errorf("week start weekday = %s, want Monday", start.Weekday())
	}
	if !reset.Equal(time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("week reset = %s, want next Monday 2026-12-28", reset)
	}

	start, _, reset, _ = budgetWindow("month", now)
	if !start.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("month start = %s, want 2026-12-01", start)
	}
	if !reset.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("month reset = %s, want 2027-01-01", reset)
	}

	// Week start on a Sunday belongs to the week that began the previous Monday.
	sunday := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC) // Sunday
	start, _, _, _ = budgetWindow("week", sunday)
	if !start.Equal(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("Sunday week start = %s, want Monday 2026-12-21", start)
	}
	// Week start on a Monday is that same midnight.
	monday := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	start, _, _, _ = budgetWindow("week", monday)
	if !start.Equal(monday) {
		t.Errorf("Monday week start = %s, want %s", start, monday)
	}
}

// TestBudgetPeriodFlagValidation verifies --budget-period accepts only the
// documented values and defaults to report.
func TestBudgetPeriodFlagValidation(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for _, valid := range []string{"report", "day", "week", "month"} {
		opts, err := parseFlags([]string{"--budget-period", valid, "--cost", "--budget", "1"}, &strings.Builder{})
		if err != nil {
			t.Errorf("--budget-period %s rejected: %v", valid, err)
		}
		if opts.budgetPeriod != valid {
			t.Errorf("budgetPeriod = %q, want %q", opts.budgetPeriod, valid)
		}
	}
	if _, err := parseFlags([]string{"--budget-period", "year"}, &strings.Builder{}); err == nil {
		t.Error("--budget-period year should be rejected")
	}
	// Default is report.
	opts, err := parseFlags([]string{"--cost", "--budget", "1"}, &strings.Builder{})
	if err != nil {
		t.Fatal(err)
	}
	if opts.budgetPeriod != "report" {
		t.Errorf("default budgetPeriod = %q, want report", opts.budgetPeriod)
	}
}
