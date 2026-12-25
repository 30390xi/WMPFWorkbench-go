package login

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wmpf-lab/session/dumpclient"
)

const sidecarAccountJSON = `{"schema":2,"account":{"nick_name":"SC","openid":"open-sc","identity":"appstore:open-sc","provider":"appstore","device":"default","session":{"launch_buffer":"bGF1bmNo","login_buffer":"bG9naW4=","expire_time":1900000000,"credentials":{"access_token":"tok","open_id":"open-sc","refresh_token":"ref","login_type":"WX","scope":"snsapi_runtime_pcsdk","cookies":[],"extra":{}}}}}`

func TestSidecarLoginFlowAndStatus(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var products []string
	checks := 0
	pcmgrStatus := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(data any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": "x", "version": "1.0.6", "protocol": 1, "data": data})
		}
		switch r.URL.Path {
		case "/api/ilink/channels":
			write(map[string]any{"channels": []map[string]any{{"id": "appstore", "available": true, "default": true}, {"id": "pcmgr", "available": true}}})
		case "/api/ilink/login/qr":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			prod, _ := body["product"].(string)
			mu.Lock()
			products = append(products, prod)
			mu.Unlock()
			if prod == "" {
				prod = "appstore"
			}
			write(map[string]any{"sessionId": "sid-1", "qrImage": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte{0xff, 0xd8, 0xff, 0xe0}), "expiresIn": 120, "product": prod})
		case "/api/ilink/login/check":
			mu.Lock()
			checks++
			// Only the first mock flow is confirmed. A cancelled second
			// poll must not re-select the account after the test changes it.
			status := "waiting"
			if len(products) == 1 {
				if checks == 1 {
					status = "scanned"
				} else {
					status = "confirmed"
					pcmgrStatus = true
				}
			}
			mu.Unlock()
			write(map[string]any{"status": status, "nickName": "SC", "openid": "open-sc"})
		case "/api/ilink/status":
			mu.Lock()
			visible := pcmgrStatus
			mu.Unlock()
			if visible {
				write(map[string]any{"implementation": "native", "account": map[string]any{"identity": "pcmgr:open-sc", "openid": "open-sc", "provider": "pcmgr", "providerName": "电脑管家", "nickName": "SC", "online": true, "current": true}})
			} else {
				write(map[string]any{"implementation": "native", "account": map[string]any{"identity": "appstore:open-sc", "openid": "open-sc", "provider": "appstore", "providerName": "应用宝", "nickName": "SC", "online": true, "current": true}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	ts := registerTools(Deps{Dump: dumpclient.New(dumpclient.Options{BaseURL: srv.URL}), AccountStore: dir, PollInterval: time.Millisecond})
	st, err := ts.call(context.Background(), "login_status", `{}`)
	if err != nil || st["checked_online"] != true || st["login_service"] == nil {
		t.Fatalf("initial status = %v, err=%v", st, err)
	}
	start, err := ts.call(context.Background(), "login", `{"action":"start","channel":"pcmgr"}`)
	if err != nil {
		t.Fatal(err)
	}
	if start["state"] != "pending" || start["login_id"] == "" || start["qr_image"] == "" {
		t.Fatalf("start = %v", start)
	}
	loginID, _ := start["login_id"].(string)
	// Wait for the background poll to reach saved.
	var last map[string]any
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		last, err = ts.call(context.Background(), "login", `{"action":"status","login_id":"`+loginID+`"}`)
		if err != nil {
			t.Fatal(err)
		}
		if last["state"] == "saved" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if last["state"] != "saved" || last["channel"] != "pcmgr" {
		t.Fatalf("final flow = %v", last)
	}
	mu.Lock()
	gotProducts := append([]string(nil), products...)
	mu.Unlock()
	if len(gotProducts) == 0 || gotProducts[0] != "pcmgr" {
		t.Fatalf("products = %v", gotProducts)
	}
	// Default channel start uses the only visible channel, PC Manager.
	start2, err := ts.call(context.Background(), "login", `{"action":"start"}`)
	if err != nil || start2["state"] != "pending" {
		t.Fatalf("default start = %v err=%v", start2, err)
	}
	mu.Lock()
	if len(products) < 2 || products[1] != "pcmgr" {
		t.Fatalf("default product = %v", products)
	}
	mu.Unlock()
	if _, err := ts.call(context.Background(), "login", `{"action":"cancel","login_id":"`+loginID+`"}`); err != nil {
		t.Fatal(err)
	}
	if id, _ := start2["login_id"].(string); id != "" {
		if _, err := ts.call(context.Background(), "login", `{"action":"cancel","login_id":"`+id+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	pcmgrStatus = false
	mu.Unlock()

	if err := os.WriteFile(filepath.Join(dir, "account.json"), []byte(sidecarAccountJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	st2, err := ts.call(context.Background(), "login_status", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if st2["state"] != "none" || st2["nickname"] != "" || st2["provider"] != "" || st2["selected_account"] != "" {
		t.Fatalf("loaded status = %v", st2)
	}
	raw, _ := json.Marshal(st2)
	if strings.Contains(string(raw), dir) || st2["diagnostics"] != nil {
		t.Fatalf("unexpected local file data in status: %s", raw)
	}
}

func TestSidecarAccountManagement(t *testing.T) {
	dir := t.TempDir()
	type account struct {
		Identity string `json:"identity"`
		OpenID   string `json:"openid"`
		Provider string `json:"provider"`
		Name     string `json:"providerName"`
		Nick     string `json:"nickName"`
		Online   bool   `json:"online"`
		Current  bool   `json:"current"`
	}
	var mu sync.Mutex
	current := "pcmgr:42"
	all := []account{
		{Identity: "pcmgr:42", OpenID: "open-pc", Provider: "pcmgr", Name: "电脑管家", Nick: "PC", Online: true},
		{Identity: "pcmgr:43", OpenID: "open-pc2", Provider: "pcmgr", Name: "电脑管家", Nick: "PC2", Online: true},
		{Identity: "appstore:open-ap", OpenID: "open-ap", Provider: "appstore", Name: "应用宝", Nick: "AP"},
		{Identity: "gameassist:g1", OpenID: "open-g", Provider: "gameassist", Name: "手游助手", Nick: "G"},
	}
	rows := func() ([]account, *account) {
		var list []account
		var cur *account
		for _, a := range all {
			a.Current = a.Identity == current
			if a.Current {
				copied := a
				cur = &copied
			}
			list = append(list, a)
		}
		return list, cur
	}
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(data any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": "x", "version": "1.0.6", "protocol": 1, "data": data})
		}
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.URL.Path == "/api/ilink/status":
			list, cur := rows()
			write(map[string]any{"implementation": "native", "account": cur, "accounts": list})
		case r.URL.Path == "/api/ilink/channels":
			write(map[string]any{"channels": []map[string]any{
				{"id": "appstore", "name": "应用宝", "available": true, "default": true},
				{"id": "pcmgr", "name": "电脑管家", "available": true},
				{"id": "gameassist", "name": "手游助手", "available": true},
				{"id": "qqbrowser", "name": "QQ浏览器", "available": true},
				{"id": "qq", "name": "QQ", "available": false},
			}})
		case r.URL.Path == "/api/ilink/account/keepalive":
			list, cur := rows()
			write(map[string]any{"account": cur, "accounts": list})
		case r.URL.Path == "/api/ilink/account/select":
			var body struct {
				Identity string `json:"identity"`
				OpenID   string `json:"openid"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			current = body.Identity
			list, cur := rows()
			write(map[string]any{"account": cur, "accounts": list})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/ilink/account/"):
			ref := strings.TrimPrefix(r.URL.Path, "/api/ilink/account/")
			kept := all[:0]
			for _, a := range all {
				if a.Identity != ref {
					kept = append(kept, a)
				}
			}
			all = kept
			if current == ref && len(all) > 0 {
				current = all[0].Identity
			}
			write(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	ts := registerTools(Deps{Dump: dumpclient.New(dumpclient.Options{BaseURL: srv.URL}), AccountStore: dir, PollInterval: time.Millisecond})
	ctx := context.Background()

	st, err := ts.call(ctx, "login_status", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	accounts, _ := st["accounts"].([]any)
	if len(accounts) != 2 || st["identity"] != "pcmgr:42" || st["state"] != "valid" {
		t.Fatalf("login_status accounts = %v", st)
	}
	for _, item := range accounts {
		if row, _ := item.(map[string]any); row["provider"] != "pcmgr" {
			t.Fatalf("hidden provider leaked: %v", row)
		}
	}

	channelsOut, err := ts.call(ctx, "login", `{"action":"channels"}`)
	if err != nil || channelsOut["ok"] != true {
		t.Fatalf("channels = %v err=%v", channelsOut, err)
	}
	channels, _ := channelsOut["channels"].([]any)
	if len(channels) != 1 {
		t.Fatalf("channels = %v", channelsOut["channels"])
	}
	first, _ := channels[0].(map[string]any)
	if first["id"] != "pcmgr" {
		t.Fatalf("channels = %v", channels)
	}

	out, err := ts.call(ctx, "login", `{"action":"accounts"}`)
	if err != nil || out["selected_account"] != "pcmgr:42" || len(out["accounts"].([]any)) != 2 {
		t.Fatalf("accounts = %v err=%v", out, err)
	}
	for _, item := range out["accounts"].([]any) {
		if row, _ := item.(map[string]any); row["provider"] != "pcmgr" {
			t.Fatalf("action=accounts leaked hidden provider: %v", row)
		}
	}

	out, err = ts.call(ctx, "login", `{"action":"keepalive"}`)
	if err != nil || out["ok"] != true || out["online"] != true {
		t.Fatalf("keepalive = %v err=%v", out, err)
	}

	out, err = ts.call(ctx, "login", `{"action":"select","account":"pcmgr:43"}`)
	if err != nil || out["selected_account"] != "pcmgr:43" {
		t.Fatalf("select = %v err=%v", out, err)
	}
	if change, _ := out["change"].(map[string]any); change["status"] != AccountChangeOK || change["ok"] != true || change["current_id"] != "pcmgr:43" {
		t.Fatalf("select change = %v", out["change"])
	}

	out, err = ts.call(ctx, "login", `{"action":"delete","account":"pcmgr:43"}`)
	if err != nil || out["deleted"] != "pcmgr:43" || len(out["accounts"].([]any)) != 1 || out["selected_account"] != "pcmgr:42" {
		t.Fatalf("delete = %v err=%v", out, err)
	}
	if change, _ := out["change"].(map[string]any); change["status"] != AccountChangeOK || change["ok"] != true || change["current_id"] != "pcmgr:42" {
		t.Fatalf("delete change = %v", out["change"])
	}

	if _, err := ts.call(ctx, "login", `{"action":"select","account":" "}`); err == nil {
		t.Fatal("select without account succeeded")
	}
	if _, err := ts.call(ctx, "login", `{"action":"delete","account":" "}`); err == nil {
		t.Fatal("delete without account succeeded")
	}
	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	joined := strings.Join(gotCalls, ",")
	for _, want := range []string{
		"POST /api/ilink/account/keepalive",
		"POST /api/ilink/account/select",
		"DELETE /api/ilink/account/pcmgr:43",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("sidecar calls %q missing %q", joined, want)
		}
	}
}

const sidecarPcmgrAccountJSON = `{"schema":2,"account":{"nick_name":"PC","openid":"open-pc","identity":"pcmgr:42","provider":"pcmgr","device":"default","session":{"launch_buffer":"bGF1bmNo","login_buffer":"bG9naW4=","expire_time":86400,"credentials":{"access_token":"tok","open_id":"open-pc","refresh_token":"ref","login_type":"WX","scope":"snsapi_runtime_pcsdk","expires_at":1900000000,"cookies":[],"extra":{}}}}}`

func TestSidecarScanCheckFlow(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "account.json"), []byte(sidecarPcmgrAccountJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	checkCalls := 0
	var returned []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(data any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": "x", "version": "1.0.1", "protocol": 1, "data": data})
		}
		switch r.URL.Path {
		case "/api/ilink/channels":
			write(map[string]any{"channels": []map[string]any{{"id": "pcmgr", "available": true}}})
		case "/api/ilink/login/qr":
			write(map[string]any{
				"sessionId": "sid-1", "product": "pcmgr", "channelName": "电脑管家", "expiresIn": 120,
				"qrContent": "https://open.weixin.qq.com/connect/qrcode/test",
				"qrImage":   "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte{0xff, 0xd8, 0xff, 0xe0}),
			})
		case "/api/ilink/login/check":
			mu.Lock()
			checkCalls++
			n := checkCalls
			mu.Unlock()
			status := "waiting"
			switch n {
			case 2:
				time.Sleep(80 * time.Millisecond)
				status = "scanned"
			case 3:
				time.Sleep(80 * time.Millisecond)
				status = "authorized"
			case 4:
				status = "confirmed"
			default:
				if n > 4 {
					status = "confirmed"
				}
			}
			mu.Lock()
			returned = append(returned, status)
			mu.Unlock()
			if status == "confirmed" {
				write(map[string]any{"status": "confirmed", "nickName": "PC", "openid": "open-pc"})
			} else {
				write(map[string]any{"status": status})
			}
		case "/api/ilink/status":
			write(map[string]any{
				"implementation": "native",
				"account": map[string]any{"identity": "pcmgr:42", "openid": "open-pc", "provider": "pcmgr",
					"providerName": "电脑管家", "nickName": "PC", "online": true, "current": true},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	ts := registerTools(Deps{Dump: dumpclient.New(dumpclient.Options{BaseURL: srv.URL}), AccountStore: dir, PollInterval: time.Millisecond})
	start, err := ts.call(context.Background(), "login", `{"action":"start","channel":"pcmgr"}`)
	if err != nil {
		t.Fatal(err)
	}
	if start["state"] != LoginPending || start["login_id"] == "" || start["qr_content"] == nil {
		t.Fatalf("start = %v", start)
	}
	id, _ := start["login_id"].(string)
	seen := map[string]bool{}
	var last map[string]any
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		last, err = ts.call(context.Background(), "login", `{"action":"status","login_id":"`+id+`"}`)
		if err != nil {
			t.Fatal(err)
		}
		state, _ := last["state"].(string)
		seen[state] = true
		if state == LoginSaved {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if last["state"] != LoginSaved {
		t.Fatalf("final = %v (seen %v)", last, seen)
	}
	for _, state := range []string{LoginPending, LoginScanned, LoginSaved} {
		if !seen[state] {
			t.Fatalf("state %q was not observed: %v", state, seen)
		}
	}
	if last["ok"] != true || last["channel"] != "pcmgr" || last["provider"] != "pcmgr" ||
		last["provider_name"] != "电脑管家" || last["nickname"] != "PC" || last["openid"] != "open-pc" ||
		last["identity"] != "pcmgr:42" {
		t.Fatalf("saved detail = %v", last)
	}
	for _, key := range []string{"creds_path", "account_file", "qr_file", "expiry"} {
		if _, found := last[key]; found {
			t.Fatalf("unexpected local field %q", key)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "login-qr.jpg")); !os.IsNotExist(err) {
		t.Fatal("a QR image was persisted by the workbench")
	}
	if last["qr_image"] != nil {
		t.Fatalf("saved flow still carries qr_image: %v", last)
	}
	mu.Lock()
	gotCalls, gotReturned := checkCalls, append([]string(nil), returned...)
	mu.Unlock()
	if gotCalls < 4 || len(gotReturned) < 4 || gotReturned[0] != "waiting" || gotReturned[1] != "scanned" ||
		gotReturned[2] != "authorized" || gotReturned[3] != "confirmed" {
		t.Fatalf("check calls = %d, returned = %v", gotCalls, gotReturned)
	}
}

func TestSidecarCheckTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		name     string
		check    map[string]any
		checkErr string
		want     string
		wantErr  string
	}{
		{"cancelled", map[string]any{"status": "cancelled"}, "", LoginCancelled, ""},
		{"expired", map[string]any{"status": "expired"}, "", LoginExpired, ""},
		{"exchange_failed", nil, "login confirmed, but exchanging it failed: boom", LoginFailed, "exchanging it failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				write := func(data any) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "command": "x", "version": "1.0.1", "protocol": 1, "data": data})
				}
				switch r.URL.Path {
				case "/api/ilink/channels":
					write(map[string]any{"channels": []map[string]any{{"id": "pcmgr", "available": true}}})
				case "/api/ilink/login/qr":
					write(map[string]any{
						"sessionId": "sid-1", "product": "pcmgr", "expiresIn": 120,
						"qrImage": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte{0xff, 0xd8, 0xff, 0xe0}),
					})
				case "/api/ilink/status":
					write(map[string]any{"implementation": "native"})
				case "/api/ilink/login/check":
					if tc.checkErr != "" {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"ok": false, "command": "ilink login check",
							"error": map[string]any{"code": "upstream", "message": tc.checkErr},
						})
						return
					}
					write(tc.check)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			ts := registerTools(Deps{Dump: dumpclient.New(dumpclient.Options{BaseURL: srv.URL}), AccountStore: dir, PollInterval: time.Millisecond})
			start, err := ts.call(context.Background(), "login", `{"action":"start","channel":"pcmgr"}`)
			if err != nil {
				t.Fatal(err)
			}
			id, _ := start["login_id"].(string)
			if id == "" {
				t.Fatalf("start = %v", start)
			}
			var last map[string]any
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				last, err = ts.call(context.Background(), "login", `{"action":"status","login_id":"`+id+`"}`)
				if err != nil {
					t.Fatal(err)
				}
				state, _ := last["state"].(string)
				if state != LoginStarting && state != LoginPending && state != LoginScanned {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if last["state"] != tc.want {
				t.Fatalf("state = %v, want %s (last %v)", last["state"], tc.want, last)
			}
			if tc.wantErr != "" {
				msg, _ := last["error"].(string)
				if !strings.Contains(msg, tc.wantErr) {
					t.Fatalf("error = %q, want %q", msg, tc.wantErr)
				}
			}
		})
	}
}

func TestNormalizeQRImageData(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00}
	rawPNG := base64.StdEncoding.EncodeToString(png)
	if uri, data := normalizeQRImageData(rawPNG); uri != "data:image/png;base64,"+rawPNG || string(data) != string(png) {
		t.Fatalf("bare png = %q %x", uri, data)
	}
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
	rawJPEG := base64.StdEncoding.EncodeToString(jpeg)
	if uri, data := normalizeQRImageData(rawJPEG); uri != "data:image/jpeg;base64,"+rawJPEG || string(data) != string(jpeg) {
		t.Fatalf("bare jpeg = %q %x", uri, data)
	}
	if uri, data := normalizeQRImageData("data:image/jpeg;base64," + rawJPEG); uri != "data:image/jpeg;base64,"+rawJPEG || len(data) != len(jpeg) {
		t.Fatalf("data uri = %q %x", uri, data)
	}
	if uri, data := normalizeQRImageData("https://example.invalid/qr.png"); uri != "https://example.invalid/qr.png" || data != nil {
		t.Fatalf("url = %q %x", uri, data)
	}
}

func TestSidecarUnavailableStatusIsUnknownNotLocalValid(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "account.json"), []byte(sidecarPcmgrAccountJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := registerTools(Deps{
		Dump:         dumpclient.New(dumpclient.Options{BaseURL: "http://127.0.0.1:1"}),
		AccountStore: dir,
	})
	ctx := context.Background()
	for _, tc := range []struct {
		name, tool, args string
	}{
		{"login_status", "login_status", `{}`},
		{"accounts", "login", `{"action":"accounts"}`},
		{"list", "login", `{"action":"list"}`},
	} {
		out, err := ts.call(ctx, tc.tool, tc.args)
		if err != nil {
			t.Fatalf("%s returned tool error: %v", tc.name, err)
		}
		if out["ok"] != false || out["state"] != "unknown" || out["valid"] != false || out["online"] != false {
			t.Fatalf("%s = %v", tc.name, out)
		}
		if rows, _ := out["accounts"].([]any); len(rows) != 0 {
			t.Fatalf("%s kept rows: %v", tc.name, rows)
		}
		if out["identity"] != "" || out["nickname"] != "" || out["provider"] != "" {
			t.Fatalf("%s leaked local summary: %v", tc.name, out)
		}
		diag, _ := out["diagnostic"].(map[string]any)
		if diag["code"] != "unavailable" {
			t.Fatalf("%s diagnostic = %v", tc.name, out["diagnostic"])
		}
		msg, _ := out["error"].(string)
		if msg == "" || strings.Contains(msg, dir) {
			t.Fatalf("%s error = %q", tc.name, msg)
		}
		raw, _ := json.Marshal(out)
		if strings.Contains(string(raw), dir) || strings.Contains(string(raw), "creds_path") || strings.Contains(string(raw), `"account_file":`) || strings.Contains(string(raw), "remote_home") {
			t.Fatalf("%s leaked work path: %s", tc.name, raw)
		}
	}
}

func TestStatusUsesOnlyServiceWhenDiskDisagrees(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")
	if err := os.WriteFile(path, []byte(`{"schema":2,"account":{"identity":"pcmgr:disk","provider":"pcmgr","nick_name":"stale-name"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ilink/status" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"version":"1.0.6","protocol":1,"data":{"account":{"identity":"pcmgr:remote","provider":"pcmgr","nickName":"service-name","online":true},"accounts":[{"identity":"pcmgr:remote","provider":"pcmgr","current":true}]}}`))
	}))
	defer srv.Close()
	ts := registerTools(Deps{Dump: dumpclient.New(dumpclient.Options{BaseURL: srv.URL}), AccountStore: dir})
	for _, tc := range []struct{ name, params string }{{"login_status", `{}`}, {"login", `{"action":"accounts"}`}} {
		st, err := ts.call(context.Background(), tc.name, tc.params)
		if err != nil || st["identity"] != "pcmgr:remote" || st["nickname"] != "service-name" || st["state"] != "valid" || len(publicRows(st)) != 1 {
			t.Fatalf("%s: %v %v", tc.name, st, err)
		}
		raw, _ := json.Marshal(st)
		for _, forbidden := range []string{"stale-name", "pcmgr:disk", "account_file_exists", dir} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("%s returned local data", tc.name)
			}
		}
		if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "broken" {
		t.Fatal("query repaired or replaced the account file")
	}
}
