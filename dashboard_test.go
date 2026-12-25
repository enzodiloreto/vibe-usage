package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func dashboardHistoryFixture(t *testing.T, usages ...Usage) (string, string, []time.Time) {
	t.Helper()
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	start := time.Now().Add(-time.Duration(len(usages)+1) * time.Hour)
	times := make([]time.Time, 0, len(usages))
	for i, usage := range usages {
		at := start.Add(time.Duration(i) * time.Hour)
		times = append(times, at)
		session := historyTestSession("root-a", usage)
		if _, err := recordHistorySnapshot(historyPath, "", []Session{session}, at); err != nil {
			t.Fatal(err)
		}
		writeListingFull(t, home, "root-a", "root-a", "", "Title for root-a", usage, at.UnixMilli())
	}
	return home, historyPath, times
}

func dashboardTestServer(t *testing.T, opts cliOptions, prices PriceTable) *httptest.Server {
	t.Helper()
	handler, err := newHandler(opts, prices, "test-prices")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func dashboardTestPrices() PriceTable {
	return PriceTable{
		Default: Price{Input: 1, Output: 1, CachedInput: 1},
		Models:  map[string]Price{"test-model": {Input: 1, Output: 1, CachedInput: 1}},
	}
}

func TestDashboardCustomSinceAndDelta(t *testing.T) {
	home, historyPath, times := dashboardHistoryFixture(t,
		Usage{InputTokens: 100, TotalTokens: 100},
		Usage{InputTokens: 160, TotalTokens: 160},
		Usage{InputTokens: 220, TotalTokens: 220},
	)
	opts := cliOptions{vibeHome: home, history: true, historyPath: historyPath, statePath: filepath.Join(t.TempDir(), "state.json")}
	srv := dashboardTestServer(t, opts, PriceTable{})
	before, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatal(err)
	}

	// An exact lower bound excludes the interval ending at that bound, just
	// like the CLI's (start, end] history intervals.
	query := url.Values{"format": {"json"}, "since": {times[1].Format(time.RFC3339Nano)}}
	code, body := get(t, srv.URL+"/export?"+query.Encode())
	if code != http.StatusOK {
		t.Fatalf("custom since export status=%d body=%s", code, body)
	}
	var report Report
	if err := json.Unmarshal([]byte(body), &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.TotalTokens != 60 || report.Scope.Since == nil || report.History == nil || !report.History.RecordedDeltas {
		t.Fatalf("custom since report = %+v, want 60 recorded tokens", report)
	}

	code, body = get(t, srv.URL+"/export?format=json&delta=1")
	if code != http.StatusOK {
		t.Fatalf("delta export status=%d body=%s", code, body)
	}
	if err := json.Unmarshal([]byte(body), &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.TotalTokens != 60 || report.Scope.DeltaSince == nil || !report.Scope.DeltaSince.Equal(times[1]) {
		t.Fatalf("delta report = %+v, want latest 60-token interval", report)
	}

	code, body = get(t, srv.URL+"/?delta=1")
	if code != http.StatusOK || !strings.Contains(body, `trend-value">60<`) || strings.Contains(body, `trend-value">120<`) {
		t.Errorf("delta trend should contain only the latest 60-token interval: status=%d body=%s", code, body)
	}

	code, body = get(t, srv.URL+"/?period=custom&since="+url.QueryEscape(times[1].Format(time.RFC3339Nano))+"&delta=1")
	if code != http.StatusOK {
		t.Fatalf("custom form status=%d body=%s", code, body)
	}
	for _, want := range []string{"Custom since", `name="since"`, `name="delta"`, "Latest recorded delta", "recorded since", "delta since", "/export?", "/session/root-a", "delta=1"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<script") {
		t.Error("dashboard must not contain JavaScript")
	}

	for _, tc := range []struct {
		path string
		want string
	}{
		{path: "/?since=garbage", want: "invalid --since"},
		{path: "/?period=today&since=72h", want: "use only one of period and since"},
		{path: "/?period=custom", want: "custom period requires a since value"},
	} {
		code, body = get(t, srv.URL+tc.path)
		if code != http.StatusBadRequest || !strings.Contains(body, tc.want) {
			t.Errorf("%s status=%d body=%s, want 400 containing %q", tc.path, code, body, tc.want)
		}
	}

	// Delta is meaningless without a history timeline and must not silently
	// turn into a lifetime report.
	plainSrv := dashboardTestServer(t, cliOptions{vibeHome: home}, PriceTable{})
	code, body = get(t, plainSrv.URL+"/?delta=1")
	if code != http.StatusBadRequest || !strings.Contains(body, "requires --history") {
		t.Errorf("delta without history status=%d body=%s", code, body)
	}

	after, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("dashboard requests modified history")
	}
}

func TestDashboardHistoricalSessionDetail(t *testing.T) {
	home, historyPath, times := dashboardHistoryFixture(t,
		Usage{InputTokens: 100, TotalTokens: 100},
		Usage{InputTokens: 160, TotalTokens: 160},
		Usage{InputTokens: 220, TotalTokens: 220},
	)
	srv := dashboardTestServer(t, cliOptions{vibeHome: home, history: true, historyPath: historyPath}, PriceTable{})

	code, body := get(t, srv.URL+"/session/root-a?delta=1")
	if code != http.StatusOK {
		t.Fatalf("historical detail status=%d body=%s", code, body)
	}
	for _, want := range []string{"Recorded total tokens", "Recorded usage by day", "Recorded history", "Interval end", ">60<"} {
		if !strings.Contains(body, want) {
			t.Errorf("historical detail missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Token counters are cumulative over the session's lifetime.") {
		t.Error("historical detail should not present lifetime counters as its footer")
	}
	if strings.Contains(body, "<script") {
		t.Error("historical detail must not contain JavaScript")
	}

	// Unique prefixes retain the existing detail-page behavior.
	code, body = get(t, srv.URL+"/session/root?delta=1")
	if code != http.StatusOK || !strings.Contains(body, "Recorded usage by day") || !strings.Contains(body, ">60<") {
		t.Errorf("prefix historical detail status=%d body=%s", code, body)
	}

	// The same session without a historical view keeps the original live page.
	code, body = get(t, srv.URL+"/session/root-a")
	if code != http.StatusOK || !strings.Contains(body, "Token counters are cumulative over the session's lifetime.") || strings.Contains(body, "Recorded usage by day") {
		t.Errorf("plain detail changed behavior: status=%d body=%s", code, body)
	}

	// A custom period also opens the historical detail view.
	code, body = get(t, srv.URL+"/session/root-a?since="+url.QueryEscape(times[1].Format(time.RFC3339Nano)))
	if code != http.StatusOK || !strings.Contains(body, "Recorded usage by day") {
		t.Errorf("custom-period detail status=%d body=%s", code, body)
	}

	// Baseline-only history remains an explicitly labeled live fallback.
	baselineHome, baselinePath, _ := dashboardHistoryFixture(t, Usage{InputTokens: 100, TotalTokens: 100})
	baselineSrv := dashboardTestServer(t, cliOptions{vibeHome: baselineHome, history: true, historyPath: baselinePath}, PriceTable{})
	code, body = get(t, baselineSrv.URL+"/session/root-a?delta=1")
	if code != http.StatusOK || !strings.Contains(body, "Live fallback") || !strings.Contains(body, "Token counters are cumulative over the session's lifetime.") {
		t.Errorf("baseline fallback status=%d body=%s", code, body)
	}
}

func TestDashboardBudgetAndRecorderBanners(t *testing.T) {
	home, historyPath, _ := dashboardHistoryFixture(t,
		Usage{InputTokens: 1_000_000, TotalTokens: 1_000_000},
		Usage{InputTokens: 1_100_000, TotalTokens: 1_100_000},
	)
	prices := dashboardTestPrices()
	withinSrv := dashboardTestServer(t, cliOptions{vibeHome: home, history: true, historyPath: historyPath, cost: true, budget: 0.5}, prices)
	code, body := get(t, withinSrv.URL+"/")
	if code != http.StatusOK {
		t.Fatalf("within-budget status=%d body=%s", code, body)
	}
	for _, want := range []string{"Within budget", "recorded usage in the selected period", "$0.10 of the $0.50 budget; $0.40 remaining", "Recorder: external", "2 snapshots", "last snapshot", "read-only"} {
		if !strings.Contains(body, want) {
			t.Errorf("within-budget dashboard missing %q:\n%s", want, body)
		}
	}

	overSrv := dashboardTestServer(t, cliOptions{vibeHome: home, history: true, historyPath: historyPath, cost: true, budget: 0.05}, prices)
	code, body = get(t, overSrv.URL+"/")
	if code != http.StatusOK || !strings.Contains(body, "Over budget") || !strings.Contains(body, "exceeds the $0.05 budget by $0.05") || !strings.Contains(body, `role="alert"`) {
		t.Errorf("over-budget dashboard status=%d body=%s", code, body)
	}

	disabledSrv := dashboardTestServer(t, cliOptions{vibeHome: home}, PriceTable{})
	_, body = get(t, disabledSrv.URL+"/")
	if !strings.Contains(body, "History disabled") || strings.Contains(body, `name="delta"`) {
		t.Errorf("disabled history banner/control is wrong:\n%s", body)
	}

	emptySrv := dashboardTestServer(t, cliOptions{vibeHome: home, history: true, historyPath: filepath.Join(t.TempDir(), "empty.jsonl")}, PriceTable{})
	_, body = get(t, emptySrv.URL+"/")
	if !strings.Contains(body, "no snapshots") || !strings.Contains(body, "--history --watch") {
		t.Errorf("empty recorder status missing:\n%s", body)
	}
}
