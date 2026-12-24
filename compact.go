package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
)

// printCompact writes a single-line summary, suitable for shell prompts and
// statuslines, e.g.:
//
//	since 2026-12-23 · 9 sessions · 187.0M tok · $12.34 · 97% cache
func printCompact(w io.Writer, report Report) error {
	var parts []string
	if scope := compactScope(report); scope != "" {
		parts = append(parts, scope)
	}
	parts = append(parts, fmt.Sprintf("%d sessions", report.Summary.Sessions))
	parts = append(parts, formatCompact(report.Summary.TotalTokens)+" tok")
	if report.CostEnabled {
		parts = append(parts, fmt.Sprintf("$%.2f", report.Summary.CostUSD))
	}
	if report.Summary.InputTokens > 0 {
		parts = append(parts, fmt.Sprintf("%.0f%% cache", report.Summary.CacheHitRate*100))
	}
	_, err := fmt.Fprintln(w, strings.Join(parts, " · "))
	return err
}

// compactScope condenses the active filters into a short label.
func compactScope(report Report) string {
	var parts []string
	if report.Scope.Session != "" {
		parts = append(parts, "session")
	}
	if report.Scope.RootsOnly {
		parts = append(parts, "roots")
	}
	if report.Scope.Project != "" {
		parts = append(parts, filepath.Base(report.Scope.Project))
	}
	if report.Scope.Since != nil {
		parts = append(parts, "since "+report.Scope.Since.Local().Format("2006-01-02"))
	}
	if report.Scope.DeltaSince != nil {
		parts = append(parts, "delta")
	}
	if report.Scope.GroupBy != "" {
		parts = append(parts, "by-"+report.Scope.GroupBy)
	}
	if report.History != nil && report.History.RecordedDeltas {
		parts = append(parts, "history")
	}
	return strings.Join(parts, "+")
}

// formatCompact renders large counts with K/M/B suffixes: 959.4M, 1.5K, 2B.
func formatCompact(v int64) string {
	abs := v
	if abs < 0 {
		abs = -abs
	}
	var s string
	switch {
	case abs >= 1_000_000_000:
		s = fmt.Sprintf("%.1fB", float64(v)/1e9)
	case abs >= 1_000_000:
		s = fmt.Sprintf("%.1fM", float64(v)/1e6)
	case abs >= 1_000:
		s = fmt.Sprintf("%.1fK", float64(v)/1e3)
	default:
		return strconv.FormatInt(v, 10)
	}
	// Drop a trailing ".0" so 1.0M reads as 1M.
	for _, suffix := range []string{"B", "M", "K"} {
		if strings.HasSuffix(s, ".0"+suffix) {
			return strings.TrimSuffix(s, ".0"+suffix) + suffix
		}
	}
	return s
}
