package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"flag"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeListingWithContext writes a listing-summary.json including contextUsage.
func writeListingWithContext(t *testing.T, home, dir, id string, usage, context Usage) {
	t.Helper()
	doc := map[string]any{
		"entry": map[string]any{
			"session": map[string]any{
				"id":     id,
				"title":  "Title for " + id,
				"status": map[string]any{"type": "idle"},
				"tokenUsage": map[string]any{
					"inputTokens":       usage.InputTokens,
					"outputTokens":      usage.OutputTokens,
					"totalTokens":       usage.TotalTokens,
					"cachedInputTokens": usage.CachedInputTokens,
				},
				"contextUsage": map[string]any{
					"inputTokens":       context.InputTokens,
					"outputTokens":      context.OutputTokens,
					"totalTokens":       context.TotalTokens,
					"cachedInputTokens": context.CachedInputTokens,
				},
			},
			"metadata": map[string]any{"cwd": "/tmp/" + id, "active_model": "test-model"},
		},
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "logs", "session", "unified", dir, "listing-summary.json"), string(data))
}

func TestContextLoading(t *testing.T) {
	home := t.TempDir()
	writeListingWithContext(t, home, "root-a", "root-a",
		Usage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
		Usage{InputTokens: 200, OutputTokens: 10, TotalTokens: 210, CachedInputTokens: 150})
	writeTestFile(t, filepath.Join(home, "logs", "session", "unified", "root-a", "context-breakdown.json"),
		`{"system": 100, "tools": 50, "skills": 0, "conversation": 60}`)

	sessions, warnings, err := loadSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(sessions) != 1 {
		t.Fatalf("got %d sessions, want 1", len(sessions))
	}
	s := sessions[0]
	if s.Context == nil || s.Context.TotalTokens != 210 || s.Context.CachedInputTokens != 150 {
		t.Errorf("Context = %+v, want total 210 cached 150", s.Context)
	}
	if s.ContextBreakdown == nil || s.ContextBreakdown.System != 100 || s.ContextBreakdown.Conversation != 60 {
		t.Errorf("ContextBreakdown = %+v", s.ContextBreakdown)
	}

	report, err := buildReport(home, sessions, nil, ReportOptions{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if report.Summary.ContextTokens != 210 {
		t.Errorf("Summary.ContextTokens = %d, want 210", report.Summary.ContextTokens)
	}
	if report.Breakdown == nil || report.Breakdown.Sessions != 1 ||
		report.Breakdown.System != 100 || report.Breakdown.Tools != 50 || report.Breakdown.Conversation != 60 {
		t.Errorf("Breakdown = %+v", report.Breakdown)
	}
}

func TestMetaContextAndArchived(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "logs", "session", "unified", "root-a")
	writeTestFile(t, filepath.Join(dir, "meta.json"), `{
		"session_id": "root-a",
		"start_time": "2026-12-01T10:00:00Z",
		"archived_at": "2026-12-20T10:00:00Z",
		"context_tokens": 4242,
		"token_usage": {"input_tokens": 10, "output_tokens": 5, "total_tokens": 15}
	}`)

	sessions, warnings, err := loadSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	s := sessions[0]
	if !s.Archived {
		t.Error("session should be archived")
	}
	if s.Context == nil || s.Context.TotalTokens != 4242 {
		t.Errorf("Context = %+v, want total 4242 from context_tokens", s.Context)
	}
	if s.CreatedAt == nil {
		t.Error("CreatedAt should be set from start_time")
	}
}

func TestMergeSessionEnrichment(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "logs", "session", "unified", "root-a")
	writeTestFile(t, filepath.Join(dir, "listing-summary.json"), `{
		"entry": {"session": {"id": "root-a", "tokenUsage": {"inputTokens": 10, "outputTokens": 5, "totalTokens": 15}}, "metadata": {}}
	}`)
	writeTestFile(t, filepath.Join(dir, "meta.json"), `{
		"session_id": "root-a",
		"title": "From meta",
		"config": {"active_model": "meta-model"},
		"environment": {"working_directory": "/meta/dir"},
		"token_usage": {"input_tokens": 10, "output_tokens": 5, "total_tokens": 15}
	}`)

	sessions, warnings, err := loadSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	s := sessions[0]
	if s.Source != "listing-summary.json" {
		t.Errorf("Source = %q, want listing-summary.json", s.Source)
	}
	if s.Title != "From meta" || s.Model != "meta-model" || s.WorkingDirectory != "/meta/dir" {
		t.Errorf("merge did not enrich empty fields: %+v", s)
	}
	if s.Usage.TotalTokens != 15 {
		t.Errorf("Usage = %+v, want the primary source's usage preserved", s.Usage)
	}
}

func TestProjectFilter(t *testing.T) {
	sessions := []Session{
		{ID: "a", WorkingDirectory: "/home/user/app", Usage: Usage{TotalTokens: 100}},
		{ID: "b", WorkingDirectory: "/home/user/app/sub", Usage: Usage{TotalTokens: 200}},
		{ID: "c", WorkingDirectory: "/home/user/other", Usage: Usage{TotalTokens: 300}},
		{ID: "d", Usage: Usage{TotalTokens: 400}},
	}
	report, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Project: "/home/user/app"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Sessions) != 2 {
		t.Fatalf("got %d sessions, want 2 (a and b): %+v", len(report.Sessions), report.Sessions)
	}
	if report.Summary.TotalTokens != 300 {
		t.Errorf("TotalTokens = %d, want 300", report.Summary.TotalTokens)
	}
	if report.Scope.Project != "/home/user/app" {
		t.Errorf("Scope.Project = %q", report.Scope.Project)
	}
	found := false
	for _, w := range report.Warnings {
		if strings.Contains(w, "no working directory") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected no-working-directory warning, got %v", report.Warnings)
	}
}

func TestPathWithin(t *testing.T) {
	tests := []struct {
		path, root string
		want       bool
	}{
		{"/a/b", "/a/b", true},
		{"/a/b/c", "/a/b", true},
		{"/a/bc", "/a/b", false},
		{"/a", "/a/b", false},
		{"/a/b/../b/c", "/a/b", true},
	}
	for _, tc := range tests {
		if got := pathWithin(tc.path, tc.root); got != tc.want {
			t.Errorf("pathWithin(%q, %q) = %v, want %v", tc.path, tc.root, got, tc.want)
		}
	}
}

func TestArchivedFilter(t *testing.T) {
	sessions := []Session{
		{ID: "active", Usage: Usage{TotalTokens: 100}},
		{ID: "old", Archived: true, Usage: Usage{TotalTokens: 200}},
	}
	report, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Sessions) != 1 || report.Sessions[0].ID != "active" {
		t.Fatalf("archived session should be excluded by default: %+v", report.Sessions)
	}
	found := false
	for _, w := range report.Warnings {
		if strings.Contains(w, "archived") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected archived warning, got %v", report.Warnings)
	}

	incl, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{IncludeArchived: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(incl.Sessions) != 2 || incl.Summary.TotalTokens != 300 {
		t.Errorf("--include-archived should include everything: %+v", incl.Summary)
	}
}

func TestShareColumn(t *testing.T) {
	report := Report{
		VibeHome:    "/tmp/vibe",
		GeneratedAt: time.Unix(0, 0).UTC(),
		Summary:     Summary{Sessions: 2, TotalTokens: 300},
		Sessions: []Session{
			{ID: "a", Usage: Usage{TotalTokens: 100}},
			{ID: "b", Usage: Usage{TotalTokens: 200}},
		},
	}
	var output bytes.Buffer
	if err := printHuman(&output, report, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SHARE", "33.3%", "66.7%"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("output missing %q:\n%s", want, output.String())
		}
	}
}

func TestContextColumnAndBreakdown(t *testing.T) {
	ctx := Usage{TotalTokens: 210}
	report := Report{
		VibeHome:    "/tmp/vibe",
		GeneratedAt: time.Unix(0, 0).UTC(),
		Summary:     Summary{Sessions: 1, TotalTokens: 100, ContextTokens: 210},
		Sessions:    []Session{{ID: "a", Context: &ctx, Usage: Usage{TotalTokens: 100}}},
		Breakdown:   &ContextBreakdown{System: 100, Tools: 50, Conversation: 60, Sessions: 1},
	}
	var output bytes.Buffer
	if err := printHuman(&output, report, true); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"CONTEXT", "Context tokens (current windows): 210",
		"Context breakdown (from context-breakdown.json, 1 sessions)", "system", "conversation",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("output missing %q:\n%s", want, output.String())
		}
	}

	// Without breakdown data the section says so.
	report.Breakdown = nil
	output.Reset()
	if err := printHuman(&output, report, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Context breakdown: no data") {
		t.Errorf("output missing no-data notice:\n%s", output.String())
	}
}

func TestPrintCSV(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ctx := Usage{TotalTokens: 210}
	report := Report{
		VibeHome:    "/tmp/vibe",
		GeneratedAt: time.Unix(0, 0).UTC(),
		CostEnabled: true,
		Summary:     Summary{Sessions: 1, TotalTokens: 1100},
		Sessions: []Session{{
			ID: "root-a", Title: "Example", Model: "m1", WorkingDirectory: "/tmp/app",
			CreatedAt: &created, Context: &ctx,
			Usage:   Usage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100, CachedInputTokens: 500},
			CostUSD: 1.5, Source: "listing-summary.json",
		}},
	}
	var output bytes.Buffer
	if err := printCSV(&output, report); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(output.String())).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want header + 1", len(rows))
	}
	if rows[0][0] != "session_id" || rows[0][len(rows[0])-2] != "source" || rows[0][len(rows[0])-1] != "model_inherited" {
		t.Errorf("unexpected header: %v", rows[0])
	}
	row := rows[1]
	// Columns: 0 session_id, 3 title, 9 input, 11 total, 13 context, 14 cost.
	if row[0] != "root-a" || row[3] != "Example" || row[9] != "1000" || row[11] != "1100" || row[13] != "210" || row[14] != "1.50" {
		t.Errorf("unexpected row: %v", row)
	}

	// Groups CSV, with cost disabled the cost_usd column stays empty.
	grouped := Report{
		Scope:  Scope{GroupBy: "model"},
		Groups: []Group{{Key: "m1", Sessions: 2, Usage: Usage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6}}},
	}
	output.Reset()
	if err := printCSV(&output, grouped); err != nil {
		t.Fatal(err)
	}
	rows, err = csv.NewReader(strings.NewReader(output.String())).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0][0] != "group_key" || rows[1][0] != "m1" || rows[1][1] != "2" {
		t.Errorf("unexpected groups CSV: %v", rows)
	}
	if rows[1][6] != "" {
		t.Errorf("cost_usd should be empty when cost is disabled, got %q", rows[1][6])
	}
}

func TestRunCSV(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15})
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), cliOptions{vibeHome: home, csv: true, interval: time.Second}, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(stdout.String())).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[1][0] != "root-a" || rows[1][11] != "15" {
		t.Errorf("unexpected CSV output: %v", rows)
	}
}

func TestCompletions(t *testing.T) {
	flags := flag.NewFlagSet("vibe-usage", flag.ContinueOnError)
	registerFlags(flags, &cliOptions{}, "")

	for _, shell := range []string{"bash", "zsh", "fish"} {
		var output bytes.Buffer
		if err := writeCompletions(&output, shell, flags); err != nil {
			t.Fatalf("%s: %v", shell, err)
		}
		script := output.String()
		if !strings.Contains(script, "vibe-usage") {
			t.Errorf("%s script missing program name", shell)
		}
		var missing []string
		flags.VisitAll(func(f *flag.Flag) {
			if !strings.Contains(script, f.Name) {
				missing = append(missing, f.Name)
			}
		})
		if len(missing) > 0 {
			t.Errorf("%s script missing flags: %v", shell, missing)
		}
	}

	var output bytes.Buffer
	if err := writeCompletions(&output, "tcsh", flags); err == nil {
		t.Error("unsupported shell should error")
	}
}

func TestRunMainBudget(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1_000_000, OutputTokens: 100_000, TotalTokens: 1_100_000})
	pricesPath := filepath.Join(t.TempDir(), "prices.json")
	writeTestFile(t, pricesPath, `{"default":{"input":1,"output":1,"cached_input":1}}`)

	// Over budget: exit code 3, report still printed.
	var stdout, stderr bytes.Buffer
	code := runMain([]string{"--vibe-home", home, "--cost", "--prices", pricesPath, "--budget", "0.01"}, &stdout, &stderr)
	if code != 3 {
		t.Errorf("over-budget exit code = %d, want 3 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "exceeds budget") {
		t.Errorf("stderr missing budget message:\n%s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "Estimated cost") {
		t.Errorf("report should be printed before the budget error:\n%s", stdout.String())
	}

	// Under budget: exit code 0.
	stdout.Reset()
	stderr.Reset()
	code = runMain([]string{"--vibe-home", home, "--cost", "--prices", pricesPath, "--budget", "1000000"}, &stdout, &stderr)
	if code != 0 {
		t.Errorf("under-budget exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
}
