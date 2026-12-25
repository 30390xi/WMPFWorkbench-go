package account

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"wmpf-lab/session/dumpclient"
)

func TestLoadForServiceUsesOneTimeLease(t *testing.T) {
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
				"identity": "appstore:ow1", "provider": "appstore", "selectionRevision": "rev-1",
				"expiresAt": 200,
				"account": map[string]any{
					"nick_name": "Lease Tester", "state": "online", "openid": "ow1",
					"identity": "appstore:ow1", "provider": "appstore", "device": "default",
					"session": map[string]any{
						"login_buffer": "login-buf", "launch_buffer": "launch-buf", "expire_time": 1700000000,
						"credentials": map[string]any{
							"provider": "appstore", "access_token": "tok", "open_id": "ow1",
							"refresh_token": "ref", "login_type": "WX",
							"scope": "snsapi_login,snsapi_runtime_pcsdk", "expires_in": 7200,
							"cookies": [][]string{{"accesstoken", "tok"}},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := dumpclient.New(dumpclient.Options{BaseURL: server.URL})
	account, err := LoadForService(context.Background(), client, "appstore:ow1")
	if err != nil {
		t.Fatal(err)
	}
	if account.LaunchTicket() != "launch-buf" || account.Identity != "appstore:ow1" {
		t.Fatalf("account=%+v", account)
	}
	if account.Path != "lease:rev-1" {
		t.Fatalf("path=%q, want lease:rev-1", account.Path)
	}
	if account.Pairs["accesstoken"] != "tok" {
		t.Fatalf("pairs=%v", account.Pairs)
	}
	if len(paths) != 2 || paths[0] != "GET /api/ilink/account/launch-lease" || paths[1] != "POST /api/ilink/account/launch-lease/redeem" {
		t.Fatalf("paths=%v", paths)
	}

	if _, err := LoadForService(context.Background(), client, "appstore:other"); err == nil {
		t.Fatal("unselected accountID must be refused")
	}
}
