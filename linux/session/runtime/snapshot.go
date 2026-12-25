//go:build unix

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"

	"wmpf-lab/session/catalog"
	"wmpf-lab/session/toolkit"
)

func (r *Runtime) snapshotTool(project string) toolkit.Tool {
	return toolkit.Tool{
		Name:        "applet.recon",
		Description: "Summarize the active applet's window, input settings, recent activity, debug counters and matching local project pages. include_ui saves a private screenshot of a visible window. No control tree or endpoint data.",
		Schema: `{"type":"object","additionalProperties":false,"properties":{
			"session_id":{"type":"string"},"include_ui":{"type":"boolean","default":false},
			"include_page_map":{"type":"boolean","default":true},"grid":{"type":"boolean","default":false}}}`,
		Call: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Session string `json:"session_id"`
				UI      bool   `json:"include_ui"`
				Pages   bool   `json:"include_page_map"`
				Grid    bool   `json:"grid"`
			}
			args.Pages = true
			if err := decodeQuery(raw, &args); err != nil {
				return nil, err
			}
			if args.Grid && !args.UI {
				return nil, errors.New("grid requires include_ui=true")
			}
			r.op.Lock()
			defer r.op.Unlock()
			out, err := r.inspectLocked(ctx, args.Session)
			if err != nil {
				return nil, err
			}
			id := out["session_id"].(string)
			if !r.DebugEnabled() {
				out["route_guard_enabled"] = r.guardedAppID == id
			}
			out["capabilities"] = map[string]bool{
				"os_input_enabled": os.Getenv("WMPF_ALLOW_OS_INPUT") == "1",
				"debug_enabled":    r.DebugEnabled(),
				"route_navigate":   !r.DebugEnabled() && r.accountTicketKey(ctx) != "",
				"project_selected": project != "",
			}
			if r.trace.id == id {
				steps := r.trace.steps
				out["recent_steps"] = slices.Clone(steps[max(0, len(steps)-10):])
			}
			if out["debug_ready"] == true {
				r.mu.Lock()
				if r.events != nil && r.connected {
					out["network_summary"] = r.network.snapshot()
				}
				r.mu.Unlock()
			}
			if args.Pages && project != "" {
				pages, err := catalog.ProjectPageMap(project, id)
				switch {
				case err != nil:
					out["page_map_state"] = "unavailable"
				case pages == nil:
					out["page_map_state"] = "appid_mismatch"
				default:
					out["page_map_state"], out["page_map"] = "matched", pages
				}
			}
			if args.UI && out["window_state"] == "visible" {
				opts := defaultScreenshot()
				opts.sessionID, opts.grid = id, args.Grid
				shot, err := r.screenshotLocked(ctx, opts)
				if err != nil {
					return nil, err
				}
				// A resize can occur between window inspection and capture.
				meta := shot.(map[string]any)
				out["width"], out["height"] = meta["original_width"], meta["original_height"]
				out["screenshot"] = meta
			}
			return out, nil
		},
	}
}
