package breakpoint

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug/cdptest"
)

func pausedEvent(callFrameID, hit string) map[string]any {
	frame := map[string]any{
		"callFrameId": callFrameID, "functionName": "run", "url": "app-service.js",
		"location":   map[string]any{"scriptId": "42", "lineNumber": 3, "columnNumber": 2},
		"scopeChain": []any{map[string]any{"type": "local", "object": map[string]any{"objectId": "scope-" + callFrameID, "type": "object"}}},
	}
	params := map[string]any{"reason": "other", "callFrames": []any{frame}}
	if hit != "" {
		params["hitBreakpoints"] = []any{"42:3:0"}
	}
	return params
}

// push sends an event and waits until the client's buffer holds it, so no
// command reply is written to the socket while the event is being written.
func push(t *testing.T, srv *cdptest.Server, conn *cdp.Session, method string, params any) {
	t.Helper()
	// cdptest writes replies and events on one socket from two goroutines;
	// keep them from overlapping with the previous reply and the next one.
	time.Sleep(10 * time.Millisecond)
	before := conn.Buffer.LatestSeq()
	srv.Push(method, params, "")
	deadline := time.Now().Add(3 * time.Second)
	for conn.Buffer.LatestSeq() == before {
		if time.Now().After(deadline) {
			t.Fatalf("event %s never reached the buffer", method)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Let the server finish writing the event before the next command's
	// reply is written on the same socket.
	time.Sleep(20 * time.Millisecond)
}

// lastCommand returns the most recent command sent with method.
func lastCommand(srv *cdptest.Server, method string) *cdptest.Command {
	var found *cdptest.Command
	for _, c := range srv.Commands() {
		if c.Method == method {
			found = &c
		}
	}
	return found
}

func paramsOf(t *testing.T, srv *cdptest.Server, method string) map[string]any {
	t.Helper()
	cmd := lastCommand(srv, method)
	if cmd == nil {
		t.Fatalf("%s not sent", method)
	}
	var p map[string]any
	if err := json.Unmarshal(cmd.Params, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// pausedTool returns a tool whose connection has paused once on breakpoint
// "42:3:0", installed by name on line 3.
func pausedTool(t *testing.T) (*Tool, *cdptest.Server, *cdp.Session) {
	t.Helper()
	ctx := context.Background()
	srv := cdptest.New(t)
	srv.SetHandler(func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "Debugger.setBreakpointByUrl":
			return map[string]any{"breakpointId": "bp1"}, nil
		case "Runtime.getProperties":
			return map[string]any{"result": []any{map[string]any{"name": "n", "value": map[string]any{"type": "number", "value": 7.0}}}}, nil
		}
		return map[string]any{}, nil
	})
	conn := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)
	if out, err := tool.Call(ctx, conn, map[string]any{"action": "hit", "wait_ms": 0}); err != nil || out["ok"] != false {
		t.Fatalf("hit before any pause: %v %v", out, err)
	}
	push(t, srv, conn, "Debugger.paused", pausedEvent("cf0", "42:3:0"))
	out, err := tool.Call(ctx, conn, map[string]any{"action": "hit", "wait_ms": 500})
	if err != nil || out["ok"] != true {
		t.Fatalf("hit: %v %v", out, err)
	}
	return tool, srv, conn
}

func TestSetByNameArmsPausesAndRemoveRestores(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	srv.SetHandler(func(context.Context, string, json.RawMessage) (any, error) {
		return map[string]any{"breakpointId": "bp1", "locations": []any{}}, nil
	})
	conn := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)

	out, err := tool.Call(ctx, conn, map[string]any{"action": "set_by_name", "name": "app-service.js", "line": 3, "condition": "x>1"})
	if err != nil {
		t.Fatal(err)
	}
	if out["ok"] != true || out["breakpoint_id"] != "bp1" || out["line"] != 3 || out["source_launched"] != false {
		t.Fatalf("set_by_name: %v", out)
	}
	p := paramsOf(t, srv, "Debugger.setBreakpointByUrl")
	if p["urlRegex"] != `app-service\.js` || p["lineNumber"] != 3.0 || p["columnNumber"] != 0.0 || p["condition"] != "x>1" {
		t.Fatalf("setBreakpointByUrl params: %v", p)
	}
	if lastCommand(srv, "Debugger.setBreakpointByUrl").SessionID != "" {
		t.Fatal("commands must go on the root session")
	}
	if p := paramsOf(t, srv, "Debugger.setSkipAllPauses"); p["skip"] != false {
		t.Fatalf("skip-all-pauses not lifted: %v", p)
	}
	if out, _ := tool.Call(ctx, nil, map[string]any{"action": "list"}); out["ok"] != true || out["paused"] != false {
		t.Fatalf("list without connection: %v", out)
	}
	for _, bad := range []map[string]any{{"action": "set_by_name", "name": "a/b.js"}, {"action": "set_by_name", "name": "a.js", "line": -1}} {
		if out, _ := tool.Call(ctx, conn, bad); out["ok"] != false {
			t.Fatalf("bad args %v accepted: %v", bad, out)
		}
	}
	if out, _ := tool.Call(ctx, nil, map[string]any{"action": "set_by_name", "name": "a.js"}); out["error"] != "CDP 未连接，先调用 cdp_connect" {
		t.Fatalf("set_by_name without connection: %v", out)
	}

	before := len(srv.Commands())
	out, err = tool.Call(ctx, conn, map[string]any{"action": "remove", "breakpoint_id": "bp1"})
	if err != nil || out["removed"] != "bp1" {
		t.Fatalf("remove: %v %v", out, err)
	}
	if p := paramsOf(t, srv, "Debugger.removeBreakpoint"); p["breakpointId"] != "bp1" {
		t.Fatalf("removeBreakpoint params: %v", p)
	}
	skips := 0
	for _, c := range srv.Commands()[before:] {
		if c.Method == "Debugger.setSkipAllPauses" {
			skips++
			if p := paramsOf(t, srv, "Debugger.setSkipAllPauses"); p["skip"] != true {
				t.Fatalf("after removing the last breakpoint: %v", p)
			}
		}
	}
	if skips != 1 {
		t.Fatalf("setSkipAllPauses sent %d times on remove, want 1", skips)
	}
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "list"}); len(out["breakpoints"].([]any)) != 0 {
		t.Fatalf("list after remove: %v", out)
	}
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "remove"}); out["ok"] != false {
		t.Fatalf("remove without id: %v", out)
	}
}

func TestSetByScriptKeepsSkipWhileAnotherBreakpointExists(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	srv.SetHandler(func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "Debugger.setBreakpointByUrl":
			return map[string]any{"breakpointId": "bp1"}, nil
		case "Debugger.setBreakpoint":
			return map[string]any{"breakpointId": "bp2", "actualLocation": map[string]any{"lineNumber": 3.0}}, nil
		}
		return map[string]any{}, nil
	})
	conn := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)
	tool.Call(ctx, conn, map[string]any{"action": "set_by_name", "name": "a.js", "line": 1})
	out, err := tool.Call(ctx, conn, map[string]any{"action": "set_by_script", "script_id": "9", "line": 3, "column": 1})
	if err != nil || out["ok"] != true || out["breakpoint_id"] != "bp2" {
		t.Fatalf("set_by_script: %v %v", out, err)
	}
	if loc, _ := paramsOf(t, srv, "Debugger.setBreakpoint")["location"].(map[string]any); loc["scriptId"] != "9" || loc["lineNumber"] != 3.0 || loc["columnNumber"] != 1.0 {
		t.Fatalf("setBreakpoint params: %v", loc)
	}
	before := len(srv.Commands())
	tool.Call(ctx, conn, map[string]any{"action": "remove", "breakpoint_id": "bp2"})
	for _, c := range srv.Commands()[before:] {
		if c.Method == "Debugger.setSkipAllPauses" {
			t.Fatal("skip-all-pauses restored while a breakpoint remains")
		}
	}
	tool.Call(ctx, conn, map[string]any{"action": "remove", "breakpoint_id": "bp1"})
	if p := paramsOf(t, srv, "Debugger.setSkipAllPauses"); p["skip"] != true {
		t.Fatalf("removing the last breakpoint must restore skip-all-pauses: %v", p)
	}
}

func TestHitReturnsStackAndCounts(t *testing.T) {
	ctx := context.Background()
	tool, srv, conn := pausedTool(t)
	if lastCommand(srv, "Debugger.setBreakpointByUrl") != nil {
		t.Fatal("hit must not install breakpoints")
	}
	// An unknown breakpoint id in hitBreakpoints counts nothing.
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "set_by_name", "name": "a.js", "line": 3}); out["ok"] != true {
		t.Fatalf("set_by_name: %v", out)
	}
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "resume"}); out["resumed"] != true || out["was_paused"] != true {
		t.Fatalf("resume: %v", out)
	}
	if p := paramsOf(t, srv, "Debugger.resume"); len(p) != 0 {
		t.Fatalf("resume params: %v", p)
	}
	push(t, srv, conn, "Debugger.paused", pausedEvent("cf1", "42:3:0"))
	out, err := tool.Call(ctx, conn, map[string]any{"action": "hit", "wait_ms": 500})
	if err != nil || out["ok"] != true || out["hit_by_breakpoint"] != true {
		t.Fatalf("hit: %v %v", out, err)
	}
	if out["reason"] != "other" {
		t.Fatalf("reason: %v", out["reason"])
	}
	frames := out["call_frames"].([]any)
	if len(frames) != 1 {
		t.Fatalf("frames: %v", frames)
	}
	frame := frames[0].(map[string]any)
	if frame["call_frame_id"] != "cf1" || frame["function"] != "run" || frame["script_id"] != "42" || frame["line"] != 3.0 || frame["column"] != 2.0 {
		t.Fatalf("frame: %v", frame)
	}
	if scopes := frame["scopes"].([]any); len(scopes) != 1 || scopes[0].(map[string]any)["object_id"] != "scope-cf1" || scopes[0].(map[string]any)["index"] != 0 {
		t.Fatalf("scopes: %v", scopes)
	}
	if out["hit_counts"].(map[string]int)["bp1"] != 1 {
		t.Fatalf("hit_counts: %v", out["hit_counts"])
	}
	if p := paramsOf(t, srv, "Runtime.getProperties"); p["objectId"] != "scope-cf1" || p["ownProperties"] != true {
		t.Fatalf("snapshot did not read scope variables: %v", p)
	}
	snapID := out["snapshot_id"].(string)
	if snapID == "" {
		t.Fatal("no snapshot taken")
	}

	// While paused hit reports the existing stack without reading the buffer.
	if out, _ = tool.Call(ctx, conn, map[string]any{"action": "hit"}); out["already_paused"] != true || out["hit_by_breakpoint"] != false {
		t.Fatalf("hit while paused: %v", out)
	}
	if out, _ = tool.Call(ctx, conn, map[string]any{"action": "snapshot"}); out["ok"] != true || out["snapshot_id"] != snapID || out["reason"] != "other" || len(out["call_frames"].([]any)) != 1 {
		t.Fatalf("snapshot: %v", out)
	}
	vars := out["variables"].([]any)[0].(map[string]any)
	if vars["frame"] != 0 {
		t.Fatalf("snapshot variables: %v", vars)
	}
	if out, _ = tool.Call(ctx, conn, map[string]any{"action": "snapshots"}); out["count"] != 2 {
		t.Fatalf("snapshots: %v", out)
	}
	if out, _ = tool.Call(ctx, conn, map[string]any{"action": "snapshot", "snapshot_id": "snap-nope"}); out["ok"] != false {
		t.Fatalf("unknown snapshot: %v", out)
	}
	if out, _ = tool.Call(ctx, conn, map[string]any{"action": "list"}); out["paused"] != true || len(out["breakpoints"].([]any)) != 1 {
		t.Fatalf("list: %v", out)
	}
	if bp := out["breakpoints"].([]any)[0].(map[string]any); bp["hit_count"] != 1 || bp["by"] != "name" || bp["name"] != "a.js" {
		t.Fatalf("list breakpoint: %v", bp)
	}
}

func TestStepInspectEvaluateSetVariable(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	srv.SetHandler(func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "Runtime.getProperties":
			return map[string]any{"result": []any{map[string]any{"name": "x", "value": map[string]any{"type": "number", "value": 5.0}}}}, nil
		case "Debugger.evaluateOnCallFrame":
			return map[string]any{"result": map[string]any{"type": "object", "className": "Object", "objectId": "o1"}}, nil
		}
		return map[string]any{}, nil
	})
	conn := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "step"}); out["ok"] != false {
		t.Fatalf("step without pause: %v", out)
	}
	push(t, srv, conn, "Debugger.paused", pausedEvent("cf0", ""))
	out, err := tool.Call(ctx, conn, map[string]any{"action": "hit", "wait_ms": 500})
	if err != nil || out["ok"] != true {
		t.Fatalf("hit: %v %v", out, err)
	}

	// The events step waits for; they are already past the saved cursor.
	push(t, srv, conn, "Debugger.resumed", map[string]any{})
	push(t, srv, conn, "Debugger.paused", pausedEvent("cf1", ""))
	if out, _ = tool.Call(ctx, conn, map[string]any{"action": "step", "direction": "sideways"}); out["ok"] != false {
		t.Fatalf("bad direction: %v", out)
	}
	out, err = tool.Call(ctx, conn, map[string]any{"action": "step", "direction": "into"})
	if err != nil || out["paused"] != true || out["resumed"] != true || out["direction"] != "into" {
		t.Fatalf("step: %v %v", out, err)
	}
	if lastCommand(srv, "Debugger.stepInto") == nil {
		t.Fatal("stepInto not sent")
	}
	if frames := out["call_frames"].([]any); frames[0].(map[string]any)["call_frame_id"] != "cf1" {
		t.Fatalf("step frames: %v", frames)
	}

	out, err = tool.Call(ctx, conn, map[string]any{"action": "inspect"})
	if err != nil || out["ok"] != true || out["object_id"] != "scope-cf1" || out["frame"] != 0 {
		t.Fatalf("inspect: %v %v", out, err)
	}
	props := out["properties"].([]any)
	if props[0].(map[string]any)["name"] != "x" || props[0].(map[string]any)["value"] != 5.0 || props[0].(map[string]any)["type"] != "number" {
		t.Fatalf("inspect properties: %v", props)
	}
	if p := paramsOf(t, srv, "Runtime.getProperties"); p["objectId"] != "scope-cf1" || p["ownProperties"] != true {
		t.Fatalf("getProperties params: %v", p)
	}

	out, err = tool.Call(ctx, conn, map[string]any{"action": "evaluate", "expression": "x + 1"})
	if err != nil || out["ok"] != true || out["frame"] != 0 || out["expression"] != "x + 1" {
		t.Fatalf("evaluate: %v %v", out, err)
	}
	res := out["result"].(map[string]any)
	if res["objectId"] != "o1" || res["className"] != "Object" || res["type"] != "object" {
		t.Fatalf("evaluate result: %v", res)
	}
	if p := paramsOf(t, srv, "Debugger.evaluateOnCallFrame"); p["callFrameId"] != "cf1" || p["expression"] != "x + 1" || p["returnByValue"] != true {
		t.Fatalf("evaluateOnCallFrame params: %v", p)
	}

	out, err = tool.Call(ctx, conn, map[string]any{"action": "set_variable", "variable": "x", "value": "42", "scope_index": 1})
	if err != nil || out["ok"] != true || out["value"] != 42.0 || out["scope_index"] != 1 || out["variable"] != "x" {
		t.Fatalf("set_variable: %v %v", out, err)
	}
	if p := paramsOf(t, srv, "Debugger.setVariableValue"); p["scopeNumber"] != 1.0 || p["variableName"] != "x" || p["callFrameId"] != "cf1" || p["newValue"].(map[string]any)["value"] != 42.0 {
		t.Fatalf("setVariableValue params: %v", p)
	}
}

func TestStepToEndClearsPause(t *testing.T) {
	ctx := context.Background()
	tool, srv, conn := pausedTool(t)
	push(t, srv, conn, "Debugger.resumed", map[string]any{})
	out, err := tool.Call(ctx, conn, map[string]any{"action": "step", "direction": "out"})
	if err != nil || out["paused"] != false || out["resumed"] != true {
		t.Fatalf("step: %v %v", out, err)
	}
	if lastCommand(srv, "Debugger.stepOut") == nil {
		t.Fatal("stepOut not sent")
	}
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "list"}); out["paused"] != false {
		t.Fatalf("pause not cleared: %v", out)
	}
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "evaluate", "expression": "1"}); out["ok"] != false {
		t.Fatalf("evaluate after step to end: %v", out)
	}
}

func TestResumeWhenNotPausedAndPauseOnExceptions(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	srv.SetHandler(func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if method == "Debugger.resume" {
			return nil, errors.New("Agent is not paused")
		}
		if method == "Debugger.setVariableValue" {
			return nil, errors.New("Invalid scope number")
		}
		return map[string]any{}, nil
	})
	conn := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)
	out, err := tool.Call(ctx, conn, map[string]any{"action": "resume"})
	if err != nil || out["ok"] != false {
		t.Fatalf("resume while not paused: %v %v", out, err)
	}
	srv.SetHandler(func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if method == "Debugger.resume" {
			return nil, errors.New("Can only perform operation while paused")
		}
		return map[string]any{}, nil
	})
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "resume"}); out["resumed"] != false || out["ok"] != true {
		t.Fatalf("resume with not-paused error: %v", out)
	}
	out, err = tool.Call(ctx, conn, map[string]any{"action": "pause_on_exceptions"})
	if err != nil || out["ok"] != true || out["state"] != "all" {
		t.Fatalf("pause_on_exceptions: %v %v", out, err)
	}
	if p := paramsOf(t, srv, "Debugger.setPauseOnExceptions"); p["state"] != "all" {
		t.Fatalf("setPauseOnExceptions params: %v", p)
	}
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "pause_on_exceptions", "state": "sometimes"}); out["ok"] != false {
		t.Fatalf("bad state: %v", out)
	}
	push(t, srv, conn, "Debugger.paused", pausedEvent("cf0", ""))
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "hit", "wait_ms": 500}); out["ok"] != true {
		t.Fatalf("hit: %v", out)
	}
	srv.SetHandler(func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if method == "Debugger.setVariableValue" {
			return nil, errors.New("Invalid scope number")
		}
		return map[string]any{}, nil
	})
	if out, _ := tool.Call(ctx, conn, map[string]any{"action": "set_variable", "variable": "x", "value": "1"}); out["error"] != "作用域序号无效：scope_index 对应 hit 返回的 scopes 下标（0 开始），local 通常是 0" {
		t.Fatalf("friendly scope error: %v", out)
	}
}

func TestNewConnectionResetsState(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	srv.SetHandler(func(context.Context, string, json.RawMessage) (any, error) {
		return map[string]any{"breakpointId": "bp1"}, nil
	})
	a := srv.Dial(ctx, t)
	b := srv.Dial(ctx, t)
	tool := New()
	t.Cleanup(tool.Stop)
	tool.Call(ctx, a, map[string]any{"action": "set_by_name", "name": "a.js", "line": 1})
	push(t, srv, a, "Debugger.paused", pausedEvent("cf0", ""))
	tool.Call(ctx, a, map[string]any{"action": "hit", "wait_ms": 500})
	out, _ := tool.Call(ctx, a, map[string]any{"action": "list"})
	if out["paused"] != true || len(out["breakpoints"].([]any)) != 1 {
		t.Fatalf("list on first connection: %v", out)
	}
	out, _ = tool.Call(ctx, b, map[string]any{"action": "list"})
	if out["paused"] != false || len(out["breakpoints"].([]any)) != 0 {
		t.Fatalf("list on new connection: %v", out)
	}
	if out, _ := tool.Call(ctx, b, map[string]any{"action": "step"}); out["ok"] != false {
		t.Fatalf("step on new connection: %v", out)
	}
	if out, _ := tool.Call(ctx, b, map[string]any{"action": "snapshot"}); out["ok"] != true {
		t.Fatalf("snapshots stay readable across connections: %v", out)
	}
	if out, _ := tool.Call(ctx, b, map[string]any{"action": "bogus"}); out["error"] != "未知 action: bogus" {
		t.Fatalf("unknown action: %v", out)
	}
	if out, _ := tool.Call(ctx, nil, map[string]any{"action": "hit"}); out["error"] != "CDP 未连接" {
		t.Fatalf("hit without connection: %v", out)
	}
	if out, _ := tool.Call(ctx, nil, nil); out["ok"] != true {
		t.Fatalf("default action list: %v", out)
	}
}

func TestWatchdogResumesAfterPauseTimeout(t *testing.T) {
	tool, srv, _ := pausedTool(t)
	// The watchdog fires 60 s after the pause; fire it now instead.
	tool.mu.Lock()
	tool.timer.Reset(0)
	tool.mu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for lastCommand(srv, "Debugger.resume") == nil {
		if time.Now().After(deadline) {
			t.Fatal("watchdog did not resume")
		}
		time.Sleep(10 * time.Millisecond)
	}
	tool.mu.Lock()
	paused := tool.timer != nil || tool.paused
	tool.mu.Unlock()
	if paused {
		t.Fatal("state still paused after the watchdog")
	}
}
