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
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

type cliOptions struct {
	vibeHome  string
	session   string
	rootsOnly bool
	json      bool
	watch     bool
	interval  time.Duration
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, opts, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, "vibe-usage:", err)
		return 1
	}
	return 0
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
	flags.StringVar(&opts.vibeHome, "vibe-home", defaultHome, "Vibe home directory (defaults to $VIBE_HOME or ~/.vibe)")
	flags.StringVar(&opts.session, "session", "", "show one session by full ID or unique ID prefix")
	flags.BoolVar(&opts.rootsOnly, "roots-only", false, "exclude subagent sessions from the total")
	flags.BoolVar(&opts.json, "json", false, "emit JSON (JSON Lines when combined with --watch)")
	flags.BoolVar(&opts.watch, "watch", false, "refresh usage until interrupted")
	flags.DurationVar(&opts.interval, "interval", 5*time.Second, "refresh interval for --watch")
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

func run(ctx context.Context, opts cliOptions, stdout, stderr io.Writer) error {
	printReport := func() error {
		sessions, warnings, err := loadSessions(opts.vibeHome)
		if err != nil {
			return err
		}
		report, err := buildReport(opts.vibeHome, sessions, warnings, ReportOptions{
			Session:   opts.session,
			RootsOnly: opts.rootsOnly,
		}, time.Now())
		if err != nil {
			return err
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
				fmt.Fprintln(stdout)
			}
			if err := printReport(); err != nil {
				return err
			}
		}
	}
}

func printHuman(w io.Writer, report Report) error {
	scope := "all sessions"
	if report.Scope.RootsOnly {
		scope = "root sessions only"
	}
	if report.Scope.Session != "" {
		scope = "session " + report.Scope.Session
	}

	fmt.Fprintf(w, "Generated at: %s\n", report.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(w, "Vibe home: %s\n", report.VibeHome)
	fmt.Fprintf(w, "Scope: %s\n", scope)
	fmt.Fprintf(w, "Sessions: %d (%d root, %d subagent)\n", report.Summary.Sessions, report.Summary.RootSessions, report.Summary.ChildSessions)
	fmt.Fprintf(w, "Input tokens: %s\n", formatInt(report.Summary.InputTokens))
	fmt.Fprintf(w, "Output tokens: %s\n", formatInt(report.Summary.OutputTokens))
	fmt.Fprintf(w, "Total tokens: %s\n", formatInt(report.Summary.TotalTokens))
	fmt.Fprintf(w, "Cached input tokens: %s (included in input)\n\n", formatInt(report.Summary.CachedInputTokens))

	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "SESSION\tTITLE\tSTATUS\tINPUT\tOUTPUT\tTOTAL")
	for _, session := range report.Sessions {
		title := session.Title
		if title == "" {
			title = "-"
		}
		status := session.Status
		if status == "" {
			status = "-"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n",
			truncate(session.ID, 14),
			truncate(title, 36),
			truncate(status, 10),
			formatInt(session.Usage.InputTokens),
			formatInt(session.Usage.OutputTokens),
			formatInt(session.Usage.TotalTokens),
		)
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
