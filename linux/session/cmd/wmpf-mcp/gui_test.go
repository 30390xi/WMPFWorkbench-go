package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"wmpf-lab/session/account"
	"wmpf-lab/session/profile"
)

func testDesktop(t *testing.T) *desktop {
	t.Helper()
	t.Setenv(profile.Env, filepath.Join(t.TempDir(), "private-profile"))
	opts, err := resolve(mcpOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := newServer(opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &desktop{workbench: b, origin: "http://127.0.0.1:18767", uiKey: "test-ui-key", mcpKey: "test-mcp-key"}
}

func TestGUIAccess(t *testing.T) {
	d := testDesktop(t)
	h := d.handler()
	const other = "http://127.0.0.1:18768"
	for _, tc := range []struct {
		name, method, path, key, origin, host string
		want                                  int
	}{
		{"public page", "GET", "/", "", "", "", http.StatusOK},
		{"UI missing key", "POST", "/api/overview", "", d.origin, "", http.StatusUnauthorized},
		{"UI wrong key", "POST", "/api/overview", "invalid", d.origin, "", http.StatusUnauthorized},
		{"UI rejects MCP key", "POST", "/api/overview", d.mcpKey, d.origin, "", http.StatusUnauthorized},
		{"UI valid key", "POST", "/api/overview", d.uiKey, d.origin, "", http.StatusOK},
		{"UI cross origin", "POST", "/api/overview", d.uiKey, other, "", http.StatusForbidden},
		{"UI wrong host", "POST", "/api/overview", d.uiKey, d.origin, "localhost:18767", http.StatusForbidden},
		{"MCP missing key", "POST", "/mcp", "", "", "", http.StatusUnauthorized},
		{"MCP stream missing key", "GET", "/mcp", "", "", "", http.StatusUnauthorized},
		{"MCP rejects UI key", "POST", "/mcp", d.uiKey, "", "", http.StatusUnauthorized},
		{"MCP cross origin", "POST", "/mcp", d.mcpKey, other, "", http.StatusForbidden},
		{"MCP wrong host", "POST", "/mcp", d.mcpKey, "", "example.invalid:18767", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, d.origin+tc.path, strings.NewReader(`{}`))
			if tc.key != "" {
				r.Header.Set("Authorization", "Bearer "+tc.key)
			}
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.host != "" {
				r.Host = tc.host
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("got HTTP %d, want %d", w.Code, tc.want)
			}
			if strings.Contains(w.Body.String(), d.uiKey) || strings.Contains(w.Body.String(), d.mcpKey) {
				t.Fatal("response disclosed an access key")
			}
		})
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const init = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"gui-test","version":"1"}}}`
	r := httptest.NewRequestWithContext(ctx, "POST", d.origin+"/mcp", strings.NewReader(init))
	r.Header.Set("Authorization", "Bearer "+d.mcpKey)
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	id := w.Header().Get("Mcp-Session-Id")
	if w.Code != http.StatusOK || id == "" || !strings.Contains(w.Body.String(), `"serverInfo"`) {
		t.Errorf("MCP initialization returned HTTP %d, session %q, body %s", w.Code, id, w.Body)
	}
	if id != "" {
		r = httptest.NewRequest("DELETE", d.origin+"/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+d.mcpKey)
		r.Header.Set("Mcp-Session-Id", id)
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusNoContent {
			t.Errorf("closing MCP session returned HTTP %d", w.Code)
		}
	}
}

func postGUI(t *testing.T, d *desktop, action, body string, want int) string {
	t.Helper()
	r := httptest.NewRequest("POST", d.origin+"/api/"+action, strings.NewReader(body))
	r.Header.Set("Origin", d.origin)
	r.Header.Set("Authorization", "Bearer "+d.uiKey)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	d.handler().ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s returned HTTP %d, want %d: %s", action, w.Code, want, w.Body)
	}
	return w.Body.String()
}

func connectWorkbench(t *testing.T, ctx context.Context, b *workbench) *mcp.ClientSession {
	t.Helper()
	s, c := mcp.NewInMemoryTransports()
	go func() { _ = b.Run(ctx, s) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "gui-test", Version: "1"}, nil)
	conn, err := client.Connect(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestGUILogRedaction(t *testing.T) {
	d := testDesktop(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn := connectWorkbench(t, ctx, d.workbench)
	result, err := conn.CallTool(ctx, &mcp.CallToolParams{Name: "index", Arguments: map[string]any{"action": "stats"}})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "private-profile") {
		t.Fatalf("expected profile path in index result: %v", result.Content)
	}
	postGUI(t, d, "search_mini_programs", `{"keyword":"private-keyword","source":"offline"}`, http.StatusOK)
	failure := postGUI(t, d, "index", `{"action":"private-action"}`, http.StatusBadRequest)
	if !strings.Contains(failure, "private-action") {
		t.Fatalf("expected invalid action in error: %s", failure)
	}
	overview := postGUI(t, d, "overview", `{}`, http.StatusOK)
	for _, secret := range []string{"private-profile", "private-keyword", "private-action", d.uiKey, d.mcpKey} {
		if strings.Contains(overview, secret) {
			t.Errorf("overview leaked %q", secret)
		}
	}
	var got struct{ Log []operation }
	if err := json.Unmarshal([]byte(overview), &got); err != nil {
		t.Fatal(err)
	}
	var entries []string
	for _, op := range got.Log {
		entries = append(entries, op.Source+" "+op.Tool+" "+op.Result)
	}
	if !slices.Equal(entries, []string{"MCP index ok", "GUI search_mini_programs ok", "GUI index error"}) {
		t.Fatalf("operation log = %v", entries)
	}
}

func TestGUISearchCapabilitiesWithWXSearchFile(t *testing.T) {
	t.Setenv("WMPF_WX_SEARCH", "")
	t.Setenv("WXAPKG_REMOTE_HOME", "")
	profileDir := t.TempDir()
	t.Setenv(profile.Env, profileDir)
	store := account.DefaultStoreDir()
	writeAccount := func() {
		t.Helper()
		if err := os.MkdirAll(store, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(store, "account.json"), []byte(`{"schema":2}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeWXSearch := func() {
		t.Helper()
		bin := filepath.Join(profileDir, "bin")
		if err := os.MkdirAll(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "wx-search"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string, wantWechat bool) {
		t.Helper()
		opts, err := resolve(mcpOptions{})
		if err != nil {
			t.Fatal(err)
		}
		b, err := newServer(opts, nil)
		if err != nil {
			t.Fatal(err)
		}
		d := &desktop{workbench: b, origin: "http://127.0.0.1:18767", uiKey: "test-ui-key", mcpKey: "test-mcp-key"}
		body := postGUI(t, d, "search-capabilities", `{}`, http.StatusOK)
		var caps struct {
			Wechat  bool `json:"wechat"`
			Sources []struct {
				Value string `json:"value"`
			} `json:"sources"`
		}
		if err := json.Unmarshal([]byte(body), &caps); err != nil {
			t.Fatal(err)
		}
		var values []string
		for _, source := range caps.Sources {
			values = append(values, source.Value)
		}
		if caps.Wechat != wantWechat {
			t.Fatalf("%s: wechat = %v, want %v (sources %v)", name, caps.Wechat, wantWechat, values)
		}
		if slices.Contains(values, "wechat") != wantWechat {
			t.Fatalf("%s: sources = %v, want wechat=%v", name, values, wantWechat)
		}
		if !slices.Contains(values, "yyb") || !slices.Contains(values, "offline") {
			t.Fatalf("%s: missing yyb/offline in %v", name, values)
		}
	}
	check("neither file", false)
	writeAccount()
	check("account only", false)
	if err := os.Remove(filepath.Join(store, "account.json")); err != nil {
		t.Fatal(err)
	}
	writeWXSearch()
	check("wx-search only", false)
	writeAccount()
	check("wx-search and account", true)
}

func TestWorkbenchKeysPersist(t *testing.T) {
	dir := t.TempDir()
	ui1, err := loadOrCreateKey(dir, "workbench-ui.key")
	if err != nil || len(ui1) < 16 {
		t.Fatalf("first ui key = %q, %v", ui1, err)
	}
	ui2, err := loadOrCreateKey(dir, "workbench-ui.key")
	if err != nil || ui2 != ui1 {
		t.Fatalf("ui key changed across loads: %q -> %q (%v)", ui1, ui2, err)
	}
	mcp1, err := loadOrCreateKey(dir, "workbench-mcp.key")
	if err != nil || mcp1 == ui1 {
		t.Fatalf("mcp key = %q, %v (must differ from ui key)", mcp1, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "workbench-ui.key")); err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("key permissions = %v, %v", info, err)
	}
}

func TestGUIEnvironment(t *testing.T) {
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	runtimeDir := filepath.Join(t.TempDir(), "RadiumWMPF")
	if err := os.MkdirAll(filepath.Join(runtimeDir, "runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := testDesktop(t)
	d.options.runtimeDir = runtimeDir
	d.options.display = ":99"
	d.options.debug = true
	body := postGUI(t, d, "environment", `{}`, http.StatusOK)
	var env map[string]any
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatal(err)
	}
	if env["platform"] != "linux" || env["runtime_present"] != true || env["display"] != ":99" ||
		env["display_source"] != "xvfb" || env["debug"] != true || env["host_configured"] != false {
		t.Fatalf("environment = %#v", env)
	}
	if _, ok := env["profile_dir"]; !ok {
		t.Fatal("environment missing profile_dir")
	}
	// A tool that was not loaded answers with JSON so the Web UI can explain it.
	body = postGUI(t, d, "not_a_tool", `{}`, http.StatusBadRequest)
	if !strings.Contains(body, "未加载") {
		t.Fatalf("unknown tool response = %s", body)
	}
}

func TestGUISearchCapabilities(t *testing.T) {
	d := testDesktop(t)
	body := postGUI(t, d, "search-capabilities", `{}`, http.StatusOK)
	var caps struct {
		Wechat  bool `json:"wechat"`
		Sources []struct {
			Value     string `json:"value"`
			Label     string `json:"label"`
			Available bool   `json:"available"`
		} `json:"sources"`
	}
	if err := json.Unmarshal([]byte(body), &caps); err != nil {
		t.Fatal(err)
	}
	if caps.Wechat || len(caps.Sources) != 2 || caps.Sources[0].Value != "yyb" || caps.Sources[1].Value != "offline" {
		t.Fatalf("search capabilities without account = %+v", caps)
	}
	if slices.ContainsFunc(caps.Sources, func(s struct {
		Value     string `json:"value"`
		Label     string `json:"label"`
		Available bool   `json:"available"`
	}) bool {
		return s.Value == "wechat"
	}) {
		t.Fatal("wechat listed without account.json")
	}
	overview := postGUI(t, d, "overview", `{}`, http.StatusOK)
	var got struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(overview), &got); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(got.Tools))
	for _, tool := range got.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Contains(names, "package.resolve") || !slices.Contains(names, "netlog") || !slices.Contains(names, "route.list") || len(names) != 17 {
		t.Fatalf("GUI tools = %v, want 17 including package.resolve, netlog and route.list", names)
	}
}

func TestGUIOperationLogDetails(t *testing.T) {
	d := testDesktop(t)
	postGUI(t, d, "settings", `{"disabled":["index"]}`, http.StatusOK)
	postGUI(t, d, "http-config", `{}`, http.StatusOK)
	postGUI(t, d, "clear-log", `{}`, http.StatusOK)
	postGUI(t, d, "search_mini_programs", `{"keyword":"hidden-keyword","source":"offline"}`, http.StatusOK)
	postGUI(t, d, "index", `{"action":"stats"}`, http.StatusOK)
	postGUI(t, d, "settings", `{"disabled":["index","login"]}`, http.StatusOK)
	overview := postGUI(t, d, "overview", `{}`, http.StatusOK)
	for _, secret := range []string{"hidden-keyword", d.uiKey, d.mcpKey} {
		if strings.Contains(overview, secret) {
			t.Errorf("overview leaked %q", secret)
		}
	}
	var got struct{ Log []operation }
	if err := json.Unmarshal([]byte(overview), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Log) != 3 {
		t.Fatalf("log = %+v, want search, index and settings entries", got.Log)
	}
	if !strings.Contains(got.Log[0].Message, "搜索小程序") || !strings.Contains(got.Log[0].Message, "本机索引") {
		t.Errorf("search log = %q", got.Log[0].Message)
	}
	if !strings.Contains(got.Log[1].Message, "读取本机索引") {
		t.Errorf("index log = %q", got.Log[1].Message)
	}
	if !strings.Contains(got.Log[2].Message, "工具设置已保存") || !strings.Contains(got.Log[2].Message, "停用 2 个") {
		t.Errorf("settings log = %q", got.Log[2].Message)
	}
	for _, op := range got.Log {
		if op.Message == "" {
			t.Errorf("operation %s has an empty message", op.Tool)
		}
	}
	postGUI(t, d, "clear-log", `{}`, http.StatusOK)
	overview = postGUI(t, d, "overview", `{}`, http.StatusOK)
	if err := json.Unmarshal([]byte(overview), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Log) != 0 {
		t.Fatalf("clear-log left %d entries", len(got.Log))
	}
}

func TestGUISettingsAcrossSessions(t *testing.T) {
	d := testDesktop(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	connectOther := func() *mcp.ClientSession {
		t.Helper()
		other, err := newServer(d.options, nil)
		if err != nil {
			t.Fatal(err)
		}
		return connectWorkbench(t, ctx, other)
	}
	local := connectWorkbench(t, ctx, d.workbench)
	// Each independent server must see the change on its very next request.
	// Listing first on the caller would hide a missing reload on tools/call.
	caller, browser := connectOther(), connectOther()
	checkList := func(conn *mcp.ClientSession, enabled bool) {
		t.Helper()
		list, err := conn.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
		}
		if slices.Contains(names, "index") != enabled || !slices.Contains(names, "search_mini_programs") {
			t.Fatalf("index enabled = %t, discovered %v", enabled, names)
		}
	}
	checkCall := func(conn *mcp.ClientSession, enabled bool) {
		t.Helper()
		res, err := conn.CallTool(ctx, &mcp.CallToolParams{Name: "index", Arguments: map[string]any{"action": "stats"}})
		if !enabled {
			if err == nil || !strings.Contains(err.Error(), `unknown tool "index"`) {
				t.Fatalf("disabled index returned %v, %v", res, err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError || res.StructuredContent.(map[string]any)["app_count"] != float64(0) {
			t.Fatalf("index stats = %v", res)
		}
	}
	checkList(browser, true)
	checkCall(caller, true)
	postGUI(t, d, "settings", `{"disabled":["index"]}`, http.StatusOK)
	checkCall(caller, false)
	checkList(browser, false)
	checkList(local, false)
	checkCall(local, false)
	restarted := connectOther()
	checkList(restarted, false)
	checkCall(restarted, false)
	// Disabling MCP exposure must leave the local GUI usable.
	postGUI(t, d, "index", `{"action":"stats"}`, http.StatusOK)
	postGUI(t, d, "settings", `{"disabled":[]}`, http.StatusOK)
	checkCall(caller, true)
	checkList(browser, true)
	checkList(local, true)
	checkCall(local, true)
	checkCall(restarted, true)
	checkList(restarted, true)
}

func TestGUIPublicAccess(t *testing.T) {
	d := testDesktop(t)
	d.public = true
	h := d.handler()
	const lan = "192.168.1.20:18767"
	req := httptest.NewRequest("GET", "http://"+lan+"/", nil)
	req.Host = lan
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("public page on LAN = %d", w.Code)
	}
	for _, path := range []string{"/account-view.js", "/ui.js", "/ui.css", "/app_icon.jpg", "/favicon.svg", "/vendor/preact.umd.js", "/vendor/hooks.umd.js", "/vendor/htm.umd.js", "/vendor/lucide.min.js", "/vendor/purify.min.js"} {
		req := httptest.NewRequest("GET", "http://"+lan+path, nil)
		req.Host = lan
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Body.Len() == 0 {
			t.Fatalf("asset %s = %d bytes %d", path, w.Code, w.Body.Len())
		}
	}
	overview := func(origin string, withKey bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "http://"+lan+"/api/overview", strings.NewReader(`{}`))
		req.Host = lan
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if withKey {
			req.Header.Set("Authorization", "Bearer "+d.uiKey)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	w = overview("http://"+lan, true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"url":"http://`+lan+`/mcp"`) {
		t.Fatalf("LAN API = %d %s", w.Code, w.Body.String())
	}
	if w = overview("http://"+lan, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("missing key = %d", w.Code)
	}
	if w = overview("http://evil.invalid", true); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin = %d", w.Code)
	}
}

func TestMCPGlobalSwitch(t *testing.T) {
	d := testDesktop(t)
	if !d.mcpEnabled() {
		t.Fatal("default MCP switch should be on")
	}
	body := postGUI(t, d, "mcp-enabled", `{"enabled":false}`, http.StatusOK)
	var res map[string]any
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatalf("decode mcp-enabled response: %v (%s)", err, body)
	}
	if res["enabled"] != false || res["saved"] != true {
		t.Fatalf("unexpected mcp-enabled response: %s", body)
	}
	if d.mcpEnabled() {
		t.Fatal("MCP switch should be off after API call")
	}
	// GUI overview still lists every tool (the switch only affects MCP clients).
	overview := postGUI(t, d, "overview", `{}`, http.StatusOK)
	var ov map[string]any
	if err := json.Unmarshal([]byte(overview), &ov); err != nil {
		t.Fatal(err)
	}
	if ov["mcp_enabled"] != false {
		t.Fatalf("overview should report mcp_enabled=false: %s", overview)
	}
	if tools, ok := ov["tools"].([]any); !ok || len(tools) == 0 {
		t.Fatal("GUI overview must still expose tools when MCP is globally off")
	}
	// The disabled flag is persisted and picked up by reload.
	if err := d.reload(); err != nil {
		t.Fatal(err)
	}
	if d.mcpEnabled() {
		t.Fatal("MCP switch should remain off after reload")
	}
	// Re-enable.
	postGUI(t, d, "mcp-enabled", `{"enabled":true}`, http.StatusOK)
	if !d.mcpEnabled() {
		t.Fatal("MCP switch should be on after re-enable")
	}
}

func TestEnvironmentServiceConfig(t *testing.T) {
	d := testDesktop(t)
	body := postGUI(t, d, "environment", `{}`, http.StatusOK)
	var env map[string]any
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatal(err)
	}
	svc, ok := env["service"].(map[string]any)
	if !ok {
		t.Fatalf("environment missing service config: %s", body)
	}
	for _, key := range []string{"listen_addr", "mcp_bind", "mcp_port", "login_port", "target_port", "cdp_port", "mcp_enabled", "mcp_url"} {
		if _, ok := svc[key]; !ok {
			t.Fatalf("service config missing %q: %s", key, body)
		}
	}
	if svc["mcp_port"] == "" || svc["mcp_port"] == nil {
		t.Fatalf("mcp_port should not be empty: %s", body)
	}
}

func TestDiagnosticsZipRedacted(t *testing.T) {
	d := testDesktop(t)
	d.record("GUI", "test-secret", "ok", "Bearer "+d.mcpKey+" token="+d.uiKey)
	r := httptest.NewRequest("POST", d.origin+"/api/diagnostics-zip", strings.NewReader(`{}`))
	r.Header.Set("Origin", d.origin)
	r.Header.Set("Authorization", "Bearer "+d.uiKey)
	w := httptest.NewRecorder()
	d.handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("diagnostics-zip HTTP %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Header().Get("Content-Type"), "application/zip") {
		t.Fatalf("expected zip content type, got %q", w.Header().Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("open diagnostics zip: %v", err)
	}
	want := map[string]bool{"README.txt": false, "environment.json": false, "service.json": false, "status.json": false, "tools.json": false, "log.jsonl": false}
	var all strings.Builder
	for _, f := range zr.File {
		if _, ok := want[f.Name]; ok {
			want[f.Name] = true
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		all.Write(raw)
	}
	for name, found := range want {
		if !found {
			t.Fatalf("diagnostics zip missing %q", name)
		}
	}
	content := all.String()
	if strings.Contains(content, d.uiKey) || strings.Contains(content, d.mcpKey) {
		t.Fatal("diagnostics zip disclosed an access key")
	}
	if strings.Contains(content, "Bearer "+d.mcpKey) {
		t.Fatal("diagnostics zip disclosed an MCP token")
	}
}
