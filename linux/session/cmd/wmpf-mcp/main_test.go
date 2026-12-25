package main

import (
	"os"
	"path/filepath"
	"testing"

	"wmpf-lab/session/profile"
)

func TestResolveAppliesProfileDefaults(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(profile.Env, dir)
	store := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", store)
	got, err := resolve(mcpOptions{host: "wmpfhost", autoLogin: true})
	if err != nil {
		t.Fatal(err)
	}
	credsPath := filepath.Join(dir, "auth", "login.txt.creds.json")
	if got.root != filepath.Join(dir, "root") || got.work != filepath.Join(dir, "work") || got.store != store {
		t.Fatalf("defaults: %+v", got)
	}
	if err := os.MkdirAll(filepath.Dir(credsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credsPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err = resolve(mcpOptions{autoLogin: true}); err != nil || got.store != store {
		t.Fatalf("saved login: %+v %v", got, err)
	}
	if got, _ = resolve(mcpOptions{}); got.store != store {
		t.Fatalf("store without -auto-login: %+v", got)
	}
	root, work := t.TempDir(), t.TempDir()
	if got, err = resolve(mcpOptions{root: root, work: work, store: "explicit", autoLogin: true}); err != nil ||
		got.root != root || got.work != work || got.store != "explicit" {
		t.Fatalf("explicit: %+v %v", got, err)
	}
}

func TestNoLoginDisablesNativeHostSelection(t *testing.T) {
	t.Setenv(profile.Env, t.TempDir())
	t.Setenv("WMPF_NO_LOGIN", "1")
	store := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", store)
	for _, path := range []string{"", store} {
		got, err := resolve(mcpOptions{store: path})
		if err != nil || got.hostStore() != "" || got.store != store {
			t.Fatalf("host selected a saved account: %+v %v", got, err)
		}
	}
	for _, opts := range []mcpOptions{{autoLogin: true}, {accountID: "fixture"}, {hostArgs: []string{"--login-buffer=ignored"}}, {hostArgs: []string{"-auto-login"}}} {
		if _, err := resolve(opts); err == nil {
			t.Fatal("accepted conflicting host login options")
		}
	}
}
