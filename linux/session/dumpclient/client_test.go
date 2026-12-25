package dumpclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeEnvelope(w http.ResponseWriter, command string, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("x-api-protocol", "1")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok": true, "command": command, "version": "1.0.6", "protocol": 1, "data": data,
	})
}

func TestLoginQRDefaultAndChannel(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case loginQRPath:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			product, _ := body["product"].(string)
			if product == "" {
				product = "appstore"
			}
			writeEnvelope(w, "ilink login qr", map[string]any{
				"sessionId": "sess-" + product, "qrImage": "data:image/png;base64,AA==",
				"expiresIn": 240, "product": product, "channelName": product,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(Options{BaseURL: srv.URL})
	q1, err := c.LoginQR(context.Background(), "")
	if err != nil || q1.Product != "appstore" || q1.SessionID != "sess-appstore" {
		t.Fatalf("default QR = %+v, err=%v", q1, err)
	}
	q2, err := c.LoginQR(context.Background(), "pcmgr")
	if err != nil || q2.Product != "pcmgr" || q2.SessionID != "sess-pcmgr" {
		t.Fatalf("pcmgr QR = %+v, err=%v", q2, err)
	}
	if len(bodies) != 2 {
		t.Fatalf("requests = %d", len(bodies))
	}
	if _, ok := bodies[0]["product"]; ok {
		t.Fatalf("default request must omit product: %v", bodies[0])
	}
	if bodies[1]["product"] != "pcmgr" {
		t.Fatalf("pcmgr request = %v", bodies[1])
	}
}

func TestStatusChannelsAccountsAndSelection(t *testing.T) {
	var selected string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == statusPath:
			writeEnvelope(w, "ilink status", map[string]any{
				"implementation": "native",
				"account":        map[string]any{"identity": "appstore:o1", "openid": "o1", "provider": "appstore", "online": true},
			})
		case r.URL.Path == channelsPath:
			writeEnvelope(w, "ilink channels", map[string]any{"channels": []map[string]any{
				{"id": "appstore", "name": "应用宝", "available": true, "default": true},
				{"id": "pcmgr", "name": "电脑管家", "available": true},
			}})
		case r.URL.Path == accountsPath:
			writeEnvelope(w, "ilink accounts", map[string]any{"accounts": []map[string]any{
				{"identity": "pcmgr:42", "provider": "pcmgr", "online": true},
			}})
		case r.URL.Path == selectPath:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			selected, _ = body["identity"].(string)
			writeEnvelope(w, "ilink select", map[string]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(Options{BaseURL: srv.URL})
	st, err := c.Status(context.Background())
	if err != nil || st.Version != "1.0.6" || st.Protocol != 1 || st.Account == nil || st.Account.Ref() != "appstore:o1" {
		t.Fatalf("status = %+v, err=%v", st, err)
	}
	channels, err := c.Channels(context.Background())
	if err != nil || len(channels) != 2 || !channels[0].Default {
		t.Fatalf("channels = %+v, err=%v", channels, err)
	}
	accounts, err := c.Accounts(context.Background())
	if err != nil || len(accounts) != 1 || accounts[0].Ref() != "pcmgr:42" {
		t.Fatalf("accounts = %+v, err=%v", accounts, err)
	}
	if err := c.SelectAccount(context.Background(), "pcmgr:42"); err != nil || selected != "pcmgr:42" {
		t.Fatalf("select err=%v selected=%q", err, selected)
	}
}

func TestDownloadBodyAndResult(t *testing.T) {
	var got DownloadOptions
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != downloadPath {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeEnvelope(w, "ilink download", map[string]any{
			"appid": "wx0123456789abcdef", "outDir": "/tmp/out", "unpackedDir": "/tmp/out/unpacked",
			"packages": []map[string]any{{"module": "__APP__", "type": 0, "size": 12, "path": "/tmp/out/__APP__.wxapkg"}},
		})
	}))
	defer srv.Close()
	c := New(Options{BaseURL: srv.URL})
	res, err := c.Download(context.Background(), DownloadOptions{AppID: "wx0123456789abcdef", Out: "/tmp/out", VersionType: 1, Version: "9", AllPackages: true, Concurrency: 0, Unpack: true, Beautify: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.VersionType != 1 || got.Version != "9" || !got.AllPackages || got.Concurrency != 3 || !got.Unpack || !got.Beautify {
		t.Fatalf("download request = %+v", got)
	}
	if res.UnpackedDir != "/tmp/out/unpacked" || len(res.Packages) != 1 || res.Packages[0].Module != "__APP__" {
		t.Fatalf("download result = %+v", res)
	}
}

func TestEventsAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case eventsPath:
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			lines := []string{
				`data: {"level":"info","message":"downloading package 2/5: __APP__.wxapkg"}`,
				`data: {"level":"info","message":"reconstructing 3/12: pages/index.js"}`,
				`data: {"level":"info","message":"unpack finished: 42 file(s)"}`,
			}
			for _, line := range lines {
				_, _ = io.WriteString(w, line+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
		case statusPath:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]any{"code": "nope", "message": "bad token"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(Options{BaseURL: srv.URL})
	if _, err := c.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "bad token") {
		t.Fatalf("status error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var got []Progress
	if err := c.SubscribeEvents(ctx, func(p Progress) { got = append(got, p) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Stage != "download" || got[0].Done != 2 || got[0].Total != 5 || got[1].Stage != "reconstruct" || got[2].Total != 42 {
		t.Fatalf("progress = %+v", got)
	}
}

func TestEnsureRejectsUnsupportedListenerAndResolvesExe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case healthPath:
			writeEnvelope(w, "health", map[string]any{"version": "1.0.6", "exe": "/not/managed/wxapkg-dump", "pid": 999999})
		case statusPath:
			writeEnvelope(w, "ilink status", map[string]any{})
		case capabilitiesPath:
			writeEnvelope(w, "capabilities", map[string]any{"apiVersion": "legacy", "accountOwner": "wxapkg-dump"})
		case keepAlivePath:
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		}
	}))
	defer srv.Close()
	c := New(Options{BaseURL: srv.URL, AutoStart: false})
	err := c.Ensure(context.Background())
	if err == nil || !strings.Contains(err.Error(), "不兼容") {
		t.Fatalf("Ensure unsupported = %v", err)
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "wx-dump")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WXAPKG_DUMP_EXE", bin)
	got := New(Options{}).ResolveExe()
	if got != bin {
		t.Fatalf("ResolveExe = %q, want %q", got, bin)
	}
}
