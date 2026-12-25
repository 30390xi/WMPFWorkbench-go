//go:build unix

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"wmpf-lab/session/toolkit"
)

const afterFields = `"session_id":{"type":"string"},"after":{"type":"string","enum":["none","light","screenshot"]},"grid":{"type":"boolean"}`
const actionSchema = `{"type":"object","required":["action"],"additionalProperties":false,"properties":{` + afterFields + `,` + pointerFields + `
	"action":{"type":"string","enum":["wait","tap_xy","swipe","scroll"]},"wait_for":{"type":"object","additionalProperties":false,"properties":{
	"window_state":{"type":"string","enum":["visible","hidden","missing","obscured","clipped"],"default":"visible"},
	"idle_ms":{"type":"integer","minimum":0,"maximum":30000},"timeout_ms":{"type":"integer","minimum":1,"maximum":30000,"default":5000}}}}}`

type nativeAfter struct {
	Session string `json:"session_id"`
	After   string `json:"after"`
	Grid    bool   `json:"grid"`
}

type nativeAction struct {
	nativeAfter
	pointerArgs
	Action string `json:"action"`
	Wait   struct {
		State   string `json:"window_state"`
		Idle    int    `json:"idle_ms"`
		Timeout *int   `json:"timeout_ms"`
	} `json:"wait_for"`
}

func (r *Runtime) actTool() toolkit.Tool {
	return toolkit.Tool{Name: "applet.act", Schema: actionSchema, Call: r.act,
		Description: "Wait for an X11 window state, tap_xy, swipe (left-button drag) or scroll (one wheel notch at x,y or window center). Input requires a visible unobscured window, input_mode=os and WMPF_ALLOW_OS_INPUT=1. Moves the system pointer. Use original window pixels or coord_space=viewport_ratio (0..1). idle_ms checks stable window dimensions. Verify changes with after=screenshot."}
}

func (r *Runtime) batchTool() toolkit.Tool {
	return toolkit.Tool{Name: "applet.batch", Call: r.batch,
		Description: "Run up to 20 applet.act steps on one launch. Pointer actions move the system mouse and require explicit opt-in. Stops on timeout by default. Returns a final light inspection unless after=none or screenshot.",
		Schema:      `{"type":"object","required":["steps"],"additionalProperties":false,"properties":{` + afterFields + `,"steps":{"type":"array","minItems":1,"maxItems":20,"items":` + actionSchema + `},"stop_on_error":{"type":"boolean","default":true}}}`}
}

func (a nativeAfter) validate(id string) error {
	if a.Session != "" && a.Session != id {
		return errors.New("session_id does not match the active applet")
	}
	if a.After != "" && a.After != "none" && a.After != "light" && a.After != "screenshot" {
		return errors.New("after must be none, light or screenshot")
	}
	if a.Grid && a.After != "screenshot" {
		return errors.New("grid requires after=screenshot")
	}
	return nil
}

func (a *nativeAction) prepare(id string) error {
	if err := a.validate(id); err != nil {
		return err
	}
	if err := a.validatePointer(a.Action); err != nil {
		return err
	}
	switch a.Wait.State {
	case "":
		a.Wait.State = "visible"
	case "visible", "hidden", "missing", "obscured", "clipped":
	default:
		return errors.New("unsupported window_state")
	}
	if a.Wait.Timeout == nil {
		timeout := 5000
		a.Wait.Timeout = &timeout
	}
	if *a.Wait.Timeout < 1 || *a.Wait.Timeout > 30000 || a.Wait.Idle < 0 || a.Wait.Idle >= *a.Wait.Timeout {
		return errors.New("require 0 <= idle_ms < timeout_ms <= 30000")
	}
	return nil
}

func (r *Runtime) act(ctx context.Context, raw json.RawMessage) (any, error) {
	var a nativeAction
	if err := decodeQuery(raw, &a); err != nil {
		return nil, err
	}
	return r.runActions(ctx, []nativeAction{a}, true, nil)
}

func (r *Runtime) batch(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		nativeAfter
		Steps []nativeAction `json:"steps"`
		Stop  bool           `json:"stop_on_error"`
	}
	args.Stop, args.After = true, "light"
	if err := decodeQuery(raw, &args); err != nil {
		return nil, err
	}
	if len(args.Steps) < 1 || len(args.Steps) > 20 {
		return nil, errors.New("steps must contain 1 to 20 actions")
	}
	return r.runActions(ctx, args.Steps, args.Stop, &args.nativeAfter)
}

func (r *Runtime) runActions(ctx context.Context, steps []nativeAction, stop bool, final *nativeAfter) (any, error) {
	r.op.Lock()
	defer r.op.Unlock()
	s := r.Status(ctx)
	if !s.Started || s.AppID == "" {
		return nil, errors.New("no active applet")
	}
	if final != nil {
		if err := final.validate(s.AppID); err != nil {
			return nil, err
		}
	}
	for i := range steps {
		if err := steps[i].prepare(s.AppID); err != nil {
			return nil, fmt.Errorf("step %d: %w", i+1, err)
		}
	}
	var results []map[string]any
	var view map[string]any
	ok := true
	for i, step := range steps {
		if step.Action != "wait" {
			if err := r.pointerLocked(ctx, s.AppID, step); err != nil {
				r.trace.record(step.Action, "failed")
				return nil, fmt.Errorf("step %d %s: %w", i+1, step.Action, err)
			}
			r.trace.record(step.Action, "sent")
		}
		state, matched, err := r.waitLocked(ctx, s.AppID, step)
		if err != nil {
			if step.Action != "wait" {
				return nil, fmt.Errorf("step %d %s sent, subsequent wait failed: %w", i+1, step.Action, err)
			}
			return nil, err
		}
		view = state
		result := map[string]any{"session_id": s.AppID, "action": step.Action, "ok": matched, "window_state": state["window_state"]}
		if step.Action != "wait" {
			result["input_sent"] = true
		}
		if matched && step.Action == "wait" {
			r.trace.record("wait", "matched")
		} else if !matched {
			r.trace.record("wait", "timeout")
			result["code"] = "timeout"
			ok = false
		}
		if err := r.attachLocked(ctx, step.nativeAfter, view, result); err != nil {
			return nil, err
		}
		if final == nil {
			return result, nil
		}
		results = append(results, result)
		if !matched && stop {
			break
		}
	}
	out := map[string]any{"session_id": s.AppID, "steps": results, "ok": ok}
	if err := r.attachLocked(ctx, *final, view, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Hold op for each observation and its attached capture, never while sleeping.
func (r *Runtime) waitLocked(ctx context.Context, id string, a nativeAction) (map[string]any, bool, error) {
	seq := r.launchSeq
	deadline := time.Now().Add(time.Duration(*a.Wait.Timeout) * time.Millisecond)
	idle := time.Duration(a.Wait.Idle) * time.Millisecond
	var since time.Time
	var prev map[string]any
	for {
		if seq != r.launchSeq {
			return nil, false, errors.New("applet changed during wait")
		}
		state, err := r.inspectLocked(ctx, id)
		if err != nil {
			return nil, false, err
		}
		if state["window_state"] == "no_display" {
			return nil, false, errors.New("window wait requires an X11 display")
		}
		now := time.Now()
		if !now.Before(deadline) {
			return state, false, nil
		}
		delay := min(100*time.Millisecond, deadline.Sub(now))
		if state["window_state"] == a.Wait.State {
			if since.IsZero() || state["width"] != prev["width"] || state["height"] != prev["height"] {
				since = now
			}
			remaining := idle - now.Sub(since)
			if remaining <= 0 {
				return state, true, nil
			}
			delay = min(delay, remaining)
		} else {
			since = time.Time{}
		}
		prev = state
		r.op.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		r.op.Lock()
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
}

func (r *Runtime) attachLocked(ctx context.Context, a nativeAfter, state, result map[string]any) error {
	switch a.After {
	case "light":
		result["after_inspect"] = state
	case "screenshot":
		opts := defaultScreenshot()
		opts.grid = a.Grid
		shot, err := r.screenshotLocked(ctx, opts)
		if err != nil {
			return err
		}
		result["after_screenshot"] = shot
	}
	return nil
}
