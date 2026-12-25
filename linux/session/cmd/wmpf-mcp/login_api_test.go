package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wmpf-lab/session/toolkit"
)

func TestLoginAPIStartQrStatusCancel(t *testing.T) {
	jpegBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 't', 'e', 's', 't'}
	dataURI := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegBytes)
	var actions []string
	api := &loginAPI{tool: toolkit.Tool{Name: "login", Call: func(_ context.Context, raw json.RawMessage) (any, error) {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		action, _ := args["action"].(string)
		if action == "" {
			action = "start"
		}
		actions = append(actions, action)
		switch action {
		case "start":
			return map[string]any{"ok": true, "login_id": "L1", "state": "pending", "qr_image": dataURI}, nil
		case "status":
			return map[string]any{"ok": true, "login_id": "L1", "state": "pending", "qr_image": dataURI}, nil
		case "cancel":
			return map[string]any{"ok": true, "login_id": "L1", "state": "cancelled"}, nil
		}
		return nil, errors.New("unexpected action")
	}}}
	mux := api.handler()

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("start status = %d: %s", rec.Code, rec.Body.String())
	}
	var started map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started["login_id"] != "L1" || started["qr_image"] != dataURI || !strings.Contains(fmt.Sprint(started["qr_url"]), "L1") {
		t.Fatalf("start result = %v", started)
	}

	// No login_id: both status and qr fall back to the login started here.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/login/status", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"pending"`) {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/login/qr.jpg", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" || string(rec.Body.Bytes()) != string(jpegBytes) {
		t.Fatalf("qr = %d %q %x", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/login/cancel", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"cancelled"`) {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Join(actions, ",") != "start,status,status,cancel" {
		t.Fatalf("tool actions = %v", actions)
	}

	// Saved flow: status has no qr_image, QR endpoint reports 404.
	api2 := &loginAPI{tool: toolkit.Tool{Name: "login", Call: func(context.Context, json.RawMessage) (any, error) {
		return map[string]any{"ok": true, "login_id": "L2", "state": "saved"}, nil
	}}}
	rec = httptest.NewRecorder()
	api2.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/login/qr.jpg?login_id=L2", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("qr after saved = %d %s", rec.Code, rec.Body.String())
	}
}
