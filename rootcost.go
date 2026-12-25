package main

import (
	"fmt"
	"sort"
	"strings"
)

// rootcost.go computes the root-agent vs subagent cost breakdown for a report.
// A session's day/model/project rows are first summed by ID so each original
// session contributes exactly once, then the parent links form a forest whose
// inclusive costs roll up to each root. Sessions whose parent is missing from
// the filtered set fall into a separate unresolved bucket, and cycles are
// guarded so malformed parent links cannot loop forever (C5).

// RootCostNode is one session in the root/subagent tree.
type RootCostNode struct {
	ID               string         `json:"id"`
	Title            string         `json:"title,omitempty"`
	Model            string         `json:"model,omitempty"`
	ModelInherited   bool           `json:"model_inherited,omitempty"`
	DirectCostUSD    float64        `json:"direct_cost_usd"`    // this session's own cost
	InclusiveCostUSD float64        `json:"inclusive_cost_usd"` // this session + descendants
	Tokens           int64          `json:"tokens"`
	Children         []RootCostNode `json:"children,omitempty"`
}

// RootCostBreakdown separates direct root spend, direct subagent spend, and an
// unresolved bucket for sessions whose parent is not in the filtered set.
type RootCostBreakdown struct {
	DirectRootUSD     float64        `json:"direct_root_usd"`
	DirectSubagentUSD float64        `json:"direct_subagent_usd"`
	UnresolvedUSD     float64        `json:"unresolved_usd,omitempty"`
	TotalUSD          float64        `json:"total_usd"`
	RootShare         float64        `json:"root_share"`     // DirectRootUSD / TotalUSD
	SubagentShare     float64        `json:"subagent_share"` // DirectSubagentUSD / TotalUSD
	Roots             []RootCostNode `json:"roots,omitempty"`
	HasUnresolved     bool           `json:"has_unresolved,omitempty"`
}

// buildRootCostBreakdown computes the root/subagent breakdown for the given
// (already filtered) sessions. Cost must already be populated on each session
// (CostUSD). Sessions are aggregated by ID first so a session spanning multiple
// days, models, or projects contributes one direct cost.
func buildRootCostBreakdown(sessions []Session) RootCostBreakdown {
	var out RootCostBreakdown
	if len(sessions) == 0 {
		return out
	}

	// Aggregate by ID: sum cost and tokens, keep first-seen metadata.
	type agg struct {
		session Session
		cost    float64
		tokens  int64
	}
	byID := make(map[string]*agg, len(sessions))
	var order []string
	for _, s := range sessions {
		a, ok := byID[s.ID]
		if !ok {
			a = &agg{session: s}
			byID[s.ID] = a
			order = append(order, s.ID)
		}
		a.cost += s.CostUSD
		a.tokens += s.Usage.TotalTokens
	}

	// Build the parent -> children map and classify roots vs unresolved.
	children := make(map[string][]string)
	var rootIDs []string
	for _, id := range order {
		a := byID[id]
		parent := a.session.ParentID
		switch {
		case parent == "":
			rootIDs = append(rootIDs, id)
		case parent == id:
			// Self-parent is a cycle; treat as a root to stay total-preserving.
			rootIDs = append(rootIDs, id)
		default:
			if _, ok := byID[parent]; !ok {
				out.UnresolvedUSD += a.cost
				out.HasUnresolved = true
			} else {
				children[parent] = append(children[parent], id)
			}
		}
	}

	// Inclusive cost via post-order DFS with a cycle guard.
	inclusive := make(map[string]float64, len(byID))
	var computeInclusive func(id string, visiting map[string]bool) float64
	computeInclusive = func(id string, visiting map[string]bool) float64 {
		if v, ok := inclusive[id]; ok {
			return v
		}
		if visiting[id] {
			return 0 // cycle: contribute nothing further
		}
		visiting[id] = true
		defer delete(visiting, id)
		total := byID[id].cost
		for _, child := range children[id] {
			total += computeInclusive(child, visiting)
		}
		inclusive[id] = total
		return total
	}

	// Build display nodes and accumulate direct totals.
	var buildNode func(id string, visiting map[string]bool) RootCostNode
	buildNode = func(id string, visiting map[string]bool) RootCostNode {
		a := byID[id]
		node := RootCostNode{
			ID:               id,
			Title:            a.session.Title,
			Model:            a.session.Model,
			ModelInherited:   a.session.ModelInherited,
			DirectCostUSD:    a.cost,
			InclusiveCostUSD: computeInclusive(id, map[string]bool{}),
			Tokens:           a.tokens,
		}
		if visiting[id] {
			return node // cycle guard for the display tree
		}
		visiting[id] = true
		defer delete(visiting, id)
		for _, child := range children[id] {
			node.Children = append(node.Children, buildNode(child, visiting))
		}
		sort.Slice(node.Children, func(i, j int) bool {
			if node.Children[i].InclusiveCostUSD != node.Children[j].InclusiveCostUSD {
				return node.Children[i].InclusiveCostUSD > node.Children[j].InclusiveCostUSD
			}
			return node.Children[i].ID < node.Children[j].ID
		})
		return node
	}

	for _, id := range rootIDs {
		a := byID[id]
		out.DirectRootUSD += a.cost
		out.Roots = append(out.Roots, buildNode(id, map[string]bool{}))
	}
	// Direct subagent cost is every non-root, non-unresolved session's own cost.
	for _, id := range order {
		a := byID[id]
		if a.session.ParentID == "" || a.session.ParentID == id {
			continue // root
		}
		if _, ok := byID[a.session.ParentID]; !ok {
			continue // unresolved (counted separately)
		}
		out.DirectSubagentUSD += a.cost
	}
	sort.Slice(out.Roots, func(i, j int) bool {
		if out.Roots[i].InclusiveCostUSD != out.Roots[j].InclusiveCostUSD {
			return out.Roots[i].InclusiveCostUSD > out.Roots[j].InclusiveCostUSD
		}
		return out.Roots[i].ID < out.Roots[j].ID
	})

	out.TotalUSD = out.DirectRootUSD + out.DirectSubagentUSD + out.UnresolvedUSD
	if out.TotalUSD > 0 {
		out.RootShare = out.DirectRootUSD / out.TotalUSD
		out.SubagentShare = out.DirectSubagentUSD / out.TotalUSD
	}
	return out
}

// rootCostSummaryLine renders a one-line human summary of the breakdown.
func (b RootCostBreakdown) rootCostSummaryLine() string {
	if b.TotalUSD <= 0 {
		return ""
	}
	var parts []string
	parts = append(parts, sprintfUSD("root", b.DirectRootUSD, b.RootShare))
	parts = append(parts, sprintfUSD("subagent", b.DirectSubagentUSD, b.SubagentShare))
	if b.HasUnresolved {
		parts = append(parts, sprintfUSD("unresolved", b.UnresolvedUSD, 0))
	}
	return strings.Join(parts, " · ")
}

func sprintfUSD(label string, usd, share float64) string {
	if share > 0 {
		return fmt.Sprintf("%s $%.2f (%.1f%%)", label, usd, share*100)
	}
	return fmt.Sprintf("%s $%.2f", label, usd)
}
