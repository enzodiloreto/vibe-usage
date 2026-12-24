package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func historyTestSession(id string, usage Usage) Session {
	return Session{
		ID:               id,
		Title:            "Title for " + id,
		Model:            "test-model",
		WorkingDirectory: "/tmp/" + id,
		Usage:            usage,
		Source:           "listing-summary.json",
	}
}

func historyTestSnapshot(at time.Time, sessions ...Session) historySnapshot {
	return historySnapshot{Version: historyVersion, RecordedAt: at, Sessions: sessions}
}

func TestHistorySnapshotRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "history.jsonl")
	first := time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC)
	second := first.Add(time.Hour)
	sessions := []Session{historyTestSession("a", Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110})}
	if _, err := recordHistorySnapshot(path, "", sessions, first); err != nil {
		t.Fatal(err)
	}
	sessions[0].Usage = Usage{InputTokens: 160, OutputTokens: 16, TotalTokens: 176}
	result, err := recordHistorySnapshot(path, "", sessions, second)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.snapshots) != 2 || result.info.Snapshots != 2 || result.info.BaselineOnly {
		t.Fatalf("unexpected history result: %+v", result)
	}
	loaded, warnings, err := readHistorySnapshots(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 || len(loaded) != 2 {
		t.Fatalf("loaded=%d warnings=%v", len(loaded), warnings)
	}
	if loaded[0].Sessions[0].Usage.TotalTokens != 110 || loaded[1].Sessions[0].Usage.TotalTokens != 176 {
		t.Fatalf("unexpected snapshots: %+v", loaded)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lines := bytes.Count(data, []byte{'\n'}); lines != 2 {
		t.Fatalf("JSONL lines = %d, want 2", lines)
	}
}

func TestHistoryEventsHandleNewSessionsAndResets(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Hour)
	snapshots := []historySnapshot{
		historyTestSnapshot(t0, historyTestSession("a", Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110, CachedInputTokens: 50})),
		historyTestSnapshot(t1,
			historyTestSession("a", Usage{InputTokens: 150, OutputTokens: 15, TotalTokens: 165, CachedInputTokens: 80}),
			historyTestSession("b", Usage{InputTokens: 20, OutputTokens: 2, TotalTokens: 22}),
		),
		historyTestSnapshot(t2, historyTestSession("a", Usage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6, CachedInputTokens: 2})),
	}
	events, warnings := makeHistoryEvents(snapshots)
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3: %+v", len(events), events)
	}
	if events[0].session.Usage.TotalTokens != 55 || events[1].session.Usage.TotalTokens != 22 || events[2].session.Usage.TotalTokens != 6 {
		t.Fatalf("unexpected event deltas: %+v", events)
	}
	if !events[2].reset {
		t.Error("decreasing counters should be marked as a reset")
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "reset") {
		t.Errorf("reset warning missing: %v", warnings)
	}
}

func TestHistoryMigrationFromDeltaState(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	historyPath := filepath.Join(dir, "history.jsonl")
	baseline := time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC)
	current := []Session{historyTestSession("a", Usage{InputTokens: 160, OutputTokens: 16, TotalTokens: 176})}
	if err := saveDeltaState(statePath, []Session{historyTestSession("a", Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110})}, baseline); err != nil {
		t.Fatal(err)
	}
	result, err := recordHistorySnapshot(historyPath, statePath, current, baseline.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.snapshots) != 2 || !result.info.MigratedFromDelta {
		t.Fatalf("migration result = %+v", result)
	}
	if len(result.notices) != 1 || len(result.warnings) != 0 {
		t.Fatalf("migration should be informational: notices=%v warnings=%v", result.notices, result.warnings)
	}
	if !result.snapshots[0].MigratedFromDelta || result.snapshots[0].Sessions[0].Usage.TotalTokens != 110 {
		t.Fatalf("unexpected migrated baseline: %+v", result.snapshots[0])
	}
	events, _ := makeHistoryEvents(result.snapshots)
	if len(events) != 1 || events[0].session.Usage.TotalTokens != 66 {
		t.Fatalf("migration delta = %+v, want 66", events)
	}
}

func TestHistoryConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	const writers = 8
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			at := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
			_, err := recordHistorySnapshot(path, "", []Session{historyTestSession(fmt.Sprintf("s%d", i), Usage{TotalTokens: int64(i + 1)})}, at)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	snapshots, warnings, err := readHistorySnapshots(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != writers || len(warnings) != 0 {
		t.Fatalf("snapshots=%d warnings=%v, want %d clean records", len(snapshots), warnings, writers)
	}
}

func TestBuildHistoryReportByDayAndCost(t *testing.T) {
	loc := time.Local
	t0 := time.Date(2026, 12, 22, 22, 0, 0, 0, loc)
	t1 := time.Date(2026, 12, 22, 23, 0, 0, 0, loc)
	t2 := time.Date(2026, 12, 23, 1, 0, 0, 0, loc)
	first := historyTestSession("a", Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110, CachedInputTokens: 20})
	second := historyTestSession("a", Usage{InputTokens: 160, OutputTokens: 16, TotalTokens: 176, CachedInputTokens: 50})
	third := historyTestSession("a", Usage{InputTokens: 200, OutputTokens: 20, TotalTokens: 220, CachedInputTokens: 70})
	snapshots := []historySnapshot{historyTestSnapshot(t0, first), historyTestSnapshot(t1, second), historyTestSnapshot(t2, third)}
	prices := PriceTable{Default: Price{Input: 1, Output: 2, CachedInput: 0.5}, Models: map[string]Price{"test-model": {Input: 1, Output: 2, CachedInput: 0.5}}}
	report, err := buildHistoryReport("home", []Session{third}, snapshots, false, makeHistoryInfo("history", snapshots), nil, ReportOptions{GroupBy: "day", Cost: true, Prices: prices}, t2)
	if err != nil {
		t.Fatal(err)
	}
	if report.Summary.Sessions != 1 || report.Summary.TotalTokens != 110 {
		t.Fatalf("summary = %+v, want one session and 110 recorded tokens", report.Summary)
	}
	if len(report.Groups) != 2 {
		t.Fatalf("groups = %+v, want two days", report.Groups)
	}
	byDay := map[string]Group{}
	for _, group := range report.Groups {
		byDay[group.Key] = group
	}
	if byDay[t1.Local().Format("2006-01-02")].Usage.TotalTokens != 66 || byDay[t2.Local().Format("2006-01-02")].Usage.TotalTokens != 44 {
		t.Fatalf("unexpected day groups: %+v", byDay)
	}
	// The first interval has 60 input, 6 output, and 30 cached input;
	// the second has 40 input, 4 output, and 20 cached input.
	wantCost := (30*1 + 30*0.5 + 6*2 + 20*1 + 20*0.5 + 4*2) / 1e6
	if diff := report.Summary.CostUSD - wantCost; diff < -0.0000001 || diff > 0.0000001 {
		t.Fatalf("cost = %f, want %f", report.Summary.CostUSD, wantCost)
	}
	if report.History == nil || !report.History.EarlierUsageUnavailable {
		t.Error("history coverage should be explicit")
	}
}

func TestHistoryReportFiltersUseRecordedIntervals(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Hour)
	first := historyTestSession("a", Usage{InputTokens: 100, TotalTokens: 100})
	second := historyTestSession("a", Usage{InputTokens: 150, TotalTokens: 150})
	third := historyTestSession("a", Usage{InputTokens: 180, TotalTokens: 180})
	snapshots := []historySnapshot{historyTestSnapshot(t0, first), historyTestSnapshot(t1, second), historyTestSnapshot(t2, third)}
	for _, tc := range []struct {
		name  string
		since time.Time
		want  int64
	}{
		{name: "exact lower bound is exclusive", since: t1, want: 30},
		{name: "just before lower bound includes both", since: t1.Add(-time.Nanosecond), want: 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report, err := buildHistoryReport("home", []Session{third}, snapshots, false, makeHistoryInfo("history", snapshots), nil, ReportOptions{Since: tc.since}, t2)
			if err != nil {
				t.Fatal(err)
			}
			if report.Summary.TotalTokens != tc.want {
				t.Fatalf("period total = %d, want %d", report.Summary.TotalTokens, tc.want)
			}
		})
	}
}

func TestRunHistoryRecordsWatchSnapshots(t *testing.T) {
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15})
	opts := cliOptions{vibeHome: home, history: true, historyPath: historyPath, statePath: filepath.Join(t.TempDir(), "state.json"), json: true, interval: time.Second}
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), opts, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	var report Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.History == nil || report.History.Snapshots != 1 || report.Summary.TotalTokens != 15 {
		t.Fatalf("first history report = %+v", report)
	}
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 25, OutputTokens: 5, TotalTokens: 30})
	stdout.Reset()
	stderr.Reset()
	opts.delta = true
	if err := run(context.Background(), opts, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.TotalTokens != 15 || report.History == nil || report.History.Snapshots != 2 {
		t.Fatalf("second history report = %+v, stderr=%s", report, stderr.String())
	}
}

func TestHistoryFlags(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var stderr bytes.Buffer
	opts, err := parseFlags([]string{"--history-file", filepath.Join(t.TempDir(), "custom.jsonl")}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.history || !filepath.IsAbs(opts.historyPath) {
		t.Fatalf("history-file should imply history and an absolute path: %+v", opts)
	}
}

func TestWebHistoryTrend(t *testing.T) {
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100, TotalTokens: 100})
	if _, err := recordHistorySnapshot(historyPath, "", []Session{historyTestSession("root-a", Usage{InputTokens: 100, TotalTokens: 100})}, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 160, TotalTokens: 160})
	if _, err := recordHistorySnapshot(historyPath, "", []Session{historyTestSession("root-a", Usage{InputTokens: 160, TotalTokens: 160})}, time.Now()); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := newHandler(cliOptions{vibeHome: home, history: true, historyPath: historyPath, statePath: filepath.Join(t.TempDir(), "state.json")}, PriceTable{}, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	code, body := get(t, srv.URL+"/")
	if code != 200 || !strings.Contains(body, "History:") || !strings.Contains(body, "Recorded deltas") {
		t.Fatalf("history dashboard status=%d body=%s", code, body)
	}
	code, body = get(t, srv.URL+"/?group=day")
	if code != 200 {
		t.Fatalf("history dashboard status=%d body=%s", code, body)
	}
	if !strings.Contains(body, "Recorded deltas") || !strings.Contains(body, "earlier usage unavailable") {
		t.Errorf("history trend explanation missing:\n%s", body)
	}

	code, body = get(t, srv.URL+"/export?format=json&group=day")
	if code != 200 {
		t.Fatalf("history export status=%d body=%s", code, body)
	}
	var report Report
	if err := json.Unmarshal([]byte(body), &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.TotalTokens != 60 || report.History == nil || report.History.Snapshots != 2 {
		t.Fatalf("history export = %+v, want 60 recorded tokens from two snapshots", report)
	}
	after, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("read-only web requests modified the history file")
	}
}

func TestRunMainHistoryBudgetUsesRecordedDelta(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	statePath := filepath.Join(t.TempDir(), "state.json")
	pricesPath := filepath.Join(t.TempDir(), "prices.json")
	writeTestFile(t, pricesPath, `{"default":{"input":1,"output":1,"cached_input":1}}`)
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1_000_000, TotalTokens: 1_000_000})

	args := []string{"--vibe-home", home, "--history", "--history-file", historyPath, "--state", statePath, "--delta", "--cost", "--prices", pricesPath, "--budget", "100"}
	var stdout, stderr bytes.Buffer
	if code := runMain(args, &stdout, &stderr); code != 0 {
		t.Fatalf("baseline run exit=%d stderr=%s", code, stderr.String())
	}

	// The lifetime cost is now 1.10, but the recorded delta costs only
	// 0.10. A 0.50 budget therefore passes only when history is used.
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1_100_000, TotalTokens: 1_100_000})
	args[len(args)-1] = "0.5"
	stdout.Reset()
	stderr.Reset()
	if code := runMain(args, &stdout, &stderr); code != 0 {
		t.Fatalf("history delta budget exit=%d, want 0 (stderr=%s stdout=%s)", code, stderr.String(), stdout.String())
	}
	if !strings.Contains(stdout.String(), "Estimated cost: $0.10") {
		t.Errorf("budget report should show delta cost:\n%s", stdout.String())
	}
}
