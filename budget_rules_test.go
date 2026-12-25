package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// namedBudgetFixture builds a two-project, two-model snapshot timeline over a
// month using the fixed price (cost = tokens/1000). Project /tmp/a uses
// "test-model"; project /tmp/b uses "other-model".
func namedBudgetFixture(t *testing.T) (snapshots []historySnapshot, live []Session, now time.Time) {
	t.Helper()
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	aCum, bCum := int64(0), int64(0)
	for i := 0; i < 10; i++ {
		at := start.AddDate(0, 0, i).Add(12 * time.Hour)
		if i > 0 {
			aCum += 2000 // $2/day for project a
			bCum += 8000 // $8/day for project b
		}
		a := historyTestSession("root-a", Usage{InputTokens: aCum, TotalTokens: aCum})
		a.WorkingDirectory = "/tmp/a"
		a.Model = "test-model"
		b := historyTestSession("root-b", Usage{InputTokens: bCum, TotalTokens: bCum})
		b.WorkingDirectory = "/tmp/b"
		b.Model = "other-model"
		snapshots = append(snapshots, historyTestSnapshot(at, a, b))
	}
	now = snapshots[len(snapshots)-1].RecordedAt
	live = snapshots[len(snapshots)-1].Sessions
	return snapshots, live, now
}

func TestValidateBudgetRules(t *testing.T) {
	valid := []BudgetRule{
		{Name: "all", Period: "month", USD: 100},
		{Name: "site", Period: "week", USD: 20, Project: "/demo/website"},
		{Name: "large", Period: "day", USD: 5, Model: "demo-large"},
	}
	if err := validateBudgetRules(valid); err != nil {
		t.Errorf("valid rules rejected: %v", err)
	}
	cases := []struct {
		name  string
		rules []BudgetRule
	}{
		{"duplicate name", []BudgetRule{{Name: "a", Period: "month", USD: 1}, {Name: "a", Period: "day", USD: 2}}},
		{"empty name", []BudgetRule{{Name: "", Period: "month", USD: 1}}},
		{"zero limit", []BudgetRule{{Name: "a", Period: "month", USD: 0}}},
		{"negative limit", []BudgetRule{{Name: "a", Period: "month", USD: -5}}},
		{"bad period", []BudgetRule{{Name: "a", Period: "year", USD: 1}}},
		{"ambiguous scope", []BudgetRule{{Name: "a", Period: "month", USD: 1, Project: "/x", Model: "m"}}},
	}
	for _, tc := range cases {
		if err := validateBudgetRules(tc.rules); err == nil {
			t.Errorf("%s: expected a validation error", tc.name)
		}
	}
}

func TestLoadBudgetRules(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	content := `{
  "cost": true,
  "budgets": [
    {"name": "All projects", "period": "month", "usd": 100},
    {"name": "Website", "period": "week", "usd": 20, "project": "/demo/website"},
    {"name": "Large model", "period": "day", "usd": 5, "model": "demo-large"}
  ]
}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err := loadBudgetRules(path)
	if err != nil {
		t.Fatalf("loadBudgetRules: %v", err)
	}
	if len(rules) != 3 {
		t.Fatalf("rules = %d, want 3", len(rules))
	}
	if rules[1].Project != "/demo/website" || rules[2].Model != "demo-large" {
		t.Errorf("unexpected rules: %+v", rules)
	}

	// Missing file yields no rules.
	if r, err := loadBudgetRules(filepath.Join(dir, "nope.json")); err != nil || r != nil {
		t.Errorf("missing file = %v, %v; want nil, nil", r, err)
	}
	// Invalid rules are an error.
	badPath := filepath.Join(dir, "bad.json")
	os.WriteFile(badPath, []byte(`{"budgets":[{"name":"a","period":"month","usd":1},{"name":"a","period":"day","usd":2}]}`), 0o600)
	if _, err := loadBudgetRules(badPath); err == nil {
		t.Error("duplicate names should be a validation error")
	}
}

func TestEvalNamedBudgetsScopes(t *testing.T) {
	snapshots, live, now := namedBudgetFixture(t)
	prices := fixedTestPrices()
	prices.Models["other-model"] = prices.Default

	// Project a spends $2/day; project b spends $8/day. Over 9 recorded days
	// (day 0 is the baseline): a=$18, b=$72, total=$90 month to date.
	rules := []BudgetRule{
		{Name: "all", Period: "month", USD: 100},
		{Name: "project-a", Period: "month", USD: 20, Project: "/tmp/a"},
		{Name: "project-b", Period: "month", USD: 50, Project: "/tmp/b"},
		{Name: "model-test", Period: "month", USD: 20, Model: "test-model"},
	}
	results := evalNamedBudgets(rules, live, snapshots, prices, now, true)
	if len(results) != 4 {
		t.Fatalf("results = %d, want 4", len(results))
	}
	byName := map[string]NamedBudgetStatus{}
	for _, r := range results {
		byName[r.Name] = r
	}
	// Overall: $90 of $100 -> ok, $10 remaining.
	if byName["all"].Status != "ok" || !nearlyEqual(byName["all"].Spent, 90.0) {
		t.Errorf("all = %+v, want ok with $90 spent", byName["all"])
	}
	// Project a: $18 of $20 -> ok.
	if byName["project-a"].Status != "ok" || !nearlyEqual(byName["project-a"].Spent, 18.0) {
		t.Errorf("project-a = %+v, want ok with $18 spent", byName["project-a"])
	}
	// Project b: $72 of $50 -> over.
	if byName["project-b"].Status != "over" || !nearlyEqual(byName["project-b"].Spent, 72.0) {
		t.Errorf("project-b = %+v, want over with $72 spent", byName["project-b"])
	}
	// Model test-model == project a here: $18 of $20 -> ok.
	if byName["model-test"].Status != "ok" || !nearlyEqual(byName["model-test"].Spent, 18.0) {
		t.Errorf("model-test = %+v, want ok with $18 spent", byName["model-test"])
	}
}

func TestEvalNamedBudgetExactEqualityNotOver(t *testing.T) {
	snapshots, live, now := namedBudgetFixture(t)
	prices := fixedTestPrices()
	// Project a spends exactly $18; a $18 limit is equality, not an overage.
	rules := []BudgetRule{{Name: "exact", Period: "month", USD: 18.0, Project: "/tmp/a"}}
	results := evalNamedBudgets(rules, live, snapshots, prices, now, true)
	if results[0].Status != "ok" {
		t.Errorf("exact equality should be ok, got %+v", results[0])
	}
	if !nearlyEqual(results[0].Remaining, 0.0) {
		t.Errorf("remaining = %f, want 0", results[0].Remaining)
	}
}

func TestEvalNamedBudgetUnavailableWithoutHistory(t *testing.T) {
	_, live, now := namedBudgetFixture(t)
	prices := fixedTestPrices()
	// A single baseline snapshot cannot measure a named budget.
	one := []historySnapshot{liveSnapshot(live, now)}
	rules := []BudgetRule{{Name: "all", Period: "month", USD: 100}}
	results := evalNamedBudgets(rules, live, one, prices, now, true)
	if results[0].Status != "unavailable" {
		t.Errorf("baseline-only named budget should be unavailable, got %+v", results[0])
	}
	// Without cost, also unavailable.
	results = evalNamedBudgets(rules, live, one, prices, now, false)
	if results[0].Status != "unavailable" {
		t.Errorf("no-cost named budget should be unavailable, got %+v", results[0])
	}
}

func liveSnapshot(sessions []Session, at time.Time) historySnapshot {
	return historySnapshot{Version: historyVersion, RecordedAt: at, Sessions: sessions}
}

func TestAnyNamedBudgetOver(t *testing.T) {
	if anyNamedBudgetOver([]NamedBudgetStatus{{Status: "ok"}, {Status: "unavailable"}}) {
		t.Error("ok/unavailable rules must not trigger an over")
	}
	if !anyNamedBudgetOver([]NamedBudgetStatus{{Status: "ok"}, {Status: "over"}}) {
		t.Error("an over rule must trigger")
	}
}
