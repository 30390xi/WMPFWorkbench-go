// Port of WMPFWorkbench-go native/internal/dynamic/userscript.go (Apache-2.0).
// Changes for the Linux runtime: none in behaviour. A script is still
// registered for every new document and evaluated in the current top document,
// so a userscript that needs wx reaches into the app-service iframe
// (iframe[name=app]) itself, as any expression evaluated in the top document
// does. The manifest goes through the private-file writer in cdp.go.
package dynamic

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"time"
)

type UserScript struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Match      []string `json:"match"`
	RunAt      string   `json:"runAt"`
	InjectInto string   `json:"injectInto"`
	Enabled    bool     `json:"enabled"`
	SourceFile string   `json:"sourceFile"`
	CreatedAt  int64    `json:"createdAt"`
}

func newID(prefix string) string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return prefix + "-" + hex.EncodeToString(buf)
}

func (m *Manager) manifestPath() string { return m.path("userscripts.json") }

func (m *Manager) readScripts() ([]UserScript, error) {
	raw, err := os.ReadFile(m.manifestPath())
	if err != nil {
		if os.IsNotExist(err) {
			return []UserScript{}, nil
		}
		return nil, err
	}
	var scripts []UserScript
	if err := json.Unmarshal(raw, &scripts); err != nil {
		return nil, err
	}
	if scripts == nil {
		scripts = []UserScript{}
	}
	sort.Slice(scripts, func(i, j int) bool { return scripts[i].CreatedAt < scripts[j].CreatedAt })
	return scripts, nil
}

func (m *Manager) writeScripts(scripts []UserScript) error {
	raw, err := json.MarshalIndent(scripts, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(m.manifestPath(), raw)
}

func (m *Manager) findScript(id string) ([]UserScript, int, error) {
	scripts, err := m.readScripts()
	if err != nil {
		return nil, -1, err
	}
	for i := range scripts {
		if scripts[i].ID == id {
			return scripts, i, nil
		}
	}
	return scripts, -1, errors.New("脚本不存在")
}

func (m *Manager) UserscriptAdd(args map[string]any) (any, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return nil, err
	}
	source, err := requireString(args, "source")
	if err != nil {
		return nil, err
	}
	match := []string{"*"}
	if raw, ok := args["match"].([]any); ok && len(raw) > 0 {
		match = []string{}
		for _, item := range raw {
			if text, ok := item.(string); ok && text != "" {
				match = append(match, text)
			}
		}
		if len(match) == 0 {
			match = []string{"*"}
		}
	}
	runAt, _ := args["runAt"].(string)
	if runAt == "" {
		runAt = "document_start"
	}
	injectInto, _ := args["injectInto"].(string)
	if injectInto == "" {
		injectInto = "page"
	}
	scripts, err := m.readScripts()
	if err != nil {
		return nil, err
	}
	script := UserScript{ID: newID("us"), Name: name, Match: match, RunAt: runAt,
		InjectInto: injectInto, Enabled: true, SourceFile: "", CreatedAt: time.Now().UnixMilli()}
	script.SourceFile = script.ID + ".js"
	if err := os.WriteFile(m.path(script.SourceFile), []byte(source), 0600); err != nil {
		return nil, err
	}
	scripts = append(scripts, script)
	if err := m.writeScripts(scripts); err != nil {
		return nil, err
	}
	return map[string]any{"script": script}, nil
}

func (m *Manager) UserscriptList() (any, error) {
	scripts, err := m.readScripts()
	if err != nil {
		return nil, err
	}
	return map[string]any{"scripts": scripts}, nil
}

// UserscriptGet returns one stored script together with its source text. The
// GUI needs the source to let a human edit an existing script instead of
// deleting it and adding a new one.
func (m *Manager) UserscriptGet(id string) (any, error) {
	scripts, index, err := m.findScript(id)
	if err != nil {
		return nil, err
	}
	script := scripts[index]
	source := ""
	if script.SourceFile != "" {
		raw, readErr := os.ReadFile(m.path(script.SourceFile))
		if readErr != nil && !os.IsNotExist(readErr) {
			return nil, readErr
		}
		source = string(raw)
	}
	return map[string]any{"script": script, "source": source}, nil
}

// UserscriptUpdate rewrites an existing script in place. id and source are
// required; name/match/runAt keep their previous values when omitted. The id,
// injectInto and enabled state are preserved so an edit never changes whether
// or where the script runs.
func (m *Manager) UserscriptUpdate(args map[string]any) (any, error) {
	id, err := requireString(args, "id")
	if err != nil {
		return nil, err
	}
	source, err := requireString(args, "source")
	if err != nil {
		return nil, err
	}
	scripts, index, err := m.findScript(id)
	if err != nil {
		return nil, err
	}
	script := scripts[index]
	if name, ok := args["name"].(string); ok && strings.TrimSpace(name) != "" {
		script.Name = strings.TrimSpace(name)
	}
	if raw, ok := args["match"].([]any); ok {
		match := []string{}
		for _, item := range raw {
			if text, ok := item.(string); ok && text != "" {
				match = append(match, text)
			}
		}
		if len(match) == 0 {
			match = []string{"*"}
		}
		script.Match = match
	}
	if runAt, ok := args["runAt"].(string); ok && runAt != "" {
		script.RunAt = runAt
	}
	if script.SourceFile == "" {
		script.SourceFile = script.ID + ".js"
	}
	if err := os.WriteFile(m.path(script.SourceFile), []byte(source), 0600); err != nil {
		return nil, err
	}
	scripts[index] = script
	if err := m.writeScripts(scripts); err != nil {
		return nil, err
	}
	return map[string]any{"script": script}, nil
}

func (m *Manager) UserscriptSetEnabled(id string, enabled bool) (any, error) {
	scripts, index, err := m.findScript(id)
	if err != nil {
		return nil, err
	}
	scripts[index].Enabled = enabled
	if err := m.writeScripts(scripts); err != nil {
		return nil, err
	}
	return map[string]any{"script": scripts[index]}, nil
}

func (m *Manager) UserscriptRemove(id string) (any, error) {
	scripts, index, err := m.findScript(id)
	if err != nil {
		return nil, err
	}
	target := scripts[index]
	scripts = append(scripts[:index], scripts[index+1:]...)
	if err := m.writeScripts(scripts); err != nil {
		return nil, err
	}
	_ = os.Remove(m.path(target.SourceFile))
	return map[string]any{"ok": true, "id": id}, nil
}

func (m *Manager) UserscriptReload(ctx context.Context) (any, error) {
	return m.reloadScripts(ctx, "")
}

// UserscriptReloadFor applies enabled scripts whose match pattern accepts the
// active appid. It is called after setupContext so new runtimes are covered.
func (m *Manager) UserscriptReloadFor(ctx context.Context, appid string) (any, error) {
	return m.reloadScripts(ctx, appid)
}

func safeSourceURLName(name string) string {
	clean := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 || r == 0x2028 || r == 0x2029 {
			return '_'
		}
		return r
	}, strings.TrimSpace(name))
	if clean == "" {
		return "userscript"
	}
	return clean
}

// userscriptSource is what the page gets for one script: the source in its own
// scope, named for DevTools Sources.
func userscriptSource(name string, source []byte) string {
	// V8 shows injected scripts in DevTools Sources under the sourceURL
	// name. Without it the script is anonymous and cannot be inspected by
	// the human while the agent injects it.
	return "(function(){\n" + string(source) + "\n})();\n//# sourceURL=" + safeSourceURLName(name) + ".js"
}

func (m *Manager) reloadScripts(ctx context.Context, appid string) (any, error) {
	scripts, err := m.readScripts()
	if err != nil {
		return nil, err
	}
	applied, identifiers := 0, []string{}
	for _, script := range scripts {
		if !script.Enabled || (appid != "" && !matchScript(script, appid)) {
			continue
		}
		raw, err := os.ReadFile(m.path(script.SourceFile))
		if err != nil {
			continue
		}
		source := userscriptSource(script.Name, raw)
		id, err := m.AddScript(ctx, source)
		if err != nil {
			continue
		}
		if id == "" {
			id = script.ID
		}
		identifiers = append(identifiers, id)
		if _, err := m.Eval(ctx, source); err == nil {
			applied++
		}
	}
	return map[string]any{"applied": applied, "identifiers": identifiers}, nil
}

func matchScript(script UserScript, appid string) bool {
	for _, pattern := range script.Match {
		pattern = strings.TrimSpace(pattern)
		if pattern == "*" || pattern == appid {
			return true
		}
	}
	return false
}
