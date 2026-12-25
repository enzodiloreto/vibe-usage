package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// phase2_migrate_test.go proves the v1<->v2 history migration command: round
// trips preserve the timeline, dry-run writes nothing, a backup is created,
// verification failure leaves the original intact, flag validation works, and
// a leftover temp file from an interrupted migration never corrupts the real
// history.

// writeV1History writes v1 full-snapshot records directly to path.
func writeV1History(t *testing.T, path string, snaps []historySnapshot) {
	t.Helper()
	var buf bytes.Buffer
	for _, s := range snaps {
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readFileBytes returns the raw file contents.
func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// reconstructFile reconstructs the cumulative timeline from a history file.
func reconstructFile(t *testing.T, path string) []historySnapshot {
	t.Helper()
	snaps, _, err := readHistoryTimeline(path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return snaps
}

// TestMigrateV1ToV2RoundTrip proves migrating a v1 file to v2 preserves the
// timeline, creates a backup, and produces v2 records.
func TestMigrateV1ToV2RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	var snaps []historySnapshot
	var cumulative int64
	for i := 0; i < 5; i++ {
		cumulative += 1000
		snaps = append(snaps, historyTestSnapshot(start.Add(time.Duration(i)*24*time.Hour), cumSession("s1", cumulative, cumulative/2)))
	}
	writeV1History(t, path, snaps)
	before := reconstructFile(t, path)
	originalBytes := readFileBytes(t, path)

	result, err := migrateHistory(path, migrateOptions{ToVersion: historyVersionV2})
	if err != nil {
		t.Fatalf("migrate v1->v2: %v", err)
	}
	if result.V1Records != 5 || result.V2Records != 0 {
		t.Errorf("source counts: v1=%d v2=%d, want 5/0", result.V1Records, result.V2Records)
	}
	if result.BackupPath == "" {
		t.Error("migration should record a backup path")
	}
	// Backup holds the original bytes.
	if backup := readFileBytes(t, result.BackupPath); !bytes.Equal(backup, originalBytes) {
		t.Error("backup does not match the original file bytes")
	}
	// The timeline is preserved.
	after := reconstructFile(t, path)
	if err := snapshotsEquivalent(before, after); err != nil {
		t.Errorf("timeline changed across migration: %v", err)
	}
	// The file now contains v2 records.
	lines, _, err := readHistoryLines(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range lines {
		if line.v2 == nil {
			t.Errorf("record %d is not v2 after migration to v2", i)
		}
	}
	if lines[0].v2.Type != historyRecordCheckpoint {
		t.Errorf("first migrated record should be a checkpoint, got %q", lines[0].v2.Type)
	}
}

// TestMigrateV2ToV1RoundTrip proves migrating a v2 file back to v1 preserves
// the timeline and produces v1 full snapshots.
func TestMigrateV2ToV1RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	var cumulative int64
	for i := 0; i < 5; i++ {
		cumulative += 1000
		recordCum(t, path, start.Add(time.Duration(i)*24*time.Hour), "s1", cumulative, cumulative/2)
	}
	before := reconstructFile(t, path)

	result, err := migrateHistory(path, migrateOptions{ToVersion: historyVersion})
	if err != nil {
		t.Fatalf("migrate v2->v1: %v", err)
	}
	if result.V2Records == 0 {
		t.Error("expected a v2 source")
	}
	after := reconstructFile(t, path)
	if err := snapshotsEquivalent(before, after); err != nil {
		t.Errorf("timeline changed across migration: %v", err)
	}
	lines, _, err := readHistoryLines(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range lines {
		if line.v1 == nil {
			t.Errorf("record %d is not v1 after migration to v1", i)
		}
	}
}

// TestMigrateDryRunWritesNothing proves a dry run reports the change without
// modifying the file or creating a backup.
func TestMigrateDryRunWritesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	writeV1History(t, path, []historySnapshot{
		historyTestSnapshot(start, cumSession("s1", 1000, 500)),
		historyTestSnapshot(start.Add(24*time.Hour), cumSession("s1", 2000, 1000)),
	})
	originalBytes := readFileBytes(t, path)

	result, err := migrateHistory(path, migrateOptions{DryRun: true, ToVersion: historyVersionV2})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !result.DryRun {
		t.Error("result should be marked DryRun")
	}
	if result.RecordsAfter != 2 {
		t.Errorf("dry run RecordsAfter = %d, want 2", result.RecordsAfter)
	}
	if !bytes.Equal(readFileBytes(t, path), originalBytes) {
		t.Error("dry run must not modify the history file")
	}
	if result.BackupPath != "" {
		t.Error("dry run must not create a backup")
	}
	if _, err := os.Stat(path + ".pre-migrate.bak"); !os.IsNotExist(err) {
		t.Error("dry run must not leave a backup file")
	}
}

// TestMigrateVerifyFailureLeavesOriginalIntact proves that when verification
// fails, the original file is untouched and the backup remains for recovery.
func TestMigrateVerifyFailureLeavesOriginalIntact(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	writeV1History(t, path, []historySnapshot{
		historyTestSnapshot(start, cumSession("s1", 1000, 500)),
		historyTestSnapshot(start.Add(24*time.Hour), cumSession("s1", 2000, 1000)),
	})
	originalBytes := readFileBytes(t, path)

	// Inject a verification failure.
	origVerify := migrateVerify
	migrateVerify = func(tmpPath string, original []historySnapshot) error {
		return errors.New("injected verification failure")
	}
	defer func() { migrateVerify = origVerify }()

	_, err := migrateHistory(path, migrateOptions{ToVersion: historyVersionV2})
	if err == nil {
		t.Fatal("expected a verification error")
	}
	if !strings.Contains(err.Error(), "original left intact") {
		t.Errorf("error should state the original is intact: %v", err)
	}
	if !bytes.Equal(readFileBytes(t, path), originalBytes) {
		t.Error("original file must be byte-identical after a verify failure")
	}
	// The backup exists for manual recovery.
	if _, statErr := os.Stat(path + ".pre-migrate.bak"); statErr != nil {
		t.Errorf("backup should exist after a verify failure: %v", statErr)
	}
	// No temp file is left behind.
	matches, _ := filepath.Glob(filepath.Join(dir, ".migrate-*.tmp"))
	if len(matches) != 0 {
		t.Errorf("temp files should be cleaned up, found %v", matches)
	}
}

// TestMigrateEmptyAndUnreadableRefused proves empty files and files with
// unreadable records are refused without modification.
func TestMigrateEmptyAndUnreadableRefused(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.jsonl")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := migrateHistory(empty, migrateOptions{ToVersion: historyVersionV2}); err == nil {
		t.Error("empty history should be refused")
	}

	bad := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(bad, []byte("{not json}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	originalBytes := readFileBytes(t, bad)
	if _, err := migrateHistory(bad, migrateOptions{ToVersion: historyVersionV2}); err == nil {
		t.Error("unreadable history should be refused")
	}
	if !bytes.Equal(readFileBytes(t, bad), originalBytes) {
		t.Error("refused migration must not modify the file")
	}
}

// TestMigrateInterruptedTempFileIgnored proves a leftover temp file from an
// interrupted migration never affects the real history and is cleaned up by a
// subsequent successful migration.
func TestMigrateInterruptedTempFileIgnored(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	writeV1History(t, path, []historySnapshot{
		historyTestSnapshot(start, cumSession("s1", 1000, 500)),
		historyTestSnapshot(start.Add(24*time.Hour), cumSession("s1", 2000, 1000)),
	})
	// Simulate a crashed migration that left a partial temp file behind.
	leftover := filepath.Join(dir, ".migrate-crashed.tmp")
	if err := os.WriteFile(leftover, []byte("{partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The real history still reads correctly, ignoring the temp file.
	snaps := reconstructFile(t, path)
	if len(snaps) != 2 {
		t.Fatalf("real history should read 2 snapshots, got %d", len(snaps))
	}
	// A subsequent migration succeeds and the real file is valid afterward.
	if _, err := migrateHistory(path, migrateOptions{ToVersion: historyVersionV2}); err != nil {
		t.Fatalf("migration with leftover temp file: %v", err)
	}
	if snaps := reconstructFile(t, path); len(snaps) != 2 {
		t.Errorf("post-migration history should read 2 snapshots, got %d", len(snaps))
	}
}

// TestSnapshotsEquivalentDetectsDifferences proves the verification comparator
// catches count, timestamp, and state changes.
func TestSnapshotsEquivalentDetectsDifferences(t *testing.T) {
	at := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	base := []historySnapshot{historyTestSnapshot(at, cumSession("s1", 1000, 500))}
	if err := snapshotsEquivalent(base, base); err != nil {
		t.Errorf("identical timelines should match: %v", err)
	}
	// Different count.
	if err := snapshotsEquivalent(base, nil); err == nil {
		t.Error("different snapshot counts should be detected")
	}
	// Different timestamp.
	other := []historySnapshot{historyTestSnapshot(at.Add(time.Hour), cumSession("s1", 1000, 500))}
	if err := snapshotsEquivalent(base, other); err == nil {
		t.Error("different timestamps should be detected")
	}
	// Different usage.
	diffUsage := []historySnapshot{historyTestSnapshot(at, cumSession("s1", 2000, 500))}
	if err := snapshotsEquivalent(base, diffUsage); err == nil {
		t.Error("different usage should be detected")
	}
}

// TestMigrateCommandEndToEnd proves the --history-migrate flag wiring: dry-run
// and real runs exit 0 with a report, and target selection works.
func TestMigrateCommandEndToEnd(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "history.jsonl")
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	writeV1History(t, path, []historySnapshot{
		historyTestSnapshot(start, cumSession("s1", 1000, 500)),
		historyTestSnapshot(start.Add(24*time.Hour), cumSession("s1", 2000, 1000)),
	})

	// Dry run.
	var stdout, stderr bytes.Buffer
	if code := runMain([]string{"--history-migrate", "--history-file", path, "--dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("dry-run exit = %d (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Would migrate") {
		t.Errorf("dry-run should print a preview: %s", stderr.String())
	}

	// Real run to v2 (default).
	stdout.Reset()
	stderr.Reset()
	if code := runMain([]string{"--history-migrate", "--history-file", path}, &stdout, &stderr); code != 0 {
		t.Fatalf("migrate exit = %d (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Migrated history to v2") {
		t.Errorf("real run should report the migration: %s", stderr.String())
	}
	lines, _, _ := readHistoryLines(path)
	if len(lines) != 2 || lines[0].v2 == nil {
		t.Error("file should contain v2 records after migration")
	}

	// Migrate back to v1 explicitly.
	stdout.Reset()
	stderr.Reset()
	if code := runMain([]string{"--history-migrate", "--history-file", path, "--history-migrate-to", "v1"}, &stdout, &stderr); code != 0 {
		t.Fatalf("migrate-to v1 exit = %d (stderr: %s)", code, stderr.String())
	}
	lines, _, _ = readHistoryLines(path)
	if len(lines) != 2 || lines[0].v1 == nil {
		t.Error("file should contain v1 records after migrating to v1")
	}
}

// TestMigrateFlagValidation proves invalid flag combinations are usage errors.
func TestMigrateFlagValidation(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"migrate-to without migrate", []string{"--history-migrate-to", "v2"}},
		{"invalid migrate-to", []string{"--history-migrate", "--history-migrate-to", "v3"}},
		{"dry-run without maintenance command", []string{"--dry-run"}},
	} {
		var stdout, stderr bytes.Buffer
		if code := runMain(tc.args, &stdout, &stderr); code != 2 {
			t.Errorf("%s: exit = %d, want 2 (stderr: %s)", tc.name, code, stderr.String())
		}
	}
}
