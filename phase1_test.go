package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock is a manually advanced clock for deterministic time-filter tests.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Set(t time.Time) {
	f.mu.Lock()
	f.now = t
	f.mu.Unlock()
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

// runWithClock parses args, injects the clock, and runs one report, returning
// the run error. It mirrors runMain's exit-code mapping for budget errors.
func runWithClock(t *testing.T, args []string, clock *fakeClock, stdout, stderr *bytes.Buffer) error {
	t.Helper()
	opts, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	opts.clock = clock.Now
	return run(context.Background(), opts, stdout, stderr)
}

// --- Price protection -------------------------------------------------------

func TestPricesWithRefreshPricesRejected(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	customPath := filepath.Join(dir, "custom-prices.json")
	original := `{"default":{"input":9,"output":9,"cached_input":9}}` + "\n"
	writeTestFile(t, customPath, original)

	// Both flag orders must be rejected as a usage error (exit 2).
	for _, args := range [][]string{
		{"--prices", customPath, "--refresh-prices"},
		{"--refresh-prices", "--prices", customPath},
		{"--prices=" + customPath, "--refresh-prices"},
	} {
		var stdout, stderr bytes.Buffer
		code := runMain(args, &stdout, &stderr)
		if code != 2 {
			t.Errorf("runMain(%v) exit = %d, want 2 (stderr: %s)", args, code, stderr.String())
		}
	}

	// The custom file must be preserved byte-for-byte; no refresh touched it.
	data, err := os.ReadFile(customPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != original {
		t.Errorf("custom prices file was modified:\n got %q\nwant %q", string(data), original)
	}
}

func TestPricesWithRefreshPricesRejectedFromConfig(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	dir := t.TempDir()
	customPath := filepath.Join(dir, "custom-prices.json")
	original := `{"default":{"input":9,"output":9,"cached_input":9}}` + "\n"
	writeTestFile(t, customPath, original)

	// Config-derived --prices combined with command-line --refresh-prices.
	configPath := filepath.Join(configHome, "vibe-usage", "config.json")
	writeTestFile(t, configPath, `{"prices": `+strconvQuote(customPath)+`}`)

	var stdout, stderr bytes.Buffer
	code := runMain([]string{"--refresh-prices"}, &stdout, &stderr)
	if code != 2 {
		t.Errorf("config prices + --refresh-prices exit = %d, want 2 (stderr: %s)", code, stderr.String())
	}
	data, err := os.ReadFile(customPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != original {
		t.Errorf("custom prices file was modified via config combination")
	}
}

func strconvQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `\`, `\\`) + `"`
}

func TestRefreshPricesAloneTargetsManagedCache(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	// --refresh-prices without --prices is valid; it must parse cleanly and
	// resolve a managed cache path distinct from any custom file.
	var stderr bytes.Buffer
	opts, err := parseFlags([]string{"--refresh-prices"}, &stderr)
	if err != nil {
		t.Fatalf("--refresh-prices alone should parse: %v (stderr: %s)", err, stderr.String())
	}
	if !opts.refreshPrices {
		t.Error("refreshPrices not set")
	}
	if opts.pricesSet {
		t.Error("pricesSet should be false when --prices is not passed")
	}
	if opts.pricesCachePath == "" {
		t.Error("managed cache path should be resolved")
	}
}

// --- Relative time filters --------------------------------------------------

func TestTimeFilterResolveMidnightCrossing(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Skip("Europe/Brussels tzdata unavailable:", err)
	}
	oldLocal := time.Local
	time.Local = loc
	defer func() { time.Local = oldLocal }()

	filter := timeFilter{kind: filterToday}
	// Just before midnight and just after midnight on 2024-06-15.
	before := time.Date(2024, 6, 15, 23, 59, 0, 0, loc)
	after := time.Date(2024, 6, 16, 0, 1, 0, 0, loc)

	b := filter.resolve(before)
	a := filter.resolve(after)
	if !b.Equal(time.Date(2024, 6, 15, 0, 0, 0, 0, loc)) {
		t.Errorf("before midnight resolve = %s, want 2024-06-15 00:00", b)
	}
	if !a.Equal(time.Date(2024, 6, 16, 0, 0, 0, 0, loc)) {
		t.Errorf("after midnight resolve = %s, want 2024-06-16 00:00", a)
	}
	if b.Equal(a) {
		t.Error("today boundary did not advance across midnight")
	}
}

func TestTimeFilterResolveDST(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Skip("Europe/Brussels tzdata unavailable:", err)
	}
	oldLocal := time.Local
	time.Local = loc
	defer func() { time.Local = oldLocal }()

	// 2024-03-31 is the spring-forward day (02:00 -> 03:00); the local day has
	// 23 hours. localMidnight must still land on local midnight.
	filter := timeFilter{kind: filterToday}
	springDay := time.Date(2024, 3, 31, 12, 0, 0, 0, loc)
	midnight := filter.resolve(springDay)
	if midnight.Hour() != 0 || midnight.Day() != 31 || midnight.Month() != 3 {
		t.Errorf("spring-forward midnight = %s, want 2024-03-31 00:00 local", midnight)
	}
	// The next local midnight is 23 hours later, not 24.
	next := filter.resolve(springDay.Add(24 * time.Hour))
	if next.Day() != 1 || next.Month() != 4 {
		t.Errorf("day after spring-forward = %s, want 2024-04-01", next)
	}

	// 2024-10-27 is the fall-back day (03:00 -> 02:00); the local day has 25
	// hours. Midnight resolution must remain correct.
	fallDay := time.Date(2024, 10, 27, 12, 0, 0, 0, loc)
	fallMidnight := filter.resolve(fallDay)
	if fallMidnight.Hour() != 0 || fallMidnight.Day() != 27 || fallMidnight.Month() != 10 {
		t.Errorf("fall-back midnight = %s, want 2024-10-27 00:00 local", fallMidnight)
	}
}

func TestTimeFilterResolveRollingAndAbsolute(t *testing.T) {
	now := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)

	week := timeFilter{kind: filterWeek}
	if got := week.resolve(now); !got.Equal(now.Add(-7 * 24 * time.Hour)) {
		t.Errorf("week resolve = %s, want %s", got, now.Add(-7*24*time.Hour))
	}
	// Rolling window advances with the clock.
	later := now.Add(2 * time.Hour)
	if got := week.resolve(later); !got.Equal(later.Add(-7 * 24 * time.Hour)) {
		t.Errorf("week resolve later = %s, want %s", got, later.Add(-7*24*time.Hour))
	}

	dur := timeFilter{kind: filterDuration, dur: 72 * time.Hour}
	if got := dur.resolve(now); !got.Equal(now.Add(-72 * time.Hour)) {
		t.Errorf("duration resolve = %s, want %s", got, now.Add(-72*time.Hour))
	}

	// Absolute selections stay fixed regardless of the clock.
	abs := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	fixed := timeFilter{kind: filterAbsolute, abs: abs}
	if got := fixed.resolve(now); !got.Equal(abs) {
		t.Errorf("absolute resolve = %s, want %s", got, abs)
	}
	if got := fixed.resolve(later); !got.Equal(abs) {
		t.Errorf("absolute resolve later = %s, want fixed %s", got, abs)
	}
	if fixed.relative() {
		t.Error("absolute filter must not be relative")
	}
}

func TestTimeFilterBoundarySnapshot(t *testing.T) {
	// Recorded intervals are (start, end]. An interval ending exactly at the
	// lower bound belongs to the preceding period and must not be counted.
	oldLocal := time.Local
	time.Local = time.UTC
	defer func() { time.Local = oldLocal }()
	loc := time.UTC
	midnight := time.Date(2024, 6, 15, 0, 0, 0, 0, loc)
	filter := timeFilter{kind: filterToday}
	if got := filter.resolve(midnight); !got.Equal(midnight) {
		t.Fatalf("resolve at midnight = %s, want %s", got, midnight)
	}
	// A snapshot exactly on the boundary: end == since is excluded (not After).
	end := midnight
	if end.After(filter.resolve(midnight)) {
		t.Error("interval ending exactly at the lower bound must be excluded")
	}
	// One nanosecond after the boundary is included.
	if !end.Add(time.Nanosecond).After(filter.resolve(midnight)) {
		t.Error("interval ending just after the lower bound must be included")
	}
}

// TestRunResolvesRelativeFilterPerReport proves that two reports produced with
// different injected clock values resolve --today against each report's own
// clock, which is what watch mode does on every tick.
func TestRunResolvesRelativeFilterPerReport(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	home := t.TempDir()
	clock := &fakeClock{now: time.Date(2024, 6, 15, 23, 59, 0, 0, time.Local)}
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 100, TotalTokens: 100}, clock.now.UnixMilli())

	args := []string{"--vibe-home", home, "--today", "--json"}
	var stdout, stderr bytes.Buffer
	if err := runWithClock(t, args, clock, &stdout, &stderr); err != nil {
		t.Fatalf("first run: %v (stderr: %s)", err, stderr.String())
	}
	first := stdout.String()

	// Advance across midnight; the same --today selection must move.
	clock.Set(time.Date(2024, 6, 16, 0, 1, 0, 0, time.Local))
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 100, TotalTokens: 100}, clock.now.UnixMilli())
	stdout.Reset()
	stderr.Reset()
	if err := runWithClock(t, args, clock, &stdout, &stderr); err != nil {
		t.Fatalf("second run: %v (stderr: %s)", err, stderr.String())
	}
	second := stdout.String()

	wantFirst := time.Date(2024, 6, 15, 0, 0, 0, 0, time.Local).Format("2006-01-02")
	wantSecond := time.Date(2024, 6, 16, 0, 0, 0, 0, time.Local).Format("2006-01-02")
	if !strings.Contains(first, wantFirst) {
		t.Errorf("first report should resolve today to %s:\n%s", wantFirst, first)
	}
	if !strings.Contains(second, wantSecond) {
		t.Errorf("second report should resolve today to %s:\n%s", wantSecond, second)
	}
}

// --- Lifetime vs period budget ----------------------------------------------

// TestHistoryBudgetBaselineThenDelta is the spec's core budget scenario:
// --history --today --cost --budget with a $100-lifetime session must not
// trigger an overage on the baseline, then report only the new $0.20 interval.
func TestHistoryBudgetBaselineThenDelta(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	statePath := filepath.Join(t.TempDir(), "state.json")
	pricesPath := filepath.Join(t.TempDir(), "prices.json")
	// $1 per million tokens across the board: cost == totalTokens / 1e6.
	writeTestFile(t, pricesPath, `{"default":{"input":1,"output":1,"cached_input":1}}`)

	base := time.Date(2024, 6, 15, 12, 0, 0, 0, time.Local)
	clock := &fakeClock{now: base}

	// Lifetime usage of $100 == 100M tokens.
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 100_000_000, TotalTokens: 100_000_000}, base.UnixMilli())

	args := []string{
		"--vibe-home", home,
		"--history", "--history-file", historyPath, "--state", statePath,
		"--today", "--cost", "--prices", pricesPath, "--budget", "5",
		"--json",
	}

	// First run: records the baseline only. The $100 lifetime total must NOT
	// trigger an over-budget exit; the budget is unavailable.
	var stdout, stderr bytes.Buffer
	err := runWithClock(t, args, clock, &stdout, &stderr)
	var budgetErr *budgetError
	if errors.As(err, &budgetErr) {
		t.Fatalf("baseline run triggered a budget overage: %v", budgetErr)
	}
	if err != nil {
		t.Fatalf("baseline run: %v (stderr: %s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"status": "unavailable"`) {
		t.Errorf("baseline budget status should be unavailable:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "waiting for a second snapshot") {
		t.Errorf("baseline budget reason should mention waiting for a second snapshot:\n%s", stdout.String())
	}

	// Advance the clock and add $0.20 == 200k tokens of new usage.
	clock.Advance(time.Minute)
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 100_200_000, TotalTokens: 100_200_000}, clock.now.UnixMilli())
	stdout.Reset()
	stderr.Reset()
	err = runWithClock(t, args, clock, &stdout, &stderr)
	if errors.As(err, &budgetErr) {
		t.Fatalf("second run triggered a budget overage: %v", budgetErr)
	}
	if err != nil {
		t.Fatalf("second run: %v (stderr: %s)", err, stderr.String())
	}
	// The recorded interval must report only the $0.20 delta, not $100.
	if !strings.Contains(stdout.String(), `"cost_usd": 0.2`) {
		t.Errorf("second run should report the $0.20 recorded delta:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), `"status": "ok"`) {
		t.Errorf("second run budget status should be ok:\n%s", stdout.String())
	}
	if strings.Contains(stdout.String(), `"basis": "lifetime"`) {
		t.Errorf("second run should use the recorded basis, not lifetime:\n%s", stdout.String())
	}
}

func TestBudgetExactEqualityNotOver(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	home := t.TempDir()
	pricesPath := filepath.Join(t.TempDir(), "prices.json")
	writeTestFile(t, pricesPath, `{"default":{"input":1,"output":1,"cached_input":1}}`)
	// 5M tokens at $1/M == $5.00 exactly.
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 5_000_000, TotalTokens: 5_000_000}, time.Now().UnixMilli())

	var stdout, stderr bytes.Buffer
	code := runMain([]string{"--vibe-home", home, "--cost", "--prices", pricesPath, "--budget", "5"}, &stdout, &stderr)
	if code == 3 {
		t.Errorf("exact equality must not be an overage (stderr: %s)", stderr.String())
	}
	if moneyExceeds(5.0, 5.0) {
		t.Error("moneyExceeds(5,5) = true, want false")
	}
	if !moneyExceeds(5.01, 5.0) {
		t.Error("moneyExceeds(5.01,5) = false, want true")
	}
	if moneyExceeds(5.0+1e-12, 5.0) {
		t.Error("moneyExceeds with float noise must be false")
	}
}

func TestBudgetGenuineOverageExits3(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	home := t.TempDir()
	pricesPath := filepath.Join(t.TempDir(), "prices.json")
	writeTestFile(t, pricesPath, `{"default":{"input":1,"output":1,"cached_input":1}}`)
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 6_000_000, TotalTokens: 6_000_000}, time.Now().UnixMilli())

	var stdout, stderr bytes.Buffer
	// Pure live cumulative budget (no period, no history): explicit lifetime
	// budget, so a genuine overage still exits 3 after printing the report.
	code := runMain([]string{"--vibe-home", home, "--cost", "--prices", pricesPath, "--budget", "5"}, &stdout, &stderr)
	if code != 3 {
		t.Errorf("genuine overage exit = %d, want 3 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Estimated cost") {
		t.Errorf("report should print before the budget error:\n%s", stdout.String())
	}
}

func TestBudgetIdleIntervalNotOver(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	statePath := filepath.Join(t.TempDir(), "state.json")
	pricesPath := filepath.Join(t.TempDir(), "prices.json")
	writeTestFile(t, pricesPath, `{"default":{"input":1,"output":1,"cached_input":1}}`)
	base := time.Date(2024, 6, 15, 12, 0, 0, 0, time.Local)
	clock := &fakeClock{now: base}
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 1_000_000, TotalTokens: 1_000_000}, base.UnixMilli())

	args := []string{
		"--vibe-home", home,
		"--history", "--history-file", historyPath, "--state", statePath,
		"--today", "--cost", "--prices", pricesPath, "--budget", "5", "--json",
	}
	var stdout, stderr bytes.Buffer
	if err := runWithClock(t, args, clock, &stdout, &stderr); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	// Idle interval: counters unchanged, clock advanced.
	clock.Advance(time.Minute)
	stdout.Reset()
	stderr.Reset()
	if err := runWithClock(t, args, clock, &stdout, &stderr); err != nil {
		t.Fatalf("idle interval: %v (stderr: %s)", err, stderr.String())
	}
	// Zero new usage must be a measured zero, within budget, not an overage.
	if !strings.Contains(stdout.String(), `"status": "ok"`) {
		t.Errorf("idle interval budget should be ok:\n%s", stdout.String())
	}
}

// --- Cost sorting -----------------------------------------------------------

// TestCostSortOrder verifies cost-based sorting uses computed costs (not the
// pre-computation zero values), with IDs and token volumes opposed to cost.
func TestCostSortOrder(t *testing.T) {
	prices := PriceTable{
		Default: Price{Input: 1, Output: 1, CachedInput: 1},
		Models: map[string]Price{
			"cheap": {Input: 1, Output: 1, CachedInput: 1},
			"dear":  {Input: 100, Output: 100, CachedInput: 100},
		},
	}
	// Session "a" has the most tokens but the cheap model (low cost).
	// Session "z" has the fewest tokens but the dear model (high cost).
	sessions := []Session{
		{ID: "a", Model: "cheap", Usage: Usage{InputTokens: 9_000_000, TotalTokens: 9_000_000}},
		{ID: "m", Model: "cheap", Usage: Usage{InputTokens: 5_000_000, TotalTokens: 5_000_000}},
		{ID: "z", Model: "dear", Usage: Usage{InputTokens: 1_000_000, TotalTokens: 1_000_000}},
	}
	// Cost: a=$9, m=$5, z=$100. Token order: a>m>z. Cost order: z>a>m.

	desc, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Cost: true, Prices: prices, Sort: "cost", Desc: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(desc.Sessions) != 3 {
		t.Fatalf("got %d sessions", len(desc.Sessions))
	}
	if desc.Sessions[0].ID != "z" || desc.Sessions[1].ID != "a" || desc.Sessions[2].ID != "m" {
		t.Errorf("cost desc order = %s,%s,%s, want z,a,m",
			desc.Sessions[0].ID, desc.Sessions[1].ID, desc.Sessions[2].ID)
	}

	asc, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Cost: true, Prices: prices, Sort: "cost", Desc: false}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if asc.Sessions[0].ID != "m" || asc.Sessions[1].ID != "a" || asc.Sessions[2].ID != "z" {
		t.Errorf("cost asc order = %s,%s,%s, want m,a,z",
			asc.Sessions[0].ID, asc.Sessions[1].ID, asc.Sessions[2].ID)
	}

	// Summary totals must be untruncated regardless of sort.
	if desc.Summary.TotalTokens != 15_000_000 {
		t.Errorf("summary total = %d, want 15000000", desc.Summary.TotalTokens)
	}
}

func TestCostSortDeterministicTieBreak(t *testing.T) {
	prices := PriceTable{Default: Price{Input: 1, Output: 1, CachedInput: 1}}
	// Identical costs; ties must break by ID for a stable order.
	sessions := []Session{
		{ID: "b", Model: "m", Usage: Usage{InputTokens: 1000, TotalTokens: 1000}},
		{ID: "a", Model: "m", Usage: Usage{InputTokens: 1000, TotalTokens: 1000}},
		{ID: "c", Model: "m", Usage: Usage{InputTokens: 1000, TotalTokens: 1000}},
	}
	report, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Cost: true, Prices: prices, Sort: "cost", Desc: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if report.Sessions[0].ID != "a" || report.Sessions[1].ID != "b" || report.Sessions[2].ID != "c" {
		t.Errorf("tie-break order = %s,%s,%s, want a,b,c",
			report.Sessions[0].ID, report.Sessions[1].ID, report.Sessions[2].ID)
	}
}

// --- Price warning propagation ----------------------------------------------

func TestPriceWarningsPropagateToReport(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	home := t.TempDir()
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 1000, TotalTokens: 1000}, time.Now().UnixMilli())
	// A stale custom prices file (mtime far in the past) must surface a
	// data-quality warning inside the JSON report, not only on stderr.
	pricesPath := filepath.Join(t.TempDir(), "prices.json")
	writeTestFile(t, pricesPath, `{"default":{"input":1,"output":1,"cached_input":1}}`)
	old := time.Now().Add(-90 * 24 * time.Hour)
	if err := os.Chtimes(pricesPath, old, old); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runMain([]string{"--vibe-home", home, "--cost", "--prices", pricesPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"warnings"`) || !strings.Contains(stdout.String(), "last modified") {
		t.Errorf("stale-price warning should appear in JSON report:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), `"price_provenance"`) {
		t.Errorf("price provenance should appear in JSON report:\n%s", stdout.String())
	}
}

// TestDashboardBaselineBudgetUnavailable proves the dashboard never shows a
// false "Over budget" banner when a recorded-period budget has only a baseline
// and the lifetime total exceeds the budget.
func TestDashboardBaselineBudgetUnavailable(t *testing.T) {
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	base := time.Now().Add(-time.Hour)
	// Lifetime usage of $100 at the $1/M test prices, baseline snapshot only.
	lifetime := Usage{InputTokens: 100_000_000, TotalTokens: 100_000_000}
	if _, err := recordHistorySnapshot(historyPath, "", []Session{historyTestSession("root-a", lifetime)}, base); err != nil {
		t.Fatal(err)
	}
	writeListingFull(t, home, "root-a", "root-a", "", "Title", lifetime, base.UnixMilli())

	srv := dashboardTestServer(t, cliOptions{vibeHome: home, history: true, historyPath: historyPath, cost: true, budget: 5}, dashboardTestPrices())
	code, body := get(t, srv.URL+"/")
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%s", code, body)
	}
	if strings.Contains(body, "Over budget") {
		t.Errorf("baseline-only dashboard must not show a false Over budget banner:\n%s", body)
	}
	if !strings.Contains(body, "Budget status unavailable") {
		t.Errorf("baseline-only dashboard should show budget unavailable:\n%s", body)
	}
}

func TestStrictFailsOnPriceWarnings(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	home := t.TempDir()
	writeListingFull(t, home, "root-a", "root-a", "", "Title", Usage{InputTokens: 1000, TotalTokens: 1000}, time.Now().UnixMilli())
	pricesPath := filepath.Join(t.TempDir(), "prices.json")
	writeTestFile(t, pricesPath, `{"default":{"input":1,"output":1,"cached_input":1}}`)
	old := time.Now().Add(-90 * 24 * time.Hour)
	if err := os.Chtimes(pricesPath, old, old); err != nil {
		t.Fatal(err)
	}

	// Non-strict: valid machine-readable stdout despite the warning.
	var stdout, stderr bytes.Buffer
	if code := runMain([]string{"--vibe-home", home, "--cost", "--prices", pricesPath, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("non-strict exit = %d, want 0", code)
	}

	// Strict: the data-quality price warning fails the run.
	stdout.Reset()
	stderr.Reset()
	code := runMain([]string{"--vibe-home", home, "--cost", "--prices", pricesPath, "--json", "--strict"}, &stdout, &stderr)
	if code == 0 {
		t.Errorf("strict mode should fail on the stale-price warning (stderr: %s)", stderr.String())
	}
}
