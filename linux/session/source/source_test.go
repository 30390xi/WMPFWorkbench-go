package source

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha1"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wmpf-lab/session/toolkit"
)

// plainPackage builds a plain wxapkg container (0xBE ... 0xED) holding files.
func plainPackage(files map[string]string) []byte {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	// deterministic order
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	indexLen := 4
	for _, name := range names {
		indexLen += 12 + len(name)
	}
	offset := uint32(14 + indexLen)
	index := make([]byte, 0, indexLen)
	index = binary.BigEndian.AppendUint32(index, uint32(len(names)))
	var body []byte
	for _, name := range names {
		content := files[name]
		index = binary.BigEndian.AppendUint32(index, uint32(len(name)))
		index = append(index, name...)
		index = binary.BigEndian.AppendUint32(index, offset+uint32(len(body)))
		index = binary.BigEndian.AppendUint32(index, uint32(len(content)))
		body = append(body, content...)
	}
	out := []byte{0xBE}
	out = binary.BigEndian.AppendUint32(out, 0)
	out = binary.BigEndian.AppendUint32(out, uint32(indexLen))
	out = binary.BigEndian.AppendUint32(out, uint32(len(body)))
	out = append(out, 0xED)
	out = append(out, index...)
	out = append(out, body...)
	return out
}

const testViewBundle = `var __vd_version_info__ = { delayedGwx: true };
var $gwx_XC_0 = function (path) {
  return function () {
    return { tag: "wx-view", attr: { bindtap: "onTap", class: ["a", "b"] },
             children: ["hello", { tag: "wx-text", attr: { selectable: true }, children: ["world"] }] };
  };
};
if (__vd_version_info__.delayedGwx) __wxAppCode__["pages/index/index.wxml"] = [$gwx_XC_0, "./pages/index/index.wxml"];
`

func writeTestPackages(t *testing.T, root, appid, version string) {
	t.Helper()
	uid := strings.Repeat("a", 32)
	dir := filepath.Join(root, "users", uid, "applet", "packages", appid, version)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mainFiles := map[string]string{
		"/app-config.json": `{"pages":["pages/index/index"],"entryPagePath":"pages/index/index","window":{"navigationBarTitleText":"Demo"},"page":{"pages/index/index":{"window":{"navigationBarTitleText":"首页"}}}}`,
		"/pages/index/index.js": `wx.request({url:"https://api.example.com/v1/items"});
wx.cloud.callFunction({name:"login"});
setCssToHead(["body{color:red;}"], undefined, {path: "pages/index/index.wxss"});`,
		"/page-frame.js": testViewBundle,
		"/shared.txt":    "main",
	}
	subFiles := map[string]string{
		"/pages/sub/index.js": `console.log("subpackage")`,
		"/shared.txt":         "sub",
	}
	for name, content := range map[string][]byte{
		"__APP__.wxapkg":    plainPackage(mainFiles),
		"_pages_sub.wxapkg": plainPackage(subFiles),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "wxapkg", "killwxapkg", "cmd", "offline", "main.go")); err != nil {
		t.Fatalf("repo root %s lacks wxapkg/killwxapkg: %v", repo, err)
	}
	return repo
}

func waitTask(t *testing.T, s *Service, id string) *taskStatus {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		status := s.Status(id)
		current, ok := status.(*taskStatus)
		if !ok {
			t.Fatalf("status(%s) = %#v", id, status)
		}
		if terminal(current.State) {
			return current
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s did not finish: %+v", id, current)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRegisterAddsOnlySourceTools(t *testing.T) {
	names := []string{}
	_, err := Register(toolkit.Func(func(tool toolkit.Tool) { names = append(names, tool.Name) }), Config{
		Roots:    nil,
		OutDir:   t.TempDir(),
		StateDir: t.TempDir(),
		RepoDir:  repoRoot(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != "decrypt_wxapkg,extract_api_surface" {
		t.Fatalf("registered tools = %v (package.resolve belongs to catalog)", names)
	}
}

func TestDecryptProjectEndToEndAndPageMap(t *testing.T) {
	root := t.TempDir()
	work := t.TempDir()
	const appid = "wx0123456789abcdef"
	writeTestPackages(t, root, appid, "648")
	s, err := New(Config{
		Roots:       []string{root},
		OutDir:      filepath.Join(work, "out"),
		StateDir:    filepath.Join(work, "source"),
		RepoDir:     repoRoot(t),
		ExportDir:   filepath.Join(work, "out", "wxapkg-export"),
		ActiveAppID: func(string) string { return appid },
		IndexLookup: func(appID string) any { return map[string]any{"appid": appID} },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx := context.Background()
	started := s.Start(Options{AppID: appid, Source: "runtime_profile", Restore: true, Timeout: 90})
	if started["ok"] != true {
		t.Fatalf("start failed: %+v", started)
	}
	id, _ := started["task_id"].(string)
	status := waitTask(t, s, id)
	if status.State != stateSucceeded || status.OK == nil || !*status.OK {
		t.Fatalf("task status = %+v (log tail: %v)", status, status.LogTail)
	}
	if len(status.Packages) != 2 || len(status.DecryptedPackages) != 2 || len(status.Sources) != 1 {
		t.Fatalf("package/source bookkeeping = packages:%d decrypted:%d sources:%d", len(status.Packages), len(status.DecryptedPackages), len(status.Sources))
	}
	entries := status.Sources[0]
	outDir, _ := entries["out_dir"].(string)
	if outDir == "" {
		t.Fatalf("source entry has no out_dir: %+v", entries)
	}
	if data, err := os.ReadFile(filepath.Join(outDir, "shared.txt")); err != nil || (string(data) != "main" && string(data) != "sub") {
		t.Fatalf("shared.txt was not restored: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "pages", "sub", "index.js")); err != nil {
		t.Fatalf("subpackage file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "pages", "index", "index.js")); err != nil {
		t.Fatalf("main page script missing: %v", err)
	}

	raw, _ := json.Marshal(map[string]any{"appid": appid, "include_page_map": true})
	surfaceAny, err := s.apiSurface(ctx, raw)
	if err != nil {
		t.Fatalf("extract_api_surface: %v", err)
	}
	surface := surfaceAny.(*Surface)
	if surface.ConfigFile != "app-config.json" || surface.PagesTotal != 1 || surface.WxAPIURLsTotal < 1 || surface.CloudFunctionsTotal < 1 {
		t.Fatalf("surface = %+v", surface)
	}
	if surface.PageMapDir != outDir {
		t.Fatalf("page_map_dir = %q, want %q", surface.PageMapDir, outDir)
	}
	if len(surface.RequestURLs) == 0 || surface.RequestURLs[0][0] != "https://api.example.com/v1/items" {
		t.Fatalf("request urls = %v", surface.RequestURLs)
	}
	// NewestUnpackedDir used by get_app_detail must discover the task output.
	if newest := s.NewestUnpackedDir(appid); newest != outDir {
		t.Fatalf("NewestUnpackedDir = %q, want %q", newest, outDir)
	}
}

func TestApiSurfaceFindsCustomOutDirTask(t *testing.T) {
	root := t.TempDir()
	work := t.TempDir()
	const appid = "wx0123456789abcdef"
	writeTestPackages(t, root, appid, "648")
	s, err := New(Config{
		Roots:       []string{root},
		OutDir:      filepath.Join(work, "out"),
		StateDir:    filepath.Join(work, "source"),
		RepoDir:     repoRoot(t),
		ActiveAppID: func(string) string { return appid },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	started := s.Start(Options{AppID: appid, Source: "runtime_profile", Restore: true, Timeout: 90, OutDir: filepath.Join(work, "custom-out")})
	if started["ok"] != true {
		t.Fatalf("start: %+v", started)
	}
	id, _ := started["task_id"].(string)
	status := waitTask(t, s, id)
	if status.State != stateSucceeded || len(status.ProjectDirs) == 0 {
		t.Fatalf("status: %+v", status)
	}
	raw, _ := json.Marshal(map[string]any{"appid": appid})
	surfaceAny, err := s.apiSurface(context.Background(), raw)
	if err != nil {
		t.Fatalf("extract_api_surface after custom out_dir: %v", err)
	}
	if got := surfaceAny.(*Surface).SourceDir; got != status.ProjectDirs[0] {
		t.Fatalf("SourceDir = %q, want %q", got, status.ProjectDirs[0])
	}
}

func TestDecryptRejectsProtectedOutDir(t *testing.T) {
	root := t.TempDir()
	work := t.TempDir()
	repo := repoRoot(t)
	const appid = "wx0123456789abcdef"
	writeTestPackages(t, root, appid, "648")
	s, err := New(Config{
		Roots:    []string{root},
		OutDir:   filepath.Join(work, "out"),
		StateDir: filepath.Join(work, "source"),
		RepoDir:  repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for name, out := range map[string]string{
		"state":    filepath.Join(work, "source"),
		"root":     filepath.Join(root, "users"),
		"repo":     repo,
		"diskroot": string(filepath.Separator),
		"parent":   filepath.Dir(repo),
	} {
		res := s.Start(Options{AppID: appid, Source: "runtime_profile", Restore: true, Timeout: 60, OutDir: out})
		if res["ok"] == true || res["grade"] != "blocked" {
			t.Fatalf("%s out_dir %q was accepted: %+v", name, out, res)
		}
	}
}

func encryptedPackage(plain []byte, appid string) ([]byte, error) {
	key, err := pbkdf2.Key(sha1.New, appid, []byte("saltiest"), 1000, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	first := make([]byte, 1024)
	copy(first, plain[:1023])
	encrypted := make([]byte, 1024)
	cipher.NewCBCEncrypter(block, []byte("the iv: 16 bytes")).CryptBlocks(encrypted, first)
	raw := append([]byte("V1MMWX"), encrypted...)
	for _, b := range plain[1023:] {
		raw = append(raw, b^appid[len(appid)-2])
	}
	return raw, nil
}

func TestDecryptEncryptedPackageWithGoWorker(t *testing.T) {
	root := t.TempDir()
	work := t.TempDir()
	const appid = "wx0123456789abcdef"
	plain := plainPackage(map[string]string{
		"/app-config.json":      `{"pages":["pages/index/index"],"entryPagePath":"pages/index/index"}`,
		"/pages/index/index.js": "var answer = 42;",
		"/payload.txt":          strings.Repeat("A", 2048),
	})
	ciphertext, err := encryptedPackage(plain, appid)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "users", strings.Repeat("b", 32), "applet", "packages", appid, "1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "__APP__.wxapkg"), ciphertext, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Roots: []string{root}, OutDir: filepath.Join(work, "out"), StateDir: filepath.Join(work, "state"), RepoDir: repoRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	started := s.Start(Options{AppID: appid, Source: "runtime_profile", Restore: false, Timeout: 90})
	if started["ok"] != true {
		t.Fatalf("start: %+v", started)
	}
	id, _ := started["task_id"].(string)
	status := waitTask(t, s, id)
	if status.State != stateSucceeded || status.OK == nil || !*status.OK {
		t.Fatalf("encrypted decrypt failed: %+v log=%v", status, status.LogTail)
	}
	outDir, _ := status.Sources[0]["out_dir"].(string)
	if _, err := os.Stat(filepath.Join(outDir, "pages", "index", "index.js")); err != nil {
		t.Fatalf("decrypted script missing in %s: %v", outDir, err)
	}
	decryptedHead, err := os.ReadFile(filepath.Join(outDir, "__APP__.wxapkg"))
	if err != nil || len(decryptedHead) < 14 || decryptedHead[0] != 0xbe || decryptedHead[13] != 0xed {
		t.Fatalf("decrypted package header invalid: %v %x", err, decryptedHead[:min(len(decryptedHead), 14)])
	}
}
