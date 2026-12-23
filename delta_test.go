package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestComputeDeltas(t *testing.T) {
	state := &deltaState{
		SavedAt: time.Now(),
		Sessions: map[string]deltaSessionState{
			"a": {Usage: Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110, CachedInputTokens: 50}},
			"b": {Usage: Usage{InputTokens: 50, OutputTokens: 5, TotalTokens: 55}},
			"d": {Usage: Usage{InputTokens: 100, TotalTokens: 100}},
		},
	}
	sessions := []Session{
		{ID: "a", Usage: Usage{InputTokens: 150, OutputTokens: 15, TotalTokens: 165, CachedInputTokens: 80}},
		{ID: "b", Usage: Usage{InputTokens: 50, OutputTokens: 5, TotalTokens: 55}}, // unchanged
		{ID: "c", Usage: Usage{InputTokens: 10, OutputTokens: 1, TotalTokens: 11}}, // new session
		{ID: "d", Usage: Usage{InputTokens: 5, TotalTokens: 5}},                    // decreasing counters
	}

	deltas, clamped := computeDeltas(sessions, state)
	if clamped != 1 {
		t.Errorf("clamped = %d, want 1 (session d)", clamped)
	}
	byID := map[string]Usage{}
	for _, s := range deltas {
		byID[s.ID] = s.Usage
	}
	if _, ok := byID["b"]; ok {
		t.Error("session b had no change and should be dropped")
	}
	if _, ok := byID["d"]; ok {
		t.Error("session d clamped to zero and should be dropped")
	}
	if got := byID["a"]; got.InputTokens != 50 || got.OutputTokens != 5 || got.TotalTokens != 55 || got.CachedInputTokens != 30 {
		t.Errorf("delta a = %+v, want 50/5/55/30", got)
	}
	if got := byID["c"]; got.TotalTokens != 11 {
		t.Errorf("delta c = %+v, want the full 11 (new session)", got)
	}

	// A nil state counts every session fully (first run).
	deltas, clamped = computeDeltas(sessions, nil)
	if clamped != 0 {
		t.Errorf("clamped = %d with nil state, want 0", clamped)
	}
	if len(deltas) != len(sessions) {
		t.Errorf("nil state should count every session fully, got %d of %d", len(deltas), len(sessions))
	}
}

func TestDeltaStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "state.json")
	sessions := []Session{
		{ID: "a", Model: "m1", Usage: Usage{InputTokens: 100, TotalTokens: 110}},
		{ID: "b", Usage: Usage{InputTokens: 50, TotalTokens: 55}},
	}
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	if err := saveDeltaState(path, sessions, now); err != nil {
		t.Fatal(err)
	}
	state, err := loadDeltaState(path)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("state should exist after save")
	}
	if !state.SavedAt.Equal(now) {
		t.Errorf("SavedAt = %s, want %s", state.SavedAt, now)
	}
	if len(state.Sessions) != 2 || state.Sessions["a"].Usage.InputTokens != 100 || state.Sessions["a"].Model != "m1" {
		t.Errorf("unexpected state: %+v", state)
	}

	// A missing file returns nil, nil.
	missing, err := loadDeltaState(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil || missing != nil {
		t.Errorf("missing state = %v, %v; want nil, nil", missing, err)
	}

	// A corrupt file returns an error.
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDeltaState(bad); err == nil {
		t.Error("corrupt state should error")
	}
}

func TestRunDeltaIntegration(t *testing.T) {
	home := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "state.json")
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110})

	opts := cliOptions{vibeHome: home, delta: true, statePath: statePath, interval: time.Second}

	// First run: no baseline, full totals, state saved.
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), opts, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Total tokens: 110") {
		t.Errorf("first run should show full totals:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "no previous delta state") {
		t.Errorf("first run should note the missing baseline:\n%s", stderr.String())
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state file should be saved: %v", err)
	}

	// Second run without changes: zero delta, delta scope shown.
	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), opts, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Total tokens: 0") {
		t.Errorf("unchanged run should show zero delta:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "delta since") {
		t.Errorf("second run should show the delta scope:\n%s", stdout.String())
	}

	// Increase usage: only the increase is reported.
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 160, OutputTokens: 16, TotalTokens: 176})
	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), opts, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Total tokens: 66") {
		t.Errorf("delta run should show only the increase (66):\n%s", stdout.String())
	}
	if strings.Contains(stdout.String(), "Total tokens: 176") {
		t.Errorf("delta run should not show lifetime totals:\n%s", stdout.String())
	}
}
