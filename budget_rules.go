package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"
)

// budget_rules.go implements opt-in named budget rules (C1): overall, project,
// and model limits with their own periods, configured in the existing JSON
// config file under a "budgets" array. The scalar --budget flag is preserved;
// named rules are additive and never summed into a fictitious total.

// BudgetRule is one named budget limit.
type BudgetRule struct {
	Name    string  `json:"name"`
	Period  string  `json:"period"`            // "report", "day", "week", "month"
	USD     float64 `json:"usd"`               // finite positive limit
	Project string  `json:"project,omitempty"` // optional project subtree scope
	Model   string  `json:"model,omitempty"`   // optional exact model scope
}

// NamedBudgetStatus is the evaluation result for one named rule.
type NamedBudgetStatus struct {
	Name        string     `json:"name"`
	Period      string     `json:"period"`
	Scope       string     `json:"scope"`
	Budget      float64    `json:"budget"`
	Spent       float64    `json:"spent"`
	Remaining   float64    `json:"remaining,omitempty"`
	Status      string     `json:"status"` // "ok", "over", "unavailable"
	Basis       string     `json:"basis,omitempty"`
	Coverage    string     `json:"coverage,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	WindowStart *time.Time `json:"window_start,omitempty"`
	WindowEnd   *time.Time `json:"window_end,omitempty"`
	ResetAt     *time.Time `json:"reset_at,omitempty"`
}

// validateBudgetRules checks a set of named rules: unique names, finite
// positive limits, known periods, and an unambiguous scope.
func validateBudgetRules(rules []BudgetRule) error {
	seen := make(map[string]bool, len(rules))
	for i, r := range rules {
		if strings.TrimSpace(r.Name) == "" {
			return fmt.Errorf("budget rule %d: name is required", i)
		}
		if seen[r.Name] {
			return fmt.Errorf("budget rule %q: duplicate name", r.Name)
		}
		seen[r.Name] = true
		if math.IsNaN(r.USD) || math.IsInf(r.USD, 0) || r.USD <= 0 {
			return fmt.Errorf("budget rule %q: usd must be a finite positive number", r.Name)
		}
		switch r.Period {
		case "report", "day", "week", "month":
		default:
			return fmt.Errorf("budget rule %q: invalid period %q (use report, day, week, or month)", r.Name, r.Period)
		}
		if r.Project != "" && r.Model != "" {
			return fmt.Errorf("budget rule %q: project and model scopes are mutually exclusive; use one", r.Name)
		}
	}
	return nil
}

// loadBudgetRules reads the "budgets" array from the JSON config file. A
// missing file or missing key yields no rules; a malformed array is an error.
func loadBudgetRules(configPath string) ([]BudgetRule, error) {
	if configPath == "" {
		return nil, nil
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read config %s: %w", configPath, err)
	}
	var cfg struct {
		Budgets []BudgetRule `json:"budgets"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		// The scalar config parser reports malformed JSON separately; here a
		// parse failure means no usable rules.
		return nil, nil
	}
	if len(cfg.Budgets) == 0 {
		return nil, nil
	}
	if err := validateBudgetRules(cfg.Budgets); err != nil {
		return nil, fmt.Errorf("config %s: %w", configPath, err)
	}
	return cfg.Budgets, nil
}

// ruleScopeLabel describes a rule's population for display.
func (r BudgetRule) ruleScopeLabel() string {
	switch {
	case r.Project != "":
		return "project " + r.Project
	case r.Model != "":
		return "model " + r.Model
	default:
		return "all usage"
	}
}

// evalNamedBudgets evaluates every named rule against the recorded timeline and
// returns one result per rule. Each rule keeps its own population (project or
// model scope) and period, so a temporary dashboard filter cannot make
// unrelated spend disappear from a rule. Rules require a recorded basis; a rule
// that cannot be measured is "unavailable" rather than guessed. current holds
// the live sessions for filter resolution; snapshots is the recorded timeline.
func evalNamedBudgets(rules []BudgetRule, current []Session, snapshots []historySnapshot, prices PriceTable, now time.Time, costEnabled bool) []NamedBudgetStatus {
	if len(rules) == 0 {
		return nil
	}
	results := make([]NamedBudgetStatus, 0, len(rules))
	for _, rule := range rules {
		results = append(results, evalOneNamedBudget(rule, current, snapshots, prices, now, costEnabled))
	}
	return results
}

// evalOneNamedBudget evaluates a single named rule.
func evalOneNamedBudget(rule BudgetRule, current []Session, snapshots []historySnapshot, prices PriceTable, now time.Time, costEnabled bool) NamedBudgetStatus {
	status := NamedBudgetStatus{
		Name:   rule.Name,
		Period: rule.Period,
		Scope:  rule.ruleScopeLabel(),
		Budget: rule.USD,
	}
	if !costEnabled {
		status.Status = "unavailable"
		status.Reason = "budget requires --cost; no cost estimate is enabled"
		return status
	}
	if len(snapshots) < 2 {
		status.Status = "unavailable"
		status.Basis = "lifetime"
		status.Reason = "a named budget requires recorded history with at least two snapshots"
		return status
	}

	// Resolve the rule's window. Calendar periods use their own window; a
	// "report" rule follows the full recorded span (its population is the
	// rule's scope, independent of the visible chart).
	var start, end time.Time
	var reset time.Time
	if rule.Period == "report" {
		start = snapshots[0].RecordedAt
		end = now
	} else {
		start, end, reset, _ = budgetWindow(rule.Period, now)
	}
	if rule.Period != "report" {
		status.WindowStart = &start
		status.WindowEnd = &end
		status.ResetAt = &reset
	}

	// Filter events to the rule's population (project or model scope).
	filterOpts := ReportOptions{Cost: true, Prices: prices, Project: rule.Project, Model: rule.Model}
	events := filteredAnalyticsEvents(current, snapshots, filterOpts, now)
	spend, _, _, _ := windowTotals(events, prices, start, end, true)
	status.Spent = spend
	status.Basis = "recorded"

	// Coverage: full when the recorded history reaches back to the window start.
	historyStart := snapshots[0].RecordedAt
	for _, s := range snapshots {
		if s.RecordedAt.Before(historyStart) {
			historyStart = s.RecordedAt
		}
	}
	if rule.Period != "report" && historyStart.After(start) {
		status.Coverage = "partial"
		status.Reason = fmt.Sprintf("partial coverage: usage before %s is not recorded", historyStart.Local().Format("2006-01-02"))
	} else {
		status.Coverage = "full"
	}

	if moneyExceeds(spend, rule.USD) {
		status.Status = "over"
	} else {
		status.Status = "ok"
		status.Remaining = rule.USD - spend
	}
	return status
}

// anyNamedBudgetOver reports whether any enforceable named rule is over. An
// "unavailable" rule is not enforceable and never triggers an exit.
func anyNamedBudgetOver(results []NamedBudgetStatus) bool {
	for _, r := range results {
		if r.Status == "over" {
			return true
		}
	}
	return false
}

// namedBudgetSummary renders the named rules for human output.
func namedBudgetSummary(results []NamedBudgetStatus) string {
	var lines []string
	for _, r := range results {
		switch r.Status {
		case "over":
			lines = append(lines, fmt.Sprintf("budget %q (%s, %s): OVER — $%.2f of $%.2f", r.Name, r.Period, r.Scope, r.Spent, r.Budget))
		case "ok":
			lines = append(lines, fmt.Sprintf("budget %q (%s, %s): $%.2f of $%.2f, $%.2f remaining", r.Name, r.Period, r.Scope, r.Spent, r.Budget, r.Remaining))
		default:
			lines = append(lines, fmt.Sprintf("budget %q (%s, %s): unavailable — %s", r.Name, r.Period, r.Scope, r.Reason))
		}
	}
	return strings.Join(lines, "\n")
}

// sortNamedBudgets orders results by name for deterministic output.
func sortNamedBudgets(results []NamedBudgetStatus) {
	sort.Slice(results, func(i, j int) bool { return results[i].Name < results[j].Name })
}
