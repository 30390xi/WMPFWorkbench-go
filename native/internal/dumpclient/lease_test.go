package dumpclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAcquireLaunchLeaseRequestsAndRedeemsOnce(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		envelope := func(data any) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "command": "ilink", "version": "1.0.1", "protocol": 1, "data": data,
			})
		}
		switch r.URL.Path {
		case "/api/ilink/account/launch-lease":
			envelope(map[string]any{
				"lease": "tok-1", "identity": "appstore:ow1", "provider": "appstore",
				"selectionRevision": "rev-1", "expiresAt": 100,
			})
		case "/api/ilink/account/launch-lease/redeem":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["token"] != "tok-1" {
				http.Error(w, `{"ok":false,"error":{"code":"invalid_lease"}}`, http.StatusGone)
				return
			}
			envelope(map[string]any{
				"identity": "appstore:ow1", "provider": "appstore",
				"selectionRevision": "rev-1", "expiresAt": 200,
				"account": map[string]any{"openid": "ow1", "identity": "appstore:ow1"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := New(Options{BaseURL: server.URL})
	lease, err := client.RequestLaunchLease(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if lease.Lease != "tok-1" || lease.SelectionRevision != "rev-1" {
		t.Fatalf("lease=%+v", lease)
	}
	ctx, err := client.RedeemLaunchLease(context.Background(), lease.Lease)
	if err != nil {
		t.Fatal(err)
	}
	if ctx.Account["identity"] != "appstore:ow1" || ctx.SelectionRevision != "rev-1" {
		t.Fatalf("context=%+v", ctx)
	}
	if len(paths) != 2 || paths[0] != "GET /api/ilink/account/launch-lease" || paths[1] != "POST /api/ilink/account/launch-lease/redeem" {
		t.Fatalf("paths=%v", paths)
	}
}
