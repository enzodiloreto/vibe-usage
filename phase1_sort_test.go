package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// phase1_sort_test.go exhaustively verifies cost-based sorting across the
// historical, grouped, paginated, and export report paths (the live single
// report path is covered by TestCostSortOrder), and that an explicit coverage
// gap is reported when a requested period predates the recorded history.

// modelSession builds a session on a specific model with all-input usage.
func modelSession(id, model string, input int64) Session {
	return Session{
		ID:               id,
		Model:            model,
		Title:            "Title " + id,
		WorkingDirectory: "/tmp/" + id,
		Usage:            Usage{InputTokens: input, TotalTokens: input},
		Source:           "test",
	}
}

// sortFixturePrices returns a price table where token order and cost order
// diverge: "dear" costs 100x "cheap" per token.
func sortFixturePrices() PriceTable {
	return PriceTable{
		Default: Price{Input: 1, Output: 1, CachedInput: 1},
		Models: map[string]Price{
			"cheap": {Input: 1, Output: 1, CachedInput: 1},
			"dear":  {Input: 100, Output: 100, CachedInput: 100},
		},
	}
}

// sortFixtureSessions returns five sessions whose cost order (c,d,a,b,e)
// differs from their token order (a,b,c,d,e).
func sortFixtureSessions() []Session {
	return []Session{
		modelSession("a", "cheap", 9000), // cost 0.009
		modelSession("b", "cheap", 5000), // cost 0.005
		modelSession("c", "dear", 1000),  // cost 0.1
		modelSession("d", "dear", 500),   // cost 0.05
		modelSession("e", "cheap", 100),  // cost 0.0001
	}
}

func sessionIDs(sessions []Session) []string {
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	return ids
}

func equalIDs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestHistoricalCostSort proves a recorded-delta (historical) report sorts
// sessions by computed cost, which can differ from token order.
func TestHistoricalCostSort(t *testing.T) {
	prices := sortFixturePrices()
	t0 := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(24 * time.Hour)
	snapshots := []historySnapshot{
		historyTestSnapshot(t0,
			modelSession("a", "cheap", 0), modelSession("c", "dear", 0)),
		historyTestSnapshot(t1,
			modelSession("a", "cheap", 9000), modelSession("c", "dear", 1000)),
	}
	now := t1.Add(time.Hour)
	// Token order would be a(9000) > c(1000); cost order is c(0.1) > a(0.009).
	report, err := buildHistoryReport("home", nil, snapshots, false, HistoryInfo{}, nil,
		ReportOptions{Cost: true, Prices: prices, Sort: "cost", Desc: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := sessionIDs(report.Sessions); !equalIDs(got, "c", "a") {
		t.Errorf("historical cost desc order = %v, want [c a]", got)
	}
	asc, err := buildHistoryReport("home", nil, snapshots, false, HistoryInfo{}, nil,
		ReportOptions{Cost: true, Prices: prices, Sort: "cost", Desc: false}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := sessionIDs(asc.Sessions); !equalIDs(got, "a", "c") {
		t.Errorf("historical cost asc order = %v, want [a c]", got)
	}
}

// TestGroupedCostSort proves grouped reports (live and historical) sort groups
// by computed cost.
func TestGroupedCostSort(t *testing.T) {
	prices := sortFixturePrices()
	now := time.Date(2024, 6, 2, 12, 0, 0, 0, time.UTC)

	// Live grouped report: groups are models; "dear" group cost exceeds "cheap".
	live, err := buildReport("home", sortFixtureSessions(), nil,
		ReportOptions{Cost: true, Prices: prices, GroupBy: "model", Sort: "cost", Desc: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(live.Groups) != 2 {
		t.Fatalf("live groups = %d, want 2", len(live.Groups))
	}
	// dear: c(0.1)+d(0.05)=0.15; cheap: a(0.009)+b(0.005)+e(0.0001)=0.0141.
	if live.Groups[0].Key != "dear" || live.Groups[1].Key != "cheap" {
		t.Errorf("live group cost desc order = %s,%s, want dear,cheap", live.Groups[0].Key, live.Groups[1].Key)
	}

	// Historical grouped report over the same model split.
	t0 := now.Add(-24 * time.Hour)
	snapshots := []historySnapshot{
		historyTestSnapshot(t0,
			modelSession("a", "cheap", 0), modelSession("c", "dear", 0)),
		historyTestSnapshot(now,
			modelSession("a", "cheap", 9000), modelSession("c", "dear", 1000)),
	}
	hist, err := buildHistoryReport("home", nil, snapshots, false, HistoryInfo{}, nil,
		ReportOptions{Cost: true, Prices: prices, GroupBy: "model", Sort: "cost", Desc: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist.Groups) != 2 || hist.Groups[0].Key != "dear" || hist.Groups[1].Key != "cheap" {
		t.Errorf("historical group cost desc order = %+v, want dear,cheap", hist.Groups)
	}
}

// TestPaginatedCostSort proves the dashboard paginates an already cost-sorted
// report, so each page preserves the cost order.
func TestPaginatedCostSort(t *testing.T) {
	prices := sortFixturePrices()
	now := time.Date(2024, 6, 2, 12, 0, 0, 0, time.UTC)
	report, err := buildReport("home", sortFixtureSessions(), nil,
		ReportOptions{Cost: true, Prices: prices, Sort: "cost", Desc: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	// Cost order: c,d,a,b,e. Page size 2 -> pages [c,d] [a,b] [e].
	wantPages := [][]string{{"c", "d"}, {"a", "b"}, {"e"}}
	for page, want := range wantPages {
		spec := requestSpec{
			pageSize: 2,
			page:     page + 1,
			rawQuery: "sort=cost&dir=desc&top=2",
			options:  ReportOptions{Sort: "cost", Desc: true},
		}
		data := buildIndexData(report, spec, now)
		var got []string
		for _, row := range data.Sessions {
			got = append(got, row.ID)
		}
		if !equalIDs(got, want...) {
			t.Errorf("page %d cost order = %v, want %v", page+1, got, want)
		}
		if data.Pager == nil || data.Pager.Pages != 3 {
			t.Errorf("page %d pager = %+v, want 3 pages", page+1, data.Pager)
		}
	}
}

// TestExportCostSort proves CSV and JSON exports preserve the cost-sorted order.
func TestExportCostSort(t *testing.T) {
	prices := sortFixturePrices()
	now := time.Date(2024, 6, 2, 12, 0, 0, 0, time.UTC)
	report, err := buildReport("home", sortFixtureSessions(), nil,
		ReportOptions{Cost: true, Prices: prices, Sort: "cost", Desc: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"c", "d", "a", "b", "e"}

	// CSV: the session_id column follows the report order.
	var csvBuf bytes.Buffer
	if err := printCSV(&csvBuf, report); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(csvBuf.String()), "\n")
	if len(lines) != 1+len(want) { // header + rows
		t.Fatalf("CSV lines = %d, want %d", len(lines), 1+len(want))
	}
	for i, id := range want {
		fields := strings.Split(lines[i+1], ",")
		if fields[0] != id {
			t.Errorf("CSV row %d session_id = %q, want %q", i+1, fields[0], id)
		}
	}

	// JSON: the sessions array follows the report order.
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Report
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := sessionIDs(decoded.Sessions); !equalIDs(got, want...) {
		t.Errorf("JSON session order = %v, want %v", got, want)
	}
}

// TestCoverageGapNotice proves an explicit coverage gap is reported when the
// requested period starts before the recorded history, and omitted otherwise.
func TestCoverageGapNotice(t *testing.T) {
	prices := sortFixturePrices()
	historyStart := time.Date(2024, 6, 5, 0, 0, 0, 0, time.UTC)
	t0 := historyStart
	t1 := historyStart.Add(24 * time.Hour)
	snapshots := []historySnapshot{
		historyTestSnapshot(t0, modelSession("a", "cheap", 1000)),
		historyTestSnapshot(t1, modelSession("a", "cheap", 2000)),
	}
	info := HistoryInfo{StartedAt: &historyStart}
	now := t1.Add(time.Hour)

	// Period starts before history began -> explicit gap notice.
	earlySince := historyStart.Add(-72 * time.Hour)
	report, err := buildHistoryReport("home", nil, snapshots, false, info, nil,
		ReportOptions{Since: earlySince, Cost: true, Prices: prices}, now)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range report.Notices {
		if strings.Contains(n, "coverage gap") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected an explicit coverage-gap notice, got %v", report.Notices)
	}

	// Period starts after history began -> no gap notice.
	lateSince := historyStart.Add(12 * time.Hour)
	report2, err := buildHistoryReport("home", nil, snapshots, false, info, nil,
		ReportOptions{Since: lateSince, Cost: true, Prices: prices}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range report2.Notices {
		if strings.Contains(n, "coverage gap") {
			t.Errorf("unexpected coverage-gap notice when period is covered: %v", report2.Notices)
		}
	}
}
