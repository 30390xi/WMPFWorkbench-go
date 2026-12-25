package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStatusProtectsHostPayloadsAndCountsOnlyJSCallbacks(t *testing.T) {
	r := &recordingRuntime{status: Status{Host: "running", PID: 42, LastEvents: []Event{
		{Name: "applet", Kind: "js_api_handler", Code: 91, Message: `openUrl {"url":"https://private.example"}`},
		{Name: "applet", Kind: "js_api_handler", Message: "openUrl private-encoded"},
		{Name: "applet", Kind: "applet_event_handler", Message: "openUrl private-event"},
		{Name: "applet", Kind: "js_api_handler", Message: "https://private.example"},
		{Name: "applet", Kind: "auto_login", Message: "private-account", Code: 4},
		{Name: "stdout", Text: "private-line", Error: "private-error"},
	}}}
	client := connect(t, r)
	for _, name := range []string{"runtime_status", "start_runtime"} {
		got := call(t, client, name, `{}`)
		data, err := json.Marshal(got)
		if err != nil || strings.Contains(string(data), "private") || got["diagnostics"] != nil || got["processes"] != nil {
			t.Fatalf("%s leaked private or optional fields", name)
		}
	}
	got := call(t, client, "runtime_status", `{"include_processes":true,"include_diagnostics":true}`)
	data, err := json.Marshal(got)
	if err != nil || strings.Contains(string(data), "private") {
		t.Fatal("diagnostics exposed host data")
	}
	diag := got["diagnostics"].(map[string]any)
	counts := diag["unhandled_js_apis"].(map[string]any)
	if diag["events_considered"] != float64(6) || len(counts) != 1 || counts["openUrl"] != float64(2) {
		t.Fatalf("unexpected callback summary: %v", diag)
	}
	if got["ready"] != false || got["processes"].([]any)[0].(map[string]any)["pid"] != float64(42) {
		t.Fatal("callback receipt changed host readiness or process identity")
	}
	if r.status.LastEvents[0].Code != 91 || !strings.Contains(r.status.LastEvents[0].Message, "private") {
		t.Fatal("the caller's history was modified")
	}
	call(t, client, "close_runtime", `{"all":true}`)
	stopped := call(t, client, "runtime_status", `{"include_processes":true}`)
	if len(stopped["processes"].([]any)) != 0 || stopped["diagnostics"] != nil {
		t.Fatal("stopped session retained host diagnostics")
	}
	if !rejected(t, client, "runtime_status", `{"include_processes":"true"}`) {
		t.Fatal("accepted a string instead of a boolean")
	}
}
