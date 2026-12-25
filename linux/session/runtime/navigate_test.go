//go:build unix

package runtime

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"wmpf-lab/session/mcpserver"
)

func TestNavigationRequiresMatchingLiveApplet(t *testing.T) {
	rt := newRuntime(t)
	rt.cfg.Debug = false
	ctx := t.Context()
	for _, input := range []string{
		`{}`, `{"path":"/"}`, `{"path":"../other"}`, `{"path":"//other/app"}`,
		`{"path":"https://other/"}`, `{"path":"pages/a\n"}`, `{"path":"pages/%2e%2e/a"}`,
		`{"path":"pages/a","method":"switchTab"}`, `{"path":"pages/a","appid":"other"}`,
	} {
		if _, err := rt.navigate(ctx, json.RawMessage(input)); err == nil || strings.Contains(err.Error(), "active applet") {
			t.Fatalf("invalid navigation %s reached session selection: %v", input, err)
		}
	}
	valid := json.RawMessage(`{"path":"/pages/index?tab=1"}`)
	if _, err := rt.navigate(ctx, valid); err == nil || !strings.Contains(err.Error(), "active applet") {
		t.Fatalf("no active session: %v", err)
	}
	const id = "wx1234567890abcdef"
	if _, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: id, CfgPath: writeLaunchConfig(t), Timeout: 3 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.navigate(ctx, json.RawMessage(`{"path":"pages/index","session_id":"wx0000000000000000"}`)); err == nil || !strings.Contains(err.Error(), "active applet") {
		t.Fatalf("session mismatch: %v", err)
	}
	if _, err := rt.navigate(ctx, valid); err == nil || !strings.Contains(err.Error(), "online launch") {
		t.Fatalf("unexpected result without online configuration: %v", err)
	}
	if s := rt.Status(ctx); !s.Started || s.AppID != id {
		t.Fatal("failed navigation closed the original applet")
	}
}

func TestProjectExportSessionLifetime(t *testing.T) {
	rt := newRuntime(t)
	rt.cfg.Debug = false
	ctx := t.Context()
	req := mcpserver.LaunchRequest{AppID: "wx1234567890abcdef", CfgPath: writeLaunchConfig(t), Timeout: 3 * time.Second}
	if _, err := rt.OpenProject(ctx, req.AppID); err == nil || !strings.Contains(err.Error(), "online launch") {
		t.Fatalf("idle host did not request normal online launch: %v", err)
	}
	if _, err := rt.Launch(ctx, req); err != nil {
		t.Fatal(err)
	}
	active, err := rt.OpenProject(ctx, req.AppID)
	if err != nil || !active() {
		t.Fatalf("could not reuse the project: %v", err)
	}
	if _, err := rt.OpenProject(ctx, "wx0000000000000000"); err == nil || !active() {
		t.Fatalf("another project interrupted the active applet: %v", err)
	}
	if err := rt.CloseApplet(ctx, req.AppID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Launch(ctx, req); err != nil {
		t.Fatal(err)
	}
	if active() {
		t.Fatal("old export followed a new session with the same appid")
	}
}

func TestRouteGuardProtectsOnlyActiveSession(t *testing.T) {
	t.Setenv("DISPLAY", "")
	rt := newRuntime(t)
	rt.cfg.Debug = false
	ctx := t.Context()
	guard := rt.guardTool()
	const id = "wx1234567890abcdef"
	set := json.RawMessage(`{"enabled":true,"session_id":"` + id + `"}`)
	if _, err := guard.Call(ctx, set); err == nil {
		t.Fatal("armed guard before launch")
	}
	req := mcpserver.LaunchRequest{AppID: id, CfgPath: writeLaunchConfig(t), Timeout: 3 * time.Second}
	if _, err := rt.Launch(ctx, req); err != nil {
		t.Fatal(err)
	}
	check := func(enabled bool) {
		t.Helper()
		value, err := guard.Call(ctx, json.RawMessage(`{}`))
		if err != nil || value.(map[string]any)["enabled"] != enabled || value.(map[string]any)["session_id"] != id {
			t.Fatalf("guard query: %v %v", value, err)
		}
		view, err := rt.snapshotTool("").Call(ctx, nil)
		if err != nil || view.(map[string]any)["route_guard_enabled"] != enabled {
			t.Fatalf("guard in snapshot: %v %v", view, err)
		}
	}
	check(false)
	if _, err := guard.Call(ctx, set); err != nil {
		t.Fatal(err)
	}
	if _, err := guard.Call(ctx, json.RawMessage(`{"session_id":"wx0000000000000000","enabled":false}`)); err == nil {
		t.Fatal("a different session disabled the guard")
	}
	check(true)
	if _, err := rt.navigate(ctx, json.RawMessage(`{"path":"pages/home"}`)); err == nil || !strings.Contains(err.Error(), "route.guard") {
		t.Fatalf("navigation reached configuration: %v", err)
	}
	for _, target := range []string{id, "wx0000000000000000"} {
		fresh := req
		fresh.AppID = target
		if _, err := rt.Launch(ctx, fresh); err == nil || !strings.Contains(err.Error(), "route.guard") {
			t.Fatalf("fresh launch %s: %v", target, err)
		}
	}
	reuse := req
	reuse.Reuse = true
	if result, err := rt.Launch(ctx, reuse); err != nil || !result.Reused || result.AppID != id {
		t.Fatalf("reuse: %+v %v", result, err)
	}
	check(true)
	if _, err := guard.Call(ctx, json.RawMessage(`{"enabled":false}`)); err != nil {
		t.Fatal(err)
	}
	check(false)
	if _, err := rt.navigate(ctx, json.RawMessage(`{"path":"pages/home"}`)); err == nil || !strings.Contains(err.Error(), "online launch") {
		t.Fatalf("disabled guard still blocked navigation: %v", err)
	}
	for _, warm := range []bool{true, false} {
		if _, err := guard.Call(ctx, set); err != nil {
			t.Fatal(err)
		}
		if err := rt.CloseApplet(ctx, id, warm); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Launch(ctx, req); err != nil {
			t.Fatal(err)
		}
		check(false)
	}
}
