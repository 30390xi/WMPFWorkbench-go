// Package fetch pauses matching requests through the CDP Fetch domain so an
// agent can inspect or rewrite them.
//
// This file is a port of WMPFWorkbench-go native/internal/core/fetch.go
// (Apache-2.0). Changes for Linux: the tool takes the applet's bridge
// connection (root session, no session routing) and keeps its state per
// connection; the network recorder's MarkIntercepted has no counterpart here
// and is left out.
package fetch

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug/cdpkit"
)

// Tool pauses matching requests through the CDP Fetch domain so an agent can
// inspect or rewrite them. To avoid leaving the mini program stuck, only
// requests matching the configured patterns are paused and every paused request
// is auto-continued after auto_continue_ms if the agent never decides on it.
type Tool struct {
	mu        sync.Mutex
	boundConn *cdp.Session
	boundKey  string
	pending   map[string]*fetchRequest
	order     []string
	autoMS    int
	running   bool
	stop      chan struct{}
	cursor    string
	started   bool
}

type fetchRequest struct {
	ID         string
	URL        string
	Method     string
	Type       string
	Stage      string
	PausedAt   time.Time
	PostData   string
	Headers    map[string]any
	Status     int
	ResHeaders []any
}

// New returns a fetch tool; one instance serves one connection at a time.
func New() *Tool {
	return &Tool{pending: map[string]*fetchRequest{}, autoMS: 40000}
}

// Call runs one action on conn. A different connection than the previous call
// resets the pending list and the pump.
func (t *Tool) Call(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	t.bind(conn)
	switch strings.TrimSpace(cdpkit.Str(args, "action")) {
	case "enable":
		return t.enable(ctx, conn, args)
	case "disable":
		return t.disable(ctx, conn)
	case "list":
		return t.list(), nil
	case "continue":
		return t.continueRequest(ctx, conn, args)
	case "fail":
		return t.failRequest(ctx, conn, args)
	case "fulfill":
		return t.fulfillRequest(ctx, conn, args)
	case "":
		return map[string]any{"ok": false, "error": "action 必填：enable/disable/list/continue/fail/fulfill"}, nil
	default:
		return map[string]any{"ok": false, "error": "未知 action: " + cdpkit.Str(args, "action")}, nil
	}
}

// bind makes conn the connection the tool works on, resetting the state when
// it changes.
func (t *Tool) bind(conn *cdp.Session) {
	key := cdpkit.KeyOf(conn)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.boundConn == conn && t.boundKey == key {
		return
	}
	if t.stop != nil {
		close(t.stop)
		t.stop = nil
	}
	t.boundConn = conn
	t.boundKey = key
	t.pending = map[string]*fetchRequest{}
	t.order = nil
	t.autoMS = 40000
	t.running = false
	t.cursor = ""
	t.started = false
}

// send sends one command on the root session. A typed nil *cdp.Session is not
// a nil cdpkit.CDP, so it is checked here.
func (t *Tool) send(ctx context.Context, conn *cdp.Session, method string, params map[string]any) (map[string]any, error) {
	if conn == nil {
		return nil, cdpkit.ErrNotConnected
	}
	return cdpkit.SendOnConn(ctx, conn, method, params)
}

func (t *Tool) enable(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	autoMS := 40000
	if v, ok := args["auto_continue_ms"]; ok {
		autoMS = cdpkit.IntValue(v)
	}
	if autoMS < 1000 || autoMS > 120000 {
		autoMS = 40000
	}
	patterns := []any{}
	if list, ok := args["patterns"].([]any); ok {
		for _, item := range list {
			switch v := item.(type) {
			case string:
				if v != "" {
					patterns = append(patterns, map[string]any{"urlPattern": v, "requestStage": "Request"})
				}
			case map[string]any:
				stage, _ := v["requestStage"].(string)
				if stage == "" {
					stage = "Request"
				}
				patterns = append(patterns, map[string]any{"urlPattern": v["urlPattern"], "requestStage": stage})
			}
		}
	}
	if len(patterns) == 0 {
		patterns = []any{map[string]any{"urlPattern": "*", "requestStage": "Request"}}
	}
	if _, err := t.send(ctx, conn, "Fetch.enable", map[string]any{
		"patterns": patterns, "handleAuthRequests": false,
	}); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.mu.Lock()
	t.autoMS = autoMS
	if t.stop != nil {
		close(t.stop)
	}
	t.stop = make(chan struct{})
	t.cursor = ""
	t.started = false
	stop := t.stop
	t.running = true
	t.mu.Unlock()
	go t.pump(conn, stop)
	return map[string]any{"ok": true, "patterns": patterns, "auto_continue_ms": autoMS,
		"hint": "只暂停匹配的请求；超时未处理会自动放行。用 action=list 查看挂起请求，continue/fail/fulfill 处理"}, nil
}

// pump consumes Fetch.requestPaused events and auto-continues expired requests.
func (t *Tool) pump(conn *cdp.Session, stop chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		since := ""
		t.mu.Lock()
		if t.stop != stop {
			t.mu.Unlock()
			cancel()
			return
		}
		if !t.started {
			since = "now"
		} else {
			since = t.cursor
		}
		t.mu.Unlock()
		page, err := conn.Buffer.Read(readCtx, cdp.ReadOptions{
			Methods: []string{"Fetch.requestPaused"}, Limit: 20, Since: since,
			WaitMS: 1000, MaxBytes: 40000,
		})
		cancel()
		select {
		case <-stop:
			return
		default:
		}
		if err != nil {
			if errors.Is(err, cdp.ErrCursor) {
				t.mu.Lock()
				if t.stop == stop {
					t.cursor = ""
					t.started = false
				}
				t.mu.Unlock()
			}
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		if page.ConnectionState == "closed" && len(page.Events) == 0 {
			t.mu.Lock()
			if t.stop == stop {
				t.running = false
			}
			t.mu.Unlock()
			return
		}
		t.mu.Lock()
		if t.stop != stop {
			t.mu.Unlock()
			return
		}
		t.cursor = page.NextCursor
		t.started = true
		for _, ev := range page.Events {
			t.addLocked(ev)
		}
		expired := t.expiredLocked(time.Now())
		t.mu.Unlock()
		for _, req := range expired {
			sendCtx, sendCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = conn.Send(sendCtx, "Fetch.continueRequest",
				map[string]any{"requestId": req.ID}, "")
			sendCancel()
			t.drop(req.ID)
		}
	}
}

func (t *Tool) addLocked(ev map[string]any) {
	params, _ := ev["params"].(map[string]any)
	if params == nil {
		return
	}
	id, _ := params["requestId"].(string)
	if id == "" {
		return
	}
	if _, exists := t.pending[id]; exists {
		return
	}
	req := &fetchRequest{ID: id, PausedAt: time.Now()}
	if r, ok := params["request"].(map[string]any); ok {
		req.URL, _ = r["url"].(string)
		req.Method, _ = r["method"].(string)
		if h, ok := r["headers"].(map[string]any); ok {
			req.Headers = h
		}
		if pd, ok := r["postData"].(string); ok {
			req.PostData = pd
		}
	}
	if typ, ok := params["resourceType"].(string); ok {
		req.Type = typ
	}
	if s, ok := params["responseStatusCode"].(float64); ok {
		req.Status = int(s)
		if rh, ok := params["responseHeaders"].([]any); ok {
			req.ResHeaders = rh
		}
		req.Stage = "Response"
	} else {
		req.Stage = "Request"
	}
	t.pending[id] = req
	t.order = append(t.order, id)
}

func (t *Tool) expiredLocked(now time.Time) []*fetchRequest {
	var out []*fetchRequest
	for id, req := range t.pending {
		if now.Sub(req.PausedAt) >= time.Duration(t.autoMS)*time.Millisecond {
			out = append(out, req)
			delete(t.pending, id)
		}
	}
	return out
}

func (t *Tool) list() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	items := []any{}
	for _, id := range t.order {
		req, ok := t.pending[id]
		if !ok {
			continue
		}
		row := map[string]any{"request_id": req.ID, "url": req.URL, "method": req.Method,
			"type": req.Type, "stage": req.Stage, "paused_ms": time.Since(req.PausedAt).Milliseconds()}
		if req.Status > 0 {
			row["status"] = req.Status
		}
		if req.PostData != "" {
			row["post_data"] = req.PostData
		}
		items = append(items, row)
	}
	return map[string]any{"ok": true, "count": len(items), "pending": items,
		"auto_continue_ms": t.autoMS, "running": t.running}
}

func (t *Tool) continueRequest(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	id := strings.TrimSpace(cdpkit.Str(args, "request_id"))
	if id == "" {
		return map[string]any{"ok": false, "error": "request_id 必填（从 list 获取）"}, nil
	}
	params := map[string]any{"requestId": id}
	if url := strings.TrimSpace(cdpkit.Str(args, "url")); url != "" {
		params["url"] = url
	}
	if method := strings.TrimSpace(cdpkit.Str(args, "method")); method != "" {
		params["method"] = method
	}
	if postData := cdpkit.Str(args, "post_data"); postData != "" {
		params["postData"] = base64.StdEncoding.EncodeToString([]byte(postData))
	}
	if _, err := t.send(ctx, conn, "Fetch.continueRequest", params); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.drop(id)
	return map[string]any{"ok": true, "continued": id}, nil
}

func (t *Tool) failRequest(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	id := strings.TrimSpace(cdpkit.Str(args, "request_id"))
	if id == "" {
		return map[string]any{"ok": false, "error": "request_id 必填"}, nil
	}
	reason := strings.TrimSpace(cdpkit.Str(args, "error_reason"))
	if reason == "" {
		reason = "Failed"
	}
	if _, err := t.send(ctx, conn, "Fetch.failRequest",
		map[string]any{"requestId": id, "errorReason": reason}); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.drop(id)
	return map[string]any{"ok": true, "failed": id, "reason": reason}, nil
}

func (t *Tool) fulfillRequest(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	id := strings.TrimSpace(cdpkit.Str(args, "request_id"))
	if id == "" {
		return map[string]any{"ok": false, "error": "request_id 必填"}, nil
	}
	code := 200
	if v, ok := args["status"]; ok {
		code = cdpkit.IntValue(v)
	}
	if code < 100 || code > 599 {
		code = 200
	}
	headers := []any{}
	if list, ok := args["headers"].([]any); ok {
		headers = list
	}
	body := ""
	if b := cdpkit.Str(args, "body"); b != "" {
		body = base64.StdEncoding.EncodeToString([]byte(b))
	}
	params := map[string]any{"requestId": id, "responseCode": code,
		"responseHeaders": headers, "body": body}
	if _, err := t.send(ctx, conn, "Fetch.fulfillRequest", params); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.drop(id)
	return map[string]any{"ok": true, "fulfilled": id, "status": code}, nil
}

func (t *Tool) drop(id string) {
	t.mu.Lock()
	delete(t.pending, id)
	if len(t.order) > 0 {
		kept := t.order[:0]
		for _, existing := range t.order {
			if existing != id {
				kept = append(kept, existing)
			}
		}
		t.order = kept
	}
	t.mu.Unlock()
}

func (t *Tool) disable(ctx context.Context, conn *cdp.Session) (map[string]any, error) {
	// Release anything still paused before turning the domain off.
	t.mu.Lock()
	ids := make([]string, 0, len(t.pending))
	for id := range t.pending {
		ids = append(ids, id)
	}
	t.mu.Unlock()
	for _, id := range ids {
		if _, err := t.send(ctx, conn, "Fetch.continueRequest",
			map[string]any{"requestId": id}); err == nil {
			t.drop(id)
		}
	}
	_, disableErr := t.send(ctx, conn, "Fetch.disable", nil)
	// Always stop the local pump even if the CDP connection is already gone so
	// an orphaned goroutine cannot keep spinning.
	t.mu.Lock()
	if t.stop != nil {
		close(t.stop)
		t.stop = nil
	}
	t.running = false
	t.pending = map[string]*fetchRequest{}
	t.order = nil
	t.mu.Unlock()
	if disableErr != nil {
		return map[string]any{"ok": false, "error": disableErr.Error()}, nil
	}
	return map[string]any{"ok": true, "disabled": true, "released": len(ids)}, nil
}

// Stop releases the pump goroutine and lets the domain go when the connection
// closes.
func (t *Tool) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stop != nil {
		close(t.stop)
		t.stop = nil
	}
	t.running = false
}
