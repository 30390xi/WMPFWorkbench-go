// Package debug implements the reference workbench's CDP tools on the Linux
// runtime. The runtime has one debug channel per active applet, the bridge
// connection its tools share; the reference's per-client session routing
// collapses into that one session, whose ID is the AppID. Tool names,
// descriptions and argument schemas are the reference contract's, so a client
// written for it calls them the same way.
package debug

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/contract"
	cbreakpoint "wmpf-lab/session/debug/breakpoint"
	"wmpf-lab/session/debug/cdpkit"
	"wmpf-lab/session/debug/dynamic"
	cfetch "wmpf-lab/session/debug/fetch"
	"wmpf-lab/session/netdb"
	"wmpf-lab/session/toolkit"
)

// Source supplies the debug channel of the active applet.
type Source interface {
	// Connect returns the bridge connection of the active applet, the
	// WebSocket URL it answers on and the AppID, dialling the bridge when
	// needed. Without an applet or a bridge it returns an error.
	Connect(ctx context.Context) (*cdp.Session, string, string, error)
	// Websocket is the URL of the bridge's browser endpoint, "" while the
	// bridge is not running.
	Websocket() string
	// ActiveAppID is the AppID of the running applet, "" when none.
	ActiveAppID() string
}

// Service owns the connections of the debug tools: the active applet's, which
// belongs to the runtime, and those cdp_connect dialled to other loopback
// endpoints.
type Service struct {
	source Source
	mu     sync.Mutex
	others map[string]*cdp.Session
	bp     *cbreakpoint.Tool
	fe     *cfetch.Tool
	dyn    *dynamic.Manager
	net    *NetworkTool
	netDB  *netdb.Store
	netDir string
}

// New returns a service reading its applet from source.
func New(source Source) *Service {
	s := &Service{source: source, others: map[string]*cdp.Session{}}
	s.initDebuggers("")
	return s
}

// connect returns the active applet's connection and WebSocket.
func (s *Service) connect(ctx context.Context) (*cdp.Session, string, error) {
	conn, ws, _, err := s.source.Connect(ctx)
	if err != nil {
		return nil, "", err
	}
	return conn, ws, nil
}

// Stop closes the connections this service dialled itself.
func (s *Service) Stop() {
	if s.bp != nil {
		s.bp.Stop()
	}
	if s.fe != nil {
		s.fe.Stop()
	}
	s.mu.Lock()
	n := s.net
	others := s.others
	s.others = map[string]*cdp.Session{}
	s.mu.Unlock()
	if n != nil {
		n.Detach()
	}
	for _, conn := range others {
		conn.Close()
	}
}

// sessionWebsocket is the WebSocket of the runtime session sid, "" when no
// such applet is running. On Linux a session ID is an AppID.
func (s *Service) sessionWebsocket(sid string) string {
	sid = strings.TrimSpace(sid)
	if sid == "" || sid != s.source.ActiveAppID() {
		return ""
	}
	return s.source.Websocket()
}

// appIDForArgs resolves the applet a call names: an explicit appid, else the
// appid of session_id, else the active one.
func (s *Service) appIDForArgs(args map[string]any) string {
	if id := strings.TrimSpace(cdpkit.Str(args, "appid")); id != "" {
		return id
	}
	return s.source.ActiveAppID()
}

// Tool returns the contract entry of name with call as its handler.
func Tool(name string, call toolkit.Handler) toolkit.Tool {
	entry := contract.Must(name)
	return toolkit.Tool{Name: entry.Name, Description: entry.Description, Schema: entry.Schema, Call: call}
}

// Tools are the session tools; the packages of the other tools register
// their own.
func (s *Service) Tools() []toolkit.Tool {
	tools := []toolkit.Tool{
		Tool("cdp_local_targets", s.localTargets),
		Tool("cdp_connect", s.connectTool),
		Tool("cdp_select", s.selectTool),
		Tool("network", s.networkHandler),
	}
	return append(tools, s.dynamicTools()...)
}

// reusable reports whether conn still answers a command.
func reusable(ctx context.Context, conn *cdp.Session) bool {
	if conn == nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	_, err := conn.Send(probeCtx, "Runtime.evaluate", map[string]any{"expression": "1", "returnByValue": true}, "")
	return err == nil
}

// userAgent returns navigator.userAgent as the applet reports it.
func userAgent(ctx context.Context, conn *cdp.Session) any {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := conn.Send(probeCtx, "Runtime.evaluate", map[string]any{"expression": "navigator.userAgent", "returnByValue": true}, "")
	if err != nil {
		return nil
	}
	var response struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return nil
	}
	return response.Result.Value
}

var discoveryClient = &http.Client{
	Timeout:       4 * time.Second,
	Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// getJSON reads a loopback CDP discovery document.
func getJSON(ctx context.Context, base, path string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return err
	}
	resp, err := discoveryClient.Do(req)
	if err != nil {
		return errors.New("标准 HTTP 发现不可用")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("标准 HTTP 发现不可用")
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(target)
}

// isLoopbackURL reports whether raw is an http(s) or ws(s) URL on this
// machine; discovery and connections stay local.
func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ws", "wss":
	default:
		return false
	}
	host := u.Hostname()
	return strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1" || strings.HasPrefix(host, "127.")
}
