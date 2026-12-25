package main

import (
	"fmt"
	"sort"
	"time"
)

// insights.go is a single deterministic calculation layer shared by the
// dashboard, the optional CLI insights view and structured JSON. Every
// function is pure: it derives locally from the report data and price table,
// never calls an AI service, keeps full precision internally and rounds only
// at display time.

// Insights bundles the derived, actionable measurements for one report. It is
// only populated when explicitly requested (--insights or the dashboard), so
// the default CLI stays concise. Every estimate states its assumptions and
// suppresses claims with insufficient evidence.
type Insights struct {
	CacheHitRate     float64           `json:"cache_hit_rate"`
	CacheHitRateOK   bool              `json:"cache_hit_rate_ok"` // false when there is no input
	CacheSavingsUSD  float64           `json:"cache_savings_usd"`
	CacheSavingsNote string            `json:"cache_savings_note,omitempty"`
	TopModels        []RankedGroup     `json:"top_models,omitempty"`
	TopProjects      []RankedGroup     `json:"top_projects,omitempty"`
	Forecast         *Forecast         `json:"forecast,omitempty"`
	Comparison       *WindowComparison `json:"comparison,omitempty"`
	// CacheHitRateChangePP is the cache hit-rate change versus the previous
	// equivalent window, in percentage points (not a relative percent). It is
	// nil when either window has no measured input.
	CacheHitRateChangePP   *float64          `json:"cache_hit_rate_change_pp,omitempty"`
	CacheHitRateChangeNote string            `json:"cache_hit_rate_change_note,omitempty"`
	HeavySessions          []HeavySession    `json:"heavy_sessions,omitempty"`
	CheaperModels          []CheaperModelSim `json:"cheaper_models,omitempty"`
	// Simulation is a whole-report what-if requested with --simulate-model.
	Simulation *CheaperModelSim `json:"simulation,omitempty"`
	// RootCosts separates direct root-agent spend from direct subagent spend,
	// with an inclusive roll-up per root and an unresolved bucket (C5).
	RootCosts *RootCostBreakdown `json:"root_costs,omitempty"`
	// Anomalies flags days of unusual spending versus a median/MAD baseline,
	// distinct from heavy-session classification (C4).
	Anomalies []SpendingAnomaly `json:"anomalies,omitempty"`
}

// buildInsights derives the insights for a report. dailyCosts provides
// fully-observed local-day spend for the forecast (oldest first); it may be
// nil, in which case the forecast reports itself unavailable. prices and
// priceSource price the cache-savings estimate.
func buildInsights(report Report, dailyCosts []dailySpend, now time.Time, prices PriceTable, priceSource string, dataAge time.Duration) *Insights {
	ins := &Insights{}
	// Cache hit rate and savings across the selected total.
	if rate, ok := CacheHitRate(report.Summary.CachedInputTokens, report.Summary.InputTokens); ok {
		ins.CacheHitRate = rate
		ins.CacheHitRateOK = true
	}
	// Cache savings: sum per-model savings before rounding. Models are priced
	// at their own rates; a negative difference is surfaced, not hidden.
	if report.CostEnabled {
		var savings float64
		var negative bool
		for _, session := range report.Sessions {
			p := prices.priceFor(session.Model)
			s := CacheSavingsUSD(session.Usage.CachedInputTokens, p)
			if s < 0 {
				negative = true
			}
			savings += s
		}
		ins.CacheSavingsUSD = savings
		if negative {
			ins.CacheSavingsNote = "some cached-input rates exceed their regular input rates, so part of the estimate is negative; verify the price table"
		} else {
			ins.CacheSavingsNote = "estimated as cached input × (regular − cached input rate); not a realized discount"
		}
	}
	// Rankings by estimated cost with actual shares.
	if report.CostEnabled {
		modelGroups := buildGroups(report.Sessions, "model")
		ins.TopModels = RankGroups(modelGroups, report.Summary.CostUSD)
		projectGroups := buildGroups(report.Sessions, "project")
		ins.TopProjects = RankGroups(projectGroups, report.Summary.CostUSD)
		// Mark inferred (inherited) models so they stay visibly identified.
		inferred := make(map[string]bool)
		for _, session := range report.Sessions {
			if session.ModelInherited {
				inferred[session.Model] = true
			}
		}
		for i := range ins.TopModels {
			if inferred[ins.TopModels[i].Key] {
				ins.TopModels[i].Inferred = true
			}
		}
	}
	// Forecast from fully-observed daily spend.
	if dailyCosts != nil {
		loc := now.Location()
		monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
		var monthToDate float64
		var earliestObserved time.Time
		for _, d := range dailyCosts {
			if !d.day.Before(monthStart) {
				// Every listed day is observed; missing days are absent.
				monthToDate += d.cost
				if earliestObserved.IsZero() || d.day.Before(earliestObserved) {
					earliestObserved = d.day
				}
			}
		}
		f := BuildForecast(dailyCosts, now, monthToDate, dataAge)
		// Where early-month coverage is missing, the measured month-to-date is
		// a lower bound: say so rather than passing missing days off as free.
		if !earliestObserved.IsZero() && earliestObserved.After(monthStart) && f.Status == "ok" {
			note := fmt.Sprintf("month-to-date is a lower bound: no recorded usage before %s", earliestObserved.Format("2006-01-02"))
			if f.QualityReason != "" {
				f.QualityReason += "; " + note
			} else {
				f.QualityReason = note
			}
			if f.Quality == "High" {
				f.Quality = "Moderate"
			}
		}
		ins.Forecast = &f
	}
	return ins
}

// CacheHitRate returns cached input tokens divided by total input tokens.
// It is zero when there is no input, which callers must distinguish from a
// measured zero hit rate.
func CacheHitRate(cachedInput, input int64) (rate float64, ok bool) {
	if input <= 0 {
		return 0, false
	}
	return float64(cachedInput) / float64(input), true
}

// CacheSavingsUSD estimates the money saved by cached input tokens for one
// price: cached input multiplied by the difference between the regular and
// cached input rates, divided by one million. A negative difference (cached
// rate above the regular rate) yields a negative saving, which callers must
// explain rather than present as a realized discount.
func CacheSavingsUSD(cachedInput int64, p Price) float64 {
	return float64(cachedInput) * (p.Input - p.CachedInput) / 1e6
}

// PercentPointChange returns the change between two rates in percentage
// points (not a relative percent), so 80% -> 70% is -10 points.
func PercentPointChange(from, to float64) float64 {
	return (to - from) * 100
}

// RankedGroup is one project or model ranked by estimated cost and tokens,
// with its actual share of the selected total.
type RankedGroup struct {
	Key       string  `json:"key"`
	CostUSD   float64 `json:"cost_usd"`
	Tokens    int64   `json:"tokens"`
	CostShare float64 `json:"cost_share"`         // fraction of the selected total cost
	Inferred  bool    `json:"inferred,omitempty"` // model was inherited, not recorded
}

// RankGroups ranks aggregated groups by estimated cost (descending), breaking
// ties by token volume then key, and attaches each group's share of the total.
func RankGroups(groups []Group, totalCost float64) []RankedGroup {
	out := make([]RankedGroup, 0, len(groups))
	for _, g := range groups {
		share := 0.0
		if totalCost > 0 {
			share = g.CostUSD / totalCost
		}
		out = append(out, RankedGroup{Key: g.Key, CostUSD: g.CostUSD, Tokens: g.Usage.TotalTokens, CostShare: share})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CostUSD != out[j].CostUSD {
			return out[i].CostUSD > out[j].CostUSD
		}
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// WindowComparison compares two equivalent windows under the same filters and
// price assumptions. Both windows are stated so the comparison is auditable.
type WindowComparison struct {
	Kind           string    `json:"kind,omitempty"` // "today", "week", or "month"
	CurrentLabel   string    `json:"current_label"`
	CurrentStart   time.Time `json:"current_start"`
	CurrentEnd     time.Time `json:"current_end"`
	CurrentCost    float64   `json:"current_cost_usd"`
	CurrentTokens  int64     `json:"current_tokens"`
	PreviousLabel  string    `json:"previous_label"`
	PreviousStart  time.Time `json:"previous_start"`
	PreviousEnd    time.Time `json:"previous_end"`
	PreviousCost   float64   `json:"previous_cost_usd"`
	PreviousTokens int64     `json:"previous_tokens"`
	// CurrentCacheHitRate and PreviousCacheHitRate are nil when the window has
	// no measured input, so a missing rate is distinct from a measured zero.
	CurrentCacheHitRate  *float64 `json:"current_cache_hit_rate,omitempty"`
	PreviousCacheHitRate *float64 `json:"previous_cache_hit_rate,omitempty"`
	// CostDeltaPct and TokenDeltaPct are nil when the previous window is zero
	// or coverage is incomplete, suppressing a misleading percentage.
	CostDeltaPct     *float64 `json:"cost_delta_pct,omitempty"`
	TokenDeltaPct    *float64 `json:"token_delta_pct,omitempty"`
	SuppressedReason string   `json:"suppressed_reason,omitempty"`
	Note             string   `json:"note,omitempty"` // e.g. prior-month length clamp
}

// Forecast is a projected-spend estimate with its method and coverage stated.
type Forecast struct {
	Status            string    `json:"status"` // "ok" or "unavailable"
	Reason            string    `json:"reason,omitempty"`
	Method            string    `json:"method,omitempty"`
	EligibleDays      int       `json:"eligible_days,omitempty"`
	WindowStart       time.Time `json:"window_start,omitempty"`
	WindowEnd         time.Time `json:"window_end,omitempty"`
	AvgDailyUSD       float64   `json:"avg_daily_usd,omitempty"`
	MonthToDateUSD    float64   `json:"month_to_date_usd,omitempty"`
	ProjectedMonthUSD float64   `json:"projected_month_usd,omitempty"`
	DataAge           string    `json:"data_age,omitempty"`
	// Quality is one of "High", "Moderate", "Low", or "Unavailable", with a
	// deterministic rule and a human reason so a misleading claim is withheld
	// even when an average exists.
	Quality       string `json:"quality,omitempty"`
	QualityReason string `json:"quality_reason,omitempty"`
	// Gaps is the number of unobserved local days inside the observation window.
	Gaps int `json:"gaps,omitempty"`
	// EstimatedTodayUSD is the measured spend so far today plus the projected
	// remainder of today at the average daily rate.
	EstimatedTodayUSD float64 `json:"estimated_today_usd,omitempty"`
	// Time-to-budget estimate against a configured monthly budget.
	BudgetUSD          float64 `json:"budget_usd,omitempty"`
	TimeToBudgetStatus string  `json:"time_to_budget_status,omitempty"` // "ok", "exceeded", "zero-pace", "no-budget"
	TimeToBudgetDays   float64 `json:"time_to_budget_days,omitempty"`
	TimeToBudgetNote   string  `json:"time_to_budget_note,omitempty"`
}

// HeavySession flags one session whose estimated cost dominates the selected
// total, with the threshold and reason stated so the claim is explainable.
type HeavySession struct {
	ID           string  `json:"id"`
	Title        string  `json:"title,omitempty"`
	Model        string  `json:"model,omitempty"`
	Project      string  `json:"project,omitempty"`
	CostUSD      float64 `json:"cost_usd"`
	Tokens       int64   `json:"tokens"`
	CostShare    float64 `json:"cost_share"`
	ThresholdUSD float64 `json:"threshold_usd"`
	Reason       string  `json:"reason"`
}

const (
	forecastMinDays = 3 // minimum fully-observed days required for a forecast
	forecastMaxDays = 7 // mean over at most this many recent days
	// forecastStaleAfter is the data age beyond which a forecast is withheld:
	// a stale recorder is not proof of zero usage, so projecting from old data
	// would overstate confidence.
	forecastStaleAfter = 48 * time.Hour
	// forecastGapLowThreshold is the number of unobserved days inside the
	// observation window at which quality drops to Low.
	forecastGapLowThreshold = 3
)

// dailySpend is one observed local day's recorded spend. Presence in the list
// means the day was observed (a snapshot or event covers it); missing days are
// simply absent. partial marks a partial first or last day that is ineligible
// for the full-day pace average (the zero value is a complete, eligible day).
type dailySpend struct {
	day     time.Time // local midnight of the day
	cost    float64
	partial bool // partial first/last day: excluded from the pace average
}

// localMidnightAt returns local midnight of the day containing t in loc.
func localMidnightAt(t time.Time, loc *time.Location) time.Time {
	local := t.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
}

// localDayLength returns the actual elapsed duration of the local day
// containing t, which is 23, 24, or 25 hours across daylight-saving
// transitions. Dividing by this (not a fixed 24h) keeps intra-day fractions
// honest on transition days.
func localDayLength(t time.Time, loc *time.Location) time.Duration {
	start := localMidnightAt(t, loc)
	return start.AddDate(0, 0, 1).Sub(start)
}

// countLocalDays returns the number of local midnights from start to end
// inclusive, stepping by calendar day so DST transitions are handled.
func countLocalDays(start, end time.Time, loc *time.Location) int {
	if end.Before(start) {
		return 0
	}
	count := 0
	for d := localMidnightAt(start, loc); !d.After(end); d = d.AddDate(0, 0, 1) {
		count++
		if count > 370 { // defensive bound
			break
		}
	}
	return count
}

// forecastQuality assigns a deterministic quality level and reason from the
// eligible day count, the gaps inside the window, and the data age.
func forecastQuality(eligibleDays, gaps int, dataAge time.Duration) (quality, reason string) {
	if eligibleDays < forecastMinDays {
		return "Unavailable", fmt.Sprintf("needs at least %d eligible days; only %d available", forecastMinDays, eligibleDays)
	}
	if dataAge > forecastStaleAfter {
		return "Unavailable", fmt.Sprintf("latest sample is %s old (beyond the %s freshness threshold); a stale recorder is not proof of zero usage", dataAge.Round(time.Second), forecastStaleAfter)
	}
	if gaps >= forecastGapLowThreshold {
		return "Low", fmt.Sprintf("%d unobserved day(s) inside the observation window", gaps)
	}
	if gaps > 0 {
		return "Moderate", fmt.Sprintf("%d unobserved day(s) inside the observation window", gaps)
	}
	if eligibleDays >= forecastMaxDays {
		return "High", fmt.Sprintf("%d fresh, complete days with no gaps", eligibleDays)
	}
	return "Moderate", fmt.Sprintf("%d complete days (High needs %d)", eligibleDays, forecastMaxDays)
}

// BuildForecast projects calendar-month spend from recorded daily deltas. The
// method is the mean of up to forecastMaxDays recent, eligible (complete,
// observed) local days with at least forecastMinDays eligible days; observed
// idle days count as $0 and unobserved days are excluded. Expected spend for
// the remaining fraction of today plus later days is added to measured
// month-to-date spend, with the intra-day fraction divided by the actual local
// day length (23/24/25 hours across DST). When coverage is inadequate or the
// data is stale the forecast is "unavailable" with a reason rather than a
// fabricated number.
func BuildForecast(days []dailySpend, now time.Time, monthToDate float64, dataAge time.Duration) Forecast {
	// Use now's own location as the local zone for day boundaries so callers
	// that pass an already-zoned clock (and tests) get consistent local days.
	loc := now.Location()
	todayMidnight := localMidnightAt(now, loc)
	// Keep only complete, observed, completed days: before today and not a
	// partial first/last day. Observed idle days (cost $0) count in the mean.
	var eligible []dailySpend
	for _, d := range days {
		if !d.partial && d.day.Before(todayMidnight) {
			eligible = append(eligible, d)
		}
	}
	// Use the most recent forecastMaxDays eligible days.
	if len(eligible) > forecastMaxDays {
		eligible = eligible[len(eligible)-forecastMaxDays:]
	}
	if len(eligible) < forecastMinDays {
		quality, reason := forecastQuality(len(eligible), 0, dataAge)
		return Forecast{
			Status:        "unavailable",
			Reason:        fmt.Sprintf("forecast needs at least %d fully-observed days; only %d available — keep recording to build coverage", forecastMinDays, len(eligible)),
			Quality:       quality,
			QualityReason: reason,
			EligibleDays:  len(eligible),
		}
	}
	var sum float64
	for _, d := range eligible {
		sum += d.cost
	}
	avg := sum / float64(len(eligible))
	windowStart := eligible[0].day
	windowEnd := eligible[len(eligible)-1].day
	// Gaps are unobserved local days inside the observation window.
	spanDays := countLocalDays(windowStart, windowEnd, loc)
	gaps := spanDays - len(eligible)
	if gaps < 0 {
		gaps = 0
	}
	quality, qualityReason := forecastQuality(len(eligible), gaps, dataAge)
	if quality == "Unavailable" {
		return Forecast{
			Status:        "unavailable",
			Reason:        qualityReason,
			Quality:       quality,
			QualityReason: qualityReason,
			EligibleDays:  len(eligible),
			WindowStart:   windowStart,
			WindowEnd:     windowEnd,
			Gaps:          gaps,
		}
	}

	// Days remaining in the month after today, plus the unobserved fraction of
	// today, at the average daily rate. The intra-day fraction uses the actual
	// local day length so 23- and 25-hour DST days are handled correctly.
	daysInMonth := time.Date(now.Year(), now.Month()+1, 0, 0, 0, 0, 0, loc).Day()
	dayOfMonth := now.Day()
	remainingWholeDays := daysInMonth - dayOfMonth
	dayLength := localDayLength(now, loc).Hours()
	if dayLength <= 0 {
		dayLength = 24
	}
	elapsedToday := now.Sub(todayMidnight).Hours() / dayLength
	if elapsedToday < 0 {
		elapsedToday = 0
	}
	if elapsedToday > 1 {
		elapsedToday = 1
	}
	remainingTodayFraction := 1 - elapsedToday
	projected := monthToDate + avg*(float64(remainingWholeDays)+remainingTodayFraction)

	age := ""
	if dataAge >= 0 {
		age = dataAge.Round(time.Second).String()
	}
	return Forecast{
		Status:            "ok",
		Method:            fmt.Sprintf("mean of %d fully-observed local day(s)", len(eligible)),
		EligibleDays:      len(eligible),
		WindowStart:       windowStart,
		WindowEnd:         windowEnd,
		AvgDailyUSD:       avg,
		MonthToDateUSD:    monthToDate,
		ProjectedMonthUSD: projected,
		DataAge:           age,
		Quality:           quality,
		QualityReason:     qualityReason,
		Gaps:              gaps,
	}
}

// dailyCostBuckets builds per-local-day cost and coverage from the recorded
// timeline, oldest first, for the forecast. Costs follow the interval-ending
// convention (an event is attributed to the local day its interval ends on), so
// the numbers match the day-grouped trend. Every observed day is returned with
// its coverage state: an observed idle day (markers, no usage) contributes $0
// and counts in the denominator, a missing day is absent (unknown), and a
// partial first or last day is marked ineligible for the full-day average.
func dailyCostBuckets(snapshots []historySnapshot, prices PriceTable, now time.Time) []dailySpend {
	if len(snapshots) < 2 {
		return nil
	}
	events, _ := makeHistoryEvents(snapshots)
	return dailyCostBucketsFromEvents(snapshots, events, prices, now)
}

// dailyCostBucketsFromEvents builds per-day cost and coverage from pre-filtered
// events, so a project/model/session filter isolates the forecast to the same
// population as the report. Coverage (observed days, first/last sample) still
// comes from the full snapshot timeline, because the recorder's activity — not
// the filter — determines whether a day was observed.
func dailyCostBucketsFromEvents(snapshots []historySnapshot, events []historyEvent, prices PriceTable, now time.Time) []dailySpend {
	if len(snapshots) < 2 {
		return nil
	}
	loc := now.Location()

	// Cost per local day from the filtered events, and the set of observed days.
	costByDay := make(map[string]float64)
	observed := make(map[string]bool)
	for _, ev := range events {
		key := ev.end.In(loc).Format("2006-01-02")
		costByDay[key] += costFor(ev.session.Usage, prices.priceFor(ev.session.Model))
		observed[key] = true
	}
	// Snapshot days are observed too, which captures idle marker days that
	// produce no usage event but prove the recorder was active.
	var minAt, maxAt time.Time
	for i, snap := range snapshots {
		observed[snap.RecordedAt.In(loc).Format("2006-01-02")] = true
		if i == 0 || snap.RecordedAt.Before(minAt) {
			minAt = snap.RecordedAt
		}
		if i == 0 || snap.RecordedAt.After(maxAt) {
			maxAt = snap.RecordedAt
		}
	}

	todayMidnight := localMidnightAt(now, loc)
	days := make([]dailySpend, 0, len(observed))
	for key := range observed {
		day, err := time.ParseInLocation("2006-01-02", key, loc)
		if err != nil {
			continue
		}
		d := dailySpend{day: day, cost: costByDay[key]}
		dayEnd := day.AddDate(0, 0, 1)
		// A day is partial (ineligible for the full-day average) when it is
		// today (still in progress), when no baseline exists at or before its
		// start (the partial first day), or when observation does not extend to
		// or past its end (the partial last day).
		switch {
		case !day.Before(todayMidnight):
			d.partial = true // today or a future day
		case minAt.After(day):
			d.partial = true // no baseline before this day started
		case maxAt.Before(dayEnd):
			d.partial = true // observation stops before this day ended
		}
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].day.Before(days[j].day) })
	return days
}

// CheaperModelSim is a what-if simulation of running the same token volumes on
// a cheaper known model. It never switches models or edits settings; it only
// estimates the difference and states its assumptions.
type CheaperModelSim struct {
	FromModel        string  `json:"from_model"`
	ToModel          string  `json:"to_model"`
	CurrentCostUSD   float64 `json:"current_cost_usd"`
	SimulatedCostUSD float64 `json:"simulated_cost_usd"`
	DifferenceUSD    float64 `json:"difference_usd"` // positive means the alternative is cheaper
	RateSource       string  `json:"rate_source"`
	Assumptions      string  `json:"assumptions"`
}

// SimulateCheaperModel estimates the cost of the same input, cached-input and
// output volumes on an alternative model, using known prices. It returns false
// when either model lacks a known price, so speculative discounts are never
// presented as realized savings.
func SimulateCheaperModel(fromModel, toModel string, usage Usage, prices PriceTable, source string) (CheaperModelSim, bool) {
	fromPrice, fromOK := prices.Models[fromModel]
	toPrice, toOK := prices.Models[toModel]
	if !fromOK || !toOK || fromModel == toModel {
		return CheaperModelSim{}, false
	}
	current := costFor(usage, fromPrice)
	simulated := costFor(usage, toPrice)
	return CheaperModelSim{
		FromModel:        fromModel,
		ToModel:          toModel,
		CurrentCostUSD:   current,
		SimulatedCostUSD: simulated,
		DifferenceUSD:    current - simulated,
		RateSource:       source,
		Assumptions:      "same input, cached-input and output volumes; quality, capability, availability, token counts and cache behavior may differ; estimate only, no settings changed",
	}, true
}
