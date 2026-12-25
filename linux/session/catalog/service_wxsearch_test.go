package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"wmpf-lab/session/launch"
)

type fakeScopedSearcher struct {
	mu     sync.Mutex
	calls  []string
	limit  int
	appid  string
	result func(keyword string) (*WechatSearchResult, error)
	avail  bool
}

func (f *fakeScopedSearcher) Available() bool { return f.avail }
func (f *fakeScopedSearcher) UnavailableReason() string {
	if f.avail {
		return ""
	}
	return "微信搜索不可用：测试桩不可用"
}
func (f *fakeScopedSearcher) SearchApplets(ctx context.Context, keyword string) (*WechatSearchResult, error) {
	return f.SearchAppletsScoped(ctx, keyword, 30, "")
}
func (f *fakeScopedSearcher) SearchAppletsScoped(_ context.Context, keyword string, limit int, appid string) (*WechatSearchResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, keyword)
	f.limit, f.appid = limit, appid
	f.mu.Unlock()
	if f.result != nil {
		return f.result(keyword)
	}
	return &WechatSearchResult{Keyword: keyword, Applets: []WechatApplet{{AppID: "wx0123456789abcdef", Name: "记账"}}}, nil
}
func (f *fakeScopedSearcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func TestServiceWechatUnavailableDoesNotFallback(t *testing.T) {
	var yybCalls atomic.Int32
	yybSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		yybCalls.Add(1)
		_, _ = w.Write([]byte(`{"ret":0,"data":{"components":[]}}`))
	}))
	defer yybSrv.Close()
	s := NewService(Deps{
		WorkDir: t.TempDir(),
		Session: SessionProviderFunc(func(context.Context) (*launch.Session, error) {
			return &launch.Session{GUID: "g", OpenID: "o", AccessToken: "t"}, nil
		}),
		OnlineClient: &OnlineClient{Sessions: SessionProviderFunc(func(context.Context) (*launch.Session, error) {
			return &launch.Session{GUID: "g", OpenID: "o", AccessToken: "t"}, nil
		}), HTTP: yybSrv.Client(), Endpoint: yybSrv.URL},
		AppletSearcher: NewWXSearchSearcher(filepath.Join(t.TempDir(), "missing"), t.TempDir()),
	})
	out, err := s.SearchMiniPrograms(t.Context(), SearchParams{Keyword: "记账", Source: "wechat"})
	if err != nil {
		t.Fatal(err)
	}
	if out["source"] != "wechat" || out["grade"] != "unavailable" || !strings.Contains(strVal(out["error"]), "微信搜索不可用") {
		t.Fatalf("unavailable result = %+v", out)
	}
	if yybCalls.Load() != 0 {
		t.Fatalf("explicit wechat must not fall back to yyb, calls=%d", yybCalls.Load())
	}
}

func TestServiceWechatScopedLimitActiveAppIDAndCache(t *testing.T) {
	fake := &fakeScopedSearcher{avail: true}
	s := NewService(Deps{
		SearchScope:    func(context.Context) string { return "fixture" },
		WorkDir:        t.TempDir(),
		AppletSearcher: fake,
		ActiveAppID: func(context.Context, string) string {
			return "wx141bfb9b73c970a9"
		},
	})
	limit := 100
	out, err := s.SearchMiniPrograms(t.Context(), SearchParams{Keyword: "记账", Source: "wechat", Limit: &limit})
	if err != nil {
		t.Fatal(err)
	}
	if out["grade"] != "confirmed" || intVal(out["hits"]) != 1 {
		t.Fatalf("result = %+v", out)
	}
	if fake.callCount() != 1 || fake.limit != 50 || fake.appid != "wx141bfb9b73c970a9" {
		t.Fatalf("scoped call = limit %d appid %q calls %d", fake.limit, fake.appid, fake.callCount())
	}
	if _, err := s.SearchMiniPrograms(t.Context(), SearchParams{Keyword: "记账", Source: "wechat", Limit: &limit}); err != nil {
		t.Fatal(err)
	}
	if fake.callCount() != 1 {
		t.Fatalf("second call should be cached, calls=%d", fake.callCount())
	}
}

func TestServiceAutoPrefersWechatWhenAvailable(t *testing.T) {
	var yybCalls atomic.Int32
	yybSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		yybCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret": 0,
			"data": map[string]any{"components": []any{map[string]any{
				"cardId": "SearchResult",
				"data": map[string]any{"itemData": []any{
					map[string]any{"pkg_name": "wx915c6f684ab5b15f", "game_type": 3, "name": "记账", "status": "1"},
				}},
			}}},
		})
	}))
	defer yybSrv.Close()
	sess := SessionProviderFunc(func(context.Context) (*launch.Session, error) {
		return &launch.Session{GUID: "g", OpenID: "o", AccessToken: "t"}, nil
	})
	fake := &fakeScopedSearcher{avail: true, result: func(keyword string) (*WechatSearchResult, error) {
		return &WechatSearchResult{Keyword: keyword, Applets: []WechatApplet{{AppID: "wx0123456789abcdef", Name: keyword}}}, nil
	}}
	s := NewService(Deps{
		WorkDir:        t.TempDir(),
		Session:        sess,
		OnlineClient:   &OnlineClient{Sessions: sess, HTTP: yybSrv.Client(), Endpoint: yybSrv.URL},
		AppletSearcher: fake,
	})
	out, err := s.SearchMiniPrograms(t.Context(), SearchParams{Keyword: "记账"})
	if err != nil {
		t.Fatal(err)
	}
	if out["source"] != "auto" || len(out["items"].([]map[string]any)) != 1 || out["items"].([]map[string]any)[0]["source"] != "wechat" {
		t.Fatalf("auto wechat-first result = %+v", out)
	}
	if yybCalls.Load() != 0 {
		t.Fatalf("exact wechat match should skip yyb, calls=%d", yybCalls.Load())
	}

	// Without an exact hit the combined search also queries yyb.
	fake.result = func(keyword string) (*WechatSearchResult, error) {
		return &WechatSearchResult{Keyword: keyword, Applets: []WechatApplet{{AppID: "wx0123456789abcdef", Name: "记账助手"}}}, nil
	}
	out, err = s.SearchMiniPrograms(t.Context(), SearchParams{Keyword: "记账2"})
	if err != nil {
		t.Fatal(err)
	}
	if out["source"] != "auto" || yybCalls.Load() != 1 {
		t.Fatalf("no-exact combined search = %+v, yybCalls=%d", out, yybCalls.Load())
	}
}

func TestServiceWechatCacheIsolatedByAccount(t *testing.T) {
	fake := &fakeScopedSearcher{avail: true, result: func(keyword string) (*WechatSearchResult, error) {
		return &WechatSearchResult{Keyword: keyword, Applets: []WechatApplet{{AppID: "wx0123456789abcdef", Name: "记账"}}}, nil
	}}
	var mu sync.Mutex
	current := "open-a"
	scope := func(context.Context) string {
		mu.Lock()
		defer mu.Unlock()
		return current
	}
	s := NewService(Deps{WorkDir: t.TempDir(), SearchScope: scope, AppletSearcher: fake})
	if _, err := s.SearchMiniPrograms(t.Context(), SearchParams{Keyword: "记账", Source: "wechat"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	current = "open-b"
	mu.Unlock()
	if _, err := s.SearchMiniPrograms(t.Context(), SearchParams{Keyword: "记账", Source: "wechat"}); err != nil {
		t.Fatal(err)
	}
	if fake.callCount() != 2 {
		t.Fatalf("account switch must not reuse cache, calls=%d", fake.callCount())
	}
	mu.Lock()
	current = "open-a-again"
	mu.Unlock()
	out, err := s.SearchMiniPrograms(t.Context(), SearchParams{Keyword: "记账", Source: "wechat"})
	if err != nil || out["cached"] == true || fake.callCount() != 3 {
		t.Fatalf("account A reselected = %+v err=%v calls=%d", out, err, fake.callCount())
	}
}

func TestServiceWechatBlockedMergesPartialPayload(t *testing.T) {
	fake := &fakeScopedSearcher{avail: true, result: func(keyword string) (*WechatSearchResult, error) {
		return &WechatSearchResult{Keyword: keyword, Stage: "refresh", Code: -3003}, errors.New("会话已过期")
	}}
	s := NewService(Deps{WorkDir: t.TempDir(), AppletSearcher: fake})
	out, err := s.SearchMiniPrograms(t.Context(), SearchParams{Keyword: "记账", Source: "wechat"})
	if err != nil {
		t.Fatal(err)
	}
	if out["grade"] != "blocked" || out["stage"] != "refresh" || intVal(out["code"]) != -3003 || !strings.Contains(strVal(out["error"]), "会话已过期") {
		t.Fatalf("blocked result = %+v", out)
	}
}

func TestSearchCacheBypassesUnknownAndChangedSelection(t *testing.T) {
	current := ""
	fake := &fakeScopedSearcher{avail: true, result: func(k string) (*WechatSearchResult, error) {
		if current == "A" {
			current = "B"
		}
		return &WechatSearchResult{Keyword: k, Applets: []WechatApplet{{AppID: "wx0123456789abcdef", Name: "demo"}}}, nil
	}}
	s := NewService(Deps{WorkDir: t.TempDir(), SearchScope: func(context.Context) string { return current }, AppletSearcher: fake})
	for _, scope := range []string{"", "", "A", "A", "B", "B"} {
		current = scope
		if _, err := s.SearchMiniPrograms(t.Context(), SearchParams{Keyword: "demo", Source: "wechat"}); err != nil {
			t.Fatal(err)
		}
	}
	if fake.callCount() != 5 {
		t.Fatalf("upstream calls=%d", fake.callCount())
	}
}
