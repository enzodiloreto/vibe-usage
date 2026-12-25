package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeFixedPrices writes a price table where every rate is 1000 USD per
// million tokens, so a session's cost in dollars is (input+output)/1000
// regardless of the cached split. This keeps budget arithmetic exact.
func writeFixedPrices(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "prices.json")
	doc := `{
  "default": {"input": 1000, "output": 1000, "cached_input": 1000},
  "models": {"test-model": {"input": 1000, "output": 1000, "cached_input": 1000}}
}`
	writeTestFile(t, path, doc)
	return path
}

// runDeltaBudget invokes the real command path once and returns the exit code,
// the decoded JSON report, and the raw stdout/stderr.
func runDeltaBudget(t *testing.T, args []string) (int, Report, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runMain(args, &stdout, &stderr)
	var report Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode JSON report: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	return code, report, stdout.String(), stderr.String()
}

// TestLegacyDeltaBudgetAlerts reproduces the v0.1.4 defect where
// `--delta --cost --budget` never evaluated the budget: buildReportWithHistory
// marked a legacy delta as a period request and evalBudget treated the result
// as lifetime data, so a genuine overage never produced exit 3.
//
// Price basis: 1000 USD per million tokens on every rate, so cost = tokens/1000.
func TestLegacyDeltaBudgetAlerts(t *testing.T) {
	home := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "state.json")
	pricesPath := writeFixedPrices(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	args := []string{
		"--vibe-home", home,
		"--delta", "--state", statePath,
		"--cost", "--prices", pricesPath,
		"--budget", "5",
		"--json",
	}

	// Step 1: $100 lifetime spend, no previous state. A baseline is created;
	// the budget is unavailable (lifetime counters are not a measured
	// interval) and there is no false overage.
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100000, TotalTokens: 100000})
	code, report, _, stderr := runDeltaBudget(t, args)
	if code != 0 {
		t.Fatalf("step 1 exit = %d, want 0 (stderr: %s)", code, stderr)
	}
	if report.Budget == nil {
		t.Fatal("step 1: budget status missing")
	}
	if report.Budget.Status == "over" {
		t.Fatalf("step 1: false overage on a first baseline: %+v", report.Budget)
	}
	if report.Budget.Status != "unavailable" {
		t.Errorf("step 1: budget status = %q, want unavailable (lifetime first run)", report.Budget.Status)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("step 1: state file not saved: %v", err)
	}

	// Step 2: add exactly $5.00 (5000 tokens). The delta is $5.00, remaining
	// is zero, and equality is not an overage: no exit 3.
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 105000, TotalTokens: 105000})
	code, report, _, stderr = runDeltaBudget(t, args)
	if code != 0 {
		t.Fatalf("step 2 exit = %d, want 0 (equality is not an overage; stderr: %s)", code, stderr)
	}
	if report.Budget == nil {
		t.Fatal("step 2: budget status missing")
	}
	if report.Budget.Status != "ok" {
		t.Errorf("step 2: budget status = %q, want ok (valid delta interval); reason=%q",
			report.Budget.Status, report.Budget.Reason)
	}
	if diff := report.Summary.CostUSD - 5.00; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("step 2: spent = $%.4f, want $5.00", report.Summary.CostUSD)
	}
	if diff := report.Budget.Remaining - 0.0; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("step 2: remaining = $%.4f, want $0.00", report.Budget.Remaining)
	}

	// Step 3: add another $5.01 (5010 tokens). The delta is $5.01 > $5.00:
	// the complete report is emitted, then exit 3.
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 110010, TotalTokens: 110010})
	code, report, stdout, stderr := runDeltaBudget(t, args)
	if code != 3 {
		t.Fatalf("step 3 exit = %d, want 3 (delta $5.01 exceeds $5.00; stderr: %s)", code, stderr)
	}
	if report.Budget == nil || report.Budget.Status != "over" {
		t.Errorf("step 3: budget status = %+v, want over", report.Budget)
	}
	if diff := report.Summary.CostUSD - 5.01; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("step 3: spent = $%.4f, want $5.01", report.Summary.CostUSD)
	}
	if !strings.Contains(stdout, "cost_usd") {
		t.Errorf("step 3: complete report must be emitted before exit 3:\n%s", stdout)
	}

	// Step 4: repeat unchanged. Zero new usage, no duplicate alert.
	code, report, _, stderr = runDeltaBudget(t, args)
	if code != 0 {
		t.Fatalf("step 4 exit = %d, want 0 (no new usage; stderr: %s)", code, stderr)
	}
	if report.Summary.CostUSD != 0 {
		t.Errorf("step 4: spent = $%.4f, want $0.00 (unchanged)", report.Summary.CostUSD)
	}
	if report.Budget != nil && report.Budget.Status == "over" {
		t.Errorf("step 4: duplicate overage alert on zero delta: %+v", report.Budget)
	}
}

// TestLegacyDeltaBudgetMissingAndCorruptState covers the state-file edge
// cases: missing, corrupt, and the explicit-lifetime budget path.
func TestLegacyDeltaBudgetMissingAndCorruptState(t *testing.T) {
	home := t.TempDir()
	pricesPath := writeFixedPrices(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100000, TotalTokens: 100000})

	// Corrupt state file: warn, show full totals, save a new baseline; the
	// budget must not produce a false overage from lifetime counters.
	statePath := filepath.Join(t.TempDir(), "state.json")
	writeTestFile(t, statePath, "{not json")
	args := []string{
		"--vibe-home", home,
		"--delta", "--state", statePath,
		"--cost", "--prices", pricesPath,
		"--budget", "5",
		"--json",
	}
	code, report, _, stderr := runDeltaBudget(t, args)
	if code != 0 {
		t.Fatalf("corrupt state exit = %d, want 0 (stderr: %s)", code, stderr)
	}
	if !strings.Contains(stderr, "warning") {
		t.Errorf("corrupt state should warn:\n%s", stderr)
	}
	if report.Budget != nil && report.Budget.Status == "over" {
		t.Errorf("corrupt state: false overage from lifetime counters: %+v", report.Budget)
	}

	// Explicit lifetime budget (no --delta, no period): still evaluated
	// against lifetime totals and exits 3 when exceeded.
	lifetimeArgs := []string{
		"--vibe-home", home,
		"--cost", "--prices", pricesPath,
		"--budget", "5",
		"--json",
	}
	code, report, _, stderr = runDeltaBudget(t, lifetimeArgs)
	if code != 3 {
		t.Fatalf("lifetime budget exit = %d, want 3 ($100 >> $5; stderr: %s)", code, stderr)
	}
	if report.Budget == nil || report.Budget.Status != "over" {
		t.Errorf("lifetime budget status = %+v, want over", report.Budget)
	}
	if report.Budget.Basis != "lifetime" {
		t.Errorf("lifetime budget basis = %q, want lifetime", report.Budget.Basis)
	}
}

// TestLegacyDeltaBudgetGroupedAndFiltered confirms a valid legacy delta is
// budget-evaluated the same way under grouping and project filters.
func TestLegacyDeltaBudgetGroupedAndFiltered(t *testing.T) {
	home := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "state.json")
	pricesPath := writeFixedPrices(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	base := []string{
		"--vibe-home", home,
		"--delta", "--state", statePath,
		"--cost", "--prices", pricesPath,
		"--budget", "5",
		"--json",
	}

	// Baseline at $100 in /tmp/root-a.
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100000, TotalTokens: 100000})
	code, _, _, stderr := runDeltaBudget(t, base)
	if code != 0 {
		t.Fatalf("baseline exit = %d (stderr: %s)", code, stderr)
	}

	// Add $6.00 of usage; a grouped delta report must still exit 3.
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 106000, TotalTokens: 106000})
	grouped := append(append([]string(nil), base...), "--by-model")
	code, report, _, stderr := runDeltaBudget(t, grouped)
	if code != 3 {
		t.Fatalf("grouped delta exit = %d, want 3 (stderr: %s)", code, stderr)
	}
	if report.Budget == nil || report.Budget.Status != "over" {
		t.Errorf("grouped delta budget = %+v, want over", report.Budget)
	}
	if len(report.Groups) == 0 {
		t.Errorf("grouped delta should emit groups")
	}

	// Re-baseline, then add usage in a different project; a project filter
	// that excludes it must report zero and not alert.
	code, _, _, stderr = runDeltaBudget(t, base) // unchanged → re-baseline at $106
	if code != 0 {
		t.Fatalf("re-baseline exit = %d (stderr: %s)", code, stderr)
	}
	writeListing(t, home, "root-b", "root-b", "", Usage{InputTokens: 8000, TotalTokens: 8000})
	filtered := append(append([]string(nil), base...), "--project", "/tmp/root-a")
	code, report, _, stderr = runDeltaBudget(t, filtered)
	if code != 0 {
		t.Fatalf("project-filtered delta exit = %d, want 0 (stderr: %s)", code, stderr)
	}
	if report.Summary.CostUSD != 0 {
		t.Errorf("project-filtered delta spent = $%.4f, want $0.00 (root-b excluded)", report.Summary.CostUSD)
	}
}

// TestLegacyDeltaFailedOutputPreservesInterval confirms a failed output write
// does not advance the delta state, so the interval is not lost.
func TestLegacyDeltaFailedOutputPreservesInterval(t *testing.T) {
	home := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "state.json")
	pricesPath := writeFixedPrices(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	opts := cliOptions{
		vibeHome:   home,
		delta:      true,
		statePath:  statePath,
		cost:       true,
		pricesPath: pricesPath,
		pricesSet:  true,
		budget:     5,
		interval:   time.Second,
	}
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100000, TotalTokens: 100000})

	// First run succeeds and saves the baseline.
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), opts, &stdout, &stderr); err != nil {
		t.Fatalf("baseline run: %v (stderr: %s)", err, stderr.String())
	}
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	// Add usage, then fail the output write. The state must not advance.
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 106000, TotalTokens: 106000})
	failWriter := &failingWriter{}
	stdout.Reset()
	stderr.Reset()
	_ = run(context.Background(), opts, failWriter, &stderr) // error expected
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("failed output write advanced the delta state; the interval would be lost")
	}

	// A subsequent successful run still reports the full $6.00 interval.
	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), opts, &stdout, &stderr); err != nil {
		// exit 3 surfaces as a budgetError from run; that is expected here.
		var budgetErr *budgetError
		if !errors.As(err, &budgetErr) {
			t.Fatalf("recovery run: %v (stderr: %s)", err, stderr.String())
		}
	}
	if !strings.Contains(stdout.String(), "6.00") && !strings.Contains(stdout.String(), "6000") {
		t.Errorf("recovery run should report the preserved $6.00 interval:\n%s", stdout.String())
	}
}

// failingWriter always fails, simulating a broken output destination.
type failingWriter struct{}

func (w *failingWriter) Write(p []byte) (int, error) { return 0, errors.New("simulated write failure") }

// TestFirstRecordedHistoryBaselineProtected confirms the history path with
// only a baseline never produces a false overage.
func TestFirstRecordedHistoryBaselineProtected(t *testing.T) {
	home := t.TempDir()
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	pricesPath := writeFixedPrices(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	// $100 lifetime with a $5 budget over the recorded-history path. With only
	// a baseline there is no measured interval, so no false overage.
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100000, TotalTokens: 100000})
	args := []string{
		"--vibe-home", home,
		"--history", "--history-file", historyPath,
		"--today",
		"--cost", "--prices", pricesPath,
		"--budget", "5",
		"--json",
	}
	code, report, _, stderr := runDeltaBudget(t, args)
	if code != 0 {
		t.Fatalf("baseline-only history exit = %d, want 0 (stderr: %s)", code, stderr)
	}
	if report.Budget != nil && report.Budget.Status == "over" {
		t.Errorf("baseline-only history produced a false overage: %+v", report.Budget)
	}
	if report.Budget == nil || report.Budget.Status != "unavailable" {
		t.Errorf("baseline-only history budget = %+v, want unavailable", report.Budget)
	}
}
