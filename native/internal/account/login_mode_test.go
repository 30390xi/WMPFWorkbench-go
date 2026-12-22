package account

import (
	"context"
	"testing"
	"wmpfworkbench/internal/config"
)

func TestDumpModeMatchesSharedLoginMode(t *testing.T) {
	for input, want := range map[string]bool{"": true, "dump": true, "weird": true, "legacy": false} {
		cfg := config.New(t.TempDir() + "/config.json")
		if _, err := cfg.Update(context.Background(), map[string]any{"login_mode": input}); err != nil {
			t.Fatal(err)
		}
		if got := dumpMode(cfg); got != want {
			t.Fatalf("dumpMode(login_mode=%q)=%v, want %v", input, got, want)
		}
	}
}
