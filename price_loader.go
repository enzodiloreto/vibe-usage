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

// loadReportPrices loads explicit prices when requested. Otherwise it maintains
// a Mistral cache and overlays the optional custom prices file field-by-field.
func loadReportPrices(opts cliOptions) (PriceTable, string, []string, error) {
	if opts.pricesSet || opts.pricesCachePath == "" {
		return loadPrices(opts.pricesPath, opts.pricesSet)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 20 * time.Second}
	return loadAutomaticPricesWithClient(ctx, client, opts.pricesCachePath, opts.pricesPath, mistralPricingURL, time.Now())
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
