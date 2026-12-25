package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReadHistoryLinesPropagatesReadError reproduces the A4 defect where the
// line reader ended a scan on a non-EOF read error without propagating it,
// silently returning a truncated timeline. Reading a directory yields a
// non-EOF read error (EISDIR) on Linux.
func TestReadHistoryLinesPropagatesReadError(t *testing.T) {
	dir := t.TempDir() // a directory: opens fine, but Read fails with EISDIR
	_, _, err := readHistoryLines(dir)
	if err == nil {
		t.Fatal("readHistoryLines on a directory should propagate the read error, got nil")
	}
	if !strings.Contains(err.Error(), "read history") {
		t.Errorf("error should name the history read: %v", err)
	}
}

// TestReadHistoryLinesEOFIsNotAnError confirms a normal end-of-file still
// reads cleanly (guarding the fix against over-propagating).
func TestReadHistoryLinesEOFIsNotAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	snap := historyTestSnapshot(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		historyTestSession("a", Usage{InputTokens: 100, TotalTokens: 100}))
	if err := appendHistorySnapshot(path, snap); err != nil {
		t.Fatal(err)
	}
	lines, warnings, err := readHistoryLines(path)
	if err != nil {
		t.Fatalf("clean EOF should not error: %v", err)
	}
	if len(warnings) != 0 {
		t.Errorf("unexpected warnings: %v", warnings)
	}
	if len(lines) != 1 {
		t.Errorf("lines = %d, want 1", len(lines))
	}
}

// writeHistoryWithBadLine writes a valid history file then appends a malformed
// record, returning the path and the original bytes.
func writeHistoryWithBadLine(t *testing.T) (string, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "history.jsonl")
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, total := range []int64{0, 1000, 2000} {
		snap := historyTestSnapshot(t0.Add(time.Duration(i)*time.Hour), historyTestSession("a", Usage{InputTokens: total, TotalTokens: total}))
		if err := appendHistorySnapshot(path, snap); err != nil {
			t.Fatal(err)
		}
	}
	// Append a malformed record in the middle of the file's life.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{malformed json\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, original
}

// TestCompactAbortsOnSourceWarnings reproduces the A4 defect where compaction
// ignored source warnings and rewrote the file, dropping damaged records.
func TestCompactAbortsOnSourceWarnings(t *testing.T) {
	path, original := writeHistoryWithBadLine(t)
	_, err := compactHistory(path, compactOptions{})
	if err == nil {
		t.Fatal("compaction with a malformed source record should abort, got nil error")
	}
	if !strings.Contains(err.Error(), "unreadable") && !strings.Contains(err.Error(), "malformed") && !strings.Contains(err.Error(), "repair") {
		t.Errorf("error should explain the damaged records and recovery: %v", err)
	}
	// The original must be preserved byte-for-byte.
	after, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(after) != string(original) {
		t.Error("compaction modified the original despite the damaged source")
	}
}

// TestMigrateAbortsOnSourceWarnings confirms migration already refuses damaged
// sources and still preserves the original.
func TestMigrateAbortsOnSourceWarnings(t *testing.T) {
	path, original := writeHistoryWithBadLine(t)
	_, err := migrateHistory(path, migrateOptions{ToVersion: historyVersionV2})
	if err == nil {
		t.Fatal("migration with a malformed source record should abort")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(original) {
		t.Error("migration modified the original despite the damaged source")
	}
}

// TestCompactCreatesCollisionSafeBackup verifies compaction writes a backup
// before replacement and never overwrites an earlier recovery copy.
func TestCompactCreatesCollisionSafeBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, total := range []int64{0, 1000, 2000, 3000} {
		snap := historyTestSnapshot(t0.Add(time.Duration(i)*time.Hour), historyTestSession("a", Usage{InputTokens: total, TotalTokens: total}))
		if err := appendHistorySnapshot(path, snap); err != nil {
			t.Fatal(err)
		}
	}
	// Retain only the last hour so compaction actually rewrites the file.
	cutoff := t0.Add(2 * time.Hour)
	result, err := compactHistory(path, compactOptions{RetainAfter: cutoff})
	if err != nil {
		t.Fatalf("compaction failed: %v", err)
	}
	if result.BackupPath == "" {
		t.Fatal("compaction should report a backup path")
	}
	backup1, err := os.ReadFile(result.BackupPath)
	if err != nil {
		t.Fatalf("backup not readable: %v", err)
	}
	if len(backup1) == 0 {
		t.Error("backup is empty")
	}

	// A second compaction must not overwrite the first backup.
	for i, total := range []int64{3000, 4000} {
		snap := historyTestSnapshot(t0.Add(time.Duration(4+i)*time.Hour), historyTestSession("a", Usage{InputTokens: total, TotalTokens: total}))
		if err := appendHistorySnapshot(path, snap); err != nil {
			t.Fatal(err)
		}
	}
	result2, err := compactHistory(path, compactOptions{RetainAfter: t0.Add(4 * time.Hour)})
	if err != nil {
		t.Fatalf("second compaction failed: %v", err)
	}
	if result2.BackupPath == result.BackupPath {
		t.Error("second compaction overwrote the first backup; backups must be collision-safe")
	}
	// The first backup is still intact.
	again, err := os.ReadFile(result.BackupPath)
	if err != nil {
		t.Fatalf("first backup lost: %v", err)
	}
	if string(again) != string(backup1) {
		t.Error("first backup content changed")
	}
}

// TestCompactDryRunDoesNotWrite confirms a dry run describes the change
// without rewriting history or its index.
func TestCompactDryRunDoesNotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, total := range []int64{0, 1000, 2000, 3000} {
		snap := historyTestSnapshot(t0.Add(time.Duration(i)*time.Hour), historyTestSession("a", Usage{InputTokens: total, TotalTokens: total}))
		if err := appendHistorySnapshot(path, snap); err != nil {
			t.Fatal(err)
		}
	}
	original, _ := os.ReadFile(path)
	result, err := compactHistory(path, compactOptions{DryRun: true, RetainAfter: t0.Add(2 * time.Hour)})
	if err != nil {
		t.Fatalf("dry run failed: %v", err)
	}
	if !result.DryRun {
		t.Error("result should be marked DryRun")
	}
	if result.RecordsBefore == 0 || result.RecordsAfter >= result.RecordsBefore {
		t.Errorf("dry run should describe affected records: before=%d after=%d", result.RecordsBefore, result.RecordsAfter)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(original) {
		t.Error("dry run rewrote the history file")
	}
	if _, err := os.Stat(result.BackupPath); result.BackupPath != "" && err == nil {
		t.Error("dry run should not create a backup")
	}
}
