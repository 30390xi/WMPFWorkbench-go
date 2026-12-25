(function () {
var r = {};
var initialTarget = "__WMPF_PLATFORM__";
r.bus = // In-page event bus shared by every WMPF instrument hook.
//
// The hook bundle runs in every frame, so each window owns one bus and nothing
// is shared between windows. A bus provides what every hook needs:
//   emit()      bounded buffer + push over the CDP binding (Runtime.addBinding)
//   drain()     pull side of the same buffer (the driver's safety net)
//   safe()      bounded, cycle-safe value serializer for args/results
//   watch()     re-runs a check when `wx` / `WeixinJSBridge` may have changed
//   claim()     fixed hook order on one `wx` object (see STAGES)
(() => {
  'use strict';
  const G = typeof globalThis === 'object' && globalThis ? globalThis : window;
  const VERSION = 1;
  const BINDING = '__wmpfEvent';
  // Fast polling while the base library is still loading, then a slow cadence:
  // `wx` may be assigned, replaced, or gain API properties at any time.
  const TICKS = [0, 25, 50, 100, 200, 350, 500, 750, 1000, 1500, 2000, 3000, 4000, 6000, 8000];
  const SLOW_MS = 2000;
  const MAX_EVENTS = 1000;
  // A hook that floods (accelerometer listeners, console loops) is cut off per
  // event name instead of starving the recorder; the cut is reported.
  const RATE_EVENTS = 200;
  const RATE_MS = 1000;
  const DEFAULT_LIMITS = { depth: 8, keys: 200, items: 500, string: 65536 };
  // Hooks wrap `wx` in this order, so each later stage is the outer wrapper.
  // A stage only wraps an `wx` object that no later stage has wrapped yet, so
  // a stage never piles a second wrapper around a later one.
  const STAGES = ['__wmpfPlatformSpoof', '__wmpfNetAudit', '__wmpfRouteGuard', '__wmpfWxAudit'];
  if (G.__wmpfBus && G.__wmpfBus.version === VERSION) return G.__wmpfBus;

  let frame = 'frame';
  try { frame = G.top === G ? 'top' : (G.name || 'frame'); } catch (e) { frame = G.name || 'frame'; }
  let limits = Object.assign({}, DEFAULT_LIMITS);
  let seq = 0;
  const events = [];
  const buckets = new Map();
  const watched = new WeakMap();
  const toTag = Object.prototype.toString;

  function clip(s, n) { return s.length > n ? s.slice(0, n) + '…[+' + (s.length - n) + ']' : s; }

  // Bounded copy of a value. Never throws, never loops on cycles, never walks
  // into a Window or a DOM tree, and keeps plain data by value.
  function safe(v, depth, stack) {
    try { return safeValue(v, depth || 0, stack || []); } catch (e) { return '<err:' + String(e).slice(0, 80) + '>'; }
  }

  function safeValue(v, depth, stack) {
    const t = typeof v;
    if (v === null) return null;
    if (t === 'string') return clip(v, limits.string);
    if (t === 'boolean') return v;
    if (t === 'number') return v === v && v !== Infinity && v !== -Infinity ? v : String(v);
    if (t === 'undefined') return '[undefined]';
    if (t === 'bigint') return String(v) + 'n';
    if (t === 'function') return '[Function' + (v.name ? ' ' + v.name : '') + ']';
    if (t === 'symbol') return v.toString();
    const tag = toTag.call(v);
    const kind = tag.slice(8, -1);
    // Error duck-typing also covers errors thrown across realms and DOMException.
    if (tag === '[object Error]' || (typeof v.name === 'string' && typeof v.message === 'string' && typeof v.stack === 'string')) {
      return { name: v.name, message: v.message, stack: clip(v.stack, limits.string) };
    }
    if (tag === '[object Date]') return isNaN(v.getTime()) ? '[Date Invalid]' : v.toISOString();
    if (tag === '[object RegExp]') return String(v);
    if (Array.isArray(v)) {
      if (depth >= limits.depth) return '[Array(' + v.length + ')]';
      if (stack.indexOf(v) !== -1) return '[Circular]';
      stack.push(v);
      const a = [];
      const n = Math.min(v.length, limits.items);
      for (let i = 0; i < n; i++) a.push(safeValue(v[i], depth + 1, stack));
      if (v.length > n) a.push('…[+' + (v.length - n) + ']');
      stack.pop();
      return a;
    }
    // A window is never walked: it holds the whole page.
    try { if (v.window === v) return '[Window]'; } catch (e) {}
    if (tag !== '[object Object]') {
      let size = '';
      try {
        if (tag === '[object Map]' || tag === '[object Set]') size = '(' + v.size + ')';
        else if (tag === '[object ArrayBuffer]') size = '(' + v.byteLength + ')';
        else if (ArrayBuffer.isView(v)) size = '(' + (v.length != null ? v.length : v.byteLength) + ')';
      } catch (e) {}
      return '[' + kind + size + ']';
    }
    if (depth >= limits.depth) return '[Object(' + Object.keys(v).length + ' keys)]';
    if (stack.indexOf(v) !== -1) return '[Circular]';
    stack.push(v);
    const out = {};
    const keys = Object.keys(v);
    const n = Math.min(keys.length, limits.keys);
    for (let i = 0; i < n; i++) {
      const k = keys[i];
      let val;
      try { val = v[k]; } catch (e) { val = '<err>'; }
      // defineProperty keeps an own `__proto__` key an own key.
      Object.defineProperty(out, k, { value: safeValue(val, depth + 1, stack), enumerable: true, writable: true, configurable: true });
    }
    if (keys.length > n) out.__truncated_keys__ = keys.length - n;
    stack.pop();
    return out;
  }

  // One line for an error, errMsg-aware because WeChat failures are plain
  // {errMsg: "..."} objects, for which String() is useless.
  function errText(err) {
    if (err == null) return null;
    if (typeof err === 'string') return err;
    if (typeof err === 'object' || typeof err === 'function') {
      const tag = toTag.call(err);
      if (tag === '[object Error]' || (typeof err.name === 'string' && typeof err.message === 'string' && typeof err.stack === 'string')) {
        return (err.name && err.name !== 'Error' ? err.name + ': ' : '') + err.message;
      }
      if (typeof err.errMsg === 'string') return err.errMsg;
      if (typeof err.message === 'string') return err.message;
      try { return clip(JSON.stringify(safe(err)), 500); } catch (e) { return '[object]'; }
    }
    return String(err);
  }

  function send(ev) {
    const binding = G[BINDING];
    if (typeof binding !== 'function') return false;
    let text;
    try { text = JSON.stringify(ev); } catch (e) {
      text = JSON.stringify({ event: ev.event, seq: ev.seq, t: ev.t, frame: ev.frame, error: 'unserializable event', detail: String(e).slice(0, 200) });
    }
    try { binding(text); return true; } catch (e) { return false; }
  }

  function emit(name, fields) {
    try {
      const now = Date.now();
      let b = buckets.get(name);
      if (!b || now - b.start >= RATE_MS) {
        if (b && b.dropped) send({ event: 'bus.drop', seq: ++seq, t: now, frame: frame, dropped_event: name, count: b.dropped });
        b = { start: now, count: 0, dropped: 0 };
        buckets.set(name, b);
      }
      if (++b.count > RATE_EVENTS) { b.dropped++; return null; }
      const ev = { event: name, seq: ++seq, t: now, frame: frame };
      if (fields) {
        const keys = Object.keys(fields);
        for (let i = 0; i < keys.length; i++) if (fields[keys[i]] !== undefined) ev[keys[i]] = fields[keys[i]];
      }
      events.push(ev);
      if (events.length > MAX_EVENTS) events.splice(0, events.length - MAX_EVENTS);
      send(ev);
      return ev;
    } catch (e) { return null; }
  }

  // Events with seq > afterSeq. `dropped` counts events the caller waited too
  // long for and that the bounded buffer no longer holds.
  function drain(afterSeq) {
    const since = afterSeq || 0;
    let i = 0;
    while (i < events.length && events[i].seq <= since) i++;
    return { seq: seq, events: events.slice(i), dropped: Math.max(0, (events.length ? events[0].seq : seq + 1) - since - 1) };
  }

  function setConfig(config) {
    bus.config = config && typeof config === 'object' ? config : {};
    limits = Object.assign({}, DEFAULT_LIMITS, (bus.config && bus.config.limits) || {});
  }

  function claim(w, stage, wx) {
    for (let i = stage + 1; i < STAGES.length; i++) {
      const later = w[STAGES[i]];
      if (later && later.wx === wx) return false;
    }
    return true;
  }

  // Replace target[name], falling back to defineProperty for non-writable
  // properties. Returns whether the replacement really took effect.
  function assign(target, name, value) {
    let ok = false;
    try { target[name] = value; ok = target[name] === value; } catch (e) {}
    if (!ok) {
      try { Object.defineProperty(target, name, { value: value, writable: true, enumerable: true, configurable: true }); ok = target[name] === value; } catch (e) {}
    }
    return ok;
  }

  // Call fn(self, ...args) and report its outcome exactly once through
  // onEnd({outcome, result, error}): 'success'/'fail' for callback-style APIs
  // (the options object is copied, the app's callbacks keep `this` and their
  // arguments), 'resolve'/'reject' for promise-style, 'return' for sync, and
  // 'throw' for a thrown error (re-thrown). A rejection stays unhandled, as the
  // app left it, so the runtime still reports it.
  function call(fn, self, args, onEnd) {
    let ended = false;
    const done = o => { if (!ended) { ended = true; onEnd(o); } };
    const first = args[0];
    const has = k => !!first && typeof first === 'object' && typeof first[k] === 'function';
    let passed = args;
    let callbacks = false;
    if (has('success') || has('fail') || has('complete')) {
      callbacks = true;
      const opts = Object.assign({}, first);
      if (has('success')) opts.success = function () { done({ outcome: 'success', result: arguments[0] }); return first.success.apply(first, arguments); };
      if (has('fail')) opts.fail = function () { done({ outcome: 'fail', error: arguments[0] }); return first.fail.apply(first, arguments); };
      if (has('complete')) {
        opts.complete = function () {
          const res = arguments[0];
          const bad = !!(res && typeof res.errMsg === 'string' && /:fail/.test(res.errMsg));
          done({ outcome: bad ? 'fail' : 'success', result: res, error: bad ? res : undefined });
          return first.complete.apply(first, arguments);
        };
      }
      passed = [opts].concat(Array.prototype.slice.call(args, 1));
    }
    let ret;
    try { ret = fn.apply(self, passed); } catch (e) { done({ outcome: 'throw', error: e }); throw e; }
    if (!callbacks && ret && typeof ret.then === 'function') {
      try { ret.then(v => done({ outcome: 'resolve', result: v })).then(undefined, e => { done({ outcome: 'reject', error: e }); throw e; }); } catch (e) { done({ outcome: 'return', result: ret }); }
    } else if (!callbacks) {
      done({ outcome: 'return', result: ret });
    }
    return ret;
  }

  function runChecks(w, rec) {
    for (const name in rec.checks) {
      try { rec.checks[name](); } catch (e) {}
    }
  }

  // An accessor on a property the page has not defined yet fires the checks at
  // the very assignment, before any page code sees the new `wx`. It must stay
  // configurable: the page may define the property itself, and the poll covers
  // that case.
  function trap(w, rec, prop) {
    try {
      if (prop in w) return;
      let held;
      Object.defineProperty(w, prop, {
        configurable: true,
        enumerable: true,
        get() { return held; },
        set(v) { held = v; runChecks(w, rec); }
      });
    } catch (e) {}
  }

  function tick(w, rec) {
    if (rec.stopped) return;
    runChecks(w, rec);
    const i = rec.tick++;
    if (i < TICKS.length) {
      rec.timer = setTimeout(() => tick(w, rec), Math.max(0, TICKS[i] - (i ? TICKS[i - 1] : 0)));
    } else {
      rec.timer = setTimeout(() => tick(w, rec), SLOW_MS);
    }
  }

  function watch(w, name, check) {
    if (!w || typeof w !== 'object') return;
    let rec = watched.get(w);
    if (!rec) {
      rec = { checks: {}, tick: 0, timer: 0, stopped: false };
      watched.set(w, rec);
      trap(w, rec, 'wx');
      trap(w, rec, 'WeixinJSBridge');
      tick(w, rec);
    }
    rec.checks[name] = check;
    runChecks(w, rec);
  }

  const bus = {
    installed: true,
    version: VERSION,
    config: {},
    frame: frame,
    events: events,
    STAGES: STAGES,
    emit: emit,
    drain: drain,
    safe: safe,
    errText: errText,
    claim: claim,
    assign: assign,
    call: call,
    watch: watch,
    setConfig: setConfig
  };
  Object.defineProperty(bus, 'seq', { get: () => seq, enumerable: true });
  G.__wmpfBus = bus;
  return bus;
})()
;
r.bus.setConfig(__WMPF_HOOK_CONFIG__);
r.platform = // Platform spoof wrapper: makes the mini-program-facing platform getters
// (wx.getSystemInfoSync, wx.getDeviceInfo, wx.getSystemInfo and
// wx.getSystemInfoAsync) report the chosen target while the base library's own
// view of the platform stays untouched.
//
// Ported from WMPFWorkbench-go native/internal/dynamic/platform.go
// (platformSpoofSource). applyPlatform, patchWx and the defineProperty/Proxy
// fallbacks are the reference code; what changed is only when it runs: once per
// `wx` object of this window, at the first assignment through the shared
// watcher instead of the reference's own accessor, MutationObserver and timers.
//
// initialTarget: "android", "ios", ... An empty value, "windows", "0" or "off"
// keeps the hook dormant: the wrappers stay installed so the target can be
// switched on later without a relaunch.
((initialTarget) => {
  'use strict';
  const G = typeof globalThis === 'object' && globalThis ? globalThis : window;
  const bus = G.__wmpfBus;
  if (!bus) return { installed: false, error: '__wmpfBus missing: evaluate bus.js first' };
  const STAGE = bus.STAGES.indexOf('__wmpfPlatformSpoof');
  const state = G.__wmpfPlatformSpoof || (G.__wmpfPlatformSpoof = {installed:true, target:'', patched:0});
  const clean = String(initialTarget == null ? '' : initialTarget).toLowerCase().trim();
  state.target = (clean === 'windows' || clean === '0' || clean === 'off') ? '' : clean;
  const getTarget = () => String((G.__wmpfPlatformSpoof && G.__wmpfPlatformSpoof.target) || '');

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

  const patchWx = (wx, getT) => {
    if (!wx || typeof wx !== 'object') return false;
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
            if (Object.prototype.hasOwnProperty.call(overrides, prop)) {
              // A non-configurable property the page will not let go must still
              // be answered with its own value: a proxy may not report another
              // one for it (TypeError otherwise).
              const own = Object.getOwnPropertyDescriptor(target, prop);
              if (!own || own.configurable || (Object.prototype.hasOwnProperty.call(own, 'value') && own.writable)) return overrides[prop];
              return Reflect.get(target, prop, target);
            }
            const val = Reflect.get(target, prop, target);
            return typeof val === 'function' ? val.bind(target) : val;
          }
        });
        bus.assign(G, 'wx', proxied);
      } catch (e) {}
    }
    state.patched++;
    return true;
  };

  const install = () => {
    const wx = G.wx;
    if (!wx || state.wx === wx || !bus.claim(G, STAGE, wx)) return;
    patchWx(wx, getTarget);
    state.wx = G.wx;
    bus.emit('platform.install', { installed: true, target: state.target, patched: state.patched });
  };

  install();
  bus.watch(G, 'platform', install);
  return { installed: true, target: state.target, patched: state.patched };
})(initialTarget)
;
r.userscript = // Loads user scripts for one mini-program into the page.
//
// Ported from WMPFWorkbench-go native/internal/dynamic/userscript.go: the
// script record {id, name, match, runAt, injectInto, enabled, source}, the match
// rule ("*" or the exact appid), and the sourceURL wrapper
//   (function(){ <source> })();
//   //# sourceURL=<name>.js
// are the reference's. The reference evaluates the script in the top page; here
// injectInto "applet" (the default) runs it inside the applet context
// (iframe[name=appContext]), where wx, getCurrentPages and __wxConfig exist.
//
// The bundle runs in every frame, so a script is identified per execution
// window by (id, config.installId): once per install, also when both the parent
// frame and the applet frame itself see the same applet window.
(() => {
  'use strict';
  const G = typeof globalThis === 'object' && globalThis ? globalThis : window;
  const bus = G.__wmpfBus;
  if (!bus) return { ok: false, error: '__wmpfBus missing: evaluate bus.js first' };
  const emit = bus.emit;
  const errText = bus.errText;
  const conf = (bus.config && bus.config.userscripts) || {};
  const scripts = Array.isArray(conf.scripts) ? conf.scripts : [];
  const installId = String(conf.installId == null ? '' : conf.installId);
  const RUN_AT = ['document_start', 'document_end', 'document_idle'];
  const state = G.__wmpfUserscripts || (G.__wmpfUserscripts = { installed: true, runs: [] });

  function matchScript(script, appid) {
    const patterns = Array.isArray(script.match) && script.match.length ? script.match : ['*'];
    for (let i = 0; i < patterns.length; i++) {
      const pattern = String(patterns[i] == null ? '' : patterns[i]).trim();
      if (pattern === '*' || pattern === appid) return true;
    }
    return false;
  }

  // V8 shows an injected script in DevTools Sources under its sourceURL name.
  function safeSourceURLName(name) {
    const clean = String(name == null ? '' : name).trim().replace(/[\r\n\u0000\u2028\u2029]/g, '_');
    return clean === '' ? 'userscript' : clean;
  }

  function appletWindow(w) {
    try {
      const frame = w.document && (w.document.querySelector('iframe[name=app]') || w.document.querySelector('iframe[name=appContext]'));
      if (frame && frame.contentWindow) return frame.contentWindow;
    } catch (e) {}
    return null;
  }

  function appidOf(w) {
    try {
      const cfg = (w && w.__wxConfig) || {};
      return (cfg.accountInfo && cfg.accountInfo.appId) || cfg.appid || '';
    } catch (e) { return ''; }
  }

  function run(script, exec, viaEval, appid) {
    const source = '(function(){\n' + script.source + '\n})();\n//# sourceURL=' + safeSourceURLName(script.name) + '.js';
    const started = Date.now();
    let ok = true;
    let error = null;
    try {
      if (viaEval) exec.eval(source);
      else (0, eval)(source);
    } catch (e) {
      ok = false;
      error = errText(e);
    }
    const row = {
      id: script.id, name: script.name, appid: appid, inject_into: script.injectInto, run_at: script.runAt,
      ok: ok, error: error, durationMs: Date.now() - started
    };
    state.runs.unshift(row);
    if (state.runs.length > 50) state.runs.length = 50;
    emit('userscript.run', row);
    return ok;
  }

  function whenReady(exec, runAt, fn) {
    let ready = 'complete';
    try { ready = exec.document.readyState; } catch (e) {}
    if (runAt === 'document_end') {
      if (ready !== 'loading') return fn();
      exec.document.addEventListener('DOMContentLoaded', fn, { once: true });
      return;
    }
    if (runAt === 'document_idle') {
      if (ready === 'complete') return fn();
      exec.addEventListener('load', fn, { once: true });
      return;
    }
    fn();
  }

  const applet = appletWindow(G);
  const appid = String(conf.appId || appidOf(applet || G) || '');
  let applied = 0;
  let skipped = 0;
  for (const script of scripts) {
    if (!script || script.enabled === false || !matchScript(script, appid)) { skipped++; continue; }
    const injectInto = script.injectInto === 'page' ? 'page' : 'applet';
    const runAt = RUN_AT.indexOf(script.runAt) !== -1 ? script.runAt : 'document_start';
    const normalized = {
      id: String(script.id == null ? script.name : script.id), name: String(script.name == null ? 'userscript' : script.name),
      source: String(script.source == null ? '' : script.source), injectInto: injectInto, runAt: runAt
    };
    let exec = G;
    let viaEval = false;
    if (injectInto === 'applet') {
      if (applet) { exec = applet; viaEval = true; }
      else if (G.__wxConfig || G.name === 'app' || G.name === 'appContext') exec = G;
      else { skipped++; continue; }
    }
    const done = exec.__wmpfUserscriptsRun || (exec.__wmpfUserscriptsRun = Object.create(null));
    const key = normalized.id + '\n' + installId;
    if (done[key]) { skipped++; continue; }
    done[key] = true;
    whenReady(exec, runAt, () => { run(normalized, exec, viaEval, appid); });
    applied++;
  }
  return { ok: true, applied: applied, skipped: skipped, appid: appid };
})()
;
r.network = // Page-side capture of the network APIs of `wx`: request, downloadFile,
// uploadFile and connectSocket, with url, method, headers, body, status and
// response body. One event per API and phase (start / success / fail / throw),
// plus `wx.socket` for the traffic of each SocketTask.
//
// This hook is the stage below wxapi.js, so the generic wx.* audit still sees
// the same calls.
(() => {
  'use strict';
  const G = typeof globalThis === 'object' && globalThis ? globalThis : window;
  const bus = G.__wmpfBus;
  if (!bus) return { ok: false, error: '__wmpfBus missing: evaluate bus.js first' };
  const emit = bus.emit;
  const safe = bus.safe;
  const errText = bus.errText;
  const STAGE = bus.STAGES.indexOf('__wmpfNetAudit');
  const METHODS = { request: 'GET', downloadFile: 'GET', uploadFile: 'POST', connectSocket: 'GET' };
  const NAMES = Object.keys(METHODS);
  const TASK_EVENTS = { onOpen: 'open', onMessage: 'message', onClose: 'close', onError: 'error' };
  const isFn = v => typeof v === 'function';

  const state = G.__wmpfNetAudit || (G.__wmpfNetAudit = {
    installed: true, version: 1, wx: null, wrappers: Object.create(null), seq: 0
  });
  if (!state.tasks) state.tasks = new WeakSet();
  const watchedTasks = state.tasks;

  function startFields(name, id, opts) {
    const f = {
      request_id: id, phase: 'start', url: opts.url,
      method: String((name === 'request' && opts.method) || METHODS[name]).toUpperCase(),
      headers: safe(opts.header !== undefined ? opts.header : opts.headers)
    };
    if (name === 'uploadFile') {
      f.body = safe(opts.formData);
      f.file_path = opts.filePath;
      f.name = opts.name;
    } else if (name === 'request') {
      f.body = safe(opts.data);
    } else if (name === 'downloadFile') {
      f.file_path = opts.filePath;
    } else if (name === 'connectSocket') {
      f.protocols = safe(opts.protocols);
    }
    return f;
  }

  function doneFields(name, id, phase, res, started) {
    const f = { request_id: id, phase: phase, durationMs: Date.now() - started };
    if (phase === 'fail' || phase === 'throw') {
      f.error = errText(res);
      if (res !== undefined) f.result = safe(res);
      return f;
    }
    if (!res || typeof res !== 'object') {
      f.result = safe(res);
      return f;
    }
    if (res.statusCode != null) f.status = res.statusCode;
    if (res.header !== undefined) f.response_headers = safe(res.header);
    else if (res.headers !== undefined) f.response_headers = safe(res.headers);
    if (res.data !== undefined) f.response_body = safe(res.data);
    if (res.tempFilePath !== undefined) f.file = res.tempFilePath;
    if (res.cookies !== undefined) f.cookies = safe(res.cookies);
    if (typeof res.errMsg === 'string') f.err_msg = res.errMsg;
    return f;
  }

  function makeWrapper(name, fn) {
    const event = 'wx.' + name;
    return function () {
      const args = arguments;
      const opts = (args.length && args[0] && typeof args[0] === 'object' && args[0]) || {};
      const id = 'wxnet-' + (++state.seq) + '-' + Date.now();
      const started = Date.now();
      emit(event, startFields(name, id, opts));
      let callArgs = args;
      if (isFn(opts.success) || isFn(opts.fail)) {
        const copy = Object.assign({}, opts);
        if (isFn(opts.success)) {
          copy.success = function () {
            emit(event, doneFields(name, id, 'success', arguments[0], started));
            return opts.success.apply(opts, arguments);
          };
        }
        if (isFn(opts.fail)) {
          copy.fail = function () {
            emit(event, doneFields(name, id, 'fail', arguments[0], started));
            return opts.fail.apply(opts, arguments);
          };
        }
        callArgs = [copy];
        for (let i = 1; i < args.length; i++) callArgs.push(args[i]);
      }
      let task;
      try {
        task = fn.apply(this, callArgs);
      } catch (e) {
        emit(event, doneFields(name, id, 'throw', e, started));
        throw e;
      }
      if (name === 'connectSocket' && task && typeof task === 'object') watchSocket(id, task);
      return task;
    };
  }

  function watchSocket(id, task) {
    if (watchedTasks.has(task)) return;
    watchedTasks.add(task);
    const report = (event, res, by) => {
      const f = { request_id: id, event: event, result: safe(res) };
      if (event === 'error') f.error = errText(res);
      if (by) f.by = by;
      emit('wx.socket', f);
    };
    for (const method of Object.keys(TASK_EVENTS)) {
      const orig = task[method];
      if (!isFn(orig)) continue;
      bus.assign(task, method, function (handler) {
        const listener = isFn(handler) ? function () {
          report(TASK_EVENTS[method], arguments[0]);
          return handler.apply(this, arguments);
        } : handler;
        return orig.call(this, listener);
      });
    }
    for (const method of ['send', 'close']) {
      const orig = task[method];
      if (!isFn(orig)) continue;
      bus.assign(task, method, function () {
        report(method, arguments[0], 'app');
        return orig.apply(this, arguments);
      });
    }
  }

  function hookWindow() {
    const wx = G.wx;
    if (!wx || (typeof wx !== 'object' && typeof wx !== 'function')) return 0;
    if (state.wx === wx || !bus.claim(G, STAGE, wx)) return 0;
    let count = 0;
    for (const name of NAMES) {
      const fn = wx[name];
      if (!isFn(fn) || state.wrappers[name] === fn) continue;
      const wrapper = makeWrapper(name, fn);
      state.wrappers[name] = wrapper;
      if (bus.assign(wx, name, wrapper)) count++;
    }
    state.wx = wx;
    return count;
  }

  const hooked = hookWindow();
  bus.watch(G, 'network', hookWindow);
  return { ok: true, hooked: hooked, seq: state.seq };
})()
;
r.route = // Route observation of the applet context: navigation calls (navigateTo,
// redirectTo, reLaunch, switchTab, navigateBack), the navigation guard, and
// page-stack changes seen through getCurrentPages().
//
// Ported from WMPFWorkbench-go native/internal/dynamic/route.go: the guard
// state window.__wmpfRouteGuard = {installed, enabled, blocked} and its
// blocked entries {api, args, at} keep the reference shape.
(() => {
  'use strict';
  const G = typeof globalThis === 'object' && globalThis ? globalThis : window;
  const bus = G.__wmpfBus;
  if (!bus) return { ok: false, error: '__wmpfBus missing: evaluate bus.js first' };
  const emit = bus.emit;
  const safe = bus.safe;
  const errText = bus.errText;
  const STAGE = bus.STAGES.indexOf('__wmpfRouteGuard');
  // Guarded APIs (reference list) plus navigateBack, which is only recorded.
  const GUARD = ['navigateTo', 'redirectTo', 'reLaunch', 'switchTab'];
  const NAV = GUARD.concat(['navigateBack']);
  const POLL_MS = 250;
  const isFn = v => typeof v === 'function';

  const state = G.__wmpfRouteGuard || (G.__wmpfRouteGuard = { installed: true, enabled: false, blocked: [] });
  if (!state.wrappers) state.wrappers = Object.create(null);
  const configured = bus.config && bus.config.route;
  if (configured && typeof configured.guard === 'boolean') state.enabled = configured.guard;

  function makeWrapper(name, fn, guarded) {
    return function (args) {
      if (guarded && state.enabled) {
        state.blocked.push({ api: name, args: args || {}, at: Date.now() });
        if (state.blocked.length > 200) state.blocked.length = 200;
        emit('route.blocked', { api: name, url: args && args.url, args: safe(args), at: Date.now() });
        if (args && typeof args.fail === 'function') args.fail({ errMsg: name + ':fail blocked by WMPFWorkbench' });
        return Promise.resolve({ errMsg: name + ':fail blocked by WMPFWorkbench' });
      }
      const started = Date.now();
      const id = 'nav-' + (++state.seq) + '-' + started;
      const a = args && typeof args === 'object' ? args : {};
      emit('route.navigate', { id: id, api: name, url: a.url, delta: a.delta, args: safe(a), capturedAt: started });
      return bus.call(fn, this, arguments, o => {
        emit('route.done', {
          id: id, api: name, outcome: o.outcome, result: o.result === undefined ? undefined : safe(o.result),
          error: o.error == null ? undefined : errText(o.error), capturedAt: started, completedAt: Date.now(),
          durationMs: Date.now() - started
        });
      });
    };
  }

  function pollStack() {
    if (typeof G.getCurrentPages !== 'function') return;
    let pages;
    try { pages = G.getCurrentPages() || []; } catch (e) { return; }
    const stack = [];
    let sig = '';
    for (let i = 0; i < pages.length; i++) {
      const p = pages[i] || {};
      const path = p.route || p.__route__ || '';
      const wid = p.__wxWebviewId__ != null ? Number(p.__wxWebviewId__) : 0;
      let options;
      try { options = safe(p.options) || {}; } catch (e) { options = {}; }
      stack.push({ index: i, route: path, options: options, webview_id: wid, active: i === pages.length - 1 });
      sig += wid + ':' + path + '|';
    }
    if (state.sig === sig) return;
    const first = state.sig === undefined;
    state.sig = sig;
    const top = stack.length ? stack[stack.length - 1] : { route: '', webview_id: 0 };
    emit('route.change', { route: top.route, webview_id: top.webview_id, page_count: stack.length, page_stack: stack, initial: first || undefined });
  }

  function hookWindow() {
    const wx = G.wx;
    if (wx && (typeof wx === 'object' || typeof wx === 'function') && state.wx !== wx && bus.claim(G, STAGE, wx)) {
      for (const name of NAV) {
        const fn = wx[name];
        if (!isFn(fn) || state.wrappers[name] === fn) continue;
        const wrapper = makeWrapper(name, fn, GUARD.indexOf(name) !== -1);
        state.wrappers[name] = wrapper;
        bus.assign(wx, name, wrapper);
      }
      state.wx = wx;
    }
    // getCurrentPages() appears with the base library, so the poll starts when it does.
    if (!state.timer && typeof G.getCurrentPages === 'function') {
      state.seq = state.seq || 0;
      pollStack();
      state.timer = setInterval(pollStack, POLL_MS);
    }
    return 0;
  }

  const hooked = hookWindow();
  bus.watch(G, 'route', hookWindow);
  return { ok: true, hooked: !!state.wx, guard: state.enabled, seq: state.seq };
})()
;
r.wxapi = // Wraps every function on `wx` in this window and records name, args, result,
// error and timestamp for each call: sync, callback-style and promise-style.
// Also audits WeixinJSBridge.invoke (category "bridge"), the chokepoint that
// still sees calls made through references cached before the hook existed.
//
// Ported from WMPFWorkbench-go native/internal/dynamic/wxapi.go. The page-side
// record keeps the reference shape
//   {id, category, api, args, result, error, durationMs, capturedAt}
// in window.__wmpfWxAudit.calls, plus categories and the request enrichment
// (statusCode / responseHeaders / responseBody / completedAt).
//
// The PC adapter shares one WeixinJSBridge object between the AppIndex frame and
// the WAServiceMainContext frame, and its on()/subscribe() are single-slot
// setters: registering a listener here would drop the app's wx.request
// callbacks. State events are therefore observed through subscribeHandler, and
// the bridge is hooked once per object, never per frame.
(() => {
  'use strict';
  const G = typeof globalThis === 'object' && globalThis ? globalThis : window;
  const bus = G.__wmpfBus;
  if (!bus) return { ok: false, error: '__wmpfBus missing: evaluate bus.js first' };
  const emit = bus.emit;
  const safe = bus.safe;
  const errText = bus.errText;
  const slice = Array.prototype.slice;
  const STAGE = bus.STAGES.indexOf('__wmpfWxAudit');
  const MAX_CALLS = 200;
  const DEFAULTS = { api: true, request: true, storage: true, bridge: true, event: true };
  const ON = /^on[A-Z]/;
  const OFF = /^off[A-Z]/;
  const isFn = v => typeof v === 'function';

  const state = G.__wmpfWxAudit || (G.__wmpfWxAudit = {
    installed: true, version: 3, userConfigured: false,
    categories: Object.assign({}, DEFAULTS), calls: [], seq: 0
  });
  if (!state.userConfigured) state.categories = Object.assign({}, DEFAULTS);
  const configured = bus.config && bus.config.categories;
  if (configured) {
    state.categories = Object.assign({}, DEFAULTS, configured);
    state.userConfigured = true;
  }
  if (!state.wrappers) state.wrappers = Object.create(null);
  if (!state.listeners) state.listeners = new WeakMap();
  if (!state.finished) state.finished = new WeakSet();
  const listeners = state.listeners;
  const finished = state.finished;
  const seenBridges = G.__wmpfWxSeenBridges || (G.__wmpfWxSeenBridges = new WeakSet());

  function categorize(name) {
    if (name === 'request') return 'request';
    return /Storage/.test(name) ? 'storage' : 'api';
  }

  function begin(category, api, args, started) {
    if (!state.categories[category]) return null;
    const capturedAt = started == null ? Date.now() : started;
    const rec = {
      id: 'wx-' + (++state.seq) + '-' + capturedAt, category: category, api: api, args: safe(args),
      result: null, error: null, durationMs: null, capturedAt: capturedAt
    };
    state.calls.unshift(rec);
    if (state.calls.length > MAX_CALLS) state.calls.length = MAX_CALLS;
    emit('wx.call', { id: rec.id, category: category, api: api, args: rec.args, capturedAt: capturedAt });
    return rec;
  }

  function end(rec, outcome, result, error) {
    if (!rec || finished.has(rec)) return rec;
    finished.add(rec);
    const completedAt = Date.now();
    rec.outcome = outcome;
    rec.style = rec.style || 'sync';
    rec.durationMs = completedAt - rec.capturedAt;
    rec.completedAt = completedAt;
    if (result !== undefined) rec.result = safe(result);
    if (error !== undefined && error !== null) rec.error = errText(error);
    emit('wx.return', {
      id: rec.id, category: rec.category, api: rec.api, outcome: outcome, style: rec.style,
      result: rec.result, error: rec.error, durationMs: rec.durationMs, capturedAt: rec.capturedAt, completedAt: completedAt
    });
    return rec;
  }

  // A task created by bridge.invoke('createRequestTask') reports its outcome
  // later through subscribeHandler('onRequestTaskStateChange'); merge it into
  // the call that created the task.
  const enrichRequestResult = result => {
    if (!result || typeof result !== 'object') return;
    const taskId = result.requestTaskId;
    if (taskId == null) return;
    const call = state.calls.find(c => c.result && c.result.requestTaskId === taskId);
    if (!call) return;
    call.statusCode = result.statusCode || result.status || call.statusCode;
    call.responseHeaders = safe(result.header || result.headers || call.responseHeaders);
    call.responseBody = result.data !== undefined ? safe(result.data) : call.responseBody;
    call.completedAt = Date.now();
    call.durationMs = call.completedAt - call.capturedAt;
    call.result = Object.assign({}, call.result || {}, safe(result));
    if (call.statusCode != null || result.header || result.headers || result.data !== undefined) {
      emit('wx.update', {
        id: call.id, api: call.api, statusCode: call.statusCode, responseHeaders: call.responseHeaders,
        responseBody: call.responseBody, completedAt: call.completedAt, durationMs: call.durationMs
      });
    }
  };

  const isFail = res => !!(res && typeof res.errMsg === 'string' && /:fail/.test(res.errMsg));

  // App callbacks keep their arguments and their `this` (the options object).
  function callback(rec, kind, orig, owner) {
    return function () {
      const res = arguments[0];
      if (kind === 'success') end(rec, 'success', res);
      else if (kind === 'fail') end(rec, 'fail', undefined, res);
      else end(rec, isFail(res) ? 'fail' : 'success', res, isFail(res) ? res : undefined);
      return orig.apply(owner, arguments);
    };
  }

  // wx.onX(fn): keep the firing of fn visible; remember the wrapper so wx.offX(fn)
  // still removes the app's own listener.
  function listener(api, orig) {
    const wrapped = function () {
      emit('wx.event', { api: api, args: safe(slice.call(arguments)), capturedAt: Date.now() });
      return orig.apply(this, arguments);
    };
    const list = listeners.get(orig);
    if (list) list.push(wrapped); else listeners.set(orig, [wrapped]);
    return wrapped;
  }

  // Returns the arguments to pass on and marks rec.style / rec.off.
  function decorate(rec, name, isOn, isOff, args) {
    const first = args[0];
    if (isOff) {
      // off* takes the app's original function: hand over its wrapper(s).
      const mapped = args.map(a => listeners.get(a));
      if (!mapped.some(Boolean)) return args;
      const copy = args.slice();
      for (let i = 0; i < mapped.length; i++) if (mapped[i]) copy[i] = mapped[i][mapped[i].length - 1];
      rec.off = mapped;
      return copy;
    }
    if (isFn(first)) {
      if (isOn && state.categories.event) {
        rec.style = 'event';
        return [listener('wx.' + name, first)].concat(slice.call(args, 1));
      }
      return args;
    }
    if (!first || typeof first !== 'object' || !(isFn(first.success) || isFn(first.fail) || isFn(first.complete))) return args;
    const opts = Object.assign({}, first);
    if (isFn(first.success)) opts.success = callback(rec, 'success', first.success, first);
    if (isFn(first.fail)) opts.fail = callback(rec, 'fail', first.fail, first);
    if (isFn(first.complete)) opts.complete = callback(rec, 'complete', first.complete, first);
    rec.style = 'callback';
    return [opts].concat(slice.call(args, 1));
  }

  // The same function registered N times has N wrappers; off(fn) must remove all.
  function releaseRemaining(self, fn, callArgs, mapped) {
    const count = Math.max.apply(null, mapped.map(m => (m || []).length));
    for (let k = 0; k + 1 < count; k++) {
      const again = callArgs.slice();
      for (let i = 0; i < mapped.length; i++) if (mapped[i] && mapped[i][k]) again[i] = mapped[i][k];
      try { fn.apply(self, again); } catch (e) {}
    }
  }

  function makeWrapper(name, fn) {
    const api = 'wx.' + name;
    const category = categorize(name);
    const isOn = ON.test(name);
    const isOff = OFF.test(name);
    return function () {
      const args = slice.call(arguments);
      const rec = begin(category, api, args);
      if (!rec) return fn.apply(this, args);
      let callArgs = args;
      try { callArgs = decorate(rec, name, isOn, isOff, args); } catch (e) { callArgs = args; }
      let ret;
      try {
        ret = fn.apply(this, callArgs);
        if (rec.off) releaseRemaining(this, fn, callArgs, rec.off);
      } catch (e) {
        end(rec, 'throw', undefined, e);
        throw e;
      }
      if (rec.style !== 'callback' && ret && typeof ret.then === 'function') {
        rec.style = 'promise';
        observePromise(rec, ret);
      } else if (rec.style !== 'callback') {
        end(rec, 'return', ret);
      }
      // callback style: the wrapped callbacks complete the record.
      return ret;
    };
  }

  // Observe a promise without swallowing the app's unhandled rejection: the
  // rejection is re-thrown on a derived promise so the runtime still reports it.
  function observePromise(rec, promise) {
    try {
      promise.then(v => end(rec, 'resolve', v)).then(undefined, e => { end(rec, 'reject', undefined, e); throw e; });
    } catch (e) { end(rec, 'return', undefined); }
  }

  // Function-valued own and inherited data properties (accessors skipped: their
  // value may be created per access and must not be frozen).
  function functionProps(wx) {
    const names = [];
    const seen = new Set();
    // Stop before the chain's root: an object from another realm has another
    // Object.prototype, and a callable wx adds Function.prototype.
    for (let o = wx; o; o = Object.getPrototypeOf(o)) {
      if (Object.getPrototypeOf(o) === null || (typeof wx === 'function' && o !== wx)) break;
      for (const name of Object.getOwnPropertyNames(o)) {
        if (seen.has(name)) continue;
        seen.add(name);
        const d = Object.getOwnPropertyDescriptor(o, name);
        if (d && isFn(d.value)) names.push(name);
      }
    }
    return names;
  }

  // Runs on every check: wraps the functions that appeared since the last run
  // (a replaced `wx`, an API defined or reassigned later).
  function hookWx(wx) {
    const failed = [];
    let count = 0;
    for (const name of functionProps(wx)) {
      let cur;
      try { cur = wx[name]; } catch (e) { continue; }
      if (!isFn(cur) || state.wrappers[name] === cur) continue;
      const wrapper = makeWrapper(name, cur);
      state.wrappers[name] = wrapper;
      if (bus.assign(wx, name, wrapper)) count++; else failed.push(name);
    }
    state.wx = wx;
    if (failed.length && typeof Proxy === 'function' && !state.proxied) {
      // Non-writable, non-configurable APIs: route every access through a proxy
      // that answers with the wrappers.
      try {
        const overrides = state.wrappers;
        const proxied = new Proxy(wx, {
          get(target, prop) {
            if (Object.prototype.hasOwnProperty.call(overrides, prop)) {
              // A non-configurable property the page will not let go must still
              // be answered with its own value: a proxy may not report another
              // one for it (TypeError otherwise).
              if (proxyMayAnswer(target, prop)) return overrides[prop];
            }
            const val = Reflect.get(target, prop, target);
            // A function of a non-configurable property must be returned as it is.
            return typeof val === 'function' && proxyMayAnswer(target, prop) ? val.bind(target) : val;
          }
        });
        state.proxied = true;
        state.wx = proxied;
        if (!bus.assign(G, 'wx', proxied)) state.wx = wx;
      } catch (e) {}
    }
    // Wrapped directly, or answered by the proxy (a non-configurable property cannot be).
    return count + (state.proxied && state.wx !== wx ? failed.filter(name => proxyMayAnswer(wx, name)).length : 0);
  }

  // Whether a proxy get trap may answer `name` with another value: never for a
  // non-configurable property that is not writable (proxy invariant).
  function proxyMayAnswer(target, name) {
    const d = Object.getOwnPropertyDescriptor(target, name);
    return !d || d.configurable || (Object.prototype.hasOwnProperty.call(d, 'value') && d.writable);
  }

  function hookBridge(bridge) {
    if (bridge.__wmpfAuditHook || seenBridges.has(bridge)) return 0;
    let hooked = 0;
    if (isFn(bridge.invoke)) {
      const original = bridge.invoke.bind(bridge);
      const hookedInvoke = function (name, args, callback, ...rest) {
        const started = Date.now();
        const wrapped = function (result) {
          const rec = begin('bridge', name, args, started);
          end(rec, 'callback', result);
          enrichRequestResult(result);
          if (typeof callback === 'function') return callback.apply(this, arguments);
        };
        return original(name, args, wrapped, ...rest);
      };
      if (bus.assign(bridge, 'invoke', hookedInvoke)) hooked++;
    }
    if (isFn(bridge.subscribeHandler)) {
      const originalSub = bridge.subscribeHandler.bind(bridge);
      const hookedSub = function (name, data, ...rest) {
        if (name === 'onRequestTaskStateChange') {
          try { enrichRequestResult(data); } catch (e) {}
        }
        return originalSub(name, data, ...rest);
      };
      if (bus.assign(bridge, 'subscribeHandler', hookedSub)) hooked++;
    }
    if (!hooked) return 0;
    try { bridge.__wmpfAuditHook = true; } catch (e) {}
    seenBridges.add(bridge);
    return hooked;
  }

  function hookWindow() {
    let n = 0;
    const wx = G.wx;
    if (wx && (typeof wx === 'object' || typeof wx === 'function') && bus.claim(G, STAGE, wx)) n += hookWx(wx);
    const bridge = G.WeixinJSBridge;
    if (bridge && typeof bridge === 'object') n += hookBridge(bridge);
    return n;
  }

  const hooked = hookWindow();
  bus.watch(G, 'wxapi', hookWindow);
  return { ok: true, hooked: hooked, categories: state.categories, seq: state.seq };
})()
;
r.frame = r.bus.frame;
r.bus.emit('hook.install', { frame: r.frame, platform: r.platform, userscript: r.userscript, route: r.route, console: r.console, network: r.network, wxapi: r.wxapi });
return r;
})()
//# sourceURL=wmpf-instrument-hooks.js