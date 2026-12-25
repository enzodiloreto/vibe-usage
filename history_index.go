package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// A rebuildable sidecar index makes steady-state appends independent of the
// total archive length and provides O(1) history metadata. It stores the byte
// offset of the latest full-state record (the replay anchor), the delta-chain
// length, a bounded list of recent anchors for windowed reads, and headline
// metadata. The index is always validated against the history file size; a
// missing, corrupt, or stale index is rebuilt from the source records, so it
// is a cache, never a source of truth.

const (
	historyIndexVersion = 2
	// maxIndexedAnchors bounds the remembered checkpoint offsets used to seek
	// windowed reads without scanning the whole file.
	maxIndexedAnchors = 256
)

// anchorPoint marks a full-state record (v1 snapshot or v2 checkpoint) that
// can anchor a bounded replay.
type anchorPoint struct {
	Offset int64     `json:"offset"`
	At     time.Time `json:"at"`
	Seq    int64     `json:"seq"`
}

// historyIndex is the sidecar cache for one history file.
type historyIndex struct {
	Version         int           `json:"version"`
	FileSize        int64         `json:"file_size"` // history file size when written
	TotalRecords    int           `json:"total_records"`
	FirstRecordedAt time.Time     `json:"first_recorded_at"`
	LastRecordedAt  time.Time     `json:"last_recorded_at"`
	LastSeq         int64         `json:"last_seq"`
	AnchorOffset    int64         `json:"anchor_offset"` // latest full-state record
	AnchorSeq       int64         `json:"anchor_seq"`
	DeltaChain      int           `json:"delta_chain"` // records after the anchor
	Anchors         []anchorPoint `json:"anchors,omitempty"`
	// MigratedFromDelta records whether any record was imported from the legacy
	// delta state, so O(1) metadata reads can report it without a full scan.
	MigratedFromDelta bool `json:"migrated_from_delta,omitempty"`
}

func historyIndexPath(historyPath string) string {
	return historyPath + ".idx"
}

// loadHistoryIndex reads and validates the sidecar index. It returns nil (no
// error) when the index is missing, corrupt, or stale so the caller rebuilds
// it from the source records.
func loadHistoryIndex(historyPath string, currentSize int64) *historyIndex {
	data, err := os.ReadFile(historyIndexPath(historyPath))
	if err != nil {
		return nil
	}
	var idx historyIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil
	}
	if idx.Version != historyIndexVersion {
		return nil
	}
	// Validate against the source file: a size mismatch means the history was
	// appended, truncated, replaced, or rotated after the index was written.
	if idx.FileSize != currentSize {
		return nil
	}
	if idx.AnchorOffset < 0 || idx.AnchorOffset > currentSize {
		return nil
	}
	return &idx
}

// saveHistoryIndex atomically writes the sidecar index.
func saveHistoryIndex(historyPath string, idx *historyIndex) error {
	data, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	path := historyIndexPath(historyPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// replayFromAnchor seeks to offset and replays records to the end of the file,
// returning the reconstructed cumulative state, the last sequence number, the
// number of records replayed, and the last timestamp. The work is bounded by
// the delta chain when offset points at the latest anchor.
func replayFromAnchor(path string, offset int64) (state map[string]Session, lastSeq int64, replayed int, lastAt time.Time, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, 0, time.Time{}, err
	}
	defer file.Close()
	if _, err := file.Seek(offset, 0); err != nil {
		return nil, 0, 0, time.Time{}, fmt.Errorf("seek history anchor: %w", err)
	}
	st := &reconstructedState{sessions: make(map[string]Session)}
	reader := bufio.NewReaderSize(file, 64*1024)
	for {
		line, tooLong, readErr := readHistoryLogicalLine(reader)
		if tooLong {
			// Skip oversized records; they cannot be replayed safely.
		} else if len(bytes.TrimSpace(line)) > 0 {
			parsed := parseHistoryLine(bytes.TrimSpace(line), offset)
			if parsed.warn == "" {
				if parsed.v1 != nil {
					st.at = parsed.v1.RecordedAt
					st.sessions = make(map[string]Session, len(parsed.v1.Sessions))
					for _, s := range parsed.v1.Sessions {
						st.sessions[s.ID] = s
					}
				} else if parsed.v2 != nil {
					st.applyV2(parsed.v2)
					lastSeq = parsed.v2.Seq
				}
				replayed++
			}
		}
		offset += int64(len(line))
		if readErr != nil {
			break
		}
	}
	return st.sessions, lastSeq, replayed, st.at, nil
}

// rebuildHistoryIndex scans the source records to reconstruct the index and
// the latest cumulative state. It is the recovery path for a missing, corrupt,
// or stale sidecar and runs only when the cache cannot be trusted.
func rebuildHistoryIndex(historyPath string) (*historyIndex, map[string]Session, error) {
	lines, _, err := readHistoryLines(historyPath)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(historyPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	var size int64
	if info != nil {
		size = info.Size()
	}
	idx := &historyIndex{Version: historyIndexVersion, FileSize: size}
	st := &reconstructedState{sessions: make(map[string]Session)}
	// Track byte offsets by re-reading lengths; readHistoryLines records them.
	for i := range lines {
		line := &lines[i]
		at, full := lineTimeAndFull(line)
		var seq int64
		if line.v2 != nil {
			seq = line.v2.Seq
			st.applyV2(line.v2)
			if line.v2.MigratedFromDelta {
				idx.MigratedFromDelta = true
			}
		} else if line.v1 != nil {
			st.at = line.v1.RecordedAt
			st.sessions = make(map[string]Session, len(line.v1.Sessions))
			for _, s := range line.v1.Sessions {
				st.sessions[s.ID] = s
			}
			if line.v1.MigratedFromDelta {
				idx.MigratedFromDelta = true
			}
			seq = 0
		}
		idx.TotalRecords++
		if idx.TotalRecords == 1 {
			idx.FirstRecordedAt = at
		}
		idx.LastRecordedAt = at
		if line.v2 != nil {
			idx.LastSeq = seq
		}
		if full {
			idx.AnchorOffset = line.offset
			idx.AnchorSeq = seq
			idx.DeltaChain = 0
			idx.Anchors = appendAnchor(idx.Anchors, anchorPoint{Offset: line.offset, At: at, Seq: seq})
		} else {
			idx.DeltaChain++
		}
	}
	return idx, st.sessions, nil
}

// appendAnchor adds an anchor, keeping only the most recent maxIndexedAnchors.
func appendAnchor(anchors []anchorPoint, a anchorPoint) []anchorPoint {
	anchors = append(anchors, a)
	if len(anchors) > maxIndexedAnchors {
		anchors = anchors[len(anchors)-maxIndexedAnchors:]
	}
	return anchors
}

// appendOutcome is the result of a bounded history append. It carries metadata
// and warnings but not the full timeline, which callers read separately.
type appendOutcome struct {
	RecordType string
	Seq        int64
	Checkpoint bool
	Warnings   []string
	Notices    []string
	Info       HistoryInfo
}

// appendHistoryRecord appends one incremental record using the sidecar index
// so the work is bounded by the delta chain, not the archive length. It
// returns metadata only; callers read the timeline they need separately.
func appendHistoryRecord(path, legacyPath string, sessions []Session, now time.Time) (appendOutcome, error) {
	var outcome appendOutcome
	if path == "" {
		return outcome, errors.New("history file path is empty")
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return outcome, fmt.Errorf("resolve history path: %w", err)
	}
	absolutePath = filepath.Clean(absolutePath)
	if legacyPath != "" {
		if absoluteLegacy, legacyErr := filepath.Abs(legacyPath); legacyErr == nil && filepath.Clean(absoluteLegacy) == absolutePath {
			return outcome, errors.New("history file and delta state file must be different")
		}
	}

	unlock, err := lockHistory(absolutePath)
	if err != nil {
		return outcome, err
	}
	defer unlock()

	repairWarning, err := repairHistoryTail(absolutePath)
	if err != nil {
		return outcome, err
	}
	if repairWarning != "" {
		outcome.Warnings = append(outcome.Warnings, repairWarning)
	}

	fileInfo, statErr := os.Stat(absolutePath)
	var currentSize int64
	if statErr == nil {
		currentSize = fileInfo.Size()
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return outcome, statErr
	}

	// Load or rebuild the index, and reconstruct the previous cumulative state
	// with a bounded replay from the latest anchor.
	idx := loadHistoryIndex(absolutePath, currentSize)
	var prev map[string]Session
	if idx == nil {
		idx, prev, err = rebuildHistoryIndex(absolutePath)
		if err != nil {
			return outcome, err
		}
	} else if idx.TotalRecords > 0 {
		prev, _, _, _, err = replayFromAnchor(absolutePath, idx.AnchorOffset)
		if err != nil {
			// The anchor could not be replayed; fall back to a full rebuild.
			idx, prev, err = rebuildHistoryIndex(absolutePath)
			if err != nil {
				return outcome, err
			}
		}
	}

	// Import a legacy delta state as the first baseline checkpoint.
	if idx.TotalRecords == 0 && legacyPath != "" {
		state, loadErr := loadDeltaState(legacyPath)
		switch {
		case loadErr != nil:
			outcome.Warnings = append(outcome.Warnings, fmt.Sprintf("could not migrate delta state %s: %v", legacyPath, loadErr))
		case state != nil && state.SavedAt.IsZero():
			outcome.Warnings = append(outcome.Warnings, fmt.Sprintf("could not migrate delta state %s: missing saved_at timestamp", legacyPath))
		case state != nil && state.SavedAt.After(now):
			outcome.Warnings = append(outcome.Warnings, fmt.Sprintf("could not migrate delta state %s: baseline %s is after the current snapshot %s", legacyPath, state.SavedAt.Format(time.RFC3339), now.Format(time.RFC3339)))
		case state != nil:
			baseline := historySnapshotFromDelta(state, sessions)
			record := &historyRecordV2{Version: historyVersionV2, Type: historyRecordCheckpoint, RecordedAt: baseline.RecordedAt, Seq: 1, MigratedFromDelta: true, Sessions: baseline.Sessions}
			data, encodeErr := encodeV2Record(record)
			if encodeErr != nil {
				return outcome, encodeErr
			}
			if err := appendHistoryLine(absolutePath, data); err != nil {
				return outcome, err
			}
			idx.TotalRecords = 1
			idx.FirstRecordedAt = baseline.RecordedAt
			idx.LastRecordedAt = baseline.RecordedAt
			idx.LastSeq = 1
			idx.AnchorOffset = currentSize
			idx.AnchorSeq = 1
			idx.DeltaChain = 0
			idx.MigratedFromDelta = true
			idx.Anchors = appendAnchor(idx.Anchors, anchorPoint{Offset: currentSize, At: baseline.RecordedAt, Seq: 1})
			currentSize += int64(len(data))
			prev = make(map[string]Session, len(baseline.Sessions))
			for _, s := range baseline.Sessions {
				prev[s.ID] = s
			}
			outcome.Notices = append(outcome.Notices, fmt.Sprintf("migrated delta state %s as the history baseline at %s", legacyPath, state.SavedAt.Format(time.RFC3339)))
		}
	}

	// Reject stale appends: never write a record older than the latest.
	if idx.TotalRecords > 0 && now.Before(idx.LastRecordedAt) {
		outcome.Warnings = append(outcome.Warnings, fmt.Sprintf("skip stale history snapshot at %s: latest appended snapshot is %s", now.Format(time.RFC3339), idx.LastRecordedAt.Format(time.RFC3339)))
		outcome.Info = historyInfoFromIndex(absolutePath, idx)
		return outcome, nil
	}

	// The first record is always a full checkpoint; afterwards a checkpoint is
	// written whenever the delta chain reaches the policy bound, keeping replay
	// work independent of the archive length.
	forceCheckpoint := idx.TotalRecords == 0 || idx.DeltaChain >= checkpointEveryDeltas
	record := buildV2Record(prev, sessions, now, idx.LastSeq+1, forceCheckpoint, false)
	data, err := encodeV2Record(record)
	if err != nil {
		return outcome, err
	}
	recordOffset := currentSize
	if err := appendHistoryLine(absolutePath, data); err != nil {
		return outcome, err
	}

	// Update the index to reflect the appended record.
	idx.TotalRecords++
	idx.LastRecordedAt = record.RecordedAt
	idx.LastSeq = record.Seq
	idx.FileSize = recordOffset + int64(len(data))
	if idx.TotalRecords == 1 {
		idx.FirstRecordedAt = record.RecordedAt
	}
	if record.Type == historyRecordCheckpoint {
		idx.AnchorOffset = recordOffset
		idx.AnchorSeq = record.Seq
		idx.DeltaChain = 0
		idx.Anchors = appendAnchor(idx.Anchors, anchorPoint{Offset: recordOffset, At: record.RecordedAt, Seq: record.Seq})
	} else {
		idx.DeltaChain++
	}
	if err := saveHistoryIndex(absolutePath, idx); err != nil {
		outcome.Warnings = append(outcome.Warnings, fmt.Sprintf("could not write history index: %v", err))
	}

	outcome.RecordType = record.Type
	outcome.Seq = record.Seq
	outcome.Checkpoint = record.Type == historyRecordCheckpoint
	outcome.Info = historyInfoFromIndex(absolutePath, idx)
	return outcome, nil
}

// historyInfoFromIndex builds HistoryInfo from the sidecar metadata in O(1).
func historyInfoFromIndex(path string, idx *historyIndex) HistoryInfo {
	info := HistoryInfo{Path: path, Snapshots: idx.TotalRecords, BaselineOnly: idx.TotalRecords == 1, MigratedFromDelta: idx.MigratedFromDelta}
	if idx.TotalRecords > 0 {
		first := idx.FirstRecordedAt
		last := idx.LastRecordedAt
		info.StartedAt = &first
		info.LatestAt = &last
	}
	return info
}

// readHistoryTimelineBounded reads the reconstructed snapshot timeline, seeking
// past an unrelated prefix when a trusted sidecar index provides a full-state
// anchor at or before `since` (B1). A recent window then reads only from the
// anchor forward instead of scanning the whole archive. When the index is
// missing, stale, or fails validation, it falls back to a full read so correctness
// never depends on the cache. A zero `since` always reads fully.
func readHistoryTimelineBounded(path string, since time.Time) ([]historySnapshot, []string, error) {
	fullRead := func() ([]historySnapshot, []string, error) {
		lines, warnings, err := readHistoryLines(path)
		if err != nil {
			return nil, warnings, err
		}
		return reconstructSnapshots(lines, since), warnings, nil
	}
	if since.IsZero() {
		return fullRead()
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	idx := loadHistoryIndex(path, info.Size())
	if idx == nil || len(idx.Anchors) == 0 {
		return fullRead()
	}
	// Find the latest full-state anchor at or before `since`.
	anchorIdx := -1
	for i := len(idx.Anchors) - 1; i >= 0; i-- {
		if !idx.Anchors[i].At.After(since) {
			anchorIdx = i
			break
		}
	}
	if anchorIdx < 0 {
		// The window reaches before the first checkpoint; a full read is
		// required to build the baseline.
		return fullRead()
	}
	anchor := idx.Anchors[anchorIdx]
	if anchor.Offset < 0 || anchor.Offset >= info.Size() {
		return fullRead() // damaged offset
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	if _, err := file.Seek(anchor.Offset, io.SeekStart); err != nil {
		return fullRead()
	}
	lines, warnings, err := readHistoryLinesFromFile(file, path, anchor.Offset)
	if err != nil {
		return nil, warnings, err
	}
	// Validate the anchor beyond byte length: the record at the offset must be
	// a full-state record whose timestamp matches the indexed anchor, so a
	// same-size rotation or replacement cannot silently mislead the seek.
	if len(lines) == 0 {
		return fullRead()
	}
	at, full := lineTimeAndFull(&lines[0])
	if !full || !at.Equal(anchor.At) {
		return fullRead() // stale or mismatched index; never trust it
	}
	return reconstructSnapshots(lines, since), warnings, nil
}

// readHistoryMeta returns headline history metadata in O(1) using the sidecar
// index, rebuilding it from the source records when the cache is untrusted.
func readHistoryMeta(path string) (HistoryInfo, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return HistoryInfo{}, err
	}
	absolutePath = filepath.Clean(absolutePath)
	fileInfo, err := os.Stat(absolutePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return HistoryInfo{Path: absolutePath}, nil
		}
		return HistoryInfo{}, err
	}
	if idx := loadHistoryIndex(absolutePath, fileInfo.Size()); idx != nil {
		return historyInfoFromIndex(absolutePath, idx), nil
	}
	idx, _, err := rebuildHistoryIndex(absolutePath)
	if err != nil {
		return HistoryInfo{}, err
	}
	_ = saveHistoryIndex(absolutePath, idx)
	return historyInfoFromIndex(absolutePath, idx), nil
}
