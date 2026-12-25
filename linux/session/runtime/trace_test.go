package runtime

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"

	"wmpf-lab/session/mcpserver"
)

func TestNativeTraceFollowsCurrentLaunch(t *testing.T) {
	rt := newRuntime(t)
	rt.cfg.Debug = false
	ctx := t.Context()
	cfg := writeLaunchConfig(t)
	const id = "wx1234567890abcdef"
	if _, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: id, CfgPath: cfg, Timeout: 3 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.readTrace(ctx, json.RawMessage(`{"session_id":"wx0000000000000000"}`)); err == nil {
		t.Fatal("read another session's trace")
	}
	result, err := rt.readTrace(ctx, json.RawMessage(`{"action":"export","limit":1}`))
	if err != nil {
		t.Fatal(err)
	}
	path := result.(map[string]any)["path"].(string)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("private export: %v, %v", info, err)
	}
	data, err := os.ReadFile(path)
	var saved struct {
		Steps []nativeStep `json:"steps"`
	}
	if err != nil || bytes.Contains(data, []byte(cfg)) || json.Unmarshal(data, &saved) != nil || len(saved.Steps) != 1 || saved.Steps[0].Result != "started" {
		t.Fatalf("unexpected export: %s, %v", data, err)
	}
	if _, err := rt.readTrace(ctx, json.RawMessage(`{"action":"clear"}`)); err != nil {
		t.Fatal(err)
	}
	if got, err := rt.readTrace(ctx, nil); err != nil || got.(map[string]any)["count"] != 0 {
		t.Fatalf("clear left steps: %v, %v", got, err)
	}
	if _, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: "wx0000000000000001", CfgPath: cfg + ".missing", Timeout: 3 * time.Second}); err == nil {
		t.Fatal("missing configuration accepted")
	}
	got, err := rt.readTrace(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	steps := got.(map[string]any)["steps"].([]nativeStep)
	if len(steps) != 1 || steps[0].Action != "configuration" || steps[0].Result != "failed" {
		t.Fatalf("failed launch trace: %+v", got)
	}
}
