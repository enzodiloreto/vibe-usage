package main

import (
	"testing"
	"time"
)

func TestHeatmapCellStates(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day := func(cost float64, tokens int64, partial bool) heatmapDay {
		return heatmapDay{day: now.AddDate(0, 0, -2), cost: cost, tokens: tokens, observed: true, partial: partial}
	}
	// Unpriced: cost metric without pricing.
	if state, _, _ := heatmapCellState(day(5, 1000, false), "cost", false, 10); state != "unpriced" {
		t.Errorf("cost metric without pricing = %q, want unpriced", state)
	}
	// Partial day.
	if state, _, _ := heatmapCellState(day(5, 1000, true), "cost", true, 10); state != "partial" {
		t.Errorf("partial day = %q, want partial", state)
	}
	// Observed zero.
	if state, _, _ := heatmapCellState(day(0, 0, false), "cost", true, 10); state != "zero" {
		t.Errorf("zero day = %q, want zero", state)
	}
	// Quartile levels.
	for _, tc := range []struct {
		value float64
		level int
	}{{10, 4}, {8, 4}, {6, 3}, {4, 2}, {1, 1}} {
		_, level, _ := heatmapCellState(day(tc.value, 0, false), "cost", true, 10)
		if level != tc.level {
			t.Errorf("value %v/max 10 level = %d, want %d", tc.value, level, tc.level)
		}
	}
	// Tokens metric ignores pricing.
	if state, _, _ := heatmapCellState(day(0, 5000, false), "tokens", false, 10000); state != "level" {
		t.Errorf("tokens metric without pricing = %q, want level", state)
	}
}

func TestHeatmapLeapDay(t *testing.T) {
	// 2024 is a leap year; February has 29 days.
	now := time.Date(2024, 3, 5, 12, 0, 0, 0, time.UTC)
	feb29 := time.Date(2024, 2, 29, 12, 0, 0, 0, time.UTC)
	days := []heatmapDay{
		{day: localMidnightAt(feb29, time.UTC), cost: 5, tokens: 1000, observed: true},
	}
	data := buildHeatmap(days, now, "cost", true, 8, func(time.Time) string { return "/" })
	found := false
	for _, m := range data.Months {
		if m.Label != "February 2024" {
			continue
		}
		for _, week := range m.Weeks {
			for _, cell := range week {
				if cell.Date == "2024-02-29" {
					found = true
					if cell.Day != 29 {
						t.Errorf("leap day cell Day = %d, want 29", cell.Day)
					}
				}
			}
		}
	}
	if !found {
		t.Error("leap day 2024-02-29 missing from the February 2024 grid")
	}
}

func TestHeatmapWeekBoundaryMondayFirst(t *testing.T) {
	// 2026-12-01 is a Tuesday. A Monday-first grid starts with one blank (Mon).
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	dec1 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	days := []heatmapDay{{day: localMidnightAt(dec1, time.UTC), cost: 1, tokens: 100, observed: true}}
	data := buildHeatmap(days, now, "cost", true, 4, func(time.Time) string { return "/" })
	for _, m := range data.Months {
		if m.Label != "December 2026" || len(m.Weeks) == 0 {
			continue
		}
		first := m.Weeks[0]
		// Tuesday 2026-12-01: Monday cell is blank, Tuesday holds the 1st.
		if first[0].State != "blank" {
			t.Errorf("first cell (Monday) = %q, want blank before a Tuesday month start", first[0].State)
		}
		if first[1].Day != 1 {
			t.Errorf("second cell (Tuesday) Day = %d, want 1", first[1].Day)
		}
		return
	}
	t.Error("December 2026 grid not found")
}

func TestHeatmapSparseAndAllZero(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// Sparse: only two observed days in the range; the rest are unknown.
	d1 := localMidnightAt(now.AddDate(0, 0, -5), time.UTC)
	d2 := localMidnightAt(now.AddDate(0, 0, -1), time.UTC)
	days := []heatmapDay{
		{day: d1, cost: 0, tokens: 0, observed: true},
		{day: d2, cost: 0, tokens: 0, observed: true},
	}
	data := buildHeatmap(days, now, "cost", true, 2, func(time.Time) string { return "/" })
	var unknown, zero int
	for _, cell := range data.Table {
		switch cell.State {
		case "unknown":
			unknown++
		case "zero":
			zero++
		}
	}
	if zero != 2 {
		t.Errorf("zero cells = %d, want 2 (the two observed idle days)", zero)
	}
	if unknown == 0 {
		t.Error("sparse range should have unknown (unobserved) cells")
	}
}

func TestHeatmapDSTDayPresent(t *testing.T) {
	loc := brussels(t)
	// The spring-forward day 2026-03-29 (23h) must appear exactly once.
	now := time.Date(2026, 4, 5, 12, 0, 0, 0, loc)
	dst := time.Date(2026, 3, 29, 12, 0, 0, 0, loc)
	days := []heatmapDay{{day: localMidnightAt(dst, loc), cost: 3, tokens: 500, observed: true}}
	data := buildHeatmap(days, now, "cost", true, 8, func(time.Time) string { return "/" })
	count := 0
	for _, cell := range data.Table {
		if cell.Date == "2026-03-29" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("DST day 2026-03-29 appears %d times, want exactly 1", count)
	}
}

func TestHeatmapEmpty(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	data := buildHeatmap(nil, now, "cost", true, 4, func(time.Time) string { return "/" })
	if data.Note == "" {
		t.Error("empty heatmap should carry a note")
	}
	if len(data.Months) != 0 {
		t.Errorf("empty heatmap should have no months, got %d", len(data.Months))
	}
}

func TestHeatmapDrillDownURL(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day := localMidnightAt(now.AddDate(0, 0, -2), time.UTC)
	days := []heatmapDay{{day: day, cost: 5, tokens: 1000, observed: true}}
	var gotURL string
	data := buildHeatmap(days, now, "cost", true, 4, func(d time.Time) string {
		gotURL = "/day?since=" + d.Format("2006-01-02")
		return gotURL
	})
	if gotURL == "" {
		t.Error("dayURL callback was not invoked for a measured day")
	}
	// The measured day cell carries the drill-down URL.
	found := false
	for _, cell := range data.Table {
		if cell.Date == day.Format("2006-01-02") && cell.URL != "" {
			found = true
		}
	}
	if !found {
		t.Error("measured day cell should carry a drill-down URL")
	}
}
