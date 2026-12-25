//go:build unix

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// PlaceWindow moves this applet's X11 window to a side-by-side position so
// concurrent applets on one Xvfb display do not obscure each other's
// screenshots. Failures are ignored: placement is cosmetic.
func (r *Runtime) PlaceWindow(slot int) {
	if slot < 0 {
		return
	}
	display := r.displayName()
	if display == "" {
		return
	}
	s := r.Status(context.Background())
	if !s.Started || s.PID <= 0 {
		return
	}
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return
	}
	defer c.Close()
	w, err := r.findOwnWindow(context.Background(), c, s.PID)
	if err != nil {
		return
	}
	x := uint32(slot*360 + 8)
	y := uint32(8)
	xproto.ConfigureWindow(c, w, xproto.ConfigWindowX|xproto.ConfigWindowY, []uint32{x, y})
	c.Sync()
}

// SetWindowVisibility operates on this runtime's applet window, never on a
// caller-supplied PID or window handle.
func (r *Runtime) SetWindowVisibility(ctx context.Context, sessionID string, hide bool) (string, error) {
	r.op.Lock()
	defer r.op.Unlock()
	return r.setVisibility(ctx, sessionID, hide)
}

func (r *Runtime) displayName() string {
	if display := r.cfg.Host.Display; display != "" {
		return display
	}
	return os.Getenv("DISPLAY")
}

func (r *Runtime) setVisibility(ctx context.Context, sessionID string, hide bool) (string, error) {
	s := r.Status(ctx)
	if !s.Started || s.AppID == "" {
		return "", errors.New("no active applet window")
	}
	if sessionID != "" && sessionID != s.AppID {
		return "", errors.New("session_id does not match the active applet")
	}
	display := r.displayName()
	if display == "" {
		return "", errors.New("window visibility requires an X11 display")
	}
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return "", fmt.Errorf("opening X11 display: %w", err)
	}
	defer c.Close()
	if err := r.setWindow(ctx, c, s.PID, hide); err != nil {
		return "", err
	}
	if r.trace.id == s.AppID {
		if hide {
			r.trace.record("window", "hidden")
		} else {
			r.trace.record("window", "visible")
		}
	}
	return s.AppID, nil
}

// hideOwnWindow hides the applet window mapped to this runtime even while a
// two-hop session still has its bridge applet as the active session applet.
func (r *Runtime) hideOwnWindow(ctx context.Context) error {
	current := r.session()
	if current == nil {
		return errors.New("the host is not running")
	}
	s := current.Status()
	if !s.Started || s.PID <= 0 {
		return errors.New("no active applet window")
	}
	display := r.displayName()
	if display == "" {
		return errors.New("window visibility requires an X11 display")
	}
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return fmt.Errorf("opening X11 display: %w", err)
	}
	defer c.Close()
	return r.setWindow(ctx, c, s.PID, true)
}

func atom(c *xgb.Conn, name string) (xproto.Atom, error) {
	a, err := xproto.InternAtom(c, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0, err
	}
	return a.Atom, nil
}

func property(c *xgb.Conn, w xproto.Window, key, kind xproto.Atom, limit uint32) ([]byte, error) {
	p, err := xproto.GetProperty(c, false, w, key, kind, 0, limit).Reply()
	if err != nil {
		return nil, err
	}
	if p.Type == 0 {
		return nil, nil
	}
	if p.Type != kind || p.Format != 32 || p.BytesAfter != 0 {
		return nil, errors.New("invalid or oversized X11 property")
	}
	return p.Value, nil
}

// A reparenting WM puts client windows below decoration frames. Xvfb without
// a WM instead exposes the clients as direct children of the root.
func clients(c *xgb.Conn, root xproto.Window) ([]xproto.Window, bool, error) {
	list, err := atom(c, "_NET_CLIENT_LIST")
	if err != nil {
		return nil, false, err
	}
	raw, err := property(c, root, list, xproto.AtomWindow, 65536)
	if err != nil {
		return nil, false, err
	}
	if raw == nil {
		tree, err := xproto.QueryTree(c, root).Reply()
		if err != nil {
			return nil, false, err
		}
		return tree.Children, false, nil
	}
	windows := make([]xproto.Window, len(raw)/4)
	for i := range windows {
		windows[i] = xproto.Window(xgb.Get32(raw[4*i:]))
	}
	return windows, true, nil
}

var errNoWindow = errors.New("no X11 main window belongs to the active host process group")

// raiseAboveAppletPeers raises w above any window of the same host process
// group (another applet's window), so concurrent applets never obscure each
// other's capture or input. Windows from other applications keep their
// stacking order and still count as obscuring.
func raiseAboveAppletPeers(c *xgb.Conn, w xproto.Window, group int) {
	pidKey, err := atom(c, "_NET_WM_PID")
	if err != nil {
		return
	}
	root := xproto.Setup(c).DefaultScreen(c).Root
	cur := w
	for cur != root {
		info, err := xproto.QueryTree(c, cur).Reply()
		if err != nil {
			return
		}
		parent := info.Parent
		if parent == 0 {
			return
		}
		ptree, err := xproto.QueryTree(c, parent).Reply()
		if err != nil {
			return
		}
		i := slices.Index(ptree.Children, cur)
		if i < 0 {
			return
		}
		for _, sibling := range ptree.Children[i+1:] {
			raw, perr := property(c, sibling, pidKey, xproto.AtomCardinal, 1)
			if perr != nil || len(raw) != 4 {
				continue
			}
			owner := int(xgb.Get32(raw))
			if owner <= 0 {
				continue
			}
			pgid, gerr := syscall.Getpgid(owner)
			if gerr == nil && pgid == group {
				xproto.ConfigureWindow(c, w, xproto.ConfigWindowStackMode, []uint32{uint32(xproto.StackModeAbove)})
				c.Sync()
				return
			}
		}
		cur = parent
	}
}

// appletWindows returns the normal top-level applet windows owned by the
// process group (one host process may own several applet windows).
func appletWindows(c *xgb.Conn, windows []xproto.Window, group int) ([]xproto.Window, error) {
	pid, err := atom(c, "_NET_WM_PID")
	if err != nil {
		return nil, err
	}
	kind, err := atom(c, "_NET_WM_WINDOW_TYPE")
	if err != nil {
		return nil, err
	}
	normal, err := atom(c, "_NET_WM_WINDOW_TYPE_NORMAL")
	if err != nil {
		return nil, err
	}
	out := make([]xproto.Window, 0, 4)
	for _, w := range windows {
		raw, err := property(c, w, pid, xproto.AtomCardinal, 1)
		if err != nil || len(raw) != 4 {
			continue
		}
		owner := int(xgb.Get32(raw))
		if owner <= 0 {
			continue
		}
		pgid, err := syscall.Getpgid(owner)
		if err != nil || pgid != group {
			continue
		}
		attrs, err := xproto.GetWindowAttributes(c, w).Reply()
		if err != nil || attrs.OverrideRedirect || attrs.Class != xproto.WindowClassInputOutput {
			continue
		}
		transient, err := property(c, w, xproto.AtomWmTransientFor, xproto.AtomWindow, 1)
		if err != nil || transient != nil {
			continue
		}
		types, err := property(c, w, kind, xproto.AtomAtom, 32)
		if err != nil || (len(types) > 0 && xproto.Atom(xgb.Get32(types)) != normal) {
			continue
		}
		out = append(out, w)
	}
	return out, nil
}

// appWindow keeps the single-window contract used by tests and single-applet
// helpers: exactly one matching window or an error.
func appWindow(c *xgb.Conn, windows []xproto.Window, group int) (xproto.Window, error) {
	cands, err := appletWindows(c, windows, group)
	if err != nil {
		return 0, err
	}
	if len(cands) == 0 {
		return 0, errNoWindow
	}
	if len(cands) > 1 {
		return 0, errors.New("multiple applet windows match this host; no window changed")
	}
	return cands[0], nil
}

const appWindowClass = "com.tencent.wechatappex\x00WeChatAppEx\x00"

func windowText(c *xgb.Conn, w xproto.Window, key, kind xproto.Atom) string {
	p, err := xproto.GetProperty(c, false, w, key, kind, 0, 64).Reply()
	if err != nil || p.Type != kind || p.Format != 8 || p.BytesAfter != 0 {
		return ""
	}
	return string(p.Value)
}

func windowTitle(c *xgb.Conn, w xproto.Window) string {
	if windowText(c, w, xproto.AtomWmClass, xproto.AtomString) != appWindowClass {
		return ""
	}
	key, err := atom(c, "_NET_WM_NAME")
	if err != nil {
		return ""
	}
	kind, err := atom(c, "UTF8_STRING")
	if err != nil {
		return ""
	}
	name := strings.TrimSpace(windowText(c, w, key, kind))
	if !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 || name == "WeChatAppEx" {
		return ""
	}
	return name
}

// A missing or ambiguous title must never prevent a successful launch.
func appWindowName(display string, group int) string {
	if display == "" {
		display = os.Getenv("DISPLAY")
	}
	if display == "" {
		return ""
	}
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return ""
	}
	defer c.Close()
	windows, _, err := clients(c, xproto.Setup(c).DefaultScreen(c).Root)
	if err != nil {
		return ""
	}
	w, err := appWindow(c, windows, group)
	if err != nil {
		return ""
	}
	return windowTitle(c, w)
}

func (r *Runtime) beginWindowClaim() {
	display := r.displayName()
	before := map[xproto.Window]bool{}
	if display != "" {
		if c, err := xgb.NewConnDisplay(display); err == nil {
			if windows, _, err := clients(c, xproto.Setup(c).DefaultScreen(c).Root); err == nil {
				for _, w := range windows {
					before[w] = true
				}
			}
			c.Close()
		}
	}
	r.winMu.Lock()
	r.winID = 0
	r.winBefore = before
	r.winMu.Unlock()
}

func (r *Runtime) forgetWindow() {
	r.winMu.Lock()
	r.winID = 0
	r.winBefore = nil
	r.winMu.Unlock()
}

// findOwnWindow resolves the X11 window of this applet. Launches are
// serialized, so the window that appeared after beginWindowClaim belongs to
// this runtime; an already claimed id is preferred while it still exists.
func (r *Runtime) findOwnWindow(ctx context.Context, c *xgb.Conn, group int) (xproto.Window, error) {
	if group <= 0 {
		return 0, errNoWindow
	}
	root := xproto.Setup(c).DefaultScreen(c).Root
	windows, _, err := clients(c, root)
	if err != nil {
		return 0, err
	}
	r.winMu.Lock()
	known, before := r.winID, r.winBefore
	r.winMu.Unlock()
	if known != 0 {
		for _, w := range windows {
			if w == known {
				attrs, aerr := xproto.GetWindowAttributes(c, w).Reply()
				if aerr == nil && attrs.Class == xproto.WindowClassInputOutput {
					return known, nil
				}
			}
		}
		r.winMu.Lock()
		if r.winID == known {
			r.winID = 0
		}
		r.winMu.Unlock()
	}
	cands, err := appletWindows(c, windows, group)
	if err != nil {
		return 0, err
	}
	if len(cands) == 0 {
		return 0, errNoWindow
	}
	fresh := make([]xproto.Window, 0, len(cands))
	for _, w := range cands {
		if !before[w] {
			fresh = append(fresh, w)
		}
	}
	var pick xproto.Window
	switch {
	case len(fresh) == 1:
		pick = fresh[0]
	case len(fresh) > 1:
		return 0, errors.New("multiple applet windows match this host; no window changed")
	case len(cands) == 1:
		pick = cands[0]
	default:
		return 0, errors.New("multiple applet windows match this host; no window changed")
	}
	r.winMu.Lock()
	r.winID = pick
	r.winMu.Unlock()
	return pick, nil
}

// claimWindow waits briefly after launch for this applet's window to appear.
func (r *Runtime) claimWindow(ctx context.Context, group int) xproto.Window {
	display := r.displayName()
	if display == "" || group <= 0 {
		return 0
	}
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return 0
	}
	defer c.Close()
	deadline := time.Now().Add(4 * time.Second)
	for {
		if w, err := r.findOwnWindow(ctx, c, group); err == nil {
			return w
		}
		if time.Now().After(deadline) {
			return 0
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(60 * time.Millisecond):
		}
	}
}

func (r *Runtime) ownWindowName() string {
	display := r.displayName()
	if display == "" {
		return ""
	}
	r.winMu.Lock()
	known := r.winID
	r.winMu.Unlock()
	if known == 0 {
		return ""
	}
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return ""
	}
	defer c.Close()
	return windowTitle(c, known)
}

func (r *Runtime) setWindow(ctx context.Context, c *xgb.Conn, group int, hide bool) error {
	root := xproto.Setup(c).DefaultScreen(c).Root
	var w xproto.Window
	var managed bool
	wait, cancelWait := context.WithTimeout(ctx, 2*time.Second)
	defer cancelWait()
	for {
		windows, hasManager, err := clients(c, root)
		if err != nil {
			return err
		}
		w, err = r.findOwnWindow(ctx, c, group)
		if err == nil {
			managed = hasManager
			break
		}
		if !errors.Is(err, errNoWindow) {
			return err
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("%w: %w", errNoWindow, wait.Err())
		case <-time.After(40 * time.Millisecond):
		}
		_ = windows
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	attrs, err := xproto.GetWindowAttributes(c, w).Reply()
	if err != nil {
		return err
	}
	if (attrs.MapState == xproto.MapStateViewable) == !hide {
		return nil
	}
	switch {
	case !hide:
		err = xproto.MapWindowChecked(c, w).Check()
	case !managed:
		err = xproto.UnmapWindowChecked(c, w).Check()
	default:
		change, err := atom(c, "WM_CHANGE_STATE")
		if err != nil {
			return err
		}
		const iconicState = 3
		event := xproto.ClientMessageEvent{Format: 32, Window: w, Type: change, Data: xproto.ClientMessageDataUnionData32New([]uint32{iconicState, 0, 0, 0, 0})}
		mask := uint32(xproto.EventMaskSubstructureNotify | xproto.EventMaskSubstructureRedirect)
		if err := xproto.SendEventChecked(c, false, root, mask, string(event.Bytes())).Check(); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		attrs, err := xproto.GetWindowAttributes(c, w).Reply()
		if err != nil {
			return err
		}
		if (attrs.MapState == xproto.MapStateViewable) == !hide {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("X11 did not confirm visibility: %w", ctx.Err())
		case <-time.After(40 * time.Millisecond):
		}
	}
}

// setWindow keeps the single-window helper used by tests.
func setWindow(ctx context.Context, c *xgb.Conn, group int, hide bool) error {
	root := xproto.Setup(c).DefaultScreen(c).Root
	var w xproto.Window
	var managed bool
	wait, cancelWait := context.WithTimeout(ctx, 2*time.Second)
	defer cancelWait()
	for {
		windows, hasManager, err := clients(c, root)
		if err != nil {
			return err
		}
		w, err = appWindow(c, windows, group)
		if err == nil {
			managed = hasManager
			break
		}
		if !errors.Is(err, errNoWindow) {
			return err
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("%w: %w", errNoWindow, wait.Err())
		case <-time.After(40 * time.Millisecond):
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	attrs, err := xproto.GetWindowAttributes(c, w).Reply()
	if err != nil {
		return err
	}
	if (attrs.MapState == xproto.MapStateViewable) == !hide {
		return nil
	}
	switch {
	case !hide:
		err = xproto.MapWindowChecked(c, w).Check()
	case !managed:
		err = xproto.UnmapWindowChecked(c, w).Check()
	default:
		change, err := atom(c, "WM_CHANGE_STATE")
		if err != nil {
			return err
		}
		const iconicState = 3
		event := xproto.ClientMessageEvent{Format: 32, Window: w, Type: change, Data: xproto.ClientMessageDataUnionData32New([]uint32{iconicState, 0, 0, 0, 0})}
		mask := uint32(xproto.EventMaskSubstructureNotify | xproto.EventMaskSubstructureRedirect)
		if err := xproto.SendEventChecked(c, false, root, mask, string(event.Bytes())).Check(); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		attrs, err := xproto.GetWindowAttributes(c, w).Reply()
		if err != nil {
			return err
		}
		if (attrs.MapState == xproto.MapStateViewable) == !hide {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("X11 did not confirm visibility: %w", ctx.Err())
		case <-time.After(40 * time.Millisecond):
		}
	}
}
