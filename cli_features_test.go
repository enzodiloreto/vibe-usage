package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFormatCompact(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{999, "999"},
		{1000, "1K"},
		{1500, "1.5K"},
		{1_000_000, "1M"},
		{187_400_000, "187.4M"},
		{2_500_000_000, "2.5B"},
		{-1500, "-1.5K"},
	}
	for _, tc := range tests {
		if got := formatCompact(tc.in); got != tc.want {
			t.Errorf("formatCompact(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPrintCompact(t *testing.T) {
	since := time.Date(2026, 12, 23, 0, 0, 0, 0, time.Local)
	report := Report{
		Scope:       Scope{Since: &since},
		CostEnabled: true,
		Summary: Summary{
			Sessions: 9, InputTokens: 190_000_000, TotalTokens: 187_400_000,
			CachedInputTokens: 184_300_000, CacheHitRate: 0.97, CostUSD: 12.34,
		},
	}
	var out bytes.Buffer
	if err := printCompact(&out, report); err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(out.String())
	for _, want := range []string{"since 2026-12-23", "9 sessions", "187.4M tok", "$12.34", "97% cache"} {
		if !strings.Contains(line, want) {
			t.Errorf("compact line missing %q: %q", want, line)
		}
	}
	if strings.Contains(line, "\n") {
		t.Errorf("compact output should be a single line: %q", line)
	}

	// Without filters or cost, the line is just the essentials.
	out.Reset()
	report.Scope = Scope{}
	report.CostEnabled = false
	if err := printCompact(&out, report); err != nil {
		t.Fatal(err)
	}
	line = strings.TrimSpace(out.String())
	if strings.HasPrefix(line, "since") || strings.Contains(line, "$") {
		t.Errorf("unexpected scope or cost in plain compact line: %q", line)
	}
	if !strings.HasPrefix(line, "9 sessions") {
		t.Errorf("compact line should start with the session count: %q", line)
	}
}

func TestConfigFile(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	content := `{"cost": true, "top": 20, "interval": "10s", "unknown-key": 1}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	opts, err := parseFlags([]string{"--config", path}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.cost || opts.top != 20 || opts.interval != 10*time.Second {
		t.Errorf("config not applied: cost=%v top=%d interval=%s", opts.cost, opts.top, opts.interval)
	}
	if !strings.Contains(stderr.String(), "unknown config key") {
		t.Errorf("expected unknown-key warning, got %q", stderr.String())
	}

	// The command line always wins over the config file.
	stderr.Reset()
	opts, err = parseFlags([]string{"--config", path, "--top=5"}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if opts.top != 5 {
		t.Errorf("CLI should override config, got top=%d", opts.top)
	}

	// Invalid JSON is an error; a missing file is fine.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := parseFlags([]string{"--config", bad}, &stderr); err == nil {
		t.Error("invalid config should error")
	}
	if _, err := parseFlags([]string{"--config", filepath.Join(dir, "missing.json")}, &stderr); err != nil {
		t.Errorf("missing config should be ignored: %v", err)
	}

	// An invalid value for a known flag is an error.
	badValue := filepath.Join(dir, "badvalue.json")
	if err := os.WriteFile(badValue, []byte(`{"top": "not-a-number"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := parseFlags([]string{"--config", badValue}, &stderr); err == nil {
		t.Error("invalid flag value in config should error")
	}
}

func TestConfigFileDefaultLocation(t *testing.T) {
	t.Setenv("VIBE_HOME", t.TempDir())
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dir := filepath.Join(xdg, "vibe-usage")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"top": 7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	opts, err := parseFlags(nil, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if opts.top != 7 {
		t.Errorf("default config location not honored, top = %d", opts.top)
	}
}

func TestOutputFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("VIBE_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	writeListing(t, home, "root-a", "root-a", "", Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15})

	out := filepath.Join(t.TempDir(), "report.txt")
	var stdout, stderr bytes.Buffer
	code := runMain([]string{"--output", out}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout should be empty when --output is used, got %q", stdout.String())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "Total tokens: 15") {
		t.Errorf("output file missing report:\n%s", data)
	}

	// An unwritable path exits 1.
	stdout.Reset()
	stderr.Reset()
	code = runMain([]string{"--output", filepath.Join(t.TempDir(), "no", "dir", "x.txt")}, &stdout, &stderr)
	if code != 1 {
		t.Errorf("bad output path exit = %d, want 1", code)
	}
}
