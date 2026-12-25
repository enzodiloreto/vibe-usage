package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// webFS bundles the web UI into the binary: no external files, no CDN, no
// JavaScript — just Go templates and a hand-written stylesheet.
//
//go:embed web
var webFS embed.FS

const themeCookie = "vibe-theme"

// cspHeader is the Content Security Policy sent on every response. It forbids
// all scripting and plugins outright while preserving the same-origin
// stylesheet and the numeric inline style attributes used for the CSS bars.
// This is defense in depth on top of the zero-JavaScript templates: even if a
// script were somehow injected, the browser would refuse to run it.
const cspHeader = "default-src 'none'; script-src 'none'; object-src 'none'; " +
	"style-src 'self' 'unsafe-inline'; img-src 'self' data:; " +
	"base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// withCSP sets the Content Security Policy on every response, including error
// and authentication responses, so no code path serves HTML without it.
func withCSP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", cspHeader)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

type webServer struct {
	opts          cliOptions
	prices        PriceTable
	priceSource   string
	priceProv     *PriceProvenance
	priceWarnings []string
	// reloadPrices enables per-request, cache-aware price refresh for
	// long-running servers. It is off for handlers built with injected prices
	// (tests) so they never touch the network or disk for prices.
	reloadPrices bool
	priceMu      sync.Mutex
	pricesAt     time.Time
	tmpl         *template.Template
	css          []byte
	recorder     *recorder // managed recorder owned by this process, when --record is set
}

// card is one summary tile on the dashboard.
type card struct {
	Label string
	Value string
	Sub   string
}

type sessionRow struct {
	ID           string
	IDShort      string
	Title        string
	Status       string
	Model        string
	Project      string
	ProjectShort string
	Context      string
	Input        string
	Output       string
	Total        string
	Share        string
	Cost         string
	DetailURL    string
	BarStyle     template.CSS
}

type groupRow struct {
	Key      string
	Sessions string
	Input    string
	Output   string
	Total    string
	Share    string
	Cost     string
	BarStyle template.CSS
}

type childRow struct {
	ID        string
	IDShort   string
	Title     string
	Status    string
	Total     string
	Cost      string
	DetailURL string
}

type trendCol struct {
	Day        string
	DayShort   string
	Total      string
	TotalShort string
	BarStyle   template.CSS
}

type pagerInfo struct {
	Page    int
	Pages   int
	Total   int
	PrevURL string
	NextURL string
}

type filterValues struct {
	Session  string
	Project  string
	Model    string
	Title    string
	Period   string
	Since    string
	Until    string // optional exclusive upper bound (C3 day drill-down)
	Delta    bool
	Group    string
	Top      string
	Refresh  string
	Roots    bool
	Archived bool
}

// periodLink is one bookmarkable quick-period shortcut in the header nav.
type periodLink struct {
	Label  string
	URL    string
	Active bool
}

// activeFilter is one applied filter shown with a removal link.
type activeFilter struct {
	Label     string
	RemoveURL string
}

// trendTableRow is one accessible data-table row mirroring the trend chart.
type trendTableRow struct {
	Day   string
	Value string
}

// breakdownLink is one ranked project/model with a filtered drill-down URL.
type breakdownLink struct {
	Key   string
	Value string
	Share string
	URL   string
}

type indexData struct {
	Title           string
	GeneratedAt     string
	VibeHome        string
	Scope           string
	Error           string
	Cards           []card // deprecated: kept populated; templates use Primary/Secondary
	PrimaryCards    []card
	SecondaryCards  []card
	Filters         filterValues
	RefreshSeconds  int
	Warnings        []string
	Notices         []string
	CardsNote       string
	Grouping        bool
	GroupLabel      string
	Sessions        []sessionRow
	Groups          []groupRow
	CostEnabled     bool
	Theme           string
	ThemeMeta       string
	ThemeAttr       string
	Path            string
	Query           url.Values
	Sort            string
	Dir             string
	Pager           *pagerInfo
	Trend           []trendCol
	HistorySummary  string
	HistoryEnabled  bool
	HistoryRecorded bool
	TrendNote       string
	Budget          *budgetBanner
	Recorder        *recorderBanner

	// Phase 4 hierarchy additions.
	PeriodLabel     string         // active period, human label
	BasisLabel      string         // "Live cumulative" or "Recorded deltas"
	LastSampleLabel string         // last recorded sample, or ""
	PriceSourceFull string         // full pricing source for the details disclosure
	PeriodLinks     []periodLink   // bookmarkable Today/7d/Month/All time
	ActiveFilters   []activeFilter // applied filters with removal links
	AdvancedOpen    bool           // open the advanced <details> on validation errors
	TrendMetric     string         // "tokens" or "cost"
	TrendTable      []trendTableRow
	TopProjects     []breakdownLink
	TopModels       []breakdownLink
	HasInsights     bool
	InsightsPanel   *insightsPanel // Phase 5 derived insights (comparison, forecast, what-ifs)
}

// SortURL builds a dashboard URL that sorts by field, toggling the direction
// when the field is already the active sort. All other filters are preserved.
func (d indexData) SortURL(field string) string {
	q := cloneValues(d.Query)
	dir := defaultDir(field)
	if d.Sort == field {
		if d.Dir == "desc" {
			dir = "asc"
		} else {
			dir = "desc"
		}
	}
	q.Set("sort", field)
	q.Set("dir", dir)
	q.Del("page") // sorting resets pagination
	return "/?" + q.Encode()
}

// SortIndicator returns the arrow shown next to the active sort column.
func (d indexData) SortIndicator(field string) string {
	if d.Sort != field {
		return ""
	}
	if d.Dir == "asc" {
		return "▲"
	}
	return "▼"
}

// AriaSort returns the aria-sort value for a column header so assistive
// technology announces the active sort direction without relying on the visual
// arrow alone.
func (d indexData) AriaSort(field string) string {
	if d.Sort != field {
		return "none"
	}
	if d.Dir == "asc" {
		return "ascending"
	}
	return "descending"
}

// PeriodURL builds a dashboard URL that selects the given quick period while
// preserving every other filter. An empty period means "All time" and also
// clears any stale custom `since` input so switching away from a custom date
// cannot carry a conflicting value.
func (d indexData) PeriodURL(period string) string {
	q := cloneValues(d.Query)
	if period == "" {
		q.Del("period")
	} else {
		q.Set("period", period)
	}
	// Switching to a named period clears any custom since value.
	if period != "custom" {
		q.Del("since")
	}
	q.Del("page")
	return "/?" + q.Encode()
}

// TrendMetricURL builds a dashboard URL that selects the trend metric
// ("tokens" or "cost") while preserving all other filters.
func (d indexData) TrendMetricURL(metric string) string {
	q := cloneValues(d.Query)
	if metric == "tokens" {
		q.Del("trend")
	} else {
		q.Set("trend", metric)
	}
	q.Del("page")
	return "/?" + q.Encode()
}

// TrendMetricActive reports whether the given trend metric is the active one.
func (d indexData) TrendMetricActive(metric string) bool {
	if metric == "tokens" {
		return d.TrendMetric != "cost"
	}
	return d.TrendMetric == metric
}

// filterURL builds a dashboard URL that sets one filter to value (or clears it
// when value is empty) while preserving the other filters, for drill-down links.
func (d indexData) filterURL(key, value string) string {
	q := cloneValues(d.Query)
	if value == "" {
		q.Del(key)
	} else {
		q.Set(key, value)
	}
	q.Del("page")
	return "/?" + q.Encode()
}

// periodLabel returns a human label for the active period filter.
func periodLabel(f filterValues) string {
	switch f.Period {
	case "today":
		return "Today"
	case "week":
		return "Last 7 days"
	case "month":
		return "This month"
	case "custom":
		if f.Since != "" {
			return "Since " + f.Since
		}
		return "Custom period"
	default:
		return "All time"
	}
}

// buildPeriodLinks returns the bookmarkable quick-period shortcuts, marking
// the active one from the current filter period.
func buildPeriodLinks(d indexData) []periodLink {
	defs := []struct {
		label  string
		period string
	}{
		{"Today", "today"},
		{"Last 7 days", "week"},
		{"This month", "month"},
		{"All time", ""},
	}
	links := make([]periodLink, 0, len(defs))
	for _, def := range defs {
		links = append(links, periodLink{
			Label:  def.label,
			URL:    d.PeriodURL(def.period),
			Active: d.Filters.Period == def.period,
		})
	}
	return links
}

// buildActiveFilters lists the applied filters with removal links, so the
// active scope is visible and each filter can be cleared individually.
func buildActiveFilters(d indexData) []activeFilter {
	var out []activeFilter
	remove := func(key string) string {
		q := cloneValues(d.Query)
		q.Del(key)
		q.Del("page")
		return "/?" + q.Encode()
	}
	if d.Filters.Period == "custom" && d.Filters.Since != "" {
		out = append(out, activeFilter{Label: "since " + d.Filters.Since, RemoveURL: remove("since")})
	} else if d.Filters.Period != "" {
		label := map[string]string{"today": "Today", "week": "Last 7 days", "month": "This month"}[d.Filters.Period]
		if label != "" {
			out = append(out, activeFilter{Label: label, RemoveURL: remove("period")})
		}
	}
	if d.Filters.Project != "" {
		out = append(out, activeFilter{Label: "project " + d.Filters.Project, RemoveURL: remove("project")})
	}
	if d.Filters.Model != "" {
		out = append(out, activeFilter{Label: "model " + d.Filters.Model, RemoveURL: remove("model")})
	}
	if d.Filters.Session != "" {
		out = append(out, activeFilter{Label: "session " + d.Filters.Session, RemoveURL: remove("session")})
	}
	if d.Filters.Title != "" {
		out = append(out, activeFilter{Label: "title ~ " + d.Filters.Title, RemoveURL: remove("q")})
	}
	if d.Filters.Group != "" {
		out = append(out, activeFilter{Label: "grouped by " + d.Filters.Group, RemoveURL: remove("group")})
	}
	if d.Filters.Roots {
		out = append(out, activeFilter{Label: "roots only", RemoveURL: remove("roots")})
	}
	if d.Filters.Archived {
		out = append(out, activeFilter{Label: "incl. archived", RemoveURL: remove("archived")})
	}
	if d.Filters.Delta {
		out = append(out, activeFilter{Label: "latest delta", RemoveURL: remove("delta")})
	}
	return out
}

// ExportURL builds an export URL carrying the current filters.
func (d indexData) ExportURL(format string) string {
	q := cloneValues(d.Query)
	q.Set("format", format)
	q.Del("page")
	return "/export?" + q.Encode()
}

type detailRow struct {
	Field string
	Value string
	Link  string
}

type breakdownRow struct {
	Name   string
	Tokens string
	Share  string
}

type sessionData struct {
	Title           string
	Heading         string
	Error           string
	Cards           []card
	Details         []detailRow
	BreakdownRows   []breakdownRow
	CostEnabled     bool
	Theme           string
	ThemeMeta       string
	ThemeAttr       string
	Path            string
	BackURL         string
	Children        []childRow
	RefreshSeconds  int // always 0 on detail pages; required by the shared head template
	Historical      bool
	HistoryFallback bool
	HistorySummary  string
	HistoryScope    string
	HistoryRows     []historyDetailRow
	Notices         []string
	Warnings        []string
}

// requestSpec is the parsed form of a dashboard or export request.
type requestSpec struct {
	filters  filterValues
	options  ReportOptions
	err      error
	refresh  int
	rawQuery string
	query    url.Values
	dir      string
	pageSize int
	page     int
	trend    string // "tokens" (default) or "cost"
}

// newWebServer builds the web server with injected prices. Callers that need
// to configure the server further (runServer) use this directly; tests use
// newHandler for a ready-to-serve handler with fixed prices.
func newWebServer(opts cliOptions, prices PriceTable, priceSource string) (*webServer, error) {
	tmpl, err := template.ParseFS(webFS, "web/layout.html", "web/index.html", "web/session.html", "web/heatmap.html")
	if err != nil {
		return nil, fmt.Errorf("parse web templates: %w", err)
	}
	css, err := webFS.ReadFile("web/style.css")
	if err != nil {
		return nil, fmt.Errorf("read embedded stylesheet: %w", err)
	}
	return &webServer{opts: opts, prices: prices, priceSource: priceSource, tmpl: tmpl, css: css}, nil
}

// handler routes the web UI. Browser GETs and exports are always read-only:
// they never record samples or trigger destructive maintenance.
func (ws *webServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", ws.handleIndex)
	mux.HandleFunc("GET /session/{id}", ws.handleSession)
	mux.HandleFunc("GET /export", ws.handleExport)
	mux.HandleFunc("GET /heatmap", ws.handleHeatmap)
	mux.HandleFunc("POST /theme", ws.handleTheme)
	mux.HandleFunc("GET /static/style.css", ws.handleCSS)
	var handler http.Handler = mux
	if ws.opts.authToken != "" {
		handler = basicAuth(mux, ws.opts.authToken)
	}
	return withCSP(handler)
}

func newHandler(opts cliOptions, prices PriceTable, priceSource string) (http.Handler, error) {
	ws, err := newWebServer(opts, prices, priceSource)
	if err != nil {
		return nil, err
	}
	return ws.handler(), nil
}

// pricesForReport returns the price table for one request. When reloadPrices
// is enabled (the production server), the cache-aware loader runs so prices
// refresh according to the cache TTL without downloading on every poll; a
// failed refresh keeps the last usable table and surfaces a warning. When
// reloadPrices is off (tests with injected prices) the table is returned
// unchanged and never touches the network or disk.
func (ws *webServer) pricesForReport(now time.Time) (PriceTable, string, *PriceProvenance, []string) {
	if !ws.reloadPrices || !ws.opts.cost {
		return ws.prices, ws.priceSource, ws.priceProv, ws.priceWarnings
	}
	ws.priceMu.Lock()
	defer ws.priceMu.Unlock()
	pr, err := loadReportPrices(ws.opts, now)
	if err != nil {
		warn := append([]string(nil), ws.priceWarnings...)
		warn = append(warn, fmt.Sprintf("could not refresh prices: %v; using last usable prices", err))
		return ws.prices, ws.priceSource, ws.priceProv, warn
	}
	ws.prices = pr.Table
	ws.priceSource = pr.Source
	ws.priceWarnings = pr.Warnings
	prov := pr.Provenance
	ws.priceProv = &prov
	return ws.prices, ws.priceSource, ws.priceProv, ws.priceWarnings
}

// prepareOptions loads prices for this request and finalizes the report
// options, returning the pricing warnings to merge into the report.
func (ws *webServer) prepareOptions(spec *requestSpec, now time.Time) []string {
	prices, source, prov, warnings := ws.pricesForReport(now)
	spec.options.Prices = prices
	spec.options.PriceSource = source
	spec.options.PriceProvenance = prov
	spec.options.Budget = ws.opts.budget
	spec.options.BudgetPeriod = ws.opts.budgetPeriod
	spec.options.Cost = ws.opts.cost
	spec.options.HistoryRequired = ws.opts.budget > 0
	return warnings
}

// basicAuth wraps next with HTTP basic authentication. The username is always
// "vibe"; the password must equal token. SHA-256 hashes are compared in
// constant time so the token cannot leak through timing or length.
func basicAuth(next http.Handler, token string) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		got := sha256.Sum256([]byte(pass))
		if !ok || user != "vibe" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="vibe-usage", charset="UTF-8"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// runServer serves the web UI until interrupted. Report-output flags are
// ignored; history flags select historical views, while CLI/watch processes
// remain responsible for recording snapshots unless --record is set.
func runServer(opts cliOptions, stderr io.Writer) error {
	var prices PriceTable
	priceSource := ""
	var priceProv *PriceProvenance
	var priceWarnings []string
	if opts.cost {
		pr, err := loadReportPrices(opts, opts.now())
		for _, warning := range pr.Warnings {
			fmt.Fprintln(stderr, "warning:", warning)
		}
		if err != nil {
			return err
		}
		prices = pr.Table
		priceSource = pr.Source
		priceWarnings = pr.Warnings
		prov := pr.Provenance
		priceProv = &prov
	}
	ws, err := newWebServer(opts, prices, priceSource)
	if err != nil {
		return err
	}
	// Enable cache-aware per-request price refresh and seed provenance and
	// warnings so the dashboard reflects pricing data quality.
	ws.reloadPrices = opts.cost
	ws.priceProv = priceProv
	ws.priceWarnings = priceWarnings
	ws.pricesAt = opts.now()
	handler := ws.handler()

	// Acquire the listener before starting any recorder writes, so a failed
	// bind (port in use) never leaves a recorder running or a partial sample.
	listener, err := net.Listen("tcp", opts.addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", opts.addr, err)
	}

	// Start the managed recorder only after the listener is held and ownership
	// of the history stream is confirmed, preventing duplicate writers.
	if opts.record {
		rec, recErr := newRecorder(opts)
		if recErr != nil {
			_ = listener.Close()
			return recErr
		}
		ws.recorder = rec
		rec.start()
		defer rec.stop()
		fmt.Fprintf(stderr, "Managed recorder sampling every %s into %s\n", opts.interval, opts.historyPath)
	}

	// Catch both Ctrl+C (SIGINT) and SIGTERM so the managed recorder stops
	// cleanly and releases stream ownership on shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	fmt.Fprintf(stderr, "Serving vibe-usage web UI on http://%s (Ctrl+C to stop)\n", opts.addr)
	err = srv.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (ws *webServer) handleCSS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	// Revalidate on every load so stylesheet updates apply immediately
	// instead of being served stale from the browser cache.
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(ws.css)
}

// theme returns the requested color theme: "system", "light", or "dark".
func (ws *webServer) theme(r *http.Request) string {
	cookie, err := r.Cookie(themeCookie)
	if err != nil {
		return "system"
	}
	switch cookie.Value {
	case "light", "dark":
		return cookie.Value
	default:
		return "system"
	}
}

// handleTheme stores the theme choice in a cookie and redirects back to the
// page the form came from. No JavaScript involved.
func (ws *webServer) handleTheme(w http.ResponseWriter, r *http.Request) {
	next := r.FormValue("next")
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = "/" // open-redirect guard
	}
	switch value := r.FormValue("value"); value {
	case "light", "dark":
		http.SetCookie(w, &http.Cookie{
			Name:     themeCookie,
			Value:    value,
			Path:     "/",
			MaxAge:   365 * 24 * 60 * 60,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
	case "system":
		http.SetCookie(w, &http.Cookie{
			Name:     themeCookie,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
	default:
		http.Error(w, "invalid theme value", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

var sessionSortFields = map[string]bool{
	"id": true, "title": true, "status": true, "model": true, "project": true,
	"context": true, "input": true, "output": true, "total": true,
	"cached": true, "share": true, "cost": true,
}

var groupSortFields = map[string]bool{
	"key": true, "sessions": true, "input": true, "output": true,
	"total": true, "cached": true, "share": true, "cost": true,
}

func validSortField(field, groupBy string) bool {
	if field == "" {
		return true
	}
	if groupBy != "" {
		return groupSortFields[field]
	}
	return sessionSortFields[field]
}

// defaultDir returns the natural first-click direction for a sort field:
// ascending for text, descending for numbers.
func defaultDir(field string) string {
	switch field {
	case "id", "title", "status", "model", "project", "key":
		return "asc"
	default:
		return "desc"
	}
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

// parseRequest converts query parameters into filters and report options.
// Invalid existing filters fall back to defaults; invalid custom periods and
// unsupported delta requests return an error for the handler to render. now is
// the handler's single injected clock value, shared with the report build.
func (ws *webServer) parseRequest(r *http.Request, now time.Time) requestSpec {
	q := r.URL.Query()
	spec := requestSpec{rawQuery: r.URL.RawQuery, query: q}
	filters := filterValues{
		Session:  q.Get("session"),
		Project:  q.Get("project"),
		Model:    q.Get("model"),
		Title:    q.Get("q"),
		Period:   q.Get("period"),
		Since:    q.Get("since"),
		Until:    q.Get("until"),
		Delta:    q.Get("delta") == "1",
		Group:    q.Get("group"),
		Top:      q.Get("top"),
		Refresh:  q.Get("refresh"),
		Roots:    q.Get("roots") == "1",
		Archived: q.Get("archived") == "1",
	}
	spec.filters = filters
	switch filters.Period {
	case "", "today", "week", "month", "custom":
	default:
		filters.Period = ""
	}
	switch filters.Group {
	case "", "model", "project", "day":
	default:
		filters.Group = ""
	}
	if filters.Top == "" {
		filters.Top = "0"
	}
	if filters.Refresh == "" {
		filters.Refresh = "0"
	}
	if filters.Project != "" {
		if abs, err := filepath.Abs(filters.Project); err == nil {
			filters.Project = abs
		}
	}
	if filters.Delta && !ws.opts.history {
		spec.err = errors.New("latest delta view requires --history")
		return spec
	}
	if filters.Since != "" {
		if filters.Period != "" && filters.Period != "custom" {
			spec.err = errors.New("use only one of period and since")
			return spec
		}
		filters.Period = "custom"
	}
	if filters.Period == "custom" && filters.Since == "" {
		spec.err = errors.New("custom period requires a since value")
		return spec
	}
	spec.filters = filters

	// Resolve the period against the handler's injected clock so relative
	// periods (today, week, durations) advance on every request while absolute
	// dates and RFC3339 timestamps stay fixed.
	var since time.Time
	switch filters.Period {
	case "today":
		since = localMidnight(now)
	case "week":
		since = now.Add(-7 * 24 * time.Hour)
	case "month":
		since = localMonthStart(now)
	case "custom":
		parsed, err := parseSince(filters.Since, now)
		if err != nil {
			spec.err = err
			return spec
		}
		since = parsed
	}
	pageSize, err := strconv.Atoi(filters.Top)
	if err != nil || pageSize < 0 {
		pageSize = 0
	}
	page, err := strconv.Atoi(q.Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	refresh, err := strconv.Atoi(filters.Refresh)
	if err != nil || refresh < 0 {
		refresh = 0
	}
	sortField := q.Get("sort")
	if !validSortField(sortField, filters.Group) {
		sortField = ""
	}
	dir := q.Get("dir")
	if dir != "asc" && dir != "desc" {
		dir = defaultDir(sortField)
	}
	// Optional exclusive upper bound for exact-day drill-down (C3). It is
	// parsed like `since` (duration, local date, or RFC3339).
	var until *time.Time
	if filters.Until != "" {
		parsed, err := parseSince(filters.Until, now)
		if err != nil {
			spec.err = fmt.Errorf("invalid until value: %w", err)
			return spec
		}
		until = &parsed
	}
	spec.filters = filters
	spec.refresh = refresh
	spec.dir = dir
	spec.pageSize = pageSize
	spec.page = page
	// Trend metric choice: "tokens" (default) or "cost" (requires --cost).
	trend := q.Get("trend")
	if trend != "cost" {
		trend = "tokens"
	}
	if trend == "cost" && !ws.opts.cost {
		trend = "tokens" // cost trend is meaningless without pricing
	}
	spec.trend = trend
	// Prices, price provenance, cost and budget are finalized per request by
	// prepareOptions so a long-running server refreshes prices according to
	// the cache policy and surfaces pricing warnings in each report.
	spec.options = ReportOptions{
		Session:         filters.Session,
		RootsOnly:       filters.Roots,
		Project:         filters.Project,
		Model:           filters.Model,
		TitleQuery:      filters.Title,
		IncludeArchived: filters.Archived,
		Since:           since,
		Until:           until,
		GroupBy:         filters.Group,
		Sort:            sortField,
		Desc:            dir == "desc",
	}
	return spec
}

// loadSessionsForReport loads live sessions and reads, but never appends to,
// the history timeline. CLI runs and --history --watch are the writers; web
// requests are read-only so they cannot steal a CLI delta interval.
//
// readSince bounds the history data read: when non-zero, only records after
// readSince (plus a baseline at or before it) are reconstructed, so a narrow
// period does not scan the whole archive. Headline metadata (total snapshot
// count, first/last record time, migration flag) always reflects the full
// archive via the O(1) sidecar index, so the recorder banner and History
// summary stay accurate. Because the report layer decides whether history can
// answer a period question from len(snapshots), a window too narrow to form
// even one delta falls back to a full read whenever the archive holds two or
// more records, preserving the unwindowed behavior exactly.
func (ws *webServer) loadSessionsForReport(readSince time.Time) ([]Session, []historySnapshot, HistoryInfo, []string, error) {
	sessions, warnings, err := loadSessions(ws.opts.vibeHome)
	if err != nil {
		return nil, nil, HistoryInfo{}, nil, err
	}
	if !ws.opts.history {
		return sessions, nil, HistoryInfo{}, warnings, nil
	}
	if ws.opts.historyPath == "" {
		return nil, nil, HistoryInfo{}, nil, errors.New("history file path is empty")
	}
	absolutePath, err := filepath.Abs(ws.opts.historyPath)
	if err != nil {
		return nil, nil, HistoryInfo{}, nil, fmt.Errorf("resolve history path: %w", err)
	}
	absolutePath = filepath.Clean(absolutePath)

	// Headline metadata in O(1) from the sidecar index, reflecting the full
	// archive even when the data read below is windowed.
	info, err := readHistoryMeta(absolutePath)
	if err != nil {
		return nil, nil, HistoryInfo{}, nil, err
	}

	snapshots, historyWarnings, err := readHistoryTimeline(absolutePath, readSince)
	if err != nil {
		return nil, nil, HistoryInfo{}, nil, err
	}
	if !readSince.IsZero() && info.Snapshots >= 2 && len(snapshots) < 2 {
		// The window is too narrow to form a single delta even though the
		// archive can answer period questions; read fully so the report layer's
		// len-based usability decision matches an unwindowed read.
		snapshots, historyWarnings, err = readHistoryTimeline(absolutePath, time.Time{})
		if err != nil {
			return nil, nil, HistoryInfo{}, nil, err
		}
	}
	warnings = append(warnings, historyWarnings...)
	return sessions, snapshots, info, warnings, nil
}

// readSinceForIndex computes the earliest history timestamp the index page
// needs so one windowed read serves the report, trend, comparison, and
// forecast without scanning the whole archive. It returns the zero time (a
// full read) for the delta view, which needs the latest record pair, and for
// all-time reports, which total the entire archive.
func (ws *webServer) readSinceForIndex(spec *requestSpec, now time.Time) time.Time {
	if spec.filters.Delta {
		return time.Time{}
	}
	since := spec.options.Since
	if since.IsZero() {
		return time.Time{} // all-time report: full read
	}
	earliest := since
	// The equivalent-window comparison also needs the previous window.
	if kind, ok := CompareKindForPeriod(spec.filters.Period); ok {
		if prev := PreviousWindowStart(kind, now); prev.Before(earliest) {
			earliest = prev
		}
	}
	// The forecast's month-to-date needs records back to the start of the month.
	if ws.opts.cost {
		monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		if monthStart.Before(earliest) {
			earliest = monthStart
		}
	}
	// A fixed calendar budget is computed over its own window, which may reach
	// back further than the visible report; read back to the budget window start.
	if ws.opts.budget > 0 && ws.opts.cost {
		switch ws.opts.budgetPeriod {
		case "day", "week", "month":
			start, _, _, _ := budgetWindow(ws.opts.budgetPeriod, now)
			if start.Before(earliest) {
				earliest = start
			}
		}
	}
	return earliest
}

func appendUniqueWarnings(groups ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, group := range groups {
		for _, warning := range group {
			if seen[warning] {
				continue
			}
			seen[warning] = true
			out = append(out, warning)
		}
	}
	return out
}

func (ws *webServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	now := ws.opts.now()
	spec := ws.parseRequest(r, now)
	theme := ws.theme(r)
	base := indexData{
		Title:          "vibe-usage",
		GeneratedAt:    now.Format("2006-01-02 15:04:05 MST"),
		VibeHome:       ws.opts.vibeHome,
		Filters:        spec.filters,
		HistoryEnabled: ws.opts.history,
		Query:          spec.query,
		Sort:           spec.options.Sort,
		Dir:            spec.dir,
		Theme:          theme,
		ThemeMeta:      themeMeta(theme),
		ThemeAttr:      themeAttr(theme),
		Path:           r.URL.RequestURI(),
		PeriodLabel:    periodLabel(spec.filters),
		TrendMetric:    spec.trend,
	}
	base.PeriodLinks = buildPeriodLinks(base)
	base.ActiveFilters = buildActiveFilters(base)
	if spec.err != nil {
		// Show the form with the error and open the advanced panel so the
		// user can correct the conflicting input directly.
		base.AdvancedOpen = true
		base.Error = spec.err.Error()
		ws.render(w, http.StatusBadRequest, "index.html", base)
		return
	}

	priceWarnings := ws.prepareOptions(&spec, now)
	sessions, snapshots, historyInfo, loadWarnings, err := ws.loadSessionsForReport(ws.readSinceForIndex(&spec, now))
	if err != nil {
		base.Error = err.Error()
		ws.render(w, http.StatusInternalServerError, "index.html", base)
		return
	}
	loadWarnings = append(loadWarnings, priceWarnings...)
	report, err := buildReportWithHistory(ws.opts.vibeHome, sessions, snapshots, ws.opts.history, spec.filters.Delta, historyInfo, loadWarnings, spec.options, now)
	if err != nil {
		base.Error = err.Error()
		ws.render(w, http.StatusBadRequest, "index.html", base)
		return
	}
	report.Warnings = dedupeStrings(report.Warnings)
	report.Notices = dedupeStrings(report.Notices)
	data := buildIndexData(report, spec, now)
	data.HistoryEnabled = ws.opts.history
	data.Budget = makeBudgetBanner(report, ws.opts)
	data.Recorder = makeRecorderBanner(ws, historyInfo)
	trend := ws.buildTrend(report, spec, sessions, snapshots, historyInfo, now)
	data.Trend = trend.columns
	data.TrendTable = trend.table
	data.TrendMetric = spec.trend
	if data.TrendMetric == "" {
		data.TrendMetric = "tokens"
	}
	data.Warnings = appendUniqueWarnings(data.Warnings, trend.warnings)
	data.Notices = appendUniqueWarnings(data.Notices, trend.notices)
	if trend.fromHistory {
		data.TrendNote = "Recorded deltas assigned to each interval's ending snapshot; usage before the first snapshot is unavailable."
		if report.History == nil || !report.History.RecordedDeltas {
			data.CardsNote = "Summary cards show live cumulative counters; the trend below uses recorded deltas."
		}
	}
	// Ranked breakdowns with filtered drill-down links.
	data.TopProjects, data.TopModels = buildBreakdowns(report, data)
	data.HasInsights = len(data.TopProjects) > 0 || len(data.TopModels) > 0
	// Derived insights (comparison, forecast, heavy sessions, what-ifs) when
	// pricing is enabled. These are computed from the same report and timeline
	// already loaded for this request, so nothing is re-read from disk.
	if ws.opts.cost {
		// Derived analytics use the report's non-time filters so a project,
		// model, or session filter isolates the forecast and comparison to the
		// same population as the totals (A1/A5).
		var daily []dailySpend
		var analyticsEvents []historyEvent
		if ws.opts.history && len(snapshots) >= 2 {
			analyticsEvents = filteredAnalyticsEvents(sessions, snapshots, spec.options, now)
			daily = dailyCostBucketsFromEvents(snapshots, analyticsEvents, spec.options.Prices, now)
		}
		var dataAge time.Duration
		if historyInfo.LatestAt != nil {
			dataAge = now.Sub(*historyInfo.LatestAt)
		}
		var historyStart time.Time
		if historyInfo.StartedAt != nil {
			historyStart = *historyInfo.StartedAt
		} else if len(snapshots) > 0 {
			historyStart = snapshots[0].RecordedAt
		}
		kind, _ := CompareKindForPeriod(spec.filters.Period)
		report.Insights = buildInsightsFull(report, InsightsOptions{
			Snapshots:    snapshots,
			HistoryStart: historyStart,
			DailyCosts:   daily,
			Now:          now,
			Prices:       spec.options.Prices,
			PriceSource:  spec.options.PriceSource,
			DataAge:      dataAge,
			Budget:       ws.opts.budget,
			CompareKind:  kind,
			Events:       analyticsEvents,
		})
		data.InsightsPanel = buildInsightsPanel(report.Insights, report.CostEnabled)
	}
	// Open the advanced filters panel when it carries a validation error.
	data.AdvancedOpen = spec.err != nil
	data.Theme = theme
	data.ThemeMeta = themeMeta(theme)
	data.ThemeAttr = themeAttr(theme)
	data.Path = r.URL.RequestURI()
	data.Title = "vibe-usage"
	ws.render(w, http.StatusOK, "index.html", data)
}

// handleExport downloads the current filtered report as CSV or JSON. Exports
// always cover the full filtered set, ignoring any row limit.
func (ws *webServer) handleExport(w http.ResponseWriter, r *http.Request) {
	now := ws.opts.now()
	spec := ws.parseRequest(r, now)
	if spec.err != nil {
		http.Error(w, spec.err.Error(), http.StatusBadRequest)
		return
	}

	priceWarnings := ws.prepareOptions(&spec, now)
	sessions, snapshots, historyInfo, loadWarnings, err := ws.loadSessionsForReport(spec.options.Since)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	loadWarnings = append(loadWarnings, priceWarnings...)
	report, err := buildReportWithHistory(ws.opts.vibeHome, sessions, snapshots, ws.opts.history, spec.filters.Delta, historyInfo, loadWarnings, spec.options, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	report.Warnings = dedupeStrings(report.Warnings)

	switch r.URL.Query().Get("format") {
	case "", "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="vibe-usage.csv"`)
		_ = printCSV(w, report)
	case "json":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="vibe-usage.json"`)
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	default:
		http.Error(w, "invalid format: want csv or json", http.StatusBadRequest)
	}
}

// heatmapPageData is the view model for the /heatmap page.
type heatmapPageData struct {
	Title          string
	RefreshSeconds int
	Theme          string
	ThemeMeta      string
	ThemeAttr      string
	Path           string
	BackURL        string
	Error          string
	CostEnabled    bool
	Metric         string
	query          url.Values
	Months         []heatmapMonth
	Table          []heatmapCell
	Legend         []string
	Note           string
}

// MetricURL builds a heatmap URL that selects the metric ("tokens" or "cost")
// while preserving every other filter. It is a method rather than a
// function-valued field because html/template invokes methods with arguments
// but rejects function fields called with arguments, which truncated the page
// mid-render (the error was swallowed by render after the status was sent).
func (d heatmapPageData) MetricURL(metric string) string {
	q := cloneValues(d.query)
	if metric == "tokens" {
		q.Del("metric")
	} else {
		q.Set("metric", metric)
	}
	return "/heatmap?" + q.Encode()
}

// handleHeatmap renders the server-rendered daily spending calendar (C3). It
// reads a bounded recent window (never the whole archive just to paint the
// calendar) and preserves the current filters in every drill-down link.
func (ws *webServer) handleHeatmap(w http.ResponseWriter, r *http.Request) {
	now := ws.opts.now()
	spec := ws.parseRequest(r, now)
	theme := ws.theme(r)
	base := heatmapPageData{
		Title:       "Heatmap · vibe-usage",
		Theme:       theme,
		ThemeMeta:   themeMeta(theme),
		ThemeAttr:   themeAttr(theme),
		Path:        r.URL.RequestURI(),
		BackURL:     backURL(r),
		CostEnabled: ws.opts.cost,
		query:       spec.query,
	}
	if spec.err != nil {
		base.Error = spec.err.Error()
		ws.render(w, http.StatusBadRequest, "heatmap.html", base)
		return
	}
	metric := r.URL.Query().Get("metric")
	if metric != "cost" {
		metric = "tokens"
	}
	if metric == "cost" && !ws.opts.cost {
		metric = "tokens"
	}
	base.Metric = metric

	priceWarnings := ws.prepareOptions(&spec, now)
	// Bound the read to the heatmap range (most recent 26 weeks) plus a
	// baseline, so painting the calendar never scans the entire archive (B1).
	readSince := now.AddDate(0, 0, -7*26-7)
	sessions, snapshots, _, loadWarnings, err := ws.loadSessionsForReport(readSince)
	if err != nil {
		base.Error = err.Error()
		ws.render(w, http.StatusInternalServerError, "heatmap.html", base)
		return
	}
	loadWarnings = append(loadWarnings, priceWarnings...)
	if !ws.opts.history || len(snapshots) < 2 {
		base.Note = "Recorded history with at least two snapshots is required for the heatmap. Start with --history or --serve --record."
		ws.render(w, http.StatusOK, "heatmap.html", base)
		return
	}
	events := filteredAnalyticsEvents(sessions, snapshots, spec.options, now)
	days := buildHeatmapDays(snapshots, events, spec.options.Prices, now, ws.opts.cost)
	// Drill-down restricts to the exact local day with both bounds, preserving
	// every other filter.
	dayURL := func(day time.Time) string {
		q := cloneValues(spec.query)
		q.Del("period")
		q.Set("since", day.Format("2006-01-02"))
		q.Set("until", day.AddDate(0, 0, 1).Format("2006-01-02"))
		q.Del("page")
		return "/?" + q.Encode()
	}
	hm := buildHeatmap(days, now, metric, ws.opts.cost, 26, dayURL)
	base.Months = hm.Months
	base.Table = hm.Table
	base.Legend = hm.Legend
	if hm.Note != "" {
		base.Note = hm.Note
	}
	ws.render(w, http.StatusOK, "heatmap.html", base)
}

func (ws *webServer) handleSession(w http.ResponseWriter, r *http.Request) {
	now := ws.opts.now()
	id := r.PathValue("id")
	spec := ws.parseRequest(r, now)
	theme := ws.theme(r)
	data := sessionData{
		Title:     "Session " + id + " · vibe-usage",
		Heading:   id,
		Theme:     theme,
		ThemeMeta: themeMeta(theme),
		ThemeAttr: themeAttr(theme),
		Path:      r.URL.RequestURI(),
		BackURL:   backURL(r),
	}
	if spec.err != nil {
		data.Error = spec.err.Error()
		ws.render(w, http.StatusBadRequest, "session.html", data)
		return
	}
	priceWarnings := ws.prepareOptions(&spec, now)

	historical := ws.opts.history && historyReportRequested(spec.options, spec.filters.Delta)
	if !historical {
		sessions, _, err := loadSessions(ws.opts.vibeHome)
		if err != nil {
			data.Error = err.Error()
			ws.render(w, http.StatusInternalServerError, "session.html", data)
			return
		}
		data, status := ws.liveSessionData(data, id, sessions, r, spec.options.Prices, spec.options.PriceSource, spec.options.Cost)
		ws.render(w, status, "session.html", data)
		return
	}

	// Detail cards aggregate the selected session, while the table retains
	// day/model/project buckets. Restore the original grouping for the scope
	// label after using day grouping to build those rows.
	originalGroupBy := spec.options.GroupBy
	spec.options.Session = id
	spec.options.GroupBy = "day"
	spec.options.Top = 0
	spec.options.Sort = ""
	spec.options.Desc = false
	sessions, snapshots, historyInfo, loadWarnings, err := ws.loadSessionsForReport(spec.options.Since)
	if err != nil {
		data.Error = err.Error()
		ws.render(w, http.StatusInternalServerError, "session.html", data)
		return
	}
	loadWarnings = append(loadWarnings, priceWarnings...)
	report, err := buildReportWithHistory(ws.opts.vibeHome, sessions, snapshots, ws.opts.history, spec.filters.Delta, historyInfo, loadWarnings, spec.options, now)
	if err != nil {
		data.Error = err.Error()
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "no session matches") {
			status = http.StatusNotFound
		}
		ws.render(w, status, "session.html", data)
		return
	}
	report.Warnings = dedupeStrings(report.Warnings)
	report.Scope.GroupBy = originalGroupBy
	if report.History != nil && report.History.RecordedDeltas {
		var fallback Session
		if matches := matchingSessions(sessions, id); len(matches) == 1 {
			fallback = matches[0]
		}
		data = buildHistoricalSessionData(report, fallback, r, theme, spec.options.Prices)
		ws.render(w, http.StatusOK, "session.html", data)
		return
	}

	// A baseline-only history cannot provide a historical detail view. Keep
	// the live page, but make the fallback and its coverage notice explicit.
	data, status := ws.liveSessionData(data, id, sessions, r, spec.options.Prices, spec.options.PriceSource, spec.options.Cost)
	if status != http.StatusOK {
		ws.render(w, status, "session.html", data)
		return
	}
	data = withHistoryFallback(data, report)
	ws.render(w, http.StatusOK, "session.html", data)
}

// liveSessionData preserves the original session-detail behavior for ordinary
// dashboard views and for an explicitly labeled baseline fallback. Prices are
// the per-request resolved table so cost estimates match the report.
func (ws *webServer) liveSessionData(data sessionData, id string, sessions []Session, r *http.Request, prices PriceTable, priceSource string, costEnabled bool) (sessionData, int) {
	matches := matchingSessions(sessions, id)
	switch {
	case len(matches) == 0:
		data.Error = fmt.Sprintf("no session matches %q", id)
		return data, http.StatusNotFound
	case len(matches) > 1:
		data.Error = fmt.Sprintf("session prefix %q matches %d sessions; use a longer prefix", id, len(matches))
		return data, http.StatusBadRequest
	}

	s := matches[0]
	var costUSD float64
	if costEnabled {
		costUSD = costFor(s.Usage, prices.priceFor(s.Model))
	}
	return buildSessionData(s, sessions, costEnabled, costUSD, priceSource, prices, r, data.Theme), http.StatusOK
}

func (ws *webServer) render(w http.ResponseWriter, status int, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Dynamic data: never let the browser serve a stale page.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	// If execution fails the status is already sent; there is nothing
	// useful left to write.
	_ = ws.tmpl.ExecuteTemplate(w, name, data)
}

func buildIndexData(report Report, spec requestSpec, now time.Time) indexData {
	data := indexData{
		GeneratedAt:     now.Format("2006-01-02 15:04:05 MST"),
		VibeHome:        report.VibeHome,
		Scope:           strings.Join(buildScopeParts(report), ", "),
		Filters:         spec.filters,
		RefreshSeconds:  spec.refresh,
		Warnings:        report.Warnings,
		Notices:         report.Notices,
		Grouping:        report.Scope.GroupBy != "",
		CostEnabled:     report.CostEnabled,
		Query:           spec.query,
		Sort:            spec.options.Sort,
		Dir:             spec.dir,
		HistorySummary:  historySummary(report.History),
		HistoryRecorded: report.History != nil && report.History.RecordedDeltas,
		TrendNote:       "By each session's last-active day; counters are cumulative over session lifetime.",
	}

	// Header hierarchy labels: active period, live/recorded basis, last sample.
	data.PeriodLabel = periodLabel(spec.filters)
	data.BasisLabel = "Live cumulative counters"
	if report.History != nil && report.History.RecordedDeltas {
		data.BasisLabel = "Recorded deltas"
	}
	if report.History != nil && report.History.LatestAt != nil {
		data.LastSampleLabel = report.History.LatestAt.Local().Format("2006-01-02 15:04 MST")
	}
	data.PriceSourceFull = report.PriceSource
	data.PeriodLinks = buildPeriodLinks(data)
	data.ActiveFilters = buildActiveFilters(data)

	summary := report.Summary
	cachedSub := ""
	if summary.InputTokens > 0 {
		cachedSub = fmt.Sprintf("%.1f%% cache hit rate", summary.CacheHitRate*100)
	}
	contextValue := formatInt(summary.ContextTokens)
	contextSub := "current windows"
	if report.History != nil && report.History.RecordedDeltas {
		contextValue = "-"
		contextSub = "not stored in history"
	}
	// Four primary metrics answer the most important question first. With
	// pricing: estimated spend, budget remaining, total tokens, cache hit rate.
	// Without cost data: total tokens, sessions, cache hit rate, input tokens.
	// Input/output split, cached tokens, root/subagent counts and context move
	// to secondary details. A blank amount never implies $0.
	var primary, secondary []card
	if report.CostEnabled {
		spendSub := report.PriceSource
		if report.LifetimeBasis {
			spendSub = "lifetime counters · " + report.PriceSource
		}
		primary = append(primary,
			card{Label: "Estimated spend", Value: fmt.Sprintf("$%.2f", summary.CostUSD), Sub: spendSub},
			card{Label: "Total tokens", Value: formatInt(summary.TotalTokens)},
		)
		if report.Budget != nil && report.Budget.Status == "ok" {
			primary = append(primary, card{Label: "Budget remaining", Value: fmt.Sprintf("$%.2f", report.Budget.Remaining), Sub: fmt.Sprintf("of $%.2f", report.Budget.Budget)})
		} else if report.Budget != nil && report.Budget.Status == "over" {
			primary = append(primary, card{Label: "Over budget by", Value: fmt.Sprintf("$%.2f", report.Budget.Spent-report.Budget.Budget), Sub: fmt.Sprintf("limit $%.2f", report.Budget.Budget)})
		} else {
			primary = append(primary, card{Label: "Sessions", Value: strconv.Itoa(summary.Sessions), Sub: fmt.Sprintf("%d root, %d subagent", summary.RootSessions, summary.ChildSessions)})
		}
		if summary.InputTokens > 0 {
			primary = append(primary, card{Label: "Cache hit rate", Value: fmt.Sprintf("%.1f%%", summary.CacheHitRate*100), Sub: formatInt(summary.CachedInputTokens) + " cached"})
		} else {
			primary = append(primary, card{Label: "Cache hit rate", Value: "–", Sub: "no input tokens"})
		}
		secondary = append(secondary,
			card{Label: "Sessions", Value: strconv.Itoa(summary.Sessions), Sub: fmt.Sprintf("%d root, %d subagent", summary.RootSessions, summary.ChildSessions)},
			card{Label: "Input tokens", Value: formatInt(summary.InputTokens)},
			card{Label: "Output tokens", Value: formatInt(summary.OutputTokens)},
			card{Label: "Cached input", Value: formatInt(summary.CachedInputTokens), Sub: cachedSub},
			card{Label: "Context tokens", Value: contextValue, Sub: contextSub},
		)
	} else {
		primary = append(primary,
			card{Label: "Total tokens", Value: formatInt(summary.TotalTokens)},
			card{Label: "Sessions", Value: strconv.Itoa(summary.Sessions), Sub: fmt.Sprintf("%d root, %d subagent", summary.RootSessions, summary.ChildSessions)},
		)
		if summary.InputTokens > 0 {
			primary = append(primary, card{Label: "Cache hit rate", Value: fmt.Sprintf("%.1f%%", summary.CacheHitRate*100), Sub: formatInt(summary.CachedInputTokens) + " cached"})
		} else {
			primary = append(primary, card{Label: "Cache hit rate", Value: "–", Sub: "no input tokens"})
		}
		primary = append(primary, card{Label: "Input tokens", Value: formatInt(summary.InputTokens)})
		secondary = append(secondary,
			card{Label: "Output tokens", Value: formatInt(summary.OutputTokens)},
			card{Label: "Cached input", Value: formatInt(summary.CachedInputTokens), Sub: cachedSub},
			card{Label: "Context tokens", Value: contextValue, Sub: contextSub},
		)
	}
	data.PrimaryCards = primary
	data.SecondaryCards = secondary
	data.Cards = append(append([]card(nil), primary...), secondary...)

	if data.Grouping {
		data.GroupLabel = map[string]string{"model": "Model", "project": "Project", "day": "Day"}[report.Scope.GroupBy]
		data.Groups = buildGroupRows(report)
	} else {
		rows := report.Sessions
		if spec.pageSize > 0 && len(rows) > spec.pageSize {
			pages := (len(rows) + spec.pageSize - 1) / spec.pageSize
			page := spec.page
			if page < 1 {
				page = 1
			}
			if page > pages {
				page = pages
			}
			start := (page - 1) * spec.pageSize
			end := start + spec.pageSize
			if end > len(rows) {
				end = len(rows)
			}
			data.Pager = buildPager(spec, page, pages, len(rows))
			rows = rows[start:end]
		}
		data.Sessions = buildSessionRows(report, spec.rawQuery, rows)
	}
	return data
}

// buildBreakdowns ranks the leading projects and models for the insights
// section, each with a filtered drill-down link. Ranking is by estimated cost
// when pricing is enabled, otherwise by token volume; shares are of the
// selected total. Inferred (inherited) models stay visibly marked.
func buildBreakdowns(report Report, d indexData) (projects, models []breakdownLink) {
	if len(report.Sessions) == 0 {
		return nil, nil
	}
	const limit = 5
	build := func(groupBy, filterKey string) []breakdownLink {
		groups := buildGroups(report.Sessions, groupBy)
		// Rank by cost when enabled, else by tokens; deterministic tie-break.
		sort.Slice(groups, func(i, j int) bool {
			if report.CostEnabled && groups[i].CostUSD != groups[j].CostUSD {
				return groups[i].CostUSD > groups[j].CostUSD
			}
			if groups[i].Usage.TotalTokens != groups[j].Usage.TotalTokens {
				return groups[i].Usage.TotalTokens > groups[j].Usage.TotalTokens
			}
			return groups[i].Key < groups[j].Key
		})
		inferred := make(map[string]bool)
		for _, s := range report.Sessions {
			if s.ModelInherited {
				inferred[s.Model] = true
			}
		}
		var out []breakdownLink
		for _, g := range groups {
			if len(out) >= limit {
				break
			}
			if g.Key == "(unknown)" || g.Key == "" {
				continue
			}
			var value, share string
			if report.CostEnabled {
				value = fmt.Sprintf("$%.2f", g.CostUSD)
				if report.Summary.CostUSD > 0 {
					share = fmt.Sprintf("%.0f%%", 100*g.CostUSD/report.Summary.CostUSD)
				}
			} else {
				value = formatCompact(g.Usage.TotalTokens) + " tok"
				if report.Summary.TotalTokens > 0 {
					share = fmt.Sprintf("%.0f%%", 100*float64(g.Usage.TotalTokens)/float64(report.Summary.TotalTokens))
				}
			}
			key := g.Key
			if groupBy == "model" && inferred[g.Key] {
				key += " (inferred)"
			}
			out = append(out, breakdownLink{
				Key:   key,
				Value: value,
				Share: share,
				URL:   d.filterURL(filterKey, g.Key),
			})
		}
		return out
	}
	projects = build("project", "project")
	models = build("model", "model")
	return projects, models
}

func buildSessionRows(report Report, rawQuery string, list []Session) []sessionRow {
	maxTotal := maxSessionTotal(report.Sessions)
	rows := make([]sessionRow, 0, len(list))
	for _, s := range list {
		project := orDash(s.WorkingDirectory)
		detailURL := "/session/" + url.PathEscape(s.ID)
		if rawQuery != "" {
			detailURL += "?" + rawQuery
		}
		row := sessionRow{
			ID:           s.ID,
			IDShort:      truncate(s.ID, 14),
			Title:        orDash(s.Title),
			Status:       orDash(s.Status),
			Model:        displayModel(s),
			Project:      project,
			ProjectShort: truncateLeft(project, 40),
			Context:      "-",
			Input:        formatInt(s.Usage.InputTokens),
			Output:       formatInt(s.Usage.OutputTokens),
			Total:        formatInt(s.Usage.TotalTokens),
			Share:        shareOf(s.Usage.TotalTokens, report.Summary.TotalTokens),
			DetailURL:    detailURL,
			BarStyle:     barStyle(s.Usage.TotalTokens, maxTotal),
		}
		if s.Context != nil {
			row.Context = formatInt(s.Context.TotalTokens)
		}
		if report.CostEnabled {
			row.Cost = fmt.Sprintf("$%.2f", s.CostUSD)
		}
		rows = append(rows, row)
	}
	return rows
}

func buildGroupRows(report Report) []groupRow {
	var maxTotal int64
	for _, g := range report.Groups {
		if g.Usage.TotalTokens > maxTotal {
			maxTotal = g.Usage.TotalTokens
		}
	}
	rows := make([]groupRow, 0, len(report.Groups))
	for _, g := range report.Groups {
		row := groupRow{
			Key:      g.Key,
			Sessions: strconv.Itoa(g.Sessions),
			Input:    formatInt(g.Usage.InputTokens),
			Output:   formatInt(g.Usage.OutputTokens),
			Total:    formatInt(g.Usage.TotalTokens),
			Share:    shareOf(g.Usage.TotalTokens, report.Summary.TotalTokens),
			BarStyle: barStyle(g.Usage.TotalTokens, maxTotal),
		}
		if report.CostEnabled {
			row.Cost = fmt.Sprintf("$%.2f", g.CostUSD)
		}
		rows = append(rows, row)
	}
	return rows
}

func buildSessionData(s Session, all []Session, costEnabled bool, costUSD float64, priceSource string, prices PriceTable, r *http.Request, theme string) sessionData {
	heading := s.Title
	if heading == "" {
		heading = s.ID
	}
	data := sessionData{
		Title:       heading + " · vibe-usage",
		Heading:     heading,
		Theme:       theme,
		ThemeMeta:   themeMeta(theme),
		ThemeAttr:   themeAttr(theme),
		Path:        r.URL.RequestURI(),
		BackURL:     backURL(r),
		CostEnabled: costEnabled,
	}

	cachedSub := ""
	if s.Usage.InputTokens > 0 {
		hitRate := float64(s.Usage.CachedInputTokens) / float64(s.Usage.InputTokens)
		cachedSub = fmt.Sprintf("%.1f%% cache hit rate", hitRate*100)
	}
	data.Cards = []card{
		{Label: "Total tokens", Value: formatInt(s.Usage.TotalTokens)},
		{Label: "Input tokens", Value: formatInt(s.Usage.InputTokens)},
		{Label: "Output tokens", Value: formatInt(s.Usage.OutputTokens)},
		{Label: "Cached input", Value: formatInt(s.Usage.CachedInputTokens), Sub: cachedSub},
	}
	if s.Context != nil {
		data.Cards = append(data.Cards, card{Label: "Context tokens", Value: formatInt(s.Context.TotalTokens), Sub: "current window"})
	}
	if costEnabled {
		data.Cards = append(data.Cards, card{Label: "Estimated cost", Value: fmt.Sprintf("$%.2f", costUSD), Sub: priceSource})
	}

	data.Details = []detailRow{
		{Field: "Session ID", Value: s.ID},
		{Field: "Title", Value: orDash(s.Title)},
		{Field: "Status", Value: orDash(s.Status)},
		{Field: "Model", Value: displayModel(s)},
		{Field: "Project", Value: orDash(s.WorkingDirectory)},
		{Field: "Root session", Value: orDash(s.RootID), Link: rootLink(s, r.URL.RawQuery)},
		{Field: "Parent session", Value: orDash(s.ParentID), Link: sessionLink(s.ParentID, r.URL.RawQuery)},
		{Field: "Created", Value: formatTime(s.CreatedAt)},
		{Field: "Last active", Value: formatTime(s.LastActive)},
		{Field: "Source file", Value: s.Source},
		{Field: "Archived", Value: yesNo(s.Archived)},
	}

	if s.ContextBreakdown != nil {
		b := s.ContextBreakdown
		total := b.System + b.Tools + b.Skills + b.Conversation
		data.BreakdownRows = []breakdownRow{
			{Name: "system", Tokens: formatInt(b.System), Share: shareOf(b.System, total)},
			{Name: "tools", Tokens: formatInt(b.Tools), Share: shareOf(b.Tools, total)},
			{Name: "skills", Tokens: formatInt(b.Skills), Share: shareOf(b.Skills, total)},
			{Name: "conversation", Tokens: formatInt(b.Conversation), Share: shareOf(b.Conversation, total)},
		}
	}

	var children []Session
	for _, other := range all {
		if other.ID != s.ID && other.ParentID == s.ID {
			children = append(children, other)
		}
	}
	if len(children) > 0 {
		sortSessions(children, "total", true)
		data.Children = buildChildRows(children, costEnabled, prices, r.URL.RawQuery)
	}
	return data
}

// backURL points back to the dashboard, preserving the current query string
// so filtered views survive the round trip to a detail page and back.
func backURL(r *http.Request) string {
	if r.URL.RawQuery != "" {
		return "/?" + r.URL.RawQuery
	}
	return "/"
}

func themeMeta(theme string) string {
	if theme == "system" {
		return "light dark"
	}
	return theme
}

func themeAttr(theme string) string {
	if theme == "system" {
		return ""
	}
	return theme
}

func formatTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05 MST")
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func maxSessionTotal(sessions []Session) int64 {
	var max int64
	for _, s := range sessions {
		if s.Usage.TotalTokens > max {
			max = s.Usage.TotalTokens
		}
	}
	return max
}

// barStyle returns the inline width for a CSS bar. The value is generated
// here from numbers only, so marking it as safe CSS cannot inject anything.
func barStyle(value, max int64) template.CSS {
	if max <= 0 || value <= 0 {
		return ""
	}
	return template.CSS(fmt.Sprintf("width:%.2f%%", 100*float64(value)/float64(max)))
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// sessionLink builds a detail-page URL, preserving the dashboard query.
func sessionLink(id, rawQuery string) string {
	if id == "" {
		return ""
	}
	link := "/session/" + url.PathEscape(id)
	if rawQuery != "" {
		link += "?" + rawQuery
	}
	return link
}

func rootLink(s Session, rawQuery string) string {
	if s.RootID == "" || s.RootID == s.ID {
		return ""
	}
	return sessionLink(s.RootID, rawQuery)
}

func buildChildRows(children []Session, costEnabled bool, prices PriceTable, rawQuery string) []childRow {
	rows := make([]childRow, 0, len(children))
	for _, c := range children {
		row := childRow{
			ID:        c.ID,
			IDShort:   truncate(c.ID, 14),
			Title:     orDash(c.Title),
			Status:    orDash(c.Status),
			Total:     formatInt(c.Usage.TotalTokens),
			DetailURL: sessionLink(c.ID, rawQuery),
		}
		if costEnabled {
			row.Cost = fmt.Sprintf("$%.2f", costFor(c.Usage, prices.priceFor(c.Model)))
		}
		rows = append(rows, row)
	}
	return rows
}

func buildPager(spec requestSpec, page, pages, total int) *pagerInfo {
	p := &pagerInfo{Page: page, Pages: pages, Total: total}
	if page > 1 {
		q := cloneValues(spec.query)
		q.Set("page", strconv.Itoa(page-1))
		p.PrevURL = "/?" + q.Encode()
	}
	if page < pages {
		q := cloneValues(spec.query)
		q.Set("page", strconv.Itoa(page+1))
		p.NextURL = "/?" + q.Encode()
	}
	return p
}

type trendResult struct {
	columns     []trendCol
	table       []trendTableRow
	warnings    []string
	notices     []string
	fromHistory bool
}

// buildTrend returns the daily trend for the dashboard. History-enabled
// servers use recorded deltas; warnings and informational notices stay
// separate so expected coverage limits do not trigger strict mode.
func (ws *webServer) buildTrend(main Report, spec requestSpec, sessions []Session, snapshots []historySnapshot, info HistoryInfo, now time.Time) trendResult {
	metric := spec.trend
	if metric == "" {
		metric = "tokens"
	}
	if spec.filters.Group == "day" {
		if ws.opts.history && len(snapshots) >= 2 && main.History != nil && main.History.RecordedDeltas {
			return trendResult{columns: buildTrendCols(main, metric), table: buildTrendTable(main, metric), fromHistory: true}
		}
		return trendResult{columns: buildTrendCols(main, metric), table: buildTrendTable(main, metric)}
	}
	options := spec.options
	options.GroupBy = "day"
	options.Sort = ""
	options.Desc = false
	if ws.opts.history {
		options.Top = 0
		if len(snapshots) >= 2 {
			trendReport, err := buildHistoryReport(ws.opts.vibeHome, sessions, snapshots, spec.filters.Delta, info, nil, options, now)
			if err == nil {
				return trendResult{columns: buildTrendCols(trendReport, metric), table: buildTrendTable(trendReport, metric), warnings: trendReport.Warnings, notices: trendReport.Notices, fromHistory: true}
			}
			return trendResult{warnings: []string{fmt.Sprintf("history trend unavailable: %v", err)}}
		}
		trendReport, err := buildReport(ws.opts.vibeHome, sessions, nil, options, now)
		if err != nil {
			return trendResult{notices: []string{historyBaselineNotice(info)}}
		}
		return trendResult{columns: buildTrendCols(trendReport, metric), table: buildTrendTable(trendReport, metric), notices: []string{historyBaselineNotice(info)}}
	}
	trendReport, err := buildReport(ws.opts.vibeHome, sessions, nil, options, now)
	if err != nil {
		return trendResult{}
	}
	return trendResult{columns: buildTrendCols(trendReport, metric), table: buildTrendTable(trendReport, metric)}
}

// trendValue extracts the per-day value for the chosen metric and reports
// whether the day has measured data (distinct from a measured zero).
func trendValue(g Group, metric string) (value float64, text, short string, measured bool) {
	if metric == "cost" {
		// Cost is only meaningful when pricing is enabled; a zero cost with
		// tokens present is a measured zero, not missing data.
		measured = g.Usage.TotalTokens > 0 || g.CostUSD != 0
		return g.CostUSD, fmt.Sprintf("$%.2f", g.CostUSD), fmt.Sprintf("$%.2f", g.CostUSD), measured
	}
	measured = g.Usage.TotalTokens > 0
	return float64(g.Usage.TotalTokens), formatInt(g.Usage.TotalTokens), formatCompact(g.Usage.TotalTokens), measured
}

func buildTrendCols(report Report, metric string) []trendCol {
	groups := append([]Group(nil), report.Groups...)
	sort.Slice(groups, func(i, j int) bool { return groups[i].Key < groups[j].Key })
	var max float64
	for _, g := range groups {
		v, _, _, _ := trendValue(g, metric)
		if v > max {
			max = v
		}
	}
	cols := make([]trendCol, 0, len(groups))
	for _, g := range groups {
		if g.Key == "(unknown)" {
			continue // undated sessions have no place on a day axis
		}
		v, text, short, measured := trendValue(g, metric)
		pct := 0.0
		if max > 0 && v > 0 {
			pct = 100 * v / max
			if pct < 2 {
				pct = 2 // keep tiny days visible
			}
		}
		if !measured {
			short = "–" // missing data, distinct from a measured zero
		}
		cols = append(cols, trendCol{
			Day:        g.Key,
			DayShort:   dayShort(g.Key),
			Total:      text,
			TotalShort: short,
			BarStyle:   template.CSS(fmt.Sprintf("height:%.1f%%", pct)),
		})
	}
	return cols
}

// buildTrendTable mirrors the trend chart as an accessible data table so the
// values are available to screen readers and when CSS bars are unavailable.
func buildTrendTable(report Report, metric string) []trendTableRow {
	groups := append([]Group(nil), report.Groups...)
	sort.Slice(groups, func(i, j int) bool { return groups[i].Key < groups[j].Key })
	rows := make([]trendTableRow, 0, len(groups))
	for _, g := range groups {
		if g.Key == "(unknown)" {
			continue
		}
		_, text, _, measured := trendValue(g, metric)
		if !measured {
			text = "no data"
		}
		rows = append(rows, trendTableRow{Day: g.Key, Value: text})
	}
	return rows
}

func dayShort(key string) string {
	if len(key) >= 10 {
		return key[5:] // 2026-12-23 → 12-23
	}
	return key
}
