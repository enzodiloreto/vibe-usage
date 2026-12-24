package main

import (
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
