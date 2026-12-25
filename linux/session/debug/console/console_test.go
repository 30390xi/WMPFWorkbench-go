package console

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"wmpf-lab/session/debug/cdptest"
)

func TestEvalReturnsTextAndType(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	srv.SetHandler(func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if method != "Runtime.evaluate" {
			t.Errorf("unexpected command %s", method)
		}
		var p map[string]any
		json.Unmarshal(params, &p)
		if p["expression"] != "1 + 2" || p["returnByValue"] != true || p["generatePreview"] != true {
			t.Errorf("params: %v", p)
		}
		return map[string]any{"result": map[string]any{"type": "number", "value": 3.0, "unserializableValue": nil}}, nil
	})
	conn := srv.Dial(ctx, t)
	out, err := Eval(ctx, conn, map[string]any{"expression": " 1 + 2 "})
	if err != nil {
		t.Fatal(err)
	}
	if out["ok"] != true || out["expression"] != "1 + 2" || out["text"] != "3" {
		t.Fatalf("Eval: %v", out)
	}
	res := out["result"].(map[string]any)
	if res["type"] != "number" || res["value"] != 3.0 {
		t.Fatalf("result: %v", res)
	}
	if _, has := res["objectId"]; has {
		t.Fatalf("absent fields stay absent: %v", res)
	}
	if cmds := srv.Commands(); len(cmds) != 1 || cmds[0].SessionID != "" {
		t.Fatalf("commands: %v", cmds)
	}

	// Objects render as their description and keep the objectId for expansion.
	srv.SetHandler(func(context.Context, string, json.RawMessage) (any, error) {
		return map[string]any{"result": map[string]any{"type": "object", "className": "Array", "description": "Array(2)", "objectId": "o9"}}, nil
	})
	out, _ = Eval(ctx, conn, map[string]any{"expression": "[1,2]"})
	if out["text"] != "Array(2)" || out["result"].(map[string]any)["objectId"] != "o9" {
		t.Fatalf("object: %v", out)
	}
	srv.SetHandler(func(context.Context, string, json.RawMessage) (any, error) {
		return map[string]any{"result": map[string]any{"type": "string", "value": "hi"}}, nil
	})
	out, _ = Eval(ctx, conn, map[string]any{"expression": "'hi'"})
	if out["text"] != "hi" {
		t.Fatalf("string: %v", out)
	}
	srv.SetHandler(func(context.Context, string, json.RawMessage) (any, error) {
		return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
	})
	out, _ = Eval(ctx, conn, map[string]any{"expression": "u"})
	if out["text"] != "<undefined>" {
		t.Fatalf("undefined: %v", out)
	}
}

func TestEvalExceptionIsNormalized(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	srv.SetHandler(func(context.Context, string, json.RawMessage) (any, error) {
		return map[string]any{"result": map[string]any{"type": "object", "objectId": "e1"},
			"exceptionDetails": map[string]any{"text": "Uncaught", "lineNumber": 4.0, "columnNumber": 1.0,
				"exception": map[string]any{"type": "object", "className": "Error", "description": "Error: boom", "objectId": "e1"}}}, nil
	})
	conn := srv.Dial(ctx, t)
	out, err := Eval(ctx, conn, map[string]any{"expression": "boom"})
	if err != nil || out["ok"] != false {
		t.Fatalf("Eval: %v %v", out, err)
	}
	exc := out["exception"].(map[string]any)
	if exc["text"] != "Uncaught" || exc["line"] != 4.0 {
		t.Fatalf("exception: %v", exc)
	}
	if inner := exc["exception"].(map[string]any); inner["description"] != "Error: boom" || inner["objectId"] != "e1" {
		t.Fatalf("inner exception: %v", inner)
	}
	if _, has := exc["columnNumber"]; has {
		t.Fatal("columnNumber is not kept")
	}
}

func TestEvalArgumentErrors(t *testing.T) {
	ctx := context.Background()
	out, err := Eval(ctx, nil, map[string]any{"expression": "1"})
	if err != nil || out["ok"] != false {
		t.Fatalf("nil connection: %v %v", out, err)
	}
	srv := cdptest.New(t)
	conn := srv.Dial(ctx, t)
	if out, _ := Eval(ctx, conn, nil); out["error"] != "expression 必填" {
		t.Fatalf("missing expression: %v", out)
	}
	srv.SetHandler(func(context.Context, string, json.RawMessage) (any, error) {
		return nil, &cdpError{"Execution context was destroyed."}
	})
	out, _ = Eval(ctx, conn, map[string]any{"expression": "1"})
	if out["ok"] != false || !strings.Contains(out["error"].(string), "Execution context was destroyed.") {
		t.Fatalf("CDP error: %v", out)
	}
}

type cdpError struct{ msg string }

func (e *cdpError) Error() string { return e.msg }

func TestScriptsListAndPage(t *testing.T) {
	ctx := context.Background()
	srv := cdptest.New(t)
	conn := srv.Dial(ctx, t)
	// Wait until the client subscribed so the events are not lost.
	srv.SetHandler(func(context.Context, string, json.RawMessage) (any, error) {
		return map[string]any{}, nil
	})
	srv.Push("Debugger.scriptParsed", map[string]any{"scriptId": "s1", "url": "app-service.js", "length": 6.0}, "")
	srv.Push("Debugger.scriptParsed", map[string]any{"scriptId": "s2", "url": "WAServiceMainContext.js", "length": 3.0}, "")
	deadline := time.Now().Add(3 * time.Second)
	for len(conn.Buffer.Scripts()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	out, err := Scripts(ctx, conn, nil)
	if err != nil || out["ok"] != true || out["count"] != 2 {
		t.Fatalf("Scripts list: %v %v", out, err)
	}
	items := out["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["scriptId"] != "s1" || items[0].(map[string]any)["length"] != 6.0 {
		t.Fatalf("items: %v", items)
	}
	if out["index"].(map[string]any)["entries"] != 2 {
		t.Fatalf("index: %v", out["index"])
	}

	source := "func你好world"
	srv.SetHandler(func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if method != "Debugger.getScriptSource" {
			t.Errorf("unexpected %s", method)
		}
		var p map[string]any
		json.Unmarshal(params, &p)
		if p["scriptId"] != "s1" && p["scriptId"] != "s2" {
			t.Errorf("scriptId: %v", p)
		}
		if p["scriptId"] == "s1" {
			return map[string]any{"scriptSource": source}, nil
		}
		return map[string]any{"scriptSource": "abc"}, nil
	})
	out, err = Scripts(ctx, conn, map[string]any{"script_id": "s1", "offset": 4, "max_bytes": 4})
	if err != nil || out["scriptSource"] != "你好wo" || out["total_bytes"] != 11 || out["returned_bytes"] != 4 || out["truncated"] != true || out["next_offset"] != 8 {
		t.Fatalf("page by script_id: %v %v", out, err)
	}
	out, err = Scripts(ctx, conn, map[string]any{"url": "WAServiceMainContext.js", "max_bytes": 40000})
	if err != nil || out["scriptSource"] != "abc" || out["truncated"] != false || out["next_offset"] != nil {
		t.Fatalf("page by url: %v %v", out, err)
	}
	out, err = Scripts(ctx, conn, map[string]any{"script_id": "s1", "offset": 100, "max_bytes": 5})
	if err != nil || out["scriptSource"] != "" || out["returned_bytes"] != 0 || out["truncated"] != false {
		t.Fatalf("offset past end: %v %v", out, err)
	}
	if _, err = Scripts(ctx, conn, map[string]any{"script_id": "s1"}); err == nil || err.Error() != "offset 应 ≥ 0，max_bytes 应为 1–40000" {
		t.Fatalf("max_bytes missing: %v", err)
	}
	if _, err = Scripts(ctx, conn, map[string]any{"url": "nope.js", "max_bytes": 10}); err == nil || err.Error() != "找不到该 URL 的脚本" {
		t.Fatalf("unknown url: %v", err)
	}
	if out, _ := Scripts(ctx, nil, nil); out["ok"] != false {
		t.Fatalf("nil connection: %v", out)
	}
}
