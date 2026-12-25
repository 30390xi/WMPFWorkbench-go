package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"wmpf-lab/bridge"
	"wmpf-lab/session"
	"wmpf-lab/session/launch"
	"wmpf-lab/session/mcpserver"
)

// runtimePeer plays the runtime's browser process: it joins the bridge and
// answers every CDP command with the number 2.
func runtimePeer(t *testing.T, target string, events ...string) {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial("ws://"+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	go func() {
		seq := uint64(1)
		raw, _ := bridge.Encode(seq, "setupContext", "{}")
		if ws.WriteMessage(websocket.BinaryMessage, raw) != nil {
			return
		}
		for {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				return
			}
			frame, err := bridge.Decode(raw)
			if err != nil || frame.Category != "chromeDevtools" {
				continue
			}
			var command struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal([]byte(frame.Payload), &command) != nil || len(command.ID) == 0 {
				continue
			}
			if command.Method == "Runtime.evaluate" {
				for _, event := range events {
					seq++
					raw, _ = bridge.Encode(seq, "chromeDevtoolsResult", event)
					if ws.WriteMessage(websocket.BinaryMessage, raw) != nil {
						return
					}
				}
				events = nil
			}
			seq++
			raw, _ = bridge.Encode(seq, "chromeDevtoolsResult",
				`{"id":`+string(command.ID)+`,"result":{"result":{"type":"number","value":2}}}`)
			if ws.WriteMessage(websocket.BinaryMessage, raw) != nil {
				return
			}
		}
	}()
}

func newRuntime(t *testing.T) *Runtime {
	t.Helper()
	rt := New(Config{
		Host: session.Config{
			HostCommand:   []string{"python3", "../testdata/fakehost.py"},
			RootDir:       filepath.Join(t.TempDir(), "root"),
			RuntimeDir:    t.TempDir(),
			ClientVersion: 1,
			WorkDir:       filepath.Join(t.TempDir(), "work"),
		},
		TargetAddr: "127.0.0.1:0",
		Debug:      true,
		CDPAddr:    "127.0.0.1:0",
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		rt.Shutdown(ctx)
	})
	return rt
}

func writeLaunchConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "launch.bin")
	if err := os.WriteFile(path, []byte{0x0a, 0x01, 0x01}, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStartLaunchEvaluateShutdown(t *testing.T) {
	rt := newRuntime(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if status := rt.Status(ctx); status.Host != "stopped" || status.CDP != "disconnected" {
		t.Fatalf("initial status = %+v", status)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if rt.TargetAddress() == "" {
		t.Fatal("no target address after Start")
	}
	runtimePeer(t, rt.TargetAddress())

	if _, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: "wx1234567890abcdef", CfgPath: writeLaunchConfig(t), Timeout: 20 * time.Second}); err != nil {
		t.Fatal(err)
	}
	status := rt.Status(ctx)
	if !status.Ready || status.Host != "running" || status.AppID != "wx1234567890abcdef" || status.CDP != "connected" {
		t.Fatalf("status after launch = %+v", status)
	}
	evaluation, err := rt.Evaluate(ctx, "1+1", false)
	if err != nil || evaluation.Value != float64(2) || evaluation.Type != "number" {
		t.Fatalf("Evaluate = %+v, %v", evaluation, err)
	}
	if _, err := rt.Send(ctx, "Page.getFrameTree", nil); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("Page.getFrameTree = %v, want the bridge to refuse it", err)
	}

	if _, err := rt.SetWindowVisibility(ctx, "wx0000000000000000", true); err == nil {
		t.Fatal("another applet's session must not control this window")
	}
	if err := rt.CloseApplet(ctx, "wx0000000000000000", false); err != nil || !rt.Status(ctx).Ready {
		t.Fatalf("closing another applet changed active readiness: %v", err)
	}
	if err := rt.CloseApplet(ctx, "wx1234567890abcdef", true); err != nil {
		t.Fatal(err)
	}
	if status := rt.Status(ctx); status.Ready || status.AppID != "" {
		t.Fatalf("closed applet still active: %+v", status)
	}
	if _, err := rt.SetWindowVisibility(ctx, "", false); err == nil {
		t.Fatal("a closed applet must not control a window")
	}
	if err := rt.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if status := rt.Status(ctx); status.Host != "stopped" || status.CDP != "disconnected" {
		t.Fatalf("status after shutdown = %+v", status)
	}
	if _, err := rt.Evaluate(ctx, "1+1", false); err == nil {
		t.Fatal("Evaluate worked after shutdown")
	}
}

func TestLaunchTimesOutWithoutDebugChannel(t *testing.T) {
	rt := newRuntime(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: "wx1234567890abcdef", CfgPath: writeLaunchConfig(t), Timeout: 700 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "did not become debuggable") {
		t.Fatalf("Launch without a debug channel = %v", err)
	}
	// The applet started, so the host stays up and only the debug signals are missing.
	status := rt.Status(ctx)
	if status.Host != "running" || !status.Started || status.Ready {
		t.Fatalf("status = %+v", status)
	}
}

func TestDirectLaunchWithSavedLogin(t *testing.T) {
	const id = "wx1234567890abcdef"
	const entry = "pages/main?title=中文&next=%2Fhome"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pc_yyb_client/pcyyb_get_app_detail":
			w.Write([]byte(`{"code":0,"data":{"apps":{"one":{"pkg_name":"` + id + `","app_name":"Demo","status":1,"game_type":2}}}}`))
		case "/v3/pcyyb_encrypt_wx_mini_program_launch_param":
			var request map[string]string
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["app_id"] != id || request["entry_url"] != entry {
				t.Errorf("unexpected target or entry: %v, %v", request, err)
			}
			w.Write([]byte(`{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	for _, code := range []string{"0", "301"} {
		t.Run(code, func(t *testing.T) {
			rt := newRuntime(t)
			rt.cfg.Debug = code == "301"
			rt.cfg.Host.HostCommand = append(rt.cfg.Host.HostCommand, "-login-code", "0", "-launch-code", code)
			rt.cfg.AccountStore = t.TempDir()
			rt.cfg.AutoLogin = true
			rt.launcher = launch.New(launch.WithEndpoint(srv.URL))
			req := mcpserver.LaunchRequest{AppID: id, Entry: entry, Timeout: 3 * time.Second}
			if _, err := rt.Launch(t.Context(), req); err == nil || !strings.Contains(err.Error(), "saved login") || rt.Status(t.Context()).Host != "stopped" {
				t.Fatalf("before login: %v", err)
			}
			if err := rt.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			preLogin := rt.session()
			rt.cfg.AccountStore = twoHopAccount(t)
			_, err := rt.Launch(t.Context(), req)
			select {
			case <-preLogin.Done():
			default:
				t.Fatal("pre-login host survived the first saved login")
			}
			status := rt.Status(t.Context())
			if code == "301" {
				if err == nil || !strings.Contains(err.Error(), "code 301") || status.Host != "running" || status.Started || status.Ready || status.AppID != "" {
					t.Fatalf("host refusal hidden or reported as running: %v, %+v", err, status)
				}
				got, err := rt.readTrace(t.Context(), json.RawMessage(`{"limit":1}`))
				if err != nil {
					t.Fatal(err)
				}
				steps := got.(map[string]any)["steps"].([]nativeStep)
				if len(steps) != 1 || steps[0].Action != "applet_event" || steps[0].Code != 301 || steps[0].Result != "failed" {
					t.Fatalf("missing native refusal in trace: %+v", steps)
				}
			} else if err != nil || !status.Started || status.AppID != id || status.Ready || status.CDP != "disabled" || rt.TargetAddress() != "" {
				t.Fatalf("native launch: %v, %+v", err, status)
			}
		})
	}
}

func TestLaunchWithAccountStore(t *testing.T) {
	const id = "wx1234567890abcdef"
	const entry = "pages/main"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pc_yyb_client/pcyyb_get_app_detail":
			_, _ = w.Write([]byte(`{"code":0,"data":{"apps":{"one":{"pkg_name":"` + id + `","app_name":"Demo","status":1,"game_type":2}}}}`))
		case "/v3/pcyyb_encrypt_wx_mini_program_launch_param":
			_, _ = w.Write([]byte(`{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`))
		case "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth":
			_, _ = w.Write([]byte(`{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["dGlja2V0"]}}}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := t.TempDir()
	accountJSON := `{"schema":2,"account":{"nick_name":"Tester","openid":"open-1","identity":"appstore:open-1","provider":"appstore","device":"default","session":{"launch_buffer":"bGF1bmNo","expire_time":1900000000,"credentials":{"provider":"appstore","access_token":"access-1","open_id":"open-1","refresh_token":"refresh-1","login_type":"WX","scope":"snsapi_runtime_pcsdk","cookies":[["accesstoken","access-1"]],"extra":{}}}}}`
	if err := os.WriteFile(filepath.Join(store, "account.json"), []byte(accountJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := newRuntime(t)
	rt.cfg.Debug = false
	rt.cfg.AccountStore = store
	rt.cfg.AutoLogin = true
	rt.cfg.Host.HostCommand = append(rt.cfg.Host.HostCommand, "-login-code", "0")
	rt.launcher = launch.New(launch.WithEndpoint(srv.URL))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: id, Entry: entry, Timeout: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	status := rt.Status(ctx)
	if !status.Started || status.AppID != id || status.Host != "running" {
		t.Fatalf("status = %+v", status)
	}
	loginPath := filepath.Join(rt.cfg.Host.WorkDir, "login.txt")
	if data, err := os.ReadFile(loginPath); err != nil || string(data) != "dGlja2V0" {
		t.Fatalf("login ticket = %q, err=%v", data, err)
	}
}

func TestLaunchSwitchesAccountInsteadOfReusingOldHost(t *testing.T) {
	const id = "wx1234567890abcdef"
	const entry = "pages/main"
	tickets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pc_yyb_client/pcyyb_get_app_detail":
			_, _ = w.Write([]byte(`{"code":0,"data":{"apps":{"one":{"pkg_name":"` + id + `","app_name":"Demo","status":1,"game_type":2}}}}`))
		case "/v3/pcyyb_encrypt_wx_mini_program_launch_param":
			_, _ = w.Write([]byte(`{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`))
		case "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth":
			tickets++
			ticket := "dGlja2V0LTE="
			if tickets > 1 {
				ticket = "dGlja2V0LTI="
			}
			_, _ = w.Write([]byte(`{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["` + ticket + `"]}}}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := t.TempDir()
	accountJSON := func(openID, identity, token string) string {
		return `{"schema":2,"account":{"nick_name":"` + openID + `","openid":"` + openID + `","identity":"` + identity + `","provider":"appstore","device":"default","session":{"launch_buffer":"bGF1bmNo","expire_time":1900000000,"credentials":{"provider":"appstore","access_token":"` + token + `","open_id":"` + openID + `","refresh_token":"refresh-` + openID + `","login_type":"WX","scope":"snsapi_runtime_pcsdk","cookies":[["accesstoken","` + token + `"]],"extra":{}}}}}`
	}
	accountPath := filepath.Join(store, "account.json")
	if err := os.WriteFile(accountPath, []byte(accountJSON("open-1", "appstore:open-1", "access-1")), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := newRuntime(t)
	rt.cfg.Debug = false
	rt.cfg.AccountStore = store
	rt.cfg.AutoLogin = true
	rt.cfg.Host.HostCommand = append(rt.cfg.Host.HostCommand, "-login-code", "0")
	rt.launcher = launch.New(launch.WithEndpoint(srv.URL))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	first, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: id, Entry: entry, Timeout: 5 * time.Second})
	if err != nil || first.Reused {
		t.Fatalf("first launch: %+v err=%v", first, err)
	}
	loginPath := filepath.Join(rt.cfg.Host.WorkDir, "login.txt")
	if data, err := os.ReadFile(loginPath); err != nil || string(data) != "dGlja2V0LTE=" {
		t.Fatalf("first ticket = %q err=%v", data, err)
	}

	// Switch the active account while the old applet is still running; a
	// launch with reuse_if_running must restart with the new account's ticket.
	if err := os.WriteFile(accountPath, []byte(accountJSON("open-2", "appstore:open-2", "access-2")), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: id, Entry: entry, Reuse: true, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if second.Reused {
		t.Fatal("launch reused the applet started under the previous account")
	}
	if data, err := os.ReadFile(loginPath); err != nil || string(data) != "dGlja2V0LTI=" {
		t.Fatalf("second ticket = %q err=%v, want ticket for the switched account", data, err)
	}
	if status := rt.Status(ctx); !status.Started || status.AppID != id || status.Host != "running" {
		t.Fatalf("status after account switch = %+v", status)
	}
}

func TestPoolLaunchReplacesAccountSessionsOnSwitch(t *testing.T) {
	const id = "wx1234567890abcdef"
	tickets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pc_yyb_client/pcyyb_get_app_detail":
			_, _ = w.Write([]byte(`{"code":0,"data":{"apps":{"one":{"pkg_name":"` + id + `","app_name":"Demo","status":1,"game_type":2}}}}`))
		case "/v3/pcyyb_encrypt_wx_mini_program_launch_param":
			_, _ = w.Write([]byte(`{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`))
		case "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth":
			tickets++
			ticket := "dGlja2V0LTE="
			if tickets > 1 {
				ticket = "dGlja2V0LTI="
			}
			_, _ = w.Write([]byte(`{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["` + ticket + `"]}}}}`))
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	store := t.TempDir()
	accountJSON := func(openID, identity, token string) string {
		return `{"schema":2,"account":{"nick_name":"` + openID + `","openid":"` + openID + `","identity":"` + identity + `","provider":"appstore","device":"default","session":{"launch_buffer":"bGF1bmNo","expire_time":1900000000,"credentials":{"provider":"appstore","access_token":"` + token + `","open_id":"` + openID + `","refresh_token":"r","login_type":"WX","scope":"snsapi_runtime_pcsdk","cookies":[["accesstoken","` + token + `"]],"extra":{}}}}}`
	}
	accountPath := filepath.Join(store, "account.json")
	if err := os.WriteFile(accountPath, []byte(accountJSON("open-1", "appstore:open-1", "access-1")), 0o600); err != nil {
		t.Fatal(err)
	}
	p := NewPool(Config{
		Host: session.Config{
			HostCommand:   []string{"python3", "../testdata/fakehost.py", "-login-code", "0"},
			RootDir:       filepath.Join(t.TempDir(), "root"),
			RuntimeDir:    t.TempDir(),
			ClientVersion: 1,
			WorkDir:       filepath.Join(t.TempDir(), "work"),
		},
		TargetAddr:   "127.0.0.1:0",
		CDPAddr:      "127.0.0.1:0",
		AccountStore: store,
		AutoLogin:    true,
	})
	p.base.launcher = launch.New(launch.WithEndpoint(srv.URL))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = p.Shutdown(ctx)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	first, err := p.Launch(ctx, mcpserver.LaunchRequest{AppID: id, Timeout: 5 * time.Second})
	if err != nil || first.Reused {
		t.Fatalf("first pool launch: %+v err=%v", first, err)
	}
	if status := p.Status(ctx); len(status.Sessions) != 1 {
		t.Fatalf("sessions after first launch = %+v", status.Sessions)
	}
	if err := os.WriteFile(accountPath, []byte(accountJSON("open-2", "appstore:open-2", "access-2")), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := p.Launch(ctx, mcpserver.LaunchRequest{AppID: id, Reuse: true, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if second.Reused {
		t.Fatal("pool launch reused the session from the previous account")
	}
	// App Store accounts keep the default work dir, so the second host
	// generation overwrites login.txt with the switched account's ticket.
	loginPath := filepath.Join(p.cfg.Host.WorkDir, "login.txt")
	if data, err := os.ReadFile(loginPath); err != nil || string(data) != "dGlja2V0LTI=" {
		t.Fatalf("second ticket = %q err=%v", data, err)
	}
	if status := p.Status(ctx); len(status.Sessions) != 1 || status.Sessions[0].AppID != id {
		t.Fatalf("sessions after account switch = %+v", status.Sessions)
	}
}

func TestScopedRuntimePathIsolatesPcmgrProfiles(t *testing.T) {
	scope := "pcmgr-0123456789abcdef"
	if got := scopedRuntimePath("/home/u/.wmpf-lab/root", scope); got != "/home/u/.wmpf-lab/root-"+scope {
		t.Fatalf("root = %q", got)
	}
	if got := scopedRuntimePath("/home/u/.wmpf-lab/work", scope); got != "/home/u/.wmpf-lab/work-"+scope {
		t.Fatalf("work = %q", got)
	}
	if got := scopedRuntimePath("/home/u/.wmpf-lab/root", ""); got != "/home/u/.wmpf-lab/root" {
		t.Fatalf("empty scope changed path: %q", got)
	}
}

func TestLaunchDiscardsInvalidSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
		code int
	}{
		{"not logged in", []string{"-login-code", "0", "-launch-code", "101"}, "kNotLoggedIn", 101},
		{"host disconnected", []string{"-login-code", "0", "-launch-code", "200"}, "kHostUnexpectedMojoBroken", 200},
		{"login rejected", []string{"-login-code", "17"}, "refused the login: code 17", 0},
		{"host exited", []string{"-login-code", "0", "-exit-on-launch"}, "host exited", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := newRuntime(t)
			rt.cfg.Debug = false
			rt.cfg.AutoLogin = true
			rt.cfg.AccountStore = t.TempDir()
			command := rt.cfg.Host.HostCommand
			rt.cfg.Host.HostCommand = append(command, tc.args...)
			cfg := writeLaunchConfig(t)
			const id = "wx1234567890abcdef"
			req := mcpserver.LaunchRequest{AppID: id, CfgPath: cfg, Timeout: 3 * time.Second}
			_, err := rt.Launch(t.Context(), req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("unexpected initial result: %v", err)
			}
			if got := rt.Status(t.Context()); got.Host != "stopped" || got.Started || got.Ready {
				t.Fatalf("invalid host retained: %+v", got)
			}
			got, err := rt.readTrace(t.Context(), json.RawMessage(`{"limit":1}`))
			if err != nil {
				t.Fatal(err)
			}
			steps := got.(map[string]any)["steps"].([]nativeStep)
			if len(steps) != 1 || steps[0].Result != "failed" || steps[0].Code != tc.code {
				t.Fatalf("lost launch failure: %+v", steps)
			}
			rt.cfg.Host.HostCommand = append(command, "-login-code", "0")
			if _, err := rt.Launch(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if got := rt.Status(t.Context()); !got.Started || got.AppID != id {
				t.Fatalf("fresh launch failed: %+v", got)
			}
		})
	}
}

func TestLateCallbackCannotCompleteNextLaunch(t *testing.T) {
	rt := newRuntime(t)
	rt.cfg.Debug = false
	command := rt.cfg.Host.HostCommand
	rt.cfg.Host.HostCommand = append(command, "-defer-first-result")
	const id = "wx1234567890abcdef"
	cfg := writeLaunchConfig(t)
	if _, err := rt.Launch(t.Context(), mcpserver.LaunchRequest{AppID: id, CfgPath: cfg, Timeout: time.Second}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout waiting for native result: %v", err)
	}
	steps := rt.trace.steps
	if len(steps) == 0 || steps[len(steps)-1].Action != "applet_event" {
		t.Fatalf("did not reach the native callback wait: %+v", steps)
	}
	// The old host would deliver its delayed success when it sees this request.
	rt.cfg.Host.HostCommand = command
	if err := os.Truncate(cfg, 0); err != nil {
		t.Fatal(err)
	}
	_, err := rt.Launch(t.Context(), mcpserver.LaunchRequest{AppID: id, CfgPath: cfg, Timeout: 3 * time.Second})
	var failed *session.LaunchError
	if !errors.As(err, &failed) || failed.Code != 2 || rt.Status(t.Context()).Started {
		t.Fatalf("second launch must report its own invalid configuration: %v", err)
	}
}

func TestCancelAfterLaunchAcknowledgement(t *testing.T) {
	rt := newRuntime(t)
	rt.cfg.Debug = false
	rt.cfg.Host.HostCommand = append(rt.cfg.Host.HostCommand, "-defer-first-result")
	if err := rt.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	host := rt.session()
	events, unsubscribe := host.Subscribe()
	defer unsubscribe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for {
			select {
			case e := <-events:
				if e.Name == "command" && e.Cmd == "LAUNCH" && e.Accepted {
					cancel()
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	_, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: "wx1234567890abcdef", CfgPath: writeLaunchConfig(t), Timeout: 3 * time.Second})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled launch: %v", err)
	}
	select {
	case <-host.Done():
	default:
		t.Fatal("cancelled launch left the host running")
	}
	if dirs, err := filepath.Glob(filepath.Join(rt.cfg.Host.WorkDir, "cmd-*")); err != nil || len(dirs) != 0 {
		t.Fatalf("command directories after cancellation: %v, %v", dirs, err)
	}
}

func TestStartReplacesExitedHost(t *testing.T) {
	rt := newRuntime(t)
	rt.cfg.Debug = false
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rt.session().Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: "wx1234567890abcdef", CfgPath: writeLaunchConfig(t), Timeout: 3 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if !rt.Status(ctx).Started {
		t.Fatal("exited host was not replaced")
	}
}

func TestOnlineLaunchStopsBeforeConfigurationOnLoginFailure(t *testing.T) {
	for _, code := range []string{"17", "timeout"} {
		t.Run(code, func(t *testing.T) {
			rt := newRuntime(t)
			rt.cfg.Debug = false
			rt.cfg.AccountStore = twoHopAccount(t)
			want := "refused the login: code 17"
			if code == "timeout" {
				rt.cfg.Host.LoginTimeout = 100 * time.Millisecond
				want = "no login result"
			} else {
				rt.cfg.Host.HostCommand = append(rt.cfg.Host.HostCommand, "-login-code", code)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth" {
					http.NotFound(w, r)
					return
				}
				t.Error("contacted launch provider before host login succeeded")
				http.Error(w, "unexpected request", http.StatusBadRequest)
			}))
			defer srv.Close()
			rt.launcher = launch.New(launch.WithEndpoint(srv.URL))
			_, err := rt.Launch(t.Context(), mcpserver.LaunchRequest{AppID: "wx1234567890abcdef", Timeout: 3 * time.Second})
			if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "fake login") {
				t.Fatalf("unexpected login error: %v", err)
			}
			if steps := rt.trace.steps; len(steps) != 1 || steps[0].Action != "login" || steps[0].Result != "failed" {
				t.Fatalf("unexpected login trace: %+v", steps)
			}
		})
	}
}

func TestOnlineLaunchRequiresSavedLogin(t *testing.T) {
	rt := newRuntime(t)
	_, err := rt.Launch(t.Context(), mcpserver.LaunchRequest{AppID: "wx1234567890abcdef", Timeout: 3 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "-store") || rt.Status(t.Context()).Host != "stopped" {
		t.Fatalf("online launch without credentials = %v", err)
	}
}

// stopOnCleanup shuts a runtime down when the test ends.
func stopOnCleanup(t *testing.T, rt *Runtime) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		rt.Shutdown(ctx)
	})
}

// recordingHost is a shell wrapper around the fake host that first writes its
// arguments to file, one per line. The file appears complete.
func recordingHost(t *testing.T, file string) string {
	t.Helper()
	fake, err := filepath.Abs("../testdata/fakehost.py")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(t.TempDir(), "host.sh")
	script := "#!/bin/sh\ntmp=$(mktemp)\nfor arg in \"$@\"; do printf '%s\\n' \"$arg\" >> \"$tmp\"; done\n" +
		"mv \"$tmp\" " + file + "\nexec python3 " + fake + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

// readWhenPresent reads file once it exists, and gives up with the last error
// after wait.
func readWhenPresent(file string, wait time.Duration) ([]byte, error) {
	deadline := time.Now().Add(wait)
	for {
		raw, err := os.ReadFile(file)
		if err == nil || time.Now().After(deadline) {
			return raw, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A credentials file makes every start mint a login buffer first. The host is
// started with it, and a refused mint fails the start before any host runs.
func TestStartUsesAccountStoreAndDetectsDeletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	work := filepath.Join(t.TempDir(), "work")
	argv := filepath.Join(t.TempDir(), "argv")
	host := session.Config{
		HostCommand:   []string{recordingHost(t, argv)},
		RootDir:       filepath.Join(t.TempDir(), "root"),
		RuntimeDir:    t.TempDir(),
		ClientVersion: 1,
		WorkDir:       work,
	}
	rt := New(Config{Host: host, TargetAddr: "127.0.0.1:0", CDPAddr: "127.0.0.1:0",
		AccountStore: twoHopAccount(t)})
	stopOnCleanup(t, rt)
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	rt.launcher = launch.New(launch.WithEndpoint(srv.URL))
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// Start returns once the host is spawned; the wrapper records its arguments
	// before it runs the fake host.
	raw, err := readWhenPresent(argv, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if want := "-login-buffer\n" + filepath.Join(work, "login.txt") + "\n"; !strings.Contains(string(raw), want) {
		t.Fatalf("host arguments %q do not pass %q", raw, want)
	}

	if rt.accountChangedForHost(context.Background()) {
		t.Fatal("unchanged account treated as deleted")
	}
	if err := os.Remove(filepath.Join(rt.cfg.AccountStore, "account.json")); err != nil {
		t.Fatal(err)
	}
	if !rt.accountChangedForHost(context.Background()) {
		t.Fatal("deleted account left reusable host")
	}
	if _, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: "wx1234567890abcdef", Reuse: true, Timeout: 3 * time.Second}); err == nil || rt.Status(ctx).Host != "stopped" {
		t.Fatalf("deleted account did not block launch: %v", err)
	}
}
