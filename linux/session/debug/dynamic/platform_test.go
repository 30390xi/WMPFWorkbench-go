// Tests of the platform spoof wrapper and switch, ported from WMPFWorkbench-go
// native/internal/dynamic/platform_test.go and native/internal/core/
// platform_test.go (Apache-2.0) and run against the cdptest endpoint: the
// wrapper the page receives is checked, not only the call sequence. The
// switch lives in <root>/platform.json instead of the reference's flag file.
package dynamic

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func platformWrapper(target string) string {
	return strings.Replace(platformSpoofSource, "%s", jsString(target), 1)
}

func TestPlatformSpoofInstallAddsAndEvaluatesScript(t *testing.T) {
	page := newFakePage(t, map[string]any{"installed": true, "target": "android", "patched": 1})
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	value, err := m.PlatformSpoofInstall(context.Background(), "android")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"installed": true, "target": "android", "patched": 1.0}; !reflect.DeepEqual(value, want) {
		t.Fatalf("wrapper result=%#v want %#v", value, want)
	}
	sent := page.sent(t)
	// The same wrapper is registered for new documents and evaluated in the
	// current one, with the target applied to it.
	if len(sent) != 2 || sent[0].method != "Page.addScriptToEvaluateOnNewDocument" || sent[1].method != "Runtime.evaluate" ||
		sent[0].text != sent[1].text || sent[0].text != platformWrapper("android") || !strings.HasSuffix(sent[0].text, `})("android");`) {
		t.Fatalf("commands=%+v", sent)
	}
	for _, want := range []string{"getSystemInfoSync", "getDeviceInfo", "getSystemInfoAsync", "__wmpfPlatformSpoof"} {
		if !strings.Contains(platformSpoofSource, want) {
			t.Fatalf("platformSpoofSource missing %q", want)
		}
	}
	for _, forbid := range []string{"__wxConfig", "getPlatform"} {
		if strings.Contains(platformSpoofSource, forbid) {
			t.Fatalf("platformSpoofSource must not touch %q", forbid)
		}
	}
}

func TestPlatformSpoofInstallOffSpellings(t *testing.T) {
	for _, tc := range []struct{ target, clean, suffix string }{
		{" ANDROID ", "android", `})("android");`},
		{"android", "android", `})("android");`},
		{"", "", `})("");`},
		{"windows", "", `})("");`},
		{"0", "", `})("");`},
		{"OFF", "", `})("");`},
		{" it's \"x\" ", "it's \"x\"", `})("it's \"x\"");`},
	} {
		page := newFakePage(t, nil)
		m := New(t.TempDir(), func() CDP { return page.dial(t) })
		if _, err := m.PlatformSpoofInstall(context.Background(), tc.target); err != nil {
			t.Fatalf("%q: %v", tc.target, err)
		}
		sent := page.sent(t)
		if len(sent) != 2 || sent[0].text != platformWrapper(tc.clean) || sent[1].text != sent[0].text || !strings.HasSuffix(sent[0].text, tc.suffix) {
			t.Fatalf("%q: wrapper=%q", tc.target, firstOr(sent))
		}
	}
}

func firstOr(commands []sentCommand) string {
	if len(commands) == 0 {
		return ""
	}
	return commands[0].text
}

func TestPlatformEffectiveMapping(t *testing.T) {
	cases := map[string]string{
		"":         "windows",
		"0":        "windows",
		"off":      "windows",
		"windows":  "windows",
		"android":  "android",
		" ANDROID": "android",
	}
	for raw, want := range cases {
		if got := platformEffective(raw); got != want {
			t.Fatalf("platformEffective(%q)=%q want %q", raw, got, want)
		}
	}
}

func TestValidatePlatformArgs(t *testing.T) {
	args, err := validatePlatformArgs(map[string]any{})
	if err != nil || args.HasValue {
		t.Fatalf("bare call must be read-only: %#v err=%v", args, err)
	}
	for _, value := range []string{"android", "off", "0", "windows", "OFF", " Android "} {
		args, err := validatePlatformArgs(map[string]any{"value": value})
		if err != nil {
			t.Fatalf("value %q rejected: %v", value, err)
		}
		want := strings.ToLower(strings.TrimSpace(value))
		if args.Value != want || !args.HasValue {
			t.Fatalf("value %q parsed as %#v", value, args)
		}
	}
	if args, err := validatePlatformArgs(map[string]any{"value": "  "}); err != nil || args.HasValue {
		t.Fatalf("an empty value is the read-only spelling: %#v err=%v", args, err)
	}
	if _, err := validatePlatformArgs(map[string]any{"value": "ios"}); err == nil || err.Error() != `value must be "android" or "off"` {
		t.Fatalf("ios must be rejected with the reference's text: %v", err)
	}
	for _, bad := range []any{1, nil, false} {
		if _, err := validatePlatformArgs(map[string]any{"value": bad}); err == nil || err.Error() != "value must be a string" {
			t.Fatalf("value %#v accepted: %v", bad, err)
		}
	}
}

func TestPlatformTargetAbsentIsOff(t *testing.T) {
	m := New(t.TempDir(), nil)
	if m.PlatformTarget() != "" {
		t.Fatalf("without platform.json nothing is spoofed, got %q", m.PlatformTarget())
	}
	if _, err := os.Stat(filepath.Join(m.root, "platform.json")); !os.IsNotExist(err) {
		t.Fatal("reading the target must not create the switch")
	}
}

// A bare call reads the switch; a value is stored for the next relaunch and
// applied to the active applet at once, which needs no connection.
func TestPlatformSpoofStoresTargetWithoutConnection(t *testing.T) {
	root := filepath.Join(t.TempDir(), "dynamic")
	m := New(root, func() CDP { return nil })
	read, err := m.PlatformSpoof(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"ok": true, "enabled": false, "platform": "windows", "flag": "", "flag_path": filepath.Join(root, "platform.json"), "changed": false}
	if !reflect.DeepEqual(read, want) {
		t.Fatalf("bare call=%#v want %#v", read, want)
	}

	on, err := m.PlatformSpoof(context.Background(), map[string]any{"value": " ANDROID "})
	if err != nil {
		t.Fatal(err)
	}
	want["changed"], want["enabled"], want["platform"], want["flag"] = true, true, "android", "android"
	want["sessions_synced"] = 0 // no applet is connected
	if !reflect.DeepEqual(on, want) {
		t.Fatalf("android=%#v want %#v", on, want)
	}
	raw, err := os.ReadFile(filepath.Join(root, "platform.json"))
	if err != nil || string(raw) != "{\"value\":\"android\"}\n" {
		t.Fatalf("platform.json=%q err=%v", raw, err)
	}
	// A relaunch: a new Manager on the same root finds the target.
	if fresh := New(root, nil); fresh.PlatformTarget() != "android" {
		t.Fatalf("a new Manager must find the stored target, got %q", fresh.PlatformTarget())
	}

	for _, off := range []string{"off", "0", "windows", "OFF"} {
		offResult, err := m.PlatformSpoof(context.Background(), map[string]any{"value": off})
		if err != nil {
			t.Fatal(err)
		}
		if offResult["enabled"] != false || offResult["platform"] != "windows" || offResult["flag"] != "0" || offResult["changed"] != true {
			t.Fatalf("%s=%#v", off, offResult)
		}
		if raw, err := os.ReadFile(filepath.Join(root, "platform.json")); err != nil || string(raw) != "{\"value\":\"0\"}\n" {
			t.Fatalf("platform.json after %s=%q err=%v", off, raw, err)
		}
		if m.PlatformTarget() != "" {
			t.Fatalf("%s must leave no target, got %q", off, m.PlatformTarget())
		}
	}
	assertPrivateDir(t, root, "platform.json")

	// Invalid input changes nothing.
	if _, err := m.PlatformSpoof(context.Background(), map[string]any{"value": "ios"}); err == nil {
		t.Fatal("ios must be rejected")
	}
	if read, _ := m.PlatformSpoof(context.Background(), nil); read["flag"] != "0" || read["changed"] != false {
		t.Fatalf("a rejected call must leave the switch alone: %#v", read)
	}
}

// With an applet connected, a stored value reaches it at once: the wrapper
// is re-registered and re-evaluated with the new target, and the reference's
// sessions_synced counts the connections that took it.
func TestPlatformSpoofSwitchesActiveApplet(t *testing.T) {
	page := newFakePage(t, map[string]any{"installed": true, "target": "android", "patched": 1})
	m := New(t.TempDir(), func() CDP { return page.dial(t) })
	ctx := context.Background()

	on, err := m.PlatformSpoof(ctx, map[string]any{"value": "android"})
	if err != nil {
		t.Fatal(err)
	}
	if on["sessions_synced"] != 1 || on["enabled"] != true {
		t.Fatalf("android=%#v", on)
	}
	if sent := page.sent(t); len(sent) != 2 || sent[0].method != "Page.addScriptToEvaluateOnNewDocument" || sent[1].method != "Runtime.evaluate" ||
		sent[0].text != platformWrapper("android") || sent[1].text != platformWrapper("android") {
		t.Fatalf("commands=%+v", sent)
	}

	off, err := m.PlatformSpoof(ctx, map[string]any{"value": "off"})
	if err != nil {
		t.Fatal(err)
	}
	if off["sessions_synced"] != 1 || off["enabled"] != false || off["platform"] != "windows" || off["flag"] != "0" {
		t.Fatalf("off=%#v", off)
	}
	if sent := page.sent(t)[2:]; len(sent) != 2 || sent[0].text != platformWrapper("") || sent[1].text != platformWrapper("") {
		t.Fatalf("off must leave the wrapper dormant, not remove it: %+v", sent)
	}

	before := len(page.sent(t))
	if read, err := m.PlatformSpoof(ctx, map[string]any{"value": "  "}); err != nil || read["changed"] != false {
		t.Fatalf("an empty value only reads: %#v err=%v", read, err)
	}
	if read, _ := m.PlatformSpoof(ctx, nil); read["changed"] != false || read["flag"] != "0" {
		t.Fatalf("a bare call only reads: %#v", read)
	}
	if len(page.sent(t)) != before {
		t.Fatal("reading the switch must not touch the applet")
	}
	if m.PlatformTarget() != "" {
		t.Fatalf("target after off=%q", m.PlatformTarget())
	}
}
