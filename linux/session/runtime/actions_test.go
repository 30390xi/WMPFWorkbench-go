//go:build unix

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"os"
	"strings"
	"testing"
)

// Uses the same visible window as TestScreenshotOnXvfb.
func checkNativeWaits(t *testing.T, ctx context.Context, rt *Runtime) {
	t.Helper()
	batchOf := func(n int) json.RawMessage {
		return json.RawMessage(`{"steps":[` + strings.Repeat(`{"action":"wait"},`, n-1) + `{"action":"wait","after":"light"}]}`)
	}
	if _, err := rt.batch(ctx, batchOf(21)); err == nil {
		t.Fatal("batch accepted 21 steps")
	}
	full, err := rt.batch(ctx, batchOf(20))
	if err != nil {
		t.Fatal(err)
	}
	completed := full.(map[string]any)["steps"].([]map[string]any)
	if len(completed) != 20 || completed[19]["after_inspect"] == nil {
		t.Fatal("batch did not execute the final step")
	}
	for _, args := range []string{
		`{"steps":[]}`,
		`{"steps":[{"action":"wait","wait_for":{"idle_ms":50,"timeout_ms":50}}]}`,
		`{"steps":[{"action":"wait","wait_for":{"text_appear":"content"}}]}`,
		`{"steps":[{"action":"wait","session_id":"other"}]}`,
		`{"steps":[{"action":"wait","after":"screenshot"},{"action":"input"}]}`,
	} {
		if _, err := rt.batch(ctx, json.RawMessage(args)); err == nil {
			t.Errorf("batch accepted %s", args)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := rt.act(cancelled, json.RawMessage(`{"action":"wait"}`)); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled wait: %v", err)
	}
	for _, stop := range []bool{true, false} {
		args := fmt.Sprintf(`{"steps":[{"action":"wait","wait_for":{"window_state":"hidden","timeout_ms":20}},{"action":"wait","after":"light"}],"stop_on_error":%t}`, stop)
		value, err := rt.batch(ctx, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		out := value.(map[string]any)
		steps := out["steps"].([]map[string]any)
		if out["ok"] != false || steps[0]["code"] != "timeout" || out["after_inspect"].(map[string]any)["window_state"] != "visible" {
			t.Fatalf("lost timeout or final state: %v", out)
		}
		if stop && len(steps) != 1 || !stop && (len(steps) != 2 || steps[1]["ok"] != true || steps[1]["after_inspect"] == nil) {
			t.Fatalf("stop_on_error=%v: %v", stop, steps)
		}
	}
	value, err := rt.act(ctx, json.RawMessage(`{"action":"wait","wait_for":{"idle_ms":10},"after":"screenshot","grid":true}`))
	if err != nil {
		t.Fatal(err)
	}
	out := value.(map[string]any)
	shot := out["after_screenshot"].(map[string]any)
	f, err := os.Open(shot["path"].(string))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := jpeg.DecodeConfig(f)
	if err != nil || img.Width != 160 || img.Height != 120 || shot["grid"] != true || out["ok"] != true {
		t.Fatalf("wait capture: %v, %v", out, err)
	}
}
