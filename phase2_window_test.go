package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// phase2_window_test.go proves the dashboard's windowed history read is
// correct: it returns the same period report as a full read, falls back to a
// full read when a window is too narrow to form a delta, recovers from a
// missing sidecar index, computes sensible read bounds, and stays safe under
// concurrent readers and writers.

// windowFixture builds a history file with one session recorded once per day
// for several days, returning the path and the per-day cumulative inputs.
func windowFixture(t *testing.T, days int, start time.Time) (path string, inputs []int64) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "history.jsonl")
	var cumulative int64
	for i := 0; i < days; i++ {
		at := start.Add(time.Duration(i) * 24 * time.Hour)
		cumulative += 1000 // 1000 input tokens per day
		inputs = append(inputs, cumulative)
		recordCum(t, path, at, "s1", cumulative, cumulative/2)
	}
	return path, inputs
}

// windowHome returns a Vibe home containing one live session so loadSessions
// succeeds, plus a webServer reading the given history file.
func windowHome(t *testing.T, historyPath string) (*webServer, string) {
	t.Helper()
	home := t.TempDir()
	writeListing(t, home, "s1", "s1", "", Usage{InputTokens: 1000, TotalTokens: 1000, CachedInputTokens: 500})
	ws := &webServer{opts: cliOptions{vibeHome: home, history: true, historyPath: historyPath}}
	return ws, home
}

// TestWindowedReadMatchesFullRead proves a period-filtered report built from a
// windowed read is identical to one built from a full read, while the headline
// metadata still reflects the full archive.
func TestWindowedReadMatchesFullRead(t *testing.T) {
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	path, _ := windowFixture(t, 10, start) // 10 daily records, Jun 1..Jun 10
	ws, home := windowHome(t, path)
	prices := testPrices()
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	// A period covering the last 3 days (Jun 7 12:00 .. now).
	since := now.Add(-3 * 24 * time.Hour)

	_, fullSnapshots, fullInfo, _, err := ws.loadSessionsForReport(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	_, winSnapshots, winInfo, _, err := ws.loadSessionsForReport(since)
	if err != nil {
		t.Fatal(err)
	}

	// The windowed read must actually read less data than the full read.
	if len(winSnapshots) >= len(fullSnapshots) {
		t.Errorf("windowed read returned %d snapshots, full read %d; expected fewer", len(winSnapshots), len(fullSnapshots))
	}
	// But the headline metadata must reflect the full archive in both cases.
	if winInfo.Snapshots != fullInfo.Snapshots {
		t.Errorf("windowed info.Snapshots = %d, full = %d; headline must match full archive", winInfo.Snapshots, fullInfo.Snapshots)
	}
	if winInfo.StartedAt == nil || fullInfo.StartedAt == nil || !winInfo.StartedAt.Equal(*fullInfo.StartedAt) {
		t.Errorf("windowed StartedAt = %v, full = %v; must match", winInfo.StartedAt, fullInfo.StartedAt)
	}

	// Build the same period report from each and compare the totals.
	opts := ReportOptions{Since: since, GroupBy: "day", Cost: true, Prices: prices, PriceSource: "test"}
	fullReport, err := buildReportWithHistory(home, nil, fullSnapshots, true, false, fullInfo, nil, opts, now)
	if err != nil {
		t.Fatal(err)
	}
	winReport, err := buildReportWithHistory(home, nil, winSnapshots, true, false, winInfo, nil, opts, now)
	if err != nil {
		t.Fatal(err)
	}
	if fullReport.Summary.TotalTokens != winReport.Summary.TotalTokens {
		t.Errorf("total tokens: full=%d windowed=%d", fullReport.Summary.TotalTokens, winReport.Summary.TotalTokens)
	}
	if !nearlyEqual(fullReport.Summary.CostUSD, winReport.Summary.CostUSD) {
		t.Errorf("cost: full=%f windowed=%f", fullReport.Summary.CostUSD, winReport.Summary.CostUSD)
	}
	if len(fullReport.Sessions) != len(winReport.Sessions) {
		t.Errorf("session rows: full=%d windowed=%d", len(fullReport.Sessions), len(winReport.Sessions))
	}
}

// TestWindowedReadFallsBackWhenTooNarrow proves that when the archive holds
// two or more records but the requested window contains fewer than two, the
// read falls back to the full archive so the report layer's usability decision
// is unchanged.
func TestWindowedReadFallsBackWhenTooNarrow(t *testing.T) {
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	path, _ := windowFixture(t, 3, start) // records Jun 1,2,3
	ws, _ := windowHome(t, path)

	// A readSince after every record yields only a baseline from a windowed
	// read; the fallback must kick in and return the full archive.
	afterAll := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	_, snapshots, info, _, err := ws.loadSessionsForReport(afterAll)
	if err != nil {
		t.Fatal(err)
	}
	if info.Snapshots != 3 {
		t.Fatalf("info.Snapshots = %d, want 3", info.Snapshots)
	}
	if len(snapshots) != 3 {
		t.Errorf("expected fallback to full read (3 snapshots), got %d", len(snapshots))
	}
}

// TestMissingIndexRecovery proves a missing sidecar index is rebuilt from the
// source records and the read still succeeds with correct metadata.
func TestMissingIndexRecovery(t *testing.T) {
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	path, _ := windowFixture(t, 4, start)
	idxPath := historyIndexPath(path)
	// Ensure an index exists, then remove it to simulate a lost cache.
	if _, err := readHistoryMeta(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(idxPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(idxPath); !os.IsNotExist(err) {
		t.Fatalf("index should be gone, stat err = %v", err)
	}

	ws, _ := windowHome(t, path)
	_, snapshots, info, _, err := ws.loadSessionsForReport(time.Time{})
	if err != nil {
		t.Fatalf("read with missing index failed: %v", err)
	}
	if info.Snapshots != 4 || len(snapshots) != 4 {
		t.Errorf("after index rebuild: info.Snapshots=%d len=%d, want 4/4", info.Snapshots, len(snapshots))
	}
	// The rebuilt index is persisted for subsequent O(1) reads.
	if _, err := os.Stat(idxPath); err != nil {
		t.Errorf("index should be rebuilt and saved: %v", err)
	}
}

// TestReadSinceForIndex proves the read-bound computation: full read for delta
// and all-time, and the earliest of the report/comparison/forecast windows
// otherwise.
func TestReadSinceForIndex(t *testing.T) {
	now := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
	ws := &webServer{opts: cliOptions{cost: true}}

	// Delta view: full read.
	deltaSpec := &requestSpec{filters: filterValues{Delta: true}}
	if got := ws.readSinceForIndex(deltaSpec, now); !got.IsZero() {
		t.Errorf("delta view should force a full read, got %v", got)
	}
	// All-time (no since): full read.
	allTime := &requestSpec{filters: filterValues{Period: ""}}
	if got := ws.readSinceForIndex(allTime, now); !got.IsZero() {
		t.Errorf("all-time should force a full read, got %v", got)
	}

	// period=today with cost: earliest of today-midnight, yesterday-midnight
	// (comparison previous window), and month start -> month start.
	monthStart := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	todayMidnight := time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC)
	todaySpec := &requestSpec{
		filters: filterValues{Period: "today"},
		options: ReportOptions{Since: todayMidnight},
	}
	if got := ws.readSinceForIndex(todaySpec, now); !got.Equal(monthStart) {
		t.Errorf("period=today with cost: readSince = %v, want month start %v", got, monthStart)
	}

	// period=today without cost: no forecast bound, so the comparison previous
	// window (yesterday midnight) is earliest.
	wsNoCost := &webServer{opts: cliOptions{cost: false}}
	yesterdayMidnight := todayMidnight.Add(-24 * time.Hour)
	if got := wsNoCost.readSinceForIndex(todaySpec, now); !got.Equal(yesterdayMidnight) {
		t.Errorf("period=today without cost: readSince = %v, want yesterday midnight %v", got, yesterdayMidnight)
	}

	// period=week: comparison previous window is now-14d, earlier than now-7d.
	weekSince := now.Add(-7 * 24 * time.Hour)
	weekSpec := &requestSpec{
		filters: filterValues{Period: "week"},
		options: ReportOptions{Since: weekSince},
	}
	wantWeek := now.Add(-14 * 24 * time.Hour)
	if monthStart.Before(wantWeek) {
		wantWeek = monthStart
	}
	if got := ws.readSinceForIndex(weekSpec, now); !got.Equal(wantWeek) {
		t.Errorf("period=week: readSince = %v, want %v", got, wantWeek)
	}
}

// TestConcurrentReadWrite proves a dashboard read concurrent with a recorder
// append is safe: reads always see complete records and never error. Run with
// -race to detect data races.
func TestConcurrentReadWrite(t *testing.T) {
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	path, _ := windowFixture(t, 3, start)
	ws, _ := windowHome(t, path)

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	stop := make(chan struct{})

	// Writer: append records at increasing times.
	wg.Add(1)
	go func() {
		defer wg.Done()
		base := start.Add(3 * 24 * time.Hour)
		var cumulative int64 = 3000
		for i := 0; i < 20; i++ {
			select {
			case <-stop:
				return
			default:
			}
			cumulative += 100
			at := base.Add(time.Duration(i) * time.Hour)
			if _, err := appendHistoryRecord(path, "", []Session{cumSession("s1", cumulative, cumulative/2)}, at); err != nil {
				errs <- err
				return
			}
		}
	}()

	// Readers: repeatedly load through the windowed path. The headline metadata
	// and the data read are separate operations, so a concurrent append can
	// transiently skew them by one record; that is benign and self-corrects on
	// the next request, so we assert only that reads never error or panic.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				select {
				case <-stop:
					return
				default:
				}
				_, snapshots, info, _, err := ws.loadSessionsForReport(time.Time{})
				if err != nil {
					errs <- err
					return
				}
				if len(snapshots) == 0 || info.Snapshots == 0 {
					errs <- errEmptyRead
					return
				}
			}
		}()
	}

	wg.Wait()
	close(stop)
	close(errs)
	for err := range errs {
		t.Errorf("concurrent read/write error: %v", err)
	}
}

// errEmptyRead is a sentinel for the concurrent test's liveness check.
var errEmptyRead = &emptyReadError{}

type emptyReadError struct{}

func (e *emptyReadError) Error() string { return "read returned no snapshots during concurrent write" }
