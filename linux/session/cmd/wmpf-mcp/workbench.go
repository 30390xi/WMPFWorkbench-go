package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"wmpf-lab/session/mcpserver"
	"wmpf-lab/session/toolkit"
)

// The workbench calls the account and catalog handlers directly. Only the MCP
// client sees the enabled subset, so the user can always re-enable a tool.
type workbench struct {
	*mcp.Server
	options          mcpOptions
	runtime          mcpserver.Runtime
	tools            []toolkit.Tool
	stopExports      func()
	stopSource       func()
	stopRemoteExport func()
	mu               sync.Mutex
	disabled         []string
	appliedOff       []string
	loaded           bool
	mcpOn            bool // global MCP switch; independent from per-tool disabled list
	log              []operation
	searchCaps       func() map[string]any
}

type operation struct {
	Time    time.Time `json:"time"`
	Source  string    `json:"source"`
	Tool    string    `json:"tool"`
	Result  string    `json:"result"`
	Message string    `json:"message"`
	Millis  int64     `json:"ms"`
}

func (b *workbench) appendLogLocked(op operation) {
	if n := len(b.log); n >= maxLogEntries {
		b.log = append(b.log[:0], b.log[n-maxLogEntries+1:]...)
	}
	b.log = append(b.log, op)
}

// sameRecentLocked suppresses consecutive identical status polls and repeated
// read-only page loads so the visible log only shows something useful.
func (b *workbench) sameRecentLocked(op operation) bool {
	if len(b.log) == 0 {
		return false
	}
	last := b.log[len(b.log)-1]
	if last.Source != op.Source || last.Tool != op.Tool || last.Result != op.Result || last.Message != op.Message {
		return false
	}
	window := 10 * time.Second
	if op.Result == "error" {
		window = 30 * time.Second
	}
	return op.Time.Sub(last.Time) < window
}

func (b *workbench) record(source, tool, result, message string) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	op := operation{Time: now, Source: source, Tool: tool, Result: result, Message: message}
	if b.sameRecentLocked(op) {
		return
	}
	b.appendLogLocked(op)
}

func (b *workbench) invoke(ctx context.Context, tool toolkit.Tool, args json.RawMessage, source string) (any, error) {
	start := time.Now()
	result, err := tool.Call(ctx, args)
	state := "ok"
	if err != nil {
		state = "error"
	} else if obj, ok := result.(map[string]any); ok {
		if obj["grade"] == "blocked" || obj["grade"] == "unavailable" || obj["ok"] == false {
			state = "error"
		} else if obj["cached"] == true {
			state = "cached"
		}
	}
	// The log keeps a readable summary only; never raw arguments, error
	// payloads, QR images or account identity values.
	op := operation{
		Time: start, Source: source, Tool: tool.Name, Result: state,
		Message: summarizeOperation(tool.Name, args, result, err, state),
		Millis:  time.Since(start).Milliseconds(),
	}
	b.mu.Lock()
	if !b.sameRecentLocked(op) {
		b.appendLogLocked(op)
	}
	b.mu.Unlock()
	return result, err
}

func (b *workbench) settingsPath() string {
	return filepath.Join(b.options.work, "mcp-disabled.json")
}

func (b *workbench) mcpEnabledPath() string {
	return filepath.Join(b.options.work, "mcp-enabled.json")
}

func (b *workbench) applyLocked(disabled []string) {
	applied := make([]string, 0, len(b.tools))
	for _, tool := range b.tools {
		shouldRemove := !b.mcpOn || slices.Contains(disabled, tool.Name)
		wasRemoved := slices.Contains(b.appliedOff, tool.Name)
		if shouldRemove {
			if !b.loaded || !wasRemoved {
				b.RemoveTools(tool.Name)
			}
			applied = append(applied, tool.Name)
			continue
		}
		if !b.loaded || wasRemoved {
			exposed := tool
			exposed.Call = func(ctx context.Context, args json.RawMessage) (any, error) {
				return b.invoke(ctx, tool, args, "MCP")
			}
			mcpserver.AddTool(b.Server, exposed)
		}
	}
	b.disabled, b.appliedOff, b.loaded = disabled, applied, true
}

func (b *workbench) loadMCPEnabledLocked() (bool, error) {
	raw, err := os.ReadFile(b.mcpEnabledPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	var v struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.Enabled == nil {
		return false, errors.New("invalid mcp-enabled.json, expected {\"enabled\": bool}")
	}
	return *v.Enabled, nil
}

func (b *workbench) reload() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, err := os.ReadFile(b.settingsPath())
	var disabled []string
	if err == nil {
		if err := json.Unmarshal(raw, &disabled); err != nil || disabled == nil {
			return errors.New("invalid mcp-disabled.json, expected an array of tool names")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	enabled, err := b.loadMCPEnabledLocked()
	if err != nil {
		return err
	}
	if !b.loaded || !slices.Equal(b.disabled, disabled) || b.mcpOn != enabled {
		b.mcpOn = enabled
		b.applyLocked(disabled)
	}
	return nil
}

// mcpEnabled reports the global MCP switch without mutating settings.
func (b *workbench) mcpEnabled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mcpOn
}

// setMCPEnabled persists and applies the global MCP switch. When off, every
// tool is removed from the MCP server while the GUI keeps full access, so the
// switch can always be turned back on from the Web UI.
func (b *workbench) setMCPEnabled(enabled bool) error {
	raw, err := json.Marshal(map[string]bool{"enabled": enabled})
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := writeLocal(b.mcpEnabledPath(), raw); err != nil {
		return err
	}
	b.mcpOn = enabled
	b.applyLocked(b.disabled)
	return nil
}

func (b *workbench) loadSettings() error {
	if err := b.reload(); err != nil {
		return err
	}
	// Stdio processes share settings with the GUI, including existing sessions.
	b.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" || method == "tools/call" {
				if err := b.reload(); err != nil {
					return nil, err
				}
			}
			return next(ctx, method, req)
		}
	})
	return nil
}

func (b *workbench) setDisabled(names []string) error {
	if names == nil {
		return errors.New("missing disabled tool list")
	}
	for _, name := range names {
		if !slices.ContainsFunc(b.tools, func(t toolkit.Tool) bool { return t.Name == name }) {
			return fmt.Errorf("unknown tool %q", name)
		}
	}
	raw, err := json.Marshal(names)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := writeLocal(b.settingsPath(), raw); err != nil {
		return err
	}
	b.applyLocked(names)
	return nil
}

func writeLocal(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".workbench-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
