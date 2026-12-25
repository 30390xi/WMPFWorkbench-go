package catalog

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"wmpf-lab/session/launch"
)

func writeFixtureFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func makePlainWxapkgHeader(fileCount uint32) []byte {
	buf := make([]byte, 24)
	buf[0] = wxapkgPlainFirstMark
	buf[13] = wxapkgPlainLastMark
	binary.BigEndian.PutUint32(buf[14:18], fileCount)
	return buf
}

func TestResolveLaunchName(t *testing.T) {
	root := t.TempDir()
	local := NewLocal([]Root{{Label: "profile", Path: root}}, t.TempDir())
	dir := filepath.Join(root, "users", "0123456789abcdef0123456789abcdef", "applet", "local")
	const id = "wx0123456789abcdef"
	writeFixtureFile(t, filepath.Join(dir, id, "meta.json"), []byte(`{"app_name":"本地日历"}`))
	writeFixtureFile(t, filepath.Join(dir, "wx0000000000000001", "meta.json"), []byte(`{"appid":"wx0000000000000001","title":"本地日历"}`))
	writeFixtureFile(t, filepath.Join(dir, "wx0000000000000002", "meta.json"), []byte(`{"app_name":"本地日历助手"}`))
	ctx := t.Context()
	if _, err := local.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if err := local.RecordListing(ctx, launch.Listing{AppID: id, State: "unlisted"}); err != nil {
		t.Fatal(err)
	}
	if got, err := local.ResolveLaunchName(ctx, " 本地日历 "); err != nil || got != id {
		t.Fatalf("unlisted exact match: %q %v", got, err)
	}
	for _, name := range []string{"日历", " ", "未匹配", "unlisted"} {
		if got, err := local.ResolveLaunchName(ctx, name); err == nil || got != "" {
			t.Fatalf("unexpected launch target for %q: %s", name, got)
		}
	}
	writeFixtureFile(t, filepath.Join(dir, "wx0000000000000003", "meta.json"), []byte(`{"appid":"wx0000000000000003","appName":"本地日历"}`))
	if _, err := local.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := local.ResolveLaunchName(ctx, "本地日历"); err == nil || got != "" {
		t.Fatalf("ambiguous name selected %q", got)
	}
}

func TestNativeNameSurvivesRebuildAndRename(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	roots := []Root{{Label: "profile", Path: root}}
	local := NewLocal(roots, work)
	dir := filepath.Join(root, "users", "0123456789abcdef0123456789abcdef", "applet", "local")
	ctx := t.Context()
	const id = "wx0123456789abcdef"
	writeFixtureFile(t, filepath.Join(dir, id, "meta.json"), []byte(`{"appid":"wx0123456789abcdef","title":"订单详情"}`))
	for _, name := range []string{"本地日历", "新日历"} {
		if err := local.RecordLaunch(ctx, id, name, "unlisted"); err != nil {
			t.Fatal(err)
		}
		local = NewLocal(roots, work)
		idx, err := local.Rebuild(ctx)
		if err != nil || len(idx.Apps) != 1 || idx.Apps[0].ListingState != "unlisted" {
			t.Fatalf("rebuild: %+v %v", idx.Apps, err)
		}
		if got, err := local.ResolveLaunchName(ctx, name); err != nil || got != id {
			t.Fatalf("reopening %q: %s %v", name, got, err)
		}
	}
	for _, stale := range []string{"本地日历", "订单详情"} {
		if got, err := local.ResolveLaunchName(ctx, stale); err == nil || got != "" {
			t.Fatalf("stale title %q still launches %s", stale, got)
		}
	}
}

func TestLocalIndexRebuildMultiRootPackagesPublicLibAndStaleCleanup(t *testing.T) {
	tmp := t.TempDir()
	work := filepath.Join(tmp, "work")
	root1 := filepath.Join(tmp, "root1")
	root2 := filepath.Join(tmp, "root2")

	uid1 := "234563e9af5e5d803bb345cdf4519403"
	uid2 := "e84988bbaef03d65c31b86c69d433efa"
	appMain := "wx0123456789abcdef"
	appPlug := "wxabcdef0123456789"

	// Root 1: main + subpackage + plugin + local metadata + icon + codecache + publicLib.
	p1 := filepath.Join(root1, "users", uid1, "applet")
	writeFixtureFile(t, filepath.Join(p1, "packages", appMain, "417", "__APP__.wxapkg"), []byte("V1MMWXmainpkgdata"))
	writeFixtureFile(t, filepath.Join(p1, "packages", appMain, "417", "_pages_home_.wxapkg"), makePlainWxapkgHeader(12))
	writeFixtureFile(t, filepath.Join(p1, "packages", appMain, "417", "_ignored_.wxapkg.zstd"), []byte("zstd"))
	writeFixtureFile(t, filepath.Join(p1, "packages", appMain, "417", "readme.txt"), []byte("ignore"))
	if err := os.MkdirAll(filepath.Join(p1, "packages", appMain, "417", "dir.wxapkg"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(p1, "packages", appPlug, "10", "__PLUGINCODE__.wxapkg"), []byte("V1MMWXplugindata"))
	writeFixtureFile(t, filepath.Join(p1, "local", appMain, "state.json"), []byte(`{"appid":"wx0123456789abcdef","app_name":"记账小助手"}`))
	writeFixtureFile(t, filepath.Join(p1, "icon", appMain+"_deadbeef.png"), []byte("\x89PNG\r\n\x1a\n"))
	writeFixtureFile(t, filepath.Join(p1, "publicLib", "1688", "publicLib.wxapkg"), []byte("V1MMWXpubliclibdata"))
	b64Name := base64.StdEncoding.EncodeToString([]byte("WAServiceMainContext.js"))
	writeFixtureFile(t, filepath.Join(p1, "codecache", "26281", "93cfe622d6fbe4dfff9c8c793a7d6785-26281-"+b64Name+".cachedata"), []byte("var WA = 1;\n"))

	// Root 2: newer version of appMain.
	p2 := filepath.Join(root2, "users", uid2, "applet")
	writeFixtureFile(t, filepath.Join(p2, "packages", appMain, "418", "__APP__.wxapkg"), []byte("V1MMWXnewer"))

	loc := NewLocal([]Root{{Label: "one", Path: root1}, {Label: "two", Path: root2}}, work)
	idx, err := loc.Rebuild(context.Background())
	if err != nil {
		t.Fatalf("Rebuild failed: %v", err)
	}

	// Verify index.json persisted at <work>/catalog/index.json.
	indexPath := filepath.Join(work, "catalog", "index.json")
	if loc.IndexPath() != indexPath {
		t.Fatalf("IndexPath=%q want %q", loc.IndexPath(), indexPath)
	}
	if _, err := os.Stat(indexPath); err != nil {
		t.Fatalf("index.json missing: %v", err)
	}

	if idx.AppCount != 2 {
		t.Fatalf("AppCount=%d want 2", idx.AppCount)
	}
	if len(idx.PublicLibs) != 1 || idx.PublicLibs[0].Version != "1688" || !idx.PublicLibs[0].Encrypted {
		t.Fatalf("unexpected public_libs: %+v", idx.PublicLibs)
	}
	if len(idx.BaseLibs["one/234563e9af5e"]) != 1 || idx.BaseLibs["one/234563e9af5e"][0].RealName != "WAServiceMainContext.js" {
		t.Fatalf("unexpected base_libs: %+v", idx.BaseLibs)
	}

	mainApp, err := loc.Get(context.Background(), appMain)
	if err != nil || mainApp == nil {
		t.Fatalf("Get(appMain): %+v %v", mainApp, err)
	}
	if mainApp.Name == nil || *mainApp.Name != "记账小助手" {
		t.Fatalf("mined name wrong: %+v", mainApp.Name)
	}
	if mainApp.PackageCount != 3 || mainApp.MainCount != 2 || mainApp.SubpackageCount != 1 || mainApp.PluginCount != 0 {
		t.Fatalf("wrong package counts: %+v", mainApp)
	}
	if mainApp.PkgEncryptedAll == nil || *mainApp.PkgEncryptedAll {
		t.Fatalf("expected PkgEncryptedAll=false (plain subpackage present), got %v", mainApp.PkgEncryptedAll)
	}
	if len(mainApp.Versions) != 2 || mainApp.Versions[0] != "417" || mainApp.Versions[1] != "418" {
		t.Fatalf("unexpected versions: %v", mainApp.Versions)
	}
	if mainApp.FirstSeen == "" || mainApp.LastUsed == "" {
		t.Fatalf("missing timestamps: first=%q last=%q", mainApp.FirstSeen, mainApp.LastUsed)
	}

	// Verify plain wxapkg file_count parsed.
	var foundPlain bool
	for _, p := range mainApp.Packages {
		if p.File == "_pages_home_.wxapkg" {
			foundPlain = true
			if p.Format != "plain" || p.Encrypted || p.FileCount != 12 || p.Kind != "subpackage" {
				t.Fatalf("plain package misparsed: %+v", p)
			}
		}
	}
	if !foundPlain {
		t.Fatalf("plain subpackage not found in %+v", mainApp.Packages)
	}

	// Plugin app counts.
	plugApp, err := loc.Get(context.Background(), appPlug)
	if err != nil || plugApp == nil || plugApp.PluginCount != 1 || plugApp.PackageCount != 1 {
		t.Fatalf("unexpected plugin app: %+v %v", plugApp, err)
	}

	// Offline search by name, appid, subpackage filename, version.
	for _, kw := range []string{"记账", appMain, "_pages_home_", "418"} {
		hits, err := loc.Search(context.Background(), kw, 10)
		if err != nil || len(hits) != 1 || hits[0].AppID != appMain {
			t.Fatalf("Search(%q) = %+v, err=%v", kw, hits, err)
		}
	}

	// Path traversal rejected.
	if _, err := loc.ListPackages(context.Background(), "../../etc/passwd"); err == nil {
		t.Fatal("expected invalid appid error")
	}

	// Rebuild with empty roots removes stale apps (snapshot replacement).
	emptyLoc := NewLocal(nil, work)
	idx2, err := emptyLoc.Rebuild(context.Background())
	if err != nil || idx2.AppCount != 0 {
		t.Fatalf("expected stale apps dropped on rebuild, got %+v err=%v", idx2, err)
	}
}

func TestLocalIncrementalUpdateListingAndRemove(t *testing.T) {
	tmp := t.TempDir()
	work := filepath.Join(tmp, "work")
	root := filepath.Join(tmp, "root")
	uid := "0123456789abcdef0123456789abcdef"
	app1 := "wx1111111111111111"
	app2 := "wx2222222222222222"

	pkg1 := filepath.Join(root, "users", uid, "applet", "packages", app1, "1", "__APP__.wxapkg")
	writeFixtureFile(t, pkg1, []byte("V1MMWXfirst"))
	earlier := time.Date(2025, 1, 10, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(pkg1, earlier, earlier); err != nil {
		t.Fatal(err)
	}

	loc := NewLocal([]Root{{Label: "main", Path: root}}, work)
	if _, err := loc.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Record listing metadata for app1; verify it survives incremental UpdateApp and full Rebuild.
	if err := loc.RecordListing(context.Background(), launch.Listing{
		AppID:    app1,
		AppName:  "示例应用",
		GameType: 3,
		Status:   1,
		Listed:   true,
		State:    "listed",
	}); err != nil {
		t.Fatal(err)
	}

	// Add a second app and incrementally update only app2.
	pkg2 := filepath.Join(root, "users", uid, "applet", "packages", app2, "7", "__APP__.wxapkg")
	writeFixtureFile(t, pkg2, []byte("V1MMWXsecondapp"))
	updated, err := loc.UpdateApp(context.Background(), app2)
	if err != nil || updated == nil || updated.AppID != app2 || updated.PackageCount != 1 {
		t.Fatalf("UpdateApp(app2): %+v %v", updated, err)
	}

	// Add a newer package to app1 and verify first_seen stays earlier while last_used advances.
	pkg1v2 := filepath.Join(root, "users", uid, "applet", "packages", app1, "2", "_sub_.wxapkg")
	writeFixtureFile(t, pkg1v2, []byte("V1MMWXsubpackage"))
	later := time.Date(2026, 5, 1, 8, 30, 0, 0, time.UTC)
	if err := os.Chtimes(pkg1v2, later, later); err != nil {
		t.Fatal(err)
	}
	got1, err := loc.UpdateApp(context.Background(), app1)
	if err != nil || got1 == nil {
		t.Fatalf("UpdateApp(app1): %+v %v", got1, err)
	}
	if got1.FirstSeen != earlier.Format(time.RFC3339) {
		t.Fatalf("FirstSeen=%q want %q", got1.FirstSeen, earlier.Format(time.RFC3339))
	}
	if got1.LastUsed != later.Format(time.RFC3339) {
		t.Fatalf("LastUsed=%q want %q", got1.LastUsed, later.Format(time.RFC3339))
	}
	if got1.ListingState != "listed" || got1.Listed == nil || !*got1.Listed || got1.Name == nil || *got1.Name != "示例应用" {
		t.Fatalf("listing metadata lost on incremental update: %+v", got1)
	}

	// Offline search finds app1 by its recorded listing name & listing_state.
	hits, err := loc.Search(context.Background(), "示例应用", 10)
	if err != nil || len(hits) != 1 || hits[0].AppID != app1 {
		t.Fatalf("offline search by recorded name failed: %+v %v", hits, err)
	}

	// Full rebuild preserves listing_state for surviving apps.
	if _, err := loc.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	got1After, err := loc.Get(context.Background(), app1)
	if err != nil || got1After == nil || got1After.ListingState != "listed" || got1After.Name == nil || *got1After.Name != "示例应用" {
		t.Fatalf("listing metadata lost across rebuild: %+v %v", got1After, err)
	}

	// Remove app2 from index.
	removed, err := loc.Remove(context.Background(), app2)
	if err != nil || !removed {
		t.Fatalf("Remove(app2): removed=%v err=%v", removed, err)
	}
	if a2, err := loc.Get(context.Background(), app2); err != nil || a2 != nil {
		t.Fatalf("app2 still present after Remove: %+v %v", a2, err)
	}

	// Verify persisted JSON round-trips cleanly.
	raw, err := os.ReadFile(loc.IndexPath())
	if err != nil {
		t.Fatal(err)
	}
	var disk Index
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	if disk.AppCount != 1 || disk.Apps[0].AppID != app1 {
		t.Fatalf("unexpected persisted index: %+v", disk)
	}
}

func TestSharedWorkDirectoryDoesNotReuseOtherRootMetadata(t *testing.T) {
	work := t.TempDir()
	const id = "wx0123456789abcdef"
	const uid = "0123456789abcdef0123456789abcdef"
	for _, action := range []string{"load", "rebuild"} {
		t.Run(action, func(t *testing.T) {
			first, second := t.TempDir(), t.TempDir()
			for _, root := range []string{first, second} {
				writeFixtureFile(t, filepath.Join(root, "users", uid, "applet", "local", id, "meta.json"), []byte(`{}`))
			}
			old := NewLocal([]Root{{Label: "profile", Path: first}}, work)
			if err := old.RecordListing(t.Context(), launch.Listing{AppID: id, AppName: "原有名称", State: "listed", Listed: true}); err != nil {
				t.Fatal(err)
			}
			if hits, err := old.Search(t.Context(), "原有名称", 1); err != nil || len(hits) != 1 {
				t.Fatalf("first profile: %v, %v", hits, err)
			}
			current := NewLocal([]Root{{Label: "profile", Path: second}}, work)
			if action == "rebuild" {
				if _, err := current.Rebuild(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			app, err := current.Get(t.Context(), id)
			if err != nil || app == nil || app.Listed != nil || app.Name != nil {
				t.Fatalf("second profile inherited metadata: %+v, %v", app, err)
			}
		})
	}
}
