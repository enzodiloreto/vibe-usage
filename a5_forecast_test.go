package main

import (
	"testing"
	"time"
)

// brussels loads the Europe/Brussels timezone for DST tests, skipping when the
// zone database is unavailable on the host.
func brussels(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Skipf("Europe/Brussels timezone unavailable: %v", err)
	}
	return loc
}

// forecastFixtureSnapshots builds a snapshot timeline with a baseline on day 0
// and one snapshot at noon on each following day, using the given cumulative
// token counts. now is the final snapshot time.
func forecastFixtureSnapshots(start time.Time, cumulative []int64) (snapshots []historySnapshot, now time.Time) {
	for i, total := range cumulative {
		at := start.AddDate(0, 0, i).Add(12 * time.Hour) // noon each day
		snapshots = append(snapshots, historyTestSnapshot(at, historyTestSession("root-a", Usage{InputTokens: total, TotalTokens: total})))
	}
	now = snapshots[len(snapshots)-1].RecordedAt
	return snapshots, now
}

// TestForecastPaceThreeDaysIncludingIdle proves the spec case: three complete
// days of $6, $0 and $3 yield a $3/day pace, with the observed idle day
// counting in the denominator.
func TestForecastPaceThreeDaysIncludingIdle(t *testing.T) {
	// Fixed price: cost = tokens/1000. Baseline day 0, then days 1..4.
	// Day1 +6000 ($6), Day2 idle ($0), Day3 +3000 ($3), Day4 idle (now).
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	snapshots, now := forecastFixtureSnapshots(start, []int64{0, 6000, 6000, 9000, 9000})
	days := dailyCostBuckets(snapshots, fixedTestPrices(), now)

	f := BuildForecast(days, now, 9.0, time.Minute)
	if f.Status != "ok" {
		t.Fatalf("forecast unavailable: %s", f.Reason)
	}
	if f.EligibleDays != 3 {
		t.Errorf("eligible days = %d, want 3 (baseline day and today excluded)", f.EligibleDays)
	}
	if !nearlyEqual(f.AvgDailyUSD, 3.0) {
		t.Errorf("avg daily = %f, want 3.0 (($6+$0+$3)/3)", f.AvgDailyUSD)
	}
	if f.Gaps != 0 {
		t.Errorf("gaps = %d, want 0", f.Gaps)
	}
}

// TestForecastUnavailableWithGap proves the spec case: two eligible days and
// one unobserved gap leave the forecast unavailable (below the 3-day minimum).
func TestForecastUnavailableWithGap(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// Baseline day0, day1 +6000, day2 GAP (no snapshot), day3 +3000, day4 now.
	// Construct snapshots manually to skip day 2.
	snapshots := []historySnapshot{
		historyTestSnapshot(start.Add(12*time.Hour), historyTestSession("root-a", Usage{InputTokens: 0, TotalTokens: 0})),
		historyTestSnapshot(start.AddDate(0, 0, 1).Add(12*time.Hour), historyTestSession("root-a", Usage{InputTokens: 6000, TotalTokens: 6000})),
		// day 2 missing entirely (recording gap)
		historyTestSnapshot(start.AddDate(0, 0, 3).Add(12*time.Hour), historyTestSession("root-a", Usage{InputTokens: 9000, TotalTokens: 9000})),
		historyTestSnapshot(start.AddDate(0, 0, 4).Add(12*time.Hour), historyTestSession("root-a", Usage{InputTokens: 9000, TotalTokens: 9000})),
	}
	now := snapshots[len(snapshots)-1].RecordedAt
	days := dailyCostBuckets(snapshots, fixedTestPrices(), now)

	f := BuildForecast(days, now, 9.0, time.Minute)
	if f.Status != "unavailable" {
		t.Fatalf("forecast with 2 eligible days + 1 gap should be unavailable, got %+v", f)
	}
	if f.EligibleDays != 2 {
		t.Errorf("eligible days = %d, want 2", f.EligibleDays)
	}
}

// TestForecastQualityLevels proves the deterministic High/Moderate/Low/
// Unavailable quality rules.
func TestForecastQualityLevels(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	mkDays := func(n int) []dailySpend {
		var days []dailySpend
		for i := n; i >= 1; i-- {
			days = append(days, dailySpend{day: now.AddDate(0, 0, -i), cost: 2.0})
		}
		return days
	}

	// Seven fresh complete days -> High.
	f := BuildForecast(mkDays(7), now, 14.0, time.Minute)
	if f.Quality != "High" {
		t.Errorf("7 fresh days quality = %q, want High (%s)", f.Quality, f.QualityReason)
	}
	// Three to six days -> Moderate.
	f = BuildForecast(mkDays(4), now, 8.0, time.Minute)
	if f.Quality != "Moderate" {
		t.Errorf("4 fresh days quality = %q, want Moderate (%s)", f.Quality, f.QualityReason)
	}
	// Stale data -> Unavailable.
	f = BuildForecast(mkDays(7), now, 14.0, 72*time.Hour)
	if f.Status != "unavailable" || f.Quality != "Unavailable" {
		t.Errorf("stale data should be Unavailable, got status=%q quality=%q", f.Status, f.Quality)
	}
	// Too few days -> Unavailable.
	f = BuildForecast(mkDays(2), now, 4.0, time.Minute)
	if f.Status != "unavailable" {
		t.Errorf("2 days should be unavailable, got %+v", f)
	}
}

// TestForecastQualityLowOnGaps proves significant gaps inside the observation
// window drop quality to Low even when enough days exist.
func TestForecastQualityLowOnGaps(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// 4 eligible days spread across a 7-day window (3 gaps).
	days := []dailySpend{
		{day: now.AddDate(0, 0, -7), cost: 2.0},
		{day: now.AddDate(0, 0, -5), cost: 2.0},
		{day: now.AddDate(0, 0, -3), cost: 2.0},
		{day: now.AddDate(0, 0, -1), cost: 2.0},
	}
	f := BuildForecast(days, now, 8.0, time.Minute)
	if f.Status != "ok" {
		t.Fatalf("forecast should compute with 4 eligible days: %s", f.Reason)
	}
	if f.Gaps != 3 {
		t.Errorf("gaps = %d, want 3", f.Gaps)
	}
	if f.Quality != "Low" {
		t.Errorf("quality with 3 gaps = %q, want Low (%s)", f.Quality, f.QualityReason)
	}
}

// TestLocalDayLengthDST proves the actual local day length is 23, 24, or 25
// hours across the Europe/Brussels DST transitions, and that the intra-day
// forecast fraction divides by it rather than a fixed 24 hours.
func TestLocalDayLengthDST(t *testing.T) {
	loc := brussels(t)

	// Spring forward: 2026-03-29 has 23 hours in Europe/Brussels.
	spring := time.Date(2026, 3, 29, 12, 0, 0, 0, loc)
	if got := localDayLength(spring, loc); got != 23*time.Hour {
		t.Errorf("spring-forward day length = %s, want 23h", got)
	}
	// Fall back: 2026-10-25 has 25 hours.
	fall := time.Date(2026, 10, 25, 12, 0, 0, 0, loc)
	if got := localDayLength(fall, loc); got != 25*time.Hour {
		t.Errorf("fall-back day length = %s, want 25h", got)
	}
	// An ordinary day has 24 hours.
	ordinary := time.Date(2026, 12, 25, 12, 0, 0, 0, loc)
	if got := localDayLength(ordinary, loc); got != 24*time.Hour {
		t.Errorf("ordinary day length = %s, want 24h", got)
	}

	// On the 23-hour spring day, local noon is only 11 absolute hours after
	// midnight (the 02:00-03:00 hour is skipped). The elapsed fraction must use
	// the real 23h day length, not a fixed 24h.
	midnight := localMidnightAt(spring, loc)
	absoluteElapsed := spring.Sub(midnight).Hours() // 11h, not 12h
	if absoluteElapsed != 11 {
		t.Errorf("spring noon absolute elapsed = %fh, want 11h (skipped hour)", absoluteElapsed)
	}
	withDayLength := absoluteElapsed / localDayLength(spring, loc).Hours() // 11/23
	naive := absoluteElapsed / 24.0                                        // 11/24
	if withDayLength == naive {
		t.Errorf("day-length fraction should differ from naive 24h fraction on a DST day")
	}
	if withDayLength <= naive {
		t.Errorf("23h-day fraction (%f) should exceed naive 24h fraction (%f)", withDayLength, naive)
	}
}

// TestForecastDSTProjectionUsesActualDayLength proves the projected remainder
// of today uses the real day length on a DST transition day.
func TestForecastDSTProjectionUsesActualDayLength(t *testing.T) {
	loc := brussels(t)
	// Spring-forward day 2026-03-29 (23h). now = local noon.
	now := time.Date(2026, 3, 29, 12, 0, 0, 0, loc)
	// Three prior complete days at $2 each.
	var days []dailySpend
	for i := 3; i >= 1; i-- {
		days = append(days, dailySpend{day: localMidnightAt(now.AddDate(0, 0, -i), loc), cost: 2.0})
	}
	f := BuildForecast(days, now, 6.0, time.Minute)
	if f.Status != "ok" {
		t.Fatalf("forecast unavailable: %s", f.Reason)
	}
	// The projected remainder of today must use the real 23-hour day length.
	// Compute the expected value from the actual timestamps and day length.
	midnight := localMidnightAt(now, loc)
	dayLen := localDayLength(now, loc).Hours() // 23 on the spring-forward day
	if dayLen != 23 {
		t.Fatalf("test requires a 23-hour day, got %f", dayLen)
	}
	elapsed := now.Sub(midnight).Hours() / dayLen
	remainingToday := 1 - elapsed
	// March has 31 days; today is the 29th, so 2 whole days remain after today.
	want := 6.0 + 2.0*(2.0+remainingToday)
	if !nearlyEqual(f.ProjectedMonthUSD, want) {
		t.Errorf("DST projected month = %f, want %f (23-hour day)", f.ProjectedMonthUSD, want)
	}
	// And it must differ from what a naive fixed-24h assumption would produce.
	naiveElapsed := now.Sub(midnight).Hours() / 24.0
	naive := 6.0 + 2.0*(2.0+(1-naiveElapsed))
	if nearlyEqual(f.ProjectedMonthUSD, naive) {
		t.Errorf("DST projection should differ from a fixed-24h assumption (%f)", naive)
	}
}

// TestForecastProjectFilterIsolation proves a second project with much larger
// usage cannot affect the first project's forecast, because analytics use the
// report's filtered events.
func TestForecastProjectFilterIsolation(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// Two projects: small (root-a in /tmp/a) and large (root-b in /tmp/b).
	// Small adds 1000 tokens/day; large adds 100000 tokens/day.
	var snapshots []historySnapshot
	smallCum, largeCum := int64(0), int64(0)
	for i := 0; i < 6; i++ {
		at := start.AddDate(0, 0, i).Add(12 * time.Hour)
		if i > 0 {
			smallCum += 1000
			largeCum += 100000
		}
		small := historyTestSession("root-a", Usage{InputTokens: smallCum, TotalTokens: smallCum})
		small.WorkingDirectory = "/tmp/a"
		large := historyTestSession("root-b", Usage{InputTokens: largeCum, TotalTokens: largeCum})
		large.WorkingDirectory = "/tmp/b"
		snapshots = append(snapshots, historyTestSnapshot(at, small, large))
	}
	now := snapshots[len(snapshots)-1].RecordedAt
	live := snapshots[len(snapshots)-1].Sessions

	// Unfiltered analytics events include both projects.
	allOpts := ReportOptions{Cost: true, Prices: fixedTestPrices()}
	allEvents := filteredAnalyticsEvents(live, snapshots, allOpts, now)
	allDays := dailyCostBucketsFromEvents(snapshots, allEvents, fixedTestPrices(), now)
	allForecast := BuildForecast(allDays, now, 0, time.Minute)

	// Filtered to project /tmp/a only.
	filterOpts := ReportOptions{Cost: true, Prices: fixedTestPrices(), Project: "/tmp/a"}
	aEvents := filteredAnalyticsEvents(live, snapshots, filterOpts, now)
	aDays := dailyCostBucketsFromEvents(snapshots, aEvents, fixedTestPrices(), now)
	aForecast := BuildForecast(aDays, now, 0, time.Minute)

	// The large project must not change the small project's pace. Small adds
	// $1/day (1000 tokens at $1000/M); large adds $100/day.
	if !nearlyEqual(aForecast.AvgDailyUSD, 1.0) {
		t.Errorf("project-a pace = %f, want 1.0 (isolated from project b)", aForecast.AvgDailyUSD)
	}
	if allForecast.AvgDailyUSD <= aForecast.AvgDailyUSD {
		t.Errorf("unfiltered pace (%f) should exceed project-a pace (%f) because project b is larger",
			allForecast.AvgDailyUSD, aForecast.AvgDailyUSD)
	}
}

// TestCountLocalDaysDST proves the local-day counter steps by calendar day
// across DST transitions without drifting.
func TestCountLocalDaysDST(t *testing.T) {
	loc := brussels(t)
	// Span the spring-forward transition: Mar 28 -> Mar 30 is 3 local days
	// (28, 29, 30) even though the 29th is only 23 hours.
	start := time.Date(2026, 3, 28, 0, 0, 0, 0, loc)
	end := time.Date(2026, 3, 30, 0, 0, 0, 0, loc)
	if got := countLocalDays(start, end, loc); got != 3 {
		t.Errorf("countLocalDays across spring-forward = %d, want 3", got)
	}
	// Span the fall-back transition: Oct 24 -> Oct 26 is 3 local days.
	start = time.Date(2026, 10, 24, 0, 0, 0, 0, loc)
	end = time.Date(2026, 10, 26, 0, 0, 0, 0, loc)
	if got := countLocalDays(start, end, loc); got != 3 {
		t.Errorf("countLocalDays across fall-back = %d, want 3", got)
	}
}
