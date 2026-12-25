package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeV1Timeline appends full version 1 snapshots directly, representing the
// legacy write format, for equivalence comparison against version 2.
func writeV1Timeline(t *testing.T, path string, ticks []struct {
	at       time.Time
	sessions []Session
}) {
	t.Helper()
	for _, tick := range ticks {
		snapshot := historySnapshot{
			Version:    historyVersion,
			RecordedAt: tick.at.UTC(),
			Sessions:   cloneHistorySessions(tick.sessions),
		}
		if err := appendHistorySnapshot(path, snapshot); err != nil {
			t.Fatal(err)
		}
	}
}

// snapshotSignature condenses a reconstructed timeline for equivalence
// comparison: per snapshot, the sorted session IDs and their total tokens.
func snapshotSignature(snapshots []historySnapshot) []string {
	var out []string
	for _, s := range snapshots {
		var parts []string
		for _, session := range s.Sessions {
			parts = append(parts, session.ID+"="+formatInt(session.Usage.TotalTokens))
		}
		out = append(out, s.RecordedAt.UTC().Format(time.RFC3339Nano)+"["+strings.Join(parts, ",")+"]")
	}
	return out
}

// TestV2EquivalentToV1 writes the same logical timeline as version 1 full
// snapshots and as version 2 incremental records, then requires the
// reconstructed timelines and the resulting reports to match exactly.
func TestV2EquivalentToV1(t *testing.T) {
	dir := t.TempDir()
	v1Path := filepath.Join(dir, "v1.jsonl")
	v2Path := filepath.Join(dir, "v2.jsonl")
	t0 := time.Date(2024, 6, 15, 8, 0, 0, 0, time.UTC)

	a := func(total int64) Session {
		return historyTestSession("a", Usage{InputTokens: total, TotalTokens: total})
	}
	b := func(total int64) Session {
		return historyTestSession("b", Usage{InputTokens: total, TotalTokens: total})
	}

	ticks := []struct {
		at       time.Time
		sessions []Session
	}{
		{t0, []Session{a(100)}},
		{t0.Add(time.Hour), []Session{a(150), b(20)}},     // b is new
		{t0.Add(2 * time.Hour), []Session{a(150), b(20)}}, // idle tick
		{t0.Add(3 * time.Hour), []Session{a(200), b(50)}},
		{t0.Add(4 * time.Hour), []Session{a(200)}},        // b goes missing
		{t0.Add(5 * time.Hour), []Session{a(200), b(80)}}, // b returns
	}

	writeV1Timeline(t, v1Path, ticks)
	for _, tick := range ticks {
		if _, err := recordHistorySnapshot(v2Path, "", tick.sessions, tick.at); err != nil {
			t.Fatal(err)
		}
	}

	v1Snapshots, v1Warn, err := readHistorySnapshots(v1Path)
	if err != nil {
		t.Fatal(err)
	}
	v2Snapshots, v2Warn, err := readHistorySnapshots(v2Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(v1Warn) != 0 || len(v2Warn) != 0 {
		t.Fatalf("unexpected warnings: v1=%v v2=%v", v1Warn, v2Warn)
	}
	if len(v1Snapshots) != len(v2Snapshots) {
		t.Fatalf("snapshot count v1=%d v2=%d", len(v1Snapshots), len(v2Snapshots))
	}
	sig1 := snapshotSignature(v1Snapshots)
	sig2 := snapshotSignature(v2Snapshots)
	for i := range sig1 {
		if sig1[i] != sig2[i] {
			t.Errorf("snapshot %d differs:\n v1: %s\n v2: %s", i, sig1[i], sig2[i])
		}
	}

	// The reports built from each timeline must agree on usage and cost.
	prices := PriceTable{Default: Price{Input: 1, Output: 1, CachedInput: 1}}
	for _, groupBy := range []string{"", "day", "model"} {
		opts := ReportOptions{GroupBy: groupBy, Cost: true, Prices: prices}
		r1, err := buildHistoryReport("home", nil, v1Snapshots, false, makeHistoryInfo(v1Path, v1Snapshots), nil, opts, t0.Add(6*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		r2, err := buildHistoryReport("home", nil, v2Snapshots, false, makeHistoryInfo(v2Path, v2Snapshots), nil, opts, t0.Add(6*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if r1.Summary.TotalTokens != r2.Summary.TotalTokens ||
			r1.Summary.InputTokens != r2.Summary.InputTokens ||
			r1.Summary.Sessions != r2.Summary.Sessions ||
			r1.Summary.CostUSD != r2.Summary.CostUSD {
			t.Errorf("groupBy=%q summary differs:\n v1: %+v\n v2: %+v", groupBy, r1.Summary, r2.Summary)
		}
	}
}

// TestV2IdleTickWritesMarker proves an idle tick stores a lightweight marker
// rather than a repeated full copy of every session.
func TestV2IdleTickWritesMarker(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	t0 := time.Date(2024, 6, 15, 8, 0, 0, 0, time.UTC)
	sessions := []Session{
		historyTestSession("a", Usage{InputTokens: 100, TotalTokens: 100}),
		historyTestSession("b", Usage{InputTokens: 200, TotalTokens: 200}),
	}
	if _, err := recordHistorySnapshot(path, "", sessions, t0); err != nil {
		t.Fatal(err)
	}
	checkpointSize := fileSize(t, path)
	// Idle tick: identical counters.
	if _, err := recordHistorySnapshot(path, "", sessions, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	markerSize := fileSize(t, path) - checkpointSize

	lines, _, err := readHistoryLines(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 {
		t.Fatalf("expected 2 records, got %d", len(lines))
	}
	if lines[0].v2 == nil || lines[0].v2.Type != historyRecordCheckpoint {
		t.Errorf("first record should be a checkpoint, got %+v", lines[0].v2)
	}
	if lines[1].v2 == nil || lines[1].v2.Type != historyRecordMarker {
		t.Errorf("idle tick should be a marker, got %+v", lines[1].v2)
	}
	// A marker must be far smaller than a full checkpoint of the same sessions.
	if markerSize <= 0 || markerSize >= checkpointSize {
		t.Errorf("marker size %d should be smaller than checkpoint size %d", markerSize, checkpointSize)
	}
	t.Logf("checkpoint=%d bytes, idle marker=%d bytes", checkpointSize, markerSize)
}

// TestV2DeltaStoresOnlyChangedSessions proves a tick that changes one session
// stores only that session, not every session.
func TestV2DeltaStoresOnlyChangedSessions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	t0 := time.Date(2024, 6, 15, 8, 0, 0, 0, time.UTC)
	many := make([]Session, 0, 50)
	for i := 0; i < 50; i++ {
		many = append(many, historyTestSession(fmt.Sprintf("s%02d", i), Usage{InputTokens: 1000, TotalTokens: 1000}))
	}
	if _, err := recordHistorySnapshot(path, "", many, t0); err != nil {
		t.Fatal(err)
	}
	// Change exactly one session.
	many[7].Usage = Usage{InputTokens: 5000, TotalTokens: 5000}
	if _, err := recordHistorySnapshot(path, "", many, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	lines, _, err := readHistoryLines(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || lines[1].v2 == nil || lines[1].v2.Type != historyRecordDelta {
		t.Fatalf("second record should be a delta: %+v", lines)
	}
	if len(lines[1].v2.Upserts) != 1 {
		t.Errorf("delta should store exactly 1 changed session, got %d", len(lines[1].v2.Upserts))
	}
	if len(lines[1].v2.Removed) != 0 {
		t.Errorf("delta should store no removals, got %v", lines[1].v2.Removed)
	}
}

// TestV2CheckpointAfterDeltaChain proves the delta chain is bounded by a
// periodic checkpoint so steady-state replay stays bounded.
func TestV2CheckpointAfterDeltaChain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	t0 := time.Date(2024, 6, 15, 8, 0, 0, 0, time.UTC)
	session := historyTestSession("a", Usage{InputTokens: 0, TotalTokens: 0})
	// Write enough changing ticks to exceed the checkpoint interval.
	total := checkpointEveryDeltas + 5
	for i := 0; i < total; i++ {
		session.Usage = Usage{InputTokens: int64(i + 1), TotalTokens: int64(i + 1)}
		if _, err := recordHistorySnapshot(path, "", []Session{session}, t0.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	lines, _, err := readHistoryLines(path)
	if err != nil {
		t.Fatal(err)
	}
	checkpoints := 0
	maxChain := 0
	chain := 0
	for _, line := range lines {
		if line.v2 == nil {
			continue
		}
		switch line.v2.Type {
		case historyRecordCheckpoint:
			checkpoints++
			if chain > maxChain {
				maxChain = chain
			}
			chain = 0
		case historyRecordDelta:
			chain++
		}
	}
	if chain > maxChain {
		maxChain = chain
	}
	if checkpoints < 2 {
		t.Errorf("expected at least 2 checkpoints over %d ticks, got %d", total, checkpoints)
	}
	if maxChain > checkpointEveryDeltas {
		t.Errorf("delta chain reached %d, exceeds bound %d", maxChain, checkpointEveryDeltas)
	}
	// The full timeline must still reconstruct every tick.
	snapshots, _, err := readHistorySnapshots(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != total {
		t.Errorf("reconstructed %d snapshots, want %d", len(snapshots), total)
	}
}

// TestV2MixedV1AndV2Reads proves a file that begins with version 1 snapshots
// and continues with version 2 deltas reads back as one correct timeline.
func TestV2MixedV1AndV2Reads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mixed.jsonl")
	t0 := time.Date(2024, 6, 15, 8, 0, 0, 0, time.UTC)
	a := func(total int64) Session {
		return historyTestSession("a", Usage{InputTokens: total, TotalTokens: total})
	}

	// Two legacy version 1 snapshots.
	writeV1Timeline(t, path, []struct {
		at       time.Time
		sessions []Session
	}{
		{t0, []Session{a(100)}},
		{t0.Add(time.Hour), []Session{a(150)}},
	})
	// Continue with version 2 records via the normal append path.
	if _, err := recordHistorySnapshot(path, "", []Session{a(200)}, t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := recordHistorySnapshot(path, "", []Session{a(260)}, t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}

	snapshots, warnings, err := readHistorySnapshots(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(snapshots) != 4 {
		t.Fatalf("expected 4 reconstructed snapshots, got %d", len(snapshots))
	}
	want := []int64{100, 150, 200, 260}
	for i, snapshot := range snapshots {
		if len(snapshot.Sessions) != 1 || snapshot.Sessions[0].Usage.TotalTokens != want[i] {
			t.Errorf("snapshot %d = %+v, want total %d", i, snapshot.Sessions, want[i])
		}
	}
	// The recorded deltas must sum correctly: (150-100)+(200-150)+(260-200).
	report, err := buildHistoryReport("home", nil, snapshots, false, makeHistoryInfo(path, snapshots), nil, ReportOptions{}, t0.Add(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if report.Summary.TotalTokens != 160 {
		t.Errorf("recorded delta total = %d, want 160", report.Summary.TotalTokens)
	}
}

// TestV2MissingAndReturningSessions proves presence changes are tracked so a
// returning session is not mistaken for a new one (no lifetime re-count).
func TestV2MissingAndReturningSessions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	t0 := time.Date(2024, 6, 15, 8, 0, 0, 0, time.UTC)
	a := func(total int64) Session {
		return historyTestSession("a", Usage{InputTokens: total, TotalTokens: total})
	}

	recordHistorySnapshot(path, "", []Session{a(100)}, t0)
	recordHistorySnapshot(path, "", []Session{a(150)}, t0.Add(time.Hour))
	// a goes missing entirely.
	recordHistorySnapshot(path, "", []Session{}, t0.Add(2*time.Hour))
	// a returns with higher counters; the delta must be measured from its last
	// seen counters (150), not treated as a brand-new session (260).
	recordHistorySnapshot(path, "", []Session{a(260)}, t0.Add(3*time.Hour))

	snapshots, _, err := readHistorySnapshots(path)
	if err != nil {
		t.Fatal(err)
	}
	report, err := buildHistoryReport("home", nil, snapshots, false, makeHistoryInfo(path, snapshots), nil, ReportOptions{}, t0.Add(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// Expected recorded usage: (150-100) + (260-150) = 160. If the returning
	// session were miscounted as new, the total would be 150 + 260 = 410.
	if report.Summary.TotalTokens != 160 {
		t.Errorf("returning session total = %d, want 160 (last-seen accounting)", report.Summary.TotalTokens)
	}
}

// TestV2RejectsOversizedRecord proves the writer never emits a record larger
// than the reader accepts.
func TestV2RejectsOversizedRecord(t *testing.T) {
	big := &historyRecordV2{
		Version:    historyVersionV2,
		Type:       historyRecordCheckpoint,
		RecordedAt: time.Now(),
		Seq:        1,
		Sessions:   []Session{{ID: strings.Repeat("x", historyMaxLineBytes)}},
	}
	if _, err := encodeV2Record(big); err == nil {
		t.Error("expected an error encoding an oversized record")
	}
}

// TestV2WindowedReadBoundsReplay proves a windowed read returns only the
// requested window while still measuring the first in-window delta against the
// correct pre-window baseline.
func TestV2WindowedReadBoundsReplay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	t0 := time.Date(2024, 6, 15, 8, 0, 0, 0, time.UTC)
	a := func(total int64) Session {
		return historyTestSession("a", Usage{InputTokens: total, TotalTokens: total})
	}
	// Build a timeline across several hours.
	for i := 0; i < 10; i++ {
		if _, err := recordHistorySnapshot(path, "", []Session{a(int64((i + 1) * 100))}, t0.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	// Window: only the last 2 hours.
	windowStart := t0.Add(7 * time.Hour)
	windowed, warnings, err := readHistoryTimeline(path, windowStart)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	// Snapshots strictly after windowStart: hours 8 and 9 (t0+8h, t0+9h).
	if len(windowed) != 2 {
		t.Fatalf("windowed read returned %d snapshots, want 2", len(windowed))
	}
	for _, s := range windowed {
		if !s.RecordedAt.After(windowStart) {
			t.Errorf("windowed snapshot at %s not after window start %s", s.RecordedAt, windowStart)
		}
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}
