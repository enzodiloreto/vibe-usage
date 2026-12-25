package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// recorderTestOptions builds cliOptions for a managed recorder against a
// temporary Vibe home and history file with an injectable clock.
func recorderTestOptions(t *testing.T, home, historyPath string, clock *fakeClock) cliOptions {
	t.Helper()
	return cliOptions{
		vibeHome:    home,
		history:     true,
		record:      true,
		historyPath: historyPath,
		statePath:   filepath.Join(t.TempDir(), "state.json"),
		interval:    time.Minute,
		clock:       clock.Now,
	}
}

// TestRecorderFirstSampleThenIdleMarker proves the recorder writes an initial
// checkpoint promptly and a lightweight marker on an idle tick.
func TestRecorderFirstSampleThenIdleMarker(t *testing.T) {
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	clock := &fakeClock{now: time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)}
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 1000, TotalTokens: 1000}, clock.now.UnixMilli())

	rec, err := newRecorder(recorderTestOptions(t, home, historyPath, clock))
	if err != nil {
		t.Fatal(err)
	}
	defer rec.releaseLock()

	rec.tick() // initial sample
	clock.Advance(time.Minute)
	rec.tick() // idle tick (counters unchanged)

	lines, _, err := readHistoryLines(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 {
		t.Fatalf("expected 2 records, got %d", len(lines))
	}
	if lines[0].v2 == nil || lines[0].v2.Type != historyRecordCheckpoint {
		t.Errorf("first sample should be a checkpoint, got %+v", lines[0].v2)
	}
	if lines[1].v2 == nil || lines[1].v2.Type != historyRecordMarker {
		t.Errorf("idle tick should be a marker, got %+v", lines[1].v2)
	}
	st := rec.status()
	if st.SampleCount != 2 || st.LastError != "" {
		t.Errorf("unexpected recorder status: %+v", st)
	}
}

// TestRecorderDuplicateOwnershipRefused proves two managed recorders cannot
// silently duplicate the same stream, and that ownership is recoverable after
// a clean stop.
func TestRecorderDuplicateOwnershipRefused(t *testing.T) {
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	clock := &fakeClock{now: time.Now()}
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 1000, TotalTokens: 1000}, clock.now.UnixMilli())
	opts := recorderTestOptions(t, home, historyPath, clock)

	first, err := newRecorder(opts)
	if err != nil {
		t.Fatal(err)
	}
	// A second recorder for the same stream must be refused while the first
	// holds a fresh lock.
	if _, err := newRecorder(opts); err == nil {
		t.Error("second recorder should be refused while the first holds the lock")
	} else if !strings.Contains(err.Error(), "already owns") {
		t.Errorf("unexpected duplicate error: %v", err)
	}
	// After a clean stop releases ownership, a new recorder can start.
	first.releaseLock()
	second, err := newRecorder(opts)
	if err != nil {
		t.Fatalf("recorder should start after the first released ownership: %v", err)
	}
	second.releaseLock()
}

// TestRecorderFailedWriteSurfacesAndRecovers proves a failed sample is
// surfaced in the status and the next tick recovers without a restart.
func TestRecorderFailedWriteSurfacesAndRecovers(t *testing.T) {
	home := t.TempDir()
	clock := &fakeClock{now: time.Now()}
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 1000, TotalTokens: 1000}, clock.now.UnixMilli())
	// Point the history file at a path whose parent is a file, forcing writes
	// to fail.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	historyPath := filepath.Join(blocker, "history.jsonl") // parent is a file
	opts := recorderTestOptions(t, home, historyPath, clock)

	// Ownership lock also lives under the blocked path, so acquire it directly
	// against a writable path and inject it, isolating the write failure.
	rec := &recorder{opts: opts, interval: opts.interval, lockPath: filepath.Join(t.TempDir(), "lock"), stopCh: make(chan struct{}), doneCh: make(chan struct{}), releaseLock: func() {}}
	rec.tick()
	if st := rec.status(); st.LastError == "" {
		t.Fatal("expected a write error to be surfaced")
	}

	// Fix the path and confirm the next tick recovers.
	rec.opts.historyPath = filepath.Join(t.TempDir(), "history.jsonl")
	rec.tick()
	if st := rec.status(); st.LastError != "" {
		t.Errorf("expected recovery after fixing the path, got error %q", st.LastError)
	}
	if st := rec.status(); st.SampleCount != 1 {
		t.Errorf("expected 1 successful sample after recovery, got %d", st.SampleCount)
	}
}

// TestRecorderStartStopLifecycle proves start takes an initial sample, the
// loop runs, and stop shuts down cleanly and releases ownership.
func TestRecorderStartStopLifecycle(t *testing.T) {
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	clock := &fakeClock{now: time.Now()}
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 1000, TotalTokens: 1000}, clock.now.UnixMilli())
	opts := recorderTestOptions(t, home, historyPath, clock)
	opts.interval = 20 * time.Millisecond // fast cadence for the lifecycle test

	rec, err := newRecorder(opts)
	if err != nil {
		t.Fatal(err)
	}
	rec.start()
	// Wait for the initial sample plus at least one interval tick.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rec.status().SampleCount >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	rec.stop()
	st := rec.status()
	if st.SampleCount < 1 {
		t.Errorf("expected at least the initial sample, got %d", st.SampleCount)
	}
	if st.Running {
		t.Error("recorder should not be running after stop")
	}
	// Ownership released: a new recorder can acquire the lock.
	if _, err := newRecorder(opts); err != nil {
		t.Errorf("ownership should be released after stop: %v", err)
	}
}

// TestRecorderHTTPReadsNeverWrite proves that repeated dashboard GETs, exports
// and detail views never record samples, even when a managed recorder exists.
func TestRecorderHTTPReadsNeverWrite(t *testing.T) {
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	clock := &fakeClock{now: time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)}
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 1000, TotalTokens: 1000}, clock.now.UnixMilli())
	opts := recorderTestOptions(t, home, historyPath, clock)

	// Record one baseline sample directly, then attach a recorder that is not
	// running its loop, so any further writes would have to come from HTTP.
	rec, err := newRecorder(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer rec.releaseLock()
	rec.tick()
	before := fileSize(t, historyPath)
	beforeLines, _, _ := readHistoryLines(historyPath)

	ws, err := newWebServer(opts, PriceTable{}, "")
	if err != nil {
		t.Fatal(err)
	}
	ws.recorder = rec
	srv := httptest.NewServer(ws.handler())
	defer srv.Close()

	// Poll the index, an export and a detail view repeatedly.
	for i := 0; i < 5; i++ {
		for _, url := range []string{"/", "/?period=today", "/export?format=csv", "/export?format=json", "/session/root-a"} {
			resp, err := http.Get(srv.URL + url)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}
	}

	after := fileSize(t, historyPath)
	afterLines, _, _ := readHistoryLines(historyPath)
	if after != before {
		t.Errorf("HTTP reads changed the history file size: before=%d after=%d", before, after)
	}
	if len(afterLines) != len(beforeLines) {
		t.Errorf("HTTP reads added records: before=%d after=%d", len(beforeLines), len(afterLines))
	}
}

// TestRecorderManagedBannerShowsCadence proves the dashboard reports a managed
// recorder's cadence and freshness instead of guessing about an external writer.
func TestRecorderManagedBannerShowsCadence(t *testing.T) {
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	clock := &fakeClock{now: time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)}
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 1000, TotalTokens: 1000}, clock.now.UnixMilli())
	opts := recorderTestOptions(t, home, historyPath, clock)

	rec, err := newRecorder(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer rec.releaseLock()
	rec.tick()

	ws, err := newWebServer(opts, PriceTable{}, "")
	if err != nil {
		t.Fatal(err)
	}
	ws.recorder = rec
	srv := httptest.NewServer(ws.handler())
	defer srv.Close()

	code, body := get(t, srv.URL+"/")
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%s", code, body)
	}
	if !strings.Contains(body, "Recorder: managed") {
		t.Errorf("dashboard should show a managed recorder:\n%s", body)
	}
	if !strings.Contains(body, "1m0s") && !strings.Contains(body, "Sampling every") {
		t.Errorf("dashboard should show the recorder cadence:\n%s", body)
	}
}
