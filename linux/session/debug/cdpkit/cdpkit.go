// Package cdpkit holds the helpers the reference workbench's CDP tools share
// (WMPFWorkbench-go native/internal/core: service.go, network.go and
// breakpoint.go, Apache-2.0). The Linux ports of those tools use the same
// functions and answer with the same texts.
package cdpkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"wmpf-lab/bridge/cdp"
)

// CDP is what the tools need from a connection: the bridge's cdp.Session.
type CDP interface {
	Send(ctx context.Context, method string, params any, sessionID string) (json.RawMessage, error)
}

// ErrNotConnected is what sendOnConn returns without a connection.
var ErrNotConnected = errors.New("CDP 未连接，先调用 cdp_connect")

// Args decodes a tool's arguments object; missing arguments are an empty object.
func Args(raw json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	if len(bytes.TrimSpace(raw)) == 0 || string(raw) == "null" {
		return args, nil
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("arguments: %w", err)
	}
	return args, nil
}

func Str(args map[string]any, key string) string { v, _ := args[key].(string); return v }

func Integer(args map[string]any, key string) int {
	switch n := args[key].(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

func Boolean(args map[string]any, key string) bool { b, _ := args[key].(bool); return b }

// NotConnected is the result of a tool called while no applet has a debug
// channel.
func NotConnected() map[string]any {
	return map[string]any{"ok": false, "error": "当前无可用 CDP 会话：请先调用 launch(appid=..., wait_ready=true) 等待就绪，或传已运行会话的 session_id"}
}

// KeyOf identifies a connection; a tool keeps its per-connection state under it.
func KeyOf(conn *cdp.Session) string {
	if conn == nil {
		return ""
	}
	return fmt.Sprintf("%p", conn)
}

// SendOnConn sends one command on the root session and returns its result
// object. A nil connection is ErrNotConnected.
func SendOnConn(ctx context.Context, conn CDP, method string, params map[string]any) (map[string]any, error) {
	if conn == nil || reflect.ValueOf(conn).Kind() == reflect.Ptr && reflect.ValueOf(conn).IsNil() {
		return nil, ErrNotConnected
	}
	rawParams := "{}"
	if params != nil {
		if b, err := json.Marshal(params); err == nil {
			rawParams = string(b)
		}
	}
	raw, err := conn.Send(ctx, method, json.RawMessage(rawParams), "")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	result := map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, fmt.Errorf("%s 响应解析失败: %w", method, err)
		}
	}
	return result, nil
}

func IntValue(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

var remoteObjectKeys = []string{"type", "subtype", "className", "description", "value", "objectId", "unserializableValue"}

// NormalizeRemoteObject keeps the RemoteObject fields the reference keeps.
func NormalizeRemoteObject(value map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range remoteObjectKeys {
		if v, ok := value[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

// NormalizeException keeps the text, line and exception of exceptionDetails.
func NormalizeException(exc map[string]any) map[string]any {
	out := map[string]any{}
	if text, ok := exc["text"].(string); ok {
		out["text"] = text
	}
	if line, ok := exc["lineNumber"]; ok {
		out["line"] = line
	}
	if ex, ok := exc["exception"].(map[string]any); ok {
		out["exception"] = NormalizeRemoteObject(ex)
	}
	return out
}
