package main

import (
	"testing"
	"time"
)

// anomalyDays builds a dailySpend slice from per-day costs, all complete and
// observed, ending the day before now.
func anomalyDays(now time.Time, costs []float64) []dailySpend {
	var days []dailySpend
	for i, c := range costs {
		day := now.AddDate(0, 0, -(len(costs) - i)).Truncate(24 * time.Hour)
		days = append(days, dailySpend{day: localMidnightAt(day, now.Location()), cost: c})
	}
	return days
}

func TestAnomalySingleSpike(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// A flat $2/day baseline, then a single $20 spike.
	days := anomalyDays(now, []float64{2, 2, 2, 2, 2, 2, 20})
	anomalies := detectSpendingAnomalies(days, nil, now)
	if len(anomalies) != 1 {
		t.Fatalf("anomalies = %d, want 1 (the spike)", len(anomalies))
	}
	a := anomalies[0]
	if !nearlyEqual(a.MeasuredUSD, 20.0) {
		t.Errorf("measured = $%.2f, want $20.00", a.MeasuredUSD)
	}
	if !nearlyEqual(a.ExpectedMedianUSD, 2.0) {
		t.Errorf("median = $%.2f, want $2.00", a.ExpectedMedianUSD)
	}
	if a.AbsoluteChangeUSD < anomalyMinAbsoluteUSD {
		t.Errorf("absolute change $%.2f below the $%.2f material threshold", a.AbsoluteChangeUSD, anomalyMinAbsoluteUSD)
	}
	if a.Reason == "" {
		t.Error("anomaly must explain its threshold")
	}
}

func TestAnomalyFlatNoFindings(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	days := anomalyDays(now, []float64{2, 2, 2, 2, 2, 2, 2})
	if got := detectSpendingAnomalies(days, nil, now); len(got) != 0 {
		t.Errorf("flat spending should produce no anomalies, got %d", len(got))
	}
}

func TestAnomalyIdleNoFindings(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	days := anomalyDays(now, []float64{0, 0, 0, 0, 0, 0, 0})
	if got := detectSpendingAnomalies(days, nil, now); len(got) != 0 {
		t.Errorf("idle spending should produce no anomalies, got %d", len(got))
	}
}

func TestAnomalyLowVolumeBelowMaterialThreshold(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// A $0.10/day baseline with a $0.50 day: a large relative jump but below the
	// $5 material absolute threshold, so it is not flagged.
	days := anomalyDays(now, []float64{0.10, 0.10, 0.10, 0.10, 0.10, 0.10, 0.50})
	if got := detectSpendingAnomalies(days, nil, now); len(got) != 0 {
		t.Errorf("sub-threshold low-volume jump should not be flagged, got %d", len(got))
	}
}

func TestAnomalySustainedGrowthNotSpike(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// Gradual sustained growth raises the baseline along with the spend, so no
	// single day stands out as a spike.
	days := anomalyDays(now, []float64{2, 3, 4, 5, 6, 7, 8})
	if got := detectSpendingAnomalies(days, nil, now); len(got) != 0 {
		t.Errorf("sustained growth should not be flagged as a spike, got %d", len(got))
	}
}

func TestAnomalyGapNotReported(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// Baseline days, then a gap (missing day), then a high day right after the
	// gap. The post-gap day must be skipped, not reported as an anomaly.
	base := localMidnightAt(now, now.Location())
	var days []dailySpend
	// days -6..-2 present at $2
	for i := 6; i >= 2; i-- {
		days = append(days, dailySpend{day: base.AddDate(0, 0, -i), cost: 2.0})
	}
	// day -1 is a gap (absent). today is day 0 (excluded as partial/today).
	// Add a high day at day 0? No: today is excluded. Instead make the high day
	// the most recent completed day and the gap the day before it.
	// Rebuild: days -7..-3 at $2, day -2 gap, day -1 high $20.
	days = nil
	for i := 7; i >= 3; i-- {
		days = append(days, dailySpend{day: base.AddDate(0, 0, -i), cost: 2.0})
	}
	// day -2 missing (gap)
	days = append(days, dailySpend{day: base.AddDate(0, 0, -1), cost: 20.0}) // day after gap
	anomalies := detectSpendingAnomalies(days, nil, now)
	for _, a := range anomalies {
		if a.Date == base.AddDate(0, 0, -1).Format("2006-01-02") {
			t.Errorf("post-gap day should be skipped, not flagged: %+v", a)
		}
	}
}

func TestAnomalyExcludesEvaluatedDayFromBaseline(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// If the spike were included in its own baseline the median would rise;
	// excluding it keeps the baseline at $2.
	days := anomalyDays(now, []float64{2, 2, 2, 2, 2, 2, 30})
	anomalies := detectSpendingAnomalies(days, nil, now)
	if len(anomalies) != 1 {
		t.Fatalf("anomalies = %d, want 1", len(anomalies))
	}
	if !nearlyEqual(anomalies[0].ExpectedMedianUSD, 2.0) {
		t.Errorf("baseline median = $%.2f, want $2.00 (spike excluded from baseline)", anomalies[0].ExpectedMedianUSD)
	}
}

func TestAnomalyTooFewBaselineDays(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// Only two prior days: below the minimum baseline, so no anomaly even for a
	// large value.
	days := anomalyDays(now, []float64{2, 2, 50})
	if got := detectSpendingAnomalies(days, nil, now); len(got) != 0 {
		t.Errorf("insufficient baseline should suppress anomalies, got %d", len(got))
	}
}

func TestAnomalyTopContributor(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	days := anomalyDays(now, []float64{2, 2, 2, 2, 2, 2, 20})
	key := localMidnightAt(now.AddDate(0, 0, -1), now.Location()).Format("2006-01-02")
	contributors := map[string]dayContributor{
		key: {TopProject: "/tmp/big", TopModel: "large-model"},
	}
	anomalies := detectSpendingAnomalies(days, contributors, now)
	if len(anomalies) != 1 {
		t.Fatalf("anomalies = %d, want 1", len(anomalies))
	}
	if anomalies[0].TopProject != "/tmp/big" || anomalies[0].TopModel != "large-model" {
		t.Errorf("contributors = %+v, want /tmp/big + large-model", anomalies[0])
	}
}
