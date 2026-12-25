package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// mistralPriceCacheTTL controls how often --cost checks Mistral for updated
// prices. A fresh cache is used without network access.
const mistralPriceCacheTTL = 24 * time.Hour

// PriceProvenance describes where the rates behind a cost estimate came from,
// so custom, cached, inferred, missing and illustrative rates stay visible
// instead of being presented as authoritative.
type PriceProvenance struct {
	Source       string     `json:"source"`
	CustomFiles  []string   `json:"custom_files,omitempty"`
	CacheFile    string     `json:"cache_file,omitempty"`
	Illustrative bool       `json:"illustrative,omitempty"` // built-in example rates in effect
	Stale        bool       `json:"stale,omitempty"`        // a source exceeded the stale threshold
	RefreshedAt  *time.Time `json:"refreshed_at,omitempty"`
}

// priceReport bundles a price table with its source description, warnings and
// provenance for one report. The table is immutable within the report.
type priceReport struct {
	Table      PriceTable
	Source     string
	Warnings   []string
	Provenance PriceProvenance
}

// loadReportPrices loads explicit prices when requested. Otherwise it maintains
// a Mistral cache and overlays the optional custom prices file field-by-field.
// now is the single injected clock value for the report; the managed cache is
// refreshed only when it exceeds the cache TTL, never on every poll.
func loadReportPrices(opts cliOptions, now time.Time) (priceReport, error) {
	if opts.pricesSet || opts.pricesCachePath == "" {
		table, source, warnings, err := loadPrices(opts.pricesPath, opts.pricesSet)
		prov := PriceProvenance{Source: source, Illustrative: source == builtInPriceSource}
		if opts.pricesSet && opts.pricesPath != "" {
			prov.CustomFiles = []string{opts.pricesPath}
			prov.Illustrative = false
		}
		for _, w := range warnings {
			if strings.Contains(w, "last modified") {
				prov.Stale = true
			}
		}
		return priceReport{Table: table, Source: source, Warnings: warnings, Provenance: prov}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 20 * time.Second}
	table, source, warnings, err := loadAutomaticPricesWithClient(ctx, client, opts.pricesCachePath, opts.pricesPath, mistralPricingURL, now)
	prov := PriceProvenance{Source: source}
	if source == builtInPriceSource {
		prov.Illustrative = true
	}
	for _, w := range warnings {
		if strings.Contains(w, "last modified") || strings.Contains(w, "could not refresh") {
			prov.Stale = true
		}
	}
	// Attribute the source paths to cache vs custom for provenance display.
	for _, part := range strings.Split(source, " + ") {
		switch part {
		case opts.pricesCachePath:
			prov.CacheFile = part
		case builtInPriceSource:
			// already flagged illustrative
		default:
			if part != "" {
				prov.CustomFiles = append(prov.CustomFiles, part)
			}
		}
	}
	if info, statErr := os.Stat(opts.pricesCachePath); statErr == nil && source != builtInPriceSource {
		mt := info.ModTime()
		prov.RefreshedAt = &mt
	}
	return priceReport{Table: table, Source: source, Warnings: warnings, Provenance: prov}, err
}

func loadAutomaticPricesWithClient(ctx context.Context, client *http.Client, cachePath, customPath, pricingURL string, now time.Time) (PriceTable, string, []string, error) {
	table := builtInPrices()
	var warnings []string
	var sources []string

	if cachePath != "" {
		cacheOverride, cacheModTime, cacheErr := readPriceOverride(cachePath)
		cacheStale := cacheErr != nil || now.Sub(cacheModTime) >= mistralPriceCacheTTL
		if cacheStale {
			_, refreshWarnings, err := refreshMistralPricesWithClient(ctx, client, cachePath, pricingURL)
			warnings = append(warnings, refreshWarnings...)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("could not refresh Mistral prices: %v; using available local prices", err))
			} else {
				cacheOverride, cacheModTime, cacheErr = readPriceOverride(cachePath)
			}
		}
		if cacheErr == nil {
			table = mergePriceTable(table, cacheOverride)
			sources = append(sources, cachePath)
			warnings = append(warnings, priceAgeWarnings(cachePath, cacheModTime, now)...)
		} else if !errors.Is(cacheErr, os.ErrNotExist) {
			warnings = append(warnings, fmt.Sprintf("%v; using other price sources", cacheErr))
		}
	}

	if customPath != "" && customPath != cachePath {
		customOverride, customModTime, err := readPriceOverride(customPath)
		switch {
		case err == nil:
			table = mergePriceTable(table, customOverride)
			sources = append(sources, customPath)
			warnings = append(warnings, priceAgeWarnings(customPath, customModTime, now)...)
		case !errors.Is(err, os.ErrNotExist):
			warnings = append(warnings, fmt.Sprintf("%v; using other price sources", err))
		}
	}

	if len(sources) == 0 {
		sources = append(sources, builtInPriceSource)
	}
	return table, strings.Join(sources, " + "), warnings, nil
}

func readPriceOverride(path string) (PriceTable, time.Time, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return PriceTable{}, time.Time{}, fmt.Errorf("read prices file %s: %w", path, err)
	}
	var override PriceTable
	if err := json.Unmarshal(data, &override); err != nil {
		return PriceTable{}, time.Time{}, fmt.Errorf("parse prices file %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return PriceTable{}, time.Time{}, fmt.Errorf("read prices file %s: %w", path, err)
	}
	return override, info.ModTime(), nil
}

func mergePriceTable(base, override PriceTable) PriceTable {
	base.Default = mergePrice(base.Default, override.Default)
	if base.Models == nil {
		base.Models = make(map[string]Price)
	}
	for name, price := range override.Models {
		base.Models[name] = mergePrice(base.priceFor(name), price)
	}
	return base
}

func priceAgeWarnings(path string, modTime, now time.Time) []string {
	if age := now.Sub(modTime); age > priceStaleAfter {
		return []string{fmt.Sprintf("prices file %s was last modified %d days ago; verify prices are current", path, int(age.Hours()/24))}
	}
	return nil
}
