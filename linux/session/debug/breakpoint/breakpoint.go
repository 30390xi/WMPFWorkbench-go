// Package breakpoint wraps the CDP Debugger domain into a small, discoverable
// tool. All commands are plain CDP; the value here is per-connection state,
// safe ordering and friendly errors, not new protocol features.
//
// Port of WMPFWorkbench-go native/internal/core/breakpoint.go (Apache-2.0).
// Changes for the Linux runtime: the connection is passed to Call instead of
// being looked up through a Service (one bridge connection per applet,
// commands on the root session); per-connection state is keyed by
// cdpkit.KeyOf; the bridge keeps skip-all-pauses on, so an installed
// breakpoint turns it off and removing the last one turns it back on; Stop
// ends the pause watchdog.
package breakpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug/cdpkit"
)

// Tool is the breakpoint tool. State is keyed by the active *cdp.Session: a
// bridge reconnect produces a new session and resets cursor/pause state,
// because CDP event cursors are bound to one connection and breakpoints
// belong to the connection that created them.
type Tool struct {
	ctx     context.Context // ended by Stop
	stop    context.CancelFunc
	mu      sync.Mutex
	wg      sync.WaitGroup
	connKey string
	cursor  string
	paused  bool
	last    []any
	hits    map[string]map[string]any // breakpointId -> info
	snaps   map[string]*snapshot      // snapshotId -> captured pause state
	order   []string
	timer   *time.Timer
}

// snapshot keeps a paused stack and its variables so they stay readable after
// resume (CDP objectIds become invalid once execution continues).
type snapshot struct {
	ID        string
	TakenAt   time.Time
	Reason    string
	Frames    []any
	Variables []any
}

// New returns a tool ready to use.
func New() *Tool {
	ctx, stop := context.WithCancel(context.Background())
	return &Tool{ctx: ctx, stop: stop,
		hits: map[string]map[string]any{}, snaps: map[string]*snapshot{}}
}

// Stop ends the pause watchdog and any source launch still running.
func (t *Tool) Stop() {
	t.stop()
	t.mu.Lock()
	t.stopTimerLocked()
	t.mu.Unlock()
	t.wg.Wait()
}

var sourceURLSafe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

const notConnected = "CDP 未连接"

// state returns the state for the given connection, resetting it when the
// connection changed (reconnect or session switch). Callers must not call it
// while holding t.mu.
func (t *Tool) state(conn *cdp.Session) (cursor string, paused bool, frames []any) {
	key := cdpkit.KeyOf(conn)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.connKey != key {
		t.connKey = key
		t.cursor, t.paused, t.last = "", false, nil
		// Breakpoints belong to the connection that created them.
		t.hits = map[string]map[string]any{}
	}
	return t.cursor, t.paused, t.last
}

func (t *Tool) saveCursor(conn *cdp.Session, cursor string) {
	t.state(conn)
	if cursor != "" {
		t.mu.Lock()
		t.cursor = cursor
		t.mu.Unlock()
	}
}

const defaultPauseWatchdog = 60 * time.Second

func (t *Tool) stopTimerLocked() {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
}

func (t *Tool) savePause(conn *cdp.Session, cursor string, frames []any) {
	t.state(conn)
	key := cdpkit.KeyOf(conn)
	t.mu.Lock()
	t.cursor = cursor
	if len(frames) > 0 {
		t.paused = true
		t.last = frames
		t.stopTimerLocked()
		t.timer = time.AfterFunc(defaultPauseWatchdog, func() {
			t.mu.Lock()
			if !t.paused || t.connKey != key {
				t.mu.Unlock()
				return
			}
			t.paused = false
			t.last = nil
			t.timer = nil
			t.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = cdpkit.SendOnConn(ctx, conn, "Debugger.resume", nil)
		})
	}
	t.mu.Unlock()
}

func (t *Tool) clearPause(conn *cdp.Session) {
	t.state(conn)
	t.mu.Lock()
	t.stopTimerLocked()
	t.paused = false
	t.last = nil
	t.mu.Unlock()
}

// Call runs one action (default "list").
func (t *Tool) Call(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	if args == nil {
		args = map[string]any{}
	}
	action := strings.TrimSpace(cdpkit.Str(args, "action"))
	if action == "" {
		action = "list"
	}
	switch action {
	case "set_by_name":
		return t.setName(ctx, conn, args)
	case "set_by_script":
		return t.setScript(ctx, conn, args)
	case "hit":
		return t.hit(ctx, conn, args)
	case "step":
		return t.step(ctx, conn, args)
	case "inspect":
		return t.inspect(ctx, conn, args)
	case "resume":
		return t.resume(ctx, conn)
	case "remove":
		return t.remove(ctx, conn, args)
	case "pause_on_exceptions":
		return t.pauseOnExceptions(ctx, conn, args)
	case "evaluate":
		return t.evaluate(ctx, conn, args)
	case "set_variable":
		return t.setVariable(ctx, conn, args)
	case "snapshot":
		return t.readSnapshot(args), nil
	case "snapshots":
		return t.listSnapshots(), nil
	case "list":
		return t.list(conn), nil
	default:
		return map[string]any{"ok": false, "error": "未知 action: " + action}, nil
	}
}

func (t *Tool) send(ctx context.Context, conn *cdp.Session, method string, params map[string]any) (map[string]any, error) {
	return cdpkit.SendOnConn(ctx, conn, method, params)
}

// urlPattern builds a regex matching "<name>.js" literally. A trailing ".js"
// in name is stripped so "foo.js" does not become "foo\.js\.js".
func urlPattern(name string) string {
	name = strings.TrimSuffix(name, ".js")
	return regexp.QuoteMeta(name) + `\.js`
}

// arm turns skip-all-pauses off: the bridge keeps it on, so an explicitly
// installed breakpoint must lift it before the target runs.
func (t *Tool) arm(ctx context.Context, conn *cdp.Session) {
	_, _ = t.send(ctx, conn, "Debugger.setSkipAllPauses", map[string]any{"skip": false})
}

// markCursor records the buffer position before any source runs, so a pause
// that happens during execution is still visible to a later hit().
func (t *Tool) markCursor(ctx context.Context, conn *cdp.Session) {
	if page, err := conn.Buffer.Read(ctx, cdp.ReadOptions{Limit: 1, Since: "now"}); err == nil {
		t.saveCursor(conn, page.NextCursor)
	}
}

func lineColumn(args map[string]any) (line, column int, ok bool) {
	if v, ok := args["line"]; ok {
		line = cdpkit.IntValue(v)
	}
	if v, ok := args["column"]; ok {
		column = cdpkit.IntValue(v)
	}
	return line, column, line >= 0 && column >= 0
}

func condition(args map[string]any) string { return strings.TrimSpace(cdpkit.Str(args, "condition")) }

func (t *Tool) setName(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	name := strings.TrimSpace(cdpkit.Str(args, "name"))
	if name == "" || !sourceURLSafe.MatchString(name) {
		return map[string]any{"ok": false, "error": "name 必填，仅允许字母数字 _ . -"}, nil
	}
	line, column, ok := lineColumn(args)
	if !ok {
		return map[string]any{"ok": false, "error": "line/column 必须 ≥ 0"}, nil
	}
	if conn == nil {
		return map[string]any{"ok": false, "error": cdpkit.ErrNotConnected.Error()}, nil
	}
	// Reset stale per-connection state before touching this connection.
	t.state(conn)
	if _, err := t.send(ctx, conn, "Debugger.enable", nil); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.arm(ctx, conn)
	t.markCursor(ctx, conn)
	// Install the breakpoint before running the source; otherwise the script has
	// already finished and the breakpoint can never be hit.
	params := map[string]any{"urlRegex": urlPattern(name), "lineNumber": line, "columnNumber": column}
	if c := condition(args); c != "" {
		params["condition"] = c
	}
	result, err := t.send(ctx, conn, "Debugger.setBreakpointByUrl", params)
	if err != nil {
		return map[string]any{"ok": false, "error": friendlyBreakpointError(err, column)}, nil
	}
	id, _ := result["breakpointId"].(string)
	if id == "" {
		return map[string]any{"ok": false, "error": "断点未创建：运行时未返回 breakpointId"}, nil
	}
	t.mu.Lock()
	t.hits[id] = map[string]any{"id": id, "by": "name", "name": name,
		"line": line, "column": column, "locations": result["locations"],
		"condition": params["condition"], "note": strings.TrimSpace(cdpkit.Str(args, "note"))}
	t.mu.Unlock()
	// Execute the source asynchronously: a paused runtime makes Runtime.evaluate
	// block until resume, so this call would otherwise hang the tool.
	launched := false
	if source := strings.TrimSpace(cdpkit.Str(args, "source")); source != "" {
		expr := source + "\n//# sourceURL=" + strings.TrimSuffix(name, ".js") + ".js"
		raw, _ := json.Marshal(map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": false})
		t.wg.Add(1)
		go func() {
			defer t.wg.Done()
			defer func() { _ = recover() }()
			runCtx, cancel := context.WithTimeout(t.ctx, 30*time.Second)
			defer cancel()
			_, _ = conn.Send(runCtx, "Runtime.evaluate", json.RawMessage(raw), "")
		}()
		launched = true
	}
	return map[string]any{"ok": true, "breakpoint_id": id, "name": name,
		"line": line, "column": column, "locations": result["locations"],
		"source_launched": launched,
		"hint":            "脚本已异步执行；用 action=hit 读取命中栈帧。locations 为空表示同名脚本尚未解析，属正常"}, nil
}

func (t *Tool) setScript(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	scriptID := strings.TrimSpace(cdpkit.Str(args, "script_id"))
	if scriptID == "" {
		return map[string]any{"ok": false, "error": "script_id 必填（从 cdp_scripts 获取）"}, nil
	}
	line, column, ok := lineColumn(args)
	if !ok {
		return map[string]any{"ok": false, "error": "line/column 必须 ≥ 0"}, nil
	}
	if conn == nil {
		return map[string]any{"ok": false, "error": cdpkit.ErrNotConnected.Error()}, nil
	}
	t.state(conn)
	if _, err := t.send(ctx, conn, "Debugger.enable", nil); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.arm(ctx, conn)
	// Record the cursor so a pause produced by the target script is readable.
	t.markCursor(ctx, conn)
	params := map[string]any{
		"location": map[string]any{"scriptId": scriptID, "lineNumber": line, "columnNumber": column},
	}
	if c := condition(args); c != "" {
		params["condition"] = c
	}
	result, err := t.send(ctx, conn, "Debugger.setBreakpoint", params)
	if err != nil {
		return map[string]any{"ok": false, "error": friendlyBreakpointError(err, column)}, nil
	}
	id, _ := result["breakpointId"].(string)
	if id == "" {
		return map[string]any{"ok": false, "error": "断点未创建：运行时未返回 breakpointId"}, nil
	}
	t.mu.Lock()
	t.hits[id] = map[string]any{"id": id, "by": "script", "script_id": scriptID,
		"line": line, "column": column, "actual_location": result["actualLocation"],
		"condition": params["condition"], "note": strings.TrimSpace(cdpkit.Str(args, "note"))}
	t.mu.Unlock()
	return map[string]any{"ok": true, "breakpoint_id": id, "script_id": scriptID,
		"line": line, "column": column, "actual_location": result["actualLocation"]}, nil
}

// hit returns the current pause. If the runtime is already paused it returns
// the existing frames instead of waiting for an event that will never come.
func (t *Tool) hit(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	if conn == nil {
		return map[string]any{"ok": false, "error": notConnected}, nil
	}
	cursor, paused, frames := t.state(conn)
	if paused && len(frames) > 0 {
		return map[string]any{"ok": true, "hit": true, "already_paused": true,
			"reason": "still_paused", "call_frames": frames, "hit_by_breakpoint": false,
			"hint": "运行时仍处于暂停状态；用 action=step 步进或 action=resume 恢复"}, nil
	}
	if _, err := t.send(ctx, conn, "Debugger.enable", nil); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.arm(ctx, conn)
	// Without a saved cursor (no set_* on this connection yet, e.g. after
	// pause_on_exceptions) a pause that already happened must not be skipped,
	// so the read below starts from the buffer's oldest event.
	waitMS := 2000
	if v, ok := args["wait_ms"]; ok {
		waitMS = cdpkit.IntValue(v)
	}
	if waitMS < 0 || waitMS > 3000 {
		waitMS = 2000
	}
	page, err := conn.Buffer.Read(ctx, readOpts(map[string]any{
		"method_filter": []any{"Debugger.paused"}, "wait_ms": waitMS, "limit": 3,
		"since": cursor,
	}, waitMS))
	if err != nil {
		if errors.Is(err, cdp.ErrCursor) {
			// The cursor belonged to a previous connection; restart from now.
			if page, rerr := conn.Buffer.Read(ctx, readOpts(map[string]any{"limit": 1, "since": "now"}, 0)); rerr == nil {
				t.saveCursor(conn, page.NextCursor)
				return map[string]any{"ok": false, "error": "断点游标已失效（连接已重连），已重置；请重新 set 后 hit",
					"cursor": page.NextCursor}, nil
			}
		}
		return map[string]any{"ok": false, "error": "等待断点失败: " + err.Error()}, nil
	}
	events := page.Events
	if len(events) == 0 {
		return map[string]any{"ok": false, "error": "等待超时，未命中断点（确认脚本已执行；若已暂停请用 action=resume）",
			"cursor": cursor}, nil
	}
	params, _ := events[len(events)-1]["params"].(map[string]any)
	parsed := parseCallFrames(params["callFrames"])
	if len(parsed) == 0 {
		return map[string]any{"ok": false,
			"error":  "收到 paused 事件但调用栈为空，可能因事件体积超过 40KB 被截断；可减少 scope 深度或重试",
			"cursor": page.NextCursor}, nil
	}
	t.savePause(conn, page.NextCursor, parsed)
	hitIDs, _ := params["hitBreakpoints"].([]any)
	counts := t.countHits(hitIDs)
	snapshotID, snapshot := t.captureSnapshot(ctx, conn, parsed, cdpkit.Str(params, "reason"))
	return map[string]any{"ok": true, "hit": true, "reason": params["reason"],
			"hit_breakpoints":   params["hitBreakpoints"],
			"hit_by_breakpoint": len(hitIDs) > 0,
			"hit_counts":        counts,
			"call_frames":       parsed,
			"snapshot_id":       snapshotID,
			"snapshot":          snapshot,
			"cursor":            page.NextCursor,
			"hint": "用 action=step 步进，action=inspect 读变量，action=resume 恢复；" +
				"本引擎 reason 可能为 other，命中与否以 hit_breakpoints 非空为准；" +
				"snapshot_id 可在 resume 后继续用 action=snapshot 回看"},
		nil
}

// countHits increments per-breakpoint hit counters from CDP hitBreakpoints.
// CDP ids are "scriptId:line:column"; ours are keyed by line:column:name, so
// matching happens on the line/column pair.
func (t *Tool) countHits(hitBreakpoints []any) map[string]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]int{}
	for _, raw := range hitBreakpoints {
		id, _ := raw.(string)
		line, column := parseCDPBreakpointID(id)
		for key, info := range t.hits {
			if cdpkit.IntValue(info["line"]) == line && cdpkit.IntValue(info["column"]) == column {
				next := cdpkit.IntValue(info["hit_count"]) + 1
				info["hit_count"] = next
				out[key] = next
			}
		}
	}
	return out
}

// parseCDPBreakpointID extracts line/column from "scriptId:line:column".
func parseCDPBreakpointID(id string) (line, column int) {
	parts := strings.Split(id, ":")
	if len(parts) < 3 {
		return 0, 0
	}
	line, _ = strconv.Atoi(strings.TrimSpace(parts[len(parts)-2]))
	column, _ = strconv.Atoi(strings.TrimSpace(parts[len(parts)-1]))
	return line, column
}

// captureSnapshot stores the paused stack and the first few frames' variables
// so they remain readable after resume.
func (t *Tool) captureSnapshot(ctx context.Context, conn *cdp.Session, frames []any, reason string) (string, map[string]any) {
	id := fmt.Sprintf("snap-%d", time.Now().UnixNano())
	variables := []any{}
	limit := min(3, len(frames))
	for i := range limit {
		frame, ok := frames[i].(map[string]any)
		if !ok {
			continue
		}
		callFrameID, _ := frame["call_frame_id"].(string)
		if callFrameID == "" {
			continue
		}
		scopes, _ := frame["scopes"].([]any)
		entry := map[string]any{"frame": i, "scopes": []any{}}
		for _, s := range scopes {
			scope, ok := s.(map[string]any)
			if !ok {
				continue
			}
			objectID, _ := scope["object_id"].(string)
			if objectID == "" {
				continue
			}
			result, err := t.send(ctx, conn, "Runtime.getProperties", map[string]any{
				"objectId": objectID, "ownProperties": true,
			})
			if err != nil {
				continue
			}
			props, _ := result["result"].([]any)
			values := []any{}
			for _, p := range props {
				if len(values) >= 20 {
					break
				}
				prop, ok := p.(map[string]any)
				if !ok {
					continue
				}
				row := map[string]any{"name": prop["name"]}
				if v, ok := prop["value"].(map[string]any); ok {
					row["type"] = v["type"]
					if desc, ok := v["description"]; ok {
						row["value"] = desc
					} else if val, ok := v["value"]; ok {
						row["value"] = val
					}
					if oid, ok := v["objectId"].(string); ok {
						row["object_id"] = oid
					}
				}
				values = append(values, row)
			}
			entry["scopes"] = append(entry["scopes"].([]any), map[string]any{
				"type": scope["type"], "variables": values,
			})
		}
		variables = append(variables, entry)
	}
	snap := &snapshot{ID: id, TakenAt: time.Now(), Reason: reason, Frames: frames, Variables: variables}
	t.mu.Lock()
	t.snaps[id] = snap
	t.order = append(t.order, id)
	// Keep the newest 20 snapshots.
	for len(t.order) > 20 {
		oldest := t.order[0]
		t.order = t.order[1:]
		delete(t.snaps, oldest)
	}
	t.mu.Unlock()
	return id, map[string]any{"taken_at": snap.TakenAt.UnixMilli(), "frames": len(frames),
		"variables": variables}
}

// readSnapshot returns a stored snapshot by id, or the newest when id is empty.
func (t *Tool) readSnapshot(args map[string]any) map[string]any {
	id := strings.TrimSpace(cdpkit.Str(args, "snapshot_id"))
	t.mu.Lock()
	defer t.mu.Unlock()
	if id == "" && len(t.order) > 0 {
		id = t.order[len(t.order)-1]
	}
	snap, ok := t.snaps[id]
	if !ok {
		return map[string]any{"ok": false, "error": "快照不存在（最多保留 20 个）", "snapshot_id": id}
	}
	return map[string]any{"ok": true, "snapshot_id": snap.ID,
		"taken_at": snap.TakenAt.UnixMilli(), "reason": snap.Reason,
		"call_frames": snap.Frames, "variables": snap.Variables}
}

func (t *Tool) listSnapshots() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	items := []any{}
	for _, id := range t.order {
		snap := t.snaps[id]
		if snap == nil {
			continue
		}
		items = append(items, map[string]any{"snapshot_id": snap.ID,
			"taken_at": snap.TakenAt.UnixMilli(), "reason": snap.Reason,
			"frames": len(snap.Frames)})
	}
	return map[string]any{"ok": true, "count": len(items), "snapshots": items}
}

func (t *Tool) step(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	if conn == nil {
		return map[string]any{"ok": false, "error": notConnected}, nil
	}
	cursor, paused, _ := t.state(conn)
	if !paused {
		return map[string]any{"ok": false,
			"error": "运行时未暂停，无法步进；先用 action=hit 命中断点"}, nil
	}
	direction := strings.TrimSpace(cdpkit.Str(args, "direction"))
	if direction == "" {
		direction = "over"
	}
	var method string
	switch direction {
	case "over":
		method = "Debugger.stepOver"
	case "into":
		method = "Debugger.stepInto"
	case "out":
		method = "Debugger.stepOut"
	default:
		return map[string]any{"ok": false, "error": "direction 只能是 over/into/out"}, nil
	}
	if _, err := t.send(ctx, conn, method, nil); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	page, err := conn.Buffer.Read(ctx, readOpts(map[string]any{
		"method_filter": []any{"Debugger.paused", "Debugger.resumed"},
		"wait_ms":       1500, "limit": 4, "since": cursor,
	}, 1500))
	if err != nil || len(page.Events) == 0 {
		// The step was accepted but no new pause was observed (script ended).
		t.clearPause(conn)
		return map[string]any{"ok": true, "direction": direction, "resumed": true, "paused": false,
			"hint": "未观察到新暂停位置，可能已执行完；用 action=hit 再确认"}, nil
	}
	frames, reason, resumed := []any{}, "", false
	for _, ev := range page.Events {
		if ev["method"] == "Debugger.resumed" {
			resumed = true
			continue
		}
		if ev["method"] == "Debugger.paused" {
			if p, ok := ev["params"].(map[string]any); ok {
				frames = parseCallFrames(p["callFrames"])
				reason, _ = p["reason"].(string)
			}
		}
	}
	if len(frames) > 0 {
		t.savePause(conn, page.NextCursor, frames)
		return map[string]any{"ok": true, "direction": direction, "resumed": resumed,
			"paused": true, "reason": reason, "call_frames": frames,
			"cursor": page.NextCursor}, nil
	}
	t.clearPause(conn)
	return map[string]any{"ok": true, "direction": direction, "resumed": resumed, "paused": false,
		"hint": "步进后未停在新的调用帧（可能已执行完）"}, nil
}

func frameOf(args map[string]any, frames []any) (index int, frame map[string]any) {
	if v, ok := args["frame"]; ok {
		index = cdpkit.IntValue(v)
	}
	if index < 0 || index >= len(frames) {
		index = 0
	}
	frame, _ = frames[index].(map[string]any)
	return index, frame
}

func (t *Tool) inspect(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	if conn == nil {
		return map[string]any{"ok": false, "error": notConnected}, nil
	}
	_, _, frames := t.state(conn)
	objectID := strings.TrimSpace(cdpkit.Str(args, "object_id"))
	frameIndex, frame := 0, map[string]any(nil)
	if objectID == "" {
		if len(frames) == 0 {
			return map[string]any{"ok": false,
				"error": "当前没有暂停的调用栈；先用 action=hit 命中断点再 inspect"}, nil
		}
		frameIndex, frame = frameOf(args, frames)
		objectID = pickScope(frame)
	} else if v, ok := args["frame"]; ok {
		frameIndex = cdpkit.IntValue(v)
	}
	if objectID == "" {
		return map[string]any{"ok": false, "error": "object_id 必填（从 hit 的 call_frames.scopes 获取）"}, nil
	}
	props, err := t.send(ctx, conn, "Runtime.getProperties", map[string]any{
		"objectId": objectID, "ownProperties": true,
	})
	if err != nil {
		return map[string]any{"ok": false, "error": "读取变量失败（若已 resume，objectId 会失效）: " + err.Error()}, nil
	}
	rows := []any{}
	if list, ok := props["result"].([]any); ok {
		for _, item := range list {
			row, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := row["name"].(string)
			entry := map[string]any{"name": name}
			if value, ok := row["value"].(map[string]any); ok {
				entry["type"] = value["type"]
				entry["description"] = value["description"]
				entry["value"] = value["value"]
			}
			rows = append(rows, entry)
		}
	}
	return map[string]any{"ok": true, "object_id": objectID, "frame": frameIndex, "properties": rows}, nil
}

// pickScope prefers local variables over the script scope (only __filename).
func pickScope(frame map[string]any) string {
	scopes, ok := frame["scopes"].([]any)
	if !ok {
		return ""
	}
	fallback := ""
	for _, item := range scopes {
		scope, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := scope["object_id"].(string)
		if id == "" {
			continue
		}
		switch scope["type"] {
		case "local", "block", "catch", "closure":
			return id
		case "script", "global":
		default:
			if fallback == "" {
				fallback = id
			}
		}
	}
	return fallback
}

func (t *Tool) resume(ctx context.Context, conn *cdp.Session) (map[string]any, error) {
	if conn == nil {
		return map[string]any{"ok": false, "error": notConnected}, nil
	}
	_, was, _ := t.state(conn)
	_, err := t.send(ctx, conn, "Debugger.resume", nil)
	if err != nil {
		if strings.Contains(err.Error(), "while paused") {
			t.clearPause(conn)
			return map[string]any{"ok": true, "resumed": false,
				"note": "运行时未处于暂停状态，无需恢复"}, nil
		}
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.clearPause(conn)
	return map[string]any{"ok": true, "resumed": true, "was_paused": was}, nil
}

// pauseOnExceptions toggles exception breakpoints. state is one of
// none/caught/uncaught/all; omitted state defaults to "all".
func (t *Tool) pauseOnExceptions(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	state := strings.TrimSpace(cdpkit.Str(args, "state"))
	if state == "" {
		state = "all"
	}
	switch state {
	case "none", "caught", "uncaught", "all":
	default:
		return map[string]any{"ok": false, "error": "state 只能是 none/caught/uncaught/all"}, nil
	}
	if _, err := t.send(ctx, conn, "Debugger.enable", nil); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.arm(ctx, conn)
	if _, err := t.send(ctx, conn, "Debugger.setPauseOnExceptions", map[string]any{"state": state}); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	return map[string]any{"ok": true, "state": state,
		"hint": "异常触发后可用 action=hit 读取暂停栈；用 state=none 关闭"}, nil
}

// evaluate runs an expression in the paused frame's scope. This is how an agent
// actually inspects or calls things at a breakpoint: local variables, closures
// and functions are all reachable, and object results carry an objectId for
// further property expansion.
func (t *Tool) evaluate(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	if conn == nil {
		return map[string]any{"ok": false, "error": notConnected}, nil
	}
	_, paused, frames := t.state(conn)
	if !paused || len(frames) == 0 {
		return map[string]any{"ok": false, "error": "运行时未暂停；先用 action=hit 命中断点再求值"}, nil
	}
	frameIndex, frame := frameOf(args, frames)
	callFrameID, _ := frame["call_frame_id"].(string)
	if callFrameID == "" {
		return map[string]any{"ok": false, "error": "该栈帧缺少 call_frame_id"}, nil
	}
	expression := strings.TrimSpace(cdpkit.Str(args, "expression"))
	if expression == "" {
		return map[string]any{"ok": false, "error": "expression 必填"}, nil
	}
	result, err := t.send(ctx, conn, "Debugger.evaluateOnCallFrame", map[string]any{
		"callFrameId": callFrameID, "expression": expression,
		"returnByValue": true, "generatePreview": true,
	})
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	out := map[string]any{"ok": true, "frame": frameIndex, "expression": expression}
	if value, ok := result["result"].(map[string]any); ok {
		out["result"] = cdpkit.NormalizeRemoteObject(value)
	}
	if exc, ok := result["exceptionDetails"].(map[string]any); ok && exc != nil {
		out["ok"] = false
		out["exception"] = cdpkit.NormalizeException(exc)
	}
	return out, nil
}

// setVariable assigns a new value to a paused variable. scope_index is the
// position in the frame's scope chain (0-based), matching the scopes returned
// by hit.
func (t *Tool) setVariable(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	if conn == nil {
		return map[string]any{"ok": false, "error": notConnected}, nil
	}
	_, paused, frames := t.state(conn)
	if !paused || len(frames) == 0 {
		return map[string]any{"ok": false, "error": "运行时未暂停；先用 action=hit 命中断点"}, nil
	}
	frameIndex, frame := frameOf(args, frames)
	callFrameID, _ := frame["call_frame_id"].(string)
	if callFrameID == "" {
		return map[string]any{"ok": false, "error": "该栈帧缺少 call_frame_id"}, nil
	}
	variable := strings.TrimSpace(cdpkit.Str(args, "variable"))
	if variable == "" {
		return map[string]any{"ok": false, "error": "variable 必填"}, nil
	}
	scopeIndex := 0
	if v, ok := args["scope_index"]; ok {
		scopeIndex = cdpkit.IntValue(v)
	}
	callArg := map[string]any{"value": decodeLiteral(cdpkit.Str(args, "value"))}
	result, err := t.send(ctx, conn, "Debugger.setVariableValue", map[string]any{
		"scopeNumber": scopeIndex, "variableName": variable,
		"newValue": callArg, "callFrameId": callFrameID,
	})
	if err != nil {
		return map[string]any{"ok": false, "error": friendlyVariableError(err)}, nil
	}
	return map[string]any{"ok": true, "frame": frameIndex, "scope_index": scopeIndex,
		"variable": variable, "value": callArg["value"], "result": result}, nil
}

// decodeLiteral converts "123"/"true"/"null"/JSON text into a typed value so a
// string assignment of a number does not write a string.
func decodeLiteral(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil {
		return decoded
	}
	return raw
}

func friendlyVariableError(err error) string {
	text := err.Error()
	if strings.Contains(text, "Invalid scope number") || strings.Contains(text, "scope") {
		return "作用域序号无效：scope_index 对应 hit 返回的 scopes 下标（0 开始），local 通常是 0"
	}
	return text
}

func (t *Tool) remove(ctx context.Context, conn *cdp.Session, args map[string]any) (map[string]any, error) {
	id := strings.TrimSpace(cdpkit.Str(args, "breakpoint_id"))
	if id == "" {
		return map[string]any{"ok": false, "error": "breakpoint_id 必填（从 set_* 或 list 获取）"}, nil
	}
	if _, err := t.send(ctx, conn, "Debugger.removeBreakpoint", map[string]any{"breakpointId": id}); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.state(conn)
	t.mu.Lock()
	delete(t.hits, id)
	last := len(t.hits) == 0
	t.mu.Unlock()
	// The bridge skips every pause by default; with no breakpoint of ours left,
	// put that back so inline `debugger;` traps stay skipped.
	if last {
		_, _ = t.send(ctx, conn, "Debugger.setSkipAllPauses", map[string]any{"skip": true})
	}
	return map[string]any{"ok": true, "removed": id}, nil
}

func (t *Tool) list(conn *cdp.Session) map[string]any {
	t.state(conn) // reset state if the connection changed
	t.mu.Lock()
	defer t.mu.Unlock()
	rows := []any{}
	for _, bp := range t.hits {
		rows = append(rows, bp)
	}
	return map[string]any{"ok": true, "breakpoints": rows, "paused": t.paused,
		"note": "仅列出本工具当前连接下的断点；DevTools 面板的断点按 CDP 连接隔离，不会同步。命中判定请看 hit 返回的 hit_breakpoints（reason 可能为 other）"}
}

func parseCallFrames(raw any) []any {
	out := []any{}
	frames, ok := raw.([]any)
	if !ok {
		return out
	}
	for _, item := range frames {
		frame, ok := item.(map[string]any)
		if !ok {
			continue
		}
		row := map[string]any{}
		if id, ok := frame["callFrameId"].(string); ok {
			row["call_frame_id"] = id
		}
		if name, ok := frame["functionName"].(string); ok {
			row["function"] = name
		}
		if loc, ok := frame["location"].(map[string]any); ok {
			row["script_id"] = loc["scriptId"]
			row["line"] = loc["lineNumber"]
			row["column"] = loc["columnNumber"]
		}
		if url, ok := frame["url"].(string); ok && url != "" {
			row["url"] = url
		}
		scopes := []any{}
		if chain, ok := frame["scopeChain"].([]any); ok {
			for idx, s := range chain {
				scope, ok := s.(map[string]any)
				if !ok {
					continue
				}
				entry := map[string]any{"type": scope["type"], "index": idx}
				if name, ok := scope["name"].(string); ok && name != "" {
					entry["name"] = name
				}
				if obj, ok := scope["object"].(map[string]any); ok {
					entry["object_id"] = obj["objectId"]
					entry["description"] = obj["description"]
				}
				scopes = append(scopes, entry)
			}
		}
		row["scopes"] = scopes
		out = append(out, row)
	}
	return out
}

func readOpts(args map[string]any, waitMS int) cdp.ReadOptions {
	methods := []string{}
	if list, ok := args["method_filter"].([]any); ok {
		for _, m := range list {
			if s, ok := m.(string); ok {
				methods = append(methods, s)
			}
		}
	}
	limit := 50
	if v, ok := args["limit"]; ok {
		limit = cdpkit.IntValue(v)
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	since := cdpkit.Str(args, "since")
	if v, ok := args["wait_ms"]; ok {
		waitMS = cdpkit.IntValue(v)
	}
	if waitMS < 0 || waitMS > 3000 {
		waitMS = 0
	}
	return cdp.ReadOptions{Methods: methods, Limit: limit, Since: since, WaitMS: waitMS, MaxBytes: 40000}
}

func friendlyBreakpointError(err error, column int) string {
	text := err.Error()
	if strings.Contains(text, "Could not resolve breakpoint") {
		return fmt.Sprintf("断点位置无法解析：列 %d 可能超出脚本可执行范围，试试更小的值（如 0 或从 cdp_scripts 确认脚本长度）", column)
	}
	if strings.Contains(text, "Invalid scriptId") || strings.Contains(text, "No script for id") {
		return "脚本 ID 无效：脚本可能已被卸载，重新调用 cdp_scripts 获取最新 script_id"
	}
	return text
}
