package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	mistralPricingURL  = "https://docs.mistral.ai/inference/pricing.md"
	maxMistralDocBytes = 4 << 20
)

var (
	mistralModelLinkPattern = regexp.MustCompile(`\[[^\]]*\]\((/models/[^)]+\.md)\)`)
	mistralModelIDPattern   = regexp.MustCompile(`(?m)^[ \t]*-[ \t]+\*\*(?:API model IDs?|Aliases?):\*\*[ \t]*(.+)$`)
	mistralBacktickPattern  = regexp.MustCompile("`([^`]+)`")
	mistralUSDPattern       = regexp.MustCompile(`\$([0-9]+(?:\.[0-9]+)?)`)
)

type mistralModelPage struct {
	url string
}

type mistralModelResult struct {
	page   mistralModelPage
	models map[string]Price
	err    error
}

// fetchMistralPrices downloads Mistral's official pricing index and the linked
// model pages. Only models with both input and output rates denominated per
// million tokens are included; rows without both rates are skipped.
func fetchMistralPrices(ctx context.Context, client *http.Client, pricingURL string) (PriceTable, []string, error) {
	data, err := fetchMistralDocument(ctx, client, pricingURL)
	if err != nil {
		return PriceTable{}, nil, err
	}
	pages, err := parseMistralPricingIndex(data, pricingURL)
	if err != nil {
		return PriceTable{}, nil, err
	}

	jobs := make(chan mistralModelPage)
	results := make(chan mistralModelResult)
	workerCount := 4
	if len(pages) < workerCount {
		workerCount = len(pages)
	}
	var workers sync.WaitGroup
	workers.Add(workerCount)
	for i := 0; i < workerCount; i++ {
		go func() {
			defer workers.Done()
			for page := range jobs {
				result := mistralModelResult{page: page}
				var pageData []byte
				pageData, result.err = fetchMistralDocument(ctx, client, page.url)
				if result.err == nil {
					result.models, result.err = parseMistralModelPage(pageData)
				}
				results <- result
			}
		}()
	}
	go func() {
		for _, page := range pages {
			jobs <- page
		}
		close(jobs)
		workers.Wait()
		close(results)
	}()

	var fetched []mistralModelResult
	for result := range results {
		fetched = append(fetched, result)
	}
	sort.Slice(fetched, func(i, j int) bool { return fetched[i].page.url < fetched[j].page.url })

	table := PriceTable{Models: make(map[string]Price)}
	var warnings []string
	for _, result := range fetched {
		if result.err != nil {
			warnings = append(warnings, fmt.Sprintf("skipped Mistral model page %s: %v", result.page.url, result.err))
			continue
		}
		ids := make([]string, 0, len(result.models))
		for id := range result.models {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			price := result.models[id]
			if existing, ok := table.Models[id]; ok && existing != price {
				return PriceTable{}, nil, fmt.Errorf("conflicting Mistral prices for model ID %q", id)
			}
			table.Models[id] = price
		}
	}
	if len(table.Models) == 0 {
		return PriceTable{}, nil, fmt.Errorf("no Mistral model prices could be fetched: %s", strings.Join(warnings, "; "))
	}
	sort.Strings(warnings)
	return table, warnings, nil
}

func fetchMistralDocument(ctx context.Context, client *http.Client, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request for %s: %w", rawURL, err)
	}
	req.Header.Set("User-Agent", "vibe-usage")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: %s", rawURL, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMistralDocBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rawURL, err)
	}
	if len(data) > maxMistralDocBytes {
		return nil, fmt.Errorf("fetch %s: document exceeds %d bytes", rawURL, maxMistralDocBytes)
	}
	return data, nil
}

func parseMistralPricingIndex(data []byte, pricingURL string) ([]mistralModelPage, error) {
	base, err := url.Parse(pricingURL)
	if err != nil {
		return nil, fmt.Errorf("parse pricing URL %s: %w", pricingURL, err)
	}
	seen := make(map[string]bool)
	var pages []mistralModelPage
	for _, line := range strings.Split(string(data), "\n") {
		cells := markdownCells(line)
		if len(cells) != 4 || !isMistralTokenRate(cells[1]) || !isMistralTokenRate(cells[3]) {
			continue
		}
		match := mistralModelLinkPattern.FindStringSubmatch(cells[0])
		if match == nil {
			continue
		}
		ref, err := url.Parse(match[1])
		if err != nil {
			return nil, fmt.Errorf("parse model link %q: %w", match[1], err)
		}
		pageURL := base.ResolveReference(ref).String()
		if !seen[pageURL] {
			seen[pageURL] = true
			pages = append(pages, mistralModelPage{url: pageURL})
		}
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("no token-priced Mistral models found at %s", pricingURL)
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i].url < pages[j].url })
	return pages, nil
}

func parseMistralModelPage(data []byte) (map[string]Price, error) {
	text := string(data)
	idSet := make(map[string]bool)
	for _, match := range mistralModelIDPattern.FindAllStringSubmatch(text, -1) {
		for _, id := range mistralBacktickPattern.FindAllStringSubmatch(match[1], -1) {
			idSet[id[1]] = true
		}
	}
	if len(idSet) == 0 {
		return nil, fmt.Errorf("no API model IDs or aliases found")
	}

	var price Price
	var haveInput, haveCachedInput, haveOutput bool
	inPricing := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "## ") {
			inPricing = strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(line, "## ")), "Pricing")
			continue
		}
		if !inPricing {
			continue
		}
		cells := markdownCells(line)
		if len(cells) < 2 {
			continue
		}
		label := strings.ToLower(cells[0])
		kind := ""
		switch {
		case strings.HasPrefix(label, "cached"):
			kind = "cached"
		case strings.HasPrefix(label, "input"):
			kind = "input"
		case strings.HasPrefix(label, "output"):
			kind = "output"
		default:
			continue
		}
		if !isMistralTokenRate(label) && !isMistralTokenRate(cells[len(cells)-1]) {
			continue
		}
		match := mistralUSDPattern.FindStringSubmatch(cells[1])
		if match == nil {
			continue
		}
		value, err := strconv.ParseFloat(match[1], 64)
		if err != nil {
			return nil, fmt.Errorf("parse price %q: %w", match[1], err)
		}
		switch kind {
		case "cached":
			price.CachedInput = value
			haveCachedInput = true
		case "input":
			price.Input = value
			haveInput = true
		case "output":
			price.Output = value
			haveOutput = true
		}
	}
	if !haveInput || !haveOutput {
		return nil, fmt.Errorf("no token-based input and output prices found")
	}
	if !haveCachedInput {
		// Mistral lists no separate cached rate for these models. Charge cached
		// tokens at the standard input rate rather than inheriting another model's
		// discount when the generated file is merged over the built-in table.
		price.CachedInput = price.Input
	}

	models := make(map[string]Price, len(idSet))
	for id := range idSet {
		models[id] = price
	}
	return models, nil
}

func markdownCells(line string) []string {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "|") {
		return nil
	}
	parts := strings.Split(strings.Trim(line, "|"), "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func isMistralTokenRate(value string) bool {
	return strings.Contains(strings.ToLower(value), "/m token")
}

func refreshMistralPrices(ctx context.Context, path, pricingURL string) (int, []string, error) {
	client := &http.Client{Timeout: 20 * time.Second}
	return refreshMistralPricesWithClient(ctx, client, path, pricingURL)
}

func refreshMistralPricesWithClient(ctx context.Context, client *http.Client, path, pricingURL string) (int, []string, error) {
	table, warnings, err := fetchMistralPrices(ctx, client, pricingURL)
	if err != nil {
		return 0, warnings, err
	}
	payload := struct {
		Models map[string]Price `json:"models"`
	}{Models: table.Models}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return 0, warnings, fmt.Errorf("encode Mistral prices: %w", err)
	}
	data = append(data, '\n')
	if err := writeMistralPricesFile(path, data); err != nil {
		return 0, warnings, fmt.Errorf("write prices file %s: %w", path, err)
	}
	return len(table.Models), warnings, nil
}

func writeMistralPricesFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".prices-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}
