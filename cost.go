package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

const (
	// priceStaleAfter is how old a prices file may be before loadPrices warns
	// that the numbers may be out of date.
	priceStaleAfter    = 30 * 24 * time.Hour
	builtInPriceSource = "built-in example prices (edit your prices file to customize)"
)

// Price is a cost in USD per one million tokens. Cached input tokens are
// billed at the CachedInput rate instead of the Input rate.
type Price struct {
	Input       float64 `json:"input"`
	Output      float64 `json:"output"`
	CachedInput float64 `json:"cached_input"`
}

// PriceTable maps model names to prices. Default applies to any model without
// a specific entry.
type PriceTable struct {
	Default Price            `json:"default"`
	Models  map[string]Price `json:"models,omitempty"`
}

// builtInPrices returns the fallback price table. These are illustrative
// example prices, not an authoritative price list; users are expected to
// override them with a prices file.
func builtInPrices() PriceTable {
	return PriceTable{
		Default: Price{Input: 1.5, Output: 7.5, CachedInput: 0.15},
		Models: map[string]Price{
			"mistral-5-0-flash":     {Input: 0.5, Output: 2.0, CachedInput: 0.05},
			"mistral-5-0-nano":      {Input: 0.1, Output: 0.4, CachedInput: 0.01},
			"mistral-large-4-0":     {Input: 1.0, Output: 3.5, CachedInput: 0.1},
			"mistral-medium-latest": {Input: 1.5, Output: 7.5, CachedInput: 0.15},
		},
	}
}

// priceFor returns the price for model, falling back to the default.
func (t PriceTable) priceFor(model string) Price {
	if p, ok := t.Models[model]; ok {
		return p
	}
	return t.Default
}

// costFor computes the cost in USD for a usage record. Cached input tokens are
// part of InputTokens, so they are billed at the cached rate and subtracted
// from the billable input.
func costFor(u Usage, p Price) float64 {
	billableInput := u.InputTokens - u.CachedInputTokens
	if billableInput < 0 {
		billableInput = 0
	}
	return (float64(billableInput)*p.Input +
		float64(u.CachedInputTokens)*p.CachedInput +
		float64(u.OutputTokens)*p.Output) / 1e6
}

// mergePrice overlays the non-zero fields of over onto base. A zero field in a
// prices file means "inherit", so a price cannot be set to zero.
func mergePrice(base, over Price) Price {
	if over.Input != 0 {
		base.Input = over.Input
	}
	if over.Output != 0 {
		base.Output = over.Output
	}
	if over.CachedInput != 0 {
		base.CachedInput = over.CachedInput
	}
	return base
}

// loadPrices loads a price table from path, merged field-wise over the
// built-in example prices. The returned source describes where the prices came
// from, for display. When required is true (the user passed --prices
// explicitly), a missing or invalid file is an error; otherwise it produces a
// warning and the built-in prices are used.
func loadPrices(path string, required bool) (PriceTable, string, []string, error) {
	table := builtInPrices()

	if path == "" {
		if required {
			return table, builtInPriceSource, nil, errors.New("--prices requires a file path")
		}
		return table, builtInPriceSource, []string{"no prices file configured; using " + builtInPriceSource}, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !required {
			return table, builtInPriceSource, []string{
				fmt.Sprintf("no prices file at %s; using %s", path, builtInPriceSource),
			}, nil
		}
		return table, builtInPriceSource, nil, fmt.Errorf("read prices file %s: %w", path, err)
	}

	var override PriceTable
	if err := json.Unmarshal(data, &override); err != nil {
		if !required {
			return table, builtInPriceSource, []string{
				fmt.Sprintf("parse prices file %s: %v; using %s", path, err, builtInPriceSource),
			}, nil
		}
		return table, builtInPriceSource, nil, fmt.Errorf("parse prices file %s: %w", path, err)
	}

	table.Default = mergePrice(table.Default, override.Default)
	for name, p := range override.Models {
		table.Models[name] = mergePrice(table.priceFor(name), p)
	}
	var warnings []string
	if info, err := os.Stat(path); err == nil {
		if age := time.Since(info.ModTime()); age > priceStaleAfter {
			warnings = append(warnings, fmt.Sprintf("prices file %s was last modified %d days ago; verify prices are current", path, int(age.Hours()/24)))
		}
	}
	return table, path, warnings, nil
}
