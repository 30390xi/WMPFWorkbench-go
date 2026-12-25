package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"wmpf-lab/session/profile"
)

func TestCatalogWithoutHostOrLogin(t *testing.T) {
	t.Setenv(profile.Env, t.TempDir())
	opts, err := resolve(mcpOptions{})
	if err != nil {
		t.Fatal(err)
	}
	const app = "wx0123456789abcdef"
	local := filepath.Join(opts.root, "users", "0123456789abcdef0123456789abcdef", "applet", "local", app)
	if err := os.MkdirAll(local, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "meta.json"), []byte(`{"app_name":"本地日历"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := newServer(opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, c := mcp.NewInMemoryTransports()
	go func() { _ = server.Run(ctx, s) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "catalog-test", Version: "1"}, nil)
	conn, err := client.Connect(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	list, err := conn.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"decrypt_wxapkg", "export_local_project", "export_local_status", "export_mini_program", "export_status", "extract_api_surface", "get_app_detail", "index", "login", "login_status", "netlog", "package.resolve", "route.list", "scan.report", "scan.rules", "scan.run", "search_mini_programs"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools without host = %v, want %v", names, want)
	}
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, err := conn.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Fatalf("%s: %v", name, res.Content)
		}
		return res.StructuredContent.(map[string]any)
	}
	status := call("login_status", nil)
	diagnostic, _ := status["diagnostic"].(map[string]any)
	if status["state"] != "unknown" || status["complete"] != false || status["ok"] != false ||
		diagnostic["code"] != "unavailable" || status["checked_online"] != false {
		t.Fatalf("status = %v", status)
	}
	if idx := call("index", map[string]any{"action": "rebuild"}); idx["app_count"] != float64(1) {
		t.Fatalf("index = %v", idx)
	}
	if result := call("package.resolve", map[string]any{"appid": app}); result["indexed"] != true || result["status"] != "no_package" {
		t.Fatalf("catalog metadata without package: %+v", result)
	}
	res := call("search_mini_programs", map[string]any{"keyword": "日历", "source": "offline"})
	if res["hits"] != float64(1) || res["items"].([]any)[0].(map[string]any)["appid"] != app {
		t.Fatalf("offline result = %v", res)
	}
	res = call("search_mini_programs", map[string]any{"keyword": "日历", "source": "yyb"})
	if res["grade"] != "blocked" || res["error"] == nil {
		t.Fatalf("missing login should be explicit, got %v", res)
	}
}

func TestCatalogUsesExternalWXSearch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake executable requires a Unix shell")
	}
	t.Setenv(profile.Env, t.TempDir())
	store := filepath.Join(t.TempDir(), "wx-dump")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	accountJSON := `{"schema":2,"account":{"nick_name":"Tester","openid":"open-1","identity":"appstore:open-1","provider":"appstore","device":"default","session":{"launch_buffer":"bGF1bmNo","expire_time":1900000000,"credentials":{"provider":"appstore","access_token":"access-1","open_id":"open-1","refresh_token":"refresh-1","login_type":"WX","scope":"snsapi_runtime_pcsdk","cookies":[["accesstoken","access-1"]],"extra":{}}}}}`
	accountPath := filepath.Join(store, "account.json")
	if err := os.WriteFile(accountPath, []byte(accountJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "wx-search.log")
	exe := filepath.Join(t.TempDir(), "wx-search")
	script := "#!/bin/sh\n" +
		`printf '%s\n' "$*" > "$FAKE_LOG"` + "\n" +
		`printf 'WXAPKG_REMOTE_HOME=%s\n' "$WXAPKG_REMOTE_HOME" >> "$FAKE_LOG"` + "\n" +
		`printf '%s\n' '{"ok":true,"source":"wechat","keyword":"记账","count":1,"items":[{"appid":"wx0123456789abcdef","name":"记账助手","username":"gh_a@app","desc":"d","icon":"i","refer":"r"}]}'` + "\n"
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_LOG", logPath)
	opts, err := resolve(mcpOptions{store: store, wxSearch: exe})
	if err != nil {
		t.Fatal(err)
	}
	server, err := newServer(opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, c := mcp.NewInMemoryTransports()
	go func() { _ = server.Run(ctx, s) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "catalog-test", Version: "1"}, nil)
	conn, err := client.Connect(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	res, err := conn.CallTool(ctx, &mcp.CallToolParams{Name: "search_mini_programs", Arguments: map[string]any{"keyword": "记账", "source": "wechat", "limit": 5}})
	if err != nil || res.IsError {
		t.Fatalf("search call = %v %v", err, res)
	}
	out := res.StructuredContent.(map[string]any)
	if out["grade"] != "confirmed" || out["hits"] != float64(1) {
		t.Fatalf("search result = %v", out)
	}
	items, _ := out["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["appid"] != "wx0123456789abcdef" {
		t.Fatalf("items = %v", items)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logged)
	if !strings.Contains(logText, "--store "+store) || !strings.Contains(logText, "--keyword 记账") || !strings.Contains(logText, "--limit 5") || !strings.Contains(logText, "WXAPKG_REMOTE_HOME="+store) {
		t.Fatalf("wx-search invocation = %q", logText)
	}
	if _, err := os.Stat(filepath.Join(store, "wxsearch-session.json")); !os.IsNotExist(err) {
		t.Fatalf("wx-search must not create wxsearch-session.json: %v", err)
	}
	after, err := os.ReadFile(accountPath)
	if err != nil || string(after) != accountJSON {
		t.Fatalf("account.json was modified: %v", err)
	}
}

func TestAccountServerLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8000": true, "[::1]:8000": true, "localhost:8000": true,
		":8000": false, "0.0.0.0:8000": false, "[::]:8000": false, "untrusted.example:8000": false,
	} {
		if loopback(addr) != want {
			t.Errorf("loopback(%q) should be %t", addr, want)
		}
	}
}

func TestRemoteExportToolsWiredToSidecar(t *testing.T) {
	profileDir := t.TempDir()
	t.Setenv(profile.Env, profileDir)
	var downloads atomic.Int32
	var gotOut atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		envelope := func(command string, data any) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-api-protocol", "1")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": command, "version": "1.0.6", "protocol": 1, "data": data})
		}
		switch r.URL.Path {
		case "/api/health", "/api/ilink/status":
			envelope("ilink status", map[string]any{})
		case "/api/ilink/account/keepalive":
			w.Header().Set("x-api-protocol", "1")
			_, _ = w.Write([]byte(`{"ok":true,"command":"keepalive"}`))
		case "/api/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/api/ilink/download":
			downloads.Add(1)
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			out, _ := req["out"].(string)
			gotOut.Store(out)
			envelope("ilink download", map[string]any{
				"appid": req["appid"], "outDir": out, "unpackedDir": filepath.Join(out, "unpacked"),
				"packages": []map[string]any{{"module": "__APP__", "type": 0, "size": 4, "path": filepath.Join(out, "__APP__.wxapkg")}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	opts, err := resolve(mcpOptions{dumpPort: port})
	if err != nil {
		t.Fatal(err)
	}
	server, err := newServer(opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.stopRemoteExport()
	if server.stopSource != nil {
		defer server.stopSource()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, c := mcp.NewInMemoryTransports()
	go func() { _ = server.Run(ctx, s) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "export-test", Version: "1"}, nil)
	conn, err := client.Connect(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, err := conn.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError {
			t.Fatalf("%s: %v", name, res.Content)
		}
		return res.StructuredContent.(map[string]any)
	}
	blocked := call("export_mini_program", map[string]any{"appid": "wx0123456789abcdef", "out_dir": profileDir})
	if blocked["grade"] != "blocked" || blocked["ok"] != false {
		t.Fatalf("protected out_dir accepted: %v", blocked)
	}
	started := call("export_mini_program", map[string]any{"appid": "wx0123456789abcdef"})
	if started["ok"] != true || started["grade"] != "confirmed" {
		t.Fatalf("start = %v", started)
	}
	id, _ := started["task_id"].(string)
	deadline := time.Now().Add(5 * time.Second)
	for {
		status := call("export_status", map[string]any{"task_id": id})
		if status["state"] == "done" {
			result := status["result"].(map[string]any)
			wantOut := filepath.Join(opts.work, "wxapkg-export")
			if result["out_dir"] != wantOut || downloads.Load() != 1 || gotOut.Load() != wantOut {
				t.Fatalf("result = %v downloads=%d", result, downloads.Load())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("export did not finish: %v", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
