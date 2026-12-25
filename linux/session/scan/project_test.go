package scan

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wmpf-lab/session/toolkit"
)

func TestProjectReportsOmitRawContentAndStayInScope(t *testing.T) {
	root, other, work := t.TempDir(), t.TempDir(), t.TempDir()
	tools := map[string]toolkit.Handler{}
	register := func(dir string) {
		t.Helper()
		if err := RegisterProject(toolkit.Func(func(tool toolkit.Tool) { tools[tool.Name] = tool.Call }), dir, work, nil); err != nil {
			t.Fatal(err)
		}
	}
	register(root)
	for _, raw := range []string{`{"session_id":null}`, `{"session_id":""}`, `{"session_id":"wx1234567890abcdef"}`} {
		if _, err := tools["scan.run"](t.Context(), json.RawMessage(raw)); err == nil {
			t.Fatalf("offline scan accepted %s", raw)
		}
	}
	call := func(tool, args string) any {
		t.Helper()
		result, err := tools[tool](t.Context(), json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	const sample = "nearby-text a@example.test 13800000000\n"
	if err := os.WriteFile(filepath.Join(root, "a@example.test.txt"), []byte(strings.Repeat(sample, 110)), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(other, "outside.txt")
	if err := os.WriteFile(outside, []byte(sample), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := tools["scan.run"](t.Context(), json.RawMessage(`{"path":".."}`)); err == nil {
		t.Fatal("accepted an unrelated directory")
	}
	first := call("scan.run", `{}`).(*Report)
	if first.Count != 220 || first.FilesScanned != 1 || !first.Truncated || len(first.Findings) != 200 {
		t.Fatalf("counts: %d hits in %d files, %d returned", first.Count, first.FilesScanned, len(first.Findings))
	}
	for _, path := range []string{first.ReportJSON, first.Report} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, disallowed := range []string{"nearby-text", "example.test", "13800000000", "outside.txt"} {
			if bytes.Contains(data, []byte(disallowed)) {
				t.Fatalf("private content in %s", path)
			}
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("private report mode: %v %v", info, err)
		}
	}
	call("scan.rules", `{"action":"update","id":"email","enabled":false}`)
	register(other)
	if call("scan.report", `{}`).(map[string]any)["exists"] != false || call("scan.run", `{}`).(*Report).Count != 2 {
		t.Fatal("project inherited another project's report or rules")
	}
	register(root)
	if latest := call("scan.report", `{}`).(*Report); latest.Count != 220 || !latest.Truncated {
		t.Fatal("reloaded report lost the page cap or wrong project")
	}
	if got := call("scan.run", `{}`).(*Report); got.Count != 110 || got.Findings[0].RuleID != "cn-phone" {
		t.Fatal("saved rule setting did not apply")
	}
}

func TestProjectRuleLifecycle(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	tools := map[string]toolkit.Handler{}
	register := func() {
		t.Helper()
		if err := RegisterProject(toolkit.Func(func(tool toolkit.Tool) { tools[tool.Name] = tool.Call }), root, work, nil); err != nil {
			t.Fatal(err)
		}
	}
	register()
	dirs, err := filepath.Glob(filepath.Join(work, "privacy", "*"))
	if err != nil || len(dirs) != 1 {
		t.Fatal("missing project state directory", err)
	}
	if err := os.WriteFile(filepath.Join(dirs[0], "scan-rules.json"), []byte(`["email"]`), 0600); err != nil {
		t.Fatal(err)
	}
	register()
	call := func(args string) map[string]any {
		t.Helper()
		out, err := tools["scan.rules"](t.Context(), json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out.(map[string]any)
	}
	if err := os.WriteFile(filepath.Join(root, "EMP-123456.txt"), []byte("a@example.test EMP-123456"), 0600); err != nil {
		t.Fatal(err)
	}
	first := call(`{"action":"add","name":"staff","pattern":"EMP-[0-9]{6}"}`)["rule"].(Rule)
	second := call(`{"action":"add","name":"staff","pattern":"TEAM-[0-9]{6}"}`)["rule"].(Rule)
	for _, invalid := range []string{
		`{"action":"remove","name":"staff"}`,
		`{"action":"update","name":"staff","enabled":false}`,
		`{"action":"add","pattern":"["}`,
		`{"action":"update","id":"email","pattern":".*"}`,
		`{"action":"remove","id":"email","name":"staff"}`,
	} {
		if _, err := tools["scan.rules"](t.Context(), json.RawMessage(invalid)); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
	call(`{"action":"update","id":"` + second.ID + `","name":"team","severity":"high"}`)
	register()
	result, err := tools["scan.run"](t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	report := result.(*Report)
	if report.Count != 1 || report.Findings[0].RuleID != first.ID || report.Findings[0].Column != 16 {
		t.Fatalf("unexpected finding after migration: %+v", report.Findings)
	}
	for _, path := range []string{report.Report, report.ReportJSON} {
		data, err := os.ReadFile(path)
		if err != nil || bytes.Contains(data, []byte("123456")) || bytes.Contains(data, []byte("example.test")) {
			t.Fatal("expected a redacted report", err)
		}
	}
	if call(`{"action":"remove","name":"staff"}`)["id"] != first.ID {
		t.Fatal("renaming one rule affected the other rule with the same name")
	}
	register()
	if out, err := tools["scan.run"](t.Context(), nil); err != nil || out.(*Report).Count != 0 {
		t.Fatal("removed rule survived restart or disabled email rule was re-enabled", err)
	}
}
