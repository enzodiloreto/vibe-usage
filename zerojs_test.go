package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Zero-JavaScript verification. These tests are a hard gate: they fetch real
// rendered pages and inspect the embedded templates and stylesheet for any
// executable script, inline event handler, or JavaScript URL, and they assert
// the Content Security Policy is present. A policy header alone is not
// considered sufficient — the markup itself must be clean.

var (
	scriptTagPattern     = regexp.MustCompile(`(?i)<\s*script\b`)
	eventHandlerPattern  = regexp.MustCompile(`(?i)\son[a-z]+\s*=`)
	javascriptURLPattern = regexp.MustCompile(`(?i)javascript\s*:`)
)

// assertNoJavaScript fails the test if the body contains any executable
// script tag, inline event handler, or JavaScript URL. Web components and
// client-side frameworks are excluded by construction: they require a script
// to register or run, and no script is present (and the CSP forbids one).
func assertNoJavaScript(t *testing.T, what, body string) {
	t.Helper()
	if scriptTagPattern.MatchString(body) {
		t.Errorf("%s contains a <script> tag", what)
	}
	if loc := eventHandlerPattern.FindStringIndex(body); loc != nil {
		end := loc[0] + 40
		if end > len(body) {
			end = len(body)
		}
		t.Errorf("%s contains an inline event handler near %q", what, body[loc[0]:end])
	}
	if javascriptURLPattern.MatchString(body) {
		t.Errorf("%s contains a javascript: URL", what)
	}
}

// zeroJSFixture builds a dashboard server with live sessions and recorded
// history so the index, detail and error pages all render real content.
func zeroJSFixture(t *testing.T) *httptest.Server {
	t.Helper()
	home := t.TempDir()
	historyPath := t.TempDir() + "/history.jsonl"
	now := time.Now()
	writeListingFull(t, home, "root-a", "root-a", "", "Alpha <b>title</b>", Usage{InputTokens: 5000, OutputTokens: 500, TotalTokens: 5500, CachedInputTokens: 2000}, now.UnixMilli())
	writeListingFull(t, home, "child-b", "child-b", "root-a", "Child", Usage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100}, now.UnixMilli())
	for i := 0; i < 3; i++ {
		at := now.Add(-time.Duration(3-i) * time.Hour)
		if _, err := recordHistorySnapshot(historyPath, "", []Session{historyTestSession("root-a", Usage{InputTokens: int64((i + 1) * 1000), TotalTokens: int64((i + 1) * 1000)})}, at); err != nil {
			t.Fatal(err)
		}
	}
	opts := cliOptions{vibeHome: home, history: true, historyPath: historyPath, statePath: t.TempDir() + "/state.json", cost: true, budget: 100}
	srv := httptest.NewServer(mustHandler(t, opts))
	t.Cleanup(srv.Close)
	return srv
}

func mustHandler(t *testing.T, opts cliOptions) http.Handler {
	t.Helper()
	h, err := newHandler(opts, dashboardTestPrices(), "test-prices")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// fetchGet returns the status, headers and body of a GET.
func fetchGet(t *testing.T, url string) (int, http.Header, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(data)
}

func TestRenderedPagesContainNoJavaScript(t *testing.T) {
	srv := zeroJSFixture(t)
	pages := []string{
		"/",
		"/?period=today",
		"/?period=week&group=day",
		"/?group=model",
		"/?group=project",
		"/?sort=cost&dir=desc",
		"/?top=1&page=1",
		"/session/root-a",
		"/session/child-b?period=week",
		"/session/nonexistent",     // 404 error page
		"/?period=bogus&since=zzz", // 400 error page
		"/heatmap",
		"/heatmap?metric=cost",
	}
	for _, page := range pages {
		code, header, body := fetchGet(t, srv.URL+page)
		assertNoJavaScript(t, "GET "+page, body)
		// Every HTML response must carry the CSP.
		csp := header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'none'") {
			t.Errorf("GET %s (status %d) missing script-src 'none' in CSP %q", page, code, csp)
		}
		if !strings.Contains(csp, "object-src 'none'") {
			t.Errorf("GET %s (status %d) missing object-src 'none' in CSP %q", page, code, csp)
		}
	}
}

// TestRenderedPagesAreComplete guards against silent template-execution
// failures. render intentionally ignores ExecuteTemplate errors because the
// status line is already sent, so a template that references a field missing
// from its data struct truncates mid-document while still returning HTTP 200
// and a clean CSP — which the no-JavaScript gate alone cannot detect. Every
// page must render a complete HTML document.
func TestRenderedPagesAreComplete(t *testing.T) {
	srv := zeroJSFixture(t)
	pages := []string{
		"/",
		"/?period=week",
		"/session/root-a",
		"/heatmap",
		"/heatmap?metric=cost",
	}
	for _, page := range pages {
		code, _, body := fetchGet(t, srv.URL+page)
		if code != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", page, code)
			continue
		}
		if !strings.Contains(body, "</html>") {
			tail := body
			if len(tail) > 120 {
				tail = tail[len(tail)-120:]
			}
			t.Errorf("GET %s: truncated HTML document (missing </html>, %d bytes); template execution likely failed partway. tail: %q", page, len(body), tail)
		}
	}
	// The heatmap body only renders after the shared head; its presence proves
	// the whole template executed, not just the layout preamble.
	for _, page := range []string{"/heatmap", "/heatmap?metric=cost"} {
		_, _, body := fetchGet(t, srv.URL+page)
		if !strings.Contains(body, "Daily spending heatmap") {
			t.Errorf("GET %s: missing heatmap body; page did not render past the layout head", page)
		}
	}
}

func TestEmbeddedAssetsContainNoJavaScript(t *testing.T) {
	for _, name := range []string{"web/layout.html", "web/index.html", "web/session.html", "web/heatmap.html", "web/style.css"} {
		data, err := webFS.ReadFile(name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		body := string(data)
		if scriptTagPattern.MatchString(body) {
			t.Errorf("embedded %s contains a <script> tag", name)
		}
		if eventHandlerPattern.MatchString(body) {
			t.Errorf("embedded %s contains an inline event handler", name)
		}
		if javascriptURLPattern.MatchString(body) {
			t.Errorf("embedded %s contains a javascript: URL", name)
		}
	}
}

func TestThemePostAndAuthResponsesCarryCSP(t *testing.T) {
	// Theme POST (the one state-changing endpoint) must also carry the CSP and
	// must not require scripting.
	srv := zeroJSFixture(t)
	resp, err := http.PostForm(srv.URL+"/theme", map[string][]string{"value": {"dark"}, "next": {"/"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'none'") {
		t.Errorf("POST /theme missing CSP: %q", csp)
	}

	// An authenticated server returns 401 without the token; that response must
	// still carry the CSP.
	authOpts := cliOptions{vibeHome: t.TempDir(), authToken: "secret"}
	authSrv := httptest.NewServer(mustHandler(t, authOpts))
	defer authSrv.Close()
	code, header, _ := fetchGet(t, authSrv.URL+"/")
	if code != http.StatusUnauthorized {
		t.Errorf("expected 401 without token, got %d", code)
	}
	if csp := header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'none'") {
		t.Errorf("401 response missing CSP: %q", csp)
	}
}

func TestUserDataIsEscapedNotInterpreted(t *testing.T) {
	// A session title containing HTML/script-like text must be escaped by
	// html/template's contextual escaping, never interpreted as live markup.
	// This is the property that keeps user data out of trusted HTML; a regex
	// cannot distinguish an event-handler attribute from an attribute *value*
	// that merely contains the text " onerror=", so escaping is verified
	// directly here while the blanket no-JavaScript regex gate runs on benign
	// fixtures (TestRenderedPagesContainNoJavaScript).
	home := t.TempDir()
	writeListingFull(t, home, "evil", "evil", "", `<img src=x onerror=alert(1)><script>alert(2)</script>`, Usage{InputTokens: 100, TotalTokens: 100}, time.Now().UnixMilli())
	opts := cliOptions{vibeHome: home}
	srv := httptest.NewServer(mustHandler(t, opts))
	defer srv.Close()

	for _, page := range []string{"/", "/session/evil"} {
		_, _, body := fetchGet(t, srv.URL+page)
		// The raw payload must not appear as live markup.
		if strings.Contains(body, "<script>alert(2)</script>") {
			t.Errorf("%s rendered a raw <script> from the title (escaping failed)", page)
		}
		if strings.Contains(body, "<img src=x onerror=") {
			t.Errorf("%s rendered a raw <img onerror> from the title (escaping failed)", page)
		}
		// The escaped form must be present, proving the data is shown as text.
		if !strings.Contains(body, "&lt;script&gt;") && !strings.Contains(body, "&lt;img") {
			t.Errorf("%s did not show the escaped title; body:\n%s", page, body)
		}
		// No literal script tag may exist anywhere on the page.
		if scriptTagPattern.MatchString(body) {
			t.Errorf("%s contains a literal <script> tag", page)
		}
	}
}
