//go:build unix

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"wmpf-lab/session/toolkit"
)

var (
	errHidden   = errors.New("applet window is hidden")
	errObscured = errors.New("applet window is obscured")
	errClipped  = errors.New("applet window is partially off-screen or clipped")
)

type windowSnapshot struct {
	id       xproto.Window
	geometry *xproto.GetGeometryReply
	visual   xproto.Visualid
}

// windowSnapshotOf returns the geometry even if the window is hidden or
// covered. Only a nil error allows a subsequent pixel read.
func windowSnapshotOf(ctx context.Context, c *xgb.Conn, r *Runtime, group int) (windowSnapshot, error) {
	var snapshot windowSnapshot
	root := xproto.Setup(c).DefaultScreen(c).Root
	w, err := r.findOwnWindow(ctx, c, group)
	if err != nil {
		return snapshot, err
	}
	raiseAboveAppletPeers(c, w, group)
	g, err := xproto.GetGeometry(c, xproto.Drawable(w)).Reply()
	if err != nil {
		return snapshot, err
	}
	if w == root || g.Root != root {
		return snapshot, errors.New("refusing a root window or another screen")
	}
	attrs, err := xproto.GetWindowAttributes(c, w).Reply()
	if err != nil {
		return snapshot, err
	}
	snapshot = windowSnapshot{id: w, geometry: g, visual: attrs.Visual}
	if attrs.MapState != xproto.MapStateViewable {
		return snapshot, errHidden
	}
	return snapshot, checkWindowVisible(ctx, c, w, g)
}

func (r *Runtime) inspectTool() toolkit.Tool {
	return toolkit.Tool{
		Name:        "applet.inspect",
		Description: "Inspect the active applet's X11 window and debug readiness without reading pixels. Window visibility cannot confirm page load. Only light depth is supported.",
		Schema:      `{"type":"object","properties":{"depth":{"type":"string","enum":["light"],"default":"light"},"session_id":{"type":"string"}},"additionalProperties":false}`,
		Call:        r.inspect,
	}
}

func (r *Runtime) inspect(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Depth   string `json:"depth"`
		Session string `json:"session_id"`
	}
	args.Depth = "light"
	if err := decodeQuery(raw, &args); err != nil {
		return nil, err
	}
	if args.Depth != "light" {
		return nil, errors.New("X11 inspection supports only depth=light")
	}
	r.op.Lock()
	defer r.op.Unlock()
	return r.inspectLocked(ctx, args.Session)
}

func (r *Runtime) inspectLocked(ctx context.Context, sessionID string) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := r.Status(ctx)
	if !s.Started || s.AppID == "" {
		return nil, errors.New("no active applet")
	}
	if sessionID != "" && sessionID != s.AppID {
		return nil, errors.New("session_id does not match the active applet")
	}
	result := map[string]any{"session_id": s.AppID, "started": true, "debug_ready": s.Ready, "page_loaded": nil, "depth": "light"}
	display := r.cfg.Host.Display
	if display == "" {
		display = os.Getenv("DISPLAY")
	}
	if display == "" {
		result["window_state"] = "no_display"
		return result, nil
	}
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	window, err := windowSnapshotOf(ctx, c, r, s.PID)
	switch err {
	case nil:
		result["window_state"] = "visible"
	case errNoWindow:
		result["window_state"] = "missing"
		return result, nil
	case errHidden:
		result["window_state"] = "hidden"
	case errObscured:
		result["window_state"] = "obscured"
	case errClipped:
		result["window_state"] = "clipped"
	default:
		return nil, err
	}
	result["width"], result["height"] = int(window.geometry.Width), int(window.geometry.Height)
	return result, nil
}
