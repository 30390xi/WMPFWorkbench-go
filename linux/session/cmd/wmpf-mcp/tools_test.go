//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"wmpf-lab/session"
	"wmpf-lab/session/mcpserver"
	"wmpf-lab/session/profile"
	"wmpf-lab/session/runtime"
	"wmpf-lab/session/toolkit"
)

func TestToolExposureByMode(t *testing.T) {
	data, err := os.ReadFile("../../contract/tools.json")
	if err != nil {
		t.Fatal(err)
	}
	var original []struct {
		Name        string `json:"name"`
		InputSchema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		} `json:"inputSchema"`
	}
	if err := json.Unmarshal(data, &original); err != nil {
		t.Fatal(err)
	}
	remaining := make(map[string]bool, len(original))
	for _, tool := range original {
		if tool.Name == "" || remaining[tool.Name] {
			t.Fatalf("missing or duplicate tool name %q in original contract", tool.Name)
		}
		remaining[tool.Name] = true
	}
	if len(original) != 57 {
		t.Fatalf("expected 57 tools in the reference contract, found %d", len(original))
	}
	for _, tc := range []struct {
		name                                 string
		host, debug, project, online, netlog bool
	}{
		{"project", false, false, true, false, false},
		{"host", true, false, false, false, false},
		{"online", true, false, false, true, false},
		{"debug", true, true, false, false, false},
		{"host-project", true, false, true, true, false},
		{"host-project-netlog", true, false, true, true, true},
		{"debug-project", true, true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(profile.Env, t.TempDir())
			opts, err := resolve(mcpOptions{autoLogin: tc.online})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"decrypt_wxapkg", "export_local_project", "export_local_status", "export_mini_program", "export_status", "extract_api_surface", "get_app_detail", "index", "login", "login_status", "netlog", "package.resolve", "route.list", "scan.report", "scan.rules", "scan.run", "search_mini_programs"}
			var host mcpserver.Runtime
			if tc.host {
				pool := runtime.NewPool(runtime.Config{Debug: tc.debug, AccountStore: opts.store})
				defer pool.Shutdown(context.Background())
				host = pool
				want = append(want, "runtime_status", "start_runtime", "launch", "close_runtime", "set_window_visibility", "confirm_phone_dialog", "applet.inspect", "applet.recon", "applet.act", "applet.batch", "applet.screenshot", "applet.trace")
			}
			if tc.host {
				want = append(want, "route.guard", "route.navigate")
			}
			if tc.debug {
				want = append(want, "cdp_evaluate", "cdp_send", "console.list", "cdp_events", "network",
					"cdp_local_targets", "cdp_connect", "cdp_select",
					"cdp.breakpoint", "console.eval", "cdp_scripts", "fetch", "platform.spoof",
					"userscript.add", "userscript.list", "userscript.get", "userscript.update",
					"userscript.remove", "userscript.enable", "userscript.disable", "userscript.reload",
					"wxapi.capture", "wxapi.list", "wxapi.replay", "wxapi.delete",
					"cloud_capture.install", "cloud_capture.list", "cloud_capture.replay", "cloud_capture.delete")
			}
			if tc.project {
				opts.project = t.TempDir()
			}
			if tc.netlog {
				opts.netlogDir = t.TempDir()
			}
			server, err := newServer(opts, host)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			s, c := mcp.NewInMemoryTransports()
			go func() { _ = server.Run(ctx, s) }()
			client := mcp.NewClient(&mcp.Implementation{Name: "mode-test", Version: "1"}, nil)
			conn, err := client.Connect(ctx, c, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			list, err := conn.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			exposed := make(map[string]*mcp.Tool, len(list.Tools))
			for _, tool := range list.Tools {
				if exposed[tool.Name] != nil {
					t.Fatalf("duplicate MCP tool %q", tool.Name)
				}
				exposed[tool.Name] = tool
			}
			got := slices.Sorted(maps.Keys(exposed))
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("unexpected MCP exposure: got %v, want %v", got, want)
			}
			// A handler rejecting empty arguments is still callable. Require
			// the SDK's explicit unknown-tool response for every absent name.
			matched := 0
			for _, ref := range original {
				tool := exposed[ref.Name]
				if tool == nil {
					_, err := conn.CallTool(ctx, &mcp.CallToolParams{Name: ref.Name})
					if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("unknown tool %q", ref.Name)) {
						t.Fatalf("expected unknown tool %q, got %v", ref.Name, err)
					}
					continue
				}
				matched++
				delete(remaining, ref.Name)
				delete(exposed, ref.Name)
				// Compare only top-level names. Matching keys cannot prove
				// equivalent values, defaults, or runtime behavior.
				schema, ok := tool.InputSchema.(map[string]any)
				if !ok || schema["type"] != "object" {
					t.Fatalf("%s: expected object input schema, got %v", ref.Name, tool.InputSchema)
				}
				properties, _ := schema["properties"].(map[string]any)
				var missing []string
				for name := range ref.InputSchema.Properties {
					if _, found := properties[name]; !found {
						missing = append(missing, name)
					}
				}
				for _, name := range ref.InputSchema.Required {
					if _, found := properties[name]; !found {
						t.Errorf("%s lacks required reference parameter %q", ref.Name, name)
					}
				}
				if len(missing) != 0 {
					slices.Sort(missing)
					t.Logf("%s missing top-level parameters: %v", ref.Name, missing)
				}
			}
			t.Logf("listed=%d matched=%d unknown=%d Linux-only=%v", len(got), matched, len(original)-matched, slices.Sorted(maps.Keys(exposed)))
		})
	}
	t.Logf("absent across all modes (%d): %v", len(remaining), slices.Sorted(maps.Keys(remaining)))
}

func TestProjectSessionSelection(t *testing.T) {
	t.Setenv(profile.Env, t.TempDir())
	project := t.TempDir()
	opts, err := resolve(mcpOptions{project: project})
	if err != nil {
		t.Fatal(err)
	}
	host := runtime.New(runtime.Config{Host: session.Config{
		HostCommand: []string{"python3", "../../testdata/fakehost.py"},
		RootDir:     opts.root, WorkDir: opts.work, RuntimeDir: t.TempDir(), ClientVersion: 1,
	}})
	defer host.Shutdown(context.Background())
	server, err := newServer(opts, host)
	if err != nil {
		t.Fatal(err)
	}
	defer server.stopExports()
	handlers := map[string]toolkit.Handler{}
	for _, tool := range server.tools {
		handlers[tool.Name] = tool.Call
	}
	write := func(name, data string) string {
		t.Helper()
		path := filepath.Join(project, name)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	check := func(args string, wantSuccess bool) {
		t.Helper()
		for _, name := range []string{"route.list", "scan.run"} {
			_, err := handlers[name](t.Context(), json.RawMessage(args))
			if (err == nil) != wantSuccess {
				t.Fatalf("%s %s: expected success=%t, got %v", name, args, wantSuccess, err)
			}
		}
	}
	const id = "wx1234567890abcdef"
	const selected = `{"session_id":"` + id + `"}`
	path := write("app.json", `{"pages":["home"]}`)
	check(`{}`, true)
	check(selected, false)
	if _, err := host.Launch(t.Context(), mcpserver.LaunchRequest{AppID: id, CfgPath: path, Timeout: 3 * time.Second}); err != nil {
		t.Fatal(err)
	}
	check(selected, false)
	write("project.config.json", `{"appid":"`+id+`"}`)
	check(selected, true)
	write("project.config.json", `{"appid":"wx0000000000000000"}`)
	check(selected, false)
	check(`{"session_id":"wx0000000000000000"}`, false)
	check(`{}`, true)
}
