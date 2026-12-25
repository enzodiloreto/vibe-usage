package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeBenchHistory writes a v2 history file directly (checkpoint every
// checkpointEveryDeltas records, deltas between) with one session whose
// counters grow each record, then builds and saves a valid sidecar index. It
// returns the first and last record timestamps. Building directly (no
// read-back per append) keeps large fixtures fast.
func writeBenchHistory(t *testing.T, path string, totalRecords int, step time.Duration) (start, end time.Time) {
	t.Helper()
	start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	var prev map[string]Session
	for i := 0; i < totalRecords; i++ {
		at := start.Add(time.Duration(i) * step)
		cum := int64(i+1) * 1000
		sess := historyTestSession("root-a", Usage{InputTokens: cum, TotalTokens: cum})
		current := []Session{sess}
		forceCheckpoint := i == 0 || i%checkpointEveryDeltas == 0
		rec := buildV2Record(prev, current, at, int64(i+1), forceCheckpoint, false)
		data, err := encodeV2Record(rec)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(data)
		prev = map[string]Session{sess.ID: sess}
		end = at
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	idx, _, err := rebuildHistoryIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveHistoryIndex(path, idx); err != nil {
		t.Fatal(err)
	}
	return start, end
}

// countHistoryReadBytes runs fn while accumulating bytes read from history
// files via the instrumentation hook.
func countHistoryReadBytes(t *testing.T, fn func()) int64 {
	t.Helper()
	var total int64
	prev := historyReadHook
	historyReadHook = func(b int64) { total += b }
	defer func() { historyReadHook = prev }()
	fn()
	return total
}

// TestBoundedReadSkipsUnrelatedPrefix proves the B1 benchmark gate: with a
// valid index, reading a fixed recent window does not scan the whole archive,
// and growing the unrelated prefix 10× does not grow the bytes read.
func TestBoundedReadSkipsUnrelatedPrefix(t *testing.T) {
	step := time.Minute
	const windowRecords = 30

	// Small archive: 600 records.
	smallPath := filepath.Join(t.TempDir(), "small.jsonl")
	_, smallEnd := writeBenchHistory(t, smallPath, 600, step)
	smallSize := fileSize(t, smallPath)
	smallSince := smallEnd.Add(-windowRecords * step)

	// Large archive: 6000 records (10× the prefix), same recent window size.
	largePath := filepath.Join(t.TempDir(), "large.jsonl")
	_, largeEnd := writeBenchHistory(t, largePath, 6000, step)
	largeSince := largeEnd.Add(-windowRecords * step)

	// Full reads scan everything.
	smallFull := countHistoryReadBytes(t, func() {
		if _, _, err := readHistoryTimeline(smallPath, time.Time{}); err != nil {
			t.Fatal(err)
		}
	})
	largeFull := countHistoryReadBytes(t, func() {
		if _, _, err := readHistoryTimeline(largePath, time.Time{}); err != nil {
			t.Fatal(err)
		}
	})
	if smallFull < smallSize/2 {
		t.Errorf("full read of small archive read %d bytes of %d; expected a full scan", smallFull, smallSize)
	}

	// Recent-window reads are bounded.
	var smallSnapshots, largeSnapshots []historySnapshot
	smallWindow := countHistoryReadBytes(t, func() {
		var err error
		smallSnapshots, _, err = readHistoryTimeline(smallPath, smallSince)
		if err != nil {
			t.Fatal(err)
		}
	})
	largeWindow := countHistoryReadBytes(t, func() {
		var err error
		largeSnapshots, _, err = readHistoryTimeline(largePath, largeSince)
		if err != nil {
			t.Fatal(err)
		}
	})

	// The recent window must read far less than the full archive.
	if smallWindow >= smallFull {
		t.Errorf("small recent-window read (%d) should be less than full read (%d)", smallWindow, smallFull)
	}
	if largeWindow >= largeFull/2 {
		t.Errorf("large recent-window read (%d) should be far less than half the full read (%d)", largeWindow, largeFull)
	}

	// The 10× larger archive must not force ~10× the bytes for the same recent
	// window: bounded reads stay roughly constant (within 2× for checkpoint
	// alignment slack).
	if largeWindow > 2*smallWindow {
		t.Errorf("10× prefix grew recent-window bytes from %d to %d; expected bounded reads", smallWindow, largeWindow)
	}

	// Parity: the bounded recent read returns the same snapshots as a full read
	// narrowed to the same window.
	fullSmall, _, err := readHistoryLines(smallPath)
	if err != nil {
		t.Fatal(err)
	}
	wantSmall := reconstructSnapshots(fullSmall, smallSince)
	if len(wantSmall) != len(smallSnapshots) {
		t.Errorf("bounded read returned %d snapshots, full read narrowed returns %d", len(smallSnapshots), len(wantSmall))
	}
	_ = largeSnapshots
}

// TestBoundedReadFallsBackWithoutIndex proves a missing or stale index falls
// back to a correct full read rather than returning wrong data.
func TestBoundedReadFallsBackWithoutIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	_, end := writeBenchHistory(t, path, 300, time.Minute)
	since := end.Add(-30 * time.Minute)

	// Remove the index: the bounded read must fall back to a full read and
	// still return the correct window.
	if err := os.Remove(historyIndexPath(path)); err != nil {
		t.Fatal(err)
	}
	got, _, err := readHistoryTimeline(path, since)
	if err != nil {
		t.Fatal(err)
	}
	lines, _, err := readHistoryLines(path)
	if err != nil {
		t.Fatal(err)
	}
	want := reconstructSnapshots(lines, since)
	if len(got) != len(want) {
		t.Errorf("fallback read returned %d snapshots, want %d", len(got), len(want))
	}
	if len(got) == 0 {
		t.Error("fallback read returned no snapshots for a valid window")
	}
}

// TestBoundedReadRejectsStaleIndex proves a same-size replacement that
// invalidates anchor offsets is detected (timestamp mismatch) and falls back.
func TestBoundedReadRejectsStaleIndex(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	_, end := writeBenchHistory(t, path, 300, time.Minute)
	since := end.Add(-30 * time.Minute)

	// Replace the file with a different same-length-ish history but KEEP the
	// old index, simulating a rotation the size check cannot catch. We write a
	// new file and then restore a stale index built from different content.
	otherStart := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC) // different era
	var buf bytes.Buffer
	var prev map[string]Session
	for i := 0; i < 300; i++ {
		at := otherStart.Add(time.Duration(i) * time.Minute)
		cum := int64(i+1) * 5000
		sess := historyTestSession("root-a", Usage{InputTokens: cum, TotalTokens: cum})
		rec := buildV2Record(prev, []Session{sess}, at, int64(i+1), i == 0 || i%checkpointEveryDeltas == 0, false)
		data, _ := encodeV2Record(rec)
		buf.Write(data)
		prev = map[string]Session{sess.ID: sess}
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	// The index on disk still describes the ORIGINAL file (different
	// timestamps). The bounded read must detect the mismatch and fall back.
	got, _, err := readHistoryTimeline(path, since)
	if err != nil {
		t.Fatal(err)
	}
	// The returned snapshots must reflect the NEW file's timestamps (2025),
	// not the stale index's (2026).
	lines, _, _ := readHistoryLines(path)
	want := reconstructSnapshots(lines, since)
	if len(got) != len(want) {
		t.Errorf("stale-index read returned %d snapshots, want %d (fell back correctly)", len(got), len(want))
	}
	for _, snap := range got {
		if snap.RecordedAt.Year() != 2025 {
			t.Errorf("stale index leaked wrong-era data: snapshot at %s", snap.RecordedAt)
			break
		}
	}
}

// BenchmarkBoundedRecentWindow measures the bounded recent-window read against
// a full read on a large archive. Opt-in via: go test -bench BoundedRecent -run '^$'.
func BenchmarkBoundedRecentWindow(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	_, end := writeBenchHistory(&testing.T{}, path, 6000, time.Minute)
	since := end.Add(-30 * time.Minute)

	b.Run("full", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, _, err := readHistoryTimeline(path, time.Time{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("recent-window", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, _, err := readHistoryTimeline(path, since); err != nil {
				b.Fatal(err)
			}
		}
	})
}
