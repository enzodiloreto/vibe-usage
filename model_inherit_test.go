package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveSessionModels(t *testing.T) {
	sessions := []Session{
		{ID: "root", Model: "root-model"},
		{ID: "child", ParentID: "root"},
		{ID: "grandchild", ParentID: "child"},
		{ID: "explicit", ParentID: "root", Model: "explicit-model"},
		{ID: "explicit-child", ParentID: "explicit"},
		{ID: "orphan", ParentID: "missing"},
		{ID: "cycle-a", ParentID: "cycle-b"},
		{ID: "cycle-b", ParentID: "cycle-a"},
	}
	resolveSessionModels(sessions)

	want := map[string]struct {
		model     string
		inherited bool
	}{
		"root":           {model: "root-model"},
		"child":          {model: "root-model", inherited: true},
		"grandchild":     {model: "root-model", inherited: true},
		"explicit":       {model: "explicit-model"},
		"explicit-child": {model: "explicit-model", inherited: true},
		"orphan":         {},
		"cycle-a":        {},
		"cycle-b":        {},
	}
	for _, session := range sessions {
		expected := want[session.ID]
		if session.Model != expected.model || session.ModelInherited != expected.inherited {
			t.Errorf("%s: model = %q, inherited = %v; want %q, %v", session.ID, session.Model, session.ModelInherited, expected.model, expected.inherited)
		}
	}
	if got := displayModel(sessions[1]); got != "root-model (inherited)" {
		t.Errorf("displayModel(child) = %q", got)
	}
	if got := displayModel(sessions[3]); got != "explicit-model" {
		t.Errorf("displayModel(explicit) = %q", got)
	}
	if got := displayModel(sessions[5]); got != "-" {
		t.Errorf("displayModel(orphan) = %q", got)
	}

	// Inherited values are recomputed, while direct models remain untouched.
	sessions[0].Model = "new-root-model"
	resolveSessionModels(sessions)
	if sessions[1].Model != "new-root-model" || sessions[2].Model != "new-root-model" {
		t.Errorf("inheritance was not recomputed: child %q, grandchild %q", sessions[1].Model, sessions[2].Model)
	}
	if sessions[4].Model != "explicit-model" {
		t.Errorf("nearest explicit parent model was not preserved: %q", sessions[4].Model)
	}
}

func TestLoadSessionsCachedRecomputesInheritedModel(t *testing.T) {
	home := t.TempDir()
	rootPath := writeModelListing(t, home, "root", "root", "", "model-a")
	childPath := writeModelListing(t, home, "child", "child", "root", nil)
	if err := os.Chtimes(rootPath, time.Unix(100, 0), time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	cache := sessionCache{}
	sessions, _, err := loadSessionsCached(home, cache)
	if err != nil {
		t.Fatal(err)
	}
	child := sessionByID(t, sessions, "child")
	if child.Model != "model-a" || !child.ModelInherited {
		t.Fatalf("child model = %q, inherited = %v", child.Model, child.ModelInherited)
	}
	cachedChild := cache[filepath.Dir(childPath)].session
	if cachedChild.Model != "" || cachedChild.ModelInherited {
		t.Fatalf("cache stored resolved instead of raw model: %+v", cachedChild)
	}

	writeModelListing(t, home, "root", "root", "", "model-b")
	if err := os.Chtimes(rootPath, time.Unix(200, 0), time.Unix(200, 0)); err != nil {
		t.Fatal(err)
	}
	sessions, _, err = loadSessionsCached(home, cache)
	if err != nil {
		t.Fatal(err)
	}
	child = sessionByID(t, sessions, "child")
	if child.Model != "model-b" || !child.ModelInherited {
		t.Fatalf("child model after parent update = %q, inherited = %v", child.Model, child.ModelInherited)
	}

	prices := PriceTable{Models: map[string]Price{
		"model-b": {Input: 2, Output: 3, CachedInput: 0.1},
	}}
	report, err := buildReport(home, sessions, nil, ReportOptions{Cost: true, Prices: prices}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("unexpected pricing warnings: %v", report.Warnings)
	}
	pricedChild := sessionByID(t, report.Sessions, "child")
	if math.Abs(pricedChild.CostUSD-0.00002) > 1e-12 {
		t.Errorf("child cost = %g, want 0.00002", pricedChild.CostUSD)
	}
}

func TestInheritedModelOutputMarkers(t *testing.T) {
	session := Session{ID: "child", Model: "model-a", ModelInherited: true, Source: "listing-summary.json"}
	data, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"model_inherited":true`) {
		t.Errorf("JSON missing inherited marker: %s", data)
	}

	var output bytes.Buffer
	if err := printCSV(&output, Report{Sessions: []Session{session}}); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(output.String())).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if got := rows[0][len(rows[0])-1]; got != "model_inherited" {
		t.Errorf("last CSV header = %q", got)
	}
	if got := rows[1][5]; got != "model-a" {
		t.Errorf("CSV raw model = %q", got)
	}
	if got := rows[1][len(rows[1])-1]; got != "true" {
		t.Errorf("CSV inherited marker = %q", got)
	}
}

func TestPrintHumanShowsInheritedModel(t *testing.T) {
	report := Report{
		Summary: Summary{Sessions: 1, TotalTokens: 10},
		Sessions: []Session{{
			ID: "child", Model: "mistral-5-0-flash", ModelInherited: true,
			Usage: Usage{TotalTokens: 10},
		}},
	}
	var output bytes.Buffer
	if err := printHuman(&output, report, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "mistral-5-0-flash (inherited)") {
		t.Errorf("human output hides inherited marker:\n%s", output.String())
	}
}

func writeModelListing(t *testing.T, home, dir, id, parent string, model any) string {
	t.Helper()
	rootID := id
	if parent != "" {
		rootID = parent
	}
	doc := map[string]any{
		"entry": map[string]any{
			"session": map[string]any{
				"id":              id,
				"parentSessionId": parent,
				"rootSessionId":   rootID,
				"title":           "Title for " + id,
				"status":          map[string]any{"type": "idle"},
				"tokenUsage": map[string]any{
					"inputTokens":       10,
					"outputTokens":      0,
					"totalTokens":       10,
					"cachedInputTokens": 0,
				},
			},
			"metadata": map[string]any{
				"cwd":          "/tmp/" + id,
				"active_model": model,
			},
		},
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "logs", "session", "unified", dir, "listing-summary.json")
	writeTestFile(t, path, string(data))
	return path
}

func sessionByID(t *testing.T, sessions []Session, id string) Session {
	t.Helper()
	for _, session := range sessions {
		if session.ID == id {
			return session
		}
	}
	t.Fatalf("session %s not found", id)
	return Session{}
}
