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
	ID               string `json:"id"`
	ParentID         string `json:"parent_id,omitempty"`
	RootID           string `json:"root_id,omitempty"`
	Title            string `json:"title,omitempty"`
	Status           string `json:"status,omitempty"`
	Model            string `json:"model,omitempty"`
	WorkingDirectory string `json:"working_directory,omitempty"`
	Usage            Usage  `json:"usage"`
	Source           string `json:"source"`
}

type Summary struct {
	Sessions          int   `json:"sessions"`
	RootSessions      int   `json:"root_sessions"`
	ChildSessions     int   `json:"child_sessions"`
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
}

type Scope struct {
	Session   string `json:"session,omitempty"`
	RootsOnly bool   `json:"roots_only"`
}

type Report struct {
	VibeHome    string    `json:"vibe_home"`
	GeneratedAt time.Time `json:"generated_at"`
	Scope       Scope     `json:"scope"`
	Summary     Summary   `json:"summary"`
	Sessions    []Session `json:"sessions"`
	Warnings    []string  `json:"warnings,omitempty"`
}

type ReportOptions struct {
	Session   string
	RootsOnly bool
}

type listingFile struct {
	Entry struct {
		Session struct {
			ID              string `json:"id"`
			ParentSessionID string `json:"parentSessionId"`
			RootSessionID   string `json:"rootSessionId"`
			Title           string `json:"title"`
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

func loadSessions(vibeHome string) ([]Session, []string, error) {
	root := filepath.Join(vibeHome, "logs", "session", "unified")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, nil, fmt.Errorf("read session log directory %s: %w", root, err)
	}

	var sessions []Session
	var warnings []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		session, source, sessionWarnings := readSessionDir(filepath.Join(root, entry.Name()))
		warnings = append(warnings, sessionWarnings...)
		if source == "" {
			continue
		}
		session.Source = source
		sessions = append(sessions, session)
	}
	return sessions, warnings, nil
}

func readSessionDir(dir string) (Session, string, []string) {
	var warnings []string
	listingPath := filepath.Join(dir, "listing-summary.json")
	listingData, listingErr := os.ReadFile(listingPath)
	if listingErr == nil {
		session, err := parseListingSummary(listingData, filepath.Base(dir))
		if err == nil {
			return session, "listing-summary.json", warnings
		}
		warnings = append(warnings, fmt.Sprintf("%s: %v", listingPath, err))
	} else if !errors.Is(listingErr, os.ErrNotExist) {
		warnings = append(warnings, fmt.Sprintf("read %s: %v", listingPath, listingErr))
	}

	metaPath := filepath.Join(dir, "meta.json")
	metaData, metaErr := os.ReadFile(metaPath)
	if metaErr == nil {
		session, err := parseMeta(metaData, filepath.Base(dir))
		if err == nil {
			return session, "meta.json", warnings
		}
		warnings = append(warnings, fmt.Sprintf("%s: %v", metaPath, err))
	} else if !errors.Is(metaErr, os.ErrNotExist) {
		warnings = append(warnings, fmt.Sprintf("read %s: %v", metaPath, metaErr))
	}

	return Session{}, "", warnings
}

func parseListingSummary(data []byte, fallbackID string) (Session, error) {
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
	return Session{
		ID:               id,
		ParentID:         raw.ParentSessionID,
		RootID:           rootID,
		Title:            raw.Title,
		Status:           raw.Status.Type,
		Model:            doc.Entry.Metadata.ActiveModel,
		WorkingDirectory: doc.Entry.Metadata.CWD,
		Usage: Usage{
			InputTokens:       raw.TokenUsage.InputTokens,
			OutputTokens:      raw.TokenUsage.OutputTokens,
			TotalTokens:       totalTokens(raw.TokenUsage.TotalTokens, raw.TokenUsage.InputTokens, raw.TokenUsage.OutputTokens),
			CachedInputTokens: raw.TokenUsage.CachedInputTokens,
		},
	}, nil
}

func parseMeta(data []byte, fallbackID string) (Session, error) {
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
	return Session{
		ID:               id,
		ParentID:         doc.ParentSessionID,
		RootID:           rootID,
		Title:            doc.Title,
		Model:            model,
		WorkingDirectory: workingDirectory,
		Usage: Usage{
			InputTokens:       doc.TokenUsage.InputTokens,
			OutputTokens:      doc.TokenUsage.OutputTokens,
			TotalTokens:       totalTokens(doc.TokenUsage.TotalTokens, doc.TokenUsage.InputTokens, doc.TokenUsage.OutputTokens),
			CachedInputTokens: doc.TokenUsage.CachedInputTokens,
		},
	}, nil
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

	selected = append([]Session(nil), selected...)
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].Usage.TotalTokens == selected[j].Usage.TotalTokens {
			return selected[i].ID < selected[j].ID
		}
		return selected[i].Usage.TotalTokens > selected[j].Usage.TotalTokens
	})

	report := Report{
		VibeHome:    vibeHome,
		GeneratedAt: now.UTC(),
		Scope:       Scope{Session: opts.Session, RootsOnly: opts.RootsOnly},
		Sessions:    selected,
		Warnings:    append([]string(nil), warnings...),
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
	}
	return report, nil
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
