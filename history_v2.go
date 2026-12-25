package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"
)

// Version 2 history records are incremental: periodic full checkpoints with
// only the changed counters stored between them, plus lightweight markers that
// preserve time progression on idle ticks. Version 1 records (full snapshots)
// and version 2 records can be mixed in one file; readers reconstruct the full
// timeline from either. Older binaries only understand version 1 and skip
// version 2 records with a warning, so rolling back means restoring a pre-v2
// backup or compacting back to version 1 (see compactHistory).

const (
	historyVersionV2 = 2

	historyRecordCheckpoint = "checkpoint"
	historyRecordDelta      = "delta"
	historyRecordMarker     = "marker"

	// checkpointEveryDeltas bounds the delta chain between checkpoints so
	// steady-state appends replay a bounded number of records regardless of
	// the total archive length.
	checkpointEveryDeltas = 120
	// checkpointEveryBytes forces a checkpoint when the delta chain grows
	// large even if fewer than checkpointEveryDeltas records were written.
	checkpointEveryBytes = 4 << 20 // 4 MiB
)

// historyRecordV2 is one incremental history record.
type historyRecordV2 struct {
	Version           int       `json:"version"`
	Type              string    `json:"type"` // checkpoint, delta, or marker
	RecordedAt        time.Time `json:"recorded_at"`
	Seq               int64     `json:"seq"`
	MigratedFromDelta bool      `json:"migrated_from_delta,omitempty"`
	// checkpoint carries the full session state.
	Sessions []Session `json:"sessions,omitempty"`
	// delta carries only changed/new/returning sessions (full cumulative
	// state) and the IDs of sessions that are no longer present.
	Upserts map[string]Session `json:"upserts,omitempty"`
	Removed []string           `json:"removed,omitempty"`
}

// parsedHistoryLine is one decoded history line: exactly one of v1 or v2 is
// non-nil. offset is the byte offset of the line within the file, used by the
// rebuildable index.
type parsedHistoryLine struct {
	v1     *historySnapshot
	v2     *historyRecordV2
	offset int64
	warn   string // non-empty when the line was malformed or unsupported
}

// parseHistoryLine decodes one JSONL line into a v1 snapshot or a v2 record.
func parseHistoryLine(line []byte, offset int64) parsedHistoryLine {
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(line, &header); err != nil {
		return parsedHistoryLine{offset: offset, warn: fmt.Sprintf("invalid history record: %v", err)}
	}
	switch header.Version {
	case historyVersion:
		var snapshot historySnapshot
		if err := json.Unmarshal(line, &snapshot); err != nil {
			return parsedHistoryLine{offset: offset, warn: fmt.Sprintf("invalid history record: %v", err)}
		}
		if snapshot.RecordedAt.IsZero() {
			return parsedHistoryLine{offset: offset, warn: "history record has no recorded_at timestamp"}
		}
		if snapshot.Sessions == nil {
			snapshot.Sessions = []Session{}
		}
		return parsedHistoryLine{v1: &snapshot, offset: offset}
	case historyVersionV2:
		var record historyRecordV2
		if err := json.Unmarshal(line, &record); err != nil {
			return parsedHistoryLine{offset: offset, warn: fmt.Sprintf("invalid history record: %v", err)}
		}
		if record.RecordedAt.IsZero() {
			return parsedHistoryLine{offset: offset, warn: "history record has no recorded_at timestamp"}
		}
		switch record.Type {
		case historyRecordCheckpoint, historyRecordDelta, historyRecordMarker:
		default:
			return parsedHistoryLine{offset: offset, warn: fmt.Sprintf("unsupported history record type %q", record.Type)}
		}
		return parsedHistoryLine{v2: &record, offset: offset}
	default:
		return parsedHistoryLine{offset: offset, warn: fmt.Sprintf("unsupported history version %d", header.Version)}
	}
}

// readHistoryLines reads and parses every complete JSONL line, surfacing
// historyReadHook, when non-nil, observes the number of bytes read from a
// history file. It exists for benchmark and test instrumentation to prove that
// bounded reads skip an unrelated prefix (B1). Nil in production.
var historyReadHook func(bytes int64)

// malformed and oversized records as warnings while skipping them so one
// damaged line neither discards usable history nor blocks future appends.
func readHistoryLines(path string) ([]parsedHistoryLine, []string, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("read history %s: %w", path, err)
	}
	defer file.Close()
	return readHistoryLinesFromFile(file, path, 0)
}

// readHistoryLinesFromFile reads and parses complete JSONL lines from the
// current position of file, tracking absolute byte offsets from startOffset.
// It is the shared core for full and seek-based bounded reads.
func readHistoryLinesFromFile(file *os.File, path string, startOffset int64) ([]parsedHistoryLine, []string, error) {
	var lines []parsedHistoryLine
	var warnings []string
	offset := startOffset
	reader := bufio.NewReaderSize(file, 64*1024)
	for lineNumber := 1; ; lineNumber++ {
		line, tooLong, readErr := readHistoryLogicalLine(reader)
		if historyReadHook != nil {
			historyReadHook(int64(len(line)))
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			// A non-EOF read failure (I/O error, unreadable middle record)
			// must propagate: silently ending the scan here would truncate the
			// timeline and could let maintenance rewrite away unread data (A4).
			return nil, warnings, fmt.Errorf("read history %s at byte offset %d (record %d): %w; the source may be damaged — back it up and repair or restore before maintenance", path, offset, lineNumber, readErr)
		}
		if tooLong {
			warnings = append(warnings, fmt.Sprintf("%s:%d: history record exceeds %d bytes and was skipped", path, lineNumber, historyMaxLineBytes))
		} else {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				parsed := parseHistoryLine(trimmed, offset)
				if parsed.warn != "" {
					warnings = append(warnings, fmt.Sprintf("%s:%d: %s", path, lineNumber, parsed.warn))
				} else {
					lines = append(lines, parsed)
				}
			}
		}
		offset += int64(len(line))
		if readErr != nil {
			break // io.EOF: clean end of the scan
		}
	}
	return lines, warnings, nil
}

// reconstructedState is the cumulative session state at one point in time,
// built by replaying checkpoints and deltas.
type reconstructedState struct {
	at       time.Time
	seq      int64
	sessions map[string]Session
	migrated bool
}

// cloneState deep-copies the session map so later delta application cannot
// mutate a state that was already emitted as a snapshot.
func (s *reconstructedState) cloneState() map[string]Session {
	out := make(map[string]Session, len(s.sessions))
	for id, session := range s.sessions {
		out[id] = session
	}
	return out
}

// applyV2 folds one v2 record into the running state.
func (s *reconstructedState) applyV2(record *historyRecordV2) {
	s.at = record.RecordedAt
	s.seq = record.Seq
	if record.MigratedFromDelta {
		s.migrated = true
	}
	switch record.Type {
	case historyRecordCheckpoint:
		s.sessions = make(map[string]Session, len(record.Sessions))
		for _, session := range record.Sessions {
			s.sessions[session.ID] = session
		}
	case historyRecordDelta:
		if s.sessions == nil {
			s.sessions = make(map[string]Session)
		}
		for _, id := range record.Removed {
			delete(s.sessions, id)
		}
		for id, session := range record.Upserts {
			s.sessions[id] = session
		}
	case historyRecordMarker:
		// Idle tick: state is unchanged, only time progresses.
	}
}

// snapshotLocked converts the running state into a historySnapshot. The
// sessions are sorted by ID for deterministic output.
func (s *reconstructedState) snapshot() historySnapshot {
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	sessions := make([]Session, 0, len(ids))
	for _, id := range ids {
		sessions = append(sessions, s.sessions[id])
	}
	return historySnapshot{
		Version:           historyVersion,
		RecordedAt:        s.at,
		MigratedFromDelta: s.migrated,
		Sessions:          sessions,
	}
}

// reconstructSnapshots replays parsed lines into the full snapshot timeline,
// reusing the exact event-computation path that version 1 reports use. When
// since is non-zero, the result is the baseline snapshot at or before `since`
// followed by every snapshot recorded after `since`, so the first in-window
// delta is measured against the correct pre-window baseline. Replay starts
// from the latest full-state record (a v1 snapshot or a v2 checkpoint) at or
// before `since`, bounding windowed reads by the checkpoint interval plus the
// window instead of the whole archive.
func reconstructSnapshots(lines []parsedHistoryLine, since time.Time) []historySnapshot {
	// Find the latest full-state record index at or before `since` to bound
	// replay. Full-state records are v1 snapshots and v2 checkpoints.
	start := 0
	if !since.IsZero() {
		start = -1
		for i := range lines {
			at, full := lineTimeAndFull(&lines[i])
			if !full {
				continue
			}
			if !at.After(since) {
				start = i
			} else {
				break
			}
		}
		if start < 0 {
			// No full-state record at or before `since`; replay from the
			// beginning so early deltas still resolve against a baseline.
			start = 0
		}
	}

	state := &reconstructedState{sessions: make(map[string]Session)}
	var snapshots []historySnapshot
	var baseline *historySnapshot
	for i := start; i < len(lines); i++ {
		line := &lines[i]
		switch {
		case line.v1 != nil:
			state.at = line.v1.RecordedAt
			state.sessions = make(map[string]Session, len(line.v1.Sessions))
			for _, session := range line.v1.Sessions {
				state.sessions[session.ID] = session
			}
			if line.v1.MigratedFromDelta {
				state.migrated = true
			}
		case line.v2 != nil:
			state.applyV2(line.v2)
		}
		if since.IsZero() {
			snapshots = append(snapshots, state.snapshot())
			continue
		}
		snap := state.snapshot()
		if state.at.After(since) {
			snapshots = append(snapshots, snap)
		} else {
			// At or before the window: keep the latest as the baseline so the
			// first in-window delta is measured from the correct counters.
			baseline = &snap
		}
	}
	if baseline != nil {
		snapshots = append([]historySnapshot{*baseline}, snapshots...)
	}
	return snapshots
}

// lineTimeAndFull returns the record's timestamp and whether it is a
// full-state record (v1 snapshot or v2 checkpoint) that can anchor a replay.
func lineTimeAndFull(line *parsedHistoryLine) (time.Time, bool) {
	if line.v1 != nil {
		return line.v1.RecordedAt, true
	}
	if line.v2 != nil {
		return line.v2.RecordedAt, line.v2.Type == historyRecordCheckpoint
	}
	return time.Time{}, false
}

// latestReconciledState replays from the most recent full-state record to
// reconstruct the current cumulative state, the last sequence number, and the
// number of delta records since that checkpoint. The work is bounded by the
// checkpoint interval, not the archive length.
func latestReconciledState(lines []parsedHistoryLine) (state map[string]Session, lastSeq int64, deltaChain int, chainBytes int64, migrated bool, lastAt time.Time) {
	// Find the last full-state record.
	start := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if _, full := lineTimeAndFull(&lines[i]); full {
			start = i
			break
		}
	}
	if start < 0 {
		return nil, 0, 0, 0, false, time.Time{}
	}
	st := &reconstructedState{sessions: make(map[string]Session)}
	for i := start; i < len(lines); i++ {
		line := &lines[i]
		if line.v1 != nil {
			st.at = line.v1.RecordedAt
			st.sessions = make(map[string]Session, len(line.v1.Sessions))
			for _, session := range line.v1.Sessions {
				st.sessions[session.ID] = session
			}
			if line.v1.MigratedFromDelta {
				st.migrated = true
			}
			continue
		}
		if line.v2 != nil {
			if line.v2.Type == historyRecordDelta {
				deltaChain++
				chainBytes += int64(len(line.v2.Upserts)) * 256 // approximate
			}
			st.applyV2(line.v2)
			lastSeq = line.v2.Seq
		}
	}
	return st.sessions, lastSeq, deltaChain, chainBytes, st.migrated, st.at
}

// sessionEqual reports whether two stored sessions carry identical counters
// and report-relevant metadata. Context and cost are derived at report time
// and excluded from history records.
func sessionEqual(a, b Session) bool {
	return a.Usage == b.Usage &&
		a.Model == b.Model &&
		a.ModelInherited == b.ModelInherited &&
		a.WorkingDirectory == b.WorkingDirectory &&
		a.Title == b.Title &&
		a.Status == b.Status &&
		a.Archived == b.Archived &&
		a.ParentID == b.ParentID &&
		a.RootID == b.RootID
}

// buildV2Record computes the incremental record for one recorder tick by
// diffing the current sessions against the previous reconstructed state.
// Unchanged sessions are omitted entirely, so idle sessions generate no
// repeated full copies. forceCheckpoint writes a full checkpoint instead of a
// delta (used periodically and for the first record).
func buildV2Record(prev map[string]Session, current []Session, now time.Time, seq int64, forceCheckpoint bool, migrated bool) *historyRecordV2 {
	record := &historyRecordV2{
		Version:           historyVersionV2,
		RecordedAt:        now.UTC(),
		Seq:               seq,
		MigratedFromDelta: migrated,
	}
	if forceCheckpoint || prev == nil {
		record.Type = historyRecordCheckpoint
		record.Sessions = cloneHistorySessions(current)
		sort.Slice(record.Sessions, func(i, j int) bool { return record.Sessions[i].ID < record.Sessions[j].ID })
		return record
	}

	currentIDs := make(map[string]bool, len(current))
	upserts := make(map[string]Session)
	for _, session := range current {
		currentIDs[session.ID] = true
		stored := cloneHistorySessions([]Session{session})[0]
		prior, existed := prev[session.ID]
		if !existed || !sessionEqual(prior, stored) {
			upserts[session.ID] = stored
		}
	}
	var removed []string
	for id := range prev {
		if !currentIDs[id] {
			removed = append(removed, id)
		}
	}
	sort.Strings(removed)

	if len(upserts) == 0 && len(removed) == 0 {
		// Idle tick: a lightweight marker preserves time progression so
		// latest-delta and recorder status remain correct.
		record.Type = historyRecordMarker
		return record
	}
	record.Type = historyRecordDelta
	record.Upserts = upserts
	record.Removed = removed
	return record
}

// encodeV2Record serializes a v2 record as one JSONL line.
func encodeV2Record(record *historyRecordV2) ([]byte, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("encode history record: %w", err)
	}
	if len(data) > historyMaxLineBytes {
		return nil, fmt.Errorf("history record is %d bytes, exceeding the %d byte reader limit", len(data), historyMaxLineBytes)
	}
	return append(data, '\n'), nil
}
