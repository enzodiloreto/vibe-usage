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
		t.Fatalf("unexpected session-filtered report: %+v", child)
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
		},
		Sessions: []Session{{ID: "root-a", Title: "Example", Usage: Usage{
			InputTokens: 1000, OutputTokens: 234, TotalTokens: 1234,
		}}},
	}
	var output bytes.Buffer
	if err := printHuman(&output, report); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Total tokens: 1,234", "Example", "root-a"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("human output missing %q:\n%s", want, output.String())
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
