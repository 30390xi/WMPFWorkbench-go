//go:build unix

package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"wmpf-lab/bridge"
	"wmpf-lab/session/launch"
	"wmpf-lab/session/mcpserver"
)

func attachTwoHopPeer(t *testing.T, target string, success bool, seen *[]string, mu *sync.Mutex) func(targetAddr string) {
	return func(targetAddr string) {
		ws, _, err := websocket.DefaultDialer.Dial("ws://"+targetAddr, nil)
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
					Params struct {
						Expression string `json:"expression"`
					} `json:"params"`
				}
				if json.Unmarshal([]byte(frame.Payload), &command) != nil || len(command.ID) == 0 {
					continue
				}
				value := any(float64(2))
				if command.Method == "Runtime.evaluate" {
					expr := command.Params.Expression
					switch {
					case strings.Contains(expr, "b.invoke('navigateToMiniProgram'"):
						mu.Lock()
						*seen = append(*seen, "trigger:"+expr)
						mu.Unlock()
						value = map[string]any{"ok": true, "target": target, "api": "WeixinJSBridge.invoke", "frame": 1, "hasWxNavigate": true}
					case strings.Contains(expr, "w.__wmpfTwoHop) return"):
						value = map[string]any{"target": target, "state": "fail", "callback": true, "ok": success, "errMsg": "navigateToMiniProgram:fail test"}
						if success {
							value = map[string]any{"target": target, "state": "success", "callback": true, "ok": true, "errMsg": "navigateToMiniProgram:ok"}
						}
					case strings.Contains(expr, "__wxConfig"):
						value = []any{"wx1644df8e4fe6f725", target}
					}
				}
				seq++
				body, _ := json.Marshal(map[string]any{"id": command.ID, "result": map[string]any{"result": map[string]any{"type": "object", "value": value}}})
				raw, _ = bridge.Encode(seq, "chromeDevtoolsResult", string(body))
				if ws.WriteMessage(websocket.BinaryMessage, raw) != nil {
					return
				}
			}
		}()
	}
}

func twoHopAccount(t *testing.T) string {
	t.Helper()
	store := t.TempDir()
	accountJSON := `{"schema":2,"account":{"nick_name":"Tester","openid":"open-1","identity":"appstore:open-1","provider":"appstore","device":"default","session":{"launch_buffer":"bGF1bmNo","expire_time":1900000000,"credentials":{"provider":"appstore","access_token":"access-1","open_id":"open-1","refresh_token":"refresh-1","login_type":"WX","scope":"snsapi_runtime_pcsdk","cookies":[["accesstoken","access-1"]],"extra":{}}}}}`
	if err := os.WriteFile(filepath.Join(store, "account.json"), []byte(accountJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestUnlistedLaunchUsesTwoHopBridge(t *testing.T) {
	const target = "wx1234567890abcdef"
	const bridgeID = "wx1644df8e4fe6f725"
	var launchMu sync.Mutex
	launched := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pc_yyb_client/pcyyb_get_app_detail":
			var req struct {
				PkgName string `json:"pkg_name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.PkgName == bridgeID {
				_, _ = w.Write([]byte(`{"code":0,"data":{"apps":{"one":{"pkg_name":"` + bridgeID + `","app_name":"Bridge","status":1,"game_type":2}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"apps":{}}}`))
		case "/v3/pcyyb_encrypt_wx_mini_program_launch_param":
			var req struct {
				AppID string `json:"app_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			launchMu.Lock()
			launched = append(launched, req.AppID)
			launchMu.Unlock()
			_, _ = w.Write([]byte(`{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`))
		case "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth":
			_, _ = w.Write([]byte(`{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["dGlja2V0"]}}}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newRuntime(t)
	rt.cfg.Debug = true
	rt.cfg.AccountStore = twoHopAccount(t)
	rt.cfg.AutoLogin = true
	rt.cfg.Host.JumpLib = filepath.Join(t.TempDir(), "libwmpf_jump.so")
	rt.cfg.Host.HostCommand = append(rt.cfg.Host.HostCommand, "-login-code", "0")
	rt.launcher = launch.New(launch.WithEndpoint(srv.URL))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seen := []string{}
	attachTwoHopPeer(t, target, true, &seen, &mu)(rt.TargetAddress())

	res, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: target, Entry: "pages/main", Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("two-hop launch: %v", err)
	}
	if res.LaunchMode != "two_hop" || !res.Jumped || res.RequestedAppID != target || res.ActiveAppID != target || res.ListingState != "unlisted" {
		t.Fatalf("launch result = %+v", res)
	}
	if !res.Started || res.AppID != target || res.Host != "running" {
		t.Fatalf("status after two-hop = %+v", res.Status)
	}
	launchMu.Lock()
	got := append([]string(nil), launched...)
	launchMu.Unlock()
	if len(got) == 0 || got[0] != bridgeID {
		t.Fatalf("minted launch appids = %v, want bridge %s first", got, bridgeID)
	}
	mu.Lock()
	trigger := ""
	for _, s := range seen {
		if strings.HasPrefix(s, "trigger:") {
			trigger = s
		}
	}
	mu.Unlock()
	if !strings.Contains(trigger, target) {
		t.Fatalf("trigger expression did not carry target: %q", trigger)
	}
	if _, err := os.Stat(filepath.Join(rt.cfg.Host.WorkDir, "jump-target.txt")); !os.IsNotExist(err) {
		t.Fatalf("jump target file was not disarmed: %v", err)
	}
	rt.op.Lock()
	jumpLib := rt.jumpLib
	rt.op.Unlock()
	if jumpLib == "" {
		t.Fatal("expected runtime to configure a jump library")
	}
}

func TestTwoHopFailureReportsStageAndDisarms(t *testing.T) {
	const bridgeID = "wx1644df8e4fe6f725"
	const target = "wx1234567890abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pc_yyb_client/pcyyb_get_app_detail":
			var req struct {
				PkgName string `json:"pkg_name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.PkgName == bridgeID {
				_, _ = w.Write([]byte(`{"code":0,"data":{"apps":{"one":{"pkg_name":"` + bridgeID + `","app_name":"Bridge","status":1,"game_type":2}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"apps":{}}}`))
		case "/v3/pcyyb_encrypt_wx_mini_program_launch_param":
			_, _ = w.Write([]byte(`{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	rt := newRuntime(t)
	rt.cfg.Debug = true
	rt.cfg.AccountStore = twoHopAccount(t)
	rt.cfg.AutoLogin = true
	rt.cfg.Host.JumpLib = filepath.Join(t.TempDir(), "libwmpf_jump.so")
	rt.cfg.Host.HostCommand = append(rt.cfg.Host.HostCommand, "-login-code", "0", "-launch-code", "0")
	rt.launcher = launch.New(launch.WithEndpoint(srv.URL))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seen := []string{}
	attachTwoHopPeer(t, target, false, &seen, &mu)(rt.TargetAddress())
	_, err := rt.Launch(ctx, mcpserver.LaunchRequest{AppID: target, Timeout: 5 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "stage=jump") {
		t.Fatalf("failure = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(rt.cfg.Host.WorkDir, "jump-target.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("jump target file survived failed launch: %v", statErr)
	}
	if status := rt.Status(ctx); status.Host != "stopped" {
		t.Fatalf("host status after failed two-hop = %+v", status)
	}
}
