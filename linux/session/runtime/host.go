package runtime

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"wmpf-lab/bridge"
	"wmpf-lab/session"
)

// hostState is the single WMPF host and debug bridge shared by every applet
// session of one account. The vendor runtime refuses a second concurrent login
// for the same account, but one logged-in host can run several applets; each
// applet gets its own debug target connection on the shared bridge.
type hostState struct {
	mu sync.Mutex

	session *session.Session
	server  *bridge.Server

	hasTicket  bool
	ticketKey  string
	workDir    string
	rootDir    string
	jumpLib    string
	jumpTarget string

	applets    map[string]*Runtime // logical applet AppID -> runtime view
	pending    *pendingLaunch
	targets    map[string]uint64 // applet AppID -> bridge target id
	targetApps map[uint64]string // bridge target id -> applet AppID
	unclaimed  uint64            // setup target that arrived before its launch began

	// A two-hop jump may open a fresh debug target after the bridge applet is
	// closed. Keep the expected AppID for a short window so that target is
	// adopted instead of being left unlabeled.
	adoptAppID string
	adoptAfter uint64
	adoptUntil time.Time
}

type pendingLaunch struct {
	appID  string // session generation key (launch AppID; bridge AppID for two-hop)
	rt     *Runtime
	target uint64
	early  bool // target setup arrived before this launch started
}

func newHostState() *hostState {
	return &hostState{
		applets:    map[string]*Runtime{},
		targets:    map[string]uint64{},
		targetApps: map[uint64]string{},
	}
}

func (h *hostState) current() (*session.Session, *bridge.Server) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.session, h.server
}

func (h *hostState) register(appID string, rt *Runtime) {
	h.mu.Lock()
	h.applets[appID] = rt
	h.mu.Unlock()
}

func (h *hostState) child(appID string) *Runtime {
	h.mu.Lock()
	defer h.mu.Unlock()
	if rt := h.applets[appID]; rt != nil {
		return rt
	}
	if h.pending != nil && h.pending.appID == appID {
		return h.pending.rt
	}
	return nil
}

func (h *hostState) beginLaunch(appID string, rt *Runtime) *pendingLaunch {
	p := &pendingLaunch{appID: appID, rt: rt}
	var labelTarget uint64
	h.mu.Lock()
	h.pending = p
	h.adoptAppID = appID
	h.adoptAfter = 0
	h.adoptUntil = time.Now().Add(30 * time.Second)
	if h.unclaimed != 0 {
		tid := h.unclaimed
		h.unclaimed = 0
		h.targets[appID] = tid
		h.targetApps[tid] = appID
		p.target = tid
		p.early = true
		labelTarget = tid
	}
	server := h.server
	h.mu.Unlock()
	if labelTarget != 0 && server != nil {
		server.LabelTarget(labelTarget, appID)
	}
	return p
}

// finishLaunch clears the pending launch. When failed it also releases a target
// label that was assigned for it, so a later applet never inherits it.
func (h *hostState) finishLaunch(p *pendingLaunch, failed bool) {
	var labelTarget uint64
	h.mu.Lock()
	if h.pending == p {
		h.pending = nil
	}
	if failed && p != nil {
		h.adoptAppID = ""
		if p.target != 0 {
			labelTarget = p.target
			delete(h.targetApps, p.target)
			if h.targets[p.appID] == p.target {
				delete(h.targets, p.appID)
			}
		}
	}
	server := h.server
	h.mu.Unlock()
	if labelTarget != 0 && server != nil {
		server.LabelTarget(labelTarget, "")
	}
}

func bridgeDebugf(format string, args ...any) {
	if os.Getenv("WMPF_DEBUG_BRIDGE_EVENTS") == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "wmpf-bridge: "+format+"\n", args...)
}

func fieldUint64(v any) uint64 {
	switch n := v.(type) {
	case uint64:
		return n
	case int64:
		return uint64(n)
	case int:
		return uint64(n)
	case float64:
		return uint64(n)
	}
	return 0
}

// onBridgeEvent tags each new debug target with the applet being launched and
// turns setup/disconnect into per-applet readiness and connection state.
func (h *hostState) onBridgeEvent(event string, fields map[string]any) {
	switch event {
	case "miniapp.setup":
		tid := fieldUint64(fields["target"])
		if tid == 0 {
			return
		}
		var appID string
		var rt *Runtime
		var label bool
		var server *bridge.Server
		var current *session.Session
		h.mu.Lock()
		if existing, ok := h.targetApps[tid]; ok && existing != "" {
			appID = existing
			if h.pending != nil && h.pending.appID == appID {
				rt = h.pending.rt
			} else {
				rt = h.applets[appID]
			}
		} else if h.pending != nil {
			appID = h.pending.appID
			h.targetApps[tid] = appID
			h.targets[appID] = tid
			h.pending.target = tid
			rt = h.pending.rt
			label = true
		} else if h.adoptAppID != "" && time.Now().Before(h.adoptUntil) && tid > h.adoptAfter {
			// The target of a two-hop jump opened its own debug context after
			// the bridge applet was closed. Adopt that new target.
			appID = h.adoptAppID
			h.targetApps[tid] = appID
			h.targets[appID] = tid
			rt = h.applets[appID]
			label = true
			h.adoptAppID = ""
		} else {
			h.unclaimed = tid
		}
		server, current = h.server, h.session
		h.mu.Unlock()
		bridgeDebugf("setup target=%d appid=%q labeled=%v pending=%v adopt=%q", tid, appID, label, h.pending != nil, h.adoptAppID)
		if appID == "" {
			return
		}
		if label && server != nil {
			server.LabelTarget(tid, appID)
		}
		if rt != nil {
			rt.setConnected(true)
			rt.mu.Lock()
			rt.resetDiagnostics(true)
			rt.mu.Unlock()
		}
		if current != nil {
			current.MarkSetupFor(appID)
		}
	case "miniapp.target_disconnected":
		tid := fieldUint64(fields["target"])
		var appID string
		var rt *Runtime
		h.mu.Lock()
		appID = h.targetApps[tid]
		delete(h.targetApps, tid)
		if appID != "" && h.targets[appID] == tid {
			delete(h.targets, appID)
		}
		if h.unclaimed == tid {
			h.unclaimed = 0
		}
		if h.pending != nil && h.pending.target == tid {
			h.pending.target = 0
		}
		if h.pending != nil && h.pending.appID == appID {
			rt = h.pending.rt
		} else if appID != "" {
			rt = h.applets[appID]
		}
		h.mu.Unlock()
		bridgeDebugf("target_disconnected target=%d appid=%q", tid, appID)
		if rt != nil && appID != "" {
			rt.disconnectClient()
		}
	case "miniapp.disconnected":
		if fieldUint64(fields["target"]) != 0 {
			return
		}
		h.mu.Lock()
		var children []*Runtime
		seen := map[*Runtime]bool{}
		for _, rt := range h.applets {
			if !seen[rt] {
				seen[rt] = true
				children = append(children, rt)
			}
		}
		if h.pending != nil && h.pending.rt != nil && !seen[h.pending.rt] {
			children = append(children, h.pending.rt)
		}
		h.mu.Unlock()
		for _, rt := range children {
			rt.disconnectClient()
		}
	}
}

func (h *hostState) onDiagnostic(event map[string]any) {
	appID, _ := event["appid"].(string)
	if appID == "" {
		return
	}
	rt := h.child(appID)
	if rt == nil {
		return
	}
	clean := make(map[string]any, len(event))
	for k, v := range event {
		if k == "target" || k == "appid" {
			continue
		}
		clean[k] = v
	}
	rt.recordDiagnostic(clean)
}

// probeApplet is Session's per-applet CDP probe. The launching runtime owns the
// pinned connection, including during two-hop where the session generation is
// still keyed by the bridge applet.
func (h *hostState) probeApplet(ctx context.Context, appID string) bool {
	rt := h.child(appID)
	if rt == nil {
		return false
	}
	return rt.cdpReady(ctx)
}

// relabelApp moves the bridge target of oldID to newID after an in-app jump.
func (h *hostState) relabelApp(oldID, newID string) {
	if oldID == "" || newID == "" || oldID == newID {
		return
	}
	h.mu.Lock()
	tid, ok := h.targets[oldID]
	if ok {
		delete(h.targets, oldID)
		h.targets[newID] = tid
		h.targetApps[tid] = newID
		h.adoptAppID = newID
		h.adoptAfter = tid
		h.adoptUntil = time.Now().Add(30 * time.Second)
	}
	if h.pending != nil {
		if h.pending.appID == oldID {
			h.pending.appID = newID
		}
		if h.pending.target != 0 {
			h.targetApps[h.pending.target] = newID
		}
	}
	server := h.server
	h.mu.Unlock()
	bridgeDebugf("relabel %s->%s target=%d ok=%v", oldID, newID, tid, ok)
	if ok && server != nil {
		server.RelabelApp(oldID, newID)
	}
}

// removeApplet forgets appID's bridge target without touching other applets.
func (h *hostState) removeApplet(appID string) {
	h.mu.Lock()
	delete(h.applets, appID)
	tid, ok := h.targets[appID]
	if ok {
		delete(h.targets, appID)
		delete(h.targetApps, tid)
	}
	if ok && h.pending != nil && h.pending.target == tid {
		h.pending.target = 0
	}
	server := h.server
	h.mu.Unlock()
	if ok && server != nil {
		server.LabelTarget(tid, "")
	}
}

func (h *hostState) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.applets)
}

// othersRunning counts started applets other than appID, so a failed or
// interrupted launch only stops the host when nothing else depends on it.
func (h *hostState) othersRunning(appID string) int {
	h.mu.Lock()
	list := make([]*Runtime, 0, len(h.applets))
	for id, rt := range h.applets {
		if id != appID {
			list = append(list, rt)
		}
	}
	h.mu.Unlock()
	n := 0
	for _, rt := range list {
		if rt.Status(context.Background()).Started {
			n++
		}
	}
	return n
}

func (h *hostState) fields() (jumpLib, jumpTarget, workDir string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.jumpLib, h.jumpTarget, h.workDir
}

// stop tears down the shared host, debug bridge and every client connection.
func (h *hostState) stop(ctx context.Context, caller *Runtime) error {
	h.mu.Lock()
	current, server := h.session, h.server
	children := make([]*Runtime, 0, len(h.applets)+1)
	seen := map[*Runtime]bool{}
	for _, rt := range h.applets {
		if !seen[rt] {
			seen[rt] = true
			children = append(children, rt)
		}
	}
	if h.pending != nil && h.pending.rt != nil && !seen[h.pending.rt] {
		seen[h.pending.rt] = true
		children = append(children, h.pending.rt)
	}
	if caller != nil && !seen[caller] {
		children = append(children, caller)
	}
	h.session = nil
	h.server = nil
	h.hasTicket = false
	h.ticketKey = ""
	h.applets = map[string]*Runtime{}
	h.pending = nil
	h.targets = map[string]uint64{}
	h.targetApps = map[uint64]string{}
	h.unclaimed = 0
	h.adoptAppID = ""
	h.adoptAfter = 0
	h.adoptUntil = time.Time{}
	h.mu.Unlock()
	for _, rt := range children {
		rt.closeClient()
	}
	if server != nil {
		server.Close()
	}
	var err error
	if current != nil {
		err = current.Shutdown(ctx)
	}
	return err
}

func (r *Runtime) setConnected(v bool) {
	r.mu.Lock()
	if v {
		r.debugEpoch++
	}
	r.connected = v
	r.mu.Unlock()
}

func (r *Runtime) debugGeneration() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.debugEpoch
}

// disconnectClient marks this applet's debug target gone and forgets its
// pinned connection so the next command dials a fresh target.
func (r *Runtime) disconnectClient() {
	r.mu.Lock()
	conn := r.conn
	r.conn = nil
	r.connected = false
	r.resetDiagnostics(false)
	r.mu.Unlock()
	if conn != nil {
		conn.Close()
	}
}

func (r *Runtime) closeClient() {
	r.mu.Lock()
	conn := r.conn
	r.conn = nil
	r.connected = false
	r.resetDiagnostics(false)
	r.mu.Unlock()
	if r.debugTools != nil {
		r.debugTools.Stop()
	}
	if conn != nil {
		conn.Close()
	}
}

// bridgeEvent keeps the single-runtime event hook for tests that feed bridge
// state directly; production events go through hostState.onBridgeEvent.
func (r *Runtime) bridgeEvent(event string, _ map[string]any) {
	switch event {
	case "miniapp.setup":
		r.mu.Lock()
		r.connected = true
		r.resetDiagnostics(true)
		r.mu.Unlock()
	case "miniapp.disconnected":
		r.disconnectClient()
	}
}
