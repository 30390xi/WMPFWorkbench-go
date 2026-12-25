package catalog

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestColdDirectoryLookup(t *testing.T) {
	ctx := t.Context()
	work := t.TempDir()
	s := NewService(Deps{WorkDir: work})
	path := filepath.Join(work, "catalog", "names.json")
	writeFixtureFile(t, path, []byte(`[{"name":"测试助手","appid":"wx0000000000000001"},{"name":"测试","appid":"wx0000000000000002"}]`))
	one := 1
	for _, q := range []SearchParams{{Keyword: "测试", Limit: &one}, {Keyword: "测试", Source: "yyb", IncludeUnlisted: true, Limit: &one}} {
		out, err := s.SearchMiniPrograms(ctx, q)
		if err != nil || out["hits"] != 1 || out["truncated"] != true || out["items"].([]map[string]any)[0]["appid"] != "wx0000000000000002" {
			t.Fatalf("cold search %v: %v %v", q, out, err)
		}
	}
	if id, err := s.ResolveLaunchName(ctx, " 测试 "); err != nil || id != "wx0000000000000002" {
		t.Fatalf("cold launch: %s %v", id, err)
	}
	if idx, err := s.Local.Rebuild(ctx); err != nil || idx.AppCount != 0 {
		t.Fatal("directory records confused with installed apps", idx, err)
	}
	writeFixtureFile(t, path, []byte(`[{"name":"测试","appid":"wx0000000000000001"},{"name":"测试","appid":"wx0000000000000002"}]`))
	if id, err := s.ResolveLaunchName(ctx, "测试"); id != "" || err == nil || !strings.Contains(err.Error(), "同名") {
		t.Fatalf("ambiguous directory: %s %v", id, err)
	}
	writeFixtureFile(t, path, []byte(`[{"name":"测试","appid":"bad"}]`))
	if id, err := s.ResolveLaunchName(ctx, "测试"); id != "" || err == nil {
		t.Fatal("malformed directory must not select a target")
	}
}

func TestWechatOnlyExactMatchAndCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("query") != "测试 & A" || r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("Cookie") != "" {
			t.Error("wrong query or account crossover")
		}
		fmt.Fprint(w, `{"code":"ok","data":{"items":[{"app_id":"wx0000000000000001","name":"测试 & A助手","is_game":false},{"app_id":"wx0000000000000002","name":"测试 & A","is_game":true},{"app_id":null,"name":"测试 & A"},{"app_id":"wx0000000000000003","name":"测试 & A","is_game":false}]}}`)
	}))
	defer srv.Close()
	s := NewService(Deps{WorkDir: t.TempDir(), SearchScope: func(context.Context) string { return "fixture" }, AppletSearcher: dataXSearch(srv.URL, "test")})
	ctx := t.Context()
	out, err := s.SearchMiniPrograms(ctx, SearchParams{Keyword: "测试 & A"})
	if err != nil || out["hits"] != 3 {
		t.Fatalf("search: %v %v", out, err)
	}
	if id, err := s.ResolveLaunchName(ctx, "测试 & A"); err != nil || id != "wx0000000000000003" || calls.Load() != 1 {
		t.Fatalf("wechat result not reused: %s %v calls=%d", id, err, calls.Load())
	}
}

func TestUnlistedRejectsAmbiguousPartialAndGame(t *testing.T) {
	for _, rows := range [][]WechatApplet{
		{{Name: "日历助手", AppID: "wx0000000000000001"}, {Name: "日历", Kind: "mini_game", AppID: "wx0000000000000002"}},
		{{Name: "日历", AppID: "wx0000000000000001"}, {Name: "日历", AppID: "wx0000000000000002"}},
	} {
		s := NewService(Deps{WorkDir: t.TempDir(), AppletSearcher: AppletSearcherFunc(func(context.Context, string) (*WechatSearchResult, error) {
			return &WechatSearchResult{Applets: rows}, nil
		})})
		if id, err := s.ResolveLaunchName(t.Context(), "日历"); id != "" || err == nil {
			t.Fatalf("unexpected selection %s %v", id, err)
		}
	}
}
