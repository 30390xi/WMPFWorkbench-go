package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOfflineNetLog(t *testing.T) {
	dir := t.TempDir()
	tool, err := netLogTool(dir)
	if err != nil {
		t.Fatal(err)
	}
	const sample = `{"constants":{"clientInfo":{"command_line":"private"}},"events":[
		{"type":1,"params":{"url":"private","net_error":-1}},
		{"type":2,"params":{"headers":["private"],"net_error":-107}},
		{"type":3,"params":{"net_error":-107}},{"type":3,"params":{"net_error":0}},
		{"type":4}],"polledData":{"secret":"private"}}`
	file := filepath.Join(dir, "example.json")
	if err := os.WriteFile(file, []byte(sample), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(dir, "linked.json")); err != nil {
		t.Fatal(err)
	}
	call := func(args string) map[string]any {
		t.Helper()
		value, err := tool.Call(t.Context(), json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return value.(map[string]any)
	}
	if names := call(`{}`)["files"].([]string); len(names) != 1 || names[0] != "example.json" {
		t.Fatalf("unexpected log candidates: %v", names)
	}
	out := call(`{"action":"analyze","path":"example.json"}`)
	data, err := json.Marshal(out)
	if err != nil || bytes.Contains(data, []byte("private")) || out["events"] != 5 || out["pending_events"] != 1 || out["error_events"] != 2 || out["net_errors"].(map[int]int)[-107] != 2 {
		t.Fatalf("wrong or unredacted summary: %s", data)
	}
	if missing := call(`{"action":"analyze","path":"missing.json"}`); missing["ok"] != false || missing["reason"] != "file_not_found" {
		t.Fatalf("unexpected missing file outcome: %v", missing)
	}
	if err := os.Truncate(file, maxNetLog+1); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"example.json", "linked.json", "../other.json", "/other.json", "nested/name.json", "other.txt"} {
		if _, err := tool.Call(t.Context(), json.RawMessage(`{"action":"analyze","path":"`+path+`"}`)); err == nil {
			t.Errorf("accepted invalid log path %q", path)
		}
	}
	for _, invalid := range []string{`{"events":[`, `{"events":[]}{}`, `{"events":[],"events":[]}`, `{"events":[{"type":"private"}]}`, `{}`} {
		if _, err := summarizeLog(t.Context(), strings.NewReader(invalid)); err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("invalid or unredacted log error: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := summarizeLog(ctx, strings.NewReader(sample)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled log read: %v", err)
	}
}
