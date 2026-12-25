package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestProjectRoutes(t *testing.T) {
	dir := t.TempDir()
	tool := ProjectRoutes(dir, nil)
	manifest := filepath.Join(dir, "app.json")
	writeFixtureFile(t, manifest, []byte(`{"pages":["home","about"],"entryPagePath":"about","subpackages":[{"root":"shop/","independent":true,"pages":["orders/detail"]}],"tabBar":{"list":[{"pagePath":"home"}]}}`))
	result, err := tool.Call(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := result.(map[string]any)
	pages := got["pages"].([]projectPage)
	if got["entry"] != "about" || len(pages) != 3 || !pages[0].Tab || pages[1].Tab || !pages[2].Independent || pages[2].Path != "shop/orders/detail" {
		t.Fatalf("page classifications: %+v", got)
	}
	if _, err := tool.Call(t.Context(), json.RawMessage(`{"session_id":"other"}`)); err == nil {
		t.Fatal("local manifest mistaken for a runtime session")
	}
	for _, invalid := range []string{`{}`, `{"pages":["home","home"]}`, `{"pages":["home"],"entryPagePath":"other"}`, `{"pages":["home"],"subPackages":[{"root":"../other","pages":["detail"]}]}`} {
		if _, err := declaredPages([]byte(invalid)); err == nil {
			t.Errorf("invalid manifest accepted: %s", invalid)
		}
	}
	outside := filepath.Join(t.TempDir(), "app.json")
	writeFixtureFile(t, outside, []byte(`{"pages":["outside"]}`))
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Call(t.Context(), nil); err == nil {
		t.Fatal("read a linked manifest outside the project")
	}
}
