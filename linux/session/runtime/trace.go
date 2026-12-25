//go:build unix

package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"wmpf-lab/session/toolkit"
)

// All reads and changes take Runtime.op. Keep only the latest launch, even if
// it was refused, so a previous applet cannot appear to be the new target.
type nativeTrace struct {
	id    string
	steps []nativeStep
}

type nativeStep struct {
	Time   time.Time `json:"time"`
	Action string    `json:"action"`
	Result string    `json:"result"`
	Code   int       `json:"code,omitempty"`
}

func (t *nativeTrace) record(action, result string) {
	t.append(nativeStep{Action: action, Result: result})
}

func (t *nativeTrace) append(step nativeStep) {
	if t.id == "" {
		return
	}
	if len(t.steps) == 200 {
		t.steps = t.steps[1:]
	}
	step.Time = time.Now().UTC()
	t.steps = append(t.steps, step)
}

func (r *Runtime) NativeTools(project string) []toolkit.Tool {
	tools := []toolkit.Tool{r.inspectTool(), r.snapshotTool(project), r.actTool(), r.batchTool(), r.ScreenshotTool(), {
		Name:        "applet.trace",
		Description: "List, export or clear the latest native launch, visibility, capture and close steps. No page data, arguments or network payloads. Export returns a private local JSON path.",
		Schema:      `{"type":"object","properties":{"session_id":{"type":"string"},"action":{"type":"string","enum":["list","export","clear"],"default":"list"},"limit":{"type":"integer","minimum":1,"maximum":200,"default":50}},"additionalProperties":false}`,
		Call:        r.readTrace,
	}}
	// Route guard and navigation are part of the route workbench panel and are
	// always available when a runtime is loaded, independent of the debug
	// bridge. The tools fail gracefully when no applet is active.
	tools = append(tools, r.guardTool(), r.navigateTool())
	if r.DebugEnabled() {
		tools = append(tools, r.diagnosticTools()...)
		if r.debugTools != nil {
			tools = append(tools, r.debugTools.Tools()...)
		}
	}
	return tools
}

func (r *Runtime) readTrace(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Session string `json:"session_id"`
		Action  string `json:"action"`
		Limit   int    `json:"limit"`
	}
	args.Limit, args.Action = 50, "list"
	if len(raw) != 0 {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&args); err != nil {
			return nil, err
		}
	}
	if args.Limit < 1 || args.Limit > 200 {
		return nil, errors.New("limit must be between 1 and 200")
	}
	r.op.Lock()
	defer r.op.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t := &r.trace
	if t.id == "" || (args.Session != "" && t.id != args.Session) {
		return nil, errors.New("no matching launch trace")
	}
	if args.Action == "clear" {
		count := len(t.steps)
		t.steps = nil
		return map[string]any{"session_id": t.id, "cleared": count}, nil
	}
	start := max(0, len(t.steps)-args.Limit)
	out := map[string]any{"session_id": t.id, "steps": append([]nativeStep{}, t.steps[start:]...), "count": len(t.steps) - start}
	switch args.Action {
	case "list":
		return out, nil
	case "export":
		f, err := os.CreateTemp(r.cfg.Host.WorkDir, "trace-*.json")
		if err != nil {
			return nil, err
		}
		err = json.NewEncoder(f).Encode(out)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			os.Remove(f.Name())
			return nil, err
		}
		return map[string]any{"session_id": t.id, "path": f.Name(), "count": out["count"]}, nil
	default:
		return nil, errors.New("invalid trace action")
	}
}
