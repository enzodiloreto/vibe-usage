package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// historyReportRequested reports whether a report should use recorded deltas
// rather than the current cumulative counters. Plain --history reports stay a
// live view; period, grouping, delta, and budget reports use the timeline.
func historyReportRequested(opts ReportOptions, delta bool) bool {
	return delta || opts.HistoryRequired || !opts.Since.IsZero() || opts.GroupBy != ""
}

func historyTime(t *time.Time) string {
	if t == nil {
		return "unknown"
	}
	return t.Local().Format("2006-01-02 15:04:05 MST")
}

func historySummary(info *HistoryInfo) string {
	if info == nil {
		return ""
	}
	parts := []string{fmt.Sprintf("%d snapshot(s)", info.Snapshots)}
	if info.StartedAt != nil {
		parts = append(parts, "since "+historyTime(info.StartedAt))
	}
	if info.MigratedFromDelta {
		parts = append(parts, "migrated from delta state")
	}
	if info.RecordedDeltas {
		parts = append(parts, "recorded deltas")
	}
	if info.BaselineOnly {
		parts = append(parts, "baseline only")
	}
	if info.EarlierUsageUnavailable {
		parts = append(parts, "earlier usage unavailable")
	}
	return strings.Join(parts, ", ")
}

func historyBaselineNotice(info HistoryInfo) string {
	if info.StartedAt == nil {
		return "history has no usable baseline; showing current cumulative counters until a snapshot can be recorded; earlier usage is unavailable"
	}
	if info.MigratedFromDelta {
		return fmt.Sprintf("history has only the migrated delta baseline at %s; showing current cumulative counters until another snapshot is recorded; earlier usage is unavailable", historyTime(info.StartedAt))
	}
	return fmt.Sprintf("history has only a baseline at %s; showing current cumulative counters until another snapshot is recorded; earlier usage is unavailable", historyTime(info.StartedAt))
}

func historyCoverageNotice(info HistoryInfo) string {
	if info.StartedAt == nil {
		return "history has no usable snapshots; earlier usage is unavailable"
	}
	if info.MigratedFromDelta {
		return fmt.Sprintf("history uses recorded deltas from %s; usage before the migrated delta baseline is unavailable", historyTime(info.StartedAt))
	}
	return fmt.Sprintf("history uses recorded deltas from %s; usage before the first snapshot is unavailable", historyTime(info.StartedAt))
}

// buildReportWithHistory is the common CLI/web entry point. A baseline-only
// history cannot answer a period question, so it falls back to the legacy
// current-counter report with an explicit notice instead of silently
// presenting lifetime totals as recorded period usage.
func buildReportWithHistory(
	vibeHome string,
	sessions []Session,
	snapshots []historySnapshot,
	historyEnabled bool,
	delta bool,
	info HistoryInfo,
	warnings []string,
	opts ReportOptions,
	now time.Time,
) (Report, error) {
	requested := historyEnabled && historyReportRequested(opts, delta)
	var report Report
	var periodRequested, fellBack bool
	if requested && len(snapshots) >= 2 {
		built, err := buildHistoryReport(vibeHome, sessions, snapshots, delta, info, warnings, opts, now)
		if err != nil {
			return Report{}, err
		}
		report = built
		periodRequested = true
	} else {
		built, err := buildReport(vibeHome, sessions, warnings, opts, now)
		if err != nil {
			return Report{}, err
		}
		report = built
		if historyEnabled {
			info.BaselineOnly = len(snapshots) == 1
			if requested {
				info.EarlierUsageUnavailable = true
				report.Notices = append(report.Notices, historyBaselineNotice(info))
				fellBack = true
				report.Basis = BasisBaselineOnly
			}
			report.History = &info
		}
		// A valid legacy delta (--delta without --history, with a prior state
		// file) is a measured interval, not lifetime counters. Mark it
		// explicitly so the budget is evaluated against real period spend (A3).
		if delta && !historyEnabled && opts.LegacyDeltaValid {
			report.Basis = BasisLegacyDelta
			report.LifetimeBasis = false
		}
		// A period, grouping, delta, or history-required view that fell back
		// to lifetime counters must not be budget-evaluated as a period.
		periodRequested = requested || !opts.Since.IsZero() || opts.GroupBy != "" || delta
	}
	// One shared budget result per rule, reused by CLI, JSON, dashboard,
	// meter, summary cards, alerts and forecast (A2).
	historyStart := time.Time{}
	if info.StartedAt != nil {
		historyStart = *info.StartedAt
	} else if len(snapshots) > 0 {
		historyStart = snapshots[0].RecordedAt
	}
	report.Budget = evalBudgetForPeriod(report, opts, snapshots, historyStart, now, periodRequested, fellBack)
	return report, nil
}

type historyAggregateKey struct {
	id      string
	model   string
	project string
	day     string
}

func historyScope(opts ReportOptions) Scope {
	scope := Scope{
		Session:         opts.Session,
		RootsOnly:       opts.RootsOnly,
		Project:         opts.Project,
		DeltaSince:      opts.DeltaSince,
		Top:             opts.Top,
		GroupBy:         opts.GroupBy,
		IncludeArchived: opts.IncludeArchived,
	}
	if !opts.Since.IsZero() {
		since := opts.Since
		scope.Since = &since
	}
	return scope
}

func historyKnownSessions(current []Session, events []historyEvent) []Session {
	byID := make(map[string]Session, len(current)+len(events))
	for _, session := range current {
		byID[session.ID] = session
	}
	for _, event := range events {
		if _, ok := byID[event.session.ID]; !ok {
			byID[event.session.ID] = event.session
		}
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	known := make([]Session, 0, len(ids))
	for _, id := range ids {
		known = append(known, byID[id])
	}
	return known
}

// filterHistoryEvents applies the same user-facing filters as buildReport,
// but uses the end of each recorded interval for the time filter.
func filterHistoryEvents(current []Session, events []historyEvent, opts ReportOptions, now time.Time, warnings *[]string) ([]historyEvent, error) {
	selectedID := ""
	if opts.Session != "" {
		matches := matchingSessions(historyKnownSessions(current, events), opts.Session)
		if len(matches) == 0 {
			return nil, fmt.Errorf("no session matches %q", opts.Session)
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("session prefix %q matches %d sessions; use a longer prefix", opts.Session, len(matches))
		}
		selectedID = matches[0].ID
	}

	kept := make([]historyEvent, 0, len(events))
	for _, event := range events {
		if selectedID != "" && event.session.ID != selectedID {
			continue
		}
		kept = append(kept, event)
	}
	if opts.Session != "" && opts.RootsOnly {
		found := false
		for _, event := range kept {
			if event.session.ParentID == "" {
				found = true
				break
			}
		}
		if !found {
			// A session can legitimately have no usage in the selected
			// period. Only reject it when its known metadata says it is a
			// child, matching the legacy filter's useful error.
			for _, session := range historyKnownSessions(current, events) {
				if session.ID == selectedID && session.ParentID != "" {
					return nil, fmt.Errorf("session %q is excluded by --roots-only", opts.Session)
				}
			}
		}
	}

	if opts.RootsOnly {
		filtered := kept[:0]
		for _, event := range kept {
			if event.session.ParentID == "" {
				filtered = append(filtered, event)
			}
		}
		kept = filtered
	}

	if opts.Project != "" {
		filtered := kept[:0]
		missing := make(map[string]bool)
		for _, event := range kept {
			if event.session.WorkingDirectory == "" {
				missing[event.session.ID] = true
				continue
			}
			if pathWithin(event.session.WorkingDirectory, opts.Project) {
				filtered = append(filtered, event)
			}
		}
		if len(missing) > 0 {
			*warnings = append(*warnings, fmt.Sprintf("%d session(s) have no working directory and were excluded by the project filter", len(missing)))
		}
		kept = filtered
	}

	if opts.Model != "" {
		filtered := kept[:0]
		for _, event := range kept {
			if event.session.Model == opts.Model {
				filtered = append(filtered, event)
			}
		}
		kept = filtered
	}

	if opts.TitleQuery != "" {
		needle := strings.ToLower(opts.TitleQuery)
		filtered := kept[:0]
		for _, event := range kept {
			if strings.Contains(strings.ToLower(event.session.Title), needle) {
				filtered = append(filtered, event)
			}
		}
		kept = filtered
	}

	if !opts.IncludeArchived {
		filtered := kept[:0]
		archived := make(map[string]bool)
		for _, event := range kept {
			if event.session.Archived {
				archived[event.session.ID] = true
				continue
			}
			filtered = append(filtered, event)
		}
		if len(archived) > 0 {
			*warnings = append(*warnings, fmt.Sprintf("%d archived session(s) excluded; pass --include-archived to include them", len(archived)))
		}
		kept = filtered
	}

	filtered := kept[:0]
	future := 0
	for _, event := range kept {
		if event.end.After(now) {
			future++
			continue
		}
		// Recorded intervals are (start, end], so an interval ending exactly
		// at the lower bound belongs to the preceding period.
		if !opts.Since.IsZero() && !event.end.After(opts.Since) {
			continue
		}
		// Optional exclusive upper bound (C3 day drill-down): an interval
		// ending exactly at `until` belongs to the next day.
		if opts.Until != nil && !event.end.Before(*opts.Until) {
			continue
		}
		filtered = append(filtered, event)
	}
	if future > 0 {
		*warnings = append(*warnings, fmt.Sprintf("%d history interval(s) end after the report time and were excluded", future))
	}
	kept = filtered
	return kept, nil
}

// filteredAnalyticsEvents builds the history events for derived analytics
// (forecast, comparisons) under the report's non-time filters. The analytics
// apply their own time windows (recent eligible days, adjacent comparison
// windows), which may reach outside the visible report window, so the report's
// time filter is deliberately not applied here; every other filter (session,
// roots, project, model, title, archived) is, so a filtered report's insights
// describe the same population as its totals (A1/A5).
func filteredAnalyticsEvents(current []Session, snapshots []historySnapshot, opts ReportOptions, now time.Time) []historyEvent {
	events, _ := makeHistoryEvents(snapshots)
	filterOpts := opts
	filterOpts.Since = time.Time{} // analytics use their own time windows
	filterOpts.GroupBy = ""
	filterOpts.Top = 0
	var warnings []string
	filtered, err := filterHistoryEvents(current, events, filterOpts, now, &warnings)
	if err != nil {
		// A filter that cannot be applied to events (for example an ambiguous
		// session prefix) would already have failed the report; fall back to
		// the unfiltered events rather than fabricating an isolated view.
		return events
	}
	return filtered
}

func addHistoryUsage(left, right Usage) Usage {
	return Usage{
		InputTokens:       left.InputTokens + right.InputTokens,
		OutputTokens:      left.OutputTokens + right.OutputTokens,
		TotalTokens:       left.TotalTokens + right.TotalTokens,
		CachedInputTokens: left.CachedInputTokens + right.CachedInputTokens,
	}
}

// limitHistoryRowsBySession applies --top to distinct session IDs while
// retaining all aggregate rows belonging to the selected sessions.
func limitHistoryRowsBySession(sessions []Session, top int) []Session {
	if top <= 0 {
		return sessions
	}
	totals := make(map[string]int64)
	for _, session := range sessions {
		totals[session.ID] += session.Usage.TotalTokens
	}
	if len(totals) <= top {
		return sessions
	}
	ids := make([]string, 0, len(totals))
	for id := range totals {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if totals[ids[i]] == totals[ids[j]] {
			return ids[i] < ids[j]
		}
		return totals[ids[i]] > totals[ids[j]]
	})
	selected := make(map[string]bool, top)
	for _, id := range ids[:top] {
		selected[id] = true
	}
	limited := make([]Session, 0, len(sessions))
	for _, session := range sessions {
		if selected[session.ID] {
			limited = append(limited, session)
		}
	}
	return limited
}

// buildHistoryReport builds a report exclusively from recorded deltas. Model
// and project are part of the aggregation key so a mid-history model or
// project change cannot retroactively reprice or reassign earlier usage.
func buildHistoryReport(
	vibeHome string,
	current []Session,
	snapshots []historySnapshot,
	delta bool,
	info HistoryInfo,
	warnings []string,
	opts ReportOptions,
	now time.Time,
) (Report, error) {
	events, eventWarnings := makeHistoryEvents(snapshots)
	warnings = append(warnings, eventWarnings...)
	info.BaselineOnly = false
	info.RecordedDeltas = true
	info.EarlierUsageUnavailable = true
	notices := []string{historyCoverageNotice(info)}
	// Explicit coverage-gap notice when the requested period reaches back
	// before the recorded history began, so the shortfall is stated relative to
	// the selected window rather than left implicit.
	if !opts.Since.IsZero() && info.StartedAt != nil && opts.Since.Before(*info.StartedAt) {
		notices = append(notices, fmt.Sprintf("coverage gap: the selected period starts %s but recorded history begins %s; usage before %s is not included",
			opts.Since.Local().Format("2006-01-02 15:04"), info.StartedAt.Local().Format("2006-01-02 15:04"), info.StartedAt.Local().Format("2006-01-02 15:04")))
	}

	if delta && len(snapshots) >= 2 {
		pair := len(snapshots) - 2
		filtered := events[:0]
		for _, event := range events {
			if event.pair == pair {
				filtered = append(filtered, event)
			}
		}
		events = filtered
		deltaSince := snapshots[len(snapshots)-2].RecordedAt
		opts.DeltaSince = &deltaSince
	}

	events, err := filterHistoryEvents(current, events, opts, now, &warnings)
	if err != nil {
		return Report{}, err
	}

	aggregates := make(map[historyAggregateKey]*Session)
	keys := make([]historyAggregateKey, 0)
	for _, event := range events {
		day := ""
		if opts.GroupBy == "day" {
			day = event.end.Local().Format("2006-01-02")
		}
		key := historyAggregateKey{
			id:      event.session.ID,
			model:   event.session.Model,
			project: event.session.WorkingDirectory,
			day:     day,
		}
		eventCost := 0.0
		if opts.Cost {
			eventCost = costFor(event.session.Usage, opts.Prices.priceFor(event.session.Model))
		}
		if existing, ok := aggregates[key]; ok {
			usage := addHistoryUsage(existing.Usage, event.session.Usage)
			cost := existing.CostUSD + eventCost
			updated := event.session
			updated.Usage = usage
			updated.CostUSD = cost
			updated.HistoryDay = day
			updated.LastActive = timePtr(event.end)
			updated.Context = nil
			updated.ContextBreakdown = nil
			*existing = updated
			continue
		}
		session := event.session
		session.CostUSD = eventCost
		session.HistoryDay = day
		session.LastActive = timePtr(event.end)
		session.Context = nil
		session.ContextBreakdown = nil
		aggregates[key] = &session
		keys = append(keys, key)
	}

	// Map iteration must not make output or tests nondeterministic.
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].id != keys[j].id {
			return keys[i].id < keys[j].id
		}
		if keys[i].day != keys[j].day {
			return keys[i].day < keys[j].day
		}
		if keys[i].model != keys[j].model {
			return keys[i].model < keys[j].model
		}
		return keys[i].project < keys[j].project
	})
	ordered := make([]Session, 0, len(keys))
	for _, key := range keys {
		ordered = append(ordered, *aggregates[key])
	}
	sortSessions(ordered, "total", true)
	if opts.Sort != "" {
		sortSessions(ordered, opts.Sort, opts.Desc)
	}

	report := Report{
		VibeHome:        vibeHome,
		GeneratedAt:     now.UTC(),
		Scope:           historyScope(opts),
		Sessions:        ordered,
		CostEnabled:     opts.Cost,
		PriceSource:     opts.PriceSource,
		PriceProvenance: opts.PriceProvenance,
		// Recorded deltas are measured period usage, not lifetime counters.
		LifetimeBasis: false,
		Basis:         BasisRecorded,
		Warnings:      warnings,
		Notices:       notices,
		History:       &info,
	}
	if report.Sessions == nil {
		report.Sessions = []Session{}
	}

	uniqueSessions := make(map[string]Session)
	for _, session := range ordered {
		report.Summary.InputTokens += session.Usage.InputTokens
		report.Summary.OutputTokens += session.Usage.OutputTokens
		report.Summary.TotalTokens += session.Usage.TotalTokens
		report.Summary.CachedInputTokens += session.Usage.CachedInputTokens
		report.Summary.CostUSD += session.CostUSD
		if previous, ok := uniqueSessions[session.ID]; !ok || session.LastActive != nil && (previous.LastActive == nil || session.LastActive.After(*previous.LastActive)) {
			uniqueSessions[session.ID] = session
		}
	}
	report.Summary.Sessions = len(uniqueSessions)
	for _, session := range uniqueSessions {
		if session.ParentID == "" {
			report.Summary.RootSessions++
		} else {
			report.Summary.ChildSessions++
		}
	}
	if report.Summary.InputTokens > 0 {
		report.Summary.CacheHitRate = float64(report.Summary.CachedInputTokens) / float64(report.Summary.InputTokens)
	}

	if opts.Top > 0 {
		report.Sessions = limitHistoryRowsBySession(report.Sessions, opts.Top)
	}
	if opts.GroupBy != "" {
		report.Groups = buildGroups(ordered, opts.GroupBy)
		groupSessions := make(map[string]map[string]bool)
		for _, session := range ordered {
			key := groupKey(session, opts.GroupBy)
			if groupSessions[key] == nil {
				groupSessions[key] = make(map[string]bool)
			}
			groupSessions[key][session.ID] = true
		}
		for i := range report.Groups {
			report.Groups[i].Sessions = len(groupSessions[report.Groups[i].Key])
		}
		if opts.Sort != "" {
			sortGroups(report.Groups, opts.Sort, opts.Desc)
		}
	}

	if opts.Cost {
		noModel := make(map[string]bool)
		var noModelTokens int64
		missingModels := make(map[string]map[string]bool)
		for _, event := range events {
			model := event.session.Model
			if model == "" {
				noModel[event.session.ID] = true
				noModelTokens += event.session.Usage.TotalTokens
			} else if _, ok := opts.Prices.Models[model]; !ok {
				if missingModels[model] == nil {
					missingModels[model] = make(map[string]bool)
				}
				missingModels[model][event.session.ID] = true
			}
		}
		if len(noModel) > 0 {
			report.Warnings = append(report.Warnings, fmt.Sprintf("%d session(s) (%s tokens) have no model; priced at the default rate", len(noModel), formatInt(noModelTokens)))
		}
		if len(missingModels) > 0 {
			names := make([]string, 0, len(missingModels))
			for name := range missingModels {
				names = append(names, name)
			}
			sort.Strings(names)
			report.Warnings = append(report.Warnings, fmt.Sprintf("model(s) %s missing from the price table; priced at the default rate", strings.Join(names, ", ")))
		}
	}
	return report, nil
}
