package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"wmpf-lab/session/profile"
)

func TestResolveAppliesProfileDefaults(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(profile.Env, dir)
	t.Setenv("WXAPKG_REMOTE_HOME", filepath.Join(dir, "wx-dump"))

	// Nothing given: root/ and work/ come from the profile; -auto-login
	// without a saved login keeps reusing the root.
	got, err := resolve(sessionOptions{host: "wmpfhost", autoLogin: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.root != filepath.Join(dir, "root") || got.work != filepath.Join(dir, "work") || got.store != "" {
		t.Fatalf("defaults: %+v", got)
	}
	for _, path := range []string{got.root, got.work, dir} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", path, info, err)
		}
	}

	// A leftover credentials file must be ignored.
	credsPath := filepath.Join(dir, "auth", "login.txt.creds.json")
	if err := os.MkdirAll(filepath.Dir(credsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credsPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = resolve(sessionOptions{autoLogin: true})
	if err != nil || got.store != "" {
		t.Fatalf("saved login: %+v %v", got, err)
	}
	// Without -auto-login the saved login is not picked up.
	if got, _ = resolve(sessionOptions{}); got.store != "" {
		t.Fatalf("creds without -auto-login: %+v", got)
	}

	// Given values win.
	got, err = resolve(sessionOptions{root: "/srv/root", work: "/srv/work", store: "explicit", autoLogin: true})
	if err != nil || got.root != "/srv/root" || got.work != "/srv/work" || got.store != "explicit" {
		t.Fatalf("explicit: %+v %v", got, err)
	}
	if _, err := os.Stat("/srv/root"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the test must not create /srv/root")
	}
}

func TestResolvePrefersAccountJSONOverLegacyCreds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(profile.Env, dir)
	t.Setenv("WXAPKG_REMOTE_HOME", filepath.Join(dir, "wx-dump"))
	store := filepath.Join(dir, "wx-dump")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "account.json"), []byte(`{"schema":2,"account":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	credsPath := filepath.Join(dir, "auth", "login.txt.creds.json")
	if err := os.MkdirAll(filepath.Dir(credsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credsPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := resolve(sessionOptions{autoLogin: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.store != store {
		t.Fatalf("auto-login should prefer account.json: %+v", got)
	}

}

func TestScopedPathIsolatesNonAppstoreProfiles(t *testing.T) {
	scope := "pcmgr-0123456789abcdef"
	if got := scopedPath("/home/u/.wmpf-lab/root", scope); got != "/home/u/.wmpf-lab/root-"+scope {
		t.Fatalf("root = %q", got)
	}
	if got := scopedPath("/home/u/.wmpf-lab/work", scope); got != "/home/u/.wmpf-lab/work-"+scope {
		t.Fatalf("work = %q", got)
	}
	if got := scopedPath("/home/u/.wmpf-lab/root", ""); got != "/home/u/.wmpf-lab/root" {
		t.Fatalf("empty scope changed path: %q", got)
	}
}

func TestRunStillNeedsAHost(t *testing.T) {
	t.Setenv(profile.Env, t.TempDir())
	err := run(sessionOptions{}, "", "", 0, false)
	if err == nil || err.Error() != "-host is required" {
		t.Fatalf("run without -host: %v", err)
	}
}

func TestLaunchWithoutBridge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(profile.Env, dir)
	t.Setenv("WXAPKG_REMOTE_HOME", filepath.Join(dir, "wx-dump"))
	cfg := filepath.Join(dir, "launch.bin")
	if err := os.WriteFile(cfg, []byte{1}, 0600); err != nil {
		t.Fatal(err)
	}
	opts := sessionOptions{host: "python3", hostArgs: []string{"../../testdata/fakehost.py"}, runtime: dir}
	if err := run(opts, "wx1234567890abcdef", cfg, 3*time.Second, false); err != nil {
		t.Fatal(err)
	}
}

func TestNoLoginDisablesNativeHostSelection(t *testing.T) {
	t.Setenv(profile.Env, t.TempDir())
	t.Setenv("WMPF_NO_LOGIN", "1")
	store := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", store)
	for _, path := range []string{"", store} {
		got, err := resolve(sessionOptions{store: path})
		if err != nil || got.store != "" {
			t.Fatalf("host selected a saved account: %+v %v", got, err)
		}
	}
	for _, opts := range []sessionOptions{{autoLogin: true}, {accountID: "fixture"}, {hostArgs: []string{"--login-buffer=ignored"}}, {hostArgs: []string{"-auto-login"}}} {
		if _, err := resolve(opts); err == nil {
			t.Fatal("accepted conflicting host login options")
		}
	}
}
