//go:build unix

package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"wmpf-lab/session/toolkit"
)

// ScreenshotTool captures the visible client area of the running applet.
func (r *Runtime) ScreenshotTool() toolkit.Tool {
	return toolkit.Tool{
		Name:        "applet.screenshot",
		Description: "Capture the active applet's unobscured X11 window. Returns output width and height, original_width and original_height, scale, luma_std and non_blank. Images are private files in the host work directory unless returned inline.",
		Schema: `{"type":"object","additionalProperties":false,"properties":{
			"session_id":{"type":"string","description":"Empty or the active applet ID"},
			"mode":{"type":"string","enum":["window"],"default":"window"},
			"format":{"type":"string","enum":["jpeg","png"],"default":"jpeg"},
			"quality":{"type":"integer","minimum":30,"maximum":95,"default":80,"description":"JPEG quality"},
			"max_width":{"type":"integer","minimum":1,"maximum":8192,"default":960},
			"return_base64":{"type":"boolean","default":false,"description":"Inline images up to 35 KiB, otherwise return path"},
			"grid":{"type":"boolean","default":false,"description":"Overlay a 100-pixel grid labeled in original window coordinates"},
			"annotate":{"type":"boolean","enum":[false],"default":false}
		}}`,
		Call: r.screenshot,
	}
}

type screenshotOptions struct {
	sessionID, mode, format string
	quality, maxWidth       int
	inline, grid, annotate  bool
}

func defaultScreenshot() screenshotOptions {
	return screenshotOptions{mode: "window", format: "jpeg", quality: 80, maxWidth: 960}
}

func (r *Runtime) screenshot(ctx context.Context, raw json.RawMessage) (any, error) {
	opts := defaultScreenshot()
	var args map[string]json.RawMessage
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, fmt.Errorf("screenshot arguments: %w", err)
		}
	}
	fields := map[string]any{
		"session_id": &opts.sessionID, "mode": &opts.mode, "format": &opts.format,
		"quality": &opts.quality, "max_width": &opts.maxWidth, "return_base64": &opts.inline,
		"grid": &opts.grid, "annotate": &opts.annotate,
	}
	for name, value := range args {
		field, ok := fields[name]
		if !ok {
			return nil, fmt.Errorf("unsupported screenshot option %q", name)
		}
		if string(value) == "null" || json.Unmarshal(value, field) != nil {
			return nil, fmt.Errorf("invalid screenshot option %q", name)
		}
	}
	switch {
	case opts.mode != "window":
		return nil, errors.New("only mode=window is supported")
	case opts.annotate:
		return nil, errors.New("annotate is unsupported on X11")
	case opts.format != "jpeg" && opts.format != "png":
		return nil, errors.New("format must be jpeg or png")
	case opts.quality < 30 || opts.quality > 95:
		return nil, errors.New("quality must be between 30 and 95")
	case opts.maxWidth < 1 || opts.maxWidth > 8192:
		return nil, errors.New("max_width must be between 1 and 8192")
	}

	// Keep launch, visibility changes and concurrent full-size captures serialized.
	r.op.Lock()
	defer r.op.Unlock()
	return r.screenshotLocked(ctx, opts)
}

func (r *Runtime) screenshotLocked(ctx context.Context, opts screenshotOptions) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.session() == nil {
		return nil, errors.New("the host is not running")
	}
	s := r.Status(ctx)
	if !s.Started || s.AppID == "" {
		return nil, errors.New("no active applet window")
	}
	if opts.sessionID != "" && opts.sessionID != s.AppID {
		return nil, errors.New("session_id does not match the active applet")
	}
	display := r.cfg.Host.Display
	if display == "" {
		display = os.Getenv("DISPLAY")
	}
	if display == "" {
		return nil, errors.New("screenshot requires an X11 display")
	}
	frame, err := captureApplet(ctx, display, r, s.PID)
	if err != nil {
		return nil, fmt.Errorf("capturing applet window: %w", err)
	}
	img, std := frame.resize(opts.maxWidth)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := map[string]any{
		"session_id": s.AppID, "mode": opts.mode, "format": opts.format,
		"width": img.Rect.Dx(), "height": img.Rect.Dy(),
		"original_width": frame.width, "original_height": frame.height,
		"scale":    float64(img.Rect.Dx()) / float64(frame.width),
		"luma_std": math.Round(std*100) / 100, "non_blank": std > 2,
	}
	if opts.grid {
		drawWindowGrid(img, frame.width, frame.height)
		result["grid"] = true
	}
	if err := opts.encode(ctx, r.cfg.Host.WorkDir, img, result); err != nil {
		return nil, fmt.Errorf("encoding screenshot: %w", err)
	}
	if r.trace.id == s.AppID {
		if std > 2 {
			r.trace.record("screenshot", "non_blank")
		} else {
			r.trace.record("screenshot", "blank")
		}
	}
	return result, nil
}

type windowFrame struct {
	width, height    int
	pixels           []byte
	red, green, blue int
}

func captureApplet(ctx context.Context, display string, r *Runtime, group int) (windowFrame, error) {
	var frame windowFrame
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return frame, fmt.Errorf("opening X11 display: %w", err)
	}
	defer c.Close()
	window, err := windowSnapshotOf(ctx, c, r, group)
	g := window.geometry
	// Bound the X reply before requesting it. XGB copies the reply payload.
	if g != nil && (g.Width > 8192 || g.Height > 8192 || uint32(g.Width)*uint32(g.Height) > 8<<20) {
		return frame, errors.New("applet window exceeds the screenshot size limit")
	}
	if err != nil {
		return frame, err
	}
	setup := xproto.Setup(c)
	if err := frame.pixelFormat(setup, setup.DefaultScreen(c), g.Depth, window.visual); err != nil {
		return frame, err
	}
	if err := ctx.Err(); err != nil {
		return frame, err
	}
	shot, err := xproto.GetImage(c, xproto.ImageFormatZPixmap, xproto.Drawable(window.id), 0, 0, g.Width, g.Height, ^uint32(0)).Reply()
	if err != nil {
		return frame, err
	}
	frame.width, frame.height = int(g.Width), int(g.Height)
	if shot.Depth != g.Depth || shot.Visual != window.visual || len(shot.Data) != frame.width*frame.height*4 {
		return frame, errors.New("unexpected X11 image format or length")
	}
	frame.pixels = shot.Data
	return frame, nil
}

// GetImage leaves obscured pixels undefined. Walk the stacking order up through
// WM decoration frames, rejecting clipping or overlap before reading any pixels.
func checkWindowVisible(ctx context.Context, c *xgb.Conn, w xproto.Window, g *xproto.GetGeometryReply) error {
	// A compositing WM can mark an iconic client hidden while keeping it mapped.
	state, err := atom(c, "_NET_WM_STATE")
	if err != nil {
		return err
	}
	states, err := property(c, w, state, xproto.AtomAtom, 64)
	if err != nil {
		return err
	}
	if len(states) != 0 {
		hidden, err := atom(c, "_NET_WM_STATE_HIDDEN")
		if err != nil {
			return err
		}
		for len(states) >= 4 {
			if xproto.Atom(xgb.Get32(states)) == hidden {
				return errHidden
			}
			states = states[4:]
		}
	}
	bounds := image.Rect(0, 0, int(g.Width), int(g.Height))
	tree, err := xproto.QueryTree(c, w).Reply()
	if err != nil {
		return err
	}
	for w != g.Root {
		border := int(g.BorderWidth)
		bounds = bounds.Add(image.Pt(int(g.X)+border, int(g.Y)+border))
		parent := tree.Parent
		tree, err = xproto.QueryTree(c, parent).Reply()
		if err != nil {
			return err
		}
		i := slices.Index(tree.Children, w)
		if i < 0 {
			return errors.New("applet window moved during capture")
		}
		for _, sibling := range tree.Children[i+1:] {
			if err := ctx.Err(); err != nil {
				return err
			}
			a, err := xproto.GetWindowAttributes(c, sibling).Reply()
			if err != nil {
				return err
			}
			if a.MapState != xproto.MapStateViewable || a.Class == xproto.WindowClassInputOnly {
				continue
			}
			other, err := xproto.GetGeometry(c, xproto.Drawable(sibling)).Reply()
			if err != nil {
				return err
			}
			x, y, b := int(other.X), int(other.Y), int(other.BorderWidth)
			if bounds.Overlaps(image.Rect(x, y, x+int(other.Width)+2*b, y+int(other.Height)+2*b)) {
				return errObscured
			}
		}
		w = parent
		g, err = xproto.GetGeometry(c, xproto.Drawable(w)).Reply()
		if err != nil {
			return err
		}
		if !bounds.In(image.Rect(0, 0, int(g.Width), int(g.Height))) {
			return errClipped
		}
	}
	return nil
}

func (f *windowFrame) pixelFormat(setup *xproto.SetupInfo, screen *xproto.ScreenInfo, depth byte, visual xproto.Visualid) error {
	if !slices.ContainsFunc(setup.PixmapFormats, func(p xproto.Format) bool {
		return p.Depth == depth && p.BitsPerPixel == 32
	}) {
		return errors.New("screenshot requires 32 bits per X11 pixel")
	}
	for _, d := range screen.AllowedDepths {
		if d.Depth != depth {
			continue
		}
		for _, v := range d.Visuals {
			if v.VisualId == visual && v.Class == xproto.VisualClassTrueColor && v.RedMask == 0xff0000 && v.GreenMask == 0xff00 && v.BlueMask == 0xff {
				if setup.ImageByteOrder == xproto.ImageOrderLSBFirst {
					f.red, f.green, f.blue = 2, 1, 0
				} else {
					f.red, f.green, f.blue = 1, 2, 3
				}
				return nil
			}
		}
	}
	return errors.New("screenshot requires an X11 TrueColor RGB888 visual")
}

// Average each source box into a pixel, accumulating BT.601 luma statistics
// before downsampling. Output never overtakes unread input, even at scale 1.
func (f windowFrame) resize(maxWidth int) (*image.RGBA, float64) {
	width := min(maxWidth, f.width)
	height := max(1, (f.height*width+f.width/2)/f.width)
	out := &image.RGBA{Pix: f.pixels[:width*height*4], Stride: width * 4, Rect: image.Rect(0, 0, width, height)}
	var sum, squares uint64
	for y := range height {
		y0, y1 := y*f.height/height, (y+1)*f.height/height
		for x := range width {
			x0, x1 := x*f.width/width, (x+1)*f.width/width
			var r, g, b int
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					i := 4 * (sy*f.width + sx)
					rr, gg, bb := int(f.pixels[i+f.red]), int(f.pixels[i+f.green]), int(f.pixels[i+f.blue])
					r, g, b = r+rr, g+gg, b+bb
					luma := uint64((299*rr + 587*gg + 114*bb + 500) / 1000)
					sum += luma
					squares += luma * luma
				}
			}
			n := (x1 - x0) * (y1 - y0)
			i := 4 * (y*width + x)
			out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = byte(r/n), byte(g/n), byte(b/n), 255
		}
	}
	count := float64(f.width * f.height)
	mean := float64(sum) / count
	return out, math.Sqrt(max(0, float64(squares)/count-mean*mean))
}

// Stream to a private file so even an incompressible PNG costs at most 35 KiB
// of encoded data in memory when inline delivery is requested.
func (opts screenshotOptions) encode(ctx context.Context, workDir string, img *image.RGBA, result map[string]any) error {
	dir, err := filepath.Abs(workDir)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, "applet-*."+opts.format)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			file.Close()
			os.Remove(file.Name())
		}
	}()
	if opts.format == "png" {
		err = png.Encode(file, img)
	} else {
		err = jpeg.Encode(file, img, &jpeg.Options{Quality: opts.quality})
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	size, err := file.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	result["bytes"] = size
	if opts.inline && size <= 35*1024 {
		data := make([]byte, size)
		if _, err := file.ReadAt(data, 0); err != nil {
			return err
		}
		result["base64"] = base64.StdEncoding.EncodeToString(data)
		return nil
	}
	if err := file.Close(); err != nil {
		return err
	}
	keep = true
	result["path"] = file.Name()
	return nil
}
