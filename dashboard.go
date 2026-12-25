package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// budgetBanner is a server-rendered status message for the configured CLI
// budget. HTTP has no equivalent of the CLI's budget exit code, so the dashboard
// reports the state instead of terminating the server. A native <meter> gives
// an accessible visual fill (capped at the limit) alongside the exact text, so
// an overage is never conveyed by color or fill alone.
type budgetBanner struct {
	Class      string
	Role       string
	Title      string
	Message    string
	ShowMeter  bool
	MeterValue string // observed spend, formatted for the meter value attribute
	MeterMax   string // configured limit, formatted for the meter max attribute
	MeterText  string // exact text alternative inside the meter
}

func makeBudgetBanner(report Report, opts cliOptions) *budgetBanner {
	if opts.budget <= 0 {
		return nil
	}
	// meter builds a banner with a native meter whose fill is capped at the
	// limit; the exact text alternative always states spend, limit and overage.
	meter := func(class, role, title, message string, spent, limit float64) *budgetBanner {
		return &budgetBanner{
			Class:      class,
			Role:       role,
			Title:      title,
			Message:    message,
			ShowMeter:  true,
			MeterValue: fmt.Sprintf("%.2f", spent),
			MeterMax:   fmt.Sprintf("%.2f", limit),
			MeterText:  fmt.Sprintf("$%.2f of $%.2f", spent, limit),
		}
	}
	// The dashboard renders the one shared budget result computed for the
	// report, so the banner, meter, summary cards and CLI can never disagree.
	// An unavailable budget shows its reason instead of a success or over banner.
	b := report.Budget
	if b == nil {
		return &budgetBanner{
			Class:   "budget-unknown",
			Role:    "status",
			Title:   "Budget status unavailable",
			Message: "Budget requires --cost; no cost estimate is enabled for this view.",
		}
	}
	// Scope line: name the budget window so a calendar budget is never mistaken
	// for the visible chart period.
	scope := b.Scope
	if b.Period != "" && b.Period != "report" {
		scope = budgetPeriodLabel(b.Period) + ": " + scope
	}
	if b.ResetAt != nil && b.Period != "" && b.Period != "report" {
		scope += "; resets " + b.ResetAt.Local().Format("2006-01-02 15:04 MST")
	}
	note := b.Note
	if note != "" {
		note = " " + note
	}
	switch b.Status {
	case "over":
		return meter("budget-over", "alert", "Over budget",
			fmt.Sprintf("%s: observed spend $%.2f exceeds the $%.2f budget by $%.2f.%s", scope, b.Spent, b.Budget, b.Spent-b.Budget, note),
			b.Spent, b.Budget)
	case "ok":
		return meter("budget-ok", "status", "Within budget",
			fmt.Sprintf("%s: observed spend $%.2f of the $%.2f budget; $%.2f remaining.%s", scope, b.Spent, b.Budget, b.Remaining, note),
			b.Spent, b.Budget)
	default:
		return &budgetBanner{
			Class:   "budget-unknown",
			Role:    "status",
			Title:   "Budget status unavailable",
			Message: b.Reason,
		}
	}
}

// budgetPeriodLabel returns a short human label for a fixed calendar budget
// period, used to distinguish it from the visible report window.
func budgetPeriodLabel(period string) string {
	switch period {
	case "day":
		return "Daily budget"
	case "week":
		return "Weekly budget"
	case "month":
		return "Monthly budget"
	default:
		return "Budget"
	}
}

// recorderBanner describes the history input. A known in-process recorder
// reports its cadence, last sample, next sample and errors; an external file
// whose writer liveness is unknown is labeled honestly as external.
type recorderBanner struct {
	Class  string
	Title  string
	Detail string
}

func makeRecorderBanner(ws *webServer, info HistoryInfo) *recorderBanner {
	opts := ws.opts
	if !opts.history {
		return &recorderBanner{
			Class:  "recorder-off",
			Title:  "History disabled",
			Detail: "Showing live cumulative data. Start the dashboard with --history to read recorded snapshots.",
		}
	}
	path := info.Path
	if path == "" {
		path = opts.historyPath
	}

	// A recorder owned by this web process reports its real cadence and
	// freshness instead of guessing about an external writer.
	if ws.recorder != nil {
		st := ws.recorder.status()
		if st.LastError != "" {
			return &recorderBanner{
				Class:  "recorder-error",
				Title:  "Recorder: managed · error",
				Detail: fmt.Sprintf("Last sample failed: %s. The recorder retries on the next tick (%s); fix the cause and it recovers without a restart. File: %s", st.LastError, st.Interval, path),
			}
		}
		if st.SampleCount == 0 {
			return &recorderBanner{
				Class:  "recorder-waiting",
				Title:  "Recorder: managed · first sample pending",
				Detail: fmt.Sprintf("Sampling every %s; the initial baseline is being written. File: %s", st.Interval, path),
			}
		}
		detail := fmt.Sprintf("Sampling every %s; %d sample(s); last sample %s", st.Interval, st.SampleCount, st.LastSample)
		if st.NextSample != "" {
			detail += "; next sample " + st.NextSample
		}
		detail += ". Browser requests never write history. File: " + path
		return &recorderBanner{
			Class:  "recorder-ready",
			Title:  "Recorder: managed · recording",
			Detail: detail,
		}
	}

	// External writer: liveness is unknown, so label it honestly and base any
	// staleness judgment on the recorded cadence only when it is known.
	if info.Snapshots == 0 {
		return &recorderBanner{
			Class:  "recorder-waiting",
			Title:  "Recorder: external · no snapshots",
			Detail: fmt.Sprintf("Run vibe-usage --history, --history --watch, or --serve --record to create the first baseline. Dashboard requests never write history. File: %s", path),
		}
	}
	last := "unknown"
	if info.LatestAt != nil {
		last = historyTime(info.LatestAt)
	}
	if info.Snapshots == 1 {
		return &recorderBanner{
			Class:  "recorder-waiting",
			Title:  "Recorder: external · baseline only",
			Detail: fmt.Sprintf("1 snapshot; last snapshot %s. Record another snapshot for delta views. Dashboard requests never write history. File: %s", last, path),
		}
	}
	return &recorderBanner{
		Class:  "recorder-ready",
		Title:  "Recorder: external · history available",
		Detail: fmt.Sprintf("%d snapshots; last snapshot %s. Recording is managed by CLI/watch/cron or a separate --serve --record process; this dashboard is read-only and the external writer's liveness is unknown. File: %s", info.Snapshots, last, path),
	}
}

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
