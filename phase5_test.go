package main

import (
	"bytes"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestInsightsFlagEndToEnd proves --insights adds a structured insights object
// to the JSON report and a human section, and that it requires --cost.
func TestInsightsFlagEndToEnd(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	statePath := filepath.Join(t.TempDir(), "state.json")
	pricesPath := filepath.Join(t.TempDir(), "prices.json")
	writeTestFile(t, pricesPath, `{"default":{"input":2,"output":6,"cached_input":0.5}}`)

	// Build several days of recorded history so the forecast has coverage.
	base := time.Now().Add(-72 * time.Hour)
	for i := 0; i < 4; i++ {
		at := base.Add(time.Duration(i) * 24 * time.Hour)
		total := int64((i + 1) * 1_000_000)
		writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: total, CachedInputTokens: total / 2, TotalTokens: total}, at.UnixMilli())
		if _, err := recordHistorySnapshot(historyPath, "", []Session{historyTestSession("root-a", Usage{InputTokens: total, CachedInputTokens: total / 2, TotalTokens: total})}, at); err != nil {
			t.Fatal(err)
		}
	}

	// --insights requires --cost.
	var stdout, stderr bytes.Buffer
	if code := runMain([]string{"--vibe-home", home, "--insights"}, &stdout, &stderr); code != 2 {
		t.Errorf("--insights without --cost should exit 2, got %d", code)
	}

	// With --cost --insights --json, the report carries a structured insights object.
	stdout.Reset()
	stderr.Reset()
	code := runMain([]string{
		"--vibe-home", home, "--history", "--history-file", historyPath, "--state", statePath,
		"--cost", "--prices", pricesPath, "--insights", "--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("insights run exit = %d (stderr: %s)", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, `"insights"`) {
		t.Errorf("JSON report should contain an insights object:\n%s", out)
	}
	if !strings.Contains(out, `"cache_savings_usd"`) {
		t.Errorf("insights should include cache savings:\n%s", out)
	}

	// Human output includes the insights section.
	stdout.Reset()
	stderr.Reset()
	code = runMain([]string{
		"--vibe-home", home, "--history", "--history-file", historyPath, "--state", statePath,
		"--cost", "--prices", pricesPath, "--insights",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("human insights run exit = %d (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Insights:") {
		t.Errorf("human output should include an Insights section:\n%s", stdout.String())
	}
}

// nearlyEqual compares floats within a small tolerance for money assertions.
func nearlyEqual(a, b float64) bool {
	return math.Abs(a-b) < 1e-9
}

// TestCacheSavingsKnownAnswer is the spec's worked example: 1,000,000 input
// tokens including 600,000 cached plus 100,000 output at $2/M uncached input,
// $0.50/M cached input and $6/M output costs $1.70 and saves $0.90 versus
// uncached input.
func TestCacheSavingsKnownAnswer(t *testing.T) {
	p := Price{Input: 2.0, CachedInput: 0.50, Output: 6.0}
	usage := Usage{InputTokens: 1_000_000, CachedInputTokens: 600_000, OutputTokens: 100_000, TotalTokens: 1_100_000}

	cost := costFor(usage, p)
	if !nearlyEqual(cost, 1.70) {
		t.Errorf("cost = %f, want 1.70", cost)
	}
	savings := CacheSavingsUSD(usage.CachedInputTokens, p)
	if !nearlyEqual(savings, 0.90) {
		t.Errorf("cache savings = %f, want 0.90", savings)
	}
	// Sanity: cost with caching plus savings equals the all-uncached cost.
	allUncached := costFor(Usage{InputTokens: 1_000_000, OutputTokens: 100_000, TotalTokens: 1_100_000}, Price{Input: 2.0, CachedInput: 2.0, Output: 6.0})
	if !nearlyEqual(cost+savings, allUncached) {
		t.Errorf("cost+savings = %f, want all-uncached %f", cost+savings, allUncached)
	}
}

// TestCacheHitRateAndPercentPointChange proves hit rate is cached/input and
// that an 80% -> 70% drop is a decrease of 10 percentage points (not a
// relative percent).
func TestCacheHitRateAndPercentPointChange(t *testing.T) {
	rate, ok := CacheHitRate(600_000, 1_000_000)
	if !ok || !nearlyEqual(rate, 0.6) {
		t.Errorf("hit rate = %f (ok=%v), want 0.6", rate, ok)
	}
	if _, ok := CacheHitRate(0, 0); ok {
		t.Error("hit rate with no input should be not-ok (distinguish from measured zero)")
	}
	// 80% -> 70% is -10 percentage points.
	if got := PercentPointChange(0.80, 0.70); !nearlyEqual(got, -10.0) {
		t.Errorf("percent-point change = %f, want -10", got)
	}
	// A relative percent would be -12.5%; ensure we did not compute that.
	if nearlyEqual(PercentPointChange(0.80, 0.70), -12.5) {
		t.Error("percent-point change must not be a relative percent")
	}
}

// TestCacheSavingsNegativeDifference explains that a cached rate above the
// regular rate yields a negative saving rather than a realized discount.
func TestCacheSavingsNegativeDifference(t *testing.T) {
	p := Price{Input: 1.0, CachedInput: 1.5, Output: 3.0} // cached costs MORE
	savings := CacheSavingsUSD(1_000_000, p)
	if savings >= 0 {
		t.Errorf("cached rate above regular should give a negative saving, got %f", savings)
	}
	if !nearlyEqual(savings, -0.5) {
		t.Errorf("savings = %f, want -0.50", savings)
	}
}

// TestRankGroupsOrdersByCostWithShares proves ranking is by estimated cost with
// actual shares of the selected total and deterministic tie-breaking.
func TestRankGroupsOrdersByCostWithShares(t *testing.T) {
	groups := []Group{
		{Key: "cheap", CostUSD: 1.0, Usage: Usage{TotalTokens: 9000}},
		{Key: "dear", CostUSD: 5.0, Usage: Usage{TotalTokens: 1000}},
		{Key: "mid", CostUSD: 4.0, Usage: Usage{TotalTokens: 2000}},
	}
	ranked := RankGroups(groups, 10.0)
	if ranked[0].Key != "dear" || ranked[1].Key != "mid" || ranked[2].Key != "cheap" {
		t.Errorf("rank order = %s,%s,%s, want dear,mid,cheap", ranked[0].Key, ranked[1].Key, ranked[2].Key)
	}
	if !nearlyEqual(ranked[0].CostShare, 0.5) {
		t.Errorf("dear share = %f, want 0.5", ranked[0].CostShare)
	}
	// Zero total must not produce a divide-by-zero share.
	zero := RankGroups(groups, 0.0)
	if zero[0].CostShare != 0 {
		t.Errorf("zero total should give zero share, got %f", zero[0].CostShare)
	}
}

// TestForecastKnownAnswer proves the forecast method: mean of recent fully
// observed days, added to month-to-date for the remaining fraction of the
// month.
func TestForecastKnownAnswer(t *testing.T) {
	loc := time.UTC
	// Today is the 10th at noon; 5 fully-observed prior days each cost $2.
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, loc)
	var days []dailySpend
	for i := 5; i >= 1; i-- {
		days = append(days, dailySpend{day: time.Date(2024, 6, 10-i, 0, 0, 0, 0, loc), cost: 2.0})
	}
	monthToDate := 20.0 // measured spend so far this month
	f := BuildForecast(days, now, monthToDate, time.Minute)
	if f.Status != "ok" {
		t.Fatalf("forecast unavailable: %s", f.Reason)
	}
	if !nearlyEqual(f.AvgDailyUSD, 2.0) {
		t.Errorf("avg daily = %f, want 2.0", f.AvgDailyUSD)
	}
	// June has 30 days; today is the 10th at noon (0.5 elapsed).
	// Remaining = (30-10) whole days + 0.5 of today = 20.5 days at $2 = $41.
	// Projected = MTD $20 + $41 = $61.
	if !nearlyEqual(f.ProjectedMonthUSD, 61.0) {
		t.Errorf("projected month = %f, want 61.0", f.ProjectedMonthUSD)
	}
	if f.EligibleDays != 5 {
		t.Errorf("eligible days = %d, want 5", f.EligibleDays)
	}
}

// TestForecastInsufficientCoverage proves a forecast is unavailable (with a
// reason) rather than fabricated when there are too few observed days.
func TestForecastInsufficientCoverage(t *testing.T) {
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	days := []dailySpend{
		{day: time.Date(2024, 6, 9, 0, 0, 0, 0, time.UTC), cost: 5.0},
		{day: time.Date(2024, 6, 8, 0, 0, 0, 0, time.UTC), cost: 5.0},
	}
	f := BuildForecast(days, now, 10.0, 0)
	if f.Status != "unavailable" {
		t.Errorf("expected unavailable forecast, got %+v", f)
	}
	if f.Reason == "" {
		t.Error("unavailable forecast must state a reason")
	}
}

// TestForecastExcludesTodayAndIdleDays proves today (not fully observed) is
// excluded from the mean while observed idle (zero) days are included.
func TestForecastExcludesTodayAndIdleDays(t *testing.T) {
	loc := time.UTC
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, loc)
	days := []dailySpend{
		{day: time.Date(2024, 6, 10, 0, 0, 0, 0, loc), cost: 999.0}, // today: excluded
		{day: time.Date(2024, 6, 9, 0, 0, 0, 0, loc), cost: 4.0},
		{day: time.Date(2024, 6, 8, 0, 0, 0, 0, loc), cost: 0.0}, // observed idle day: included
		{day: time.Date(2024, 6, 7, 0, 0, 0, 0, loc), cost: 4.0},
	}
	f := BuildForecast(days, now, 8.0, 0)
	if f.Status != "ok" {
		t.Fatalf("forecast unavailable: %s", f.Reason)
	}
	// Eligible days are the 3 prior days (today excluded): (4+0+4)/3 = 2.667.
	if f.EligibleDays != 3 {
		t.Errorf("eligible days = %d, want 3 (today excluded)", f.EligibleDays)
	}
	want := (4.0 + 0.0 + 4.0) / 3.0
	if !nearlyEqual(f.AvgDailyUSD, want) {
		t.Errorf("avg daily = %f, want %f (idle day included)", f.AvgDailyUSD, want)
	}
}

// TestSimulateCheaperModel proves the what-if simulation uses the same volumes
// on known prices and refuses when a price is unknown.
func TestSimulateCheaperModel(t *testing.T) {
	prices := PriceTable{Models: map[string]Price{
		"big":   {Input: 4.0, CachedInput: 0.4, Output: 12.0},
		"small": {Input: 1.0, CachedInput: 0.1, Output: 3.0},
	}}
	usage := Usage{InputTokens: 1_000_000, CachedInputTokens: 500_000, OutputTokens: 100_000, TotalTokens: 1_100_000}
	sim, ok := SimulateCheaperModel("big", "small", usage, prices, "test")
	if !ok {
		t.Fatal("simulation should succeed with known prices")
	}
	if sim.DifferenceUSD <= 0 {
		t.Errorf("cheaper model should show a positive difference, got %f", sim.DifferenceUSD)
	}
	// big: (500k*4 + 500k*0.4 + 100k*12)/1e6 = (2M+0.2M+1.2M)/1e6 = 3.4
	// small: (500k*1 + 500k*0.1 + 100k*3)/1e6 = (0.5M+0.05M+0.3M)/1e6 = 0.85
	if !nearlyEqual(sim.CurrentCostUSD, 3.4) || !nearlyEqual(sim.SimulatedCostUSD, 0.85) {
		t.Errorf("costs = %f -> %f, want 3.4 -> 0.85", sim.CurrentCostUSD, sim.SimulatedCostUSD)
	}
	if sim.Assumptions == "" {
		t.Error("simulation must state its assumptions")
	}
	// Unknown model must refuse rather than speculate.
	if _, ok := SimulateCheaperModel("big", "unknown", usage, prices, "test"); ok {
		t.Error("simulation with an unknown model must be refused")
	}
}
