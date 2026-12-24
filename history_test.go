package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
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

