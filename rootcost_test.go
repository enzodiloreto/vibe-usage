package main

import (
	"testing"
)

// costSession builds a session with a direct cost for breakdown tests.
func costSession(id, parent string, cost float64) Session {
	return Session{
		ID:       id,
		ParentID: parent,
		Title:    "Title " + id,
		Model:    "test-model",
		Usage:    Usage{TotalTokens: int64(cost * 1000)},
		CostUSD:  cost,
	}
}

// TestRootCostBreakdownSpecCase proves the spec fixture: a $4 root, $2 child
// and $1 grandchild give direct root $4, subagent $3, inclusive root $7, total $7.
func TestRootCostBreakdownSpecCase(t *testing.T) {
	sessions := []Session{
		costSession("root", "", 4.0),
		costSession("child", "root", 2.0),
		costSession("grandchild", "child", 1.0),
	}
	b := buildRootCostBreakdown(sessions)
	if !nearlyEqual(b.DirectRootUSD, 4.0) {
		t.Errorf("direct root = $%.2f, want $4.00", b.DirectRootUSD)
	}
	if !nearlyEqual(b.DirectSubagentUSD, 3.0) {
		t.Errorf("direct subagent = $%.2f, want $3.00", b.DirectSubagentUSD)
	}
	if !nearlyEqual(b.TotalUSD, 7.0) {
		t.Errorf("total = $%.2f, want $7.00", b.TotalUSD)
	}
	if len(b.Roots) != 1 {
		t.Fatalf("roots = %d, want 1", len(b.Roots))
	}
	root := b.Roots[0]
	if !nearlyEqual(root.DirectCostUSD, 4.0) {
		t.Errorf("root direct = $%.2f, want $4.00", root.DirectCostUSD)
	}
	if !nearlyEqual(root.InclusiveCostUSD, 7.0) {
		t.Errorf("root inclusive = $%.2f, want $7.00", root.InclusiveCostUSD)
	}
	if len(root.Children) != 1 || root.Children[0].ID != "child" {
		t.Fatalf("root children = %+v, want [child]", root.Children)
	}
	child := root.Children[0]
	if !nearlyEqual(child.InclusiveCostUSD, 3.0) {
		t.Errorf("child inclusive = $%.2f, want $3.00 (child + grandchild)", child.InclusiveCostUSD)
	}
	if len(child.Children) != 1 || child.Children[0].ID != "grandchild" {
		t.Errorf("child children = %+v, want [grandchild]", child.Children)
	}
}

// TestRootCostBreakdownAggregatesByID proves a session spanning multiple
// day/model rows contributes its cost exactly once.
func TestRootCostBreakdownAggregatesByID(t *testing.T) {
	// The same root session appears as three day rows summing to $4.
	sessions := []Session{
		costSession("root", "", 1.0),
		costSession("root", "", 1.0),
		costSession("root", "", 2.0),
		costSession("child", "root", 2.0),
	}
	b := buildRootCostBreakdown(sessions)
	if !nearlyEqual(b.DirectRootUSD, 4.0) {
		t.Errorf("direct root = $%.2f, want $4.00 (three rows summed once)", b.DirectRootUSD)
	}
	if !nearlyEqual(b.TotalUSD, 6.0) {
		t.Errorf("total = $%.2f, want $6.00", b.TotalUSD)
	}
	if len(b.Roots) != 1 {
		t.Errorf("roots = %d, want 1 (rows merged by ID)", len(b.Roots))
	}
}

// TestRootCostBreakdownUnresolvedBucket proves sessions with a missing parent
// fall into a separate unresolved bucket instead of being misattributed.
func TestRootCostBreakdownUnresolvedBucket(t *testing.T) {
	sessions := []Session{
		costSession("root", "", 4.0),
		// child references a parent that is not in the filtered set.
		costSession("orphan", "missing-parent", 5.0),
	}
	b := buildRootCostBreakdown(sessions)
	if !b.HasUnresolved {
		t.Error("expected an unresolved bucket")
	}
	if !nearlyEqual(b.UnresolvedUSD, 5.0) {
		t.Errorf("unresolved = $%.2f, want $5.00", b.UnresolvedUSD)
	}
	if !nearlyEqual(b.DirectRootUSD, 4.0) {
		t.Errorf("direct root = $%.2f, want $4.00", b.DirectRootUSD)
	}
	if !nearlyEqual(b.TotalUSD, 9.0) {
		t.Errorf("total = $%.2f, want $9.00 (root + unresolved)", b.TotalUSD)
	}
}

// TestRootCostBreakdownCycleGuard proves a parent cycle cannot loop forever and
// remains total-preserving.
func TestRootCostBreakdownCycleGuard(t *testing.T) {
	sessions := []Session{
		costSession("a", "b", 1.0), // a's parent is b
		costSession("b", "a", 2.0), // b's parent is a: a cycle
	}
	done := make(chan RootCostBreakdown, 1)
	go func() { done <- buildRootCostBreakdown(sessions) }()
	b := <-done // returns promptly if the cycle guard works
	// Both sessions have parents present, so neither is a root or unresolved;
	// the total is still the sum of direct costs and nothing hangs.
	if !nearlyEqual(b.DirectRootUSD+b.DirectSubagentUSD+b.UnresolvedUSD, b.TotalUSD) {
		t.Errorf("total $%.2f != parts (root %.2f + sub %.2f + unres %.2f)",
			b.TotalUSD, b.DirectRootUSD, b.DirectSubagentUSD, b.UnresolvedUSD)
	}
}

// TestRootCostBreakdownEmpty proves an empty report yields a zero breakdown.
func TestRootCostBreakdownEmpty(t *testing.T) {
	b := buildRootCostBreakdown(nil)
	if b.TotalUSD != 0 || len(b.Roots) != 0 {
		t.Errorf("empty breakdown = %+v, want zero", b)
	}
}
