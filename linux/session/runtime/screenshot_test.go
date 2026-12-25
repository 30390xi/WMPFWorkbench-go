//go:build unix

package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"wmpf-lab/session/mcpserver"
)

func TestScreenshotArguments(t *testing.T) {
	tool := New(Config{}).ScreenshotTool()
	for _, args := range []string{
		`{"mode":"cdp"}`, `{"format":"webp"}`, `{"quality":29}`, `{"quality":96}`,
		`{"max_width":0}`, `{"max_width":8193}`, `{"max_width":1.5}`, `{"grid":"true"}`, `{"grid":null}`,
		`{"annotate":true}`, `{"return_base64":"false"}`, `{"session_id":null}`,
		`{"path":"/tmp/out.png"}`, `{"window_id":1}`, `{"pid":1}`,
	} {
		if _, err := tool.Call(t.Context(), json.RawMessage(args)); err == nil || strings.Contains(err.Error(), "host") {
			t.Errorf("expected invalid options before host lookup for %s, got %v", args, err)
		}
	}
	if _, err := tool.Call(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("screenshot without host: %v", err)
	}
}

func TestScreenshotOnXvfb(t *testing.T) {
	path, err := exec.LookPath("Xvfb")
	if err != nil {
		t.Skip("Xvfb is not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	server := exec.CommandContext(ctx, path, "-displayfd", "1", "-screen", "0", "320x240x24", "-nolisten", "tcp", "-noreset")
	out, err := server.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = server.Wait() }()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	display := ":" + strings.TrimSpace(line)
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	screen := xproto.Setup(c).DefaultScreen(c)
	rt := newRuntime(t)
	rt.cfg.Debug = false
	rt.cfg.Host.Display = display
	tool := rt.ScreenshotTool()
	refuse := func(args, reason string) {
		t.Helper()
		if result, err := tool.Call(ctx, json.RawMessage(args)); result != nil || err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected refusal containing %q for %s, got %v", reason, args, err)
		}
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	refuse(`{}`, "no active")
	const id = "wx1234567890abcdef"
	if _, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: id, CfgPath: writeLaunchConfig(t), Timeout: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	refuse(`{"session_id":"wx1234567890abcdef "}`, "session_id")
	refuse(`{}`, "no X11 main window")
	inspect := func(want string) {
		t.Helper()
		result, err := rt.inspect(ctx, json.RawMessage(`{"depth":"light","session_id":"wx1234567890abcdef"}`))
		if err != nil {
			t.Fatal(err)
		}
		state := result.(map[string]any)
		loaded, present := state["page_loaded"]
		if state["window_state"] != want || state["started"] != true || state["debug_ready"] != false || !present || loaded != nil {
			t.Fatalf("expected %s with unknown page status, got %v", want, state)
		}
		if want == "visible" && (state["width"] != 160 || state["height"] != 120) {
			t.Fatalf("unexpected window dimensions: %v", state)
		}
	}
	t.Setenv("DISPLAY", "")
	rt.cfg.Host.Display = ""
	inspect("no_display")
	rt.cfg.Host.Display = display
	inspect("missing")
	for _, args := range []string{`{"session_id":"other"}`, `{"depth":"full"}`, `{"include_storage":true}`} {
		if _, err := rt.inspect(ctx, json.RawMessage(args)); err == nil {
			t.Fatalf("inspection accepted %s", args)
		}
	}
	owner := rt.session().Status().PID
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pid, err := atom(c, "_NET_WM_PID")
	check(err)
	set32 := func(w xproto.Window, key, kind xproto.Atom, value uint32) {
		t.Helper()
		data := make([]byte, 4)
		xgb.Put32(data, value)
		check(xproto.ChangePropertyChecked(c, xproto.PropModeReplace, w, key, kind, 32, 1, data).Check())
	}
	create := func(x int16, width, height uint16, process int) xproto.Window {
		t.Helper()
		w, err := xproto.NewWindowId(c)
		check(err)
		check(xproto.CreateWindowChecked(c, screen.RootDepth, w, screen.Root, x, 12, width, height, 0, xproto.WindowClassInputOutput, screen.RootVisual, xproto.CwBackPixel, []uint32{screen.WhitePixel}).Check())
		set32(w, pid, xproto.AtomCardinal, uint32(process))
		check(xproto.MapWindowChecked(c, w).Check())
		return w
	}
	take := func(args string) (map[string]any, image.Image) {
		t.Helper()
		value, err := tool.Call(ctx, json.RawMessage(args))
		check(err)
		result := value.(map[string]any)
		var data []byte
		if inline, ok := result["base64"].(string); ok {
			if result["path"] != nil {
				t.Fatal("inline screenshot also returned a file")
			}
			data, err = base64.StdEncoding.DecodeString(inline)
			check(err)
		} else {
			name := result["path"].(string)
			info, err := os.Lstat(name)
			check(err)
			if filepath.Dir(name) != rt.cfg.Host.WorkDir || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
				t.Fatalf("unsafe screenshot file %s (%v)", name, info.Mode())
			}
			data, err = os.ReadFile(name)
			check(err)
		}
		img, format, err := image.Decode(bytes.NewReader(data))
		check(err)
		if result["session_id"] != id || result["mode"] != "window" || result["format"] != format || result["bytes"] != int64(len(data)) || result["width"] != img.Bounds().Dx() || result["height"] != img.Bounds().Dy() {
			t.Fatalf("inconsistent screenshot metadata for %s %v", format, img.Bounds())
		}
		return result, img
	}

	w := create(10, 160, 120, owner)
	create(200, 20, 20, os.Getpid())
	for _, hide := range []bool{true, false} {
		result, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: id, Timeout: 3 * time.Second, Reuse: true, HideWindow: &hide})
		check(err)
		attrs, err := xproto.GetWindowAttributes(c, w).Reply()
		check(err)
		if !result.Reused || (attrs.MapState == xproto.MapStateViewable) == hide {
			t.Fatalf("reused launch hide=%v, map state=%d", hide, attrs.MapState)
		}
		if hide {
			inspect("hidden")
		} else {
			inspect("visible")
		}
	}
	blank, img := take(`{}`)
	if blank["format"] != "jpeg" || blank["path"] == nil || blank["non_blank"] != false || blank["luma_std"] != 0.0 || blank["scale"] != 1.0 || img.Bounds() != image.Rect(0, 0, 160, 120) {
		t.Fatalf("unexpected default screenshot: %v", blank)
	}
	for _, size := range []int{160, 80, 73} {
		args, err := json.Marshal(map[string]any{"format": "png", "return_base64": true, "grid": true, "max_width": size})
		check(err)
		meta, marked := take(string(args))
		if meta["grid"] != true || meta["non_blank"] != false || meta["luma_std"] != 0.0 {
			t.Fatalf("overlay changed blank-window statistics at width %d", size)
		}
		// Each marked output pixel must contain source coordinate 100 in its box.
		for _, axis := range []struct{ size, source, fixed int }{{size, 160, 23}, {marked.Bounds().Dy(), 120, 38}} {
			for pos := range axis.size {
				x, y := pos, axis.fixed
				if axis.source == 120 {
					x, y = y, x
				}
				r, g, _, _ := marked.At(x, y).RGBA()
				want := pos*axis.source/axis.size <= 100 && (pos+1)*axis.source/axis.size > 100
				if (r > g) != want {
					t.Fatalf("misplaced grid at %dx%d (%d,%d)", size, marked.Bounds().Dy(), x, y)
				}
			}
		}
	}
	gc, err := xproto.NewGcontextId(c)
	check(err)
	drawable := xproto.Drawable(w)
	check(xproto.CreateGCChecked(c, gc, drawable, xproto.GcForeground, []uint32{0xff0000}).Check())
	check(xproto.PolyFillRectangleChecked(c, drawable, gc, []xproto.Rectangle{{Width: 80, Height: 120}}).Check())
	shot, img := take(`{"session_id":"wx1234567890abcdef","format":"png","max_width":80,"return_base64":true}`)
	if shot["format"] != "png" || shot["base64"] == nil || img.Bounds() != image.Rect(0, 0, 80, 60) || shot["scale"] != 0.5 || shot["original_width"] != 160 || shot["original_height"] != 120 || shot["non_blank"] != true || shot["luma_std"] != 89.5 {
		t.Fatal("wrong scaled PNG dimensions, delivery or luminance")
	}
	if color.RGBAModel.Convert(img.At(0, 0)) != (color.RGBA{R: 255, A: 255}) || color.RGBAModel.Convert(img.At(79, 59)) != (color.RGBA{R: 255, G: 255, B: 255, A: 255}) {
		t.Fatal("PNG did not preserve window colors or bounds")
	}
	tiny, img := take(`{"format":"png","max_width":1,"return_base64":true,"grid":true}`)
	if img.Bounds() != image.Rect(0, 0, 1, 1) || tiny["non_blank"] != true || color.RGBAModel.Convert(img.At(0, 0)) != (color.RGBA{R: 255, G: 127, B: 127, A: 255}) {
		t.Fatal("downsampling lost source contrast or color")
	}
	files, err := filepath.Glob(filepath.Join(rt.cfg.Host.WorkDir, "applet-*"))
	check(err)
	if len(files) != 1 || files[0] != blank["path"] {
		t.Fatal("inline screenshots left files on disk")
	}
	project := t.TempDir()
	view := rt.snapshotTool(project)
	config := filepath.Join(project, "project.config.json")
	check(os.WriteFile(config, []byte(`{"appid":"wx0000000000000001"}`), 0600))
	check(os.WriteFile(filepath.Join(project, "app.json"), []byte(`{"pages":["home"]}`), 0600))
	snapshot := func(args string) map[string]any {
		t.Helper()
		value, err := view.Call(ctx, json.RawMessage(args))
		check(err)
		return value.(map[string]any)
	}
	if out := snapshot(`{}`); out["page_map_state"] != "appid_mismatch" || out["page_map"] != nil || out["screenshot"] != nil {
		t.Fatalf("unexpected unrelated project or image: %v", out)
	}
	check(os.WriteFile(config, []byte(`{"appid":"`+id+`"}`), 0600))
	for _, args := range []string{`{"session_id":"other","include_ui":true}`, `{"grid":true}`, `{"project":"/tmp"}`} {
		if _, err := view.Call(ctx, json.RawMessage(args)); err == nil {
			t.Fatalf("accepted snapshot %s", args)
		}
	}
	outFiles, err := filepath.Glob(filepath.Join(rt.cfg.Host.WorkDir, "applet-*"))
	check(err)
	if len(outFiles) != len(files) {
		t.Fatal("snapshot wrote an unrequested screenshot")
	}
	shown := snapshot(`{"include_ui":true,"grid":true}`)
	if shown["page_map"].(map[string]any)["entry"] != "home" || shown["screenshot"].(map[string]any)["grid"] != true || shown["network_summary"] != nil {
		t.Fatalf("unexpected native snapshot: %v", shown)
	}
	checkNativeWaits(t, ctx, rt)
	checkPointerActions(t, ctx, rt, c, w)

	// Deterministic RGB noise cannot fit the inline limit at this resolution.
	noise := make([]byte, 160*120*4)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < len(noise); i += 4 {
		xgb.Put32(noise[i:], rng.Uint32()&0xffffff)
	}
	check(xproto.PutImageChecked(c, xproto.ImageFormatZPixmap, drawable, gc, 160, 120, 0, 0, 0, screen.RootDepth, noise).Check())
	large, _ := take(`{"format":"png","return_base64":true}`)
	if large["path"] == nil || large["bytes"].(int64) <= 35*1024 {
		t.Fatal("large image should be returned by path")
	}
	check(xproto.UnmapWindowChecked(c, w).Check())
	refuse(`{}`, "hidden")
	refusePointer(t, ctx, rt, "hidden")
	check(xproto.MapWindowChecked(c, w).Check())
	state, err := atom(c, "_NET_WM_STATE")
	check(err)
	hidden, err := atom(c, "_NET_WM_STATE_HIDDEN")
	check(err)
	set32(w, state, xproto.AtomAtom, uint32(hidden))
	refuse(`{}`, "hidden")
	inspect("hidden")
	check(xproto.DeletePropertyChecked(c, w, state).Check())
	other := create(20, 20, 20, os.Getpid())
	refuse(`{}`, "obscured")
	inspect("obscured")
	if covered := snapshot(`{"include_ui":true,"include_page_map":false}`); covered["window_state"] != "obscured" || covered["screenshot"] != nil || covered["page_map"] != nil {
		t.Fatalf("unexpected covered snapshot: %v", covered)
	}
	refusePointer(t, ctx, rt, "obscured")
	// A window of the same host process group is another applet's window:
	// this applet's mapped window is raised above it instead of being refused.
	set32(other, pid, xproto.AtomCardinal, uint32(owner))
	inspect("visible")
	take(`{}`)
	check(xproto.DestroyWindowChecked(c, other).Check())
	check(xproto.DestroyWindowChecked(c, w).Check())
	clipped := create(-20, 100, 80, owner)
	inspect("clipped")
	refusePointer(t, ctx, rt, "clipped")
	check(xproto.DestroyWindowChecked(c, clipped).Check())
	wide := create(0, 8193, 1, owner)
	refuse(`{"max_width":1}`, "size limit")
	check(xproto.DestroyWindowChecked(c, wide).Check())
	// Even a client list and PID property identifying the root must fail closed.
	list, err := atom(c, "_NET_CLIENT_LIST")
	check(err)
	set32(screen.Root, pid, xproto.AtomCardinal, uint32(owner))
	set32(screen.Root, list, xproto.AtomWindow, uint32(screen.Root))
	refuse(`{}`, "root window")
}
