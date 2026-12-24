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
// discard all otherwise usable history or block future appends.
func readHistorySnapshots(path string) ([]historySnapshot, []string, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("read history %s: %w", path, err)
	}
	defer file.Close()

	var snapshots []historySnapshot
	var warnings []string
	reader := bufio.NewReaderSize(file, 64*1024)
	for lineNumber := 1; ; lineNumber++ {
		line, tooLong, readErr := readHistoryLogicalLine(reader)
		if tooLong {
			warnings = append(warnings, fmt.Sprintf("%s:%d: history record exceeds %d bytes and was skipped", path, lineNumber, historyMaxLineBytes))
		} else {
			line = bytes.TrimSpace(line)
			if len(line) > 0 {
				var snapshot historySnapshot
				if err := json.Unmarshal(line, &snapshot); err != nil {
					warnings = append(warnings, fmt.Sprintf("%s:%d: invalid history record: %v", path, lineNumber, err))
				} else if snapshot.Version != historyVersion {
					warnings = append(warnings, fmt.Sprintf("%s:%d: unsupported history version %d", path, lineNumber, snapshot.Version))
				} else if snapshot.RecordedAt.IsZero() {
					warnings = append(warnings, fmt.Sprintf("%s:%d: history record has no recorded_at timestamp", path, lineNumber))
				} else {
					if snapshot.Sessions == nil {
						snapshot.Sessions = []Session{}
					}
					snapshots = append(snapshots, snapshot)
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return snapshots, warnings, fmt.Errorf("read history %s: %w", path, readErr)
		}
	}
	// JSONL append order is the counter timeline. Do not sort by timestamps:
	// concurrent writers and clock adjustments must not reorder counter deltas.
	return snapshots, warnings, nil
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

// recordHistorySnapshot appends the current cumulative counters and returns
// the complete usable timeline.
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
	snapshots, warnings, err := readHistorySnapshots(absolutePath)
	if err != nil {
		return result, err
	}
	if repairWarning != "" {
		warnings = append(warnings, repairWarning)
	}
	if len(snapshots) > 0 && now.Before(snapshots[len(snapshots)-1].RecordedAt) {
		warnings = append(warnings, fmt.Sprintf("skip stale history snapshot at %s: latest appended snapshot is %s", now.Format(time.RFC3339), snapshots[len(snapshots)-1].RecordedAt.Format(time.RFC3339)))
		result.snapshots = snapshots
		result.info = makeHistoryInfo(absolutePath, snapshots)
		result.warnings = warnings
		return result, nil
	}

	current := historySnapshot{
		Version:    historyVersion,
		RecordedAt: now.UTC(),
		Sessions:   cloneHistorySessions(sessions),
	}
	if err := appendHistorySnapshot(absolutePath, current); err != nil {
		return result, err
	}
	snapshots = append(snapshots, current)
	result.snapshots = snapshots
	result.info = makeHistoryInfo(absolutePath, snapshots)
	result.warnings = warnings
	return result, nil
}

