// The embedded JS itself, run by node in a fake page whose wx lives only in
// an iframe: the Linux runtime's iframe[name=app], the Windows runtime's
// iframe[name=appContext], and frames only the reference's walk of every
// iframe can find. Written for the Linux port of WMPFWorkbench-go
// native/internal/dynamic (Apache-2.0), which has no such tests. node is
// optional: without it these tests skip, and the Go-side check of the lookup
// stays.
package dynamic

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEmbeddedScriptsTakeAppServiceFrameByName(t *testing.T) {
	const lookup = `doc.querySelector('iframe[name=app]') || doc.querySelector('iframe[name=appContext]')`
	if !strings.Contains(appServiceJS, lookup) {
		t.Fatalf("the lookup must try iframe[name=app] then iframe[name=appContext]: %s", appServiceJS)
	}
	scripts := map[string]string{
		"wxAPISource":         wxAPISource,
		"cloudAuditSource":    cloudAuditSource,
		"platformSpoofSource": platformSpoofSource,
		"wx.request replay":   wxReplayExpr("wx.request", "wx.request", "id", nil),
		"createRequestTask":   wxReplayExpr("createRequestTask", "createRequestTask", "id", nil),
		"bridge replay":       wxReplayExpr("getNetworkType", "getNetworkType", "id", nil),
		"cloud replay":        cloudReplayExpr("fn", "id", nil),
	}
	for name, script := range scripts {
		if !strings.Contains(script, lookup) || !strings.Contains(script, "querySelectorAll('iframe')") {
			t.Fatalf("%s must take the app-service frame by name and keep the walk of every iframe as the fallback:\n%s", name, script)
		}
	}
}

// pageHarness is the fake page node runs the embedded scripts in: the top
// window, whose document holds the iframes, and the window each iframe shows.
// INPUT says which frames exist and where wx and WeixinJSBridge are; every
// fake call is logged with the tag of the window it was made on.
const pageHarness = `'use strict';
const fs = require('fs');
const INPUT = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const log = [];
function makeWx(tag) {
  const reply = args => ({ statusCode: 200, data: 'ok:' + ((args && args.url) || ''), header: { h: '1' } });
  return {
    request(args) { log.push([tag, 'request', args.url]); setTimeout(() => args.success && args.success(reply(args)), 0); return { abort() {} }; },
    getStorage(args) { log.push([tag, 'getStorage', args.key]); return 'v'; },
    setStorage(args) { log.push([tag, 'setStorage', args.key]); },
    removeStorage(args) { log.push([tag, 'removeStorage', args.key]); },
    clearStorage() { log.push([tag, 'clearStorage', '']); },
    getSystemInfoSync() { log.push([tag, 'getSystemInfoSync', '']); return { platform: 'windows', brand: 'pc' }; },
    getDeviceInfo() { log.push([tag, 'getDeviceInfo', '']); return { platform: 'windows', brand: 'pc' }; },
    getSystemInfo(opts) { log.push([tag, 'getSystemInfo', '']); const res = { platform: 'windows' }; if (opts && opts.success) opts.success(res); if (opts && opts.complete) opts.complete(res); return Promise.resolve(res); },
    getSystemInfoAsync(opts) { log.push([tag, 'getSystemInfoAsync', '']); const res = { platform: 'windows' }; if (opts && opts.success) opts.success(res); if (opts && opts.complete) opts.complete(res); return Promise.resolve(res); },
    cloud: { callFunction(args) { log.push([tag, 'callFunction', args.name]); return Promise.resolve({ result: { echo: args.data } }); } },
  };
}
function makeBridge(tag) {
  return {
    invoke(name, args, callback) {
      log.push([tag, 'invoke', name]);
      const res = { ok: 1 };
      if (name === 'createRequestTask') res.requestTaskId = 7;
      setTimeout(() => callback && callback(res), 0);
      return 1;
    },
    subscribeHandler(name, data) { log.push([tag, 'subscribeHandler', name]); },
  };
}
function matches(el, sel) {
  if (sel === 'iframe') return true;
  const m = /^iframe\[name=([^\]]+)\]$/.exec(sel);
  return !!m && el.name === m[1];
}
const frames = (INPUT.frames || []).map((spec, i) => {
  const tag = spec.name || 'frame' + i;
  const w = { name: spec.name };
  if (spec.wx) w.wx = makeWx(tag);
  if (spec.bridge) w.WeixinJSBridge = makeBridge(tag);
  w.document = { querySelector() { return null; }, querySelectorAll() { return []; } };
  const el = { name: spec.name, contentWindow: w };
  w.frameElement = el;
  return { el: el, w: w, tag: tag };
});
const top = { name: '' };
if (INPUT.top && INPUT.top.wx) top.wx = makeWx('top');
if (INPUT.top && INPUT.top.bridge) top.WeixinJSBridge = makeBridge('top');
top.document = {
  querySelector(sel) { const hit = frames.find(f => matches(f.el, sel)); return hit ? hit.el : null; },
  querySelectorAll(sel) { return frames.filter(f => matches(f.el, sel)).map(f => f.el); },
  documentElement: null,
  body: null,
};
// Runs one embedded script the way the top document does.
function run(source) {
  const fn = new Function('window', 'globalThis', 'document', 'MutationObserver', 'setTimeout', 'return (' + source.replace(/;\s*$/, '') + '\n);');
  return fn(top, top, top.document, undefined, setTimeout);
}
const tick = ms => new Promise(resolve => setTimeout(resolve, ms));
(async () => {
  const out = { log: log, replay: {} };
  const app = frames.length ? frames[0] : null;
  const sources = INPUT.sources || {};
  if (sources.wxapi) {
    run(sources.wxapi);
    run(sources.wxapi); // capture then list install the hook again
    if (app && app.w.wx) {
      app.w.wx.request({ url: 'https://a.test/x', success() {}, fail() {} });
      app.w.wx.setStorage({ key: 'k', data: 1 });
    }
    if (app && app.w.WeixinJSBridge) app.w.WeixinJSBridge.invoke('getNetworkType', {}, () => {});
    await tick(5);
    const audit = top.__wmpfWxAudit;
    out.wxCategories = audit ? audit.categories : null;
    out.wxCalls = audit ? audit.calls.map(c => c.category + ':' + c.api) : null;
  }
  if (sources.cloud) {
    out.cloudInstall = run(sources.cloud);
    run(sources.cloud);
    if (app && app.w.wx && app.w.wx.cloud) out.cloudEcho = await app.w.wx.cloud.callFunction({ name: 'fn', data: { a: 1 } });
    await tick(5);
    const audit = top.__wmpfCloudAudit;
    out.cloudCalls = audit ? audit.calls.map(c => c.name) : null;
  }
  if (sources.platform) {
    out.platformInstall = run(sources.platform);
    run(sources.platform); // re-installing must not double a wrapper
    if (INPUT.lateWx && app) app.w.wx = makeWx(app.tag);
    if (app && app.w.wx) {
      let asyncCallback = null;
      let infoComplete = null;
      const asyncRes = await app.w.wx.getSystemInfoAsync({ success(res) { asyncCallback = res.platform; } });
      const infoRes = await app.w.wx.getSystemInfo({ complete(res) { infoComplete = res.platform; } });
      out.platform = {
        sync: app.w.wx.getSystemInfoSync().platform,
        device: app.w.wx.getDeviceInfo().platform,
        asyncPromise: asyncRes.platform,
        asyncCallback: asyncCallback,
        infoPromise: infoRes.platform,
        infoComplete: infoComplete,
      };
    } else {
      out.platform = null;
    }
    if (top.wx) out.topPlatform = top.wx.getSystemInfoSync().platform;
  }
  const replays = INPUT.replays || {};
  for (const key of ['request', 'createTask', 'bridge', 'cloud']) {
    if (!replays[key]) continue;
    const mark = log.length;
    const submit = run(replays[key]);
    await tick(10);
    if (key === 'createTask' && app && app.w.WeixinJSBridge) {
      app.w.WeixinJSBridge.subscribeHandler('onRequestTaskStateChange', { requestTaskId: 7, statusCode: 201, header: { h: '2' }, data: 'body' });
      await tick(5);
    }
    out.replay[key] = { submit: submit, result: run(replays[key + 'Poll']), log: log.slice(mark) };
  }
  fs.writeSync(1, JSON.stringify(out) + '\n');
  process.exit(0);
})().catch(e => { fs.writeSync(2, String((e && e.stack) || e) + '\n'); process.exit(1); });
`

type pageFrame struct {
	Name   string `json:"name"`
	Wx     bool   `json:"wx,omitempty"`
	Bridge bool   `json:"bridge,omitempty"`
}

type pageInput struct {
	Frames  []pageFrame       `json:"frames"`
	Top     pageFrame         `json:"top"`
	LateWx  bool              `json:"lateWx,omitempty"`
	Sources map[string]string `json:"sources,omitempty"`
	Replays map[string]string `json:"replays,omitempty"`
}

type pageReplay struct {
	Submit any     `json:"submit"`
	Result any     `json:"result"`
	Log    [][]any `json:"log"`
}

type pageOutput struct {
	WxCategories    map[string]any        `json:"wxCategories"`
	WxCalls         []string              `json:"wxCalls"`
	CloudCalls      []string              `json:"cloudCalls"`
	CloudEcho       any                   `json:"cloudEcho"`
	CloudInstall    any                   `json:"cloudInstall"`
	PlatformInstall map[string]any        `json:"platformInstall"`
	Platform        map[string]any        `json:"platform"`
	TopPlatform     any                   `json:"topPlatform"`
	Replay          map[string]pageReplay `json:"replay"`
}

// embeddedSources is every embedded script as the tools send it, for android.
func embeddedSources() map[string]string {
	return map[string]string{
		"wxapi":    wxAPISource,
		"cloud":    cloudAuditSource,
		"platform": fmt.Sprintf(platformSpoofSource, jsString("android")),
	}
}

// embeddedReplays is every replay with the poll expression that reads it.
func embeddedReplays() map[string]string {
	return map[string]string{
		"request":        wxReplayExpr("wx.request", "wx.request", "wxrep-request", map[string]any{"url": "https://a.test/x"}),
		"requestPoll":    pollExpr("__wmpfWxReplayResults", "wxrep-request"),
		"createTask":     wxReplayExpr("createRequestTask", "createRequestTask", "wxrep-task", map[string]any{"url": "https://a.test/t"}),
		"createTaskPoll": pollExpr("__wmpfWxReplayResults", "wxrep-task"),
		"bridge":         wxReplayExpr("getNetworkType", "getNetworkType", "wxrep-bridge", map[string]any{}),
		"bridgePoll":     pollExpr("__wmpfWxReplayResults", "wxrep-bridge"),
		"cloud":          cloudReplayExpr("fn", "cloud-1", map[string]any{"a": 1}),
		"cloudPoll":      pollExpr("__wmpfCloudReplayResults", "cloud-1"),
	}
}

// runPage runs the harness on in and skips when node is not installed.
func runPage(t *testing.T, in pageInput) pageOutput {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the embedded JS is not executed here")
	}
	dir := t.TempDir()
	input, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	script, inputPath := filepath.Join(dir, "page.js"), filepath.Join(dir, "input.json")
	if err := os.WriteFile(script, []byte(pageHarness), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inputPath, input, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, script, inputPath).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	var result pageOutput
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("harness output is not JSON: %v\n%s", err, out)
	}
	return result
}

// wantPlatform is what a spoofed wx reports on every getter.
var wantPlatform = map[string]any{
	"sync": "android", "device": "android", "asyncPromise": "android", "asyncCallback": "android", "infoPromise": "android", "infoComplete": "android",
}

// checkAppServiceFrame asserts that everything reached the wx of the frame
// tagged tag and nothing else: hooks installed once, records on the top
// window, replays on the frame's objects.
func checkAppServiceFrame(t *testing.T, out pageOutput, tag string, patched float64) {
	t.Helper()
	if want := []string{"bridge:getNetworkType", "request:wx.request", "storage:wx.setStorage"}; !reflect.DeepEqual(out.WxCalls, want) {
		t.Fatalf("wx calls=%v want %v, each recorded exactly once", out.WxCalls, want)
	}
	if want := map[string]any{"request": true, "storage": true, "bridge": true}; !reflect.DeepEqual(out.WxCategories, want) {
		t.Fatalf("categories=%v", out.WxCategories)
	}
	if out.CloudInstall != true || !reflect.DeepEqual(out.CloudCalls, []string{"fn"}) ||
		!reflect.DeepEqual(out.CloudEcho, jsonValue(t, map[string]any{"result": map[string]any{"echo": map[string]any{"a": 1}}})) {
		t.Fatalf("cloud: install=%v calls=%v echo=%#v", out.CloudInstall, out.CloudCalls, out.CloudEcho)
	}
	if want := map[string]any{"installed": true, "target": "android", "patched": patched}; !reflect.DeepEqual(out.PlatformInstall, want) || !reflect.DeepEqual(out.Platform, wantPlatform) {
		t.Fatalf("platform: install=%#v reported=%#v want patched %v and every getter on %v", out.PlatformInstall, out.Platform, patched, wantPlatform)
	}
	want := map[string]pageReplay{
		"request":    {Submit: true, Result: jsonValue(t, map[string]any{"ok": true, "result": map[string]any{"statusCode": 200, "data": "ok:https://a.test/x", "header": map[string]any{"h": "1"}}}), Log: [][]any{{tag, "request", "https://a.test/x"}}},
		"createTask": {Submit: true, Result: jsonValue(t, map[string]any{"ok": true, "result": map[string]any{"requestTaskId": 7, "statusCode": 201, "header": map[string]any{"h": "2"}, "data": "body"}}), Log: [][]any{{tag, "invoke", "createRequestTask"}, {tag, "subscribeHandler", "onRequestTaskStateChange"}}},
		"bridge":     {Submit: true, Result: jsonValue(t, map[string]any{"ok": true, "result": map[string]any{"ok": 1}}), Log: [][]any{{tag, "invoke", "getNetworkType"}}},
		"cloud":      {Submit: true, Result: jsonValue(t, map[string]any{"ok": true, "result": map[string]any{"result": map[string]any{"echo": map[string]any{"a": 1}}}}), Log: [][]any{{tag, "callFunction", "fn"}}},
	}
	for key, want := range want {
		if got := out.Replay[key]; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s replay=%#v want %#v", key, got, want)
		}
	}
}

// The Linux layout: wx exists only in iframe[name=app] of the top document.
func TestEmbeddedJSReachesWxInAppFrame(t *testing.T) {
	out := runPage(t, pageInput{Frames: []pageFrame{{Name: "app", Wx: true, Bridge: true}}, Sources: embeddedSources(), Replays: embeddedReplays()})
	checkAppServiceFrame(t, out, "app", 1)
}

// The Windows layout: wx exists only in iframe[name=appContext].
func TestEmbeddedJSReachesWxInAppContextFrame(t *testing.T) {
	out := runPage(t, pageInput{Frames: []pageFrame{{Name: "appContext", Wx: true, Bridge: true}}, Sources: embeddedSources(), Replays: embeddedReplays()})
	checkAppServiceFrame(t, out, "appContext", 1)
}

// A frame neither runtime names: the reference's walk of every iframe still
// finds it.
func TestEmbeddedJSFallsBackToIframeWalk(t *testing.T) {
	out := runPage(t, pageInput{Frames: []pageFrame{{Name: "other", Wx: true, Bridge: true}}, Sources: embeddedSources(), Replays: embeddedReplays()})
	checkAppServiceFrame(t, out, "other", 1)
}

// The Windows page: the top document has its own wx and bridge next to the
// app-service frame's. Both are hooked; a replay calls the app-service
// frame's objects.
func TestEmbeddedJSOnPageWithWxInTopDocument(t *testing.T) {
	out := runPage(t, pageInput{
		Frames:  []pageFrame{{Name: "appContext", Wx: true, Bridge: true}},
		Top:     pageFrame{Wx: true, Bridge: true},
		Sources: embeddedSources(), Replays: embeddedReplays(),
	})
	checkAppServiceFrame(t, out, "appContext", 2)
	if out.TopPlatform != "android" {
		t.Fatalf("the top document's wx must report the target too: %v", out.TopPlatform)
	}
}

// The app-service frame at document start: the wrapper is installed before
// the base library defines wx, and patches it when it appears.
func TestPlatformSpoofPatchesWxDefinedLater(t *testing.T) {
	out := runPage(t, pageInput{Frames: []pageFrame{{Name: "app"}}, LateWx: true, Sources: map[string]string{"platform": embeddedSources()["platform"]}})
	if want := map[string]any{"installed": true, "target": "android", "patched": 0.0}; !reflect.DeepEqual(out.PlatformInstall, want) {
		t.Fatalf("install=%#v want %#v", out.PlatformInstall, want)
	}
	if !reflect.DeepEqual(out.Platform, wantPlatform) {
		t.Fatalf("wx defined after the wrapper must be patched on assignment: %#v", out.Platform)
	}
}

// A page without any wx: nothing throws, nothing is hooked, replays are not
// submitted.
func TestEmbeddedJSOnPageWithoutWx(t *testing.T) {
	out := runPage(t, pageInput{Sources: embeddedSources(), Replays: embeddedReplays()})
	if !slices.Equal(out.WxCalls, []string{}) || !slices.Equal(out.CloudCalls, []string{}) || out.CloudInstall != true || out.Platform != nil {
		t.Fatalf("nothing to hook: wx=%v cloud=%v installed=%v platform=%#v", out.WxCalls, out.CloudCalls, out.CloudInstall, out.Platform)
	}
	if want := map[string]any{"installed": true, "target": "android", "patched": 0.0}; !reflect.DeepEqual(out.PlatformInstall, want) {
		t.Fatalf("install=%#v want %#v", out.PlatformInstall, want)
	}
	for key, replay := range out.Replay {
		if replay.Submit != false || replay.Result != nil || len(replay.Log) != 0 {
			t.Fatalf("%s replay on a page without wx: %#v", key, replay)
		}
	}
}
