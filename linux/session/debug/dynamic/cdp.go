// Package dynamic implements runtime analysis features on top of the applet's
// CDP bridge: persistent userscripts, captured API calls and the platform
// spoof wrapper. It intentionally contains no Frida code and no hardcoded
// offsets.
//
// Port of WMPFWorkbench-go native/internal/dynamic/cdp.go (Apache-2.0).
// Changes for the Linux runtime: CDP is cdpkit.CDP, satisfied by the bridge's
// cdp.Session; every command goes to the root session, since the bridge opens
// no flattened sessions; the private-file writer the manifest uses is shared
// with the platform switch file; every embedded script starts with the lookup
// of the app-service frame, where wx lives on both runtimes.
package dynamic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"

	"wmpf-lab/session/debug/cdpkit"
)

// CDP is what the tools need from a connection: the bridge's cdp.Session.
type CDP = cdpkit.CDP

// Manager keeps the stored userscripts and platform switch under root and
// evaluates on the connection cdp returns.
type Manager struct {
	root string
	cdp  func() CDP
	mu   *sync.Mutex
}

func New(root string, cdp func() CDP) *Manager {
	_ = os.MkdirAll(root, 0700)
	return &Manager{root: root, cdp: cdp, mu: &sync.Mutex{}}
}

// WithCDP returns a lightweight Manager view sharing the same storage root and
// lock but pinned to a specific CDP connection, so concurrent sessions never
// inject scripts or evaluate against another active session's bridge.
func (m *Manager) WithCDP(conn CDP) *Manager {
	if m == nil {
		return nil
	}
	mu := m.mu
	if mu == nil {
		mu = &sync.Mutex{}
	}
	return &Manager{root: m.root, cdp: func() CDP { return conn }, mu: mu}
}

func (m *Manager) path(name string) string { return filepath.Join(m.root, name) }

func (m *Manager) client() (CDP, error) {
	if m == nil || m.cdp == nil {
		return nil, errors.New("CDP 未连接")
	}
	c := m.cdp()
	if c == nil {
		return nil, errors.New("CDP 未连接")
	}
	value := reflect.ValueOf(c)
	if value.Kind() == reflect.Ptr && value.IsNil() {
		return nil, errors.New("CDP 未连接")
	}
	return c, nil
}

func cdpValue(raw json.RawMessage) (any, error) {
	var response struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, err
	}
	if len(response.Result.Value) == 0 || string(response.Result.Value) == "null" {
		return nil, nil
	}
	var value any
	if err := json.Unmarshal(response.Result.Value, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func (m *Manager) Eval(ctx context.Context, expression string) (any, error) {
	c, err := m.client()
	if err != nil {
		return nil, err
	}
	raw, err := c.Send(ctx, "Runtime.evaluate", map[string]any{
		"expression": expression, "returnByValue": true, "awaitPromise": false,
	}, "")
	if err != nil {
		return nil, err
	}
	return cdpValue(raw)
}

func (m *Manager) AddScript(ctx context.Context, source string) (string, error) {
	c, err := m.client()
	if err != nil {
		return "", err
	}
	raw, err := c.Send(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": source}, "")
	if err != nil {
		return "", err
	}
	var response struct {
		Identifier string `json:"identifier"`
		Result     struct {
			Identifier string `json:"identifier"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return "", err
	}
	if response.Identifier != "" {
		return response.Identifier, nil
	}
	return response.Result.Identifier, nil
}

// writeFileAtomic writes data to path through a 0600 temporary file renamed
// into place, so a reader never sees a half-written file and the file never
// exists with wider permissions.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	_ = tmp.Chmod(0600)
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func jsString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func jsObject(value any) string {
	if value == nil {
		return "{}"
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func objectArgs(args map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range args {
		if strings.TrimSpace(key) == "" {
			continue
		}
		out[key] = value
	}
	return out
}

func requireString(args map[string]any, key string) (string, error) {
	value, _ := args[key].(string)
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("%s 不能为空", key)
	}
	return value, nil
}

// appServiceJS is the first statement of every embedded script and replay:
// the lookup of the applet's app-service context of window w, where wx,
// __wxConfig and getCurrentPages live. Root Runtime.evaluate runs in the top
// document, so the frame is taken by name first — iframe[name=app] on Linux,
// iframe[name=appContext] on the Windows runtime — and the reference's walk of
// every iframe stays as the fallback for unnamed or nested frames.
const appServiceJS = `const appService = w => {
  try {
    const doc = w && w.document;
    if (!doc || typeof doc.querySelector !== 'function') return null;
    const frame = doc.querySelector('iframe[name=app]') || doc.querySelector('iframe[name=appContext]');
    return frame && frame.contentWindow ? frame.contentWindow : null;
  } catch (e) { return null; }
};
`

// visitJS is the reference's walk of every iframe under w, calling install on
// each window, with the app-service frame of every visited window taken by
// name before the walk goes on.
const visitJS = `const visit = w => {
  for (const win of [w, appService(w)]) install(win);
  try {
    const frames = w && w.document ? w.document.querySelectorAll('iframe') : [];
    for (const f of frames) visit(f.contentWindow);
  } catch (e) {}
};
`

// locateJS returns the statements that bind the JS variable name to the applet
// object a replay needs: has is the JS test of window w, take the expression
// on w that yields the object. The app-service frame's object is used when it
// has one; otherwise the reference's walk of every iframe finds the last window
// that has it.
func locateJS(name, has, take string) string {
	return "let " + name + "=null;const has=w=>w&&" + has + ";const take=w=>" + take + ";" +
		"const visit=w=>{try{if(has(w))" + name + "=take(w);const fs=w&&w.document?w.document.querySelectorAll('iframe'):[];for(const f of fs)visit(f.contentWindow);}catch(e){}};" +
		"try{const app=appService(window);if(has(app))" + name + "=take(app);}catch(e){}if(!" + name + ")visit(window);"
}

// pollExpr reads and removes the outcome of one replay from the page's result
// map named results; it evaluates to null until the call answered.
func pollExpr(results, reqID string) string {
	return fmt.Sprintf("(() => { const id=%s; const map=window.%s; if(!map||!(id in map))return null; const v=map[id]; delete map[id]; return v; })()", jsString(reqID), results)
}
