package account

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"wmpfworkbench/internal/config"
)

func TestLegacySettingsCannotSupplyMissingAccount(t *testing.T) {
	t.Setenv("WXAPKG_REMOTE_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("obsolete login service was contacted")
		w.WriteHeader(http.StatusGone)
	}))
	defer srv.Close()
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	ctx := context.Background()
	if _, err := cfg.Update(ctx, map[string]any{"login_mode": "legacy", "selected_account": "stale", "login_url": srv.URL}); err != nil {
		t.Fatal(err)
	}
	client := New(cfg)
	if key := client.AccountKey(ctx); key != "" {
		t.Fatal("used stale selection", key)
	}
	if _, err := client.Session(ctx); err == nil {
		t.Fatal("missing mirror accepted")
	}
}
