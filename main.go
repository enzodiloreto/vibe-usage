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
	vibeHome    string
	session     string
	rootsOnly   bool
	json        bool
	watch       bool
	interval    time.Duration
	version     bool
	top         int
	groupBy     string
	since       time.Time
	cost        bool
	pricesPath  string
	pricesSet   bool
	strict      bool
	clearScreen bool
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
	if f, ok := stdout.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			opts.clearScreen = true
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, opts, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, "vibe-usage:", err)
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

func parseFlags(args []string, stderr io.Writer) (cliOptions, error) {
	opts := cliOptions{}
	defaultHome, err := defaultVibeHome()
	if err != nil {
		fmt.Fprintln(stderr, "vibe-usage:", err)
		return opts, err
	}

	var byModel, byProject, byDay bool
	var sinceRaw string
	var today, week bool

	flags := flag.NewFlagSet("vibe-usage", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&opts.vibeHome, "vibe-home", defaultHome, "Vibe home directory (defaults to $VIBE_HOME or ~/.vibe)")
	flags.StringVar(&opts.session, "session", "", "show one session by full ID or unique ID prefix")
	flags.BoolVar(&opts.rootsOnly, "roots-only", false, "exclude subagent sessions from the total")
	flags.BoolVar(&opts.json, "json", false, "emit JSON (JSON Lines when combined with --watch)")
	flags.BoolVar(&opts.watch, "watch", false, "refresh usage until interrupted")
	flags.DurationVar(&opts.interval, "interval", 5*time.Second, "refresh interval for --watch")
	flags.BoolVar(&opts.version, "version", false, "print version and exit")
	flags.IntVar(&opts.top, "top", 0, "show only the top N sessions by total tokens (0 = all)")
	flags.BoolVar(&byModel, "by-model", false, "aggregate usage by model")
	flags.BoolVar(&byProject, "by-project", false, "aggregate usage by project (working directory)")
	flags.BoolVar(&byDay, "by-day", false, "aggregate usage by day (local time)")
	flags.StringVar(&sinceRaw, "since", "", "only include sessions active since a duration (72h), date (2006-01-02), or RFC3339 time")
	flags.BoolVar(&today, "today", false, "only include sessions active since local midnight")
	flags.BoolVar(&week, "week", false, "only include sessions active in the last 7 days (rolling)")
	flags.BoolVar(&opts.cost, "cost", false, "estimate cost in USD using a price table")
	flags.StringVar(&opts.pricesPath, "prices", "", "price table JSON file (default: <user config dir>/vibe-usage/prices.json)")
	flags.BoolVar(&opts.strict, "strict", false, "exit non-zero if any session file produces warnings")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: vibe-usage [flags]")
		fmt.Fprintln(stderr, "\nRead token counters from Vibe's local session summaries.")
		fmt.Fprintln(stderr, "\nFlags:")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "vibe-usage: unexpected positional arguments:", strings.Join(flags.Args(), " "))
		flags.Usage()
		return opts, errors.New("unexpected positional arguments")
	}
	if opts.interval <= 0 {
		fmt.Fprintln(stderr, "vibe-usage: --interval must be greater than zero")
		return opts, errors.New("invalid interval")
	}
	if opts.top < 0 {
		fmt.Fprintln(stderr, "vibe-usage: --top must be zero or greater")
		return opts, errors.New("invalid top")
	}

	groupFlags := 0
	for _, set := range []bool{byModel, byProject, byDay} {
		if set {
			groupFlags++
		}
	}
	if groupFlags > 1 {
		fmt.Fprintln(stderr, "vibe-usage: use only one of --by-model, --by-project, --by-day")
		return opts, errors.New("conflicting group-by flags")
	}
	switch {
	case byModel:
		opts.groupBy = "model"
	case byProject:
		opts.groupBy = "project"
	case byDay:
		opts.groupBy = "day"
	}

	timeFlags := 0
	for _, set := range []bool{sinceRaw != "", today, week} {
		if set {
			timeFlags++
		}
	}
	if timeFlags > 1 {
		fmt.Fprintln(stderr, "vibe-usage: use only one of --since, --today, --week")
		return opts, errors.New("conflicting time filters")
	}
	now := time.Now()
	switch {
	case sinceRaw != "":
		since, err := parseSince(sinceRaw, now)
		if err != nil {
			fmt.Fprintln(stderr, "vibe-usage:", err)
			return opts, err
		}
		opts.since = since
	case today:
		opts.since = localMidnight(now)
	case week:
		opts.since = now.Add(-7 * 24 * time.Hour)
	}

	flags.Visit(func(f *flag.Flag) {
		if f.Name == "prices" {
			opts.pricesSet = true
		}
	})
	if opts.pricesPath == "" {
		if dir, err := os.UserConfigDir(); err == nil {
			opts.pricesPath = filepath.Join(dir, "vibe-usage", "prices.json")
		}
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

func run(ctx context.Context, opts cliOptions, stdout, stderr io.Writer) error {
	var prices PriceTable
	priceSource := ""
	if opts.cost {
		var warnings []string
		var err error
		prices, priceSource, warnings, err = loadPrices(opts.pricesPath, opts.pricesSet)
		for _, warning := range warnings {
			fmt.Fprintln(stderr, "warning:", warning)
		}
		if err != nil {
			return err
		}
	}

	cache := sessionCache{}
	printReport := func() error {
		sessions, loadWarnings, err := loadSessionsCached(opts.vibeHome, cache)
		if err != nil {
			return err
		}
		report, err := buildReport(opts.vibeHome, sessions, loadWarnings, ReportOptions{
			Session:     opts.session,
			RootsOnly:   opts.rootsOnly,
			Since:       opts.since,
			Top:         opts.top,
			GroupBy:     opts.groupBy,
			Cost:        opts.cost,
			Prices:      prices,
			PriceSource: priceSource,
		}, time.Now())
		if err != nil {
			return err
		}
		if opts.strict && len(report.Warnings) > 0 {
			return fmt.Errorf("strict mode: %d warning(s): %s", len(report.Warnings), strings.Join(report.Warnings, "; "))
		}
		for _, warning := range report.Warnings {
			fmt.Fprintln(stderr, "warning:", warning)
		}
		if opts.json {
			encoder := json.NewEncoder(stdout)
			if !opts.watch {
				encoder.SetIndent("", "  ")
			}
			return encoder.Encode(report)
		}
		return printHuman(stdout, report)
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
			if !opts.json {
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

func printHuman(w io.Writer, report Report) error {
	var scopeParts []string
	switch {
	case report.Scope.Session != "":
		scopeParts = append(scopeParts, "session "+report.Scope.Session)
	case report.Scope.RootsOnly:
		scopeParts = append(scopeParts, "root sessions only")
	default:
		scopeParts = append(scopeParts, "all sessions")
	}
	if report.Scope.Since != nil {
		scopeParts = append(scopeParts, "active since "+report.Scope.Since.Local().Format("2006-01-02 15:04"))
	}
	if report.Scope.GroupBy != "" {
		scopeParts = append(scopeParts, "grouped by "+report.Scope.GroupBy)
	}

	fmt.Fprintf(w, "Generated at: %s\n", report.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(w, "Vibe home: %s\n", report.VibeHome)
	fmt.Fprintf(w, "Scope: %s\n", strings.Join(scopeParts, ", "))
	fmt.Fprintf(w, "Sessions: %d (%d root, %d subagent)\n", report.Summary.Sessions, report.Summary.RootSessions, report.Summary.ChildSessions)
	fmt.Fprintf(w, "Input tokens: %s\n", formatInt(report.Summary.InputTokens))
	fmt.Fprintf(w, "Output tokens: %s\n", formatInt(report.Summary.OutputTokens))
	fmt.Fprintf(w, "Total tokens: %s\n", formatInt(report.Summary.TotalTokens))
	fmt.Fprintf(w, "Cached input tokens: %s (included in input)\n", formatInt(report.Summary.CachedInputTokens))
	if report.Summary.InputTokens > 0 {
		fmt.Fprintf(w, "Cache hit rate: %.1f%%\n", report.Summary.CacheHitRate*100)
	}
	if report.CostEnabled {
		fmt.Fprintf(w, "Estimated cost: $%.2f (prices: %s)\n", report.Summary.CostUSD, report.PriceSource)
	}
	fmt.Fprintln(w)

	if report.Scope.GroupBy != "" {
		return printGroups(w, report)
	}
	return printSessions(w, report)
}

func printSessions(w io.Writer, report Report) error {
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	header := "SESSION\tTITLE\tSTATUS\tMODEL\tPROJECT\tINPUT\tOUTPUT\tTOTAL"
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
		model := session.Model
		if model == "" {
			model = "-"
		}
		project := session.WorkingDirectory
		if project == "" {
			project = "-"
		}
		row := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s",
			truncate(session.ID, 14),
			truncate(title, 24),
			truncate(status, 8),
			truncate(model, 20),
			truncateLeft(project, 24),
			formatInt(session.Usage.InputTokens),
			formatInt(session.Usage.OutputTokens),
			formatInt(session.Usage.TotalTokens),
		)
		if report.CostEnabled {
			row += fmt.Sprintf("\t$%.2f", session.CostUSD)
		}
		fmt.Fprintln(table, row)
	}
	if err := table.Flush(); err != nil {
		return err
	}
	if report.Scope.Top > 0 && report.Summary.Sessions > len(report.Sessions) {
		fmt.Fprintf(w, "\nShowing top %d of %d sessions by total tokens.\n", len(report.Sessions), report.Summary.Sessions)
	}
	return nil
}

func printGroups(w io.Writer, report Report) error {
	label := map[string]string{"model": "MODEL", "project": "PROJECT", "day": "DAY"}[report.Scope.GroupBy]
	if label == "" {
		label = "GROUP"
	}
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	header := label + "\tSESSIONS\tINPUT\tOUTPUT\tTOTAL"
	if report.CostEnabled {
		header += "\tCOST"
	}
	fmt.Fprintln(table, header)
	for _, group := range report.Groups {
		key := truncate(group.Key, 32)
		if report.Scope.GroupBy == "project" {
			key = truncateLeft(group.Key, 32)
		}
		row := fmt.Sprintf("%s\t%d\t%s\t%s\t%s",
			key,
			group.Sessions,
			formatInt(group.Usage.InputTokens),
			formatInt(group.Usage.OutputTokens),
			formatInt(group.Usage.TotalTokens),
		)
		if report.CostEnabled {
			row += fmt.Sprintf("\t$%.2f", group.CostUSD)
		}
		fmt.Fprintln(table, row)
	}
	return table.Flush()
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
