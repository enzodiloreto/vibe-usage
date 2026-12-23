package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func newTestWebServer(t *testing.T, home string) *httptest.Server {
	t.Helper()
	handler, err := newHandler(cliOptions{vibeHome: home}, PriceTable{}, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func TestWebDashboard(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100, CachedInputTokens: 500})
	srv := newTestWebServer(t, home)

	code, body := get(t, srv.URL+"/")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	for _, want := range []string{
		"vibe-usage", "Total tokens", "1,100", "root-a", "cache hit rate",
		`name="color-scheme"`, ">Session</th>", ">Share</th>", ">Context</th>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	if strings.Contains(body, "<script") {
		t.Error("dashboard must not contain any JavaScript")
	}
}

func TestWebDashboardGroups(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100})
	srv := newTestWebServer(t, home)

	code, body := get(t, srv.URL+"/?group=model")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if !strings.Contains(body, "Model") || !strings.Contains(body, "test-model") {
		t.Errorf("grouped dashboard missing the model group:\n%s", body)
	}
}

func TestWebDashboardBadSession(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2})
	srv := newTestWebServer(t, home)

	code, body := get(t, srv.URL+"/?session=missing")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}
	if !strings.Contains(body, "no session matches") {
		t.Errorf("error banner missing:\n%s", body)
	}
}

func TestWebDashboardMissingHome(t *testing.T) {
	srv := newTestWebServer(t, t.TempDir())

	code, body := get(t, srv.URL+"/")
	if code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", code)
	}
	if !strings.Contains(body, "no Vibe session logs found") {
		t.Errorf("error banner missing:\n%s", body)
	}
}

func TestWebDashboardRefresh(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2})
	srv := newTestWebServer(t, home)

	_, body := get(t, srv.URL+"/?refresh=30")
	if !strings.Contains(body, `http-equiv="refresh" content="30"`) {
		t.Errorf("refresh meta missing:\n%s", body)
	}
	_, body = get(t, srv.URL+"/")
	if strings.Contains(body, `http-equiv="refresh"`) {
		t.Errorf("refresh meta should be absent by default")
	}
}

func TestWebDashboardEmpty(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2})
	srv := newTestWebServer(t, home)

	_, body := get(t, srv.URL+"/?project=/nonexistent")
	if !strings.Contains(body, "No sessions match the current filters.") {
		t.Errorf("empty state missing:\n%s", body)
	}
}

func TestWebStylesheet(t *testing.T) {
	srv := newTestWebServer(t, t.TempDir())
	resp, err := http.Get(srv.URL + "/static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/css") {
		t.Errorf("Content-Type = %q, want text/css", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	css := string(body)
	for _, want := range []string{"color-scheme", "light-dark(", "prefers-color-scheme: dark", "forced-colors"} {
		if !strings.Contains(css, want) {
			t.Errorf("stylesheet missing %q", want)
		}
	}
}

func TestWebEscapesHTML(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "logs", "session", "unified", "root-a")
	writeTestFile(t, filepath.Join(dir, "listing-summary.json"), `{
		"entry": {"session": {"id": "root-a", "title": "<script>alert(1)</script>", "tokenUsage": {"inputTokens": 1, "outputTokens": 1, "totalTokens": 2}}, "metadata": {}}
	}`)
	srv := newTestWebServer(t, home)

	_, body := get(t, srv.URL+"/")
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Error("title was not escaped")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("escaped title missing:\n%s", body)
	}
}

func TestWebProjectFilter(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110})
	writeListing(t, home, "root-b", "root-b", "", Usage{InputTokens: 200, OutputTokens: 20, TotalTokens: 220})
	// writeListing sets the working directory to /tmp/<id>.
	srv := newTestWebServer(t, home)

	code, body := get(t, srv.URL+"/?project=/tmp/root-a")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if !strings.Contains(body, "root-a") {
		t.Errorf("matching session missing:\n%s", body)
	}
	if strings.Contains(body, "root-b") {
		t.Errorf("project filter not applied:\n%s", body)
	}
}
