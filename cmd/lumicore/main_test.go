package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuildRegistryAndCLIHelpers(t *testing.T) {
	reg, err := buildRegistry()
	if err != nil {
		t.Fatalf("buildRegistry failed: %v", err)
	}
	defer reg.Close()

	infos := reg.AllInfo()
	if len(infos) < 2 {
		t.Fatalf("expected built-in fp2 and local2d drivers, got %+v", infos)
	}

	optPath := filepath.Join(t.TempDir(), "options.json")
	if err := os.WriteFile(optPath, []byte(`{"listen_addr":":9000","log_level":"debug","occupancy_cooldown_sec":60,"min_separation_blocks":3.0}`), 0o600); err != nil {
		t.Fatalf("write options failed: %v", err)
	}
	opts := loadOptionsFile(optPath)
	if opts.ListenAddr != ":9000" || opts.LogLevel != "debug" || opts.OccupancyCooldownS != 60 || opts.MinSeparationBlocks != 3.0 {
		t.Fatalf("unexpected loaded options: %+v", opts)
	}
	if empty := loadOptionsFile(filepath.Join(t.TempDir(), "missing.json")); empty.ListenAddr != "" {
		t.Fatalf("expected zero AppOptions for missing file, got %+v", empty)
	}

	if got := firstNonEmpty("", "  ", "hello", "world"); got != "hello" {
		t.Fatalf("firstNonEmpty mismatch: %q", got)
	}
	if got := firstNonEmpty("", " "); got != "" {
		t.Fatalf("expected empty firstNonEmpty, got %q", got)
	}
	if nonZero(5, 10) != 5 || nonZero(0, 10) != 10 {
		t.Fatalf("nonZero mismatch")
	}
	if nonZeroF(2.5, 1.0) != 2.5 || nonZeroF(0, 1.0) != 1.0 {
		t.Fatalf("nonZeroF mismatch")
	}
	if dir := defaultStateDir(); dir == "" {
		t.Fatalf("defaultStateDir returned empty string")
	}
	for _, lvl := range []string{"debug", "info", "warn", "error", ""} {
		if newLogger(lvl) == nil {
			t.Fatalf("newLogger(%q) returned nil", lvl)
		}
	}
}
