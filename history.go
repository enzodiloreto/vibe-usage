package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	historyVersion        = 1
	historyLockTimeout    = 45 * time.Second
	historyLockStaleAfter = 30 * time.Second
	historyMaxLineBytes   = 64 * 1024 * 1024
)

// HistoryInfo describes the recorded history behind a report. Earlier usage
// is never inferred from the first cumulative-counter snapshot.
type HistoryInfo struct {
	Path                    string     `json:"path,omitempty"`
	StartedAt               *time.Time `json:"started_at,omitempty"`
	LatestAt                *time.Time `json:"latest_at,omitempty"`
	Snapshots               int        `json:"snapshots"`
	MigratedFromDelta       bool       `json:"migrated_from_delta,omitempty"`
	BaselineOnly            bool       `json:"baseline_only,omitempty"`
	RecordedDeltas          bool       `json:"recorded_deltas,omitempty"`
	EarlierUsageUnavailable bool       `json:"earlier_usage_unavailable,omitempty"`
}

// historySnapshot is one JSONL record. A single record contains all sessions
// observed at one point in time, so readers never combine half-written batches.
type historySnapshot struct {
	Version           int       `json:"version"`
	RecordedAt        time.Time `json:"recorded_at"`
	MigratedFromDelta bool      `json:"migrated_from_delta,omitempty"`
	Sessions          []Session `json:"sessions"`
}

type historyRecordResult struct {
	snapshots []historySnapshot
	info      HistoryInfo
	warnings  []string
	notices   []string
}

// historyEvent is the usage delta between consecutive sightings of a session
// (normally adjacent snapshots). The delta is assigned to the interval's
// ending snapshot when reports group by time.
type historyEvent struct {
	session Session
	start   time.Time
	end     time.Time
	pair    int
	reset   bool
}

var historyMutexes sync.Map

func historyMutex(path string) *sync.Mutex {
	mu, _ := historyMutexes.LoadOrStore(path, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

func newHistoryLockToken() string {
	var random [16]byte
	if _, err := rand.Read(random[:]); err == nil {
		return hex.EncodeToString(random[:])
	}
	return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
}

// removeHistoryLockIfOwner prevents a delayed release from removing a lock
// acquired by a newer writer after stale-lock recovery.
func removeHistoryLockIfOwner(path, token string) {
	data, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(data)) != token {
		return
	}
	_ = os.Remove(path)
}

// lockHistory serializes writers in this process and across processes. The
// lock file is deliberately separate from the append-only data file. A stale
// lock is recoverable after a crash, while the timeout prevents indefinite
// waits for a live writer.
func lockHistory(path string) (func(), error) {
	mu := historyMutex(path)
	mu.Lock()
	locked := false
	defer func() {
		if !locked {
			mu.Unlock()
		}
	}()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create history directory: %w", err)
	}
	lockPath := path + ".lock"
	deadline := time.Now().Add(historyLockTimeout)
	for {
		file, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			token := newHistoryLockToken()
			_, writeErr := fmt.Fprintln(file, token)
			closeErr := file.Close()
			if writeErr != nil || closeErr != nil {
				removeHistoryLockIfOwner(lockPath, token)
				if writeErr != nil {
					return nil, fmt.Errorf("write history lock: %w", writeErr)
				}
				return nil, fmt.Errorf("close history lock: %w", closeErr)
			}
			locked = true
			var once sync.Once
			return func() {
				once.Do(func() {
					removeHistoryLockIfOwner(lockPath, token)
					mu.Unlock()
				})
			}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("acquire history lock: %w", err)
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > historyLockStaleAfter {
			// The lock holder crashed or was killed. Re-check the file and
			// ownership token before removing it; a live writer normally
			// finishes well before this age.
			if current, currentErr := os.Stat(lockPath); currentErr == nil && current.ModTime().Equal(info.ModTime()) {
				if data, readErr := os.ReadFile(lockPath); readErr == nil {
					removeHistoryLockIfOwner(lockPath, strings.TrimSpace(string(data)))
				}
			}
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for history lock %s", lockPath)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// repairHistoryTail handles a crash during append. A complete final JSON
// record merely needs its newline; an incomplete tail is truncated back to
// the previous committed line. No complete JSONL record is rewritten.
func repairHistoryTail(path string) (string, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", fmt.Errorf("open history for repair %s: %w", path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("stat history for repair %s: %w", path, err)
	}
	if info.Size() == 0 {
		return "", nil
	}
	var last [1]byte
	if _, err := file.ReadAt(last[:], info.Size()-1); err != nil {
		return "", fmt.Errorf("read history tail: %w", err)
	}
	if last[0] == '\n' {
		return "", nil
	}

	const chunkSize = 32 * 1024
	start := int64(0)
	for end := info.Size(); end > 0; {
		chunkStart := end - chunkSize
		if chunkStart < 0 {
			chunkStart = 0
		}
		buffer := make([]byte, end-chunkStart)
		if _, err := file.ReadAt(buffer, chunkStart); err != nil {
			return "", fmt.Errorf("find history tail boundary: %w", err)
		}
		if index := bytes.LastIndexByte(buffer, '\n'); index >= 0 {
			start = chunkStart + int64(index) + 1
			break
		}
		end = chunkStart
	}
	tailLength := info.Size() - start
	if tailLength > historyMaxLineBytes {
		if err := file.Truncate(start); err != nil {
			return "", fmt.Errorf("truncate oversized history tail: %w", err)
		}
		return fmt.Sprintf("%s: discarded an oversized incomplete history tail at byte %d", path, start), file.Sync()
	}
	tail := make([]byte, tailLength)
	if _, err := file.ReadAt(tail, start); err != nil {
		return "", fmt.Errorf("read incomplete history tail: %w", err)
	}
	var snapshot historySnapshot
	if err := json.Unmarshal(tail, &snapshot); err == nil && snapshot.Version == historyVersion && !snapshot.RecordedAt.IsZero() {
		if _, err := file.WriteAt([]byte{'\n'}, info.Size()); err != nil {
			return "", fmt.Errorf("terminate final history record: %w", err)
		}
		return "", file.Sync()
	}
	if err := file.Truncate(start); err != nil {
		return "", fmt.Errorf("truncate incomplete history tail: %w", err)
	}
	if err := file.Sync(); err != nil {
		return "", fmt.Errorf("sync repaired history: %w", err)
	}
	return fmt.Sprintf("%s: discarded an incomplete history tail at byte %d", path, start), nil
}

// readHistoryLogicalLine reads one line without allowing an oversized record
// to prevent later records from being read. Fragments are accumulated up to
// historyMaxLineBytes; the rest of an oversized line is discarded.
func readHistoryLogicalLine(reader *bufio.Reader) ([]byte, bool, error) {
	var line []byte
	tooLong := false
	for {
		fragment, err := reader.ReadSlice('\n')
		if !tooLong {
			if len(line)+len(fragment) > historyMaxLineBytes {
				tooLong = true
				line = nil
			} else {
				line = append(line, fragment...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		return line, tooLong, err
	}
}

// readHistorySnapshots reads complete JSONL records. Malformed and oversized
// records are surfaced as warnings and skipped so one damaged line does not
// discard all otherwise usable history or block future appends. Both version 1
// (full snapshot) and version 2 (incremental checkpoint/delta/marker) records
// are read; version 2 records are replayed into the equivalent full snapshots
// so every report path sees one consistent timeline. JSONL append order is the
// counter timeline: records are never sorted by timestamp, so concurrent
// writers and clock adjustments cannot reorder counter deltas.
func readHistorySnapshots(path string) ([]historySnapshot, []string, error) {
	return readHistoryTimeline(path, time.Time{})
}

// readHistoryTimeline reads the mixed-version timeline, reconstructing full
// snapshots. When since is non-zero, only snapshots recorded after `since` are
// returned, but replay starts from the latest full-state record at or before
// `since` so windowed reads are bounded by the checkpoint interval plus the
// window rather than the whole archive.
func readHistoryTimeline(path string, since time.Time) ([]historySnapshot, []string, error) {
	lines, warnings, err := readHistoryLines(path)
	if err != nil {
		return nil, warnings, err
	}
	return reconstructSnapshots(lines, since), warnings, nil
}

// appendHistorySnapshot appends one complete line while the caller holds the
// history lock. If a previous writer left a partial line, it is terminated
// first so the new record remains independently parseable.
func appendHistorySnapshot(path string, snapshot historySnapshot) error {
	data, err := json.Marshal(snapshot)
	if err != nil {
		return fmt.Errorf("encode history snapshot: %w", err)
	}
	data = append(data, '\n')
	return appendHistoryLine(path, data)
}

// appendHistoryLine appends one complete, newline-terminated record while the
// caller holds the history lock. If a previous writer left a partial line, it
// is terminated first so the new record remains independently parseable. The
// file is owner-only and synced before the append returns, so readers only ever
// see complete committed records.
func appendHistoryLine(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open history %s: %w", path, err)
	}
	closeWithError := func(current error) error {
		if closeErr := file.Close(); current == nil && closeErr != nil {
			return closeErr
		}
		return current
	}
	if err := file.Chmod(0o600); err != nil {
		return closeWithError(fmt.Errorf("set history permissions: %w", err))
	}
	info, err := file.Stat()
	if err != nil {
		return closeWithError(fmt.Errorf("stat history %s: %w", path, err))
	}
	if info.Size() > 0 {
		var last [1]byte
		if _, err := file.ReadAt(last[:], info.Size()-1); err != nil {
			return closeWithError(fmt.Errorf("read history terminator: %w", err))
		}
		if last[0] != '\n' {
			if _, err := file.Write([]byte{'\n'}); err != nil {
				return closeWithError(fmt.Errorf("terminate partial history record: %w", err))
			}
		}
	}
	written, err := file.Write(data)
	if err == nil && written != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = file.Sync()
	}
	if err != nil {
		return closeWithError(fmt.Errorf("append history %s: %w", path, err))
	}
	return closeWithError(nil)
}

func cloneHistorySessions(sessions []Session) []Session {
	cloned := make([]Session, len(sessions))
	for i, session := range sessions {
		session.CostUSD = 0
		session.Context = nil
		session.ContextBreakdown = nil
		session.HistoryDay = ""
		cloned[i] = session
	}
	return cloned
}

func historySnapshotFromDelta(state *deltaState, current []Session) historySnapshot {
	byID := make(map[string]Session, len(current))
	for _, session := range current {
		byID[session.ID] = session
	}
	ids := make([]string, 0, len(state.Sessions))
	for id := range state.Sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	sessions := make([]Session, 0, len(ids))
	for _, id := range ids {
		saved := state.Sessions[id]
		session := byID[id]
		session.ID = id
		if saved.Model != "" {
			session.Model = saved.Model
			session.ModelInherited = false
		}
		session.Usage = saved.Usage
		session.CostUSD = 0
		session.Context = nil
		session.ContextBreakdown = nil
		session.HistoryDay = ""
		session.Source = "delta-state"
		sessions = append(sessions, session)
	}
	return historySnapshot{
		Version:           historyVersion,
		RecordedAt:        state.SavedAt.UTC(),
		MigratedFromDelta: true,
		Sessions:          sessions,
	}
}

func makeHistoryInfo(path string, snapshots []historySnapshot) HistoryInfo {
	info := HistoryInfo{
		Path:         path,
		Snapshots:    len(snapshots),
		BaselineOnly: len(snapshots) == 1,
	}
	if len(snapshots) == 0 {
		return info
	}
	started := snapshots[0].RecordedAt
	latest := snapshots[len(snapshots)-1].RecordedAt
	info.StartedAt = &started
	info.LatestAt = &latest
	for _, snapshot := range snapshots {
		if snapshot.MigratedFromDelta {
			info.MigratedFromDelta = true
			break
		}
	}
	return info
}

// recordHistorySnapshot appends the current cumulative counters as a versioned
// incremental record and returns the complete usable timeline. New records are
// version 2: a full checkpoint when the file is empty or the delta chain has
// grown past the checkpoint policy, a delta storing only changed/removed
// sessions, or a lightweight marker on idle ticks. Version 1 files keep
// working: the last version 1 snapshot anchors the first version 2 delta, so
// old and new records mix safely on read. When the history is empty, an
// existing legacy delta state is imported as the first baseline checkpoint.
func recordHistorySnapshot(path, legacyPath string, sessions []Session, now time.Time) (historyRecordResult, error) {
	var result historyRecordResult
	if path == "" {
		return result, errors.New("history file path is empty")
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return result, fmt.Errorf("resolve history path: %w", err)
	}
	absolutePath = filepath.Clean(absolutePath)
	if legacyPath != "" {
		absoluteLegacy, legacyErr := filepath.Abs(legacyPath)
		if legacyErr == nil && filepath.Clean(absoluteLegacy) == absolutePath {
			return result, errors.New("history file and delta state file must be different")
		}
	}

	unlock, err := lockHistory(absolutePath)
	if err != nil {
		return result, err
	}
	defer unlock()

	repairWarning, err := repairHistoryTail(absolutePath)
	if err != nil {
		return result, err
	}
	lines, warnings, err := readHistoryLines(absolutePath)
	if err != nil {
		return result, err
	}
	if repairWarning != "" {
		warnings = append(warnings, repairWarning)
	}

	// Import a legacy delta state as the first baseline checkpoint when the
	// history is empty, preserving the exact migration notices.
	if len(lines) == 0 && legacyPath != "" {
		state, loadErr := loadDeltaState(legacyPath)
		if loadErr != nil {
			warnings = append(warnings, fmt.Sprintf("could not migrate delta state %s: %v", legacyPath, loadErr))
		} else if state != nil {
			if state.SavedAt.IsZero() {
				warnings = append(warnings, fmt.Sprintf("could not migrate delta state %s: missing saved_at timestamp", legacyPath))
			} else if state.SavedAt.After(now) {
				warnings = append(warnings, fmt.Sprintf("could not migrate delta state %s: baseline %s is after the current snapshot %s", legacyPath, state.SavedAt.Format(time.RFC3339), now.Format(time.RFC3339)))
			} else {
				baseline := historySnapshotFromDelta(state, sessions)
				record := &historyRecordV2{
					Version:           historyVersionV2,
					Type:              historyRecordCheckpoint,
					RecordedAt:        baseline.RecordedAt,
					Seq:               1,
					MigratedFromDelta: true,
					Sessions:          baseline.Sessions,
				}
				data, encodeErr := encodeV2Record(record)
				if encodeErr != nil {
					return result, encodeErr
				}
				if err := appendHistoryLine(absolutePath, data); err != nil {
					return result, err
				}
				lines = append(lines, parsedHistoryLine{v2: record})
				result.notices = append(result.notices, fmt.Sprintf("migrated delta state %s as the history baseline at %s", legacyPath, state.SavedAt.Format(time.RFC3339)))
			}
		}
	}

	snapshots := reconstructSnapshots(lines, time.Time{})
	if len(snapshots) > 0 && now.Before(snapshots[len(snapshots)-1].RecordedAt) {
		warnings = append(warnings, fmt.Sprintf("skip stale history snapshot at %s: latest appended snapshot is %s", now.Format(time.RFC3339), snapshots[len(snapshots)-1].RecordedAt.Format(time.RFC3339)))
		result.snapshots = snapshots
		result.info = makeHistoryInfo(absolutePath, snapshots)
		result.warnings = warnings
		return result, nil
	}

	// Replay from the latest full-state record to reconstruct the previous
	// cumulative state and the delta-chain length. This replay is bounded by
	// the checkpoint policy, not the archive length.
	prev, lastSeq, deltaChain, chainBytes, _, _ := latestReconciledState(lines)
	forceCheckpoint := deltaChain >= checkpointEveryDeltas || chainBytes >= checkpointEveryBytes
	record := buildV2Record(prev, sessions, now, lastSeq+1, forceCheckpoint, false)
	data, err := encodeV2Record(record)
	if err != nil {
		return result, err
	}
	if err := appendHistoryLine(absolutePath, data); err != nil {
		return result, err
	}
	lines = append(lines, parsedHistoryLine{v2: record})
	snapshots = reconstructSnapshots(lines, time.Time{})
	result.snapshots = snapshots
	result.info = makeHistoryInfo(absolutePath, snapshots)
	result.warnings = warnings
	return result, nil
}

// historyUsageDelta subtracts cumulative counters. A full primary-counter
// reset starts a new epoch and counts the current counters from zero. An
// isolated decrease (for example, a cached-input correction) clamps only that
// field, avoiding phantom input/output tokens and inflated costs. The boolean
// reports whether any field decreased so the caller can emit a warning.
func historyUsageDelta(previous, current Usage) (Usage, bool) {
	decreased := current.InputTokens < previous.InputTokens ||
		current.OutputTokens < previous.OutputTokens ||
		current.TotalTokens < previous.TotalTokens ||
		current.CachedInputTokens < previous.CachedInputTokens
	if !decreased {
		return Usage{
			InputTokens:       current.InputTokens - previous.InputTokens,
			OutputTokens:      current.OutputTokens - previous.OutputTokens,
			TotalTokens:       current.TotalTokens - previous.TotalTokens,
			CachedInputTokens: current.CachedInputTokens - previous.CachedInputTokens,
		}, false
	}

	fullReset := current.TotalTokens < previous.TotalTokens &&
		current.InputTokens <= previous.InputTokens &&
		current.OutputTokens <= previous.OutputTokens &&
		(current.InputTokens < previous.InputTokens || current.OutputTokens < previous.OutputTokens)
	if fullReset {
		return current, true
	}
	return Usage{
		InputTokens:       nonNegativeHistoryDelta(current.InputTokens, previous.InputTokens),
		OutputTokens:      nonNegativeHistoryDelta(current.OutputTokens, previous.OutputTokens),
		TotalTokens:       nonNegativeHistoryDelta(current.TotalTokens, previous.TotalTokens),
		CachedInputTokens: nonNegativeHistoryDelta(current.CachedInputTokens, previous.CachedInputTokens),
	}, true
}

func nonNegativeHistoryDelta(current, previous int64) int64 {
	if current < previous {
		return 0
	}
	return current - previous
}

func negativeHistoryUsage(usage Usage) bool {
	return usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.TotalTokens < 0 || usage.CachedInputTokens < 0
}

type historySighting struct {
	session Session
	at      time.Time
}

// makeHistoryEvents converts consecutive sightings of each session into
// deltas. The first snapshot is always a baseline. Usually sightings are
// adjacent snapshots; if a session is temporarily missing, its next delta is
// measured from its last valid sighting instead of counting its lifetime again.
func makeHistoryEvents(snapshots []historySnapshot) ([]historyEvent, []string) {
	if len(snapshots) < 2 {
		return nil, nil
	}
	var events []historyEvent
	var warnings []string
	lastSeen := make(map[string]historySighting)
	for _, session := range snapshots[0].Sessions {
		if _, duplicate := lastSeen[session.ID]; duplicate {
			warnings = append(warnings, fmt.Sprintf("session %s appears more than once in history record 1; duplicate was skipped", session.ID))
			continue
		}
		if negativeHistoryUsage(session.Usage) {
			warnings = append(warnings, fmt.Sprintf("session %s has negative counters in history record 1; its record was skipped", session.ID))
			lastSeen[session.ID] = historySighting{session: session, at: snapshots[0].RecordedAt}
			continue
		}
		lastSeen[session.ID] = historySighting{session: session, at: snapshots[0].RecordedAt}
	}
	for i := 1; i < len(snapshots); i++ {
		if snapshots[i].RecordedAt.Before(snapshots[i-1].RecordedAt) {
			warnings = append(warnings, fmt.Sprintf("history timestamp moved backwards at record %d; deltas follow append order", i+1))
		}
		previous := make(map[string]bool, len(snapshots[i-1].Sessions))
		for _, session := range snapshots[i-1].Sessions {
			previous[session.ID] = true
		}
		currentIDs := make(map[string]bool, len(snapshots[i].Sessions))
		for _, current := range snapshots[i].Sessions {
			if currentIDs[current.ID] {
				warnings = append(warnings, fmt.Sprintf("session %s appears more than once in history record %d; duplicate was skipped", current.ID, i+1))
				continue
			}
			currentIDs[current.ID] = true
			prior, existed := lastSeen[current.ID]
			reappeared := existed && !previous[current.ID]
			if negativeHistoryUsage(current.Usage) {
				warnings = append(warnings, fmt.Sprintf("session %s has negative counters in history; its record was skipped", current.ID))
				// Do not guess whether the next lower counter is a reset or a
				// correction. Re-baseline on the next valid sighting instead.
				lastSeen[current.ID] = historySighting{session: current, at: snapshots[i].RecordedAt}
				continue
			}
			if existed && negativeHistoryUsage(prior.session.Usage) {
				warnings = append(warnings, fmt.Sprintf("session %s has negative previous counters in history; its delta was skipped", current.ID))
				// Keep the valid current sighting as the next baseline so one
				// bad record does not suppress all future deltas.
				lastSeen[current.ID] = historySighting{session: current, at: snapshots[i].RecordedAt}
				continue
			}

			start := snapshots[i-1].RecordedAt
			var delta Usage
			reset := false
			if existed {
				delta, reset = historyUsageDelta(prior.session.Usage, current.Usage)
				start = prior.at
			} else {
				// A genuinely new session has no earlier counters to subtract.
				delta = current.Usage
			}
			lastSeen[current.ID] = historySighting{session: current, at: snapshots[i].RecordedAt}
			if reappeared {
				warnings = append(warnings, fmt.Sprintf("session %s was missing from a history snapshot; delta measured from its last seen counters at %s", current.ID, prior.at.Format(time.RFC3339)))
			}
			if reset {
				warnings = append(warnings, fmt.Sprintf("session %s had decreasing counters in history; isolated decreases were clamped per field and full resets were treated as a new epoch", current.ID))
			}
			if delta == (Usage{}) {
				continue
			}
			session := current
			session.Usage = delta
			session.CostUSD = 0
			session.Context = nil
			session.ContextBreakdown = nil
			session.HistoryDay = ""
			events = append(events, historyEvent{
				session: session,
				start:   start,
				end:     snapshots[i].RecordedAt,
				pair:    i - 1,
				reset:   reset,
			})
		}
	}
	return events, warnings
}
