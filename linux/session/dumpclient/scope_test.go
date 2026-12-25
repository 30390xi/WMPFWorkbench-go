package dumpclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSearchScope(t *testing.T) {
	ctx := context.Background()
	if (*Client)(nil).SearchScope(ctx) != "" {
		t.Fatal("nil sidecar enabled cache")
	}
	const rev = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name   string
		change func(*Status)
	}{
		{"valid", nil},
		{"legacy", func(s *Status) { s.SelectionRevision = "" }},
		{"invalid", func(s *Status) { s.SelectionRevision = rev[:31] + "|" }},
		{"missing", func(s *Status) { s.Account = nil }},
		{"hidden", func(s *Status) { s.Account.Provider = "appstore" }},
		{"offline", func(s *Status) { s.Account.Online = false }},
		{"unselected", func(s *Status) { s.Account.Current = false }},
		{"no identity", func(s *Status) { s.Account.Identity = " "; s.Account.OpenID = "old" }},
		{"conflict", func(s *Status) { s.Accounts[0].Identity = "pcmgr:2" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := AccountView{Provider: "pcmgr", Identity: "pcmgr:1", Current: true, Online: true}
			state := Status{Account: &row, Accounts: []AccountView{row}, SelectionRevision: rev}
			want := "selection:" + rev
			if tc.change != nil {
				tc.change(&state)
				want = ""
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/api/ilink/status" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"ok": true, "protocol": 1, "data": state})
			}))
			defer srv.Close()
			if got := New(Options{BaseURL: srv.URL}).SearchScope(ctx); got != want {
				t.Fatalf("scope=%q want %q", got, want)
			}
		})
	}
}
