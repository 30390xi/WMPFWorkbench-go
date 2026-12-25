package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"wmpf-lab/bridge/cdp"

	"github.com/gorilla/websocket"
)

// runtimePeer plays the runtime side of the private protocol: it sends
// setupContext, swallows the bridge's own setup commands and answers the first
// forwarded chromeDevtools request with a chromeDevtoolsResult.
type runtimePeer struct {
	t  *testing.T
	ws *websocket.Conn
}

func dialPeer(t *testing.T, url string, header http.Header) (*websocket.Conn, *http.Response) {
	t.Helper()
	dialer := *websocket.DefaultDialer
	ws, resp, err := dialer.Dial(url, header)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	return ws, resp
}

func newRuntimePeer(t *testing.T, addr string) *runtimePeer {
	t.Helper()
	p := &runtimePeer{t: t}
	p.ws, _ = dialPeer(t, "ws://"+addr, nil)
	t.Cleanup(func() { p.ws.Close() })
	raw, err := Encode(1, "setupContext", "{}")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ws.WriteMessage(websocket.BinaryMessage, raw); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *runtimePeer) read() Frame {
	p.t.Helper()
	// The lab host has two shared CPUs; re-arm the deadline per frame instead of
	// budgeting the whole session from the dial.
	p.ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, raw, err := p.ws.ReadMessage()
	if err != nil {
		p.t.Fatal(err)
	}
	f, err := Decode(raw)
	if err != nil {
		p.t.Fatal(err)
	}
	return f
}

// answer waits for the forwarded command carrying the client's expression and
// replies with the RemoteObject the task specifies.
func (p *runtimePeer) answer(expression string) {
	p.t.Helper()
	for {
		f := p.read()
		if f.Category != "chromeDevtools" {
			continue
		}
		var cmd struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
			Params struct {
				Expression string `json:"expression"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(f.Payload), &cmd) != nil || cmd.Method != "Runtime.evaluate" || cmd.Params.Expression != expression {
			continue
		}
		payload, _ := json.Marshal(map[string]any{"id": cmd.ID, "result": map[string]any{
			"result": map[string]any{"type": "number", "value": 42},
		}})
		raw, err := Encode(2, "chromeDevtoolsResult", string(payload))
		if err != nil {
			p.t.Fatal(err)
		}
		if err := p.ws.WriteMessage(websocket.BinaryMessage, raw); err != nil {
			p.t.Fatal(err)
		}
		return
	}
}

func TestEndToEndEvaluateThroughRuntimePeer(t *testing.T) {
	s, err := start(Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	peer := newRuntimePeer(t, s.TargetAddress())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := cdp.Dial(ctx, "ws://"+s.CDPAddress()+"/browser")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	// The bridge's own setup commands and the client's command come from
	// different goroutines, so the evaluate may sit between them; answer()
	// skips them instead of counting frames. One reader owns the socket:
	// two goroutines interleaving reads corrupt WebSocket framing.
	go peer.answer("6*7")

	raw, err := session.Send(ctx, "Runtime.evaluate", map[string]any{"expression": "6*7", "returnByValue": true}, "")
	if err != nil {
		t.Fatalf("%v; stats=%v", err, s.Stats())
	}
	var result struct {
		Result struct {
			Type  string  `json:"type"`
			Value float64 `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Result.Type != "number" || result.Result.Value != 42 {
		t.Fatalf("unexpected evaluate result %s (%v)", raw, err)
	}
	if s.Pending() != 0 {
		t.Fatal("route leak after response")
	}
}

func TestDiscoveryDocumentsAndOriginCheck(t *testing.T) {
	s, err := start(Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := "http://" + s.CDPAddress()
	resp, err := http.Get(base + "/json/version")
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	}
	var version map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&version); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if version["Browser"] != "WMPF owned runtime" || version["Protocol-Version"] != "1.3" ||
		version["webSocketDebuggerUrl"] != "ws://"+s.CDPAddress()+"/browser" {
		t.Fatal(version)
	}
	resp, err = http.Get(base + "/json/list")
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(list) != 1 || list[0]["id"] != "owned-runtime" || list[0]["type"] != "page" {
		t.Fatal(list)
	}

	for _, tc := range []struct {
		origin string
		ok     bool
	}{
		{"devtools://devtools", true},
		{"http://127.0.0.1:9222", true},
		{"http://localhost", true},
		{"https://evil.example", false},
		{"file://", false},
	} {
		_, _, err := websocket.DefaultDialer.Dial("ws://"+s.CDPAddress()+"/browser", http.Header{"Origin": {tc.origin}})
		if tc.ok != (err == nil) {
			t.Fatalf("origin %q: ok=%v err=%v", tc.origin, tc.ok, err)
		}
	}

	// Disabling the check also lifts the loopback-only restrictions.
	insecure, err := start(Options{Insecure: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer insecure.Close()
	ws, resp, err := websocket.DefaultDialer.Dial("ws://"+insecure.CDPAddress()+"/browser", http.Header{
		"Origin": {"https://evil.example"}, "Host": {"lab.example:62000"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	_ = resp
	ws2, _ := dialPeer(t, "ws://"+insecure.CDPAddress()+"/browser", nil)
	defer ws2.Close()
}

func TestPendingRouteTimesOut(t *testing.T) {
	s, err := start(Options{RouteTimeout: 50 * time.Millisecond}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	newRuntimePeer(t, s.TargetAddress())
	client, _ := dialPeer(t, "ws://"+s.CDPAddress(), nil)
	defer client.Close()
	if err := client.WriteJSON(map[string]any{"id": 5, "method": "Runtime.evaluate", "params": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	var reply struct {
		ID    int `json:"id"`
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := client.ReadJSON(&reply); err != nil || reply.ID != 5 || reply.Error.Code != -32000 || !strings.Contains(reply.Error.Message, "timed out") {
		t.Fatal(reply, err)
	}
	if s.Pending() != 0 {
		t.Fatal("timed-out route not removed")
	}
}

func TestCommandWithoutRuntimeIsRefused(t *testing.T) {
	s, err := start(Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	client, _ := dialPeer(t, "ws://"+s.CDPAddress(), nil)
	defer client.Close()
	if err := client.WriteJSON(map[string]any{"id": 1, "method": "Runtime.evaluate", "params": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := client.ReadJSON(&reply); err != nil || reply["error"].(map[string]any)["message"] != "CDP runtime not connected" {
		t.Fatal(reply, err)
	}
}
