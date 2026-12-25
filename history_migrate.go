package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// History format migration rewrites a history file between version 1 (full
// snapshots) and version 2 (incremental checkpoint/delta/marker records).
// Both formats represent the same cumulative timeline, so migration
// reconstructs that timeline and re-encodes it in the target version. The
// operation is explicit and opt-in, with a dry-run preview, a backup of the
// original, verification that the replacement reconstructs the identical
// timeline, and an atomic rename so an interrupted migration never corrupts
// the original.

// migrateOptions configures one history format migration.
type migrateOptions struct {
	DryRun    bool
	ToVersion int // historyVersion (1) or historyVersionV2 (2)
}

// migrateResult describes what a migration would do or did.
type migrateResult struct {
	DryRun        bool
	ToVersion     int
	RecordsBefore int
	RecordsAfter  int
	BytesBefore   int64
	BytesAfter    int64
	V1Records     int // version 1 records in the source
	V2Records     int // version 2 records in the source
	BackupPath    string
}

// sessionsByID indexes sessions by ID for delta encoding and verification.
func sessionsByID(sessions []Session) map[string]Session {
	m := make(map[string]Session, len(sessions))
	for _, s := range sessions {
		m[s.ID] = s
	}
	return m
}

// migrateHistory rewrites the history file into the target record version. In
// dry-run mode it only reports the change. Otherwise it backs up the original,
// writes the replacement to a temporary file, verifies the replacement
// reconstructs the same timeline, and atomically renames it into place. On any
// failure before the rename the original is left untouched; the backup remains
// for manual recovery.
func migrateHistory(path string, opts migrateOptions) (migrateResult, error) {
	var result migrateResult
	result.DryRun = opts.DryRun
	result.ToVersion = opts.ToVersion
	if opts.ToVersion != historyVersion && opts.ToVersion != historyVersionV2 {
		return result, fmt.Errorf("unsupported target version %d (want %d or %d)", opts.ToVersion, historyVersion, historyVersionV2)
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return result, fmt.Errorf("resolve history path: %w", err)
	}
	absolutePath = filepath.Clean(absolutePath)

	unlock, err := lockHistory(absolutePath)
	if err != nil {
		return result, err
	}
	defer unlock()

	lines, warnings, err := readHistoryLines(absolutePath)
	if err != nil {
		return result, err
	}
	if len(warnings) > 0 {
		return result, fmt.Errorf("history has unreadable records; repair them before migrating: %s", warnings[0])
	}
	result.RecordsBefore = len(lines)
	if info, statErr := os.Stat(absolutePath); statErr == nil {
		result.BytesBefore = info.Size()
	}
	if len(lines) == 0 {
		return result, errors.New("history file is empty; nothing to migrate")
	}
	for i := range lines {
		if lines[i].v1 != nil {
			result.V1Records++
		} else if lines[i].v2 != nil {
			result.V2Records++
		}
	}

	// Reconstruct the cumulative timeline; it is the source of truth for both
	// re-encoding and verification.
	original := reconstructSnapshots(lines, time.Time{})

	// Re-encode every snapshot into the target version.
	var encoded [][]byte
	if opts.ToVersion == historyVersion {
		for _, snap := range original {
			data, err := json.Marshal(snap)
			if err != nil {
				return result, fmt.Errorf("encode v1 snapshot: %w", err)
			}
			encoded = append(encoded, append(data, '\n'))
		}
	} else {
		var prev map[string]Session
		for i, snap := range original {
			// The first record is always a full checkpoint; later records
			// delta-encode against the previous snapshot (or become markers on
			// idle ticks), preserving the incremental benefit of version 2.
			record := buildV2Record(prev, snap.Sessions, snap.RecordedAt, int64(i+1), i == 0, snap.MigratedFromDelta)
			data, err := encodeV2Record(record)
			if err != nil {
				return result, err
			}
			encoded = append(encoded, data)
			prev = sessionsByID(snap.Sessions)
		}
	}
	result.RecordsAfter = len(encoded)
	for _, data := range encoded {
		result.BytesAfter += int64(len(data))
	}

	if opts.DryRun {
		return result, nil
	}

	// Back up the original before replacing it, using a collision-safe path so
	// an earlier recovery copy is never overwritten.
	backupPath, err := createBackup(absolutePath, ".pre-migrate.bak")
	if err != nil {
		return result, fmt.Errorf("write backup: %w", err)
	}
	result.BackupPath = backupPath

	// Write the replacement to a temporary file, verify, then atomically rename.
	tmp, err := os.CreateTemp(filepath.Dir(absolutePath), ".migrate-*.tmp")
	if err != nil {
		return result, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	for _, data := range encoded {
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			return result, err
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return result, err
	}
	if err := tmp.Close(); err != nil {
		return result, err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return result, err
	}

	// Verify the replacement reconstructs the identical timeline before
	// switching. The original is untouched at this point, so a failure here is
	// a safe rollback; the backup remains for manual recovery. migrateVerify is
	// a variable so tests can inject a failure to prove the rollback path.
	if err := migrateVerify(tmpPath, original); err != nil {
		return result, fmt.Errorf("verify migration (original left intact; backup at %s): %w", backupPath, err)
	}

	if err := os.Rename(tmpPath, absolutePath); err != nil {
		return result, fmt.Errorf("replace history file: %w", err)
	}
	// The sidecar index is now stale; remove it so the next read rebuilds it.
	_ = os.Remove(historyIndexPath(absolutePath))
	return result, nil
}

// copyFile copies src to dst with owner-only permissions.
func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o600)
}

// collisionSafeBackupPath returns a backup path for src that does not already
// exist, so an earlier recovery copy is never overwritten. It tries
// src+suffix, then appends a numeric suffix ("...bak.1", "...bak.2", ...).
func collisionSafeBackupPath(src, suffix string) string {
	base := src + suffix
	if _, err := os.Stat(base); errors.Is(err, os.ErrNotExist) {
		return base
	}
	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s.%d", base, i)
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
	}
}

// createBackup writes a verified, owner-only, collision-safe recovery copy of
// src using the given suffix and returns its path. The copy is read back and
// compared byte-for-byte with the source before it is trusted.
func createBackup(src, suffix string) (string, error) {
	dst := collisionSafeBackupPath(src, suffix)
	if err := copyFile(src, dst); err != nil {
		return "", fmt.Errorf("write backup %s: %w", dst, err)
	}
	// Verify the backup matches the source before relying on it.
	srcData, err := os.ReadFile(src)
	if err != nil {
		return "", fmt.Errorf("read source for backup verification: %w", err)
	}
	bakData, err := os.ReadFile(dst)
	if err != nil {
		return "", fmt.Errorf("read backup for verification: %w", err)
	}
	if !bytes.Equal(srcData, bakData) {
		return "", fmt.Errorf("backup %s does not match the source; refusing to replace the original", dst)
	}
	return dst, nil
}

// verifyMigration reconstructs the replacement file and checks it reproduces
// the original timeline: same snapshot count, same timestamps, and the same
// per-session state (compared with sessionEqual, which ignores derived fields
// like cost that are not part of the recorded state).
//
// migrateVerify is the callable seam (a variable) so tests can inject a
// verification failure and prove the original is left intact.
var migrateVerify = verifyMigration

func verifyMigration(tmpPath string, original []historySnapshot) error {
	lines, warnings, err := readHistoryLines(tmpPath)
	if err != nil {
		return err
	}
	if len(warnings) > 0 {
		return fmt.Errorf("replacement has unreadable records: %s", warnings[0])
	}
	migrated := reconstructSnapshots(lines, time.Time{})
	return snapshotsEquivalent(original, migrated)
}

// snapshotsEquivalent reports whether two reconstructed timelines carry the
// same recorded state, returning a descriptive error on the first difference.
func snapshotsEquivalent(a, b []historySnapshot) error {
	if len(a) != len(b) {
		return fmt.Errorf("snapshot count changed: %d -> %d", len(a), len(b))
	}
	for i := range a {
		if !a[i].RecordedAt.Equal(b[i].RecordedAt) {
			return fmt.Errorf("snapshot %d timestamp changed: %s -> %s", i, a[i].RecordedAt.Format(time.RFC3339), b[i].RecordedAt.Format(time.RFC3339))
		}
		if len(a[i].Sessions) != len(b[i].Sessions) {
			return fmt.Errorf("snapshot %d session count changed: %d -> %d", i, len(a[i].Sessions), len(b[i].Sessions))
		}
		bByID := sessionsByID(b[i].Sessions)
		for _, sa := range a[i].Sessions {
			sb, ok := bByID[sa.ID]
			if !ok {
				return fmt.Errorf("snapshot %d is missing session %s", i, sa.ID)
			}
			if !sessionEqual(sa, sb) {
				return fmt.Errorf("snapshot %d session %s state changed", i, sa.ID)
			}
		}
	}
	return nil
}

// migrateHistoryString renders a human-readable migration preview or result.
func migrateHistoryString(result migrateResult) string {
	var b bytes.Buffer
	action := "Migrated"
	if result.DryRun {
		action = "Would migrate"
	}
	fmt.Fprintf(&b, "%s history to v%d: %d -> %d records, %d -> %d bytes (source: %d v1, %d v2)",
		action, result.ToVersion, result.RecordsBefore, result.RecordsAfter, result.BytesBefore, result.BytesAfter, result.V1Records, result.V2Records)
	if result.BackupPath != "" {
		fmt.Fprintf(&b, "; backup at %s (to roll back, stop writers and copy it back over the history file)", result.BackupPath)
	}
	return b.String()
}
