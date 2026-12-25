package fetch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug/cdptest"
)

func call(t *testing.T, ctx context.Context, tool *Tool, conn *cdp.Session, args map[string]any) map[string]any {
	t.Helper()
	res, err := tool.Call(ctx, conn, args)
	if err != nil {
		t.Fatalf("Call %v: %v", args["action"], err)
	}
	return res
}

func mustOK(t *testing.T, res map[string]any) map[string]any {
	t.Helper()
	if res["ok"] != true {
		t.Fatalf("result not ok: %v", res)
	}
	return res
}

func listCount(t *testing.T, tool *Tool, conn *cdp.Session) (int, []any) {
	t.Helper()
	res := mustOK(t, call(t, context.Background(), tool, conn, map[string]any{"action": "list"}))
	pending, _ := res["pending"].([]any)
	return res["count"].(int), pending
}

func pausedEvent(id, url, method string) map[string]any {
	return map[string]any{"requestId": id, "resourceType": "XHR",
		"request": map[string]any{"url": url, "method": method, "headers": map[string]any{"a": "b"}}}
}

func commandsOf(cmds []cdptest.Command, method string) []cdptest.Command {
	var out []cdptest.Command
	for _, c := range cmds {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func paramsOf(t *testing.T, c cdptest.Command) map[string]any {
	t.Helper()
	p := map[string]any{}
	if err := json.Unmarshal(c.Params, &p); err != nil {
		t.Fatalf("%s params: %v", c.Method, err)
	}
	return p
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func pendingIDs(t *testing.T, pending []any) []string {
	t.Helper()
	var ids []string
	for _, item := range pending {
		ids = append(ids, item.(map[string]any)["request_id"].(string))
	}
	return ids
}

func TestEnableSendsPatterns(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	conn := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)

	res := mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "enable", "auto_continue_ms": 5000,
		"patterns": []any{"https://x/api/*", map[string]any{"urlPattern": "*/img", "requestStage": "Response"}}}))
	if res["auto_continue_ms"] != 5000 {
		t.Fatalf("auto_continue_ms = %v", res["auto_continue_ms"])
	}
	want := `[{"requestStage":"Request","urlPattern":"https://x/api/*"},{"requestStage":"Response","urlPattern":"*/img"}]`
	cmds := commandsOf(srv.Commands(), "Fetch.enable")
	if len(cmds) != 1 || cmds[0].SessionID != "" {
		t.Fatalf("Fetch.enable commands = %+v", cmds)
	}
	p := paramsOf(t, cmds[0])
	if p["handleAuthRequests"] != false {
		t.Fatalf("handleAuthRequests = %v", p["handleAuthRequests"])
	}
	if raw, _ := json.Marshal(res["patterns"]); string(raw) != want {
	}
}

func TestEnableDefaults(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	conn := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)

	// auto_continue_ms out of range falls back to 40000; no pattern pauses everything.
	res := mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "enable", "auto_continue_ms": 10, "patterns": []any{""}}))
	if res["auto_continue_ms"] != 40000 {
		t.Fatalf("auto_continue_ms = %v", res["auto_continue_ms"])
	}
	raw, _ := json.Marshal(paramsOf(t, commandsOf(srv.Commands(), "Fetch.enable")[0])["patterns"])
	if string(raw) != `[{"requestStage":"Request","urlPattern":"*"}]` {
		t.Fatalf("patterns = %s", raw)
	}
}

func TestBadInput(t *testing.T) {
	ctx := context.Background()
	tool := New()
	if res := call(t, ctx, tool, nil, map[string]any{"action": " "}); res["error"] != "action 必填：enable/disable/list/continue/fail/fulfill" {
		t.Fatalf("empty action: %v", res)
	}
	if res := call(t, ctx, tool, nil, map[string]any{"action": "bogus"}); res["error"] != "未知 action: bogus" {
		t.Fatalf("unknown action: %v", res)
	}
	if res := call(t, ctx, tool, nil, map[string]any{"action": "enable"}); res["error"] != "CDP 未连接，先调用 cdp_connect" {
		t.Fatalf("enable without connection: %v", res)
	}
	for _, action := range []string{"continue", "fail", "fulfill"} {
		if res := call(t, ctx, tool, nil, map[string]any{"action": action}); res["ok"] != false {
			t.Fatalf("%s without request_id: %v", action, res)
		}
	}

	srv := cdptest.New(t)
	conn := srv.Dial(ctx, t)
	t.Cleanup(tool.Stop)
	srv.SetHandler(func(context.Context, string, json.RawMessage) (any, error) { return nil, errors.New("boom") })
	if res := call(t, ctx, tool, conn, map[string]any{"action": "continue", "request_id": "r1"}); res["ok"] != false || res["error"] != "Fetch.continueRequest: Fetch.continueRequest: {\"code\":-32000,\"message\":\"boom\"}" {
		t.Fatalf("continue with CDP error: %v", res)
	}
	if res := call(t, ctx, tool, conn, map[string]any{"action": "enable"}); res["ok"] != false {
		t.Fatalf("enable with CDP error: %v", res)
	}
	if res := call(t, ctx, tool, conn, map[string]any{"action": "disable"}); res["ok"] != false {
		t.Fatalf("disable with CDP error: %v", res)
	}
}

func TestPausedEventListedThenHandled(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	conn := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)
	mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "enable"}))

	srv.Push("Fetch.requestPaused", pausedEvent("r1", "https://x/api/a", "POST"), "")
	waitFor(t, "r1 in list", func() bool { n, _ := listCount(t, tool, conn); return n == 1 })
	_, pending := listCount(t, tool, conn)
	row := pending[0].(map[string]any)
	if row["request_id"] != "r1" || row["url"] != "https://x/api/a" || row["method"] != "POST" ||
		row["stage"] != "Request" || row["type"] != "XHR" {
		t.Fatalf("row = %v", row)
	}
	if paused, ok := row["paused_ms"].(int64); !ok || paused < 0 {
		t.Fatalf("paused_ms = %v", row["paused_ms"])
	}
	res := mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "list"}))
	if res["running"] != true || res["auto_continue_ms"] != 40000 {
		t.Fatalf("list = %v", res)
	}

	// The same event delivered again is not listed twice.
	srv.Push("Fetch.requestPaused", pausedEvent("r1", "https://x/api/a", "POST"), "")
	srv.Push("Fetch.requestPaused", pausedEvent("r2", "https://x/api/b", "GET"), "")
	waitFor(t, "r2 in list", func() bool { n, _ := listCount(t, tool, conn); return n == 2 })
	_, pending = listCount(t, tool, conn)
	if ids := pendingIDs(t, pending); len(ids) != 2 || ids[0] != "r1" || ids[1] != "r2" {
		t.Fatalf("order = %v", ids)
	}

	// continue with overrides.
	res = mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "continue", "request_id": " r2 ",
		"url": " https://x/api/b2 ", "method": "PUT", "post_data": "k=v"}))
	if res["continued"] != "r2" {
		t.Fatalf("continued = %v", res["continued"])
	}
	p := paramsOf(t, commandsOf(srv.Commands(), "Fetch.continueRequest")[0])
	if p["requestId"] != "r2" || p["url"] != "https://x/api/b2" || p["method"] != "PUT" ||
		p["postData"] != base64.StdEncoding.EncodeToString([]byte("k=v")) || len(p) != 4 {
		t.Fatalf("continueRequest = %v", p)
	}
	_, pending = listCount(t, tool, conn)
	if ids := pendingIDs(t, pending); len(ids) != 1 || ids[0] != "r1" {
		t.Fatalf("pending after continue = %v", ids)
	}

	// fail, default reason.
	res = mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "fail", "request_id": "r1"}))
	if res["failed"] != "r1" || res["reason"] != "Failed" {
		t.Fatalf("fail = %v", res)
	}
	p = paramsOf(t, commandsOf(srv.Commands(), "Fetch.failRequest")[0])
	if p["requestId"] != "r1" || p["errorReason"] != "Failed" || len(p) != 2 {
		t.Fatalf("failRequest = %v", p)
	}
	if n, _ := listCount(t, tool, conn); n != 0 {
		t.Fatalf("pending after fail: %d", n)
	}

	// fulfill with status, headers and body.
	srv.Push("Fetch.requestPaused", map[string]any{"requestId": "r3", "responseStatusCode": 404,
		"request": map[string]any{"url": "https://x/i.png", "method": "GET"}}, "")
	waitFor(t, "r3 in list", func() bool { n, _ := listCount(t, tool, conn); return n == 1 })
	_, pending = listCount(t, tool, conn)
	row = pending[0].(map[string]any)
	if row["stage"] != "Response" || row["status"] != 404 {
		t.Fatalf("response-stage row = %v", row)
	}
	res = mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "fulfill", "request_id": "r3", "status": 201,
		"headers": []any{map[string]any{"name": "Content-Type", "value": "text/plain"}}, "body": "hello"}))
	if res["fulfilled"] != "r3" || res["status"] != 201 {
		t.Fatalf("fulfill = %v", res)
	}
	p = paramsOf(t, commandsOf(srv.Commands(), "Fetch.fulfillRequest")[0])
	if p["requestId"] != "r3" || p["responseCode"] != float64(201) ||
		p["body"] != base64.StdEncoding.EncodeToString([]byte("hello")) ||
		p["responseHeaders"].([]any)[0].(map[string]any)["name"] != "Content-Type" {
		t.Fatalf("fulfillRequest = %v", p)
	}
	if n, _ := listCount(t, tool, conn); n != 0 {
		t.Fatalf("pending after fulfill: %d", n)
	}

	// An out-of-range status falls back to 200 with empty headers and body.
	res = mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "fulfill", "request_id": "r4", "status": 999}))
	if res["status"] != 200 {
		t.Fatalf("status = %v", res["status"])
	}
	p = paramsOf(t, commandsOf(srv.Commands(), "Fetch.fulfillRequest")[1])
	if p["responseCode"] != float64(200) || p["body"] != "" || len(p["responseHeaders"].([]any)) != 0 {
		t.Fatalf("fulfillRequest defaults = %v", p)
	}
}

func TestDisableReleasesAndClears(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	conn := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)
	mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "enable"}))
	srv.Push("Fetch.requestPaused", pausedEvent("r1", "https://x/a", "GET"), "")
	waitFor(t, "r1 in list", func() bool { n, _ := listCount(t, tool, conn); return n == 1 })

	res := mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "disable"}))
	if res["disabled"] != true || res["released"] != 1 {
		t.Fatalf("disable = %v", res)
	}
	var released, disabled int
	for _, c := range srv.Commands() {
		switch c.Method {
		case "Fetch.continueRequest":
			released++
			if p := paramsOf(t, c); p["requestId"] != "r1" || len(p) != 1 {
				t.Fatalf("release = %v", p)
			}
		case "Fetch.disable":
			disabled++
		}
	}
	if released != 1 || disabled != 1 {
		t.Fatalf("released %d, disabled %d", released, disabled)
	}
	res = mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "list"}))
	if res["count"] != 0 || res["running"] != false {
		t.Fatalf("list after disable = %v", res)
	}

	// The pump is gone: new events are not collected.
	srv.Push("Fetch.requestPaused", pausedEvent("r2", "https://x/b", "GET"), "")
	time.Sleep(1500 * time.Millisecond)
	if n, _ := listCount(t, tool, conn); n != 0 {
		t.Fatalf("event collected after disable: %d", n)
	}

	// enable again restarts from the current head.
	mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "enable"}))
	time.Sleep(300 * time.Millisecond)
	if n, _ := listCount(t, tool, conn); n != 0 {
		t.Fatalf("old event collected after re-enable: %d", n)
	}
}

func TestAutoContinue(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	conn := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)
	mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "enable", "auto_continue_ms": 1000}))
	before := time.Now()
	srv.Push("Fetch.requestPaused", pausedEvent("r1", "https://x/a", "GET"), "")
	waitFor(t, "r1 in list", func() bool { n, _ := listCount(t, tool, conn); return n == 1 })

	waitFor(t, "auto continue of r1", func() bool {
		return len(commandsOf(srv.Commands(), "Fetch.continueRequest")) == 1
	})
	if elapsed := time.Since(before); elapsed < time.Second {
		t.Fatalf("auto-continued after %v, before auto_continue_ms", elapsed)
	}
	if p := paramsOf(t, commandsOf(srv.Commands(), "Fetch.continueRequest")[0]); p["requestId"] != "r1" || len(p) != 1 {
		t.Fatalf("auto continue = %v", p)
	}
	if n, _ := listCount(t, tool, conn); n != 0 {
		t.Fatalf("r1 still pending after auto continue: %d", n)
	}
}

func TestStopKeepsPausedRequests(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	conn := srv.Dial(ctx, t)
	tool := New()
	mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "enable"}))
	srv.Push("Fetch.requestPaused", pausedEvent("r1", "https://x/a", "GET"), "")
	waitFor(t, "r1 in list", func() bool { n, _ := listCount(t, tool, conn); return n == 1 })
	tool.Stop()

	res := mustOK(t, call(t, ctx, tool, conn, map[string]any{"action": "list"}))
	if res["running"] != false || res["count"] != 1 {
		t.Fatalf("list after Stop = %v", res)
	}
	// No auto continue is sent by a stopped pump.
	time.Sleep(1500 * time.Millisecond)
	if n := len(commandsOf(srv.Commands(), "Fetch.continueRequest")); n != 0 {
		t.Fatalf("continueRequest sent %d times after Stop", n)
	}
	tool.Stop()
}

func TestNewConnectionResetsState(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	conn1 := srv.Dial(ctx, t)
	conn2 := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)
	mustOK(t, call(t, ctx, tool, conn1, map[string]any{"action": "enable", "auto_continue_ms": 5000}))
	srv.Push("Fetch.requestPaused", pausedEvent("r1", "https://x/a", "GET"), "")
	waitFor(t, "r1 in list on conn1", func() bool { n, _ := listCount(t, tool, conn1); return n == 1 })

	res := mustOK(t, call(t, ctx, tool, conn2, map[string]any{"action": "list"}))
	if res["count"] != 0 || res["running"] != false || res["auto_continue_ms"] != 40000 {
		t.Fatalf("list on the new connection = %v", res)
	}

	// Enabling on the new connection lists only its own events.
	mustOK(t, call(t, ctx, tool, conn2, map[string]any{"action": "enable"}))
	srv.Push("Fetch.requestPaused", pausedEvent("r2", "https://x/b", "GET"), "")
	waitFor(t, "r2 in list on conn2", func() bool { n, _ := listCount(t, tool, conn2); return n == 1 })
	_, pending := listCount(t, tool, conn2)
	if ids := pendingIDs(t, pending); len(ids) != 1 || ids[0] != "r2" {
		t.Fatalf("pending = %v", ids)
	}

	// Back on the first connection the state resets again.
	res = mustOK(t, call(t, ctx, tool, conn1, map[string]any{"action": "list"}))
	if res["count"] != 0 || res["running"] != false {
		t.Fatalf("list back on conn1 = %v", res)
	}
}
