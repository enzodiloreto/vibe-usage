package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadAutomaticPricesFetchesAndUsesFreshCacheOffline(t *testing.T) {
	server := newMistralDocsServer(t)
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "cache", "mistral-prices.json")
	customPath := filepath.Join(dir, "config", "prices.json")
	now := time.Now()

	table, source, warnings, err := loadAutomaticPricesWithClient(context.Background(), server.Client(), cachePath, customPath, server.URL+"/inference/pricing.md", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "broken.md") {
		t.Fatalf("warnings = %v, want the fixture's broken page warning", warnings)
	}
	if source != cachePath {
		t.Errorf("source = %q, want %q", source, cachePath)
	}
	want := Price{Input: 0.21, CachedInput: 0.025, Output: 0.6}
	if got := table.Models["test-flash"]; got != want {
		t.Errorf("freshly fetched price = %+v, want %+v", got, want)
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("cache was not written: %v", err)
	}

	// The cache is fresh, so this unreachable URL must not be contacted.
	table, source, warnings, err = loadAutomaticPricesWithClient(context.Background(), server.Client(), cachePath, customPath, "http://127.0.0.1:1/unreachable", now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("fresh cache produced warnings: %v", warnings)
	}
	if source != cachePath || table.Models["test-flash"] != want {
		t.Errorf("fresh cache was not reused: source %q, price %+v", source, table.Models["test-flash"])
	}
}

func TestLoadAutomaticPricesRefreshesStaleCache(t *testing.T) {
	server := newMistralDocsServer(t)
	cachePath := filepath.Join(t.TempDir(), "mistral-prices.json")
	writeTestFile(t, cachePath, `{"models":{"test-flash":{"input":99,"output":99,"cached_input":99}}}`)
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	if err := os.Chtimes(cachePath, old, old); err != nil {
		t.Fatal(err)
	}

	table, _, warnings, err := loadAutomaticPricesWithClient(context.Background(), server.Client(), cachePath, "", server.URL+"/inference/pricing.md", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "broken.md") {
		t.Fatalf("warnings = %v, want the fixture's broken page warning", warnings)
	}
	want := Price{Input: 0.21, CachedInput: 0.025, Output: 0.6}
	if got := table.Models["test-flash"]; got != want {
		t.Errorf("refreshed price = %+v, want %+v", got, want)
	}
	info, err := os.Stat(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().After(old) {
		t.Errorf("cache mtime = %s, want newer than %s", info.ModTime(), old)
	}
}

func TestLoadAutomaticPricesOfflineUsesCacheAndCustomOverrides(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "mistral-prices.json")
	customPath := filepath.Join(dir, "custom-prices.json")
	writeTestFile(t, cachePath, `{"models":{
		"test-flash":{"input":0.21,"output":0.6,"cached_input":0.025},
		"test-small":{"input":0.15,"output":0.6,"cached_input":0.15}
	}}`)
	writeTestFile(t, customPath, `{"default":{"input":3},"models":{"test-flash":{"input":9}}}`)
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	if err := os.Chtimes(cachePath, old, old); err != nil {
		t.Fatal(err)
	}

	table, source, warnings, err := loadAutomaticPricesWithClient(context.Background(), server.Client(), cachePath, customPath, server.URL, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "could not refresh Mistral prices") {
		t.Fatalf("warnings = %v, want refresh failure", warnings)
	}
	if source != cachePath+" + "+customPath {
		t.Errorf("source = %q, want cache and custom paths", source)
	}
	wantFlash := Price{Input: 9, CachedInput: 0.025, Output: 0.6}
	if got := table.Models["test-flash"]; got != wantFlash {
		t.Errorf("custom-overridden price = %+v, want %+v", got, wantFlash)
	}
	wantSmall := Price{Input: 0.15, CachedInput: 0.15, Output: 0.6}
	if got := table.Models["test-small"]; got != wantSmall {
		t.Errorf("cached price = %+v, want %+v", got, wantSmall)
	}
	if table.Default.Input != 3 || table.Default.Output != builtInPrices().Default.Output {
		t.Errorf("default = %+v, want custom input and inherited output", table.Default)
	}
}

func TestLoadAutomaticPricesOfflineWithoutCacheUsesBuiltIns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	dir := t.TempDir()
	table, source, warnings, err := loadAutomaticPricesWithClient(context.Background(), server.Client(), filepath.Join(dir, "missing-cache.json"), filepath.Join(dir, "missing-custom.json"), server.URL, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if source != builtInPriceSource {
		t.Errorf("source = %q, want %q", source, builtInPriceSource)
	}
	if table.Default != builtInPrices().Default {
		t.Errorf("default = %+v, want built-in default", table.Default)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "could not refresh Mistral prices") {
		t.Errorf("warnings = %v, want refresh failure", warnings)
	}
}
