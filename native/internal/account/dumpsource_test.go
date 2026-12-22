package account

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"wmpfworkbench/internal/config"
)

func TestDumpModeSessionFromFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	// 构造最小 account.json（与 wxapkg-dump schema=2 一致）
	jsonData := `{"schema":2,"account":{"nick_name":"tester","avatar":"http://a","state":"online","openid":"owTESTOPENID1234","session":{"login_buffer":"BUF","ual":{"access_token":"TOK","open_id":"owTESTOPENID1234","refresh_token":"REF","login_type":"WX","scope":"snsapi_login,snsapi_runtime_pcsdk","expires_in":7200,"cookies":[["accesstoken","TOK"],["openid","owTESTOPENID1234"],["logintype","WX"]]}}}}`
	if err := os.WriteFile(filepath.Join(home, "account.json"), []byte(jsonData), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	_, _ = cfg.Update(context.Background(), map[string]any{"login_mode": "dump", "selected_account": "owTESTOPENID1234"})
	s, err := New(cfg).Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.SDKToken != "TOK" || s.LoginBuffer != "BUF" {
		t.Fatalf("session=%+v", s)
	}
	if s.Pairs["openid"] != "owTESTOPENID1234" || s.Pairs["logintype"] != "WX" {
		t.Fatalf("pairs=%v", s.Pairs)
	}
	if s.Pairs["device_key"] != "default" {
		t.Fatalf("device_key must default to 'default' (buffer mint), got %q", s.Pairs["device_key"])
	}
}

func TestAccountKeyAndSessionFor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	activeJSON := `{"schema":2,"account":{"nick_name":"accA","state":"online","openid":"owACC_A","session":{"login_buffer":"BUFA","ual":{"access_token":"TOKA","open_id":"owACC_A","refresh_token":"REFA","login_type":"WX","scope":"snsapi_runtime_pcsdk","expires_in":7200}}}}`
	otherJSON := `{"schema":2,"account":{"nick_name":"accB","state":"online","openid":"owACC_B","session":{"login_buffer":"BUFB","ual":{"access_token":"TOKB","open_id":"owACC_B","refresh_token":"REFB","login_type":"WX","scope":"snsapi_runtime_pcsdk","expires_in":7200}}}}`
	if err := os.WriteFile(filepath.Join(home, "account.json"), []byte(activeJSON), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "accounts"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "accounts", "owACC_B.json"), []byte(otherJSON), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	_, _ = cfg.Update(context.Background(), map[string]any{"login_mode": "dump"})
	client := New(cfg)

	if key := client.AccountKey(context.Background()); key != "owACC_A" {
		t.Fatalf("AccountKey = %q, want owACC_A", key)
	}
	if _, err := client.SessionFor(context.Background(), "owACC_B"); err == nil {
		t.Fatal("used an unselected account")
	}
	if _, err := client.SessionFor(context.Background(), "../account"); err == nil {
		t.Fatalf("expected path traversal accountID to fail")
	}
	sA, err := client.Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sA.SDKToken != "TOKA" {
		t.Fatalf("account A unexpectedly modified: %+v", sA)
	}
}

func TestDumpAccountReadsChannelCredentials(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	// A PC Manager account: no WeChat openid, no OAuth access token, only a ticket.
	raw := `{"schema":3,"account":{"provider":"pcmgr","identity":"pcmgr:42","openid":"","nick_name":"管家","state":"online","session":{"login_buffer":"AUTHBUF","launch_buffer":"LAUNCHBUF","credentials":{"open_id":"owBIND","logintype":"WX"}}}}`
	path := filepath.Join(home, "account.json")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	env, creds, err := readDumpAccountFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if env["launch_buffer"] != "LAUNCHBUF" || env["login_buffer"] != "LAUNCHBUF" {
		t.Fatalf("buffer not taken from launch_buffer: %v", env)
	}
	acc, _ := env["account"].(map[string]any)
	if acc["id"] != "pcmgr:42" || acc["provider"] != "pcmgr" {
		t.Fatalf("channel identity missing: %v", acc)
	}
	if creds["openid"] != "owBIND" {
		t.Fatalf("creds=%v", creds)
	}
}

func TestDumpAccountForFindsTheSelectedChannel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	accounts := filepath.Join(home, "accounts")
	if err := os.MkdirAll(accounts, 0700); err != nil {
		t.Fatal(err)
	}
	appstore := `{"schema":3,"account":{"provider":"appstore","identity":"appstore:owA","openid":"owA","session":{"launch_buffer":"ABUF","credentials":{"access_token":"A","open_id":"owA"}}}}`
	pcmgr := `{"schema":3,"account":{"provider":"pcmgr","identity":"pcmgr:42","session":{"launch_buffer":"PBUF","credentials":{"open_id":"owB"}}}}`
	if err := os.WriteFile(filepath.Join(accounts, "appstore-appstore_owA.json"), []byte(appstore), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(accounts, "pcmgr-pcmgr_42.json"), []byte(pcmgr), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "account.json"), []byte(appstore), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	if _, _, err := readDumpAccountFor(cfg, "pcmgr:42"); err == nil {
		t.Fatal("read unselected account")
	}
	if err := os.WriteFile(filepath.Join(home, "account.json"), []byte(pcmgr), 0600); err != nil {
		t.Fatal(err)
	}
	env, _, err := readDumpAccountFor(cfg, "pcmgr:42")
	if err != nil {
		t.Fatal(err)
	}
	if env["launch_buffer"] != "PBUF" {
		t.Fatalf("wrong account file picked: %v", env)
	}
	if _, _, err := readDumpAccountFor(cfg, "owA"); err == nil {
		t.Fatal("old account survived switch")
	}
	if err := os.WriteFile(filepath.Join(home, "account.json"), []byte(appstore), 0600); err != nil {
		t.Fatal(err)
	}
	env, _, err = readDumpAccountFor(cfg, "owA")
	if err != nil || env["launch_buffer"] != "ABUF" {
		t.Fatalf("openid lookup failed: %v %v", env, err)
	}
}

func TestDumpAccountReadsBarePerAccountFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	dir := filepath.Join(home, "accounts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Per-account files are the bare record, unlike the wrapped account.json.
	bare := `{"provider":"qbbrowser","identity":"qbbrowser:owQB","nick_name":"微信用户","state":"online","openid":"owQB","session":{"launch_buffer":"QBUF","credentials":{"access_token":"QBAT","open_id":"owQB"}}}`
	path := filepath.Join(dir, "qbbrowser-qbbrowser_owQB.json")
	if err := os.WriteFile(path, []byte(bare), 0600); err != nil {
		t.Fatal(err)
	}
	env, creds, err := readDumpAccountFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if env["launch_buffer"] != "QBUF" || creds["accesstoken"] != "QBAT" {
		t.Fatalf("bare file not read: env=%v creds=%v", env, creds)
	}
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	if _, _, err := readDumpAccountFor(cfg, "qbbrowser:owQB"); err == nil {
		t.Fatal("missing mirror must not select a remembered account")
	}
}

func TestDumpAccountNormalizesGameAssistProvider(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	dir := filepath.Join(home, "accounts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// The sidecar's enum serializes GameAssist as `game_assist`; older and new
	// files both have to map to the canonical `gameassist` provider.
	bare := `{"provider":"game_assist","identity":"gameassist:owGA","nick_name":"微信用户","state":"online","openid":"owGA","session":{"launch_buffer":"GABUF","credentials":{"access_token":"GAAT","open_id":"owGA","scope":"snsapi_login,snsapi_runtime_pcsdk"}}}`
	path := filepath.Join(dir, "gameassist-gameassist_owGA.json")
	if err := os.WriteFile(path, []byte(bare), 0600); err != nil {
		t.Fatal(err)
	}
	env, creds, err := readDumpAccountFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if creds["provider"] != "gameassist" {
		t.Fatalf("provider=%v, want gameassist", creds["provider"])
	}
	if acc, _ := env["account"].(map[string]any); acc == nil || acc["provider"] != "gameassist" {
		t.Fatalf("env account=%v", env["account"])
	}
}

func TestDumpAccountKeepsPCManagerNativeCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pcmgr.json")
	raw := `{"provider":"pcmgr","identity":"pcmgr:42","nick_name":"管家","state":"online","openid":"owPM","session":{"launch_buffer":"PBUF","credentials":{"open_id":"owPM","login_type":"WX","extra":{"account_id":"42","loginkey":"KEY","client_guid":"abcdef0123456789abcdef0123456789"}}}}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	_, creds, err := readDumpAccountFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if creds["account_id"] != "42" || creds["loginkey"] != "KEY" || creds["client_guid"] != "abcdef0123456789abcdef0123456789" {
		t.Fatalf("pcmgr native credentials missing: %v", creds)
	}
}

func TestProfileScopeIsolatesNonAppStoreChannels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	_, _ = cfg.Update(context.Background(), map[string]any{"login_mode": "dump"})
	client := New(cfg)

	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "account.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"schema":2,"account":{"provider":"appstore","identity":"appstore:owA","openid":"owA","session":{"launch_buffer":"BUF","credentials":{"open_id":"owA"}}}}`)
	if scope := client.ProfileScope(context.Background()); scope != "" {
		t.Fatalf("appstore scope = %q, want empty", scope)
	}
	write(`{"schema":2,"account":{"provider":"pcmgr","identity":"pcmgr:42","openid":"owPM","session":{"launch_buffer":"BUF","credentials":{"open_id":"owPM","extra":{"account_id":"42"}}}}}`)
	pmScope := client.ProfileScope(context.Background())
	if pmScope == "" || !strings.HasPrefix(pmScope, "pcmgr-") {
		t.Fatalf("pcmgr scope = %q", pmScope)
	}
	write(`{"schema":2,"account":{"provider":"game_assist","identity":"gameassist:owGA","openid":"owGA","session":{"launch_buffer":"BUF","credentials":{"open_id":"owGA"}}}}`)
	gaScope := client.ProfileScope(context.Background())
	if gaScope == "" || !strings.HasPrefix(gaScope, "gameassist-") || gaScope == pmScope {
		t.Fatalf("gameassist scope = %q (pcmgr=%q)", gaScope, pmScope)
	}
}
