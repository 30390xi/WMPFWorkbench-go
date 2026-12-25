package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"wmpf-lab/session/catalog"
	"wmpf-lab/session/mcpserver"
	"wmpf-lab/session/toolkit"
)

// MaxConcurrentSessions bounds the applets one shared host drives at once.
const MaxConcurrentSessions = 3

// Pool presents several applets of one account as independent sessions. The
// applets share a single host process and debug bridge (the vendor runtime
// rejects a second concurrent login for the same account), while every applet
// keeps its own Runtime view: CDP connection pinned to its debug target,
// diagnostics, launch sequence and X11 window.
type Pool struct {
	cfg      Config
	op       sync.Mutex
	mu       sync.Mutex
	base     *Runtime
	sessions map[string]*Runtime
	order    []string
	active   string
	catalog  *catalog.Local

	toolsMu   sync.Mutex
	toolCache map[*Runtime]map[string]toolkit.Handler
}

// NewPool returns a pool whose shared host starts with the first applet or
// Start. It does not start a host until then.
func NewPool(cfg Config) *Pool {
	base := New(cfg)
	return &Pool{
		cfg:       cfg,
		base:      base,
		sessions:  map[string]*Runtime{},
		toolCache: map[*Runtime]map[string]toolkit.Handler{},
	}
}

// BindCatalog shares the workbench index with every session runtime.
func (p *Pool) BindCatalog(local *catalog.Local) {
	p.op.Lock()
	defer p.op.Unlock()
	p.catalog = local
	p.base.BindCatalog(local)
}

// DebugEnabled reports whether the debug bridge is configured for the pool.
func (p *Pool) DebugEnabled() bool { return p.base.DebugEnabled() }

// Start starts the shared host without an applet.
func (p *Pool) Start(ctx context.Context) error {
	p.op.Lock()
	defer p.op.Unlock()
	return p.base.Start(ctx)
}

func (p *Pool) childFor(sessionID string) *Runtime {
	p.mu.Lock()
	defer p.mu.Unlock()
	if sessionID == "" {
		if p.active != "" {
			return p.sessions[p.active]
		}
		return nil
	}
	return p.sessions[sessionID]
}

func (p *Pool) setActive(sessionID string) {
	p.mu.Lock()
	if _, ok := p.sessions[sessionID]; ok {
		p.active = sessionID
	}
	p.mu.Unlock()
}

// Status reports the active session plus the list of running sessions.
func (p *Pool) Status(ctx context.Context) mcpserver.Status {
	p.mu.Lock()
	active := p.active
	order := append([]string(nil), p.order...)
	sessions := make(map[string]*Runtime, len(p.sessions))
	for k, v := range p.sessions {
		sessions[k] = v
	}
	p.mu.Unlock()
	current, _ := p.base.shared.current()
	var status mcpserver.Status
	if child := sessions[active]; child != nil {
		status = child.Status(ctx)
	} else if child := p.activeAny(); child != nil {
		status = child.Status(ctx)
	} else {
		status = p.base.Status(ctx)
	}
	rows := make([]mcpserver.SessionStatus, 0, len(order))
	for _, sid := range order {
		child := sessions[sid]
		if child == nil {
			continue
		}
		s := child.Status(ctx)
		rows = append(rows, mcpserver.SessionStatus{
			SessionID: sid, AppID: s.AppID, ActiveAppID: current.ActiveAppID(), Active: sid == active, Host: s.Host,
			PID: s.PID, Started: s.Started, Ready: s.Ready, CDP: s.CDP,
		})
	}
	if len(rows) > 0 {
		status.Sessions = rows
		status.ActiveSession = active
	}
	return status
}

func (p *Pool) activeAny() *Runtime {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.order) - 1; i >= 0; i-- {
		if child := p.sessions[p.order[i]]; child != nil {
			return child
		}
	}
	return nil
}

// Launch starts a new applet session or relaunches an existing one for AppID.
func (p *Pool) Launch(ctx context.Context, req mcpserver.LaunchRequest) (mcpserver.LaunchResult, error) {
	p.op.Lock()
	defer p.op.Unlock()
	// Switching the active account invalidates every applet on the shared
	// host (and its login ticket). Stop the old host and clear the session
	// table so the new launch starts on the selected account, even when the
	// same appid is requested with reuse_if_running.
	if p.base.accountChangedForHost(ctx) {
		if err := p.shutdownLocked(ctx); err != nil {
			return mcpserver.LaunchResult{}, err
		}
	}
	p.mu.Lock()
	existing := p.sessions[req.AppID]
	count := len(p.sessions)
	p.mu.Unlock()
	var child *Runtime
	created := false
	if existing != nil {
		child = existing
	} else {
		if count >= MaxConcurrentSessions {
			return mcpserver.LaunchResult{}, fmt.Errorf("并发调试会话数已达上限（%d 个），请先关闭部分会话", MaxConcurrentSessions)
		}
		child = newWithHost(p.cfg, p.base.shared)
		child.launcher = p.base.launcher
		if p.catalog != nil {
			child.BindCatalog(p.catalog)
		}
		child.mu.Lock()
		child.appID = req.AppID
		child.mu.Unlock()
		created = true
	}
	result, err := child.Launch(ctx, req)
	if err != nil {
		if created {
			child.closeClient()
		}
		return result, err
	}
	var slot int
	if created {
		p.mu.Lock()
		p.sessions[req.AppID] = child
		p.order = append(p.order, req.AppID)
		p.active = req.AppID
		slot = len(p.order) - 1
		p.mu.Unlock()
	} else {
		p.mu.Lock()
		for i, sid := range p.order {
			if sid == req.AppID {
				slot = i
				break
			}
		}
		p.active = req.AppID
		p.mu.Unlock()
	}
	child.PlaceWindow(slot)
	result.Status = p.Status(ctx)
	return result, nil
}

// OpenProject keeps the project workflow on the shared host's base view.
func (p *Pool) OpenProject(ctx context.Context, id string) (func() bool, error) {
	return p.base.OpenProject(ctx, id)
}

// CloseApplet stops the session of appID and releases its position.
func (p *Pool) CloseApplet(ctx context.Context, appID string, keepWarm bool) error {
	p.op.Lock()
	defer p.op.Unlock()
	p.mu.Lock()
	child := p.sessions[appID]
	p.mu.Unlock()
	if child == nil {
		if p.base.Status(ctx).Started {
			return p.base.CloseApplet(ctx, appID, false)
		}
		return errors.New("没有找到该小程序的运行会话：" + appID)
	}
	if err := child.CloseApplet(ctx, appID, false); err != nil {
		return err
	}
	p.mu.Lock()
	delete(p.sessions, appID)
	for i, sid := range p.order {
		if sid == appID {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
	if p.active == appID {
		if n := len(p.order); n > 0 {
			p.active = p.order[n-1]
		} else {
			p.active = ""
		}
	}
	p.mu.Unlock()
	return nil
}

// Shutdown stops every running session and the shared host.
func (p *Pool) Shutdown(ctx context.Context) error {
	p.op.Lock()
	defer p.op.Unlock()
	return p.shutdownLocked(ctx)
}

func (p *Pool) shutdownLocked(ctx context.Context) error {
	p.mu.Lock()
	children := make([]*Runtime, 0, len(p.sessions))
	for _, child := range p.sessions {
		children = append(children, child)
	}
	p.sessions = map[string]*Runtime{}
	p.order = nil
	p.active = ""
	p.mu.Unlock()
	var err error
	for _, child := range children {
		err = errors.Join(err, child.Shutdown(ctx))
	}
	err = errors.Join(err, p.base.Shutdown(ctx))
	return err
}

// SetWindowVisibility routes a visibility toggle to the named or active session.
func (p *Pool) SetWindowVisibility(ctx context.Context, sessionID string, hide bool) (string, error) {
	child := p.childFor(sessionID)
	if child == nil {
		if sessionID != "" {
			return "", errors.New("会话未就绪或不存在: " + sessionID)
		}
		return p.base.SetWindowVisibility(ctx, sessionID, hide)
	}
	if sessionID == "" {
		sessionID = p.childAppID(child)
	}
	return child.SetWindowVisibility(ctx, sessionID, hide)
}

func (p *Pool) childAppID(child *Runtime) string {
	child.mu.Lock()
	defer child.mu.Unlock()
	return child.appID
}

// ConfirmPhoneDialog answers the dialog in the named or active session.
func (p *Pool) ConfirmPhoneDialog(ctx context.Context, req mcpserver.PhoneDialogRequest) (map[string]any, error) {
	child := p.childFor(req.SessionID)
	if child == nil {
		if req.SessionID != "" {
			return nil, errors.New("会话未就绪或不存在: " + req.SessionID)
		}
		return p.base.ConfirmPhoneDialog(ctx, req)
	}
	if st := child.Status(ctx); st.AppID != "" {
		req.SessionID = st.AppID
	}
	return child.ConfirmPhoneDialog(ctx, req)
}

func (p *Pool) activeRuntime() *Runtime {
	if child := p.childFor(""); child != nil {
		return child
	}
	return p.base
}

// Evaluate evaluates an expression in the active session.
func (p *Pool) Evaluate(ctx context.Context, expression string, awaitPromise bool) (mcpserver.Evaluation, error) {
	return p.activeRuntime().Evaluate(ctx, expression, awaitPromise)
}

// Send forwards one CDP command to the active session.
func (p *Pool) Send(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	return p.activeRuntime().Send(ctx, method, params)
}

// SessionWebsocket returns the internal CDP browser WebSocket of a session,
// pinned to that applet's debug target.
func (p *Pool) SessionWebsocket(sessionID string) string {
	child := p.childFor(sessionID)
	if child == nil {
		return ""
	}
	return child.Websocket()
}

// NativeTools returns the runtime and debug tools once, routed per session.
func (p *Pool) NativeTools(project string) []toolkit.Tool {
	baseTools := p.base.NativeTools(project)
	out := make([]toolkit.Tool, 0, len(baseTools))
	for _, tool := range baseTools {
		name := tool.Name
		wrapped := tool
		wrapped.Call = func(ctx context.Context, raw json.RawMessage) (any, error) {
			return p.callNativeTool(ctx, project, name, raw)
		}
		out = append(out, wrapped)
	}
	return out
}

func sessionIDOf(raw json.RawMessage) string {
	var args struct {
		SessionID string `json:"session_id"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &args) != nil {
		return ""
	}
	return args.SessionID
}

func (p *Pool) handlersFor(child *Runtime, project string) map[string]toolkit.Handler {
	p.toolsMu.Lock()
	defer p.toolsMu.Unlock()
	if cached := p.toolCache[child]; cached != nil {
		return cached
	}
	handlers := map[string]toolkit.Handler{}
	for _, tool := range child.NativeTools(project) {
		handlers[tool.Name] = tool.Call
	}
	p.toolCache[child] = handlers
	return handlers
}

func (p *Pool) allTargets(ctx context.Context) map[string]any {
	p.mu.Lock()
	order := append([]string(nil), p.order...)
	sessions := make(map[string]*Runtime, len(p.sessions))
	for k, v := range p.sessions {
		sessions[k] = v
	}
	active := p.active
	p.mu.Unlock()
	rows := []any{}
	for _, sid := range order {
		child := sessions[sid]
		if child == nil {
			continue
		}
		status := child.Status(ctx)
		ws := child.Websocket()
		if ws == "" || !status.Started {
			continue
		}
		rows = append(rows, map[string]any{
			"id": sid, "appid": status.AppID, "launched_appid": status.AppID,
			"jumped": false, "type": "page", "webSocketDebuggerUrl": ws,
			"active": sid == active, "session_id": sid,
		})
	}
	return map[string]any{"targets": rows, "source": "owned_runtime"}
}

func (p *Pool) callNativeTool(ctx context.Context, project, name string, raw json.RawMessage) (any, error) {
	sid := sessionIDOf(raw)
	if name == "cdp_local_targets" && sid == "" {
		var probe struct {
			Base string `json:"base"`
		}
		_ = json.Unmarshal(raw, &probe)
		if probe.Base == "" {
			return p.allTargets(ctx), nil
		}
	}
	child := p.childFor(sid)
	if child == nil {
		if sid != "" {
			switch name {
			case "cdp_select", "cdp_connect":
				return map[string]any{"ok": false, "error": "会话未就绪或不存在", "session_id": sid}, nil
			}
			return nil, errors.New("会话未就绪或不存在: " + sid)
		}
		child = p.base
	}
	handler := p.handlersFor(child, project)[name]
	if handler == nil {
		return nil, fmt.Errorf("工具 %q 未加载", name)
	}
	result, err := handler(ctx, raw)
	if err == nil && name == "cdp_select" {
		if obj, ok := result.(map[string]any); ok && obj["ok"] == true {
			p.setActive(sid)
		}
	}
	return result, err
}
