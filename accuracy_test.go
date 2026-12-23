package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUnknownModelPricingWarning(t *testing.T) {
	prices := PriceTable{
		Default: Price{Input: 1, Output: 1, CachedInput: 0.1},
		Models:  map[string]Price{"known": {Input: 2, Output: 2, CachedInput: 0.2}},
	}
	sessions := []Session{
		{ID: "a", Model: "known", Usage: Usage{TotalTokens: 100}},
		{ID: "b", Model: "", Usage: Usage{TotalTokens: 200}},
		{ID: "c", Model: "mystery", Usage: Usage{TotalTokens: 300}},
	}
	report, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Cost: true, Prices: prices}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(report.Warnings, "\n")
	if !strings.Contains(joined, "(200 tokens) have no model; priced at the default rate") {
		t.Errorf("missing no-model warning: %v", report.Warnings)
	}
	if !strings.Contains(joined, "mystery") || !strings.Contains(joined, "missing from the price table") {
		t.Errorf("missing unknown-model warning: %v", report.Warnings)
	}

	// No warnings when every session has a known model.
	clean, err := buildReport(t.TempDir(), sessions[:1], nil, ReportOptions{Cost: true, Prices: prices}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(clean.Warnings) != 0 {
		t.Errorf("unexpected warnings for fully-priced sessions: %v", clean.Warnings)
	}

	// No pricing warnings at all when cost is disabled.
	noCost, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(noCost.Warnings) != 0 {
		t.Errorf("pricing warnings should require cost estimation: %v", noCost.Warnings)
	}
}

func TestPriceStalenessWarning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prices.json")
	content := `{"default": {"input": 1, "output": 2, "cached_input": 0.1}}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fresh file: no staleness warning.
	_, _, warnings, err := loadPrices(path, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range warnings {
		if strings.Contains(w, "days ago") {
			t.Errorf("fresh prices file should not warn: %v", warnings)
		}
	}

	// Old file: staleness warning.
	old := time.Now().Add(-60 * 24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	_, _, warnings, err = loadPrices(path, false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range warnings {
		if strings.Contains(w, "days ago; verify prices are current") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected staleness warning, got %v", warnings)
	}
}

func TestCounterSanityWarnings(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "logs", "session", "unified", "bad")
	writeTestFile(t, filepath.Join(dir, "listing-summary.json"), `{
		"entry": {"session": {"id": "bad", "tokenUsage": {"inputTokens": 100, "outputTokens": 10, "totalTokens": 999, "cachedInputTokens": 150}}, "metadata": {}}
	}`)
	sessions, warnings, err := loadSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("got %d sessions, want 1", len(sessions))
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "exceed input tokens") {
		t.Errorf("missing cached>input warning: %v", warnings)
	}
	if !strings.Contains(joined, "differ from input + output") {
		t.Errorf("missing total mismatch warning: %v", warnings)
	}

	// Healthy data produces no warnings.
	home2 := t.TempDir()
	writeListing(t, home2, "root-a", "root-a", "", Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110, CachedInputTokens: 50})
	_, warnings, err = loadSessions(home2)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("healthy data should not warn: %v", warnings)
	}
}

func TestSchemaVersionWarning(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "logs", "session", "unified", "future")
	writeTestFile(t, filepath.Join(dir, "listing-summary.json"), `{
		"summary_version": 99,
		"entry": {"session": {"id": "future", "tokenUsage": {"inputTokens": 1, "outputTokens": 1, "totalTokens": 2}}, "metadata": {}}
	}`)
	sessions, warnings, err := loadSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("session should still load, got %d", len(sessions))
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "unknown summary_version 99") {
		t.Errorf("missing schema version warning: %v", warnings)
	}

	// Supported and absent versions do not warn.
	home2 := t.TempDir()
	writeListing(t, home2, "root-a", "root-a", "", Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2})
	_, warnings, err = loadSessions(home2)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("supported/absent version should not warn: %v", warnings)
	}
}
