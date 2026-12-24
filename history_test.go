package main

import (
	"bytes"
	"fmt"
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

