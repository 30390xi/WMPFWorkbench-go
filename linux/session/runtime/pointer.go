//go:build unix

package runtime

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

const pointerFields = `"input_mode":{"type":"string","enum":["os"]},"coord_space":{"type":"string","enum":["window","viewport_ratio"],"default":"window"},
	"x":{"type":"number","minimum":0},"y":{"type":"number","minimum":0},
	"from_x":{"type":"number","minimum":0},"from_y":{"type":"number","minimum":0},
	"to_x":{"type":"number","minimum":0},"to_y":{"type":"number","minimum":0},
	"direction":{"type":"string","enum":["down","up","left","right"],"default":"down"},
	"duration_ms":{"type":"integer","minimum":1,"maximum":2000,"default":260},`

type pointerArgs struct {
	Mode      string   `json:"input_mode"`
	Space     string   `json:"coord_space"`
	X         *float64 `json:"x"`
	Y         *float64 `json:"y"`
	FromX     *float64 `json:"from_x"`
	FromY     *float64 `json:"from_y"`
	ToX       *float64 `json:"to_x"`
	ToY       *float64 `json:"to_y"`
	Duration  *int     `json:"duration_ms"`
	Direction *string  `json:"direction"`
}

func (p pointerArgs) validatePointer(action string) error {
	if action == "wait" {
		if p != (pointerArgs{}) {
			return errors.New("wait does not accept pointer options")
		}
		return nil
	}
	if action != "tap_xy" && action != "swipe" && action != "scroll" {
		return errors.New("native applet.act supports wait, tap_xy, swipe and scroll")
	}
	if p.Mode != "os" || os.Getenv("WMPF_ALLOW_OS_INPUT") != "1" {
		return errors.New("moving the X11 pointer requires input_mode=os and WMPF_ALLOW_OS_INPUT=1")
	}
	if p.Space != "" && p.Space != "window" && p.Space != "viewport_ratio" {
		return errors.New("coord_space must be window or viewport_ratio")
	}
	if p.Direction != nil && (action != "scroll" || p.wheelButton() == 0) {
		return errors.New("direction must be down, up, left or right for scroll only")
	}
	if action != "swipe" {
		if (p.X == nil) != (p.Y == nil) || (p.X == nil && action == "tap_xy") {
			return errors.New("provide both x and y for a window point")
		}
		if p.FromX != nil || p.FromY != nil || p.ToX != nil || p.ToY != nil || p.Duration != nil {
			return errors.New("only swipe accepts endpoints and duration_ms")
		}
	} else {
		if p.X != nil || p.Y != nil || p.FromX == nil || p.FromY == nil || p.ToX == nil || p.ToY == nil {
			return errors.New("swipe requires from_x, from_y, to_x and to_y")
		}
		if *p.FromX == *p.ToX && *p.FromY == *p.ToY {
			return errors.New("swipe endpoints must differ")
		}
		if p.Duration != nil && (*p.Duration < 1 || *p.Duration > 2000) {
			return errors.New("duration_ms must be between 1 and 2000")
		}
	}
	for _, v := range [...]*float64{p.X, p.Y, p.FromX, p.FromY, p.ToX, p.ToY} {
		if v == nil {
			continue
		}
		if p.Space == "viewport_ratio" {
			if *v < 0 || *v > 1 {
				return errors.New("viewport_ratio coordinates must be between 0 and 1")
			}
		} else if *v < 0 || *v > math.MaxInt16 || math.Trunc(*v) != *v {
			return errors.New("window coordinates must be whole X11 pixels")
		}
	}
	return nil
}

// X11 encodes one wheel detent as a button press and release. The receiving
// application determines the pixel distance.
func (p pointerArgs) wheelButton() byte {
	if p.Direction == nil {
		return 5
	}
	switch *p.Direction {
	case "up":
		return 4
	case "down":
		return 5
	case "left":
		return 6
	case "right":
		return 7
	}
	return 0
}

// A window can be visible but receive no input at the requested point, for
// example under an InputOnly overlay. Follow the actual pointer from the root.
func checkPointer(c *xgb.Conn, window windowSnapshot, x, y int, held bool) error {
	want := uint16(0)
	if held {
		want = xproto.ButtonMask1
	}
	w := window.geometry.Root
	for w != 0 {
		q, err := xproto.QueryPointer(c, w).Reply()
		if err != nil {
			return err
		}
		if !q.SameScreen || q.Mask&^uint16(xproto.ModMaskLock|xproto.ModMask2) != want {
			return errors.New("pointer screen, modifiers or button state changed")
		}
		if w == window.id {
			if int(q.WinX) != x || int(q.WinY) != y {
				return errors.New("pointer moved outside the requested position")
			}
			return nil
		}
		w = q.Child
	}
	return errors.New("pointer is not over the applet")
}

func (r *Runtime) pointerLocked(ctx context.Context, id string, a nativeAction) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	s := r.Status(ctx)
	if !s.Started || s.AppID != id {
		return errors.New("no matching active applet")
	}
	display := r.cfg.Host.Display
	if display == "" {
		display = os.Getenv("DISPLAY")
	}
	if display == "" {
		return errors.New("pointer input requires an X11 display")
	}
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := xtest.Init(c); err != nil {
		return fmt.Errorf("XTEST unavailable: %w", err)
	}
	window, err := windowSnapshotOf(ctx, c, r, s.PID)
	if err != nil {
		return err
	}
	g := window.geometry
	// Resolve each step after earlier actions have had a chance to resize the window.
	point := func(x, y float64) (int, int) {
		if a.Space == "viewport_ratio" {
			return int(math.Round(x * float64(g.Width-1))), int(math.Round(y * float64(g.Height-1)))
		}
		return int(x), int(y)
	}
	inside := func(x, y int) bool {
		return x < int(g.Width) && y < int(g.Height) && x <= math.MaxInt16 && y <= math.MaxInt16
	}
	var x, y, endX, endY, duration int
	if a.Action == "swipe" {
		x, y = point(*a.FromX, *a.FromY)
		endX, endY = point(*a.ToX, *a.ToY)
		if x == endX && y == endY {
			return errors.New("swipe endpoints resolve to the same pixel")
		}
		duration = 260
		if a.Duration != nil {
			duration = *a.Duration
		}
		if !inside(endX, endY) {
			return errors.New("swipe endpoint outside the applet window")
		}
	} else if a.X != nil {
		x, y = point(*a.X, *a.Y)
	} else {
		x, y = int(g.Width)/2, int(g.Height)/2
	}
	if !inside(x, y) {
		return errors.New("point outside the applet window")
	}
	q, err := xproto.QueryPointer(c, g.Root).Reply()
	if err != nil {
		return err
	}
	if !q.SameScreen || q.Mask&^uint16(xproto.ModMaskLock|xproto.ModMask2) != 0 {
		return errors.New("pointer on another screen or a button or modifier is held")
	}
	move := func(px, py int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return xproto.WarpPointerChecked(c, 0, window.id, 0, 0, 0, 0, int16(px), int16(py)).Check()
	}
	if err := move(x, y); err != nil {
		return err
	}
	// Keep other clients from restacking windows between the hit test and
	// the press. Never hold the server grab while sleeping or dragging.
	if err := xproto.GrabServerChecked(c).Check(); err != nil {
		return err
	}
	if err := checkPointer(c, window, x, y, false); err != nil {
		return err // closing c releases the grab
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	button := byte(1)
	if a.Action == "scroll" {
		button = a.wheelButton()
	}
	if err := xtest.FakeInputChecked(c, xproto.ButtonPress, button, 0, 0, 0, 0, 0).Check(); err != nil {
		return err
	}
	// Release on cancellation and on every failure after a successful press.
	defer func() {
		if release := xtest.FakeInputChecked(c, xproto.ButtonRelease, button, 0, 0, 0, 0, 0).Check(); release != nil {
			err = errors.Join(err, fmt.Errorf("releasing mouse button: %w", release))
		}
	}()
	if err := xproto.UngrabServerChecked(c).Check(); err != nil {
		return err
	}
	if duration == 0 {
		return nil
	}
	start := time.Now()
	steps := (duration + 15) / 16
	lastX, lastY := x, y
	for i := 1; i <= steps; i++ {
		due := start.Add(time.Duration(duration*i) * time.Millisecond / time.Duration(steps))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(due)):
		}
		px, py := x+(endX-x)*i/steps, y+(endY-y)*i/steps
		if err := checkPointer(c, window, lastX, lastY, true); err != nil {
			return err
		}
		if err := move(px, py); err != nil {
			return err
		}
		lastX, lastY = px, py
	}
	return checkPointer(c, window, lastX, lastY, true)
}
