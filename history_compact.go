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

// Compaction and retention rewrite the history file to reclaim space and to
// bound its growth. Both are explicit, opt-in operations with a dry-run
// preview; nothing is discarded unless the caller confirms. The retained file
// always starts from a materialized full checkpoint at the cutoff so the
// remaining timeline stays self-contained, with last-seen counters and
// coverage metadata preserved.

// compactOptions configures one compaction pass.
type compactOptions struct {
	DryRun      bool      // preview only; never writes
	RetainAfter time.Time // discard records recorded before this; zero disables time retention
	MaxRecords  int       // keep at most this many recent records; zero disables count retention
}

// compactResult describes what a compaction pass would do or did.
type compactResult struct {
	DryRun           bool
	Cutoff           time.Time
	RecordsBefore    int
	RecordsAfter     int
	BytesBefore      int64
	BytesAfter       int64
	ReclaimableBytes int64
	CheckpointAt     time.Time // materialized starting checkpoint of the retained file
	RetainedFrom     time.Time // oldest retained record timestamp
	BackupPath       string    // recovery copy created before replacement (empty on dry run)
	Warnings         []string  // source warnings surfaced by a dry run
}

// compactHistory applies retention and rewrites the history file. In dry-run
// mode it only reports the cutoff, affected records and reclaimable space. The
// replacement is written to a temporary file, verified by reconstructing its
// timeline, and atomically renamed into place, so an interrupted compaction
// leaves the original untouched.
func compactHistory(path string, opts compactOptions) (compactResult, error) {
	var result compactResult
	result.DryRun = opts.DryRun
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
	// Abort on any source warning: rewriting past a malformed, oversized, or
	// unsupported record would silently discard data. The original is left
	// byte-for-byte intact and the warning names the record for repair (A4).
	if len(warnings) > 0 {
		return result, fmt.Errorf("history has unreadable records; repair them before compacting (original left unchanged): %s", warnings[0])
	}
	result.Warnings = warnings
	result.RecordsBefore = len(lines)
	if info, statErr := os.Stat(absolutePath); statErr == nil {
		result.BytesBefore = info.Size()
	}
	if len(lines) == 0 {
		return result, errors.New("history file is empty; nothing to compact")
	}

	// Determine the cutoff: the earliest record to retain. Time-based and
	// count-based retention combine by keeping the more recent cutoff.
	cutoff := opts.RetainAfter
	if opts.MaxRecords > 0 && len(lines) > opts.MaxRecords {
		countCutoff := lines[len(lines)-opts.MaxRecords]
		countCutoffAt, _ := lineTimeAndFull(&countCutoff)
		if cutoff.IsZero() || countCutoffAt.After(cutoff) {
			cutoff = countCutoffAt
		}
	}
	result.Cutoff = cutoff

	// Split records into discarded (before cutoff) and retained (at/after).
	// The retained set must begin with a full-state record; if the first
	// retained record is a delta, the state at the cutoff is materialized into
	// a checkpoint below.
	retainFrom := 0
	for i := range lines {
		at, _ := lineTimeAndFull(&lines[i])
		if !at.Before(cutoff) {
			retainFrom = i
			break
		}
		retainFrom = i + 1
	}
	if retainFrom >= len(lines) {
		retainFrom = len(lines) - 1 // always retain at least the latest record
	}

	// Reconstruct the state at the cutoff to materialize a starting checkpoint
	// that preserves last-seen counters and coverage metadata.
	baseline := reconstructSnapshots(lines[:retainFrom+1], time.Time{})
	var checkpointAt time.Time
	var checkpointSessions []Session
	if len(baseline) > 0 {
		last := baseline[len(baseline)-1]
		checkpointAt = last.RecordedAt
		checkpointSessions = last.Sessions
	}

	// Build the retained record list: a materialized checkpoint at the cutoff
	// followed by every record strictly after the cutoff.
	var retained [][]byte
	if !cutoff.IsZero() && retainFrom < len(lines) {
		seq := int64(1)
		if len(lines) > 0 && lines[len(lines)-1].v2 != nil {
			seq = lines[len(lines)-1].v2.Seq
		}
		checkpoint := &historyRecordV2{
			Version:    historyVersionV2,
			Type:       historyRecordCheckpoint,
			RecordedAt: checkpointAt,
			Seq:        seq,
			Sessions:   checkpointSessions,
		}
		data, encodeErr := encodeV2Record(checkpoint)
		if encodeErr != nil {
			return result, encodeErr
		}
		retained = append(retained, data)
		result.CheckpointAt = checkpointAt
		// Retain records strictly after the checkpoint timestamp.
		for i := retainFrom; i < len(lines); i++ {
			at, _ := lineTimeAndFull(&lines[i])
			if at.After(checkpointAt) {
				retained = append(retained, marshalParsedLine(&lines[i]))
			}
		}
	} else {
		for i := retainFrom; i < len(lines); i++ {
			retained = append(retained, marshalParsedLine(&lines[i]))
		}
		if len(retained) > 0 {
			at, _ := lineTimeAndFull(&lines[retainFrom])
			result.RetainedFrom = at
		}
	}

	result.RecordsAfter = len(retained)
	for _, data := range retained {
		result.BytesAfter += int64(len(data))
	}
	result.ReclaimableBytes = result.BytesBefore - result.BytesAfter
	if result.ReclaimableBytes < 0 {
		result.ReclaimableBytes = 0
	}

	if opts.DryRun {
		return result, nil
	}

	// Write the replacement to a temporary file, verify it reconstructs, then
	// atomically rename it over the original.
	tmp, err := os.CreateTemp(filepath.Dir(absolutePath), ".compact-*.tmp")
	if err != nil {
		return result, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	for _, data := range retained {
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

	// Verify the replacement reconstructs a usable timeline before switching.
	verifySnapshots, verifyWarnings, err := readHistoryTimeline(tmpPath, time.Time{})
	if err != nil {
		return result, fmt.Errorf("verify compacted history: %w", err)
	}
	if len(verifyWarnings) > 0 {
		return result, fmt.Errorf("verify compacted history: %s", verifyWarnings[0])
	}
	if len(verifySnapshots) == 0 {
		return result, errors.New("verify compacted history: no usable records")
	}

	// A nonempty parseable file is insufficient proof: compare the retained
	// accounting state against the original. Compaction preserves every record
	// up to the latest, so the final reconstructed cumulative state (session
	// identity, counters, and migration metadata) must be identical (A4).
	originalSnapshots := reconstructSnapshots(lines, time.Time{})
	if len(originalSnapshots) > 0 {
		originalLatest := originalSnapshots[len(originalSnapshots)-1]
		verifyLatest := verifySnapshots[len(verifySnapshots)-1]
		if err := snapshotsEquivalent([]historySnapshot{originalLatest}, []historySnapshot{verifyLatest}); err != nil {
			return result, fmt.Errorf("verify compacted history: final state diverged from the original (original left unchanged): %w", err)
		}
		// The retained event totals over the kept window must match the
		// original's totals over the same window under a fixed price table.
		originalEvents, _ := makeHistoryEvents(originalSnapshots)
		verifyEvents, _ := makeHistoryEvents(verifySnapshots)
		if !historyEventsEquivalent(originalEvents, verifyEvents, result.CheckpointAt) {
			return result, errors.New("verify compacted history: retained event totals diverged from the original (original left unchanged)")
		}
	}

	// Create a verified, collision-safe recovery copy before replacing the
	// original, so a failed or mistaken compaction can always be rolled back.
	backupPath, err := createBackup(absolutePath, ".pre-compact.bak")
	if err != nil {
		return result, fmt.Errorf("write backup (original left unchanged): %w", err)
	}
	result.BackupPath = backupPath

	if err := os.Rename(tmpPath, absolutePath); err != nil {
		return result, fmt.Errorf("replace history file (backup at %s): %w", backupPath, err)
	}
	// The sidecar index is now stale; remove it so the next read rebuilds it.
	_ = os.Remove(historyIndexPath(absolutePath))
	return result, nil
}

// historyEventsEquivalent reports whether two event lists account for the same
// usage over the retained window (events ending strictly after cutoff; a zero
// cutoff compares all events). It compares aggregate token totals per field and
// the set of contributing session IDs, so a rewrite that dropped or double
// counted an interval is caught before the original is replaced.
func historyEventsEquivalent(original, retained []historyEvent, cutoff time.Time) bool {
	totals := func(events []historyEvent) (Usage, map[string]bool) {
		var sum Usage
		ids := make(map[string]bool)
		for _, ev := range events {
			if !cutoff.IsZero() && !ev.end.After(cutoff) {
				continue
			}
			sum = addHistoryUsage(sum, ev.session.Usage)
			ids[ev.session.ID] = true
		}
		return sum, ids
	}
	oSum, oIDs := totals(original)
	rSum, rIDs := totals(retained)
	if oSum != rSum {
		return false
	}
	if len(oIDs) != len(rIDs) {
		return false
	}
	for id := range oIDs {
		if !rIDs[id] {
			return false
		}
	}
	return true
}

// marshalParsedLine re-encodes a parsed line for the retained file.
func marshalParsedLine(line *parsedHistoryLine) []byte {
	var data []byte
	if line.v1 != nil {
		data, _ = json.Marshal(line.v1)
	} else if line.v2 != nil {
		data, _ = json.Marshal(line.v2)
	}
	return append(data, '\n')
}

// compactHistoryString renders a human-readable compaction preview or result,
// surfacing the backup location and recovery steps for a real run.
func compactHistoryString(result compactResult) string {
	var b bytes.Buffer
	action := "Compacted"
	if result.DryRun {
		action = "Would compact"
	}
	fmt.Fprintf(&b, "%s history: %d -> %d records, %d -> %d bytes (reclaimable %d bytes)",
		action, result.RecordsBefore, result.RecordsAfter, result.BytesBefore, result.BytesAfter, result.ReclaimableBytes)
	if !result.Cutoff.IsZero() {
		fmt.Fprintf(&b, "; cutoff %s", result.Cutoff.Format(time.RFC3339))
	}
	if !result.CheckpointAt.IsZero() {
		fmt.Fprintf(&b, "; starting checkpoint at %s", result.CheckpointAt.Format(time.RFC3339))
	}
	if !result.RetainedFrom.IsZero() {
		fmt.Fprintf(&b, "; retained from %s", result.RetainedFrom.Format(time.RFC3339))
	}
	if result.BackupPath != "" {
		fmt.Fprintf(&b, "; backup at %s (to roll back, stop writers and copy it back over the history file)", result.BackupPath)
	}
	return b.String()
}
