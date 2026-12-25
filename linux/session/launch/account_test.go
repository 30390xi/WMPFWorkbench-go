package launch

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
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

	"wmpf-lab/session/account"
)

const appAccountJSON = `{
  "schema": 2,
  "account": {
    "nick_name": "Tester",
    "openid": "open-1",
    "identity": "appstore:open-1",
    "provider": "appstore",
    "device": "default",
    "session": {
      "launch_buffer": "bGF1bmNo",
      "login_buffer": "bG9naW4=",
      "expire_time": 1900000000,
      "credentials": {
        "provider": "appstore",
        "access_token": "access-old",
        "open_id": "open-1",
        "refresh_token": "refresh-old",
        "login_type": "WX",
        "scope": "",
        "cookies": [["accesstoken", "access-old"], ["refreshtoken", "refresh-old"]],
        "extra": {}
      }
    }
  }
}`

func loadAppAccount(t *testing.T, content string) *account.Account {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "account.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	acct, err := account.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return acct
}

func TestSessionFromAccountMapsFields(t *testing.T) {
	acct := loadAppAccount(t, appAccountJSON)
	sess := SessionFromAccount(acct)
	if sess.Provider != "appstore" || sess.OpenID != "open-1" || sess.AccessToken != "access-old" || sess.LoginBuffer != "bGF1bmNo" || sess.DeviceKey != "default" {
		t.Fatalf("session = %+v", sess)
	}
	if sess.GUID != "" || !strings.Contains(sess.Cookie, "openid=open-1") {
		t.Fatalf("cookie/guid = %q / %q", sess.Cookie, sess.GUID)
	}
}

func TestMintForAccountAppstoreTicketAndConfig(t *testing.T) {
	acct := loadAppAccount(t, appAccountJSON)
	var mu sync.Mutex
	var ticketPayload map[string]any
	var ticketSigHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pc_yyb_client/pcyyb_get_app_detail":
			_, _ = io.WriteString(w, `{"code":0,"data":{"apps":{"one":{"pkg_name":"wx0123456789abcdef","app_name":"Demo","status":1,"game_type":2}}}}`)
		case "/v3/pcyyb_encrypt_wx_mini_program_launch_param":
			_, _ = io.WriteString(w, `{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`)
		case "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = json.Unmarshal(raw, &ticketPayload)
			ticketSigHeaders = r.Header.Clone()
			mu.Unlock()
			ts, nonce := r.Header.Get("Ual-Access-Timestamp"), r.Header.Get("Ual-Access-Nonce")
			sum := md5.Sum([]byte(string(raw) + ts + "wgrdg373hy26ww2" + nonce))
			if got := r.Header.Get("Ual-Access-Signature"); got != hex.EncodeToString(sum[:]) {
				t.Errorf("ticket signature = %s, want %s", got, hex.EncodeToString(sum[:]))
			}
			_, _ = io.WriteString(w, `{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["`+base64.StdEncoding.EncodeToString([]byte("ticket"))+`"]}}}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(WithEndpoint(srv.URL))
	c.backoff = func(int) time.Duration { return 0 }
	res, err := c.MintForAccount(context.Background(), acct, testAppID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Config) == 0 || res.Meta.AppID != testAppID || res.Meta.ListingState != "listed" || res.Meta.GameType != 2 {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(string(res.Config), "wxd44977328b36e647") {
		t.Fatalf("config missing appstore host identity")
	}
	if ticketSigHeaders.Get("Ual-Access-Businessid") != "pc_yyb_auth" {
		t.Fatalf("ticket business = %q", ticketSigHeaders.Get("Ual-Access-Businessid"))
	}
	listS := ticketPayload["extInfo"].(map[string]any)["listS"].(map[string]any)
	if got := listS["unionid"].(map[string]any)["value"].([]any)[0]; got != "open-1" {
		t.Fatalf("unionid = %v", got)
	}
	if got := listS["user_id"].(map[string]any)["value"].([]any)[0]; got != "open-1" {
		t.Fatalf("user_id = %v", got)
	}
	if got := ticketPayload["extInfo"].(map[string]any)["listI"].(map[string]any)["user_type"].(map[string]any)["value"].([]any)[0]; got != float64(0) {
		t.Fatalf("user_type = %v", got)
	}
	ticket, err := c.LoginTicketForAccount(context.Background(), acct)
	if err != nil || ticket != base64.StdEncoding.EncodeToString([]byte("ticket")) {
		t.Fatalf("ticket = %q, err=%v", ticket, err)
	}
}

func TestMintForAccountDoesNotRefreshOrRewriteExpiredAccount(t *testing.T) {
	acct := loadAppAccount(t, appAccountJSON)
	before, err := os.ReadFile(acct.Path)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathAppDetail:
			_, _ = io.WriteString(w, `{"code":0,"data":{"apps":{"one":{"pkg_name":"wx0123456789abcdef","app_name":"Demo","status":1,"game_type":2}}}}`)
		case pathEncryptLaunch:
			_, _ = io.WriteString(w, `{"code":42001,"msg":"access_token expired"}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(WithEndpoint(srv.URL))
	if _, err := c.MintForAccount(context.Background(), acct, testAppID, ""); err == nil || !isTokenExpired(err) {
		t.Fatalf("expected original expiration error, got %v", err)
	}
	if after, err := os.ReadFile(acct.Path); err != nil || string(after) != string(before) {
		t.Fatal("launch modified the account")
	}
}

func TestMintForAccountRejectsQbrowserAndPcmgrCredentialGaps(t *testing.T) {
	acct := loadAppAccount(t, appAccountJSON)
	acct.Provider = account.ProviderQbbrowser
	if _, err := New().MintForAccount(context.Background(), acct, testAppID, ""); err == nil {
		t.Fatal("qbrowser should be rejected")
	}
	bad := loadAppAccount(t, appAccountJSON)
	bad.Provider = account.ProviderPcmgr
	bad.Pairs["provider"] = account.ProviderPcmgr
	if _, err := New().MintForAccount(context.Background(), bad, testAppID, ""); err == nil || !strings.Contains(err.Error(), "PC Manager") {
		t.Fatalf("pcmgr missing creds err = %v", err)
	}
}
