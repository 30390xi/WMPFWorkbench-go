//go:build unix

package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"wmpf-lab/session"
	"wmpf-lab/session/mcpserver"
)

// launchInfo carries two-hop metadata from launch() back to Launch().
type launchInfo struct {
	RequestedAppID      string
	LaunchMode          string
	ListingState        string
	ListingReason       string
	BridgeAppID         string
	BridgeHidden        bool
	BridgeClosed        bool
	RequestedHideWindow bool
	HideWindow          bool
	TwoHopStage         string
	TwoHopFailure       map[string]any
}

const (
	twoHopJumpWindow       = 12 * time.Second
	twoHopJumpPollEvery    = 400 * time.Millisecond
	twoHopJumpPollTimeout  = 3 * time.Second
	twoHopJumpMaxPollErr   = 3
	twoHopActiveWaitWindow = 60 * time.Second
	twoHopActivePollEvery  = 250 * time.Millisecond
)

// armJumpTarget writes the target AppID to the file named by WMPF_JUMP_TARGET.
// libwmpf_jump.so reads it for every JsApiNavigateToMiniProgram call while the
// file exists; absent, it leaves navigateToMiniProgram unchanged.
func (r *Runtime) armJumpTarget(path, target string) error {
	if path == "" || !validAppID(target) {
		return errors.New("invalid jump target")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(target), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (r *Runtime) disarmJumpTarget(path string) {
	if path != "" {
		_ = os.Remove(path)
		_ = os.Remove(path + ".tmp")
	}
}

func validAppID(id string) bool {
	if len(id) != 18 || !strings.HasPrefix(id, "wx") {
		return false
	}
	for _, c := range id[2:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func jsString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

// twoHopDiag records every observable step of a two-hop launch.
type twoHopDiag struct {
	mu        sync.Mutex
	started   time.Time
	SessionID string
	HostID    string
	Target    string
	Launcher  string
	steps     []map[string]any
}

func newTwoHopDiag(sid, hostID, target, launcher string) *twoHopDiag {
	return &twoHopDiag{started: time.Now(), SessionID: sid, HostID: hostID, Target: target, Launcher: launcher}
}

func (d *twoHopDiag) note(stage string, kv map[string]any) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	step := map[string]any{"stage": stage, "t_ms": time.Since(d.started).Milliseconds()}
	for k, v := range kv {
		step[k] = v
	}
	d.steps = append(d.steps, step)
}

func (d *twoHopDiag) payload() map[string]any {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	steps := make([]map[string]any, len(d.steps))
	copy(steps, d.steps)
	return map[string]any{
		"session_id": d.SessionID,
		"host_id":    d.HostID,
		"target":     d.Target,
		"launcher":   d.Launcher,
		"elapsed_ms": time.Since(d.started).Milliseconds(),
		"steps":      steps,
	}
}

func (d *twoHopDiag) write(workDir string) string {
	if d == nil || workDir == "" {
		return ""
	}
	dir := filepath.Join(workDir, "observation")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	raw, err := json.MarshalIndent(d.payload(), "", "  ")
	if err != nil {
		return ""
	}
	final := filepath.Join(dir, "twohop_failure.json")
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return ""
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return ""
	}
	return final
}

// twoHopTriggerExpr fires navigateToMiniProgram once and records the outcome on
// the frame that owns the bridge. Ported verbatim from the Windows workbench.
const twoHopTriggerExpr = `(() => {
  const target = __WMPF_TARGET__;
  const frames = [window, ...Array.from(document.querySelectorAll('iframe')).map(f => f.contentWindow).filter(Boolean)];
  for (let i = 0; i < frames.length; i++) {
    const w = frames[i];
    let b = null, api = '';
    try {
      if (w.WeixinJSBridge && typeof w.WeixinJSBridge.invoke === 'function') { b = w.WeixinJSBridge; api = 'WeixinJSBridge.invoke'; }
      else if (w.wx && typeof w.wx.invoke === 'function') { b = w.wx; api = 'wx.invoke'; }
    } catch (e) {}
    if (!b) continue;
    const st = { target: target, api: api, frame: i, state: 'invoked', callback: false, ok: false,
      errMsg: '', exception: '', timerFired: false, hasWxNavigate: false, t0: Date.now(), tCallback: 0 };
    try { st.hasWxNavigate = !!(w.wx && typeof w.wx.navigateToMiniProgram === 'function'); } catch (e) {}
    try { w.__wmpfTwoHop = st; } catch (e) {}
    const done = (ok, msg) => {
      if (st.callback) return;
      st.callback = true; st.ok = !!ok; st.state = ok ? 'success' : 'fail';
      st.errMsg = msg || ''; st.tCallback = Date.now();
    };
    try {
      b.invoke('navigateToMiniProgram', { appId: target, envVersion: 'release' },
        res => done(!res || !res.errMsg || res.errMsg.indexOf(':ok') !== -1, (res && res.errMsg) || ''),
        () => done(false, 'invoke_error_callback'));
      try {
        setTimeout(() => {
          st.timerFired = true;
          if (!st.callback) { st.state = 'no_callback'; st.tCallback = Date.now(); }
        }, 8000);
      } catch (e) {}
    } catch (e) {
      st.exception = String(e); st.callback = true; st.state = 'exception'; st.tCallback = Date.now();
    }
    return { ok: true, target: target, api: api, frame: i, hasWxNavigate: st.hasWxNavigate };
  }
  return { ok: false, target: target, error: 'no_frame_with_bridge', frames: frames.length };
})()`

const twoHopPollExpr = `(() => {
  const frames = [window, ...Array.from(document.querySelectorAll('iframe')).map(f => f.contentWindow).filter(Boolean)];
  for (const w of frames) {
    try { if (w.__wmpfTwoHop) return w.__wmpfTwoHop; } catch (e) {}
  }
  return null;
})()`

// twoHopActiveProbeExpr reads the AppIDs of the top frame and every iframe.
// It is the Linux counterpart of the session active_appid tracking on Windows.
const twoHopActiveProbeExpr = `(() => {
  const ids = [];
  const add = w => { try { const id = w && w.__wxConfig && w.__wxConfig.accountInfo && w.__wxConfig.accountInfo.appId; if (id) ids.push(String(id)); } catch (e) {} };
  add(window);
  try { for (const f of document.querySelectorAll('iframe')) { let w = null; try { w = f.contentWindow; } catch (e) {} add(w); } } catch (e) {}
  return ids;
})()`

func evalAppIDs(value any) []string {
	switch v := value.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return v
	case string:
		return []string{v}
	}
	return nil
}

func (r *Runtime) triggerJump(ctx context.Context, target string, diag *twoHopDiag) error {
	trigger := strings.ReplaceAll(twoHopTriggerExpr, "__WMPF_TARGET__", jsString(target))
	var evaluation mcpserver.Evaluation
	var err error
	var value map[string]any
	attempts := 0
	// The bridge page can report debug readiness before its frame script has
	// installed WeixinJSBridge. Retry until the frame exposes the bridge.
	for {
		attempts++
		evaluation, err = r.evaluate(ctx, trigger, false)
		if err == nil {
			value, _ = evaluation.Value.(map[string]any)
			if value != nil {
				if ok, _ := value["ok"].(bool); ok {
					break
				}
				if detail, _ := value["error"].(string); detail != "no_frame_with_bridge" {
					diag.note("jump.trigger", value)
					return fmt.Errorf("直接 navigateToMiniProgram 触发失败：%s", detail)
				}
			}
		}
		if ctx.Err() != nil {
			diag.note("jump.trigger_error", map[string]any{"error": ctx.Err().Error(), "attempts": attempts})
			return fmt.Errorf("直接 navigateToMiniProgram 触发失败：%w", ctx.Err())
		}
		if attempts >= 50 {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("直接 navigateToMiniProgram 触发失败：%w", ctx.Err())
		case <-time.After(300 * time.Millisecond):
		}
	}
	if err != nil {
		diag.note("jump.trigger_error", map[string]any{"error": err.Error(), "attempts": attempts})
		return fmt.Errorf("直接 navigateToMiniProgram 触发失败：%w", err)
	}
	if value == nil {
		diag.note("jump.trigger_bad_payload", map[string]any{"value": evaluation.Value, "attempts": attempts})
		return errors.New("直接 navigateToMiniProgram 触发失败：响应无法解析")
	}
	if ok, _ := value["ok"].(bool); !ok {
		diag.note("jump.trigger", value)
		detail, _ := value["error"].(string)
		if detail == "" {
			detail = "未找到可用的 WeixinJSBridge/wx.invoke"
		}
		return fmt.Errorf("直接 navigateToMiniProgram 触发失败：%s", detail)
	}
	value["attempts"] = attempts
	diag.note("jump.trigger", value)
	deadline := time.Now().Add(twoHopJumpWindow)
	polls, consecutiveErrors := 0, 0
	var lastState map[string]any
	for {
		if err := ctx.Err(); err != nil {
			diag.note("jump.ctx_done", map[string]any{"error": err.Error(), "polls": polls})
			return fmt.Errorf("直接 navigateToMiniProgram 等待回调被取消：%w", err)
		}
		pollCtx, cancel := context.WithTimeout(ctx, twoHopJumpPollTimeout)
		evaluation, pollErr := r.evaluate(pollCtx, twoHopPollExpr, false)
		cancel()
		polls++
		if pollErr != nil {
			consecutiveErrors++
			diag.note("jump.poll_error", map[string]any{"error": pollErr.Error(), "consecutive": consecutiveErrors, "polls": polls})
			if strings.Contains(pollErr.Error(), "closed") {
				return fmt.Errorf("直接 navigateToMiniProgram 回调探测失败（CDP 通道已关闭）：%w", pollErr)
			}
			if consecutiveErrors >= twoHopJumpMaxPollErr {
				return fmt.Errorf("直接 navigateToMiniProgram 回调探测失败（CDP 通道无响应）：%w", pollErr)
			}
		} else {
			consecutiveErrors = 0
			state, _ := evaluation.Value.(map[string]any)
			if state == nil {
				diag.note("jump.poll_missing_state", map[string]any{"polls": polls})
			} else {
				lastState = state
				diag.note("jump.poll", state)
				if called, _ := state["callback"].(bool); called {
					if success, _ := state["ok"].(bool); success {
						return nil
					}
					msg, _ := state["errMsg"].(string)
					if msg == "" {
						msg, _ = state["state"].(string)
					}
					return fmt.Errorf("直接 navigateToMiniProgram 调用失败：%s", msg)
				}
			}
		}
		if time.Now().After(deadline) {
			detail := ""
			if lastState != nil {
				detail = fmt.Sprintf("（state=%v timerFired=%v exception=%v api=%v）",
					lastState["state"], lastState["timerFired"], lastState["exception"], lastState["api"])
			}
			diag.note("jump.no_callback", map[string]any{"polls": polls, "last_state": lastState})
			return fmt.Errorf("直接 navigateToMiniProgram 调用失败：12s 内未收到 JSAPI 回调%s", detail)
		}
		select {
		case <-ctx.Done():
			diag.note("jump.ctx_done", map[string]any{"error": ctx.Err().Error(), "polls": polls})
			return fmt.Errorf("直接 navigateToMiniProgram 等待回调被取消：%w", ctx.Err())
		case <-time.After(twoHopJumpPollEvery):
		}
	}
}

func (r *Runtime) waitTargetActive(ctx context.Context, current *session.Session, target, bridgeID string, diag *twoHopDiag) error {
	started := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, twoHopActiveWaitWindow)
	defer cancel()
	ticker := time.NewTicker(twoHopActivePollEvery)
	defer ticker.Stop()
	seen := []string{}
	for {
		// Prefer the host's active applet, as the Windows observer does. The
		// stderr lifecycle watcher feeds ActiveAppID even when the target opens
		// in a context the bridge's CDP page probe cannot see.
		if active := current.ActiveAppID(); active != "" {
			if len(seen) == 0 || seen[len(seen)-1] != active {
				seen = append(seen, active)
			}
			if active == target {
				current.PromoteAppID(target)
				r.promoteRoute(bridgeID, target)
				diag.note("target.active_host_event", map[string]any{"elapsed_ms": time.Since(started).Milliseconds(), "active_appid": active})
				return nil
			}
		}
		evalCtx, evalCancel := context.WithTimeout(waitCtx, 2*time.Second)
		evaluation, err := r.evaluate(evalCtx, twoHopActiveProbeExpr, false)
		evalCancel()
		if err == nil {
			if ids := evalAppIDs(evaluation.Value); len(ids) > 0 {
				seen = ids
				for _, id := range ids {
					if id == target {
						current.PromoteAppID(target)
						r.promoteRoute(bridgeID, target)
						diag.note("target.active_cdp", map[string]any{"elapsed_ms": time.Since(started).Milliseconds(), "appids": ids})
						return nil
					}
				}
			}
		}
		select {
		case <-current.Done():
			diag.note("target.host_exited", map[string]any{"elapsed_ms": time.Since(started).Milliseconds(), "seen": seen})
			return fmt.Errorf("二跳目标 %s 激活前宿主已退出", target)
		case <-waitCtx.Done():
			active := current.ActiveAppID()
			diag.note("target.timeout", map[string]any{"elapsed_ms": time.Since(started).Milliseconds(), "seen": seen, "active_appid": active})
			return fmt.Errorf("二跳目标 %s 激活超时（已等待 %.1fs，宿主 active_appid=%s，观测到 %v）", target, time.Since(started).Seconds(), active, seen)
		case <-ticker.C:
		}
	}
}

func (r *Runtime) completeTwoHop(ctx context.Context, current *session.Session, target, bridgeID string, req mcpserver.LaunchRequest, info *launchInfo) error {
	debugEpochBefore := r.debugGeneration()
	diag := newTwoHopDiag("", "", target, bridgeID)
	stage := "hide_bridge"
	fail := func(err error) error {
		r.disarmJumpTarget(r.jumpTarget)
		diag.note("failed", map[string]any{"stage": stage, "error": err.Error()})
		workDir := r.hostWorkDirLocked()
		if workDir != "" {
			diag.note("host_evidence", map[string]any{
				"path":  filepath.Join(workDir, "host.stderr"),
				"lines": hostJumpEvidence(filepath.Join(workDir, "host.stderr"), target, 80),
			})
		}
		if info != nil {
			info.TwoHopStage = stage
			info.TwoHopFailure = diag.payload()
		}
		diag.write(workDir)
		return fmt.Errorf("二跳失败（stage=%s）：%w", stage, err)
	}
	// Always hide the temporary bridge applet while jumping. X11 may be absent
	// in headless setups; record the failure in evidence but continue.
	if err := r.hideOwnWindow(ctx); err != nil {
		diag.note("bridge.hide_error", map[string]any{"error": err.Error()})
	} else {
		diag.note("bridge.hidden", nil)
		if info != nil {
			info.BridgeHidden = true
		}
	}
	stage = "jump"
	if err := r.triggerJump(ctx, target, diag); err != nil {
		r.closeBridgeAfterFailure(ctx, current, bridgeID, info, diag)
		return fail(err)
	}
	stage = "wait_target"
	if err := r.waitTargetActive(ctx, current, target, bridgeID, diag); err != nil {
		r.closeBridgeAfterFailure(ctx, current, bridgeID, info, diag)
		return fail(err)
	}
	// Disarm the native AppID rewrite as soon as the target is active: the
	// helper must never rewrite a later in-app navigateToMiniProgram.
	r.disarmJumpTarget(r.jumpTarget)
	diag.note("hook.disarmed", nil)
	stage = "finish"
	closeRes, closeErr := current.CloseApplet(ctx, bridgeID)
	closed := closeErr == nil && closeRes.Accepted && closeRes.Code == 0
	r.shared.removeApplet(bridgeID)
	diag.note("bridge.close", map[string]any{"closed": closed, "code": closeRes.Code, "error": closeErrText(closeErr)})
	if info != nil {
		info.BridgeClosed = closed
	}
	userHide := req.HideWindow != nil && *req.HideWindow
	if info != nil {
		info.RequestedHideWindow = userHide
	}
	if userHide {
		if _, err := r.setVisibility(ctx, target, true); err != nil {
			diag.note("window.hide_error", map[string]any{"error": err.Error()})
		}
		if info != nil {
			info.HideWindow = true
		}
	} else {
		// Let the bridge window close before revealing the target so the bridge
		// never flashes on screen.
		timer := time.NewTimer(350 * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
		if _, err := r.setVisibility(ctx, target, false); err != nil {
			diag.note("window.show_error", map[string]any{"error": err.Error()})
		} else {
			diag.note("window.shown", nil)
		}
		if info != nil {
			info.HideWindow = false
		}
	}
	if err := r.waitTargetDebug(ctx, target, debugEpochBefore); err != nil {
		diag.note("target.debug_error", map[string]any{"error": err.Error()})
		return err
	}
	diag.note("target.debug_ready", nil)
	return nil
}

// waitTargetDebug gives the newly opened target a bounded grace period to
// establish its own debug target on the bridge. The host's active_appid event
// can arrive before the target's DevTools context connects; returning from
// launch at that point would report a started applet whose CDP is still
// disconnected.
func (r *Runtime) waitTargetDebug(ctx context.Context, target string, before uint64) error {
	deadline := time.Now().Add(15 * time.Second)
	var stableSince time.Time
	for {
		status := r.Status(ctx)
		if status.Started && status.AppID == target && status.Ready && status.CDP == "connected" {
			if r.debugGeneration() > before {
				return nil
			}
			// Some runtimes reuse one debug target across the jump. Accept the
			// still-healthy connection only after it has stayed ready for a
			// short window, so a stale bridge target cannot pass.
			if stableSince.IsZero() {
				stableSince = time.Now()
			} else if time.Since(stableSince) > 5*time.Second {
				return nil
			}
		} else {
			stableSince = time.Time{}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("二跳目标 %s 的调试连接未能在 15s 内就绪（started=%v ready=%v cdp=%s）", target, status.Started, status.Ready, status.CDP)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (r *Runtime) closeBridgeAfterFailure(ctx context.Context, current *session.Session, bridgeID string, info *launchInfo, diag *twoHopDiag) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	res, err := current.CloseApplet(closeCtx, bridgeID)
	closed := err == nil && res.Accepted && res.Code == 0
	r.shared.removeApplet(bridgeID)
	diag.note("bridge.close_failed_path", map[string]any{"closed": closed, "code": res.Code, "error": closeErrText(err)})
	if info != nil {
		info.BridgeClosed = closed
	}
}

func closeErrText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// hostJumpEvidence collects wmpf_jump / lifecycle lines from host.stderr.
func hostJumpEvidence(path, target string, limit int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	keys := []string{"wmpf_jump:", "wmpf_debug:", "navigate", "applet"}
	out := []string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		hit := target != "" && strings.Contains(line, target)
		if !hit {
			for _, k := range keys {
				if strings.Contains(line, k) {
					hit = true
					break
				}
			}
		}
		if hit {
			out = append(out, line)
			if limit > 0 && len(out) > limit {
				out = out[len(out)-limit:]
			}
		}
	}
	return out
}

func (r *Runtime) hostWorkDirLocked() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hostWorkDir != "" {
		return r.hostWorkDir
	}
	return r.cfg.Host.WorkDir
}
