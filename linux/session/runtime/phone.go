//go:build unix

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
	"wmpf-lab/session/mcpserver"
)

// Phone dialog geometry on the Linux WMPF window: the native wx.getPhoneNumber
// modal is drawn by Chromium Views, so CDP cannot see or click it, but the two
// buttons are part of the same X11 window and answer real pointer input. The
// dialog is centred; measured on the 410x776 applet window its green "允许"
// button centre is 62 px left and 116 px below the window centre and the grey
// "取消" button centre is 62 px right of it.
const (
	phoneButtonDx = 62
	phoneButtonDy = 116
)

// ConfirmPhoneDialog answers a visible wx.getPhoneNumber dialog with a real
// X11 click. The reference's native hook can intercept the dialog before it
// renders (auto=true); the Linux runtime has no such hook, so only the manual
// allow/deny actions are implemented.
func (r *Runtime) ConfirmPhoneDialog(ctx context.Context, req mcpserver.PhoneDialogRequest) (map[string]any, error) {
	action := strings.ToLower(strings.TrimSpace(req.Action))
	result := map[string]any{
		"ok":                true,
		"session_id":        req.SessionID,
		"auto":              false,
		"auto_changed":      false,
		"manual_dispatched": false,
		"confirmed":         false,
		"result":            "",
	}
	if req.Auto != nil {
		if *req.Auto {
			result["ok"] = false
			result["error"] = "Linux 运行时没有原生 hook，auto=true 暂不支持；请使用 action=allow/deny 对当前弹窗操作"
			return result, nil
		}
		result["auto_changed"] = true
	}
	if action == "" && req.Auto == nil {
		action = "allow"
	}
	if action == "" {
		return result, nil
	}
	if action != "allow" && action != "deny" {
		result["ok"] = false
		result["error"] = `action must be "allow" or "deny"`
		return result, nil
	}
	if os.Getenv("WMPF_ALLOW_OS_INPUT") != "1" {
		return nil, errors.New("confirm_phone_dialog moves the X11 pointer and requires WMPF_ALLOW_OS_INPUT=1")
	}
	status := r.Status(ctx)
	if !status.Started || status.AppID == "" {
		return nil, errors.New("no applet is ready; call launch first")
	}
	if req.SessionID != "" && req.SessionID != status.AppID {
		return nil, errors.New("session_id does not match the active applet")
	}
	result["session_id"] = status.AppID
	display := r.cfg.Host.Display
	if display == "" {
		display = os.Getenv("DISPLAY")
	}
	if display == "" {
		return nil, errors.New("phone dialog input requires an X11 display")
	}
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err := xtest.Init(c); err != nil {
		return nil, fmt.Errorf("XTEST unavailable: %w", err)
	}
	window, err := windowSnapshotOf(ctx, c, r, status.PID)
	if err != nil {
		return nil, err
	}
	g := window.geometry
	x, y := int(g.Width)/2-phoneButtonDx, int(g.Height)/2+phoneButtonDy
	if action == "deny" {
		x = int(g.Width)/2 + phoneButtonDx
	}
	if x < 0 || y < 0 || x >= int(g.Width) || y >= int(g.Height) {
		return nil, errors.New("phone dialog buttons are outside the applet window")
	}
	q, err := xproto.QueryPointer(c, g.Root).Reply()
	if err != nil {
		return nil, err
	}
	if !q.SameScreen || q.Mask&^uint16(xproto.ModMaskLock|xproto.ModMask2) != 0 {
		return nil, errors.New("pointer on another screen or a button or modifier is held")
	}
	if err := xproto.WarpPointerChecked(c, 0, window.id, 0, 0, 0, 0, int16(x), int16(y)).Check(); err != nil {
		return nil, err
	}
	if err := xproto.GrabServerChecked(c).Check(); err != nil {
		return nil, err
	}
	if err := checkPointer(c, window, x, y, false); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := xtest.FakeInputChecked(c, xproto.ButtonPress, 1, 0, 0, 0, 0, 0).Check(); err != nil {
		return nil, err
	}
	releaseErr := xtest.FakeInputChecked(c, xproto.ButtonRelease, 1, 0, 0, 0, 0, 0).Check()
	ungrabErr := xproto.UngrabServerChecked(c).Check()
	if releaseErr != nil {
		return nil, fmt.Errorf("releasing mouse button: %w", releaseErr)
	}
	if ungrabErr != nil {
		return nil, fmt.Errorf("releasing server grab: %w", ungrabErr)
	}
	result["manual_dispatched"] = true
	result["confirmed"] = true
	result["result"] = action
	return result, nil
}
