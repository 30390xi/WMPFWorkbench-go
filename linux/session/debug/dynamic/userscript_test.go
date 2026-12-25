// Tests of the userscript store, ported from WMPFWorkbench-go
// native/internal/dynamic/userscript_test.go (Apache-2.0) and run against the
// cdptest endpoint for the reload, so the commands the page receives are
// checked, not only the call sequence.
package dynamic

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"wmpf-lab/session/debug/cdptest"
)

func scriptOf(t *testing.T, result any) UserScript {
	t.Helper()
	row, ok := result.(map[string]any)["script"].(UserScript)
	if !ok {
		t.Fatalf("no script in %#v", result)
	}
	return row
}

func addScript(t *testing.T, m *Manager, args map[string]any) UserScript {
	t.Helper()
	added, err := m.UserscriptAdd(args)
	if err != nil {
		t.Fatal(err)
	}
	return scriptOf(t, added)
}

func listScripts(t *testing.T, m *Manager) []UserScript {
	t.Helper()
	listed, err := m.UserscriptList()
	if err != nil {
		t.Fatal(err)
	}
	return scriptsIn(t, listed)
}

// getScript is the payload of UserscriptGet.
func getScript(t *testing.T, m *Manager, id string) map[string]any {
	t.Helper()
	got, err := m.UserscriptGet(id)
	if err != nil {
		t.Fatal(err)
	}
	return got.(map[string]any)
}

func scriptsIn(t *testing.T, result any) []UserScript {
	t.Helper()
	scripts, ok := result.(map[string]any)["scripts"].([]UserScript)
	if !ok {
		t.Fatalf("no scripts in %#v", result)
	}
	return scripts
}

func TestUserscriptLifecycle(t *testing.T) {
	// Storage only: the CRUD tools never need a connection.
	m := New(t.TempDir(), func() CDP { return nil })
	added, err := m.UserscriptAdd(map[string]any{"name": "probe", "source": "window.__probe=1;", "match": []any{"wxTEST"}})
	if err != nil {
		t.Fatal(err)
	}
	row := scriptOf(t, added)
	if !row.Enabled || !reflect.DeepEqual(row.Match, []string{"wxTEST"}) || row.Name != "probe" || row.RunAt != "document_start" ||
		row.InjectInto != "page" || row.SourceFile != row.ID+".js" || !strings.HasPrefix(row.ID, "us-") || row.CreatedAt == 0 {
		t.Fatalf("script=%+v", row)
	}
	listed, err := m.UserscriptList()
	if err != nil {
		t.Fatal(err)
	}
	if scripts := scriptsIn(t, listed); !reflect.DeepEqual(scripts, []UserScript{row}) {
		t.Fatalf("listed=%+v", scripts)
	}
	got, err := m.UserscriptGet(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if payload := got.(map[string]any); payload["source"] != "window.__probe=1;" || !reflect.DeepEqual(payload["script"], row) {
		t.Fatalf("get=%#v", payload)
	}

	updated, err := m.UserscriptUpdate(map[string]any{"id": row.ID, "source": "window.__probe=2;", "name": " renamed ",
		"match": []any{"wxA", "wxB"}, "runAt": "document_end", "injectInto": "applet"})
	if err != nil {
		t.Fatal(err)
	}
	edited := scriptOf(t, updated)
	if edited.ID != row.ID || edited.Name != "renamed" || !reflect.DeepEqual(edited.Match, []string{"wxA", "wxB"}) || edited.RunAt != "document_end" ||
		edited.InjectInto != "page" || !edited.Enabled || edited.SourceFile != row.SourceFile || edited.CreatedAt != row.CreatedAt {
		t.Fatalf("an edit must change source, name, match and runAt only: %+v", edited)
	}
	payload, err := m.UserscriptGet(row.ID)
	if err != nil || payload.(map[string]any)["source"] != "window.__probe=2;" {
		t.Fatalf("update did not rewrite the source: %#v err=%v", payload, err)
	}

	disabled, err := m.UserscriptSetEnabled(row.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if scriptOf(t, disabled).Enabled {
		t.Fatalf("script still enabled: %+v", disabled)
	}
	if listScripts(t, m)[0].Enabled {
		t.Fatal("list must show the disabled state")
	}
	if enabled, err := m.UserscriptSetEnabled(row.ID, true); err != nil || !scriptOf(t, enabled).Enabled {
		t.Fatalf("enabling again: err=%v", err)
	}

	removed, err := m.UserscriptRemove(row.ID)
	if err != nil || !reflect.DeepEqual(removed, map[string]any{"ok": true, "id": row.ID}) {
		t.Fatalf("remove=%#v err=%v", removed, err)
	}
	for name, call := range map[string]func(string) (any, error){
		"get":     m.UserscriptGet,
		"disable": func(id string) (any, error) { return m.UserscriptSetEnabled(id, false) },
		"remove":  m.UserscriptRemove,
	} {
		if _, err := call(row.ID); err == nil || err.Error() != "脚本不存在" {
			t.Fatalf("%s of a removed script: err=%v", name, err)
		}
	}
	if _, err := m.UserscriptUpdate(map[string]any{"id": row.ID, "source": "x"}); err == nil || err.Error() != "脚本不存在" {
		t.Fatalf("updating a removed script: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(m.root, row.SourceFile)); !os.IsNotExist(err) {
		t.Fatalf("the source file must go with the script: %v", err)
	}
}

func TestUserscriptAddDefaultsAndValidation(t *testing.T) {
	m := New(t.TempDir(), nil)
	if _, err := m.UserscriptAdd(map[string]any{"source": "x"}); err == nil || err.Error() != "name 不能为空" {
		t.Fatalf("name is required: %v", err)
	}
	for _, args := range []map[string]any{{"name": "n"}, {"name": "n", "source": "  "}} {
		if _, err := m.UserscriptAdd(args); err == nil || err.Error() != "source 不能为空" {
			t.Fatalf("%v: source is required: %v", args, err)
		}
	}
	for _, tc := range []struct {
		args map[string]any
		want []string
	}{
		{map[string]any{"name": "n", "source": "x"}, []string{"*"}},
		{map[string]any{"name": "n", "source": "x", "match": []any{}}, []string{"*"}},
		{map[string]any{"name": "n", "source": "x", "match": []any{"", 1}}, []string{"*"}},
		{map[string]any{"name": "n", "source": "x", "match": []any{" wxA "}}, []string{" wxA "}},
	} {
		row := addScript(t, m, tc.args)
		if !reflect.DeepEqual(row.Match, tc.want) || row.Name != "n" || row.RunAt != "document_start" || row.InjectInto != "page" {
			t.Fatalf("%v: script=%+v want match %v", tc.args, row, tc.want)
		}
	}
	custom := addScript(t, m, map[string]any{"name": "late", "source": "x", "runAt": "document_idle", "injectInto": "applet"})
	if custom.RunAt != "document_idle" || custom.InjectInto != "applet" {
		t.Fatalf("runAt and injectInto are stored as given: %+v", custom)
	}
	if _, err := m.UserscriptUpdate(map[string]any{"id": "us-missing", "source": "x"}); err == nil || err.Error() != "脚本不存在" {
		t.Fatalf("updating an unknown id must fail: %v", err)
	}
	if _, err := m.UserscriptUpdate(map[string]any{"id": custom.ID}); err == nil || err.Error() != "source 不能为空" {
		t.Fatalf("an edit needs the source: %v", err)
	}
}

func TestMatchScript(t *testing.T) {
	s := UserScript{Match: []string{"*", "wxTEST"}}
	if !matchScript(s, "wxOTHER") || !matchScript(s, "wxTEST") {
		t.Fatal("wildcard or exact match failed")
	}
	s.Match = []string{"wxTEST"}
	if matchScript(s, "wxOTHER") {
		t.Fatal("unexpected match")
	}
}

// The store is the directory: a Manager created later, after a relaunch, sees
// the same scripts, and everything under root stays private.
func TestUserscriptsPersistAcrossManagers(t *testing.T) {
	root := filepath.Join(t.TempDir(), "dynamic")
	first := New(root, nil)
	a := addScript(t, first, map[string]any{"name": "a", "source": "window.__a=1;", "match": []any{"wxA"}})
	b := addScript(t, first, map[string]any{"name": "b", "source": "window.__b=1;", "match": []any{"wxB"}, "runAt": "document_idle"})

	second := New(root, func() CDP { return nil })
	scripts := listScripts(t, second)
	if len(scripts) != 2 {
		t.Fatalf("a new Manager must see both scripts: %+v", scripts)
	}
	for _, want := range []UserScript{a, b} {
		if !slices.ContainsFunc(scripts, func(got UserScript) bool { return reflect.DeepEqual(got, want) }) {
			t.Fatalf("script %+v not in %+v", want, scripts)
		}
		payload := getScript(t, second, want.ID)
		if payload["source"] != "window.__"+want.Name+"=1;" || !reflect.DeepEqual(payload["script"], want) {
			t.Fatalf("get of %s: %#v", want.ID, payload)
		}
	}
	assertPrivateDir(t, root, a.SourceFile, b.SourceFile, "userscripts.json")

	removed, err := second.UserscriptRemove(a.ID)
	if err != nil || !reflect.DeepEqual(removed, map[string]any{"id": a.ID, "ok": true}) {
		t.Fatalf("remove=%#v err=%v", removed, err)
	}
	third := New(root, nil)
	if scripts := listScripts(t, third); !reflect.DeepEqual(scripts, []UserScript{b}) {
		t.Fatalf("after the removal a new Manager sees %+v, want only %s", scripts, b.ID)
	}
	assertPrivateDir(t, root, b.SourceFile, "userscripts.json")
}

// assertPrivateDir checks that root holds exactly the named files, the
// directory is 0700 and the files 0600 (permissions are not enforced on
// Windows).
func assertPrivateDir(t *testing.T, root string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && (!info.Mode().IsRegular() || info.Mode().Perm() != 0600) {
			t.Fatalf("%s is %v: files under root are regular and private", entry.Name(), info.Mode())
		}
	}
	sort.Strings(got)
	sort.Strings(names)
	if !reflect.DeepEqual(got, names) {
		t.Fatalf("root holds %v, want exactly %v (no temporary file left behind)", got, names)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(root); err != nil || info.Mode().Perm() != 0700 {
			t.Fatalf("root mode=%v err=%v", info, err)
		}
	}
}

func TestUserscriptReloadForSendsMatchingEnabledScripts(t *testing.T) {
	page := newFakePage(t, "evaluated")
	conn := page.dial(t)
	m := New(t.TempDir(), func() CDP { return conn })
	ctx := context.Background()
	addScript(t, m, map[string]any{"name": "match", "source": "window.__match=1;", "match": []any{"wxTEST"}})
	addScript(t, m, map[string]any{"name": "other", "source": "window.__other=1;", "match": []any{"wxOTHER"}})
	off := addScript(t, m, map[string]any{"name": "off", "source": "window.__off=1;", "match": []any{"wxTEST"}})
	if _, err := m.UserscriptSetEnabled(off.ID, false); err != nil {
		t.Fatal(err)
	}
	matchSource := "(function(){\nwindow.__match=1;\n})();\n//# sourceURL=match.js"
	otherSource := "(function(){\nwindow.__other=1;\n})();\n//# sourceURL=other.js"

	res, err := m.UserscriptReloadFor(ctx, "wxTEST")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"applied": 1, "identifiers": []string{"script-1"}}; !reflect.DeepEqual(res, want) {
		t.Fatalf("reload for wxTEST=%#v want %#v", res, want)
	}
	// Only the matching enabled script goes out, registered for new documents
	// and evaluated in the current one, in its own scope under its name.
	if sent := page.sent(t); len(sent) != 2 || sent[0].method != "Page.addScriptToEvaluateOnNewDocument" || sent[0].text != matchSource ||
		sent[1].method != "Runtime.evaluate" || sent[1].text != matchSource {
		t.Fatalf("commands=%+v", sent)
	}

	res, err = m.UserscriptReloadFor(ctx, "wxOTHER")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"applied": 1, "identifiers": []string{"script-2"}}; !reflect.DeepEqual(res, want) {
		t.Fatalf("reload for wxOTHER=%#v want %#v", res, want)
	}
	// Without an appid every enabled script is applied, whatever it matches.
	// Scripts added within one millisecond have no defined order between them.
	res, err = m.UserscriptReload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"applied": 2, "identifiers": []string{"script-3", "script-4"}}; !reflect.DeepEqual(res, want) {
		t.Fatalf("reload=%#v want %#v", res, want)
	}
	var registered, evaluated []string
	for _, command := range page.sent(t)[4:] {
		switch command.method {
		case "Page.addScriptToEvaluateOnNewDocument":
			registered = append(registered, command.text)
		case "Runtime.evaluate":
			evaluated = append(evaluated, command.text)
		default:
			t.Fatalf("unexpected command %s", command.method)
		}
	}
	want := []string{matchSource, otherSource}
	sort.Strings(registered)
	sort.Strings(evaluated)
	if !reflect.DeepEqual(registered, want) || !reflect.DeepEqual(evaluated, want) {
		t.Fatalf("the disabled script must never be sent, each applied one registered then evaluated:\nregistered=%v\nevaluated=%v", registered, evaluated)
	}
}

// A script whose source is gone, that the page refuses to register or that
// fails to evaluate is left out of applied; only the registered ones count.
func TestUserscriptReloadCountsWhatThePageTook(t *testing.T) {
	server := cdptest.New(t)
	identifiers := 0
	server.SetHandler(func(_ context.Context, method string, params json.RawMessage) (any, error) {
		var in struct {
			Source     string `json:"source"`
			Expression string `json:"expression"`
		}
		_ = json.Unmarshal(params, &in)
		switch {
		case method == "Page.addScriptToEvaluateOnNewDocument" && strings.Contains(in.Source, "refused"):
			return nil, errors.New("Page.addScriptToEvaluateOnNewDocument: refused")
		case method == "Runtime.evaluate" && strings.Contains(in.Expression, "throws"):
			return nil, errors.New("Runtime.evaluate: Uncaught")
		case method == "Page.addScriptToEvaluateOnNewDocument":
			identifiers++
			return map[string]any{"identifier": "script-" + strconv.Itoa(identifiers)}, nil
		}
		return map[string]any{"result": map[string]any{"value": "ok"}}, nil
	})
	m := New(t.TempDir(), func() CDP { return server.Dial(context.Background(), t) })
	for _, name := range []string{"ok", "refused", "throws", "gone"} {
		addScript(t, m, map[string]any{"name": name, "source": "window.__" + name + "=1;"})
	}
	if err := os.Remove(filepath.Join(m.root, scriptByName(t, m, "gone").SourceFile)); err != nil {
		t.Fatal(err)
	}

	res, err := m.UserscriptReload(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"applied": 1, "identifiers": []string{"script-1", "script-2"}}; !reflect.DeepEqual(res, want) {
		t.Fatalf("reload=%#v want %#v (ok applied, throws registered only, refused and gone skipped)", res, want)
	}
	var registered, evaluated []string
	for _, cmd := range server.Commands() {
		if cmd.SessionID != "" {
			t.Fatalf("%s went to flattened session %q", cmd.Method, cmd.SessionID)
		}
		var in struct {
			Source     string `json:"source"`
			Expression string `json:"expression"`
		}
		_ = json.Unmarshal(cmd.Params, &in)
		switch cmd.Method {
		case "Page.addScriptToEvaluateOnNewDocument":
			registered = append(registered, in.Source)
		case "Runtime.evaluate":
			evaluated = append(evaluated, in.Expression)
		}
	}
	wantRegistered := []string{
		"(function(){\nwindow.__ok=1;\n})();\n//# sourceURL=ok.js",
		"(function(){\nwindow.__refused=1;\n})();\n//# sourceURL=refused.js",
		"(function(){\nwindow.__throws=1;\n})();\n//# sourceURL=throws.js",
	}
	wantEvaluated := []string{wantRegistered[0], wantRegistered[2]}
	sort.Strings(registered)
	sort.Strings(evaluated)
	if !reflect.DeepEqual(registered, wantRegistered) || !reflect.DeepEqual(evaluated, wantEvaluated) {
		t.Fatalf("every script is offered for registration, only the registered ones are evaluated:\nregistered=%v\nevaluated=%v", registered, evaluated)
	}
}

func scriptByName(t *testing.T, m *Manager, name string) UserScript {
	t.Helper()
	for _, script := range listScripts(t, m) {
		if script.Name == name {
			return script
		}
	}
	t.Fatalf("no script named %q", name)
	return UserScript{}
}
