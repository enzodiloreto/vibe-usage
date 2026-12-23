package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Usage struct {
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
}

type Session struct {
	ID               string     `json:"id"`
	ParentID         string     `json:"parent_id,omitempty"`
	RootID           string     `json:"root_id,omitempty"`
	Title            string     `json:"title,omitempty"`
	Status           string     `json:"status,omitempty"`
	Model            string     `json:"model,omitempty"`
	WorkingDirectory string     `json:"working_directory,omitempty"`
	LastActive       *time.Time `json:"last_active,omitempty"`
	Usage            Usage      `json:"usage"`
	CostUSD          float64    `json:"cost_usd,omitempty"`
	Source           string     `json:"source"`
}

// activeTime returns the session's last activity timestamp, or the zero time
// when unknown.
func (s Session) activeTime() time.Time {
	if s.LastActive != nil {
		return *s.LastActive
	}
	return time.Time{}
}

type Summary struct {
	Sessions          int     `json:"sessions"`
	RootSessions      int     `json:"root_sessions"`
	ChildSessions     int     `json:"child_sessions"`
	InputTokens       int64   `json:"input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	TotalTokens       int64   `json:"total_tokens"`
	CachedInputTokens int64   `json:"cached_input_tokens"`
	CacheHitRate      float64 `json:"cache_hit_rate"`
	CostUSD           float64 `json:"cost_usd,omitempty"`
}

type Scope struct {
	Session   string     `json:"session,omitempty"`
	RootsOnly bool       `json:"roots_only"`
	Since     *time.Time `json:"since,omitempty"`
	Top       int        `json:"top,omitempty"`
	GroupBy   string     `json:"group_by,omitempty"`
}

type Group struct {
	Key      string  `json:"key"`
	Sessions int     `json:"sessions"`
	Usage    Usage   `json:"usage"`
	CostUSD  float64 `json:"cost_usd,omitempty"`
}

type Report struct {
	VibeHome    string    `json:"vibe_home"`
	GeneratedAt time.Time `json:"generated_at"`
	Scope       Scope     `json:"scope"`
	Summary     Summary   `json:"summary"`
	Sessions    []Session `json:"sessions"`
	Groups      []Group   `json:"groups,omitempty"`
	CostEnabled bool      `json:"cost_enabled,omitempty"`
	PriceSource string    `json:"price_source,omitempty"`
	Warnings    []string  `json:"warnings,omitempty"`
}

type ReportOptions struct {
	Session     string
	RootsOnly   bool
	Since       time.Time // zero means no time filter
	Top         int       // zero means no limit
	GroupBy     string    // "", "model", "project", or "day"
	Cost        bool
	Prices      PriceTable
	PriceSource string
}

type listingFile struct {
	Entry struct {
		Session struct {
			ID              string `json:"id"`
			ParentSessionID string `json:"parentSessionId"`
			RootSessionID   string `json:"rootSessionId"`
			Title           string `json:"title"`
			CreatedAt       int64  `json:"createdAt"`
			UpdatedAt       int64  `json:"updatedAt"`
			Status          struct {
				Type string `json:"type"`
			} `json:"status"`
			TokenUsage *struct {
				InputTokens       int64 `json:"inputTokens"`
				OutputTokens      int64 `json:"outputTokens"`
				TotalTokens       int64 `json:"totalTokens"`
				CachedInputTokens int64 `json:"cachedInputTokens"`
			} `json:"tokenUsage"`
		} `json:"session"`
		Metadata struct {
			CWD         string `json:"cwd"`
			ActiveModel string `json:"active_model"`
		} `json:"metadata"`
	} `json:"entry"`
}

type metaFile struct {
	SessionID       string `json:"session_id"`
	ParentSessionID string `json:"parent_session_id"`
	Title           string `json:"title"`
	StartTime       string `json:"start_time"`
	EndTime         string `json:"end_time"`
	BumpedAt        string `json:"bumped_at"`
	Environment     struct {
		WorkingDirectory string `json:"working_directory"`
	} `json:"environment"`
	OriginDirectory string `json:"origin_directory"`
	Config          struct {
		ActiveModel string `json:"active_model"`
		ModelName   string `json:"model_name"`
	} `json:"config"`
	TokenUsage *struct {
		InputTokens       int64 `json:"input_tokens"`
		OutputTokens      int64 `json:"output_tokens"`
		TotalTokens       int64 `json:"total_tokens"`
		CachedInputTokens int64 `json:"cached_input_tokens"`
	} `json:"token_usage"`
}

// fileStamp identifies a file version for cache invalidation.
type fileStamp struct {
	modTime time.Time
	size    int64
	exists  bool
}

func stampFile(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{modTime: info.ModTime(), size: info.Size(), exists: true}
}

// sameFile reports whether two stamps refer to the same file version.
func (s fileStamp) sameFile(o fileStamp) bool {
	if s.exists != o.exists {
		return false
	}
	if !s.exists {
		return true
	}
	return s.size == o.size && s.modTime.UnixNano() == o.modTime.UnixNano()
}

type cacheEntry struct {
	listing  fileStamp
	meta     fileStamp
	session  Session
	source   string
	warnings []string
}

// sessionCache caches parsed sessions by directory, invalidated by file
// stamps, so watch mode does not re-read unchanged files on every tick.
type sessionCache map[string]cacheEntry

func loadSessions(vibeHome string) ([]Session, []string, error) {
	return loadSessionsCached(vibeHome, nil)
}

func loadSessionsCached(vibeHome string, cache sessionCache) ([]Session, []string, error) {
	root := filepath.Join(vibeHome, "logs", "session", "unified")
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("no Vibe session logs found at %s; run vibe once first or pass --vibe-home with the correct path", root)
		}
		return nil, nil, fmt.Errorf("read session log directory %s: %w", root, err)
	}

	var sessions []Session
	var warnings []string
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		seen[dir] = true
		listingStamp := stampFile(filepath.Join(dir, "listing-summary.json"))
		metaStamp := stampFile(filepath.Join(dir, "meta.json"))

		if cache != nil {
			if cached, ok := cache[dir]; ok &&
				cached.listing.sameFile(listingStamp) &&
				cached.meta.sameFile(metaStamp) {
				warnings = append(warnings, cached.warnings...)
				if cached.source == "" {
					continue
				}
				sessions = append(sessions, cached.session)
				continue
			}
		}

		result := readSessionDir(dir, listingStamp, metaStamp)
		warnings = append(warnings, result.warnings...)
		if cache != nil {
			cache[dir] = cacheEntry{
				listing:  listingStamp,
				meta:     metaStamp,
				session:  result.session,
				source:   result.source,
				warnings: result.warnings,
			}
		}
		if result.source == "" {
			continue
		}
		sessions = append(sessions, result.session)
	}

	if cache != nil {
		for dir := range cache {
			if !seen[dir] {
				delete(cache, dir)
			}
		}
	}
	return sessions, warnings, nil
}

type readResult struct {
	session  Session
	source   string
	warnings []string
}

func readSessionDir(dir string, listingStamp, metaStamp fileStamp) readResult {
	var result readResult
	listingPath := filepath.Join(dir, "listing-summary.json")
	listingData, listingErr := os.ReadFile(listingPath)
	if listingErr == nil {
		session, err := parseListingSummary(listingData, filepath.Base(dir), listingStamp.modTime)
		if err == nil {
			session.Source = "listing-summary.json"
			result.session = session
			result.source = session.Source
			return result
		}
		result.warnings = append(result.warnings, fmt.Sprintf("%s: %v", listingPath, err))
	} else if !errors.Is(listingErr, os.ErrNotExist) {
		result.warnings = append(result.warnings, fmt.Sprintf("read %s: %v", listingPath, listingErr))
	}

	metaPath := filepath.Join(dir, "meta.json")
	metaData, metaErr := os.ReadFile(metaPath)
	if metaErr == nil {
		session, err := parseMeta(metaData, filepath.Base(dir), metaStamp.modTime)
		if err == nil {
			session.Source = "meta.json"
			result.session = session
			result.source = session.Source
			return result
		}
		result.warnings = append(result.warnings, fmt.Sprintf("%s: %v", metaPath, err))
	} else if !errors.Is(metaErr, os.ErrNotExist) {
		result.warnings = append(result.warnings, fmt.Sprintf("read %s: %v", metaPath, metaErr))
	}

	return result
}

func parseListingSummary(data []byte, fallbackID string, modTime time.Time) (Session, error) {
	var doc listingFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return Session{}, fmt.Errorf("parse listing summary: %w", err)
	}
	raw := doc.Entry.Session
	if raw.TokenUsage == nil {
		return Session{}, errors.New("parse listing summary: missing tokenUsage")
	}

	id := raw.ID
	if id == "" {
		id = fallbackID
	}
	rootID := raw.RootSessionID
	if rootID == "" && raw.ParentSessionID == "" {
		rootID = id
	}
	lastActive := modTime
	switch {
	case raw.UpdatedAt != 0:
		lastActive = time.UnixMilli(raw.UpdatedAt)
	case raw.CreatedAt != 0:
		lastActive = time.UnixMilli(raw.CreatedAt)
	}
	return Session{
		ID:               id,
		ParentID:         raw.ParentSessionID,
		RootID:           rootID,
		Title:            raw.Title,
		Status:           raw.Status.Type,
		Model:            doc.Entry.Metadata.ActiveModel,
		WorkingDirectory: doc.Entry.Metadata.CWD,
		LastActive:       timePtr(lastActive),
		Usage: Usage{
			InputTokens:       raw.TokenUsage.InputTokens,
			OutputTokens:      raw.TokenUsage.OutputTokens,
			TotalTokens:       totalTokens(raw.TokenUsage.TotalTokens, raw.TokenUsage.InputTokens, raw.TokenUsage.OutputTokens),
			CachedInputTokens: raw.TokenUsage.CachedInputTokens,
		},
	}, nil
}

func parseMeta(data []byte, fallbackID string, modTime time.Time) (Session, error) {
	var doc metaFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return Session{}, fmt.Errorf("parse meta: %w", err)
	}
	if doc.TokenUsage == nil {
		return Session{}, errors.New("parse meta: missing token_usage")
	}

	id := doc.SessionID
	if id == "" {
		id = fallbackID
	}
	rootID := id
	if doc.ParentSessionID != "" {
		rootID = ""
	}
	model := doc.Config.ActiveModel
	if model == "" {
		model = doc.Config.ModelName
	}
	workingDirectory := doc.Environment.WorkingDirectory
	if workingDirectory == "" {
		workingDirectory = doc.OriginDirectory
	}
	lastActive := modTime
	for _, raw := range []string{doc.EndTime, doc.BumpedAt, doc.StartTime} {
		if t := parseTimeField(raw); !t.IsZero() {
			lastActive = t
			break
		}
	}
	return Session{
		ID:               id,
		ParentID:         doc.ParentSessionID,
		RootID:           rootID,
		Title:            doc.Title,
		Model:            model,
		WorkingDirectory: workingDirectory,
		LastActive:       timePtr(lastActive),
		Usage: Usage{
			InputTokens:       doc.TokenUsage.InputTokens,
			OutputTokens:      doc.TokenUsage.OutputTokens,
			TotalTokens:       totalTokens(doc.TokenUsage.TotalTokens, doc.TokenUsage.InputTokens, doc.TokenUsage.OutputTokens),
			CachedInputTokens: doc.TokenUsage.CachedInputTokens,
		},
	}, nil
}

// parseTimeField parses an RFC3339 timestamp; empty or invalid input yields
// the zero time.
func parseTimeField(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return t
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func totalTokens(total, input, output int64) int64 {
	if total == 0 && (input != 0 || output != 0) {
		return input + output
	}
	return total
}

func buildReport(vibeHome string, sessions []Session, warnings []string, opts ReportOptions, now time.Time) (Report, error) {
	selected := sessions
	if opts.Session != "" {
		matches := matchingSessions(sessions, opts.Session)
		if len(matches) == 0 {
			return Report{}, fmt.Errorf("no session matches %q", opts.Session)
		}
		if len(matches) > 1 {
			return Report{}, fmt.Errorf("session prefix %q matches %d sessions; use a longer prefix", opts.Session, len(matches))
		}
		selected = matches
	}
	if opts.RootsOnly {
		roots := make([]Session, 0, len(selected))
		for _, session := range selected {
			if session.ParentID == "" {
				roots = append(roots, session)
			}
		}
		selected = roots
	}
	if opts.Session != "" && len(selected) == 0 {
		return Report{}, fmt.Errorf("session %q is excluded by --roots-only", opts.Session)
	}

	allWarnings := append([]string(nil), warnings...)
	if !opts.Since.IsZero() {
		var kept []Session
		unknown := 0
		for _, session := range selected {
			active := session.activeTime()
			if active.IsZero() {
				unknown++
				continue
			}
			if !active.Before(opts.Since) {
				kept = append(kept, session)
			}
		}
		if unknown > 0 {
			allWarnings = append(allWarnings, fmt.Sprintf("%d session(s) have no timestamp and were excluded by the time filter", unknown))
		}
		selected = kept
	}

	selected = append([]Session(nil), selected...)
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].Usage.TotalTokens == selected[j].Usage.TotalTokens {
			return selected[i].ID < selected[j].ID
		}
		return selected[i].Usage.TotalTokens > selected[j].Usage.TotalTokens
	})

	if opts.Cost {
		for i := range selected {
			selected[i].CostUSD = costFor(selected[i].Usage, opts.Prices.priceFor(selected[i].Model))
		}
	}

	report := Report{
		VibeHome:    vibeHome,
		GeneratedAt: now.UTC(),
		Scope:       Scope{Session: opts.Session, RootsOnly: opts.RootsOnly, Top: opts.Top, GroupBy: opts.GroupBy},
		Sessions:    selected,
		CostEnabled: opts.Cost,
		PriceSource: opts.PriceSource,
		Warnings:    allWarnings,
	}
	if report.Sessions == nil {
		report.Sessions = []Session{}
	}
	if !opts.Since.IsZero() {
		since := opts.Since
		report.Scope.Since = &since
	}
	if opts.Top > 0 && len(selected) > opts.Top {
		report.Sessions = selected[:opts.Top]
	}

	report.Summary.Sessions = len(selected)
	for _, session := range selected {
		if session.ParentID == "" {
			report.Summary.RootSessions++
		} else {
			report.Summary.ChildSessions++
		}
		report.Summary.InputTokens += session.Usage.InputTokens
		report.Summary.OutputTokens += session.Usage.OutputTokens
		report.Summary.TotalTokens += session.Usage.TotalTokens
		report.Summary.CachedInputTokens += session.Usage.CachedInputTokens
		report.Summary.CostUSD += session.CostUSD
	}
	if report.Summary.InputTokens > 0 {
		report.Summary.CacheHitRate = float64(report.Summary.CachedInputTokens) / float64(report.Summary.InputTokens)
	}

	if opts.GroupBy != "" {
		report.Groups = buildGroups(selected, opts.GroupBy)
	}
	return report, nil
}

func buildGroups(sessions []Session, groupBy string) []Group {
	index := make(map[string]int)
	var groups []Group
	for _, session := range sessions {
		key := groupKey(session, groupBy)
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, Group{Key: key})
		}
		g := &groups[i]
		g.Sessions++
		g.Usage.InputTokens += session.Usage.InputTokens
		g.Usage.OutputTokens += session.Usage.OutputTokens
		g.Usage.TotalTokens += session.Usage.TotalTokens
		g.Usage.CachedInputTokens += session.Usage.CachedInputTokens
		g.CostUSD += session.CostUSD
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].Usage.TotalTokens == groups[j].Usage.TotalTokens {
			return groups[i].Key < groups[j].Key
		}
		return groups[i].Usage.TotalTokens > groups[j].Usage.TotalTokens
	})
	return groups
}

func groupKey(session Session, groupBy string) string {
	switch groupBy {
	case "model":
		if session.Model != "" {
			return session.Model
		}
	case "project":
		if session.WorkingDirectory != "" {
			return session.WorkingDirectory
		}
	case "day":
		if active := session.activeTime(); !active.IsZero() {
			return active.Local().Format("2006-01-02")
		}
	}
	return "(unknown)"
}

func matchingSessions(sessions []Session, idOrPrefix string) []Session {
	for _, session := range sessions {
		if session.ID == idOrPrefix {
			return []Session{session}
		}
	}
	var matches []Session
	for _, session := range sessions {
		if strings.HasPrefix(session.ID, idOrPrefix) {
			matches = append(matches, session)
		}
	}
	return matches
}
