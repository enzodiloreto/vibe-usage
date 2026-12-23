package main

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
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
		`action="/theme"`, "/session/root-a", `content="light dark"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	if strings.Contains(body, "<script") {
		t.Error("dashboard must not contain any JavaScript")
	}
	if strings.Contains(body, "data-theme=") {
		t.Error("data-theme should be absent in system mode")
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
	for _, want := range []string{
		"color-scheme", "prefers-color-scheme: dark", `[data-theme="dark"]`,
		`[data-theme="light"]`, "forced-colors", "row-link", "col-context",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("stylesheet missing %q", want)
		}
	}
}

func TestWebCacheHeaders(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2})
	srv := newTestWebServer(t, home)

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("HTML Cache-Control = %q, want no-store", cc)
	}

	resp, err = http.Get(srv.URL + "/static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("CSS Cache-Control = %q, want no-cache", cc)
	}
}

func TestWebEscapesHTML(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "logs", "session", "unified", "root-a")
	writeTestFile(t, filepath.Join(dir, "listing-summary.json"), `{
		"entry": {"session": {"id": "root-a", "title": "<script>alert(1)</script>", "tokenUsage": {"inputTokens": 1, "outputTokens": 1, "totalTokens": 2}}, "metadata": {}}
	}`)
	srv := newTestWebServer(t, home)

	for _, path := range []string{"/", "/session/root-a"} {
		_, body := get(t, srv.URL+path)
		if strings.Contains(body, "<script>alert(1)</script>") {
			t.Errorf("%s: title was not escaped", path)
		}
		if !strings.Contains(body, "&lt;script&gt;") {
			t.Errorf("%s: escaped title missing:\n%s", path, body)
		}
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

func TestWebSessionDetail(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100, CachedInputTokens: 500})
	writeListing(t, home, "root-b", "root-b", "", Usage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6})
	srv := newTestWebServer(t, home)

	code, body := get(t, srv.URL+"/session/root-a")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	for _, want := range []string{
		"Session details", "Title for root-a", "test-model", "listing-summary.json",
		"Back to dashboard", "1,100", "cache hit rate", "Root session", "Last active",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("detail page missing %q", want)
		}
	}
	if strings.Contains(body, "<script") {
		t.Error("detail page must not contain any JavaScript")
	}

	// The back link preserves the query string.
	_, body = get(t, srv.URL+"/session/root-a?group=model&top=5")
	if !strings.Contains(body, `href="/?group=model&amp;top=5"`) && !strings.Contains(body, `href="/?group=model&top=5"`) {
		t.Errorf("back link should preserve the query string:\n%s", body)
	}

	// Unknown session: 404 with an error banner.
	code, body = get(t, srv.URL+"/session/nope")
	if code != http.StatusNotFound {
		t.Errorf("unknown session status = %d, want 404", code)
	}
	if !strings.Contains(body, "no session matches") {
		t.Errorf("404 error banner missing:\n%s", body)
	}

	// Ambiguous prefix: 400.
	code, _ = get(t, srv.URL+"/session/root")
	if code != http.StatusBadRequest {
		t.Errorf("ambiguous prefix status = %d, want 400", code)
	}
}

func TestWebThemeToggle(t *testing.T) {
	home := t.TempDir()
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2})
	srv := newTestWebServer(t, home)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	getBody := func() string {
		t.Helper()
		resp, err := client.Get(srv.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	// Set dark theme: 303 redirect back plus a cookie.
	resp, err := client.PostForm(srv.URL+"/theme", url.Values{"value": {"dark"}, "next": {"/"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("theme POST status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Errorf("redirect Location = %q, want /", loc)
	}

	html := getBody()
	if !strings.Contains(html, `data-theme="dark"`) {
		t.Errorf(`data-theme="dark" missing`)
	}
	if !strings.Contains(html, `content="dark"`) {
		t.Errorf("color-scheme meta should be dark")
	}

	// Light theme.
	resp, err = client.PostForm(srv.URL+"/theme", url.Values{"value": {"light"}, "next": {"/"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	html = getBody()
	if !strings.Contains(html, `data-theme="light"`) {
		t.Errorf(`data-theme="light" missing`)
	}

	// Back to system: cookie cleared, OS setting applies again.
	resp, err = client.PostForm(srv.URL+"/theme", url.Values{"value": {"system"}, "next": {"/"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	html = getBody()
	if strings.Contains(html, "data-theme=") {
		t.Errorf("data-theme should be absent in system mode")
	}
	if !strings.Contains(html, `content="light dark"`) {
		t.Errorf("color-scheme meta should be 'light dark' in system mode")
	}

	// Invalid theme value is rejected.
	resp, err = client.PostForm(srv.URL+"/theme", url.Values{"value": {"blue"}, "next": {"/"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("invalid theme status = %d, want 400", resp.StatusCode)
	}

	// Open-redirect guard: external next URLs fall back to /.
	resp, err = client.PostForm(srv.URL+"/theme", url.Values{"value": {"light"}, "next": {"https://evil.example"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Errorf("open redirect guard failed, Location = %q", loc)
	}
}
