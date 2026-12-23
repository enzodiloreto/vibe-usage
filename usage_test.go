package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadSessionsAndBuildReport(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{
		InputTokens: 100, OutputTokens: 20, TotalTokens: 120, CachedInputTokens: 80,
	})
	writeListing(t, home, "child-a", "child-a", "root-a", Usage{
		InputTokens: 50, OutputTokens: 5, TotalTokens: 55, CachedInputTokens: 40,
	})
	writeMeta(t, home, "root-b", "root-b", "", Usage{
		InputTokens: 10, OutputTokens: 2, CachedInputTokens: 5,
	})

	sessions, warnings, err := loadSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(sessions) != 3 {
		t.Fatalf("got %d sessions, want 3", len(sessions))
	}

	report, err := buildReport(home, sessions, warnings, ReportOptions{}, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	want := Summary{
		Sessions: 3, RootSessions: 2, ChildSessions: 1,
		InputTokens: 160, OutputTokens: 27, TotalTokens: 187, CachedInputTokens: 125,
		CacheHitRate: 125.0 / 160.0,
	}
	if report.Summary != want {
		t.Fatalf("summary = %+v, want %+v", report.Summary, want)
	}
	if report.Sessions[0].ID != "root-a" {
		t.Fatalf("first session = %q, want root-a", report.Sessions[0].ID)
	}
	for _, session := range report.Sessions {
		if session.ID == "root-b" {
			if session.Source != "meta.json" {
				t.Fatalf("root-b source = %q, want meta.json", session.Source)
			}
			if session.Usage.TotalTokens != 12 {
				t.Fatalf("root-b total = %d, want computed total 12", session.Usage.TotalTokens)
			}
		}
	}

	roots, err := buildReport(home, sessions, nil, ReportOptions{RootsOnly: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if roots.Summary.Sessions != 2 || roots.Summary.TotalTokens != 132 || roots.Summary.InputTokens != 110 {
		t.Fatalf("unexpected roots-only summary: %+v", roots.Summary)
	}

	child, err := buildReport(home, sessions, nil, ReportOptions{Session: "child"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if child.Summary.Sessions != 1 || child.Sessions[0].ID != "child-a" {
		t.Fatalf("unexpected session-filtered report: %+v", child.Summary)
	}
}

func TestSessionPrefixMustBeUnique(t *testing.T) {
	sessions := []Session{{ID: "abc-one"}, {ID: "abc-two"}, {ID: "xyz"}}
	if _, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Session: "abc"}, time.Now()); err == nil || !strings.Contains(err.Error(), "matches 2 sessions") {
		t.Fatalf("ambiguous prefix error = %v", err)
	}
	if _, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Session: "missing"}, time.Now()); err == nil {
		t.Fatal("expected an error for a missing session")
	}
	report, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Session: "abc-one"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Sessions) != 1 || report.Sessions[0].ID != "abc-one" {
		t.Fatalf("exact ID did not win over prefix matching: %+v", report.Sessions)
	}
}

func TestListingFailureFallsBackToMeta(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "logs", "session", "unified", "broken")
	writeTestFile(t, filepath.Join(dir, "listing-summary.json"), "{")
	writeMeta(t, home, "broken", "broken", "", Usage{
		InputTokens: 7, OutputTokens: 3, TotalTokens: 10,
	})

	sessions, warnings, err := loadSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Source != "meta.json" {
		t.Fatalf("unexpected fallback sessions: %+v", sessions)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "parse listing summary") {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
}

func TestLoadSessionsMissingDir(t *testing.T) {
	_, _, err := loadSessions(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "no Vibe session logs found") {
		t.Fatalf("error = %v, want friendly missing-dir message", err)
	}
}

func TestLoadSessionsCache(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120})
	cache := sessionCache{}

	sessions, warnings, err := loadSessionsCached(home, cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 || len(sessions) != 1 || sessions[0].Usage.InputTokens != 100 {
		t.Fatalf("unexpected first load: sessions=%+v warnings=%v", sessions, warnings)
	}

	// Rewrite the file with different content of the same size and restore the
	// mtime: the cache should serve the stale entry. The new counters stay
	// internally consistent (100 + 99 = 199) so no sanity warning fires.
	path := filepath.Join(home, "logs", "session", "unified", "root-a", "listing-summary.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	updated := bytes.Replace(data, []byte(`"outputTokens":20`), []byte(`"outputTokens":99`), 1)
	updated = bytes.Replace(updated, []byte(`"totalTokens":120`), []byte(`"totalTokens":199`), 1)
	if bytes.Equal(data, updated) {
		t.Fatal("test setup: failed to rewrite usage counters")
	}
	if err := os.WriteFile(path, updated, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	sessions, warnings, err = loadSessionsCached(home, cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Usage.OutputTokens != 20 {
		t.Fatalf("cache should have served the stale entry, got %+v", sessions)
	}

	// Bump the mtime: the cache should invalidate and reload the new content.
	later := info.ModTime().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	sessions, warnings, err = loadSessionsCached(home, cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(sessions) != 1 || sessions[0].Usage.OutputTokens != 99 || sessions[0].Usage.TotalTokens != 199 {
		t.Fatalf("cache should have reloaded, got %+v", sessions)
	}
}

func TestParseListingSummaryLastActive(t *testing.T) {
	modTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	data := []byte(`{"entry":{"session":{"id":"x","createdAt":1797619083895,"updatedAt":1797620547087,"tokenUsage":{"inputTokens":1,"outputTokens":2,"totalTokens":3}},"metadata":{}}}`)
	session, err := parseListingSummary(data, "x", modTime)
	if err != nil {
		t.Fatal(err)
	}
	want := time.UnixMilli(1797620547087)
	if session.LastActive == nil || !session.LastActive.Equal(want) {
		t.Errorf("LastActive = %v, want %s", session.LastActive, want)
	}

	// Without timestamps the file mod time is the fallback.
	data = []byte(`{"entry":{"session":{"id":"x","tokenUsage":{"inputTokens":1,"outputTokens":2,"totalTokens":3}},"metadata":{}}}`)
	session, err = parseListingSummary(data, "x", modTime)
	if err != nil {
		t.Fatal(err)
	}
	if session.LastActive == nil || !session.LastActive.Equal(modTime) {
		t.Errorf("LastActive = %v, want mod time %s", session.LastActive, modTime)
	}
}

func TestParseMetaLastActive(t *testing.T) {
	modTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	data := []byte(`{"session_id":"y","start_time":"2026-12-18T18:38:03.895000+00:00","end_time":"2026-12-18T19:02:27.087000+00:00","token_usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
	session, err := parseMeta(data, "y", modTime)
	if err != nil {
		t.Fatal(err)
	}
	want, err := time.Parse(time.RFC3339Nano, "2026-12-18T19:02:27.087000+00:00")
	if err != nil {
		t.Fatal(err)
	}
	if session.LastActive == nil || !session.LastActive.Equal(want) {
		t.Errorf("LastActive = %v, want %s", session.LastActive, want)
	}

	// With no end_time, bumped_at wins over start_time.
	data = []byte(`{"session_id":"y","start_time":"2026-12-18T18:38:03.895000+00:00","bumped_at":"2026-12-18T19:01:12.117099+00:00","token_usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
	session, err = parseMeta(data, "y", modTime)
	if err != nil {
		t.Fatal(err)
	}
	want, err = time.Parse(time.RFC3339Nano, "2026-12-18T19:01:12.117099+00:00")
	if err != nil {
		t.Fatal(err)
	}
	if session.LastActive == nil || !session.LastActive.Equal(want) {
		t.Errorf("LastActive = %v, want bumped_at %s", session.LastActive, want)
	}
}

func TestBuildReportTop(t *testing.T) {
	sessions := []Session{
		{ID: "a", Usage: Usage{TotalTokens: 100}},
		{ID: "b", Usage: Usage{TotalTokens: 200}},
		{ID: "c", Usage: Usage{TotalTokens: 300}},
	}
	report, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Top: 2}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Sessions) != 2 {
		t.Fatalf("got %d sessions, want 2", len(report.Sessions))
	}
	if report.Sessions[0].ID != "c" || report.Sessions[1].ID != "b" {
		t.Errorf("unexpected order: %+v", report.Sessions)
	}
	if report.Summary.Sessions != 3 || report.Summary.TotalTokens != 600 {
		t.Errorf("summary should cover all sessions: %+v", report.Summary)
	}
	if report.Scope.Top != 2 {
		t.Errorf("scope.top = %d, want 2", report.Scope.Top)
	}
}

func TestBuildReportSince(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	at := func(tt time.Time) *time.Time { return &tt }
	sessions := []Session{
		{ID: "old", LastActive: at(now.Add(-48 * time.Hour)), Usage: Usage{TotalTokens: 100}},
		{ID: "new", LastActive: at(now.Add(-1 * time.Hour)), Usage: Usage{TotalTokens: 200}},
		{ID: "unknown", Usage: Usage{TotalTokens: 400}},
	}
	since := now.Add(-24 * time.Hour)
	report, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Since: since}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Sessions) != 1 || report.Sessions[0].ID != "new" {
		t.Fatalf("unexpected sessions after time filter: %+v", report.Sessions)
	}
	if report.Summary.TotalTokens != 200 {
		t.Errorf("summary total = %d, want 200", report.Summary.TotalTokens)
	}
	if report.Scope.Since == nil || !report.Scope.Since.Equal(since) {
		t.Errorf("scope.since = %v, want %s", report.Scope.Since, since)
	}
	found := false
	for _, w := range report.Warnings {
		if strings.Contains(w, "no timestamp") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a warning about the session without a timestamp, got %v", report.Warnings)
	}
}

func TestBuildReportGroups(t *testing.T) {
	day1 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.Local)
	day2 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.Local)
	at := func(tt time.Time) *time.Time { return &tt }
	sessions := []Session{
		{ID: "a", Model: "m1", WorkingDirectory: "/p1", LastActive: at(day1), Usage: Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110, CachedInputTokens: 50}},
		{ID: "b", Model: "m1", WorkingDirectory: "/p2", LastActive: at(day2), Usage: Usage{InputTokens: 200, OutputTokens: 20, TotalTokens: 220, CachedInputTokens: 100}},
		{ID: "c", Model: "m2", WorkingDirectory: "/p1", LastActive: at(day2), Usage: Usage{InputTokens: 450, OutputTokens: 50, TotalTokens: 500, CachedInputTokens: 200}},
	}

	byModel, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{GroupBy: "model"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(byModel.Groups) != 2 {
		t.Fatalf("got %d model groups, want 2", len(byModel.Groups))
	}
	if byModel.Groups[0].Key != "m2" || byModel.Groups[0].Usage.TotalTokens != 500 {
		t.Errorf("first group = %+v, want m2 with 500", byModel.Groups[0])
	}
	m1 := byModel.Groups[1]
	if m1.Key != "m1" || m1.Sessions != 2 || m1.Usage.InputTokens != 300 || m1.Usage.OutputTokens != 30 || m1.Usage.TotalTokens != 330 || m1.Usage.CachedInputTokens != 150 {
		t.Errorf("m1 group = %+v", m1)
	}
	if byModel.Summary.Sessions != 3 || byModel.Summary.TotalTokens != 830 {
		t.Errorf("summary = %+v", byModel.Summary)
	}

	byProject, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{GroupBy: "project"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(byProject.Groups) != 2 {
		t.Fatalf("got %d project groups, want 2", len(byProject.Groups))
	}
	// /p1 has a+c = 610, /p2 has b = 220.
	if byProject.Groups[0].Key != "/p1" || byProject.Groups[0].Usage.TotalTokens != 610 || byProject.Groups[0].Sessions != 2 {
		t.Errorf("first project group = %+v", byProject.Groups[0])
	}
	if byProject.Groups[1].Key != "/p2" || byProject.Groups[1].Usage.TotalTokens != 220 {
		t.Errorf("second project group = %+v", byProject.Groups[1])
	}

	byDay, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{GroupBy: "day"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(byDay.Groups) != 2 {
		t.Fatalf("got %d day groups, want 2", len(byDay.Groups))
	}
	// day2 has b+c = 720, day1 has a = 110.
	if byDay.Groups[0].Key != "2026-12-23" || byDay.Groups[0].Usage.TotalTokens != 720 {
		t.Errorf("first day group = %+v", byDay.Groups[0])
	}
	if byDay.Groups[1].Key != "2026-12-22" || byDay.Groups[1].Usage.TotalTokens != 110 {
		t.Errorf("second day group = %+v", byDay.Groups[1])
	}
}

func TestGroupKeyUnknown(t *testing.T) {
	s := Session{}
	for _, by := range []string{"model", "project", "day"} {
		if got := groupKey(s, by); got != "(unknown)" {
			t.Errorf("groupKey(%s) = %q, want (unknown)", by, got)
		}
	}
}

func TestRunJSON(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{
		InputTokens: 1000, OutputTokens: 234, TotalTokens: 1234, CachedInputTokens: 500,
	})
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := run(context.Background(), cliOptions{
		vibeHome: home,
		json:     true,
		interval: time.Second,
	}, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	var report Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, stdout.String())
	}
	if report.Summary.TotalTokens != 1234 || report.Sessions[0].Usage.CachedInputTokens != 500 {
		t.Fatalf("unexpected JSON report: %+v", report)
	}
}

func TestPrintHuman(t *testing.T) {
	report := Report{
		VibeHome:    "/tmp/vibe",
		GeneratedAt: time.Unix(0, 0).UTC(),
		Summary: Summary{
			Sessions: 1, RootSessions: 1,
			InputTokens: 1000, OutputTokens: 234, TotalTokens: 1234,
			CachedInputTokens: 500, CacheHitRate: 0.5,
		},
		Sessions: []Session{{ID: "root-a", Title: "Example", Model: "test-model", WorkingDirectory: "/tmp/project", Usage: Usage{
			InputTokens: 1000, OutputTokens: 234, TotalTokens: 1234,
		}}},
	}
	var output bytes.Buffer
	if err := printHuman(&output, report, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Total tokens: 1,234", "Example", "root-a", "Cache hit rate: 50.0%", "test-model", "/tmp/project"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("human output missing %q:\n%s", want, output.String())
		}
	}
}

func TestPrintHumanGroups(t *testing.T) {
	report := Report{
		VibeHome:    "/tmp/vibe",
		GeneratedAt: time.Unix(0, 0).UTC(),
		Scope:       Scope{GroupBy: "model"},
		Summary:     Summary{Sessions: 2, InputTokens: 300, TotalTokens: 340},
		Groups: []Group{
			{Key: "m2", Sessions: 1, Usage: Usage{InputTokens: 200, OutputTokens: 30, TotalTokens: 230}},
			{Key: "m1", Sessions: 1, Usage: Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
		},
	}
	var output bytes.Buffer
	if err := printHuman(&output, report, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"MODEL", "m2", "m1", "230"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("group output missing %q:\n%s", want, output.String())
		}
	}
}

func TestPrintHumanCost(t *testing.T) {
	report := Report{
		VibeHome:    "/tmp/vibe",
		GeneratedAt: time.Unix(0, 0).UTC(),
		CostEnabled: true,
		PriceSource: "test-prices",
		Summary:     Summary{Sessions: 1, RootSessions: 1, InputTokens: 1000000, TotalTokens: 1000000, CostUSD: 1.5},
		Sessions:    []Session{{ID: "root-a", Usage: Usage{InputTokens: 1000000, TotalTokens: 1000000}, CostUSD: 1.5}},
	}
	var output bytes.Buffer
	if err := printHuman(&output, report, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Estimated cost: $1.50", "test-prices", "COST", "$1.50"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("cost output missing %q:\n%s", want, output.String())
		}
	}
}

func TestFormatInt(t *testing.T) {
	tests := map[int64]string{
		0:          "0",
		12:         "12",
		1234:       "1,234",
		1234567:    "1,234,567",
		-1234567:   "-1,234,567",
		1000000000: "1,000,000,000",
	}
	for value, want := range tests {
		if got := formatInt(value); got != want {
			t.Errorf("formatInt(%d) = %q, want %q", value, got, want)
		}
	}
}

func writeListing(t *testing.T, home, dir, id, parent string, usage Usage) {
	t.Helper()
	rootID := id
	if parent != "" {
		rootID = parent
	}
	doc := map[string]any{
		"entry": map[string]any{
			"session": map[string]any{
				"id":              id,
				"parentSessionId": parent,
				"rootSessionId":   rootID,
				"title":           "Title for " + id,
				"status":          map[string]any{"type": "idle"},
				"tokenUsage": map[string]any{
					"inputTokens":       usage.InputTokens,
					"outputTokens":      usage.OutputTokens,
					"totalTokens":       usage.TotalTokens,
					"cachedInputTokens": usage.CachedInputTokens,
				},
			},
			"metadata": map[string]any{
				"cwd":          "/tmp/" + id,
				"active_model": "test-model",
			},
		},
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "logs", "session", "unified", dir, "listing-summary.json")
	writeTestFile(t, path, string(data))
}

func writeMeta(t *testing.T, home, dir, id, parent string, usage Usage) {
	t.Helper()
	doc := map[string]any{
		"session_id":        id,
		"parent_session_id": parent,
		"title":             "Title for " + id,
		"environment":       map[string]any{"working_directory": "/tmp/" + id},
		"config":            map[string]any{"active_model": "test-model"},
		"token_usage": map[string]any{
			"input_tokens":        usage.InputTokens,
			"output_tokens":       usage.OutputTokens,
			"total_tokens":        usage.TotalTokens,
			"cached_input_tokens": usage.CachedInputTokens,
		},
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "logs", "session", "unified", dir, "meta.json")
	writeTestFile(t, path, string(data))
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
