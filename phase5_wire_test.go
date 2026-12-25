package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// phase5_wire_test.go proves the Phase 5 insights are wired end to end: the
// --simulate-model flag, the CLI comparison output, the human insights rendering,
// the dashboard insights panel, and the view formatting. Detailed known-answer
// correctness lives in phase5_compare_test.go; these tests prove integration.

// recordCum appends one cumulative snapshot for a single session at time at.
func recordCum(t *testing.T, path string, at time.Time, id string, input, cached int64) {
	t.Helper()
	if _, err := recordHistorySnapshot(path, "", []Session{cumSession(id, input, cached)}, at); err != nil {
		t.Fatal(err)
	}
}

// twoWindowHome builds a home + history whose recorded deltas fall in both the
// "yesterday same time" and "today so far" windows relative to fixedNow, plus a
// live session matching the latest cumulative counters. It returns the home,
// history path, state path, and prices path.
func twoWindowHome(t *testing.T, fixedNow time.Time) (home, historyPath, statePath, pricesPath string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	home = t.TempDir()
	historyPath = t.TempDir() + "/history.jsonl"
	statePath = t.TempDir() + "/state.json"
	pricesPath = t.TempDir() + "/prices.json"
	writeTestFile(t, pricesPath, `{"default":{"input":2,"output":6,"cached_input":0.5},"models":{"test-model":{"input":2,"output":6,"cached_input":0.5},"mini":{"input":1,"output":3,"cached_input":0.1}}}`)

	day := 24 * time.Hour
	midnight := time.Date(fixedNow.Year(), fixedNow.Month(), fixedNow.Day(), 0, 0, 0, 0, fixedNow.Location())
	yesterday := midnight.Add(-day)
	// Baseline at yesterday midnight, then deltas in yesterday's window.
	recordCum(t, historyPath, yesterday, "root-a", 1000, 500)
	recordCum(t, historyPath, yesterday.Add(6*time.Hour), "root-a", 2000, 1000)
	recordCum(t, historyPath, yesterday.Add(12*time.Hour), "root-a", 3000, 1500)
	// Idle tick at today midnight (zero delta), then deltas in today's window.
	recordCum(t, historyPath, midnight, "root-a", 3000, 1500)
	recordCum(t, historyPath, midnight.Add(6*time.Hour), "root-a", 5000, 3000)
	// Live session matches the state run() will append at fixedNow.
	writeListingFull(t, home, "root-a", "root-a", "", "Alpha", Usage{InputTokens: 6000, CachedInputTokens: 3600, TotalTokens: 6000}, fixedNow.UnixMilli())
	return home, historyPath, statePath, pricesPath
}

// TestSimulateModelFlagRequiresCost proves --simulate-model is rejected as a
// usage error (exit 2) without --cost.
func TestSimulateModelFlagRequiresCost(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var stdout, stderr bytes.Buffer
	if code := runMain([]string{"--vibe-home", t.TempDir(), "--simulate-model", "mini"}, &stdout, &stderr); code != 2 {
		t.Errorf("--simulate-model without --cost should exit 2, got %d (stderr: %s)", code, stderr.String())
	}
}

// TestSimulateModelEndToEnd proves --simulate-model implies insights and adds a
// whole-report what-if to both JSON and human output.
func TestSimulateModelEndToEnd(t *testing.T) {
	fixedNow := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	home, historyPath, statePath, pricesPath := twoWindowHome(t, fixedNow)
	clock := &fakeClock{now: fixedNow}
	base := []string{"--vibe-home", home, "--history", "--history-file", historyPath, "--state", statePath, "--cost", "--prices", pricesPath}

	// JSON carries the simulation object (indented, so key/value have a space).
	var stdout, stderr bytes.Buffer
	args := append(append([]string{}, base...), "--simulate-model", "mini", "--json")
	if err := runWithClock(t, args, clock, &stdout, &stderr); err != nil {
		t.Fatalf("simulate-model json error: %v (stderr: %s)", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, `"simulation"`) || !strings.Contains(out, `"to_model": "mini"`) {
		t.Errorf("JSON should carry a simulation to mini:\n%s", out)
	}

	// Human output prints the what-if line (and implies the insights section).
	stdout.Reset()
	stderr.Reset()
	args = append(append([]string{}, base...), "--simulate-model", "mini")
	if err := runWithClock(t, args, clock, &stdout, &stderr); err != nil {
		t.Fatalf("simulate-model human error: %v (stderr: %s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "What-if") || !strings.Contains(stdout.String(), "Insights:") {
		t.Errorf("human output should print a What-if line inside Insights:\n%s", stdout.String())
	}
}

// TestInsightsComparisonEndToEnd proves --insights with a period filter emits a
// window comparison of the matching kind in the JSON report.
func TestInsightsComparisonEndToEnd(t *testing.T) {
	fixedNow := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	home, historyPath, statePath, pricesPath := twoWindowHome(t, fixedNow)
	clock := &fakeClock{now: fixedNow}
	base := []string{"--vibe-home", home, "--history", "--history-file", historyPath, "--state", statePath, "--cost", "--prices", pricesPath, "--insights", "--json"}

	for _, tc := range []struct {
		flag string
		kind string
	}{
		{"--today", "today"},
		{"--week", "week"},
	} {
		var stdout, stderr bytes.Buffer
		args := append(append([]string{}, base...), tc.flag)
		if err := runWithClock(t, args, clock, &stdout, &stderr); err != nil {
			t.Fatalf("%s run error: %v (stderr: %s)", tc.flag, err, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, `"comparison"`) {
			t.Errorf("%s: JSON should carry a comparison:\n%s", tc.flag, out)
		}
		if !strings.Contains(out, `"kind": "`+tc.kind+`"`) {
			t.Errorf("%s: comparison kind should be %q:\n%s", tc.flag, tc.kind, out)
		}
	}
}

// TestPrintInsightsRendersNewFields proves the human insights section renders
// the comparison, cache hit-rate change, heavy sessions, cheaper models,
// forecast extras, and simulation when present.
func TestPrintInsightsRendersNewFields(t *testing.T) {
	pp := 30.0
	delta := 50.0
	ins := &Insights{
		CacheHitRate:           0.8,
		CacheHitRateOK:         true,
		CacheSavingsUSD:        0.9,
		CacheSavingsNote:       "estimate",
		CacheHitRateChangePP:   &pp,
		CacheHitRateChangeNote: "0.5 -> 0.8",
		Comparison: &WindowComparison{
			Kind: "today", CurrentLabel: "Today so far", CurrentCost: 0.006, CurrentTokens: 3000,
			PreviousLabel: "Yesterday, same time", PreviousCost: 0.004, PreviousTokens: 2000,
			CostDeltaPct: &delta, TokenDeltaPct: &delta,
		},
		HeavySessions: []HeavySession{{ID: "s1", CostUSD: 12, CostShare: 0.8, Reason: "dominant"}},
		CheaperModels: []CheaperModelSim{{FromModel: "big", ToModel: "small", CurrentCostUSD: 3.4, SimulatedCostUSD: 0.85, DifferenceUSD: 2.55, Assumptions: "same volumes"}},
		Simulation:    &CheaperModelSim{FromModel: "current mix", ToModel: "mini", CurrentCostUSD: 3.4, SimulatedCostUSD: 0.85, DifferenceUSD: 2.55, Assumptions: "all on mini"},
		Forecast: &Forecast{
			Status: "ok", ProjectedMonthUSD: 61, MonthToDateUSD: 20, AvgDailyUSD: 2, EligibleDays: 5, Method: "mean",
			EstimatedTodayUSD: 2.0, TimeToBudgetStatus: "ok", TimeToBudgetNote: "about 3 more days",
		},
	}
	var buf bytes.Buffer
	if err := printInsights(&buf, ins); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"Insights:", "Cache hit rate", "Estimated cache savings", "Cache hit-rate change",
		"Comparison (today)", "Today so far", "Yesterday, same time", "Cost change",
		"Heavy sessions", "Cheaper-model what-ifs", "big -> small", "What-if",
		"Forecast:", "Estimated spend today", "Time to budget",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("printInsights missing %q:\n%s", want, out)
		}
	}
}

// TestPrintInsightsSuppressedComparison proves a suppressed comparison states
// the reason instead of a percentage.
func TestPrintInsightsSuppressedComparison(t *testing.T) {
	ins := &Insights{
		Comparison: &WindowComparison{
			Kind: "today", CurrentLabel: "Today so far", PreviousLabel: "Yesterday, same time",
			SuppressedReason: "previous window cost is zero",
		},
	}
	var buf bytes.Buffer
	if err := printInsights(&buf, ins); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "suppressed") || !strings.Contains(buf.String(), "previous window cost is zero") {
		t.Errorf("suppressed comparison should state the reason:\n%s", buf.String())
	}
}

// TestBuildInsightsPanelFormatting proves the dashboard view formatting renders
// each block and returns nil when there is nothing to show.
func TestBuildInsightsPanelFormatting(t *testing.T) {
	if panel := buildInsightsPanel(nil, true); panel != nil {
		t.Errorf("nil insights should give a nil panel, got %+v", panel)
	}
	if panel := buildInsightsPanel(&Insights{}, true); panel != nil {
		t.Errorf("empty insights should give a nil panel, got %+v", panel)
	}
	delta := -4.0
	ins := &Insights{
		CacheHitRateOK: true, CacheHitRate: 0.8,
		Comparison: &WindowComparison{
			Kind: "today", CurrentLabel: "Today so far", CurrentCost: 0.0024, CurrentTokens: 3000,
			PreviousLabel: "Yesterday", PreviousCost: 0.0025, PreviousTokens: 2000,
			CostDeltaPct: &delta, TokenDeltaPct: &delta,
		},
		Forecast:      &Forecast{Status: "ok", ProjectedMonthUSD: 61, MonthToDateUSD: 20, AvgDailyUSD: 2, EligibleDays: 5, EstimatedTodayUSD: 2, TimeToBudgetNote: "3 days"},
		HeavySessions: []HeavySession{{ID: "s1", CostUSD: 12, CostShare: 0.8, Reason: "dominant"}},
		CheaperModels: []CheaperModelSim{{FromModel: "big", ToModel: "small", CurrentCostUSD: 3.4, SimulatedCostUSD: 0.85, DifferenceUSD: 2.55}},
	}
	panel := buildInsightsPanel(ins, true)
	if panel == nil || !panel.HasAny {
		t.Fatal("expected a non-empty panel")
	}
	if panel.Comparison == nil || panel.Comparison.DeltaClass != "down" {
		t.Errorf("negative delta should be class down, got %+v", panel.Comparison)
	}
	if !strings.Contains(panel.Comparison.CurrentValue, "$0.00") || !strings.Contains(panel.Comparison.CurrentValue, "tokens") {
		t.Errorf("comparison current value should show cost and tokens, got %q", panel.Comparison.CurrentValue)
	}
	if len(panel.ForecastRows) == 0 || len(panel.HeavySessions) != 1 || len(panel.CheaperModels) != 1 {
		t.Errorf("panel blocks missing: %+v", panel)
	}
	// Cost disabled: comparison shows tokens only.
	panelNoCost := buildInsightsPanel(ins, false)
	if strings.Contains(panelNoCost.Comparison.CurrentValue, "$") {
		t.Errorf("cost-disabled comparison should omit cost, got %q", panelNoCost.Comparison.CurrentValue)
	}
}

// TestDashboardInsightsPanel proves the dashboard renders the insights panel
// (comparison + forecast) when cost and history are enabled, and keeps the page
// free of JavaScript.
func TestDashboardInsightsPanel(t *testing.T) {
	fixedNow := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	home, historyPath, statePath, _ := twoWindowHome(t, fixedNow)
	// Extend history back several fully-observed days so the forecast has coverage.
	for i := 5; i >= 2; i-- {
		at := time.Date(2024, 6, 10-i, 12, 0, 0, 0, time.UTC)
		recordCum(t, historyPath, at, "root-a", int64(1000*(6-i)), int64(500*(6-i)))
	}
	prices := PriceTable{
		Default: Price{Input: 2, Output: 6, CachedInput: 0.5},
		Models:  map[string]Price{"test-model": {Input: 2, Output: 6, CachedInput: 0.5}, "mini": {Input: 1, Output: 3, CachedInput: 0.1}},
	}
	opts := cliOptions{
		vibeHome: home, history: true, historyPath: historyPath, statePath: statePath,
		cost: true, budget: 100, clock: func() time.Time { return fixedNow },
	}
	srv := dashboardTestServer(t, opts, prices)

	_, _, body := fetchGet(t, srv.URL+"/?period=today")
	for _, want := range []string{"insights-panel", "Insights", "Today so far", "Yesterday"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard insights panel missing %q", want)
		}
	}
	if strings.Contains(body, "<script") || strings.Contains(strings.ToLower(body), "javascript:") {
		t.Error("insights panel must not introduce JavaScript")
	}
}

// TestDashboardInsightsPanelAbsentWithoutCost proves the panel is not rendered
// when pricing is disabled.
func TestDashboardInsightsPanelAbsentWithoutCost(t *testing.T) {
	fixedNow := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	home, historyPath, statePath, _ := twoWindowHome(t, fixedNow)
	opts := cliOptions{
		vibeHome: home, history: true, historyPath: historyPath, statePath: statePath,
		cost: false, clock: func() time.Time { return fixedNow },
	}
	srv := dashboardTestServer(t, opts, PriceTable{})
	_, _, body := fetchGet(t, srv.URL+"/")
	if strings.Contains(body, "insights-panel") {
		t.Error("insights panel should not render without --cost")
	}
}

// TestBuildInsightsFullViaRun proves the CLI run path attaches insights to the
// report when --insights --cost are set (guarding the wiring in run()).
func TestBuildInsightsFullViaRun(t *testing.T) {
	fixedNow := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	home, historyPath, statePath, pricesPath := twoWindowHome(t, fixedNow)
	clock := &fakeClock{now: fixedNow}
	var stdout, stderr bytes.Buffer
	args := []string{"--vibe-home", home, "--history", "--history-file", historyPath, "--state", statePath, "--cost", "--prices", pricesPath, "--insights", "--today", "--json"}
	if err := runWithClock(t, args, clock, &stdout, &stderr); err != nil {
		t.Fatalf("run error: %v (stderr: %s)", err, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{`"insights"`, `"comparison"`, `"cache_hit_rate"`} {
		if !strings.Contains(out, want) {
			t.Errorf("JSON report missing %s:\n%s", want, out)
		}
	}
}
