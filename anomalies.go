package main

import (
	"fmt"
	"sort"
	"time"
)

// anomalies.go detects unusual daily spending (C4), kept distinct from
// heavy-session classification. The baseline is explainable and deterministic:
// the median and median absolute deviation (MAD) across previous eligible
// days, with a minimum sample size and a material absolute increase. The
// evaluated day is excluded from its own baseline, a recording gap never
// becomes an anomaly, and partial days are deferred.

const (
	anomalyMinBaseline    = 3   // minimum previous eligible days required
	anomalyBaselineWindow = 7   // use at most this many previous days
	anomalyK              = 3.0 // MAD multiplier for the expected upper bound
	anomalyMinAbsoluteUSD = 5.0 // material absolute increase required
	anomalyZeroVarUSD     = 5.0 // zero-variance fallback absolute threshold
)

// SpendingAnomaly is one flagged day of unusual spending.
type SpendingAnomaly struct {
	Date              string  `json:"date"`
	MeasuredUSD       float64 `json:"measured_usd"`
	ExpectedMedianUSD float64 `json:"expected_median_usd"`
	ExpectedHighUSD   float64 `json:"expected_high_usd"`
	AbsoluteChangeUSD float64 `json:"absolute_change_usd"`
	TopProject        string  `json:"top_project,omitempty"`
	TopModel          string  `json:"top_model,omitempty"`
	Reason            string  `json:"reason"`
}

// median returns the median of a sorted-or-unsorted slice of values.
func median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2
}

// medianAbsoluteDeviation returns the MAD around the given median.
func medianAbsoluteDeviation(values []float64, med float64) float64 {
	if len(values) == 0 {
		return 0
	}
	devs := make([]float64, len(values))
	for i, v := range values {
		d := v - med
		if d < 0 {
			d = -d
		}
		devs[i] = d
	}
	return median(devs)
}

// dayContributor holds the top project and model by cost for one local day.
type dayContributor struct {
	TopProject string
	TopModel   string
}

// detectSpendingAnomalies flags days whose measured spend is unusually high
// versus a median/MAD baseline of previous eligible days. days carries the
// per-day cost and coverage (from dailyCostBucketsFromEvents); contributors
// maps a local day key ("2006-01-02") to its top project/model. The evaluated
// day is excluded from its baseline; a day immediately after an unobserved gap
// is skipped so a recording gap is never reported as an anomaly.
func detectSpendingAnomalies(days []dailySpend, contributors map[string]dayContributor, now time.Time) []SpendingAnomaly {
	loc := now.Location()
	todayMidnight := localMidnightAt(now, loc)
	// Eligible completed days: observed, not partial, before today, oldest first.
	var eligible []dailySpend
	for _, d := range days {
		if !d.partial && d.day.Before(todayMidnight) {
			eligible = append(eligible, d)
		}
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].day.Before(eligible[j].day) })

	observedDay := make(map[string]bool, len(days))
	for _, d := range days {
		observedDay[d.day.Format("2006-01-02")] = true
	}

	var anomalies []SpendingAnomaly
	for i, day := range eligible {
		if i < anomalyMinBaseline {
			continue // not enough prior days for a baseline
		}
		// A day right after an unobserved gap is skipped: its cost is inflated
		// by the gap-spanning interval, which is a recording artifact.
		prevDay := day.day.AddDate(0, 0, -1)
		if !observedDay[prevDay.Format("2006-01-02")] {
			continue
		}
		// Baseline: up to anomalyBaselineWindow previous eligible days,
		// excluding the evaluated day.
		start := i - anomalyBaselineWindow
		if start < 0 {
			start = 0
		}
		baselineDays := eligible[start:i]
		if len(baselineDays) < anomalyMinBaseline {
			continue
		}
		baseline := make([]float64, len(baselineDays))
		for j, d := range baselineDays {
			baseline[j] = d.cost
		}
		med := median(baseline)
		mad := medianAbsoluteDeviation(baseline, med)

		var upper float64
		var reason string
		if mad > 0 {
			upper = med + anomalyK*mad
			reason = fmt.Sprintf("median $%.2f + %g×MAD ($%.2f) over %d prior days", med, anomalyK, mad, len(baseline))
		} else {
			// Zero-variance fallback: a flat baseline has no spread, so require
			// a material absolute increase above the median.
			upper = med + anomalyZeroVarUSD
			reason = fmt.Sprintf("flat baseline (median $%.2f, MAD 0) over %d prior days; requires a $%.2f increase", med, len(baseline), anomalyZeroVarUSD)
		}
		change := day.cost - med
		if day.cost <= upper || change < anomalyMinAbsoluteUSD {
			continue // within the expected range or not a material increase
		}
		key := day.day.Format("2006-01-02")
		anomaly := SpendingAnomaly{
			Date:              key,
			MeasuredUSD:       day.cost,
			ExpectedMedianUSD: med,
			ExpectedHighUSD:   upper,
			AbsoluteChangeUSD: change,
			Reason:            reason,
		}
		if c, ok := contributors[key]; ok {
			anomaly.TopProject = c.TopProject
			anomaly.TopModel = c.TopModel
		}
		anomalies = append(anomalies, anomaly)
	}
	return anomalies
}

// buildDayContributors computes the top project and model by cost for each
// local day from the filtered events, for anomaly drill-down context.
func buildDayContributors(events []historyEvent, prices PriceTable, loc *time.Location) map[string]dayContributor {
	type dayAgg struct {
		projectCost map[string]float64
		modelCost   map[string]float64
	}
	byDay := make(map[string]*dayAgg)
	for _, ev := range events {
		key := ev.end.In(loc).Format("2006-01-02")
		agg := byDay[key]
		if agg == nil {
			agg = &dayAgg{projectCost: map[string]float64{}, modelCost: map[string]float64{}}
			byDay[key] = agg
		}
		cost := costFor(ev.session.Usage, prices.priceFor(ev.session.Model))
		proj := ev.session.WorkingDirectory
		if proj == "" {
			proj = "(unknown)"
		}
		model := ev.session.Model
		if model == "" {
			model = "(unknown)"
		}
		agg.projectCost[proj] += cost
		agg.modelCost[model] += cost
	}
	out := make(map[string]dayContributor, len(byDay))
	for key, agg := range byDay {
		out[key] = dayContributor{
			TopProject: topKeyByCost(agg.projectCost),
			TopModel:   topKeyByCost(agg.modelCost),
		}
	}
	return out
}

// topKeyByCost returns the key with the highest cost, breaking ties by name.
func topKeyByCost(costs map[string]float64) string {
	best := ""
	bestCost := 0.0
	for k, v := range costs {
		if v > bestCost || (v == bestCost && best != "" && k < best) {
			best = k
			bestCost = v
		}
	}
	return best
}
