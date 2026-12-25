// Port of WMPFWorkbench-go native/internal/dynamic/cloud.go (Apache-2.0).
// Changes for the Linux runtime: wx.cloud lives in the applet's app-service
// frame (iframe[name=app]; appContext on the Windows runtime), not in the top
// document the root Runtime.evaluate runs in, so the audit hook and the replay
// take that frame by name first and keep the reference's walk of every iframe
// as the fallback. The recorded state stays on the top window, where
// cloud_capture.list reads it.
package dynamic

import (
	"context"
	"time"
)

const cloudAuditSource = `(() => {
` + appServiceJS + `
  const state = window.__wmpfCloudAudit || (window.__wmpfCloudAudit = {installed:true, calls:[], seq:0});
  const seen = window.__wmpfCloudSeen || (window.__wmpfCloudSeen = new WeakSet());
  const install = w => {
    try {
      if (!w || seen.has(w)) return false;
      const cloud = w.wx && w.wx.cloud;
      if (!cloud || typeof cloud.callFunction !== 'function') return false;
      seen.add(w);
      const original = cloud.callFunction.bind(cloud);
      cloud.callFunction = function(args) {
        const id = 'cloud-' + (++state.seq) + '-' + Date.now();
        const started = Date.now();
        const record = {id:id, name:(args && args.name) || '', args:(args && args.data) || {}, capturedAt:started};
        return original(args).then(result => {
          record.result = result && result.result !== undefined ? result.result : result;
          record.error = null;
          record.durationMs = Date.now() - started;
          state.calls.unshift(record);
          if (state.calls.length > 200) state.calls.length = 200;
          return result;
        }).catch(error => {
          record.result = null;
          record.error = String(error && error.message || error);
          record.durationMs = Date.now() - started;
          state.calls.unshift(record);
          if (state.calls.length > 200) state.calls.length = 200;
          throw error;
        });
      };
      return true;
    } catch (e) { return false; }
  };
` + visitJS + `  visit(window);
  return state.calls !== undefined;
})();`

func (m *Manager) CloudInstall(ctx context.Context) (any, error) {
	if _, err := m.AddScript(ctx, cloudAuditSource); err != nil {
		return nil, err
	}
	value, err := m.Eval(ctx, cloudAuditSource)
	if err != nil {
		return nil, err
	}
	return map[string]any{"installed": value == true}, nil
}

func (m *Manager) CloudList(ctx context.Context) (any, error) {
	_, _ = m.CloudInstall(ctx)
	value, err := m.Eval(ctx, "window.__wmpfCloudAudit && window.__wmpfCloudAudit.calls ? window.__wmpfCloudAudit.calls : []")
	if err != nil {
		return nil, err
	}
	return map[string]any{"calls": value}, nil
}

// cloudReplayExpr is the JS that submits one replayed cloud function call: it
// evaluates to true when the page took the call, and the outcome then lands in
// window.__wmpfCloudReplayResults[reqID].
func cloudReplayExpr(name, reqID string, data map[string]any) string {
	return "(() => { " + appServiceJS + "const id=" + jsString(reqID) + "; const map=window.__wmpfCloudReplayResults||(window.__wmpfCloudReplayResults={}); delete map[id]; " +
		locateJS("cloud", "w.wx&&w.wx.cloud&&typeof w.wx.cloud.callFunction==='function'", "w.wx.cloud") +
		" if(!cloud)return false; const p=cloud.callFunction({name:" + jsString(name) + ",data:" + jsObject(data) + "}); p.then(r=>{map[id]={ok:true,result:r};}).catch(e=>{map[id]={ok:false,error:String(e&&e.message||e)};}); return true; })()"
}

func (m *Manager) CloudReplay(ctx context.Context, args map[string]any) (any, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return nil, err
	}
	data := objectArgs(args)
	delete(data, "name")
	delete(data, "session_id")
	if nested, ok := args["data"].(map[string]any); ok {
		data = objectArgs(nested)
	}
	reqID := newID("cloud")
	value, err := m.Eval(ctx, cloudReplayExpr(name, reqID, data))
	if err != nil || value != true {
		return map[string]any{"submitted": false, "name": name, "request": data}, err
	}
	poll := pollExpr("__wmpfCloudReplayResults", reqID)
	for range 40 {
		state, err := m.Eval(ctx, poll)
		if err == nil && state != nil {
			return map[string]any{"submitted": true, "name": name, "request": data, "response": state}, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, _ = m.Eval(ctx, "(() => { if(window.__wmpfCloudReplayResults) delete window.__wmpfCloudReplayResults["+jsString(reqID)+"]; })()")
	return map[string]any{"submitted": true, "name": name, "request": data, "response": map[string]any{"ok": false, "error": "等待重放结果超时"}}, nil
}

func (m *Manager) CloudDelete(ctx context.Context, ids []string) (any, error) {
	if len(ids) == 0 {
		return map[string]any{"deleted": 0}, nil
	}
	expr := "(function(){const ids=" + jsObject(ids) + ";const a=window.__wmpfCloudAudit;if(!a||!Array.isArray(a.calls))return {before:0,remaining:0};const before=a.calls.length;a.calls=a.calls.filter(c=>!ids.includes(c.id));return {before:before,remaining:a.calls.length};})()"
	value, err := m.Eval(ctx, expr)
	if err != nil {
		return nil, err
	}
	return map[string]any{"result": value}, nil
}
