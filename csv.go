package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"time"
)

// printCSV writes the report as CSV: one row per group when grouping,
// otherwise one row per session. The cost_usd column is empty unless cost
// estimation is enabled, so the column layout is stable.
func printCSV(w io.Writer, report Report) error {
	cw := csv.NewWriter(w)
	if report.Scope.GroupBy != "" {
		if err := cw.Write([]string{"group_key", "sessions", "input_tokens", "output_tokens", "total_tokens", "cached_input_tokens", "cost_usd"}); err != nil {
			return err
		}
		for _, g := range report.Groups {
			if err := cw.Write([]string{
				g.Key,
				strconv.Itoa(g.Sessions),
				strconv.FormatInt(g.Usage.InputTokens, 10),
				strconv.FormatInt(g.Usage.OutputTokens, 10),
				strconv.FormatInt(g.Usage.TotalTokens, 10),
				strconv.FormatInt(g.Usage.CachedInputTokens, 10),
				csvCost(report, g.CostUSD),
			}); err != nil {
				return err
			}
		}
	} else {
		if err := cw.Write([]string{
			"session_id", "parent_id", "root_id", "title", "status", "model",
			"project", "created_at", "last_active", "input_tokens", "output_tokens",
			"total_tokens", "cached_input_tokens", "context_tokens", "cost_usd",
			"archived", "source", "model_inherited",
		}); err != nil {
			return err
		}
		for _, s := range report.Sessions {
			contextTokens := ""
			if s.Context != nil {
				contextTokens = strconv.FormatInt(s.Context.TotalTokens, 10)
			}
			if err := cw.Write([]string{
				s.ID, s.ParentID, s.RootID, s.Title, s.Status, s.Model,
				s.WorkingDirectory, csvTime(s.CreatedAt), csvTime(s.LastActive),
				strconv.FormatInt(s.Usage.InputTokens, 10),
				strconv.FormatInt(s.Usage.OutputTokens, 10),
				strconv.FormatInt(s.Usage.TotalTokens, 10),
				strconv.FormatInt(s.Usage.CachedInputTokens, 10),
				contextTokens,
				csvCost(report, s.CostUSD),
				strconv.FormatBool(s.Archived),
				s.Source,
				strconv.FormatBool(s.ModelInherited),
			}); err != nil {
				return err
			}
		}
	}
	cw.Flush()
	return cw.Error()
}

func csvCost(report Report, cost float64) string {
	if !report.CostEnabled {
		return ""
	}
	return fmt.Sprintf("%.2f", cost)
}

func csvTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}
