package main

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hierarchyFixture builds a dashboard with cost, history and a budget so the
// full Phase 4 hierarchy renders.
func hierarchyFixture(t *testing.T) *httptest.Server {
	t.Helper()
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	now := time.Now()
	writeListingFull(t, home, "root-a", "root-a", "", "Alpha", Usage{InputTokens: 2_000_000, OutputTokens: 200_000, TotalTokens: 2_200_000, CachedInputTokens: 1_000_000}, now.UnixMilli())
	for i := 0; i < 3; i++ {
		at := now.Add(-time.Duration(3-i) * time.Hour)
		total := int64((i + 1) * 1_000_000)
		if _, err := recordHistorySnapshot(historyPath, "", []Session{historyTestSession("root-a", Usage{InputTokens: total, TotalTokens: total})}, at); err != nil {
			t.Fatal(err)
		}
	}
	opts := cliOptions{vibeHome: home, history: true, historyPath: historyPath, statePath: filepath.Join(t.TempDir(), "s.json"), cost: true, budget: 100}
	srv := httptest.NewServer(mustHandler(t, opts))
	t.Cleanup(srv.Close)
	return srv
}

func TestPeriodNavLinks(t *testing.T) {
	srv := hierarchyFixture(t)
	_, _, body := fetchGet(t, srv.URL+"/")
	for _, want := range []string{"period-nav", ">Today<", ">Last 7 days<", ">This month<", ">All time<", `period=today`, `period=week`, `period=month`} {
		if !strings.Contains(body, want) {
			t.Errorf("period nav missing %q", want)
		}
	}
	// Default (all time) marks the All time link active.
	if !strings.Contains(body, `aria-current="page">All time<`) {
		t.Errorf("All time should be the active period by default")
	}
}

func TestActiveFilterChips(t *testing.T) {
	srv := hierarchyFixture(t)
	_, _, body := fetchGet(t, srv.URL+"/?period=today&group=model")
	if !strings.Contains(body, "active-filters") || !strings.Contains(body, "filter-chip") {
		t.Fatalf("active filter chips missing:\n%s", body)
	}
	// Each chip carries a removal link that drops only its own filter.
	if !strings.Contains(body, `href="/?group=model"`) {
		t.Errorf("Today chip should remove only the period filter")
	}
	if !strings.Contains(body, `href="/?period=today"`) {
		t.Errorf("group chip should remove only the group filter")
	}
}

func TestPrimarySecondaryMetrics(t *testing.T) {
	srv := hierarchyFixture(t)
	_, _, body := fetchGet(t, srv.URL+"/")
	if !strings.Contains(body, "cards primary") || !strings.Contains(body, "Estimated spend") {
		t.Errorf("primary metrics should lead with estimated spend when cost is enabled")
	}
	if !strings.Contains(body, "Cache hit rate") {
		t.Errorf("primary metrics should include cache hit rate")
	}
	if !strings.Contains(body, "secondary-details") || !strings.Contains(body, "More metrics") {
		t.Errorf("secondary metrics should be in a disclosure")
	}
}

func TestAdvancedOpensOnValidationError(t *testing.T) {
	srv := hierarchyFixture(t)
	code, _, body := fetchGet(t, srv.URL+"/?period=custom") // custom without since
	if code != 400 {
		t.Errorf("expected 400 for custom-without-since, got %d", code)
	}
	if !strings.Contains(body, `class="error" role="alert"`) {
		t.Errorf("error alert should show")
	}
	if !strings.Contains(body, "<form") {
		t.Errorf("form should still render on a validation error")
	}
	if !strings.Contains(body, `<details class="advanced" open>`) {
		t.Errorf("advanced panel should open on a validation error")
	}
}

func TestTrendMetricSwitch(t *testing.T) {
	srv := hierarchyFixture(t)
	// Default: tokens.
	_, _, body := fetchGet(t, srv.URL+"/")
	if !strings.Contains(body, "trend-metrics") || !strings.Contains(body, ">Tokens<") {
		t.Errorf("trend metric switch missing")
	}
	if !strings.Contains(body, "trend-table-details") {
		t.Errorf("trend data table disclosure missing")
	}
	// Cost metric.
	_, _, body = fetchGet(t, srv.URL+"/?trend=cost")
	if !strings.Contains(body, `aria-current="true">Estimated cost<`) {
		t.Errorf("cost metric should be active with ?trend=cost")
	}
	if !strings.Contains(body, "trend-value\">$") {
		t.Errorf("cost trend should render dollar values")
	}
}

func TestBreakdownDrillDown(t *testing.T) {
	srv := hierarchyFixture(t)
	_, _, body := fetchGet(t, srv.URL+"/")
	if !strings.Contains(body, "breakdowns") || !strings.Contains(body, "Leading projects") {
		t.Errorf("breakdowns section missing")
	}
	// Drill-down links filter by project or model.
	if !strings.Contains(body, "project=") && !strings.Contains(body, "model=") {
		t.Errorf("breakdown drill-down links missing")
	}
}

func TestMonthPeriod(t *testing.T) {
	srv := hierarchyFixture(t)
	_, _, body := fetchGet(t, srv.URL+"/?period=month")
	if !strings.Contains(body, "<strong>This month</strong>") {
		t.Errorf("month period should resolve and label the header:\n%s", body)
	}
}

// TestBudgetMeterRendered proves the dashboard budget uses a native, labelled
// meter with an exact text alternative, and that an overage keeps its text even
// though the visual fill is capped at the limit.
func TestBudgetMeterRendered(t *testing.T) {
	home := t.TempDir()
	historyPath := t.TempDir() + "/history.jsonl"
	now := time.Now()
	// Two snapshots so recorded deltas are available; delta cost is $0.10 at
	// the $1/M test prices.
	for i, total := range []int64{1_000_000, 1_100_000} {
		at := now.Add(-time.Duration(2-i) * time.Hour)
		if _, err := recordHistorySnapshot(historyPath, "", []Session{historyTestSession("root-a", Usage{InputTokens: total, TotalTokens: total})}, at); err != nil {
			t.Fatal(err)
		}
	}
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 1_100_000, TotalTokens: 1_100_000}, now.UnixMilli())

	// Within budget: meter shows spend of limit.
	within := httptest.NewServer(mustHandler(t, cliOptions{vibeHome: home, history: true, historyPath: historyPath, statePath: t.TempDir() + "/s.json", cost: true, budget: 0.5}))
	defer within.Close()
	_, _, body := fetchGet(t, within.URL+"/")
	if !strings.Contains(body, "<meter") {
		t.Errorf("within-budget page should render a native <meter>:\n%s", body)
	}
	if !strings.Contains(body, `max="0.50"`) {
		t.Errorf("meter should carry the limit as max:\n%s", body)
	}
	if !strings.Contains(body, "$0.10 of $0.50") {
		t.Errorf("meter should carry an exact text alternative:\n%s", body)
	}

	// Over budget: the fill is capped but the overage text remains.
	over := httptest.NewServer(mustHandler(t, cliOptions{vibeHome: home, history: true, historyPath: historyPath, statePath: t.TempDir() + "/s.json", cost: true, budget: 0.05}))
	defer over.Close()
	_, _, body = fetchGet(t, over.URL+"/")
	if !strings.Contains(body, "<meter") {
		t.Errorf("over-budget page should still render a meter:\n%s", body)
	}
	if !strings.Contains(body, "exceeds the $0.05 budget by $0.05") {
		t.Errorf("over-budget page must retain the exact overage text:\n%s", body)
	}
}

// TestAriaSortReflectsDirection proves sortable headers expose aria-sort so the
// sort direction is announced without relying on the visual arrow.
func TestAriaSortReflectsDirection(t *testing.T) {
	home := t.TempDir()
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 100, TotalTokens: 100}, time.Now().UnixMilli())
	srv := httptest.NewServer(mustHandler(t, cliOptions{vibeHome: home}))
	defer srv.Close()

	// Unsorted: sortable headers report aria-sort="none".
	_, _, body := fetchGet(t, srv.URL+"/")
	if !strings.Contains(body, `aria-sort="none"`) {
		t.Errorf("unsorted headers should expose aria-sort=none:\n%s", body)
	}

	// Sorted descending by total: that header reports aria-sort="descending".
	_, _, body = fetchGet(t, srv.URL+"/?sort=total&dir=desc")
	if !strings.Contains(body, `aria-sort="descending"`) {
		t.Errorf("descending sort should expose aria-sort=descending:\n%s", body)
	}
	_, _, body = fetchGet(t, srv.URL+"/?sort=total&dir=asc")
	if !strings.Contains(body, `aria-sort="ascending"`) {
		t.Errorf("ascending sort should expose aria-sort=ascending:\n%s", body)
	}
}
