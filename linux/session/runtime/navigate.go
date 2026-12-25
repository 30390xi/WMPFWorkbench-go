//go:build unix

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"time"
	"unicode"

	"wmpf-lab/session/mcpserver"
	"wmpf-lab/session/toolkit"
)

func (r *Runtime) guardTool() toolkit.Tool {
	return toolkit.Tool{
		Name:        "route.guard",
		Description: "Protect the active applet from MCP route.navigate and fresh launch calls. Omit enabled to query. Same-session reuse, explicit close, expiry and navigation inside the applet are unaffected. Shared by clients of this host.",
		Schema:      `{"type":"object","properties":{"enabled":{"type":"boolean"},"session_id":{"type":"string"}},"additionalProperties":false}`,
		Call: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Enabled *bool  `json:"enabled"`
				Session string `json:"session_id"`
			}
			if err := decodeQuery(raw, &args); err != nil {
				return nil, err
			}
			r.op.Lock()
			defer r.op.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			s := r.Status(ctx)
			if !s.Started || s.AppID == "" || args.Session != "" && args.Session != s.AppID {
				return nil, errors.New("no matching active applet")
			}
			if args.Enabled != nil {
				if *args.Enabled {
					r.guardedAppID = s.AppID
				} else {
					r.guardedAppID = ""
				}
			}
			return map[string]any{"session_id": s.AppID, "enabled": r.guardedAppID == s.AppID, "scope": "mcp"}, nil
		},
	}
}

func (r *Runtime) navigateTool() toolkit.Tool {
	return toolkit.Tool{
		Name:        "route.navigate",
		Description: "Relaunch the active applet at a page path using a fresh online launch configuration. Closes the current applet after authorization, losing unsaved state. Requires a saved login. Only reLaunch is supported. Check the destination with applet.screenshot.",
		Schema:      `{"type":"object","properties":{"path":{"type":"string","minLength":1},"method":{"type":"string","enum":["reLaunch"],"default":"reLaunch"},"session_id":{"type":"string"}},"required":["path"],"additionalProperties":false}`,
		Call:        r.navigate,
	}
}

func (r *Runtime) navigate(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Path    string `json:"path"`
		Method  string `json:"method"`
		Session string `json:"session_id"`
	}
	args.Method = "reLaunch"
	if err := decodeQuery(raw, &args); err != nil {
		return nil, err
	}
	if args.Method != "reLaunch" {
		return nil, errors.New("native navigation supports only reLaunch")
	}
	entry := strings.TrimPrefix(args.Path, "/")
	page, _, _ := strings.Cut(entry, "?")
	if page == "." || !fs.ValidPath(page) || strings.ContainsAny(page, `:#\%`) || strings.IndexFunc(entry, unicode.IsControl) >= 0 || strings.IndexFunc(page, unicode.IsSpace) >= 0 {
		return nil, errors.New("expected an applet page path, optionally followed by a query")
	}
	r.op.Lock()
	defer r.op.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := r.Status(ctx)
	if !s.Started || s.AppID == "" || args.Session != "" && args.Session != s.AppID {
		return nil, errors.New("no matching active applet")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := r.launch(ctx, mcpserver.LaunchRequest{AppID: s.AppID, Entry: entry}, true, nil); err != nil {
		return nil, err
	}
	return map[string]any{"session_id": s.AppID, "method": args.Method, "started": true, "page_loaded": nil}, nil
}
