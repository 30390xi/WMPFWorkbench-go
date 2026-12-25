package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"wmpf-lab/session/launch"
)

func TestResolveLocalPackageMetadata(t *testing.T) {
	const id = "wx0123456789abcdef"
	root := t.TempDir()
	base := filepath.Join(root, "users", "private-user", "applet", "packages", id)
	writeFixtureFile(t, filepath.Join(base, "11", "__APP__.wxapkg"), []byte("V1MMWXmain"))
	writeFixtureFile(t, filepath.Join(base, "11", "_private_page.wxapkg"), makePlainWxapkgHeader(2))
	writeFixtureFile(t, filepath.Join(base, "12", "PLUGINCODE.wxapkg"), []byte("secret"))
	s := NewService(Deps{
		Roots:   []Root{{Label: "private-root", Path: root}},
		WorkDir: t.TempDir(),
		Session: SessionProviderFunc(func(context.Context) (*launch.Session, error) {
			t.Fatal("package.resolve requested online credentials")
			return nil, nil
		}),
	})
	tool := s.ResolveTool()
	got, err := callToolJSON(t, tool, `{"appid":"`+id+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	want := []any{
		map[string]any{"version": "11", "kind": "main", "bytes": float64(10), "encrypted": true},
		map[string]any{"version": "11", "kind": "subpackage", "bytes": float64(24), "encrypted": false},
		map[string]any{"version": "12", "kind": "plugin", "bytes": float64(6), "encrypted": nil},
	}
	if got["appid"] != id || got["status"] != "resolved" || got["indexed"] != false ||
		got["package_count"] != float64(3) || got["total_bytes"] != float64(40) ||
		!reflect.DeepEqual(got["versions"], []any{"11", "12"}) || !reflect.DeepEqual(got["packages"], want) {
		t.Fatalf("unexpected local metadata: %+v", got)
	}
	if _, err := os.Stat(s.Local.IndexPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only lookup created an index: %v", err)
	}
	if _, err := s.Local.Rebuild(t.Context()); err != nil {
		t.Fatal(err)
	}
	filtered, err := callToolJSON(t, tool, `{"appid":"`+id+`","version":"11"}`)
	if err != nil || filtered["indexed"] != true || filtered["package_count"] != float64(2) ||
		filtered["total_bytes"] != float64(34) || !reflect.DeepEqual(filtered["packages"], want[:2]) {
		t.Fatalf("version 11: %+v, %v", filtered, err)
	}
	raw, err := json.Marshal(filtered)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-user", "private-root", "private_page", "V1MMWX", ".wxapkg"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("private package details in result: %s", raw)
		}
	}
	missing, err := callToolJSON(t, tool, `{"appid":"`+id+`","version":"13"}`)
	if err != nil || missing["status"] != "version_not_found" || missing["indexed"] != true ||
		missing["package_count"] != float64(0) || missing["total_bytes"] != float64(0) ||
		!reflect.DeepEqual(missing["packages"], []any{}) || !reflect.DeepEqual(missing["versions"], []any{"11", "12"}) {
		t.Fatalf("missing version: %+v, %v", missing, err)
	}
}

func TestResolveMissingPackageAndSessionScope(t *testing.T) {
	const id = "wx0123456789abcdef"
	root := t.TempDir()
	writeFixtureFile(t, filepath.Join(root, "users", "private-user", "applet", "local", id, "cfg.json"), []byte(`{}`))
	s := NewService(Deps{
		Roots:   []Root{{Path: root}},
		WorkDir: t.TempDir(),
		ActiveAppID: func(_ context.Context, session string) string {
			if session == "" || session == "active" {
				return id
			}
			return ""
		},
	})
	if _, err := s.Local.Rebuild(t.Context()); err != nil {
		t.Fatal(err)
	}
	tool := s.ResolveTool()
	for _, args := range []string{`{}`, `{"session_id":"active"}`, `{"session_id":"active","appid":"` + id + `"}`} {
		got, err := callToolJSON(t, tool, args)
		if err != nil || got["appid"] != id || got["status"] != "no_package" || got["indexed"] != true ||
			got["total_bytes"] != float64(0) || got["package_count"] != float64(0) ||
			!reflect.DeepEqual(got["versions"], []any{}) || !reflect.DeepEqual(got["packages"], []any{}) {
			t.Fatalf("%s: %+v, %v", args, got, err)
		}
	}
	for _, args := range []string{
		`{"session_id":"other"}`,
		`{"session_id":"other","appid":"` + id + `"}`,
		`{"session_id":"active","appid":"wxfedcba9876543210"}`,
		`{"appid":"wxfedcba9876543210"}`,
		`{"version":"../11"}`,
		`{"path":"/tmp"}`,
		`{"command":"open"}`,
	} {
		if got, err := callToolJSON(t, tool, args); err == nil {
			t.Errorf("unexpected resolution for %s: %+v", args, got)
		}
	}
	offline := NewService(Deps{WorkDir: s.WorkDir}).ResolveTool()
	for _, args := range []string{`{}`, `{"appid":"../bad"}`, `{"session_id":"active","appid":"` + id + `"}`} {
		if got, err := callToolJSON(t, offline, args); err == nil {
			t.Errorf("unexpected offline resolution for %s: %+v", args, got)
		}
	}
	got, err := callToolJSON(t, offline, `{"appid":"`+id+`"}`)
	if err != nil || got["indexed"] != false || got["status"] != "no_package" {
		t.Fatalf("foreign profile index: %+v, %v", got, err)
	}
}

func TestResolveHidesScanErrorPaths(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, filepath.Join(root, "users", "private-user", "applet", "packages"), []byte("invalid directory"))
	tool := NewService(Deps{Roots: []Root{{Path: root}}}).ResolveTool()
	_, err := callToolJSON(t, tool, `{"appid":"wx0123456789abcdef"}`)
	if err == nil || strings.Contains(err.Error(), "private-user") || strings.Contains(err.Error(), root) {
		t.Fatalf("expected a redacted scan error, got %v", err)
	}
}
