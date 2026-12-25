package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"wmpf-lab/session/launch"
)

func TestRunAccountWritesConfigAndPrintsMetadata(t *testing.T) {
	const appID = "wx0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/pc_yyb_client/pcyyb_get_app_detail":
			_, _ = io.WriteString(w, `{"code":0,"data":{"apps":{"one":{"pkg_name":"`+appID+`","app_name":"AccountApp","status":1,"game_type":2}}}}`)
		case "/v3/pcyyb_encrypt_wx_mini_program_launch_param":
			_, _ = io.WriteString(w, `{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`)
		case "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth":
			_, _ = io.WriteString(w, `{"code":0,"extInfo":{"listS":{"login_buffer":{"value":["dGlja2V0"]}}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	store := t.TempDir()
	accountJSON := `{"schema":2,"account":{"nick_name":"Tester","openid":"open-1","identity":"appstore:open-1","provider":"appstore","device":"default","session":{"launch_buffer":"bGF1bmNo","expire_time":1900000000,"credentials":{"provider":"appstore","access_token":"account-secret","open_id":"open-1","refresh_token":"account-refresh","login_type":"WX","scope":"snsapi_runtime_pcsdk","cookies":[["accesstoken","account-secret"]],"extra":{}}}}}`
	if err := os.WriteFile(filepath.Join(store, "account.json"), []byte(accountJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "launch.bin")
	var stdout bytes.Buffer
	client := launch.New(launch.WithEndpoint(srv.URL))
	if err := runAccount(store, "", appID, "", outPath, 10*time.Second, client, &stdout); err != nil {
		t.Fatal(err)
	}
	cfgBytes, err := os.ReadFile(outPath)
	if err != nil || len(cfgBytes) == 0 {
		t.Fatalf("read output: len=%d err=%v", len(cfgBytes), err)
	}
	if info, err := os.Stat(outPath); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatal("config must be private")
	}
	line := strings.TrimSpace(stdout.String())
	for _, secret := range []string{"account-secret", "account-refresh"} {
		if strings.Contains(line, secret) {
			t.Fatalf("stdout leaked secret %q: %s", secret, line)
		}
	}
	var meta launch.Metadata
	if err := json.Unmarshal([]byte(line), &meta); err != nil {
		t.Fatalf("invalid metadata JSON: %v", err)
	}
	if meta.AppID != appID || meta.AppName != "AccountApp" || meta.GameType != 2 || meta.Provider != "appstore" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
}
