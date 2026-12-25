// Package console evaluates JavaScript in the applet's top document the way
// the reference workbench's console.eval tool does.
//
// Port of WMPFWorkbench-go native/internal/core/console.go (Apache-2.0),
// consoleEval and consoleText only. Changes for the Linux runtime: the
// connection is a parameter instead of being resolved through a Service; the
// applet's app-service context is the top document's iframe[name=app], so
// expressions that need `wx` reach it through that iframe. console.list is
// not ported (the Linux runtime has its own).
package console

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug/cdpkit"
)

// Eval evaluates an expression in the page context and returns the
// console-style rendering plus the raw remote object. Handy for agents that
// want a value without parsing Runtime.evaluate themselves.
func Eval(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	expression := strings.TrimSpace(cdpkit.Str(args, "expression"))
	if expression == "" {
		return map[string]any{"ok": false, "error": "expression 必填"}, nil
	}
	if conn == nil {
		return cdpkit.NotConnected(), nil
	}
	params, _ := json.Marshal(map[string]any{
		"expression": expression, "returnByValue": true, "generatePreview": true,
	})
	raw, err := conn.Send(ctx, "Runtime.evaluate", json.RawMessage(params), "")
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	var response map[string]any
	if err := json.Unmarshal(raw, &response); err != nil {
		return map[string]any{"ok": false, "error": "响应解析失败: " + err.Error()}, nil
	}
	out := map[string]any{"ok": true, "expression": expression}
	if obj, ok := response["result"].(map[string]any); ok {
		out["result"] = cdpkit.NormalizeRemoteObject(obj)
		out["text"] = consoleText(obj)
	}
	if exc, ok := response["exceptionDetails"].(map[string]any); ok && exc != nil {
		out["ok"] = false
		out["exception"] = cdpkit.NormalizeException(exc)
	}
	return out, nil
}

// consoleText renders one RemoteObject the way the console would.
func consoleText(obj map[string]any) string {
	if desc, ok := obj["description"].(string); ok && desc != "" {
		return desc
	}
	if v, ok := obj["value"]; ok {
		if text, ok := v.(string); ok {
			return text
		}
		return fmt.Sprint(v)
	}
	if subtype, ok := obj["subtype"].(string); ok {
		return "<" + subtype + ">"
	}
	if kind, ok := obj["type"].(string); ok {
		return "<" + kind + ">"
	}
	return ""
}
