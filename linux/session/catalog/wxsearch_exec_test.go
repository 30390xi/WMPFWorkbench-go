package catalog

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeFakeWXSearch(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake executable requires a Unix shell")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "wx-search")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestLocateWXSearchOrder(t *testing.T) {
	dataDir := t.TempDir()
	binExe := filepath.Join(dataDir, "bin", "wx-search")
	writeExecutable(t, binExe)
	if got := LocateWXSearch(dataDir); got != binExe {
		t.Fatalf("bin lookup = %q, want %q", got, binExe)
	}

	versionDir := filepath.Join(dataDir, "bin", "versions", "20261219")
	versionExe := filepath.Join(versionDir, "wx-search")
	writeExecutable(t, versionExe)
	if got := LocateWXSearch(dataDir); got != binExe {
		// <data>/bin/wx-search wins over versioned bundles.
		t.Fatalf("bin should win over versions: %q", got)
	}
	if err := os.Remove(binExe); err != nil {
		t.Fatal(err)
	}
	if got := LocateWXSearch(dataDir); got != versionExe {
		t.Fatalf("versioned lookup = %q, want %q", got, versionExe)
	}

	envExe := filepath.Join(t.TempDir(), "custom-wx-search")
	writeExecutable(t, envExe)
	t.Setenv("WMPF_WX_SEARCH", envExe)
	if got := LocateWXSearch(dataDir); got != envExe {
		t.Fatalf("env override = %q, want %q", got, envExe)
	}
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestWXSearchSearcherUnavailableReasons(t *testing.T) {
	if (&WXSearchSearcher{Exe: filepath.Join(t.TempDir(), "missing"), Store: t.TempDir()}).Available() {
		t.Fatal("missing executable must be unavailable")
	}
	exe := writeFakeWXSearch(t, "exit 0\n")
	store := t.TempDir()
	s := NewWXSearchSearcher(exe, store)
	if s.Available() || !strings.Contains(s.UnavailableReason(), "account.json") {
		t.Fatalf("missing account.json reason = %q", s.UnavailableReason())
	}
	if err := os.WriteFile(filepath.Join(store, "account.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !s.Available() || s.UnavailableReason() != "" {
		t.Fatalf("available with exe+account.json: %q", s.UnavailableReason())
	}
}

func TestWXSearchDoesNotMigrateOrSaveAccounts(t *testing.T) {
	exe := writeFakeWXSearch(t, `case "$*" in *--save*) exit 2 ;; esac
printf '%s\n' '{"ok":true,"count":0,"items":[]}'
`)
	store := t.TempDir()
	path := filepath.Join(store, "account.json")
	for _, channel := range []string{"pcmgr", "appstore"} {
		record := `{"schema":2,"account":{"provider":"` + channel + `","session":{},"keep":true}}`
		if err := os.WriteFile(path, []byte(record), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewWXSearchSearcher(exe, store).SearchApplets(t.Context(), "fixture"); err != nil {
			t.Fatal(err)
		}
		if after, err := os.ReadFile(path); err != nil || string(after) != record {
			t.Fatal("search altered the selected account")
		}
	}
}

func TestWXSearchSearcherRunsSidecar(t *testing.T) {
	store := t.TempDir()
	if err := os.WriteFile(filepath.Join(store, "account.json"), []byte(`{"schema":2,"account":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "args.log")
	exe := writeFakeWXSearch(t, `
mode="${FAKE_MODE:-ok}"
if [ "$mode" = "error" ]; then
  printf '%s\n' '{"ok":false,"source":"wechat","stage":"refresh","code":-3003,"error":"会话已过期"}'
  exit 1
fi
if [ "$mode" = "sleep" ]; then
  sleep 5
  exit 0
fi
printf '%s\n' "$*" > "$FAKE_LOG"
printf 'WXAPKG_REMOTE_HOME=%s\n' "$WXAPKG_REMOTE_HOME" >> "$FAKE_LOG"
printf '%s\n' '{"ok":true,"source":"wechat","keyword":"记账","count":2,"items":[{"appid":"wx0123456789abcdef","name":"记账助手","username":"gh_x@app","desc":"d","icon":"i","refer":"r"},{"appid":"wx1111111111111111","name":"记账","username":null}],"session":"reused","cache_seconds":300}'
`)
	t.Setenv("FAKE_LOG", logPath)
	s := NewWXSearchSearcher(exe, store)
	res, err := s.SearchAppletsScoped(context.Background(), "记账", 100, "wx141bfb9b73c970a9")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applets) != 2 || res.Applets[0].AppID != "wx0123456789abcdef" || res.Applets[0].Username != "gh_x@app" || res.Applets[1].AppID != "wx1111111111111111" || res.Applets[1].Name != "记账" {
		t.Fatalf("applets = %+v", res.Applets)
	}
	if res.Total != 2 || res.Session != "reused" || res.CacheSeconds != float64(300) {
		t.Fatalf("diagnostics = %+v", res)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
	if len(lines) != 2 {
		t.Fatalf("log = %q", logged)
	}
	gotArgs := lines[0]
	for _, want := range []string{"--store " + store, "--keyword 记账", "--limit 50", "--json", "--appid wx141bfb9b73c970a9"} {
		if !strings.Contains(gotArgs, want) {
			t.Fatalf("args %q missing %q", gotArgs, want)
		}
	}
	if strings.Contains(gotArgs, "--save") {
		t.Fatalf("search must not pass --save by default: %q", gotArgs)
	}
	if lines[1] != "WXAPKG_REMOTE_HOME="+store {
		t.Fatalf("env = %q", lines[1])
	}

	// Limit reset/clamp and keyword validation.
	if _, err := s.SearchAppletsScoped(context.Background(), "-bad", 5, ""); err == nil {
		t.Fatal("keyword starting with '-' must be rejected")
	}
	if _, err := s.SearchAppletsScoped(context.Background(), "记账", 0, ""); err != nil {
		t.Fatal(err)
	}
	logged, _ = os.ReadFile(logPath)
	if !strings.Contains(string(logged), "--limit 30") {
		t.Fatalf("limit 0 should use default 30, args=%q", logged)
	}

	// Sidecar error payload returns partial diagnostics and the error message.
	t.Setenv("FAKE_MODE", "error")
	partial, err := s.SearchApplets(context.Background(), "记账")
	if err == nil || !strings.Contains(err.Error(), "会话已过期") {
		t.Fatalf("error = %v", err)
	}
	if partial == nil || partial.Stage != "refresh" || partial.Code != float64(-3003) {
		t.Fatalf("partial = %+v", partial)
	}

	// Timeout is bounded by Timeout.
	t.Setenv("FAKE_MODE", "sleep")
	s.Timeout = 100 * time.Millisecond
	if _, err := s.SearchApplets(context.Background(), "记账"); err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("timeout error = %v", err)
	}
}
