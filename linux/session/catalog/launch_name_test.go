package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"wmpf-lab/session/launch"
)

func TestLaunchNameLocalPrecedence(t *testing.T) {
	root := t.TempDir()
	s := NewService(Deps{Roots: []Root{{Label: "profile", Path: root}}, WorkDir: t.TempDir(),
		Session: SessionProviderFunc(func(context.Context) (*launch.Session, error) {
			t.Fatal("local lookup unexpectedly consulted the online account")
			return nil, nil
		})})
	write := func(id string) {
		t.Helper()
		path := filepath.Join(root, "users", "0123456789abcdef0123456789abcdef", "applet", "local", id, "meta.json")
		writeFixtureFile(t, path, []byte(`{"app_name":"本地日历"}`))
		if _, err := s.Local.Rebuild(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	write("wx0000000000000001")
	if id, err := s.ResolveLaunchName(t.Context(), " 本地日历 "); err != nil || id != "wx0000000000000001" {
		t.Fatalf("local exact match: %q %v", id, err)
	}
	write("wx0000000000000002")
	for _, name := range []string{"本地日历", "  "} {
		if id, err := s.ResolveLaunchName(t.Context(), name); id != "" || err == nil {
			t.Fatalf("unexpected resolution for %q: %q %v", name, id, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.ResolveLaunchName(ctx, "其他日历"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled lookup: %v", err)
	}
}

func TestLaunchNameFromLiveCatalog(t *testing.T) {
	item := func(i int, name string, kind, status int) map[string]any {
		return map[string]any{"pkg_name": fmt.Sprintf("wx%016x", i), "game_type": kind, "name": name, "status": status}
	}
	exact := item(1, "日历", 3, 1)
	many := []any{exact}
	for i := 2; i <= 100; i++ {
		many = append(many, item(i, "日历助手", 3, 1))
	}
	many = append(many, item(101, "日历", 3, 1))
	for _, tc := range []struct {
		label string
		rows  []any
		want  string
	}{
		{"exact after recommendation", []any{item(2, "天气", 3, 1), item(3, "日历助手", 3, 1), exact, exact}, ""},
		{"unavailable and games", []any{item(2, "日历", 3, 0), item(3, "日历", 2, 1)}, "未找到"},
		{"related only", []any{item(2, "日历助手", 3, 1), item(3, "天气", 3, 1)}, "未找到"},
		{"ambiguity past limit", many, "多个同名"},
		{"query failure", nil, "查询失败"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.rows == nil {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				card := map[string]any{"cardId": "SearchResult", "data": map[string]any{"itemData": tc.rows}}
				_ = json.NewEncoder(w).Encode(map[string]any{"ret": 0, "data": map[string]any{
					"size": 1, "total": 1, "offset": 0, "components": []any{card},
				}})
			}))
			defer srv.Close()
			online := &OnlineClient{Endpoint: srv.URL, HTTP: srv.Client(), Sessions: SessionProviderFunc(func(context.Context) (*launch.Session, error) {
				return &launch.Session{GUID: "g1", OpenID: "o1", AccessToken: "t1"}, nil
			})}
			s := NewService(Deps{Roots: []Root{{Label: "profile", Path: t.TempDir()}}, WorkDir: t.TempDir(), OnlineClient: online})
			id, err := s.ResolveLaunchName(t.Context(), " 日历 ")
			if tc.want == "" {
				if err != nil || id != "wx0000000000000001" {
					t.Fatalf("exact result: %q %v", id, err)
				}
			} else if id != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %s, got %q %v", tc.want, id, err)
			}
		})
	}
}
