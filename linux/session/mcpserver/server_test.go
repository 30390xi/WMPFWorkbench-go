package mcpserver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// recordingRuntime is a Runtime that remembers what the tools asked for.
type recordingRuntime struct {
	status     Status
	calls      []string
	launchIn   LaunchRequest
	evaluateIn struct {
		expression   string
		awaitPromise bool
	}
	sendIn struct {
		method string
		params string
	}
}

func (r *recordingRuntime) Status(context.Context) Status {
	r.calls = append(r.calls, "status")
	return r.status
}

func (r *recordingRuntime) Start(context.Context) error {
	r.calls = append(r.calls, "start")
	return nil
}

func (r *recordingRuntime) DebugEnabled() bool { return true }

func (r *recordingRuntime) Launch(_ context.Context, req LaunchRequest) (LaunchResult, error) {
	r.calls = append(r.calls, "launch")
	r.launchIn = req
	r.status = Status{Host: "running", PID: 42, Started: true, Ready: true, AppID: req.AppID, CDP: "connected"}
	return LaunchResult{Status: r.status}, nil
}

func (r *recordingRuntime) CloseApplet(_ context.Context, appID string, keepWarm bool) error {
	r.calls = append(r.calls, "close:"+appID)
	if !keepWarm {
		return r.Shutdown(context.Background())
	}
	r.status = Status{Host: "running", PID: 42, CDP: "connected"}
	return nil
}

func (r *recordingRuntime) SetWindowVisibility(_ context.Context, id string, hide bool) (string, error) {
	if hide {
		r.calls = append(r.calls, "hide:"+id)
	} else {
		r.calls = append(r.calls, "restore:"+id)
	}
	return r.status.AppID, nil
}

func (r *recordingRuntime) ConfirmPhoneDialog(_ context.Context, req PhoneDialogRequest) (map[string]any, error) {
	action := req.Action
	if action == "" && req.Auto == nil {
		action = "allow"
	}
	r.calls = append(r.calls, "phone:"+action)
	return map[string]any{"ok": true, "result": action, "confirmed": true, "manual_dispatched": true}, nil
}

func (r *recordingRuntime) Shutdown(context.Context) error {
	r.calls = append(r.calls, "shutdown")
	r.status = Status{Host: "stopped", CDP: "disconnected"}
	return nil
}

func (r *recordingRuntime) Evaluate(_ context.Context, expression string, awaitPromise bool) (Evaluation, error) {
	r.calls = append(r.calls, "evaluate")
	r.evaluateIn.expression, r.evaluateIn.awaitPromise = expression, awaitPromise
	return Evaluation{Type: "number", Value: 7}, nil
}

func (r *recordingRuntime) Send(_ context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	r.calls = append(r.calls, "send")
	r.sendIn.method, r.sendIn.params = method, string(params)
	return json.RawMessage(`{"frameTree":{}}`), nil
}

// connect starts the server and one client over the in-memory transport.
func connect(t *testing.T, runtime Runtime) *mcp.ClientSession {
	t.Helper()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	go func() { _ = New(runtime, nil).Run(ctx, serverTransport) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// invoke calls a tool; arguments is its JSON object, or empty for none.
func invoke(t *testing.T, session *mcp.ClientSession, name, arguments string) (*mcp.CallToolResult, error) {
	t.Helper()
	var raw any
	if arguments != "" {
		raw = json.RawMessage(arguments)
	}
	return session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: raw})
}

// call invokes a tool that must succeed and returns its structured content.
func call(t *testing.T, session *mcp.ClientSession, name, arguments string) map[string]any {
	t.Helper()
	result, err := invoke(t, session, name, arguments)
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	if result.IsError {
		t.Fatalf("CallTool %s failed: %s", name, result.Content[0].(*mcp.TextContent).Text)
	}
	return result.StructuredContent.(map[string]any)
}

// rejected reports whether a tool call failed, as a protocol error or as an error result.
func rejected(t *testing.T, session *mcp.ClientSession, name, arguments string) bool {
	t.Helper()
	result, err := invoke(t, session, name, arguments)
	return err != nil || (result != nil && result.IsError)
}

func TestListsTheTools(t *testing.T) {
	session := connect(t, &recordingRuntime{})
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"cdp_evaluate", "cdp_send", "close_runtime", "confirm_phone_dialog", "launch", "runtime_status", "set_window_visibility", "start_runtime"}
	if len(list.Tools) != len(want) {
		t.Fatalf("tools = %d, want %d", len(list.Tools), len(want))
	}
	for i, tool := range list.Tools {
		if tool.Name != want[i] {
			t.Fatalf("tool %d = %s, want %s", i, tool.Name, want[i])
		}
	}
}

func TestStatusLaunchEvaluateClose(t *testing.T) {
	runtime := &recordingRuntime{status: Status{Host: "stopped", CDP: "disconnected"}}
	session := connect(t, runtime)

	status := call(t, session, "runtime_status", "")
	if status["host"] != "stopped" || status["ready"] != false {
		t.Fatalf("status = %v", status)
	}

	// Nothing is ready before a launch.
	if !rejected(t, session, "cdp_evaluate", `{"expression":"1+1"}`) {
		t.Fatal("cdp_evaluate succeeded before a launch")
	}

	status = call(t, session, "start_runtime", "")
	if status["host"] != "stopped" || len(runtime.calls) != 4 || runtime.calls[2] != "start" {
		t.Fatalf("start_runtime = %v, calls %v", status, runtime.calls)
	}

	status = call(t, session, "launch", `{"appid":"wx1234567890abcdef","cfg_path":"/tmp/launch.bin","wait_seconds":5}`)
	if status["ready"] != true || status["appid"] != "wx1234567890abcdef" || status["cdp"] != "connected" {
		t.Fatalf("status after launch = %v", status)
	}
	if runtime.launchIn.AppID != "wx1234567890abcdef" || runtime.launchIn.CfgPath != "/tmp/launch.bin" || runtime.launchIn.Timeout != 5*time.Second {
		t.Fatalf("Launch arguments = %+v", runtime.launchIn)
	}

	for _, hide := range []bool{true, false} {
		args, _ := json.Marshal(map[string]any{"session_id": runtime.status.AppID, "hide": hide})
		window := call(t, session, "set_window_visibility", string(args))
		if window["hidden"] != hide || window["session_id"] != runtime.status.AppID {
			t.Fatalf("window result = %v", window)
		}
	}

	evaluation := call(t, session, "cdp_evaluate", `{"expression":"6*7","await_promise":true}`)
	if evaluation["value"] != float64(7) || evaluation["type"] != "number" {
		t.Fatalf("evaluation = %v", evaluation)
	}
	if runtime.evaluateIn.expression != "6*7" || !runtime.evaluateIn.awaitPromise {
		t.Fatalf("Evaluate arguments = %+v", runtime.evaluateIn)
	}

	sent := call(t, session, "cdp_send", `{"method":"Page.getFrameTree"}`)
	if sent["result"].(map[string]any)["frameTree"] == nil {
		t.Fatalf("cdp_send = %v", sent)
	}
	if runtime.sendIn.method != "Page.getFrameTree" || runtime.sendIn.params != "{}" {
		t.Fatalf("Send arguments = %+v", runtime.sendIn)
	}

	status = call(t, session, "close_runtime", `{"session_id":"wx1234567890abcdef","keep_host_warm":true}`)
	if status["host"] != "running" || status["ready"] != false {
		t.Fatalf("status after close = %v", status)
	}
	status = call(t, session, "close_runtime", `{"all":true}`)
	if status["host"] != "stopped" {
		t.Fatalf("status after shutdown = %v", status)
	}
}

func TestLaunchUsesTheDefaultWait(t *testing.T) {
	runtime := &recordingRuntime{}
	session := connect(t, runtime)
	status := call(t, session, "launch", `{"appid":"wx1234567890abcdef","path":"pages/main"}`)
	if status["session_id"] != "wx1234567890abcdef" || status["reused"] != false || runtime.launchIn.Timeout != defaultWait*time.Second || runtime.launchIn.Entry != "pages/main" || runtime.launchIn.CfgPath != "" {
		t.Fatalf("online launch = %+v", runtime.launchIn)
	}
}

func TestRejectsBadArguments(t *testing.T) {
	runtime := &recordingRuntime{}
	session := connect(t, runtime)
	cases := []struct{ tool, arguments string }{
		{"launch", `{}`},
		{"launch", `{"name":"日历","appid":"wx1234567890abcdef"}`},
		{"launch", `{"name":"日历","cfg_path":"/tmp/app.bin"}`},
		{"launch", `{"appid":"wx123","cfg_path":"/tmp/launch.bin"}`},
		{"launch", `{"appid":"wx1234567890abcdef","path":"pages/main","cfg_path":"x"}`},
		{"launch", `{"appid":"wx1234567890abcdef","cfg_path":"/tmp/launch.bin","waits":3}`},
		{"launch", `{"appid":"wx1234567890abcdef","seconds":-1}`},
		{"launch", `{"appid":"wx1234567890abcdef","seconds":9223372037}`},
		{"close_runtime", `{"session_id":"wx1234567890abcdef","appid":"wx0000000000000000"}`},
		{"close_runtime", `{"all":true,"keep_host_warm":true}`},
		{"close_runtime", `{}`},
		{"set_window_visibility", `{}`},
		{"set_window_visibility", `{"hide":null}`},
		{"set_window_visibility", `{"hide":true,"pid":42}`},
		{"cdp_evaluate", `{"await_promise":true}`},
		{"cdp_send", `{"params":{}}`},
	}
	for _, test := range cases {
		if !rejected(t, session, test.tool, test.arguments) {
			t.Errorf("%s(%s) succeeded; want a tool error", test.tool, test.arguments)
		}
	}
	if len(runtime.calls) != 0 {
		t.Fatalf("rejected calls reached the runtime: %v", runtime.calls)
	}
}
