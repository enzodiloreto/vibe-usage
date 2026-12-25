package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// version is overridable at build time via -ldflags "-X main.version=...".
var version = "dev"

type cliOptions struct {
	vibeHome         string
	session          string
	rootsOnly        bool
	json             bool
	csv              bool
	compact          bool
	watch            bool
	interval         time.Duration
	version          bool
	top              int
	byModel          bool
	byProject        bool
	byDay            bool
	groupBy          string // derived from byModel/byProject/byDay
	project          string
	sinceRaw         string
	today            bool
	week             bool
	since            time.Time  // resolved at parse time; kept for single-shot compatibility
	filter           timeFilter // unresolved selection, re-resolved per report
	delta            bool
	statePath        string
	history          bool
	historyPath      string
	cost             bool
	pricesPath       string
	pricesCachePath  string
	pricesSet        bool
	refreshPrices    bool
	configPath       string
	budget           float64
	budgetPeriod     string       // --budget-period: report|day|week|month (default report)
	budgetRules      []BudgetRule // named budgets from the config file (C1)
	includeArchived  bool
	breakdown        bool
	strict           bool
	completions      string
	serve            bool
	record           bool // managed recorder owned by the web process (implies history)
	addr             string
	output           string
	authToken        string
	clearScreen      bool
	compactHistory   bool             // compact the history file and exit (opt-in)
	historyRetain    string           // retention window for --history-compact, e.g. 720h
	retainAfter      time.Time        // derived cutoff from historyRetain
	dryRun           bool             // preview --history-compact/--history-migrate without writing
	historyMigrate   bool             // migrate the history file between v1 and v2 and exit (opt-in)
	historyMigrateTo string           // target format for --history-migrate: "v1" or "v2" (default v2)
	intervalSet      bool             // whether --interval was explicitly provided
	insights         bool             // opt-in expanded insights and forecasts
	simulateModel    string           // optional --simulate-model what-if target
	clock            func() time.Time // injectable clock; nil means time.Now
}

// defaultRecorderInterval is the managed-recorder cadence when --interval is
// not explicitly set. It is deliberately slower than the --watch refresh so a
// recorder never accidentally inherits a high-frequency UI poll rate.
const defaultRecorderInterval = 60 * time.Second

// now returns the current time from the injected clock, defaulting to
// time.Now. One value is captured per report so every filter, bucket and
// comparison in that report shares a single consistent "now".
func (o cliOptions) now() time.Time {
	if o.clock != nil {
		return o.clock()
	}
	return time.Now()
}

// budgetError is returned when the estimated cost exceeds --budget; runMain
// maps it to exit code 3.
type budgetError struct {
	cost   float64
	budget float64
}

func (e *budgetError) Error() string {
	return fmt.Sprintf("estimated cost $%.2f exceeds budget $%.2f", e.cost, e.budget)
}

func main() {
	os.Exit(runMain(os.Args[1:], os.Stdout, os.Stderr))
}

func runMain(args []string, stdout, stderr io.Writer) int {
	opts, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return 2
	}
	if opts.version {
		fmt.Fprintln(stdout, versionString())
		return 0
	}
	if opts.completions != "" {
		flags := flag.NewFlagSet("vibe-usage", flag.ContinueOnError)
		registerFlags(flags, &cliOptions{}, "")
		if err := writeCompletions(stdout, opts.completions, flags); err != nil {
			fmt.Fprintln(stderr, "vibe-usage:", err)
			return 2
		}
		return 0
	}
	if opts.refreshPrices {
		// Refresh only the managed cache, never an explicit --prices file
		// (that combination is rejected in parseFlags). The cache write is a
		// safe temp-file-plus-rename replacement, and a failed fetch leaves
		// the last usable cache untouched.
		refreshPath := opts.pricesCachePath
		if refreshPath == "" {
			fmt.Fprintln(stderr, "vibe-usage: cannot determine the managed price cache location")
			return 2
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		count, warnings, err := refreshMistralPrices(ctx, refreshPath, mistralPricingURL)
		cancel()
		for _, warning := range warnings {
			fmt.Fprintln(stderr, "warning:", warning)
		}
		if err != nil {
			fmt.Fprintln(stderr, "vibe-usage:", err)
			return 1
		}
		fmt.Fprintf(stderr, "Wrote %d Mistral model IDs to %s (source: %s)\n", count, refreshPath, mistralPricingURL)
		if !opts.cost && !opts.serve {
			return 0
		}
	}
	if opts.compactHistory {
		// Explicit, opt-in maintenance. Dry run previews the cutoff and
		// reclaimable space without writing; a real run verifies the
		// replacement before switching files.
		if opts.historyPath == "" {
			fmt.Fprintln(stderr, "vibe-usage: cannot determine a history file location; pass --history-file")
			return 2
		}
		result, err := compactHistory(opts.historyPath, compactOptions{DryRun: opts.dryRun, RetainAfter: opts.retainAfter})
		if err != nil {
			fmt.Fprintln(stderr, "vibe-usage:", err)
			return 1
		}
		fmt.Fprintln(stderr, compactHistoryString(result))
		return 0
	}
	if opts.historyMigrate {
		// Explicit, opt-in format migration. Dry run previews the change; a real
		// run backs up the original, verifies the replacement reconstructs the
		// same timeline, and only then atomically switches files.
		if opts.historyPath == "" {
			fmt.Fprintln(stderr, "vibe-usage: cannot determine a history file location; pass --history-file")
			return 2
		}
		toVersion := historyVersionV2
		if opts.historyMigrateTo == "v1" {
			toVersion = historyVersion
		}
		result, err := migrateHistory(opts.historyPath, migrateOptions{DryRun: opts.dryRun, ToVersion: toVersion})
		if err != nil {
			fmt.Fprintln(stderr, "vibe-usage:", err)
			return 1
		}
		fmt.Fprintln(stderr, migrateHistoryString(result))
		return 0
	}
	if opts.serve {
		if err := runServer(opts, stderr); err != nil {
			fmt.Fprintln(stderr, "vibe-usage:", err)
			return 1
		}
		return 0
	}
	if opts.output != "" {
		f, err := os.Create(opts.output)
		if err != nil {
			fmt.Fprintln(stderr, "vibe-usage:", err)
			return 1
		}
		defer f.Close()
		stdout = f
	}
	if f, ok := stdout.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			opts.clearScreen = true
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, opts, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, "vibe-usage:", err)
		var budgetErr *budgetError
		if errors.As(err, &budgetErr) {
			return 3
		}
		return 1
	}
	return 0
}

func versionString() string {
	v := version
	if v == "" || v == "dev" {
		if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
			v = info.Main.Version
		}
	}
	if v == "" {
		v = "dev"
	}
	return "vibe-usage " + v
}

// registerFlags binds every flag to opts. Completions are generated from the
// same registry, so the two can never drift apart.
func registerFlags(flags *flag.FlagSet, opts *cliOptions, defaultHome string) {
	flags.StringVar(&opts.vibeHome, "vibe-home", defaultHome, "Vibe home directory (defaults to $VIBE_HOME or ~/.vibe)")
	flags.StringVar(&opts.session, "session", "", "show one session by full ID or unique ID prefix")
	flags.BoolVar(&opts.rootsOnly, "roots-only", false, "exclude subagent sessions from the total")
	flags.BoolVar(&opts.json, "json", false, "emit JSON (JSON Lines when combined with --watch)")
	flags.BoolVar(&opts.csv, "csv", false, "emit CSV instead of the human table")
	flags.BoolVar(&opts.compact, "compact", false, "print a single-line summary (for shell prompts and statuslines)")
	flags.BoolVar(&opts.watch, "watch", false, "refresh usage until interrupted")
	flags.DurationVar(&opts.interval, "interval", 5*time.Second, "refresh interval for --watch")
	flags.BoolVar(&opts.version, "version", false, "print version and exit")
	flags.IntVar(&opts.top, "top", 0, "show only the top N sessions by total tokens (0 = all)")
	flags.BoolVar(&opts.byModel, "by-model", false, "aggregate usage by model")
	flags.BoolVar(&opts.byProject, "by-project", false, "aggregate usage by project (working directory)")
	flags.BoolVar(&opts.byDay, "by-day", false, "aggregate usage by day (local time)")
	flags.StringVar(&opts.project, "project", "", "only include sessions whose working directory is under this path")
	flags.StringVar(&opts.sinceRaw, "since", "", "only include sessions active since a duration (72h), date (2006-01-02), or RFC3339 time")
	flags.BoolVar(&opts.today, "today", false, "only include sessions active since local midnight")
	flags.BoolVar(&opts.week, "week", false, "only include sessions active in the last 7 days (rolling)")
	flags.BoolVar(&opts.delta, "delta", false, "report only usage accumulated since the previous run (uses a state file)")
	flags.StringVar(&opts.statePath, "state", "", "delta state file (default: <user cache dir>/vibe-usage/state.json)")
	flags.BoolVar(&opts.history, "history", false, "record JSONL snapshots and use recorded deltas for period, grouped, delta, and budget reports")
	flags.StringVar(&opts.historyPath, "history-file", "", "history JSONL file (default: <user cache dir>/vibe-usage/history.jsonl; implies --history)")
	flags.BoolVar(&opts.cost, "cost", false, "estimate cost in USD using auto-refreshed Mistral prices")
	flags.StringVar(&opts.pricesPath, "prices", "", "explicit price table JSON file; disables automatic downloads")
	flags.BoolVar(&opts.refreshPrices, "refresh-prices", false, "force an immediate Mistral price update (automatic when the cache is stale)")
	flags.StringVar(&opts.configPath, "config", "", "config file with default flag values (default: <user config dir>/vibe-usage/config.json)")
	flags.Float64Var(&opts.budget, "budget", 0, "exit with code 3 when the estimated cost exceeds this many USD (requires --cost)")
	flags.StringVar(&opts.budgetPeriod, "budget-period", "report", "budget window: report (follow the report), day (local midnight), week (Monday), or month (first of month)")
	flags.BoolVar(&opts.includeArchived, "include-archived", false, "include archived sessions (excluded by default)")
	flags.BoolVar(&opts.breakdown, "breakdown", false, "print the context breakdown (system/tools/skills/conversation) after the report")
	flags.BoolVar(&opts.strict, "strict", false, "exit non-zero on data warnings (informational notices do not fail)")
	flags.BoolVar(&opts.insights, "insights", false, "append derived insights (cache savings, rankings, forecast, comparisons) to the report; requires --cost")
	flags.StringVar(&opts.simulateModel, "simulate-model", "", "with --cost, reprice the selected usage on this model ID as a what-if estimate (implies --insights; never changes settings)")
	flags.StringVar(&opts.completions, "completions", "", "print a shell completion script (bash, zsh, or fish) and exit")
	flags.BoolVar(&opts.serve, "serve", false, "serve the web UI over HTTP instead of printing a report")
	flags.BoolVar(&opts.record, "record", false, "with --serve, run a managed recorder owned by the web process (implies --history)")
	flags.BoolVar(&opts.compactHistory, "history-compact", false, "compact the history file (opt-in; rewriting discards old records only with --history-retain)")
	flags.StringVar(&opts.historyRetain, "history-retain", "", "with --history-compact, discard records older than this duration (e.g. 720h)")
	flags.BoolVar(&opts.dryRun, "dry-run", false, "with --history-compact or --history-migrate, preview the change without writing")
	flags.BoolVar(&opts.historyMigrate, "history-migrate", false, "migrate the history file between v1 and v2 record formats and exit (opt-in; backs up and verifies)")
	flags.StringVar(&opts.historyMigrateTo, "history-migrate-to", "", "with --history-migrate, target format: v1 or v2 (default v2)")
	flags.StringVar(&opts.addr, "addr", "127.0.0.1:8080", "listen address for --serve")
	flags.StringVar(&opts.output, "output", "", "write the report to FILE instead of stdout")
	flags.StringVar(&opts.authToken, "auth-token", "", "require HTTP basic auth (user: vibe, password: TOKEN) for --serve")
}

func parseFlags(args []string, stderr io.Writer) (cliOptions, error) {
	opts := cliOptions{}
	defaultHome, err := defaultVibeHome()
	if err != nil {
		fmt.Fprintln(stderr, "vibe-usage:", err)
		return opts, err
	}

	flags := flag.NewFlagSet("vibe-usage", flag.ContinueOnError)
	flags.SetOutput(stderr)
	registerFlags(flags, &opts, defaultHome)
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: vibe-usage [flags]")
		fmt.Fprintln(stderr, "\nRead token counters from Vibe's local session summaries.")
		fmt.Fprintln(stderr, "\nFlags:")
		flags.PrintDefaults()
		fmt.Fprintln(stderr, "\nExit codes: 0 success, 1 runtime error, 2 flag error, 3 budget exceeded.")
	}
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "vibe-usage: unexpected positional arguments:", strings.Join(flags.Args(), " "))
		flags.Usage()
		return opts, errors.New("unexpected positional arguments")
	}
	if opts.configPath == "" {
		if dir, err := os.UserConfigDir(); err == nil {
			opts.configPath = filepath.Join(dir, "vibe-usage", "config.json")
		}
	}
	if err := applyConfigFile(flags, opts.configPath, stderr); err != nil {
		fmt.Fprintln(stderr, "vibe-usage:", err)
		return opts, err
	}
	// Named budget rules (C1) live in the config file's "budgets" array and are
	// additive to the scalar --budget flag.
	rules, err := loadBudgetRules(opts.configPath)
	if err != nil {
		fmt.Fprintln(stderr, "vibe-usage:", err)
		return opts, err
	}
	opts.budgetRules = rules
	if opts.interval <= 0 {
		fmt.Fprintln(stderr, "vibe-usage: --interval must be greater than zero")
		return opts, errors.New("invalid interval")
	}
	if opts.top < 0 {
		fmt.Fprintln(stderr, "vibe-usage: --top must be zero or greater")
		return opts, errors.New("invalid top")
	}
	formats := 0
	for _, set := range []bool{opts.json, opts.csv, opts.compact} {
		if set {
			formats++
		}
	}
	if formats > 1 {
		fmt.Fprintln(stderr, "vibe-usage: use only one of --json, --csv, --compact")
		return opts, errors.New("conflicting output formats")
	}

	groupFlags := 0
	for _, set := range []bool{opts.byModel, opts.byProject, opts.byDay} {
		if set {
			groupFlags++
		}
	}
	if groupFlags > 1 {
		fmt.Fprintln(stderr, "vibe-usage: use only one of --by-model, --by-project, --by-day")
		return opts, errors.New("conflicting group-by flags")
	}
	switch {
	case opts.byModel:
		opts.groupBy = "model"
	case opts.byProject:
		opts.groupBy = "project"
	case opts.byDay:
		opts.groupBy = "day"
	}

	timeFlags := 0
	for _, set := range []bool{opts.sinceRaw != "", opts.today, opts.week} {
		if set {
			timeFlags++
		}
	}
	if timeFlags > 1 {
		fmt.Fprintln(stderr, "vibe-usage: use only one of --since, --today, --week")
		return opts, errors.New("conflicting time filters")
	}
	now := opts.now()
	filter, err := parseTimeFilter(opts.sinceRaw, opts.today, opts.week, now)
	if err != nil {
		fmt.Fprintln(stderr, "vibe-usage:", err)
		return opts, err
	}
	opts.filter = filter
	opts.since = filter.resolve(now)

	if opts.budget < 0 {
		fmt.Fprintln(stderr, "vibe-usage: --budget must be zero or greater")
		return opts, errors.New("invalid budget")
	}
	if opts.budget > 0 && !opts.cost {
		fmt.Fprintln(stderr, "vibe-usage: --budget requires --cost")
		return opts, errors.New("budget without cost")
	}
	switch opts.budgetPeriod {
	case "", "report", "day", "week", "month":
	default:
		fmt.Fprintf(stderr, "vibe-usage: invalid --budget-period %q: use report, day, week, or month\n", opts.budgetPeriod)
		return opts, errors.New("invalid budget-period")
	}
	if opts.budgetPeriod == "" {
		opts.budgetPeriod = "report"
	}
	if opts.insights && !opts.cost {
		fmt.Fprintln(stderr, "vibe-usage: --insights requires --cost")
		return opts, errors.New("insights without cost")
	}
	if opts.simulateModel != "" && !opts.cost {
		fmt.Fprintln(stderr, "vibe-usage: --simulate-model requires --cost")
		return opts, errors.New("simulate-model without cost")
	}
	if opts.simulateModel != "" {
		// A what-if is part of the insights view, so requesting one implies it.
		opts.insights = true
	}

	if opts.completions != "" {
		switch opts.completions {
		case "bash", "zsh", "fish":
		default:
			fmt.Fprintf(stderr, "vibe-usage: unsupported shell %q: want bash, zsh, or fish\n", opts.completions)
			return opts, fmt.Errorf("unsupported shell %q", opts.completions)
		}
	}
	if opts.serve && opts.addr == "" {
		fmt.Fprintln(stderr, "vibe-usage: --addr must not be empty with --serve")
		return opts, errors.New("empty listen address")
	}
	if opts.serve && opts.output != "" {
		fmt.Fprintln(stderr, "vibe-usage: --output cannot be combined with --serve")
		return opts, errors.New("output with serve")
	}
	if opts.authToken != "" && !opts.serve {
		fmt.Fprintln(stderr, "vibe-usage: --auth-token requires --serve")
		return opts, errors.New("auth token without serve")
	}

	historyFileSet := false
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "prices":
			opts.pricesSet = true
		case "history-file":
			historyFileSet = true
		case "interval":
			opts.intervalSet = true
		}
	})
	if historyFileSet {
		opts.history = true
	}
	// Explicit prices must stay fully offline. Combining --prices with
	// --refresh-prices would overwrite the user's own file with downloaded
	// data, so reject it as a usage error before any network or file write.
	// This covers both flag orders and config-file-derived combinations,
	// because flags.Visit reports flags set via the config file as well.
	if opts.pricesSet && opts.refreshPrices {
		fmt.Fprintln(stderr, "vibe-usage: --prices cannot be combined with --refresh-prices; explicit prices stay fully offline (refresh updates only the managed cache)")
		return opts, errors.New("conflicting price flags: --prices with --refresh-prices")
	}
	if opts.record && !opts.serve {
		fmt.Fprintln(stderr, "vibe-usage: --record requires --serve (the recorder is owned by the web process)")
		return opts, errors.New("--record requires --serve")
	}
	if opts.record {
		opts.history = true // the managed recorder implies history
		if !opts.intervalSet {
			// Do not inherit the high-frequency --watch refresh rate for the
			// recorder; choose a sensible default cadence when omitted.
			opts.interval = defaultRecorderInterval
		}
	}
	// Compaction, retention, and migration are explicit, opt-in maintenance operations.
	if opts.historyRetain != "" && !opts.compactHistory {
		fmt.Fprintln(stderr, "vibe-usage: --history-retain requires --history-compact")
		return opts, errors.New("retention flags require --history-compact")
	}
	if opts.dryRun && !opts.compactHistory && !opts.historyMigrate {
		fmt.Fprintln(stderr, "vibe-usage: --dry-run requires --history-compact or --history-migrate")
		return opts, errors.New("dry-run requires a maintenance command")
	}
	if opts.historyMigrateTo != "" && !opts.historyMigrate {
		fmt.Fprintln(stderr, "vibe-usage: --history-migrate-to requires --history-migrate")
		return opts, errors.New("migrate-to requires --history-migrate")
	}
	if opts.historyMigrateTo != "" && opts.historyMigrateTo != "v1" && opts.historyMigrateTo != "v2" {
		fmt.Fprintf(stderr, "vibe-usage: invalid --history-migrate-to %q: use v1 or v2\n", opts.historyMigrateTo)
		return opts, errors.New("invalid history-migrate-to")
	}
	if opts.historyRetain != "" {
		d, err := time.ParseDuration(opts.historyRetain)
		if err != nil || d <= 0 {
			fmt.Fprintf(stderr, "vibe-usage: invalid --history-retain %q: use a positive duration like 720h\n", opts.historyRetain)
			return opts, errors.New("invalid --history-retain")
		}
		opts.retainAfter = opts.now().Add(-d)
	}
	if opts.pricesPath == "" {
		if dir, err := os.UserConfigDir(); err == nil {
			opts.pricesPath = filepath.Join(dir, "vibe-usage", "prices.json")
		}
	}
	if opts.pricesCachePath == "" {
		if dir, err := os.UserCacheDir(); err == nil {
			opts.pricesCachePath = filepath.Join(dir, "vibe-usage", "mistral-prices.json")
		}
	}
	if opts.statePath == "" {
		if dir, err := os.UserCacheDir(); err == nil {
			opts.statePath = filepath.Join(dir, "vibe-usage", "state.json")
		}
	}
	if opts.historyPath == "" {
		if dir, err := os.UserCacheDir(); err == nil {
			opts.historyPath = filepath.Join(dir, "vibe-usage", "history.jsonl")
		}
	}
	if opts.delta && opts.statePath == "" {
		fmt.Fprintln(stderr, "vibe-usage: cannot determine a state file location; pass --state")
		return opts, errors.New("no state file path")
	}
	if opts.history && opts.historyPath == "" {
		fmt.Fprintln(stderr, "vibe-usage: cannot determine a history file location; pass --history-file")
		return opts, errors.New("no history file path")
	}

	if opts.project != "" {
		absolute, err := filepath.Abs(opts.project)
		if err != nil {
			fmt.Fprintln(stderr, "vibe-usage:", err)
			return opts, err
		}
		opts.project = absolute
	}

	if opts.historyPath != "" {
		absoluteHistory, err := filepath.Abs(opts.historyPath)
		if err != nil {
			fmt.Fprintln(stderr, "vibe-usage:", err)
			return opts, err
		}
		opts.historyPath = absoluteHistory
	}

	absoluteHome, err := filepath.Abs(opts.vibeHome)
	if err != nil {
		fmt.Fprintln(stderr, "vibe-usage:", err)
		return opts, err
	}
	opts.vibeHome = absoluteHome
	return opts, nil
}

func defaultVibeHome() (string, error) {
	if home := os.Getenv("VIBE_HOME"); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("determine home directory: %w", err)
	}
	return filepath.Join(home, ".vibe"), nil
}

// timeFilterKind classifies a time selection by how it resolves against a
// clock value. Relative kinds move on every report; absolute kinds stay fixed.
type timeFilterKind int

const (
	filterNone timeFilterKind = iota
	filterToday
	filterWeek
	filterDuration // --since with a Go duration, e.g. 72h (relative)
	filterAbsolute // --since with a date or RFC3339 timestamp (fixed)
)

// timeFilter is the parsed but unresolved time selection. Storing the
// selection rather than a computed boundary lets watch mode and the dashboard
// re-resolve relative filters against one injected clock value per report, so
// "today" crosses local midnight and rolling windows advance on every tick.
type timeFilter struct {
	kind timeFilterKind
	dur  time.Duration // filterDuration
	abs  time.Time     // filterAbsolute
}

// relative reports whether the filter's boundary moves with the clock.
func (f timeFilter) relative() bool {
	switch f.kind {
	case filterToday, filterWeek, filterDuration:
		return true
	}
	return false
}

// resolve computes the lower-bound timestamp for one report. Recorded
// intervals are (start, end], so a boundary exactly equal to an interval end
// belongs to the preceding period; callers compare with After/Before
// consistently. Absolute selections ignore now and stay fixed.
func (f timeFilter) resolve(now time.Time) time.Time {
	switch f.kind {
	case filterToday:
		return localMidnight(now)
	case filterWeek:
		return now.Add(-7 * 24 * time.Hour)
	case filterDuration:
		return now.Add(-f.dur)
	case filterAbsolute:
		return f.abs
	}
	return time.Time{}
}

// parseTimeFilter builds the selection from the validated, mutually exclusive
// flag values. now is used only to reject invalid durations; the boundary
// itself is resolved later per report.
func parseTimeFilter(sinceRaw string, today, week bool, now time.Time) (timeFilter, error) {
	switch {
	case sinceRaw != "":
		if d, err := time.ParseDuration(sinceRaw); err == nil {
			if d <= 0 {
				return timeFilter{}, fmt.Errorf("invalid --since duration %q: must be positive", sinceRaw)
			}
			return timeFilter{kind: filterDuration, dur: d}, nil
		}
		if t, err := time.ParseInLocation("2006-01-02", sinceRaw, time.Local); err == nil {
			return timeFilter{kind: filterAbsolute, abs: t}, nil
		}
		if t, err := time.Parse(time.RFC3339, sinceRaw); err == nil {
			return timeFilter{kind: filterAbsolute, abs: t}, nil
		}
		return timeFilter{}, fmt.Errorf("invalid --since value %q: use a duration like 72h, a date like 2006-01-02, or an RFC3339 timestamp", sinceRaw)
	case today:
		return timeFilter{kind: filterToday}, nil
	case week:
		return timeFilter{kind: filterWeek}, nil
	}
	return timeFilter{kind: filterNone}, nil
}

// parseSince parses a --since value: a Go duration ("72h"), a date
// ("2006-01-02", interpreted as local midnight), or an RFC3339 timestamp.
func parseSince(value string, now time.Time) (time.Time, error) {
	if d, err := time.ParseDuration(value); err == nil {
		if d <= 0 {
			return time.Time{}, fmt.Errorf("invalid --since duration %q: must be positive", value)
		}
		return now.Add(-d), nil
	}
	if t, err := time.ParseInLocation("2006-01-02", value, time.Local); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid --since value %q: use a duration like 72h, a date like 2006-01-02, or an RFC3339 timestamp", value)
}

func localMidnight(now time.Time) time.Time {
	local := now.Local()
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.Local)
}

// localMonthStart returns local midnight on the first day of now's month.
func localMonthStart(now time.Time) time.Time {
	local := now.Local()
	return time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, time.Local)
}

func run(ctx context.Context, opts cliOptions, stdout, stderr io.Writer) error {
	cache := sessionCache{}
	var prevState *deltaState
	if opts.delta && !opts.history {
		state, err := loadDeltaState(opts.statePath)
		switch {
		case err != nil:
			fmt.Fprintf(stderr, "warning: %v; showing full totals and saving a new baseline\n", err)
		case state == nil:
			fmt.Fprintf(stderr, "note: no previous delta state at %s; showing full totals and saving a baseline\n", opts.statePath)
		}
		prevState = state
	}

	printReport := func() error {
		// One injected clock value per report: every filter, bucket and
		// comparison in this report shares the same "now".
		now := opts.now()

		// Prices are loaded per report through the cache-aware loader, so a
		// long-running watch refreshes according to the cache TTL without
		// downloading on every poll. The table is immutable within the report.
		var prices PriceTable
		var priceSource string
		var priceProv *PriceProvenance
		var priceWarnings []string
		if opts.cost {
			pr, err := loadReportPrices(opts, now)
			if err != nil {
				return err
			}
			prices = pr.Table
			priceSource = pr.Source
			priceWarnings = pr.Warnings
			prov := pr.Provenance
			priceProv = &prov
		}

		sessions, loadWarnings, err := loadSessionsCached(opts.vibeHome, cache)
		if err != nil {
			return err
		}
		// Pricing warnings are data-quality warnings: they propagate into the
		// shared report (stderr, JSON, dashboard) and apply to --strict.
		loadWarnings = append(loadWarnings, priceWarnings...)

		reportSessions := sessions
		var deltaSince *time.Time
		var snapshots []historySnapshot
		historyInfo := HistoryInfo{}
		var historyNotices []string
		if opts.history {
			recorded, recordErr := recordHistorySnapshot(opts.historyPath, opts.statePath, sessions, now)
			if recordErr != nil {
				return recordErr
			}
			snapshots = recorded.snapshots
			historyInfo = recorded.info
			historyNotices = recorded.notices
			loadWarnings = append(loadWarnings, recorded.warnings...)
		}
		if opts.delta && !opts.history {
			var clamped int
			reportSessions, clamped = computeDeltas(sessions, prevState)
			if clamped > 0 {
				loadWarnings = append(loadWarnings, fmt.Sprintf("%d session(s) had decreasing counters; deltas clamped to zero", clamped))
			}
			if prevState != nil {
				since := prevState.SavedAt
				deltaSince = &since
			}
		}

		// Re-resolve relative time filters against this report's clock so
		// --today crosses local midnight and rolling windows advance on every
		// tick. Absolute dates and RFC3339 timestamps stay fixed.
		since := opts.since
		if opts.filter.kind != filterNone {
			since = opts.filter.resolve(now)
		}

		reportOptions := ReportOptions{
			Session:         opts.session,
			RootsOnly:       opts.rootsOnly,
			Project:         opts.project,
			IncludeArchived: opts.includeArchived,
			Since:           since,
			DeltaSince:      deltaSince,
			Top:             opts.top,
			GroupBy:         opts.groupBy,
			HistoryRequired: opts.budget > 0,
			Cost:            opts.cost,
			Prices:          prices,
			PriceSource:     priceSource,
			PriceProvenance: priceProv,
			Budget:          opts.budget,
			BudgetPeriod:    opts.budgetPeriod,
			// A legacy delta is a measured interval only when a prior state
			// file existed; the first run shows lifetime counters instead.
			LegacyDeltaValid: opts.delta && !opts.history && prevState != nil,
		}
		if opts.history && opts.delta && len(snapshots) >= 2 {
			since := snapshots[len(snapshots)-2].RecordedAt
			reportOptions.DeltaSince = &since
		}
		report, err := buildReportWithHistory(opts.vibeHome, reportSessions, snapshots, opts.history, opts.delta, historyInfo, loadWarnings, reportOptions, now)
		if err != nil {
			return err
		}
		report.Notices = append(report.Notices, historyNotices...)
		report.Warnings = dedupeStrings(report.Warnings)
		report.Notices = dedupeStrings(report.Notices)
		// Named budget rules (C1): each keeps its own population and period,
		// evaluated against the recorded timeline independently of the visible
		// report window.
		if len(opts.budgetRules) > 0 {
			named := evalNamedBudgets(opts.budgetRules, sessions, snapshots, prices, now, opts.cost)
			sortNamedBudgets(named)
			report.NamedBudgets = named
		}
		// Opt-in expanded insights: derived locally from the report and the
		// recorded timeline, never from an external service.
		if opts.insights && opts.cost {
			// Derived analytics use the report's non-time filters so a project,
			// model, or session filter isolates the forecast and comparison to
			// the same population as the totals (A1/A5).
			var daily []dailySpend
			var analyticsEvents []historyEvent
			if opts.history && len(snapshots) >= 2 {
				analyticsEvents = filteredAnalyticsEvents(sessions, snapshots, reportOptions, now)
				daily = dailyCostBucketsFromEvents(snapshots, analyticsEvents, prices, now)
			}
			var dataAge time.Duration
			if historyInfo.LatestAt != nil {
				dataAge = now.Sub(*historyInfo.LatestAt)
			}
			// The CLI reads the full timeline, so the first snapshot is the true
			// first record used to detect incomplete comparison coverage.
			var historyStart time.Time
			if historyInfo.StartedAt != nil {
				historyStart = *historyInfo.StartedAt
			} else if len(snapshots) > 0 {
				historyStart = snapshots[0].RecordedAt
			}
			// Equivalent-window comparison follows the active time filter.
			kind, _ := CompareKindForFilter(opts.filter, since, now)
			report.Insights = buildInsightsFull(report, InsightsOptions{
				Snapshots:     snapshots,
				HistoryStart:  historyStart,
				DailyCosts:    daily,
				Now:           now,
				Prices:        prices,
				PriceSource:   priceSource,
				DataAge:       dataAge,
				Budget:        opts.budget,
				CompareKind:   kind,
				SimulateModel: opts.simulateModel,
				Events:        analyticsEvents,
			})
		}
		if opts.strict && len(report.Warnings) > 0 {
			return fmt.Errorf("strict mode: %d warning(s): %s", len(report.Warnings), strings.Join(report.Warnings, "; "))
		}
		for _, warning := range report.Warnings {
			fmt.Fprintln(stderr, "warning:", warning)
		}
		for _, notice := range report.Notices {
			fmt.Fprintln(stderr, "note:", notice)
		}

		switch {
		case opts.json:
			encoder := json.NewEncoder(stdout)
			if !opts.watch {
				encoder.SetIndent("", "  ")
			}
			if err := encoder.Encode(report); err != nil {
				return err
			}
		case opts.csv:
			if err := printCSV(stdout, report); err != nil {
				return err
			}
		case opts.compact:
			if err := printCompact(stdout, report); err != nil {
				return err
			}
		default:
			if err := printHuman(stdout, report, opts.breakdown); err != nil {
				return err
			}
		}

		if opts.delta && !opts.history {
			if err := saveDeltaState(opts.statePath, sessions, now); err != nil {
				return fmt.Errorf("save delta state: %w", err)
			}
			prevState = snapshotState(sessions, now)
		}

		// Exit 3 only for a valid over-budget report, after output is emitted.
		// An unavailable budget (for example, a recorded-period budget with
		// only a baseline) never produces an over-budget exit.
		if report.Budget != nil && report.Budget.Status == "over" {
			return &budgetError{cost: report.Summary.CostUSD, budget: opts.budget}
		}
		// Named budget rules (C1): exit 3 when any enforceable active rule has
		// genuinely exceeded its limit, after the complete report is emitted.
		for _, nb := range report.NamedBudgets {
			if nb.Status == "over" {
				return &budgetError{cost: nb.Spent, budget: nb.Budget}
			}
		}
		return nil
	}

	if err := printReport(); err != nil {
		return err
	}
	if !opts.watch {
		return nil
	}

	fmt.Fprintf(stderr, "Watching %s every %s; press Ctrl+C to stop.\n", opts.vibeHome, opts.interval)
	ticker := time.NewTicker(opts.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if !opts.json && !opts.csv && !opts.compact {
				if opts.clearScreen {
					fmt.Fprint(stdout, "\x1b[H\x1b[2J")
				} else {
					fmt.Fprintln(stdout)
				}
			}
			if err := printReport(); err != nil {
				return err
			}
		}
	}
}

func printHuman(w io.Writer, report Report, showBreakdown bool) error {
	fmt.Fprintf(w, "Generated at: %s\n", report.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(w, "Vibe home: %s\n", report.VibeHome)
	fmt.Fprintf(w, "Scope: %s\n", strings.Join(buildScopeParts(report), ", "))
	if report.History != nil {
		fmt.Fprintf(w, "History: %s\n", historySummary(report.History))
	}
	if report.LifetimeBasis {
		// Live cumulative counters are never measured period spend; label them
		// so a filtered live view is not mistaken for recorded usage.
		fmt.Fprintf(w, "Basis: lifetime usage of sessions active during this period (cumulative counters, not recorded period spend)\n")
	}
	fmt.Fprintf(w, "Sessions: %d (%d root, %d subagent)\n", report.Summary.Sessions, report.Summary.RootSessions, report.Summary.ChildSessions)
	fmt.Fprintf(w, "Input tokens: %s\n", formatInt(report.Summary.InputTokens))
	fmt.Fprintf(w, "Output tokens: %s\n", formatInt(report.Summary.OutputTokens))
	fmt.Fprintf(w, "Total tokens: %s\n", formatInt(report.Summary.TotalTokens))
	fmt.Fprintf(w, "Cached input tokens: %s (included in input)\n", formatInt(report.Summary.CachedInputTokens))
	if report.Summary.InputTokens > 0 {
		fmt.Fprintf(w, "Cache hit rate: %.1f%%\n", report.Summary.CacheHitRate*100)
	}
	if report.Summary.ContextTokens > 0 {
		fmt.Fprintf(w, "Context tokens (current windows): %s\n", formatInt(report.Summary.ContextTokens))
	}
	if report.CostEnabled {
		fmt.Fprintf(w, "Estimated cost: $%.2f (prices: %s)\n", report.Summary.CostUSD, report.PriceSource)
	}
	if report.Budget != nil {
		printBudgetStatus(w, report.Budget)
	}
	if len(report.NamedBudgets) > 0 {
		fmt.Fprintln(w, namedBudgetSummary(report.NamedBudgets))
	}
	fmt.Fprintln(w)

	var err error
	if report.Scope.GroupBy != "" {
		err = printGroups(w, report)
	} else {
		err = printSessions(w, report)
	}
	if err != nil {
		return err
	}
	if showBreakdown {
		if err := printBreakdown(w, report); err != nil {
			return err
		}
	}
	if report.Insights != nil {
		return printInsights(w, report.Insights)
	}
	return nil
}

// printInsights writes the opt-in expanded insights section. Estimates state
// their assumptions and unavailable forecasts state their reason.
func printInsights(w io.Writer, ins *Insights) error {
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Insights:")
	if ins.CacheHitRateOK {
		fmt.Fprintf(w, "  Cache hit rate: %.1f%%\n", ins.CacheHitRate*100)
	}
	if ins.CacheSavingsNote != "" {
		fmt.Fprintf(w, "  Estimated cache savings: $%.2f (%s)\n", ins.CacheSavingsUSD, ins.CacheSavingsNote)
	}
	if ins.CacheHitRateChangePP != nil {
		fmt.Fprintf(w, "  Cache hit-rate change: %+.1f pp (%s)\n", *ins.CacheHitRateChangePP, ins.CacheHitRateChangeNote)
	}
	if len(ins.TopModels) > 0 {
		fmt.Fprintln(w, "  Top models by estimated cost:")
		for i, m := range ins.TopModels {
			if i >= 5 {
				break
			}
			inferred := ""
			if m.Inferred {
				inferred = " (inferred)"
			}
			fmt.Fprintf(w, "    %s: $%.2f (%.1f%% of cost)%s\n", m.Key, m.CostUSD, m.CostShare*100, inferred)
		}
	}
	if ins.Comparison != nil {
		cmp := ins.Comparison
		fmt.Fprintf(w, "  Comparison (%s): %s $%.2f / %s tokens vs %s $%.2f / %s tokens\n",
			cmp.Kind, cmp.CurrentLabel, cmp.CurrentCost, formatInt(cmp.CurrentTokens),
			cmp.PreviousLabel, cmp.PreviousCost, formatInt(cmp.PreviousTokens))
		switch {
		case cmp.CostDeltaPct != nil:
			fmt.Fprintf(w, "    Cost change: %+.1f%%; token change: %s\n", *cmp.CostDeltaPct, formatDeltaPct(cmp.TokenDeltaPct))
		case cmp.SuppressedReason != "":
			fmt.Fprintf(w, "    Change suppressed: %s\n", cmp.SuppressedReason)
		}
		if cmp.Note != "" {
			fmt.Fprintf(w, "    Note: %s\n", cmp.Note)
		}
	}
	if len(ins.HeavySessions) > 0 {
		fmt.Fprintln(w, "  Heavy sessions (dominant estimated cost):")
		for _, h := range ins.HeavySessions {
			fmt.Fprintf(w, "    %s: $%.2f (%.1f%% of cost) — %s\n", h.ID, h.CostUSD, h.CostShare*100, h.Reason)
		}
	}
	if len(ins.CheaperModels) > 0 {
		fmt.Fprintln(w, "  Cheaper-model what-ifs (same volumes, known prices):")
		for _, s := range ins.CheaperModels {
			fmt.Fprintf(w, "    %s -> %s: $%.2f -> $%.2f (save $%.2f)\n", s.FromModel, s.ToModel, s.CurrentCostUSD, s.SimulatedCostUSD, s.DifferenceUSD)
		}
		fmt.Fprintf(w, "    %s\n", ins.CheaperModels[0].Assumptions)
	}
	if ins.Simulation != nil {
		s := ins.Simulation
		fmt.Fprintf(w, "  What-if (%s -> %s): $%.2f -> $%.2f (difference $%.2f)\n", s.FromModel, s.ToModel, s.CurrentCostUSD, s.SimulatedCostUSD, s.DifferenceUSD)
		fmt.Fprintf(w, "    %s\n", s.Assumptions)
	}
	if ins.RootCosts != nil && ins.RootCosts.TotalUSD > 0 {
		fmt.Fprintf(w, "  Root/subagent costs: %s\n", ins.RootCosts.rootCostSummaryLine())
		for _, root := range ins.RootCosts.Roots {
			fmt.Fprintf(w, "    %s: direct $%.2f, inclusive $%.2f\n", root.ID, root.DirectCostUSD, root.InclusiveCostUSD)
		}
	}
	if len(ins.Anomalies) > 0 {
		fmt.Fprintln(w, "  Unusual daily spending:")
		for _, a := range ins.Anomalies {
			fmt.Fprintf(w, "    %s: $%.2f (expected ~$%.2f, +$%.2f) — %s\n", a.Date, a.MeasuredUSD, a.ExpectedMedianUSD, a.AbsoluteChangeUSD, a.Reason)
		}
	}
	if ins.Forecast != nil {
		if ins.Forecast.Status == "ok" {
			quality := ""
			if ins.Forecast.Quality != "" {
				quality = fmt.Sprintf("; quality %s", ins.Forecast.Quality)
			}
			fmt.Fprintf(w, "  Forecast: projected month $%.2f (MTD $%.2f, avg $%.2f/day over %d days%s; %s)\n",
				ins.Forecast.ProjectedMonthUSD, ins.Forecast.MonthToDateUSD, ins.Forecast.AvgDailyUSD, ins.Forecast.EligibleDays, quality, ins.Forecast.Method)
			if ins.Forecast.QualityReason != "" {
				fmt.Fprintf(w, "    Quality: %s — %s\n", ins.Forecast.Quality, ins.Forecast.QualityReason)
			}
			if ins.Forecast.EstimatedTodayUSD > 0 {
				fmt.Fprintf(w, "    Estimated spend today: $%.2f\n", ins.Forecast.EstimatedTodayUSD)
			}
			if ins.Forecast.TimeToBudgetNote != "" {
				fmt.Fprintf(w, "    Time to budget: %s\n", ins.Forecast.TimeToBudgetNote)
			}
		} else {
			fmt.Fprintf(w, "  Forecast: unavailable — %s\n", ins.Forecast.Reason)
		}
	}
	return nil
}

// formatDeltaPct renders an optional percentage delta, or a dash when it was
// suppressed.
func formatDeltaPct(p *float64) string {
	if p == nil {
		return "suppressed"
	}
	return fmt.Sprintf("%+.1f%%", *p)
}

// printBudgetStatus writes the human-readable budget line. An unavailable
// budget states the reason instead of implying the budget was checked. Fixed
// calendar budgets name their window and reset so the figure is never mistaken
// for the visible report period; partial coverage is stated as a lower bound.
func printBudgetStatus(w io.Writer, b *BudgetStatus) {
	scope := b.Scope
	if b.Period != "" && b.Period != "report" {
		scope = budgetPeriodLabel(b.Period) + " (" + b.Period + "): " + scope
		if b.ResetAt != nil {
			scope += "; resets " + b.ResetAt.Local().Format("2006-01-02 15:04 MST")
		}
	}
	note := ""
	if b.Note != "" {
		note = " — " + b.Note
	}
	switch b.Status {
	case "over":
		fmt.Fprintf(w, "Budget: OVER — observed spend $%.2f exceeds the $%.2f budget by $%.2f (%s)%s\n",
			b.Spent, b.Budget, b.Spent-b.Budget, scope, note)
	case "ok":
		fmt.Fprintf(w, "Budget: within budget — $%.2f of $%.2f spent, $%.2f remaining (%s)%s\n",
			b.Spent, b.Budget, b.Remaining, scope, note)
	default:
		fmt.Fprintf(w, "Budget: unavailable — %s\n", b.Reason)
	}
}

// buildScopeParts describes the report's selection for display, shared by the
// CLI output and the web UI.
func buildScopeParts(report Report) []string {
	var parts []string
	switch {
	case report.Scope.Session != "":
		parts = append(parts, "session "+report.Scope.Session)
	case report.Scope.RootsOnly:
		parts = append(parts, "root sessions only")
	default:
		parts = append(parts, "all sessions")
	}
	if report.Scope.Project != "" {
		parts = append(parts, "project "+report.Scope.Project)
	}
	if report.Scope.Since != nil {
		label := "active since "
		if report.History != nil && report.History.RecordedDeltas {
			label = "recorded since "
		}
		parts = append(parts, label+report.Scope.Since.Local().Format("2006-01-02 15:04"))
	}
	if report.Scope.DeltaSince != nil {
		parts = append(parts, "delta since "+report.Scope.DeltaSince.Local().Format("2006-01-02 15:04:05"))
	}
	if report.Scope.GroupBy != "" {
		parts = append(parts, "grouped by "+report.Scope.GroupBy)
	}
	if report.Scope.IncludeArchived {
		parts = append(parts, "including archived")
	}
	if report.History != nil && report.History.RecordedDeltas {
		parts = append(parts, "recorded history")
	}
	return parts
}

func printSessions(w io.Writer, report Report) error {
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	header := "SESSION\tTITLE\tSTATUS\tMODEL\tPROJECT\tCONTEXT\tINPUT\tOUTPUT\tTOTAL\tSHARE"
	if report.CostEnabled {
		header += "\tCOST"
	}
	fmt.Fprintln(table, header)
	for _, session := range report.Sessions {
		title := session.Title
		if title == "" {
			title = "-"
		}
		status := session.Status
		if status == "" {
			status = "-"
		}
		model := displayModel(session)
		modelLimit := 20
		if session.ModelInherited {
			modelLimit = 32
		}
		project := session.WorkingDirectory
		if project == "" {
			project = "-"
		}
		context := "-"
		if session.Context != nil {
			context = formatInt(session.Context.TotalTokens)
		}
		row := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s",
			truncate(session.ID, 14),
			truncate(title, 24),
			truncate(status, 8),
			truncate(model, modelLimit),
			truncateLeft(project, 24),
			context,
			formatInt(session.Usage.InputTokens),
			formatInt(session.Usage.OutputTokens),
			formatInt(session.Usage.TotalTokens),
			shareOf(session.Usage.TotalTokens, report.Summary.TotalTokens),
		)
		if report.CostEnabled {
			row += fmt.Sprintf("\t$%.2f", session.CostUSD)
		}
		fmt.Fprintln(table, row)
	}
	if err := table.Flush(); err != nil {
		return err
	}
	if report.Scope.Top > 0 && report.Summary.Sessions > report.Scope.Top {
		fmt.Fprintf(w, "\nShowing top %d of %d sessions by total tokens.\n", report.Scope.Top, report.Summary.Sessions)
	}
	return nil
}

func printGroups(w io.Writer, report Report) error {
	label := map[string]string{"model": "MODEL", "project": "PROJECT", "day": "DAY"}[report.Scope.GroupBy]
	if label == "" {
		label = "GROUP"
	}
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	header := label + "\tSESSIONS\tINPUT\tOUTPUT\tTOTAL\tSHARE"
	if report.CostEnabled {
		header += "\tCOST"
	}
	fmt.Fprintln(table, header)
	for _, group := range report.Groups {
		key := truncate(group.Key, 32)
		if report.Scope.GroupBy == "project" {
			key = truncateLeft(group.Key, 32)
		}
		row := fmt.Sprintf("%s\t%d\t%s\t%s\t%s\t%s",
			key,
			group.Sessions,
			formatInt(group.Usage.InputTokens),
			formatInt(group.Usage.OutputTokens),
			formatInt(group.Usage.TotalTokens),
			shareOf(group.Usage.TotalTokens, report.Summary.TotalTokens),
		)
		if report.CostEnabled {
			row += fmt.Sprintf("\t$%.2f", group.CostUSD)
		}
		fmt.Fprintln(table, row)
	}
	return table.Flush()
}

func printBreakdown(w io.Writer, report Report) error {
	fmt.Fprintln(w)
	if report.Breakdown == nil {
		fmt.Fprintln(w, "Context breakdown: no data (no context-breakdown.json for the selected sessions).")
		return nil
	}
	b := report.Breakdown
	fmt.Fprintf(w, "Context breakdown (from context-breakdown.json, %d sessions):\n", b.Sessions)
	total := b.System + b.Tools + b.Skills + b.Conversation
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "CATEGORY\tTOKENS\tSHARE")
	for _, row := range []struct {
		name   string
		tokens int64
	}{
		{"system", b.System},
		{"tools", b.Tools},
		{"skills", b.Skills},
		{"conversation", b.Conversation},
	} {
		fmt.Fprintf(table, "%s\t%s\t%s\n", row.name, formatInt(row.tokens), shareOf(row.tokens, total))
	}
	return table.Flush()
}

// dedupeStrings removes duplicate strings while preserving first-seen order,
// so repeated warnings from loading and reporting surface once.
func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// shareOf formats part as a percentage of total, or "-" when total is zero.
func shareOf(part, total int64) string {
	if total <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(part)/float64(total))
}

func formatInt(value int64) string {
	text := strconv.FormatInt(value, 10)
	start := 0
	if strings.HasPrefix(text, "-") {
		start = 1
	}
	for i := len(text) - 3; i > start; i -= 3 {
		text = text[:i] + "," + text[i:]
	}
	return text
}

func truncate(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	if limit <= 3 {
		return string(runes[:limit])
	}
	return string(runes[:limit-3]) + "..."
}

// truncateLeft keeps the end of value, which matters for file paths where the
// significant part is the last element.
func truncateLeft(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	if limit <= 3 {
		return string(runes[len(runes)-limit:])
	}
	return "..." + string(runes[len(runes)-limit+3:])
}
