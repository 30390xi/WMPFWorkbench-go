package bundle

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEnsureVersionedBundle(t *testing.T) {
	dir := t.TempDir()
	files := map[string][]byte{
		Host:   []byte("#!/bin/sh\necho host\n"),
		WXDump: []byte("sidecar"),
	}
	first, err := ensureVersionedBundle(dir, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != len(files) {
		t.Fatalf("paths = %v", first)
	}
	versionDir := filepath.Dir(first[Host])
	if filepath.Base(filepath.Dir(versionDir)) != "versions" {
		t.Fatalf("unexpected version layout: %s", first[Host])
	}
	for name, path := range first {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(raw) != string(files[name]) {
			t.Fatalf("%s contents = %q", name, raw)
		}
		info, err := os.Stat(path)
		if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0) {
			t.Fatalf("%s mode = %v err=%v", name, info.Mode(), err)
		}
	}
	// Second call is idempotent and keeps the same version directory.
	second, err := ensureVersionedBundle(dir, files)
	if err != nil {
		t.Fatal(err)
	}
	if second[Host] != first[Host] {
		t.Fatalf("version changed: %s -> %s", first[Host], second[Host])
	}
	// A changed helper gets a new version and the stale directory is removed.
	files[Host] = []byte("#!/bin/sh\necho host-v2\n")
	third, err := ensureVersionedBundle(dir, files)
	if err != nil {
		t.Fatal(err)
	}
	if third[Host] == first[Host] {
		t.Fatal("content change kept the same version directory")
	}
	if _, err := os.Stat(versionDir); !os.IsNotExist(err) {
		t.Fatalf("stale version dir still exists: %v", err)
	}
}

func TestEnsureEmptyBundle(t *testing.T) {
	dir := t.TempDir()
	paths, err := ensureVersionedBundle(dir, nil)
	if err != nil || len(paths) != 0 {
		t.Fatalf("empty bundle = %v %v", paths, err)
	}
}

func TestApplyRespectsExplicitOverrides(t *testing.T) {
	paths := map[string]string{
		Host:          "/bundle/wmpfhost",
		WXDump:        "/bundle/wx-dump",
		WXAPKGOffline: "/bundle/wxapkg-offline",
		DebugLib:      "/bundle/libwmpf_debug.so",
		JumpLib:       "/bundle/libwmpf_jump.so",
	}
	t.Setenv(EnvWXDump, "/custom/wx-dump")
	t.Setenv("WMPF_WX_SEARCH", "")
	for _, env := range []string{EnvHost, EnvWXAPKGOffline, EnvDebugLib, EnvJumpLib} {
		t.Setenv(env, "")
	}
	Apply(paths)
	if got := os.Getenv(EnvWXDump); got != "/custom/wx-dump" {
		t.Fatalf("%s overridden: %s", EnvWXDump, got)
	}
	for env, want := range map[string]string{
		EnvHost:          "/bundle/wmpfhost",
		EnvWXAPKGOffline: "/bundle/wxapkg-offline",
		EnvDebugLib:      "/bundle/libwmpf_debug.so",
		EnvJumpLib:       "/bundle/libwmpf_jump.so",
	} {
		if got := os.Getenv(env); got != want {
			t.Fatalf("%s = %q, want %q", env, got, want)
		}
	}
	if got := os.Getenv("WMPF_WX_SEARCH"); got != "" {
		t.Fatalf("Apply must not set WMPF_WX_SEARCH, got %q", got)
	}
}

func TestWXSearchIsNotEmbedded(t *testing.T) {
	entries, err := files.ReadDir("bin")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == "wx-search" || entry.Name() == "wx-search.exe" {
			t.Fatalf("bundle embeds %s", entry.Name())
		}
	}
}

func TestCleanupSkipsOutsideSymlinks(t *testing.T) {
	root := t.TempDir()
	versions := filepath.Join(root, "bin", "versions")
	old := filepath.Join(versions, "old")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	link := filepath.Join(versions, "linked")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	cleanupVersions(versions, "current")
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("stale version dir kept: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside dir removed: %v", err)
	}
}

func TestCleanupSkipsVersionsInUse(t *testing.T) {
	proc := t.TempDir()
	oldProc := procRoot
	procRoot = proc
	t.Cleanup(func() { procRoot = oldProc })

	root := t.TempDir()
	versions := filepath.Join(root, "bin", "versions")
	stale := filepath.Join(versions, "stale")
	active := filepath.Join(versions, "active")
	for _, dir := range []string{stale, active} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, Host), []byte("x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	pidDir := filepath.Join(proc, "123")
	if err := os.MkdirAll(pidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	environ := "WMPF_HOST_PATH=" + filepath.Join(active, Host) + "\x00"
	if err := os.WriteFile(filepath.Join(pidDir, "environ"), []byte(environ), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "cmdline"), []byte("wmpf-mcp\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanupVersions(versions, "current")
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("unused stale version kept: %v", err)
	}
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("in-use version removed: %v", err)
	}
}
