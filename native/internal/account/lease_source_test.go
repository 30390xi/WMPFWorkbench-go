package account

import (
	"context"
	"path/filepath"
	"testing"

	"wmpfworkbench/internal/config"
)

type fakeLeaseSource struct {
	raw   map[string]any
	key   string
	calls int
}

func (f *fakeLeaseSource) LeaseAccount(ctx context.Context) (map[string]any, string, error) {
	f.calls++
	return f.raw, "rev-1", nil
}

func (f *fakeLeaseSource) SelectedAccountKey(ctx context.Context) (string, error) {
	return f.key, nil
}

func (f *fakeLeaseSource) SelectedAccountMeta(ctx context.Context) (string, string, error) {
	return "appstore", f.key, nil
}

func TestSessionUsesLaunchLeaseInsteadOfAccountFile(t *testing.T) {
	raw := map[string]any{
		"nick_name": "Lease Account", "state": "online", "openid": "owLEASE",
		"identity": "appstore:owLEASE", "provider": "appstore", "device": "default",
		"session": map[string]any{
			"login_buffer": "LOGINBUF", "launch_buffer": "LAUNCHBUF",
			"credentials": map[string]any{
				"provider": "appstore", "access_token": "TOK", "open_id": "owLEASE",
				"refresh_token": "REF", "login_type": "WX",
				"scope": "snsapi_login,snsapi_runtime_pcsdk",
			},
		},
	}
	source := &fakeLeaseSource{raw: raw, key: "appstore:owLEASE"}
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	client := New(cfg)
	client.Leases = source

	if key := client.AccountKey(context.Background()); key != "appstore:owLEASE" {
		t.Fatalf("AccountKey = %q, want appstore:owLEASE", key)
	}
	session, err := client.Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if session.SDKToken != "TOK" || session.LoginBuffer != "LAUNCHBUF" {
		t.Fatalf("session=%+v", session)
	}
	if session.Pairs["identity"] != "appstore:owLEASE" || session.Pairs["device_key"] != "default" {
		t.Fatalf("pairs=%v", session.Pairs)
	}
	if source.calls != 1 {
		t.Fatalf("lease redeemed %d times, want 1", source.calls)
	}
	if _, err := client.SessionFor(context.Background(), "appstore:other"); err == nil {
		t.Fatal("unselected accountID must be refused")
	}
}
