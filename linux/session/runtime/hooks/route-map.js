// Route map: every page of __wxConfig.pages plus every sub-package page, read
// from the current window and from each same-origin frame below it. The page
// collection is the reference routeListExpr (WMPFWorkbench-go
// native/internal/dynamic/route.go); the route category is assigned by the
// driver, as it is by the reference's Go code. The page stack and the guard
// state are read alongside.
(() => {
  const results = [];
  const visit = w => {
    try {
      const cfg = w && w.__wxConfig;
      if (cfg) {
        const appid = cfg.accountInfo && cfg.accountInfo.appId || cfg.appid || '';
        const add = path => { if (path && typeof path === 'string') results.push({appid:appid, path:path, category:''}); };
        (cfg.pages || []).forEach(add);
        (cfg.subPackages || cfg.subpackages || []).forEach(p => {
          const root = (p && p.root || '').replace(/\/$/, '');
          (p && p.pages || []).forEach(page => add(root + '/' + page));
        });
      }
    } catch (e) {}
    try {
      const frames = w && w.document ? w.document.querySelectorAll('iframe') : [];
      for (const frame of frames) visit(frame.contentWindow);
    } catch (e) {}
  };
  visit(window);
  const unique = {};
  results.forEach(r => unique[r.path] = r);
  let cfg = {};
  try { cfg = window.__wxConfig || {}; } catch (e) {}
  const stack = [];
  try {
    if (typeof getCurrentPages === 'function') {
      for (const p of (getCurrentPages() || [])) {
        stack.push({
          index: stack.length,
          route: (p && (p.route || p.__route__)) || '',
          options: (p && p.options) || {},
          webview_id: p && p.__wxWebviewId__ != null ? Number(p.__wxWebviewId__) : 0,
          active: false
        });
      }
    }
  } catch (e) {}
  if (stack.length) stack[stack.length - 1].active = true;
  const guard = window.__wmpfRouteGuard;
  return {
    appid: (cfg.accountInfo && cfg.accountInfo.appId) || cfg.appid || '',
    entry_page_path: cfg.entryPagePath || '',
    renderer: cfg.renderer || '',
    routes: Object.keys(unique).sort().map(k => unique[k]),
    page_stack: stack,
    guard: !!(guard && guard.enabled),
    blocked: guard && Array.isArray(guard.blocked) ? guard.blocked.length : 0
  };
})()
