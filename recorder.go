package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// recorder is a managed history recorder owned by the web process when
// --serve --record is set. It takes an initial sample promptly, then samples on
// a fixed cadence in a single goroutine so ticks never overlap. Browser GETs,
// exports and auto-refresh never record: only this loop writes samples.
//
// Ownership is coordinated through an exclusive lock file with a heartbeat so
// two managed recorders cannot silently duplicate the same stream; a crashed
// recorder's lock goes stale and is recoverable.
type recorder struct {
	opts     cliOptions
	interval time.Duration
	lockPath string

	mu            sync.Mutex
	lastSample    time.Time
	lastError     string
	lastRecordTyp string
	sampleCount   int
	nextSample    time.Time
	running       bool

	stopCh      chan struct{}
	doneCh      chan struct{}
	releaseLock func()
}

// recorderStatus is the dashboard-facing view of the managed recorder.
type recorderStatus struct {
	Managed     bool
	Running     bool
	Interval    string
	LastSample  string
	LastError   string
	NextSample  string
	SampleCount int
	LastRecord  string
	HistoryPath string
}

// acquireRecorderLock takes exclusive ownership of the recorder stream for
// historyPath. A live lock held by another process is refused; a stale lock
// (heartbeat older than the grace period) is taken over so a crashed recorder
// does not block restart.
func acquireRecorderLock(historyPath string, interval time.Duration) (release func(), lockPath string, err error) {
	lockPath = historyPath + recorderLockSuffix
	staleAfter := 2*interval + 30*time.Second
	if staleAfter < 90*time.Second {
		staleAfter = 90 * time.Second
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, lockPath, fmt.Errorf("create recorder lock directory: %w", err)
	}
	for {
		file, createErr := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if createErr == nil {
			fmt.Fprintf(file, "%d\n", os.Getpid())
			_ = file.Close()
			var once sync.Once
			return func() { once.Do(func() { _ = os.Remove(lockPath) }) }, lockPath, nil
		}
		if !errors.Is(createErr, os.ErrExist) {
			return nil, lockPath, fmt.Errorf("acquire recorder lock: %w", createErr)
		}
		info, statErr := os.Stat(lockPath)
		if statErr == nil && time.Since(info.ModTime()) > staleAfter {
			// The holder crashed or was killed; reclaim the stale lock.
			_ = os.Remove(lockPath)
			continue
		}
		return nil, lockPath, fmt.Errorf("a managed recorder already owns %s (lock %s); stop it first or choose a different --history-file", historyPath, lockPath)
	}
}

const recorderLockSuffix = ".recorder.lock"

// newRecorder creates a managed recorder and acquires stream ownership. It
// does not start sampling until start is called.
func newRecorder(opts cliOptions) (*recorder, error) {
	if opts.historyPath == "" {
		return nil, errors.New("recorder requires a history file path")
	}
	release, lockPath, err := acquireRecorderLock(opts.historyPath, opts.interval)
	if err != nil {
		return nil, err
	}
	return &recorder{
		opts:        opts,
		interval:    opts.interval,
		lockPath:    lockPath,
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
		releaseLock: release,
	}, nil
}

// start begins the sampling loop in its own goroutine, taking the first sample
// promptly before waiting for the first interval.
func (r *recorder) start() {
	r.mu.Lock()
	r.running = true
	r.mu.Unlock()
	go r.run()
}

func (r *recorder) run() {
	defer close(r.doneCh)
	r.tick() // initial sample promptly
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			r.tick()
		}
	}
}

// stop signals the loop to exit, waits for it to finish, and releases
// ownership. It is safe to call once; the loop finishes any in-flight tick.
func (r *recorder) stop() {
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return
	}
	r.running = false
	r.mu.Unlock()
	close(r.stopCh)
	<-r.doneCh
	r.releaseLock()
}

// heartbeat refreshes the ownership lock mtime so a live recorder is never
// mistaken for a crashed one.
func (r *recorder) heartbeat() {
	now := time.Now()
	_ = os.Chtimes(r.lockPath, now, now)
}

// tick performs one sample: load sessions and append a bounded history record.
// Transient failures are recorded and surfaced in the status; the next tick
// retries, providing a recovery path without restarting the process.
func (r *recorder) tick() {
	r.heartbeat()
	now := r.opts.now()
	sessions, _, err := loadSessions(r.opts.vibeHome)
	if err != nil {
		r.setError(err)
		return
	}
	outcome, err := appendHistoryRecord(r.opts.historyPath, r.opts.statePath, sessions, now)
	if err != nil {
		r.setError(err)
		return
	}
	r.mu.Lock()
	r.lastSample = now
	r.lastError = ""
	r.lastRecordTyp = outcome.RecordType
	r.sampleCount++
	r.nextSample = now.Add(r.interval)
	r.mu.Unlock()
}

func (r *recorder) setError(err error) {
	r.mu.Lock()
	r.lastError = err.Error()
	r.mu.Unlock()
}

// status returns a snapshot of the recorder state for the dashboard.
func (r *recorder) status() recorderStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.opts.now()
	status := recorderStatus{
		Managed:     true,
		Running:     r.running,
		Interval:    r.interval.String(),
		SampleCount: r.sampleCount,
		LastRecord:  r.lastRecordTyp,
		LastError:   r.lastError,
		HistoryPath: r.opts.historyPath,
	}
	if !r.lastSample.IsZero() {
		status.LastSample = r.lastSample.Local().Format("2006-01-02 15:04:05 MST")
		age := now.Sub(r.lastSample)
		if age < 0 {
			age = 0
		}
		status.LastSample += fmt.Sprintf(" (%s ago)", age.Round(time.Second))
	}
	if !r.nextSample.IsZero() && r.running {
		status.NextSample = r.nextSample.Local().Format("15:04:05 MST")
	}
	return status
}
