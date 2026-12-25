package catalog

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestAccountSessionProviderReadsAccountJSON(t *testing.T) {
	store := t.TempDir()
	accountJSON := `{"schema":2,"account":{"openid":"open-1","identity":"appstore:open-1","provider":"appstore","session":{"launch_buffer":"bGF1bmNo","credentials":{"access_token":"access-1","open_id":"open-1","refresh_token":"refresh-1","scope":"snsapi_runtime_pcsdk"}}}}`
	if err := os.WriteFile(filepath.Join(store, "account.json"), []byte(accountJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	provider := AccountSessionProvider(store)
	sess, err := provider.Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sess.OpenID != "open-1" || sess.AccessToken != "access-1" || sess.Provider != "appstore" || sess.LoginBuffer != "bGF1bmNo" {
		t.Fatalf("session = %+v", sess)
	}
}

func TestAccountSessionProviderRejectsMissingOrInvalidMirror(t *testing.T) {
	store := t.TempDir()
	provider := AccountSessionProvider(store)
	if _, err := provider.Session(context.Background()); err == nil {
		t.Fatal("missing account accepted")
	}
	if err := os.WriteFile(filepath.Join(store, "account.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Session(context.Background()); err == nil {
		t.Fatal("invalid account accepted")
	}
}
