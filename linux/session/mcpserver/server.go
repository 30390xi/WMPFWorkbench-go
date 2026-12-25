// Package mcpserver exposes a mini-program runtime to MCP clients. The tools
// are written against Runtime, so the host process, the debug bridge and CDP
// can be wired in without touching the tool layer.
package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"wmpf-lab/session/contract"
	"wmpf-lab/session/toolkit"
)

// Status describes the host, the launched applet and the debug channel.
type Status struct {
	Host          string          `json:"host"`
	PID           int             `json:"pid,omitempty"`
	Started       bool            `json:"started"`
	Ready         bool            `json:"ready"`
	AppID         string          `json:"appid,omitempty"`
	CDP           string          `json:"cdp"`
	LastEvents    []Event         `json:"last_events"`
	ActiveSession string          `json:"active_session,omitempty"`
	Sessions      []SessionStatus `json:"sessions,omitempty"`
}

// SessionStatus is one concurrently running applet session.
type SessionStatus struct {
	SessionID   string `json:"session_id"`
	AppID       string `json:"appid"`
	ActiveAppID string `json:"active_appid,omitempty"`
	Active      bool   `json:"active"`
	Host        string `json:"host"`
	PID         int    `json:"pid,omitempty"`
	Started     bool   `json:"started"`
	Ready       bool   `json:"ready"`
	CDP         string `json:"cdp"`
	Slot        int    `json:"slot,omitempty"`
}

// LaunchRequest separates the startup deadline from the optional lifetime.
type LaunchRequest struct {
	AppID, CfgPath, Entry string
	Timeout               time.Duration
	Lifetime              *time.Duration
	HideWindow            *bool
	Reuse                 bool
	ForceTwoHop           bool
	BridgeAppID           string
}

// PhoneDialogRequest asks the runtime to answer the wx.getPhoneNumber dialog.
type PhoneDialogRequest struct {
	SessionID string
	Action    string // "allow", "deny"; empty with Auto nil means allow
	Auto      *bool
	TimeoutMS int
}

type LaunchResult struct {
	Status
	Reused              bool
	RequestedAppID      string
	ActiveAppID         string
	Jumped              bool
	LaunchMode          string
	ListingState        string
	ListingReason       string
	BridgeHidden        bool
	BridgeClosed        bool
	RequestedHideWindow bool
	HideWindow          bool
	TwoHopStage         string
	TwoHopFailure       map[string]any
}

// Event is one host or runtime event worth showing to a client.
type Event struct {
	Time    time.Time `json:"time"`
	Name    string    `json:"event"`
	Kind    string    `json:"kind,omitempty"`
	AppID   string    `json:"appid,omitempty"`
	Code    int       `json:"code,omitempty"`
	Message string    `json:"message,omitempty"`
	Error   string    `json:"error,omitempty"`
	Text    string    `json:"text,omitempty"`
}

// Evaluation is the outcome of one Runtime.evaluate call.
type Evaluation struct {
	Type        string `json:"type"`
	Value       any    `json:"value"`
	Description string `json:"description,omitempty"`
}

// Runtime is the mini-program runtime the tools drive.
type Runtime interface {
	Status(ctx context.Context) Status
	Start(ctx context.Context) error
	DebugEnabled() bool
	// Launch waits for native startup and, in debug mode, the debug channel.
	Launch(ctx context.Context, request LaunchRequest) (LaunchResult, error)
	CloseApplet(ctx context.Context, appID string, keepWarm bool) error
	SetWindowVisibility(ctx context.Context, sessionID string, hide bool) (string, error)
	ConfirmPhoneDialog(ctx context.Context, req PhoneDialogRequest) (map[string]any, error)
	// Shutdown stops the host and everything it started.
	Shutdown(ctx context.Context) error
	Evaluate(ctx context.Context, expression string, awaitPromise bool) (Evaluation, error)
	Send(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error)
}

var (
	appIDPattern = regexp.MustCompile(`^wx[0-9a-f]{16}$`)
	errNotReady  = errors.New("no applet is ready; call launch first")
)

const (
	defaultWait = 90
	maxWait     = 600
)

const instructions = `The runtime tools require a configured host. Use runtime_status to check readiness.
An API callback does not confirm a change of the visible applet. Verify the destination separately.`

// New returns a server with runtime tools only when a host was configured.
// When adders are supplied, the runtime tools are delivered to them instead of
// being registered directly, so a workbench can apply tool switches and log
// calls uniformly.
func New(runtime Runtime, resolveName func(context.Context, string) (string, error), adders ...toolkit.Adder) *mcp.Server {
	info := &mcp.Implementation{Name: "wmpf-lab", Version: "0.1.0"}
	if runtime == nil {
		return mcp.NewServer(info, nil)
	}
	server := mcp.NewServer(info, &mcp.ServerOptions{
		Instructions: instructions,
	})
	register := func(name, description, schema string, call func(context.Context, json.RawMessage) (any, error)) {
		if len(adders) > 0 {
			tool := toolkit.Tool{Name: name, Description: description, Schema: schema, Call: call}
			for _, adder := range adders {
				if adder != nil {
					adder.Add(tool)
				}
			}
			return
		}
		addTool(server, name, description, schema, call)
	}
	register("runtime_status",
		"Report the host and applet state. Optional diagnostics summarize unhandled host callbacks in recent events. The process list covers only the managed host.",
		`{"type":"object","properties":{"include_diagnostics":{"type":"boolean","default":false},"include_processes":{"type":"boolean","default":false}},"additionalProperties":false}`,
		func(ctx context.Context, raw json.RawMessage) (any, error) {
			var opts statusOptions
			if err := arguments(raw, &opts); err != nil {
				return nil, err
			}
			return statusResult(runtime.Status(ctx), opts), nil
		})
	register("start_runtime",
		"Start the configured host. Launch waits for login when configured.",
		`{"type":"object","additionalProperties":false}`,
		func(ctx context.Context, _ json.RawMessage) (any, error) {
			if err := runtime.Start(ctx); err != nil {
				return nil, err
			}
			return statusResult(runtime.Status(ctx), statusOptions{}), nil
		})
	register("launch",
		"Launch by AppID or exact full name. Online mode checks the local index, supplemental directory, YingYongBao and optional WeChat search. A supplied config requires an AppID. Started confirms the native callback. Ready indicates debug readiness.",
		`{"type":"object","properties":{`+
			`"appid":{"type":"string","description":"wx followed by 16 lowercase hex characters"},`+
			`"name":{"type":"string","minLength":1,"description":"Exact mini-program name. Ambiguous results require an AppID."},`+
			`"path":{"type":"string","description":"optional entry path for online launch"},`+
			`"cfg_path":{"type":"string","minLength":1,"description":"existing launch configuration instead of online authorization"},`+
			`"seconds":{"type":"integer","minimum":0,"maximum":9223372036,"description":"Lifetime after native startup. Zero disables expiry. Omit to preserve a reused session's deadline."},`+
			`"hide_window":{"type":["boolean","null"],"description":"Minimize or restore the X11 window after launch"},`+
			`"reuse_if_running":{"type":"boolean","default":false,"description":"Return the active AppID without navigating again"},`+
			`"force_two_hop":{"type":"boolean","default":false,"description":"Use the listed bridge mini program and navigateToMiniProgram even when the target is listed"},`+
			`"bridge_appid":{"type":"string","description":"Listed bridge mini program AppID for two-hop launches; default wx1644df8e4fe6f725"},`+
			`"wait_seconds":{"type":"integer","minimum":1,"maximum":600,"description":"how long to wait for the applet; default 90"}`+
			`},"oneOf":[{"required":["appid"]},{"required":["name"],"not":{"required":["cfg_path"]}}],"additionalProperties":false}`,
		func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				AppID       string `json:"appid"`
				Name        string `json:"name"`
				CfgPath     string `json:"cfg_path"`
				Entry       string `json:"path"`
				WaitSeconds int    `json:"wait_seconds"`
				Seconds     *int64 `json:"seconds"`
				HideWindow  *bool  `json:"hide_window"`
				Reuse       bool   `json:"reuse_if_running"`
				ForceTwoHop bool   `json:"force_two_hop"`
				BridgeAppID string `json:"bridge_appid"`
			}
			if err := arguments(raw, &args); err != nil {
				return nil, err
			}
			if args.WaitSeconds < 0 || args.WaitSeconds > maxWait {
				return nil, errors.New("wait_seconds must be between 1 and 600")
			}
			if args.WaitSeconds == 0 {
				args.WaitSeconds = defaultWait
			}
			if args.Seconds != nil && (*args.Seconds < 0 || *args.Seconds > int64((1<<63-1)/time.Second)) {
				return nil, errors.New("seconds is outside the supported duration range")
			}
			if args.Name != "" {
				if args.AppID != "" || args.CfgPath != "" {
					return nil, errors.New("name cannot be combined with appid or cfg_path")
				}
				if resolveName == nil {
					return nil, errors.New("no local index configured; provide appid")
				}
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Duration(args.WaitSeconds)*time.Second)
				defer cancel()
				id, err := resolveName(ctx, args.Name)
				if err != nil {
					return nil, err
				}
				args.AppID = id
			}
			if !appIDPattern.MatchString(args.AppID) {
				return nil, fmt.Errorf("appid %q is not wx followed by 16 lowercase hex characters", args.AppID)
			}
			if args.CfgPath != "" && args.Entry != "" {
				return nil, errors.New("path cannot override an existing launch configuration")
			}
			if args.BridgeAppID != "" && !appIDPattern.MatchString(args.BridgeAppID) {
				return nil, errors.New("bridge_appid is not wx followed by 16 lowercase hex characters")
			}
			request := LaunchRequest{AppID: args.AppID, CfgPath: args.CfgPath, Entry: args.Entry,
				Timeout: time.Duration(args.WaitSeconds) * time.Second, HideWindow: args.HideWindow, Reuse: args.Reuse,
				ForceTwoHop: args.ForceTwoHop, BridgeAppID: args.BridgeAppID}
			if args.Seconds != nil {
				d := time.Duration(*args.Seconds) * time.Second
				request.Lifetime = &d
			}
			result, err := runtime.Launch(ctx, request)
			if err != nil {
				return nil, fmt.Errorf("launch %s: %w", args.AppID, err)
			}
			return struct {
				statusReport
				SessionID           string         `json:"session_id"`
				Reused              bool           `json:"reused"`
				RequestedAppID      string         `json:"requested_appid,omitempty"`
				ActiveAppID         string         `json:"active_appid,omitempty"`
				Jumped              bool           `json:"jumped,omitempty"`
				LaunchMode          string         `json:"launch_mode,omitempty"`
				ListingState        string         `json:"listing_state,omitempty"`
				ListingReason       string         `json:"listing_reason,omitempty"`
				BridgeHidden        bool           `json:"bridge_hidden,omitempty"`
				BridgeClosed        bool           `json:"bridge_closed,omitempty"`
				RequestedHideWindow bool           `json:"requested_hide_window,omitempty"`
				HideWindow          *bool          `json:"hide_window,omitempty"`
				TwoHopStage         string         `json:"two_hop_stage,omitempty"`
				TwoHopFailure       map[string]any `json:"two_hop_failure,omitempty"`
			}{statusReport: statusResult(result.Status, statusOptions{}), SessionID: result.AppID, Reused: result.Reused,
				RequestedAppID: result.RequestedAppID, ActiveAppID: result.ActiveAppID, Jumped: result.Jumped,
				LaunchMode: result.LaunchMode, ListingState: result.ListingState, ListingReason: result.ListingReason,
				BridgeHidden: result.BridgeHidden, BridgeClosed: result.BridgeClosed,
				RequestedHideWindow: result.RequestedHideWindow, HideWindow: hideWindowValue(result),
				TwoHopStage: result.TwoHopStage, TwoHopFailure: result.TwoHopFailure}, nil
		})
	register("close_runtime",
		"Close the active session and its host. keep_host_warm retains the idle host for five minutes. all stops the entire runtime.",
		`{"type":"object","properties":{`+
			`"appid":{"type":"string","description":"the applet to close"}`+
			`,"session_id":{"type":"string","description":"Linux session ID returned by launch"}`+
			`,"keep_host_warm":{"type":"boolean","default":false}`+
			`,"all":{"type":"boolean","description":"stop the host instead of closing one applet"}`+
			`},"additionalProperties":false}`,
		func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				AppID     string `json:"appid"`
				SessionID string `json:"session_id"`
				KeepWarm  bool   `json:"keep_host_warm"`
				All       bool   `json:"all"`
			}
			if err := arguments(raw, &args); err != nil {
				return nil, err
			}
			if args.All {
				if args.KeepWarm || args.SessionID != "" || args.AppID != "" {
					return nil, errors.New("all cannot be combined with a target or keep_host_warm")
				}
				if err := runtime.Shutdown(ctx); err != nil {
					return nil, err
				}
			} else {
				if args.SessionID != "" {
					if args.AppID != "" && args.AppID != args.SessionID {
						return nil, errors.New("appid and session_id disagree")
					}
					args.AppID = args.SessionID
				}
				if !appIDPattern.MatchString(args.AppID) {
					return nil, errors.New("give session_id, appid, or all=true to stop the host")
				}
				if err := runtime.CloseApplet(ctx, args.AppID, args.KeepWarm); err != nil {
					return nil, err
				}
			}
			return statusResult(runtime.Status(ctx), statusOptions{}), nil
		})
	register("set_window_visibility",
		"Minimize or restore the current applet's single X11 window. On Linux session_id is the active appid and may be omitted.",
		`{"type":"object","properties":{"session_id":{"type":"string"},"hide":{"type":"boolean"}},"required":["hide"],"additionalProperties":false}`,
		func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				SessionID string `json:"session_id"`
				Hide      *bool  `json:"hide"`
			}
			if err := arguments(raw, &args); err != nil {
				return nil, err
			}
			if args.Hide == nil {
				return nil, errors.New("hide must be true or false")
			}
			id, err := runtime.SetWindowVisibility(ctx, args.SessionID, *args.Hide)
			if err != nil {
				return nil, err
			}
			return map[string]any{"session_id": id, "hidden": *args.Hide}, nil
		})
	entry := contract.Must("confirm_phone_dialog")
	register(entry.Name, entry.Description, entry.Schema,
		func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				SessionID string  `json:"session_id"`
				Action    *string `json:"action"`
				Auto      *bool   `json:"auto"`
				TimeoutMS *int    `json:"timeout_ms"`
			}
			if err := arguments(raw, &args); err != nil {
				return nil, err
			}
			if args.TimeoutMS != nil && (*args.TimeoutMS < 1000 || *args.TimeoutMS > 60000) {
				return nil, errors.New("timeout_ms must be between 1000 and 60000")
			}
			req := PhoneDialogRequest{SessionID: args.SessionID, Auto: args.Auto}
			if args.Action != nil {
				req.Action = *args.Action
			}
			if args.TimeoutMS != nil {
				req.TimeoutMS = *args.TimeoutMS
			}
			return runtime.ConfirmPhoneDialog(ctx, req)
		})
	if !runtime.DebugEnabled() {
		return server
	}
	register("cdp_evaluate",
		"Evaluate a JavaScript expression in the applet through CDP Runtime.evaluate and return its value.",
		`{"type":"object","properties":{`+
			`"expression":{"type":"string"}`+
			`,"await_promise":{"type":"boolean","description":"wait for a returned promise; default false"}`+
			`},"required":["expression"],"additionalProperties":false}`,
		func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Expression   string `json:"expression"`
				AwaitPromise bool   `json:"await_promise"`
			}
			if err := arguments(raw, &args); err != nil {
				return nil, err
			}
			if args.Expression == "" {
				return nil, errors.New("expression is required")
			}
			if status := runtime.Status(ctx); !status.Ready {
				return nil, errNotReady
			}
			return runtime.Evaluate(ctx, args.Expression, args.AwaitPromise)
		})
	register("cdp_send",
		"Send one CDP command to the applet and return the raw result, for domains the other tools do not cover.",
		`{"type":"object","properties":{`+
			`"method":{"type":"string","description":"CDP method, for example Network.enable"}`+
			`,"params":{"type":"object","description":"CDP parameters"}`+
			`},"required":["method"],"additionalProperties":false}`,
		func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := arguments(raw, &args); err != nil {
				return nil, err
			}
			if args.Method == "" {
				return nil, errors.New("method is required")
			}
			if status := runtime.Status(ctx); !status.Ready {
				return nil, errNotReady
			}
			if len(args.Params) == 0 {
				args.Params = json.RawMessage("{}")
			}
			result, err := runtime.Send(ctx, args.Method, args.Params)
			if err != nil {
				return nil, err
			}
			return map[string]json.RawMessage{"result": result}, nil
		})
	return server
}

// arguments decodes a tool's arguments, rejecting names the tool does not have.
func arguments(raw json.RawMessage, into any) error {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("arguments: %w", err)
	}
	return nil
}

// addTool registers a tool whose handler returns a JSON object.
func addTool(server *mcp.Server, name, description, schema string, call func(context.Context, json.RawMessage) (any, error)) {
	server.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: json.RawMessage(schema)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			value, err := call(ctx, req.Params.Arguments)
			if err != nil {
				return nil, err
			}
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, fmt.Errorf("encoding the result of %s: %w", name, err)
			}
			var object map[string]any
			if err := json.Unmarshal(raw, &object); err != nil {
				return nil, fmt.Errorf("result of %s is not a JSON object: %w", name, err)
			}
			content := []mcp.Content{&mcp.TextContent{Text: string(raw)}}
			// A QR login result carries its image as a data URI; expose it as a
			// real MCP image block so clients can render it without parsing.
			if uri, ok := object["qr_image"].(string); ok {
				if mime, rest, found := strings.Cut(strings.TrimPrefix(uri, "data:"), ";base64,"); found && mime != "" && strings.HasPrefix(uri, "data:") {
					if data, derr := base64.StdEncoding.DecodeString(rest); derr == nil && len(data) > 0 {
						content = append(content, &mcp.ImageContent{MIMEType: mime, Data: data})
					}
				}
			}
			return &mcp.CallToolResult{
				Content:           content,
				StructuredContent: object,
			}, nil
		})
}

// AddTool registers a tool from a feature package that cannot import this package.
func AddTool(server *mcp.Server, tool toolkit.Tool) {
	addTool(server, tool.Name, tool.Description, tool.Schema, tool.Call)
}

func hideWindowValue(result LaunchResult) *bool {
	if result.LaunchMode != "two_hop" {
		return nil
	}
	v := result.HideWindow
	return &v
}
