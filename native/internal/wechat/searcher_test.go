package wechat

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeAccountStore(t *testing.T, content string) (store, exe string) {
	t.Helper()
	store = t.TempDir()
	if err := os.WriteFile(filepath.Join(store, "account.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	exe = filepath.Join(t.TempDir(), "wx-search.exe")
	if err := os.WriteFile(exe, []byte("stub"), 0o700); err != nil {
		t.Fatal(err)
	}
	return store, exe
}

func TestSearcherRejectsHiddenProviderAccounts(t *testing.T) {
	store, exe := writeAccountStore(t, `{"schema":2,"account":{"identity":"gameassist:g1","provider":"gameassist","session":{"login_buffer":"bG9naW4=","credentials":{"provider":"gameassist"}}}}`)
	s := &Searcher{Exe: exe, Store: store}
	if s.Available() {
		t.Fatal("hidden gameassist account must not enable WeChat search")
	}
	if reason := s.UnavailableReason(); !strings.Contains(reason, "电脑管家") {
		t.Fatalf("reason = %q", reason)
	}
}

func TestSearcherAllowsPCManagerAndUpgradesRouting(t *testing.T) {
	legacy := `{"schema":2,"account":{"identity":"pcmgr:42","provider":"pcmgr","session":{"login_buffer":"bG9naW4=","credentials":{"provider":"pcmgr","extra":{"account_id":"42"}}}},"extra_top":"keep"}`
	store, exe := writeAccountStore(t, legacy)
	s := &Searcher{Exe: exe, Store: store}
	if !s.Available() {
		t.Fatalf("pcmgr account unavailable: %s", s.UnavailableReason())
	}
	ensurePCMgrSessionRouting(store)
	raw, err := os.ReadFile(filepath.Join(store, "account.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["extra_top"] != "keep" {
		t.Fatalf("unrelated top-level field lost: %v", doc)
	}
	sess := doc["account"].(map[string]any)["session"].(map[string]any)
	if sess["provider"] != "pcmgr" || sess["ilink_app_id"] != "ilinkapp_060000b7b93f6c" || sess["host"] != "shortcloud.weixin.com" || sess["client_ver"] != float64(671092786) {
		t.Fatalf("routing = %v", sess)
	}
}

func TestSearcherAllowsAppStoreAccount(t *testing.T) {
	store, exe := writeAccountStore(t, `{"schema":2,"account":{"identity":"appstore:o1","provider":"appstore","session":{"login_buffer":"bG9naW4=","credentials":{"provider":"appstore"}}}}`)
	s := &Searcher{Exe: exe, Store: store}
	if !s.Available() {
		t.Fatalf("appstore account unavailable: %s", s.UnavailableReason())
	}
	before, _ := os.ReadFile(filepath.Join(store, "account.json"))
	ensurePCMgrSessionRouting(store)
	after, _ := os.ReadFile(filepath.Join(store, "account.json"))
	if string(before) != string(after) {
		t.Fatal("non-PCMgr account must not be rewritten")
	}
}
