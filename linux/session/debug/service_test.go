package debug

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug/cdptest"
)

const testAppID = "wx0123456789abcdef"

// fakeSource is the runtime's debug channel as the tools see it.
type fakeSource struct {
	conn  *cdp.Session
	ws    string
	appID string
	err   error
}

func (f fakeSource) Connect(context.Context) (*cdp.Session, string, string, error) {
	if f.err != nil {
		return nil, "", "", f.err
	}
	if f.conn == nil {
		return nil, "", "", errors.New("no applet is ready; call launch first")
	}
	return f.conn, f.ws, f.appID, nil
}
func (f fakeSource) Websocket() string   { return f.ws }
func (f fakeSource) ActiveAppID() string { return f.appID }

// newEndpoint is a CDP endpoint that answers probes and reports a user agent.
func newEndpoint(t *testing.T) *cdptest.Server {
	t.Helper()
	endpoint := cdptest.New(t)
	endpoint.SetHandler(func(_ context.Context, method string, params json.RawMessage) (any, error) {
		var p struct {
			Expression string `json:"expression"`
		}
		_ = json.Unmarshal(params, &p)
		if p.Expression == "navigator.userAgent" {
			return map[string]any{"result": map[string]any{"type": "string", "value": "WMPF UA"}}, nil
		}
		return map[string]any{"result": map[string]any{"type": "number", "value": 1}}, nil
	})
	return endpoint
}

func call(t *testing.T, service *Service, name, arguments string) map[string]any {
	t.Helper()
	value, err := handler(t, service, name)(context.Background(), json.RawMessage(arguments))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	result, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%s returned %T", name, value)
	}
	return result
}

func handler(t *testing.T, service *Service, name string) func(context.Context, json.RawMessage) (any, error) {
	t.Helper()
	for _, tool := range service.Tools() {
		if tool.Name == name {
			return tool.Call
		}
	}
	t.Fatalf("tool %s is not registered", name)
	return nil
}

func TestLocalTargetsListTheOwnedRuntime(t *testing.T) {
	service := New(fakeSource{ws: "ws://127.0.0.1:62000/browser", appID: testAppID})
	result := call(t, service, "cdp_local_targets", `{}`)
	targets := result["targets"].([]any)
	if len(targets) != 1 {
		t.Fatal(result)
	}
	row := targets[0].(map[string]any)
	if row["id"] != testAppID || row["appid"] != testAppID || row["launched_appid"] != testAppID || row["jumped"] != false ||
		row["type"] != "page" || row["webSocketDebuggerUrl"] != "ws://127.0.0.1:62000/browser" || result["source"] != "owned_runtime" {
		t.Fatal(row)
	}
	// Without a running applet there is nothing to list.
	empty := call(t, New(fakeSource{ws: "ws://127.0.0.1:62000/browser"}), "cdp_local_targets", `{}`)
	if len(empty["targets"].([]any)) != 0 {
		t.Fatal(empty)
	}
}

func TestLocalTargetsHTTPDiscovery(t *testing.T) {
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/json/list":
			_, _ = w.Write([]byte(`[{"id":"owned-runtime","type":"page","title":"WMPF owned runtime","url":"ws://x/browser","webSocketDebuggerUrl":"ws://127.0.0.1:62000/browser"}]`))
		case "/json/version":
			_, _ = w.Write([]byte(`{"Browser":"WMPF owned runtime","Protocol-Version":"1.3"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer discovery.Close()
	service := New(fakeSource{ws: "ws://127.0.0.1:62000/browser", appID: testAppID})
	result := call(t, service, "cdp_local_targets", `{"base":"`+discovery.URL+`"}`)
	version := result["version"].(map[string]any)
	if version["Browser"] != "WMPF owned runtime" || result["base"] != discovery.URL {
		t.Fatal(result)
	}
	// The bridge's listing carries no app identity; the active session adds it.
	row := result["targets"].([]any)[0].(map[string]any)
	if row["appid"] != testAppID || row["launched_appid"] != testAppID || row["jumped"] != false {
		t.Fatal(row)
	}
	blocked := call(t, service, "cdp_local_targets", `{"base":"http://192.168.1.9:9222"}`)
	if blocked["grade"] != "blocked" || !strings.Contains(blocked["error"].(string), "回环") {
		t.Fatal(blocked)
	}
}

func TestConnectReusesTheRuntimeConnection(t *testing.T) {
	endpoint := newEndpoint(t)
	service := New(fakeSource{conn: endpoint.Dial(context.Background(), t), ws: endpoint.URL, appID: testAppID})
	result := call(t, service, "cdp_connect", `{}`)
	if result["ok"] != true || result["reused"] != true || result["version"] != "WMPF UA" {
		t.Fatal(result)
	}
	target := result["target"].(map[string]any)
	if target["id"] != "owned-runtime" || target["webSocketDebuggerUrl"] != endpoint.URL {
		t.Fatal(target)
	}
	// The same call with the session names the runtime's session.
	result = call(t, service, "cdp_connect", `{"session_id":"`+testAppID+`"}`)
	if result["ok"] != true || result["session_id"] != testAppID {
		t.Fatal(result)
	}
	result = call(t, service, "cdp_connect", `{"session_id":"wxffffffffffffffff"}`)
	if result["ok"] != false || result["error"] != "会话未就绪或不存在" {
		t.Fatal(result)
	}
	// One probe and one user agent read for each of the two successful calls.
	methods := map[string]int{}
	for _, command := range endpoint.Commands() {
		methods[command.Method]++
	}
	if methods["Runtime.evaluate"] != 4 {
		t.Fatal(methods)
	}
}

func TestConnectWithoutAnAppletFails(t *testing.T) {
	service := New(fakeSource{err: errors.New("the debug bridge is not running")})
	result := call(t, service, "cdp_connect", `{}`)
	if result["ok"] != false || result["error"] != "请先独立启动并等待会话调试连接就绪" {
		t.Fatal(result)
	}
	down := New(fakeSource{ws: "ws://127.0.0.1:1/browser", appID: testAppID, err: errors.New("no applet")})
	result = call(t, down, "cdp_connect", `{}`)
	if result["ok"] != false || result["error"] != "CDP 连接失败" {
		t.Fatal(result)
	}
	if _, err := handler(t, down, "cdp_connect")(context.Background(), json.RawMessage(`{"base":"ws://10.0.0.5:62000/browser"}`)); err == nil || !strings.Contains(err.Error(), "回环") {
		t.Fatalf("a non-loopback base must be refused, got %v", err)
	}
}

func TestConnectDialsOtherLoopbackEndpoints(t *testing.T) {
	endpoint := newEndpoint(t)
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"page-1","type":"page","title":"other","url":"about:blank","webSocketDebuggerUrl":"` + endpoint.URL + `"}]`))
	}))
	defer discovery.Close()
	service := New(fakeSource{ws: "ws://127.0.0.1:1/browser", appID: testAppID})
	// An HTTP base picks the first target whose URL or title contains target_substr.
	result := call(t, service, "cdp_connect", `{"base":"`+discovery.URL+`","target_substr":"other"}`)
	if result["ok"] != true || result["reused"] == true || result["version"] != "WMPF UA" {
		t.Fatal(result)
	}
	// The same WebSocket is reused on the next call instead of redialled.
	result = call(t, service, "cdp_connect", `{"base":"`+endpoint.URL+`"}`)
	if result["ok"] != true || result["reused"] != true {
		t.Fatal(result)
	}
	if none := call(t, service, "cdp_connect", `{"base":"`+discovery.URL+`","target_substr":"nothing-matches"}`); none["error"] != "没有可用的 CDP 目标" {
		t.Fatal(none)
	}
	service.Stop()
}

func TestSelectNamesTheOnlySession(t *testing.T) {
	endpoint := newEndpoint(t)
	service := New(fakeSource{conn: endpoint.Dial(context.Background(), t), ws: endpoint.URL, appID: testAppID})
	result := call(t, service, "cdp_select", `{}`)
	if result["ok"] != false || result["error"] != "session_id 必填" {
		t.Fatal(result)
	}
	result = call(t, service, "cdp_select", `{"session_id":"wxffffffffffffffff"}`)
	if result["ok"] != false || result["error"] != "会话未就绪或不存在" || result["session_id"] != "wxffffffffffffffff" {
		t.Fatal(result)
	}
	result = call(t, service, "cdp_select", `{"session_id":"`+testAppID+`"}`)
	if result["ok"] != true || result["cdp_websocket"] != endpoint.URL || result["reused"] != true {
		t.Fatal(result)
	}
}

func TestSelectWithADeadBridgeReportsIt(t *testing.T) {
	endpoint := newEndpoint(t)
	conn := endpoint.Dial(context.Background(), t)
	conn.Close()
	service := New(fakeSource{conn: conn, ws: endpoint.URL, appID: testAppID})
	result := call(t, service, "cdp_select", `{"session_id":"`+testAppID+`"}`)
	if result["ok"] != false || !strings.HasPrefix(result["error"].(string), "会话调试桥不可用") {
		t.Fatal(result)
	}
}

func TestAfterLaunchEnablesDefaultCapture(t *testing.T) {
	endpoint := newEndpoint(t)
	service := New(fakeSource{conn: endpoint.Dial(context.Background(), t), ws: endpoint.URL, appID: testAppID})
	service.UseStateDir(t.TempDir())
	service.AfterLaunch(context.Background(), testAppID)
	wxapi, cloud := false, false
	for _, command := range endpoint.Commands() {
		if command.Method != "Page.addScriptToEvaluateOnNewDocument" {
			continue
		}
		var p struct {
			Source string `json:"source"`
		}
		_ = json.Unmarshal(command.Params, &p)
		if strings.Contains(p.Source, "__wmpfWxAudit") {
			wxapi = true
		}
		if strings.Contains(p.Source, "__wmpfCloudAudit") {
			cloud = true
		}
	}
	if !wxapi || !cloud {
		t.Fatalf("AfterLaunch must install wxapi and cloud capture by default: wxapi=%v cloud=%v", wxapi, cloud)
	}
}

func TestToolsCarryTheContractText(t *testing.T) {
	names := map[string]bool{}
	for _, tool := range New(fakeSource{}).Tools() {
		if tool.Description == "" || !strings.HasPrefix(tool.Schema, "{") {
			t.Fatalf("%s: contract text missing", tool.Name)
		}
		names[tool.Name] = true
	}
	for _, name := range []string{"cdp_local_targets", "cdp_connect", "cdp_select"} {
		if !names[name] {
			t.Fatalf("%s is not registered", name)
		}
	}
}
