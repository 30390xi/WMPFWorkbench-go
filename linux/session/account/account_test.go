package account

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testAppJSON = `{
  "schema": 2,
  "account": {
    "nick_name": "Tester",
    "avatar": "a.png",
    "state": "online",
    "openid": "open-1",
    "identity": "appstore:open-1",
    "provider": "appstore",
    "device": "default",
    "session": {
      "login_buffer": "login-base64",
      "launch_buffer": "launch-base64",
      "expire_time": 1700000000,
      "credentials": {
        "provider": "appstore",
        "access_token": "access-old",
        "open_id": "open-1",
        "refresh_token": "refresh-old",
        "login_type": "WX",
        "scope": "snsapi_login,snsapi_runtime_pcsdk",
        "expires_in": 7200,
        "cookies": [["accesstoken", "access-old"], ["refreshtoken", "refresh-old"], ["guid", "guid-from-cookie"]],
        "extra": {}
      }
    }
  }
}`

const testPcmgrJSON = `{
  "provider": "pcmgr",
  "identity": "pcmgr:42",
  "openid": "",
  "nick_name": "PC",
  "device": "default",
  "session": {
    "login_buffer": "legacy-ticket",
    "launch_buffer": "new-ticket",
    "expire_time": 1700000001,
    "ual": {
      "provider": "pcmgr",
      "cookies": [],
      "extra": {"account_id": "42", "loginkey": "secret-key", "client_guid": "0123456789abcdef0123456789abcdef"}
    }
  }
}`

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadWrapperAndMapping(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "account.json"), testAppJSON)
	acct, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if acct.Provider != "appstore" || acct.Identity != "appstore:open-1" || acct.OpenID != "open-1" || acct.LaunchTicket() != "launch-base64" {
		t.Fatalf("account = %+v", acct)
	}
	if acct.Pairs["provider"] != "appstore" || acct.Pairs["identity"] != "appstore:open-1" || acct.Pairs["guid"] != "guid-from-cookie" {
		t.Fatalf("pairs = %v", acct.Pairs)
	}
	if acct.ProfileScope() != "" {
		t.Fatalf("appstore scope = %q", acct.ProfileScope())
	}
	info := Inspect(dir)
	if !info.Exists || !info.HasLaunchBuffer || !info.HasAccessToken || info.ParseError != "" || info.ExpiresAtMissing {
		t.Fatalf("inspect = %+v", info)
	}
}

func TestLoadForRequiresSelectedAccountAndProfileScope(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "account.json"), testAppJSON)
	writeFile(t, filepath.Join(dir, "accounts", "pcmgr-42.json"), testPcmgrJSON)
	if _, err := LoadFor(dir, "pcmgr:42"); err == nil {
		t.Fatal("read an unselected copy")
	}
	writeFile(t, filepath.Join(dir, "account.json"), `{"schema":2,"account":`+testPcmgrJSON+`}`)
	acct, err := LoadFor(dir, "pcmgr:42")
	if err != nil {
		t.Fatal(err)
	}
	if acct.Provider != "pcmgr" || acct.Identity != "pcmgr:42" || acct.LaunchTicket() != "new-ticket" {
		t.Fatalf("pcmgr account = %+v", acct)
	}
	if acct.Pairs["account_id"] != "42" || acct.Pairs["loginkey"] != "secret-key" || acct.Pairs["client_guid"] != "0123456789abcdef0123456789abcdef" || acct.Pairs["guid"] != acct.Pairs["client_guid"] {
		t.Fatalf("pcmgr pairs = %v", acct.Pairs)
	}
	scope := acct.ProfileScope()
	if !strings.HasPrefix(scope, "pcmgr-") || len(scope) != len("pcmgr-")+16 {
		t.Fatalf("scope = %q", scope)
	}
	// A wrong identity must not match the active account.
	if _, err := LoadFor(dir, "pcmgr:99"); err == nil {
		t.Fatal("wrong identity unexpectedly loaded")
	}
}

func TestLoadErrorsAndDefaultStore(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load(dir); err == nil {
		t.Fatal("missing account should fail")
	}
	writeFile(t, filepath.Join(dir, "account.json"), `{"schema":2,"account":{"openid":"o","session":{"credentials":{}}}}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "启动票据") {
		t.Fatalf("missing ticket err = %v", err)
	}
	t.Setenv("WXAPKG_REMOTE_HOME", dir)
	if got := DefaultStoreDir(); got != dir {
		t.Fatalf("store dir = %q", got)
	}
}

func TestOnlyCurrentMirrorCanBeRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store.json")
	current := filepath.Join(dir, "account.json")
	saved := filepath.Join(dir, "accounts", "pcmgr-42.json")
	writeFile(t, current, testAppJSON)
	writeFile(t, saved, testPcmgrJSON)
	for _, path := range []string{dir, current} {
		if _, err := LoadFor(path, "open-1"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := LoadFor(saved, "pcmgr:42"); err == nil {
		t.Fatal("accepted a remembered copy")
	}
	if got := Inspect(saved); got.Exists || got.ParseError == "" {
		t.Fatal("inspected a remembered copy")
	}
	writeFile(t, current, strings.Replace(testAppJSON, `"schema": 2`, `"schema": 3`, 1))
	if _, err := Load(dir); err != nil || Inspect(dir).Schema != 3 {
		t.Fatal("failed to read a Windows v3 mirror")
	}
	for _, schema := range []string{"4", "0", "null", `"2"`, "-1"} {
		writeFile(t, current, strings.Replace(testAppJSON, `"schema": 2`, `"schema": `+schema, 1))
		if _, err := Load(dir); err == nil || Inspect(dir).ParseError == "" {
			t.Fatalf("accepted schema %s", schema)
		}
	}
	link := filepath.Join(t.TempDir(), "account.json")
	if err := os.Symlink(saved, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := Load(link); err == nil {
		t.Fatal("accepted symlink to a remembered copy")
	}
}
