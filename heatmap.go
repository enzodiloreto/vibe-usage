package main

import (
	"fmt"
	"sort"
	"time"
)

// heatmap.go builds a server-rendered daily spending calendar heatmap (C3).
// The computation is pure and testable: per-day cost/token totals with
// coverage state, a discrete cell classification (unknown, partial, observed
// zero, unpriced, or a quartile level), and month grids aligned by weekday.
// Rendering lives in the template; no JavaScript is involved.

// heatmapDay is one local day's totals and coverage for the heatmap.
type heatmapDay struct {
	day      time.Time // local midnight
	cost     float64
	tokens   int64
	observed bool
	partial  bool
}

// heatmapCell is one rendered calendar cell.
type heatmapCell struct {
	Date  string // "2006-01-02", empty for a leading blank
	Day   int    // day of month, 0 for a blank
	Value string // formatted value or state label
	State string // "blank", "unknown", "partial", "zero", "unpriced", "level"
	Level int    // 0-4 discrete intensity for the CSS scale
	URL   string // drill-down link (empty for blank/unknown)
	Title string // accessible tooltip text
}

// heatmapMonth is one calendar month grid, weeks of 7 cells (Monday-first).
type heatmapMonth struct {
	Label         string // "December 2026"
	Weeks         [][]heatmapCell
	WeekdayLabels []string
}

// heatmapData is the full view model for the heatmap page.
type heatmapData struct {
	Title  string
	Metric string // "cost" or "tokens"
	Months []heatmapMonth
	Table  []heatmapCell // flat accessible rows (non-blank cells)
	Legend []string
	Note   string
	// Filter-preserving links.
	MetricURL func(string) string
	BaseQuery string
}

// buildHeatmapDays computes per-day cost and token totals with coverage from
// the recorded timeline. Costs follow the interval-ending convention; coverage
// (observed/partial) comes from the snapshot timeline so idle marker days are
// observed and missing days are absent.
func buildHeatmapDays(snapshots []historySnapshot, events []historyEvent, prices PriceTable, now time.Time, costEnabled bool) []heatmapDay {
	if len(snapshots) == 0 {
		return nil
	}
	loc := now.Location()
	costByDay := make(map[string]float64)
	tokensByDay := make(map[string]int64)
	observed := make(map[string]bool)
	for _, ev := range events {
		key := ev.end.In(loc).Format("2006-01-02")
		if costEnabled {
			costByDay[key] += costFor(ev.session.Usage, prices.priceFor(ev.session.Model))
		}
		tokensByDay[key] += ev.session.Usage.TotalTokens
		observed[key] = true
	}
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
	var days []heatmapDay
	for key := range observed {
		day, err := time.ParseInLocation("2006-01-02", key, loc)
		if err != nil {
			continue
		}
		d := heatmapDay{day: day, cost: costByDay[key], tokens: tokensByDay[key], observed: true}
		dayEnd := day.AddDate(0, 0, 1)
		switch {
		case !day.Before(todayMidnight):
			d.partial = true // today or future
		case minAt.After(day):
			d.partial = true // no baseline before this day
		case maxAt.Before(dayEnd):
			d.partial = true // observation stops before this day ended
		}
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].day.Before(days[j].day) })
	return days
}

// heatmapCellState classifies one day into a discrete state and intensity
// level. Separate states distinguish unknown (unobserved), partial, observed
// zero, and unpriced from measured values, so missing data is never shown as
// free. Levels 1-4 are quartiles of the maximum observed value.
func heatmapCellState(d heatmapDay, metric string, costEnabled bool, max float64) (state string, level int, value float64) {
	if metric == "cost" && !costEnabled {
		return "unpriced", 0, 0
	}
	if metric == "cost" {
		value = d.cost
	} else {
		value = float64(d.tokens)
	}
	if d.partial {
		return "partial", 0, value
	}
	if value <= 0 {
		return "zero", 0, 0
	}
	// Quartile intensity relative to the maximum observed day.
	if max <= 0 {
		return "level", 1, value
	}
	ratio := value / max
	switch {
	case ratio > 0.75:
		return "level", 4, value
	case ratio > 0.5:
		return "level", 3, value
	case ratio > 0.25:
		return "level", 2, value
	default:
		return "level", 1, value
	}
}

// buildHeatmap assembles the calendar view model for a bounded date range.
// The range is the recorded span capped to the most recent maxWeeks weeks, so
// painting the calendar never requires the entire archive. metric is "cost" or
// "tokens"; costEnabled gates the cost metric. dayURL builds a drill-down link
// for a local day (both bounds), preserving other filters.
func buildHeatmap(days []heatmapDay, now time.Time, metric string, costEnabled bool, maxWeeks int, dayURL func(day time.Time) string) heatmapData {
	loc := now.Location()
	data := heatmapData{Metric: metric, Title: "Daily spending heatmap"}
	if metric != "tokens" {
		metric = "cost"
		data.Metric = "cost"
	}
	if len(days) == 0 {
		data.Note = "No recorded days to display yet."
		return data
	}

	// Bound the range to the most recent maxWeeks weeks ending today.
	end := localMidnightAt(now, loc)
	start := end.AddDate(0, 0, -7*maxWeeks+1)
	if days[0].day.After(start) {
		start = days[0].day
	}
	// Index days by date key.
	byKey := make(map[string]heatmapDay, len(days))
	var max float64
	for _, d := range days {
		byKey[d.day.Format("2006-01-02")] = d
		v := d.cost
		if metric == "tokens" {
			v = float64(d.tokens)
		}
		if !d.partial && v > max {
			max = v
		}
	}

	// Build month grids from the start month to the end month.
	monthStart := time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, loc)
	for m := monthStart; !m.After(end); m = m.AddDate(0, 1, 0) {
		month := heatmapMonth{
			Label:         m.Format("January 2006"),
			WeekdayLabels: []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"},
		}
		daysInMonth := time.Date(m.Year(), m.Month()+1, 0, 0, 0, 0, 0, loc).Day()
		// Leading blanks: Monday-first weekday offset.
		firstWeekday := (int(m.Weekday()) + 6) % 7 // Monday=0..Sunday=6
		var week []heatmapCell
		for i := 0; i < firstWeekday; i++ {
			week = append(week, heatmapCell{State: "blank"})
		}
		for dayNum := 1; dayNum <= daysInMonth; dayNum++ {
			day := time.Date(m.Year(), m.Month(), dayNum, 0, 0, 0, 0, loc)
			key := day.Format("2006-01-02")
			cell := heatmapCell{Date: key, Day: dayNum}
			if day.Before(start) || day.After(end) {
				cell.State = "blank"
			} else if d, ok := byKey[key]; !ok {
				cell.State = "unknown"
				cell.Value = "no data"
				cell.Title = key + ": no recorded data"
			} else {
				state, level, value := heatmapCellState(d, metric, costEnabled, max)
				cell.State = state
				cell.Level = level
				switch state {
				case "partial":
					cell.Value = "partial"
					cell.Title = key + ": partial day"
				case "zero":
					cell.Value = "0"
					cell.Title = key + ": observed, no usage"
					cell.URL = dayURL(day)
				case "unpriced":
					cell.Value = "n/a"
					cell.Title = key + ": price unavailable"
				default: // level
					if metric == "cost" {
						cell.Value = fmt.Sprintf("$%.2f", value)
					} else {
						cell.Value = formatCompact(int64(value))
					}
					cell.Title = key + ": " + cell.Value
					cell.URL = dayURL(day)
				}
			}
			if cell.State != "blank" {
				data.Table = append(data.Table, cell)
			}
			week = append(week, cell)
			if len(week) == 7 {
				month.Weeks = append(month.Weeks, week)
				week = nil
			}
		}
		if len(week) > 0 {
			for len(week) < 7 {
				week = append(week, heatmapCell{State: "blank"})
			}
			month.Weeks = append(month.Weeks, week)
		}
		data.Months = append(data.Months, month)
	}

	data.Legend = []string{"no data", "partial", "0", "low", "high"}
	if metric == "cost" && !costEnabled {
		data.Note = "Cost metric selected but pricing is disabled; showing price-unavailable cells."
	}
	return data
}
