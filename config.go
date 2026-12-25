package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// applyConfigFile applies default flag values from a JSON config file.
// Flags set on the command line always win. Unknown keys produce a warning;
// invalid values for known flags are an error. A missing file is fine.
func applyConfigFile(flags *flag.FlagSet, path string, stderr io.Writer) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse config %s: %w", path, err)
	}

	set := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })

	defined := map[string]bool{}
	flags.VisitAll(func(f *flag.Flag) { defined[f.Name] = true })

	var errs []string
	for name, value := range cfg {
		if name == "budgets" {
			// Named budget rules (C1) are parsed separately by loadBudgetRules;
			// they are not scalar flag defaults.
			continue
		}
		if !defined[name] {
			fmt.Fprintf(stderr, "warning: unknown config key %q in %s\n", name, path)
			continue
		}
		if set[name] {
			continue // the command line always wins
		}
		var s string
		switch v := value.(type) {
		case nil:
			continue
		case string:
			s = v
		case bool:
			s = strconv.FormatBool(v)
		case float64:
			s = strconv.FormatFloat(v, 'f', -1, 64)
		default:
			errs = append(errs, fmt.Sprintf("%s: unsupported value type", name))
			continue
		}
		if err := flags.Set(name, s); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("config %s: %s", path, strings.Join(errs, "; "))
	}
	return nil
}
