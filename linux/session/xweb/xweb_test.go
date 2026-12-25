package xweb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// fakeServer answers requests through handle; push sends an event to the client.
func fakeServer(t *testing.T, handle func(r request) (result any, errMsg string)) (url string, push func(msg any)) {
	t.Helper()
	var (
		up     websocket.Upgrader
		slot   atomic.Pointer[websocket.Conn]
		writes sync.Mutex
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		slot.Store(conn)
		for {
			var req request
			if conn.ReadJSON(&req) != nil {
				return
			}
			result, errMsg := handle(req)
			writes.Lock()
			if errMsg != "" {
				conn.WriteJSON(map[string]any{"id": req.ID, "error": map[string]string{"message": errMsg}})
			} else {
				conn.WriteJSON(map[string]any{"id": req.ID, "result": result})
			}
			writes.Unlock()
		}
	}))
	t.Cleanup(srv.Close)
	push = func(msg any) {
		for range 200 {
			if conn := slot.Load(); conn != nil {
				writes.Lock()
				defer writes.Unlock()
				conn.WriteJSON(msg)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Error("the client never connected")
	}
	return "ws" + strings.TrimPrefix(srv.URL, "http"), push
}

func dial(t *testing.T, url string) *Client {
	t.Helper()
	c, err := Dial(context.Background(), Endpoint{Endpoint: url})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestCallReturnsResultAndError(t *testing.T) {
	var got request
	url, _ := fakeServer(t, func(r request) (any, string) {
		if r.Method == "XWeb.LaunchApplet" {
			got = r
			return map[string]any{"app_id": "wx1"}, ""
		}
		return nil, "小程序启动失败: Failed"
	})
	c := dial(t, url)

	result, err := c.Call(context.Background(), "XWeb.LaunchApplet", LaunchParams{AppID: "wxacdc0917b2fdfe6e", VersionType: 2})
	if err != nil {
		t.Fatalf("LaunchApplet: %v", err)
	}
	var back struct {
		AppID string `json:"app_id"`
	}
	if err := json.Unmarshal(result, &back); err != nil || back.AppID != "wx1" {
		t.Fatalf("result %s (%v)", result, err)
	}
	if got.Method != "XWeb.LaunchApplet" || string(got.Params) != `{"app_id":"wxacdc0917b2fdfe6e","version_type":2}` {
		t.Fatalf("the server got %s %s", got.Method, got.Params)
	}

	_, err = c.Call(context.Background(), "XWeb.RouteToPage", struct{}{})
	var re *ReplyError
	if !errors.As(err, &re) || re.Method != "XWeb.RouteToPage" || re.Message != "小程序启动失败: Failed" || !loggingIn(err) {
		t.Fatalf("error %v", err)
	}
}

func TestLaunchRetriesTheLoginFailure(t *testing.T) {
	calls := 0
	url, _ := fakeServer(t, func(r request) (any, string) {
		calls++
		if calls < 3 {
			return nil, "小程序启动失败: Failed"
		}
		return map[string]any{"ok": true}, ""
	})
	c := dial(t, url)
	c.retryDelay = time.Millisecond

	result, err := c.Launch(context.Background(), LaunchParams{AppID: "wx1"})
	if err != nil || string(result) != `{"ok":true}` {
		t.Fatalf("Launch gave %s, %v after %d calls", result, err, calls)
	}
	if calls != 3 {
		t.Fatalf("%d calls", calls)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Launch(ctx, LaunchParams{AppID: "wx1"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled launch returned %v", err)
	}
}

func TestLaunchGivesUpAfterAMinuteOfLoginFailures(t *testing.T) {
	url, _ := fakeServer(t, func(request) (any, string) { return nil, "小程序启动失败: Failed" })
	c := dial(t, url)
	c.retryDelay, c.launchRetryFor = 0, 10*time.Millisecond
	started := time.Now()
	_, err := c.Launch(context.Background(), LaunchParams{AppID: "wx1"})
	if !loggingIn(err) || time.Since(started) > 5*time.Second {
		t.Fatalf("Launch returned %v after %v", err, time.Since(started))
	}
}

func TestEventsReachSubscribersAndCallsStillAnswer(t *testing.T) {
	url, push := fakeServer(t, func(request) (any, string) { return map[string]any{"done": true}, "" })
	c := dial(t, url)
	events := c.Events()

	push(map[string]any{"method": "XWeb.AppletOpened", "params": map[string]any{"app_id": "wx2"}})
	result, err := c.Call(context.Background(), "XWeb.GetAppletPageInfo", struct{}{})
	if err != nil || string(result) != `{"done":true}` {
		t.Fatalf("call gave %s, %v", result, err)
	}
	select {
	case ev := <-events:
		var head struct {
			Method string `json:"method"`
		}
		if json.Unmarshal(ev, &head) != nil || head.Method != "XWeb.AppletOpened" {
			t.Fatalf("event %s", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the event never arrived")
	}
}

func TestServerHangupFailsTheWaitingCall(t *testing.T) {
	url, _ := fakeServer(t, func(request) (any, string) { return map[string]any{}, "" })
	c := dial(t, url)
	// Drop the connection under the client: a hung-up reader fails pending calls.
	c.conn.Close()

	_, err := c.Call(context.Background(), "XWeb.getCapabilities", struct{}{})
	if !errors.Is(err, errClosed) {
		t.Fatalf("a call on a hung-up connection returned %v", err)
	}
}

func TestReadEndpointMatchesTheBrowser(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, EndpointFile)
	if _, err := ReadEndpoint(42, path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing announcement gave %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"pid":41,"endpoint":"ws://127.0.0.1:1/x?token=t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadEndpoint(42, path); err == nil || !strings.Contains(err.Error(), "names pid 41") {
		t.Fatalf("another browser's announcement gave %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"pid":42,"endpoint":"ws://127.0.0.1:1/x?token=t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ep, err := ReadEndpoint(42, path, filepath.Join(dir, "other"))
	if err != nil || ep.Endpoint != "ws://127.0.0.1:1/x?token=t" {
		t.Fatalf("ReadEndpoint gave %+v, %v", ep, err)
	}

	t.Setenv("TMPDIR", dir)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := FindEndpoint(ctx, 43); err == nil {
		t.Fatal("FindEndpoint returned without an announcement")
	}
	ep, err = FindEndpoint(context.Background(), 42)
	if err != nil {
		t.Fatalf("FindEndpoint: %v", err)
	}
	if paths := EndpointPaths(); len(paths) != 2 || paths[0] != path {
		t.Fatalf("EndpointPaths gave %v", paths)
	}
}

func TestRequestServerWritesTheTrigger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trigger")
	if err := RequestServer(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "1\n" {
		t.Fatalf("trigger %q, %v", data, err)
	}
}
