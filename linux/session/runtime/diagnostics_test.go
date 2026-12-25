//go:build unix

package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/mcpserver"
)

func TestDiagnosticMetadataAndCursorIsolation(t *testing.T) {
	rt := newRuntime(t)
	ctx := t.Context()
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	runtimePeer(t, rt.TargetAddress(),
		`{"method":"Runtime.consoleAPICalled","params":{"type":"warning","args":[{"value":"private-text"}]}}`,
		`{"method":"Runtime.consoleAPICalled","params":{"type":"assert","stackTrace":{"callFrames":[{"lineNumber":0,"columnNumber":2,"url":"private-text"}]}}}`,
		`{"method":"Runtime.exceptionThrown","params":{"exceptionDetails":{"text":"private-text","lineNumber":9,"exception":{"className":"TypeError","description":"private-text"}}}}`,
		`{"method":"Page.loadEventFired","params":{"extra":"private-text"}}`,
		`{"method":"Network.responseReceived","params":{"response":{"status":404,"headers":{"x":"private-text"}}}}`,
		`{"method":"Network.requestWillBeSent","params":{"request":{"url":"private-text"}}}`,
		`{"method":"Network.responseReceived","params":{"response":{"status":200}}}`,
		`{"method":"Network.loadingFinished","params":{}}`,
		`{"method":"Network.responseReceived","params":{"response":{"status":999}}}`,
		`{"method":"Network.loadingFailed","params":{"errorText":"private-text"}}`,
		`{"method":"Network.responseReceived","params":{"response":{"status":503}}}`,
		`{"method":"Network.responseReceivedExtraInfo","params":{"text":"private-text"}}`)
	req := mcpserver.LaunchRequest{AppID: "wx1234567890abcdef", CfgPath: writeLaunchConfig(t), Timeout: 5 * time.Second}
	if _, err := rt.Launch(ctx, req); err != nil {
		t.Fatal(err)
	}
	result, err := rt.readConsole(ctx, json.RawMessage(`{"level":"error","limit":1}`))
	if err != nil {
		t.Fatal(err)
	}
	console := result.(cdp.Page)
	if console.Count != 1 || console.Events[0]["params"].(map[string]any)["lineNumber"] != float64(0) {
		t.Fatalf("assertion lost after filtering: %+v", console)
	}
	result, err = rt.readEvents(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	page := result.(cdp.Page)
	encoded, err := json.Marshal(page)
	if err != nil || page.Count != 11 || bytes.Contains(encoded, []byte("private-text")) || !bytes.Contains(encoded, []byte(`"class":"TypeError"`)) || !bytes.Contains(encoded, []byte(`"status":404`)) || !bytes.Contains(encoded, []byte(`"lineNumber":9`)) {
		t.Fatalf("unexpected diagnostics: %s %v", encoded, err)
	}
	for _, args := range []string{`{"limit":0}`, `{"wait_ms":3001}`, `{"session_id":"wx0000000000000000"}`, `{"max_bytes":2047}`} {
		if _, err := rt.readEvents(ctx, json.RawMessage(args)); err == nil {
			t.Errorf("accepted %s", args)
		}
	}
	cursor, _ := json.Marshal(map[string]string{"since": page.NextCursor})
	if next, err := rt.readEvents(ctx, cursor); err != nil || next.(cdp.Page).Count != 0 {
		t.Fatalf("cursor replayed events: %v %v", next, err)
	}
	summary := func() networkSummary {
		t.Helper()
		value, err := rt.readNetwork(ctx, json.RawMessage(`{"action":"summary","session_id":"wx1234567890abcdef"}`))
		if err != nil {
			t.Fatal(err)
		}
		return value.(networkSummary)
	}
	stats := summary()
	if stats.Requests != 1 || stats.Finished != 1 || stats.Failed != 1 || stats.Responses != 4 || stats.UnknownStatus != 1 || len(stats.Statuses) != 3 || stats.Statuses[404] != 1 || stats.Statuses[200] != 1 || stats.Statuses[503] != 1 {
		t.Fatalf("unexpected network counts: %+v", stats)
	}
	t.Setenv("DISPLAY", "")
	view := rt.snapshotTool("")
	snapshot, err := view.Call(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot.(map[string]any)
	counts, ok := before["network_summary"].(networkSummary)
	if !ok || counts.Statuses[503] != 1 || before["window_state"] != "no_display" {
		t.Fatalf("missing headless debug diagnostics: %v", before)
	}
	rt.recordDiagnostic(map[string]any{"method": "Network.responseReceived", "params": map[string]any{"status": 200}})
	if counts.Statuses[200] != 1 || summary().Statuses[200] != 2 {
		t.Fatal("live counters mutated an earlier snapshot")
	}
	for _, input := range []string{`{"session_id":"other"}`, `{"action":"summary","session_id":"other"}`, `{"status_min":0}`, `{"status_min":600}`, `{"action":"summary","only_failed":true}`, `{"include_body":true}`} {
		if _, err := rt.readNetwork(ctx, json.RawMessage(input)); err == nil {
			t.Errorf("network accepted %s", input)
		}
	}
	value, err := rt.readNetwork(ctx, json.RawMessage(`{"only_failed":true,"status_min":500}`))
	if err != nil {
		t.Fatal(err)
	}
	failed := value.(cdp.Page)
	if failed.Count != 1 || failed.Events[0]["params"].(map[string]any)["status"] != float64(503) {
		t.Fatalf("unexpected server errors: %+v", failed)
	}
	rt.bridgeEvent("miniapp.setup", nil)
	if stats := summary(); stats.Responses != 0 || stats.Failed != 0 || len(stats.Statuses) != 0 {
		t.Fatalf("previous target network counts survived: %+v", stats)
	}
	if _, err := rt.readNetwork(ctx, cursor); !errors.Is(err, cdp.ErrCursor) {
		t.Fatalf("old network cursor after reset: %v", err)
	}
	if _, err := rt.readEvents(ctx, cursor); !errors.Is(err, cdp.ErrCursor) {
		t.Fatalf("old cursor after target reset: %v", err)
	}
	if err := rt.CloseApplet(ctx, req.AppID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := view.Call(ctx, nil); err == nil {
		t.Fatal("snapshot returned data for a closed applet")
	}
	if _, err := rt.readNetwork(ctx, json.RawMessage(`{"action":"summary"}`)); err == nil {
		t.Fatal("read network summary from closed applet")
	}
	if _, err := rt.readConsole(ctx, nil); err == nil {
		t.Fatal("read console from closed applet")
	}
}
