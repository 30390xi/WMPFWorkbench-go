// Port of WMPFWorkbench-go native/internal/dynamic/wxapi.go (Apache-2.0).
// Changes for the Linux runtime: wx and WeixinJSBridge live in the applet's
// app-service frame (iframe[name=app]; appContext on the Windows runtime),
// not in the top document the root Runtime.evaluate runs in, so the audit
// hook and every replay take that frame by name first and keep the
// reference's walk of every iframe as the fallback. The recorded state stays
// on the top window, where wxapi.list reads it.
package dynamic

import (
	"context"
	"strconv"
	"time"
)

// wxAPISource audits wx.request/storage/WeixinJSBridge calls in-page.
// The PC adapter (WAPCAdapterAppIndex.js) shares a single WeixinJSBridge object
// between the top AppIndex frame and the WAServiceMainContext frame, and its
// on()/subscribe() handlers are single-slot setters (p[event] = cb). Calling
// bridge.on('onRequestTaskStateChange', ...) here overwrites WAServiceMainContext's
// listener and drops every wx.request callback. Observe state events passively
// via subscribeHandler instead, and deduplicate hooks by bridge object identity.
const wxAPISource = `(() => {
` + appServiceJS + `
  const state = window.__wmpfWxAudit || (window.__wmpfWxAudit = {installed:true, version:2, userConfigured:false, categories:{request:true, storage:true, bridge:true}, calls:[], seq:0});
  if (!state.version || !state.userConfigured) {
    state.version = 2;
    state.categories = {request:true, storage:true, bridge:true};
  }
  const seen = window.__wmpfWxSeen || (window.__wmpfWxSeen = new WeakSet());
  const seenBridges = window.__wmpfWxSeenBridges || (window.__wmpfWxSeenBridges = new WeakSet());
  const record = (category, api, args, result, error, durationMs) => {
    if (!state.categories[category]) return;
    state.calls.unshift({id:'wx-'+(++state.seq)+'-'+Date.now(), category:category, api:api, args:args||{}, result:result||null, error:error||null, durationMs:durationMs==null?null:durationMs, capturedAt:Date.now()});
    if (state.calls.length > 200) state.calls.length = 200;
  };
  const enrichRequestResult = result => {
    if (!result || typeof result !== 'object') return;
    const taskId = result.requestTaskId;
    if (taskId == null) return;
    const call = state.calls.find(c => c.result && c.result.requestTaskId === taskId);
    if (!call) return;
    call.statusCode = result.statusCode || result.status || call.statusCode;
    call.responseHeaders = result.header || result.headers || call.responseHeaders;
    call.responseBody = result.data !== undefined ? result.data : call.responseBody;
    call.completedAt = Date.now();
    call.durationMs = call.completedAt - call.capturedAt;
    call.result = Object.assign({}, call.result || {}, result);
    const tasks = window.__wmpfWxReplayTasks;
    if (tasks && tasks[String(taskId)]) {
      const rid = tasks[String(taskId)];
      delete tasks[String(taskId)];
      const results = window.__wmpfWxReplayResults || (window.__wmpfWxReplayResults = {});
      results[rid] = {ok:true, result:result};
    }
  };
  const install = w => {
    try {
      if (!w || seen.has(w)) return false;
      const wx = w.wx;
      const bridge = w.WeixinJSBridge;
      if (!wx && !bridge) return false;
      seen.add(w);
      if (wx && typeof wx.request === 'function') {
        const original = wx.request.bind(wx);
        wx.request = function(args) {
          const started = Date.now();
          const wrapped = Object.assign({}, args, {success:function(res){record('request','wx.request',args,res,null,Date.now()-started); if(args&&args.success)args.success(res);}, fail:function(err){record('request','wx.request',args,null,String(err),Date.now()-started); if(args&&args.fail)args.fail(err);}});
          return original(wrapped);
        };
      }
      if (wx) {
        for (const name of ['getStorage','setStorage','removeStorage','clearStorage']) {
          if (typeof wx[name] !== 'function') continue;
          const original = wx[name].bind(wx);
          wx[name] = function(args) { const started = Date.now(); const result = original(args); record('storage','wx.'+name,args,result,null,Date.now()-started); return result; };
        }
      }
      if (bridge && !seenBridges.has(bridge)) {
        seenBridges.add(bridge);
        if (typeof bridge.invoke === 'function') {
          const original = bridge.invoke.bind(bridge);
          bridge.invoke = function(name, args, callback, ...rest) {
            const started = Date.now();
            const wrapped = function(result) {
              record('bridge', name, args, result, null, Date.now() - started);
              enrichRequestResult(result);
              if (typeof callback === 'function') return callback.apply(this, arguments);
            };
            return original(name, args, wrapped, ...rest);
          };
        }
        if (typeof bridge.subscribeHandler === 'function') {
          const originalSub = bridge.subscribeHandler.bind(bridge);
          bridge.subscribeHandler = function(name, data, ...rest) {
            if (name === 'onRequestTaskStateChange') {
              try { enrichRequestResult(data); } catch (e) {}
            }
            return originalSub(name, data, ...rest);
          };
        }
      }
      return true;
    } catch (e) { return false; }
  };
` + visitJS + `  visit(window);
  return true;
})();`

func (m *Manager) WxapiCapture(ctx context.Context, args map[string]any) (any, error) {
	if _, err := m.AddScript(ctx, wxAPISource); err != nil {
		return nil, err
	}
	if _, err := m.Eval(ctx, wxAPISource); err != nil {
		return nil, err
	}
	expr := "(function(){const c=window.__wmpfWxAudit.categories;"
	hasSetting := false
	for _, key := range []string{"request", "storage", "bridge"} {
		if raw, ok := args[key]; ok {
			value, _ := raw.(bool)
			expr += "c[" + jsString(key) + "]=" + strconv.FormatBool(value) + ";"
			hasSetting = true
		}
	}
	if hasSetting {
		expr += "window.__wmpfWxAudit.userConfigured=true;"
	}
	expr += "return c;})()"
	value, err := m.Eval(ctx, expr)
	if err != nil {
		return nil, err
	}
	return map[string]any{"categories": value}, nil
}

func (m *Manager) WxapiList(ctx context.Context, category string) (any, error) {
	if _, err := m.AddScript(ctx, wxAPISource); err == nil {
		_, _ = m.Eval(ctx, wxAPISource)
	}
	expr := "window.__wmpfWxAudit && window.__wmpfWxAudit.calls ? window.__wmpfWxAudit.calls : []"
	if category != "" {
		expr = "(window.__wmpfWxAudit && window.__wmpfWxAudit.calls || []).filter(c=>c.category===" + jsString(category) + ")"
	}
	value, err := m.Eval(ctx, expr)
	if err != nil {
		return nil, err
	}
	return map[string]any{"calls": value}, nil
}

// wxReplayExpr is the JS that submits one replayed wx or bridge call: it
// evaluates to true when the page took the call, and the outcome then lands in
// window.__wmpfWxReplayResults[reqID]. A createRequestTask replay stores its
// request task under reqID in window.__wmpfWxReplayTasks until its state
// event arrives and enrichRequestResult moves the result to the results map.
func wxReplayExpr(api, name, reqID string, data map[string]any) string {
	head := "(() => { " + appServiceJS + "const id=" + jsString(reqID) + "; const map=window.__wmpfWxReplayResults||(window.__wmpfWxReplayResults={}); delete map[id]; "
	bridge := locateJS("bridge", "w.WeixinJSBridge&&typeof w.WeixinJSBridge.invoke==='function'", "w.WeixinJSBridge")
	switch api {
	case "wx.request", "request":
		wx := locateJS("wx", "w.wx&&typeof w.wx.request==='function'", "w.wx")
		return head + wx + " if(!wx)return false; wx.request(Object.assign(" + jsObject(data) + ",{success:r=>map[id]={ok:true,result:r},fail:e=>map[id]={ok:false,error:String(e&&e.errMsg||e)}}));return true; })()"
	case "createRequestTask":
		return head + "const tasks=window.__wmpfWxReplayTasks||(window.__wmpfWxReplayTasks={}); " + bridge +
			" if(!bridge)return false; bridge.invoke('createRequestTask'," + jsObject(data) + ",r=>{if(r&&r.requestTaskId!=null){tasks[String(r.requestTaskId)]=id;}else{map[id]={ok:true,result:r};}});return true; })()"
	default:
		return head + bridge + " if(!bridge)return false; bridge.invoke(" + jsString(name) + "," + jsObject(data) + ",r=>map[id]={ok:true,result:r});return true; })()"
	}
}

func (m *Manager) WxapiReplay(ctx context.Context, args map[string]any) (any, error) {
	api, err := requireString(args, "api")
	if err != nil {
		return nil, err
	}
	data := objectArgs(args)
	delete(data, "api")
	delete(data, "session_id")
	if nested, ok := args["data"].(map[string]any); ok {
		data = objectArgs(nested)
	}
	name, _ := args["name"].(string)
	if name == "" {
		name = api
	}
	reqID := newID("wxrep")
	value, err := m.Eval(ctx, wxReplayExpr(api, name, reqID, data))
	if err != nil || value != true {
		return map[string]any{"submitted": false, "api": api, "request": data}, err
	}
	poll := pollExpr("__wmpfWxReplayResults", reqID)
	for range 40 {
		state, err := m.Eval(ctx, poll)
		if err == nil && state != nil {
			return map[string]any{"submitted": true, "api": api, "request": data, "response": state}, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, _ = m.Eval(ctx, "(() => { const id="+jsString(reqID)+"; if(window.__wmpfWxReplayResults) delete window.__wmpfWxReplayResults[id]; const t=window.__wmpfWxReplayTasks; if(t){for(const k of Object.keys(t)){if(t[k]===id)delete t[k];}} })()")
	return map[string]any{"submitted": true, "api": api, "request": data, "response": map[string]any{"ok": false, "error": "等待重放结果超时"}}, nil
}

func (m *Manager) WxapiDelete(ctx context.Context, ids []string) (any, error) {
	if len(ids) == 0 {
		return map[string]any{"deleted": 0}, nil
	}
	expr := "(function(){const ids=" + jsObject(ids) + ";const a=window.__wmpfWxAudit;if(!a||!Array.isArray(a.calls))return {before:0,remaining:0};const before=a.calls.length;a.calls=a.calls.filter(c=>!ids.includes(c.id));return {before:before,remaining:a.calls.length};})()"
	value, err := m.Eval(ctx, expr)
	if err != nil {
		return nil, err
	}
	return map[string]any{"result": value}, nil
}
