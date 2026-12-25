package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type peer struct {
	ws       *websocket.Conn
	mu       sync.Mutex
	browser  bool
	id       uint64 // target peers: bridge-assigned identity
	label    string // target peers: owning applet AppID
	setup    bool   // target peers: setupContext was received
	pinAppID string // client peers: only talk to this applet's target
}

func (p *peer) send(kind int, data []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ws.SetWriteDeadline(time.Now().Add(3 * time.Second))
	return p.ws.WriteMessage(kind, data)
}

type route struct {
	client   *peer
	target   *peer
	original json.RawMessage
	timer    *time.Timer
}
type Server struct {
	targetListener, cdpListener net.Listener
	targetServer, cdpServer     *http.Server
	mu                          sync.Mutex
	targets, clients            map[*peer]bool
	activeTarget                *peer
	targetOrder                 map[*peer]uint64
	targetSeq                   uint64
	routes                      map[uint64]*route
	screencastClients           map[*peer]json.RawMessage
	lastScreencastParams        json.RawMessage
	counts                      map[string]int
	id, seq                     atomic.Uint64
	closeOnce                   sync.Once
	log                         func(string, map[string]any)
	onDiagnostic                func(map[string]any)
	done                        chan struct{}
	insecure                    bool
	routeTimeout                time.Duration
	upgrader                    websocket.Upgrader
}

// Options configures Start. Insecure disables the Origin check and the
// loopback-only restrictions, which is only appropriate when the listeners are
// unreachable from untrusted machines. RouteTimeout bounds how long a forwarded
// CDP request waits for the runtime (default 120s, as the reference does).
type Options struct {
	TargetAddr   string
	CDPAddr      string
	Insecure     bool
	RouteTimeout time.Duration
	// OnDiagnostic receives only selected non-content event metadata.
	OnDiagnostic func(map[string]any)
}

// DefaultRouteTimeout is how long a forwarded CDP request may stay pending.
const DefaultRouteTimeout = 120 * time.Second

func Start(ctx context.Context, opts Options, log func(string, map[string]any)) (*Server, error) {
	targetAddr, cdpAddr := opts.TargetAddr, opts.CDPAddr
	first, err := net.Listen("tcp", targetAddr)
	if err != nil {
		return nil, err
	}
	second, err := net.Listen("tcp", cdpAddr)
	if err != nil {
		first.Close()
		return nil, err
	}
	if log == nil {
		log = func(string, map[string]any) {}
	}
	if opts.RouteTimeout <= 0 {
		opts.RouteTimeout = DefaultRouteTimeout
	}
	b := &Server{targetListener: first, cdpListener: second, targets: map[*peer]bool{}, targetOrder: map[*peer]uint64{}, clients: map[*peer]bool{}, routes: map[uint64]*route{}, screencastClients: map[*peer]json.RawMessage{}, counts: map[string]int{}, log: log, done: make(chan struct{}), insecure: opts.Insecure, routeTimeout: opts.RouteTimeout}
	b.onDiagnostic = opts.OnDiagnostic
	b.upgrader = websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return b.allowOrigin(r) }}
	b.id.Store(1000000)
	b.log("bridge.ready", map[string]any{"debug_address": first.Addr().String(), "cdp_address": second.Addr().String(), "origin_check": !b.insecure})
	b.targetServer = &http.Server{Handler: http.HandlerFunc(b.acceptTarget), ReadHeaderTimeout: 5 * time.Second}
	b.cdpServer = &http.Server{Handler: http.HandlerFunc(b.acceptClient), ReadHeaderTimeout: 5 * time.Second}
	go b.targetServer.Serve(first)
	go b.cdpServer.Serve(second)
	go func() {
		select {
		case <-ctx.Done():
			b.Close()
		case <-b.done:
		}
	}()
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-b.done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				b.emitStats(false)
			}
		}
	}()
	return b, nil
}
func (b *Server) TargetAddress() string { return b.targetListener.Addr().String() }
func (b *Server) CDPAddress() string    { return b.cdpListener.Addr().String() }
func (b *Server) Pending() int          { b.mu.Lock(); defer b.mu.Unlock(); return len(b.routes) }

// TargetInfo describes one connected runtime debug target.
type TargetInfo struct {
	ID    uint64 `json:"id"`
	AppID string `json:"appid,omitempty"`
	Setup bool   `json:"setup"`
}

// Targets lists the connected debug targets in connection order.
func (b *Server) Targets() []TargetInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	rows := make([]TargetInfo, 0, len(b.targets))
	for p := range b.targets {
		rows = append(rows, TargetInfo{ID: p.id, AppID: p.label, Setup: p.setup})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows
}

// LabelTarget records which applet owns target id. An empty appid clears it.
func (b *Server) LabelTarget(id uint64, appid string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for p := range b.targets {
		if p.id == id {
			p.label = appid
			b.log("miniapp.target_labeled", map[string]any{"target": id, "appid": appid})
			return true
		}
	}
	return false
}

// RelabelApp moves every target labeled oldID to newID, as an applet jump does.
func (b *Server) RelabelApp(oldID, newID string) bool {
	if oldID == "" || newID == "" || oldID == newID {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	changed := false
	for p := range b.targets {
		if p.label == oldID {
			p.label = newID
			changed = true
			b.log("miniapp.target_relabeled", map[string]any{"target": p.id, "from": oldID, "to": newID})
		}
	}
	return changed
}

func (b *Server) selectTargetLocked(p *peer) *peer {
	if p.pinAppID != "" {
		for t := range b.targets {
			if t.label == p.pinAppID {
				return t
			}
		}
		return nil
	}
	if b.activeTarget != nil && b.targets[b.activeTarget] {
		return b.activeTarget
	}
	return nil
}

const (
	maxCountKeys   = 1024
	maxCountKeyLen = 128
)

// count and Stats expose what actually crossed the bridge boundary. They are
// diagnostic metadata only: no CDP payload, ticket or credential is recorded.
func (b *Server) count(key string) int {
	if len(key) > maxCountKeyLen {
		key = key[:maxCountKeyLen]
	}
	b.mu.Lock()
	if _, exists := b.counts[key]; !exists && len(b.counts) >= maxCountKeys {
		key = "_overflow"
	}
	b.counts[key]++
	n := b.counts[key]
	b.mu.Unlock()
	return n
}
func (b *Server) snapshot() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]int, len(b.counts))
	for k, v := range b.counts {
		out[k] = v
	}
	return out
}
func (b *Server) Stats() map[string]int { return b.snapshot() }
func (b *Server) emitStats(final bool) {
	b.log("bridge.stats", map[string]any{"counts": b.snapshot(), "final": final})
}
func (b *Server) Close() {
	b.closeOnce.Do(func() {
		close(b.done)
		b.targetServer.Close()
		b.cdpServer.Close()
		b.mu.Lock()
		for p := range b.targets {
			p.ws.Close()
		}
		for p := range b.clients {
			p.ws.Close()
		}
		for _, r := range b.routes {
			r.timer.Stop()
		}
		b.routes = map[uint64]*route{}
		b.mu.Unlock()
		b.emitStats(true)
	})
}

func isLoopbackHost(hostport string) bool {
	if hostport == "" {
		return true
	}
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// allowOrigin permits native clients (no Origin), Chromium DevTools frontends,
// and loopback pages while blocking cross-site WebSocket hijacking from remote
// websites open in the user's browser.
func (b *Server) allowOrigin(r *http.Request) bool {
	if b.insecure {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "devtools", "chrome-devtools":
		return true
	case "http", "https":
		return u.Host != "" && isLoopbackHost(u.Host)
	default:
		return false
	}
}

func (b *Server) localOnly(r *http.Request) bool {
	return b.insecure || isLoopbackRemote(r.RemoteAddr) && isLoopbackHost(r.Host)
}

func (b *Server) upgrade(w http.ResponseWriter, r *http.Request) (*peer, error) {
	if !b.localOnly(r) {
		http.Error(w, "loopback only", http.StatusForbidden)
		return nil, errors.New("non-local peer")
	}
	ws, err := b.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(MaxFrame)
	return &peer{ws: ws}, nil
}
func (b *Server) acceptTarget(w http.ResponseWriter, r *http.Request) {
	p, err := b.upgrade(w, r)
	if err != nil {
		return
	}
	b.mu.Lock()
	b.targets[p] = true
	b.targetSeq++
	p.id = b.targetSeq
	b.targetOrder[p] = b.targetSeq
	if b.activeTarget == nil {
		b.activeTarget = p
	}
	targetID := p.id
	b.mu.Unlock()
	defer func() {
		p.ws.Close()
		b.mu.Lock()
		delete(b.targets, p)
		delete(b.targetOrder, p)
		label := p.label
		wasActive := b.activeTarget == p
		if wasActive {
			b.activeTarget = nil
			var newest uint64
			for candidate, order := range b.targetOrder {
				if b.targets[candidate] && order > newest {
					newest, b.activeTarget = order, candidate
				}
			}
		}
		failed := []*route{}
		for id, row := range b.routes {
			if row.target == p {
				row.timer.Stop()
				delete(b.routes, id)
				failed = append(failed, row)
			}
		}
		fallbackActive := b.activeTarget != nil
		var pinned []*peer
		if label != "" {
			for c := range b.clients {
				if c.pinAppID == label {
					pinned = append(pinned, c)
				}
			}
		}
		b.mu.Unlock()
		for _, row := range failed {
			sendError(row.client, row.original, -32000, "CDP target disconnected")
		}
		for _, c := range pinned {
			c.ws.Close()
		}
		if wasActive && !fallbackActive {
			b.log("miniapp.disconnected", map[string]any{"target": targetID, "appid": label, "was_active": true})
		}
		fields := map[string]any{"target": targetID, "was_active": wasActive, "fallback_active": fallbackActive}
		if label != "" {
			fields["appid"] = label
		}
		b.log("miniapp.target_disconnected", fields)
	}()
	b.log("miniapp.connected", map[string]any{"target": targetID})
	for {
		_, raw, err := p.ws.ReadMessage()
		if err != nil {
			return
		}
		frame, err := Decode(raw)
		if err != nil {
			b.count("decode_error")
			b.log("bridge.decode_error", nil)
			continue
		}
		b.count("category:" + frame.Category)
		switch frame.Category {
		case "setupContext":
			b.mu.Lock()
			if b.targets[p] {
				b.targetSeq++
				b.targetOrder[p] = b.targetSeq
				p.setup = true
				b.activeTarget = p
			}
			setupID, setupApp := p.id, p.label
			var resumeParams json.RawMessage
			var activeClients []*peer
			if len(b.screencastClients) > 0 {
				if len(b.lastScreencastParams) > 0 {
					resumeParams = append(json.RawMessage{}, b.lastScreencastParams...)
				} else {
					resumeParams = json.RawMessage(`{}`)
				}
				for c := range b.clients {
					activeClients = append(activeClients, c)
				}
			}
			b.mu.Unlock()
			setupFields := map[string]any{"active": true, "target": setupID}
			if setupApp != "" {
				setupFields["appid"] = setupApp
			}
			b.log("miniapp.setup", setupFields)
			// The page frame is not the AppService context; attach it explicitly
			// before enabling Runtime domains.
			if encoded, err := EncodeConnectJsContext(b.seq.Add(1), ""); err == nil {
				b.count("setup_command:connectJsContext")
				b.log("bridge.connect_request", map[string]any{"jscontext_id": ""})
				p.send(websocket.BinaryMessage, encoded)
			}
			for _, method := range []string{"Runtime.enable", "Runtime.runIfWaitingForDebugger", "Debugger.enable"} {
				id := b.id.Add(1)
				raw, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": map[string]any{}})
				encoded, _ := Encode(b.seq.Add(1), "chromeDevtools", string(raw))
				b.count("setup_command:" + method)
				b.log("bridge.setup_command", map[string]any{"method": method, "id": id})
				p.send(websocket.BinaryMessage, encoded)
			}
			// Default to skipping inline `debugger;` anti-debug traps while
			// keeping Debugger.scriptParsed events active; BreakpointTool flips
			// skip=false whenever an explicit breakpoint is installed.
			b.sendInternalCommand(p, "Debugger.setSkipAllPauses", map[string]any{"skip": true})
			if len(resumeParams) > 0 {
				b.sendInternalCommand(p, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
				b.sendInternalCommand(p, "Page.startScreencast", resumeParams)
				visibleMsg := []byte(`{"method":"Page.screencastVisibilityChanged","params":{"visible":true}}`)
				for _, c := range activeClients {
					c.send(websocket.TextMessage, visibleMsg)
				}
			}
		case "chromeDevtoolsResult":
			if len(frame.Payload) == 0 {
				b.count("empty_result")
				b.log("bridge.empty_result", nil)
				continue
			}
			b.upstream(p, []byte(frame.Payload), frameMeta{Inner: frame.Fields, Outer: frame.Outer, Bytes: len(raw)})
		case "addJsContext", "removeJsContext", "connectJsContext":
			b.count("event:" + frame.Category)
			b.log("bridge.jscontext", map[string]any{"category": frame.Category, "jscontext_id": frame.JsContext, "fields": frame.Fields})
			if frame.Category == "addJsContext" && frame.JsContext != "" {
				if encoded, err := EncodeConnectJsContext(b.seq.Add(1), frame.JsContext); err == nil {
					b.count("setup_command:connectJsContext")
					b.log("bridge.connect_request", map[string]any{"jscontext_id": frame.JsContext})
					p.send(websocket.BinaryMessage, encoded)
				}
			}
		default:
			if frame.Category != "pong" {
				b.log("miniapp.category", map[string]any{"category": frame.Category})
			}
		}
	}
}
func (b *Server) acceptClient(w http.ResponseWriter, r *http.Request) {
	if !b.localOnly(r) {
		http.Error(w, "loopback only", http.StatusForbidden)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		host := b.CDPAddress()
		if r.Host != "" && (b.insecure || isLoopbackHost(r.Host)) {
			host = r.Host
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch r.URL.Path {
		case "/", "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Browser": "WMPF owned runtime", "Protocol-Version": "1.3",
				"webSocketDebuggerUrl": "ws://" + host + "/browser",
			})
			return
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id": "owned-runtime", "type": "page", "title": "WMPF owned runtime",
				"url": "ws://" + host + "/browser", "webSocketDebuggerUrl": "ws://" + host + "/browser",
			}})
			return
		}
	}
	p, err := b.upgrade(w, r)
	if err != nil {
		return
	}
	// /browser is the browser-level endpoint: DevTools connects there to get
	// its own target selector and attach targets with flat sessions. The
	// message path is identical (same runtime channel, sessionId passes
	// through unchanged).
	p.browser = strings.HasPrefix(r.URL.Path, "/browser")
	p.pinAppID = strings.TrimSpace(r.URL.Query().Get("appid"))
	b.mu.Lock()
	b.clients[p] = true
	b.mu.Unlock()
	defer func() {
		p.ws.Close()
		b.mu.Lock()
		delete(b.clients, p)
		delete(b.screencastClients, p)
		for id, row := range b.routes {
			if row.client == p {
				row.timer.Stop()
				delete(b.routes, id)
			}
		}
		b.mu.Unlock()
	}()
	for {
		_, raw, err := p.ws.ReadMessage()
		if err != nil {
			return
		}
		b.downstream(p, raw)
	}
}
func (b *Server) sendInternalCommand(target *peer, method string, params any) {
	if target == nil || target.ws == nil {
		return
	}
	id := b.id.Add(1)
	if params == nil {
		params = map[string]any{}
	}
	raw, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return
	}
	encoded, err := Encode(b.seq.Add(1), "chromeDevtools", string(raw))
	if err != nil {
		return
	}
	b.count("internal_command:" + method)
	b.log("bridge.setup_command", map[string]any{"method": method, "id": id})
	_ = target.send(websocket.BinaryMessage, encoded)
}

func sendError(p *peer, id json.RawMessage, code int, message string) {
	raw, _ := json.Marshal(map[string]any{"id": id, "error": map[string]any{"code": code, "message": message}})
	p.send(websocket.TextMessage, raw)
}
func (b *Server) downstream(p *peer, raw []byte) {
	var message map[string]json.RawMessage
	if json.Unmarshal(raw, &message) != nil {
		return
	}
	var method string
	json.Unmarshal(message["method"], &method)
	if method == "" {
		return
	}
	b.count("command:" + method)
	original := message["id"]
	if method == "Page.getFrameTree" {
		sendError(p, original, -32601, "Page.getFrameTree disabled: current runtime frame filter can crash")
		return
	}
	b.mu.Lock()
	if method == "Page.startScreencast" {
		if b.screencastClients == nil {
			b.screencastClients = map[*peer]json.RawMessage{}
		}
		params := json.RawMessage(`{}`)
		if len(message["params"]) > 0 {
			params = append(json.RawMessage{}, message["params"]...)
		}
		b.screencastClients[p] = params
		b.lastScreencastParams = params
	} else if method == "Page.stopScreencast" {
		delete(b.screencastClients, p)
	}
	// A runtime whose WebSocket handshake just completed may not be registered
	// yet for a few microseconds; give that window a moment to close instead of
	// failing a command that raced it. A client pinned to one applet never
	// falls back to another applet's target.
	deadline := time.Now().Add(200 * time.Millisecond)
	var target *peer
	for {
		target = b.selectTargetLocked(p)
		if target != nil {
			break
		}
		if p.pinAppID != "" {
			b.mu.Unlock()
			sendError(p, original, -32000, "CDP target not connected")
			return
		}
		b.mu.Unlock()
		if time.Now().After(deadline) {
			sendError(p, original, -32000, "CDP runtime not connected")
			return
		}
		time.Sleep(2 * time.Millisecond)
		b.mu.Lock()
	}
	var routeID uint64
	hasRoute := false
	if len(original) > 0 {
		if len(b.routes) >= 4096 {
			b.mu.Unlock()
			sendError(p, original, -32000, "CDP pending limit exceeded")
			return
		}
		id := b.id.Add(1)
		routeID = id
		hasRoute = true
		message["id"], _ = json.Marshal(id)
		timer := time.AfterFunc(b.routeTimeout, func() {
			b.mu.Lock()
			row := b.routes[id]
			delete(b.routes, id)
			b.mu.Unlock()
			if row != nil {
				sendError(row.client, row.original, -32000, "CDP target response timed out")
			}
		})
		b.routes[id] = &route{client: p, target: target, original: append(json.RawMessage{}, original...), timer: timer}
	}
	b.mu.Unlock()
	dropRoute := func() {
		if !hasRoute {
			return
		}
		b.mu.Lock()
		row := b.routes[routeID]
		delete(b.routes, routeID)
		b.mu.Unlock()
		if row != nil {
			row.timer.Stop()
		}
	}
	if method == "Page.startScreencast" {
		b.sendInternalCommand(target, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
	}
	payload, _ := json.Marshal(message)
	encoded, err := Encode(b.seq.Add(1), "chromeDevtools", string(payload))
	if err != nil {
		dropRoute()
		if hasRoute {
			sendError(p, original, -32000, "CDP frame encode failed")
		}
		return
	}
	if err := target.send(websocket.BinaryMessage, encoded); err != nil {
		dropRoute()
		if hasRoute {
			sendError(p, original, -32000, "CDP target send failed")
		}
	}
}

type frameMeta struct {
	Inner []string
	Outer []string
	Bytes int
}

func (b *Server) upstream(source *peer, raw []byte, meta frameMeta) {
	var message map[string]json.RawMessage
	if json.Unmarshal(raw, &message) != nil {
		b.count("upstream_parse_error")
		b.log("bridge.parse_error", nil)
		return
	}
	if original := message["id"]; len(original) > 0 {
		var id uint64
		if json.Unmarshal(original, &id) != nil {
			b.count("upstream_bad_id")
			return
		}
		b.mu.Lock()
		row := b.routes[id]
		if row != nil && row.target == source {
			delete(b.routes, id)
		} else if row != nil {
			b.mu.Unlock()
			b.count("stale_response")
			b.log("bridge.stale_response", map[string]any{"id": id})
			return
		}
		b.mu.Unlock()
		if row == nil {
			b.count("unrouted")
			b.log("bridge.unrouted", map[string]any{"id": id})
			return
		}
		row.timer.Stop()
		message["id"] = row.original
		encoded, _ := json.Marshal(message)
		row.client.send(websocket.TextMessage, encoded)
		return
	}
	if len(message["method"]) == 0 {
		b.count("upstream_without_method")
		keys := make([]string, 0, len(message))
		for k := range message {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if b.count("shape:"+strings.Join(keys, ",")) == 1 {
			b.log("bridge.unknown_upstream", map[string]any{
				"keys":         keys,
				"bytes":        len(raw),
				"has_console":  bytes.Contains(raw, []byte("consoleAPICalled")),
				"inner_fields": meta.Inner,
				"outer_fields": meta.Outer,
				"frame_bytes":  meta.Bytes,
			})
		}
		return
	}
	var method, sessionID string
	json.Unmarshal(message["method"], &method)
	json.Unmarshal(message["sessionId"], &sessionID)
	eventCount := b.count("event:" + method)
	b.mu.Lock()
	isActive := b.activeTarget == source
	srcApp := source.label
	srcID := source.id
	if !isActive && srcApp == "" {
		b.mu.Unlock()
		b.count("stale_event")
		b.log("bridge.stale_event", map[string]any{"method": method, "session_id": sessionID})
		return
	}
	clients := []*peer{}
	for p := range b.clients {
		if p.pinAppID != "" {
			if srcApp != "" && p.pinAppID == srcApp {
				clients = append(clients, p)
			}
			continue
		}
		if isActive {
			clients = append(clients, p)
		}
	}
	b.mu.Unlock()
	if b.onDiagnostic != nil {
		if event := diagnostic(method, message["params"]); event != nil {
			event["target"] = srcID
			if srcApp != "" {
				event["appid"] = srcApp
			}
			b.onDiagnostic(event)
		}
	}
	fields := map[string]any{"method": method, "session_id": sessionID, "clients": len(clients)}
	forward := raw
	if method == "Page.screencastVisibilityChanged" {
		var params struct {
			Visible *bool `json:"visible"`
		}
		if json.Unmarshal(message["params"], &params) == nil && params.Visible != nil {
			fields["visible"] = *params.Visible
			if !*params.Visible {
				// Keep DevTools screencast interactive when the native window loses
				// OS focus or is cloaked; raw upstream visible=false is still logged.
				var pm map[string]any
				if json.Unmarshal(message["params"], &pm) == nil {
					pm["visible"] = true
					if encodedParams, err := json.Marshal(pm); err == nil {
						message["params"] = encodedParams
						if rewritten, err := json.Marshal(message); err == nil {
							forward = rewritten
							fields["rewritten_visible"] = true
						}
					}
				}
				b.sendInternalCommand(source, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
			}
		}
	}
	// Sampling high-frequency events keeps log I/O off the hot path: a busy
	// page emits many Network.* events per second and writing each one delayed
	// forwarding to DevTools.
	if eventCount <= 5 || eventCount%200 == 0 {
		b.log("bridge.event", fields)
	}
	b.count("broadcast")
	for _, p := range clients {
		p.send(websocket.TextMessage, forward)
	}
}
