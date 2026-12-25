// Tests of the wx.* audit, ported from WMPFWorkbench-go
// native/internal/dynamic/wxapi_test.go and cdp_test.go (Apache-2.0) and run
// against the cdptest endpoint: the JS the page receives and the results the
// tools parse out of its canned answers are checked.
package dynamic

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"wmpf-lab/session/debug/cdptest"
)

func TestWxapiSourceDoesNotOverwriteSingleSlotBridgeListeners(t *testing.T) {
	for _, forbidden := range []string{
		"bridge.on(",
		"bridge.subscribe(",
	} {
		if strings.Contains(wxAPISource, forbidden) {
			t.Fatalf("wxAPISource must not call %s: PC adapter WeixinJSBridge.on/subscribe overwrite single-slot handlers", forbidden)
		}
	}
	for _, required := range []string{
		"bridge.subscribeHandler",
		"seenBridges",
		"onRequestTaskStateChange",
		"enrichRequestResult",
	} {
		if !strings.Contains(wxAPISource, required) {
			t.Fatalf("wxAPISource missing %q", required)
		}
	}
}

// jsonValue is value as the tools see it after it travelled through JSON.
func jsonValue(t *testing.T, value any) any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWxapiCaptureInstallsAndConfiguresCategories(t *testing.T) {
	categories := map[string]any{"request": true, "storage": false, "bridge": true}
	page := newFakePage(t, categories)
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	captured, err := m.WxapiCapture(context.Background(), map[string]any{"request": true, "bridge": false})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"categories": jsonValue(t, categories)}; !reflect.DeepEqual(captured, want) {
		t.Fatalf("capture=%#v want %#v", captured, want)
	}
	sent := page.sent(t)
	if len(sent) != 3 || sent[0].method != "Page.addScriptToEvaluateOnNewDocument" || sent[0].text != wxAPISource ||
		sent[1].method != "Runtime.evaluate" || sent[1].text != wxAPISource || sent[2].method != "Runtime.evaluate" {
		t.Fatalf("unexpected CDP call sequence: %+v", sent)
	}
	want := `(function(){const c=window.__wmpfWxAudit.categories;c["request"]=true;c["bridge"]=false;window.__wmpfWxAudit.userConfigured=true;return c;})()`
	if sent[2].text != want {
		t.Fatalf("categories expression=%s want %s", sent[2].text, want)
	}

	// Without settings the hook is installed again and the categories read.
	if _, err := m.WxapiCapture(context.Background(), map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if sent := page.sent(t); sent[4].text != wxAPISource || sent[5].text != `(function(){const c=window.__wmpfWxAudit.categories;return c;})()` {
		t.Fatalf("commands=%+v", sent[4:])
	}
}

func TestWxapiCaptureFailsWhenTheHookFails(t *testing.T) {
	server := cdptest.New(t)
	server.SetHandler(func(_ context.Context, method string, params json.RawMessage) (any, error) {
		var in struct {
			Expression string `json:"expression"`
		}
		_ = json.Unmarshal(params, &in)
		if in.Expression == wxAPISource {
			return nil, errRefused
		}
		return map[string]any{"identifier": "script-1"}, nil
	})
	m := New(t.TempDir(), func() CDP { return server.Dial(context.Background(), t) })
	if _, err := m.WxapiCapture(context.Background(), map[string]any{"request": true}); err == nil {
		t.Fatal("capture must fail when the hook cannot be evaluated")
	}
	if sent := len(server.Commands()); sent != 2 {
		t.Fatalf("the categories must not be read without the hook: %d commands", sent)
	}
}

func TestWxapiListFiltersByCategory(t *testing.T) {
	calls := []any{
		map[string]any{"id": "wx-1-1", "category": "request", "api": "wx.request", "args": map[string]any{"url": "https://a.test"}},
		map[string]any{"id": "wx-2-2", "category": "storage", "api": "wx.setStorage", "args": map[string]any{"key": "k"}},
	}
	page := newFakePage(t, calls)
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	listed, err := m.WxapiList(context.Background(), "request")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"calls": jsonValue(t, calls)}; !reflect.DeepEqual(listed, want) {
		t.Fatalf("list=%#v want %#v", listed, want)
	}
	sent := page.sent(t)
	if len(sent) != 3 || sent[0].method != "Page.addScriptToEvaluateOnNewDocument" || sent[1].method != "Runtime.evaluate" ||
		sent[2].text != `(window.__wmpfWxAudit && window.__wmpfWxAudit.calls || []).filter(c=>c.category==="request")` {
		t.Fatalf("commands=%+v", sent)
	}
	if _, err := m.WxapiList(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if text := page.sent(t)[5].text; text != "window.__wmpfWxAudit && window.__wmpfWxAudit.calls ? window.__wmpfWxAudit.calls : []" {
		t.Fatalf("an empty category lists everything: %s", text)
	}
}

func TestWxapiReplayReadsResponse(t *testing.T) {
	response := map[string]any{"ok": true, "result": map[string]any{"statusCode": 200, "data": "ok"}}
	for _, tc := range []struct {
		name, marker string
		args         map[string]any
		request      map[string]any
	}{
		{"wx.request", "wx.request(Object.assign(",
			map[string]any{"api": "wx.request", "session_id": "sid-123", "url": "https://example.com/api", "method": "POST"},
			map[string]any{"url": "https://example.com/api", "method": "POST"}},
		{"request alias", "wx.request(Object.assign(",
			map[string]any{"api": "request", "url": "https://a.test"},
			map[string]any{"url": "https://a.test"}},
		{"createRequestTask", "bridge.invoke('createRequestTask',",
			map[string]any{"api": "createRequestTask", "session_id": "sid-123", "url": "https://a.test/t", "header": map[string]any{"a": "b"}},
			map[string]any{"url": "https://a.test/t", "header": map[string]any{"a": "b"}}},
		{"bridge call", `bridge.invoke("getNetworkType",`,
			map[string]any{"api": "getNetworkType", "session_id": "sid-123"},
			map[string]any{}},
		{"bridge call by name", `bridge.invoke("getSetting",`,
			map[string]any{"api": "invoke", "name": "getSetting", "session_id": "sid-123"},
			map[string]any{"name": "getSetting"}},
	} {
		page := newFakePage(t, true, answerRule{"if(!map||!(id in map))return null", response})
		m := New(t.TempDir(), func() CDP { return page.dial(t) })
		replayed, err := m.WxapiReplay(context.Background(), tc.args)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		want := map[string]any{"submitted": true, "api": tc.args["api"], "request": tc.request, "response": jsonValue(t, response)}
		if !reflect.DeepEqual(replayed, want) {
			t.Fatalf("%s: replay=%#v want %#v", tc.name, replayed, want)
		}
		sent := page.sent(t)
		if len(sent) != 2 || sent[0].method != "Runtime.evaluate" || sent[1].method != "Runtime.evaluate" {
			t.Fatalf("%s: one submit and one poll expected: %+v", tc.name, sent)
		}
		if !strings.Contains(sent[0].text, tc.marker) || !strings.Contains(sent[0].text, "window.__wmpfWxReplayResults") ||
			strings.Contains(sent[0].text, "sid-123") {
			t.Fatalf("%s: submit expression=%s", tc.name, sent[0].text)
		}
		if !strings.Contains(sent[1].text, "const map=window.__wmpfWxReplayResults") {
			t.Fatalf("%s: poll expression=%s", tc.name, sent[1].text)
		}
	}
}

func TestWxapiReplayNotSubmitted(t *testing.T) {
	page := newFakePage(t, false)
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	args := map[string]any{"api": "wx.request", "url": "https://a.test"}
	replayed, err := m.WxapiReplay(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	// The page found no wx to call: nothing is polled.
	if want := map[string]any{"submitted": false, "api": "wx.request", "request": map[string]any{"url": "https://a.test"}}; !reflect.DeepEqual(replayed, want) {
		t.Fatalf("replay=%#v want %#v", replayed, want)
	}
	if sent := page.sent(t); len(sent) != 1 {
		t.Fatalf("commands=%+v", sent)
	}
	if _, err := m.WxapiReplay(context.Background(), map[string]any{"url": "https://a.test"}); err == nil || err.Error() != "api 不能为空" {
		t.Fatalf("api is required: %v", err)
	}
	if _, err := New(t.TempDir(), nil).WxapiReplay(context.Background(), args); err == nil || err.Error() != "CDP 未连接" {
		t.Fatalf("without a connection: %v", err)
	}
}

func TestWxapiReplaySurfacesPageError(t *testing.T) {
	server := cdptest.New(t)
	server.SetHandler(func(context.Context, string, json.RawMessage) (any, error) { return nil, errRefused })
	m := New(t.TempDir(), func() CDP { return server.Dial(context.Background(), t) })
	replayed, err := m.WxapiReplay(context.Background(), map[string]any{"api": "wx.request"})
	if err == nil {
		t.Fatal("a refused submit is an error")
	}
	if want := map[string]any{"submitted": false, "api": "wx.request", "request": map[string]any{}}; !reflect.DeepEqual(replayed, want) {
		t.Fatalf("replay=%#v want %#v", replayed, want)
	}
}

func TestWxapiDelete(t *testing.T) {
	result := map[string]any{"before": 3, "remaining": 1}
	page := newFakePage(t, result)
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	deleted, err := m.WxapiDelete(context.Background(), []string{"wx-1-a", "wx-2-b"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"result": jsonValue(t, result)}; !reflect.DeepEqual(deleted, want) {
		t.Fatalf("delete=%#v want %#v", deleted, want)
	}
	sent := page.sent(t)
	if len(sent) != 1 || sent[0].method != "Runtime.evaluate" ||
		sent[0].text != `(function(){const ids=["wx-1-a","wx-2-b"];const a=window.__wmpfWxAudit;if(!a||!Array.isArray(a.calls))return {before:0,remaining:0};const before=a.calls.length;a.calls=a.calls.filter(c=>!ids.includes(c.id));return {before:before,remaining:a.calls.length};})()` {
		t.Fatalf("commands=%+v", sent)
	}
	if deleted, err := New(t.TempDir(), nil).WxapiDelete(context.Background(), nil); err != nil || !reflect.DeepEqual(deleted, map[string]any{"deleted": 0}) {
		t.Fatalf("nothing to delete needs no page: %#v err=%v", deleted, err)
	}
}
