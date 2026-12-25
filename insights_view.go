package main

import (
	"fmt"
)

// insights_view.go formats the derived Insights into display-ready rows for the
// server-rendered dashboard. All formatting lives here (not in the template) so
// it stays testable and the template stays a dumb, script-free renderer. No
// value here links to /session/<id>, so the panel never disturbs the session
// table's row-order contracts.

// insightRow is one label/value/note line in the insights panel.
type insightRow struct {
	Label string
	Value string
	Note  string
}

// comparisonView is the rendered equivalent-window comparison.
type comparisonView struct {
	Kind          string
	CurrentLabel  string
	CurrentValue  string
	PreviousLabel string
	PreviousValue string
	Delta         string
	DeltaClass    string // "up", "down", "flat", or "suppressed"
	Suppressed    string
	Note          string
}

// heavySessionView is one flagged heavy session.
type heavySessionView struct {
	ID     string
	Title  string
	Model  string
	Value  string
	Share  string
	Reason string
}

// cheaperModelView is one cheaper-model what-if.
type cheaperModelView struct {
	From       string
	To         string
	Current    string
	Simulated  string
	Difference string
}

// rootCostView is the rendered root/subagent breakdown for the dashboard.
type rootCostView struct {
	Summary  string
	RootRows []rootCostRowView
	HasAny   bool
}

// rootCostRowView is one flattened row of the root/subagent tree.
type rootCostRowView struct {
	ID         string
	Title      string
	Depth      int
	DepthClass string // CSS class for indentation, computed in Go (no inline style)
	Direct     string
	Inclusive  string
	IsRoot     bool
}

// anomalyView is one rendered spending anomaly.
type anomalyView struct {
	Date     string
	Measured string
	Expected string
	Change   string
	Top      string
	Reason   string
}

// insightsPanel bundles every rendered insights block; HasAny reports whether
// any block has content.
type insightsPanel struct {
	CacheRows     []insightRow
	Comparison    *comparisonView
	ForecastRows  []insightRow
	HeavySessions []heavySessionView
	CheaperModels []cheaperModelView
	Simulation    *cheaperModelView
	RootCosts     *rootCostView
	Anomalies     []anomalyView
	HasAny        bool
}

// buildInsightsPanel formats the derived insights for the dashboard. It returns
// nil when there is nothing worth showing, so the template can guard on a
// single value. costEnabled controls whether cost figures are shown alongside
// token figures.
func buildInsightsPanel(ins *Insights, costEnabled bool) *insightsPanel {
	if ins == nil {
		return nil
	}
	panel := &insightsPanel{}

	// Cache rows: hit rate, savings, and the change versus the prior window.
	if ins.CacheHitRateOK {
		panel.CacheRows = append(panel.CacheRows, insightRow{Label: "Cache hit rate", Value: fmt.Sprintf("%.1f%%", ins.CacheHitRate*100)})
	}
	if ins.CacheSavingsNote != "" {
		panel.CacheRows = append(panel.CacheRows, insightRow{Label: "Estimated cache savings", Value: fmt.Sprintf("$%.2f", ins.CacheSavingsUSD), Note: ins.CacheSavingsNote})
	}
	if ins.CacheHitRateChangePP != nil {
		panel.CacheRows = append(panel.CacheRows, insightRow{Label: "Cache hit-rate change", Value: fmt.Sprintf("%+.1f pp", *ins.CacheHitRateChangePP), Note: ins.CacheHitRateChangeNote})
	}

	// Equivalent-window comparison.
	if ins.Comparison != nil {
		panel.Comparison = buildComparisonView(ins.Comparison, costEnabled)
	}

	// Forecast rows.
	if ins.Forecast != nil {
		f := ins.Forecast
		if f.Status == "ok" {
			note := fmt.Sprintf("MTD $%.2f · avg $%.2f/day over %d day(s)", f.MonthToDateUSD, f.AvgDailyUSD, f.EligibleDays)
			if f.Quality != "" {
				note += fmt.Sprintf(" · quality %s", f.Quality)
			}
			panel.ForecastRows = append(panel.ForecastRows, insightRow{
				Label: "Projected month",
				Value: fmt.Sprintf("$%.2f", f.ProjectedMonthUSD),
				Note:  note,
			})
			if f.QualityReason != "" {
				panel.ForecastRows = append(panel.ForecastRows, insightRow{Label: "Forecast quality", Value: f.Quality, Note: f.QualityReason})
			}
			if f.EstimatedTodayUSD > 0 {
				panel.ForecastRows = append(panel.ForecastRows, insightRow{Label: "Estimated spend today", Value: fmt.Sprintf("$%.2f", f.EstimatedTodayUSD)})
			}
			if f.TimeToBudgetNote != "" {
				panel.ForecastRows = append(panel.ForecastRows, insightRow{Label: "Time to budget", Value: f.TimeToBudgetNote})
			}
		} else {
			panel.ForecastRows = append(panel.ForecastRows, insightRow{Label: "Forecast", Value: "unavailable", Note: f.Reason})
		}
	}

	// Heavy sessions.
	for _, h := range ins.HeavySessions {
		panel.HeavySessions = append(panel.HeavySessions, heavySessionView{
			ID:     h.ID,
			Title:  h.Title,
			Model:  h.Model,
			Value:  fmt.Sprintf("$%.2f", h.CostUSD),
			Share:  fmt.Sprintf("%.1f%% of cost", h.CostShare*100),
			Reason: h.Reason,
		})
	}

	// Cheaper-model what-ifs.
	for _, s := range ins.CheaperModels {
		panel.CheaperModels = append(panel.CheaperModels, cheaperModelView{
			From:       s.FromModel,
			To:         s.ToModel,
			Current:    fmt.Sprintf("$%.2f", s.CurrentCostUSD),
			Simulated:  fmt.Sprintf("$%.2f", s.SimulatedCostUSD),
			Difference: fmt.Sprintf("$%.2f", s.DifferenceUSD),
		})
	}
	if ins.Simulation != nil {
		s := ins.Simulation
		panel.Simulation = &cheaperModelView{
			From:       s.FromModel,
			To:         s.ToModel,
			Current:    fmt.Sprintf("$%.2f", s.CurrentCostUSD),
			Simulated:  fmt.Sprintf("$%.2f", s.SimulatedCostUSD),
			Difference: fmt.Sprintf("$%.2f", s.DifferenceUSD),
		}
	}

	// Root/subagent cost breakdown (C5).
	if ins.RootCosts != nil && ins.RootCosts.TotalUSD > 0 {
		panel.RootCosts = buildRootCostView(ins.RootCosts)
	}

	// Spending anomalies (C4).
	for _, a := range ins.Anomalies {
		top := ""
		if a.TopProject != "" || a.TopModel != "" {
			top = a.TopProject
			if a.TopModel != "" {
				if top != "" {
					top += " · "
				}
				top += a.TopModel
			}
		}
		panel.Anomalies = append(panel.Anomalies, anomalyView{
			Date:     a.Date,
			Measured: fmt.Sprintf("$%.2f", a.MeasuredUSD),
			Expected: fmt.Sprintf("$%.2f–$%.2f", a.ExpectedMedianUSD, a.ExpectedHighUSD),
			Change:   fmt.Sprintf("+$%.2f", a.AbsoluteChangeUSD),
			Top:      top,
			Reason:   a.Reason,
		})
	}

	panel.HasAny = len(panel.CacheRows) > 0 || panel.Comparison != nil || len(panel.ForecastRows) > 0 ||
		len(panel.HeavySessions) > 0 || len(panel.CheaperModels) > 0 || panel.Simulation != nil ||
		panel.RootCosts != nil || len(panel.Anomalies) > 0
	if !panel.HasAny {
		return nil
	}
	return panel
}

// buildRootCostView flattens the root/subagent tree into display rows with a
// summary line, for a native <details> tree in the template.
func buildRootCostView(b *RootCostBreakdown) *rootCostView {
	view := &rootCostView{Summary: b.rootCostSummaryLine(), HasAny: true}
	var flatten func(nodes []RootCostNode, depth int)
	flatten = func(nodes []RootCostNode, depth int) {
		for _, n := range nodes {
			depthClass := "depth-0"
			if depth > 0 && depth <= 6 {
				depthClass = fmt.Sprintf("depth-%d", depth)
			} else if depth > 6 {
				depthClass = "depth-6"
			}
			view.RootRows = append(view.RootRows, rootCostRowView{
				ID:         n.ID,
				Title:      n.Title,
				Depth:      depth,
				DepthClass: depthClass,
				Direct:     fmt.Sprintf("$%.2f", n.DirectCostUSD),
				Inclusive:  fmt.Sprintf("$%.2f", n.InclusiveCostUSD),
				IsRoot:     depth == 0,
			})
			flatten(n.Children, depth+1)
		}
	}
	flatten(b.Roots, 0)
	return view
}

// buildComparisonView renders one window comparison, choosing the cost delta
// when pricing is enabled and the token delta otherwise, and marking the
// direction class for styling.
func buildComparisonView(cmp *WindowComparison, costEnabled bool) *comparisonView {
	formatWindow := func(cost float64, tokens int64) string {
		if costEnabled {
			return fmt.Sprintf("$%.2f · %s tokens", cost, formatInt(tokens))
		}
		return fmt.Sprintf("%s tokens", formatInt(tokens))
	}
	view := &comparisonView{
		Kind:          cmp.Kind,
		CurrentLabel:  cmp.CurrentLabel,
		CurrentValue:  formatWindow(cmp.CurrentCost, cmp.CurrentTokens),
		PreviousLabel: cmp.PreviousLabel,
		PreviousValue: formatWindow(cmp.PreviousCost, cmp.PreviousTokens),
		Suppressed:    cmp.SuppressedReason,
		Note:          cmp.Note,
	}
	// Pick the headline delta: cost when enabled and available, else tokens.
	var delta *float64
	if costEnabled && cmp.CostDeltaPct != nil {
		delta = cmp.CostDeltaPct
		view.Delta = fmt.Sprintf("Cost %+.1f%% · tokens %s", *cmp.CostDeltaPct, formatDeltaPct(cmp.TokenDeltaPct))
	} else if cmp.TokenDeltaPct != nil {
		delta = cmp.TokenDeltaPct
		view.Delta = fmt.Sprintf("Tokens %+.1f%%", *cmp.TokenDeltaPct)
	}
	switch {
	case delta == nil:
		view.DeltaClass = "suppressed"
	case *delta > 0:
		view.DeltaClass = "up"
	case *delta < 0:
		view.DeltaClass = "down"
	default:
		view.DeltaClass = "flat"
	}
	return view
}
