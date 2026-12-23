package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFetchMistralPrices(t *testing.T) {
	server := newMistralDocsServer(t)
	table, warnings, err := fetchMistralPrices(context.Background(), server.Client(), server.URL+"/inference/pricing.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "broken.md") {
		t.Fatalf("warnings = %v, want only the broken model page", warnings)
	}
	if len(table.Models) != 5 {
		t.Fatalf("got %d model IDs, want 5: %+v", len(table.Models), table.Models)
	}
	wantFlash := Price{Input: 0.21, CachedInput: 0.025, Output: 0.6}
	for _, id := range []string{"test-flash", "test-flash-0", "test-flash-alias"} {
		if got := table.Models[id]; got != wantFlash {
			t.Errorf("price for %s = %+v, want %+v", id, got, wantFlash)
		}
	}
	wantSmall := Price{Input: 0.15, CachedInput: 0.15, Output: 0.6}
	for _, id := range []string{"test-small", "test-small-latest"} {
		if got := table.Models[id]; got != wantSmall {
			t.Errorf("price for %s = %+v, want %+v", id, got, wantSmall)
		}
	}
}

func TestRefreshMistralPricesWritesLoadableFile(t *testing.T) {
	server := newMistralDocsServer(t)
	path := filepath.Join(t.TempDir(), "config", "prices.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old prices"), 0o600); err != nil {
		t.Fatal(err)
	}

	count, warnings, err := refreshMistralPricesWithClient(context.Background(), server.Client(), path, server.URL+"/inference/pricing.md")
	if err != nil {
		t.Fatal(err)
	}
	if count != 5 || len(warnings) != 1 {
		t.Fatalf("count = %d, warnings = %v; want 5 and one warning", count, warnings)
	}
	table, source, loadWarnings, err := loadPrices(path, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(loadWarnings) != 0 {
		t.Fatalf("unexpected load warnings: %v", loadWarnings)
	}
	if source != path {
		t.Errorf("source = %q, want %q", source, path)
	}
	want := Price{Input: 0.21, CachedInput: 0.025, Output: 0.6}
	if got := table.Models["test-flash-0"]; got != want {
		t.Errorf("loaded price = %+v, want %+v", got, want)
	}
	leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".prices-*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("temporary files left behind: %v", leftovers)
	}
}

func TestRefreshMistralPricesFailurePreservesFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "prices.json")
	original := []byte("keep me")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := refreshMistralPricesWithClient(context.Background(), server.Client(), path, server.URL); err == nil {
		t.Fatal("refresh succeeded, want HTTP error")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Errorf("file after failed refresh = %q, want %q", got, original)
	}
}

func TestParseFlagsRefreshPrices(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var stderr bytes.Buffer
	opts, err := parseFlags([]string{"--refresh-prices"}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.refreshPrices {
		t.Error("--refresh-prices did not set refreshPrices")
	}
}

func newMistralDocsServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/inference/pricing.md", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`# Pricing

| Model | Input | Cached input | Output |
| --- | --- | --- | --- |
| [Test Flash](/models/test-flash.md) | $0.21 (0.18€) /M Tokens | $0.025 (0.02€) /M Tokens | $0.6 (0.51€) /M Tokens |
| [Test Small](/models/test-small.md) | $0.15 (0.13€) /M Tokens | - | $0.6 (0.51€) /M Tokens |
| [Broken](/models/broken.md) | $1 (0.85€) /M Tokens | - | $2 (1.7€) /M Tokens |
| [Test Audio](/models/test-audio.md) | $0.004 (0.003€) /Min | - | $0.3 (0.25€) /M Tokens |
| [Test Embedding](/models/test-embedding.md) | $0.1 (0.08€) /M Tokens | - | - |
`))
	})
	mux.HandleFunc("/models/test-flash.md", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`# Test Flash

- **API model IDs:** ` + "`test-flash`, `test-flash-0`" + `
- **Aliases:** ` + "`test-flash-alias`" + `

## Pricing

| Type | USD | EUR | Unit |
| --- | --- | --- | --- |
| Input | $0.21 | 0.18€ | /M Tokens |
| Cached | $0.025 | 0.02€ | /M Tokens |
| Output | $0.6 | 0.51€ | /M Tokens |
`))
	})
	mux.HandleFunc("/models/test-small.md", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`# Test Small

- **API model IDs:** ` + "`test-small`, `test-small-latest`" + `

## Pricing

| Type | USD | EUR | Unit |
| --- | --- | --- | --- |
| Input | $0.15 | 0.13€ | /M Tokens |
| Output | $0.6 | 0.51€ | /M Tokens |
`))
	})
	mux.HandleFunc("/models/broken.md", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "broken", http.StatusInternalServerError)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}
