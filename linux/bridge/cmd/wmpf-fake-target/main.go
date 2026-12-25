// Command wmpf-fake-target stands in for the runtime's browser process on the
// private debug channel: it dials the bridge's target listener, plays the
// handshake the runtime plays when an applet page starts loading, and answers
// CDP commands with canned results. The bridge, the instrument and the MCP
// entry can then be exercised without a WeChat runtime.
//
//	wmpf-fake-target -target 127.0.0.1:9421 [-delay 2s] [-events]
//
// The page has the two execution contexts a mini-program page has: its top
// frame, and the iframe named appContext that holds the applet. Runtime.enable
// reports both. Runtime.evaluate answers 1+1 with 2, which is the readiness
// probe, the instrument's context probe with what that context holds, and any
// other expression with a string naming it. Page.captureScreenshot returns a
// 1x1 PNG, Target.setAutoAttach attaches the page as a flat session, and every
// other command gets an empty result. With -events a console call goes out
// every second.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"wmpf-lab/bridge"
)

const (
	pageURL   = "https://servicewechat.com/wx0123456789abcdef/1/page-frame.html"
	sessionID = "fake-session"
	pixel     = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	topFrame  = 1 // execution context of the page's top frame
	applet    = 2 // execution context of the iframe that holds the applet
)

type target struct {
	conn     *websocket.Conn
	seq      atomic.Uint64
	mu       sync.Mutex // websocket allows one writer at a time
	attached atomic.Bool
}

func (t *target) send(category, payload string) error {
	encoded, err := bridge.Encode(t.seq.Add(1), category, payload)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.conn.WriteMessage(websocket.BinaryMessage, encoded)
}

// event reports a CDP event, in the flat session when one is attached.
func (t *target) event(method string, params any) {
	message := map[string]any{"method": method, "params": params}
	if t.attached.Load() {
		message["sessionId"] = sessionID
	}
	payload, _ := json.Marshal(message)
	_ = t.send("chromeDevtoolsResult", string(payload))
}

// contexts reports the page's execution contexts, as Runtime.enable does.
func (t *target) contexts() {
	for _, frame := range []struct {
		id    int
		name  string
		frame string
	}{{topFrame, "", "fake-top"}, {applet, "appContext", "fake-applet"}} {
		t.event("Runtime.executionContextCreated", map[string]any{"context": map[string]any{
			"id": frame.id, "origin": "https://servicewechat.com", "name": frame.name,
			"auxData": map[string]any{"frameId": frame.frame, "isDefault": true}}})
	}
}

// remoteObject is a CDP RemoteObject for a value the fake page holds.
func remoteObject(value any) map[string]any {
	kind := "object"
	switch value.(type) {
	case int:
		kind = "number"
	case string:
		kind = "string"
	}
	return map[string]any{"type": kind, "value": value}
}

// evaluate answers for one execution context: the instrument's context probe
// (it tests for has_pages), its hook bundle (it binds __wmpfEvent), and the
// readiness probe.
func evaluate(expression string, contextID int) any {
	value := any(fmt.Sprintf("fake target saw: %s", expression))
	switch {
	case strings.Contains(expression, "has_pages:"):
		frame := map[string]any{"name": "", "is_top": true, "url": pageURL, "has_wx": false, "has_cfg": false, "has_pages": false}
		if contextID == applet {
			frame["name"], frame["is_top"] = "appContext", false
			frame["has_wx"], frame["has_cfg"], frame["has_pages"] = true, true, true
		}
		value = frame
	case strings.Contains(expression, "__wmpfEvent"):
		value = map[string]any{"ok": true, "events": []any{}}
	case expression == "1+1":
		value = 2
	}
	return map[string]any{"result": remoteObject(value)}
}

// answer is the result of one CDP command other than Runtime.evaluate.
func (t *target) answer(method string) any {
	switch method {
	case "Page.captureScreenshot":
		return map[string]any{"data": pixel}
	case "Page.addScriptToEvaluateOnNewDocument":
		return map[string]any{"identifier": "fake-script"}
	case "Target.getTargets":
		return map[string]any{"targetInfos": []any{map[string]any{
			"targetId": "fake-page", "type": "page", "title": "fake applet", "url": pageURL, "attached": t.attached.Load()}}}
	case "Target.attachToTarget":
		return map[string]any{"sessionId": sessionID}
	}
	return map[string]any{}
}

// command answers one CDP message the bridge forwarded from a client or sent
// on its own behalf, in the session it came in.
func (t *target) command(frame bridge.Frame) {
	var message struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Expression string `json:"expression"`
			ContextID  *int   `json:"contextId"`
		} `json:"params"`
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal([]byte(frame.Payload), &message) != nil || len(message.ID) == 0 {
		return
	}
	switch message.Method {
	case "Target.setAutoAttach":
		t.attached.Store(true)
		t.event("Target.attachedToTarget", map[string]any{"sessionId": sessionID, "waitForDebuggerOnStart": false,
			"targetInfo": map[string]any{"targetId": "fake-page", "type": "page", "title": "fake applet", "url": pageURL, "attached": true}})
	case "Target.attachToTarget":
		t.attached.Store(true)
	case "Runtime.enable":
		t.contexts()
	}
	result := any(map[string]any{})
	if message.Method == "Runtime.evaluate" {
		contextID := 0
		if message.Params.ContextID != nil {
			contextID = *message.Params.ContextID
		}
		result = evaluate(message.Params.Expression, contextID)
	} else {
		result = t.answer(message.Method)
	}
	response := map[string]any{"id": message.ID, "result": result}
	if message.SessionID != "" {
		response["sessionId"] = message.SessionID
	}
	payload, _ := json.Marshal(response)
	_ = t.send("chromeDevtoolsResult", string(payload))
}

func main() {
	address := flag.String("target", "127.0.0.1:9421", "address the bridge listens on for the runtime")
	delay := flag.Duration("delay", 0, "wait this long before dialing, as a runtime does until an applet loads")
	events := flag.Bool("events", false, "send a console event every second")
	flag.Parse()
	time.Sleep(*delay)
	u := url.URL{Scheme: "ws", Host: *address, Path: "/"}
	conn, _, err := websocket.DefaultDialer.Dial(u.String(), nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "wmpf-fake-target:", err)
		os.Exit(1)
	}
	defer conn.Close()
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	t := &target{conn: conn}
	// The runtime announces a page that starts loading; the bridge answers with its setup commands.
	if err := t.send("setupContext", "{}"); err != nil {
		fmt.Fprintln(os.Stderr, "wmpf-fake-target:", err)
		os.Exit(1)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				cancel()
				return
			}
			frame, err := bridge.Decode(raw)
			if err == nil && frame.Category == "chromeDevtools" {
				t.command(frame)
			}
		}
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for *events && stop.Err() == nil {
		<-ticker.C
		t.event("Runtime.consoleAPICalled", map[string]any{"type": "log", "executionContextId": applet,
			"timestamp": time.Now().UnixMilli(),
			"args":      []any{map[string]any{"type": "string", "value": "fake console line"}}})
	}
	<-stop.Done()
	conn.Close()
	<-done
}
