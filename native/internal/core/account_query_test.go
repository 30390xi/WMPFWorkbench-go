package core

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"wmpfworkbench/internal/app"
	"wmpfworkbench/internal/config"
	"wmpfworkbench/internal/dumpclient"
)

func TestQueryAccountStatusServiceUnavailableIsUnknown(t *testing.T) {
	s := dumpTestService(t, "http://127.0.0.1:1")
	out, err := s.Call(context.Background(), "login_status", nil)
	if err != nil {
		t.Fatal(err)
	}
	result := out.(map[string]any)
	if result["ok"] != false || result["state"] != "unknown" || result["valid"] != false ||
		result["online"] != false || len(result["accounts"].([]any)) != 0 {
		t.Fatalf("unavailable status = %v", result)
	}
	msg, _ := result["error"].(string)
	if msg == "" || strings.Contains(msg, s.Dump.BaseURL()) {
		t.Fatalf("unexpected error message %q", msg)
	}
	raw, _ := json.Marshal(result)
	if strings.Contains(string(raw), `"remote_home"`) || strings.Contains(string(raw), `"workspace"`) || strings.Contains(string(raw), `"account_file":`) {
		t.Fatalf("status leaked work path: %s", raw)
	}
}

func TestQueryAccountStatusSyntheticCases(t *testing.T) {
	cases := []struct {
		name, state string
		accounts    []map[string]any
		wantRows    int
		identity    string
	}{
		{"none", "none", []map[string]any{}, 0, ""},
		{"unconfirmed", "unconfirmed", []map[string]any{
			{"identity": "pcmgr:42", "openid": "open-42", "provider": "pcmgr", "providerName": "电脑管家", "nickName": "A", "statusEn": "online", "online": true},
			{"identity": "pcmgr:43", "openid": "open-43", "provider": "pcmgr", "providerName": "电脑管家", "nickName": "B", "statusEn": "online", "online": true},
		}, 2, ""},
		{"unknown status", "unknown", []map[string]any{
			{"identity": "pcmgr:42", "openid": "open-42", "provider": "pcmgr", "providerName": "电脑管家", "nickName": "A", "statusEn": "mystery", "online": true, "current": true},
		}, 1, "pcmgr:42"},
		{"hidden current ignored", "valid", []map[string]any{
			{"identity": "appstore:open-ap", "provider": "appstore", "providerName": "应用宝", "statusEn": "online", "online": true, "current": true},
			{"identity": "pcmgr:42", "openid": "open-42", "provider": "pcmgr", "providerName": "电脑管家", "nickName": "A", "statusEn": "online", "online": true, "current": true},
		}, 1, "pcmgr:42"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := channelServer(t, "/api/ilink/status", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": "ilink status",
					"version": "1.0.1", "protocol": 1,
					"data": map[string]any{"implementation": "native", "accounts": tc.accounts}})
			})
			defer srv.Close()
			s := dumpTestService(t, srv.URL)
			out, err := s.Call(context.Background(), "login_status", nil)
			if err != nil {
				t.Fatal(err)
			}
			result := out.(map[string]any)
			rows := result["accounts"].([]any)
			if result["state"] != tc.state || len(rows) != tc.wantRows || result["identity"] != tc.identity {
				t.Fatalf("status=%v", result)
			}
			if tc.state != "valid" && (result["valid"] != false || result["online"] != false) {
				t.Fatalf("invalid state reported valid/online: %v", result)
			}
		})
	}
}

func TestQueryAccountStatusAlwaysUsesDump(t *testing.T) {
	for _, mode := range []string{"", "weird", "legacy", " Legacy ", "dump"} {
		srv := channelServer(t, "/api/ilink/status", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": "ilink status",
				"version": "1.0.1", "protocol": 1,
				"data": map[string]any{"implementation": "native", "accounts": []map[string]any{
					{"identity": "pcmgr:42", "openid": "open-42", "provider": "pcmgr", "providerName": "电脑管家", "nickName": "A", "statusEn": "online", "online": true, "current": true},
				}}})
		})
		p, _ := app.Resolve(t.TempDir())
		cfg := config.New(t.TempDir() + "/config.json")
		if _, err := cfg.Update(context.Background(), map[string]any{"login_mode": mode}); err != nil {
			t.Fatal(err)
		}
		s := &Service{Paths: p, Config: cfg, Dump: dumpclient.New(dumpclient.Options{BaseURL: srv.URL, AutoStart: false})}
		out, err := s.Call(context.Background(), "login_status", nil)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		result := out.(map[string]any)
		if result["state"] != "valid" || result["identity"] != "pcmgr:42" {
			t.Fatalf("login_mode=%q chose wrong path: %v", mode, result)
		}
	}
}

func TestQueryAccountStatusSnapshotEventsAndChecks(t *testing.T) {
	var mu sync.Mutex
	nickname := "A"
	srv := channelServer(t, "/api/ilink/status", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		name := nickname
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": "ilink status",
			"version": "1.0.1", "protocol": 1,
			"data": map[string]any{"implementation": "native", "accounts": []map[string]any{
				{"identity": "pcmgr:42", "openid": "open-42", "provider": "pcmgr", "providerName": "电脑管家", "nickName": name, "statusEn": "online", "online": true, "current": true},
				{"identity": "pcmgr:43", "openid": "open-43", "provider": "pcmgr", "providerName": "电脑管家", "nickName": "B", "statusEn": "online", "online": true},
			}}})
	})
	defer srv.Close()
	s := dumpTestService(t, srv.URL)
	events := s.Events()
	if events == nil {
		t.Fatal("service has no event hub")
	}
	ch, cancel := events.Subscribe()
	defer cancel()
	firstRaw, err := s.Call(context.Background(), "login_status", nil)
	if err != nil {
		t.Fatal(err)
	}
	first := firstRaw.(map[string]any)
	if first["schema_version"] != PublicSchemaVersion || first["complete"] != true || first["state"] != "valid" ||
		first["current_id"] != "pcmgr:42" || first["workspace_id"] == "" || first["revision"].(int64) == 0 {
		t.Fatalf("first snapshot = %v", first)
	}
	if diag, _ := first["diagnostic"].(map[string]any); diag["code"] != "ok" {
		t.Fatalf("diagnostic = %v", first["diagnostic"])
	}
	select {
	case event := <-ch:
		t.Fatalf("initial snapshot published an event: %+v", event)
	default:
	}
	mu.Lock()
	nickname = "A2"
	mu.Unlock()
	secondRaw, err := s.Call(context.Background(), "login_status", nil)
	if err != nil {
		t.Fatal(err)
	}
	second := secondRaw.(map[string]any)
	if second["revision"] == first["revision"] {
		t.Fatalf("revision did not change: %v", second)
	}
	select {
	case event := <-ch:
		if event.Revision != second["revision"].(int64) || event.Reason != "refresh" {
			t.Fatalf("event = %+v", event)
		}
	default:
		t.Fatal("revision change did not publish AccountChanged")
	}
	s.RecordAccountCheck("pcmgr:42", 100, "offline", "ual_credentials_expired")
	thirdRaw, err := s.Call(context.Background(), "login_status", nil)
	if err != nil {
		t.Fatal(err)
	}
	third := thirdRaw.(map[string]any)
	rows := third["accounts"].([]any)
	rowA := rows[0].(map[string]any)
	rowB := rows[1].(map[string]any)
	if rowA["check_status"] != "offline" || rowA["check_error"] != "ual_credentials_expired" || rowA["last_checked_at"] != int64(100) {
		t.Fatalf("account check view missing: %v", rowA)
	}
	if rowB["check_status"] != nil || rowB["check_error"] != nil {
		t.Fatalf("check leaked to another account: %v", rowB)
	}
	if third["state"] != "valid" || third["current_id"] != "pcmgr:42" {
		t.Fatalf("check changed selection/state: %v", third)
	}
}
