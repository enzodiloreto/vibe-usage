package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// webFS bundles the web UI into the binary: no external files, no CDN, no
// JavaScript — just a Go template and a hand-written stylesheet.
//
//go:embed web/index.html web/style.css
var webFS embed.FS

type webServer struct {
	opts        cliOptions
	prices      PriceTable
	priceSource string
	tmpl        *template.Template
	css         []byte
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

type filterValues struct {
	Session  string
	Project  string
	Period   string
	Group    string
	Top      string
	Refresh  string
	Roots    bool
	Archived bool
}

type indexData struct {
	GeneratedAt    string
	VibeHome       string
	Scope          string
	Error          string
	Cards          []card
	Filters        filterValues
	RefreshSeconds int
	Warnings       []string
	Grouping       bool
	GroupLabel     string
	Sessions       []sessionRow
	Groups         []groupRow
	CostEnabled    bool
}

func newHandler(opts cliOptions, prices PriceTable, priceSource string) (http.Handler, error) {
	tmpl, err := template.ParseFS(webFS, "web/index.html")
	if err != nil {
		return nil, fmt.Errorf("parse web template: %w", err)
	}
	css, err := webFS.ReadFile("web/style.css")
	if err != nil {
		return nil, fmt.Errorf("read embedded stylesheet: %w", err)
	}
	ws := &webServer{opts: opts, prices: prices, priceSource: priceSource, tmpl: tmpl, css: css}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", ws.handleIndex)
	mux.HandleFunc("GET /static/style.css", ws.handleCSS)
	return mux, nil
}

// runServer serves the web UI until interrupted. Only --vibe-home, --cost,
// --prices, and --addr apply; the report-output flags are ignored.
func runServer(opts cliOptions, stderr io.Writer) error {
	var prices PriceTable
	priceSource := ""
	if opts.cost {
		var warnings []string
		var err error
		prices, priceSource, warnings, err = loadPrices(opts.pricesPath, opts.pricesSet)
		for _, warning := range warnings {
			fmt.Fprintln(stderr, "warning:", warning)
		}
		if err != nil {
			return err
		}
	}
	handler, err := newHandler(opts, prices, priceSource)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	srv := &http.Server{
		Addr:              opts.addr,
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
	err = srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (ws *webServer) handleCSS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(ws.css)
}

func (ws *webServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filters := filterValues{
		Session:  q.Get("session"),
		Project:  q.Get("project"),
		Period:   q.Get("period"),
		Group:    q.Get("group"),
		Top:      q.Get("top"),
		Refresh:  q.Get("refresh"),
		Roots:    q.Get("roots") == "1",
		Archived: q.Get("archived") == "1",
	}
	switch filters.Period {
	case "", "today", "week":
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

	now := time.Now()
	var since time.Time
	switch filters.Period {
	case "today":
		since = localMidnight(now)
	case "week":
		since = now.Add(-7 * 24 * time.Hour)
	}
	top, err := strconv.Atoi(filters.Top)
	if err != nil || top < 0 {
		top = 0
	}
	refresh, err := strconv.Atoi(filters.Refresh)
	if err != nil || refresh < 0 {
		refresh = 0
	}
	project := filters.Project
	if project != "" {
		if abs, err := filepath.Abs(project); err == nil {
			project = abs
		}
	}

	base := indexData{
		GeneratedAt: now.Format("2006-01-02 15:04:05 MST"),
		VibeHome:    ws.opts.vibeHome,
		Filters:     filters,
	}
	sessions, loadWarnings, err := loadSessions(ws.opts.vibeHome)
	if err != nil {
		base.Error = err.Error()
		ws.render(w, http.StatusInternalServerError, base)
		return
	}
	report, err := buildReport(ws.opts.vibeHome, sessions, loadWarnings, ReportOptions{
		Session:         filters.Session,
		RootsOnly:       filters.Roots,
		Project:         project,
		IncludeArchived: filters.Archived,
		Since:           since,
		Top:             top,
		GroupBy:         filters.Group,
		Cost:            ws.opts.cost,
		Prices:          ws.prices,
		PriceSource:     ws.priceSource,
	}, now)
	if err != nil {
		base.Error = err.Error()
		ws.render(w, http.StatusBadRequest, base)
		return
	}
	ws.render(w, http.StatusOK, buildIndexData(report, filters, project, refresh, now))
}

func (ws *webServer) render(w http.ResponseWriter, status int, data indexData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	// If execution fails the status is already sent; there is nothing
	// useful left to write.
	_ = ws.tmpl.ExecuteTemplate(w, "index.html", data)
}

func buildIndexData(report Report, filters filterValues, project string, refresh int, now time.Time) indexData {
	data := indexData{
		GeneratedAt:    now.Format("2006-01-02 15:04:05 MST"),
		VibeHome:       report.VibeHome,
		Scope:          strings.Join(buildScopeParts(report), ", "),
		Filters:        filters,
		RefreshSeconds: refresh,
		Warnings:       report.Warnings,
		Grouping:       report.Scope.GroupBy != "",
		CostEnabled:    report.CostEnabled,
	}
	data.Filters.Project = project // show the resolved absolute path

	summary := report.Summary
	data.Cards = []card{
		{Label: "Sessions", Value: strconv.Itoa(summary.Sessions), Sub: fmt.Sprintf("%d root, %d subagent", summary.RootSessions, summary.ChildSessions)},
		{Label: "Total tokens", Value: formatInt(summary.TotalTokens)},
		{Label: "Input tokens", Value: formatInt(summary.InputTokens)},
		{Label: "Output tokens", Value: formatInt(summary.OutputTokens)},
	}
	cachedSub := ""
	if summary.InputTokens > 0 {
		cachedSub = fmt.Sprintf("%.1f%% cache hit rate", summary.CacheHitRate*100)
	}
	data.Cards = append(data.Cards,
		card{Label: "Cached input", Value: formatInt(summary.CachedInputTokens), Sub: cachedSub},
		card{Label: "Context tokens", Value: formatInt(summary.ContextTokens), Sub: "current windows"},
	)
	if report.CostEnabled {
		data.Cards = append(data.Cards, card{Label: "Estimated cost", Value: fmt.Sprintf("$%.2f", summary.CostUSD), Sub: report.PriceSource})
	}

	if data.Grouping {
		data.GroupLabel = map[string]string{"model": "Model", "project": "Project", "day": "Day"}[report.Scope.GroupBy]
		data.Groups = buildGroupRows(report)
	} else {
		data.Sessions = buildSessionRows(report)
	}
	return data
}

func buildSessionRows(report Report) []sessionRow {
	maxTotal := maxSessionTotal(report.Sessions)
	rows := make([]sessionRow, 0, len(report.Sessions))
	for _, s := range report.Sessions {
		project := orDash(s.WorkingDirectory)
		row := sessionRow{
			ID:           s.ID,
			IDShort:      truncate(s.ID, 14),
			Title:        orDash(s.Title),
			Status:       orDash(s.Status),
			Model:        orDash(s.Model),
			Project:      project,
			ProjectShort: truncateLeft(project, 40),
			Context:      "-",
			Input:        formatInt(s.Usage.InputTokens),
			Output:       formatInt(s.Usage.OutputTokens),
			Total:        formatInt(s.Usage.TotalTokens),
			Share:        shareOf(s.Usage.TotalTokens, report.Summary.TotalTokens),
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
