package debug

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	cbreakpoint "wmpf-lab/session/debug/breakpoint"
	"wmpf-lab/session/debug/cdpkit"
	"wmpf-lab/session/debug/console"
	"wmpf-lab/session/debug/dynamic"
	cfetch "wmpf-lab/session/debug/fetch"
	"wmpf-lab/session/toolkit"
)

// initDebuggers builds the per-connection holders of the debugger tools.
// Dynamic state (userscripts, platform switch) lives under stateDir.
func (s *Service) initDebuggers(stateDir string) {
	if strings.TrimSpace(stateDir) == "" {
		stateDir = filepath.Join(os.TempDir(), "wmpf-debug")
	}
	s.bp = cbreakpoint.New()
	s.fe = cfetch.New()
	s.dyn = dynamic.New(stateDir, nil)
	s.net = newNetworkTool()
	s.netDir = filepath.Join(stateDir, "network")
}

// UseStateDir points the stored userscripts and platform switch at dir.
func (s *Service) UseStateDir(dir string) *Service {
	if strings.TrimSpace(dir) == "" {
		dir = filepath.Join(os.TempDir(), "wmpf-debug")
	}
	s.mu.Lock()
	s.dyn = dynamic.New(dir, nil)
	if s.netDB == nil {
		s.netDir = filepath.Join(dir, "network")
	}
	s.mu.Unlock()
	return s
}

// AfterLaunch applies the stored platform wrapper, enables the default
// wxapi/cloud capture hooks and the enabled userscripts to a freshly started
// applet. Best effort: a missing connection or a failed injection leaves the
// applet running.
func (s *Service) AfterLaunch(ctx context.Context, appid string) {
	s.mu.Lock()
	dyn := s.dyn
	s.mu.Unlock()
	if dyn == nil {
		return
	}
	conn, _, err := s.connect(ctx)
	if err != nil {
		return
	}
	// A new applet has a new CDP connection: old breakpoints and paused
	// requests belong to the previous target.
	if s.bp != nil {
		s.bp.Stop()
	}
	if s.fe != nil {
		s.fe.Stop()
	}
	view := dyn.WithCDP(conn)
	if target := view.PlatformTarget(); target != "" {
		_, _ = view.PlatformSpoofInstall(ctx, target)
	}
	// Dynamic capture is on by default for every launched applet; the tools
	// remain available for reloading or changing individual categories.
	_, _ = view.WxapiCapture(ctx, map[string]any{"request": true, "storage": true, "bridge": true})
	_, _ = view.CloudInstall(ctx)
	s.startNetworkCapture(ctx, conn)
	_, _ = view.UserscriptReloadFor(ctx, appid)
}

// dynamicTools are the debugger, interception and dynamic-analysis tools.
func (s *Service) dynamicTools() []toolkit.Tool {
	return []toolkit.Tool{
		Tool("cdp.breakpoint", s.breakpointTool),
		Tool("console.eval", s.consoleEvalTool),
		Tool("cdp_scripts", s.scriptsTool),
		Tool("fetch", s.fetchTool),
		Tool("platform.spoof", s.platformTool),
		Tool("userscript.add", s.userscriptAddTool),
		Tool("userscript.list", s.userscriptListTool),
		Tool("userscript.get", s.userscriptGetTool),
		Tool("userscript.update", s.userscriptUpdateTool),
		Tool("userscript.remove", s.userscriptRemoveTool),
		Tool("userscript.enable", s.userscriptEnabledTool(true)),
		Tool("userscript.disable", s.userscriptEnabledTool(false)),
		Tool("userscript.reload", s.userscriptReloadTool),
		Tool("wxapi.capture", s.wxapiCaptureTool),
		Tool("wxapi.list", s.wxapiListTool),
		Tool("wxapi.replay", s.wxapiReplayTool),
		Tool("wxapi.delete", s.wxapiDeleteTool),
		Tool("cloud_capture.install", s.cloudInstallTool),
		Tool("cloud_capture.list", s.cloudListTool),
		Tool("cloud_capture.replay", s.cloudReplayTool),
		Tool("cloud_capture.delete", s.cloudDeleteTool),
		Tool("route.list", s.routeListTool),
	}
}

func (s *Service) args(raw json.RawMessage) (map[string]any, error) {
	return cdpkit.Args(raw)
}

// view returns the dynamic manager pinned to the active applet's connection.
func (s *Service) view(ctx context.Context) (*dynamic.Manager, error) {
	conn, _, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	return s.dyn.WithCDP(conn), nil
}

func stringList(args map[string]any, key string) []string {
	if direct, ok := args[key].([]string); ok {
		return direct
	}
	raw, _ := args[key].([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if text, ok := item.(string); ok && text != "" {
			out = append(out, text)
		}
	}
	return out
}

func (s *Service) breakpointTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	conn, _, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	return s.bp.Call(ctx, conn, args)
}

func (s *Service) consoleEvalTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	conn, _, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	return console.Eval(ctx, conn, args)
}

func (s *Service) scriptsTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	conn, _, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	return console.Scripts(ctx, conn, args)
}

func (s *Service) fetchTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	conn, _, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	return s.fe.Call(ctx, conn, args)
}

func (s *Service) platformTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	if conn, _, cerr := s.connect(ctx); cerr == nil {
		return s.dyn.WithCDP(conn).PlatformSpoof(ctx, args)
	}
	// Without an applet the switch still persists for the next launch.
	return s.dyn.PlatformSpoof(ctx, args)
}

func (s *Service) userscriptAddTool(_ context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	return s.dyn.UserscriptAdd(args)
}

func (s *Service) userscriptListTool(context.Context, json.RawMessage) (any, error) {
	return s.dyn.UserscriptList()
}

func (s *Service) userscriptGetTool(_ context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	return s.dyn.UserscriptGet(cdpkit.Str(args, "id"))
}

func (s *Service) userscriptUpdateTool(_ context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	return s.dyn.UserscriptUpdate(args)
}

func (s *Service) userscriptRemoveTool(_ context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	return s.dyn.UserscriptRemove(cdpkit.Str(args, "id"))
}

func (s *Service) userscriptEnabledTool(enabled bool) toolkit.Handler {
	return func(_ context.Context, raw json.RawMessage) (any, error) {
		args, err := s.args(raw)
		if err != nil {
			return nil, err
		}
		return s.dyn.UserscriptSetEnabled(cdpkit.Str(args, "id"), enabled)
	}
}

func (s *Service) userscriptReloadTool(ctx context.Context, _ json.RawMessage) (any, error) {
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	return view.UserscriptReload(ctx)
}

func (s *Service) wxapiCaptureTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	return view.WxapiCapture(ctx, args)
}

func (s *Service) wxapiListTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	return view.WxapiList(ctx, cdpkit.Str(args, "category"))
}

func (s *Service) wxapiReplayTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	return view.WxapiReplay(ctx, args)
}

func (s *Service) wxapiDeleteTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	return view.WxapiDelete(ctx, stringList(args, "ids"))
}

func (s *Service) cloudInstallTool(ctx context.Context, _ json.RawMessage) (any, error) {
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	return view.CloudInstall(ctx)
}

func (s *Service) cloudListTool(ctx context.Context, _ json.RawMessage) (any, error) {
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	return view.CloudList(ctx)
}

func (s *Service) cloudReplayTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	return view.CloudReplay(ctx, args)
}

func (s *Service) cloudDeleteTool(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := s.args(raw)
	if err != nil {
		return nil, err
	}
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	return view.CloudDelete(ctx, stringList(args, "ids"))
}

func (s *Service) routeListTool(ctx context.Context, _ json.RawMessage) (any, error) {
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	return view.RouteList(ctx)
}
