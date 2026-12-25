// Tests of the Manager's CDP plumbing, ported from WMPFWorkbench-go
// native/internal/dynamic/cdp_test.go (Apache-2.0) and run against the
// cdptest endpoint instead of an in-process fake: the commands travel over a
// real WebSocket and must all go to the root session, as the Linux bridge
// opens no flattened sessions. The fake page defined here is shared by the
// package's tests.
package dynamic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug/cdptest"
)

// sentCommand is one command the fake page received: its method, the
// expression or source it carried and its raw parameters.
type sentCommand struct {
	method, text, params string
}

// answerRule answers every Runtime.evaluate whose expression contains marker
// with value; the first matching rule wins.
type answerRule struct {
	marker string
	value  any
}

var errRefused = errors.New("Runtime.evaluate: Uncaught")

// fakePage is a CDP page that answers Runtime.evaluate with value unless a
// rule matches the expression, and registers scripts under rising identifiers.
type fakePage struct {
	server  *cdptest.Server
	mu      sync.Mutex
	scripts int
	value   any
	rules   []answerRule
}

func newFakePage(t *testing.T, value any, rules ...answerRule) *fakePage {
	t.Helper()
	page := &fakePage{value: value, rules: rules}
	page.server = cdptest.New(t)
	page.server.SetHandler(func(_ context.Context, method string, params json.RawMessage) (any, error) {
		return page.answer(method, params), nil
	})
	return page
}

func (p *fakePage) answer(method string, params json.RawMessage) any {
	var in struct {
		Expression string `json:"expression"`
	}
	_ = json.Unmarshal(params, &in)
	switch method {
	case "Page.addScriptToEvaluateOnNewDocument":
		p.mu.Lock()
		defer p.mu.Unlock()
		p.scripts++
		return map[string]any{"identifier": fmt.Sprintf("script-%d", p.scripts)}
	case "Runtime.evaluate":
		for _, rule := range p.rules {
			if strings.Contains(in.Expression, rule.marker) {
				return map[string]any{"result": map[string]any{"value": rule.value}}
			}
		}
		return map[string]any{"result": map[string]any{"value": p.value}}
	}
	return map[string]any{}
}

func (p *fakePage) dial(t *testing.T) *cdp.Session {
	t.Helper()
	return p.server.Dial(context.Background(), t)
}

// sent returns the commands the page received, in order. A command on a
// flattened session fails the test: the tools only use the root session.
func (p *fakePage) sent(t *testing.T) []sentCommand {
	t.Helper()
	var out []sentCommand
	for _, cmd := range p.server.Commands() {
		if cmd.SessionID != "" {
			t.Fatalf("%s went to flattened session %q", cmd.Method, cmd.SessionID)
		}
		var in struct {
			Expression string `json:"expression"`
			Source     string `json:"source"`
		}
		if err := json.Unmarshal(cmd.Params, &in); err != nil {
			t.Fatalf("%s params: %v", cmd.Method, err)
		}
		out = append(out, sentCommand{cmd.Method, in.Expression + in.Source, string(cmd.Params)})
	}
	return out
}

func TestCDPValue(t *testing.T) {
	raw := json.RawMessage(`{"result":{"value":{"ok":true,"items":[1,2]}}}`)
	value, err := cdpValue(raw)
	if err != nil {
		t.Fatal(err)
	}
	obj := value.(map[string]any)
	if obj["ok"] != true {
		t.Fatalf("value=%#v", obj)
	}
	for _, empty := range []string{`{"result":{}}`, `{"result":{"value":null}}`} {
		value, err := cdpValue(json.RawMessage(empty))
		if err != nil || value != nil {
			t.Fatalf("%s: value=%#v err=%v", empty, value, err)
		}
	}
	if _, err := cdpValue(json.RawMessage(`not json`)); err == nil {
		t.Fatal("a reply that is not JSON is an error")
	}
}

func TestNilTypedCDPDoesNotPanic(t *testing.T) {
	var session *cdp.Session
	m := New(t.TempDir(), func() CDP { return session })
	if _, err := m.AddScript(context.Background(), "1"); err == nil || err.Error() != "CDP 未连接" {
		t.Fatalf("expected not connected error, got %v", err)
	}
	if _, err := m.Eval(context.Background(), "1"); err == nil || err.Error() != "CDP 未连接" {
		t.Fatalf("expected not connected error, got %v", err)
	}
	for _, manager := range []*Manager{New(t.TempDir(), nil), New(t.TempDir(), func() CDP { return nil }).WithCDP(nil)} {
		if _, err := manager.Eval(context.Background(), "1"); err == nil || err.Error() != "CDP 未连接" {
			t.Fatalf("a Manager without a connection must say so, got %v", err)
		}
	}
}

func TestWithCDPPinsConnection(t *testing.T) {
	page := newFakePage(t, map[string]any{"ok": true, "items": []any{1.0, 2.0}})
	conn := page.dial(t)
	base := New(t.TempDir(), func() CDP { return nil })
	m := base.WithCDP(conn)

	value, err := m.Eval(context.Background(), "1+1")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"ok": true, "items": []any{1.0, 2.0}}; fmt.Sprint(value) != fmt.Sprint(want) {
		t.Fatalf("value=%#v want %#v", value, want)
	}
	identifier, err := m.AddScript(context.Background(), "window.x=1")
	if err != nil || identifier != "script-1" {
		t.Fatalf("identifier=%q err=%v", identifier, err)
	}
	sent := page.sent(t)
	if len(sent) != 2 || sent[0].method != "Runtime.evaluate" || sent[0].params != `{"awaitPromise":false,"expression":"1+1","returnByValue":true}` ||
		sent[1].method != "Page.addScriptToEvaluateOnNewDocument" || sent[1].params != `{"source":"window.x=1"}` {
		t.Fatalf("commands=%+v", sent)
	}
	// The view shares the storage root and lock, but the base is still unpinned.
	if m.root != base.root || m.mu != base.mu {
		t.Fatal("WithCDP must share the storage root and lock")
	}
	if _, err := base.Eval(context.Background(), "1"); err == nil {
		t.Fatal("the base Manager has no connection")
	}
	if New(t.TempDir(), nil).WithCDP(conn) == nil || (*Manager)(nil).WithCDP(conn) != nil {
		t.Fatal("WithCDP on a nil Manager is nil, on a Manager it is not")
	}
}

func TestAddScriptReadsEitherIdentifierShape(t *testing.T) {
	for _, reply := range []string{`{"identifier":"flat"}`, `{"result":{"identifier":"nested"}}`} {
		server := cdptest.New(t)
		server.SetHandler(func(context.Context, string, json.RawMessage) (any, error) {
			return json.RawMessage(reply), nil
		})
		m := New(t.TempDir(), func() CDP { return server.Dial(context.Background(), t) })
		want := "flat"
		if strings.Contains(reply, "nested") {
			want = "nested"
		}
		if identifier, err := m.AddScript(context.Background(), "1"); err != nil || identifier != want {
			t.Fatalf("%s: identifier=%q err=%v", reply, identifier, err)
		}
	}
}
