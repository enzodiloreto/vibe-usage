package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCostFor(t *testing.T) {
	u := Usage{InputTokens: 1000, OutputTokens: 100, CachedInputTokens: 400}
	p := Price{Input: 2, Output: 10, CachedInput: 0.2}
	// Billable input is 600: cached tokens are billed at the cached rate.
	want := (600*2 + 400*0.2 + 100*10) / 1e6
	if got := costFor(u, p); math.Abs(got-want) > 1e-12 {
		t.Errorf("costFor = %v, want %v", got, want)
	}
}

func TestCostForCachedExceedsInput(t *testing.T) {
	u := Usage{InputTokens: 100, CachedInputTokens: 150}
	p := Price{Input: 2, CachedInput: 0.2}
	want := 150 * 0.2 / 1e6
	if got := costFor(u, p); math.Abs(got-want) > 1e-12 {
		t.Errorf("costFor = %v, want %v (billable input clamped to zero)", got, want)
	}
}

func TestPriceForFallback(t *testing.T) {
	table := PriceTable{
		Default: Price{Input: 1},
		Models:  map[string]Price{"m1": {Input: 2}},
	}
	if got := table.priceFor("m1"); got.Input != 2 {
		t.Errorf("priceFor(m1) = %+v", got)
	}
	if got := table.priceFor("other"); got.Input != 1 {
		t.Errorf("priceFor(other) = %+v, want default", got)
	}
}

func TestLoadPricesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prices.json")
	if _, _, _, err := loadPrices(path, true); err == nil {
		t.Error("required missing file should be an error")
	}
	table, source, warnings, err := loadPrices(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) == 0 {
		t.Error("optional missing file should produce a warning")
	}
	if source == path {
		t.Errorf("source = %q, want built-in description", source)
	}
	if table.Default != builtInPrices().Default {
		t.Errorf("table = %+v, want built-in defaults", table.Default)
	}
}

func TestLoadPricesMerge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prices.json")
	content := `{
		"default": {"input": 5},
		"models": {
			"m1": {"output": 9},
			"mistral-5-0-flash": {"input": 0.25}
		}
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	table, source, warnings, err := loadPrices(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if source != path {
		t.Errorf("source = %q, want %q", source, path)
	}
	builtIn := builtInPrices()
	// Default input overridden, other fields inherited from built-ins.
	if table.Default.Input != 5 || table.Default.Output != builtIn.Default.Output || table.Default.CachedInput != builtIn.Default.CachedInput {
		t.Errorf("default = %+v, want input 5 with inherited output/cached", table.Default)
	}
	// Model entries inherit unset fields from the effective default.
	if table.Models["m1"].Output != 9 || table.Models["m1"].Input != 5 {
		t.Errorf("m1 = %+v, want output 9 and input inherited from default (5)", table.Models["m1"])
	}
	// Built-in model entries can be overridden field-wise.
	flash := table.Models["mistral-5-0-flash"]
	if flash.Input != 0.25 || flash.Output != builtIn.Models["mistral-5-0-flash"].Output {
		t.Errorf("flash = %+v, want input 0.25 with inherited output", flash)
	}
}

func TestLoadPricesInvalidJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prices.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := loadPrices(path, true); err == nil {
		t.Error("required invalid file should be an error")
	}
	_, _, warnings, err := loadPrices(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) == 0 || !strings.Contains(warnings[0], "parse prices file") {
		t.Errorf("optional invalid file should warn, got %v", warnings)
	}
}

func TestBuildReportCost(t *testing.T) {
	sessions := []Session{
		{ID: "a", Model: "m1", Usage: Usage{InputTokens: 1_000_000, OutputTokens: 100_000, TotalTokens: 1_100_000, CachedInputTokens: 500_000}},
		{ID: "b", Model: "unknown-model", Usage: Usage{InputTokens: 2_000_000, TotalTokens: 2_000_000, CachedInputTokens: 2_000_000}},
	}
	prices := PriceTable{
		Default: Price{Input: 1, Output: 10, CachedInput: 0.1},
		Models:  map[string]Price{"m1": {Input: 2, Output: 20, CachedInput: 0.2}},
	}
	report, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Cost: true, Prices: prices, PriceSource: "test"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !report.CostEnabled || report.PriceSource != "test" {
		t.Errorf("cost fields not propagated: %+v", report)
	}
	wantA := (500_000*2 + 500_000*0.2 + 100_000*20) / 1e6 // 3.1
	wantB := 2_000_000 * 0.1 / 1e6                        // fully cached at default rate: 0.2
	costs := map[string]float64{}
	for _, s := range report.Sessions {
		costs[s.ID] = s.CostUSD
	}
	if math.Abs(costs["a"]-wantA) > 1e-9 {
		t.Errorf("session a cost = %v, want %v", costs["a"], wantA)
	}
	if math.Abs(costs["b"]-wantB) > 1e-9 {
		t.Errorf("session b cost = %v, want %v", costs["b"], wantB)
	}
	if math.Abs(report.Summary.CostUSD-(wantA+wantB)) > 1e-9 {
		t.Errorf("summary cost = %v, want %v", report.Summary.CostUSD, wantA+wantB)
	}

	// Groups carry cost too.
	grouped, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Cost: true, Prices: prices, GroupBy: "model"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(grouped.Groups) != 2 {
		t.Fatalf("groups = %+v", grouped.Groups)
	}
	var sum float64
	for _, g := range grouped.Groups {
		sum += g.CostUSD
	}
	if math.Abs(sum-(wantA+wantB)) > 1e-9 {
		t.Errorf("group cost sum = %v, want %v", sum, wantA+wantB)
	}
}
