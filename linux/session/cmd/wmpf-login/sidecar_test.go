package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestQRImageBytes(t *testing.T) {
	img := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte{0xff, 0xd8, 0xff, 0xe0})
	if data, ok := qrImageBytes(img); !ok || len(data) != 4 {
		t.Fatalf("data URI decode = %v %v", data, ok)
	}
	if data, ok := qrImageBytes("not-base64!"); ok || len(data) != 0 {
		t.Fatalf("invalid image decoded: %v", data)
	}
}

func TestRunSidecarFlow(t *testing.T) {
	checks := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(cmd string, data any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": cmd, "version": "1.0.6", "protocol": 1, "data": data})
		}
		switch r.URL.Path {
		case "/api/ilink/channels":
			write("channels", map[string]any{"channels": []map[string]any{{"id": "appstore", "available": true, "default": true}, {"id": "pcmgr", "available": true}}})
		case "/api/ilink/login/qr":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			prod, _ := body["product"].(string)
			if prod == "" {
				prod = "appstore"
			}
			write("qr", map[string]any{"sessionId": "sid", "qrContent": "qr-content", "expiresIn": 60, "product": prod})
		case "/api/ilink/login/check":
			checks++
			status := "waiting"
			if checks >= 2 {
				status = "confirmed"
			}
			write("check", map[string]any{"status": status, "nickName": "Nick", "openid": "open-1"})
		case "/api/ilink/status":
			write("status", map[string]any{"account": map[string]any{"provider": "pcmgr", "identity": "pcmgr:42", "nickName": "Nick", "online": true, "current": true}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	if err := runSidecar("pcmgr", t.TempDir(), "", port, "", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if checks < 2 {
		t.Fatalf("checks = %d", checks)
	}
	if err := runStatus(port, t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := fn()
	_ = w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	return string(out), runErr
}

func TestRunSidecarScanTransitions(t *testing.T) {
	var mu sync.Mutex
	checks := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(cmd string, data any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": cmd, "version": "1.0.1", "protocol": 1, "data": data})
		}
		switch r.URL.Path {
		case "/api/ilink/channels":
			write("channels", map[string]any{"channels": []map[string]any{{"id": "pcmgr", "available": true}}})
		case "/api/ilink/login/qr":
			write("qr", map[string]any{"sessionId": "sid", "qrContent": "https://open.weixin.qq.com/connect/qrcode/x",
				"qrImage": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte{0xff, 0xd8, 0xff, 0xe0}), "expiresIn": 60, "product": "pcmgr"})
		case "/api/ilink/login/check":
			mu.Lock()
			checks++
			n := checks
			mu.Unlock()
			status := "waiting"
			switch {
			case n == 2:
				status = "scanned"
			case n >= 3:
				status = "confirmed"
			}
			write("check", map[string]any{"status": status, "nickName": "Nick", "openid": "open-1"})
		case "/api/ilink/status":
			write("status", map[string]any{"account": map[string]any{"provider": "pcmgr", "identity": "pcmgr:42", "nickName": "Nick", "online": true, "current": true}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	out, err := captureStdout(t, func() error {
		return runSidecar("pcmgr", t.TempDir(), "", port, "", 5*time.Second)
	})
	if err != nil {
		t.Fatalf("runSidecar: %v (output %s)", err, out)
	}
	for _, want := range []string{"status: waiting for scan", "status: scanned, confirm authorization on phone", "saved to"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:/n%s", want, out)
		}
	}
	mu.Lock()
	got := checks
	mu.Unlock()
	if got < 3 {
		t.Fatalf("checks = %d", got)
	}
}

func TestRunSidecarTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   string
	}{
		{"cancelled", "QR login cancelled"},
		{"expired", "QR code expired"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				write := func(cmd string, data any) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": cmd, "version": "1.0.1", "protocol": 1, "data": data})
				}
				switch r.URL.Path {
				case "/api/ilink/channels":
					write("channels", map[string]any{"channels": []map[string]any{{"id": "pcmgr", "available": true}}})
				case "/api/ilink/login/qr":
					write("qr", map[string]any{"sessionId": "sid", "qrContent": "https://open.weixin.qq.com/connect/qrcode/x", "expiresIn": 60, "product": "pcmgr"})
				case "/api/ilink/login/check":
					write("check", map[string]any{"status": tc.status})
				case "/api/ilink/status":
					write("status", map[string]any{"implementation": "native"})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			u, _ := url.Parse(srv.URL)
			port, _ := strconv.Atoi(u.Port())
			_, err := captureStdout(t, func() error {
				return runSidecar("pcmgr", t.TempDir(), "", port, "", 5*time.Second)
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("runSidecar error = %v, want %q", err, tc.want)
			}
		})
	}
}
