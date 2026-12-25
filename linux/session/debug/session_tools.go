package debug

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug/cdpkit"
)

// localTargets runs cdp_local_targets: without base, the runtime's own
// targets; with a loopback HTTP base, what its standard discovery reports.
func (s *Service) localTargets(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := cdpkit.Args(raw)
	if err != nil {
		return nil, err
	}
	base := cdpkit.Str(args, "base")
	if base == "" {
		rows := []any{}
		if ws, appID := s.source.Websocket(), s.source.ActiveAppID(); ws != "" && appID != "" {
			rows = append(rows, map[string]any{
				"id": appID, "appid": appID, "launched_appid": appID, "jumped": false,
				"type": "page", "webSocketDebuggerUrl": ws,
			})
		}
		return map[string]any{"targets": rows, "source": "owned_runtime"}, nil
	}
	if !isLoopbackURL(base) {
		return map[string]any{"base": base, "grade": "blocked", "error": "CDP 发现仅允许本机回环地址（127.0.0.1 / localhost / ::1）"}, nil
	}
	var targets, version any
	err = getJSON(ctx, base, "/json/list", &targets)
	if err == nil {
		err = getJSON(ctx, base, "/json/version", &version)
	}
	if err != nil {
		return map[string]any{"base": base, "grade": "blocked", "error": err.Error()}, nil
	}
	// The bridge lists its runtime without app identity; the session knows it.
	if appID := s.source.ActiveAppID(); appID != "" {
		if list, ok := targets.([]any); ok {
			for _, item := range list {
				if target, ok := item.(map[string]any); ok && target["appid"] == nil {
					target["appid"], target["launched_appid"], target["jumped"] = appID, appID, false
				}
			}
		}
	}
	return map[string]any{"base": base, "version": version, "targets": targets}, nil
}

// connectTool runs cdp_connect: idempotent, it reuses a healthy connection to
// the same endpoint.
func (s *Service) connectTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := cdpkit.Args(raw)
	if err != nil {
		return nil, err
	}
	base := cdpkit.Str(args, "base")
	sid := strings.TrimSpace(cdpkit.Str(args, "session_id"))
	if sid != "" {
		ws := s.sessionWebsocket(sid)
		if ws == "" {
			return map[string]any{"ok": false, "error": "会话未就绪或不存在", "session_id": sid}, nil
		}
		base = ws
	}
	result, err := s.connectTo(ctx, base, cdpkit.Str(args, "target_substr"))
	if err != nil {
		return nil, err
	}
	if sid != "" {
		if row, ok := result.(map[string]any); ok {
			row["session_id"] = sid
		}
	}
	return result, nil
}

// preferredBase is the endpoint cdp_connect uses when the caller names none:
// the active applet's.
func (s *Service) preferredBase(base string) string {
	if base != "" {
		return base
	}
	return s.source.Websocket()
}

// connectTo connects to base, a loopback WebSocket or HTTP discovery base,
// picking the first target whose URL or title contains substr.
func (s *Service) connectTo(ctx context.Context, base, substr string) (any, error) {
	base = s.preferredBase(base)
	if base == "" {
		return map[string]any{"ok": false, "error": "请先独立启动并等待会话调试连接就绪"}, nil
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, errors.New("invalid CDP base")
	}
	if !isLoopbackURL(base) {
		return nil, errors.New("CDP 连接仅允许本机回环地址（127.0.0.1 / localhost / ::1）")
	}
	target := map[string]any{"id": "owned-runtime", "type": "page", "webSocketDebuggerUrl": base}
	ws := base
	switch u.Scheme {
	case "http", "https":
		var targets []map[string]any
		if err := getJSON(ctx, base, "/json/list", &targets); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		target = nil
		for _, item := range targets {
			if v, ok := item["webSocketDebuggerUrl"].(string); ok && v != "" && isLoopbackURL(v) && strings.Contains(fmt.Sprint(item["url"], item["title"]), substr) {
				target, ws = item, v
				break
			}
		}
		if target == nil {
			return map[string]any{"ok": false, "error": "没有可用的 CDP 目标"}, nil
		}
	default:
		if u.Scheme != "ws" && u.Scheme != "wss" {
			return nil, errors.New("invalid CDP scheme")
		}
	}
	// The active applet's own channel is the connection to reuse.
	if ws == s.source.Websocket() {
		conn, _, err := s.connect(ctx)
		if err != nil || !reusable(ctx, conn) {
			return map[string]any{"ok": false, "error": "CDP 连接失败"}, nil
		}
		return map[string]any{"ok": true, "target": target, "version": userAgent(ctx, conn), "reused": true}, nil
	}
	s.mu.Lock()
	existing := s.others[ws]
	s.mu.Unlock()
	if reusable(ctx, existing) {
		return map[string]any{"ok": true, "target": target, "version": userAgent(ctx, existing), "reused": true}, nil
	}
	conn, err := cdp.Dial(ctx, ws)
	if err != nil {
		return map[string]any{"ok": false, "error": "CDP 连接失败"}, nil
	}
	version := userAgent(ctx, conn)
	s.mu.Lock()
	previous := s.others[ws]
	s.others[ws] = conn
	s.mu.Unlock()
	if previous != nil && previous != conn {
		previous.Close()
	}
	return map[string]any{"ok": true, "target": target, "version": version}, nil
}

// selectTool runs cdp_select: with one runtime session, selecting another
// session than the active applet fails instead of switching.
func (s *Service) selectTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := cdpkit.Args(raw)
	if err != nil {
		return nil, err
	}
	sid := strings.TrimSpace(cdpkit.Str(args, "session_id"))
	if sid == "" {
		return map[string]any{"ok": false, "error": "session_id 必填"}, nil
	}
	ws := s.sessionWebsocket(sid)
	if ws == "" {
		return map[string]any{"ok": false, "session_id": sid, "error": "会话未就绪或不存在"}, nil
	}
	conn, _, err := s.connect(ctx)
	if err != nil || !reusable(ctx, conn) {
		message := "会话调试桥不可用（可能已关闭）"
		if err != nil {
			message += ": " + err.Error()
		}
		return map[string]any{"ok": false, "session_id": sid, "cdp_websocket": ws, "error": message}, nil
	}
	return map[string]any{"ok": true, "session_id": sid, "cdp_websocket": ws, "reused": true}, nil
}
