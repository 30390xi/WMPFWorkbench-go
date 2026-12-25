// Port of WMPFWorkbench-go native/internal/dynamic/platform.go and of the
// argument handling of native/internal/core/platform.go (Apache-2.0).
// Changes for the Linux runtime: there is no native hook and no flag file in
// TempDir, so the switch platform.spoof writes is <root>/platform.json (a
// private file, renamed into place) and PlatformTarget is the spoof target
// the runtime installs with PlatformSpoofInstall after every relaunch;
// Config.Read/Update, syncAndroidFlag and syncAndroidMode are left out, so an
// absent switch means no spoofing. In the wrapper, the app-service frame
// (iframe[name=app]; appContext on the Windows runtime) is visited by name
// before the reference's walk of every iframe.
package dynamic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// platformSpoofSource overrides the miniapp-facing platform getters
// (wx.getSystemInfoSync, wx.getDeviceInfo, wx.getSystemInfo, and
// wx.getSystemInfoAsync) without touching __wxConfig.platform or the renderer's
// internal wx.getPlatform().
//
// Why this layer is needed alongside native_platform_hook.js:
//  1. WAServiceMainContext.js module 7166 unconditionally overwrites
//     `res.platform = __wxConfig.platform` after the native getSystemInfo JSAPI
//     returns. Changing __wxConfig.platform itself breaks 67 isAndroid branches
//     inside the PC base library (most fatally routing wx.request / loadFontFace to
//     createRequestTaskAsync / createDownloadTaskAsync, which do not exist in
//     WAPCAdapterAppIndex.js).
//  2. Renderer page-frame.html (WAWebview.js) calls its internal wx.getPlatform()
//     to decide whether <cover-view>/<cover-image> stay on PC Web DOM or switch
//     to Android native overlay views (insertTextView / insertImageView with
//     visibility:hidden on DOM). WMPF PC does not render relative cover-image
//     assets or forward clicks on Android native cover views, breaking custom
//     tabBars (e.g. wx9a37122ec59dd75a). Leaving wx.getPlatform() on "windows"
//     keeps all renderer components on working PC DOM while miniapp logic still
//     sees "android" from getSystemInfo*/getDeviceInfo.
const platformSpoofSource = `((initialTarget) => {
` + appServiceJS + `
  const state = globalThis.__wmpfPlatformSpoof || (globalThis.__wmpfPlatformSpoof = {installed:true, target:'', patched:0});
  state.target = String(initialTarget || '');
  const seenWx = globalThis.__wmpfPlatformSeenWx || (globalThis.__wmpfPlatformSeenWx = new WeakSet());
  const seenWin = globalThis.__wmpfPlatformSeenWin || (globalThis.__wmpfPlatformSeenWin = new WeakSet());
  const getTarget = () => String((globalThis.__wmpfPlatformSpoof && globalThis.__wmpfPlatformSpoof.target) || '');

  const applyPlatform = (res, target) => {
    if (!target || !res || typeof res !== 'object') return res;
    try {
      res.platform = target;
      if (res.platform === target) return res;
    } catch (e) {}
    try {
      const clone = Object.assign({}, res);
      clone.platform = target;
      return clone;
    } catch (e) {
      return res;
    }
  };

  const patchWx = (w, wx, getT) => {
    if (!wx || typeof wx !== 'object' || seenWx.has(wx)) return false;
    seenWx.add(wx);
    const overrides = {};
    for (const syncName of ['getSystemInfoSync', 'getDeviceInfo']) {
      if (typeof wx[syncName] !== 'function') continue;
      const orig = wx[syncName].bind(wx);
      overrides[syncName] = function(...args) {
        return applyPlatform(orig(...args), getT());
      };
    }
    for (const asyncName of ['getSystemInfo', 'getSystemInfoAsync']) {
      if (typeof wx[asyncName] !== 'function') continue;
      const orig = wx[asyncName].bind(wx);
      overrides[asyncName] = function(opts, ...rest) {
        const t = getT();
        if (!t) return orig(opts, ...rest);
        if (opts && typeof opts === 'object') {
          const wrapped = Object.assign({}, opts);
          if (typeof opts.success === 'function') {
            wrapped.success = function(res, ...more) { return opts.success.call(this, applyPlatform(res, getT()), ...more); };
          }
          if (typeof opts.complete === 'function') {
            wrapped.complete = function(res, ...more) { return opts.complete.call(this, applyPlatform(res, getT()), ...more); };
          }
          const ret = orig(wrapped, ...rest);
          if (ret && typeof ret.then === 'function') {
            return ret.then(res => applyPlatform(res, getT()));
          }
          return ret;
        }
        const ret = orig(opts, ...rest);
        if (ret && typeof ret.then === 'function') {
          return ret.then(res => applyPlatform(res, getT()));
        }
        return ret;
      };
    }
    const names = Object.keys(overrides);
    if (!names.length) return false;
    let allPatched = true;
    for (const name of names) {
      const fn = overrides[name];
      let ok = false;
      try {
        wx[name] = fn;
        ok = wx[name] === fn;
      } catch (e) {}
      if (!ok) {
        try {
          Object.defineProperty(wx, name, {value: fn, writable: true, enumerable: true, configurable: true});
          ok = wx[name] === fn;
        } catch (e) {}
      }
      if (!ok) allPatched = false;
    }
    if (!allPatched && typeof Proxy === 'function') {
      try {
        const proxied = new Proxy(wx, {
          get(target, prop, receiver) {
            if (Object.prototype.hasOwnProperty.call(overrides, prop)) return overrides[prop];
            const val = Reflect.get(target, prop, target);
            return typeof val === 'function' ? val.bind(target) : val;
          }
        });
        seenWx.add(proxied);
        let replaced = false;
        try { w.wx = proxied; replaced = w.wx === proxied; } catch (e) {}
        if (!replaced) {
          try {
            Object.defineProperty(w, 'wx', {value: proxied, writable: true, enumerable: true, configurable: true});
          } catch (e) {}
        }
      } catch (e) {}
    }
    state.patched++;
    return true;
  };

  const installOnWindow = (w) => {
    try {
      if (!w) return;
      if (w !== globalThis) {
        try {
          if (w.__wmpfPlatformSpoof) w.__wmpfPlatformSpoof.target = state.target;
          else w.__wmpfPlatformSpoof = {installed:true, target:state.target, patched:0};
        } catch (e) {}
      }
      const getT = () => String((w.__wmpfPlatformSpoof ? w.__wmpfPlatformSpoof.target : state.target) || '');
      if (w.wx) {
        patchWx(w, w.wx, getT);
      } else if (!seenWin.has(w) && !('wx' in w)) {
        seenWin.add(w);
        try {
          let held;
          Object.defineProperty(w, 'wx', {
            configurable: true,
            enumerable: true,
            get() { return held; },
            set(v) {
              held = v;
              if (v) patchWx(w, v, getT);
            }
          });
        } catch (e) {}
      }
    } catch (e) {}
  };

  const visit = (w) => {
    for (const win of [w, appService(w)]) installOnWindow(win);
    try {
      const frames = w && w.document ? w.document.querySelectorAll('iframe') : [];
      for (const f of frames) visit(f.contentWindow);
    } catch (e) {}
  };

  visit(globalThis);

  if (!state.observing && typeof MutationObserver === 'function' && globalThis.document) {
    state.observing = true;
    try {
      const root = globalThis.document.documentElement || globalThis.document.body;
      if (root) {
        new MutationObserver(() => visit(globalThis)).observe(root, {childList: true, subtree: true});
      }
    } catch (e) {}
    const delays = [50, 200, 600, 1500];
    for (const ms of delays) setTimeout(() => visit(globalThis), ms);
  }
  return {installed: true, target: state.target, patched: state.patched};
})(%s);`

// PlatformSpoofInstall installs (or updates the target of) the miniapp-facing
// platform spoofing wrapper. Passing "" disables spoofing while leaving the
// hook dormant so toggling back on mid-session works without a relaunch.
func (m *Manager) PlatformSpoofInstall(ctx context.Context, target string) (any, error) {
	clean := strings.ToLower(strings.TrimSpace(target))
	if clean == "windows" || clean == "0" || clean == "off" {
		clean = ""
	}
	script := fmt.Sprintf(platformSpoofSource, jsString(clean))
	if _, err := m.AddScript(ctx, script); err != nil {
		return nil, err
	}
	value, err := m.Eval(ctx, script)
	if err != nil {
		return nil, err
	}
	return value, nil
}

// platformOffValues are accepted "restore windows" spellings. "windows" is
// included so a caller can name the thing it wants instead of a negation.
var platformOffValues = map[string]bool{"off": true, "0": true, "windows": true}

// platformFile is the content of platform.json: value is the raw switch as the
// reference's flag file held it, "android" or "0" for every off spelling.
type platformFile struct {
	Value string `json:"value"`
}

// platformEffective maps the stored value to what the runtime will report:
// absent/off -> windows, android -> android.
func platformEffective(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "android":
		return "android"
	default:
		return "windows"
	}
}

// platformTarget is the spoof target ("android") a stored switch stands for,
// "" for every off spelling.
func platformTarget(value string) string {
	if p := platformEffective(value); p != "windows" {
		return p
	}
	return ""
}

func (m *Manager) platformPath() string { return m.path("platform.json") }

// platformValue is the stored switch, "" when platform.json is absent or
// unreadable.
func (m *Manager) platformValue() string {
	raw, err := os.ReadFile(m.platformPath())
	if err != nil {
		return ""
	}
	var file platformFile
	if json.Unmarshal(raw, &file) != nil {
		return ""
	}
	return strings.TrimSpace(file.Value)
}

// writePlatform stores the switch through a private temporary file renamed
// into place.
func (m *Manager) writePlatform(value string) error {
	raw, err := json.Marshal(platformFile{Value: value})
	if err != nil {
		return err
	}
	return writeFileAtomic(m.platformPath(), append(raw, '\n'))
}

// PlatformTarget is the spoof target to install the wrapper with: "android"
// when the switch is on, "" when it is off or was never set. The runtime calls
// PlatformSpoofInstall with it at setup, so a relaunch keeps the choice.
func (m *Manager) PlatformTarget() string {
	return platformTarget(m.platformValue())
}

type platformArgs struct {
	Value    string
	HasValue bool
}

func validatePlatformArgs(args map[string]any) (platformArgs, error) {
	out := platformArgs{}
	raw, ok := args["value"]
	if !ok {
		return out, nil
	}
	s, ok := raw.(string)
	if !ok {
		return out, errors.New("value must be a string")
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return out, nil
	}
	if s != "android" && !platformOffValues[s] {
		return out, errors.New(`value must be "android" or "off"`)
	}
	out.Value = s
	out.HasValue = true
	return out, nil
}

// syncPlatformSpoof installs or clears the wrapper for target on the Manager's
// connection, the active applet's, and reports how many connections took it
// (the reference counts its pool of connections).
func (m *Manager) syncPlatformSpoof(ctx context.Context, target string) int {
	if _, err := m.PlatformSpoofInstall(ctx, target); err == nil {
		return 1
	}
	return 0
}

// PlatformSpoof implements the platform.spoof tool. A bare call only reads the
// switch, so reporting state never changes it. A call with a value stores it
// for later relaunches and switches the wrapper on the active applet at once;
// the result keeps the reference's keys, with flag the stored switch and
// flag_path the file that holds it.
func (m *Manager) PlatformSpoof(ctx context.Context, args map[string]any) (map[string]any, error) {
	parsed, err := validatePlatformArgs(args)
	if err != nil {
		return nil, err
	}
	raw := m.platformValue()
	result := map[string]any{
		"ok":        true,
		"enabled":   strings.EqualFold(raw, "android"),
		"platform":  platformEffective(raw),
		"flag":      raw,
		"flag_path": m.platformPath(),
		"changed":   false,
	}
	if !parsed.HasValue {
		return result, nil
	}
	value := parsed.Value
	if platformOffValues[value] {
		value = "0"
	}
	if err := m.writePlatform(value); err != nil {
		result["ok"] = false
		result["error"] = "写入平台开关失败: " + err.Error()
		return result, nil
	}
	result["changed"] = true
	result["enabled"] = value == "android"
	result["platform"] = platformEffective(value)
	result["flag"] = value
	result["sessions_synced"] = m.syncPlatformSpoof(ctx, platformTarget(value))
	return result, nil
}
