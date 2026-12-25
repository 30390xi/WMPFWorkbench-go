package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"wmpf-lab/session/launch"
	"wmpf-lab/session/toolkit"
)

func collectRegisteredTools(deps Deps) map[string]toolkit.Tool {
	tools := map[string]toolkit.Tool{}
	Register(toolkit.Func(func(t toolkit.Tool) {
		tools[t.Name] = t
	}), deps)
	return tools
}

func callToolJSON(t *testing.T, tool toolkit.Tool, args string) (map[string]any, error) {
	t.Helper()
	val, err := tool.Call(context.Background(), json.RawMessage(args))
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(val)
	if err != nil {
		t.Fatalf("marshal tool %s result: %v", tool.Name, err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("tool %s did not return JSON object: %v (%s)", tool.Name, err, string(raw))
	}
	return out, nil
}

func TestRegisterExposesThreeContractToolsWithValidSchemas(t *testing.T) {
	tools := collectRegisteredTools(Deps{WorkDir: t.TempDir()})
	if len(tools) != 3 {
		t.Fatalf("registered %d tools, want 3", len(tools))
	}
	for _, name := range []string{"search_mini_programs", "get_app_detail", "index"} {
		tool, ok := tools[name]
		if !ok {
			t.Fatalf("missing contract tool %q", name)
		}
		if tool.Description == "" || tool.Call == nil {
			t.Fatalf("tool %q incomplete", name)
		}
		var schema map[string]any
		if err := json.Unmarshal([]byte(tool.Schema), &schema); err != nil {
			t.Fatalf("tool %q invalid schema JSON: %v", name, err)
		}
		if schema["type"] != "object" {
			t.Fatalf("tool %q schema type=%v", name, schema["type"])
		}
	}
}

func TestServiceSearchOfflineYYBAndWechat(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "root")
	work := filepath.Join(tmp, "work")
	uid := "234563e9af5e5d803bb345cdf4519403"
	localApp := "wx1644df8e4fe6f725"

	writeFixtureFile(t, filepath.Join(root, "users", uid, "applet", "packages", localApp, "417", "__APP__.wxapkg"), []byte("V1MMWXdata"))
	writeFixtureFile(t, filepath.Join(root, "users", uid, "applet", "local", localApp, "meta.json"), []byte(`{"appid":"wx1644df8e4fe6f725","app_name":"本地测试小程序"}`))

	var yybCalls atomic.Int32
	yybSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		yybCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret": 0,
			"data": map[string]any{
				"offset": 0, "size": 3, "total": 3,
				"components": []any{map[string]any{
					"cardId": "SearchResult",
					"data": map[string]any{
						"itemData": []any{
							map[string]any{"pkg_name": "wx915c6f684ab5b15f", "game_type": 3, "name": "记账本", "status": "1"},
						},
					},
				}},
			},
		})
	}))
	defer yybSrv.Close()

	sessProvider := SessionProviderFunc(func(context.Context) (*launch.Session, error) {
		return &launch.Session{GUID: "g1", OpenID: "o1", AccessToken: "t1"}, nil
	})
	onlineClient := &OnlineClient{Sessions: sessProvider, HTTP: yybSrv.Client(), Endpoint: yybSrv.URL}

	// 1. Without AppletSearcher: source="wechat" reports unavailable (no silent fallback).
	toolsNoWechat := collectRegisteredTools(Deps{
		SearchScope:  func(context.Context) string { return "fixture" },
		Roots:        []Root{{Label: "e2e", Path: root}},
		WorkDir:      work,
		Session:      sessProvider,
		OnlineClient: onlineClient,
	})
	res, err := callToolJSON(t, toolsNoWechat["search_mini_programs"], `{"keyword":"记账","source":"wechat"}`)
	if err != nil {
		t.Fatalf("wechat unavailable returned Go error: %v", err)
	}
	if res["source"] != "wechat" || res["grade"] != "unavailable" {
		t.Fatalf("expected grade=unavailable without fallback, got %+v", res)
	}
	if yybCalls.Load() != 0 {
		t.Fatalf("wechat must not fall back to yyb (yybCalls=%d)", yybCalls.Load())
	}

	// 2. Offline search works with zero network calls (even with nil session).
	offlineTools := collectRegisteredTools(Deps{
		Roots:   []Root{{Label: "e2e", Path: root}},
		WorkDir: work,
	})
	offRes, err := callToolJSON(t, offlineTools["search_mini_programs"], `{"keyword":"本地测试","source":"offline","limit":5}`)
	if err != nil {
		t.Fatalf("offline search error: %v", err)
	}
	if offRes["source"] != "offline" || offRes["grade"] != "confirmed" || offRes["hits"] != float64(1) {
		t.Fatalf("unexpected offline search result: %+v", offRes)
	}

	// 3. YYB online search hits httptest once and caches the second call.
	yyb1, err := callToolJSON(t, toolsNoWechat["search_mini_programs"], `{"keyword":"记账","source":"online","limit":10}`)
	if err != nil {
		t.Fatalf("yyb search error: %v", err)
	}
	if yyb1["source"] != "yyb" || yyb1["hits"] != float64(1) || yybCalls.Load() != 1 {
		t.Fatalf("unexpected yyb1: %+v calls=%d", yyb1, yybCalls.Load())
	}
	yyb2, err := callToolJSON(t, toolsNoWechat["search_mini_programs"], `{"keyword":"记账","source":"yyb","limit":5}`)
	if err != nil {
		t.Fatalf("yyb cached search error: %v", err)
	}
	if yyb2["cached"] != true || yybCalls.Load() != 1 {
		t.Fatalf("expected cache hit without second HTTP call: %+v calls=%d", yyb2, yybCalls.Load())
	}

	// 4. With AppletSearcher wired: source="wechat" caps limit at 50 and normalizes fields.
	var wxCalls atomic.Int32
	wxSearcher := AppletSearcherFunc(func(_ context.Context, keyword string) (*WechatSearchResult, error) {
		wxCalls.Add(1)
		applets := make([]WechatApplet, 60)
		for i := range applets {
			applets[i] = WechatApplet{
				AppID:    "wx00000000000000" + string([]byte{byte('a' + i/10), byte('0' + i%10)}),
				Name:     keyword + "小程序",
				Username: "gh_test@app",
				Desc:     "简介",
				Icon:     "https://img/i.png",
				Refer:    "1万+人最近使用",
			}
		}
		return &WechatSearchResult{Keyword: keyword, SearchID: "s-1", Total: 60, Applets: applets}, nil
	})
	wxTools := collectRegisteredTools(Deps{
		WorkDir:        t.TempDir(),
		AppletSearcher: wxSearcher,
	})
	wxRes, err := callToolJSON(t, wxTools["search_mini_programs"], `{"keyword":"记账","source":"wechat","limit":100}`)
	if err != nil {
		t.Fatalf("wechat search error: %v", err)
	}
	if wxRes["source"] != "wechat" || wxRes["grade"] != "confirmed" || wxRes["hits"] != float64(50) || wxRes["truncated"] != true || wxCalls.Load() != 1 {
		t.Fatalf("unexpected wechat result: hits=%v truncated=%v calls=%d", wxRes["hits"], wxRes["truncated"], wxCalls.Load())
	}

	// 5. AppletSearcher failure reports grade="blocked".
	failTools := collectRegisteredTools(Deps{
		WorkDir: t.TempDir(),
		AppletSearcher: AppletSearcherFunc(func(context.Context, string) (*WechatSearchResult, error) {
			return nil, errors.New("runtime not started")
		}),
	})
	failRes, err := callToolJSON(t, failTools["search_mini_programs"], `{"keyword":"记账","source":"wechat"}`)
	if err != nil || failRes["grade"] != "blocked" {
		t.Fatalf("expected grade=blocked on searcher error, got %+v err=%v", failRes, err)
	}
}

func TestServiceGetAppDetailAndIndexTools(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "root")
	work := filepath.Join(tmp, "work")
	uid := "e84988bbaef03d65c31b86c69d433efa"
	listedID := "wx915c6f684ab5b15f"
	unlistedID := "wxacdc0917b2fdfe6e"
	disabledID := "wx0000000000000001"

	pkgDir := filepath.Join(root, "users", uid, "applet", "packages", listedID, "648")
	writeFixtureFile(t, filepath.Join(pkgDir, "__APP__.wxapkg"), []byte("V1MMWXmain"))
	writeFixtureFile(t, filepath.Join(pkgDir, "_pages_chat_.wxapkg"), []byte("V1MMWXsub"))
	writeFixtureFile(t, filepath.Join(root, "users", uid, "applet", "local", listedID, "cfg.json"), []byte(`{"ok":true}`))
	writeFixtureFile(t, filepath.Join(root, "users", uid, "applet", "publicLib", "1688", "publicLib.wxapkg"), []byte("V1MMWXlib"))

	// Mock YingYongBao pcyyb_get_app_detail server.
	detailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		pkg := strVal(req["pkg_name"])
		w.Header().Set("Content-Type", "application/json")
		if pkg == disabledID {
			io.WriteString(w, `{"code":0,"data":{"apps":{"0":{"pkg_name":"`+disabledID+`","status":0,"game_type":3}}}}`)
			return
		}
		if pkg == listedID {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"apps": map[string]any{
						"0": map[string]any{
							"pkg_name":  listedID,
							"app_name":  "互友校园",
							"game_type": 3,
							"status":    1,
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"apps": map[string]any{}},
		})
	}))
	defer detailSrv.Close()

	tools := collectRegisteredTools(Deps{
		Roots:   []Root{{Label: "reuse", Path: root}},
		WorkDir: work,
		Session: SessionProviderFunc(func(context.Context) (*launch.Session, error) {
			return &launch.Session{GUID: "g", OpenID: "o", AccessToken: "t", Cookie: "guid=g; openid=o; accesstoken=t"}, nil
		}),
		LaunchClient: launch.New(launch.WithEndpoint(detailSrv.URL), launch.WithHTTPClient(detailSrv.Client())),
		ActiveAppID: func(context.Context, string) string {
			return listedID
		},
	})

	// Index rebuild -> stats -> browse -> packages.
	reb, err := callToolJSON(t, tools["index"], `{"action":"rebuild"}`)
	if err != nil {
		t.Fatalf("index rebuild failed: %v", err)
	}
	if reb["app_count"] != float64(1) || reb["public_lib_count"] != float64(1) {
		t.Fatalf("unexpected rebuild stats: %+v", reb)
	}

	// Default index action is stats.
	st, err := callToolJSON(t, tools["index"], `{}`)
	if err != nil || st["app_count"] != float64(1) || st["total_packages"] != float64(2) {
		t.Fatalf("unexpected index stats: %+v err=%v", st, err)
	}

	br, err := callToolJSON(t, tools["index"], `{"action":"browse","limit":10,"offset":0}`)
	if err != nil || br["total"] != float64(1) {
		t.Fatalf("unexpected browse: %+v err=%v", br, err)
	}

	pk, err := callToolJSON(t, tools["index"], `{"action":"packages","appid":"`+listedID+`"}`)
	if err != nil || pk["apps_with_packages"] != float64(1) || pk["total_packages"] != float64(2) {
		t.Fatalf("unexpected packages: %+v err=%v", pk, err)
	}

	// get_app_detail for listed app (omitted appid resolves via ActiveAppID).
	detListed, err := callToolJSON(t, tools["get_app_detail"], `{}`)
	if err != nil {
		t.Fatalf("get_app_detail listed failed: %v", err)
	}
	if detListed["appid"] != listedID || detListed["listing_state"] != "listed" || detListed["listed"] != true ||
		detListed["name"] != "互友校园" || detListed["launch_mode_hint"] != "direct" ||
		detListed["package_count"] != float64(2) || detListed["main_count"] != float64(1) || detListed["subpackage_count"] != float64(1) ||
		detListed["plaintext_file_count"] != float64(1) {
		t.Fatalf("unexpected listed detail: %+v", detListed)
	}

	// get_app_detail for unlisted app.
	detUnlisted, err := callToolJSON(t, tools["get_app_detail"], `{"appid":"`+unlistedID+`"}`)
	if err != nil {
		t.Fatalf("get_app_detail unlisted failed: %v", err)
	}
	if detUnlisted["listing_state"] != "unlisted" || detUnlisted["listed"] != false ||
		detUnlisted["launch_mode_hint"] != "two_hop" || detUnlisted["package_count"] != float64(0) {
		t.Fatalf("unexpected unlisted detail: %+v", detUnlisted)
	}
	disabled, err := callToolJSON(t, tools["get_app_detail"], `{"appid":"`+disabledID+`"}`)
	if err != nil || disabled["listing_state"] != "unlisted" || disabled["launch_mode_hint"] != "two_hop" {
		t.Fatalf("disabled app: %+v err=%v", disabled, err)
	}

	// Offline get_app_detail (nil session) still returns cached listing metadata recorded in index.json!
	offlineTools := collectRegisteredTools(Deps{
		Roots:   []Root{{Label: "reuse", Path: root}},
		WorkDir: work,
	})
	detOffline, err := callToolJSON(t, offlineTools["get_app_detail"], `{"appid":"`+listedID+`"}`)
	if err != nil {
		t.Fatalf("offline get_app_detail failed: %v", err)
	}
	if detOffline["listing_state"] != "listed" || detOffline["launch_mode_hint"] != "unknown" || detOffline["name"] != "互友校园" || detOffline["package_count"] != float64(2) {
		t.Fatalf("offline detail did not use cached index metadata: %+v", detOffline)
	}
}
