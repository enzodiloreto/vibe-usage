package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHistoryDeltasFollowAppendOrder(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Hour)
	snapshots := []historySnapshot{
		historyTestSnapshot(t0, historyTestSession("a", Usage{InputTokens: 100, TotalTokens: 100})),
		// The second record has a later timestamp, but the third record is
		// appended after it with an earlier timestamp (clock adjustment).
		historyTestSnapshot(t2, historyTestSession("a", Usage{InputTokens: 150, TotalTokens: 150})),
		historyTestSnapshot(t1, historyTestSession("a", Usage{InputTokens: 120, TotalTokens: 120})),
	}
	events, warnings := makeHistoryEvents(snapshots)
	if len(events) != 2 || events[0].session.Usage.TotalTokens != 50 || events[1].session.Usage.TotalTokens != 120 || !events[1].reset {
		t.Fatalf("append-order events = %+v", events)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "moved backwards") {
		t.Errorf("backward-clock warning missing: %v", warnings)
	}
}

func TestHistoryRejectsFutureMigrationBaseline(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	historyPath := filepath.Join(dir, "history.jsonl")
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	if err := saveDeltaState(statePath, []Session{historyTestSession("a", Usage{TotalTokens: 100})}, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	result, err := recordHistorySnapshot(historyPath, statePath, []Session{historyTestSession("a", Usage{TotalTokens: 150})}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.snapshots) != 1 || result.info.MigratedFromDelta {
		t.Fatalf("future baseline should not be imported: %+v", result)
	}
	if !strings.Contains(strings.Join(result.warnings, "\n"), "after the current snapshot") {
		t.Errorf("future baseline warning missing: %v", result.warnings)
	}
}

func TestHistorySkipsNegativeCounters(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	snapshots := []historySnapshot{
		historyTestSnapshot(t0, historyTestSession("a", Usage{InputTokens: 100, TotalTokens: 100})),
		historyTestSnapshot(t0.Add(time.Hour), historyTestSession("a", Usage{InputTokens: -5, TotalTokens: -5})),
		historyTestSnapshot(t0.Add(2*time.Hour), historyTestSession("a", Usage{InputTokens: 10, TotalTokens: 10})),
	}
	events, warnings := makeHistoryEvents(snapshots)
	if len(events) != 0 {
		t.Fatalf("negative history produced events: %+v", events)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "negative") {
		t.Errorf("negative-counter warning missing: %v", warnings)
	}
}

func TestHistoryBaselineFallbackIsLabelled(t *testing.T) {
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	session := historyTestSession("a", Usage{InputTokens: 100, TotalTokens: 100})
	snapshots := []historySnapshot{historyTestSnapshot(now, session)}
	report, err := buildReportWithHistory("home", []Session{session}, snapshots, true, false, makeHistoryInfo("history", snapshots), nil, ReportOptions{GroupBy: "day"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if report.History == nil || report.History.RecordedDeltas || !report.History.EarlierUsageUnavailable {
		t.Fatalf("fallback history marker = %+v", report.History)
	}
	if !strings.Contains(strings.Join(report.Notices, "\n"), "only a baseline") {
		t.Errorf("baseline notice missing: %v", report.Notices)
	}
}

func TestHistoryWatchRecordsEveryTick(t *testing.T) {
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 10, TotalTokens: 10})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cliOptions{
			vibeHome: home, history: true, historyPath: historyPath,
			statePath: filepath.Join(t.TempDir(), "state.json"),
			json:      true, watch: true, interval: 10 * time.Millisecond,
		}, &stdout, &stderr)
	}()
	if !waitFor(t, 5*time.Second, func() bool {
		data, err := os.ReadFile(historyPath)
		return err == nil && bytes.Count(data, []byte{'\n'}) >= 2
	}) {
		cancel()
		<-done
		t.Fatal("watch did not record a second snapshot")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	snapshots, warnings, err := readHistorySnapshots(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) < 2 || len(warnings) != 0 {
		t.Fatalf("watch snapshots=%d warnings=%v", len(snapshots), warnings)
	}
}

func TestHistoryReappearanceUsesLastSeenCounters(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	snapshots := []historySnapshot{
		historyTestSnapshot(t0, historyTestSession("a", Usage{InputTokens: 100, TotalTokens: 100})),
		historyTestSnapshot(t0.Add(time.Hour), historyTestSession("a", Usage{InputTokens: 150, TotalTokens: 150}), historyTestSession("b", Usage{InputTokens: 20, TotalTokens: 20})),
		// Session a is temporarily absent from this snapshot.
		historyTestSnapshot(t0.Add(2*time.Hour), historyTestSession("b", Usage{InputTokens: 30, TotalTokens: 30})),
		historyTestSnapshot(t0.Add(3*time.Hour), historyTestSession("a", Usage{InputTokens: 200, TotalTokens: 200}), historyTestSession("b", Usage{InputTokens: 40, TotalTokens: 40})),
	}
	events, warnings := makeHistoryEvents(snapshots)
	var aTotal int64
	for _, event := range events {
		if event.session.ID == "a" {
			aTotal += event.session.Usage.TotalTokens
		}
	}
	if aTotal != 100 {
		t.Fatalf("reappearing session counted %d tokens, want 100: %+v", aTotal, events)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "last seen counters") {
		t.Errorf("reappearance warning missing: %v", warnings)
	}
}

func TestHistoryIsolatedDecreaseDoesNotRebaseAllFields(t *testing.T) {
	previous := Usage{InputTokens: 100, OutputTokens: 50, TotalTokens: 150, CachedInputTokens: 80}
	current := Usage{InputTokens: 120, OutputTokens: 60, TotalTokens: 180, CachedInputTokens: 70}
	delta, decreased := historyUsageDelta(previous, current)
	if !decreased {
		t.Fatal("expected a decrease warning")
	}
	if delta.InputTokens != 20 || delta.OutputTokens != 10 || delta.TotalTokens != 30 || delta.CachedInputTokens != 0 {
		t.Fatalf("isolated decrease delta = %+v, want 20/10/30/0", delta)
	}
}

func TestHistoryLockRemovalChecksOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.lock")
	if err := os.WriteFile(path, []byte("new-owner\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	removeHistoryLockIfOwner(path, "old-owner")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("old owner removed the new lock: %v", err)
	}
	removeHistoryLockIfOwner(path, "new-owner")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("owner lock was not removed: %v", err)
	}
	if historyLockTimeout <= historyLockStaleAfter {
		t.Fatal("lock timeout must allow stale-lock recovery")
	}
}

func TestHistoryStrictAllowsCoverageNotices(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 10, TotalTokens: 10})
	opts := cliOptions{
		vibeHome: home, history: true, historyPath: filepath.Join(t.TempDir(), "history.jsonl"),
		statePath: filepath.Join(t.TempDir(), "state.json"), groupBy: "day", strict: true, interval: time.Second,
	}
	for i := 0; i < 2; i++ {
		var stdout, stderr bytes.Buffer
		if err := run(context.Background(), opts, &stdout, &stderr); err != nil {
			t.Fatalf("strict history run %d failed on a coverage notice: %v (stderr=%s)", i+1, err, stderr.String())
		}
	}
}

func TestHistoryFutureIntervalsWarn(t *testing.T) {
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	snapshots := []historySnapshot{
		historyTestSnapshot(now, historyTestSession("a", Usage{TotalTokens: 100})),
		historyTestSnapshot(now.Add(time.Hour), historyTestSession("a", Usage{TotalTokens: 150})),
	}
	// The second snapshot is after the report time and must be excluded with
	// a warning rather than silently disappearing.
	report, err := buildHistoryReport("home", nil, snapshots, false, makeHistoryInfo("history", snapshots), nil, ReportOptions{}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(report.Warnings, "\n"), "after the report time") {
		t.Errorf("future interval warning missing: %v", report.Warnings)
	}
}

func TestHistoryRepairsPartialTailOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	if _, err := recordHistorySnapshot(path, "", []Session{historyTestSession("a", Usage{TotalTokens: 100})}, now); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"version":`); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := recordHistorySnapshot(path, "", []Session{historyTestSession("a", Usage{TotalTokens: 150})}, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(result.warnings, "\n"), "incomplete history tail") {
		t.Errorf("tail repair warning missing: %v", result.warnings)
	}
	_, warnings, err := readHistorySnapshots(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("repaired tail should not warn again: %v", warnings)
	}
}

func TestHistoryTopLimitsDistinctSessions(t *testing.T) {
	rows := []Session{
		{ID: "a", Model: "m1", Usage: Usage{TotalTokens: 100}},
		{ID: "a", Model: "m2", Usage: Usage{TotalTokens: 50}},
		{ID: "b", Usage: Usage{TotalTokens: 120}},
		{ID: "c", Usage: Usage{TotalTokens: 80}},
	}
	limited := limitHistoryRowsBySession(rows, 2)
	if len(limited) != 3 {
		t.Fatalf("limited rows = %d, want both a rows plus b: %+v", len(limited), limited)
	}
	for _, row := range limited {
		if row.ID == "c" {
			t.Fatalf("lowest-total session was not excluded: %+v", limited)
		}
	}
}

func TestHistoryDuplicateIDsAreNotDoubleCounted(t *testing.T) {
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	snapshots := []historySnapshot{
		historyTestSnapshot(now, historyTestSession("a", Usage{TotalTokens: 100}), historyTestSession("a", Usage{TotalTokens: 100})),
		historyTestSnapshot(now.Add(time.Hour), historyTestSession("a", Usage{TotalTokens: 150})),
	}
	events, warnings := makeHistoryEvents(snapshots)
	if len(events) != 1 || events[0].session.Usage.TotalTokens != 50 {
		t.Fatalf("duplicate IDs produced events: %+v", events)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "more than once") {
		t.Errorf("duplicate warning missing: %v", warnings)
	}
}

func TestHistorySkipsStaleAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	if _, err := recordHistorySnapshot(path, "", []Session{historyTestSession("a", Usage{TotalTokens: 150})}, now); err != nil {
		t.Fatal(err)
	}
	result, err := recordHistorySnapshot(path, "", []Session{historyTestSession("a", Usage{TotalTokens: 100})}, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.snapshots) != 1 || !strings.Contains(strings.Join(result.warnings, "\n"), "stale") {
		t.Fatalf("stale append was not rejected cleanly: %+v", result)
	}
}
