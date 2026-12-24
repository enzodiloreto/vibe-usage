package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// historyDetailRow is one recorded day/model/project bucket on a historical
// session detail page.
type historyDetailRow struct {
	Day     string
	End     string
	Model   string
	Project string
	Input   string
	Output  string
	Total   string
	Cached  string
	Cost    string
}

// buildHistoricalSessionData turns a day-grouped historical report into the
// existing session-detail view model. The report has already been restricted
// to the path session and the dashboard's other filters.
func buildHistoricalSessionData(report Report, fallback Session, r *http.Request, theme string, prices PriceTable) sessionData {
	id := report.Scope.Session
	if len(report.Sessions) > 0 {
		// A unique prefix is resolved by the report to its full session ID.
		id = report.Sessions[0].ID
	} else if fallback.ID != "" {
		id = fallback.ID
	}
	rows := make([]Session, 0, len(report.Sessions))
	var latest *Session
	for _, session := range report.Sessions {
		if id != "" && session.ID != id {
			continue
		}
		rows = append(rows, session)
		if latest == nil || session.LastActive != nil && (latest.LastActive == nil || session.LastActive.After(*latest.LastActive)) {
			candidate := session
			latest = &candidate
		}
	}

	total := Usage{}
	totalCost := 0.0
	for _, session := range rows {
		total = addHistoryUsage(total, session.Usage)
		totalCost += session.CostUSD
	}
	summary := fallback
	if latest != nil {
		summary = *latest
	}
	if summary.ID == "" {
		summary.ID = id
	}
	summary.Usage = total
	summary.CostUSD = totalCost
	summary.Context = nil
	summary.ContextBreakdown = nil

	data := buildSessionData(summary, nil, report.CostEnabled, totalCost, report.PriceSource, prices, r, theme)
	data.Historical = true
	data.HistorySummary = historySummary(report.History)
	data.HistoryScope = strings.Join(buildScopeParts(report), ", ")
	data.Notices = report.Notices
	data.Warnings = report.Warnings
	data.Children = nil
	data.BreakdownRows = nil
	data.Title += " · recorded"
	for i := range data.Cards {
		switch data.Cards[i].Label {
		case "Total tokens":
			data.Cards[i].Label = "Recorded total tokens"
		case "Input tokens":
			data.Cards[i].Label = "Recorded input tokens"
		case "Output tokens":
			data.Cards[i].Label = "Recorded output tokens"
		case "Cached input":
			data.Cards[i].Label = "Recorded cached input"
		case "Estimated cost":
			data.Cards[i].Label = "Recorded estimated cost"
		}
	}
	for i := range data.Details {
		if data.Details[i].Field == "Last active" {
			data.Details[i].Field = "Last recorded interval end"
		}
	}
	data.Details = append(data.Details, detailRow{Field: "View", Value: "Recorded history"})

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].HistoryDay != rows[j].HistoryDay {
			return rows[i].HistoryDay < rows[j].HistoryDay
		}
		if rows[i].LastActive != nil && rows[j].LastActive != nil && !rows[i].LastActive.Equal(*rows[j].LastActive) {
			return rows[i].LastActive.Before(*rows[j].LastActive)
		}
		if rows[i].Model != rows[j].Model {
			return rows[i].Model < rows[j].Model
		}
		return rows[i].WorkingDirectory < rows[j].WorkingDirectory
	})
	data.HistoryRows = make([]historyDetailRow, 0, len(rows))
	for _, session := range rows {
		day := session.HistoryDay
		if day == "" && session.LastActive != nil {
			day = session.LastActive.Local().Format("2006-01-02")
		}
		if day == "" {
			day = "-"
		}
		row := historyDetailRow{
			Day:     day,
			End:     formatTime(session.LastActive),
			Model:   displayModel(session),
			Project: orDash(session.WorkingDirectory),
			Input:   formatInt(session.Usage.InputTokens),
			Output:  formatInt(session.Usage.OutputTokens),
			Total:   formatInt(session.Usage.TotalTokens),
			Cached:  formatInt(session.Usage.CachedInputTokens),
		}
		if report.CostEnabled {
			row.Cost = fmt.Sprintf("$%.2f", session.CostUSD)
		}
		data.HistoryRows = append(data.HistoryRows, row)
	}
	return data
}

// withHistoryFallback marks a live detail page produced because history has
// only a baseline, while preserving the report's explanatory notices.
func withHistoryFallback(data sessionData, report Report) sessionData {
	data.HistoryFallback = true
	data.HistorySummary = historySummary(report.History)
	data.HistoryScope = strings.Join(buildScopeParts(report), ", ")
	data.Notices = report.Notices
	data.Warnings = report.Warnings
	return data
}
