// Package toolkit is the seam between feature packages and the MCP server.
// mcpserver drives the runtime and is imported by the command that assembles
// the server; a feature package that needs the runtime therefore cannot also
// import mcpserver. It describes its tools with a Tool and hands them to an
// Adder, and the assembler feeds every feature package to the server's adder.
package toolkit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
)

// Handler runs one tool call. args is the raw arguments object; the returned
// value is marshalled into the tool's JSON text, and an error becomes a
// failed call whose text is the error.
type Handler func(ctx context.Context, args json.RawMessage) (any, error)

// ProjectCheck verifies an optional session against the open project directory.
type ProjectCheck func(context.Context, *os.Root, string) error

func (check ProjectCheck) Verify(ctx context.Context, root *os.Root, raw json.RawMessage) error {
	if raw == nil {
		return nil // Offline project call.
	}
	var id string
	if err := json.Unmarshal(raw, &id); err != nil || id == "" {
		return errors.New("session_id must be a non-empty string")
	}
	if check == nil {
		return errors.New("no matching active applet")
	}
	return check(ctx, root, id)
}

// Tool is one MCP tool a feature package provides.
type Tool struct {
	Name        string
	Description string
	// Schema is the JSON Schema of the arguments object, the same string
	// mcpserver registers tools with.
	Schema string
	Call   Handler
}

// Adder receives tools. The MCP server implements it; a package that
// provides tools takes one in a Register function.
type Adder interface {
	Add(tool Tool)
}

// Func lets a function act as an Adder.
type Func func(tool Tool)

// Add calls f.
func (f Func) Add(tool Tool) { f(tool) }
