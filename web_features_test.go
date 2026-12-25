package main

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeListingFull writes a listing-summary.json with an explicit title and
// optional updatedAt (unix ms), for tests that need control over those fields.
func writeListingFull(t *testing.T, home, dir, id, parent, title string, usage Usage, updatedAtMs int64) {
	t.Helper()
	rootID := id
	if parent != "" {
		rootID = parent
	}
	session := map[string]any{
		"id":              id,
		"parentSessionId": parent,
		"rootSessionId":   rootID,
		"title":           title,
		"status":          map[string]any{"type": "idle"},
		"tokenUsage": map[string]any{
			"inputTokens":       usage.InputTokens,
			"outputTokens":      usage.OutputTokens,
			"totalTokens":       usage.TotalTokens,
			"cachedInputTokens": usage.CachedInputTokens,
		},
	}
	if updatedAtMs != 0 {
		session["createdAt"] = updatedAtMs - 60_000
		session["updatedAt"] = updatedAtMs
	}
	doc := map[string]any{
		"entry": map[string]any{
			"session":  session,
			"metadata": map[string]any{"cwd": "/tmp/" + id, "active_model": "test-model"},
		},
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "logs", "session", "unified", dir, "listing-summary.json"), string(data))
}

func TestBuildReportSort(t *testing.T) {
	sessions := []Session{
		{ID: "b", Title: "Beta", Usage: Usage{InputTokens: 300, TotalTokens: 300}},
		{ID: "a", Title: "Alpha", Usage: Usage{InputTokens: 100, TotalTokens: 100}},
		{ID: "c", Title: "Gamma", Usage: Usage{InputTokens: 200, TotalTokens: 200}},
	}

	// Default order remains total descending.
	def, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if def.Sessions[0].ID != "b" {
		t.Errorf("default sort = %s first, want b", def.Sessions[0].ID)
	}

	// Title ascending.
	byTitle, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Sort: "title"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if byTitle.Sessions[0].ID != "a" || byTitle.Sessions[2].ID != "c" {
		t.Errorf("title asc order wrong: %v", ids(byTitle.Sessions))
	}

	// Input descending.
	byInput, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{Sort: "input", Desc: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if byInput.Sessions[0].ID != "b" || byInput.Sessions[2].ID != "a" {
		t.Errorf("input desc order wrong: %v", ids(byInput.Sessions))
	}

	// Groups sort too.
	grouped, err := buildReport(t.TempDir(), sessions, nil, ReportOptions{GroupBy: "model", Sort: "key"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(grouped.Groups) == 0 {
		t.Fatal("expected groups")
	}
}

func ids(sessions []Session) []string {
	out := make([]string, len(sessions))
	for i, s := range sessions {
		out[i] = s.ID
	}
	return out
}

func TestWebSort(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100, TotalTokens: 100})
	writeListing(t, home, "root-b", "root-b", "", Usage{InputTokens: 300, TotalTokens: 300})
	writeListing(t, home, "root-c", "root-c", "", Usage{InputTokens: 200, TotalTokens: 200})
	srv := newTestWebServer(t, home)

	// Default: total descending → b, c, a.
	_, body := get(t, srv.URL+"/")
	assertOrder(t, body, "root-b", "root-c", "root-a")

	// Sort by input ascending → a, c, b, with an ascending indicator.
	_, body = get(t, srv.URL+"/?sort=input&dir=asc")
	assertOrder(t, body, "root-a", "root-c", "root-b")
	if !strings.Contains(body, "▲") {
		t.Errorf("ascending sort indicator missing")
	}

	// Clicking the same column again toggles to descending.
	_, body = get(t, srv.URL+"/?sort=input&dir=desc")
	assertOrder(t, body, "root-b", "root-c", "root-a")
	if !strings.Contains(body, "▼") {
		t.Errorf("descending sort indicator missing")
	}

	// Sort links preserve other filters.
	_, body = get(t, srv.URL+"/?session=root&sort=input")
	if !strings.Contains(body, "session=root") || !strings.Contains(body, "sort=") {
		t.Errorf("sort links should preserve filters:\n%s", body)
	}

	// Invalid sort fields are ignored.
	code, _ := get(t, srv.URL+"/?sort=bogus")
	if code != http.StatusOK {
		t.Errorf("invalid sort field status = %d, want 200", code)
	}
}

// assertOrder verifies the session table's row order. It searches for the row
// detail links (/session/<id>) rather than bare IDs, because the breakdowns
// section legitimately lists project paths that contain the same substrings
// earlier in the page; the row-link hrefs are unique to the session table, so
// this asserts exactly the table ordering it intends.
func assertOrder(t *testing.T, body string, first, second, third string) {
	t.Helper()
	i1 := strings.Index(body, "/session/"+first)
	i2 := strings.Index(body, "/session/"+second)
	i3 := strings.Index(body, "/session/"+third)
	if i1 == -1 || i2 == -1 || i3 == -1 {
		t.Fatalf("missing sessions in body (want %s, %s, %s)", first, second, third)
	}
	if !(i1 < i2 && i2 < i3) {
		t.Errorf("wrong order: want %s < %s < %s, got indexes %d, %d, %d", first, second, third, i1, i2, i3)
	}
}

func TestWebTitleSearch(t *testing.T) {
	home := t.TempDir()
	writeListingFull(t, home, "s1", "s1", "", "Alpha audit", Usage{InputTokens: 10, TotalTokens: 10}, 0)
	writeListingFull(t, home, "s2", "s2", "", "Beta review", Usage{InputTokens: 20, TotalTokens: 20}, 0)
	srv := newTestWebServer(t, home)

	_, body := get(t, srv.URL+"/?q=alpha")
	if !strings.Contains(body, "Alpha audit") {
		t.Errorf("matching title missing:\n%s", body)
	}
	if strings.Contains(body, "Beta review") {
		t.Errorf("title filter not applied:\n%s", body)
	}

	// Case-insensitive.
	_, body = get(t, srv.URL+"/?q=ALPHA")
	if !strings.Contains(body, "Alpha audit") {
		t.Errorf("title search should be case-insensitive")
	}
}

func TestWebExport(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100, TotalTokens: 100})
	writeListing(t, home, "root-b", "root-b", "", Usage{InputTokens: 200, TotalTokens: 200})
	srv := newTestWebServer(t, home)

	// CSV export.
	resp, err := http.Get(srv.URL + "/export?format=csv")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("csv export status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/csv") {
		t.Errorf("csv Content-Type = %q", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Errorf("csv Content-Disposition = %q, want attachment", cd)
	}
	body, _ := io.ReadAll(resp.Body)
	rows, err := csv.NewReader(strings.NewReader(string(body))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	// Exports ignore the row limit: header + both sessions even with top=1.
	resp2, err := http.Get(srv.URL + "/export?format=csv&top=1")
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	rows2, err := csv.NewReader(strings.NewReader(string(body2))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || len(rows2) != 3 {
		t.Errorf("export should include all filtered sessions: %d and %d rows", len(rows), len(rows2))
	}
	if rows[0][0] != "session_id" {
		t.Errorf("unexpected CSV header: %v", rows[0])
	}

	// JSON export.
	resp, err = http.Get(srv.URL + "/export?format=json")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("json Content-Type = %q", ct)
	}
	jbody, _ := io.ReadAll(resp.Body)
	var report Report
	if err := json.Unmarshal(jbody, &report); err != nil {
		t.Fatalf("invalid JSON export: %v", err)
	}
	if report.Summary.Sessions != 2 {
		t.Errorf("JSON export sessions = %d, want 2", report.Summary.Sessions)
	}

	// Exports respect filters.
	resp, err = http.Get(srv.URL + "/export?format=csv&project=/tmp/root-a")
	if err != nil {
		t.Fatal(err)
	}
	fbody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(fbody), "root-b") {
		t.Errorf("export should respect filters:\n%s", fbody)
	}

	// Invalid format.
	code, _ := get(t, srv.URL+"/export?format=xml")
	if code != http.StatusBadRequest {
		t.Errorf("invalid format status = %d, want 400", code)
	}
}

func TestWebExportLinksPresent(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1, TotalTokens: 1})
	srv := newTestWebServer(t, home)

	_, body := get(t, srv.URL+"/")
	if !strings.Contains(body, "/export?") {
		t.Errorf("export links missing from dashboard")
	}
	if !strings.Contains(body, "format=csv") || !strings.Contains(body, "format=json") {
		t.Errorf("export links should offer csv and json")
	}
}

func TestWebSessionDetailChildren(t *testing.T) {
	home := t.TempDir()
	writeListingFull(t, home, "root", "root", "", "Root session", Usage{InputTokens: 100, TotalTokens: 100}, 0)
	writeListingFull(t, home, "child-1", "child-1", "root", "Child one", Usage{InputTokens: 40, TotalTokens: 40}, 0)
	writeListingFull(t, home, "child-2", "child-2", "root", "Child two", Usage{InputTokens: 60, TotalTokens: 60}, 0)
	srv := newTestWebServer(t, home)

	code, body := get(t, srv.URL+"/session/root")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	for _, want := range []string{"Subagent sessions (2)", "Child one", "Child two", "/session/child-1", "/session/child-2"} {
		if !strings.Contains(body, want) {
			t.Errorf("root detail missing %q", want)
		}
	}

	// The child's page links back to its parent and root.
	_, body = get(t, srv.URL+"/session/child-1")
	if !strings.Contains(body, `href="/session/root"`) {
		t.Errorf("child detail should link to its parent/root:\n%s", body)
	}
	if strings.Contains(body, "Subagent sessions") {
		t.Errorf("child without children should not show the section")
	}
}

func TestWebPagination(t *testing.T) {
	home := t.TempDir()
	for i, id := range []string{"s1", "s2", "s3", "s4", "s5"} {
		n := int64((i + 1) * 100)
		writeListing(t, home, id, id, "", Usage{InputTokens: n, TotalTokens: n})
	}
	srv := newTestWebServer(t, home)

	// Default order is total descending: s5, s4, s3, s2, s1.
	_, body := get(t, srv.URL+"/?top=2&page=1")
	if !strings.Contains(body, "Page 1 of 3") || !strings.Contains(body, "5 sessions") {
		t.Errorf("pager info missing:\n%s", body)
	}
	if !strings.Contains(body, "/session/s5") || !strings.Contains(body, "/session/s4") {
		t.Errorf("page 1 should show s5 and s4")
	}
	if strings.Contains(body, "/session/s3") {
		t.Errorf("page 1 should not show s3")
	}

	_, body = get(t, srv.URL+"/?top=2&page=2")
	if !strings.Contains(body, "Page 2 of 3") {
		t.Errorf("page 2 info missing")
	}
	if !strings.Contains(body, "/session/s3") || !strings.Contains(body, "/session/s2") {
		t.Errorf("page 2 should show s3 and s2")
	}
	if !strings.Contains(body, "page=1") || !strings.Contains(body, "page=3") {
		t.Errorf("prev/next links missing:\n%s", body)
	}

	// Out-of-range pages clamp to the last page.
	_, body = get(t, srv.URL+"/?top=2&page=99")
	if !strings.Contains(body, "Page 3 of 3") || !strings.Contains(body, "/session/s1") {
		t.Errorf("page clamping wrong:\n%s", body)
	}

	// No row limit → no pager.
	_, body = get(t, srv.URL+"/")
	if strings.Contains(body, "Page 1 of") {
		t.Errorf("pager should be absent without a row limit")
	}
}

func TestWebTrend(t *testing.T) {
	home := t.TempDir()
	day1 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).UnixMilli()
	day2 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC).UnixMilli()
	day3 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC).UnixMilli()
	writeListingFull(t, home, "s1", "s1", "", "One", Usage{InputTokens: 100, TotalTokens: 100}, day1)
	writeListingFull(t, home, "s2", "s2", "", "Two", Usage{InputTokens: 300, TotalTokens: 300}, day2)
	writeListingFull(t, home, "s3", "s3", "", "Three", Usage{InputTokens: 200, TotalTokens: 200}, day3)
	srv := newTestWebServer(t, home)

	// The trend appears on the plain dashboard and respects filters.
	_, body := get(t, srv.URL+"/")
	for _, want := range []string{"Daily trend", `trend-day">12-20<`, `trend-day">12-22<`, `trend-day">12-23<`, "trend-bar", "height:100.0%"} {
		if !strings.Contains(body, want) {
			t.Errorf("trend missing %q", want)
		}
	}

	// The by-day view shows the trend plus the grouped table.
	_, body = get(t, srv.URL+"/?group=day")
	if !strings.Contains(body, "Daily trend") || !strings.Contains(body, ">Day<span") {
		t.Errorf("by-day view should show trend and table")
	}

	// Filters apply to the trend too.
	_, body = get(t, srv.URL+"/?q=Two")
	if strings.Contains(body, `trend-day">12-20<`) || strings.Contains(body, `trend-day">12-23<`) {
		t.Errorf("trend should respect the title filter:\n%s", body)
	}
	if !strings.Contains(body, `trend-day">12-22<`) {
		t.Errorf("trend should keep the matching day")
	}
}

func TestWebAuth(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1, TotalTokens: 1})
	handler, err := newHandler(cliOptions{vibeHome: home, authToken: "secret"}, PriceTable{}, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// No credentials: 401 with a challenge, on every route.
	for _, path := range []string{"/", "/static/style.css", "/session/root-a", "/export?format=csv"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without credentials: status = %d, want 401", path, resp.StatusCode)
		}
		if !strings.Contains(resp.Header.Get("WWW-Authenticate"), "Basic") {
			t.Errorf("%s: missing WWW-Authenticate challenge", path)
		}
	}

	do := func(user, pass, path string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(user, pass)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if code := do("vibe", "wrong", "/"); code != http.StatusUnauthorized {
		t.Errorf("wrong password: status = %d, want 401", code)
	}
	if code := do("admin", "secret", "/"); code != http.StatusUnauthorized {
		t.Errorf("wrong username: status = %d, want 401", code)
	}
	if code := do("vibe", "secret", "/"); code != http.StatusOK {
		t.Errorf("correct credentials: status = %d, want 200", code)
	}
	if code := do("vibe", "secret", "/session/root-a"); code != http.StatusOK {
		t.Errorf("detail page with credentials: status = %d, want 200", code)
	}
}
