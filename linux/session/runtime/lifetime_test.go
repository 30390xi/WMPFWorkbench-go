//go:build unix

package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"wmpf-lab/session/mcpserver"
)

func TestSessionLifetimeOverMCP(t *testing.T) {
	rt := newRuntime(t)
	rt.cfg.Debug = false
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a, b := mcp.NewInMemoryTransports()
	go func() { _ = mcpserver.New(rt, nil).Run(ctx, a) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	conn, err := client.Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		response, err := conn.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || response.IsError {
			t.Fatalf("%s: %v, %+v", name, err, response)
		}
		return response.StructuredContent.(map[string]any)
	}
	const id = "wx1234567890abcdef"
	first := call("launch", map[string]any{"appid": id, "cfg_path": writeLaunchConfig(t), "seconds": 1})
	if first["started"] != true || first["session_id"] != id || first["reused"] != false {
		t.Fatalf("initial launch: %v", first)
	}
	host := rt.session()
	// An unneeded new launch would fail because no online account is configured.
	reused := call("launch", map[string]any{"appid": id, "reuse_if_running": true, "seconds": 0})
	if reused["reused"] != true || reused["pid"] != first["pid"] {
		t.Fatalf("not reused: %v", reused)
	}
	select {
	case <-host.Done():
		t.Fatal("old lifetime closed the reused applet")
	case <-time.After(1100 * time.Millisecond):
	}
	warm := call("close_runtime", map[string]any{"session_id": id, "keep_host_warm": true})
	if warm["host"] != "running" || warm["started"] != false {
		t.Fatalf("warm host: %v", warm)
	}
	second := call("launch", map[string]any{"appid": id, "cfg_path": writeLaunchConfig(t), "reuse_if_running": true, "seconds": 1})
	if second["pid"] != first["pid"] || second["reused"] != false {
		t.Fatalf("warm launch: %v", second)
	}
	call("launch", map[string]any{"appid": id, "reuse_if_running": true})
	select {
	case <-host.Done():
	case <-ctx.Done():
		t.Fatal("reuse without seconds lost the deadline")
	}
	if status := rt.Status(ctx); status.Started || status.Host != "stopped" {
		t.Fatalf("expired session: %+v", status)
	}
	call("launch", map[string]any{"appid": id, "cfg_path": writeLaunchConfig(t)})
	closed := call("close_runtime", map[string]any{"session_id": id})
	if closed["host"] != "stopped" || closed["started"] != false {
		t.Fatalf("closed session: %v", closed)
	}
}
