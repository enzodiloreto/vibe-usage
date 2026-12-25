package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Benchmark fixtures use synthetic sessions in temporary directories only;
// they never touch real user history. Default benchmarks stay bounded so CI
// stays fast; set VIBE_BENCH_LONG=1 to enable the longer opt-in workload.

type benchWorkload int

const (
	benchIdle benchWorkload = iota
	benchSparse
	benchBusy
)

func (w benchWorkload) String() string {
	switch w {
	case benchIdle:
		return "idle"
	case benchSparse:
		return "sparse"
	case benchBusy:
		return "busy"
	}
	return "unknown"
}

// benchSessions builds n synthetic sessions with stable metadata.
func benchSessions(n int) []Session {
	sessions := make([]Session, 0, n)
	for i := 0; i < n; i++ {
		sessions = append(sessions, Session{
			ID:               fmt.Sprintf("bench-%04d", i),
			Title:            fmt.Sprintf("Benchmark session %d", i),
			Model:            "bench-model",
			WorkingDirectory: fmt.Sprintf("/tmp/bench/project-%d", i%10),
			Status:           "idle",
			Usage:            Usage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
			Source:           "listing-summary.json",
		})
	}
	return sessions
}

// applyBenchTick returns a new session slice with counters advanced according
// to the workload. Idle changes nothing, sparse changes ~5% of sessions, busy
// changes all of them.
func applyBenchTick(sessions []Session, tick int, w benchWorkload) []Session {
	out := make([]Session, len(sessions))
	copy(out, sessions)
	for i := range out {
		changed := false
		switch w {
		case benchIdle:
			changed = false
		case benchSparse:
			changed = (i+tick)%20 == 0 // ~5%
		case benchBusy:
			changed = true
		}
		if changed {
			out[i].Usage.InputTokens += 500
			out[i].Usage.TotalTokens += 550
		}
	}
	return out
}

func longBenchEnabled() bool {
	return os.Getenv("VIBE_BENCH_LONG") == "1"
}

// benchHeavyEnabled gates the slowest benchmarks (large archive builds and
// busy workloads) so the default `go test -bench .` stays fast for CI. Set
// VIBE_BENCH_HEAVY=1 to run them.
func benchHeavyEnabled() bool {
	return os.Getenv("VIBE_BENCH_HEAVY") == "1"
}

// benchWriteTicks builds an archive by appending ticks with the bounded
// recorder path (appendHistoryRecord), which keeps benchmark setup fast; the
// resulting file is identical to what recordHistorySnapshot writes. Returns
// the resulting file size.
func benchWriteTicks(b *testing.B, path string, sessions []Session, ticks int, w benchWorkload) int64 {
	b.Helper()
	t0 := time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC)
	current := sessions
	for i := 0; i < ticks; i++ {
		current = applyBenchTick(current, i, w)
		if _, err := appendHistoryRecord(path, "", current, t0.Add(time.Duration(i)*time.Minute)); err != nil {
			b.Fatal(err)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	return info.Size()
}

// benchWriteTicksV1 appends ticks as legacy version 1 full snapshots.
func benchWriteTicksV1(b *testing.B, path string, sessions []Session, ticks int, w benchWorkload) int64 {
	b.Helper()
	t0 := time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC)
	current := sessions
	for i := 0; i < ticks; i++ {
		current = applyBenchTick(current, i, w)
		snapshot := historySnapshot{Version: historyVersion, RecordedAt: t0.Add(time.Duration(i) * time.Minute).UTC(), Sessions: cloneHistorySessions(current)}
		if err := appendHistorySnapshot(path, snapshot); err != nil {
			b.Fatal(err)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	return info.Size()
}

// BenchmarkHistoryBytes compares on-disk growth between version 1 full
// snapshots and version 2 incremental records across workloads. This is the
// direct measurement behind "unchanged sessions no longer generate repeated
// full copies."
func BenchmarkHistoryBytes(b *testing.B) {
	const sessionCount = 500
	const ticks = 120 // two hours of one-minute samples
	// The busy workload (every session changing each tick) builds the largest
	// archives and is the slowest; gate it behind VIBE_BENCH_HEAVY so the
	// default benchmark run stays fast for CI.
	workloads := []benchWorkload{benchIdle, benchSparse}
	if benchHeavyEnabled() {
		workloads = append(workloads, benchBusy)
	}
	for _, w := range workloads {
		b.Run(w.String(), func(b *testing.B) {
			dir := b.TempDir()
			sessions := benchSessions(sessionCount)
			v2Size := benchWriteTicks(b, filepath.Join(dir, "v2.jsonl"), sessions, ticks, w)
			v1Size := benchWriteTicksV1(b, filepath.Join(dir, "v1.jsonl"), sessions, ticks, w)
			b.ReportMetric(float64(v1Size), "v1-bytes")
			b.ReportMetric(float64(v2Size), "v2-bytes")
			if v1Size > 0 {
				b.ReportMetric(float64(v2Size)/float64(v1Size), "v2/v1-ratio")
			}
		})
	}
}

// BenchmarkHistoryAppend measures the per-tick cost of the version 2 recorder
// on a growing archive with 500 sessions.
func BenchmarkHistoryAppend(b *testing.B) {
	if !benchHeavyEnabled() {
		b.Skip("set VIBE_BENCH_HEAVY=1 to run the full-read append benchmark")
	}
	const sessionCount = 500
	for _, w := range []benchWorkload{benchIdle, benchSparse, benchBusy} {
		b.Run(w.String(), func(b *testing.B) {
			dir := b.TempDir()
			path := filepath.Join(dir, "history.jsonl")
			sessions := benchSessions(sessionCount)
			t0 := time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC)
			current := sessions
			// Pre-fill a bounded archive quickly (bounded append) so the
			// steady-state cost of the measured path is what dominates.
			for i := 0; i < 200; i++ {
				current = applyBenchTick(current, i, w)
				if _, err := appendHistoryRecord(path, "", current, t0.Add(time.Duration(i)*time.Minute)); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				current = applyBenchTick(current, 200+i, w)
				if _, err := recordHistorySnapshot(path, "", current, t0.Add(time.Duration(200+i)*time.Minute)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkHistoryAppendBounded measures the sidecar-indexed append, which
// replays only from the latest checkpoint instead of rescanning the archive.
// Compare with BenchmarkHistoryAppend (recordHistorySnapshot, which also reads
// the full timeline back for the report) to see the bounded append cost.
func BenchmarkHistoryAppendBounded(b *testing.B) {
	if !benchHeavyEnabled() {
		b.Skip("set VIBE_BENCH_HEAVY=1 to run the bounded append benchmark")
	}
	const sessionCount = 500
	for _, w := range []benchWorkload{benchIdle, benchSparse, benchBusy} {
		b.Run(w.String(), func(b *testing.B) {
			dir := b.TempDir()
			path := filepath.Join(dir, "history.jsonl")
			sessions := benchSessions(sessionCount)
			t0 := time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC)
			current := sessions
			for i := 0; i < 200; i++ {
				current = applyBenchTick(current, i, w)
				if _, err := appendHistoryRecord(path, "", current, t0.Add(time.Duration(i)*time.Minute)); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				current = applyBenchTick(current, 200+i, w)
				if _, err := appendHistoryRecord(path, "", current, t0.Add(time.Duration(200+i)*time.Minute)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkHistoryBoundedReplay measures the bounded replay used to compute an
// append diff, independent of total archive length.
func BenchmarkHistoryBoundedReplay(b *testing.B) {
	const sessionCount = 500
	dir := b.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	sessions := benchSessions(sessionCount)
	benchWriteTicks(b, path, sessions, 400, benchSparse)
	lines, _, err := readHistoryLines(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		latestReconciledState(lines)
	}
}

// BenchmarkHistoryRead compares a full-history read with a bounded windowed
// read over the same archive.
func BenchmarkHistoryRead(b *testing.B) {
	const sessionCount = 500
	dir := b.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	sessions := benchSessions(sessionCount)
	const ticks = 200
	benchWriteTicks(b, path, sessions, ticks, benchSparse)
	t0 := time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC)
	windowStart := t0.Add(time.Duration(ticks-60) * time.Minute) // last hour

	b.Run("full", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, _, err := readHistoryTimeline(path, time.Time{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("windowed", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, _, err := readHistoryTimeline(path, windowStart); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkHistoryReport measures building a recorded period report from a
// reconstructed timeline (the dashboard's per-request cost).
func BenchmarkHistoryReport(b *testing.B) {
	const sessionCount = 500
	dir := b.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	sessions := benchSessions(sessionCount)
	const ticks = 200
	benchWriteTicks(b, path, sessions, ticks, benchSparse)
	snapshots, _, err := readHistoryTimeline(path, time.Time{})
	if err != nil {
		b.Fatal(err)
	}
	now := time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC).Add(time.Duration(ticks) * time.Minute)
	info := makeHistoryInfo(path, snapshots)
	prices := PriceTable{Default: Price{Input: 1, Output: 1, CachedInput: 1}}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := buildHistoryReport("home", nil, snapshots, false, info, nil, ReportOptions{GroupBy: "day", Cost: true, Prices: prices}, now); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkHistoryLong is an opt-in longer workload (one full day of
// one-minute samples across 500 sessions). Enable with VIBE_BENCH_LONG=1.
func BenchmarkHistoryLong(b *testing.B) {
	if !longBenchEnabled() {
		b.Skip("set VIBE_BENCH_LONG=1 to run the one-day opt-in benchmark")
	}
	const sessionCount = 500
	const ticks = 1440 // one day of one-minute samples
	dir := b.TempDir()
	sessions := benchSessions(sessionCount)
	v2Size := benchWriteTicks(b, filepath.Join(dir, "v2.jsonl"), sessions, ticks, benchSparse)
	v1Size := benchWriteTicksV1(b, filepath.Join(dir, "v1.jsonl"), sessions, ticks, benchSparse)
	b.ReportMetric(float64(v1Size), "v1-bytes")
	b.ReportMetric(float64(v2Size), "v2-bytes")
	if v1Size > 0 {
		b.ReportMetric(float64(v2Size)/float64(v1Size), "v2/v1-ratio")
	}
}
