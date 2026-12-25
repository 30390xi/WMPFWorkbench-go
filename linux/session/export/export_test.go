package export

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wmpf-lab/session/dumpclient"
	"wmpf-lab/session/toolkit"
)

func writeEnvelope(w http.ResponseWriter, command string, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("x-api-protocol", "1")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok": true, "command": command, "version": "1.0.6", "protocol": 1, "data": data,
	})
}

type sidecarOpts struct {
	delay     time.Duration
	onRequest func() // called when download starts
	block     chan struct{}
}

func startSidecar(t *testing.T, opts sidecarOpts) (*httptest.Server, *[]dumpclient.DownloadOptions, *atomic.Int32) {
	t.Helper()
	var mu sync.Mutex
	var passed []dumpclient.DownloadOptions
	active := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health", "/api/ilink/status":
			writeEnvelope(w, "ilink status", map[string]any{"implementation": "fake"})
		case "/api/ilink/account/keepalive":
			w.Header().Set("x-api-protocol", "1")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"command":"keepalive"}`))
		case "/api/events":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"level\":\"info\",\"message\":\"downloading package 1/2: __APP__.wxapkg\"}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = w.Write([]byte("data: {\"level\":\"info\",\"message\":\"reconstructing 3/10: pages/index.js\"}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		case "/api/ilink/download":
			var got dumpclient.DownloadOptions
			_ = json.NewDecoder(r.Body).Decode(&got)
			mu.Lock()
			passed = append(passed, got)
			mu.Unlock()
			active.Add(1)
			defer active.Add(-1)
			if opts.onRequest != nil {
				opts.onRequest()
			}
			if opts.block != nil {
				select {
				case <-opts.block:
				case <-r.Context().Done():
					return
				}
			}
			if opts.delay > 0 {
				select {
				case <-time.After(opts.delay):
				case <-r.Context().Done():
					return
				}
			}
			writeEnvelope(w, "ilink download", map[string]any{
				"appid": got.AppID, "username": got.Username,
				"outDir": got.Out, "unpackedDir": filepath.Join(got.Out, "unpacked"),
				"packages": []map[string]any{{"module": "__APP__", "type": 0, "size": 12, "path": filepath.Join(got.Out, "__APP__.wxapkg")}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &passed, active
}

func waitState(t *testing.T, m *Manager, id string, states ...string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		res := m.Status(id)
		state, _ := res["state"].(string)
		for _, want := range states {
			if state == want {
				return res
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s state = %v, want %v", id, res, states)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestManagerDownloadLifecycleAndProgress(t *testing.T) {
	srv, passed, _ := startSidecar(t, sidecarOpts{delay: 150 * time.Millisecond})
	client := dumpclient.New(dumpclient.Options{BaseURL: srv.URL, AutoStart: false})
	m := New(client)
	defer m.Close()
	out := t.TempDir()
	started, err := m.Start(context.Background(), Options{AppID: "wx0123456789abcdef", Out: out, Concurrency: 0, Unpack: true})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := started["task_id"].(string)
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(id) || started["ok"] != true || started["state"] != "queued" {
		t.Fatalf("started = %+v", started)
	}
	done := waitState(t, m, id, "done", "failed", "cancelled")
	if done["state"] != "done" || done["ok"] != true {
		t.Fatalf("done = %+v", done)
	}
	result := done["result"].(map[string]any)
	if result["out_dir"] != out || result["unpacked_dir"] != filepath.Join(out, "unpacked") || result["appid"] != "wx0123456789abcdef" {
		t.Fatalf("result = %+v", result)
	}
	packages := result["packages"].([]any)
	if len(packages) != 1 || packages[0].(map[string]any)["module"] != "__APP__" {
		t.Fatalf("packages = %+v", packages)
	}
	progress, ok := done["progress"].(map[string]any)
	if !ok || progress["total"] == nil {
		t.Fatalf("progress = %+v", done["progress"])
	}
	if _, ok := done["finished_at"]; !ok {
		t.Fatalf("finished_at missing: %+v", done)
	}
	if len(*passed) != 1 {
		t.Fatalf("download requests = %d", len(*passed))
	}
	got := (*passed)[0]
	if got.Concurrency != 3 || !got.Unpack || got.AppID != "wx0123456789abcdef" || got.Out != out {
		t.Fatalf("download options = %+v", got)
	}
}

func TestManagerLimitsConcurrencyAndHistory(t *testing.T) {
	release := make(chan struct{})
	srv, _, active := startSidecar(t, sidecarOpts{block: release})
	client := dumpclient.New(dumpclient.Options{BaseURL: srv.URL, AutoStart: false})
	m := New(client)
	defer m.Close()
	var ids []string
	for i := 0; i < 4; i++ {
		started, err := m.Start(context.Background(), Options{AppID: "wx0123456789abcdef", Out: t.TempDir(), Concurrency: 2})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, started["task_id"].(string))
	}
	deadline := time.Now().Add(5 * time.Second)
	for active.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("active downloads = %d, want 3", active.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if active.Load() != 3 {
		t.Fatalf("more than 3 concurrent downloads: %d", active.Load())
	}
	// Three goroutines hold the slots, but Start does not guarantee which
	// submitted task wins the race. Assert the invariant, not the submission
	// order: exactly one task is queued and the other three are running.
	queuedID := ""
	running, queuedCount := 0, 0
	for _, id := range ids {
		switch state := m.Status(id)["state"]; state {
		case "running":
			running++
		case "queued":
			queuedCount++
			queuedID = id
		}
	}
	if running != 3 || queuedCount != 1 || queuedID == "" {
		t.Fatalf("slot invariant: running=%d queued=%d ids=%v", running, queuedCount, ids)
	}
	queued := m.Status(queuedID)
	if queued["state"] != "queued" {
		t.Fatalf("one task should wait for a slot: %+v", queued)
	}
	close(release)
	for _, id := range ids {
		waitState(t, m, id, "done", "failed", "cancelled")
	}

	// Fast sidecar: >20 submissions keeps only the newest 20 snapshots.
	fast, _, _ := startSidecar(t, sidecarOpts{})
	fastClient := dumpclient.New(dumpclient.Options{BaseURL: fast.URL, AutoStart: false})
	m2 := New(fastClient)
	defer m2.Close()
	var all []string
	for i := 0; i < 21; i++ {
		started, err := m2.Start(context.Background(), Options{AppID: "wx0123456789abcdef", Out: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, started["task_id"].(string))
	}
	waitState(t, m2, all[20], "done", "failed", "cancelled")
	items := m2.List(0)
	if len(items) != TaskHistoryLimit {
		t.Fatalf("history = %d, want %d", len(items), TaskHistoryLimit)
	}
	if latest := m2.Status(""); latest["task_id"] != all[20] {
		t.Fatalf("latest = %+v, want %s", latest, all[20])
	}
	if old := m2.Status(all[0]); old["state"] != "unknown" || old["ok"] != false {
		t.Fatalf("evicted task = %+v", old)
	}
	if limited := m2.List(3); len(limited) != 3 {
		t.Fatalf("List(3) = %d", len(limited))
	}
}

func TestManagerCancelRunningAndQueued(t *testing.T) {
	release := make(chan struct{})
	srv, _, _ := startSidecar(t, sidecarOpts{block: release})
	client := dumpclient.New(dumpclient.Options{BaseURL: srv.URL, AutoStart: false})
	m := New(client)
	defer m.Close()
	var ids []string
	for i := 0; i < 4; i++ {
		started, _ := m.Start(context.Background(), Options{AppID: "wx0123456789abcdef", Out: t.TempDir()})
		ids = append(ids, started["task_id"].(string))
	}
	// Wait until three tasks hold the download slots and one remains queued.
	var runningID, queuedID string
	deadline := time.Now().Add(5 * time.Second)
	for {
		running, queued := 0, 0
		for _, id := range ids {
			switch m.Status(id)["state"] {
			case "running":
				running++
				runningID = id
			case "queued":
				queued++
				queuedID = id
			}
		}
		if running == 3 && queued == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("task states did not settle: running=%d queued=%d", running, queued)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if res := m.Cancel(queuedID); res["state"] != "cancelled" {
		t.Fatalf("cancel queued = %+v", res)
	}
	if res := m.Cancel(runningID); res["state"] != "cancelled" || res["phase"] != "已取消" {
		t.Fatalf("cancel running = %+v", res)
	}
	close(release)
	for _, id := range ids {
		if id == runningID || id == queuedID {
			continue
		}
		waitState(t, m, id, "done", "failed", "cancelled")
	}
}

func collectExportTools(cfg ToolConfig) map[string]toolkit.Tool {
	tools := map[string]toolkit.Tool{}
	Register(toolkit.Func(func(tool toolkit.Tool) { tools[tool.Name] = tool }), cfg)
	return tools
}

func callExportTool(t *testing.T, tool toolkit.Tool, args string) (map[string]any, error) {
	t.Helper()
	value, err := tool.Call(context.Background(), json.RawMessage(args))
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out, nil
}

func TestExportToolsValidationAndStatusProxy(t *testing.T) {
	srv, passed, _ := startSidecar(t, sidecarOpts{delay: 30 * time.Millisecond})
	client := dumpclient.New(dumpclient.Options{BaseURL: srv.URL, AutoStart: false})
	m := New(client)
	defer m.Close()

	root := t.TempDir()
	profile := filepath.Join(root, "profile")
	repo := filepath.Join(root, "repo")
	allowed := filepath.Join(root, "allowed-out")
	for _, dir := range []string{profile, repo, filepath.Join(repo, "sub"), allowed} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := ToolConfig{
		Manager:    m,
		Client:     client,
		DefaultDir: filepath.Join(root, "default-out"),
		Guard: PathGuard{
			Exact:         []string{repo, profile},
			NoWriteInside: []string{repo},
		},
		DecryptStatus: func(id string) map[string]any {
			if id == "abcdef123456" {
				return map[string]any{"task_id": id, "state": "running", "phase": "unpack"}
			}
			return nil
		},
	}
	tools := collectExportTools(cfg)
	startTool, statusTool := tools["export_mini_program"], tools["export_status"]
	if startTool.Name == "" || statusTool.Name == "" {
		t.Fatal("export tools not registered")
	}
	for _, schema := range []string{startTool.Schema, statusTool.Schema} {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(schema), &parsed); err != nil || parsed["type"] != "object" {
			t.Fatalf("invalid schema %q: %v", schema, err)
		}
	}

	for _, args := range []string{
		`{}`,
		`{"appid":"bad"}`,
		`{"appid":"wx0123456789abcdef","out_dir":"relative/path"}`,
		`{"appid":"wx0123456789abcdef","out_dir":"` + repo + `"}`,
		`{"appid":"wx0123456789abcdef","out_dir":"` + filepath.Join(repo, "sub") + `"}`,
		`{"appid":"wx0123456789abcdef","out_dir":"` + profile + `"}`,
		`{"appid":"wx0123456789abcdef","source":"weird"}`,
		`{"appid":"wx0123456789abcdef","version_type":7}`,
		`{"appid":"wx0123456789abcdef","unknown_field":1}`,
	} {
		got, err := callExportTool(t, startTool, args)
		if args == `{"appid":"wx0123456789abcdef","unknown_field":1}` {
			if err == nil {
				t.Fatalf("unknown field accepted: %+v", got)
			}
			continue
		}
		if err != nil || got["ok"] != false || got["grade"] != "blocked" || got["reason"] == "" {
			t.Fatalf("args %s -> %+v err=%v", args, got, err)
		}
	}
	if len(*passed) != 0 {
		t.Fatalf("invalid requests reached sidecar: %d", len(*passed))
	}

	// Default unpack=true, concurrency=3, explicit allowed out_dir.
	started, err := callExportTool(t, startTool, `{"appid":"wx0123456789abcdef","out_dir":"`+allowed+`","source":"appstore","concurrency":99}`)
	if err != nil || started["ok"] != true || started["grade"] != "confirmed" || started["out_dir"] != allowed {
		t.Fatalf("started = %+v err=%v", started, err)
	}
	id := started["task_id"].(string)
	done := waitState(t, m, id, "done", "failed", "cancelled")
	if done["state"] != "done" {
		t.Fatalf("task not done: %+v", done)
	}
	if len(*passed) != 1 || !(*passed)[0].Unpack || (*passed)[0].Concurrency != 8 {
		t.Fatalf("passed options = %+v", *passed)
	}

	st, err := callExportTool(t, statusTool, `{"task_id":"`+id+`"}`)
	if err != nil || st["state"] != "done" || st["result"].(map[string]any)["out_dir"] != allowed {
		t.Fatalf("status = %+v err=%v", st, err)
	}
	list, err := callExportTool(t, statusTool, `{"action":"list","limit":5}`)
	if err != nil || list["ok"] != true || len(list["items"].([]any)) != 1 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	proxied, err := callExportTool(t, statusTool, `{"task_id":"abcdef123456"}`)
	if err != nil || proxied["task_source"] != "decrypt_wxapkg" || proxied["state"] != "running" || proxied["note"] == nil {
		t.Fatalf("decrypt proxy = %+v err=%v", proxied, err)
	}
	unknown, err := callExportTool(t, statusTool, `{"task_id":"ffffffffffff"}`)
	if err != nil || unknown["state"] != "unknown" || unknown["ok"] != false {
		t.Fatalf("unknown = %+v err=%v", unknown, err)
	}
	if _, err := callExportTool(t, statusTool, `{"action":"bogus"}`); err == nil {
		t.Fatal("bogus action should error")
	}

	// Unreachable sidecar yields a blocked response with diagnostics.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	deadClient := dumpclient.New(dumpclient.Options{BaseURL: deadURL, AutoStart: false})
	cfg2 := cfg
	cfg2.Client = deadClient
	cfg2.Manager = New(deadClient)
	defer cfg2.Manager.Close()
	tools2 := collectExportTools(cfg2)
	blocked, err := callExportTool(t, tools2["export_mini_program"], `{"appid":"wx0123456789abcdef"}`)
	if err != nil || blocked["ok"] != false || blocked["grade"] != "blocked" || !strings.Contains(fmt.Sprint(blocked["reason"]), "wxapkg-dump 服务不可用") {
		t.Fatalf("unavailable sidecar = %+v err=%v", blocked, err)
	}
	if blocked["base"] != deadURL {
		t.Fatalf("diagnostics = %+v", blocked)
	}
}
