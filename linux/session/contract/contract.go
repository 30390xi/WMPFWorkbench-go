// Package contract holds the tool catalog of the reference WMPFWorkbench MCP
// server (native/contract/data/tools.json, Apache-2.0): the names,
// descriptions and argument schemas its clients were written against. A Linux
// tool that implements one of them registers with the same text, so a client
// written for the reference calls it the same way.
package contract

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"
)

//go:embed tools.json
var catalog []byte

// Tool is one catalog entry; Schema is the compact JSON of its inputSchema.
type Tool struct {
	Name        string
	Description string
	Schema      string
}

var (
	once  sync.Once
	tools map[string]Tool
)

func load() {
	tools = map[string]Tool{}
	var entries []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"inputSchema"`
	}
	if err := json.Unmarshal(catalog, &entries); err != nil {
		panic(fmt.Sprintf("contract: tools.json: %v", err))
	}
	for _, entry := range entries {
		schema, err := json.Marshal(entry.InputSchema)
		if err != nil {
			panic(fmt.Sprintf("contract: %s: %v", entry.Name, err))
		}
		tools[entry.Name] = Tool{Name: entry.Name, Description: entry.Description, Schema: string(schema)}
	}
}

// Lookup returns the catalog entry of the tool called name.
func Lookup(name string) (Tool, bool) {
	once.Do(load)
	tool, ok := tools[name]
	return tool, ok
}

// Names lists every tool of the catalog, in catalog order.
func Names() []string {
	once.Do(load)
	var entries []struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(catalog, &entries)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	return names
}

// Must returns the catalog entry of name; it panics when the catalog has no
// such tool, which is a programming error found at registration time.
func Must(name string) Tool {
	tool, ok := Lookup(name)
	if !ok {
		panic("contract: no tool " + name)
	}
	return tool
}
