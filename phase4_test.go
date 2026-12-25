package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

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
