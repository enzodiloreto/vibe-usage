package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// deltaSessionState is the per-session snapshot stored between runs.
type deltaSessionState struct {
	Model string `json:"model,omitempty"`
	Usage Usage  `json:"usage"`
}

// deltaState is the on-disk baseline for --delta reports.
type deltaState struct {
	SavedAt  time.Time                    `json:"saved_at"`
	Sessions map[string]deltaSessionState `json:"sessions"`
}

// snapshotState builds the state representing the given sessions at now.
func snapshotState(sessions []Session, now time.Time) *deltaState {
	state := &deltaState{SavedAt: now, Sessions: make(map[string]deltaSessionState, len(sessions))}
	for _, s := range sessions {
		state.Sessions[s.ID] = deltaSessionState{Model: s.Model, Usage: s.Usage}
	}
	return state
}

// loadDeltaState reads the state file. A missing file returns (nil, nil).
func loadDeltaState(path string) (*deltaState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read delta state %s: %w", path, err)
	}
	var state deltaState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parse delta state %s: %w", path, err)
	}
	return &state, nil
}

// saveDeltaState atomically writes the state file.
func saveDeltaState(path string, sessions []Session, now time.Time) error {
	data, err := json.MarshalIndent(snapshotState(sessions, now), "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// computeDeltas returns copies of the sessions carrying only the usage
// accumulated since the previous state. Sessions with no change are dropped.
// A nil state means every session counts fully (first run). The second return
// value counts sessions whose counters decreased (clamped to zero).
func computeDeltas(sessions []Session, state *deltaState) ([]Session, int) {
	var out []Session
	clampedSessions := 0
	for _, s := range sessions {
		var prev Usage
		if state != nil {
			if ps, ok := state.Sessions[s.ID]; ok {
				prev = ps.Usage
			}
		}
		clamped := false
		d := Usage{
			InputTokens:       deltaField(s.Usage.InputTokens, prev.InputTokens, &clamped),
			OutputTokens:      deltaField(s.Usage.OutputTokens, prev.OutputTokens, &clamped),
			TotalTokens:       deltaField(s.Usage.TotalTokens, prev.TotalTokens, &clamped),
			CachedInputTokens: deltaField(s.Usage.CachedInputTokens, prev.CachedInputTokens, &clamped),
		}
		if clamped {
			clampedSessions++
		}
		if d == (Usage{}) {
			continue
		}
		ns := s
		ns.Usage = d
		ns.CostUSD = 0 // buildReport recomputes cost from the delta usage
		out = append(out, ns)
	}
	return out, clampedSessions
}

func deltaField(current, previous int64, clamped *bool) int64 {
	d := current - previous
	if d < 0 {
		*clamped = true
		return 0
	}
	return d
}
