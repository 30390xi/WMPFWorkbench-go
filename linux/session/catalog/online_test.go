package catalog

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wmpf-lab/session/launch"
)

func TestOnlineClientSearchViaHTTPTest(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("method=%s want POST", r.Method)
		}
		if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
			t.Errorf("Content-Type=%q", got)
		}
		if got := r.Header.Get("Origin"); got != "https://pc.yyb.qq.com" {
			t.Errorf("Origin=%q", got)
		}
		if !strings.Contains(r.Header.Get("Cookie"), "openid=o-test-123") {
			t.Errorf("Cookie missing openid: %q", r.Header.Get("Cookie"))
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("bad JSON request: %v", err)
		}
		head := asMap(req["head"])
		auth := asMap(head["authInfo"])
		if auth["weixinOpenId"] != "o-test-123" || auth["weixinAccessToken"] != "yyb-ordinary-token" {
			t.Errorf("unexpected authInfo: %+v", auth)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret": 0,
			"data": map[string]any{
				"offset": 0,
				"size":   3,
				"total":  9,
				"components": []any{
					map[string]any{
						"cardId": "SearchResult",
						"data": map[string]any{
							"itemData": []any{
								// Non-mini-program Android APK must be filtered out.
								map[string]any{"pkg_name": "com.example.android", "game_type": 1, "name": "记账安卓版", "status": "1"},
								// Mini-program (game_type=3)
								map[string]any{"pkg_name": "wx141bfb9b73c970a9", "game_type": 3, "name": "极简记账", "status": "1", "icon": "https://img.example/1.png", "editor_intro": "轻松记账"},
								// Duplicate appid must be deduplicated.
								map[string]any{"pkg_name": "wx141bfb9b73c970a9", "game_type": 3, "name": "极简记账重复", "status": "1"},
								// Mini-game (game_type=2)
								map[string]any{"pkg_name": "wxabcdef0123456789", "game_type": 2, "name": "推荐小游戏", "status": "0"},
							},
						},
					},
					map[string]any{"cardId": "OtherCard", "data": map[string]any{"itemData": []any{}}},
				},
			},
		})
	}))
	defer srv.Close()

	sess := &launch.Session{
		GUID:        "guid-test-1",
		OpenID:      "o-test-123",
		AccessToken: "wxapp-pcsdk-token", // distinct from ordinary cookie accesstoken
		Cookie:      "guid=guid-test-1; openid=o-test-123; accesstoken=yyb-ordinary-token",
	}
	client := &OnlineClient{
		Sessions: SessionProviderFunc(func(context.Context) (*launch.Session, error) { return sess, nil }),
		HTTP:     srv.Client(),
		Endpoint: srv.URL,
	}

	got, err := client.Search(context.Background(), "记账", 10)
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits=%d want 1", hits.Load())
	}
	if got["hits"] != 2 || got["available_mini_programs"] != 2 || got["server_search_items"] != 4 || got["name_match_count"] != 1 {
		t.Fatalf("unexpected summary: %+v", got)
	}
	items := got["items"].([]map[string]any)
	if items[0]["appid"] != "wx141bfb9b73c970a9" || items[0]["kind"] != "mini_program" || items[0]["online"] != true || items[0]["match"] != "name" || items[0]["desc"] != "轻松记账" {
		t.Fatalf("unexpected item[0]: %+v", items[0])
	}
	if items[1]["appid"] != "wxabcdef0123456789" || items[1]["kind"] != "mini_game" || items[1]["online"] != false || items[1]["match"] != "recommended" {
		t.Fatalf("unexpected item[1]: %+v", items[1])
	}
}

func TestOnlineClientValidationAndErrorHandling(t *testing.T) {
	if _, err := NewOnlineClient(nil).Search(context.Background(), "", 30); err == nil {
		t.Fatal("accepted empty keyword")
	}
	if _, err := NewOnlineClient(nil).Search(context.Background(), "bad\x00kw", 30); err == nil {
		t.Fatal("accepted control char keyword")
	}
	if _, err := NewOnlineClient(nil).Search(context.Background(), "ok", 0); err == nil {
		t.Fatal("accepted limit 0")
	}
	if _, err := NewOnlineClient(nil).Search(context.Background(), "ok", 101); err == nil {
		t.Fatal("accepted limit 101")
	}

	// Non-zero ret rejected.
	if _, err := Normalize(map[string]any{"ret": float64(500)}, "x", 10); err == nil {
		t.Fatal("accepted non-zero ret")
	}
	// Missing ret rejected.
	if _, err := Normalize(map[string]any{"data": map[string]any{}}, "x", 10); err == nil {
		t.Fatal("accepted missing ret")
	}
	// Card error rejected.
	if _, err := Normalize(map[string]any{
		"ret": float64(0),
		"data": map[string]any{
			"offset": float64(0), "size": float64(3), "total": float64(3),
			"components": []any{map[string]any{"cardId": "SearchResult", "errors": []any{"boom"}}},
		},
	}, "x", 10); err == nil {
		t.Fatal("accepted card errors")
	}

	// Non-200 status rejected.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	c := &OnlineClient{
		Sessions: SessionProviderFunc(func(context.Context) (*launch.Session, error) {
			return &launch.Session{GUID: "g", OpenID: "o", AccessToken: "t"}, nil
		}),
		HTTP:     srv.Client(),
		Endpoint: srv.URL,
	}
	if _, err := c.Search(context.Background(), "test", 5); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("expected 502 error, got %v", err)
	}
}

func TestSearchCacheReusePersistenceAndExpiry(t *testing.T) {
	work := t.TempDir()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	c := newSearchCache(work, 10*time.Minute)
	c.now = func() time.Time { return now }

	items := []map[string]any{
		{"appid": "wx0000000000000001", "name": "记账A", "name_contains_keyword": true},
		{"appid": "wx0000000000000002", "name": "记账B", "name_contains_keyword": true},
		{"appid": "wx0000000000000003", "name": "推荐C", "name_contains_keyword": false},
	}
	c.put("fixture", "yyb", "记账", items, false, map[string]any{"note": "cached-note"})

	// Fresh cache hit with smaller limit slices properly and recomputes name_match_count.
	now = now.Add(2 * time.Minute)
	hit, ok := c.get("fixture", "yyb", "记账", 2)
	if !ok {
		t.Fatal("expected cache hit")
	}
	if hit["cached"] != true || hit["cached_age_seconds"] != 120 || hit["hits"] != 2 || hit["truncated"] != true || hit["name_match_count"] != 2 {
		t.Fatalf("unexpected cache hit: %+v", hit)
	}

	// Non-exhaustive entry with fewer items than requested limit misses (triggers refresh).
	if _, ok := c.get("fixture", "yyb", "记账", 5); ok {
		t.Fatal("expected cache miss when limit > cached items and !exhaustive")
	}

	// Persisted to disk; a fresh searchCache instance reads it back.
	c2 := newSearchCache(work, 10*time.Minute)
	c2.now = func() time.Time { return now }
	if hit2, ok := c2.get("fixture", "yyb", "记账", 2); !ok || hit2["hits"] != 2 {
		t.Fatalf("disk reload failed: ok=%v hit=%+v", ok, hit2)
	}

	// After TTL, entry expires.
	now = now.Add(11 * time.Minute)
	if _, ok := c2.get("fixture", "yyb", "记账", 2); ok {
		t.Fatal("expected cache miss after TTL expiry")
	}
}

func TestParseXWebSearchResult(t *testing.T) {
	raw := []byte(`{
		"result": {
			"keyword": "记账",
			"search_id": "sid-99",
			"total": 2,
			"applets": [
				{"app_id": "wx141bfb9b73c970a9", "nick_name": "鲨鱼记账", "user_name": "gh_abc@app", "description": "记账工具", "icon_url": "https://img/a.png", "refer_text": "1万+人最近使用"},
				{"appid": "wx915c6f684ab5b15f", "name": "另一个小程序"}
			]
		}
	}`)
	parsed, err := ParseXWebSearchResult(raw)
	if err != nil {
		t.Fatalf("ParseXWebSearchResult failed: %v", err)
	}
	if parsed.SearchID != "sid-99" || parsed.Total != 2 || len(parsed.Applets) != 2 {
		t.Fatalf("unexpected parsed result: %+v", parsed)
	}
	if parsed.Applets[0].AppID != "wx141bfb9b73c970a9" || parsed.Applets[0].Name != "鲨鱼记账" || parsed.Applets[0].Username != "gh_abc@app" || parsed.Applets[0].Refer != "1万+人最近使用" {
		t.Fatalf("unexpected applet[0]: %+v", parsed.Applets[0])
	}
}
