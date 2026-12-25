// Tests of the cloud function audit, written for the Linux port of
// WMPFWorkbench-go native/internal/dynamic/cloud.go (Apache-2.0; the
// reference has no cloud tests) after the shape of its wxapi_test.go and
// cdp_test.go, and run against the cdptest endpoint.
package dynamic

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestCloudInstallEvaluatesHook(t *testing.T) {
	page := newFakePage(t, true)
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	installed, err := m.CloudInstall(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(installed, map[string]any{"installed": true}) {
		t.Fatalf("install=%#v", installed)
	}
	sent := page.sent(t)
	if len(sent) != 2 || sent[0].method != "Page.addScriptToEvaluateOnNewDocument" || sent[0].text != cloudAuditSource ||
		sent[1].method != "Runtime.evaluate" || sent[1].text != cloudAuditSource {
		t.Fatalf("commands=%+v", sent)
	}
	for _, value := range []any{false, nil, map[string]any{"installed": true}} {
		empty := newFakePage(t, value)
		if installed, err := New(t.TempDir(), func() CDP { return empty.dial(t) }).CloudInstall(context.Background()); err != nil || installed.(map[string]any)["installed"] != false {
			t.Fatalf("a page answering %#v did not take the hook: %#v err=%v", value, installed, err)
		}
	}
	if _, err := New(t.TempDir(), nil).CloudInstall(context.Background()); err == nil || err.Error() != "CDP 未连接" {
		t.Fatalf("without a connection: %v", err)
	}
}

func TestCloudListInstallsFirst(t *testing.T) {
	calls := []any{map[string]any{"id": "cloud-1-1", "name": "getUser", "args": map[string]any{"id": 1}, "result": map[string]any{"ok": true}}}
	page := newFakePage(t, calls, answerRule{marker: "return state.calls !== undefined", value: true})
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	listed, err := m.CloudList(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"calls": jsonValue(t, calls)}; !reflect.DeepEqual(listed, want) {
		t.Fatalf("list=%#v want %#v", listed, want)
	}
	sent := page.sent(t)
	if len(sent) != 3 || sent[0].method != "Page.addScriptToEvaluateOnNewDocument" || sent[0].text != cloudAuditSource ||
		sent[1].method != "Runtime.evaluate" || sent[1].text != cloudAuditSource || sent[2].method != "Runtime.evaluate" ||
		sent[2].text != "window.__wmpfCloudAudit && window.__wmpfCloudAudit.calls ? window.__wmpfCloudAudit.calls : []" {
		t.Fatalf("commands=%+v", sent)
	}
}

func TestCloudReplayReadsResponse(t *testing.T) {
	response := map[string]any{"ok": true, "result": map[string]any{"result": map[string]any{"code": 0, "user": "u1"}}}
	page := newFakePage(t, true, answerRule{"if(!map||!(id in map))return null", response})
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	replayed, err := m.CloudReplay(context.Background(), map[string]any{
		"name": "getUser", "session_id": "sid-123", "data": map[string]any{"id": 7},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"submitted": true, "name": "getUser", "request": map[string]any{"id": 7}, "response": jsonValue(t, response)}
	if !reflect.DeepEqual(replayed, want) {
		t.Fatalf("replay=%#v want %#v", replayed, want)
	}
	sent := page.sent(t)
	if len(sent) != 2 || sent[0].method != "Runtime.evaluate" || sent[1].method != "Runtime.evaluate" {
		t.Fatalf("one submit and one poll expected: %+v", sent)
	}
	for _, want := range []string{`cloud.callFunction({name:"getUser",data:{"id":7}})`, "window.__wmpfCloudReplayResults"} {
		if !strings.Contains(sent[0].text, want) {
			t.Fatalf("submit expression lacks %s: %s", want, sent[0].text)
		}
	}
	if strings.Contains(sent[0].text, "sid-123") {
		t.Fatalf("session_id must not travel in the payload: %s", sent[0].text)
	}
	if !strings.Contains(sent[1].text, "const map=window.__wmpfCloudReplayResults") {
		t.Fatalf("poll expression=%s", sent[1].text)
	}
}

func TestCloudReplayNotSubmitted(t *testing.T) {
	page := newFakePage(t, false)
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	replayed, err := m.CloudReplay(context.Background(), map[string]any{"name": "getUser"})
	if err != nil {
		t.Fatal(err)
	}
	// The page found no wx.cloud to call: nothing is polled.
	if want := map[string]any{"submitted": false, "name": "getUser", "request": map[string]any{}}; !reflect.DeepEqual(replayed, want) {
		t.Fatalf("replay=%#v want %#v", replayed, want)
	}
	if sent := page.sent(t); len(sent) != 1 {
		t.Fatalf("commands=%+v", sent)
	}
	if _, err := m.CloudReplay(context.Background(), map[string]any{"data": map[string]any{}}); err == nil || err.Error() != "name 不能为空" {
		t.Fatalf("name is required: %v", err)
	}
}

func TestCloudDelete(t *testing.T) {
	result := map[string]any{"before": 2, "remaining": 0}
	page := newFakePage(t, result)
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	deleted, err := m.CloudDelete(context.Background(), []string{"cloud-1-a"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"result": jsonValue(t, result)}; !reflect.DeepEqual(deleted, want) {
		t.Fatalf("delete=%#v want %#v", deleted, want)
	}
	sent := page.sent(t)
	if len(sent) != 1 || sent[0].method != "Runtime.evaluate" || !strings.HasPrefix(sent[0].text, `(function(){const ids=["cloud-1-a"];const a=window.__wmpfCloudAudit;`) {
		t.Fatalf("commands=%+v", sent)
	}
	if deleted, err := New(t.TempDir(), nil).CloudDelete(context.Background(), nil); err != nil || !reflect.DeepEqual(deleted, map[string]any{"deleted": 0}) {
		t.Fatalf("nothing to delete needs no page: %#v err=%v", deleted, err)
	}
}

// Ported from the reference's cdp_test.go: a replay never forwards the
// caller's session_id to the page, and keeps every other argument.
func TestReplayAcceptsContractDataObject(t *testing.T) {
	cloudPage := newFakePage(t, true, answerRule{"if(!map||!(id in map))return null", map[string]any{"ok": true}})
	cloud := New(t.TempDir(), func() CDP { return cloudPage.dial(t) })
	cloudRes, err := cloud.CloudReplay(context.Background(), map[string]any{
		"name": "getUser", "session_id": "sid-1", "data": map[string]any{"id": 7},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"id": 7}; !reflect.DeepEqual(cloudRes.(map[string]any)["request"], want) {
		t.Fatalf("cloud request = %#v, want %#v", cloudRes.(map[string]any)["request"], want)
	}
	if sent := cloudPage.sent(t); len(sent) == 0 || !strings.Contains(sent[0].text, `cloud.callFunction({name:"getUser",data:{"id":7}})`) {
		t.Fatalf("cloud submit = %+v", sent)
	}

	wxPage := newFakePage(t, true)
	wx := New(t.TempDir(), func() CDP { return wxPage.dial(t) })
	wxRes, err := wx.WxapiReplay(context.Background(), map[string]any{
		"api": "wx.request", "session_id": "sid-2",
		"data": map[string]any{"url": "https://example.com/api", "method": "POST"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"url": "https://example.com/api", "method": "POST"}
	if !reflect.DeepEqual(wxRes.(map[string]any)["request"], want) {
		t.Fatalf("wx request = %#v, want %#v", wxRes.(map[string]any)["request"], want)
	}
	if sent := wxPage.sent(t); len(sent) == 0 || !strings.Contains(sent[0].text, `wx.request(Object.assign({"method":"POST","url":"https://example.com/api"}`) {
		t.Fatalf("wx submit = %+v", sent)
	}
}

func TestReplayStripsSessionID(t *testing.T) {
	page := newFakePage(t, true, answerRule{"if(!map||!(id in map))return null", map[string]any{"ok": true}})
	m := New(t.TempDir(), func() CDP { return page.dial(t) })

	cloudRes, err := m.CloudReplay(context.Background(), map[string]any{
		"name":       "getUser",
		"session_id": "sid-123",
		"foo":        "bar",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := cloudRes.(map[string]any)["request"].(map[string]any)
	if req["foo"] != "bar" {
		t.Fatalf("CloudReplay dropped business payload: %+v", req)
	}

	wxRes, err := m.WxapiReplay(context.Background(), map[string]any{
		"api":        "wx.request",
		"session_id": "sid-123",
		"url":        "https://example.com/api",
	})
	if err != nil {
		t.Fatal(err)
	}
	wxReq := wxRes.(map[string]any)["request"].(map[string]any)
	if wxReq["url"] != "https://example.com/api" {
		t.Fatalf("WxapiReplay dropped business payload: %+v", wxReq)
	}
	for _, command := range page.sent(t) {
		if strings.Contains(command.text, "sid-123") {
			t.Fatalf("a replay leaked session_id into its page payload: %s", command.text)
		}
	}
}
