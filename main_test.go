package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseFlagsDefaults(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var stderr bytes.Buffer
	opts, err := parseFlags(nil, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if opts.interval != 5*time.Second {
		t.Errorf("interval = %s, want 5s", opts.interval)
	}
	if opts.top != 0 || opts.groupBy != "" || opts.cost || opts.strict || opts.version {
		t.Errorf("unexpected non-zero options: %+v", opts)
	}
	if !opts.since.IsZero() {
		t.Errorf("since should be zero by default, got %s", opts.since)
	}
	if opts.pricesPath == "" {
		t.Error("pricesPath should default to the user config dir")
	}
	if opts.pricesCachePath == "" {
		t.Error("pricesCachePath should default to the user cache dir")
	}
	if opts.statePath == "" {
		t.Error("statePath should default to the user cache dir")
	}
}

func TestParseFlagsErrors(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	tests := []struct {
		name string
		args []string
	}{
		{"zero interval", []string{"--interval=0s"}},
		{"negative interval", []string{"--interval=-5s"}},
		{"negative top", []string{"--top=-1"}},
		{"conflicting group-by", []string{"--by-model", "--by-day"}},
		{"conflicting time filters", []string{"--since=1h", "--today"}},
		{"today and week", []string{"--today", "--week"}},
		{"bad since", []string{"--since=yesterday-ish"}},
		{"negative since", []string{"--since=-5h"}},
		{"positional arg", []string{"extra"}},
		{"unknown flag", []string{"--bogus"}},
		{"json and csv", []string{"--json", "--csv"}},
		{"json and compact", []string{"--json", "--compact"}},
		{"csv and compact", []string{"--csv", "--compact"}},
		{"output with serve", []string{"--serve", "--output", "x.txt"}},
		{"auth token without serve", []string{"--auth-token", "secret"}},
		{"budget without cost", []string{"--budget=5"}},
		{"negative budget", []string{"--budget=-1", "--cost"}},
		{"bad completions shell", []string{"--completions=tcsh"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			if _, err := parseFlags(tc.args, &stderr); err == nil {
				t.Fatalf("parseFlags(%v) succeeded, want error", tc.args)
			}
		})
	}
}

func TestParseFlagsGroupBy(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"--by-model"}, "model"},
		{[]string{"--by-project"}, "project"},
		{[]string{"--by-day"}, "day"},
		{nil, ""},
	}
	for _, tc := range tests {
		var stderr bytes.Buffer
		opts, err := parseFlags(tc.args, &stderr)
		if err != nil {
			t.Fatalf("parseFlags(%v): %v", tc.args, err)
		}
		if opts.groupBy != tc.want {
			t.Errorf("parseFlags(%v) groupBy = %q, want %q", tc.args, opts.groupBy, tc.want)
		}
	}
}

func TestParseFlagsSince(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	now := time.Now()
	var stderr bytes.Buffer

	opts, err := parseFlags([]string{"--since=72h"}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	want := now.Add(-72 * time.Hour)
	if diff := opts.since.Sub(want); diff < -time.Second || diff > time.Second {
		t.Errorf("--since=72h gave %s, want ~%s", opts.since, want)
	}

	opts, err = parseFlags([]string{"--since=2024-01-02"}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	wantDate := time.Date(2024, 1, 2, 0, 0, 0, 0, time.Local)
	if !opts.since.Equal(wantDate) {
		t.Errorf("--since=2024-01-02 gave %s, want %s", opts.since, wantDate)
	}

	opts, err = parseFlags([]string{"--today"}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.since.Equal(localMidnight(now)) {
		t.Errorf("--today gave %s, want %s", opts.since, localMidnight(now))
	}

	opts, err = parseFlags([]string{"--week"}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	wantWeek := now.Add(-7 * 24 * time.Hour)
	if diff := opts.since.Sub(wantWeek); diff < -time.Second || diff > time.Second {
		t.Errorf("--week gave %s, want ~%s", opts.since, wantWeek)
	}
}

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.Local)
	tests := []struct {
		input   string
		want    time.Time
		wantErr bool
	}{
		{"24h", now.Add(-24 * time.Hour), false},
		{"2026-12-01", time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local), false},
		{"2026-12-01T10:30:00Z", time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC), false},
		{"0h", time.Time{}, true},
		{"-5h", time.Time{}, true},
		{"garbage", time.Time{}, true},
	}
	for _, tc := range tests {
		got, err := parseSince(tc.input, now)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseSince(%q) succeeded, want error", tc.input)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseSince(%q): %v", tc.input, err)
			continue
		}
		if !got.Equal(tc.want) {
			t.Errorf("parseSince(%q) = %s, want %s", tc.input, got, tc.want)
		}
	}
}

func TestRunMainExitCodes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("VIBE_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{"help", []string{"--help"}, 0, "", "Usage: vibe-usage"},
		{"version", []string{"--version"}, 0, "vibe-usage", ""},
		{"unknown flag", []string{"--bogus"}, 2, "", "Usage: vibe-usage"},
		{"missing session dir", []string{"--vibe-home", t.TempDir()}, 1, "", "no Vibe session logs found"},
		{"completions bash", []string{"--completions", "bash"}, 0, "vibe-usage", ""},
		{"bad completions shell", []string{"--completions", "tcsh"}, 2, "", "unsupported shell"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runMain(tc.args, &stdout, &stderr)
			if code != tc.wantCode {
				t.Errorf("exit code = %d, want %d (stderr: %s)", code, tc.wantCode, stderr.String())
			}
			if tc.wantOut != "" && !strings.Contains(stdout.String(), tc.wantOut) {
				t.Errorf("stdout missing %q:\n%s", tc.wantOut, stdout.String())
			}
			if tc.wantErr != "" && !strings.Contains(stderr.String(), tc.wantErr) {
				t.Errorf("stderr missing %q:\n%s", tc.wantErr, stderr.String())
			}
		})
	}

	// A valid home exits 0 and prints a report.
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15})
	var stdout, stderr bytes.Buffer
	if code := runMain(nil, &stdout, &stderr); code != 0 {
		t.Fatalf("valid run exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Total tokens: 15") {
		t.Errorf("stdout missing report:\n%s", stdout.String())
	}
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		in    string
		limit int
		want  string
	}{
		{"hello", 10, "hello"},
		{"hello", 5, "hello"},
		{"hello world", 8, "hello..."},
		{"hello", 3, "hel"},
		{"hello", 2, "he"},
		{"héllo wörld", 8, "héllo..."},
	}
	for _, tc := range tests {
		if got := truncate(tc.in, tc.limit); got != tc.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
		}
	}
}

func TestTruncateLeft(t *testing.T) {
	tests := []struct {
		in    string
		limit int
		want  string
	}{
		{"/tmp/short", 20, "/tmp/short"},
		{"/home/user/projects/quietnotes", 16, "...ts/quietnotes"},
		{"abcdef", 3, "def"},
		{"abcdef", 2, "ef"},
	}
	for _, tc := range tests {
		if got := truncateLeft(tc.in, tc.limit); got != tc.want {
			t.Errorf("truncateLeft(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
		}
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent use by a running watch loop.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// waitFor polls cond until it returns true or the timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

func TestRunWatchRefreshes(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cliOptions{vibeHome: home, json: true, watch: true, interval: 10 * time.Millisecond}, &stdout, &stderr)
	}()

	if !waitFor(t, 5*time.Second, func() bool { return strings.Count(stdout.String(), "\n") >= 2 }) {
		t.Fatal("watch mode did not print a second report")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run returned error: %v", err)
	}
}

func TestRunWatchClearsScreen(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cliOptions{vibeHome: home, watch: true, interval: 10 * time.Millisecond, clearScreen: true}, &stdout, &stderr)
	}()

	if !waitFor(t, 5*time.Second, func() bool { return strings.Contains(stdout.String(), "\x1b[H\x1b[2J") }) {
		t.Fatal("watch mode did not clear the screen between refreshes")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run returned error: %v", err)
	}
}

func TestRunStrictMode(t *testing.T) {
	home := t.TempDir()
	// A broken listing-summary.json that falls back to meta.json produces a warning.
	dir := filepath.Join(home, "logs", "session", "unified", "broken")
	writeTestFile(t, filepath.Join(dir, "listing-summary.json"), "{")
	writeMeta(t, home, "broken", "broken", "", Usage{InputTokens: 7, OutputTokens: 3, TotalTokens: 10})

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), cliOptions{vibeHome: home, strict: true, interval: time.Second}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "strict mode") {
		t.Fatalf("strict run error = %v, want strict mode failure", err)
	}

	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), cliOptions{vibeHome: home, interval: time.Second}, &stdout, &stderr); err != nil {
		t.Fatalf("non-strict run failed: %v", err)
	}
	if !strings.Contains(stderr.String(), "warning:") {
		t.Errorf("non-strict run should print warnings to stderr:\n%s", stderr.String())
	}
}
