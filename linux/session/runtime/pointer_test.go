//go:build unix

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

const testTap = `{"action":"tap_xy","input_mode":"os","x":12,"y":17}`

func refusePointer(t *testing.T, ctx context.Context, rt *Runtime, reason string) {
	t.Helper()
	if _, err := rt.act(ctx, json.RawMessage(testTap)); err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("expected tap rejection containing %q, got %v", reason, err)
	}
}

// Only run against the dedicated display created by TestScreenshotOnXvfb.
func checkPointerActions(t *testing.T, ctx context.Context, rt *Runtime, c *xgb.Conn, w xproto.Window) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mask := uint32(xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease | xproto.EventMaskButton1Motion)
	check(xproto.ChangeWindowAttributesChecked(c, w, xproto.CwEventMask, []uint32{mask}).Check())
	t.Setenv("WMPF_ALLOW_OS_INPUT", "")
	refusePointer(t, ctx, rt, "WMPF_ALLOW_OS_INPUT")
	t.Setenv("WMPF_ALLOW_OS_INPUT", "1")
	for _, args := range []string{
		`{"action":"tap_xy","x":12,"y":17}`,
		`{"action":"tap_xy","input_mode":"os","x":12}`,
		`{"action":"tap_xy","input_mode":"os","x":160,"y":17}`,
		`{"action":"tap_xy","input_mode":"os","x":12,"y":-1}`,
		`{"action":"tap_xy","input_mode":"os","x":1,"y":1,"coord_space":"screen"}`,
		`{"action":"tap_xy","input_mode":"os","x":0.25,"y":1}`,
		`{"action":"tap_xy","input_mode":"os","coord_space":"viewport_ratio","x":0.25,"y":1.01}`,
		`{"action":"swipe","input_mode":"os","coord_space":"viewport_ratio","from_x":0,"from_y":0,"to_x":0.001,"to_y":0}`,
		`{"action":"swipe","input_mode":"os","from_x":1,"from_y":1,"to_x":10,"to_y":120}`,
		`{"action":"swipe","input_mode":"os","from_x":1,"from_y":1,"to_x":10,"to_y":10,"duration_ms":2001}`,
		`{"action":"wait","input_mode":"os","x":1,"y":1}`,
		`{"action":"scroll","input_mode":"os","x":1}`,
		`{"action":"scroll","input_mode":"os","direction":"diagonal"}`,
		`{"action":"scroll","input_mode":"os","x":160,"y":1}`,
		`{"action":"scroll","input_mode":"os","duration_ms":100}`,
		`{"action":"tap_xy","input_mode":"os","x":1,"y":1,"direction":"up"}`,
	} {
		if _, err := rt.act(ctx, json.RawMessage(args)); err == nil {
			t.Errorf("accepted invalid pointer action %s", args)
		}
	}
	if _, err := rt.batch(ctx, json.RawMessage(`{"steps":[`+testTap+`,{"action":"tap_xy","x":5,"y":8}]}`)); err == nil {
		t.Fatal("batch ran before validating all steps")
	}
	root := xproto.Setup(c).DefaultScreen(c).Root
	overlay, err := xproto.NewWindowId(c)
	check(err)
	check(xproto.CreateWindowChecked(c, 0, overlay, root, 20, 20, 20, 20, 0, xproto.WindowClassInputOnly, 0, 0, nil).Check())
	check(xproto.MapWindowChecked(c, overlay).Check())
	refusePointer(t, ctx, rt, "pointer is not over")
	check(xproto.DestroyWindowChecked(c, overlay).Check())
	if event, err := c.PollForEvent(); err != nil || event != nil {
		t.Fatalf("refused actions delivered input: %v, %v", event, err)
	}

	const swipe = `{"action":"swipe","input_mode":"os","from_x":159,"from_y":119,"to_x":0,"to_y":0,"duration_ms":64}`
	const ratioSwipe = `{"action":"swipe","input_mode":"os","coord_space":"viewport_ratio","from_x":1,"from_y":1,"to_x":0,"to_y":0,"duration_ms":64}`
	value, err := rt.batch(ctx, json.RawMessage(`{"steps":[`+testTap+`,{"action":"wait"},`+ratioSwipe+`],"after":"screenshot"}`))
	check(err)
	batch := value.(map[string]any)
	steps := batch["steps"].([]map[string]any)
	if batch["ok"] != true || batch["after_screenshot"] == nil || len(steps) != 3 || steps[0]["input_sent"] != true || steps[2]["input_sent"] != true {
		t.Fatalf("pointer batch: %v", batch)
	}
	next := func() xgb.Event {
		t.Helper()
		for {
			event, err := c.PollForEvent()
			check(err)
			if event != nil {
				return event
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(time.Millisecond):
			}
		}
	}
	press := func(x, y int16) {
		t.Helper()
		e := next()
		if p, ok := e.(xproto.ButtonPressEvent); !ok || p.Detail != 1 || p.Event != w || p.EventX != x || p.EventY != y {
			t.Fatalf("expected press at (%d,%d), got %v", x, y, e)
		}
	}
	press(12, 17)
	if e, ok := next().(xproto.ButtonReleaseEvent); !ok || e.Detail != 1 || e.EventX != 12 || e.EventY != 17 {
		t.Fatalf("missing tap release: %v", e)
	}
	press(159, 119)
	intermediate := false
	for {
		e := next()
		if m, ok := e.(xproto.MotionNotifyEvent); ok {
			if m.State&xproto.ButtonMask1 != 0 && m.EventX > 0 && m.EventX < 159 {
				intermediate = true
			}
			continue
		}
		if r, ok := e.(xproto.ButtonReleaseEvent); !ok || !intermediate || r.Detail != 1 || r.EventX != 0 || r.EventY != 0 {
			t.Fatalf("unexpected drag end: %v, intermediate=%v", e, intermediate)
		}
		break
	}

	for _, tc := range []struct {
		options string
		button  xproto.Button
		x, y    int16
	}{
		{``, 5, 80, 60},
		{`,"coord_space":"viewport_ratio","x":0.25,"y":0.75`, 5, 40, 89},
		{`,"direction":"up","x":0,"y":9`, 4, 0, 9},
		{`,"direction":"left"`, 6, 80, 60},
		{`,"direction":"right"`, 7, 80, 60},
	} {
		_, err := rt.act(ctx, json.RawMessage(`{"action":"scroll","input_mode":"os"`+tc.options+`}`))
		check(err)
		p, pressed := next().(xproto.ButtonPressEvent)
		r, released := next().(xproto.ButtonReleaseEvent)
		if !pressed || !released || p.Detail != tc.button || r.Detail != tc.button || p.EventX != tc.x || p.EventY != tc.y || r.Event != w {
			t.Fatalf("wheel %s: got %v and %v", tc.options, p, r)
		}
	}

	drag, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := rt.act(drag, json.RawMessage(strings.Replace(swipe, ":64", ":2000", 1)))
		done <- err
	}()
	press(159, 119)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled swipe: %v", err)
	}
	q, err := xproto.QueryPointer(c, w).Reply()
	check(err)
	if q.Mask&xproto.ButtonMask1 != 0 {
		t.Fatal("cancelled drag left the mouse button down")
	}
}
