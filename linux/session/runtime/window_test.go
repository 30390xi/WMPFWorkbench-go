//go:build unix

package runtime

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// A private X server lets us inspect actual pixels without touching the desktop.
func TestWindowVisibilityOnXvfb(t *testing.T) {
	path, err := exec.LookPath("Xvfb")
	if err != nil {
		t.Skip("Xvfb is not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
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
	c, err := xgb.NewConnDisplay(":" + strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	screen := xproto.Setup(c).DefaultScreen(c)
	pid, err := atom(c, "_NET_WM_PID")
	if err != nil {
		t.Fatal(err)
	}
	create := func(x int16, owner int) xproto.Window {
		t.Helper()
		w, err := xproto.NewWindowId(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := xproto.CreateWindowChecked(c, screen.RootDepth, w, screen.Root, x, 10, 80, 80, 0, xproto.WindowClassInputOutput, screen.RootVisual, xproto.CwBackPixel, []uint32{screen.WhitePixel}).Check(); err != nil {
			t.Fatal(err)
		}
		data := make([]byte, 4)
		xgb.Put32(data, uint32(owner))
		if err := xproto.ChangePropertyChecked(c, xproto.PropModeReplace, w, pid, xproto.AtomCardinal, 32, 1, data).Check(); err != nil {
			t.Fatal(err)
		}
		if err := xproto.MapWindowChecked(c, w).Check(); err != nil {
			t.Fatal(err)
		}
		return w
	}
	pixel := func(x int16) []byte {
		t.Helper()
		img, err := xproto.GetImage(c, xproto.ImageFormatZPixmap, xproto.Drawable(screen.Root), x, 20, 1, 1, ^uint32(0)).Reply()
		if err != nil {
			t.Fatal(err)
		}
		return img.Data
	}
	group := syscall.Getpgrp()
	blank := pixel(20)
	main := create(10, os.Getpid())
	other := create(110, 1)
	display := ":" + strings.TrimSpace(line)
	setText := func(w xproto.Window, key, kind, value string) {
		t.Helper()
		prop, err := atom(c, key)
		if err != nil {
			t.Fatal(err)
		}
		typ, err := atom(c, kind)
		if err != nil {
			t.Fatal(err)
		}
		if err := xproto.ChangePropertyChecked(c, xproto.PropModeReplace, w, prop, typ, 8, uint32(len(value)), []byte(value)).Check(); err != nil {
			t.Fatal(err)
		}
	}
	setText(other, "WM_CLASS", "STRING", appWindowClass)
	setText(other, "_NET_WM_NAME", "UTF8_STRING", "其他应用")
	setText(main, "_NET_WM_NAME", "UTF8_STRING", "本地日历")
	if name := appWindowName(display, group); name != "" {
		t.Fatalf("unrelated window supplied %q", name)
	}
	setText(main, "WM_CLASS", "STRING", appWindowClass)
	if name := appWindowName(display, group); name != "本地日历" {
		t.Fatalf("wrong app name %q", name)
	}
	white := pixel(20)
	if bytes.Equal(white, blank) {
		t.Fatal("test window is not visible")
	}
	for _, hide := range []bool{true, true, false, false} {
		if err := setWindow(ctx, c, group, hide); err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(pixel(20), white) == hide || !bytes.Equal(pixel(120), white) {
			t.Fatalf("incorrect pixels after hide=%t", hide)
		}
	}
	create(210, os.Getpid())
	if name := appWindowName(display, group); name != "" {
		t.Fatalf("ambiguous window supplied %q", name)
	}
	if err := setWindow(ctx, c, group, true); err == nil || !bytes.Equal(pixel(20), white) || !bytes.Equal(pixel(220), white) {
		t.Fatal("ambiguous target must leave both windows visible")
	}
}
